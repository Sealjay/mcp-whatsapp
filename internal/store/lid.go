package store

import "strings"

// jidUser returns the part of a JID before "@" (the user/phone segment).
// If jid has no "@", the whole string is returned unchanged.
func jidUser(jid string) string {
	u, _, _ := strings.Cut(jid, "@")
	return u
}
