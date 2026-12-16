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
	if _, err := tx.ExecContext(ctx, `INSERT INTO pending_envelopes
		(kind,owner_jid, chat_jid, sender_jid, message_id, is_from_me, timestamp, payload)
		VALUES ('event', ?, ?, ?, ?, ?, ?, ?) ON CONFLICT DO NOTHING`,
		edit.OwnerJID, edit.ChatJID, edit.SenderJID, edit.MessageID, edit.FromMe, utcTimestampText(edit.Timestamp), edit.Payload); err != nil {
		return 0, err
	}
	evicted, err := trimPending(ctx, tx, "event", edit.OwnerJID)
	if err != nil {
		return 0, err
	}
	return evicted, tx.Commit()
}

// PendingCalendarEventEdits returns a snapshot, optionally limited to the
// observed chat and its known alias.
func (s *Store) PendingCalendarEventEdits(ctx context.Context, owner, chat string) ([]PendingCalendarEventEdit, error) {
	query := `SELECT receipt, chat_jid, sender_jid, message_id, is_from_me, timestamp, payload
		FROM pending_envelopes WHERE kind='event' AND owner_jid = ?`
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
	_, err := s.db.ExecContext(ctx, dropEventReceipt, edit.OwnerJID, edit.ReceiptID)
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

const dropEventReceipt = `DELETE FROM pending_envelopes WHERE kind='event' AND owner_jid = ? AND receipt = ?`

// CompleteCalendarEventEdit consumes only this snapshot. If it has since been
// evicted or replaced it cannot update the original. A failed update rolls back the acknowledgement.
func (s *Store) CompleteCalendarEventEdit(ctx context.Context, p PendingCalendarEventEdit, id string, author Author, content string, event CalendarEvent) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	r, err := tx.ExecContext(ctx, dropEventReceipt, p.OwnerJID, p.ReceiptID)
	if err != nil {
		return err
	}
	n, err := r.RowsAffected()
	if err != nil || n == 0 {
		return err
	}
	if _, err := s.applyCalendarEventEdit(ctx, tx, p.ChatJID, id, author, content, event, p.Timestamp); err != nil {
		return err
	}
	return tx.Commit()
}
