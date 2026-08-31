package driver

import (
	"context"
	"database/sql"
	"testing"

	_ "modernc.org/sqlite"
)

// TestLoadDriverLiveState validates the folded "mega" query for the live-location
// handler: that the LEFT JOIN + correlated legal CASE subquery is valid SQL, and
// that legalOK / verification / registration / balance come back correctly. The
// handler itself is not exercised against a DB, so this is the guard that a query
// change stays valid and faithful to the helpers it replaced.
func TestLoadDriverLiveState(t *testing.T) {
	db, err := sql.Open("sqlite", "file:live_state_"+t.Name()+"?mode=memory&cache=shared")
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
	exec(`CREATE TABLE users (id INTEGER PRIMARY KEY, telegram_id INTEGER UNIQUE, role TEXT)`)
	exec(`CREATE TABLE drivers (
		user_id INTEGER PRIMARY KEY,
		verification_status TEXT,
		phone TEXT, car_type TEXT, color TEXT, plate TEXT,
		license_photo_file_id TEXT, vehicle_doc_file_id TEXT,
		last_lat REAL, last_lng REAL, last_live_location_at TEXT,
		live_location_active INTEGER, is_active INTEGER, balance INTEGER
	)`)
	exec(`CREATE TABLE legal_documents (document_type TEXT, version INTEGER, is_active INTEGER)`)
	exec(`CREATE TABLE legal_acceptances (user_id INTEGER, document_type TEXT, version INTEGER)`)
	exec(`INSERT INTO legal_documents (document_type, version, is_active) VALUES
		('driver_terms', 1, 1), ('privacy_policy_driver', 1, 1)`)
	ctx := context.Background()

	// Fully compliant driver: approved, both legal docs accepted, registered, balance.
	exec(`INSERT INTO users (id, telegram_id, role) VALUES (1, 100, 'driver')`)
	exec(`INSERT INTO drivers (user_id, verification_status, phone, car_type, color, plate,
		license_photo_file_id, vehicle_doc_file_id, last_lat, last_lng, live_location_active, is_active, balance)
		VALUES (1, 'approved', '998900000000', 'Nexia', 'white', '01A111AA', 'lic', 'veh', 41.3, 69.2, 1, 1, 5000)`)
	exec(`INSERT INTO legal_acceptances (user_id, document_type, version) VALUES
		(1, 'driver_terms', 1), (1, 'privacy_policy_driver', 1)`)

	st, err := loadDriverLiveState(ctx, db, 100)
	if err != nil {
		t.Fatalf("valid mega-query must run: %v", err)
	}
	if st.userID != 1 {
		t.Fatalf("userID = %d, want 1", st.userID)
	}
	if !st.legalOK {
		t.Fatal("legalOK = false, want true (both driver docs accepted at active version)")
	}
	if st.verStatus.String != "approved" {
		t.Fatalf("verStatus = %q, want approved", st.verStatus.String)
	}
	if st.phone.String == "" || st.plate.String == "" || st.license.String == "" {
		t.Fatal("registration fields not returned")
	}
	if st.isActive != 1 || st.balance != 5000 {
		t.Fatalf("isActive=%d balance=%d, want 1 and 5000", st.isActive, st.balance)
	}

	// Driver missing one legal acceptance → legalOK false.
	exec(`INSERT INTO users (id, telegram_id, role) VALUES (2, 200, 'driver')`)
	exec(`INSERT INTO drivers (user_id, verification_status, balance) VALUES (2, 'approved', 10)`)
	exec(`INSERT INTO legal_acceptances (user_id, document_type, version) VALUES (2, 'driver_terms', 1)`) // only one of two
	st2, err := loadDriverLiveState(ctx, db, 200)
	if err != nil {
		t.Fatal(err)
	}
	if st2.legalOK {
		t.Fatal("legalOK = true with only one of two driver docs accepted; want false")
	}

	// User with no drivers row → verStatus invalid, legalOK false, no error.
	exec(`INSERT INTO users (id, telegram_id, role) VALUES (3, 300, 'rider')`)
	st3, err := loadDriverLiveState(ctx, db, 300)
	if err != nil {
		t.Fatalf("LEFT JOIN must return a row even with no drivers row: %v", err)
	}
	if st3.verStatus.Valid {
		t.Fatal("verStatus should be NULL for a user with no drivers row")
	}
	if st3.legalOK {
		t.Fatal("legalOK should be false for a user with no drivers row")
	}

	// Unknown telegram_id → sql.ErrNoRows.
	if _, err := loadDriverLiveState(ctx, db, 999999); err != sql.ErrNoRows {
		t.Fatalf("unknown user err = %v, want sql.ErrNoRows", err)
	}
}
