package migrations

import (
	"context"
	"database/sql"

	"github.com/pressly/goose/v3"
)

// 069: users.rider_token_version — revocation counter for native rider access
// JWTs. Each access token carries the version it was minted with ("ver");
// logout and account deletion bump the column so every outstanding access
// token (and the trip WebSocket auth that relies on it) stops working
// immediately instead of living out its 60-minute TTL.
//
// Go migration (not SQL) so the ADD COLUMN is idempotent: SQLite has no
// ADD COLUMN IF NOT EXISTS (see column_helpers.go).
func init() {
	goose.AddMigrationContext(upRiderTokenVersion, noopDown)
}

func upRiderTokenVersion(ctx context.Context, tx *sql.Tx) error {
	return addColumnIfMissing(ctx, tx, "users", "rider_token_version",
		`ALTER TABLE users ADD COLUMN rider_token_version INTEGER NOT NULL DEFAULT 0`)
}
