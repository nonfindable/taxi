package services

import (
	"context"
	"testing"
	"time"

	"taxi-mvp/internal/config"
	"taxi-mvp/internal/domain"
	"taxi-mvp/internal/legal"
	"taxi-mvp/internal/repositories"
)

type ctxKey struct{}

func TestFollowUpContext_SurvivesCallerCancel(t *testing.T) {
	parent, cancel := context.WithCancel(context.WithValue(context.Background(), ctxKey{}, "v"))
	cancel()
	ctx, done := followUpContext(parent)
	defer done()
	if ctx.Err() != nil || ctx.Value(ctxKey{}) != "v" {
		t.Fatalf("err=%v value=%v", ctx.Err(), ctx.Value(ctxKey{}))
	}
	if dl, ok := ctx.Deadline(); !ok || time.Until(dl) > followUpTimeout {
		t.Fatalf("deadline=%v ok=%v", dl, ok)
	}
}

// The client disconnects right after the driver's cancellation commits: the
// cancellation must still be counted.
func TestCancelByDriver_RecordsCancelAfterDisconnect(t *testing.T) {
	db := setupCancelReleaseDB(t)
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE driver_cancel_events (id INTEGER PRIMARY KEY, driver_user_id INTEGER, trip_id TEXT, created_at TEXT)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE users SET telegram_id = 0`); err != nil {
		t.Fatal(err)
	}
	ctx, disconnect := context.WithCancel(context.Background())
	defer disconnect()
	svc := NewTripService(db, repositories.NewTripRepo(db), nil, nil, &config.Config{}, nil, nil, nil)
	svc.OnRequestRequeued = func(string) { disconnect() } // first thing after the commit
	res, err := svc.CancelByDriver(ctx, "trip-1", 1)
	if err != nil || res.Status != domain.TripStatusCancelledByDriver {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM driver_cancel_events WHERE driver_user_id = 1`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("cancel events=%d err=%v, want 1", n, err)
	}
}

// A failed online update used to dereference a nil sql.Result.
func TestPulseDriverOnline_UpdateErrorDoesNotPanic(t *testing.T) {
	db := openMigratedDB(t, "pulse_update_error")
	for _, q := range []string{
		`INSERT INTO users (id, telegram_id, role) VALUES (1, 111, 'driver')`,
		`INSERT INTO drivers (user_id, verification_status, phone, car_type, color, plate, balance) VALUES (1, 'approved', '+998901112233', 'c', 'c', 'p', 100)`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if err := legal.NewService(db).AcceptActiveForTypes(context.Background(), 1, []string{legal.DocDriverTerms, legal.DocPrivacyPolicyDriver}, "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TRIGGER fail_update BEFORE UPDATE ON drivers BEGIN SELECT RAISE(ABORT, 'simulated'); END`); err != nil {
		t.Fatal(err)
	}
	svc := NewMatchService(db, nil, &config.Config{})
	svc.PulseDriverOnlineKnownFree(context.Background(), 1)
	if _, spawned := svc.lastNotifyRun.Load(int64(1)); spawned {
		t.Fatal("driver notified although the online update failed")
	}
}

// A panic while notifying a driver must not crash the process, and must release
// the driver's in-flight slot.
func TestSpawnNotifyDriver_PanicIsRecovered(t *testing.T) {
	svc := NewMatchService(nil, nil, &config.Config{}) // nil db panics inside the goroutine
	svc.SpawnNotifyDriverOfPendingRequests(context.Background(), 1)
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if _, inFlight := svc.notifyInFlight.Load(int64(1)); !inFlight {
			return
		}
	}
	t.Fatal("in-flight slot never released")
}
