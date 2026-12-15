package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"

	"github.com/sealjay/mcp-whatsapp/internal/client"
	"github.com/sealjay/mcp-whatsapp/internal/daemon"
	mcpsrv "github.com/sealjay/mcp-whatsapp/internal/mcp"
	"github.com/sealjay/mcp-whatsapp/internal/security"
	"github.com/sealjay/mcp-whatsapp/internal/store"
	"github.com/sealjay/mcp-whatsapp/internal/transfer"
)

func runServe(storeDir string, redactor *security.Redactor, args []string) int {
	var (
		addr          string
		allowRemote   bool
		readOnly      bool
		labelsEnabled bool
		linkPreviews  bool
	)
	if value := os.Getenv("WHATSAPP_MCP_READ_ONLY"); value != "" {
		var err error
		readOnly, err = strconv.ParseBool(value)
		if err != nil {
			fmt.Fprintln(os.Stderr, "WHATSAPP_MCP_READ_ONLY must be a boolean (for example, 1 or 0)")
			return 2
		}
	}
	if value := os.Getenv("WHATSAPP_MCP_LABELS"); value != "" {
		var err error
		labelsEnabled, err = strconv.ParseBool(value)
		if err != nil {
			fmt.Fprintln(os.Stderr, "WHATSAPP_MCP_LABELS must be a boolean (for example, 1 or 0)")
			return 2
		}
	}
	if value := os.Getenv("WHATSAPP_MCP_LINK_PREVIEWS"); value != "" {
		var err error
		linkPreviews, err = strconv.ParseBool(value)
		if err != nil {
			fmt.Fprintln(os.Stderr, "WHATSAPP_MCP_LINK_PREVIEWS must be a boolean (for example, 1 or 0)")
			return 2
		}
	}
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	transferAddr := fs.String("transfer-addr", "", "enable a private transfer listener at this literal loopback address")
	fs.StringVar(&addr, "addr", "", "HTTP bind address (default: 127.0.0.1:8765, env WHATSAPP_MCP_ADDR)")
	fs.BoolVar(&allowRemote, "allow-remote", false, "allow binding to a non-loopback address")
	fullHistoryFlag := registerFullHistory(fs)
	archiveTypes := fs.String("archive-media", "", "archive selected incoming media: image,audio,video,document (default: off)")
	archiveFileLimit := fs.Int64("archive-file-limit", client.DefaultArchiveFileLimit, "maximum archived file size in bytes")
	archiveBudget := fs.Int64("archive-budget", client.DefaultArchiveBudget, "total archive budget in bytes")
	fs.BoolVar(&readOnly, "read-only", readOnly, "exclude tools that send or mutate WhatsApp (env WHATSAPP_MCP_READ_ONLY)")
	fs.BoolVar(&labelsEnabled, "enable-labels", labelsEnabled, "enable WhatsApp Business label sync and tools (env WHATSAPP_MCP_LABELS)")
	allowedChatsRaw := fs.String("allowed-chats", os.Getenv("WHATSAPP_MCP_ALLOWED_CHATS"), "restrict all tools to these chats: comma-separated phone numbers, JIDs, LIDs or group JIDs (env WHATSAPP_MCP_ALLOWED_CHATS)")
	recoverChatsRaw := fs.String("recover-chats", os.Getenv("WHATSAPP_MCP_RECOVER_CHATS"), "ask the phone to resend unavailable messages in these chats: comma-separated phone numbers, JIDs, LIDs or group JIDs (env WHATSAPP_MCP_RECOVER_CHATS)")
	fs.BoolVar(&linkPreviews, "enable-link-previews", linkPreviews, "fetch a link preview for sent text that contains a URL (env WHATSAPP_MCP_LINK_PREVIEWS)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	allowedChats, err := mcpsrv.ParseChatAllowlist(*allowedChatsRaw)
	if err != nil {
		fmt.Fprintf(os.Stderr, "-allowed-chats: %v\n", err)
		return 2
	}
	_, allowlistConfigured := os.LookupEnv("WHATSAPP_MCP_ALLOWED_CHATS")
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "allowed-chats" {
			allowlistConfigured = true
		}
	})
	if allowlistConfigured && len(allowedChats) == 0 {
		fmt.Fprintln(os.Stderr, "-allowed-chats must contain at least one chat")
		return 2
	}
	recoverChats, err := recoveryChats(*recoverChatsRaw, readOnly, allowedChats)
	if err != nil {
		fmt.Fprintf(os.Stderr, "-recover-chats: %v\n", err)
		return 2
	}
	if len(allowedChats) > 0 && *transferAddr != "" {
		fmt.Fprintln(os.Stderr, "-allowed-chats cannot be combined with -transfer-addr: the transfer listener is not restricted to the allowlist")
		return 2
	}
	fullHistory, fullHistoryErr := resolveFullHistory(fs, *fullHistoryFlag, os.Getenv)
	if fullHistoryErr != nil {
		fmt.Fprintf(os.Stderr, "serve: %v\n", fullHistoryErr)
		return 2
	}

	archiveCfg, err := client.ParseMediaArchiveConfig(*archiveTypes, *archiveFileLimit, *archiveBudget)
	if err != nil {
		fmt.Fprintf(os.Stderr, "serve: %v\n", err)
		return 2
	}

	addr = resolveAddr(addr)
	if !allowRemote && !isLoopbackAddr(addr) {
		fmt.Fprintf(os.Stderr, "refusing to bind to non-loopback address %q; pass -allow-remote if you mean it\n", addr)
		return 2
	}

	// When binding to a non-loopback address we require a shared bearer
	// token. Loopback-only operation intentionally keeps no token so local
	// editors and curl can hit the daemon without extra setup.
	var authToken string
	if allowRemote {
		authToken = os.Getenv("WHATSAPP_MCP_TOKEN")
		if authToken == "" {
			fmt.Fprintln(os.Stderr, "-allow-remote requires WHATSAPP_MCP_TOKEN to be set in the environment")
			return 2
		}
	}

	transferToken := os.Getenv("WHATSAPP_MCP_TRANSFER_BACKEND_TOKEN")
	if *transferAddr != "" && (!transfer.IsLoopbackLiteral(*transferAddr) || transferToken == "" ||
		transferToken == authToken || transferToken == os.Getenv("WHATSAPP_MCP_TRANSFER_TOKEN")) {
		fmt.Fprintln(os.Stderr, "serve: -transfer-addr requires a literal loopback address and a distinct WHATSAPP_MCP_TRANSFER_BACKEND_TOKEN")
		return 2
	}

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	lock, err := store.TryLock(storeDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		return 1
	}
	defer lock.Release()

	absStore, err := filepath.Abs(storeDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "resolve store dir: %v\n", err)
		return 1
	}
	allowedMediaRoot := os.Getenv("WHATSAPP_MCP_MEDIA_ROOT")
	if allowedMediaRoot == "" {
		allowedMediaRoot = filepath.Join(absStore, "uploads")
	}
	allowedMediaRoot = filepath.Clean(allowedMediaRoot)
	if mkErr := os.MkdirAll(allowedMediaRoot, 0o755); mkErr != nil {
		fmt.Fprintf(os.Stderr, "warn: could not create media root %q: %v\n", allowedMediaRoot, mkErr)
	}
	// Operator UX: make the media root obvious on boot so users know where
	// to drop outbound attachments.
	fmt.Fprintf(os.Stderr, "media root: %s (drop outbound files here)\n", allowedMediaRoot)

	st, err := store.Open(storeDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "open store: %v\n", err)
		return 1
	}
	defer st.Close()

	c, err := client.New(ctx, client.Config{
		StoreDir:            storeDir,
		Store:               st,
		Logger:              client.NewStderrLogger("Client", "INFO", false),
		AllowedMediaRoot:    allowedMediaRoot,
		Redactor:            redactor,
		LabelsEnabled:       labelsEnabled,
		FullHistory:         fullHistory,
		LinkPreviewsEnabled: linkPreviews,
		Recovery:            client.RecoveryConfig{Chats: recoverChats},
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "init client: %v\n", err)
		return 1
	}

	stopArchive, err := c.StartMediaArchive(ctx, archiveCfg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "media archive: %v\n", err)
		return 1
	}
	defer stopArchive()

	drv := newProductionDriver(c)

	// The daemon owns the pair cache, so build it first, then hand the cache
	// to the MCP server (so pairing_status can surface the live QR), then
	// mount the MCP HTTP handler back onto the daemon.
	d, err := daemon.New(daemon.Config{
		Addr:           addr,
		Driver:         drv,
		AuthToken:      authToken,
		PublicOrigin:   os.Getenv("WHATSAPP_MCP_PUBLIC_ORIGIN"),
		DisablePairing: len(allowedChats) > 0,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "daemon.New: %v\n", err)
		return 1
	}

	mcpServer := mcpsrv.NewServerWithOptions(c, d.Cache(), mcpsrv.Options{
		ReadOnly:      readOnly,
		LabelsEnabled: labelsEnabled,
		AllowedChats:  allowedChats,
	})
	if readOnly && len(allowedChats) == 0 {
		fmt.Fprintln(os.Stderr, "read-only mode: WhatsApp mutation tools are disabled; /pair remains available to the operator")
	}
	if len(allowedChats) > 0 {
		fmt.Fprintf(os.Stderr, "chat allowlist: tools are restricted to %d chat(s); account-wide tools are disabled\n", len(allowedChats))
	}
	if labelsEnabled {
		fmt.Fprintln(os.Stderr, "WhatsApp Business label sync and tools are enabled")
	}
	if len(recoverChats) > 0 {
		fmt.Fprintf(os.Stderr, "message recovery: unavailable messages in %d chat(s) are requested from the phone\n", len(recoverChats))
	}
	if linkPreviews {
		fmt.Fprintln(os.Stderr, "Link previews are enabled: send_message fetches the first URL in its text")
	}
	d.SetMCPMount(mcpServer.AttachHTTP)

	var transferErr <-chan error
	if *transferAddr != "" {
		staging, err := transfer.PrepareUploadStaging(allowedMediaRoot, absStore)
		if err != nil {
			fmt.Fprintf(os.Stderr, "private transfer staging: %v\n", err)
			return 1
		}
		ln, err := net.Listen("tcp", *transferAddr)
		if err != nil {
			fmt.Fprintf(os.Stderr, "private transfer listener: %v\n", err)
			return 1
		}
		done := make(chan error, 1)
		transferErr = done
		handler := transfer.NewBackend(c, transferToken, staging, !readOnly)
		go func() {
			err := runTransferHTTP(ctx, ln, handler)
			if err != nil {
				cancel()
			}
			done <- err
		}()
		fmt.Fprintf(os.Stderr, "private transfer listener on http://%s\n", ln.Addr())
	}

	if len(allowedChats) > 0 {
		fmt.Fprintf(os.Stderr, "whatsapp-mcp listening on http://%s (MCP at /mcp; pairing disabled)\n", addr)
	} else {
		fmt.Fprintf(os.Stderr, "whatsapp-mcp listening on http://%s (MCP at /mcp, pairing at /pair)\n", addr)
	}
	if len(allowedChats) == 0 && !c.IsLoggedIn() {
		fmt.Fprintf(os.Stderr, "unpaired: open http://%s/pair to scan QR\n", addr)
	}
	runErr := d.Run(ctx)
	cancel()
	if transferErr != nil {
		if err := <-transferErr; err != nil {
			fmt.Fprintf(os.Stderr, "private transfer listener: %v\n", err)
			return 1
		}
	}
	if err := runErr; err != nil && !errors.Is(err, http.ErrServerClosed) {
		fmt.Fprintf(os.Stderr, "daemon: %v\n", err)
		return 1
	}
	return 0
}

// resolveAddr applies the -addr / WHATSAPP_MCP_ADDR / default precedence.
func resolveAddr(flagValue string) string {
	if flagValue != "" {
		return flagValue
	}
	if env := os.Getenv("WHATSAPP_MCP_ADDR"); env != "" {
		return env
	}
	return "127.0.0.1:8765"
}

// isLoopbackAddr reports whether addr's host resolves to a loopback IP.
// Hostnames (including "localhost") are resolved via DNS; all returned
// addresses must be loopback for the check to pass. Non-loopback binds
// require -allow-remote.
func isLoopbackAddr(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	// If it parses directly as an IP, check without DNS.
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback()
	}
	// Resolve hostname and require every address to be loopback.
	addrs, err := net.LookupHost(host)
	if err != nil || len(addrs) == 0 {
		return false
	}
	for _, a := range addrs {
		ip := net.ParseIP(a)
		if ip == nil || !ip.IsLoopback() {
			return false
		}
	}
	return true
}

// recoveryChats parses -recover-chats. Recovery sends requests to the
// account's phone, so it is refused in read-only mode, and with -allowed-chats
// every recovery chat must also be allowed.
func recoveryChats(raw string, readOnly bool, allowedChats []string) ([]string, error) {
	chats, err := mcpsrv.ParseChatAllowlist(raw)
	if err != nil || len(chats) == 0 {
		return nil, err
	}
	if readOnly {
		return nil, errors.New("cannot be combined with read-only mode: recovery sends requests to the phone")
	}
	if len(allowedChats) > 0 {
		allowed := make(map[string]bool, len(allowedChats))
		for _, chat := range allowedChats {
			allowed[chat] = true
		}
		for _, chat := range chats {
			if !allowed[chat] {
				return nil, fmt.Errorf("chat %q is not in -allowed-chats", chat)
			}
		}
	}
	return chats, nil
}
