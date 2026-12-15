package daemon

import (
	"context"
	"crypto/rand"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"html/template"
	"net/http"
	"strings"
	"sync"
	"time"
)

//go:embed templates/*.tmpl
var templateFS embed.FS

var (
	pairTmpl     = template.Must(template.ParseFS(templateFS, "templates/pair.html.tmpl"))
	pairedTmpl   = template.Must(template.ParseFS(templateFS, "templates/pair_success.html.tmpl"))
	pairCodeTmpl = template.Must(template.ParseFS(templateFS, "templates/pair_code.html.tmpl"))
)

const (
	qrPNGSize = 256
)

// pairPageData is the template context for pair pages.
type pairPageData struct {
	PairingError string
	CSRFToken    string
	// Expired is set when the last pairing session ended without pairing
	// and no new one started on this load.
	Expired bool
	// RetryIn is the number of seconds before a new session may start, when
	// this load could not start one yet.
	RetryIn int
}

// resetter is the dependency `handlePairReset` needs. Production wiring
// satisfies it via *client.Client; tests substitute a fake.
type resetter interface {
	Logout(ctx context.Context) error
}

// pairCoder is the dependency `handlePairCode` needs. Production wiring
// satisfies it via *client.Client; tests substitute a fake.
type pairCoder interface {
	PairPhone(ctx context.Context, phone string) (string, error)
}

// pairHandlers bundles the three pair endpoints against a shared cache and
// a resetter. Wire to an *http.ServeMux via mount.
type pairHandlers struct {
	cache *PairCache
	reset resetter
	// coder may be nil: drivers that do not support phone-number pairing
	// leave it unset and /pair/code returns 501 Not Implemented.
	coder pairCoder
	// flow may be nil (handler unit tests). When set, loading /pair or
	// requesting a code starts a new pairing session after the previous
	// one expired.
	flow *pairFlow
	// readyTimeout bounds how long /pair/code waits for a new session.
	readyTimeout time.Duration

	// One rate limiter per endpoint.
	pairGetLimiter   *Limiter
	pairQRLimiter    *Limiter
	pairResetLimiter *Limiter
	pairCodeLimiter  *Limiter

	// CSRF protection for the reset endpoint.
	csrfMu    sync.Mutex
	csrfToken string
}

// newPairHandlers constructs handlers with default rate limiters.
func newPairHandlers(cache *PairCache, reset resetter, coder pairCoder) *pairHandlers {
	return &pairHandlers{
		cache: cache,
		reset: reset,
		coder: coder,
		// pair.html.tmpl auto-refreshes the whole page (and its embedded QR
		// image) every 5s while unpaired, so both limiters below must refill
		// faster than that or a single viewer permanently rate-limits itself
		// once the burst is spent.
		pairGetLimiter:   NewLimiter(15.0/60.0, 5),  // 15/min, burst 5
		pairQRLimiter:    NewLimiter(15.0/60.0, 10), // 15/min, burst 10
		pairResetLimiter: NewLimiter(1.0/60.0, 1),   // 1/min, burst 1
		pairCodeLimiter:  NewLimiter(3.0/60.0, 1),   // 3/min, burst 1; WhatsApp limits code requests server-side too
		readyTimeout:     pairReadyTimeout,
	}
}

// generateCSRFToken returns the active random CSRF token, minting only once
// when none remains. Repeated GETs during auto-refresh must not invalidate a
// form that the operator already rendered. Thread-safe.
func (h *pairHandlers) generateCSRFToken() string {
	h.csrfMu.Lock()
	defer h.csrfMu.Unlock()
	if h.csrfToken != "" {
		return h.csrfToken
	}
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		// Fallback should never be reached in practice.
		panic(fmt.Sprintf("crypto/rand.Read failed: %v", err))
	}
	token := hex.EncodeToString(b)
	h.csrfToken = token
	return token
}

func setPairNoStore(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	w.Header().Set("Expires", "0")
}

// validCSRFToken checks whether the supplied token matches the stored one.
// A match consumes the token (single-use). Thread-safe.
func (h *pairHandlers) validCSRFToken(token string) bool {
	h.csrfMu.Lock()
	defer h.csrfMu.Unlock()
	if h.csrfToken == "" || token == "" {
		return false
	}
	ok := h.csrfToken == token
	if ok {
		h.csrfToken = "" // single-use: consume after validation
	}
	return ok
}

func (h *pairHandlers) mount(mux *http.ServeMux) {
	mux.HandleFunc("/pair", h.handlePairPage)
	mux.HandleFunc("/pair/qr.png", h.handlePairQR)
	mux.HandleFunc("/pair/reset", h.handlePairReset)
	mux.HandleFunc("/pair/code", h.handlePairCode)
}

func (h *pairHandlers) handlePairPage(w http.ResponseWriter, r *http.Request) {
	if !h.pairGetLimiter.Allow() {
		w.Header().Set("Retry-After", "4")
		http.Error(w, "rate limit exceeded", http.StatusTooManyRequests)
		return
	}
	setPairNoStore(w)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	data := pairPageData{
		CSRFToken: h.generateCSRFToken(),
	}
	if h.cache.Paired() {
		if err := pairedTmpl.Execute(w, data); err != nil {
			http.Error(w, "template error", http.StatusInternalServerError)
		}
		return
	}
	// WhatsApp closes an unused pairing session after a few minutes, so a
	// visit starts a new one when the previous session expired. The page's
	// own auto-refresh (?auto=1) never does, so a forgotten tab does not keep
	// opening sessions.
	if h.flow != nil && r.URL.Query().Get("auto") == "" {
		var backoff *pairBackoffError
		if _, err := h.flow.ensure(); errors.As(err, &backoff) {
			data.RetryIn = backoff.seconds()
		}
	}
	data.Expired = h.cache.Expired()
	if reporter, ok := h.reset.(interface{ PairingError() error }); ok {
		if err := reporter.PairingError(); err != nil {
			data.PairingError = err.Error()
		}
	}
	if err := pairTmpl.Execute(w, data); err != nil {
		http.Error(w, "template error", http.StatusInternalServerError)
	}
}

func (h *pairHandlers) handlePairQR(w http.ResponseWriter, r *http.Request) {
	if !h.pairQRLimiter.Allow() {
		w.Header().Set("Retry-After", "4")
		http.Error(w, "rate limit exceeded", http.StatusTooManyRequests)
		return
	}
	qr := h.cache.QR()
	if qr == "" {
		http.NotFound(w, r)
		return
	}
	png, err := renderQRPNG(qr, qrPNGSize)
	if err != nil {
		http.Error(w, "qr render failed", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(png)
}

func (h *pairHandlers) handlePairReset(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST required", http.StatusMethodNotAllowed)
		return
	}
	setPairNoStore(w)
	if !h.pairResetLimiter.Allow() {
		w.Header().Set("Retry-After", "60")
		http.Error(w, "rate limit exceeded", http.StatusTooManyRequests)
		return
	}
	// Validate the CSRF token from the form submission.
	if !h.validCSRFToken(r.FormValue("csrf_token")) {
		http.Error(w, "invalid or missing CSRF token", http.StatusForbidden)
		return
	}
	if err := h.reset.Logout(r.Context()); err != nil {
		http.Error(w, fmt.Sprintf("logout failed: %v", err), http.StatusInternalServerError)
		return
	}
	h.cache.Reset()
	http.Redirect(w, r, "/pair", http.StatusSeeOther)
}

// pairCodePageData is the template context for the pairing-code result page.
type pairCodePageData struct {
	Code    string // formatted code, empty on error
	Phone   string
	Message string // non-empty on failure
}

// normalizePairingPhone strips formatting characters and sanity-checks the
// remaining digits. Returns the cleaned international number (digits only,
// no leading plus) or an empty string when the input is unusable.
func normalizePairingPhone(raw string) string {
	var b strings.Builder
	for _, r := range raw {
		if r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	digits := b.String()
	// whatsmeow itself rejects short numbers and leading-zero (non-
	// international) numbers; mirror that here with a friendly check.
	if len(digits) < 7 || len(digits) > 15 || strings.HasPrefix(digits, "0") {
		return ""
	}
	return digits
}

func (h *pairHandlers) handlePairCode(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST required", http.StatusMethodNotAllowed)
		return
	}
	setPairNoStore(w)
	if !h.pairCodeLimiter.Allow() {
		w.Header().Set("Retry-After", "20")
		http.Error(w, "rate limit exceeded", http.StatusTooManyRequests)
		return
	}
	if h.cache.Paired() {
		http.Redirect(w, r, "/pair", http.StatusSeeOther)
		return
	}
	if h.coder == nil {
		http.Error(w, "phone-number pairing not supported by this driver", http.StatusNotImplemented)
		return
	}
	// Reuse the CSRF token minted on the /pair page so a drive-by POST
	// cannot request codes on the user's behalf.
	if !h.validCSRFToken(r.FormValue("csrf_token")) {
		http.Error(w, "invalid or missing CSRF token", http.StatusForbidden)
		return
	}
	phone := normalizePairingPhone(r.FormValue("phone"))
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	data := pairCodePageData{Phone: phone}
	if phone == "" {
		data.Phone = ""
		data.Message = "Enter a valid international phone number (country code first, digits only)."
	} else if code, err := h.requestCode(r.Context(), phone); err != nil {
		data.Message = fmt.Sprintf("Pairing-code request failed: %v", err)
	} else {
		data.Code = formatPairingCode(code)
	}
	if err := pairCodeTmpl.Execute(w, data); err != nil {
		http.Error(w, "template error", http.StatusInternalServerError)
	}
}

// requestCode asks the driver for a pairing code. If the previous pairing
// session expired it starts a new one first and waits until its socket is
// ready, since whatsmeow can only request a code on a live session.
func (h *pairHandlers) requestCode(ctx context.Context, phone string) (string, error) {
	if h.flow != nil {
		run, err := h.flow.ensure()
		if err != nil {
			return "", err
		}
		if run != nil {
			if err := run.waitReady(ctx, h.readyTimeout); err != nil {
				return "", err
			}
		}
	}
	return h.coder.PairPhone(ctx, phone)
}

// formatPairingCode renders an 8-character pairing code the way the WhatsApp
// app displays it: four characters, a dash, four characters.
func formatPairingCode(code string) string {
	code = strings.TrimSpace(code)
	if len(code) != 8 {
		return code
	}
	return code[:4] + "-" + code[4:]
}
