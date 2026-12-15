package store

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"time"

	"go.mau.fi/whatsmeow/types"
)

// RecordReaction keeps the current reaction (including an empty-text removal)
// even when its target has not arrived in the local cache yet.
func (s *Store) RecordReaction(ctx context.Context, owner, chat, messageID, reactor, emoji string, at time.Time, envelopeID string) error {
	if owner == "" || chat == "" || messageID == "" || reactor == "" {
		return fmt.Errorf("record reaction: owner, chat, target and reactor are required")
	}
	var storedOwner string
	if err := s.db.QueryRowContext(ctx, "SELECT value FROM meta WHERE key=?", cacheOwnerKey).Scan(&storedOwner); err != nil || storedOwner != owner {
		return ErrStoreOwnerMismatch
	}
	var eventAt any
	if !at.IsZero() {
		eventAt = utcTimestampText(at)
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO message_reactions
		(owner_jid, chat_jid, message_id, reactor_jid, emoji, event_at, envelope_id)
		SELECT value, ?, ?, ?, ?, ?, ? FROM meta WHERE key = ? AND value = ?
		ON CONFLICT (owner_jid, chat_jid, message_id, reactor_jid) DO UPDATE SET
		 emoji=excluded.emoji, event_at=excluded.event_at, envelope_id=excluded.envelope_id
		WHERE (COALESCE(excluded.event_at,''), excluded.emoji='', excluded.envelope_id) >
         (COALESCE(message_reactions.event_at,''), message_reactions.emoji='', message_reactions.envelope_id)`, chat, messageID, reactor, emoji, eventAt, envelopeID, cacheOwnerKey, owner)
	return err
}

func (s *Store) reactionRows(ctx context.Context, owner string, forms []string, messageID string) ([]reactionRow, error) {
	clause, args := chatJIDsInClause("chat_jid", forms)
	rows, err := s.db.QueryContext(ctx, `SELECT reactor_jid, emoji, COALESCE(event_at,''), envelope_id FROM message_reactions WHERE owner_jid=? AND message_id=? AND `+clause, append([]any{owner, messageID}, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []reactionRow
	for rows.Next() {
		var r reactionRow
		if err := rows.Scan(&r.reactor, &r.emoji, &r.at, &r.envelope); err != nil {
			return nil, err
		}
		result = append(result, r)
	}
	return result, rows.Err()
}

type reactionRow struct{ reactor, emoji, at, envelope string }

func (s *Store) reactionSummary(ctx context.Context, forms []string, messageID string) ([]ReactionSummary, bool, error) {
	var owner string
	if err := s.db.QueryRowContext(ctx, "SELECT value FROM meta WHERE key=?", cacheOwnerKey).Scan(&owner); err != nil {
		if err == sql.ErrNoRows {
			return nil, false, nil
		}
		return nil, false, err
	}
	if resolved := s.ResolveLIDToJID(owner); resolved != owner {
		owner = resolved
	}
	if jid, err := types.ParseJID(owner); err == nil {
		owner = jid.ToNonAD().String()
	}
	rows, err := s.reactionRows(ctx, owner, forms, messageID)
	if err != nil {
		return nil, false, err
	}
	// Resolve aliases before dropping removals so stale PN rows cannot revive a LID reaction.
	winners := map[string]reactionRow{}
	for _, row := range rows {
		reactor := row.reactor
		if resolved := s.ResolveLIDToJID(reactor); resolved != reactor {
			reactor = resolved
		}
		if jid, err := types.ParseJID(reactor); err == nil {
			reactor = jid.ToNonAD().String()
		}
		row.reactor = reactor
		old, ok := winners[reactor]
		if !ok || row.at > old.at || (row.at == old.at && row.emoji == "" && old.emoji != "") || (row.at == old.at && (row.emoji == "") == (old.emoji == "") && row.envelope > old.envelope) {
			winners[reactor] = row
		}
	}
	byEmoji := map[string]int{}
	own := winners[owner].emoji
	for _, row := range winners {
		if row.emoji == "" {
			continue
		}
		byEmoji[row.emoji]++
	}
	summaries := make([]ReactionSummary, 0, len(byEmoji))
	for emoji, count := range byEmoji {
		summaries = append(summaries, ReactionSummary{Emoji: emoji, Count: count, ByMe: own == emoji})
	}
	sort.Slice(summaries, func(i, j int) bool { return summaries[i].Emoji < summaries[j].Emoji })
	return summaries, own != "", nil
}
