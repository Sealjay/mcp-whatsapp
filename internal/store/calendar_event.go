package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// CalendarEvent holds the details of a WhatsApp event (a message with a name,
// a time and RSVPs). Times are UTC with whole seconds, so their JSON form sorts
// chronologically.
type CalendarEvent struct {
	Name               string     `json:"name"`
	Description        string     `json:"description,omitempty"`
	Location           string     `json:"location,omitempty"`
	JoinLink           string     `json:"join_link,omitempty"`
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

// StoreCalendarEvent attaches event details to a cached message row. A
// redelivered original never replaces details an edit has already changed.
// Missing or revoked messages are a silent no-op.
func (s *Store) StoreCalendarEvent(ctx context.Context, messageID, chatJID string, event CalendarEvent) error {
	payload, err := json.Marshal(event)
	if err != nil {
		return fmt.Errorf("marshal event: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, `
		UPDATE messages SET event_json = ?
		WHERE id = ? AND chat_jid = ? AND revoked_at IS NULL
		  AND (edited_at IS NULL OR event_json IS NULL)`,
		string(payload), messageID, chatJID,
	); err != nil {
		return fmt.Errorf("update event_json: %w", err)
	}
	return nil
}

// ListCalendarEventsParams filters ListCalendarEvents. An event matches After
// while it has not ended (or, without an end time, not started) by then.
type ListCalendarEventsParams struct {
	ChatJID string
	After   time.Time
	Before  time.Time
	Limit   int
}

// ListCalendarEvents returns cached events ordered by start time, soonest
// first. Cancelled events are included and marked; deleted ones are not.
func (s *Store) ListCalendarEvents(ctx context.Context, params ListCalendarEventsParams) ([]CachedCalendarEvent, error) {
	limit := params.Limit
	if limit <= 0 {
		limit = 20
	}
	const start = "json_extract(messages.event_json, '$.start_time')"
	where := []string{"messages.event_json IS NOT NULL", start + " IS NOT NULL", "messages.revoked_at IS NULL", visibleMessage}
	var args []any
	if params.ChatJID != "" {
		forms, err := s.JIDForms(ctx, params.ChatJID)
		if err != nil {
			return nil, err
		}
		where = append(where, "messages.chat_jid IN (?"+strings.Repeat(", ?", len(forms)-1)+")")
		for _, form := range forms {
			args = append(args, form)
		}
	}
	if !params.After.IsZero() {
		where = append(where, "COALESCE(json_extract(messages.event_json, '$.end_time'), "+start+") >= ?")
		args = append(args, params.After.UTC().Format(time.RFC3339))
	}
	if !params.Before.IsZero() {
		where = append(where, start+" < ?")
		args = append(args, params.Before.UTC().Format(time.RFC3339))
	}
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, `
		SELECT messages.id, messages.chat_jid, chats.name, messages.sender, messages.is_from_me, messages.event_json
		FROM messages JOIN chats ON messages.chat_jid = chats.jid
		WHERE `+strings.Join(where, " AND ")+`
		ORDER BY `+start+`, messages.id, messages.chat_jid LIMIT ?`, args...)
	if err != nil {
		return nil, fmt.Errorf("list events: %w", err)
	}
	defer rows.Close()

	result := []CachedCalendarEvent{}
	for rows.Next() {
		var (
			event    CachedCalendarEvent
			chatName sql.NullString
			payload  string
		)
		if err := rows.Scan(&event.MessageID, &event.ChatJID, &chatName, &event.Sender, &event.IsFromMe, &payload); err != nil {
			return nil, fmt.Errorf("scan event: %w", err)
		}
		if err := json.Unmarshal([]byte(payload), &event.CalendarEvent); err != nil {
			return nil, fmt.Errorf("decode event_json: %w", err)
		}
		event.ChatName = chatName.String
		result = append(result, event)
	}
	return result, rows.Err()
}
