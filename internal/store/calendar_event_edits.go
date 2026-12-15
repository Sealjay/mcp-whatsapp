package store

import (
	"context"
	"strings"
	"time"
)

const MaxPendingCalendarEventEditBytes = 16 * 1024

// PendingCalendarEventEdit holds the encrypted envelope and its observed sender.
type PendingCalendarEventEdit struct {
	ReceiptID                               int64
	OwnerJID, ChatJID, SenderJID, MessageID string
	FromMe                                  bool
	Timestamp                               time.Time
	Payload                                 []byte
}

// QueueCalendarEventEdit keeps the first receipt and caps each account's inbox
// independently of poll votes. Insertion and eviction commit together.
func (s *Store) QueueCalendarEventEdit(ctx context.Context, edit PendingCalendarEventEdit) (int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `INSERT INTO pending_calendar_event_edits
		(owner_jid, chat_jid, sender_jid, message_id, is_from_me, timestamp, payload)
		VALUES (?, ?, ?, ?, ?, ?, ?) ON CONFLICT DO NOTHING`,
		edit.OwnerJID, edit.ChatJID, edit.SenderJID, edit.MessageID, edit.FromMe, utcTimestampText(edit.Timestamp), edit.Payload); err != nil {
		return 0, err
	}
	result, err := tx.ExecContext(ctx, `DELETE FROM pending_calendar_event_edits WHERE receipt IN (
		SELECT receipt FROM pending_calendar_event_edits WHERE owner_jid = ? ORDER BY receipt
		LIMIT MAX(0, (SELECT COUNT(*) FROM pending_calendar_event_edits WHERE owner_jid = ?) - 1000)
	)`, edit.OwnerJID, edit.OwnerJID)
	if err != nil {
		return 0, err
	}
	evicted, err := result.RowsAffected()
	if err != nil {
		return 0, err
	}
	return evicted, tx.Commit()
}

// PendingCalendarEventEdits returns a snapshot, optionally limited to the
// observed chat and its known alias.
func (s *Store) PendingCalendarEventEdits(ctx context.Context, owner, chat string) ([]PendingCalendarEventEdit, error) {
	query := `SELECT receipt, chat_jid, sender_jid, message_id, is_from_me, timestamp, payload
		FROM pending_calendar_event_edits WHERE owner_jid = ?`
	args := []any{owner}
	if chat != "" {
		forms, err := s.JIDForms(ctx, chat)
		if err != nil {
			return nil, err
		}
		query += " AND chat_jid IN (?" + strings.Repeat(", ?", len(forms)-1) + ")"
		for _, form := range forms {
			args = append(args, form)
		}
	}
	rows, err := s.db.QueryContext(ctx, query+" ORDER BY timestamp DESC, receipt", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var edits []PendingCalendarEventEdit
	for rows.Next() {
		edit := PendingCalendarEventEdit{OwnerJID: owner}
		if err := rows.Scan(&edit.ReceiptID, &edit.ChatJID, &edit.SenderJID, &edit.MessageID, &edit.FromMe, &edit.Timestamp, &edit.Payload); err != nil {
			return nil, err
		}
		edits = append(edits, edit)
	}
	return edits, rows.Err()
}

func (s *Store) DropCalendarEventEdit(ctx context.Context, edit PendingCalendarEventEdit) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM pending_calendar_event_edits WHERE owner_jid = ? AND receipt = ?`, edit.OwnerJID, edit.ReceiptID)
	return err
}

// HasCalendarEvent reports whether the original is cached under either known
// form of the chat, including originals that have since been deleted.
func (s *Store) HasCalendarEvent(ctx context.Context, chat, id string) (bool, error) {
	forms, err := s.JIDForms(ctx, chat)
	if err != nil {
		return false, err
	}
	args := []any{id}
	for _, form := range forms {
		args = append(args, form)
	}
	var found bool
	err = s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM messages WHERE event_json IS NOT NULL
		AND id = ? AND chat_jid IN (?`+strings.Repeat(", ?", len(forms)-1)+`))`, args...).Scan(&found)
	return found, err
}
