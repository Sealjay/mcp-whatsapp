package main

import (
	"context"
	"errors"
	"sync"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types/events"

	"github.com/sealjay/mcp-whatsapp/internal/client"
)

type pairingSession interface {
	QRChannel(context.Context) (<-chan whatsmeow.QRChannelItem, error)
	Connect(context.Context, client.ConnectOpts) error
	PairPhone(context.Context, string) (string, error)
	Disconnect()
}

type pairingAttempt struct {
	session pairingSession
	cancel  context.CancelFunc
}

// productionDriver adapts *client.Client to the daemon.pairDriver interface
// and tracks the isolated whatsmeow client for the active pairing attempt.
type productionDriver struct {
	c                 *client.Client
	newPairingSession func() pairingSession
	// rebindAfterPairing gives the main client a whatsmeow client that knows
	// the device is paired; it runs after a pairing success and before
	// onSuccess connects the main client (issue #127).
	rebindAfterPairing func()

	pairingMu        sync.Mutex
	activePairing    *pairingAttempt
	pairingError     error
	ownershipBlocked bool
}

func newProductionDriver(c *client.Client) *productionDriver {
	return &productionDriver{c: c}
}

func (p *productionDriver) IsLoggedIn() bool { return p.c.IsLoggedIn() }

func (p *productionDriver) IsConnected() bool { return p.c.IsConnected() }

func (p *productionDriver) StartPairing(ctx context.Context, onQR func(string), onSuccess func(), onExpired func()) error {
	if p.MCPUnavailable() {
		return p.PairingError()
	}
	var session pairingSession
	if p.newPairingSession != nil {
		session = p.newPairingSession()
	} else if p.c != nil {
		candidate, err := p.c.PreparePairingSession(ctx)
		if err != nil {
			p.setPairingError(err)
			return err
		}
		session = candidate
	}
	if session == nil {
		return errors.New("failed to create pairing session")
	}
	attemptCtx, cancel := context.WithCancel(ctx)
	attempt := &pairingAttempt{session: session, cancel: cancel}
	p.pairingMu.Lock()
	p.activePairing = attempt
	p.pairingError = nil
	p.pairingMu.Unlock()

	if p.c != nil {
		if p.c.IsConnected() {
			p.c.Disconnect()
		}
	}
	qrCh, err := session.QRChannel(attemptCtx)
	if err != nil {
		cancel()
		p.clearPairingAttempt(attempt)
		return err
	}
	go func() {
		defer cancel()
		terminalEvent := ""
		for {
			select {
			case <-attemptCtx.Done():
				if ctx.Err() != nil {
					session.Disconnect()
				}
				p.clearPairingAttempt(attempt)
				return
			case item, ok := <-qrCh:
				if !ok {
					// The channel closed without "success": WhatsApp closed the
					// session after QR expiry or pairing failure. On QR timeout,
					// its emitter disconnects this isolated client after closing
					// the channel.
					if terminalEvent != "" && terminalEvent != whatsmeow.QRChannelTimeout.Event {
						session.Disconnect()
					}
					if candidate, ok := session.(*client.Client); ok && candidate.PairOwnershipError() != nil {
						p.setPairingError(candidate.PairOwnershipError())
					}
					p.clearPairingAttempt(attempt)
					if onExpired != nil {
						onExpired()
					}
					return
				}
				switch item.Event {
				case "code":
					if onQR != nil {
						onQR(item.Code)
					}
				case "success":
					session.Disconnect()
					p.clearPairingAttempt(attempt)
					if candidate, ok := session.(*client.Client); ok {
						if err := p.c.AcceptPairing(ctx, candidate); err != nil {
							p.blockOwnershipHandoff()
							if onExpired != nil {
								onExpired()
							}
							return
						}
					} else if p.rebindAfterPairing != nil {
						p.rebindAfterPairing()
					}
					if onSuccess != nil {
						onSuccess()
					}
					return
				default:
					terminalEvent = item.Event
				}
			}
		}
	}()
	// Must call Connect AFTER QRChannel per whatsmeow docs.
	if err := session.Connect(attemptCtx, client.ConnectOpts{AllowUnpaired: true}); err != nil {
		cancel()
		session.Disconnect()
		p.clearPairingAttempt(attempt)
		return err
	}
	return nil
}

func (p *productionDriver) Connect(ctx context.Context, onLoggedOut func()) error {
	p.c.StartEventHandler()
	p.c.AddLoggedOutHandler(func(_ *events.LoggedOut) { onLoggedOut() })
	if p.c.IsConnected() {
		// The client is already connected; the handlers are now installed.
		return nil
	}
	return p.c.Connect(ctx, client.ConnectOpts{})
}

func (p *productionDriver) Logout(ctx context.Context) error { return p.c.Logout(ctx) }

// PairPhone lets the daemon's /pair/code endpoint trigger the WhatsApp
// "link with phone number" flow on the underlying client.
func (p *productionDriver) PairPhone(ctx context.Context, phone string) (string, error) {
	p.pairingMu.Lock()
	attempt := p.activePairing
	p.pairingMu.Unlock()
	if attempt == nil {
		return "", errors.New("no active pairing session")
	}
	return attempt.session.PairPhone(ctx, phone)
}

func (p *productionDriver) Disconnect() {
	p.pairingMu.Lock()
	attempt := p.activePairing
	p.activePairing = nil
	p.pairingMu.Unlock()
	if attempt != nil {
		attempt.cancel()
		attempt.session.Disconnect()
	}
	if p.c != nil {
		p.c.Disconnect()
	}
}

func (p *productionDriver) clearPairingAttempt(attempt *pairingAttempt) {
	p.pairingMu.Lock()
	if p.activePairing == attempt {
		p.activePairing = nil
	}
	p.pairingMu.Unlock()
}

func (p *productionDriver) PairingError() error {
	p.pairingMu.Lock()
	defer p.pairingMu.Unlock()
	return p.pairingError
}

func (p *productionDriver) setPairingError(err error) {
	p.pairingMu.Lock()
	defer p.pairingMu.Unlock()
	p.pairingError = err
}

func (p *productionDriver) blockOwnershipHandoff() {
	p.pairingMu.Lock()
	defer p.pairingMu.Unlock()
	p.ownershipBlocked = true
	p.pairingError = errors.New("could not verify store ownership; restart the daemon to recheck the saved session")
}

func (p *productionDriver) MCPUnavailable() bool {
	p.pairingMu.Lock()
	defer p.pairingMu.Unlock()
	return p.ownershipBlocked
}
