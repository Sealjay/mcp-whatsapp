package client

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"

	"github.com/sealjay/mcp-whatsapp/internal/store"
)

func TestDisappearingTimerWorkflow(t *testing.T) {
	c, sent := newOfflinePairedClient(t, nil)
	ctx := context.Background()
	chat := types.NewJID("123456", types.GroupServer)
	stub(c).groupInfo = func(context.Context, types.JID) (*types.GroupInfo, error) {
		return &types.GroupInfo{GroupEphemeral: types.GroupEphemeral{IsEphemeral: true, DisappearingTimer: 7776000}}, nil
	}
	result := c.sendPrepared(ctx, c.waClient(), chat, SendMediaOptions{Recipient: chat.String(), Caption: "Hello team"})
	if !result.Success {
		t.Fatal(result.Message)
	}
	text := (*sent)[0].msg.GetExtendedTextMessage()
	if text.GetText() != "Hello team" || text.GetContextInfo().GetExpiration() != 7776000 {
		t.Fatalf("text: %v", text)
	}
	t.Logf("send_message: Success=%t Message=%q ID=%q; expiration=%d", result.Success, result.Message, result.ID, text.GetContextInfo().GetExpiration())
	if err := c.SendReply(ctx, chat.String(), "ORIGINAL", "447700000001", "Agreed"); err != nil {
		t.Fatal(err)
	}
	reply := (*sent)[1].msg.GetExtendedTextMessage().GetContextInfo()
	if reply.GetExpiration() != 7776000 || reply.GetStanzaID() != "ORIGINAL" || reply.GetParticipant() != "447700000001@s.whatsapp.net" {
		t.Fatalf("reply: %v", reply)
	}
	t.Logf("SendReply: error=<nil>; quoted=%s expiration=%d", reply.GetStanzaID(), reply.GetExpiration())
	poll := c.SendPoll(ctx, chat.String(), "Lunch?", []string{"Yes", "No"}, 1)
	if !poll.Success {
		t.Fatal(poll.Message)
	}
	p := (*sent)[2].msg
	creation := p.GetPollCreationMessage()
	if creation == nil {
		creation = p.GetPollCreationMessageV3()
	}
	if creation.GetContextInfo().GetExpiration() != 7776000 || len(p.GetMessageContextInfo().GetMessageSecret()) != 32 {
		t.Fatalf("poll: %v", p)
	}
	card := c.SendContactCard(ctx, chat.String(), "Alex", "447700900002", "")
	if !card.Success || (*sent)[3].msg.GetContactMessage().GetContextInfo().GetExpiration() != 7776000 {
		t.Fatalf("contact: %+v", card)
	}
}

func TestDisappearingTimerRefusesBeforeUploadOrSend(t *testing.T) {
	for _, tc := range []struct {
		name string
		info *types.GroupInfo
		err  error
	}{
		{"lookup error", nil, errors.New("offline")}, {"missing", nil, nil},
		{"inconsistent", &types.GroupInfo{GroupEphemeral: types.GroupEphemeral{DisappearingTimer: 10}}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, sent := newOfflinePairedClient(t, nil)
			stub(c).groupInfo = func(context.Context, types.JID) (*types.GroupInfo, error) { return tc.info, tc.err }
			chat := types.NewJID("123456", types.GroupServer)
			r := c.sendPrepared(context.Background(), c.waClient(), chat, SendMediaOptions{MediaPath: "/does-not-exist"})
			if r.Success || !strings.Contains(r.Message, "settings") || len(*sent) != 0 {
				t.Fatalf("result=%+v sent=%d", r, len(*sent))
			}
			if err := c.SendReply(context.Background(), chat.String(), "X", "", "hi"); err == nil || len(*sent) != 0 {
				t.Fatalf("reply err=%v sent=%d", err, len(*sent))
			}
		})
	}
}

func TestDisappearingTimerContent(t *testing.T) {
	ci := &waProto.ContextInfo{StanzaID: proto.String("quote")}
	msgs := []*waProto.Message{
		{ImageMessage: &waProto.ImageMessage{ContextInfo: ci, ViewOnce: proto.Bool(true)}},
		{VideoMessage: &waProto.VideoMessage{}}, {AudioMessage: &waProto.AudioMessage{}}, {DocumentMessage: &waProto.DocumentMessage{}},
	}
	for _, m := range msgs {
		applyDisappearingTimer(m, 60)
	}
	if ci.GetExpiration() != 60 || ci.GetStanzaID() != "quote" || !msgs[0].GetImageMessage().GetViewOnce() || msgs[1].GetVideoMessage().GetContextInfo().GetExpiration() != 60 || msgs[2].GetAudioMessage().GetContextInfo().GetExpiration() != 60 || msgs[3].GetDocumentMessage().GetContextInfo().GetExpiration() != 60 {
		t.Fatal("media context not preserved")
	}
	plain := &waProto.Message{Conversation: proto.String("ordinary")}
	applyDisappearingTimer(plain, 0)
	if plain.GetConversation() != "ordinary" || plain.ExtendedTextMessage != nil {
		t.Fatal("untimed text changed")
	}
}

// TestDisappearingTimerZeroWithEphemeralFlag verifies that groups carrying
// IsEphemeral=true with DisappearingTimer=0 (as whatsmeow sets when WhatsApp
// includes an <ephemeral expiration="0"/> element on a non-disappearing group)
// send normally without setting a message expiration.
func TestDisappearingTimerZeroWithEphemeralFlag(t *testing.T) {
	c, sent := newOfflinePairedClient(t, nil)
	claimSendTestAccount(t, c)
	ctx := context.Background()
	chat := types.NewJID("123456", types.GroupServer)
	member := types.NewJID("447700900001", types.DefaultUserServer)
	stub(c).groupInfo = func(context.Context, types.JID) (*types.GroupInfo, error) {
		return &types.GroupInfo{
			GroupName:      types.GroupName{Name: "Synthetic group"},
			AddressingMode: types.AddressingModePN,
			GroupEphemeral: types.GroupEphemeral{IsEphemeral: true, DisappearingTimer: 0},
			Participants:   []types.GroupParticipant{{JID: member, PhoneNumber: member}},
		}, nil
	}

	result := c.sendPrepared(ctx, c.waClient(), chat, SendMediaOptions{Recipient: chat.String(), Caption: "Hello team"})
	if !result.Success {
		t.Fatalf("sendPrepared refused: %+v", result)
	}
	if (*sent)[0].msg.GetConversation() != "Hello team" || (*sent)[0].msg.ExtendedTextMessage != nil {
		t.Fatalf("plain text got unexpected expiry or wrapper: %v", (*sent)[0].msg)
	}

	keyed := c.SendWithClientMessageID(ctx, chat.String(), "Idempotent hello", nil, false, false, "zero-timer-1")
	if !keyed.Success || keyed.Outcome != sendOutcomeConfirmed {
		t.Fatalf("SendWithClientMessageID refused: %+v", keyed)
	}
	if (*sent)[1].msg.GetConversation() != "Idempotent hello" || (*sent)[1].msg.ExtendedTextMessage != nil {
		t.Fatalf("keyed text got unexpected expiry or wrapper: %v", (*sent)[1].msg)
	}

	mention := c.SendWithMentions(ctx, chat.String(), "Hi @"+member.User, []string{member.String()}, false)
	if !mention.Success {
		t.Fatalf("SendWithMentions refused: %+v", mention)
	}
	if exp := (*sent)[2].msg.GetExtendedTextMessage().GetContextInfo().GetExpiration(); exp != 0 {
		t.Fatalf("mention expiration = %d, want 0", exp)
	}

	if err := c.SendReply(ctx, chat.String(), "ORIGINAL", member.User, "Agreed"); err != nil {
		t.Fatalf("SendReply refused: %v", err)
	}
	if exp := (*sent)[3].msg.GetExtendedTextMessage().GetContextInfo().GetExpiration(); exp != 0 {
		t.Fatalf("reply expiration = %d, want 0", exp)
	}

	poll := c.SendPoll(ctx, chat.String(), "Lunch?", []string{"Yes", "No"}, 1)
	if !poll.Success {
		t.Fatalf("SendPoll refused: %+v", poll)
	}
	p := (*sent)[4].msg
	creation := p.GetPollCreationMessage()
	if creation == nil {
		creation = p.GetPollCreationMessageV3()
	}
	if exp := creation.GetContextInfo().GetExpiration(); exp != 0 {
		t.Fatalf("poll expiration = %d, want 0", exp)
	}

	card := c.SendContactCard(ctx, chat.String(), "Alex", "447700900002", "")
	if !card.Success {
		t.Fatalf("SendContactCard refused: %+v", card)
	}
	if exp := (*sent)[5].msg.GetContactMessage().GetContextInfo().GetExpiration(); exp != 0 {
		t.Fatalf("contact expiration = %d, want 0", exp)
	}

	start := time.Now().Add(time.Hour)
	ev := c.CreateEvent(ctx, chat.String(), store.CalendarEvent{Name: "Fixture", StartTime: &start})
	if !ev.Success {
		t.Fatalf("CreateEvent refused: %+v", ev)
	}
	if exp := (*sent)[6].msg.GetEventMessage().GetContextInfo().GetExpiration(); exp != 0 {
		t.Fatalf("event expiration = %d, want 0", exp)
	}
}
