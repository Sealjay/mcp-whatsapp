package client

import (
	"context"
	"fmt"
	"strings"
	"unicode"

	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"
)

// SendWithMentions sends text with explicit group participant mentions.
func (c *Client) SendWithMentions(ctx context.Context, recipient, message string, mentions []string, linkPreview bool) SendResult {
	if len(mentions) == 0 {
		return c.Send(ctx, recipient, message, linkPreview)
	}

	chat, err := parseRecipient(recipient)
	if err != nil || chat.Server != types.GroupServer || chat.User == "" ||
		chat != chat.ToNonAD() || chat.String() != strings.TrimSpace(recipient) {
		return SendResult{Message: "mentions require a full group recipient JID"}
	}
	targets := make([]types.JID, 0, len(mentions))
	for i, raw := range mentions {
		user, server, _ := strings.Cut(raw, "@")
		if user == "" || !isAllDigits(user) || (server != types.DefaultUserServer && server != types.HiddenUserServer) {
			return SendResult{Message: fmt.Sprintf("mentions[%d] must be a full, non-device @s.whatsapp.net or @lid user JID", i)}
		}
		targets = append(targets, types.NewJID(user, server))
	}
	if !c.isConnected() {
		return SendResult{Message: "Not connected to WhatsApp"}
	}
	wa := c.waClient()
	group, err := c.groupSendInfo(ctx, wa, chat)
	if err != nil {
		return SendResult{Message: err.Error()}
	}
	mentioned, err := resolveMentions(group, message, targets)
	if err != nil {
		return SendResult{Message: err.Error()}
	}
	if err := c.checkSendRate(ctx, chat); err != nil {
		return SendResult{Message: err.Error()}
	}

	opts := SendMediaOptions{Recipient: recipient, Caption: message, linkPreview: linkPreview}
	ext := c.textLinkPreview(ctx, opts)
	if ext == nil {
		ext = &waProto.ExtendedTextMessage{Text: proto.String(message)}
	}
	ext.ContextInfo = &waProto.ContextInfo{MentionedJID: mentioned}
	msg := &waProto.Message{ExtendedTextMessage: ext}
	applyDisappearingTimer(msg, group.DisappearingTimer)
	return c.sendPayload(ctx, wa, chat, opts, false, msg)
}

func resolveMentions(group *types.GroupInfo, message string, targets []types.JID) ([]string, error) {
	if group.AddressingMode != types.AddressingModePN && group.AddressingMode != types.AddressingModeLID {
		return nil, fmt.Errorf("unable to verify the group's addressing mode for mentions")
	}
	tokens := make(map[string]bool)
	for _, word := range strings.FieldsFunc(message, func(r rune) bool {
		return r != '@' && r != '_' && !unicode.IsLetter(r) && !unicode.IsNumber(r) && !unicode.IsMark(r)
	}) {
		if strings.HasPrefix(word, "@") {
			tokens[word] = true
		}
	}

	mentioned := make([]string, 0, len(targets))
	seen := make(map[types.JID]bool, len(targets))
	for i, target := range targets {
		memberIndex := -1
		for j, participant := range group.Participants {
			if participantMatches(participant, target) {
				if memberIndex >= 0 {
					return nil, fmt.Errorf("mentions[%d] matches multiple group participants", i)
				}
				memberIndex = j
			}
		}
		if memberIndex < 0 {
			return nil, fmt.Errorf("mentions[%d] is not a member of the target group", i)
		}

		member := group.Participants[memberIndex]
		address, server := member.PhoneNumber, types.DefaultUserServer
		if group.AddressingMode == types.AddressingModeLID {
			address, server = member.LID, types.HiddenUserServer
		}
		if address.IsEmpty() {
			address = member.JID
		}
		if address.Server != server || address.User == "" || !isAllDigits(address.User) {
			return nil, fmt.Errorf("mentions[%d] has no address in the group's addressing mode", i)
		}
		address = address.ToNonAD()
		if target != address {
			for j, participant := range group.Participants {
				if j != memberIndex && participantMatches(participant, address) {
					return nil, fmt.Errorf("mentions[%d] matches multiple group participants", i)
				}
			}
		}
		if seen[address] {
			return nil, fmt.Errorf("mentions[%d] repeats a group participant", i)
		}
		if !tokens["@"+address.User] {
			return nil, fmt.Errorf("mentions[%d] requires a standalone @%s token in the message", i, address.User)
		}
		seen[address] = true
		mentioned = append(mentioned, address.String())
	}
	return mentioned, nil
}
