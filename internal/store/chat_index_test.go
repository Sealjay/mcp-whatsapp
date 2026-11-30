package store

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestChatMessageIndexAndPreviewOrder(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	const chat = "447700000001@s.whatsapp.net"
	for _, id := range []string{"equal-time-a", "equal-time-z"} {
		m := Message{ID: id, ChatJID: chat, Sender: "447700000001", Content: id,
			Timestamp: time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)}
		if err := s.StoreMessage(ctx, m, nil, nil, nil, 0); err != nil {
			t.Fatal(err)
		}
	}

	for _, phase := range []string{"legacy", "first open", "repeat open"} {
		if phase != "legacy" {
			if err := migrateSchema(s.db); err != nil {
				t.Fatalf("%s: %v", phase, err)
			}
		}
		got, err := s.GetChat(ctx, chat, true)
		if err != nil || got.LastMessage != "equal-time-z" {
			t.Fatalf("%s: preview = %+v, error = %v", phase, got, err)
		}
	}

	rows, err := s.db.Query("EXPLAIN QUERY PLAN "+chatSelectSQL("c", true)+" WHERE c.jid = ?", chat)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var used bool
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		used = used || strings.Contains(detail, "INDEX idx_messages_chat_ts")
		if strings.Contains(detail, "TEMP B-TREE FOR ORDER BY") {
			t.Fatalf("chat preview should use index ordering: %s", detail)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if !used {
		t.Fatal("chat preview should use the per-chat message index")
	}
}
