package client

import (
	"context"
	"errors"
	"strings"
	"testing"

	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"
)

func TestDisappearingTimerWorkflow(t *testing.T) {
	c, sent := newOfflinePairedClient(t, nil)
	ctx := context.Background()
	chat := types.NewJID("123456", types.GroupServer)
	stub(c).groupInfo = func(context.Context, types.JID) (*types.GroupInfo, error) {
		return &types.GroupInfo{GroupEphemeral: types.GroupEphemeral{IsEphemeral: true, DisappearingTimer: 7776000}}, nil
	}
	result := c.sendPrepared(ctx, c.waClient(), chat, SendMediaOptions{Recipient: chat.String(), Caption: "Hello team"}, false)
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
		{"missing duration", &types.GroupInfo{GroupEphemeral: types.GroupEphemeral{IsEphemeral: true}}, nil},
		{"inconsistent", &types.GroupInfo{GroupEphemeral: types.GroupEphemeral{DisappearingTimer: 10}}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, sent := newOfflinePairedClient(t, nil)
			stub(c).groupInfo = func(context.Context, types.JID) (*types.GroupInfo, error) { return tc.info, tc.err }
			chat := types.NewJID("123456", types.GroupServer)
			r := c.sendPrepared(context.Background(), c.waClient(), chat, SendMediaOptions{MediaPath: "/does-not-exist"}, false)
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
