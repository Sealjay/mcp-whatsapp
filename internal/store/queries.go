package store

import (
	"encoding/json"

	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"
)

// listMessageColumns is the projection shared by ListMessages,
// GetMessageContext and queryContextWindow.
var listMessageColumns = "messages.timestamp, messages.sender, chats.name, messages.content, messages.is_from_me, chats.jid, messages.id, messages.media_type, messages.edited_at IS NOT NULL, messages.revoked_at, " +
	"messages.quoted_message_id, messages.quoted_chat_jid, messages.quoted_sender_jid, messages.quoted_text" + `, EXISTS (
 SELECT 1 FROM deleted_for_me AS d WHERE d.message_id = messages.quoted_message_id AND (
  ` + deletedChatMatch + ` OR (` + strings.ReplaceAll(deletedChatMatch, "messages.chat_jid", "COALESCE(messages.quoted_chat_jid, '')") + `)
 )
)` + ", " + readEvidenceChats

// ListMessagesParams holds the filters accepted by ListMessages and
// ListMessagesPage. Zero values mean "unset" except for Limit, which defaults
// to 20 when <= 0. Page is the legacy offset; Cursor (the opaque value from a
// previous ListMessagesPage) takes precedence over it when set.
type ListMessagesParams struct {
	After       time.Time
	Before      time.Time
	SenderPhone string
	ChatJID     string
	// ChatJIDs, when non-nil, restricts results to these chats (an allowlist).
	// An empty non-nil slice matches nothing.
	ChatJIDs       []string
	Query          string
	Limit          int
	Page           int
	Cursor         string
	IncludeContext bool
	ContextBefore  int
	ContextAfter   int
}

// ListMessages returns messages matching the given filters, optionally expanded
// with surrounding context messages when IncludeContext is true. It discards
// the continuation cursor; use ListMessagesPage to paginate.
func (s *Store) ListMessages(ctx context.Context, params ListMessagesParams) ([]Message, error) {
	msgs, _, err := s.ListMessagesPage(ctx, params)
	return msgs, err
}

// ListMessagesPage is ListMessages plus the opaque cursor for the next page
// ("" once the results are exhausted). The cursor names a position in the
// ordering (normalised timestamp key + message ID), not an offset, so messages
// arriving between requests cannot make a walk repeat or skip rows. It stays
// valid across edits and deletions: an edit keeps a message's ID and timestamp,
// and a deletion never removes the row from the cache.
func (s *Store) ListMessagesPage(ctx context.Context, params ListMessagesParams) ([]Message, string, error) {
	limit := params.Limit
	if limit <= 0 {
		limit = 20
	}
	page := params.Page
	if page < 0 {
		page = 0
	}

	var (
		whereClauses = []string{visibleMessage}
		args         []any
	)

	if !params.After.IsZero() {
		whereClauses = append(whereClauses, listMessageTimeKey+" > ?")
		args = append(args, utcTimestampText(params.After)[:29])
	}
	if !params.Before.IsZero() {
		whereClauses = append(whereClauses, listMessageTimeKey+" < ?")
		args = append(args, utcTimestampText(params.Before)[:29])
	}
	if params.SenderPhone != "" {
		whereClauses = append(whereClauses, "messages.sender = ?")
		args = append(args, params.SenderPhone)
	}
	if params.ChatJID != "" {
		whereClauses = append(whereClauses, "messages.chat_jid = ?")
		args = append(args, params.ChatJID)
	}
	if params.ChatJIDs != nil {
		clause, inArgs := inClause("messages.chat_jid", params.ChatJIDs)
		whereClauses = append(whereClauses, clause)
		args = append(args, inArgs...)
	}
	if params.Query != "" {
		whereClauses = append(whereClauses, "LOWER(messages.content) LIKE LOWER(?)")
		args = append(args, "%"+params.Query+"%")
	}
	if params.Cursor != "" {
		ts, id, chatJID, err := decodeCursor(params.Cursor)
		if err != nil {
			return nil, "", err
		}
		// Keyset predicate mirroring the ORDER BY below: resume strictly after
		// the cursor position, with message ID and chat JID breaking timestamp ties.
		whereClauses = append(whereClauses,
			"("+listMessageTimeKey+" < ? OR ("+listMessageTimeKey+" = ? AND "+
				"(messages.id < ? OR (messages.id = ? AND messages.chat_jid < ?))))")
		args = append(args, utcTimestampText(ts)[:29], utcTimestampText(ts)[:29], id, id, chatJID)
	}

	var b strings.Builder
	b.WriteString("SELECT " + listMessageColumns + " FROM messages")
	b.WriteString(" JOIN chats ON messages.chat_jid = chats.jid")
	if len(whereClauses) > 0 {
		b.WriteString(" WHERE ")
		b.WriteString(strings.Join(whereClauses, " AND "))
	}
	// Order on the normalised timestamp key with the message ID as a
	// deterministic tie-breaker; fetch one extra row to detect a next page.
	b.WriteString(" ORDER BY " + listMessageTimeKey + " DESC, messages.id DESC, messages.chat_jid DESC")
	b.WriteString(" LIMIT ?")
	args = append(args, limit+1)
	if params.Cursor == "" {
		b.WriteString(" OFFSET ?")
		args = append(args, page*limit)
	}

	rows, err := s.db.QueryContext(ctx, b.String(), args...)
	if err != nil {
		return nil, "", fmt.Errorf("list messages: %w", err)
	}
	defer rows.Close()

	var result []Message
	for rows.Next() {
		m, err := scanListMessageRow(rows)
		if err != nil {
			return nil, "", err
		}
		result = append(result, m)
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	rows.Close()
	// One row beyond the limit was fetched: it means another page exists. The
	// cursor points at the last message actually returned, so the next call
	// resumes exactly after it even if rows were inserted meanwhile.
	var next string
	if len(result) > limit {
		result = result[:limit]
		next = encodeCursor(result[len(result)-1])
	}

	if !params.IncludeContext || len(result) == 0 {
		return result, next, s.enrichPage(ctx, result, params.ChatJIDs)
	}
	before := params.ContextBefore
	if before <= 0 {
		before = 1
	}
	after := params.ContextAfter
	if after <= 0 {
		after = 1
	}

	windows, err := s.contextWindows(ctx, result, before, after)
	if err != nil {
		return nil, "", err
	}
	var expanded []Message
	for _, w := range windows {
		expanded = append(expanded, w.Before...)
		expanded = append(expanded, w.Message)
		expanded = append(expanded, w.After...)
	}
	return expanded, next, s.enrichPage(ctx, expanded, params.ChatJIDs)
}

func listChatsSQL(where string, includeLastMessage bool, sortBy string) string {
	orderCol := "last_message_time DESC"
	if sortBy == "name" {
		orderCol = "name"
	}

	var b strings.Builder
	if !includeLastMessage {
		b.WriteString(chatSelectSQL("chats", false))
		b.WriteString(where)
		b.WriteString(" ORDER BY chats." + orderCol + ", chats.jid")
		b.WriteString(" LIMIT ? OFFSET ?")
		return b.String()
	}

	// Paginate and filter chats before joining latest_msg so the correlated
	// latest-message lookup runs only for the returned page rather than every
	// matching chat in the store.
	b.WriteString("WITH page_chats AS (SELECT jid, name, last_message_time FROM chats")
	b.WriteString(where)
	b.WriteString(" ORDER BY " + orderCol + ", jid")
	b.WriteString(" LIMIT ? OFFSET ?) ")
	b.WriteString(chatSelectFromSQL("page_chats c", "c", true))
	b.WriteString(" ORDER BY c." + orderCol + ", c.jid")
	return b.String()
}

// inClause builds "<col> IN (?, …)" for jids; an empty list yields a
// clause that matches nothing.
func inClause(col string, jids []string) (string, []any) {
	if len(jids) == 0 {
		return "0", nil
	}
	args := make([]any, len(jids))
	for i, j := range jids {
		args[i] = j
	}
	return col + " IN (" + strings.TrimSuffix(strings.Repeat("?,", len(jids)), ",") + ")", args
}

// ListChats returns chats matching query. sortBy is "last_active" (default) or "name".
func (s *Store) ListChats(ctx context.Context, query string, limit, page int, includeLastMessage bool, sortBy string) ([]Chat, error) {
	return s.ListChatsIn(ctx, nil, query, limit, page, includeLastMessage, sortBy)
}

// ListChatsIn is ListChats restricted to the chats in jids when jids is
// non-nil (an empty non-nil slice matches nothing).
func (s *Store) ListChatsIn(ctx context.Context, jids []string, query string, limit, page int, includeLastMessage bool, sortBy string) ([]Chat, error) {
	if limit <= 0 {
		limit = 20
	}
	if page < 0 {
		page = 0
	}

	var (
		args  []any
		where []string
	)
	if query != "" {
		where = append(where, "(LOWER(chats.name) LIKE LOWER(?) OR chats.jid LIKE ?)")
		args = append(args, "%"+query+"%", "%"+query+"%")
	}
	if jids != nil {
		clause, inArgs := inClause("chats.jid", jids)
		where = append(where, clause)
		args = append(args, inArgs...)
	}
	filter := ""
	if len(where) > 0 {
		filter = " WHERE " + strings.Join(where, " AND ")
	}
	args = append(args, limit, page*limit)

	rows, err := s.db.QueryContext(ctx, listChatsSQL(filter, includeLastMessage, sortBy), args...)
	if err != nil {
		return nil, fmt.Errorf("list chats: %w", err)
	}
	defer rows.Close()

	var result []Chat
	for rows.Next() {
		c, err := scanChatRow(rows)
		if err != nil {
			return nil, err
		}
		c.PhoneNumber = s.ResolveJIDToPhone(c.JID)
		result = append(result, c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	for i := range result {
		if err := s.fillChatState(ctx, &result[i], includeLastMessage, jids); err != nil {
			return nil, err
		}
	}
	return result, nil
}

func (s *Store) permittedForms(ctx context.Context, chat string, allowed []string) []string {
	forms := s.knownForms(ctx, chat)
	if allowed != nil {
		forms = slices.DeleteFunc(forms, func(jid string) bool { return !slices.Contains(allowed, jid) })
	}
	return forms
}

// fillChatState uses the same permitted addresses for the preview and the
// latest incoming message. A reply can arrive under a different address.
func (s *Store) fillChatState(ctx context.Context, c *Chat, preview bool, allowed []string) error {
	forms := s.permittedForms(ctx, c.JID, allowed)
	clause, args := inClause("chat_jid", forms)
	latest := clause + ` AND ` + visibleMessage + ` ORDER BY timestamp DESC, id DESC, chat_jid DESC LIMIT 1`
	// The paginated projection already includes the exact-address preview.
	if preview && len(forms) > 1 {
		row := s.db.QueryRowContext(ctx, `SELECT chat_jid, NULL, NULL, content, sender, is_from_me, edited_at IS NOT NULL, revoked_at FROM messages WHERE `+latest, args...)
		last, err := scanChatRow(row)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		c.LastEdited, c.LastRevokedAt = last.LastEdited, last.LastRevokedAt
		c.LastMessage, c.LastSender, c.LastIsFromMe = last.LastMessage, last.LastSender, last.LastIsFromMe
	}
	var id string
	var revoked bool
	err := s.db.QueryRowContext(ctx, `SELECT id, revoked_at IS NOT NULL FROM messages WHERE is_from_me=0 AND `+latest, args...).Scan(&id, &revoked)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil || revoked {
		return err
	}
	_, c.LastIncomingReactedByMe, err = s.reactionSummary(ctx, forms, id)
	return err
}

// GetChat returns a single chat by JID. Returns (nil, nil) when not found.
func (s *Store) GetChat(ctx context.Context, jid string, includeLastMessage bool) (*Chat, error) {
	return s.GetChatIn(ctx, nil, jid, includeLastMessage)
}

// GetChatIn restricts the chat and its preview to the permitted JIDs, as in ListChatsIn.
func (s *Store) GetChatIn(ctx context.Context, allowed []string, jid string, includeLastMessage bool) (*Chat, error) {
	if allowed != nil && !slices.Contains(allowed, jid) {
		return nil, nil
	}
	var b strings.Builder
	b.WriteString(chatSelectSQL("c", includeLastMessage))
	b.WriteString(" WHERE c.jid = ?")

	row := s.db.QueryRowContext(ctx, b.String(), jid)
	c, err := scanChatRow(row)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, fmt.Errorf("get chat: %w", err)
	}
	c.PhoneNumber = s.ResolveJIDToPhone(c.JID)
	if err := s.fillChatState(ctx, &c, includeLastMessage, allowed); err != nil {
		return nil, err
	}
	return &c, nil
}

// SearchContacts does a LIKE search over chats (excluding groups) and the
// synced whatsmeow_contacts address book, and returns up to 50 contacts
// ordered by name, jid. Address-book names win over chat names, which for
// 1:1 chats are often just the bare phone number.
func (s *Store) SearchContacts(ctx context.Context, query string) ([]Contact, error) {
	return s.SearchContactsIn(ctx, query, nil)
}

func (s *Store) SearchContactsIn(ctx context.Context, query string, jids []string) ([]Contact, error) {
	pattern := "%" + query + "%"
	filter := ""
	args := []any{pattern, pattern}
	if jids != nil {
		clause, values := inClause("jid", jids)
		filter = " AND " + clause
		args = append(args, values...)
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT DISTINCT jid, name
		FROM chats
		WHERE (LOWER(name) LIKE LOWER(?) OR LOWER(jid) LIKE LOWER(?))
		  AND jid NOT LIKE '%@g.us'
		  AND jid NOT LIKE '%@lid'`+filter+`
		ORDER BY name, jid
		LIMIT 50`, args...)
	if err != nil {
		return nil, fmt.Errorf("search contacts: %w", err)
	}
	defer rows.Close()

	var result []Contact
	for rows.Next() {
		var jid string
		var name sql.NullString
		if err := rows.Scan(&jid, &name); err != nil {
			return nil, err
		}
		result = append(result, Contact{
			PhoneNumber: jidUser(jid),
			Name:        name.String,
			JID:         jid,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// Merge in address-book matches (issue #21: saved names live in
	// whatsmeow_contacts, not chats).
	names := s.searchContactNames(pattern, jids)
	seen := make(map[string]bool, len(result))
	for i, c := range result {
		seen[c.JID] = true
		if n := names[c.JID]; n != "" {
			result[i].Name = n
		}
	}
	for jid, name := range names {
		if seen[jid] {
			continue
		}
		result = append(result, Contact{PhoneNumber: jidUser(jid), Name: name, JID: jid})
	}
	sort.Slice(result, func(i, j int) bool {
		if result[i].Name != result[j].Name {
			return result[i].Name < result[j].Name
		}
		return result[i].JID < result[j].JID
	})
	if len(result) > 50 {
		result = result[:50]
	}
	return result, nil
}

// GetMessageContext returns the target message together with before/after
// windows from the same chat. For a reply it also returns the quoted message
// when it is cached, or reports it missing. Message IDs are unique per chat,
// not globally, so an ID cached in more than one conversation is an error
// rather than an arbitrary pick.
func (s *Store) GetMessageContext(ctx context.Context, messageID string, before, after int) (*MessageContext, error) {
	return s.GetMessageContextIn(ctx, messageID, before, after, nil)
}

func (s *Store) GetMessageContextIn(ctx context.Context, messageID string, before, after int, jids []string) (*MessageContext, error) {
	filter := ""
	args := []any{messageID}
	if jids != nil {
		clause, values := inClause("chat_jid", jids)
		filter = " AND " + clause
		args = append(args, values...)
	}
	rows, err := s.db.QueryContext(ctx, "SELECT chat_jid FROM messages WHERE id = ? AND "+visibleMessage+filter+" ORDER BY chat_jid", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var chats []string
	for rows.Next() {
		var chat string
		if err := rows.Scan(&chat); err != nil {
			return nil, err
		}
		chats = append(chats, chat)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(chats) == 0 {
		return nil, fmt.Errorf("message with ID %s not found", messageID)
	}
	canonical := s.ResolveLIDToJID(chats[0])
	selected := chats[0]
	for _, chat := range chats {
		if s.ResolveLIDToJID(chat) != canonical {
			return nil, fmt.Errorf("message ID %s is ambiguous across chats; use list_messages with chat_jid", messageID)
		}
		if chat == canonical {
			selected = chat
		}
	}
	row := s.db.QueryRowContext(ctx, "SELECT "+listMessageColumns+`
		FROM messages JOIN chats ON messages.chat_jid = chats.jid
		WHERE messages.id = ? AND messages.chat_jid = ? AND `+visibleMessage, messageID, selected)
	target, err := scanListMessageRow(row)
	if err != nil {
		return nil, fmt.Errorf("get message context: %w", err)
	}
	one := []Message{target}
	if err := s.enrichPage(ctx, one, jids); err != nil {
		return nil, err
	}
	target = one[0]
	result, err := s.messageContext(ctx, target, before, after, jids)
	if err != nil || target.QuotedMessageID == "" || target.QuotedChatJID == "" {
		return result, err
	}
	result.QuotedMessageMissing = true
	// The quoted chat arrives in message metadata. Anchor cached reads to
	// the reply's observed chat after checking their verified identities.
	if s.ResolveLIDToJID(target.QuotedChatJID) != s.ResolveLIDToJID(target.ChatJID) {
		return result, nil
	}
	result.QuotedMessage, err = s.quotedMessage(ctx, target.QuotedMessageID, target.ChatJID, jids)
	result.QuotedMessageMissing = result.QuotedMessage == nil
	return result, err
}

func (s *Store) messageContext(ctx context.Context, target Message, before, after int, allowed []string) (*MessageContext, error) {
	windows, err := s.contextWindows(ctx, []Message{target}, before, after)
	if err != nil {
		return nil, err
	}
	w := &windows[0]
	if err := s.enrichPage(ctx, w.Before, allowed); err != nil {
		return nil, err
	}
	return w, s.enrichPage(ctx, w.After, allowed)
}

// messageInChat returns the cached message with the exact key (messageID,
// chatJID), or nil when there is none.
func (s *Store) messageInChat(ctx context.Context, messageID, chatJID string, allowed []string) (*Message, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT `+listMessageColumns+`
		FROM messages
		JOIN chats ON messages.chat_jid = chats.jid
		WHERE messages.id = ? AND messages.chat_jid = ? AND `+visibleMessage, messageID, chatJID)
	m, err := scanListMessageRow(row)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get message: %w", err)
	}
	one := []Message{m}
	if err := s.enrichPage(ctx, one, allowed); err != nil {
		return nil, err
	}
	m = one[0]
	return &m, nil
}

// quotedMessage looks up the cached message a reply quotes, by message ID in
// the quoted chat or one of its aliases (see chatAliases). Returns nil when
// the message is not cached.
func (s *Store) quotedMessage(ctx context.Context, messageID, chatJID string, allowed []string) (*Message, error) {
	for _, chat := range append([]string{chatJID}, s.chatAliases(ctx, chatJID)...) {
		if allowed != nil && !slices.Contains(allowed, chat) {
			continue
		}
		m, err := s.messageInChat(ctx, messageID, chat, allowed)
		if err != nil || m != nil {
			return m, err
		}
	}
	return nil, nil
}

// chatAliases returns the other JIDs a direct chat may be cached under: its
// phone-number JID for a LID and its LID for a phone-number JID, as the
// PN/LID map stands now rather than when a message was stored. A message can
// sit under either, depending on which was known when it arrived. Groups and
// unmapped chats have none.
// contextWindows looks up bounded neighbours by index for the whole page.
// The correlated LIMIT selects only the nearest rows, not every message in a chat.
// Index by page position (not ID) so overlapping contexts preserve duplicates.
func (s *Store) contextWindows(ctx context.Context, ms []Message, before, after int) ([]MessageContext, error) {
	windows := make([]MessageContext, len(ms))
	anchors := make([][2]string, len(ms))
	for i, m := range ms {
		windows[i].Message = m
		anchors[i] = [2]string{m.ChatJID, utcTimestampText(m.Timestamp)}
	}
	data, err := json.Marshal(anchors)
	if err != nil {
		return nil, err
	}
	for _, side := range []struct {
		op, order string
		limit     int
	}{{"<", "DESC", before}, {">", "ASC", after}} {
		if side.limit == 0 {
			continue
		}
		q := fmt.Sprintf(`SELECT `+listMessageColumns+`, p.key FROM json_each(?) p
 CROSS JOIN json_each((SELECT json_group_array(rowid) FROM (
    SELECT rowid FROM messages WHERE chat_jid=json_extract(p.value,'$[0]') AND timestamp %s json_extract(p.value,'$[1]') AND `+visibleMessage+`
    ORDER BY timestamp %s, id %s LIMIT ?))) n
 CROSS JOIN messages ON messages.rowid=n.value JOIN chats ON chats.jid=messages.chat_jid
 ORDER BY p.key,n.key`, side.op, side.order, side.order)
		rows, err := s.db.QueryContext(ctx, q, string(data), side.limit)
		if err != nil {
			return nil, fmt.Errorf("context windows: %w", err)
		}
		for rows.Next() {
			var i int
			m, err := scanListMessageRow(rows, &i)
			if err != nil {
				rows.Close()
				return nil, err
			}
			w := &windows[i]
			if side.op == "<" {
				w.Before = append(w.Before, m)
			} else {
				w.After = append(w.After, m)
			}
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return windows, nil
}

// scanListMessageRow scans the projection used by list_messages,
// get_message_context and the context window queries.
func scanListMessageRow(row interface {
	Scan(dest ...any) error
}, extra ...any) (Message, error) {
	var (
		ts           time.Time
		sender       string
		chatName     sql.NullString
		content      sql.NullString
		isFromMe     bool
		chatJID      string
		id           string
		mediaType    sql.NullString
		edited       bool
		revokedAt    sql.NullTime
		quotedID     sql.NullString
		quotedChat   sql.NullString
		quotedSender sql.NullString
		quotedText   sql.NullString
		quotedHidden bool
		readEvidence string
	)
	if err := row.Scan(append([]any{&ts, &sender, &chatName, &content, &isFromMe, &chatJID, &id, &mediaType, &edited, &revokedAt,
		&quotedID, &quotedChat, &quotedSender, &quotedText, &quotedHidden, &readEvidence}, extra...)...); err != nil {
		return Message{}, err
	}
	if quotedHidden {
		quotedID, quotedChat, quotedSender, quotedText = sql.NullString{}, sql.NullString{}, sql.NullString{}, sql.NullString{}
	}
	m := Message{
		ID:              id,
		ChatJID:         chatJID,
		Sender:          sender,
		Content:         content.String,
		Timestamp:       ts,
		IsFromMe:        isFromMe,
		MediaType:       mediaType.String,
		ChatName:        chatName.String,
		Edited:          edited,
		QuotedMessageID: quotedID.String,
		QuotedChatJID:   quotedChat.String,
		QuotedSenderJID: quotedSender.String,
		QuotedText:      quotedText.String,
	}
	setRevoked(&m, revokedAt)
	m.IsGroup = strings.HasSuffix(m.ChatJID, "@g.us")
	m.readEvidence = readEvidence
	return m, nil
}

// chatSelectSQL returns the shared 8-column chat projection (jid, name,
// last_message_time, plus the latest message's content/sender/is_from_me and
// edit/revoke markers when includeLastMessage) used by both ListChats and
// GetChat. The latest message is the newest one not deleted for me; the chat's
// last_message_time (and so the last_active ordering) is left as it was. alias
// qualifies the chat column references; pass "chats" for an unaliased FROM
// clause (ListChats) or a short alias like "c" when the caller appends its
// own WHERE clause on that alias (GetChat).
func chatSelectSQL(alias string, includeLastMessage bool) string {
	from := "chats"
	if alias != "chats" {
		from = "chats " + alias
	}
	return chatSelectFromSQL(from, alias, includeLastMessage)
}

func chatSelectFromSQL(from, alias string, includeLastMessage bool) string {
	if !includeLastMessage {
		return fmt.Sprintf(`SELECT
		%s.jid,
		%s.name,
		%s.last_message_time,
		NULL,
		NULL,
		NULL,
		0,
		NULL
	FROM %s`, alias, alias, alias, from)
	}
	return fmt.Sprintf(`SELECT
		%s.jid,
		%s.name,
		%s.last_message_time,
		latest_msg.content,
		latest_msg.sender,
		latest_msg.is_from_me,
		latest_msg.edited_at IS NOT NULL,
		latest_msg.revoked_at
	FROM %s
		LEFT JOIN messages AS latest_msg ON %s.jid = latest_msg.chat_jid
		AND latest_msg.rowid = (
			SELECT rowid FROM messages
			WHERE chat_jid = %s.jid AND `+visibleMessage+`
			ORDER BY timestamp DESC, id DESC LIMIT 1
		)`, alias, alias, alias, from, alias, alias)
}

// scanChatRow scans the 8-column projection used by ListChats and GetChat.
func scanChatRow(row interface {
	Scan(dest ...any) error
}) (Chat, error) {
	var (
		jid          string
		name         sql.NullString
		lastTime     sql.NullTime
		lastMessage  sql.NullString
		lastSender   sql.NullString
		lastIsFromMe sql.NullBool
		lastEdited   bool
		lastRevoked  sql.NullTime
	)
	if err := row.Scan(&jid, &name, &lastTime, &lastMessage, &lastSender, &lastIsFromMe, &lastEdited, &lastRevoked); err != nil {
		return Chat{}, err
	}
	c := Chat{
		JID:          jid,
		Name:         name.String,
		LastSender:   lastSender.String,
		LastIsFromMe: lastIsFromMe.Bool,
	}
	var revokedAt *time.Time
	if lastRevoked.Valid {
		at := lastRevoked.Time.UTC()
		revokedAt = &at
	}
	c.LastMessage, c.LastEdited, c.LastRevokedAt = lastMessage.String, lastEdited, revokedAt
	if lastTime.Valid {
		c.LastMessageTime = lastTime.Time
	}
	c.IsGroup = strings.HasSuffix(c.JID, "@g.us")
	return c, nil
}

// setRevoked records a deletion for everyone read from messages.revoked_at.
func setRevoked(m *Message, revokedAt sql.NullTime) {
	if revokedAt.Valid {
		at := revokedAt.Time.UTC()
		m.Revoked, m.RevokedAt = true, &at
	}
}

// listMessageTimeKey normalises a stored timestamp into a fixed-width UTC
// nanosecond key. Canonical rows already carry nine fractional digits; legacy
// bare rows receive zero fractional digits through strftime.
const listMessageTimeKey = "CASE WHEN length(messages.timestamp) >= 29 AND substr(messages.timestamp, 20, 1) = '.' THEN substr(messages.timestamp, 1, 29) ELSE strftime('%Y-%m-%d %H:%M:%S.000000000', messages.timestamp) END"

// encodeCursor returns an opaque continuation cursor for the last message
// returned on a page: its timestamp plus the message ID as the deterministic
// tie-breaker. A cursor names a position, not an offset, so messages arriving
// between pages cannot shift it.
func encodeCursor(m Message) string {
	payload := m.Timestamp.UTC().Format(time.RFC3339Nano) + "\x00" + m.ID + "\x00" + m.ChatJID
	return base64.RawURLEncoding.EncodeToString([]byte(payload))
}

// decodeCursor reverses encodeCursor. Malformed cursors are rejected with an
// "invalid cursor" error instead of silently falling back to offsets.
func decodeCursor(cursor string) (time.Time, string, string, error) {
	raw, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		return time.Time{}, "", "", fmt.Errorf("invalid cursor: %w", err)
	}
	parts := strings.SplitN(string(raw), "\x00", 3)
	if len(parts) != 3 || parts[1] == "" || parts[2] == "" {
		return time.Time{}, "", "", errors.New("invalid cursor: expected timestamp, message id and chat jid")
	}
	ts, err := time.Parse(time.RFC3339Nano, parts[0])
	if err != nil {
		return time.Time{}, "", "", fmt.Errorf("invalid cursor: %w", err)
	}
	return ts, parts[1], parts[2], nil
}
