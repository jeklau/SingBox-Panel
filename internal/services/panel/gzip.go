package panel

import (
	"bufio"
	"compress/gzip"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"

	"github.com/gin-gonic/gin"
)

const gzipMinBytes = 1024

var gzipWriterPool = sync.Pool{
	New: func() any {
		w, _ := gzip.NewWriterLevel(io.Discard, gzip.BestSpeed)
		return w
	},
}

// gzipMiddleware transparently compresses JSON/text/static HTTP responses >= 1KB
// using pooled BestSpeed gzip writers. It skips WebSocket upgrades, SSE streams,
// binary downloads, and subscription paths (which serve pre-compressed payloads
// directly from SubResponseCache).
func gzipMiddleware(subscriptionPrefix string) gin.HandlerFunc {
	subPrefix := strings.TrimRight(subscriptionPrefix, "/") + "/"
	return func(c *gin.Context) {
		if !clientAcceptsGzip(c.GetHeader("Accept-Encoding")) {
			c.Next()
			return
		}
		if strings.EqualFold(c.GetHeader("Upgrade"), "websocket") ||
			c.Request.Method == http.MethodHead ||
			subscriptionRequestPath(c.Request.URL.Path, subPrefix) ||
			strings.HasPrefix(c.Request.URL.Path, "/api/agent/download") ||
			strings.HasPrefix(c.Request.URL.Path, "/api/admin/backup") ||
			strings.HasSuffix(c.Request.URL.Path, "/live") {
			c.Next()
			return
		}

		orig := c.Writer
		gw := &bufferedGzipWriter{
			ResponseWriter: orig,
			statusCode:     http.StatusOK,
		}
		c.Writer = gw
		defer func() {
			gw.finish()
			c.Writer = orig
		}()
		c.Next()
	}
}

type bufferedGzipWriter struct {
	gin.ResponseWriter
	statusCode int
	buf        []byte
	decided    bool
	compress   bool
	gz         *gzip.Writer
	wroteHdr   bool
}

func (w *bufferedGzipWriter) WriteHeader(code int) {
	w.statusCode = code
	if w.decided {
		if !w.wroteHdr {
			w.wroteHdr = true
			w.ResponseWriter.WriteHeader(code)
		}
		return
	}
	// Bodyless status codes bypass buffering immediately.
	if code == http.StatusNoContent || code == http.StatusNotModified || (code >= 100 && code < 200) {
		w.decided = true
		w.wroteHdr = true
		w.ResponseWriter.WriteHeader(code)
	}
}

func (w *bufferedGzipWriter) WriteHeaderNow() {
	if !w.decided {
		w.decide(false)
	}
	w.ResponseWriter.WriteHeaderNow()
}

func (w *bufferedGzipWriter) shouldCompress() bool {
	if w.statusCode == http.StatusNoContent || w.statusCode == http.StatusNotModified || (w.statusCode >= 100 && w.statusCode < 200) {
		return false
	}
	h := w.Header()
	if h.Get("Content-Encoding") != "" {
		return false
	}
	ct := strings.ToLower(h.Get("Content-Type"))
	if strings.HasPrefix(ct, "text/event-stream") ||
		strings.HasPrefix(ct, "application/octet-stream") ||
		strings.HasPrefix(ct, "application/gzip") ||
		strings.HasPrefix(ct, "application/zip") ||
		strings.HasPrefix(ct, "image/") ||
		strings.HasPrefix(ct, "video/") ||
		strings.HasPrefix(ct, "audio/") {
		return false
	}
	return true
}

func (w *bufferedGzipWriter) decide(wantCompress bool) {
	if w.decided {
		return
	}
	w.decided = true
	if wantCompress && w.shouldCompress() {
		w.compress = true
		h := w.Header()
		h.Del("Content-Length")
		h.Set("Content-Encoding", "gzip")
		h.Add("Vary", "Accept-Encoding")
		gz := gzipWriterPool.Get().(*gzip.Writer)
		gz.Reset(w.ResponseWriter)
		w.gz = gz
	}
	if !w.wroteHdr {
		w.wroteHdr = true
		w.ResponseWriter.WriteHeader(w.statusCode)
	}
	if len(w.buf) > 0 {
		if w.compress {
			_, _ = w.gz.Write(w.buf)
		} else {
			_, _ = w.ResponseWriter.Write(w.buf)
		}
		w.buf = nil
	}
}

func (w *bufferedGzipWriter) Write(p []byte) (int, error) {
	if w.decided {
		if w.compress {
			return w.gz.Write(p)
		}
		return w.ResponseWriter.Write(p)
	}
	if !w.shouldCompress() {
		w.decide(false)
		return w.ResponseWriter.Write(p)
	}
	if len(w.buf)+len(p) < gzipMinBytes {
		w.buf = append(w.buf, p...)
		return len(p), nil
	}
	w.decide(true)
	if w.compress {
		return w.gz.Write(p)
	}
	return w.ResponseWriter.Write(p)
}

func (w *bufferedGzipWriter) WriteString(s string) (int, error) {
	return w.Write([]byte(s))
}

func (w *bufferedGzipWriter) Flush() {
	if !w.decided {
		w.decide(false)
	}
	if w.compress && w.gz != nil {
		_ = w.gz.Flush()
	}
	w.ResponseWriter.Flush()
}

func (w *bufferedGzipWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return w.ResponseWriter.Hijack()
}

func (w *bufferedGzipWriter) finish() {
	if !w.decided {
		if len(w.buf) >= gzipMinBytes {
			w.decide(true)
		} else if len(w.buf) > 0 || w.statusCode != http.StatusOK {
			w.decide(false)
		}
	}
	if w.gz != nil {
		_ = w.gz.Close()
		w.gz.Reset(io.Discard)
		gzipWriterPool.Put(w.gz)
		w.gz = nil
	}
}
