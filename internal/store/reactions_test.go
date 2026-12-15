package store

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestReactionCurrentStateAndChatFlag(t *testing.T) {
	ctx := context.Background()
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	const owner = "15550000001@s.whatsapp.net"
	const chat = "15550000002@s.whatsapp.net"
	if err := s.CheckAccount(ctx, owner, true, false); err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	if err := s.StoreChat(chat, "Synthetic", base.Add(4*time.Minute)); err != nil {
		t.Fatal(err)
	}
	for _, m := range []Message{
		{ID: "incoming", ChatJID: chat, Sender: "15550000002", Content: "visible target", Timestamp: base},
		{ID: "outgoing", ChatJID: chat, Sender: "15550000001", Content: "later preview", Timestamp: base.Add(2 * time.Minute), IsFromMe: true},
	} {
		if err := s.StoreMessage(ctx, m, nil, nil, nil, 0); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.RecordReaction(ctx, owner, chat, "incoming", owner, "❤️", base.Add(time.Minute), "r1"); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordReaction(ctx, owner, chat, "incoming", "15550000003@s.whatsapp.net", "👍", base.Add(time.Minute), "r2"); err != nil {
		t.Fatal(err)
	}
	msgs, err := s.ListMessages(ctx, ListMessagesParams{ChatJID: chat, IncludeContext: false})
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 2 || len(msgs[1].Reactions) != 2 {
		t.Fatalf("messages/reactions = %+v", msgs)
	}
	formatted := s.FormatMessagesList(ctx, []Message{msgs[1]}, false)
	if !strings.Contains(formatted, `[reactions: "❤️" x1 (you), "👍" x1]`) || strings.Contains(formatted, "15550000003") {
		t.Fatalf("reaction output leaked identity or lost summary: %s", formatted)
	}
	chats, err := s.ListChats(ctx, "", 5, 0, true, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(chats) != 1 || chats[0].LastMessage != "later preview" || !chats[0].LastIsFromMe || !chats[0].LastIncomingReactedByMe {
		t.Fatalf("chat preview/flag = %+v", chats)
	}
	chats, err = s.ListChats(ctx, "", 5, 0, false, "")
	if err != nil || len(chats) != 1 || !chats[0].LastIncomingReactedByMe {
		t.Fatalf("flag without preview = %+v, %v", chats, err)
	}

	if err := s.SetChatLabel(ctx, "tag", chat, true); err != nil {
		t.Fatal(err)
	}
	labeled, err := s.ListChatsByLabel(ctx, "tag", 5, 0, false)
	if err != nil || len(labeled) != 1 || !labeled[0].LastIncomingReactedByMe {
		t.Fatalf("label flag = %+v: %v", labeled, err)
	}

	// A newer incoming message with no reaction resets the independent flag.
	if err := s.StoreMessage(ctx, Message{ID: "new-incoming", ChatJID: chat, Sender: "15550000002", Content: "new", Timestamp: base.Add(3 * time.Minute)}, nil, nil, nil, 0); err != nil {
		t.Fatal(err)
	}
	chats, err = s.ListChats(ctx, "", 5, 0, true, "")
	if err != nil || chats[0].LastIncomingReactedByMe {
		t.Fatalf("new incoming flag = %+v, %v", chats, err)
	}

	// Removal wins an equal timestamp and a stale older reaction cannot revive it.
	if err := s.RecordReaction(ctx, owner, chat, "incoming", owner, "", base.Add(time.Minute), "r3"); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordReaction(ctx, owner, chat, "incoming", owner, "❤️", base, "old"); err != nil {
		t.Fatal(err)
	}
	msgs, err = s.ListMessages(ctx, ListMessagesParams{ChatJID: chat, Query: "visible target", IncludeContext: false})
	if err != nil || len(msgs) != 1 || len(msgs[0].Reactions) != 1 || msgs[0].Reactions[0].Emoji != "👍" {
		t.Fatalf("after removal = %+v, %v", msgs, err)
	}
	if _, err := s.MarkDeletedForMe(ctx, chat, "incoming", base.Add(5*time.Minute)); err != nil {
		t.Fatal(err)
	}
	msgs, err = s.ListMessages(ctx, ListMessagesParams{ChatJID: chat, IncludeContext: false})
	if err != nil || len(msgs) != 2 {
		t.Fatalf("hidden reaction target surfaced: %+v, %v", msgs, err)
	}
	if err := s.RecordReaction(ctx, owner, chat, "new-incoming", owner, "😂", base.Add(4*time.Minute), "new-self"); err != nil {
		t.Fatal(err)
	}
	chats, err = s.ListChats(ctx, "", 5, 0, true, "")
	if err != nil || !chats[0].LastIncomingReactedByMe {
		t.Fatalf("new incoming reaction flag = %+v, %v", chats, err)
	}
	if _, err := s.db.ExecContext(ctx, "UPDATE messages SET revoked_at=? WHERE id='new-incoming'", utcTimestampText(base.Add(5*time.Minute))); err != nil {
		t.Fatal(err)
	}
	chats, err = s.ListChats(ctx, "", 5, 0, true, "")
	if err != nil || chats[0].LastIncomingReactedByMe {
		t.Fatalf("revoked message reaction flag = %+v, %v", chats, err)
	}
}

func TestRecordReactionRejectsOtherOwner(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	if err := s.CheckAccount(context.Background(), "15550000001@s.whatsapp.net", true, false); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordReaction(context.Background(), "15550000009@s.whatsapp.net", "15550000002@s.whatsapp.net", "id", "15550000001@s.whatsapp.net", "👍", time.Now(), ""); err == nil {
		t.Fatal("mismatched owner accepted")
	}
}

func TestReactionAliasRemovalWinsAcrossChatForms(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	const owner = "15550000001@s.whatsapp.net"
	const pn = "447700000002@s.whatsapp.net"
	const lid = "99887766@lid"
	if _, err := s.db.ExecContext(ctx, "INSERT INTO meta(key,value) VALUES(?,?)", cacheOwnerKey, owner); err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	for _, chat := range []string{pn, lid} {
		if err := s.StoreChat(chat, "Alias", at); err != nil {
			t.Fatal(err)
		}
		if err := s.StoreMessage(ctx, Message{ID: "shared-id", ChatJID: chat, Sender: "447700000002", Content: "same target", Timestamp: at}, nil, nil, nil, 0); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.RecordReaction(ctx, owner, pn, "shared-id", owner, "👍", at, "old-pn"); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordReaction(ctx, owner, lid, "shared-id", owner, "", at.Add(time.Second), "new-lid-removal"); err != nil {
		t.Fatal(err)
	}
	for _, chat := range []string{pn, lid} {
		msgs, err := s.ListMessages(ctx, ListMessagesParams{ChatJID: chat, Query: "same target", IncludeContext: false})
		if err != nil || len(msgs) != 1 || len(msgs[0].Reactions) != 0 {
			t.Fatalf("alias %s revived stale reaction: %+v, %v", chat, msgs, err)
		}
	}
}

func TestWaitingForReplyAcrossChatAddresses(t *testing.T) {
	s := openTestStore(t)
	ctx := t.Context()
	const me = "15550000001@s.whatsapp.net"
	const pn = "447700000002@s.whatsapp.net"
	const lid = "99887766@lid"
	at := time.Date(2030, 1, 1, 12, 0, 0, 0, time.UTC)
	if _, err := s.db.ExecContext(ctx, "INSERT INTO meta(key,value) VALUES(?,?)", cacheOwnerKey, me); err != nil {
		t.Fatal(err)
	}
	for _, chat := range []string{pn, lid} {
		if err := s.StoreChat(chat, "Split", at); err != nil {
			t.Fatal(err)
		}
	}
	storeText(t, s, pn, "question", "447700000002", "Question", at)
	if err := s.StoreMessage(ctx, Message{ID: "answer", ChatJID: lid, Sender: "15550000001", Content: "Answered", IsFromMe: true, Timestamp: at.Add(time.Minute)}, nil, nil, nil, 0); err != nil {
		t.Fatal(err)
	}
	if err := s.SetChatLabel(ctx, "tag", pn, true); err != nil {
		t.Fatal(err)
	}
	check := func(wantText string, mine, reacted bool) {
		t.Helper()
		chats, err := s.ListChats(ctx, "Split", 2, 0, true, "")
		if err != nil || len(chats) != 2 {
			t.Fatalf("chats: %+v, %v", chats, err)
		}
		got, err := s.GetChat(ctx, pn, true)
		if err != nil || got == nil {
			t.Fatalf("chat: %+v, %v", got, err)
		}
		labels, err := s.ListChatsByLabel(ctx, "tag", 1, 0, true)
		if err != nil || len(labels) != 1 {
			t.Fatalf("label: %+v, %v", labels, err)
		}
		for _, c := range append(chats, *got, labels[0].Chat) {
			if c.LastMessage != wantText || c.LastIsFromMe != mine || c.LastIncomingReactedByMe != reacted {
				t.Fatalf("want %s, mine=%t reacted=%t, got %+v", wantText, mine, reacted, c)
			}
		}
	}
	check("Answered", true, false)
	if err := s.RecordReaction(ctx, me, lid, "question", me, "👍", at, "r"); err != nil {
		t.Fatal(err)
	}
	check("Answered", true, true)
	scoped, err := s.ListChatsIn(ctx, []string{pn}, "", 1, 0, true, "")
	if err != nil || len(scoped) != 1 || scoped[0].LastMessage != "Question" || scoped[0].LastIsFromMe || scoped[0].LastIncomingReactedByMe {
		t.Fatalf("out-of-scope alias: %+v, %v", scoped, err)
	}
	single, err := s.GetChatIn(ctx, []string{pn}, pn, true)
	if err != nil || single == nil || single.LastMessage != "Question" || single.LastIncomingReactedByMe {
		t.Fatalf("out-of-scope get_chat alias: %+v, %v", single, err)
	}
	msgs, err := s.ListMessages(ctx, ListMessagesParams{ChatJIDs: []string{pn}, Query: "Question", IncludeContext: true})
	if err != nil || len(msgs) == 0 {
		t.Fatalf("scoped messages: %+v, %v", msgs, err)
	}
	for _, m := range msgs {
		if len(m.Reactions) != 0 {
			t.Errorf("out-of-scope reaction in list_messages: %+v", m)
		}
	}
	window, err := s.GetMessageContextIn(ctx, "question", 1, 1, []string{pn})
	if err != nil || len(window.Message.Reactions) != 0 {
		t.Errorf("out-of-scope reaction in get_message_context: %+v, %v", window, err)
	}
	storeText(t, s, lid, "new", "447700000002", "Next", at.Add(2*time.Minute))
	check("Next", false, false)
	if _, err := s.MarkDeletedForMe(ctx, lid, "new", at.Add(3*time.Minute)); err != nil {
		t.Fatal(err)
	}
	check("Answered", true, true)
}

func TestReactionLabelUnderUncachedAddress(t *testing.T) {
	s := openTestStore(t)
	ctx := t.Context()
	const me = "15550000001@s.whatsapp.net"
	const lid = "99887766@lid"
	if _, err := s.db.ExecContext(ctx, "INSERT INTO meta(key,value) VALUES(?,?)", cacheOwnerKey, me); err != nil {
		t.Fatal(err)
	}
	if err := s.SetChatLabel(ctx, "tag", lid, true); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordReaction(ctx, me, lid, "b3", me, "👍", time.Now(), "r"); err != nil {
		t.Fatal(err)
	}
	for _, preview := range []bool{true, false} {
		chats, err := s.ListChatsByLabel(ctx, "tag", 5, 0, preview)
		if err != nil || len(chats) != 1 || !chats[0].Cached || chats[0].JID != lid || !chats[0].LastIncomingReactedByMe || (chats[0].LastMessage == "catch up soon") != preview {
			t.Fatalf("alias label with preview=%t: %+v, %v", preview, chats, err)
		}
	}
}
