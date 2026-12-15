package main

import (
	"context"
	"errors"
	"net/http"
	"runtime"
	"strings"

	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	wmstore "go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"

	"github.com/sealjay/mcp-whatsapp/internal/client"
)

type realPairingSession struct {
	wa *whatsmeow.Client
}

func (s *realPairingSession) QRChannel(ctx context.Context) (<-chan whatsmeow.QRChannelItem, error) {
	return s.wa.GetQRChannel(ctx)
}

func (s *realPairingSession) Connect(ctx context.Context, _ client.ConnectOpts) error {
	return s.wa.ConnectContext(ctx)
}

func (s *realPairingSession) PairPhone(context.Context, string) (string, error) {
	return "", errors.New("unused")
}

func (s *realPairingSession) Disconnect() {
	s.wa.Disconnect()
}

type failingDialTransport struct{}

func (failingDialTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("fixture dial failure before QR")
}

func countPairingQRReaders() int {
	buf := make([]byte, 1<<20)
	n := runtime.Stack(buf, true)
	return strings.Count(string(buf[:n]), "sdkCandidate).consumePairEvents(")
}

func TestProductionDriverFailedDialCancelsQRReader(t *testing.T) {
	before := countPairingQRReaders()
	var sessions []*realPairingSession
	newCandidate := func() *sdkCandidate {
		session := &realPairingSession{wa: whatsmeow.NewClient(&wmstore.Device{}, waLog.Noop)}
		session.wa.SetPreLoginHTTPClient(&http.Client{Transport: failingDialTransport{}})
		sessions = append(sessions, session)
		return &sdkCandidate{pairingSession: session, ownerError: func() error { return nil }}
	}
	t.Cleanup(func() {
		for _, session := range sessions {
			session.wa.DangerousInternals().DispatchEvent(&events.Disconnected{})
		}
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	for i := 0; i < 3; i++ {
		attempt, cancelAttempt := context.WithCancel(ctx)
		candidate := newCandidate()
		err := candidate.Start(attempt, func(string) {}, func() {}, func(error) {})
		cancelAttempt()
		candidate.Disconnect()
		if err == nil || !strings.Contains(err.Error(), "fixture dial failure") {
			t.Fatalf("Connect error = %v, want the fixture socket failure", err)
		}
	}

	cancel()
	deadline := time.Now().Add(time.Second)
	for countPairingQRReaders() > before && time.Now().Before(deadline) {
		runtime.Gosched()
	}
	if retained := countPairingQRReaders() - before; retained > 0 {
		t.Fatalf("failed pairing retained %d QR-reader goroutines", retained)
	}
}

// The SDK closes its QR channel before disconnecting on timeout. Its delayed
// cleanup must only touch that socket, never a replacement; on a successful
// handoff the SDK (not Connect) performs the reconnect.
func TestSDKCandidateHandlesTerminalEvents(t *testing.T) {
	for _, event := range []string{"success", whatsmeow.QRChannelTimeout.Event, "error"} {
		t.Run(event, func(t *testing.T) {
			s := &eventSocket{}
			c := sdkCandidate{pairingSession: s, ownerError: func() error { return nil }}
			ch := make(chan whatsmeow.QRChannelItem, 2)
			ch <- whatsmeow.QRChannelItem{Event: "code", Code: "fixture"}
			ch <- whatsmeow.QRChannelItem{Event: event}
			close(ch)
			var qr string
			var paired, expired bool
			c.consumePairEvents(t.Context(), ch, func(code string) { qr = code }, func() { paired = true }, func(error) { expired = true })
			if qr != "fixture" || paired != (event == "success") || paired == expired || s.disconnected != (event == "error") {
				t.Fatalf("terminal %q: QR=%q paired=%v expired=%v disconnected=%v", event, qr, paired, expired, s.disconnected)
			}
			if paired {
				if err := (&productionDriver{}).Connect(t.Context(), true, nil); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

type eventSocket struct {
	pairingSession
	disconnected bool
}

func (s *eventSocket) Disconnect() { s.disconnected = true }
