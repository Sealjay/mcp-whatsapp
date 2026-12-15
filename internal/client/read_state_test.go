package client

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"

	wmstore "go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"

	"github.com/sealjay/mcp-whatsapp/internal/store"
)

func TestReadEvidenceReceiptSurvivesRestartAndLateMapping(t *testing.T) {
	ctx := t.Context()
	s := newTestStoreWithLIDMap(t, nil)
	c := newClientWithStore(t, s)
	owner := types.NewJID("447700000009", types.DefaultUserServer)
	ownLID := types.NewJID("9009", types.HiddenUserServer)
	ownLID.Device = 3
	device := &wmstore.Device{ID: &owner, LID: ownLID.ToNonAD()}
	if err := s.CheckAccount(ctx, owner.String(), true, false); err != nil {
		t.Fatal(err)
	}
	aliceLID := types.NewJID("9001", types.HiddenUserServer)
	group := types.NewJID("123456", types.GroupServer)
	foreign := types.NewJID("447700000002", types.DefaultUserServer)
	otherDevice := &wmstore.Device{ID: &foreign}

	for _, r := range []struct {
		device        *wmstore.Device
		chat, reader  types.JID
		messageSender types.JID
		kind          types.ReceiptType
		ids           []string
	}{
		{device, aliceLID, ownLID, aliceLID, types.ReceiptTypeReadSelf, []string{"A", "B", ""}},
		{device, aliceLID, aliceLID, owner, types.ReceiptTypeRead, []string{"C"}},
		{device, aliceLID, aliceLID, owner, types.ReceiptTypeRead, []string{"C"}},
		{device, group, ownLID, aliceJID, types.ReceiptTypeRead, []string{"D", "WRONG-DIRECTION"}},
		{device, group, aliceJID, owner, types.ReceiptTypeRead, []string{"E", "INBOUND-PEER"}},
		{device, group, foreign, owner, types.ReceiptTypeRead, []string{"E"}},
		{device, group, aliceJID, owner, types.ReceiptTypeDelivered, []string{"DELIVERED"}},
		{device, group, aliceJID, owner, types.ReceiptTypeReadSelf, []string{"PEER-SELF"}},
		{device, group, aliceJID, foreign, types.ReceiptTypeRead, []string{"WRONG-AUTHOR"}},
		{device, group, types.EmptyJID, owner, types.ReceiptTypeRead, []string{"NO-READER"}},
		{otherDevice, group, aliceJID, foreign, types.ReceiptTypeRead, []string{"WRONG-ACCOUNT"}},
	} {
		c.handleReadReceipt(r.device, &events.Receipt{
			MessageSource: types.MessageSource{Chat: r.chat, Sender: r.reader},
			MessageSender: r.messageSender, MessageIDs: r.ids, Type: r.kind,
		})
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := store.Open(s.Dir())
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	for _, chat := range []types.JID{aliceJID, group, foreign} {
		if err := reopened.StoreChat(chat.String(), "Synthetic", deleteMsgTS); err != nil {
			t.Fatal(err)
		}
	}

	cacheText(t, reopened, aliceJID, "A", aliceJID.User, false)
	checkReadEvidence(t, reopened, aliceJID, map[string]string{"A": "unknown"})
	mapping, err := sql.Open("sqlite3", filepath.Join(s.Dir(), "whatsapp.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer mapping.Close()
	if _, err := mapping.ExecContext(ctx, "INSERT INTO whatsmeow_lid_map (lid, pn) VALUES (?, ?)", aliceLID.User, aliceJID.User); err != nil {
		t.Fatal(err)
	}
	cacheText(t, reopened, aliceJID, "A", aliceJID.User, false)
	cacheText(t, reopened, aliceJID, "B", aliceJID.User, false)
	cacheText(t, reopened, aliceJID, "C", owner.User, true)
	cacheText(t, reopened, foreign, "C", owner.User, true)
	cacheText(t, reopened, group, "D", aliceJID.User, false)
	for _, id := range []string{"E", "WRONG-DIRECTION", "DELIVERED", "PEER-SELF", "WRONG-AUTHOR", "NO-READER", "WRONG-ACCOUNT"} {
		cacheText(t, reopened, group, id, owner.User, true)
	}
	cacheText(t, reopened, group, "INBOUND-PEER", aliceJID.User, false)
	checkReadEvidence(t, reopened, aliceJID, map[string]string{"A": "read_by_me", "B": "read_by_me", "C": "read_by_other"})
	checkReadEvidence(t, reopened, foreign, map[string]string{"C": "unknown"})
	checkReadEvidence(t, reopened, group, map[string]string{
		"D": "read_by_me", "E": "read_by_other", "WRONG-DIRECTION": "unknown", "DELIVERED": "unknown",
		"PEER-SELF": "unknown", "WRONG-AUTHOR": "unknown", "NO-READER": "unknown", "WRONG-ACCOUNT": "unknown", "INBOUND-PEER": "unknown",
	})
}

func TestReadEvidenceRecordsSuccessfulLocalBatchesOnly(t *testing.T) {
	s := newTestStoreWithLIDMap(t, nil)
	c := newClientWithStore(t, s)
	ctx := t.Context()
	owner := types.NewJID("447700000009", types.DefaultUserServer)
	device := &wmstore.Device{ID: &owner}
	group := types.NewJID("123456", types.GroupServer)
	if err := s.CheckAccount(ctx, owner.String(), true, false); err != nil {
		t.Fatal(err)
	}
	if err := s.StoreChat(group.String(), "Synthetic", deleteMsgTS); err != nil {
		t.Fatal(err)
	}
	cacheText(t, s, group, "sent", aliceJID.User, false)
	cacheText(t, s, group, "failed", aliceJID.User, false)
	cacheText(t, s, group, "outgoing", owner.User, true)
	sendErr := errors.New("synthetic send failure")
	send := func(_ context.Context, ids []types.MessageID, _ time.Time, _, _ types.JID, _ ...types.ReceiptType) error {
		if ids[0] == "failed" {
			return sendErr
		}
		return nil
	}
	if err := c.sendReadBatch(ctx, device, group, aliceJID, []string{"sent", "outgoing"}, send); err != nil {
		t.Fatal(err)
	}
	if err := c.sendReadBatch(ctx, device, group, aliceJID, []string{"failed"}, send); !errors.Is(err, sendErr) {
		t.Fatalf("failed batch = %v", err)
	}
	checkReadEvidence(t, s, group, map[string]string{"sent": "read_by_me", "failed": "unknown", "outgoing": "unknown"})
}

func checkReadEvidence(t *testing.T, s *store.Store, chat types.JID, want map[string]string) {
	t.Helper()
	messages, err := s.ListMessages(t.Context(), store.ListMessagesParams{ChatJID: chat.String()})
	if err != nil {
		t.Fatal(err)
	}
	if len(messages) != len(want) {
		t.Fatalf("messages = %d, want %d", len(messages), len(want))
	}
	for _, message := range messages {
		if message.ReadState != want[message.ID] {
			t.Errorf("%s read state = %q, want %q", message.ID, message.ReadState, want[message.ID])
		}
	}
}
