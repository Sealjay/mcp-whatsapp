package client

import (
	"context"
	"github.com/sealjay/mcp-whatsapp/internal/store"
	"go.mau.fi/whatsmeow"
	wmstore "go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
	"sync"
)

// PairingSession owns only the candidate socket and pre-pair ownership guard.
// It cannot send messages, install primary handlers or use the send ledger.
type PairingSession struct {
	wa    *whatsmeow.Client
	store *store.Store
	pairOwner
}
type pairOwner struct {
	pairMu  sync.Mutex
	pairErr error
}

func (p *PairingSession) QRChannel(ctx context.Context) (<-chan whatsmeow.QRChannelItem, error) {
	return p.wa.GetQRChannel(ctx)
}
func (p *PairingSession) Connect(ctx context.Context, opts ConnectOpts) error {
	if !opts.AllowUnpaired && p.wa.Store.ID == nil {
		return errNotPaired
	}
	return p.wa.ConnectContext(ctx)
}
func (p *PairingSession) Disconnect() { p.wa.Disconnect() }
func (p *PairingSession) PairPhone(ctx context.Context, phone string) (string, error) {
	return pairPhone(ctx, p.wa, phone)
}
func (c *pairOwner) bindOwner(ctx context.Context, wa *whatsmeow.Client, st *store.Store) {
	wa.PrePairCallback = func(jid types.JID, _, _ string) bool {
		owner, err := storeAccount(&wmstore.Device{ID: &jid}, true)
		if err == nil {
			err = st.CheckAccount(ctx, owner, false, false)
		}
		c.pairMu.Lock()
		c.pairErr = err
		c.pairMu.Unlock()
		return err == nil
	}
}

func (c *pairOwner) PairOwnershipError() error {
	c.pairMu.Lock()
	defer c.pairMu.Unlock()
	return c.pairErr
}

func commitPairOwner(ctx context.Context, wa *whatsmeow.Client, st *store.Store) error {
	account, err := storeAccount(wa.Store, true)
	if err != nil {
		return err
	}
	return st.CheckAccount(ctx, account, true, false)
}
