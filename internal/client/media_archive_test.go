package client

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"

	"github.com/sealjay/mcp-whatsapp/internal/store"
)

var archivePayload = []byte("%PDF-1.4\narchive fixture\n%%EOF")

func archiveDocument(locator string) *waProto.Message {
	digest := sha256.Sum256(archivePayload)
	return &waProto.Message{DocumentMessage: &waProto.DocumentMessage{
		URL: proto.String("https://mmg.whatsapp.net" + locator), DirectPath: proto.String(locator),
		MediaKey: retryMediaKey, FileSHA256: digest[:], FileEncSHA256: digest[:],
		FileLength: proto.Uint64(uint64(len(archivePayload))), FileName: proto.String("archive.pdf"),
	}}
}

func archiveConfig(t *testing.T, types string, fileLimit, budget int64) MediaArchiveConfig {
	t.Helper()
	cfg, err := ParseMediaArchiveConfig(types, fileLimit, budget)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func archiveState(t *testing.T, s *store.Store, id string) string {
	t.Helper()
	var state string
	if err := s.DB().QueryRow("SELECT state FROM media_archive_jobs WHERE message_id = ?", id).Scan(&state); err != nil && err != sql.ErrNoRows {
		t.Fatal(err)
	}
	return state
}

func waitArchiveState(t *testing.T, s *store.Store, id, want string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if got := archiveState(t, s, id); got == want {
			return
		} else if time.Now().After(deadline) {
			t.Fatalf("archive job %q: got %q, want %q", id, got, want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestMediaArchiveLiveAndHistoryPrivacy(t *testing.T) {
	c, s := newEditTestClient(t)
	c.log = waLog.Noop
	var downloads atomic.Int64
	stub(c).downloadMedia = func(context.Context, whatsmeow.DownloadableMessage) ([]byte, error) {
		downloads.Add(1)
		return archivePayload, nil
	}
	live := func(id string, m *waProto.Message) {
		liveMsg(c, aliceJID, aliceJID, false, id, liveTS, m)
	}
	live("pre-existing", archiveDocument("/before-opt-in"))
	if state := archiveState(t, s, "pre-existing"); state != "" || downloads.Load() != 0 {
		t.Fatalf("default mode queued a job or downloaded bytes: %q, %d", state, downloads.Load())
	}

	stop, err := c.StartMediaArchive(context.Background(), archiveConfig(t, "document", DefaultArchiveFileLimit, DefaultArchiveBudget))
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	live("live", archiveDocument("/live"))
	live("view-once", &waProto.Message{ViewOnceMessageV2: &waProto.FutureProofMessage{Message: archiveDocument("/view")}})
	live("ephemeral", &waProto.Message{EphemeralMessage: &waProto.FutureProofMessage{Message: archiveDocument("/ephemeral")}})
	// A later copy without the wrapper cannot erase the privacy observation.
	live("ephemeral", archiveDocument("/ephemeral"))
	live("duration", &waProto.Message{
		DocumentMessage:    archiveDocument("/duration").DocumentMessage,
		MessageContextInfo: &waProto.MessageContextInfo{MessageAddOnDurationInSecs: proto.Uint32(60)},
	})

	if _, err := s.MarkDeletedForMe(context.Background(), aliceJID.String(), "hidden", liveTS); err != nil {
		t.Fatal(err)
	}
	live("hidden", archiveDocument("/hidden"))
	waitArchiveState(t, s, "live", "archived")
	if state := archiveState(t, s, "pre-existing"); state != "" {
		t.Fatalf("opt-in scanned the existing cache: %q", state)
	}
	live("pre-existing", archiveDocument("/before-opt-in"))
	waitArchiveState(t, s, "pre-existing", "archived")

	const bulk = 300
	chat := aliceJID.String()
	history := []*waProto.HistorySyncMsg{
		historyMsg(historyKey(chat, "revoked", false, ""), archiveDocument("/revoked")),
		historyMsg(historyKey(chat, "revoke-event", false, ""), revokeOf(historyKey(chat, "revoked", false, ""))),
	}
	withExpiration := historyMsg(historyKey(chat, "history-expiring", false, ""), archiveDocument("/history-expiring"))
	withExpiration.Message.EphemeralDuration = proto.Uint32(10)
	history = append(history, withExpiration)
	for i := range bulk {
		id := fmt.Sprintf("bulk-%03d", i)
		history = append(history, historyMsg(historyKey(chat, id, false, ""), archiveDocument("/"+id)))
	}
	runHistorySync(c, chat, history...)
	waitArchiveState(t, s, "bulk-299", "archived")
	for _, id := range []string{"view-once", "ephemeral", "duration", "hidden", "history-expiring", "revoked"} {
		if st := archiveState(t, s, id); st != "" && st != "skipped" {
			t.Errorf("private media %q was processed: %q", id, st)
		}
	}
	if got := downloads.Load(); got != bulk+2 {
		t.Fatalf("downloads = %d, want %d eligible attachments", got, bulk+2)
	}
	got := c.Download(context.Background(), "bulk-299", chat, "")
	if data, err := os.ReadFile(got.Path); !got.Success || err != nil || !bytes.Equal(data, archivePayload) {
		t.Fatalf("explicit download failed to reuse verified archive: %+v, %q, %v", got, data, err)
	}
}

func TestMediaArchiveHistoryClearAndUnverifiableGroupRevoke(t *testing.T) {
	c, s := newEditTestClient(t)
	c.archive = &mediaArchive{cfg: archiveConfig(t, "document", DefaultArchiveFileLimit, DefaultArchiveBudget)}
	stub(c).groupInfo = func(context.Context, types.JID) (*types.GroupInfo, error) {
		return nil, errors.New("group metadata unavailable")
	}
	chat, alice, bob := groupJID.String(), aliceJID.String(), bobJID.String()
	data := func(id string) *waProto.HistorySyncMsg {
		return historyMsg(historyKey(chat, id, false, alice), archiveDocument("/"+id))
	}
	stub := historyMsg(historyKey(chat, "clear", false, alice), nil)
	stub.Message.ClearMedia = proto.Bool(true)
	admin := historyMsg(historyKey(chat, "admin-event", false, bob), revokeOf(historyKey(chat, "admin-revoke", false, alice)))
	c.handleHistorySync(&events.HistorySync{Data: &waProto.HistorySync{
		SyncType: waProto.HistorySync_RECENT.Enum(),
		Conversations: []*waProto.Conversation{
			{ID: proto.String(chat), Messages: []*waProto.HistorySyncMsg{stub, admin}},
			{ID: proto.String(chat), Messages: []*waProto.HistorySyncMsg{data("clear"), data("admin-revoke")}},
		},
	}})
	for _, id := range []string{"clear", "admin-revoke"} {
		if state := archiveState(t, s, id); state != "skipped" {
			t.Errorf("archive job %q has state %q, want skipped", id, state)
		}
		if storedRevoked(t, s, id) {
			t.Errorf("archive changed the legacy revoke policy for %q", id)
		}
	}
}

func TestMediaArchiveNamelessDocumentHasStableCachePath(t *testing.T) {
	ctx := context.Background()
	c, s := newEditTestClient(t)
	c.archive = &mediaArchive{cfg: archiveConfig(t, "document", DefaultArchiveFileLimit, DefaultArchiveBudget)}
	msg := archiveDocument("/unnamed")
	msg.DocumentMessage.FileName = proto.String("/..")
	liveMsg(c, aliceJID, aliceJID, false, "nameless", liveTS, msg)
	j, err := s.NextMediaArchiveJob(ctx, liveTS, DefaultArchiveBudget, c.archive.cfg.types)
	if err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf("document_%x", sha256.Sum256(archivePayload))
	if j.Filename != want {
		t.Fatalf("got fallback filename %q, want %q", j.Filename, want)
	}
}

func TestMediaArchiveQuotaAndRestart(t *testing.T) {
	ctx := context.Background()
	c, s := newEditTestClient(t)
	dir := s.Dir()
	size := int64(len(archivePayload))
	cfg := archiveConfig(t, "document", size, size*2)
	c.archive = &mediaArchive{cfg: cfg}
	if err := os.Mkdir(archiveStageDir(dir), 0o700); err != nil {
		t.Fatal(err)
	}
	stub(c).downloadMedia = func(context.Context, whatsmeow.DownloadableMessage) ([]byte, error) {
		return archivePayload, nil
	}

	chat := aliceJID.String()
	for _, id := range []string{"manual", "cached", "next", "paused"} {
		liveMsg(c, aliceJID, aliceJID, false, id, liveTS, archiveDocument("/"+id))
	}
	// The first file is fetched explicitly while its archive job is queued.
	if got := c.Download(ctx, "manual", chat, ""); !got.Success {
		t.Fatalf("explicit download: %+v", got)
	}
	if delta, found, err := c.archiveOne(ctx, liveTS, size*2); delta != 0 || !found || err != nil {
		t.Fatalf("manual cache hit charged quota: %d %v %v", delta, found, err)
	}
	if got := archiveState(t, s, "manual"); got != "cached" {
		t.Fatal(got)
	}
	if delta, found, err := c.archiveOne(ctx, liveTS, size*2); delta != size || !found || err != nil {
		t.Fatalf("archive publication: %d %v %v", delta, found, err)
	}
	// Model interruption between publication and committing quota ownership.
	j, err := s.NextMediaArchiveJob(ctx, liveTS, size, cfg.types)
	if err != nil || j.MessageID != "next" {
		t.Fatalf("next job: %+v %v", j, err)
	}
	if err := s.SetMediaArchiveState(ctx, j, "publishing", time.Time{}, 0); err != nil {
		t.Fatal(err)
	}
	nextPath, err := mediaCachePath(dir, chat, "next", "archive.pdf")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(nextPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(nextPath, archivePayload, 0o600); err != nil {
		t.Fatal(err)
	}
	queued, err := s.NextMediaArchiveJob(ctx, liveTS, size, cfg.types)
	if err != nil || queued.MessageID != "paused" {
		t.Fatalf("paused job: %+v %v", queued, err)
	}
	if err := s.SetMediaArchiveState(ctx, queued, "reserved", time.Time{}, 0); err != nil {
		t.Fatal(err)
	}
	staging := archiveStagePath(dir, queued.ID)
	if err := os.WriteFile(staging, []byte("stale partial"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	c.store = reopened
	used, err := c.reconcileArchive(ctx, true)
	if err != nil || used != size*2 || archiveState(t, reopened, "next") != "archived" {
		t.Fatalf("recovered usage = %d, err = %v", used, err)
	}
	if _, err := os.Stat(staging); !os.IsNotExist(err) {
		t.Fatalf("stale stage still present: %v", err)
	}
	if _, found, err := c.archiveOne(ctx, liveTS, cfg.budget-used); found || err != nil {
		t.Fatalf("worker attempted to fetch while full: %v %v", found, err)
	}
	if err := os.Remove(nextPath); err != nil {
		t.Fatal(err)
	}
	used, err = c.reconcileArchive(ctx, false)
	if err != nil || used != size || archiveState(t, reopened, "next") != "released" {
		t.Fatalf("freed space: usage = %d, err = %v", used, err)
	}
	if delta, found, err := c.archiveOne(ctx, liveTS, cfg.budget-used); delta != size || !found || err != nil {
		t.Fatalf("archive did not resume after space was freed: %d %v %v", delta, found, err)
	}
	manualPath, _ := mediaCachePath(dir, chat, "manual", "archive.pdf")
	if data, err := os.ReadFile(manualPath); err != nil || !bytes.Equal(data, archivePayload) {
		t.Fatalf("manual file changed: %q %v", data, err)
	}
}

func TestMediaArchivePublicationWithConcurrentWriter(t *testing.T) {
	ctx := t.Context()
	c, s := newEditTestClient(t)
	cfg := archiveConfig(t, "document", DefaultArchiveFileLimit, DefaultArchiveBudget)
	c.archive = &mediaArchive{cfg: cfg}
	if err := os.Mkdir(archiveStageDir(s.Dir()), 0o700); err != nil {
		t.Fatal(err)
	}
	liveMsg(c, aliceJID, aliceJID, false, "live", liveTS, archiveDocument("/live"))

	// Another event writes to the WAL between reserving and publishing.
	// Publication must wait for it without repeating the fetch.
	committed := make(chan error, 1)
	fetches := 0
	stub(c).downloadMedia = func(context.Context, whatsmeow.DownloadableMessage) ([]byte, error) {
		fetches++
		if fetches > 1 {
			t.Fatal("repeated download")
		}
		tx, err := s.DB().BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO chats (jid) VALUES ('123@g.us')"); err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		time.AfterFunc(50*time.Millisecond, func() { committed <- tx.Commit() })
		return archivePayload, nil
	}
	delta, found, err := c.archiveOne(ctx, liveTS, cfg.budget)
	if err != nil || !found || fetches != 1 {
		t.Fatalf("archive: found=%v, fetches=%d, err=%v", found, fetches, err)
	}
	if err := <-committed; err != nil {
		t.Fatal(err)
	}
	if state := archiveState(t, s, "live"); state != "archived" || delta != int64(len(archivePayload)) {
		t.Fatalf("archive: state=%s, charged=%d", state, delta)
	}
}

func TestMediaArchiveReplacedDestinationOnlyChargedOnce(t *testing.T) {
	ctx := context.Background()
	c, s := newEditTestClient(t)
	size := int64(len(archivePayload))
	cfg := archiveConfig(t, "document", size, size*2)
	c.archive = &mediaArchive{cfg: cfg}
	if err := os.Mkdir(archiveStageDir(s.Dir()), 0o700); err != nil {
		t.Fatal(err)
	}
	stub(c).downloadMedia = func(context.Context, whatsmeow.DownloadableMessage) ([]byte, error) {
		return archivePayload, nil
	}
	const id = "replaced"
	liveMsg(c, aliceJID, aliceJID, false, id, liveTS, archiveDocument("/original"))
	if delta, found, err := c.archiveOne(ctx, liveTS, size); delta != size || !found || err != nil {
		t.Fatalf("first publication: %d %v %v", delta, found, err)
	}
	path, err := mediaCachePath(s.Dir(), aliceJID.String(), id, "archive.pdf")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	// Receive a new CDN locator before the worker's quota reconciliation
	// has observed that the first archived file was removed.
	liveMsg(c, aliceJID, aliceJID, false, id, liveTS, archiveDocument("/refreshed"))
	if delta, found, err := c.archiveOne(ctx, liveTS, size); delta != 0 || !found || err != nil {
		t.Fatalf("replacement counts extra space: %d %v %v", delta, found, err)
	}
	if used, err := c.reconcileArchive(ctx, true); used != size || err != nil {
		t.Fatalf("restart counted destination twice: %d %v", used, err)
	}
}

func TestMediaArchiveDoesNotPublishAfterDeletionDuringFetch(t *testing.T) {
	for _, action := range []string{"revoke", "delete-for-me"} {
		t.Run(action, func(t *testing.T) {
			c, s := newEditTestClient(t)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			started, release := make(chan struct{}), make(chan struct{})
			stub(c).downloadMedia = func(ctx context.Context, _ whatsmeow.DownloadableMessage) ([]byte, error) {
				close(started)
				select {
				case <-release:
					return archivePayload, nil
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}

			stop, err := c.StartMediaArchive(ctx, archiveConfig(t, "document", DefaultArchiveFileLimit, DefaultArchiveBudget))
			if err != nil {
				t.Fatal(err)
			}
			defer stop()
			chat := aliceJID.String()
			liveMsg(c, aliceJID, aliceJID, false, "target", liveTS, archiveDocument("/target"))
			select {
			case <-started:
			case <-ctx.Done():
				t.Fatal("archive never started the fetch")
			}
			switch action {
			case "revoke":
				liveMsg(c, aliceJID, aliceJID, false, "revoke", liveTS, revokeOf(senderKey(aliceJID, "target")))
			case "delete-for-me":
				_, err := s.MarkDeletedForMe(ctx, chat, "target", liveTS)
				if err != nil {
					t.Fatal(err)
				}
			}
			close(release)
			waitArchiveState(t, s, "target", "skipped")
			path, _ := mediaCachePath(s.Dir(), chat, "target", "archive.pdf")
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Errorf("archive published deleted media: %v", err)
			}
			if entries, err := os.ReadDir(archiveStageDir(s.Dir())); err != nil || len(entries) != 0 {
				t.Errorf("staged file left behind: %+v %v", entries, err)
			}
		})
	}
}

func TestMediaArchiveExpiredMediaStillRecoversExplicitly(t *testing.T) {
	ctx := context.Background()
	f := newRetryFixture(t, "expired-media")
	f.answer = func(info *types.MessageInfo) *events.MediaRetry {
		return successAnswer(t, string(info.ID), retryNewPath)
	}
	f.c.archive = &mediaArchive{cfg: archiveConfig(t, "image", DefaultArchiveFileLimit, DefaultArchiveBudget)}
	if err := os.Mkdir(archiveStageDir(f.s.Dir()), 0o700); err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(f.payload)
	locator := archiveLocator("https://mmg.whatsapp.net"+retryOldPath, retryOldPath)
	j := store.MediaArchiveJob{
		ChatJID: retryGroupJID, MessageID: f.msgID, Digest: digest[:], Locator: locator[:],
		MediaType: "image", Filename: "photo.jpg", Size: int64(len(f.payload)),
	}
	for range 2 {
		if err := f.s.QueueMediaArchive(ctx, j, 0); err != nil {
			t.Fatal(err)
		}
		if _, _, err := f.c.archiveOne(ctx, liveTS, DefaultArchiveBudget); err != nil {
			t.Fatal(err)
		}
	}
	if got := f.paths(); !slices.Equal(got, []string{retryOldPath}) || f.receiptCount() != 0 || archiveState(t, f.s, f.msgID) != "expired" {
		t.Fatalf("archive tried to recover expired locator: paths %q, receipts %d", got, f.receiptCount())
	}
	if got := f.c.DownloadWithMediaRetry(ctx, f.msgID, retryGroupJID, ""); !got.Success || f.receiptCount() != 1 {
		t.Fatalf("explicit recovery failed: %+v, receipts %d", got, f.receiptCount())
	}
	f.waitIdle(t)
}

func TestMediaArchiveTransientFailureRetriesOnceAfterFiveMinutes(t *testing.T) {
	ctx := context.Background()
	c, s := newEditTestClient(t)
	c.archive = &mediaArchive{cfg: archiveConfig(t, "document", DefaultArchiveFileLimit, DefaultArchiveBudget)}
	if err := os.Mkdir(archiveStageDir(s.Dir()), 0o700); err != nil {
		t.Fatal(err)
	}
	fetches := 0
	stub(c).downloadMedia = func(context.Context, whatsmeow.DownloadableMessage) ([]byte, error) {
		fetches++
		return nil, io.ErrUnexpectedEOF
	}
	liveMsg(c, aliceJID, aliceJID, false, "retry", liveTS, archiveDocument("/retry"))
	run := func(at time.Time, want bool) {
		t.Helper()
		if _, found, err := c.archiveOne(ctx, at, DefaultArchiveBudget); err != nil || found != want {
			t.Fatalf("archive at %s: found %v, err %v", at, found, err)
		}
	}
	now := time.Now()
	run(now, true)
	run(now.Add(archiveRetryDelay-2*time.Second), false)
	run(now.Add(archiveRetryDelay+2*time.Second), true)
	run(now.Add(2*archiveRetryDelay), false)
	if st := archiveState(t, s, "retry"); st != "failed" || fetches != 2 {
		t.Fatalf("archive retry state %q after %d fetches", st, fetches)
	}
}
