package handlers

import (
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
	"taxi-mvp/internal/auth"
	"taxi-mvp/internal/domain"
	"taxi-mvp/internal/repositories"
	"taxi-mvp/internal/services"
	"taxi-mvp/internal/utils"
)

// AdminHandlers exposes admin HTTP endpoints.
type AdminHandlers struct {
	svc       *services.AdminService
	matchSvc  *services.MatchService
	driverBot *tgbotapi.BotAPI
	db        *sql.DB
	tripSvc   *services.TripService // optional; enables the /trips admin actions
}

// WithTripService enables the stuck-trip admin routes (list, force-finish, cancel).
func (h *AdminHandlers) WithTripService(tripSvc *services.TripService) *AdminHandlers {
	if h != nil {
		h.tripSvc = tripSvc
	}
	return h
}

// NewAdminHandlers creates AdminHandlers. driverBot can be nil; then verify notifications are skipped.
// db is used for legal monitoring and rider list routes; may be nil (those routes are skipped).
func NewAdminHandlers(svc *services.AdminService, matchSvc *services.MatchService, driverBot *tgbotapi.BotAPI, db *sql.DB) *AdminHandlers {
	return &AdminHandlers{svc: svc, matchSvc: matchSvc, driverBot: driverBot, db: db}
}

// Register registers admin routes on the given router.
// When adminAPIToken is empty, routes are not mounted (never exposed open).
func (h *AdminHandlers) Register(r *gin.Engine, adminAPIToken string) {
	if h == nil || h.svc == nil {
		return
	}
	adminAPIToken = strings.TrimSpace(adminAPIToken)
	if adminAPIToken == "" {
		log.Printf("admin_http: ADMIN_API_TOKEN unset; admin routes not mounted")
		return
	}
	mw := auth.RequireAdminAPIToken(adminAPIToken)
	requestCode, verifyCode := auth.AdminRequestCodeHandler(), auth.AdminVerifyCodeHandler()
	for _, base := range []string{"/admin", "/api/admin", "/api/v1/admin", "/v1/admin"} {
		// Outside the token middleware: this is how the dashboard obtains a token.
		r.POST(base+"/auth/request-code", requestCode)
		r.POST(base+"/auth/verify-code", verifyCode)
		g := r.Group(base, mw)
		g.GET("/drivers", h.ListDrivers)
		g.GET("/map/drivers", h.ListDriversForMap)
		g.GET("/map/ride-requests", h.ListRideRequestsForMap)
		g.GET("/nearest-drivers", h.NearestDriversForRequest)
		g.GET("/nearest-requests", h.NearestRequestsForDriver)
		g.POST("/ride-requests/:request_id/offer", h.OfferRideRequest)
		g.GET("/drivers/:id/ledger", h.ListDriverLedger)
		g.GET("/riders", h.ListRiders)
		g.POST("/drivers/:id/add-balance", h.AddBalance)
		g.POST("/drivers/:id/adjust-balance", h.AdjustBalance)
		g.POST("/drivers/:id/deduct-balance", h.DeductBalance)
		g.POST("/drivers/:id/verify", h.VerifyDriver)
		g.GET("/payments", h.ListPayments)
		g.GET("/dashboard", h.Dashboard)
		if h.tripSvc != nil && h.db != nil {
			g.GET("/trips/stale", h.ListStaleTrips)
			g.POST("/trips/:id/finish", h.ForceFinishTrip)
			g.POST("/trips/:id/cancel", h.ForceCancelTrip)
		}
	}
}

func queryFirstNonEmpty(c *gin.Context, keys ...string) string {
	for _, k := range keys {
		if v := strings.TrimSpace(c.Query(k)); v != "" {
			return v
		}
	}
	return ""
}

// NearestDriversForRequest returns drivers eligible for a manual admin offer for this request.
// GET /v1/admin/nearest-drivers?request_id=... (aliases: ride_request_id, requestId, id).
//
// Distance does not affect who is included: all eligible drivers are returned, sorted by km from pickup for display only.
func (h *AdminHandlers) NearestDriversForRequest(c *gin.Context) {
	requestID := queryFirstNonEmpty(c, "request_id", "ride_request_id", "requestId", "id")
	if requestID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "request_id query parameter is required"})
		return
	}
	if h.matchSvc == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "nearest drivers unavailable"})
		return
	}

	drivers, err := h.matchSvc.AdminNearestDispatchDrivers(c.Request.Context(), requestID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			c.JSON(http.StatusNotFound, gin.H{"error": "ride request not found"})
			return
		}
		log.Printf("admin nearest-drivers: request_id=%s err=%v", requestID, err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to list nearest drivers"})
		return
	}
	c.JSON(http.StatusOK, drivers)
}

type adminOfferRideBody struct {
	DriverID    int64 `json:"driver_id"`
	DriverIDAlt int64 `json:"driverId"`
}

// OfferRideRequest sends a dispatch offer to one driver (Telegram + request_notifications).
// If a row already exists with SENT, TIMEOUT, or REJECTED, the offer is sent again and the row is refreshed.
// POST body: { "driver_id": <int> } (optional alias "driverId").
func (h *AdminHandlers) OfferRideRequest(c *gin.Context) {
	requestID := strings.TrimSpace(c.Param("request_id"))
	if requestID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "request_id is required"})
		return
	}
	if h.matchSvc == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "offer unavailable"})
		return
	}
	var body adminOfferRideBody
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid body"})
		return
	}
	driverID := body.DriverID
	if driverID == 0 {
		driverID = body.DriverIDAlt
	}
	if driverID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "driver_id is required"})
		return
	}

	err := h.matchSvc.AdminSendOfferToDriver(c.Request.Context(), requestID, driverID)
	if err != nil {
		switch {
		case errors.Is(err, services.ErrRideRequestNotOfferable):
			c.JSON(http.StatusNotFound, gin.H{"error": "ride request not found or not pending"})
		case errors.Is(err, services.ErrAdminDriverNotEligible):
			c.JSON(http.StatusBadRequest, gin.H{"error": "driver not eligible for offer"})
		case errors.Is(err, services.ErrAdminOfferAlreadyAccepted):
			c.JSON(http.StatusConflict, gin.H{"error": "driver already accepted this request"})
		case errors.Is(err, services.ErrAdminOfferExists):
			c.JSON(http.StatusConflict, gin.H{"error": "offer already recorded for this driver"})
		case errors.Is(err, services.ErrAdminOfferNoTelegram):
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "telegram bot not configured"})
		case errors.Is(err, services.ErrAdminOfferTelegramFail):
			c.JSON(http.StatusBadGateway, gin.H{"error": "failed to send telegram notification"})
		default:
			log.Printf("admin offer: request=%s driver=%d err=%v", requestID, driverID, err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to send offer"})
		}
		return
	}
	c.Status(http.StatusNoContent)
}

type adminNearestRequest struct {
	RequestID  string  `json:"request_id"`
	PickupLat  float64 `json:"pickup_lat,omitempty"`
	PickupLng  float64 `json:"pickup_lng,omitempty"`
	ExpiresAt  string  `json:"expires_at,omitempty"`
	DistanceKm float64 `json:"distance_km,omitempty"`
	RiderPhone string  `json:"rider_phone,omitempty"`
}

// NearestRequestsForDriver returns pending ride requests that can be offered to the selected driver.
// GET /v1/admin/nearest-requests?driver_id=... (aliases: driverId, id).
//
// Admin default: **unlimited distance** (no radius filtering). Requests must be pending and not expired.
func (h *AdminHandlers) NearestRequestsForDriver(c *gin.Context) {
	if h == nil || h.db == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "db unavailable"})
		return
	}

	driverIDStr := queryFirstNonEmpty(c, "driver_id", "driverId", "id")
	driverID, err := strconv.ParseInt(driverIDStr, 10, 64)
	if err != nil || driverID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "driver_id query parameter is required"})
		return
	}

	// Load driver last known coordinates (required to compute distance; if missing, return empty list).
	var lastLat, lastLng sql.NullFloat64
	if err := h.db.QueryRowContext(c.Request.Context(), `SELECT last_lat, last_lng FROM drivers WHERE user_id = ?1`, driverID).Scan(&lastLat, &lastLng); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			c.JSON(http.StatusNotFound, gin.H{"error": "driver not found"})
			return
		}
		log.Printf("admin_http: failed to load driver location: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to load driver location"})
		return
	}
	if !lastLat.Valid || !lastLng.Valid {
		c.JSON(http.StatusOK, []adminNearestRequest{})
		return
	}

	rows, err := h.db.QueryContext(c.Request.Context(), `
		SELECT r.id, r.pickup_lat, r.pickup_lng, COALESCE(r.expires_at,''), COALESCE(u.phone,'')
		FROM ride_requests r
		JOIN users u ON u.id = r.rider_user_id
		WHERE r.status = 'PENDING'
		  AND r.expires_at > datetime('now')
		  AND (r.assigned_driver_user_id IS NULL OR r.assigned_driver_user_id = 0)
		  AND r.pickup_lat IS NOT NULL AND r.pickup_lng IS NOT NULL`)
	if err != nil {
		log.Printf("admin_http: failed to list ride requests: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to list ride requests"})
		return
	}
	defer rows.Close()

	out := make([]adminNearestRequest, 0, 32)
	for rows.Next() {
		var (
			reqID      string
			pLat, pLng float64
			expiresAt  string
			riderPhone string
		)
		if err := rows.Scan(&reqID, &pLat, &pLng, &expiresAt, &riderPhone); err != nil {
			log.Printf("admin_http: failed to read ride requests: %v", err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to read ride requests"})
			return
		}
		distKm := utils.HaversineMeters(lastLat.Float64, lastLng.Float64, pLat, pLng) / 1000
		out = append(out, adminNearestRequest{
			RequestID:  reqID,
			PickupLat:  pLat,
			PickupLng:  pLng,
			ExpiresAt:  expiresAt,
			DistanceKm: distKm,
			RiderPhone: strings.TrimSpace(riderPhone),
		})
	}
	if err := rows.Err(); err != nil {
		log.Printf("admin_http: failed to list ride requests: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to list ride requests"})
		return
	}

	// Sorting is optional; distance filtering is intentionally NOT applied for admin.
	sort.Slice(out, func(i, j int) bool { return out[i].DistanceKm < out[j].DistanceKm })
	c.JSON(http.StatusOK, out)
}

// ListRiders returns admin rider DTOs (GET /admin/riders).
func (h *AdminHandlers) ListRiders(c *gin.Context) {
	ctx := c.Request.Context()
	riders, err := h.svc.ListRiders(ctx)
	if err != nil {
		log.Printf("admin_http: failed to list riders: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to list riders"})
		return
	}
	c.JSON(http.StatusOK, riders)
}

// ListDrivers returns admin driver DTOs.
func (h *AdminHandlers) ListDrivers(c *gin.Context) {
	ctx := c.Request.Context()
	drivers, err := h.svc.ListDrivers(ctx)
	if err != nil {
		log.Printf("admin_http: failed to list drivers: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to list drivers"})
		return
	}
	c.JSON(http.StatusOK, drivers)
}

// ListDriversForMap returns only location fields required by the admin map.
func (h *AdminHandlers) ListDriversForMap(c *gin.Context) {
	ctx := c.Request.Context()
	drivers, err := h.svc.ListActiveDriversForMap(ctx)
	if err != nil {
		log.Printf("admin_http: failed to list drivers for map: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to list drivers for map"})
		return
	}
	c.JSON(http.StatusOK, drivers)
}

// ListRideRequestsForMap returns active ride requests for the admin map.
func (h *AdminHandlers) ListRideRequestsForMap(c *gin.Context) {
	ctx := c.Request.Context()
	requests, err := h.svc.ListActiveRideRequestsForMap(ctx)
	if err != nil {
		log.Printf("admin_http: failed to list ride requests for map: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to list ride requests for map"})
		return
	}
	c.JSON(http.StatusOK, requests)
}

type addBalanceRequest struct {
	Amount int64  `json:"amount"` // in smallest currency units (e.g. so'm)
	Note   string `json:"note"`
	// RequestID is an optional client idempotency key (alternative to the Idempotency-Key header).
	RequestID string `json:"request_id"`
}

// maxIdempotencyKeyLen bounds the client-supplied key stored as driver_ledger.reference_id.
const maxIdempotencyKeyLen = 128

// adminAudit logs a money/verification action performed through the admin API. The API is protected by a
// single shared token, so the remote IP is the only actor attribution available.
func adminAudit(c *gin.Context, action string, driverID int64, format string, args ...interface{}) {
	log.Printf("admin_audit: action=%s driver_id=%d remote_ip=%s "+format, append([]interface{}{action, driverID, c.ClientIP()}, args...)...)
}

type adjustBalanceRequest struct {
	Amount  int64  `json:"amount"`   // signed delta; positive = credit, negative = debit
	Reason  string `json:"reason"`   // human-readable reason; stored in audit log
	AdminID int64  `json:"admin_id"` // admin user id for audit metadata
}

type deductBalanceRequest struct {
	Amount int64  `form:"amount"`               // parsed from form data when not JSON
	Reason string `json:"reason" form:"reason"` // optional, for audit/log
}

// deductBalanceJSON is used to accept amount as either number or string in JSON.
type deductBalanceJSON struct {
	Amount interface{} `json:"amount"`
	Reason string      `json:"reason"`
}

// VerifyDriverRequest is the body for POST /admin/drivers/:id/verify.
type VerifyDriverRequest struct {
	Status string `json:"status"` // "approved" or "rejected"
}

// VerifyDriver sets driver verification_status and notifies the driver via Telegram.
func (h *AdminHandlers) VerifyDriver(c *gin.Context) {
	idStr := c.Param("id")
	driverID, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil || driverID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid driver id"})
		return
	}
	var req VerifyDriverRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid body"})
		return
	}
	if req.Status != "approved" && req.Status != "rejected" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "status must be approved or rejected"})
		return
	}
	ctx := c.Request.Context()
	telegramID, err := h.svc.SetDriverVerification(ctx, driverID, req.Status)
	if err != nil {
		var notPending *services.DriverNotPendingError
		switch {
		case errors.As(err, &notPending):
			adminAudit(c, "verify_driver_conflict", driverID, "status=%s current=%q", req.Status, notPending.CurrentStatus)
			c.JSON(http.StatusConflict, gin.H{"error": "driver verification is not pending", "verification_status": notPending.CurrentStatus})
		case errors.Is(err, sql.ErrNoRows):
			c.JSON(http.StatusNotFound, gin.H{"error": "driver not found"})
		default:
			log.Printf("admin_verify_driver: driver_id=%d status=%s err=%v", driverID, req.Status, err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to update verification"})
		}
		return
	}
	adminAudit(c, "verify_driver", driverID, "status=%s", req.Status)
	// Approval message is sent by RunDriverApprovalNotifier (single sender); rejection is notified here.
	if req.Status == "rejected" && h.driverBot != nil && telegramID != 0 {
		if _, err := h.driverBot.Send(tgbotapi.NewMessage(telegramID, "❌ Ҳужжатларингиз тасдиқланмади.\nИлтимос, аниқроқ расм юборинг.")); err != nil {
			log.Printf("admin_verify_driver: notify rejected driver_id=%d err=%v", driverID, err)
		}
	}
	c.Status(http.StatusNoContent)
}

// ListDriverLedger returns append-only driver_ledger rows for audit (promo vs cash).
func (h *AdminHandlers) ListDriverLedger(c *gin.Context) {
	idStr := c.Param("id")
	driverID, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil || driverID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid driver id"})
		return
	}
	limit := 500
	if s := c.Query("limit"); s != "" {
		if n, err := strconv.Atoi(s); err == nil && n > 0 {
			limit = n
		}
	}
	rows, err := h.svc.ListDriverLedger(c.Request.Context(), driverID, limit)
	if err != nil {
		log.Printf("admin_ledger: driver_id=%d err=%v", driverID, err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to list ledger"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"driver_id": driverID, "entries": rows})
}

// AddBalance performs a manual cash-wallet top-up (not promo credit); see README accounting model.
func (h *AdminHandlers) AddBalance(c *gin.Context) {
	idStr := c.Param("id")
	driverID, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil || driverID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid driver id"})
		return
	}
	var req addBalanceRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid body"})
		return
	}
	if req.Amount <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "amount must be > 0"})
		return
	}
	key := strings.TrimSpace(c.GetHeader("Idempotency-Key"))
	if key == "" {
		key = strings.TrimSpace(req.RequestID)
	}
	if len(key) > maxIdempotencyKeyLen {
		c.JSON(http.StatusBadRequest, gin.H{"error": "idempotency key too long"})
		return
	}
	if err := h.svc.AddDriverBalanceIdempotent(c.Request.Context(), driverID, req.Amount, req.Note, key); err != nil {
		if errors.Is(err, services.ErrDuplicateTopUp) {
			// Replay of an already-applied top-up: answer exactly like the original success.
			adminAudit(c, "add_balance_duplicate", driverID, "amount=%d idempotency_key=%q", req.Amount, key)
			c.Status(http.StatusNoContent)
			return
		}
		if errors.Is(err, sql.ErrNoRows) {
			c.JSON(http.StatusNotFound, gin.H{"error": "driver not found"})
			return
		}
		log.Printf("admin_add_balance: driver_id=%d amount=%d err=%v", driverID, req.Amount, err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to add balance"})
		return
	}
	adminAudit(c, "add_balance", driverID, "amount=%d idempotency_key=%q note=%q", req.Amount, key, req.Note)
	c.Status(http.StatusNoContent)
}

// AdjustBalance applies a signed manual balance delta (credit or debit) and records an audit ledger entry.
// Body: { "amount": <int>, "reason": "...", "admin_id": <int> }.
func (h *AdminHandlers) AdjustBalance(c *gin.Context) {
	idStr := c.Param("id")
	driverID, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil || driverID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid driver id"})
		return
	}
	var req adjustBalanceRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid body"})
		return
	}
	if req.Amount == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "amount must be non-zero"})
		return
	}
	if req.AdminID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "admin_id must be > 0"})
		return
	}
	promo, cash, total, isActive, err := h.svc.AdjustDriverBalance(c.Request.Context(), driverID, req.Amount, req.Reason, req.AdminID)
	if err != nil {
		// Business-rule / not-found mapping.
		if errors.Is(err, sql.ErrNoRows) {
			c.JSON(http.StatusNotFound, gin.H{"error": "driver not found"})
			return
		}
		var inErr *services.AdminInputError
		if errors.As(err, &inErr) {
			c.JSON(http.StatusBadRequest, gin.H{"error": inErr.Msg})
			return
		}
		log.Printf("admin_adjust_balance: driver_id=%d amount=%d err=%v", driverID, req.Amount, err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to adjust balance"})
		return
	}
	adminAudit(c, "adjust_balance", driverID, "delta=%d admin_id=%d reason=%q", req.Amount, req.AdminID, req.Reason)
	c.JSON(http.StatusOK, gin.H{
		"success":           true,
		"driver_id":         driverID,
		"delta":             req.Amount,
		"promo_balance":     promo,
		"cash_balance":      cash,
		"balance":           total,
		"is_active":         isActive,
		"ledger_entry_type": "MANUAL_ADJUSTMENT",
		"reason":            req.Reason,
		"admin_id":          req.AdminID,
	})
}

// DeductBalance deducts a positive amount from the driver's cash balance only (promo remains unchanged).
// Body: { "amount": <int>, "reason": "..." }.
func (h *AdminHandlers) DeductBalance(c *gin.Context) {
	idStr := c.Param("id")
	driverID, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil || driverID <= 0 {
		log.Printf("admin_deduct_balance: invalid driver id %q err=%v", idStr, err)
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid driver id"})
		return
	}
	var (
		req deductBalanceRequest
	)

	ct := c.GetHeader("Content-Type")
	if strings.HasPrefix(ct, "application/json") {
		var j deductBalanceJSON
		if err := c.ShouldBindJSON(&j); err != nil {
			log.Printf("admin_deduct_balance: invalid JSON body driver_id=%d err=%v", driverID, err)
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid body"})
			return
		}
		switch v := j.Amount.(type) {
		case float64:
			req.Amount = int64(v)
		case string:
			v = strings.TrimSpace(v)
			if v == "" {
				log.Printf("admin_deduct_balance: missing amount in JSON driver_id=%d", driverID)
				c.JSON(http.StatusBadRequest, gin.H{"error": "amount must be greater than zero"})
				return
			}
			amt, perr := strconv.ParseInt(v, 10, 64)
			if perr != nil {
				log.Printf("admin_deduct_balance: parse amount failed driver_id=%d raw=%q err=%v", driverID, v, perr)
				c.JSON(http.StatusBadRequest, gin.H{"error": "amount must be a valid integer"})
				return
			}
			req.Amount = amt
		case nil:
			log.Printf("admin_deduct_balance: missing amount in JSON driver_id=%d", driverID)
			c.JSON(http.StatusBadRequest, gin.H{"error": "amount must be greater than zero"})
			return
		default:
			log.Printf("admin_deduct_balance: unsupported amount type driver_id=%d type=%T", driverID, v)
			c.JSON(http.StatusBadRequest, gin.H{"error": "amount must be a valid integer"})
			return
		}
		req.Reason = j.Reason
	} else {
		if err := c.ShouldBind(&req); err != nil {
			log.Printf("admin_deduct_balance: invalid non-JSON body driver_id=%d err=%v", driverID, err)
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid body"})
			return
		}
	}

	req.Reason = strings.TrimSpace(req.Reason)
	if req.Amount <= 0 {
		log.Printf("admin_deduct_balance: non-positive amount driver_id=%d amount=%d reason=%q", driverID, req.Amount, req.Reason)
		c.JSON(http.StatusBadRequest, gin.H{"error": "amount must be greater than zero"})
		return
	}
	if req.Reason == "" {
		log.Printf("admin_deduct_balance: empty reason driver_id=%d amount=%d", driverID, req.Amount)
		c.JSON(http.StatusBadRequest, gin.H{"error": "reason must not be empty"})
		return
	}

	ctx := c.Request.Context()
	promo, cash, total, isActive, deducted, wasCapped, err := h.svc.DeductDriverCashBalance(ctx, driverID, req.Amount, req.Reason)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			log.Printf("admin_deduct_balance: driver not found driver_id=%d amount=%d reason=%q", driverID, req.Amount, req.Reason)
			c.JSON(http.StatusNotFound, gin.H{"error": "driver not found"})
			return
		}
		log.Printf("admin_deduct_balance: service error driver_id=%d amount=%d reason=%q err=%v", driverID, req.Amount, req.Reason, err)
		var inErr *services.AdminInputError
		if errors.As(err, &inErr) {
			c.JSON(http.StatusBadRequest, gin.H{"error": inErr.Msg})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to deduct balance"})
		return
	}
	adminAudit(c, "deduct_balance", driverID, "requested=%d deducted=%d reason=%q", req.Amount, deducted, req.Reason)

	// Notify driver via Telegram after successful deduction (best-effort; does not affect response).
	if h.driverBot != nil && deducted > 0 && h.db != nil {
		var telegramID int64
		if err := h.db.QueryRowContext(ctx, `SELECT u.telegram_id FROM users u JOIN drivers d ON d.user_id = u.id WHERE d.user_id = ?1`, driverID).Scan(&telegramID); err != nil {
			log.Printf("admin_deduct_balance: driver telegram lookup failed driver_id=%d err=%v", driverID, err)
		} else if telegramID != 0 {
			text := fmt.Sprintf("Балансингиздан %s сўм ечилди.\nСабаб: %s.\n\nЖорий нақд баланс: %s сўм.", utils.FormatSoM(deducted), req.Reason, utils.FormatSoM(cash))
			msg := tgbotapi.NewMessage(telegramID, text)
			if _, err := h.driverBot.Send(msg); err != nil {
				log.Printf("admin_deduct_balance: telegram notify failed driver_id=%d telegram_id=%d err=%v", driverID, telegramID, err)
			}
		}
	}
	c.JSON(http.StatusOK, gin.H{
		"success":           true,
		"driver_id":         driverID,
		"requested_amount":  req.Amount,
		"deducted_amount":   deducted,
		"promo_balance":     promo,
		"cash_balance":      cash,
		"balance":           total,
		"is_active":         isActive,
		"ledger_entry_type": "MANUAL_DEDUCTION",
		"reason":            req.Reason,
		"was_capped":        wasCapped,
	})
}

// ListPayments returns payment history, optionally filtered by driver_id query param.
func (h *AdminHandlers) ListPayments(c *gin.Context) {
	var driverIDPtr *int64
	if s := c.Query("driver_id"); s != "" {
		if id, err := strconv.ParseInt(s, 10, 64); err == nil && id > 0 {
			driverIDPtr = &id
		}
	}
	payments, err := h.svc.ListPayments(c.Request.Context(), driverIDPtr)
	if err != nil {
		log.Printf("admin_http: failed to list payments: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to list payments"})
		return
	}
	c.JSON(http.StatusOK, payments)
}

// Dashboard returns aggregated admin dashboard statistics.
func (h *AdminHandlers) Dashboard(c *gin.Context) {
	summary, err := h.svc.GetDashboard(c.Request.Context())
	if err != nil {
		log.Printf("admin_http: failed to load dashboard: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to load dashboard"})
		return
	}
	c.JSON(http.StatusOK, summary)
}

// ListStaleTrips lists live trips with no status change or GPS point for
// ?minutes= (default 120). Nothing ends these on its own: a STARTED trip may
// only become FINISHED, and only the driver can press finish.
func (h *AdminHandlers) ListStaleTrips(c *gin.Context) {
	minutes, _ := strconv.Atoi(c.DefaultQuery("minutes", "120"))
	if minutes <= 0 {
		minutes = 120
	}
	trips, err := repositories.NewTripRepo(h.db).ListStaleActiveTrips(c.Request.Context(), minutes)
	if err != nil {
		log.Printf("admin stale trips: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to list trips"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"trips": trips, "older_than_minutes": minutes})
}

// ForceFinishTrip finishes a STARTED trip for its driver; fare and commission
// are settled from the distance recorded so far (normal finish path).
func (h *AdminHandlers) ForceFinishTrip(c *gin.Context) {
	tripID := strings.TrimSpace(c.Param("id"))
	res, err := h.tripSvc.AdminForceFinish(c.Request.Context(), tripID)
	if err != nil {
		writeAdminTripError(c, err)
		return
	}
	adminAudit(c, "trip_force_finish", 0, "trip_id=%s result=%s", tripID, res.Result)
	c.JSON(http.StatusOK, gin.H{"ok": true, "trip_id": tripID, "status": res.Status, "result": res.Result})
}

type adminCancelTripBody struct {
	Reason string `json:"reason"`
}

// ForceCancelTrip cancels a WAITING/ARRIVED/STARTED trip with no fare.
// Body: { "reason": "..." } (required: it is stored on the trip and audited).
func (h *AdminHandlers) ForceCancelTrip(c *gin.Context) {
	tripID := strings.TrimSpace(c.Param("id"))
	var body adminCancelTripBody
	_ = c.ShouldBindJSON(&body)
	body.Reason = strings.TrimSpace(body.Reason)
	if body.Reason == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "reason is required"})
		return
	}
	if len(body.Reason) > 500 {
		body.Reason = strings.ToValidUTF8(body.Reason[:500], "") // the cut can split a Cyrillic letter
	}
	res, err := h.tripSvc.AdminCancel(c.Request.Context(), tripID, "admin: "+body.Reason)
	if err != nil {
		writeAdminTripError(c, err)
		return
	}
	adminAudit(c, "trip_force_cancel", 0, "trip_id=%s result=%s reason=%q", tripID, res.Result, body.Reason)
	c.JSON(http.StatusOK, gin.H{"ok": true, "trip_id": tripID, "status": res.Status, "result": res.Result})
}

func writeAdminTripError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, domain.ErrTripNotFound):
		c.JSON(http.StatusNotFound, gin.H{"error": "trip not found"})
	case errors.Is(err, domain.ErrInvalidTransition), errors.Is(err, domain.ErrAlreadyFinished), errors.Is(err, domain.ErrAlreadyCancelled):
		c.JSON(http.StatusConflict, gin.H{"error": "trip is not in a state that allows this action"})
	default:
		log.Printf("admin trip action: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "trip action failed"})
	}
}
