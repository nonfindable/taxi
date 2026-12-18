package migrations

import (
	"context"
	"database/sql"

	"github.com/pressly/goose/v3"
)

// 037: prevents duplicate Telegram admin packets when a pending driver re-accepts oferta after a terms
// bump. Converted from SQL: internal/db/legalfingerrepair also adds this column at startup, so the
// unconditional ALTER could fail with "duplicate column name".
func init() {
	goose.AddMigrationContext(upDriverApplicationAdminSent, noopDown)
}

func upDriverApplicationAdminSent(ctx context.Context, tx *sql.Tx) error {
	return addColumnIfMissing(ctx, tx, "drivers", "application_admin_sent",
		`ALTER TABLE drivers ADD COLUMN application_admin_sent INTEGER NOT NULL DEFAULT 0`)
}
