package authority

import (
	"context"

	"github.com/router-for-me/CLIProxyAPI/v8/ha/internal/ipc"
)

func (a *Agent) BeginDrain(incarnation int64, attempt string) (uint64, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.stopped || a.incarnation != incarnation || a.attempt != "" {
		return 0, false
	}
	a.attempt = attempt
	a.publishLocked()
	role, _, _ := a.snapshotLocked(a.clock.Now())
	return a.probedPeer, role == "writer" && a.liveLocked()
}

func (a *Agent) sameDrainLocked(inc int64, attempt string) bool {
	return !a.stopped && a.incarnation == inc && a.attempt == attempt && a.liveLocked()
}

func (a *Agent) FreezeReads(inc int64, attempt string, peer uint64) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	role, _, _ := a.snapshotLocked(a.clock.Now())
	if role != "writer" || !a.sameDrainLocked(inc, attempt) || peer != a.probedPeer {
		return false
	}
	a.frozen = true
	a.publishLocked()
	return true
}

func (a *Agent) FenceTransfer(inc int64, attempt string, peer uint64) bool {
	a.mu.Lock()
	role, _, _ := a.snapshotLocked(a.clock.Now())
	if role != "writer" || !a.sameDrainLocked(inc, attempt) || peer != a.probedPeer || !a.frozen {
		a.mu.Unlock()
		return false
	}
	a.paused = true
	a.generation++
	a.transitionLocked("fenced", "handover_transfer")
	a.publishLocked()
	a.fenceLocked()
	a.mu.Unlock()
	return true
}

func (a *Agent) FinishTransfer(inc int64, attempt string) {
	a.mu.Lock()
	if a.incarnation == inc && a.attempt == attempt {
		a.clearEpochLocked("handover_committed")
	}
	a.mu.Unlock()
	signal(a.wake)
}

// EndDrain clears the frame latch after the attempt has resolved in etcd.
func (a *Agent) EndDrain(attempt string) {
	a.mu.Lock()
	if a.attempt == attempt {
		a.attempt, a.frozen, a.paused = "", false, false
		a.generation++
		a.publishLocked()
	}
	a.mu.Unlock()
	signal(a.wake)
}

// Reopen must be called only after reading a confirmed cancellation. Before
// reopening, revalidate the source incarnation and require a proxy acknowledgement.
func (a *Agent) Reopen(ctx context.Context, inc int64, attempt string) (bool, error) {
	a.mu.Lock()
	ours := !a.stopped && a.incarnation == inc && a.attempt == attempt
	peer := a.probedPeer
	a.mu.Unlock()
	if !ours {
		return true, nil
	}
	current, err := a.Revalidate(ctx)
	if err != nil {
		return false, err
	}
	if current != inc {
		signal(a.wake)
		return true, nil
	}
	if errCommand := a.proxy.Command(ctx, peer, ipc.Command{Op: "reopen"}); errCommand != nil {
		return false, errCommand
	}
	a.mu.Lock()
	if a.sameDrainLocked(inc, attempt) && a.probedPeer == peer && a.fencing == 0 {
		a.attempt, a.frozen, a.paused = "", false, false
		a.generation++
		if now := a.clock.Now(); now > 0 && now < a.deadline {
			a.transitionLocked("writer", "handover_cancelled")
		}
		a.publishLocked()
		a.mu.Unlock()
		signal(a.renewWake)
		return true, nil
	}
	a.mu.Unlock()
	return false, nil
}

func (a *Agent) CampaignNow() { signal(a.wake) }
