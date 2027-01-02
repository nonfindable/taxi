package auth

import (
	"database/sql"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"taxi-mvp/internal/domain"
)

// HeaderInitData is the typical header name for Telegram Mini App init data.
const HeaderInitData = "X-Telegram-Init-Data"

// HeaderDriverID is an optional header for Mini App / local-dev requests: internal driver user_id (users.id).
// Used only when ENABLE_DRIVER_ID_HEADER is explicitly enabled (default false).
const HeaderDriverID = "X-Driver-Id"

// RequireMiniAppAuth returns Gin middleware that verifies Telegram initData, resolves the user, and sets context.
// botToken is the token of the bot that opened the Mini App (driver or rider bot).
// If verification or user resolution fails, responds with 401 and aborts.
func RequireMiniAppAuth(db *sql.DB, botToken string) gin.HandlerFunc {
	return requireMiniAppAuth(db, botToken, "")
}

// requireMiniAppAuth is RequireMiniAppAuth with an optional fixed role; empty
// fixedRole takes the role from users.role.
func requireMiniAppAuth(db *sql.DB, botToken, fixedRole string) gin.HandlerFunc {
	return func(c *gin.Context) {
		initData := c.GetHeader(HeaderInitData)
		if initData == "" {
			initData = c.Query("init_data")
		}
		if initData == "" {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "missing init data"})
			return
		}
		telegramUserID, err := VerifyMiniAppInitData(botToken, initData)
		if err != nil {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "invalid init data"})
			return
		}
		userID, role, err := ResolveUserFromTelegramID(c.Request.Context(), db, telegramUserID)
		if err != nil {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "user not found"})
			return
		}
		if fixedRole != "" {
			role = fixedRole
		}
		c.Request = c.Request.WithContext(WithUser(c.Request.Context(), &User{
			UserID:         userID,
			TelegramUserID: telegramUserID,
			Role:           role,
		}))
		c.Next()
	}
}

// RequireDriverAuth sets the driver in the request context using either:
//  1. Already-set user (e.g. by TryDriverIDHeader from X-Driver-Id when ENABLE_DRIVER_ID_HEADER): continue.
//  2. Telegram initData: reads X-Telegram-Init-Data (or init_data query), validates with driver bot token,
//     maps Telegram user id to internal user_id and role, then sets that user in context.
//
// X-Driver-Id is handled only in TryDriverIDHeader (run before this middleware on driver routes).
func RequireDriverAuth(db *sql.DB, driverBotToken string, enableDriverIDHeader bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		if u := UserFromContext(c.Request.Context()); u != nil && u.Role == domain.RoleDriver {
			c.Next()
			return
		}
		initData := c.GetHeader(HeaderInitData)
		if initData == "" {
			initData = c.Query("init_data")
		}
		if initData != "" {
			telegramUserID, err := VerifyMiniAppInitData(driverBotToken, initData)
			if err == nil {
				userID, _, err := ResolveUserFromTelegramID(c.Request.Context(), db, telegramUserID)
				if err == nil {
					// Same gate as the Bearer and X-Driver-Id paths: only an approved
					// driver may use driver routes. initData proves the Telegram account,
					// not that it is a driver — a pending, rejected or rider-only account
					// could otherwise go online, post locations and open the dispatch socket.
					var ver sql.NullString
					verr := db.QueryRowContext(c.Request.Context(), `SELECT verification_status FROM drivers WHERE user_id = ?1`, userID).Scan(&ver)
					if verr != nil || !strings.EqualFold(strings.TrimSpace(ver.String), "approved") {
						c.AbortWithStatusJSON(http.StatusForbidden, gin.H{
							"ok":      false,
							"code":    "DRIVER_NOT_APPROVED",
							"error":   "driver not approved",
							"message": "driver registration pending approval",
						})
						return
					}
					c.Request = c.Request.WithContext(WithUser(c.Request.Context(), &User{
						UserID:         userID,
						TelegramUserID: telegramUserID,
						// An approved drivers row makes this a driver even when users.role
						// was last flipped by the rider bot (one users row per person).
						Role: domain.RoleDriver,
					}))
					c.Next()
					return
				}
			}
		}
		if enableDriverIDHeader {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "missing authentication (X-Telegram-Init-Data or X-Driver-Id with approved driver)"})
			return
		}
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "missing or invalid Telegram init data"})
	}
}

// RequireRiderAuth uses the rider bot token for verification (e.g. rider Mini App or rider client).
// The caller always acts as a rider: one person has one users row, and an approved
// driver's row says role='driver', which must not stop them using their own rides
// as a passenger. Handlers still check that the trip belongs to this user.
func RequireRiderAuth(db *sql.DB, riderBotToken string) gin.HandlerFunc {
	return requireMiniAppAuth(db, riderBotToken, domain.RoleRider)
}

// RequireMiniAppAuthDriverOrRider verifies initData against the driver bot token first, then the rider bot token.
// Use for shared endpoints (e.g. legal) where the Mini App may be opened from either bot.
func RequireMiniAppAuthDriverOrRider(db *sql.DB, driverBotToken, riderBotToken string) gin.HandlerFunc {
	return func(c *gin.Context) {
		if u := UserFromContext(c.Request.Context()); u != nil {
			c.Next()
			return
		}
		initData := c.GetHeader(HeaderInitData)
		if initData == "" {
			initData = c.Query("init_data")
		}
		if initData == "" {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "missing init data"})
			return
		}
		try := func(token string) bool {
			telegramUserID, err := VerifyMiniAppInitData(token, initData)
			if err != nil {
				return false
			}
			userID, role, err := ResolveUserFromTelegramID(c.Request.Context(), db, telegramUserID)
			if err != nil {
				return false
			}
			c.Request = c.Request.WithContext(WithUser(c.Request.Context(), &User{
				UserID:         userID,
				TelegramUserID: telegramUserID,
				Role:           role,
			}))
			return true
		}
		if try(driverBotToken) || try(riderBotToken) {
			c.Next()
			return
		}
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "invalid init data"})
	}
}
