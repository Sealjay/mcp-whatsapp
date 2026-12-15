package client

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"go.mau.fi/whatsmeow"
	waProto "go.mau.fi/whatsmeow/binary/proto"
	"golang.org/x/image/riff"
	"golang.org/x/image/webp"
	"google.golang.org/protobuf/proto"
)

const (
	stickerSize     = 512
	maxStickerBytes = 100 << 10
)

func (c *Client) uploadSticker(ctx context.Context, path string, upload func(context.Context, []byte, whatsmeow.MediaType) (whatsmeow.UploadResponse, error)) (*waProto.StickerMessage, error) {
	safePath, err := c.ValidateMediaPath(path)
	if err != nil {
		return nil, fmt.Errorf("media_path rejected: %w", err)
	}
	if !strings.EqualFold(filepath.Ext(safePath), ".webp") {
		return nil, errors.New("as_sticker requires a .webp file")
	}
	file, err := os.Open(safePath)
	if err != nil {
		return nil, fmt.Errorf("open sticker: %w", err)
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxStickerBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read sticker: %w", err)
	}
	if len(data) > maxStickerBytes {
		return nil, errors.New("sticker exceeds the 100 KiB limit")
	}
	if err := validateSticker(data); err != nil {
		return nil, err
	}
	resp, err := upload(ctx, data, whatsmeow.MediaImage)
	if err != nil {
		return nil, fmt.Errorf("error uploading sticker: %w", err)
	}
	return &waProto.StickerMessage{
		Mimetype:      proto.String("image/webp"),
		Width:         proto.Uint32(stickerSize),
		Height:        proto.Uint32(stickerSize),
		IsAnimated:    proto.Bool(false),
		URL:           &resp.URL,
		DirectPath:    &resp.DirectPath,
		MediaKey:      resp.MediaKey,
		FileEncSHA256: resp.FileEncSHA256,
		FileSHA256:    resp.FileSHA256,
		FileLength:    &resp.FileLength,
	}, nil
}

func validateSticker(data []byte) error {
	invalid := errors.New("invalid sticker: expected a valid WebP file")
	dimensions := errors.New("sticker must be 512 × 512 pixels")
	animated := errors.New("animated WebP stickers are unsupported; use a static WebP file")
	if len(data) < 12 || binary.LittleEndian.Uint32(data[4:8]) != uint32(len(data)-8) {
		return invalid
	}
	form, chunks, err := riff.NewReader(bytes.NewReader(data))
	if err != nil || string(form[:]) != "WEBP" {
		return invalid
	}
	// Decode stops at the first image. Check every chunk for animation and
	// malformed lengths, including chunks after the image.
	seenImage := false
	for first := true; ; first = false {
		id, length, chunk, err := chunks.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return invalid
		}
		switch string(id[:]) {
		case "ANIM", "ANMF":
			return animated
		case "VP8X":
			var header [10]byte
			if !first || length != uint32(len(header)) {
				return invalid
			}
			if _, err := io.ReadFull(chunk, header[:]); err != nil {
				return invalid
			}
			if header[0]&0x02 != 0 {
				return animated
			}
			// Bound the canvas before the decoder can allocate its alpha plane.
			if binary.LittleEndian.Uint32(header[4:8])&0xffffff != stickerSize-1 ||
				binary.LittleEndian.Uint32(header[6:10])>>8 != stickerSize-1 {
				return dimensions
			}
		case "VP8 ", "VP8L":
			if seenImage {
				return invalid
			}
			seenImage = true
		}
	}
	config, err := webp.DecodeConfig(bytes.NewReader(data))
	if err != nil || !seenImage {
		return invalid
	}
	if config.Width != stickerSize || config.Height != stickerSize {
		return dimensions
	}
	if _, err := webp.Decode(bytes.NewReader(data)); err != nil {
		return invalid
	}
	return nil
}
