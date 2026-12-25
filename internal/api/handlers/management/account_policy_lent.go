package management

import (
	"bytes"
	"encoding/json"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/accountpolicy"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// lentAccountStatus is the operator view of one lent account. Fable is set when
// the Fable weekly window leaves less than the ordinary one.
type lentAccountStatus struct {
	accountpolicy.LentStatus
	Fable *accountpolicy.LentStatus `json:"fable,omitempty"`
}

// addLent adds the profiles in force and the state of every lent account.
func (h *Handler) addLent(body gin.H, settings accountpolicy.Settings) {
	accounts := map[string]lentAccountStatus{}
	if h != nil && h.authManager != nil {
		if source, ok := h.authManager.Selector().(interface {
			LentStatus(*coreauth.Auth, string) (accountpolicy.LentStatus, bool)
		}); ok {
			for _, a := range h.authManager.List() {
				status, lent := source.LentStatus(a, "")
				if !lent {
					continue
				}
				view := lentAccountStatus{LentStatus: status}
				if strings.EqualFold(a.Provider, "claude") {
					if fable, _ := source.LentStatus(a, "claude-fable-any"); fable.UsablePercent < status.UsablePercent || fable.Reason != status.Reason {
						view.Fable = &fable
					}
				}
				accounts[a.ID] = view
			}
		}
	}
	body["lent"] = gin.H{"profiles": settings.EffectiveLentProfiles(), "accounts": accounts}
}

func invalidLentSettings() error { return &accountpolicy.Error{Code: "invalid_settings"} }

// mergeLentProfiles changes only the named profiles and fields. A new profile
// starts from the shipped "friend" values, and null removes the stored values.
func mergeLentProfiles(current accountpolicy.Settings, value json.RawMessage) (json.RawMessage, error) {
	var patch map[string]json.RawMessage
	if err := json.Unmarshal(value, &patch); err != nil || patch == nil {
		return nil, invalidLentSettings()
	}
	stored := current.LentProfiles
	if stored == nil {
		stored = map[string]accountpolicy.LentProfile{}
	}
	effective := current.EffectiveLentProfiles()
	for name, changes := range patch {
		if bytes.Equal(bytes.TrimSpace(changes), []byte("null")) {
			delete(stored, name)
			continue
		}
		profile, ok := effective[name]
		if !ok {
			profile = effective["friend"]
		}
		decoder := json.NewDecoder(bytes.NewReader(changes))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&profile); err != nil {
			return nil, invalidLentSettings()
		}
		stored[name] = profile
	}
	return json.Marshal(stored)
}

// mergeLentEmails changes only the named addresses. An empty profile removes one.
func mergeLentEmails(current accountpolicy.Settings, value json.RawMessage) (json.RawMessage, error) {
	var patch map[string]string
	if err := json.Unmarshal(value, &patch); err != nil || patch == nil {
		return nil, invalidLentSettings()
	}
	stored := map[string]string{}
	for email, name := range current.LentEmails {
		stored[strings.ToLower(strings.TrimSpace(email))] = name
	}
	for email, name := range patch {
		email = strings.ToLower(strings.TrimSpace(email))
		if name = strings.TrimSpace(name); name == "" {
			delete(stored, email)
		} else {
			stored[email] = name
		}
	}
	return json.Marshal(stored)
}

// patchedEmails returns the addresses of the accounts a settings patch names.
// It runs before the settings are locked, because it asks the credential store.
func (h *Handler) patchedEmails(patch map[string]json.RawMessage) map[string]string {
	var controls map[string]json.RawMessage
	_ = json.Unmarshal(patch["accounts"], &controls)
	emails := map[string]string{}
	if h.authManager == nil {
		return emails
	}
	for id := range controls {
		if a, ok := h.authManager.GetByID(id); ok && a != nil {
			emails[id], _ = a.Metadata["email"].(string)
		}
	}
	return emails
}

// unusedLentControl reports a pause or "use more" on an own account, where it
// would have no effect. Own accounts have the hold for that.
func unusedLentControl(settings accountpolicy.Settings, emails map[string]string, now time.Time) bool {
	for id, email := range emails {
		control := settings.Accounts[id]
		active := control.PausedUntil != nil && control.PausedUntil.After(now) || control.UseMoreUntil != nil && control.UseMoreUntil.After(now)
		if _, _, lent := settings.WithLentEmail(id, email).LentProfileOf(id); active && !lent {
			return true
		}
	}
	return false
}
