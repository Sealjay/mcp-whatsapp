package store

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
)

const readEvidenceChats = `(SELECT json_group_array(DISTINCT r.chat_jid)
	FROM message_reads AS r
	WHERE r.owner_jid = (SELECT value FROM meta WHERE key = '` + cacheOwnerKey + `')
	AND r.message_id = messages.id AND r.is_from_me = messages.is_from_me)`

// RecordMessageReads keeps positive evidence independently of the message row,
// so a receipt can arrive before live delivery or history sync.
func (s *Store) RecordMessageReads(ctx context.Context, owner, chat, reader string, fromMe bool, ids []string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, id := range ids {
		if id == "" {
			continue
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO message_reads (owner_jid, chat_jid, message_id, is_from_me, reader_jid)
			SELECT value, ?, ?, ?, ? FROM meta WHERE key = ? AND value = ?
			ON CONFLICT DO NOTHING`, chat, id, fromMe, reader, cacheOwnerKey, owner); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) readState(ctx context.Context, m Message, evidence string) (string, error) {
	if evidence == "[]" {
		return "unknown", nil
	}
	var chats []string
	if err := json.Unmarshal([]byte(evidence), &chats); err != nil {
		return "", fmt.Errorf("decode message read evidence: %w", err)
	}
	if !slices.Contains(chats, m.ChatJID) {
		// Resolve aliases at read time so a mapping received after the receipt works.
		alias, err := s.pollChatAlias(ctx, m.ChatJID)
		if err != nil || !slices.Contains(chats, alias) {
			return "unknown", nil
		}
	}
	if m.IsFromMe {
		return "read_by_other", nil
	}
	return "read_by_me", nil
}
