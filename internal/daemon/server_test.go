package daemon

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// fakePairDriver lets us drive the Server state machine without a real
// whatsmeow client. Methods are called by Server; channels let the test
// simulate events.
type fakePairDriver struct {
	loggedIn bool
	logoutFn func(context.Context) error
	startErr error

	qrCh   chan string
	pairCh chan struct{}
	expCh  chan struct{}
	outCh  chan struct{}

	starts   atomic.Int32 // StartPairing calls
	connects atomic.Int32 // Connect calls
	qrSeen   atomic.Bool  // the current session emitted a QR (socket ready)
}

func newFakePairDriver(initiallyLoggedIn bool) *fakePairDriver {
	return &fakePairDriver{
		loggedIn: initiallyLoggedIn,
		qrCh:     make(chan string, 4),
		pairCh:   make(chan struct{}, 1),
		expCh:    make(chan struct{}, 1),
		outCh:    make(chan struct{}, 1),
	}
}

func (f *fakePairDriver) IsLoggedIn() bool { return f.loggedIn }

func (f *fakePairDriver) Start(ctx context.Context, onQR func(string), onSuccess func(), onExpired func(error)) error {
	f.starts.Add(1)
	f.qrSeen.Store(false)
	if f.startErr != nil {
		return f.startErr
	}
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case code := <-f.qrCh:
				f.qrSeen.Store(true)
				onQR(code)
			case <-f.pairCh:
				f.loggedIn = true
				onSuccess()
				return
			case <-f.expCh:
				f.qrSeen.Store(false)
				onExpired(nil)
				return
			}
		}
	}()
	return nil
}

func (f *fakePairDriver) Connect(ctx context.Context, _ bool, onLoggedOut func()) error {
	f.connects.Add(1)
	go func() {
		select {
		case <-ctx.Done():
			return
		case <-f.outCh:
			f.loggedIn = false
			onLoggedOut()
		}
	}()
	return nil
}

func (f *fakePairDriver) Logout(ctx context.Context) error {
	if f.logoutFn != nil {
		return f.logoutFn(ctx)
	}
	f.loggedIn = false
	return nil
}

func (f *fakePairDriver) Disconnect() {}

func waitFor(t *testing.T, pred func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if pred() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for: %s", msg)
}

// newTestServer constructs a Server wired to a fake driver, binding to an
// OS-assigned loopback port so tests can run in parallel without port
// collisions.
func newTestServer(t *testing.T, drv Driver) *Server {
	t.Helper()
	s, err := New(Config{
		Addr:   "127.0.0.1:0",
		Driver: drv,
	})
	if err != nil {
		t.Fatalf("daemon.New: %v", err)
	}
	return s
}

func TestServer_UnpairedStartThenPairSuccess(t *testing.T) {
	drv := newFakePairDriver(false)
	s := newTestServer(t, drv)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	go func() { _ = s.Run(ctx) }()
	waitFor(t, func() bool { return !s.Cache().Paired() && s.Cache().QR() == "" }, "initial unpaired state")

	drv.qrCh <- "qrcode-1"
	waitFor(t, func() bool { return s.Cache().QR() == "qrcode-1" }, "QR propagated to cache")

	drv.pairCh <- struct{}{}
	waitFor(t, func() bool { return s.Cache().Paired() }, "paired flag flipped")
}

func TestServer_PairedStartThenLoggedOut(t *testing.T) {
	drv := newFakePairDriver(true)
	s := newTestServer(t, drv)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = s.Run(ctx) }()

	waitFor(t, func() bool { return s.Cache().Paired() }, "started paired")

	// Give the Connect goroutine time to install its outCh handler before
	// we fire the logout event. Without this, the send races with goroutine
	// scheduling and the handler may not be listening yet.
	time.Sleep(50 * time.Millisecond)

	drv.outCh <- struct{}{}
	waitFor(t, func() bool { return !s.Cache().Paired() }, "LoggedOut flipped cache to unpaired")
}

func TestServer_AuthTokenGatesMCPAndPair(t *testing.T) {
	drv := newFakePairDriver(true)
	s, err := New(Config{
		Addr:      "127.0.0.1:0",
		Driver:    drv,
		AuthToken: "secret123",
	})
	if err != nil {
		t.Fatalf("daemon.New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = s.Run(ctx) }()
	<-s.listenerOK
	base := "http://" + s.BoundAddr()

	// /mcp without Authorization -> 401.
	resp, err := http.Get(base + "/mcp")
	if err != nil {
		t.Fatalf("GET /mcp: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("want 401 without token on /mcp, got %d", resp.StatusCode)
	}

	// /pair without Authorization -> 401.
	resp, err = http.Get(base + "/pair")
	if err != nil {
		t.Fatalf("GET /pair: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("want 401 without token on /pair, got %d", resp.StatusCode)
	}

	// /pair with the right bearer token -> 200 (the Run goroutine marks the
	// cache paired synchronously because IsLoggedIn starts true).
	waitFor(t, func() bool { return s.Cache().Paired() }, "initial paired flag set")
	req, _ := http.NewRequest(http.MethodGet, base+"/pair", nil)
	req.Header.Set("Authorization", "Bearer secret123")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("authorised GET /pair: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("want 200 with correct bearer, got %d", resp.StatusCode)
	}

	// /pair with the wrong bearer token -> 401.
	req, _ = http.NewRequest(http.MethodGet, base+"/pair", nil)
	req.Header.Set("Authorization", "Bearer not-the-token")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("wrong-bearer GET /pair: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("want 401 with wrong bearer, got %d", resp.StatusCode)
	}
}

func TestServer_LogoutErrorFromReset(t *testing.T) {
	drv := newFakePairDriver(true)
	drv.logoutFn = func(context.Context) error { return errors.New("nope") }
	s := newTestServer(t, drv)
	if err := s.cfg.Driver.Logout(context.Background()); err == nil {
		t.Fatal("expected logout error to surface")
	}
}

func TestRequestLimitMiddlewareRejectsOversizedBody(t *testing.T) {
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	h := requestLimitMiddleware(next)

	req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(make([]byte, maxRequestBodyBytes+1)))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413", rec.Code)
	}
}

func TestOriginMiddlewareRejectsCrossOriginRequest(t *testing.T) {
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	h := authorityMiddleware(next, "", "8765", "")

	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8765/mcp", nil)
	req.Host = "127.0.0.1:8765"
	req.Header.Set("Origin", "http://evil.example")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", rec.Code)
	}
}

func TestOriginMiddlewareAllowsMatchingOrigin(t *testing.T) {
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	h := authorityMiddleware(next, "", "8765", "")

	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8765/mcp", nil)
	req.Host = "127.0.0.1:8765"
	req.Header.Set("Origin", "http://127.0.0.1:8765")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204", rec.Code)
	}
}

func TestAuthorityMiddleware(t *testing.T) {
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	handler := authorityMiddleware(next, "192.0.2.8", "8765", "public.example:443")
	for _, test := range []struct {
		name    string
		host    string
		origins []string
		want    int
	}{
		{"native loopback", "127.0.0.1:8765", nil, http.StatusNoContent},
		{"IPv6 loopback", "[::1]:8765", []string{"http://[::1]:8765"}, http.StatusNoContent},
		{"browser proxy", "localhost:8765", []string{"https://public.example"}, http.StatusNoContent},
		{"explicit bind", "192.0.2.8:8765", nil, http.StatusNoContent},
		{"unrecognised host", "unrecognised.example:8765", nil, http.StatusForbidden},
		{"different port", "localhost:8766", nil, http.StatusForbidden},
		{"wrong browser scheme", "localhost:8765", []string{"http://public.example"}, http.StatusForbidden},
		{"duplicate origin", "localhost:8765", []string{"http://localhost:8765", "http://localhost:8765"}, http.StatusForbidden},
		{"empty origin", "localhost:8765", []string{""}, http.StatusForbidden},
		{"origin with path", "localhost:8765", []string{"http://localhost:8765/path"}, http.StatusForbidden},
	} {
		t.Run(test.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/pair", nil)
			req.Host = test.host
			for _, origin := range test.origins {
				req.Header.Add("Origin", origin)
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != test.want {
				t.Fatalf("status = %d, want %d", rec.Code, test.want)
			}
		})
	}
}

type deadlineRecorder struct {
	*httptest.ResponseRecorder
	deadline time.Time
}

func (r *deadlineRecorder) SetWriteDeadline(deadline time.Time) error {
	r.deadline = deadline
	return nil
}

func TestMCPDeadlineMiddleware(t *testing.T) {
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	for _, test := range []struct {
		method, path string
		extended     bool
	}{
		{http.MethodPost, "/mcp", true},
		{http.MethodGet, "/mcp", false},
		{http.MethodPost, "/pair/reset", false},
	} {
		rec := &deadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
		start := time.Now()
		mux := http.NewServeMux()
		mountMCP(mux, next)
		mux.Handle("/pair/reset", next)
		mux.ServeHTTP(rec, httptest.NewRequest(test.method, test.path, nil))
		if rec.Code != http.StatusNoContent {
			t.Fatalf("%s %s status = %d", test.method, test.path, rec.Code)
		}
		if test.extended && rec.deadline.Before(start.Add(mcpWriteTimeout)) {
			t.Fatalf("%s %s deadline = %v", test.method, test.path, rec.deadline)
		}
		if !test.extended && !rec.deadline.IsZero() {
			t.Fatalf("%s %s got an extended deadline", test.method, test.path)
		}
	}
}

func TestAllowlistDisablesPairing(t *testing.T) {
	unpaired := newFakePairDriver(false)
	s, err := New(Config{Addr: "127.0.0.1:0", Driver: unpaired, DisablePairing: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Run(context.Background()); err == nil || unpaired.starts.Load() != 0 {
		t.Fatalf("unpaired startup: %v", err)
	}
	paired := newFakePairDriver(true)
	s, err = New(Config{Addr: "127.0.0.1:0", Driver: paired, DisablePairing: true})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	s.mountPairing(mux)
	for _, path := range []string{"/pair", "/pair/qr.png", "/pair/code", "/pair/logout"} {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		if w.Code != http.StatusNotFound {
			t.Fatalf("%s: status %d", path, w.Code)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := s.bootDriver(ctx); err != nil {
		t.Fatal(err)
	}
	s.onLoggedOut()()
	if paired.starts.Load() != 0 {
		t.Fatal("pairing restarted")
	}
}

func (f *fakePairDriver) IsConnected() bool { return false }
func (f *fakePairDriver) PairPhone(context.Context, string) (string, error) {
	return "", errors.New("phone pairing not supported")
}

func (f *fakePairDriver) NewCandidate(context.Context) (Candidate, error) { return f, nil }
func (f *fakePairDriver) Accept(context.Context) error                    { return nil }
