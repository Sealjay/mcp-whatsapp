package mcp

import (
	"context"
	"encoding/json"
	"slices"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
)

// TestFlexInt_UnmarshalJSON covers request_sync's count argument, which must
// accept both a JSON number and a JSON string (clients working from a cached
// tool schema that predates the parameter send it as a string).
func TestFlexInt_UnmarshalJSON(t *testing.T) {
	cases := []struct {
		name    string
		in      string
		want    flexInt
		wantErr bool
	}{
		{name: "number", in: `10`, want: 10},
		{name: "numeric string", in: `"10"`, want: 10},
		{name: "empty string", in: `""`, want: 0},
		{name: "null", in: `null`, want: 0},
		{name: "non-numeric string", in: `"abc"`, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var f flexInt
			err := f.UnmarshalJSON([]byte(tc.in))
			if tc.wantErr {
				if err == nil {
					t.Fatalf("UnmarshalJSON(%s): want error, got nil", tc.in)
				}
				return
			}
			if err != nil {
				t.Fatalf("UnmarshalJSON(%s): %v", tc.in, err)
			}
			if f != tc.want {
				t.Errorf("UnmarshalJSON(%s) = %d, want %d", tc.in, f, tc.want)
			}
		})
	}
}

// TestFlexBool_UnmarshalJSON covers request_sync's use_lid argument, same
// string-tolerant contract as flexInt above.
func TestFlexBool_UnmarshalJSON(t *testing.T) {
	cases := []struct {
		name    string
		in      string
		want    flexBool
		wantErr bool
	}{
		{name: "bool true", in: `true`, want: true},
		{name: "string true", in: `"true"`, want: true},
		{name: "string false", in: `"false"`, want: false},
		{name: "empty string leaves zero value", in: `""`, want: false},
		{name: "non-bool string", in: `"maybe"`, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var f flexBool
			err := f.UnmarshalJSON([]byte(tc.in))
			if tc.wantErr {
				if err == nil {
					t.Fatalf("UnmarshalJSON(%s): want error, got nil", tc.in)
				}
				return
			}
			if err != nil {
				t.Fatalf("UnmarshalJSON(%s): %v", tc.in, err)
			}
			if f != tc.want {
				t.Errorf("UnmarshalJSON(%s) = %v, want %v", tc.in, f, tc.want)
			}
		})
	}
}

// TestRequestSync_ArgValidation exercises the handler's own guards (anchor
// enum, non-negative count, required chat_jid) directly through the
// registered tool. All cases here must be rejected before the handler
// reaches s.client, so a nil client is safe.
func TestRequestSync_ArgValidation(t *testing.T) {
	cases := []struct {
		name string
		args map[string]any
	}{
		{name: "missing chat_jid", args: map[string]any{}},
		{name: "invalid anchor", args: map[string]any{"chat_jid": "447967960994@s.whatsapp.net", "anchor": "sideways"}},
		{name: "negative count", args: map[string]any{"chat_jid": "447967960994@s.whatsapp.net", "count": -1}},
		{name: "negative count as string", args: map[string]any{"chat_jid": "447967960994@s.whatsapp.net", "count": "-1"}},
	}
	s := NewServer(nil, nil, false)
	tool, ok := s.MCP().ListTools()["request_sync"]
	if !ok || tool == nil || tool.Handler == nil {
		t.Fatal("request_sync not registered")
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := mcp.CallToolRequest{}
			req.Params.Arguments = tc.args
			res, err := tool.Handler(context.Background(), req)
			if err != nil {
				t.Fatalf("handler returned error: %v", err)
			}
			if !res.IsError {
				t.Fatalf("args %v: want a rejected (IsError) result, got %+v", tc.args, res)
			}
		})
	}
}

// TestDeleteMessage_Scope checks the scope argument's schema and that a
// refused deletion comes back as a JSON result flagged as an error. Argument
// validation happens before the client touches WhatsApp, so a nil client is
// safe.
func TestDeleteMessage_Scope(t *testing.T) {
	s := NewServer(nil, nil, false)
	tool, ok := s.MCP().ListTools()["delete_message"]
	if !ok || tool == nil || tool.Handler == nil {
		t.Fatal("delete_message not registered")
	}
	scope, ok := tool.Tool.InputSchema.Properties["scope"].(map[string]any)
	if !ok {
		t.Fatal("delete_message has no scope argument")
	}
	if enum, _ := scope["enum"].([]string); len(enum) != 2 || enum[0] != "for_everyone" || enum[1] != "for_me" {
		t.Errorf("scope enum = %v, want [for_everyone for_me]", scope["enum"])
	}
	if slices.Contains(tool.Tool.InputSchema.Required, "scope") {
		t.Error("scope must be optional (it defaults to for_everyone)")
	}

	req := mcp.CallToolRequest{}
	req.Params.Arguments = map[string]any{"chat_jid": "447700000001@s.whatsapp.net", "message_id": "a1", "scope": "for_them"}
	res, err := tool.Handler(context.Background(), req)
	if err != nil {
		t.Fatalf("handler returned error: %v", err)
	}
	if !res.IsError || len(res.Content) != 1 {
		t.Fatalf("want one content block flagged as an error, got %+v", res)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(res.Content[0].(mcp.TextContent).Text), &got); err != nil {
		t.Fatalf("result is not JSON: %v", err)
	}
	if got["outcome"] != "refused" || got["scope"] != "for_them" || got["reversible"] != false {
		t.Errorf("result = %v, want a refused, irreversible outcome echoing the scope", got)
	}
}

func TestDeleteMessage_OmittedScopeReturnsLegacySuccess(t *testing.T) {
	const chat = "447700000001@s.whatsapp.net"
	const message = "a1"
	const sender = "447700000002@s.whatsapp.net"

	calls := 0
	handler := mcp.NewTypedToolHandler(deleteMessageHandler(func(_ context.Context, gotChat, gotMessage, gotSender string) error {
		calls++
		if gotChat != chat || gotMessage != message || gotSender != sender {
			t.Fatalf("revoke arguments = %q, %q, %q", gotChat, gotMessage, gotSender)
		}
		return nil
	}, nil))

	req := mcp.CallToolRequest{}
	req.Params.Arguments = map[string]any{"chat_jid": chat, "message_id": message, "sender_jid": sender}
	res, err := handler(context.Background(), req)
	if err != nil || res == nil || res.IsError || len(res.Content) != 1 || res.StructuredContent != nil || calls != 1 {
		t.Fatalf("legacy revoke result = %+v, error = %v, calls = %d", res, err, calls)
	}
	if got, ok := res.Content[0].(mcp.TextContent); !ok || got.Text != "Message deleted" {
		t.Fatalf("legacy success content = %+v", res.Content)
	}
}
