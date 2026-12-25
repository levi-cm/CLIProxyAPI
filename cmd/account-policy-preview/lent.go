package main

import (
	"encoding/json"
	"io"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/accountpolicy"
)

const lentDemoEmail = "friend@example.com"

// addLentDemo assigns the partner profile to account A and adds a Claude
// account that got the friend profile through its prepared e-mail address.
func (f *fixture) addLentDemo() {
	f.settings.Accounts["account-a"] = accountpolicy.AccountControl{LentProfile: "partner"}
	f.settings.LentEmails = map[string]string{lentDemoEmail: "friend", "someone@example.org": "partner"}
	now := f.clock().UTC()
	f.accounts = append(f.accounts, accountpolicy.Snapshot{
		Identity: accountpolicy.Identity{CredentialID: "claude-d", Alias: "Claude account D", Provider: "claude", Generation: 1},
		Status:   "unobserved", ObservedAt: now, Transport: "fixture HTTP",
		Buckets: []accountpolicy.Bucket{
			{Scope: "ordinary", DurationSeconds: 604800, UsedPercent: 58, ResetAt: now.Add(4 * 24 * time.Hour), ObservedAt: now},
			{Scope: "ordinary", DurationSeconds: 18000, UsedPercent: 55, ResetAt: now.Add(2 * time.Hour), ObservedAt: now},
		},
	})
}

// observed leaves out accounts without a policy snapshot, as the service does.
func (f *fixture) observed() []accountpolicy.Snapshot {
	out := make([]accountpolicy.Snapshot, 0, len(f.accounts))
	for _, a := range f.accounts {
		if a.Status != "unobserved" {
			out = append(out, a)
		}
	}
	return out
}

func (f *fixture) lent() map[string]any {
	settings, now := f.settings.WithLentEmail("claude-d", lentDemoEmail), f.clock().UTC()
	accounts := map[string]accountpolicy.LentStatus{}
	for _, a := range f.accounts {
		if status, ok := settings.LentStatus(a, "", now); ok {
			accounts[a.Identity.CredentialID] = status
		}
	}
	return map[string]any{"profiles": settings.EffectiveLentProfiles(), "accounts": accounts}
}

// patchSettings merges per account and address, like the management API.
func (f *fixture) patchSettings(body io.Reader) error {
	var patch map[string]json.RawMessage
	if err := json.NewDecoder(body).Decode(&patch); err != nil {
		return err
	}
	if raw, ok := patch["accounts"]; ok {
		var controls map[string]json.RawMessage
		if err := json.Unmarshal(raw, &controls); err != nil {
			return err
		}
		for id, change := range controls {
			control := f.settings.Accounts[id]
			if err := json.Unmarshal(change, &control); err != nil {
				return err
			}
			f.settings.Accounts[id] = control
		}
		delete(patch, "accounts")
	}
	rest, err := json.Marshal(patch)
	if err != nil {
		return err
	}
	if err = json.Unmarshal(rest, &f.settings); err != nil {
		return err
	}
	for email, name := range f.settings.LentEmails {
		if name == "" {
			delete(f.settings.LentEmails, email)
		}
	}
	return nil
}
