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
		if err := s.StoreMessage(ctx, Message{ID: id, ChatJID: chat, Sender: "447700000001", Content: "[event] " + id, Timestamp: now}, nil, nil, nil, 0); err != nil {
			t.Fatal(err)
		}
		if err := s.StoreCalendarEvent(ctx, id, chat, CalendarEvent{Name: id, StartTime: &start, EndTime: end}); err != nil {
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
