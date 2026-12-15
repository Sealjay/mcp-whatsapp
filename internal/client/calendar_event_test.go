package client

import (
	"context"
	"math"
	"strings"
	"testing"
	"time"

	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/util/gcmutil"
	"go.mau.fi/whatsmeow/util/hkdfutil"
	"google.golang.org/protobuf/proto"

	"github.com/sealjay/mcp-whatsapp/internal/ratelimit"
	"github.com/sealjay/mcp-whatsapp/internal/store"
)

var eventStart = time.Date(2030, 6, 1, 18, 0, 0, 0, time.UTC)

func eventMsg(name string, start int64, cancelled bool) *waProto.Message {
	return &waProto.Message{EventMessage: &waProto.EventMessage{
		Name:       proto.String(name),
		StartTime:  proto.Int64(start),
		IsCanceled: proto.Bool(cancelled),
		Location:   &waProto.LocationMessage{Name: proto.String("The Anchor")},
	}}
}

func listedEvents(t *testing.T, s *store.Store) []store.CachedCalendarEvent {
	t.Helper()
	listed, err := s.ListCalendarEvents(context.Background(), store.ListCalendarEventsParams{})
	if err != nil {
		t.Fatalf("ListCalendarEvents: %v", err)
	}
	return listed
}

func TestCreateEvent_SendsAndCaches(t *testing.T) {
	c, sent := newOfflinePairedClient(t, nil)
	start := time.Now().Add(48 * time.Hour).Truncate(time.Second)
	end := start.Add(2 * time.Hour)
	r := c.CreateEvent(context.Background(), "447700000001", store.CalendarEvent{
		Name: "Dinner", Description: "Bring wine", Location: "The Anchor",
		StartTime: &start, EndTime: &end, ExtraGuestsAllowed: true,
	})
	if !r.Success || r.ID != "SENT-1" {
		t.Fatalf("CreateEvent = %+v", r)
	}
	msg := (*sent)[0].msg
	em := msg.GetEventMessage()
	if em.GetName() != "Dinner" || em.GetDescription() != "Bring wine" || em.GetLocation().GetName() != "The Anchor" ||
		em.GetStartTime() != start.Unix() || em.GetEndTime() != end.Unix() || !em.GetExtraGuestsAllowed() {
		t.Errorf("sent event = %v", em)
	}
	if n := len(msg.GetMessageContextInfo().GetMessageSecret()); n != 32 {
		t.Errorf("message secret is %d bytes, want 32", n)
	}

	listed := listedEvents(t, c.store)
	if len(listed) != 1 || listed[0].MessageID != "SENT-1" || !listed[0].IsFromMe ||
		listed[0].Name != "Dinner" || !listed[0].StartTime.Equal(start) || !listed[0].EndTime.Equal(end) {
		t.Errorf("listed = %+v", listed)
	}
}

func TestEventOfflineWalkthrough(t *testing.T) {
	c, _ := newOfflinePairedClient(t, nil)
	ctx := context.Background()
	start := time.Date(2035, 6, 1, 19, 0, 0, 0, time.FixedZone("BST", 3600))
	r := c.CreateEvent(ctx, "447700000001", store.CalendarEvent{Name: "Dinner", StartTime: &start})
	if !r.Success {
		t.Fatalf("create: %+v", r)
	}
	chat := "447700000001@s.whatsapp.net"
	list := func() []store.CachedCalendarEvent {
		got, err := c.store.ListCalendarEvents(ctx, store.ListCalendarEventsParams{ChatJID: chat})
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	got := list()
	if len(got) != 1 || got[0].StartTime.Format(time.RFC3339) != "2035-06-01T18:00:00Z" {
		t.Fatalf("list: %+v", got)
	}
	if ok, err := c.store.ApplyCalendarEventEdit(ctx, chat, r.ID, store.Author{FromMe: true}, "[event cancelled] Dinner", store.CalendarEvent{Name: "Dinner", StartTime: got[0].StartTime, Cancelled: true}, time.Now()); err != nil || !ok {
		t.Fatalf("cancel: %v, %v", ok, err)
	}
	if got = list(); len(got) != 1 || !got[0].Cancelled {
		t.Fatalf("cancelled: %+v", got)
	}
	if ok, err := c.store.ApplyRevoke(ctx, chat, r.ID, store.Author{FromMe: true}, time.Now()); err != nil || !ok {
		t.Fatalf("delete: %v, %v", ok, err)
	}
	if got = list(); got == nil || len(got) != 0 {
		t.Fatalf("empty: %+v", got)
	}
}

func TestCreateEvent_RejectsInvalidInput(t *testing.T) {
	c, sent := newOfflinePairedClient(t, nil)
	past, future := time.Now().Add(-time.Hour), time.Now().Add(time.Hour)
	sameSecond := future.Truncate(time.Second).Add(900 * time.Millisecond)
	fractionalStart := future.Truncate(time.Second).Add(100 * time.Millisecond)
	for name, tc := range map[string]struct {
		event store.CalendarEvent
		want  string
	}{
		"blank name":       {store.CalendarEvent{Name: " ", StartTime: &future}, "name"},
		"no start":         {store.CalendarEvent{Name: "x"}, "start time"},
		"start in past":    {store.CalendarEvent{Name: "x", StartTime: &past}, "future"},
		"end before start": {store.CalendarEvent{Name: "x", StartTime: &future, EndTime: &past}, "end time"},
		"same wire second": {store.CalendarEvent{Name: "x", StartTime: &fractionalStart, EndTime: &sameSecond}, "end time"},
	} {
		t.Run(name, func(t *testing.T) {
			r := c.CreateEvent(context.Background(), "447700000001", tc.event)
			if r.Success || !strings.Contains(r.Message, tc.want) {
				t.Errorf("CreateEvent = %+v, want an error containing %q", r, tc.want)
			}
		})
	}
	if len(*sent) != 0 {
		t.Errorf("sent %d messages, want none", len(*sent))
	}
}

func TestCreateEvent_GoesThroughRateLimiter(t *testing.T) {
	c, sent := newOfflinePairedClient(t, ratelimit.New(ratelimit.DefaultConfig()))
	start := time.Now().Add(time.Hour)
	assertRateLimited(t, sent, func(ctx context.Context) SendResult {
		return c.CreateEvent(ctx, "447700000001", store.CalendarEvent{Name: "Dinner", StartTime: &start})
	})
}

func TestHandleMessage_Event(t *testing.T) {
	c, s := newEditTestClient(t)
	liveMsg(c, groupJID, bobLID, false, "ev-1", liveTS, eventMsg("Dinner", eventStart.Unix(), false))
	// A start time RFC 3339 cannot express must not lose the message.
	liveMsg(c, groupJID, aliceJID, false, "ev-bad", liveTS, eventMsg("Odd", math.MaxInt64, false))

	if r := mustCached(t, s, groupJID, "ev-1"); r.content != "[event] Dinner" {
		t.Errorf("content = %q", r.content)
	}
	if r := mustCached(t, s, groupJID, "ev-bad"); r.content != "[event] Odd" {
		t.Errorf("content = %q", r.content)
	}
	listed := listedEvents(t, s)
	if len(listed) != 1 || listed[0].Sender != bobJID.User || listed[0].ChatName != "Project Team" ||
		listed[0].Location != "The Anchor" || !listed[0].StartTime.Equal(eventStart) {
		t.Errorf("listed = %+v", listed)
	}
}

func TestHandleHistorySync_Event(t *testing.T) {
	c, s := newEditTestClient(t)
	chat := aliceJID.String()
	runHistorySync(c, chat, historyMsg(historyKey(chat, "ev-1", false, ""), &waProto.Message{
		EphemeralMessage: &waProto.FutureProofMessage{Message: eventMsg("Dinner", eventStart.Unix(), false)},
	}))
	if listed := listedEvents(t, s); len(listed) != 1 || listed[0].Name != "Dinner" {
		t.Errorf("listed = %+v", listed)
	}
}

type historyEventSecrets struct {
	fakeSecrets
	saved bool
}

func (s *historyEventSecrets) PutMessageSecret(_ context.Context, _, sender types.JID, _ types.MessageID, secret []byte) error {
	s.secret, s.sender, s.saved = secret, sender, true
	return nil
}

func TestHandleHistorySync_EventCancellationBeforeOriginal(t *testing.T) {
	c, s := newEditTestClient(t)
	secrets := &historyEventSecrets{}
	c.wa.Store.MsgSecrets = secrets
	secret := []byte("0123456789abcdef0123456789abcdef")
	key := hkdfutil.SHA256(secret, nil, []byte("ev-1"+aliceJID.String()+aliceJID.String()+"Event Edit"), 32)
	iv := []byte("123456789012")
	plaintext, err := proto.Marshal(eventMsg("Dinner", eventStart.Unix(), true))
	if err != nil {
		t.Fatal(err)
	}
	payload, err := gcmutil.Encrypt(key, iv, plaintext, nil)
	if err != nil {
		t.Fatal(err)
	}
	chat := groupJID.String()
	edit := historyMsg(historyKey(chat, "cancel", false, aliceJID.String()), &waProto.Message{SecretEncryptedMessage: &waE2E.SecretEncryptedMessage{
		TargetMessageKey: participantKey(groupJID, aliceJID, "ev-1"), EncPayload: payload, EncIV: iv, SecretEncType: waE2E.SecretEncryptedMessage_EVENT_EDIT.Enum(),
	}})
	original := historyMsg(historyKey(chat, "ev-1", false, aliceJID.String()), eventMsg("Dinner", eventStart.Unix(), false))
	original.Message.MessageSecret = secret
	runHistorySync(c, chat, edit)
	if got := listedEvents(t, s); len(got) != 0 {
		t.Fatalf("edit has no visible original yet: %+v", got)
	}
	dir := s.Dir()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	c = newHistoryTestClient(t, s)
	c.wa.Store.MsgSecrets = secrets
	runHistorySync(c, chat, original)
	listed := listedEvents(t, s)
	if !secrets.saved || len(listed) != 1 || !listed[0].Cancelled {
		t.Fatalf("saved %v, listed %+v", secrets.saved, listed)
	}
	if pending, err := s.PendingCalendarEventEdits(t.Context(), c.cacheOwnerJID(), chat); err != nil || len(pending) != 0 {
		t.Fatalf("completed edit remains pending: %d, %v", len(pending), err)
	}
}

func TestHandleMessage_EventEdit(t *testing.T) {
	c, s := newEditTestClient(t)
	secret := []byte("0123456789abcdef0123456789abcdef")
	c.wa.Store.MsgSecrets = fakeSecrets{secret: secret, sender: aliceJID}
	original := eventMsg("Dinner", eventStart.Unix(), false)
	liveMsg(c, groupJID, aliceJID, false, "ev-1", liveTS, original)

	edit := func(editor, targetChat types.JID, id string, at time.Time, content *waProto.Message) {
		t.Helper()
		key := hkdfutil.SHA256(secret, nil, []byte("ev-1"+aliceJID.String()+editor.String()+"Event Edit"), 32)
		iv := []byte("123456789012")
		plaintext, err := proto.Marshal(content)
		if err != nil {
			t.Fatal(err)
		}
		payload, err := gcmutil.Encrypt(key, iv, plaintext, nil)
		if err != nil {
			t.Fatal(err)
		}
		liveMsg(c, groupJID, editor, false, id, at, &waProto.Message{
			SecretEncryptedMessage: &waE2E.SecretEncryptedMessage{
				TargetMessageKey: participantKey(targetChat, aliceJID, "ev-1"),
				EncPayload:       payload,
				EncIV:            iv,
				SecretEncType:    waE2E.SecretEncryptedMessage_EVENT_EDIT.Enum(),
			},
		})
	}

	edit(carolJID, groupJID, "edit-carol", liveTS.Add(time.Minute), eventMsg("Hijacked", eventStart.Unix(), false))
	edit(aliceJID, types.NewJID("654321", types.GroupServer), "edit-wrong-chat", liveTS.Add(time.Minute), eventMsg("Cross-chat", eventStart.Unix(), false))
	if listed := listedEvents(t, s); len(listed) != 1 || listed[0].Name != "Dinner" {
		t.Fatalf("someone else's edit changed the event: %+v", listed)
	}

	later := eventStart.Add(time.Hour)
	edit(aliceJID, groupJID, "edit-alice", liveTS.Add(2*time.Minute), eventMsg("Late dinner", later.Unix(), true))
	edit(aliceJID, groupJID, "edit-stale", liveTS.Add(time.Minute), eventMsg("Stale", eventStart.Unix(), false))
	// Delivering the original again must not undo the edit.
	liveMsg(c, groupJID, aliceJID, false, "ev-1", liveTS, original)

	listed := listedEvents(t, s)
	if len(listed) != 1 || listed[0].Name != "Late dinner" || !listed[0].Cancelled || !listed[0].StartTime.Equal(later) {
		t.Errorf("listed = %+v", listed)
	}
	if r := mustCached(t, s, groupJID, "ev-1"); r.content != "[event cancelled] Late dinner" || !r.edited {
		t.Errorf("cached row = %+v", r)
	}
}

func TestTimedGroupEvent(t *testing.T) {
	c, sent := newOfflinePairedClient(t, nil)
	start := time.Now().Add(time.Hour)
	send := func() SendResult {
		return c.CreateEvent(t.Context(), groupJID.String(), store.CalendarEvent{Name: "Fixture", StartTime: &start})
	}
	stub(c).groupInfo = func(context.Context, types.JID) (*types.GroupInfo, error) { return nil, nil }
	if got := send(); got.Success || len(*sent) != 0 {
		t.Fatalf("unverified timer: %+v", got)
	}
	stub(c).groupInfo = func(context.Context, types.JID) (*types.GroupInfo, error) {
		return &types.GroupInfo{GroupEphemeral: types.GroupEphemeral{IsEphemeral: true, DisappearingTimer: 86400}}, nil
	}
	if got := send(); !got.Success || len(*sent) != 1 || (*sent)[0].msg.GetEventMessage().GetContextInfo().GetExpiration() != 86400 {
		t.Fatalf("verified timer: %+v", got)
	}
}
