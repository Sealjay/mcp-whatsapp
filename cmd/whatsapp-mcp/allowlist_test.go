package main

import (
	"testing"

	"github.com/sealjay/mcp-whatsapp/internal/security"
)

func TestAllowlistRejectsEmptyConfiguration(t *testing.T) {
	t.Setenv("WHATSAPP_MCP_ALLOWED_CHATS", ";, \n")
	if got := runServe(t.TempDir(), &security.Redactor{}, nil); got != 2 {
		t.Fatalf("empty env: got %d", got)
	}
	t.Setenv("WHATSAPP_MCP_ALLOWED_CHATS", "447700900001")
	if got := runServe(t.TempDir(), &security.Redactor{}, []string{"-allowed-chats="}); got != 2 {
		t.Fatalf("empty flag: got %d", got)
	}
}
