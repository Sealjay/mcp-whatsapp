package main

import (
	"github.com/sealjay/mcp-whatsapp/internal/security"

	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/sealjay/mcp-whatsapp/internal/transfer"
)

const defaultTransferBackend = "127.0.0.1:8766"

func runTransfer(args []string) int {
	fs := flag.NewFlagSet("transfer", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	addr := fs.String("addr", "127.0.0.1:8767", "HTTP listen address behind an HTTPS reverse proxy (literal loopback)")
	backend := fs.String("backend", "http://"+defaultTransferBackend, "private serve listener (literal loopback HTTP origin)")
	origin := fs.String("origin", "", "public HTTPS origin for MCP and one-use links")
	hosts := fs.String("source-hosts", "", "comma-separated exact DNS names allowed for URL imports")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	publicToken := os.Getenv("WHATSAPP_MCP_TRANSFER_TOKEN")
	backendToken := os.Getenv("WHATSAPP_MCP_TRANSFER_BACKEND_TOKEN")
	if !security.IsLoopbackLiteral(*addr) || *origin == "" {
		fmt.Fprintln(os.Stderr, "transfer: a literal loopback -addr and public HTTPS -origin are required")
		return 2
	}
	if publicToken == "" || backendToken == "" || publicToken == backendToken {
		fmt.Fprintln(os.Stderr, "transfer: set distinct WHATSAPP_MCP_TRANSFER_TOKEN and WHATSAPP_MCP_TRANSFER_BACKEND_TOKEN values")
		return 2
	}
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	caps, err := transfer.FetchCapabilities(ctx, *backend, backendToken)
	if err != nil {
		fmt.Fprintf(os.Stderr, "transfer: %v\n", err)
		return 1
	}
	handler, err := transfer.NewAdapter(transfer.AdapterConfig{
		Origin: *origin, PublicToken: publicToken, BackendURL: *backend, BackendToken: backendToken,
		SourceHosts: *hosts, Version: Version, AllowSend: caps.AllowSend,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "transfer: %v\n", err)
		return 2
	}
	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		fmt.Fprintf(os.Stderr, "transfer: %v\n", err)
		return 1
	}
	fmt.Fprintf(os.Stderr, "whatsapp-mcp transfer listening on http://%s behind HTTPS\n", ln.Addr())
	if err := runTransferHTTP(ctx, ln, handler); err != nil {
		fmt.Fprintf(os.Stderr, "transfer: %v\n", err)
		return 1
	}
	return 0
}

func runTransferHTTP(ctx context.Context, ln net.Listener, handler http.Handler) error {
	srv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       45 * time.Second,
		WriteTimeout:      4 * time.Minute,
		IdleTimeout:       30 * time.Second,
		MaxHeaderBytes:    16 << 10,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}
	done := make(chan struct{})
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		select {
		case <-ctx.Done():
			shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if srv.Shutdown(shutdown) != nil {
				_ = srv.Close()
			}
		case <-done:
		}
	}()
	err := srv.Serve(ln)
	close(done)
	<-stopped
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}
