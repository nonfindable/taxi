package legalrepair

import (
	"context"
	"database/sql"
	"testing"

	_ "modernc.org/sqlite"
)

func openDB(t *testing.T, name string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+name+"?mode=memory&cache=shared")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	for _, q := range []string{
		`CREATE TABLE users (id INTEGER PRIMARY KEY, terms_accepted INTEGER NOT NULL DEFAULT 0)`,
		`CREATE TABLE drivers (user_id INTEGER PRIMARY KEY, terms_accepted INTEGER NOT NULL DEFAULT 0)`,
		`INSERT INTO users (id, terms_accepted) VALUES (1, 1)`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	return db
}

func count(t *testing.T, db *sql.DB, q string) int {
	t.Helper()
	var n int
	if err := db.QueryRow(q).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestEnsure_MissingTableIsCreatedWithoutTouchingAcceptances(t *testing.T) {
	db := openDB(t, "legalrepair_missing")
	ctx := context.Background()
	if _, err := db.Exec(`CREATE TABLE legal_acceptances (user_id INTEGER NOT NULL, document_type TEXT NOT NULL, version INTEGER NOT NULL,
		accepted_at TEXT NOT NULL DEFAULT (datetime('now')), client_ip TEXT, user_agent TEXT, PRIMARY KEY (user_id, document_type))`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO legal_acceptances (user_id, document_type, version) VALUES (1, 'user_terms', 3)`); err != nil {
		t.Fatal(err)
	}
	if err := Ensure(ctx, db); err != nil {
		t.Fatal(err)
	}
	if n := count(t, db, `SELECT COUNT(*) FROM legal_documents`); n == 0 {
		t.Fatal("legal_documents not seeded")
	}
	if n := count(t, db, `SELECT COUNT(*) FROM legal_acceptances`); n != 1 {
		t.Fatalf("acceptances = %d, want 1 (kept)", n)
	}
	if n := count(t, db, `SELECT terms_accepted FROM users WHERE id = 1`); n != 1 {
		t.Fatal("terms flag reset on a non-destructive repair")
	}
	// Idempotent.
	if err := Ensure(ctx, db); err != nil {
		t.Fatal(err)
	}
}

func TestEnsure_IncompatibleTableIsBackedUpNotDropped(t *testing.T) {
	db := openDB(t, "legalrepair_incompatible")
	ctx := context.Background()
	for _, q := range []string{
		`CREATE TABLE legal_documents (id INTEGER PRIMARY KEY, kind TEXT, body TEXT)`,
		`INSERT INTO legal_documents (kind, body) VALUES ('terms', 'old')`,
		`CREATE TABLE legal_acceptances (user_id INTEGER, kind TEXT)`,
		`INSERT INTO legal_acceptances VALUES (1, 'terms')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if err := Ensure(ctx, db); err != nil {
		t.Fatal(err)
	}
	if st, err := Inspect(ctx, db); err != nil || st != StateOK {
		t.Fatalf("state after rebuild = %v, %v", st, err)
	}
	if n := count(t, db, `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name LIKE 'legal_acceptances_legacy_%'`); n != 1 {
		t.Fatal("old legal_acceptances was not kept as a backup")
	}
	if n := count(t, db, `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name LIKE 'legal_documents_legacy_%'`); n != 1 {
		t.Fatal("old legal_documents was not kept as a backup")
	}
}
