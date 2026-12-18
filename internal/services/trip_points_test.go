package services

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"testing"
	"time"

	"taxi-mvp/internal/config"
	"taxi-mvp/internal/domain"

	_ "modernc.org/sqlite"
)

func setupTripPointsTestDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", "file:trip_points_"+t.Name()+"?mode=memory&cache=shared")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	for _, q := range []string{
		`CREATE TABLE trips (
			id TEXT PRIMARY KEY,
			request_id TEXT NOT NULL,
			driver_user_id INTEGER NOT NULL,
			rider_user_id INTEGER NOT NULL,
			status TEXT NOT NULL,
			distance_m INTEGER NOT NULL DEFAULT 0,
			cancelled_at TEXT,
			cancelled_by TEXT,
			cancel_reason TEXT
		)`,
		`CREATE TABLE trip_locations (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			trip_id TEXT NOT NULL,
			lat REAL NOT NULL,
			lng REAL NOT NULL,
			ts TEXT NOT NULL
		)`,
		`INSERT INTO trips (id, request_id, driver_user_id, rider_user_id, status) VALUES ('t1', 'r1', 1, 2, 'STARTED')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	return db
}

func tripDistance(t *testing.T, db *sql.DB) int64 {
	t.Helper()
	var d int64
	if err := db.QueryRow(`SELECT distance_m FROM trips WHERE id = 't1'`).Scan(&d); err != nil {
		t.Fatal(err)
	}
	return d
}

func tripPointCount(t *testing.T, db *sql.DB) int {
	t.Helper()
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM trip_locations WHERE trip_id = 't1'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// ~100 m of latitude.
const hundredMetersLat = 0.0009

// While the app source is reporting, Telegram live-location points for the same
// trip must not add distance (or interleave with the app trace).
func TestAddPoint_TelegramIgnoredWhileAppActive(t *testing.T) {
	db := setupTripPointsTestDB(t)
	svc := NewTripService(db, nil, nil, nil, &config.Config{}, nil, nil, nil)
	ctx := context.Background()
	t0 := time.Now().Add(-time.Minute)

	if ok, reason, err := svc.AddPointFromSource(ctx, "t1", 1, 41.0, 69.0, t0, TripPointSourceApp, 10); err != nil || !ok {
		t.Fatalf("app point 0: ok=%v reason=%q err=%v", ok, reason, err)
	}
	// Telegram point 500 m away (would be a billable segment if it counted).
	ok, reason, err := svc.AddPoint(ctx, "t1", 1, 41.0+5*hundredMetersLat, 69.0, t0.Add(5*time.Second))
	if err != nil || ok || reason != "app location preferred" {
		t.Fatalf("telegram point: ok=%v reason=%q err=%v, want ignored", ok, reason, err)
	}
	if ok, reason, err := svc.AddPointFromSource(ctx, "t1", 1, 41.0+hundredMetersLat, 69.0, t0.Add(10*time.Second), TripPointSourceApp, 10); err != nil || !ok {
		t.Fatalf("app point 1: ok=%v reason=%q err=%v", ok, reason, err)
	}
	if d := tripDistance(t, db); d < 95 || d > 105 {
		t.Fatalf("distance_m = %d, want ~100 (app trace only)", d)
	}
	if n := tripPointCount(t, db); n != 2 {
		t.Fatalf("stored points = %d, want 2", n)
	}

	// Once the app has been quiet past the window, Telegram takes over again.
	svc.tripPointStateFor("t1").lastAppPointAt = time.Now().Add(-tripPointAppPreferredWindow - time.Second)
	if ok, reason, err := svc.AddPoint(ctx, "t1", 1, 41.0+2*hundredMetersLat, 69.0, t0.Add(20*time.Second)); err != nil || !ok {
		t.Fatalf("telegram after app quiet: ok=%v reason=%q err=%v", ok, reason, err)
	}
	if d := tripDistance(t, db); d < 195 || d > 205 {
		t.Fatalf("distance_m = %d, want ~200", d)
	}
}

// Points with a poor reported accuracy are ignored for either source.
func TestAddPoint_AccuracyFilter(t *testing.T) {
	db := setupTripPointsTestDB(t)
	svc := NewTripService(db, nil, nil, nil, &config.Config{}, nil, nil, nil)
	ctx := context.Background()
	for _, src := range []TripPointSource{TripPointSourceApp, TripPointSourceTelegram} {
		ok, reason, err := svc.AddPointFromSource(ctx, "t1", 1, 41.0, 69.0, time.Now(), src, TripPointAccuracyMaxMeters+1)
		if err != nil || ok || reason != "accuracy too low" {
			t.Fatalf("%s: ok=%v reason=%q err=%v, want accuracy too low", src, ok, reason, err)
		}
	}
	if n := tripPointCount(t, db); n != 0 {
		t.Fatalf("stored points = %d, want 0", n)
	}
}

// Concurrent points for one trip must each be measured from the latest stored
// point. Previously both read the same previous point, so the overlapping
// stretch was billed twice (here 100 + 200 = 300 m instead of 200 m).
func TestAddPoint_ConcurrentPointsNotDoubleCounted(t *testing.T) {
	db := setupTripPointsTestDB(t)
	svc := NewTripService(db, nil, nil, nil, &config.Config{}, nil, nil, nil)
	ctx := context.Background()
	t0 := time.Now().Add(-time.Minute)
	if _, _, err := svc.AddPoint(ctx, "t1", 1, 41.0, 69.0, t0); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for i, src := range []TripPointSource{TripPointSourceTelegram, TripPointSourceTelegram} {
		wg.Add(1)
		go func(i int, src TripPointSource) {
			defer wg.Done()
			step := float64(i + 1)
			_, _, err := svc.AddPointFromSource(ctx, "t1", 1, 41.0+step*hundredMetersLat, 69.0, t0.Add(time.Duration(10*(i+1))*time.Second), src, 0)
			errs <- err
		}(i, src)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if d := tripDistance(t, db); d < 195 || d > 205 {
		t.Fatalf("distance_m = %d, want ~200 (no double counting)", d)
	}
}

// A rider cannot cancel a STARTED trip: that would skip fare and commission.
func TestCancelByRider_StartedTripRejected(t *testing.T) {
	db := setupTripPointsTestDB(t)
	svc := NewTripService(db, nil, nil, nil, &config.Config{}, nil, nil, nil)
	_, err := svc.CancelByRider(context.Background(), "t1", 2)
	if !errors.Is(err, domain.ErrInvalidTransition) {
		t.Fatalf("err = %v, want ErrInvalidTransition", err)
	}
	var st string
	if err := db.QueryRow(`SELECT status FROM trips WHERE id = 't1'`).Scan(&st); err != nil {
		t.Fatal(err)
	}
	if st != domain.TripStatusStarted {
		t.Fatalf("status = %q, want STARTED", st)
	}
	// Repo guard too (defense in depth), bypassing the service state machine.
	n, _, err := svc.tripRepo.CancelByRider(context.Background(), "t1", 2, nil)
	if err != nil || n != 0 {
		t.Fatalf("repo CancelByRider on STARTED: n=%d err=%v, want 0 rows", n, err)
	}
}
