package openai

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/accountpolicy"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	"github.com/tidwall/gjson"
)

type unverifiedCreditPolicy struct{}

func (unverifiedCreditPolicy) Settings() accountpolicy.Settings {
	s := accountpolicy.DefaultSettings()
	s.Enabled = true
	s.CreditSpending.Enabled = true
	return s
}
func (unverifiedCreditPolicy) RecordDecision(accountpolicy.Decision) {}
func (unverifiedCreditPolicy) Snapshot(id string) (accountpolicy.Snapshot, bool) {
	return accountpolicy.Snapshot{Identity: accountpolicy.Identity{CredentialID: id, Provider: "codex"}, Status: "quota_blocked", ObservedAt: time.Now()}, true
}

func TestResponsesPolicyWaitDoesNotCommitKeepalive(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const model = "codex-wait-keepalive"
				selector := coreauth.NewEarliestDeadlineSelector(unverifiedCreditPolicy{}, &coreauth.FillFirstSelector{})
				defer selector.Stop()
				m := coreauth.NewManager(nil, selector, nil)
				m.SetConfig(&config.Config{CodexPolicyWaitSeconds: 4})
				e := &homeResponsesWebsocketExecutor{}
				m.RegisterExecutor(e)
				a := &coreauth.Auth{ID: model, Provider: "codex", Status: coreauth.StatusActive}
				if _, err := m.Register(context.Background(), a); err != nil {
					t.Fatal(err)
				}
				registry.GetGlobalRegistry().RegisterClient(a.ID, a.Provider, []*registry.ModelInfo{{ID: model}})
				defer registry.GetGlobalRegistry().UnregisterClient(a.ID)
				base := handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{NonStreamKeepAliveInterval: 1, Streaming: sdkconfig.StreamingConfig{KeepAliveSeconds: 1, SendKeepAliveBeforeFT: true, BootstrapRetries: 2}}, m)
				h := NewOpenAIResponsesAPIHandler(base)
				router := gin.New()
				router.POST("/v1/responses", h.Responses)
				r := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(fmt.Sprintf(`{"model":%q,"input":"hello","stream":%t}`, model, stream)))
				r.Header.Set("Content-Type", "application/json")
				w := httptest.NewRecorder()
				start := time.Now()
				router.ServeHTTP(w, r)
				if w.Code != 503 || w.Header().Get("Retry-After") != "30" || time.Since(start) != 4*time.Second || gjson.Get(w.Body.String(), "error.code").String() != "account_policy_unavailable" || !strings.Contains(w.Body.String(), "credit_balance_unverified") || e.calls.Load() != 0 {
					t.Fatalf("status=%d header=%s elapsed=%s body=%s", w.Code, w.Header().Get("Retry-After"), time.Since(start), w.Body.String())
				}
			})
		})
	}
}
