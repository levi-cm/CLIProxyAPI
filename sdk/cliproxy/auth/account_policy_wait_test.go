package auth

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/accountpolicy"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

type admissionSource struct {
	*policyTestSource
	changed chan struct{}
}

func (p *admissionSource) RoutingChanges() <-chan struct{} { return p.changed }

type admissionExecutor struct {
	*openAICompatPoolExecutor
	calls   []string
	fail    error
	inspect func(cliproxyexecutor.Request, cliproxyexecutor.Options)
	output  string
}

func (e *admissionExecutor) Execute(ctx context.Context, a *Auth, r cliproxyexecutor.Request, o cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	cliproxyexecutor.MarkUpstreamAttempt(ctx)
	e.calls = append(e.calls, a.ID)
	if e.inspect != nil {
		e.inspect(r, o)
	}
	if e.fail != nil {
		err := e.fail
		e.fail = nil
		return cliproxyexecutor.Response{}, err
	}
	return cliproxyexecutor.Response{Payload: []byte(e.output)}, nil
}
func (e *admissionExecutor) ExecuteStream(ctx context.Context, a *Auth, r cliproxyexecutor.Request, o cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	resp, err := e.Execute(ctx, a, r, o)
	if err != nil {
		return nil, err
	}
	ch := make(chan cliproxyexecutor.StreamChunk, 1)
	ch <- cliproxyexecutor.StreamChunk{Payload: []byte(`data: {"type":"response.completed","response":` + string(resp.Payload) + `}`)}
	close(ch)
	return &cliproxyexecutor.StreamResult{Chunks: ch}, nil
}

const admissionModel = "test-policy-acquisition"

func admissionFixture(t *testing.T) (*Manager, *admissionSource, *admissionExecutor) {
	t.Helper()
	s, src, auths, _ := durableBindingFixture(t)
	s.now = time.Now
	p := &admissionSource{src, make(chan struct{})}
	s.policy = p
	m := NewManager(nil, s, nil)
	e := &admissionExecutor{openAICompatPoolExecutor: &openAICompatPoolExecutor{id: "codex"}, output: `{"id":"resp-first","status":"completed","output":[{"type":"message","role":"assistant","content":"answer"}]}`}
	m.RegisterExecutor(e)
	for _, auth := range auths {
		v := p.snapshots[auth.ID]
		v.ObservedAt = time.Now()
		v.Buckets[0].ObservedAt = time.Now()
		v.Buckets[0].ResetAt = time.Now().Add(24 * time.Hour)
		if auth.ID == "b" {
			v.Buckets[0].ResetAt = time.Now().Add(72 * time.Hour)
		}
		p.snapshots[auth.ID] = v
		if _, err := m.Register(context.Background(), auth); err != nil {
			t.Fatal(err)
		}
		reg := registry.GetGlobalRegistry()
		reg.RegisterClient(auth.ID, "codex", []*registry.ModelInfo{{ID: admissionModel}})
		t.Cleanup(func() { reg.UnregisterClient(auth.ID) })
	}
	s.SetBindingAuthResolver(m.GetByID)
	s.SetIdleCheck(m.PolicyIsIdle)
	return m, p, e
}

func admissionRequest(ctx context.Context, m *Manager, stream bool, opts cliproxyexecutor.Options) error {
	req := cliproxyexecutor.Request{Model: admissionModel, Payload: opts.OriginalRequest}
	if !stream {
		_, err := m.Execute(ctx, []string{"codex"}, req, opts)
		return err
	}
	res, err := m.ExecuteStream(ctx, []string{"codex"}, req, opts)
	if err != nil {
		return err
	}
	for chunk := range res.Chunks {
		if chunk.Err != nil {
			return chunk.Err
		}
	}
	return nil
}
func admissionOptions(body string) cliproxyexecutor.Options {
	return bindingOptions("wait-thread", "caller", body)
}
func exhaustAdmissionAccount(p *admissionSource, id string, balance float64, renew time.Duration) {
	v := p.snapshots[id]
	v.Buckets[0].UsedPercent = 100
	v.Buckets[0].ResetAt = time.Now().Add(renew)
	v.CreditBalance = &balance
	v.Status = "quota_blocked"
	v.Eligible = false
	p.snapshots[id] = v
}

func TestCodexPolicyWaitLastAccount(t *testing.T) {
	for _, tc := range []struct {
		name    string
		stream  bool
		failure error
	}{
		{"http", false, &Error{HTTPStatus: 502}}, {"sse", true, &Error{HTTPStatus: 520}}, {"eof", true, io.EOF},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m, p, e := admissionFixture(t)
				exhaustAdmissionAccount(p, "b", 7500, time.Hour)
				e.fail = tc.failure
				start := time.Now()
				err := admissionRequest(context.Background(), m, tc.stream, admissionOptions(`{"input":"hi"}`))
				if err != nil || time.Since(start) <= 0 || strings.Join(e.calls, ",") != "a,a" || m.policyWaiters.Load() != 0 {
					t.Fatalf("calls=%v elapsed=%s waiters=%d err=%v", e.calls, time.Since(start), m.policyWaiters.Load(), err)
				}
			})
		})
	}
}

func TestCodexPolicyWaitCreditAndRefill(t *testing.T) {
	for _, credits := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			m, p, e := admissionFixture(t)
			enableCreditSpending(p.policyTestSource)
			fresh := p.snapshots["b"]
			fresh.Buckets = append([]accountpolicy.Bucket(nil), fresh.Buckets...)
			balance := 7500.0
			if credits {
				balance = 9000
			}
			exhaustAdmissionAccount(p, "a", balance, time.Minute)
			exhaustAdmissionAccount(p, "b", balance, time.Minute)
			start := time.Now()
			if !credits {
				go func() {
					<-time.After(3 * time.Second)
					p.mu.Lock()
					p.snapshots["b"] = fresh
					p.mu.Unlock()
					close(p.changed)
				}()
			}
			err := admissionRequest(context.Background(), m, false, admissionOptions(`{"input":"hello"}`))
			if err != nil || len(e.calls) != 1 || credits && time.Since(start) != 0 || !credits && (time.Since(start) != 3*time.Second || e.calls[0] != "b") {
				t.Fatalf("credits=%t calls=%v elapsed=%s err=%v", credits, e.calls, time.Since(start), err)
			}
		})
	}
}
func TestCodexPolicyWaitOwner(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, _, e := admissionFixture(t)
		if err := admissionRequest(context.Background(), m, false, admissionOptions(`{"input":"first"}`)); err != nil {
			t.Fatal(err)
		}
		m.MarkResult(context.Background(), Result{Provider: "codex", AuthID: "a", Model: admissionModel, Error: &Error{HTTPStatus: 520}})
		start := time.Now()
		ctx := cliproxyexecutor.WithDownstreamWebsocket(context.Background())
		err := admissionRequest(ctx, m, true, admissionOptions(`{"input":[{"type":"reasoning","encrypted_content":"opaque"},{"role":"user","content":"more"}]}`))
		if err != nil || strings.Join(e.calls, ",") != "a,a" || time.Since(start) != time.Minute {
			t.Fatalf("calls=%v elapsed=%s err=%v", e.calls, time.Since(start), err)
		}
	})
}
func TestCodexPolicyWaitCancellationAndCap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, p, e := admissionFixture(t)
		exhaustAdmissionAccount(p, "a", 7500, time.Minute)
		exhaustAdmissionAccount(p, "b", 7500, time.Minute)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan error, maxPolicyWaiters)
		for range maxPolicyWaiters {
			go func() { done <- admissionRequest(ctx, m, true, admissionOptions(`{"input":"hello"}`)) }()
		}
		synctest.Wait()
		if m.policyWaiters.Load() != maxPolicyWaiters {
			t.Fatalf("waiters=%d", m.policyWaiters.Load())
		}
		err := admissionRequest(ctx, m, true, admissionOptions(`{"input":"hello"}`))
		if statusCodeFromError(err) != 503 || !strings.Contains(err.Error(), "waiter_limit") {
			t.Fatalf("cap: %v", err)
		}
		cancel()
		for range maxPolicyWaiters {
			if err := <-done; !errors.Is(err, context.Canceled) {
				t.Fatal(err)
			}
		}
		if len(e.calls) != 0 || m.policyWaiters.Load() != 0 || len(m.policyPending) != 0 {
			t.Fatal("canceled wait leaked or executed")
		}
	})
}
func TestCodexPolicyWaitRefusalHints(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, p, e := admissionFixture(t)
		m.SetConfig(&config.Config{CodexPolicyWaitSeconds: 5})
		p.settings.ForceAccount = "a"
		p.settings.Accounts["a"] = accountpolicy.AccountControl{Hold: true}
		start := time.Now()
		check := func(reason, hint string) {
			t.Helper()
			err := admissionRequest(context.Background(), m, false, admissionOptions(`{"input":"hello"}`))
			if statusCodeFromError(err) != http.StatusServiceUnavailable || !strings.Contains(err.Error(), reason) || SafeResponseHeaders(err).Get("Retry-After") != hint || len(e.calls) != 0 || time.Since(start) != 0 {
				t.Fatalf("want %s hint=%s got %v headers=%v calls=%v elapsed=%s", reason, hint, err, SafeResponseHeaders(err), e.calls, time.Since(start))
			}
		}
		check("account_hold", "30")
		delete(p.settings.Accounts, "a")
		m.MarkResult(context.Background(), Result{Provider: "codex", AuthID: "a", Model: admissionModel, Error: &Error{HTTPStatus: 502}})
		check("upstream_502", "30")
		exhaustAdmissionAccount(p, "a", 7500, time.Hour)
		check("allowance_exhausted", "30")
		exhaustAdmissionAccount(p, "a", 7500, 17*time.Second)
		check("allowance_exhausted", "17")
		m.SetConfig(&config.Config{CodexPolicyWaitSeconds: -1})
		exhaustAdmissionAccount(p, "a", 7500, time.Second)
		check("allowance_exhausted", "5")
	})
}

func TestCodexPolicyWaitRefreshingSocket(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, _, e := admissionFixture(t)
		ctx := WithCodexSocketOwner(cliproxyexecutor.WithDownstreamWebsocket(context.Background()), "a")
		opts := admissionOptions(`{"input":"first"}`)
		if err := admissionRequest(ctx, m, true, opts); err != nil {
			t.Fatal(err)
		}
		opts.Metadata[cliproxyexecutor.PinnedAuthMetadataKey] = "a"
		opts.OriginalRequest = []byte(moveInput)
		m.mu.Lock()
		owner := m.auths["a"]
		owner.Metadata["access_token"] = "fixture"
		owner.Metadata["expired"] = time.Now().Add(-time.Hour).Format(time.RFC3339)
		job := &authRefreshJob{id: "a", registrationEpoch: owner.RegistrationEpoch, running: true}
		m.refreshJobs = map[string]*authRefreshJob{"a": job}
		m.mu.Unlock()
		start := time.Now()
		go func() {
			<-time.After(2 * time.Second)
			m.mu.Lock()
			delete(owner.Metadata, "expired")
			m.mu.Unlock()
			m.finishRefreshJob(job, time.Time{}, false)
		}()
		if err := admissionRequest(ctx, m, true, opts); err != nil || time.Since(start) != 2*time.Second || strings.Join(e.calls, ",") != "a,a" {
			t.Fatalf("refresh elapsed=%s calls=%v err=%v", time.Since(start), e.calls, err)
		}
	})
}

func TestCodexPolicyWaitStaleCredit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, p, e := admissionFixture(t)
		enableCreditSpending(p.policyTestSource)
		for _, id := range []string{"a", "b"} {
			exhaustAdmissionAccount(p, id, 10000, 24*time.Hour)
			v := p.snapshots[id]
			v.LastError = "provider discovery failed"
			p.snapshots[id] = v
		}
		start := time.Now()
		go func() {
			<-time.After(7 * time.Second)
			p.mu.Lock()
			v := p.snapshots["b"]
			v.LastError = ""
			v.ObservedAt = time.Now()
			p.snapshots["b"] = v
			p.mu.Unlock()
			close(p.changed)
		}()
		if err := admissionRequest(context.Background(), m, false, admissionOptions(`{"input":"hi"}`)); err != nil || time.Since(start) != 7*time.Second || strings.Join(e.calls, ",") != "b" {
			t.Fatalf("unverified credit elapsed=%s calls=%v err=%v", time.Since(start), e.calls, err)
		}
	})
}

func TestCodexPolicyWaitBound(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, p, e := admissionFixture(t)
		enableCreditSpending(p.policyTestSource)
		m.SetConfig(&config.Config{CodexPolicyWaitSeconds: 9})
		for _, id := range []string{"a", "b"} {
			exhaustAdmissionAccount(p, id, 10000, 24*time.Hour)
			v := p.snapshots[id]
			v.CreditBalance = nil
			p.snapshots[id] = v
		}
		start := time.Now()
		err := admissionRequest(context.Background(), m, true, admissionOptions(`{"input":"hi"}`))
		if time.Since(start) != 9*time.Second || statusCodeFromError(err) != 503 || !strings.Contains(err.Error(), "credit_balance_unverified") || m.policyWaiters.Load() != 0 || len(e.calls) != 0 {
			t.Fatalf("wait exceeded bound: %s %v calls=%v", time.Since(start), err, e.calls)
		}
	})
}

func TestCodexPolicyWaitScopesRefillDemand(t *testing.T) {
	for _, mode := range []string{"pinned", "forced", "owner", "refill", "both"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m, p, _ := admissionFixture(t)
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				p.settings.Automation = "auto_all_saved"
				opts := admissionOptions(`{"input":"new"}`)
				if mode == "owner" {
					if err := admissionRequest(ctx, m, false, opts); err != nil {
						t.Fatal(err)
					}
					opts = admissionOptions(moveInput)
				}
				if mode == "pinned" || mode == "refill" {
					opts.Metadata[cliproxyexecutor.PinnedAuthMetadataKey] = "a"
				}
				if mode == "forced" {
					p.settings.ForceAccount = "a"
				}
				if mode == "refill" || mode == "both" {
					exhaustAdmissionAccount(p, "a", 7500, time.Minute)
				} else {
					m.MarkResult(ctx, Result{Provider: "codex", AuthID: "a", Model: admissionModel, Error: &Error{HTTPStatus: 502}})
				}
				exhaustAdmissionAccount(p, "b", 7500, time.Minute)
				done := make(chan error, 1)
				go func() { done <- admissionRequest(ctx, m, true, opts) }()
				synctest.Wait()
				if m.policyWaiters.Load() != 1 || !m.PolicyHasDemand("a") || m.PolicyHasDemand("b") != (mode == "both") {
					t.Fatalf("waiters=%d demand A=%v B=%v", m.policyWaiters.Load(), m.PolicyHasDemand("a"), m.PolicyHasDemand("b"))
				}
				cancel()
				if err := <-done; !errors.Is(err, context.Canceled) || m.PolicyHasDemand("a") || m.PolicyHasDemand("b") {
					t.Fatalf("leaked demand %v", err)
				}
			})
		})
	}
}

type committedToolFailure struct{ error }

func (committedToolFailure) IsRequestStop() bool   { return true }
func (committedToolFailure) IsRequestScoped() bool { return true }
func (committedToolFailure) StatusCode() int       { return http.StatusBadGateway }

func TestCodexPolicyWaitNeverReplaysToolFailure(t *testing.T) {
	for _, stream := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			m, _, e := admissionFixture(t)
			e.fail = committedToolFailure{errors.New("response.failed after server tool")}
			start := time.Now()
			err := admissionRequest(context.Background(), m, stream, admissionOptions(`{"input":"call tool"}`))
			if !IsReplayForbiddenError(err) || statusCodeFromError(err) != 502 || len(e.calls) != 1 || time.Since(start) != 0 {
				t.Fatalf("replayed stream=%v: %v %v", stream, e.calls, err)
			}
		})
	}
}
