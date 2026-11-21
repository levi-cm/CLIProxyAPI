package auth

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/ha"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/ha/hatest"
)

func TestAutoRefreshStandbySchedulesOneRetry(t *testing.T) {
	agent := hatest.NewAgent(t)
	client := ha.New(ha.Options{SocketPath: agent.Path, Clock: hatest.NewFakeClock()})
	go client.Run(t.Context())
	prev := ha.Default()
	ha.SetDefault(client)
	t.Cleanup(func() { ha.SetDefault(prev) })
	agent.Accept()
	agent.SendAuthority(ha.Authority{Seq: 1, Role: ha.RoleStandby, Admission: "closed"})
	client.MarkStarted()
	hatest.WaitFor(t, "standby readiness", func() bool {
		state, _ := client.ReadyState()
		return state == ha.StateStandby
	})

	synctest.Test(t, func(t *testing.T) {
		manager := NewManager(nil, nil, nil)
		exec := &countingRefreshExecutor{id: "fixture-refresh"}
		manager.RegisterExecutor(exec)
		credential := &Auth{
			ID: "due-fixture", Provider: exec.id,
			LastRefreshedAt: time.Now().Add(-time.Hour),
			Metadata: map[string]any{
				"refresh_token":            "fixture",
				"refresh_interval_seconds": 60,
			},
		}
		if _, err := manager.Register(t.Context(), credential); err != nil {
			t.Fatal(err)
		}
		now := time.Now()
		loop := newAuthAutoRefreshLoop(manager, time.Second, 1)
		manager.refreshLoop = loop
		loop.rebuild(now)
		loop.handleDue(t.Context(), now)
		if got := len(loop.jobs); got != 1 {
			t.Fatalf("due credential queued %d jobs, want 1", got)
		}
		go loop.worker(t.Context())
		synctest.Wait()
		loop.applyDirty(now)
		want := now.Add(5 * time.Second)
		if next, ok := loop.peek(); !ok || !next.Equal(want) {
			t.Fatalf("next refresh = %v, want %v", next, want)
		}
		if due := loop.popDue(want.Add(-time.Nanosecond)); len(due) != 0 {
			t.Fatalf("early retry: %v", due)
		}
		if due := loop.popDue(want); len(due) != 1 || due[0] != credential.ID {
			t.Fatalf("due at retry = %v, want [%s]", due, credential.ID)
		}
		if calls := exec.refreshCalls.Load(); calls != 0 {
			t.Fatalf("standby called the refresh executor %d times", calls)
		}
	})
}
