package driver

import (
	"context"
	"testing"

	_ "modernc.org/sqlite"

	"database/sql"
)

// TestUpsertUserOnDriverStart guards the /start upsert SQL. A regression here once
// slipped past the whole suite because nothing ran this query against a DB: a Go
// "//" comment was placed inside the backtick SQL string (invalid SQLite), which
// made every /start fail at runtime while still compiling. This test executes the
// real query and asserts both that it is valid SQL and that role is handled right.
func TestUpsertUserOnDriverStart(t *testing.T) {
	db, err := sql.Open("sqlite", "file:start_upsert_"+t.Name()+"?mode=memory&cache=shared")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE users (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		telegram_id INTEGER UNIQUE NOT NULL,
		role TEXT NOT NULL CHECK (role IN ('rider','driver')),
		referral_code TEXT,
		referred_by TEXT
	)`); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	// 1. Brand-new user opening the driver bot → inserted as role='driver'.
	id, err := upsertUserOnDriverStart(ctx, db, 1001, "CODE1", nil)
	if err != nil {
		t.Fatalf("new-user upsert failed (the exact /start SQL must be valid): %v", err)
	}
	if id == 0 {
		t.Fatal("expected a non-zero users.id from RETURNING")
	}
	var role string
	if err := db.QueryRow(`SELECT role FROM users WHERE telegram_id = 1001`).Scan(&role); err != nil {
		t.Fatal(err)
	}
	if role != "driver" {
		t.Fatalf("new driver-bot user role = %q, want driver", role)
	}

	// 2. Existing RIDER opens the driver bot → role must be PRESERVED, not clobbered.
	if _, err := db.Exec(`INSERT INTO users (telegram_id, role, referral_code) VALUES (2002, 'rider', 'RIDERCODE')`); err != nil {
		t.Fatal(err)
	}
	id2, err := upsertUserOnDriverStart(ctx, db, 2002, "NEWCODE", nil)
	if err != nil {
		t.Fatalf("existing-user upsert failed: %v", err)
	}
	if id2 == 0 {
		t.Fatal("expected RETURNING id on conflict update")
	}
	var role2, code2 string
	if err := db.QueryRow(`SELECT role, referral_code FROM users WHERE telegram_id = 2002`).Scan(&role2, &code2); err != nil {
		t.Fatal(err)
	}
	if role2 != "rider" {
		t.Fatalf("existing rider role = %q, want it preserved as rider (must not flip to driver)", role2)
	}
	if code2 != "RIDERCODE" {
		t.Fatalf("existing referral_code = %q, want it preserved (COALESCE keeps the original)", code2)
	}

	// 3. Idempotent: calling again for the same user still returns the id, no error.
	if _, err := upsertUserOnDriverStart(ctx, db, 1001, "CODE1", nil); err != nil {
		t.Fatalf("repeat upsert failed: %v", err)
	}
}
