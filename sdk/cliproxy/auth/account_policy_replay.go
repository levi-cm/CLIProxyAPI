package auth

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"strings"
	"sync"
	"time"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/tidwall/gjson"
)

// HTTP Codex execution drops previous_response_id before sending. Keep a
// bounded, process-local visible transcript so this cannot silently turn a
// delta into a new conversation. Native sockets have their own replay protocol.
const (
	maxReplayBytes     = 16 << 20
	maxTranscriptBytes = 2 << 20
	maxTranscripts     = 64
	replayTTL          = 15 * time.Minute
)

type replayEntry struct {
	at    time.Time
	input []byte
}
type codexReplayCache struct {
	mu      sync.Mutex
	entries map[[32]byte]replayEntry
	size    int
}

func replayKey(opts cliproxyexecutor.Options, id string) ([32]byte, bool) {
	caller := policyClientScope(opts)
	session, _ := extractExplicitSessionIDs(opts.Headers, opts.OriginalRequest, opts.Metadata)
	if caller == "" || session == "" || id == "" {
		return [32]byte{}, false
	}
	raw, _ := json.Marshal([3]string{caller, session, id})
	return sha256.Sum256(raw), true
}

func (c *codexReplayCache) get(opts cliproxyexecutor.Options, id string) []byte {
	k, ok := replayKey(opts, id)
	if !ok {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[k]
	if !ok || time.Since(entry.at) >= replayTTL {
		return nil
	}
	return entry.input
}

func (c *codexReplayCache) put(key [32]byte, input []byte) {
	if len(input) == 0 || len(input) > maxTranscriptBytes {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = make(map[[32]byte]replayEntry)
	}
	now := time.Now()
	for k, entry := range c.entries {
		if k == key || now.Sub(entry.at) >= replayTTL {
			c.size -= len(entry.input)
			delete(c.entries, k)
		}
	}
	for c.size+len(input) > maxReplayBytes || len(c.entries) >= maxTranscripts {
		var oldest [32]byte
		var at time.Time
		for k, entry := range c.entries {
			if at.IsZero() || entry.at.Before(at) {
				oldest, at = k, entry.at
			}
		}
		c.size -= len(c.entries[oldest].input)
		delete(c.entries, oldest)
	}
	c.entries[key] = replayEntry{at: now, input: input}
	c.size += len(input)
}

func inputItems(value any) ([]any, bool) {
	switch v := value.(type) {
	case string:
		return []any{map[string]any{"role": "user", "content": v}}, true
	case []any:
		return v, true
	}
	return nil, false
}

func replayObject(raw []byte) map[string]any {
	var obj map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if !json.Valid(raw) || dec.Decode(&obj) != nil {
		return nil
	}
	return obj
}

func (a *policyAcquisition) rememberHTTP(opts cliproxyexecutor.Options, completed []byte) {
	if a == nil || a.ctx.Err() != nil || cliproxyexecutor.DownstreamWebsocket(a.ctx) || len(completed) == 0 || len(completed)+len(opts.OriginalRequest) > maxTranscriptBytes {
		return
	}
	response := gjson.ParseBytes(completed)
	if response.Get("response").IsObject() {
		response = response.Get("response")
	}
	key, ok := replayKey(opts, response.Get("id").String())
	if !ok || !response.Get("output").IsArray() {
		return
	}
	root := replayObject(opts.OriginalRequest)
	if root["previous_response_id"] != nil || root["conversation"] != nil || root["conversation_id"] != nil {
		return
	}
	input, ok := inputItems(root["input"])
	if !ok {
		return
	}
	output, ok := replayObject([]byte(response.Raw))["output"].([]any)
	if !ok || len(output) == 0 {
		return
	}
	for _, item := range output {
		obj, ok := item.(map[string]any)
		if !ok || !stateValuePresent(obj["type"]) || obj["status"] != nil && obj["status"] != "completed" {
			return
		}
		switch obj["type"] {
		case "message":
			if !stateValuePresent(obj["content"]) {
				return
			}
		case "function_call":
			if !stateValuePresent(obj["call_id"]) || !stateValuePresent(obj["name"]) || obj["arguments"] == nil {
				return
			}
		}
	}
	projected, err := visibleItems(output)
	if err != nil || len(projected) == 0 {
		return
	}
	items, err := visibleItems(input)
	if err != nil {
		return
	}
	visible, err := json.Marshal(append(items, projected...))
	if err == nil {
		a.manager.codexReplay.put(key, visible)
	}
}

// Restore both protocol copies. A missing, foreign, expired, oversized or
// incomplete parent is never treated as permission to send only the delta.
func (a *policyAcquisition) restoreHTTP(req *cliproxyexecutor.Request, opts *cliproxyexecutor.Options) error {
	if a == nil || cliproxyexecutor.DownstreamWebsocket(a.ctx) {
		return nil
	}
	original := opts.OriginalRequest
	if len(original) == 0 {
		original = req.Payload
		opts.OriginalRequest = original
	}
	id := strings.TrimSpace(gjson.GetBytes(original, "previous_response_id").String())
	other := strings.TrimSpace(gjson.GetBytes(req.Payload, "previous_response_id").String())
	if id == "" && other == "" {
		return nil
	}
	if id == "" || id != other {
		return &fullInputRequired{}
	}
	input := a.manager.codexReplay.get(*opts, id)
	if len(input) == 0 {
		return &fullInputRequired{}
	}
	expand := func(raw []byte) ([]byte, error) {
		root := replayObject(raw)
		delta, ok := inputItems(root["input"])
		if !ok {
			return nil, &fullInputRequired{}
		}
		var prior []json.RawMessage
		if json.Unmarshal(input, &prior) != nil {
			return nil, &fullInputRequired{}
		}
		for _, item := range delta {
			data, err := json.Marshal(item)
			if err != nil {
				return nil, &fullInputRequired{}
			}
			prior = append(prior, data)
		}
		root["input"] = prior
		delete(root, "previous_response_id")
		return json.Marshal(root)
	}
	payload, err := expand(req.Payload)
	if err != nil {
		return err
	}
	full := payload
	if !bytes.Equal(original, req.Payload) {
		full, err = expand(original)
		if err != nil {
			return err
		}
	}
	req.Payload, opts.OriginalRequest = payload, full
	a.replayingHTTP = true
	return nil
}

// Native SSE can omit the output array contents on the terminal event.
// Retain private copies of indexed final items only. An ambiguous stream
// must force full-context replay instead of caching a truncated transcript.
type streamTranscript struct {
	items       map[int]json.RawMessage
	size, count int
	invalid     bool
	terminal    []byte
}

func (s *streamTranscript) observe(payload []byte) {
	for line := range bytes.SplitSeq(payload, []byte("\n")) {
		if s.invalid {
			return
		}
		raw := bytes.TrimSpace(bytes.TrimPrefix(bytes.TrimSpace(line), []byte("data:")))
		if len(raw) == 0 || raw[0] != '{' {
			continue
		}
		kind := gjson.GetBytes(raw, "type").String()
		if kind == "response.completed" || kind == "response.done" {
			if s.terminal != nil || len(raw)+s.size > maxTranscriptBytes || !json.Valid(raw) {
				s.invalid = true
				return
			}
			s.terminal = bytes.Clone(raw)
			continue
		}
		index := gjson.GetBytes(raw, "output_index")
		if !index.Exists() && kind != "response.output_item.added" && kind != "response.output_item.done" {
			continue
		}
		// Bound sparse indices and per-entry overhead independently of byte size.
		n := int(index.Int())
		if s.terminal != nil || index.Type != gjson.Number || n < 0 || n >= 4096 || index.Float() != float64(n) {
			s.invalid = true
			return
		}
		s.count = max(s.count, n+1)
		if kind != "response.output_item.done" {
			continue
		}
		item := gjson.GetBytes(raw, "item")
		if !item.IsObject() || !json.Valid(raw) || s.items[n] != nil || s.size+len(item.Raw) > maxTranscriptBytes {
			s.invalid = true
			return
		}
		if s.items == nil {
			s.items = make(map[int]json.RawMessage)
		}
		s.items[n] = json.RawMessage(item.Raw)
		s.size += len(item.Raw)
	}
}

func (s *streamTranscript) completed() []byte {
	if s.invalid || len(s.terminal) == 0 {
		return nil
	}
	output := gjson.GetBytes(s.terminal, "response.output")
	if !output.IsArray() {
		return nil
	}
	if items := output.Array(); len(items) > 0 {
		if len(items) < s.count {
			return nil
		}
		for i, done := range s.items {
			if !bytes.Equal(done, []byte(items[i].Raw)) {
				return nil
			}
		}
		return s.terminal
	}
	if s.count == 0 || len(s.items) != s.count {
		return nil
	}
	items := make([]json.RawMessage, s.count)
	for i, item := range s.items {
		items[i] = item
	}
	data, err := json.Marshal(struct {
		ID     string            `json:"id"`
		Output []json.RawMessage `json:"output"`
	}{gjson.GetBytes(s.terminal, "response.id").String(), items})
	if err != nil {
		return nil
	}
	return data
}
