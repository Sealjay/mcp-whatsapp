package client

import (
	"sync"
	"time"

	"context"
	"errors"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/appstate"
	waProto "go.mau.fi/whatsmeow/binary/proto"
	wmstore "go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
)

// waBackend contains session-bound I/O used by send, media and app-state
// workflows. Every instance belongs to exactly one SDK client.
type sessionBinding struct {
	// wa can change at pairing handoff; read it through waClient.
	// waMu guards wa, handlerID and handlerInstalled.
	wa               *whatsmeow.Client
	waMu             sync.RWMutex
	backend          waBackend // belongs to wa; swapped with it under waMu
	handlerID        uint32
	handlerInstalled bool
}

type waBackend interface {
	MarkRead(context.Context, []types.MessageID, time.Time, types.JID, types.JID, ...types.ReceiptType) error
	IsConnected() bool
	GetGroupInfo(ctx context.Context, jid types.JID) (*types.GroupInfo, error)
	SendMessage(ctx context.Context, to types.JID, msg *waProto.Message, extra ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error)
	Upload(ctx context.Context, data []byte, kind whatsmeow.MediaType) (whatsmeow.UploadResponse, error)
	SendMediaRetryReceipt(ctx context.Context, info *types.MessageInfo, key []byte) error
	FetchAppState(ctx context.Context, name appstate.WAPatchName, full bool, only bool) error
	SendAppState(ctx context.Context, patch appstate.PatchInfo) error
	IsLoggedIn() bool
	DownloadToFile(context.Context, whatsmeow.DownloadableMessage, whatsmeow.File) error
	lids() wmstore.LIDStore
	appStateReady(context.Context) error
}
type sdkBackend struct{ *whatsmeow.Client }

func (b sdkBackend) lids() wmstore.LIDStore {
	if b.Client == nil || b.Store == nil {
		return nil
	}
	return b.Store.LIDs
}
func (b sdkBackend) appStateReady(ctx context.Context) error {
	wa := b.Client
	if wa == nil || wa.Store == nil || wa.Store.AppStateKeys == nil {
		return errors.New("app-state updates are unavailable")
	}
	// The pinned SendAppState cannot dispatch until the primary phone
	// has shared an app-state key. Check the same store before entering
	// the send call so an unsynced link is reported as a refusal.
	keyID, err := wa.Store.AppStateKeys.GetLatestAppStateSyncKeyID(ctx)
	if err != nil {
		return errors.New("could not check app-state key readiness")
	}
	if len(keyID) == 0 {
		return errors.New("app-state keys have not synced yet; keep the primary phone online and wait for sync")
	}
	if !wa.IsLoggedIn() {
		return errors.New("the WhatsApp session is not authenticated")
	}
	return nil
}
func (c *sessionBinding) api() waBackend {
	c.waMu.RLock()
	defer c.waMu.RUnlock()
	if c.backend != nil {
		return c.backend
	}
	return sdkBackend{c.wa}
}

// Never select the new session's backend for work admitted on the old one.
func (c *sessionBinding) apiFor(wa *whatsmeow.Client) waBackend {
	c.waMu.RLock()
	defer c.waMu.RUnlock()
	if c.wa == wa && c.backend != nil {
		return c.backend
	}
	return sdkBackend{wa}
}
