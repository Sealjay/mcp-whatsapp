// Package security holds policy-layer helpers used across the MCP bridge:
// path allowlisting for outbound media, filename sanitisation for inbound
// documents, and a log redactor for JIDs and message bodies.
package security

import (
	"errors"
	"os"
	"syscall"

	"fmt"
	"path/filepath"
	"strings"
	"time"
)

// ValidateMediaPath resolves userPath to an absolute, symlink-resolved path
// and returns it if it is equal to, or lives under, allowedRoot. Empty input
// returns "" with no error (the caller treats it as "no media"). Missing
// files and out-of-root paths both return wrapped errors naming the attempted
// path and root so an MCP client can surface them to the user.
func ValidateMediaPath(userPath, allowedRoot string) (string, error) {
	if userPath == "" {
		return "", nil
	}
	abs, err := filepath.Abs(userPath)
	if err != nil {
		return "", fmt.Errorf("invalid media_path %q: %w", userPath, err)
	}
	abs = filepath.Clean(abs)
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", fmt.Errorf("media_path %q not accessible: %w", abs, err)
	}
	rootResolved, err := resolveRoot(allowedRoot)
	if err != nil {
		return "", err
	}
	if err := confine("media_path", resolved, rootResolved); err != nil {
		return "", err
	}
	return resolved, nil
}

// resolveRoot returns allowedRoot absolute, cleaned, and symlink-resolved.
// A root that does not exist yet falls back to its cleaned absolute form.
func resolveRoot(allowedRoot string) (string, error) {
	rootAbs, err := filepath.Abs(allowedRoot)
	if err != nil {
		return "", fmt.Errorf("invalid allowed root %q: %w", allowedRoot, err)
	}
	rootAbs = filepath.Clean(rootAbs)
	rootResolved, err := filepath.EvalSymlinks(rootAbs)
	if err != nil {
		return rootAbs, nil
	}
	return rootResolved, nil
}

// confine rejects resolved paths that are neither root itself nor under it;
// field names the offending parameter in the error.
func confine(field, resolved, root string) error {
	if resolved != root && !strings.HasPrefix(resolved, root+string(filepath.Separator)) {
		return fmt.Errorf("%s %q is outside allowed root %q; set WHATSAPP_MCP_MEDIA_ROOT or place the file under that root", field, resolved, root)
	}
	return nil
}

// ValidateOutputPath is the sister of ValidateMediaPath for files that do
// not yet exist. The caller (download_media) is asking us to *create* a file
// at userPath; only the parent directory has to exist on disk. We resolve
// the parent via EvalSymlinks, then re-anchor the basename and confine the
// whole thing inside allowedRoot. Symlinked parents that point outside the
// root are rejected the same way ValidateMediaPath rejects symlinked files.
func ValidateOutputPath(userPath, allowedRoot string) (string, error) {
	if userPath == "" {
		return "", fmt.Errorf("output_path is required when provided")
	}
	abs, err := filepath.Abs(userPath)
	if err != nil {
		return "", fmt.Errorf("invalid output_path %q: %w", userPath, err)
	}
	abs = filepath.Clean(abs)
	parent := filepath.Dir(abs)
	resolvedParent, err := filepath.EvalSymlinks(parent)
	if err != nil {
		return "", fmt.Errorf("output_path parent directory %q not accessible: %w", parent, err)
	}
	resolved := filepath.Join(resolvedParent, filepath.Base(abs))

	rootResolved, err := resolveRoot(allowedRoot)
	if err != nil {
		return "", err
	}
	if err := confine("output_path", resolved, rootResolved); err != nil {
		return "", err
	}
	return resolved, nil
}

// SafeFilename returns filepath.Base(raw) unless the base is one of the
// degenerate values that could escape a join or hit special-case behaviour
// ("", ".", "..", "/", or contains a null byte), in which case it returns
// a timestamped fallback of the form "document_YYYYMMDD_HHMMSS". Matches
// the old whatsapp-bridge behaviour.
func SafeFilename(raw string) string {
	if filename := SafeFilenameOr(raw, ""); filename != "" {
		return filename
	}
	return fallbackFilename()
}

// SafeFilenameOr sanitises an observed filename and uses a caller-supplied
// safe basename when no valid filename is available.
func SafeFilenameOr(raw, fallback string) string {
	if strings.ContainsRune(raw, '\x00') {
		return fallback
	}
	base := filepath.Base(raw)
	switch base {
	case "", ".", "..", "/":
		return fallback
	}
	sanitised := strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || r == '/' || r == '\\' {
			return '_'
		}
		return r
	}, base)
	if strings.TrimSpace(sanitised) == "" {
		return fallback
	}
	return sanitised
}

func fallbackFilename() string {
	return "document_" + time.Now().UTC().Format("20060102_150405")
}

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
