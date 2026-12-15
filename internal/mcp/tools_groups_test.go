package mcp

import (
	"strings"
	"testing"
)

func TestGroupSettingsRequireExplicitValues(t *testing.T) {
	h := newAllowlistHarness(t)
	for _, tc := range []struct {
		tool, arg string
		value     any
	}{
		{"set_group_topic", "topic", ""},
		{"set_group_locked", "locked", false},
		{"set_group_announce", "announce_only", false},
	} {
		args := map[string]any{"chat_jid": allowedGroup}
		for _, input := range []string{"missing", "null", "explicit"} {
			expected := tc.arg + " is required"
			switch input {
			case "null":
				args[tc.arg] = nil
			case "explicit":
				args[tc.arg] = tc.value
				expected = "not connected to WhatsApp"
			}
			out, failed := h.call(tc.tool, args)
			if !failed || !strings.Contains(out, expected) {
				t.Errorf("%s %s: got %q, want %q", tc.tool, input, out, expected)
			}
		}
	}
}
