package store

import (
	"database/sql"

	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// Author names whose cached message an edit or revoke may change: one of our
// own messages (FromMe), or a message received from one of Senders (bare user
// parts, as stored in messages.sender). An Author with neither matches nothing.
type Author struct {
	FromMe  bool
	Senders []string
}

// clause returns the SQL condition selecting rows written by a.
func (a Author) clause() (string, []any) {
	if a.FromMe {
		return "is_from_me = 1", nil
	}
	var senders []any
	for _, s := range a.Senders {
		if s != "" {
			senders = append(senders, s)
		}
	}
	if len(senders) == 0 {
		return "0", nil
	}
	return "is_from_me = 0 AND sender IN (?" + strings.Repeat(", ?", len(senders)-1) + ")", senders
}

// ApplyEdit replaces the content of a cached message with its edited text and
// records when it was edited; the message keeps its ID and timestamp. Only a
// message by author that has not been revoked is changed, and an edit older
// than the one already applied is ignored, since history sync can deliver
// edits again or out of order. Reports whether a row changed.
func (s *Store) ApplyEdit(ctx context.Context, chatJID, id string, author Author, content string, editedAt time.Time) (bool, error) {
	forms := s.knownForms(ctx, chatJID)
	who, whoArgs := author.clause()
	editedAtText := utcTimestampText(editedAt)
	args := []any{content, editedAtText, id}
	for _, form := range forms {
		args = append(args, form)
	}
	args = append(args, whoArgs...)
	args = append(args, editedAtText)
	res, err := s.db.ExecContext(ctx, `
		UPDATE messages SET content = ?, edited_at = ?
		WHERE id = ? AND chat_jid IN (?`+strings.Repeat(", ?", len(forms)-1)+`) AND `+who+`
		  AND event_json IS NULL AND revoked_at IS NULL
		  AND (edited_at IS NULL OR edited_at <= ?)`, args...)
	if err != nil {
		return false, fmt.Errorf("apply edit: %w", err)
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// ApplyCalendarEventEdit is ApplyEdit for an event: it also replaces the
// cached event details.
func (s *Store) ApplyCalendarEventEdit(ctx context.Context, chatJID, id string, author Author, content string, event CalendarEvent, editedAt time.Time) (bool, error) {
	return s.applyCalendarEventEdit(ctx, s.db, chatJID, id, author, content, event, editedAt)
}

type editWriter interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func (s *Store) applyCalendarEventEdit(ctx context.Context, db editWriter, chatJID, id string, author Author, content string, event CalendarEvent, editedAt time.Time) (bool, error) {
	payload, err := json.Marshal(event)
	if err != nil {
		return false, fmt.Errorf("marshal event: %w", err)
	}
	forms, err := s.JIDForms(ctx, chatJID)
	if err != nil {
		return false, err
	}
	who, whoArgs := author.clause()
	editedAtText := utcTimestampText(editedAt)
	target := "id = ? AND chat_jid IN (?" + strings.Repeat(", ?", len(forms)-1) + ") AND event_json IS NOT NULL"
	targetArgs := []any{id}
	for _, form := range forms {
		targetArgs = append(targetArgs, form)
	}
	args := append([]any{}, targetArgs...)
	args = append(args, editedAtText, editedAtText, event.Cancelled, content, editedAtText, string(payload))
	args = append(args, targetArgs...)
	args = append(args, whoArgs...)
	// Materialize the original state once so applying this revision to one
	// alias does not prevent the other alias from receiving the same edit.
	// History has whole-second precision. On a tie, keep the first revision
	// unless a cancellation supersedes an active event.
	res, err := db.ExecContext(ctx, `
		WITH blocked AS MATERIALIZED (
			SELECT EXISTS(SELECT 1 FROM messages WHERE `+target+` AND (
				revoked_at IS NOT NULL OR edited_at > ? OR
				(edited_at = ? AND (NOT ? OR json_extract(event_json, '$.cancelled')))
			)) AS found
		)
		UPDATE messages SET content = ?, edited_at = ?, event_json = ?
		WHERE `+target+` AND `+who+` AND `+visibleMessage+` AND NOT (SELECT found FROM blocked)`, args...)
	if err != nil {
		return false, fmt.Errorf("apply event edit: %w", err)
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// ApplyRevoke marks a cached message by author as deleted for everyone and
// records when. The row keeps its text, media and poll options: the cache
// never removes a message. Reports whether a row changed; revoking an already
// revoked message changes nothing.
func (s *Store) ApplyRevoke(ctx context.Context, chatJID, id string, author Author, revokedAt time.Time) (bool, error) {
	forms := s.knownForms(ctx, chatJID)
	s.messageWriteMu.Lock()
	defer s.messageWriteMu.Unlock()
	who, whoArgs := author.clause()
	args := []any{utcTimestampText(revokedAt.UTC()), id}
	for _, form := range forms {
		args = append(args, form)
	}
	args = append(args, whoArgs...)
	res, err := s.db.ExecContext(ctx, `
		UPDATE messages SET revoked_at = ?
		WHERE id = ? AND chat_jid IN (?`+strings.Repeat(", ?", len(forms)-1)+`) AND `+who+`
		  AND revoked_at IS NULL`, args...)
	if err != nil {
		return false, fmt.Errorf("apply revoke: %w", err)
	}
	n, err := res.RowsAffected()
	return n > 0, err
}
