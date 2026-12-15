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
	acceptPairing     func(context.Context, pairingSession) error

	pairingMu        sync.Mutex
	activePairing    *pairingAttempt
	adoptedPairing   *pairingAttempt
	pairingError     error
	ownershipBlocked bool
	stopped          bool
}

func newProductionDriver(c *client.Client) *productionDriver {
	return &productionDriver{c: c}
}

func (p *productionDriver) IsLoggedIn() bool { return p.c.IsLoggedIn() }

func (p *productionDriver) IsConnected() bool {
	wa := p.c.WA()
	return wa != nil && wa.IsConnected() && wa.IsLoggedIn()
}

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
	if p.stopped || attemptCtx.Err() != nil || p.activePairing != nil {
		p.pairingMu.Unlock()
		cancel()
		return errors.New("pairing session cannot start")
	}
	previous := p.adoptedPairing
	p.adoptedPairing = nil
	p.activePairing = attempt
	p.pairingError = nil
	p.pairingMu.Unlock()

	// PreparePairingSession waits for the upstream logout to delete the old
	// session before its context can be cancelled here.
	if previous != nil {
		previous.cancel()
		previous.session.Disconnect()
	} else if p.c != nil && p.c.IsConnected() {
		p.c.Disconnect()
	}
	qrCh, err := session.QRChannel(attemptCtx)
	if err != nil {
		cancel()
		p.clearPairingAttempt(attempt)
		return err
	}
	go func() {
		adopted := false
		defer func() {
			if !adopted {
				cancel()
			}
		}()
		terminalEvent := ""
		for {
			select {
			case <-attemptCtx.Done():
				if p.clearPairingAttempt(attempt) {
					session.Disconnect()
				}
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
					p.pairingMu.Lock()
					current := p.activePairing == attempt
					if current {
						p.activePairing = nil
						if candidate, ok := session.(*client.PairingSession); ok {
							p.pairingError = candidate.PairOwnershipError()
						}
					}
					p.pairingMu.Unlock()
					if current && onExpired != nil {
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
					current, err := p.adoptPairingAttempt(attemptCtx, attempt)
					if !current {
						if p.clearPairingAttempt(attempt) {
							session.Disconnect()
						}
						return
					}
					if err != nil {
						session.Disconnect()
						if onExpired != nil {
							onExpired()
						}
						return
					}
					adopted = true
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

func (p *productionDriver) adoptPairingAttempt(ctx context.Context, attempt *pairingAttempt) (bool, error) {
	p.pairingMu.Lock()
	defer p.pairingMu.Unlock()
	if p.activePairing != attempt || p.stopped || ctx.Err() != nil {
		return false, nil
	}
	var err error
	if p.acceptPairing != nil {
		err = p.acceptPairing(ctx, attempt.session)
	} else if candidate, ok := attempt.session.(*client.PairingSession); ok {
		err = p.c.AcceptPairing(ctx, candidate)
	}
	p.activePairing = nil
	if err != nil {
		p.ownershipBlocked = true
		p.pairingError = errors.New("could not verify store ownership; restart the daemon to recheck the saved session")
		return true, err
	}
	p.adoptedPairing = attempt
	return true, nil
}

func (p *productionDriver) Connect(ctx context.Context, onLoggedOut func()) error {
	p.pairingMu.Lock()
	adopted, stopped := p.adoptedPairing != nil, p.stopped
	p.pairingMu.Unlock()
	if stopped || ctx.Err() != nil {
		return context.Canceled
	}
	if p.c != nil {
		wa := p.c.WA()
		p.c.AddLoggedOutHandler(func(_ *events.LoggedOut) {
			// SDK dispatch holds its handler lock, and beginning another
			// attempt can eventually detach this handler.
			go func() {
				if p.c.WA() == wa && ctx.Err() == nil && onLoggedOut != nil {
					onLoggedOut()
				}
			}()
		})
		p.c.StartEventHandler()
	}
	if adopted {
		// The SDK handles the pairing stream's 515 reconnect on this same
		// client. A temporarily closed socket here is expected.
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
	p.stopped = true
	active, adopted := p.activePairing, p.adoptedPairing
	p.activePairing, p.adoptedPairing = nil, nil
	p.pairingMu.Unlock()
	if active != nil {
		active.cancel()
		active.session.Disconnect()
	}
	if adopted != nil {
		adopted.cancel()
	}
	if p.c != nil {
		p.c.Disconnect()
	} else if adopted != nil {
		adopted.session.Disconnect()
	}
}

func (p *productionDriver) clearPairingAttempt(attempt *pairingAttempt) bool {
	p.pairingMu.Lock()
	defer p.pairingMu.Unlock()
	if p.activePairing != attempt {
		return false
	}
	p.activePairing = nil
	return true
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

func (p *productionDriver) MCPUnavailable() bool {
	p.pairingMu.Lock()
	defer p.pairingMu.Unlock()
	return p.ownershipBlocked
}
