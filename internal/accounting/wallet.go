// Package accounting applies promo/cash wallet rules and append-only driver_ledger rows.
// Promo credit is platform-only (not withdrawable, not convertible to cash in this codebase).
package accounting

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"

	"taxi-mvp/internal/models"
	"taxi-mvp/internal/repositories"
)

// PaymentTXInserter inserts a payment row inside an existing transaction (e.g. trip commission).
type PaymentTXInserter interface {
	InsertPaymentTx(ctx context.Context, tx *sql.Tx, p *models.Payment) error
}

// GrantPromo credits promotional platform balance and records PROMO_GRANTED (not cash, not withdrawable).
func GrantPromo(ctx context.Context, db *sql.DB, driverID int64, amount int64, refType, refID, note string) error {
	if amount == 0 {
		return nil
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `
		UPDATE drivers SET promo_balance = promo_balance + ?1, balance = balance + ?1 WHERE user_id = ?2`,
		amount, driverID); err != nil {
		return err
	}
	ledger := repositories.NewDriverLedgerRepository(db)
	refT, refI := strPtr(refType), strPtr(refID)
	n := note
	e := &models.DriverLedgerEntry{
		DriverID:      driverID,
		Bucket:        models.LedgerBucketPromo,
		EntryType:     models.LedgerEntryPromoGranted,
		Amount:        amount,
		ReferenceType: refT,
		ReferenceID:   refI,
		Note:          &n,
	}
	if err := ledger.InsertTx(ctx, tx, e); err != nil {
		return err
	}
	return tx.Commit()
}

// GrantCashTopUp records admin (or future gateway) cash top-up: increases cash_balance only + ledger + payments row.
func GrantCashTopUp(ctx context.Context, db *sql.DB, pay PaymentTXInserter, driverID int64, amount int64, note string) error {
	return GrantCashTopUpWithRef(ctx, db, pay, driverID, amount, note, "", "")
}

// GrantCashTopUpWithRef is GrantCashTopUp with an optional ledger reference (type + id). When both are
// non-empty, the UNIQUE index idx_driver_ledger_driver_ref_type_id (migration 042) makes the top-up
// idempotent: a replay fails the ledger insert with a unique-constraint error and the whole transaction
// (including the balance increase) is rolled back. Returns sql.ErrNoRows when the driver does not exist.
func GrantCashTopUpWithRef(ctx context.Context, db *sql.DB, pay PaymentTXInserter, driverID int64, amount int64, note, refType, refID string) error {
	if amount <= 0 {
		return fmt.Errorf("amount must be positive")
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx, `
		UPDATE drivers SET cash_balance = cash_balance + ?1, balance = balance + ?1, total_paid = total_paid + ?1 WHERE user_id = ?2`,
		amount, driverID)
	if err != nil {
		return err
	}
	// Foreign keys are not enforced on Turso, so without this a mistyped driver id would record a
	// deposit and a ledger entry that credited nobody.
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return sql.ErrNoRows
	}
	noteCopy := note
	if noteCopy == "" {
		noteCopy = "Admin cash top-up (internal wallet; not promo credit)"
	}
	e := &models.DriverLedgerEntry{
		DriverID:  driverID,
		Bucket:    models.LedgerBucketCash,
		EntryType: models.LedgerEntryCashTopUp,
		Amount:    amount,
		Note:      &noteCopy,
	}
	if refType != "" && refID != "" {
		e.ReferenceType = &refType
		e.ReferenceID = &refID
	}
	ledger := repositories.NewDriverLedgerRepository(db)
	if err := ledger.InsertTx(ctx, tx, e); err != nil {
		return err
	}
	p := &models.Payment{
		DriverID: driverID,
		Amount:   amount,
		Type:     models.PaymentTypeDeposit,
		Note:     noteCopy,
	}
	if err := pay.InsertPaymentTx(ctx, tx, p); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE drivers SET is_active = CASE WHEN (promo_balance + cash_balance) > 0 THEN is_active ELSE 0 END WHERE user_id = ?1`,
		driverID); err != nil {
		return err
	}
	return tx.Commit()
}

// ApplyTripCommission records internal commission accrual, offsets against promo then cash, writes ledger rows,
// and optionally inserts a legacy payments row for admin exports. Does not represent bank settlement.
// Skipped when infiniteBalanceMode is true (no deduction, no commission ledger for that trip).
func ApplyTripCommission(ctx context.Context, db *sql.DB, pay PaymentTXInserter, driverID int64, tripID string, fareAmount, commission int64, percent int, infiniteBalanceMode bool) error {
	if infiniteBalanceMode || commission <= 0 {
		return nil
	}
	tx, err := beginImmediateTx(ctx, db)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := ApplyTripCommissionInTx(ctx, tx, db, pay, driverID, tripID, fareAmount, commission, percent, infiniteBalanceMode); err != nil {
		return err
	}
	return tx.Commit()
}

// beginImmediateTx starts a write (IMMEDIATE) transaction so balance reads and the deduction happen
// under one write lock (no deferred-lock upgrade race between read and write). database/sql has no
// portable BEGIN IMMEDIATE, so the first statement is a no-op write that acquires the write lock.
func beginImmediateTx(ctx context.Context, db *sql.DB) (*sql.Tx, error) {
	return BeginImmediateTx(ctx, db, "drivers")
}

// BeginImmediateTx starts a transaction whose first statement is a no-op write
// on table, so it holds the write lock before reading. Use it for any
// transaction that reads and then writes: on SQLite in WAL mode a deferred
// transaction that reads first fails with SQLITE_BUSY_SNAPSHOT the moment
// another connection commits in between, and busy_timeout cannot help. Taking
// the write lock up front makes it wait instead. Harmless on remote Turso.
// table must be a trusted identifier (a constant), never user input.
func BeginImmediateTx(ctx context.Context, db *sql.DB, table string) (*sql.Tx, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE `+table+` SET rowid = rowid WHERE 1 = 0`); err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	return tx, nil
}

// ApplyTripCommissionInTx is ApplyTripCommission without starting/committing a transaction.
// Reads driver balances from tx so promo/referral updates in the same transaction are visible.
func ApplyTripCommissionInTx(ctx context.Context, tx *sql.Tx, db *sql.DB, pay PaymentTXInserter, driverID int64, tripID string, fareAmount, commission int64, percent int, infiniteBalanceMode bool) error {
	if testSimulateCommissionError != nil {
		return testSimulateCommissionError
	}
	if infiniteBalanceMode || commission <= 0 {
		return nil
	}
	var promoBal, cashBal int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(promo_balance,0), COALESCE(cash_balance,0) FROM drivers WHERE user_id = ?1`, driverID).Scan(&promoBal, &cashBal); err != nil {
		return err
	}
	// Guard against already-negative balances: never "deduct" a negative amount (which would credit
	// the driver) and never push a bucket below zero.
	if promoBal < 0 {
		promoBal = 0
	}
	if cashBal < 0 {
		cashBal = 0
	}
	fromPromo := commission
	if fromPromo > promoBal {
		fromPromo = promoBal
	}
	rem := commission - fromPromo
	fromCash := rem
	if fromCash > cashBal {
		fromCash = cashBal
	}
	uncollected := rem - fromCash

	meta, _ := json.Marshal(map[string]interface{}{
		"commission_so_m":     commission,
		"fare_so_m":           fareAmount,
		"percent":             percent,
		"promo_offset_so_m":   fromPromo,
		"cash_offset_so_m":    fromCash,
		"uncollected_so_m":    uncollected,
		"internal_accrual":    true,
		"not_cash_settlement": true,
	})
	metaStr := string(meta)
	refTrip := "trip"
	// One ledger row per (driver_id, reference_type, reference_id); distinguish accrual vs bucket offsets.
	refAccrual := tripID + ":" + models.LedgerEntryCommissionAccrued
	refPromoOff := tripID + ":" + models.LedgerEntryPromoAppliedToCommission
	refCashOff := tripID + ":" + models.LedgerEntryCashAppliedToCommission
	ledger := repositories.NewDriverLedgerRepository(db)
	accrualNote := "Internal platform fee accrued on trip (not a bank payout; offset via promo/cash buckets below)."
	if err := ledger.InsertTx(ctx, tx, &models.DriverLedgerEntry{
		DriverID:      driverID,
		Bucket:        models.LedgerBucketPromo,
		EntryType:     models.LedgerEntryCommissionAccrued,
		Amount:        0,
		ReferenceType: &refTrip,
		ReferenceID:   &refAccrual,
		Note:          &accrualNote,
		MetadataJSON:  &metaStr,
	}); err != nil {
		return err
	}
	if fromPromo > 0 {
		pn := "Promo platform credit applied to internal commission offset (not withdrawal)."
		if err := ledger.InsertTx(ctx, tx, &models.DriverLedgerEntry{
			DriverID:      driverID,
			Bucket:        models.LedgerBucketPromo,
			EntryType:     models.LedgerEntryPromoAppliedToCommission,
			Amount:        -fromPromo,
			ReferenceType: &refTrip,
			ReferenceID:   &refPromoOff,
			Note:          &pn,
		}); err != nil {
			return err
		}
	}
	if fromCash > 0 {
		cn := "Cash wallet applied to internal commission offset (not a bank transfer)."
		if err := ledger.InsertTx(ctx, tx, &models.DriverLedgerEntry{
			DriverID:      driverID,
			Bucket:        models.LedgerBucketCash,
			EntryType:     models.LedgerEntryCashAppliedToCommission,
			Amount:        -fromCash,
			ReferenceType: &refTrip,
			ReferenceID:   &refCashOff,
			Note:          &cn,
		}); err != nil {
			return err
		}
	}
	deltaPromo := -fromPromo
	deltaCash := -fromCash
	if _, err := tx.ExecContext(ctx, `
		UPDATE drivers SET
			promo_balance = promo_balance + ?1,
			cash_balance = cash_balance + ?2,
			balance = balance + ?1 + ?2,
			is_active = CASE WHEN (promo_balance + ?1 + cash_balance + ?2) > 0 THEN is_active ELSE 0 END
		WHERE user_id = ?3`,
		deltaPromo, deltaCash, driverID); err != nil {
		return err
	}
	legacyNote := "Internal commission accrual offset against driver wallets (promo/cash); not a bank settlement."
	tripCopy := tripID
	// The payments row records what was actually deducted from the driver's wallets. When there is a
	// shortfall, the uncollected part was never taken and must not appear as a collected commission.
	deducted := fromPromo + fromCash
	// Also write the row when nothing could be collected: a commission that was
	// entirely uncollected is precisely the receivable worth recording, and
	// skipping it made the largest debts the most invisible.
	if pay != nil && (deducted > 0 || uncollected > 0) {
		if uncollected > 0 {
			legacyNote = fmt.Sprintf("%s Partial: %d of %d so'm collected (%d uncollected).", legacyNote, deducted, commission, uncollected)
		}
		if err := pay.InsertPaymentTx(ctx, tx, &models.Payment{
			DriverID: driverID,
			Amount:   deducted,
			Type:     models.PaymentTypeCommission,
			Note:     legacyNote,
			TripID:   &tripCopy,
			// Fee earned and the part still owed, as real columns. Previously the
			// shortfall lived only inside a metadata JSON string that nothing read,
			// so receivables could not be aged, chased, or reported.
			CommissionDue:     commission,
			UncollectedAmount: uncollected,
		}); err != nil {
			return err
		}
	}
	return nil
}

func strPtr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
