package transfer

import (
	"github.com/sealjay/mcp-whatsapp/internal/security"

	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sealjay/mcp-whatsapp/internal/transfer/port"
)

const (
	testOrigin       = "https://transfer.example.com"
	testPublicToken  = "public-test-token"
	testBackendToken = "private-test-token"
)

func makeTestAdapter(t *testing.T, backend http.HandlerFunc, allowSend bool, hosts string) *adapter {
	t.Helper()
	private := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !security.ValidBearer(r, testBackendToken) {
			t.Error("adapter sent no backend credential")
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if !validTransferID(r.Header.Get(adapterInstanceHeader)) {
			t.Error("adapter sent no valid instance ID")
		}
		if r.URL.Path == CapabilitiesPath {
			_ = json.NewEncoder(w).Encode(Capabilities{AllowSend: allowSend})
			return
		}
		backend(w, r)
	}))
	t.Cleanup(private.Close)
	return testAdapterForBackend(t, private.URL, allowSend, hosts)
}

func testAdapterForBackend(t *testing.T, backendURL string, allowSend bool, hosts string) *adapter {
	t.Helper()
	handler, err := NewAdapter(AdapterConfig{
		Origin: testOrigin, PublicToken: testPublicToken, BackendURL: backendURL,
		BackendToken: testBackendToken, SourceHosts: hosts, Version: "test", AllowSend: allowSend,
	})
	if err != nil {
		t.Fatal(err)
	}
	return handler.(*adapter)
}

type adapterMCPResult struct {
	IsError bool `json:"isError"`
	Content []struct {
		Text string `json:"text"`
	} `json:"content"`
	Tools []struct {
		Name string `json:"name"`
	} `json:"tools"`
}

func adapterMCPRequest(method string, params any, token string) *http.Request {
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	return req
}

func callAdapter(t *testing.T, a *adapter, method string, params any) adapterMCPResult {
	t.Helper()
	w := httptest.NewRecorder()
	a.ServeHTTP(w, adapterMCPRequest(method, params, testPublicToken))
	if w.Code != http.StatusOK || w.Header().Get("Mcp-Session-Id") != "" {
		t.Fatalf("adapter returned %d or issued a session: %s", w.Code, w.Body.String())
	}
	data := w.Body.Bytes()
	for line := range strings.SplitSeq(w.Body.String(), "\n") {
		if event, ok := strings.CutPrefix(line, "data: "); ok {
			data = []byte(event)
			break
		}
	}
	var result struct {
		Error  json.RawMessage  `json:"error"`
		Result adapterMCPResult `json:"result"`
	}
	if err := json.Unmarshal(data, &result); err != nil || len(result.Error) > 0 {
		t.Fatalf("invalid MCP call result: %s (%v)", data, err)
	}
	return result.Result
}

func createTestLink(t *testing.T, a *adapter) string {
	t.Helper()
	result := callAdapter(t, a, "tools/call", map[string]any{
		"name": "create_media_link", "arguments": MediaRequest{ChatJID: "123@s.whatsapp.net", MessageID: "PDF-ID"},
	})
	if result.IsError || len(result.Content) != 1 {
		t.Fatalf("could not create link: %+v", result)
	}
	var link struct {
		URL       string    `json:"url"`
		ExpiresAt time.Time `json:"expires_at"`
		Filename  string    `json:"filename"`
		Size      int64     `json:"size"`
	}
	if err := json.Unmarshal([]byte(result.Content[0].Text), &link); err != nil ||
		!strings.HasPrefix(link.URL, testOrigin+MediaPath+"/") || !link.ExpiresAt.After(time.Now()) ||
		time.Until(link.ExpiresAt) > GrantTTL || link.Filename != "Original résumé.pdf" || link.Size < 0 {
		t.Fatalf("invalid link result %+v (%v)", link, err)
	}
	return strings.TrimPrefix(link.URL, testOrigin)
}

func TestAdapterMediaLinkHTTPImporter(t *testing.T) {
	pdf := largeAdapterPDF()
	var invalid atomic.Bool
	var fullGets atomic.Int32
	var mu sync.Mutex
	grants := make(map[string]MediaGrant)
	backend := func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		if r.Method == http.MethodPost && r.URL.Path == MediaPath {
			var target MediaRequest
			if err := json.NewDecoder(r.Body).Decode(&target); err != nil ||
				target.ChatJID != "123@s.whatsapp.net" || target.MessageID != "PDF-ID" {
				t.Errorf("invalid target %+v (%v)", target, err)
			}
			grant := MediaGrant{
				ID: transferID(), Filename: "Original résumé.pdf", Size: int64(len(pdf)), ExpiresAt: time.Now().Add(GrantTTL),
			}
			grants[MediaPath+"/"+grant.ID] = grant
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(grant)
			return
		}
		grant, ok := grants[r.URL.Path]
		if !ok || invalid.Load() || !grant.ExpiresAt.After(time.Now()) {
			mu.Unlock()
			http.NotFound(w, r)
			return
		}
		if r.Method == http.MethodGet {
			delete(grants, r.URL.Path)
		}
		mu.Unlock()
		if r.Header.Get("Range") != "" || r.Header.Get("If-None-Match") != "" {
			t.Error("public condition or Range reached the daemon")
		}
		writeTestAttachmentMetadata(w, len(pdf))
		if r.Method == http.MethodGet {
			fullGets.Add(1)
			_, _ = w.Write(pdf)
		}
	}
	a := makeTestAdapter(t, backend, false, "")
	public := httptest.NewServer(a)
	defer public.Close()

	path := createTestLink(t, a)
	head, err := public.Client().Head(public.URL + path)
	if err != nil {
		t.Fatal(err)
	}
	_, params, _ := mime.ParseMediaType(head.Header.Get("Content-Disposition"))
	headBody, _ := io.ReadAll(head.Body)
	head.Body.Close()
	if head.StatusCode != http.StatusOK || len(headBody) != 0 || head.ContentLength != int64(len(pdf)) ||
		params["filename"] != "Original résumé.pdf" || head.Header.Get("Cache-Control") != "no-store" ||
		head.Header.Get("Referrer-Policy") != "no-referrer" {
		t.Fatalf("invalid HEAD: %+v", head)
	}

	type download struct {
		status int
		data   []byte
		err    error
	}
	start := make(chan struct{})
	completed := make(chan download, 2)
	for range 2 {
		go func() {
			<-start
			req, _ := http.NewRequest(http.MethodGet, public.URL+path, nil)
			req.Header.Set("Range", "bytes=0-1023")
			req.Header.Set("If-None-Match", "*")
			resp, err := public.Client().Do(req)
			if err != nil {
				completed <- download{err: err}
				return
			}
			defer resp.Body.Close()
			data, err := io.ReadAll(resp.Body)
			completed <- download{resp.StatusCode, data, err}
		}()
	}
	close(start)
	statuses := map[int]int{}
	for range 2 {
		got := <-completed
		statuses[got.status]++
		if got.err != nil || (got.status == http.StatusOK && !bytes.Equal(got.data, pdf)) {
			t.Fatalf("download status %d, received %d bytes, error %v", got.status, len(got.data), got.err)
		}
	}
	if statuses[http.StatusOK] != 1 || statuses[http.StatusNotFound] != 1 || fullGets.Load() != 1 {
		t.Fatalf("redemption winners: %v, backend GETs: %d", statuses, fullGets.Load())
	}

	expired, invalidated := createTestLink(t, a), createTestLink(t, a)
	mu.Lock()
	grant := grants[expired]
	grant.ExpiresAt = time.Now()
	grants[expired] = grant
	mu.Unlock()
	for _, target := range []string{path, expired, invalidated} {
		if target == invalidated {
			invalid.Store(true)
		}
		w := httptest.NewRecorder()
		a.ServeHTTP(w, httptest.NewRequest(http.MethodHead, target, nil))
		if w.Code != http.StatusNotFound || w.Body.String() != "404 page not found\n" {
			t.Fatalf("got %d %q", w.Code, w.Body.String())
		}
	}
}

func writeTestAttachmentMetadata(w http.ResponseWriter, size int) {
	w.Header().Set("Content-Length", strconv.Itoa(size))
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": "Original résumé.pdf"}))
}

func TestAdapterAuthorityAndReadOnlyTools(t *testing.T) {
	a := makeTestAdapter(t, func(http.ResponseWriter, *http.Request) {
		t.Error("tool listing or refusal reached the daemon")
	}, false, "source.example.com")
	for _, tc := range []struct {
		token, origin string
		status        int
	}{
		{"", "", http.StatusUnauthorized},
		{testBackendToken, "", http.StatusUnauthorized},
		{testPublicToken, "https://bad.example.com", http.StatusForbidden},
		{testPublicToken, testOrigin, http.StatusOK},
	} {
		w := httptest.NewRecorder()
		req := adapterMCPRequest("tools/list", nil, tc.token)
		if tc.origin != "" {
			req.Header.Set("Origin", tc.origin)
		}
		a.ServeHTTP(w, req)
		if w.Code != tc.status {
			t.Fatalf("got %d, want %d", w.Code, tc.status)
		}
	}
	if tools := callAdapter(t, a, "tools/list", nil).Tools; len(tools) != 1 || tools[0].Name != "create_media_link" {
		t.Fatalf("unexpected tools in read-only mode: %+v", tools)
	}
	if tools := callAdapter(t, makeTestAdapter(t, func(http.ResponseWriter, *http.Request) {}, true, ""), "tools/list", nil).Tools; len(tools) != 1 {
		t.Fatalf("unexpected tools without source hosts: %+v", tools)
	}
}

func TestAdapterBusyDaemonKeepsMediaGrant(t *testing.T) {
	var gets atomic.Int32
	a := makeTestAdapter(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost:
			_ = json.NewEncoder(w).Encode(MediaGrant{
				ID: transferID(), Filename: "Original résumé.pdf", Size: 1, ExpiresAt: time.Now().Add(GrantTTL),
			})
		case http.MethodGet:
			switch gets.Add(1) {
			case 1:
				http.Error(w, "busy", http.StatusServiceUnavailable)
			case 2:
				writeTestAttachmentMetadata(w, 1)
				_, _ = w.Write([]byte{1})
			default:
				http.NotFound(w, r)
			}
		}
	}, false, "")
	path := createTestLink(t, a)
	for _, want := range []int{http.StatusServiceUnavailable, http.StatusOK, http.StatusNotFound} {
		w := httptest.NewRecorder()
		a.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		if w.Code != want {
			t.Fatalf("GET returned %d, wanted %d", w.Code, want)
		}
	}
	if gets.Load() != 3 {
		t.Errorf("got %d private GETs, wanted 3", gets.Load())
	}
}

func TestAdapterLinkCapacitySurvivesEitherRestart(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "attachment.pdf")
	wa := backendTestClient{media: port.PreparedTransferMedia{
		Filename: "Original résumé.pdf", Size: 1,
		Check: func(ctx context.Context) error { return ctx.Err() },
		Open:  func(context.Context) (*os.File, error) { return os.Open(path) },
	}}
	var privateHandler atomic.Value
	privateHandler.Store(NewBackend(wa, testBackendToken, root, false))
	private := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		privateHandler.Load().(http.Handler).ServeHTTP(w, r)
	}))
	defer private.Close()

	fill := func(a *adapter) string {
		t.Helper()
		existing := ""
		for range maxLinks {
			existing = createTestLink(t, a)
		}
		result := callAdapter(t, a, "tools/call", map[string]any{
			"name": "create_media_link", "arguments": MediaRequest{ChatJID: "chat", MessageID: "msg"},
		})
		if !result.IsError || len(result.Content) != 1 || !strings.Contains(result.Content[0].Text, "limit reached") {
			t.Fatalf("backend did not enforce pending cap: %+v", result)
		}
		return existing
	}
	assertInvalid := func(a *adapter, old string) {
		t.Helper()
		w := httptest.NewRecorder()
		a.ServeHTTP(w, httptest.NewRequest(http.MethodHead, old, nil))
		if w.Code != http.StatusNotFound {
			t.Fatalf("old link survived restart: %d", w.Code)
		}
	}

	a := testAdapterForBackend(t, private.URL, false, "")
	old := fill(a)
	a = testAdapterForBackend(t, private.URL, false, "")
	assertInvalid(a, old)
	old = fill(a)
	privateHandler.Store(NewBackend(wa, testBackendToken, root, false))
	assertInvalid(a, old)
	createTestLink(t, a)
}

func TestAdapterStreamLimit(t *testing.T) {
	streamStarted := make(chan struct{}, 2)
	release := make(chan struct{})
	grants := sync.Map{}
	a := makeTestAdapter(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost:
			grant := MediaGrant{
				ID: transferID(), Filename: "Original résumé.pdf", Size: 1, ExpiresAt: time.Now().Add(GrantTTL),
			}
			grants.Store(MediaPath+"/"+grant.ID, true)
			_ = json.NewEncoder(w).Encode(grant)
		case http.MethodGet:
			grants.Delete(r.URL.Path)
			writeTestAttachmentMetadata(w, 1)
			streamStarted <- struct{}{}
			select {
			case <-r.Context().Done():
			case <-release:
				_, _ = w.Write([]byte{1})
			}
		case http.MethodHead:
			if _, ok := grants.Load(r.URL.Path); !ok {
				http.NotFound(w, r)
				return
			}
			writeTestAttachmentMetadata(w, 1)
		}
	}, false, "")
	defer close(release)
	paths := []string{createTestLink(t, a), createTestLink(t, a), createTestLink(t, a)}
	for _, path := range paths[:2] {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			a.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(ctx, http.MethodGet, path, nil))
		}()
	}
	for range 2 {
		select {
		case <-streamStarted:
		case <-time.After(2 * time.Second):
			t.Fatal("expected two requests to start streaming")
		}
	}
	for path, want := range map[string]int{paths[2]: http.StatusTooManyRequests, paths[0]: http.StatusNotFound} {
		w := httptest.NewRecorder()
		a.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		if w.Code != want {
			t.Fatalf("stream cap returned %d, wanted %d", w.Code, want)
		}
	}
	if _, ok := grants.Load(paths[2]); !ok {
		t.Fatal("over-cap request spent the link")
	}
}

func TestAdapterHidesImportAfterReadOnlyDaemonRestart(t *testing.T) {
	root := t.TempDir()
	wa := backendTestClient{}
	var privateHandler atomic.Value
	privateHandler.Store(NewBackend(wa, testBackendToken, root, true))
	private := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != CapabilitiesPath {
			t.Errorf("filtered tool made a backend operation: %s", r.URL.Path)
		}
		privateHandler.Load().(http.Handler).ServeHTTP(w, r)
	}))
	defer private.Close()

	a := testAdapterForBackend(t, private.URL, true, "source.example.com")
	if tools := callAdapter(t, a, "tools/list", nil).Tools; len(tools) != 2 {
		t.Fatalf("unexpected writable tools: %+v", tools)
	}
	privateHandler.Store(NewBackend(wa, testBackendToken, root, false))
	if tools := callAdapter(t, a, "tools/list", nil).Tools; len(tools) != 1 || tools[0].Name != "create_media_link" {
		t.Fatalf("unexpected read-only tools: %+v", tools)
	}
	w := httptest.NewRecorder()
	a.ServeHTTP(w, adapterMCPRequest("tools/call", map[string]any{
		"name": urlImportTool, "arguments": urlImportRequest{
			ImportRequest: ImportRequest{Recipient: "1234567890"}, SourceURL: "https://source.example.com/report.pdf",
		},
	}, testPublicToken))
	if !strings.Contains(w.Body.String(), "not found") {
		t.Fatalf("direct call to hidden tool returned %d %q", w.Code, w.Body.String())
	}
}

// Embed enough padding inside the content stream to exercise a genuine PDF
// handoff above the existing 5 MiB inline boundary.
func largeAdapterPDF() []byte {
	var pdf bytes.Buffer
	pdf.WriteString("%PDF-1.7\n")
	objects := []string{
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 200 200] /Contents 4 0 R >>",
	}
	padding := strings.Repeat("% PDF attachment fixture\n", 240000)
	objects = append(objects, fmt.Sprintf("<< /Length %d >>\nstream\n%sendstream", len(padding), padding))
	offsets := make([]int, len(objects))
	for i, body := range objects {
		offsets[i] = pdf.Len()
		fmt.Fprintf(&pdf, "%d 0 obj\n%s\nendobj\n", i+1, body)
	}
	xref := pdf.Len()
	fmt.Fprintf(&pdf, "xref\n0 %d\n0000000000 65535 f \n", len(offsets)+1)
	for _, offset := range offsets {
		fmt.Fprintf(&pdf, "%010d 00000 n \n", offset)
	}
	fmt.Fprintf(&pdf, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(offsets)+1, xref)
	return pdf.Bytes()
}
