package client

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.mau.fi/whatsmeow"
	waProto "go.mau.fi/whatsmeow/binary/proto"
	wmstore "go.mau.fi/whatsmeow/store"
	"google.golang.org/protobuf/proto"
)

func TestStickerLiveHistoryAndOutgoing(t *testing.T) {
	ctx := context.Background()
	c, sent := newOfflinePairedClient(t, nil)
	s := c.Store()
	if err := s.StoreChat(aliceJID.String(), "Alice", liveTS); err != nil {
		t.Fatal(err)
	}
	c.waClient().Store.Contacts = wmstore.NoopDevice.Contacts
	c.allowedMediaRoot = t.TempDir()
	c.archive = &mediaArchive{cfg: archiveConfig(t, "image", DefaultArchiveFileLimit, DefaultArchiveBudget)}
	data, err := os.ReadFile("../testdata/blue-sticker.webp")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(c.allowedMediaRoot, "blue.webp")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(data)
	stub(c).stickerUpload = func(_ context.Context, payload []byte, kind whatsmeow.MediaType) (whatsmeow.UploadResponse, error) {
		if kind != whatsmeow.MediaImage || !bytes.Equal(payload, data) {
			t.Fatal("upload changed the media encryption type or the sticker bytes")
		}
		return whatsmeow.UploadResponse{
			URL: "https://example.invalid/sticker", DirectPath: "/sticker", MediaKey: retryMediaKey,
			FileSHA256: digest[:], FileEncSHA256: digest[:], FileLength: uint64(len(payload)),
		}, nil
	}
	result := c.sendPrepared(ctx, c.waClient(), aliceJID, SendMediaOptions{Recipient: aliceJID.String(), MediaPath: path, AsSticker: true}, false)
	if !result.Success || result.ID != "SENT-1" || len(*sent) != 1 {
		t.Fatalf("sticker send: %+v", result)
	}
	t.Logf("sticker send: %+v", result)
	msg := (*sent)[0].msg
	sticker := msg.GetStickerMessage()
	if sticker.GetMimetype() != "image/webp" || sticker.GetWidth() != 512 || sticker.GetHeight() != 512 || sticker.GetIsAnimated() {
		t.Fatalf("unexpected sticker protobuf: %v", sticker)
	}
	chat := aliceJID.String()
	liveMsg(c, aliceJID, aliceJID, false, "live-sticker", liveTS, msg)
	history := proto.CloneOf(msg)
	history.StickerMessage.URL = nil
	runHistorySync(c, chat, historyMsg(historyKey(chat, "history-sticker", false, ""), history))
	corrupt := true
	stub(c).downloadMedia = func(_ context.Context, d whatsmeow.DownloadableMessage) ([]byte, error) {
		if d.(*MediaDownloader).GetMediaType() != whatsmeow.MediaImage || d.GetDirectPath() != "/sticker" {
			t.Fatal("download used the wrong media encryption type or locator")
		}
		if corrupt {
			return make([]byte, len(data)), nil
		}
		return data, nil
	}
	if got := c.Download(ctx, "live-sticker", chat, ""); got.Success {
		t.Fatal("download accepted bytes with the wrong hash")
	}
	corrupt = false
	for _, id := range []string{"live-sticker", "history-sticker", result.ID} {
		got := c.Download(ctx, id, chat, "")
		if !got.Success || got.MediaType != "sticker" || !strings.HasSuffix(got.Filename, ".webp") {
			t.Fatalf("%s: %+v", id, got)
		}
		if payload, err := os.ReadFile(got.Path); err != nil || !bytes.Equal(payload, data) {
			t.Fatalf("%s: downloaded bytes differ, error: %v", id, err)
		}
		if state := archiveState(t, s, id); state != "" {
			t.Fatalf("image archive picked up %s: %q", id, state)
		}
	}
}

func TestStickerRejectsInvalidPayloadsBeforeUpload(t *testing.T) {
	valid, err := os.ReadFile("../testdata/blue-sticker.webp")
	if err != nil {
		t.Fatal(err)
	}
	wrongSize := bytes.Clone(valid)
	wrongSize[21] ^= 1 // Change the VP8L frame width.
	badFrame := bytes.Clone(valid[:26])
	binary.LittleEndian.PutUint32(badFrame[4:8], uint32(len(badFrame)-8))
	binary.LittleEndian.PutUint32(badFrame[16:20], 5) // Header only, with RIFF padding.
	animationFlag := append(bytes.Clone(valid[:12]), []byte("VP8X\x0a\x00\x00\x00\x02\x00\x00\x00\xff\x01\x00\xff\x01\x00")...)
	animationFlag = append(animationFlag, valid[12:]...)
	lateAnimation := append(bytes.Clone(valid), []byte("ANMF\x00\x00\x00\x00")...)
	badChunk := append(bytes.Clone(valid), []byte("EXIF\xff\xff\xff\xff")...)
	for _, data := range [][]byte{animationFlag, lateAnimation, badChunk} {
		binary.LittleEndian.PutUint32(data[4:8], uint32(len(data)-8))
	}

	c := &Client{allowedMediaRoot: t.TempDir()}
	for _, tc := range []struct {
		name, ext, want string
		data            []byte
	}{
		{"wrong extension", ".png", "requires a .webp", valid},
		{"wrong size", ".webp", "512", wrongSize},
		{"invalid RIFF size", ".webp", "valid WebP", valid[:len(valid)-1]},
		{"invalid chunk size", ".webp", "valid WebP", badChunk},
		{"corrupt frame", ".webp", "valid WebP", badFrame},
		{"animation flag", ".webp", "animated WebP", animationFlag},
		{"late animation chunk", ".webp", "animated WebP", lateAnimation},
		{"too large", ".webp", "100 KiB", make([]byte, maxStickerBytes+1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(c.allowedMediaRoot, tc.name+tc.ext)
			if err := os.WriteFile(path, tc.data, 0o600); err != nil {
				t.Fatal(err)
			}
			// A nil uploader makes any attempted upload fail the test.
			if _, err := c.uploadSticker(context.Background(), path, nil); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected %q, got %v", tc.want, err)
			}
		})
	}
}

func TestStickerInDisappearingGroup(t *testing.T) {
	msg := &waProto.Message{StickerMessage: &waProto.StickerMessage{}}
	applyDisappearingTimer(msg, 86400)
	if got := msg.GetStickerMessage().GetContextInfo().GetExpiration(); got != 86400 {
		t.Fatalf("sticker expiration = %d, want 86400", got)
	}
}
