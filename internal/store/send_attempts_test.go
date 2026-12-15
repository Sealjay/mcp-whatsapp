package store

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"sync"
	"testing"
)

func TestReserveSendAttemptSerializesKeysAndPersistsOutcome(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	a, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	b, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	const owner = "447700000010@s.whatsapp.net"
	if err := a.CheckAccount(ctx, owner, true, false); err != nil {
		t.Fatal(err)
	}
	key := sha256.Sum256([]byte("same-key"))
	fingerprint := sha256.Sum256([]byte("same-request"))
	stores := []*Store{a, b}
	const callers = 12
	type result struct {
		attempt SendAttempt
		created bool
		err     error
	}
	results := make(chan result, callers)
	var wg sync.WaitGroup
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			attempt, created, err := stores[i%len(stores)].ReserveSendAttempt(ctx, owner, key, fingerprint, fmt.Sprintf("WA-ID-%d", i), 1)
			results <- result{attempt: attempt, created: created, err: err}
		}(i)
	}
	wg.Wait()
	close(results)
	winners := 0
	messageID := ""
	for result := range results {
		if result.err != nil {
			t.Fatalf("reserve: %v", result.err)
		}
		if result.created {
			winners++
		}
		if result.attempt.MessageID == "" {
			t.Fatal("reservation has no WhatsApp message ID")
		}
		if messageID == "" {
			messageID = result.attempt.MessageID
		} else if result.attempt.MessageID != messageID {
			t.Fatalf("concurrent caller saw ID %q, want %q", result.attempt.MessageID, messageID)
		}
	}
	if winners != 1 {
		t.Fatalf("got %d reservation winners, want one", winners)
	}
	changed := sha256.Sum256([]byte("changed-request"))
	if _, _, err := a.ReserveSendAttempt(ctx, owner, key, changed, "WA-ID-OTHER", 1); !errors.Is(err, ErrSendAttemptConflict) {
		t.Fatalf("changed fingerprint: %v", err)
	}
	otherKey := sha256.Sum256([]byte("other-key"))
	if _, _, err := b.ReserveSendAttempt(ctx, owner, otherKey, fingerprint, "WA-ID-OTHER", 1); !errors.Is(err, ErrSendAttemptCapacity) {
		t.Fatalf("capacity: %v", err)
	}
	if err := a.FinishSendAttempt(ctx, owner, key, "confirmed", "WA-CONFIRMED"); err != nil {
		t.Fatal(err)
	}
	attempt, created, err := b.ReserveSendAttempt(ctx, owner, key, fingerprint, "WA-ID-REPLAY", 1)
	if err != nil || created || attempt.Status != "confirmed" || attempt.MessageID != "WA-CONFIRMED" {
		t.Fatalf("replay at capacity: attempt=%+v created=%t err=%v", attempt, created, err)
	}
}

func TestReserveSendAttemptDifferentKeysCompeteForLastSlot(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	a, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	b, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	const owner = "447700000010@s.whatsapp.net"
	if err := a.CheckAccount(ctx, owner, true, false); err != nil {
		t.Fatal(err)
	}
	fingerprint := sha256.Sum256([]byte("request"))
	keys := [2][32]byte{sha256.Sum256([]byte("key-a")), sha256.Sum256([]byte("key-b"))}
	stores := []*Store{a, b}
	type result struct {
		created bool
		err     error
	}
	results := make(chan result, 2)
	var wg sync.WaitGroup
	for i := range keys {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, created, err := stores[i].ReserveSendAttempt(ctx, owner, keys[i], fingerprint, fmt.Sprintf("WA-ID-%d", i), 1)
			results <- result{created: created, err: err}
		}(i)
	}
	wg.Wait()
	close(results)
	winners, full := 0, 0
	for result := range results {
		if result.created {
			winners++
		}
		if errors.Is(result.err, ErrSendAttemptCapacity) {
			full++
		} else if result.err != nil {
			t.Fatalf("reserve: %v", result.err)
		}
	}
	if winners != 1 || full != 1 {
		t.Fatalf("last slot results: winners=%d capacity refusals=%d", winners, full)
	}
}
