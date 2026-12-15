package client

import (
	"context"
	"crypto/rand"
	"fmt"
	"strings"
	"time"

	waProto "go.mau.fi/whatsmeow/binary/proto"
	"google.golang.org/protobuf/proto"

	"github.com/sealjay/mcp-whatsapp/internal/store"
)

// maxEventUnix is 9999-12-31T23:59:59Z, the last second RFC 3339 can express.
const maxEventUnix = 253402300799

// CreateEvent sends a WhatsApp event, which the people in the chat can RSVP to.
// The name and a future start time are required.
func (c *Client) CreateEvent(ctx context.Context, recipient string, event store.CalendarEvent) SendResult {
	if strings.TrimSpace(event.Name) == "" {
		return SendResult{Message: "event name is required"}
	}
	if event.StartTime == nil || event.StartTime.Unix() <= time.Now().Unix() || event.StartTime.Unix() > maxEventUnix {
		return SendResult{Message: "event start time must be in the future"}
	}
	if event.EndTime != nil && (event.EndTime.Unix() <= event.StartTime.Unix() || event.EndTime.Unix() > maxEventUnix) {
		return SendResult{Message: "event end time must be after its start time"}
	}
	if !c.IsConnected() {
		return SendResult{Message: "Not connected to WhatsApp"}
	}
	recipientJID, err := parseRecipient(recipient)
	if err != nil {
		return SendResult{Message: err.Error()}
	}

	// RSVPs and edits are encrypted with the event's MessageSecret.
	secret := make([]byte, 32)
	_, _ = rand.Read(secret) // never fails (crypto/rand)
	eventMessage := &waProto.EventMessage{
		Name:               proto.String(event.Name),
		StartTime:          proto.Int64(event.StartTime.Unix()),
		ExtraGuestsAllowed: proto.Bool(event.ExtraGuestsAllowed),
		IsCanceled:         proto.Bool(false),
	}
	if event.Description != "" {
		eventMessage.Description = proto.String(event.Description)
	}
	if event.Location != "" {
		eventMessage.Location = &waProto.LocationMessage{Name: proto.String(event.Location)}
	}
	if event.EndTime != nil {
		eventMessage.EndTime = proto.Int64(event.EndTime.Unix())
	}
	msg := &waProto.Message{
		EventMessage:       eventMessage,
		MessageContextInfo: &waProto.MessageContextInfo{MessageSecret: secret},
	}

	wa := c.waClient()
	timer, err := c.disappearingTimer(ctx, wa, recipientJID)
	if err != nil {
		return SendResult{Message: err.Error()}
	}
	applyDisappearingTimer(msg, timer)
	if err := c.checkSendRate(ctx, recipientJID); err != nil {
		return SendResult{Message: err.Error()}
	}
	resp, err := c.sendWithSession(ctx, wa, recipientJID, msg)
	if err != nil {
		return SendResult{Message: "WhatsApp send outcome is unknown. Check the chat before trying again."}
	}

	c.persistSent(ctx, recipientJID, resp.ID, calendarEventText(msg), "", msg)
	return SendResult{Success: true, Message: fmt.Sprintf("Event sent to %s", recipient), ID: resp.ID}
}

// calendarEventOf returns the event carried by m, or nil for any other message.
func calendarEventOf(m *waProto.Message) *store.CalendarEvent {
	em := m.GetEventMessage()
	if em == nil {
		return nil
	}
	location := em.GetLocation().GetName()
	if location == "" {
		location = em.GetLocation().GetAddress()
	}
	return &store.CalendarEvent{
		Name:               em.GetName(),
		Description:        em.GetDescription(),
		Location:           location,
		StartTime:          eventTime(em.GetStartTime()),
		EndTime:            eventTime(em.GetEndTime()),
		ExtraGuestsAllowed: em.GetExtraGuestsAllowed(),
		Cancelled:          em.GetIsCanceled(),
	}
}

// eventTime converts a sender-supplied Unix time, or returns nil when it is
// unset or outside the range that can be stored as RFC 3339.
func eventTime(seconds int64) *time.Time {
	if seconds <= 0 || seconds > maxEventUnix {
		return nil
	}
	t := time.Unix(seconds, 0).UTC()
	return &t
}

// calendarEventText is the readable body cached for an event message, or ""
// for any other message.
func calendarEventText(m *waProto.Message) string {
	em := m.GetEventMessage()
	switch {
	case em == nil:
		return ""
	case em.GetIsCanceled():
		return "[event cancelled] " + em.GetName()
	default:
		return "[event] " + em.GetName()
	}
}
