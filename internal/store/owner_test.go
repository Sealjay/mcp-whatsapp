package store

import (
	"context"
	"errors"
	"testing"
)

func TestCheckAccountLegacyAdoptionAndReopen(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("INSERT INTO chats (jid) VALUES (?)", "100@s.whatsapp.net"); err != nil {
		t.Fatal(err)
	}
	const owner = "101@s.whatsapp.net"
	for _, session := range []string{"", owner} {
		if err := s.CheckAccount(ctx, session, true, false); err == nil {
			t.Fatal("populated archive opened without adoption")
		}
	}
	if err := s.CheckAccount(ctx, owner, true, true); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.CheckAccount(ctx, owner, true, false); err != nil {
		t.Fatalf("same-account re-pair: %v", err)
	}
	if err := s.CheckAccount(ctx, "102@s.whatsapp.net", true, true); !errors.Is(err, ErrStoreOwnerMismatch) {
		t.Fatalf("changing the recorded owner: got %v", err)
	}
}

func TestAccountGuardIncludesReceiptsAndArchiveJobs(t *testing.T) {
	for _, insert := range []string{`INSERT INTO message_reads VALUES('o','c','m',0,'s')`, `INSERT INTO media_archive_jobs(chat_jid,message_id,digest,locator,media_type,filename,size,batch) VALUES('c','m',X'01',X'02','image','f',1,0)`} {
		s, err := Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.Exec(insert); err != nil {
			t.Fatal(err)
		}
		if err := s.CheckAccount(t.Context(), "101@s.whatsapp.net", true, false); err == nil {
			t.Error("unowned account data adopted")
		}
		s.Close()
	}
}
