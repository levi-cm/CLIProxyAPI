//go:build linux

package main

import (
	"bytes"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

type gateway struct {
	clientKey, upstreamKey string
	transport              http.RoundTripper
	now                    func() time.Time
	catalog                catalog
	slots                  chan struct{}
}

func (s *gateway) send(req *http.Request) (*http.Response, error) {
	req.Header.Set("Authorization", "Bearer "+s.upstreamKey)
	if req.Header.Get("User-Agent") == "" {
		req.Header.Set("User-Agent", "opencode-go-free/1")
	}
	// RoundTrip never follows redirects or switches to a different provider.
	return s.transport.RoundTrip(req)
}

func reject(w http.ResponseWriter, status int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, `{"error":{"message":%q,"code":%d}}`, http.StatusText(status), status)
}

// Keep the routing surface small. Pass ordinary generation parameters and
// client-side functions through unchanged. Do not accept hosted tools, provider
// selection, billing options or alternate model lists.
func requestModel(body []byte) string {
	var fields object
	if !utf8.Valid(body) || json.Unmarshal(body, &fields) != nil {
		return ""
	}
	for k := range fields {
		switch k {
		case "model", "messages", "input", "instructions", "stream", "stream_options", "max_tokens", "max_completion_tokens", "max_output_tokens",
			"temperature", "top_p", "stop", "n", "seed", "frequency_penalty", "presence_penalty", "logprobs", "top_logprobs", "logit_bias",
			"reasoning", "reasoning_effort", "response_format", "text", "metadata", "store", "previous_response_id", "include", "truncation",
			"parallel_tool_calls", "tool_choice", "user", "prompt_cache_key", "safety_identifier":
		case "tools":
			if string(fields[k]) != "null" && !functionTools(fields[k]) {
				return ""
			}
		default:
			return ""
		}
	}
	return fields.str("model")
}

// The parent JSON has already been validated. Decode one tool at a time
// so large arrays of tiny objects cannot expand into an unbounded slice.
func functionTools(raw []byte) bool {
	d := json.NewDecoder(bytes.NewReader(raw))
	if t, err := d.Token(); err != nil || t != json.Delim('[') {
		return false
	}
	for n := 0; d.More(); n++ {
		var tool object
		if n >= 256 || d.Decode(&tool) != nil || tool.str("type") != "function" {
			return false
		}
	}
	return true
}

func (s *gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	auth := r.Header.Values("Authorization")
	if len(auth) != 1 || subtle.ConstantTimeCompare([]byte(auth[0]), []byte("Bearer "+s.clientKey)) != 1 {
		w.Header().Set("WWW-Authenticate", "Bearer")
		reject(w, 401)
		return
	}
	if r.URL.RawQuery != "" || r.URL.RawPath != "" || r.URL.IsAbs() || r.Header.Get("Upgrade") != "" {
		reject(w, 400)
		return
	}
	path := r.URL.Path
	if path == "/v1/models" && r.Method == http.MethodGet {
		models, ok := s.catalog.list(s.now())
		if !ok {
			reject(w, 503)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": models})
		return
	}
	if r.Method != http.MethodPost || (path != chat && path != responses) {
		reject(w, 404)
		return
	}
	select {
	case s.slots <- struct{}{}:
		defer func() { <-s.slots }()
	default:
		reject(w, 429)
		return
	}
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || media != "application/json" || r.Header.Get("Content-Encoding") != "" {
		reject(w, 415)
		return
	}
	const limit = 4 << 20
	if r.ContentLength > limit {
		reject(w, 413)
		return
	}
	var buf bytes.Buffer
	if r.ContentLength > 0 {
		buf.Grow(int(r.ContentLength) + bytes.MinRead)
	}
	_, err = buf.ReadFrom(http.MaxBytesReader(w, r.Body, limit))
	body := buf.Bytes()
	if err != nil {
		reject(w, 413)
		return
	}
	id := requestModel(body)
	if id == "" {
		reject(w, 400)
		return
	}

	sel, status := s.catalog.selectModel(s.now(), id, path)
	if status != 200 {
		reject(w, status)
		return
	}
	s.infer(w, r, body, sel)
}

// Native Chat Completions routes reject the OpenRouter reasoning object. Send
// its effort as reasoning_effort, and leave every other request byte-identical.
func chatEffort(body []byte) ([]byte, error) {
	r := gjson.GetBytes(body, "reasoning")
	if !r.Exists() {
		return body, nil
	}
	out, err := sjson.DeleteBytes(body, "reasoning")
	if effort := r.Get("effort").String(); err == nil && effort != "" && gjson.GetBytes(body, "reasoning_effort").String() == "" {
		out, err = sjson.SetBytes(out, "reasoning_effort", effort)
	}
	return out, err
}

func (s *gateway) infer(w http.ResponseWriter, r *http.Request, original []byte, sel selection) {
	path := r.URL.Path
	id, upstream := sel.served, sel.upstream
	body, err := sel.rewrite(original)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(409)
		_, _ = io.WriteString(w, `{"error":{"message":"The requested model is unavailable. Send full history without provider-bound references to switch models.","code":409}}`)
		return
	}
	var conversion *bridge
	wire := body
	if upstream != path {
		conversion = &bridge{model: id, upstream: upstream, original: body}
		if err := conversion.convert(); err != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(400)
			_, _ = fmt.Fprintf(w, `{"error":{"message":"Cannot translate this request. Use %s with the original model and history.","code":400}}`, upstream)
			return
		}
		wire = conversion.wire
	} else if path == chat {
		if wire, err = chatEffort(body); err != nil {
			reject(w, 400)
			return
		}
	}
	req, _ := http.NewRequestWithContext(r.Context(), http.MethodPost, inferenceBase+strings.TrimPrefix(upstream, "/v1"), bytes.NewReader(wire))
	req.Header.Set("X-Opencode-Session", s.session(r.Header, body))
	req.Header.Set("Content-Type", "application/json")
	for _, key := range []string{"User-Agent", "Session-Id", "Session_id", "Thread-Id", "X-Claude-Code-Session-Id"} {
		if value := r.Header.Get(key); value != "" {
			req.Header.Set(key, value)
		}
	}
	if status := s.catalog.admit(s.now(), id, upstream); status != 200 {
		reject(w, status)
		return
	}
	if sel.switched() {
		if current, status := s.catalog.selectModel(s.now(), sel.requested, path); status != 200 || current != sel {
			reject(w, 503)
			return
		}
	}
	resp, err := s.send(req)
	if err != nil {
		reject(w, 502)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		s.recordFailure(id, resp)
		if !sel.switched() && missingModel(resp) && r.Context().Err() == nil && s.refresh(r.Context()) {
			if next, status := s.catalog.selectModel(s.now(), id, path); status == 200 && next.switched() {
				s.infer(w, r, original, next)
				return
			}
		}
		if retry := resp.Header.Get("Retry-After"); retry != "" {
			w.Header().Set("Retry-After", retry)
		}
		if resp.StatusCode < 400 || resp.StatusCode > 599 {
			reject(w, 502)
		} else {
			reject(w, resp.StatusCode)
		}
		return
	}
	contentType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if contentType != "application/json" && contentType != "text/event-stream" {
		reject(w, 502)
		return
	}
	note := newNotice(sel.warn(w.Header()), original)
	if (conversion != nil || note != nil) && contentType == "application/json" {
		var result []byte
		if conversion != nil {
			result, err = conversion.result(r.Context(), resp.Body)
		} else {
			result, err = io.ReadAll(io.LimitReader(resp.Body, maxConverted+1))
			if len(result) > maxConverted {
				err = errUpstream
			}
		}
		if err != nil || !json.Valid(result) {
			reject(w, 502)
			return
		}
		if note != nil {
			result = note.result(result)
		}
		w.Header().Set("Content-Type", contentType)
		_, _ = w.Write(result)
		return
	}
	w.Header().Set("Content-Type", contentType)
	w.WriteHeader(200)
	var dst io.Writer = w
	if contentType == "text/event-stream" {
		dst = streamWriter{w}
	}
	var warnings *noticeWriter
	if note != nil {
		warnings = &noticeWriter{dst: dst, note: note}
		dst = warnings
	}
	if conversion != nil {
		err = conversion.stream(r.Context(), dst, resp.Body)
	} else {
		_, err = io.Copy(dst, resp.Body)
	}
	if err == nil && warnings != nil {
		err = warnings.finish()
	}
	if err != nil {
		// End an incomplete upstream response without synthesizing success.
		if conn, _, hijackErr := http.NewResponseController(w).Hijack(); hijackErr == nil {
			_ = conn.Close()
		}
	}
}

type streamWriter struct{ http.ResponseWriter }

func (w streamWriter) Write(p []byte) (int, error) {
	n, err := w.ResponseWriter.Write(p)
	if err == nil {
		err = http.NewResponseController(w.ResponseWriter).Flush()
	}
	return n, err
}

func (s *gateway) recordFailure(id string, resp *http.Response) {
	now := s.now()
	c := &s.catalog
	c.mu.Lock()
	defer c.mu.Unlock()
	switch resp.StatusCode {
	case 401, 402:
		c.models = nil
	case 403, 404, 410, 429:
		until := now.Add(refreshInterval)
		value := resp.Header.Get("Retry-After")
		if n, err := strconv.ParseUint(value, 10, 32); err == nil {
			until = now.Add(time.Duration(n) * time.Second)
		} else if date, err := http.ParseTime(value); err == nil && date.After(now) {
			until = date
		}
		if c.blocked == nil {
			c.blocked = make(map[string]time.Time)
		}
		if until.After(c.blocked[id]) {
			c.blocked[id] = until
		}
	}
}
