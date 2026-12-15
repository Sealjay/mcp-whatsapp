package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/sealjay/mcp-whatsapp/internal/client"
	"github.com/sealjay/mcp-whatsapp/internal/daemon"
	mcpsrv "github.com/sealjay/mcp-whatsapp/internal/mcp"
	"github.com/sealjay/mcp-whatsapp/internal/security"
	"github.com/sealjay/mcp-whatsapp/internal/store"
	"github.com/sealjay/mcp-whatsapp/internal/transfer"
)

func runServe(storeDir string, redactor *security.Redactor, args []string) int {
	cfg, err := parseServeConfig(args)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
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
	allowedMediaRoot := cfg.mediaRoot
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
		LabelsEnabled:       cfg.labelsEnabled,
		FullHistory:         cfg.fullHistory,
		LinkPreviewsEnabled: cfg.linkPreviews,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "init client: %v\n", err)
		return 1
	}

	stopArchive, err := c.StartMediaArchive(ctx, cfg.archiveCfg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "media archive: %v\n", err)
		return 1
	}
	defer stopArchive()

	drv := newProductionDriver(c)

	d, err := daemon.New(daemon.Config{
		Addr:   cfg.addr,
		Driver: drv, MCPHandler: func(state daemon.PairState) http.Handler {
			return mcpsrv.NewServerWithOptions(c, state, mcpsrv.Options{ReadOnly: cfg.readOnly, LabelsEnabled: cfg.labelsEnabled, AllowedChats: cfg.allowedChats}).HTTPHandler()
		},
		AuthToken:      cfg.authToken,
		PublicOrigin:   cfg.publicOrigin,
		DisablePairing: len(cfg.allowedChats) > 0,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "daemon.New: %v\n", err)
		return 1
	}

	if cfg.readOnly && len(cfg.allowedChats) == 0 {
		fmt.Fprintln(os.Stderr, "read-only mode: WhatsApp mutation tools are disabled; /pair remains available to the operator")
	}
	if len(cfg.allowedChats) > 0 {
		fmt.Fprintf(os.Stderr, "chat allowlist: tools are restricted to %d chat(s); account-wide tools are disabled\n", len(cfg.allowedChats))
	}
	if cfg.labelsEnabled {
		fmt.Fprintln(os.Stderr, "WhatsApp Business label sync and tools are enabled")
	}
	if cfg.linkPreviews {
		fmt.Fprintln(os.Stderr, "Link previews are enabled: send_message fetches the first URL in its text")
	}

	var transferErr <-chan error
	if cfg.transferAddr != "" {
		staging, err := transfer.PrepareUploadStaging(allowedMediaRoot, absStore)
		if err != nil {
			fmt.Fprintf(os.Stderr, "private transfer staging: %v\n", err)
			return 1
		}
		ln, err := net.Listen("tcp", cfg.transferAddr)
		if err != nil {
			fmt.Fprintf(os.Stderr, "private transfer listener: %v\n", err)
			return 1
		}
		done := make(chan error, 1)
		transferErr = done
		handler := transfer.NewBackend(c, cfg.transferToken, staging, !cfg.readOnly)
		go func() {
			err := runTransferHTTP(ctx, ln, handler)
			if err != nil {
				cancel()
			}
			done <- err
		}()
		fmt.Fprintf(os.Stderr, "private transfer listener on http://%s\n", ln.Addr())
	}

	if len(cfg.allowedChats) > 0 {
		fmt.Fprintf(os.Stderr, "whatsapp-mcp listening on http://%s (MCP at /mcp; pairing disabled)\n", cfg.addr)
	} else {
		fmt.Fprintf(os.Stderr, "whatsapp-mcp listening on http://%s (MCP at /mcp, pairing at /pair)\n", cfg.addr)
	}
	if len(cfg.allowedChats) == 0 && !c.IsLoggedIn() {
		fmt.Fprintf(os.Stderr, "unpaired: open http://%s/pair to scan QR\n", cfg.addr)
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
