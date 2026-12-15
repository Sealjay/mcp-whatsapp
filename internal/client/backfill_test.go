package client

import (
	"context"
	"errors"
	"testing"
)

func TestBackfillGateSharedAcrossChats(t *testing.T) {
	for _, attempted := range []bool{false, true} {
		var g backfillGate
		entered, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
		go func() {
			defer close(done)
			_, _ = g.run(t.Context(), "A", 1, func(context.Context, string, int) (HistorySyncOutcome, error) {
				close(entered)
				<-release
				if attempted {
					return HistorySyncAttempted, errors.New("uncertain")
				}
				return HistorySyncRefused, errors.New("offline")
			})
		}()
		<-entered
		send := func(context.Context, string, int) (HistorySyncOutcome, error) { return HistorySyncRefused, nil }
		_, err := g.run(t.Context(), "B", 1, send)
		if !errors.Is(err, ErrBackfillCooldown) {
			t.Error("concurrent send not blocked")
		}
		close(release)
		<-done
		_, err = g.run(t.Context(), "B", 1, send)
		if errors.Is(err, ErrBackfillCooldown) != attempted {
			t.Fatalf("attempted=%v: %v", attempted, err)
		}
	}
}
