package executor

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"runtime"
	"strings"
	"testing"
	"time"
	"weak"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

const codexLifetimeEvents = `data: {"type":"response.created","response":{}}

data: {"type":"response.output_text.delta","delta":"hi"}

data: {"type":"response.completed","response":{"output":[],"usage":{"total_tokens":3},"tool_usage":{"image_gen":{"total_tokens":7}}}}

`

// pausedStreamTransport answers with a stream that pauses after its first text.
type pausedStreamTransport struct{ resume chan struct{} }

func (tr pausedStreamTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if _, errRead := io.Copy(io.Discard, req.Body); errRead != nil {
		return nil, errRead
	}
	reader, writer := io.Pipe()
	pause := strings.Index(codexLifetimeEvents, `data: {"type":"response.completed"`)
	go func() {
		_, _ = io.WriteString(writer, codexLifetimeEvents[:pause])
		<-tr.resume
		_, _ = io.WriteString(writer, codexLifetimeEvents[pause:])
		_ = writer.Close()
	}()
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: reader, Request: req}, nil
}

func TestCodexResponsesStreamReleasesRequest(t *testing.T) {
	rules := config.PayloadConfig{Override: []config.PayloadRule{{Models: []config.PayloadModelRule{{Name: "*"}}, Params: map[string]any{"audit": "once"}}}}
	// A test that replaces this translator must restore it as model-only.
	for name, payloadRules := range map[string]config.PayloadConfig{"no rules": {}, "rules": rules} {
		t.Run(name, func(t *testing.T) {
			resume := make(chan struct{})
			ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", pausedStreamTransport{resume: resume})
			open := func() (original, payload weak.Pointer[byte], result *cliproxyexecutor.StreamResult) {
				text := strings.Repeat("some words ", 1<<13)
				body := func() []byte { return []byte(`{"model":"gpt-5.4","input":"` + text + `"}`) }
				req := cliproxyexecutor.Request{Model: "gpt-5.4", Payload: body()}
				opts := cliproxyexecutor.Options{Stream: true, SourceFormat: sdktranslator.FormatOpenAIResponse, OriginalRequest: body()}
				result, err := NewCodexExecutor(&config.Config{Payload: payloadRules}).ExecuteStream(ctx, newCodexSignatureTestAuth("https://example.invalid"), req, opts)
				if err != nil {
					t.Fatal(err)
				}
				return weak.Make(&opts.OriginalRequest[0]), weak.Make(&req.Payload[0]), result
			}
			original, payload, result := open()
			first := <-result.Chunks
			if first.Err != nil {
				t.Fatal(first.Err)
			}
			// The stream may still be handling the event that the chunk came from.
			for deadline := time.Now().Add(5 * time.Second); original.Value() != nil || payload.Value() != nil; runtime.Gosched() {
				if time.Now().After(deadline) {
					t.Fatalf("held while streaming: original request %v, payload %v", original.Value() != nil, payload.Value() != nil)
				}
				runtime.GC()
			}
			close(resume)
			var rest bytes.Buffer
			for chunk := range result.Chunks {
				if chunk.Err != nil {
					t.Fatal(chunk.Err)
				}
				rest.Write(chunk.Payload)
			}
			if rest.Len() == 0 {
				t.Fatal("the stream ended early")
			}
		})
	}
}

func TestCodexResponsesStreamKeepsImageUsageAndModelFallback(t *testing.T) {
	capture := &codexResponseModelUsageCapture{alias: t.Name(), records: make(chan coreusage.Record, 4)}
	coreusage.RegisterNamedPlugin(t.Name(), capture)
	defer coreusage.RegisterNamedPlugin(t.Name(), codexResponseModelNoopUsagePlugin{})
	ctx := coreusage.WithRequestedModelAlias(t.Context(), t.Name())
	ctx = context.WithValue(ctx, "cliproxy.roundtripper", codexAllocationTransport{stream: codexLifetimeEvents})
	req := cliproxyexecutor.Request{Model: "gpt-5.4", Payload: []byte(`{"model":"gpt-5.4","input":"hi","tools":[{"type":"image_generation","model":"gpt-image-1.5"}]}`)}
	opts := cliproxyexecutor.Options{Stream: true, SourceFormat: sdktranslator.FormatOpenAIResponse, OriginalRequest: []byte(`{"model":"client-alias"}`)}
	result, err := NewCodexExecutor(&config.Config{}).ExecuteStream(ctx, newCodexSignatureTestAuth("https://example.invalid"), req, opts)
	if err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	for chunk := range result.Chunks {
		if chunk.Err != nil {
			t.Fatal(chunk.Err)
		}
		output.Write(chunk.Payload)
	}
	if !strings.Contains(output.String(), `"model":"client-alias"`) {
		t.Errorf("missing model of the client request: %s", output.String())
	}
	mainRecord, imageRecord := capture.await(t), capture.await(t)
	if mainRecord.Model != "gpt-5.4" || imageRecord.Model != "gpt-image-1.5" || imageRecord.Detail.TotalTokens != 7 {
		t.Errorf("main=%s image=%s usage=%+v", mainRecord.Model, imageRecord.Model, imageRecord.Detail)
	}
}
