package client

import (
	"sync"

	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/sealjay/mcp-whatsapp/internal/media"
	"github.com/sealjay/mcp-whatsapp/internal/store"
	"github.com/sealjay/mcp-whatsapp/internal/transcribe"
)

// TranscriptionEnabled reports whether a speech-to-text service is configured.
func (c *Client) TranscriptionEnabled() bool { return c.speech.cfg.Enabled() }

// TranscribeAudio returns the transcript of a cached audio message, transcribing
// it on first use and caching the result. The second return value is true when
// the transcript came from the cache.
//
// The audio is downloaded through the normal media path (so the usual size and
// hash checks apply), then sent to the configured speech-to-text service. The
// resulting text is third-party content and must be treated as untrusted.
func (c *Client) TranscribeAudio(ctx context.Context, messageID, chatJID, language string) (*store.Transcript, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 6*time.Minute+15*time.Second)
	defer cancel()
	if !c.speech.cfg.Enabled() {
		return nil, false, transcribe.ErrNotConfigured
	}
	if strings.TrimSpace(messageID) == "" || strings.TrimSpace(chatJID) == "" {
		return nil, false, errors.New("message_id and chat_jid are required")
	}
	if err := c.refuseDeletedForMe(ctx, messageID, chatJID); err != nil {
		return nil, false, err
	}
	if t, err := c.store.GetTranscript(ctx, messageID, chatJID); err != nil {
		return nil, false, err
	} else if t != nil {
		return t, true, nil
	}

	// One transcription at a time: the service is typically CPU-bound.
	c.speech.once.Do(func() { c.speech.slots = make(chan struct{}, 1) })
	select {
	case c.speech.slots <- struct{}{}:
		defer func() { <-c.speech.slots }()
	case <-ctx.Done():
		return nil, false, ctx.Err()
	}
	if err := c.refuseDeletedForMe(ctx, messageID, chatJID); err != nil {
		return nil, false, err
	}
	// Another call may have finished the same message while we waited.
	if t, err := c.store.GetTranscript(ctx, messageID, chatJID); err != nil {
		return nil, false, err
	} else if t != nil {
		return t, true, nil
	}

	dl := c.Download(ctx, messageID, chatJID, "")
	if !dl.Success {
		return nil, false, fmt.Errorf("download audio: %s", dl.Message)
	}
	if dl.MediaType != "audio" {
		return nil, false, fmt.Errorf("message is %q media, not audio", dl.MediaType)
	}
	data, err := transcribe.ReadAudio(dl.Path)
	if err != nil {
		return nil, false, fmt.Errorf("read audio: %w", err)
	}
	if err := c.checkAudioDuration(data); err != nil {
		return nil, false, err
	}

	fn := c.speech.upload
	if fn == nil {
		fn = transcribe.Transcribe
	}
	if err := c.refuseDeletedForMe(ctx, messageID, chatJID); err != nil {
		return nil, false, err
	}
	res, err := fn(ctx, c.speech.cfg, dl.Path, data, language)
	if err != nil {
		return nil, false, err
	}
	t := store.Transcript{
		MessageID: messageID,
		ChatJID:   chatJID,
		Text:      res.Text,
		Language:  res.Language,
		Model:     c.speech.cfg.Model,
		Duration:  res.Duration,
	}
	if err := c.store.PutTranscript(ctx, t); err != nil {
		return nil, false, err
	}
	if err := c.refuseDeletedForMe(ctx, messageID, chatJID); err != nil {
		return nil, false, err
	}
	stored, err := c.store.GetTranscript(ctx, messageID, chatJID)
	if err != nil || stored == nil {
		return &t, false, nil
	}
	return stored, false, nil
}

// checkAudioDuration rejects voice notes longer than the configured limit
// before they are uploaded. Only Ogg/Opus (what WhatsApp voice notes use) can be
// measured here; other formats are left to the service's own limit.
func (c *Client) checkAudioDuration(data []byte) error {
	if !bytes.HasPrefix(data, []byte("OggS")) {
		return nil // Other formats use the service's duration limit.
	}
	// Voice notes from WhatsApp do not flag the last page as end of stream, so
	// the strict analyser used for sending would reject every one of them.
	secs, err := media.OggOpusDuration(data)
	if err != nil {
		return fmt.Errorf("analyze Ogg audio: %w", err)
	}
	if limit := c.speech.cfg.MaxSecondsOrDefault(); uint64(secs) > uint64(limit) {
		return fmt.Errorf("audio is %ds long; the transcription limit is %ds (WHATSAPP_MCP_TRANSCRIBE_MAX_SECONDS)", secs, limit)
	}
	return nil
}

// transcriptionService owns speech configuration, upload and concurrency.
type transcriptionService struct {
	cfg    transcribe.Config
	upload func(ctx context.Context, cfg transcribe.Config, path string, data []byte, language string) (transcribe.Result, error)
	once   sync.Once
	slots  chan struct{}
}
