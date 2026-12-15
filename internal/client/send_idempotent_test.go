package client

import (
	"time"

	"context"
	"crypto/sha256"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"go.mau.fi/whatsmeow"
	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/types"

	"github.com/sealjay/mcp-whatsapp/internal/ratelimit"
	"github.com/sealjay/mcp-whatsapp/internal/store"
)

func claimSendTestAccount(t *testing.T, c *Client) {
	t.Helper()
	owner, ok := verifiedSendOwner(c.waClient())
	if !ok {
		t.Fatal("test client has no verified account")
	}
	if err := c.store.CheckAccount(context.Background(), owner, true, false); err != nil {
		t.Fatal(err)
	}
}

func TestSendWithClientMessageIDReplayDoesNoExternalWork(t *testing.T) {
	c, sent := newOfflinePairedClient(t, nil)
	claimSendTestAccount(t, c)
	c.limiter = ratelimit.New(ratelimit.DefaultConfig())
	member := types.NewJID("447700900001", types.DefaultUserServer)
	groupLookups, previews, reads := 0, 0, 0
	stub(c).groupInfo = func(context.Context, types.JID) (*types.GroupInfo, error) {
		groupLookups++
		return &types.GroupInfo{
			GroupName: types.GroupName{Name: "Synthetic group"}, AddressingMode: types.AddressingModePN,
			GroupEphemeral: types.GroupEphemeral{IsEphemeral: true, DisappearingTimer: 86400},
			Participants:   []types.GroupParticipant{{JID: member, PhoneNumber: member}},
		}, nil
	}
	c.linkPreview = memoryPreviewer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		previews++
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte("<title>Synthetic preview</title>"))
	}))
	stub(c).markRead = func() error {
		reads++
		return nil
	}
	ctx := context.Background()
	const (
		chat = "123456@g.us"
		body = "Thanks, @447700900001 https://events.example/meeting"
		key  = "synthetic-send-1"
	)
	seedReadTarget(t, c, chat)
	first := c.SendWithClientMessageID(ctx, chat, body, []string{member.String()}, true, true, key)
	if !first.Success || first.Outcome != sendOutcomeConfirmed || first.ID == "" || len(*sent) != 1 {
		t.Fatalf("first send: %+v; sends=%d", first, len(*sent))
	}
	wire := (*sent)[0]
	if wire.sendID != types.MessageID(first.ID) {
		t.Fatalf("send used ID %q, result returned %q", wire.sendID, first.ID)
	}
	ext := wire.msg.GetExtendedTextMessage()
	if ext == nil || ext.GetTitle() != "Synthetic preview" {
		t.Fatalf("preview missing: %v", wire.msg)
	}
	ci := ext.GetContextInfo()
	if len(ci.GetMentionedJID()) != 1 || ci.GetMentionedJID()[0] != member.String() || ci.GetExpiration() != 86400 {
		t.Fatalf("preview lost mention or expiry: %v", ci)
	}

	replay := c.SendWithClientMessageID(ctx, chat, body, []string{member.String()}, true, true, key)
	if !replay.Success || replay.Outcome != sendOutcomeConfirmed || replay.ID != first.ID {
		t.Fatalf("replay: %+v; first=%+v", replay, first)
	}
	conflict := c.SendWithClientMessageID(ctx, chat, body+" changed", []string{member.String()}, true, true, key)
	if conflict.Outcome != sendOutcomeConflict || conflict.Success {
		t.Fatalf("changed request: %+v", conflict)
	}
	if got := c.SendWithClientMessageID(ctx, chat, body, []string{"invalid"}, true, true, key); got.Outcome != sendOutcomeConflict {
		t.Fatalf("changed mentions: %+v", got)
	}
	if len(*sent) != 1 || groupLookups != 1 || previews != 1 || reads != 1 {
		t.Fatalf("replay repeated work: sends=%d group=%d preview=%d reads=%d", len(*sent), groupLookups, previews, reads)
	}
}

func TestSendWithClientMessageIDUnknownIsNotRetried(t *testing.T) {
	c, _ := newOfflinePairedClient(t, nil)
	claimSendTestAccount(t, c)
	count := 0
	var sendID types.MessageID
	stub(c).waSend = func(_ context.Context, _ types.JID, _ *waProto.Message, extra ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error) {
		count++
		if len(extra) != 1 {
			t.Fatal("keyed send did not pass SendRequestExtra")
		}
		sendID = extra[0].ID
		return whatsmeow.SendResponse{}, errors.New("synthetic transport interruption")
	}
	first := c.SendWithClientMessageID(context.Background(), "447700000001", "hello", nil, false, false, "synthetic-unknown")
	replay := c.SendWithClientMessageID(context.Background(), "447700000001", "hello", nil, false, false, "synthetic-unknown")
	if first.Outcome != sendOutcomeUnknown || replay.Outcome != sendOutcomeUnknown || first.ID != replay.ID || first.ID != string(sendID) || count != 1 {
		t.Fatalf("first=%+v replay=%+v sendID=%q calls=%d", first, replay, sendID, count)
	}
}

func TestSendWithClientMessageIDRequiresVerifiedSession(t *testing.T) {
	c, sent := newOfflinePairedClient(t, nil)
	c.wa.Store.ID = nil
	got := c.SendWithClientMessageID(context.Background(), "447700000001", "hello", nil, false, false, "synthetic-no-owner")
	if got.Outcome != sendOutcomeRefused || got.Success || len(*sent) != 0 {
		t.Fatalf("unverified session: %+v; sends=%d", got, len(*sent))
	}
}

func TestSendWithClientMessageIDRejectsInvalidKeyAndRetainsRefusal(t *testing.T) {
	c, sent := newOfflinePairedClient(t, nil)
	claimSendTestAccount(t, c)
	invalid := c.SendWithClientMessageID(context.Background(), "447700000001", "hello", nil, false, false, " \n ")
	if invalid.Outcome != sendOutcomeRefused || invalid.Message == "" || len(*sent) != 0 {
		t.Fatalf("invalid key: %+v", invalid)
	}
	stub(c).isConnected = func() bool { return false }
	first := c.SendWithClientMessageID(context.Background(), "447700000001", "hello", nil, false, false, "synthetic-refusal")
	stub(c).isConnected = func() bool { return true }
	replay := c.SendWithClientMessageID(context.Background(), "447700000001", "hello", nil, false, false, "synthetic-refusal")
	if first.Outcome != sendOutcomeRefused || replay.Outcome != sendOutcomeRefused || len(*sent) != 0 {
		t.Fatalf("first=%+v replay=%+v sends=%d", first, replay, len(*sent))
	}
}

func TestSendWithClientMessageIDReopenPreservesConfirmedOutcome(t *testing.T) {
	dir := t.TempDir()
	s, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := s.CheckAccount(ctx, "447700000010@s.whatsapp.net", true, false); err != nil {
		t.Fatal(err)
	}
	request := sha256.Sum256([]byte("synthetic-request"))
	keyHash, fingerprint, err := s.HashSendAttempt("synthetic-key", request)
	if err != nil {
		t.Fatal(err)
	}
	attempt, created, err := s.ReserveSendAttempt(ctx, "447700000010@s.whatsapp.net", keyHash, fingerprint, "WA-ID-1", store.MaxSendAttempts)
	if err != nil || !created || attempt.Status != "unknown" {
		t.Fatalf("reserve: attempt=%+v created=%t err=%v", attempt, created, err)
	}
	if err := s.FinishSendAttempt(ctx, "447700000010@s.whatsapp.net", keyHash, "confirmed", "WA-ID-1"); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	reopenedKey, reopenedFingerprint, err := s.HashSendAttempt("synthetic-key", request)
	if err != nil || reopenedKey != keyHash || reopenedFingerprint != fingerprint {
		t.Fatalf("HMAC changed after reopen: key=%t fingerprint=%t err=%v", reopenedKey == keyHash, reopenedFingerprint == fingerprint, err)
	}
	attempt, created, err = s.ReserveSendAttempt(ctx, "447700000010@s.whatsapp.net", keyHash, fingerprint, "WA-ID-2", store.MaxSendAttempts)
	if err != nil || created || attempt.Status != "confirmed" || attempt.MessageID != "WA-ID-1" {
		t.Fatalf("reopen replay: attempt=%+v created=%t err=%v", attempt, created, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, "send-ledger.key")); err != nil {
		t.Fatal(err)
	}
	s, err = store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, _, err := s.HashSendAttempt("synthetic-key", request); err == nil {
		t.Fatal("missing HMAC key did not fail closed for existing attempts")
	}
}

func TestKeyedSendRejectsReplacedKey(t *testing.T) {
	c, sent := newOfflinePairedClient(t, nil)
	claimSendTestAccount(t, c)
	send := func() SendResult {
		return c.SendWithClientMessageID(t.Context(), "447700000001", "hello", nil, false, false, "stable-key")
	}
	if r := send(); !r.Success {
		t.Fatal(r)
	}
	dir := c.store.Dir()
	if err := c.store.Close(); err != nil {
		t.Fatal(err)
	}
	replacement := sha256.Sum256([]byte("other store"))
	if err := os.WriteFile(filepath.Join(dir, "send-ledger.key"), replacement[:], 0600); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	c.store = st
	if r := send(); r.Outcome != "refused" || len(*sent) != 1 {
		t.Fatalf("wrong key: %+v, sends=%d", r, len(*sent))
	}
}

func TestKeyedCancellationAfterAcknowledgement(t *testing.T) {
	c, sent := newOfflinePairedClient(t, nil)
	claimSendTestAccount(t, c)
	seedReadTarget(t, c, "447700000001@s.whatsapp.net")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	original := stub(c).waSend
	stub(c).waSend = func(ctx context.Context, to types.JID, msg *waProto.Message, extra ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error) {
		resp, err := original(ctx, to, msg, extra...)
		cancel()
		return resp, err
	}
	stub(c).markRead = func() error {
		t.Fatal("sent a read receipt after cancellation")
		return nil
	}
	send := func(ctx context.Context) SendResult {
		return c.SendWithClientMessageID(ctx, "447700000001", "hello", nil, true, false, "ack-key")
	}
	first, replay := send(ctx), send(t.Context())
	if !first.Success || first != replay || len(*sent) != 1 {
		t.Fatalf("first=%+v replay=%+v sends=%d", first, replay, len(*sent))
	}
	if m, err := c.store.GetMessageContext(t.Context(), first.ID, 0, 0); err != nil || m.Message.Content != "hello" {
		t.Fatalf("acknowledged send missing: %+v %v", m, err)
	}
}

func seedReadTarget(t *testing.T, c *Client, chat string) {
	t.Helper()
	now := time.Now()
	if err := c.store.StoreChat(chat, "chat", now); err != nil {
		t.Fatal(err)
	}
	if err := c.store.StoreMessage(t.Context(), store.Message{ChatJID: chat, ID: "incoming", Content: "receipt target", Sender: "123", Timestamp: now}, nil, nil, nil, 0); err != nil {
		t.Fatal(err)
	}
}
