package auth

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"log"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Admin dashboard sessions.
//
// The dashboard used to ship ADMIN_API_TOKEN (and its own password) inside the
// public JS bundle — Vite inlines every VITE_* value — and checked the password
// in the browser. Now the password lives only in the backend environment
// (ADMIN_DASHBOARD_PASSWORD); POST /admin/auth/login exchanges it for a
// short-lived signed session token, which RequireAdminAPIToken accepts next to
// the static token (kept for scripts and server-to-server use).
//
// Stateless: token = "as1.<expiry unix>.<base64url HMAC>". The HMAC key is
// derived from ADMIN_API_TOKEN and the password, so rotating either one revokes
// every outstanding session.

// MinAdminDashboardPasswordLen: shorter passwords leave the login disabled.
const MinAdminDashboardPasswordLen = 12

// AdminSessionTTL is how long a dashboard login lasts.
const AdminSessionTTL = 12 * time.Hour

const adminSessionPrefix = "as1."

var adminSessions struct {
	mu       sync.RWMutex
	key      []byte // nil → dashboard login disabled
	password string
}

// ConfigureAdminSessions enables dashboard login. Empty or short password, or
// empty adminToken (admin API not mounted), disables it.
func ConfigureAdminSessions(adminToken, password string) {
	adminToken = strings.TrimSpace(adminToken)
	password = strings.TrimSpace(password)
	adminSessions.mu.Lock()
	defer adminSessions.mu.Unlock()
	adminSessions.key, adminSessions.password = nil, ""
	if adminToken == "" || password == "" {
		return
	}
	if len(password) < MinAdminDashboardPasswordLen {
		log.Printf("SECURITY ERROR: ADMIN_DASHBOARD_PASSWORD is %d chars; at least %d are required. Admin dashboard login is DISABLED.", len(password), MinAdminDashboardPasswordLen)
		return
	}
	pw := sha256.Sum256([]byte(password))
	m := hmac.New(sha256.New, []byte(adminToken))
	m.Write([]byte("admin-session-v1:"))
	m.Write(pw[:])
	adminSessions.key = m.Sum(nil)
	adminSessions.password = password
}

// AdminSessionsEnabled reports whether dashboard login is configured.
func AdminSessionsEnabled() bool {
	adminSessions.mu.RLock()
	defer adminSessions.mu.RUnlock()
	return adminSessions.key != nil
}

// CheckAdminDashboardPassword compares in constant time.
func CheckAdminDashboardPassword(got string) bool {
	adminSessions.mu.RLock()
	defer adminSessions.mu.RUnlock()
	if adminSessions.key == nil {
		return false
	}
	a := sha256.Sum256([]byte(strings.TrimSpace(got)))
	b := sha256.Sum256([]byte(adminSessions.password))
	return hmac.Equal(a[:], b[:])
}

// IssueAdminSession returns a session token valid until now+AdminSessionTTL.
func IssueAdminSession(now time.Time) (token string, expiresAt time.Time, ok bool) {
	adminSessions.mu.RLock()
	key := adminSessions.key
	adminSessions.mu.RUnlock()
	if key == nil {
		return "", time.Time{}, false
	}
	expiresAt = now.Add(AdminSessionTTL)
	exp := strconv.FormatInt(expiresAt.Unix(), 10)
	return adminSessionPrefix + exp + "." + adminSessionMAC(key, exp), expiresAt, true
}

// VerifyAdminSession reports whether token is a valid, unexpired session.
func VerifyAdminSession(token string, now time.Time) bool {
	if !strings.HasPrefix(token, adminSessionPrefix) {
		return false
	}
	adminSessions.mu.RLock()
	key := adminSessions.key
	adminSessions.mu.RUnlock()
	if key == nil {
		return false
	}
	rest := strings.TrimPrefix(token, adminSessionPrefix)
	dot := strings.IndexByte(rest, '.')
	if dot <= 0 {
		return false
	}
	exp, mac := rest[:dot], rest[dot+1:]
	if !hmac.Equal([]byte(mac), []byte(adminSessionMAC(key, exp))) {
		return false
	}
	expUnix, err := strconv.ParseInt(exp, 10, 64)
	return err == nil && now.Unix() < expUnix
}

func adminSessionMAC(key []byte, exp string) string {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(exp))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}
