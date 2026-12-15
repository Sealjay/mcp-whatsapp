package transfer

import (
	"github.com/sealjay/mcp-whatsapp/internal/transfer/port"

	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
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

func validBearer(r *http.Request, token string) bool {
	want := sha256.Sum256([]byte("Bearer " + token))
	got := sha256.Sum256([]byte(r.Header.Get("Authorization")))
	return subtle.ConstantTimeCompare(want[:], got[:]) == 1
}

// IsLoopbackLiteral excludes DNS names so the bind and dial cannot resolve
// differently after configuration is checked.
func IsLoopbackLiteral(addr string) bool {
	host, port, err := net.SplitHostPort(addr)
	return err == nil && port != "" && net.ParseIP(host).IsLoopback()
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
	if err != nil || u.Scheme != "http" || !IsLoopbackLiteral(u.Host) || u.User != nil ||
		(u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return nil, errors.New("backend must be an HTTP origin with a literal loopback address and port")
	}
	return u, nil
}

func backendHTTPClient() *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			DialContext:         (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
			MaxIdleConnsPerHost: 4,
			IdleConnTimeout:     30 * time.Second,
		},
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse },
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
