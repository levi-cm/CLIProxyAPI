package management

import (
	"context"
	"encoding/json"
	"net/http"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/accountpolicy"
)

type creditBalanceProvider struct{ policyFixtureProvider }

func (p creditBalanceProvider) Discover(ctx context.Context, id accountpolicy.Identity) (accountpolicy.Snapshot, error) {
	snapshot, err := p.policyFixtureProvider.Discover(ctx, id)
	balance := 62500.0
	snapshot.CreditBalance = &balance
	snapshot.Promo = json.RawMessage(`{"title":"Launch bonus"}`)
	return snapshot, err
}

// The new ledger is additive: existing keys keep their shape and the ledger
// arrives under its own key and endpoints.
func TestAccountPolicyCodexCreditsAreAdditive(t *testing.T) {
	r, service := policyTestRouter(t, true, creditBalanceProvider{})
	// Only the owner-lock holder writes the ledger.
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { service.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	for deadline := time.Now().Add(5 * time.Second); !service.Writer(); {
		if time.Now().After(deadline) {
			t.Fatal("service never became the writer")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := service.Refresh(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	w := policyRequest(r, http.MethodGet, "/accounts", "", "operator-test")
	if w.Code != http.StatusOK {
		t.Fatalf("accounts = %d %s", w.Code, w.Body.String())
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	var keys []string
	for key := range body {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	if strings.Join(keys, ",") != "accounts,codex_credits,credit_status,lent,settings" {
		t.Fatalf("accounts keys = %v", keys)
	}
	if strings.Contains(string(body["accounts"]), `"promo"`) || strings.Contains(string(body["settings"]), "grant_expiry") {
		t.Fatal("existing objects must not change shape")
	}
	var credits accountpolicy.CodexCreditsStatus
	if err := json.Unmarshal(body["codex_credits"], &credits); err != nil || !credits.Available || credits.GrantExpiryDays != 30 {
		t.Fatalf("codex_credits = %s (%v)", body["codex_credits"], err)
	}
	var opening, reset string
	for _, lot := range credits.Lots {
		switch lot.Kind {
		case accountpolicy.CreditLotOpeningBalance:
			opening = lot.ID
		case accountpolicy.CreditLotResetCredit:
			reset = lot.ID
		}
	}
	if opening == "" || reset == "" {
		t.Fatalf("lots = %+v", credits.Lots)
	}
	if !strings.Contains(string(body["codex_credits"]), `"promo":{"title":"Launch bonus"}`) {
		t.Fatalf("the ledger must keep the provider promo: %s", body["codex_credits"])
	}
	if w = policyRequest(r, http.MethodGet, "/diagnostics", "", "operator-test"); !strings.Contains(w.Body.String(), `"codex_credits"`) {
		t.Fatal("diagnostics must carry codex_credits")
	}
	if w = policyRequest(r, http.MethodGet, "/codex-credits", "", "operator-test"); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"schema_version":1`) {
		t.Fatalf("GET codex-credits = %d %s", w.Code, w.Body.String())
	}
	if w = policyRequest(r, http.MethodGet, "/codex-credits", "", ""); w.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated GET = %d", w.Code)
	}

	for _, tc := range []struct {
		path, body string
		status     int
	}{
		{"/codex-credits", `{"grant_expiry_days":45}`, http.StatusOK},
		{"/codex-credits", `{"grant_expiry_days":0}`, http.StatusBadRequest},
		{"/codex-credits", `{}`, http.StatusBadRequest},
		{"/codex-credits", `{"grant_expiry_days":30,"other":1}`, http.StatusBadRequest},
		{"/codex-credits/lots/" + opening, `{"arrived_at":"2026-09-20T00:00:00Z","note":"first seen 5 Nov"}`, http.StatusOK},
		{"/codex-credits/lots/" + opening, `{"expires_at":"2026-10-30T00:00:00+01:00"}`, http.StatusOK},
		{"/codex-credits/lots/" + opening, `{"expires_at":"tomorrow"}`, http.StatusBadRequest},
		{"/codex-credits/lots/" + opening, `{}`, http.StatusBadRequest},
		{"/codex-credits/lots/" + reset, `{"expires_at":"2026-10-30T00:00:00Z"}`, http.StatusBadRequest},
		{"/codex-credits/lots/" + reset, `{"note":"saved reset"}`, http.StatusOK},
		{"/codex-credits/lots/bal-unknown", `{"note":"x"}`, http.StatusNotFound},
	} {
		if w = policyRequest(r, http.MethodPatch, tc.path, tc.body, "operator-test"); w.Code != tc.status {
			t.Fatalf("PATCH %s %s = %d, want %d: %s", tc.path, tc.body, w.Code, tc.status, w.Body.String())
		}
	}
	lot := findCreditLot(t, service.CodexCredits(), opening)
	want := time.Date(2026, 10, 29, 23, 0, 0, 0, time.UTC)
	if lot.ExpirySource != accountpolicy.CreditExpiryOperator || lot.ExpiresAt == nil || !lot.ExpiresAt.Equal(want) || lot.Note != "first seen 5 Nov" {
		t.Fatalf("opening lot = %+v", lot)
	}
	// null clears the operator expiry; the operator arrival then drives the estimate.
	if w = policyRequest(r, http.MethodPatch, "/codex-credits/lots/"+opening, `{"expires_at":null}`, "operator-test"); w.Code != http.StatusOK {
		t.Fatalf("clear expiry = %d %s", w.Code, w.Body.String())
	}
	lot = findCreditLot(t, service.CodexCredits(), opening)
	if lot.ExpirySource != accountpolicy.CreditExpiryEstimate || !lot.ExpiresAt.Equal(time.Date(2026, 11, 4, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("after clear = %+v", lot)
	}
}

func findCreditLot(t *testing.T, status accountpolicy.CodexCreditsStatus, id string) accountpolicy.CodexCreditLot {
	t.Helper()
	for _, lot := range status.Lots {
		if lot.ID == id {
			return lot
		}
	}
	t.Fatalf("lot %s missing", id)
	return accountpolicy.CodexCreditLot{}
}
