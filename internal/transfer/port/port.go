// Package port defines the private daemon-side transfer contract.
package port

import (
	"context"
	"errors"
	"os"
)

var (
	ErrTransferSession   = errors.New("an authenticated WhatsApp session is required")
	ErrTransferRecipient = errors.New("invalid WhatsApp recipient")
	ErrTransferMedia     = errors.New("media unavailable")
)

type PreparedTransferMedia struct {
	Filename string
	Size     int64
	Check    func(context.Context) error
	Open     func(context.Context) (*os.File, error)
}

type AdmittedTransferSend struct {
	Valid func() bool
	Send  func(context.Context, string) SendResult
}

type SendOptions struct {
	Recipient, Caption string
	ViewOnce           bool
}
type SendResult struct {
	Success     bool
	Message, ID string
}
