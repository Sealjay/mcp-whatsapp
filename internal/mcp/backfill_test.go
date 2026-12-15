package mcp

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	protocol "github.com/mark3labs/mcp-go/mcp"
	"github.com/sealjay/mcp-whatsapp/internal/client"
	"github.com/sealjay/mcp-whatsapp/internal/store"
)

type offlineTransport struct{}

func (offlineTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("offline fixture")
}

func TestBackfillWorkflow(t *testing.T) {
	old := http.DefaultClient.Transport
	http.DefaultClient.Transport = offlineTransport{}
	defer func() { http.DefaultClient.Transport = old }()
	dir := t.TempDir()
	st, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	c, err := client.New(context.Background(), client.Config{Store: st, StoreDir: dir, Logger: client.NewStderrLogger("test", "ERROR", false)})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Disconnect()
	const chat = "15550000001@s.whatsapp.net"
	if err := st.StoreChat(chat, "Synthetic chat", time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := st.StoreMessage(context.Background(), store.Message{ID: "synthetic-1", ChatJID: chat, Sender: "15550000001", Content: "Project update", Timestamp: time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)}, nil, nil, nil, 0); err != nil {
		t.Fatal(err)
	}
	s := NewReadOnlyServer(c, nil, false)
	calls := 0
	s.backfillSend = func(_ context.Context, jid string, count int) (client.HistorySyncOutcome, error) {
		calls++
		if jid != chat || count != 19 {
			t.Fatalf("request %s %d", jid, count)
		}
		return client.HistorySyncAttempted, nil
	}
	call := func(args map[string]any) string {
		t.Helper()
		req := protocol.CallToolRequest{}
		req.Params.Arguments = args
		res, err := s.MCP().GetTool("list_messages").Handler(context.Background(), req)
		if err != nil || res.IsError {
			t.Fatalf("result %v %v", res, err)
		}
		return res.Content[0].(protocol.TextContent).Text
	}
	base := call(map[string]any{"chat_jid": chat})
	if strings.Contains(base, "backfill:") || calls != 0 {
		t.Fatalf("default: %q", base)
	}
	out := call(map[string]any{"chat_jid": chat, "backfill": true})
	if !strings.Contains(out, "Project update") || !strings.Contains(out, "requested up to 19 older messages") || calls != 1 {
		t.Fatalf("workflow: %q calls=%d", out, calls)
	}
	t.Logf("Synthetic user workflow output:\n%s", out)
	if got := call(map[string]any{"chat_jid": chat, "backfill": true}); !strings.Contains(got, "cooldown active") {
		t.Fatal(got)
	}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	outcome, cancelErr := c.BackfillHistory(cancelled, chat, 1)
	if outcome != client.HistorySyncRefused || !errors.Is(cancelErr, context.Canceled) {
		t.Fatalf("cancelled: %v %v", outcome, cancelErr)
	}
	s.backfillSend = nil
	s.backfillUntil = time.Time{}
	if got := call(map[string]any{"chat_jid": chat, "backfill": true}); !strings.Contains(got, "client not connected") || !strings.Contains(got, "Project update") {
		t.Fatal(got)
	}

}

func TestBackfillBoundsAndRefusals(t *testing.T) {
	const chat = "15550000001@s.whatsapp.net"
	a := listMessagesArgs{ChatJID: chat}
	oneMatch := []store.Message{{ChatJID: chat}}
	cases := []listMessagesArgs{{}, {ChatJID: "invalid"}, {ChatJID: chat, Query: "x"}, {ChatJID: chat, After: "x"}, {ChatJID: chat, Before: "x"}, {ChatJID: chat, SenderPhoneNumber: "x"}, {ChatJID: chat, Cursor: "x"}, {ChatJID: chat, Page: 1}}
	for _, bad := range cases {
		s := &Server{backfillSend: func(context.Context, string, int) (client.HistorySyncOutcome, error) {
			t.Fatal("unexpected send")
			return client.HistorySyncRefused, nil
		}}
		if got := s.autoBackfill(context.Background(), bad, 20, oneMatch); !strings.Contains(got, "not requested") {
			t.Fatal(got)
		}
	}
	s := &Server{backfillSend: func(_ context.Context, _ string, n int) (client.HistorySyncOutcome, error) {
		if n != 50 {
			t.Fatalf("count=%d", n)
		}
		return client.HistorySyncRefused, errors.New("offline")
	}}
	if got := s.autoBackfill(context.Background(), a, 100, nil); !strings.Contains(got, "no cached anchor") {
		t.Fatal(got)
	}
	if got := s.autoBackfill(context.Background(), a, 100, make([]store.Message, 100)); !strings.Contains(got, "page is full") {
		t.Fatal(got)
	}
	for i := 0; i < 2; i++ {
		if got := s.autoBackfill(context.Background(), a, 100, oneMatch); !strings.Contains(got, "offline") {
			t.Fatal(got)
		}
	}
	s.backfillSend = func(context.Context, string, int) (client.HistorySyncOutcome, error) {
		return client.HistorySyncAttempted, errors.New("uncertain")
	}
	if got := s.autoBackfill(context.Background(), a, 20, oneMatch); !strings.Contains(got, "outcome unknown") {
		t.Fatal(got)
	}
	if got := s.autoBackfill(context.Background(), listMessagesArgs{ChatJID: "42@lid"}, 20, oneMatch); !strings.Contains(got, "cooldown") {
		t.Fatal(got)
	}
}

func TestBackfillConcurrent(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var wg sync.WaitGroup
	s := &Server{backfillSend: func(context.Context, string, int) (client.HistorySyncOutcome, error) {
		close(entered)
		<-release
		return client.HistorySyncAttempted, nil
	}}
	oneMatch := []store.Message{{ID: "synthetic-anchor"}}
	wg.Add(1)
	go func() {
		defer wg.Done()
		s.autoBackfill(context.Background(), listMessagesArgs{ChatJID: "1@s.whatsapp.net"}, 20, oneMatch)
	}()
	<-entered
	got := s.autoBackfill(context.Background(), listMessagesArgs{ChatJID: "2@lid"}, 20, oneMatch)
	close(release)
	wg.Wait()
	if !strings.Contains(got, "cooldown") {
		t.Fatal(fmt.Sprint(got))
	}
}
