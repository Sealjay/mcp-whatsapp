package transfer

import (
	"github.com/sealjay/mcp-whatsapp/internal/security"
	"github.com/sealjay/mcp-whatsapp/internal/transfer/port"

	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"time"
)

const (
	MediaPath        = "/media"
	AdmitPath        = "/admit"
	UploadPath       = "/upload"
	CapabilitiesPath = "/capabilities"

	GrantTTL              = 5 * time.Minute
	MaxImportBytes        = port.MaxImportBytes
	maxLinks              = 128
	adapterInstanceHeader = "X-Transfer-Adapter-Instance"
)

type Capabilities struct {
	AllowSend bool `json:"allow_send"`
}

type MediaRequest struct {
	ChatJID   string `json:"chat_jid"`
	MessageID string `json:"message_id"`
}

type MediaGrant struct {
	ID        string    `json:"id"`
	Filename  string    `json:"filename"`
	Size      int64     `json:"size"`
	ExpiresAt time.Time `json:"expires_at"`
}

type ImportRequest struct {
	Recipient    string `json:"recipient"`
	Caption      string `json:"caption,omitempty"`
	ViewOnce     bool   `json:"view_once,omitempty"`
	MarkChatRead bool   `json:"mark_chat_read,omitempty"`
}

type ImportAdmission struct {
	ID string `json:"id"`
}

// FetchCapabilities reads the daemon's send policy during adapter startup.
func FetchCapabilities(ctx context.Context, rawURL, token string) (Capabilities, error) {
	target, err := parseBackendURL(rawURL)
	if err != nil {
		return Capabilities{}, err
	}
	target.Path = CapabilitiesPath
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return Capabilities{}, errors.New("invalid private backend request")
	}
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := backendHTTPClient().Do(req)
	if err != nil {
		return Capabilities{}, errors.New("could not reach the private transfer listener")
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return Capabilities{}, errors.New("private transfer listener rejected the capability request")
	}
	var caps Capabilities
	if err := json.NewDecoder(io.LimitReader(res.Body, 1024)).Decode(&caps); err != nil {
		return Capabilities{}, errors.New("invalid private transfer capabilities")
	}
	return caps, nil
}

func parseBackendURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" || !security.IsLoopbackLiteral(u.Host) || u.User != nil ||
		(u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return nil, errors.New("backend must be an HTTP origin with a literal loopback address and port")
	}
	return u, nil
}

func backendHTTPClient() *http.Client {
	return &http.Client{
		Transport:     security.NewSafeHTTPTransport(netip.Addr.IsLoopback),
		CheckRedirect: security.RejectRedirect,
	}
}

func transferID() string {
	var id [32]byte
	rand.Read(id[:])
	return base64.RawURLEncoding.EncodeToString(id[:])
}

func validTransferID(id string) bool {
	if len(id) != base64.RawURLEncoding.EncodedLen(32) {
		return false
	}
	_, err := base64.RawURLEncoding.Strict().DecodeString(id)
	return err == nil
}
