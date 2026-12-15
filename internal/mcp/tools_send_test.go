package mcp

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/sealjay/mcp-whatsapp/internal/client"
)

func TestSendMessageMentionsArgument(t *testing.T) {
	tool := NewServer(&client.Client{}, nil, false).MCP().GetTool("send_message")
	schema := tool.Tool.InputSchema
	property, _ := schema.Properties["mentions"].(map[string]any)
	items, _ := property["items"].(map[string]any)
	if property["type"] != "array" || items["type"] != "string" || slices.Contains(schema.Required, "mentions") {
		t.Fatalf("mentions must be an optional string array: %+v", schema)
	}

	var req mcp.CallToolRequest
	req.Params.Arguments = map[string]any{
		"recipient": "447700900001",
		"message":   "Thanks, @447700900002!",
		"mentions":  []string{"447700900002@s.whatsapp.net"},
	}
	res, err := tool.Handler(context.Background(), req)
	if err != nil || res == nil || len(res.Content) != 1 {
		t.Fatalf("call result=%+v, error=%v", res, err)
	}
	content, ok := mcp.AsTextContent(res.Content[0])
	var got client.SendResult
	if !ok || json.Unmarshal([]byte(content.Text), &got) != nil ||
		got.Success || got.ID != "" || !strings.Contains(got.Message, "group recipient") {
		t.Fatalf("expected a JSON refusal, got %+v", res)
	}
}

// TestSendMessage_LinkPreviewDefault checks that link_preview is optional,
// advertised as true, and that the handler's decoded arguments ask for a
// preview unless the caller passes false.
func TestSendMessage_LinkPreviewDefault(t *testing.T) {
	s := NewServer(nil, nil, false)
	tool, ok := s.MCP().ListTools()["send_message"]
	if !ok || tool == nil || tool.Handler == nil {
		t.Fatal("send_message not registered")
	}
	prop, ok := tool.Tool.InputSchema.Properties["link_preview"].(map[string]any)
	if !ok {
		t.Fatal("send_message has no link_preview argument")
	}
	if prop["default"] != true {
		t.Errorf("link_preview default = %v, want true", prop["default"])
	}
	if slices.Contains(tool.Tool.InputSchema.Required, "link_preview") {
		t.Error("link_preview must be optional (it defaults to true)")
	}

	cases := []struct {
		name string
		args map[string]any
		want bool
	}{
		{name: "omitted", args: map[string]any{"recipient": "447700000001", "message": "hi"}, want: true},
		{name: "true", args: map[string]any{"recipient": "447700000001", "message": "hi", "link_preview": true}, want: true},
		{name: "false", args: map[string]any{"recipient": "447700000001", "message": "hi", "link_preview": false}, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := mcp.CallToolRequest{}
			req.Params.Arguments = tc.args
			var a sendMessageArgs
			if err := req.BindArguments(&a); err != nil {
				t.Fatalf("BindArguments: %v", err)
			}
			if got := a.linkPreview(); got != tc.want {
				t.Errorf("linkPreview() = %v, want %v", got, tc.want)
			}
		})
	}
}
