//go:build linux

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	catalogURL      = "https://opencode.ai/inference/go/v1/models"
	inferenceBase   = "https://opencode.ai/inference/go/openai/v1"
	chat            = "/v1/chat/completions"
	responses       = "/v1/responses"
	refreshInterval = time.Minute
	maxAge          = 2 * refreshInterval
)

type model struct {
	ID             string   `json:"id"`
	Object         string   `json:"object"`
	Owner          string   `json:"owned_by"`
	APIs           []string `json:"supported_endpoints"`
	Training       bool     `json:"training"`
	ZDR            bool     `json:"zdr"`
	LimitedRegions bool     `json:"limited_regions"`

	// The same live metadata in two shapes: OpenCode's and OpenRouter's.
	Capabilities capabilities `json:"capabilities"`
	Reasoning    *efforts     `json:"reasoning,omitempty"`
	Parameters   []string     `json:"supported_parameters,omitempty"`
}

type capabilities struct {
	Tools     *support   `json:"tools,omitempty"`
	Reasoning *reasoning `json:"reasoning,omitempty"`
}

type support struct {
	Supported bool `json:"supported"`
}

type reasoning struct {
	Supported bool           `json:"supported"`
	Default   *defaultEffort `json:"default,omitempty"`
	Effort    []string       `json:"effort,omitempty"`
}

type defaultEffort struct {
	Type  string `json:"type"`
	Value string `json:"value"`
}

type efforts struct {
	Supported []string `json:"supported_efforts,omitempty"`
	Default   string   `json:"default_effort,omitempty"`
}

type catalog struct {
	refreshMu    sync.Mutex
	mu           sync.RWMutex
	historyFile  string
	historyDirty bool
	known        map[string]privacy
	present      map[string]bool
	models       map[string]model
	expires      time.Time
	blocked      map[string]time.Time
}

// object preserves exact field names and rejects duplicate keys, including
// escaped spellings. A map unmarshal alone silently keeps the last value.
type object map[string]json.RawMessage

func (o *object) UnmarshalJSON(b []byte) error {
	d := json.NewDecoder(bytes.NewReader(b))
	if t, err := d.Token(); err != nil || t != json.Delim('{') {
		return errors.New("expected object")
	}
	out := make(object)
	for d.More() {
		key, err := d.Token()
		name, ok := key.(string)
		if err != nil || !ok || len(out) >= 128 || out[name] != nil {
			return errors.New("invalid, excessive or duplicate fields")
		}
		var v json.RawMessage
		if err = d.Decode(&v); err != nil {
			return err
		}
		out[name] = v
	}
	if _, err := d.Token(); err != nil {
		return err
	}
	*o = out
	return nil
}

func (o object) child(key string) object {
	var v object
	if json.Unmarshal(o[key], &v) != nil {
		return nil
	}
	return v
}

func (o object) str(key string) string {
	var v string
	if json.Unmarshal(o[key], &v) != nil {
		return ""
	}
	return v
}

func zeroPrice(b []byte) bool {
	// Accept only literal zero prices. Avoid rounding tiny nonzero prices to zero.
	return string(b) == "0" || (bytes.HasPrefix(b, []byte("0.")) && len(bytes.Trim(b[2:], "0")) == 0)
}

func freePricing(cost object) bool {
	t := cost.child("text")
	in, out := t.child("input"), t.child("output")
	if len(cost) != 1 || len(t) != 2 || len(out) != 1 || !zeroPrice(in["price"]) || !zeroPrice(out["price"]) {
		return false
	}
	if len(in) == 1 {
		return true
	}
	cache := in.child("cache")
	if len(in) != 2 || cache == nil {
		return false
	}
	for k, p := range cache {
		if (k != "read" && k != "write") || !zeroPrice(p) {
			return false
		}
	}
	return true
}

// describe copies the published tool and reasoning support. Levels are never
// guessed: without a valid list the model advertises reasoning alone. Unknown
// support omits supported_parameters, since clients read absence there as a no.
func (m *model) describe(caps object) {
	flag := func(key string) *support {
		switch string(caps.child(key)["supported"]) {
		case "true":
			return &support{Supported: true}
		case "false":
			return &support{}
		}
		return nil
	}
	tools, think := flag("tools"), flag("reasoning")
	m.Capabilities.Tools = tools
	if think != nil {
		r := &reasoning{Supported: think.Supported}
		m.Capabilities.Reasoning = r
		if r.Supported {
			raw := caps.child("reasoning")
			var levels []string
			if json.Unmarshal(raw["effort"], &levels) == nil && len(levels) <= 16 && !slices.Contains(levels, "") {
				r.Effort = levels
			}
			m.Reasoning = &efforts{Supported: r.Effort}
			if d := raw.child("default"); d.str("type") == "effort" && slices.Contains(r.Effort, d.str("value")) {
				r.Default = &defaultEffort{Type: "effort", Value: d.str("value")}
				m.Reasoning.Default = r.Default.Value
			}
		}
	}
	if tools == nil || think == nil {
		return
	}
	if tools.Supported {
		m.Parameters = append(m.Parameters, "tools")
	}
	if think.Supported {
		m.Parameters = append(m.Parameters, "reasoning", "reasoning_effort")
	}
}

// Current Go ∞ entries have an explicit null monthly_usage. Missing is unknown.
func eligible(row object) (model, bool) {
	m := model{ID: row.str("id"), Object: "model", Owner: "opencode-go"}
	g := row.child("go")
	if m.ID == "" || strings.ContainsAny(m.ID, "/\t\r\n ") || row.str("type") != "chat" || string(g["monthly_usage"]) != "null" || !freePricing(row.child("cost")) {
		return model{}, false
	}
	for name, flag := range map[string]*bool{"training": &m.Training, "zdr": &m.ZDR, "limited_regions": &m.LimitedRegions} {
		switch string(g[name]) {
		case "true":
			*flag = true
		case "false":
		default:
			return model{}, false
		}
	}
	api := row.child("api")
	for _, route := range []struct{ name, path string }{{"chat-completions", chat}, {"responses", responses}} {
		if api.child(route.name).str("base_url") == inferenceBase {
			m.APIs = append(m.APIs, route.path)
		}
	}
	m.describe(row.child("capabilities"))
	return m, len(m.APIs) > 0
}

func parseCatalog(r io.Reader) (map[string]model, map[string]bool, error) {
	const limit = 2 << 20
	body, err := io.ReadAll(io.LimitReader(r, limit+1))
	var doc object
	var rows []object
	if err != nil || len(body) > limit || json.Unmarshal(body, &doc) != nil || doc.str("object") != "list" || json.Unmarshal(doc["data"], &rows) != nil || rows == nil {
		return nil, nil, errors.New("invalid catalog")
	}
	models := make(map[string]model)
	seen := make(map[string]bool)
	for _, row := range rows {
		id := row.str("id")
		if seen[id] || id == "" {
			return nil, nil, errors.New("invalid model id")
		}
		seen[id] = true
		if m, ok := eligible(row); ok {
			models[id] = m
		}
	}
	return models, seen, nil
}

func (s *gateway) refresh(ctx context.Context) bool {
	c := &s.catalog
	if !c.refreshMu.TryLock() {
		return false
	}
	defer c.refreshMu.Unlock()
	started := s.now()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, catalogURL, nil)
	resp, err := s.send(req)
	var models map[string]model
	var present map[string]bool
	if err == nil {
		defer resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			models, present, _ = parseCatalog(resp.Body)
		}
	}
	if ctx.Err() != nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.models = models
	c.present = present
	if models != nil && s.now().Before(started.Add(maxAge)) {
		if err := c.remember(models); err != nil {
			log.Print("Unable to persist free model history")
		}
	}
	c.expires = started.Add(maxAge)
	for id, until := range c.blocked {
		if !s.now().Before(until) {
			delete(c.blocked, id)
		}
	}
	return models != nil && s.now().Before(c.expires)
}

func (c *catalog) list(now time.Time) ([]model, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.models == nil || !now.Before(c.expires) {
		return nil, false
	}
	result := make([]model, 0, len(c.models))
	for id, m := range c.models {
		if !now.Before(c.blocked[id]) {
			m.APIs = []string{chat, responses}
			result = append(result, m)
		}
	}
	sort.Slice(result, func(i, j int) bool { return result[i].ID < result[j].ID })
	return result, true
}

// Do not silently authorize a historical ID as its replacement.
func (c *catalog) admit(now time.Time, id, path string) int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.models == nil || !now.Before(c.expires) {
		return 503
	}
	m, ok := c.models[id]
	if !ok || now.Before(c.blocked[id]) {
		return 404
	}
	for _, p := range m.APIs {
		if p == path {
			return 200
		}
	}
	return 503
}
