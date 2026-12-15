package security

import (
	"net"
	"net/netip"
	"strings"
)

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

func IsPublicAddr(addr netip.Addr) bool {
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

// IsLoopbackHost is a syntactic check. Only localhost and loopback literals
// qualify, never other names that happen to resolve to loopback today.
func IsLoopbackHost(host string) bool {
	return strings.EqualFold(host, "localhost") || isLoopbackIP(host)
}
func isLoopbackIP(host string) bool { return net.ParseIP(host).IsLoopback() }

// IsLoopbackLiteral excludes DNS names so the bind and dial cannot resolve
// differently after configuration is checked.
func IsLoopbackLiteral(addr string) bool {
	host, port, err := net.SplitHostPort(addr)
	return err == nil && port != "" && isLoopbackIP(host)
}

// IsLoopbackBind reports whether addr's host resolves to a loopback IP.
// Hostnames (including "localhost") are resolved via DNS; all returned
// addresses must be loopback for the check to pass. Non-loopback binds
// require -allow-remote.
func IsLoopbackBind(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	// If it parses directly as an IP, check without DNS.
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback()
	}
	// Resolve hostname and require every address to be loopback.
	addrs, err := net.LookupHost(host)
	if err != nil || len(addrs) == 0 {
		return false
	}
	for _, a := range addrs {
		if !isLoopbackIP(a) {
			return false
		}
	}
	return true
}
