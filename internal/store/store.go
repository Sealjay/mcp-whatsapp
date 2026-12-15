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
	readEvidence string
	Event        *CalendarEvent `json:"-"`
	ID           string         `json:"id"`
	ChatJID      string         `json:"chat_jid"`
	Sender       string         `json:"sender"`                 // bare phone/user part
	SenderPhone  string         `json:"sender_phone,omitempty"` // full phone if resolvable
	Content      string         `json:"content"`
	Timestamp    time.Time      `json:"timestamp"`
	IsFromMe     bool           `json:"is_from_me"`
	ReadState    string         `json:"read_state"`
	IsGroup      bool           `json:"is_group"`
	MediaType    string         `json:"media_type,omitempty"`
	Filename     string         `json:"filename,omitempty"`
	URL          string         `json:"url,omitempty"`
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
	LastEdited              bool       `json:"-"`
	LastRevokedAt           *time.Time `json:"-"`
	JID                     string     `json:"jid"`
	Name                    string     `json:"name"`
	LastMessageTime         time.Time  `json:"last_message_time"`
	LastMessage             string     `json:"last_message,omitempty"`
	LastSender              string     `json:"last_sender,omitempty"`
	LastIsFromMe            bool       `json:"last_is_from_me"`
	LastIncomingReactedByMe bool       `json:"last_incoming_reacted_by_me"`
	PhoneNumber             string     `json:"phone_number,omitempty"`
	IsGroup                 bool       `json:"is_group"`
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
	waReader
	dir string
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
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("apply schema: %w", err)
	}
	if err := migrateSchema(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate schema: %w", err)
	}
	if _, err := db.Exec(labelsSchema); err != nil {
		db.Close()
		return nil, fmt.Errorf("apply labels schema: %w", err)
	}
	if _, err := db.Exec(mediaArchiveSchema); err != nil {
		db.Close()
		return nil, fmt.Errorf("apply media archive schema: %w", err)
	}
	if _, err := db.Exec(transcriptsSchema); err != nil {
		db.Close()
		return nil, fmt.Errorf("apply transcripts schema: %w", err)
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
		LIMIT 1`, chatJID, before).Scan(&id, &ts, &isFromMe)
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

const schema = `
CREATE TABLE IF NOT EXISTS chats (
	jid TEXT PRIMARY KEY,
	name TEXT,
	last_message_time TIMESTAMP
);

CREATE TABLE IF NOT EXISTS messages (
	id TEXT,
	chat_jid TEXT,
	sender TEXT,
	content TEXT,
	timestamp TIMESTAMP,
	is_from_me BOOLEAN,
	media_type TEXT,
	filename TEXT,
	url TEXT,
	direct_path TEXT,
	media_key BLOB,
	file_sha256 BLOB,
	file_enc_sha256 BLOB,
	file_length INTEGER,
	poll_options_json TEXT,
	poll_selection_limit INTEGER,
	edited_at TIMESTAMP,
	revoked_at TIMESTAMP,
	quoted_message_id TEXT,
	quoted_chat_jid TEXT,
	quoted_sender_jid TEXT,
	quoted_text TEXT,
	deleted_for_me_at TIMESTAMP,
	archive_private INTEGER NOT NULL DEFAULT 0,
	event_json TEXT,
	PRIMARY KEY (id, chat_jid),
	FOREIGN KEY (chat_jid) REFERENCES chats(jid)
);

CREATE TABLE IF NOT EXISTS deleted_for_me (
	message_id TEXT NOT NULL,
	chat_jid TEXT NOT NULL,
	deleted_at TIMESTAMP NOT NULL,
	PRIMARY KEY (message_id, chat_jid)
);

CREATE TABLE IF NOT EXISTS message_reactions (
	owner_jid TEXT NOT NULL,
	chat_jid TEXT NOT NULL,
	message_id TEXT NOT NULL,
	reactor_jid TEXT NOT NULL,
	emoji TEXT NOT NULL,
	event_at TEXT,
	envelope_id TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (owner_jid, chat_jid, message_id, reactor_jid)
);

CREATE TABLE IF NOT EXISTS message_reads (
	owner_jid TEXT NOT NULL,
	chat_jid TEXT NOT NULL,
	message_id TEXT NOT NULL,
	is_from_me BOOLEAN NOT NULL,
	reader_jid TEXT NOT NULL,
	PRIMARY KEY (owner_jid, message_id, is_from_me, chat_jid, reader_jid)
);

CREATE TABLE IF NOT EXISTS poll_votes (
	poll_message_id TEXT NOT NULL,
	poll_chat_jid TEXT NOT NULL,
	voter_jid TEXT NOT NULL,
	selected_options_json TEXT NOT NULL,
	timestamp TIMESTAMP NOT NULL,
	received_at TIMESTAMP,
	PRIMARY KEY (poll_message_id, poll_chat_jid, voter_jid)
);

CREATE TABLE IF NOT EXISTS pending_poll_votes (
	owner_jid TEXT NOT NULL,
	chat_jid TEXT NOT NULL,
	sender_jid TEXT NOT NULL,
	message_id TEXT NOT NULL,
	timestamp TIMESTAMP NOT NULL,
	received_at TIMESTAMP NOT NULL,
	payload BLOB NOT NULL CHECK(length(payload) BETWEEN 1 AND 16384),
	PRIMARY KEY (owner_jid, chat_jid, message_id)
);

CREATE TABLE IF NOT EXISTS pending_calendar_event_edits (
	receipt INTEGER PRIMARY KEY AUTOINCREMENT,
	owner_jid TEXT NOT NULL,
	chat_jid TEXT NOT NULL,
	sender_jid TEXT NOT NULL,
	message_id TEXT NOT NULL,
	is_from_me BOOLEAN NOT NULL,
	timestamp TIMESTAMP NOT NULL,
	payload BLOB NOT NULL CHECK(length(payload) BETWEEN 1 AND 16384),
	UNIQUE (owner_jid, chat_jid, message_id, sender_jid)
);

CREATE TABLE IF NOT EXISTS idempotent_sends (
	owner_jid TEXT NOT NULL,
	key_hash BLOB NOT NULL CHECK(length(key_hash) = 32),
	fingerprint BLOB NOT NULL CHECK(length(fingerprint) = 32),
	message_id TEXT NOT NULL,
	status TEXT NOT NULL CHECK(status IN ('unknown', 'confirmed', 'refused')),
	PRIMARY KEY (owner_jid, key_hash)
);
`

// migrateSchema brings legacy databases up to the current layout. SQLite lacks
// "ADD COLUMN IF NOT EXISTS", so we inspect PRAGMA table_info before issuing
// any ALTER. Every step is idempotent — running migrateSchema twice is a
// no-op on an up-to-date DB.
func migrateSchema(db *sql.DB) error {
	rows, err := db.Query("PRAGMA table_info(messages)")
	if err != nil {
		return fmt.Errorf("pragma table_info(messages): %w", err)
	}
	defer rows.Close()
	hasPollOptions := false
	hasPollSelectionLimit := false
	hasDirectPath := false
	hasEditedAt := false
	hasRevokedAt := false
	hasQuotedMessageID := false
	hasQuotedChatJID := false
	hasQuotedSenderJID := false
	hasQuotedText := false
	hasDeletedForMeAt := false
	hasArchivePrivate := false
	hasEventJSON := false
	for rows.Next() {
		var (
			cid        int
			name       string
			ctype      string
			notnull    int
			dfltValue  sql.NullString
			primaryKey int
		)
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dfltValue, &primaryKey); err != nil {
			return fmt.Errorf("scan table_info(messages): %w", err)
		}
		if name == "poll_selection_limit" {
			hasPollSelectionLimit = true
		}
		if name == "poll_options_json" {
			hasPollOptions = true
		}
		if name == "direct_path" {
			hasDirectPath = true
		}
		if name == "edited_at" {
			hasEditedAt = true
		}
		if name == "revoked_at" {
			hasRevokedAt = true
		}
		if name == "quoted_message_id" {
			hasQuotedMessageID = true
		}
		if name == "quoted_chat_jid" {
			hasQuotedChatJID = true
		}
		if name == "quoted_sender_jid" {
			hasQuotedSenderJID = true
		}
		if name == "quoted_text" {
			hasQuotedText = true
		}
		if name == "deleted_for_me_at" {
			hasDeletedForMeAt = true
		}
		if name == "archive_private" {
			hasArchivePrivate = true
		}
		if name == "event_json" {
			hasEventJSON = true
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate table_info(messages): %w", err)
	}
	if !hasPollOptions {
		if _, err := db.Exec("ALTER TABLE messages ADD COLUMN poll_options_json TEXT"); err != nil {
			return fmt.Errorf("add column poll_options_json: %w", err)
		}
	}
	if !hasPollSelectionLimit {
		if _, err := db.Exec("ALTER TABLE messages ADD COLUMN poll_selection_limit INTEGER"); err != nil {
			return fmt.Errorf("add column poll_selection_limit: %w", err)
		}
	}
	if !hasDirectPath {
		if _, err := db.Exec("ALTER TABLE messages ADD COLUMN direct_path TEXT"); err != nil {
			return fmt.Errorf("add column direct_path: %w", err)
		}
	}
	if !hasEditedAt {
		if _, err := db.Exec("ALTER TABLE messages ADD COLUMN edited_at TIMESTAMP"); err != nil {
			return fmt.Errorf("add column edited_at: %w", err)
		}
	}
	if !hasRevokedAt {
		if _, err := db.Exec("ALTER TABLE messages ADD COLUMN revoked_at TIMESTAMP"); err != nil {
			return fmt.Errorf("add column revoked_at: %w", err)
		}
	}
	if !hasQuotedMessageID {
		if _, err := db.Exec("ALTER TABLE messages ADD COLUMN quoted_message_id TEXT"); err != nil {
			return fmt.Errorf("add column quoted_message_id: %w", err)
		}
	}
	if !hasQuotedChatJID {
		if _, err := db.Exec("ALTER TABLE messages ADD COLUMN quoted_chat_jid TEXT"); err != nil {
			return fmt.Errorf("add column quoted_chat_jid: %w", err)
		}
	}
	if !hasQuotedSenderJID {
		if _, err := db.Exec("ALTER TABLE messages ADD COLUMN quoted_sender_jid TEXT"); err != nil {
			return fmt.Errorf("add column quoted_sender_jid: %w", err)
		}
	}
	if !hasQuotedText {
		if _, err := db.Exec("ALTER TABLE messages ADD COLUMN quoted_text TEXT"); err != nil {
			return fmt.Errorf("add column quoted_text: %w", err)
		}
	}
	if !hasDeletedForMeAt {
		if _, err := db.Exec("ALTER TABLE messages ADD COLUMN deleted_for_me_at TIMESTAMP"); err != nil {
			return fmt.Errorf("add column deleted_for_me_at: %w", err)
		}
	}
	if !hasArchivePrivate {
		if _, err := db.Exec("ALTER TABLE messages ADD COLUMN archive_private INTEGER NOT NULL DEFAULT 0"); err != nil {
			return fmt.Errorf("add column archive_private: %w", err)
		}
	}
	if !hasEventJSON {
		if _, err := db.Exec("ALTER TABLE messages ADD COLUMN event_json TEXT"); err != nil {
			return fmt.Errorf("add column event_json: %w", err)
		}
	}
	if err := ensurePollVoteReceivedAt(db); err != nil {
		return err
	}
	if err := normalizePollTimestampPrecision(db); err != nil {
		return err
	}
	if err := rekeyDevicePollVoters(db); err != nil {
		return err
	}
	if err := normalizeStoredTimestampPrecision(db); err != nil {
		return err
	}
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS message_reactions (
		owner_jid TEXT NOT NULL, chat_jid TEXT NOT NULL, message_id TEXT NOT NULL,
		reactor_jid TEXT NOT NULL, emoji TEXT NOT NULL, event_at TEXT, envelope_id TEXT NOT NULL DEFAULT '',
		PRIMARY KEY (owner_jid, chat_jid, message_id, reactor_jid)
	)`); err != nil {
		return fmt.Errorf("create message reactions: %w", err)
	}
	if _, err := db.Exec(`CREATE INDEX IF NOT EXISTS idx_message_reactions_target ON message_reactions(owner_jid, message_id, chat_jid)`); err != nil {
		return fmt.Errorf("create reaction target index: %w", err)
	}
	if _, err := db.Exec(`CREATE INDEX IF NOT EXISTS idx_messages_chat_ts ON messages(chat_jid, timestamp DESC, id DESC)`); err != nil {
		return fmt.Errorf("create chat message index: %w", err)
	}
	return nil
}

func utcTimestampText(t time.Time) string {
	return t.UTC().Format("2006-01-02 15:04:05.000000000-07:00")
}

func parseStoredTimestamp(raw string) (time.Time, bool) {
	layouts := []string{
		time.RFC3339Nano,
		"2006-01-02 15:04:05.999999999-07:00",
		"2006-01-02 15:04:05.999999999",
		"2006-01-02 15:04:05",
		"2006-01-02T15:04:05.999999999Z07:00",
		"2006-01-02T15:04:05",
		"2006-01-02",
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, raw); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}

func ensurePollVoteReceivedAt(db *sql.DB) error {
	var tableExists int
	if err := db.QueryRow(
		"SELECT count(*) FROM sqlite_master WHERE type='table' AND name='poll_votes'",
	).Scan(&tableExists); err != nil {
		return err
	}
	if tableExists == 0 {
		return nil
	}
	rows, err := db.Query("PRAGMA table_info(poll_votes)")
	if err != nil {
		return err
	}
	hasReceivedAt := false
	for rows.Next() {
		var cid, notNull, primaryKey int
		var name, columnType string
		var defaultValue sql.NullString
		if err := rows.Scan(&cid, &name, &columnType, &notNull, &defaultValue, &primaryKey); err != nil {
			rows.Close()
			return err
		}
		if name == "received_at" {
			hasReceivedAt = true
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	if !hasReceivedAt {
		if _, err := db.Exec("ALTER TABLE poll_votes ADD COLUMN received_at TIMESTAMP"); err != nil {
			return err
		}
	}
	if _, err := db.Exec(`UPDATE poll_votes SET received_at=timestamp WHERE received_at IS NULL`); err != nil {
		return err
	}
	return nil
}

func normalizePollTimestampPrecision(db *sql.DB) error {
	var tableExists int
	if err := db.QueryRow(
		"SELECT count(*) FROM sqlite_master WHERE type='table' AND name='poll_votes'",
	).Scan(&tableExists); err != nil {
		return err
	}
	if tableExists > 0 {
		rows, err := db.Query(`SELECT poll_message_id, poll_chat_jid, voter_jid,
			CAST(timestamp AS TEXT), CAST(received_at AS TEXT) FROM poll_votes WHERE timestamp IS NOT NULL`)
		if err != nil {
			return fmt.Errorf("read poll timestamps: %w", err)
		}
		type update struct {
			pollID, chatJID, voterJID, timestamp, receivedAt string
		}
		var updates []update
		for rows.Next() {
			var u update
			var raw, receivedAt sql.NullString
			if err := rows.Scan(&u.pollID, &u.chatJID, &u.voterJID, &raw, &receivedAt); err != nil {
				rows.Close()
				return fmt.Errorf("scan poll timestamps: %w", err)
			}
			if raw.Valid {
				if t, ok := parseStoredTimestamp(raw.String); ok {
					u.timestamp = utcTimestampText(t)
				}
			}
			if receivedAt.Valid {
				if t, ok := parseStoredTimestamp(receivedAt.String); ok {
					u.receivedAt = utcTimestampText(t)
				}
			}
			if u.timestamp != "" || u.receivedAt != "" {
				updates = append(updates, u)
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return fmt.Errorf("iterate poll timestamps: %w", err)
		}
		rows.Close()
		for _, u := range updates {
			set := []string{}
			args := []any{}
			if u.timestamp != "" {
				set = append(set, "timestamp=?")
				args = append(args, u.timestamp)
			}
			if u.receivedAt != "" {
				set = append(set, "received_at=?")
				args = append(args, u.receivedAt)
			}
			query := "UPDATE poll_votes SET " + strings.Join(set, ", ") +
				" WHERE poll_message_id=? AND poll_chat_jid=? AND voter_jid=?"
			args = append(args, u.pollID, u.chatJID, u.voterJID)
			if _, err := db.Exec(query, args...); err != nil {
				return fmt.Errorf("normalize poll timestamp: %w", err)
			}
		}
	}

	tableExists = 0
	if err := db.QueryRow(
		"SELECT count(*) FROM sqlite_master WHERE type='table' AND name='pending_poll_votes'",
	).Scan(&tableExists); err != nil {
		return err
	}
	if tableExists > 0 {
		rows, err := db.Query(`SELECT owner_jid, chat_jid, message_id,
			CAST(timestamp AS TEXT), CAST(received_at AS TEXT) FROM pending_poll_votes`)
		if err != nil {
			return fmt.Errorf("read pending poll timestamps: %w", err)
		}
		type update struct {
			ownerJID, chatJID, messageID, timestamp, receivedAt string
		}
		var updates []update
		for rows.Next() {
			var u update
			var timestamp, receivedAt sql.NullString
			if err := rows.Scan(&u.ownerJID, &u.chatJID, &u.messageID, &timestamp, &receivedAt); err != nil {
				rows.Close()
				return fmt.Errorf("scan pending poll timestamps: %w", err)
			}
			if timestamp.Valid {
				if t, ok := parseStoredTimestamp(timestamp.String); ok {
					u.timestamp = utcTimestampText(t)
				}
			}
			if receivedAt.Valid {
				if t, ok := parseStoredTimestamp(receivedAt.String); ok {
					u.receivedAt = utcTimestampText(t)
				}
			}
			if u.timestamp != "" || u.receivedAt != "" {
				updates = append(updates, u)
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return fmt.Errorf("iterate pending poll timestamps: %w", err)
		}
		rows.Close()
		for _, u := range updates {
			set := []string{}
			args := []any{}
			if u.timestamp != "" {
				set = append(set, "timestamp=?")
				args = append(args, u.timestamp)
			}
			if u.receivedAt != "" {
				set = append(set, "received_at=?")
				args = append(args, u.receivedAt)
			}
			query := "UPDATE pending_poll_votes SET " + strings.Join(set, ", ") +
				" WHERE owner_jid=? AND chat_jid=? AND message_id=?"
			args = append(args, u.ownerJID, u.chatJID, u.messageID)
			if _, err := db.Exec(query, args...); err != nil {
				return fmt.Errorf("normalize pending poll timestamp: %w", err)
			}
		}
	}
	return nil
}

func normalizeStoredTimestampPrecision(db *sql.DB) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	rows, err := tx.Query(`SELECT id, chat_jid, CAST(timestamp AS TEXT),
		CAST(edited_at AS TEXT), CAST(revoked_at AS TEXT) FROM messages`)
	if err != nil {
		return fmt.Errorf("read message timestamps: %w", err)
	}
	type messageTimestampUpdate struct {
		id, chatJID string
		timestamp   sql.NullString
		editedAt    sql.NullString
		revokedAt   sql.NullString
	}
	var messageUpdates []messageTimestampUpdate
	for rows.Next() {
		var u messageTimestampUpdate
		if err := rows.Scan(&u.id, &u.chatJID, &u.timestamp, &u.editedAt, &u.revokedAt); err != nil {
			rows.Close()
			return fmt.Errorf("scan message timestamps: %w", err)
		}
		messageUpdates = append(messageUpdates, u)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("iterate message timestamps: %w", err)
	}
	rows.Close()

	for _, u := range messageUpdates {
		set := []string{}
		args := []any{}
		if u.timestamp.Valid {
			if t, ok := parseStoredTimestamp(u.timestamp.String); ok {
				if normalized := utcTimestampText(t); normalized != u.timestamp.String {
					set = append(set, "timestamp=?")
					args = append(args, normalized)
				}
			}
		}
		if u.editedAt.Valid {
			if t, ok := parseStoredTimestamp(u.editedAt.String); ok {
				if normalized := utcTimestampText(t); normalized != u.editedAt.String {
					set = append(set, "edited_at=?")
					args = append(args, normalized)
				}
			}
		}
		if u.revokedAt.Valid {
			if t, ok := parseStoredTimestamp(u.revokedAt.String); ok {
				if normalized := utcTimestampText(t); normalized != u.revokedAt.String {
					set = append(set, "revoked_at=?")
					args = append(args, normalized)
				}
			}
		}
		if len(set) == 0 {
			continue
		}
		query := "UPDATE messages SET " + strings.Join(set, ", ") + " WHERE id=? AND chat_jid=?"
		args = append(args, u.id, u.chatJID)
		if _, err := tx.Exec(query, args...); err != nil {
			return fmt.Errorf("normalize message timestamps: %w", err)
		}
	}

	var chatTableExists int
	if err := tx.QueryRow(
		"SELECT count(*) FROM sqlite_master WHERE type='table' AND name='chats'",
	).Scan(&chatTableExists); err != nil {
		return fmt.Errorf("check chats table: %w", err)
	}
	if chatTableExists > 0 {
		chatRows, err := tx.Query(`SELECT jid, CAST(last_message_time AS TEXT) FROM chats WHERE last_message_time IS NOT NULL`)
		if err != nil {
			return fmt.Errorf("read chat timestamps: %w", err)
		}
		type chatUpdate struct{ jid, timestamp string }
		var chatUpdates []chatUpdate
		for chatRows.Next() {
			var u chatUpdate
			var raw sql.NullString
			if err := chatRows.Scan(&u.jid, &raw); err != nil {
				chatRows.Close()
				return fmt.Errorf("scan chat timestamps: %w", err)
			}
			if raw.Valid {
				if t, ok := parseStoredTimestamp(raw.String); ok {
					u.timestamp = utcTimestampText(t)
					chatUpdates = append(chatUpdates, u)
				}
			}
		}
		chatRows.Close()
		for _, u := range chatUpdates {
			if _, err := tx.Exec(`UPDATE chats SET last_message_time=? WHERE jid=?`, u.timestamp, u.jid); err != nil {
				return fmt.Errorf("normalize chat timestamp: %w", err)
			}
		}
	}

	return tx.Commit()
}

// devicePollVoter matches voter_jid values carrying a device suffix
// ("447700000001:5@s.whatsapp.net"), which older versions stored for votes
// cast from linked devices.
const devicePollVoter = `instr(voter_jid, ':') BETWEEN 2 AND instr(voter_jid, '@') - 1`

// rekeyDevicePollVoters moves poll votes stored under a device JID to the
// account JID, keeping each account's newest selection, so a voter is counted
// once. Idempotent: no device-suffixed voter remains afterwards.
func rekeyDevicePollVoters(db *sql.DB) error {
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = 'poll_votes'`).Scan(&n); err != nil {
		return fmt.Errorf("check poll_votes table: %w", err)
	}
	if n == 0 {
		return nil
	}
	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("begin poll voter rekey: %w", err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`INSERT INTO poll_votes
		 (poll_message_id, poll_chat_jid, voter_jid, selected_options_json, timestamp, received_at)
		 SELECT poll_message_id, poll_chat_jid,
		        substr(voter_jid, 1, instr(voter_jid, ':') - 1) || substr(voter_jid, instr(voter_jid, '@')),
		        selected_options_json, timestamp, received_at
		 FROM poll_votes WHERE ` + devicePollVoter + `
		 ORDER BY timestamp, received_at
		 ON CONFLICT (poll_message_id, poll_chat_jid, voter_jid) DO UPDATE SET
		     selected_options_json = excluded.selected_options_json,
		     timestamp = excluded.timestamp,
		     received_at = excluded.received_at
		 WHERE excluded.timestamp > poll_votes.timestamp
		    OR (excluded.timestamp = poll_votes.timestamp
		        AND excluded.received_at >= poll_votes.received_at)`); err != nil {
		return fmt.Errorf("rekey device poll voters: %w", err)
	}
	if _, err := tx.Exec(`DELETE FROM poll_votes WHERE ` + devicePollVoter); err != nil {
		return fmt.Errorf("delete device poll voters: %w", err)
	}
	return tx.Commit()
}
