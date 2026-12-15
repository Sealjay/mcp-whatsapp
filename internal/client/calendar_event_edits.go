package client

import (
	"context"
	"slices"

	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"

	"github.com/sealjay/mcp-whatsapp/internal/store"
)

func isCalendarEventEdit(m *waProto.Message) bool {
	return m.GetSecretEncryptedMessage().GetSecretEncType() == waE2E.SecretEncryptedMessage_EVENT_EDIT
}

func eventUserJID(jid types.JID) bool {
	return jid.User != "" && (jid.Server == types.DefaultUserServer || jid.Server == types.HiddenUserServer)
}

func validCalendarEventEdit(info types.MessageInfo, edit *waE2E.SecretEncryptedMessage) bool {
	return edit.GetSecretEncType() == waE2E.SecretEncryptedMessage_EVENT_EDIT &&
		info.ID != "" && len(info.ID) <= 256 && !info.Timestamp.IsZero() &&
		info.Chat.User != "" && len(info.Chat.String()) <= 256 &&
		(eventUserJID(info.Chat) || info.Chat.Server == types.GroupServer) &&
		eventUserJID(info.Sender) && len(info.Sender.String()) <= 256 &&
		edit.GetTargetMessageKey().GetID() != "" &&
		len(edit.GetEncIV()) == 12 && len(edit.GetEncPayload()) >= 16 &&
		proto.Size(edit) <= store.MaxPendingCalendarEventEditBytes
}

func (c *Client) queueCalendarEventEdit(ctx context.Context, evt *events.Message) {
	owner := c.cacheOwnerJID()
	if owner == "" {
		return
	}
	edit := evt.Message.GetSecretEncryptedMessage()
	if !validCalendarEventEdit(evt.Info, edit) {
		c.log.Warnf("Ignoring malformed or oversized calendar event edit")
		return
	}
	payload, err := proto.Marshal(edit)
	if err != nil {
		c.log.Warnf("Failed to encode a calendar event edit")
		return
	}
	evicted, err := c.store.QueueCalendarEventEdit(ctx, store.PendingCalendarEventEdit{
		OwnerJID: owner, ChatJID: evt.Info.Chat.ToNonAD().String(), SenderJID: evt.Info.Sender.ToNonAD().String(),
		MessageID: evt.Info.ID, FromMe: evt.Info.IsFromMe, Timestamp: evt.Info.Timestamp, Payload: payload,
	})
	if err != nil {
		c.log.Warnf("Failed to save a pending calendar event edit")
	} else if evicted > 0 {
		c.log.Warnf("Evicted %d pending calendar event edits at capacity", evicted)
	}
}

func (c *Client) replayCalendarEventEdits(ctx context.Context, chat string) {
	owner := c.cacheOwnerJID()
	if owner == "" || c.waClient().Store.MsgSecrets == nil {
		return
	}
	pending, err := c.store.PendingCalendarEventEdits(ctx, owner, chat)
	if err != nil {
		c.log.Warnf("Failed to read pending calendar event edits")
		return
	}
	for _, edit := range pending {
		if edit.OwnerJID != c.cacheOwnerJID() {
			return
		}
		done, err := c.replayCalendarEventEdit(ctx, edit)
		if err == nil && done {
			err = c.store.DropCalendarEventEdit(ctx, edit)
		}
		if err != nil {
			c.log.Warnf("Failed to process a pending calendar event edit")
		}
	}
}

// replayCalendarEventEdit reports when a receipt can be dropped. A retry can
// fill in missing keys or aliases. Applying a revision is idempotent if the
// daemon stops between updating the cache and acknowledging its receipt.
func (c *Client) replayCalendarEventEdit(ctx context.Context, pending store.PendingCalendarEventEdit) (bool, error) {
	chat, chatErr := types.ParseJID(pending.ChatJID)
	sender, senderErr := types.ParseJID(pending.SenderJID)
	edit := &waE2E.SecretEncryptedMessage{}
	info := types.MessageInfo{
		MessageSource: types.MessageSource{Chat: chat, Sender: sender, IsFromMe: pending.FromMe},
		ID:            pending.MessageID, Timestamp: pending.Timestamp,
	}
	if chatErr != nil || senderErr != nil || proto.Unmarshal(pending.Payload, edit) != nil || !validCalendarEventEdit(info, edit) {
		return true, nil
	}
	chatForms, err := c.store.JIDForms(ctx, pending.ChatJID)
	if err != nil {
		return false, err
	}
	key := edit.GetTargetMessageKey()
	if remote := key.GetRemoteJID(); remote != "" {
		target, err := types.ParseJID(remote)
		if err != nil {
			return true, nil
		}
		if !slices.Contains(chatForms, target.ToNonAD().String()) {
			// The other direct-chat address may become known later.
			return len(chatForms) > 1 || !eventUserJID(chat) || !eventUserJID(target) || target.Server == chat.Server, nil
		}
	}
	author := store.Author{FromMe: pending.FromMe}
	if pending.FromMe {
		device := c.waClient().Store
		if sender.String() != pending.OwnerJID && sender != device.LID.ToNonAD() {
			return true, nil
		}
	} else {
		senderForms, err := c.store.JIDForms(ctx, pending.SenderJID)
		if err != nil {
			return false, err
		}
		if eventUserJID(chat) && !slices.Contains(senderForms, pending.ChatJID) {
			return false, nil
		}
		for _, form := range senderForms {
			jid, _ := types.ParseJID(form)
			author.Senders = append(author.Senders, jid.User)
		}
	}
	if found, err := c.store.HasCalendarEvent(ctx, pending.ChatJID, key.GetID()); err != nil || !found {
		return false, err
	}
	content, err := c.decryptEdit(ctx, &events.Message{Info: info, Message: &waProto.Message{SecretEncryptedMessage: edit}})
	if err != nil {
		// The SDK may still be missing the original message's secret.
		return false, nil
	}
	event := calendarEventOf(content)
	if event == nil {
		return true, nil
	}
	_, err = c.store.ApplyCalendarEventEdit(ctx, pending.ChatJID, key.GetID(), author, calendarEventText(content), *event, pending.Timestamp)
	return err == nil, err
}
