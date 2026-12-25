package executor

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// claudeLongConversation builds a request of about size bytes shaped like a
// long agent session: the messages come first and dominate the body.
func claudeLongConversation(tb testing.TB, size int) []byte {
	tb.Helper()
	quote := func(value string) string {
		var data strings.Builder
		encoder := json.NewEncoder(&data)
		encoder.SetEscapeHTML(false) // clients send < and & as they are
		if err := encoder.Encode(value); err != nil {
			tb.Fatal(err)
		}
		return strings.TrimSuffix(data.String(), "\n")
	}
	// About one quote per 160 bytes, as in recorded agent sessions.
	output := strings.Repeat("func main() {\n\tfmt.Println(\"generated output\", 42) // <ok> & done\n}\n"+strings.Repeat("The generated step finished and the next line continues.\n", 4), 14)
	var body strings.Builder
	body.WriteString(`{"model":"claude-opus-5-6","messages":[{"role":"user","content":[{"type":"text","text":"Please repair the generated project."}]}`)
	for i := 0; body.Len() < size; i++ {
		fmt.Fprintf(&body, `,{"role":"assistant","content":[{"type":"text","text":"Step %d."},{"type":"tool_use","id":"toolu_%06d","name":"Bash","input":{"command":"make step-%d","description":"Run one step"}}]}`, i, i, i)
		fmt.Fprintf(&body, `,{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_%06d","content":[{"type":"text","text":%s}]}]}`, i, quote(output))
	}
	body.WriteString(`],"system":[{"type":"text","text":"You are a careful generated agent."}],"tools":[`)
	for i := range 40 {
		if i > 0 {
			body.WriteByte(',')
		}
		name := fmt.Sprintf("tool_%02d", i)
		if i == 0 {
			name = "Bash"
		}
		fmt.Fprintf(&body, `{"name":%q,"description":%s,"input_schema":{"type":"object","properties":{"command":{"type":"string"},"description":{"type":"string"}}}}`, name, quote(output[:1500]))
	}
	body.WriteString(`],"max_tokens":32000,"thinking":{"type":"adaptive"},"output_config":{"effort":"high"},"stream":true}`)
	return []byte(body.String())
}

func BenchmarkClaudeExecutorStreamLongConversation(b *testing.B) {
	const stream = "event: message_start\n" +
		`data: {"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","content":[],"model":"claude-opus-5-6","stop_reason":null,"usage":{"input_tokens":1,"output_tokens":1}}}` + "\n\n" +
		"event: message_stop\n" + `data: {"type":"message_stop"}` + "\n\n"
	upstream := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		if _, err := io.Copy(io.Discard, r.Body); err != nil {
			return nil, err
		}
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(stream)), Request: r}, nil
	})
	for _, size := range []int{300 << 10, 3 << 20} {
		b.Run(fmt.Sprintf("%dKiB", size>>10), func(b *testing.B) {
			body := claudeLongConversation(b, size)
			ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(upstream)) //nolint:staticcheck // the executor reads this key
			executor := NewClaudeExecutor(&config.Config{})
			auth := &cliproxyauth.Auth{ID: "bench", Provider: "claude", Attributes: map[string]string{"api_key": "sk-ant-oat-bench", "auth_kind": "oauth"}, Metadata: map[string]any{"account_uuid": "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"}}
			b.SetBytes(int64(len(body)))
			b.ReportAllocs()
			for b.Loop() {
				result, err := executor.ExecuteStream(ctx, auth, cliproxyexecutor.Request{Model: "claude-opus-5-6", Payload: body}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude, OriginalRequest: body, Headers: http.Header{"User-Agent": {"generated-agent/1.0"}}})
				if err != nil {
					b.Fatal(err)
				}
				for chunk := range result.Chunks {
					if chunk.Err != nil {
						b.Fatal(chunk.Err)
					}
				}
			}
		})
	}
}
