package client

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types"

	"github.com/sealjay/mcp-whatsapp/internal/store"
)

const (
	sendOutcomeConfirmed = "confirmed"
	sendOutcomeUnknown   = "unknown"
	sendOutcomeConflict  = "conflict"
	sendOutcomeRefused   = "refused"
	clientMessageIDMax   = 128
)

// SendWithClientMessageID sends text at most once for an account-scoped key.
// Replays return the stored outcome without repeating preflight, preview,
// send, cache or read-acknowledgement work.
func (c *Client) SendWithClientMessageID(ctx context.Context, recipient, message string, mentions []string, linkPreview, markChatRead bool, clientMessageID string) SendResult {
	if err := validateClientMessageID(clientMessageID); err != nil {
		return keyedRefusal(err.Error())
	}
	chat, err := parseRecipient(recipient)
	if err != nil {
		return keyedRefusal(err.Error())
	}
	if c.store == nil {
		return keyedRefusal("send attempt storage is unavailable")
	}
	wa := c.waClient()
	owner, ok := verifiedSendOwner(wa)
	if !ok || c.store.CheckAccount(ctx, owner, false, false) != nil {
		return keyedRefusal("could not verify the active WhatsApp account")
	}

	keyHash, fingerprintHash, err := c.store.HashSendAttempt(clientMessageID, sendRequestFingerprint(chat, message, mentions, markChatRead, linkPreview))
	if err != nil {
		return keyedRefusal("restore the matching send-ledger.key with messages.db and restart before retrying this ID")
	}
	reservedID := string(wa.GenerateMessageID())
	attempt, created, err := c.store.ReserveSendAttempt(ctx, owner, keyHash, fingerprintHash, reservedID, store.MaxSendAttempts)
	if err != nil {
		if err == store.ErrSendAttemptConflict {
			return SendResult{Outcome: sendOutcomeConflict, Message: err.Error()}
		}
		if err == store.ErrSendAttemptCapacity {
			return keyedRefusal(err.Error())
		}
		return keyedRefusal("could not safely reserve this send; no WhatsApp operation was started")
	}
	if !created {
		return replaySendAttempt(attempt, recipient)
	}

	refuse := func(reason string) SendResult {
		save, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if err := c.store.FinishSendAttempt(save, owner, keyHash, "refused", reservedID); err != nil {
			return unknownSendAttempt(reservedID)
		}
		return SendResult{Outcome: sendOutcomeRefused, Message: "Not sent. This ID cannot be reused for a new attempt. Resolve the problem and use a new client_message_id: " + reason}
	}
	var targets []types.JID
	if len(mentions) > 0 {
		if chat.Server != types.GroupServer || chat.User == "" || chat != chat.ToNonAD() || chat.String() != strings.TrimSpace(recipient) {
			return refuse("mentions require a full group recipient JID")
		}
		targets, err = parseMentionTargets(mentions)
		if err != nil {
			return refuse(err.Error())
		}
	}
	if !c.sessionStillCurrent(ctx, wa, owner) || !c.connectedForSession(wa) {
		return refuse("WhatsApp session is unavailable or changed")
	}
	if err := c.checkSendRate(ctx, chat); err != nil {
		return refuse(err.Error())
	}
	if !c.sessionStillCurrent(ctx, wa, owner) {
		return refuse("WhatsApp session changed before preflight")
	}

	var (
		timer     uint32
		groupInfo *types.GroupInfo
		mentioned []string
	)
	if chat.Server == types.GroupServer {
		groupInfo, err = c.groupSendInfo(ctx, wa, chat)
		if err != nil {
			return refuse(err.Error())
		}
		timer = groupInfo.DisappearingTimer
		if len(targets) > 0 {
			mentioned, err = resolveMentions(groupInfo, message, targets)
			if err != nil {
				return refuse(err.Error())
			}
		}
	}
	if !c.sessionStillCurrent(ctx, wa, owner) {
		return refuse("WhatsApp session changed before preview")
	}

	opts := SendMediaOptions{Recipient: recipient, Caption: message, linkPreview: linkPreview}
	outgoing := c.textMessage(ctx, opts, mentioned)
	applyDisappearingTimer(outgoing, timer)
	if !c.sessionStillCurrent(ctx, wa, owner) {
		return refuse("WhatsApp session changed before send")
	}

	resp, err := c.sendWithSession(ctx, wa, chat, outgoing, whatsmeow.SendRequestExtra{ID: types.MessageID(reservedID)})
	if err != nil {
		return unknownSendAttempt(reservedID)
	}
	messageID := string(resp.ID)
	if messageID == "" {
		messageID = reservedID
	}
	// An acknowledgement outlives the HTTP request. Only local writes may
	// finish after cancellation, never a read receipt or another send.
	save, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	ledgerErr := c.store.FinishSendAttempt(save, owner, keyHash, "confirmed", messageID)

	chatName := c.store.FindChatName(c.cacheChatJID(chat))
	if groupInfo != nil && groupInfo.Name != "" {
		chatName = groupInfo.Name
	}
	if chatName == "" && groupInfo == nil && wa.Store != nil && wa.Store.Contacts != nil {
		if contact, err := wa.Store.Contacts.GetContact(ctx, chat); err == nil {
			chatName = contact.FullName
			if chatName == "" {
				chatName = contact.FirstName
			}
		}
	}
	if chatName == "" {
		chatName = chat.User
	}
	c.persistSentWithName(save, wa, chat, messageID, message, "", outgoing, chatName)
	if ledgerErr != nil {
		return SendResult{Success: true, Outcome: sendOutcomeConfirmed, ID: messageID, Message: "WhatsApp confirmed the send but the retry record could not be updated. Do not resend. A retry may report unknown."}
	}
	if markChatRead && ctx.Err() == nil && c.sessionStillCurrent(ctx, wa, owner) {
		markRead := c.keyedMarkChatRead
		if markRead == nil {
			markRead = c.markChatRead
		}
		_, _ = markRead(ctx, wa, chat.String(), 50)
	}
	return SendResult{
		Success: true,
		Message: fmt.Sprintf("Message sent to %s", recipient),
		ID:      messageID,
		Outcome: sendOutcomeConfirmed,
	}
}

func validateClientMessageID(id string) error {
	if id == "" || len(id) > 4*clientMessageIDMax || !utf8.ValidString(id) || utf8.RuneCountInString(id) > clientMessageIDMax || strings.TrimSpace(id) == "" {
		return fmt.Errorf("client_message_id must contain 1 to %d printable characters", clientMessageIDMax)
	}
	for _, r := range id {
		if !unicode.IsPrint(r) {
			return fmt.Errorf("client_message_id must contain 1 to %d printable characters", clientMessageIDMax)
		}
	}
	return nil
}

func verifiedSendOwner(wa *whatsmeow.Client) (string, bool) {
	if wa == nil || wa.Store == nil || wa.Store.ID == nil {
		return "", false
	}
	id := *wa.Store.ID
	if id.Server != types.DefaultUserServer || id.User == "" || !isAllDigits(id.User) {
		return "", false
	}
	return id.ToNonAD().String(), true
}

func (c *Client) sessionStillCurrent(ctx context.Context, wa *whatsmeow.Client, owner string) bool {
	if c.waClient() != wa {
		return false
	}
	currentOwner, ok := verifiedSendOwner(wa)
	if !ok || currentOwner != owner {
		return false
	}
	return c.store.CheckAccount(ctx, owner, false, false) == nil
}

func (c *Client) connectedForSession(wa *whatsmeow.Client) bool {
	if c.isConnected != nil {
		return c.isConnected() && c.waClient() == wa
	}
	return wa != nil && wa.IsConnected()
}

func sendRequestFingerprint(chat types.JID, message string, mentions []string, markChatRead, linkPreview bool) [32]byte {
	// A versioned tuple of JSON primitives avoids delimiter ambiguities. Nil and empty mentions are equivalent.
	if len(mentions) == 0 {
		mentions = nil
	}
	encoded, _ := json.Marshal([]any{1, chat.String(), message, mentions, markChatRead, linkPreview})
	return sha256.Sum256(encoded)
}

func replaySendAttempt(attempt store.SendAttempt, recipient string) SendResult {
	switch attempt.Status {
	case "confirmed":
		return SendResult{Success: true, Message: fmt.Sprintf("Message sent to %s", recipient), ID: attempt.MessageID, Outcome: sendOutcomeConfirmed}
	case "refused":
		return SendResult{Outcome: sendOutcomeRefused, Message: "previous attempt was refused before WhatsApp send; use a new client_message_id after correcting the request"}
	default:
		return unknownSendAttempt(attempt.MessageID)
	}
}

func unknownSendAttempt(messageID string) SendResult {
	return SendResult{ID: messageID, Outcome: sendOutcomeUnknown, Message: "send may still be in progress or have reached WhatsApp; retry with the same client_message_id to check, and check the chat before using a new ID"}
}

func keyedRefusal(message string) SendResult {
	return SendResult{Outcome: sendOutcomeRefused, Message: message}
}
