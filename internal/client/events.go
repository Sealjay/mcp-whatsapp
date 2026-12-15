package client

import (
	"context"
	"strings"
	"time"

	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

// StartEventHandler registers the event handler on the underlying whatsmeow
// client. Must be called before Connect().
func (c *Client) StartEventHandler() {
	c.waMu.Lock()
	if c.handlerInstalled {
		c.waMu.Unlock()
		return
	}
	wa := c.wa
	c.handlerID = wa.AddEventHandler(func(evt interface{}) {
		c.trackConnectionEvent(evt)
		switch v := evt.(type) {
		case *events.Message:
			// We never request placeholder resends. whatsmeow dispatches both
			// the enclosed web message (even without a request ID) and the
			// phone's envelope. History arrives separately as HistorySync.
			response := v.Message.GetProtocolMessage().GetPeerDataOperationRequestResponseMessage()
			if v.SourceWebMsg != nil ||
				response.GetPeerDataOperationRequestType() == waProto.PeerDataOperationRequestType_PLACEHOLDER_MESSAGE_RESEND {
				return
			}
			c.handleMessage(v)
		case *events.HistorySync:
			c.handleHistorySync(v)
		case *events.MediaRetry:
			c.handleMediaRetry(v)
		case *events.DeleteForMe:
			c.handleDeleteForMe(v)
		case *events.Connected:
			c.log.Infof("Connected to WhatsApp")
			c.wakeArchive()
			c.replayPendingPollVotes(nil)
			c.replayCalendarEventEdits(context.Background(), "")
			if c.labelsEnabled {
				go c.maybeInitialLabelSync()
			}
		case *events.LabelEdit:
			if c.labelsEnabled {
				c.handleLabelEdit(v)
			}
		case *events.LabelAssociationChat:
			if c.labelsEnabled {
				c.handleLabelAssociationChat(v)
			}
		case *events.LoggedOut:
			c.log.Warnf("Device logged out, please scan QR code to log in again")
		case *events.Disconnected, *events.StreamReplaced, *events.ClientOutdated,
			*events.TemporaryBan, *events.KeepAliveTimeout, *events.ConnectFailure:
			c.log.Warnf("WhatsApp connection event: %T", v)
		case *events.KeepAliveRestored:
			c.log.Infof("WhatsApp keepalive restored")
		case *events.OfflineSyncPreview:
			c.log.Infof("Offline sync starting - %d messages, %d receipts pending", v.Messages, v.Receipts)
		case *events.OfflineSyncCompleted:
			c.log.Infof("Offline sync completed - %d messages synced", v.Count)
		case *events.Receipt:
			c.handleReadReceipt(wa.Store, v)
		case *events.UndecryptableMessage:
			if v.IsUnavailable {
				c.log.Warnf("Message unavailable on this device")
			} else {
				c.log.Warnf("Message could not be decrypted")
			}
		default:
			c.log.Debugf("Unhandled event type: %T", v)
		}
	})
	c.handlerInstalled = true
	c.waMu.Unlock()
	c.replayPendingPollVotes(nil)
	c.replayCalendarEventEdits(context.Background(), "")
}

// handleMessage persists an incoming message and its chat metadata.
func (c *Client) handleMessage(msg *events.Message) {
	ctx := context.Background()
	nm := c.normalizeIncomingMessage(
		msg.Info.Chat.String(),
		msg.Info.Sender.String(),
		msg.Info.Sender.User,
		strings.HasSuffix(msg.Info.Chat.String(), "@g.us"),
		msg.Info.IsFromMe,
		"", // ownID not needed for live messages — sender is always set
		msg.Info.ID,
		msg.Info.Timestamp,
		msg.Message,
	)
	if isReaction(msg.Message) {
		if err := c.recordLiveReaction(ctx, msg, nm.chatJID); err != nil {
			c.log.Warnf("Failed to store reaction: %s", c.redactor.Err(err))
		}
		return
	}

	nm.msg.ArchivePrivate = nm.msg.MediaType != "" && (msg.Info.Chat == types.StatusBroadcastJID || archivePrivate(msg))

	chatNameJID := msg.Info.Chat
	if normalized, err := types.ParseJID(nm.chatJID); err == nil {
		chatNameJID = normalized
	}
	name := c.GetChatName(chatNameJID, nm.chatJID, nil, nm.msg.Sender)

	if err := c.store.StoreChat(nm.chatJID, name, msg.Info.Timestamp); err != nil {
		c.log.Warnf("Failed to store chat: %v", err)
	}

	// Poll vote — a signal-only event with no user-visible content. Decrypt,
	// tally into the local cache, and return. We pass the post-LID-resolution
	// full JID so StorePollVote's primary key never collides across servers.
	if msg.Message != nil && msg.Message.GetPollUpdateMessage() != nil {
		voterFullJID := nm.senderFullJID
		if voterFullJID == "" {
			voterFullJID = msg.Info.Sender.String()
		}
		c.logPollVoteError(c.handlePollVote(msg, nm.chatJID, voterFullJID, nil))
		return
	}

	// Edits and deletes for everyone change the cached original instead of
	// adding a row.
	if isCalendarEventEdit(msg.Message) {
		c.queueCalendarEventEdit(ctx, msg)
		c.replayCalendarEventEdits(ctx, msg.Info.Chat.ToNonAD().String())
		return
	}
	if ch, ok := c.messageChangeOf(ctx, msg.Message, msg); ok {
		c.applyChange(ctx, nm.chatJID, msg.Info.Chat, changerOf(msg), ch)
		return
	}

	pollOptions := applyPollCreation(&nm, msg.Message)

	if nm.msg.Content == "" && nm.msg.MediaType == "" {
		return
	}

	if err := c.storeNormalized(ctx, nm, pollOptions); err != nil {
		c.log.Warnf("Failed to store message: %s", c.redactor.Err(err))
		return
	}
	c.queueArchive(ctx, nm, 0)
	if pollOptions != nil {
		c.replayPendingPollVotes([]string{msg.Info.Chat.String()})
	}
	if nm.msg.Event != nil {
		c.replayCalendarEventEdits(ctx, msg.Info.Chat.ToNonAD().String())
	}

	direction := "<-"
	if msg.Info.IsFromMe {
		direction = "->"
	}
	ts := msg.Info.Timestamp.Format("2006-01-02 15:04:05")
	if nm.msg.MediaType != "" {
		c.log.Infof("[%s] %s %s: [%s: %s] %s", ts, direction, c.redactor.JID(nm.msg.Sender), nm.msg.MediaType, c.redactor.Body(nm.msg.Filename), c.redactor.Body(nm.msg.Content))
	} else if nm.msg.Content != "" {
		c.log.Infof("[%s] %s %s: %s", ts, direction, c.redactor.JID(nm.msg.Sender), c.redactor.Body(nm.msg.Content))
	}
}

func isReaction(m *waProto.Message) bool {
	return m.GetReactionMessage() != nil || m.GetEncReactionMessage() != nil
}

func reactionTime(ms int64, fallback time.Time) time.Time {
	if ms > 0 {
		return time.UnixMilli(ms)
	}
	return fallback
}

func (c *Client) reactionOwner() string {
	wa := c.waClient()
	if wa == nil || wa.Store == nil || wa.Store.ID == nil {
		return ""
	}
	return wa.Store.ID.ToNonAD().String()
}

func (c *Client) recordLiveReaction(ctx context.Context, msg *events.Message, chat string) error {
	r := msg.Message.GetReactionMessage()
	if msg.Message.GetEncReactionMessage() != nil {
		var err error
		r, err = c.waClient().DecryptReaction(ctx, msg)
		if err != nil {
			return err
		}
	}
	if r == nil || r.GetKey() == nil || r.GetKey().GetID() == "" {
		return nil
	}
	owner := c.reactionOwner()
	reactor := owner
	if !msg.Info.IsFromMe {
		reactor = msg.Info.Sender.ToNonAD().String()
	}
	return c.store.RecordReaction(ctx, owner, chat, r.GetKey().GetID(), reactor, r.GetText(), reactionTime(r.GetSenderTimestampMS(), msg.Info.Timestamp), msg.Info.ID)
}

func (c *Client) cacheOwnerJID() string {
	wa := c.waClient()
	if wa == nil || wa.Store == nil || c.store == nil {
		return ""
	}
	owner, _ := storeAccount(wa.Store, true)
	return owner
}
