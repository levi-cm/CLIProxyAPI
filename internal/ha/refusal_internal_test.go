package ha

import (
	"context"
	"testing"
	"time"
)

type stillClock struct{}

func (stillClock) NowBoottimeNs() int64                  { return int64(time.Second) }
func (stillClock) AfterFunc(time.Duration, func()) Timer { return stopped{} }

type stopped struct{}

func (stopped) Stop() bool { return false }

// Finding 11: execution contexts carry only the admission's accounting state.
// It holds no request context, so pooled execution contexts such as Codex
// WebSocket sessions do not keep a finished request alive.
func TestExecutionContextCarriesOnlyAccountingState(t *testing.T) {
	c := New(Options{Clock: stillClock{}})
	c.ApplyAuthority(Authority{Seq: 1, Role: RoleWriter, Mode: string(ModeEnforce), Incarnation: 1,
		ValidUntilBoottimeNs: int64(time.Hour), Admission: "open"})
	admission, err := c.Admit(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer admission.Done()
	exec := WithAdmissionFrom(context.Background(), admission.Context())
	switch v := exec.Value(admissionKey{}).(type) {
	case *requestState:
		if v != admission.state {
			t.Fatal("execution context carries another admission's state")
		}
	default:
		t.Fatalf("execution context carries %T", v)
	}
}

// Round 2, item 2: gateway addresses compare in one form, without name
// resolution.
func TestGatewayKey(t *testing.T) {
	for in, want := range map[string]string{
		"127.0.0.1:18080":          "127.0.0.1:18080",
		"localhost:18080":          "127.0.0.1:18080",
		"LocalHost.:18080":         "127.0.0.1:18080",
		"gateway.localhost:18080":  "127.0.0.1:18080",
		"[::1]:18080":              "127.0.0.1:18080",
		"127.0.0.2:18080":          "127.0.0.1:18080",
		" http://localhost:18080 ": "127.0.0.1:18080",
		"http://localhost":         "127.0.0.1:80",
		"[::ffff:192.0.2.1]:3128":  "192.0.2.1:3128",
		"Gateway.Example:3128":     "gateway.example:3128",
		"127.0.0.1":                "",
		":18080":                   "",
		"":                         "",
	} {
		if got := gatewayKey(in); got != want {
			t.Errorf("gatewayKey(%q) = %q, want %q", in, got, want)
		}
	}
}
