package mcp

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/sealjay/mcp-whatsapp/internal/client"
)

// resultJSON serialises v to JSON and wraps it in a text tool result.
func resultJSON(v any) (*mcp.CallToolResult, error) {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("marshal: %v", err)), nil
	}
	return mcp.NewToolResultText(string(b)), nil
}

// inlineMediaMaxBytes is the size cap for embedding decrypted media bytes
// directly in a download_media tool result. Anything larger stays reachable
// through the returned Path but is not embedded so we don't blow up the
// LLM context (or the transport frame).
const inlineMediaMaxBytes = 5 * 1024 * 1024

// downloadMediaResult builds the CallToolResult returned by the download_media
// tool. The first content block is always the JSON summary (backwards
// compatible with callers that read content[0].text). For successful image,
// sticker or audio downloads whose file is at most inlineMediaMaxBytes, a second
// ImageContent / AudioContent block is appended with the base64-encoded
// bytes so remote MCP clients can view the payload without SCPing from the
// daemon host.
//
// Videos and documents are not embedded (too large or not renderable inline).
// If the file is missing or oversized, the call still succeeds with just the
// JSON block — the tool is still useful and the caller can fetch the file
// out of band via Path.
func downloadMediaResult(r client.DownloadResult) (*mcp.CallToolResult, error) {
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("marshal: %v", err)), nil
	}
	contents := []mcp.Content{mcp.NewTextContent(string(b))}

	if r.Success && (r.MediaType == "image" || r.MediaType == "sticker" || r.MediaType == "audio") && r.Path != "" {
		if inlined, ok := readInlineMedia(r.Path, r.MediaType); ok {
			contents = append(contents, inlined)
		}
	}

	return &mcp.CallToolResult{Content: contents}, nil
}

// readInlineMedia returns an ImageContent or AudioContent block for the file
// at path, or (nil, false) if the file is missing, unreadable, or larger
// than inlineMediaMaxBytes. The MIME type is sniffed via sniffResourceMIME
// (resources.go) so we get the real format regardless of the filename
// WhatsApp assigns (all photos are named `.jpg` even when the underlying
// bytes are WebP, and all voice notes are named `.ogg`).
func readInlineMedia(path, mediaType string) (mcp.Content, bool) {
	data, err := readInlineMediaBytes(path)
	if err != nil {
		return nil, false
	}
	mimeType := sniffResourceMIME(data, mediaType)
	encoded := base64.StdEncoding.EncodeToString(data)
	switch mediaType {
	case "image", "sticker":
		return mcp.NewImageContent(encoded, mimeType), true
	case "audio":
		return mcp.NewAudioContent(encoded, mimeType), true
	}
	return nil, false
}

var errInlineMediaTooLarge = errors.New("media exceeds the 5 MiB inline limit; use download_media with output_path to save it")

func readInlineMediaBytes(path string) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("media is not a regular file")
	}
	if info.Size() > inlineMediaMaxBytes {
		return nil, errInlineMediaTooLarge
	}
	data, err := io.ReadAll(io.LimitReader(file, inlineMediaMaxBytes+1))
	if len(data) > inlineMediaMaxBytes {
		return nil, errInlineMediaTooLarge
	}
	return data, err
}
