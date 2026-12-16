package client

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	waProto "go.mau.fi/whatsmeow/binary/proto"
	wmstore "go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

// handleHistorySync processes a bulk history payload from WhatsApp.
func (c *Client) handleHistorySync(historySync *events.HistorySync) {
	if historySync == nil || historySync.Data == nil {
		return
	}
	syncType := "UNKNOWN"
	if historySync.Data.SyncType != nil {
		syncType = historySync.Data.SyncType.String()
	}
	c.log.Infof("Received history sync event (type: %s) with %d conversations",
		syncType, len(historySync.Data.Conversations))

	ctx := context.Background()
	syncedCount := 0
	var archiveBatch int64
	type archiveTarget struct{ chat, id string }
	var archiveRevokes []archiveTarget
	archiveBatchComplete := true
	if c.archive != nil {
		c.archive.historyMu.Lock()
		defer c.archive.historyMu.Unlock()
		c.archive.historySeq++
		archiveBatch = c.archive.historySeq
	}
	if err := c.storeHistoryPollMappings(ctx, historySync.Data); err != nil {
		c.log.Warnf("Failed to store history PN/LID mappings: %s", c.redactor.Err(err))
	}

	ownID := ""
	if c.waClient().Store.ID != nil {
		ownID = c.waClient().Store.ID.User
	}

	for _, conversation := range historySync.Data.Conversations {
		if conversation == nil || conversation.ID == nil {
			continue
		}
		rawChatJID := *conversation.ID

		jid, err := types.ParseJID(rawChatJID)
		if err != nil {
			c.log.Warnf("Failed to parse JID %s: %v", c.redactor.JID(rawChatJID), err)
			continue
		}

		isGroup := strings.HasSuffix(rawChatJID, "@g.us")
		older := c.pendingPollVotes([]string{rawChatJID})

		// Resolve the chat JID once for the conversation header. We
		// normalise it here so GetChatName and StoreChat use the
		// phone-number-based JID.
		chatJID := rawChatJID
		if !isGroup {
			chatJID = c.store.ResolveLIDToJID(rawChatJID)
			if chatJID != rawChatJID {
				c.log.Infof("History sync: Normalized chat JID: %s -> %s", c.redactor.JID(rawChatJID), c.redactor.JID(chatJID))
			}
		}

		name := c.GetChatName(jid, chatJID, conversation, "")

		messages := conversation.Messages
		if len(messages) == 0 {
			continue
		}

		var latestTime time.Time
		for _, candidate := range messages {
			if candidate == nil || candidate.Message == nil || candidate.Message.GetMessage() == nil {
				continue
			}
			if isReaction((&events.Message{RawMessage: candidate.Message.GetMessage()}).UnwrapRaw().Message) {
				continue
			}
			ts := candidate.Message.GetMessageTimestamp()
			if ts != 0 {
				latestTime = time.Unix(int64(ts), 0)
				break
			}
		}
		if !latestTime.IsZero() {
			_ = c.store.StoreChat(chatJID, name, latestTime)
		}

		// Poll votes, edits and deletes for everyone are applied once the
		// conversation's messages are stored: they may target a message
		// further on in the same batch (history runs newest first).
		var votes []pendingVote
		var changes []pendingChange
		var encryptedEdits []*events.Message

		for _, msg := range messages {
			if msg == nil || msg.Message == nil {
				continue
			}

			// History messages keep the wrappers live events arrive without
			// (ephemeral, view-once, document with caption, device-sent, ...).
			evt := (&events.Message{RawMessage: msg.Message.GetMessage(), SourceWebMsg: msg.Message}).UnwrapRaw()
			if archiveBatch != 0 {
				if target := c.observedArchiveRevoke(evt, rawChatJID, chatJID); target != "" {
					archiveRevokes = append(archiveRevokes, archiveTarget{chatJID, target})
				}
			}

			msgTS := msg.Message.GetMessageTimestamp()
			fallbackAt := time.Time{}
			if msgTS != 0 {
				fallbackAt = time.Unix(int64(msgTS), 0)
			}
			if msg.Message.Key != nil {
				c.recordAttachedReactions(ctx, msg.Message, chatJID, msg.Message.Key.GetID(), fallbackAt)
			}
			if isReaction(evt.Message) {
				if parsed, err := c.waClient().ParseWebMessage(jid, msg.Message); err == nil {
					if err := c.recordLiveReaction(ctx, parsed, chatJID); err != nil {
						c.log.Warnf("Failed to store history reaction: %s", c.redactor.Err(err))
					}
				}
				continue
			}
			if msgTS == 0 {
				continue
			}
			timestamp := time.Unix(int64(msgTS), 0)

			// Edits and deletes for everyone are queued; applying one needs
			// its sender, which ParseWebMessage derives as for live events.
			// Other protocol messages are not stored.
			if evt.IsEdit || evt.Message.GetProtocolMessage() != nil || evt.Message.GetSecretEncryptedMessage() != nil {
				if parsed, err := c.waClient().ParseWebMessage(jid, msg.Message); err == nil {
					if evt.Message.GetSecretEncryptedMessage() != nil {
						parsed.Message = evt.Message
						if isCalendarEventEdit(parsed.Message) {
							c.queueCalendarEventEdit(ctx, parsed)
						} else {
							encryptedEdits = append(encryptedEdits, parsed)
						}
						continue
					}
					if ch, ok := c.messageChangeOf(ctx, evt.Message, parsed); ok {
						changes = append(changes, pendingChange{who: changerOf(parsed), ch: ch})
					}
				}
				continue
			}

			// Determine sender and isFromMe from the message key.
			var rawSenderJID, senderUser string
			isFromMe := false
			if msg.Message.Key != nil {
				if msg.Message.Key.FromMe != nil {
					isFromMe = *msg.Message.Key.FromMe
				}
				// Some history payloads carry a group sender only in the
				// top-level participant field.
				participant := msg.Message.Key.GetParticipant()
				if participant == "" {
					participant = msg.Message.GetParticipant()
				}
				if !isFromMe && participant != "" {
					rawSenderJID = participant
					senderUser = strings.Split(rawSenderJID, "@")[0]
				} else if isFromMe {
					rawSenderJID = ownID + "@s.whatsapp.net"
					senderUser = ownID
				} else {
					rawSenderJID = jid.String()
					senderUser = jid.User
				}
			} else {
				rawSenderJID = jid.String()
				senderUser = jid.User
			}

			msgID := ""
			if msg.Message.Key != nil && msg.Message.Key.ID != nil {
				msgID = *msg.Message.Key.ID
			}

			nm := c.normalizeIncomingMessage(
				rawChatJID, rawSenderJID, senderUser,
				isGroup, isFromMe, ownID,
				msgID, timestamp, evt.Message,
			)
			if nm.msg.MediaType != "" {
				// The conversation's latest enabled timer can cover messages
				// without a wrapper, starting when the setting took effect.
				disappearing := conversation.GetEphemeralExpiration() != 0 &&
					int64(msgTS) >= conversation.GetEphemeralSettingTimestamp()
				nm.msg.ArchivePrivate = jid == types.StatusBroadcastJID || disappearing || archivePrivate(evt)
			}
			// Poll votes are signals with no content: tally them through the
			// same path as live votes instead of storing a message row.
			if evt.Message.GetPollUpdateMessage() != nil {
				if parsed, err := c.waClient().ParseWebMessage(jid, msg.Message); err == nil {
					if saved := c.queueHistoryPollVote(ctx, parsed); saved != nil {
						votes = append(votes, pendingVote{pending: saved})
					}
				} else {
					c.log.Warnf("Failed to parse history poll vote in %s: %s", c.redactor.JID(chatJID), c.redactor.Err(err))
				}
				continue
			}

			pollOptions := applyPollCreation(&nm, evt.Message)
			if pollOptions != nil || nm.msg.Event != nil {
				if err := c.storeHistoryMessageSecret(ctx, jid, msg.Message); err != nil {
					c.log.Warnf("Failed to store a history message secret")
				}
			}

			c.log.Infof("Message content: %s, Media Type: %s", c.redactor.Body(nm.msg.Content), nm.msg.MediaType)
			if nm.msg.Content == "" && nm.msg.MediaType == "" {
				continue
			}

			// Override chatJID to the already-resolved one from the
			// conversation header — avoids re-resolving per message.
			nm.msg.ChatJID = chatJID

			if err := c.storeNormalized(ctx, nm, pollOptions); err != nil {
				c.log.Warnf("Failed to store history message: %s", c.redactor.Err(err))
				continue
			}
			c.queueArchive(ctx, nm, archiveBatch)
			syncedCount++
			if pollOptions != nil {
				votes = append(votes, c.aggregatedPollVotes(msg.Message, msgID, chatJID, isGroup, ownID, timestamp)...)
			}
			if nm.msg.MediaType != "" {
				c.log.Infof("Stored message: [%s] %s -> %s: [%s: %s] %s",
					timestamp.Format("2006-01-02 15:04:05"), c.redactor.JID(nm.msg.Sender), c.redactor.JID(chatJID), nm.msg.MediaType, c.redactor.Body(nm.msg.Filename), c.redactor.Body(nm.msg.Content))
			} else {
				c.log.Infof("Stored message: [%s] %s -> %s: %s",
					timestamp.Format("2006-01-02 15:04:05"), c.redactor.JID(nm.msg.Sender), c.redactor.JID(chatJID), c.redactor.Body(nm.msg.Content))
			}
		}

		// Votes go first: a revoked poll refuses new votes but keeps those
		// cast before the revoke. Each replay checks its own dependencies;
		// an unrelated storage failure must not hold back a ready vote.
		for _, pending := range older {
			c.replayPendingPollVote(ctx, pending)
		}
		for _, v := range votes {
			if v.pending != nil {
				c.replayPendingPollVote(ctx, *v.pending)
			} else {
				c.logPollVoteError(c.recordPollVote(ctx, v.pollID, chatJID, v.voter, v.selected, v.at, nil))
			}
		}

		for _, evt := range encryptedEdits {
			if ch, ok := c.messageChangeOf(ctx, evt.Message, evt); ok {
				changes = append(changes, pendingChange{who: changerOf(evt), ch: ch})
			}
		}
		slices.Reverse(changes)
		sort.SliceStable(changes, func(i, j int) bool {
			return changes[i].ch.at.Before(changes[j].ch.at)
		})
		for _, p := range changes {
			if err := c.applyChange(ctx, chatJID, jid, p.who, p.ch); err != nil && p.ch.revoke {
				archiveBatchComplete = false
			}
		}
		c.replayCalendarEventEdits(ctx, jid.ToNonAD().String())
	}

	if archiveBatch != 0 {
		for _, target := range archiveRevokes {
			if err := c.store.ProtectMediaArchive(ctx, target.chat, target.id); err != nil {
				c.log.Warnf("Failed to protect revoked archive media: %s", c.redactor.Err(err))
				archiveBatchComplete = false
			}
		}
		if err := c.store.FinishMediaArchiveBatch(ctx, archiveBatch, archiveBatchComplete); err != nil {
			c.log.Warnf("Failed to finish media archive batch: %s", c.redactor.Err(err))
		}
		c.wakeArchive()
	}
	if len(historySync.Data.GetPhoneNumberToLidMappings()) > 0 {
		c.replayPendingPollVotes(nil)
		c.replayCalendarEventEdits(ctx, "")
	}
	c.log.Infof("History sync complete. Stored %d messages.", syncedCount)
}

func (c *Client) recordAttachedReactions(ctx context.Context, web *waProto.WebMessageInfo, chat, targetID string, fallback time.Time) {
	if web == nil || targetID == "" {
		return
	}
	owner := c.reactionOwner()
	for _, reaction := range web.GetReactions() {
		key := reaction.GetKey()
		if key == nil {
			continue
		}
		reactor := owner
		if !key.GetFromMe() {
			raw := chat
			if strings.HasSuffix(chat, "@g.us") {
				raw = key.GetParticipant()
			}
			if raw == "" {
				continue
			}
			if jid, err := types.ParseJID(raw); err == nil {
				reactor = jid.ToNonAD().String()
			} else {
				continue
			}
		}
		at := reactionTime(reaction.GetSenderTimestampMS(), fallback)
		if err := c.store.RecordReaction(ctx, owner, chat, targetID, reactor, reaction.GetText(), at, key.GetID()); err != nil {
			c.log.Warnf("Failed to store attached reaction: %s", c.redactor.Err(err))
		}
	}
}

// pendingChange is an edit or revoke from a history-sync batch, held until
// the batch's messages are stored.
type pendingChange struct {
	who changer
	ch  messageChange
}

func (c *Client) storeHistoryPollMappings(ctx context.Context, history *waProto.HistorySync) error {
	var mappings []wmstore.LIDMapping
	for _, mapping := range history.GetPhoneNumberToLidMappings() {
		pn, pnErr := types.ParseJID(mapping.GetPnJID())
		lid, lidErr := types.ParseJID(mapping.GetLidJID())
		if pn.Server == types.LegacyUserServer {
			pn.Server = types.DefaultUserServer
		}
		if pnErr != nil || lidErr != nil || pn.User == "" || lid.User == "" ||
			pn.Server != types.DefaultUserServer || lid.Server != types.HiddenUserServer {
			c.log.Warnf("Skipping invalid history PN/LID mapping")
			continue
		}
		mappings = append(mappings, wmstore.LIDMapping{PN: pn, LID: lid})
	}
	if len(mappings) == 0 {
		return nil
	}
	if c.waClient().Store.LIDs == nil {
		return errors.New("history PN/LID store unavailable")
	}
	return c.waClient().Store.LIDs.PutManyLIDMappings(ctx, mappings)
}

// Secret storage follows whatsmeow's historical storage rules, which differ
// from ParseWebMessage's crypto sender (notably OriginalSelfAuthorUserJID).
func (c *Client) storeHistoryMessageSecret(ctx context.Context, chat types.JID, info *waProto.WebMessageInfo) error {
	if len(info.GetMessageSecret()) == 0 || c.cacheOwnerJID() == "" {
		return nil
	}
	key := info.GetKey()
	var sender types.JID
	switch {
	case key.GetFromMe():
		sender = c.waClient().Store.ID.ToNonAD()
	case chat.Server == types.DefaultUserServer || chat.Server == types.HiddenUserServer:
		sender = chat
	default:
		rawSender := key.GetParticipant()
		if rawSender == "" {
			rawSender = info.GetParticipant()
		}
		var err error
		sender, err = types.ParseJID(rawSender)
		if err != nil {
			return fmt.Errorf("history message secret sender: %w", err)
		}
	}
	if sender.User == "" || sender.Server == "" || key.GetID() == "" {
		return errors.New("invalid history message secret identity")
	}
	if c.waClient().Store.MsgSecrets == nil {
		return errors.New("history message secret store unavailable")
	}
	return c.waClient().Store.MsgSecrets.PutMessageSecret(ctx, chat, sender, key.GetID(), info.GetMessageSecret())
}
