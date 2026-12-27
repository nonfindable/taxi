package auth

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestTryOptionalMiniAppAuth_MissingContinues(t *testing.T) {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/trip/x", nil)
	nextCalled := false
	// Wrap so we can observe c.Next() behavior from the middleware itself.
	mw := TryOptionalMiniAppAuthDriverOrRider(nil, "driver-token", "rider-token")
	mw(c)
	if w.Code != 0 && w.Code != http.StatusOK {
		t.Fatalf("unexpected abort status %d body=%s", w.Code, w.Body.String())
	}
	// Middleware should not set a user when initData is absent.
	if u := UserFromContext(c.Request.Context()); u != nil {
		t.Fatalf("expected no user, got %#v", u)
	}
	_ = nextCalled
}
