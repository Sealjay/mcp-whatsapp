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
