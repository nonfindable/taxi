package server

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestRequestBodyLimit(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(requestBodyLimit())
	echoLen := func(c *gin.Context) {
		b, err := io.ReadAll(c.Request.Body)
		if err != nil {
			c.Status(http.StatusRequestEntityTooLarge)
			return
		}
		c.String(http.StatusOK, "%d", len(b))
	}
	r.POST("/x", echoLen)
	r.POST("/admin/x", echoLen)

	do := func(path string, n int, chunked bool) int {
		var body io.Reader = bytes.NewReader([]byte(strings.Repeat("a", n)))
		if chunked {
			body = io.MultiReader(body) // hides the length → no Content-Length
		}
		req := httptest.NewRequest(http.MethodPost, path, body)
		if chunked {
			req.ContentLength = -1
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w.Code
	}
	if code := do("/x", 1024, false); code != http.StatusOK {
		t.Fatalf("small body status=%d", code)
	}
	if code := do("/x", int(maxRequestBodyBytes)+1, false); code != http.StatusRequestEntityTooLarge {
		t.Fatalf("declared oversize status=%d", code)
	}
	if code := do("/x", int(maxRequestBodyBytes)+1, true); code != http.StatusRequestEntityTooLarge {
		t.Fatalf("undeclared oversize status=%d", code)
	}
	if code := do("/admin/x", int(maxRequestBodyBytes)+1, false); code != http.StatusOK {
		t.Fatalf("admin allowance status=%d", code)
	}
}
