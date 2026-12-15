package client

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"

	"google.golang.org/protobuf/proto"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
)

// SendPoll sends a poll message. options are presented in the order given.
// selectableCount is clamped to 1 when <= 0.
func (c *Client) SendPoll(ctx context.Context, recipient, question string, options []string, selectableCount int) SendResult {
	if len(options) < 2 {
		return SendResult{Success: false, Message: "poll needs at least 2 options"}
	}
	if !c.isConnected() {
		return SendResult{Success: false, Message: "Not connected to WhatsApp"}
	}
	if selectableCount <= 0 {
		selectableCount = 1
	}

	recipientJID, err := parseRecipient(recipient)
	if err != nil {
		return SendResult{Success: false, Message: err.Error()}
	}

	// BuildPollCreation generates the 32-byte MessageSecret and wires it onto
	// MessageContextInfo so that votes on the poll can be decrypted later.
	wa := c.waClient()
	timer, err := c.disappearingTimer(ctx, wa, recipientJID)
	if err != nil {
		return SendResult{Message: err.Error()}
	}
	msg := wa.BuildPollCreation(question, options, selectableCount)
	applyDisappearingTimer(msg, timer)

	resp, err := c.dispatchNewMessage(ctx, wa, recipientJID, msg)
	if err != nil {
		return SendResult{Success: false, Message: fmt.Sprintf("Error sending poll: %v", err)}
	}

	c.persistSent(ctx, recipientJID, resp.ID, question, "", msg)

	// Cache option names locally so incoming vote SHA-256 hashes can be reversed.
	if err := c.store.StorePollMetadataWithLimit(ctx, resp.ID, c.cacheChatJID(recipientJID), options, selectableCount); err != nil {
		c.log.Warnf("Failed to store poll metadata for %s: %v", resp.ID, err)
	}

	return SendResult{
		Success: true,
		Message: fmt.Sprintf("Poll sent to %s", recipient),
		ID:      resp.ID,
	}
}

// SendPollVote casts a vote on a previously-seen poll. pollMessageID is the
// original poll's message ID. options must exactly match the option names
// on the poll creation message.
func (c *Client) SendPollVote(ctx context.Context, chatJID, pollMessageID string, options []string) SendResult {
	if !c.isConnected() {
		return SendResult{Success: false, Message: "Not connected to WhatsApp"}
	}
	if pollMessageID == "" {
		return SendResult{Success: false, Message: "poll_message_id is required"}
	}
	if len(options) == 0 {
		return SendResult{Success: false, Message: "options must not be empty"}
	}

	chat, err := parseRecipient(chatJID)
	if err != nil {
		return SendResult{Success: false, Message: err.Error()}
	}

	cacheChat, err := c.store.ResolvePollChat(ctx, pollMessageID, chat.String())
	if err != nil {
		return SendResult{Message: "Poll is unavailable in this chat: " + err.Error()}
	}
	allowed, err := c.store.GetPollOptions(ctx, pollMessageID, cacheChat)
	if err != nil {
		return SendResult{Message: "Unable to verify poll options: " + err.Error()}
	}
	limit, err := c.store.GetPollSelectionLimit(ctx, pollMessageID, cacheChat)
	if err != nil {
		return SendResult{Message: "Poll is unavailable: " + err.Error()}
	}
	if limit > 0 && len(options) > limit {
		return SendResult{Message: fmt.Sprintf("Select at most %d poll options", limit)}
	}
	seen := make(map[string]struct{}, len(options))
	for _, option := range options {
		if option == "" || !slices.Contains(allowed, option) {
			return SendResult{Message: "Each selection must exactly match a poll option"}
		}
		if _, exists := seen[option]; exists {
			return SendResult{Message: "Select each poll option at most once"}
		}
		seen[option] = struct{}{}
	}
	voter := c.cacheOwnerJID()
	if voter == "" {
		return SendResult{Message: "Unable to verify the voting account"}
	}

	// Look up the original sender and authorship so BuildPollVote constructs the
	// matching PollCreationMessageKey (including FromMe for self-created polls).
	creator, isFromMe, err := c.store.GetPollOrigin(ctx, pollMessageID, cacheChat)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return SendResult{Success: false, Message: "poll not found in cache — wait for message sync"}
		}
		return SendResult{Success: false, Message: fmt.Sprintf("Error looking up poll: %v", err)}
	}
	device := c.waClient().Store
	wireChat, wireSender, err := c.store.PollWireOrigin(ctx, device.GetJID().String(), chat.String(), pollMessageID)
	if err != nil {
		return SendResult{Message: "Unable to verify the poll's original chat and author"}
	}
	chat, err = types.ParseJID(wireChat)
	if err != nil || chat.IsEmpty() {
		return SendResult{Message: "Unable to verify the poll's original chat"}
	}
	sender, err := types.ParseJID(wireSender)
	if err != nil || sender.IsEmpty() {
		return SendResult{Message: "Unable to verify the poll author"}
	}
	var expected types.JID
	switch chat.Server {
	case types.GroupServer:
		if isFromMe {
			creator = device.GetJID().User
		}
		expected, err = c.resolveGroupSender(ctx, chat, creator)
		// The group can change addressing modes after a poll was sent.
		// Verify an alias against the current participant, then keep the
		// original sender in the vote key and encryption context.
		if err == nil {
			switch {
			case expected.Server == types.DefaultUserServer && sender.Server == types.HiddenUserServer:
				expected, err = verifiedLIDForReactionPN(ctx, device.LIDs, expected)
			case expected.Server == types.HiddenUserServer && sender.Server == types.DefaultUserServer:
				expected, err = verifiedPNForReactionLID(ctx, device.LIDs, expected)
			}
		}
	case types.HiddenUserServer, types.DefaultUserServer:
		expected = chat.ToNonAD()
		if isFromMe {
			expected = device.GetJID().ToNonAD()
			if sender.Server == types.HiddenUserServer {
				expected = device.GetLID().ToNonAD()
			}
		} else if sender != expected && sender.Server != expected.Server {
			if sender.Server == types.HiddenUserServer {
				expected, err = device.LIDs.GetLIDForPN(ctx, expected)
			} else if sender.Server == types.DefaultUserServer {
				expected, err = device.LIDs.GetPNForLID(ctx, expected)
			}
		}
	}
	if err != nil || sender != expected || (sender.Server != types.DefaultUserServer && sender.Server != types.HiddenUserServer) {
		return SendResult{Message: "The recorded poll author does not match the verified chat identity"}
	}

	msgInfo := &types.MessageInfo{
		MessageSource: types.MessageSource{
			Chat:     chat,
			Sender:   sender,
			IsFromMe: isFromMe,
			IsGroup:  chat.Server == types.GroupServer,
		},
		ID: pollMessageID,
	}

	voteMsg, err := c.waClient().BuildPollVote(ctx, msgInfo, options)
	if err != nil {
		return SendResult{Success: false, Message: fmt.Sprintf("Error building poll vote: %v", err)}
	}

	resp, err := c.dispatchNewMessage(ctx, c.waClient(), chat, voteMsg)
	if err != nil {
		return SendResult{Success: false, Message: fmt.Sprintf("Error sending poll vote: %v", err)}
	}

	// Persist our own vote locally using the same non-AD owner JID as incoming
	// votes so GetPollResults reflects votes cast via SendPollVote immediately.
	message := fmt.Sprintf("Poll vote sent to %s", chatJID)
	ts := resp.Timestamp
	now := time.Now()
	if ts.IsZero() {
		ts = time.UnixMilli(voteMsg.GetPollUpdateMessage().GetSenderTimestampMS())
	}
	if ts.After(now) {
		ts = now
	}
	if err := c.store.StorePollVote(ctx, pollMessageID, cacheChat, voter, options, ts); err != nil {
		c.log.Warnf("Failed to store local poll vote for %s: %v", c.redactor.MsgID(pollMessageID), c.redactor.Err(err))
		message += ". The local tally could not be updated."
	}

	return SendResult{
		Success: true,
		Message: message,
		ID:      resp.ID,
	}
}

// PollResults is the shape returned by GetPollResults.
type PollResults struct {
	PollMessageID string         `json:"poll_message_id"`
	ChatJID       string         `json:"chat_jid"`
	Tally         map[string]int `json:"tally"` // option name -> vote count
}

// GetPollResults returns the tally of votes on a poll we have metadata for.
// Returns sql.ErrNoRows wrapped if the poll is not in the local cache yet.
// Does not require an active connection — reads strictly from the local cache.
func (c *Client) GetPollResults(ctx context.Context, chatJID, pollMessageID string) (*PollResults, error) {
	if chatJID == "" {
		return nil, errors.New("chat_jid is required")
	}
	if pollMessageID == "" {
		return nil, errors.New("poll_message_id is required")
	}
	if c.store == nil {
		return nil, errors.New("poll store not initialised")
	}
	opts, results, err := c.store.GetPollResults(ctx, pollMessageID, chatJID)
	if err != nil {
		return nil, err
	}
	tally := make(map[string]int, len(opts))
	for _, o := range opts {
		tally[o] = 0
	}
	for _, r := range results {
		tally[r.Option] = r.Votes
	}
	return &PollResults{
		PollMessageID: pollMessageID,
		ChatJID:       chatJID,
		Tally:         tally,
	}, nil
}

// SendContactCard sends a contact vCard. If vcardOverride is non-empty, it is
// sent verbatim; otherwise buildVCard(name, phone) synthesises a vCard 3.0.
func (c *Client) SendContactCard(ctx context.Context, recipient, name, phone, vcardOverride string) SendResult {
	if !c.isConnected() {
		return SendResult{Success: false, Message: "Not connected to WhatsApp"}
	}
	if name == "" && phone == "" && vcardOverride == "" {
		return SendResult{Success: false, Message: errors.New("contact requires name, phone, or vcard").Error()}
	}

	recipientJID, err := parseRecipient(recipient)
	if err != nil {
		return SendResult{Success: false, Message: err.Error()}
	}

	vcard := vcardOverride
	if vcard == "" {
		vcard = buildVCard(name, phone)
	}

	displayName := name
	if displayName == "" {
		displayName = phone
	}

	wa := c.waClient()
	timer, err := c.disappearingTimer(ctx, wa, recipientJID)
	if err != nil {
		return SendResult{Message: err.Error()}
	}
	msg := &waE2E.Message{
		ContactMessage: &waE2E.ContactMessage{
			DisplayName: proto.String(displayName),
			Vcard:       proto.String(vcard),
		},
	}
	applyDisappearingTimer(msg, timer)

	resp, err := c.dispatchNewMessage(ctx, wa, recipientJID, msg)
	if err != nil {
		return SendResult{Success: false, Message: fmt.Sprintf("Error sending contact card: %v", err)}
	}

	c.persistSent(ctx, recipientJID, resp.ID, displayName+" (contact card)", "", msg)

	return SendResult{
		Success: true,
		Message: fmt.Sprintf("Contact card sent to %s", recipient),
		ID:      resp.ID,
	}
}
