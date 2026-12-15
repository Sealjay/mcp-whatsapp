package mcp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sealjay/mcp-whatsapp/internal/client"
	"github.com/sealjay/mcp-whatsapp/internal/store"
)

type offlineStickerTransport struct{}

func (offlineStickerTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("offline sticker fixture")
}

func TestStickerMCPWorkflow(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	// Client construction normally checks the upstream version. Block that
	// lookup even when this test runs on a machine with network access.
	c, err := func() (*client.Client, error) {
		original := http.DefaultClient
		http.DefaultClient = &http.Client{Transport: offlineStickerTransport{}}
		defer func() { http.DefaultClient = original }()
		return client.New(context.Background(), client.Config{
			StoreDir: dir, Store: st, AllowedMediaRoot: dir,
			Logger: client.NewStderrLogger("test", "ERROR", false),
		})
	}()
	if err != nil {
		t.Fatal(err)
	}
	defer c.Disconnect()

	data, err := os.ReadFile("../testdata/blue-sticker.webp")
	if err != nil {
		t.Fatal(err)
	}
	const chat, id, name = "447700000001@s.whatsapp.net", "BLUE-STICKER", "sticker_blue.webp"
	stamp := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	if err := st.StoreChat(chat, "Fixture chat", stamp); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	if err := st.StoreMessage(context.Background(), store.Message{
		ID: id, ChatJID: chat, Sender: "447700000001", Timestamp: stamp, MediaType: "sticker", Filename: name,
	}, nil, sum[:], nil, uint64(len(data))); err != nil {
		t.Fatal(err)
	}
	cacheDir := filepath.Join(dir, chat, hex.EncodeToString([]byte(id)))
	if err := os.MkdirAll(cacheDir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(cacheDir, name)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	NewServer(c, nil, false).AttachHTTP(mux)
	call := func(method, params string) json.RawMessage {
		t.Helper()
		body := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":%q,"params":%s}`, method, params)
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		recorder := httptest.NewRecorder()
		mux.ServeHTTP(recorder, req)
		raw := recorder.Body.Bytes()
		if _, event, ok := bytes.Cut(raw, []byte("data: ")); ok {
			raw, _, _ = bytes.Cut(event, []byte("\n"))
		}
		var response struct{ Result json.RawMessage }
		if err := json.Unmarshal(raw, &response); recorder.Code != http.StatusOK || err != nil || len(response.Result) == 0 {
			t.Fatalf("%s: HTTP %d, %s", method, recorder.Code, raw)
		}
		return response.Result
	}
	type content struct {
		Text, MIMEType string
		Data           []byte
	}
	tool := func(name, args string) []content {
		t.Helper()
		var result struct {
			IsError bool
			Content []content
		}
		raw := call("tools/call", fmt.Sprintf(`{"name":%q,"arguments":%s}`, name, args))
		if err := json.Unmarshal(raw, &result); err != nil || result.IsError || len(result.Content) == 0 {
			t.Fatalf("%s: %s", name, raw)
		}
		return result.Content
	}

	listing := tool("list_messages", fmt.Sprintf(`{"chat_jid":%q,"include_context":false}`, chat))[0].Text
	if !strings.Contains(listing, "[sticker - Message ID: "+id) {
		t.Fatalf("sticker missing from listing: %s", listing)
	}
	download := tool("download_media", fmt.Sprintf(`{"chat_jid":%q,"message_id":%q}`, chat, id))
	var summary client.DownloadResult
	if err := json.Unmarshal([]byte(download[0].Text), &summary); err != nil || !summary.Success || summary.MediaType != "sticker" ||
		summary.Filename != name || len(download) != 2 || download[1].MIMEType != "image/webp" || !bytes.Equal(download[1].Data, data) {
		t.Fatalf("unexpected sticker download: %+v", download)
	}
	uri := mediaURIPrefix + url.QueryEscape(chat) + "/" + id
	var resource struct {
		Contents []struct {
			URI, MIMEType string
			Blob          []byte
		}
	}
	raw := call("resources/read", fmt.Sprintf(`{"uri":%q}`, uri))
	if err := json.Unmarshal(raw, &resource); err != nil || len(resource.Contents) != 1 || resource.Contents[0].URI != uri ||
		resource.Contents[0].MIMEType != "image/webp" || !bytes.Equal(resource.Contents[0].Blob, data) {
		t.Fatalf("unexpected sticker resource: %s", raw)
	}
	refusal := tool("send_file", fmt.Sprintf(`{"recipient":%q,"media_path":%q,"as_sticker":true,"view_once":true}`, chat, path))
	var send client.SendResult
	if err := json.Unmarshal([]byte(refusal[0].Text), &send); err != nil || send.Success || !strings.Contains(send.Message, "cannot be combined") {
		t.Fatalf("unexpected sticker send response: %s", refusal[0].Text)
	}
	t.Logf("list_messages: %s", strings.TrimSpace(listing))
	t.Logf("download_media: %s (%s, %d bytes)", summary.Message, download[1].MIMEType, len(download[1].Data))
	t.Logf("resources/read: %s, %d bytes", resource.Contents[0].MIMEType, len(resource.Contents[0].Blob))
	t.Logf("send_file: %s", send.Message)
}
