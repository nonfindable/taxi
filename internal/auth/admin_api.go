package auth

import (
	"crypto/subtle"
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
// or a valid dashboard session token from POST /admin/auth/login (see admin_session.go).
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

// AdminLoginHandler is POST /admin/auth/login: { "password": "..." } →
// { "access_token", "token_type": "Bearer", "expires_in" }. Failures share the
// per-IP AdminAuthFailureLimiter budget with bad tokens, so the password cannot
// be brute-forced faster than the token.
func AdminLoginHandler() gin.HandlerFunc {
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
			Password string `json:"password"`
		}
		_ = c.ShouldBindJSON(&body)
		if !CheckAdminDashboardPassword(body.Password) {
			AdminAuthFailureLimiter.Allow(ip)
			log.Printf("admin_audit: action=dashboard_login_failed remote_ip=%s", ip)
			c.JSON(http.StatusUnauthorized, gin.H{"error": "incorrect password"})
			return
		}
		now := time.Now()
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
