package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/mattn/go-sqlite3"
)

// Every registered table is account data, including metadata, pending work and the send ledger.
var cacheTables = []struct{ name, definition string }{
	{"chats", `(
	jid TEXT PRIMARY KEY,
	name TEXT,
	last_message_time TIMESTAMP
)`},
	{"messages", `(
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
)`},
	{"deleted_for_me", `(
	message_id TEXT NOT NULL,
	chat_jid TEXT NOT NULL,
	deleted_at TIMESTAMP NOT NULL,
	PRIMARY KEY (message_id, chat_jid)
)`},
	{"message_reactions", `(
	owner_jid TEXT NOT NULL,
	chat_jid TEXT NOT NULL,
	message_id TEXT NOT NULL,
	reactor_jid TEXT NOT NULL,
	emoji TEXT NOT NULL,
	event_at TEXT,
	envelope_id TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (owner_jid, chat_jid, message_id, reactor_jid)
)`},
	{"message_reads", `(
	owner_jid TEXT NOT NULL,
	chat_jid TEXT NOT NULL,
	message_id TEXT NOT NULL,
	is_from_me BOOLEAN NOT NULL,
	reader_jid TEXT NOT NULL,
	PRIMARY KEY (owner_jid, message_id, is_from_me, chat_jid, reader_jid)
)`},
	{"poll_votes", `(
	poll_message_id TEXT NOT NULL,
	poll_chat_jid TEXT NOT NULL,
	voter_jid TEXT NOT NULL,
	selected_options_json TEXT NOT NULL,
	timestamp TIMESTAMP NOT NULL,
	received_at TIMESTAMP,
	PRIMARY KEY (poll_message_id, poll_chat_jid, voter_jid)
)`},
	{"idempotent_sends", `(
	owner_jid TEXT NOT NULL,
	key_hash BLOB NOT NULL CHECK(length(key_hash) = 32),
	fingerprint BLOB NOT NULL CHECK(length(fingerprint) = 32),
	message_id TEXT NOT NULL,
	status TEXT NOT NULL CHECK(status IN ('unknown', 'confirmed', 'refused')),
	PRIMARY KEY (owner_jid, key_hash)
)`},
	{"labels", `(
	id TEXT PRIMARY KEY,
	name TEXT NOT NULL DEFAULT '',
	color INTEGER NOT NULL DEFAULT 0,
	deleted BOOLEAN NOT NULL DEFAULT 0
)`},
	{"chat_labels", `(
	label_id TEXT NOT NULL,
	chat_jid TEXT NOT NULL,
	PRIMARY KEY (label_id, chat_jid)
)`},
	{"meta", `(
	key TEXT PRIMARY KEY,
	value TEXT NOT NULL
)`},
	{"transcripts", `(
	message_id TEXT NOT NULL,
	chat_jid TEXT NOT NULL,
	text TEXT NOT NULL,
	language TEXT NOT NULL DEFAULT '',
	model TEXT NOT NULL DEFAULT '',
	duration_s REAL NOT NULL DEFAULT 0,
	created_at TIMESTAMP NOT NULL,
	PRIMARY KEY (message_id, chat_jid)
)`},
	{"media_archive_jobs", `(
	job_id INTEGER PRIMARY KEY,
	chat_jid TEXT NOT NULL,
	message_id TEXT NOT NULL,
	digest BLOB NOT NULL,
	locator BLOB NOT NULL,
	media_type TEXT NOT NULL,
	filename TEXT NOT NULL,
	size INTEGER NOT NULL,
	batch INTEGER NOT NULL,
	state TEXT NOT NULL DEFAULT 'queued',
	available_at INTEGER NOT NULL DEFAULT 0,
	attempts INTEGER NOT NULL DEFAULT 0,
	UNIQUE (chat_jid, message_id, digest, locator)
)`},
	{"pending_envelopes", `(
 receipt INTEGER PRIMARY KEY AUTOINCREMENT,
 kind TEXT NOT NULL CHECK(kind IN ('poll','event')),
 owner_jid TEXT NOT NULL, chat_jid TEXT NOT NULL, sender_jid TEXT NOT NULL, message_id TEXT NOT NULL,
 is_from_me BOOLEAN NOT NULL DEFAULT 0, timestamp TIMESTAMP NOT NULL, received_at TIMESTAMP,
 payload BLOB NOT NULL CHECK(length(payload) BETWEEN 1 AND 16384),
 CHECK(kind != 'poll' OR received_at IS NOT NULL)
)`},
}
var schema = func() string {
	var b strings.Builder
	for _, t := range cacheTables {
		fmt.Fprintf(&b, "CREATE TABLE IF NOT EXISTS %s %s;\n", t.name, t.definition)
	}
	return b.String() + `
CREATE INDEX IF NOT EXISTS idx_media_archive_queue
	ON media_archive_jobs(available_at, job_id) WHERE state = 'queued' AND batch = 0;
CREATE INDEX IF NOT EXISTS idx_media_archive_owned
	ON media_archive_jobs(job_id) WHERE state IN ('reserved', 'publishing', 'archived');
CREATE UNIQUE INDEX IF NOT EXISTS idx_media_archive_destination
	ON media_archive_jobs(chat_jid, message_id, filename) WHERE state = 'archived';
CREATE INDEX IF NOT EXISTS idx_media_archive_expired
	ON media_archive_jobs(locator) WHERE state = 'expired';
CREATE UNIQUE INDEX IF NOT EXISTS idx_pending_poll_key ON pending_envelopes(owner_jid,chat_jid,message_id) WHERE kind='poll';
CREATE UNIQUE INDEX IF NOT EXISTS idx_pending_event_key ON pending_envelopes(owner_jid,chat_jid,message_id,sender_jid) WHERE kind='event';
CREATE INDEX IF NOT EXISTS idx_messages_chat_ts ON messages(chat_jid, timestamp DESC,id DESC);
CREATE INDEX IF NOT EXISTS idx_message_reactions_target ON message_reactions(owner_jid,message_id,chat_jid);
`
}()

const schemaVersion = 1

// Version zero includes every historical unversioned layout. DDL, inbox copies,
// timestamp conversion and the version marker all commit or roll back together.
func migrateSchema(db *sql.DB) error {
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var version int
	if err := tx.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	switch version {
	case schemaVersion:
		return nil
	case 0:
	default:
		return fmt.Errorf("unsupported message cache schema version %d", version)
	}
	if _, err := tx.Exec(schema); err != nil {
		return err
	}
	if err := addLegacyColumns(tx, "messages", []string{"poll_options_json TEXT", "poll_selection_limit INTEGER", "direct_path TEXT", "edited_at TIMESTAMP", "revoked_at TIMESTAMP", "quoted_message_id TEXT", "quoted_chat_jid TEXT", "quoted_sender_jid TEXT", "quoted_text TEXT", "deleted_for_me_at TIMESTAMP", "archive_private INTEGER NOT NULL DEFAULT 0", "event_json TEXT"}); err != nil {
		return err
	}
	if err := addLegacyColumns(tx, "poll_votes", []string{"received_at TIMESTAMP"}); err != nil {
		return err
	}
	if _, err := tx.Exec("UPDATE poll_votes SET received_at=timestamp WHERE received_at IS NULL"); err != nil {
		return err
	}
	if err := migrateInboxes(tx); err != nil {
		return err
	}
	// A connection-local scalar avoids materialising the entire cache in Go.
	if err := conn.Raw(func(raw any) error {
		return raw.(*sqlite3.SQLiteConn).RegisterFunc("migration_utc", func(raw string) (string, error) {
			if t, ok := parseStoredTimestamp(raw); ok {
				return utcTimestampText(t), nil
			}
			return "", fmt.Errorf("unrecognised timestamp")
		}, true)
	}); err != nil {
		return err
	}
	for _, pair := range [][2]string{{"messages", "timestamp"}, {"messages", "revoked_at"}, {"messages", "edited_at"}, {"chats", "last_message_time"}, {"poll_votes", "timestamp"}, {"poll_votes", "received_at"}, {"pending_envelopes", "timestamp"}, {"pending_envelopes", "received_at"}} {
		table, col := pair[0], pair[1]
		value := "migration_utc(CAST(" + col + " AS TEXT))"
		if _, err := tx.Exec("UPDATE " + table + " SET " + col + "=" + value + " WHERE " + col + " IS NOT NULL AND " + col + "!=" + value); err != nil {
			return fmt.Errorf("normalise %s.%s: %w", table, col, err)
		}
	}
	if err := rekeyDevicePollVoters(tx); err != nil {
		return err
	}
	if _, err := tx.Exec(fmt.Sprintf("PRAGMA user_version=%d", schemaVersion)); err != nil {
		return err
	}
	return tx.Commit()
}

func addLegacyColumns(tx *sql.Tx, table string, columns []string) error {
	for _, column := range columns {
		name, _, _ := strings.Cut(column, " ")
		var has bool
		if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM pragma_table_info(?) WHERE name=?)", table, name).Scan(&has); err != nil {
			return err
		}
		if !has {
			if _, err := tx.Exec("ALTER TABLE " + table + " ADD COLUMN " + column); err != nil {
				return err
			}
		}
	}
	return nil
}

func migrateInboxes(tx *sql.Tx) error {
	for _, old := range []struct{ table, insert string }{
		{"pending_calendar_event_edits", `INSERT INTO pending_envelopes(kind,receipt,owner_jid,chat_jid,sender_jid,message_id,is_from_me,timestamp,payload) SELECT 'event',receipt,owner_jid,chat_jid,sender_jid,message_id,is_from_me,timestamp,payload FROM pending_calendar_event_edits`},
		{"pending_poll_votes", `INSERT INTO pending_envelopes(kind,owner_jid,chat_jid,sender_jid,message_id,timestamp,received_at,payload) SELECT 'poll',owner_jid,chat_jid,sender_jid,message_id,timestamp,received_at,payload FROM pending_poll_votes ORDER BY rowid`},
	} {
		var exists bool
		if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name=?)", old.table).Scan(&exists); err != nil {
			return err
		}
		if exists {
			if _, err := tx.Exec(old.insert); err != nil {
				return err
			}
			if _, err := tx.Exec("DROP TABLE " + old.table); err != nil {
				return err
			}
		}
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

// devicePollVoter matches voter_jid values carrying a device suffix
// ("447700000001:5@s.whatsapp.net"), which older versions stored for votes
// cast from linked devices.
const devicePollVoter = `instr(voter_jid, ':') BETWEEN 2 AND instr(voter_jid, '@') - 1`

// rekeyDevicePollVoters moves poll votes stored under a device JID to the
// account JID, keeping each account's newest selection, so a voter is counted
// once. Idempotent: no device-suffixed voter remains afterwards.
func rekeyDevicePollVoters(tx *sql.Tx) error {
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
	return nil
}
