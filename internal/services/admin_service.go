package services

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"taxi-mvp/internal/accounting"
	"taxi-mvp/internal/domain"
	"taxi-mvp/internal/models"
	"taxi-mvp/internal/repositories"
)

// DashboardSummary is returned by the admin dashboard endpoint.
type DashboardSummary struct {
	TotalDrivers        int64 `json:"total_drivers"`
	ActiveDrivers       int64 `json:"active_drivers"`
	InactiveDrivers     int64 `json:"inactive_drivers"`
	TotalDriverBalances int64 `json:"total_driver_balances"` // promo + cash (compat)
	TotalPromoBalances  int64 `json:"total_promo_balances"`  // platform promotional credit only
	TotalCashBalances   int64 `json:"total_cash_balances"`   // real-wallet leg
	TodaysTrips         int64 `json:"todays_trips"`
}

// AdminService coordinates admin-facing driver, payment, and dashboard operations.
type AdminService struct {
	db       *sql.DB
	drivers  repositories.AdminDriverRepository
	payments repositories.PaymentRepository
	trips    repositories.TripStatsRepository
	ledger   *repositories.DriverLedgerRepository
}

func adminIsMissingColumnErr(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "no such column") || strings.Contains(msg, "has no column")
}

// NewAdminService constructs an AdminService.
func NewAdminService(
	db *sql.DB,
	drivers repositories.AdminDriverRepository,
	payments repositories.PaymentRepository,
	trips repositories.TripStatsRepository,
) *AdminService {
	return &AdminService{
		db:       db,
		drivers:  drivers,
		payments: payments,
		trips:    trips,
		ledger:   repositories.NewDriverLedgerRepository(db),
	}
}

// ListDrivers returns admin DTOs with computed ACTIVE/INACTIVE status.
func (s *AdminService) ListDrivers(ctx context.Context) ([]models.AdminDriverDTO, error) {
	ds, err := s.drivers.ListDriversWithBalance(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]models.AdminDriverDTO, 0, len(ds))
	for _, d := range ds {
		status := "INACTIVE"
		if d.Balance > 0 {
			status = "ACTIVE"
		}
		out = append(out, models.AdminDriverDTO{
			DriverID:                     d.ID,
			Name:                         d.Name,
			Phone:                        d.Phone,
			CarModel:                     d.CarModel,
			PlateNumber:                  d.PlateNumber,
			PromoBalance:                 d.PromoBalance,
			CashBalance:                  d.CashBalance,
			Balance:                      d.Balance,
			TotalPaid:                    d.TotalPaid,
			Status:                       status,
			VerificationStatus:           d.VerificationStatus,
			DriverTermsOK:                d.HasDriverTerms != 0,
			UserTermsOK:                  d.HasUserTerms != 0,
			PrivacyOK:                    d.HasPrivacy != 0,
			DriverTermsAcceptedVersion:   d.AcceptedDriverTermsVersion,
			UserTermsAcceptedVersion:     d.AcceptedUserTermsVersion,
			PrivacyPolicyAcceptedVersion: d.AcceptedPrivacyVersion,
			LegacyUserTermsFlag:          d.UserTermsAcceptedLegacy,
			LegacyDriverTermsFlag:        d.DriverTermsLegacy,
		})
	}
	return out, nil
}

// ListRiders returns riders for the admin dashboard (Foydalanuvchilar).
func (s *AdminService) ListRiders(ctx context.Context) ([]models.AdminRiderDTO, error) {
	return s.drivers.ListRidersForAdmin(ctx)
}

// ListDriverLedger returns recent driver_ledger rows (audit: promo vs cash).
func (s *AdminService) ListDriverLedger(ctx context.Context, driverID int64, limit int) ([]models.DriverLedgerEntry, error) {
	if s.ledger == nil {
		return nil, nil
	}
	return s.ledger.ListByDriver(ctx, driverID, limit)
}

// DriverNotPendingError is returned when an approve/reject decision arrives for an application that is
// no longer awaiting review. CurrentStatus is the driver's verification_status at that moment.
// errors.Is(err, repositories.ErrVerificationNotPending) is true for it.
type DriverNotPendingError struct{ CurrentStatus string }

func (e *DriverNotPendingError) Error() string {
	return fmt.Sprintf("driver verification is not pending (current status %q)", e.CurrentStatus)
}

func (e *DriverNotPendingError) Unwrap() error { return repositories.ErrVerificationNotPending }

// SetDriverVerification sets verification_status to "approved" or "rejected". Returns the driver's Telegram ID for notification.
// See ApplyDriverVerification.
func (s *AdminService) SetDriverVerification(ctx context.Context, driverUserID int64, status string) (telegramID int64, err error) {
	return applyDriverVerification(ctx, s.db, s.drivers, driverUserID, status)
}

// ApplyDriverVerification is the single implementation of an admin approve/reject decision, shared by the
// admin HTTP API, the admin bot and the driver bot's admin callbacks.
//
//   - The status change only applies while the application is pending; otherwise a *DriverNotPendingError
//     (with the current status) is returned and nothing changes. sql.ErrNoRows when the driver is unknown.
//   - Reject clears documents and bumps rejection_count/last_rejected_at (migration 065).
//   - Approve promotes users.role and grants the signup promo once. The "profile approved" Telegram message
//     is NOT sent here: RunDriverApprovalNotifier is the only sender (approval_notified, migration 029).
//
// The rejection message to the driver is left to the caller (it owns the driver bot handle).
func ApplyDriverVerification(ctx context.Context, db *sql.DB, driverUserID int64, status string) (telegramID int64, err error) {
	return applyDriverVerification(ctx, db, repositories.NewAdminDriverRepository(db), driverUserID, status)
}

func applyDriverVerification(ctx context.Context, db *sql.DB, drivers repositories.AdminDriverRepository, driverUserID int64, status string) (int64, error) {
	if status != "approved" && status != "rejected" {
		return 0, fmt.Errorf("invalid verification status %q", status)
	}
	if err := drivers.UpdateVerificationStatus(ctx, driverUserID, status); err != nil {
		if errors.Is(err, repositories.ErrVerificationNotPending) {
			cur, serr := drivers.GetDriverVerificationStatus(ctx, driverUserID)
			if serr != nil {
				return 0, serr // sql.ErrNoRows: driver does not exist
			}
			return 0, &DriverNotPendingError{CurrentStatus: cur}
		}
		return 0, err
	}
	if status == "approved" && db != nil {
		if err := accounting.TryGrantSignupPromoOnce(ctx, db, driverUserID); err != nil {
			log.Printf("admin_service: signup promo on approve user_id=%d: %v", driverUserID, err)
		}
	}
	return drivers.GetDriverTelegramID(ctx, driverUserID)
}

// ErrDuplicateTopUp is returned by AddDriverBalanceIdempotent when the idempotency key was already used
// for this driver; the original top-up was applied and nothing changed this time.
var ErrDuplicateTopUp = errors.New("duplicate top-up request")

// adminTopUpRefType is the driver_ledger.reference_type for idempotent admin cash top-ups.
const adminTopUpRefType = "admin_topup"

// AddDriverBalance records a cash-wallet top-up only (not promotional credit). Creates driver_ledger CASH_TOPUP + payments deposit.
func (s *AdminService) AddDriverBalance(ctx context.Context, driverID int64, amountCents int64, note string) error {
	return s.AddDriverBalanceIdempotent(ctx, driverID, amountCents, note, "")
}

// AddDriverBalanceIdempotent is AddDriverBalance with an optional client idempotency key. When key is
// non-empty it is stored as the ledger reference_id (reference_type 'admin_topup'); the UNIQUE index on
// (driver_id, reference_type, reference_id) rejects a replay atomically, and ErrDuplicateTopUp is returned.
func (s *AdminService) AddDriverBalanceIdempotent(ctx context.Context, driverID int64, amountCents int64, note, idempotencyKey string) error {
	if amountCents <= 0 {
		return nil
	}
	if s.db == nil {
		return nil
	}
	key := strings.TrimSpace(idempotencyKey)
	if key == "" {
		return accounting.GrantCashTopUp(ctx, s.db, s.payments, driverID, amountCents, note)
	}
	err := accounting.GrantCashTopUpWithRef(ctx, s.db, s.payments, driverID, amountCents, note, adminTopUpRefType, key)
	if err != nil && IsUniqueConstraintErr(err) {
		return ErrDuplicateTopUp
	}
	return err
}

// AdminInputError is a business-rule rejection whose message is safe to show to the admin client
// (unlike raw database errors, which must stay server-side).
type AdminInputError struct{ Msg string }

func (e *AdminInputError) Error() string { return e.Msg }

func adminInputErr(format string, args ...interface{}) error {
	return &AdminInputError{Msg: fmt.Sprintf(format, args...)}
}

// AdjustDriverBalance applies a signed manual delta to the driver's cash wallet and total balance, and records an audit ledger entry.
// Does not create a payments row (admin-side correction only).
// Returns final balances and is_active flag after adjustment.
func (s *AdminService) AdjustDriverBalance(ctx context.Context, driverID int64, delta int64, reason string, adminID int64) (promoBalance, cashBalance, totalBalance int64, isActive int, err error) {
	if delta == 0 || s.db == nil {
		return 0, 0, 0, 0, adminInputErr("amount must be non-zero")
	}
	// Write lock first: the new balances are absolute values computed from this read, so a trip
	// commission or top-up committing in between would otherwise be overwritten.
	tx, err := accounting.BeginImmediateTx(ctx, s.db, "drivers")
	if err != nil {
		return 0, 0, 0, 0, err
	}
	defer func() { _ = tx.Rollback() }()

	var promo, cash, total int64
	if err := tx.QueryRowContext(ctx, `
		SELECT COALESCE(promo_balance, 0), COALESCE(cash_balance, 0), COALESCE(balance, 0)
		FROM drivers WHERE user_id = ?1`, driverID).Scan(&promo, &cash, &total); err != nil {
		return 0, 0, 0, 0, err
	}

	// Business rule: any decrease must come entirely from cash_balance; promo_balance is never reduced.
	if delta < 0 && -delta > cash {
		return 0, 0, 0, 0, adminInputErr("Promo balansni kamaytirib bo‘lmaydi")
	}

	newTotal := total + delta
	if newTotal < promo {
		return 0, 0, 0, 0, adminInputErr("new total balance (%d) cannot be less than promo_balance (%d)", newTotal, promo)
	}
	newCash := newTotal - promo
	if _, err := tx.ExecContext(ctx, `
		UPDATE drivers SET cash_balance = ?1, balance = ?2,
		  is_active = CASE WHEN ?2 <= 0 THEN 0 ELSE is_active END
		WHERE user_id = ?3`,
		newCash, newTotal, driverID); err != nil {
		return 0, 0, 0, 0, err
	}

	ledger := repositories.NewDriverLedgerRepository(s.db)
	refType := "admin_adjust"
	// Must be unique per adjustment: migration 042 adds a UNIQUE index on
	// (driver_id, reference_type, reference_id), so a reference keyed only on the
	// admin makes every adjustment after the first for a given driver/admin pair
	// fail the insert and roll back the balance update with it.
	refID := fmt.Sprintf("admin:%s:%s", strconv.FormatInt(adminID, 10), uuid.New().String())
	note := reason
	if note == "" {
		note = "Admin manual balance adjustment"
	}
	e := &models.DriverLedgerEntry{
		DriverID:      driverID,
		Bucket:        models.LedgerBucketCash,
		EntryType:     models.LedgerEntryManualAdjustment,
		Amount:        delta,
		ReferenceType: &refType,
		ReferenceID:   &refID,
		Note:          &note,
	}
	if err := ledger.InsertTx(ctx, tx, e); err != nil {
		return 0, 0, 0, 0, err
	}

	// Read back final balances and is_active for response.
	var promoFinal, cashFinal, totalFinal int64
	var isActiveFinal int
	if err := tx.QueryRowContext(ctx, `
		SELECT COALESCE(promo_balance,0), COALESCE(cash_balance,0), COALESCE(balance,0), COALESCE(is_active,0)
		FROM drivers WHERE user_id = ?1`, driverID).Scan(&promoFinal, &cashFinal, &totalFinal, &isActiveFinal); err != nil {
		return 0, 0, 0, 0, err
	}

	if err := tx.Commit(); err != nil {
		return 0, 0, 0, 0, err
	}
	return promoFinal, cashFinal, totalFinal, isActiveFinal, nil
}

// DeductDriverCashBalance deducts a positive amount from the driver's cash balance only (promo is never reduced).
// Caps deduction to available cash (effectiveDeduction = min(amount, cash_balance)).
// Returns final balances, is_active, actual deducted amount, and whether the request was capped.
// Records a MANUAL_DEDUCTION ledger entry when effectiveDeduction > 0; does not create any payments row.
func (s *AdminService) DeductDriverCashBalance(ctx context.Context, driverID int64, amount int64, reason string) (promoBalance, cashBalance, totalBalance int64, isActive int, deducted int64, wasCapped bool, err error) {
	if amount <= 0 || s.db == nil {
		return 0, 0, 0, 0, 0, false, adminInputErr("amount must be greater than zero")
	}
	// Write lock first: the new balances are absolute values computed from this read, so a trip
	// commission or top-up committing in between would otherwise be overwritten.
	tx, err := accounting.BeginImmediateTx(ctx, s.db, "drivers")
	if err != nil {
		return 0, 0, 0, 0, 0, false, err
	}
	defer func() { _ = tx.Rollback() }()

	var promo, cash, total int64
	var active int
	if err := tx.QueryRowContext(ctx, `
		SELECT COALESCE(promo_balance, 0), COALESCE(cash_balance, 0), COALESCE(balance, 0), COALESCE(is_active, 0)
		FROM drivers WHERE user_id = ?1`, driverID).Scan(&promo, &cash, &total, &active); err != nil {
		return 0, 0, 0, 0, 0, false, err
	}

	// effectiveDeduction = min(requested amount, cash_balance)
	effective := amount
	if effective > cash {
		effective = cash
	}
	wasCapped = effective < amount

	// Nothing to deduct (cash already zero) – treat as no-op success.
	if effective == 0 {
		return promo, cash, total, active, 0, wasCapped, nil
	}

	newCash := cash - effective
	newTotal := promo + newCash

	if _, err := tx.ExecContext(ctx, `
		UPDATE drivers SET cash_balance = ?1, balance = ?2,
		  is_active = CASE WHEN ?2 <= 0 THEN 0 ELSE is_active END
		WHERE user_id = ?3`,
		newCash, newTotal, driverID); err != nil {
		return 0, 0, 0, 0, 0, wasCapped, err
	}

	ledger := repositories.NewDriverLedgerRepository(s.db)
	refType := "admin_deduct"
	// Ensure reference_id is unique per deduction to avoid UNIQUE constraint conflicts
	// on (driver_id, reference_type, reference_id).
	refID := fmt.Sprintf("admin:dashboard:%d", time.Now().UnixNano())
	note := reason
	if note == "" {
		note = "Admin manual cash deduction"
	}
	e := &models.DriverLedgerEntry{
		DriverID:      driverID,
		Bucket:        models.LedgerBucketCash,
		EntryType:     models.LedgerEntryManualDeduction,
		Amount:        -effective,
		ReferenceType: &refType,
		ReferenceID:   &refID,
		Note:          &note,
	}
	if err := ledger.InsertTx(ctx, tx, e); err != nil {
		return 0, 0, 0, 0, 0, wasCapped, err
	}

	var promoFinal, cashFinal, totalFinal int64
	var isActiveFinal int
	if err := tx.QueryRowContext(ctx, `
		SELECT COALESCE(promo_balance,0), COALESCE(cash_balance,0), COALESCE(balance,0), COALESCE(is_active,0)
		FROM drivers WHERE user_id = ?1`, driverID).Scan(&promoFinal, &cashFinal, &totalFinal, &isActiveFinal); err != nil {
		return 0, 0, 0, 0, 0, wasCapped, err
	}

	if err := tx.Commit(); err != nil {
		return 0, 0, 0, 0, 0, wasCapped, err
	}
	return promoFinal, cashFinal, totalFinal, isActiveFinal, effective, wasCapped, nil
}

// ListPayments returns payment history, optionally filtered by driver.
func (s *AdminService) ListPayments(ctx context.Context, driverID *int64) ([]models.Payment, error) {
	return s.payments.ListPayments(ctx, driverID, nil, nil)
}

// GetDashboard computes summary stats for the admin dashboard.
func (s *AdminService) GetDashboard(ctx context.Context) (*DashboardSummary, error) {
	ds, err := s.drivers.ListDriversWithBalance(ctx)
	if err != nil {
		return nil, err
	}
	var summary DashboardSummary
	for _, d := range ds {
		summary.TotalDrivers++
		if d.Balance > 0 {
			summary.ActiveDrivers++
		} else {
			summary.InactiveDrivers++
		}
		summary.TotalDriverBalances += d.Balance
		summary.TotalPromoBalances += d.PromoBalance
		summary.TotalCashBalances += d.CashBalance
	}
	day := time.Now().UTC().Truncate(24 * time.Hour)
	tripsToday, err := s.trips.CountTripsForDay(ctx, day)
	if err != nil {
		return nil, err
	}
	summary.TodaysTrips = tripsToday
	return &summary, nil
}

// AdminMapDriver is a minimal view for the admin map (location + activity only).
type AdminMapDriver struct {
	ID                 int64   `json:"id"`
	LastLat            float64 `json:"last_lat"`
	LastLng            float64 `json:"last_lng"`
	IsActive           int     `json:"is_active"`
	LiveLocationActive int     `json:"live_location_active"`
	LastLocationAt     string  `json:"last_location_at,omitempty"`
}

// AdminMapRideRequest is the admin map view of a pending ride request (GET .../map/ride-requests).
// Rider join keys and rider_phone are always present at top level; rider_phone is "" when users.phone is null or blank.
type AdminMapRideRequest struct {
	ID         string  `json:"id"`
	UserID     int64   `json:"user_id"`
	TelegramID int64   `json:"telegram_id"`
	RiderPhone string  `json:"rider_phone"`
	RiderName  string  `json:"rider_name"`
	PickupLat  float64 `json:"pickup_lat"`
	PickupLng  float64 `json:"pickup_lng"`
	Status     string  `json:"status"`
}

// ListActiveDriversForMap returns drivers with valid coordinates for the admin map.
// IMPORTANT: it must include offline drivers too (is_active=0, live_location_active=0).
func (s *AdminService) ListActiveDriversForMap(ctx context.Context) ([]AdminMapDriver, error) {
	if s.db == nil {
		return nil, nil
	}
	cutoff := time.Now().UTC().Add(-90 * time.Second).Format("2006-01-02 15:04:05")

	// Prefer effective location (APP fresh wins) but stay backward compatible when DB isn't migrated.
	queryApp := `
		SELECT user_id,
		       last_lat, last_lng,
		       app_lat, app_lng, app_last_seen_at, COALESCE(app_location_active, 0),
		       COALESCE(is_active, 0),
		       COALESCE(live_location_active, 0), COALESCE(last_live_location_at, ''),
		       COALESCE(last_seen_at, '')
		FROM drivers
		WHERE (last_lat IS NOT NULL AND last_lng IS NOT NULL) OR (app_lat IS NOT NULL AND app_lng IS NOT NULL)`

	queryTelegramOnly := `
		SELECT user_id, last_lat, last_lng, COALESCE(is_active, 0), COALESCE(live_location_active, 0), COALESCE(last_seen_at, '')
		FROM drivers
		WHERE last_lat IS NOT NULL AND last_lng IS NOT NULL`

	rows, err := s.db.QueryContext(ctx, queryApp)
	appColsOK := true
	if err != nil && adminIsMissingColumnErr(err) {
		appColsOK = false
		rows, err = s.db.QueryContext(ctx, queryTelegramOnly)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AdminMapDriver
	for rows.Next() {
		var d AdminMapDriver
		if appColsOK {
			var (
				lastLat, lastLng sql.NullFloat64
				appLat, appLng   sql.NullFloat64
				appLast          sql.NullString
				appActive        int
				liveActive       int
				lastLiveAt       string
				lastSeenAt       string
			)
			if err := rows.Scan(&d.ID, &lastLat, &lastLng, &appLat, &appLng, &appLast, &appActive, &d.IsActive, &liveActive, &lastLiveAt, &lastSeenAt); err != nil {
				return nil, err
			}

			loc := EffectiveDriverLocation{
				AppLat:            appLat,
				AppLng:            appLng,
				AppLastSeenAt:     appLast,
				AppLocationActive: sql.NullInt64{Int64: int64(appActive), Valid: true},
				LastLat:           lastLat,
				LastLng:           lastLng,
			}
			eLat, eLng := GetEffectiveDriverLocation(loc)
			if eLat != 0 || eLng != 0 {
				d.LastLat, d.LastLng = eLat, eLng
			} else if lastLat.Valid && lastLng.Valid {
				d.LastLat, d.LastLng = lastLat.Float64, lastLng.Float64
			}

			// Mark driver "live" on map when:
			// - Native app location is fresh (<=90s), OR
			// - Telegram live flag is on (legacy admin-map semantics; do not gate by timestamp).
			appFresh := appActive == 1 && appLast.Valid && appLast.String != "" && appLast.String >= cutoff
			tgLive := liveActive == 1
			if appFresh || tgLive {
				d.LiveLocationActive = 1
			} else {
				d.LiveLocationActive = 0
			}

			// For display only.
			if appFresh && appLast.Valid {
				d.LastLocationAt = appLast.String
			} else {
				d.LastLocationAt = lastSeenAt
			}
		} else {
			if err := rows.Scan(&d.ID, &d.LastLat, &d.LastLng, &d.IsActive, &d.LiveLocationActive, &d.LastLocationAt); err != nil {
				return nil, err
			}
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// ListActiveRideRequestsForMap returns active ride requests with valid pickup coordinates.
func (s *AdminService) ListActiveRideRequestsForMap(ctx context.Context) ([]AdminMapRideRequest, error) {
	if s.db == nil {
		return nil, nil
	}

	// Only show requests on the admin map after rider confirmed the estimate and the request is dispatch-ready.
	// Backward compatible: if DB isn't migrated (missing columns), fall back to legacy listing.
	qStrict := `
		SELECT r.id, r.pickup_lat, r.pickup_lng, r.status,
			u.id, u.telegram_id, u.phone, u.name
		FROM ride_requests r
		LEFT JOIN users u ON u.id = r.rider_user_id
		WHERE r.pickup_lat IS NOT NULL AND r.pickup_lng IS NOT NULL
		  AND r.status = ?1
		  AND r.drop_lat IS NOT NULL AND r.drop_lng IS NOT NULL
		  AND COALESCE(r.estimated_price, 0) > 0
		  AND COALESCE(r.destination_confirmed, 0) = 1`
	qLegacy := `
		SELECT r.id, r.pickup_lat, r.pickup_lng, r.status,
			u.id, u.telegram_id, u.phone, u.name
		FROM ride_requests r
		LEFT JOIN users u ON u.id = r.rider_user_id
		WHERE r.pickup_lat IS NOT NULL AND r.pickup_lng IS NOT NULL
		  AND r.status = ?1`

	rows, err := s.db.QueryContext(ctx, qStrict, domain.RequestStatusPending)
	if err != nil && adminIsMissingColumnErr(err) {
		rows, err = s.db.QueryContext(ctx, qLegacy, domain.RequestStatusPending)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AdminMapRideRequest
	for rows.Next() {
		var r AdminMapRideRequest
		var uid sql.NullInt64
		var tid sql.NullInt64
		var phone, riderName sql.NullString
		if err := rows.Scan(&r.ID, &r.PickupLat, &r.PickupLng, &r.Status,
			&uid, &tid, &phone, &riderName); err != nil {
			return nil, err
		}
		if uid.Valid {
			r.UserID = uid.Int64
		}
		if tid.Valid {
			r.TelegramID = tid.Int64
		}
		if phone.Valid {
			r.RiderPhone = strings.TrimSpace(phone.String)
		}
		if riderName.Valid {
			r.RiderName = strings.TrimSpace(riderName.String)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
