package client

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	waProto "go.mau.fi/whatsmeow/binary/proto"

	"github.com/sealjay/mcp-whatsapp/internal/security"
	"github.com/sealjay/mcp-whatsapp/internal/store"
)

// loopbackPreviewer reaches httptest servers, which listen on loopback; every
// other non-public address is still refused.
func loopbackPreviewer() *linkPreviewer {
	return newLinkPreviewer(func(addr netip.Addr) bool { return addr.IsLoopback() || security.IsPublicAddr(addr) })
}

func TestFirstURL(t *testing.T) {
	cases := []struct{ in, want string }{
		{"no link here", ""},
		{"ftp://example.com/file", ""},
		{"see https://example.com/a?b=c#d now", "https://example.com/a?b=c#d"},
		{"HTTP://Example.com/Path", "HTTP://Example.com/Path"},
		{"end of sentence https://example.com/page.", "https://example.com/page"},
		{"list: https://example.com/x, then more", "https://example.com/x"},
		{"(see https://example.com/x)", "https://example.com/x"},
		{"https://en.wikipedia.org/wiki/Go_(programming_language)", "https://en.wikipedia.org/wiki/Go_(programming_language)"},
		{"<https://example.com/angle>", "https://example.com/angle"},
		{"first http://a.example/1 second https://b.example/2", "http://a.example/1"},
		{"https://", ""},
	}
	for _, tc := range cases {
		if got := firstURL(tc.in); got != tc.want {
			t.Errorf("firstURL(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

const ogFixture = `<!DOCTYPE html>
<html><head>
<meta charset="utf-8">
<title>Fallback title</title>
<meta content="Caf&eacute; &amp; Bar" property="og:title" />
<meta property='og:description' content='A   place
  to sit.'>
<meta name="description" content="Plain description">
<meta property="og:image" content="/img/card.png">
<meta property="og:title" content="Second og:title is ignored">
</head>
<body><meta property="og:title" content="Body tag is ignored"><title>Not this</title></body></html>`

func TestParsePreview_OpenGraph(t *testing.T) {
	base, _ := url.Parse("https://example.com/articles/1")
	pv := parsePreview([]byte(ogFixture), base)
	if pv.Title != "Café & Bar" {
		t.Errorf("Title = %q, want %q", pv.Title, "Café & Bar")
	}
	if pv.Description != "A place to sit." {
		t.Errorf("Description = %q, want %q", pv.Description, "A place to sit.")
	}
	if pv.ImageURL != "https://example.com/img/card.png" {
		t.Errorf("ImageURL = %q, want the og:image resolved against the page", pv.ImageURL)
	}
}

func TestParsePreview_Fallbacks(t *testing.T) {
	page := `<html><HEAD><TITLE>
  Only a title </TITLE><meta name="Description" content="Meta description"></HEAD></html>`
	pv := parsePreview([]byte(page), nil)
	if pv.Title != "Only a title" || pv.Description != "Meta description" || pv.ImageURL != "" {
		t.Errorf("parsePreview = %+v, want title and meta description fallbacks and no image", pv)
	}

	long := `<meta property="og:title" content="` + strings.Repeat("x", 500) + `">` +
		`<meta property="og:image" content="javascript:alert(1)">`
	pv = parsePreview([]byte(long), &url.URL{Scheme: "https", Host: "example.com"})
	if n := len([]rune(pv.Title)); n != linkPreviewTitleMax {
		t.Errorf("long title has %d runes, want %d", n, linkPreviewTitleMax)
	}
	if pv.ImageURL != "" {
		t.Errorf("non-http og:image accepted: %q", pv.ImageURL)
	}
}

// TestLinkPreview_RefusesPrivateAddress checks the production address policy
// at connection time: the loopback httptest server must never see a request,
// neither directly nor through a redirect from an allowed host.
func TestLinkPreview_RefusesPrivateAddress(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(ogFixture))
	}))
	defer srv.Close()

	_, err := newLinkPreviewer(security.IsPublicAddr).build(context.Background(), "look "+srv.URL+"/")
	if !errors.Is(err, errLinkPreviewRefusedAddr) {
		t.Fatalf("build against loopback: err = %v, want refused address", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("loopback server received %d requests", hits.Load())
	}

	// A redirect is checked again: loopback is allowed here, a private
	// address behind a redirect is not.
	redirector := httptest.NewServer(http.RedirectHandler("http://10.0.0.1:9/admin", http.StatusFound))
	defer redirector.Close()
	_, err = loopbackPreviewer().build(context.Background(), redirector.URL+"/go")
	if !errors.Is(err, errLinkPreviewRefusedAddr) {
		t.Fatalf("redirect to a private address: err = %v, want refused address", err)
	}

	_, err = loopbackPreviewer().build(context.Background(), "http://user:pass@"+strings.TrimPrefix(srv.URL, "http://")+"/")
	if err == nil {
		t.Fatal("URL with credentials was fetched")
	}
	if hits.Load() != 0 {
		t.Fatalf("server received %d requests, want 0", hits.Load())
	}
}

func TestMakeThumbnail_PixelCap(t *testing.T) {
	encode := func(w, h int) []byte {
		var buf bytes.Buffer
		if err := png.Encode(&buf, image.NewGray(image.Rect(0, 0, w, h))); err != nil {
			t.Fatal(err)
		}
		return buf.Bytes()
	}
	if _, err := makeThumbnail(encode(1920, 1080)); err != nil {
		t.Errorf("1920x1080: %v, want a thumbnail", err)
	}
	for _, size := range [][2]int{{2049, 1024}, {1 << 20, 3}, {3, 1 << 20}} {
		if _, err := makeThumbnail(encode(size[0], size[1])); err == nil {
			t.Errorf("%dx%d: decoded, want refused before decoding", size[0], size[1])
		}
	}
}

func testPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.NRGBA{R: uint8(x), G: uint8(y), B: 200, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestLinkPreview_BuildsMessage(t *testing.T) {
	pngData := testPNG(t, 400, 300)
	var gotUA, gotCookie atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotUA.Store(r.Header.Get("User-Agent"))
		gotCookie.Store(r.Header.Get("Cookie"))
		switch r.URL.Path {
		case "/start":
			http.SetCookie(w, &http.Cookie{Name: "session", Value: "secret"})
			http.Redirect(w, r, "/articles/1", http.StatusMovedPermanently)
		case "/articles/1":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(ogFixture))
		case "/img/card.png":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(pngData)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	text := "Have a look: " + srv.URL + "/start."
	ext, err := loopbackPreviewer().build(context.Background(), text)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	if ext.GetText() != text {
		t.Errorf("Text = %q, want the full message %q", ext.GetText(), text)
	}
	if want := srv.URL + "/start"; ext.GetMatchedText() != want {
		t.Errorf("MatchedText = %q, want %q", ext.GetMatchedText(), want)
	}
	if ext.GetTitle() != "Café & Bar" || ext.GetDescription() != "A place to sit." {
		t.Errorf("Title/Description = %q / %q", ext.GetTitle(), ext.GetDescription())
	}
	if ext.PreviewType == nil || ext.GetPreviewType() != waProto.ExtendedTextMessage_NONE {
		t.Errorf("PreviewType = %v, want NONE", ext.PreviewType)
	}
	thumb := ext.GetJPEGThumbnail()
	if len(thumb) == 0 || len(thumb) > linkPreviewThumbMax {
		t.Fatalf("JPEGThumbnail is %d bytes", len(thumb))
	}
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(thumb))
	if err != nil {
		t.Fatalf("thumbnail is not a JPEG: %v", err)
	}
	if cfg.Width != 100 || cfg.Height != 75 {
		t.Errorf("thumbnail is %dx%d, want 100x75", cfg.Width, cfg.Height)
	}
	if ua, _ := gotUA.Load().(string); ua != linkPreviewUserAgent {
		t.Errorf("User-Agent = %q, want %q", ua, linkPreviewUserAgent)
	}
	if c, _ := gotCookie.Load().(string); c != "" {
		t.Errorf("a cookie was sent back: %q", c)
	}
}

func TestPreviewMessage_YouTubeIsVideo(t *testing.T) {
	for raw, want := range map[string]bool{
		"https://www.youtube.com/watch?v=x": true,
		"https://youtu.be/x":                true,
		"https://m.youtube.com/watch?v=x":   true,
		"https://notyoutube.com/x":          false,
	} {
		u, _ := url.Parse(raw)
		if got := isYouTube(u); got != want {
			t.Errorf("isYouTube(%s) = %v, want %v", raw, got, want)
		}
	}
	ext := previewMessage("watch https://youtu.be/x", "https://youtu.be/x", linkPreview{Title: "Video", Video: true})
	if ext.GetPreviewType() != waProto.ExtendedTextMessage_VIDEO || ext.Description != nil || ext.JPEGThumbnail != nil {
		t.Errorf("previewMessage = %v, want VIDEO with only a title", ext)
	}
}

// TestTextLinkPreview_FallsBack covers the send path's decision: every
// failure, and every switch that is off, yields nil so the text goes out as a
// plain Conversation, and a slow page costs at most the timeout.
func TestTextLinkPreview_FallsBack(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		switch r.URL.Path {
		case "/slow":
			select {
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
			}
		case "/plain":
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte("<title>not html</title>"))
		case "/notags":
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte("<html><body>hi</body></html>"))
		case "/ok":
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(ogFixture))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := newClientWithStore(t, nil)
	c.linkPreview = loopbackPreviewer()
	c.linkPreview.timeout = 300 * time.Millisecond
	ctx := context.Background()
	text := func(path string) SendMediaOptions {
		return SendMediaOptions{Caption: "see " + srv.URL + path, linkPreview: true}
	}

	for _, path := range []string{"/slow", "/plain", "/notags", "/missing"} {
		start := time.Now()
		if ext := c.textLinkPreview(ctx, text(path)); ext != nil {
			t.Errorf("%s: got a preview, want plain text", path)
		}
		if d := time.Since(start); d > 2*time.Second {
			t.Errorf("%s: took %s, want at most about the timeout", path, d)
		}
	}
	if ext := c.textLinkPreview(ctx, text("/ok")); ext == nil || ext.GetTitle() != "Café & Bar" {
		t.Fatalf("/ok: preview = %v, want one", ext)
	}

	before := hits.Load()
	off := text("/ok")
	off.linkPreview = false
	if c.textLinkPreview(ctx, off) != nil {
		t.Error("link_preview=false still produced a preview")
	}
	media := text("/ok")
	media.MediaPath = "photo.jpg"
	if c.textLinkPreview(ctx, media) != nil {
		t.Error("a media caption produced a preview")
	}
	if c.textLinkPreview(ctx, SendMediaOptions{Caption: "no link", linkPreview: true}) != nil {
		t.Error("text without a URL produced a preview")
	}
	if n := hits.Load() - before; n != 0 {
		t.Errorf("switched-off sends fetched %d times, want 0", n)
	}
}

// TestNew_LinkPreviewsOptIn checks the daemon switch end to end through New:
// by default a text send with a URL stays plain and the page is never fetched;
// with LinkPreviewsEnabled the client builds the preview card.
func TestNew_LinkPreviewsOptIn(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(ogFixture))
	}))
	defer srv.Close()
	opts := SendMediaOptions{Caption: "see " + srv.URL + "/", linkPreview: true}

	newClient := func(enabled bool) *Client {
		t.Helper()
		dir := t.TempDir()
		st, err := store.Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = st.Close() })
		c, err := New(context.Background(), Config{Store: st, StoreDir: dir, LinkPreviewsEnabled: enabled})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.deviceContainer.Close() })
		return c
	}
	ctx := context.Background()

	off := newClient(false)
	if off.linkPreview != nil {
		t.Fatal("default config built a link previewer")
	}
	if ext := off.textLinkPreview(ctx, opts); ext != nil {
		t.Errorf("default config: got a preview, want plain text")
	}
	if n := hits.Load(); n != 0 {
		t.Errorf("default config fetched the page %d times, want 0", n)
	}

	on := newClient(true)
	if on.linkPreview == nil {
		t.Fatal("LinkPreviewsEnabled did not build a link previewer")
	}
	on.linkPreview.http = loopbackPreviewer().http
	ext := on.textLinkPreview(ctx, opts)
	if ext == nil || ext.GetTitle() != "Café & Bar" || ext.GetMatchedText() != srv.URL+"/" {
		t.Fatalf("enabled: preview = %v, want the fixture card", ext)
	}
}
