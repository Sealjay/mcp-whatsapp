package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"strings"
	"time"

	"github.com/mattn/go-sqlite3"
)

// Register on every pooled connection, without sharing identity data between stores.
type messageConnector struct {
	dsn    string
	sqlite *sqlite3.SQLiteDriver
}

func (c messageConnector) Driver() driver.Driver                        { return c.sqlite }
func (c messageConnector) Connect(context.Context) (driver.Conn, error) { return c.sqlite.Open(c.dsn) }

func (s *Store) openMessages(dsn string) *sql.DB {
	return sql.OpenDB(messageConnector{dsn, &sqlite3.SQLiteDriver{ConnectHook: func(c *sqlite3.SQLiteConn) error {
		return c.RegisterFunc("distinct_alias", s.distinctAlias, false)
	}}})
}

// distinctAlias returns the marker's other address only if both complete mappings
// are valid and disjoint. Never re-enter the message pool from this callback.
func (s *Store) distinctAlias(marker, candidate string) string {
	if s.whatsmeowDB == nil {
		return ""
	}
	lid, pn := marker, candidate
	if strings.HasSuffix(marker, "@s.whatsapp.net") {
		lid, pn = pn, lid
	}
	if !strings.HasSuffix(lid, "@lid") || !strings.HasSuffix(pn, "@s.whatsapp.net") {
		return ""
	}
	lid, pn = jidUser(lid), jidUser(pn)
	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	var otherLID, otherPN string
	err := s.whatsmeowDB.QueryRowContext(ctx, `SELECT MAX(CASE WHEN pn=?2 THEN lid END), MAX(CASE WHEN lid=?1 THEN pn END)
 FROM whatsmeow_lid_map WHERE lid=?1 OR pn=?2
 HAVING COUNT(*)=2 AND COUNT(DISTINCT lid)=2 AND COUNT(DISTINCT pn)=2`, lid, pn).Scan(&otherLID, &otherPN)
	if err != nil {
		return ""
	}
	for _, user := range []string{lid, pn, otherLID, otherPN} {
		if user == "" || strings.Trim(user, "0123456789") != "" {
			return ""
		}
	}
	if strings.HasSuffix(marker, "@lid") {
		return otherPN + "@s.whatsapp.net"
	}
	return otherLID + "@lid"
}
