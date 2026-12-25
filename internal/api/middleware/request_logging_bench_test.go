package middleware_test

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/api/middleware"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
)

type discardResponseWriter struct{ header http.Header }

func (w *discardResponseWriter) Header() http.Header         { return w.header }
func (w *discardResponseWriter) Write(p []byte) (int, error) { return len(p), nil }
func (w *discardResponseWriter) WriteHeader(int)             {}
func (w *discardResponseWriter) Flush()                      {}

func processIO(b *testing.B) (writes, bytes float64) {
	b.Helper()
	data, errRead := os.ReadFile("/proc/self/io")
	if errRead != nil {
		b.Skip("needs /proc/self/io")
	}
	for _, line := range strings.Split(string(data), "\n") {
		var value float64
		if _, errScan := fmt.Sscanf(line, "syscw: %f", &value); errScan == nil {
			writes = value
		}
		if _, errScan := fmt.Sscanf(line, "wchar: %f", &value); errScan == nil {
			bytes = value
		}
	}
	return writes, bytes
}

// BenchmarkStreamingRequestLog logs one streaming request the way the Claude path
// does: a 540 KB body each way and 210 server-sent events.
func BenchmarkStreamingRequestLog(b *testing.B) {
	gin.SetMode(gin.ReleaseMode)
	logsDir := b.TempDir()
	cfg := &config.Config{}
	cfg.RequestLog = true
	body := bytes.Repeat([]byte("x"), 540<<10)
	event := []byte("event: content_block_delta")
	data := []byte("data: " + strings.Repeat("y", 140))
	var beforeSend, finalize time.Duration
	var handlerDone time.Time

	router := gin.New()
	router.Use(middleware.RequestLoggingMiddleware(logging.NewFileRequestLogger(true, logsDir, "", 0)))
	router.POST("/v1/messages", func(c *gin.Context) {
		start := time.Now()
		middleware.CaptureAuthenticatedRequestBody(c)
		raw, errRead := handlers.ReadRawRequestBody(c)
		if errRead != nil {
			b.Error(errRead)
		}
		ctx := context.WithValue(context.Background(), "gin", c)
		helps.RecordAPIRequest(ctx, cfg, helps.UpstreamRequestLog{URL: "http://127.0.0.1/v1/messages", Method: http.MethodPost, Body: raw})
		beforeSend += time.Since(start)
		helps.RecordAPIResponseMetadata(ctx, cfg, http.StatusOK, http.Header{"Content-Type": {"text/event-stream"}})
		c.Header("Content-Type", "text/event-stream")
		c.Status(http.StatusOK)
		for range 210 {
			helps.AppendAPIResponseChunk(ctx, cfg, event)
			helps.AppendAPIResponseChunk(ctx, cfg, data)
			_, _ = c.Writer.Write(data)
		}
		handlerDone = time.Now()
	})

	writesBefore, bytesBefore := processIO(b)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(body))
		router.ServeHTTP(&discardResponseWriter{header: http.Header{}}, req)
		finalize += time.Since(handlerDone)
	}
	b.StopTimer()
	writesAfter, bytesAfter := processIO(b)
	n := float64(b.N)
	b.ReportMetric(float64(beforeSend.Microseconds())/n, "µs-before-send")
	b.ReportMetric(float64(finalize.Microseconds())/n, "µs-finalize")
	b.ReportMetric((writesAfter-writesBefore)/n, "writes/op")
	b.ReportMetric((bytesAfter-bytesBefore)/n/1e6, "MB-written/op")
}
