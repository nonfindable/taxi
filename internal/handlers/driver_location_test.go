package handlers

import (
	"database/sql"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	_ "modernc.org/sqlite"

	"taxi-mvp/internal/auth"
	"taxi-mvp/internal/domain"
)

func TestIgnoreReasonAccuracy(t *testing.T) {
	tests := []struct {
		name     string
		accuracy float64
		want     string
	}{
		{"zero accuracy accepted", 0, ""},
		{"50 meters accepted", 50, ""},
		{"49 meters accepted", 49, ""},
		{"51 meters ignored", 51, "accuracy too low"},
		{"100 meters ignored", 100, "accuracy too low"},
		{"negative accepted", -1, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := IgnoreReasonAccuracy(tt.accuracy)
			if got != tt.want {
				t.Errorf("IgnoreReasonAccuracy(%v) = %q, want %q", tt.accuracy, got, tt.want)
			}
		})
	}
}

func TestDriverLocation_RejectsOutOfRangeCoordinates(t *testing.T) {
	db, err := sql.Open("sqlite", "file:"+t.Name()+"?mode=memory&cache=shared")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, body := range []string{`{"lat":95,"lng":69}`, `{"lat":41,"lng":-181}`} {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		req := httptest.NewRequest(http.MethodPost, "/driver/location", strings.NewReader(body))
		c.Request = req.WithContext(auth.WithUser(req.Context(), &auth.User{UserID: 1, Role: domain.RoleDriver}))
		DriverLocation(db, nil, nil, nil, nil, nil, nil)(c)
		if w.Code != http.StatusBadRequest {
			t.Errorf("%s: status %d, want 400", body, w.Code)
		}
	}
}
