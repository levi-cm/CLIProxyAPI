package management

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/accountpolicy"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func (h *Handler) SetAccountPolicy(service *accountpolicy.Service) {
	if h == nil {
		return
	}
	h.mu.Lock()
	h.accountPolicy = service
	h.mu.Unlock()
}

// SetAccountPolicySettingsValidator preserves lifecycle ownership constraints
// when an operator enables or changes the policy through the management API.
func (h *Handler) SetAccountPolicySettingsValidator(validate func(accountpolicy.Settings) error) {
	if h == nil {
		return
	}
	h.mu.Lock()
	h.accountPolicyValidator = validate
	h.mu.Unlock()
}

// AccountPolicyMiddleware uses the existing management authentication and its
// remote-access restrictions, with the policy API's stable error envelope.
func (h *Handler) AccountPolicyMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		key := c.GetHeader("X-Management-Key")
		if authorization := c.GetHeader("Authorization"); authorization != "" {
			parts := strings.SplitN(authorization, " ", 2)
			if len(parts) == 2 && strings.EqualFold(parts[0], "bearer") {
				key = parts[1]
			} else {
				key = authorization
			}
		}
		ip := c.ClientIP()
		allowed, status, _ := h.AuthenticateManagementKey(ip, ip == "127.0.0.1" || ip == "::1", key)
		if !allowed {
			code := "unauthorized"
			if status == http.StatusForbidden {
				code = "forbidden"
			}
			policyFailure(c, status, code, "Management access denied.")
			return
		}
		c.Next()
	}
}

func policyFailure(c *gin.Context, status int, code, message string) {
	c.AbortWithStatusJSON(status, gin.H{"error": gin.H{"code": code, "message": message}})
}

func policyError(c *gin.Context, err error) {
	var e *accountpolicy.Error
	if errors.As(err, &e) {
		status, message := http.StatusConflict, "Account policy operation cannot proceed."
		switch e.Code {
		case "automation_required":
			message = "Automatic reset redemption is permanently enabled and cannot be disabled."
		case "invalid_settings", "invalid_schedule":
			status, message = http.StatusBadRequest, "Invalid account policy settings or schedule."
		case "unknown_account", "unknown_credit", "unknown_schedule":
			status, message = http.StatusNotFound, "The selected account, credit, or schedule is unavailable."
		case "disabled":
			status, message = http.StatusServiceUnavailable, "Account policy is disabled."
		case "read_only":
			status, message = http.StatusForbidden, "This account policy instance is read only."
		case "persistence":
			status, message = http.StatusInternalServerError, "Account policy state could not be saved."
		case "provider_error", "identity_mismatch":
			status, message = http.StatusBadGateway, "Provider evidence could not be verified."
		}
		policyFailure(c, status, e.Code, message)
		return
	}
	policyFailure(c, http.StatusInternalServerError, "provider_error", "Account policy operation failed.")
}

func (h *Handler) policyService(c *gin.Context) *accountpolicy.Service {
	h.mu.Lock()
	service := h.accountPolicy
	h.mu.Unlock()
	if service == nil {
		policyFailure(c, http.StatusServiceUnavailable, "unavailable", "Account policy service is unavailable.")
	}
	return service
}

func decodePolicyJSON(c *gin.Context, destination any) bool {
	reader := http.MaxBytesReader(c.Writer, c.Request.Body, 64<<10)
	decoder := json.NewDecoder(reader)
	var raw json.RawMessage
	if err := decoder.Decode(&raw); err != nil || len(bytes.TrimSpace(raw)) == 0 || bytes.TrimSpace(raw)[0] != '{' {
		policyFailure(c, http.StatusBadRequest, "invalid_request", "Expected a valid JSON object with supported fields.")
		return false
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		policyFailure(c, http.StatusBadRequest, "invalid_request", "Expected exactly one JSON object.")
		return false
	}
	strict := json.NewDecoder(bytes.NewReader(raw))
	strict.DisallowUnknownFields()
	if err := strict.Decode(destination); err != nil {
		policyFailure(c, http.StatusBadRequest, "invalid_request", "Expected a valid JSON object with supported fields.")
		return false
	}
	return true
}

func sanitizedAccounts(service *accountpolicy.Service) []accountpolicy.Snapshot {
	accounts := append([]accountpolicy.Snapshot{}, service.Accounts()...)
	if accounts == nil {
		accounts = []accountpolicy.Snapshot{}
	}
	for i := range accounts {
		sanitizeSnapshot(&accounts[i])
	}
	return accounts
}
func sanitizeSnapshot(snapshot *accountpolicy.Snapshot) {
	if snapshot != nil && snapshot.LastError != "" {
		snapshot.LastError = "Provider observation failed."
	}
}
func sanitizedOperations(service *accountpolicy.Service) []accountpolicy.Operation {
	operations := append([]accountpolicy.Operation{}, service.Operations()...)
	if operations == nil {
		operations = []accountpolicy.Operation{}
	}
	for i := range operations {
		if operations[i].Error != "" {
			operations[i].Error = "Operation failed."
		}
		operations[i].Before = sanitizedSnapshotCopy(operations[i].Before)
		operations[i].After = sanitizedSnapshotCopy(operations[i].After)
	}
	return operations
}

func sanitizedSnapshotCopy(snapshot *accountpolicy.Snapshot) *accountpolicy.Snapshot {
	if snapshot == nil {
		return nil
	}
	copy := *snapshot
	sanitizeSnapshot(&copy)
	return &copy
}
func policyDecisions(service *accountpolicy.Service) []accountpolicy.Decision {
	values := service.Decisions()
	if values == nil {
		return []accountpolicy.Decision{}
	}
	return values
}
func policySchedules(service *accountpolicy.Service) []accountpolicy.Schedule {
	values := service.Schedules()
	if values == nil {
		return []accountpolicy.Schedule{}
	}
	return values
}

// policyCreditStatus is the operator view of an account's provider credit balance.
type policyCreditStatus struct {
	accountpolicy.CreditStatus
	BurnPerHour *float64 `json:"burn_per_hour"`
}

func policyCreditStatuses(service *accountpolicy.Service) map[string]policyCreditStatus {
	settings := service.EffectiveSettings()
	now := service.Now()
	out := map[string]policyCreditStatus{}
	for _, snapshot := range service.Accounts() {
		if snapshot.Identity.Provider != "codex" {
			continue
		}
		status := policyCreditStatus{CreditStatus: accountpolicy.CreditState(snapshot, "", settings, now)}
		if burn, ok := service.CreditBurnPerHour(snapshot.Identity.CredentialID); ok {
			status.BurnPerHour = &burn
		}
		out[snapshot.Identity.CredentialID] = status
	}
	return out
}

func (h *Handler) GetAccountPolicyAccounts(c *gin.Context) {
	if service := h.policyService(c); service != nil {
		settings := service.Settings()
		body := gin.H{"settings": settings, "accounts": sanitizedAccounts(service), "credit_status": policyCreditStatuses(service), "codex_credits": service.CodexCredits()}
		h.addClaudeResets(body)
		h.addLent(body, settings)
		c.JSON(http.StatusOK, body)
	}
}

// addClaudeResets adds the automatic Claude reset state when the controller
// runs. Older builds and Home mode omit the key.
func (h *Handler) addClaudeResets(body gin.H) {
	if h == nil || h.authManager == nil {
		return
	}
	if status, ok := h.authManager.ClaudeResetStatus(); ok {
		for id, account := range status.Accounts {
			if account.Error != "" {
				account.Error = "Provider observation failed."
				status.Accounts[id] = account
			}
		}
		body["claude_resets"] = status
	}
}
func (h *Handler) GetAccountPolicyDecisions(c *gin.Context) {
	if service := h.policyService(c); service != nil {
		c.JSON(http.StatusOK, gin.H{"decisions": policyDecisions(service)})
	}
}
func (h *Handler) GetAccountPolicyResets(c *gin.Context) {
	if service := h.policyService(c); service != nil {
		c.JSON(http.StatusOK, gin.H{"operations": sanitizedOperations(service), "schedules": policySchedules(service)})
	}
}
func (h *Handler) GetAccountPolicyDiagnostics(c *gin.Context) {
	if service := h.policyService(c); service != nil {
		c.Header("Cache-Control", "no-store")
		settings := service.Settings()
		body := gin.H{"settings": settings, "accounts": sanitizedAccounts(service), "credit_status": policyCreditStatuses(service), "codex_credits": service.CodexCredits(), "decisions": policyDecisions(service), "operations": sanitizedOperations(service), "schedules": policySchedules(service)}
		h.addClaudeResets(body)
		h.addLent(body, settings)
		c.JSON(http.StatusOK, body)
	}
}

func (h *Handler) PatchAccountPolicySettings(c *gin.Context) {
	service := h.policyService(c)
	if service == nil {
		return
	}
	var patch map[string]json.RawMessage
	if !decodePolicyJSON(c, &patch) {
		return
	}
	if patch == nil {
		policyFailure(c, http.StatusBadRequest, "invalid_settings", "Settings must be a JSON object.")
		return
	}
	for _, raw := range patch {
		if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
			policyFailure(c, http.StatusBadRequest, "invalid_settings", "Settings fields cannot be null.")
			return
		}
	}
	emails := h.patchedEmails(patch)
	err := service.MergeSettings(func(current accountpolicy.Settings) (accountpolicy.Settings, error) {
		encoded, _ := json.Marshal(current)
		var fields map[string]json.RawMessage
		_ = json.Unmarshal(encoded, &fields)
		for name, value := range patch {
			if name == "accounts" {
				var controls map[string]map[string]json.RawMessage
				if err := json.Unmarshal(value, &controls); err != nil || controls == nil {
					return current, &accountpolicy.Error{Code: "invalid_settings"}
				}
				if current.Accounts == nil {
					current.Accounts = map[string]accountpolicy.AccountControl{}
				}
				for id, changes := range controls {
					if strings.TrimSpace(id) == "" || changes == nil {
						return current, &accountpolicy.Error{Code: "invalid_settings"}
					}
					old := current.Accounts[id]
					raw, _ := json.Marshal(old)
					var merged map[string]json.RawMessage
					_ = json.Unmarshal(raw, &merged)
					for key, change := range changes {
						if bytes.Equal(bytes.TrimSpace(change), []byte("null")) {
							return current, &accountpolicy.Error{Code: "invalid_settings"}
						}
						merged[key] = change
					}
					raw, _ = json.Marshal(merged)
					decoder := json.NewDecoder(bytes.NewReader(raw))
					decoder.DisallowUnknownFields()
					if err := decoder.Decode(&old); err != nil {
						return current, &accountpolicy.Error{Code: "invalid_settings"}
					}
					current.Accounts[id] = old
				}
				fields[name], _ = json.Marshal(current.Accounts)
			} else if name == "credit_spending" {
				// Partial updates must never reset an omitted floor to its default.
				var changes map[string]json.RawMessage
				if err := json.Unmarshal(value, &changes); err != nil || changes == nil {
					return current, &accountpolicy.Error{Code: "invalid_settings"}
				}
				var merged map[string]json.RawMessage
				_ = json.Unmarshal(fields[name], &merged)
				if merged == nil {
					merged = map[string]json.RawMessage{}
				}
				for key, change := range changes {
					if bytes.Equal(bytes.TrimSpace(change), []byte("null")) {
						return current, &accountpolicy.Error{Code: "invalid_settings"}
					}
					merged[key] = change
				}
				fields[name], _ = json.Marshal(merged)
			} else if name == "lent_profiles" || name == "lent_emails" {
				merge := mergeLentProfiles
				if name == "lent_emails" {
					merge = mergeLentEmails
				}
				merged, err := merge(current, value)
				if err != nil {
					return current, err
				}
				fields[name] = merged
			} else {
				fields[name] = value
			}
		}
		encoded, _ = json.Marshal(fields)
		decoder := json.NewDecoder(bytes.NewReader(encoded))
		decoder.DisallowUnknownFields()
		var next accountpolicy.Settings
		if err := decoder.Decode(&next); err != nil {
			return current, &accountpolicy.Error{Code: "invalid_settings"}
		}
		if unusedLentControl(next, emails, service.Now()) {
			return current, &accountpolicy.Error{Code: "invalid_settings"}
		}
		h.mu.Lock()
		validate := h.accountPolicyValidator
		h.mu.Unlock()
		if validate != nil {
			if errValidate := validate(next); errValidate != nil {
				return current, errValidate
			}
		}
		return next, nil
	})
	if err != nil {
		policyError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"settings": service.Settings()})
}

func (h *Handler) RefreshAccountPolicy(c *gin.Context) {
	service := h.policyService(c)
	if service == nil {
		return
	}
	var request struct {
		CredentialID string `json:"credential_id"`
	}
	if !decodePolicyJSON(c, &request) {
		return
	}
	if err := service.Refresh(c.Request.Context(), strings.TrimSpace(request.CredentialID)); err != nil {
		policyError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"accounts": sanitizedAccounts(service)})
}

type policyCreditRequest struct {
	CredentialID string `json:"credential_id"`
	CreditID     string `json:"credit_id"`
	At           string `json:"at,omitempty"`
}

func validPolicySelection(c *gin.Context, id, credit string) bool {
	if strings.TrimSpace(id) == "" || strings.TrimSpace(credit) == "" {
		policyFailure(c, http.StatusBadRequest, "invalid_request", "Both credential_id and credit_id are required.")
		return false
	}
	return true
}
func (h *Handler) RedeemAccountPolicyReset(c *gin.Context) {
	service := h.policyService(c)
	if service == nil {
		return
	}
	var request struct {
		CredentialID string `json:"credential_id"`
		CreditID     string `json:"credit_id"`
	}
	if !decodePolicyJSON(c, &request) || !validPolicySelection(c, request.CredentialID, request.CreditID) {
		return
	}
	operation, err := service.Redeem(c.Request.Context(), request.CredentialID, request.CreditID)
	if err != nil {
		policyError(c, err)
		return
	}
	if operation.Error != "" {
		operation.Error = "Operation failed."
	}
	operation.Before = sanitizedSnapshotCopy(operation.Before)
	operation.After = sanitizedSnapshotCopy(operation.After)
	c.JSON(http.StatusOK, gin.H{"operation": operation})
}

// claudeClaimBound bounds one operator claim request: the lock wait, the
// provider call and local recovery each have their own shorter bound.
const claudeClaimBound = 2 * time.Minute

// claudeClaimRequest is an operator's request to spend one Claude reset.
type claudeClaimRequest struct {
	CredentialID string `json:"credential_id"`
	GrantID      string `json:"grant_id"`
	// Identity, ResetsLeft and EndsAt are what the operator saw (see the
	// status view): one reset is spent from that state, on that account.
	// EndsAt is omitted only for a grant without an end.
	Identity   string     `json:"identity"`
	ResetsLeft *int       `json:"resets_left"`
	EndsAt     *time.Time `json:"ends_at"`
}

// expectation is the state the operator saw; ResetsLeft must be set.
func (r claudeClaimRequest) expectation() coreauth.ClaimExpectation {
	want := coreauth.ClaimExpectation{Identity: r.Identity, ResetsLeft: *r.ResetsLeft}
	if r.EndsAt != nil {
		want.EndsAt = *r.EndsAt
	}
	return want
}

// ClaimAccountPolicyClaudeReset spends one Claude reset grant at once at the
// operator's request, through the automatic controller's journaled claim.
func (h *Handler) ClaimAccountPolicyClaudeReset(c *gin.Context) {
	var request claudeClaimRequest
	if !decodePolicyJSON(c, &request) {
		return
	}
	if strings.TrimSpace(request.CredentialID) == "" || strings.TrimSpace(request.GrantID) == "" || request.Identity == "" || request.ResetsLeft == nil || *request.ResetsLeft < 1 {
		policyFailure(c, http.StatusBadRequest, "invalid_request", "Expected credential_id, grant_id, identity and resets_left.")
		return
	}
	if h == nil || h.authManager == nil {
		policyFailure(c, http.StatusServiceUnavailable, "claude_resets_unavailable", "Claude resets are not running.")
		return
	}
	// A journaled claim finishes even when the caller hangs up. claudeClaimBound
	// still bounds the whole request, local recovery included; recovery that
	// is cut short resumes on the controller's next tick.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(c.Request.Context()), claudeClaimBound)
	defer cancel()
	operation, err := h.authManager.ClaimClaudeResetNow(ctx, request.CredentialID, request.GrantID, request.expectation())
	switch {
	case errors.Is(err, coreauth.ErrClaudeResetUnavailable):
		policyFailure(c, http.StatusServiceUnavailable, "claude_resets_unavailable", "Claude resets are not running.")
	case errors.Is(err, coreauth.ErrClaudeResetGateClosed):
		policyFailure(c, http.StatusConflict, "not_writer", "This instance may not redeem now.")
	case errors.Is(err, coreauth.ErrClaudeResetBusy):
		policyFailure(c, http.StatusConflict, "busy", "Another redemption is running; try again.")
	case errors.Is(err, coreauth.ErrClaudeResetUnreadable):
		policyFailure(c, http.StatusBadGateway, "provider_unreadable", "The account could not be read from the provider.")
	case errors.Is(err, coreauth.ErrClaudeResetAccountChanged):
		policyFailure(c, http.StatusConflict, "account_changed", "This account changed since it was shown; refresh and check before trying again.")
	case errors.Is(err, coreauth.ErrClaudeResetOpen):
		policyFailure(c, http.StatusConflict, "claim_open", "Another claim on this reset is still being confirmed; check the dashboard again later.")
	case errors.Is(err, coreauth.ErrClaudeResetChanged):
		policyFailure(c, http.StatusConflict, "reset_changed", "This reset changed since it was shown; refresh and check before trying again.")
	case errors.Is(err, coreauth.ErrClaudeResetNotUsable):
		policyFailure(c, http.StatusConflict, "not_usable", "The provider does not accept this reset now, or it was just used.")
	case err != nil:
		policyFailure(c, http.StatusInternalServerError, "claim_failed", "The reset could not be claimed.")
	default:
		// As in the status view: no request, account or organization ids.
		operation.AccountUUID, operation.OrganizationUUID, operation.RequestID = "", "", ""
		c.JSON(http.StatusOK, gin.H{"operation": operation})
	}
}
func (h *Handler) ScheduleAccountPolicyReset(c *gin.Context) {
	service := h.policyService(c)
	if service == nil {
		return
	}
	var request policyCreditRequest
	if !decodePolicyJSON(c, &request) || !validPolicySelection(c, request.CredentialID, request.CreditID) {
		return
	}
	at, err := time.Parse(time.RFC3339Nano, request.At)
	if err != nil {
		policyFailure(c, http.StatusBadRequest, "invalid_schedule", "Schedule at must be RFC3339 with an explicit offset.")
		return
	}
	schedule, errSchedule := service.Schedule(request.CredentialID, request.CreditID, at.UTC())
	if errSchedule != nil {
		policyError(c, errSchedule)
		return
	}
	c.JSON(http.StatusOK, gin.H{"schedule": schedule})
}
func (h *Handler) CancelAccountPolicySchedule(c *gin.Context) {
	if service := h.policyService(c); service != nil {
		if err := service.CancelSchedule(c.Param("schedule_id")); err != nil {
			policyError(c, err)
			return
		}
		c.JSON(http.StatusOK, gin.H{"cancelled": true})
	}
}
