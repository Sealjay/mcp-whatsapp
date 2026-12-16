package client

import (
	"github.com/sealjay/mcp-whatsapp/internal/transfer/port"

	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sealjay/mcp-whatsapp/internal/store"
)

func TestPrepareTransferMediaUsesAnOlderCacheRowAndRechecksVisibility(t *testing.T) {
	ctx := t.Context()
	s, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	const chat = "447700000001@s.whatsapp.net"
	payload := []byte("%PDF-1.7\nfixture\n%%EOF\n")
	digest := sha256.Sum256(payload)
	c := newClientWithStore(t, s)
	connected := true
	now := time.Now()
	if err := s.StoreChat(chat, "Test", now); err != nil {
		t.Fatal(err)
	}
	makeGrant := func(id string) (port.PreparedTransferMedia, string) {
		t.Helper()
		// Older cached rows did not require a direct path. The verified
		// file can be exported even after the original URL disappears.
		err := s.StoreMessage(ctx, store.Message{
			ID: id, ChatJID: chat, Sender: "447700000001", MediaType: "document",
			Filename: "older.pdf", Timestamp: now,
		}, nil, digest[:], nil, uint64(len(payload)))
		if err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(s.Dir(), chat, hex.EncodeToString([]byte(id)))
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		cache := filepath.Join(dir, "older.pdf")
		if err := os.WriteFile(cache, payload, 0o600); err != nil {
			t.Fatal(err)
		}
		grant, err := c.prepareTransferMedia(ctx, id, chat, func() bool { return connected })
		if err != nil {
			t.Fatal(err)
		}
		return grant, cache
	}
	assertUnavailable := func(g port.PreparedTransferMedia) {
		t.Helper()
		if g.Check(ctx) == nil {
			t.Fatal("metadata still available")
		}
		if f, err := g.Open(ctx); err == nil {
			f.Close()
			t.Fatal("attachment still available")
		}
	}

	grant, _ := makeGrant("legacy-document")
	file, err := grant.Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(file)
	file.Close()
	if err != nil || !bytes.Equal(data, payload) || grant.Filename != "older.pdf" || grant.Size != int64(len(payload)) {
		t.Fatalf("unexpected cached attachment: %v, %q, %d", err, grant.Filename, grant.Size)
	}
	if _, err := s.MarkDeletedForMe(ctx, chat, "legacy-document", now); err != nil {
		t.Fatal(err)
	}
	assertUnavailable(grant)

	grant, _ = makeGrant("revoked")
	if _, err := s.ApplyRevoke(ctx, chat, "revoked", store.Author{Senders: []string{"447700000001"}}, now); err != nil {
		t.Fatal(err)
	}
	assertUnavailable(grant)

	grant, cache := makeGrant("tampered")
	if err := os.WriteFile(cache, bytes.Repeat([]byte{0xff}, len(payload)), 0o600); err != nil {
		t.Fatal(err)
	}
	if f, err := grant.Open(ctx); err == nil {
		f.Close()
		t.Fatal("opened a file whose digest changed")
	}
	connected = false
	assertUnavailable(grant)
}

func TestTransferRecipientRequiresADirectOrGroupJID(t *testing.T) {
	for _, value := range []string{"", "abc", "123@broadcast", "abc@s.whatsapp.net", "123:7@s.whatsapp.net", "123-@g.us", "42@example.com", "123@s.whatsapp.net@invalid", "123:65536@s.whatsapp.net"} {
		if _, err := parseTransferRecipient(value); err == nil {
			t.Errorf("accepted %q", value)
		}
	}
	for _, value := range []string{"447700000001", "447700000001@s.whatsapp.net", "54912345@lid", "123-456@g.us", "123@g.us"} {
		if _, err := parseTransferRecipient(value); err != nil {
			t.Errorf("refused %q: %v", value, err)
		}
	}
}
