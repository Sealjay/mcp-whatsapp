package transfer

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
)

const sourceSignature = "test%2Fsecret%3D"

func localTLSSource(t *testing.T, hosts string, handler http.HandlerFunc) sourceFetcher {
	t.Helper()
	source := httptest.NewTLSServer(handler)
	t.Cleanup(source.Close)
	fetcher, err := newSourceFetcher(hosts)
	if err != nil {
		t.Fatal(err)
	}
	fetcher.lookupIP = func(_ context.Context, network, host string) ([]netip.Addr, error) {
		if network != "ip" || !strings.HasSuffix(host, ".") {
			t.Errorf("source must resolve absolute DNS names: %s %s", network, host)
		}
		return []netip.Addr{netip.MustParseAddr("8.8.8.8")}, nil
	}
	fetcher.transport.TLSClientConfig = source.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	fetcher.transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if addr != "8.8.8.8:443" {
			t.Errorf("dial got %s instead of validated address", addr)
			return nil, errors.New("test connection refused")
		}
		return (&net.Dialer{}).DialContext(ctx, network, source.Listener.Addr().String())
	}
	return fetcher
}

func TestAdapterURLImportSignedGet(t *testing.T) {
	const signedURL = "https://source.example.com/files/attachment.txt?signature=" + sourceSignature
	const attachment = "Test file contents\n"
	var admissionStatus, uploadStatus, admitted, fetched, sent atomic.Int32
	admissionStatus.Store(http.StatusTooManyRequests)
	uploadStatus.Store(http.StatusOK)
	id := transferID()
	a := makeTestAdapter(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case AdmitPath:
			admitted.Add(1)
			var args ImportRequest
			if err := json.NewDecoder(r.Body).Decode(&args); err != nil ||
				args.Recipient != "1234567890" || args.Caption != "A caption" || !args.ViewOnce || !args.MarkChatRead {
				t.Errorf("invalid admission parameters: %+v (%v)", args, err)
			}
			if status := int(admissionStatus.Load()); status != http.StatusOK {
				w.WriteHeader(status)
				return
			}
			_ = json.NewEncoder(w).Encode(ImportAdmission{ID: id})
		case UploadPath + "/" + id:
			data, err := io.ReadAll(r.Body)
			filename, decodeErr := base64.RawURLEncoding.DecodeString(r.Header.Get("X-Filename"))
			if string(data) != attachment || err != nil || decodeErr != nil || string(filename) != "résumé.txt" {
				t.Errorf("invalid upload body or filename: %q %q %v %v", data, filename, err, decodeErr)
			}
			if status := int(uploadStatus.Load()); status != http.StatusOK {
				w.WriteHeader(status)
				return
			}
			sent.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"Success":true,"Message":"sent","ID":"fake-message-id"}`)
		default:
			t.Errorf("unexpected private request %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}, true, "source.example.com")
	a.fetcher = localTLSSource(t, "source.example.com", func(w http.ResponseWriter, r *http.Request) {
		fetched.Add(1)
		if r.Method != http.MethodGet || r.Host != "source.example.com" || r.TLS.ServerName != "source.example.com" ||
			r.URL.RawQuery != "signature="+sourceSignature ||
			r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" || r.Header.Get("Referer") != "" ||
			r.Header.Get("Proxy-Authorization") != "" {
			t.Errorf("source request was not the expected signed GET: method=%s host=%s SNI=%s",
				r.Method, r.Host, r.TLS.ServerName)
		}
		w.Header().Set("Content-Disposition", `attachment; filename="fallback.txt"; filename*=UTF-8''r%C3%A9sum%C3%A9.txt`)
		_, _ = io.WriteString(w, attachment)
	})
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")

	tools := callAdapter(t, a, "tools/list", nil).Tools
	if len(tools) != 2 {
		t.Fatalf("expected media-link and import tools, got %+v", tools)
	}
	params := map[string]any{
		"name": "send_file_from_url", "arguments": urlImportRequest{
			ImportRequest: ImportRequest{Recipient: "1234567890", Caption: "A caption", ViewOnce: true, MarkChatRead: true},
			SourceURL:     signedURL,
		},
	}
	refused := callAdapter(t, a, "tools/call", params)
	if !refused.IsError || len(refused.Content) != 1 || !strings.Contains(refused.Content[0].Text, "send limit") ||
		fetched.Load() != 0 || sent.Load() != 0 || admitted.Load() != 1 {
		t.Fatalf("refusal should happen before fetch, got %+v, requests %d, sends %d, admissions %d",
			refused, fetched.Load(), sent.Load(), admitted.Load())
	}

	admissionStatus.Store(http.StatusOK)
	success := callAdapter(t, a, "tools/call", params)
	if success.IsError || len(success.Content) != 1 || fetched.Load() != 1 || sent.Load() != 1 || admitted.Load() != 2 {
		t.Fatalf("expected one fetch and send, got %+v, requests %d, sends %d, admissions %d",
			success, fetched.Load(), sent.Load(), admitted.Load())
	}
	var result struct {
		Success bool
		ID      string
	}
	if err := json.Unmarshal([]byte(success.Content[0].Text), &result); err != nil || !result.Success || result.ID != "fake-message-id" {
		t.Fatalf("unexpected send result: %+v (%v)", result, err)
	}

	for _, tc := range []struct {
		status int
		detail string
	}{
		{http.StatusBadRequest, "before sending"},
		{http.StatusForbidden, "disabled sending"},
		{http.StatusConflict, "session changed"},
		{http.StatusRequestEntityTooLarge, "32 MiB"},
		{http.StatusServiceUnavailable, "busy and refused"},
		{http.StatusInternalServerError, "check WhatsApp"},
	} {
		uploadStatus.Store(int32(tc.status))
		result := callAdapter(t, a, "tools/call", params)
		if !result.IsError || len(result.Content) != 1 || !strings.Contains(result.Content[0].Text, tc.detail) || sent.Load() != 1 {
			t.Fatalf("expected upload status %d to report %q with no extra send, got %+v", tc.status, tc.detail, result)
		}
	}

}

func TestSourceRedirectPolicyAndSize(t *testing.T) {
	fetcher := localTLSSource(t, "source.example.com,allowed.example.com,other.example.org",
		func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet || r.Header.Get("Referer") != "" ||
				r.Header.Get("Authorization") != "" || (r.Host != r.TLS.ServerName) {
				t.Error("invalid redirect request headers")
			}
			switch r.URL.Path {
			case "/allowed":
				w.Header().Set("Set-Cookie", "source_secret=do-not-forward")
				w.Header().Set("Location", "https://allowed.example.com/opaque-credential")
				w.WriteHeader(http.StatusTemporaryRedirect)
			case "/unapproved":
				w.Header().Set("Location", "https://source.example.com.unapproved.example/no")
				w.WriteHeader(http.StatusFound)
			case "/private":
				w.Header().Set("Location", "https://127.0.0.1/")
				w.WriteHeader(http.StatusFound)
			case "/downgrade":
				w.Header().Set("Location", "http://source.example.com/result.bin")
				w.WriteHeader(http.StatusFound)
			case "/loop":
				w.Header().Set("Location", "/loop")
				w.WriteHeader(http.StatusFound)
			case "/oversize":
				w.Header().Set("Content-Length", strconv.Itoa(MaxImportBytes+1))
				w.WriteHeader(http.StatusOK)
			case "/partial":
				w.WriteHeader(http.StatusPartialContent)
			case "/encoded":
				w.Header().Set("Content-Encoding", "gzip")
				w.WriteHeader(http.StatusOK)
			case "/opaque-credential":
				if r.Host != "allowed.example.com" || r.Header.Get("Cookie") != "" || r.URL.RawQuery != "" {
					t.Error("redirect preserved an old credential or host")
				}
				w.Header().Set("Content-Type", "application/pdf")
				_, _ = io.WriteString(w, "final attachment")
			default:
				t.Error("unexpected final source request")
				http.NotFound(w, r)
			}
		})
	for _, tc := range []struct {
		path, err string
	}{
		{"/allowed", ""},
		{"/unapproved", "outside the configured allowlist"},
		{"/private", "outside the configured allowlist"},
		{"/downgrade", "must use HTTPS"},
		{"/loop", "three-redirect limit"},
		{"/oversize", "32 MiB"},
		{"/partial", "HTTP 206"},
		{"/encoded", "unencoded attachment"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			u, _ := url.Parse("https://source.example.com" + tc.path + "?signature=" + sourceSignature)
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			resp, filename, err := fetcher.fetch(ctx, u)
			if tc.err != "" {
				if err == nil || !strings.Contains(err.Error(), tc.err) || strings.Contains(err.Error(), sourceSignature) {
					t.Fatalf("want %q without source credentials, got %v", tc.err, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			data, err := io.ReadAll(resp.Body)
			if err != nil || string(data) != "final attachment" || filename != "attachment.pdf" {
				t.Fatalf("unexpected result %q %q %v", data, filename, err)
			}
		})
	}

	wrongCertificate, _ := url.Parse("https://other.example.org/?signature=" + sourceSignature)
	if _, _, err := fetcher.fetch(context.Background(), wrongCertificate); err == nil || strings.Contains(err.Error(), sourceSignature) {
		t.Fatalf("expected a redacted hostname verification failure, got %v", err)
	}
}

func TestSourceRequiresPublicDNSAddresses(t *testing.T) {
	for _, arg := range strings.Fields("10.0.0.20 127.0.0.1 169.254.169.254 ::1 ::ffff:127.0.0.1 100.64.0.1 192.0.2.1 198.18.0.12 0.1.0.1 224.1.1.1 240.0.0.1 fc00::1 2001:db8::1 64:ff9b::a00:1 2002:7f00:1:: fe80::1%en0 3fff::1") {
		if isPublicSourceAddress(netip.MustParseAddr(arg)) {
			t.Errorf("nonpublic address accepted: %s", arg)
		}
	}
	for _, arg := range strings.Fields("8.8.8.8 2606:4700:4700::1111 ::ffff:8.8.8.8") {
		if !isPublicSourceAddress(netip.MustParseAddr(arg)) {
			t.Errorf("public address refused: %s", arg)
		}
	}

	fetcher, err := newSourceFetcher("approved.example.com")
	if err != nil {
		t.Fatal(err)
	}
	fetcher.lookupIP = func(context.Context, string, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("8.8.8.8"), netip.MustParseAddr("::ffff:192.168.0.1")}, nil
	}
	fetcher.transport.DialContext = func(context.Context, string, string) (net.Conn, error) {
		t.Error("mixed public/private answers reached the dialer")
		return nil, errors.New("unexpected dial")
	}
	u, _ := url.Parse("https://approved.example.com/")
	if _, _, err := fetcher.fetch(context.Background(), u); err == nil || !strings.Contains(err.Error(), "public addresses") {
		t.Fatalf("expected DNS refusal, got %v", err)
	}
}

func TestSourceBodyLimit(t *testing.T) {
	for _, tc := range []struct {
		data string
		err  error
	}{
		{"abc", nil},
		{"abcd", nil},
		{"abcde", errSourceTooLarge},
	} {
		body := &sourceBody{reader: strings.NewReader(tc.data), remaining: 4}
		out, err := io.ReadAll(body)
		if want := tc.data[:min(len(tc.data), 4)]; string(out) != want || !errors.Is(err, tc.err) {
			t.Fatalf("got %q, %v; expected %q, %v", out, err, want, tc.err)
		}
	}
}

func TestAdapterURLImportCancellation(t *testing.T) {
	id := transferID()
	uploadStarted, uploadComplete := make(chan struct{}), make(chan error, 1)
	sourceCancelled := make(chan struct{})
	a := makeTestAdapter(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case AdmitPath:
			_ = json.NewEncoder(w).Encode(ImportAdmission{ID: id})
		case UploadPath + "/" + id:
			close(uploadStarted)
			_, err := io.Copy(io.Discard, r.Body)
			uploadComplete <- err
		}
	}, true, "source.example.com")
	a.fetcher = localTLSSource(t, "source.example.com", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "partial response\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
		close(sourceCancelled)
	})

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	importDone := make(chan bool, 1)
	go func() {
		result, err := a.importURL(ctx, mcp.CallToolRequest{}, urlImportRequest{
			ImportRequest: ImportRequest{Recipient: "1234567890"}, SourceURL: "https://source.example.com/hanging",
		})
		importDone <- err == nil && result.IsError
	}()
	select {
	case <-uploadStarted:
	case <-ctx.Done():
		t.Fatal("upload did not start")
	}
	cancel()
	select {
	case failed := <-importDone:
		if !failed {
			t.Fatal("interrupted import was reported as successful")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("import did not return after cancellation")
	}
	select {
	case <-sourceCancelled:
	case <-time.After(2 * time.Second):
		t.Fatal("source GET survived the cancellation")
	}
	select {
	case err := <-uploadComplete:
		if err == nil {
			t.Fatal("daemon saw a complete upload after cancellation")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("daemon upload survived the cancellation")
	}
}
