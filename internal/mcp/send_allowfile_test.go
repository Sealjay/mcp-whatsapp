package mcp

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestSendAllowFileIsReadOnEveryCheck(t *testing.T) {
	path := filepath.Join(t.TempDir(), "access.json")
	s := NewServerWithOptions(nil, nil, Options{SendAllowedFile: path})
	ctx := context.Background()
	allows := func(jid string) bool { return s.sendAllow.Allows(ctx, jid) }
	write := func(body string) {
		t.Helper()
		// Replace by rename, as the writers of this file do.
		if err := os.WriteFile(path+".tmp", []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(path+".tmp", path); err != nil {
			t.Fatal(err)
		}
	}
	const group = "120363000000000001@g.us"

	if allows(sendOK) {
		t.Fatal("missing file must allow nothing")
	}
	write(`{"allowFrom":["` + sendOK + `","junk"],"groups":{"` + group + `":{}},"pending":{"x":{"chatId":"` + sendOther + `"}}}`)
	if !allows(sendOK) || !allows(group) || allows(sendOther) {
		t.Fatal("want listed DM and group only; pending entries are not approvals")
	}
	write(`{"allowFrom":["` + sendOther + `"]}`)
	if allows(sendOK) || !allows(sendOther) {
		t.Fatal("a change must apply without a restart")
	}
	write(`{broken`)
	if allows(sendOther) {
		t.Fatal("broken file must allow nothing")
	}
	if b, err := os.ReadFile(path); err != nil || string(b) != `{broken` {
		t.Fatal("the server must not modify the file")
	}
}
