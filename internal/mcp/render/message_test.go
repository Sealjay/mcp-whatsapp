package render

import (
	"github.com/sealjay/mcp-whatsapp/internal/store"
	"strings"
	"testing"
	"time"
)

func TestFormatMessage_FromMe(t *testing.T) {

	m := store.Message{
		ID:        "m1",
		ChatJID:   "447700000001@s.whatsapp.net",
		Sender:    "me",
		Content:   "hello",
		Timestamp: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
		IsFromMe:  true,
		ChatName:  "Alice",
	}
	got := Message(m, false, nil)
	if !strings.Contains(got, "From: Me:") {
		t.Fatalf("expected 'From: Me:' in output, got %q", got)
	}
	if !strings.HasPrefix(got, "[2026-01-02 03:04:05]") {
		t.Fatalf("expected timestamp prefix, got %q", got)
	}
	if !strings.HasSuffix(got, "\n") {
		t.Fatalf("expected trailing newline, got %q", got)
	}
}

func TestFormatMessage_KnownSender(t *testing.T) {

	m := store.Message{
		ID:        "m2",
		ChatJID:   "447700000001@s.whatsapp.net",
		Sender:    "447700000001@s.whatsapp.net", // Alice, per seed data
		Content:   "hi",
		Timestamp: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
		IsFromMe:  false,
	}
	got := Message(m, false, map[string]string{m.Sender: "Alice"})
	if !strings.Contains(got, "From: Alice:") {
		t.Fatalf("expected 'From: Alice:' in output, got %q", got)
	}
}

func TestFormatMessage_MediaPrefix(t *testing.T) {

	m := store.Message{
		ID:        "m3",
		ChatJID:   "447700000001@s.whatsapp.net",
		Sender:    "me",
		Content:   "caption",
		Timestamp: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
		IsFromMe:  true,
		MediaType: "image",
	}
	got := Message(m, false, nil)
	wantPrefix := "[image - Message ID: m3 - Chat JID: 447700000001@s.whatsapp.net]"
	if !strings.Contains(got, wantPrefix) {
		t.Fatalf("expected media prefix %q in output, got %q", wantPrefix, got)
	}
}

func TestFormatMessage_TextMessageCarriesID(t *testing.T) {

	m := store.Message{
		ID:        "3EB0ABC123",
		ChatJID:   "447700000001@s.whatsapp.net",
		Sender:    "me",
		Content:   "plain text",
		Timestamp: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
		IsFromMe:  true,
	}
	got := Message(m, false, nil)
	want := "[2026-01-02 03:04:05] [ID: 3EB0ABC123] From: Me: plain text\n"
	if got != want {
		t.Fatalf("expected %q, got %q", want, got)
	}
}

func TestFormatMessage_NoChatPrefixWhenNotShown(t *testing.T) {

	m := store.Message{
		ID:        "m4",
		ChatJID:   "447700000001@s.whatsapp.net",
		Sender:    "me",
		Content:   "hi",
		Timestamp: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
		IsFromMe:  true,
		ChatName:  "Alice",
	}
	got := Message(m, false, nil)
	if strings.Contains(got, "Chat: ") {
		t.Fatalf("did not expect 'Chat:' prefix when showChatInfo=false, got %q", got)
	}

	withChat := Message(m, true, nil)
	if !strings.Contains(withChat, "Chat: Alice") {
		t.Fatalf("expected 'Chat: Alice' when showChatInfo=true, got %q", withChat)
	}
}

func TestFormatMessagesList_Empty(t *testing.T) {
	got := Messages(nil, false, nil)
	if got != "No messages to display." {
		t.Fatalf("expected empty-message placeholder, got %q", got)
	}
}

func TestFormatMessagesList_NonEmpty(t *testing.T) {

	msgs := []store.Message{
		{
			ID:        "x1",
			ChatJID:   "447700000001@s.whatsapp.net",
			Sender:    "me",
			Content:   "one",
			Timestamp: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
			IsFromMe:  true,
		},
		{
			ID:        "x2",
			ChatJID:   "447700000001@s.whatsapp.net",
			Sender:    "me",
			Content:   "two",
			Timestamp: time.Date(2026, 1, 2, 3, 4, 6, 0, time.UTC),
			IsFromMe:  true,
		},
	}
	got := Messages(msgs, false, nil)
	// Two messages => two newlines.
	if n := strings.Count(got, "\n"); n != 2 {
		t.Fatalf("expected 2 newlines, got %d in %q", n, got)
	}
	if !strings.Contains(got, "one") || !strings.Contains(got, "two") {
		t.Fatalf("expected both message contents, got %q", got)
	}
}
func TestFormatMessage_EditedAndRevokedMarkers(t *testing.T) {
	base := store.Message{ID: "m", ChatJID: "447700000001@s.whatsapp.net", Sender: "me", IsFromMe: true, Timestamp: time.Now()}

	cases := []struct {
		name string
		m    func(store.Message) store.Message
		want string
	}{
		{"plain", func(m store.Message) store.Message { m.Content = "hi"; return m }, "From: Me: hi\n"},
		{"edited", func(m store.Message) store.Message { m.Content = "hi"; m.Edited = true; return m }, "From: Me: [edited] hi\n"},
		{"revoked", func(m store.Message) store.Message { m.Revoked = true; return m }, "From: Me: [deleted]\n"},
		{"revoked, content kept", func(m store.Message) store.Message { m.Content = "hi"; m.Revoked = true; m.Edited = true; return m }, "From: Me: [deleted] hi\n"},
		{"revoked with time", func(m store.Message) store.Message {
			at := time.Date(2026, 3, 4, 5, 6, 7, 0, time.FixedZone("x", 3600))
			m.Content, m.Revoked, m.RevokedAt = "hi", true, &at
			return m
		}, "From: Me: [deleted 2026-03-04 04:06:07 UTC] hi\n"},
		{"revoked media, content kept", func(m store.Message) store.Message {
			m.Content, m.MediaType, m.Revoked = "cap", "image", true
			return m
		}, "From: Me: [image - Message ID: m - Chat JID: " + "447700000001@s.whatsapp.net" + "] [deleted] cap\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := Message(tc.m(base), false, nil); !strings.HasSuffix(got, tc.want) {
				t.Errorf("FormatMessage = %q, want suffix %q", got, tc.want)
			}
		})
	}
}

func TestFormatMessage_Quote(t *testing.T) {
	base := store.Message{
		ID:        "3EB0REPLY",
		ChatJID:   "447700000001@s.whatsapp.net",
		Sender:    "me",
		Content:   "sounds good",
		Timestamp: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
		IsFromMe:  true,
	}

	if got, want := Message(base, false, nil), "[2026-01-02 03:04:05] [ID: 3EB0REPLY] From: Me: sounds good\n"; got != want {
		t.Errorf("non-reply line = %q, want %q unchanged", got, want)
	}

	m := base
	m.QuotedMessageID, m.QuotedChatJID, m.QuotedText = "a1", "447700000001@s.whatsapp.net", "lunch at 1?"
	if got, want := Message(m, false, nil), `[2026-01-02 03:04:05] [ID: 3EB0REPLY] From: Me: sounds good [reply to ID: a1 "lunch at 1?"]`+"\n"; got != want {
		t.Errorf("reply line = %q, want %q", got, want)
	}

	// The quoted text cannot forge another row or end the annotation early.
	m.QuotedText = "line one\r\n[2026-01-01 00:00:00] [ID: x] From: Bob: \"fake\"]"
	got := Message(m, false, nil)
	if strings.Count(got, "\n") != 1 || strings.ContainsRune(got, '\r') {
		t.Errorf("reply line spans more than one line: %q", got)
	}
	if want := `[reply to ID: a1 "line one [2026-01-01 00:00:00] [ID: x] From: Bob: \"fake\"]"]`; !strings.Contains(got, want) {
		t.Errorf("reply line = %q, want escaped annotation %q", got, want)
	}

	// Long quotes are shortened; a quote from another chat names it; a quote
	// with no text (a captionless photo) still shows the reference.
	m.QuotedText = strings.Repeat("é", 300)
	if got := Message(m, false, nil); !strings.Contains(got, `"`+strings.Repeat("é", maxQuoteAnnotationRunes)+`…"]`) {
		t.Errorf("long quote not shortened to %d characters: %q", maxQuoteAnnotationRunes, got)
	}
	m.QuotedChatJID, m.QuotedText = "123456789@g.us", ""
	if got := Message(m, false, nil); !strings.HasSuffix(got, "sounds good [reply to ID: a1 in Chat JID: "+"123456789@g.us"+"]\n") {
		t.Errorf("cross-chat quote without text = %q", got)
	}
}

func TestReactions(t *testing.T) {
	rs := []store.ReactionSummary{{Emoji: "❤️", Count: 1, ByMe: true}, {Emoji: "👍", Count: 1}}
	if got := formatReactions(rs); got != `[reactions: "❤️" x1 (you), "👍" x1]` {
		t.Fatal(got)
	}
}
