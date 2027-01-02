package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	adminSessions.sends = nil
	adminSessions.trusted = nil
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
		VerifyAdminLoginCode("1.2.3.4", "999999x", now)
	}
	if VerifyAdminLoginCode("1.2.3.4", otp, now) {
		t.Fatal("code still valid after max wrong attempts")
	}
	// A fresh code expires after the TTL.
	later := now.Add(AdminLoginCodeCooldown + time.Second)
	if err := RequestAdminLoginCode(context.Background(), "1.2.3.4", later); err != nil {
		t.Fatal(err)
	}
	otp = sixDigits.FindString(last)
	if VerifyAdminLoginCode("1.2.3.4", otp, later.Add(AdminLoginCodeTTL)) {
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

func TestAdminLoginCode_StrangersCannotLockAdminOut(t *testing.T) {
	resetAdminLogin()
	defer resetAdminLogin()
	ConfigureAdminSessions(strings.Repeat("k", 40))
	var last string
	sent := 0
	ConfigureAdminCodeSender(func(_ context.Context, text string) error { last = text; sent++; return nil })
	ctx, now, admin := context.Background(), time.Now(), "10.0.0.1"

	if err := RequestAdminLoginCode(ctx, admin, now); err != nil {
		t.Fatal(err)
	}
	otp := sixDigits.FindString(last)
	// A stranger's request and wrong guesses leave the admin's code alone, and the
	// admin's code does not work from the stranger's IP.
	if err := RequestAdminLoginCode(ctx, "6.6.6.6", now); err != nil {
		t.Fatal(err)
	}
	if theirs := sixDigits.FindString(last); theirs != otp && VerifyAdminLoginCode("6.6.6.6", otp, now) {
		t.Fatal("admin's code accepted from another IP")
	}
	for i := 0; i < 2*AdminLoginCodeMaxAttempts; i++ {
		VerifyAdminLoginCode("6.6.6.6", "999999x", now)
	}
	if !VerifyAdminLoginCode(admin, otp, now) {
		t.Fatal("admin's code was invalidated by another IP")
	}

	// Many IPs together are capped...
	for i := 0; i < 50; i++ {
		_ = RequestAdminLoginCode(ctx, fmt.Sprintf("7.7.7.%d", i), now)
	}
	if sent != AdminLoginCodeMaxPerHour {
		t.Fatalf("messages sent=%d, want the hourly cap %d", sent, AdminLoginCodeMaxPerHour)
	}
	// ...without blocking the IP the admin logs in from, which has its own limit.
	for i := 1; i < AdminLoginCodeMaxPerIPHour; i++ {
		now = now.Add(AdminLoginCodeCooldown)
		if err := RequestAdminLoginCode(ctx, admin, now); err != nil {
			t.Fatalf("admin request %d blocked: %v", i+1, err)
		}
	}
	var cooldown *AdminCodeCooldownError
	if err := RequestAdminLoginCode(ctx, admin, now.Add(AdminLoginCodeCooldown)); !errors.As(err, &cooldown) || cooldown.RetryAfter <= 0 {
		t.Fatalf("per-IP hourly limit: err=%v", err)
	}
	if err := RequestAdminLoginCode(ctx, "8.8.8.8", now.Add(time.Hour)); err != nil {
		t.Fatalf("limits must reset after an hour: %v", err)
	}
}
