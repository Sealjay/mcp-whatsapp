package client

import (
	"context"
	"errors"
	"testing"

	"go.mau.fi/whatsmeow/types"

	"github.com/sealjay/mcp-whatsapp/internal/store"
)

func TestPairingSessionChecksRecordedAccount(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.CheckAccount(ctx, "101@s.whatsapp.net", true, false); err != nil {
		t.Fatal(err)
	}
	c, err := New(ctx, Config{Store: st, StoreDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer c.deviceContainer.Close()
	session, err := c.PreparePairingSession(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if session.waClient().Store == c.waClient().Store {
		t.Fatal("pairing session reused the primary device")
	}
	callback := session.waClient().PrePairCallback
	sameAccount := types.JID{User: "101", Server: types.DefaultUserServer, Device: 8}
	if !callback(sameAccount, "", "") {
		t.Fatalf("same account rejected: %v", session.PairOwnershipError())
	}
	otherAccount := types.NewJID("102", types.DefaultUserServer)
	if callback(otherAccount, "", "") || !errors.Is(session.PairOwnershipError(), store.ErrStoreOwnerMismatch) {
		t.Fatalf("different account: %v", session.PairOwnershipError())
	}
}
