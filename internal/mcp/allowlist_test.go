package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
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

// -- end-to-end over HTTP against a real store --------------------------------

const (
	allowedDM    = "447700900001@s.whatsapp.net"
	allowedGroup = "120363000000000001@g.us"
	blockedDM    = "447700900002@s.whatsapp.net"
	blockedGroup = "120363000000000002@g.us"
)

type allowlistHarness struct {
	t   *testing.T
	url string
}

func newAllowlistHarness(t *testing.T) *allowlistHarness {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	c, err := client.New(context.Background(), client.Config{
		StoreDir: dir,
		Store:    st,
		Logger:   client.NewStderrLogger("test", "ERROR", false),
	})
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

	srv := NewServerWithOptions(c, nil, Options{AllowedChats: []string{allowedDM, allowedGroup}})
	mux := http.NewServeMux()
	srv.AttachHTTP(mux)
	hs := httptest.NewServer(mux)
	t.Cleanup(hs.Close)
	return &allowlistHarness{t: t, url: hs.URL + "/mcp"}
}

// rpc posts a JSON-RPC request and returns the decoded envelope.
func (h *allowlistHarness) rpc(method string, params any) map[string]any {
	h.t.Helper()
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	if err != nil {
		h.t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, h.url, strings.NewReader(string(body)))
	if err != nil {
		h.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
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
		out, isErr := h.call("search_contacts", map[string]any{"query": "44770090000"})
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
		if isErr {
			// get_chat takes a JID; the phone form passes the allowlist but is
			// not a cached key, so the handler answers null rather than erroring.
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
