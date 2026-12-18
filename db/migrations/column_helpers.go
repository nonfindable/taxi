package migrations

import (
	"context"
	"database/sql"
	"fmt"
)

// addColumnIfMissing runs ddl (an ALTER TABLE ... ADD COLUMN) only when table lacks column.
//
// SQLite has no ADD COLUMN IF NOT EXISTS, and several columns are also added at app startup by the
// internal/db/*repair packages (for databases where goose did not run every migration). A plain SQL
// ALTER in a migration then fails with "duplicate column name" and `migrate -up` crash-loops the
// container, so those migrations check first.
func addColumnIfMissing(ctx context.Context, tx *sql.Tx, table, column, ddl string) error {
	var n int
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM pragma_table_info(?1) WHERE name = ?2`, table, column).Scan(&n); err != nil {
		return fmt.Errorf("inspect %s.%s: %w", table, column, err)
	}
	if n > 0 {
		return nil
	}
	if _, err := tx.ExecContext(ctx, ddl); err != nil {
		return fmt.Errorf("add %s.%s: %w", table, column, err)
	}
	return nil
}

// noopDown is the Down step for additive column migrations: SQLite cannot drop columns on every
// deployment, and leaving them is harmless (same as the original SQL migrations).
func noopDown(context.Context, *sql.Tx) error { return nil }
