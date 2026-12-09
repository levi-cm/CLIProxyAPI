package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"sync/atomic"
	"time"
)

const (
	maxReplayBody   = 32 << 20
	maxReservedBody = 256 << 20
	maxHolding      = 128
)

var errNotAdmitted = errors.New("backend refused admission")

type upstreamDialError struct{ error }

func (e *upstreamDialError) Unwrap() error { return e.error }

// writeGuard proves whether an attempt sent any byte to its backend. The
// transport keeps request context values for the dial, so dialBackend wraps
// the attempt's connection with it.
type writeGuard struct{ state atomic.Int32 } // 0 unused, 1 written, 2 sealed

type writeGuardKey struct{}

func (g *writeGuard) begin() bool { return g.state.CompareAndSwap(0, 1) || g.state.Load() == 1 }

// seal forbids later writes and reports whether none had started.
func (g *writeGuard) seal() bool { return g.state.CompareAndSwap(0, 2) }

type guardedConn struct {
	net.Conn
	guard *writeGuard
}

func (c guardedConn) Write(p []byte) (int, error) {
	if !c.guard.begin() {
		return 0, net.ErrClosed
	}
	return c.Conn.Write(p)
}

// A request gets one hold window across all attempts. Registration and
// selection share the transition lock so mark-down cannot miss a new session.
func (f *forwarder) acquire(ctx context.Context, until *time.Time, register bool) (*backend, *session) {
	f.mu.Lock()
	defer f.mu.Unlock()
	held := false
	defer func() {
		if held {
			f.holding--
		}
	}()
	for ctx.Err() == nil && (until.IsZero() || time.Now().Before(*until)) {
		var selected *backend
		for _, b := range f.backends {
			if b.state == "serving" && (selected == nil || b.incarnation > selected.incarnation) {
				selected = b
			}
		}
		if selected != nil {
			if !register {
				return selected, nil
			}
			sessionCtx, cancel := context.WithCancel(ctx)
			s := &session{ctx: sessionCtx, cancel: cancel, incarnation: selected.incarnation}
			selected.sessions[s] = struct{}{}
			return selected, s
		}
		if !held {
			if f.holding >= maxHolding {
				f.holdOverflow++
				return nil, nil
			}
			if f.holding == 0 {
				close(f.holdStarted)
				f.holdStarted = make(chan struct{})
				for _, b := range f.backends {
					if b.probeCancel != nil {
						b.probeCancel()
					}
				}
			}
			f.holding++
			held = true
			if until.IsZero() {
				*until = time.Now().Add(time.Duration(f.cfg.HoldMax))
			}
		}
		change := f.changed
		f.mu.Unlock()
		timer := time.NewTimer(time.Until(*until))
		select {
		case <-change:
		case <-ctx.Done():
		case <-timer.C:
		}
		timer.Stop()
		f.mu.Lock()
	}
	return nil, nil
}

func unavailable(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "1")
	// A client may still be waiting for 100 Continue with a large upload.
	w.Header().Set("Connection", "close")
	http.Error(w, "no backend available", http.StatusServiceUnavailable)
}

type requestBody struct {
	once io.ReadCloser
	data []byte
}

func (b *requestBody) reader() io.ReadCloser {
	if b.once != nil {
		return b.once
	}
	if len(b.data) == 0 {
		return nil
	}
	return io.NopCloser(bytes.NewReader(b.data))
}

func (f *forwarder) reserve(n int64) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.reservedBytes+n > maxReservedBody {
		f.bodyOverflow++
		return false
	}
	f.reservedBytes += n
	return true
}

func readBody(r *http.Request, n int64) (requestBody, error) {
	if r.ContentLength >= 0 {
		data := make([]byte, n)
		_, err := io.ReadFull(r.Body, data)
		return requestBody{data: data}, err
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, n))
	if len(data) > maxReplayBody {
		// Chunked upload larger than the replay envelope: send the prefix and
		// the still-streaming tail exactly once.
		return requestBody{once: io.NopCloser(io.MultiReader(bytes.NewReader(data), r.Body))}, err
	}
	return requestBody{data: data}, err
}

func (f *forwarder) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/forwarder/status" {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", "GET")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		f.status(w)
		return
	}
	var until time.Time
	var body requestBody
	switch {
	case r.Body == nil || r.ContentLength == 0:
	case r.ContentLength > maxReplayBody:
		body.once = r.Body
	default:
		// Don't start reading an upload while waiting for a serving node.
		if b, _ := f.acquire(r.Context(), &until, false); b == nil {
			unavailable(w)
			return
		}
		n := r.ContentLength
		if n < 0 {
			n = maxReplayBody + 1
		}
		if !f.reserve(n) {
			unavailable(w)
			return
		}
		var err error
		body, err = readBody(r, n)
		if body.once == nil {
			// A short chunked body needed a full-size reservation only while
			// its length was unknown.
			used := int64(len(body.data))
			f.reserve(used - n)
			n = used
		}
		defer f.reserve(-n)
		if err != nil {
			http.Error(w, "incomplete request body", http.StatusBadRequest)
			return
		}
	}
	for {
		b, s := f.acquire(r.Context(), &until, true)
		if b == nil {
			unavailable(w)
			return
		}
		if !f.attempt(w, r, &body, b, s) {
			return
		}
		if until.IsZero() {
			until = time.Now().Add(time.Duration(f.cfg.HoldMax))
		}
	}
}

type responseBody struct {
	io.ReadCloser
	onError func()
}

func (b responseBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil && err != io.EOF {
		b.onError()
	}
	return n, err
}

func isConnectionError(err error) bool {
	var network net.Error
	var certificate *tls.CertificateVerificationError
	var record tls.RecordHeaderError
	return errors.As(err, &network) || errors.As(err, &certificate) || errors.As(err, &record) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, net.ErrClosed) || errors.Is(err, io.ErrClosedPipe)
}

func (f *forwarder) attempt(w http.ResponseWriter, r *http.Request, body *requestBody, b *backend, s *session) bool {
	defer func() {
		f.mu.Lock()
		delete(b.sessions, s)
		s.cancel()
		f.mu.Unlock()
	}()
	guard := new(writeGuard)
	req := r.WithContext(context.WithValue(s.ctx, writeGuardKey{}, guard))
	req.Body = body.reader()
	retry := false
	p := httputil.ReverseProxy{
		Transport: f.transport, FlushInterval: -1,
		Rewrite: func(p *httputil.ProxyRequest) { p.SetURL(b.base) },
		ModifyResponse: func(resp *http.Response) error {
			if resp.StatusCode == http.StatusServiceUnavailable && resp.Header.Get("X-CLIProxy-Not-Admitted") == "1" {
				f.refusedAdmission(b, s)
				if body.once == nil {
					retry = true
					return errNotAdmitted
				}
				return nil
			}
			f.mu.Lock()
			s.downstream, _ = r.Context().Value(clientConnKey{}).(net.Conn)
			err := s.ctx.Err()
			f.mu.Unlock()
			if err != nil {
				return err
			}
			// An upgrade body must retain the transport's io.ReadWriteCloser.
			if resp.StatusCode != http.StatusSwitchingProtocols {
				resp.Body = responseBody{resp.Body, func() { f.failed(b, s, "response_read") }}
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			if errors.Is(err, errNotAdmitted) {
				return
			}
			var errDial *upstreamDialError
			if errors.As(err, &errDial) {
				// TCP never connected, so the transport could not write
				// headers or read even a streaming request body.
				f.failed(b, s, "dial")
				retry = true
				return
			}
			// A mark-down or newer incarnation cancelled the attempt before a
			// byte went out, e.g. while it was still dialing: hold it again.
			if s.ctx.Err() != nil && r.Context().Err() == nil && body.once == nil && guard.seal() {
				retry = true
				return
			}
			if isConnectionError(err) {
				f.failed(b, s, "connection")
			}
			http.Error(w, "backend connection failed", http.StatusBadGateway)
		},
	}
	p.ServeHTTP(w, req)
	return retry
}
