package services

import (
	"context"
	"database/sql"
	"testing"

	"taxi-mvp/internal/config"
	"taxi-mvp/internal/domain"
	"taxi-mvp/internal/repositories"
)

// setupCancelReleaseDB extends the TryAssign schema with the columns the cancel
// paths write, and seeds an ASSIGNED request with a WAITING trip (driver 1, rider 2).
func setupCancelReleaseDB(t *testing.T) *sql.DB {
	t.Helper()
	db := setupTryAssignTestDB(t)
	for _, q := range []string{
		`ALTER TABLE ride_requests ADD COLUMN radius_expanded_at TEXT`,
		`ALTER TABLE trips ADD COLUMN cancelled_at TEXT`,
		`ALTER TABLE trips ADD COLUMN cancelled_by TEXT`,
		`ALTER TABLE trips ADD COLUMN cancel_reason TEXT`,
		`INSERT INTO ride_requests (id, rider_user_id, status, expires_at, assigned_driver_user_id) VALUES ('req-1', 2, 'ASSIGNED', '2099-12-31 23:59:59', 1)`,
		`INSERT INTO trips (id, request_id, driver_user_id, rider_user_id, status) VALUES ('trip-1', 'req-1', 1, 2, 'WAITING')`,
		`INSERT INTO request_notifications (request_id, driver_user_id, status) VALUES ('req-1', 1, 'ACCEPTED'), ('req-1', 5, 'SENT')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	return db
}

func requestStatus(t *testing.T, db *sql.DB, id string) string {
	t.Helper()
	var s string
	if err := db.QueryRow(`SELECT status FROM ride_requests WHERE id = ?1`, id).Scan(&s); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestTripRepoCancelByDriver_RequeuesRequestAtomically(t *testing.T) {
	db := setupCancelReleaseDB(t)
	defer db.Close()
	n, rider, requeued, err := repositories.NewTripRepo(db).CancelByDriver(context.Background(), "trip-1", 1, nil, 120)
	if err != nil || n != 1 || rider != 2 || requeued != "req-1" {
		t.Fatalf("n=%d rider=%d requeued=%q err=%v", n, rider, requeued, err)
	}
	if got := requestStatus(t, db, "req-1"); got != domain.RequestStatusPending {
		t.Fatalf("request status=%q, want PENDING", got)
	}
	var others, rejected int
	_ = db.QueryRow(`SELECT COUNT(*) FROM request_notifications WHERE request_id='req-1' AND driver_user_id != 1`).Scan(&others)
	_ = db.QueryRow(`SELECT COUNT(*) FROM request_notifications WHERE request_id='req-1' AND driver_user_id = 1 AND status = ?1`, domain.NotificationStatusRejected).Scan(&rejected)
	if others != 0 || rejected != 1 {
		t.Fatalf("notifications: others=%d rejected_for_canceller=%d", others, rejected)
	}
}

// When the rider already has another PENDING request the ride cannot be
// requeued; it must be cancelled, never left ASSIGNED to a dead trip.
func TestTripRepoCancelByDriver_CancelsWhenRequeueImpossible(t *testing.T) {
	db := setupCancelReleaseDB(t)
	defer db.Close()
	if _, err := db.Exec(`INSERT INTO ride_requests (id, rider_user_id, status, expires_at) VALUES ('req-2', 2, 'PENDING', '2099-12-31 23:59:59')`); err != nil {
		t.Fatal(err)
	}
	_, _, requeued, err := repositories.NewTripRepo(db).CancelByDriver(context.Background(), "trip-1", 1, nil, 120)
	if err != nil || requeued != "" {
		t.Fatalf("requeued=%q err=%v", requeued, err)
	}
	if got := requestStatus(t, db, "req-1"); got != domain.RequestStatusCancelled {
		t.Fatalf("request status=%q, want CANCELLED", got)
	}
}

func TestTripRepoCancelByRider_CancelsRequestInSameTx(t *testing.T) {
	db := setupCancelReleaseDB(t)
	defer db.Close()
	n, driver, err := repositories.NewTripRepo(db).CancelByRider(context.Background(), "trip-1", 2, nil)
	if err != nil || n != 1 || driver != 1 {
		t.Fatalf("n=%d driver=%d err=%v", n, driver, err)
	}
	if got := requestStatus(t, db, "req-1"); got != domain.RequestStatusCancelled {
		t.Fatalf("request status=%q, want CANCELLED", got)
	}
}

// After a driver cancel the old trip row stays CANCELLED_BY_DRIVER while the
// request is PENDING again. The native rider must still be able to cancel it.
func TestRiderCancelRequest_RequeuedAfterDriverCancel(t *testing.T) {
	db := setupCancelReleaseDB(t)
	defer db.Close()
	ctx := context.Background()
	if _, _, _, err := repositories.NewTripRepo(db).CancelByDriver(ctx, "trip-1", 1, nil, 120); err != nil {
		t.Fatal(err)
	}
	svc := NewRiderRequestAppService(db, &config.Config{}, nil)
	res, err := svc.CancelRequest(ctx, 2, "req-1", nil)
	if err != nil {
		t.Fatalf("cancel requeued request: %v", err)
	}
	if res.Result != "updated" || requestStatus(t, db, "req-1") != domain.RequestStatusCancelled {
		t.Fatalf("result=%q status=%q", res.Result, requestStatus(t, db, "req-1"))
	}
}

// A driver must not accept a ride they ordered themselves (shared users row):
// that farms the first-trips promo and the inviter's referral reward.
func TestTryAssign_RefusesOwnRide(t *testing.T) {
	db := setupTryAssignTestDB(t)
	defer db.Close()
	ctx := context.Background()
	_, _ = db.Exec(`INSERT INTO ride_requests (id, rider_user_id, status, expires_at) VALUES ('req-own', 1, 'PENDING', '2099-12-31 23:59:59')`)
	_, _ = db.Exec(`INSERT INTO request_notifications (request_id, driver_user_id, status) VALUES ('req-own', 1, 'SENT')`)
	assigned, _, err := NewAssignmentService(db, nil, nil, &config.Config{}).TryAssign(ctx, "req-own", 1)
	if err != nil || assigned {
		t.Fatalf("assigned=%v err=%v, want refused", assigned, err)
	}
	if got := requestStatus(t, db, "req-own"); got != domain.RequestStatusPending {
		t.Fatalf("request status=%q, want PENDING (rolled back)", got)
	}
}

// A rider already on a live trip must not get a second driver from another
// request (the create paths only ever blocked a second PENDING request).
func TestTryAssign_RefusesWhenRiderHasActiveTrip(t *testing.T) {
	db := setupTryAssignTestDB(t)
	defer db.Close()
	ctx := context.Background()
	for _, q := range []string{
		`INSERT INTO ride_requests (id, rider_user_id, status, expires_at) VALUES ('req-old', 2, 'ASSIGNED', '2099-12-31 23:59:59')`,
		`INSERT INTO trips (id, request_id, driver_user_id, rider_user_id, status) VALUES ('trip-old', 'req-old', 8, 2, 'STARTED')`,
		`INSERT INTO ride_requests (id, rider_user_id, status, expires_at) VALUES ('req-new', 2, 'PENDING', '2099-12-31 23:59:59')`,
		`INSERT INTO request_notifications (request_id, driver_user_id, status) VALUES ('req-new', 1, 'SENT')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if active, err := RiderHasActiveTrip(ctx, db, 2); err != nil || !active {
		t.Fatalf("RiderHasActiveTrip=%v err=%v", active, err)
	}
	assigned, _, err := NewAssignmentService(db, nil, nil, &config.Config{}).TryAssign(ctx, "req-new", 1)
	if err != nil || assigned {
		t.Fatalf("assigned=%v err=%v, want refused", assigned, err)
	}
	if got := requestStatus(t, db, "req-new"); got != domain.RequestStatusPending {
		t.Fatalf("request status=%q, want PENDING", got)
	}
}

// A STARTED trip whose driver vanished: it shows up as stale, and an admin can
// cancel it (no fare), which also cancels the request and frees the driver.
func TestAdminStaleTripListAndCancel(t *testing.T) {
	db := setupCancelReleaseDB(t)
	defer db.Close()
	ctx := context.Background()
	for _, q := range []string{
		`ALTER TABLE trips ADD COLUMN started_at TEXT`,
		`ALTER TABLE trips ADD COLUMN arrived_at TEXT`,
		`ALTER TABLE trips ADD COLUMN distance_m INTEGER NOT NULL DEFAULT 0`,
		`CREATE TABLE trip_locations (id INTEGER PRIMARY KEY AUTOINCREMENT, trip_id TEXT NOT NULL, lat REAL, lng REAL, ts TEXT NOT NULL)`,
		`UPDATE trips SET status = 'STARTED', started_at = datetime('now', '-5 hours') WHERE id = 'trip-1'`,
		`INSERT INTO trip_locations (trip_id, lat, lng, ts) VALUES ('trip-1', 41.3, 69.2, datetime('now', '-4 hours'))`,
		// A healthy live trip that must not be listed.
		`INSERT INTO ride_requests (id, rider_user_id, status, expires_at) VALUES ('req-live', 3, 'ASSIGNED', '2099-12-31 23:59:59')`,
		`INSERT INTO trips (id, request_id, driver_user_id, rider_user_id, status, started_at) VALUES ('trip-live', 'req-live', 9, 3, 'STARTED', datetime('now', '-5 hours'))`,
		`INSERT INTO trip_locations (trip_id, lat, lng, ts) VALUES ('trip-live', 41.3, 69.2, datetime('now', '-1 minutes'))`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	repo := repositories.NewTripRepo(db)
	stale, err := repo.ListStaleActiveTrips(ctx, 120)
	if err != nil {
		t.Fatal(err)
	}
	if len(stale) != 1 || stale[0].TripID != "trip-1" {
		t.Fatalf("stale=%+v, want only trip-1", stale)
	}
	n, driver, rider, err := repo.AdminCancel(ctx, "trip-1", "admin: driver unreachable")
	if err != nil || n != 1 || driver != 1 || rider != 2 {
		t.Fatalf("n=%d driver=%d rider=%d err=%v", n, driver, rider, err)
	}
	var st, by string
	_ = db.QueryRow(`SELECT status, cancelled_by FROM trips WHERE id='trip-1'`).Scan(&st, &by)
	if st != domain.TripStatusCancelled || by != "admin" {
		t.Fatalf("trip status=%q cancelled_by=%q", st, by)
	}
	if got := requestStatus(t, db, "req-1"); got != domain.RequestStatusCancelled {
		t.Fatalf("request status=%q, want CANCELLED", got)
	}
	if n, _, _, _ := repo.AdminCancel(ctx, "trip-1", "again"); n != 0 {
		t.Fatal("second cancel must be a no-op")
	}
}
