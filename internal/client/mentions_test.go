package client

import (
	"context"
	"slices"
	"strings"
	"testing"

	"go.mau.fi/whatsmeow/types"

	"github.com/sealjay/mcp-whatsapp/internal/ratelimit"
)

func TestSendWithMentionsPayload(t *testing.T) {
	ctx := context.Background()
	chat := types.NewJID("123456", types.GroupServer)
	phone := types.NewJID("447700900001", types.DefaultUserServer)
	lid := types.NewJID("10001", types.HiddenUserServer)
	for _, tc := range []struct {
		mode       types.AddressingMode
		target     types.JID
		wire       types.JID
		expiration uint32
	}{
		{types.AddressingModePN, lid, phone, 0},
		{types.AddressingModeLID, phone, lid, 86400},
	} {
		t.Run(string(tc.mode), func(t *testing.T) {
			c, sent := newOfflinePairedClient(t, nil)
			lookups := 0
			stub(c).groupInfo = func(_ context.Context, jid types.JID) (*types.GroupInfo, error) {
				lookups++
				if jid != chat {
					t.Fatalf("looked up %v, want %v", jid, chat)
				}
				return &types.GroupInfo{
					AddressingMode: tc.mode,
					GroupEphemeral: types.GroupEphemeral{IsEphemeral: tc.expiration != 0, DisappearingTimer: tc.expiration},
					Participants:   []types.GroupParticipant{{JID: tc.wire, PhoneNumber: phone, LID: lid}},
				}, nil
			}
			message := "Thanks, @" + tc.wire.User + "!"
			got := c.SendWithMentions(ctx, chat.String(), message, []string{tc.target.String()}, false)
			if !got.Success || got.ID != "SENT-1" || len(*sent) != 1 || lookups != 1 {
				t.Fatalf("result=%+v, sends=%d, lookups=%d", got, len(*sent), lookups)
			}
			text := (*sent)[0].msg.GetExtendedTextMessage()
			ci := text.GetContextInfo()
			if (*sent)[0].to != chat || text.GetText() != message ||
				!slices.Equal(ci.GetMentionedJID(), []string{tc.wire.String()}) || ci.GetExpiration() != tc.expiration {
				t.Fatalf("unexpected outgoing message: %v", (*sent)[0].msg)
			}
			t.Logf("Success=%t ID=%s, mention=%s, expiration=%d, lookups=%d", got.Success, got.ID, tc.wire, ci.GetExpiration(), lookups)
		})
	}
}

func TestSendWithMentionsRefusesInvalidRequestsBeforeRateLimit(t *testing.T) {
	ctx := context.Background()
	const chat = "123456@g.us"
	const token = "@10001"
	phone := types.NewJID("447700900001", types.DefaultUserServer)
	lid := types.NewJID("10001", types.HiddenUserServer)
	member := types.GroupParticipant{JID: lid, PhoneNumber: phone, LID: lid}
	valid := types.GroupInfo{AddressingMode: types.AddressingModeLID, Participants: []types.GroupParticipant{member}}
	ambiguous := valid
	ambiguous.Participants = []types.GroupParticipant{member, {JID: lid}}
	missingModeAddress := valid
	missingModeAddress.Participants = []types.GroupParticipant{{JID: phone}}
	badTimer := valid
	badTimer.DisappearingTimer = 10
	c, sent := newOfflinePairedClient(t, ratelimit.New(ratelimit.DefaultConfig()))
	for _, tc := range []struct {
		name, recipient, message string
		mentions                 []string
		group                    *types.GroupInfo
		want                     string
	}{
		{"direct chat", phone.String(), token, []string{lid.String()}, nil, "group recipient"},
		{"bare number", chat, token, []string{phone.User}, nil, "non-device"},
		{"device JID", chat, token, []string{lid.User + ":1@lid"}, nil, "non-device"},
		{"zero device suffix", chat, token, []string{lid.User + ":0@lid"}, nil, "non-device"},
		{"extra delimiter", chat, token, []string{lid.String() + "@lid"}, nil, "non-device"},
		{"group JID as target", chat, token, []string{chat}, nil, "non-device"},
		{"non-member", chat, token, []string{"10002@lid"}, &valid, "not a member"},
		{"repeated JID", chat, token, []string{lid.String(), lid.String()}, &valid, "repeats"},
		{"repeated alias", chat, token, []string{lid.String(), phone.String()}, &valid, "repeats"},
		{"ambiguous target", chat, token, []string{lid.String()}, &ambiguous, "multiple"},
		{"ambiguous wire address", chat, token, []string{phone.String()}, &ambiguous, "multiple"},
		{"unavailable mode address", chat, token, []string{phone.String()}, &missingModeAddress, "no address"},
		{"inconsistent timer", chat, token, []string{lid.String()}, &badTimer, "settings"},
		{"plain text", chat, "Thanks!", []string{lid.String()}, &valid, "standalone"},
		{"longer number", chat, token + "9", []string{lid.String()}, &valid, "standalone"},
		{"word prefix", chat, "example" + token, []string{lid.String()}, &valid, "standalone"},
		{"word suffix", chat, token + "x", []string{lid.String()}, &valid, "standalone"},
		{"wrong token mode", chat, "@" + phone.User, []string{phone.String()}, &valid, "standalone"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub(c).groupInfo = func(context.Context, types.JID) (*types.GroupInfo, error) {
				if tc.group == nil {
					t.Fatal("looked up group for invalid input")
				}
				return tc.group, nil
			}
			got := c.SendWithMentions(ctx, tc.recipient, tc.message, tc.mentions, true)
			if got.Success || got.ID != "" || !strings.Contains(got.Message, tc.want) || len(*sent) != 0 {
				t.Fatalf("result=%+v, sends=%d, want refusal containing %q", got, len(*sent), tc.want)
			}
		})
	}
	stub(c).groupInfo = func(context.Context, types.JID) (*types.GroupInfo, error) { return &valid, nil }
	if got := c.SendWithMentions(ctx, chat, token, []string{lid.String()}, false); !got.Success || len(*sent) != 1 {
		t.Fatalf("valid send after refusals: %+v, sends=%d", got, len(*sent))
	}
}
