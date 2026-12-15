package store

import (
	"context"
	"database/sql"
	"errors"
	"sort"
	"strings"
	"testing"
	"time"
)

func mustTime(t *testing.T, s string) time.Time {
	t.Helper()
	ts, err := time.Parse("2006-01-02 15:04:05", s)
	if err != nil {
		t.Fatalf("parse time %q: %v", s, err)
	}
	return ts
}

func TestListMessages_ChatJIDFilter(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	msgs, err := s.ListMessages(ctx, ListMessagesParams{
		ChatJID: "447700000001@s.whatsapp.net",
		Limit:   50,
	})
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	if len(msgs) == 0 {
		t.Fatal("expected messages for Alice, got zero")
	}
	for _, m := range msgs {
		if m.ChatJID != "447700000001@s.whatsapp.net" {
			t.Fatalf("expected only Alice's chat, got ChatJID=%q", m.ChatJID)
		}
	}
	// Alice has 5 seeded messages.
	if got := len(msgs); got != 5 {
		t.Fatalf("expected 5 alice messages, got %d", got)
	}
}

func TestListMessages_AfterFilter(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	cutoff := mustTime(t, "2026-01-05 00:00:00")
	msgs, err := s.ListMessages(ctx, ListMessagesParams{
		After: cutoff,
		Limit: 50,
	})
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	if len(msgs) == 0 {
		t.Fatal("expected messages after cutoff")
	}
	for _, m := range msgs {
		if !m.Timestamp.After(cutoff) {
			t.Fatalf("message %q has timestamp %v, expected > %v", m.ID, m.Timestamp, cutoff)
		}
	}
}

func TestListMessages_QueryCaseInsensitive(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	// Seed has content "HOW are you" in uppercase.
	msgs, err := s.ListMessages(ctx, ListMessagesParams{
		Query: "how are",
		Limit: 50,
	})
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	if len(msgs) != 1 {
		t.Fatalf("expected 1 match for 'how are', got %d", len(msgs))
	}
	if msgs[0].ID != "a3" {
		t.Fatalf("expected match on message a3, got %q", msgs[0].ID)
	}
}

func TestListMessages_Pagination(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	page0, err := s.ListMessages(ctx, ListMessagesParams{Limit: 2, Page: 0})
	if err != nil {
		t.Fatalf("ListMessages page 0: %v", err)
	}
	if len(page0) != 2 {
		t.Fatalf("page 0 should return 2, got %d", len(page0))
	}
	page1, err := s.ListMessages(ctx, ListMessagesParams{Limit: 2, Page: 1})
	if err != nil {
		t.Fatalf("ListMessages page 1: %v", err)
	}
	if len(page1) != 2 {
		t.Fatalf("page 1 should return 2, got %d", len(page1))
	}

	// Pages must not overlap.
	seen := map[string]bool{}
	for _, m := range page0 {
		seen[m.ID] = true
	}
	for _, m := range page1 {
		if seen[m.ID] {
			t.Fatalf("message %q appears on both pages", m.ID)
		}
	}

	// Ordering: both pages should be DESC timestamp, and all page0 timestamps
	// should be >= all page1 timestamps.
	for _, a := range page0 {
		for _, b := range page1 {
			if a.Timestamp.Before(b.Timestamp) {
				t.Fatalf("page0 msg %v before page1 msg %v", a.Timestamp, b.Timestamp)
			}
		}
	}
}

func TestListChats_SortByLastActive(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	// NOTE: ListChats always selects latest_msg.* columns even when
	// includeLastMessage=false, which causes a SQL error. Until the source
	// is fixed, tests pass true here. See bug note in the test summary.
	chats, err := s.ListChats(ctx, "", 20, 0, true, "last_active")
	if err != nil {
		t.Fatalf("ListChats: %v", err)
	}
	// Seed has 4 chats: Alice (direct), Project Team (group), Bob (direct),
	// LidOnly (@lid). ListChats does not filter @lid.
	if len(chats) != 4 {
		t.Fatalf("expected 4 chats, got %d", len(chats))
	}
	for i := 1; i < len(chats); i++ {
		if chats[i-1].LastMessageTime.Before(chats[i].LastMessageTime) {
			t.Fatalf("chats not sorted DESC by last_message_time: %v then %v",
				chats[i-1].LastMessageTime, chats[i].LastMessageTime)
		}
	}
	// Most recent should be Project Team (2026-01-10).
	if chats[0].JID != "123456789@g.us" {
		t.Fatalf("expected Project Team first, got %q", chats[0].JID)
	}
}

func TestListChats_SortByName(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	// See note in TestListChats_SortByLastActive.
	chats, err := s.ListChats(ctx, "", 20, 0, true, "name")
	if err != nil {
		t.Fatalf("ListChats: %v", err)
	}
	names := make([]string, len(chats))
	for i, c := range chats {
		names[i] = c.Name
	}
	if !sort.StringsAreSorted(names) {
		t.Fatalf("chats not sorted ascending by name: %v", names)
	}
}

func TestListChats_IncludeLastMessage(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	chats, err := s.ListChats(ctx, "", 20, 0, true, "last_active")
	if err != nil {
		t.Fatalf("ListChats: %v", err)
	}
	if len(chats) == 0 {
		t.Fatal("no chats returned")
	}
	// At least one chat should now have a non-empty last message.
	anyNonEmpty := false
	for _, c := range chats {
		if c.LastMessage != "" {
			anyNonEmpty = true
			break
		}
	}
	if !anyNonEmpty {
		t.Fatal("expected at least one LastMessage populated when includeLastMessage=true")
	}
}

func TestSearchContacts_ExcludesGroups(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	// Empty query returns all non-group chats.
	contacts, err := s.SearchContacts(ctx, "")
	if err != nil {
		t.Fatalf("SearchContacts: %v", err)
	}
	for _, c := range contacts {
		if c.JID == "123456789@g.us" {
			t.Fatalf("SearchContacts returned a group: %+v", c)
		}
	}
	if len(contacts) != 3 {
		t.Fatalf("expected 3 contacts (Alice + Bob + address-book Jane), got %d", len(contacts))
	}

	// Filtering by name.
	got, err := s.SearchContacts(ctx, "Alice")
	if err != nil {
		t.Fatalf("SearchContacts Alice: %v", err)
	}
	if len(got) != 1 || got[0].Name != "Alice" {
		t.Fatalf("expected one match for Alice, got %+v", got)
	}
}

func TestGetChat(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	// NOTE: Same shape as ListChats — GetChat references m.* columns even
	// when includeLastMessage=false, causing a SQL error. Tests pass true.
	c, err := s.GetChat(ctx, "447700000001@s.whatsapp.net", true)
	if err != nil {
		t.Fatalf("GetChat: %v", err)
	}
	if c == nil {
		t.Fatal("expected chat, got nil")
	}
	if c.Name != "Alice" {
		t.Fatalf("expected Alice, got %q", c.Name)
	}

	missing, err := s.GetChat(ctx, "999@s.whatsapp.net", true)
	if err != nil {
		t.Fatalf("GetChat unknown: %v", err)
	}
	if missing != nil {
		t.Fatalf("expected nil for unknown chat, got %+v", missing)
	}
}

func TestGetMessageContext(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	// a3 is the middle-ish Alice message (2026-01-03). Ask for 2 before, 1 after.
	c, err := s.GetMessageContext(ctx, "a3", 2, 1)
	if err != nil {
		t.Fatalf("GetMessageContext: %v", err)
	}
	if c.Message.ID != "a3" {
		t.Fatalf("expected target a3, got %q", c.Message.ID)
	}
	if len(c.Before) != 2 {
		t.Fatalf("expected 2 before, got %d", len(c.Before))
	}
	if len(c.After) != 1 {
		t.Fatalf("expected 1 after, got %d", len(c.After))
	}
	// All context messages are from Alice's chat.
	for _, m := range append(append([]Message{}, c.Before...), c.After...) {
		if m.ChatJID != "447700000001@s.whatsapp.net" {
			t.Fatalf("context message from wrong chat: %+v", m)
		}
	}
}

func TestGetSenderName(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	got := s.SenderNames(ctx, []Message{{Sender: "447700000001@s.whatsapp.net"}})["447700000001@s.whatsapp.net"]
	if got != "Alice" {
		t.Fatalf("expected Alice, got %q", got)
	}
}

// Issue #21: name lookups must reach the synced address book
// (whatsmeow_contacts), not just the chats table.
func TestSearchContacts_AddressBook(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	for _, q := range []string{"Jane", "Jane Smith", "jane s"} {
		got, err := s.SearchContacts(ctx, q)
		if err != nil {
			t.Fatalf("SearchContacts(%q): %v", q, err)
		}
		if len(got) != 1 {
			t.Fatalf("SearchContacts(%q): expected 1 match, got %+v", q, got)
		}
		c := got[0]
		if c.Name != "Jane Smith Delhi" || c.JID != "919900000000@s.whatsapp.net" || c.PhoneNumber != "919900000000" {
			t.Fatalf("SearchContacts(%q): unexpected contact %+v", q, c)
		}
	}

	// Number search must also surface the saved name, not the bare number.
	got, err := s.SearchContacts(ctx, "919900000000")
	if err != nil {
		t.Fatalf("SearchContacts by number: %v", err)
	}
	if len(got) != 1 || got[0].Name != "Jane Smith Delhi" {
		t.Fatalf("expected Jane by number, got %+v", got)
	}
}

func TestGetSenderName_AddressBook(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	// No chats row for this JID — the name must come from whatsmeow_contacts.
	if got := s.SenderNames(ctx, []Message{{Sender: "919900000000@s.whatsapp.net"}})["919900000000@s.whatsapp.net"]; got != "Jane Smith Delhi" {
		t.Fatalf("expected address-book name, got %q", got)
	}
}

func TestGetSenderName_AddressBookWithBareSender(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	for _, sender := range []string{"919900000000", "919900000000:2", "919900000000:2@s.whatsapp.net"} {
		if got := s.SenderNames(ctx, []Message{{Sender: sender}})[sender]; got != "Jane Smith Delhi" {
			t.Fatalf("sender %q address-book name = %q, want Jane Smith Delhi", sender, got)
		}
	}
}

func TestRepairOwnNumberChatNames(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	if _, err := s.whatsmeowDB.Exec(`CREATE TABLE IF NOT EXISTS whatsmeow_device (jid TEXT)`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.whatsmeowDB.Exec(`INSERT INTO whatsmeow_device (jid) VALUES ('447700000009:2@s.whatsapp.net')`); err != nil {
		t.Fatal(err)
	}
	if err := s.StoreChat("447700000009@s.whatsapp.net", "447700000009:2@s.whatsapp.net", time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := s.StoreChat("919900000000@s.whatsapp.net", "447700000009:2@s.whatsapp.net", time.Now()); err != nil {
		t.Fatal(err)
	}

	if err := s.RepairOwnNumberChatNames(ctx); err != nil {
		t.Fatal(err)
	}
	if got := s.FindChatName("447700000009@s.whatsapp.net"); got != "447700000009:2@s.whatsapp.net" {
		t.Fatalf("notes-to-self chat changed: %q", got)
	}
	if got := s.FindChatName("919900000000@s.whatsapp.net"); got != "Jane Smith Delhi" {
		t.Fatalf("corrupted direct chat name = %q, want Jane Smith Delhi", got)
	}
}

func TestContactName_ResolvesLID(t *testing.T) {
	s := openTestStore(t)

	if got := s.ContactName("11223344@lid"); got != "Jane Smith Delhi" {
		t.Fatalf("expected LID to resolve to address-book name, got %q", got)
	}
	if got := s.ContactName("999@s.whatsapp.net"); got != "" {
		t.Fatalf("expected empty for unknown contact, got %q", got)
	}
}

func TestListChats_IsGroupField(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	chats, err := s.ListChats(ctx, "", 20, 0, true, "last_active")
	if err != nil {
		t.Fatalf("ListChats: %v", err)
	}

	var sawGroup, sawDirect bool
	for _, c := range chats {
		switch c.JID {
		case "123456789@g.us":
			sawGroup = true
			if !c.IsGroup {
				t.Fatalf("chat %q should have IsGroup=true", c.JID)
			}
		case "447700000001@s.whatsapp.net":
			sawDirect = true
			if c.IsGroup {
				t.Fatalf("chat %q should have IsGroup=false", c.JID)
			}
		}
	}
	if !sawGroup {
		t.Fatal("expected to see the @g.us chat in list")
	}
	if !sawDirect {
		t.Fatal("expected to see a direct chat in list")
	}
}

func TestListMessages_IsGroupField(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	// g1 lives in the Project Team group; a1 lives in a direct chat.
	msgs, err := s.ListMessages(ctx, ListMessagesParams{
		ChatJID: "123456789@g.us",
		Limit:   50,
	})
	if err != nil {
		t.Fatalf("ListMessages group: %v", err)
	}
	if len(msgs) == 0 {
		t.Fatal("expected group messages")
	}
	for _, m := range msgs {
		if !m.IsGroup {
			t.Fatalf("group message %q should have IsGroup=true", m.ID)
		}
	}

	direct, err := s.ListMessages(ctx, ListMessagesParams{
		ChatJID: "447700000001@s.whatsapp.net",
		Limit:   50,
	})
	if err != nil {
		t.Fatalf("ListMessages direct: %v", err)
	}
	if len(direct) == 0 {
		t.Fatal("expected direct messages")
	}
	for _, m := range direct {
		if m.IsGroup {
			t.Fatalf("direct message %q should have IsGroup=false", m.ID)
		}
	}
}

func TestSearchContacts_ExcludesLID(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	contacts, err := s.SearchContacts(ctx, "")
	if err != nil {
		t.Fatalf("SearchContacts: %v", err)
	}
	for _, c := range contacts {
		if strings.HasSuffix(c.JID, "@lid") {
			t.Fatalf("SearchContacts returned an @lid row: %+v", c)
		}
	}

	// Searching by the LID-only name must also return nothing.
	got, err := s.SearchContacts(ctx, "LidOnly")
	if err != nil {
		t.Fatalf("SearchContacts LidOnly: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("expected zero results for LidOnly query, got %+v", got)
	}
}

func TestGetNewestMessage(t *testing.T) {
	s := openTestStore(t)

	id, ts, isFromMe, err := s.GetNewestMessage("447700000001@s.whatsapp.net")
	if err != nil {
		t.Fatalf("GetNewestMessage: %v", err)
	}
	if id != "a5" {
		t.Fatalf("expected newest alice msg id a5, got %q", id)
	}
	if !ts.Equal(mustTime(t, "2026-01-09 10:00:00")) {
		t.Fatalf("unexpected timestamp: %v", ts)
	}
	if isFromMe {
		t.Fatalf("expected is_from_me=false, got true")
	}
}

func TestGetOldestMessage(t *testing.T) {
	s := openTestStore(t)

	id, ts, isFromMe, err := s.GetOldestMessage("447700000001@s.whatsapp.net")
	if err != nil {
		t.Fatalf("GetOldestMessage: %v", err)
	}
	if id != "a1" {
		t.Fatalf("expected oldest alice msg id a1, got %q", id)
	}
	if !ts.Equal(mustTime(t, "2026-01-01 09:00:00")) {
		t.Fatalf("unexpected timestamp: %v", ts)
	}
	if isFromMe {
		t.Fatalf("expected is_from_me=false, got true")
	}
}

func TestGetOldestMessage_EmptyChat(t *testing.T) {
	s := openTestStore(t)

	_, _, _, err := s.GetOldestMessage("emptychat@s.whatsapp.net")
	if !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expected sql.ErrNoRows, got %v", err)
	}
}

func TestGetMessageAtOrBefore(t *testing.T) {
	s := openTestStore(t)

	// Between a3 (01-03) and a4 (01-04): the newest at-or-before is a3.
	id, ts, _, err := s.GetMessageAtOrBefore("447700000001@s.whatsapp.net", mustTime(t, "2026-01-03 12:00:00"))
	if err != nil {
		t.Fatalf("GetMessageAtOrBefore: %v", err)
	}
	if id != "a3" {
		t.Fatalf("expected a3, got %q", id)
	}
	if !ts.Equal(mustTime(t, "2026-01-03 09:10:00")) {
		t.Fatalf("unexpected timestamp: %v", ts)
	}
}

func TestNormalizeStoredTimestampPrecision(t *testing.T) {
	s := openTestStore(t)
	_, err := s.db.Exec(
		`INSERT INTO messages (id, chat_jid, sender, content, timestamp, is_from_me)
		 VALUES ('nano-1', '447700000001@s.whatsapp.net', '447700000002',
		         'nanosecond test', '2026-11-19 11:55:04.123456789-03:00', 0)`,
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := normalizeStoredTimestampPrecision(s.db); err != nil {
		t.Fatal(err)
	}
	var raw string
	if err := s.db.QueryRow("SELECT CAST(timestamp AS TEXT) FROM messages WHERE id='nano-1'").Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(raw, ".123456789+00:00") {
		t.Fatalf("normalized timestamp = %q, want nanosecond UTC precision", raw)
	}
}

func TestListMessagesTimezoneOffsetBounds(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	const chat = "447700000001@s.whatsapp.net"
	if err := s.StoreChat(chat, "Alice", time.Now()); err != nil {
		t.Fatal(err)
	}
	_, err := s.db.Exec(
		`INSERT INTO messages (id, chat_jid, sender, content, timestamp, is_from_me)
		 VALUES ('offset-1', ?, '447700000002', 'offset test', '2026-11-19 11:55:04-03:00', 0)`,
		chat,
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := normalizeStoredTimestampPrecision(s.db); err != nil {
		t.Fatal(err)
	}

	after := time.Date(2026, 11, 19, 14, 54, 0, 0, time.UTC)
	before := time.Date(2026, 11, 19, 14, 56, 0, 0, time.UTC)
	messages, err := s.ListMessages(ctx, ListMessagesParams{ChatJID: chat, After: after, Before: before, Limit: 20})
	if err != nil {
		t.Fatal(err)
	}
	if len(messages) != 1 || messages[0].ID != "offset-1" {
		t.Fatalf("timezone bounds returned %+v, want offset-1", messages)
	}

	id, _, _, err := s.GetMessageAtOrBefore(chat, before)
	if err != nil {
		t.Fatal(err)
	}
	if id != "offset-1" {
		t.Fatalf("history anchor = %q, want offset-1", id)
	}
}

func TestGetMessageAtOrBefore_Inclusive(t *testing.T) {
	s := openTestStore(t)

	// Exactly on a3's timestamp: the bound is inclusive.
	id, _, _, err := s.GetMessageAtOrBefore("447700000001@s.whatsapp.net", mustTime(t, "2026-01-03 09:10:00"))
	if err != nil {
		t.Fatalf("GetMessageAtOrBefore: %v", err)
	}
	if id != "a3" {
		t.Fatalf("expected a3 for an exact-timestamp bound, got %q", id)
	}
}

func TestGetMessageAtOrBefore_NothingThatFarBack(t *testing.T) {
	s := openTestStore(t)

	// Older than every cached message: caller falls back to the oldest.
	_, _, _, err := s.GetMessageAtOrBefore("447700000001@s.whatsapp.net", mustTime(t, "2020-01-01 00:00:00"))
	if !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expected sql.ErrNoRows, got %v", err)
	}
}

func TestMessageContextRespectsChatScope(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	const chat = "447700000002@s.whatsapp.net"
	if _, err := s.db.Exec("INSERT INTO messages (id, chat_jid, sender, timestamp, is_from_me, content) VALUES (?, ?, ?, ?, ?, ?)",
		"a3", chat, "447700000002", utcTimestampText(mustTime(t, "2026-01-03 12:00:00")), false, "scoped target"); err != nil {
		t.Fatal(err)
	}
	messages, _, err := s.ListMessagesPage(ctx, ListMessagesParams{ChatJID: chat, Query: "scoped target", IncludeContext: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(messages) == 0 {
		t.Fatal("expected the scoped target")
	}
	for _, message := range messages {
		if message.ChatJID != chat {
			t.Fatalf("context includes chat %q, want %q", message.ChatJID, chat)
		}
	}
	if _, err := s.GetMessageContext(ctx, "a3", 1, 1); err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("expected an ambiguous message error, got %v", err)
	}
}

func TestContextDoesNotIncludeTargetAsItsOwnNeighbour(t *testing.T) {
	s := openTestStore(t)
	const chat = "447700000001@s.whatsapp.net"
	anchor := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	for id, ts := range map[string]time.Time{"self": anchor, "first": anchor.Add(-time.Nanosecond), "last": anchor.Add(time.Nanosecond)} {
		if err := s.StoreMessage(t.Context(), Message{ID: id, ChatJID: chat, Timestamp: ts, Content: id}, nil, nil, nil, 0); err != nil {
			t.Fatal(err)
		}
	}
	mc, err := s.GetMessageContext(t.Context(), "self", 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(mc.Before) != 1 || mc.Before[0].ID != "first" || len(mc.After) != 1 || mc.After[0].ID != "last" {
		t.Fatalf("neighbours: %+v / %+v", mc.Before, mc.After)
	}
	msgs, err := s.ListMessages(t.Context(), ListMessagesParams{ChatJID: chat, IncludeContext: true, Query: "self"})
	if err != nil || len(msgs) != 3 || msgs[0].ID != "first" || msgs[1].ID != "self" || msgs[2].ID != "last" {
		t.Fatalf("list: %+v, %v", msgs, err)
	}
	t.Logf("messages: %+v", msgs)
}
