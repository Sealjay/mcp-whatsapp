package store

import (
	"database/sql"
	"path/filepath"
	"testing"
)

func TestSchemaVersionRollbackAndFutureRefusal(t *testing.T) {
	dir := t.TempDir()
	db, err := sql.Open("sqlite3", filepath.Join(dir, "messages.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE chats(jid TEXT PRIMARY KEY,name TEXT,last_message_time TIMESTAMP);INSERT INTO chats VALUES('test','name','not-a-date');`); err != nil {
		t.Fatal(err)
	}
	if err := migrateSchema(db); err == nil {
		t.Fatal("marked invalid timestamps migrated")
	}
	var v int
	if err := db.QueryRow("PRAGMA user_version").Scan(&v); err != nil || v != 0 {
		t.Fatalf("version %d: %v", v, err)
	}
	if _, err := db.Exec("UPDATE chats SET last_message_time='2020-01-01'"); err != nil {
		t.Fatal(err)
	}
	if err := migrateSchema(db); err != nil {
		t.Fatal(err)
	}
	// Detect any repeat scan, not merely that it happens to produce the same values.
	if _, err := db.Exec("UPDATE chats SET last_message_time='not-a-date'"); err != nil {
		t.Fatal(err)
	}
	if err := migrateSchema(db); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("PRAGMA user_version=500"); err != nil {
		t.Fatal(err)
	}
	if err := migrateSchema(db); err == nil {
		t.Fatal("accepted future schema")
	}
}
