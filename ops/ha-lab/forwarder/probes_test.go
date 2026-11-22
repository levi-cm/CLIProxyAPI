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
				if got := probeState(f); got != "down" {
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
		_, s := f.acquire(ctx, &time.Time{}, true)
		f.failed(b, s, "connection")
		s.cancel()
		close(release)
		synctest.Wait()
		if probeState(f) != "down" {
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
