package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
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
	chatDenied chatPolicy = iota
	// chatGlobal tools reveal no chat content (connection status, pairing).
	chatGlobal
	// chatScoped tools target one chat named by the arguments in chatToolArgs;
	// the middleware refuses the call unless that chat is allowed.
	chatScoped
	// chatFiltered tools list or search across chats; their handlers restrict
	// the results to allowed chats.
	chatFiltered
)

// chatToolPolicy classifies every tool for allowlist mode. tools_test.go
// requires an entry for each registered tool.
var chatToolPolicy = map[string]chatPolicy{
	"block_contact":             chatDenied,
	"create_event":              chatScoped,
	"create_group":              chatDenied,
	"delete_message":            chatScoped,
	"download_media":            chatScoped,
	"edit_message":              chatScoped,
	"get_blocklist":             chatDenied,
	"get_chat":                  chatScoped,
	"get_chat_labels":           chatDenied,
	"get_group_info":            chatScoped,
	"get_group_invite_link":     chatScoped,
	"get_message_context":       chatFiltered,
	"get_poll_results":          chatScoped,
	"get_privacy_settings":      chatDenied,
	"get_status":                chatGlobal,
	"is_on_whatsapp":            chatDenied,
	"join_group_with_link":      chatDenied,
	"leave_group":               chatScoped,
	"list_chats":                chatFiltered,
	"list_chats_by_label":       chatDenied,
	"list_labels":               chatDenied,
	"list_events":               chatFiltered,
	"list_groups":               chatFiltered,
	"list_messages":             chatFiltered,
	"mark_chat_read":            chatScoped,
	"mark_read":                 chatScoped,
	"pairing_status":            chatDenied,
	"request_sync":              chatScoped,
	"resync_labels":             chatDenied,
	"search_contacts":           chatFiltered,
	"send_audio_message":        chatScoped,
	"send_contact_card":         chatScoped,
	"send_file":                 chatScoped,
	"send_message":              chatScoped,
	"send_poll":                 chatScoped,
	"send_poll_vote":            chatScoped,
	"send_presence":             chatDenied,
	"send_reaction":             chatScoped,
	"send_reply":                chatScoped,
	"send_typing":               chatScoped,
	"set_group_announce":        chatScoped,
	"set_group_locked":          chatScoped,
	"set_group_name":            chatScoped,
	"set_group_topic":           chatScoped,
	"set_privacy_setting":       chatDenied,
	"set_status_message":        chatDenied,
	"transcribe_audio":          chatScoped,
	"unblock_contact":           chatDenied,
	"update_group_participants": chatScoped,
}

// chatToolArgs names the argument holding the target chat of each chatScoped
// tool. "recipient" values are send targets (phone digits or JID).
var chatToolArgs = map[string]string{
	"create_event":              "recipient",
	"delete_message":            "chat_jid",
	"download_media":            "chat_jid",
	"edit_message":              "chat_jid",
	"get_chat":                  "chat_jid",
	"get_group_info":            "chat_jid",
	"get_group_invite_link":     "chat_jid",
	"get_poll_results":          "chat_jid",
	"leave_group":               "chat_jid",
	"mark_chat_read":            "chat_jid",
	"mark_read":                 "chat_jid",
	"request_sync":              "chat_jid",
	"send_audio_message":        "recipient",
	"send_contact_card":         "recipient",
	"send_file":                 "recipient",
	"send_message":              "recipient",
	"send_poll":                 "recipient",
	"send_poll_vote":            "chat_jid",
	"send_reaction":             "chat_jid",
	"send_reply":                "chat_jid",
	"send_typing":               "chat_jid",
	"set_group_announce":        "chat_jid",
	"set_group_locked":          "chat_jid",
	"set_group_name":            "chat_jid",
	"set_group_topic":           "chat_jid",
	"transcribe_audio":          "chat_jid",
	"update_group_participants": "chat_jid",
}

// errChatNotAllowed is the uniform refusal. It never names other chats.
var errChatNotAllowed = errors.New("chat not allowed: this server is restricted to an allowlist of chats")

// jidFormsResolver returns a JID together with its other known PN/LID form.
// *store.Store satisfies it.
type jidFormsResolver interface {
	JIDForms(ctx context.Context, jid string) ([]string, error)
}

// chatAllowlist holds the configured chats in canonical form.
type chatAllowlist struct {
	entries  []string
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
	for _, e := range a.entries {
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

// chatAllowlistMiddleware enforces chatToolPolicy for every tool call. With
// no allowlist configured it is a pass-through.
func (s *Server) chatAllowlistMiddleware(next server.ToolHandlerFunc) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if s.allow == nil {
			return next(ctx, req)
		}
		name := req.Params.Name
		policy, ok := chatToolPolicy[name]
		if !ok {
			return mcp.NewToolResultError("tool not available: it has not been reviewed for chat allowlist mode"), nil
		}
		switch policy {
		case chatGlobal, chatFiltered:
			return next(ctx, req)
		case chatScoped:
			arg, ok := chatToolArgs[name]
			if !ok {
				return mcp.NewToolResultError("tool not available: no chat argument is reviewed for chat allowlist mode"), nil
			}
			// Bind through the same JSON decoder used by typed handlers, including
			// case-insensitive field matching and duplicate keys.
			var args struct {
				ChatJID         string `json:"chat_jid"`
				Recipient       string `json:"recipient"`
				TargetSenderJID string `json:"target_sender_jid"`
				SenderJID       string `json:"sender_jid"`
			}
			if err := req.BindArguments(&args); err != nil {
				return mcp.NewToolResultError("invalid arguments"), nil
			}
			target := args.ChatJID
			if arg == "recipient" {
				target = args.Recipient
			}
			for _, secondary := range []string{args.TargetSenderJID, args.SenderJID} {
				if secondary != "" && !s.allow.Allows(ctx, secondary) {
					return mcp.NewToolResultError(errChatNotAllowed.Error()), nil
				}
			}
			if target == "" {
				return mcp.NewToolResultError(arg + ": required"), nil
			}
			if !s.allow.Allows(ctx, target) {
				return mcp.NewToolResultError(errChatNotAllowed.Error()), nil
			}
			return next(ctx, req)
		default:
			return mcp.NewToolResultError("tool not available: it acts on the whole account, which chat allowlist mode does not permit"), nil
		}
	}
}

// filterGroupsJSON keeps only allowed groups in a JSON array of group info
// objects (as returned by Client.ListJoinedGroups, keyed by "JID").
func (s *Server) filterGroupsJSON(ctx context.Context, js string) (string, error) {
	var groups []map[string]json.RawMessage
	if err := json.Unmarshal([]byte(js), &groups); err != nil {
		return "", fmt.Errorf("filter groups: %w", err)
	}
	allowed := s.allow.Set(ctx)
	kept := make([]map[string]json.RawMessage, 0, len(groups))
	for _, g := range groups {
		var jid types.JID
		if err := json.Unmarshal(g["JID"], &jid); err == nil && jid.Server == types.GroupServer && allowed[jid.String()] {
			hideOutsideGroupParent(g, allowed)
			kept = append(kept, g)
		}
	}
	b, err := json.Marshal(kept)
	if err != nil {
		return "", fmt.Errorf("filter groups: %w", err)
	}
	return string(b), nil
}

func hideOutsideGroupParent(group map[string]json.RawMessage, allowed map[string]bool) {
	var parent string
	if err := json.Unmarshal(group["LinkedParentJID"], &parent); err != nil || !allowed[parent] {
		delete(group, "LinkedParentJID")
	}
}
