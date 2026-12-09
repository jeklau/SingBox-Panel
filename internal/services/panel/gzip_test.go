package panel

import (
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestGzipMiddleware(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(gzipMiddleware("/sub"))
	large := strings.Repeat(`{"server":"tokyo","status":"online"}`, 80)
	r.GET("/api/large", func(c *gin.Context) {
		c.Data(http.StatusOK, "application/json; charset=utf-8", []byte(large))
	})
	r.GET("/api/small", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"ok": true})
	})
	r.GET("/api/admin/servers/1/live", func(c *gin.Context) {
		c.Data(http.StatusOK, "text/event-stream", []byte(strings.Repeat("data: ok\n\n", 200)))
	})

	// Large JSON with Accept-Encoding: gzip must be compressed cleanly.
	req := httptest.NewRequest(http.MethodGet, "/api/large", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK || w.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("large response: code=%d encoding=%q", w.Code, w.Header().Get("Content-Encoding"))
	}
	gr, err := gzip.NewReader(w.Body)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := io.ReadAll(gr)
	_ = gr.Close()
	if err != nil || string(decoded) != large {
		t.Fatalf("decoded gzip payload mismatch: err=%v len=%d want=%d", err, len(decoded), len(large))
	}

	// Small JSON (< 1KB) stays uncompressed.
	reqSmall := httptest.NewRequest(http.MethodGet, "/api/small", nil)
	reqSmall.Header.Set("Accept-Encoding", "gzip")
	wSmall := httptest.NewRecorder()
	r.ServeHTTP(wSmall, reqSmall)
	if wSmall.Code != http.StatusOK || wSmall.Header().Get("Content-Encoding") != "" {
		t.Fatalf("small response should stay plain: code=%d encoding=%q", wSmall.Code, wSmall.Header().Get("Content-Encoding"))
	}

	// SSE /live endpoint must never be gzipped.
	reqLive := httptest.NewRequest(http.MethodGet, "/api/admin/servers/1/live", nil)
	reqLive.Header.Set("Accept-Encoding", "gzip")
	wLive := httptest.NewRecorder()
	r.ServeHTTP(wLive, reqLive)
	if wLive.Code != http.StatusOK || wLive.Header().Get("Content-Encoding") != "" {
		t.Fatalf("SSE response should never be gzipped: code=%d encoding=%q", wLive.Code, wLive.Header().Get("Content-Encoding"))
	}
}
