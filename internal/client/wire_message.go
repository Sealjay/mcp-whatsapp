package client

import (
	"context"
	"encoding/hex"
	"strings"
	"time"

	waProto "go.mau.fi/whatsmeow/binary/proto"

	"github.com/sealjay/mcp-whatsapp/internal/security"
	"github.com/sealjay/mcp-whatsapp/internal/store"
)

// normalizedMessage holds the result of normalizeIncomingMessage: the
// store-ready Message plus the raw media crypto fields and the full
// post-LID-resolution sender JID (used for poll-vote keying).
type normalizedMessage struct {
	pollSelectionLimit int
	msg                store.Message
	mediaKey           []byte
	fileSHA256         []byte
	fileEncSHA256      []byte
	fileLength         uint64
	senderFullJID      string // post-LID sender as "user@server"
	chatJID            string // post-LID-normalised chat JID
}

// normalizeIncomingMessage resolves sender and chat JIDs (LID → phone),
// extracts text/media content and any quoted-message context, and returns a
// store-ready normalizedMessage.
// It covers the logic shared between handleMessage and handleHistorySync.
//
// Parameters:
//   - rawChatJID: the raw chat JID string (may be @lid for DMs).
//   - rawSenderJID: the raw sender JID string (may be @lid).
//   - senderUser: the user-part of the sender JID (fallback when no
//     participant is available).
//   - isGroup: true when rawChatJID ends with @g.us.
//   - isFromMe: whether the message was sent by the local device.
//   - ownID: the local device's user-part (used when isFromMe is true and
//     no participant is set).
//   - msgID: the message ID.
//   - timestamp: the message timestamp.
//   - raw: the protobuf Message payload.
func (c *Client) normalizeIncomingMessage(
	rawChatJID, rawSenderJID, senderUser string,
	isGroup, isFromMe bool,
	ownID string,
	msgID string,
	timestamp time.Time,
	raw *waProto.Message,
) normalizedMessage {
	// Normalise chat JID: convert LID to standard JID for direct chats.
	chatJID := rawChatJID
	if !isGroup {
		chatJID = c.store.ResolveLIDToJID(rawChatJID)
		if chatJID != rawChatJID {
			c.log.Infof("Normalized chat JID: %s -> %s", c.redactor.JID(rawChatJID), c.redactor.JID(chatJID))
		}
	}

	// Normalise sender (may be in LID form inside groups).
	sender := senderUser
	normalizedSender := c.store.ResolveLIDToJID(rawSenderJID)
	if normalizedSender != rawSenderJID {
		sender = strings.Split(normalizedSender, "@")[0]
		c.log.Infof("Normalized sender: %s -> %s", c.redactor.JID(senderUser), c.redactor.JID(sender))
	}

	// If the message is from us and we have no better sender, use ownID.
	if isFromMe && sender == "" && ownID != "" {
		sender = ownID
	}

	content := extractTextContent(raw)
	mediaType, filename, url, directPath, mediaKey, fileSHA256, fileEncSHA256, fileLength := extractMediaInfo(raw)

	m := store.Message{
		ID:         msgID,
		ChatJID:    chatJID,
		Sender:     sender,
		Content:    content,
		Timestamp:  timestamp,
		IsFromMe:   isFromMe,
		MediaType:  mediaType,
		Filename:   filename,
		URL:        url,
		DirectPath: directPath,
		Event:      calendarEventOf(raw),
	}
	c.applyQuote(&m, raw, chatJID)

	return normalizedMessage{
		msg:           m,
		mediaKey:      mediaKey,
		fileSHA256:    fileSHA256,
		fileEncSHA256: fileEncSHA256,
		fileLength:    fileLength,
		senderFullJID: normalizedSender,
		chatJID:       chatJID,
	}
}

// storeNormalized persists a normalised message with its event details, if any,
// and, for poll creations, the option names returned by applyPollCreation.
func (c *Client) storeNormalized(ctx context.Context, nm normalizedMessage, pollOptions []string) error {
	if err := c.store.StoreMessage(ctx, nm.msg, nm.mediaKey, nm.fileSHA256, nm.fileEncSHA256, nm.fileLength); err != nil {
		return err
	}
	if len(pollOptions) > 0 {
		if err := c.store.StorePollMetadataWithLimit(ctx, nm.msg.ID, nm.msg.ChatJID, pollOptions, nm.pollSelectionLimit); err != nil {
			return err
		}
	}
	return nil
}

// extractTextContent returns text, captions and rendered business, event and contact messages.
func extractTextContent(msg *waProto.Message) string {
	if msg == nil {
		return ""
	}
	if text := msg.GetConversation(); text != "" {
		return text
	}
	if ext := msg.GetExtendedTextMessage(); ext != nil {
		return ext.GetText()
	}
	if img := msg.GetImageMessage(); img != nil {
		return img.GetCaption()
	}
	if vid := msg.GetVideoMessage(); vid != nil {
		return vid.GetCaption()
	}
	if doc := msg.GetDocumentMessage(); doc != nil {
		return doc.GetCaption()
	}
	if text := businessText(msg); text != "" {
		return text
	}
	if event := calendarEventText(msg); event != "" {
		return event
	}
	return contactCardText(msg)
}

// extractMediaInfo pulls out the storable media fields from a Message.
// directPath is captured verbatim from the media protobuf and includes the
// signed `?ccb=&oh=&oe=&_nc_sid=` CDN auth query, so the download path can
// hand it straight to whatsmeow without any URL string manipulation.
func extractMediaInfo(msg *waProto.Message) (mediaType, filename, url, directPath string, mediaKey, fileSHA256, fileEncSHA256 []byte, fileLength uint64) {
	if msg == nil {
		return "", "", "", "", nil, nil, nil, 0
	}
	if sticker := msg.GetStickerMessage(); sticker != nil {
		return "sticker", generatedMediaFilename("sticker", sticker.GetFileSHA256(), ".webp"),
			sticker.GetURL(), sticker.GetDirectPath(),
			sticker.GetMediaKey(), sticker.GetFileSHA256(), sticker.GetFileEncSHA256(), sticker.GetFileLength()
	}

	if img := msg.GetImageMessage(); img != nil {
		return "image", generatedMediaFilename("image", img.GetFileSHA256(), ".jpg"),
			img.GetURL(), img.GetDirectPath(),
			img.GetMediaKey(), img.GetFileSHA256(), img.GetFileEncSHA256(), img.GetFileLength()
	}
	if vid := msg.GetVideoMessage(); vid != nil {
		return "video", generatedMediaFilename("video", vid.GetFileSHA256(), ".mp4"),
			vid.GetURL(), vid.GetDirectPath(),
			vid.GetMediaKey(), vid.GetFileSHA256(), vid.GetFileEncSHA256(), vid.GetFileLength()
	}
	if aud := msg.GetAudioMessage(); aud != nil {
		return "audio", generatedMediaFilename("audio", aud.GetFileSHA256(), ".ogg"),
			aud.GetURL(), aud.GetDirectPath(),
			aud.GetMediaKey(), aud.GetFileSHA256(), aud.GetFileEncSHA256(), aud.GetFileLength()
	}
	if doc := msg.GetDocumentMessage(); doc != nil {
		fname := security.SafeFilenameOr(doc.GetFileName(), generatedMediaFilename("document", doc.GetFileSHA256(), ""))
		return "document", fname,
			doc.GetURL(), doc.GetDirectPath(),
			doc.GetMediaKey(), doc.GetFileSHA256(), doc.GetFileEncSHA256(), doc.GetFileLength()
	}

	return "", "", "", "", nil, nil, nil, 0
}

func generatedMediaFilename(prefix string, fileSHA256 []byte, extension string) string {
	digest := hex.EncodeToString(fileSHA256)
	if digest == "" {
		digest = "unknown"
	}
	return prefix + "_" + digest + extension
}

// contextInfoPtr locates the ContextInfo field without allocating on reads.
func contextInfoPtr(msg *waProto.Message) **waProto.ContextInfo {
	if msg == nil {
		return nil
	}
	switch {
	case msg.ExtendedTextMessage != nil:
		return &msg.ExtendedTextMessage.ContextInfo
	case msg.ImageMessage != nil:
		return &msg.ImageMessage.ContextInfo
	case msg.VideoMessage != nil:
		return &msg.VideoMessage.ContextInfo
	case msg.AudioMessage != nil:
		return &msg.AudioMessage.ContextInfo
	case msg.DocumentMessage != nil:
		return &msg.DocumentMessage.ContextInfo
	case msg.ContactMessage != nil:
		return &msg.ContactMessage.ContextInfo
	case msg.ContactsArrayMessage != nil:
		return &msg.ContactsArrayMessage.ContextInfo
	case msg.StickerMessage != nil:
		return &msg.StickerMessage.ContextInfo
	case msg.EventMessage != nil:
		return &msg.EventMessage.ContextInfo
	default:
		if p := pollCreation(msg); p != nil {
			return &p.ContextInfo
		}
		return nil
	}
}

// messageHasExpiration reports whether msg (or an inner message wrapper,
// including WhatsApp Business message types) carries disappearing-message
// expiry settings.
func messageHasExpiration(msg *waProto.Message) bool {
	if msg == nil {
		return false
	}
	if msg.GetMessageContextInfo().GetMessageAddOnDurationInSecs() != 0 || msg.GetEphemeralMessage() != nil {
		return true
	}
	if inner := msg.GetDocumentWithCaptionMessage().GetMessage(); messageHasExpiration(inner) {
		return true
	}
	if p := contextInfoPtr(msg); p != nil && (*p).GetExpiration() != 0 {
		return true
	}
	return templateHasExpiration(msg.GetTemplateMessage()) ||
		templateHasExpiration(msg.GetHighlyStructuredMessage().GetHydratedHsm()) ||
		msg.GetInteractiveMessage().GetContextInfo().GetExpiration() != 0 ||
		msg.GetButtonsMessage().GetContextInfo().GetExpiration() != 0 ||
		msg.GetListMessage().GetContextInfo().GetExpiration() != 0 ||
		msg.GetButtonsResponseMessage().GetContextInfo().GetExpiration() != 0 ||
		msg.GetTemplateButtonReplyMessage().GetContextInfo().GetExpiration() != 0 ||
		msg.GetInteractiveResponseMessage().GetContextInfo().GetExpiration() != 0 ||
		msg.GetListResponseMessage().GetContextInfo().GetExpiration() != 0 ||
		msg.GetGroupInviteMessage().GetContextInfo().GetExpiration() != 0 ||
		msg.GetLocationMessage().GetContextInfo().GetExpiration() != 0 ||
		msg.GetLiveLocationMessage().GetContextInfo().GetExpiration() != 0
}

func templateHasExpiration(tpl *waProto.TemplateMessage) bool {
	if tpl == nil {
		return false
	}
	return tpl.GetContextInfo().GetExpiration() != 0 ||
		tpl.GetInteractiveMessageTemplate().GetContextInfo().GetExpiration() != 0
}
