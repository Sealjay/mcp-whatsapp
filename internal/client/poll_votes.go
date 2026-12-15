package client

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"time"

	"go.mau.fi/whatsmeow"
	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"

	"github.com/sealjay/mcp-whatsapp/internal/store"
)

// applyPollCreation handles a poll-creation message: it gives the row a
// readable "[poll] <question>" body when it has none and returns the option
// names, which must be cached so vote SHA-256 hashes can be decoded later.
// Returns nil for any other message.
func applyPollCreation(nm *normalizedMessage, m *waProto.Message) []string {
	pc := pollCreation(m)
	if pc == nil {
		return nil
	}
	if nm.msg.Content == "" {
		nm.msg.Content = "[poll] " + pc.GetName()
	}
	nm.pollSelectionLimit = int(pc.GetSelectableOptionsCount())
	if m.GetPollCreationMessageV3() == pc {
		nm.pollSelectionLimit = 1
	}
	return extractPollOptionNames(pc)
}

// pollCreation returns the poll from whichever field carries it. WhatsApp
// clients put some polls in versioned fields (single-answer polls in V3,
// announcement-group polls in V2); every version is voted on the same way.
func pollCreation(m *waProto.Message) *waProto.PollCreationMessage {
	for _, pc := range []*waProto.PollCreationMessage{
		m.GetPollCreationMessage(),
		m.GetPollCreationMessageV2(),
		m.GetPollCreationMessageV3(),
		m.GetPollCreationMessageV5(),
		m.GetPollCreationMessageV6(),
	} {
		if pc != nil {
			return pc
		}
	}
	return nil
}

// pendingVote is a history-sync poll vote waiting for its batch to be stored.
// pending is set for an encrypted PollUpdateMessage; otherwise the vote arrived
// already decrypted on the poll itself (WebMessageInfo.PollUpdates).
type pendingVote struct {
	pending  *store.PendingPollVote
	voter    string
	pollID   string
	selected [][]byte
	at       time.Time
}

// aggregatedPollVotes returns the votes WhatsApp attaches to a poll in
// history sync. Each carries the selected option hashes in the clear.
func (c *Client) aggregatedPollVotes(info *waProto.WebMessageInfo, pollID, chatJID string, isGroup bool, ownID string, pollTS time.Time) []pendingVote {
	var votes []pendingVote
	for _, pu := range info.GetPollUpdates() {
		key := pu.GetPollUpdateMessageKey()
		var voter string
		switch {
		case key.GetFromMe():
			if ownID != "" {
				voter = ownID + "@" + types.DefaultUserServer
			}
		case key.GetParticipant() != "":
			voter = c.store.ResolveLIDToJID(key.GetParticipant())
		case !isGroup:
			voter = chatJID
		}
		at := pollTS
		if ms := pu.GetSenderTimestampMS(); ms > 0 {
			at = time.UnixMilli(ms)
		} else if ms := pu.GetServerTimestampMS(); ms > 0 {
			at = time.UnixMilli(ms)
		}
		votes = append(votes, pendingVote{
			voter:    voter,
			pollID:   pollID,
			selected: pu.GetVote().GetSelectedOptions(),
			at:       at,
		})
	}
	return votes
}

// extractPollOptionNames pulls the option names out of a PollCreationMessage.
// Returns nil if the input is nil or the options list is empty.
func extractPollOptionNames(pc *waProto.PollCreationMessage) []string {
	if pc == nil {
		return nil
	}
	opts := pc.GetOptions()
	if len(opts) == 0 {
		return nil
	}
	out := make([]string, 0, len(opts))
	for _, o := range opts {
		out = append(out, o.GetOptionName())
	}
	return out
}

// handlePollVote uses raw message identities for crypto, never tally aliases.
func (c *Client) handlePollVote(msg *events.Message, chatJID, voterJID string, pending *store.PendingPollVote) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	vote, err := c.waClient().DecryptPollVote(ctx, msg)
	if err != nil {
		return err
	}

	pollID := msg.Message.GetPollUpdateMessage().GetPollCreationMessageKey().GetID()
	return c.recordPollVote(ctx, pollID, chatJID, voterJID, vote.GetSelectedOptions(), msg.Info.Timestamp, pending)
}

// recordPollVote reverses a vote's SelectedOptions SHA-256 hashes against the
// cached option names and records the voter's current selection.
func (c *Client) recordPollVote(ctx context.Context, pollID, chatJID, voterJID string, selectedHashes [][]byte, ts time.Time, pending *store.PendingPollVote) error {
	if pollID == "" {
		return errors.New("poll vote missing poll creation message ID")
	}
	// Key the vote by account, not device, so a vote changed on another
	// device or replayed by history sync replaces the earlier one.
	voter, err := types.ParseJID(voterJID)
	if err != nil || voter.User == "" {
		return errors.New("poll vote missing valid voter")
	}
	if voter.Server == types.HiddenUserServer {
		pn, err := c.waClient().Store.LIDs.GetPNForLID(ctx, voter)
		if err != nil {
			return err
		}
		if !pn.IsEmpty() {
			voter = pn
		}
	}
	voterJID = voter.ToNonAD().String()

	// Scope lookup to our locally-observed chatJID; ignore key.RemoteJID to
	// prevent a crafted update from another chat polluting this chat's tally.
	chatJID, err = c.store.ResolvePollChat(ctx, pollID, chatJID)
	if err != nil {
		return err
	}
	options, err := c.store.GetPollOptions(ctx, pollID, chatJID)
	if err != nil {
		return err
	}

	optionHashes := whatsmeow.HashPollOptions(options)
	selected := make([]string, 0, len(selectedHashes))
	for _, h := range selectedHashes {
		for i, known := range optionHashes {
			if bytes.Equal(h, known) {
				selected = append(selected, options[i])
				break
			}
		}
	}

	// Clamp the peer-supplied timestamp to now so a malicious far-future value
	// can't permanently suppress later legitimate updates via the replay guard.
	if pending != nil {
		err = c.store.CompletePendingPollVote(ctx, *pending, pollID, chatJID, voterJID, selected, pending.Timestamp)
	} else {
		if now := time.Now(); ts.After(now) {
			ts = now
		}
		err = c.store.StorePollVote(ctx, pollID, chatJID, voterJID, selected, ts)
	}
	if err != nil {
		return err
	}

	c.log.Debugf("Recorded poll vote from %s on poll %s with %d selections", c.redactor.JID(voterJID), c.redactor.MsgID(pollID), len(selected))
	return nil
}

func validatePendingPollMessage(msg *events.Message) error {
	if msg.Info.ID == "" || msg.Info.Timestamp.IsZero() || msg.Info.Chat.User == "" || msg.Info.Chat.Server == "" ||
		msg.Info.Sender.User == "" || msg.Info.Sender.Server == "" {
		return errors.New("invalid history poll vote identity")
	}
	update := msg.Message.GetPollUpdateMessage()
	key := update.GetPollCreationMessageKey()
	if key.GetID() == "" || len(update.GetVote().GetEncIV()) != 12 || len(update.GetVote().GetEncPayload()) < 16 {
		return errors.New("invalid history poll vote envelope")
	}
	if !key.GetFromMe() {
		sender := key.GetParticipant()
		if msg.Info.Chat.Server == types.DefaultUserServer || msg.Info.Chat.Server == types.HiddenUserServer {
			sender = key.GetRemoteJID()
		}
		jid, err := types.ParseJID(sender)
		if err != nil || jid.User == "" || (jid.Server != types.DefaultUserServer && jid.Server != types.HiddenUserServer) {
			return errors.New("invalid history poll creation key")
		}
	}
	return nil
}

func (c *Client) queueHistoryPollVote(ctx context.Context, msg *events.Message) *store.PendingPollVote {
	owner := c.cacheOwnerJID()
	if owner == "" {
		return nil
	}
	if err := validatePendingPollMessage(msg); err != nil {
		c.logPollVoteError(err)
		return nil
	}
	payload, err := proto.Marshal(msg.Message.GetPollUpdateMessage())
	if err != nil {
		c.logPollVoteError(err)
		return nil
	}
	if len(payload) > 16384 {
		c.log.Warnf("History poll vote exceeds 16 KiB; cached totals may be incomplete")
		return nil
	}
	saved, evicted, err := c.store.QueuePendingPollVote(ctx, store.PendingPollVote{
		OwnerJID: owner, ChatJID: msg.Info.Chat.String(), SenderJID: msg.Info.Sender.String(),
		MessageID: msg.Info.ID, Timestamp: msg.Info.Timestamp, Payload: payload,
	})
	if err != nil {
		c.logPollVoteError(err)
		return nil
	}
	if evicted > 0 {
		c.log.Warnf("Evicted %d oldest pending poll votes at capacity; cached totals may be incomplete", evicted)
	}
	return saved
}

func (c *Client) logPollVoteError(err error) {
	if err == nil {
		return
	}
	if errors.Is(err, sql.ErrNoRows) || errors.Is(err, whatsmeow.ErrOriginalMessageSecretNotFound) {
		c.log.Debugf("Poll vote deferred awaiting poll metadata or secret: %s", c.redactor.Err(err))
	} else {
		c.log.Warnf("Failed to process poll vote: %s", c.redactor.Err(err))
	}
}

func (c *Client) pendingPollVotes(chats []string) []store.PendingPollVote {
	owner := c.cacheOwnerJID()
	if owner == "" {
		return nil
	}
	pending, err := c.store.PendingPollVotes(context.Background(), owner, chats)
	if err != nil {
		c.logPollVoteError(err)
		return nil
	}
	return pending
}

func (c *Client) replayPendingPollVotes(chats []string) {
	ctx := context.Background()
	for _, pending := range c.pendingPollVotes(chats) {
		c.replayPendingPollVote(ctx, pending)
	}
}

func (c *Client) replayPendingPollVote(ctx context.Context, pending store.PendingPollVote) {
	if pending.OwnerJID != c.cacheOwnerJID() {
		return
	}
	chat, chatErr := types.ParseJID(pending.ChatJID)
	sender, senderErr := types.ParseJID(pending.SenderJID)
	update := &waProto.PollUpdateMessage{}
	err := proto.Unmarshal(pending.Payload, update)
	msg := &events.Message{
		Info: types.MessageInfo{
			MessageSource: types.MessageSource{Chat: chat, Sender: sender},
			ID:            pending.MessageID, Timestamp: pending.Timestamp,
		},
		Message: &waProto.Message{PollUpdateMessage: update},
	}
	if err != nil || chatErr != nil || senderErr != nil || validatePendingPollMessage(msg) != nil {
		c.log.Warnf("Dropping malformed pending poll vote; cached totals may be incomplete")
		c.logPollVoteError(c.store.DropPendingPollVote(ctx, pending))
		return
	}
	c.logPollVoteError(c.handlePollVote(msg, pending.ChatJID, pending.SenderJID, &pending))
}
