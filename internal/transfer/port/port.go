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
	MediaFile
}
type MediaFile interface {
	Check(context.Context) error
	Open(context.Context) (*os.File, error)
}

type AdmittedTransferSend interface {
	Valid() bool
	Send(context.Context, *os.File) SendResult
}

type SendOptions struct {
	Recipient, Caption string
	ViewOnce           bool
}
type SendResult struct {
	Success     bool
	Message, ID string
}

const MaxImportBytes = 32 << 20
