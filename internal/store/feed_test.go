package store

import (
	"context"
	"testing"
	"time"
)

func TestFeedReturnsArrivalOrderAfterAPosition(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	const a, b = "15550000001@s.whatsapp.net", "15550000002@s.whatsapp.net"
	add := func(id, chat, body string, at time.Time) {
		t.Helper()
		if err := s.StoreChat(chat, "n", at); err != nil {
			t.Fatal(err)
		}
		if err := s.StoreMessage(ctx, Message{ID: id, ChatJID: chat, Sender: "15550000001", Content: body, Timestamp: at}, nil, nil, nil, 0); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now()
	add("1", a, "first", now)
	_, end, err := s.Feed(ctx, -1, 10, nil)
	if err != nil {
		t.Fatal(err)
	}
	// An older timestamp that arrives later is still delivered.
	add("2", b, "late", now.Add(-time.Hour))
	add("3", a, "third", now)
	got, next, err := s.Feed(ctx, end, 10, nil)
	if err != nil || len(got) != 2 || got[0].ID != "2" || got[1].ID != "3" || next != got[1].Seq {
		t.Fatalf("got %+v next=%d err=%v", got, next, err)
	}
	only, _, err := s.Feed(ctx, end, 10, []string{a})
	if err != nil || len(only) != 1 || only[0].ID != "3" {
		t.Fatalf("allowlist: %+v %v", only, err)
	}
}
