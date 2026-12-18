package auth

import (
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

func TestRateLimiter_MaxKeysFailsClosed(t *testing.T) {
	l := NewRateLimiter(1, time.Minute)
	l.maxKeys = 2
	l.Allow("a")
	l.Allow("b")
	if ok, _ := l.Allow("c"); ok {
		t.Fatal("new key beyond maxKeys must be refused")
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
