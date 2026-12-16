package store

import (
	"github.com/sealjay/mcp-whatsapp/internal/security"

	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

const sendLedgerKeyFilename = "send-ledger.key"

// Bind the secret on first use, not on boot: an unpaired store must remain empty.
// A different backup's valid-length key would otherwise turn a retry into a new send.
func boundSendLedgerKey(dir string, db *sql.DB) ([32]byte, error) {
	key, err := loadOrCreateSendLedgerKey(dir, db)
	if err != nil {
		return [32]byte{}, err
	}
	digest := sha256.Sum256(key[:])
	if _, err := db.Exec(`INSERT OR IGNORE INTO meta(key,value)
 SELECT 'send_key_digest',? WHERE NOT EXISTS(SELECT 1 FROM idempotent_sends)`, digest[:]); err != nil {
		return [32]byte{}, err
	}
	var saved []byte
	if err := db.QueryRow(`SELECT value FROM meta WHERE key='send_key_digest'`).Scan(&saved); err != nil || !hmac.Equal(saved, digest[:]) {
		return [32]byte{}, errors.New("send-ledger.key does not match this store")
	}
	return key, nil
}

func loadOrCreateSendLedgerKey(dir string, db *sql.DB) ([32]byte, error) {
	path := filepath.Join(dir, sendLedgerKeyFilename)
	if key, err := readSendLedgerKey(path); err == nil {
		return key, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return [32]byte{}, err
	}
	var hasAttempts bool
	if err := db.QueryRow("SELECT EXISTS (SELECT 1 FROM idempotent_sends)").Scan(&hasAttempts); err != nil {
		return [32]byte{}, fmt.Errorf("check send ledger key state: %w", err)
	}
	if hasAttempts {
		return [32]byte{}, errors.New("send-ledger.key is missing while keyed sends exist; refusing keyed sends")
	}
	var key [32]byte
	if _, err := rand.Read(key[:]); err != nil {
		return [32]byte{}, fmt.Errorf("generate send ledger key: %w", err)
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, os.ErrExist) {
		return readSendLedgerKey(path)
	}
	if err != nil {
		return [32]byte{}, fmt.Errorf("create send ledger key: %w", err)
	}
	keep := false
	defer func() {
		_ = file.Close()
		if !keep {
			_ = os.Remove(path)
		}
	}()
	if _, err := file.Write(key[:]); err != nil {
		return [32]byte{}, fmt.Errorf("write send ledger key: %w", err)
	}
	if err := file.Sync(); err != nil {
		return [32]byte{}, fmt.Errorf("sync send ledger key: %w", err)
	}
	if err := file.Close(); err != nil {
		return [32]byte{}, fmt.Errorf("close send ledger key: %w", err)
	}
	keep = true
	return key, nil
}

func readSendLedgerKey(path string) ([32]byte, error) {
	var key [32]byte
	data, err := os.ReadFile(path)
	if err != nil {
		return key, err
	}
	if len(data) != len(key) {
		return key, errors.New("send-ledger.key has an invalid length; refusing keyed sends")
	}
	if err := security.ChmodBestEffort(path, 0o600); err != nil {
		return key, fmt.Errorf("chmod send ledger key: %w", err)
	}
	copy(key[:], data)
	return key, nil
}

// HashSendAttempt keeps the opaque key and request fingerprint out of SQLite
// as keyed hashes. The separate key file lets a copied messages.db resist
// dictionary guesses and must be included in store backups.
func (s *Store) HashSendAttempt(key string, fingerprint [32]byte) ([32]byte, [32]byte, error) {
	secret, err := s.sendLedgerKey()
	if err != nil {
		return [32]byte{}, [32]byte{}, err
	}
	keyMAC := hmac.New(sha256.New, secret[:])
	_, _ = keyMAC.Write([]byte("mcp-whatsapp:client_message_id:v1\x00"))
	_, _ = keyMAC.Write([]byte(key))
	var keyHash [32]byte
	copy(keyHash[:], keyMAC.Sum(nil))
	requestMAC := hmac.New(sha256.New, secret[:])
	_, _ = requestMAC.Write([]byte("mcp-whatsapp:send_message:v1\x00"))
	_, _ = requestMAC.Write(fingerprint[:])
	var requestHash [32]byte
	copy(requestHash[:], requestMAC.Sum(nil))
	return keyHash, requestHash, nil
}
