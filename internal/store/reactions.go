package store

import (
	"context"
	"encoding/json"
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

type reactionRow struct{ reactor, emoji, at, envelope string }

// One row per permitted physical target; index identifies the logical page row.
type reactionTarget struct {
	Index    int
	Chat, ID string
}

func (s *Store) reactionPage(ctx context.Context, targets []reactionTarget) (map[int][]ReactionSummary, error) {
	if len(targets) == 0 {
		return nil, nil
	}
	data, err := json.Marshal(targets)
	if err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT json_extract(p.value,'$.Index'),r.owner_jid,r.reactor_jid,r.emoji,COALESCE(r.event_at,''),r.envelope_id FROM json_each(?) p JOIN message_reactions r ON r.chat_jid=json_extract(p.value,'$.Chat') AND r.message_id=json_extract(p.value,'$.ID') WHERE r.owner_jid=(SELECT value FROM meta WHERE key=?)`, string(data), cacheOwnerKey)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	byTarget := map[int][]reactionRow{}
	var owner string
	var users []string
	for rows.Next() {
		var i int
		var r reactionRow
		if err := rows.Scan(&i, &owner, &r.reactor, &r.emoji, &r.at, &r.envelope); err != nil {
			return nil, err
		}
		byTarget[i] = append(byTarget[i], r)
		users = append(users, r.reactor)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	aliases := s.pageAliases(ctx, append(users, owner))
	out := map[int][]ReactionSummary{}
	for i, rs := range byTarget {
		out[i] = summariseReactions(canonicalUser(owner, aliases), rs, aliases)
	}
	return out, nil
}
func canonicalUser(jid string, aliases map[string]string) string {
	if j, err := types.ParseJID(jid); err == nil {
		jid = j.ToNonAD().String()
		if j.Server == types.HiddenUserServer && aliases[jid] != "" {
			jid = aliases[jid]
		}
	}
	return jid
}
func (s *Store) reactionSummary(ctx context.Context, forms []string, id string) ([]ReactionSummary, bool, error) {
	var keys []reactionTarget
	for _, f := range forms {
		keys = append(keys, reactionTarget{0, f, id})
	}
	result, err := s.reactionPage(ctx, keys)
	rs := result[0]
	for _, r := range rs {
		if r.ByMe {
			return rs, true, err
		}
	}
	return rs, false, err
}
func summariseReactions(owner string, rows []reactionRow, aliases map[string]string) []ReactionSummary {
	// Resolve aliases before dropping removals so stale PN rows cannot revive a LID reaction.
	winners := map[string]reactionRow{}
	for _, row := range rows {
		reactor := canonicalUser(row.reactor, aliases)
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
	return summaries
}
