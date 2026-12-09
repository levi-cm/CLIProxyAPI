package status

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/ha/internal/authority"
	"github.com/router-for-me/CLIProxyAPI/v8/ha/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/ha/internal/handover"
)

const testToken = "fixture-admin-token"

type reply struct {
	code int
	body string
}

// fakeAgent serves the agent admin API from scripted replies. The last reply
// in each list repeats.
type fakeAgent struct {
	t      *testing.T
	mu     sync.Mutex
	status reply
	starts []reply
	polls  map[string][]handover.Result
	retire reply
	hang   bool // the handover start never answers
	calls  []string
}

func newFakeAgent(t *testing.T, role string) *fakeAgent {
	return &fakeAgent{
		t: t, status: reply{http.StatusOK, `{"role":"` + role + `"}`},
		polls: map[string][]handover.Result{}, retire: reply{code: http.StatusNoContent},
	}
}

func (f *fakeAgent) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer "+testToken {
		f.t.Errorf("%s %s without the admin token", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	f.mu.Lock()
	var answer reply
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/v1/status":
		f.calls = append(f.calls, "status")
		answer = f.status
	case r.Method == http.MethodPost && r.URL.Path == "/v1/handover":
		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body) != 1 || body["to"] != "b" {
			f.t.Errorf("handover body = %v, %v", body, err)
		}
		f.calls = append(f.calls, "start")
		if f.hang {
			f.mu.Unlock()
			<-r.Context().Done()
			return
		}
		answer = next(&f.starts)
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/handover/"):
		id := strings.TrimPrefix(r.URL.Path, "/v1/handover/")
		f.calls = append(f.calls, "poll "+id)
		results, ok := f.polls[id]
		if !ok {
			answer = reply{http.StatusNotFound, `{"error":"attempt_not_found"}`}
			break
		}
		result := results[0]
		if len(results) > 1 {
			f.polls[id] = results[1:]
		}
		data, _ := json.Marshal(result)
		answer = reply{http.StatusOK, string(data)}
	case r.Method == http.MethodPost && r.URL.Path == "/v1/retire":
		f.calls = append(f.calls, "retire "+r.URL.Query().Get("handover"))
		answer = f.retire
	default:
		f.t.Errorf("unexpected request %s %s", r.Method, r.URL)
		answer = reply{code: http.StatusNotFound}
	}
	f.mu.Unlock()
	w.WriteHeader(answer.code)
	_, _ = w.Write([]byte(answer.body))
}

func next(replies *[]reply) reply {
	answer := (*replies)[0]
	if len(*replies) > 1 {
		*replies = (*replies)[1:]
	}
	return answer
}

func (f *fakeAgent) callList() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

func accepted(id string) reply {
	return reply{http.StatusAccepted, `{"attempt_id":"` + id + `"}`}
}

func pending(state string) handover.Result {
	return handover.Result{Attempt: authority.Attempt{State: state}, Outcome: "pending"}
}

func ended(outcome, reason string) handover.Result {
	return handover.Result{Attempt: authority.Attempt{State: "cancelled"}, Outcome: outcome, Error: reason}
}

// virtualClock advances only when the client waits.
type virtualClock struct {
	mu    sync.Mutex
	now   time.Time
	slept time.Duration
}

func (c *virtualClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *virtualClock) Sleep(ctx context.Context, d time.Duration) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
	c.slept += d
	return ctx.Err()
}

type harness struct {
	agent  *fakeAgent
	clock  *virtualClock
	client *retireClient
	logs   *bytes.Buffer
}

func newHarness(t *testing.T, agent *fakeAgent, bound time.Duration) *harness {
	t.Helper()
	server := httptest.NewServer(agent)
	t.Cleanup(server.Close)
	clock := &virtualClock{now: time.Unix(1_000_000, 0)}
	logs := &bytes.Buffer{}
	client := &retireClient{
		base: server.URL, token: testToken, peer: "b", bound: bound, retireTimeout: 5 * time.Second,
		poll: 500 * time.Millisecond, http: server.Client(), now: clock.Now, sleep: clock.Sleep,
		log: slog.New(slog.NewJSONHandler(logs, nil)),
	}
	return &harness{agent: agent, clock: clock, client: client, logs: logs}
}

func (h *harness) run(t *testing.T) error {
	t.Helper()
	return h.client.retire(t.Context(), h.client.runHandover(t.Context()))
}

// messages returns the log message names in order.
func (h *harness) messages(t *testing.T) []string {
	t.Helper()
	var names []string
	for _, line := range strings.Split(strings.TrimSpace(h.logs.String()), "\n") {
		var entry struct {
			Msg string `json:"msg"`
		}
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatalf("log line %q: %v", line, err)
		}
		names = append(names, entry.Msg)
	}
	return names
}

func expect(t *testing.T, what string, got, want []string) {
	t.Helper()
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("%s:\n got %q\nwant %q", what, got, want)
	}
}

func TestRetireHandsOverBeforeRetire(t *testing.T) {
	for _, final := range []handover.Result{pending("committed"), {Attempt: authority.Attempt{State: "committed"}, Outcome: "acquired"}} {
		t.Run(final.Outcome, func(t *testing.T) {
			agent := newFakeAgent(t, "writer")
			agent.starts = []reply{accepted("h1")}
			agent.polls["h1"] = []handover.Result{pending(""), pending("prepared"), final}
			h := newHarness(t, agent, 20*time.Second)
			if err := h.run(t); err != nil {
				t.Fatal(err)
			}
			expect(t, "agent calls", agent.callList(),
				[]string{"status", "start", "poll h1", "poll h1", "poll h1", "retire committed"})
			expect(t, "log", h.messages(t),
				[]string{"retire_handover_started", "retire_handover_committed", "retire_requested", "retire_completed"})
			if h.clock.slept != time.Second {
				t.Fatalf("client waited %s between polls, want 1s", h.clock.slept)
			}
		})
	}
}

func TestRetireAfterHandoverTimeout(t *testing.T) {
	agent := newFakeAgent(t, "writer")
	agent.starts = []reply{accepted("h1")}
	agent.polls["h1"] = []handover.Result{pending("prepared")}
	const bound = 20 * time.Second
	h := newHarness(t, agent, bound)
	h.client.poll = 1500 * time.Millisecond // does not divide the bound
	if err := h.run(t); err != nil {
		t.Fatal(err)
	}
	calls := agent.callList()
	if len(calls) < 3 || calls[len(calls)-1] != "retire timeout" {
		t.Fatalf("retire did not follow the timed-out handover: %q", calls)
	}
	// The bound is respected exactly: waits stop at the deadline.
	if h.clock.slept != bound {
		t.Fatalf("handover waited %s, want the %s bound", h.clock.slept, bound)
	}
	// 13 full waits, one wait cut to the deadline, and a last poll at it.
	if polls := len(calls) - 3; polls != 15 {
		t.Fatalf("polled %d times, want 15", polls)
	}
	expect(t, "log", h.messages(t),
		[]string{"retire_handover_started", "retire_handover_timeout", "retire_requested", "retire_completed"})
}

func TestRetireOnStandby(t *testing.T) {
	for _, role := range []string{"standby", "fenced", "starting"} {
		t.Run(role, func(t *testing.T) {
			agent := newFakeAgent(t, role)
			h := newHarness(t, agent, 20*time.Second)
			if err := h.run(t); err != nil {
				t.Fatal(err)
			}
			expect(t, "agent calls", agent.callList(), []string{"status", "retire skipped"})
			expect(t, "log", h.messages(t), []string{"retire_handover_skipped", "retire_requested", "retire_completed"})
			if h.clock.slept != 0 {
				t.Fatalf("a %s agent waited %s before retiring", role, h.clock.slept)
			}
		})
	}
}

func TestRetireAfterHandoverAPIError(t *testing.T) {
	for _, tc := range []struct {
		name   string
		setup  func(*fakeAgent)
		calls  []string
		logged []string
	}{
		{"status error", func(f *fakeAgent) { f.status = reply{http.StatusInternalServerError, ""} },
			[]string{"status", "retire skipped"}, []string{"retire_handover_skipped"}},
		{"status not JSON", func(f *fakeAgent) { f.status = reply{http.StatusOK, "<html>"} },
			[]string{"status", "retire skipped"}, []string{"retire_handover_skipped"}},
		{"start fails", func(f *fakeAgent) {
			f.starts = []reply{{http.StatusInternalServerError, `{"error":"handover_failed"}`}}
		},
			[]string{"status", "start", "retire failed"}, []string{"retire_handover_failed"}},
		{"no longer writer", func(f *fakeAgent) {
			f.starts = []reply{{http.StatusConflict, `{"error":"` + handover.ErrNotWriter.Error() + `"}`}}
		}, []string{"status", "start", "retire failed"}, []string{"retire_handover_failed"}},
		{"attempt lost", func(f *fakeAgent) { f.starts = []reply{accepted("h1")} },
			[]string{"status", "start", "poll h1", "retire failed"},
			[]string{"retire_handover_started", "retire_handover_failed"}},
		{"prepare failed", func(f *fakeAgent) {
			f.starts = []reply{accepted("h1")}
			f.polls["h1"] = []handover.Result{ended("failed", "prepare_failed")}
		}, []string{"status", "start", "poll h1", "retire failed"},
			[]string{"retire_handover_started", "retire_handover_failed"}},
		{"target timeout", func(f *fakeAgent) {
			f.starts = []reply{accepted("h1")}
			f.polls["h1"] = []handover.Result{ended("cancelled", "target_timeout")}
		}, []string{"status", "start", "poll h1", "retire failed"},
			[]string{"retire_handover_started", "retire_handover_failed"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			agent := newFakeAgent(t, "writer")
			tc.setup(agent)
			h := newHarness(t, agent, 20*time.Second)
			if err := h.run(t); err != nil {
				t.Fatal(err)
			}
			expect(t, "agent calls", agent.callList(), tc.calls)
			expect(t, "log", h.messages(t), append(tc.logged, "retire_requested", "retire_completed"))
		})
	}
}

func TestRetireRetriesDrainDeadline(t *testing.T) {
	agent := newFakeAgent(t, "writer")
	busy := reply{http.StatusConflict, `{"error":"` + handover.ErrBusy.Error() + `"}`}
	agent.starts = []reply{accepted("h1"), busy, busy, accepted("h2")}
	agent.polls["h1"] = []handover.Result{pending("prepared"), ended("cancelled", "drain_deadline")}
	agent.polls["h2"] = []handover.Result{pending("committed")}
	h := newHarness(t, agent, 20*time.Second)
	if err := h.run(t); err != nil {
		t.Fatal(err)
	}
	expect(t, "agent calls", agent.callList(),
		[]string{"status", "start", "poll h1", "poll h1", "start", "start", "start", "poll h2", "retire committed"})
	expect(t, "log", h.messages(t), []string{"retire_handover_started", "retire_handover_retry",
		"retire_handover_started", "retire_handover_committed", "retire_requested", "retire_completed"})
}

func TestRetireDrainRetriesStopAtBound(t *testing.T) {
	agent := newFakeAgent(t, "writer")
	agent.starts = []reply{accepted("h1")}
	agent.polls["h1"] = []handover.Result{ended("cancelled", "drain_deadline")}
	const bound = 2 * time.Second
	h := newHarness(t, agent, bound)
	if err := h.run(t); err != nil {
		t.Fatal(err)
	}
	calls := agent.callList()
	if calls[len(calls)-1] != "retire timeout" || h.clock.slept != bound {
		t.Fatalf("retries did not stop at the bound: waited %s, calls %q", h.clock.slept, calls)
	}
}

func TestRetireBoundStopsHungAgentCall(t *testing.T) {
	agent := newFakeAgent(t, "writer")
	agent.hang = true
	// A short real bound: the context deadline, not the virtual clock, ends the call.
	h := newHarness(t, agent, 300*time.Millisecond)
	if err := h.run(t); err != nil {
		t.Fatal(err)
	}
	expect(t, "agent calls", agent.callList(), []string{"status", "start", "retire timeout"})
	expect(t, "log", h.messages(t), []string{"retire_handover_timeout", "retire_requested", "retire_completed"})
}

func TestRetireHandoverDisabled(t *testing.T) {
	agent := newFakeAgent(t, "writer")
	h := newHarness(t, agent, 0)
	if err := h.run(t); err != nil {
		t.Fatal(err)
	}
	expect(t, "agent calls", agent.callList(), []string{"retire disabled"})
}

func TestRetireReportsUnconfirmedRetire(t *testing.T) {
	agent := newFakeAgent(t, "standby")
	agent.retire = reply{http.StatusServiceUnavailable, `{"error":"retire_unconfirmed"}`}
	h := newHarness(t, agent, 20*time.Second)
	if err := h.run(t); err == nil || !strings.Contains(err.Error(), "HTTP 503") {
		t.Fatalf("retire error = %v, want HTTP 503", err)
	}
}

// TestRetireWiring covers the exported entry point: address, token, peer and
// the marker for the proxy's preStop hook, which is written even on failure.
func TestRetireWiring(t *testing.T) {
	for _, tc := range []struct {
		name   string
		retire reply
		marker string
	}{
		{"committed", reply{code: http.StatusNoContent}, "committed\n"},
		{"retire fails", reply{code: http.StatusServiceUnavailable}, "committed\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			agent := newFakeAgent(t, "writer")
			agent.starts = []reply{accepted("h1")}
			agent.polls["h1"] = []handover.Result{{Outcome: "acquired"}}
			agent.retire = tc.retire
			server := httptest.NewServer(agent)
			t.Cleanup(server.Close)
			_, port, err := net.SplitHostPort(server.Listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			cfg := config.Config{
				Node: "a", Socket: filepath.Join(dir, "agent.sock"), SelfFence: 4 * time.Second,
				CallTimeout: 400 * time.Millisecond, RetireHandoverTimeout: 20 * time.Second,
				Status: config.Status{Listen: "0.0.0.0:" + port, TokenFile: filepath.Join(dir, "token")},
			}
			if errWrite := os.WriteFile(cfg.Status.TokenFile, []byte(testToken+"\n"), 0o600); errWrite != nil {
				t.Fatal(errWrite)
			}
			errRetire := Retire(t.Context(), cfg)
			if (errRetire == nil) != (tc.retire.code == http.StatusNoContent) {
				t.Fatalf("Retire returned %v", errRetire)
			}
			expect(t, "agent calls", agent.callList(), []string{"status", "start", "poll h1", "retire committed"})
			if marker, errRead := os.ReadFile(RetiredMarker(cfg)); errRead != nil || string(marker) != tc.marker {
				t.Fatalf("marker = %q, %v", marker, errRead)
			}
		})
	}
}

func TestReportedHandover(t *testing.T) {
	for value, want := range map[string]string{
		"committed": "committed", "timeout": "timeout", "skipped": "skipped", "failed": "failed",
		"disabled": "disabled", "": "unreported", "x\nforged": "unreported",
	} {
		if got := reportedHandover(value); got != want {
			t.Errorf("reportedHandover(%q) = %q, want %q", value, got, want)
		}
	}
}
