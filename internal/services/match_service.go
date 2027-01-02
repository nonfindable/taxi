package services

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"sort"
	"strings"
	"sync"
	"time"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
	"taxi-mvp/internal/auth"
	"taxi-mvp/internal/config"
	"taxi-mvp/internal/domain"
	"taxi-mvp/internal/legal"
	"taxi-mvp/internal/safe"
	"taxi-mvp/internal/utils"
	"taxi-mvp/internal/ws"
)

const (
	acceptCallbackPrefix  = "accept:"
	defaultDriverCooldown = 5
	dispatchBatchSize     = 3  // send request to N nearest drivers per batch
	dispatchBatchWaitSec  = 10 // wait this many seconds for any driver in the batch to accept before trying next batch
	liveLocationOrderHint = "\n\n📍 Жонли локация ёқилган бўлса буюртмалар тезроқ келади."
	// Live location considered active only when last_live_location_at within this many seconds (aligned with dispatch freshness).
	liveLocationActiveSeconds = 120
	// DriverLocationFreshnessSeconds: Telegram live or app GPS must be updated within this window for dispatch.
	// 120s avoids dropping drivers whose last ping is slightly older than a tight 90s cutoff while still excluding stale rows.
	driverLocationFreshnessSeconds = 120

	// To prevent "output too large" issues, never log large slices verbatim.
	logSliceMaxItems = 20
	logMaxChars      = 180
)

// Sentinel errors for admin manual offers (POST .../ride-requests/:id/offer).
var (
	ErrRideRequestNotOfferable   = errors.New("ride request not found or not pending")
	ErrAdminDriverNotEligible    = errors.New("driver not eligible for this offer")
	ErrAdminOfferExists          = errors.New("offer already recorded for this driver in an unexpected state")
	ErrAdminOfferAlreadyAccepted = errors.New("driver already accepted this request")
	ErrAdminOfferNoTelegram      = errors.New("driver bot unavailable for telegram delivery")
	ErrAdminOfferTelegramFail    = errors.New("failed to deliver offer via telegram")
)

func truncateLog(s string, maxChars int) string {
	if maxChars <= 0 || len(s) <= maxChars {
		return s
	}
	if maxChars < 4 {
		return s[:maxChars]
	}
	return s[:maxChars-3] + "..."
}

func isMissingColumnErr(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "no such column") || strings.Contains(msg, "has no column")
}

func isFreshWithin(last sql.NullString, seconds int) bool {
	if !last.Valid || strings.TrimSpace(last.String) == "" {
		return false
	}
	t, err := parseUTCTime(last.String)
	if err != nil {
		return false
	}
	return time.Since(t) <= time.Duration(seconds)*time.Second
}

func sampleInt64(ids []int64, maxItems int) string {
	if len(ids) == 0 {
		return "[]"
	}
	n := len(ids)
	if maxItems > 0 && n > maxItems {
		n = maxItems
	}
	base := fmt.Sprintf("%v", ids[:n])
	if maxItems > 0 && len(ids) > n {
		base += fmt.Sprintf("+%d_more", len(ids)-n)
	}
	return truncateLog(base, logMaxChars)
}

func sampleString(ss []string, maxItems int) string {
	if len(ss) == 0 {
		return "[]"
	}
	n := len(ss)
	if maxItems > 0 && n > maxItems {
		n = maxItems
	}
	base := "[" + strings.Join(ss[:n], ",") + "]"
	if maxItems > 0 && len(ss) > n {
		base += fmt.Sprintf("+%d_more", len(ss)-n)
	}
	return truncateLog(base, logMaxChars)
}

// formatOrderMessageToDriver builds the text sent to the driver for a new order.
// IMPORTANT: destination details must never be included here; only pickup context and estimate.
func formatOrderMessageToDriver(distKm float64, riderPhone string, estimatedPrice int64) string {
	text := fmt.Sprintf("🚕 Янги сўров (%.1f км узоқда).", distKm)
	if riderPhone != "" {
		text += "\n📞 Мижоз: " + riderPhone
	}
	if estimatedPrice > 0 {
		text += fmt.Sprintf("\n💰 Тахминий нарх: %s сўм", utils.FormatSoM(estimatedPrice))
	}
	text += "\n\nҚабул қиласизми?"
	return text
}

// parseUTCTime parses "2006-01-02 15:04:05" as UTC (stored timestamps are UTC).
func parseUTCTime(s string) (time.Time, error) {
	return time.ParseInLocation("2006-01-02 15:04:05", s, time.UTC)
}

// isDriverSharingLiveLocation returns true only when last_live_location_at is within 90s (Telegram live updates only).
func (s *MatchService) isDriverSharingLiveLocation(ctx context.Context, driverUserID int64) bool {
	var lastLive sql.NullString
	if err := s.db.QueryRowContext(ctx, `SELECT last_live_location_at FROM drivers WHERE user_id = ?1`, driverUserID).Scan(&lastLive); err != nil || !lastLive.Valid || lastLive.String == "" {
		return false
	}
	t, err := parseUTCTime(lastLive.String)
	if err != nil {
		return false
	}
	cutoff := time.Now().UTC().Add(-time.Duration(liveLocationActiveSeconds) * time.Second)
	return t.After(cutoff)
}

// MatchService handles ride request dispatch: batches of nearest drivers, 10s acceptance timeout per batch, then next batch.
type MatchService struct {
	db                *sql.DB
	bot               *tgbotapi.BotAPI
	cfg               *config.Config
	lastDriverNotif   map[int64]time.Time
	lastDriverNotifMu sync.Mutex
	// Per-driver coalescing for SpawnNotifyDriverOfPendingRequests (live-location ticks and
	// HTTP location pings arrive continuously; without this every tick spawned a goroutine).
	notifyInFlight sync.Map // driver user_id -> struct{}
	lastNotifyRun  sync.Map // driver user_id -> time.Time
}

// NewMatchService returns a MatchService that sends request messages via the driver bot.
func NewMatchService(db *sql.DB, driverBot *tgbotapi.BotAPI, cfg *config.Config) *MatchService {
	return &MatchService{db: db, bot: driverBot, cfg: cfg, lastDriverNotif: make(map[int64]time.Time)}
}

// insertOfferNotification stores a SENT row for GET /driver/available-requests polling.
// chat_id/message_id 0 means no Telegram message (assignment_service skips delete when message_id is 0).
func (s *MatchService) insertOfferNotification(ctx context.Context, requestID string, driverUserID, chatID int64, messageID int) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO request_notifications (request_id, driver_user_id, chat_id, message_id, status)
		VALUES (?1, ?2, ?3, ?4, ?5)`,
		requestID, driverUserID, chatID, messageID, domain.NotificationStatusSent)
	return err
}

// driverCandidate is an eligible driver with distance for sorting.
type driverCandidate struct {
	UserID     int64
	TelegramID int64
	LastLat    sql.NullFloat64
	LastLng    sql.NullFloat64
	AppLat     sql.NullFloat64
	AppLng     sql.NullFloat64
	AppLastAt  sql.NullString
	AppActive  int
	EffLat     float64
	EffLng     float64
	DistKm     float64
}

// StartPriorityDispatch starts a goroutine: notify closest driver, wait 8s, if no response notify next.
// Dispatch may run for minutes (batched offers). Callers include HTTP handlers whose request context
// is canceled when the JSON response is sent (native rider app confirm). The Telegram rider bot uses
// context.Background(); dispatch must not be tied to a short-lived caller context.
func (s *MatchService) StartPriorityDispatch(ctx context.Context, requestID string) {
	_ = ctx
	safe.Go("priority_dispatch", func() { s.runPriorityDispatch(context.Background(), requestID) })
}

// ResumePendingDispatch restarts dispatch for every confirmed, unexpired
// PENDING request. Dispatch loops live only in process memory, so a restart or
// deploy silently stopped them: riders already waiting got no further offers
// and sat out the full TTL ("no driver found"). Drivers already offered a
// request keep their request_notifications row and are not offered it twice.
// Returns how many requests were resumed.
func (s *MatchService) ResumePendingDispatch(ctx context.Context) int {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id FROM ride_requests
		WHERE status = ?1 AND expires_at > datetime('now')
		  AND drop_lat IS NOT NULL AND drop_lng IS NOT NULL
		  AND COALESCE(estimated_price, 0) > 0
		  AND COALESCE(destination_confirmed, 0) = 1`, domain.RequestStatusPending)
	if err != nil {
		log.Printf("match_service: resume pending dispatch: %v", truncateLog(err.Error(), logMaxChars))
		return 0
	}
	var ids []string
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil && id != "" {
			ids = append(ids, id)
		}
	}
	rows.Close()
	for _, id := range ids {
		s.StartPriorityDispatch(ctx, id)
	}
	return len(ids)
}

// requestStillDispatchable returns true if the request is PENDING, not expired, and ready to dispatch.
// Destination selection + confirmation is required before dispatch.
func (s *MatchService) requestStillDispatchable(ctx context.Context, requestID string) bool {
	var count int
	// Prefer strict gating (destination_confirmed). Backward compatible if column missing.
	err := s.db.QueryRowContext(ctx, `
		SELECT 1 FROM ride_requests
		WHERE id = ?1 AND status = ?2 AND expires_at > datetime('now')
		  AND drop_lat IS NOT NULL AND drop_lng IS NOT NULL
		  AND COALESCE(estimated_price, 0) > 0
		  AND COALESCE(destination_confirmed, 0) = 1`,
		requestID, domain.RequestStatusPending).Scan(&count)
	if err != nil && isMissingColumnErr(err) {
		// Older schema: at least require destination coordinates + estimate.
		err = s.db.QueryRowContext(ctx, `
			SELECT 1 FROM ride_requests
			WHERE id = ?1 AND status = ?2 AND expires_at > datetime('now')
			  AND drop_lat IS NOT NULL AND drop_lng IS NOT NULL
			  AND COALESCE(estimated_price, 0) > 0`,
			requestID, domain.RequestStatusPending).Scan(&count)
	}
	return err == nil && count == 1
}

// waitForBatchResponse blocks until the request leaves PENDING (a driver
// accepted, or it was cancelled/expired), the batch window elapses, or the
// context is cancelled. It returns true when the caller should STOP dispatching
// (request no longer PENDING or gone), false when it should continue to the next
// batch (window elapsed, still PENDING).
//
// This replaces a 1-second poll. It registers a wake channel BEFORE re-reading
// status so a change landing between the read and the wait still fires (no lost
// wakeup), and the deadline timer is a hard fallback so a missed signal costs at
// most batchWaitSec of latency and never a hang.
func (s *MatchService) waitForBatchResponse(ctx context.Context, requestID string, batchWaitSec int) (stop bool) {
	if batchWaitSec <= 0 {
		batchWaitSec = 1
	}
	deadline := time.NewTimer(time.Duration(batchWaitSec) * time.Second)
	defer deadline.Stop()
	for {
		ch, cancel := registerDispatchWaiter(requestID)
		var st string
		err := s.db.QueryRowContext(ctx, `SELECT status FROM ride_requests WHERE id = ?1`, requestID).Scan(&st)
		if err != nil || st != domain.RequestStatusPending {
			cancel()
			return true // accepted, cancelled, expired, or gone → stop dispatch
		}
		select {
		case <-ch:
			// Signaled that this request changed; loop to re-read status and act.
			// The channel is single-use (closed by the signaler), so the next
			// iteration registers a fresh one.
		case <-deadline.C:
			cancel()
			return false // window elapsed, still PENDING → try the next batch
		case <-ctx.Done():
			cancel()
			return true
		}
	}
}

func (s *MatchService) runPriorityDispatch(ctx context.Context, requestID string) {
	var pickupLat, pickupLng, radiusKm float64
	var status string
	var createdAt string
	err := s.db.QueryRowContext(ctx, `
		SELECT pickup_lat, pickup_lng, radius_km, status, COALESCE(created_at,'') FROM ride_requests WHERE id = ?1`,
		requestID).Scan(&pickupLat, &pickupLng, &radiusKm, &status, &createdAt)
	if err != nil || status != domain.RequestStatusPending {
		return
	}
	if !utils.PickupCoordsDispatchable(pickupLat, pickupLng) {
		log.Printf("dispatch_audit: request=%s skipped invalid_pickup lat=%.6f lng=%.6f created_at=%s",
			requestID, pickupLat, pickupLng, truncateLog(createdAt, 32))
		return
	}
	log.Printf("dispatch_audit: request=%s phase=candidate_query created_at=%s pickup=(%.6f,%.6f) radius_km=%.3f freshness_sec=%d",
		requestID, truncateLog(createdAt, 32), pickupLat, pickupLng, radiusKm, driverLocationFreshnessSeconds)
	var estPrice int64
	_ = s.db.QueryRowContext(ctx, `SELECT COALESCE(estimated_price, 0) FROM ride_requests WHERE id = ?1`, requestID).Scan(&estPrice)
	if estPrice <= 0 {
		// Destination not confirmed yet; do not dispatch.
		return
	}
	var riderPhone string
	_ = s.db.QueryRowContext(ctx, `SELECT COALESCE(u.phone,'') FROM ride_requests r JOIN users u ON u.id = r.rider_user_id WHERE r.id = ?1`, requestID).Scan(&riderPhone)
	riderPhone = strings.TrimSpace(riderPhone)
	// Request TTL: do not dispatch if already expired
	if !s.requestStillDispatchable(ctx, requestID) {
		log.Printf("dispatch_audit: request=%s skipped (expired or not PENDING)", requestID)
		return
	}
	// Debug only: pickup grid neighborhood (dispatch no longer filters SQL by grid_id — effective
	// driver GPS can disagree with stored grid_id when Telegram vs native app positions diverge).
	if s.cfg != nil && s.cfg.DispatchDebug {
		gridIDs := utils.NeighborGridIDs(pickupLat, pickupLng)
		log.Printf("dispatch_debug: request=%s pickup=(%.5f,%.5f) grids_count=%d grids=%v", requestID, pickupLat, pickupLng, len(gridIDs), gridIDs)
	}
	// Online for dispatch when either:
	// - Telegram live is fresh (same behavior as before)
	// - Native app location is fresh (app_location_active=1 and app_last_seen_at within 90s)
	locationFreshSinceStr := time.Now().Add(-time.Duration(driverLocationFreshnessSeconds) * time.Second).UTC().Format("2006-01-02 15:04:05")
	// When InfiniteDriverBalance is true, all drivers get orders regardless of balance; otherwise require balance > 0.
	balanceCond := ""
	if s.cfg == nil || !s.cfg.InfiniteDriverBalance {
		balanceCond = " AND d.balance > 0"
	}
	argsApp := []interface{}{locationFreshSinceStr, locationFreshSinceStr, locationFreshSinceStr}
	argsTelegram := []interface{}{locationFreshSinceStr}
	// Eligible if (fresh Telegram live) OR (fresh app GPS) OR (HTTP live path: last_seen_at fresh and coordinates present).
	// Third arm avoids missing native drivers when last_live_location_at lagged but POST /driver/location updated last_seen_at.
	cancelCooldownSQL := s.driverCancelCooldownSQL(ctx)
	queryApp := `
		SELECT d.user_id, u.telegram_id, d.last_lat, d.last_lng,
		       d.app_lat, d.app_lng, d.app_last_seen_at, COALESCE(d.app_location_active, 0)
		FROM drivers d JOIN users u ON u.id = d.user_id
		WHERE 1=1` + balanceCond + `
		  AND COALESCE(d.is_active, 0) = 1
		  AND COALESCE(d.manual_offline, 0) = 0
		  AND (
				(COALESCE(d.live_location_active, 0) = 1
				 AND d.last_live_location_at IS NOT NULL AND d.last_live_location_at >= ?)
			 OR (COALESCE(d.app_location_active, 0) = 1
				 AND d.app_last_seen_at IS NOT NULL AND d.app_last_seen_at >= ?)
			 OR (d.last_seen_at IS NOT NULL AND d.last_seen_at >= ?)
		  )` + `
		  AND d.verification_status = 'approved'
		  AND ` + legal.SQLDriverDispatchLegalOK + `
		  AND ((d.last_lat IS NOT NULL AND d.last_lng IS NOT NULL) OR (d.app_lat IS NOT NULL AND d.app_lng IS NOT NULL))
		  AND d.phone IS NOT NULL AND d.phone != ''
		  AND d.car_type IS NOT NULL AND d.car_type != ''
		  AND d.color IS NOT NULL AND d.color != ''
		  AND d.plate IS NOT NULL AND d.plate != ''
		  AND NOT EXISTS (SELECT 1 FROM trips t WHERE t.driver_user_id = d.user_id AND t.status IN ('WAITING','ARRIVED','STARTED'))` + cancelCooldownSQL

	queryTelegramOnly := `
		SELECT d.user_id, u.telegram_id, d.last_lat, d.last_lng
		FROM drivers d JOIN users u ON u.id = d.user_id
		WHERE 1=1` + balanceCond + `
		  AND COALESCE(d.is_active, 0) = 1
		  AND COALESCE(d.manual_offline, 0) = 0
		  AND COALESCE(d.live_location_active, 0) = 1
		  AND d.last_live_location_at IS NOT NULL AND d.last_live_location_at >= ?
		  AND d.verification_status = 'approved'
		  AND ` + legal.SQLDriverDispatchLegalOK + `
		  AND d.last_lat IS NOT NULL AND d.last_lng IS NOT NULL
		  AND d.phone IS NOT NULL AND d.phone != ''
		  AND d.car_type IS NOT NULL AND d.car_type != ''
		  AND d.color IS NOT NULL AND d.color != ''
		  AND d.plate IS NOT NULL AND d.plate != ''
		  AND NOT EXISTS (SELECT 1 FROM trips t WHERE t.driver_user_id = d.user_id AND t.status IN ('WAITING','ARRIVED','STARTED'))` + cancelCooldownSQL

	rows, err := s.db.QueryContext(ctx, queryApp, argsApp...)
	appColsOK := true
	if err != nil && isMissingColumnErr(err) {
		appColsOK = false
		rows, err = s.db.QueryContext(ctx, queryTelegramOnly, argsTelegram...)
	}
	if err != nil {
		log.Printf("match_service: dispatch query: %v", truncateLog(err.Error(), logMaxChars))
		return
	}
	defer rows.Close()
	// Rider and driver share one users row, so a driver can order a ride. Never
	// offer it to themselves (TryAssign refuses the accept as well).
	var requestRiderID int64
	_ = s.db.QueryRowContext(ctx, `SELECT rider_user_id FROM ride_requests WHERE id = ?1`, requestID).Scan(&requestRiderID)
	var candidates []driverCandidate
	var sqlGridRows, skipEffZero, skipTooFar int
	for rows.Next() {
		sqlGridRows++
		var uID int64
		var telegramID int64
		var lat, lng sql.NullFloat64
		var appLat, appLng sql.NullFloat64
		var appLast sql.NullString
		var appActive int
		if appColsOK {
			if err := rows.Scan(&uID, &telegramID, &lat, &lng, &appLat, &appLng, &appLast, &appActive); err != nil {
				continue
			}
		} else {
			if err := rows.Scan(&uID, &telegramID, &lat, &lng); err != nil {
				continue
			}
			appLat, appLng = sql.NullFloat64{}, sql.NullFloat64{}
			appLast = sql.NullString{}
			appActive = 0
		}
		if requestRiderID != 0 && uID == requestRiderID {
			continue
		}
		loc := EffectiveDriverLocation{
			AppLat:            appLat,
			AppLng:            appLng,
			AppLastSeenAt:     appLast,
			AppLocationActive: sql.NullInt64{Int64: int64(appActive), Valid: appColsOK},
			LastLat:           lat,
			LastLng:           lng,
		}
		eLat, eLng := GetEffectiveDriverLocation(loc)
		log.Println("Driver location source:", GetEffectiveDriverLocationSource(loc))
		if eLat == 0 && eLng == 0 {
			skipEffZero++
			if s.cfg != nil && s.cfg.DispatchDebug {
				log.Printf("dispatch_audit: request=%s candidate_skip driver=%d reason=no_effective_location", requestID, uID)
			}
			continue
		}
		distKm := utils.HaversineMeters(pickupLat, pickupLng, eLat, eLng) / 1000
		if distKm > radiusKm {
			skipTooFar++
			if s.cfg != nil && s.cfg.DispatchDebug {
				log.Printf("dispatch_audit: request=%s candidate_skip driver=%d reason=outside_radius dist_km=%.3f radius_km=%.3f", requestID, uID, distKm, radiusKm)
			}
			continue
		}
		candidates = append(candidates, driverCandidate{
			UserID:     uID,
			TelegramID: telegramID,
			LastLat:    lat,
			LastLng:    lng,
			AppLat:     appLat,
			AppLng:     appLng,
			AppLastAt:  appLast,
			AppActive:  appActive,
			EffLat:     eLat,
			EffLng:     eLng,
			DistKm:     distKm,
		})
	}
	// A mid-stream failure (dropped Turso stream, SQLITE_BUSY) ends rows.Next()
	// early and is otherwise indistinguishable from a legitimately short result,
	// which would be logged below as "no eligible drivers" while drivers sat idle.
	rowsErr := rows.Err()
	// Audit: candidate drivers (always log for dispatch audit)
	{
		ids := make([]int64, 0, len(candidates))
		for _, c := range candidates {
			ids = append(ids, c.UserID)
		}
		log.Printf("dispatch_audit: request=%s sql_grid_rows=%d skip_eff_loc_zero=%d skip_outside_radius=%d candidate_drivers_in_radius=%d driver_ids_sample=%s",
			requestID, sqlGridRows, skipEffZero, skipTooFar, len(candidates), sampleInt64(ids, logSliceMaxItems))
		if s.cfg != nil && s.cfg.DispatchDebug {
			log.Printf("dispatch_debug: request=%s candidate_drivers=%d ids_sample=%s", requestID, len(candidates), sampleInt64(ids, logSliceMaxItems))
		}
	}
	if rowsErr != nil {
		log.Printf("match_service: candidate query truncated for request %s after %d row(s): %v", requestID, sqlGridRows, rowsErr)
	}
	if len(candidates) == 0 {
		if rowsErr != nil {
			// Do not claim "no eligible drivers" when the query itself failed.
			return
		}
		log.Printf("match_service: no eligible drivers for request %s (live location + balance%s, within radius)", requestID, balanceCond)
		return
	}
	sort.Slice(candidates, func(i, j int) bool { return candidates[i].DistKm < candidates[j].DistKm })
	cooldownSec := defaultDriverCooldown
	if s.cfg != nil && s.cfg.DispatchDriverCooldownSec > 0 {
		cooldownSec = s.cfg.DispatchDriverCooldownSec
	}
	batchWaitSec := dispatchBatchWaitSec
	if s.cfg != nil && s.cfg.DispatchWaitSeconds > 0 {
		batchWaitSec = s.cfg.DispatchWaitSeconds
	}

	// Process drivers in batches of N; wait 10s per batch for acceptance; if no accept, send to next batch.
	for batchStart := 0; batchStart < len(candidates); batchStart += dispatchBatchSize {
		select {
		case <-ctx.Done():
			return
		default:
		}
		if !s.requestStillDispatchable(ctx, requestID) {
			log.Printf("dispatch_audit: request=%s stopped (expired or no longer PENDING)", requestID)
			return
		}
		batchEnd := batchStart + dispatchBatchSize
		if batchEnd > len(candidates) {
			batchEnd = len(candidates)
		}
		batch := candidates[batchStart:batchEnd]
		var batchDriverIDs []int64

		for _, c := range batch {
			var currentStatus string
			if err := s.db.QueryRowContext(ctx, `SELECT status FROM ride_requests WHERE id = ?1`, requestID).Scan(&currentStatus); err != nil || currentStatus != domain.RequestStatusPending {
				return
			}
			var exists int
			if err := s.db.QueryRowContext(ctx, `SELECT 1 FROM request_notifications WHERE request_id = ?1 AND driver_user_id = ?2`, requestID, c.UserID).Scan(&exists); err == nil {
				continue
			}
			// An app-online driver is offered via a request_notifications row that the
			// app polls — there is no Telegram message to spam — so the per-driver
			// notify cooldown must NOT gate them. Gating app drivers here is exactly
			// what starved a second near-simultaneous order: every nearby driver had
			// just been stamped by the first order and was skipped for the second with
			// no row written and no retry, so order B reached nobody until radius
			// expansion ~48s later. The cooldown now applies only to Telegram sends.
			appFresh := c.AppActive == 1 && isFreshWithin(c.AppLastAt, driverLocationFreshnessSeconds)
			chatID, msgID := int64(0), 0
			if !appFresh {
				s.lastDriverNotifMu.Lock()
				last, ok := s.lastDriverNotif[c.UserID]
				if ok && time.Since(last) < time.Duration(cooldownSec)*time.Second {
					s.lastDriverNotifMu.Unlock()
					continue // do not send a second Telegram message so soon; a later pass re-offers
				}
				s.lastDriverNotif[c.UserID] = time.Now()
				s.lastDriverNotifMu.Unlock()

				text := formatOrderMessageToDriver(c.DistKm, riderPhone, estPrice)
				if !s.isDriverSharingLiveLocation(ctx, c.UserID) {
					text += liveLocationOrderHint
				}
				msg := tgbotapi.NewMessage(c.TelegramID, text)
				msg.ReplyMarkup = tgbotapi.NewInlineKeyboardMarkup(
					tgbotapi.NewInlineKeyboardRow(
						tgbotapi.NewInlineKeyboardButtonData("✅ Қабул қилиш", acceptCallbackPrefix+requestID),
					),
				)
				sentMsg, sendErr := s.bot.Send(msg)
				if sendErr != nil {
					// Do not record an offer the driver cannot see. A Telegram-only
					// driver does not poll request_notifications, so a chat_id=0 row
					// would just block every later re-offer of this request to them
					// for nothing. Let the next dispatch pass or location ping retry.
					log.Printf("match_service: send to driver %d: %v", c.TelegramID, truncateLog(sendErr.Error(), logMaxChars))
					continue
				}
				chatID = c.TelegramID
				msgID = sentMsg.MessageID
			}
			log.Printf("dispatch_audit: request=%s batch_send driver=%d dist_km=%.3f app=%v", requestID, c.UserID, c.DistKm, appFresh)
			if s.cfg != nil && s.cfg.DispatchDebug {
				log.Printf("dispatch_debug: request=%s try_driver=%d dist_km=%.3f app=%v", requestID, c.UserID, c.DistKm, appFresh)
			}
			if err := s.insertOfferNotification(ctx, requestID, c.UserID, chatID, msgID); err != nil {
				log.Printf("match_service: insert request_notifications request=%s driver=%d: %v", requestID, c.UserID, truncateLog(err.Error(), logMaxChars))
				continue
			}
			batchDriverIDs = append(batchDriverIDs, c.UserID)
		}
		if len(batchDriverIDs) > 0 {
			ws.NotifyDispatchChangedBurst()
		}

		// Wait up to batchWaitSec for a driver in this batch to accept. Event-driven:
		// block on a per-request wake channel that TryAssign / cancel / expire close
		// the instant the request leaves PENDING, instead of polling the DB every
		// second (which cost one round-trip per in-flight order per second). The
		// deadline is a hard fallback so a missed signal only costs latency, never a
		// hang; ctx.Done() ends it on shutdown. Returns from runPriorityDispatch when
		// the request is no longer dispatchable; falls through to the next batch when
		// the window elapses with the request still PENDING.
		if done := s.waitForBatchResponse(ctx, requestID, batchWaitSec); done {
			return
		}

		// Batch rotation continues to the next nearest drivers; keep request_notifications SENT so native app
		// polling (GET /driver/available-requests) stays populated until accept/cancel/expired (see DispatchOfferVisibleSeconds).
		visibleSec := DispatchOfferVisibleSeconds(s.cfg)
		log.Printf("dispatch_audit: request=%s batch_window_elapsed drivers_count=%d drivers_sample=%s after=%ds offers_remain_visible_sec=%d next_batch",
			requestID, len(batchDriverIDs), sampleInt64(batchDriverIDs, logSliceMaxItems), batchWaitSec, visibleSec)
	}
}

// BroadcastRequest starts batched priority dispatch (nearest first, 10s per batch, then next batch). Used by rider and radius expansion.
func (s *MatchService) BroadcastRequest(ctx context.Context, requestID string) error {
	s.StartPriorityDispatch(ctx, requestID)
	// WebSocket poke is sent from runPriorityDispatch after request_notifications rows are inserted,
	// so GET /driver/available-requests sees new offers when native drivers refetch (no Telegram row).
	return nil
}

// PulseDriverOnlineFromHTTP marks an eligible driver online and triggers NotifyDriverOfPendingRequests after POST /driver/location
// when cfg.EnableDriverHTTPLiveLocation is true (default). Same DB gates as dispatch (approved, legal, balance, profile fields).
// No-op if the driver already has an active trip or fails eligibility. Telegram bot online/live paths are separate and unchanged.
func (s *MatchService) PulseDriverOnlineFromHTTP(ctx context.Context, driverUserID int64) {
	if s == nil || s.db == nil {
		return
	}
	var activeTrip string
	_ = s.db.QueryRowContext(ctx, `
		SELECT id FROM trips WHERE driver_user_id = ?1 AND status IN ('WAITING','ARRIVED','STARTED') LIMIT 1`,
		driverUserID).Scan(&activeTrip)
	if activeTrip != "" {
		return
	}
	s.PulseDriverOnlineKnownFree(ctx, driverUserID)
}

// PulseDriverOnlineKnownFree is PulseDriverOnlineFromHTTP for callers that have
// ALREADY confirmed the driver has no active trip (POST /driver/location fetches
// the active trip anyway), so it skips the redundant active-trip re-check — one
// fewer round-trip on that hot path. Precondition: the caller guarantees the
// driver has no active WAITING/ARRIVED/STARTED trip (on-trip drivers are also
// excluded by dispatch, so a stray is_active would not surface orders anyway).
func (s *MatchService) PulseDriverOnlineKnownFree(ctx context.Context, driverUserID int64) {
	if s == nil || s.db == nil {
		return
	}
	balanceCond := " AND d.balance > 0"
	if s.cfg != nil && s.cfg.InfiniteDriverBalance {
		balanceCond = ""
	}
	var uid int64
	err := s.db.QueryRowContext(ctx, `
		SELECT d.user_id FROM drivers d
		WHERE d.user_id = ?1 AND d.verification_status = 'approved' AND `+legal.SQLDriverDispatchLegalOK+`
		AND d.phone IS NOT NULL AND d.phone != ''
		AND d.car_type IS NOT NULL AND d.car_type != ''
		AND d.color IS NOT NULL AND d.color != ''
		AND d.plate IS NOT NULL AND d.plate != ''`+balanceCond,
		driverUserID).Scan(&uid)
	if err != nil {
		return
	}
	nowStr := time.Now().UTC().Format("2006-01-02 15:04:05")
	// manual_offline is NOT cleared here. A driver app reports location in the
	// background, so clearing it on a location ping silently undid the OFFLINE
	// toggle: a driver who ended their shift and drove home kept receiving orders.
	// Coming back online is an explicit act — POST /driver/online, or sharing
	// Telegram live location — not a side effect of the phone reporting where it is.
	//
	// The eligibility query above already confirmed the driver row exists and
	// last_seen_at always changes, so a matched row yields RowsAffected == 1. That
	// lets us read manual_offline from the update's effect (0 rows == manually
	// offline) instead of a second SELECT.
	res, err := s.db.ExecContext(ctx, `
		UPDATE drivers SET is_active = 1, last_seen_at = ?1
		WHERE user_id = ?2 AND COALESCE(manual_offline, 0) = 0`, nowStr, driverUserID)
	if err != nil {
		log.Printf("match_service: mark driver %d online: %v", driverUserID, err)
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return // manually offline: leave is_active as-is and do not notify
	}
	s.SpawnNotifyDriverOfPendingRequests(auth.ContextWithDetachedActionSource(ctx), driverUserID)
}

// SpawnNotifyDriverOfPendingRequests runs NotifyDriverOfPendingRequests in a goroutine with
// per-driver coalescing: at most one run in flight per driver, and new runs no more often than
// DispatchDriverCooldownSec. Callers on hot paths (Telegram live-location ticks, POST /driver/location)
// must use this instead of spawning NotifyDriverOfPendingRequests directly.
func (s *MatchService) SpawnNotifyDriverOfPendingRequests(ctx context.Context, driverUserID int64) {
	if s == nil {
		return
	}
	cooldown := time.Duration(defaultDriverCooldown) * time.Second
	if s.cfg != nil && s.cfg.DispatchDriverCooldownSec > 0 {
		cooldown = time.Duration(s.cfg.DispatchDriverCooldownSec) * time.Second
	}
	if v, ok := s.lastNotifyRun.Load(driverUserID); ok {
		if last, ok := v.(time.Time); ok && time.Since(last) < cooldown {
			return
		}
	}
	if _, inFlight := s.notifyInFlight.LoadOrStore(driverUserID, struct{}{}); inFlight {
		return
	}
	s.lastNotifyRun.Store(driverUserID, time.Now())
	safe.Go("notify_driver_pending_requests", func() {
		defer s.notifyInFlight.Delete(driverUserID)
		s.NotifyDriverOfPendingRequests(ctx, driverUserID)
	})
}

// CleanupCancelledRequestOffers closes driver offers after a request is cancelled: deletes Telegram
// offer messages (best-effort), removes request_notifications rows so app polling stops showing the
// offer, and pokes native drivers over WebSocket to refetch. Mirrors the native-app cancel path
// (RiderRequestAppService.cleanupDispatchNotifications).
func (s *MatchService) CleanupCancelledRequestOffers(ctx context.Context, requestID string) {
	if s == nil || s.db == nil || requestID == "" {
		return
	}
	rows, err := s.db.QueryContext(ctx, `SELECT chat_id, message_id FROM request_notifications WHERE request_id = ?1 AND message_id != 0`, requestID)
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var chatID int64
			var msgID int
			if err := rows.Scan(&chatID, &msgID); err != nil {
				continue
			}
			if s.bot != nil && msgID != 0 {
				// Best-effort delete; ignore failures (message may already be gone).
				_, _ = s.bot.Request(tgbotapi.NewDeleteMessage(chatID, msgID))
			}
		}
	}
	_, _ = s.db.ExecContext(ctx, `DELETE FROM request_notifications WHERE request_id = ?1`, requestID)
	ws.NotifyDispatchChangedBurst()
}

// NotifyDriverOfPendingRequests sends any PENDING ride requests (within this driver's radius) to a driver who just came online.
// Skips requests already sent to this driver (request_notifications). Does not change existing dispatch logic.
// A brief delay allows a nearly-simultaneous rider commit to be visible before querying pending rows.
// Only sends if the driver's location is fresh (last_seen_at within 90s).
func (s *MatchService) NotifyDriverOfPendingRequests(ctx context.Context, driverUserID int64) {
	select {
	case <-ctx.Done():
		return
	case <-time.After(200 * time.Millisecond):
	}
	var telegramID int64
	var lat, lng sql.NullFloat64
	var appLat, appLng sql.NullFloat64
	var appLast sql.NullString
	var appActive int
	var isActive int
	var lastSeenAt, lastLiveAt sql.NullString
	var liveLocationActive int
	balanceCond := " AND d.balance > 0"
	if s.cfg != nil && s.cfg.InfiniteDriverBalance {
		balanceCond = ""
	}
	// Same driver-cancel cooldown the batch dispatch applies: a driver serving a
	// cancellation cooldown must not be re-offered orders through their location
	// pings either, or the cooldown is bypassed by simply moving.
	cancelCooldownSQL := s.driverCancelCooldownSQL(ctx)
	qApp := `
		SELECT u.telegram_id, d.last_lat, d.last_lng,
		       d.app_lat, d.app_lng, d.app_last_seen_at, COALESCE(d.app_location_active, 0),
		       d.is_active, COALESCE(d.manual_offline, 0), d.last_seen_at, d.last_live_location_at, COALESCE(d.live_location_active, 0)
		FROM drivers d JOIN users u ON u.id = d.user_id
		WHERE d.user_id = ?1 AND d.verification_status = 'approved' AND ` + legal.SQLDriverDispatchLegalOK + `
		  AND ((d.last_lat IS NOT NULL AND d.last_lng IS NOT NULL) OR (d.app_lat IS NOT NULL AND d.app_lng IS NOT NULL))` + balanceCond + cancelCooldownSQL
	qTelegramOnly := `
		SELECT u.telegram_id, d.last_lat, d.last_lng, d.is_active, COALESCE(d.manual_offline, 0), d.last_seen_at, d.last_live_location_at, COALESCE(d.live_location_active, 0)
		FROM drivers d JOIN users u ON u.id = d.user_id
		WHERE d.user_id = ?1 AND d.verification_status = 'approved' AND ` + legal.SQLDriverDispatchLegalOK + `
		  AND d.last_lat IS NOT NULL AND d.last_lng IS NOT NULL` + balanceCond + cancelCooldownSQL

	appColsOK := true
	var manualOffline int
	err := s.db.QueryRowContext(ctx, qApp, driverUserID).Scan(&telegramID, &lat, &lng, &appLat, &appLng, &appLast, &appActive, &isActive, &manualOffline, &lastSeenAt, &lastLiveAt, &liveLocationActive)
	if err != nil && isMissingColumnErr(err) {
		appColsOK = false
		err = s.db.QueryRowContext(ctx, qTelegramOnly, driverUserID).Scan(&telegramID, &lat, &lng, &isActive, &manualOffline, &lastSeenAt, &lastLiveAt, &liveLocationActive)
		appLat, appLng = sql.NullFloat64{}, sql.NullFloat64{}
		appLast = sql.NullString{}
		appActive = 0
	}
	if err != nil {
		if s.cfg != nil && s.cfg.DispatchDebug {
			log.Printf("dispatch_debug: driver=%d skipped: not_eligible_or_missing err=%v", driverUserID, truncateLog(err.Error(), logMaxChars))
		}
		return
	}
	loc := EffectiveDriverLocation{
		AppLat:            appLat,
		AppLng:            appLng,
		AppLastSeenAt:     appLast,
		AppLocationActive: sql.NullInt64{Int64: int64(appActive), Valid: appColsOK},
		LastLat:           lat,
		LastLng:           lng,
	}
	eLat, eLng := GetEffectiveDriverLocation(loc)
	log.Println("Driver location source:", GetEffectiveDriverLocationSource(loc))
	if eLat == 0 && eLng == 0 {
		if s.cfg != nil && s.cfg.DispatchDebug {
			log.Printf("dispatch_debug: driver=%d skipped: no_effective_location", driverUserID)
		}
		return
	}
	if isActive != 1 {
		if s.cfg != nil && s.cfg.DispatchDebug {
			log.Printf("dispatch_debug: driver=%d skipped: is_active=%d", driverUserID, isActive)
		}
		return
	}
	if manualOffline == 1 {
		if s.cfg != nil && s.cfg.DispatchDebug {
			log.Printf("dispatch_debug: driver=%d skipped: manual_offline=1", driverUserID)
		}
		return
	}
	// Online / dispatch eligible when either app location is fresh OR Telegram live is fresh.
	appFresh := false
	if appActive == 1 && appLast.Valid && appLast.String != "" {
		if t, err := parseUTCTime(appLast.String); err == nil {
			appFresh = time.Since(t) <= driverLocationFreshnessSeconds*time.Second
		}
	}
	telegramFresh := false
	if liveLocationActive == 1 && lastLiveAt.Valid && lastLiveAt.String != "" {
		if t, err := parseUTCTime(lastLiveAt.String); err == nil {
			telegramFresh = time.Since(t) <= driverLocationFreshnessSeconds*time.Second
		}
	}
	httpSeenFresh := isFreshWithin(lastSeenAt, driverLocationFreshnessSeconds)
	if !appFresh && !telegramFresh && !httpSeenFresh {
		if s.cfg != nil && s.cfg.DispatchDebug {
			log.Printf("dispatch_debug: driver=%d skipped: stale_location app_fresh=%v telegram_fresh=%v http_seen_fresh=%v", driverUserID, appFresh, telegramFresh, httpSeenFresh)
		}
		return
	}
	// Skip if driver already has an active (WAITING/ARRIVED/STARTED) trip.
	var activeTripID string
	_ = s.db.QueryRowContext(ctx, `
		SELECT id FROM trips WHERE driver_user_id = ?1 AND status IN ('WAITING','ARRIVED','STARTED') LIMIT 1`,
		driverUserID).Scan(&activeTripID)
	if activeTripID != "" {
		if s.cfg != nil && s.cfg.DispatchDebug {
			log.Printf("dispatch_debug: driver=%d skipped: has_active_trip=%s", driverUserID, activeTripID)
		}
		return
	}
	// Last arg: never offer a driver their own ride (rider and driver share one users row).
	args := []interface{}{domain.RequestStatusPending, driverUserID, driverUserID}
	// Pending requests still dispatchable: TTL is expires_at only (do not require created_at after driver went online).
	qStrict := `
		SELECT r.id, r.pickup_lat, r.pickup_lng, r.radius_km, r.pickup_grid
		FROM ride_requests r
		WHERE r.status = ?
		  AND r.expires_at > datetime('now')
		  AND r.drop_lat IS NOT NULL AND r.drop_lng IS NOT NULL
		  AND COALESCE(r.estimated_price, 0) > 0
		  AND COALESCE(r.destination_confirmed, 0) = 1
		  AND NOT EXISTS (SELECT 1 FROM request_notifications n WHERE n.request_id = r.id AND n.driver_user_id = ?)
		  AND r.rider_user_id != ?`
	qLegacy := `
		SELECT r.id, r.pickup_lat, r.pickup_lng, r.radius_km, r.pickup_grid
		FROM ride_requests r
		WHERE r.status = ?
		  AND r.expires_at > datetime('now')
		  AND r.drop_lat IS NOT NULL AND r.drop_lng IS NOT NULL
		  AND COALESCE(r.estimated_price, 0) > 0
		  AND NOT EXISTS (SELECT 1 FROM request_notifications n WHERE n.request_id = r.id AND n.driver_user_id = ?)
		  AND r.rider_user_id != ?`

	rows, err := s.db.QueryContext(ctx, qStrict, args...)
	if err != nil && isMissingColumnErr(err) {
		rows, err = s.db.QueryContext(ctx, qLegacy, args...)
	}
	if err != nil {
		log.Printf("match_service: NotifyDriverOfPendingRequests query: %v", truncateLog(err.Error(), logMaxChars))
		return
	}
	defer rows.Close()
	var toSend []struct {
		requestID string
		distKm    float64
	}
	for rows.Next() {
		var requestID string
		var pickupLat, pickupLng, radiusKm float64
		var pickupGrid sql.NullString
		if err := rows.Scan(&requestID, &pickupLat, &pickupLng, &radiusKm, &pickupGrid); err != nil {
			continue
		}
		distKm := utils.HaversineMeters(pickupLat, pickupLng, eLat, eLng) / 1000
		if distKm > radiusKm {
			if s.cfg != nil && s.cfg.DispatchDebug {
				log.Printf("dispatch_debug: driver=%d request=%s pickup_grid=%s dist_km=%.3f reason=outside_radius",
					driverUserID, requestID, pickupGrid.String, distKm)
			}
			continue
		}
		toSend = append(toSend, struct {
			requestID string
			distKm    float64
		}{requestID, distKm})
	}
	if s.cfg != nil && s.cfg.DispatchDebug {
		reqIDs := make([]string, 0, len(toSend))
		for _, it := range toSend {
			reqIDs = append(reqIDs, it.requestID)
		}
		log.Printf("dispatch_debug: driver=%d candidate_requests=%d req_ids_sample=%s", driverUserID, len(toSend), sampleString(reqIDs, logSliceMaxItems))
	}
	if err := rows.Err(); err != nil {
		return
	}
	for _, item := range toSend {
		select {
		case <-ctx.Done():
			return
		default:
		}
		var status string
		if err := s.db.QueryRowContext(ctx, `SELECT status FROM ride_requests WHERE id = ?1`, item.requestID).Scan(&status); err != nil || status != domain.RequestStatusPending {
			if s.cfg != nil && s.cfg.DispatchDebug {
				log.Printf("dispatch_debug: driver=%d request=%s skipped status=%s", driverUserID, item.requestID, status)
			}
			continue
		}
		if s.cfg != nil && s.cfg.DispatchDebug {
			log.Printf("dispatch_debug: driver=%d notify_request=%s dist_km=%.3f", driverUserID, item.requestID, item.distKm)
		}
		cooldownSec := defaultDriverCooldown
		if s.cfg != nil && s.cfg.DispatchDriverCooldownSec > 0 {
			cooldownSec = s.cfg.DispatchDriverCooldownSec
		}
		s.lastDriverNotifMu.Lock()
		last, ok := s.lastDriverNotif[driverUserID]
		if ok && time.Since(last) < time.Duration(cooldownSec)*time.Second {
			s.lastDriverNotifMu.Unlock()
			continue
		}
		s.lastDriverNotif[driverUserID] = time.Now()
		s.lastDriverNotifMu.Unlock()
		var riderPhone string
		_ = s.db.QueryRowContext(ctx, `SELECT COALESCE(u.phone,'') FROM ride_requests r JOIN users u ON u.id = r.rider_user_id WHERE r.id = ?1`, item.requestID).Scan(&riderPhone)
		riderPhone = strings.TrimSpace(riderPhone)
		var estPrice int64
		_ = s.db.QueryRowContext(ctx, `SELECT COALESCE(estimated_price, 0) FROM ride_requests WHERE id = ?1`, item.requestID).Scan(&estPrice)
		text := formatOrderMessageToDriver(item.distKm, riderPhone, estPrice)
		if !s.isDriverSharingLiveLocation(ctx, driverUserID) {
			text += liveLocationOrderHint
		}
		msg := tgbotapi.NewMessage(telegramID, text)
		msg.ReplyMarkup = tgbotapi.NewInlineKeyboardMarkup(
			tgbotapi.NewInlineKeyboardRow(
				tgbotapi.NewInlineKeyboardButtonData("✅ Қабул қилиш", acceptCallbackPrefix+item.requestID),
			),
		)
		chatID, msgID := int64(0), 0
		if !ShouldSkipDriverTripTelegramNotify(ctx, s.db, driverUserID) {
			sentMsg, sendErr := s.bot.Send(msg)
			chatID = telegramID
			if sendErr != nil {
				log.Printf("match_service: send pending request to driver %d: %v", driverUserID, truncateLog(sendErr.Error(), logMaxChars))
				if s.cfg == nil || !s.cfg.EnableDriverHTTPLiveLocation {
					continue
				}
				chatID = 0
				msgID = 0
			} else {
				msgID = sentMsg.MessageID
			}
		}
		if err := s.insertOfferNotification(ctx, item.requestID, driverUserID, chatID, msgID); err != nil {
			log.Printf("match_service: insert pending notification request=%s driver=%d: %v", item.requestID, driverUserID, truncateLog(err.Error(), logMaxChars))
			continue
		}
		ws.NotifyDispatchChangedBurst()
		// Throttle Telegram sends only; native-app polling rows need no delay between offers.
		if !ShouldSkipDriverTripTelegramNotify(ctx, s.db, driverUserID) {
			time.Sleep(1 * time.Second)
		}
	}
}

// AdminNearestDispatchDriver is one driver who may receive a manual admin offer, with distance from pickup.
// Distance is computed for sorting/display only.
type AdminNearestDispatchDriver struct {
	ID         int64   `json:"id"`
	TelegramID int64   `json:"telegram_id"`
	DistanceKm float64 `json:"distance_km"`
	LastLat    float64 `json:"last_lat"`
	LastLng    float64 `json:"last_lng"`
}

// sqlAdminOfferDriverPredicates is the shared WHERE clause (after JOIN) for admin manual offers.
// This must stay aligned with what the admin UI can select: map + GET /nearest-requests do not require
// balance, legal acceptances, or fresh live location. Automatic dispatch still enforces those separately.
func (s *MatchService) sqlAdminOfferDriverPredicates(ctx context.Context) string {
	return `d.verification_status = 'approved'
		  AND ((d.last_lat IS NOT NULL AND d.last_lng IS NOT NULL) OR (d.app_lat IS NOT NULL AND d.app_lng IS NOT NULL))
		  AND NOT EXISTS (SELECT 1 FROM trips t WHERE t.driver_user_id = d.user_id AND t.status IN ('WAITING','ARRIVED','STARTED'))` + s.driverCancelCooldownSQL(ctx)
}

// AdminNearestDispatchDrivers returns drivers the admin may manually offer: approved, last known coordinates,
// and not on an active trip. **Distance does not filter results**; results are sorted by km from pickup.
func (s *MatchService) AdminNearestDispatchDrivers(ctx context.Context, requestID string) ([]AdminNearestDispatchDriver, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("match service unavailable")
	}
	var pickupLat, pickupLng float64
	if err := s.db.QueryRowContext(ctx, `SELECT pickup_lat, pickup_lng FROM ride_requests WHERE id = ?1`, requestID).Scan(&pickupLat, &pickupLng); err != nil {
		return nil, err
	}

	pred := s.sqlAdminOfferDriverPredicates(ctx)
	rows, err := s.db.QueryContext(ctx, `
		SELECT d.user_id, u.telegram_id, d.last_lat, d.last_lng,
		       d.app_lat, d.app_lng, d.app_last_seen_at, COALESCE(d.app_location_active, 0)
		FROM drivers d JOIN users u ON u.id = d.user_id
		WHERE `+pred)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var candidates []driverCandidate
	for rows.Next() {
		var uID, telegramID int64
		var lat, lng sql.NullFloat64
		var appLat, appLng sql.NullFloat64
		var appLast sql.NullString
		var appActive int
		if err := rows.Scan(&uID, &telegramID, &lat, &lng, &appLat, &appLng, &appLast, &appActive); err != nil {
			continue
		}
		loc := EffectiveDriverLocation{
			AppLat:            appLat,
			AppLng:            appLng,
			AppLastSeenAt:     appLast,
			AppLocationActive: sql.NullInt64{Int64: int64(appActive), Valid: true},
			LastLat:           lat,
			LastLng:           lng,
		}
		eLat, eLng := GetEffectiveDriverLocation(loc)
		log.Println("Driver location source:", GetEffectiveDriverLocationSource(loc))
		distKm := utils.HaversineMeters(pickupLat, pickupLng, eLat, eLng) / 1000
		candidates = append(candidates, driverCandidate{
			UserID:     uID,
			TelegramID: telegramID,
			LastLat:    lat,
			LastLng:    lng,
			AppLat:     appLat,
			AppLng:     appLng,
			AppLastAt:  appLast,
			AppActive:  appActive,
			EffLat:     eLat,
			EffLng:     eLng,
			DistKm:     distKm,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	sort.Slice(candidates, func(i, j int) bool { return candidates[i].DistKm < candidates[j].DistKm })
	out := make([]AdminNearestDispatchDriver, 0, len(candidates))
	for _, c := range candidates {
		out = append(out, AdminNearestDispatchDriver{
			ID:         c.UserID,
			TelegramID: c.TelegramID,
			DistanceKm: c.DistKm,
			LastLat:    c.EffLat,
			LastLng:    c.EffLng,
		})
	}
	return out, nil
}

// AdminSendOfferToDriver sends the same Telegram + request_notifications flow as automatic dispatch,
// for one driver chosen from the admin map. Eligibility matches AdminNearestDispatchDrivers.
func (s *MatchService) AdminSendOfferToDriver(ctx context.Context, requestID string, driverUserID int64) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("match service unavailable")
	}
	if driverUserID <= 0 {
		return ErrAdminDriverNotEligible
	}

	var pickupLat, pickupLng float64
	err := s.db.QueryRowContext(ctx, `
		SELECT pickup_lat, pickup_lng FROM ride_requests
		WHERE id = ?1 AND status = ?2 AND expires_at > datetime('now')
		  AND (assigned_driver_user_id IS NULL OR assigned_driver_user_id = 0)`,
		requestID, domain.RequestStatusPending).Scan(&pickupLat, &pickupLng)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrRideRequestNotOfferable
		}
		return err
	}

	var existingNotifStatus string
	var hasNotif bool
	err = s.db.QueryRowContext(ctx, `
		SELECT status FROM request_notifications WHERE request_id = ?1 AND driver_user_id = ?2`,
		requestID, driverUserID).Scan(&existingNotifStatus)
	if err == nil {
		hasNotif = true
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if hasNotif {
		switch existingNotifStatus {
		case domain.NotificationStatusAccepted:
			return ErrAdminOfferAlreadyAccepted
		case domain.NotificationStatusSent, domain.NotificationStatusTimeout, domain.NotificationStatusRejected:
			// Admin resend: same row, new Telegram message + refresh polling row.
		default:
			return fmt.Errorf("%w (status=%q)", ErrAdminOfferExists, existingNotifStatus)
		}
	}

	pred := s.sqlAdminOfferDriverPredicates(ctx)
	var telegramID int64
	var lastLat, lastLng sql.NullFloat64
	var appLat, appLng sql.NullFloat64
	var appLast sql.NullString
	var appActive int
	err = s.db.QueryRowContext(ctx, `
		SELECT u.telegram_id, d.last_lat, d.last_lng,
		       d.app_lat, d.app_lng, d.app_last_seen_at, COALESCE(d.app_location_active, 0)
		FROM drivers d JOIN users u ON u.id = d.user_id
		WHERE d.user_id = ?1 AND `+pred,
		driverUserID).Scan(&telegramID, &lastLat, &lastLng, &appLat, &appLng, &appLast, &appActive)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrAdminDriverNotEligible
		}
		return err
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
	log.Println("Driver location source:", GetEffectiveDriverLocationSource(loc))
	distKm := utils.HaversineMeters(pickupLat, pickupLng, eLat, eLng) / 1000
	var riderPhone string
	_ = s.db.QueryRowContext(ctx, `SELECT COALESCE(u.phone,'') FROM ride_requests r JOIN users u ON u.id = r.rider_user_id WHERE r.id = ?1`, requestID).Scan(&riderPhone)
	riderPhone = strings.TrimSpace(riderPhone)
	var estPrice int64
	_ = s.db.QueryRowContext(ctx, `SELECT COALESCE(estimated_price, 0) FROM ride_requests WHERE id = ?1`, requestID).Scan(&estPrice)

	text := formatOrderMessageToDriver(distKm, riderPhone, estPrice)
	if !s.isDriverSharingLiveLocation(ctx, driverUserID) {
		text += liveLocationOrderHint
	}

	// If the driver is online via app (fresh app_last_seen_at), prefer app polling delivery (no Telegram send).
	appFresh := appActive == 1 && isFreshWithin(appLast, driverLocationFreshnessSeconds)
	chatID, msgID := int64(0), 0
	if !appFresh {
		chatID = telegramID
		if s.bot != nil {
			msg := tgbotapi.NewMessage(telegramID, text)
			msg.ReplyMarkup = tgbotapi.NewInlineKeyboardMarkup(
				tgbotapi.NewInlineKeyboardRow(
					tgbotapi.NewInlineKeyboardButtonData("✅ Қабул қилиш", acceptCallbackPrefix+requestID),
				),
			)
			sentMsg, sendErr := s.bot.Send(msg)
			if sendErr != nil {
				log.Printf("admin_offer: telegram send driver=%d request=%s err=%v", driverUserID, requestID, truncateLog(sendErr.Error(), logMaxChars))
				if s.cfg == nil || !s.cfg.EnableDriverHTTPLiveLocation {
					return fmt.Errorf("%w: %v", ErrAdminOfferTelegramFail, sendErr)
				}
				chatID = 0
				msgID = 0
			} else {
				msgID = sentMsg.MessageID
			}
		} else {
			if s.cfg == nil || !s.cfg.EnableDriverHTTPLiveLocation {
				return ErrAdminOfferNoTelegram
			}
			chatID = 0
			msgID = 0
		}
	}

	if !hasNotif {
		if err := s.insertOfferNotification(ctx, requestID, driverUserID, chatID, msgID); err != nil {
			if strings.Contains(strings.ToLower(err.Error()), "unique") {
				return ErrAdminOfferExists
			}
			return err
		}
		// Wake long-pollers, same as automatic dispatch. Without this an
		// admin-pushed offer only reached the driver on their next timed poll.
		ws.NotifyDispatchChangedBurst()
		return nil
	}
	// Refresh created_at too. The app queue only shows offers created within the
	// last ~90s and the expiry sweep TIMEOUTs SENT rows older than that, so
	// re-sending without resetting created_at produced a row the app driver never
	// saw and that flipped back to TIMEOUT within seconds.
	res, err := s.db.ExecContext(ctx, `
		UPDATE request_notifications
		SET chat_id = ?1, message_id = ?2, status = ?3, created_at = datetime('now')
		WHERE request_id = ?4 AND driver_user_id = ?5`,
		chatID, msgID, domain.NotificationStatusSent, requestID, driverUserID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrAdminOfferExists
	}
	ws.NotifyDispatchChangedBurst()
	return nil
}

// sqlDriverNotOnCancelCooldownFragment excludes drivers serving a cancellation
// cooldown.
//
// A driver who repeatedly accepts and then cancels strands riders who have
// already been told a specific car is coming. Riders were penalised for
// cancelling from the first occurrence; this is the missing other half, kept
// deliberately gentler (a temporary dispatch pause, not a block).
const sqlDriverNotOnCancelCooldownFragment = `
		  AND NOT EXISTS (
			SELECT 1 FROM driver_cancel_state dcs
			WHERE dcs.driver_user_id = d.user_id
			  AND dcs.cooldown_until IS NOT NULL
			  AND dcs.cooldown_until > datetime('now')
		  )`

// driverCancelCooldownSQL returns the cooldown predicate, or an empty string on a
// database where the guard table does not exist yet.
//
// SQLite fails to prepare a statement referencing a missing table, so embedding
// the fragment unconditionally would break every dispatch query on a database
// that has not run migration 066 — turning a supply-quality guard into a total
// dispatch outage. Probed once per query build; sqlite_master lookups are cheap
// and this keeps the schema check next to the thing that depends on it.
func (s *MatchService) driverCancelCooldownSQL(ctx context.Context) string {
	if s == nil || s.db == nil {
		return ""
	}
	var n int
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='driver_cancel_state'`).Scan(&n); err != nil || n == 0 {
		return ""
	}
	return sqlDriverNotOnCancelCooldownFragment
}
