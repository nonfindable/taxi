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
	"slices"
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
// Abuse: each requesting IP has its own code, and only that IP can redeem it or
// use up its guesses, so a stranger cannot invalidate the admin's code. A code is
// valid AdminLoginCodeTTL, single-use, and burned after AdminLoginCodeMaxAttempts
// wrong guesses. Sends are limited per IP (AdminLoginCodeCooldown,
// AdminLoginCodeMaxPerIPHour) and across all IPs (AdminLoginCodeMaxPerHour), which
// bounds both spam to the admin and total guesses (10 codes x 5 tries an hour
// against 10^6 codes). IPs that logged in within AdminTrustedIPTTL are exempt from
// the shared limit, so strangers using it up do not lock the admin out.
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

	AdminLoginCodeMaxPerIPHour = 5
	AdminLoginCodeMaxPerHour   = 10
	AdminTrustedIPTTL          = 30 * 24 * time.Hour
)

const adminSessionPrefix = "as1."

// AdminCodeSender delivers the login message to the admin (the admin bot).
type AdminCodeSender func(ctx context.Context, text string) error

// ErrAdminLoginDisabled: admin API not mounted or no admin bot / ADMIN_ID.
var ErrAdminLoginDisabled = errors.New("admin dashboard login is not configured")

// AdminCodeCooldownError: a code was sent too recently.
type AdminCodeCooldownError struct{ RetryAfter time.Duration }

func (e *AdminCodeCooldownError) Error() string { return "admin login code sent too recently" }

// adminLoginCode is the live code of one requesting IP.
type adminLoginCode struct {
	hash     [sha256.Size]byte
	exp      time.Time
	attempts int
}

type adminCodeSend struct {
	ip      string
	at      time.Time
	trusted bool // not counted against AdminLoginCodeMaxPerHour
}

var adminSessions struct {
	mu      sync.Mutex
	key     []byte // nil → admin API not mounted
	sender  AdminCodeSender
	codes   map[string]*adminLoginCode // by requesting IP
	sends   []adminCodeSend            // last hour, oldest first
	trusted map[string]time.Time       // IP → last successful login
}

// ConfigureAdminSessions sets the session signing key from the admin API token.
// Empty token (admin API disabled) disables dashboard login.
func ConfigureAdminSessions(adminToken string) {
	adminToken = strings.TrimSpace(adminToken)
	adminSessions.mu.Lock()
	defer adminSessions.mu.Unlock()
	adminSessions.key = nil
	adminSessions.codes = make(map[string]*adminLoginCode)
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

// adminCodeWaitLocked drops expired state and returns how long ip must wait before
// another code may be sent (0 = now), and whether ip is trusted. Caller holds mu.
func adminCodeWaitLocked(ip string, now time.Time) (wait time.Duration, trusted bool) {
	for k, c := range adminSessions.codes {
		if !now.Before(c.exp) {
			delete(adminSessions.codes, k)
		}
	}
	for k, at := range adminSessions.trusted {
		if now.Sub(at) >= AdminTrustedIPTTL {
			delete(adminSessions.trusted, k)
		}
	}
	for len(adminSessions.sends) > 0 && now.Sub(adminSessions.sends[0].at) >= time.Hour {
		adminSessions.sends = adminSessions.sends[1:]
	}
	_, trusted = adminSessions.trusted[ip]

	var fromIP, shared []time.Time
	for _, snd := range adminSessions.sends {
		if snd.ip == ip {
			fromIP = append(fromIP, snd.at)
		}
		if !snd.trusted {
			shared = append(shared, snd.at)
		}
	}
	if n := len(fromIP); n > 0 {
		wait = max(wait, AdminLoginCodeCooldown-now.Sub(fromIP[n-1]))
	}
	if n := len(fromIP); n >= AdminLoginCodeMaxPerIPHour {
		wait = max(wait, time.Hour-now.Sub(fromIP[n-AdminLoginCodeMaxPerIPHour]))
	}
	if n := len(shared); !trusted && n >= AdminLoginCodeMaxPerHour {
		wait = max(wait, time.Hour-now.Sub(shared[n-AdminLoginCodeMaxPerHour]))
	}
	return wait, trusted
}

// RequestAdminLoginCode generates a fresh code for requesterIP, replacing that
// IP's live one, and sends it to the admin. The IP is included so an unexpected
// code tells the admin someone is trying to get in.
func RequestAdminLoginCode(ctx context.Context, requesterIP string, now time.Time) error {
	adminSessions.mu.Lock()
	if adminSessions.key == nil || adminSessions.sender == nil {
		adminSessions.mu.Unlock()
		return ErrAdminLoginDisabled
	}
	wait, trusted := adminCodeWaitLocked(requesterIP, now)
	if wait > 0 {
		adminSessions.mu.Unlock()
		return &AdminCodeCooldownError{RetryAfter: wait}
	}
	n, err := rand.Int(rand.Reader, big.NewInt(1000000))
	if err != nil {
		adminSessions.mu.Unlock()
		return err
	}
	code := fmt.Sprintf("%06d", n.Int64())
	live := &adminLoginCode{hash: sha256.Sum256([]byte(code)), exp: now.Add(AdminLoginCodeTTL)}
	sent := adminCodeSend{ip: requesterIP, at: now, trusted: trusted}
	adminSessions.codes[requesterIP] = live
	adminSessions.sends = append(adminSessions.sends, sent)
	sender := adminSessions.sender
	adminSessions.mu.Unlock()

	text := fmt.Sprintf("🔐 YettiQanot admin panel\n\nKirish kodi: %s\n\nKod %d daqiqa amal qiladi. So‘rov IP: %s\n\nAgar siz so‘ramagan bo‘lsangiz, kodni hech kimga bermang.",
		code, int(AdminLoginCodeTTL/time.Minute), requesterIP)
	if err := sender(ctx, text); err != nil {
		// Undelivered code: drop it and allow an immediate retry.
		adminSessions.mu.Lock()
		if adminSessions.codes[requesterIP] == live {
			delete(adminSessions.codes, requesterIP)
		}
		if i := slices.Index(adminSessions.sends, sent); i >= 0 {
			adminSessions.sends = slices.Delete(adminSessions.sends, i, i+1)
		}
		adminSessions.mu.Unlock()
		return err
	}
	return nil
}

// VerifyAdminLoginCode checks code against the live one requested from ip. A
// correct code is consumed; too many wrong guesses burn it.
func VerifyAdminLoginCode(ip, code string, now time.Time) bool {
	code = strings.TrimSpace(code)
	adminSessions.mu.Lock()
	defer adminSessions.mu.Unlock()
	live := adminSessions.codes[ip]
	if live == nil {
		return false
	}
	if !now.Before(live.exp) {
		delete(adminSessions.codes, ip)
		return false
	}
	live.attempts++
	h := sha256.Sum256([]byte(code))
	if len(code) == 6 && hmac.Equal(h[:], live.hash[:]) {
		delete(adminSessions.codes, ip) // single use
		if adminSessions.trusted == nil {
			adminSessions.trusted = make(map[string]time.Time)
		}
		adminSessions.trusted[ip] = now
		return true
	}
	if live.attempts >= AdminLoginCodeMaxAttempts {
		delete(adminSessions.codes, ip)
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
