package security

import (
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
)

func OriginAuthority(raw string) (scheme, authority string) {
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
	return u.Scheme, CanonicalAuthority(u.Host, defaultPort)
}

func CanonicalAuthority(raw, defaultPort string) string {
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
