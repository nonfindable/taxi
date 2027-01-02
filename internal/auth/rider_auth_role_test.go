package auth

import (
	"database/sql"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	_ "modernc.org/sqlite"

	"taxi-mvp/internal/domain"
)

func signedInitData(botToken string, telegramID int64) string {
	authDate := fmt.Sprint(time.Now().Unix())
	user := fmt.Sprintf(`{"id":%d}`, telegramID)
	secret := hmacSHA256([]byte(botToken), []byte("WebAppData"))
	hash := hmacSHA256([]byte("auth_date="+authDate+"\nuser="+user), secret)
	return url.Values{"auth_date": {authDate}, "user": {user}, "hash": {hex.EncodeToString(hash)}}.Encode()
}

// An approved driver (users.role='driver') using the rider Mini App is a rider there.
func TestRequireRiderAuth_ApprovedDriverActsAsRider(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db, err := sql.Open("sqlite", "file:"+t.Name()+"?mode=memory&cache=shared")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, q := range []string{
		`CREATE TABLE users (id INTEGER PRIMARY KEY, telegram_id INTEGER, role TEXT)`,
		`INSERT INTO users VALUES (1, 111, 'driver')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	var got *User
	r := gin.New()
	r.GET("/x", RequireRiderAuth(db, "rider-token"), func(c *gin.Context) { got = UserFromContext(c.Request.Context()) })
	do := func(token string) int {
		req := httptest.NewRequest(http.MethodGet, "/x", nil)
		req.Header.Set(HeaderInitData, signedInitData(token, 111))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w.Code
	}
	if code := do("rider-token"); code != http.StatusOK || got == nil || got.UserID != 1 || got.Role != domain.RoleRider {
		t.Fatalf("status=%d user=%+v, want user 1 as rider", code, got)
	}
	if code := do("driver-token"); code != http.StatusUnauthorized {
		t.Fatalf("driver bot init data: status=%d, want 401", code)
	}
}
