package client

import (
	"github.com/sealjay/mcp-whatsapp/internal/transfer/port"

	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"

	"go.mau.fi/whatsmeow"
	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/types"
)

func (c *Client) validTransferSession(wa *whatsmeow.Client) bool {
	return wa != nil && wa == c.waClient() && wa.IsLoggedIn() && wa.IsConnected() && c.ConnectionStatus().State != "logged_out"
}

// PrepareTransferMedia populates the same verified cache as download_media.
// The returned opener rechecks the exact message and authenticated device,
// then verifies and returns the same file descriptor that will be streamed.
func (c *Client) PrepareTransferMedia(ctx context.Context, messageID, chatJID string) (port.PreparedTransferMedia, error) {
	wa := c.waClient()
	return c.prepareTransferMedia(ctx, messageID, chatJID, func() bool { return c.validTransferSession(wa) })
}

func (c *Client) prepareTransferMedia(ctx context.Context, messageID, chatJID string, valid func() bool) (port.PreparedTransferMedia, error) {
	if !valid() {
		return port.PreparedTransferMedia{}, port.ErrTransferSession
	}
	digest, length, err := c.store.TransferMediaIdentity(ctx, messageID, chatJID)
	if err != nil || len(digest) != sha256.Size || length > maxMediaBytes {
		return port.PreparedTransferMedia{}, port.ErrTransferMedia
	}
	download := c.DownloadWithMediaRetry(ctx, messageID, chatJID, "")
	if !download.Success {
		return port.PreparedTransferMedia{}, port.ErrTransferMedia
	}
	absStore, err := filepath.Abs(c.store.Dir())
	if err != nil {
		return port.PreparedTransferMedia{}, err
	}
	relative, err := filepath.Rel(absStore, download.Path)
	if err != nil || !filepath.IsLocal(relative) {
		return port.PreparedTransferMedia{}, port.ErrTransferMedia
	}

	info, err := os.Lstat(download.Path)
	if err != nil || !info.Mode().IsRegular() || uint64(info.Size()) > maxMediaBytes || (length != 0 && uint64(info.Size()) != length) {
		return port.PreparedTransferMedia{}, port.ErrTransferMedia
	}
	f := &transferFile{c: c, valid: valid, root: absStore, path: relative, id: messageID, chat: chatJID, digest: digest, length: length, size: info.Size()}
	if err := f.Check(ctx); err != nil {
		return port.PreparedTransferMedia{}, err
	}
	return port.PreparedTransferMedia{Filename: filepath.Base(relative), Size: f.size, MediaFile: f}, nil
}

type transferFile struct {
	c                    *Client
	valid                func() bool
	root, path, id, chat string
	digest               []byte
	length               uint64
	size                 int64
}

func (f *transferFile) visible(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !f.valid() {
		return port.ErrTransferSession
	}
	current, size, err := f.c.store.TransferMediaIdentity(ctx, f.id, f.chat)
	if errors.Is(err, sql.ErrNoRows) {
		return port.ErrTransferMedia
	}
	if err != nil {
		return err
	}
	if size != f.length || !bytes.Equal(current, f.digest) {
		return port.ErrTransferMedia
	}
	return nil
}
func (f *transferFile) Check(ctx context.Context) error {
	info, err := os.Lstat(filepath.Join(f.root, f.path))
	if err != nil || !info.Mode().IsRegular() || info.Size() != f.size {
		return port.ErrTransferMedia
	}
	return f.visible(ctx)
}
func (f *transferFile) Open(ctx context.Context) (*os.File, error) {
	if err := f.visible(ctx); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(f.root)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	info, err := root.Lstat(f.path)
	if err != nil || !info.Mode().IsRegular() || uint64(info.Size()) > maxMediaBytes {
		return nil, port.ErrTransferMedia
	}
	file, err := root.Open(f.path)
	if err != nil {
		return nil, err
	}
	if err := verifyOpenMedia(file, uint64(f.size), f.digest); err != nil {
		file.Close()
		return nil, port.ErrTransferMedia
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		file.Close()
		return nil, err
	}
	if err := f.visible(ctx); err != nil {
		file.Close()
		return nil, err
	}
	return file, nil
}

// AdmitTransferSend validates and charges the send before the adapter fetches
// the source. The private listener consumes the admission once and supplies a
// staged path. The upload and final send stay pinned to the admitted device.
func (c *Client) AdmitTransferSend(ctx context.Context, input port.SendOptions, markChatRead bool) (port.AdmittedTransferSend, error) {
	wa := c.waClient()
	if !c.validTransferSession(wa) {
		return nil, port.ErrTransferSession
	}
	opts := SendMediaOptions{Recipient: input.Recipient, Caption: input.Caption, ViewOnce: input.ViewOnce}
	recipient, err := parseTransferRecipient(input.Recipient)
	if err != nil {
		return nil, err
	}
	if err := c.checkSendRate(ctx, recipient); err != nil {
		return nil, err
	}
	return &transferAdmission{c, wa, recipient, opts, markChatRead}, nil
}

type transferAdmission struct {
	c         *Client
	wa        *whatsmeow.Client
	recipient types.JID
	opts      SendMediaOptions
	markRead  bool
}

func (a *transferAdmission) Valid() bool { return a.c.validTransferSession(a.wa) }
func (a *transferAdmission) Send(ctx context.Context, file *os.File) port.SendResult {
	unavailable := port.SendResult{Message: "WhatsApp session or upload no longer available"}
	if !a.Valid() || ctx.Err() != nil {
		return unavailable
	}
	opts := a.opts
	opts.MediaPath = filepath.Base(file.Name())
	timer, err := a.c.disappearingTimer(ctx, a.wa, a.recipient)
	if err != nil {
		return port.SendResult{Message: err.Error()}
	}
	if !a.Valid() || ctx.Err() != nil {
		return unavailable
	}
	msg := &waProto.Message{}
	data, err := io.ReadAll(io.LimitReader(file, port.MaxImportBytes+1))
	if err != nil || len(data) == 0 || len(data) > port.MaxImportBytes {
		return port.SendResult{Message: "Invalid staged attachment"}
	}
	if err := a.c.uploadMedia(ctx, a.wa, msg, opts.MediaPath, opts.Caption, opts.ViewOnce, data); err != nil {
		return port.SendResult{Message: "Could not prepare or upload the attachment to WhatsApp"}
	}
	applyDisappearingTimer(msg, timer)
	if !a.Valid() || ctx.Err() != nil {
		return unavailable
	}
	r := a.c.sendPayload(ctx, a.wa, a.recipient, opts, msg)
	if r.Success && a.markRead && a.Valid() {
		_, _ = a.c.markChatRead(ctx, a.wa, a.recipient.String(), 50)
	}
	return port.SendResult{Success: r.Success, Message: r.Message, ID: r.ID}
}

func parseTransferRecipient(input string) (types.JID, error) {
	input = strings.TrimSpace(input)
	jid, err := parseRecipient(input)
	if err != nil || (strings.Contains(input, "@") && input != jid.String()) || jid.User == "" || jid.Device != 0 || jid.RawAgent != 0 || jid.Integrator != 0 {
		return types.EmptyJID, port.ErrTransferRecipient
	}
	switch jid.Server {
	case types.DefaultUserServer, types.HiddenUserServer:
		if isAllDigits(jid.User) {
			return jid, nil
		}
	case types.GroupServer:
		first, second, legacy := strings.Cut(jid.User, "-")
		if first != "" && isAllDigits(first) && (!legacy || (second != "" && isAllDigits(second))) {
			return jid, nil
		}
	}
	return types.EmptyJID, port.ErrTransferRecipient
}
