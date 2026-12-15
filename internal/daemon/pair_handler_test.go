package daemon

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/sealjay/mcp-whatsapp/internal/client"
)

type fakeResetter struct {
	called bool
	err    error
}

func (f *fakeResetter) Logout(_ context.Context) error {
	f.called = true
	return f.err
}

func newTestHandlers(paired bool, qr string, err error) (*pairHandlers, *fakeResetter) {
	cache := NewPairCache()
	if paired {
		cache.SetPaired()
	} else if qr != "" {
		cache.SetQR(qr)
	}
	reset := &fakeResetter{err: err}
	h := newPairHandlers(newPairFlow(nil, cache), reset, nil)
	return h, reset
}

func TestHandlePairPage_Unpaired(t *testing.T) {
	h, _ := newTestHandlers(false, "abc", nil)
	w := httptest.NewRecorder()
	h.handlePairPage(w, httptest.NewRequest(http.MethodGet, "/pair", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status: want 200, got %d", w.Code)
	}
	if got := w.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("cache-control: want no-store, got %q", got)
	}
	if ct := w.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Fatalf("content-type: want text/html*, got %q", ct)
	}
	body := w.Body.String()
	if !strings.Contains(body, "Pair WhatsApp") {
		t.Fatalf("unpaired body should contain the pairing instructions, got %q", body)
	}
	if !strings.Contains(body, `<img src="/pair/qr.png"`) {
		t.Fatal("unpaired body should reference /pair/qr.png")
	}
	if !strings.Contains(body, `id="pair-phone"`) {
		t.Fatal("unpaired body should give the phone input a stable ID")
	}
	if !strings.Contains(body, `sessionStorage`) {
		t.Fatal("unpaired body should preserve the phone input in browser session storage")
	}
	if strings.Contains(body, `name="phone" value=`) {
		t.Fatal("phone input must not be rendered with server-carried value markup")
	}
}

func TestHandlePairPage_RefreshKeepsCSRFToken(t *testing.T) {
	h, _ := newTestHandlers(false, "abc", nil)

	first := httptest.NewRecorder()
	h.handlePairPage(first, httptest.NewRequest(http.MethodGet, "/pair?auto=1", nil))
	second := httptest.NewRecorder()
	h.handlePairPage(second, httptest.NewRequest(http.MethodGet, "/pair?auto=1", nil))

	firstToken := h.csrfToken
	if firstToken == "" {
		t.Fatal("first refresh should mint a CSRF token")
	}
	if h.csrfToken != firstToken {
		t.Fatal("later refresh replaced the CSRF token")
	}
	if !strings.Contains(first.Body.String(), `name="csrf_token" value="`+firstToken+`"`) {
		t.Fatal("first refresh should render the active CSRF token")
	}
	if !strings.Contains(second.Body.String(), `name="csrf_token" value="`+firstToken+`"`) {
		t.Fatal("second refresh should keep the active CSRF token")
	}
}

func TestHandlePairPage_Expired(t *testing.T) {
	h, _ := newTestHandlers(false, "abc", nil)
	h.flow.cache.SetExpired()
	w := httptest.NewRecorder()
	h.handlePairPage(w, httptest.NewRequest(http.MethodGet, "/pair", nil))
	body := w.Body.String()
	if !strings.Contains(body, "pairing session expired") {
		t.Fatalf("expired body should say the session expired, got %q", body)
	}
	if strings.Contains(body, `http-equiv="refresh"`) {
		t.Fatal("expired body must not auto-refresh")
	}
	if strings.Contains(body, `<img src="/pair/qr.png"`) {
		t.Fatal("expired body must not show a stale QR")
	}
	if !strings.Contains(body, `action="/pair/code"`) {
		t.Fatal("expired body should keep the pairing-code form")
	}
}

func TestHandlePairPage_Paired(t *testing.T) {
	h, _ := newTestHandlers(true, "", nil)
	w := httptest.NewRecorder()
	h.handlePairPage(w, httptest.NewRequest(http.MethodGet, "/pair", nil))
	body := w.Body.String()
	if !strings.Contains(body, "Already paired") {
		t.Fatalf("paired body should say Already paired, got %q", body)
	}
	if !strings.Contains(body, `action="/pair/reset"`) {
		t.Fatal("paired body should include the re-pair form")
	}
	if !strings.Contains(body, `sessionStorage.removeItem("whatsapp-mcp:pair-phone")`) {
		t.Fatal("paired page should clear preserved phone input")
	}
}

func TestHandlePairQR_HasQR(t *testing.T) {
	h, _ := newTestHandlers(false, "test payload", nil)
	w := httptest.NewRecorder()
	h.handlePairQR(w, httptest.NewRequest(http.MethodGet, "/pair/qr.png", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status: want 200, got %d", w.Code)
	}
	if ct := w.Header().Get("Content-Type"); ct != "image/png" {
		t.Fatalf("content-type: want image/png, got %q", ct)
	}
	body := w.Body.Bytes()
	if len(body) < 100 {
		t.Fatalf("expected PNG body, got %d bytes", len(body))
	}
	if body[0] != 0x89 || body[1] != 0x50 {
		t.Fatal("body does not start with PNG magic bytes")
	}
}

func TestHandlePairQR_NoQR(t *testing.T) {
	h, _ := newTestHandlers(false, "", nil)
	w := httptest.NewRecorder()
	h.handlePairQR(w, httptest.NewRequest(http.MethodGet, "/pair/qr.png", nil))
	if w.Code != http.StatusNotFound {
		t.Fatalf("status: want 404 with empty cache, got %d", w.Code)
	}
}

func TestHandlePairReset_POST_CallsLogoutAndRedirects(t *testing.T) {
	h, rst := newTestHandlers(true, "", nil)
	// Generate a valid CSRF token (as the GET handler would).
	token := h.generateCSRFToken()
	body := strings.NewReader("csrf_token=" + token)
	req := httptest.NewRequest(http.MethodPost, "/pair/reset", body)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	h.handlePairReset(w, req)
	if !rst.called {
		t.Fatal("Logout was not called")
	}
	if w.Code != http.StatusSeeOther {
		t.Fatalf("status: want 303, got %d", w.Code)
	}
	if loc := w.Header().Get("Location"); loc != "/pair" {
		t.Fatalf("location: want /pair, got %q", loc)
	}
	if h.flow.cache.Paired() {
		t.Fatal("cache should be reset after Logout")
	}
}

func TestHandlePairReset_POST_RejectsMissingCSRF(t *testing.T) {
	h, rst := newTestHandlers(true, "", nil)
	w := httptest.NewRecorder()
	h.handlePairReset(w, httptest.NewRequest(http.MethodPost, "/pair/reset", nil))
	if rst.called {
		t.Fatal("Logout should not be called without a valid CSRF token")
	}
	if w.Code != http.StatusForbidden {
		t.Fatalf("status: want 403, got %d", w.Code)
	}
}

func TestHandlePairReset_POST_RejectsInvalidCSRF(t *testing.T) {
	h, rst := newTestHandlers(true, "", nil)
	_ = h.generateCSRFToken() // generate a real one
	body := strings.NewReader("csrf_token=wrong-token")
	req := httptest.NewRequest(http.MethodPost, "/pair/reset", body)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	h.handlePairReset(w, req)
	if rst.called {
		t.Fatal("Logout should not be called with an invalid CSRF token")
	}
	if w.Code != http.StatusForbidden {
		t.Fatalf("status: want 403, got %d", w.Code)
	}
}

func TestHandlePairReset_POST_CSRFTokenIsSingleUse(t *testing.T) {
	h, _ := newTestHandlers(true, "", nil)
	token := h.generateCSRFToken()

	// First use should succeed.
	body := strings.NewReader("csrf_token=" + token)
	req := httptest.NewRequest(http.MethodPost, "/pair/reset", body)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	h.handlePairReset(w, req)
	if w.Code != http.StatusSeeOther {
		t.Fatalf("first POST: want 303, got %d", w.Code)
	}

	// Replaying the same token should fail. Need fresh rate-limit bucket.
	h.pairResetLimiter = NewLimiter(100, 100)
	body = strings.NewReader("csrf_token=" + token)
	req = httptest.NewRequest(http.MethodPost, "/pair/reset", body)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w = httptest.NewRecorder()
	h.handlePairReset(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("replayed token: want 403, got %d", w.Code)
	}
}

func TestHandlePairReset_RejectsGET(t *testing.T) {
	h, _ := newTestHandlers(true, "", nil)
	w := httptest.NewRecorder()
	h.handlePairReset(w, httptest.NewRequest(http.MethodGet, "/pair/reset", nil))
	if w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status: want 405, got %d", w.Code)
	}
}

func TestHandlePairReset_LogoutErrorSurfaces(t *testing.T) {
	h, _ := newTestHandlers(true, "", errors.New("boom"))
	token := h.generateCSRFToken()
	body := strings.NewReader("csrf_token=" + token)
	req := httptest.NewRequest(http.MethodPost, "/pair/reset", body)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	h.handlePairReset(w, req)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status: want 500, got %d", w.Code)
	}
}

func TestPairGet_RateLimited(t *testing.T) {
	h, _ := newTestHandlers(false, "abc", nil)
	// Exhaust the burst of 5.
	for i := 0; i < 5; i++ {
		w := httptest.NewRecorder()
		h.handlePairPage(w, httptest.NewRequest(http.MethodGet, "/pair", nil))
		if w.Code != http.StatusOK {
			t.Fatalf("request %d: want 200, got %d", i, w.Code)
		}
	}
	// 6th should be rate-limited.
	w := httptest.NewRecorder()
	h.handlePairPage(w, httptest.NewRequest(http.MethodGet, "/pair", nil))
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("6th request: want 429, got %d", w.Code)
	}
	if ra := w.Header().Get("Retry-After"); ra == "" {
		t.Fatal("expected Retry-After header on 429")
	}
}

func TestPairReset_RateLimited(t *testing.T) {
	h, _ := newTestHandlers(true, "", nil)
	// First POST should succeed (burst=1).
	token := h.generateCSRFToken()
	body := strings.NewReader("csrf_token=" + token)
	req := httptest.NewRequest(http.MethodPost, "/pair/reset", body)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	h.handlePairReset(w, req)
	if w.Code != http.StatusSeeOther {
		t.Fatalf("first POST: want 303, got %d", w.Code)
	}
	// Second should be rate-limited (rate limiter fires before CSRF check).
	token2 := h.generateCSRFToken()
	body2 := strings.NewReader("csrf_token=" + token2)
	req2 := httptest.NewRequest(http.MethodPost, "/pair/reset", body2)
	req2.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w = httptest.NewRecorder()
	h.handlePairReset(w, req2)
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("second POST: want 429, got %d", w.Code)
	}
	if ra := w.Header().Get("Retry-After"); ra == "" {
		t.Fatal("expected Retry-After header on 429")
	}
}

func TestPairTemplate_EscapesToken(t *testing.T) {
	cache := NewPairCache()
	cache.SetPaired()
	h := newPairHandlers(newPairFlow(nil, cache), &fakeResetter{}, nil)

	// Inject a CSRFToken containing a script tag to verify html/template escapes it.
	// We need to call the template directly since the handler doesn't set CSRFToken yet.
	w := httptest.NewRecorder()
	data := pairPageData{CSRFToken: `<script>alert("xss")</script>`}
	if err := pairedTmpl.Execute(w, data); err != nil {
		t.Fatalf("template execute: %v", err)
	}
	body := w.Body.String()
	// html/template should escape < and > in the value attribute.
	if strings.Contains(body, `value="<script>`) {
		t.Fatalf("template did not escape <script> tag in CSRFToken: %s", body)
	}
	// The escaped form should be present.
	if !strings.Contains(body, "&lt;script&gt;") {
		t.Fatalf("expected escaped script tag in output, got: %s", body)
	}

	// Sanity: the handler still works.
	_ = h
}

type fakePairCoder struct {
	code string
	err  error
}

func (f *fakePairCoder) PairPhone(_ context.Context, _ string) (string, error) {
	return f.code, f.err
}

func TestHandlePairCode_Success(t *testing.T) {
	cache := NewPairCache()
	h := newPairHandlers(newPairFlow(nil, cache), &fakeResetter{}, &fakePairCoder{code: "ABCD1234"})
	h.csrfToken = "tok"
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/pair/code", strings.NewReader("csrf_token=tok&phone=+919876543210"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	h.handlePairCode(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status: want 200, got %d", w.Code)
	}
	if !strings.Contains(w.Body.String(), "ABCD-1234") {
		t.Fatalf("expected formatted code in body, got: %s", w.Body.String())
	}
	if strings.Contains(w.Body.String(), `sessionStorage.removeItem("whatsapp-mcp:pair-phone")`) {
		t.Fatal("successful pairing-code page should retain the phone for retry until paired")
	}
}

func TestHandlePairCode_RateLimited(t *testing.T) {
	cache := NewPairCache()
	h := newPairHandlers(newPairFlow(nil, cache), &fakeResetter{}, &fakePairCoder{})
	// Burst is 1; the first request consumes it (it fails CSRF first, but the
	// limiter has already allowed and spent its token), so the next is 429.
	w := httptest.NewRecorder()
	h.handlePairCode(w, httptest.NewRequest(http.MethodPost, "/pair/code", strings.NewReader("phone=919876543210")))
	w = httptest.NewRecorder()
	h.handlePairCode(w, httptest.NewRequest(http.MethodPost, "/pair/code", strings.NewReader("phone=919876543210")))
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("status: want 429, got %d", w.Code)
	}
}

func TestHandlePairCode_NoCoder(t *testing.T) {
	cache := NewPairCache()
	h := newPairHandlers(newPairFlow(nil, cache), &fakeResetter{}, nil)
	w := httptest.NewRecorder()
	h.handlePairCode(w, httptest.NewRequest(http.MethodPost, "/pair/code", strings.NewReader("phone=919876543210")))
	if w.Code != http.StatusNotImplemented {
		t.Fatalf("status: want 501, got %d", w.Code)
	}
}

func TestHandlePairCode_InvalidPhone(t *testing.T) {
	cache := NewPairCache()
	h := newPairHandlers(newPairFlow(nil, cache), &fakeResetter{}, &fakePairCoder{})
	h.csrfToken = "tok"
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/pair/code", strings.NewReader("csrf_token=tok&phone=0123456"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	h.handlePairCode(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status: want 200, got %d", w.Code)
	}
	if got := w.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("cache-control: want no-store, got %q", got)
	}
	if !strings.Contains(w.Body.String(), "valid international phone number") {
		t.Fatalf("expected validation message, got: %s", w.Body.String())
	}
	if strings.Contains(w.Body.String(), `sessionStorage.removeItem("whatsapp-mcp:pair-phone")`) {
		t.Fatal("invalid pairing-code request must preserve the phone input")
	}
}

func TestHandlePairCode_PairPhoneErrorPreservesInput(t *testing.T) {
	cache := NewPairCache()
	h := newPairHandlers(newPairFlow(nil, cache), &fakeResetter{}, &fakePairCoder{err: errors.New("pairing unavailable")})
	h.csrfToken = "tok"
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/pair/code", strings.NewReader("csrf_token=tok&phone=+919876543210"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	h.handlePairCode(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status: want 200, got %d", w.Code)
	}
	if !strings.Contains(w.Body.String(), "Pairing-code request failed") {
		t.Fatalf("expected pairing failure message, got: %s", w.Body.String())
	}
	if strings.Contains(w.Body.String(), `sessionStorage.removeItem("whatsapp-mcp:pair-phone")`) {
		t.Fatal("failed pairing-code request must preserve the phone input")
	}
}

func TestNormalizePairingPhone(t *testing.T) {
	if got := normalizePairingPhone("+91 98765-43210"); got != "919876543210" {
		t.Fatalf("normalize: want 919876543210, got %q", got)
	}
	if got := normalizePairingPhone("0123456789"); got != "" {
		t.Fatalf("normalize leading zero: want empty, got %q", got)
	}
	if got := normalizePairingPhone("123"); got != "" {
		t.Fatalf("normalize too short: want empty, got %q", got)
	}
}

func TestFormatPairingCode(t *testing.T) {
	if got := client.FormatPairingCode("ABCD1234"); got != "ABCD-1234" {
		t.Fatalf("want ABCD-1234, got %q", got)
	}
	if got := client.FormatPairingCode("SHORT"); got != "SHORT" {
		t.Fatalf("want SHORT unchanged, got %q", got)
	}
}

func (f *fakeResetter) PairingError() error { return nil }
