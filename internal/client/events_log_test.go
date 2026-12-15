package client

import (
	"bytes"
	"strings"
	"testing"
	"time"

	waBinary "go.mau.fi/whatsmeow/binary"
	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"

	"github.com/sealjay/mcp-whatsapp/internal/security"
)

// Identifiers and content that must never reach non-debug logs.
const (
	logTestDMUser      = "447700900123"
	logTestDMJID       = logTestDMUser + "@s.whatsapp.net"
	logTestDMName      = "Alice Example"
	logTestGroupUser   = "120363000000000042"
	logTestGroupJID    = logTestGroupUser + "@g.us"
	logTestGroupName   = "Secret Project Group"
	logTestDocName     = "Alice passport scan.pdf"
	logTestMessageBody = "meet at the usual place"
)

// newLogCapturingClient returns a client whose logger writes every level,
// including Debug, into the returned buffer.
func newLogCapturingClient(t *testing.T, debug bool) (*Client, *bytes.Buffer) {
	t.Helper()
	s := newTestStoreWithLIDMap(t, nil)
	var buf bytes.Buffer
	return &Client{
		store:    s,
		log:      &stderrLogger{out: &buf, mod: "test", min: logLevelToInt["DEBUG"]},
		redactor: &security.Redactor{Debug: debug},
	}, &buf
}

// driveNameResolution exercises GetChatName's cache-hit path (a direct chat)
// and its history-sync path (a group named by the conversation metadata).
// Neither path touches the nil whatsmeow client.
func driveNameResolution(t *testing.T, c *Client) {
	t.Helper()
	if err := c.store.StoreChat(logTestDMJID, logTestDMName, time.Now()); err != nil {
		t.Fatalf("seed chat: %v", err)
	}
	if got := c.GetChatName(types.NewJID(logTestDMUser, types.DefaultUserServer), logTestDMJID, nil, ""); got != logTestDMName {
		t.Fatalf("GetChatName(DM) = %q, want %q", got, logTestDMName)
	}
	conv := &waHistorySync.Conversation{
		ID:          proto.String(logTestGroupJID),
		DisplayName: proto.String(logTestGroupName),
	}
	if got := c.GetChatName(types.NewJID(logTestGroupUser, types.GroupServer), logTestGroupJID, conv, ""); got != logTestGroupName {
		t.Fatalf("GetChatName(group) = %q, want %q", got, logTestGroupName)
	}
}

// driveDocumentMessage feeds handleMessage a live document message in the
// seeded direct chat.
func driveDocumentMessage(t *testing.T, c *Client) {
	t.Helper()
	chat := types.NewJID(logTestDMUser, types.DefaultUserServer)
	c.handleMessage(&events.Message{
		Info: types.MessageInfo{
			MessageSource: types.MessageSource{Chat: chat, Sender: chat},
			ID:            "log-doc-1",
			Timestamp:     time.Date(2026, 2, 1, 10, 0, 0, 0, time.UTC),
		},
		Message: &waProto.Message{
			DocumentMessage: &waProto.DocumentMessage{FileName: proto.String(logTestDocName)},
		},
	})
	c.handleMessage(&events.Message{
		Info: types.MessageInfo{
			MessageSource: types.MessageSource{Chat: chat, Sender: chat},
			ID:            "log-text-1",
			Timestamp:     time.Date(2026, 2, 1, 10, 1, 0, 0, time.UTC),
		},
		Message: &waProto.Message{Conversation: proto.String(logTestMessageBody)},
	})
}

func assertLogExcludes(t *testing.T, logs string, values ...string) {
	t.Helper()
	for _, v := range values {
		if strings.Contains(logs, v) {
			t.Errorf("log output contains %q:\n%s", v, logs)
		}
	}
}

func assertLogIncludes(t *testing.T, logs string, values ...string) {
	t.Helper()
	for _, v := range values {
		if !strings.Contains(logs, v) {
			t.Errorf("log output is missing %q:\n%s", v, logs)
		}
	}
}

func TestEventLogs_RedactNamesAndJIDs(t *testing.T) {
	c, buf := newLogCapturingClient(t, false)
	driveNameResolution(t, c)
	driveDocumentMessage(t, c)
	logs := buf.String()

	assertLogExcludes(t, logs,
		logTestDMUser, logTestDMName,
		logTestGroupUser, logTestGroupName,
		logTestDocName, "Alice", logTestMessageBody,
	)
	// The redacted forms keep the lines useful.
	assertLogIncludes(t, logs,
		"Using existing chat name for …0123: [13B: text]",
		"Using group name for …0042: [20B: text]",
		"[document: [23B: text]]",
	)
}

func TestEventLogs_DebugShowsNames(t *testing.T) {
	c, buf := newLogCapturingClient(t, true)
	driveNameResolution(t, c)
	driveDocumentMessage(t, c)
	logs := buf.String()

	assertLogIncludes(t, logs,
		logTestDMName, logTestGroupName,
		logTestDocName, logTestMessageBody,
	)
	// Phone-number-shaped JID user parts stay masked even in debug mode
	// (Redactor.JID treats long group IDs the same way).
	assertLogExcludes(t, logs, logTestDMUser, logTestGroupUser)
	assertLogIncludes(t, logs, "*****00123@s.whatsapp.net", "*****00042@g.us")
}

func TestUnavailableMessageWarnings(t *testing.T) {
	c, _ := newEditTestClient(t)
	var buf bytes.Buffer
	c.log = &stderrLogger{out: &buf, mod: "test"}
	c.wa = newWAClient(c.wa.Store, c.log, c.redactor, false)
	c.StartEventHandler()
	if c.wa.AutomaticMessageRerequestFromPhone {
		t.Fatal("automatic account-wide recovery enabled")
	}
	// Exercise the library warning, event and failed acknowledgement offline.
	c.wa.SynchronousAck = true
	wa := c.wa.DangerousInternals()
	info := &types.MessageInfo{MessageSource: types.MessageSource{Chat: aliceJID, Sender: aliceJID}, ID: "message-id", Timestamp: liveTS}
	wa.DecryptMessages(t.Context(), info, &waBinary.Node{
		Tag:     "message",
		Attrs:   waBinary.Attrs{"id": info.ID, "from": aliceJID},
		Content: []waBinary.Node{{Tag: "unavailable", Attrs: waBinary.Attrs{"type": "raw-type"}}},
	})
	wa.DispatchEvent(&events.UndecryptableMessage{})
	assertLogIncludes(t, buf.String(), "unavailable on this device", "could not be decrypted", "Failed to send acknowledgement", "not connected")
	assertLogExcludes(t, buf.String(), "raw-type", info.ID, aliceJID.User, "resend")
}

func TestPhoneResponseWarnings(t *testing.T) {
	c, _ := newEditTestClient(t)
	var buf bytes.Buffer
	wa := newWAClient(c.wa.Store, &stderrLogger{out: &buf, mod: "test", min: logLevelToInt["WARN"]}, c.redactor, false)
	wa.DangerousInternals().HandlePlaceholderResendResponse(&waProto.PeerDataOperationRequestResponseMessage{
		StanzaID:                proto.String("private-request-id"),
		PeerDataOperationResult: []*waProto.PeerDataOperationRequestResponseMessage_PeerDataOperationResult{{}},
	})
	// The peer acknowledgement runs asynchronously in whatsmeow.
	wa.Log.Warnf("Failed to send acknowledgement for protocol message %s: %v", "private-envelope-id", "offline")
	assertLogExcludes(t, buf.String(), "private-request-id", "private-envelope-id")
	assertLogIncludes(t, buf.String(), "Invalid phone resend response", "Failed to send acknowledgement: offline")
}
