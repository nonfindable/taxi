package auth

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

func TestRateLimiter_FixedWindow(t *testing.T) {
	l := NewRateLimiter(3, time.Minute)
	base := time.Now()
	l.now = func() time.Time { return base }
	for i := 0; i < 3; i++ {
		if ok, _ := l.Allow("a"); !ok {
			t.Fatalf("event %d refused", i)
		}
	}
	ok, retry := l.Allow("a")
	if ok || retry <= 0 || retry > time.Minute {
		t.Fatalf("4th event ok=%v retry=%s", ok, retry)
	}
	if ok, _ := l.Allow("b"); !ok {
		t.Fatal("other key must be independent")
	}
	l.now = func() time.Time { return base.Add(61 * time.Second) }
	if ok, _ := l.Allow("a"); !ok {
		t.Fatal("window must reset")
	}
	// The sweep drops stale keys.
	l.now = func() time.Time { return base.Add(10 * time.Minute) }
	l.Allow("c")
	if len(l.buckets) != 1 {
		t.Fatalf("buckets after sweep = %d, want 1", len(l.buckets))
	}
}

// A full table must not lock out new keys (a flood of junk phone numbers used
// to make every real login 429), and making room must keep blocked keys.
func TestRateLimiter_FullTableAdmitsNewKeysAndKeepsBlocked(t *testing.T) {
	l := NewRateLimiter(2, time.Minute)
	l.maxKeys = 10
	l.Allow("abuser")
	l.Allow("abuser")
	if ok, _ := l.Allow("abuser"); ok {
		t.Fatal("abuser should be blocked")
	}
	for i := 0; i < 100; i++ {
		if ok, _ := l.Allow(fmt.Sprintf("junk-%d", i)); !ok {
			t.Fatalf("new key %d refused on a full table", i)
		}
		if len(l.buckets) > l.maxKeys {
			t.Fatalf("table grew past maxKeys: %d", len(l.buckets))
		}
	}
	if ok, _ := l.Allow("real-user"); !ok {
		t.Fatal("real user locked out by the flood")
	}
	if blocked, _ := l.Blocked("abuser"); !blocked {
		t.Fatal("flood evicted the blocked abuser")
	}
}

func TestRequireAdminAPIToken_RateLimitsFailures(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ResetLoginRateLimitersForTest()
	defer ResetLoginRateLimitersForTest()
	token := strings.Repeat("t", 40)
	r := gin.New()
	r.GET("/admin/x", RequireAdminAPIToken(token), func(c *gin.Context) { c.Status(http.StatusOK) })
	do := func(tok string) int {
		req := httptest.NewRequest(http.MethodGet, "/admin/x", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w.Code
	}
	if code := do(token); code != http.StatusOK {
		t.Fatalf("valid token status=%d", code)
	}
	for i := 0; i < 10; i++ {
		if code := do("wrong"); code != http.StatusUnauthorized {
			t.Fatalf("failure %d status=%d", i, code)
		}
	}
	if code := do(token); code != http.StatusTooManyRequests {
		t.Fatalf("after failure budget status=%d, want 429 even with the right token", code)
	}
}

func TestEffectiveAdminAPIToken(t *testing.T) {
	if got := EffectiveAdminAPIToken("short"); got != "" {
		t.Fatalf("short token must disable admin API, got %q", got)
	}
	long := strings.Repeat("x", MinAdminAPITokenLen)
	if got := EffectiveAdminAPIToken("  " + long + " "); got != long {
		t.Fatalf("got %q", got)
	}
	if got := EffectiveAdminAPIToken(""); got != "" {
		t.Fatal("empty stays disabled")
	}
}
