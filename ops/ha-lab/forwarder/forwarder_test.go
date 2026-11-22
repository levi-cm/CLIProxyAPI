package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type fixture struct {
	server      *httptest.Server
	state       atomic.Value
	calls       atomic.Int64
	incarnation atomic.Int64
	cfg         backendConfig
}

func site(t *testing.T, name, state string, handler http.HandlerFunc) *fixture {
	t.Helper()
	b := new(fixture)
	b.state.Store(state)
	b.incarnation.Store(1)
	b.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/readyz" {
			state := b.state.Load().(string)
			if state != "serving" {
				w.WriteHeader(503)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"state": state, "incarnation": b.incarnation.Load()})
			return
		}
		b.calls.Add(1)
		if handler != nil {
			handler(w, r)
		} else {
			_, _ = io.WriteString(w, name)
		}
	}))
	t.Cleanup(b.server.Close)
	b.cfg = backendConfig{name, b.server.URL, b.server.URL + "/readyz"}
	return b
}
func labConfig() config {
	return config{HoldMax: duration(2 * time.Second), ProbeInterval: duration(250 * time.Millisecond),
		ProbeIntervalHolding: duration(100 * time.Millisecond), ProbeTimeout: duration(200 * time.Millisecond)}
}
func frontend(t *testing.T, backends ...*fixture) (*forwarder, *httptest.Server) {
	t.Helper()
	cfg := labConfig()
	for _, b := range backends {
		cfg.Backends = append(cfg.Backends, b.cfg)
	}
	f := newForwarder(cfg, slog.New(slog.NewJSONHandler(io.Discard, nil)))
	s := httptest.NewUnstartedServer(f)
	s.Config.ConnContext = newServer(t.Context(), f).ConnContext
	s.Start()
	s.Client().Timeout = 5 * time.Second
	t.Cleanup(s.Close)
	return f, s
}
func sample(t *testing.T, f *forwarder, i int) {
	t.Helper()
	b := f.backends[i]
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	state, inc := f.probe(ctx, b)
	f.mu.Lock()
	f.observeProbeLocked(b, state, inc)
	f.mu.Unlock()
}
func get(t *testing.T, s *httptest.Server, path string) (int, string) {
	t.Helper()
	resp, err := s.Client().Get(s.URL + path)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, errRead := io.ReadAll(resp.Body)
	if errRead != nil {
		t.Fatal(errRead)
	}
	return resp.StatusCode, string(data)
}
func await(t *testing.T, c <-chan struct{}) {
	t.Helper()
	select {
	case <-c:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for event")
	}
}

func TestConfigOrderFenceAndStatus(t *testing.T) {
	a := site(t, "a", "serving", nil)
	b := site(t, "b", "serving", nil)
	f, s := frontend(t, a, b)
	sample(t, f, 1)
	sample(t, f, 0)
	if code, body := get(t, s, "/v1/models"); code != 200 || body != "a" {
		t.Fatal(code, body)
	}
	a.state.Store("fenced")
	sample(t, f, 0)
	if code, body := get(t, s, "/v1/models"); code != 200 || body != "b" {
		t.Fatal(code, body)
	}
	_, body := get(t, s, "/forwarder/status")
	var status struct {
		Backends []struct {
			Name, State string
			LastProbe   time.Time `json:"last_probe"`
			Count       int       `json:"mark_down_count"`
		}
	}
	if err := json.Unmarshal([]byte(body), &status); err != nil {
		t.Fatal(err)
	}
	if len(status.Backends) != 2 || status.Backends[0].State != "fenced" || status.Backends[0].Count != 1 || status.Backends[0].LastProbe.IsZero() {
		t.Fatal(body)
	}
}

func TestNewerPeerCutsOlderAndRejectsStaleReadiness(t *testing.T) {
	gone := make(chan struct{})
	a := site(t, "a", "serving", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintln(w, "data: old")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
		close(gone)
	})
	a.incarnation.Store(10)
	b := site(t, "b", "serving", nil)
	b.incarnation.Store(12)
	f, frontend := frontend(t, a, b)
	sample(t, f, 0)
	resp, err := frontend.Client().Get(frontend.URL + "/stream")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	stream := bufio.NewReader(resp.Body)
	if line, errRead := stream.ReadString('\n'); errRead != nil || line != "data: old\n" {
		t.Fatalf("%q: %v", line, errRead)
	}

	sample(t, f, 1)
	select {
	case <-gone:
	case <-time.After(time.Second):
		t.Fatal("newer incarnation did not cut the older stream")
	}
	if _, errRead := stream.ReadByte(); errRead == nil {
		t.Fatal("older stream survived the newer peer")
	}
	sample(t, f, 0) // Delayed serving response for incarnation 10.
	if code, body := get(t, frontend, "/new"); code != 200 || body != "b" {
		t.Fatalf("stale sample overrode newer peer: %d %q", code, body)
	}
	b.state.Store("fenced")
	sample(t, f, 1)
	sample(t, f, 0)
	if state := probeState(f); state != "down" {
		t.Fatalf("older serving sample restored eligibility after the newer peer fenced: %s", state)
	}
}

func TestHoldingStartsImmediateProbeAndReleases(t *testing.T) {
	a := site(t, "a", "standby", nil)
	first := make(chan struct{})
	cancelled := make(chan struct{})
	var probes atomic.Int64
	prober := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if probes.Add(1) == 1 {
			close(first)
			<-r.Context().Done()
			close(cancelled)
			return
		}
		_, _ = io.WriteString(w, `{"state":"serving","incarnation":2}`)
	}))
	defer prober.Close()
	a.cfg.ReadyURL = prober.URL
	f, s := frontend(t, a)
	f.cfg.ProbeInterval = duration(time.Hour)
	f.cfg.ProbeTimeout = duration(time.Hour)
	ctx, cancel := context.WithCancel(t.Context())
	wait := f.startProbes(ctx)
	defer func() { cancel(); wait() }()
	await(t, first)
	if code, body := get(t, s, "/held"); code != 200 || body != "a" {
		t.Fatal(code, body)
	}
	await(t, cancelled)
	if a.calls.Load() != 1 {
		t.Fatal(a.calls.Load())
	}
}

func TestHoldExpiry(t *testing.T) {
	a := site(t, "a", "starting", nil)
	f, s := frontend(t, a)
	f.cfg.HoldMax = duration(20 * time.Millisecond)
	resp, err := s.Client().Post(s.URL+"/upload", "text/plain", strings.NewReader("fixture"))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 503 || resp.Header.Get("Retry-After") != "1" || a.calls.Load() != 0 {
		t.Fatal(resp.Status, a.calls.Load())
	}
}

func TestTaggedRefusalReplaysBodyExactly(t *testing.T) {
	for _, chunked := range []bool{false, true} {
		t.Run(fmt.Sprintf("chunked=%t", chunked), func(t *testing.T) {
			payload := bytes.Repeat([]byte("fixture\x00"), 2048)
			a := site(t, "a", "serving", func(w http.ResponseWriter, r *http.Request) {
				data, _ := io.ReadAll(r.Body)
				if !bytes.Equal(data, payload) {
					t.Error("first body differs")
				}
				w.Header().Set("X-CLIProxy-Not-Admitted", "1")
				http.Error(w, "not admitted", 503)
			})
			b := site(t, "b", "serving", func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "POST" || r.URL.RequestURI() != "/v1/test?x=1" || r.Header.Get("X-Fixture") != "ok" {
					t.Error("request metadata changed")
				}
				_, _ = io.Copy(w, r.Body)
			})
			f, s := frontend(t, a, b)
			sample(t, f, 0)
			sample(t, f, 1)
			req, _ := http.NewRequest("POST", s.URL+"/v1/test?x=1", bytes.NewReader(payload))
			req.Header.Set("X-Fixture", "ok")
			if chunked {
				req.ContentLength = -1
			}
			resp, err := s.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			got, errRead := io.ReadAll(resp.Body)
			if errRead != nil || resp.StatusCode != 200 || !bytes.Equal(got, payload) || a.calls.Load() != 1 || b.calls.Load() != 1 {
				t.Errorf("code %d, bytes %d, calls %d/%d, error %v", resp.StatusCode, len(got), a.calls.Load(), b.calls.Load(), errRead)
			}
		})
	}
}
func TestNeverReplayOtherResponsesOrConnectionErrors(t *testing.T) {
	for _, tc := range []struct {
		name     string
		code     int
		marked   bool
		wantDown bool
	}{
		{"untagged_503", 503, false, false}, {"tagged_500", 500, true, false}, {"redirect", 307, false, false}, {"connection_lost", 502, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := site(t, "a", "serving", func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				if tc.wantDown {
					c, _, _ := http.NewResponseController(w).Hijack()
					_ = c.Close()
					return
				}
				if tc.marked {
					w.Header().Set("X-CLIProxy-Not-Admitted", "1")
				}
				if tc.code == 307 {
					w.Header().Set("Location", "/other")
				}
				w.WriteHeader(tc.code)
			})
			b := site(t, "b", "serving", nil)
			f, s := frontend(t, a, b)
			sample(t, f, 0)
			sample(t, f, 1)
			s.Client().CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
			resp, err := s.Client().Post(s.URL+"/v1", "text/plain", strings.NewReader("once"))
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != tc.code || a.calls.Load() != 1 || b.calls.Load() != 0 {
				t.Fatal(resp.StatusCode, a.calls.Load(), b.calls.Load())
			}
			f.mu.Lock()
			state := f.backends[0].state
			f.mu.Unlock()
			if (state == "suspect") != tc.wantDown {
				t.Fatal(state)
			}
		})
	}
}

func TestDialFailureReholdsUndispatchedBody(t *testing.T) {
	for _, size := range []int64{12, maxReplayBody + 1} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			a := site(t, "a", "serving", nil)
			refusing, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = refusing.Close() })
			a.cfg.BaseURL = "http://" + refusing.Addr().String()
			b := site(t, "b", "serving", func(w http.ResponseWriter, r *http.Request) {
				data, errRead := io.Copy(io.Discard, r.Body)
				if errRead != nil || data != size {
					t.Errorf("retry received %d bytes, want %d: %v", data, size, errRead)
				}
				w.WriteHeader(http.StatusNoContent)
			})
			f, s := frontend(t, a, b)
			sample(t, f, 0)
			sample(t, f, 1)
			_ = refusing.Close()
			req, err := http.NewRequest(http.MethodPost, s.URL+"/v1", io.LimitReader(zeros{}, size))
			if err != nil {
				t.Fatal(err)
			}
			req.ContentLength = size
			resp, err := s.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusNoContent || b.calls.Load() != 1 || probeState(f) != "suspect" {
				t.Fatalf("dial failure returned %d, peer calls %d, first state %s", resp.StatusCode, b.calls.Load(), probeState(f))
			}
		})
	}
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) { clear(p); return len(p), nil }

func TestOversizeBodySentOnce(t *testing.T) {
	for _, chunked := range []bool{false, true} {
		t.Run(fmt.Sprintf("chunked=%t", chunked), func(t *testing.T) {
			const size = maxReplayBody + 13
			a := site(t, "a", "serving", func(w http.ResponseWriter, r *http.Request) {
				n, err := io.Copy(io.Discard, r.Body)
				if n != size || err != nil {
					t.Errorf("received %d: %v", n, err)
				}
				w.Header().Set("X-CLIProxy-Not-Admitted", "1")
				w.WriteHeader(503)
			})
			b := site(t, "b", "serving", nil)
			f, s := frontend(t, a, b)
			sample(t, f, 0)
			sample(t, f, 1)
			req, _ := http.NewRequest("POST", s.URL, io.LimitReader(zeros{}, size))
			if !chunked {
				req.ContentLength = size
			}
			res, err := s.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer res.Body.Close()
			if res.StatusCode != 503 || b.calls.Load() != 0 {
				t.Fatal(res.StatusCode, b.calls.Load())
			}
		})
	}
}
func TestSSEFlushDrainAndCut(t *testing.T) {
	next := make(chan struct{})
	gone := make(chan struct{})
	a := site(t, "a", "serving", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintln(w, "data: one")
		w.(http.Flusher).Flush()
		select {
		case <-next:
		case <-r.Context().Done():
			return
		}
		fmt.Fprintln(w, "data: two")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
		close(gone)
	})
	b := site(t, "b", "serving", nil)
	f, s := frontend(t, a, b)
	sample(t, f, 0)
	sample(t, f, 1)
	resp, err := s.Client().Get(s.URL + "/stream")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	br := bufio.NewReader(resp.Body)
	line := func(want string) {
		t.Helper()
		got, errRead := br.ReadString('\n')
		if errRead != nil || got != want+"\n" {
			t.Fatalf("%q, %v", got, errRead)
		}
	}
	line("data: one")
	a.state.Store("draining")
	sample(t, f, 0)
	if _, body := get(t, s, "/new"); body != "b" {
		t.Fatal(body)
	}
	close(next)
	line("data: two")
	a.state.Store("fenced")
	sample(t, f, 0)
	await(t, gone)
	if _, errRead := br.ReadByte(); errRead == nil {
		t.Fatal("stream survived fence")
	}
}

func TestWebSocketUpgradeDrainAndCut(t *testing.T) {
	// One masked client text frame and its unmasked server reply.
	clientFrame := []byte{0x81, 0x82, 1, 2, 3, 4, 'h' ^ 1, 'i' ^ 2}
	serverFrame := []byte{0x81, 2, 'h', 'i'}
	ended := make(chan struct{})
	a := site(t, "a", "serving", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Upgrade") != "websocket" {
			http.Error(w, "missing upgrade", 400)
			return
		}
		c, rw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer c.Close()
		defer close(ended)
		fmt.Fprint(rw, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Accept: s3pPLMBiTxaQ9kYGzzhZRbK+xOo=\r\n\r\n")
		_ = rw.Flush()
		input := make([]byte, len(clientFrame))
		for {
			if _, errRead := io.ReadFull(rw, input); errRead != nil {
				return
			}
			if !bytes.Equal(input, clientFrame) {
				t.Errorf("unexpected frame %x", input)
				return
			}
			_, _ = c.Write(serverFrame)
		}
	})
	f, s := frontend(t, a)
	sample(t, f, 0)
	c, err := net.Dial("tcp", s.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	fmt.Fprintf(c, "GET /ws HTTP/1.1\r\nHost: localhost\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n\r\n")
	br := bufio.NewReader(c)
	res, errRead := http.ReadResponse(br, &http.Request{Method: "GET"})
	if errRead != nil || res.StatusCode != 101 {
		t.Fatal(res, errRead)
	}
	a.state.Store("draining")
	sample(t, f, 0)
	_, _ = c.Write(clientFrame)
	got := make([]byte, len(serverFrame))
	if _, errFrame := io.ReadFull(br, got); errFrame != nil || !bytes.Equal(got, serverFrame) {
		t.Fatal(got, errFrame)
	}
	a.state.Store("fenced")
	sample(t, f, 0)
	await(t, ended)
	if _, errByte := br.ReadByte(); errByte == nil {
		t.Fatal("websocket survived fence")
	}
}
func TestConfigFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "forwarder.json")
	doc := `{"listen":"127.0.0.1:28317","backends":[{"name":"a","base_url":"http://127.0.0.1:8317","readyz_url":"http://127.0.0.1:8317/readyz"}],"hold_max":"10s","probe_interval":"250ms","probe_interval_holding":"100ms","probe_timeout":"200ms"}`
	if err := os.WriteFile(path, []byte(doc), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig(path)
	if err != nil || cfg.ProbeTimeout != duration(200*time.Millisecond) || len(cfg.Backends) != 1 || cfg.Listen != "127.0.0.1:28317" {
		t.Fatal(cfg, err)
	}
}

func TestTaggedRefusalReholdsAndPreservesOtherSessionsUntilFence(t *testing.T) {
	next := make(chan struct{})
	closed := make(chan struct{})
	a := site(t, "a", "serving", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/stream" {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintln(w, "data: first")
			w.(http.Flusher).Flush()
			select {
			case <-next:
				fmt.Fprintln(w, "data: second")
				w.(http.Flusher).Flush()
			case <-r.Context().Done():
			}
			<-r.Context().Done()
			close(closed)
			return
		}
		w.Header().Set("X-CLIProxy-Not-Admitted", "1")
		w.WriteHeader(503)
	})
	b := site(t, "b", "standby", func(w http.ResponseWriter, r *http.Request) { _, _ = io.Copy(w, r.Body) })
	f, s := frontend(t, a, b)
	sample(t, f, 0)
	sample(t, f, 1)
	stream, err := s.Client().Get(s.URL + "/stream")
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Body.Close()
	reader := bufio.NewReader(stream.Body)
	if line, errRead := reader.ReadString('\n'); errRead != nil || line != "data: first\n" {
		t.Fatalf("first event: %q %v", line, errRead)
	}
	f.mu.Lock()
	holding := f.holdStarted
	f.mu.Unlock()
	type result struct {
		status int
		body   string
		err    error
	}
	done := make(chan result, 1)
	go func() {
		res, errPost := s.Client().Post(s.URL+"/v1", "text/plain", strings.NewReader("retained fixture"))
		if errPost != nil {
			done <- result{err: errPost}
			return
		}
		defer res.Body.Close()
		data, errRead := io.ReadAll(res.Body)
		done <- result{res.StatusCode, string(data), errRead}
	}()
	await(t, holding)
	if state := probeState(f); state != "draining" {
		t.Fatal(state)
	}
	if b.calls.Load() != 0 {
		t.Fatal("dispatched during hold")
	}
	close(next)
	if line, errRead := reader.ReadString('\n'); errRead != nil || line != "data: second\n" {
		t.Fatalf("event after tagged refusal: %q %v", line, errRead)
	}
	b.state.Store("serving")
	sample(t, f, 1)
	got := <-done
	if got.err != nil || got.status != 200 || got.body != "retained fixture" || a.calls.Load() != 2 || b.calls.Load() != 1 {
		t.Fatal(got, a.calls.Load(), b.calls.Load())
	}
	a.state.Store("fenced")
	sample(t, f, 0)
	await(t, closed)
	if _, errRead := reader.ReadByte(); errRead == nil {
		t.Fatal("stream survived fence")
	}
}

func TestTLSConnectionErrorSuspendsWithoutReplay(t *testing.T) {
	a := site(t, "a", "serving", nil)
	b := site(t, "b", "serving", nil)
	untrusted := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("unexpected HTTP request") }))
	defer untrusted.Close()
	a.cfg.BaseURL = untrusted.URL
	f, s := frontend(t, a, b)
	sample(t, f, 0)
	sample(t, f, 1)
	if code, _ := get(t, s, "/v1/models"); code != 502 {
		t.Fatal(code)
	}
	if state := probeState(f); state != "suspect" || b.calls.Load() != 0 {
		t.Fatal(state, b.calls.Load())
	}
}
