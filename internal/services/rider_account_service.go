package services

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"strings"

	"taxi-mvp/internal/accounting"
	"taxi-mvp/internal/domain"
)

// ErrRiderAccountActiveTrip is returned when deletion is requested while a trip
// is WAITING/ARRIVED/STARTED, whether the person is its passenger or its driver.
// They must finish or cancel it first — pulling the account out from under a live
// trip would strand the other side.
var ErrRiderAccountActiveTrip = errors.New("rider_account: active trip in progress")

// DeleteAccount implements DELETE /v1/rider/account (Google Play requires an
// in-app account deletion path for apps with login).
//
// PII is erased/anonymized rather than the row deleted: trips and ride_requests
// reference users.id, and fare/commission records must stay consistent. What
// happens, in one transaction:
//
//   - users: phone and name are cleared; telegram_id is replaced with -id (the
//     column is UNIQUE NOT NULL, and the negative sentinel cannot collide with a
//     real Telegram id, so the Telegram link is severed and the bots stop
//     recognizing the person).
//     Exception: when the person also has a driver account, telegram_id is kept.
//     Rider and driver share this row, and cutting the link would leave a driver
//     with a balance who cannot use the bot or register again with their phone.
//   - rider_login_codes for the phone are deleted (they key on the phone).
//   - rider_app_notifications for the user are deleted.
//   - every rider auth session is revoked and users.rider_token_version is
//     bumped — all devices are logged out, outstanding access tokens and live
//     trip WebSockets stop working the moment this returns.
//   - any still-PENDING ride request is cancelled so it cannot dispatch to a
//     driver after the account is gone.
//
// If the same person later returns to the Telegram bot, a fresh users row is
// created from their real telegram_id — deletion does not blocklist them.
func (s *RiderAuthService) DeleteAccount(ctx context.Context, userID int64) error {
	if s == nil || s.db == nil {
		return ErrRiderAuthInternal
	}
	if userID <= 0 {
		return ErrRiderAuthInternal
	}

	// Write lock first, so a driver accepting this rider's request cannot create a
	// trip between the check below and the commit.
	tx, err := accounting.BeginImmediateTx(ctx, s.db, "users")
	if err != nil {
		return ErrRiderAuthInternal
	}
	defer tx.Rollback()

	// No live trip, as passenger or as driver.
	var activeTripID string
	err = tx.QueryRowContext(ctx, `
		SELECT id FROM trips
		WHERE (rider_user_id = ?1 OR driver_user_id = ?1) AND status IN (?2, ?3, ?4)
		LIMIT 1`,
		userID, domain.TripStatusWaiting, domain.TripStatusArrived, domain.TripStatusStarted).Scan(&activeTripID)
	if err == nil {
		return ErrRiderAccountActiveTrip
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return ErrRiderAuthInternal
	}

	// Opening the driver bot once creates an empty drivers row; one that is approved
	// or has a phone is a real driver account or application.
	var hasDriverAccount bool
	if err := tx.QueryRowContext(ctx, `
		SELECT EXISTS (SELECT 1 FROM drivers WHERE user_id = ?1
			AND (TRIM(COALESCE(phone, '')) != '' OR verification_status = 'approved'))`,
		userID).Scan(&hasDriverAccount); err != nil {
		return ErrRiderAuthInternal
	}

	var phone sql.NullString
	if err := tx.QueryRowContext(ctx, `
		SELECT phone FROM users WHERE id = ?1`, userID).Scan(&phone); err != nil {
		// Unknown id: nothing to delete via this flow.
		return ErrRiderAuthInternal
	}

	// Sever identity. -id is unique per row, so repeated deletions cannot collide.
	// Do not require users.role=rider — dual-bot accounts often have role=driver.
	eraseIdentitySQL := `UPDATE users SET phone = NULL, name = NULL, telegram_id = -id WHERE id = ?1`
	if hasDriverAccount {
		// The driver account still needs its Telegram link.
		eraseIdentitySQL = `UPDATE users SET phone = NULL, name = NULL WHERE id = ?1`
	}
	if _, err := tx.ExecContext(ctx, eraseIdentitySQL, userID); err != nil {
		return ErrRiderAuthInternal
	}
	if phone.Valid && strings.TrimSpace(phone.String) != "" {
		if _, err := tx.ExecContext(ctx, `
			DELETE FROM rider_login_codes WHERE phone = ?1`, strings.TrimSpace(phone.String)); err != nil {
			return ErrRiderAuthInternal
		}
	}
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM rider_app_notifications WHERE rider_user_id = ?1`, userID); err != nil {
		return ErrRiderAuthInternal
	}
	// A PENDING request must not dispatch for an account that no longer exists.
	if _, err := tx.ExecContext(ctx, `
		UPDATE ride_requests SET status = ?2
		WHERE rider_user_id = ?1 AND status = ?3`,
		userID, domain.RequestStatusCancelled, domain.RequestStatusPending); err != nil {
		return ErrRiderAuthInternal
	}
	// Log out every device.
	if _, err := tx.ExecContext(ctx, `
		UPDATE rider_auth_sessions SET revoked = 1 WHERE user_id = ?1 AND revoked = 0`, userID); err != nil {
		return ErrRiderAuthInternal
	}
	// Invalidate every outstanding access token too (not just refresh tokens).
	if err := bumpRiderTokenVersion(ctx, tx, userID); err != nil {
		return ErrRiderAuthInternal
	}

	if err := tx.Commit(); err != nil {
		return ErrRiderAuthInternal
	}
	// user id only — the whole point is that nothing identifying remains.
	log.Printf("rider_account: deleted user_id=%d driver_account_kept=%t", userID, hasDriverAccount)
	// Close live trip sockets and drop pending WS tickets.
	s.notifySessionsRevoked(userID)
	return nil
}
