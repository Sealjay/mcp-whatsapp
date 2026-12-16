package store

import (
	"context"
	"testing"
	"time"
)

func TestIsRemovedMessage(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	const chat = "447700000123@s.whatsapp.net"
	now := time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC)
	if err := s.StoreChat(chat, "Shop", now); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"kept", "revoked", "hidden"} {
		if err := s.StoreMessage(ctx, Message{ID: id, ChatJID: chat, Sender: "447700000123", Content: id, Timestamp: now}, nil, nil, nil, 0); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.ApplyRevoke(ctx, chat, "revoked", Author{Senders: []string{"447700000123"}}, now); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"hidden", "never-cached"} {
		if _, err := s.MarkDeletedForMe(ctx, chat, id, now); err != nil {
			t.Fatal(err)
		}
	}
	for id, want := range map[string]bool{"kept": false, "unknown": false, "revoked": true, "hidden": true, "never-cached": true} {
		got, err := s.IsRemovedMessage(ctx, chat, id)
		if err != nil || got != want {
			t.Errorf("IsRemovedMessage(%s) = %v, %v; want %v", id, got, err, want)
		}
	}
}
