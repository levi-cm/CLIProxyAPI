package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const (
	keyOne = "lab-key-one"
	keyTwo = "lab-key-two"
)

func newTestProvider(clock *time.Time) *provider {
	p := newProvider()
	p.now = func() time.Time { return *clock }
	p.wait = func(context.Context, time.Duration) bool { return true }
	return p
}

func send(p *provider, key, method, path, body string, header map[string]string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.RemoteAddr = "192.0.2.20:4000"
	if key != "" {
		r.Header.Set("Authorization", "Bearer "+key)
	}
	for name, value := range header {
		r.Header.Set(name, value)
	}
	w := httptest.NewRecorder()
	p.handler().ServeHTTP(w, r)
	return w
}

func decode(t *testing.T, w *httptest.ResponseRecorder) object {
	t.Helper()
	var body object
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode HTTP %d %s: %v", w.Code, w.Body, err)
	}
	return body
}

func errorField(body object, field string) any {
	if e, ok := body["error"].(map[string]any); ok {
		return e[field]
	}
	return nil
}

func keyStatsOf(t *testing.T, p *provider, key string) keyStats {
	t.Helper()
	body := decode(t, send(p, "", "GET", "/_fake/counters", "", nil))
	entry, ok := body["keys"].(map[string]any)[key].(map[string]any)
	if !ok {
		t.Fatalf("no counters for key %q: %v", key, body["keys"])
	}
	raw, _ := json.Marshal(entry["stats"])
	var stats keyStats
	if err := json.Unmarshal(raw, &stats); err != nil {
		t.Fatal(err)
	}
	return stats
}

func TestPreviousResponseIsBoundToKey(t *testing.T) {
	clock := time.Unix(1_800_000_000, 0)
	p := newTestProvider(&clock)
	first := decode(t, send(p, keyOne, "POST", "/v1/responses", `{"model":"fake-codex","input":"turn one"}`, nil))
	id, _ := first["id"].(string)
	if !strings.HasPrefix(id, "resp_fixture_") {
		t.Fatalf("unexpected response id %q", id)
	}
	same := send(p, keyOne, "POST", "/v1/responses", `{"model":"fake-codex","previous_response_id":"`+id+`","input":"turn two"}`, nil)
	if same.Code != 200 {
		t.Fatalf("same-key continuation: HTTP %d %s", same.Code, same.Body)
	}
	other := send(p, keyTwo, "POST", "/v1/responses", `{"model":"fake-codex","previous_response_id":"`+id+`","input":"turn two"}`, nil)
	body := decode(t, other)
	if other.Code != 400 || errorField(body, "code") != "previous_response_not_found" ||
		errorField(body, "type") != "invalid_request_error" || errorField(body, "param") != "previous_response_id" ||
		errorField(body, "message") != "Previous response with id '"+id+"' not found." || body["fake_key"] != keyTwo {
		t.Fatalf("cross-key continuation: HTTP %d %s", other.Code, other.Body)
	}
	if stats := keyStatsOf(t, p, keyOne); stats.ContinuationAccepted != 1 || stats.Status2xx != 2 {
		t.Errorf("key one stats: %+v", stats)
	}
	if stats := keyStatsOf(t, p, keyTwo); stats.ContinuationRejected != 1 || stats.Status4xx != 1 || stats.Requests != 1 {
		t.Errorf("key two stats: %+v", stats)
	}
}

func TestResponseStoreIsBounded(t *testing.T) {
	clock := time.Unix(1_800_000_000, 0)
	p := newTestProvider(&clock)
	for i := range maxStoredResponses + 1 {
		p.storeResponse(keyOne, "resp_"+string(rune('a'+i%26))+strings.Repeat("x", i/26))
	}
	if len(p.keys[keyOne].order) != maxStoredResponses || len(p.keys[keyOne].responses) != maxStoredResponses ||
		p.knownResponse(keyOne, "resp_a") {
		t.Fatalf("store not bounded: %d ids", len(p.keys[keyOne].order))
	}
}

// gptShape mirrors the proxy's outer-format check for GPT encrypted reasoning.
func gptShape(token string) bool {
	if !strings.HasPrefix(token, "gAAAA") {
		return false
	}
	raw, err := base64.URLEncoding.DecodeString(token)
	if err != nil {
		return false
	}
	ciphertext := len(raw) - 1 - 8 - 16 - 32
	return len(raw) >= 73 && raw[0] == 0x80 && ciphertext > 0 && ciphertext%16 == 0
}

func TestEncryptedReasoningIsBoundToKey(t *testing.T) {
	clock := time.Unix(1_800_000_000, 0)
	p := newTestProvider(&clock)
	plain := decode(t, send(p, keyOne, "POST", "/v1/responses", `{"model":"fake-codex","input":"x"}`, nil))
	if output := plain["output"].([]any); len(output) != 1 {
		t.Fatalf("reasoning issued without include: %v", output)
	}
	body := decode(t, send(p, keyOne, "POST", "/v1/responses",
		`{"model":"fake-codex","input":"x","include":["reasoning.encrypted_content"]}`, nil))
	output := body["output"].([]any)
	reasoning := output[0].(map[string]any)
	token, _ := reasoning["encrypted_content"].(string)
	if len(output) != 2 || reasoning["type"] != "reasoning" || !gptShape(token) {
		t.Fatalf("unexpected reasoning output: %v", output)
	}
	replay := func(key, encrypted string) *httptest.ResponseRecorder {
		input, _ := json.Marshal([]object{
			{"type": "message", "role": "user", "content": "x"},
			{"type": "reasoning", "id": "rs_1", "summary": []any{}, "encrypted_content": encrypted},
			{"type": "message", "role": "assistant", "content": "fixture"},
			{"type": "message", "role": "user", "content": "y"},
		})
		return send(p, key, "POST", "/v1/responses", `{"model":"fake-codex","input":`+string(input)+`}`, nil)
	}
	if w := replay(keyOne, token); w.Code != 200 {
		t.Fatalf("same-key replay: HTTP %d %s", w.Code, w.Body)
	}
	for _, tc := range []struct{ key, token string }{
		{keyTwo, token},
		{keyOne, "gAAAAA-not-a-token"},
		{keyOne, token[:len(token)-8] + "AAAAAAA="},
	} {
		w := replay(tc.key, tc.token)
		body := decode(t, w)
		if w.Code != 400 || errorField(body, "code") != "invalid_encrypted_content" ||
			errorField(body, "type") != "invalid_request_error" ||
			errorField(body, "message") != "The encrypted content for item rs_1 could not be verified." {
			t.Errorf("foreign replay %q: HTTP %d %s", tc.key, w.Code, w.Body)
		}
	}
	log := decode(t, send(p, "", "GET", "/_fake/requests", "", nil))["requests"].([]any)
	last := log[len(log)-1].(map[string]any)
	if last["error_code"] != "invalid_encrypted_content" || last["encrypted_foreign"] != float64(1) ||
		last["input_items"] != float64(4) || last["status"] != float64(400) {
		t.Errorf("unexpected log entry: %v", last)
	}
}

func TestStreamedReasoningItem(t *testing.T) {
	clock := time.Unix(1_800_000_000, 0)
	p := newTestProvider(&clock)
	w := send(p, keyOne, "POST", "/v1/responses",
		`{"model":"fake-codex","stream":true,"max_output_tokens":1,"include":["reasoning.encrypted_content"]}`, nil)
	frames := strings.Split(strings.TrimSuffix(w.Body.String(), "\n\n"), "\n\n")
	want := []string{"response.created", "response.output_item.added", "response.output_item.done",
		"response.output_item.added", "response.content_part.added", "response.output_text.delta",
		"response.output_text.done", "response.content_part.done", "response.output_item.done", "response.completed"}
	if len(frames) != len(want) {
		t.Fatalf("unexpected frames: %s", w.Body)
	}
	for i, frame := range frames {
		if !strings.HasPrefix(frame, "event: "+want[i]+"\n") {
			t.Errorf("frame %d = %s, want %s", i, frame, want[i])
		}
	}
	token := reasoningToken(keyOne, "resp_fixture_1", clock)
	if strings.Contains(frames[1], "encrypted_content") || !strings.Contains(frames[2], token) ||
		!strings.Contains(frames[9], token) || !strings.Contains(frames[3], `"output_index":1`) {
		t.Errorf("reasoning token not placed as expected: %s", w.Body)
	}
	if !tokenMatches(token, keyOne) || tokenMatches(token, keyTwo) {
		t.Error("token binding is wrong")
	}
}

func TestQuotaExhaustionPerKey(t *testing.T) {
	clock := time.Unix(1_800_000_000, 0)
	p := newTestProvider(&clock)
	set := send(p, "", "POST", "/_fake/quota", `{"key":"`+keyOne+`","seconds":60}`, nil)
	if set.Code != 200 || decode(t, set)["quota_until_unix_ms"] != float64(clock.Add(time.Minute).UnixMilli()) {
		t.Fatalf("set quota: HTTP %d %s", set.Code, set.Body)
	}
	responses := send(p, keyOne, "POST", "/v1/responses", `{"model":"fake-codex"}`, nil)
	body := decode(t, responses)
	if responses.Code != 429 || errorField(body, "type") != "usage_limit_reached" ||
		errorField(body, "resets_in_seconds") != float64(60) || errorField(body, "resets_at") != float64(clock.Unix()+60) ||
		responses.Header().Get("Retry-After") != "60" ||
		responses.Header().Get("X-Codex-Primary-Used-Percent") != "100" ||
		responses.Header().Get("X-Codex-Primary-Reset-After-Seconds") != "60" {
		t.Fatalf("Responses quota: HTTP %d %v %s", responses.Code, responses.Header(), responses.Body)
	}
	clock = clock.Add(20 * time.Second)
	chat := send(p, keyOne, "POST", "/v1/chat/completions", `{"model":"fake-small"}`, nil)
	body = decode(t, chat)
	if chat.Code != 429 || errorField(body, "code") != "rate_limit_exceeded" ||
		chat.Header().Get("Retry-After") != "40" || chat.Header().Get("X-Ratelimit-Remaining-Requests") != "0" ||
		chat.Header().Get("X-Ratelimit-Reset-Requests") != "40s" {
		t.Fatalf("chat quota: HTTP %d %v %s", chat.Code, chat.Header(), chat.Body)
	}
	if w := send(p, keyTwo, "POST", "/v1/responses", `{"model":"fake-codex"}`, nil); w.Code != 200 {
		t.Fatalf("other key limited: HTTP %d", w.Code)
	}
	if stats := keyStatsOf(t, p, keyOne); stats.Status429 != 2 || stats.Requests != 2 {
		t.Errorf("key one stats: %+v", stats)
	}
	clock = clock.Add(40 * time.Second)
	if w := send(p, keyOne, "POST", "/v1/responses", `{"model":"fake-codex"}`, nil); w.Code != 200 {
		t.Fatalf("quota did not expire: HTTP %d", w.Code)
	}
	until := clock.Add(time.Hour).UTC().Format(time.RFC3339Nano)
	send(p, "", "POST", "/_fake/quota", `{"key":"`+keyOne+`","until":"`+until+`"}`, nil)
	if w := send(p, keyOne, "POST", "/v1/responses", `{"model":"fake-codex"}`, nil); w.Code != 429 {
		t.Fatalf("until quota not applied: HTTP %d", w.Code)
	}
	send(p, "", "POST", "/_fake/quota", `{"key":"`+keyOne+`","seconds":0}`, nil)
	if w := send(p, keyOne, "POST", "/v1/responses", `{"model":"fake-codex"}`, nil); w.Code != 200 {
		t.Fatalf("quota not cleared: HTTP %d", w.Code)
	}
}

func TestQuotaRejectsInvalidRequests(t *testing.T) {
	clock := time.Unix(1_800_000_000, 0)
	p := newTestProvider(&clock)
	for _, body := range []string{
		`{"seconds":10}`, `{"key":"k"}`, `{"key":"k","seconds":10,"until":"2030-01-01T00:00:00Z"}`,
		`{"key":"k","seconds":-1}`, `{"key":"k","until":"tomorrow"}`, `{"key":"k","seconds":1} {}`,
	} {
		if w := send(p, "", "POST", "/_fake/quota", body, nil); w.Code != 400 {
			t.Errorf("%s: HTTP %d", body, w.Code)
		}
	}
}

func TestRequestLogAndReset(t *testing.T) {
	clock := time.Unix(1_800_000_000, 0)
	p := newTestProvider(&clock)
	send(p, keyOne, "POST", "/v1/responses", `{"model":"fake-codex","prompt_cache_key":"conv-1","input":"x"}`,
		map[string]string{"Session_id": "session-1"})
	send(p, keyTwo, "POST", "/v1/chat/completions", `{"model":"fake-small"}`, nil)
	all := decode(t, send(p, "", "GET", "/_fake/requests", "", nil))
	entries := all["requests"].([]any)
	if len(entries) != 2 || all["last_index"] != float64(2) {
		t.Fatalf("unexpected log: %v", all)
	}
	first := entries[0].(map[string]any)
	if first["index"] != float64(1) || first["seq"] != float64(1) || first["key"] != keyOne || first["prompt_cache_key"] != "conv-1" ||
		first["session_id"] != "session-1" || first["response_id"] != "resp_fixture_1" || first["status"] != float64(200) {
		t.Errorf("unexpected first entry: %v", first)
	}
	after := decode(t, send(p, "", "GET", "/_fake/requests?after=1&limit=5", "", nil))["requests"].([]any)
	if len(after) != 1 || after[0].(map[string]any)["key"] != keyTwo {
		t.Errorf("unexpected filtered log: %v", after)
	}
	for _, query := range []string{"?after=x", "?limit=0", "?limit=5000"} {
		if w := send(p, "", "GET", "/_fake/requests"+query, "", nil); w.Code != 400 {
			t.Errorf("%s: HTTP %d", query, w.Code)
		}
	}
	send(p, "", "POST", "/_fake/quota", `{"key":"`+keyOne+`","seconds":30}`, nil)
	send(p, "", "POST", "/_fake/reset", "", nil)
	if left := decode(t, send(p, "", "GET", "/_fake/requests", "", nil))["requests"].([]any); len(left) != 0 {
		t.Errorf("log survived reset: %v", left)
	}
	// Reset clears counters but keeps the per-key store and quota.
	if !p.knownResponse(keyOne, "resp_fixture_1") {
		t.Error("response store cleared by reset")
	}
	if w := send(p, keyOne, "POST", "/v1/responses", `{"model":"fake-codex"}`, nil); w.Code != 429 {
		t.Errorf("quota cleared by reset: HTTP %d", w.Code)
	}
	if stats := keyStatsOf(t, p, keyOne); stats.Requests != 1 || stats.Status429 != 1 {
		t.Errorf("counters not reset: %+v", stats)
	}
}

func TestRequestLogPagesByCompletion(t *testing.T) {
	clock := time.Unix(1_800_000_000, 0)
	p := newTestProvider(&clock)
	// A long stream that arrived first (seq 1) finishes after seq 2.
	p.finish(requestInfo{id: "2", key: keyTwo, at: clock, note: &requestNote{}}, "/v1/chat/completions", 200)
	page := decode(t, send(p, "", "GET", "/_fake/requests?limit=1", "", nil))
	if page["last_index"] != float64(1) || len(page["requests"].([]any)) != 1 {
		t.Fatalf("unexpected first page: %v", page)
	}
	p.finish(requestInfo{id: "1", key: keyOne, at: clock, note: &requestNote{}}, "/v1/responses", 200)
	next := decode(t, send(p, "", "GET", "/_fake/requests?after=1", "", nil))
	entries := next["requests"].([]any)
	if len(entries) != 1 || next["last_index"] != float64(2) {
		t.Fatalf("unexpected second page: %v", next)
	}
	if entry := entries[0].(map[string]any); entry["seq"] != float64(1) || entry["index"] != float64(2) {
		t.Errorf("late finisher missing from the page: %v", entry)
	}
	// The completion index survives a counter reset.
	send(p, "", "POST", "/_fake/reset", "", nil)
	send(p, keyOne, "GET", "/v1/models", "", nil)
	if after := decode(t, send(p, "", "GET", "/_fake/requests?after=2", "", nil)); after["last_index"] != float64(3) {
		t.Errorf("index restarted after reset: %v", after)
	}
}

func TestRequestLogIsBounded(t *testing.T) {
	clock := time.Unix(1_800_000_000, 0)
	p := newTestProvider(&clock)
	for range maxRequestLog + 3 {
		send(p, keyOne, "GET", "/v1/models", "", nil)
	}
	if len(p.log) != maxRequestLog || p.log[0].Seq != 4 || p.log[len(p.log)-1].Seq != maxRequestLog+3 {
		t.Fatalf("log not bounded: len=%d first=%d", len(p.log), p.log[0].Seq)
	}
}
