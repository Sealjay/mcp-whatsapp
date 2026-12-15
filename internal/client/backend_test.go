package client

import (
	"time"

	"context"
	"fmt"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/appstate"
	waProto "go.mau.fi/whatsmeow/binary/proto"
	wmstore "go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
)

// Test-only overrides: production never dispatches through individual hooks.
type fakeBackend struct {
	markRead func() error
	sdkBackend
	isConnected    func() bool
	groupInfo      func(ctx context.Context, jid types.JID) (*types.GroupInfo, error)
	waSend         func(ctx context.Context, to types.JID, msg *waProto.Message, extra ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error)
	stickerUpload  func(ctx context.Context, data []byte, kind whatsmeow.MediaType) (whatsmeow.UploadResponse, error)
	sendMediaRetry func(ctx context.Context, info *types.MessageInfo, key []byte) error
	fetchAppState  func(ctx context.Context, name appstate.WAPatchName, full bool, only bool) error
	sendAppState   func(ctx context.Context, patch appstate.PatchInfo) error
	downloadMedia  func(context.Context, whatsmeow.DownloadableMessage) ([]byte, error)
	mediaRetryLIDs wmstore.LIDStore
}

func stub(c *Client) *fakeBackend {
	c.waMu.Lock()
	defer c.waMu.Unlock()
	if f, ok := c.backend.(*fakeBackend); ok {
		return f
	}
	f := &fakeBackend{sdkBackend: sdkBackend{c.wa}}
	c.backend = f
	return f
}
func (f *fakeBackend) DownloadToFile(ctx context.Context, msg whatsmeow.DownloadableMessage, file whatsmeow.File) error {
	if f.downloadMedia == nil {
		return f.sdkBackend.DownloadToFile(ctx, msg, file)
	}
	data, err := f.downloadMedia(ctx, msg)
	if err != nil {
		return err
	}
	d := msg.(*MediaDownloader)
	if err := validateMediaPayload(data, d.FileLength, d.FileSHA256); err != nil {
		return fmt.Errorf("downloaded media failed validation: %w", err)
	}
	_, err = file.Write(data)
	return err
}
func (f *fakeBackend) lids() wmstore.LIDStore {
	if f.mediaRetryLIDs != nil {
		return f.mediaRetryLIDs
	}
	return f.sdkBackend.lids()
}
func (f *fakeBackend) appStateReady(ctx context.Context) error {
	if f.sendAppState != nil {
		return nil
	}
	return f.sdkBackend.appStateReady(ctx)
}
func (f *fakeBackend) IsLoggedIn() bool {
	return f.sendAppState != nil || f.downloadMedia != nil || f.sdkBackend.IsLoggedIn()
}
func (f *fakeBackend) IsConnected() bool {
	if f.isConnected != nil {
		return f.isConnected()
	}
	return f.sdkBackend.IsConnected()
}
func (f *fakeBackend) GetGroupInfo(ctx context.Context, jid types.JID) (*types.GroupInfo, error) {
	if f.groupInfo != nil {
		return f.groupInfo(ctx, jid)
	}
	return f.sdkBackend.GetGroupInfo(ctx, jid)
}
func (f *fakeBackend) SendMessage(ctx context.Context, to types.JID, msg *waProto.Message, extra ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error) {
	if f.waSend != nil {
		return f.waSend(ctx, to, msg, extra...)
	}
	return f.sdkBackend.SendMessage(ctx, to, msg, extra...)
}
func (f *fakeBackend) Upload(ctx context.Context, data []byte, kind whatsmeow.MediaType) (whatsmeow.UploadResponse, error) {
	if f.stickerUpload != nil {
		return f.stickerUpload(ctx, data, kind)
	}
	return f.sdkBackend.Upload(ctx, data, kind)
}
func (f *fakeBackend) SendMediaRetryReceipt(ctx context.Context, info *types.MessageInfo, key []byte) error {
	if f.sendMediaRetry != nil {
		return f.sendMediaRetry(ctx, info, key)
	}
	return f.sdkBackend.SendMediaRetryReceipt(ctx, info, key)
}
func (f *fakeBackend) FetchAppState(ctx context.Context, name appstate.WAPatchName, full bool, only bool) error {
	if f.fetchAppState != nil {
		return f.fetchAppState(ctx, name, full, only)
	}
	return f.sdkBackend.FetchAppState(ctx, name, full, only)
}
func (f *fakeBackend) SendAppState(ctx context.Context, patch appstate.PatchInfo) error {
	if f.sendAppState != nil {
		return f.sendAppState(ctx, patch)
	}
	return f.sdkBackend.SendAppState(ctx, patch)
}

func (f *fakeBackend) MarkRead(ctx context.Context, ids []types.MessageID, at time.Time, chat, sender types.JID, extra ...types.ReceiptType) error {
	if f.markRead != nil {
		return f.markRead()
	}
	return f.sdkBackend.MarkRead(ctx, ids, at, chat, sender, extra...)
}
