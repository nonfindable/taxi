package auth

import (
	"crypto/subtle"
	"errors"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
)

// MinAdminAPITokenLen is the minimum ADMIN_API_TOKEN length. A shorter token is
// guessable enough that the admin API must not be mounted with it.
const MinAdminAPITokenLen = 32

// EffectiveAdminAPIToken returns the token to mount the admin API with, or ""
// (admin API disabled) when the configured token is missing or too short. A
// short token is logged loudly rather than crashing startup, so the rest of the
// service keeps running.
func EffectiveAdminAPIToken(configured string) string {
	t := strings.TrimSpace(configured)
	if t == "" {
		return ""
	}
	if len(t) < MinAdminAPITokenLen {
		log.Printf("SECURITY ERROR: ADMIN_API_TOKEN is %d chars; at least %d are required. Admin HTTP API is DISABLED until a longer token is configured.", len(t), MinAdminAPITokenLen)
		return ""
	}
	return t
}

// RequireAdminAPIToken requires Authorization: Bearer <token> matching the configured ADMIN_API_TOKEN,
// or a valid dashboard session token from POST /admin/auth/verify-code (see admin_session.go).
// Callers must not register admin routes when token is empty. Failed attempts
// are rate limited per client IP (AdminAuthFailureLimiter): once an IP exceeds
// the failure budget it gets 429 without the token being compared at all.
func RequireAdminAPIToken(expectedToken string) gin.HandlerFunc {
	expectedToken = strings.TrimSpace(expectedToken)
	return func(c *gin.Context) {
		if expectedToken == "" {
			c.AbortWithStatus(http.StatusNotFound)
			return
		}
		ip := c.ClientIP()
		if blocked, retry := AdminAuthFailureLimiter.Blocked(ip); blocked {
			AbortRateLimited(c, retry, gin.H{"error": "too many failed admin authentication attempts"})
			return
		}
		raw := strings.TrimSpace(c.GetHeader("Authorization"))
		const prefix = "Bearer "
		if !strings.HasPrefix(raw, prefix) {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "admin authentication required"})
			return
		}
		got := strings.TrimSpace(strings.TrimPrefix(raw, prefix))
		if !secureStringEqual(got, expectedToken) && !VerifyAdminSession(got, time.Now()) {
			AdminAuthFailureLimiter.Allow(ip) // record the failure
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "admin authentication required"})
			return
		}
		c.Next()
	}
}

func secureStringEqual(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// AdminRequestCodeHandler is POST /admin/auth/request-code: sends a one-time
// login code to the admin's Telegram via the admin bot. Body ignored.
func AdminRequestCodeHandler() gin.HandlerFunc {
	return func(c *gin.Context) {
		ip := c.ClientIP()
		if blocked, retry := AdminAuthFailureLimiter.Blocked(ip); blocked {
			AbortRateLimited(c, retry, gin.H{"error": "too many failed admin authentication attempts"})
			return
		}
		if ok, retry := LoginRequestCodeIPLimiter.Allow("admin:" + ip); !ok {
			AbortRateLimited(c, retry, gin.H{"error": "too many code requests"})
			return
		}
		err := RequestAdminLoginCode(c.Request.Context(), ip, time.Now())
		var cooldown *AdminCodeCooldownError
		switch {
		case err == nil:
			log.Printf("admin_audit: action=dashboard_code_sent remote_ip=%s", ip)
			c.JSON(http.StatusOK, gin.H{"ok": true, "expires_in": int(AdminLoginCodeTTL.Seconds())})
		case errors.Is(err, ErrAdminLoginDisabled):
			c.JSON(http.StatusNotFound, gin.H{"error": "admin dashboard login is not configured (ADMIN_BOT_TOKEN and ADMIN_ID)"})
		case errors.As(err, &cooldown):
			AbortRateLimited(c, cooldown.RetryAfter, gin.H{"error": "too many login codes requested; wait before requesting another"})
		default:
			log.Printf("admin_auth: send login code: %v", err)
			c.JSON(http.StatusBadGateway, gin.H{"error": "could not send the code via the admin bot; has the admin started the bot?"})
		}
	}
}

// AdminVerifyCodeHandler is POST /admin/auth/verify-code: { "code": "123456" } →
// { "access_token", "token_type": "Bearer", "expires_in" }. Wrong codes count
// against the per-IP AdminAuthFailureLimiter and the code's own attempt cap.
func AdminVerifyCodeHandler() gin.HandlerFunc {
	return func(c *gin.Context) {
		if !AdminSessionsEnabled() {
			c.JSON(http.StatusNotFound, gin.H{"error": "admin dashboard login is not configured"})
			return
		}
		ip := c.ClientIP()
		if blocked, retry := AdminAuthFailureLimiter.Blocked(ip); blocked {
			AbortRateLimited(c, retry, gin.H{"error": "too many failed admin authentication attempts"})
			return
		}
		var body struct {
			Code string `json:"code"`
		}
		_ = c.ShouldBindJSON(&body)
		now := time.Now()
		if !VerifyAdminLoginCode(ip, body.Code, now) {
			AdminAuthFailureLimiter.Allow(ip)
			log.Printf("admin_audit: action=dashboard_login_failed remote_ip=%s", ip)
			c.JSON(http.StatusUnauthorized, gin.H{"error": "invalid or expired code"})
			return
		}
		token, exp, ok := IssueAdminSession(now)
		if !ok {
			c.JSON(http.StatusNotFound, gin.H{"error": "admin dashboard login is not configured"})
			return
		}
		log.Printf("admin_audit: action=dashboard_login remote_ip=%s", ip)
		c.JSON(http.StatusOK, gin.H{
			"access_token": token,
			"token_type":   "Bearer",
			"expires_in":   int(exp.Sub(now).Seconds()),
		})
	}
}
