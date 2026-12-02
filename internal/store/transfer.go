package store

import "context"

// TransferMediaIdentity gets the digest and size for an exact, visible,
// unrevoked message. Older cache rows can qualify using existing media fields.
func (s *Store) TransferMediaIdentity(ctx context.Context, messageID, chatJID string) ([]byte, uint64, error) {
	var digest []byte
	var size uint64
	err := s.db.QueryRowContext(ctx, `
		SELECT file_sha256, file_length FROM messages
		WHERE id = ? AND chat_jid = ? AND media_type <> '' AND revoked_at IS NULL AND `+visibleMessage,
		messageID, chatJID).Scan(&digest, &size)
	return digest, size, err
}
