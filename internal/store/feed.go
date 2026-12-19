package store

import (
	"context"
	"database/sql"
	"encoding/json"
)

// FeedMessage is one cached message in arrival order.
type FeedMessage struct {
	Seq       int64    `json:"seq"`
	ID        string   `json:"id"`
	ChatJID   string   `json:"chat_jid"`
	ChatName  string   `json:"chat_name,omitempty"`
	Sender    string   `json:"sender"`
	SenderIDs []string `json:"sender_ids,omitempty"`
	IsFromMe  bool     `json:"is_from_me"`
	Content   string   `json:"content"`
	MediaType string   `json:"media_type,omitempty"`
	Timestamp string   `json:"timestamp"`
}

// Feed returns up to limit messages stored after the given position, oldest
// first, and the position to pass next. A negative position returns no
// messages and the current end. A non-nil chats restricts the result.
func (s *Store) Feed(ctx context.Context, after int64, limit int, chats []string) ([]FeedMessage, int64, error) {
	out := []FeedMessage{}
	if after < 0 {
		var end int64
		err := s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(rowid),0) FROM messages`).Scan(&end)
		return out, end, err
	}
	if limit <= 0 || limit > 100 {
		limit = 100
	}
	query := `SELECT messages.rowid, messages.id, messages.chat_jid, chats.name, messages.sender,
		messages.is_from_me, messages.content, messages.media_type, messages.timestamp
		FROM messages LEFT JOIN chats ON chats.jid = messages.chat_jid
		WHERE messages.rowid > ? AND ` + visibleMessage
	args := []any{after}
	if chats != nil {
		list, err := json.Marshal(chats)
		if err != nil {
			return nil, after, err
		}
		query += ` AND messages.chat_jid IN (SELECT value FROM json_each(?))`
		args = append(args, string(list))
	}
	rows, err := s.db.QueryContext(ctx, query+` ORDER BY messages.rowid LIMIT ?`, append(args, limit)...)
	if err != nil {
		return nil, after, err
	}
	defer rows.Close()
	next := after
	for rows.Next() {
		var m FeedMessage
		var name, sender, content, media, ts sql.NullString
		if err := rows.Scan(&m.Seq, &m.ID, &m.ChatJID, &name, &sender, &m.IsFromMe, &content, &media, &ts); err != nil {
			return nil, after, err
		}
		m.ChatName, m.Sender, m.Content, m.MediaType, m.Timestamp = name.String, sender.String, content.String, media.String, ts.String
		next = m.Seq
		out = append(out, m)
	}
	return out, next, rows.Err()
}
