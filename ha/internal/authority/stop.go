package authority

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/ha/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/ha/internal/ipc"
)

type withdrawal struct {
	incarnation int64
	pending     *proposal
	pid         int
	deadline    int64
}

// ShutdownBudget allows for the last local grant to expire and the proxy's
// gates to close, and leaves time for settling a pending acquisition, the
// release and the HTTP server shutdown.
func ShutdownBudget(cfg config.Config) time.Duration {
	return cfg.SelfFence + config.FenceSlack + 3*cfg.CallTimeout + time.Second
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
		a.withdrawal = withdrawal{
			incarnation: a.incarnation, pending: a.pending, pid: a.publishedPID, deadline: a.publishedUntil,
		}
		if a.incarnation == 0 && a.owed.incarnation != 0 {
			// A proxy failure cleared the epoch and its release is still owed.
			a.withdrawal.incarnation, a.withdrawal.pid, a.withdrawal.deadline = a.owed.incarnation, a.owed.pid, a.owed.deadline
		}
		a.pending = nil
		a.stopTakeoverTimerLocked()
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
	if w.incarnation == 0 && w.pending == nil {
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
	if w.pending != nil {
		// An acquisition that commits now would block the standby until
		// TakeoverWait, so settle it and release what it won.
		rev, err := a.store.settle(ctx, *w.pending)
		if err != nil {
			return err
		}
		w.pending = nil
		if rev != 0 {
			w.incarnation = rev
		}
	}
	if w.incarnation != 0 {
		if err := a.releaseFenced(ctx, w.incarnation); err != nil {
			return err
		}
		w.incarnation = 0
	}
	return nil
}

func proxyPIDGone(pid int) bool {
	_, err := os.Stat("/proc/" + strconv.Itoa(pid))
	return pid > 0 && errors.Is(err, os.ErrNotExist)
}

// waitForProxy returns once the proxy that received deadline w.deadline has
// closed its gates: FenceSlack after that deadline, as the standby's wait
// assumes, or once its process is gone. A release written earlier would let
// the standby take over while the proxy may still admit requests.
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
		if now >= w.deadline+int64(config.FenceSlack) || proxyPIDGone(w.pid) ||
			time.Since(start) >= a.cfg.SelfFence+config.FenceSlack {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("wait for proxy fence: %w", ctx.Err())
		case <-tick.C:
		}
	}
}
