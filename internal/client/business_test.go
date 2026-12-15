package client

import (
	"testing"
	"time"

	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"
)

func hydratedTemplate() *waE2E.TemplateMessage_HydratedFourRowTemplate {
	return &waE2E.TemplateMessage_HydratedFourRowTemplate{
		Title:               &waE2E.TemplateMessage_HydratedFourRowTemplate_HydratedTitleText{HydratedTitleText: "New conversation"},
		HydratedContentText: proto.String("Sam sent you a message: Is the annual plan refundable?"),
		HydratedFooterText:  proto.String("Sent via Crisp"),
		HydratedButtons: []*waE2E.HydratedTemplateButton{
			{HydratedButton: &waE2E.HydratedTemplateButton_QuickReplyButton{QuickReplyButton: &waE2E.HydratedTemplateButton_HydratedQuickReplyButton{DisplayText: proto.String("Reply")}}},
			{HydratedButton: &waE2E.HydratedTemplateButton_UrlButton{UrlButton: &waE2E.HydratedTemplateButton_HydratedURLButton{DisplayText: proto.String("Open inbox"), URL: proto.String("https://app.example.com/inbox/1")}}},
			{HydratedButton: &waE2E.HydratedTemplateButton_CallButton{CallButton: &waE2E.HydratedTemplateButton_HydratedCallButton{DisplayText: proto.String("Call us"), PhoneNumber: proto.String("+441234567890")}}},
		},
	}
}

const wantTemplate = "New conversation\n\n" +
	"Sam sent you a message: Is the annual plan refundable?\n\n" +
	"Buttons: Reply | Open inbox: https://app.example.com/inbox/1 | Call us: +441234567890\n\n" +
	"Sent via Crisp"

func TestExtractTextContent_BusinessMessages(t *testing.T) {
	tests := []struct {
		name string
		msg  *waProto.Message
		want string
	}{
		{
			name: "template, hydratedTemplate field",
			msg:  &waProto.Message{TemplateMessage: &waE2E.TemplateMessage{HydratedTemplate: hydratedTemplate()}},
			want: wantTemplate,
		},
		{
			name: "template, hydratedFourRowTemplate format",
			msg: &waProto.Message{TemplateMessage: &waE2E.TemplateMessage{
				Format: &waE2E.TemplateMessage_HydratedFourRowTemplate_{HydratedFourRowTemplate: hydratedTemplate()},
			}},
			want: wantTemplate,
		},
		{
			name: "template, body only",
			msg: &waProto.Message{TemplateMessage: &waE2E.TemplateMessage{HydratedTemplate: &waE2E.TemplateMessage_HydratedFourRowTemplate{
				HydratedContentText: proto.String("Your code is 123456"),
			}}},
			want: "Your code is 123456",
		},
		{
			name: "highly structured message",
			msg: &waProto.Message{HighlyStructuredMessage: &waE2E.HighlyStructuredMessage{
				HydratedHsm: &waE2E.TemplateMessage{HydratedTemplate: hydratedTemplate()},
			}},
			want: wantTemplate,
		},
		{
			name: "interactive template",
			msg: &waProto.Message{TemplateMessage: &waE2E.TemplateMessage{
				Format: &waE2E.TemplateMessage_InteractiveMessageTemplate{InteractiveMessageTemplate: &waE2E.InteractiveMessage{
					Body: &waE2E.InteractiveMessage_Body{Text: proto.String("Your order has shipped")},
				}},
			}},
			want: "Your order has shipped",
		},
		{
			name: "interactive with native flow buttons",
			msg: &waProto.Message{InteractiveMessage: &waE2E.InteractiveMessage{
				Header: &waE2E.InteractiveMessage_Header{Title: proto.String("Booking"), Subtitle: proto.String("Table for two")},
				Body:   &waE2E.InteractiveMessage_Body{Text: proto.String("Friday at 19:30")},
				Footer: &waE2E.InteractiveMessage_Footer{Text: proto.String("Reply STOP to opt out")},
				InteractiveMessage: &waE2E.InteractiveMessage_NativeFlowMessage_{NativeFlowMessage: &waE2E.InteractiveMessage_NativeFlowMessage{
					Buttons: []*waE2E.InteractiveMessage_NativeFlowMessage_NativeFlowButton{
						{Name: proto.String("cta_url"), ButtonParamsJSON: proto.String(`{"display_text":"Manage","url":"https://example.com/b/1"}`)},
						{Name: proto.String("cta_call"), ButtonParamsJSON: proto.String(`{"display_text":"Call","phone_number":"+31201234567"}`)},
						{Name: proto.String("cta_copy"), ButtonParamsJSON: proto.String(`{"display_text":"Copy code","copy_code":"AB12"}`)},
						{Name: proto.String("quick_reply"), ButtonParamsJSON: proto.String(`{"display_text":"Confirm"}`)},
						{Name: proto.String("unknown_flow"), ButtonParamsJSON: proto.String(`not json`)},
					},
				}},
			}},
			want: "Booking\nTable for two\n\n" +
				"Friday at 19:30\n\n" +
				"Buttons: Manage: https://example.com/b/1 | Call: +31201234567 | Copy code: AB12 | Confirm | unknown_flow\n\n" +
				"Reply STOP to opt out",
		},
		{
			name: "buttons with text header",
			msg: &waProto.Message{ButtonsMessage: &waE2E.ButtonsMessage{
				Header:      &waE2E.ButtonsMessage_Text{Text: "Delivery update"},
				ContentText: proto.String("Will you be home tomorrow?"),
				FooterText:  proto.String("Courier"),
				Buttons: []*waE2E.ButtonsMessage_Button{
					{ButtonText: &waE2E.ButtonsMessage_Button_ButtonText{DisplayText: proto.String("Yes")}},
					{ButtonText: &waE2E.ButtonsMessage_Button_ButtonText{DisplayText: proto.String("No")}},
				},
			}},
			want: "Delivery update\n\nWill you be home tomorrow?\n\nButtons: Yes | No\n\nCourier",
		},
		{
			name: "list",
			msg: &waProto.Message{ListMessage: &waE2E.ListMessage{
				Title:       proto.String("Menu"),
				Description: proto.String("Pick a time"),
				ButtonText:  proto.String("View slots"),
				FooterText:  proto.String("Clinic"),
				Sections: []*waE2E.ListMessage_Section{{
					Title: proto.String("Monday"),
					Rows: []*waE2E.ListMessage_Row{
						{Title: proto.String("09:00"), Description: proto.String("Dr Jones")},
						{Title: proto.String("10:00")},
					},
				}},
			}},
			want: "Menu\n\nPick a time\n\n[View slots]\nMonday:\n- 09:00: Dr Jones\n- 10:00\n\nClinic",
		},
		{
			name: "buttons response",
			msg: &waProto.Message{ButtonsResponseMessage: &waE2E.ButtonsResponseMessage{
				Response: &waE2E.ButtonsResponseMessage_SelectedDisplayText{SelectedDisplayText: "Yes"},
			}},
			want: "Yes",
		},
		{
			name: "template button reply",
			msg:  &waProto.Message{TemplateButtonReplyMessage: &waE2E.TemplateButtonReplyMessage{SelectedDisplayText: proto.String("Reply")}},
			want: "Reply",
		},
		{
			name: "interactive response",
			msg: &waProto.Message{InteractiveResponseMessage: &waE2E.InteractiveResponseMessage{
				Body: &waE2E.InteractiveResponseMessage_Body{Text: proto.String("Confirm")},
			}},
			want: "Confirm",
		},
		{
			name: "list response",
			msg:  &waProto.Message{ListResponseMessage: &waE2E.ListResponseMessage{Title: proto.String("09:00"), Description: proto.String("Dr Jones")}},
			want: "09:00\n\nDr Jones",
		},
		{
			name: "template without any hydrated content",
			msg:  &waProto.Message{TemplateMessage: &waE2E.TemplateMessage{}},
			want: "",
		},
		{
			name: "unrelated type stays empty",
			msg:  &waProto.Message{ReactionMessage: &waE2E.ReactionMessage{Text: proto.String("👍")}},
			want: "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := extractTextContent(tt.msg); got != tt.want {
				t.Fatalf("extractTextContent() =\n%q\nwant\n%q", got, tt.want)
			}
		})
	}
}

func TestExtractTextContent_PlainTextWinsOverBusiness(t *testing.T) {
	msg := &waProto.Message{
		Conversation:    proto.String("plain"),
		TemplateMessage: &waE2E.TemplateMessage{HydratedTemplate: hydratedTemplate()},
	}
	if got := extractTextContent(msg); got != "plain" {
		t.Fatalf("extractTextContent() = %q, want %q", got, "plain")
	}
}

func TestBusinessTemplateLiveAndHistory(t *testing.T) {
	s := newTestStoreWithLIDMap(t, nil)
	c := newHistoryTestClient(t, s)
	if err := s.StoreChat(pollChat, "Shop", time.Now()); err != nil {
		t.Fatal(err)
	}
	msg := &waProto.Message{TemplateMessage: &waE2E.TemplateMessage{HydratedTemplate: hydratedTemplate()}}
	chat, err := types.ParseJID(pollChat)
	if err != nil {
		t.Fatal(err)
	}
	evt, err := c.wa.ParseWebMessage(chat, historyMsg(historyKey(pollChat, "template-live", false, ""), msg).Message)
	if err != nil {
		t.Fatal(err)
	}
	c.handleMessage(evt)
	runHistorySync(c, pollChat, historyMsg(historyKey(pollChat, "template-history", false, ""), msg))
	for _, id := range []string{"template-live", "template-history"} {
		if got := cachedMessage(t, s, id).Content; got != wantTemplate {
			t.Errorf("%s: %q, want %q", id, got, wantTemplate)
		} else {
			t.Logf("%s: %s", id, got)
		}
	}
}

func TestBusinessNativeReplyWithoutBody(t *testing.T) {
	s := newTestStoreWithLIDMap(t, nil)
	c := newHistoryTestClient(t, s)
	if err := s.StoreChat(pollChat, "Shop", time.Now()); err != nil {
		t.Fatal(err)
	}
	flow := &waE2E.InteractiveResponseMessage_NativeFlowResponseMessage{Name: proto.String("quick_reply"), ParamsJSON: proto.String(`{"id":"hidden","display_text":"Confirm"}`)}
	msg := &waProto.Message{InteractiveResponseMessage: &waE2E.InteractiveResponseMessage{InteractiveResponseMessage: &waE2E.InteractiveResponseMessage_NativeFlowResponseMessage_{NativeFlowResponseMessage: flow}}}
	runHistorySync(c, pollChat, historyMsg(historyKey(pollChat, "bodyless", false, ""), msg))
	if got := cachedMessage(t, s, "bodyless").Content; got != "Confirm" {
		t.Fatalf("cached native reply: %q", got)
	} else {
		t.Logf("cached native reply: %s", got)
	}
	flow.ParamsJSON = proto.String(`{"display_text":"Confirm","id":false,"url":1}`)
	if got := extractTextContent(msg); got != "" {
		t.Errorf("invalid native response leaked: %q", got)
	}
}
