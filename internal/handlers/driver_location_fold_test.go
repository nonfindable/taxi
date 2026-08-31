package handlers

import (
	"context"
	"database/sql"
	"testing"

	_ "modernc.org/sqlite"
)

// TestLoadDriverActiveTripAndLegal validates the folded POST /driver/location
// query (active trip + legal in one round-trip): that the dummy-LEFT-JOIN +
// correlated legal CASE is valid SQL and returns the right active-trip / legalOK.
func TestLoadDriverActiveTripAndLegal(t *testing.T) {
	db, err := sql.Open("sqlite", "file:drvloc_fold_"+t.Name()+"?mode=memory&cache=shared")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	exec := func(q string, args ...interface{}) {
		t.Helper()
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatalf("setup %q: %v", q, err)
		}
	}
	exec(`CREATE TABLE trips (id TEXT, driver_user_id INTEGER, status TEXT)`)
	exec(`CREATE TABLE legal_documents (document_type TEXT, version INTEGER, is_active INTEGER)`)
	exec(`CREATE TABLE legal_acceptances (user_id INTEGER, document_type TEXT, version INTEGER)`)
	exec(`INSERT INTO legal_documents (document_type, version, is_active) VALUES
		('driver_terms', 1, 1), ('privacy_policy_driver', 1, 1)`)
	ctx := context.Background()

	// Driver 1: active WAITING trip + both legal docs.
	exec(`INSERT INTO trips (id, driver_user_id, status) VALUES ('t-1', 1, 'WAITING')`)
	exec(`INSERT INTO legal_acceptances (user_id, document_type, version) VALUES (1,'driver_terms',1), (1,'privacy_policy_driver',1)`)
	trip, status, legalOK, err := loadDriverActiveTripAndLegal(ctx, db, 1)
	if err != nil {
		t.Fatalf("valid folded query must run: %v", err)
	}
	if trip != "t-1" || status != "WAITING" {
		t.Fatalf("active trip = (%q,%q), want (t-1,WAITING)", trip, status)
	}
	if !legalOK {
		t.Fatal("legalOK = false, want true")
	}

	// Driver 2: no active trip (finished only), both legal docs → legalOK true, no trip.
	exec(`INSERT INTO trips (id, driver_user_id, status) VALUES ('t-2', 2, 'FINISHED')`)
	exec(`INSERT INTO legal_acceptances (user_id, document_type, version) VALUES (2,'driver_terms',1), (2,'privacy_policy_driver',1)`)
	trip2, status2, legal2, err := loadDriverActiveTripAndLegal(ctx, db, 2)
	if err != nil {
		t.Fatal(err)
	}
	if trip2 != "" || status2 != "" {
		t.Fatalf("expected no active trip for driver 2, got (%q,%q)", trip2, status2)
	}
	if !legal2 {
		t.Fatal("driver 2 legalOK = false, want true")
	}

	// Driver 3: no trip, only one legal doc → legalOK false.
	exec(`INSERT INTO legal_acceptances (user_id, document_type, version) VALUES (3,'driver_terms',1)`)
	trip3, _, legal3, err := loadDriverActiveTripAndLegal(ctx, db, 3)
	if err != nil {
		t.Fatal(err)
	}
	if trip3 != "" {
		t.Fatalf("driver 3 unexpected trip %q", trip3)
	}
	if legal3 {
		t.Fatal("driver 3 legalOK = true with one of two docs; want false")
	}

	// Driver 4: nothing at all → no trip, legalOK false, no error (row always returned).
	trip4, _, legal4, err := loadDriverActiveTripAndLegal(ctx, db, 4)
	if err != nil {
		t.Fatalf("query must return a row even for an unknown driver: %v", err)
	}
	if trip4 != "" || legal4 {
		t.Fatalf("driver 4 = (%q, legal=%v), want empty/false", trip4, legal4)
	}
}

// TestPulseManualOfflineRowsAffected locks in the SQLite UPDATE-count semantics the
// Pulse fold relies on: `UPDATE ... WHERE manual_offline = 0` affects 1 row when
// the driver is not manually offline (even if is_active was already 1, because
// last_seen_at always changes) and 0 rows when manual_offline = 1 — so RowsAffected
// can replace a second manual_offline read.
func TestPulseManualOfflineRowsAffected(t *testing.T) {
	db, err := sql.Open("sqlite", "file:pulse_ra_"+t.Name()+"?mode=memory&cache=shared")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE drivers (user_id INTEGER PRIMARY KEY, is_active INTEGER, manual_offline INTEGER, last_seen_at TEXT)`); err != nil {
		t.Fatal(err)
	}
	// Already active, not manually offline → still 1 affected (last_seen_at changes).
	if _, err := db.Exec(`INSERT INTO drivers (user_id, is_active, manual_offline, last_seen_at) VALUES (1, 1, 0, 'old')`); err != nil {
		t.Fatal(err)
	}
	res, err := db.Exec(`UPDATE drivers SET is_active = 1, last_seen_at = 'new' WHERE user_id = 1 AND COALESCE(manual_offline,0) = 0`)
	if err != nil {
		t.Fatal(err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		t.Fatalf("not-offline driver RowsAffected = %d, want 1", n)
	}
	// Manually offline → 0 affected.
	if _, err := db.Exec(`INSERT INTO drivers (user_id, is_active, manual_offline, last_seen_at) VALUES (2, 0, 1, 'old')`); err != nil {
		t.Fatal(err)
	}
	res2, err := db.Exec(`UPDATE drivers SET is_active = 1, last_seen_at = 'new' WHERE user_id = 2 AND COALESCE(manual_offline,0) = 0`)
	if err != nil {
		t.Fatal(err)
	}
	if n, _ := res2.RowsAffected(); n != 0 {
		t.Fatalf("manually-offline driver RowsAffected = %d, want 0", n)
	}
}
