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

// sqlExec is satisfied by *sql.DB and *sql.Tx.
type sqlExec interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// CancelByDriver sets status = CANCELLED_BY_DRIVER (WAITING/ARRIVED only) and,
// in the SAME transaction, releases the parent ride request: back to PENDING
// with a fresh TTL (requeueTTLSeconds > 0), or CANCELLED when it cannot be
// requeued (requeue disabled, or the rider already has another PENDING request,
// which the one-pending-per-rider index forbids).
//
// Atomic on purpose: the trip update used to commit on its own with the request
// update as a separate best-effort statement whose error was dropped, so one
// failed write left the request ASSIGNED to a cancelled trip forever — nothing
// sweeps ASSIGNED requests and the rider could neither re-order nor cancel.
//
// requeuedRequestID is set only when the request went back to PENDING.
func (r *TripRepo) CancelByDriver(ctx context.Context, tripID string, driverUserID int64, cancelReason *string, requeueTTLSeconds int) (rowsAffected int64, riderUserID int64, requeuedRequestID string, err error) {
	var reason interface{}
	if cancelReason != nil {
		reason = *cancelReason
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, 0, "", err
	}
	defer func() { _ = tx.Rollback() }()
	// Only WAITING/ARRIVED are cancellable by the driver — never STARTED. A driver
	// who has started the ride must finish it; cancelling a started trip would
	// skip fare and commission entirely (defense-in-depth for the service guard).
	res, err := tx.ExecContext(ctx, `
		UPDATE trips SET status = ?1, cancelled_at = datetime('now'), cancelled_by = ?2, cancel_reason = ?3
		WHERE id = ?4 AND driver_user_id = ?5 AND status IN (?6, ?7)`,
		domain.TripStatusCancelledByDriver, "driver", reason, tripID, driverUserID, domain.TripStatusWaiting, domain.TripStatusArrived)
	if err != nil {
		return 0, 0, "", err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return 0, 0, "", nil
	}
	var requestID string
	if err := tx.QueryRowContext(ctx, `SELECT request_id, rider_user_id FROM trips WHERE id = ?1`, tripID).Scan(&requestID, &riderUserID); err != nil {
		return 0, 0, "", err
	}
	requeued := false
	if requeueTTLSeconds > 0 {
		requeued, err = requeueRideRequest(ctx, tx, requestID, riderUserID, driverUserID, requeueTTLSeconds)
		if err != nil {
			return 0, 0, "", err
		}
	}
	if !requeued {
		if err := cancelRideRequest(ctx, tx, requestID); err != nil {
			return 0, 0, "", err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, 0, "", err
	}
	if requeued {
		requeuedRequestID = requestID
	}
	return n, riderUserID, requeuedRequestID, nil
}

// cancelRideRequest moves an ASSIGNED request to CANCELLED (terminal).
func cancelRideRequest(ctx context.Context, q sqlExec, requestID string) error {
	_, err := q.ExecContext(ctx, `UPDATE ride_requests SET status = ?1 WHERE id = ?2 AND status = ?3`,
		domain.RequestStatusCancelled, requestID, domain.RequestStatusAssigned)
	return err
}

// CancelParentRideRequest moves the trip's ride_requests row from ASSIGNED to CANCELLED (terminal),
// so cancelled trips do not leave the request stuck in ASSIGNED forever.
func (r *TripRepo) CancelParentRideRequest(ctx context.Context, tripID string) error {
	_, err := r.db.ExecContext(ctx, `
		UPDATE ride_requests SET status = ?1
		WHERE id = (SELECT request_id FROM trips WHERE id = ?2) AND status = ?3`,
		domain.RequestStatusCancelled, tripID, domain.RequestStatusAssigned)
	return err
}

// requeueRideRequest returns an ASSIGNED request to PENDING with a fresh TTL
// so another driver can take it. Reports false (no error) when it cannot be
// requeued: not ASSIGNED any more, or the rider already has another PENDING
// request (checked up front rather than tripping the unique index mid-tx).
//
// Used when the DRIVER cancels: the rider did nothing wrong and should not lose
// pickup, destination and estimate.
func requeueRideRequest(ctx context.Context, q sqlExec, requestID string, riderUserID, cancellingDriverID int64, ttlSeconds int) (bool, error) {
	var other int
	err := q.QueryRowContext(ctx, `SELECT 1 FROM ride_requests WHERE rider_user_id = ?1 AND status = ?2 AND id != ?3 LIMIT 1`,
		riderUserID, domain.RequestStatusPending, requestID).Scan(&other)
	if err == nil {
		return false, nil
	}
	if err != sql.ErrNoRows {
		return false, err
	}
	res, err := q.ExecContext(ctx, `
		UPDATE ride_requests
		SET status = ?1,
		    assigned_driver_user_id = NULL,
		    assigned_at = NULL,
		    radius_expanded_at = NULL,
		    expires_at = datetime('now', ?2)
		WHERE id = ?3 AND status = ?4`,
		domain.RequestStatusPending, fmt.Sprintf("+%d seconds", ttlSeconds), requestID, domain.RequestStatusAssigned)
	if err != nil {
		return false, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return false, nil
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
	if _, err := q.ExecContext(ctx, `DELETE FROM request_notifications WHERE request_id = ?1 AND driver_user_id != ?2`, requestID, cancellingDriverID); err != nil {
		return false, err
	}
	if _, err := q.ExecContext(ctx, `UPDATE request_notifications SET status = ?1 WHERE request_id = ?2 AND driver_user_id = ?3`,
		domain.NotificationStatusRejected, requestID, cancellingDriverID); err != nil {
		return false, err
	}
	return true, nil
}

// CancelByRider sets status = CANCELLED_BY_RIDER, cancelled_at, cancelled_by = "rider", optional cancel_reason,
// and cancels the parent ride request in the same transaction. Only applies to WAITING/ARRIVED trips.
func (r *TripRepo) CancelByRider(ctx context.Context, tripID string, riderUserID int64, cancelReason *string) (rowsAffected int64, driverUserID int64, err error) {
	var reason interface{}
	if cancelReason != nil {
		reason = *cancelReason
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, 0, err
	}
	defer func() { _ = tx.Rollback() }()
	// Only WAITING/ARRIVED are cancellable by the rider — never STARTED. A ride
	// that is under way must be finished by the driver so fare and commission are
	// settled; cancelling it here would skip both (defense-in-depth for the
	// domain state machine, which also forbids STARTED -> CANCELLED_BY_RIDER).
	res, err := tx.ExecContext(ctx, `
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
	var requestID string
	if err := tx.QueryRowContext(ctx, `SELECT request_id, driver_user_id FROM trips WHERE id = ?1`, tripID).Scan(&requestID, &driverUserID); err != nil {
		return 0, 0, err
	}
	if err := cancelRideRequest(ctx, tx, requestID); err != nil {
		return 0, 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, 0, err
	}
	return n, driverUserID, nil
}

// AdminCancel force-cancels a live trip (WAITING, ARRIVED or STARTED) on an
// admin's decision, with no fare and no commission, and cancels the parent
// request in the same transaction. It deliberately bypasses the trip state
// machine (STARTED may otherwise only become FINISHED): it is the way out for a
// ride that never really happened or cannot be finished (driver's phone died,
// app lost). For a ride that did happen, finish it instead so it is settled.
func (r *TripRepo) AdminCancel(ctx context.Context, tripID string, reason string) (rowsAffected int64, driverUserID, riderUserID int64, err error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, 0, 0, err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx, `
		UPDATE trips SET status = ?1, cancelled_at = datetime('now'), cancelled_by = 'admin', cancel_reason = ?2
		WHERE id = ?3 AND status IN (?4, ?5, ?6)`,
		domain.TripStatusCancelled, reason, tripID, domain.TripStatusWaiting, domain.TripStatusArrived, domain.TripStatusStarted)
	if err != nil {
		return 0, 0, 0, err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return 0, 0, 0, nil
	}
	var requestID string
	if err := tx.QueryRowContext(ctx, `SELECT request_id, driver_user_id, rider_user_id FROM trips WHERE id = ?1`, tripID).Scan(&requestID, &driverUserID, &riderUserID); err != nil {
		return 0, 0, 0, err
	}
	if err := cancelRideRequest(ctx, tx, requestID); err != nil {
		return 0, 0, 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, 0, 0, err
	}
	return n, driverUserID, riderUserID, nil
}

// StaleActiveTrip is a live trip that has not moved for a while (admin view).
type StaleActiveTrip struct {
	TripID       string `json:"trip_id"`
	Status       string `json:"status"`
	DriverUserID int64  `json:"driver_user_id"`
	RiderUserID  int64  `json:"rider_user_id"`
	DistanceM    int64  `json:"distance_m"`
	Since        string `json:"since"`         // when it entered its current status (UTC)
	LastPointAt  string `json:"last_point_at"` // last GPS point (UTC), "" if none
}

// ListStaleActiveTrips returns WAITING/ARRIVED/STARTED trips whose last sign of
// life (status change or GPS point) is older than olderThanMinutes. Nothing in
// the system ends these on its own, so admins need to find them.
func (r *TripRepo) ListStaleActiveTrips(ctx context.Context, olderThanMinutes int) ([]StaleActiveTrip, error) {
	if olderThanMinutes <= 0 {
		olderThanMinutes = 120
	}
	rows, err := r.db.QueryContext(ctx, `
		SELECT id, status, driver_user_id, rider_user_id, distance_m, since, COALESCE(last_pt, '')
		FROM (
			SELECT t.id, t.status, t.driver_user_id, t.rider_user_id, COALESCE(t.distance_m, 0) AS distance_m,
			       COALESCE(CASE t.status WHEN 'STARTED' THEN t.started_at WHEN 'ARRIVED' THEN t.arrived_at END,
			                (SELECT r.assigned_at FROM ride_requests r WHERE r.id = t.request_id), '') AS since,
			       (SELECT MAX(l.ts) FROM trip_locations l WHERE l.trip_id = t.id) AS last_pt
			FROM trips t
			WHERE t.status IN (?1, ?2, ?3)
		)
		WHERE MAX(since, COALESCE(last_pt, '')) < datetime('now', ?4)
		ORDER BY since`,
		domain.TripStatusWaiting, domain.TripStatusArrived, domain.TripStatusStarted, fmt.Sprintf("-%d minutes", olderThanMinutes))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []StaleActiveTrip{}
	for rows.Next() {
		var t StaleActiveTrip
		if err := rows.Scan(&t.TripID, &t.Status, &t.DriverUserID, &t.RiderUserID, &t.DistanceM, &t.Since, &t.LastPointAt); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}
