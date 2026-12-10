package gateway

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

type snapshot struct {
	role       string
	inc, until int64
}
type fakeAuthority struct {
	mu    sync.Mutex
	value snapshot
	read  func(context.Context) (int64, error)
}

func (a *fakeAuthority) Snapshot() (string, int64, int64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.value.role, a.value.inc, a.value.until
}
func (a *fakeAuthority) set(role string, inc, until int64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.value = snapshot{role, inc, until}
}
func (a *fakeAuthority) Revalidate(ctx context.Context) (int64, error) {
	if a.read != nil {
		return a.read(ctx)
	}
	_, inc, _ := a.Snapshot()
	return inc, nil
}

func listen(t *testing.T) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	return ln
}
func startGateway(t *testing.T, cfg Config, a *fakeAuthority) (*Gateway, string, *atomic.Int64) {
	t.Helper()
	var now atomic.Int64
	now.Store(1)
	g := New(cfg, a, now.Load)
	ln := listen(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- g.Serve(ctx, ln) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	return g, ln.Addr().String(), &now
}
func tcpTarget(t *testing.T, serve func(net.Conn)) string {
	t.Helper()
	ln := listen(t)
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { defer c.Close(); serve(c) }()
		}
	}()
	return ln.Addr().String()
}
func echo(c net.Conn) { _, _ = io.Copy(c, c) }
func connect(t *testing.T, proxy, target, early string, want int) (net.Conn, *bufio.Reader) {
	t.Helper()
	c, err := net.Dial("tcp", proxy)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	_, err = fmt.Fprintf(c, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n%s", target, target, early)
	if err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(c)
	resp, err := http.ReadResponse(br, &http.Request{Method: "CONNECT"})
	if err != nil || resp.StatusCode != want {
		t.Fatalf("CONNECT %s: response %v, error %v", target, resp, err)
	}
	return c, br
}
func expectClosed(t *testing.T, c net.Conn, br *bufio.Reader, within time.Duration) {
	t.Helper()
	_ = c.SetReadDeadline(time.Now().Add(within))
	_, err := br.ReadByte()
	var timeout net.Error
	if err == nil || errors.As(err, &timeout) && timeout.Timeout() {
		t.Fatalf("expected closed socket, got %v", err)
	}
}
func TestFenceAndFreshSnapshot(t *testing.T) {
	a := &fakeAuthority{value: snapshot{"writer", 1, int64(time.Hour)}}
	const grace = 300 * time.Millisecond
	g, addr, _ := startGateway(t, Config{FenceGrace: grace}, a)
	target := tcpTarget(t, echo)
	c, br := connect(t, addr, target, "ok\n", 200)
	if line, err := br.ReadString('\n'); err != nil || line != "ok\n" {
		t.Fatalf("early payload %q, %v", line, err)
	}
	g.Fence()
	expectClosed(t, c, br, 5*time.Second)
	connect(t, addr, target, "", 503)
	a.set("writer", 1, int64(2*time.Hour))
	connect(t, addr, target, "", 200)
	m := g.CountersMap()
	if m["closed_on_fence"] != 1 || m["refused_fenced"] != 1 || m["accepted"] != 2 || m["open"] != 1 {
		t.Fatal(m)
	}
}
func TestFenceResetsUpstream(t *testing.T) {
	a := &fakeAuthority{value: snapshot{"writer", 1, int64(time.Hour)}}
	g, addr, _ := startGateway(t, Config{}, a)
	ended := make(chan error, 1)
	target := tcpTarget(t, func(c net.Conn) {
		_, _ = c.Write([]byte("ok\n"))
		_, err := io.Copy(io.Discard, c)
		ended <- err
	})
	_, br := connect(t, addr, target, "", 200)
	if line, err := br.ReadString('\n'); err != nil || line != "ok\n" {
		t.Fatalf("reply %q, %v", line, err)
	}
	g.Fence()
	select {
	case err := <-ended:
		// A plain close would end the stream with FIN after sending what is
		// still queued; a reset drops the queue.
		if !errors.Is(err, syscall.ECONNRESET) {
			t.Fatalf("upstream ended with %v, want a reset", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("upstream still open after the fence")
	}
}
func TestConnectHalfClose(t *testing.T) {
	a := &fakeAuthority{value: snapshot{"writer", 1, int64(time.Hour)}}
	_, addr, _ := startGateway(t, Config{}, a)
	target := tcpTarget(t, func(c net.Conn) { body, _ := io.ReadAll(c); _, _ = fmt.Fprintf(c, "received %s", body) })
	c, br := connect(t, addr, target, "hello", 200)
	if err := c.(*net.TCPConn).CloseWrite(); err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(br)
	if err != nil || string(got) != "received hello" {
		t.Fatalf("reply %q, %v", got, err)
	}
}
func TestRevalidationRetiresAllTunnels(t *testing.T) {
	for _, seen := range []int64{0, 2} {
		t.Run(fmt.Sprint(seen), func(t *testing.T) {
			release := make(chan struct{})
			var upstreamInc atomic.Int64
			upstreamInc.Store(seen)
			a := &fakeAuthority{value: snapshot{"writer", 1, int64(time.Hour)}, read: func(ctx context.Context) (int64, error) {
				select {
				case <-release:
					return upstreamInc.Load(), nil
				case <-ctx.Done():
					return 0, ctx.Err()
				}
			}}
			g, addr, _ := startGateway(t, Config{RevalidateInterval: 20 * time.Millisecond}, a)
			target := tcpTarget(t, echo)
			c1, b1 := connect(t, addr, target, "", 200)
			c2, b2 := connect(t, addr, target, "", 200)
			close(release)
			expectClosed(t, c1, b1, time.Second)
			expectClosed(t, c2, b2, time.Second)
			a.set("writer", 1, int64(2*time.Hour))
			connect(t, addr, target, "", 503)
			if g.CountersMap()["closed_on_fence"] != 2 {
				t.Fatal(g.CountersMap())
			}
			upstreamInc.Store(2)
			a.set("writer", 2, int64(time.Hour))
			connect(t, addr, target, "", 200)
		})
	}
}
func TestErrorsFallBackToLocalDeadline(t *testing.T) {
	probed := make(chan struct{})
	var once sync.Once
	a := &fakeAuthority{value: snapshot{"writer", 4, int64(time.Hour)}, read: func(context.Context) (int64, error) {
		once.Do(func() { close(probed) })
		return 0, errors.New("quorum unavailable")
	}}
	const grace = 200 * time.Millisecond
	g, addr, now := startGateway(t, Config{FenceGrace: grace, RevalidateInterval: 10 * time.Millisecond}, a)
	target := tcpTarget(t, echo)
	c, br := connect(t, addr, target, "", 200)
	select {
	case <-probed:
	case <-time.After(time.Second):
		t.Fatal("no revalidation")
	}
	_, _ = io.WriteString(c, "still alive\n")
	if line, err := br.ReadString('\n'); err != nil || line != "still alive\n" {
		t.Fatalf("valid local deadline: %q %v", line, err)
	}
	now.Store(int64(time.Hour))
	// Wait for the socket event; the virtual-clock test checks the exact
	// deadline independently of TCP and goroutine scheduling.
	expectClosed(t, c, br, 5*time.Second)
	connect(t, addr, target, "", 503)
	if g.CountersMap()["revalidate_errors"] < 1 {
		t.Fatal(g.CountersMap())
	}
}
func TestStandbyAllow(t *testing.T) {
	target := tcpTarget(t, echo)
	other := tcpTarget(t, echo)
	a := &fakeAuthority{value: snapshot{"standby", 0, 0}}
	g, addr, _ := startGateway(t, Config{StandbyAllow: []string{target, "LOCALHOST", "[::1]"}}, a)
	c, br := connect(t, addr, target, "", 200)
	connect(t, addr, other, "", 503)
	_, port, _ := net.SplitHostPort(other)
	connect(t, addr, net.JoinHostPort("localhost", port), "", 200)
	r := httptest.NewRequest("GET", "http://unused.invalid", nil)
	s := g.admit(r, "::1", "9999")
	if s == nil {
		t.Fatal("bracketed IPv6 host")
	}
	g.finish(s)
	g.Fence()
	_, _ = io.WriteString(c, "allowed\n")
	if line, err := br.ReadString('\n'); err != nil || line != "allowed\n" {
		t.Fatalf("standby target: %q %v", line, err)
	}
	if g.CountersMap()["refused_standby"] != 1 {
		t.Fatal(g.CountersMap())
	}
}
func TestAbsoluteHTTPStreamsAndFences(t *testing.T) {
	cancelled := make(chan struct{})
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RequestURI() != "/v1/test?q=1" || r.Header.Get("Proxy-Authorization") != "" {
			t.Errorf("unexpected proxied request")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintln(w, "data: first")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
		close(cancelled)
	}))
	defer target.Close()
	a := &fakeAuthority{value: snapshot{"writer", 1, int64(time.Hour)}}
	g, addr, _ := startGateway(t, Config{}, a)
	proxy, _ := url.Parse("http://" + addr)
	client := http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxy)}, Timeout: 3 * time.Second}
	req, _ := http.NewRequest("GET", target.URL+"/v1/test?q=1", nil)
	req.Header.Set("Proxy-Authorization", "fixture")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	br := bufio.NewReader(resp.Body)
	if line, errRead := br.ReadString('\n'); errRead != nil || line != "data: first\n" {
		t.Fatalf("stream: %q, %v", line, errRead)
	}
	g.Fence()
	select {
	case <-cancelled:
	case <-time.After(time.Second):
		t.Fatal("upstream still open")
	}
	if _, errRead := br.ReadByte(); errRead == nil {
		t.Fatal("stream still open")
	}
	res, errGet := client.Get(target.URL)
	if errGet != nil {
		t.Fatal(errGet)
	}
	defer res.Body.Close()
	if res.StatusCode != 503 || res.Header.Get(egressRefusedHeader) != "1" {
		t.Fatalf("fenced response %d %v", res.StatusCode, res.Header)
	}
}

// The proxy must tell a refusal from a provider answer: CONNECT carries the
// reason phrase that Go's transport turns into the error text, and an
// absolute-form request carries the tag.
func TestRefusalIsRecognisable(t *testing.T) {
	a := &fakeAuthority{value: snapshot{"standby", 0, 0}}
	g, addr, _ := startGateway(t, Config{}, a)

	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	_, _ = io.WriteString(c, "CONNECT provider.invalid:443 HTTP/1.1\r\nHost: provider.invalid:443\r\n\r\n")
	resp, err := http.ReadResponse(bufio.NewReader(c), &http.Request{Method: http.MethodConnect})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Status != "503 "+egressRefusedReason || resp.Header.Get(egressRefusedHeader) != "1" {
		t.Fatalf("CONNECT refusal %q %v", resp.Status, resp.Header)
	}

	proxy, _ := url.Parse("http://" + addr)
	client := http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxy)}, Timeout: 3 * time.Second}
	_, err = client.Get("https://provider.invalid/v1/chat/completions")
	if err == nil || !strings.Contains(err.Error(), egressRefusedReason) {
		t.Fatalf("Go transport error %v", err)
	}

	res, err := client.Get("http://provider.invalid/v1/chat/completions")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != 503 || res.Header.Get(egressRefusedHeader) != "1" {
		t.Fatalf("absolute-form refusal %d %v", res.StatusCode, res.Header)
	}
	if got := g.CountersMap()["refused_standby"]; got != 3 {
		t.Fatalf("refused_standby = %d", got)
	}
}

// A provider must not be able to forge the refusal tag.
func TestUpstreamCannotForgeRefusalTag(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(egressRefusedHeader, "1")
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer target.Close()
	a := &fakeAuthority{value: snapshot{"writer", 1, int64(time.Hour)}}
	_, addr, _ := startGateway(t, Config{}, a)
	proxy, _ := url.Parse("http://" + addr)
	client := http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxy)}, Timeout: 3 * time.Second}
	res, err := client.Get(target.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != 503 || len(res.Header.Values(egressRefusedHeader)) != 0 {
		t.Fatalf("provider 503 %d %v", res.StatusCode, res.Header)
	}
}
func TestDeadlineIndependentOfRevalidate(t *testing.T) {
	reading := make(chan struct{})
	a := &fakeAuthority{value: snapshot{"writer", 3, int64(time.Hour)}, read: func(ctx context.Context) (int64, error) {
		select {
		case <-reading:
		default:
			close(reading)
		}
		<-ctx.Done()
		return 0, ctx.Err()
	}}
	_, addr, now := startGateway(t, Config{RevalidateInterval: 200 * time.Millisecond, FenceGrace: 50 * time.Millisecond}, a)
	target := tcpTarget(t, echo)
	c, br := connect(t, addr, target, "", 200)
	select {
	case <-reading:
	case <-time.After(time.Second):
		t.Fatal("no outstanding read")
	}
	now.Store(int64(time.Hour) + 1)
	expectClosed(t, c, br, 5*time.Second)
}

func TestOriginFormRefused(t *testing.T) {
	a := &fakeAuthority{value: snapshot{"writer", 1, int64(time.Hour)}}
	_, addr, _ := startGateway(t, Config{}, a)
	r, err := http.Post("http://"+addr+"/path", "text/plain", strings.NewReader("fixture"))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Body.Close()
	if r.StatusCode != 400 {
		t.Fatal(r.StatusCode)
	}
}

func TestDeadlineTimerClosesAtBoottimeBoundary(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const validity = 75 * time.Millisecond
		start := time.Now()
		auth := &fakeAuthority{
			value: snapshot{"writer", 1, int64(validity) + 1},
			read: func(ctx context.Context) (int64, error) {
				<-ctx.Done()
				return 0, ctx.Err()
			},
		}
		g := New(Config{RevalidateInterval: time.Millisecond}, auth, func() int64 { return time.Since(start).Nanoseconds() + 1 })
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		server, peer := net.Pipe()
		defer peer.Close()
		r := httptest.NewRequestWithContext(context.WithValue(ctx, connKey{}, server), "GET", "http://fixture.invalid/", nil)
		// An established session: fence closes its downstream too.
		if s := g.admit(r, "fixture.invalid", "80"); s == nil || !g.commit(s) {
			t.Fatal("writer admission failed")
		}
		go g.watchDeadline(ctx)
		go g.revalidateLoop(ctx)
		synctest.Wait()
		time.Sleep(validity - time.Nanosecond)
		synctest.Wait()
		if got := g.CountersMap()["open"]; got != 1 {
			t.Fatalf("early fence: %d open", got)
		}
		time.Sleep(time.Nanosecond)
		synctest.Wait()
		if got := g.CountersMap()["closed_on_fence"]; got != 1 {
			t.Fatalf("missed deadline: %d fenced", got)
		}
		if _, err := peer.Read(make([]byte, 1)); err != io.EOF {
			t.Fatalf("pipe at deadline: %v", err)
		}
	})
}

func TestUpstreamWriteChecksCurrentAuthority(t *testing.T) {
	for _, reason := range []string{"deadline", "retired", "clock_unavailable"} {
		t.Run(reason, func(t *testing.T) {
			var now atomic.Int64
			now.Store(1)
			const deadline = int64(10 * time.Second)
			a := &fakeAuthority{value: snapshot{"writer", 1, deadline}}
			g := New(Config{}, a, now.Load)
			received := make(chan string, 1)
			target := tcpTarget(t, func(conn net.Conn) {
				data, _ := io.ReadAll(conn)
				received <- string(data)
			})
			req := httptest.NewRequest(http.MethodPost, "http://"+target+"/fixture", nil)
			host, port, err := net.SplitHostPort(target)
			if err != nil {
				t.Fatal(err)
			}
			s := g.admit(req, host, port)
			if s == nil {
				t.Fatal("initial writer session was refused")
			}
			defer g.finish(s)
			up, err := g.dial(s, "tcp", target)
			if err != nil {
				t.Fatal(err)
			}
			// A renewal must also cover existing sessions.
			now.Store(deadline)
			a.set("writer", 1, 2*deadline)
			if _, errWrite := up.Write([]byte("valid")); errWrite != nil {
				t.Fatal(errWrite)
			}
			// No deadline watcher or revalidation loop is running.
			switch reason {
			case "deadline":
				now.Store(2 * deadline)
			case "retired":
				g.retiredInc = 1
			case "clock_unavailable":
				now.Store(0)
			}
			if n, errWrite := up.Write([]byte("late")); n != 0 || errWrite == nil {
				t.Fatalf("upstream accepted %d bytes after %s: %v", n, reason, errWrite)
			}
			_ = up.Close()
			select {
			case got := <-received:
				if got != "valid" {
					t.Fatalf("upstream received %q", got)
				}
			case <-time.After(time.Second):
				t.Fatal("fixture did not receive upstream data")
			}
		})
	}
}

// lapseAt is a boottime clock that reads 1 until its n-th read and a time past
// every grant from then on.
func lapseAt(n int64) func() int64 {
	var reads atomic.Int64
	return func() int64 {
		if reads.Add(1) >= n {
			return int64(2 * time.Hour)
		}
		return 1
	}
}

// serveDirect runs one proxy request without the server or its background
// loops, so clock reads are deterministic. down stands for the client's
// connection.
func serveDirect(g *Gateway, method, target string, down net.Conn) *httptest.ResponseRecorder {
	url := target
	if method != http.MethodConnect {
		url = "http://" + target + "/v1/fixture"
	}
	r := httptest.NewRequest(method, url, strings.NewReader("fixture"))
	r = r.WithContext(context.WithValue(r.Context(), connKey{}, down))
	rec := httptest.NewRecorder()
	g.serveProxy(rec, r)
	return rec
}

// A fence or lapse that cuts a session before any byte reached the provider
// is a refusal, not an upstream failure: the dial race, the first upstream
// write, and a CONNECT fenced before its answer. The client's connection
// stays open so the refusal arrives.
func TestCutBeforeUpstreamWriteIsRefused(t *testing.T) {
	target := tcpTarget(t, func(c net.Conn) { _, _ = io.Copy(io.Discard, c) })
	for _, tc := range []struct {
		name   string
		method string
		lapse  int64 // the clock read that lapses the grant; read 1 is admission
	}{
		{"plain dial race", http.MethodPost, 2},
		{"plain first write", http.MethodPost, 3},
		{"connect dial race", http.MethodConnect, 2},
		{"connect before answer", http.MethodConnect, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := New(Config{}, &fakeAuthority{value: snapshot{"writer", 1, int64(time.Hour)}}, lapseAt(tc.lapse))
			down, peer := net.Pipe()
			defer down.Close()
			defer peer.Close()
			rec := serveDirect(g, tc.method, target, down)
			if rec.Code != http.StatusServiceUnavailable || rec.Header().Get(egressRefusedHeader) != "1" {
				t.Fatalf("cut session answered %d %v", rec.Code, rec.Header())
			}
			_ = peer.SetWriteDeadline(time.Now())
			if _, err := peer.Write([]byte("x")); !errors.Is(err, os.ErrDeadlineExceeded) {
				t.Fatalf("client connection closed before the refusal: %v", err)
			}
			if got := g.CountersMap(); got["closed_on_fence"] != 1 || got["open"] != 0 {
				t.Fatalf("counters %v", got)
			}
		})
	}
}

// A provider failure on a live session stays 502: the dial fails, or the
// provider drops the connection after the request reached it.
func TestProviderFailureStaysBadGateway(t *testing.T) {
	ln := listen(t)
	dead := ln.Addr().String()
	_ = ln.Close()
	drop := tcpTarget(t, func(c net.Conn) { _, _ = c.Read(make([]byte, 1)) })
	for _, tc := range []struct{ name, method, target string }{
		{"plain dial", http.MethodPost, dead},
		{"plain dropped", http.MethodPost, drop},
		{"connect dial", http.MethodConnect, dead},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := New(Config{}, &fakeAuthority{value: snapshot{"writer", 1, int64(time.Hour)}}, func() int64 { return 1 })
			rec := serveDirect(g, tc.method, tc.target, nil)
			if rec.Code != http.StatusBadGateway || rec.Header().Get(egressRefusedHeader) != "" {
				t.Fatalf("provider failure answered %d %v", rec.Code, rec.Header())
			}
		})
	}
}

// records keeps the gateway_upstream_read_error records a test logger receives.
type records struct {
	mu   sync.Mutex
	got  []slog.Record
	seen chan struct{}
}

func newRecords() *records                                  { return &records{seen: make(chan struct{}, 16)} }
func (h *records) Enabled(context.Context, slog.Level) bool { return true }
func (h *records) WithAttrs([]slog.Attr) slog.Handler       { return h }
func (h *records) WithGroup(string) slog.Handler            { return h }
func (h *records) Handle(_ context.Context, r slog.Record) error {
	if r.Message != "gateway_upstream_read_error" {
		return nil
	}
	h.mu.Lock()
	h.got = append(h.got, r)
	h.mu.Unlock()
	select {
	case h.seen <- struct{}{}:
	default:
	}
	return nil
}
func (h *records) list() []slog.Record {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]slog.Record(nil), h.got...)
}
func attrs(r slog.Record) map[string]string {
	m := map[string]string{"level": r.Level.String()}
	r.Attrs(func(a slog.Attr) bool { m[a.Key] = a.Value.String(); return true })
	return m
}

// A fence that cuts a streaming provider body names itself as the closer.
func TestFencedBodyReadNamesCloser(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintln(w, "data: first")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer target.Close()
	logs := newRecords()
	a := &fakeAuthority{value: snapshot{"writer", 1, int64(time.Hour)}}
	g, addr, _ := startGateway(t, Config{Logger: slog.New(logs)}, a)
	proxy, _ := url.Parse("http://" + addr)
	client := http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxy)}, Timeout: 3 * time.Second}
	resp, err := client.Get(target.URL + "/v1/stream")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if line, errRead := bufio.NewReader(resp.Body).ReadString('\n'); errRead != nil || line != "data: first\n" {
		t.Fatalf("stream: %q, %v", line, errRead)
	}
	g.Fence()
	select {
	case <-logs.seen:
	case <-time.After(5 * time.Second):
		t.Fatal("no read error record after the fence")
	}
	got := logs.list()
	if len(got) != 1 {
		t.Fatalf("records %v", got)
	}
	if m := attrs(got[0]); m["closer"] != closerFence || m["incarnation"] != "1" || m["context_error"] != context.Canceled.Error() {
		t.Fatalf("record %v", m)
	}
	m := g.CountersMap()
	if m["upstream_read_errors_fence"] != 1 || m["upstream_read_errors_none"]+m["upstream_read_errors_transport"]+
		m["upstream_read_errors_finish"]+m["upstream_read_errors_shutdown"] != 0 {
		t.Fatalf("counters %v", m)
	}
}

func drain(c net.Conn) {
	if r, err := http.ReadRequest(bufio.NewReader(c)); err == nil {
		_, _ = io.Copy(io.Discard, r.Body)
	}
}

// A provider that drops the connection mid-body is counted once, and a
// complete body counts nothing.
func TestProviderBodyDropIsCounted(t *testing.T) {
	drop := tcpTarget(t, func(c net.Conn) {
		drain(c)
		_, _ = io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\n"+
			"Transfer-Encoding: chunked\r\n\r\n6\r\nfirst\n\r\n")
	})
	whole := tcpTarget(t, func(c net.Conn) {
		drain(c)
		_, _ = io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok")
	})
	logs := newRecords()
	g := New(Config{Logger: slog.New(logs)}, &fakeAuthority{value: snapshot{"writer", 1, int64(time.Hour)}},
		func() int64 { return 1 })
	if rec := serveDirect(g, http.MethodPost, whole, nil); rec.Code != http.StatusOK || rec.Body.String() != "ok" {
		t.Fatalf("complete body %d %q", rec.Code, rec.Body.String())
	}
	func() {
		defer func() { _ = recover() }() // ReverseProxy aborts the handler after a body copy error.
		serveDirect(g, http.MethodPost, drop, nil)
	}()
	m := g.CountersMap()
	total := int64(0)
	for _, closer := range closers {
		total += m["upstream_read_errors_"+closer]
	}
	if total != 1 || m["upstream_read_errors_fence"] != 0 {
		t.Fatalf("counters %v", m)
	}
	if got := logs.list(); len(got) != 1 || attrs(got[0])["level"] != "WARN" {
		t.Fatalf("records %v", got)
	}
}

// The first closer wins, a refused commit is kept as the last write error,
// and warnings are rate-limited on the gateway clock while cancelled reads
// only reach debug level.
func TestCloserAndReadErrorLog(t *testing.T) {
	var now atomic.Int64
	now.Store(1)
	logs := newRecords()
	g := New(Config{Logger: slog.New(logs)}, &fakeAuthority{value: snapshot{"writer", 1, int64(time.Hour)}}, now.Load)
	admit := func() *session {
		s := g.admit(httptest.NewRequest(http.MethodPost, "http://198.51.100.1/v1", nil), "198.51.100.1", "80")
		if s == nil {
			t.Fatal("not admitted")
		}
		return s
	}
	pipe := func(s *session) upstreamConn {
		c, peer := net.Pipe()
		t.Cleanup(func() { _ = peer.Close() })
		g.mu.Lock()
		s.upstream = c
		g.mu.Unlock()
		return upstreamConn{Conn: c, gateway: g, session: s}
	}
	fenced, byTransport, finished := admit(), admit(), admit()
	fencedConn := pipe(fenced)
	_ = pipe(byTransport).Close()
	g.finish(finished)
	g.Fence()
	g.finish(fenced)
	g.finish(byTransport)
	if fenced.closer != closerFence || byTransport.closer != closerTransport || finished.closer != closerFinish {
		t.Fatalf("closers %q %q %q", fenced.closer, byTransport.closer, finished.closer)
	}
	if _, err := fencedConn.Write([]byte("x")); !errors.Is(err, context.Canceled) || fenced.lastWriteErr == "" {
		t.Fatalf("write after fence: %v, last write error %q", err, fenced.lastWriteErr)
	}

	closed := errors.New("use of closed network connection")
	g.readFailed(fenced, closed)           // warns
	g.readFailed(fenced, closed)           // suppressed
	g.readFailed(fenced, context.Canceled) // debug, not rate-limited
	now.Add(readErrorLogGap)
	g.readFailed(byTransport, closed) // warns and reports one suppressed
	got := logs.list()
	if len(got) != 3 {
		t.Fatalf("records %v", got)
	}
	first, debug, last := attrs(got[0]), attrs(got[1]), attrs(got[2])
	if first["level"] != "WARN" || first["closer"] != closerFence || first["last_write_error"] == "" ||
		first["suppressed"] != "0" || debug["level"] != "DEBUG" || last["level"] != "WARN" ||
		last["closer"] != closerTransport || last["suppressed"] != "1" {
		t.Fatalf("records %v %v %v", first, debug, last)
	}
	if m := g.CountersMap(); m["upstream_read_errors_fence"] != 3 || m["upstream_read_errors_transport"] != 1 ||
		m["open"] != 0 {
		t.Fatalf("counters %v", m)
	}
}
