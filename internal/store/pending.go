package store

import (
	"context"
	"database/sql"
	"fmt"
)

// Poll pressure is global with receipt-time ordering. Calendar edits are
// bounded per account in arrival order. Eviction never crosses kinds.
func trimPending(ctx context.Context, tx *sql.Tx, kind, owner string) (int64, error) {
	where := "kind=?"
	order := "received_at DESC, receipt DESC"
	args := []any{kind}
	switch kind {
	case "poll":
	case "event":
		where += " AND owner_jid=?"
		args = append(args, owner)
		order = "receipt DESC"
	default:
		return 0, fmt.Errorf("unknown pending kind %q", kind)
	}
	r, err := tx.ExecContext(ctx, "DELETE FROM pending_envelopes WHERE receipt IN (SELECT receipt FROM pending_envelopes WHERE "+where+" ORDER BY "+order+" LIMIT -1 OFFSET 1000)", args...)
	if err != nil {
		return 0, err
	}
	return r.RowsAffected()
}
