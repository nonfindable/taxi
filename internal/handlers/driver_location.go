package handlers

import (
	"context"
	"database/sql"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
	"taxi-mvp/internal/auth"
	"taxi-mvp/internal/config"
	"taxi-mvp/internal/domain"
	"taxi-mvp/internal/legal"
	"taxi-mvp/internal/logger"
	"taxi-mvp/internal/services"
	"taxi-mvp/internal/utils"
	"taxi-mvp/internal/ws"
)

// DriverLocationAccuracyMaxMeters caps quality for trip polyline AddPoint + live WS updates.
// Dispatch / online (last_seen_at, last_live_location_at, grid_id) still updates when accuracy is worse,
// so native apps are not excluded from matching just because the device reported e.g. 65m accuracy.
const DriverLocationAccuracyMaxMeters = services.TripPointAccuracyMaxMeters

// IgnoreReasonAccuracy returns the ignore reason when accuracy is too low, or empty string when acceptable.
func IgnoreReasonAccuracy(accuracy float64) string {
	if accuracy > 0 && accuracy > DriverLocationAccuracyMaxMeters {
		return "accuracy too low"
	}
	return ""
}

// DriverLocationRequest is the JSON body for POST /driver/location. driver_id comes from auth context.
type DriverLocationRequest struct {
	Lat       float64 `json:"lat" binding:"required"`
	Lng       float64 `json:"lng" binding:"required"`
	Accuracy  float64 `json:"accuracy"`  // meters; optional; >50 skips trip AddPoint only, not dispatch freshness
	Timestamp *int64  `json:"timestamp"` // Unix seconds (GPS fix); optional; server uses wall clock for last_seen_at / last_live_location_at
}

// loadDriverActiveTripAndLegal fetches, in ONE round-trip, the driver's active
// trip (id+status, empty strings if none) and whether their driver legal
// acceptances are current — folding two reads on the POST /driver/location hot
// path into one. legalOK uses the same driver_terms + privacy_policy_driver
// active-version COUNT as legal.Service.DriverHasActiveLegal. Extracted so this
// non-trivial SQL is unit-tested against a DB (the handler is not).
func loadDriverActiveTripAndLegal(ctx context.Context, db *sql.DB, driverID int64) (activeTrip, status string, legalOK bool, err error) {
	var lo int
	err = db.QueryRowContext(ctx, `
		SELECT
		  COALESCE(at.id, ''),
		  COALESCE(at.status, ''),
		  CASE WHEN 2 = (
		    SELECT COUNT(*) FROM legal_acceptances la
		    INNER JOIN legal_documents ld ON ld.document_type = la.document_type AND ld.version = la.version AND ld.is_active = 1
		    WHERE la.user_id = ?1 AND la.document_type IN ('driver_terms','privacy_policy_driver')
		  ) THEN 1 ELSE 0 END
		FROM (SELECT 1) dummy
		LEFT JOIN (
		  SELECT id, status FROM trips WHERE driver_user_id = ?1 AND status IN ('WAITING','ARRIVED','STARTED') LIMIT 1
		) at ON 1=1`,
		driverID).Scan(&activeTrip, &status, &lo)
	legalOK = lo == 1
	return
}

// DriverLocation updates driver's last position and optionally adds a point to active trip.
// Returns {"ok": true} or {"ok": true, "ignored": "reason"} when update is ignored. Broadcasts driver_location_update with lat, lng, distance_km, fare when trip is STARTED.
// When driver has no active (WAITING/ARRIVED/STARTED) trip and is not manually offline, also marks driver available again
// and runs pending-request dispatch (for example right after finishing a trip from the Mini App).
func DriverLocation(db *sql.DB, tripSvc *services.TripService, matchSvc *services.MatchService, driverBot *tgbotapi.BotAPI, hub *ws.Hub, cfg *config.Config, fareSvc *services.FareService) gin.HandlerFunc {
	return func(c *gin.Context) {
		u := auth.UserFromContext(c.Request.Context())
		if u == nil || u.Role != domain.RoleDriver {
			logger.AuthFailure("driver auth required")
			c.JSON(http.StatusUnauthorized, gin.H{"error": "driver auth required"})
			return
		}
		var req DriverLocationRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid body"})
			return
		}
		// Same check as POST /driver/location/app: these points feed dispatch and the metered fare.
		if !validLatLng(req.Lat, req.Lng) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid lat/lng"})
			return
		}
		ctx := c.Request.Context()
		driverID := u.UserID
		// One query for the active trip (id+status) AND the driver legal check —
		// folded from two separate reads on this hot ping path (fires every ~5s per
		// online driver). legalOK is the same driver_terms + privacy_policy_driver
		// active-version check as legal.Service.DriverHasActiveLegal.
		activeTrip, activeTripStatus, legalOK, _ := loadDriverActiveTripAndLegal(ctx, db, driverID)
		if activeTrip == "" && !legalOK {
			c.JSON(http.StatusForbidden, gin.H{"error": legal.ErrCodeRequired})
			return
		}
		// Always use server wall clock for last_seen_at / last_live_location_at. Client-reported
		// timestamp (GPS fix time) often lags by seconds vs the previous DB row; comparing it to
		// last_seen_at caused the whole UPDATE to be skipped so native apps never refreshed
		// live_location_active / last_live_location_at and were excluded from dispatch.
		// Optional req.timestamp remains accepted for forward compatibility but does not gate writes.
		nowStr := time.Now().UTC().Format("2006-01-02 15:04:05")
		gridID := utils.GridID(req.Lat, req.Lng)
		if cfg != nil && cfg.DispatchDebug {
			logger.DriverLocation("", driverID, "grid_update", "grid_id="+gridID)
		}
		// nil cfg (e.g. tests): treat like default-on HTTP live so position rows still update.
		httpLive := cfg == nil || cfg.EnableDriverHTTPLiveLocation
		if httpLive {
			_, _ = db.ExecContext(ctx, `
				UPDATE drivers SET last_lat = ?1, last_lng = ?2, last_seen_at = ?3, grid_id = ?4,
					last_live_location_at = ?3, live_location_active = 1 WHERE user_id = ?5`,
				req.Lat, req.Lng, nowStr, gridID, driverID)
			// Only pulse "online + notify pending" when the driver has no active trip.
			// We already fetched the active trip above, so call the KnownFree variant
			// that skips Pulse's own active-trip re-check (one fewer round-trip). This
			// also entirely skips the pulse on every ping from a mid-trip driver.
			if matchSvc != nil && activeTrip == "" {
				matchSvc.PulseDriverOnlineKnownFree(ctx, driverID)
			}
		} else {
			_, _ = db.ExecContext(ctx, `
				UPDATE drivers SET last_lat = ?1, last_lng = ?2, last_seen_at = ?3, grid_id = ?4 WHERE user_id = ?5`,
				req.Lat, req.Lng, nowStr, gridID, driverID)
		}

		// Rider app: broadcast compact driver_location events while dispatch is active (WAITING/ARRIVED/STARTED).
		// Preferred over embedding driver payload in every status event; keeps frames small.
		if hub != nil && activeTrip != "" {
			payload := map[string]interface{}{"lat": req.Lat, "lng": req.Lng}
			hub.BroadcastToTrip(activeTrip, ws.Event{
				Type:       "driver_location",
				TripStatus: activeTripStatus,
				Payload:    payload,
			})
		}

		var tripID string
		var ignoredReason string
		if tripSvc != nil {
			// Reuse the active-trip lookup above instead of a second query: a driver
			// has at most one active trip, so when it is STARTED it is exactly the
			// trip AddPoint needs.
			if activeTripStatus == domain.TripStatusStarted {
				tripID = activeTrip
			}
			if tripID != "" {
				// The service applies the accuracy filter (same 50 m limit) and, even
				// for an inaccurate fix, records that the app source is live so the
				// driver's Telegram live-location points for the same trip stop
				// adding distance (one source per trip; no double counting).
				accepted, reason, addErr := tripSvc.AddPointFromSource(ctx, tripID, driverID, req.Lat, req.Lng, time.Now(), services.TripPointSourceApp, req.Accuracy)
				if addErr != nil {
					c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to add point"})
					return
				}
				if !accepted && reason != "" {
					ignoredReason = reason
				}
				if accepted {
					logger.DriverLocation(tripID, driverID, "accepted", "")
					// Only broadcast if trip is still STARTED; include live distance_km and fare for frontend
					var status string
					var distanceM int64
					_ = db.QueryRowContext(ctx, `SELECT status, distance_m FROM trips WHERE id = ?1`, tripID).Scan(&status, &distanceM)
					if hub != nil && status == domain.TripStatusStarted {
						payload := map[string]interface{}{"lat": req.Lat, "lng": req.Lng}
						distanceKm := float64(distanceM) / 1000
						payload["distance_km"] = distanceKm
						if fareSvc != nil {
							if fare, err := fareSvc.CalculateFare(ctx, distanceKm); err == nil {
								payload["fare"] = fare
							}
						} else if cfg != nil {
							payload["fare"] = utils.CalculateFareRounded(float64(cfg.StartingFee), float64(cfg.PricePerKm), distanceKm)
						}
						hub.BroadcastToTrip(tripID, ws.Event{
							Type:       "driver_location_update",
							TripStatus: domain.TripStatusStarted,
							Payload:    payload,
						})
					}
				}
			}
		}
		// Telegram driver bot is unchanged: it still sets last_live_location_at / live_location_active from live location edits.
		// HTTP uses cfg.EnableDriverHTTPLiveLocation (default true; set ENABLE_DRIVER_HTTP_LIVE_LOCATION=false for grid-only pings).

		if ignoredReason != "" {
			c.JSON(http.StatusOK, gin.H{"ok": true, "ignored": ignoredReason})
			return
		}
		c.JSON(http.StatusOK, gin.H{"ok": true})
	}
}
