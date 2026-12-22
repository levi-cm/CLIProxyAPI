package auth

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/accountpolicybindings"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/session"
)

type socketOwnerKey struct{}

// WithCodexSocketOwner distinguishes the handler's remembered transport from
// an explicit caller pin. Only a fresh full create may leave this socket.
func WithCodexSocketOwner(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, socketOwnerKey{}, id)
}

type fullInputRequired struct{}

func (*fullInputRequired) Error() string {
	return `{"error":{"code":"previous_response_not_found","param":"previous_response_id","type":"invalid_request_error","message":"Resend the full conversation input without previous_response_id or server-only references."}}`
}
func (*fullInputRequired) StatusCode() int       { return http.StatusBadRequest }
func (*fullInputRequired) IsRequestScoped() bool { return true }

func ownershipRefusal(code string) bool {
	switch code {
	case ownerOnCreditsCode, ownerCreditFloorCode, "unsafe_affinity_unavailable", "account_policy_owner_unknown", "account_policy_owner_mismatch", "account_policy_owner_conflict", "account_policy_client_unknown":
		return true
	}
	return false
}

func (a *policyAcquisition) canMove(ctx context.Context, opts cliproxyexecutor.Options) bool {
	if a.moving {
		return false
	}
	pin := pinnedAuthIDFromMetadata(opts.Metadata)
	if pin == "" {
		return true
	}
	socketID, _ := ctx.Value(socketOwnerKey{}).(string)
	return cliproxyexecutor.DownstreamWebsocket(ctx) && pin == socketID
}

// Only the failed acquisition is restarted. Selection still goes through the
// manager's model, route, transport, hold and forced-account filters.
func (a *policyAcquisition) move(ctx context.Context, req *cliproxyexecutor.Request, opts *cliproxyexecutor.Options) (bool, error) {
	if !a.canMove(ctx, *opts) {
		return false, nil
	}
	if cliproxyexecutor.RequiredUpstreamWebsocket(ctx) {
		return false, &fullInputRequired{}
	}
	clean, options, err := visibleCodexRequest(*req, *opts, false)
	if err != nil {
		return false, err
	}
	// A socket pin can fail before the selector reads its binding. Recover
	// only the original socket's CAS expectation, never a competing writer.
	if pin := pinnedAuthIDFromMetadata(opts.Metadata); pin != "" && a.expected == nil {
		primary, _ := extractExplicitSessionIDs(opts.Headers, opts.OriginalRequest, opts.Metadata)
		if store := a.selector.durableStore(); store != nil && primary != "" && policyClientScope(*opts) != "" {
			key := accountpolicybindings.NewKey(policyClientScope(*opts), "codex", session.BoundSessionIdentity(primary), canonicalModelKey(a.model))
			owner, found, errLookup := store.Lookup(key)
			if errLookup != nil {
				return false, policyBlock{reason: "binding_state_unavailable"}.failure(a.selector.now())
			}
			if found && owner.CredentialID == pin {
				a.expected = &owner
			}
		}
	}
	delete(options.Metadata, cliproxyexecutor.PinnedAuthMetadataKey)
	*req, *opts = clean, options
	a.owner = ""
	a.moving = true
	return true, nil
}

func acquisitionOf(opts cliproxyexecutor.Options) *policyAcquisition {
	a, _ := opts.PolicyAcquisition.(*policyAcquisition)
	return a
}

// A moved request ranks without consulting or speculatively changing affinity.
// Remember only the original CAS expectation and the selected credential.
func (s *EarliestDeadlineSelector) pickVisible(ctx context.Context, provider, model string, opts cliproxyexecutor.Options, auths []*Auth, a *policyAcquisition) (*Auth, error) {
	verified := make([]*Auth, 0, len(auths))
	for _, candidate := range auths {
		if s.verifiedMoveTarget(candidate) {
			verified = append(verified, candidate)
		}
	}
	if len(verified) == 0 {
		return nil, &Error{Code: "account_policy_unavailable", HTTPStatus: http.StatusServiceUnavailable, Message: "no verified Codex account for continuation"}
	}
	selected, err := (&deadlineRankingSelector{owner: s}).Pick(ctx, provider, model, opts, verified)
	if err != nil || selected == nil {
		return nil, err
	}
	if selected.Provider != "codex" {
		return nil, &fullInputRequired{}
	}
	opts.Metadata[durableBindingExpectedKey] = a.expected
	s.captureDurableBinding(provider, model, opts, selected)
	return selected, nil
}

// A credential file can be replaced under the same ID. Do not rank the
// replacement using the previous account's allowance or credit balance.
func (s *EarliestDeadlineSelector) verifiedMoveTarget(candidate *Auth) bool {
	owner, valid := durableOwner(candidate)
	if !valid {
		return false
	}
	snapshot, ok := s.policy.Snapshot(candidate.ID)
	return ok && snapshot.Identity.Provider == "codex" && snapshot.Identity.CredentialID == owner.CredentialID &&
		snapshot.Identity.AccountID == owner.AccountID && snapshot.Identity.WorkspaceID == owner.WorkspaceID
}

func cleanCodexFields(obj map[string]any) {
	for key := range obj {
		switch strings.ToLower(key) {
		case "encrypted_content", "encrypted_reasoning", "encrypted_function_args", "internal_chat_message_metadata_passthrough", "previous_response_id", "turn_state", "x-codex-turn-state", "x-codex-routing-hint", "conversation_id", "conversation", "parent_response_id":
			delete(obj, key)
		}
	}
}

// Inspect protocol envelopes and items, never JSON strings, tool arguments,
// tool schemas or application data inside a function output.
func visibleItems(items []any) ([]any, error) { return projectItems(items, nil) }

func projectItems(items []any, verified opaqueSet) ([]any, error) {
	kept := items[:0]
outer:
	for _, value := range items {
		item, ok := value.(map[string]any)
		if !ok {
			kept = append(kept, value)
			continue
		}
		kind, _ := item["type"].(string)
		trusted := map[string]any{}
		for _, field := range []string{"encrypted_content", "encrypted_reasoning", "encrypted_function_args"} {
			if v := item[field]; v != nil && verified != nil && verified[opaqueFingerprint(kind, field, v)] {
				trusted[field] = v
			}
		}
		switch kind {
		case "item_reference":
			return nil, &fullInputRequired{}
		case "thinking", "redacted_thinking":
			// Claude thinking signatures translate into Codex encrypted_content.
			continue
		case "compaction", "context_compaction", "compaction_summary", "encrypted_reasoning", "encrypted_content":
			if trusted["encrypted_content"] == nil && trusted["encrypted_reasoning"] == nil {
				continue
			}
		case "reasoning":
			if item["encrypted_content"] != nil && trusted["encrypted_content"] == nil || item["encrypted_reasoning"] != nil && trusted["encrypted_reasoning"] == nil {
				continue
			}
		}
		if item["file_id"] != nil || item["container_id"] != nil {
			return nil, &fullInputRequired{}
		}
		cleanCodexFields(item)
		for key, val := range trusted {
			item[key] = val
		}
		// Provider item identifiers and tool call identifiers have different scope.
		if kind != "tool_use" && kind != "server_tool_use" {
			delete(item, "id")
		}
		// Codex also accepts typed content arrays in tool outputs. Plain
		// output strings and JSON encoded inside them remain verbatim.
		for _, field := range []string{"content", "output"} {
			parts, ok := item[field].([]any)
			if !ok {
				continue
			}
			clean, err := projectItems(parts, verified)
			if err == nil && len(parts) > 0 && len(clean) == 0 && field == "content" && item["role"] == "assistant" && kind == "" {
				continue outer
			}
			if err != nil || len(parts) != 0 && len(clean) == 0 {
				return nil, &fullInputRequired{}
			}
			item[field] = clean
		}
		kept = append(kept, item)
	}
	return kept, nil
}

func visibleCodexPayload(raw []byte, allowDelta bool, verified opaqueSet) ([]byte, error) {
	var root map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if !json.Valid(raw) || dec.Decode(&root) != nil || root == nil {
		return nil, &fullInputRequired{}
	}
	body := root
	if wrapped, ok := root["response"].(map[string]any); ok {
		body = wrapped
	}
	hasInput := false
	for _, obj := range []map[string]any{root, body} {
		previous := obj["previous_response_id"]
		if !allowDelta && (stateValuePresent(previous) || obj["type"] == "response.append" || obj["type"] == "response.steer") {
			return nil, &fullInputRequired{}
		}
		cleanCodexFields(obj)
		if allowDelta && stateValuePresent(previous) {
			obj["previous_response_id"] = previous
			hasInput = true
		}
		for _, field := range []string{"reasoning", "client_metadata", "metadata"} {
			if fields, ok := obj[field].(map[string]any); ok {
				cleanCodexFields(fields)
			}
		}
		for _, key := range []string{"input", "messages"} {
			switch input := obj[key].(type) {
			case []any:
				items, err := projectItems(input, verified)
				if err != nil {
					return nil, err
				}
				obj[key] = items
				hasInput = hasInput || len(items) > 0
			case string:
				hasInput = hasInput || strings.TrimSpace(input) != ""
			}
		}
		if _, ok := root["response"].(map[string]any); !ok {
			break
		}
	}
	if !hasInput {
		return nil, &fullInputRequired{}
	}
	return json.Marshal(root)
}

func visibleCodexRequest(req cliproxyexecutor.Request, opts cliproxyexecutor.Options, allowDelta bool) (cliproxyexecutor.Request, cliproxyexecutor.Options, error) {
	if !allowDelta && stateValuePresent(opts.Metadata["previous_response_id"]) {
		return req, opts, &fullInputRequired{}
	}
	raw := req.Payload
	if len(raw) == 0 {
		raw = opts.OriginalRequest
	}
	var verified opaqueSet
	if a := acquisitionOf(opts); a != nil && a.visible && !a.moving {
		verified = verifiedOpaque(opts)
	}
	clean, err := visibleCodexPayload(raw, allowDelta, verified)
	if err != nil {
		return req, opts, err
	}
	original := clean
	if len(opts.OriginalRequest) != 0 && !bytes.Equal(raw, opts.OriginalRequest) {
		original, err = visibleCodexPayload(opts.OriginalRequest, allowDelta, verified)
		if err != nil {
			return req, opts, err
		}
	}
	req.Payload, opts.OriginalRequest = clean, original
	opts.Headers = opts.Headers.Clone()
	if opts.Headers == nil {
		opts.Headers = make(http.Header)
	}
	for name := range opts.Headers {
		switch strings.ToLower(name) {
		case "x-codex-turn-state", "x-codex-routing-hint", "conversation_id", "conversation-id", "previous-response-id":
			delete(opts.Headers, name)
		}
	}
	opts.Metadata = cloneRequestMetadata(opts.Metadata)
	cleanCodexFields(opts.Metadata)
	if req.Metadata != nil {
		req.Metadata = cloneRequestMetadata(req.Metadata)
		cleanCodexFields(req.Metadata)
	}
	return req, opts, nil
}

// CodexSocketInput applies the same visible-history restriction to business
// frames on an already authenticated duplex socket. Authorization precedes
// this step and the executor still applies payload rules exactly once.
func CodexSocketInput(opts cliproxyexecutor.Options, frame []byte) ([]byte, error) {
	a := acquisitionOf(opts)
	if a == nil || !a.moving && !a.visible {
		return frame, nil
	}
	return visibleCodexPayload(frame, true, verifiedOpaque(opts))
}

// A request is never an ownership write until its upstream completion has
// been validated. Avoid caching fork aliases or updating a parent on a move.
func (s *EarliestDeadlineSelector) commitVisible(result Result, a *policyAcquisition) {
	if !result.Success || !result.CompletedResponse || result.SkipQuotaObservation || result.Provider != "codex" || a.ctx.Err() != nil {
		return
	}
	selection, ok := result.Options.Metadata[durableBindingSelectionKey].(durableSelection)
	if !ok || selection.owner.CredentialID != result.AuthID {
		return
	}
	s.moveMu.Lock()
	defer s.moveMu.Unlock()
	if a.published || !s.persistDurableBinding(result) {
		return
	}
	a.published = true
	key := policyBindingKey("mixed", a.model, result.Options)
	if key == "" {
		return
	}
	s.mu.Lock()
	s.bindings[key] = policyBinding{authID: result.AuthID, epoch: selection.epoch, account: selection.owner.AccountID, workspace: selection.owner.WorkspaceID, seen: s.now()}
	s.mu.Unlock()
	s.affinity.cache.Set(key, result.AuthID)
}

// Reapply the projection after request interceptors but before translation,
// executor payload rules and framing. Both sources must agree about ownership.
func protectVisibleRequest(provider string, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Request, cliproxyexecutor.Options, error) {
	a := acquisitionOf(opts)
	if provider != "codex" || a == nil || !a.moving && !a.visible {
		return req, opts, nil
	}
	return visibleCodexRequest(req, opts, !a.moving && cliproxyexecutor.DownstreamWebsocket(a.ctx))
}
