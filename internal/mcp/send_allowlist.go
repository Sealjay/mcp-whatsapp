package mcp

import "errors"

// A send allowlist limits what the server can change, not what it can read:
// every mutating tool must target a listed chat, and account-wide mutating
// tools are removed. The check runs in scopedSpec on the same decoded
// arguments the handler receives.

var errSendNotAllowed = errors.New("sending not allowed: this chat is not on the send allowlist chosen by the operator")

// sendGuarded reports whether the send allowlist applies to a tool.
// transcribe_audio is full access only because it caches a transcript and
// calls the speech service; nobody on WhatsApp sees it.
func (s *Server) sendGuarded(name string, access toolAccess) bool {
	return s.sendAllow != nil && access == fullAccess && name != "transcribe_audio"
}
