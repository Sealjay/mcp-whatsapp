package mcp

import (
	"strings"
	"testing"
)

func TestSendMessageKeyPresence(t *testing.T) {
	h := newAllowlistHarness(t)
	args := map[string]any{"recipient": allowedDM, "message": "synthetic message"}
	if text, _ := h.call("send_message", args); strings.Contains(text, `"Outcome"`) {
		t.Fatalf("unkeyed result changed: %s", text)
	}
	for _, id := range []any{nil, "", "  ", "\n", strings.Repeat("a", 129)} {
		args["client_message_id"] = id
		text, _ := h.call("send_message", args)
		if !strings.Contains(text, "client_message_id") || !strings.Contains(text, "refused") {
			t.Errorf("invalid key entered the normal send path: %s", text)
		}
	}
	args["client_message_id"] = "offline"
	if text, _ := h.call("send_message", args); !strings.Contains(text, "refused") {
		t.Fatalf("unpaired keyed send: %s", text)
	}
	args["recipient"] = blockedDM
	if text, failed := h.call("send_message", args); !failed || strings.Contains(text, `"Outcome"`) {
		t.Fatalf("access policy did not run before replay: %s", text)
	}
}
