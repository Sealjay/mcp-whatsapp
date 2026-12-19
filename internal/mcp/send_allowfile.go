package mcp

import (
	"encoding/json"
	"os"
)

// fileChats returns the chats approved in a JSON access file of the form
// {"allowFrom": ["<jid>"], "groups": {"<group jid>": {}}}; other keys are
// ignored. A missing or unreadable file approves nothing. The file belongs to
// whoever manages it and is never written here.
func fileChats(path string) []string {
	if path == "" {
		return nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var access struct {
		AllowFrom []string                   `json:"allowFrom"`
		Groups    map[string]json.RawMessage `json:"groups"`
	}
	if json.Unmarshal(raw, &access) != nil {
		return nil
	}
	entries := access.AllowFrom
	for jid := range access.Groups {
		entries = append(entries, jid)
	}
	var out []string
	for _, entry := range entries {
		if jid, err := canonicalChatJID(entry); err == nil {
			out = append(out, jid)
		}
	}
	return out
}
