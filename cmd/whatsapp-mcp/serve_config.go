package main

import (
	"errors"
	"flag"
	"fmt"
	"github.com/sealjay/mcp-whatsapp/internal/client"
	mcpsrv "github.com/sealjay/mcp-whatsapp/internal/mcp"
	"github.com/sealjay/mcp-whatsapp/internal/security"
	"os"
	"strconv"
)

type serveConfig struct {
	addr, authToken, transferAddr, transferToken, mediaRoot, publicOrigin string
	readOnly, labelsEnabled, linkPreviews, fullHistory                    bool
	allowedChats, sendAllowedChats, recoverChats                          []string
	sendAllowedFile                                                       string
	archiveCfg                                                            client.MediaArchiveConfig
}

func parseServeConfig(args []string) (serveConfig, error) {
	var cfg serveConfig
	var err error
	var allowRemote bool
	for _, opt := range []struct {
		env string
		dst *bool
	}{{"WHATSAPP_MCP_READ_ONLY", &cfg.readOnly}, {"WHATSAPP_MCP_LABELS", &cfg.labelsEnabled}, {"WHATSAPP_MCP_LINK_PREVIEWS", &cfg.linkPreviews}} {
		if value := os.Getenv(opt.env); value != "" {
			*opt.dst, err = strconv.ParseBool(value)
			if err != nil {
				return cfg, fmt.Errorf("%s must be a boolean (for example, 1 or 0)", opt.env)
			}
		}
	}
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	fs.StringVar(&cfg.transferAddr, "transfer-addr", "", "enable a private transfer listener at this literal loopback address")
	fs.StringVar(&cfg.addr, "addr", "", "HTTP bind address (default: 127.0.0.1:8765, env WHATSAPP_MCP_ADDR)")
	fs.BoolVar(&allowRemote, "allow-remote", false, "allow binding to a non-loopback address")
	fullHistoryFlag := registerFullHistory(fs)
	archiveTypes := fs.String("archive-media", "", "archive selected incoming media: image,audio,video,document (default: off)")
	archiveFileLimit := fs.Int64("archive-file-limit", client.DefaultArchiveFileLimit, "maximum archived file size in bytes")
	archiveBudget := fs.Int64("archive-budget", client.DefaultArchiveBudget, "total archive budget in bytes")
	fs.BoolVar(&cfg.readOnly, "read-only", cfg.readOnly, "exclude tools that send or mutate WhatsApp (env WHATSAPP_MCP_READ_ONLY)")
	fs.BoolVar(&cfg.labelsEnabled, "enable-labels", cfg.labelsEnabled, "enable WhatsApp Business label sync and tools (env WHATSAPP_MCP_LABELS)")
	allowedChatsRaw := fs.String("allowed-chats", os.Getenv("WHATSAPP_MCP_ALLOWED_CHATS"), "restrict all tools to these chats: comma-separated phone numbers, JIDs, LIDs or group JIDs (env WHATSAPP_MCP_ALLOWED_CHATS)")
	sendAllowedRaw := fs.String("send-allowed-chats", os.Getenv("WHATSAPP_MCP_SEND_ALLOWED_CHATS"), "restrict sending and other changes to these chats, leaving reading unrestricted (env WHATSAPP_MCP_SEND_ALLOWED_CHATS)")
	fs.StringVar(&cfg.sendAllowedFile, "send-allowed-file", os.Getenv("WHATSAPP_MCP_SEND_ALLOWED_FILE"), "JSON access file whose chats may be sent to, re-read on every send (env WHATSAPP_MCP_SEND_ALLOWED_FILE)")
	recoverChatsRaw := fs.String("recover-chats", os.Getenv("WHATSAPP_MCP_RECOVER_CHATS"), "ask the phone to resend unavailable messages in these chats: comma-separated phone numbers, JIDs, LIDs or group JIDs (env WHATSAPP_MCP_RECOVER_CHATS)")
	fs.BoolVar(&cfg.linkPreviews, "enable-link-previews", cfg.linkPreviews, "fetch a link preview for sent text that contains a URL (env WHATSAPP_MCP_LINK_PREVIEWS)")
	if err := fs.Parse(args); err != nil {
		return cfg, err
	}
	cfg.allowedChats, err = mcpsrv.ParseChatAllowlist(*allowedChatsRaw)
	if err != nil {
		return cfg, fmt.Errorf("-allowed-chats: %v", err)
	}
	_, allowlistConfigured := os.LookupEnv("WHATSAPP_MCP_ALLOWED_CHATS")
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "allowed-chats" {
			allowlistConfigured = true
		}
	})
	if allowlistConfigured && len(cfg.allowedChats) == 0 {
		return cfg, errors.New("-allowed-chats must contain at least one chat")
	}
	cfg.sendAllowedChats, err = sendAllowlist(fs, *sendAllowedRaw, cfg)
	if err != nil {
		return cfg, fmt.Errorf("-send-allowed-chats: %v", err)
	}
	if cfg.sendAllowedFile != "" && (cfg.readOnly || cfg.transferAddr != "") {
		return cfg, errors.New("-send-allowed-file cannot be combined with -read-only or -transfer-addr")
	}
	cfg.recoverChats, err = recoveryChats(*recoverChatsRaw, cfg.readOnly, cfg.allowedChats)
	if err != nil {
		return cfg, fmt.Errorf("-recover-chats: %v", err)
	}
	if len(cfg.allowedChats) > 0 && cfg.transferAddr != "" {
		return cfg, errors.New("-allowed-chats cannot be combined with -transfer-addr: the transfer listener is not restricted to the allowlist")
	}
	cfg.fullHistory, err = resolveFullHistory(fs, *fullHistoryFlag, os.Getenv)
	if err != nil {
		return cfg, fmt.Errorf("serve: %v", err)
	}

	cfg.archiveCfg, err = client.ParseMediaArchiveConfig(*archiveTypes, *archiveFileLimit, *archiveBudget)
	if err != nil {
		return cfg, fmt.Errorf("serve: %v", err)
	}

	cfg.addr = resolveAddr(cfg.addr)
	if !allowRemote && !security.IsLoopbackBind(cfg.addr) {
		return cfg, fmt.Errorf("refusing to bind to non-loopback address %q; pass -allow-remote if you mean it", cfg.addr)
	}

	// When binding to a non-loopback address we require a shared bearer
	// token. Loopback-only operation intentionally keeps no token so local
	// editors and curl can hit the daemon without extra setup.

	if allowRemote {
		cfg.authToken = os.Getenv("WHATSAPP_MCP_TOKEN")
		if cfg.authToken == "" {
			return cfg, errors.New("-allow-remote requires WHATSAPP_MCP_TOKEN to be set in the environment")
		}
	}

	cfg.transferToken = os.Getenv("WHATSAPP_MCP_TRANSFER_BACKEND_TOKEN")
	if cfg.transferAddr != "" && (!security.IsLoopbackLiteral(cfg.transferAddr) || cfg.transferToken == "" ||
		cfg.transferToken == cfg.authToken || cfg.transferToken == os.Getenv("WHATSAPP_MCP_TRANSFER_TOKEN")) {
		return cfg, errors.New("serve: -transfer-addr requires a literal loopback address and a distinct WHATSAPP_MCP_TRANSFER_BACKEND_TOKEN")
	}

	cfg.mediaRoot = os.Getenv("WHATSAPP_MCP_MEDIA_ROOT")
	cfg.publicOrigin = os.Getenv("WHATSAPP_MCP_PUBLIC_ORIGIN")
	return cfg, nil
}

// sendAllowlist parses -send-allowed-chats. A configured but empty list is an
// error, so a mistake cannot silently allow every chat.
func sendAllowlist(fs *flag.FlagSet, raw string, cfg serveConfig) ([]string, error) {
	_, configured := os.LookupEnv("WHATSAPP_MCP_SEND_ALLOWED_CHATS")
	fs.Visit(func(f *flag.Flag) { configured = configured || f.Name == "send-allowed-chats" })
	if !configured {
		return nil, nil
	}
	chats, err := mcpsrv.ParseChatAllowlist(raw)
	switch {
	case err != nil:
		return nil, err
	case len(chats) == 0:
		return nil, errors.New("must contain at least one chat")
	case cfg.readOnly:
		return nil, errors.New("cannot be combined with read-only mode, which already refuses all sending")
	case cfg.transferAddr != "":
		return nil, errors.New("cannot be combined with -transfer-addr: the transfer listener is not restricted to the allowlist")
	}
	return chats, nil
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
