package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"go.mau.fi/whatsmeow/types"
	"slices"
	"strings"
	"time"
)

// waReader owns reads from the separate, read-only identity database. It
// must never enter the message pool (distinctAlias runs in a SQLite callback).
type waReader struct{ whatsmeowDB *sql.DB }

// ResolveLIDToJID converts a LID-based JID to a standard JID using the
// whatsmeow_lid_map table. If the JID is already in standard format or the
// lookup fails, the original JID is returned.
func (s *waReader) ResolveLIDToJID(jid string) string {
	if !strings.HasSuffix(jid, "@lid") {
		return jid
	}
	if s.whatsmeowDB == nil {
		return jid
	}

	// Strip any device suffix ("123:5@lid"): whatsmeow_lid_map is keyed on
	// the bare LID user, but message senders carry the device ID.
	lid, _, _ := strings.Cut(jidUser(jid), ":")

	var phone string
	err := s.whatsmeowDB.QueryRow("SELECT pn FROM whatsmeow_lid_map WHERE lid = ?", lid).Scan(&phone)
	if err == nil && phone != "" {
		return phone + "@s.whatsapp.net"
	}
	return jid
}

// ResolveJIDToPhone extracts the phone number from
// a WhatsApp JID. Returns empty string if the JID is a group or unresolvable.
func (s *waReader) ResolveJIDToPhone(jid string) string {
	if jid == "" {
		return ""
	}
	if strings.HasSuffix(jid, "@s.whatsapp.net") {
		return jidUser(jid)
	}
	if strings.HasSuffix(jid, "@lid") {
		resolved := s.ResolveLIDToJID(jid)
		if resolved == jid {
			// resolution failed
			return ""
		}
		return strings.TrimSuffix(resolved, "@s.whatsapp.net")
	}
	return ""
}

// contactNameExpr coalesces the whatsmeow_contacts name columns in preference
// order: the saved address-book name first, then push name, first name, and
// business name. NULLIF folds empty strings into NULL so COALESCE skips them.
const contactNameExpr = `COALESCE(NULLIF(full_name,''), NULLIF(push_name,''), NULLIF(first_name,''), NULLIF(business_name,''))`

// ContactName returns the synced address-book name for a JID from the
// whatsmeow_contacts table, or "" when the contact is unknown or the
// whatsmeow store is unavailable. LID JIDs are resolved to phone JIDs first.
func (s *waReader) ContactName(jid string) string {
	if s.whatsmeowDB == nil {
		return ""
	}
	jid = s.ResolveLIDToJID(jid)
	jidUser := strings.Split(jidUser(jid), ":")[0]
	if strings.HasSuffix(jid, "@lid") {
		return ""
	}
	if strings.Contains(jid, "@") && !strings.HasSuffix(jid, "@s.whatsapp.net") {
		return ""
	}
	jid = jidUser + "@s.whatsapp.net"
	var name sql.NullString
	err := s.whatsmeowDB.QueryRow(
		`SELECT `+contactNameExpr+` FROM whatsmeow_contacts WHERE their_jid = ?`, jid).Scan(&name)
	if err != nil || !name.Valid {
		return ""
	}
	return name.String
}

// searchContactNames returns address-book contacts whose name or JID matches
// the LIKE pattern, as a jid -> display-name map. Empty when the whatsmeow
// store is unavailable.
func (s *waReader) searchContactNames(pattern string, jids []string) map[string]string {
	out := map[string]string{}
	if s.whatsmeowDB == nil {
		return out
	}
	filter := ""
	args := []any{pattern, pattern, pattern, pattern, pattern}
	if jids != nil {
		clause, values := inClause("their_jid", jids)
		filter = " AND " + clause
		args = append(args, values...)
	}
	rows, err := s.whatsmeowDB.Query(`
		SELECT their_jid, `+contactNameExpr+` AS name
		FROM whatsmeow_contacts
		WHERE their_jid LIKE '%@s.whatsapp.net'
		  AND (LOWER(full_name) LIKE LOWER(?) OR LOWER(push_name) LIKE LOWER(?)
		    OR LOWER(first_name) LIKE LOWER(?) OR LOWER(business_name) LIKE LOWER(?)
		    OR their_jid LIKE ?)`+filter+`
		LIMIT 50`, args...)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var jid string
		var name sql.NullString
		if err := rows.Scan(&jid, &name); err != nil {
			continue
		}
		if name.Valid && name.String != "" {
			out[jid] = name.String
		}
	}
	return out
}

// PollWireOrigin reads the exact account-owned key recorded by whatsmeow.
func (s *waReader) PollWireOrigin(ctx context.Context, deviceJID, chatJID, messageID string) (string, string, error) {
	if s.whatsmeowDB == nil {
		return "", "", sql.ErrNoRows
	}
	alias, err := s.pollChatAlias(ctx, chatJID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", "", err
	}
	rows, err := s.whatsmeowDB.QueryContext(ctx, `SELECT chat_jid, sender_jid FROM whatsmeow_message_secrets
		WHERE our_jid = ? AND chat_jid IN (?, ?) AND message_id = ? AND length(key) = 32 LIMIT 2`,
		deviceJID, chatJID, alias, messageID)
	if err != nil {
		return "", "", err
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return "", "", err
		}
		return "", "", sql.ErrNoRows
	}
	var chat, sender string
	if err := rows.Scan(&chat, &sender); err != nil {
		return "", "", err
	}
	if rows.Next() {
		return "", "", errors.New("poll has more than one recorded wire identity")
	}
	return chat, sender, rows.Err()
}

// pollChatAlias returns the other address of a phone-number or LID JID (the LID
// of a phone number, or the phone number of a LID). It only trusts the local
// PN/LID map: an unknown mapping is sql.ErrNoRows, which is distinct from a
// database failure (that must not acknowledge pending poll votes, for
// example). Groups and other servers have no alias.
func (s *waReader) pollChatAlias(ctx context.Context, chat string) (string, error) {
	jid, err := types.ParseJID(chat)
	if err != nil {
		return "", err
	}
	if s.whatsmeowDB == nil {
		return "", sql.ErrNoRows
	}
	var query, server string
	switch jid.Server {
	case types.HiddenUserServer:
		query, server = "SELECT pn FROM whatsmeow_lid_map WHERE lid = ?", types.DefaultUserServer
	case types.DefaultUserServer:
		query, server = "SELECT lid FROM whatsmeow_lid_map WHERE pn = ?", types.HiddenUserServer
	default:
		return "", sql.ErrNoRows
	}
	var user string
	if err := s.whatsmeowDB.QueryRowContext(ctx, query, jid.User).Scan(&user); err != nil {
		return "", err
	}
	if user == "" {
		return "", sql.ErrNoRows
	}
	return types.NewJID(user, server).String(), nil
}

// addressBookName returns the best synced contact name for a JID, or "".
func (s *waReader) addressBookName(ctx context.Context, jid string) string {
	if s.whatsmeowDB == nil {
		return ""
	}
	var full, push, biz sql.NullString
	err := s.whatsmeowDB.QueryRowContext(ctx,
		"SELECT full_name, push_name, business_name FROM whatsmeow_contacts WHERE their_jid = ? LIMIT 1", jid).
		Scan(&full, &push, &biz)
	if err != nil {
		return ""
	}
	for _, v := range []sql.NullString{full, biz, push} {
		if v.Valid && v.String != "" {
			return v.String
		}
	}
	return ""
}

func (s *waReader) chatAliases(ctx context.Context, chatJID string) []string {
	var aliases []string
	if resolved := s.ResolveLIDToJID(chatJID); resolved != chatJID {
		aliases = append(aliases, resolved)
	}
	if alias, err := s.pollChatAlias(ctx, chatJID); err == nil && alias != chatJID && !slices.Contains(aliases, alias) {
		aliases = append(aliases, alias)
	}
	return aliases
}

// distinctAlias returns the marker's other address only if both complete mappings
// are valid and disjoint. Never re-enter the message pool from this callback.
func (s *waReader) distinctAlias(marker, candidate string) string {
	if s.whatsmeowDB == nil {
		return ""
	}
	lid, pn := marker, candidate
	if strings.HasSuffix(marker, "@s.whatsapp.net") {
		lid, pn = pn, lid
	}
	if !strings.HasSuffix(lid, "@lid") || !strings.HasSuffix(pn, "@s.whatsapp.net") {
		return ""
	}
	lid, pn = jidUser(lid), jidUser(pn)
	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	var otherLID, otherPN string
	err := s.whatsmeowDB.QueryRowContext(ctx, `SELECT MAX(CASE WHEN pn=?2 THEN lid END), MAX(CASE WHEN lid=?1 THEN pn END)
 FROM whatsmeow_lid_map WHERE lid=?1 OR pn=?2
 HAVING COUNT(*)=2 AND COUNT(DISTINCT lid)=2 AND COUNT(DISTINCT pn)=2`, lid, pn).Scan(&otherLID, &otherPN)
	if err != nil {
		return ""
	}
	for _, user := range []string{lid, pn, otherLID, otherPN} {
		if user == "" || strings.Trim(user, "0123456789") != "" {
			return ""
		}
	}
	if strings.HasSuffix(marker, "@lid") {
		return otherPN + "@s.whatsapp.net"
	}
	return otherLID + "@lid"
}

func (s *waReader) ownDeviceJID(ctx context.Context) string {
	var jid string
	if s.whatsmeowDB != nil {
		_ = s.whatsmeowDB.QueryRowContext(ctx, "SELECT jid FROM whatsmeow_device LIMIT 1").Scan(&jid)
	}
	return jid
}

// pageAliases consults only mappings relevant to this page. Missing or unreadable
// mappings never establish a match (including for receipts and reactions).
func (s *waReader) pageAliases(ctx context.Context, jids []string) map[string]string {
	if s.whatsmeowDB == nil {
		return nil
	}
	users := map[string]bool{}
	for _, jid := range jids {
		if strings.HasSuffix(jid, "@lid") || strings.HasSuffix(jid, "@s.whatsapp.net") {
			u, _, _ := strings.Cut(jidUser(jid), ":")
			users[u] = true
		}
	}
	if len(users) == 0 {
		return nil
	}
	data, _ := json.Marshal(users)
	rows, err := s.whatsmeowDB.QueryContext(ctx, `SELECT lid,pn FROM whatsmeow_lid_map WHERE lid IN (SELECT key FROM json_each(?1)) OR pn IN (SELECT key FROM json_each(?1))`, string(data))
	if err != nil {
		return nil
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var lid, pn string
		if rows.Scan(&lid, &pn) != nil || lid == "" || pn == "" {
			continue
		}
		lid += "@lid"
		pn += "@s.whatsapp.net"
		out[lid], out[pn] = pn, lid
	}
	return out
}
func (s *waReader) contactNames(ctx context.Context, senders []string) map[string]string {
	if s.whatsmeowDB == nil {
		return nil
	}
	clause, args := inClause("their_jid", senders)
	return queryNames(ctx, s.whatsmeowDB, `SELECT their_jid,`+contactNameExpr+` FROM whatsmeow_contacts WHERE `+clause, args...)
}
