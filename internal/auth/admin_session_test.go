package auth

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

// resetAdminLogin clears all admin login state between tests.
func resetAdminLogin() {
	ConfigureAdminSessions("")
	ConfigureAdminCodeSender(nil)
	adminSessions.mu.Lock()
	adminSessions.lastSent = time.Time{}
	adminSessions.mu.Unlock()
	ResetLoginRateLimitersForTest()
}

var sixDigits = regexp.MustCompile(`\b\d{6}\b`)

func TestAdminTelegramCodeLoginFlow(t *testing.T) {
	gin.SetMode(gin.TestMode)
	resetAdminLogin()
	defer resetAdminLogin()
	token := strings.Repeat("k", 40)
	ConfigureAdminSessions(token)
	var sent []string
	ConfigureAdminCodeSender(func(_ context.Context, text string) error {
		sent = append(sent, text)
		return nil
	})

	r := gin.New()
	r.POST("/admin/auth/request-code", AdminRequestCodeHandler())
	r.POST("/admin/auth/verify-code", AdminVerifyCodeHandler())
	r.GET("/admin/x", RequireAdminAPIToken(token), func(c *gin.Context) { c.Status(http.StatusOK) })
	post := func(path, body string) (int, map[string]any) {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		r.ServeHTTP(w, req)
		var out map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out
	}
	get := func(bearer string) int {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/admin/x", nil)
		req.Header.Set("Authorization", "Bearer "+bearer)
		r.ServeHTTP(w, req)
		return w.Code
	}

	if code, _ := post("/admin/auth/request-code", `{}`); code != http.StatusOK {
		t.Fatalf("request-code status=%d", code)
	}
	if len(sent) != 1 {
		t.Fatalf("messages sent=%d, want 1", len(sent))
	}
	otp := sixDigits.FindString(sent[0])
	if otp == "" {
		t.Fatalf("no 6-digit code in message %q", sent[0])
	}
	// Cooldown: a second request right away is refused and sends nothing.
	if code, _ := post("/admin/auth/request-code", `{}`); code != http.StatusTooManyRequests || len(sent) != 1 {
		t.Fatalf("second request status=%d sent=%d, want 429 and no message", code, len(sent))
	}
	wrong := "000000"
	if otp == wrong {
		wrong = "111111"
	}
	if code, _ := post("/admin/auth/verify-code", `{"code":"`+wrong+`"}`); code != http.StatusUnauthorized {
		t.Fatalf("wrong code status=%d", code)
	}
	code, out := post("/admin/auth/verify-code", `{"code":"`+otp+`"}`)
	session, _ := out["access_token"].(string)
	if code != http.StatusOK || !strings.HasPrefix(session, adminSessionPrefix) {
		t.Fatalf("verify status=%d token=%q", code, session)
	}
	if got := get(session); got != http.StatusOK {
		t.Fatalf("session token rejected: %d", got)
	}
	if got := get(token); got != http.StatusOK {
		t.Fatalf("static token rejected: %d", got)
	}
	// Single use.
	if code, _ := post("/admin/auth/verify-code", `{"code":"`+otp+`"}`); code != http.StatusUnauthorized {
		t.Fatalf("reused code status=%d, want 401", code)
	}
	if VerifyAdminSession(session, time.Now().Add(AdminSessionTTL+time.Minute)) {
		t.Fatal("expired session accepted")
	}
	// Rotating ADMIN_API_TOKEN revokes sessions.
	ConfigureAdminSessions(strings.Repeat("z", 40))
	if VerifyAdminSession(session, time.Now()) {
		t.Fatal("session survived token rotation")
	}
}

func TestAdminLoginCode_BurnedAfterMaxAttemptsAndExpires(t *testing.T) {
	resetAdminLogin()
	defer resetAdminLogin()
	ConfigureAdminSessions(strings.Repeat("k", 40))
	var last string
	ConfigureAdminCodeSender(func(_ context.Context, text string) error { last = text; return nil })
	now := time.Now()
	if err := RequestAdminLoginCode(context.Background(), "1.2.3.4", now); err != nil {
		t.Fatal(err)
	}
	otp := sixDigits.FindString(last)
	for i := 0; i < AdminLoginCodeMaxAttempts; i++ {
		VerifyAdminLoginCode("999999x", now)
	}
	if VerifyAdminLoginCode(otp, now) {
		t.Fatal("code still valid after max wrong attempts")
	}
	// A fresh code expires after the TTL.
	later := now.Add(AdminLoginCodeCooldown + time.Second)
	if err := RequestAdminLoginCode(context.Background(), "1.2.3.4", later); err != nil {
		t.Fatal(err)
	}
	otp = sixDigits.FindString(last)
	if VerifyAdminLoginCode(otp, later.Add(AdminLoginCodeTTL)) {
		t.Fatal("expired code accepted")
	}
}

func TestAdminLoginCode_DisabledAndSendFailure(t *testing.T) {
	resetAdminLogin()
	defer resetAdminLogin()
	ConfigureAdminSessions(strings.Repeat("k", 40))
	if err := RequestAdminLoginCode(context.Background(), "ip", time.Now()); !errors.Is(err, ErrAdminLoginDisabled) {
		t.Fatalf("no sender: err=%v, want ErrAdminLoginDisabled", err)
	}
	ConfigureAdminCodeSender(func(context.Context, string) error { return errors.New("chat not found") })
	if err := RequestAdminLoginCode(context.Background(), "ip", time.Now()); err == nil {
		t.Fatal("send failure must be reported")
	}
	// An undelivered code leaves no live code and no cooldown.
	ok := false
	ConfigureAdminCodeSender(func(context.Context, string) error { ok = true; return nil })
	if err := RequestAdminLoginCode(context.Background(), "ip", time.Now()); err != nil || !ok {
		t.Fatalf("retry after failed send: err=%v sent=%v", err, ok)
	}
}
