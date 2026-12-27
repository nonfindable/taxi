package auth

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"math/big"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Admin dashboard sessions, unlocked by a one-time code sent to the admin's
// Telegram through the admin bot.
//
// Flow: POST /admin/auth/request-code sends a 6-digit code to ADMIN_ID via the
// admin bot; POST /admin/auth/verify-code { "code" } trades it for a 12h signed
// session token, which RequireAdminAPIToken accepts next to the static
// ADMIN_API_TOKEN (kept for scripts and server-to-server use). No password
// exists anywhere: nothing to leak into a bundle, a repo or a chat.
//
// Brute force: one live code at a time, valid AdminLoginCodeTTL, burned after
// AdminLoginCodeMaxAttempts wrong guesses from any IP (so 5 tries per 10^6
// codes), single-use, plus the per-IP AdminAuthFailureLimiter. Sends are
// spaced by AdminLoginCodeCooldown so the endpoint cannot spam the admin.
//
// Sessions are stateless: "as1.<expiry unix>.<base64url HMAC>", keyed from
// ADMIN_API_TOKEN, so rotating that token revokes every session. State lives in
// process memory, which is right for this single-instance service (render.yaml);
// a restart only invalidates an unused code.

// AdminSessionTTL is how long a dashboard login lasts.
const AdminSessionTTL = 12 * time.Hour

const (
	AdminLoginCodeTTL         = 5 * time.Minute
	AdminLoginCodeMaxAttempts = 5
	AdminLoginCodeCooldown    = 30 * time.Second
)

const adminSessionPrefix = "as1."

// AdminCodeSender delivers the login message to the admin (the admin bot).
type AdminCodeSender func(ctx context.Context, text string) error

// ErrAdminLoginDisabled: admin API not mounted or no admin bot / ADMIN_ID.
var ErrAdminLoginDisabled = errors.New("admin dashboard login is not configured")

// AdminCodeCooldownError: a code was sent too recently.
type AdminCodeCooldownError struct{ RetryAfter time.Duration }

func (e *AdminCodeCooldownError) Error() string { return "admin login code sent too recently" }

var adminSessions struct {
	mu       sync.Mutex
	key      []byte // nil → admin API not mounted
	sender   AdminCodeSender
	codeHash []byte // sha256 of the live code, nil when none
	codeExp  time.Time
	attempts int
	lastSent time.Time
}

// ConfigureAdminSessions sets the session signing key from the admin API token.
// Empty token (admin API disabled) disables dashboard login.
func ConfigureAdminSessions(adminToken string) {
	adminToken = strings.TrimSpace(adminToken)
	adminSessions.mu.Lock()
	defer adminSessions.mu.Unlock()
	adminSessions.key = nil
	adminSessions.codeHash = nil
	if adminToken == "" {
		return
	}
	m := hmac.New(sha256.New, []byte(adminToken))
	m.Write([]byte("admin-session-v2"))
	adminSessions.key = m.Sum(nil)
}

// ConfigureAdminCodeSender sets how login codes reach the admin (nil disables login).
func ConfigureAdminCodeSender(sender AdminCodeSender) {
	adminSessions.mu.Lock()
	defer adminSessions.mu.Unlock()
	adminSessions.sender = sender
}

// AdminSessionsEnabled reports whether dashboard login is fully configured.
func AdminSessionsEnabled() bool {
	adminSessions.mu.Lock()
	defer adminSessions.mu.Unlock()
	return adminSessions.key != nil && adminSessions.sender != nil
}

// RequestAdminLoginCode generates a fresh code, replacing any live one, and
// sends it to the admin. requesterIP is included so an unexpected code tells
// the admin someone is trying to get in.
func RequestAdminLoginCode(ctx context.Context, requesterIP string, now time.Time) error {
	adminSessions.mu.Lock()
	if adminSessions.key == nil || adminSessions.sender == nil {
		adminSessions.mu.Unlock()
		return ErrAdminLoginDisabled
	}
	if wait := AdminLoginCodeCooldown - now.Sub(adminSessions.lastSent); wait > 0 {
		adminSessions.mu.Unlock()
		return &AdminCodeCooldownError{RetryAfter: wait}
	}
	n, err := rand.Int(rand.Reader, big.NewInt(1000000))
	if err != nil {
		adminSessions.mu.Unlock()
		return err
	}
	code := fmt.Sprintf("%06d", n.Int64())
	h := sha256.Sum256([]byte(code))
	adminSessions.codeHash = h[:]
	adminSessions.codeExp = now.Add(AdminLoginCodeTTL)
	adminSessions.attempts = 0
	adminSessions.lastSent = now
	sender := adminSessions.sender
	adminSessions.mu.Unlock()

	text := fmt.Sprintf("🔐 YettiQanot admin panel\n\nKirish kodi: %s\n\nKod %d daqiqa amal qiladi. So‘rov IP: %s\n\nAgar siz so‘ramagan bo‘lsangiz, kodni hech kimga bermang.",
		code, int(AdminLoginCodeTTL/time.Minute), requesterIP)
	if err := sender(ctx, text); err != nil {
		// Undelivered code: drop it and allow an immediate retry.
		adminSessions.mu.Lock()
		if hmac.Equal(adminSessions.codeHash, h[:]) {
			adminSessions.codeHash = nil
			adminSessions.lastSent = time.Time{}
		}
		adminSessions.mu.Unlock()
		return err
	}
	return nil
}

// VerifyAdminLoginCode checks code against the live one. A correct code is
// consumed; too many wrong guesses burn it.
func VerifyAdminLoginCode(code string, now time.Time) bool {
	code = strings.TrimSpace(code)
	adminSessions.mu.Lock()
	defer adminSessions.mu.Unlock()
	if adminSessions.codeHash == nil || !now.Before(adminSessions.codeExp) {
		adminSessions.codeHash = nil
		return false
	}
	adminSessions.attempts++
	h := sha256.Sum256([]byte(code))
	if len(code) == 6 && hmac.Equal(h[:], adminSessions.codeHash) {
		adminSessions.codeHash = nil // single use
		return true
	}
	if adminSessions.attempts >= AdminLoginCodeMaxAttempts {
		adminSessions.codeHash = nil
	}
	return false
}

// IssueAdminSession returns a session token valid until now+AdminSessionTTL.
func IssueAdminSession(now time.Time) (token string, expiresAt time.Time, ok bool) {
	adminSessions.mu.Lock()
	key := adminSessions.key
	adminSessions.mu.Unlock()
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
	adminSessions.mu.Lock()
	key := adminSessions.key
	adminSessions.mu.Unlock()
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
