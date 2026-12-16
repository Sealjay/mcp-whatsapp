package client

import (
	"context"
	"errors"
	"sync"
	"time"

	"go.mau.fi/whatsmeow"
	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

// Recovery of unavailable messages.
//
// WhatsApp delivers some messages to a linked device only as an "unavailable"
// placeholder with no content; messages from businesses on the WhatsApp
// Business Platform arrive this way. The account's primary phone can resend
// such a message on request. whatsmeow can ask automatically
// (Client.AutomaticMessageRerequestFromPhone), but that asks for every chat
// and accepts whatever the phone sends back, so it stays off. Instead this
// file asks for a placeholder only when the operator listed its chat, reserves
// a request before any group lookup or send, and stores a recovered message
// only when it answers one of those requests:
//
//   - Off unless WHATSAPP_MCP_RECOVER_CHATS lists chats; refused in read-only
//     mode and limited to -allowed-chats (see cmd/whatsapp-mcp).
//   - Only placeholders of the default type in a listed direct or group chat
//     are requested. View-once, sender-drop and unknown future types are not.
//     A message cached as deleted, a group with disappearing messages on, and
//     a message from this account are not requested.
//   - Requests are limited (recoveryPerMinute, recoveryPerHour,
//     recoveryMaxPending) and expire after recoveryTTL. Reservation happens
//     before spawning goroutines or looking up group settings, bounding
//     concurrent lookups and letting concurrent revokes withdraw the request.
//   - A recovered message is stored only when it answers a pending request
//     for the same chat, sender and message ID, once. A request deleted in
//     the meantime, a disappearing, view-once, edited or protocol message, and
//     a reply with no matching request are dropped.
//
// Log lines report the outcome only: no chat, sender, message ID,
// placeholder type or content.

const (
	recoveryPerMinute  = 5
	recoveryPerHour    = 30
	recoveryMaxPending = 20
	recoveryTTL        = 10 * time.Minute
)

// Reasons a placeholder is not requested, or a reply is dropped. They are
// logged as is, so they never carry identifiers.
var (
	errRecoveryOff          = errors.New("recovery is off")
	errRecoveryType         = errors.New("its placeholder type is not recovered")
	errRecoveryFromMe       = errors.New("it was sent by this account")
	errRecoveryChatKind     = errors.New("only direct and group chats are recovered")
	errRecoveryChatUnlisted = errors.New("its chat is not listed for recovery")
	errRecoveryDeleted      = errors.New("it was deleted")
	errRecoveryDisappearing = errors.New("its chat has disappearing messages on, or that could not be checked")
	errRecoveryDuplicate    = errors.New("it is already requested")
	errRecoveryRateLimited  = errors.New("the recovery rate limit was reached")
	errRecoveryUnrequested  = errors.New("it answers no pending request")
	errRecoveryExpired      = errors.New("its request expired")
	errRecoveryMismatch     = errors.New("it does not match the requested chat, sender and message")
	errRecoveryPrivate      = errors.New("it is a disappearing, view-once, edited or protocol message")
)

// RecoveryConfig enables recovery for a fixed list of chats.
type RecoveryConfig struct {
	// Chats are canonical chat JIDs (as mcp.ParseChatAllowlist returns them).
	// A direct chat matches in its phone-number and LID forms. Empty = off.
	Chats []string
}

// pendingRecovery is one request reserved for sending and not yet answered.
type pendingRecovery struct {
	chat, sender types.JID
	id           types.MessageID
	expires      time.Time
	withdrawn    bool // deleted for everyone after the request was reserved
}

// recoveryTracker holds the requests in flight and the rate-limit window.
type recoveryTracker struct {
	mu      sync.Mutex
	chats   map[string]bool
	pending map[types.MessageID]*pendingRecovery // by request ID
	sent    []time.Time                          // request times in the last hour
	now     func() time.Time
}

func newRecoveryTracker(cfg RecoveryConfig) *recoveryTracker {
	if len(cfg.Chats) == 0 {
		return nil
	}
	chats := make(map[string]bool, len(cfg.Chats))
	for _, chat := range cfg.Chats {
		chats[chat] = true
	}
	return &recoveryTracker{chats: chats, pending: map[types.MessageID]*pendingRecovery{}, now: time.Now}
}

// listed reports whether any form of a chat is listed.
func (t *recoveryTracker) listed(forms []string) bool {
	for _, form := range forms {
		if t.chats[form] {
			return true
		}
	}
	return false
}

// prune drops expired requests and rate-limit entries older than an hour.
// The caller holds mu.
func (t *recoveryTracker) prune(now time.Time) {
	for reqID, p := range t.pending {
		if now.After(p.expires) {
			delete(t.pending, reqID)
		}
	}
	keep := t.sent[:0]
	for _, at := range t.sent {
		if now.Sub(at) < time.Hour {
			keep = append(keep, at)
		}
	}
	t.sent = keep
}

// reserve records a request about to be checked and sent, or says why it may not be.
func (t *recoveryTracker) reserve(reqID types.MessageID, chat, sender types.JID, id types.MessageID) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.now()
	t.prune(now)
	for _, p := range t.pending {
		if p.id == id && p.chat == chat {
			return errRecoveryDuplicate
		}
	}
	lastMinute := 0
	for _, at := range t.sent {
		if now.Sub(at) < time.Minute {
			lastMinute++
		}
	}
	if len(t.pending) >= recoveryMaxPending || lastMinute >= recoveryPerMinute || len(t.sent) >= recoveryPerHour {
		return errRecoveryRateLimited
	}
	t.sent = append(t.sent, now)
	t.pending[reqID] = &pendingRecovery{chat: chat, sender: sender, id: id, expires: now.Add(recoveryTTL)}
	return nil
}

// release forgets a request that could not be sent. Its rate-limit slot is
// kept, so failing sends or disappearing groups cannot loop.
func (t *recoveryTracker) release(reqID types.MessageID) {
	t.mu.Lock()
	delete(t.pending, reqID)
	t.mu.Unlock()
}

// withdraw marks pending requests for message id as deleted, so a request
// still checking group settings is aborted and a later reply is dropped.
func (t *recoveryTracker) withdraw(id types.MessageID) {
	t.mu.Lock()
	for _, p := range t.pending {
		if p.id == id {
			p.withdrawn = true
		}
	}
	t.mu.Unlock()
}

// isWithdrawn reports whether reqID was withdrawn (or already removed).
func (t *recoveryTracker) isWithdrawn(reqID types.MessageID) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	p, ok := t.pending[reqID]
	return !ok || p.withdrawn
}

// take removes and returns the request reqID answers. Each request is
// answered at most once: a second reply finds nothing.
func (t *recoveryTracker) take(reqID types.MessageID) (pendingRecovery, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	p, ok := t.pending[reqID]
	if reqID == "" || !ok {
		return pendingRecovery{}, errRecoveryUnrequested
	}
	delete(t.pending, reqID)
	if t.now().After(p.expires) {
		return pendingRecovery{}, errRecoveryExpired
	}
	if p.withdrawn {
		return pendingRecovery{}, errRecoveryDeleted
	}
	return *p, nil
}

// handleLiveMessage routes a live *events.Message. whatsmeow dispatches a
// placeholder resend twice: the enclosed web message (even without a request
// ID) and then the phone's envelope. The envelope is never stored. The
// enclosed message is stored only when it answers one of our requests (see
// acceptRecovered). History arrives separately as *events.HistorySync.
func (c *Client) handleLiveMessage(evt *events.Message) {
	response := evt.Message.GetProtocolMessage().GetPeerDataOperationRequestResponseMessage()
	if response.GetPeerDataOperationRequestType() == waProto.PeerDataOperationRequestType_PLACEHOLDER_MESSAGE_RESEND {
		return
	}
	if isRecoveredMessage(evt) && !c.acceptRecovered(context.Background(), evt) {
		return
	}
	c.handleMessage(evt)
}

// isRecoveredMessage reports whether evt came from the phone in answer to an
// unavailable-message request. whatsmeow builds such events from a
// WebMessageInfo; live messages never carry one, and history sync arrives as
// *events.HistorySync instead.
func isRecoveredMessage(evt *events.Message) bool {
	return evt.UnavailableRequestID != "" || evt.SourceWebMsg != nil
}

// recoveredIsPrivate reports a recovered message that must not be stored:
// disappearing (including business types), view-once, revoked, edited or a
// protocol message.
func recoveredIsPrivate(evt *events.Message) bool {
	return archivePrivate(evt) || evt.IsEdit || evt.Message.GetProtocolMessage() != nil
}

// chatForms returns a chat's JID and its other known PN/LID form.
func (c *Client) chatForms(ctx context.Context, jid types.JID) []string {
	bare := jid.ToNonAD().String()
	if c.store == nil {
		return []string{bare}
	}
	forms, err := c.store.JIDForms(ctx, bare)
	if err != nil {
		return []string{bare}
	}
	return forms
}

// sameAddress reports whether two JIDs name the same user or chat, allowing
// for the phone-number and LID forms of one user.
func (c *Client) sameAddress(ctx context.Context, a, b types.JID) bool {
	if a.ToNonAD() == b.ToNonAD() {
		return true
	}
	other := b.ToNonAD().String()
	for _, form := range c.chatForms(ctx, a) {
		if form == other {
			return true
		}
	}
	return false
}

// handleUnavailable logs an undecryptable or unavailable message and, when
// recovery allows, reserves a request synchronously before spawning a
// goroutine to check group settings and ask the phone to resend it.
func (c *Client) handleUnavailable(evt *events.UndecryptableMessage) {
	if !evt.IsUnavailable {
		c.log.Warnf("Message could not be decrypted")
		return
	}
	info, kind := evt.Info, evt.UnavailableType
	if c.recovery == nil {
		c.log.Warnf("Message unavailable on this device")
		return
	}
	wa, own, reqID, err := c.admitRecovery(context.Background(), &info, kind)
	if err != nil {
		c.logNotRequested(err)
		return
	}
	go c.completeRecoveryRequest(context.Background(), wa, own, reqID, &info)
}

func (c *Client) logNotRequested(reason error) {
	c.log.Warnf("Message unavailable on this device; not requested from the phone: %v", reason)
}

// admitRecovery validates local policy and reserves a request ID before any
// goroutine or network lookup starts.
func (c *Client) admitRecovery(ctx context.Context, info *types.MessageInfo, kind events.UnavailableType) (*whatsmeow.Client, types.JID, types.MessageID, error) {
	t := c.recovery
	switch {
	case t == nil:
		return nil, types.EmptyJID, "", errRecoveryOff
	case kind != events.UnavailableTypeUnknown:
		return nil, types.EmptyJID, "", errRecoveryType
	case info.IsFromMe:
		return nil, types.EmptyJID, "", errRecoveryFromMe
	}
	chat := info.Chat.ToNonAD()
	switch chat.Server {
	case types.DefaultUserServer, types.HiddenUserServer, types.GroupServer:
	default:
		return nil, types.EmptyJID, "", errRecoveryChatKind
	}
	if !t.listed(c.chatForms(ctx, chat)) {
		return nil, types.EmptyJID, "", errRecoveryChatUnlisted
	}
	if c.store != nil {
		removed, err := c.store.IsRemovedMessage(ctx, chat.String(), info.ID)
		if err != nil || removed {
			return nil, types.EmptyJID, "", errRecoveryDeleted
		}
	}
	wa := c.waClient()
	own := types.EmptyJID
	if wa != nil && wa.Store != nil && wa.Store.ID != nil {
		own = wa.Store.ID.ToNonAD()
	}
	if own.IsEmpty() {
		return nil, types.EmptyJID, "", errors.New("not logged in")
	}
	reqID := c.newRecoveryRequestID(wa)
	if err := t.reserve(reqID, chat, info.Sender.ToNonAD(), info.ID); err != nil {
		return nil, types.EmptyJID, "", err
	}
	return wa, own, reqID, nil
}

func (c *Client) newRecoveryRequestID(wa *whatsmeow.Client) types.MessageID {
	if c.recoveryID != nil {
		return c.recoveryID()
	}
	return wa.GenerateMessageID()
}

// completeRecoveryRequest verifies group disappearing settings, ensures the
// reserved request was not deleted during the lookup, and sends the resend
// request to the account's own phone.
func (c *Client) completeRecoveryRequest(ctx context.Context, wa *whatsmeow.Client, own types.JID, reqID types.MessageID, info *types.MessageInfo) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	chat := info.Chat.ToNonAD()
	if chat.Server == types.GroupServer {
		timer, err := c.disappearingTimer(ctx, wa, chat)
		if err != nil || timer != 0 {
			c.recovery.release(reqID)
			c.logNotRequested(errRecoveryDisappearing)
			return
		}
	}
	if c.recovery.isWithdrawn(reqID) {
		c.recovery.release(reqID)
		c.logNotRequested(errRecoveryDeleted)
		return
	}
	if c.store != nil {
		removed, err := c.store.IsRemovedMessage(ctx, chat.String(), info.ID)
		if err != nil || removed {
			c.recovery.release(reqID)
			c.logNotRequested(errRecoveryDeleted)
			return
		}
	}

	req := wa.BuildUnavailableMessageRequest(chat, info.Sender.ToNonAD(), info.ID)
	if _, err := c.dispatchMessage(ctx, wa, own, req, whatsmeow.SendRequestExtra{Peer: true, ID: reqID}); err != nil {
		c.recovery.release(reqID)
		c.log.Warnf("Message unavailable on this device; the request to the phone failed: %s", c.redactor.Err(err))
		return
	}
	c.log.Infof("Asked the phone to resend a message unavailable on this device")
}

// acceptRecovered reports whether a recovered message may be stored, and
// logs why when it may not.
func (c *Client) acceptRecovered(ctx context.Context, evt *events.Message) bool {
	err := c.checkRecovered(ctx, evt)
	switch {
	case errors.Is(err, errRecoveryOff):
		return false // nothing was requested; ignore it quietly
	case err != nil:
		c.log.Warnf("Ignored a message resent by the phone: %v", err)
		return false
	}
	c.log.Infof("Recovered a message that was unavailable on this device")
	return true
}

func (c *Client) checkRecovered(ctx context.Context, evt *events.Message) error {
	t := c.recovery
	if t == nil {
		return errRecoveryOff
	}
	p, err := t.take(evt.UnavailableRequestID)
	if err != nil {
		return err
	}
	if evt.Info.ID != p.id || evt.Info.IsFromMe ||
		!c.sameAddress(ctx, p.chat, evt.Info.Chat) || !c.sameAddress(ctx, p.sender, evt.Info.Sender) {
		return errRecoveryMismatch
	}
	if recoveredIsPrivate(evt) {
		return errRecoveryPrivate
	}
	if c.store != nil {
		removed, err := c.store.IsRemovedMessage(ctx, p.chat.String(), p.id)
		if err != nil || removed {
			return errRecoveryDeleted
		}
	}
	return nil
}

// withdrawRecovery is called for every revoke, so a message deleted for
// everyone after it was reserved is aborted before sending or dropped when
// the phone resends it.
func (c *Client) withdrawRecovery(id types.MessageID) {
	if c.recovery != nil && id != "" {
		c.recovery.withdraw(id)
	}
}
