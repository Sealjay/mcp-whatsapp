package main

import (
	"strings"
	"testing"
)

func TestRecoveryChats(t *testing.T) {
	const shop = "447700900321@s.whatsapp.net"
	cases := []struct {
		name     string
		raw      string
		readOnly bool
		allowed  []string
		want     int
		err      string
	}{
		{name: "off", raw: ""},
		{name: "phone digits", raw: "+447700900321", want: 1},
		{name: "read-only", raw: shop, readOnly: true, err: "read-only"},
		{name: "inside allowlist", raw: shop, allowed: []string{shop}, want: 1},
		{name: "outside allowlist", raw: shop, allowed: []string{"447700900999@s.whatsapp.net"}, err: "not in -allowed-chats"},
		{name: "invalid", raw: "not a chat@@", err: "allowed chat"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := recoveryChats(tc.raw, tc.readOnly, tc.allowed)
			if tc.err != "" {
				if err == nil || !strings.Contains(err.Error(), tc.err) {
					t.Fatalf("err = %v, want %q", err, tc.err)
				}
				return
			}
			if err != nil || len(got) != tc.want {
				t.Fatalf("recoveryChats = %v, %v; want %d chats", got, err, tc.want)
			}
		})
	}
}

func TestParseServeConfigRecoveryChats(t *testing.T) {
	cfg, err := parseServeConfig([]string{"-recover-chats", "447700900321"})
	if err != nil {
		t.Fatalf("parseServeConfig: %v", err)
	}
	if len(cfg.recoverChats) != 1 || cfg.recoverChats[0] != "447700900321@s.whatsapp.net" {
		t.Fatalf("recoverChats = %v", cfg.recoverChats)
	}
	if _, err := parseServeConfig([]string{"-read-only", "-recover-chats", "447700900321"}); err == nil || !strings.Contains(err.Error(), "-recover-chats") {
		t.Fatalf("expected -recover-chats rejection in read-only mode, got %v", err)
	}
}
