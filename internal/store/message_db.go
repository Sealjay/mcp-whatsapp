package store

import (
	"context"
	"database/sql"
	"database/sql/driver"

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
