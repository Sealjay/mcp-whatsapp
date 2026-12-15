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

	checkVisible := func(ctx context.Context) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !valid() {
			return port.ErrTransferSession
		}
		current, size, err := c.store.TransferMediaIdentity(ctx, messageID, chatJID)
		if errors.Is(err, sql.ErrNoRows) {
			return port.ErrTransferMedia
		}
		if err != nil {
			return err
		}
		if size != length || !bytes.Equal(current, digest) {
			return port.ErrTransferMedia
		}
		return nil
	}
	open := func(ctx context.Context) (*os.File, error) {
		if err := checkVisible(ctx); err != nil {
			return nil, err
		}
		root, err := os.OpenRoot(absStore)
		if err != nil {
			return nil, err
		}
		defer root.Close()
		info, err := root.Lstat(relative)
		if err != nil || !info.Mode().IsRegular() || uint64(info.Size()) > maxMediaBytes {
			return nil, port.ErrTransferMedia
		}
		file, err := root.Open(relative)
		if err != nil {
			return nil, err
		}
		if err := verifyOpenMedia(file, length, digest); err != nil {
			file.Close()
			return nil, port.ErrTransferMedia
		}
		if _, err := file.Seek(0, io.SeekStart); err != nil {
			file.Close()
			return nil, err
		}
		if err := checkVisible(ctx); err != nil {
			file.Close()
			return nil, err
		}
		return file, nil
	}
	file, err := open(ctx)
	if err != nil {
		return port.PreparedTransferMedia{}, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return port.PreparedTransferMedia{}, err
	}
	return port.PreparedTransferMedia{
		Filename: filepath.Base(relative), Size: info.Size(), Open: open,
		Check: func(ctx context.Context) error {
			current, err := os.Lstat(download.Path)
			if err != nil || !current.Mode().IsRegular() || current.Size() != info.Size() {
				return port.ErrTransferMedia
			}
			return checkVisible(ctx)
		},
	}, nil
}

// AdmitTransferSend validates and charges the send before the adapter fetches
// the source. The private listener consumes the admission once and supplies a
// staged path. The upload and final send stay pinned to the admitted device.
func (c *Client) AdmitTransferSend(ctx context.Context, input port.SendOptions, markChatRead bool) (port.AdmittedTransferSend, error) {
	wa := c.waClient()
	valid := func() bool { return c.validTransferSession(wa) }
	if !valid() {
		return port.AdmittedTransferSend{}, port.ErrTransferSession
	}
	opts := SendMediaOptions{Recipient: input.Recipient, Caption: input.Caption, ViewOnce: input.ViewOnce}
	recipient, err := parseTransferRecipient(input.Recipient)
	if err != nil {
		return port.AdmittedTransferSend{}, err
	}
	if err := c.checkSendRate(ctx, recipient); err != nil {
		return port.AdmittedTransferSend{}, err
	}
	return port.AdmittedTransferSend{
		Valid: valid,
		Send: func(ctx context.Context, path string) port.SendResult {
			if !valid() || ctx.Err() != nil {
				return port.SendResult{Message: "WhatsApp session or upload no longer available"}
			}
			opts := opts
			opts.MediaPath = path
			result := c.sendPrepared(ctx, wa, recipient, opts, true)
			if result.Success && markChatRead && valid() {
				_, _ = c.markChatRead(ctx, wa, recipient.String(), 50)
			}
			return port.SendResult{Success: result.Success, Message: result.Message, ID: result.ID}
		},
	}, nil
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
