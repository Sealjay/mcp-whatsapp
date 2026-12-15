package mcp

import (
	"context"
	"fmt"
	"time"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/sealjay/mcp-whatsapp/internal/store"
)

// registerEventTools wires the WhatsApp event tools.
func (s *Server) registerEventTools() {
	s.registerCreateEvent()
	s.registerListEvents()
}

type createEventArgs struct {
	Recipient          string `json:"recipient"`
	Name               string `json:"name"`
	StartTime          string `json:"start_time"`
	EndTime            string `json:"end_time,omitempty"`
	Description        string `json:"description,omitempty"`
	Location           string `json:"location,omitempty"`
	ExtraGuestsAllowed bool   `json:"extra_guests_allowed,omitempty"`
}

func (s *Server) registerCreateEvent() {
	tool := mcp.NewTool("create_event",
		mcp.WithDescription("Send a new WhatsApp event to a chat; everyone in the chat sees an event card they can RSVP to, and the event is persisted to the local cache. A revoke may not undo what recipients saw; use list_events to read events back and send_poll to ask a question without a date. Returns a JSON object `{Success, Message, ID}` where `ID` is the event message ID on success."),
		mcp.WithString("recipient", mcp.Required(), mcp.Description(recipientDesc)),
		mcp.WithString("name", mcp.Required(), mcp.Description("event name shown as the card title")),
		mcp.WithString("start_time", mcp.Required(), mcp.Description("future start time as RFC 3339 with an explicit UTC offset, e.g. `2030-06-01T19:00:00+01:00`")),
		mcp.WithString("end_time", mcp.Description("end time in the same format as `start_time`; must be later than it")),
		mcp.WithString("description", mcp.Description("longer text shown under the event name")),
		mcp.WithString("location", mcp.Description("place name or address as free text")),
		mcp.WithBoolean("extra_guests_allowed", mcp.DefaultBool(false), mcp.Description("if true, people can bring extra guests when they RSVP (defaults to false)")),
		mcp.WithReadOnlyHintAnnotation(false),
		mcp.WithDestructiveHintAnnotation(false),
		mcp.WithIdempotentHintAnnotation(false),
		mcp.WithOpenWorldHintAnnotation(true),
	)
	s.mcp.AddTool(tool, mcp.NewTypedToolHandler(func(ctx context.Context, req mcp.CallToolRequest, a createEventArgs) (*mcp.CallToolResult, error) {
		ctx = withRateLimitOverride(ctx, req)
		if r := requireNonEmpty("recipient", a.Recipient); r != nil {
			return r, nil
		}
		if r := requireNonEmpty("name", a.Name); r != nil {
			return r, nil
		}
		if r := requireNonEmpty("start_time", a.StartTime); r != nil {
			return r, nil
		}
		event := store.CalendarEvent{
			Name:               a.Name,
			Description:        a.Description,
			Location:           a.Location,
			ExtraGuestsAllowed: a.ExtraGuestsAllowed,
		}
		// parseTimestamp reads a time without an offset as UTC. That would
		// silently move an event, so the offset is required here.
		start, err := time.Parse(time.RFC3339, a.StartTime)
		if err != nil {
			return mcp.NewToolResultError("start_time: must be RFC 3339 with a UTC offset"), nil
		}
		event.StartTime = &start
		if a.EndTime != "" {
			end, err := time.Parse(time.RFC3339, a.EndTime)
			if err != nil {
				return mcp.NewToolResultError("end_time: must be RFC 3339 with a UTC offset"), nil
			}
			event.EndTime = &end
		}
		return resultJSON(s.client.CreateEvent(ctx, a.Recipient, event))
	}))
}

type listEventsArgs struct {
	ChatJID string `json:"chat_jid,omitempty"`
	After   string `json:"after,omitempty"`
	Before  string `json:"before,omitempty"`
	Limit   int    `json:"limit,omitempty"`
}

func (s *Server) registerListEvents() {
	tool := mcp.NewTool("list_events",
		mcp.WithDescription(offlineSafePrefix+"List cached WhatsApp events by start time, soonest first; by default only those that have not finished. Read-only; no side effects. Returns a JSON array of events (message ID, chat, sender, name, description, location, UTC times and whether the event was cancelled), without RSVPs; events deleted for everyone are left out."),
		mcp.WithString("chat_jid", mcp.Description("filter to events in this chat ("+jidDesc+")")),
		mcp.WithString("after", mcp.Description("ISO-8601 UTC time; leaves out events that finished before it (defaults to now; pass an early date to include past events)")),
		mcp.WithString("before", mcp.Description("ISO-8601 UTC upper bound on the start time (exclusive)")),
		mcp.WithNumber("limit", mcp.DefaultNumber(20), mcp.Description("max events to return (default 20, capped at 100 server-side)")),
		mcp.WithReadOnlyHintAnnotation(true),
		mcp.WithDestructiveHintAnnotation(false),
		mcp.WithIdempotentHintAnnotation(true),
		mcp.WithOpenWorldHintAnnotation(false),
	)
	s.mcp.AddTool(tool, mcp.NewTypedToolHandler(func(ctx context.Context, _ mcp.CallToolRequest, a listEventsArgs) (*mcp.CallToolResult, error) {
		params := store.ListCalendarEventsParams{After: time.Now(), Limit: min(a.Limit, 100)}
		if a.ChatJID != "" {
			jid, err := canonicalChatJID(a.ChatJID)
			if err != nil {
				return mcp.NewToolResultError("chat_jid: invalid JID or phone number"), nil
			}
			if s.allow == nil {
				params.ChatJID = jid
			} else {
				params.AllowedChats = s.allow.allowedForms(ctx, jid)
				if len(params.AllowedChats) == 0 {
					return mcp.NewToolResultError(errChatNotAllowed.Error()), nil
				}
			}
		} else if s.allow != nil {
			params.AllowedChats = s.allow.List(ctx)
		}
		for _, bound := range []struct {
			name, value string
			target      *time.Time
		}{{"after", a.After, &params.After}, {"before", a.Before, &params.Before}} {
			if bound.value == "" {
				continue
			}
			t, err := parseTimestamp(bound.value)
			if err != nil {
				return mcp.NewToolResultError(fmt.Sprintf("%s: %v", bound.name, err)), nil
			}
			*bound.target = t
		}
		return toolResult(s.client.Store().ListCalendarEvents(ctx, params))
	}))
}
