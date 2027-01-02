package services

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"log/slog"
	"math"
	"strings"
	"sync"
	"time"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
	"taxi-mvp/internal/abuse"
	"taxi-mvp/internal/accounting"
	"taxi-mvp/internal/config"
	"taxi-mvp/internal/domain"
	"taxi-mvp/internal/driverloc"
	"taxi-mvp/internal/legal"
	"taxi-mvp/internal/logger"
	"taxi-mvp/internal/repositories"
	"taxi-mvp/internal/utils"
	"taxi-mvp/internal/ws"
)

// Same window as dispatch: only Telegram live location updates count as fresh.
const tripPickupLiveFreshSeconds = 90

const tripLogErrMaxChars = 200

func tripTrunc(s string, max int) string {
	if max <= 0 || len(s) <= max {
		return s
	}
	if max < 4 {
		return s[:max]
	}
	return s[:max-3] + "..."
}

func tripErrStr(err error) string {
	if err == nil {
		return ""
	}
	return tripTrunc(err.Error(), tripLogErrMaxChars)
}

func tripIsMissingColumnErr(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "no such column") || strings.Contains(msg, "has no column")
}

func parseDriverLiveAtUTC(s string) (time.Time, error) {
	if t, err := time.ParseInLocation("2006-01-02 15:04:05", s, time.UTC); err == nil {
		return t, nil
	}
	return time.Parse(time.RFC3339, s)
}

// telegramBotAPI is implemented by *tgbotapi.BotAPI; narrowed for tests.
type telegramBotAPI interface {
	Send(c tgbotapi.Chattable) (tgbotapi.Message, error)
}

// TripService handles trip lifecycle: start, add points, finish, cancel; notifies rider and driver.
type TripService struct {
	db                   *sql.DB
	tripRepo             *repositories.TripRepo
	riderBot             telegramBotAPI
	driverBot            telegramBotAPI
	cfg                  *config.Config
	hub                  HubBroadcaster
	fareSvc              *FareService                   // optional; if set, fare comes from DB tiered settings
	payments             repositories.PaymentRepository // optional; legacy payments row on commission; nil skips InsertPaymentTx
	OnDriverStatusUpdate func(telegramID int64)         // optional; e.g. update driver's pinned status panel after trip finish
	// OnRequestRequeued is called when a driver cancellation returns a ride
	// request to the dispatch pool, so it can be broadcast to other drivers.
	// Optional; nil means the request simply waits for the expiry worker.
	OnRequestRequeued func(requestID string)

	// pointStates holds per-trip *tripPointState (AddPoint serialization and
	// source selection). Entries are removed when the trip leaves STARTED.
	pointStates sync.Map
}

// HubBroadcaster is the minimal interface for broadcasting trip events (optional; can be nil).
type HubBroadcaster interface {
	BroadcastToTrip(tripID string, event ws.Event)
}

// TripActionResult is the result of a trip state change: "updated" or "noop", and the trip status after the action.
type TripActionResult struct {
	Result string // "updated" or "noop"
	Status string // trip status after the action
}

// NewTripService returns a TripService. hub, fareSvc, and payments can be nil.
// riderBot and driverBot may be *tgbotapi.BotAPI or any type implementing telegramBotAPI (e.g. in tests).
func NewTripService(db *sql.DB, tripRepo *repositories.TripRepo, riderBot, driverBot telegramBotAPI, cfg *config.Config, hub HubBroadcaster, fareSvc *FareService, payments repositories.PaymentRepository) *TripService {
	if tripRepo == nil {
		tripRepo = repositories.NewTripRepo(db)
	}
	return &TripService{db: db, tripRepo: tripRepo, riderBot: riderBot, driverBot: driverBot, cfg: cfg, hub: hub, fareSvc: fareSvc, payments: payments}
}

func (s *TripService) pickupCoordsForTrip(ctx context.Context, tripID string) (pickupLat, pickupLng float64, err error) {
	err = s.db.QueryRowContext(ctx, `
		SELECT r.pickup_lat, r.pickup_lng FROM trips t
		JOIN ride_requests r ON r.id = t.request_id WHERE t.id = ?1`, tripID).Scan(&pickupLat, &pickupLng)
	return pickupLat, pickupLng, err
}

// ensureDriverNearPickup checks drivers.last_lat/lng against pickup using fresh Telegram live location (same rules as dispatch).
// op is a short label for logs (e.g. "mark_arrived", "start_trip").
func (s *TripService) ensureDriverNearPickup(ctx context.Context, tripID string, driverUserID int64, pickupLat, pickupLng float64, op string) error {
	maxM := int64(100)
	if s.cfg != nil && s.cfg.PickupStartMaxMeters > 0 {
		maxM = int64(s.cfg.PickupStartMaxMeters)
	}
	return s.ensureDriverNearPickupWithMaxM(ctx, tripID, driverUserID, pickupLat, pickupLng, op, maxM)
}

// ensureDriverNearPickupWithMaxM is the same as ensureDriverNearPickup, but uses an explicit max meters threshold.
// When maxM <= 0, the distance threshold is skipped (all other checks remain).
func (s *TripService) ensureDriverNearPickupWithMaxM(ctx context.Context, tripID string, driverUserID int64, pickupLat, pickupLng float64, op string, maxM int64) error {
	var lastLat, lastLng sql.NullFloat64
	var lastLive sql.NullString
	var liveActive int
	var appLat, appLng sql.NullFloat64
	var appLast sql.NullString
	var appActive int
	err := s.db.QueryRowContext(ctx, `
		SELECT last_lat, last_lng, last_live_location_at, COALESCE(live_location_active, 0),
		       app_lat, app_lng, app_last_seen_at, COALESCE(app_location_active, 0)
		FROM drivers WHERE user_id = ?1`, driverUserID).Scan(&lastLat, &lastLng, &lastLive, &liveActive, &appLat, &appLng, &appLast, &appActive)
	if err != nil && tripIsMissingColumnErr(err) {
		// Backward compatible: DB not migrated yet; fall back to Telegram-only fields.
		appLat, appLng = sql.NullFloat64{}, sql.NullFloat64{}
		appLast = sql.NullString{}
		appActive = 0
		err = s.db.QueryRowContext(ctx, `
			SELECT last_lat, last_lng, last_live_location_at, COALESCE(live_location_active, 0)
			FROM drivers WHERE user_id = ?1`, driverUserID).Scan(&lastLat, &lastLng, &lastLive, &liveActive)
	}
	if err != nil {
		if err == sql.ErrNoRows {
			log.Printf("trip_service: pickup_guard_reject op=%s trip_id=%s driver_user_id=%d reason=driver_row_missing", op, tripID, driverUserID)
			return domain.ErrDriverLocationStale
		}
		log.Printf("trip_service: pickup_guard_reject op=%s trip_id=%s driver_user_id=%d reason=driver_load_error detail=%v", op, tripID, driverUserID, tripErrStr(err))
		return err
	}
	if liveActive != 1 {
		log.Printf("trip_service: pickup_guard_reject op=%s trip_id=%s driver_user_id=%d reason=live_location_inactive (live_location_active!=1)", op, tripID, driverUserID)
		return domain.ErrLiveLocationInactive
	}
	if !lastLive.Valid || lastLive.String == "" {
		log.Printf("trip_service: pickup_guard_reject op=%s trip_id=%s driver_user_id=%d reason=last_live_location_at_missing", op, tripID, driverUserID)
		return domain.ErrDriverLocationStale
	}
	t, perr := parseDriverLiveAtUTC(lastLive.String)
	if perr != nil {
		log.Printf("trip_service: pickup_guard_reject op=%s trip_id=%s driver_user_id=%d reason=last_live_location_at_parse_error detail=%v raw=%q", op, tripID, driverUserID, tripErrStr(perr), tripTrunc(lastLive.String, tripLogErrMaxChars))
		return domain.ErrDriverLocationStale
	}
	age := time.Since(t)
	if age > time.Duration(tripPickupLiveFreshSeconds)*time.Second {
		log.Printf("trip_service: pickup_guard_reject op=%s trip_id=%s driver_user_id=%d reason=live_location_stale age_sec=%.1f max_sec=%d last_live_location_at=%s",
			op, tripID, driverUserID, age.Seconds(), tripPickupLiveFreshSeconds, tripTrunc(lastLive.String, tripLogErrMaxChars))
		return domain.ErrDriverLocationStale
	}
	if !lastLat.Valid || !lastLng.Valid {
		log.Printf("trip_service: pickup_guard_reject op=%s trip_id=%s driver_user_id=%d reason=driver_coords_missing", op, tripID, driverUserID)
		return domain.ErrDriverLocationStale
	}
	loc := EffectiveDriverLocation{
		AppLat:            appLat,
		AppLng:            appLng,
		AppLastSeenAt:     appLast,
		AppLocationActive: sql.NullInt64{Int64: int64(appActive), Valid: true},
		LastLat:           lastLat,
		LastLng:           lastLng,
	}
	dLat, dLng := GetEffectiveDriverLocation(loc)
	log.Println("Driver location source:", GetEffectiveDriverLocationSource(loc))
	distM := utils.HaversineMeters(dLat, dLng, pickupLat, pickupLng)
	if maxM > 0 && distM > float64(maxM) {
		log.Printf("trip_service: pickup_guard_reject op=%s trip_id=%s driver_user_id=%d reason=too_far_from_pickup distance_m=%.1f max_m=%d pickup=(%.6f,%.6f) driver=(%.6f,%.6f)",
			op, tripID, driverUserID, distM, maxM, pickupLat, pickupLng, dLat, dLng)
		return domain.ErrTooFarFromPickup
	}
	return nil
}

// ScheduleStartReminder schedules a one-off check after StartReminderSeconds. If trip is still WAITING,
// sends a reminder to the driver. If STARTED or FINISHED, does nothing. Safe to call once per trip creation.
// For MVP uses an in-memory timer; can be replaced by DB/job later.
func (s *TripService) ScheduleStartReminder(ctx context.Context, tripID string, driverUserID int64) {
	// Deliberately detached from the caller's context: accept handlers pass a request-scoped ctx
	// that is cancelled as soon as the response is sent, which silently killed the reminder.
	_ = ctx
	delay := time.Duration(s.cfg.StartReminderSeconds) * time.Second
	if delay <= 0 {
		delay = 60 * time.Second
	}
	log.Printf("trip_service: start reminder scheduled for trip %s in %v", tripID, delay)
	go func() {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		<-timer.C
		checkCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		var status string
		err := s.db.QueryRowContext(checkCtx, `SELECT status FROM trips WHERE id = ?1 AND driver_user_id = ?2`, tripID, driverUserID).Scan(&status)
		if err != nil {
			if err != sql.ErrNoRows {
				log.Printf("trip_service: start reminder load trip: %v", tripErrStr(err))
			}
			return
		}
		if status != domain.TripStatusWaiting {
			log.Printf("trip_service: start reminder skipped for trip %s (status=%s)", tripID, status)
			return
		}
		log.Printf("trip_service: start reminder fired for trip %s (no message sent)", tripID)
	}()
}

// StartTrip sets trip to STARTED from WAITING or ARRIVED. From WAITING, requires driver near pickup with fresh live location.
// From ARRIVED, proximity is not re-checked (driver already confirmed at pickup). Idempotent if already STARTED.
func (s *TripService) StartTrip(ctx context.Context, tripID string, driverUserID int64) (*TripActionResult, error) {
	current, err := s.tripRepo.GetStatus(ctx, tripID)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, domain.ErrTripNotFound
		}
		return nil, err
	}
	if current == domain.TripStatusStarted {
		logger.TripEvent("trip_start", tripID, "noop", logger.TripEventAttrs(driverUserID, 0)...)
		return &TripActionResult{Result: "noop", Status: domain.TripStatusStarted}, nil
	}
	if err := domain.ValidateTransition(current, domain.TripStatusStarted); err != nil {
		return nil, err
	}
	// The metered fare begins at STARTED, so require the driver to actually be at
	// pickup here — whether they came straight from WAITING or via ARRIVED.
	// Arrival itself is deliberately not distance-gated (the app ignores an
	// arrival rejection, which caused a WAITING/ARRIVED split-brain), so if start
	// from ARRIVED also skipped the check a driver could mark arrived from
	// anywhere and then start the meter far from the rider, billing the whole
	// approach drive. current is guaranteed WAITING or ARRIVED by the transition
	// check above.
	pickupLat, pickupLng, perr := s.pickupCoordsForTrip(ctx, tripID)
	if perr != nil {
		return nil, perr
	}
	if err := s.ensureDriverNearPickup(ctx, tripID, driverUserID, pickupLat, pickupLng, "start_trip"); err != nil {
		return nil, err
	}
	n, err := s.tripRepo.UpdateToStarted(ctx, tripID, driverUserID)
	if err != nil {
		return nil, err
	}
	if n == 0 {
		// Race: re-read status; if another request already started, treat as noop
		current, _ = s.tripRepo.GetStatus(ctx, tripID)
		if current == domain.TripStatusStarted {
			return &TripActionResult{Result: "noop", Status: domain.TripStatusStarted}, nil
		}
		return nil, domain.ErrInvalidTransition
	}
	// The change is committed: a client that disconnects now must not cancel the
	// notifications and cleanup below.
	ctx, cancelFollowUp := followUpContext(ctx)
	defer cancelFollowUp()
	var riderUserID int64
	_ = s.db.QueryRowContext(ctx, `SELECT rider_user_id FROM trips WHERE id = ?1`, tripID).Scan(&riderUserID)
	if riderUserID != 0 && !ShouldSkipRiderTripTelegramNotify(ctx, s.db, riderUserID) {
		var riderTelegramID int64
		if err := s.db.QueryRowContext(ctx, `SELECT telegram_id FROM users WHERE id = ?1`, riderUserID).Scan(&riderTelegramID); err == nil && riderTelegramID != 0 {
			// When trip starts, remove the cancel button from rider keyboard (keep only "Track driver").
			kb := tgbotapi.NewReplyKeyboard(
				tgbotapi.NewKeyboardButtonRow(
					tgbotapi.NewKeyboardButton("📍 Ҳайдовчини кузатиш"),
				),
			)
			kb.ResizeKeyboard = true
			msg := tgbotapi.NewMessage(riderTelegramID, "▶️ Сафар бошланди.\n\nЯхши йўл!")
			msg.ReplyMarkup = kb
			if _, err := s.riderBot.Send(msg); err != nil {
				log.Printf("trip_service: notify rider start: %v", tripErrStr(err))
			}
		}
	}
	if s.hub != nil {
		baseFare := int64(0)
		if s.fareSvc != nil {
			if settings, err := s.fareSvc.GetFareSettings(ctx); err == nil {
				baseFare = settings.BaseFare
			}
		}
		if baseFare == 0 && s.cfg != nil {
			baseFare = int64(s.cfg.StartingFee)
		}
		s.hub.BroadcastToTrip(tripID, ws.Event{
			Type:       "trip_started",
			TripStatus: domain.TripStatusStarted,
			Payload: map[string]interface{}{
				"trip_status": domain.TripStatusStarted,
				"distance_m":  int64(0),
				"distance_km": 0.0,
				"fare":        baseFare,
			},
		})
	}
	logger.TripEvent("trip_start", tripID, "updated", logger.TripEventAttrs(driverUserID, riderUserID)...)
	return &TripActionResult{Result: "updated", Status: domain.TripStatusStarted}, nil
}

// assertMarkArrivedDriverAndPickup checks trip exists, driver matches, and live location is near pickup (same rules as WAITING→ARRIVED).
func (s *TripService) assertMarkArrivedDriverAndPickup(ctx context.Context, tripID string, driverUserID int64) error {
	var dbDriver int64
	err := s.db.QueryRowContext(ctx, `SELECT driver_user_id FROM trips WHERE id = ?1`, tripID).Scan(&dbDriver)
	if err != nil {
		if err == sql.ErrNoRows {
			log.Printf("trip_service: mark_arrived_reject trip_id=%s driver_user_id=%d reason=trip_not_found", tripID, driverUserID)
			return domain.ErrTripNotFound
		}
		log.Printf("trip_service: mark_arrived_reject trip_id=%s driver_user_id=%d reason=trip_load_error detail=%v", tripID, driverUserID, tripErrStr(err))
		return err
	}
	if dbDriver != driverUserID {
		log.Printf("trip_service: mark_arrived_reject trip_id=%s driver_user_id=%d reason=driver_mismatch", tripID, driverUserID)
		return domain.ErrInvalidTransition
	}
	pickupLat, pickupLng, perr := s.pickupCoordsForTrip(ctx, tripID)
	if perr != nil {
		log.Printf("trip_service: mark_arrived_reject trip_id=%s driver_user_id=%d reason=pickup_coords_error detail=%v", tripID, driverUserID, tripErrStr(perr))
		return perr
	}
	if err := s.ensureDriverNearPickup(ctx, tripID, driverUserID, pickupLat, pickupLng, "mark_arrived"); err != nil {
		return err
	}
	return nil
}

type MarkArrivedOptions struct {
	// SkipPickupDistance disables only the pickup distance threshold, keeping live-location freshness checks.
	SkipPickupDistance bool
}

func (s *TripService) assertMarkArrivedDriverAndPickupWithOpts(ctx context.Context, tripID string, driverUserID int64, opts MarkArrivedOptions) error {
	var dbDriver int64
	err := s.db.QueryRowContext(ctx, `SELECT driver_user_id FROM trips WHERE id = ?1`, tripID).Scan(&dbDriver)
	if err != nil {
		if err == sql.ErrNoRows {
			log.Printf("trip_service: mark_arrived_reject trip_id=%s driver_user_id=%d reason=trip_not_found", tripID, driverUserID)
			return domain.ErrTripNotFound
		}
		log.Printf("trip_service: mark_arrived_reject trip_id=%s driver_user_id=%d reason=trip_load_error detail=%v", tripID, driverUserID, tripErrStr(err))
		return err
	}
	if dbDriver != driverUserID {
		log.Printf("trip_service: mark_arrived_reject trip_id=%s driver_user_id=%d reason=driver_mismatch", tripID, driverUserID)
		return domain.ErrInvalidTransition
	}
	pickupLat, pickupLng, perr := s.pickupCoordsForTrip(ctx, tripID)
	if perr != nil {
		log.Printf("trip_service: mark_arrived_reject trip_id=%s driver_user_id=%d reason=pickup_coords_error detail=%v", tripID, driverUserID, tripErrStr(perr))
		return perr
	}
	if opts.SkipPickupDistance {
		if err := s.ensureDriverNearPickupWithMaxM(ctx, tripID, driverUserID, pickupLat, pickupLng, "mark_arrived_app", 0); err != nil {
			return err
		}
		return nil
	}
	return s.ensureDriverNearPickup(ctx, tripID, driverUserID, pickupLat, pickupLng, "mark_arrived")
}

// assertMarkArrivedDriverMatches checks only trip.driver_user_id matches the caller.
// Used for ARRIVED noop retries so stale live location doesn't block rider notifications.
func (s *TripService) assertMarkArrivedDriverMatches(ctx context.Context, tripID string, driverUserID int64) error {
	var dbDriver int64
	err := s.db.QueryRowContext(ctx, `SELECT driver_user_id FROM trips WHERE id = ?1`, tripID).Scan(&dbDriver)
	if err != nil {
		if err == sql.ErrNoRows {
			log.Printf("trip_service: mark_arrived_reject trip_id=%s driver_user_id=%d reason=trip_not_found", tripID, driverUserID)
			return domain.ErrTripNotFound
		}
		log.Printf("trip_service: mark_arrived_reject trip_id=%s driver_user_id=%d reason=trip_load_error detail=%v", tripID, driverUserID, tripErrStr(err))
		return err
	}
	if dbDriver != driverUserID {
		log.Printf("trip_service: mark_arrived_reject trip_id=%s driver_user_id=%d reason=driver_mismatch", tripID, driverUserID)
		return domain.ErrInvalidTransition
	}
	return nil
}

// markArrivedNotifyEnterAndSend logs ARRIVED_NOTIFY_ENTER then notifyArrivedAtPickup (every driver Arrived press).
func (s *TripService) markArrivedNotifyEnterAndSend(ctx context.Context, tripID string, driverUserID int64) (riderUserID int64) {
	if err := s.db.QueryRowContext(ctx, `SELECT rider_user_id FROM trips WHERE id = ?1`, tripID).Scan(&riderUserID); err != nil {
		log.Printf("ARRIVED_NOTIFY_ENTER trip_id=%s driver_user_id=%d rider_user_id=0 trip_lookup_error=%v", tripID, driverUserID, tripErrStr(err))
		riderUserID = 0
	} else {
		log.Printf("ARRIVED_NOTIFY_ENTER trip_id=%s driver_user_id=%d rider_user_id=%d", tripID, driverUserID, riderUserID)
	}
	s.notifyArrivedAtPickup(ctx, tripID, driverUserID, riderUserID)
	return riderUserID
}

// MarkArrived sets status to ARRIVED from WAITING when the driver is near pickup (same checks as starting from WAITING).
func (s *TripService) MarkArrived(ctx context.Context, tripID string, driverUserID int64) (*TripActionResult, error) {
	return s.MarkArrivedWithOpts(ctx, tripID, driverUserID, MarkArrivedOptions{})
}

// MarkArrivedWithOpts is like MarkArrived but allows app-specific behavior tweaks.
func (s *TripService) MarkArrivedWithOpts(ctx context.Context, tripID string, driverUserID int64, opts MarkArrivedOptions) (*TripActionResult, error) {
	current, err := s.tripRepo.GetStatus(ctx, tripID)
	if err != nil {
		if err == sql.ErrNoRows {
			log.Printf("trip_service: mark_arrived_reject trip_id=%s driver_user_id=%d reason=trip_not_found", tripID, driverUserID)
			return nil, domain.ErrTripNotFound
		}
		log.Printf("trip_service: mark_arrived_reject trip_id=%s driver_user_id=%d reason=status_load_error detail=%v", tripID, driverUserID, tripErrStr(err))
		return nil, err
	}
	if current == domain.TripStatusArrived {
		// Trip is already ARRIVED: don't block retry notifications due to stale live location.
		if err := s.assertMarkArrivedDriverMatches(ctx, tripID, driverUserID); err != nil {
			return nil, err
		}
		_ = s.markArrivedNotifyEnterAndSend(ctx, tripID, driverUserID)
		return &TripActionResult{Result: "noop", Status: domain.TripStatusArrived}, nil
	}
	if err := domain.ValidateTransition(current, domain.TripStatusArrived); err != nil {
		log.Printf("trip_service: mark_arrived_reject trip_id=%s driver_user_id=%d reason=invalid_transition current_status=%s", tripID, driverUserID, current)
		return nil, err
	}
	if err := s.assertMarkArrivedDriverAndPickupWithOpts(ctx, tripID, driverUserID, opts); err != nil {
		return nil, err
	}
	n, err := s.tripRepo.UpdateToArrived(ctx, tripID, driverUserID)
	if err != nil {
		return nil, err
	}
	if n == 0 {
		current, _ = s.tripRepo.GetStatus(ctx, tripID)
		if current == domain.TripStatusArrived {
			_ = s.markArrivedNotifyEnterAndSend(ctx, tripID, driverUserID)
			return &TripActionResult{Result: "noop", Status: domain.TripStatusArrived}, nil
		}
		log.Printf("trip_service: mark_arrived_reject trip_id=%s driver_user_id=%d reason=update_affected_zero_rows status_after=%s", tripID, driverUserID, current)
		return nil, domain.ErrInvalidTransition
	}
	// The change is committed: a client that disconnects now must not cancel the
	// notifications and cleanup below.
	ctx, cancelFollowUp := followUpContext(ctx)
	defer cancelFollowUp()
	riderUserID := s.markArrivedNotifyEnterAndSend(ctx, tripID, driverUserID)
	if s.hub != nil {
		s.hub.BroadcastToTrip(tripID, ws.Event{
			Type:       "trip_arrived",
			TripStatus: domain.TripStatusArrived,
			Payload: map[string]interface{}{
				"trip_status": domain.TripStatusArrived,
			},
		})
	}
	logger.TripEvent("trip_arrived", tripID, "updated", logger.TripEventAttrs(driverUserID, riderUserID)...)
	return &TripActionResult{Result: "updated", Status: domain.TripStatusArrived}, nil
}

// riderTripActiveReplyKeyboard matches assignment flow: track map + cancel during WAITING/ARRIVED/STARTED.
func riderTripActiveReplyKeyboard() tgbotapi.ReplyKeyboardMarkup {
	kb := tgbotapi.NewReplyKeyboard(
		tgbotapi.NewKeyboardButtonRow(
			tgbotapi.NewKeyboardButton("📍 Ҳайдовчини кузатиш"),
			tgbotapi.NewKeyboardButton("❌ Бекор қилиш"),
		),
	)
	kb.ResizeKeyboard = true
	return kb
}

// arrivedRiderNotifyMaxAttempts: first try + 2 retries (300ms between attempts).
const (
	arrivedRiderNotifyMaxAttempts = 3
	arrivedRiderNotifyRetryDelay  = 300 * time.Millisecond
)

// telegramSendRiderArrivedMessage calls Telegram Bot API Send up to arrivedRiderNotifyMaxAttempts times.
// Logs each ATTEMPT; on success logs TELEGRAM_OK with message_id (confirmed API response). Returns last error if all fail.
func telegramSendRiderArrivedMessage(tripID string, chatID int64, bot telegramBotAPI, msg tgbotapi.Chattable) (tgbotapi.Message, error) {
	var lastErr error
	var zero tgbotapi.Message
	for attempt := 1; attempt <= arrivedRiderNotifyMaxAttempts; attempt++ {
		if attempt > 1 {
			time.Sleep(arrivedRiderNotifyRetryDelay)
		}
		log.Printf("ARRIVED_NOTIFY_RIDER_TELEGRAM_ATTEMPT trip_id=%s chat_id=%d attempt=%d/%d", tripID, chatID, attempt, arrivedRiderNotifyMaxAttempts)
		resp, err := bot.Send(msg)
		if err == nil {
			log.Printf("ARRIVED_NOTIFY_RIDER_TELEGRAM_OK trip_id=%s chat_id=%d message_id=%d attempt=%d", tripID, chatID, resp.MessageID, attempt)
			return resp, nil
		}
		lastErr = err
		log.Printf("ARRIVED_NOTIFY_RIDER_TELEGRAM_ERROR trip_id=%s chat_id=%d attempt=%d error=%v", tripID, chatID, attempt, tripErrStr(err))
	}
	return zero, lastErr
}

// Messages sent when the driver marks arrival. Package-level so tests can assert
// on which message went to whom without restating the wording.
const (
	arrivedRiderText       = "✅ Ҳайдовчи сизнинг манзилингизга етиб келди.\n\nСафар бошлашга тайёр: ҳайдовчи билан учрашинг. Ҳайдовчи сафарни бошлагач, йўл давом этади."
	arrivedDriverTextOK    = "✅ Мижозга етиб келдингиз. Йўловчига хабар юборилди. Сафарни бошлашингиз мумкин."
	arrivedDriverTextRetry = "⚠️ Мижозга хабар етмади. Илтимос, қайта уриниб кўринг."
)

func (s *TripService) notifyArrivedAtPickup(ctx context.Context, tripID string, driverUserID, riderUserID int64) {
	const riderText = arrivedRiderText
	const driverTextSuccess = arrivedDriverTextOK
	const driverTextRetry = arrivedDriverTextRetry

	log.Printf("ARRIVED_NOTIFY_BEGIN trip_id=%s driver_user_id=%d rider_user_id=%d", tripID, driverUserID, riderUserID)

	riderSent := false
	driverSent := false
	var riderFailureForDriverUX bool

	// Rider notify: always enter this function from MarkArrived after ARRIVED commit; validate then call Send (never bypass API when eligible).
	if riderUserID == 0 {
		log.Printf("ARRIVED_NOTIFY_SKIPPED trip_id=%s reason=%s detail=%s", tripID, "no_rider_user_id", "trips.rider_user_id is zero or missing")
	} else if ShouldSkipRiderTripTelegramNotify(ctx, s.db, riderUserID) {
		log.Printf("ARRIVED_NOTIFY_SKIPPED trip_id=%s reason=%s rider_user_id=%d", tripID, "rider_on_native_app", riderUserID)
	} else if s.riderBot == nil {
		log.Printf("ARRIVED_NOTIFY_SKIPPED trip_id=%s reason=%s detail=%s", tripID, "rider_bot_nil", "TripService.riderBot not configured")
	} else {
		var riderTelegramID int64
		err := s.db.QueryRowContext(ctx, `SELECT telegram_id FROM users WHERE id = ?1`, riderUserID).Scan(&riderTelegramID)
		if err != nil {
			if err == sql.ErrNoRows {
				log.Printf("ARRIVED_NOTIFY_SKIPPED trip_id=%s reason=%s detail=%s", tripID, "rider_user_not_found", "no users row for rider_user_id")
			} else {
				log.Printf("ARRIVED_NOTIFY_SKIPPED trip_id=%s reason=%s detail=%v", tripID, "rider_telegram_lookup_failed", tripErrStr(err))
			}
			log.Printf("ARRIVED_NOTIFY_FAILED trip_id=%s error=%v", tripID, tripErrStr(err))
			riderFailureForDriverUX = true
		} else if riderTelegramID <= 0 {
			log.Printf("ARRIVED_NOTIFY_SKIPPED trip_id=%s reason=%s detail=user_id=%d telegram_id=%d", tripID, "invalid_rider_telegram_id", riderUserID, riderTelegramID)
			log.Printf("ARRIVED_NOTIFY_FAILED trip_id=%s error=%v", tripID, tripErrStr(fmt.Errorf("rider telegram_id is zero or invalid (user_id=%d)", riderUserID)))
			riderFailureForDriverUX = true
		} else {
			chatID := riderTelegramID
			var primaryResp tgbotapi.Message
			var sendErr error
			if s.cfg != nil && strings.TrimSpace(s.cfg.RiderMapURL) != "" {
				riderMapURL := strings.TrimSuffix(s.cfg.RiderMapURL, "/") + "?trip_id=" + tripID
				m1 := tgbotapi.NewMessage(chatID, riderText)
				m1.ReplyMarkup = riderMapWebAppKeyboard("📍 Ҳайдовчини кузатиш", riderMapURL)
				primaryResp, sendErr = telegramSendRiderArrivedMessage(tripID, chatID, s.riderBot, m1)
				if sendErr == nil {
					m2 := tgbotapi.NewMessage(chatID, "Ҳайдовчини харитада кузатинг ёки сафарни бекор қилишингиз мумкин.")
					m2.ReplyMarkup = riderTripActiveReplyKeyboard()
					if _, err2 := telegramSendRiderArrivedMessage(tripID, chatID, s.riderBot, m2); err2 != nil {
						log.Printf("ARRIVED_NOTIFY_FAILED trip_id=%s error=%v", tripID, tripErrStr(fmt.Errorf("rider follow-up keyboard after primary message_id=%d: %w", primaryResp.MessageID, err2)))
					}
				}
			} else {
				riderMsg := tgbotapi.NewMessage(chatID, riderText)
				riderMsg.ReplyMarkup = riderTripActiveReplyKeyboard()
				primaryResp, sendErr = telegramSendRiderArrivedMessage(tripID, chatID, s.riderBot, riderMsg)
			}
			if sendErr != nil {
				log.Printf("ARRIVED_NOTIFY_FAILED trip_id=%s error=%v", tripID, tripErrStr(sendErr))
				riderFailureForDriverUX = true
			} else {
				riderSent = true
				log.Printf("ARRIVED_NOTIFY_SENT trip_id=%s rider_id=%d telegram_message_id=%d", tripID, riderUserID, primaryResp.MessageID)
			}
		}
	}

	driverMsgText := driverTextSuccess
	if riderFailureForDriverUX {
		driverMsgText = driverTextRetry
	}

	if ShouldSkipDriverTripTelegramNotify(ctx, s.db, driverUserID) {
		logger.ArrivedNotify("arrived_notify_driver_skipped", tripID,
			slog.String("reason", "driver_on_native_app"),
			slog.Int64("driver_user_id", driverUserID))
		logger.ArrivedNotify("arrived_notify_summary", tripID,
			slog.Bool("rider_sent", riderSent),
			slog.Bool("driver_sent", driverSent))
		return
	}
	if s.driverBot == nil {
		logger.ArrivedNotify("arrived_notify_driver_skipped", tripID,
			slog.String("reason", "driver_bot_nil"),
			slog.Int64("driver_user_id", driverUserID))
		logger.ArrivedNotify("arrived_notify_summary", tripID,
			slog.Bool("rider_sent", riderSent),
			slog.Bool("driver_sent", driverSent))
		return
	}
	var driverTelegramID int64
	err := s.db.QueryRowContext(ctx, `SELECT telegram_id FROM users WHERE id = ?1`, driverUserID).Scan(&driverTelegramID)
	if err != nil {
		logger.ArrivedNotify("arrived_notify_driver_skipped", tripID,
			slog.String("reason", "db_error"),
			slog.Int64("driver_user_id", driverUserID),
			slog.String("detail", err.Error()))
		logger.ArrivedNotify("arrived_notify_summary", tripID,
			slog.Bool("rider_sent", riderSent),
			slog.Bool("driver_sent", driverSent))
		return
	}
	if driverTelegramID == 0 {
		logger.ArrivedNotify("arrived_notify_driver_skipped", tripID,
			slog.String("reason", "driver_telegram_id_missing"),
			slog.Int64("driver_user_id", driverUserID))
		logger.ArrivedNotify("arrived_notify_summary", tripID,
			slog.Bool("rider_sent", riderSent),
			slog.Bool("driver_sent", driverSent))
		return
	}
	if _, err := s.driverBot.Send(tgbotapi.NewMessage(driverTelegramID, driverMsgText)); err != nil {
		logger.ArrivedNotify("arrived_notify_driver_skipped", tripID,
			slog.String("reason", "driver_send_failed"),
			slog.Int64("driver_user_id", driverUserID),
			slog.Int64("driver_telegram_id", driverTelegramID),
			slog.String("detail", err.Error()))
	} else {
		driverSent = true
		logger.ArrivedNotify("arrived_notify_driver_sent", tripID,
			slog.Int64("driver_user_id", driverUserID),
			slog.Int64("driver_telegram_id", driverTelegramID))
	}
	logger.ArrivedNotify("arrived_notify_summary", tripID,
		slog.Bool("rider_sent", riderSent),
		slog.Bool("driver_sent", driverSent))
}

// MinSpeedKmh is the minimum speed (km/h) for a segment to count toward fare distance (avoids GPS noise).
const MinSpeedKmh = 2.0

// MaxSpeedKmh is the upper bound for a billable segment. Anything faster is not
// a car on a road, so it is recorded but not charged to the rider. This is the
// ceiling that was missing: MinSpeedKmh is a floor, so an implausibly fast
// segment previously passed the check by definition.
const MaxSpeedKmh = 150.0

// maxSegmentMeters caps a single billable jump regardless of the time between
// points, covering the case where a stale or skewed timestamp makes an
// impossible distance look slow enough to pass.
const maxSegmentMeters = 5000.0

// TripPointSource identifies where a trip GPS point came from.
type TripPointSource string

const (
	// TripPointSourceTelegram is a Telegram live-location update (driver bot).
	TripPointSourceTelegram TripPointSource = "telegram"
	// TripPointSourceApp is a native/web app ping (POST /driver/location).
	TripPointSourceApp TripPointSource = "app"
)

// TripPointAccuracyMaxMeters is the worst reported GPS accuracy (meters) still
// used for the trip trace and fare distance. 0 / unknown accuracy is accepted.
const TripPointAccuracyMaxMeters = 50.0

// tripPointAppPreferredWindow: while the app source has sent a point for a trip
// within this window, Telegram live-location points for the same trip are
// ignored. Both sources report the same car; interleaving them made every
// Telegram/app pair a zig-zag segment and inflated the billed distance.
const tripPointAppPreferredWindow = 30 * time.Second

// tripPointState serializes AddPoint (and FinishTrip) per trip and remembers
// when the app source last reported.
type tripPointState struct {
	mu             sync.Mutex
	lastAppPointAt time.Time
}

func (s *TripService) tripPointStateFor(tripID string) *tripPointState {
	v, _ := s.pointStates.LoadOrStore(tripID, &tripPointState{})
	return v.(*tripPointState)
}

// forgetTripPoints drops the per-trip AddPoint state once the trip is no longer
// STARTED, so the map does not grow for the process lifetime.
func (s *TripService) forgetTripPoints(tripID string) {
	s.pointStates.Delete(tripID)
}

// AddPoint records a Telegram live-location point for a STARTED trip. It is the
// driver bot's entry point and keeps its original signature; see
// AddPointFromSource for the rules.
func (s *TripService) AddPoint(ctx context.Context, tripID string, driverUserID int64, lat, lng float64, ts time.Time) (accepted bool, ignoreReason string, err error) {
	return s.AddPointFromSource(ctx, tripID, driverUserID, lat, lng, ts, TripPointSourceTelegram, 0)
}

// AddPointFromSource appends a location only when trip status is STARTED. When the segment is valid
// (movement >= 5m, 2 < speed <= 150 km/h, <= 5 km) it is added to trips.distance_m so GET /trip/:id returns live distance.
//
//   - Calls for the same trip are serialized (per-trip mutex), and the previous-point read, point insert and
//     distance increment run in one transaction, so two concurrent points can never both be measured from the
//     same previous point (which double counted the segment).
//   - One source per trip: while the app has reported within tripPointAppPreferredWindow, Telegram points are
//     ignored entirely (not stored, so the trace stays a single chain). When the app goes quiet, Telegram resumes.
//   - accuracyM > TripPointAccuracyMaxMeters is ignored for either source (0 = unknown, accepted).
//
// Returns accepted (true if point was stored), ignoreReason (e.g. "trip not started", "movement too small"), and error.
func (s *TripService) AddPointFromSource(ctx context.Context, tripID string, driverUserID int64, lat, lng float64, ts time.Time, source TripPointSource, accuracyM float64) (accepted bool, ignoreReason string, err error) {
	st := s.tripPointStateFor(tripID)
	st.mu.Lock()
	defer st.mu.Unlock()

	now := time.Now()
	if source == TripPointSourceApp {
		// Mark the app as live before the accuracy filter: a poor fix still proves
		// the app is reporting, and Telegram must not take over the trace.
		st.lastAppPointAt = now
	}
	if accuracyM > TripPointAccuracyMaxMeters {
		logger.DriverLocation(tripID, driverUserID, "ignored", "accuracy too low")
		return false, "accuracy too low", nil
	}
	if source == TripPointSourceTelegram && !st.lastAppPointAt.IsZero() && now.Sub(st.lastAppPointAt) < tripPointAppPreferredWindow {
		logger.DriverLocation(tripID, driverUserID, "ignored", "app location preferred")
		return false, "app location preferred", nil
	}

	tx, err := accounting.BeginImmediateTx(ctx, s.db, "trips") // read-then-write: take the write lock first
	if err != nil {
		return false, "", err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	var status string
	err = tx.QueryRowContext(ctx, `SELECT status FROM trips WHERE id = ?1 AND driver_user_id = ?2`, tripID, driverUserID).Scan(&status)
	if err != nil {
		if err == sql.ErrNoRows {
			logger.DriverLocation(tripID, driverUserID, "ignored", "trip not started")
			return false, "trip not started", nil
		}
		return false, "", err
	}
	if status != domain.TripStatusStarted {
		if domain.IsTerminal(status) {
			s.forgetTripPoints(tripID)
		}
		logger.DriverLocation(tripID, driverUserID, "ignored", "trip not started")
		return false, "trip not started", nil
	}
	var prevLat, prevLng float64
	var prevTs interface{}
	err = tx.QueryRowContext(ctx, `
		SELECT lat, lng, ts FROM trip_locations
		WHERE trip_id = ?1 ORDER BY ts DESC, id DESC LIMIT 1`,
		tripID).Scan(&prevLat, &prevLng, &prevTs)
	hasPrev := (err == nil)
	if err != nil && err != sql.ErrNoRows {
		return false, "", err
	}
	if hasPrev {
		movementM := utils.HaversineMeters(prevLat, prevLng, lat, lng)
		if movementM < 5 {
			logger.DriverLocation(tripID, driverUserID, "ignored", "movement too small")
			return false, "movement too small", nil
		}
	}
	// Store ts in DB-friendly format so SELECT returns parseable value (SQLite TEXT).
	tsStr := ts.UTC().Format("2006-01-02 15:04:05")
	if _, err = tx.ExecContext(ctx, `INSERT INTO trip_locations (trip_id, lat, lng, ts) VALUES (?1, ?2, ?3, ?4)`, tripID, lat, lng, tsStr); err != nil {
		return false, "", err
	}
	if hasPrev {
		segmentM := utils.HaversineMeters(prevLat, prevLng, lat, lng)
		segmentKm := segmentM / 1000
		prevTime := parseTripLocationTime(prevTs)
		durationSec := ts.Sub(prevTime).Seconds()
		if durationSec <= 0 {
			durationSec = 1 // fallback: avoid dropping distance when time parse fails or clock skew
		}
		speedKmh := segmentKm * 3600 / durationSec
		switch {
		case speedKmh <= MinSpeedKmh:
			logger.DriverLocation(tripID, driverUserID, "accepted", "speed too slow")
		case speedKmh > MaxSpeedKmh || segmentM > maxSegmentMeters:
			// Location is self-reported, and the fare the RIDER pays in cash is
			// computed from the distance accumulated here. Without an upper bound a
			// driver could post coordinates a kilometre apart as fast as the server
			// accepted them and multiply the fare arbitrarily — the faster the lie,
			// the more certainly it passed the (floor-only) speed check.
			// The point is still stored so the trace stays complete; only the
			// distance credit is withheld.
			logger.DriverLocation(tripID, driverUserID, "ignored", "implausible segment")
			log.Printf("trip_service: implausible segment trip=%s driver_user_id=%d segment_m=%.0f duration_s=%.1f speed_kmh=%.0f (not billed)",
				tripID, driverUserID, segmentM, durationSec, speedKmh)
		default:
			addM := int64(math.Round(segmentM))
			res, upErr := tx.ExecContext(ctx, `UPDATE trips SET distance_m = distance_m + ?1 WHERE id = ?2 AND status = ?3`,
				addM, tripID, domain.TripStatusStarted)
			if upErr != nil {
				return false, "", fmt.Errorf("trip_service: AddPoint distance_m update: %w", upErr)
			}
			if n, _ := res.RowsAffected(); n == 0 {
				log.Printf("trip_service: AddPoint distance_m update affected 0 rows (trip=%s)", tripID)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return false, "", err
	}
	committed = true
	return true, "", nil
}

// parseTripLocationTime converts a trip_locations.ts value from DB (string, []byte, int64, time.Time) to time.Time.
func parseTripLocationTime(v interface{}) time.Time {
	if v == nil {
		return time.Time{}
	}
	switch val := v.(type) {
	case time.Time:
		return val
	case string:
		if t, err := time.Parse("2006-01-02 15:04:05", val); err == nil {
			return t
		}
		if t, err := time.Parse(time.RFC3339, val); err == nil {
			return t
		}
		if t, err := time.Parse("2006-01-02T15:04:05", val); err == nil {
			return t
		}
	case []byte:
		return parseTripLocationTime(string(val))
	case int64:
		if val > 1e12 {
			return time.UnixMilli(val)
		}
		return time.Unix(val, 0)
	case float64:
		return time.Unix(int64(val), 0)
	}
	return time.Time{}
}

// FinishTrip sets trip to FINISHED when status is STARTED. Idempotent: if already FINISHED returns noop.
// Uses state machine and conditional UPDATE; computes fare server-side.
func (s *TripService) FinishTrip(ctx context.Context, tripID string, driverUserID int64) (*TripActionResult, error) {
	current, err := s.tripRepo.GetStatus(ctx, tripID)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, domain.ErrTripNotFound
		}
		return nil, err
	}
	if current == domain.TripStatusFinished {
		logger.TripEvent("trip_finish", tripID, "noop", logger.TripEventAttrs(driverUserID, 0)...)
		return &TripActionResult{Result: "noop", Status: domain.TripStatusFinished}, nil
	}
	if err := domain.ValidateTransition(current, domain.TripStatusFinished); err != nil {
		return nil, err
	}

	// Hold the trip's AddPoint lock for the whole finish so no GPS point can add
	// distance between the distance_m read below and the FINISHED update; once
	// FINISHED, AddPoint rejects further points. distance_m is read inside the
	// transaction so the fare is computed from the final, committed value.
	pointState := s.tripPointStateFor(tripID)
	pointState.mu.Lock()
	defer pointState.mu.Unlock()
	// Forget the per-trip point state only once the trip is really FINISHED. On a
	// failed finish the trip is still STARTED: dropping the state would discard
	// the app-preferred window (Telegram points interleave again and inflate
	// distance) and mint a second mutex while waiters still hold this one, so two
	// AddPoint calls could run concurrently and double-count a segment.
	committed := false
	defer func() {
		if committed {
			s.forgetTripPoints(tripID)
		}
	}()

	tx, err := accounting.BeginImmediateTx(ctx, s.db, "trips") // read-then-write: take the write lock first
	if err != nil {
		return nil, err
	}
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	var distanceM int64
	var riderUserID int64
	err = tx.QueryRowContext(ctx, `SELECT distance_m, rider_user_id FROM trips WHERE id = ?1 AND driver_user_id = ?2 AND status = ?3`,
		tripID, driverUserID, domain.TripStatusStarted).Scan(&distanceM, &riderUserID)
	if err != nil {
		if err == sql.ErrNoRows {
			_ = tx.Rollback()
			current, _ = s.tripRepo.GetStatus(ctx, tripID)
			if current == domain.TripStatusFinished {
				return &TripActionResult{Result: "noop", Status: domain.TripStatusFinished}, nil
			}
			return nil, domain.ErrInvalidTransition
		}
		return nil, err
	}
	var rawFare int64
	if s.fareSvc != nil {
		rawFare, err = s.fareSvc.CalculateFare(ctx, float64(distanceM)/1000)
		if err != nil {
			// Do not settle the trip with a zero fare when fare settings cannot be loaded.
			return nil, fmt.Errorf("trip finish calculate fare: %w", err)
		}
	}
	if s.fareSvc == nil && s.cfg != nil {
		rawFare = utils.CalculateFareRounded(float64(s.cfg.StartingFee), float64(s.cfg.PricePerKm), float64(distanceM)/1000)
	}
	// Normalized fare: if > 50 so'm round to nearest 100; if <= 50 so'm then 0. Stored and shown to users; commission taken from this.
	fareAmount := normalizeFare(rawFare)
	// Rider bonus/discount is disabled: no referral bonus is applied for riders.
	var riderBonusUsed int64

	// commission_percent is admin-configurable over 0..100 and 0 is a legitimate
	// setting ("commission off"). Treating 0 as "unset" meant an admin could set
	// it to zero and drivers would still be charged the 5% default on every trip.
	// FareService already substitutes a default when no fare_settings row exists,
	// so whatever it returns is the configured value.
	pc := 5 // only used if fare settings cannot be loaded at all (CalculateFare above would already have failed)
	if s.fareSvc != nil {
		if settings, err := s.fareSvc.GetFareSettings(ctx); err == nil && settings != nil {
			pc = settings.CommissionPercent
		}
	} else if s.cfg != nil {
		pc = s.cfg.CommissionPercent
	}
	if pc < 0 {
		pc = 0
	}
	if pc > 100 {
		pc = 100
	}
	inf := s.cfg != nil && s.cfg.InfiniteDriverBalance
	var commission int64
	if s.cfg != nil && fareAmount > 0 && !inf {
		commission = (fareAmount * int64(pc)) / 100
	} else if s.cfg == nil && fareAmount > 0 {
		// No config wired (tests / misconfigured wiring): commission is skipped,
		// as before, but make it visible rather than silently waiving it.
		log.Printf("trip_service: finish trip_id=%s driver_user_id=%d fare=%d: no config, commission skipped", tripID, driverUserID, fareAmount)
	}

	var pay accounting.PaymentTXInserter
	if s.payments != nil {
		pay = s.payments
	}

	n, err := s.tripRepo.UpdateToFinishedTx(ctx, tx, tripID, driverUserID, fareAmount, riderBonusUsed)
	if err != nil {
		return nil, err
	}
	if n == 0 {
		current, _ := s.tripRepo.GetStatus(ctx, tripID)
		if current == domain.TripStatusFinished {
			logger.TripEvent("trip_finish", tripID, "noop", logger.TripEventAttrs(driverUserID, riderUserID)...)
			return &TripActionResult{Result: "noop", Status: domain.TripStatusFinished}, nil
		}
		return nil, domain.ErrInvalidTransition
	}

	firstThreeGranted, firstThreeTripNum, refRewardRes, err := accounting.ExecuteTripFinishEffectsInTx(ctx, tx, s.db, pay, driverUserID, tripID, fareAmount, commission, pc, inf)
	if err != nil {
		log.Printf("trip_service: finish trip atomic ledger trip_id=%s driver_user_id=%d: %v", tripID, driverUserID, err)
		return nil, fmt.Errorf("trip finish ledger: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("trip finish commit: %w", err)
	}
	committed = true
	// The change is committed: a client that disconnects now must not cancel the
	// notifications and cleanup below.
	ctx, cancelFollowUp := followUpContext(ctx)
	defer cancelFollowUp()
	summary := formatTripSummary(distanceM, fareAmount, riderBonusUsed)
	var riderTelegramID, driverTelegramID int64
	_ = s.db.QueryRowContext(ctx, `SELECT telegram_id FROM users WHERE id = ?1`, riderUserID).Scan(&riderTelegramID)
	_ = s.db.QueryRowContext(ctx, `SELECT telegram_id FROM users WHERE id = ?1`, driverUserID).Scan(&driverTelegramID)
	if riderTelegramID != 0 && !ShouldSkipRiderTripTelegramNotify(ctx, s.db, riderUserID) {
		m := tgbotapi.NewMessage(riderTelegramID, summary)
		// Restore main menu so rider is not stuck with outdated cancel-only keyboard
		riderMainMenu := tgbotapi.NewReplyKeyboard(
			tgbotapi.NewKeyboardButtonRow(
				tgbotapi.NewKeyboardButton("🚕 Янги такси чақириш"),
				tgbotapi.NewKeyboardButton("ℹ️ Ёрдам"),
			),
		)
		riderMainMenu.ResizeKeyboard = true
		m.ReplyMarkup = riderMainMenu
		if _, err := s.riderBot.Send(m); err != nil {
			log.Printf("trip_service: notify rider finish: %v", tripErrStr(err))
		}
	}
	// After trip finish: set driver inactive unless still live (Telegram live or
	// native app) and legally current. Runs for every driver — it used to sit
	// inside the Telegram branch, so app-only drivers stayed is_active=1 even
	// after their legal acceptance lapsed.
	{
		var liveActive int
		var lastLiveAt sql.NullString
		if err := s.db.QueryRowContext(ctx, `SELECT COALESCE(live_location_active, 0), last_live_location_at FROM drivers WHERE user_id = ?1`, driverUserID).Scan(&liveActive, &lastLiveAt); err == nil {
			liveRecent := false
			if liveActive == 1 && lastLiveAt.Valid && lastLiveAt.String != "" {
				if t, err := parseDriverLiveAtUTC(lastLiveAt.String); err == nil {
					liveRecent = time.Since(t) <= 90*time.Second
				}
			}
			legalOK := legal.NewService(s.db).DriverHasActiveLegal(ctx, driverUserID)
			appOnline := driverReceivingOrdersViaApp(ctx, s.db, driverUserID)
			if !legalOK || (!liveRecent && !appOnline) {
				_, _ = s.db.ExecContext(ctx, `UPDATE drivers SET is_active = 0 WHERE user_id = ?1`, driverUserID)
			}
		} else {
			_, _ = s.db.ExecContext(ctx, `UPDATE drivers SET is_active = 0 WHERE user_id = ?1`, driverUserID)
		}
	}
	if driverTelegramID != 0 {
		if !ShouldSkipDriverTripTelegramNotify(ctx, s.db, driverUserID) {
			// Trip finish: status message + distance/fare; keyboard = live-location help only (online follows live share).
			driverSummary := formatDriverTripCompletionMessage(distanceM, fareAmount)
			kb := tgbotapi.NewReplyKeyboard(
				tgbotapi.NewKeyboardButtonRow(
					driverloc.ReplyKeyboardButtonShareLiveLocation(),
				),
			)
			kb.ResizeKeyboard = true
			m := tgbotapi.NewMessage(driverTelegramID, driverSummary)
			m.ReplyMarkup = kb
			if _, err := s.driverBot.Send(m); err != nil {
				log.Printf("trip_service: notify driver finish: %v", tripErrStr(err))
			}
			if firstThreeGranted && s.driverBot != nil {
				var promoBal int64
				_ = s.db.QueryRowContext(ctx, `SELECT COALESCE(promo_balance, 0) FROM drivers WHERE user_id = ?1`, driverUserID).Scan(&promoBal)
				if body := accounting.FirstThreeTripBonusTelegramMessage(firstThreeTripNum, promoBal); body != "" {
					if _, err := s.driverBot.Send(tgbotapi.NewMessage(driverTelegramID, body)); err != nil {
						log.Printf("trip_service: notify driver first_3_trip promo: %v", tripErrStr(err))
					}
				}
			}
		}
		// Live-location reminder only when driver is NOT sharing live, every 3 trips, and location was not just auto-updated (e.g. mini app).
		// Run after a short delay so mini app location update can land first; then we skip reminder if last_seen_at was recently updated.
		if s.OnDriverStatusUpdate != nil && !ShouldSkipDriverTripTelegramNotify(ctx, s.db, driverUserID) {
			s.OnDriverStatusUpdate(driverTelegramID)
		}
	}
	if refRewardRes.Granted && s.driverBot != nil && refRewardRes.InviterTelegramID != 0 {
		body := accounting.ReferralRewardInviterTelegramMessage(refRewardRes.UpdatedPromoBalance)
		if _, err := s.driverBot.Send(tgbotapi.NewMessage(refRewardRes.InviterTelegramID, body)); err != nil {
			log.Printf("trip_service: notify inviter referral reward: %v", tripErrStr(err))
		}
	}
	if s.hub != nil {
		distanceKm := float64(distanceM) / 1000
		s.hub.BroadcastToTrip(tripID, ws.Event{
			Type:       "trip_finished",
			TripStatus: domain.TripStatusFinished,
			Payload: map[string]interface{}{
				"trip_status": domain.TripStatusFinished,
				"distance_m":  distanceM,
				"distance_km": distanceKm,
				"fare_amount": fareAmount,
				"fare":        fareAmount,
			},
		})
		s.forgetTripSeq(tripID)
	}
	logger.TripEvent("trip_finish", tripID, "updated", logger.TripEventAttrs(driverUserID, riderUserID)...)
	return &TripActionResult{Result: "updated", Status: domain.TripStatusFinished}, nil
}

// normalizeFare returns display fare: if rawFare <= 50 then 0; if rawFare > 50 then round to nearest 100 so'm.
func normalizeFare(rawFare int64) int64 {
	if rawFare <= 50 {
		return 0
	}
	return (rawFare + 50) / 100 * 100
}

func formatTripSummary(distanceM, fareAmount int64, riderBonusUsed int64) string {
	km := float64(distanceM) / 1000
	return fmt.Sprintf("✅ Сафар тугади.\n\n📏 Масофа: %.2f км\n💰 Нарх: %s сўм", km, utils.FormatSoM(fareAmount))
}

// formatDriverTripCompletionMessage returns the driver trip completion message (Mini App finish): status + live location hint + distance/fare.
func formatDriverTripCompletionMessage(distanceM, fareAmount int64) string {
	km := float64(distanceM) / 1000
	return fmt.Sprintf("✅ Сафар тугади.\n\n📏 Масофа: %.2f км\n💰 Нарх: %s сўм\n\n📍 Янги буюртмалар фақат жонли локация орқали келади.", km, utils.FormatSoM(fareAmount))
}

// CancelByDriver sets trip to CANCELLED_BY_DRIVER when status is WAITING or ARRIVED (never STARTED). Idempotent if already CANCELLED_BY_DRIVER.
func (s *TripService) CancelByDriver(ctx context.Context, tripID string, driverUserID int64) (*TripActionResult, error) {
	current, err := s.tripRepo.GetStatus(ctx, tripID)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, domain.ErrTripNotFound
		}
		return nil, err
	}
	if current == domain.TripStatusCancelledByDriver {
		logger.TripEvent("trip_cancel_driver", tripID, "noop", logger.TripEventAttrs(driverUserID, 0)...)
		return &TripActionResult{Result: "noop", Status: domain.TripStatusCancelledByDriver}, nil
	}
	if err := domain.ValidateTransition(current, domain.TripStatusCancelledByDriver); err != nil {
		return nil, err
	}
	if current == domain.TripStatusStarted {
		// A started ride must be finished, not cancelled. Cancelling here would skip
		// fare and commission entirely and requeue a rider who is already in the
		// car. The driver bot already hides the button mid-ride; this closes the
		// same hole on the HTTP API (POST /trip/cancel/driver).
		logger.TripEvent("trip_cancel_driver", tripID, "rejected_started", logger.TripEventAttrs(driverUserID, 0)...)
		return nil, domain.ErrInvalidTransition
	}
	// Put the ride back in the pool rather than throwing it away. The rider did
	// nothing wrong, and re-entering pickup, destination and estimate after a
	// driver walks away is the worst moment in the product to be sent to the back
	// of the queue. If it cannot be requeued, it is cancelled — in the same
	// transaction as the trip update, so the request never stays ASSIGNED.
	ttl := 120
	if s.cfg != nil && s.cfg.RequestExpiresSeconds > 0 {
		ttl = s.cfg.RequestExpiresSeconds
	}
	n, riderUserID, requeuedID, err := s.tripRepo.CancelByDriver(ctx, tripID, driverUserID, nil, ttl)
	if err != nil {
		return nil, err
	}
	if n == 0 {
		current, _ = s.tripRepo.GetStatus(ctx, tripID)
		if current == domain.TripStatusCancelledByDriver {
			logger.TripEvent("trip_cancel_driver", tripID, "noop", logger.TripEventAttrs(driverUserID, riderUserID)...)
			return &TripActionResult{Result: "noop", Status: domain.TripStatusCancelledByDriver}, nil
		}
		return nil, domain.ErrInvalidTransition
	}
	// The change is committed: a client that disconnects now must not cancel the
	// notifications and cleanup below.
	ctx, cancelFollowUp := followUpContext(ctx)
	defer cancelFollowUp()
	requeued := requeuedID != ""
	if requeued {
		if s.OnRequestRequeued != nil {
			s.OnRequestRequeued(requeuedID)
		}
		log.Printf("trip_service: driver %d cancelled trip %s; request %s returned to dispatch", driverUserID, tripID, requeuedID)
	}

	// Record the cancellation so repeat offenders are visible. A driver cancelling
	// after accepting is more damaging to a rider than the reverse, yet only the
	// rider side was ever counted.
	if err := abuse.RecordDriverCancelEvent(ctx, s.db, driverUserID, tripID, time.Now()); err != nil {
		log.Printf("trip_service: record driver cancel: %v", tripErrStr(err))
	}

	if riderUserID != 0 && !ShouldSkipRiderTripTelegramNotify(ctx, s.db, riderUserID) {
		var telegramID int64
		if err := s.db.QueryRowContext(ctx, `SELECT telegram_id FROM users WHERE id = ?1`, riderUserID).Scan(&telegramID); err == nil && telegramID != 0 {
			cancelText := "❌ Ҳайдовчи сафарни бекор қилди.\n\n«🚕 Янги такси чақириш» орқали қайта буюртма беринг."
			if requeued {
				cancelText = "❌ Ҳайдовчи сафарни бекор қилди.\n\n🔄 Сўровингиз сақланди — бошқа ҳайдовчи қидирилмоқда."
			}
			msg := tgbotapi.NewMessage(telegramID, cancelText)
			_, _ = s.riderBot.Send(msg)
			// Restore rider main menu keyboard (same as no active trip) so bottom buttons are not stuck on active-trip state
			mainMenu := tgbotapi.NewReplyKeyboard(
				tgbotapi.NewKeyboardButtonRow(
					tgbotapi.NewKeyboardButton("🚕 Такси чақириш"),
					tgbotapi.NewKeyboardButton("ℹ️ Ёрдам"),
				),
			)
			mainMenu.ResizeKeyboard = true
			followUp := "Янги сўров учун «Такси чақириш» ни босинг."
			if requeued {
				followUp = "Илтимос, кутиб туринг — сўровингиз бошқа ҳайдовчиларга юборилди."
			}
			kbMsg := tgbotapi.NewMessage(telegramID, followUp)
			kbMsg.ReplyMarkup = mainMenu
			_, _ = s.riderBot.Send(kbMsg)
		}
	}
	if s.hub != nil {
		s.hub.BroadcastToTrip(tripID, ws.Event{Type: "trip_cancelled", TripStatus: domain.TripStatusCancelledByDriver, Payload: map[string]string{"by": "driver"}})
		s.forgetTripSeq(tripID)
	}
	s.forgetTripPoints(tripID)
	logger.TripEvent("trip_cancel_driver", tripID, "updated", logger.TripEventAttrs(driverUserID, riderUserID)...)
	return &TripActionResult{Result: "updated", Status: domain.TripStatusCancelledByDriver}, nil
}

// CancelByRider sets trip to CANCELLED_BY_RIDER when status is WAITING or ARRIVED. Idempotent if already CANCELLED_BY_RIDER.
// A STARTED trip cannot be cancelled by the rider (domain.ErrInvalidTransition): the ride is under way and must be
// finished by the driver so fare and commission are settled. Handlers map ErrInvalidTransition to 409.
func (s *TripService) CancelByRider(ctx context.Context, tripID string, riderUserID int64) (*TripActionResult, error) {
	current, err := s.tripRepo.GetStatus(ctx, tripID)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, domain.ErrTripNotFound
		}
		return nil, err
	}
	if current == domain.TripStatusCancelledByRider {
		logger.TripEvent("trip_cancel_rider", tripID, "noop", logger.TripEventAttrs(0, riderUserID)...)
		return &TripActionResult{Result: "noop", Status: domain.TripStatusCancelledByRider}, nil
	}
	if err := domain.ValidateTransition(current, domain.TripStatusCancelledByRider); err != nil {
		return nil, err
	}
	n, driverUserID, err := s.tripRepo.CancelByRider(ctx, tripID, riderUserID, nil)
	if err != nil {
		return nil, err
	}
	if n == 0 {
		current, _ = s.tripRepo.GetStatus(ctx, tripID)
		if current == domain.TripStatusCancelledByRider {
			logger.TripEvent("trip_cancel_rider", tripID, "noop", logger.TripEventAttrs(driverUserID, riderUserID)...)
			return &TripActionResult{Result: "noop", Status: domain.TripStatusCancelledByRider}, nil
		}
		return nil, domain.ErrInvalidTransition
	}
	// The change is committed: a client that disconnects now must not cancel the
	// notifications and cleanup below.
	ctx, cancelFollowUp := followUpContext(ctx)
	defer cancelFollowUp()
	if driverUserID != 0 && !ShouldSkipDriverTripTelegramNotify(ctx, s.db, driverUserID) {
		var telegramID int64
		if err := s.db.QueryRowContext(ctx, `SELECT telegram_id FROM users WHERE id = ?1`, driverUserID).Scan(&telegramID); err == nil && telegramID != 0 {
			msg := tgbotapi.NewMessage(telegramID, "❌ Мижоз сафарни бекор қилди.")
			_, _ = s.driverBot.Send(msg)
		}
	}
	if s.hub != nil {
		s.hub.BroadcastToTrip(tripID, ws.Event{Type: "trip_cancelled", TripStatus: domain.TripStatusCancelledByRider, Payload: map[string]string{"by": "rider"}})
		s.forgetTripSeq(tripID)
	}
	s.forgetTripPoints(tripID)
	logger.TripEvent("trip_cancel_rider", tripID, "updated", logger.TripEventAttrs(driverUserID, riderUserID)...)

	// Abuse tracking: count only rider cancellations after driver acceptance.
	if driverUserID != 0 && (current == domain.TripStatusWaiting || current == domain.TripStatusArrived) {
		if penalty, err := abuse.RecordRiderAbuseEvent(ctx, s.db, riderUserID, tripID, time.Now()); err != nil {
			log.Printf("rider_abuse: record_failed trip_id=%s rider_user_id=%d err=%v", tripID, riderUserID, tripErrStr(err))
		} else if penalty != nil && penalty.ShouldWarn && s.riderBot != nil {
			var telegramID int64
			if err := s.db.QueryRowContext(ctx, `SELECT telegram_id FROM users WHERE id = ?1`, riderUserID).Scan(&telegramID); err == nil && telegramID != 0 {
				const warnText = "⚠️ Диққат\n\nСиз буюртмаларни тез-тез бекор қиляпсиз.\nАгар бу давом этса, вақтинча чеклов қўйилиши мумкин."
				if _, err := s.riderBot.Send(tgbotapi.NewMessage(telegramID, warnText)); err != nil {
					log.Printf("rider_abuse: warn_send_failed rider_user_id=%d err=%v", riderUserID, tripErrStr(err))
				}
			}
		}
	}

	return &TripActionResult{Result: "updated", Status: domain.TripStatusCancelledByRider}, nil
}

// forgetTripSeq releases the hub's per-trip event sequence counter once a trip
// reaches a terminal state, so the map does not grow for the process lifetime.
func (s *TripService) forgetTripSeq(tripID string) {
	type seqForgetter interface{ ForgetTrip(string) }
	if f, ok := s.hub.(seqForgetter); ok {
		f.ForgetTrip(tripID)
	}
}

// AdminForceFinish finishes a STARTED trip on the driver's behalf (for example
// their phone died mid-ride). It runs the normal FinishTrip, so fare, commission
// and promo are settled from the distance recorded so far — exactly as if the
// driver had pressed finish.
func (s *TripService) AdminForceFinish(ctx context.Context, tripID string) (*TripActionResult, error) {
	var driverUserID int64
	if err := s.db.QueryRowContext(ctx, `SELECT driver_user_id FROM trips WHERE id = ?1`, tripID).Scan(&driverUserID); err != nil {
		if err == sql.ErrNoRows {
			return nil, domain.ErrTripNotFound
		}
		return nil, err
	}
	return s.FinishTrip(ctx, tripID, driverUserID)
}

// AdminCancel force-cancels a live trip with no fare (see TripRepo.AdminCancel),
// frees the driver for dispatch and tells both apps the trip is over.
func (s *TripService) AdminCancel(ctx context.Context, tripID, reason string) (*TripActionResult, error) {
	current, err := s.tripRepo.GetStatus(ctx, tripID)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, domain.ErrTripNotFound
		}
		return nil, err
	}
	if current == domain.TripStatusCancelled {
		return &TripActionResult{Result: "noop", Status: current}, nil
	}
	if domain.IsTerminal(current) {
		return nil, domain.ErrInvalidTransition
	}
	// Same per-trip lock as AddPoint/FinishTrip, so no point lands mid-cancel.
	pointState := s.tripPointStateFor(tripID)
	pointState.mu.Lock()
	n, driverUserID, riderUserID, err := s.tripRepo.AdminCancel(ctx, tripID, reason)
	pointState.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if n == 0 {
		return nil, domain.ErrInvalidTransition // changed under us (finished or cancelled)
	}
	s.forgetTripPoints(tripID)
	logger.TripEvent("trip_cancel_admin", tripID, "updated", logger.TripEventAttrs(driverUserID, riderUserID)...)
	if s.hub != nil {
		s.hub.BroadcastToTrip(tripID, ws.Event{Type: "trip_cancelled", TripStatus: domain.TripStatusCancelled, Payload: map[string]string{"by": "admin"}})
		s.forgetTripSeq(tripID)
	}
	return &TripActionResult{Result: "updated", Status: domain.TripStatusCancelled}, nil
}
