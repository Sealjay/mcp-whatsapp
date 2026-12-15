package client

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	"go.mau.fi/whatsmeow"
	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/types"

	"github.com/sealjay/mcp-whatsapp/internal/ratelimit"
)

// MarkRead marks messageIDs as read for the given chat. senderJID is the
// original sender (required by WhatsApp for group reads); empty string is
// treated as the chat JID itself.
func (c *Client) MarkRead(ctx context.Context, chatJID string, messageIDs []string, senderJID string) error {
	wa := c.waClient()
	if !c.apiFor(wa).IsConnected() {
		return errors.New("not connected to WhatsApp")
	}
	if len(messageIDs) == 0 {
		return errors.New("no message IDs specified")
	}
	chat, err := types.ParseJID(chatJID)
	if err != nil {
		return fmt.Errorf("invalid chat JID: %w", err)
	}
	var sender types.JID
	if senderJID != "" {
		sender, err = types.ParseJID(senderJID)
		if err != nil {
			return fmt.Errorf("invalid sender JID: %w", err)
		}
	}

	ids := make([]types.MessageID, len(messageIDs))
	for i, id := range messageIDs {
		ids[i] = types.MessageID(id)
	}

	return c.sendReadBatch(ctx, wa.Store, chat, sender, ids, c.apiFor(wa).MarkRead)
}

// MarkChatRead acks recent incoming messages in a chat so the phone stops
// showing unread badges. Returns the number of messages acked.
func (c *Client) MarkChatRead(ctx context.Context, chatJID string, limit int) (int, error) {
	return c.markChatRead(ctx, c.waClient(), chatJID, limit)
}

func (c *Client) markChatRead(ctx context.Context, wa *whatsmeow.Client, chatJID string, limit int) (int, error) {
	if !c.apiFor(wa).IsConnected() {
		return 0, errors.New("not connected to WhatsApp")
	}
	chat, err := types.ParseJID(chatJID)
	if err != nil {
		return 0, fmt.Errorf("invalid chat JID: %w", err)
	}
	rawIDs, rawSenders, err := c.store.RecentIncomingMessages(ctx, chatJID, limit)
	if err != nil {
		return 0, fmt.Errorf("load recent messages: %w", err)
	}
	if len(rawIDs) == 0 {
		return 0, nil
	}
	// Group by sender JID: MarkRead is batched per (chat, sender).
	bySender := map[string][]types.MessageID{}
	for i, id := range rawIDs {
		bySender[rawSenders[i]] = append(bySender[rawSenders[i]], types.MessageID(id))
	}
	count := 0
	for senderRaw, ids := range bySender {
		var sender types.JID
		if senderRaw != "" {
			parsed, err := types.ParseJID(senderRaw)
			if err == nil && parsed.User != "" {
				sender = parsed
			} else {
				// Sender stored as bare phone number; fall back to default user server.
				sender = types.JID{User: senderRaw, Server: types.DefaultUserServer}
			}
		}
		if err := c.sendReadBatch(ctx, wa.Store, chat, sender, ids, c.apiFor(wa).MarkRead); err != nil {
			return count, fmt.Errorf("mark read (sender=%s): %w", senderRaw, err)
		}
		count += len(ids)
	}
	return count, nil
}

// inferReactionSender returns the cached sender in the addressing mode the
// target chat uses. Direct-chat aliases are resolved only for the cache lookup;
// the caller keeps the original chat JID for the outbound reaction.
func (c *Client) inferReactionSender(ctx context.Context, chat types.JID, messageID string) (types.JID, error) {
	cacheChat := c.cacheChatJID(chat)
	sender, fromMe, err := c.store.GetMessageOrigin(messageID, cacheChat)
	if err != nil {
		if chat.Server == types.GroupServer {
			return types.EmptyJID, fmt.Errorf("cannot infer reaction participant for group message %q: %w; pass sender_jid explicitly or cache the target message", messageID, err)
		}
		return types.EmptyJID, fmt.Errorf("cannot infer reaction sender for message %q: %w; pass sender_jid explicitly or cache the target message", messageID, err)
	}
	if fromMe {
		return types.EmptyJID, nil
	}
	if chat.Server != types.GroupServer {
		if sender == "" {
			return chat, nil
		}
		inferred, err := parseRecipient(sender)
		if err != nil {
			return types.EmptyJID, fmt.Errorf("invalid cached reaction sender: %w", err)
		}
		return inferred, nil
	}
	if sender == "" {
		return types.EmptyJID, fmt.Errorf("cannot infer reaction participant for group message %q: the cached sender is unknown; pass sender_jid explicitly or refresh the message cache", messageID)
	}

	participant, err := c.resolveGroupSender(ctx, chat, sender)
	if err != nil {
		return types.EmptyJID, fmt.Errorf("cannot infer reaction participant for group message %q: %w; pass sender_jid explicitly or refresh the cached PN/LID mapping", messageID, err)
	}
	return participant, nil
}

// SendReaction adds (or clears, if emoji is empty) a reaction to a message.
// When senderJID is empty, the cached message and group addressing mode infer
// the target sender where possible. It goes through the send rate limiter:
// the reaction reaches the recipient's devices as a message.
func (c *Client) SendReaction(ctx context.Context, chatJID, messageID, senderJID, emoji string) error {
	if !c.IsConnected() {
		return errors.New("not connected to WhatsApp")
	}
	chat, err := parseRecipient(chatJID)
	if err != nil {
		return fmt.Errorf("invalid chat JID: %w", err)
	}
	var sender types.JID
	if senderJID != "" {
		sender, err = parseRecipient(senderJID)
		if err != nil {
			return fmt.Errorf("invalid sender JID: %w", err)
		}
	} else {
		sender, err = c.inferReactionSender(ctx, chat, messageID)
		if err != nil {
			return err
		}
	}

	wa := c.waClient()
	owner := c.reactionOwner()
	reaction := wa.BuildReaction(chat, sender, types.MessageID(messageID), emoji)
	resp, err := c.dispatchNewMessage(ctx, wa, chat, reaction)
	if err != nil {
		return fmt.Errorf("send reaction: %w", err)
	}
	at := reactionTime(reaction.GetReactionMessage().GetSenderTimestampMS(), resp.Timestamp)
	save, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := c.store.RecordReaction(save, owner, chat.ToNonAD().String(), messageID, owner, emoji, at, resp.ID); err != nil {
		c.log.Warnf("Failed to cache acknowledged reaction: %s", c.redactor.Err(err))
	}
	return nil
}

// SendReply sends a text reply that quotes targetMessageID from chatJID. Like
// Send, it goes through the send rate limiter and caches the sent message.
func (c *Client) SendReply(ctx context.Context, chatJID, targetMessageID, targetSenderJID, body string) error {
	if !c.IsConnected() {
		return errors.New("not connected to WhatsApp")
	}
	chat, err := parseRecipient(chatJID)
	if err != nil {
		return fmt.Errorf("invalid chat JID: %w", err)
	}

	participant := ""
	if targetSenderJID != "" {
		sender, err := parseRecipient(targetSenderJID)
		if err != nil {
			return fmt.Errorf("invalid target sender JID: %w", err)
		}
		// ContextInfo.Participant expects a JID string for group quotes.
		participant = sender.ToNonAD().String()
	}

	ctxInfo := &waProto.ContextInfo{
		StanzaID: proto.String(targetMessageID),
	}
	if participant != "" {
		ctxInfo.Participant = proto.String(participant)
	}

	wa := c.waClient()
	timer, err := c.disappearingTimer(ctx, wa, chat)
	if err != nil {
		return err
	}
	msg := &waProto.Message{
		ExtendedTextMessage: &waProto.ExtendedTextMessage{
			Text:        proto.String(body),
			ContextInfo: ctxInfo,
		},
	}
	applyDisappearingTimer(msg, timer)

	resp, err := c.dispatchNewMessage(ctx, wa, chat, msg)
	if err != nil {
		return fmt.Errorf("send reply: %w", err)
	}
	// Cache the reply like Send does. The row records the quoted message ID
	// and sender; the quoted text is not sent, so get_message_context reads
	// it from the cached original.
	c.persistSent(ctx, chat, resp.ID, body, "", msg)
	return nil
}

// EditMessage edits a previously-sent message. The new body becomes the new
// conversation text.
func (c *Client) EditMessage(ctx context.Context, chatJID, messageID, newBody string) error {
	if !c.waClient().IsConnected() {
		return errors.New("not connected to WhatsApp")
	}
	chat, err := types.ParseJID(chatJID)
	if err != nil {
		return fmt.Errorf("invalid chat JID: %w", err)
	}

	newContent := &waProto.Message{
		Conversation: proto.String(newBody),
	}
	edit := c.waClient().BuildEdit(chat, types.MessageID(messageID), newContent)
	if _, err := c.dispatchMessage(ctx, c.waClient(), chat, edit); err != nil {
		return fmt.Errorf("send edit: %w", err)
	}
	c.recordOwnEdit(ctx, chat, messageID, newBody)
	return nil
}

// DeleteMessage revokes a message for everyone. senderJID is required only
// when revoking someone else's message as a group admin; for your own
// messages pass "".
func (c *Client) DeleteMessage(ctx context.Context, chatJID, messageID, senderJID string) error {
	if !c.waClient().IsConnected() {
		return errors.New("not connected to WhatsApp")
	}
	chat, err := types.ParseJID(chatJID)
	if err != nil {
		return fmt.Errorf("invalid chat JID: %w", err)
	}
	var sender types.JID
	if senderJID != "" {
		sender, err = types.ParseJID(senderJID)
		if err != nil {
			return fmt.Errorf("invalid sender JID: %w", err)
		}
	}

	revoke := c.waClient().BuildRevoke(chat, sender, types.MessageID(messageID))
	if _, err := c.dispatchMessage(ctx, c.waClient(), chat, revoke); err != nil {
		return &dispatchError{fmt.Errorf("send revoke: %w", err)}
	}
	c.recordOwnRevoke(ctx, chat, revoke.GetProtocolMessage().GetKey())
	return nil
}

// SendTyping sets chat presence to "composing" when active is true, or
// "paused" when false. kind may be "audio" to indicate a voice recording.
func (c *Client) SendTyping(ctx context.Context, chatJID string, active bool, kind string) error {
	if !c.waClient().IsConnected() {
		return errors.New("not connected to WhatsApp")
	}
	chat, err := types.ParseJID(chatJID)
	if err != nil {
		return fmt.Errorf("invalid chat JID: %w", err)
	}

	state := types.ChatPresencePaused
	if active {
		state = types.ChatPresenceComposing
	}
	media := types.ChatPresenceMediaText
	if strings.EqualFold(kind, "audio") {
		media = types.ChatPresenceMediaAudio
	}

	return c.waClient().SendChatPresence(ctx, chat, state, media)
}

// IsOnWhatsApp checks whether each phone number (digits only) is registered
// on WhatsApp. Returns a map keyed by the input phone string.
func (c *Client) IsOnWhatsApp(ctx context.Context, phones []string) (map[string]bool, error) {
	if !c.waClient().IsConnected() {
		return nil, errors.New("not connected to WhatsApp")
	}
	if len(phones) == 0 {
		return map[string]bool{}, nil
	}

	// usync burst guard — WhatsApp rate-limits contact-discovery (usync)
	// harder than sends, and a parallel fanout that verifies each recipient
	// trips it first. One IsOnWhatsApp call is one usync regardless of batch
	// size. The operator override bypasses it, same as sends.
	if c.limiter != nil && !ratelimit.BypassFromContext(ctx) {
		if d := c.limiter.AllowUsync(); !d.Allowed {
			return nil, fmt.Errorf("rate limited: %s — retry in %s (set the X-Rate-Limit-Override header to bypass)",
				d.Reason, d.RetryAfter.Round(time.Second))
		}
	}

	// WhatsApp expects a leading '+' on phone queries.
	queries := make([]string, len(phones))
	for i, p := range phones {
		if strings.HasPrefix(p, "+") {
			queries[i] = p
		} else {
			queries[i] = "+" + p
		}
	}

	resp, err := c.waClient().IsOnWhatsApp(ctx, queries)
	if err != nil {
		return nil, fmt.Errorf("is on whatsapp: %w", err)
	}

	result := make(map[string]bool, len(phones))
	// Pre-seed every input to false so callers always get an entry.
	for _, p := range phones {
		result[p] = false
	}
	for _, r := range resp {
		// Match by the query string used, then fall back to JID.User.
		key := strings.TrimPrefix(r.Query, "+")
		if _, ok := result[key]; ok {
			result[key] = r.IsIn
			continue
		}
		if _, ok := result[r.JID.User]; ok {
			result[r.JID.User] = r.IsIn
		}
	}
	return result, nil
}
