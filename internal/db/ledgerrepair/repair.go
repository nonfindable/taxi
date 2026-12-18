// Package ledgerrepair fixes common driver_ledger schema drift (e.g. user_id vs driver_id)
// and rebuilds the table when it exists but is incompatible (so deploy does not fatally exit).
package ledgerrepair

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"time"
)

const createDriverLedgerSQL = `
CREATE TABLE IF NOT EXISTS driver_ledger (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  driver_id INTEGER NOT NULL REFERENCES drivers(user_id) ON DELETE CASCADE,
  bucket TEXT NOT NULL CHECK (bucket IN ('promo','cash')),
  entry_type TEXT NOT NULL,
  amount INTEGER NOT NULL,
  reference_type TEXT,
  reference_id TEXT,
  note TEXT,
  metadata_json TEXT,
  expires_at TEXT,
  created_at TEXT NOT NULL DEFAULT (datetime('now'))
)`

const createDriverLedgerIndexSQL = `CREATE INDEX IF NOT EXISTS idx_driver_ledger_driver_created ON driver_ledger(driver_id, created_at DESC)`

// driverRefTypeIDUniqueIndexSQL is the global idempotency guard added by
// migration 042. InsertTxOrIgnore's "INSERT OR IGNORE" relies on exactly this
// UNIQUE(driver_id, reference_type, reference_id) to make every promo/referral/
// commission grant idempotent. The repair used to omit it (and re-create the two
// partial indexes 042 dropped), so in the drift case this helper exists for — a
// rebuilt driver_ledger — a retried grant could be credited twice. Create it
// here too. If legacy duplicates exist the CREATE fails; that is logged, not
// fatal (the duplicates need manual cleanup before idempotency is restored).
const driverRefTypeIDUniqueIndexSQL = `
CREATE UNIQUE INDEX IF NOT EXISTS idx_driver_ledger_driver_ref_type_id
ON driver_ledger(driver_id, reference_type, reference_id)`

const first3TripPromoUniqueIndexSQL = `
CREATE UNIQUE INDEX IF NOT EXISTS idx_driver_ledger_first3_trip
ON driver_ledger(driver_id, reference_id)
WHERE reference_type = 'first_3_trip_bonus' AND entry_type = 'PROMO_GRANTED'`

const referralRewardUniqueIndexSQL = `
CREATE UNIQUE INDEX IF NOT EXISTS idx_driver_ledger_referral_reward
ON driver_ledger(driver_id, reference_id)
WHERE reference_type = 'referral_reward' AND entry_type = 'PROMO_GRANTED'`

// tableExists reports whether a table named name exists (SQLite).
func tableExists(ctx context.Context, db *sql.DB, name string) (bool, error) {
	var n int
	err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?1`, name).Scan(&n)
	return n > 0, err
}

func columnSet(ctx context.Context, db *sql.DB, table string) (map[string]struct{}, error) {
	rows, err := db.QueryContext(ctx, `SELECT name FROM pragma_table_info(?1)`, table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]struct{})
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		out[name] = struct{}{}
	}
	return out, rows.Err()
}

func createCanonicalDriverLedger(ctx context.Context, db *sql.DB) error {
	if _, err := db.ExecContext(ctx, createDriverLedgerSQL); err != nil {
		return fmt.Errorf("ledgerrepair: create driver_ledger: %w", err)
	}
	if _, err := db.ExecContext(ctx, createDriverLedgerIndexSQL); err != nil {
		return fmt.Errorf("ledgerrepair: create driver_ledger index: %w", err)
	}
	if _, err := db.ExecContext(ctx, driverRefTypeIDUniqueIndexSQL); err != nil {
		log.Printf("ledgerrepair: driver ref-type-id unique index (may fail if duplicates exist): %v", err)
	}
	if _, err := db.ExecContext(ctx, first3TripPromoUniqueIndexSQL); err != nil {
		log.Printf("ledgerrepair: first3 trip promo unique index (may fail if duplicates exist): %v", err)
	}
	if _, err := db.ExecContext(ctx, referralRewardUniqueIndexSQL); err != nil {
		log.Printf("ledgerrepair: referral reward unique index (may fail if duplicates exist): %v", err)
	}
	return nil
}

// Ensure aligns driver_ledger with application code. Creates the table if missing.
func Ensure(ctx context.Context, db *sql.DB) error {
	ok, err := tableExists(ctx, db, "driver_ledger")
	if err != nil {
		return err
	}
	if !ok {
		log.Printf("ledgerrepair: driver_ledger missing; creating canonical table")
		return createCanonicalDriverLedger(ctx, db)
	}

	cols, err := columnSet(ctx, db, "driver_ledger")
	if err != nil {
		return err
	}
	if _, has := cols["driver_id"]; has {
		if _, err := db.ExecContext(ctx, driverRefTypeIDUniqueIndexSQL); err != nil {
			log.Printf("ledgerrepair: driver ref-type-id unique index: %v", err)
		}
		if _, err := db.ExecContext(ctx, first3TripPromoUniqueIndexSQL); err != nil {
			log.Printf("ledgerrepair: first3 trip promo unique index: %v", err)
		}
		if _, err := db.ExecContext(ctx, referralRewardUniqueIndexSQL); err != nil {
			log.Printf("ledgerrepair: referral reward unique index: %v", err)
		}
		return nil
	}
	if _, has := cols["user_id"]; has {
		log.Printf("ledgerrepair: driver_ledger column user_id → driver_id")
		if _, err := db.ExecContext(ctx, `ALTER TABLE driver_ledger RENAME COLUMN user_id TO driver_id`); err != nil {
			return fmt.Errorf("ledgerrepair: rename user_id to driver_id: %w", err)
		}
		return nil
	}
	if _, has := cols["driver_user_id"]; has {
		log.Printf("ledgerrepair: driver_ledger column driver_user_id → driver_id")
		if _, err := db.ExecContext(ctx, `ALTER TABLE driver_ledger RENAME COLUMN driver_user_id TO driver_id`); err != nil {
			return fmt.Errorf("ledgerrepair: rename driver_user_id to driver_id: %w", err)
		}
		return nil
	}

	backup := fmt.Sprintf("driver_ledger_legacy_%s", time.Now().UTC().Format("20060102_150405"))
	log.Printf("ledgerrepair: driver_ledger has no driver key column; renaming to %s and creating canonical table", backup)
	// One transaction (SQLite DDL is transactional): either the old table is kept as the backup AND the
	// canonical table exists, or nothing changed. The ledger is never dropped: if the rename fails, fail
	// startup and leave the data for manual inspection.
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("ledgerrepair: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, "ALTER TABLE driver_ledger RENAME TO "+backup); err != nil {
		return fmt.Errorf("ledgerrepair: rename driver_ledger to backup %s failed (ledger left untouched): %w", backup, err)
	}
	// Indexes follow a renamed table but keep their names; drop the backup's idx_driver_ledger_* indexes
	// (dropping an index loses no data) so the canonical CREATE INDEX IF NOT EXISTS is not a no-op.
	rows, err := tx.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type='index' AND tbl_name=?1 AND name LIKE 'idx_driver_ledger%'`, backup)
	if err != nil {
		return fmt.Errorf("ledgerrepair: list backup indexes: %w", err)
	}
	var idx []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return err
		}
		idx = append(idx, name)
	}
	rows.Close()
	for _, name := range idx {
		if _, err := tx.ExecContext(ctx, `DROP INDEX IF EXISTS "`+name+`"`); err != nil {
			return fmt.Errorf("ledgerrepair: drop backup index %s: %w", name, err)
		}
	}
	if _, err := tx.ExecContext(ctx, createDriverLedgerSQL); err != nil {
		return fmt.Errorf("ledgerrepair: create driver_ledger: %w", err)
	}
	// Fresh empty table: the indexes cannot fail on duplicates here, so any error is real.
	for _, q := range []string{createDriverLedgerIndexSQL, driverRefTypeIDUniqueIndexSQL, first3TripPromoUniqueIndexSQL, referralRewardUniqueIndexSQL} {
		if _, err := tx.ExecContext(ctx, q); err != nil {
			return fmt.Errorf("ledgerrepair: create driver_ledger index: %w", err)
		}
	}
	return tx.Commit()
}
