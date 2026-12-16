package security

import (
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"syscall"
	"time"
)

var ErrAddressRefused = errors.New("connection address refused by policy")

// NewSafeHTTPTransport ignores ambient proxies and checks the resolved address
// at connect time, not just the hostname before DNS resolution. A transport
// performs one request; callers using http.Client must set CheckRedirect.
func NewSafeHTTPTransport(allowAddr func(netip.Addr) bool) *http.Transport {
	d := &net.Dialer{Timeout: 5 * time.Second, Control: func(_, address string, _ syscall.RawConn) error {
		host, _, err := net.SplitHostPort(address)
		if err != nil {
			return err
		}
		ip, err := netip.ParseAddr(host)
		if err != nil || allowAddr == nil || !allowAddr(ip.Unmap()) {
			return ErrAddressRefused
		}
		return nil
	}}
	return &http.Transport{Proxy: nil, DialContext: d.DialContext, TLSHandshakeTimeout: 5 * time.Second, IdleConnTimeout: 30 * time.Second}
}

func RejectRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

func ValidBearer(r *http.Request, token string) bool {
	values := r.Header.Values("Authorization")
	if token == "" || len(values) != 1 {
		return false
	}
	want := sha256.Sum256([]byte("Bearer " + token))
	got := sha256.Sum256([]byte(values[0]))
	return subtle.ConstantTimeCompare(want[:], got[:]) == 1
}
