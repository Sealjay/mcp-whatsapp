package client

import (
	"context"

	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/types"
)

// GetChatName determines the appropriate name for a chat. It checks the
// existing database entry first, then falls back to conversation metadata
// (for history sync), contact store lookups, and finally the JID.
// The conversation parameter is the typed whatsmeow Conversation from a
// history-sync payload; pass nil for live messages.
//
// The cache hit and the lookup start log at Debug: they run for every message.
func (c *Client) GetChatName(jid types.JID, chatJID string, conversation *waHistorySync.Conversation, sender string) string {
	if existing := c.store.FindChatName(chatJID); existing != "" {
		c.log.Debugf("Using existing chat name for %s: %s", c.redactor.JID(chatJID), c.redactor.Body(existing))
		return existing
	}

	var name string

	if jid.Server == "g.us" {
		c.log.Debugf("Getting name for group: %s", c.redactor.JID(chatJID))

		if conversation != nil {
			if dn := conversation.GetDisplayName(); dn != "" {
				name = dn
			} else if cn := conversation.GetName(); cn != "" {
				name = cn
			}
		}

		if name == "" {
			name = c.resolveChatNameFallback(context.Background(), jid, sender)
		}

		c.log.Infof("Using group name for %s: %s", c.redactor.JID(chatJID), c.redactor.Body(name))
	} else {
		c.log.Debugf("Getting name for contact: %s", c.redactor.JID(chatJID))

		name = c.resolveChatNameFallback(context.Background(), jid, sender)

		c.log.Infof("Using contact name for %s: %s", c.redactor.JID(chatJID), c.redactor.Body(name))
	}

	return name
}

// resolveChatNameFallback looks up a chat's name via GetGroupInfo (for
// groups) or the contact store (for DMs), then finally jid.User. Direct chats
// never fall back to the sender because sender may be the paired account.
// This is the shared tail of GetChatName's group and
// contact branches, also used directly by persistSent (which has no
// conversation metadata to check first).
func (c *Client) resolveChatNameFallback(ctx context.Context, jid types.JID, sender string) string {
	if jid.Server == "g.us" {
		if gi, err := c.waClient().GetGroupInfo(ctx, jid); err == nil && gi.Name != "" {
			return gi.Name
		}
		return "Group " + jid.User
	}
	if name := c.store.ContactName(jid.String()); name != "" {
		return name
	}
	if contact, err := c.waClient().Store.Contacts.GetContact(ctx, jid); err == nil {
		if contact.FullName != "" {
			return contact.FullName
		}
		if contact.FirstName != "" {
			return contact.FirstName
		}
	}
	return jid.User
}
