package client

import (
	"context"
	"time"

	wmstore "go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

func readUser(jid types.JID) bool {
	return jid.User != "" && (jid.Server == types.DefaultUserServer || jid.Server == types.HiddenUserServer)
}

func readChat(jid types.JID) bool {
	return readUser(jid) || (jid.User != "" && jid.Server == types.GroupServer)
}

func (c *Client) handleReadReceipt(device *wmstore.Device, receipt *events.Receipt) {
	if (receipt.Type != types.ReceiptTypeRead && receipt.Type != types.ReceiptTypeReadSelf) ||
		!readChat(receipt.Chat) || !readUser(receipt.Sender) {
		return
	}
	owner, err := storeAccount(device, true)
	if err != nil {
		return
	}
	resolve := func(jid types.JID) string { return c.store.ResolveLIDToJID(jid.ToNonAD().String()) }
	isOwn := func(jid types.JID) bool {
		return sameUser(jid, device.GetLID()) || resolve(jid) == owner
	}

	reader := resolve(receipt.Sender)
	if isOwn(receipt.Sender) || isOwn(receipt.SenderAlt) {
		// Explicitly check the reader: grouped receipts fill Sender after the
		// SDK has populated IsFromMe.
		c.recordReadEvidence(context.Background(), owner, receipt.Chat, owner, false, receipt.MessageIDs)
		return
	}
	if receipt.Type != types.ReceiptTypeRead || receipt.IsFromMe ||
		(!receipt.MessageSender.IsEmpty() && !isOwn(receipt.MessageSender)) {
		return
	}
	if receipt.Chat.Server != types.GroupServer && reader != resolve(receipt.Chat) {
		return
	}
	// An unresolved LID could be ours until we know our account's LID.
	if receipt.Sender.Server == types.HiddenUserServer && device.GetLID().IsEmpty() &&
		reader == receipt.Sender.ToNonAD().String() && receipt.SenderAlt.Server != types.DefaultUserServer {
		return
	}
	c.recordReadEvidence(context.Background(), owner, receipt.Chat, reader, true, receipt.MessageIDs)
}

func (c *Client) sendReadBatch(ctx context.Context, device *wmstore.Device, chat, sender types.JID, ids []types.MessageID,
	send func(context.Context, []types.MessageID, time.Time, types.JID, types.JID, ...types.ReceiptType) error,
) error {
	owner, _ := storeAccount(device, true)
	if err := send(ctx, ids, time.Now(), chat, sender); err != nil {
		return err
	}
	if readChat(chat) && owner != "" && (chat.Server != types.GroupServer || readUser(sender)) {
		c.recordReadEvidence(ctx, owner, chat, owner, false, ids)
	}
	return nil
}

func (c *Client) recordReadEvidence(ctx context.Context, owner string, chat types.JID, reader string, fromMe bool, ids []types.MessageID) {
	if len(ids) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := c.store.RecordMessageReads(ctx, owner, chat.ToNonAD().String(), reader, fromMe, ids); err != nil {
		c.log.Warnf("Could not cache WhatsApp read evidence")
	}
}
