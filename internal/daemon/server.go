package daemon

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	maxRequestBodyBytes = 1 << 20
	requestTimeout      = 30 * time.Second
	mcpWriteTimeout     = 6*time.Minute + 30*time.Second
)

// pairDriver is the minimal surface the Server needs from the underlying
// WhatsApp client. Production wiring (cmd/whatsapp-mcp/production_driver.go)
// satisfies this via *client.Client. Tests substitute a fake.
type pairDriver interface {
	IsLoggedIn() bool
	// StartPairing begins an unpaired session. onQR is invoked every time
	// whatsmeow emits a new pairing code. onSuccess is invoked once
	// pairing succeeds. onExpired is invoked if the session ends without
	// pairing (WhatsApp closes an unused session once its QR codes run out,
	// or the socket dropped); a new StartPairing call is needed after it.
	StartPairing(ctx context.Context, onQR func(code string), onSuccess func(), onExpired func()) error
	// Connect attaches event handlers (including LoggedOut) on an already-
	// paired session. onLoggedOut fires when the remote device revokes the
	// session.
	Connect(ctx context.Context, onLoggedOut func()) error
	Logout(ctx context.Context) error
	Disconnect()
}

// Config configures a daemon Server. Addr may be "host:port" or "host:0"
// (the latter only for tests). MCPMount, if non-nil, is called once the
// mux is being built so the caller can attach additional handlers (in
// practice, the /mcp Streamable HTTP handler from internal/mcp).
//
// AuthToken, if non-empty, gates /mcp and /pair/* behind the HTTP header
// `Authorization: Bearer <token>`. Loopback-bound operation passes an
// empty token and leaves these routes unauthenticated.
type Config struct {
	Addr      string
	Driver    pairDriver
	MCPMount  func(mux *http.ServeMux)
	AuthToken string
	// PublicOrigin is an optional HTTPS browser origin for bearer-authenticated proxies.
	PublicOrigin   string
	DisablePairing bool
}

// Server is the long-lived daemon process. Safe for a single Run call.
type Server struct {
	cfg   Config
	cache *PairCache
	flow  *pairFlow

	mu         sync.Mutex
	httpServer *http.Server
	boundAddr  string
	listenerOK chan struct{} // closed once the listener is bound (tests use this)
}

// New constructs a Server but does not start any goroutines yet.
func New(cfg Config) (*Server, error) {
	if cfg.Addr == "" {
		return nil, errors.New("daemon.New: Addr required")
	}
	if cfg.Driver == nil {
		return nil, errors.New("daemon.New: Driver required")
	}
	if cfg.PublicOrigin != "" {
		scheme, authority := originAuthority(cfg.PublicOrigin)
		if cfg.AuthToken == "" || scheme != "https" || authority == "" {
			return nil, errors.New("WHATSAPP_MCP_PUBLIC_ORIGIN requires bearer authentication and a single HTTPS origin")
		}
		cfg.PublicOrigin = authority
	}
	cache := NewPairCache()
	return &Server{
		cfg:        cfg,
		cache:      cache,
		flow:       newPairFlow(cfg.Driver, cache),
		listenerOK: make(chan struct{}),
	}, nil
}

// Cache exposes the pair cache so the MCP server can answer pairing_status
// (and for tests). The daemon owns the cache, so callers must construct the
// daemon before wiring the cache into the MCP server.
func (s *Server) Cache() *PairCache { return s.cache }

// SetMCPMount installs the MCP HTTP mount after construction. The daemon owns
// the pair cache, so serve.go builds the daemon first, hands its cache to the
// MCP server, then mounts the MCP handler here. cfg.MCPMount is read in Run,
// so setting it any time before Run takes effect.
func (s *Server) SetMCPMount(fn func(mux *http.ServeMux)) { s.cfg.MCPMount = fn }

// BoundAddr returns the address the HTTP listener actually bound to, useful
// when Addr was "host:0". Only valid after <-s.listenerOK fires.
func (s *Server) BoundAddr() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.boundAddr
}

// Run starts the HTTP listener, begins the pairing state machine, and
// blocks until ctx is cancelled. On cancel, performs the shutdown
// sequence: drain HTTP → Disconnect driver.
func (s *Server) Run(ctx context.Context) error {
	if s.cfg.DisablePairing && !s.cfg.Driver.IsLoggedIn() {
		return errors.New("chat allowlist requires a pre-paired device")
	}
	mux := http.NewServeMux()
	s.mountPairing(mux)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeProbe(w, http.StatusOK, "ok", true)
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {
		driver, ok := s.cfg.Driver.(interface{ IsConnected() bool })
		ready := ok && s.cache.Paired() && driver.IsConnected()
		code := http.StatusServiceUnavailable
		if ready {
			code = http.StatusOK
		}
		writeProbe(w, code, "ready", ready)
	})
	if s.cfg.MCPMount != nil {
		s.cfg.MCPMount(mux)
	} else {
		// No MCP attached (tests). Provide a 503 so the shape is observable.
		mux.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "mcp not mounted", http.StatusServiceUnavailable)
		})
	}

	ln, err := net.Listen("tcp", s.cfg.Addr)
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}

	bindHost, _, _ := net.SplitHostPort(s.cfg.Addr)
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	if s.cfg.AuthToken == "" {
		bindHost = ""
	}
	rootHandler := authorityMiddleware(requestLimitMiddleware(authMiddleware(mcpDeadlineMiddleware(mcpAvailabilityMiddleware(mux, s.cfg.Driver)), s.cfg.AuthToken)), bindHost, port, s.cfg.PublicOrigin)

	s.mu.Lock()
	s.httpServer = &http.Server{
		Handler:           rootHandler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       requestTimeout,
		WriteTimeout:      requestTimeout,
		IdleTimeout:       120 * time.Second,
	}
	s.boundAddr = ln.Addr().String()
	httpSrv := s.httpServer
	s.mu.Unlock()

	listenErrCh := make(chan error, 1)
	go func() { listenErrCh <- httpSrv.Serve(ln) }()

	close(s.listenerOK)

	// Drive the pairing state machine.
	if err := s.bootDriver(ctx); err != nil {
		_ = httpSrv.Shutdown(context.Background())
		return fmt.Errorf("boot driver: %w", err)
	}

	// Wait for cancellation or a listener failure.
	select {
	case <-ctx.Done():
	case err := <-listenErrCh:
		if err != nil && err != http.ErrServerClosed {
			s.cfg.Driver.Disconnect()
			return fmt.Errorf("http listen: %w", err)
		}
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = httpSrv.Shutdown(shutdownCtx)
	s.cfg.Driver.Disconnect()
	return nil
}

func (s *Server) mountPairing(mux *http.ServeMux) {
	if s.cfg.DisablePairing {
		return
	}
	var coder pairCoder
	if pc, ok := s.cfg.Driver.(pairCoder); ok {
		coder = pc
	}
	handlers := newPairHandlers(s.cache, s.cfg.Driver, coder)
	handlers.flow = s.flow
	handlers.mount(mux)
}

func writeProbe(w http.ResponseWriter, code int, key string, value bool) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]bool{key: value})
}

// bootDriver inspects the driver's IsLoggedIn and either starts pairing
// or connects with the existing session. Safe to call only once per Run.
func (s *Server) bootDriver(ctx context.Context) error {
	if s.cfg.DisablePairing && !s.cfg.Driver.IsLoggedIn() {
		return errors.New("chat allowlist requires a pre-paired device")
	}
	onPairSuccess := func() {
		// Transition into Connect to install the LoggedOut handler.
		_ = s.cfg.Driver.Connect(ctx, s.onLoggedOut())
	}

	if s.cfg.Driver.IsLoggedIn() {
		s.cache.SetPaired()
		s.flow.bind(ctx, onPairSuccess)
		return s.cfg.Driver.Connect(ctx, s.onLoggedOut())
	}
	s.flow.bind(ctx, onPairSuccess)
	return s.flow.start()
}

// onLoggedOut returns a callback the driver invokes when the remote device
// revokes the session. Flips the cache to unpaired and kicks the pairing
// flow back up.
func (s *Server) onLoggedOut() func() {
	return func() {
		s.cache.Reset()
		if !s.cfg.DisablePairing {
			_ = s.flow.start()
		}
	}
}

func requestLimitMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ContentLength > maxRequestBodyBytes {
			http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
			return
		}
		if r.Body != nil && r.ContentLength != 0 {
			r.Body = http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)
		}
		next.ServeHTTP(w, r)
	})
}

func originAuthority(raw string) (scheme, authority string) {
	if strings.ContainsAny(raw, "?#%") {
		return "", ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || u.Path != "" || u.Host == "" {
		return "", ""
	}
	defaultPort := "80"
	switch u.Scheme {
	case "https":
		defaultPort = "443"
	case "http":
	default:
		return "", ""
	}
	return u.Scheme, canonicalAuthority(u.Host, defaultPort)
}

func canonicalAuthority(raw, defaultPort string) string {
	if raw == "" || strings.ContainsAny(raw, "/?#%,@ \\\r\n\t") {
		return ""
	}
	host, port, err := net.SplitHostPort(raw)
	if err != nil {
		host, port = raw, defaultPort
		if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
			host = host[1 : len(host)-1]
			if ip, err := netip.ParseAddr(host); err != nil || !ip.Is6() {
				return ""
			}
		} else if strings.ContainsAny(host, ":[]") {
			return ""
		}
	}
	if host == "" || strings.ContainsAny(host, "[]") {
		return ""
	}
	number, err := strconv.ParseUint(port, 10, 16)
	if err != nil || number == 0 {
		return ""
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		host = ip.String()
	}
	return net.JoinHostPort(strings.ToLower(host), strconv.FormatUint(number, 10))
}

func authorityMiddleware(next http.Handler, bindHost, bindPort, publicOrigin string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authority := canonicalAuthority(r.Host, "80")
		host, port, err := net.SplitHostPort(authority)
		ip, _ := netip.ParseAddr(host)
		explicitBind := host == strings.ToLower(bindHost) && !ip.IsUnspecified()
		if err != nil || port != bindPort || !(host == "localhost" || ip.IsLoopback() || explicitBind) {
			http.Error(w, "host not allowed", http.StatusForbidden)
			return
		}

		origins := r.Header.Values("Origin")
		if len(origins) != 0 {
			scheme, origin := originAuthority(origins[0])
			local := scheme == "http" && origin == authority
			proxied := scheme == "https" && publicOrigin != "" && origin == publicOrigin
			if len(origins) != 1 || !(local || proxied) {
				http.Error(w, "origin not allowed", http.StatusForbidden)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func mcpDeadlineMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/mcp" {
			if err := http.NewResponseController(w).SetWriteDeadline(time.Now().Add(mcpWriteTimeout)); err != nil {
				http.Error(w, "could not configure response deadline", http.StatusInternalServerError)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func authMiddleware(next http.Handler, token string) http.Handler {
	if token == "" {
		return next
	}
	expected := []byte("Bearer " + token)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requiresAuth(r.URL.Path) {
			got := r.Header.Get("Authorization")
			if subtle.ConstantTimeCompare([]byte(got), expected) != 1 {
				w.Header().Set("WWW-Authenticate", `Bearer realm="whatsapp-mcp"`)
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func mcpAvailabilityMiddleware(next http.Handler, driver pairDriver) http.Handler {
	status, ok := driver.(interface{ MCPUnavailable() bool })
	if !ok {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if (r.URL.Path == "/mcp" || strings.HasPrefix(r.URL.Path, "/mcp/")) && status.MCPUnavailable() {
			http.Error(w, "MCP unavailable while store ownership is unverified", http.StatusServiceUnavailable)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func requiresAuth(path string) bool {
	if path == "/mcp" || strings.HasPrefix(path, "/mcp/") {
		return true
	}
	if path == "/pair" || strings.HasPrefix(path, "/pair/") {
		return true
	}
	return false
}
