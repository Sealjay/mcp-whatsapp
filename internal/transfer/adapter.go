package transfer

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

const (
	maxStreams    = 2
	maxImports    = 2
	urlImportTool = "send_file_from_url"
)

type AdapterConfig struct {
	Origin       string
	PublicToken  string
	BackendURL   string
	BackendToken string
	SourceHosts  string
	Version      string
	AllowSend    bool
}

type adapter struct {
	id           string
	origin       *url.URL
	publicToken  string
	backend      *url.URL
	backendToken string
	httpClient   *http.Client
	fetcher      sourceFetcher
	mcp          http.Handler

	streams chan struct{}
	imports chan struct{}
}

// NewAdapter builds the public MCP and download handlers. The daemon owns
// the grants and streams bytes across the authenticated loopback link.
func NewAdapter(cfg AdapterConfig) (http.Handler, error) {
	origin, err := parseHTTPSOrigin(cfg.Origin)
	if err != nil {
		return nil, err
	}
	if cfg.PublicToken == "" || cfg.BackendToken == "" || cfg.PublicToken == cfg.BackendToken ||
		strings.ContainsAny(cfg.PublicToken+cfg.BackendToken, " \t\r\n") {
		return nil, errors.New("transfer requires distinct public and backend bearer tokens")
	}
	backend, err := parseBackendURL(cfg.BackendURL)
	if err != nil {
		return nil, err
	}
	fetcher, err := newSourceFetcher(cfg.SourceHosts)
	if err != nil {
		return nil, err
	}
	a := &adapter{
		id: transferID(), origin: origin, publicToken: cfg.PublicToken, backend: backend, backendToken: cfg.BackendToken,
		httpClient: backendHTTPClient(), fetcher: fetcher,
		streams: make(chan struct{}, maxStreams), imports: make(chan struct{}, maxImports),
	}
	srv := server.NewMCPServer("whatsapp-transfer", cfg.Version, server.WithToolCapabilities(false), server.WithToolFilter(a.filterTools))
	a.registerMediaLink(srv)
	if cfg.AllowSend && len(fetcher.hosts) > 0 {
		a.registerURLImport(srv)
	}
	a.mcp = server.NewStreamableHTTPServer(srv, server.WithStateLess(true),
		server.WithDisableStreaming(true), server.WithStreamableHTTPLogger(slog.New(slog.DiscardHandler)))
	return a, nil
}

func parseHTTPSOrigin(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil ||
		strings.ContainsAny(raw, "?#%") || (u.Path != "" && u.Path != "/") ||
		strings.HasSuffix(u.Host, ":") {
		return nil, errors.New("transfer origin must be a single HTTPS origin")
	}
	if port := u.Port(); port != "" {
		n, err := strconv.ParseUint(port, 10, 16)
		if err != nil || n == 0 {
			return nil, errors.New("transfer origin has an invalid port")
		}
	}
	u.Path = ""
	return u, nil
}

func (a *adapter) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Content-Type-Options", "nosniff")

	if r.URL.Path == "/mcp" && r.URL.RawPath == "" {
		if !validBearer(r, a.publicToken) {
			w.Header().Set("WWW-Authenticate", `Bearer realm="whatsapp-transfer"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if origins := r.Header.Values("Origin"); len(origins) > 0 {
			if len(origins) != 1 || !strings.EqualFold(origins[0], a.origin.String()) {
				http.Error(w, "origin not allowed", http.StatusForbidden)
				return
			}
		}
		r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
		a.mcp.ServeHTTP(w, r)
		return
	}
	if id, ok := strings.CutPrefix(r.URL.Path, MediaPath+"/"); ok &&
		r.URL.RawPath == "" && r.URL.RawQuery == "" && !r.URL.ForceQuery && validTransferID(id) &&
		(r.Method == http.MethodGet || r.Method == http.MethodHead) {
		a.redeem(w, r, id)
		return
	}
	http.NotFound(w, r)
}

func (a *adapter) backendCall(ctx context.Context, method, path string, body io.Reader, filename string) (*http.Response, error) {
	u := *a.backend
	u.Path = path
	req, err := http.NewRequestWithContext(ctx, method, u.String(), body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+a.backendToken)
	req.Header.Set(adapterInstanceHeader, a.id)
	if filename != "" {
		req.Header.Set("Content-Type", "application/octet-stream")
		req.Header.Set("X-Filename", base64.RawURLEncoding.EncodeToString([]byte(filename)))
	} else if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return a.httpClient.Do(req)
}

func decodeBackendResponse(resp *http.Response, result any) error {
	const limit = 64 << 10
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return err
	}
	if len(data) > limit {
		return errors.New("daemon result exceeds the size limit")
	}
	return json.Unmarshal(data, result)
}

func (a *adapter) registerMediaLink(srv *server.MCPServer) {
	tool := mcp.NewTool("create_media_link",
		mcp.WithDescription("Create an HTTPS link for a cached WhatsApp attachment so a remote client can import it without access to the daemon's filesystem. Preparing it can ask your paired phone to recover expired media, and the returned URL allows anyone holding it to download the file once during its five-minute lifetime. Returns url, expires_at, filename and size in bytes. Use download_media if the client can access the daemon's filesystem."),
		mcp.WithString("chat_jid", mcp.Required(), mcp.Description("WhatsApp chat JID from list_chats, such as <digits>@s.whatsapp.net or <digits>-<timestamp>@g.us")),
		mcp.WithString("message_id", mcp.Required(), mcp.Description("WhatsApp message ID from list_messages in the specified chat")),
		mcp.WithReadOnlyHintAnnotation(false),
		mcp.WithDestructiveHintAnnotation(false),
		mcp.WithIdempotentHintAnnotation(false),
		mcp.WithOpenWorldHintAnnotation(true),
	)
	srv.AddTool(tool, mcp.NewTypedToolHandler(a.createMediaLink))
}

func (a *adapter) createMediaLink(ctx context.Context, _ mcp.CallToolRequest, args MediaRequest) (*mcp.CallToolResult, error) {
	if args.ChatJID == "" || args.MessageID == "" {
		return mcp.NewToolResultError("chat_jid and message_id are required"), nil
	}

	data, err := json.Marshal(args)
	if err != nil {
		return mcp.NewToolResultError("invalid media link request"), nil
	}
	resp, err := a.backendCall(ctx, http.MethodPost, MediaPath, bytes.NewReader(data), "")
	if err != nil {
		return mcp.NewToolResultError("transfer daemon unavailable"), nil
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusNotFound:
		return mcp.NewToolResultError("attachment unavailable"), nil
	case http.StatusTooManyRequests:
		return mcp.NewToolResultError("pending media link limit reached; redeem a link or wait for expiry"), nil
	case http.StatusOK:
	default:
		return mcp.NewToolResultError("daemon could not prepare the attachment"), nil
	}

	var grant MediaGrant
	if err := decodeBackendResponse(resp, &grant); err != nil || !validTransferID(grant.ID) ||
		grant.Filename == "" || grant.Size < 0 || !grant.ExpiresAt.After(time.Now()) {
		return mcp.NewToolResultError("daemon returned an invalid media grant"), nil
	}
	link := *a.origin
	link.Path = MediaPath + "/" + grant.ID
	return mcp.NewToolResultJSON(struct {
		URL       string    `json:"url"`
		ExpiresAt time.Time `json:"expires_at"`
		Filename  string    `json:"filename"`
		Size      int64     `json:"size"`
	}{link.String(), grant.ExpiresAt, grant.Filename, grant.Size})
}

func (a *adapter) redeem(w http.ResponseWriter, r *http.Request, id string) {
	method := r.Method
	if method == http.MethodGet {
		select {
		case a.streams <- struct{}{}:
			defer func() { <-a.streams }()
		default:
			// Check validity without consuming the link or opening a third stream.
			method = http.MethodHead
		}
	}

	resp, err := a.backendCall(r.Context(), method, MediaPath+"/"+id, nil, "")
	if err != nil {
		http.Error(w, "transfer daemon unavailable", http.StatusServiceUnavailable)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		http.NotFound(w, r)
		return
	}
	disposition := resp.Header.Get("Content-Disposition")
	if resp.StatusCode != http.StatusOK || resp.ContentLength < 0 || disposition == "" {
		http.Error(w, "attachment temporarily unavailable", http.StatusServiceUnavailable)
		return
	}
	if method != r.Method {
		http.Error(w, "media streams busy; try again", http.StatusTooManyRequests)
		return
	}

	w.Header().Set("Content-Disposition", disposition)
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.FormatInt(resp.ContentLength, 10))
	w.WriteHeader(http.StatusOK)
	if method == http.MethodGet {
		_, _ = io.Copy(w, resp.Body)
	}
}

// The adapter can outlive the daemon when its read-only setting changes.
func (a *adapter) filterTools(ctx context.Context, tools []mcp.Tool) []mcp.Tool {
	isImport := func(tool mcp.Tool) bool { return tool.Name == urlImportTool }
	if !slices.ContainsFunc(tools, isImport) {
		return tools
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	resp, err := a.backendCall(ctx, http.MethodGet, CapabilitiesPath, nil, "")
	if err == nil {
		defer resp.Body.Close()
		var caps Capabilities
		if resp.StatusCode == http.StatusOK && decodeBackendResponse(resp, &caps) == nil && caps.AllowSend {
			return tools
		}
	}
	return slices.DeleteFunc(tools, isImport)
}

type urlImportRequest struct {
	ImportRequest
	SourceURL string `json:"source_url"`
}

func (a *adapter) registerURLImport(srv *server.MCPServer) {
	tool := mcp.NewTool(urlImportTool,
		mcp.WithDescription("Fetch an approved HTTPS download and send it to a WhatsApp chat as an attachment, with the same send result {Success, Message, ID} as send_file. Use send_file for local files or delete_message to request revocation after sending. If interrupted, check WhatsApp before trying again."),
		mcp.WithString("recipient", mcp.Required(), mcp.Description("phone digits in E.164 without a + prefix, spaces or punctuation, or an individual or group WhatsApp JID")),
		mcp.WithString("source_url", mcp.Required(), mcp.Description("direct HTTPS GET URL on an approved source host, up to 32 MiB")),
		mcp.WithString("caption", mcp.Description("optional caption for images, videos or documents")),
		mcp.WithBoolean("view_once", mcp.DefaultBool(false), mcp.Description("mark image, video or audio as view-once, default false")),
		mcp.WithBoolean("mark_chat_read", mcp.DefaultBool(false), mcp.Description("acknowledge recent incoming messages after a successful send, default false")),
		mcp.WithReadOnlyHintAnnotation(false),
		mcp.WithDestructiveHintAnnotation(false),
		mcp.WithIdempotentHintAnnotation(false),
		mcp.WithOpenWorldHintAnnotation(true),
	)
	srv.AddTool(tool, mcp.NewTypedToolHandler(a.importURL))
}

func (a *adapter) importURL(ctx context.Context, _ mcp.CallToolRequest, args urlImportRequest) (*mcp.CallToolResult, error) {
	if args.Recipient == "" || args.SourceURL == "" {
		return mcp.NewToolResultError("recipient and source_url are required"), nil
	}
	source, err := url.Parse(args.SourceURL)
	if err != nil || strings.Contains(args.SourceURL, "#") {
		return mcp.NewToolResultError("invalid source URL"), nil
	}
	if _, err := a.fetcher.validate(source); err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	select {
	case a.imports <- struct{}{}:
		defer func() { <-a.imports }()
	default:
		return mcp.NewToolResultError("two imports are already running; try again when one finishes"), nil
	}

	admission, err := a.admit(ctx, args.ImportRequest)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}

	fetchCtx, cancelFetch := context.WithTimeout(ctx, fetchTimeout)
	defer cancelFetch()
	sourceResp, filename, err := a.fetcher.fetch(fetchCtx, source)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	defer sourceResp.Body.Close()

	body := &sourceBody{reader: sourceResp.Body, remaining: MaxImportBytes}
	resp, err := a.backendCall(ctx, http.MethodPost, UploadPath+"/"+admission.ID, body, filename)
	if errors.Is(err, errSourceTooLarge) {
		return mcp.NewToolResultError(errSourceTooLarge.Error()), nil
	}

	const unknown = "attachment upload or send was interrupted; check WhatsApp before trying again"
	if err != nil {
		return mcp.NewToolResultError(unknown), nil
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusBadRequest:
		return mcp.NewToolResultError("attachment is empty, incomplete or invalid; the daemon refused it before sending"), nil
	case http.StatusForbidden:
		return mcp.NewToolResultError("the daemon disabled sending before the attachment was dispatched"), nil
	case http.StatusConflict:
		return mcp.NewToolResultError("upload admission expired or the WhatsApp session changed before sending"), nil
	case http.StatusRequestEntityTooLarge:
		return mcp.NewToolResultError(errSourceTooLarge.Error()), nil
	case http.StatusServiceUnavailable:
		return mcp.NewToolResultError("the daemon is busy and refused the upload before sending"), nil
	case http.StatusOK:
	default:
		return mcp.NewToolResultError(unknown), nil
	}
	var result json.RawMessage
	if err := decodeBackendResponse(resp, &result); err != nil {
		return mcp.NewToolResultError(unknown), nil
	}
	return mcp.NewToolResultText(string(result)), nil
}

func (a *adapter) admit(ctx context.Context, args ImportRequest) (ImportAdmission, error) {
	data, err := json.Marshal(args)
	if err != nil {
		return ImportAdmission{}, errors.New("invalid import request")
	}
	resp, err := a.backendCall(ctx, http.MethodPost, AdmitPath, bytes.NewReader(data), "")
	if err != nil {
		return ImportAdmission{}, errors.New("transfer daemon unavailable")
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusTooManyRequests:
		return ImportAdmission{}, errors.New("send limit reached; wait before requesting another import")
	case http.StatusForbidden:
		return ImportAdmission{}, errors.New("daemon does not allow sends")
	case http.StatusBadRequest:
		return ImportAdmission{}, errors.New("daemon refused the recipient")
	case http.StatusConflict, http.StatusServiceUnavailable:
		return ImportAdmission{}, errors.New("WhatsApp session unavailable")
	case http.StatusOK:
	default:
		return ImportAdmission{}, errors.New("daemon refused the import")
	}

	var admission ImportAdmission
	if err := decodeBackendResponse(resp, &admission); err != nil || !validTransferID(admission.ID) {
		return ImportAdmission{}, errors.New("daemon returned an invalid upload admission")
	}
	return admission, nil
}
