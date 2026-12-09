package ha

import (
	"context"
	"errors"
	"net/http"
)

// An HA refusal or fenced work is never a credential result. These helpers
// let result accounting recognise them, and let Gate H tell the client that
// no provider saw a refused request.

const (
	// EgressRefusedHeader tags the egress gateway's 503 refusal. The gateway
	// strips it from upstream responses. It is trusted only on the gateway's
	// own CONNECT response or on a plain-HTTP request sent through it.
	EgressRefusedHeader = "X-CLIProxy-Egress-Refused"
	// EgressRefusedReason is the reason phrase of the gateway's refusal.
	EgressRefusedReason = "cliproxy-ha egress refused"
)

// requestState is what result accounting needs from a Gate H admission.
// Execution contexts carry it instead of the admission itself.
type requestState struct {
	c *Client
	// Authority when the request was admitted.
	incarnation int64
	fences      int64
	// Guarded by c.mu.
	fenced         bool
	refused        bool // the egress gateway refused an upstream attempt
	reached        bool // an upstream attempt reached a provider
	refreshRefused bool // HA refused the refresh the next failure prompted
}

type admissionKey struct{}

func stateFrom(ctx context.Context) *requestState {
	if ctx == nil {
		return nil
	}
	s, _ := ctx.Value(admissionKey{}).(*requestState)
	return s
}

// WithAdmissionFrom copies the Gate H admission of the request context from
// into ctx. Handlers build execution contexts from context.Background(), so
// the admission must be carried over explicitly.
func WithAdmissionFrom(ctx, from context.Context) context.Context {
	if s := stateFrom(from); s != nil && ctx != nil {
		return context.WithValue(ctx, admissionKey{}, s)
	}
	return ctx
}

// SkipResult reports whether an upstream attempt's result must leave the
// credential untouched, and records the outcome for NotAdmitted. It skips an
// egress refusal; any result of fenced work or of work admitted under an
// authority this node no longer holds; a failure whose refresh HA refused;
// and, in enforce mode, any result while this node is not the writer. status
// is the attempt's HTTP status (0 for a transport error) and headers its
// response headers. It is false when HA mode is off.
func SkipResult(ctx context.Context, success bool, status int, headers http.Header) bool {
	c := Default()
	if c == nil {
		return false
	}
	refused := !success && egressRefused(ctx, status, headers)
	c.mu.Lock()
	defer c.mu.Unlock()
	enforce := c.mode == ModeEnforce
	skip := refused || (enforce && !c.evaluateLocked(c.clock.NowBoottimeNs()))
	if s := stateFrom(ctx); s != nil && s.c == c {
		if refused {
			s.refused = true
		} else {
			s.reached = true
		}
		changed := s.incarnation != c.auth.Incarnation || s.fences != c.fences.Load()
		skip = skip || s.fenced || (enforce && changed) || (!success && s.refreshRefused)
		if !success {
			s.refreshRefused = false
		}
	}
	return skip
}

func (s *requestState) markRefreshRefused() {
	if s == nil {
		return
	}
	s.c.mu.Lock()
	s.refreshRefused = true
	s.c.mu.Unlock()
}

// NoteReached records that the request in ctx reached a provider. A stream
// whose first payload arrived is not replayable, however it ends.
func NoteReached(ctx context.Context) {
	if s := stateFrom(ctx); s != nil {
		s.c.mu.Lock()
		s.reached = true
		s.c.mu.Unlock()
	}
}

// RefreshRefused applies Gate R to a refresh prompted by a failed request.
// On refusal it marks the request, so that failure is not counted against
// the credential even if authority returns meanwhile.
func RefreshRefused(ctx context.Context) bool {
	if RefreshGate() == nil {
		return false
	}
	stateFrom(ctx).markRefreshRefused()
	return true
}

// NoteRefreshError marks the request in ctx when HA refused the refresh its
// failure prompted (Gate R or the egress gateway), so that failure is not
// counted against the credential.
func NoteRefreshError(ctx context.Context, err error) {
	if errors.Is(err, ErrNotWriter) {
		stateFrom(ctx).markRefreshRefused()
	}
}

// NotAdmitted reports that the egress gateway refused the request's upstream
// attempts and no attempt reached a provider, so another site may replay it.
// A fenced request may have had an attempt in flight and is never reported.
func (a *Admission) NotAdmitted() bool {
	if a == nil {
		return false
	}
	a.c.mu.Lock()
	defer a.c.mu.Unlock()
	return a.state.refused && !a.state.reached && !a.state.fenced
}
