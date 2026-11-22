// Package handover coordinates planned transfers through the local proxy and etcd.
package handover

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/ha/internal/authority"
	"github.com/router-for-me/CLIProxyAPI/v8/ha/internal/clock"
	"github.com/router-for-me/CLIProxyAPI/v8/ha/internal/ipc"
)

const (
	drainLimit    = 4 * time.Second
	transferLimit = 5 * time.Second
	targetLimit   = 1500 * time.Millisecond
	retryInterval = 100 * time.Millisecond
)

var (
	ErrInvalidTarget = errors.New("target must be the other node")
	ErrNotWriter     = errors.New("local agent is not the writer")
	ErrBusy          = errors.New("a handover is already in progress")
)

type Result struct {
	authority.Attempt
	StartedAt         time.Time  `json:"started_at"`
	ClosedAt          *time.Time `json:"closed_at,omitempty"`
	DrainedAt         *time.Time `json:"drained_at,omitempty"`
	FreezeConfirmedAt *time.Time `json:"freeze_confirmed_at,omitempty"`
	FrozenDrain       *ipc.Drain `json:"frozen_drain,omitempty"`
	CommittedAt       *time.Time `json:"committed_at,omitempty"`
	FinishedAt        *time.Time `json:"finished_at,omitempty"`
	Incarnation       int64      `json:"target_incarnation,omitempty"`
	Outcome           string     `json:"outcome"`
	Error             string     `json:"error,omitempty"`
}

type Manager struct {
	ctx   context.Context
	node  string
	store *authority.Store
	agent *authority.Agent
	proxy *ipc.Server
	clock clock.Clock

	mu      sync.Mutex
	busy    bool
	results map[string]Result
	order   []string
	workers sync.WaitGroup
}

func New(ctx context.Context, node string, store *authority.Store, agent *authority.Agent, proxy *ipc.Server, c clock.Clock) *Manager {
	m := &Manager{
		ctx: ctx, node: node, store: store, agent: agent, proxy: proxy, clock: c,
		results: make(map[string]Result),
	}
	m.workers.Go(m.recoverCommitted)
	return m
}

func (m *Manager) Wait() {
	// Context cancellation prevents any further starts before waiting.
	m.mu.Lock()
	m.mu.Unlock()
	m.workers.Wait()
}

func (m *Manager) Start(to string) (string, error) {
	if to != "a" && to != "b" || to == m.node {
		return "", ErrInvalidTarget
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.busy {
		return "", ErrBusy
	}
	role, inc, _ := m.agent.Snapshot()
	if role != "writer" || m.ctx.Err() != nil {
		return "", ErrNotWriter
	}
	var random [16]byte
	rand.Read(random[:])
	id := hex.EncodeToString(random[:])
	result := Result{
		Attempt:   authority.Attempt{ID: id, From: m.node, FromIncarnation: inc, To: to, Mode: "normal"},
		StartedAt: time.Now().UTC(), Outcome: "pending",
	}
	m.busy = true
	m.saveLocked(result)
	m.workers.Go(func() {
		m.run(result)
		m.mu.Lock()
		m.busy = false
		m.mu.Unlock()
	})
	return id, nil
}

func (m *Manager) Get(id string) (Result, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	result, ok := m.results[id]
	return result, ok
}

func (m *Manager) saveLocked(result Result) {
	if _, ok := m.results[result.ID]; !ok {
		if len(m.order) == 64 {
			delete(m.results, m.order[0])
			m.order = m.order[1:]
		}
		m.order = append(m.order, result.ID)
	}
	m.results[result.ID] = result
}

func (m *Manager) save(result Result) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.saveLocked(result)
}

func (m *Manager) logState(attempt authority.Attempt, state, reason string) {
	slog.Info("handover_transition", "node", m.node, "attempt", attempt.ID, "incarnation", attempt.FromIncarnation,
		"target", attempt.To, "state", state, "reason", reason)
}

func (m *Manager) finish(result Result, outcome, reason string) {
	m.agent.EndDrain(result.ID)
	now := time.Now().UTC()
	result.FinishedAt = &now
	result.Outcome, result.Error = outcome, reason
	m.logState(result.Attempt, outcome, reason)
	m.save(result)
}

func (m *Manager) prepare(attempt authority.Attempt) (authority.Key[authority.Attempt], error) {
	for {
		prepared, err := m.store.Prepare(m.ctx, attempt)
		if err == nil {
			return prepared, nil
		}
		// A timed-out write may have committed. Resolve by attempt ID before proceeding.
		view, errRead := m.store.Transfer(m.ctx)
		if errRead == nil {
			if view.Attempt.Value.ID == attempt.ID && view.Attempt.Value.State == "prepared" &&
				view.Attempt.Value.FromIncarnation == attempt.FromIncarnation {
				return view.Attempt, nil
			}
			if errors.Is(err, authority.ErrConflict) || view.Incarnation != attempt.FromIncarnation {
				return authority.Key[authority.Attempt]{}, authority.ErrConflict
			}
		}
		if !wait(m.ctx) {
			return authority.Key[authority.Attempt]{}, m.ctx.Err()
		}
	}
}

func (m *Manager) run(result Result) {
	prepared, err := m.prepare(result.Attempt)
	if err != nil {
		m.finish(result, "failed", "prepare_failed")
		return
	}
	result.Attempt = prepared.Value
	m.logState(result.Attempt, "prepared", "")
	m.save(result)
	closed := time.Now().UTC()
	start := m.clock.Now()
	ctx, cancel := context.WithTimeout(m.ctx, transferLimit)
	peer, ok := m.agent.BeginDrain(result.FromIncarnation, result.ID)
	reason := "source_not_serving"
	if ok {
		result.ClosedAt = &closed
		m.logState(result.Attempt, "draining", "")
		m.save(result)
		reason = m.drain(ctx, start, peer, &result)
	}
	if reason == "" && start > 0 && m.clock.Now()-start < int64(transferLimit) {
		committed, errCommit := m.store.Commit(ctx, prepared)
		if errCommit == nil {
			cancel()
			m.awaitTarget(result, committed, m.clock.Now())
			return
		}
		reason = "transfer_unconfirmed"
	}
	cancel()
	if reason == "" {
		reason = "transfer_deadline"
	}
	m.resolveTransfer(result, prepared, reason)
}

func (m *Manager) drain(ctx context.Context, start int64, peer uint64, result *Result) string {
	drainCtx, cancel := context.WithTimeout(ctx, drainLimit)
	defer cancel()
	if err := m.proxy.Command(drainCtx, peer, ipc.Command{Op: "close_admission"}); err != nil {
		return "close_admission_failed"
	}
	for {
		if now := m.clock.Now(); start <= 0 || now <= 0 || now-start >= int64(drainLimit) {
			return "drain_deadline"
		}
		counts, err := m.proxy.Drain(drainCtx, peer)
		if err != nil {
			return "drain_failed"
		}
		if counts.Admitted == 0 && counts.Dispatched == 0 {
			break
		}
		if !wait(drainCtx) {
			return "drain_deadline"
		}
	}
	drained := time.Now().UTC()
	result.DrainedAt = &drained
	m.save(*result)
	if !m.agent.FreezeReads(result.FromIncarnation, result.ID, peer) {
		return "source_not_serving"
	}
	if err := m.proxy.Command(ctx, peer, ipc.Command{Op: "freeze_reads"}); err != nil {
		return "freeze_reads_failed"
	}
	if !m.agent.FenceTransfer(result.FromIncarnation, result.ID, peer) {
		return "source_not_serving"
	}
	// IPC sends the fenced frame before this query. Its reply confirms the
	// proxy has processed the fence without latching it into retirement.
	counts, err := m.proxy.Drain(ctx, peer)
	if err != nil || counts.Admitted != 0 || counts.Dispatched != 0 || counts.Upgraded != 0 {
		return "frozen_drain_failed"
	}
	confirmed := time.Now().UTC()
	result.FreezeConfirmedAt = &confirmed
	result.FrozenDrain = &counts
	m.save(*result)
	return ""
}

func (m *Manager) resolveTransfer(result Result, prepared authority.Key[authority.Attempt], reason string) {
	for m.ctx.Err() == nil {
		view, err := m.store.Transfer(m.ctx)
		if err == nil {
			attempt := view.Attempt.Value
			switch {
			case acquiredFor(view, result.Attempt):
				m.targetAcquired(result, view.Acquired.Mod)
				return
			case attempt.ID == result.ID && attempt.State == "committed":
				m.awaitTarget(result, view.Attempt, m.clock.Now())
				return
			case attempt.ID == result.ID && attempt.State == "cancelled":
				m.cancelled(result, reason, view.Incarnation == result.FromIncarnation)
				return
			case view.Attempt.Mod != prepared.Mod:
				m.finish(result, "failed", "source_authority_lost")
				return
			}
			if _, errCancel := m.store.CancelPrepared(m.ctx, prepared); errCancel == nil {
				m.cancelled(result, reason, view.Incarnation == result.FromIncarnation)
				return
			}
		}
		if !wait(m.ctx) {
			return
		}
	}
}

func (m *Manager) cancelled(result Result, reason string, reopen bool) {
	result.State = "cancelled"
	result.Outcome = "cancelled"
	result.Error = reason
	m.save(result)
	for reopen && m.ctx.Err() == nil {
		done, _ := m.agent.Reopen(m.ctx, result.FromIncarnation, result.ID)
		if done || !wait(m.ctx) {
			break
		}
	}
	m.finish(result, "cancelled", reason)
	m.agent.CampaignNow()
}

func acquiredFor(view authority.TransferView, attempt authority.Attempt) bool {
	return view.Acquired.Mod > attempt.FromIncarnation && view.Acquired.Value.AttemptID == attempt.ID &&
		view.Acquired.Value.Node == attempt.To
}

func (m *Manager) targetAcquired(result Result, incarnation int64) {
	m.agent.FinishTransfer(result.FromIncarnation, result.ID)
	result.State = "committed"
	result.Incarnation = incarnation
	m.finish(result, "acquired", "")
}

func (m *Manager) awaitTarget(result Result, committed authority.Key[authority.Attempt], observed int64) {
	m.agent.FinishTransfer(result.FromIncarnation, result.ID)
	result.Attempt = committed.Value
	now := time.Now().UTC()
	result.CommittedAt = &now
	m.logState(result.Attempt, "committed", "")
	m.save(result)
	for m.ctx.Err() == nil {
		view, err := m.store.Transfer(m.ctx)
		if err == nil {
			switch {
			case acquiredFor(view, result.Attempt):
				m.targetAcquired(result, view.Acquired.Mod)
				return
			case view.Attempt.Value.ID == result.ID && view.Attempt.Value.State == "cancelled":
				m.cancelled(result, "target_timeout", false)
				return
			case view.Attempt.Mod != committed.Mod:
				m.finish(result, "failed", "transfer_superseded")
				return
			}
			if past(m.clock.Now(), observed, targetLimit) {
				if _, errCancel := m.store.CancelCommitted(m.ctx, committed); errCancel == nil {
					m.cancelled(result, "target_timeout", false)
					return
				}
			}
		}
		if !wait(m.ctx) {
			return
		}
	}
}

// Recover a committed attempt if the source agent exited after transfer but
// before resolving it. A restarted source gives the target a full grace period.
func (m *Manager) recoverCommitted() {
	tick := time.NewTicker(500 * time.Millisecond)
	defer tick.Stop()
	var observedRev, observedAt int64
	for {
		select {
		case <-m.ctx.Done():
			return
		case <-tick.C:
		}
		m.mu.Lock()
		busy := m.busy
		m.mu.Unlock()
		if busy {
			observedRev = 0
			continue
		}
		view, err := m.store.Transfer(m.ctx)
		if err != nil {
			continue
		}
		attempt := view.Attempt.Value
		if attempt.From != m.node || attempt.Mode != "normal" || attempt.State != "committed" || view.Incarnation != 0 {
			observedRev = 0
			continue
		}
		now := m.clock.Now()
		if observedRev != view.Attempt.Mod {
			observedRev, observedAt = view.Attempt.Mod, now
		}
		if past(now, observedAt, targetLimit) {
			if _, errCancel := m.store.CancelCommitted(m.ctx, view.Attempt); errCancel == nil {
				m.logState(attempt, "cancelled", "target_timeout")
				m.agent.CampaignNow()
			}
		}
	}
}

func past(now, since int64, interval time.Duration) bool {
	return since > 0 && now-since >= int64(interval)
}

func wait(ctx context.Context) bool {
	timer := time.NewTimer(retryInterval)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
