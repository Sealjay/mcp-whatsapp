package store

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"testing"
	"time"
)

func TestListCalendarEvents(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	const alice, team = "447700000001@s.whatsapp.net", "event-team@g.us"
	now := time.Date(2030, 1, 10, 12, 0, 0, 0, time.UTC)
	for _, chat := range []string{alice, team} {
		if err := s.StoreChat(chat, chat, now); err != nil {
			t.Fatal(err)
		}
	}
	add := func(id, chat string, start time.Time, end *time.Time) {
		t.Helper()
		if err := s.StoreMessage(ctx, Message{ID: id, ChatJID: chat, Sender: "447700000001", Content: "[event] " + id, Timestamp: now, Event: &CalendarEvent{Name: id, StartTime: &start, EndTime: end}}, nil, nil, nil, 0); err != nil {
			t.Fatal(err)
		}
	}
	inAnHour := now.Add(time.Hour)
	add("later", team, now.Add(72*time.Hour), nil)
	add("soon", alice, now.Add(2*time.Hour), nil)
	add("running", team, now.Add(-time.Hour), &inAnHour)
	add("past", team, now.Add(-48*time.Hour), nil)
	add("revoked", team, now.Add(3*time.Hour), nil)
	add("hidden", team, now.Add(4*time.Hour), nil)
	if ok, err := s.ApplyRevoke(ctx, team, "revoked", Author{Senders: []string{"447700000001"}}, now); err != nil || !ok {
		t.Fatalf("ApplyRevoke = %v, %v", ok, err)
	}
	if _, err := s.MarkDeletedForMe(ctx, team, "hidden", now); err != nil {
		t.Fatal(err)
	}

	for name, tc := range map[string]struct {
		params ListCalendarEventsParams
		want   []string
	}{
		"all":      {ListCalendarEventsParams{}, []string{"past", "running", "soon", "later"}},
		"upcoming": {ListCalendarEventsParams{After: now}, []string{"running", "soon", "later"}},
		"window":   {ListCalendarEventsParams{After: now, Before: now.Add(24 * time.Hour)}, []string{"running", "soon"}},
		"chat":     {ListCalendarEventsParams{ChatJID: alice}, []string{"soon"}},
		"limit":    {ListCalendarEventsParams{Limit: 1}, []string{"past"}},
		"none":     {ListCalendarEventsParams{ChatJID: "nobody@g.us"}, []string{}},
	} {
		t.Run(name, func(t *testing.T) {
			listed, err := s.ListCalendarEvents(ctx, tc.params)
			if err != nil {
				t.Fatal(err)
			}
			got := []string{}
			for _, event := range listed {
				got = append(got, event.MessageID)
			}
			if listed == nil || !slices.Equal(got, tc.want) {
				t.Errorf("listed %v, want %v", got, tc.want)
			}
		})
	}
}

func TestCalendarEventAliasesAndAtomicUpsert(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	pn, lid := "447700000002@s.whatsapp.net", "99887766@lid"
	at := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, chat := range []string{pn, lid, "other@g.us"} {
		if err := s.StoreChat(chat, chat, at); err != nil {
			t.Fatal(err)
		}
		for _, id := range []string{"a", "b"} {
			m := Message{ID: id, ChatJID: chat, Sender: "sender", Content: "[event] Original", Timestamp: at, Event: &CalendarEvent{Name: "Original", StartTime: &at}}
			if err := s.StoreMessage(ctx, m, nil, nil, nil, 0); err != nil {
				t.Fatal(err)
			}
		}
	}
	got, err := s.ListCalendarEvents(ctx, ListCalendarEventsParams{ChatJID: pn, Limit: 2})
	if err != nil || len(got) != 2 || got[0].MessageID == got[1].MessageID {
		t.Fatalf("dedup before limit: %+v, %v", got, err)
	}
	author := Author{Senders: []string{"sender"}}
	if ok, err := s.ApplyCalendarEventEdit(ctx, pn, "a", author, "[event cancelled] Original", CalendarEvent{Name: "Original", StartTime: &at, Cancelled: true}, at); err != nil || !ok {
		t.Fatalf("edit: %v, %v", ok, err)
	}
	if ok, err := s.ApplyRevoke(ctx, pn, "b", author, at); err != nil || !ok {
		t.Fatalf("revoke: %v, %v", ok, err)
	}
	got, err = s.ListCalendarEvents(ctx, ListCalendarEventsParams{ChatJID: lid})
	if err != nil || len(got) != 1 || !got[0].Cancelled {
		t.Fatalf("aliases: %+v, %v", got, err)
	}
	got, err = s.ListCalendarEvents(ctx, ListCalendarEventsParams{ChatJID: "other@g.us"})
	if err != nil || len(got) != 2 || got[0].Cancelled {
		t.Fatalf("other chat: %+v, %v", got, err)
	}
	if err := s.StoreMessage(ctx, Message{ID: "plain", ChatJID: pn, Sender: "sender", Content: "plain", Timestamp: at}, nil, nil, nil, 0); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.ApplyCalendarEventEdit(ctx, pn, "plain", author, "event", CalendarEvent{Name: "forged", StartTime: &at}, at); err != nil || ok {
		t.Fatalf("edit non-event: %v, %v", ok, err)
	}
}

func TestCalendarEventMarshalFailureDoesNotStoreMessage(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	bad := time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)
	err := s.StoreMessage(ctx, Message{ID: "bad-event", ChatJID: "447700000002@s.whatsapp.net", Content: "[event] Bad", Timestamp: time.Now(), Event: &CalendarEvent{Name: "Bad", StartTime: &bad}}, nil, nil, nil, 0)
	if err == nil {
		t.Fatal("expected marshal error")
	}
	var count int
	if err := s.db.QueryRowContext(ctx, "SELECT count(*) FROM messages WHERE id = ?", "bad-event").Scan(&count); err != nil || count != 0 {
		t.Fatalf("count = %d, error = %v", count, err)
	}
}

func TestCalendarEventAliasRedelivery(t *testing.T) {
	s := openTestStore(t)
	ctx := t.Context()
	const pn, lid = "447700000002@s.whatsapp.net", "99887766@lid"
	start := time.Date(2035, 6, 1, 18, 0, 0, 0, time.UTC)
	newStart := start.Add(2 * time.Hour)
	put := func(chat, id string, at time.Time) {
		t.Helper()
		if err := s.StoreChat(chat, "Fixture", start); err != nil {
			t.Fatal(err)
		}
		m := Message{ID: id, ChatJID: chat, Sender: "447700000002", Content: "[event] Dinner", Timestamp: start, Event: &CalendarEvent{Name: "Dinner", StartTime: &at}}
		if err := s.StoreMessage(ctx, m, nil, nil, nil, 0); err != nil {
			t.Fatal(err)
		}
	}
	put(lid, "dinner", start)
	author := Author{Senders: []string{"447700000002"}}
	if ok, err := s.ApplyCalendarEventEdit(ctx, lid, "dinner", author, "[event] Updated", CalendarEvent{Name: "Updated", StartTime: &start}, start); err != nil || !ok {
		t.Fatalf("update before same-second cancellation: %v, %v", ok, err)
	}
	edited := CalendarEvent{Name: "Dinner", StartTime: &newStart, Cancelled: true}
	if ok, err := s.ApplyCalendarEventEdit(ctx, lid, "dinner", author, "[event cancelled] Dinner", edited, start); err != nil || !ok {
		t.Fatalf("cancel: %v, %v", ok, err)
	}
	put(pn, "dinner", start)
	if ok, err := s.ApplyCalendarEventEdit(ctx, pn, "dinner", author, "[event] Stale", CalendarEvent{Name: "Stale", StartTime: &start}, start); err != nil || ok {
		t.Fatalf("replay of an older alias version: %v, %v", ok, err)
	}
	if got, err := s.ListCalendarEvents(ctx, ListCalendarEventsParams{}); err != nil || len(got) != 1 || !got[0].Cancelled || !got[0].StartTime.Equal(newStart) {
		t.Fatalf("cancelled alias: %+v, %v", got, err)
	}
	put(pn, "lunch", start.Add(time.Hour))
	if got, err := s.ListCalendarEvents(ctx, ListCalendarEventsParams{ChatJID: pn, Before: newStart, Limit: 1}); err != nil || len(got) != 1 || got[0].MessageID != "lunch" {
		t.Fatalf("window and limit: %+v, %v", got, err)
	}
	// Revoke a row before its alias copy arrives.
	put(lid, "revoked", start)
	if ok, err := s.ApplyRevoke(ctx, lid, "revoked", author, start); err != nil || !ok {
		t.Fatalf("revoke: %v, %v", ok, err)
	}
	put(pn, "revoked", start)
	if got, err := s.ListCalendarEvents(ctx, ListCalendarEventsParams{ChatJID: lid, Limit: 1}); err != nil || len(got) != 1 || got[0].MessageID != "lunch" {
		t.Fatalf("revoked alias: %+v, %v", got, err)
	}
}

func TestPendingCalendarEventEditBoundsAndPollIsolation(t *testing.T) {
	s := openTestStore(t)
	ctx := t.Context()
	const owner, other = "447700000001@s.whatsapp.net", "447700000002@s.whatsapp.net"
	const chat, lid = "447700000002@s.whatsapp.net", "99887766@lid"
	at := time.Now()
	if _, _, err := s.QueuePendingPollVote(ctx, PendingPollVote{
		OwnerJID: owner, ChatJID: lid, SenderJID: lid, MessageID: "edit-0000", Timestamp: at, Payload: []byte{1},
	}); err != nil {
		t.Fatal(err)
	}
	edit := PendingCalendarEventEdit{OwnerJID: other, ChatJID: lid, SenderJID: lid, MessageID: "same-id", Timestamp: at, Payload: []byte{2}}
	if _, err := s.QueueCalendarEventEdit(ctx, edit); err != nil {
		t.Fatal(err)
	}
	edit.OwnerJID = owner
	for i := range 1001 {
		edit.MessageID = fmt.Sprintf("edit-%04d", i)
		evicted, err := s.QueueCalendarEventEdit(ctx, edit)
		if err != nil || evicted != int64(i/1000) {
			t.Fatalf("eviction %d: %d, %v", i, evicted, err)
		}
	}
	if got, err := s.PendingCalendarEventEdits(ctx, owner, chat); err != nil || len(got) != 1000 || got[0].MessageID != "edit-0001" {
		t.Fatalf("owner inbox: %d edits, %v", len(got), err)
	}
	if got, err := s.PendingCalendarEventEdits(ctx, other, chat); err != nil || len(got) != 1 || got[0].MessageID != "same-id" {
		t.Fatalf("other owner's inbox: %d edits, %v", len(got), err)
	}
	if got, err := s.PendingPollVotes(ctx, owner, []string{chat}); err != nil || len(got) != 1 || got[0].MessageID != "edit-0000" {
		t.Fatalf("poll inbox: %d votes, %v", len(got), err)
	}
}

func TestMigrateSchema_AddsEventColumn(t *testing.T) {
	db, err := sql.Open("sqlite3", fmt.Sprintf("file:event_migrate_%d?mode=memory&cache=shared", migrationDBCounter.Add(1)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema + `ALTER TABLE messages DROP COLUMN event_json;`); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := migrateSchema(db); err != nil {
			t.Fatalf("migrateSchema: %v", err)
		}
	}
	if !columnExists(t, db, "messages", "event_json") {
		t.Error("event_json was not added")
	}
}
