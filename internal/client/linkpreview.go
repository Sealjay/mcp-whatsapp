package client

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"html"
	"image"
	"image/color"
	_ "image/gif" // register the GIF decoder for og:image thumbnails
	"image/jpeg"
	_ "image/png" // register the PNG decoder for og:image thumbnails
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"google.golang.org/protobuf/proto"

	waProto "go.mau.fi/whatsmeow/binary/proto"
)

// Link previews: when an outgoing text contains an http(s) URL, the daemon
// fetches that page once, reads its Open Graph tags and sends the text as an
// ExtendedTextMessage carrying a title, description and inline JPEG
// thumbnail, the way a phone does. Any failure falls back to plain text.
const (
	linkPreviewTimeout      = 5 * time.Second
	linkPreviewMaxBytes     = 1 << 20
	linkPreviewMaxRedirects = 3
	linkPreviewMaxPixels    = 2 << 20 // about 2 megapixels; 1920x1080 fits
	linkPreviewThumbWidth   = 100
	linkPreviewThumbHeight  = 200
	linkPreviewThumbMax     = 64 << 10
	linkPreviewTitleMax     = 200
	linkPreviewDescMax      = 300
	linkPreviewUserAgent    = "whatsapp-mcp link preview"
)

var errLinkPreviewRefusedAddr = errors.New("link preview: refused non-public address")

// linkPreviewer fetches pages and images for link previews. Its HTTP client
// keeps no cookies, ignores proxy settings, and refuses to connect to any
// address allowAddr rejects, checked on the resolved IP of every connection
// (redirects included), so DNS answers cannot point it at the local network.
type linkPreviewer struct {
	http    *http.Client
	timeout time.Duration
}

// newLinkPreviewer returns a previewer whose connections must pass allowAddr.
// Production passes security.IsPublicAddr; tests pass a looser check so
// httptest servers on loopback are reachable.
func newLinkPreviewer(allowAddr func(netip.Addr) bool) *linkPreviewer {
	dialer := &net.Dialer{
		Timeout: linkPreviewTimeout,
		// Control sees the resolved IP:port of each connection attempt.
		Control: func(_, address string, _ syscall.RawConn) error {
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return err
			}
			addr, err := netip.ParseAddr(host)
			if err != nil || !allowAddr(addr) {
				return errLinkPreviewRefusedAddr
			}
			return nil
		},
	}
	transport := &http.Transport{
		DialContext:           dialer.DialContext,
		ForceAttemptHTTP2:     true,
		TLSHandshakeTimeout:   linkPreviewTimeout,
		ResponseHeaderTimeout: linkPreviewTimeout,
		MaxIdleConns:          4,
		IdleConnTimeout:       30 * time.Second,
	}
	return &linkPreviewer{
		http: &http.Client{
			Transport: transport,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) > linkPreviewMaxRedirects {
					return errors.New("link preview: too many redirects")
				}
				return checkPreviewURL(req.URL)
			},
		},
		timeout: linkPreviewTimeout,
	}
}

// checkPreviewURL allows only http and https URLs without credentials.
func checkPreviewURL(u *url.URL) error {
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("link preview: scheme %q not allowed", u.Scheme)
	}
	if u.User != nil {
		return errors.New("link preview: URL carries credentials")
	}
	if u.Hostname() == "" {
		return errors.New("link preview: URL has no host")
	}
	return nil
}

var previewURLRe = regexp.MustCompile(`(?i)\bhttps?://[^\s<>"]+`)

// firstURL returns the first http(s) URL in text exactly as it appears there,
// minus trailing sentence punctuation and an unbalanced closing bracket.
func firstURL(text string) string {
	raw := previewURLRe.FindString(text)
	for raw != "" {
		last := raw[len(raw)-1]
		switch {
		case strings.IndexByte(".,;:!?'*", last) >= 0:
			raw = raw[:len(raw)-1]
		case last == ')' && strings.Count(raw, "(") < strings.Count(raw, ")"),
			last == ']' && strings.Count(raw, "[") < strings.Count(raw, "]"):
			raw = raw[:len(raw)-1]
		default:
			return raw
		}
	}
	return ""
}

// linkPreview is the metadata read from a page.
type linkPreview struct {
	Title       string
	Description string
	ImageURL    string
	Thumbnail   []byte
	Video       bool
}

// build fetches the first URL in text and returns the ExtendedTextMessage to
// send instead of a plain Conversation. It returns an error, and the caller
// sends plain text, when the text has no URL or no usable preview within the
// timeout. The thumbnail is best effort: a card without one is still sent.
func (p *linkPreviewer) build(ctx context.Context, text string) (*waProto.ExtendedTextMessage, error) {
	matched := firstURL(text)
	if matched == "" {
		return nil, errors.New("link preview: no URL")
	}
	pageURL, err := url.Parse(matched)
	if err != nil {
		return nil, fmt.Errorf("link preview: parse URL: %w", err)
	}
	if err := checkPreviewURL(pageURL); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()

	body, ctype, finalURL, _, err := p.get(ctx, pageURL, "text/html,application/xhtml+xml;q=0.9,*/*;q=0.5")
	if err != nil {
		return nil, err
	}
	if mt, _, _ := mime.ParseMediaType(ctype); mt != "text/html" && mt != "application/xhtml+xml" {
		return nil, fmt.Errorf("link preview: page is %q, not HTML", mt)
	}
	pv := parsePreview(body, finalURL)
	if pv.Title == "" && pv.Description == "" {
		return nil, errors.New("link preview: page has no title or description")
	}
	pv.Video = isYouTube(pageURL) || isYouTube(finalURL)
	if pv.ImageURL != "" {
		if imgURL, err := url.Parse(pv.ImageURL); err == nil {
			if data, _, _, truncated, err := p.get(ctx, imgURL, "image/jpeg,image/png,image/gif,image/*;q=0.8"); err == nil && !truncated {
				pv.Thumbnail, _ = makeThumbnail(data)
			}
		}
	}
	return previewMessage(text, matched, pv), nil
}

// get fetches u with the previewer's limits. It returns at most
// linkPreviewMaxBytes of the body, reporting truncated when it was longer.
func (p *linkPreviewer) get(ctx context.Context, u *url.URL, accept string) (body []byte, contentType string, final *url.URL, truncated bool, err error) {
	if err := checkPreviewURL(u); err != nil {
		return nil, "", nil, false, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, "", nil, false, err
	}
	req.Header.Set("User-Agent", linkPreviewUserAgent)
	req.Header.Set("Accept", accept)
	resp, err := p.http.Do(req)
	if err != nil {
		return nil, "", nil, false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, "", nil, false, fmt.Errorf("link preview: HTTP %d", resp.StatusCode)
	}
	body, err = io.ReadAll(io.LimitReader(resp.Body, linkPreviewMaxBytes+1))
	if err != nil {
		return nil, "", nil, false, err
	}
	if len(body) > linkPreviewMaxBytes {
		body, truncated = body[:linkPreviewMaxBytes], true
	}
	return body, resp.Header.Get("Content-Type"), resp.Request.URL, truncated, nil
}

func isYouTube(u *url.URL) bool {
	if u == nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	return host == "youtu.be" || host == "youtube.com" || strings.HasSuffix(host, ".youtube.com")
}

// previewMessage assembles the ExtendedTextMessage for text with preview pv.
// matched is the URL exactly as it appears in text.
func previewMessage(text, matched string, pv linkPreview) *waProto.ExtendedTextMessage {
	previewType := waProto.ExtendedTextMessage_NONE
	if pv.Video {
		previewType = waProto.ExtendedTextMessage_VIDEO
	}
	m := &waProto.ExtendedTextMessage{
		Text:        proto.String(text),
		MatchedText: proto.String(matched),
		PreviewType: previewType.Enum(),
	}
	if pv.Title != "" {
		m.Title = proto.String(pv.Title)
	}
	if pv.Description != "" {
		m.Description = proto.String(pv.Description)
	}
	if len(pv.Thumbnail) > 0 {
		m.JPEGThumbnail = pv.Thumbnail
	}
	return m
}

var (
	metaTagRe  = regexp.MustCompile(`(?is)<meta\b[^>]*>`)
	htmlAttrRe = regexp.MustCompile(`(?is)([a-z][a-z0-9_:.-]*)\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s"'>]+))`)
	titleTagRe = regexp.MustCompile(`(?is)<title\b[^>]*>(.*?)</title>`)
	headEndRe  = regexp.MustCompile(`(?i)</head\s*>`)
)

// parsePreview reads Open Graph tags from page, falling back to Twitter card
// tags, <title> and the meta description. Relative image URLs resolve
// against base, the page's final URL.
func parsePreview(page []byte, base *url.URL) linkPreview {
	doc := string(page)
	if loc := headEndRe.FindStringIndex(doc); loc != nil {
		doc = doc[:loc[0]]
	}
	meta := map[string]string{}
	for _, tag := range metaTagRe.FindAllString(doc, -1) {
		attrs := map[string]string{}
		for _, m := range htmlAttrRe.FindAllStringSubmatch(tag, -1) {
			name := strings.ToLower(m[1])
			if _, seen := attrs[name]; !seen {
				attrs[name] = m[2] + m[3] + m[4]
			}
		}
		key := strings.ToLower(strings.TrimSpace(attrs["property"]))
		if key == "" {
			key = strings.ToLower(strings.TrimSpace(attrs["name"]))
		}
		content, ok := attrs["content"]
		if key == "" || !ok {
			continue
		}
		if _, seen := meta[key]; !seen {
			meta[key] = content
		}
	}
	pick := func(keys ...string) string {
		for _, k := range keys {
			if v := cleanPreviewText(meta[k], 0); v != "" {
				return v
			}
		}
		return ""
	}

	pv := linkPreview{
		Title:       cleanPreviewText(pick("og:title", "twitter:title"), linkPreviewTitleMax),
		Description: cleanPreviewText(pick("og:description", "twitter:description", "description"), linkPreviewDescMax),
	}
	if pv.Title == "" {
		if m := titleTagRe.FindStringSubmatch(doc); m != nil {
			pv.Title = cleanPreviewText(m[1], linkPreviewTitleMax)
		}
	}
	if img := pick("og:image:secure_url", "og:image", "og:image:url", "twitter:image", "twitter:image:src"); img != "" && base != nil {
		if u, err := base.Parse(img); err == nil && checkPreviewURL(u) == nil {
			pv.ImageURL = u.String()
		}
	}
	return pv
}

// cleanPreviewText unescapes HTML entities, collapses whitespace and caps the
// result at limit runes (0 means no cap). Text that is not valid UTF-8
// (a page in a legacy charset) is dropped rather than sent garbled.
func cleanPreviewText(s string, limit int) string {
	s = strings.Join(strings.Fields(html.UnescapeString(s)), " ")
	if !utf8.ValidString(s) {
		return ""
	}
	if limit > 0 && utf8.RuneCountInString(s) > limit {
		r := []rune(s)
		s = strings.TrimSpace(string(r[:limit-1])) + "…"
	}
	return s
}

// makeThumbnail decodes a JPEG, PNG or GIF and returns a small JPEG at most
// linkPreviewThumbWidth wide (and linkPreviewThumbHeight tall). Transparent
// areas are flattened onto white.
func makeThumbnail(data []byte) ([]byte, error) {
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	// Checked before decoding: the decoder allocates the full image.
	if cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > linkPreviewMaxPixels/cfg.Height {
		return nil, fmt.Errorf("link preview: image is %dx%d", cfg.Width, cfg.Height)
	}
	src, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, downscale(src, linkPreviewThumbWidth, linkPreviewThumbHeight), &jpeg.Options{Quality: 75}); err != nil {
		return nil, err
	}
	if buf.Len() > linkPreviewThumbMax {
		return nil, fmt.Errorf("link preview: thumbnail is %d bytes", buf.Len())
	}
	return buf.Bytes(), nil
}

// downscale shrinks src to fit within maxW x maxH, keeping its aspect ratio
// and never enlarging it. Each output pixel averages up to 4x4 evenly spaced
// samples from its source box, so the cost is bounded by the output size.
func downscale(src image.Image, maxW, maxH int) *image.RGBA {
	b := src.Bounds()
	sw, sh := b.Dx(), b.Dy()
	scale := min(float64(maxW)/float64(sw), float64(maxH)/float64(sh), 1)
	dw, dh := max(1, int(float64(sw)*scale+0.5)), max(1, int(float64(sh)*scale+0.5))
	dst := image.NewRGBA(image.Rect(0, 0, dw, dh))
	const samples = 4
	for dy := 0; dy < dh; dy++ {
		y0, y1 := dy*sh/dh, max((dy+1)*sh/dh, dy*sh/dh+1)
		for dx := 0; dx < dw; dx++ {
			x0, x1 := dx*sw/dw, max((dx+1)*sw/dw, dx*sw/dw+1)
			var r, g, bl, n uint64
			for sy := 0; sy < samples; sy++ {
				y := y0 + (y1-y0)*(2*sy+1)/(2*samples)
				for sx := 0; sx < samples; sx++ {
					x := x0 + (x1-x0)*(2*sx+1)/(2*samples)
					cr, cg, cb, ca := src.At(b.Min.X+x, b.Min.Y+y).RGBA()
					// Premultiplied colour over a white background.
					r += uint64(cr + 0xffff - ca)
					g += uint64(cg + 0xffff - ca)
					bl += uint64(cb + 0xffff - ca)
					n++
				}
			}
			dst.SetRGBA(dx, dy, color.RGBA{
				R: uint8(r / n >> 8), G: uint8(g / n >> 8), B: uint8(bl / n >> 8), A: 0xff,
			})
		}
	}
	return dst
}
