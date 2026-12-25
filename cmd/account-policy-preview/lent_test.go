package main

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/accountpolicy"
)

func TestLentDemoMergesSettingsPerAccount(t *testing.T) {
	f := newFixtureAt(time.Date(2027, 3, 9, 12, 0, 0, 0, time.UTC))
	f.addLentDemo()
	patch := httptest.NewRequest("PATCH", "/v8/management/account-policy/settings", strings.NewReader(`{"accounts":{"account-a":{"hold":true}},"lent_emails":{"someone@example.org":""}}`))
	patch.Header.Set("Authorization", "Bearer fixture-key")
	w := httptest.NewRecorder()
	f.handler().ServeHTTP(w, patch)
	if control := f.settings.Accounts["account-a"]; w.Code != 200 || !control.Hold || control.LentProfile != "partner" || len(f.settings.LentEmails) != 1 {
		t.Fatalf("status=%d settings=%+v", w.Code, f.settings)
	}
	accounts := f.lent()["accounts"].(map[string]accountpolicy.LentStatus)
	if accounts["account-a"].Profile != "partner" || accounts["claude-d"].Profile != "friend" || len(accounts) != 2 {
		t.Fatalf("lent accounts=%+v", accounts)
	}
	if len(f.observed()) != len(f.accounts)-1 {
		t.Fatal("the Claude account must have no policy snapshot")
	}
}
