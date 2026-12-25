package middleware_test

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/api/middleware"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/buildinfo"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
)

// TestRequestLogContent pins the exact log file: the text archive parses it.
func TestRequestLogContent(t *testing.T) {
	gin.SetMode(gin.TestMode)
	timestamps := regexp.MustCompile(`Timestamp: \S+`)
	fileName := regexp.MustCompile(`^(error-)?v1-messages-\d{4}-\d\d-\d\dT\d{6}-[0-9a-f]+\.log$`)

	tests := []struct {
		name        string
		requestBody string
		contentType string
		status      int
		chunk       string
		chunks      int
	}{
		{name: "stream", requestBody: `{"stream":true}`, contentType: "text/event-stream", status: 200, chunk: "data: a", chunks: 3},
		{name: "stream body ends with newlines", requestBody: "{}\n\n", contentType: "text/event-stream", status: 200, chunk: "data: b", chunks: 1},
		{name: "stream larger than the memory buffer", requestBody: strings.Repeat("q", 300<<10), contentType: "text/event-stream", status: 200, chunk: "data: " + strings.Repeat("r", 50<<10), chunks: 5},
		{name: "json", requestBody: `{"stream":false}`, contentType: "application/json", status: 200, chunk: `{"ok":true}`, chunks: 1},
		{name: "json error", requestBody: `{}`, contentType: "application/json", status: 400, chunk: `{"error":1}`, chunks: 1},
		{name: "large json", requestBody: strings.Repeat("q", 300<<10), contentType: "application/json", status: 200, chunk: strings.Repeat("r", 200<<10), chunks: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logsDir := t.TempDir()
			cfg := &config.Config{}
			cfg.RequestLog = true
			upstreamBody := "upstream " + strings.TrimRight(tt.requestBody, "\n")

			router := gin.New()
			router.Use(middleware.RequestLoggingMiddleware(logging.NewFileRequestLogger(true, logsDir, "", 0)))
			router.POST("/v1/messages", func(c *gin.Context) {
				middleware.CaptureAuthenticatedRequestBody(c)
				raw, errRead := c.GetRawData()
				if errRead != nil || string(raw) != tt.requestBody {
					t.Errorf("handler body differs: %d bytes, error %v", len(raw), errRead)
				}
				ctx := context.WithValue(context.Background(), "gin", c)
				helps.RecordAPIRequest(ctx, cfg, helps.UpstreamRequestLog{URL: "http://upstream", Method: http.MethodPost, Body: []byte(upstreamBody)})
				if entries, errDir := os.ReadDir(logsDir); errDir != nil || len(entries) != 0 {
					t.Errorf("request logging touched the disk before the upstream call: %v, error %v", entries, errDir)
				}
				helps.RecordAPIResponseMetadata(ctx, cfg, tt.status, http.Header{"X-Up": {"1"}})
				c.Header("Content-Type", tt.contentType)
				c.Status(tt.status)
				c.Writer.WriteHeaderNow()
				for range tt.chunks {
					helps.AppendAPIResponseChunk(ctx, cfg, []byte(tt.chunk))
					_, _ = c.Writer.Write([]byte(tt.chunk + "\n\n"))
				}
			})
			req := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader([]byte(tt.requestBody)))
			req.Header.Set("X-In", "2")
			router.ServeHTTP(httptest.NewRecorder(), req)

			entries, errDir := os.ReadDir(logsDir)
			if errDir != nil || len(entries) != 1 {
				t.Fatalf("want exactly the final log, got %v, error %v", entries, errDir)
			}
			name := entries[0].Name()
			if !fileName.MatchString(name) || strings.HasPrefix(name, "error-") != (tt.status >= 400) {
				t.Fatalf("unexpected log name %s", name)
			}
			content, errRead := os.ReadFile(filepath.Join(logsDir, name))
			if errRead != nil {
				t.Fatal(errRead)
			}

			streaming := tt.contentType == "text/event-stream"
			requestSpacing := strings.Repeat("\n", max(0, 3-len(tt.requestBody)+len(strings.TrimRight(tt.requestBody, "\n"))))
			trailer := "\n"
			if streaming {
				trailer = ""
			}
			want := "=== REQUEST INFO ===\nVersion: " + buildinfo.Version + "\nURL: /v1/messages\nMethod: POST\n" +
				"Downstream Transport: http\nUpstream Transport: http\nTimestamp: T\n\n\n" +
				"=== HEADERS ===\nX-In: 2\n\n\n" +
				"=== REQUEST BODY ===\n" + tt.requestBody + requestSpacing +
				"=== API REQUEST 1 ===\nTimestamp: T\nUpstream URL: http://upstream\nHTTP Method: POST\n\nHeaders:\n<none>\n\nBody:\n" +
				upstreamBody + "\n\n\n" +
				"=== API RESPONSE 1 ===\nTimestamp: T\n\nStatus: " + map[int]string{200: "200", 400: "400"}[tt.status] +
				"\nHeaders:\nX-Up: 1\n\nBody:\n" + strings.TrimSuffix(strings.Repeat(tt.chunk+"\n\n", tt.chunks), "\n\n") + "\n\n\n" +
				"=== RESPONSE ===\nStatus: " + map[int]string{200: "200", 400: "400"}[tt.status] + "\nContent-Type: " + tt.contentType + "\n\n" +
				strings.Repeat(tt.chunk+"\n\n", tt.chunks) + trailer
			got := timestamps.ReplaceAllString(string(content), "Timestamp: T")
			if got != want {
				i := 0
				for i < min(len(got), len(want)) && got[i] == want[i] {
					i++
				}
				t.Fatalf("log differs at byte %d (got %d bytes, want %d):\ngot  %.300q\nwant %.300q", i, len(got), len(want), got[max(0, i-60):], want[max(0, i-60):])
			}
		})
	}
}
