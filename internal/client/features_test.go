package client

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/proto/waAdv"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"

	"github.com/sealjay/mcp-whatsapp/internal/ratelimit"
	"github.com/sealjay/mcp-whatsapp/internal/store"
)

// newOfflinePairedClient returns a connected-looking Client with a message
// store, the given limiter and a whatsmeow client whose paired device lives in
// a throwaway sqlstore. It never connects: sends are recorded in the returned
// slice and answered with the IDs SENT-1, SENT-2, ...
func newOfflinePairedClient(t *testing.T, limiter *ratelimit.Limiter) (*Client, *[]sentMessage) {
	t.Helper()
	dir := t.TempDir()
	container, err := sqlstore.New(context.Background(), "sqlite3",
		"file:"+filepath.Join(dir, "whatsapp.db")+"?_foreign_keys=on", waLog.Noop)
	if err != nil {
		t.Fatalf("sqlstore.New: %v", err)
	}
	t.Cleanup(func() { _ = container.Close() })
	device := container.NewDevice()
	device.ID = &types.JID{User: "447700000010", Device: 3, Server: types.DefaultUserServer}
	// Wire the contact and LID stores the way sqlstore does for a paired
	// device, without saving one.
	device.SetAllStores(sqlstore.NewSQLStore(container, *device.ID))
	device.LIDs = container.LIDMap
	device.Initialized = true

	s, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	c := newClientWithStore(t, s)
	c.wa = whatsmeow.NewClient(device, NewStderrLogger("test", "ERROR", false))
	c.limiter = limiter
	stub(c).isConnected = func() bool { return true }
	sent := &[]sentMessage{}
	stub(c).waSend = func(_ context.Context, to types.JID, msg *waProto.Message, extra ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error) {
		var id types.MessageID
		if len(extra) == 1 && extra[0].ID != "" {
			id = extra[0].ID
		} else {
			id = types.MessageID(fmt.Sprintf("SENT-%d", len(*sent)+1))
		}
		*sent = append(*sent, sentMessage{to: to, msg: msg, sendID: id})
		return whatsmeow.SendResponse{ID: id}, nil
	}
	return c, sent
}

type sentMessage struct {
	to     types.JID
	msg    *waProto.Message
	sendID types.MessageID
}

func TestSendReply_GoesThroughRateLimiter(t *testing.T) {
	c, sent := newOfflinePairedClient(t, ratelimit.New(ratelimit.DefaultConfig()))
	ctx := context.Background()
	const chat = "447700000001@s.whatsapp.net"

	if err := c.SendReply(ctx, chat, "a1", "", "first"); err != nil {
		t.Fatalf("first reply: %v", err)
	}
	err := c.SendReply(ctx, chat, "a1", "", "second")
	if err == nil || !strings.Contains(err.Error(), "rate limited") {
		t.Fatalf("second reply within the send interval: err = %v, want rate limited", err)
	}
	if len(*sent) != 1 {
		t.Fatalf("sent %d messages, want 1", len(*sent))
	}

	// The operator override (X-Rate-Limit-Override) still bypasses it.
	if err := c.SendReply(ratelimit.WithBypass(ctx), chat, "a1", "", "third"); err != nil {
		t.Fatalf("reply with the override: %v", err)
	}
}

func TestSendReply_StoresSentReply(t *testing.T) {
	c, _ := newOfflinePairedClient(t, nil)
	ctx := context.Background()

	if err := c.SendReply(ctx, "447700000001@s.whatsapp.net", "a1", "", "see you then"); err != nil {
		t.Fatalf("SendReply: %v", err)
	}
	got, err := c.store.GetMessageContext(ctx, "SENT-1", 1, 1)
	if err != nil {
		t.Fatalf("sent reply not cached: %v", err)
	}
	m := got.Message
	if m.ChatJID != "447700000001@s.whatsapp.net" || m.Content != "see you then" || !m.IsFromMe {
		t.Errorf("cached reply = %+v, want chat 447700000001@s.whatsapp.net, content %q, from me", m, "see you then")
	}
}

func TestSendReply_AcceptsBarePhoneDigits(t *testing.T) {
	c, sent := newOfflinePairedClient(t, nil)

	if err := c.SendReply(context.Background(), "447700000001", "a1", "+447700900002", "ok"); err != nil {
		t.Fatalf("SendReply: %v", err)
	}
	if len(*sent) != 1 {
		t.Fatalf("sent %d messages, want 1", len(*sent))
	}
	if got := (*sent)[0].to.String(); got != "447700000001@s.whatsapp.net" {
		t.Errorf("sent to %s, want 447700000001@s.whatsapp.net", got)
	}
	ci := (*sent)[0].msg.GetExtendedTextMessage().GetContextInfo()
	if ci.GetStanzaID() != "a1" || ci.GetParticipant() != "447700900002@s.whatsapp.net" {
		t.Errorf("quote = {StanzaID %q, Participant %q}, want {a1, 447700900002@s.whatsapp.net}", ci.GetStanzaID(), ci.GetParticipant())
	}
	if got := (*sent)[0].msg.GetExtendedTextMessage().GetText(); got != "ok" {
		t.Errorf("text = %q, want %q", got, "ok")
	}
}

// A malformed chat is rejected before the limiter, so it uses up no budget.
func TestSendReply_RejectsMalformedChat(t *testing.T) {
	c, sent := newOfflinePairedClient(t, ratelimit.New(ratelimit.DefaultConfig()))
	ctx := context.Background()

	err := c.SendReply(ctx, "447 700 000001", "a1", "", "hi")
	if err == nil || !strings.Contains(err.Error(), "invalid chat JID") {
		t.Fatalf("err = %v, want invalid chat JID", err)
	}
	if err := c.SendReply(ctx, "447700000001", "a1", "", "hi"); err != nil {
		t.Fatalf("valid reply after a rejected one: %v", err)
	}
	if len(*sent) != 1 {
		t.Fatalf("sent %d messages, want 1", len(*sent))
	}
}

func TestSendReaction_GoesThroughRateLimiter(t *testing.T) {
	c, sent := newOfflinePairedClient(t, ratelimit.New(ratelimit.DefaultConfig()))
	ctx := context.Background()
	const chat = "447700000001@s.whatsapp.net"
	seedReactionMessage(t, c, "a1", chat, "447700000001", false)
	seedReactionMessage(t, c, "a3", chat, "447700000001", false)

	if err := c.SendReaction(ctx, chat, "a1", "", "👍"); err != nil {
		t.Fatalf("first reaction: %v", err)
	}
	err := c.SendReaction(ctx, chat, "a3", "", "😂")
	if err == nil || !strings.Contains(err.Error(), "rate limited") {
		t.Fatalf("second reaction within the send interval: err = %v, want rate limited", err)
	}
	if len(*sent) != 1 {
		t.Fatalf("sent %d messages, want 1", len(*sent))
	}
	if err := c.SendReaction(ratelimit.WithBypass(ctx), chat, "a3", "", "😂"); err != nil {
		t.Fatalf("reaction with the override: %v", err)
	}
}

func TestSendReaction_CachesOnlyAcknowledgedSend(t *testing.T) {
	c, _ := newOfflinePairedClient(t, nil)
	ctx := context.Background()
	const chat = "447700000001@s.whatsapp.net"
	if err := c.store.CheckAccount(ctx, c.reactionOwner(), true, false); err != nil {
		t.Fatal(err)
	}
	seedReactionMessage(t, c, "target", chat, "447700000001", false)
	stub(c).waSend = func(context.Context, types.JID, *waProto.Message, ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error) {
		return whatsmeow.SendResponse{}, fmt.Errorf("offline failure")
	}
	if err := c.SendReaction(ctx, chat, "target", "", "👍"); err == nil {
		t.Fatal("failed send reported success")
	}
	msgs, err := c.store.ListMessages(ctx, store.ListMessagesParams{ChatJID: chat, IncludeContext: false})
	if err != nil || len(msgs) != 1 || len(msgs[0].Reactions) != 0 {
		t.Fatalf("failed send changed cache: %+v, %v", msgs, err)
	}
	stub(c).waSend = func(context.Context, types.JID, *waProto.Message, ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error) {
		return whatsmeow.SendResponse{ID: "ack", Timestamp: time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)}, nil
	}
	if err := c.SendReaction(ctx, chat, "target", "", "👍"); err != nil {
		t.Fatal(err)
	}
	msgs, err = c.store.ListMessages(ctx, store.ListMessagesParams{ChatJID: chat, IncludeContext: false})
	if err != nil || len(msgs) != 1 || len(msgs[0].Reactions) != 1 || !msgs[0].Reactions[0].ByMe {
		t.Fatalf("acknowledged send not cached: %+v, %v", msgs, err)
	}
}

func TestLiveReactionUsesObservedSenderNotInnerKey(t *testing.T) {
	c, _ := newOfflinePairedClient(t, nil)
	ctx := context.Background()
	owner := c.reactionOwner()
	if err := c.store.CheckAccount(ctx, owner, true, false); err != nil {
		t.Fatal(err)
	}
	chat, _ := types.ParseJID("447700000001@s.whatsapp.net")
	at := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	if err := c.store.StoreChat(chat.String(), "Synthetic", at); err != nil {
		t.Fatal(err)
	}
	if err := c.store.StoreMessage(ctx, store.Message{ID: "target", ChatJID: chat.String(), Sender: "447700000001", Content: "target", Timestamp: at}, nil, nil, nil, 0); err != nil {
		t.Fatal(err)
	}
	peer, _ := types.ParseJID("447700000001@s.whatsapp.net")
	c.handleMessage(&events.Message{Info: types.MessageInfo{MessageSource: types.MessageSource{Chat: chat, Sender: peer}, ID: "peer-reaction", Timestamp: at.Add(time.Second)}, Message: &waProto.Message{ReactionMessage: &waProto.ReactionMessage{Key: &waProto.MessageKey{RemoteJID: proto.String(owner), ID: proto.String("target"), FromMe: proto.Bool(true)}, Text: proto.String("👍")}}})
	msgs, err := c.store.ListMessages(ctx, store.ListMessagesParams{ChatJID: chat.String(), IncludeContext: false})
	if err != nil || len(msgs) != 1 || len(msgs[0].Reactions) != 1 || msgs[0].Reactions[0].ByMe {
		t.Fatalf("spoofed inner key changed self identity: %+v, %v", msgs, err)
	}
	self, _ := types.ParseJID(owner)
	c.handleMessage(&events.Message{Info: types.MessageInfo{MessageSource: types.MessageSource{Chat: chat, Sender: self, IsFromMe: true}, ID: "self-reaction", Timestamp: at.Add(2 * time.Second)}, Message: &waProto.Message{ReactionMessage: &waProto.ReactionMessage{Key: &waProto.MessageKey{RemoteJID: proto.String(chat.String()), ID: proto.String("target"), FromMe: proto.Bool(false)}, Text: proto.String("❤️")}}})
	msgs, err = c.store.ListMessages(ctx, store.ListMessagesParams{ChatJID: chat.String(), IncludeContext: false})
	if err != nil || len(msgs) != 1 || len(msgs[0].Reactions) != 2 {
		t.Fatalf("live reactions = %+v, %v", msgs, err)
	}
	for _, reaction := range msgs[0].Reactions {
		if reaction.Emoji == "❤️" && !reaction.ByMe {
			t.Fatalf("outer self sender was not trusted: %+v", reaction)
		}
	}
}

func TestSendReaction_AcceptsBarePhoneDigits(t *testing.T) {
	c, sent := newOfflinePairedClient(t, nil)
	ctx := context.Background()
	seedReactionMessage(t, c, "a1", "447700000001@s.whatsapp.net", "447700000001", false)

	if err := c.SendReaction(ctx, "447700000001", "a1", "", "👍"); err != nil {
		t.Fatalf("direct-chat reaction: %v", err)
	}
	if err := c.SendReaction(ctx, "120363025246125486@g.us", "g1", "447700900002", "👍"); err != nil {
		t.Fatalf("group reaction: %v", err)
	}
	if len(*sent) != 2 {
		t.Fatalf("sent %d messages, want 2", len(*sent))
	}

	direct := (*sent)[0].msg.GetReactionMessage().GetKey()
	if (*sent)[0].to.String() != "447700000001@s.whatsapp.net" || direct.GetRemoteJID() != "447700000001@s.whatsapp.net" {
		t.Errorf("direct reaction to %s with key chat %q, want 447700000001@s.whatsapp.net", (*sent)[0].to, direct.GetRemoteJID())
	}
	group := (*sent)[1].msg.GetReactionMessage().GetKey()
	if group.GetParticipant() != "447700900002@s.whatsapp.net" || group.GetID() != "g1" {
		t.Errorf("group reaction key = {Participant %q, ID %q}, want {447700900002@s.whatsapp.net, g1}", group.GetParticipant(), group.GetID())
	}
}

func TestSendReaction_UncachedTargetRequiresSender(t *testing.T) {
	c, sent := newOfflinePairedClient(t, nil)
	err := c.SendReaction(context.Background(), "447700000001", "uncached", "", "👍")
	if err == nil || !strings.Contains(err.Error(), "pass sender_jid explicitly") {
		t.Fatalf("SendReaction error = %v, want actionable cache-miss error", err)
	}
	if len(*sent) != 0 {
		t.Fatalf("sent %d reactions for an uncached target", len(*sent))
	}
	if err := c.SendReaction(context.Background(), "447700000001", "uncached", "447700000001", "👍"); err != nil {
		t.Fatalf("SendReaction with explicit sender: %v", err)
	}
}

func seedReactionMessage(t *testing.T, c *Client, id, chat, sender string, fromMe bool) {
	t.Helper()
	if err := c.store.StoreChat(chat, "test", time.Now().UTC()); err != nil {
		t.Fatalf("seed chat: %v", err)
	}
	if err := c.store.StoreMessage(context.Background(), store.Message{
		ID: id, ChatJID: chat, Sender: sender, Content: "target", Timestamp: time.Now().UTC(), IsFromMe: fromMe,
	}, nil, nil, nil, 0); err != nil {
		t.Fatalf("seed message: %v", err)
	}
}

func TestSendReaction_InferredParticipantUsesGroupAddressingMode(t *testing.T) {
	const (
		pnGroup  = "120363025246125486@g.us"
		lidGroup = "120363025246125487@g.us"
		pn       = "447700900002"
		lidUser  = "99887766"
	)
	c, sent := newOfflinePairedClient(t, nil)
	seedReactionMessage(t, c, "pn-message", pnGroup, pn, false)
	seedReactionMessage(t, c, "pn-unresolved-lid", pnGroup, lidUser, false)
	seedReactionMessage(t, c, "lid-message", lidGroup, pn, false)
	lid := types.NewJID(lidUser, types.HiddenUserServer)
	c.wa.Store.LIDs = &fakeLIDStore{
		byPN:  map[types.JID]types.JID{types.NewJID(pn, types.DefaultUserServer): lid},
		byLID: map[types.JID]types.JID{lid: types.NewJID(pn, types.DefaultUserServer)},
	}
	stub(c).groupInfo = func(_ context.Context, group types.JID) (*types.GroupInfo, error) {
		mode := types.AddressingModePN
		if group.String() == lidGroup {
			mode = types.AddressingModeLID
		}
		return &types.GroupInfo{JID: group, AddressingMode: mode}, nil
	}

	for _, target := range []struct {
		id, group string
	}{
		{"pn-message", pnGroup},
		{"pn-unresolved-lid", pnGroup},
		{"lid-message", lidGroup},
	} {
		if err := c.SendReaction(context.Background(), target.group, target.id, "", "👍"); err != nil {
			t.Fatalf("%s: %v", target.id, err)
		}
	}
	if len(*sent) != 3 {
		t.Fatalf("sent %d reactions, want 3", len(*sent))
	}
	for i, target := range []struct {
		group, participant string
	}{
		{pnGroup, pn + "@s.whatsapp.net"},
		{pnGroup, pn + "@s.whatsapp.net"},
		{lidGroup, lid.String()},
	} {
		message := (*sent)[i]
		key := message.msg.GetReactionMessage().GetKey()
		if message.to.String() != target.group || key.GetRemoteJID() != target.group ||
			key.GetParticipant() != target.participant || key.GetFromMe() {
			t.Errorf("reaction key = %+v sent to %s; want remote %s, participant %s, fromMe false",
				key, message.to, target.group, target.participant)
		}
	}
}

func TestSendReaction_InferredLIDParticipantRequiresUnambiguousMapping(t *testing.T) {
	const (
		group = "120363025246125487@g.us"
		pn    = "447700900002"
	)
	for _, tc := range []struct {
		name string
		lids *fakeLIDStore
	}{
		{name: "missing mapping", lids: &fakeLIDStore{}},
		{
			name: "ambiguous mappings",
			lids: &fakeLIDStore{
				byPN: map[types.JID]types.JID{
					types.NewJID(pn, types.DefaultUserServer):             types.NewJID("11111111", types.HiddenUserServer),
					types.NewJID("447700900099", types.DefaultUserServer): types.NewJID(pn, types.HiddenUserServer),
				},
				byLID: map[types.JID]types.JID{
					types.NewJID("11111111", types.HiddenUserServer): types.NewJID(pn, types.DefaultUserServer),
					types.NewJID(pn, types.HiddenUserServer):         types.NewJID("447700900099", types.DefaultUserServer),
				},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, sent := newOfflinePairedClient(t, nil)
			seedReactionMessage(t, c, "group-message", group, pn, false)
			c.wa.Store.LIDs = tc.lids
			stub(c).groupInfo = func(_ context.Context, jid types.JID) (*types.GroupInfo, error) {
				return &types.GroupInfo{JID: jid, AddressingMode: types.AddressingModeLID}, nil
			}

			err := c.SendReaction(context.Background(), group, "group-message", "", "👍")
			if err == nil || !strings.Contains(err.Error(), "pass sender_jid explicitly") {
				t.Fatalf("SendReaction error = %v, want actionable mapping error", err)
			}
			if len(*sent) != 0 {
				t.Fatalf("sent %d reactions despite unresolved participant", len(*sent))
			}
		})
	}
}

func TestSendReaction_UsesMappedDirectChatAliasForCacheLookup(t *testing.T) {
	const (
		alias = "99887766@lid"
		phone = "447700000001@s.whatsapp.net"
	)
	c, sent := newOfflinePairedClient(t, nil)
	c.store = newTestStoreWithLIDMap(t, map[string]string{"99887766": "447700000001"})
	seedReactionMessage(t, c, "direct-message", phone, "447700000001", false)

	if err := c.SendReaction(context.Background(), alias, "direct-message", "", "👍"); err != nil {
		t.Fatalf("SendReaction: %v", err)
	}
	key := (*sent)[0].msg.GetReactionMessage().GetKey()
	if (*sent)[0].to.String() != alias || key.GetRemoteJID() != alias || key.GetFromMe() {
		t.Errorf("reaction sent to %s with key %+v, want outbound chat %s and an incoming target", (*sent)[0].to, key, alias)
	}
}

func TestSendReaction_ExplicitSenderTakesPrecedence(t *testing.T) {
	const group = "120363025246125486@g.us"
	c, sent := newOfflinePairedClient(t, nil)
	seedReactionMessage(t, c, "cached-message", group, "447700000001", false)
	if err := c.SendReaction(context.Background(), group, "cached-message", "447700000099", "👍"); err != nil {
		t.Fatalf("SendReaction: %v", err)
	}
	key := (*sent)[0].msg.GetReactionMessage().GetKey()
	if key.GetFromMe() || key.GetParticipant() != "447700000099@s.whatsapp.net" {
		t.Errorf("explicit sender reaction key = %+v, want participant 447700000099@s.whatsapp.net and fromMe false", key)
	}
}

func TestSendReaction_InferredOwnGroupMessageKeepsFromMe(t *testing.T) {
	const group = "120363025246125486@g.us"
	c, sent := newOfflinePairedClient(t, nil)
	seedReactionMessage(t, c, "own-message", group, "447700000010", true)
	if err := c.SendReaction(context.Background(), group, "own-message", "", "👍"); err != nil {
		t.Fatalf("SendReaction: %v", err)
	}
	key := (*sent)[0].msg.GetReactionMessage().GetKey()
	if !key.GetFromMe() || key.GetParticipant() != "" {
		t.Errorf("own-message reaction key = %+v, want fromMe true with no participant", key)
	}
}

func TestSendReplyAndReaction_NotConnected(t *testing.T) {
	c, sent := newOfflinePairedClient(t, nil)
	stub(c).isConnected = c.wa.IsConnected // never connected
	assertNotConnected(t, c.SendReply(context.Background(), "447700000001", "a1", "", "hi"))
	assertNotConnected(t, c.SendReaction(context.Background(), "447700000001", "a1", "", "👍"))
	if len(*sent) != 0 {
		t.Fatalf("sent %d messages while not connected, want 0", len(*sent))
	}
}

// assertRateLimited checks that a second send within the send interval was
// refused by the limiter, sent nothing, and that the override still sends.
func assertRateLimited(t *testing.T, sent *[]sentMessage, send func(context.Context) SendResult) {
	t.Helper()
	ctx := context.Background()
	if r := send(ctx); !r.Success {
		t.Fatalf("first send: %s", r.Message)
	}
	r := send(ctx)
	if r.Success || !strings.Contains(r.Message, "rate limited") {
		t.Fatalf("second send within the send interval: %+v, want rate limited", r)
	}
	if len(*sent) != 1 {
		t.Fatalf("sent %d messages, want 1", len(*sent))
	}
	if r := send(ratelimit.WithBypass(ctx)); !r.Success {
		t.Fatalf("send with the override: %s", r.Message)
	}
	if len(*sent) != 2 {
		t.Fatalf("sent %d messages, want 2", len(*sent))
	}
}

func TestSendPoll_GoesThroughRateLimiter(t *testing.T) {
	c, sent := newOfflinePairedClient(t, ratelimit.New(ratelimit.DefaultConfig()))
	assertRateLimited(t, sent, func(ctx context.Context) SendResult {
		return c.SendPoll(ctx, "447700000001", "Lunch?", []string{"Yes", "No"}, 1)
	})
	if (*sent)[0].msg.GetPollCreationMessageV3() == nil && (*sent)[0].msg.GetPollCreationMessage() == nil {
		t.Errorf("sent %v, want a poll", (*sent)[0].msg)
	}
}

func TestSendPollVote_GoesThroughRateLimiter(t *testing.T) {
	c, sent := newOfflinePairedClient(t, ratelimit.New(ratelimit.DefaultConfig()))
	ctx := context.Background()
	const chat = "447700000001@s.whatsapp.net"
	// A poll received from 447700000001: its cached row and the message
	// secret BuildPollVote encrypts the vote with.
	if err := c.store.StoreChat(chat, "Alex", time.Now()); err != nil {
		t.Fatalf("StoreChat: %v", err)
	}
	if err := c.store.StoreMessage(ctx, store.Message{
		ID: "POLL-1", ChatJID: chat, Sender: "447700000001", Content: "Lunch?", Timestamp: time.Now(),
	}, nil, nil, nil, 0); err != nil {
		t.Fatalf("StoreMessage: %v", err)
	}
	if err := c.store.StorePollMetadata(ctx, "POLL-1", chat, []string{"Yes", "No"}); err != nil {
		t.Fatal(err)
	}
	// Message secrets belong to a saved device row.
	c.wa.Store.Account = &waAdv.ADVSignedDeviceIdentity{Details: []byte{}, AccountSignature: make([]byte, 64), AccountSignatureKey: make([]byte, 32), DeviceSignature: make([]byte, 64)}
	if err := c.wa.Store.Save(ctx); err != nil {
		t.Fatalf("save device: %v", err)
	}
	pollSender := types.NewJID("447700000001", types.DefaultUserServer)
	if err := c.wa.Store.MsgSecrets.PutMessageSecret(ctx, pollSender, pollSender, "POLL-1", make([]byte, 32)); err != nil {
		t.Fatalf("PutMessageSecret: %v", err)
	}

	assertRateLimited(t, sent, func(ctx context.Context) SendResult {
		return c.SendPollVote(ctx, chat, "POLL-1", []string{"Yes"})
	})
	if (*sent)[0].msg.GetPollUpdateMessage() == nil {
		t.Errorf("sent %v, want a poll vote", (*sent)[0].msg)
	}
}

func TestSendPollVote_SelfCreatedPollSetsFromMeAndUpdatesLocalTally(t *testing.T) {
	c, sent := newOfflinePairedClient(t, nil)
	ctx := context.Background()
	const chat = "447700000001@s.whatsapp.net"

	c.waClient().Store.Account = &waAdv.ADVSignedDeviceIdentity{
		Details:             []byte{},
		AccountSignature:    make([]byte, 64),
		AccountSignatureKey: make([]byte, 32),
		DeviceSignature:     make([]byte, 64),
	}
	if err := c.waClient().Store.Save(ctx); err != nil {
		t.Fatalf("save device: %v", err)
	}

	// Send a poll ourselves so messages.is_from_me = 1 and poll metadata exists.
	pollRes := c.SendPoll(ctx, chat, "Lunch?", []string{"Yes", "No"}, 1)
	if !pollRes.Success {
		t.Fatalf("SendPoll failed: %s", pollRes.Message)
	}
	chatJID, err := types.ParseJID(chat)
	if err != nil {
		t.Fatalf("ParseJID: %v", err)
	}
	ownSender := c.waClient().Store.ID.ToNonAD()
	if err := c.waClient().Store.MsgSecrets.PutMessageSecret(ctx, chatJID, ownSender, pollRes.ID, make([]byte, 32)); err != nil {
		t.Fatalf("PutMessageSecret: %v", err)
	}

	for _, selections := range [][]string{{"Other"}, {"Yes", "Yes"}, {"Yes", "No"}} {
		if res := c.SendPollVote(ctx, chat, pollRes.ID, selections); res.Success || len(*sent) != 1 {
			t.Fatalf("invalid vote was sent for selections %v: %+v", selections, res)
		}
	}
	voteRes := c.SendPollVote(ctx, chat, pollRes.ID, []string{"Yes"})
	if !voteRes.Success {
		t.Fatalf("SendPollVote failed: %s", voteRes.Message)
	}
	if len(*sent) != 2 {
		t.Fatalf("sent %d messages, want 2 (poll + vote)", len(*sent))
	}
	voteMsg := (*sent)[1].msg.GetPollUpdateMessage()
	if voteMsg == nil {
		t.Fatalf("second sent message is not a PollUpdateMessage")
	}
	if !voteMsg.GetPollCreationMessageKey().GetFromMe() {
		t.Errorf("PollCreationMessageKey.FromMe = false, want true for self-created poll")
	}

	results, err := c.GetPollResults(ctx, chat, pollRes.ID)
	if err != nil {
		t.Fatalf("GetPollResults: %v", err)
	}
	if results.Tally["Yes"] != 1 || results.Tally["No"] != 0 {
		t.Errorf("tally after SendPollVote = %+v, want Yes=1 No=0", results.Tally)
	}

	// Re-casting replaces the previous vote in the local tally.
	recastRes := c.SendPollVote(ctx, chat, pollRes.ID, []string{"No"})
	if !recastRes.Success {
		t.Fatalf("second SendPollVote failed: %s", recastRes.Message)
	}
	results, err = c.GetPollResults(ctx, chat, pollRes.ID)
	if err != nil {
		t.Fatalf("GetPollResults after recast: %v", err)
	}
	if results.Tally["Yes"] != 0 || results.Tally["No"] != 1 {
		t.Errorf("tally after recast = %+v, want Yes=0 No=1", results.Tally)
	}
}

func TestSendContactCard_GoesThroughRateLimiter(t *testing.T) {
	c, sent := newOfflinePairedClient(t, ratelimit.New(ratelimit.DefaultConfig()))
	assertRateLimited(t, sent, func(ctx context.Context) SendResult {
		return c.SendContactCard(ctx, "447700000001", "Alex Example", "+447700900002", "")
	})
	if got := (*sent)[0].msg.GetContactMessage().GetDisplayName(); got != "Alex Example" {
		t.Errorf("contact card display name = %q, want %q", got, "Alex Example")
	}
}

func TestSendPollVoteUsesVerifiedLIDWireIdentity(t *testing.T) {
	ctx := context.Background()
	peerPN := types.NewJID("447700000001", types.DefaultUserServer)
	peerLID := types.NewJID("99887766", types.HiddenUserServer)
	group := types.NewJID("120363025246125486", types.GroupServer)

	for _, tc := range []struct {
		name                    string
		requested, wire, cached types.JID
		sender                  types.JID
		currentMode             types.AddressingMode
		wantParticipant         string
	}{
		{name: "direct LID", requested: peerLID, wire: peerLID, cached: peerPN, sender: peerLID},
		{name: "direct phone alias", requested: peerPN, wire: peerLID, cached: peerPN, sender: peerLID},
		{name: "LID group", requested: group, wire: group, cached: group, sender: peerLID, currentMode: types.AddressingModeLID, wantParticipant: peerLID.String()},
		{name: "historical phone poll in LID group", requested: group, wire: group, cached: group, sender: peerPN, currentMode: types.AddressingModeLID, wantParticipant: peerPN.String()},
		{name: "historical LID poll in phone group", requested: group, wire: group, cached: group, sender: peerLID, currentMode: types.AddressingModePN, wantParticipant: peerLID.String()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, sent := newOfflinePairedClient(t, nil)
			device := c.waClient().Store
			device.LID = types.NewJID("99887777", types.HiddenUserServer)
			device.Account = &waAdv.ADVSignedDeviceIdentity{
				Details:             []byte{},
				AccountSignature:    make([]byte, 64),
				AccountSignatureKey: make([]byte, 32),
				DeviceSignature:     make([]byte, 64),
			}
			if err := device.Save(ctx); err != nil {
				t.Fatal(err)
			}
			if err := device.LIDs.PutLIDMapping(ctx, peerLID, peerPN); err != nil {
				t.Fatal(err)
			}
			stub(c).groupInfo = func(_ context.Context, jid types.JID) (*types.GroupInfo, error) {
				return &types.GroupInfo{JID: jid, AddressingMode: tc.currentMode}, nil
			}
			const pollID = "POLL-LID"
			seedReactionMessage(t, c, pollID, tc.cached.String(), peerPN.User, false)
			if err := c.store.StorePollMetadata(ctx, pollID, tc.cached.String(), []string{"Yes", "No"}); err != nil {
				t.Fatal(err)
			}
			if err := device.MsgSecrets.PutMessageSecret(ctx, tc.wire, tc.sender, pollID, make([]byte, 32)); err != nil {
				t.Fatal(err)
			}

			res := c.SendPollVote(ctx, tc.requested.String(), pollID, []string{"Yes"})
			if !res.Success || len(*sent) != 1 {
				t.Fatalf("vote not dispatched exactly once: %+v, sent %d", res, len(*sent))
			}
			delivery := (*sent)[0]
			key := delivery.msg.GetPollUpdateMessage().GetPollCreationMessageKey()
			if key == nil || delivery.to != tc.wire || key.GetRemoteJID() != tc.wire.String() ||
				key.GetParticipant() != tc.wantParticipant || key.GetFromMe() {
				t.Fatalf("wrong wire identity: target %s, key %v", delivery.to, key)
			}
			results, err := c.GetPollResults(ctx, tc.cached.String(), pollID)
			if err != nil {
				t.Fatal(err)
			}
			if results.Tally["Yes"] != 1 {
				t.Fatalf("cached tally = %v, want Yes=1", results.Tally)
			}
			if tc.requested == peerPN {
				if err := device.MsgSecrets.PutMessageSecret(ctx, peerPN, peerPN, pollID, make([]byte, 32)); err != nil {
					t.Fatal(err)
				}
				if res := c.SendPollVote(ctx, tc.requested.String(), pollID, []string{"No"}); res.Success || len(*sent) != 1 {
					t.Fatalf("vote with conflicting stored identity was dispatched: %+v, sent %d", res, len(*sent))
				}
			}
		})
	}
}

func TestTextSendLostAcknowledgement(t *testing.T) {
	c, _ := newOfflinePairedClient(t, nil)
	attempts := 0
	stub(c).waSend = func(context.Context, types.JID, *waProto.Message, ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error) {
		attempts++
		return whatsmeow.SendResponse{}, fmt.Errorf("private transport detail: %w", context.DeadlineExceeded)
	}
	to := types.NewJID("447700900001", types.DefaultUserServer)
	r := c.sendPrepared(t.Context(), c.waClient(), to, SendMediaOptions{Recipient: to.String(), Caption: "test"}, false)
	if attempts != 1 || r.Success || r.ID != "" || r.Message != "WhatsApp send outcome is unknown. Check the chat before trying again." {
		t.Fatalf("attempts=%d: %+v", attempts, r)
	}
	t.Logf("%d send attempt: %s", attempts, r.Message)
}

func TestReactionOrderingWithinSecond(t *testing.T) {
	c, _ := newOfflinePairedClient(t, nil)
	owner := c.reactionOwner()
	ctx := t.Context()
	if err := c.store.CheckAccount(ctx, owner, true, false); err != nil {
		t.Fatal(err)
	}
	chat, _ := types.ParseJID("447700000001@s.whatsapp.net")
	seedReactionMessage(t, c, "target", chat.String(), chat.User, false)
	at := time.Unix(1800000000, 0)
	for i, emoji := range []string{"👍", "", "❤️"} {
		r := &waProto.ReactionMessage{Key: &waProto.MessageKey{ID: proto.String("target")}, Text: proto.String(emoji), SenderTimestampMS: proto.Int64(at.UnixMilli() + int64(i+1)*100)}
		c.handleMessage(&events.Message{Info: types.MessageInfo{MessageSource: types.MessageSource{Chat: chat, IsFromMe: true}, ID: fmt.Sprintf("r%d", i), Timestamp: at}, Message: &waProto.Message{ReactionMessage: r}})
	}
	// Older history must not undo the later re-addition.
	if err := c.store.RecordReaction(ctx, owner, chat.String(), "target", owner, "👍", at.Add(150*time.Millisecond), "old"); err != nil {
		t.Fatal(err)
	}
	msgs, err := c.store.ListMessages(ctx, store.ListMessagesParams{ChatJID: chat.String(), IncludeContext: false})
	if err != nil || len(msgs) != 1 || len(msgs[0].Reactions) != 1 || msgs[0].Reactions[0].Emoji != "❤️" {
		t.Fatalf("same-second reaction ordering: %+v, %v", msgs, err)
	}
}
