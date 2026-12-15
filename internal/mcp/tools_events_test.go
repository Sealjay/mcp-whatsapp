package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	protocol "github.com/mark3labs/mcp-go/mcp"
	"github.com/sealjay/mcp-whatsapp/internal/client"
	"github.com/sealjay/mcp-whatsapp/internal/store"
)

// A start time without an offset must be refused, not read as UTC. The server
// has no client, so reaching CreateEvent would panic.
func TestCreateEvent_RequiresUTCOffset(t *testing.T) {
	s := NewServer(nil, nil, false)
	for name, args := range map[string]string{
		"start_time": `{"recipient":"447700000001","name":"Dinner","start_time":"2030-06-01T19:00:00"}`,
		"end_time":   `{"recipient":"447700000001","name":"Dinner","start_time":"2030-06-01T19:00:00+01:00","end_time":"2030-06-01 21:00:00"}`,
	} {
		t.Run(name, func(t *testing.T) {
			response := s.MCP().HandleMessage(context.Background(), json.RawMessage(
				`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"create_event","arguments":`+args+`}}`))
			raw, err := json.Marshal(response)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(raw), name+": must be RFC 3339") {
				t.Errorf("response = %s", raw)
			}
		})
	}
}

func TestListEvents_OfflineWalkthrough(t *testing.T) {
	old := http.DefaultClient.Transport
	http.DefaultClient.Transport = offlineTransport{}
	defer func() { http.DefaultClient.Transport = old }()
	ctx := t.Context()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	c, err := client.New(ctx, client.Config{Store: st, StoreDir: st.Dir(), Logger: client.NewStderrLogger("test", "ERROR", false)})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Disconnect()
	s := NewReadOnlyServer(c, nil, false)
	if s.MCP().GetTool("create_event") != nil {
		t.Fatal("read-only server exposes create_event")
	}
	const chat = "15550000001@s.whatsapp.net"
	start := time.Date(2035, 6, 1, 18, 0, 0, 0, time.UTC)
	if err := st.StoreChat(chat, "Fixture", start); err != nil {
		t.Fatal(err)
	}
	event := store.CalendarEvent{Name: "Dinner", StartTime: &start}
	msg := store.Message{ID: "dinner", ChatJID: chat, Sender: "15550000001", Content: "[event] Dinner", Timestamp: start, Event: &event}
	if err := st.StoreMessage(ctx, msg, nil, nil, nil, 0); err != nil {
		t.Fatal(err)
	}
	call := func(name string) string {
		t.Helper()
		args := map[string]any{"chat_jid": chat}
		if name == "list_events" {
			args["after"] = "2035-06-01T00:00:00Z"
		}
		req := protocol.CallToolRequest{}
		req.Params.Arguments = args
		res, err := s.MCP().GetTool(name).Handler(ctx, req)
		if err != nil || res.IsError {
			t.Fatalf("%s: %v, %v", name, res, err)
		}
		return res.Content[0].(protocol.TextContent).Text
	}
	list := func() []store.CachedCalendarEvent {
		t.Helper()
		out := call("list_events")
		var events []store.CachedCalendarEvent
		if err := json.Unmarshal([]byte(out), &events); err != nil {
			t.Fatalf("list_events: %s, %v", out, err)
		}
		return events
	}
	if got := list(); len(got) != 1 || got[0].StartTime.Format(time.RFC3339) != "2035-06-01T18:00:00Z" || got[0].Cancelled {
		t.Fatalf("scheduled: %+v", got)
	}
	author := store.Author{Senders: []string{msg.Sender}}
	event.Cancelled = true
	if ok, err := st.ApplyCalendarEventEdit(ctx, chat, msg.ID, author, "[event cancelled] Dinner", event, start); err != nil || !ok {
		t.Fatalf("cancel: %v, %v", ok, err)
	}
	if got := list(); len(got) != 1 || !got[0].Cancelled {
		t.Fatalf("cancelled: %+v", got)
	}
	if out := call("list_messages"); !strings.Contains(out, "[edited] [event cancelled] Dinner") {
		t.Fatalf("edited message: %s", out)
	}
	if ok, err := st.ApplyRevoke(ctx, chat, msg.ID, author, start); err != nil || !ok {
		t.Fatalf("revoke: %v, %v", ok, err)
	}
	if out := call("list_events"); out != "[]" {
		t.Fatalf("revoked: %s", out)
	}
}

func TestEventChatAllowlist(t *testing.T) {
	h := newAllowlistHarness(t)
	st := h.server.client.Store()
	seedAllowedChatAliases(t, st)
	for i, chat := range []string{"222@lid", blockedDM, allowedDM, "111@lid"} {
		start := time.Date(2035, 6, i+1, 18, 0, 0, 0, time.UTC)
		if err := st.StoreChat(chat, "", start); err != nil {
			t.Fatal(err)
		}
		event := &store.CalendarEvent{Name: "Dinner", StartTime: &start}
		msg := store.Message{ID: "event", ChatJID: chat, Sender: "447700900001", Content: "[event] Dinner", Timestamp: start, Event: event}
		if err := st.StoreMessage(t.Context(), msg, nil, nil, nil, 0); err != nil {
			t.Fatal(err)
		}
	}
	for _, chat := range []string{"", allowedDM, "111@lid", "447700900001:4@s.whatsapp.net"} {
		out, failed := h.call("list_events", map[string]any{"after": "2035-01-01T00:00:00Z", "limit": 1, "chat_jid": chat})
		if failed || strings.Contains(out, blockedDM) || !strings.Contains(out, allowedDM) {
			t.Fatalf("list_events %q: %s", chat, out)
		}
	}
	start := time.Date(2035, 6, 3, 18, 0, 0, 0, time.UTC)
	author := store.Author{Senders: []string{"447700900001"}}
	event := store.CalendarEvent{Name: "Dinner", StartTime: &start, Cancelled: true}
	if ok, err := st.ApplyCalendarEventEdit(t.Context(), "111@lid", "event", author, "[event cancelled] Dinner", event, start.Add(time.Hour)); !ok || err != nil {
		t.Fatalf("cancel allowed event: %v, %v", ok, err)
	}
	out, failed := h.call("list_events", map[string]any{"chat_jid": allowedDM, "after": "2035-01-01T00:00:00Z"})
	if failed || !strings.Contains(out, `"cancelled": true`) || strings.Contains(out, "222@lid") {
		t.Fatalf("cancelled event: %s", out)
	}
	for name, args := range map[string]map[string]any{
		"create_event": {"recipient": blockedDM, "name": "Dinner", "start_time": "2035-06-01T18:00:00Z"},
		"list_events":  {"chat_jid": blockedDM},
	} {
		if out, failed := h.call(name, args); !failed || !strings.Contains(out, "chat not allowed") {
			t.Fatalf("%s: %s", name, out)
		}
	}
}
