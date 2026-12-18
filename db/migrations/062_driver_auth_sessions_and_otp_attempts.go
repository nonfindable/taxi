package migrations

import (
	"context"
	"database/sql"

	"github.com/pressly/goose/v3"
)

// 062: opaque bearer sessions for native driver OTP login (hash only; plaintext never stored) and
// brute-force tracking for driver OTP verify. Converted from SQL: internal/db/driverlogincodes also
// adds failed_attempts at startup, so the unconditional ALTER could fail with "duplicate column name"
// and crash-loop `migrate -up`.
func init() {
	goose.AddMigrationContext(upDriverAuthSessionsAndOTPAttempts, downDriverAuthSessionsAndOTPAttempts)
}

func upDriverAuthSessionsAndOTPAttempts(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS driver_auth_sessions (
		    id         INTEGER PRIMARY KEY AUTOINCREMENT,
		    user_id    INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		    token_hash TEXT NOT NULL UNIQUE,
		    expires_at INTEGER NOT NULL,
		    revoked    INTEGER NOT NULL DEFAULT 0 CHECK (revoked IN (0, 1)),
		    created_at INTEGER NOT NULL DEFAULT (strftime('%s','now'))
		)`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		CREATE INDEX IF NOT EXISTS idx_driver_auth_sessions_user
		    ON driver_auth_sessions(user_id, revoked, expires_at)`); err != nil {
		return err
	}
	return addColumnIfMissing(ctx, tx, "driver_login_codes", "failed_attempts",
		`ALTER TABLE driver_login_codes ADD COLUMN failed_attempts INTEGER NOT NULL DEFAULT 0`)
}

func downDriverAuthSessionsAndOTPAttempts(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, `DROP INDEX IF EXISTS idx_driver_auth_sessions_user`); err != nil {
		return err
	}
	// SQLite cannot DROP COLUMN portably across all deployments; leave failed_attempts on down.
	_, err := tx.ExecContext(ctx, `DROP TABLE IF EXISTS driver_auth_sessions`)
	return err
}
