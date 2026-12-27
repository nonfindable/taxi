package services

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"taxi-mvp/internal/repositories"
)

func newBalanceTestService(t *testing.T, name string) (*AdminService, *sql.DB) {
	t.Helper()
	db := openMigratedDB(t, name)
	for _, q := range []string{
		`INSERT INTO users (id, telegram_id, role) VALUES (1, 111, 'driver')`,
		`INSERT INTO drivers (user_id, verification_status, is_active, promo_balance, cash_balance, balance)
			VALUES (1, 'approved', 1, 3000, 0, 3000)`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	return NewAdminService(db, repositories.NewAdminDriverRepository(db), repositories.NewPaymentRepository(db), repositories.NewTripStatsRepository(db)), db
}

// A deduction with no cash to take changes nothing, so it must report the driver's real online state.
func TestDeductDriverCashBalance_NoCashReportsRealActiveState(t *testing.T) {
	svc, _ := newBalanceTestService(t, "deduct_no_cash")
	promo, cash, total, active, deducted, capped, err := svc.DeductDriverCashBalance(context.Background(), 1, 500, "test")
	if err != nil {
		t.Fatal(err)
	}
	if promo != 3000 || cash != 0 || total != 3000 || deducted != 0 || !capped {
		t.Fatalf("promo=%d cash=%d total=%d deducted=%d capped=%v", promo, cash, total, deducted, capped)
	}
	if active != 1 {
		t.Fatalf("is_active=%d, want 1", active)
	}
}

func TestAddDriverBalance_UnknownDriverRecordsNothing(t *testing.T) {
	svc, db := newBalanceTestService(t, "topup_unknown")
	if err := svc.AddDriverBalance(context.Background(), 999, 5000, ""); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("err=%v, want sql.ErrNoRows", err)
	}
	var ledger, payments int
	if err := db.QueryRow(`SELECT (SELECT COUNT(*) FROM driver_ledger), (SELECT COUNT(*) FROM payments)`).Scan(&ledger, &payments); err != nil {
		t.Fatal(err)
	}
	if ledger != 0 || payments != 0 {
		t.Fatalf("ledger=%d payments=%d, want none", ledger, payments)
	}
}
