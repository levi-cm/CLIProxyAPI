package main

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

type probeFunc func(*http.Request) (*http.Response, error)

func (p probeFunc) RoundTrip(r *http.Request) (*http.Response, error) { return p(r) }

func probeState(f *forwarder) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.backends[0].state
}

func TestProbeScheduleAfterCompletion(t *testing.T) {
	// All sleeps in this bubble advance virtual time.
	for _, holding := range []bool{false, true} {
		name := "normal"
		if holding {
			name = "holding"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cfg := labConfig()
				cfg.Backends = []backendConfig{{"a", "http://fixture.invalid", "http://fixture.invalid/readyz"}}
				f := newForwarder(cfg, slog.New(slog.NewJSONHandler(io.Discard, nil)))
				gap := time.Duration(cfg.ProbeInterval)
				if holding {
					f.holding = 1
					gap = time.Duration(cfg.ProbeIntervalHolding)
				}
				var starts []time.Time
				f.probeClient.Transport = probeFunc(func(r *http.Request) (*http.Response, error) {
					starts = append(starts, time.Now())
					if len(starts) == 2 {
						<-r.Context().Done() // timeout this sample
						return nil, r.Context().Err()
					}
					time.Sleep(75 * time.Millisecond)
					return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"state":"serving"}`))}, nil
				})
				ctx, cancel := context.WithCancel(t.Context())
				wait := f.startProbes(ctx)
				synctest.Wait()
				time.Sleep(75*time.Millisecond + gap + time.Duration(cfg.ProbeTimeout))
				synctest.Wait()
				if got := probeState(f); got != "suspect" {
					t.Fatalf("timed-out sample left %s", got)
				}
				time.Sleep(gap)
				synctest.Wait()
				cancel()
				wait()
				if len(starts) != 3 || starts[1].Sub(starts[0]) != 75*time.Millisecond+gap || starts[2].Sub(starts[1]) != time.Duration(cfg.ProbeTimeout)+gap {
					t.Fatalf("unexpected probe starts: %v", starts)
				}
			})
		})
	}
}

func TestInFlightProbeCannotUndoRequestFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := labConfig()
		cfg.Backends = []backendConfig{{"a", "http://fixture.invalid", "http://fixture.invalid/readyz"}}
		f := newForwarder(cfg, slog.New(slog.NewJSONHandler(io.Discard, nil)))
		b := f.backends[0]
		b.state = "serving"
		release := make(chan struct{})
		f.probeClient.Transport = probeFunc(func(r *http.Request) (*http.Response, error) {
			<-release
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"state":"serving","incarnation":1}`))}, nil
		})
		ctx, cancel := context.WithCancel(t.Context())
		wait := f.startProbes(ctx)
		synctest.Wait()
		_, live := f.acquire(ctx, &time.Time{}, true)
		defer live.cancel()
		_, s := f.acquire(ctx, &time.Time{}, true)
		f.failed(b, s, "connection")
		if live.ctx.Err() != nil {
			t.Fatal("one transport failure cut another session")
		}
		s.cancel()
		close(release)
		synctest.Wait()
		if probeState(f) != "suspect" {
			t.Fatal("stale probe restored eligibility")
		}
		time.Sleep(time.Duration(cfg.ProbeInterval))
		synctest.Wait()
		if probeState(f) != "serving" {
			t.Fatal("fresh probe failed to restore eligibility")
		}
		cancel()
		wait()
	})
}

func TestUnconfirmedReadinessSuspendsDispatchWithoutClosingSessions(t *testing.T) {
	a := site(t, "a", "serving", nil)
	b := site(t, "b", "serving", nil)
	f, _ := frontend(t, a, b)
	sample(t, f, 0)
	sample(t, f, 1)
	selected, s := f.acquire(t.Context(), &time.Time{}, true)
	if selected != f.backends[0] {
		t.Fatal("A was not selected")
	}
	defer s.cancel()

	a.state.Store("unrecognized")
	sample(t, f, 0)
	if s.ctx.Err() != nil {
		t.Fatal("unconfirmed readiness closed an admitted session")
	}
	if next, _ := f.acquire(t.Context(), &time.Time{}, false); next != f.backends[1] {
		t.Fatal("new work did not switch to B")
	}
	a.state.Store("fenced")
	sample(t, f, 0)
	if s.ctx.Err() != context.Canceled {
		t.Fatal("confirmed fence did not close the admitted session")
	}
}

func TestProbeStallPreservesLiveSession(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := labConfig()
		cfg.Backends = []backendConfig{{"a", "http://fixture.invalid", "http://fixture.invalid/readyz"}}
		f := newForwarder(cfg, slog.New(slog.NewJSONHandler(io.Discard, nil)))
		b := f.backends[0]
		b.state, b.incarnation = "serving", 1
		_, live := f.acquire(t.Context(), &time.Time{}, true)
		defer live.cancel()
		f.probeClient.Transport = probeFunc(func(r *http.Request) (*http.Response, error) {
			<-r.Context().Done()
			return nil, r.Context().Err()
		})
		ctx, cancel := context.WithCancel(t.Context())
		wait := f.startProbes(ctx)
		defer wait()
		defer cancel()
		time.Sleep(300 * time.Millisecond)
		synctest.Wait()
		if live.ctx.Err() != nil || probeState(f) == "serving" {
			t.Fatalf("a 300ms probe stall left state %s and live session error %v", probeState(f), live.ctx.Err())
		}
	})
}

func TestConfirmProbeFailuresBeforeCutting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := labConfig()
		cfg.Backends = []backendConfig{{"a", "http://fixture.invalid", "http://fixture.invalid/readyz"}}
		f := newForwarder(cfg, slog.New(slog.NewJSONHandler(io.Discard, nil)))
		b := f.backends[0]
		b.state, b.incarnation = "serving", 1
		_, live := f.acquire(t.Context(), &time.Time{}, true)
		defer live.cancel()
		observe := func(state string) {
			f.mu.Lock()
			f.observeProbeLocked(b, state, 1)
			f.mu.Unlock()
		}
		first := time.Now()
		for _, sample := range []struct {
			state string
			after time.Duration
		}{
			{"suspect", 0}, {"suspect", time.Second}, {"serving", 0},
			{"suspect", time.Second}, {"suspect", time.Second}, {"suspect", time.Second},
		} {
			time.Sleep(sample.after)
			observe(sample.state)
			if live.ctx.Err() != nil {
				t.Fatalf("cut at %v before the consecutive failure threshold", time.Since(first))
			}
		}
		time.Sleep(time.Second)
		observe("suspect")
		if state := probeState(f); state != "down" || live.ctx.Err() != context.Canceled {
			t.Fatalf("confirmed failures did not cut: %s, %v", state, live.ctx.Err())
		}
	})
}

func TestTaggedRefusalHoldsOffSameIncarnationReadiness(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := labConfig()
		cfg.Backends = []backendConfig{{"a", "http://fixture.invalid", "http://fixture.invalid/readyz"}}
		f := newForwarder(cfg, slog.New(slog.NewJSONHandler(io.Discard, nil)))
		b := f.backends[0]
		observe := func(inc int64) string {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.observeProbeLocked(b, "serving", inc)
			return b.state
		}
		refuse := func() {
			_, s := f.acquire(t.Context(), &time.Time{}, true)
			f.refusedAdmission(b, s)
			s.cancel()
		}
		observe(1)
		refuse()
		// A node that reports serving but refuses every request must not be
		// marked up by the immediate probe of the next hold.
		if got := observe(1); got != "draining" {
			t.Fatalf("readiness right after a refusal restored %s", got)
		}
		time.Sleep(time.Duration(cfg.ProbeIntervalHolding))
		if got := observe(1); got != "serving" {
			t.Fatalf("readiness one holding interval later left %s", got)
		}
		// A newer grant is trusted at once.
		refuse()
		if got := observe(2); got != "serving" {
			t.Fatalf("newer incarnation after a refusal left %s", got)
		}
	})
}
