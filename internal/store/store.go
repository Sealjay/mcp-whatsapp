// Package store owns the SQLite-backed message/chat cache and the mapping layer
// to whatsmeow's own SQLite database. The schema is kept byte-compatible with
// the historical layout so existing store/messages.db files keep working.
package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

// ChmodBestEffort tightens a path's permissions but tolerates filesystems that
// do not support chmod. Network mounts such as Azure Files / CIFS SMB return
// EPERM/ENOTSUP/EINVAL from chmod(2) — on those mounts access is governed by
// the mount options (uid/gid/file_mode), not POSIX mode bits, so a rejected
// chmod is not a security regression. A local filesystem never returns these
// errors for a file the process owns, so genuine permission tightening on
// local disk is preserved. Missing files are likewise tolerated.
func ChmodBestEffort(path string, mode os.FileMode) error {
	err := os.Chmod(path, mode)
	if err == nil || os.IsNotExist(err) {
		return nil
	}
	if errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.ENOTSUP) || errors.Is(err, syscall.EINVAL) {
		return nil
	}
	return err
}

// Message mirrors the on-wire shape used by downstream consumers.
type Message struct {
	Event       *CalendarEvent `json:"-"`
	ID          string         `json:"id"`
	ChatJID     string         `json:"chat_jid"`
	Sender      string         `json:"sender"`                 // bare phone/user part
	SenderPhone string         `json:"sender_phone,omitempty"` // full phone if resolvable
	Content     string         `json:"content"`
	Timestamp   time.Time      `json:"timestamp"`
	IsFromMe    bool           `json:"is_from_me"`
	ReadState   string         `json:"read_state"`
	IsGroup     bool           `json:"is_group"`
	MediaType   string         `json:"media_type,omitempty"`
	Filename    string         `json:"filename,omitempty"`
	URL         string         `json:"url,omitempty"`
	// DirectPath is the CDN path (starting with `/`, including the signed
	// `?ccb=&oh=&oe=&_nc_sid=` auth query) captured verbatim from the
	// WhatsApp media protobuf at receive/send time. When present, the
	// download path uses it directly; when absent (legacy row written by
	// an older daemon build), Download falls back to parsing URL.
	DirectPath     string `json:"direct_path,omitempty"`
	ArchivePrivate bool   `json:"-"` // observed view-once, disappearing or already revoked media
	ChatName       string `json:"chat_name,omitempty"`
	PhoneNumber    string `json:"phone_number,omitempty"`
	// Edited and Revoked report that the sender edited the message or
	// deleted it for everyone (see ApplyEdit and ApplyRevoke).
	Edited  bool `json:"edited,omitempty"`
	Revoked bool `json:"revoked,omitempty"`
	// RevokedAt is when the message was deleted for everyone (nil if it was not).
	RevokedAt *time.Time `json:"revoked_at,omitempty"`
	// The Quoted fields describe the message this one replies to, as the
	// reply carried it: the quoted message ID, the chat it lives in (the
	// reply's own chat unless WhatsApp named another), the quoted sender's
	// JID and a bounded copy of the quoted text. They are empty for a
	// message that is not a reply.
	QuotedMessageID string            `json:"quoted_message_id,omitempty"`
	QuotedChatJID   string            `json:"quoted_chat_jid,omitempty"`
	QuotedSenderJID string            `json:"quoted_sender_jid,omitempty"`
	QuotedText      string            `json:"quoted_text,omitempty"`
	Reactions       []ReactionSummary `json:"reactions,omitempty"`
}

// Chat is a cached WhatsApp chat.
type Chat struct {
	JID                     string    `json:"jid"`
	Name                    string    `json:"name"`
	LastMessageTime         time.Time `json:"last_message_time"`
	LastMessage             string    `json:"last_message,omitempty"`
	LastSender              string    `json:"last_sender,omitempty"`
	LastIsFromMe            bool      `json:"last_is_from_me"`
	LastIncomingReactedByMe bool      `json:"last_incoming_reacted_by_me"`
	PhoneNumber             string    `json:"phone_number,omitempty"`
	IsGroup                 bool      `json:"is_group"`
}

type ReactionSummary struct {
	Emoji string `json:"emoji"`
	Count int    `json:"count"`
	ByMe  bool   `json:"by_me,omitempty"`
}

// Contact is a directory entry derived from chat history.
type Contact struct {
	PhoneNumber string `json:"phone_number"`
	Name        string `json:"name,omitempty"`
	JID         string `json:"jid"`
}

// MessageContext wraps a target message with surrounding context. When the
// target is a reply, QuotedMessage is the cached message it quotes, or
// QuotedMessageMissing is set when that message is not in the cache.
type MessageContext struct {
	Message              Message   `json:"message"`
	Before               []Message `json:"before,omitempty"`
	After                []Message `json:"after,omitempty"`
	QuotedMessage        *Message  `json:"quoted_message,omitempty"`
	QuotedMessageMissing bool      `json:"quoted_message_missing,omitempty"`
}

// Store handles the message cache and read-only access to whatsmeow's DB.
type Store struct {
	db            *sql.DB
	sendLedger    *sql.DB
	sendLedgerKey func() ([32]byte, error)
	whatsmeowDB   *sql.DB
	dir           string
	// ponytail: serialize message writes, deletion markers and archive publication per store.
	messageWriteMu sync.Mutex
}

// Open creates (if necessary) the store directory and opens both databases.
// Dir is the directory holding messages.db and whatsapp.db. The directory is
// created/tightened to 0700 and each .db file ends up at 0600 to keep session
// material and cached message contents off other local users' radar.
func Open(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create store dir: %w", err)
	}
	if err := ChmodBestEffort(dir, 0o700); err != nil {
		return nil, fmt.Errorf("chmod store dir: %w", err)
	}
	msgPath := filepath.Join(dir, "messages.db")
	waPath := filepath.Join(dir, "whatsapp.db")

	s := &Store{dir: dir}
	db := s.openMessages("file:" + msgPath + "?_foreign_keys=on&_journal_mode=WAL&_busy_timeout=5000")
	if err := migrateSchema(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate schema: %w", err)
	}
	// Tighten messages.db after schema has been applied (the file exists
	// by then). IsNotExist-tolerate in case a future sqlite driver version
	// defers file creation.
	if err := ChmodBestEffort(msgPath, 0o600); err != nil {
		db.Close()
		return nil, fmt.Errorf("chmod messages.db: %w", err)
	}
	sendLedger, err := sql.Open("sqlite3", "file:"+msgPath+"?_foreign_keys=on&_journal_mode=WAL&_busy_timeout=5000&_synchronous=FULL")
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("open send ledger: %w", err)
	}
	sendLedger.SetMaxOpenConns(1)

	// whatsapp.db may not yet exist on first run; open lazily in read-only mode.
	waDB, err := sql.Open("sqlite3", "file:"+waPath+"?mode=ro")
	if err != nil {
		// Non-fatal: LID resolution falls through to identity.
		waDB = nil
	}
	// If whatsapp.db already exists (from a previous login), tighten it.
	if err := ChmodBestEffort(waPath, 0o600); err != nil {
		sendLedger.Close()
		db.Close()
		return nil, fmt.Errorf("chmod whatsapp.db: %w", err)
	}

	s.sendLedger = sendLedger
	s.sendLedgerKey = sync.OnceValues(func() ([32]byte, error) { return boundSendLedgerKey(dir, sendLedger) })
	s.db, s.whatsmeowDB = db, waDB
	return s, nil
}

// DB returns the underlying message database handle (tests only).
func (s *Store) DB() *sql.DB { return s.db }

// Dir returns the directory backing the store.
func (s *Store) Dir() string { return s.dir }

// Close releases all database connections.
func (s *Store) Close() error {
	if s.whatsmeowDB != nil {
		_ = s.whatsmeowDB.Close()
	}
	if s.sendLedger != nil {
		_ = s.sendLedger.Close()
	}
	if s.db != nil {
		return s.db.Close()
	}
	return nil
}

// StoreChat upserts a chat row. The name is replaced, but last_message_time
// only moves forward: history syncs and request_sync backfills deliver older
// batches after newer live messages, and must not make an active chat look
// stale to list_chats. Stored timestamps share utcTimestampText's fixed-width
// UTC format (migrateSchema normalises older rows), so text order is time
// order.
func (s *Store) StoreChat(jid, name string, lastMessageTime time.Time) error {
	_, err := s.db.Exec(`
		INSERT INTO chats (jid, name, last_message_time) VALUES (?1, ?2, ?3)
		ON CONFLICT(jid) DO UPDATE SET
			name = excluded.name,
			last_message_time = max(coalesce(chats.last_message_time, ''), excluded.last_message_time)
		WHERE chats.name IS NOT excluded.name
			OR coalesce(chats.last_message_time, '') < excluded.last_message_time`,
		jid, name, utcTimestampText(lastMessageTime),
	)
	return err
}

// StoreMessage inserts or updates a message row. Messages with no content and
// no media type are dropped to avoid polluting the cache with signal-only
// events (typing, receipts, key exchange, etc.). A message that is delivered
// again (history sync, request_sync) keeps what edits and revokes did to it:
// an edited row keeps its edited content and a revoked row is left as is.
// Quote fields are never erased by a delivery without them, and a delivery
// quoting a different message does not replace or mix with the stored quote
// (see quoteColumnUpdate).
func (s *Store) StoreMessage(ctx context.Context, m Message, mediaKey, fileSHA256, fileEncSHA256 []byte, fileLength uint64) error {
	if m.Content == "" && m.MediaType == "" {
		return nil
	}
	var eventJSON any
	if m.Event != nil {
		payload, err := json.Marshal(m.Event)
		if err != nil {
			return fmt.Errorf("marshal event: %w", err)
		}
		eventJSON = string(payload)
	}
	m.Timestamp = m.Timestamp.UTC()
	// Bind quote aliases at ?19 and ?20 for quoteColumnUpdate.
	var quotedChatAliases [2]sql.NullString
	if m.QuotedChatJID != "" {
		for i, alias := range s.chatAliases(ctx, m.QuotedChatJID) {
			if i < len(quotedChatAliases) {
				quotedChatAliases[i] = sql.NullString{String: alias, Valid: true}
			}
		}
	}
	s.messageWriteMu.Lock()
	defer s.messageWriteMu.Unlock()
	markerChats, err := s.deletedForMeMarkerChats(ctx, m.ID, m.ChatJID)
	if err != nil {
		return err
	}
	args := []any{
		m.ID, m.ChatJID, m.Sender, m.Content, utcTimestampText(m.Timestamp), m.IsFromMe,
		m.MediaType, m.Filename, m.URL, m.DirectPath, mediaKey, fileSHA256, fileEncSHA256, fileLength,
		nullIfEmpty(m.QuotedMessageID), nullIfEmpty(m.QuotedChatJID), nullIfEmpty(m.QuotedSenderJID), nullIfEmpty(m.QuotedText),
		quotedChatAliases[0], quotedChatAliases[1], m.ArchivePrivate, m.ID, eventJSON,
	}
	for _, chat := range markerChats {
		args = append(args, chat)
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO messages
		(id, chat_jid, sender, content, timestamp, is_from_me, media_type, filename, url, direct_path, media_key, file_sha256, file_enc_sha256, file_length,
		 quoted_message_id, quoted_chat_jid, quoted_sender_jid, quoted_text, archive_private, event_json, deleted_for_me_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?21, ?23,
		 (SELECT MIN(deleted_at) FROM deleted_for_me WHERE message_id = ?22 AND chat_jid IN (?`+strings.Repeat(", ?", len(markerChats)-1)+`)))
		ON CONFLICT (id, chat_jid) DO UPDATE SET
			sender = excluded.sender,
			content = CASE WHEN messages.edited_at IS NULL THEN excluded.content ELSE messages.content END,
			event_json = CASE WHEN messages.edited_at IS NULL THEN COALESCE(excluded.event_json, messages.event_json) ELSE messages.event_json END,
			timestamp = excluded.timestamp,
			is_from_me = excluded.is_from_me,
			media_type = excluded.media_type,
			filename = excluded.filename,
			url = excluded.url,
			direct_path = excluded.direct_path,
			media_key = excluded.media_key,
			file_sha256 = excluded.file_sha256,
			file_enc_sha256 = excluded.file_enc_sha256,
			file_length = excluded.file_length,
			`+quoteColumnUpdate("quoted_message_id")+`,
			`+quoteColumnUpdate("quoted_chat_jid")+`,
			`+quoteColumnUpdate("quoted_sender_jid")+`,
			`+quoteColumnUpdate("quoted_text")+`,
			archive_private = MAX(messages.archive_private, excluded.archive_private),
			deleted_for_me_at = COALESCE(messages.deleted_for_me_at, excluded.deleted_for_me_at)
		WHERE messages.revoked_at IS NULL`,
		args...,
	)
	return err
}

// quoteColumnUpdate returns the upsert assignment for one quote column. The
// four columns move together, keyed on the stored quote: a row with no quote
// takes the incoming one; a delivery quoting the same message (same ID, and
// the same conversation where both chats are known) only fills fields still
// missing, as a sent reply is cached without the quoted text that its
// history copy carries; anything else leaves the stored quote untouched, so
// fields from two quotes are never mixed. A delivery without a quote never
// erases one. ?19 and ?20 are the incoming quoted chat's PN/LID aliases.
func quoteColumnUpdate(col string) string {
	return col + ` = CASE
				WHEN messages.quoted_message_id IS NULL THEN excluded.` + col + `
				WHEN messages.quoted_message_id = excluded.quoted_message_id
					AND (messages.quoted_chat_jid IS NULL OR excluded.quoted_chat_jid IS NULL
						OR messages.quoted_chat_jid IN (excluded.quoted_chat_jid, ?19, ?20))
					THEN COALESCE(messages.` + col + `, excluded.` + col + `)
				ELSE messages.` + col + `
			END`
}

// nullIfEmpty binds an empty string as SQL NULL.
func nullIfEmpty(s string) sql.NullString {
	return sql.NullString{String: s, Valid: s != ""}
}

// StoreMediaInfo updates the media columns of an existing message row.
func (s *Store) StoreMediaInfo(id, chatJID, url, directPath string, mediaKey, fileSHA256, fileEncSHA256 []byte, fileLength uint64) error {
	s.messageWriteMu.Lock()
	defer s.messageWriteMu.Unlock()
	_, err := s.db.Exec(
		"UPDATE messages SET url = ?, direct_path = ?, media_key = ?, file_sha256 = ?, file_enc_sha256 = ?, file_length = ? WHERE id = ? AND chat_jid = ?",
		url, directPath, mediaKey, fileSHA256, fileEncSHA256, fileLength, id, chatJID,
	)
	return err
}

// GetMediaInfo fetches the persisted media fields for a message. direct_path
// is the CDN path captured from the WhatsApp media protobuf at receive time,
// including the signed `?ccb=&oh=&oe=&_nc_sid=` auth query. It may be empty
// for legacy rows written before this column existed — callers that need
// to fetch bytes should fall back to parsing url in that case. A message
// deleted for me returns ErrDeletedForMe.
func (s *Store) GetMediaInfo(id, chatJID string) (mediaType, filename, url, directPath string, mediaKey, fileSHA256, fileEncSHA256 []byte, fileLength uint64, err error) {
	var dp sql.NullString
	var deletedForMe bool
	err = s.db.QueryRow(
		"SELECT media_type, filename, url, direct_path, media_key, file_sha256, file_enc_sha256, file_length, NOT ("+visibleMessage+") FROM messages WHERE id = ? AND chat_jid = ?",
		id, chatJID,
	).Scan(&mediaType, &filename, &url, &dp, &mediaKey, &fileSHA256, &fileEncSHA256, &fileLength, &deletedForMe)
	if err == nil && deletedForMe {
		return "", "", "", "", nil, nil, nil, 0, ErrDeletedForMe
	}
	directPath = dp.String
	return
}

// UpdateMediaDirectPath replaces the stored CDN direct path of a media
// message, e.g. with the fresh path the phone answered after re-uploading
// media whose old path had expired. The other media fields stay unchanged.
func (s *Store) UpdateMediaDirectPath(id, chatJID, directPath string) error {
	s.messageWriteMu.Lock()
	defer s.messageWriteMu.Unlock()
	res, err := s.db.Exec(
		"UPDATE messages SET direct_path = ? WHERE id = ? AND chat_jid = ?",
		directPath, id, chatJID,
	)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// GetMessageOrigin returns the cached sender (user part, LID-resolved where
// possible) and from-me flag of a message: the key fields a media retry
// receipt needs besides the message and chat IDs.
func (s *Store) GetMessageOrigin(id, chatJID string) (sender string, isFromMe bool, err error) {
	var snd sql.NullString
	var fromMe sql.NullBool
	err = s.db.QueryRow(
		"SELECT sender, is_from_me FROM messages WHERE id = ? AND chat_jid = ?",
		id, chatJID,
	).Scan(&snd, &fromMe)
	return snd.String, fromMe.Bool, err
}

// GetNewestMessage returns the latest message row for a chat, used by the
// history-sync code to anchor the request.
func (s *Store) GetNewestMessage(chatJID string) (id string, ts time.Time, isFromMe bool, err error) {
	err = s.db.QueryRow(`
		SELECT id, timestamp, is_from_me
		FROM messages
		WHERE chat_jid = ?
		ORDER BY timestamp DESC, id DESC
		LIMIT 1`, chatJID).Scan(&id, &ts, &isFromMe)
	return
}

// GetOldestMessage returns the earliest message row for a chat. It is the
// counterpart to GetNewestMessage and exists so the history-sync code can
// anchor a backward walk on a real cached message: WhatsApp resolves an
// on-demand history-sync cursor by message key, so extending history backwards
// requires the key of the oldest row we already hold, not a synthesised one.
func (s *Store) GetOldestMessage(chatJID string) (id string, ts time.Time, isFromMe bool, err error) {
	err = s.db.QueryRow(`
		SELECT id, timestamp, is_from_me
		FROM messages
		WHERE chat_jid = ?
		ORDER BY timestamp ASC, id ASC
		LIMIT 1`, chatJID).Scan(&id, &ts, &isFromMe)
	return
}

// GetMessageAtOrBefore returns the newest message row at or before ts for a
// chat. It lets a caller anchor a history-sync request on a real cached
// message near a requested point in time rather than fabricating a key that
// the server cannot resolve. Returns sql.ErrNoRows when the chat has nothing
// at or before ts.
func (s *Store) GetMessageAtOrBefore(chatJID string, before time.Time) (id string, ts time.Time, isFromMe bool, err error) {
	err = s.db.QueryRow(`
		SELECT id, timestamp, is_from_me
		FROM messages
		WHERE chat_jid = ? AND timestamp <= ?
		ORDER BY timestamp DESC, id DESC
		LIMIT 1`, chatJID, utcTimestampText(before)).Scan(&id, &ts, &isFromMe)
	return
}

// HasInboundFrom reports whether the cache holds at least one message we
// received (is_from_me = 0) in the given chat. It is the "have we ever heard
// from this JID" signal the rate limiter uses to classify a send target as a
// known contact (leash) versus cold outreach (stricter leash). A group JID is
// always a known context and callers treat it as such without querying here.
func (s *Store) HasInboundFrom(chatJID string) (bool, error) {
	var exists int
	err := s.db.QueryRow(
		"SELECT EXISTS(SELECT 1 FROM messages WHERE chat_jid = ? AND is_from_me = 0 LIMIT 1)",
		chatJID,
	).Scan(&exists)
	if err != nil {
		return false, err
	}
	return exists == 1, nil
}

// FindChatName returns the name stored for a chat JID, empty if none.
func (s *Store) FindChatName(jid string) string {
	var name string
	_ = s.db.QueryRow("SELECT name FROM chats WHERE jid = ?", jid).Scan(&name)
	return name
}

// RecentIncomingMessages returns up to `limit` recent incoming message IDs +
// their sender JIDs for the given chat. Used to drive the "mark whole chat as
// read" helper, which acknowledges recent incoming messages.
func (s *Store) RecentIncomingMessages(ctx context.Context, chatJID string, limit int) (ids []string, senders []string, err error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, sender
		FROM messages
		WHERE chat_jid = ? AND is_from_me = 0
		ORDER BY timestamp DESC, id DESC
		LIMIT ?`, chatJID, limit)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, sender string
		if err := rows.Scan(&id, &sender); err != nil {
			return nil, nil, err
		}
		ids = append(ids, id)
		senders = append(senders, sender)
	}
	return ids, senders, rows.Err()
}
