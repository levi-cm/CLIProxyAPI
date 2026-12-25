package executor

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	"github.com/tidwall/gjson"
)

const codexTestStream = "data: " + codexCompletedEventBody + "\n\n"

func codexCompressionConfig() *config.Config {
	return &config.Config{Codex: config.CodexConfig{UpstreamRequestCompression: true}}
}

func codexCompressionAuth() *cliproxyauth.Auth {
	return &cliproxyauth.Auth{ID: "codex-compression-test", Metadata: map[string]any{"access_token": "test-oauth"}}
}

func runCodexCompression(ctx context.Context, mode string, cfg *config.Config, auth *cliproxyauth.Auth) error {
	executor := NewCodexExecutor(cfg)
	request := cliproxyexecutor.Request{
		Model:   "gpt-5.4",
		Payload: []byte(`{"model":"gpt-5.4","input":[{"role":"user","content":"` + strings.Repeat("compressible input ", 400) + `"}]}`),
	}
	options := cliproxyexecutor.Options{Stream: mode == "stream", SourceFormat: sdktranslator.FormatOpenAIResponse}
	if mode == "stream" {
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
	}
	if mode == "compact" {
		options.Alt = "responses/compact"
	}
	_, errExecute := executor.Execute(ctx, auth, request, options)
	return errExecute
}

func TestCodexUpstreamCompressionAnswers(t *testing.T) {
	for _, mode := range []string{"execute", "stream"} {
		for _, tt := range compressionRejections {
			t.Run(mode+"/"+tt.name, func(t *testing.T) {
				t.Cleanup(helps.CodexRequestZstd.Resume)
				upstream := &compressionUpstream{t: t, replies: []compressionReply{tt.reply}, success: codexTestStream}
				errRun := runCodexCompression(upstream.context(t.Context()), mode, codexCompressionConfig(), codexCompressionAuth())
				checkCompressionOutcome(t, upstream, "zstd", tt.reply, tt.retry, errRun)
			})
		}
	}
}

func TestCodexUpstreamCompressionGates(t *testing.T) {
	for _, tt := range []struct {
		name, mode string
		change     func(*config.Config, *cliproxyauth.Auth)
		want       string
	}{
		{name: "on", mode: "execute", want: "zstd"},
		{name: "on stream", mode: "stream", want: "zstd"},
		{name: "compact", mode: "compact"},
		{name: "off", mode: "execute", change: func(cfg *config.Config, _ *cliproxyauth.Auth) { cfg.Codex.UpstreamRequestCompression = false }},
		{name: "API key", mode: "execute", change: func(_ *config.Config, auth *cliproxyauth.Auth) {
			auth.Attributes = map[string]string{"api_key": "test"}
		}},
		{name: "Sign in with ChatGPT", mode: "stream", change: func(_ *config.Config, auth *cliproxyauth.Auth) {
			auth.Metadata["use_siwc"] = true
			auth.Metadata["siwc"] = map[string]any{"access_token": "test-siwc"}
		}},
		{name: "custom base URL", mode: "execute", change: func(_ *config.Config, auth *cliproxyauth.Auth) {
			auth.Attributes = map[string]string{"base_url": "https://codex.example.com/backend-api/codex"}
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg, auth := codexCompressionConfig(), codexCompressionAuth()
			if tt.change != nil {
				tt.change(cfg, auth)
			}
			upstream := &compressionUpstream{t: t, success: codexTestStream}
			if tt.mode == "compact" {
				upstream.success = `{"id":"resp_1","object":"response","status":"completed","output":[]}`
			}
			if errRun := runCodexCompression(upstream.context(t.Context()), tt.mode, cfg, auth); errRun != nil {
				t.Fatal(errRun)
			}
			if len(upstream.encodings) != 1 || upstream.encodings[0] != tt.want {
				t.Fatalf("uploads = %q, want %q", upstream.encodings, tt.want)
			}
		})
	}
}

// Payload rules run once, before compression, and hold for the repeated upload.
func TestCodexUpstreamCompressionPayloadRulesRunOnce(t *testing.T) {
	t.Cleanup(helps.CodexRequestZstd.Resume)
	cfg := codexCompressionConfig()
	cfg.Payload.Override = []config.PayloadRule{{Models: []config.PayloadModelRule{{Name: "*"}}, Params: map[string]any{"audit.-1": "once"}}}
	upstream := &compressionUpstream{t: t, replies: []compressionReply{{status: http.StatusUnsupportedMediaType}}, success: codexTestStream}
	if errRun := runCodexCompression(upstream.context(t.Context()), "stream", cfg, codexCompressionAuth()); errRun != nil {
		t.Fatal(errRun)
	}
	if len(upstream.bodies) != 2 {
		t.Fatalf("uploads = %d, want 2", len(upstream.bodies))
	}
	for _, body := range upstream.bodies {
		if got := gjson.GetBytes(body, "audit").Raw; got != `["once"]` {
			t.Fatalf("audit = %s", got)
		}
	}
}
