package client

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waCommon"
	waE2E "go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waWeb"
	wmstore "go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"

	"github.com/sealjay/mcp-whatsapp/internal/security"
	"github.com/sealjay/mcp-whatsapp/internal/store"
)

const (
	recoveryShopUser  = "447700900321"
	recoveryShopLID   = "77665544"
	recoveryOtherUser = "447700900654"
	recoveryGroupUser = "120363000000000077"
	recoveryMsgID     = "3EB0RECOVER0001"
)

var (
	recoveryShop  = types.NewJID(recoveryShopUser, types.DefaultUserServer)
	recoveryShopL = types.NewJID(recoveryShopLID, types.HiddenUserServer)
	recoveryOther = types.NewJID(recoveryOtherUser, types.DefaultUserServer)
	recoveryGroup = types.NewJID(recoveryGroupUser, types.GroupServer)
)

// syncBuffer is a log sink that the request goroutine and the test can use
// at the same time.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// waitLog waits for the request goroutine to log want.
func waitLog(t *testing.T, logs *syncBuffer, want string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(logs.String(), want) {
		if time.Now().After(deadline) {
			t.Fatalf("log never contained %q:\n%s", want, logs.String())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// sentRecovery is one request captured from the waSend seam.
type sentRecovery struct {
	to    types.JID
	msg   *waE2E.Message
	extra whatsmeow.SendRequestExtra
}

// newRecoveryTestClient returns a logged-in client with recovery on for the
// shop's direct chat and recoveryGroup. Sends are captured, not made.
func newRecoveryTestClient(t *testing.T) (*Client, *syncBuffer, chan sentRecovery) {
	t.Helper()
	s := newTestStoreWithLIDMap(t, map[string]string{recoveryShopLID: recoveryShopUser})
	own := types.NewADJID(historyOwnPhone, 0, 12)
	var buf syncBuffer
	sent := make(chan sentRecovery, 8)
	var n atomic.Int32
	c := &Client{
		store:          s,
		log:            &stderrLogger{out: &buf, mod: "test", min: logLevelToInt["DEBUG"]},
		redactor:       &security.Redactor{},
		sessionBinding: sessionBinding{wa: whatsmeow.NewClient(&wmstore.Device{ID: &own}, NewStderrLogger("wa", "ERROR", false))},
		recovery:       newRecoveryTracker(RecoveryConfig{Chats: []string{recoveryShop.String(), recoveryGroup.String()}}),
	}
	c.recoveryID = func() types.MessageID {
		return types.MessageID(fmt.Sprintf("REQ-%d", n.Add(1)))
	}
	fb := stub(c)
	fb.waSend = func(_ context.Context, to types.JID, msg *waE2E.Message, extra ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error) {
		var e whatsmeow.SendRequestExtra
		if len(extra) > 0 {
			e = extra[0]
		}
		sent <- sentRecovery{to: to, msg: msg, extra: e}
		return whatsmeow.SendResponse{ID: e.ID}, nil
	}
	fb.groupInfo = func(context.Context, types.JID) (*types.GroupInfo, error) {
		return &types.GroupInfo{}, nil
	}
	// Named chats keep handleMessage off whatsmeow's contact store.
	for _, chat := range []types.JID{recoveryShop, recoveryOther, recoveryGroup} {
		if err := s.StoreChat(chat.String(), "Chat "+chat.User, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	return c, &buf, sent
}

func placeholder(chat, sender types.JID, id types.MessageID, kind events.UnavailableType) *events.UndecryptableMessage {
	return &events.UndecryptableMessage{
		Info: types.MessageInfo{
			MessageSource: types.MessageSource{Chat: chat, Sender: sender, IsGroup: chat.Server == types.GroupServer},
			ID:            id,
			Timestamp:     time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC),
		},
		IsUnavailable:   true,
		UnavailableType: kind,
	}
}

func waitSent(t *testing.T, sent chan sentRecovery, logs *syncBuffer) sentRecovery {
	t.Helper()
	select {
	case s := <-sent:
		waitLog(t, logs, "Asked the phone to resend")
		return s
	case <-time.After(5 * time.Second):
		t.Fatal("no recovery request was sent")
		return sentRecovery{}
	}
}

func assertNothingSent(t *testing.T, sent chan sentRecovery) {
	t.Helper()
	select {
	case s := <-sent:
		t.Fatalf("unexpected recovery request: %+v", s)
	case <-time.After(100 * time.Millisecond):
	}
}

// resent builds the event whatsmeow dispatches for the phone's answer: a
// WebMessageInfo parsed with ParseWebMessage, tagged with the request ID.
func resent(t *testing.T, c *Client, reqID types.MessageID, chat types.JID, participant string, id types.MessageID, msg *waE2E.Message) *events.Message {
	t.Helper()
	key := &waCommon.MessageKey{RemoteJID: proto.String(chat.String()), ID: proto.String(id), FromMe: proto.Bool(false)}
	if participant != "" {
		key.Participant = proto.String(participant)
	}
	evt, err := c.wa.ParseWebMessage(types.EmptyJID, &waWeb.WebMessageInfo{
		Key:              key,
		Message:          msg,
		MessageTimestamp: proto.Uint64(uint64(time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC).Unix())),
	})
	if err != nil {
		t.Fatal(err)
	}
	evt.UnavailableRequestID = reqID
	return evt
}

func textMsg(s string) *waE2E.Message { return &waE2E.Message{Conversation: proto.String(s)} }

func isCached(t *testing.T, s *store.Store, id string) bool {
	t.Helper()
	_, err := s.GetMessageContext(context.Background(), id, 0, 0)
	return err == nil
}

// The full path: a placeholder in a listed chat is requested from the
// account's own phone with the reserved ID, and the phone's answer is stored
// once.
func TestRecoveryRequestsAndStoresOnce(t *testing.T) {
	c, logs, sent := newRecoveryTestClient(t)
	c.handleUnavailable(placeholder(recoveryShop, recoveryShop, recoveryMsgID, events.UnavailableTypeUnknown))
	req := waitSent(t, sent, logs)

	if want := types.NewJID(historyOwnPhone, types.DefaultUserServer); req.to != want {
		t.Errorf("request sent to %s, want the account's own JID %s", req.to, want)
	}
	if !req.extra.Peer || req.extra.ID != "REQ-1" {
		t.Errorf("request extra = %+v, want a peer message with the reserved ID", req.extra)
	}
	resend := req.msg.GetProtocolMessage().GetPeerDataOperationRequestMessage()
	if resend.GetPeerDataOperationRequestType() != waE2E.PeerDataOperationRequestType_PLACEHOLDER_MESSAGE_RESEND ||
		len(resend.GetPlaceholderMessageResendRequest()) != 1 {
		t.Fatalf("request is not one placeholder resend: %v", req.msg)
	}
	key := resend.GetPlaceholderMessageResendRequest()[0].GetMessageKey()
	if key.GetRemoteJID() != recoveryShop.String() || key.GetID() != recoveryMsgID || key.GetFromMe() {
		t.Errorf("request key = %v", key)
	}

	c.handleLiveMessage(resent(t, c, "REQ-1", recoveryShop, "", recoveryMsgID, textMsg("Your order has shipped")))
	if got := cachedMessage(t, c.store, recoveryMsgID).Content; got != "Your order has shipped" {
		t.Fatalf("recovered content = %q", got)
	}

	// A second answer to the same request is not accepted.
	c.handleLiveMessage(resent(t, c, "REQ-1", recoveryShop, "", recoveryMsgID, textMsg("changed")))
	if got := cachedMessage(t, c.store, recoveryMsgID).Content; got != "Your order has shipped" {
		t.Fatalf("second answer changed the message to %q", got)
	}
	assertLogIncludes(t, logs.String(), "Asked the phone to resend", "Recovered a message", errRecoveryUnrequested.Error())
	assertLogExcludes(t, logs.String(), recoveryMsgID, "REQ-1", "Your order", recoveryShopUser, recoveryShopLID)
}

// The listed phone-number chat matches a placeholder addressed by LID, and
// an answer in the other form still matches the request.
func TestRecoveryMatchesPNAndLIDForms(t *testing.T) {
	c, logs, sent := newRecoveryTestClient(t)
	c.handleUnavailable(placeholder(recoveryShopL, recoveryShopL, recoveryMsgID, events.UnavailableTypeUnknown))
	waitSent(t, sent, logs)
	c.handleLiveMessage(resent(t, c, "REQ-1", recoveryShop, "", recoveryMsgID, textMsg("hello")))
	if !isCached(t, c.store, recoveryMsgID) {
		t.Fatal("answer in the phone-number form was not stored")
	}
}

func TestRecoveryRefusals(t *testing.T) {
	ephemeral := func(context.Context, types.JID) (*types.GroupInfo, error) {
		return &types.GroupInfo{GroupEphemeral: types.GroupEphemeral{IsEphemeral: true, DisappearingTimer: 86400}}, nil
	}
	failing := func(context.Context, types.JID) (*types.GroupInfo, error) { return nil, errors.New("offline") }
	fromMe := placeholder(recoveryShop, recoveryShop, recoveryMsgID, events.UnavailableTypeUnknown)
	fromMe.Info.IsFromMe = true
	notUnavailable := placeholder(recoveryShop, recoveryShop, recoveryMsgID, events.UnavailableTypeUnknown)
	notUnavailable.IsUnavailable = false

	cases := []struct {
		name  string
		evt   *events.UndecryptableMessage
		setup func(*Client)
		want  string
	}{
		{"off", placeholder(recoveryShop, recoveryShop, recoveryMsgID, ""), func(c *Client) { c.recovery = nil }, "Message unavailable on this device"},
		{"view once", placeholder(recoveryShop, recoveryShop, recoveryMsgID, events.UnavailableTypeViewOnce), nil, errRecoveryType.Error()},
		{"sender drop", placeholder(recoveryShop, recoveryShop, recoveryMsgID, events.UnavailableTypeSenderDrop), nil, errRecoveryType.Error()},
		{"unknown future type", placeholder(recoveryShop, recoveryShop, recoveryMsgID, "something_new"), nil, errRecoveryType.Error()},
		{"from me", fromMe, nil, errRecoveryFromMe.Error()},
		{"unlisted chat", placeholder(recoveryOther, recoveryOther, recoveryMsgID, ""), nil, errRecoveryChatUnlisted.Error()},
		{"broadcast", placeholder(types.StatusBroadcastJID, recoveryShop, recoveryMsgID, ""), nil, errRecoveryChatKind.Error()},
		{"disappearing group", placeholder(recoveryGroup, recoveryShop, recoveryMsgID, ""), func(c *Client) { stub(c).groupInfo = ephemeral }, errRecoveryDisappearing.Error()},
		{"group lookup fails", placeholder(recoveryGroup, recoveryShop, recoveryMsgID, ""), func(c *Client) { stub(c).groupInfo = failing }, errRecoveryDisappearing.Error()},
		{"deleted for me", placeholder(recoveryShop, recoveryShop, recoveryMsgID, ""), func(c *Client) {
			if _, err := c.store.MarkDeletedForMe(context.Background(), recoveryShop.String(), recoveryMsgID, time.Now()); err != nil {
				t.Fatal(err)
			}
		}, errRecoveryDeleted.Error()},
		{"decryption failure", notUnavailable, nil, "Message could not be decrypted"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, logs, sent := newRecoveryTestClient(t)
			if tc.setup != nil {
				tc.setup(c)
			}
			c.handleUnavailable(tc.evt)
			waitLog(t, logs, tc.want)
			assertNothingSent(t, sent)
			assertLogExcludes(t, logs.String(), recoveryMsgID, recoveryShopUser, recoveryOtherUser, recoveryGroupUser, "something_new", "view_once", "sender_drop")
		})
	}
}

// A group placeholder is requested only when the group has disappearing
// messages off, and its answer must come from the same participant.
func TestRecoveryGroupSenderMustMatch(t *testing.T) {
	c, logs, sent := newRecoveryTestClient(t)
	c.handleUnavailable(placeholder(recoveryGroup, recoveryShop, recoveryMsgID, ""))
	req := waitSent(t, sent, logs)
	key := req.msg.GetProtocolMessage().GetPeerDataOperationRequestMessage().GetPlaceholderMessageResendRequest()[0].GetMessageKey()
	if key.GetParticipant() != recoveryShop.String() {
		t.Fatalf("group request participant = %q", key.GetParticipant())
	}
	c.handleLiveMessage(resent(t, c, "REQ-1", recoveryGroup, recoveryOther.String(), recoveryMsgID, textMsg("spoofed")))
	if isCached(t, c.store, recoveryMsgID) {
		t.Fatal("answer from another participant was stored")
	}
}

func TestRecoveryDropsUnrequestedAndMismatchedAnswers(t *testing.T) {
	cases := []struct {
		name   string
		reqID  types.MessageID
		chat   types.JID
		id     types.MessageID
		msg    *waE2E.Message
		before func(*Client)
		want   error
	}{
		{"no request ID", "", recoveryShop, recoveryMsgID, textMsg("x"), nil, errRecoveryUnrequested},
		{"unknown request ID", "REQ-9", recoveryShop, recoveryMsgID, textMsg("x"), nil, errRecoveryUnrequested},
		{"other message ID", "REQ-1", recoveryShop, "3EB0OTHER", textMsg("x"), nil, errRecoveryMismatch},
		{"other chat", "REQ-1", recoveryOther, recoveryMsgID, textMsg("x"), nil, errRecoveryMismatch},
		{"view once", "REQ-1", recoveryShop, recoveryMsgID, &waE2E.Message{ViewOnceMessage: &waE2E.FutureProofMessage{Message: textMsg("x")}}, nil, errRecoveryPrivate},
		{"disappearing", "REQ-1", recoveryShop, recoveryMsgID, &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{Text: proto.String("x"), ContextInfo: &waE2E.ContextInfo{Expiration: proto.Uint32(86400)}}}, nil, errRecoveryPrivate},
		{"ephemeral wrapper", "REQ-1", recoveryShop, recoveryMsgID, &waE2E.Message{EphemeralMessage: &waE2E.FutureProofMessage{Message: textMsg("x")}}, nil, errRecoveryPrivate},
		{"revoked after request", "REQ-1", recoveryShop, recoveryMsgID, textMsg("x"), func(c *Client) { c.withdrawRecovery(recoveryMsgID) }, errRecoveryDeleted},
		{"deleted for me after request", "REQ-1", recoveryShop, recoveryMsgID, textMsg("x"), func(c *Client) {
			if _, err := c.store.MarkDeletedForMe(context.Background(), recoveryShop.String(), recoveryMsgID, time.Now()); err != nil {
				t.Fatal(err)
			}
		}, errRecoveryDeleted},
		{"expired", "REQ-1", recoveryShop, recoveryMsgID, textMsg("x"), func(c *Client) {
			later := time.Now().Add(recoveryTTL + time.Minute)
			c.recovery.now = func() time.Time { return later }
		}, errRecoveryExpired},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, logs, sent := newRecoveryTestClient(t)
			c.handleUnavailable(placeholder(recoveryShop, recoveryShop, recoveryMsgID, ""))
			waitSent(t, sent, logs)
			if tc.before != nil {
				tc.before(c)
			}
			c.handleLiveMessage(resent(t, c, tc.reqID, tc.chat, "", tc.id, tc.msg))
			if isCached(t, c.store, string(tc.id)) {
				t.Fatal("answer was stored")
			}
			assertLogIncludes(t, logs.String(), tc.want.Error())
		})
	}
}

// Disappearing business messages across all supported business types must be
// rejected and never reach the cache.
func TestRecoveryDropsDisappearingBusinessMessages(t *testing.T) {
	exp := &waE2E.ContextInfo{Expiration: proto.Uint32(86400)}
	cases := []struct {
		name string
		msg  *waE2E.Message
	}{
		{
			name: "buttons message",
			msg: &waE2E.Message{ButtonsMessage: &waE2E.ButtonsMessage{
				ContentText: proto.String("Pick one"),
				ContextInfo: exp,
			}},
		},
		{
			name: "interactive message",
			msg: &waE2E.Message{InteractiveMessage: &waE2E.InteractiveMessage{
				Body:        &waE2E.InteractiveMessage_Body{Text: proto.String("Order update")},
				ContextInfo: exp,
			}},
		},
		{
			name: "template message",
			msg: &waE2E.Message{TemplateMessage: &waE2E.TemplateMessage{
				HydratedTemplate: &waE2E.TemplateMessage_HydratedFourRowTemplate{HydratedContentText: proto.String("Receipt")},
				ContextInfo:      exp,
			}},
		},
		{
			name: "template interactive message",
			msg: &waE2E.Message{TemplateMessage: &waE2E.TemplateMessage{
				Format: &waE2E.TemplateMessage_InteractiveMessageTemplate{InteractiveMessageTemplate: &waE2E.InteractiveMessage{
					Body:        &waE2E.InteractiveMessage_Body{Text: proto.String("Template card")},
					ContextInfo: exp,
				}},
			}},
		},
		{
			name: "highly structured message",
			msg: &waE2E.Message{HighlyStructuredMessage: &waE2E.HighlyStructuredMessage{
				HydratedHsm: &waE2E.TemplateMessage{
					HydratedTemplate: &waE2E.TemplateMessage_HydratedFourRowTemplate{HydratedContentText: proto.String("HSM")},
					ContextInfo:      exp,
				},
			}},
		},
		{
			name: "list message",
			msg: &waE2E.Message{ListMessage: &waE2E.ListMessage{
				Description: proto.String("Menu"),
				ContextInfo: exp,
			}},
		},
		{
			name: "buttons response",
			msg: &waE2E.Message{ButtonsResponseMessage: &waE2E.ButtonsResponseMessage{
				Response:    &waE2E.ButtonsResponseMessage_SelectedDisplayText{SelectedDisplayText: "Yes"},
				ContextInfo: exp,
			}},
		},
		{
			name: "template button reply",
			msg: &waE2E.Message{TemplateButtonReplyMessage: &waE2E.TemplateButtonReplyMessage{
				SelectedDisplayText: proto.String("Confirm"),
				ContextInfo:         exp,
			}},
		},
		{
			name: "interactive response",
			msg: &waE2E.Message{InteractiveResponseMessage: &waE2E.InteractiveResponseMessage{
				Body:        &waE2E.InteractiveResponseMessage_Body{Text: proto.String("Submitted")},
				ContextInfo: exp,
			}},
		},
		{
			name: "list response",
			msg: &waE2E.Message{ListResponseMessage: &waE2E.ListResponseMessage{
				Title:       proto.String("Option A"),
				ContextInfo: exp,
			}},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, logs, sent := newRecoveryTestClient(t)
			c.handleUnavailable(placeholder(recoveryShop, recoveryShop, recoveryMsgID, ""))
			waitSent(t, sent, logs)
			c.handleLiveMessage(resent(t, c, "REQ-1", recoveryShop, "", recoveryMsgID, tc.msg))
			if isCached(t, c.store, recoveryMsgID) {
				t.Fatalf("disappearing %s was stored", tc.name)
			}
			assertLogIncludes(t, logs.String(), errRecoveryPrivate.Error())
		})
	}
}

// A revoke arriving while the group disappearing-settings lookup is in flight
// withdraws the already-reserved request so nothing is sent and any reply is dropped.
func TestRecoveryRevokeDuringGroupLookup(t *testing.T) {
	c, logs, sent := newRecoveryTestClient(t)
	lookupStarted := make(chan struct{})
	releaseLookup := make(chan struct{})
	stub(c).groupInfo = func(context.Context, types.JID) (*types.GroupInfo, error) {
		close(lookupStarted)
		<-releaseLookup
		return &types.GroupInfo{}, nil
	}

	c.handleUnavailable(placeholder(recoveryGroup, recoveryShop, recoveryMsgID, ""))
	<-lookupStarted

	// Simulate a live revoke arriving while GetGroupInfo is still in flight.
	c.handleLiveMessage(&events.Message{
		Info: types.MessageInfo{
			MessageSource: types.MessageSource{Chat: recoveryGroup, Sender: recoveryShop, IsGroup: true},
			ID:            "REVOKE-1",
			Timestamp:     time.Date(2026, 12, 15, 9, 0, 1, 0, time.UTC),
		},
		Message: &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{
			Type: waE2E.ProtocolMessage_REVOKE.Enum(),
			Key:  &waCommon.MessageKey{RemoteJID: proto.String(recoveryGroup.String()), ID: proto.String(recoveryMsgID), FromMe: proto.Bool(false), Participant: proto.String(recoveryShop.String())},
		}},
	})
	close(releaseLookup)

	waitLog(t, logs, errRecoveryDeleted.Error())
	assertNothingSent(t, sent)

	// Even if an answer carrying REQ-1 arrives anyway, it is dropped.
	c.handleLiveMessage(resent(t, c, "REQ-1", recoveryGroup, recoveryShop.String(), recoveryMsgID, textMsg("revoked content")))
	if isCached(t, c.store, recoveryMsgID) {
		t.Fatal("revoked message was stored after lookup withdrawal")
	}
}

// Group lookups must be bounded by reservation and rate limits so duplicates
// or bursts cannot trigger unbounded GetGroupInfo calls.
func TestRecoveryGroupLookupsBoundedByRateLimit(t *testing.T) {
	c, logs, sent := newRecoveryTestClient(t)
	var lookups atomic.Int32
	stub(c).groupInfo = func(context.Context, types.JID) (*types.GroupInfo, error) {
		lookups.Add(1)
		return &types.GroupInfo{}, nil
	}

	// Send duplicate + over-limit placeholders synchronously.
	c.handleUnavailable(placeholder(recoveryGroup, recoveryShop, "MSG-0", ""))
	c.handleUnavailable(placeholder(recoveryGroup, recoveryShop, "MSG-0", ""))
	for i := 1; i < recoveryPerMinute+3; i++ {
		c.handleUnavailable(placeholder(recoveryGroup, recoveryShop, types.MessageID(fmt.Sprintf("MSG-%d", i)), ""))
	}

	for range recoveryPerMinute {
		select {
		case <-sent:
		case <-time.After(5 * time.Second):
			t.Fatal("expected rate-allowed recovery request")
		}
	}
	assertNothingSent(t, sent)
	waitLog(t, logs, errRecoveryDuplicate.Error())
	waitLog(t, logs, errRecoveryRateLimited.Error())

	if got := int(lookups.Load()); got != recoveryPerMinute {
		t.Fatalf("GetGroupInfo calls = %d, want %d", got, recoveryPerMinute)
	}
}

// With recovery off, nothing the phone resends is stored.
func TestRecoveryOffDropsResentMessages(t *testing.T) {
	c, logs, _ := newRecoveryTestClient(t)
	c.recovery = nil
	c.handleLiveMessage(resent(t, c, "REQ-1", recoveryShop, "", recoveryMsgID, textMsg("x")))
	if isCached(t, c.store, recoveryMsgID) {
		t.Fatal("resent message stored with recovery off")
	}
	if logs.String() != "" {
		t.Errorf("an unrequested resend with recovery off should be ignored quietly, logged:\n%s", logs.String())
	}
}

// A failed send releases the request, so a late answer is not accepted.
func TestRecoverySendFailureReleases(t *testing.T) {
	c, logs, _ := newRecoveryTestClient(t)
	done := make(chan struct{})
	stub(c).waSend = func(context.Context, types.JID, *waE2E.Message, ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error) {
		defer close(done)
		return whatsmeow.SendResponse{}, errors.New("socket closed")
	}
	c.handleUnavailable(placeholder(recoveryShop, recoveryShop, recoveryMsgID, ""))
	<-done
	waitLog(t, logs, "request to the phone failed")
	if _, err := c.recovery.take("REQ-1"); !errors.Is(err, errRecoveryUnrequested) {
		t.Fatalf("request still pending after a failed send: %v", err)
	}
}

func TestRecoveryTrackerLimits(t *testing.T) {
	now := time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC)
	tr := newRecoveryTracker(RecoveryConfig{Chats: []string{recoveryShop.String()}})
	tr.now = func() time.Time { return now }
	id := func(i int) types.MessageID { return types.MessageID("M" + string(rune('A'+i))) }

	if err := tr.reserve("R0", recoveryShop, recoveryShop, id(0)); err != nil {
		t.Fatal(err)
	}
	if err := tr.reserve("R0b", recoveryShop, recoveryShop, id(0)); !errors.Is(err, errRecoveryDuplicate) {
		t.Fatalf("duplicate request: %v", err)
	}
	for i := 1; i < recoveryPerMinute; i++ {
		if err := tr.reserve(types.MessageID("R"+string(rune('0'+i))), recoveryShop, recoveryShop, id(i)); err != nil {
			t.Fatalf("request %d: %v", i, err)
		}
	}
	if err := tr.reserve("Rx", recoveryShop, recoveryShop, id(20)); !errors.Is(err, errRecoveryRateLimited) {
		t.Fatalf("request over the per-minute limit: %v", err)
	}

	// Over an hour, the hourly cap holds even when each minute is under its limit.
	tr = newRecoveryTracker(RecoveryConfig{Chats: []string{recoveryShop.String()}})
	tr.now = func() time.Time { return now }
	for i := 0; i < recoveryPerHour; i++ {
		now = now.Add(61 * time.Second)
		req := types.MessageID("H" + string(rune('A'+i)))
		if err := tr.reserve(req, recoveryShop, recoveryShop, types.MessageID("X"+string(rune('A'+i)))); err != nil {
			t.Fatalf("hourly request %d: %v", i, err)
		}
		tr.release(req) // answered, so pending never fills
	}
	now = now.Add(61 * time.Second)
	if err := tr.reserve("H-over", recoveryShop, recoveryShop, "X-over"); !errors.Is(err, errRecoveryRateLimited) {
		t.Fatalf("request over the hourly limit: %v", err)
	}
}

func TestRecoveryTrackerPendingCap(t *testing.T) {
	now := time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC)
	// Requests expire after recoveryTTL, so the cap is filled directly.
	tr := newRecoveryTracker(RecoveryConfig{Chats: []string{recoveryShop.String()}})
	tr.now = func() time.Time { return now }
	for i := 0; i < recoveryMaxPending; i++ {
		tr.pending[types.MessageID("F"+string(rune('A'+i)))] = &pendingRecovery{id: types.MessageID("G" + string(rune('A'+i))), expires: now.Add(time.Minute)}
	}
	if err := tr.reserve("F-over", recoveryShop, recoveryShop, "G-over"); !errors.Is(err, errRecoveryRateLimited) {
		t.Fatalf("request over the pending cap: %v", err)
	}
}

func TestNewRecoveryTrackerOffWithoutChats(t *testing.T) {
	if newRecoveryTracker(RecoveryConfig{}) != nil {
		t.Fatal("recovery must be off without listed chats")
	}
}

// Through whatsmeow itself: the phone's answer arrives as a protocol message
// whose envelope carries our request ID; whatsmeow dispatches the enclosed
// message and then the envelope. The message is stored once and the envelope
// never creates a chat.
func TestRecoveryThroughWhatsmeow(t *testing.T) {
	c, logs, sent := newRecoveryTestClient(t)
	c.wa.Store.Contacts = wmstore.NoopDevice.Contacts
	c.StartEventHandler()
	c.handleUnavailable(placeholder(recoveryShop, recoveryShop, recoveryMsgID, ""))
	req := waitSent(t, sent, logs)

	entry := &waWeb.WebMessageInfo{
		Key:              &waCommon.MessageKey{RemoteJID: proto.String(recoveryShop.String()), ID: proto.String(recoveryMsgID), FromMe: proto.Bool(false)},
		Message:          textMsg("Your parcel is on its way"),
		MessageTimestamp: proto.Uint64(uint64(time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC).Unix())),
	}
	raw, err := proto.Marshal(entry)
	if err != nil {
		t.Fatal(err)
	}
	phone := c.wa.Store.ID.ToNonAD()
	info := &types.MessageInfo{
		MessageSource: types.MessageSource{Chat: phone, Sender: phone, IsFromMe: true},
		ID:            "envelope", Timestamp: time.Date(2026, 12, 15, 9, 0, 5, 0, time.UTC),
	}
	envelope := func(stanzaID string) *waE2E.Message {
		return &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{
			Type: waE2E.ProtocolMessage_PEER_DATA_OPERATION_REQUEST_RESPONSE_MESSAGE.Enum(),
			PeerDataOperationRequestResponseMessage: &waE2E.PeerDataOperationRequestResponseMessage{
				PeerDataOperationRequestType: waE2E.PeerDataOperationRequestType_PLACEHOLDER_MESSAGE_RESEND.Enum(),
				StanzaID:                     proto.String(stanzaID),
				PeerDataOperationResult: []*waE2E.PeerDataOperationRequestResponseMessage_PeerDataOperationResult{{
					PlaceholderMessageResendResponse: &waE2E.PeerDataOperationRequestResponseMessage_PeerDataOperationResult_PlaceholderMessageResendResponse{WebMessageInfoBytes: raw},
				}},
			},
		}}
	}
	wa := c.wa.DangerousInternals()

	// An answer to a request we never sent is ignored.
	wa.HandleDecryptedMessage(t.Context(), info, envelope("not-ours"), 0)
	if isCached(t, c.store, recoveryMsgID) {
		t.Fatal("stored an answer to a request we did not send")
	}

	wa.HandleDecryptedMessage(t.Context(), info, envelope(req.extra.ID), 0)
	if got := cachedMessage(t, c.store, recoveryMsgID).Content; got != "Your parcel is on its way" {
		t.Fatalf("recovered content = %q", got)
	}
	if chat, err := c.store.GetChat(t.Context(), phone.String(), false); err != nil || chat != nil {
		t.Errorf("phone envelope created a chat: %+v, err=%v", chat, err)
	}
}
