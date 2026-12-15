package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"maps"
	"slices"
	"strings"
)

func (s *Store) enrichPage(ctx context.Context, ms []Message, allowed []string) error {
	var jids []string
	for _, m := range ms {
		jids = append(jids, m.ChatJID, m.Sender+"@lid")
	}
	aliases := s.pageAliases(ctx, jids)
	var targets []reactionTarget
	for i := range ms {
		m := &ms[i]
		m.SenderPhone = senderPhone(m.Sender, aliases)
		alias := aliases[m.ChatJID]
		var err error
		m.ReadState, err = readState(*m, alias)
		m.readEvidence = ""
		if err != nil {
			return err
		}
		if m.Revoked {
			continue
		}
		targets = append(targets, reactionTarget{i, m.ChatJID, m.ID})
		if alias != "" && (allowed == nil || slices.Contains(allowed, alias)) {
			targets = append(targets, reactionTarget{i, alias, m.ID})
		}
	}
	rs, err := s.reactionPage(ctx, targets)
	for i, v := range rs {
		ms[i].Reactions = v
	}
	return err
}
func senderPhone(sender string, aliases map[string]string) string {
	key, _, _ := strings.Cut(jidUser(sender), ":")
	if key != "me" && aliases[key+"@lid"] != "" {
		return jidUser(aliases[key+"@lid"])
	}
	return jidUser(sender)
}

// SenderNames resolves only the senders on an unrestricted page. Scoped tools
// never call this method: even a fallback chat name can reveal another chat.
func (s *Store) SenderNames(ctx context.Context, ms []Message) map[string]string {
	users := map[string]string{}
	for _, m := range ms {
		if !m.IsFromMe {
			u, _, _ := strings.Cut(jidUser(m.Sender), ":")
			users[m.Sender] = u
		}
	}
	if len(users) == 0 {
		return nil
	}
	ids := slices.Collect(maps.Keys(users))
	aliases := s.pageAliases(ctx, ids)
	contacts := map[string]string{}
	for id, u := range users {
		switch {
		case strings.HasSuffix(id, "@lid"):
			contacts[id] = aliases[u+"@lid"]
		case !strings.Contains(id, "@") || strings.HasSuffix(id, "@s.whatsapp.net"):
			contacts[id] = u + "@s.whatsapp.net"
		}
	}
	names := s.contactNames(ctx, slices.Collect(maps.Values(contacts)))
	out := map[string]string{}
	for id, key := range contacts {
		if names[key] != "" {
			out[id] = names[key]
			delete(users, id)
		}
	}
	if len(users) == 0 {
		return out
	}
	data, _ := json.Marshal(users)
	for id, name := range queryNames(ctx, s.db, `SELECT key, COALESCE((SELECT NULLIF(name,'') FROM chats WHERE jid=p.key),(SELECT NULLIF(name,'') FROM chats WHERE jid=p.value||'@s.whatsapp.net'),(SELECT name FROM chats WHERE jid LIKE '%'||p.value||'%' LIMIT 1)) FROM json_each(?) p`, string(data)) {
		out[id] = name
	}
	return out
}
func queryNames(ctx context.Context, db *sql.DB, query string, args ...any) map[string]string {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil
	}
	defer rows.Close()
	names := map[string]string{}
	for rows.Next() {
		var id string
		var name sql.NullString
		if rows.Scan(&id, &name) == nil && name.String != "" {
			names[id] = name.String
		}
	}
	return names
}
