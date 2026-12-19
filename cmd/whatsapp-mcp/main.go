// Command whatsapp-mcp is a single-binary WhatsApp bridge that runs as an
// HTTP MCP daemon (default 127.0.0.1:8765). Subcommands:
//
//	login  — one-shot interactive QR pairing (writes session to store/whatsapp.db)
//	serve  — long-running HTTP daemon: serves MCP at /mcp and pairing UI at /pair
//	transfer — optional HTTPS-facing media transfer adapter
//	smoke  — non-interactive boot-check used by CI (no network, no listener)
package main

import (
	"flag"
	"fmt"
	"os"
	"strings"

	mcpsrv "github.com/sealjay/mcp-whatsapp/internal/mcp"
	"github.com/sealjay/mcp-whatsapp/internal/security"
)

// Version is overridden at build time via -ldflags "-X main.Version=...".
var Version = "dev"

const usage = `whatsapp-mcp: WhatsApp bridge over MCP

Usage:
  whatsapp-mcp <command> [flags]
  whatsapp-mcp -version

Commands:
  login   Pair this device with your WhatsApp account via QR code (terminal)
  serve   Run the always-on HTTP MCP daemon (tracks events + serves MCP on 127.0.0.1:8765)
  transfer  Run the optional transfer adapter behind an HTTPS reverse proxy
  smoke   Non-interactive boot check (CI): opens store + builds MCP server without connecting
  healthcheck  Probe local daemon readiness (for container health checks)
  help    Show this help

Global flags (before the command):
  -store DIR   Directory holding messages.db and whatsapp.db (default: ./store)
  -debug       Show full JIDs, names and message bodies in logs (default: redacted)
  -version     Print version and exit

Serve-specific flags (after 'serve'):
  -addr host:port   HTTP bind address (default: 127.0.0.1:8765, env WHATSAPP_MCP_ADDR)
  -allow-remote     Allow binding to a non-loopback address (dangerous)
  -archive-media   Comma-separated image,audio,video,document types (default: off)
  -transfer-addr    Enable the private transfer listener on a literal loopback address
Pairing flag (after 'login' or 'serve'; only affects a new pairing):
  -full-history     Ask the phone for a full history sync (env WHATSAPP_MCP_FULL_HISTORY)
  -read-only        Exclude WhatsApp mutation tools (env WHATSAPP_MCP_READ_ONLY)
  -enable-labels    Enable WhatsApp Business label sync and tools (env WHATSAPP_MCP_LABELS)
  -send-allowed-file   Like -send-allowed-chats, from a JSON file re-read on every
                    send (env WHATSAPP_MCP_SEND_ALLOWED_FILE)
  -send-allowed-chats  Restrict sending to these chats; reading stays unrestricted
                    (env WHATSAPP_MCP_SEND_ALLOWED_CHATS)
  -allowed-chats    Restrict all tools to these chats: comma-separated phone numbers,
                    JIDs, LIDs or group JIDs (env WHATSAPP_MCP_ALLOWED_CHATS)
  -recover-chats    Ask the phone to resend unavailable messages in these chats
                    (env WHATSAPP_MCP_RECOVER_CHATS; not with -read-only)
`

func main() {
	mcpsrv.Version = strings.TrimPrefix(Version, "v")

	// Handle -version / --version before subcommand dispatch so it works
	// regardless of the command that follows (or if none is given).
	for _, a := range os.Args[1:] {
		if a == "-version" || a == "--version" {
			fmt.Printf("whatsapp-mcp %s\n", Version)
			os.Exit(0)
		}
		// Stop scanning at the first non-flag token: that's the subcommand,
		// and a later `-version` belongs to the subcommand's FlagSet.
		if len(a) == 0 || a[0] != '-' {
			break
		}
	}

	var (
		storeDir string
		debug    bool
	)
	fs := flag.NewFlagSet("whatsapp-mcp", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	fs.StringVar(&storeDir, "store", "./store", "directory holding messages.db and whatsapp.db")
	fs.BoolVar(&debug, "debug", false, "show full JIDs, names and message bodies in logs (default: redacted)")
	fs.Usage = func() { fmt.Fprint(os.Stderr, usage) }

	if err := fs.Parse(os.Args[1:]); err != nil {
		os.Exit(2)
	}
	args := fs.Args()
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}

	if os.Getenv("WHATSAPP_MCP_DEBUG") == "1" {
		debug = true
	}
	redactor := &security.Redactor{Debug: debug}

	cmd, rest := args[0], args[1:]
	var code int
	switch cmd {
	case "login":
		code = runLogin(storeDir, redactor, rest)
	case "serve":
		code = runServe(storeDir, redactor, rest)
	case "transfer":
		code = runTransfer(rest)
	case "smoke":
		code = runSmoke(storeDir, redactor, rest)
	case "healthcheck":
		code = runHealthcheck(rest)
	case "help", "-h", "--help":
		fmt.Fprint(os.Stdout, usage)
		code = 0
	default:
		fmt.Fprintf(os.Stderr, "unknown command: %s\n\n%s", cmd, usage)
		code = 2
	}
	os.Exit(code)
}
