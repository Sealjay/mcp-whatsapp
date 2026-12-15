package store

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
)

const MaxSendAttempts = 10_000

var (
	ErrSendAttemptConflict = errors.New("client_message_id was already used for a different request")
	ErrSendAttemptCapacity = errors.New("send attempt ledger is full")
	ErrSendAttemptOwner    = errors.New("send attempt owner does not match this store")
)

type SendAttempt struct {
	Status    string
	MessageID string
}

// ReserveSendAttempt durably inserts an unknown attempt before any external
// work. One conditional INSERT makes key uniqueness and capacity admission a
// single SQLite writer operation; existing keys are checked even at capacity.
func (s *Store) ReserveSendAttempt(ctx context.Context, owner string, keyHash, fingerprint [32]byte, messageID string, capacity int) (SendAttempt, bool, error) {
	db := s.sendLedger
	if capacity < 1 {
		return SendAttempt{}, false, errors.New("send attempt capacity must be positive")
	}
	result, err := db.ExecContext(ctx, `
		INSERT INTO idempotent_sends (owner_jid, key_hash, fingerprint, message_id, status)
		SELECT ?, ?, ?, ?, 'unknown'
		WHERE EXISTS (SELECT 1 FROM meta WHERE key = 'cache_owner_jid' AND value = ?)
		  AND (EXISTS (SELECT 1 FROM idempotent_sends WHERE owner_jid = ? AND key_hash = ?)
		       OR (SELECT COUNT(*) FROM idempotent_sends WHERE owner_jid = ?) < ?)
		ON CONFLICT (owner_jid, key_hash) DO NOTHING`,
		owner, keyHash[:], fingerprint[:], messageID,
		owner, owner, keyHash[:], owner, capacity,
	)
	if err != nil {
		return SendAttempt{}, false, fmt.Errorf("reserve send attempt: %w", err)
	}
	inserted, err := result.RowsAffected()
	if err != nil {
		return SendAttempt{}, false, fmt.Errorf("check send reservation: %w", err)
	}
	var attempt SendAttempt
	var storedFingerprint []byte

	err = db.QueryRowContext(ctx, `SELECT fingerprint, message_id, status
		FROM idempotent_sends WHERE owner_jid = ? AND key_hash = ?`, owner, keyHash[:]).Scan(
		&storedFingerprint, &attempt.MessageID, &attempt.Status,
	)
	if errors.Is(err, sql.ErrNoRows) {
		var storedOwner string
		ownerErr := db.QueryRowContext(ctx, "SELECT value FROM meta WHERE key = 'cache_owner_jid'").Scan(&storedOwner)
		if ownerErr != nil || storedOwner != owner {
			return SendAttempt{}, false, ErrSendAttemptOwner
		}
		return SendAttempt{}, false, ErrSendAttemptCapacity
	}
	if err != nil {
		return SendAttempt{}, false, fmt.Errorf("read send attempt: %w", err)
	}
	if !bytes.Equal(storedFingerprint, fingerprint[:]) {
		return attempt, false, ErrSendAttemptConflict
	}

	return attempt, inserted == 1, nil
}

// FinishSendAttempt records a definitive state transition. A send is
// confirmed only after WhatsApp acknowledges it; errors leave it unknown.
func (s *Store) FinishSendAttempt(ctx context.Context, owner string, keyHash [32]byte, status, messageID string) error {
	if status != "confirmed" && status != "refused" {
		return errors.New("invalid send attempt state")
	}
	db := s.sendLedger
	result, err := db.ExecContext(ctx, `UPDATE idempotent_sends SET status = ?, message_id = ?
		WHERE owner_jid = ? AND key_hash = ? AND status = 'unknown'`, status, messageID, owner, keyHash[:])
	if err != nil {
		return fmt.Errorf("finish send attempt: %w", err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("check send attempt update: %w", err)
	}
	if rows != 1 {
		return errors.New("send attempt is no longer unknown")
	}
	return nil
}
