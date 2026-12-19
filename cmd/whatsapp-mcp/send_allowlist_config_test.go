package main

import "testing"

func TestParseServeConfigSendAllowlist(t *testing.T) {
	t.Setenv("WHATSAPP_MCP_READ_ONLY", "")
	cfg, err := parseServeConfig([]string{"-send-allowed-chats", "+15550000001"})
	if err != nil || len(cfg.sendAllowedChats) != 1 {
		t.Fatalf("cfg=%v err=%v", cfg.sendAllowedChats, err)
	}
	for name, args := range map[string][]string{
		"empty":     {"-send-allowed-chats", ""},
		"read-only": {"-send-allowed-chats", "15550000001", "-read-only"},
		"invalid":   {"-send-allowed-chats", "not a number"},
	} {
		if _, err := parseServeConfig(args); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}

func TestParseServeConfigSendAllowFile(t *testing.T) {
	t.Setenv("WHATSAPP_MCP_READ_ONLY", "")
	cfg, err := parseServeConfig([]string{"-send-allowed-file", "/nonexistent/access.json"})
	if err != nil || cfg.sendAllowedFile != "/nonexistent/access.json" {
		t.Fatalf("file=%q err=%v", cfg.sendAllowedFile, err)
	}
	if _, err := parseServeConfig([]string{"-send-allowed-file", "x", "-read-only"}); err == nil {
		t.Error("read-only: expected an error")
	}
}
