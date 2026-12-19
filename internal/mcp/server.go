// Package mcp wires mark3labs/mcp-go to the internal/client and internal/store
// packages, exposing the WhatsApp bridge over MCP Streamable HTTP.
package mcp

import (
	"context"
	"net/http"
	"strings"

	"github.com/mark3labs/mcp-go/server"

	"github.com/sealjay/mcp-whatsapp/internal/client"
)

// pairingCache is the minimal pairing-state surface pairing_status needs.
// *daemon.PairCache satisfies it. The smoke command and tests pass nil, in
// which case pairing_status reports an "error" envelope.
type pairingCache interface {
	Paired() bool
	QR() string
	Expired() bool
}

// Server holds the MCP server, its bound WhatsApp client, and an optional
// pairing cache (used only by pairing_status).
type Server struct {
	client        *client.Client
	mcp           *server.MCPServer
	cache         pairingCache
	readOnly      bool
	labelsEnabled bool
	backfillSend  func(context.Context, string, int) (client.HistorySyncOutcome, error)
	// allow restricts every tool and resource to these chats; nil = all chats.
	allow *chatAllowlist
	// sendAllow, when set, limits mutating tools to these chats.
	sendAllow *chatAllowlist
}

// Options configures NewServerWithOptions.
type Options struct {
	// ReadOnly excludes tools that can mutate the WhatsApp account.
	ReadOnly bool
	// LabelsEnabled registers the WhatsApp Business label tools.
	LabelsEnabled bool
	// AllowedChats, when non-empty, restricts every tool and resource to these
	// chats (canonical JIDs from ParseChatAllowlist) and removes account-wide
	// tools. Empty means no restriction.
	AllowedChats []string
	// SendAllowedChats, when non-empty, restricts mutating tools to these chats
	// and leaves reading unrestricted.
	SendAllowedChats []string
	// SendAllowedFile, when set, adds the chats of a JSON access file to the
	// send allowlist. It is read on every check, so edits apply at once.
	SendAllowedFile string
}

// NewServer constructs an MCP server with all tools registered against the
// provided WhatsApp client. cache may be nil (smoke/tests); pairing_status is
// the only tool that consults it.
// Version is reported as serverInfo.version. cmd/whatsapp-mcp sets it from its
// -ldflags build version so the two cannot drift.
var Version = "dev"

func NewServer(c *client.Client, cache pairingCache, labelsEnabled bool) *Server {
	return NewServerWithOptions(c, cache, Options{LabelsEnabled: labelsEnabled})
}

// NewReadOnlyServer excludes tools that can mutate the WhatsApp account.
func NewReadOnlyServer(c *client.Client, cache pairingCache, labelsEnabled bool) *Server {
	return NewServerWithOptions(c, cache, Options{ReadOnly: true, LabelsEnabled: labelsEnabled})
}

// NewServerWithOptions constructs an MCP server with the given modes.
func NewServerWithOptions(c *client.Client, cache pairingCache, o Options) *Server {
	var instructions []string
	if o.ReadOnly && len(o.AllowedChats) == 0 {
		instructions = append(instructions, "This server is in read-only mode: tools cannot send messages or mutate the WhatsApp account. Downloads and history requests can still retrieve data and write the local cache. An explicit media download may ask your own phone to re-upload an expired attachment; it never notifies the sender or chat. Pairing remains an operator action through /pair.")
	}
	if o.ReadOnly && len(o.AllowedChats) > 0 {
		instructions = append(instructions, "This server is in read-only mode: WhatsApp mutation tools are disabled.")
	}
	if len(o.AllowedChats) > 0 {
		instructions = append(instructions, "This server is restricted to an allowlist of chats chosen by its operator: list and search tools return only those chats, tools that target any other chat are refused, and account-wide tools (blocklist, privacy, status message, presence, creating or joining groups, labels) are unavailable. Use list_chats to see which chats are available.")
	}
	if len(o.SendAllowedChats) > 0 || o.SendAllowedFile != "" {
		instructions = append(instructions, "Sending is restricted to an allowlist chosen by the operator: tools that change anything are refused unless they target a listed chat, and account-wide changes are unavailable. Reading is not restricted by this list.")
	}
	s := &Server{client: c, cache: cache, readOnly: o.ReadOnly, labelsEnabled: o.LabelsEnabled}
	if len(o.AllowedChats) > 0 {
		s.allow = &chatAllowlist{entries: append([]string(nil), o.AllowedChats...)}
		if c != nil && c.Store() != nil {
			s.allow.resolver = c.Store()
		}
	}
	if len(o.SendAllowedChats) > 0 || o.SendAllowedFile != "" {
		s.sendAllow = &chatAllowlist{entries: append([]string(nil), o.SendAllowedChats...), file: o.SendAllowedFile}
		if c != nil && c.Store() != nil {
			s.sendAllow.resolver = c.Store()
		}
	}
	s.mcp = server.NewMCPServer(
		"whatsapp",
		Version,
		server.WithToolCapabilities(true),
		server.WithInstructions(strings.Join(instructions, "\n\n")),
	)
	s.registerTools()
	s.registerResources()
	return s
}

// MCP returns the underlying mcp-go server (tests only).
func (s *Server) MCP() *server.MCPServer { return s.mcp }

// AttachHTTP mounts the MCP Streamable HTTP handler on mux at /mcp. The
// actual listener lifecycle is owned by the caller (internal/daemon).
func (s *Server) AttachHTTP(mux *http.ServeMux) {
	// Stateless: nothing here is session-scoped (the pairing cache is process-wide
	// device state), so legacy clients get no Mcp-Session-Id either.
	mux.Handle("/mcp", s.HTTPHandler())
}

func (s *Server) HTTPHandler() http.Handler {
	return server.NewStreamableHTTPServer(s.mcp, server.WithStateLess(true))
}
