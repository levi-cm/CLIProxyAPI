package api

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/accountpolicy"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/tidwall/gjson"
)

func configurePolicyBindings(t *testing.T, h *policyTransportHarness) (string, func()) {
	t.Helper()
	dir := t.TempDir()
	h.source.settings.StateDir = dir
	for _, id := range []string{h.a, h.b} {
		a, _ := h.manager.GetByID(id)
		snapshot, _ := h.source.Snapshot(id)
		a.Metadata = map[string]any{"account_id": snapshot.Identity.AccountID, "workspace_id": snapshot.Identity.AccountID}
		if _, err := h.manager.Update(context.Background(), a); err != nil {
			t.Fatal(err)
		}
		h.source.update(id, func(s *accountpolicy.Snapshot) { s.Identity.WorkspaceID = s.Identity.AccountID })
	}
	install := func() {
		s := auth.NewEarliestDeadlineSelector(h.source, &auth.FillFirstSelector{}, func() time.Time { return h.now })
		s.SetIdleCheck(h.manager.PolicyIsIdle)
		s.SetBindingAuthResolver(h.manager.GetByID)
		h.manager.SetSelector(s)
		t.Cleanup(s.Stop)
	}
	return dir, install
}

// Exercise real HTTP/SSE handlers and production Codex executors. A reconstructed
// selector has no memory cache, so only the real durable file can retain B.
func TestAccountPolicyDurableHTTPContinuationAndForkAfterRestart(t *testing.T) {
	for _, stream := range []string{"false", "true"} {
		t.Run("stream_"+stream, func(t *testing.T) {
			h := newPolicyTransportHarness(t, nil)
			dir, install := configurePolicyBindings(t, h)
			install()
			parent := "019c7714-3b77-74d1-9866-e1f484aae2ab"
			child := "019c7714-3b77-74d1-9866-e1f484aae2ac"
			headers := http.Header{"Session_id": {parent}}
			status, body := h.httpRequest(t, "/v1/responses", `{`+policyTransportInput+`,"stream":`+stream+`}`, headers)
			if status != 200 || !strings.Contains(body, "resp_b") {
				t.Fatalf("initial=%d %s", status, body)
			}
			data, err := os.ReadFile(filepath.Join(dir, "conversation-bindings.json"))
			if err != nil {
				t.Fatalf("real completion did not persist: %v", err)
			}
			if strings.Contains(string(data), "test-key") || strings.Contains(string(data), parent) {
				t.Fatal("raw caller or thread persisted")
			}
			h.source.update(h.a, func(s *accountpolicy.Snapshot) { s.Buckets[1].ResetAt = h.now.Add(30 * time.Minute) })
			install() // Reconstruct all routing state; A now wins any unsafe fallback.
			continuation := `{"model":"gpt-5-codex","stream":` + stream + `,"input":[{"type":"reasoning","encrypted_content":"opaque-b"},{"role":"user","content":"continue"}]}`
			status, body = h.httpRequest(t, "/v1/responses", continuation, headers)
			if status != 200 || !strings.Contains(body, "resp_b") {
				t.Fatalf("resume=%d %s", status, body)
			}
			forkHeaders := http.Header{"Session_id": {child}, "X-Openai-Subagent": {"true"}, "X-Codex-Parent-Thread-Id": {parent}}
			status, body = h.httpRequest(t, "/v1/responses", continuation, forkHeaders)
			if status != 200 || !strings.Contains(body, "resp_b") {
				t.Fatalf("fork=%d %s", status, body)
			}
			install()
			status, body = h.httpRequest(t, "/v1/responses", continuation, http.Header{"Session_id": {child}})
			if status != 200 || !strings.Contains(body, "resp_b") {
				t.Fatalf("child resume=%d %s", status, body)
			}
			observations, _ := h.fixture.captured()
			if len(observations) != 4 {
				t.Fatalf("upstream requests=%d", len(observations))
			}
			for _, o := range observations {
				if o.account != "b" {
					t.Fatal("continuation reached a different account")
				}
			}
			// A continuation with no verifiable owner can move only with
			// visible input. Exercise the real executor and final payload rules.
			unknown := http.Header{"Session_id": {"unbound-thread"}, "X-Codex-Turn-State": {"opaque-header"}}
			status, body = h.httpRequest(t, "/v1/responses", continuation, unknown)
			if status != http.StatusOK || !strings.Contains(body, "resp_a") {
				t.Fatalf("unknown owner status=%d body=%s", status, body)
			}
			install()
			h.source.update(h.b, func(s *accountpolicy.Snapshot) { s.Buckets[1].ResetAt = h.now.Add(time.Minute) })
			status, body = h.httpRequest(t, "/v1/responses", continuation, unknown)
			if status != http.StatusOK || !strings.Contains(body, "resp_a") {
				t.Fatalf("moved owner not retained after restart: %d %s", status, body)
			}
			after, _ := h.fixture.captured()
			if len(after) != 6 {
				t.Fatalf("unexpected upstream attempts=%d", len(after))
			}
			for _, observed := range after[4:] {
				payload := string(observed.payload)
				if observed.account != "a" || observed.turnState != "" || strings.Contains(payload, "opaque-b") || !strings.Contains(payload, "continue") || !strings.Contains(payload, "fixture final payload") {
					t.Fatalf("unsafe moved request: %+v", observed)
				}
			}
		})
	}
}

func TestAccountPolicyWebsocketDeltaReplaysOnAllowance(t *testing.T) {
	h := newPolicyTransportHarness(t, nil)
	_, install := configurePolicyBindings(t, h)
	h.source.settings.CreditSpending.Enabled = true
	install()
	headers := http.Header{"Session_id": {"ws-allowance-replay"}}
	conn := h.dial(t, headers)
	first := policyTransportTurn(t, conn, `{"type":"response.create",`+policyTransportInput+`,"tools":[{"type":"function","name":"fixture_tool","parameters":{"type":"object","properties":{}}}]}`)
	if gjson.Get(first, "response.id").String() != "resp_b" {
		t.Fatalf("first response=%s", first)
	}
	h.source.update(h.b, func(s *accountpolicy.Snapshot) {
		balance := 15000.0
		s.CreditBalance = &balance
		s.Buckets[1].UsedPercent = 100
		s.Status = "quota_blocked"
		s.Eligible = false
	})
	delta := `{"type":"response.create","model":"gpt-5-codex","previous_response_id":"resp_b","input":[{"type":"function_call_output","call_id":"fixture-call","output":"result"}]}`
	if err := conn.WriteMessage(websocket.TextMessage, []byte(delta)); err != nil {
		t.Fatal(err)
	}
	_, reply, err := conn.ReadMessage()
	if err != nil || gjson.GetBytes(reply, "error.code").String() != "previous_response_not_found" || gjson.GetBytes(reply, "status").Int() != 400 {
		t.Fatalf("expected full input request: %s %v", reply, err)
	}
	_ = conn.Close()
	headers.Set("X-Codex-Turn-State", "opaque-header")
	replay := `{"type":"response.create","model":"gpt-5-codex","metadata":{"fixture_filter":"remove"},"input":[{"role":"user","content":"original"},{"type":"reasoning","encrypted_content":"opaque-old"},{"type":"function_call","call_id":"fixture-call","name":"fixture_tool","arguments":"{}"},{"type":"function_call_output","call_id":"fixture-call","output":"result"}]}`
	second := policyTransportTurn(t, h.dial(t, headers), replay)
	observed, _ := h.fixture.captured()
	if len(observed) != 2 || observed[1].account != "a" || observed[1].turnState != "" || gjson.Get(second, "response.id").String() != "resp_a" {
		t.Fatalf("attempts=%v replay=%s", observed, second)
	}
	body := string(observed[1].payload)
	if strings.Contains(body, "opaque-old") || strings.Contains(body, "previous_response_id") || strings.Contains(body, "fixture_filter") || !strings.Contains(body, "fixture final payload") || !strings.Contains(body, "original") || !strings.Contains(body, "result") || strings.Count(body, "fixture-call") != 2 {
		t.Fatalf("unsafe replay payload: %s", body)
	}
}
