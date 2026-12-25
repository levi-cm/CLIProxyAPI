package executor

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/klauspost/compress/zstd"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	"github.com/tidwall/gjson"
)

const claudeTestStream = "event: message_start\n" +
	`data: {"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","content":[],"model":"claude-opus-5","usage":{"input_tokens":3,"output_tokens":1}}}` + "\n\n" +
	"event: message_stop\n" + `data: {"type":"message_stop"}` + "\n\n"

// compressionUpstream answers the first len(replies) uploads with replies and
// every later one with success.
type compressionUpstream struct {
	t         *testing.T
	replies   []compressionReply
	success   string
	encodings []string
	headers   []http.Header
	bodies    [][]byte // decoded
}

type compressionReply struct {
	status int
	body   string
}

func (u *compressionUpstream) RoundTrip(req *http.Request) (*http.Response, error) {
	wire, errRead := io.ReadAll(req.Body)
	encoding := req.Header.Get("Content-Encoding")
	if errRead != nil || req.ContentLength != int64(len(wire)) {
		u.t.Errorf("upload has %d bytes, Content-Length %d, error %v", len(wire), req.ContentLength, errRead)
	}
	var reader io.Reader = bytes.NewReader(wire)
	switch encoding {
	case "gzip":
		reader, errRead = gzip.NewReader(reader)
	case "zstd":
		reader, errRead = zstd.NewReader(reader)
	}
	if errRead != nil {
		return nil, errRead
	}
	plain, errRead := io.ReadAll(reader)
	if errRead != nil {
		return nil, errRead
	}
	if encoding != "" && len(wire) >= len(plain) {
		u.t.Errorf("%s made %d bytes out of %d", encoding, len(wire), len(plain))
	}
	index := len(u.encodings)
	u.encodings = append(u.encodings, encoding)
	u.headers = append(u.headers, req.Header.Clone())
	u.bodies = append(u.bodies, plain)
	reply, contentType := compressionReply{http.StatusOK, u.success}, "text/event-stream"
	if index < len(u.replies) {
		reply, contentType = u.replies[index], "application/json"
	}
	return &http.Response{
		StatusCode: reply.status,
		Header:     http.Header{"Content-Type": {contentType}},
		Body:       io.NopCloser(strings.NewReader(reply.body)),
		Request:    req,
	}, nil
}

func (u *compressionUpstream) context(parent context.Context) context.Context {
	return context.WithValue(parent, "cliproxy.roundtripper", http.RoundTripper(u))
}

// compressionRejections are answers to one compressed upload. An ordinary error
// must reach the caller after a single upload.
var compressionRejections = []struct {
	name  string
	reply compressionReply
	retry bool
}{
	{"415", compressionReply{415, `{"type":"error","error":{"type":"invalid_request_error","message":"Content-Encoding br or dcb is not accepted."}}`}, true},
	{"415-empty", compressionReply{415, ""}, true},
	{"400-unsupported", compressionReply{400, `{"type":"error","error":{"type":"request_body_encoding_unsupported","message":"unsupported encoding"}}`}, true},
	{"400-invalid", compressionReply{400, `{"type":"error","error":{"type":"request_body_encoding_invalid","message":"invalid encoding"}}`}, true},
	{"400-message", compressionReply{400, `{"type":"error","error":{"type":"invalid_request_error","message":"Unsupported Content-Encoding \"gzip\""}}`}, true},
	{"400-ordinary", compressionReply{400, `{"type":"error","error":{"type":"invalid_request_error","message":"prompt is too long"}}`}, false},
	{"400-tool-field", compressionReply{400, `{"type":"error","error":{"type":"invalid_request_error","message":"tools.0.input_schema.properties.content-encoding: invalid schema"}}`}, false},
	{"400-empty", compressionReply{400, ""}, false},
	{"429", compressionReply{429, `{"type":"error","error":{"type":"rate_limit_error","message":"slow down"}}`}, false},
}

func claudeCompressionConfig() *config.Config {
	return &config.Config{Claude: config.ClaudeConfig{UpstreamRequestCompression: true}}
}

func claudeCompressionAuth() *cliproxyauth.Auth {
	return &cliproxyauth.Auth{
		ID:         "compression-test",
		Attributes: map[string]string{"api_key": "sk-ant-oat-compression"},
		Metadata:   claudeOAuthTestMetadata(),
	}
}

func runClaudeCompression(ctx context.Context, mode string, cfg *config.Config, auth *cliproxyauth.Auth) error {
	executor := NewClaudeExecutor(cfg)
	request := cliproxyexecutor.Request{
		Model:   "claude-opus-5",
		Payload: []byte(`{"model":"claude-opus-5","max_tokens":16,"messages":[{"role":"user","content":"` + strings.Repeat("compressible input ", 400) + `"}]}`),
	}
	options := cliproxyexecutor.Options{Stream: mode == "stream", SourceFormat: sdktranslator.FormatClaude, ResponseFormat: sdktranslator.FormatClaude}
	switch mode {
	case "stream":
		result, errStream := executor.ExecuteStream(ctx, auth, request, options)
		if errStream != nil {
			return errStream
		}
		for chunk := range result.Chunks {
			if chunk.Err != nil {
				return chunk.Err
			}
		}
		return nil
	case "count_tokens":
		_, errCount := executor.CountTokens(ctx, auth, request, options)
		return errCount
	}
	_, errExecute := executor.Execute(ctx, auth, request, options)
	return errExecute
}

func checkCompressionOutcome(t *testing.T, upstream *compressionUpstream, encoding string, reply compressionReply, retry bool, errRun error) {
	t.Helper()
	want := encoding
	if retry {
		want += ","
	}
	if got := strings.Join(upstream.encodings, ","); got != want {
		t.Fatalf("uploads = %q, want %q", got, want)
	}
	if !retry {
		var status cliproxyexecutor.StatusError
		if !errors.As(errRun, &status) || status.StatusCode() != reply.status || !strings.Contains(errRun.Error(), gjson.Get(reply.body, "error.message").String()) {
			t.Fatalf("error = %v, want the upstream's %d answer", errRun, reply.status)
		}
		return
	}
	if errRun != nil {
		t.Fatalf("a rejected encoding reached the caller: %v", errRun)
	}
	if !bytes.Equal(upstream.bodies[0], upstream.bodies[1]) {
		t.Fatal("the repeated upload has another body")
	}
	first, second := upstream.headers[0], upstream.headers[1]
	first.Del("Content-Encoding")
	if len(first) != len(second) {
		t.Fatalf("headers differ: %v and %v", first, second)
	}
	for name, values := range first {
		if strings.Join(values, ",") != strings.Join(second[name], ",") {
			t.Fatalf("header %s differs", name)
		}
	}
}

func TestClaudeUpstreamCompressionAnswers(t *testing.T) {
	for _, mode := range []string{"execute", "stream"} {
		for _, tt := range compressionRejections {
			t.Run(mode+"/"+tt.name, func(t *testing.T) {
				t.Cleanup(helps.ClaudeRequestGzip.Resume)
				upstream := &compressionUpstream{t: t, replies: []compressionReply{tt.reply}, success: claudeTestStream}
				errRun := runClaudeCompression(upstream.context(t.Context()), mode, claudeCompressionConfig(), claudeCompressionAuth())
				checkCompressionOutcome(t, upstream, "gzip", tt.reply, tt.retry, errRun)
			})
		}
	}
}

func TestClaudeUpstreamCompressionGates(t *testing.T) {
	for _, tt := range []struct {
		name, mode string
		change     func(*config.Config, *cliproxyauth.Auth)
		want       string
	}{
		{name: "on", mode: "execute", want: "gzip"},
		{name: "on stream", mode: "stream", want: "gzip"},
		{name: "count_tokens", mode: "count_tokens"},
		{name: "off", mode: "execute", change: func(cfg *config.Config, _ *cliproxyauth.Auth) { cfg.Claude.UpstreamRequestCompression = false }},
		{name: "custom base URL", mode: "execute", change: func(_ *config.Config, auth *cliproxyauth.Auth) {
			auth.Attributes["base_url"] = "https://claude.example.com"
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg, auth := claudeCompressionConfig(), claudeCompressionAuth()
			if tt.change != nil {
				tt.change(cfg, auth)
			}
			upstream := &compressionUpstream{t: t, success: claudeTestStream}
			if tt.mode == "count_tokens" {
				upstream.success = `{"input_tokens":3}`
			}
			if errRun := runClaudeCompression(upstream.context(t.Context()), tt.mode, cfg, auth); errRun != nil {
				t.Fatal(errRun)
			}
			if len(upstream.encodings) != 1 || upstream.encodings[0] != tt.want {
				t.Fatalf("uploads = %q, want %q", upstream.encodings, tt.want)
			}
		})
	}
}

// The log and the payload rules both work on the plain body, and compression
// changes nothing in what the upstream decodes.
func TestClaudeUpstreamCompressionKeepsLogAndPayload(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, mode := range []string{"execute", "stream"} {
		t.Run(mode, func(t *testing.T) {
			upstream := &compressionUpstream{t: t, success: claudeTestStream}
			ginCtx, _ := gin.CreateTestContext(httptest.NewRecorder())
			ctx := context.WithValue(upstream.context(t.Context()), "gin", ginCtx)
			cfg := claudeCompressionConfig()
			cfg.RequestLog = true
			cfg.Payload.Override = []config.PayloadRule{{
				Models: []config.PayloadModelRule{{Name: "claude-opus-5", Protocol: "claude"}},
				Params: map[string]any{"max_tokens": 999},
			}}
			if errRun := runClaudeCompression(ctx, mode, cfg, claudeCompressionAuth()); errRun != nil {
				t.Fatal(errRun)
			}
			if got := gjson.GetBytes(upstream.bodies[0], "max_tokens").Int(); got != 999 || upstream.encodings[0] != "gzip" {
				t.Fatalf("max_tokens = %d in a %q body, want 999 in gzip", got, upstream.encodings[0])
			}
			var logged []byte
			if value, ok := ginCtx.Get(logging.DeferredAPIRequestContextKey); ok {
				for _, part := range value.([]logging.DeferredAPIRequest) {
					logged = append(logged, part()...)
				}
			} else if value, ok := ginCtx.Get("API_REQUEST"); ok {
				logged = value.([]byte)
			}
			if !bytes.Contains(logged, upstream.bodies[0]) || bytes.Contains(bytes.ToLower(logged), []byte("content-encoding")) {
				t.Fatalf("log (%d bytes) lacks the plain body or names the encoding", len(logged))
			}
		})
	}
}
