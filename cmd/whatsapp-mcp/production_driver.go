package main

import (
	"context"

	"github.com/sealjay/mcp-whatsapp/internal/daemon"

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

// productionDriver contains no pairing state. pairFlow exclusively owns attempts,
// cancellation, adoption and the cache exposed by /pair and MCP.
type productionDriver struct{ c *client.Client }
type sdkCandidate struct {
	pairingSession
	accept     func(context.Context) error
	ownerError func() error
}

func (p *productionDriver) NewCandidate(ctx context.Context) (daemon.Candidate, error) {
	s, err := p.c.PreparePairingSession(ctx)
	if err != nil {
		return nil, err
	}
	if ctx.Err() != nil {
		s.Disconnect()
		return nil, ctx.Err()
	}
	if p.c.IsConnected() {
		p.c.Disconnect()
	}
	return &sdkCandidate{s, func(ctx context.Context) error { return p.c.AcceptPairing(ctx, s) }, s.PairOwnershipError}, nil
}
func (s *sdkCandidate) Accept(ctx context.Context) error { return s.accept(ctx) }
func (s *sdkCandidate) Start(ctx context.Context, qr func(string), success func(), expired func(error)) error {
	events, err := s.QRChannel(ctx)
	if err != nil {
		return err
	}
	go s.consumePairEvents(ctx, events, qr, success, expired)
	return s.Connect(ctx, client.ConnectOpts{AllowUnpaired: true})
}
func (s *sdkCandidate) consumePairEvents(ctx context.Context, events <-chan whatsmeow.QRChannelItem, qr func(string), success func(), expired func(error)) {
	terminal := ""
	for {
		select {
		case <-ctx.Done():
			return
		case event, ok := <-events:
			if !ok {
				if terminal != "" && terminal != whatsmeow.QRChannelTimeout.Event {
					s.Disconnect()
				}
				expired(s.ownerError())
				return
			}
			switch event.Event {
			case "code":
				qr(event.Code)
			case "success":
				success()
				return
			default:
				terminal = event.Event
			}
		}
	}
}
func newProductionDriver(c *client.Client) *productionDriver {
	return &productionDriver{c: c}
}

func (p *productionDriver) IsLoggedIn() bool { return p.c.IsLoggedIn() }

func (p *productionDriver) IsConnected() bool {
	wa := p.c.WA()
	return wa != nil && wa.IsConnected() && wa.IsLoggedIn()
}

func (p *productionDriver) Connect(ctx context.Context, adopted bool, onLoggedOut func()) error {
	if ctx.Err() != nil {
		return ctx.Err()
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

func (p *productionDriver) Disconnect() { p.c.Disconnect() }
