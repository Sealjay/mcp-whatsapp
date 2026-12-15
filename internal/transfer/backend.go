package transfer

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/sealjay/mcp-whatsapp/internal/security"
	"github.com/sealjay/mcp-whatsapp/internal/transfer/port"
)

const admissionTTL = 45 * time.Second

type backendClient interface {
	PrepareTransferMedia(context.Context, string, string) (port.PreparedTransferMedia, error)
	AdmitTransferSend(context.Context, port.SendOptions, bool) (port.AdmittedTransferSend, error)
}

type backend struct {
	token, stageRoot string
	allowSend        bool
	client           backendClient
	mu               sync.Mutex
	adapterID        string
	media            map[string]readyMedia
	imports          map[string]readyImport
	streams, stages  chan struct{}
	mediaPreparation chan struct{}
}

type readyMedia struct {
	grant MediaGrant
	media port.PreparedTransferMedia
}

type readyImport struct {
	expires time.Time
	send    port.AdmittedTransferSend
}

// NewBackend serves the private protocol. Its caller must use a separate
// listener bound to a literal loopback address.
func NewBackend(c backendClient, token, stageRoot string, allowSend bool) http.Handler {
	b := &backend{
		token: token, client: c, stageRoot: stageRoot, allowSend: allowSend,
		media: make(map[string]readyMedia), imports: make(map[string]readyImport),
		streams: make(chan struct{}, 2), stages: make(chan struct{}, 2),
		mediaPreparation: make(chan struct{}, 2),
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+CapabilitiesPath, func(w http.ResponseWriter, _ *http.Request) {
		writeBackendJSON(w, Capabilities{AllowSend: b.allowSend})
	})
	mux.HandleFunc("POST "+MediaPath, b.prepare)
	mux.HandleFunc("GET "+MediaPath+"/{id}", b.redeem)
	mux.HandleFunc("POST "+AdmitPath, b.admit)
	mux.HandleFunc("POST "+UploadPath+"/{id}", b.upload)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		if b.token == "" || !security.ValidBearer(r, b.token) {
			w.Header().Set("WWW-Authenticate", "Bearer")
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

func (b *backend) prepare(w http.ResponseWriter, r *http.Request) {
	var req MediaRequest
	id := r.Header.Get(adapterInstanceHeader)
	if !validTransferID(id) || !decodeBackendRequest(w, r, &req) || req.ChatJID == "" || req.MessageID == "" {
		http.Error(w, "chat_jid and message_id are required", http.StatusBadRequest)
		return
	}
	select {
	case b.mediaPreparation <- struct{}{}:
		defer func() { <-b.mediaPreparation }()
	default:
		http.Error(w, "media preparation is busy", http.StatusServiceUnavailable)
		return
	}
	b.mu.Lock()
	if b.adapterID != id {
		clear(b.media)
		b.adapterID = id
	}
	b.prune(time.Now())
	full := len(b.media) >= maxLinks
	b.mu.Unlock()
	if full {
		http.Error(w, "too many outstanding media links", http.StatusTooManyRequests)
		return
	}
	media, err := b.client.PrepareTransferMedia(r.Context(), req.MessageID, req.ChatJID)
	if err != nil {
		http.Error(w, "media unavailable", http.StatusNotFound)
		return
	}
	grant := MediaGrant{ID: transferID(), Filename: media.Filename, Size: media.Size, ExpiresAt: time.Now().Add(GrantTTL)}
	b.mu.Lock()
	if b.adapterID != id {
		b.mu.Unlock()
		http.Error(w, "transfer adapter restarted", http.StatusConflict)
		return
	}
	if len(b.media) >= maxLinks {
		b.mu.Unlock()
		http.Error(w, "too many outstanding media links", http.StatusTooManyRequests)
		return
	}
	b.media[grant.ID] = readyMedia{grant: grant, media: media}
	b.mu.Unlock()
	writeBackendJSON(w, grant)
}

func (b *backend) redeem(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	b.mu.Lock()
	link, ok := b.media[id]
	ok = ok && b.adapterID == r.Header.Get(adapterInstanceHeader)
	if ok && !time.Now().Before(link.grant.ExpiresAt) {
		delete(b.media, id)
		ok = false
	}
	b.mu.Unlock()
	if !ok {
		http.NotFound(w, r)
		return
	}
	var file *os.File
	var err error
	if r.Method == http.MethodGet {
		select {
		case b.streams <- struct{}{}:
			defer func() { <-b.streams }()
		default:
			http.Error(w, "media streams are busy", http.StatusServiceUnavailable)
			return
		}
		file, err = link.media.Open(r.Context())
	} else {
		err = link.media.Check(r.Context())
	}
	if errors.Is(err, port.ErrTransferMedia) || errors.Is(err, port.ErrTransferSession) {
		b.mu.Lock()
		delete(b.media, id)
		b.mu.Unlock()
		http.NotFound(w, r)
		return
	}
	if err != nil {
		http.Error(w, "attachment temporarily unavailable", http.StatusServiceUnavailable)
		return
	}
	if file != nil {
		defer file.Close()
	}
	b.mu.Lock()
	_, ok = b.media[id]
	if !time.Now().Before(link.grant.ExpiresAt) {
		ok = false
		delete(b.media, id)
	}
	if ok && r.Method == http.MethodGet {
		delete(b.media, id)
	}
	b.mu.Unlock()
	if !ok {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": link.grant.Filename}))
	w.Header().Set("Content-Length", strconv.FormatInt(link.grant.Size, 10))
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		_, _ = io.CopyN(w, file, link.grant.Size)
	}
}

func (b *backend) admit(w http.ResponseWriter, r *http.Request) {
	if !b.allowSend {
		http.Error(w, "sending is disabled", http.StatusForbidden)
		return
	}
	var req ImportRequest
	if !decodeBackendRequest(w, r, &req) {
		http.Error(w, "invalid send arguments", http.StatusBadRequest)
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.prune(time.Now())
	if len(b.imports) >= maxLinks {
		http.Error(w, "too many outstanding imports", http.StatusTooManyRequests)
		return
	}
	send, err := b.client.AdmitTransferSend(r.Context(), port.SendOptions{
		Recipient: req.Recipient, Caption: req.Caption, ViewOnce: req.ViewOnce,
	}, req.MarkChatRead)
	if err != nil {
		switch {
		case errors.Is(err, port.ErrTransferSession):
			http.Error(w, "an authenticated WhatsApp session is required", http.StatusConflict)
		case errors.Is(err, port.ErrTransferRecipient):
			http.Error(w, "invalid WhatsApp recipient", http.StatusBadRequest)
		default:
			http.Error(w, "send rate limit reached", http.StatusTooManyRequests)
		}
		return
	}
	id := transferID()
	b.imports[id] = readyImport{expires: time.Now().Add(admissionTTL), send: send}
	writeBackendJSON(w, ImportAdmission{ID: id})
}

func (b *backend) upload(w http.ResponseWriter, r *http.Request) {
	if !b.allowSend {
		http.Error(w, "sending is disabled", http.StatusForbidden)
		return
	}
	id := r.PathValue("id")
	b.mu.Lock()
	admission, ok := b.imports[id]
	delete(b.imports, id)
	b.mu.Unlock()
	if !ok || !time.Now().Before(admission.expires) || !admission.send.Valid() {
		http.Error(w, "upload admission expired or invalid", http.StatusConflict)
		return
	}
	select {
	case b.stages <- struct{}{}:
		defer func() { <-b.stages }()
	default:
		http.Error(w, "uploads are busy", http.StatusServiceUnavailable)
		return
	}
	if r.ContentLength > MaxImportBytes {
		http.Error(w, "attachment exceeds 32 MiB", http.StatusRequestEntityTooLarge)
		return
	}
	raw, err := base64.RawURLEncoding.DecodeString(r.Header.Get("X-Filename"))
	if err != nil || len(raw) > 255 || !utf8.Valid(raw) {
		http.Error(w, "invalid attachment filename", http.StatusBadRequest)
		return
	}
	name := filepath.Base(security.SafeFilename(string(raw)))
	if !filepath.IsLocal(name) {
		name = "attachment"
	}
	dir, err := os.MkdirTemp(b.stageRoot, uploadStagePrefix)
	if err != nil {
		http.Error(w, "cannot stage attachment", http.StatusInternalServerError)
		return
	}
	defer os.RemoveAll(dir)
	root, err := os.OpenRoot(dir)
	if err != nil {
		http.Error(w, "cannot open staging directory", http.StatusInternalServerError)
		return
	}
	defer root.Close()
	file, err := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		http.Error(w, "cannot stage attachment", http.StatusInternalServerError)
		return
	}
	body := http.MaxBytesReader(w, r.Body, MaxImportBytes)
	n, copyErr := io.Copy(file, body)
	closeErr := file.Close()
	var limitErr *http.MaxBytesError
	if errors.As(copyErr, &limitErr) {
		http.Error(w, "attachment exceeds 32 MiB", http.StatusRequestEntityTooLarge)
		return
	}
	if copyErr != nil || closeErr != nil || n == 0 || (r.ContentLength >= 0 && n != r.ContentLength) || r.Context().Err() != nil {
		http.Error(w, "incomplete attachment upload", http.StatusBadRequest)
		return
	}
	if !time.Now().Before(admission.expires) || !admission.send.Valid() {
		http.Error(w, "upload admission expired or invalid", http.StatusConflict)
		return
	}
	// Keep the root open: pass the confined read descriptor, not an HTTP-derived path.
	staged, err := root.Open(name)
	if err != nil {
		http.Error(w, "cannot open staged attachment", http.StatusInternalServerError)
		return
	}
	defer staged.Close()
	writeBackendJSON(w, admission.send.Send(r.Context(), staged))
}

func (b *backend) prune(now time.Time) {
	for id, link := range b.media {
		if !now.Before(link.grant.ExpiresAt) {
			delete(b.media, id)
		}
	}
	for id, admission := range b.imports {
		if !now.Before(admission.expires) {
			delete(b.imports, id)
		}
	}
}

func decodeBackendRequest(w http.ResponseWriter, r *http.Request, dest any) bool {
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	return d.Decode(dest) == nil && d.Decode(new(any)) == io.EOF
}

func writeBackendJSON(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(value)
}
