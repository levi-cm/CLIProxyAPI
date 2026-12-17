//go:build linux

package main

import (
	"fmt"
	"io"
	"log"
	"net/http"
	"slices"
	"time"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

type selection struct {
	requested, served, upstream     string
	trainingAdded, retentionChanged bool
}

// A cooldown, a spelling mistake, and a model that still exists but has
// acquired a price are not retirements.
func (c *catalog) selectModel(now time.Time, requested, path string) (selection, int) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.models == nil || !now.Before(c.expires) {
		return selection{}, 503
	}
	selected := selection{requested: requested}
	if c.present[requested] {
		m, ok := c.models[requested]
		if !ok || now.Before(c.blocked[requested]) {
			return selection{}, 404
		}
		selected.served = m.ID
		selected.upstream = m.APIs[0]
		if slices.Contains(m.APIs, path) {
			selected.upstream = path
		}
		return selected, 200
	}
	prior, known := c.known[requested]
	if !known {
		return selection{}, 404
	}
	// Stable tie-breaking avoids bouncing between providers across turns.
	best := 100
	for id, m := range c.models {
		if now.Before(c.blocked[id]) || !validModelID.MatchString(id) {
			continue
		}
		score := 0
		upstream := path
		if !slices.Contains(m.APIs, path) {
			score += 4
			upstream = m.APIs[0]
		}
		if m.Training {
			score += 2
		}
		if !m.ZDR {
			score++
		}
		if score < best || score == best && id < selected.served {
			best = score
			selected.served = id
			selected.upstream = upstream
			selected.trainingAdded = !prior.Training && m.Training
			selected.retentionChanged = prior.ZDR && !m.ZDR
		}
	}
	if selected.served == "" {
		return selection{}, 503
	}
	return selected, 200
}

func (sel selection) switched() bool { return sel.requested != sel.served }

// Provider references and encrypted reasoning cannot be moved to another
// model. Require a stateless transcript instead.
func portable(body []byte) bool {
	if gjson.GetBytes(body, "previous_response_id").String() != "" {
		return false
	}
	for _, path := range []string{"input", "messages"} {
		items := gjson.GetBytes(body, path)
		if !items.IsArray() {
			continue
		}
		ok := true
		items.ForEach(func(_, item gjson.Result) bool {
			if item.Get("type").String() == "item_reference" || item.Get("encrypted_content").String() != "" || item.Get("reasoning_details").Exists() {
				ok = false
			}
			return ok
		})
		if !ok {
			return false
		}
	}
	return true
}

func (sel selection) rewrite(body []byte) ([]byte, error) {
	if !sel.switched() {
		return body, nil
	}
	if !portable(body) {
		return nil, errFormat
	}
	out, err := sjson.SetBytes(body, "model", sel.served)
	if err != nil || requestModel(out) != sel.served {
		return nil, errFormat
	}
	return out, nil
}

// Only retry a response that explicitly rejected the model before generation.
// An endpoint or previous_response_id 404 must never replay a request.
func missingModel(resp *http.Response) bool {
	if resp.StatusCode != 404 && resp.StatusCode != 410 {
		return false
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 16<<10))
	if err != nil || !gjson.ValidBytes(data) {
		return false
	}
	switch gjson.GetBytes(data, "error.code").String() {
	case "model_not_found", "model_deprecated", "model_removed", "model_retired":
		return true
	}
	return false
}

func (sel selection) warn(h http.Header) string {
	if !sel.switched() {
		return ""
	}
	warning := fmt.Sprintf("Model %s is no longer available. Using %s instead.", sel.requested, sel.served)
	if sel.trainingAdded {
		warning += " The replacement may use requests for training."
	}
	if sel.retentionChanged {
		warning += " The replacement does not guarantee zero data retention."
	}
	h.Set("X-OpenCode-Requested-Model", sel.requested)
	h.Set("X-OpenCode-Served-Model", sel.served)
	h.Set("X-OpenCode-Warning", warning)
	log.Printf("WARNING %s", warning)
	return warning
}
