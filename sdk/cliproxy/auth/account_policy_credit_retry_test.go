package auth

import (
	"context"
	"net/http"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

type creditRetryExecutor struct {
	*openAICompatPoolExecutor
	fail func(context.Context) error
}

func (e *creditRetryExecutor) Execute(ctx context.Context, _ *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, e.fail(ctx)
}
func (e *creditRetryExecutor) CountTokens(ctx context.Context, _ *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, e.fail(ctx)
}
func (e *creditRetryExecutor) ExecuteStream(ctx context.Context, _ *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	return nil, e.fail(ctx)
}

// A credit decision takes precedence over an earlier upstream error. A
// pinned execution returns the policy block without switching credentials.
func TestCreditConflictSurvivesRetryRound(t *testing.T) {
	for _, mode := range []string{"execute", "count", "stream"} {
		for _, balance := range []float64{16000, 7500} {
			name := ownerOnCreditsCode
			if balance == 7500 {
				name = ownerCreditFloorCode
			}
			t.Run(mode+"/"+name, func(t *testing.T) {
				s, p, auths, now := deadlineFixture(t)
				enableCreditSpending(p)
				m := NewManager(nil, s, nil)
				m.SetRetryConfig(1, 0, 1)
				calls := 0
				executor := &creditRetryExecutor{openAICompatPoolExecutor: &openAICompatPoolExecutor{id: "codex"}, fail: func(ctx context.Context) error {
					calls++
					cliproxyexecutor.MarkUpstreamAttempt(ctx)
					exhaustCreditAccount(p, now, balance)
					return &Error{HTTPStatus: http.StatusServiceUnavailable, Message: "upstream failure before the credit observation"}
				}}
				m.RegisterExecutor(executor)
				const model = "credit-retry-model"
				reg := registry.GetGlobalRegistry()
				for _, a := range auths {
					a.Metadata = map[string]any{"disable_cooling": true}
					if _, err := m.Register(context.Background(), a); err != nil {
						t.Fatal(err)
					}
					reg.RegisterClient(a.ID, "codex", []*registry.ModelInfo{{ID: model}})
					t.Cleanup(func() { reg.UnregisterClient(a.ID) })
				}
				opts := minimalOptions("owner", "{"+minimalEncrypted+"}")
				opts.Metadata[cliproxyexecutor.PinnedAuthMetadataKey] = "a"
				req := cliproxyexecutor.Request{Model: model, Payload: opts.OriginalRequest}
				var err error
				switch mode {
				case "execute":
					_, err = m.Execute(context.Background(), []string{"codex"}, req, opts)
				case "count":
					_, err = m.ExecuteCount(context.Background(), []string{"codex"}, req, opts)
				case "stream":
					_, err = m.ExecuteStream(context.Background(), []string{"codex"}, req, opts)
				}
				sawRefusal := false
				for _, d := range p.decisions {
					sawRefusal = sawRefusal || d.Reason == name
				}
				if !sawRefusal {
					t.Fatalf("did not reach credit rejection, calls=%d, error=%v, decisions=%+v", calls, err, p.decisions)
				}
				if mode != "count" {
					if statusCodeFromError(err) != 503 || errorCodeFromError(err) != "account_policy_unavailable" || SafeResponseHeaders(err).Get("Retry-After") == "" || calls != 1 {
						t.Fatalf("pinned credit failure: calls=%d err=%v", calls, err)
					}
					return
				}
				if refusal := CodexCreditOwnerConflict(err); refusal == nil || refusal.Code != name {
					t.Fatalf("calls=%d, policy recorded %s but caller received %T: %v", calls, name, err, err)
				}
			})
		}
	}
}
