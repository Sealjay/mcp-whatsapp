package security

import (
	"context"
	"errors"
	"net/http/httptest"
	"net/netip"
	"testing"
)

func TestSafeTransportChecksActualSocket(t *testing.T) {
	tr := NewSafeHTTPTransport(func(a netip.Addr) bool { return !a.IsLoopback() })
	defer tr.CloseIdleConnections()
	if tr.Proxy != nil {
		t.Fatal("unsafe ambient proxy")
	}
	_, err := tr.DialContext(context.Background(), "tcp", "localhost:443")
	if !errors.Is(err, ErrAddressRefused) {
		t.Fatalf("loopback DNS answer: %v", err)
	}
}
func TestBearerRequiresOneCredential(t *testing.T) {
	r := httptest.NewRequest("GET", "/", nil)
	r.Header.Add("Authorization", "Bearer secret")
	if !ValidBearer(r, "secret") {
		t.Fatal("valid token refused")
	}
	r.Header.Add("Authorization", "Bearer other")
	if ValidBearer(r, "secret") {
		t.Fatal("ambiguous credential accepted")
	}
}
