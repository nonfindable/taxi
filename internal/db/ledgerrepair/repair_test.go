package ledgerrepair

import (
	"context"
	"database/sql"
	"testing"

	_ "modernc.org/sqlite"
)

func TestEnsure_IncompatibleLedgerIsRenamedNotDropped(t *testing.T) {
	db, err := sql.Open("sqlite", "file:ledgerrepair_incompat?mode=memory&cache=shared")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	for _, q := range []string{
		`CREATE TABLE drivers (user_id INTEGER PRIMARY KEY)`,
		`CREATE TABLE driver_ledger (id INTEGER PRIMARY KEY, who INTEGER, amount INTEGER)`,
		`INSERT INTO driver_ledger (who, amount) VALUES (7, 100)`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	ctx := context.Background()
	if err := Ensure(ctx, db); err != nil {
		t.Fatal(err)
	}
	var backup string
	if err := db.QueryRow(`SELECT name FROM sqlite_master WHERE type='table' AND name LIKE 'driver_ledger_legacy_%'`).Scan(&backup); err != nil {
		t.Fatalf("backup table missing: %v", err)
	}
	var amount int
	if err := db.QueryRow(`SELECT amount FROM "` + backup + `"`).Scan(&amount); err != nil || amount != 100 {
		t.Fatalf("backup data: amount=%d err=%v", amount, err)
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('driver_ledger') WHERE name='driver_id'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("canonical driver_ledger not created: n=%d err=%v", n, err)
	}
	// Idempotent on the repaired schema.
	if err := Ensure(ctx, db); err != nil {
		t.Fatal(err)
	}
}
