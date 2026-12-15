package client

import (
	"context"
	"fmt"
	"mime"
	"os"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	"go.mau.fi/whatsmeow"
	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/types"

	"github.com/sealjay/mcp-whatsapp/internal/media"
	"github.com/sealjay/mcp-whatsapp/internal/ratelimit"
	"github.com/sealjay/mcp-whatsapp/internal/security"
	"github.com/sealjay/mcp-whatsapp/internal/store"
)

// SendResult is the public return value from Send/SendMediaWithOptions.
type SendResult struct {
	Success bool
	Message string
	ID      string
	Outcome string `json:"Outcome,omitempty"`
}

// SendMediaOptions bundles the inputs to SendMediaWithOptions so callers can
// add per-message flags (view_once, etc.) without growing the argument list.
type SendMediaOptions struct {
	Recipient string
	Caption   string
	MediaPath string
	ViewOnce  bool
	AsSticker bool
	// linkPreview asks a text send (no MediaPath) to attach a link preview;
	// only Send sets it.
	linkPreview bool
	// Converted voice data is produced from an allowlisted input, never a caller-supplied temp path.
	convertedVoice []byte
}

// Send sends a text message. When linkPreview is true and the daemon has
// link previews enabled, the first http(s) URL in message gets a preview card;
// if the preview cannot be built in time the text goes out plain.
func (c *Client) Send(ctx context.Context, recipient, message string, linkPreview bool) SendResult {
	return c.send(ctx, SendMediaOptions{Recipient: recipient, Caption: message, linkPreview: linkPreview})
}

// SendMediaWithOptions is the extensible entry point for media sends.
func (c *Client) SendMediaWithOptions(ctx context.Context, opts SendMediaOptions) SendResult {
	opts.linkPreview = false
	return c.send(ctx, opts)
}

// SendVoiceNote confines the caller's input before conversion. Only bytes read
// from the converter's own output cross the boundary, never an unchecked path.
func (c *Client) SendVoiceNote(ctx context.Context, recipient, path string, viewOnce bool) (SendResult, error) {
	safe, err := c.ValidateMediaPath(path)
	if err != nil {
		return SendResult{}, err
	}
	if safe == "" {
		return SendResult{}, fmt.Errorf("media_path is required")
	}
	opts := SendMediaOptions{Recipient: recipient, MediaPath: safe, ViewOnce: viewOnce}
	if !strings.HasSuffix(strings.ToLower(safe), ".ogg") {
		output, err := media.ConvertToOpusOgg(ctx, safe)
		if err != nil {
			return SendResult{}, fmt.Errorf("audio conversion failed: %w (install ffmpeg, or call send_file for raw audio)", err)
		}
		defer os.Remove(output)
		opts.convertedVoice, err = os.ReadFile(output)
		if err != nil {
			return SendResult{}, err
		}
		opts.MediaPath = output
	}
	return c.send(ctx, opts), nil
}

// send is the unified implementation shared by Send and SendMediaWithOptions.
func (c *Client) send(ctx context.Context, opts SendMediaOptions) SendResult {
	if opts.AsSticker && (opts.MediaPath == "" || opts.Caption != "" || opts.ViewOnce) {
		return SendResult{Message: "as_sticker requires media_path and cannot be combined with caption or view_once"}
	}
	wa := c.waClient()
	if !c.isConnected() {
		return SendResult{Success: false, Message: "Not connected to WhatsApp"}
	}

	recipientJID, err := parseRecipient(opts.Recipient)
	if err != nil {
		return SendResult{Success: false, Message: err.Error()}
	}

	if err := c.checkSendRate(ctx, recipientJID); err != nil {
		return SendResult{Success: false, Message: err.Error()}
	}

	return c.sendPrepared(ctx, wa, recipientJID, opts, false)
}

// sendPrepared is shared by direct sends and single-use transfer admissions.
// Both paths charge the limiter before reaching here.
func (c *Client) sendPrepared(ctx context.Context, wa *whatsmeow.Client, recipient types.JID, opts SendMediaOptions, transfer bool) SendResult {
	timer, err := c.disappearingTimer(ctx, wa, recipient)
	if err != nil {
		return SendResult{Message: err.Error()}
	}
	if transfer && (!c.validTransferSession(wa) || ctx.Err() != nil) {
		return SendResult{Message: "WhatsApp session or upload no longer available"}
	}
	msg := &waProto.Message{}
	if opts.AsSticker {
		upload := c.stickerUpload
		if upload == nil {
			upload = wa.Upload
		}
		sticker, err := c.uploadSticker(ctx, opts.MediaPath, upload)
		if err != nil {
			return SendResult{Message: err.Error()}
		}
		msg.StickerMessage = sticker
	} else if opts.MediaPath != "" {
		if err := c.attachMedia(ctx, wa, msg, opts); err != nil {
			if transfer {
				return SendResult{Message: "Could not prepare or upload the attachment to WhatsApp"}
			}
			return SendResult{Message: err.Error()}
		}
	} else {
		msg = c.textMessage(ctx, opts, nil)
	}
	applyDisappearingTimer(msg, timer)

	return c.sendPayload(ctx, wa, recipient, opts, transfer, msg)
}

func (c *Client) sendPayload(ctx context.Context, wa *whatsmeow.Client, recipient types.JID, opts SendMediaOptions, transfer bool, msg *waProto.Message) SendResult {
	if transfer && (!c.validTransferSession(wa) || ctx.Err() != nil) {
		return SendResult{Message: "WhatsApp session or upload no longer available"}
	}
	resp, err := c.sendWithSession(ctx, wa, recipient, msg)
	if err != nil {
		return SendResult{Message: "WhatsApp send outcome is unknown. Check the chat before trying again."}
	}
	c.persistSent(ctx, recipient, resp.ID, opts.Caption, opts.MediaPath, msg)
	return SendResult{
		Success: true,
		Message: fmt.Sprintf("Message sent to %s", opts.Recipient),
		ID:      resp.ID,
	}
}

func (c *Client) textMessage(ctx context.Context, opts SendMediaOptions, mentions []string) *waProto.Message {
	ext := c.textLinkPreview(ctx, opts)
	if len(mentions) > 0 {
		if ext == nil {
			ext = &waProto.ExtendedTextMessage{Text: proto.String(opts.Caption)}
		}
		ext.ContextInfo = &waProto.ContextInfo{MentionedJID: mentions}
	}
	if ext != nil {
		return &waProto.Message{ExtendedTextMessage: ext}
	}
	return &waProto.Message{Conversation: proto.String(opts.Caption)}
}

// textLinkPreview returns the ExtendedTextMessage carrying a link preview for
// a text send, or nil to send plain text: previews off for the daemon or the
// call, no URL in the text, or any failure building the preview.
func (c *Client) textLinkPreview(ctx context.Context, opts SendMediaOptions) *waProto.ExtendedTextMessage {
	if c.linkPreview == nil || !opts.linkPreview || opts.MediaPath != "" {
		return nil
	}
	matched := firstURL(opts.Caption)
	if matched == "" {
		return nil
	}
	ext, err := c.linkPreview.build(ctx, opts.Caption)
	if err != nil {
		c.log.Infof("Link preview skipped: preview unavailable")
		return nil
	}
	return ext
}

// checkSendRate applies the daemon-side rate limit to an outbound message —
// defense-in-depth against a client (or the LLM driving it) fanning out sends
// faster than WhatsApp tolerates. The operator override rides on a context
// value the MCP layer only sets when the request carried the
// X-Rate-Limit-Override header, which the model cannot forge.
func (c *Client) checkSendRate(ctx context.Context, recipientJID types.JID) error {
	if c.limiter == nil {
		return nil
	}
	if ratelimit.BypassFromContext(ctx) {
		c.log.Warnf("RATE LIMIT OVERRIDE: send to %s bypassed the limiter via X-Rate-Limit-Override", c.redactor.JID(recipientJID.String()))
		return nil
	}
	isContact := c.IsKnownContact(recipientJID)
	if d := c.limiter.AllowSend(isContact); !d.Allowed {
		c.log.Warnf("Rate limited: send to %s denied (%s); retry in %s", c.redactor.JID(recipientJID.String()), d.Reason, d.RetryAfter.Round(time.Second))
		return fmt.Errorf(
			"rate limited: %s — retry in %s (set the X-Rate-Limit-Override header to bypass; see the daemon rate-limit docs)",
			d.Reason, d.RetryAfter.Round(time.Second))
	}
	return nil
}

// sendMessage sends msg to `to` after checkSendRate admits it. Replies,
// reactions, polls, poll votes, events and contact cards all send through it, so none
// of them bypasses the limiter. send and inviteParticipant check the limiter
// themselves before uploading media or building the invite, and the
// history-sync request to our own phone is not a chat message.
func (c *Client) sendMessage(ctx context.Context, to types.JID, msg *waProto.Message) (whatsmeow.SendResponse, error) {
	return c.sendMessageWithSession(ctx, c.waClient(), to, msg)
}

func (c *Client) sendMessageWithSession(ctx context.Context, wa *whatsmeow.Client, to types.JID, msg *waProto.Message) (whatsmeow.SendResponse, error) {
	if err := c.checkSendRate(ctx, to); err != nil {
		return whatsmeow.SendResponse{}, err
	}
	return c.sendWithSession(ctx, wa, to, msg)
}

func (c *Client) sendWithSession(ctx context.Context, wa *whatsmeow.Client, to types.JID, msg *waProto.Message, extra ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error) {
	if c.waSend != nil {
		return c.waSend(ctx, to, msg, extra...)
	}
	return wa.SendMessage(ctx, to, msg, extra...)
}

func (c *Client) disappearingTimer(ctx context.Context, wa *whatsmeow.Client, chat types.JID) (uint32, error) {
	if chat.Server != types.GroupServer {
		return 0, nil
	}
	gi, err := c.groupSendInfo(ctx, wa, chat)
	if err != nil {
		return 0, err
	}
	return gi.DisappearingTimer, nil
}

func (c *Client) groupSendInfo(ctx context.Context, wa *whatsmeow.Client, chat types.JID) (*types.GroupInfo, error) {
	lookup := c.groupInfo
	if lookup == nil {
		lookup = wa.GetGroupInfo
	}
	gi, err := lookup(ctx, chat)
	if err != nil || gi == nil || (gi.IsEphemeral && gi.DisappearingTimer == 0) || (!gi.IsEphemeral && gi.DisappearingTimer != 0) {
		return nil, fmt.Errorf("unable to verify group disappearing-message settings; message not sent")
	}
	return gi, nil
}

func applyDisappearingTimer(msg *waProto.Message, seconds uint32) {
	if msg == nil || seconds == 0 {
		return
	}
	if msg.Conversation != nil {
		msg.ExtendedTextMessage = &waProto.ExtendedTextMessage{Text: msg.Conversation}
		msg.Conversation = nil
	}
	var ci **waProto.ContextInfo
	switch {
	case msg.ExtendedTextMessage != nil:
		ci = &msg.ExtendedTextMessage.ContextInfo
	case msg.StickerMessage != nil:
		ci = &msg.StickerMessage.ContextInfo
	case msg.ImageMessage != nil:
		ci = &msg.ImageMessage.ContextInfo
	case msg.VideoMessage != nil:
		ci = &msg.VideoMessage.ContextInfo
	case msg.AudioMessage != nil:
		ci = &msg.AudioMessage.ContextInfo
	case msg.DocumentMessage != nil:
		ci = &msg.DocumentMessage.ContextInfo
	case msg.EventMessage != nil:
		ci = &msg.EventMessage.ContextInfo
	case msg.ContactMessage != nil:
		ci = &msg.ContactMessage.ContextInfo
	case msg.PollCreationMessage != nil:
		ci = &msg.PollCreationMessage.ContextInfo
	case msg.PollCreationMessageV3 != nil:
		ci = &msg.PollCreationMessageV3.ContextInfo
	default:
		return
	}
	if *ci == nil {
		*ci = &waProto.ContextInfo{}
	}
	(*ci).Expiration = proto.Uint32(seconds)
}

// IsKnownContact classifies a send target for the rate limiter. Groups we can
// send to are inherently known contexts, so they are never treated as cold.
// For 1:1 recipients, "known" means we have prior inbound history from that
// JID in the cache. On a store error we fail closed — treat the target as a
// non-contact so the stricter limit applies.
func (c *Client) IsKnownContact(jid types.JID) bool {
	if jid.Server == types.GroupServer {
		return true
	}
	known, err := c.store.HasInboundFrom(jid.String())
	if err != nil {
		c.log.Warnf("contact lookup failed for %s, treating as non-contact: %v", c.redactor.JID(jid.String()), err)
		return false
	}
	return known
}

// parseRecipient normalizes a phone number or JID string into types.JID.
func parseRecipient(recipient string) (types.JID, error) {
	canonical, err := NormalizeRecipient(recipient)
	if err != nil {
		return types.JID{}, err
	}
	if strings.Contains(canonical, "@") {
		jid, err := types.ParseJID(canonical)
		if err != nil {
			return types.JID{}, fmt.Errorf("Error parsing JID: %v", err)
		}
		return jid, nil
	}
	return types.JID{User: canonical, Server: types.DefaultUserServer}, nil
}

// attachMedia uploads mediaPath and populates the appropriate message field.
// When viewOnce is true, the resulting Image/Video/Audio submessage is flagged
// as view-once. DocumentMessage has no view-once support in WhatsApp clients,
// so the flag is silently ignored for documents.
func (c *Client) attachMedia(ctx context.Context, wa *whatsmeow.Client, msg *waProto.Message, opts SendMediaOptions) error {
	mediaPath, caption, viewOnce := opts.MediaPath, opts.Caption, opts.ViewOnce
	mediaData := opts.convertedVoice
	if mediaData == nil {
		safePath, err := c.ValidateMediaPath(mediaPath)
		if err != nil {
			return fmt.Errorf("media_path rejected: %w", err)
		}
		mediaPath = safePath
		mediaData, err = os.ReadFile(mediaPath)
		if err != nil {
			return fmt.Errorf("read media file: %w", err)
		}
	}
	mediaType, mimeType := mediaTypeFromExt(mediaPath)
	resp, err := wa.Upload(ctx, mediaData, mediaType)
	if err != nil {
		return fmt.Errorf("Error uploading media: %v", err)
	}
	c.log.Infof("Media uploaded: url=%s bytes=%d", c.redactor.URL(resp.URL), resp.FileLength)

	switch mediaType {
	case whatsmeow.MediaImage:
		msg.ImageMessage = &waProto.ImageMessage{
			Caption:       proto.String(caption),
			Mimetype:      proto.String(mimeType),
			URL:           &resp.URL,
			DirectPath:    &resp.DirectPath,
			MediaKey:      resp.MediaKey,
			FileEncSHA256: resp.FileEncSHA256,
			FileSHA256:    resp.FileSHA256,
			FileLength:    &resp.FileLength,
		}
		if viewOnce {
			msg.ImageMessage.ViewOnce = proto.Bool(true)
		}
	case whatsmeow.MediaAudio:
		var seconds uint32 = 30
		var waveform []byte
		if strings.Contains(mimeType, "ogg") {
			s, w, aerr := media.AnalyzeOggOpus(mediaData)
			if aerr != nil {
				return fmt.Errorf("Failed to analyze Ogg Opus file: %v", aerr)
			}
			seconds = s
			waveform = w
		} else {
			c.log.Warnf("Not an Ogg Opus file: %s", mimeType)
		}
		msg.AudioMessage = &waProto.AudioMessage{
			Mimetype:      proto.String(mimeType),
			URL:           &resp.URL,
			DirectPath:    &resp.DirectPath,
			MediaKey:      resp.MediaKey,
			FileEncSHA256: resp.FileEncSHA256,
			FileSHA256:    resp.FileSHA256,
			FileLength:    &resp.FileLength,
			Seconds:       proto.Uint32(seconds),
			PTT:           proto.Bool(true),
			Waveform:      waveform,
		}
		if viewOnce {
			msg.AudioMessage.ViewOnce = proto.Bool(true)
		}
	case whatsmeow.MediaVideo:
		msg.VideoMessage = &waProto.VideoMessage{
			Caption:       proto.String(caption),
			Mimetype:      proto.String(mimeType),
			URL:           &resp.URL,
			DirectPath:    &resp.DirectPath,
			MediaKey:      resp.MediaKey,
			FileEncSHA256: resp.FileEncSHA256,
			FileSHA256:    resp.FileSHA256,
			FileLength:    &resp.FileLength,
		}
		if viewOnce {
			msg.VideoMessage.ViewOnce = proto.Bool(true)
		}
	case whatsmeow.MediaDocument:
		// View-once on documents is not supported by WhatsApp clients; silently ignored.
		msg.DocumentMessage = outgoingDocumentMessage(mediaPath, caption, mimeType, resp)
	}
	return nil
}

// outgoingDocumentMessage builds the document attached to an outgoing message.
// Title stays the source basename and Mimetype is the type the caller already
// chose. FileName is the sanitised source filename, which is what recipients
// display and save.
func outgoingDocumentMessage(mediaPath, caption, mimeType string, uploaded whatsmeow.UploadResponse) *waProto.DocumentMessage {
	filename := security.SafeFilename(mediaPath)
	return &waProto.DocumentMessage{
		Title:         proto.String(filename),
		FileName:      proto.String(filename),
		Caption:       proto.String(caption),
		Mimetype:      proto.String(mimeType),
		URL:           &uploaded.URL,
		DirectPath:    &uploaded.DirectPath,
		MediaKey:      uploaded.MediaKey,
		FileEncSHA256: uploaded.FileEncSHA256,
		FileSHA256:    uploaded.FileSHA256,
		FileLength:    &uploaded.FileLength,
	}
}

// mediaTypeFromExt maps a file extension to a whatsmeow MediaType + mime type.
func mediaTypeFromExt(path string) (whatsmeow.MediaType, string) {
	ext := ""
	if idx := strings.LastIndex(path, "."); idx >= 0 {
		ext = strings.ToLower(path[idx+1:])
	}
	switch ext {
	case "jpg", "jpeg":
		return whatsmeow.MediaImage, "image/jpeg"
	case "png":
		return whatsmeow.MediaImage, "image/png"
	case "gif":
		return whatsmeow.MediaImage, "image/gif"
	case "webp":
		return whatsmeow.MediaImage, "image/webp"
	case "ogg":
		return whatsmeow.MediaAudio, "audio/ogg; codecs=opus"
	case "mp4":
		return whatsmeow.MediaVideo, "video/mp4"
	case "avi":
		return whatsmeow.MediaVideo, "video/avi"
	case "mov":
		return whatsmeow.MediaVideo, "video/quicktime"
	default:
		return whatsmeow.MediaDocument, documentMimeType(ext)
	}
}

// documentMimes maps common document extensions to their real MIME types.
// WhatsApp clients use the Mimetype of a DocumentMessage to decide which app
// opens the file; "application/octet-stream" shows up on phones as an
// unopenable "BIN" file, so documents must carry an accurate type.
var documentMimes = map[string]string{
	"pdf":  "application/pdf",
	"doc":  "application/msword",
	"docx": "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
	"xls":  "application/vnd.ms-excel",
	"xlsx": "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
	"ppt":  "application/vnd.ms-powerpoint",
	"pptx": "application/vnd.openxmlformats-officedocument.presentationml.presentation",
	"odt":  "application/vnd.oasis.opendocument.text",
	"ods":  "application/vnd.oasis.opendocument.spreadsheet",
	"odp":  "application/vnd.oasis.opendocument.presentation",
	"txt":  "text/plain",
	"csv":  "text/csv",
	"json": "application/json",
	"rtf":  "application/rtf",
	"zip":  "application/zip",
	"mp3":  "audio/mpeg",
	"m4a":  "audio/mp4",
	"apk":  "application/vnd.android.package-archive",
}

// documentMimeType returns the MIME type for a document extension (lower
// case, no dot), falling back to the system mime database and finally to
// application/octet-stream.
func documentMimeType(ext string) string {
	if m, ok := documentMimes[ext]; ok {
		return m
	}
	if ext != "" {
		if m := mime.TypeByExtension("." + ext); m != "" {
			return m
		}
	}
	return "application/octet-stream"
}

// persistSent writes a cache row for a message we sent so the local history
// stays complete regardless of device multiplexing. A reply keeps the ID,
// chat and sender of the message it quotes.
func (c *Client) persistSent(ctx context.Context, recipientJID types.JID, msgID, message, mediaPath string, msg *waProto.Message) {
	chatName := c.resolveChatNameFallback(ctx, recipientJID, "")
	c.persistSentWithName(ctx, c.waClient(), recipientJID, msgID, message, mediaPath, msg, chatName)
}

func (c *Client) persistSentWithName(ctx context.Context, wa *whatsmeow.Client, recipientJID types.JID, msgID, message, mediaPath string, msg *waProto.Message, chatName string) {
	chatJID := c.cacheChatJID(recipientJID)
	now := time.Now()
	if err := c.store.StoreChat(chatJID, chatName, now); err != nil {
		c.log.Warnf("Failed to store chat for sent message: %v", err)
	}

	ourJID := ""
	if wa != nil && wa.Store != nil && wa.Store.ID != nil {
		ourJID = wa.Store.ID.User
	}

	var (
		storedMediaType, storedFilename, storedURL, storedDirectPath string
		storedMediaKey, storedFileSHA256, storedFileEnc              []byte
		storedFileLength                                             uint64
	)
	if mediaPath != "" {
		storedMediaType, storedFilename, storedURL, storedDirectPath,
			storedMediaKey, storedFileSHA256, storedFileEnc, storedFileLength = extractMediaInfo(msg)
	}

	m := store.Message{
		ID:         msgID,
		ChatJID:    chatJID,
		Sender:     ourJID,
		Content:    message,
		Timestamp:  now,
		IsFromMe:   true,
		MediaType:  storedMediaType,
		Filename:   storedFilename,
		URL:        storedURL,
		DirectPath: storedDirectPath,
		Event:      calendarEventOf(msg),
	}
	c.applyQuote(&m, msg, chatJID)
	err := c.store.StoreMessage(ctx, m, storedMediaKey, storedFileSHA256, storedFileEnc, storedFileLength)
	if err != nil {
		c.log.Warnf("Failed to store sent message: %v", err)
		return
	}
	if m.Event != nil {
		c.replayCalendarEventEdits(ctx, recipientJID.ToNonAD().String())
	}
	c.log.Infof("[%s] -> %s [%s]", now.Format("2006-01-02 15:04:05"), c.redactor.JID(chatJID), c.redactor.MsgID(msgID))
}
