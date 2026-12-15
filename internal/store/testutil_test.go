package store

import (
	"database/sql"
	"embed"
	"fmt"
	"sync/atomic"
	"testing"
)

//go:embed testdata/seed.sql
var testFixtures embed.FS

// uniqueDB counter so each openTestStore call gets an isolated shared-cache DB.
var uniqueDBCounter atomic.Uint64

// openTestStore opens an in-memory store, applies the schema and seeds fixtures.
// Keep the identity database separate, just as in production. A visibility
// check can read it while the message connection is executing a statement.
func openTestStore(t *testing.T) *Store {
	t.Helper()

	// Use a uniquely-named in-memory DB with shared cache so repeat opens
	// across tests don't collide. `mode=memory&cache=shared` with a named
	// file makes the DB persist across connections in the same process.
	id := uniqueDBCounter.Add(1)
	dsn := fmt.Sprintf("file:store_test_%d?mode=memory&cache=shared&_foreign_keys=on", id)

	s := &Store{dir: t.TempDir()}
	db := s.openMessages(dsn)
	// A single connection to avoid per-connection isolation weirdness with
	// shared-cache in-memory databases.
	db.SetMaxOpenConns(1)

	if _, err := db.Exec(schema + labelsSchema); err != nil {
		db.Close()
		t.Fatalf("apply schema: %v", err)
	}
	seed, err := testFixtures.ReadFile("testdata/seed.sql")
	if err != nil {
		db.Close()
		t.Fatalf("read seed.sql: %v", err)
	}
	if _, err := db.Exec(string(seed)); err != nil {
		db.Close()
		t.Fatalf("apply seed: %v", err)
	}

	waDB, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		db.Close()
		t.Fatalf("open whatsmeow db handle: %v", err)
	}
	waDB.SetMaxOpenConns(1)
	if _, err := waDB.Exec(string(seed)); err != nil {
		db.Close()
		waDB.Close()
		t.Fatal(err)
	}

	s.db, s.whatsmeowDB = db, waDB
	t.Cleanup(func() {
		_ = s.Close()
	})
	return s
}
