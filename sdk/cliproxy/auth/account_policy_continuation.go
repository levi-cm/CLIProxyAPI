package auth

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/accountpolicy"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	cliproxysession "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/session"
	log "github.com/sirupsen/logrus"
)

// Session identifiers alone do not imply stateful input. Inspect protocol fields,
// never arbitrary tool schemas, tool outputs, metadata, or JSON inside text.
func policyRequestHasLocalState(opts cliproxyexecutor.Options) bool {
	return policyContinuationCategory(opts) != ""
}

func policyContinuationCategory(opts cliproxyexecutor.Options) string {
	for _, key := range []string{"turn_state", "previous_response_id", "encrypted_reasoning", "encrypted_content"} {
		if stateValuePresent(opts.Metadata[key]) {
			return "execution_metadata." + key
		}
	}
	var root map[string]any
	if json.Unmarshal(opts.OriginalRequest, &root) != nil {
		return ""
	}
	if category := responseContinuationCategory(root); category != "" {
		return category
	}
	// Some Responses transports wrap create parameters in response. This is a
	// single protocol envelope, not a recursive walk through application data.
	if kind, _ := root["type"].(string); kind == "response.create" || kind == "response.append" {
		if response, ok := root["response"].(map[string]any); ok {
			return responseContinuationCategory(response)
		}
	}
	return ""
}

func stateValuePresent(v any) bool { return v != nil && v != "" }

func responseContinuationCategory(root map[string]any) string {
	if reasoning, ok := root["reasoning"].(map[string]any); ok {
		for _, key := range []string{"encrypted_content", "encrypted_reasoning"} {
			if stateValuePresent(reasoning[key]) {
				return "reasoning." + key
			}
		}
	}

	for _, key := range []string{"previous_response_id", "conversation_id", "conversation", "turn_state", "encrypted_reasoning", "encrypted_content"} {
		if stateValuePresent(root[key]) {
			return key
		}
	}
	for _, key := range []string{"input", "messages"} {
		items, _ := root[key].([]any)
		for _, value := range items {
			item, ok := value.(map[string]any)
			if !ok {
				continue
			}
			if category := continuationItemCategory(item); category != "" {
				return category
			}
			kind, _ := item["type"].(string)
			role, _ := item["role"].(string)
			if kind == "message" || kind == "" && (role == "assistant" || role == "user") {
				content, _ := item["content"].([]any)
				for _, part := range content {
					if obj, ok := part.(map[string]any); ok {
						if category := continuationItemCategory(obj); category != "" {
							return category
						}
					}
				}
			}
		}
	}
	return ""
}

func continuationItemCategory(item map[string]any) string {
	kind, _ := item["type"].(string)
	switch kind {
	case "item_reference", "compaction":
		return kind
	case "reasoning":
		for _, key := range []string{"encrypted_content", "encrypted_reasoning"} {
			if stateValuePresent(item[key]) {
				return "reasoning." + key
			}
		}
	}
	return ""
}

const (
	ownerOnCreditsCode   = "account_policy_owner_on_credits"
	ownerCreditFloorCode = "account_policy_owner_credit_floor"
	creditMigrationKey   = "account_policy_credit_migration"
)

type pinnedCodexAlternativesKey struct{}

// CodexCreditOwnerConflict returns the structured, client-facing credit refusal.
func CodexCreditOwnerConflict(err error) *Error {
	var rejection *Error
	if errors.As(err, &rejection) && rejection != nil && (rejection.Code == ownerOnCreditsCode || rejection.Code == ownerCreditFloorCode) {
		return rejection
	}
	return nil
}

// Read settings outside the manager lock. Observation can call back into the
// manager while holding the policy lock.
func (s *EarliestDeadlineSelector) codexCreditPolicyEnabled() bool {
	if s.policy == nil {
		return false
	}
	settings := s.policy.Settings()
	return settings.Enabled && settings.CreditSpending.Enabled
}

// Codex forwards opaque turn state that belongs to the upstream account.
func policyCreditRequestReplayable(ctx context.Context, opts cliproxyexecutor.Options) bool {
	for name, values := range opts.Headers {
		if strings.EqualFold(name, "X-Codex-Turn-State") && len(values) != 0 && values[0] != "" {
			return false
		}
	}
	return policyRequestReplayable(ctx, opts)
}

func (s *EarliestDeadlineSelector) avoidOwnerCredits(ctx context.Context, provider, model string, opts cliproxyexecutor.Options, owner *Auth, eligible []*Auth, evaluations map[string]accountpolicy.Evaluation) (*Auth, error) {
	if owner.Provider != "codex" || !evaluations[owner.ID].Credits {
		return nil, nil
	}
	ownerEvaluation := evaluations[owner.ID]
	// The manager validates transport and model eligibility before passing
	// alternatives to an explicitly pinned selection.
	if ctx != nil && pinnedAuthIDFromMetadata(opts.Metadata) == owner.ID {
		if alternatives, _ := ctx.Value(pinnedCodexAlternativesKey{}).([]*Auth); len(alternatives) != 0 {
			eligible, evaluations, _ = s.evaluate(provider, model, alternatives)
		}
	}
	var best *Auth
	for _, candidate := range eligible {
		if cliproxyexecutor.RequiredUpstreamWebsocket(ctx) && (!cliproxyexecutor.DownstreamWebsocket(ctx) || !authWebsocketsEnabled(candidate)) {
			continue
		}
		if candidate.ID != owner.ID && hasCodexAllowance(candidate, evaluations[candidate.ID]) &&
			(best == nil || earlierPolicyAuth(candidate, best, evaluations)) {
			best = candidate
		}
	}
	if best == nil {
		return nil, nil
	}
	if !policyCreditRequestReplayable(ctx, opts) {
		s.decision(owner, provider, model, ownerOnCreditsCode, ownerEvaluation, false)
		return nil, &Error{Code: ownerOnCreditsCode, HTTPStatus: http.StatusConflict,
			Message: "This conversation's Codex account has used up its weekly allowance and would now spend credits while another Codex account still has weekly allowance. Account-bound state cannot move, so start a new conversation with a plain-text handoff to continue on the other account."}
	}
	if opts.Metadata != nil {
		opts.Metadata[creditMigrationKey] = &creditMigration{from: owner.ID, to: best.ID}
	}
	s.decision(best, provider, model, "credit_avoidance_migration_from_"+owner.ID, evaluations[best.ID], false)
	return best, nil
}

func (s *EarliestDeadlineSelector) rejectOwnerCreditFloor(ctx context.Context, model string, opts cliproxyexecutor.Options, id string, auth *Auth) error {
	settings := s.policy.Settings()
	if !settings.Enabled || !settings.CreditSpending.Enabled || id == "" || policyCreditRequestReplayable(ctx, opts) {
		return nil
	}
	snapshot, ok := s.policy.Snapshot(id)
	if !ok || snapshot.Identity.CredentialID != id || snapshot.Identity.Provider != "codex" {
		return nil
	}
	s.mu.Lock()
	resolveModel, resolveAuth := s.modelResolver, s.bindingAuth
	s.mu.Unlock()
	quotaModel := canonicalModelKey(model)
	if resolveModel != nil {
		if auth == nil && resolveAuth != nil {
			auth, _ = resolveAuth(id)
		}
		if auth == nil || auth.Provider != "codex" {
			return nil
		}
		quotaModel = resolveModel(auth, model)
	}
	now := s.now()
	if accountpolicy.CreditState(snapshot, quotaModel, settings, now).State != accountpolicy.CreditStateFloorReached {
		return nil
	}
	s.policy.RecordDecision(accountpolicy.Decision{CredentialID: id, Provider: "codex", Model: model, Reason: ownerCreditFloorCode, At: now})
	return &Error{Code: ownerCreditFloorCode, HTTPStatus: http.StatusConflict,
		Message: "This conversation's Codex account has used up its weekly allowance and reached its protected credit floor. Account-bound state cannot move, so start a new conversation with a plain-text handoff to continue on another account."}
}

// Availability can fail before the affinity selector gets to examine the owner.
func (s *EarliestDeadlineSelector) unavailableOwnerCreditFloor(ctx context.Context, provider, model string, opts cliproxyexecutor.Options) error {
	if provider != "codex" && provider != "mixed" {
		return nil
	}
	settings := s.policy.Settings()
	if !settings.Enabled || !settings.CreditSpending.Enabled || policyCreditRequestReplayable(ctx, opts) {
		return nil
	}
	if pinned := pinnedAuthIDFromMetadata(opts.Metadata); pinned != "" {
		return s.rejectOwnerCreditFloor(ctx, model, opts, pinned, nil)
	}
	if policyClientScope(opts) == "" {
		return nil
	}
	if err := s.restoreDurableBindings(ctx, provider, model, opts, nil); err != nil {
		if rejection := CodexCreditOwnerConflict(err); rejection != nil {
			return rejection
		}
		return nil
	}
	if _, err := s.recoverOtherModelOwner(ctx, provider, model, opts, nil, true); err != nil {
		return err
	}
	primary, parent := extractExplicitSessionIDs(opts.Headers, opts.OriginalRequest, opts.Metadata)
	if primary == "" {
		matcher := s.affinity.matcher
		if namespace := lcpAffinityNamespace(provider, model, opts.Metadata); matcher != nil && namespace != "" {
			turns := cliproxysession.ExtractCanonicalTurns(opts.SourceFormat, opts.OriginalRequest)
			fingerprints, minPrefix, tail, env := matcher.PrepareExt(turns)
			if match, ok := matcher.MatchFingerprintsWithContext(namespace, fingerprints, tail, env, minPrefix); ok {
				return s.rejectOwnerCreditFloor(ctx, model, opts, match.AuthID, nil)
			}
		}
		primary, parent = extractSessionIDs(opts.Headers, opts.OriginalRequest, opts.Metadata)
		if primary == "" {
			primary = CanonicalSessionID(opts.Headers, opts.OriginalRequest, opts.Metadata)
		}
	}
	for _, id := range []string{primary, parent} {
		if id == "" {
			continue
		}
		key := policyAffinityNamespace(provider, opts) + "::" + cliproxysession.BoundSessionIdentity(id) + "::" + canonicalModelKey(model)
		if owner, ok := s.affinity.cache.Get(key); ok {
			return s.rejectOwnerCreditFloor(ctx, model, opts, owner, nil)
		}
	}
	return nil
}

// Native duplex follow-ups are written on the existing upstream connection.
// Recheck the live owner before admitting each new frame on that connection.
func (m *Manager) withCodexDuplexCreditPolicy(ctx context.Context, model string, opts cliproxyexecutor.Options, owner *Auth) context.Context {
	opts.Metadata = cloneRequestMetadata(opts.Metadata)
	return cliproxyexecutor.WithWebsocketTurnAuthorizer(ctx, func(frame []byte) ([]byte, error) {
		reply, err := cliproxyexecutor.AuthorizeWebsocketTurn(ctx, frame)
		if len(reply) != 0 || err != nil {
			return reply, err
		}
		turn := opts
		turn.OriginalRequest = frame
		err = m.codexDuplexCreditConflict(ctx, model, turn, owner)
		if refusal := CodexCreditOwnerConflict(err); refusal != nil {
			logPolicyRejection(ctx, model, turn, refusal)
			return json.Marshal(map[string]any{
				"type": "error", "status": refusal.HTTPStatus,
				"error": map[string]string{"type": "invalid_request_error", "code": refusal.Code, "message": refusal.Message},
			})
		}
		return nil, err
	})
}

func (m *Manager) codexDuplexCreditConflict(ctx context.Context, model string, opts cliproxyexecutor.Options, owner *Auth) error {
	policy, ok := m.Selector().(*EarliestDeadlineSelector)
	if !ok || !policy.codexCreditPolicyEnabled() {
		return nil
	}
	m.mu.RLock()
	current := m.auths[owner.ID]
	if m.selector != policy || current == nil || current.Provider != "codex" || current.RegistrationEpoch != owner.RegistrationEpoch {
		m.mu.RUnlock()
		return nil
	}
	available := m.codexCreditAlternativesLocked(ctx, model, owner.ID, opts, nil, policy.now())
	available = append(available, current.Clone())
	m.mu.RUnlock()

	if err := policy.rejectOwnerCreditFloor(ctx, model, opts, owner.ID, owner); err != nil {
		return err
	}
	eligible, evaluations, _ := policy.evaluate("mixed", model, available)
	_, err := policy.avoidOwnerCredits(ctx, "mixed", model, opts, owner, eligible, evaluations)
	return err
}

func policyDiagnosticHash(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:16])
}

func logPolicyRejection(ctx context.Context, model string, opts cliproxyexecutor.Options, err error) {
	var rejection *Error
	if !errors.As(err, &rejection) || !strings.HasPrefix(rejection.Code, "account_policy_") && rejection.Code != "unsafe_affinity_unavailable" {
		return
	}
	session, _ := extractExplicitSessionIDs(opts.Headers, opts.OriginalRequest, opts.Metadata)
	lookup, _ := opts.Metadata["account_policy_binding_lookup"].(string)
	switch lookup {
	case "hit", "miss", "error", "unavailable", "session_hit", "session_conflict":
	default:
		lookup = "not_attempted"
	}
	trace := logging.GetRequestID(ctx)
	if len(trace) > 128 {
		trace = policyDiagnosticHash(trace)
	}
	// All fields have fixed categories or bounded identities. No request body,
	// continuation contents or raw caller/session identifiers reach this log.
	canonical := canonicalModelKey(model)
	if len(canonical) > 128 {
		canonical = policyDiagnosticHash(canonical)
	}
	log.WithFields(log.Fields{"component": "account-policy-rejection", "trace_id": trace, "classification": rejection.Code, "session_hash": policyDiagnosticHash(policyClientScope(opts) + "\x00" + session), "model": canonical, "binding_lookup": lookup, "continuation": policyContinuationCategory(opts)}).Warn("conversation ownership rejected")
}
