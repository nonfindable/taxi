package auth

import (
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
)

// RateLimiter is a small in-process fixed-window limiter keyed by an arbitrary
// string (client IP, phone number, ...). It exists to blunt brute force and
// enumeration on the login endpoints; the service runs as a single instance
// (render.yaml), so process memory is the right scope. A restart resets the
// counters, which is acceptable: the DB-backed per-code attempt lockout and
// per-phone code caps remain the hard limits.
//
// Memory is bounded: expired windows are swept at most once per window, and
// when maxKeys distinct keys are live, room is made by evicting keys that are
// still under their limit (see makeRoomLocked). New keys are never refused for
// lack of space: refusing them let a flood of junk keys (random phone numbers,
// say) lock every real user out of login.
type RateLimiter struct {
	mu        sync.Mutex
	limit     int
	window    time.Duration
	maxKeys   int
	buckets   map[string]*rateWindow
	lastSweep time.Time
	now       func() time.Time
}

type rateWindow struct {
	start time.Time
	count int
}

// defaultRateLimiterMaxKeys bounds the number of tracked keys per limiter.
const defaultRateLimiterMaxKeys = 100000

// NewRateLimiter allows up to limit events per key in each window.
func NewRateLimiter(limit int, window time.Duration) *RateLimiter {
	return &RateLimiter{
		limit:   limit,
		window:  window,
		maxKeys: defaultRateLimiterMaxKeys,
		buckets: make(map[string]*rateWindow),
		now:     time.Now,
	}
}

// Allow records one event for key and reports whether it is within the limit.
// When it is not, retryAfter is how long until the key's window resets.
// A nil limiter or empty key always allows.
func (l *RateLimiter) Allow(key string) (ok bool, retryAfter time.Duration) {
	if l == nil || key == "" || l.limit <= 0 {
		return true, 0
	}
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()
	if now.Sub(l.lastSweep) >= l.window {
		l.sweepLocked(now)
	}
	b := l.buckets[key]
	if b == nil || now.Sub(b.start) >= l.window {
		if b == nil && len(l.buckets) >= l.maxKeys {
			l.makeRoomLocked(now)
		}
		b = &rateWindow{start: now}
		l.buckets[key] = b
	}
	if b.count >= l.limit {
		return false, b.start.Add(l.window).Sub(now)
	}
	b.count++
	return true, 0
}

// Blocked reports whether key is currently over the limit without recording
// an event. Used to pre-check failure-only limiters (e.g. admin auth).
func (l *RateLimiter) Blocked(key string) (bool, time.Duration) {
	if l == nil || key == "" || l.limit <= 0 {
		return false, 0
	}
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()
	b := l.buckets[key]
	if b == nil || now.Sub(b.start) >= l.window || b.count < l.limit {
		return false, 0
	}
	return true, b.start.Add(l.window).Sub(now)
}

// Reset forgets every key. Intended for tests.
func (l *RateLimiter) Reset() {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.buckets = make(map[string]*rateWindow)
}

// makeRoomLocked frees space when the table is full. Order: expired windows;
// then keys still under their limit (dropping one only forgets a little
// history, and under a flood these are the junk keys); then, if every live key
// is blocked, an arbitrary tenth. Blocked keys go last so a flood cannot cheaply
// unblock an abuser. Frees a batch, not one slot, so the O(n) scan amortises.
func (l *RateLimiter) makeRoomLocked(now time.Time) {
	l.sweepLocked(now)
	target := l.maxKeys - l.maxKeys/10
	if target < 1 {
		target = 1
	}
	if len(l.buckets) < l.maxKeys {
		return
	}
	for k, b := range l.buckets {
		if len(l.buckets) <= target {
			return
		}
		if b.count < l.limit {
			delete(l.buckets, k)
		}
	}
	for k := range l.buckets { // map order is randomised
		if len(l.buckets) <= target {
			return
		}
		delete(l.buckets, k)
	}
}

func (l *RateLimiter) sweepLocked(now time.Time) {
	l.lastSweep = now
	for k, b := range l.buckets {
		if now.Sub(b.start) >= l.window {
			delete(l.buckets, k)
		}
	}
}

// RetryAfterSeconds rounds d up to whole seconds (minimum 1) for a
// Retry-After header.
func RetryAfterSeconds(d time.Duration) int {
	secs := int((d + time.Second - 1) / time.Second)
	if secs < 1 {
		secs = 1
	}
	return secs
}

// SetRetryAfter writes the Retry-After header for a rate-limited response.
func SetRetryAfter(c *gin.Context, d time.Duration) {
	c.Writer.Header().Set("Retry-After", strconv.Itoa(RetryAfterSeconds(d)))
}

// Login endpoint limiters (per client IP and per phone). Shared by the driver
// (/auth/*) and rider (/v1/rider/auth/*) OTP handlers so both flows are
// covered by one budget per IP. Limits are generous for humans (a code is
// requested at most once per 30-60s and the DB caps codes per phone per hour)
// but stop a single client from scanning phone numbers or codes.
var (
	// LoginRequestCodeIPLimiter: request-code calls per IP.
	LoginRequestCodeIPLimiter = NewRateLimiter(20, 10*time.Minute)
	// LoginVerifyIPLimiter: verify-code calls per IP.
	LoginVerifyIPLimiter = NewRateLimiter(30, 10*time.Minute)
	// LoginVerifyPhoneLimiter: verify-code calls per normalized phone (any IP).
	LoginVerifyPhoneLimiter = NewRateLimiter(15, 10*time.Minute)
	// AdminAuthFailureLimiter: failed admin API authentications per IP.
	AdminAuthFailureLimiter = NewRateLimiter(10, 15*time.Minute)
)

// ResetLoginRateLimitersForTest clears every shared login limiter.
func ResetLoginRateLimitersForTest() {
	LoginRequestCodeIPLimiter.Reset()
	LoginVerifyIPLimiter.Reset()
	LoginVerifyPhoneLimiter.Reset()
	AdminAuthFailureLimiter.Reset()
}

// AbortRateLimited writes a 429 with Retry-After and the given JSON body.
func AbortRateLimited(c *gin.Context, retryAfter time.Duration, body any) {
	SetRetryAfter(c, retryAfter)
	c.AbortWithStatusJSON(http.StatusTooManyRequests, body)
}
