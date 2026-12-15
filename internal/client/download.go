package client

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/sealjay/mcp-whatsapp/internal/security"
	"github.com/sealjay/mcp-whatsapp/internal/store"
	"go.mau.fi/whatsmeow"
)

const maxMediaBytes uint64 = 512 << 20

// DownloadResult is the public return value from Download.
type DownloadResult struct {
	Success   bool
	Message   string
	MediaType string
	Filename  string
	Path      string
}

// MediaDownloader implements whatsmeow.DownloadableMessage for cached media.
type MediaDownloader struct {
	URL           string
	DirectPath    string
	MediaKey      []byte
	FileLength    uint64
	FileSHA256    []byte
	FileEncSHA256 []byte
	MediaType     whatsmeow.MediaType
}

func (d *MediaDownloader) GetDirectPath() string    { return d.DirectPath }
func (d *MediaDownloader) GetURL() string           { return d.URL }
func (d *MediaDownloader) GetMediaKey() []byte      { return d.MediaKey }
func (d *MediaDownloader) GetFileLength() uint64    { return d.FileLength }
func (d *MediaDownloader) GetFileSHA256() []byte    { return d.FileSHA256 }
func (d *MediaDownloader) GetFileEncSHA256() []byte { return d.FileEncSHA256 }
func (d *MediaDownloader) GetMediaType() whatsmeow.MediaType {
	return d.MediaType
}

// Download fetches media for a previously-cached message and writes it under
// <StoreDir>/<chat_sanitized>/<hex(message_id)>/<filename>. If outputPath is non-empty, the
// decrypted bytes are additionally placed at that location (validated against
// the configured media root). An outputPath that already holds the verified
// payload is returned without touching the cache or the network; otherwise
// the cache is populated so subsequent calls remain idempotent. Download
// never contacts the phone; see DownloadWithMediaRetry.
func (c *Client) Download(ctx context.Context, messageID, chatJID, outputPath string) DownloadResult {
	return c.download(ctx, messageID, chatJID, outputPath, false)
}

// DownloadWithMediaRetry is Download for an explicit request for one message
// (the download_media tool and media resource reads). When the CDN refuses
// the stored link (403/404/410) it asks the account's own phone once to
// re-upload the media and retries with the returned link. It persists that
// link only after the payload passes validation. Automatic or bulk callers
// use Download, so they never send retry receipts.
func (c *Client) DownloadWithMediaRetry(ctx context.Context, messageID, chatJID, outputPath string) DownloadResult {
	return c.download(ctx, messageID, chatJID, outputPath, true)
}

func (c *Client) download(ctx context.Context, messageID, chatJID, outputPath string, mediaRetry bool) DownloadResult {
	return c.downloadCachedMedia(ctx, messageID, chatJID, outputPath, mediaRetry, nil)
}

// Archive jobs use the same plain download, with a persisted reservation and
// a final privacy check before publishing the verified file.
func (c *Client) downloadCachedMedia(ctx context.Context, messageID, chatJID, outputPath string, mediaRetry bool, archive *archiveDownload) DownloadResult {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()

	// Validate output_path first so a bad path fails the call before any DB
	// or network work. The existing-file check waits until after we have the
	// media metadata it verifies against.
	var resolvedOutput string
	if outputPath != "" {
		var err error
		resolvedOutput, err = c.ValidateOutputPath(outputPath)
		if err != nil {
			return DownloadResult{Success: false, Message: err.Error()}
		}
	}

	// Look up the cached media fields.
	mediaType, filename, url, directPath, mediaKey, fileSHA256, fileEncSHA256, fileLength, err :=
		c.store.GetMediaInfo(messageID, chatJID)
	if errors.Is(err, store.ErrDeletedForMe) {
		return DownloadResult{Success: false, Message: "media unavailable: " + err.Error()}
	}
	if err != nil {
		return DownloadResult{
			Success: false,
			Message: fmt.Sprintf("failed to find message: %v", err),
		}
	}
	if archive != nil {
		if mediaType != archive.job.MediaType || filename != archive.job.Filename || fileLength != uint64(archive.job.Size) {
			return archive.failure(store.ErrMediaArchiveIneligible)
		}
		if err := archive.check(ctx, c.store, fileSHA256, url, directPath); err != nil {
			return archive.failure(err)
		}
	}
	if mediaType == "" {
		return DownloadResult{
			Success: false,
			Message: "not a media message",
		}
	}

	// An existing file at the caller's destination is never replaced. A repeat
	// call whose output is a regular file holding this message's payload
	// (checked against the recorded SHA-256) succeeds straight away. Anything
	// else, including a symlink, may be unrelated, so the call fails without
	// reading through it.
	if resolvedOutput != "" {
		info, statErr := os.Lstat(resolvedOutput)
		switch {
		case statErr == nil:
			if !info.Mode().IsRegular() || len(fileSHA256) == 0 || validateCachedMedia(resolvedOutput, fileLength, fileSHA256) != nil {
				return DownloadResult{Success: false, Message: fmt.Sprintf("output_path already exists and does not hold this media: %s; choose a new path or remove the file", resolvedOutput)}
			}
			if err := c.refuseDeletedForMe(ctx, messageID, chatJID); err != nil {
				return DownloadResult{Success: false, Message: "media unavailable: " + err.Error()}
			}
			return DownloadResult{
				Success:   true,
				Message:   fmt.Sprintf("Successfully downloaded %s media", mediaType),
				MediaType: mediaType,
				Filename:  filename,
				Path:      resolvedOutput,
			}
		case !errors.Is(statErr, os.ErrNotExist):
			return DownloadResult{Success: false, Message: fmt.Sprintf("failed to inspect output_path: %v", statErr)}
		}
	}

	localPath, err := mediaCachePath(c.store.Dir(), chatJID, messageID, filename)
	if err != nil {
		return DownloadResult{Success: false, Message: err.Error()}
	}
	messageDir := filepath.Dir(localPath)
	if err := os.MkdirAll(messageDir, 0o700); err != nil {
		return DownloadResult{Success: false, Message: fmt.Sprintf("failed to create chat directory: %v", err)}
	}

	// Short-circuit if we already have the file in cache. If output_path is
	// set, copy it there from the cache and return the output path instead.
	stat := os.Stat
	if archive != nil {
		stat = os.Lstat
	}
	if info, statErr := stat(localPath); statErr == nil {
		if archive != nil && !info.Mode().IsRegular() {
			return archive.failure(store.ErrMediaArchiveIneligible)
		}
		if err := validateCachedMedia(localPath, fileLength, fileSHA256); err == nil {
			if err := c.refuseDeletedForMe(ctx, messageID, chatJID); err != nil {
				return DownloadResult{Success: false, Message: "media unavailable: " + err.Error()}
			}
			return finalizeDownload(localPath, localPath, resolvedOutput, mediaType, filename)
		} else {
			if archive != nil {
				return archive.failure(store.ErrMediaArchiveIneligible)
			}
			c.log.Warnf("Ignoring invalid cached media for message %s: %s", c.redactor.MsgID(messageID), c.redactor.Err(err))
		}
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return DownloadResult{Success: false, Message: fmt.Sprintf("failed to inspect media cache: %v", statErr)}
	}

	if (url == "" && (mediaType != "sticker" || directPath == "")) || len(mediaKey) == 0 || len(fileSHA256) == 0 || len(fileEncSHA256) == 0 || fileLength == 0 {
		return DownloadResult{Success: false, Message: "incomplete media information for download"}
	}
	if fileLength > maxMediaBytes {
		return DownloadResult{Success: false, Message: fmt.Sprintf("media exceeds download limit of %d bytes", maxMediaBytes)}
	}

	if archive == nil {
		c.log.Infof("Attempting to download media for message %s in chat %s...", c.redactor.MsgID(messageID), c.redactor.JID(chatJID))
	}

	var waMediaType whatsmeow.MediaType
	switch mediaType {
	case "image", "sticker":
		waMediaType = whatsmeow.MediaImage
	case "video":
		waMediaType = whatsmeow.MediaVideo
	case "audio":
		waMediaType = whatsmeow.MediaAudio
	case "document":
		waMediaType = whatsmeow.MediaDocument
	default:
		return DownloadResult{Success: false, Message: fmt.Sprintf("unsupported media type: %s", mediaType)}
	}

	downloader := &MediaDownloader{
		URL:           url,
		DirectPath:    preferredDirectPath(directPath, url),
		MediaKey:      mediaKey,
		FileLength:    fileLength,
		FileSHA256:    fileSHA256,
		FileEncSHA256: fileEncSHA256,
		MediaType:     waMediaType,
	}

	var stage *os.File
	if archive == nil {
		stage, err = os.CreateTemp(messageDir, ".download-*")
	} else {
		stage, err = os.OpenFile(archiveStagePath(c.store.Dir(), archive.job.ID), os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	}
	if err != nil {
		return DownloadResult{Success: false, Message: fmt.Sprintf("failed to stage media: %v", err)}
	}
	if archive == nil {
		defer os.Remove(stage.Name())
	}
	defer stage.Close()
	err = c.fetchMedia(ctx, downloader, stage)
	var retriedDirectPath string
	if err != nil && mediaRetry && isExpiredMediaError(err) {
		// The stored CDN path has expired (typical for history-synced
		// messages) or the CDN dropped the file. Ask the phone to re-upload
		// it, then try once more with the fresh path.
		c.log.Infof("Media link for message %s no longer works (%s)", c.redactor.MsgID(messageID), c.redactor.Err(err))
		newPath, retryErr := c.recoverMediaPath(ctx, messageID, chatJID, mediaKey)
		if retryErr != nil {
			return DownloadResult{Success: false, Message: fmt.Sprintf("failed to download media: %v; asking the phone to re-upload it failed: %v", err, retryErr)}
		}
		downloader.DirectPath = newPath
		retriedDirectPath = newPath
		err = c.fetchMedia(ctx, downloader, stage)
	}
	if err != nil {
		if archive != nil {
			return archive.failure(err)
		}
		return DownloadResult{Success: false, Message: fmt.Sprintf("failed to download media: %v", err)}
	}

	if err := validateCachedMedia(stage.Name(), fileLength, fileSHA256); err != nil {
		return DownloadResult{Success: false, Message: fmt.Sprintf("downloaded media failed validation: %v", err)}
	}
	if err := ctx.Err(); err != nil {
		return DownloadResult{Success: false, Message: fmt.Sprintf("download media: %v", err)}
	}
	if err := stage.Close(); err != nil {
		return DownloadResult{Success: false, Message: fmt.Sprintf("failed to close staged media: %v", err)}
	}
	if archive != nil {
		if err := archive.publish(ctx, c, stage.Name(), localPath, url, directPath); err != nil {
			return archive.failure(err)
		}
		return finalizeDownload(localPath, localPath, "", mediaType, filename)
	}
	if err := c.publishManualMedia(stage.Name(), localPath); err != nil {
		return DownloadResult{Success: false, Message: fmt.Sprintf("failed to save media file: %v", err)}
	}
	if retriedDirectPath != "" {
		if err := c.store.UpdateMediaDirectPath(messageID, chatJID, retriedDirectPath); err != nil {
			c.log.Warnf("Failed to store re-uploaded media path for message %s: %s", c.redactor.MsgID(messageID), c.redactor.Err(err))
		}
	}

	c.log.Infof("Successfully downloaded %s media (%d bytes)", mediaType, fileLength)
	if err := c.refuseDeletedForMe(ctx, messageID, chatJID); err != nil {
		return DownloadResult{Success: false, Message: "media unavailable: " + err.Error()}
	}
	return finalizeDownload(localPath, localPath, resolvedOutput, mediaType, filename)
}

// mediaCachePath follows the established layout used by explicit downloads
// and automatic archive reservations, including restart recovery.
func mediaCachePath(storeDir, chatJID, messageID, filename string) (string, error) {
	storeDir, err := filepath.Abs(storeDir)
	if err != nil {
		return "", fmt.Errorf("resolve store dir: %w", err)
	}
	chatDir := filepath.Clean(filepath.Join(storeDir, strings.ReplaceAll(chatJID, ":", "_")))
	if !strings.HasPrefix(chatDir, storeDir+string(filepath.Separator)) {
		return "", errors.New("invalid chat directory: path escapes store")
	}
	return filepath.Join(chatDir, hex.EncodeToString([]byte(messageID)), security.SafeFilename(filename)), nil
}

func (c *Client) publishManualMedia(stage, destination string) error {
	if c.archive != nil {
		c.archive.publishMu.Lock()
		defer c.archive.publishMu.Unlock()
	}
	return os.Rename(stage, destination)
}

// fetchMedia stages verified media without bringing the CDN response into memory.
func (c *Client) fetchMedia(ctx context.Context, d *MediaDownloader, file *os.File) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	c.mediaOnce.Do(func() { c.mediaSlots = make(chan struct{}, 2) })
	select {
	case c.mediaSlots <- struct{}{}:
		defer func() { <-c.mediaSlots }()
	case <-ctx.Done():
		return ctx.Err()
	}
	if err := resetMediaStage(file); err != nil {
		return err
	}
	if c.downloadMedia != nil {
		data, err := c.downloadMedia(ctx, d)
		if err != nil {
			return err
		}
		if err := validateMediaPayload(data, d.FileLength, d.FileSHA256); err != nil {
			return fmt.Errorf("downloaded media failed validation: %w", err)
		}
		_, err = file.Write(data)
		return err
	}
	wa := c.waClient()
	if wa == nil {
		return errors.New("media downloader is unavailable")
	}
	// CBC adds at most one PKCS#7 block and a 10-byte MAC.
	ctx = context.WithValue(ctx, mediaFetchKey{}, mediaFetch{file: file, limit: int64(d.FileLength) + 26})
	return wa.DownloadToFile(ctx, d, file)
}

type mediaFetchKey struct{}

type mediaFetch struct {
	file  *os.File
	limit int64
}

var errMediaResponseTooLarge = errors.New("media response exceeds the download limit")

func resetMediaStage(file *os.File) error {
	if err := file.Truncate(0); err != nil {
		return err
	}
	_, err := file.Seek(0, io.SeekStart)
	return err
}

type mediaTransport struct{ http.RoundTripper }

func configureMediaDownloads(wa *whatsmeow.Client) {
	wa.SetMediaHTTPClient(&http.Client{Transport: mediaTransport{http.DefaultTransport}})
}

func (t mediaTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := t.RoundTripper.RoundTrip(r)
	fetch, bounded := r.Context().Value(mediaFetchKey{}).(mediaFetch)
	if err != nil || !bounded || resp.StatusCode != http.StatusOK {
		return resp, err
	}
	if resp.ContentLength > fetch.limit {
		_ = resp.Body.Close()
		// Return as a body error to avoid the HTTP client's network retry wrapper.
		resp.Body = &boundedMediaBody{ReadCloser: resp.Body, remaining: -1}
		resp.ContentLength = -1
		return resp, nil
	}
	if err := resetMediaStage(fetch.file); err != nil {
		_ = resp.Body.Close()
		return nil, err
	}
	resp.Body = &boundedMediaBody{ReadCloser: resp.Body, remaining: fetch.limit}
	return resp, nil
}

type boundedMediaBody struct {
	io.ReadCloser
	remaining int64
}

func (b *boundedMediaBody) Read(p []byte) (int, error) {
	if b.remaining < 0 {
		return 0, errMediaResponseTooLarge
	}
	if b.remaining == 0 && len(p) > 0 {
		var probe [1]byte
		n, err := b.ReadCloser.Read(probe[:])
		if n != 0 {
			b.remaining = -1
			return 0, errMediaResponseTooLarge
		}
		return 0, err
	}
	if int64(len(p)) > b.remaining {
		p = p[:b.remaining]
	}
	n, err := b.ReadCloser.Read(p)
	b.remaining -= int64(n)
	return n, err
}

func validateCachedMedia(path string, fileLength uint64, fileSHA256 []byte) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return verifyOpenMedia(f, fileLength, fileSHA256)
}

func verifyOpenMedia(f *os.File, fileLength uint64, fileSHA256 []byte) error {
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if fileLength > 0 && uint64(info.Size()) != fileLength {
		return fmt.Errorf("size mismatch: got %d bytes, want %d", info.Size(), fileLength)
	}
	if len(fileSHA256) > 0 {
		digest := sha256.New()
		if _, err := io.Copy(digest, f); err != nil {
			return err
		}
		if !bytes.Equal(digest.Sum(nil), fileSHA256) {
			return errors.New("SHA-256 mismatch")
		}
	}
	return nil
}

func validateMediaPayload(data []byte, fileLength uint64, fileSHA256 []byte) error {
	if fileLength > maxMediaBytes {
		return fmt.Errorf("media exceeds download limit of %d bytes", maxMediaBytes)
	}
	if uint64(len(data)) > maxMediaBytes {
		return fmt.Errorf("payload exceeds download limit of %d bytes", maxMediaBytes)
	}
	if fileLength > 0 && uint64(len(data)) != fileLength {
		return fmt.Errorf("size mismatch: got %d bytes, want %d", len(data), fileLength)
	}
	if len(fileSHA256) > 0 {
		digest := sha256.Sum256(data)
		if !bytes.Equal(digest[:], fileSHA256) {
			return errors.New("SHA-256 mismatch")
		}
	}
	return nil
}

// finalizeDownload materialises the cached file at resolvedOutput (if set)
// and builds the success DownloadResult. Shared by the cache-hit and
// fresh-download paths in Download, which differ only in the log line
// emitted just before this call.
func finalizeDownload(localPath, absPath, resolvedOutput, mediaType, filename string) DownloadResult {
	returnPath := absPath
	if resolvedOutput != "" {
		if err := placeAtOutput(localPath, resolvedOutput); err != nil {
			return DownloadResult{Success: false, Message: fmt.Sprintf("failed to write output_path: %v", err)}
		}
		returnPath = resolvedOutput
	}
	return DownloadResult{
		Success:   true,
		Message:   fmt.Sprintf("Successfully downloaded %s media", mediaType),
		MediaType: mediaType,
		Filename:  filename,
		Path:      returnPath,
	}
}

// placeAtOutput copies src to dst as an independent file; a hard link would
// let writes through dst modify the cached file. O_EXCL never truncates,
// replaces or follows an existing dst, and a failed copy removes the partial
// file so the caller can retry the same path.
func placeAtOutput(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	if closeErr := out.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		os.Remove(dst)
	}
	return err
}

// preferredDirectPath picks the value handed to whatsmeow as the download's
// DirectPath. New rows carry a stored directPath captured verbatim from the
// media protobuf (including the signed `?ccb=&oh=&oe=&_nc_sid=` CDN auth
// query), which is authoritative. Legacy rows written before the
// direct_path column existed fall back to parsing URL — the same behaviour
// prior daemon builds had.
func preferredDirectPath(stored, url string) string {
	if stored != "" {
		return stored
	}
	return extractDirectPathFromURL(url)
}

// extractDirectPathFromURL turns a CDN URL into the /direct/path/form that
// whatsmeow's Download requires when the URL does not already contain it.
//
// The query string MUST be preserved: whatsmeow builds the request URL as
// `https://<host><directPath>&hash=…&mms-type=…&__wa-mms=`, which assumes
// directPath already ends in `?ccb=…&oh=…&oe=…&_nc_sid=…` (WhatsApp's signed
// CDN auth params). Stripping the query yields a malformed URL and every
// download returns 403.
func extractDirectPathFromURL(url string) string {
	parts := strings.SplitN(url, ".net/", 2)
	if len(parts) < 2 {
		return url
	}
	return "/" + parts[1]
}
