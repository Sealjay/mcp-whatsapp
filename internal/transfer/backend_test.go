package transfer

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sealjay/mcp-whatsapp/internal/transfer/port"
)

type backendTestClient struct {
	media port.PreparedTransferMedia
	admit func(context.Context, port.SendOptions, bool) (port.AdmittedTransferSend, error)
}

func (c backendTestClient) AdmitTransferSend(ctx context.Context, opts port.SendOptions, markRead bool) (port.AdmittedTransferSend, error) {
	return c.admit(ctx, opts, markRead)
}

func (c backendTestClient) PrepareTransferMedia(context.Context, string, string) (port.PreparedTransferMedia, error) {
	if c.media.MediaFile == nil {
		return port.PreparedTransferMedia{}, errors.New("media unavailable")
	}
	return c.media, nil
}

func TestBackendConsumesImportOnceAndCleansStage(t *testing.T) {
	root := t.TempDir()
	const token = "private-backend-token"
	sends, admissions := 0, 0
	valid := true
	c := backendTestClient{admit: func(_ context.Context, opts port.SendOptions, markRead bool) (port.AdmittedTransferSend, error) {
		admissions++
		if opts.Recipient != "447700000001" || opts.Caption != "sample" || !opts.ViewOnce || !markRead {
			t.Fatalf("wrong admitted options: %+v, %t", opts, markRead)
		}
		return testAdmission{
			valid: func() bool { return valid },
			send: func(_ context.Context, file *os.File) port.SendResult {
				sends++
				path := file.Name()
				data, err := io.ReadAll(file)
				if err != nil || string(data) != "synthetic PDF data" ||
					filepath.Base(path) != "receipt.pdf" || filepath.Dir(filepath.Dir(path)) != root {
					t.Fatalf("wrong staged file: %q, %q, %v", path, data, err)
				}
				info, err := os.Stat(path)
				if err != nil || info.Mode().Perm() != 0o600 {
					t.Fatalf("wrong attachment permissions: %v, %v", info, err)
				}
				return port.SendResult{Success: true, Message: "sent", ID: "message-id"}
			},
		}, nil
	}}
	handler := NewBackend(c, token, root, true)
	request := func(handler http.Handler, method, path string, body io.Reader, authorized bool) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, path, body)
		if authorized {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		r.Header.Set("X-Filename", base64.RawURLEncoding.EncodeToString([]byte("../../receipt.pdf")))
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}
	newAdmission := func() string {
		t.Helper()
		body := `{"recipient":"447700000001","caption":"sample","view_once":true,"mark_chat_read":true}`
		w := request(handler, http.MethodPost, AdmitPath, strings.NewReader(body), true)
		var grant ImportAdmission
		if err := json.Unmarshal(w.Body.Bytes(), &grant); w.Code != http.StatusOK || err != nil || grant.ID == "" {
			t.Fatalf("admission returned %d %q: %v", w.Code, w.Body, err)
		}
		return UploadPath + "/" + grant.ID
	}
	assertClean := func() {
		t.Helper()
		entries, err := os.ReadDir(root)
		if err != nil || len(entries) != 0 {
			t.Fatalf("staging directory entries: %v, %v", entries, err)
		}
	}

	if w := request(handler, http.MethodGet, CapabilitiesPath, nil, false); w.Code != http.StatusUnauthorized {
		t.Fatalf("private listener accepted unauthenticated capability request: %d", w.Code)
	}
	readOnly := NewBackend(c, token, root, false)
	if w := request(readOnly, http.MethodPost, AdmitPath, strings.NewReader("{}"), true); w.Code != http.StatusForbidden {
		t.Fatalf("read-only admission status: %d", w.Code)
	}

	path := newAdmission()
	w := request(handler, http.MethodPost, path, strings.NewReader("synthetic PDF data"), true)
	var result port.SendResult
	if err := json.Unmarshal(w.Body.Bytes(), &result); w.Code != http.StatusOK || err != nil || !result.Success || result.ID != "message-id" {
		t.Fatalf("upload returned %d %q: %v", w.Code, w.Body, err)
	}
	assertClean()
	if w := request(handler, http.MethodPost, path, strings.NewReader("second attempt"), true); w.Code != http.StatusConflict {
		t.Fatalf("reused an admission: %d", w.Code)
	}

	// A chunked upload can exceed its limit even without a Content-Length.
	path = newAdmission()
	oversize := io.LimitReader(repeatedByte('x'), MaxImportBytes+1)
	if w := request(handler, http.MethodPost, path, oversize, true); w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversize upload returned %d", w.Code)
	}
	assertClean()

	path = newAdmission()
	if w := request(handler, http.MethodPost, path, io.MultiReader(bytes.NewBufferString("partial"), failedUpload{}), true); w.Code != http.StatusBadRequest {
		t.Fatalf("truncated upload returned %d", w.Code)
	}
	assertClean()

	path = newAdmission()
	valid = false
	if w := request(handler, http.MethodPost, path, strings.NewReader("new session"), true); w.Code != http.StatusConflict {
		t.Fatalf("invalidated upload returned %d", w.Code)
	}
	assertClean()

	if admissions != 4 || sends != 1 {
		t.Fatalf("got %d admissions and %d sends, wanted four charges and one dispatch", admissions, sends)
	}
}

type repeatedByte byte

func (b repeatedByte) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = byte(b)
	}
	return len(p), nil
}

type failedUpload struct{}

func (failedUpload) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

func TestBackendMediaClaimIsAtomic(t *testing.T) {
	const token = "private-backend-token"
	instance := transferID()
	root := t.TempDir()
	path := filepath.Join(root, "letter.pdf")
	payload := []byte("%PDF-1.4")
	if err := os.WriteFile(path, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	opens := make(chan struct{}, 2)
	start := make(chan struct{})
	handler := NewBackend(backendTestClient{media: port.PreparedTransferMedia{
		Filename: "letter.pdf", Size: int64(len(payload)),
		MediaFile: testFile(func(context.Context) (*os.File, error) {
			opens <- struct{}{}
			<-start
			return os.Open(path)
		}),
	}}, token, root, false)

	request := func(ctx context.Context, method, path string) *httptest.ResponseRecorder {
		r := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(`{"chat_jid":"chat","message_id":"message"}`))
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("Range", "bytes=0-1")
		r.Header.Set(adapterInstanceHeader, instance)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}
	w := request(t.Context(), http.MethodPost, MediaPath)
	var grant MediaGrant
	if err := json.Unmarshal(w.Body.Bytes(), &grant); w.Code != http.StatusOK || err != nil {
		t.Fatalf("grant creation status %d: %v", w.Code, err)
	}
	url := MediaPath + "/" + grant.ID
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	if got := request(cancelled, http.MethodHead, url); got.Code != http.StatusServiceUnavailable {
		t.Fatalf("cancelled HEAD returned %d", got.Code)
	}
	if got := request(t.Context(), http.MethodHead, url); got.Code != http.StatusOK ||
		got.Header().Get("Content-Length") != "8" || got.Body.Len() != 0 {
		t.Fatalf("valid HEAD returned %d, %v, %q", got.Code, got.Header(), got.Body)
	}
	results := make(chan *httptest.ResponseRecorder, 2)
	for range 2 {
		go func() { results <- request(t.Context(), http.MethodGet, url) }()
	}
	<-opens
	<-opens
	close(start)
	first, second := <-results, <-results
	if first.Code == http.StatusNotFound {
		first, second = second, first
	}
	if first.Code != http.StatusOK || !bytes.Equal(first.Body.Bytes(), payload) || second.Code != http.StatusNotFound {
		t.Fatalf("GET statuses = %d, %d; winner body %q", first.Code, second.Code, first.Body)
	}
}

type testAdmission struct {
	valid func() bool
	send  func(context.Context, *os.File) port.SendResult
}

func (a testAdmission) Valid() bool                                          { return a.valid() }
func (a testAdmission) Send(ctx context.Context, p *os.File) port.SendResult { return a.send(ctx, p) }

type testFile func(context.Context) (*os.File, error)

func (f testFile) Check(ctx context.Context) error            { return ctx.Err() }
func (f testFile) Open(ctx context.Context) (*os.File, error) { return f(ctx) }
