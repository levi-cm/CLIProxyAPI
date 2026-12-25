package responses

import (
	"bytes"
	"strings"
	"testing"
	"unsafe"

	translatorcommon "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/common"
)

// A conversation that already is what Codex expects must not be copied.
func TestReadyCodexRequestIsNotCopied(t *testing.T) {
	var body bytes.Buffer
	body.WriteString(`{"model":"gpt-5.4","stream":true,"store":false,"parallel_tool_calls":true,"include":["reasoning.encrypted_content"],"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"go"}]}`)
	for range 200 {
		body.WriteString(`,{"type":"function_call","call_id":"call_1","name":"shell","arguments":"{}"},{"type":"function_call_output","call_id":"call_1","output":"`)
		body.WriteString(strings.Repeat("some output ", 200))
		body.WriteString(`"}`)
	}
	body.WriteString(`]}`)
	raw := body.Bytes()
	result := testing.Benchmark(func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			out, err := ConvertOpenAIResponsesRequestToCodex("gpt-5.4", raw, true)
			if err != nil || unsafe.SliceData(out) != unsafe.SliceData(raw) {
				b.Fatalf("the request was rebuilt: %v", err)
			}
		}
	})
	if perRequest := result.AllocedBytesPerOp(); perRequest == 0 || perRequest > int64(len(raw)) {
		t.Errorf("allocated %d bytes for a request of %d", perRequest, len(raw))
	}
}

func TestRequestModelNameDoesNotKeepTheRequest(t *testing.T) {
	raw := []byte(`{"model":"client-model","input":"` + strings.Repeat("x", 1000) + `"}`)
	name := translatorcommon.RequestModelName(raw, nil)
	clear(raw)
	if name != "client-model" {
		t.Errorf("model = %q shares memory with the request", name)
	}
}
