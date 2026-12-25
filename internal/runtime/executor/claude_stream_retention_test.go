package executor

import (
	"context"
	"io"
	"net/http"
	"runtime"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// An open stream may hold the body that was sent, which a retry inside the
// transport and the request log can still need, but no further copy of it.
func TestClaudeStreamHoldsOnlyTheSentBody(t *testing.T) {
	const streams, size = 6, 2 << 20
	const start = "event: message_start\n" +
		`data: {"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","content":[],"model":"claude-opus-5-6","stop_reason":null,"usage":{"input_tokens":1,"output_tokens":1}}}` + "\n\n"
	const stop = "event: message_stop\n" + `data: {"type":"message_stop"}` + "\n\n"
	var writers []*io.PipeWriter
	upstream := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		if _, err := io.Copy(io.Discard, r.Body); err != nil {
			return nil, err
		}
		reader, writer := io.Pipe()
		writers = append(writers, writer)
		body := io.NopCloser(io.MultiReader(strings.NewReader(start), reader))
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: body, Request: r}, nil
	})
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(upstream)) //nolint:staticcheck // the executor reads this key
	executor := NewClaudeExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{ID: "retention", Provider: "claude", Attributes: map[string]string{"api_key": "sk-ant-oat-bench", "auth_kind": "oauth"}, Metadata: map[string]any{"account_uuid": "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"}}
	body := claudeLongConversation(t, size)
	heap := func() int64 {
		runtime.GC()
		runtime.GC()
		var stats runtime.MemStats
		runtime.ReadMemStats(&stats)
		return int64(stats.HeapAlloc)
	}
	open := func() <-chan cliproxyexecutor.StreamChunk {
		result, err := executor.ExecuteStream(ctx, auth, cliproxyexecutor.Request{Model: "claude-opus-5-6", Payload: body}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude, OriginalRequest: body, Headers: http.Header{"User-Agent": {"generated-agent/1.0"}}})
		if err != nil {
			t.Fatal(err)
		}
		if chunk := <-result.Chunks; chunk.Err != nil {
			t.Fatal(chunk.Err)
		}
		return result.Chunks
	}
	finish := func(chunks <-chan cliproxyexecutor.StreamChunk, writer *io.PipeWriter) {
		if _, err := writer.Write([]byte(stop)); err != nil {
			t.Fatal(err)
		}
		_ = writer.Close()
		for chunk := range chunks {
			if chunk.Err != nil {
				t.Fatal(chunk.Err)
			}
		}
	}
	finish(open(), writers[0]) // fill the caches and pools first

	writers = nil
	before := heap()
	var pending []<-chan cliproxyexecutor.StreamChunk
	for range streams {
		pending = append(pending, open())
	}
	perStream := float64(heap()-before) / streams / float64(len(body))
	for i, chunks := range pending {
		finish(chunks, writers[i])
	}
	runtime.KeepAlive(body)
	t.Logf("an open stream holds %.2f times its request body", perStream)
	if perStream > 1.5 {
		t.Fatalf("an open stream holds %.2f times its request body, want about one", perStream)
	}
}
