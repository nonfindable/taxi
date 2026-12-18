package auth

import (
	"crypto/subtle"
	"log"
	"net/http"
	"strings"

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

// RequireAdminAPIToken requires Authorization: Bearer <token> matching the configured ADMIN_API_TOKEN.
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
		if !secureStringEqual(got, expectedToken) {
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
