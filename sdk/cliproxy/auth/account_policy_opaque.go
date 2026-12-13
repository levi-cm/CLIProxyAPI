package auth

import (
	"bytes"
	"encoding/json"
	"sync"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/accountpolicybindings"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/tidwall/gjson"
)

// A client can omit older reasoning from the move and send it again later.
// Only verified output, never a previously unseen input, can establish origin.
// The reader and writer of an active duplex socket run concurrently.
type codexOpaqueHistory struct {
	mu      sync.Mutex
	owner   accountpolicybindings.Owner
	history accountpolicybindings.History
}

func (h *codexOpaqueHistory) restore(owner accountpolicybindings.Owner, history accountpolicybindings.History) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.owner, h.history = owner, history
}

func (h *codexOpaqueHistory) completed(owner accountpolicybindings.Owner) []accountpolicybindings.Fingerprint {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.owner != owner {
		return nil
	}
	return append([]accountpolicybindings.Fingerprint(nil), h.history.Verified...)
}

type opaqueSet map[accountpolicybindings.Fingerprint]bool

func opaqueFingerprint(kind, field string, value any) accountpolicybindings.Fingerprint {
	// Bind the field to its protocol role, including encrypted function args.
	data, _ := json.Marshal([2]any{field, value})
	summary := kind == "compaction" || kind == "compaction_summary" || kind == "context_compaction"
	return accountpolicybindings.NewFingerprint(data, summary)
}

func verifiedOpaque(opts cliproxyexecutor.Options) opaqueSet {
	a := acquisitionOf(opts)
	selection, ok := opts.Metadata[durableBindingSelectionKey].(durableSelection)
	if a == nil || !ok {
		return nil
	}
	verified := make(opaqueSet)
	for _, f := range a.opaque.completed(selection.owner) {
		verified[f] = true
	}
	return verified
}

func (h *codexOpaqueHistory) observe(opts cliproxyexecutor.Options, payload []byte) {
	selection, ok := opts.Metadata[durableBindingSelectionKey].(durableSelection)
	if !ok || !bytes.Contains(payload, []byte("encrypted_")) {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.owner != selection.owner {
		h.owner = selection.owner
		h.history = accountpolicybindings.History{}
	}
	for line := range bytes.SplitSeq(payload, []byte("\n")) {
		raw := bytes.TrimSpace(bytes.TrimPrefix(bytes.TrimSpace(line), []byte("data:")))
		obj := gjson.ParseBytes(raw)
		switch obj.Get("type").String() {
		case "response.output_item.done":
			h.observeItem(obj.Get("item"))
		case "response.done", "response.completed":
			obj.Get("response.output").ForEach(func(_, item gjson.Result) bool { h.observeItem(item); return true })
		default:
			obj.Get("output").ForEach(func(_, item gjson.Result) bool { h.observeItem(item); return true })
		}
	}
}

func (h *codexOpaqueHistory) observeItem(item gjson.Result) {
	for _, name := range []string{"encrypted_content", "encrypted_reasoning", "encrypted_function_args"} {
		v := item.Get(name)
		if v.Type == gjson.String && v.Str != "" || v.IsArray() {
			h.history.Add(opaqueFingerprint(item.Get("type").String(), name, v.Value()))
		}
	}
	for _, name := range []string{"content", "output"} {
		if parts := item.Get(name); parts.IsArray() {
			parts.ForEach(func(_, p gjson.Result) bool { h.observeItem(p); return true })
		}
	}
}

// ProjectCodexInput runs after translation and reasoning replay, before user
// payload configuration. A duplex follow-up may refer to its own response.
func ProjectCodexInput(opts cliproxyexecutor.Options, body []byte) ([]byte, error) {
	a := acquisitionOf(opts)
	if a == nil || !a.moving && !a.visible {
		return body, nil
	}
	return visibleCodexPayload(body, cliproxyexecutor.DownstreamWebsocket(a.ctx), verifiedOpaque(opts))
}

// A steered socket can carry several responses. Only output from a response
// that actually completes can authorize replay. Match the executor's bounded
// response window and ignore late completions for retired IDs.
type duplexOpaqueResponses map[string]*codexOpaqueHistory

func (pending duplexOpaqueResponses) observe(h *codexOpaqueHistory, opts cliproxyexecutor.Options, payload []byte, completed, incomplete bool) bool {
	kind := gjson.GetBytes(payload, "type").String()
	switch kind {
	case "response.created", "response.output_item.done", "response.completed", "response.done",
		"response.failed", "response.incomplete", "response.cancelled", "response.canceled", "error":
	default:
		// In particular, a rejected steer does not end its parent response.
		return false
	}
	id := gjson.GetBytes(payload, "response.id").String()
	if id == "" {
		id = gjson.GetBytes(payload, "response_id").String()
	}
	if kind == "response.created" {
		if id != "" && !incomplete && len(pending) < 16 && pending[id] == nil {
			pending[id] = &codexOpaqueHistory{}
		}
		return false
	}
	// Upstream often omits response_id on output_item.done. Only associate
	// such an item when exactly one response is active.
	if id == "" && len(pending) == 1 && (kind == "response.output_item.done" || incomplete && kind != "error") {
		for active := range pending {
			id = active
		}
	}
	turn := pending[id]
	if turn == nil {
		return false
	}
	if incomplete {
		delete(pending, id)
		return false
	}
	turn.observe(opts, payload)
	if !completed || kind != "response.completed" && kind != "response.done" {
		return false
	}
	delete(pending, id)
	selection, ok := opts.Metadata[durableBindingSelectionKey].(durableSelection)
	if !ok {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.owner != selection.owner {
		h.owner = selection.owner
		h.history = accountpolicybindings.History{}
	}
	for _, fp := range turn.history.Verified {
		h.history.Add(fp)
	}
	return true
}
