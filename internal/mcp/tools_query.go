package mcp

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"go.mau.fi/whatsmeow/types"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/sealjay/mcp-whatsapp/internal/client"
	"github.com/sealjay/mcp-whatsapp/internal/store"
)

// registerQueryTools wires read-only query tools: list_chats, get_chat,
// list_messages, get_message_context, search_contacts, get_status,
// is_on_whatsapp.
func (s *Server) registerQueryTools() {
	s.registerSearchContacts()
	s.registerListMessages()
	s.registerListChats()
	s.registerGetChat()
	s.registerGetMessageContext()
	s.registerIsOnWhatsApp()
	s.registerGetStatus()
	s.registerPairingStatus()
}

// -- search_contacts --------------------------------------------------------

type searchContactsArgs struct {
	Query string `json:"query"`
}

func (s *Server) registerSearchContacts() {
	tool := mcp.NewTool("search_contacts",
		mcp.WithDescription(offlineSafePrefix+"Search the cached WhatsApp contact list by case-insensitive substring of name or phone number. Read-only; no side effects. Use is_on_whatsapp to verify whether an unknown phone number is registered. Returns a JSON array of contact objects (each with JID, push name, full name, and phone)."),
		mcp.WithString("query", mcp.Required(), mcp.Description("case-insensitive substring to match against name or phone")),
		mcp.WithReadOnlyHintAnnotation(true),
		mcp.WithDestructiveHintAnnotation(false),
		mcp.WithIdempotentHintAnnotation(true),
		mcp.WithOpenWorldHintAnnotation(false),
	)
	s.mcp.AddTool(tool, mcp.NewTypedToolHandler(func(ctx context.Context, _ mcp.CallToolRequest, a searchContactsArgs) (*mcp.CallToolResult, error) {
		var allowed []string
		if s.allow != nil {
			allowed = s.allow.List(ctx)
		}
		contacts, err := s.client.Store().SearchContactsIn(ctx, a.Query, allowed)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		if s.allow != nil {
			kept := contacts[:0]
			for _, c := range contacts {
				if s.allow.Allows(ctx, c.JID) {
					kept = append(kept, c)
				}
			}
			contacts = kept
		}
		return resultJSON(contacts)
	}))
}

// -- list_messages ----------------------------------------------------------

type listMessagesArgs struct {
	After             string `json:"after,omitempty"`
	Before            string `json:"before,omitempty"`
	SenderPhoneNumber string `json:"sender_phone_number,omitempty"`
	ChatJID           string `json:"chat_jid,omitempty"`
	Query             string `json:"query,omitempty"`
	Limit             int    `json:"limit,omitempty"`
	Page              int    `json:"page,omitempty"`
	Cursor            string `json:"cursor,omitempty"`
	IncludeContext    *bool  `json:"include_context,omitempty"`
	ContextBefore     int    `json:"context_before,omitempty"`
	ContextAfter      int    `json:"context_after,omitempty"`
	Backfill          bool   `json:"backfill,omitempty"`
}

func (s *Server) registerListMessages() {
	tool := mcp.NewTool("list_messages",
		mcp.WithDescription("Search and page through cached WhatsApp messages, optionally filtering by chat, sender, time range, and substring; can include surrounding context messages. Normally offline and side-effect-free; opting into backfill sends a bounded history request to your own phone and stores any asynchronously delivered messages, including in read-only mode. Use get_message_context to expand around a single known message ID, or request_sync for manual history requests. Returns a human-readable formatted text block listing matching messages and, when more results remain, a `next_cursor` line; edited messages show an `[edited]` marker and messages deleted for everyone keep their text behind a `[deleted <time> UTC]` marker. Each line reports `read_state`: `read_by_me` for confirmed incoming reads, `read_by_other` for at least one recipient reading an outgoing message or `unknown` without evidence; replies include available quotes. Continue stable walks with that `next_cursor` passed back as `cursor`, because the legacy `page` offset can repeat or miss messages when new messages arrive between calls."),
		mcp.WithBoolean("backfill", mcp.Description("opt in to a bounded asynchronous history request for one unfiltered first page; default false")),
		mcp.WithString("after", mcp.Description("ISO-8601 UTC lower bound on message timestamp (exclusive)")),
		mcp.WithString("before", mcp.Description("ISO-8601 UTC upper bound on message timestamp (exclusive)")),
		mcp.WithString("sender_phone_number", mcp.Description("filter to messages sent by this phone or JID ("+jidDesc+")")),
		mcp.WithString("chat_jid", mcp.Description("filter to messages in this chat ("+jidDesc+")")),
		mcp.WithString("query", mcp.Description("case-insensitive substring to match within message body (text, or the caption of an image, video or document; edited messages match their latest text; messages deleted for everyone still match)")),
		mcp.WithNumber("limit", mcp.DefaultNumber(20), mcp.Description("max messages to return (default 20, capped at 100 server-side)")),
		mcp.WithNumber("page", mcp.DefaultNumber(0), mcp.Description("zero-based page index for offset pagination (default 0); offsets shift as new messages arrive, so prefer `cursor` for stable walks")),
		mcp.WithString("cursor", mcp.Description("opaque `next_cursor` value from a previous response; resumes strictly after that position (timestamp key + message ID tie-break) and takes precedence over `page`; edits and deletions keep it valid because rows are never removed from the cache")),
		mcp.WithBoolean("include_context", mcp.DefaultBool(true), mcp.Description("if true, attach a few surrounding messages to each match (defaults to true)")),
		mcp.WithNumber("context_before", mcp.DefaultNumber(1), mcp.Description("messages to include before each match (default 1, capped at 20 server-side)")),
		mcp.WithNumber("context_after", mcp.DefaultNumber(1), mcp.Description("messages to include after each match (default 1, capped at 20 server-side)")),
		mcp.WithReadOnlyHintAnnotation(false),
		mcp.WithDestructiveHintAnnotation(false),
		mcp.WithIdempotentHintAnnotation(false),
		mcp.WithOpenWorldHintAnnotation(true),
	)
	s.mcp.AddTool(tool, mcp.NewTypedToolHandler(func(ctx context.Context, _ mcp.CallToolRequest, a listMessagesArgs) (*mcp.CallToolResult, error) {
		// Clamp parameters to server-side upper bounds.
		limit := a.Limit
		if limit <= 0 {
			limit = 20
		}
		if limit > 100 {
			limit = 100
		}
		ctxBefore := a.ContextBefore
		if ctxBefore > 20 {
			ctxBefore = 20
		}
		ctxAfter := a.ContextAfter
		if ctxAfter > 20 {
			ctxAfter = 20
		}
		params := store.ListMessagesParams{
			SenderPhone:    a.SenderPhoneNumber,
			ChatJID:        a.ChatJID,
			Query:          a.Query,
			Limit:          limit,
			Page:           a.Page,
			Cursor:         a.Cursor,
			IncludeContext: a.IncludeContext == nil || *a.IncludeContext,
			ContextBefore:  ctxBefore,
			ContextAfter:   ctxAfter,
		}
		if s.allow != nil {
			if a.ChatJID == "" {
				params.ChatJIDs = s.allow.List(ctx)
			} else {
				jid, err := canonicalChatJID(a.ChatJID)
				if err != nil {
					return mcp.NewToolResultError(errChatNotAllowed.Error()), nil
				}
				params.ChatJIDs = s.allow.allowedForms(ctx, jid)
				if len(params.ChatJIDs) == 0 {
					return mcp.NewToolResultError(errChatNotAllowed.Error()), nil
				}
				a.ChatJID = jid
				params.ChatJID = ""
			}
		}
		if a.After != "" {
			t, err := parseTimestamp(a.After)
			if err != nil {
				return mcp.NewToolResultError(fmt.Sprintf("invalid 'after': %v", err)), nil
			}
			params.After = t
		}
		if a.Before != "" {
			t, err := parseTimestamp(a.Before)
			if err != nil {
				return mcp.NewToolResultError(fmt.Sprintf("invalid 'before': %v", err)), nil
			}
			params.Before = t
		}
		msgs, next, err := s.client.Store().ListMessagesPage(ctx, params)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		format := s.client.Store().FormatMessagesList
		if s.allow != nil {
			for i := range msgs {
				s.hideOutsideQuote(ctx, &msgs[i])
			}
			format = s.client.Store().FormatScopedMessagesList
		}
		out := format(ctx, msgs, true)
		if next != "" {
			out += "next_cursor: " + next + "\n"
		}
		if a.Backfill {
			matches := msgs
			if params.IncludeContext {
				params.IncludeContext = false
				var countErr error
				matches, _, countErr = s.client.Store().ListMessagesPage(ctx, params)
				if countErr != nil {
					return mcp.NewToolResultText(out + "backfill: not requested (could not count cached messages)\n"), nil
				}
			}
			out += s.autoBackfill(ctx, a, limit, matches)
		}
		return mcp.NewToolResultText(out), nil
	}))
}

// -- list_chats -------------------------------------------------------------

type listChatsArgs struct {
	Query              string `json:"query,omitempty"`
	Limit              int    `json:"limit,omitempty"`
	Page               int    `json:"page,omitempty"`
	IncludeLastMessage *bool  `json:"include_last_message,omitempty"`
	SortBy             string `json:"sort_by,omitempty"`
}

func (s *Server) registerListChats() {
	tool := mcp.NewTool("list_chats",
		mcp.WithDescription(offlineSafePrefix+"List cached WhatsApp chats (1:1 and group), optionally filtered by name substring and sorted by recency or alphabetic name. Read-only; no side effects. Use get_chat for a single chat by JID, list_groups for groups only. Returns a JSON array of chat objects (each with JID, name, last-message metadata when requested)."),
		mcp.WithString("query", mcp.Description("case-insensitive substring to match against chat name")),
		mcp.WithNumber("limit", mcp.DefaultNumber(20), mcp.Description("max chats to return (default 20)")),
		mcp.WithNumber("page", mcp.DefaultNumber(0), mcp.Description("zero-based page index for paging through results (default 0)")),
		mcp.WithBoolean("include_last_message", mcp.DefaultBool(true), mcp.Description("if true, include each chat's most recent message in the result (defaults to true)")),
		mcp.WithString("sort_by", mcp.DefaultString("last_active"), mcp.Enum("last_active", "name"), mcp.Description("sort order: `last_active` (most-recent first, default) or `name` (alphabetic)")),
		mcp.WithReadOnlyHintAnnotation(true),
		mcp.WithDestructiveHintAnnotation(false),
		mcp.WithIdempotentHintAnnotation(true),
		mcp.WithOpenWorldHintAnnotation(false),
	)
	s.mcp.AddTool(tool, mcp.NewTypedToolHandler(func(ctx context.Context, _ mcp.CallToolRequest, a listChatsArgs) (*mcp.CallToolResult, error) {
		sortBy := a.SortBy
		if sortBy == "" {
			sortBy = "last_active"
		}
		include := a.IncludeLastMessage == nil || *a.IncludeLastMessage
		var only []string
		if s.allow != nil {
			only = s.allow.List(ctx)
		}
		chats, err := s.client.Store().ListChatsIn(ctx, only, a.Query, a.Limit, a.Page, include, sortBy)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		return resultJSON(chats)
	}))
}

// -- get_chat ---------------------------------------------------------------

type getChatArgs struct {
	ChatJID            string `json:"chat_jid"`
	IncludeLastMessage *bool  `json:"include_last_message,omitempty"`
}

func (s *Server) registerGetChat() {
	tool := mcp.NewTool("get_chat",
		mcp.WithDescription(offlineSafePrefix+"Fetch metadata for a single cached chat by JID. Read-only; no side effects. Use list_chats to discover chat JIDs, or get_group_info for live group metadata. Returns a JSON object describing the chat (JID, name, last-message metadata when requested), or the JSON literal `null` when the chat is not in the cache."),
		mcp.WithString("chat_jid", mcp.Required(), mcp.Description(jidDesc)),
		mcp.WithBoolean("include_last_message", mcp.DefaultBool(true), mcp.Description("if true, include the chat's most recent message in the result (defaults to true)")),
		mcp.WithReadOnlyHintAnnotation(true),
		mcp.WithDestructiveHintAnnotation(false),
		mcp.WithIdempotentHintAnnotation(true),
		mcp.WithOpenWorldHintAnnotation(false),
	)
	s.mcp.AddTool(tool, mcp.NewTypedToolHandler(func(ctx context.Context, _ mcp.CallToolRequest, a getChatArgs) (*mcp.CallToolResult, error) {
		include := a.IncludeLastMessage == nil || *a.IncludeLastMessage
		forms := []string{a.ChatJID}
		if s.allow != nil {
			jid, err := canonicalChatJID(a.ChatJID)
			if err != nil {
				return mcp.NewToolResultError(errChatNotAllowed.Error()), nil
			}
			forms = s.allow.allowedForms(ctx, jid)
		}
		for _, jid := range forms {
			chat, err := s.client.Store().GetChat(ctx, jid, include)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			if chat != nil {
				return resultJSON(chat)
			}
		}
		return mcp.NewToolResultText("null"), nil
	}))
}

// -- get_message_context ----------------------------------------------------

type getMessageContextArgs struct {
	MessageID string `json:"message_id"`
	Before    int    `json:"before,omitempty"`
	After     int    `json:"after,omitempty"`
}

func (s *Server) registerGetMessageContext() {
	tool := mcp.NewTool("get_message_context",
		mcp.WithDescription(offlineSafePrefix+"Fetch a specific cached message and the surrounding messages in its chat, plus the message it replies to. Read-only; no side effects. Use list_messages to search across chats, or with chat_jid when the ID is cached in more than one conversation, which this tool reports as an error. Returns a JSON object with the target message and arrays of messages before and after it; each message includes `read_state` (`read_by_me`, `read_by_other` or `unknown` as in list_messages), `edited: true` when edited, `revoked: true` with `revoked_at` when deleted for everyone (their text and media are kept), and, for a reply, `quoted_message_id`, `quoted_chat_jid`, `quoted_sender_jid` and `quoted_text` as the reply carried them, with the cached original as `quoted_message` when it can be verified in the same conversation, or `quoted_message_missing: true` when the original is unavailable."),
		mcp.WithString("message_id", mcp.Required(), mcp.Description("WhatsApp message ID of the target message (use the `[ID: …]` value from list_messages)")),
		mcp.WithNumber("before", mcp.DefaultNumber(5), mcp.Description("messages to fetch before the target (default 5; non-positive values fall back to the default)")),
		mcp.WithNumber("after", mcp.DefaultNumber(5), mcp.Description("messages to fetch after the target (default 5; non-positive values fall back to the default)")),
		mcp.WithReadOnlyHintAnnotation(true),
		mcp.WithDestructiveHintAnnotation(false),
		mcp.WithIdempotentHintAnnotation(true),
		mcp.WithOpenWorldHintAnnotation(false),
	)
	s.mcp.AddTool(tool, mcp.NewTypedToolHandler(func(ctx context.Context, _ mcp.CallToolRequest, a getMessageContextArgs) (*mcp.CallToolResult, error) {
		before, after := a.Before, a.After
		if before <= 0 {
			before = 5
		}
		if after <= 0 {
			after = 5
		}
		var allowed []string
		if s.allow != nil {
			allowed = s.allow.List(ctx)
		}
		ctxResult, err := s.client.Store().GetMessageContextIn(ctx, a.MessageID, before, after, allowed)
		if s.allow != nil && (err != nil || !s.allow.Allows(ctx, ctxResult.Message.ChatJID)) {
			// Uniform answer: never reveal whether the ID exists in another chat.
			return mcp.NewToolResultError(fmt.Sprintf("message with ID %s not found in the allowed chats", a.MessageID)), nil
		}
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		if s.allow != nil {
			s.hideOutsideQuote(ctx, &ctxResult.Message)
			for i := range ctxResult.Before {
				s.hideOutsideQuote(ctx, &ctxResult.Before[i])
			}
			for i := range ctxResult.After {
				s.hideOutsideQuote(ctx, &ctxResult.After[i])
			}
			if ctxResult.QuotedMessage != nil {
				s.hideOutsideQuote(ctx, ctxResult.QuotedMessage)
			}
		}
		return resultJSON(ctxResult)
	}))
}

// -- is_on_whatsapp ---------------------------------------------------------

type isOnWhatsAppArgs struct {
	Phones []string `json:"phones"`
}

func (s *Server) registerIsOnWhatsApp() {
	tool := mcp.NewTool("is_on_whatsapp",
		mcp.WithDescription("Query WhatsApp servers to check which of the supplied phone numbers are registered on WhatsApp; the queried users are not notified. Read-only with no chat side effects. Use before send_message when you only have a phone number and need to confirm the contact exists. Returns a JSON object keyed by input phone, each value `{is_in: bool, jid: string, verified_name?: string}` (or similar)."),
		mcp.WithArray("phones", mcp.Required(), mcp.Items(map[string]any{"type": "string"}), mcp.Description("phone numbers to check; digits only with no `+` prefix, spaces, or punctuation (e.g. `447700900000`); must be non-empty")),
		mcp.WithReadOnlyHintAnnotation(true),
		mcp.WithDestructiveHintAnnotation(false),
		mcp.WithIdempotentHintAnnotation(true),
		mcp.WithOpenWorldHintAnnotation(true),
	)
	s.mcp.AddTool(tool, mcp.NewTypedToolHandler(func(ctx context.Context, req mcp.CallToolRequest, a isOnWhatsAppArgs) (*mcp.CallToolResult, error) {
		if len(a.Phones) == 0 {
			return mcp.NewToolResultError("phones must not be empty"), nil
		}
		ctx = withRateLimitOverride(ctx, req)
		m, err := s.client.IsOnWhatsApp(ctx, a.Phones)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		return resultJSON(m)
	}))
}

// -- get_status -------------------------------------------------------------

func (s *Server) registerGetStatus() {
	tool := mcp.NewTool("get_status",
		mcp.WithDescription("Report the WhatsApp connection state and its transition time, paired account, and read-only mode. Read-only with no side effects; use when other tools fail with auth or connection errors. Returns `{connected, paired, connection_state, connection_state_since, read_only, own_jid?, own_phone?, hint?}`; `hint` gives the pairing UI when unpaired. In allowed-chats mode, account identifiers and pairing hints are omitted."),
		mcp.WithReadOnlyHintAnnotation(true),
		mcp.WithDestructiveHintAnnotation(false),
		mcp.WithIdempotentHintAnnotation(true),
		mcp.WithOpenWorldHintAnnotation(false),
	)
	s.mcp.AddTool(tool, func(_ context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		status := map[string]any{
			"connected": s.client.IsConnected(),
			"read_only": s.readOnly,
		}
		connection := s.client.ConnectionStatus()
		status["connection_state"] = connection.State
		status["connection_state_since"] = connection.Since
		if wa := s.client.WA(); wa != nil && wa.Store != nil && wa.Store.ID != nil {
			if s.allow == nil {
				status["own_jid"] = wa.Store.ID.String()
				status["own_phone"] = wa.Store.ID.User
			}
			status["paired"] = true
		} else {
			status["paired"] = false
			if s.allow == nil {
				status["hint"] = "Not paired. Open /pair on this server in a browser to scan QR (default: http://127.0.0.1:8765/pair)."
			}
		}
		return resultJSON(status)
	})
}

// -- pairing_status ---------------------------------------------------------

// registerPairingStatus exposes the live device-pairing state as a structured
// "setup_state" envelope. Where get_status is human-oriented, this returns a
// machine-stable shape keyed by `state` so a polling supervisor (e.g. the Den
// daemon) can surface the WhatsApp linking QR to its own clients.
//
// The bound client is consulted only once the cache reports a paired device,
// keeping the awaiting_qr / error envelopes free of any whatsmeow dependency.
func (s *Server) registerPairingStatus() {
	tool := mcp.NewTool("pairing_status",
		mcp.WithDescription("Report the WhatsApp device-pairing state as a structured `setup_state` envelope for programmatic supervisors that surface the linking QR to their own clients (e.g. a polling daemon). Read-only; treat the QR as a secret and use get_status for diagnostics without a QR. Returns a JSON object `{type:\"setup_state\", state, …}` where `state` is `ready` (paired and connected; adds own_jid/own_phone), `awaiting_qr` (unpaired; adds qr_payload when a pairing code is cached, or expired=true when the last pairing session expired and a new one starts once /pair is opened or a pairing code is requested), or `error` (cache unavailable or paired but disconnected; check get_status before retrying)."),
		mcp.WithReadOnlyHintAnnotation(true),
		mcp.WithDestructiveHintAnnotation(false),
		mcp.WithIdempotentHintAnnotation(true),
		mcp.WithOpenWorldHintAnnotation(false),
	)
	s.mcp.AddTool(tool, func(_ context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		var ownJID, ownPhone string
		ready := false
		// Short-circuits before touching s.client unless we are paired, so a
		// nil cache or unpaired state never dereferences the WhatsApp client.
		paired := s.cache != nil && s.cache.Paired()
		if paired && s.client != nil && s.client.IsConnected() {
			if wa := s.client.WA(); wa != nil && wa.Store != nil && wa.Store.ID != nil {
				ownJID = wa.Store.ID.String()
				ownPhone = wa.Store.ID.User
				ready = true
			}
		}

		resp := map[string]any{"type": "setup_state"}
		switch {
		case ready:
			resp["state"] = "ready"
			resp["own_jid"] = ownJID
			resp["own_phone"] = ownPhone
		case s.cache == nil:
			resp["state"] = "error"
			resp["detail"] = "pairing cache unavailable"
		case paired:
			resp["state"] = "error"
			resp["detail"] = "Already paired but not ready. Check get_status and wait for reconnection; do not pair again."
		case s.cache.QR() != "":
			resp["state"] = "awaiting_qr"
			resp["qr_payload"] = s.cache.QR()
			resp["detail"] = "Scan with WhatsApp → Linked devices"
		case s.cache.Expired():
			resp["state"] = "awaiting_qr"
			resp["expired"] = true
			resp["detail"] = "Pairing session expired; open /pair or request a pairing code to start a new one"
		default:
			resp["state"] = "awaiting_qr"
			resp["detail"] = "Generating pairing code…"
		}
		return resultJSON(resp)
	})
}

// autoBackfill serialises the daemon-wide cooldown, including in-flight sends.
func (s *Server) autoBackfill(ctx context.Context, a listMessagesArgs, limit int, matches []store.Message) string {
	if a.ChatJID == "" || a.After != "" || a.Before != "" || a.SenderPhoneNumber != "" || a.Query != "" || a.Cursor != "" || a.Page != 0 {
		return "backfill: not requested (requires one chat and an unfiltered first page)\n"
	}
	jid, err := types.ParseJID(a.ChatJID)
	if err != nil || jid.User == "" || jid.String() != a.ChatJID || (jid.Server != types.DefaultUserServer && jid.Server != types.HiddenUserServer && jid.Server != types.GroupServer) || jid.Device != 0 || jid.RawAgent != 0 || jid.Integrator != 0 || len(jid.User) > 32 || strings.Trim(jid.User, "0123456789-") != "" || (jid.Server != types.GroupServer && strings.Contains(jid.User, "-")) {
		return "backfill: not requested (invalid chat JID)\n"
	}
	if len(matches) >= limit {
		return "backfill: not needed (page is full)\n"
	}
	if len(matches) == 0 {
		return "backfill: not requested (no cached anchor)\n"
	}
	target := a.ChatJID
	if s.allow != nil {
		target = matches[0].ChatJID
		for _, m := range matches[1:] {
			if m.ChatJID != target {
				return "backfill: not requested (cached messages use both chat addresses)\n"
			}
		}
		if !slices.Contains(s.allow.allowedForms(ctx, a.ChatJID), target) {
			return "backfill: not requested (chat not allowed)\n"
		}
	}
	// ponytail: one daemon-wide cooldown; use per-chat reservations if throughput matters.
	s.backfillMu.Lock()
	if s.backfillInFlight || time.Now().Before(s.backfillUntil) {
		s.backfillMu.Unlock()
		return "backfill: cooldown active; history may still be pending\n"
	}
	// Reserve through preflight and send so concurrent callers cannot duplicate it.
	s.backfillInFlight = true
	s.backfillMu.Unlock()
	count := min(50, limit-len(matches))
	send := s.backfillSend
	if send == nil {
		send = s.client.BackfillHistory
	}
	outcome, err := send(ctx, target, count)
	s.backfillMu.Lock()
	s.backfillInFlight = false
	if outcome == client.HistorySyncAttempted {
		s.backfillUntil = time.Now().Add(time.Minute)
	}
	s.backfillMu.Unlock()
	if err != nil {
		if outcome == client.HistorySyncAttempted {
			return "backfill: send outcome unknown; history may still be pending\n"
		}
		return "backfill: not requested (" + err.Error() + ")\n"
	}
	return fmt.Sprintf("backfill: requested up to %d older messages; delivery is pending, re-query shortly\n", count)
}

func (s *Server) hideOutsideQuote(ctx context.Context, m *store.Message) {
	if m.QuotedMessageID != "" && (m.QuotedChatJID == "" || !s.allow.Allows(ctx, m.QuotedChatJID)) {
		m.QuotedMessageID, m.QuotedChatJID, m.QuotedSenderJID, m.QuotedText = "", "", "", ""
	}
}
