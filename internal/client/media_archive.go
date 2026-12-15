package client

import (
	"github.com/sealjay/mcp-whatsapp/internal/security"

	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.mau.fi/whatsmeow"
	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/types/events"

	"github.com/sealjay/mcp-whatsapp/internal/store"
)

const (
	DefaultArchiveFileLimit = 64 << 20
	DefaultArchiveBudget    = 1 << 30
	archivePollInterval     = 30 * time.Second
	archiveRetryDelay       = 5 * time.Minute
)

type MediaArchiveConfig struct {
	types     [4]string
	fileLimit int64
	budget    int64
}

// ParseMediaArchiveConfig interprets the opt-in serve flags.
func ParseMediaArchiveConfig(mediaTypes string, fileLimit, budget int64) (MediaArchiveConfig, error) {
	cfg := MediaArchiveConfig{fileLimit: fileLimit, budget: budget}
	if fileLimit < 1 || uint64(fileLimit) > maxMediaBytes {
		return cfg, fmt.Errorf("archive-file-limit must be between 1 and %d bytes", maxMediaBytes)
	}
	if budget < 1 {
		return cfg, errors.New("archive-budget must be positive")
	}
	if mediaTypes == "" {
		return cfg, nil
	}
	types := strings.Split(mediaTypes, ",")
	if len(types) > len(cfg.types) {
		return cfg, errors.New("archive-media requires a comma-separated list of distinct types: image, audio, video, document")
	}
	for i, item := range types {
		kind := strings.TrimSpace(item)
		switch kind {
		case "image", "audio", "video", "document":
		default:
			return cfg, errors.New("archive-media supports image, audio, video and document")
		}
		if slices.Contains(cfg.types[:i], kind) {
			return cfg, fmt.Errorf("archive-media repeats type %q", kind)
		}
		cfg.types[i] = kind
	}
	return cfg, nil
}

type mediaArchive struct {
	cfg        MediaArchiveConfig
	wake       chan struct{}
	historyMu  sync.Mutex
	historySeq int64
	publishMu  sync.Mutex // orders archive publication with explicit downloads
}

// StartMediaArchive runs a single worker until parent is cancelled or the
// returned stop function is called. Call before installing event handlers.
func (c *Client) StartMediaArchive(parent context.Context, cfg MediaArchiveConfig) (func(), error) {
	if cfg.types[0] == "" {
		return func() {}, nil
	}
	stageDir := archiveStageDir(c.store.Dir())
	if err := os.MkdirAll(stageDir, 0o700); err != nil {
		return nil, fmt.Errorf("create archive staging directory: %w", err)
	}
	if info, err := os.Lstat(stageDir); err != nil || !info.IsDir() {
		return nil, errors.New("archive staging path must be a directory")
	}
	if err := security.ChmodBestEffort(stageDir, 0o700); err != nil {
		return nil, fmt.Errorf("protect archive staging directory: %w", err)
	}
	if err := c.store.DiscardIncompleteMediaArchiveBatches(parent); err != nil {
		return nil, fmt.Errorf("discard interrupted archive batches: %w", err)
	}
	used, err := c.reconcileArchive(parent, true)
	if err != nil {
		return nil, fmt.Errorf("reconcile archive reservations: %w", err)
	}
	c.archive = &mediaArchive{cfg: cfg, wake: make(chan struct{}, 1)}
	ctx, cancel := context.WithCancel(parent)
	done := make(chan struct{})
	c.log.Infof("Media archive enabled: types=%s file_limit_bytes=%d budget_bytes=%d",
		strings.TrimRight(strings.Join(cfg.types[:], ","), ","),
		cfg.fileLimit, cfg.budget)
	go func() {
		defer close(done)
		c.runMediaArchive(ctx, used)
	}()
	return func() {
		cancel()
		<-done
	}, nil
}

// archivePrivate uses the privacy fields on the observed message. The
// context-info expiration is relevant even when no wrapper is present.
func archivePrivate(evt *events.Message) bool {
	msg := evt.Message
	web := evt.SourceWebMsg
	return evt.IsEphemeral || evt.IsViewOnce ||
		web.GetEphemeralDuration() != 0 || web.GetEphemeralStartTimestamp() != 0 ||
		web.GetEphemeralExpirationTimestamp() != 0 || archiveMediaCleared(evt) ||
		msg.GetMessageContextInfo().GetMessageAddOnDurationInSecs() != 0 ||
		msg.GetImageMessage().GetViewOnce() || msg.GetImageMessage().GetContextInfo().GetExpiration() != 0 ||
		msg.GetVideoMessage().GetViewOnce() || msg.GetVideoMessage().GetContextInfo().GetExpiration() != 0 ||
		msg.GetAudioMessage().GetViewOnce() || msg.GetAudioMessage().GetContextInfo().GetExpiration() != 0 ||
		msg.GetDocumentMessage().GetContextInfo().GetExpiration() != 0
}

func archiveMediaCleared(evt *events.Message) bool {
	web := evt.SourceWebMsg
	return web.GetClearMedia() || web.GetRevokeMessageTimestamp() != 0 || web.GetMessageStubType() == waProto.WebMessageInfo_REVOKE
}

// observedArchiveRevoke uses only targets belonging to the observed chat.
// History can carry a revoke without enough current group data to update
// the cache. The archive still avoids copying the identified attachment.
func (c *Client) observedArchiveRevoke(evt *events.Message, observed, cached string) string {
	var key *waProto.MessageKey
	if archiveMediaCleared(evt) {
		key = evt.SourceWebMsg.GetKey()
	} else if change, ok := protocolChange(evt.Message, time.Time{}); ok && change.revoke &&
		strings.HasSuffix(observed, "@g.us") && change.target.GetParticipant() != "" {
		key = change.target
	}
	chat := key.GetRemoteJID()
	if chat == "" || chat == observed || c.store.ResolveLIDToJID(chat) == cached {
		return key.GetID()
	}
	return ""
}

func (c *Client) queueArchive(ctx context.Context, nm normalizedMessage, batch int64) {
	a := c.archive
	if a == nil || nm.msg.ID == "" || nm.msg.ArchivePrivate || nm.msg.MediaType == "" ||
		!slices.Contains(a.cfg.types[:], nm.msg.MediaType) || nm.fileLength == 0 || nm.fileLength > uint64(a.cfg.fileLimit) ||
		nm.msg.URL == "" || len(nm.mediaKey) == 0 || len(nm.fileSHA256) != sha256.Size || len(nm.fileEncSHA256) == 0 {
		return
	}
	locator := archiveLocator(nm.msg.URL, nm.msg.DirectPath)
	j := store.MediaArchiveJob{
		ChatJID: nm.msg.ChatJID, MessageID: nm.msg.ID, Digest: nm.fileSHA256, Locator: locator[:],
		MediaType: nm.msg.MediaType, Filename: nm.msg.Filename, Size: int64(nm.fileLength),
	}
	if err := c.store.QueueMediaArchive(ctx, j, batch); err != nil {
		c.log.Warnf("Failed to queue archive media: %s", c.redactor.Err(err))
		return
	}
	if batch == 0 {
		c.wakeArchive()
	}
}

func archiveLocator(url, directPath string) [sha256.Size]byte {
	return sha256.Sum256([]byte(preferredDirectPath(directPath, url)))
}

func (c *Client) wakeArchive() {
	if c.archive != nil {
		select {
		case c.archive.wake <- struct{}{}:
		default:
		}
	}
}

func (c *Client) runMediaArchive(ctx context.Context, used int64) {
	a := c.archive
	tick := time.NewTicker(archivePollInterval)
	defer tick.Stop()
	var last [3]int64
	report := func(now time.Time, space int64) {
		backlog, paused, expired, err := c.store.MediaArchiveCounts(ctx, now, space, a.cfg.fileLimit, a.cfg.types)
		if counts := [3]int64{backlog, paused, expired}; err == nil && counts != last {
			c.log.Infof("Media archive: backlog=%d quota_paused=%d expired_locators=%d", backlog, paused, expired)
			last = counts
		}
	}
	var nextReport time.Time
	for ctx.Err() == nil {
		now := time.Now()
		if !now.Before(nextReport) {
			if !nextReport.IsZero() {
				reconciled, err := c.reconcileArchive(ctx, false)
				if err == nil {
					used = reconciled
				} else if ctx.Err() == nil {
					c.log.Warnf("Failed to reconcile archive space: %s", c.redactor.Err(err))
				}
			}
			report(now, min(a.cfg.fileLimit, a.cfg.budget-used))
			nextReport = now.Add(archivePollInterval)
		}

		space := min(a.cfg.fileLimit, a.cfg.budget-used)
		if space > 0 && c.api().IsLoggedIn() {
			delta, found, err := c.archiveOne(ctx, now, space)
			used += delta
			if err != nil && ctx.Err() == nil {
				c.log.Warnf("Failed to process archive queue: %s", c.redactor.Err(err))
			}
			if found && err == nil {
				continue
			}
		}

		report(now, space)
		// Only the SQLite queue stores jobs. The channel coalesces wake-ups.
		select {
		case <-ctx.Done():
			return
		case <-a.wake:
		case <-tick.C:
		}
	}
}

func (c *Client) archiveOne(ctx context.Context, now time.Time, space int64) (spaceChange int64, found bool, err error) {
	j, err := c.store.NextMediaArchiveJob(ctx, now, space, c.archive.cfg.types)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	expired, err := c.store.MediaArchiveLocatorExpired(ctx, j.Locator)
	if err != nil {
		return 0, true, err
	}
	if expired {
		return 0, true, c.store.SetMediaArchiveState(ctx, j, "expired", time.Time{}, j.Attempts)
	}
	if err := c.store.SetMediaArchiveState(ctx, j, "reserved", time.Time{}, j.Attempts); err != nil {
		return 0, true, err
	}

	archive := archiveDownload{job: j}
	downloadErr := archive.download(ctx, c)
	spaceChange = -archive.released
	if err := os.Remove(archiveStagePath(c.store.Dir(), j.ID)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return spaceChange + j.Size, true, fmt.Errorf("remove archive stage: %w", err)
	}
	if ctx.Err() != nil {
		return 0, true, ctx.Err()
	}
	state, retryAt, attempts := "failed", time.Time{}, j.Attempts
	switch {
	case archive.published:
		state = "archived"
		spaceChange += j.Size
	case downloadErr == nil:
		state = "cached"
	case errors.Is(downloadErr, store.ErrMediaArchiveIneligible):
		state = "skipped"
	case isExpiredMediaError(downloadErr):
		state = "expired"
	case j.Attempts == 0 && transientArchiveError(downloadErr):
		state, retryAt, attempts = "queued", time.Now().Add(archiveRetryDelay), 1
	}
	err = c.store.SetMediaArchiveState(ctx, j, state, retryAt, attempts)
	return spaceChange, true, err
}

func transientArchiveError(err error) bool {
	var httpErr whatsmeow.DownloadHTTPError
	var networkErr net.Error
	return errors.Is(err, context.DeadlineExceeded) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, whatsmeow.ErrNotConnected) ||
		errors.As(err, &networkErr) ||
		(errors.As(err, &httpErr) && (httpErr.Response.StatusCode == 429 || httpErr.Response.StatusCode >= 500))
}

// reconcileArchive accounts for files the worker published. An interrupted
// reservation has a unique named stage to clear. A publishing checkpoint
// may already have reached the cache, so verify the bytes before charging it.
func (c *Client) reconcileArchive(ctx context.Context, startup bool) (int64, error) {
	jobs, err := c.store.MediaArchiveReservations(ctx)
	if err != nil {
		return 0, err
	}
	var used int64
	for _, j := range jobs {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		path, err := mediaCachePath(c.store.Dir(), j.ChatJID, j.MessageID, j.Filename)
		if err != nil {
			return 0, err
		}
		if j.State != "archived" {
			if err := os.Remove(archiveStagePath(c.store.Dir(), j.ID)); err != nil && !errors.Is(err, os.ErrNotExist) {
				return 0, err
			}
		}
		owned := false
		if j.State != "reserved" {
			info, err := os.Lstat(path)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return 0, err
			}
			owned = err == nil && info.Mode().IsRegular() && info.Size() == j.Size
			if owned && (startup || j.State == "publishing") {
				owned = validateCachedMedia(path, uint64(j.Size), j.Digest) == nil
			}
		}
		state := "queued"
		if owned {
			state = "archived"
			used += j.Size
		} else if j.State == "archived" {
			// Removing an archive file frees quota without re-queuing it.
			state = "released"
		}
		if state != j.State {
			if err := c.store.SetMediaArchiveState(ctx, j, state, time.Time{}, j.Attempts); err != nil {
				return 0, err
			}
		}
	}
	return used, nil
}

func archiveStageDir(storeDir string) string {
	return filepath.Join(storeDir, ".media-archive-stage")
}

func archiveStagePath(storeDir string, id int64) string {
	return filepath.Join(archiveStageDir(storeDir), strconv.FormatInt(id, 10))
}

type archiveDownload struct {
	job       store.MediaArchiveJob
	published bool
	released  int64
}

func (a *archiveDownload) download(ctx context.Context, c *Client) error {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	j := a.job
	m, err := c.cachedAttachment(j.MessageID, j.ChatJID)
	if err != nil {
		return err
	}
	if m.kind != j.MediaType || m.filename != j.Filename || m.size != uint64(j.Size) {
		return store.ErrMediaArchiveIneligible
	}
	if err := a.check(ctx, c.store, m.digest, m.url, m.path); err != nil {
		return err
	}
	path, err := mediaCachePath(c.store.Dir(), j.ChatJID, j.MessageID, j.Filename)
	if err != nil {
		return err
	}
	if info, err := os.Lstat(path); err == nil {
		if !info.Mode().IsRegular() || validateCachedMedia(path, m.size, m.digest) != nil {
			return store.ErrMediaArchiveIneligible
		}
		return c.refuseDeletedForMe(ctx, j.MessageID, j.ChatJID)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	stage, err := os.OpenFile(archiveStagePath(c.store.Dir(), j.ID), os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer stage.Close()
	if _, err := c.stageVerifiedMedia(ctx, m, stage, false); err != nil {
		return err
	}
	return a.publish(ctx, c, stage.Name(), path, m.url, m.path)
}

func (a *archiveDownload) check(ctx context.Context, s *store.Store, digest []byte, url, directPath string) error {
	locator := archiveLocator(url, directPath)
	if !bytes.Equal(digest, a.job.Digest) || !bytes.Equal(locator[:], a.job.Locator) {
		return store.ErrMediaArchiveIneligible
	}
	ok, err := s.MediaArchiveEligible(ctx, a.job, url, directPath)
	if err != nil {
		return err
	}
	if !ok {
		return store.ErrMediaArchiveIneligible
	}
	return nil
}

func (a *archiveDownload) publish(ctx context.Context, c *Client, stage, destination, url, directPath string) error {
	c.archive.historyMu.Lock()
	defer c.archive.historyMu.Unlock()
	c.mediaPublishMu.Lock()
	defer c.mediaPublishMu.Unlock()

	// An explicit request may have fetched it while we were in flight.
	// Retain the file and leave it outside the archive quota.
	if info, err := os.Lstat(destination); err == nil {
		if info.Mode().IsRegular() && validateCachedMedia(destination, uint64(a.job.Size), a.job.Digest) == nil {
			return nil
		}
		return store.ErrMediaArchiveIneligible
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	released, err := c.store.PublishMediaArchive(ctx, a.job, url, directPath, func() error {
		if err := os.Rename(stage, destination); err != nil {
			return err
		}
		a.published = true
		return nil
	})
	a.released = released
	return err
}
