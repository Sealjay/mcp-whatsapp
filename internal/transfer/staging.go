package transfer

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/sealjay/mcp-whatsapp/internal/security"
)

const uploadStagePrefix = "upload-"

// PrepareUploadStaging clears interrupted uploads for this store. Call it
// while holding the store lock, before accepting any upload requests.
func PrepareUploadStaging(mediaRoot, storeDir string) (string, error) {
	resolvedStore, err := filepath.EvalSymlinks(storeDir)
	if err != nil {
		return "", err
	}
	resolvedStore, err = filepath.Abs(resolvedStore)
	if err != nil {
		return "", err
	}
	id := sha256.Sum256([]byte(resolvedStore))
	dir := filepath.Join(mediaRoot, ".whatsapp-transfer-"+hex.EncodeToString(id[:16]))
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return "", err
	}
	if info, err := os.Lstat(dir); err != nil || !info.IsDir() {
		return "", errors.New("transfer staging path must be a directory")
	}
	if err := security.ChmodBestEffort(dir, 0o700); err != nil {
		return "", err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return "", err
	}
	defer root.Close()
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return "", err
	}
	for _, entry := range entries {
		if entry.IsDir() && strings.HasPrefix(entry.Name(), uploadStagePrefix) {
			if err := root.RemoveAll(entry.Name()); err != nil {
				return "", err
			}
		}
	}
	return dir, nil
}
