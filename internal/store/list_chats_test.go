package store

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
)

func explainPlan(t *testing.T, s *Store, query string, args ...any) []string {
	t.Helper()
	rows, err := s.db.Query("EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		t.Fatalf("EXPLAIN QUERY PLAN: %v\nSQL:\n%s", err, query)
	}
	defer rows.Close()
	var details []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatalf("scan explain row: %v", err)
		}
		details = append(details, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("explain rows err: %v", err)
	}
	return details
}

func TestListChats_QueryPlanPaginatesBeforeMessageJoin(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { s.Close() })

	cases := []struct {
		name     string
		hasQuery bool
		sortBy   string
		args     []any
	}{
		{"last_active_all", false, "last_active", []any{20, 0}},
		{"name_all", false, "name", []any{20, 0}},
		{"last_active_filtered", true, "last_active", []any{"%alice%", "%alice%", 20, 0}},
		{"name_filtered", true, "name", []any{"%alice%", "%alice%", 20, 0}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sqlText := listChatsSQL(tc.hasQuery, true, tc.sortBy)
			details := explainPlan(t, s, sqlText, tc.args...)
			plan := strings.Join(details, "\n")
			t.Logf("EXPLAIN QUERY PLAN (%s):\n%s", tc.name, plan)

			var usedIndex, sawJoin bool
			for _, d := range details {
				if strings.Contains(d, "SCAN messages") || strings.Contains(d, "SCAN latest_msg") {
					t.Fatalf("ListChats must not full-scan messages:\n%s", plan)
				}
				if strings.Contains(d, "INDEX idx_messages_chat_ts") {
					usedIndex = true
				}
				if strings.Contains(d, "LEFT-JOIN") {
					sawJoin = true
				}
				if sawJoin && strings.Contains(d, "USE TEMP B-TREE FOR ORDER BY") {
					t.Fatalf("ListChats sorted after LEFT JOIN messages instead of paginating chats first:\n%s", plan)
				}
			}
			if !usedIndex {
				t.Fatalf("ListChats should use idx_messages_chat_ts:\n%s", plan)
			}
			if !strings.Contains(plan, "page_chats") {
				t.Fatalf("ListChats should paginate chats via page_chats CTE before joining messages:\n%s", plan)
			}
		})
	}

	t.Run("without_last_message_skips_messages", func(t *testing.T) {
		sqlText := listChatsSQL(false, false, "last_active")
		details := explainPlan(t, s, sqlText, 20, 0)
		plan := strings.Join(details, "\n")
		if strings.Contains(plan, "messages") {
			t.Fatalf("ListChats(includeLastMessage=false) should not touch messages:\n%s", plan)
		}
	})
}

func TestListChats_ParityAndEdgeCases(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	ctx := context.Background()

	base := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)

	// 1. Chat with multiple messages including an equal-timestamp tie (tie-break by id DESC).
	const alice = "447700000001@s.whatsapp.net"
	if err := s.StoreChat(alice, "Alice", base.Add(3*time.Hour)); err != nil {
		t.Fatal(err)
	}
	for _, m := range []Message{
		{ID: "m1", ChatJID: alice, Sender: "447700000001", Content: "older", Timestamp: base.Add(1 * time.Hour)},
		{ID: "m2-a", ChatJID: alice, Sender: "447700000001", Content: "tie-a", Timestamp: base.Add(3 * time.Hour)},
		{ID: "m2-z", ChatJID: alice, Sender: "447700000001", Content: "tie-z", Timestamp: base.Add(3 * time.Hour), IsFromMe: true},
	} {
		if err := s.StoreMessage(ctx, m, nil, nil, nil, 0); err != nil {
			t.Fatal(err)
		}
	}

	// 2. Group chat with an edited latest message.
	const grp = "120363000000001@g.us"
	if err := s.StoreChat(grp, "Beta Group", base.Add(4*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := s.StoreMessage(ctx, Message{
		ID: "g1", ChatJID: grp, Sender: "447700000002", Content: "updated text", Timestamp: base.Add(4 * time.Hour),
	}, nil, nil, nil, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, "UPDATE messages SET edited_at = ? WHERE id = ? AND chat_jid = ?",
		utcTimestampText(base.Add(4*time.Hour+time.Minute)), "g1", grp); err != nil {
		t.Fatal(err)
	}

	// 3. Chat with zero messages.
	const empty = "447700000003@s.whatsapp.net"
	if err := s.StoreChat(empty, "Charlie Empty", base.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}

	// 4. Chat whose only message is deleted_for_me.
	const hidden = "447700000004@s.whatsapp.net"
	if err := s.StoreChat(hidden, "Delta Hidden", base.Add(1*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := s.StoreMessage(ctx, Message{
		ID: "h1", ChatJID: hidden, Sender: "447700000004", Content: "secret", Timestamp: base.Add(1 * time.Hour),
	}, nil, nil, nil, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, "UPDATE messages SET deleted_for_me_at = ? WHERE id = ? AND chat_jid = ?",
		utcTimestampText(base.Add(2*time.Hour)), "h1", hidden); err != nil {
		t.Fatal(err)
	}

	// Sort by last_active (default / "") with includeLastMessage=true.
	got, err := s.ListChats(ctx, "", 10, 0, true, "")
	if err != nil {
		t.Fatalf("ListChats last_active: %v", err)
	}
	wantOrder := []string{grp, alice, empty, hidden}
	if len(got) != len(wantOrder) {
		t.Fatalf("len = %d, want %d", len(got), len(wantOrder))
	}
	for i, jid := range wantOrder {
		if got[i].JID != jid {
			t.Fatalf("order[%d] = %s, want %s", i, got[i].JID, jid)
		}
	}
	if !got[0].IsGroup || got[0].LastMessage != "[edited] updated text" {
		t.Fatalf("group chat = %+v", got[0])
	}
	if got[1].LastMessage != "tie-z" || !got[1].LastIsFromMe || got[1].LastSender != "447700000001" {
		t.Fatalf("alice chat = %+v", got[1])
	}
	if got[2].LastMessage != "" || got[2].LastSender != "" {
		t.Fatalf("empty chat should have empty preview, got %+v", got[2])
	}
	if got[3].LastMessage != "" {
		t.Fatalf("deleted_for_me chat should have empty preview, got %+v", got[3])
	}

	// Pagination across pages matches full slice exactly.
	p0, err := s.ListChats(ctx, "", 2, 0, true, "last_active")
	if err != nil {
		t.Fatalf("page 0: %v", err)
	}
	p1, err := s.ListChats(ctx, "", 2, 1, true, "last_active")
	if err != nil {
		t.Fatalf("page 1: %v", err)
	}
	p2, err := s.ListChats(ctx, "", 2, 2, true, "last_active")
	if err != nil {
		t.Fatalf("page 2: %v", err)
	}
	if len(p0) != 2 || len(p1) != 2 || len(p2) != 0 {
		t.Fatalf("page lengths = %d, %d, %d; want 2, 2, 0", len(p0), len(p1), len(p2))
	}
	if p0[0] != got[0] || p0[1] != got[1] || p1[0] != got[2] || p1[1] != got[3] {
		t.Fatalf("paginated rows differ from unpaginated:\np0=%+v\np1=%+v\ngot=%+v", p0, p1, got)
	}

	// includeLastMessage=false omits message fields while keeping order.
	noMsg, err := s.ListChats(ctx, "", 10, 0, false, "last_active")
	if err != nil {
		t.Fatalf("includeLastMessage=false: %v", err)
	}
	if len(noMsg) != 4 || noMsg[0].JID != grp || noMsg[0].LastMessage != "" || noMsg[1].LastMessage != "" {
		t.Fatalf("includeLastMessage=false unexpected: %+v", noMsg)
	}

	// Sort by name ascending.
	byName, err := s.ListChats(ctx, "", 10, 0, true, "name")
	if err != nil {
		t.Fatalf("sortBy=name: %v", err)
	}
	wantByName := []string{alice, grp, empty, hidden}
	for i, jid := range wantByName {
		if byName[i].JID != jid {
			t.Fatalf("byName[%d] = %s, want %s", i, byName[i].JID, jid)
		}
	}

	// Query filter (case-insensitive name and JID substring).
	byQueryName, err := s.ListChats(ctx, "ALICE", 10, 0, true, "last_active")
	if err != nil || len(byQueryName) != 1 || byQueryName[0].JID != alice || byQueryName[0].LastMessage != "tie-z" {
		t.Fatalf("query ALICE = %+v, err=%v", byQueryName, err)
	}
	byQueryJID, err := s.ListChats(ctx, "120363000000001", 10, 0, true, "last_active")
	if err != nil || len(byQueryJID) != 1 || byQueryJID[0].JID != grp {
		t.Fatalf("query JID = %+v, err=%v", byQueryJID, err)
	}
}

func TestListChats_LargeFixturePerformance(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { s.Close() })

	const (
		numChats    = 500
		msgsPerChat = 40 // 20,000 messages total
		pageLimit   = 20
	)
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	tx, err := s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	chatStmt, err := tx.Prepare(`INSERT INTO chats (jid, name, last_message_time) VALUES (?, ?, ?)`)
	if err != nil {
		t.Fatal(err)
	}
	msgStmt, err := tx.Prepare(`INSERT INTO messages (id, chat_jid, sender, content, timestamp, is_from_me) VALUES (?, ?, ?, ?, ?, 0)`)
	if err != nil {
		t.Fatal(err)
	}
	for c := 0; c < numChats; c++ {
		jid := fmt.Sprintf("4477%08d@s.whatsapp.net", c)
		chatTS := base.Add(time.Duration(c) * time.Minute)
		if _, err := chatStmt.Exec(jid, fmt.Sprintf("Chat %04d", c), utcTimestampText(chatTS)); err != nil {
			t.Fatal(err)
		}
		for m := 0; m < msgsPerChat; m++ {
			msgTS := chatTS.Add(-time.Duration(msgsPerChat-1-m) * time.Second)
			if _, err := msgStmt.Exec(
				fmt.Sprintf("msg-%04d-%03d", c, m),
				jid,
				fmt.Sprintf("4477%08d", c),
				fmt.Sprintf("body-%04d-%03d", c, m),
				utcTimestampText(msgTS),
			); err != nil {
				t.Fatal(err)
			}
		}
	}
	chatStmt.Close()
	msgStmt.Close()
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	start := time.Now()
	chats, err := s.ListChats(ctx, "", pageLimit, 0, true, "last_active")
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("ListChats: %v", err)
	}
	if len(chats) != pageLimit {
		t.Fatalf("len = %d, want %d", len(chats), pageLimit)
	}
	wantTopJID := fmt.Sprintf("4477%08d@s.whatsapp.net", numChats-1)
	wantTopMsg := fmt.Sprintf("body-%04d-%03d", numChats-1, msgsPerChat-1)
	if chats[0].JID != wantTopJID || chats[0].LastMessage != wantTopMsg {
		t.Fatalf("top chat = (%s, %q), want (%s, %q)", chats[0].JID, chats[0].LastMessage, wantTopJID, wantTopMsg)
	}
	if elapsed > 200*time.Millisecond {
		t.Fatalf("ListChats on %d chats / %d messages took %v (want < 200ms)", numChats, numChats*msgsPerChat, elapsed)
	}
	t.Logf("ListChats (%d chats, %d messages, limit %d): %v", numChats, numChats*msgsPerChat, pageLimit, elapsed)
}

func TestListChats_LegacyDBUpgradeIdempotent(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatalf("initial Open: %v", err)
	}
	ctx := context.Background()
	const chat = "447700009999@s.whatsapp.net"
	ts := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	if err := s.StoreChat(chat, "Legacy User", ts); err != nil {
		t.Fatal(err)
	}
	if err := s.StoreMessage(ctx, Message{
		ID: "leg-1", ChatJID: chat, Sender: "447700009999", Content: "hello legacy", Timestamp: ts,
	}, nil, nil, nil, 0); err != nil {
		t.Fatal(err)
	}
	// Simulate an existing pre-index DB by dropping idx_messages_chat_ts.
	if _, err := s.db.Exec("DROP INDEX idx_messages_chat_ts"); err != nil {
		t.Fatalf("drop index: %v", err)
	}
	s.Close()

	// Reopen twice to verify idempotent creation and zero data loss.
	for _, attempt := range []string{"first reopen", "second reopen"} {
		reopened, err := Open(dir)
		if err != nil {
			t.Fatalf("%s: Open: %v", attempt, err)
		}
		var count int
		if err := reopened.db.QueryRow(
			"SELECT count(*) FROM sqlite_master WHERE type='index' AND name='idx_messages_chat_ts'",
		).Scan(&count); err != nil || count != 1 {
			reopened.Close()
			t.Fatalf("%s: idx_messages_chat_ts count = %d, err = %v", attempt, count, err)
		}
		chats, err := reopened.ListChats(ctx, "", 10, 0, true, "last_active")
		if err != nil || len(chats) != 1 || chats[0].LastMessage != "hello legacy" {
			reopened.Close()
			t.Fatalf("%s: ListChats = %+v, err = %v", attempt, chats, err)
		}
		reopened.Close()
	}
}
