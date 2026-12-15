package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
)

const cacheOwnerKey = "cache_owner_jid"

var ErrStoreOwnerMismatch = errors.New("this store belongs to a different WhatsApp account; use a fresh -store directory")

// CheckAccount verifies the cache owner, recording the first owner only when
// the caller has a verified session and an empty or explicitly adopted cache.
func (s *Store) CheckAccount(ctx context.Context, account string, claim, adopt bool) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var owner string
	err = tx.QueryRowContext(ctx, "SELECT value FROM meta WHERE key = ?", cacheOwnerKey).Scan(&owner)
	if err == nil {
		if account != "" && owner != account {
			return ErrStoreOwnerMismatch
		}
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	var populated bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM chats UNION ALL SELECT 1 FROM messages UNION ALL SELECT 1 FROM message_reactions
		UNION ALL SELECT 1 FROM poll_votes UNION ALL SELECT 1 FROM pending_poll_votes UNION ALL SELECT 1 FROM deleted_for_me
		UNION ALL SELECT 1 FROM pending_calendar_event_edits
		UNION ALL SELECT 1 FROM labels UNION ALL SELECT 1 FROM chat_labels
		UNION ALL SELECT 1 FROM transcripts UNION ALL SELECT 1 FROM idempotent_sends
		UNION ALL SELECT 1 FROM meta
	)`).Scan(&populated)
	if err != nil {
		return err
	}
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.Name() != "uploads" && strings.Contains(entry.Name(), "@") {
			populated = true
		}
	}
	if populated && !adopt {
		if account == "" {
			return errors.New("this archive has no verified WhatsApp session; preserve it and use a fresh -store directory")
		}
		return errors.New("confirm this archive belongs to the saved account with whatsapp-mcp -store DIR login -adopt-legacy-store")
	}
	if !claim || account == "" {
		return nil
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO meta (key, value) VALUES (?, ?)", cacheOwnerKey, account); err != nil {
		return fmt.Errorf("record cache owner: %w", err)
	}
	return tx.Commit()
}
