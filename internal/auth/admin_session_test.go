package auth

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

func TestAdminDashboardLoginFlow(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ResetLoginRateLimitersForTest()
	defer ResetLoginRateLimitersForTest()
	token := strings.Repeat("k", 40)
	ConfigureAdminSessions(token, "correct horse battery")
	defer ConfigureAdminSessions("", "")

	r := gin.New()
	r.POST("/admin/auth/login", AdminLoginHandler())
	r.GET("/admin/x", RequireAdminAPIToken(token), func(c *gin.Context) { c.Status(http.StatusOK) })
	login := func(pw string) (int, string) {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/admin/auth/login", strings.NewReader(`{"password":"`+pw+`"}`))
		req.Header.Set("Content-Type", "application/json")
		r.ServeHTTP(w, req)
		var out struct {
			AccessToken string `json:"access_token"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out.AccessToken
	}
	get := func(bearer string) int {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/admin/x", nil)
		req.Header.Set("Authorization", "Bearer "+bearer)
		r.ServeHTTP(w, req)
		return w.Code
	}

	if code, _ := login("wrong"); code != http.StatusUnauthorized {
		t.Fatalf("wrong password code=%d", code)
	}
	code, session := login("correct horse battery")
	if code != http.StatusOK || !strings.HasPrefix(session, adminSessionPrefix) {
		t.Fatalf("login code=%d token=%q", code, session)
	}
	if got := get(session); got != http.StatusOK {
		t.Fatalf("session token rejected: %d", got)
	}
	if got := get(token); got != http.StatusOK {
		t.Fatalf("static token rejected: %d", got)
	}
	if got := get(session + "x"); got != http.StatusUnauthorized {
		t.Fatalf("tampered token accepted: %d", got)
	}
	if VerifyAdminSession(session, time.Now().Add(AdminSessionTTL+time.Minute)) {
		t.Fatal("expired session accepted")
	}
	// Rotating the password revokes outstanding sessions.
	ConfigureAdminSessions(token, "a different long password")
	if got := get(session); got != http.StatusUnauthorized {
		t.Fatalf("session survived password rotation: %d", got)
	}
	// Short password: login disabled.
	ConfigureAdminSessions(token, "short")
	if code, _ := login("short"); code != http.StatusNotFound {
		t.Fatalf("short password login code=%d, want 404", code)
	}
}
