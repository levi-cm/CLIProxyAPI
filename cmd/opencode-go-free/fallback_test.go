//go:build linux

package main

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const retired = "retired-model"
const retiredChat = `{"model":"retired-model","messages":[{"role":"user","content":"hello"}]}`
const chatAnswer = `{"model":"beam-contributor","choices":[{"index":0,"message":{"role":"assistant","content":"ready"},"finish_reason":"stop"}]}`

func replaceCatalog(t *testing.T, g *gateway, rows ...string) {
	t.Helper()
	prev := g.transport
	g.transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		if r.Method != "GET" || r.URL.String() != catalogURL {
			t.Fatal("unexpected request during discovery")
		}
		return reply(200, list(rows...)), nil
	})
	if !g.refresh(context.Background()) {
		t.Fatal("refresh failed")
	}
	g.transport = prev
}
func rememberRetired(t *testing.T, g *gateway) {
	t.Helper()
	replaceCatalog(t, g, contributor, subq, strings.Replace(contributor, "beam-contributor", retired, 1))
	replaceCatalog(t, g, contributor, subq)
}

func TestRetirementRestart(t *testing.T) {
	history := filepath.Join(t.TempDir(), "history.json")
	g := fixture(t, nil)
	if err := g.catalog.loadHistory(history); err != nil {
		t.Fatal(err)
	}
	rememberRetired(t, g)
	info, err := os.Stat(history)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("history is not private")
	}
	calls := 0
	restarted := fixture(t, func(r *http.Request) (*http.Response, error) {
		calls++
		raw, _ := io.ReadAll(r.Body)
		if r.Header.Get("X-Opencode-Session") != "stable" || r.URL.String() != inferenceBase+"/chat/completions" || string(raw) != strings.Replace(retiredChat, retired, "beam-contributor", 1) {
			t.Fatalf("bad fallback request %s", raw)
		}
		return reply(200, chatAnswer), nil
	})
	if err := restarted.catalog.loadHistory(history); err != nil {
		t.Fatal(err)
	}
	w := request(restarted, chat, retiredChat, "fixture")
	if w.Code != 200 || calls != 1 || !strings.Contains(w.Body.String(), "ready") || w.Header().Get("X-OpenCode-Requested-Model") != retired || w.Header().Get("X-OpenCode-Served-Model") != "beam-contributor" || !strings.Contains(w.Header().Get("X-OpenCode-Warning"), retired) {
		t.Fatalf("bad warning or inference: %d %v", w.Code, w.Header())
	}
	if strings.Contains(request(restarted, "/v1/models", "", "fixture").Body.String(), retired) {
		t.Fatal("advertised a retired model")
	}
	if request(restarted, chat, strings.Replace(retiredChat, retired, "typo", 1), "fixture").Code != 404 || calls != 1 {
		t.Fatal("unknown ID fell back")
	}
}

func TestFallbackBoundaries(t *testing.T) {
	g := fixture(t, func(*http.Request) (*http.Response, error) {
		t.Fatal("request should not reach inference")
		return nil, nil
	})
	rememberRetired(t, g)
	for _, body := range []string{
		`{"model":"retired-model","previous_response_id":"prior","input":"next"}`,
		`{"model":"retired-model","input":[{"type":"item_reference","id":"ref"}]}`,
		`{"model":"retired-model","input":[{"type":"reasoning","encrypted_content":"opaque"}]}`,
	} {
		if w := request(g, responses, body, "fixture"); w.Code != 409 {
			t.Fatalf("bound input %d", w.Code)
		}
	}
	old := strings.Replace(contributor, "beam-contributor", retired, 1)
	replaceCatalog(t, g, contributor, strings.Replace(old, `"price":0`, `"price":1`, 1))
	if request(g, chat, retiredChat, "fixture").Code != 404 {
		t.Fatal("paid model accepted")
	}
	replaceCatalog(t, g, old, contributor)
	g.recordFailure(retired, reply(429, ""))
	if request(g, chat, retiredChat, "fixture").Code != 404 {
		t.Fatal("cooldown redirected")
	}
	replaceCatalog(t, g)
	if request(g, chat, retiredChat, "fixture").Code != 503 {
		t.Fatal("empty catalog")
	}
	replaceCatalog(t, g, contributor)
	g.now = func() time.Time { return time.Unix(1000, 0).Add(maxAge) }
	if request(g, chat, retiredChat, "fixture").Code != 503 {
		t.Fatal("expired catalog")
	}
}

func TestMidRequestRemoval(t *testing.T) {
	calls := 0
	g := fixture(t, func(r *http.Request) (*http.Response, error) {
		calls++
		switch calls {
		case 1:
			return reply(404, `{"error":{"code":"model_not_found"}}`), nil
		case 2:
			if r.Method != "GET" {
				t.Fatal("must confirm disappearance first")
			}
			return reply(200, list(subq)), nil
		case 3:
			raw, _ := io.ReadAll(r.Body)
			if r.URL.String() != inferenceBase+"/responses" || requestModel(raw) != "subq-savant-1.4-free" {
				t.Fatal("wrong conversion")
			}
			return reply(200, `{"id":"resp_1","object":"response","status":"completed","model":"subq-savant-1.4-free","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ready"}]}]}`), nil
		default:
			t.Fatal("extra retry")
			return nil, nil
		}
	})
	w := request(g, chat, strings.Replace(retiredChat, retired, "beam-contributor", 1), "fixture")
	if calls != 3 || w.Code != 200 || !strings.Contains(w.Body.String(), "ready") || w.Header().Get("X-OpenCode-Served-Model") != "subq-savant-1.4-free" {
		t.Fatalf("bad retry %d %d", calls, w.Code)
	}
}

func TestNoRetryWhenStillListed(t *testing.T) {
	calls := 0
	g := fixture(t, func(r *http.Request) (*http.Response, error) {
		calls++
		if r.Method == "GET" {
			return reply(200, list(contributor, subq)), nil
		}
		return reply(410, `{"error":{"code":"model_retired"}}`), nil
	})
	if w := request(g, chat, prompt, "fixture"); calls != 2 || w.Code != 410 || w.Header().Get("X-OpenCode-Warning") != "" {
		t.Fatal("unconfirmed removal retried")
	}
}

func TestFallbackRankingAndRestoration(t *testing.T) {
	g := fixture(t, nil)
	rememberRetired(t, g)
	other := strings.Replace(contributor, "beam-contributor", "a-new-model", 1)
	replaceCatalog(t, g, subq, contributor, other)
	for range 20 {
		got, code := g.catalog.selectModel(g.now(), retired, chat)
		if code != 200 || got.served != "a-new-model" {
			t.Fatal("unstable ranking")
		}
	}
	g.recordFailure("a-new-model", reply(429, ""))
	got, code := g.catalog.selectModel(g.now(), retired, chat)
	if code != 200 || got.served != "beam-contributor" {
		t.Fatal("ignored cooldown")
	}
	replaceCatalog(t, g, contributor, strings.Replace(contributor, "beam-contributor", retired, 1))
	got, code = g.catalog.selectModel(g.now(), retired, chat)
	if code != 200 || got.switched() {
		t.Fatal("restored ID did not regain priority")
	}
}

func TestContributorFallback(t *testing.T) {
	g := fixture(t, func(r *http.Request) (*http.Response, error) {
		raw, _ := io.ReadAll(r.Body)
		if requestModel(raw) != "beam-contributor" || strings.Contains(string(raw), "Warning") {
			t.Fatal("incorrect fallback request")
		}
		return reply(200, chatAnswer), nil
	})
	replaceCatalog(t, g, contributor)
	w := request(g, chat, strings.Replace(retiredChat, retired, "subq-savant-1.4-free", 1), "fixture")
	warning := w.Header().Get("X-OpenCode-Warning")
	if w.Code != 200 || !strings.Contains(warning, "training") || !strings.Contains(warning, "subq-savant-1.4-free") || !strings.Contains(warning, "beam-contributor") || !strings.Contains(w.Body.String(), warning) {
		t.Fatalf("missing contributor warning %d %v %s", w.Code, w.Header(), w.Body.String())
	}
	private := strings.NewReplacer("beam-contributor", "private-model", `"training":true`, `"training":false`).Replace(contributor)
	replaceCatalog(t, g, contributor, private)
	got, code := g.catalog.selectModel(g.now(), "subq-savant-1.4-free", responses)
	if code != 200 || got.served != "private-model" || got.trainingAdded {
		t.Fatal("privacy tie-break failed")
	}
}

func TestRetentionChangeDoesNotPreventFallback(t *testing.T) {
	g := fixture(t, nil)
	replaceCatalog(t, g, strings.Replace(subq, `"zdr":false`, `"zdr":true`, 1))
	replaceCatalog(t, g, contributor)
	got, code := g.catalog.selectModel(g.now(), "subq-savant-1.4-free", responses)
	if code != 200 || !strings.Contains(got.warn(http.Header{}), "zero data retention") {
		t.Fatal("missing retention warning")
	}
}

func TestStreamingMachineOutput(t *testing.T) {
	for _, tc := range []struct{ path, body, data string }{
		{chat, `{"model":"retired-model","messages":[],"stream":true,"response_format":{"type":"json_object"}}`, `data: {"choices":[{"delta":{"content":"{}"}}]}`},
		{responses, `{"model":"retired-model","input":"test","stream":true,"text":{"format":{"type":"json_schema"}}}`, `data: {"type":"response.output_text.delta","delta":"{}"}`},
		{chat, retiredChat, `data: {"choices":[{"delta":{"tool_calls":[{"function":{"arguments":"{}"}}]}}]}`},
		{responses, `{"model":"retired-model","input":"test"}`, `data: {"type":"response.function_call_arguments.delta","delta":"{}"}`},
	} {
		wire := tc.data + "\n\n"
		g := fixture(t, func(r *http.Request) (*http.Response, error) {
			resp := reply(200, wire)
			resp.Header.Set("Content-Type", "text/event-stream")
			return resp, nil
		})
		rememberRetired(t, g)
		w := request(g, tc.path, tc.body, "fixture")
		if w.Code != 200 || w.Body.String() != wire || w.Header().Get("X-OpenCode-Warning") == "" {
			t.Fatalf("machine stream changed %s", w.Body.String())
		}
	}
}

func TestWarningsDoNotChangeMachineOutput(t *testing.T) {
	for _, test := range []struct{ path, body, answer string }{
		{chat, `{"model":"retired-model","messages":[],"response_format":{"type":"json_object"}}`, chatAnswer},
		{responses, `{"model":"retired-model","input":"test","text":{"format":{"type":"json_schema"}}}`, `{"output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"{}"}]}]}`},
		{chat, retiredChat, `{"choices":[{"message":{"content":null,"tool_calls":[{"type":"function","function":{"name":"run","arguments":"{}"}}]}}]}`},
		{responses, `{"model":"retired-model","input":"test"}`, `{"output":[{"type":"function_call","arguments":"{}"}]}`},
	} {
		g := fixture(t, func(r *http.Request) (*http.Response, error) { return reply(200, test.answer), nil })
		rememberRetired(t, g)
		w := request(g, test.path, test.body, "fixture")
		if w.Code != 200 || w.Body.String() != test.answer || w.Header().Get("X-OpenCode-Warning") == "" {
			t.Fatalf("machine output changed: %d %s", w.Code, w.Body.String())
		}
	}
}

func TestStreamWarning(t *testing.T) {
	for _, tc := range []struct{ path, body, data string }{
		{chat, retiredChat, `data: {"choices":[{"delta":{"role":"assistant"}}]}

data: {"choices":[{"delta":{"content":"hi"}}]}

data: {"choices":[{"delta":{"content":" again"}}]}

data: [DONE]

`},
		{responses, `{"model":"retired-model","input":"test"}`, `event: response.output_text.delta
data: {"type":"response.output_text.delta","output_index":1,"content_index":0,"delta":"hi"}

data: {"type":"response.output_text.delta","output_index":1,"content_index":0,"delta":" again"}

`},
	} {
		g := fixture(t, func(r *http.Request) (*http.Response, error) {
			resp := reply(200, tc.data)
			resp.Header.Set("Content-Type", "text/event-stream")
			return resp, nil
		})
		rememberRetired(t, g)
		w := request(g, tc.path, tc.body, "fixture")
		text := w.Body.String()
		if w.Code != 200 || !w.Flushed || strings.Count(text, "[Warning]") != 1 || !strings.Contains(text, w.Header().Get("X-OpenCode-Served-Model")) || !strings.Contains(text, " again") || !strings.Contains(text, retired) {
			t.Fatalf("bad stream %s", text)
		}
	}
}

func TestResponsesWarningSnapshots(t *testing.T) {
	const data = `data: {"type":"response.output_text.delta","delta":"hi"}

data: {"type":"response.output_text.done","text":"hi"}

data: {"type":"response.content_part.done","part":{"text":"hi"}}

data: {"type":"response.output_item.done","item":{"content":[{"text":"hi"}]}}

data: {"type":"response.completed","response":{"output":[{"content":[{"text":"hi"}]}]}}

`
	var buf strings.Builder
	w := noticeWriter{dst: &buf, note: newNotice("test", nil)}
	for i := range len(data) {
		if _, err := w.Write([]byte(data[i : i+1])); err != nil {
			t.Fatal(err)
		}
	}
	if w.finish() != nil || strings.Count(buf.String(), "[Warning] test") != 5 {
		t.Fatal(buf.String())
	}
}

func TestNormalRequestsStayIdentical(t *testing.T) {
	g := fixture(t, func(r *http.Request) (*http.Response, error) { return reply(200, chatAnswer), nil })
	w := request(g, chat, prompt, "fixture")
	if w.Body.String() != chatAnswer || w.Header().Get("X-OpenCode-Warning") != "" {
		t.Fatal("modified non-fallback reply")
	}
}
