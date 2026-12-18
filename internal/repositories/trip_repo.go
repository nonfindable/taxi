package repositories

import (
	"context"
	"database/sql"
	"fmt"

	"taxi-mvp/internal/domain"
)

// TripRepo performs trip table access (database queries only). All updates are conditional on current status for race safety.
type TripRepo struct {
	db *sql.DB
}

// NewTripRepo returns a TripRepo.
func NewTripRepo(db *sql.DB) *TripRepo {
	return &TripRepo{db: db}
}

// GetStatus returns the current status of the trip, or sql.ErrNoRows if not found.
func (r *TripRepo) GetStatus(ctx context.Context, tripID string) (status string, err error) {
	err = r.db.QueryRowContext(ctx, `SELECT status FROM trips WHERE id = ?1`, tripID).Scan(&status)
	return status, err
}

// UpdateToArrived sets status = ARRIVED, arrived_at = now() only when status = WAITING and driver matches.
func (r *TripRepo) UpdateToArrived(ctx context.Context, tripID string, driverUserID int64) (rowsAffected int64, err error) {
	res, err := r.db.ExecContext(ctx, `
		UPDATE trips SET status = ?1, arrived_at = datetime('now')
		WHERE id = ?2 AND driver_user_id = ?3 AND status = ?4`,
		domain.TripStatusArrived, tripID, driverUserID, domain.TripStatusWaiting)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// UpdateToStarted sets status = STARTED, started_at = now() when status is WAITING or ARRIVED and driver matches.
func (r *TripRepo) UpdateToStarted(ctx context.Context, tripID string, driverUserID int64) (rowsAffected int64, err error) {
	res, err := r.db.ExecContext(ctx, `
		UPDATE trips SET status = ?1, started_at = datetime('now')
		WHERE id = ?2 AND driver_user_id = ?3 AND status IN (?4, ?5)`,
		domain.TripStatusStarted, tripID, driverUserID, domain.TripStatusWaiting, domain.TripStatusArrived)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// UpdateToFinished sets status = FINISHED, finished_at = now(), fare_amount, rider_bonus_used when status = STARTED and driver matches. Does not modify distance_m. Returns rows affected.
func (r *TripRepo) UpdateToFinished(ctx context.Context, tripID string, driverUserID int64, fareAmount int64, riderBonusUsed int64) (rowsAffected int64, err error) {
	res, err := r.db.ExecContext(ctx, `
		UPDATE trips SET status = ?1, finished_at = datetime('now'), fare_amount = ?2, rider_bonus_used = ?3
		WHERE id = ?4 AND driver_user_id = ?5 AND status = ?6`,
		domain.TripStatusFinished, fareAmount, riderBonusUsed, tripID, driverUserID, domain.TripStatusStarted)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// UpdateToFinishedTx is the same as UpdateToFinished but uses an existing transaction (atomic finish + ledger + commission).
func (r *TripRepo) UpdateToFinishedTx(ctx context.Context, tx *sql.Tx, tripID string, driverUserID int64, fareAmount int64, riderBonusUsed int64) (rowsAffected int64, err error) {
	res, err := tx.ExecContext(ctx, `
		UPDATE trips SET status = ?1, finished_at = datetime('now'), fare_amount = ?2, rider_bonus_used = ?3
		WHERE id = ?4 AND driver_user_id = ?5 AND status = ?6`,
		domain.TripStatusFinished, fareAmount, riderBonusUsed, tripID, driverUserID, domain.TripStatusStarted)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// AddTripDistance increments trips.distance_m by segmentMeters only when status = STARTED (ensures live accumulation for GET /trip/:id).
func (r *TripRepo) AddTripDistance(ctx context.Context, tripID string, segmentMeters int64) (rowsAffected int64, err error) {
	res, err := r.db.ExecContext(ctx, `
		UPDATE trips SET distance_m = distance_m + ?1 WHERE id = ?2 AND status = ?3`,
		segmentMeters, tripID, domain.TripStatusStarted)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// GetTripDistanceAndFare returns distance_m, fare_amount (nullable), and status for the trip. Returns sql.ErrNoRows if not found.
func (r *TripRepo) GetTripDistanceAndFare(ctx context.Context, tripID string) (distanceM int64, fareAmount sql.NullInt64, status string, err error) {
	err = r.db.QueryRowContext(ctx, `SELECT distance_m, fare_amount, status FROM trips WHERE id = ?1`, tripID).
		Scan(&distanceM, &fareAmount, &status)
	return distanceM, fareAmount, status, err
}

// CancelByDriver sets status = CANCELLED_BY_DRIVER, cancelled_at, cancelled_by = "driver", optional cancel_reason.
func (r *TripRepo) CancelByDriver(ctx context.Context, tripID string, driverUserID int64, cancelReason *string) (rowsAffected int64, riderUserID int64, err error) {
	var reason interface{}
	if cancelReason != nil {
		reason = *cancelReason
	}
	// Only WAITING/ARRIVED are cancellable by the driver — never STARTED. A driver
	// who has started the ride must finish it; cancelling a started trip would
	// skip fare and commission entirely (defense-in-depth for the service guard).
	res, err := r.db.ExecContext(ctx, `
		UPDATE trips SET status = ?1, cancelled_at = datetime('now'), cancelled_by = ?2, cancel_reason = ?3
		WHERE id = ?4 AND driver_user_id = ?5 AND status IN (?6, ?7)`,
		domain.TripStatusCancelledByDriver, "driver", reason, tripID, driverUserID, domain.TripStatusWaiting, domain.TripStatusArrived)
	if err != nil {
		return 0, 0, err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return 0, 0, nil
	}
	// The parent request is deliberately NOT cancelled here. TripService decides:
	// a driver cancellation should put the ride back in the pool for someone else
	// rather than discard the rider's pickup, destination and estimate.
	_ = r.db.QueryRowContext(ctx, `SELECT rider_user_id FROM trips WHERE id = ?1`, tripID).Scan(&riderUserID)
	return n, riderUserID, nil
}

// CancelParentRideRequest moves the trip's ride_requests row from ASSIGNED to CANCELLED (terminal),
// so cancelled trips do not leave the request stuck in ASSIGNED forever. Best-effort.
func (r *TripRepo) CancelParentRideRequest(ctx context.Context, tripID string) {
	_, _ = r.db.ExecContext(ctx, `
		UPDATE ride_requests SET status = ?1
		WHERE id = (SELECT request_id FROM trips WHERE id = ?2) AND status = ?3`,
		domain.RequestStatusCancelled, tripID, domain.RequestStatusAssigned)
}

// RequeueParentRideRequest returns the trip's ride request to PENDING with a
// fresh TTL so another driver can take it, and reports the request id when it
// succeeds.
//
// Used when the DRIVER cancels. Previously that path cancelled the request
// outright, so the rider lost their pickup, destination and price estimate and
// had to walk the whole ordering flow again through no fault of their own.
// Falls back to leaving the request alone (caller cancels it) if it cannot be
// requeued — for example if the rider already has another PENDING request, which
// the one-pending-per-rider index forbids.
func (r *TripRepo) RequeueParentRideRequest(ctx context.Context, tripID string, ttlSeconds int) (requestID string, ok bool) {
	if ttlSeconds <= 0 {
		ttlSeconds = 120
	}
	var cancellingDriverID int64
	if err := r.db.QueryRowContext(ctx,
		`SELECT request_id, driver_user_id FROM trips WHERE id = ?1`, tripID).Scan(&requestID, &cancellingDriverID); err != nil || requestID == "" {
		return "", false
	}
	res, err := r.db.ExecContext(ctx, `
		UPDATE ride_requests
		SET status = ?1,
		    assigned_driver_user_id = NULL,
		    assigned_at = NULL,
		    radius_expanded_at = NULL,
		    expires_at = datetime('now', ?2)
		WHERE id = ?3 AND status = ?4`,
		domain.RequestStatusPending, fmt.Sprintf("+%d seconds", ttlSeconds), requestID, domain.RequestStatusAssigned)
	if err != nil {
		return "", false
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return "", false
	}
	// Clear the prior dispatch offers for this request. Every driver who was
	// already offered it (including everyone notified before the cancel) carries a
	// request_notifications row, and dispatch skips any driver that already has
	// one — so without this the requeued ride would be re-offered to nobody. A
	// fresh dispatch pass then re-notifies the eligible drivers from scratch.
	//
	// The exception is the driver who just cancelled: their row is kept and
	// marked REJECTED, so dispatch does not offer the ride straight back to them
	// and AssignmentService.TryAssign refuses a re-accept (it requires a SENT or
	// TIMEOUT offer) — a driver who walked away from this rider must not be able
	// to grab the same ride again from a stale button.
	_, _ = r.db.ExecContext(ctx, `DELETE FROM request_notifications WHERE request_id = ?1 AND driver_user_id != ?2`, requestID, cancellingDriverID)
	_, _ = r.db.ExecContext(ctx, `UPDATE request_notifications SET status = ?1 WHERE request_id = ?2 AND driver_user_id = ?3`,
		domain.NotificationStatusRejected, requestID, cancellingDriverID)
	return requestID, true
}

// CancelByRider sets status = CANCELLED_BY_RIDER, cancelled_at, cancelled_by = "rider", optional cancel_reason.
// Only applies to WAITING/ARRIVED trips.
func (r *TripRepo) CancelByRider(ctx context.Context, tripID string, riderUserID int64, cancelReason *string) (rowsAffected int64, driverUserID int64, err error) {
	var reason interface{}
	if cancelReason != nil {
		reason = *cancelReason
	}
	// Only WAITING/ARRIVED are cancellable by the rider — never STARTED. A ride
	// that is under way must be finished by the driver so fare and commission are
	// settled; cancelling it here would skip both (defense-in-depth for the
	// domain state machine, which also forbids STARTED -> CANCELLED_BY_RIDER).
	res, err := r.db.ExecContext(ctx, `
		UPDATE trips SET status = ?1, cancelled_at = datetime('now'), cancelled_by = ?2, cancel_reason = ?3
		WHERE id = ?4 AND rider_user_id = ?5 AND status IN (?6, ?7)`,
		domain.TripStatusCancelledByRider, "rider", reason, tripID, riderUserID, domain.TripStatusWaiting, domain.TripStatusArrived)
	if err != nil {
		return 0, 0, err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return 0, 0, nil
	}
	r.CancelParentRideRequest(ctx, tripID)
	_ = r.db.QueryRowContext(ctx, `SELECT driver_user_id FROM trips WHERE id = ?1`, tripID).Scan(&driverUserID)
	return n, driverUserID, nil
}
