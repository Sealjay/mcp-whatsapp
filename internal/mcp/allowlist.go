package mcp

import (
	"context"

	"errors"
	"fmt"
	"strings"

	"go.mau.fi/whatsmeow/types"
)

// Chat allowlist mode limits every tool and resource to a fixed set of chats.
// Tools are classified explicitly (chatToolPolicy); an unclassified tool is
// refused, so a newly added tool cannot leak other chats until it is reviewed.
//
// A direct chat can be cached under its phone-number JID and its LID, so each
// allowlist entry is expanded through the local PN/LID map at check time.

// chatPolicy says how a tool is treated while the allowlist is active.
type chatPolicy int

const (
	// chatDenied tools are removed: they act on the whole account or reveal
	// chats that cannot be scoped (blocklist, privacy, create or join groups).
	chatDenied chatPolicy = iota + 1
	// chatGlobal tools reveal no chat content (connection status, pairing).
	chatGlobal
	// chatScoped tools target one chat named by the arguments in chatToolArgs;
	// the middleware refuses the call unless that chat is allowed.
	chatScoped
	// chatFiltered tools list or search across chats; their handlers restrict
	// the results to allowed chats.
	chatFiltered
)

// errChatNotAllowed is the uniform refusal. It never names other chats.
var errChatNotAllowed = errors.New("chat not allowed: this server is restricted to an allowlist of chats")

// jidFormsResolver returns a JID together with its other known PN/LID form.
// *store.Store satisfies it.
type jidFormsResolver interface {
	JIDForms(ctx context.Context, jid string) ([]string, error)
}

// chatAllowlist holds the configured chats in canonical form.
type chatAllowlist struct {
	entries []string
	// file, when set, adds the chats listed in it, read on every check.
	file     string
	resolver jidFormsResolver
}

// ParseChatAllowlist splits a comma-, semicolon- or newline-separated list of
// phone numbers, individual JIDs, LIDs and group JIDs into canonical JIDs.
// Empty input yields no entries (allowlist off).
func ParseChatAllowlist(raw string) ([]string, error) {
	fields := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ';' || r == '\n' || r == '\r'
	})
	var out []string
	seen := map[string]bool{}
	for _, f := range fields {
		f = strings.TrimSpace(f)
		if f == "" {
			continue
		}
		jid, err := canonicalChatJID(f)
		if err != nil {
			return nil, fmt.Errorf("allowed chat %q: %w", f, err)
		}
		if !seen[jid] {
			seen[jid] = true
			out = append(out, jid)
		}
	}
	return out, nil
}

// canonicalChatJID maps a phone number or JID to a bare chat JID: phone digits
// (an optional leading `+` is dropped) become `<digits>@s.whatsapp.net`, and a
// device suffix (`123:4@s.whatsapp.net`) is removed.
func canonicalChatJID(v string) (string, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return "", errors.New("empty")
	}
	if !strings.Contains(v, "@") {
		digits := strings.TrimPrefix(v, "+")
		if digits == "" {
			return "", errors.New("not a phone number or JID")
		}
		for _, r := range digits {
			if r < '0' || r > '9' {
				return "", errors.New("phone numbers must be digits only (no spaces or punctuation)")
			}
		}
		return digits + "@" + types.DefaultUserServer, nil
	}
	jid, err := types.ParseJID(v)
	if err != nil {
		return "", err
	}
	if jid.User == "" {
		return "", errors.New("JID has no user part")
	}
	switch jid.Server {
	case types.DefaultUserServer, types.HiddenUserServer, types.GroupServer:
	default:
		return "", fmt.Errorf("unsupported JID server %q (use @s.whatsapp.net, @lid or @g.us)", jid.Server)
	}
	return jid.ToNonAD().String(), nil
}

// forms returns jid and its other known PN/LID form. A failed lookup falls
// back to jid alone, which can only narrow what matches.
func (a *chatAllowlist) forms(ctx context.Context, jid string) []string {
	if a.resolver == nil {
		return []string{jid}
	}
	f, err := a.resolver.JIDForms(ctx, jid)
	if err != nil || len(f) == 0 {
		return []string{jid}
	}
	return f
}

// Set returns every allowed JID, each entry expanded with its known PN/LID
// form, as the map stands now.
func (a *chatAllowlist) Set(ctx context.Context) map[string]bool {
	set := make(map[string]bool, len(a.entries)*2)
	for _, e := range append(fileChats(a.file), a.entries...) {
		for _, f := range a.forms(ctx, e) {
			set[f] = true
		}
	}
	return set
}

// List is Set as a slice (for SQL IN clauses).
func (a *chatAllowlist) List(ctx context.Context) []string {
	set := a.Set(ctx)
	out := make([]string, 0, len(set))
	for j := range set {
		out = append(out, j)
	}
	return out
}

// Allows reports whether chat (a phone number or JID, any device suffix) is an
// allowed chat, matching either its phone-number or LID form.
func (a *chatAllowlist) Allows(ctx context.Context, chat string) bool {
	jid, err := canonicalChatJID(chat)
	if err != nil {
		return false
	}
	set := a.Set(ctx)
	for _, f := range a.forms(ctx, jid) {
		if set[f] {
			return true
		}
	}
	return false
}

// allowedForms intersects the target's known addresses with the allowlist so
// callers can use the result as the SQL chat filter before pagination.
func (a *chatAllowlist) allowedForms(ctx context.Context, jid string) []string {
	set := a.Set(ctx)
	var allowed []string
	for _, form := range a.forms(ctx, jid) {
		if set[form] {
			allowed = append(allowed, form)
		}
	}
	return allowed
}

// A shallower JSON field shadows the embedded parent JID. Its absence (not
// an empty or redacted identifier) matches the scoped tool contract.
type scopedGroup struct {
	*types.GroupInfo
	Parent string `json:"LinkedParentJID,omitempty"`
}

func scopeGroup(g *types.GroupInfo, allowed map[string]bool) scopedGroup {
	out := scopedGroup{GroupInfo: g}
	if g != nil && allowed[g.LinkedParentJID.String()] {
		out.Parent = g.LinkedParentJID.String()
	}
	return out
}
func (s *Server) allowedGroups(ctx context.Context, groups []*types.GroupInfo) []scopedGroup {
	allowed := s.allow.Set(ctx)
	out := make([]scopedGroup, 0, len(groups))
	for _, g := range groups {
		if g != nil && g.JID.Server == types.GroupServer && allowed[g.JID.String()] {
			out = append(out, scopeGroup(g, allowed))
		}
	}
	return out
}
