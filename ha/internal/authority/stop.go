package authority

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"time"

	clientv3 "go.etcd.io/etcd/client/v3"

	"github.com/router-for-me/CLIProxyAPI/v8/ha/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/ha/internal/ipc"
)

type withdrawal struct {
	lease    clientv3.LeaseID
	pid      int
	deadline int64
}

// ShutdownBudget allows for the last local grant to expire and leaves time
// for the revoke and the HTTP server shutdown.
func ShutdownBudget(cfg config.Config) time.Duration {
	return cfg.SelfFence + 2*cfg.CallTimeout + time.Second
}

// Retire permanently excludes this process from campaigning. Complete the
// withdrawal even if the client disconnects while its request is in flight.
func (a *Agent) Retire(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), ShutdownBudget(a.cfg))
	defer cancel()
	return a.withdraw(ctx, true)
}

// Shutdown does not rely on an IPC acknowledgement after SIGTERM. The proxy
// can receive its own SIGTERM before the agent starts shutting down.
func (a *Agent) Shutdown(ctx context.Context) error {
	return a.withdraw(ctx, false)
}

func (a *Agent) withdraw(ctx context.Context, retire bool) error {
	a.stopMu.Lock()
	defer a.stopMu.Unlock()

	a.mu.Lock()
	first := !a.stopped
	if retire {
		a.retired = true
	}
	if first {
		a.stopped = true
		a.withdrawal = withdrawal{lease: a.lease, pid: a.publishedPID, deadline: a.publishedUntil}
		a.lease, a.pending = 0, nil
		a.attempt, a.frozen = "", false
		reason := "shutdown"
		if retire {
			reason = "retire"
		}
		a.clearEpochLocked(reason)
		a.fenceLocked()
	}
	a.mu.Unlock()

	w := &a.withdrawal
	if w.lease == 0 {
		return nil
	}
	if first && w.deadline > 0 {
		peer := a.proxy.Peer()
		if peer.Connected && peer.PID == w.pid {
			if errFence := a.proxy.Command(ctx, peer.ID, ipc.Command{Op: "fence_now", Reason: "retire"}); errFence == nil && retire {
				w.deadline = 0
			}
		}
	}
	if err := a.waitForProxy(ctx, *w); err != nil {
		return err
	}
	w.deadline = 0
	if err := a.store.revoke(ctx, w.lease); err != nil {
		return err
	}
	w.lease = 0
	return nil
}

func proxyPIDGone(pid int) bool {
	_, err := os.Stat("/proc/" + strconv.Itoa(pid))
	return pid > 0 && errors.Is(err, os.ErrNotExist)
}

func (a *Agent) waitForProxy(ctx context.Context, w withdrawal) error {
	if w.deadline == 0 {
		return nil
	}
	// Elapsed monotonic time also provides a conservative bound if boottime
	// becomes unavailable. No grant can have more than SelfFence remaining.
	start := time.Now()
	tick := time.NewTicker(checkInterval)
	defer tick.Stop()
	for {
		now := a.clock.Now()
		if now >= w.deadline || proxyPIDGone(w.pid) || time.Since(start) >= a.cfg.SelfFence {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("wait for proxy fence: %w", ctx.Err())
		case <-tick.C:
		}
	}
}
