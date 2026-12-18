package migrations

import (
	"context"
	"database/sql"

	"github.com/pressly/goose/v3"
)

// 052: native driver app location (additive; Telegram live location fields unchanged). Converted from
// SQL: internal/db/driverapprepair also adds these columns at startup, so the unconditional ALTERs could
// fail with "duplicate column name".
func init() {
	goose.AddMigrationContext(upDriverAppLocation, noopDown)
}

func upDriverAppLocation(ctx context.Context, tx *sql.Tx) error {
	for _, c := range []struct{ name, ddl string }{
		{"app_lat", `ALTER TABLE drivers ADD COLUMN app_lat REAL`},
		{"app_lng", `ALTER TABLE drivers ADD COLUMN app_lng REAL`},
		{"app_last_seen_at", `ALTER TABLE drivers ADD COLUMN app_last_seen_at TEXT`},
		{"app_location_active", `ALTER TABLE drivers ADD COLUMN app_location_active INTEGER NOT NULL DEFAULT 0`},
	} {
		if err := addColumnIfMissing(ctx, tx, "drivers", c.name, c.ddl); err != nil {
			return err
		}
	}
	return nil
}
