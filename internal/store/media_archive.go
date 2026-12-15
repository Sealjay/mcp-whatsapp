package store

import (
	"context"
	"errors"
	"strings"
	"time"
)

const mediaArchiveSchema = `
CREATE TABLE IF NOT EXISTS media_archive_jobs (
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
);
CREATE INDEX IF NOT EXISTS idx_media_archive_queue
	ON media_archive_jobs(available_at, job_id) WHERE state = 'queued' AND batch = 0;
CREATE INDEX IF NOT EXISTS idx_media_archive_owned
	ON media_archive_jobs(job_id) WHERE state IN ('reserved', 'publishing', 'archived');
CREATE UNIQUE INDEX IF NOT EXISTS idx_media_archive_destination
	ON media_archive_jobs(chat_jid, message_id, filename) WHERE state = 'archived';
CREATE INDEX IF NOT EXISTS idx_media_archive_expired
	ON media_archive_jobs(locator) WHERE state = 'expired';
`

// MediaArchiveJob identifies an observed attachment and its CDN locator. A
// locator is stored as a hash so the queue adds no copy of the signed URL.
type MediaArchiveJob struct {
	ID        int64
	ChatJID   string
	MessageID string
	Digest    []byte
	Locator   []byte
	MediaType string
	Filename  string
	Size      int64
	State     string
	Attempts  int
}

const archiveJobColumns = "job_id, chat_jid, message_id, digest, locator, media_type, filename, size, state, attempts"

func (j *MediaArchiveJob) scan(row interface{ Scan(...any) error }) error {
	return row.Scan(&j.ID, &j.ChatJID, &j.MessageID, &j.Digest, &j.Locator, &j.MediaType, &j.Filename, &j.Size, &j.State, &j.Attempts)
}

const archiveVisible = "messages.archive_private = 0 AND messages.revoked_at IS NULL AND " + visibleMessage

// QueueMediaArchive records only event-supplied media stored in the cache.
// The nonzero batch holds history candidates until its revokes are applied.
func (s *Store) QueueMediaArchive(ctx context.Context, j MediaArchiveJob, batch int64) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO media_archive_jobs (chat_jid, message_id, digest, locator, media_type, filename, size, batch)
		SELECT ?, ?, ?, ?, ?, ?, ?, ? FROM messages
		WHERE chat_jid = ? AND id = ? AND file_sha256 = ? AND `+archiveVisible+`
		ON CONFLICT DO NOTHING`, j.ChatJID, j.MessageID, j.Digest, j.Locator, j.MediaType, j.Filename, j.Size, batch,
		j.ChatJID, j.MessageID, j.Digest)
	return err
}

// FinishMediaArchiveBatch makes eligible history candidates available only
// after their whole event has been processed.
func (s *Store) FinishMediaArchiveBatch(ctx context.Context, batch int64, complete bool) error {
	if !complete {
		_, err := s.db.ExecContext(ctx, "DELETE FROM media_archive_jobs WHERE batch = ?", batch)
		return err
	}
	_, err := s.db.ExecContext(ctx, `
		UPDATE media_archive_jobs SET batch = 0, state = CASE WHEN EXISTS (
			SELECT 1 FROM messages WHERE messages.chat_jid = media_archive_jobs.chat_jid
			  AND messages.id = media_archive_jobs.message_id
			  AND messages.file_sha256 = media_archive_jobs.digest AND `+archiveVisible+`
		) THEN 'queued' ELSE 'skipped' END WHERE batch = ?`, batch)
	return err
}

func (s *Store) DiscardIncompleteMediaArchiveBatches(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, "DELETE FROM media_archive_jobs WHERE batch != 0")
	return err
}

func (s *Store) NextMediaArchiveJob(ctx context.Context, now time.Time, space int64, types [4]string) (MediaArchiveJob, error) {
	var j MediaArchiveJob
	err := j.scan(s.db.QueryRowContext(ctx, "SELECT "+archiveJobColumns+`
		FROM media_archive_jobs WHERE state = 'queued' AND batch = 0 AND available_at <= ?
		  AND size <= ? AND media_type IN (?, ?, ?, ?) ORDER BY available_at, job_id LIMIT 1`,
		now.UnixMilli(), space, types[0], types[1], types[2], types[3]))
	return j, err
}

// MediaArchiveReservations lists only jobs that occupy space or left a
// checkpoint needing recovery. Close the rows before the caller writes.
func (s *Store) MediaArchiveReservations(ctx context.Context) ([]MediaArchiveJob, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT "+archiveJobColumns+`
		FROM media_archive_jobs WHERE state IN ('reserved', 'publishing', 'archived')`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var jobs []MediaArchiveJob
	for rows.Next() {
		var j MediaArchiveJob
		if err := j.scan(rows); err != nil {
			return nil, err
		}
		jobs = append(jobs, j)
	}
	return jobs, rows.Err()
}

func (s *Store) SetMediaArchiveState(ctx context.Context, j MediaArchiveJob, state string, availableAt time.Time, attempts int) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE media_archive_jobs SET state = ?, available_at = ?, attempts = ? WHERE job_id = ?`,
		state, availableAt.UnixMilli(), attempts, j.ID)
	return err
}

// MediaArchiveCounts reports due work, its quota-blocked subset and the
// cumulative number of distinct expired locators.
func (s *Store) MediaArchiveCounts(ctx context.Context, now time.Time, space, fileLimit int64, types [4]string) (backlog, paused, expired int64, err error) {
	err = s.db.QueryRowContext(ctx, `
		SELECT COUNT(*) FILTER (WHERE state = 'queued'),
		       COUNT(*) FILTER (WHERE state = 'queued' AND available_at <= ? AND size > ?),
		       COUNT(DISTINCT locator) FILTER (WHERE state = 'expired')
		FROM media_archive_jobs WHERE batch = 0 AND size <= ? AND media_type IN (?, ?, ?, ?)`,
		now.UnixMilli(), space, fileLimit, types[0], types[1], types[2], types[3]).Scan(&backlog, &paused, &expired)
	return
}

func (s *Store) MediaArchiveLocatorExpired(ctx context.Context, locator []byte) (bool, error) {
	var expired bool
	err := s.db.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM media_archive_jobs WHERE state = 'expired' AND locator = ?)", locator).Scan(&expired)
	return expired, err
}

// ProtectMediaArchive excludes an observed clear or revoke from automatic
// archiving without changing the legacy cache's revocation policy.
func (s *Store) ProtectMediaArchive(ctx context.Context, chatJID, id string) error {
	s.messageWriteMu.Lock()
	defer s.messageWriteMu.Unlock()
	forms, err := s.JIDForms(ctx, chatJID)
	if err != nil {
		return err
	}
	args := []any{id}
	for _, form := range forms {
		args = append(args, form)
	}
	_, err = s.db.ExecContext(ctx, `
		UPDATE messages SET archive_private = 1 WHERE id = ? AND chat_jid IN (?`+
		strings.Repeat(", ?", len(forms)-1)+`)`, args...)
	return err
}

var ErrMediaArchiveIneligible = errors.New("media is no longer eligible for archiving")

// MediaArchiveEligible checks the current message and its known direct-chat
// alias. Either row's recognised privacy or revocation excludes the media.
func (s *Store) MediaArchiveEligible(ctx context.Context, j MediaArchiveJob, url, directPath string) (bool, error) {
	forms, err := s.JIDForms(ctx, j.ChatJID)
	if err != nil {
		return false, err
	}
	var alias string
	if len(forms) > 1 {
		alias = forms[1]
	}
	var ok bool
	err = s.db.QueryRowContext(ctx, `
		SELECT EXISTS (SELECT 1 FROM messages WHERE chat_jid = ? AND id = ? AND file_sha256 = ?
		    AND file_length = ? AND media_type = ? AND filename = ? AND url = ? AND COALESCE(direct_path, '') = ?
		    AND `+archiveVisible+`
		    AND NOT EXISTS (SELECT 1 FROM messages AS alias WHERE alias.chat_jid = ? AND alias.id = messages.id
		       AND (alias.archive_private != 0 OR alias.revoked_at IS NOT NULL)))`,
		j.ChatJID, j.MessageID, j.Digest, j.Size, j.MediaType, j.Filename, url, directPath, alias).Scan(&ok)
	return ok, err
}

// PublishMediaArchive serialises the final eligibility check and publication
// with message, URL, revoke and delete-for-me writes. Its durable checkpoint
// lets a restart tell an archived file from a file downloaded manually.
func (s *Store) PublishMediaArchive(ctx context.Context, j MediaArchiveJob, url, directPath string, publish func() error) (released int64, err error) {
	s.messageWriteMu.Lock()
	defer s.messageWriteMu.Unlock()

	ok, err := s.MediaArchiveEligible(ctx, j, url, directPath)
	if err != nil {
		return 0, err
	}
	if !ok {
		return 0, ErrMediaArchiveIneligible
	}

	// The destination is absent under the download publication lock. Any
	// earlier ownership entry for it describes a file already removed.
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	// Write first so SQLite waits for a concurrent writer instead of trying
	// to upgrade a stale WAL snapshot after reading the prior owner.
	if _, err := tx.ExecContext(ctx, "UPDATE media_archive_jobs SET state = 'publishing' WHERE job_id = ?", j.ID); err != nil {
		return 0, err
	}
	const oldOwner = "state = 'archived' AND chat_jid = ? AND message_id = ? AND filename = ?"
	if err := tx.QueryRowContext(ctx, "SELECT COALESCE(SUM(size), 0) FROM media_archive_jobs WHERE "+oldOwner,
		j.ChatJID, j.MessageID, j.Filename).Scan(&released); err != nil {
		return 0, err
	}
	if released != 0 {
		if _, err := tx.ExecContext(ctx, "UPDATE media_archive_jobs SET state = 'released' WHERE "+oldOwner,
			j.ChatJID, j.MessageID, j.Filename); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return released, publish()
}
