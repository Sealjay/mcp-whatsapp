package transfer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	fetchTimeout = 30 * time.Second
	maxRedirects = 3
)

var errSourceTooLarge = errors.New("source response exceeds the 32 MiB limit")

type sourceFetcher struct {
	hosts     map[string]struct{}
	lookupIP  func(context.Context, string, string) ([]netip.Addr, error)
	transport *http.Transport
}

func newSourceFetcher(rawHosts string) (sourceFetcher, error) {
	f := sourceFetcher{
		hosts:    make(map[string]struct{}),
		lookupIP: net.DefaultResolver.LookupNetIP,
		transport: &http.Transport{
			DialContext:            (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
			DisableKeepAlives:      true,
			DisableCompression:     true,
			MaxResponseHeaderBytes: 64 << 10,
		},
	}
	if strings.TrimSpace(rawHosts) == "" {
		return f, nil
	}
	for rawHost := range strings.SplitSeq(rawHosts, ",") {
		host := canonicalDNSHost(strings.TrimSpace(rawHost))
		if host == "" {
			return sourceFetcher{}, errors.New("approved source hosts must be comma-separated DNS names")
		}
		f.hosts[host] = struct{}{}
	}
	return f, nil
}

func canonicalDNSHost(raw string) string {
	host := strings.ToLower(strings.TrimSuffix(raw, "."))
	if len(host) > 253 || !strings.Contains(host, ".") {
		return ""
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return ""
	}
	for label := range strings.SplitSeq(host, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return ""
		}
		for i := range len(label) {
			b := label[i]
			if !(b >= 'a' && b <= 'z' || b >= '0' && b <= '9' || b == '-') {
				return ""
			}
		}
	}
	return host
}

func (f sourceFetcher) validate(u *url.URL) (string, error) {
	if u == nil || u.Scheme != "https" || u.User != nil || u.Opaque != "" || u.Fragment != "" {
		return "", errors.New("source_url and redirects must use HTTPS without credentials or fragments")
	}
	host := canonicalDNSHost(u.Hostname())
	if _, ok := f.hosts[host]; !ok {
		return "", errors.New("source host is outside the configured allowlist")
	}
	if u.Port() != "" && u.Port() != "443" || strings.HasSuffix(u.Host, ":") {
		return "", errors.New("source_url and redirects must use HTTPS port 443")
	}
	return host, nil
}

// Go's IsGlobalUnicast permits private and some reserved addresses. Limit
// IPv6 to global-unicast allocations, excluding the special ranges within
// them, and reject special IPv4 space, including shared and benchmark ranges.
// https://www.iana.org/assignments/iana-ipv4-special-registry
// https://www.iana.org/assignments/iana-ipv6-special-registry
var (
	globalIPv6   = netip.MustParsePrefix("2000::/3")
	sourceDenied = []netip.Prefix{
		netip.MustParsePrefix("0.0.0.0/8"),
		netip.MustParsePrefix("100.64.0.0/10"),
		netip.MustParsePrefix("192.0.0.0/24"),
		netip.MustParsePrefix("192.0.2.0/24"),
		netip.MustParsePrefix("192.88.99.0/24"),
		netip.MustParsePrefix("198.18.0.0/15"),
		netip.MustParsePrefix("198.51.100.0/24"),
		netip.MustParsePrefix("203.0.113.0/24"),
		netip.MustParsePrefix("240.0.0.0/4"),
		netip.MustParsePrefix("2001::/23"),
		netip.MustParsePrefix("2001:db8::/32"),
		netip.MustParsePrefix("2002::/16"),
		netip.MustParsePrefix("3fff::/20"),
	}
)

func isPublicSourceAddress(addr netip.Addr) bool {
	addr = addr.Unmap()
	if !addr.IsGlobalUnicast() || addr.IsPrivate() || addr.Zone() != "" || addr.Is6() && !globalIPv6.Contains(addr) {
		return false
	}
	for _, blocked := range sourceDenied {
		if blocked.Contains(addr) {
			return false
		}
	}
	return true
}

// sourceResponse makes a fresh, single GET. The URL keeps its original host
// for the HTTP authority and TLS verification, while DialContext uses only
// the checked numeric addresses. No ambient proxy or cookie jar is applied.
func (f sourceFetcher) sourceResponse(ctx context.Context, u *url.URL) (*http.Response, error) {
	host, err := f.validate(u)
	if err != nil {
		return nil, err
	}
	addresses, err := f.lookupIP(ctx, "ip", host+".")
	if err != nil || len(addresses) == 0 {
		return nil, errors.New("source DNS lookup failed")
	}
	for _, addr := range addresses {
		if !isPublicSourceAddress(addr) {
			return nil, errors.New("source DNS must resolve only to public addresses")
		}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, errors.New("invalid source URL")
	}
	req.Header.Set("Accept-Encoding", "identity")
	transport := f.transport.Clone()
	dial := transport.DialContext
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		_, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, err
		}
		for _, ip := range addresses {
			conn, err := dial(ctx, network, net.JoinHostPort(ip.Unmap().String(), port))
			if err == nil {
				return conn, nil
			}
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
		}
		return nil, errors.New("could not connect to a source address")
	}
	resp, err := transport.RoundTrip(req)
	if err != nil {
		// A transport error can contain a signed URL.
		return nil, errors.New("source GET failed or timed out")
	}
	return resp, nil
}

// fetch returns the open response body; its caller keeps the fetch context
// alive while streaming the body to the daemon.
func (f sourceFetcher) fetch(ctx context.Context, u *url.URL) (*http.Response, string, error) {
	for redirects := 0; ; redirects++ {
		resp, err := f.sourceResponse(ctx, u)
		if err != nil {
			return nil, "", err
		}
		switch resp.StatusCode {
		case http.StatusOK:
			if resp.ContentLength > MaxImportBytes {
				resp.Body.Close()
				return nil, "", errSourceTooLarge
			}
			encoding := resp.Header.Get("Content-Encoding")
			if encoding != "" && !strings.EqualFold(encoding, "identity") {
				resp.Body.Close()
				return nil, "", errors.New("source must provide an unencoded attachment")
			}
			return resp, sourceFilename(resp.Header), nil
		case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
			location, err := u.Parse(resp.Header.Get("Location"))
			resp.Body.Close()
			if redirects >= maxRedirects {
				return nil, "", errors.New("source exceeded the three-redirect limit")
			}
			if resp.Header.Get("Location") == "" || err != nil {
				return nil, "", errors.New("source returned an invalid redirect")
			}
			u = location
		default:
			resp.Body.Close()
			return nil, "", fmt.Errorf("source GET returned HTTP %d", resp.StatusCode)
		}
	}
}

func sourceFilename(headers http.Header) string {
	_, params, _ := mime.ParseMediaType(headers.Get("Content-Disposition"))
	if name := params["filename"]; name != "" && name != "." && name != ".." && name != "/" &&
		len(name) <= 255 && utf8.ValidString(name) {
		return name // The daemon sanitises this before creating its staging file.
	}

	// A signed URL may embed credentials in its path as well as in its query.
	// Derive a generic name from declared media type without copying the path.
	mediaType, _, _ := mime.ParseMediaType(headers.Get("Content-Type"))
	extension := map[string]string{
		"image/jpeg":      ".jpg",
		"image/png":       ".png",
		"image/gif":       ".gif",
		"image/webp":      ".webp",
		"audio/ogg":       ".ogg",
		"video/mp4":       ".mp4",
		"video/avi":       ".avi",
		"video/quicktime": ".mov",
		"application/pdf": ".pdf",
		"text/plain":      ".txt",
	}[mediaType]
	return "attachment" + extension
}

type sourceBody struct {
	reader    io.Reader
	remaining int64
}

func (b *sourceBody) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if b.remaining == 0 {
		var probe [1]byte
		n, err := b.reader.Read(probe[:])
		if n != 0 {
			return 0, errSourceTooLarge
		}
		return 0, err
	}
	if int64(len(p)) > b.remaining {
		p = p[:b.remaining]
	}
	n, err := b.reader.Read(p)
	b.remaining -= int64(n)
	return n, err
}
