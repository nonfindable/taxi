package services

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/pressly/goose/v3"
	_ "modernc.org/sqlite"

	_ "taxi-mvp/db/migrations"
	"taxi-mvp/internal/repositories"
)

func openMigratedDB(t *testing.T, name string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+name+"?mode=memory&cache=shared")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := goose.SetDialect("sqlite3"); err != nil {
		t.Fatal(err)
	}
	goose.SetLogger(goose.NopLogger())
	if err := goose.UpContext(context.Background(), db, "../../db/migrations"); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return db
}

func TestApplyDriverVerification_PendingGuard(t *testing.T) {
	db := openMigratedDB(t, "verify_guard")
	ctx := context.Background()
	for _, q := range []string{
		`INSERT INTO users (id, telegram_id, role) VALUES (1, 111, 'rider')`,
		`INSERT INTO drivers (user_id, verification_status) VALUES (1, 'pending_approval')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}

	tg, err := ApplyDriverVerification(ctx, db, 1, "rejected")
	if err != nil || tg != 111 {
		t.Fatalf("reject: tg=%d err=%v", tg, err)
	}
	var cnt int
	var st string
	if err := db.QueryRow(`SELECT rejection_count, verification_status FROM drivers WHERE user_id = 1`).Scan(&cnt, &st); err != nil {
		t.Fatal(err)
	}
	if cnt != 1 || st != "rejected" {
		t.Fatalf("after reject: count=%d status=%q", cnt, st)
	}

	// A late approve click after the rejection must not approve the driver.
	_, err = ApplyDriverVerification(ctx, db, 1, "approved")
	var np *DriverNotPendingError
	if !errors.As(err, &np) || np.CurrentStatus != "rejected" || !errors.Is(err, repositories.ErrVerificationNotPending) {
		t.Fatalf("approve after reject: err=%v", err)
	}
	var role string
	if err := db.QueryRow(`SELECT d.verification_status, u.role FROM drivers d JOIN users u ON u.id = d.user_id WHERE d.user_id = 1`).Scan(&st, &role); err != nil {
		t.Fatal(err)
	}
	if st != "rejected" || role != "rider" {
		t.Fatalf("approve after reject changed state: status=%q role=%q", st, role)
	}

	// Re-submission → approve works once; a second approve is a no-op conflict.
	if _, err := db.Exec(`UPDATE drivers SET verification_status = 'pending_approval' WHERE user_id = 1`); err != nil {
		t.Fatal(err)
	}
	if _, err := ApplyDriverVerification(ctx, db, 1, "approved"); err != nil {
		t.Fatalf("approve: %v", err)
	}
	if err := db.QueryRow(`SELECT d.verification_status, u.role FROM drivers d JOIN users u ON u.id = d.user_id WHERE d.user_id = 1`).Scan(&st, &role); err != nil {
		t.Fatal(err)
	}
	if st != "approved" || role != "driver" {
		t.Fatalf("after approve: status=%q role=%q", st, role)
	}
	if _, err := ApplyDriverVerification(ctx, db, 1, "rejected"); !errors.As(err, &np) || np.CurrentStatus != "approved" {
		t.Fatalf("reject after approve: err=%v", err)
	}
	if _, err := ApplyDriverVerification(ctx, db, 999, "approved"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("unknown driver: err=%v", err)
	}
}

func TestAddDriverBalanceIdempotent_RejectsReplay(t *testing.T) {
	db := openMigratedDB(t, "topup_idem")
	ctx := context.Background()
	for _, q := range []string{
		`INSERT INTO users (id, telegram_id, role) VALUES (1, 111, 'driver')`,
		`INSERT INTO drivers (user_id, verification_status) VALUES (1, 'approved')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	svc := NewAdminService(db, repositories.NewAdminDriverRepository(db), repositories.NewPaymentRepository(db), repositories.NewTripStatsRepository(db))
	if err := svc.AddDriverBalanceIdempotent(ctx, 1, 5000, "", "req-1"); err != nil {
		t.Fatalf("first top-up: %v", err)
	}
	if err := svc.AddDriverBalanceIdempotent(ctx, 1, 5000, "", "req-1"); !errors.Is(err, ErrDuplicateTopUp) {
		t.Fatalf("replay: err=%v, want ErrDuplicateTopUp", err)
	}
	if err := svc.AddDriverBalanceIdempotent(ctx, 1, 1000, "", ""); err != nil {
		t.Fatalf("keyless top-up: %v", err)
	}
	var cash int64
	var payments int
	if err := db.QueryRow(`SELECT cash_balance FROM drivers WHERE user_id = 1`).Scan(&cash); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM payments WHERE driver_id = 1`).Scan(&payments); err != nil {
		t.Fatal(err)
	}
	if cash != 6000 || payments != 2 {
		t.Fatalf("cash=%d payments=%d, want 6000 and 2", cash, payments)
	}
}
