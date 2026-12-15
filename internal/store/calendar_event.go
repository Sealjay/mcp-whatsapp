package store

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"time"
)

// CalendarEvent holds the details of a WhatsApp event (a message with a name,
// a time and RSVPs). Times are UTC with whole seconds, so their JSON form sorts
// chronologically.
type CalendarEvent struct {
	Name               string     `json:"name"`
	Description        string     `json:"description,omitempty"`
	Location           string     `json:"location,omitempty"`
	StartTime          *time.Time `json:"start_time,omitempty"`
	EndTime            *time.Time `json:"end_time,omitempty"`
	ExtraGuestsAllowed bool       `json:"extra_guests_allowed"`
	Cancelled          bool       `json:"cancelled"`
}

// CachedCalendarEvent is an event together with the message that carries it.
type CachedCalendarEvent struct {
	MessageID string `json:"message_id"`
	ChatJID   string `json:"chat_jid"`
	ChatName  string `json:"chat_name,omitempty"`
	Sender    string `json:"sender"`
	IsFromMe  bool   `json:"is_from_me"`
	CalendarEvent
}

// ListCalendarEventsParams filters ListCalendarEvents. An event matches After
// while it has not ended (or, without an end time, not started) by then.
type ListCalendarEventsParams struct {
	ChatJID      string
	AllowedChats []string // nil allows all chats
	After        time.Time
	Before       time.Time
	Limit        int
}

// ListCalendarEvents returns cached events ordered by start time, soonest
// first. Cancelled events are included and marked; deleted ones are not.
func (s *Store) ListCalendarEvents(ctx context.Context, params ListCalendarEventsParams) ([]CachedCalendarEvent, error) {
	limit := params.Limit
	if limit <= 0 {
		limit = 20
	}
	where := "messages.event_json IS NOT NULL"
	var args []any
	if params.ChatJID != "" {
		forms, err := s.JIDForms(ctx, params.ChatJID)
		if err != nil {
			return nil, err
		}
		clause, values := chatJIDsInClause("messages.chat_jid", forms)
		where += " AND " + clause
		args = append(args, values...)
	}
	if params.AllowedChats != nil {
		clause, values := chatJIDsInClause("messages.chat_jid", params.AllowedChats)
		where += " AND " + clause
		args = append(args, values...)
	}
	// Read tombstones and the latest revision first, even when its times
	// fall outside the requested window. A stale alias cannot replace it.
	rows, err := s.db.QueryContext(ctx, `
		SELECT messages.id, messages.chat_jid, chats.name, messages.sender, messages.is_from_me, messages.event_json,
		       messages.revoked_at IS NOT NULL OR NOT (`+visibleMessage+`) AS hidden
		FROM messages JOIN chats ON messages.chat_jid = chats.jid
		WHERE `+where+`
		ORDER BY hidden DESC, messages.edited_at DESC, json_extract(event_json, '$.cancelled') DESC,
		         substr(messages.chat_jid, -4) = '@lid', messages.chat_jid`, args...)
	if err != nil {
		return nil, fmt.Errorf("list events: %w", err)
	}
	defer rows.Close()

	result := []CachedCalendarEvent{}
	canonicalChats := make(map[string]string)
	type eventKey struct{ chat, id string }
	seen := make(map[eventKey]bool)
	after, before := params.After.Truncate(time.Second), params.Before.Truncate(time.Second)
	for rows.Next() {
		var (
			event    CachedCalendarEvent
			chatName sql.NullString
			payload  string
			hidden   bool
		)
		if err := rows.Scan(&event.MessageID, &event.ChatJID, &chatName, &event.Sender, &event.IsFromMe, &payload, &hidden); err != nil {
			return nil, fmt.Errorf("scan event: %w", err)
		}
		canonical, ok := canonicalChats[event.ChatJID]
		if !ok {
			forms, err := s.JIDForms(ctx, event.ChatJID)
			if err != nil {
				return nil, err
			}
			canonical = slices.Min(forms)
			for _, form := range forms {
				canonicalChats[form] = canonical
			}
		}
		key := eventKey{canonical, event.MessageID}
		if seen[key] {
			continue
		}
		seen[key] = true
		if hidden {
			continue
		}
		if err := json.Unmarshal([]byte(payload), &event.CalendarEvent); err != nil {
			return nil, fmt.Errorf("decode event_json: %w", err)
		}
		if event.StartTime == nil || (!before.IsZero() && !event.StartTime.Before(before)) {
			continue
		}
		end := event.EndTime
		if end == nil {
			end = event.StartTime
		}
		if !after.IsZero() && end.Before(after) {
			continue
		}
		event.ChatName = chatName.String
		result = append(result, event)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	slices.SortFunc(result, func(a, b CachedCalendarEvent) int {
		return cmp.Or(a.StartTime.Compare(*b.StartTime), cmp.Compare(a.MessageID, b.MessageID), cmp.Compare(a.ChatJID, b.ChatJID))
	})
	return result[:min(limit, len(result))], nil
}
