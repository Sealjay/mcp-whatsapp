package client

import (
	"encoding/json"
	"fmt"
	"strings"

	waProto "go.mau.fi/whatsmeow/binary/proto"
)

// businessText returns readable text for WhatsApp Business message types:
// templates (including highly structured messages and interactive templates),
// interactive messages, buttons and lists, and the replies to them. Messages
// sent by businesses through the WhatsApp Business Platform (support tools,
// booking and delivery notices) arrive as these types rather than as plain
// text, so without this their content is empty and the message is not stored.
//
// The fields read follow mautrix-whatsapp's converters
// (pkg/msgconv/wa-business.go). Media in a header or title is not described
// here; only text is returned. It returns "" when msg holds none of these
// types.
func businessText(msg *waProto.Message) string {
	switch {
	case msg.GetTemplateMessage() != nil:
		return templateText(msg.GetTemplateMessage())
	case msg.GetHighlyStructuredMessage() != nil:
		return templateText(msg.GetHighlyStructuredMessage().GetHydratedHsm())
	case msg.GetInteractiveMessage() != nil:
		return interactiveText(msg.GetInteractiveMessage())
	case msg.GetButtonsMessage() != nil:
		return buttonsText(msg.GetButtonsMessage())
	case msg.GetListMessage() != nil:
		return listText(msg.GetListMessage())
	case msg.GetButtonsResponseMessage() != nil:
		return msg.GetButtonsResponseMessage().GetSelectedDisplayText()
	case msg.GetTemplateButtonReplyMessage() != nil:
		return msg.GetTemplateButtonReplyMessage().GetSelectedDisplayText()
	case msg.GetInteractiveResponseMessage() != nil:
		response := msg.GetInteractiveResponseMessage()
		if body := response.GetBody().GetText(); strings.TrimSpace(body) != "" {
			return body
		}
		// Never cache the raw response, which can contain private form data.
		var params nativeFlowParams
		if json.Unmarshal([]byte(response.GetNativeFlowResponseMessage().GetParamsJSON()), &params) == nil {
			return params.DisplayText
		}
		return ""
	case msg.GetListResponseMessage() != nil:
		r := msg.GetListResponseMessage()
		return joinParts(r.GetTitle(), r.GetDescription())
	}
	return ""
}

func templateText(tpl *waProto.TemplateMessage) string {
	hydrated := tpl.GetHydratedTemplate()
	if hydrated == nil {
		hydrated = tpl.GetHydratedFourRowTemplate()
	}
	if hydrated == nil {
		if interactive := tpl.GetInteractiveMessageTemplate(); interactive != nil {
			return interactiveText(interactive)
		}
		return ""
	}
	var buttons []string
	for _, b := range hydrated.GetHydratedButtons() {
		switch {
		case b.GetQuickReplyButton() != nil:
			buttons = append(buttons, b.GetQuickReplyButton().GetDisplayText())
		case b.GetUrlButton() != nil:
			buttons = append(buttons, labeled(b.GetUrlButton().GetDisplayText(), b.GetUrlButton().GetURL()))
		case b.GetCallButton() != nil:
			buttons = append(buttons, labeled(b.GetCallButton().GetDisplayText(), b.GetCallButton().GetPhoneNumber()))
		}
	}
	return joinParts(
		hydrated.GetHydratedTitleText(),
		hydrated.GetHydratedContentText(),
		buttonLine(buttons),
		hydrated.GetHydratedFooterText(),
	)
}

// nativeFlowParams holds the fields of a native-flow button's JSON parameters
// that carry readable text (same fields as mautrix-whatsapp reads).
type nativeFlowParams struct {
	DisplayText string `json:"display_text"`
	URL         string `json:"url"`
	PhoneNumber string `json:"phone_number"`
	CopyCode    string `json:"copy_code"`
}

func interactiveText(im *waProto.InteractiveMessage) string {
	title := im.GetHeader().GetTitle()
	if sub := im.GetHeader().GetSubtitle(); sub != "" {
		title = joinLines(title, sub)
	}
	var buttons []string
	for _, b := range im.GetNativeFlowMessage().GetButtons() {
		var p nativeFlowParams
		if err := json.Unmarshal([]byte(b.GetButtonParamsJSON()), &p); err != nil {
			p = nativeFlowParams{}
		}
		switch {
		case p.URL != "":
			buttons = append(buttons, labeled(p.DisplayText, p.URL))
		case p.PhoneNumber != "":
			buttons = append(buttons, labeled(p.DisplayText, p.PhoneNumber))
		case p.CopyCode != "":
			buttons = append(buttons, labeled(p.DisplayText, p.CopyCode))
		case p.DisplayText != "":
			buttons = append(buttons, p.DisplayText)
		case b.GetName() != "":
			buttons = append(buttons, b.GetName())
		}
	}
	return joinParts(title, im.GetBody().GetText(), buttonLine(buttons), im.GetFooter().GetText())
}

func buttonsText(bm *waProto.ButtonsMessage) string {
	var buttons []string
	for _, b := range bm.GetButtons() {
		if text := b.GetButtonText().GetDisplayText(); text != "" {
			buttons = append(buttons, text)
		}
	}
	return joinParts(bm.GetText(), bm.GetContentText(), buttonLine(buttons), bm.GetFooterText())
}

func listText(lm *waProto.ListMessage) string {
	var rows []string
	for _, section := range lm.GetSections() {
		if title := section.GetTitle(); title != "" {
			rows = append(rows, title+":")
		}
		for _, row := range section.GetRows() {
			if row.GetTitle() == "" {
				continue
			}
			if desc := row.GetDescription(); desc != "" {
				rows = append(rows, fmt.Sprintf("- %s: %s", row.GetTitle(), desc))
			} else {
				rows = append(rows, "- "+row.GetTitle())
			}
		}
	}
	options := strings.Join(rows, "\n")
	if options != "" && lm.GetButtonText() != "" {
		options = joinLines("["+lm.GetButtonText()+"]", options)
	}
	return joinParts(lm.GetTitle(), lm.GetDescription(), options, lm.GetFooterText())
}

// labeled renders a button as "Label: value", or just the value when the
// button has no label.
func labeled(label, value string) string {
	switch {
	case label == "":
		return value
	case value == "":
		return label
	}
	return label + ": " + value
}

func buttonLine(buttons []string) string {
	if len(buttons) == 0 {
		return ""
	}
	return "Buttons: " + strings.Join(buttons, " | ")
}

// joinParts joins the non-empty parts with a blank line between them.
func joinParts(parts ...string) string {
	return joinNonEmpty("\n\n", parts)
}

func joinLines(parts ...string) string {
	return joinNonEmpty("\n", parts)
}

func joinNonEmpty(sep string, parts []string) string {
	kept := parts[:0]
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			kept = append(kept, p)
		}
	}
	return strings.Join(kept, sep)
}
