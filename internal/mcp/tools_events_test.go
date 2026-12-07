package mcp

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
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
