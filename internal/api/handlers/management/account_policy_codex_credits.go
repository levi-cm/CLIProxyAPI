package management

import (
	"bytes"
	"encoding/json"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/accountpolicy"
)

// GetAccountPolicyCodexCredits returns the Codex credit ledger: arrivals,
// estimated expiry and derived spending figures.
func (h *Handler) GetAccountPolicyCodexCredits(c *gin.Context) {
	if service := h.policyService(c); service != nil {
		c.Header("Cache-Control", "no-store")
		c.JSON(http.StatusOK, service.CodexCredits())
	}
}

type codexCreditSettingsRequest struct {
	GrantExpiryDays *float64 `json:"grant_expiry_days"`
}

// PatchAccountPolicyCodexCredits changes the expiry estimate for grants that
// have no provider or operator date.
func (h *Handler) PatchAccountPolicyCodexCredits(c *gin.Context) {
	service := h.policyService(c)
	if service == nil {
		return
	}
	var request codexCreditSettingsRequest
	if !decodePolicyJSON(c, &request) {
		return
	}
	if request.GrantExpiryDays == nil {
		policyFailure(c, http.StatusBadRequest, "invalid_request", "Expected grant_expiry_days.")
		return
	}
	if err := service.SetCodexGrantExpiryDays(*request.GrantExpiryDays); err != nil {
		policyError(c, err)
		return
	}
	c.JSON(http.StatusOK, service.CodexCredits())
}

type codexCreditLotRequest struct {
	ExpiresAt json.RawMessage `json:"expires_at"`
	ArrivedAt json.RawMessage `json:"arrived_at"`
	Note      *string         `json:"note"`
}

// optionalPolicyTime parses an absent (unset), null (clear) or RFC 3339 field.
func optionalPolicyTime(raw json.RawMessage) (set bool, at *time.Time, ok bool) {
	if raw == nil {
		return false, nil, true
	}
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return true, nil, true
	}
	var text string
	if json.Unmarshal(raw, &text) != nil {
		return false, nil, false
	}
	parsed, err := time.Parse(time.RFC3339, text)
	if err != nil {
		return false, nil, false
	}
	parsed = parsed.UTC()
	return true, &parsed, true
}

// PatchAccountPolicyCodexCreditLot records the real expiry or arrival of a
// credit grant, for example from the provider's usage page, or a note.
func (h *Handler) PatchAccountPolicyCodexCreditLot(c *gin.Context) {
	service := h.policyService(c)
	if service == nil {
		return
	}
	var request codexCreditLotRequest
	if !decodePolicyJSON(c, &request) {
		return
	}
	var patch accountpolicy.CreditLotPatch
	var okExpiry, okArrival bool
	patch.SetExpiresAt, patch.ExpiresAt, okExpiry = optionalPolicyTime(request.ExpiresAt)
	patch.SetArrivedAt, patch.ArrivedAt, okArrival = optionalPolicyTime(request.ArrivedAt)
	patch.Note = request.Note
	if !okExpiry || !okArrival || (!patch.SetExpiresAt && !patch.SetArrivedAt && patch.Note == nil) {
		policyFailure(c, http.StatusBadRequest, "invalid_request", "Expected expires_at, arrived_at (RFC 3339 or null) or note.")
		return
	}
	if err := service.PatchCodexCreditLot(c.Param("lot_id"), patch); err != nil {
		policyError(c, err)
		return
	}
	c.JSON(http.StatusOK, service.CodexCredits())
}
