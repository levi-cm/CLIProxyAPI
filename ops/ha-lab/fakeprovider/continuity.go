package main

import (
	"bytes"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	// maxStoredResponses bounds each key's response store for long soaks.
	maxStoredResponses = 4096
	// maxRequestLog bounds the recent-request log served by /_fake/requests.
	maxRequestLog = 1024
	// quotaWindowMinutes is the advertised primary usage window.
	quotaWindowMinutes = 300
	// tokenLength is the decoded length of a fixture reasoning token:
	// version, timestamp, IV, two ciphertext blocks and a MAC, which is the
	// outer shape the proxy accepts for GPT encrypted reasoning.
	tokenLength = 1 + 8 + 16 + 32 + 32
)

// keyStats counts outcomes per upstream key. Counters reset with /_fake/reset.
type keyStats struct {
	Requests             uint64 `json:"requests"`
	Status2xx            uint64 `json:"status_2xx"`
	Status4xx            uint64 `json:"status_4xx_other"`
	Status429            uint64 `json:"status_429"`
	Status5xx            uint64 `json:"status_5xx"`
	Aborted              uint64 `json:"aborted"`
	ContinuationAccepted uint64 `json:"continuation_accepted"`
	ContinuationRejected uint64 `json:"continuation_rejected"`
}

// keyState is per-key state that survives /_fake/reset: the response store
// and the quota deadline. Each key has its own store, so a continuation that
// was created under one key is unknown under every other key.
type keyState struct {
	responses  map[string]struct{}
	order      []string
	quotaUntil time.Time
}

// requestNote carries what a handler learned about a request into the log.
type requestNote struct {
	Model              string `json:"model,omitempty"`
	Stream             bool   `json:"stream,omitempty"`
	ResponseID         string `json:"response_id,omitempty"`
	PreviousResponseID string `json:"previous_response_id,omitempty"`
	PromptCacheKey     string `json:"prompt_cache_key,omitempty"`
	SessionID          string `json:"session_id,omitempty"`
	InputItems         int    `json:"input_items,omitempty"`
	EncryptedItems     int    `json:"encrypted_items,omitempty"`
	EncryptedForeign   int    `json:"encrypted_foreign,omitempty"`
	ReasoningIssued    bool   `json:"reasoning_issued,omitempty"`
	ErrorCode          string `json:"error_code,omitempty"`
}

// requestEntry is one line of the recent-request log. Entries are appended
// when a request finishes, so Index (completion order) is the paging cursor;
// Seq is the arrival order and can be out of order in the log.
type requestEntry struct {
	Index    uint64 `json:"index"`
	Seq      uint64 `json:"seq"`
	AtUnixNS int64  `json:"at_unix_ns"`
	DoneNS   int64  `json:"done_unix_ns"`
	Key      string `json:"key"`
	Source   string `json:"source_ip"`
	Path     string `json:"path"`
	Status   int    `json:"status"`
	requestNote
}

// statusWriter records the response status and keeps streaming support.
type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(data []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(data)
}

func (w *statusWriter) Flush() {
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

func (p *provider) state(key string) *keyState {
	state := p.keys[key]
	if state == nil {
		state = &keyState{responses: make(map[string]struct{})}
		p.keys[key] = state
	}
	return state
}

func (p *provider) stats(key string) *keyStats {
	stats := p.data.Keys[key]
	if stats == nil {
		stats = &keyStats{}
		p.data.Keys[key] = stats
	}
	return stats
}

// finish updates per-key counters and appends the request to the log.
func (p *provider) finish(req requestInfo, path string, status int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	stats := p.stats(req.key)
	switch {
	case status == 0:
		stats.Aborted++
	case status == http.StatusTooManyRequests:
		stats.Status429++
	case status >= 500:
		stats.Status5xx++
	case status >= 400:
		stats.Status4xx++
	default:
		stats.Status2xx++
	}
	seq, _ := strconv.ParseUint(req.id, 10, 64)
	p.logged++
	entry := requestEntry{Index: p.logged, Seq: seq, AtUnixNS: req.at.UnixNano(), DoneNS: p.now().UnixNano(),
		Key: req.key, Source: req.source, Path: path, Status: status, requestNote: *req.note}
	if len(p.log) < maxRequestLog {
		p.log = append(p.log, entry)
		return
	}
	copy(p.log, p.log[1:])
	p.log[len(p.log)-1] = entry
}

// storeResponse records a response id under its key, evicting the oldest.
func (p *provider) storeResponse(key, id string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	state := p.state(key)
	state.responses[id] = struct{}{}
	state.order = append(state.order, id)
	if len(state.order) > maxStoredResponses {
		delete(state.responses, state.order[0])
		state.order = state.order[1:]
	}
}

func (p *provider) knownResponse(key, id string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	_, ok := p.state(key).responses[id]
	return ok
}

func (p *provider) quotaUntil(key string, now time.Time) (time.Time, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	until := p.state(key).quotaUntil
	return until, now.Before(until)
}

type quotaRequest struct {
	Key     string `json:"key"`
	Seconds *int   `json:"seconds"`
	Until   string `json:"until"`
}

// quota handles POST /_fake/quota. {"key","seconds":N} or {"key","until":RFC3339}
// makes the key answer 429 until then; {"key","seconds":0} clears it.
func (p *provider) quota(w http.ResponseWriter, r *http.Request) {
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<14))
	var spec quotaRequest
	if err := decoder.Decode(&spec); err != nil || decoder.Decode(new(any)) != io.EOF {
		writeJSON(w, http.StatusBadRequest, object{"error": object{"message": "expected a JSON quota object", "type": "invalid_request_error"}})
		return
	}
	now := p.now()
	until, err := spec.deadline(now)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, object{"error": object{"message": err.Error(), "type": "invalid_request_error"}})
		return
	}
	p.mu.Lock()
	p.state(spec.Key).quotaUntil = until
	p.mu.Unlock()
	writeJSON(w, http.StatusOK, object{"key": spec.Key, "quota_until_unix_ms": unixMS(until), "now_unix_ms": now.UnixMilli()})
}

func (q quotaRequest) deadline(now time.Time) (time.Time, error) {
	if q.Key == "" {
		return time.Time{}, errors.New("key is required")
	}
	switch {
	case q.Seconds != nil && q.Until == "":
		if *q.Seconds < 0 || *q.Seconds > 86400 {
			return time.Time{}, errors.New("seconds must be between 0 and 86400")
		}
		if *q.Seconds == 0 {
			return time.Time{}, nil
		}
		return now.Add(time.Duration(*q.Seconds) * time.Second), nil
	case q.Seconds == nil && q.Until != "":
		until, err := time.Parse(time.RFC3339Nano, q.Until)
		if err != nil {
			return time.Time{}, errors.New("until must be an RFC 3339 time")
		}
		return until, nil
	}
	return time.Time{}, errors.New("exactly one of seconds or until is required")
}

func unixMS(at time.Time) int64 {
	if at.IsZero() {
		return 0
	}
	return at.UnixMilli()
}

// writeQuota answers like an exhausted account. The Responses path uses the
// Codex usage-limit shape and headers; the chat path uses the OpenAI rate
// limit shape and headers.
func writeQuota(w http.ResponseWriter, path string, req requestInfo, until, now time.Time) {
	seconds := int64(until.Sub(now).Round(time.Second) / time.Second)
	if seconds < 1 {
		seconds = 1
	}
	retry := strconv.FormatInt(seconds, 10)
	header := w.Header()
	header.Set("Retry-After", retry)
	var body object
	if path == "/v1/responses" {
		header.Set("X-Codex-Primary-Used-Percent", "100")
		header.Set("X-Codex-Primary-Window-Minutes", strconv.Itoa(quotaWindowMinutes))
		header.Set("X-Codex-Primary-Reset-After-Seconds", retry)
		header.Set("X-Codex-Primary-Reset-At", strconv.FormatInt(until.Unix(), 10))
		req.note.ErrorCode = "usage_limit_reached"
		body = object{"error": object{
			"type": "usage_limit_reached", "message": "The usage limit has been reached",
			"plan_type": "plus", "resets_at": until.Unix(), "resets_in_seconds": seconds,
		}}
	} else {
		header.Set("X-Ratelimit-Limit-Requests", "60")
		header.Set("X-Ratelimit-Remaining-Requests", "0")
		header.Set("X-Ratelimit-Reset-Requests", retry+"s")
		req.note.ErrorCode = "rate_limit_exceeded"
		body = object{"error": object{
			"message": "Rate limit reached for requests. Please try again in " + retry + "s.",
			"type":    "requests", "param": nil, "code": "rate_limit_exceeded",
		}}
	}
	body["fake_key"] = req.key
	body["fake_source"] = req.source
	writeJSON(w, http.StatusTooManyRequests, body)
}

// writeContinuationError uses the real provider's 400 shape.
func writeContinuationError(w http.ResponseWriter, req requestInfo, code, param, message string) {
	req.note.ErrorCode = code
	var paramValue any
	if param != "" {
		paramValue = param
	}
	writeJSON(w, http.StatusBadRequest, object{
		"fake_key": req.key, "fake_source": req.source,
		"error": object{"message": message, "type": "invalid_request_error", "param": paramValue, "code": code},
	})
}

type inputItem struct {
	Type             string          `json:"type"`
	ID               string          `json:"id"`
	EncryptedContent json.RawMessage `json:"encrypted_content"`
}

// continuation checks previous_response_id and encrypted reasoning items
// against the requesting key. It returns false after writing a 400.
func (p *provider) continuation(w http.ResponseWriter, req requestInfo, spec completion) bool {
	if id := spec.PreviousResponseID; id != "" {
		if !p.knownResponse(req.key, id) {
			p.countContinuation(req.key, false)
			writeContinuationError(w, req, "previous_response_not_found", "previous_response_id",
				"Previous response with id '"+id+"' not found.")
			return false
		}
		p.countContinuation(req.key, true)
	}
	trimmed := bytes.TrimSpace(spec.Input)
	if len(trimmed) == 0 || trimmed[0] != '[' {
		if len(trimmed) > 0 {
			req.note.InputItems = 1
		}
		return true
	}
	var items []inputItem
	if err := json.Unmarshal(trimmed, &items); err != nil {
		writeRequestError(w, req, "input must be a string or an array of items")
		return false
	}
	req.note.InputItems = len(items)
	for index, item := range items {
		if item.Type != "reasoning" || len(item.EncryptedContent) == 0 {
			continue
		}
		req.note.EncryptedItems++
		var token string
		if err := json.Unmarshal(item.EncryptedContent, &token); err == nil && tokenMatches(token, req.key) {
			continue
		}
		req.note.EncryptedForeign++
		itemID := item.ID
		if itemID == "" {
			itemID = "input[" + strconv.Itoa(index) + "]"
		}
		p.countContinuation(req.key, false)
		writeContinuationError(w, req, "invalid_encrypted_content", "",
			"The encrypted content for item "+itemID+" could not be verified.")
		return false
	}
	if req.note.EncryptedItems > 0 {
		p.countContinuation(req.key, true)
	}
	return true
}

func (p *provider) countContinuation(key string, accepted bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if accepted {
		p.stats(key).ContinuationAccepted++
	} else {
		p.stats(key).ContinuationRejected++
	}
}

func wantsEncryptedReasoning(include []string) bool {
	for _, value := range include {
		if value == "reasoning.encrypted_content" {
			return true
		}
	}
	return false
}

func keyTag(key string) []byte {
	sum := sha256.Sum256([]byte("fake-reasoning-key\x00" + key))
	return sum[:16]
}

// reasoningToken returns a Fernet-shaped fixture token bound to the key. It
// is not encrypted; it only has to look like GPT encrypted reasoning to the
// proxy and to be attributable to one key by the fake provider.
func reasoningToken(key, responseID string, at time.Time) string {
	id := sha256.Sum256([]byte("fake-reasoning-id\x00" + responseID))
	buf := make([]byte, 0, tokenLength)
	buf = append(buf, 0x80)
	buf = binary.BigEndian.AppendUint64(buf, uint64(at.Unix()))
	buf = append(buf, id[:16]...)
	buf = append(buf, keyTag(key)...)
	buf = append(buf, id[16:]...)
	mac := sha256.Sum256(buf)
	buf = append(buf, mac[:]...)
	return base64.URLEncoding.EncodeToString(buf)
}

func tokenMatches(token, key string) bool {
	raw, err := base64.URLEncoding.DecodeString(strings.TrimSpace(token))
	if err != nil {
		raw, err = base64.RawURLEncoding.DecodeString(strings.TrimSpace(token))
	}
	if err != nil || len(raw) != tokenLength || raw[0] != 0x80 {
		return false
	}
	body, mac := raw[:tokenLength-32], raw[tokenLength-32:]
	sum := sha256.Sum256(body)
	if subtle.ConstantTimeCompare(mac, sum[:]) != 1 {
		return false
	}
	return subtle.ConstantTimeCompare(body[25:41], keyTag(key)) == 1
}

// requests handles GET /_fake/requests?after=INDEX&limit=N. The cursor is the
// completion index; last_index lower than a reader's cursor means a restart.
func (p *provider) requests(w http.ResponseWriter, r *http.Request) {
	after, errAfter := parseQueryUint(r, "after", 0)
	limit, errLimit := parseQueryUint(r, "limit", maxRequestLog)
	if errAfter != nil || errLimit != nil || limit == 0 || limit > maxRequestLog {
		writeJSON(w, http.StatusBadRequest, object{"error": object{"message": "after and limit must be integers, 1 <= limit <= 1024", "type": "invalid_request_error"}})
		return
	}
	p.mu.Lock()
	out := make([]requestEntry, 0)
	for _, entry := range p.log {
		if entry.Index > after && uint64(len(out)) < limit {
			out = append(out, entry)
		}
	}
	last := p.logged
	if n := len(out); n > 0 && uint64(n) == limit {
		last = out[n-1].Index
	}
	epoch := p.data.Epoch
	p.mu.Unlock()
	writeJSON(w, http.StatusOK, object{"requests": out, "last_index": last, "epoch": epoch})
}

func parseQueryUint(r *http.Request, name string, fallback uint64) (uint64, error) {
	value := r.URL.Query().Get(name)
	if value == "" {
		return fallback, nil
	}
	return strconv.ParseUint(value, 10, 64)
}
