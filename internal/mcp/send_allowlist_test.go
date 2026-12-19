package mcp

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
)

const (
	sendOK    = "15550000001@s.whatsapp.net"
	sendOther = "15550000002@s.whatsapp.net"
)

func TestSendAllowlistLimitsMutationsOnly(t *testing.T) {
	s := NewServerWithOptions(nil, nil, Options{SendAllowedChats: []string{sendOK}})
	called := 0
	next := func(context.Context, mcp.CallToolRequest, targetArgs) (*mcp.CallToolResult, error) {
		called++
		return mcp.NewToolResultText("ok"), nil
	}
	cases := []struct {
		name    string
		access  toolAccess
		target  string
		args    map[string]any
		refused bool
	}{
		{"send to listed", fullAccess, "recipient", map[string]any{"recipient": sendOK}, false},
		{"send to unlisted", fullAccess, "recipient", map[string]any{"recipient": sendOther}, true},
		{"mutate unlisted chat", fullAccess, "chat_jid", map[string]any{"chat_jid": sendOther}, true},
		{"missing target", fullAccess, "recipient", map[string]any{}, true},
		{"read unlisted", readOnlyAccess, "chat_jid", map[string]any{"chat_jid": sendOther}, false},
		{"quoted author need not be listed", fullAccess, "chat_jid", map[string]any{"chat_jid": sendOK, "sender_jid": sendOther}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before := called
			req := mcp.CallToolRequest{}
			req.Params.Arguments = tc.args
			res, err := scopedSpec(s, mcp.NewTool("x"), tc.access, tc.target, next).handler(context.Background(), req)
			if err != nil {
				t.Fatal(err)
			}
			if res.IsError != tc.refused || (called == before) != tc.refused {
				t.Fatalf("refused=%v called=%v, want refused=%v", res.IsError, called != before, tc.refused)
			}
		})
	}
}

func TestSendAllowlistRemovesAccountWideMutations(t *testing.T) {
	tools := NewServerWithOptions(nil, nil, Options{SendAllowedChats: []string{sendOK}}).MCP().ListTools()
	var names []string
	for name := range tools {
		names = append(names, name)
	}
	for _, gone := range []string{"block_contact", "create_group", "join_group_with_link", "set_status_message", "set_privacy_setting", "send_presence"} {
		if slices.Contains(names, gone) {
			t.Errorf("%s should be removed", gone)
		}
	}
	for _, kept := range []string{"send_message", "list_messages", "get_blocklist", "transcribe_audio"} {
		if !slices.Contains(names, kept) {
			t.Errorf("%s should remain", kept)
		}
	}
}

func TestSendAllowlistInstructions(t *testing.T) {
	s := NewServerWithOptions(nil, nil, Options{SendAllowedChats: []string{sendOK}})
	res := initializeResult(t, s)
	if !strings.Contains(res, "Sending is restricted") {
		t.Fatalf("instructions do not report the mode: %s", res)
	}
}

func initializeResult(t *testing.T, s *Server) string {
	t.Helper()
	msg := s.MCP().HandleMessage(context.Background(), []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`))
	b, err := json.Marshal(msg)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// A differently cased duplicate key binds to the same field, so the check must
// see what the handler sees.
func TestSendAllowlistChecksTheDecodedRecipient(t *testing.T) {
	s := NewServerWithOptions(nil, nil, Options{SendAllowedChats: []string{sendOK}})
	var got []string
	spec := scopedSpec(s, mcp.NewTool("send_message"), fullAccess, "recipient", func(_ context.Context, _ mcp.CallToolRequest, a targetArgs) (*mcp.CallToolResult, error) {
		got = append(got, a.Recipient)
		return mcp.NewToolResultText("ok"), nil
	})
	for _, raw := range []string{
		`{"recipient":"` + sendOK + `","RECIPIENT":"` + sendOther + `"}`,
		`{"RECIPIENT":"` + sendOther + `","recipient":"` + sendOK + `"}`,
	} {
		req := mcp.CallToolRequest{}
		req.Params.Arguments = json.RawMessage(raw)
		if _, err := spec.handler(context.Background(), req); err != nil {
			t.Fatal(err)
		}
	}
	if slices.Contains(got, sendOther) {
		t.Fatalf("handler reached with an unlisted recipient: %v", got)
	}
}
