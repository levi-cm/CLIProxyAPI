package main

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func request(p *provider, method, path, body, delay string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.RemoteAddr = "192.0.2.10:34567"
	r.Header.Set("Authorization", "Bearer fixture-key")
	if delay != "" {
		r.Header.Set("X-Fake-Delay-Ms", delay)
	}
	w := httptest.NewRecorder()
	p.handler().ServeHTTP(w, r)
	return w
}

func TestModelsAndCompletion(t *testing.T) {
	p := newProvider()
	p.wait = func(_ context.Context, got time.Duration) bool {
		if got != defaultDelay {
			t.Errorf("delay = %s, want %s", got, defaultDelay)
		}
		return true
	}

	for _, tc := range []struct{ method, path, body, content string }{
		{"GET", "/v1/models", "", "fake-small"},
		{"POST", "/v1/chat/completions", `{"model":"fake-small","max_tokens":2}`, token + token},
		{"POST", "/v1/responses", `{"model":"fake-large","max_output_tokens":2}`, token + token},
	} {
		w := request(p, tc.method, tc.path, tc.body, "")
		var body object
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if w.Code != 200 || w.Header().Get("X-Fake-Key") != "fixture-key" ||
			body["fake_key"] != "fixture-key" || body["fake_source"] != "192.0.2.10" ||
			!strings.Contains(w.Body.String(), tc.content) {
			t.Errorf("%s: HTTP %d %s", tc.path, w.Code, w.Body)
		}
	}
	if p.data.ByKey["fixture-key"] != 3 || p.data.BySource["192.0.2.10"].Requests != 3 {
		t.Fatalf("unexpected counters: %#v", p.data)
	}
}

func TestChatSSE(t *testing.T) {
	p := newProvider()
	waited := 0
	p.wait = func(_ context.Context, delay time.Duration) bool {
		waited++
		if delay != 7*time.Millisecond {
			t.Errorf("delay = %s", delay)
		}
		return true
	}
	w := request(p, "POST", "/v1/chat/completions", `{"model":"fake-small","stream":true,"max_completion_tokens":2}`, "7")
	body := w.Body.String()
	if !w.Flushed || w.Header().Get("Content-Type") != "text/event-stream" || waited != 2 ||
		strings.Count(body, `"content":"fixture "`) != 2 || !strings.Contains(body, `"finish_reason":"stop"`) ||
		!strings.Contains(body, `"completion_tokens":2`) || !strings.HasSuffix(body, "data: [DONE]\n\n") {
		t.Fatalf("unexpected chat SSE: %s", body)
	}
}

func TestResponsesSSE(t *testing.T) {
	p := newProvider()
	w := request(p, "POST", "/v1/responses", `{"model":"fake-large","stream":true,"max_output_tokens":2}`, "0")
	want := []string{"response.created", "response.output_item.added", "response.content_part.added",
		"response.output_text.delta", "response.output_text.delta", "response.output_text.done",
		"response.content_part.done", "response.output_item.done", "response.completed"}
	frames := strings.Split(strings.TrimSuffix(w.Body.String(), "\n\n"), "\n\n")
	if !w.Flushed || len(frames) != len(want) {
		t.Fatalf("unexpected Responses SSE: %s", w.Body)
	}
	for i, frame := range frames {
		event, data, ok := strings.Cut(frame, "\ndata: ")
		var body object
		if !ok || json.Unmarshal([]byte(data), &body) != nil ||
			event != "event: "+want[i] || body["type"] != want[i] ||
			body["sequence_number"] != float64(i) || body["fake_key"] != "fixture-key" {
			t.Errorf("unexpected frame %d: %s", i, frame)
		}
	}
	if !strings.Contains(frames[len(frames)-1], `"text":"fixture fixture "`) {
		t.Errorf("completed frame has no full output: %s", frames[len(frames)-1])
	}
}

func TestInFlightAndResetDuringCancellation(t *testing.T) {
	p := newProvider()
	started, done := make(chan struct{}), make(chan struct{})
	p.wait = func(ctx context.Context, _ time.Duration) bool {
		close(started)
		<-ctx.Done()
		return false
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := httptest.NewRequestWithContext(ctx, "POST", "/v1/responses", strings.NewReader(
		`{"model":"fake-small","stream":true}`))
	r.RemoteAddr = "192.0.2.11:123"
	w := httptest.NewRecorder()
	go func() {
		defer close(done)
		p.handler().ServeHTTP(w, r)
	}()
	<-started
	before := request(p, "GET", "/_fake/counters", "", "")
	var stats counters
	if err := json.Unmarshal(before.Body.Bytes(), &stats); err != nil {
		t.Fatal(err)
	}
	if stats.InFlight != 1 || stats.BySource["192.0.2.11"].InFlight != 1 ||
		stats.BySource["192.0.2.11"].Last.AtUnixNS <= 0 {
		t.Fatalf("unexpected in-flight sample: %s", before.Body)
	}
	request(p, "POST", "/_fake/reset", "", "")
	cancel()
	<-done
	if strings.Contains(w.Body.String(), "response.completed") || p.data.InFlight != 0 ||
		p.data.BySource["192.0.2.11"] != (arrivalCount{}) || len(p.data.ByKey) != 0 || p.data.Epoch != 1 {
		t.Fatalf("unexpected state after cancellation and reset: %#v", p.data)
	}
}

func TestRejectsInvalidControls(t *testing.T) {
	p := newProvider()
	for _, tc := range []struct{ body, delay string }{
		{`{"model":"x","max_tokens":-1}`, ""}, {`{"model":"x"} {}`, ""}, {`{"model":"x"}`, "-1"},
	} {
		w := request(p, "POST", "/v1/chat/completions", tc.body, tc.delay)
		if w.Code != 400 || w.Header().Get("X-Fake-Key") != "fixture-key" || !strings.Contains(w.Body.String(), "fake_key") {
			t.Errorf("unexpected error: HTTP %d %s", w.Code, w.Body)
		}
	}
}
