package mcp

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/sealjay/mcp-whatsapp/internal/client"
	"github.com/sealjay/mcp-whatsapp/internal/store"
)

func TestParseChatAllowlist(t *testing.T) {
	got, err := ParseChatAllowlist(" 447700900001, +447700900002 ;447700900003:12@s.whatsapp.net\n120363000000000001@g.us, 99887766@lid, 447700900001 ")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"447700900001@s.whatsapp.net",
		"447700900002@s.whatsapp.net",
		"447700900003@s.whatsapp.net",
		"120363000000000001@g.us",
		"99887766@lid",
	}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("got %v, want %v", got, want)
	}

	if got, err := ParseChatAllowlist("  "); err != nil || len(got) != 0 {
		t.Fatalf("empty input: got %v, %v", got, err)
	}
	for _, bad := range []string{"+44 7700 900001", "abc", "+", "123@broadcast", "@s.whatsapp.net"} {
		if _, err := ParseChatAllowlist(bad); err == nil {
			t.Errorf("ParseChatAllowlist(%q) accepted invalid input", bad)
		}
	}
}

// fakeForms maps a phone-number JID to its LID and back.
type fakeForms map[string]string

func (f fakeForms) JIDForms(_ context.Context, jid string) ([]string, error) {
	if alias, ok := f[jid]; ok {
		return []string{jid, alias}, nil
	}
	return []string{jid}, nil
}

func TestChatAllowlistAllowsBothPNAndLIDForms(t *testing.T) {
	forms := fakeForms{
		"447700900001@s.whatsapp.net": "111@lid",
		"111@lid":                     "447700900001@s.whatsapp.net",
		"447700900009@s.whatsapp.net": "999@lid",
		"999@lid":                     "447700900009@s.whatsapp.net",
	}
	// Allowed by phone number and by LID respectively.
	a := &chatAllowlist{entries: []string{"447700900001@s.whatsapp.net", "999@lid", "120363000000000001@g.us"}, resolver: forms}
	ctx := context.Background()
	for _, ok := range []string{
		"447700900001", "+447700900001", "447700900001@s.whatsapp.net", "447700900001:3@s.whatsapp.net",
		"111@lid", "111:7@lid",
		"447700900009", "999@lid",
		"120363000000000001@g.us",
	} {
		if !a.Allows(ctx, ok) {
			t.Errorf("Allows(%q) = false, want true", ok)
		}
	}
	for _, no := range []string{"447700900002", "222@lid", "120363000000000002@g.us", "", "not-a-jid", "4477009000011"} {
		if a.Allows(ctx, no) {
			t.Errorf("Allows(%q) = true, want false", no)
		}
	}
}

func TestEveryToolHasChatAllowlistClassification(t *testing.T) {
	tools := NewServer(nil, nil, true).MCP().ListTools()
	for name := range tools {
		p, ok := chatToolPolicy[name]
		if !ok {
			t.Errorf("tool %q has no reviewed chat allowlist classification", name)
			continue
		}
		if p == chatScoped {
			if _, ok := chatToolArgs[name]; !ok {
				t.Errorf("chat-scoped tool %q names no chat argument", name)
			}
		}
	}
	for name := range chatToolPolicy {
		if tools[name] == nil {
			t.Errorf("chat allowlist classification names unregistered tool %q", name)
		}
	}
	for name, arg := range chatToolArgs {
		if chatToolPolicy[name] != chatScoped {
			t.Errorf("chatToolArgs has %q, which is not chat-scoped", name)
			continue
		}
		schema, _ := json.Marshal(tools[name].Tool.InputSchema)
		if !strings.Contains(string(schema), `"`+arg+`"`) {
			t.Errorf("tool %q has no %q argument in its schema", name, arg)
		}
	}
}

func TestAllowlistServerRemovesAccountWideTools(t *testing.T) {
	for _, readOnly := range []bool{false, true} {
		s := NewServerWithOptions(nil, nil, Options{ReadOnly: readOnly, LabelsEnabled: true, AllowedChats: []string{"447700900001@s.whatsapp.net"}})
		tools := s.MCP().ListTools()
		for name, p := range chatToolPolicy {
			present := tools[name] != nil
			wantPresent := p != chatDenied && (!readOnly || readOnlyToolAccess[name])
			if present != wantPresent {
				t.Errorf("readOnly=%v: tool %q present=%v, want %v", readOnly, name, present, wantPresent)
			}
		}
	}
	// Without an allowlist nothing extra is removed.
	if got := len(NewServerWithOptions(nil, nil, Options{LabelsEnabled: true}).MCP().ListTools()); got != len(expectedToolNames) {
		t.Errorf("no allowlist: %d tools, want %d", got, len(expectedToolNames))
	}
}

func TestAllowlistServerInstructionsReportMode(t *testing.T) {
	s := NewServerWithOptions(nil, nil, Options{AllowedChats: []string{"447700900001@s.whatsapp.net"}})
	response := s.MCP().HandleMessage(context.Background(), json.RawMessage(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}`))
	raw, err := json.Marshal(response)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "allowlist of chats") {
		t.Fatalf("initialize does not report the allowlist: %s", raw)
	}
}

// -- in-process HTTP against a synthetic store -------------------------------

const (
	allowedDM    = "447700900001@s.whatsapp.net"
	allowedGroup = "120363000000000001@g.us"
	blockedDM    = "447700900002@s.whatsapp.net"
	blockedGroup = "120363000000000002@g.us"
)

type allowlistHarness struct {
	t       *testing.T
	handler http.Handler
	server  *Server
}

func newAllowlistHarness(t *testing.T, readOnly ...bool) *allowlistHarness {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	// Intercept the version lookup: this fixture must never contact WhatsApp.
	oldHTTP := http.DefaultClient
	http.DefaultClient = &http.Client{Transport: offlineTransport{}}
	c, err := client.New(context.Background(), client.Config{
		StoreDir: dir,
		Store:    st,
		Logger:   client.NewStderrLogger("test", "ERROR", false),
	})
	http.DefaultClient = oldHTTP
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Disconnect)

	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	seed := []struct{ chat, name, id, sender, text string }{
		{allowedDM, "Alice", "A1", "447700900001", "secret-word from alice"},
		{allowedGroup, "Family", "G1", "447700900005", "secret-word in family"},
		{blockedDM, "Bob", "B1", "447700900002", "secret-word from bob"},
		{blockedGroup, "Work", "W1", "447700900006", "secret-word at work"},
	}
	for i, m := range seed {
		ts := base.Add(time.Duration(i) * time.Minute)
		if err := st.StoreChat(m.chat, m.name, ts); err != nil {
			t.Fatal(err)
		}
		msg := store.Message{ID: m.id, ChatJID: m.chat, Sender: m.sender, Content: m.text, Timestamp: ts}
		if err := st.StoreMessage(context.Background(), msg, nil, nil, nil, 0); err != nil {
			t.Fatal(err)
		}
	}

	// A blocked duplicate ID must not make the allowed message ambiguous.
	if err := st.StoreMessage(context.Background(), store.Message{ID: "A1", ChatJID: blockedDM, Sender: "447700900002", Content: "blocked duplicate", Timestamp: base}, nil, nil, nil, 0); err != nil {
		t.Fatal(err)
	}
	// A cross-chat quote must never escape through either formatting or context.
	if err := st.StoreMessage(context.Background(), store.Message{ID: "Q1", ChatJID: allowedGroup, Sender: "447700900005", Content: "allowed reply", Timestamp: base.Add(time.Hour), QuotedMessageID: "B1", QuotedChatJID: blockedDM, QuotedText: "blocked quote secret"}, nil, nil, nil, 0); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 55; i++ {
		jid := fmt.Sprintf("4400%08d@s.whatsapp.net", i)
		if err := st.StoreChat(jid, "A blocked", base); err != nil {
			t.Fatal(err)
		}
	}

	readonly := len(readOnly) > 0 && readOnly[0]
	srv := NewServerWithOptions(c, nil, Options{ReadOnly: readonly, AllowedChats: []string{allowedDM, allowedGroup}})
	mux := http.NewServeMux()
	srv.AttachHTTP(mux)
	return &allowlistHarness{t: t, handler: mux, server: srv}
}

// rpc posts a JSON-RPC request and returns the decoded envelope.
func (h *allowlistHarness) rpc(method string, params any) map[string]any {
	h.t.Helper()
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	if err != nil {
		h.t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "http://fixture/mcp", strings.NewReader(string(body)))
	if err != nil {
		h.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, req)
	resp := rec.Result()
	defer resp.Body.Close()
	var env map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
		h.t.Fatal(err)
	}
	return env
}

// call invokes a tool and returns its text output and isError flag.
func (h *allowlistHarness) call(tool string, args map[string]any) (string, bool) {
	h.t.Helper()
	env := h.rpc("tools/call", map[string]any{"name": tool, "arguments": args})
	if e, ok := env["error"]; ok {
		h.t.Fatalf("%s: JSON-RPC error %v", tool, e)
	}
	raw, _ := json.Marshal(env["result"])
	var res mcp.CallToolResult
	if err := json.Unmarshal(raw, &res); err != nil {
		h.t.Fatalf("%s: decode result: %v", tool, err)
	}
	var b strings.Builder
	for _, c := range res.Content {
		if tc, ok := mcp.AsTextContent(c); ok {
			b.WriteString(tc.Text)
		}
	}
	return b.String(), res.IsError
}

func assertNoBlocked(t *testing.T, what, out string) {
	t.Helper()
	for _, leak := range []string{blockedDM, blockedGroup, "447700900002", "bob", "Bob", "Work", "at work"} {
		if strings.Contains(out, leak) {
			t.Errorf("%s leaked %q: %s", what, leak, out)
		}
	}
}

func TestAllowlistEndToEnd(t *testing.T) {
	h := newAllowlistHarness(t)

	t.Run("list_chats returns only allowed chats", func(t *testing.T) {
		out, isErr := h.call("list_chats", map[string]any{"limit": 50})
		if isErr {
			t.Fatal(out)
		}
		assertNoBlocked(t, "list_chats", out)
		if !strings.Contains(out, allowedDM) || !strings.Contains(out, allowedGroup) {
			t.Errorf("list_chats misses allowed chats: %s", out)
		}
	})

	t.Run("list_messages across chats returns only allowed chats", func(t *testing.T) {
		out, isErr := h.call("list_messages", map[string]any{"query": "secret-word", "limit": 100})
		if isErr {
			t.Fatal(out)
		}
		assertNoBlocked(t, "list_messages", out)
		if !strings.Contains(out, "from alice") || !strings.Contains(out, "in family") {
			t.Errorf("list_messages misses allowed messages: %s", out)
		}
	})

	t.Run("list_messages refuses a blocked chat filter", func(t *testing.T) {
		out, isErr := h.call("list_messages", map[string]any{"chat_jid": blockedDM})
		if !isErr || !strings.Contains(out, "chat not allowed") {
			t.Fatalf("got isErr=%v %q", isErr, out)
		}
	})

	t.Run("search_contacts hides blocked contacts", func(t *testing.T) {
		out, isErr := h.call("search_contacts", map[string]any{"query": ""})
		if isErr {
			t.Fatal(out)
		}
		assertNoBlocked(t, "search_contacts", out)
		if !strings.Contains(out, allowedDM) {
			t.Errorf("search_contacts misses allowed contact: %s", out)
		}
	})

	t.Run("get_message_context hides blocked messages", func(t *testing.T) {
		out, isErr := h.call("get_message_context", map[string]any{"message_id": "B1"})
		if !isErr {
			t.Fatalf("blocked message returned: %s", out)
		}
		assertNoBlocked(t, "get_message_context", out)
		out, isErr = h.call("get_message_context", map[string]any{"message_id": "A1"})
		if isErr || !strings.Contains(out, "from alice") {
			t.Fatalf("allowed message: isErr=%v %s", isErr, out)
		}
	})

	t.Run("chat-scoped tools refuse blocked chats before acting", func(t *testing.T) {
		cases := []struct {
			tool string
			args map[string]any
		}{
			{"get_chat", map[string]any{"chat_jid": blockedDM}},
			{"get_chat", map[string]any{"chat_jid": "447700900002"}},
			{"send_message", map[string]any{"recipient": "447700900002", "message": "hi"}},
			{"send_message", map[string]any{"recipient": blockedGroup, "message": "hi"}},
			{"send_reply", map[string]any{"chat_jid": blockedDM, "target_message_id": "B1", "body": "hi"}},
			{"download_media", map[string]any{"chat_jid": blockedDM, "message_id": "B1"}},
			{"get_group_info", map[string]any{"chat_jid": blockedGroup}},
			{"request_sync", map[string]any{"chat_jid": blockedDM}},
			{"mark_chat_read", map[string]any{"chat_jid": blockedDM}},
		}
		for _, c := range cases {
			out, isErr := h.call(c.tool, c.args)
			if !isErr || !strings.Contains(out, "chat not allowed") {
				t.Errorf("%s %v: isErr=%v %q", c.tool, c.args, isErr, out)
			}
		}
		// A missing target is refused rather than treated as "any chat".
		if out, isErr := h.call("send_message", map[string]any{"message": "hi"}); !isErr || !strings.Contains(out, "recipient: required") {
			t.Errorf("send_message without recipient: isErr=%v %q", isErr, out)
		}
	})

	t.Run("chat-scoped tools pass allowed chats through", func(t *testing.T) {
		out, isErr := h.call("get_chat", map[string]any{"chat_jid": "447700900001"})
		if isErr || !strings.Contains(out, allowedDM) {
			t.Fatalf("get_chat allowed: %s", out)
		}
		out, isErr = h.call("get_chat", map[string]any{"chat_jid": allowedGroup})
		if isErr || !strings.Contains(out, "Family") {
			t.Fatalf("get_chat allowed group: isErr=%v %s", isErr, out)
		}
		// Not connected in tests: the send fails, but past the allowlist.
		out, _ = h.call("send_message", map[string]any{"recipient": "447700900001", "message": "hi"})
		if strings.Contains(out, "chat not allowed") {
			t.Fatalf("allowed recipient refused: %s", out)
		}
	})

	t.Run("cross-chat quote is hidden", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			args map[string]any
		}{
			{"list_messages", map[string]any{"query": "allowed reply", "include_context": false}},
			{"get_message_context", map[string]any{"message_id": "Q1"}},
		} {
			out, isErr := h.call(tc.name, tc.args)
			if isErr || strings.Contains(out, "blocked quote secret") || strings.Contains(out, blockedDM) {
				t.Fatalf("%s leaked quote: %s", tc.name, out)
			}
		}
	})

	t.Run("denied tools are not callable", func(t *testing.T) {
		env := h.rpc("tools/call", map[string]any{"name": "get_blocklist", "arguments": map[string]any{}})
		e, ok := env["error"].(map[string]any)
		if !ok || !strings.Contains(fmt.Sprint(e["message"]), "not found") {
			t.Fatalf("get_blocklist callable: %v", env)
		}
	})

	t.Run("media resource refuses blocked chats", func(t *testing.T) {
		uri := mediaURIPrefix + strings.ReplaceAll(blockedDM, "@", "%40") + "/B1"
		env := h.rpc("resources/read", map[string]any{"uri": uri})
		raw, _ := json.Marshal(env)
		if env["error"] == nil || !strings.Contains(string(raw), "chat not allowed") {
			t.Fatalf("blocked media resource: %s", raw)
		}
	})
}

func TestAllowlistMiddlewareUsesTypedArguments(t *testing.T) {
	s := &Server{allow: &chatAllowlist{entries: []string{allowedDM}}}
	called := false
	next := func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		called = true
		return mcp.NewToolResultText("ok"), nil
	}
	for _, raw := range []string{
		`{"chat_jid":"` + allowedDM + `","CHAT_JID":"` + blockedDM + `"}`,
		`{"chat_jid":"` + allowedDM + `","target_sender_jid":"` + blockedDM + `"}`,
	} {
		var req mcp.CallToolRequest
		req.Params.Name = "send_reply"
		req.Params.RawArguments = json.RawMessage(raw)
		result, err := s.chatAllowlistMiddleware(next)(context.Background(), req)
		if err != nil || !result.IsError || called {
			t.Fatalf("unsafe call: %#v %v", result, err)
		}
	}
}

func TestAllowlistReadOnlyWalkthrough(t *testing.T) {
	h := newAllowlistHarness(t, true)
	for _, tc := range []struct {
		name string
		args map[string]any
		want string
	}{
		{"list_chats", map[string]any{"limit": 1}, allowedGroup},
		{"list_messages", map[string]any{"chat_jid": allowedGroup, "limit": 1}, "allowed reply"},
		{"get_message_context", map[string]any{"message_id": "A1"}, "from alice"},
		{"get_status", map[string]any{}, "connected"},
	} {
		out, isErr := h.call(tc.name, tc.args)
		if isErr || !strings.Contains(out, tc.want) {
			t.Fatalf("%s: %s", tc.name, out)
		}
		assertNoBlocked(t, tc.name, out)
	}
	page, isErr := h.call("list_messages", map[string]any{"limit": 1, "include_context": false})
	if isErr {
		t.Fatal(page)
	}
	_, cursor, ok := strings.Cut(page, "next_cursor: ")
	if !ok {
		t.Fatalf("missing next cursor: %s", page)
	}
	next, isErr := h.call("list_messages", map[string]any{"limit": 1, "include_context": false, "cursor": strings.TrimSpace(cursor)})
	if isErr {
		t.Fatal(next)
	}
	assertNoBlocked(t, "next page", next)
	if page == next {
		t.Fatal("cursor did not advance")
	}

	uri := mediaURIPrefix + strings.ReplaceAll(blockedDM, "@", "%40") + "/B1"
	if env := h.rpc("resources/read", map[string]any{"uri": uri}); env["error"] == nil {
		t.Fatal("blocked resource was accepted")
	}
}

func TestAllowlistGroupSenderFormatting(t *testing.T) {
	h := newAllowlistHarness(t)
	msg := store.Message{
		ID: "GROUP-SENDER", ChatJID: allowedGroup, Sender: "447700900002",
		Content: "synthetic group sender", Timestamp: time.Date(2026, 1, 3, 0, 0, 0, 0, time.UTC),
	}
	if err := h.server.client.Store().StoreMessage(t.Context(), msg, nil, nil, nil, 0); err != nil {
		t.Fatal(err)
	}
	args := map[string]any{"chat_jid": allowedGroup, "query": msg.Content}
	out, isErr := h.call("list_messages", args)
	if isErr || !strings.Contains(out, "From: "+msg.Sender+": "+msg.Content) || strings.Contains(out, "Bob") {
		t.Fatalf("scoped group message: %s", out)
	}

	mux := http.NewServeMux()
	NewServer(h.server.client, nil, false).AttachHTTP(mux)
	unrestricted := &allowlistHarness{t: t, handler: mux}
	out, isErr = unrestricted.call("list_messages", args)
	if isErr || !strings.Contains(out, "From: Bob: "+msg.Content) {
		t.Fatalf("unrestricted group message: %s", out)
	}
}

func seedAllowedChatAliases(t *testing.T, st *store.Store) {
	t.Helper()
	mapping, err := sql.Open("sqlite3", filepath.Join(st.Dir(), "whatsapp.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer mapping.Close()
	if _, err := mapping.ExecContext(t.Context(), "INSERT INTO whatsmeow_lid_map (lid, pn) VALUES ('111', '447700900001'), ('222', '447700900002')"); err != nil {
		t.Fatal(err)
	}
}

func TestAllowlistAliasesAndBackfill(t *testing.T) {
	h := newAllowlistHarness(t, true)
	st := h.server.client.Store()
	seedAllowedChatAliases(t, st)

	const lid = "111@lid"
	if out, isErr := h.call("get_chat", map[string]any{"chat_jid": lid}); isErr || !strings.Contains(out, allowedDM) {
		t.Fatalf("get_chat via allowed alias: %s", out)
	}
	if out, isErr := h.call("get_chat", map[string]any{"chat_jid": "222@lid"}); !isErr || !strings.Contains(out, "chat not allowed") {
		t.Fatalf("get_chat via blocked alias: %s", out)
	}
	if out, isErr := h.call("list_messages", map[string]any{"chat_jid": "222@lid"}); !isErr || !strings.Contains(out, "chat not allowed") {
		t.Fatalf("blocked alias: %s", out)
	}
	calls := 0
	h.server.backfillSend = func(_ context.Context, jid string, count int) (client.HistorySyncOutcome, error) {
		calls++
		if jid != allowedDM || count != 19 {
			t.Fatalf("backfill target=%q count=%d", jid, count)
		}
		return client.HistorySyncAttempted, nil
	}
	out, isErr := h.call("list_messages", map[string]any{"chat_jid": lid, "backfill": true})
	if isErr || !strings.Contains(out, "from alice") || !strings.Contains(out, "requested up to 19 older messages") || calls != 1 {
		t.Fatalf("alias backfill: %s, calls=%d", out, calls)
	}
	t.Logf("alias backfill response:\n%s", out)

	ts := time.Date(2026, 1, 3, 0, 0, 0, 0, time.UTC)
	if err := st.StoreChat(lid, "Alice", ts); err != nil {
		t.Fatal(err)
	}
	msg := store.Message{ID: "L1", ChatJID: lid, Sender: "111", Content: "alias-cached message", Timestamp: ts}
	if err := st.StoreMessage(t.Context(), msg, nil, nil, nil, 0); err != nil {
		t.Fatal(err)
	}
	args := map[string]any{"chat_jid": allowedDM, "limit": 1, "include_context": false}
	page, isErr := h.call("list_messages", args)
	_, cursor, hasCursor := strings.Cut(page, "next_cursor: ")
	if isErr || !hasCursor || !strings.Contains(page, msg.Content) || strings.Contains(page, "from alice") {
		t.Fatalf("first alias page: %s", page)
	}
	args["cursor"] = strings.TrimSpace(cursor)
	page, isErr = h.call("list_messages", args)
	if isErr || !strings.Contains(page, "from alice") || strings.Contains(page, "next_cursor:") {
		t.Fatalf("second alias page: %s", page)
	}
	assertNoBlocked(t, "list_messages alias page", page)
	if strings.Contains(page, "in family") {
		t.Fatalf("alias page exposed another allowed chat: %s", page)
	}

	h.server.backfillUntil = time.Time{}
	out, isErr = h.call("list_messages", map[string]any{"chat_jid": allowedDM, "backfill": true})
	if isErr || !strings.Contains(out, "cached messages use both chat addresses") || calls != 1 {
		t.Fatalf("ambiguous anchor: %s, calls=%d", out, calls)
	}

	mux := http.NewServeMux()
	NewServer(h.server.client, nil, false).AttachHTTP(mux)
	unrestricted := &allowlistHarness{t: t, handler: mux}
	out, isErr = unrestricted.call("list_messages", map[string]any{"chat_jid": allowedDM})
	if isErr || !strings.Contains(out, "from alice") || strings.Contains(out, msg.Content) {
		t.Fatalf("unrestricted exact JID query: %s", out)
	}
}

func TestAllowlistGroupListing(t *testing.T) {
	h := newAllowlistHarness(t, true)
	if h.server.MCP().GetTool("list_groups") == nil {
		t.Fatal("list_groups was removed from the scoped read-only toolset")
	}
	h.server.registerListGroups(func(context.Context) (string, error) {
		return `[
			{"JID":"` + blockedGroup + `","Name":"Work"},
			{"JID":"` + allowedGroup + `","Name":"Family","LinkedParentJID":"` + blockedGroup + `"},
			{"JID":"` + allowedDM + `","Name":"Not a group"}
		]`, nil
	})
	out, isErr := h.call("list_groups", nil)
	if isErr {
		t.Fatal(out)
	}
	assertNoBlocked(t, "list_groups", out)
	var groups []struct{ JID, Name string }
	if err := json.Unmarshal([]byte(out), &groups); err != nil || len(groups) != 1 || groups[0].JID != allowedGroup || groups[0].Name != "Family" {
		t.Fatalf("list_groups response: %s, error=%v", out, err)
	}
}
