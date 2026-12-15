package mcp

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/sealjay/mcp-whatsapp/internal/client"
	"github.com/sealjay/mcp-whatsapp/internal/store"
)

type offlineReadStateTransport struct{}

func (offlineReadStateTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("offline fixture")
}

func TestReadEvidenceThroughOfflineMCP(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	st, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Stub the constructor's best-effort version lookup. Tool calls use
	// the actual Streamable HTTP handler without opening a socket.
	original := http.DefaultClient
	http.DefaultClient = &http.Client{Transport: offlineReadStateTransport{}}
	t.Cleanup(func() { http.DefaultClient = original })
	c, err := client.New(ctx, client.Config{StoreDir: dir, Store: st, Logger: client.NewStderrLogger("test", "ERROR", false)})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Disconnect()

	const owner = "447700000009@s.whatsapp.net"
	const peer = "447700000001@s.whatsapp.net"
	if err := st.CheckAccount(ctx, owner, true, false); err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, 1, 2, 3, 4, 0, 0, time.UTC)
	if err := st.StoreChat(peer, "Fixture", start); err != nil {
		t.Fatal(err)
	}
	for i, m := range []store.Message{
		{ID: "IN", Sender: "447700000001", Content: "Is the trail open?"},
		{ID: "OUT", Sender: "447700000009", Content: "Yes, until dusk.", IsFromMe: true, QuotedMessageID: "IN", QuotedChatJID: peer},
		{ID: "OLD", Sender: "447700000001", Content: "Thanks for the update."},
	} {
		m.ChatJID = peer
		m.Timestamp = start.Add(time.Duration(i) * time.Second)
		if err := st.StoreMessage(ctx, m, nil, nil, nil, 0); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.RecordMessageReads(ctx, owner, peer, owner, false, []string{"IN"}); err != nil {
		t.Fatal(err)
	}
	if err := st.RecordMessageReads(ctx, owner, peer, peer, true, []string{"OUT"}); err != nil {
		t.Fatal(err)
	}

	mux := http.NewServeMux()
	NewReadOnlyServer(c, nil, false).AttachHTTP(mux)
	call := func(tool, args string) string {
		t.Helper()
		body := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":%q,"arguments":%s}}`, tool, args)
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		res := httptest.NewRecorder()
		mux.ServeHTTP(res, req)
		var envelope struct {
			Result struct {
				Content []struct{ Text string }
				IsError bool
			}
		}
		if err := json.Unmarshal(res.Body.Bytes(), &envelope); err != nil ||
			res.Code != http.StatusOK || envelope.Result.IsError || len(envelope.Result.Content) != 1 {
			t.Fatalf("%s failed: HTTP %d %s", tool, res.Code, res.Body.String())
		}
		return envelope.Result.Content[0].Text
	}
	list := call("list_messages", `{"include_context":false}`)
	for _, fragment := range []string{"[ID: OLD] [read_state: unknown]", "[ID: OUT] [read_state: read_by_other]", "[ID: IN] [read_state: read_by_me]"} {
		if !strings.Contains(list, fragment) {
			t.Fatalf("list_messages missing %q in %s", fragment, list)
		}
	}
	detail := call("get_message_context", `{"message_id":"OUT","before":1,"after":2}`)
	var result store.MessageContext
	if err := json.Unmarshal([]byte(detail), &result); err != nil {
		t.Fatal(err)
	}
	if result.Message.ReadState != "read_by_other" || len(result.Before) != 1 || result.Before[0].ReadState != "read_by_me" ||
		len(result.After) == 0 || result.After[len(result.After)-1].ID != "OLD" || result.After[len(result.After)-1].ReadState != "unknown" ||
		result.QuotedMessage == nil || result.QuotedMessage.ReadState != "read_by_me" {
		t.Fatalf("unexpected get_message_context result: %s", detail)
	}
	t.Logf("list_messages output\n%s", strings.TrimSpace(list))
	t.Logf("get_message_context returned read_state=%q for the target and read_state=%q for the quoted message",
		result.Message.ReadState, result.QuotedMessage.ReadState)
}
