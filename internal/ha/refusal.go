package ha

import (
	"context"
	"net/http"
	"strings"
)

// An HA refusal is never a credential failure. These helpers let result
// accounting recognise refusals and fenced work, and let Gate H tell the
// client that no provider saw a refused request.

const (
	// EgressRefusedHeader tags the egress gateway's plain-HTTP refusal. The
	// gateway strips it from upstream responses, so a provider cannot forge it.
	EgressRefusedHeader = "X-CLIProxy-Egress-Refused"
	// EgressRefusedReason is the gateway's CONNECT reason phrase. Go's HTTP
	// transport reports it as the text of the proxy CONNECT error.
	EgressRefusedReason = "cliproxy-ha egress refused"
)

type admissionKey struct{}

func admissionFrom(ctx context.Context) *Admission {
	if ctx == nil {
		return nil
	}
	a, _ := ctx.Value(admissionKey{}).(*Admission)
	return a
}

// WithAdmissionFrom copies the Gate H admission of the request context from
// into ctx. Handlers build execution contexts from context.Background(), so
// the admission must be carried over explicitly.
func WithAdmissionFrom(ctx, from context.Context) context.Context {
	if a := admissionFrom(from); a != nil && ctx != nil {
		return context.WithValue(ctx, admissionKey{}, a)
	}
	return ctx
}

// EgressRefused reports whether a failed upstream attempt is the egress
// gateway's refusal or a failed dial to the gateway: no provider saw it.
// status is the attempt's HTTP status, 0 for a transport error. A failed
// proxy dial reads "proxyconnect" from net/http and "dial HTTP proxy failed"
// from sdk/proxyutil.
func EgressRefused(status int, message string, headers http.Header) bool {
	switch status {
	case 0:
		return strings.Contains(message, EgressRefusedReason) || strings.Contains(message, "proxyconnect") ||
			strings.Contains(message, "dial HTTP proxy failed")
	case http.StatusServiceUnavailable:
		return headers.Get(EgressRefusedHeader) == "1"
	default:
		return false
	}
}

// SkipFailedResult reports whether a failed upstream attempt must leave the
// credential untouched: an egress refusal, work of a fenced request, a failure
// whose refresh Gate R refused, or any failure while this node may not refresh
// credentials (a standby, or a writer about to lose its grant). It is false
// when HA mode is off.
func SkipFailedResult(ctx context.Context, status int, message string, headers http.Header) bool {
	c := Default()
	if c == nil {
		return false
	}
	refused := EgressRefused(status, message, headers)
	if admissionFrom(ctx).recordFailure(refused) || refused {
		return true
	}
	return !c.Observe() && !c.MayRefresh()
}

// recordFailure notes a failed upstream attempt and reports whether the
// request was fenced or Gate R refused the refresh this failure prompted.
func (a *Admission) recordFailure(refused bool) bool {
	if a == nil {
		return false
	}
	a.c.mu.Lock()
	defer a.c.mu.Unlock()
	if refused {
		a.refused = true
	} else {
		a.reached = true
	}
	skip := a.fenced || a.refreshRefused
	a.refreshRefused = false
	return skip
}

// RefreshRefused applies Gate R to a refresh prompted by a failed request.
// On refusal it marks the request's admission, so that failure is not
// counted against the credential even if authority returns meanwhile.
func RefreshRefused(ctx context.Context) bool {
	if RefreshGate() == nil {
		return false
	}
	if a := admissionFrom(ctx); a != nil {
		a.c.mu.Lock()
		a.refreshRefused = true
		a.c.mu.Unlock()
	}
	return true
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
	return a.refused && !a.reached && !a.fenced
}
