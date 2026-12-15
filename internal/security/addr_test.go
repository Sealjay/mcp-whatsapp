package security

import (
	"net/netip"
	"strings"
	"testing"
)

func TestIsPublicAddr(t *testing.T) {
	for _, arg := range strings.Fields("10.0.0.20 127.0.0.1 169.254.169.254 ::1 ::ffff:127.0.0.1 100.64.0.1 192.0.2.1 198.18.0.12 0.1.0.1 224.1.1.1 240.0.0.1 fc00::1 2001:db8::1 64:ff9b::a00:1 2002:7f00:1:: fe80::1%en0 3fff::1") {
		if IsPublicAddr(netip.MustParseAddr(arg)) {
			t.Errorf("nonpublic address accepted: %s", arg)
		}
	}
	for _, arg := range strings.Fields("8.8.8.8 2606:4700:4700::1111 ::ffff:8.8.8.8") {
		if !IsPublicAddr(netip.MustParseAddr(arg)) {
			t.Errorf("public address refused: %s", arg)
		}
	}
}
