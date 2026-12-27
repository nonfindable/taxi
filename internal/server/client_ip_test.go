package server

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"taxi-mvp/internal/config"
)

// Render request shape: the client-supplied X-Forwarded-For is kept and
// appended to ("<spoof>, <real client>, <Cloudflare edge>"), the TCP peer is a
// private Render hop, and Cloudflare overwrites CF-Connecting-IP.
func TestClientIP_NotSpoofableBehindRender(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cases := []struct {
		name string
		cfg  *config.Config
		cf   string
		want string
	}{
		{"cloudflare header wins", &config.Config{ClientIPHeader: "CF-Connecting-IP", TrustedProxies: config.DefaultTrustedProxies}, "198.51.100.7", "198.51.100.7"},
		// Without the edge header, walk XFF right-to-left over trusted hops only:
		// the Cloudflare edge is public, so it is the answer — never the spoof.
		{"no edge header", &config.Config{ClientIPHeader: "", TrustedProxies: config.DefaultTrustedProxies}, "", "104.22.17.40"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := gin.New()
			configureClientIP(r, tc.cfg)
			var got string
			r.GET("/ip", func(c *gin.Context) { got = c.ClientIP() })
			req := httptest.NewRequest(http.MethodGet, "/ip", nil)
			req.RemoteAddr = "10.21.157.68:4321"
			req.Header.Set("X-Forwarded-For", "6.6.6.6, 198.51.100.7, 104.22.17.40")
			if tc.cf != "" {
				req.Header.Set("CF-Connecting-IP", tc.cf)
			}
			r.ServeHTTP(httptest.NewRecorder(), req)
			if got != tc.want {
				t.Fatalf("ClientIP = %q, want %q", got, tc.want)
			}
		})
	}
}
