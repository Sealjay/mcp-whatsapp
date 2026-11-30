package store

import (
	"context"
	"errors"
	"testing"
)

func TestCheckAccountLegacyAdoptionAndReopen(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("INSERT INTO chats (jid) VALUES (?)", "100@s.whatsapp.net"); err != nil {
		t.Fatal(err)
	}
	const owner = "101@s.whatsapp.net"
	for _, session := range []string{"", owner} {
		if err := s.CheckAccount(ctx, session, true, false); err == nil {
			t.Fatal("populated archive opened without adoption")
		}
	}
	if err := s.CheckAccount(ctx, owner, true, true); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.CheckAccount(ctx, owner, true, false); err != nil {
		t.Fatalf("same-account re-pair: %v", err)
	}
	if err := s.CheckAccount(ctx, "102@s.whatsapp.net", true, true); !errors.Is(err, ErrStoreOwnerMismatch) {
		t.Fatalf("changing the recorded owner: got %v", err)
	}
}
