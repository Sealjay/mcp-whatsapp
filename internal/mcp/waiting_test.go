package mcp

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/sealjay/mcp-whatsapp/internal/store"
)

func TestWaitingForReplyAfterReaction(t *testing.T) {
	h := newAllowlistHarness(t, true)
	st := h.server.client.Store()
	ctx := t.Context()
	const me = "447700900099@s.whatsapp.net"
	if err := st.CheckAccount(ctx, me, true, true); err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 1, 3, 0, 0, 0, 0, time.UTC)
	check := func(want bool) {
		t.Helper()
		text, failed := h.call("list_chats", map[string]any{"query": "Alice"})
		var chats []map[string]any
		if failed || json.Unmarshal([]byte(text), &chats) != nil || len(chats) != 1 || chats[0]["last_is_from_me"] != false || chats[0]["last_incoming_reacted_by_me"] != want {
			t.Fatalf("want incoming chat, reacted=%v: %s", want, text)
		}
		t.Log(text)
	}
	react := func(sender, emoji string) {
		t.Helper()
		at = at.Add(time.Second)
		if err := st.RecordReaction(ctx, me, allowedDM, "A1", sender, emoji, at, "r"); err != nil {
			t.Fatal(err)
		}
	}
	check(false)
	react(allowedDM, "❤️")
	check(false)
	react(me, "👍")
	check(true)
	text, failed := h.call("list_messages", map[string]any{"chat_jid": allowedDM})
	if failed || !strings.Contains(text, "👍") || !strings.Contains(text, "❤️") || strings.Contains(text, blockedDM) {
		t.Fatalf("unexpected reactions: %s", text)
	}
	t.Log(text)
	react(me, "")
	check(false)
	react(me, "👍")
	check(true)
	if err := st.StoreMessage(ctx, store.Message{ID: "A2", ChatJID: allowedDM, Sender: "447700900001", Content: "New question", Timestamp: at.Add(time.Minute)}, nil, nil, nil, 0); err != nil {
		t.Fatal(err)
	}
	check(false)
}
