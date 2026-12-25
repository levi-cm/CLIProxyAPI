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
	if category := metadataContinuationCategory(opts); category != "" {
		return category
	}
	root, ok := validJSONText(opts.OriginalRequest)
	if !ok {
		return ""
	}
	return requestContinuationCategory(root)
}

func metadataContinuationCategory(opts cliproxyexecutor.Options) string {
	for _, key := range []string{"turn_state", "previous_response_id", "encrypted_reasoning", "encrypted_content"} {
		if stateValuePresent(opts.Metadata[key]) {
			return "execution_metadata." + key
		}
	}
	return ""
}

func requestContinuationCategory(root string) string {
	if category := responseContinuationCategory(root); category != "" {
		return category
	}
	// Some Responses transports wrap create parameters in response. This is a
	// single protocol envelope, not a recursive walk through application data.
	var envelope [2]string
	jsonFields(root, []string{"type", "response"}, envelope[:])
	if kind := jsonString(envelope[0]); kind == "response.create" || kind == "response.append" {
		return responseContinuationCategory(envelope[1])
	}
	return ""
}

func stateValuePresent(v any) bool { return v != nil && v != "" }

func rawStateValuePresent(raw string) bool { return jsonPresent(raw) && raw != `""` }

var (
	continuationReasoningFields = []string{"encrypted_content", "encrypted_reasoning"}
	continuationRootFields      = []string{"previous_response_id", "conversation_id", "conversation", "turn_state", "encrypted_reasoning", "encrypted_content", "reasoning", "input", "messages"}
	continuationItemFields      = []string{"encrypted_content", "encrypted_reasoning", "type", "role", "content"}
)

func responseContinuationCategory(root string) string {
	var fields [9]string
	jsonFields(root, continuationRootFields, fields[:])
	const states = 6
	var reasoning [2]string
	jsonFields(fields[states], continuationReasoningFields, reasoning[:])
	for i, key := range continuationReasoningFields {
		if rawStateValuePresent(reasoning[i]) {
			return "reasoning." + key
		}
	}
	for i, key := range continuationRootFields[:states] {
		if rawStateValuePresent(fields[i]) {
			return key
		}
	}
	category := ""
	for _, items := range fields[states+1:] {
		forEachJSONElement(items, func(value string) bool {
			var item [5]string
			jsonFields(value, continuationItemFields, item[:])
			if category = continuationItemCategory(item); category != "" {
				return false
			}
			kind, role := jsonString(item[2]), jsonString(item[3])
			if kind == "message" || kind == "" && (role == "assistant" || role == "user") {
				forEachJSONElement(item[4], func(value string) bool {
					var part [5]string
					jsonFields(value, continuationItemFields, part[:])
					category = continuationItemCategory(part)
					return category == ""
				})
			}
			return category == ""
		})
		if category != "" {
			return category
		}
	}
	return ""
}

// continuationItemCategory takes the values of continuationItemFields.
func continuationItemCategory(item [5]string) string {
	switch jsonString(item[2]) {
	case "item_reference":
		return "item_reference"
	case "compaction":
		return "compaction"
	case "reasoning":
		for i, key := range continuationReasoningFields {
			if rawStateValuePresent(item[i]) {
				return "reasoning." + key
			}
		}
	}
	return ""
}

const (
	ownerOnCreditsCode   = "account_policy_owner_on_credits"
	ownerCreditFloorCode = "account_policy_owner_credit_floor"
)

type pinnedCodexAlternativesKey struct{}

// CodexCreditOwnerConflict returns the structured, client-facing refusal for a
// conversation that must restart: its account would spend credits or reached
// its credit floor, or the share kept free on its lent account is reached.
func CodexCreditOwnerConflict(err error) *Error {
	var rejection *Error
	if errors.As(err, &rejection) && rejection != nil && (rejection.Code == ownerOnCreditsCode || rejection.Code == ownerCreditFloorCode || rejection.Code == lentKeptShareCode) {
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

// Codex forwards opaque turn state that belongs to the upstream account, and a
// fork inherits its parent's upstream thread even when its input is plain.
func policyCreditRequestReplayable(ctx context.Context, opts cliproxyexecutor.Options) bool {
	for name, values := range opts.Headers {
		if strings.EqualFold(name, "X-Codex-Turn-State") && len(values) != 0 && values[0] != "" {
			return false
		}
	}
	if fork, _ := opts.Metadata[cliproxyexecutor.IsForkMetadataKey].(bool); fork {
		return false
	}
	if info, ok := cliproxysession.ExtractSessionInfo(opts.Headers, opts.OriginalRequest, opts.Metadata); ok && info.IsFork {
		return false
	}
	return policyRequestReplayable(ctx, opts)
}

// ownerCreditState resolves the owner's quota model like evaluate and returns
// its credit routing state, or "" when credit policy does not apply to it.
func (s *EarliestDeadlineSelector) ownerCreditState(id string, auth *Auth, model string) string {
	if s.policy == nil || id == "" {
		return ""
	}
	settings := s.policy.Settings()
	if !settings.Enabled || !settings.CreditSpending.Enabled {
		return ""
	}
	snapshot, ok := s.policy.Snapshot(id)
	if !ok || snapshot.Identity.CredentialID != id || snapshot.Identity.Provider != "codex" {
		return ""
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
			return ""
		}
		quotaModel = resolveModel(auth, model)
	}
	return accountpolicy.CreditState(snapshot, quotaModel, withLentEmail(settings, auth), s.now()).State
}

func (s *EarliestDeadlineSelector) rejectOwnerCredits(ctx context.Context, provider, model string, opts cliproxyexecutor.Options, owner *Auth, eligible []*Auth, evaluations map[string]accountpolicy.Evaluation) error {
	_, err := s.ownerCreditTarget(ctx, provider, model, opts, owner, eligible, evaluations)
	return err
}

// ownerCreditTarget returns the allowance account that replaces an owner on
// credits for self-contained work, or the refusal for account-bound work.
func (s *EarliestDeadlineSelector) ownerCreditTarget(ctx context.Context, provider, model string, opts cliproxyexecutor.Options, owner *Auth, eligible []*Auth, evaluations map[string]accountpolicy.Evaluation) (*Auth, error) {
	ownerEvaluation := evaluations[owner.ID]
	if owner.Provider != "codex" || !ownerEvaluation.Credits {
		return nil, nil
	}
	pinned := pinnedAuthIDFromMetadata(opts.Metadata)
	// The manager validates transport and model eligibility before passing
	// alternatives to an explicitly pinned selection.
	if ctx != nil && pinned == owner.ID {
		if alternatives, _ := ctx.Value(pinnedCodexAlternativesKey{}).([]*Auth); len(alternatives) != 0 {
			eligible, evaluations, _ = s.evaluate(provider, model, alternatives)
		}
	}
	var target *Auth
	for _, candidate := range eligible {
		if cliproxyexecutor.RequiredUpstreamWebsocket(ctx) && (!cliproxyexecutor.DownstreamWebsocket(ctx) || !authWebsocketsEnabled(candidate)) {
			continue
		}
		if candidate.ID != owner.ID && evaluations[candidate.ID].Lent == nil && hasCodexAllowance(candidate, evaluations[candidate.ID]) && (target == nil || earlierPolicyAuth(candidate, target, evaluations)) {
			target = candidate
		}
	}
	if target == nil {
		return nil, nil
	}
	// Same conditions as the deadline-boundary migration in PickBound.
	parent, _ := opts.Metadata[cliproxyexecutor.ParentSessionIDMetadataKey].(string)
	s.mu.Lock()
	idle := s.idle
	s.mu.Unlock()
	if pinned == "" && parent == "" && s.policy.Settings().Affinity == "deadline_at_boundary" && policyCreditRequestReplayable(ctx, opts) && idle != nil && idle(owner.ID) {
		return target, nil
	}
	s.decision(owner, provider, model, ownerOnCreditsCode, ownerEvaluation, false)
	return nil, &Error{Code: ownerOnCreditsCode, HTTPStatus: http.StatusConflict,
		Message: "This conversation's Codex account has used up its weekly allowance and would now spend credits while another Codex account still has weekly allowance. Account-bound state cannot move, so start a new conversation with a plain-text handoff to continue on the other account."}
}

func (s *EarliestDeadlineSelector) rejectOwnerCreditFloor(ctx context.Context, model string, opts cliproxyexecutor.Options, id string, auth *Auth) error {
	if s.ownerCreditState(id, auth, model) != accountpolicy.CreditStateFloorReached || policyCreditRequestReplayable(ctx, opts) {
		return nil
	}
	s.policy.RecordDecision(accountpolicy.Decision{CredentialID: id, Provider: "codex", Model: model, Reason: ownerCreditFloorCode, At: s.now()})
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
	opts.EnsureMetadata()
	if err := s.restoreDurableBindings(ctx, provider, model, opts, nil, nil); err != nil {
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
	if !ok {
		return nil
	}
	if _, lent := policy.lentLimit(owner.ID); lent {
		if err := policy.lentRefusal(owner.ID, owner, model); err != nil {
			return err
		}
	}
	if !policy.codexCreditPolicyEnabled() {
		return nil
	}
	// Only an owner spending credits or at its floor needs the fleet scan.
	if state := policy.ownerCreditState(owner.ID, owner, model); state != accountpolicy.CreditStateCredits && state != accountpolicy.CreditStateFloorReached {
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
	return policy.rejectOwnerCredits(ctx, "mixed", model, opts, owner, eligible, evaluations)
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
