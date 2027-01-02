package services

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"strings"
	"time"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
	"github.com/google/uuid"
	"taxi-mvp/internal/config"
	"taxi-mvp/internal/domain"
	"taxi-mvp/internal/legal"
	"taxi-mvp/internal/ws"
)

const assignmentLogErrMaxChars = 200

func assignmentTrunc(s string, max int) string {
	if max <= 0 || len(s) <= max {
		return s
	}
	if max < 4 {
		return s[:max]
	}
	return s[:max-3] + "..."
}

func assignmentErrStr(err error) string {
	if err == nil {
		return ""
	}
	return assignmentTrunc(err.Error(), assignmentLogErrMaxChars)
}

// AssignmentService assigns requests to drivers and runs the expiry worker.
type AssignmentService struct {
	db        *sql.DB
	riderBot  *tgbotapi.BotAPI
	driverBot *tgbotapi.BotAPI
	cfg       *config.Config
}

// NewAssignmentService returns an AssignmentService.
func NewAssignmentService(db *sql.DB, riderBot, driverBot *tgbotapi.BotAPI, cfg *config.Config) *AssignmentService {
	return &AssignmentService{db: db, riderBot: riderBot, driverBot: driverBot, cfg: cfg}
}

// TryAssign atomically assigns the request to the driver. Only one driver can accept (race-safe).
// Returns (true, tripID, nil) if assigned; (false, "", nil) if another driver already accepted.
func (s *AssignmentService) TryAssign(ctx context.Context, requestID string, driverUserID int64) (assigned bool, tripID string, err error) {
	if !legal.NewService(s.db).DriverHasActiveLegal(ctx, driverUserID) {
		return false, "", fmt.Errorf("assignment: driver %d missing active legal acceptances", driverUserID)
	}
	// Only an approved driver may take a ride. Automatic dispatch already filters
	// verification_status='approved', but accept is reachable directly (the
	// Telegram accept button on an old message, POST /driver/accept-request), and
	// the Telegram-initData auth path admits a pending/rejected driver — so the
	// approval gate must also live here, at the one chokepoint every accept passes.
	var vs sql.NullString
	if err := s.db.QueryRowContext(ctx, `SELECT verification_status FROM drivers WHERE user_id = ?1`, driverUserID).Scan(&vs); err != nil || !strings.EqualFold(strings.TrimSpace(vs.String), "approved") {
		return false, "", fmt.Errorf("assignment: driver %d not approved", driverUserID)
	}
	// Single transaction: ASSIGNED status, ACCEPTED notification, and trip insert commit or roll back
	// together, so a failed trip insert cannot leave the request stuck in ASSIGNED without a trip.
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, "", err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	res, err := tx.ExecContext(ctx, `
		UPDATE ride_requests
		SET status = ?1, assigned_driver_user_id = ?2, assigned_at = datetime('now')
		WHERE id = ?3 AND status = ?4 AND expires_at > datetime('now')`,
		domain.RequestStatusAssigned, driverUserID, requestID, domain.RequestStatusPending)
	if err != nil {
		return false, "", err
	}
	affected, _ := res.RowsAffected()
	if affected == 0 {
		return false, "", nil // another driver already accepted or request expired
	}
	// Eligibility is re-checked inside the transaction, after the CAS, so a
	// rejection rolls the request straight back to PENDING for other drivers.
	// Dispatch filters on all of these at offer time, but accept is reachable
	// directly (a stale Telegram button, POST /driver/accept-request with any
	// request id), so without this a driver who was never offered the ride, who
	// went offline, ran out of balance or is serving a cancellation cooldown could
	// still take it.
	if reason, eerr := s.driverAcceptIneligibleReason(ctx, tx, requestID, driverUserID); eerr != nil {
		return false, "", eerr
	} else if reason != "" {
		log.Printf("dispatch_audit: request=%s accept_rejected driver=%d reason=%s", requestID, driverUserID, reason)
		return false, "", nil
	}
	var riderUserID int64
	err = tx.QueryRowContext(ctx, `SELECT rider_user_id FROM ride_requests WHERE id = ?1`, requestID).Scan(&riderUserID)
	if err != nil {
		return false, "", err
	}
	// Mark this driver's notification as ACCEPTED (for dispatch log)
	_, _ = tx.ExecContext(ctx, `UPDATE request_notifications SET status = ?1 WHERE request_id = ?2 AND driver_user_id = ?3`,
		domain.NotificationStatusAccepted, requestID, driverUserID)

	// A previous driver may have accepted this request then cancelled it. The
	// requeue returns the request to PENDING but leaves the old, now-terminal
	// trips row in place, and trips.request_id is UNIQUE — so without clearing it
	// the INSERT below fails the unique constraint and no other driver can ever
	// take the requeued ride (the whole tx rolls back and the request stays
	// PENDING until it expires). The request is PENDING here, so any surviving
	// trip for it is necessarily non-active; never touch an active trip.
	//
	// The stale trip and its GPS trace are first copied into trips_archive /
	// trip_locations_archive (migration 070) in this same transaction, so the
	// cancellation history survives the reassignment.
	if err = archiveStaleTripsForRequestTx(ctx, tx, requestID); err != nil {
		return false, "", err
	}
	// Best-effort: drop any GPS points belonging to that stale trip. Orphaned
	// points are harmless (retention sweeps them) so a missing table in a minimal
	// test schema must not fail the assignment; the trips delete below is the one
	// that actually frees the UNIQUE request_id.
	_, _ = tx.ExecContext(ctx, `
		DELETE FROM trip_locations
		WHERE trip_id IN (
			SELECT id FROM trips
			WHERE request_id = ?1 AND status NOT IN (?2, ?3, ?4)
		)`,
		requestID, domain.TripStatusWaiting, domain.TripStatusArrived, domain.TripStatusStarted)
	if _, err = tx.ExecContext(ctx, `
		DELETE FROM trips
		WHERE request_id = ?1 AND status NOT IN (?2, ?3, ?4)`,
		requestID, domain.TripStatusWaiting, domain.TripStatusArrived, domain.TripStatusStarted); err != nil {
		return false, "", err
	}

	tripID = uuid.New().String()
	// The compare-and-swap above stops two drivers taking the same request, but
	// nothing stopped one driver taking two different requests: both offers pass
	// the "no active trip" filter at offer time, and accepting them touches
	// different ride_requests rows so the CAS never conflicts. The driver app
	// shows only one assigned trip (LIMIT 1), so the second rider waits forever
	// for a driver who is not coming. Re-check inside the transaction.
	insertRes, err := tx.ExecContext(ctx, `
		INSERT INTO trips (id, request_id, driver_user_id, rider_user_id, status)
		SELECT ?1, ?2, ?3, ?4, ?5
		WHERE NOT EXISTS (
			SELECT 1 FROM trips
			WHERE (driver_user_id = ?3 OR rider_user_id = ?4) AND status IN (?6, ?7, ?8)
		)`,
		tripID, requestID, driverUserID, riderUserID, domain.TripStatusWaiting,
		domain.TripStatusWaiting, domain.TripStatusArrived, domain.TripStatusStarted)
	if err != nil {
		return false, "", err
	}
	if inserted, _ := insertRes.RowsAffected(); inserted == 0 {
		// Driver — or the rider — already has an active trip. Roll back so the
		// request returns to PENDING (a rider mid-trip must not get a second driver).
		log.Printf("assignment_service: driver %d or rider %d already has an active trip; request %s left pending", driverUserID, riderUserID, requestID)
		return false, "", nil
	}
	if err := tx.Commit(); err != nil {
		return false, "", err
	}
	committed = true
	// The change is committed: a client that disconnects now must not cancel the
	// notifications and cleanup below.
	ctx, cancelFollowUp := followUpContext(ctx)
	defer cancelFollowUp()
	log.Printf("dispatch_audit: request=%s accepted_by=%d trip_id=%s", requestID, driverUserID, tripID)
	// Wake the dispatch loop for this request immediately: the request is now
	// ASSIGNED, so it should stop offering to further drivers without waiting out
	// its 1-second poll (event-driven dispatch; see services/dispatch_wake.go).
	signalDispatchChange(requestID)
	CloseDriverQueueOffersExcept(ctx, s.db, requestID, driverUserID, "accepted_by_other", true)

	var riderTelegramID int64
	err = s.db.QueryRowContext(ctx, `SELECT telegram_id FROM users WHERE id = ?1`, riderUserID).Scan(&riderTelegramID)
	if err == nil && riderTelegramID != 0 && !ShouldSkipRiderTripTelegramNotify(ctx, s.db, riderUserID) {
		chatID := riderTelegramID
		// Include driver info (phone first) so rider can contact the driver
		var driverPhone, carType, color, plate string
		var userPhone sql.NullString
		_ = s.db.QueryRowContext(ctx, `
			SELECT COALESCE(d.phone,''), COALESCE(d.car_type,''), COALESCE(d.color,''), COALESCE(d.plate,''), u.phone
			FROM drivers d JOIN users u ON u.id = d.user_id WHERE d.user_id = ?1`, driverUserID).
			Scan(&driverPhone, &carType, &color, &plate, &userPhone)
		phone := strings.TrimSpace(driverPhone)
		if phone == "" && userPhone.Valid && strings.TrimSpace(userPhone.String) != "" {
			phone = strings.TrimSpace(userPhone.String)
		}
		body := "🚗 Ҳайдовчи топилди!\n\nСизни қуйидаги ҳайдовчи олиб кетади:\n"
		if phone != "" {
			body += "📞 Телефон: " + phone + "\n"
		}
		if carType != "" {
			body += "🚗 " + carType
			if color != "" {
				body += ", " + color
			}
			body += "\n"
		} else if color != "" {
			body += "🚗 " + color + "\n"
		}
		if plate != "" {
			body += "🔢 " + plate + "\n"
		}
		msg := tgbotapi.NewMessage(chatID, body)
		if s.cfg.RiderMapURL != "" {
			riderMapURL := strings.TrimSuffix(s.cfg.RiderMapURL, "/") + "?trip_id=" + tripID
			msg.ReplyMarkup = riderMapWebAppKeyboard("📍 Ҳайдовчини кузатиш", riderMapURL)
		}
		if _, err := s.riderBot.Send(msg); err != nil {
			log.Printf("assignment_service: notify rider: %v", assignmentErrStr(err))
		}
		// Reply keyboard for trip-active state: Haydovchini kuzatish, Bekor qilish
		riderTripActiveKeyboard := tgbotapi.NewReplyKeyboard(
			tgbotapi.NewKeyboardButtonRow(
				tgbotapi.NewKeyboardButton("📍 Ҳайдовчини кузатиш"),
				tgbotapi.NewKeyboardButton("❌ Бекор қилиш"),
			),
		)
		riderTripActiveKeyboard.ResizeKeyboard = true
		kbMsg := tgbotapi.NewMessage(chatID, "Ҳайдовчини харитада кузатинг ёки сафарни бекор қилишингиз мумкин.")
		kbMsg.ReplyMarkup = riderTripActiveKeyboard
		if _, err := s.riderBot.Send(kbMsg); err != nil {
			log.Printf("assignment_service: notify rider keyboard: %v", assignmentErrStr(err))
		}
	}

	// Remove the offer message from every notified driver (including the accepter). Native app accept
	// uses the same TryAssign as the bot; without deleting the accepter's row, the Telegram inline
	// "Accept" stayed visible even after the trip was taken in the app.
	notifRows, err := s.db.QueryContext(ctx, `
		SELECT chat_id, message_id FROM request_notifications
		WHERE request_id = ?1 AND message_id != 0`,
		requestID)
	if err != nil {
		return true, tripID, nil
	}
	defer notifRows.Close()
	for notifRows.Next() {
		var chatID int64
		var messageID int
		if err := notifRows.Scan(&chatID, &messageID); err != nil {
			continue
		}
		// Delete the order message instead of sending "So'rov allaqachon olindi".
		if s.driverBot != nil && messageID != 0 {
			del := tgbotapi.NewDeleteMessage(chatID, messageID)
			if _, err := s.driverBot.Request(del); err != nil {
				log.Printf("assignment_service: delete order message chat=%d msg=%d: %v", chatID, messageID, assignmentErrStr(err))
			}
		}
	}
	// Truncation here leaves other drivers with a live Accept button for a ride
	// that is already taken; surface it rather than reporting a clean assign.
	if err := notifRows.Err(); err != nil {
		log.Printf("assignment_service: clear offer messages for request %s: %v", requestID, err)
	}
	return true, tripID, nil
}

// Reasons TryAssign refuses an accept for an ineligible driver (logged only).
const (
	acceptRejectOwnRide        = "own_ride"
	acceptRejectNotOffered     = "not_offered"
	acceptRejectDriverMissing  = "driver_missing"
	acceptRejectInactive       = "driver_inactive"
	acceptRejectManualOffline  = "manual_offline"
	acceptRejectNoBalance      = "balance_not_positive"
	acceptRejectCancelCooldown = "cancel_cooldown"
)

// driverAcceptIneligibleReason returns a non-empty reason when driverUserID may
// not accept requestID. Runs inside the TryAssign transaction.
//
// Rules mirror dispatch (MatchService.BroadcastRequest):
//   - the driver must actually have been offered this request: a
//     request_notifications row in SENT (offer live) or TIMEOUT (offer window
//     closed while the request is still PENDING; the Telegram button may still be
//     visible). REJECTED is refused: that is the driver who declined it, or — see
//     TripRepo.RequeueParentRideRequest — the driver who accepted and then
//     cancelled this very request.
//   - drivers.is_active = 1 and manual_offline = 0;
//   - balance > 0 unless INFINITE_DRIVER_BALANCE (same rule as dispatch);
//   - not serving a driver cancellation cooldown (driver_cancel_state).
func (s *AssignmentService) driverAcceptIneligibleReason(ctx context.Context, tx *sql.Tx, requestID string, driverUserID int64) (string, error) {
	// Rider and driver share one users row, so one person can order a ride and
	// accept it themselves — farming the first-trips promo and the inviter's
	// referral reward with no real passenger. Refuse before anything else.
	var requestRiderID int64
	if err := tx.QueryRowContext(ctx, `SELECT rider_user_id FROM ride_requests WHERE id = ?1`, requestID).Scan(&requestRiderID); err != nil {
		return "", err
	}
	if requestRiderID == driverUserID {
		return acceptRejectOwnRide, nil
	}
	var notifStatus string
	err := tx.QueryRowContext(ctx, `
		SELECT status FROM request_notifications
		WHERE request_id = ?1 AND driver_user_id = ?2
		ORDER BY id DESC LIMIT 1`, requestID, driverUserID).Scan(&notifStatus)
	if err == sql.ErrNoRows {
		return acceptRejectNotOffered, nil
	}
	if err != nil {
		return "", err
	}
	if notifStatus != domain.NotificationStatusSent && notifStatus != domain.NotificationStatusTimeout {
		return acceptRejectNotOffered, nil
	}

	var isActive, manualOffline, balance int64
	err = tx.QueryRowContext(ctx, `
		SELECT COALESCE(is_active, 0), COALESCE(manual_offline, 0), COALESCE(balance, 0)
		FROM drivers WHERE user_id = ?1`, driverUserID).Scan(&isActive, &manualOffline, &balance)
	if err == sql.ErrNoRows {
		return acceptRejectDriverMissing, nil
	}
	if err != nil {
		return "", err
	}
	if isActive != 1 {
		return acceptRejectInactive, nil
	}
	if manualOffline != 0 {
		return acceptRejectManualOffline, nil
	}
	if (s.cfg == nil || !s.cfg.InfiniteDriverBalance) && balance <= 0 {
		return acceptRejectNoBalance, nil
	}

	var cooldownTable int
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='driver_cancel_state'`).Scan(&cooldownTable); err != nil {
		return "", err
	}
	if cooldownTable > 0 {
		var onCooldown int
		if err := tx.QueryRowContext(ctx, `
			SELECT COUNT(*) FROM driver_cancel_state
			WHERE driver_user_id = ?1 AND cooldown_until IS NOT NULL AND cooldown_until > datetime('now')`,
			driverUserID).Scan(&onCooldown); err != nil {
			return "", err
		}
		if onCooldown > 0 {
			return acceptRejectCancelCooldown, nil
		}
	}
	return "", nil
}

// archiveStaleTripsForRequestTx copies every non-active trip for requestID, and
// its GPS points, into trips_archive / trip_locations_archive before TryAssign
// deletes them to free the UNIQUE trips.request_id. No-op when the archive
// tables do not exist (database not yet migrated to 070, or a minimal test
// schema) — the caller then falls back to the previous delete-only behaviour.
func archiveStaleTripsForRequestTx(ctx context.Context, tx *sql.Tx, requestID string) error {
	var n int
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name IN ('trips_archive','trip_locations_archive')`).Scan(&n); err != nil {
		return err
	}
	if n < 2 {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT OR IGNORE INTO trips_archive (
			id, request_id, driver_user_id, rider_user_id, status, started_at, finished_at,
			distance_m, fare_amount, cancelled_at, cancelled_by, cancel_reason,
			rider_bonus_used, arrived_at, arrived_rider_notified_at, archived_at, archive_reason)
		SELECT id, request_id, driver_user_id, rider_user_id, status, started_at, finished_at,
			distance_m, fare_amount, cancelled_at, cancelled_by, cancel_reason,
			rider_bonus_used, arrived_at, arrived_rider_notified_at, datetime('now'), 'request_reassigned'
		FROM trips
		WHERE request_id = ?1 AND status NOT IN (?2, ?3, ?4)`,
		requestID, domain.TripStatusWaiting, domain.TripStatusArrived, domain.TripStatusStarted); err != nil {
		return fmt.Errorf("archive stale trip: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT OR IGNORE INTO trip_locations_archive (id, trip_id, lat, lng, ts, archived_at)
		SELECT id, trip_id, lat, lng, ts, datetime('now')
		FROM trip_locations
		WHERE trip_id IN (
			SELECT id FROM trips
			WHERE request_id = ?1 AND status NOT IN (?2, ?3, ?4)
		)`,
		requestID, domain.TripStatusWaiting, domain.TripStatusArrived, domain.TripStatusStarted); err != nil {
		return fmt.Errorf("archive stale trip locations: %w", err)
	}
	return nil
}

// RunExpiryWorker runs every 5 seconds: marks expired PENDING requests as EXPIRED and notifies each rider "Haydovchi topilmadi."
func (s *AssignmentService) RunExpiryWorker(ctx context.Context) {
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			s.expireRequests(ctx)
			s.expireAbandonedRequests(ctx)
			ExpireStaleDriverQueueOffers(ctx, s.db, s.cfg)
		}
	}
}

// abandonedRequestTimeout is how long a PENDING request with no confirmed
// destination may sit before it is retired. Generous, because a rider browsing
// the destination list is legitimately mid-flow.
const abandonedRequestTimeout = 30 * time.Minute

// expireAbandonedRequests retires PENDING requests that never reached a
// confirmed destination.
//
// expireRequests only touches requests that were actually dispatched (drop set
// and destination_confirmed = 1). A rider who sent their pickup and then closed
// Telegram left a PENDING row that nothing could ever clear — and because only
// one PENDING request per rider is allowed, that one abandoned row blocked every
// future order they tried to place, permanently, with the only escape being a
// /cancel command they had no reason to know about.
//
// These are expired silently: they were never broadcast, so there is no "no
// driver found" to report. The rider simply finds ordering works again.
func (s *AssignmentService) expireAbandonedRequests(ctx context.Context) {
	cutoff := time.Now().UTC().Add(-abandonedRequestTimeout).Format("2006-01-02 15:04:05")
	res, err := s.db.ExecContext(ctx, `
		UPDATE ride_requests SET status = ?1
		WHERE status = ?2
		  AND COALESCE(destination_confirmed, 0) = 0
		  AND created_at <= ?3`,
		domain.RequestStatusExpired, domain.RequestStatusPending, cutoff)
	if err != nil {
		log.Printf("assignment_service: expire abandoned requests: %v", assignmentErrStr(err))
		return
	}
	if n, _ := res.RowsAffected(); n > 0 {
		log.Printf("assignment_service: retired %d abandoned request(s) with no confirmed destination", n)
	}
}

func (s *AssignmentService) expireRequests(ctx context.Context) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		log.Printf("assignment_service: begin tx: %v", assignmentErrStr(err))
		return
	}
	defer tx.Rollback()

	rows, err := tx.QueryContext(ctx, `
		UPDATE ride_requests SET status = ?1
		WHERE status = ?2 AND expires_at <= datetime('now')
		  AND drop_lat IS NOT NULL AND drop_lng IS NOT NULL
		  AND COALESCE(destination_confirmed, 0) = 1
		RETURNING id, rider_user_id`,
		domain.RequestStatusExpired, domain.RequestStatusPending)
	if err != nil {
		log.Printf("assignment_service: expire update: %v", assignmentErrStr(err))
		return
	}
	defer rows.Close()

	var riderUserIDs []int64
	var expiredRequestIDs []string
	for rows.Next() {
		var id string
		var riderUserID int64
		if err := rows.Scan(&id, &riderUserID); err != nil {
			continue
		}
		expiredRequestIDs = append(expiredRequestIDs, id)
		riderUserIDs = append(riderUserIDs, riderUserID)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return
	}
	if err := tx.Commit(); err != nil {
		log.Printf("assignment_service: commit: %v", assignmentErrStr(err))
		return
	}

	for _, requestID := range expiredRequestIDs {
		// Wake any dispatch loop still offering this now-expired request so it stops
		// promptly instead of waiting out its batch window (event-driven dispatch).
		signalDispatchChange(requestID)
		CloseAllDriverQueueOffers(ctx, s.db, requestID, "expired", false)
	}
	if len(expiredRequestIDs) > 0 {
		ws.NotifyDispatchChangedBurst()
	}

	for _, riderUserID := range riderUserIDs {
		if ShouldSkipRiderTripTelegramNotify(ctx, s.db, riderUserID) {
			continue
		}
		var telegramID int64
		err := s.db.QueryRowContext(ctx, `SELECT telegram_id FROM users WHERE id = ?1`, riderUserID).Scan(&telegramID)
		if err != nil || telegramID == 0 {
			continue
		}
		msg := tgbotapi.NewMessage(telegramID, "😔 Ҳозирча бўш ҳайдовчи топилмади.\n\nБироздан сўнг «🚕 Янги такси чақириш» орқали қайта уриниб кўринг.")
		msg.ReplyMarkup = tgbotapi.NewInlineKeyboardMarkup(
			tgbotapi.NewInlineKeyboardRow(
				tgbotapi.NewInlineKeyboardButtonData("Қайта қидириш", "search_again"),
			),
		)
		if _, err := s.riderBot.Send(msg); err != nil {
			log.Printf("assignment_service: notify rider expired: %v", assignmentErrStr(err))
		}
		// Restore main menu so rider has clear entry point
		mainMenu := tgbotapi.NewReplyKeyboard(
			tgbotapi.NewKeyboardButtonRow(
				tgbotapi.NewKeyboardButton("🚕 Такси чақириш"),
				tgbotapi.NewKeyboardButton("ℹ️ Ёрдам"),
			),
		)
		mainMenu.ResizeKeyboard = true
		kbMsg := tgbotapi.NewMessage(telegramID, "Янги сўров учун «Такси чақириш» ни босинг.")
		kbMsg.ReplyMarkup = mainMenu
		if _, err := s.riderBot.Send(kbMsg); err != nil {
			log.Printf("assignment_service: rider main menu after expiry: %v", assignmentErrStr(err))
		}
	}
}

// RunRadiusExpansionWorker runs periodically: after RadiusExpansionMinutes, expands radius to ExpandedRadiusKm and re-broadcasts.
func (s *AssignmentService) RunRadiusExpansionWorker(ctx context.Context, matchSvc *MatchService) {
	if matchSvc == nil {
		return
	}
	// A request is widened once expansionDelay of its life has elapsed, which is
	// the same as saying it has at most (ttl - expansionDelay) left to run.
	ttl, expansionDelay := s.radiusExpansionWindow()
	remainingAtExpansion := ttl - expansionDelay
	if remainingAtExpansion < 0 {
		remainingAtExpansion = 0
	}
	// Must land inside a window measured in seconds, so tick faster than a minute.
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			s.expandRadiusAndRebroadcast(ctx, matchSvc, remainingAtExpansion)
		}
	}
}

// radiusExpansionWindow returns the request TTL and how much of it elapses
// before the search radius widens.
//
// RADIUS_EXPANSION_MINUTES defaults to 5 minutes while REQUEST_EXPIRES_SECONDS
// defaults to 120, and the expansion query requires the request to still be
// unexpired — so with shipped defaults the widened search could never run at
// all, and riders in thin areas were told "no driver found" while drivers just
// outside the initial radius were never asked. Clamp the delay to a fraction of
// the actual TTL so expansion always gets a chance to fire.
func (s *AssignmentService) radiusExpansionWindow() (ttl, delay time.Duration) {
	ttl = 120 * time.Second
	if s.cfg != nil && s.cfg.RequestExpiresSeconds > 0 {
		ttl = time.Duration(s.cfg.RequestExpiresSeconds) * time.Second
	}
	maxDelay := ttl * 2 / 5 // widen once 40% of the window has elapsed

	delay = maxDelay
	if s.cfg != nil && s.cfg.RadiusExpansionMinutes > 0 {
		configured := time.Duration(s.cfg.RadiusExpansionMinutes) * time.Minute
		if configured <= maxDelay {
			delay = configured
		} else {
			log.Printf("assignment_service: RADIUS_EXPANSION_MINUTES=%d (%s) exceeds the usable window for a %s request TTL; widening after %s instead",
				s.cfg.RadiusExpansionMinutes, configured, ttl, maxDelay)
		}
	}
	if delay < time.Second {
		delay = time.Second
	}
	return ttl, delay
}

// expandRadiusAndRebroadcast widens requests that have at most
// remainingAtExpansion of their TTL left.
//
// Life remaining is measured from expires_at rather than created_at: the TTL is
// (re)set when the rider confirms, so created_at can be far older than the point
// at which dispatch actually started.
func (s *AssignmentService) expandRadiusAndRebroadcast(ctx context.Context, matchSvc *MatchService, remainingAtExpansion time.Duration) {
	remaining := fmt.Sprintf("+%d seconds", int(remainingAtExpansion.Seconds()))
	rows, err := s.db.QueryContext(ctx, `
		SELECT id FROM ride_requests
		WHERE status = ?1 AND expires_at > datetime('now')
		  AND (radius_expanded_at IS NULL)
		  AND radius_km < ?2
		  AND expires_at <= datetime('now', ?3)
		  AND drop_lat IS NOT NULL AND drop_lng IS NOT NULL
		  AND COALESCE(destination_confirmed, 0) = 1`,
		domain.RequestStatusPending, s.cfg.ExpandedRadiusKm, remaining)
	if err != nil {
		log.Printf("assignment_service: radius expansion query: %v", assignmentErrStr(err))
		return
	}
	defer rows.Close()
	for rows.Next() {
		var requestID string
		if err := rows.Scan(&requestID); err != nil {
			continue
		}
		_, err := s.db.ExecContext(ctx, `
			UPDATE ride_requests SET radius_km = ?1, radius_expanded_at = datetime('now')
			WHERE id = ?2 AND status = ?3 AND radius_expanded_at IS NULL`,
			s.cfg.ExpandedRadiusKm, requestID, domain.RequestStatusPending)
		if err != nil {
			continue
		}
		log.Printf("assignment_service: expanded radius for request %s to %.1f km, re-broadcasting", requestID, s.cfg.ExpandedRadiusKm)
		if err := matchSvc.BroadcastRequest(ctx, requestID); err != nil {
			log.Printf("assignment_service: re-broadcast: %v", assignmentErrStr(err))
		}
	}
}

// riderMapWebAppKeyboard returns an inline keyboard with one Web App button (opens Telegram Mini App).
// Uses custom type because tgbotapi.InlineKeyboardButton does not expose web_app in this library version.
func riderMapWebAppKeyboard(buttonText, webAppURL string) riderMapInlineKeyboard {
	return riderMapInlineKeyboard{
		InlineKeyboard: [][]riderMapWebAppButton{{
			{Text: buttonText, WebApp: &riderMapWebAppInfo{URL: webAppURL}},
		}},
	}
}

type riderMapInlineKeyboard struct {
	InlineKeyboard [][]riderMapWebAppButton `json:"inline_keyboard"`
}
type riderMapWebAppButton struct {
	Text   string              `json:"text"`
	WebApp *riderMapWebAppInfo `json:"web_app,omitempty"`
}
type riderMapWebAppInfo struct {
	URL string `json:"url"`
}
