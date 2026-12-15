package store

import (
	"context"

	"strings"
)

// RepairOwnNumberChatNames replaces direct-chat names that were accidentally
// persisted as the paired account's own phone number. It leaves groups and the
// notes-to-self chat untouched.
func (s *Store) RepairOwnNumberChatNames(ctx context.Context) error {
	ownJID := s.ownDeviceJID(ctx)
	if ownJID == "" {
		return nil
	}
	ownPhone := strings.Split(jidUser(ownJID), ":")[0]
	if ownPhone == "" {
		return nil
	}
	ownFullJID := ownPhone + "@s.whatsapp.net"

	rows, err := s.db.QueryContext(ctx,
		"SELECT jid, name FROM chats WHERE jid LIKE '%@s.whatsapp.net'")
	if err != nil {
		return err
	}
	defer rows.Close()

	type repair struct {
		jid  string
		name string
	}
	var repairs []repair
	for rows.Next() {
		var jid, name string
		if err := rows.Scan(&jid, &name); err != nil {
			return err
		}
		if strings.Split(jidUser(jid), ":")[0] == ownPhone {
			continue
		}
		namePhone := strings.Split(jidUser(name), ":")[0]
		if namePhone != ownPhone && name != ownFullJID {
			continue
		}
		repaired := s.ContactName(jid)
		if repaired == "" {
			repaired = jidUser(jid)
		}
		repairs = append(repairs, repair{jid: jid, name: repaired})
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, r := range repairs {
		if _, err := s.db.ExecContext(ctx,
			"UPDATE chats SET name = ? WHERE jid = ?", r.name, r.jid); err != nil {
			return err
		}
	}
	return nil
}
