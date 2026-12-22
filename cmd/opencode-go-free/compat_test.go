//go:build linux

package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/tidwall/gjson"
)

func TestSessionHints(t *testing.T) {
	g := &gateway{clientKey: "fixture"}
	first := []byte(`{"messages":[{"role":"system","content":"instructions"},{"role":"user","content":"secret opening"}]}`)
	later := []byte(`{"messages":[{"role":"user","content":"secret opening"},{"role":"assistant","content":"ok"},{"role":"user","content":"next"}]}`)
	original := g.session(nil, first)
	if original == "" || strings.Contains(original, "secret") || g.session(nil, later) != original || g.session(nil, []byte(`{"input":"different"}`)) == original {
		t.Fatal("unstable or unsafe session hint")
	}
	if g.session(nil, []byte(`{"input":[{"role":"user","content":"secret opening"}]}`)) != original {
		t.Fatal("responses hint")
	}
	if g.session(nil, []byte(`{"input":"secret opening"}`)) != original {
		t.Fatal("string input")
	}
	h := http.Header{}
	h.Set("X-Session-Id", "harness")
	if g.session(h, first) != "harness" {
		t.Fatal("session id not forwarded")
	}
	h.Set("X-Opencode-Session", "explicit")
	if g.session(h, first) != "explicit" {
		t.Fatal("explicit hint lost")
	}
	if g.session(nil, []byte("{}")) == g.session(nil, []byte("{}")) {
		t.Fatal("one-shot session reused")
	}
}

func TestChatToResponses(t *testing.T) {
	const id = "subq-savant-1.4-free"
	const requestBody = `{"model":"subq-savant-1.4-free","messages":[{"role":"system","content":"ONLY HARNESS"},{"role":"user","content":"check"},{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"check_status","arguments":"{}"}}]},{"role":"tool","tool_call_id":"call_1","content":"ready"}],"max_tokens":123,"tools":[{"type":"function","function":{"name":"check_status","parameters":{"type":"object"}}}]}`
	g := fixture(t, func(r *http.Request) (*http.Response, error) {
		raw, _ := io.ReadAll(r.Body)
		doc := gjson.ParseBytes(raw)
		if r.Header.Get("X-Opencode-Session") == "" || r.URL.String() != inferenceBase+"/responses" || doc.Get("model").String() != id {
			t.Fatal("mismatched route")
		}
		if strings.Count(string(raw), "ONLY HARNESS") != 1 || doc.Get("instructions").Exists() || doc.Get("reasoning").Exists() || doc.Get("include").Exists() {
			t.Fatalf("injected or lost instructions: %s", raw)
		}
		if doc.Get("max_output_tokens").Int() != 123 || doc.Get("tools.0.name").String() != "check_status" || doc.Get(`input.#(type=="function_call_output").call_id`).String() != "call_1" {
			t.Fatalf("lost limits or tool call: %s", raw)
		}
		return reply(200, `{"id":"resp_1","object":"response","status":"completed","model":"subq-savant-1.4-free","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ready"}]}]}`), nil
	})
	r := httptest.NewRequest("POST", chat, strings.NewReader(requestBody))
	r.Header.Set("Authorization", "Bearer fixture")
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	g.ServeHTTP(w, r)
	if w.Code != 200 || gjson.Get(w.Body.String(), "choices.0.message.content").String() != "ready" {
		t.Fatalf("bad translated reply %d %s", w.Code, w.Body.String())
	}
}

func TestResponsesToChat(t *testing.T) {
	const body = `{"model":"beam-contributor","instructions":"ONLY HARNESS","input":"check","max_output_tokens":53,"tools":[{"type":"function","name":"check_status","parameters":{"type":"object"}}]}`
	g := fixture(t, func(r *http.Request) (*http.Response, error) {
		raw, _ := io.ReadAll(r.Body)
		doc := gjson.ParseBytes(raw)
		if r.URL.String() != inferenceBase+"/chat/completions" || strings.Count(string(raw), "ONLY HARNESS") != 1 || doc.Get("messages.0.role").String() != "system" || doc.Get("messages.#").Int() != 2 || doc.Get("tools.0.function.name").String() != "check_status" || doc.Get("max_tokens").Int() != 53 {
			t.Fatalf("bad wire body %s", raw)
		}
		return reply(200, `{"id":"reply","model":"beam-contributor","choices":[{"index":0,"message":{"role":"assistant","content":null,"tool_calls":[{"type":"function","id":"call_1","function":{"name":"check_status","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`), nil
	})
	w := request(g, responses, body, "fixture")
	if w.Code != 200 || gjson.Get(w.Body.String(), `output.#(type=="function_call").name`).String() != "check_status" {
		t.Fatalf("tool reply %d %s", w.Code, w.Body.String())
	}
}

func TestNoGatewayPrompt(t *testing.T) {
	for _, b := range []*bridge{
		{model: "test", upstream: responses, original: []byte(`{"model":"test","messages":[{"role":"user","content":"hello"}]}`)},
		{model: "test", upstream: chat, original: []byte(`{"model":"test","input":"hello"}`)},
	} {
		if err := b.convert(); err != nil {
			t.Fatal(err)
		}
		for _, field := range []string{"instructions", "system", "developer"} {
			if strings.Contains(string(b.wire), field) {
				t.Fatalf("gateway inserted prompt: %s", b.wire)
			}
		}
	}
}

func TestBridgeRejectsLossyAndPaidRequests(t *testing.T) {
	g := fixture(t, func(*http.Request) (*http.Response, error) { t.Fatal("unexpected inference"); return nil, nil })
	for _, body := range []string{
		`{"model":"beam-contributor","previous_response_id":"resp_A","input":"new"}`,
		`{"model":"beam-contributor","store":true,"input":"new"}`,
		`{"model":"beam-contributor","input":"hello","tools":[{"type":"web_search"}]}`,
		`{"model":"beam-contributor","input":"hello","service_tier":"priority"}`,
	} {
		if request(g, responses, body, "fixture").Code != 400 {
			t.Fatalf("accepted %s", body)
		}
	}
	if request(g, chat, `{"model":"subq-savant-1.4-free","messages":[],"n":2}`, "fixture").Code != 400 {
		t.Fatal("multiple completions")
	}
}

func TestBridgeSSE(t *testing.T) {
	const text = `data: {"id":"ch_1","object":"chat.completion.chunk","model":"beam-contributor","created":1000,"choices":[{"index":0,"delta":{"role":"assistant","content":"hello"},"finish_reason":null}]}

`
	const finish = `data: {"id":"ch_1","object":"chat.completion.chunk","model":"beam-contributor","created":1000,"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}

data: [DONE]

`
	const delta = `event: response.created
data: {"type":"response.created","response":{"id":"resp_123","model":"subq-savant-1.4-free","created_at":1000}}

event: response.output_text.delta
data: {"type":"response.output_text.delta","delta":"hello","output_index":0}

`
	const terminal = `data: {"type":"response.completed","response":{"id":"resp_123","status":"completed","usage":{"input_tokens":10,"output_tokens":2}}}

`
	for _, tc := range []struct{ api, prefix, end, marker string }{{chat, text, finish, "event: response.completed"}, {responses, delta, terminal, "data: [DONE]"}} {
		for _, end := range []string{tc.end, "", "data: {\"error\":{\"message\":\"private\"}}\n\n"} {
			var out strings.Builder
			b := bridge{upstream: tc.api, model: "test", original: []byte("{}"), wire: []byte("{}")}
			err := b.stream(context.Background(), &out, strings.NewReader(tc.prefix+end))
			if (err == nil) != (end == tc.end) || strings.Contains(out.String(), tc.marker) != (end == tc.end) || !strings.Contains(out.String(), "hello") || strings.Contains(out.String(), "private") {
				t.Fatalf("stream %s %v: %s", tc.api, err, out.String())
			}
		}
	}
}
