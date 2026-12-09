// Package hatest provides a fake clock and a fake cliproxy-ha-agent for tests
// of the proxy-side HA code.
package hatest

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/ha"
)

// FakeClock is a manually advanced CLOCK_BOOTTIME with timers.
type FakeClock struct {
	mu     sync.Mutex
	now    int64
	timers []*fakeTimer
}

type fakeTimer struct {
	clock   *FakeClock
	at      int64
	f       func()
	stopped bool
}

// NewFakeClock starts at an arbitrary non-zero boottime.
func NewFakeClock() *FakeClock { return &FakeClock{now: int64(1000 * time.Second)} }

// NowBoottimeNs implements ha.Clock.
func (c *FakeClock) NowBoottimeNs() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

// AfterFunc implements ha.Clock; timers fire synchronously inside Advance.
func (c *FakeClock) AfterFunc(d time.Duration, f func()) ha.Timer {
	c.mu.Lock()
	defer c.mu.Unlock()
	t := &fakeTimer{clock: c, at: c.now + int64(d), f: f}
	c.timers = append(c.timers, t)
	return t
}

func (t *fakeTimer) Stop() bool {
	t.clock.mu.Lock()
	defer t.clock.mu.Unlock()
	was := !t.stopped
	t.stopped = true
	return was
}

// Pending returns the number of armed timers.
func (c *FakeClock) Pending() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, t := range c.timers {
		if !t.stopped {
			n++
		}
	}
	return n
}

// Advance moves the clock forward and runs every timer that became due.
func (c *FakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now += int64(d)
	var due []*fakeTimer
	kept := c.timers[:0]
	for _, t := range c.timers {
		switch {
		case t.stopped:
		case t.at <= c.now:
			t.stopped = true
			due = append(due, t)
		default:
			kept = append(kept, t)
		}
	}
	c.timers = kept
	c.mu.Unlock()
	sort.Slice(due, func(i, j int) bool { return due[i].at < due[j].at })
	for _, t := range due {
		t.f()
	}
}

// Agent is an in-test Unix socket server speaking IPC protocol v1.
type Agent struct {
	t      testing.TB
	Path   string
	ln     net.Listener
	conns  chan net.Conn
	mu     sync.Mutex
	conn   net.Conn
	reader *bufio.Reader
	nextID int
}

// NewAgent listens on a fresh socket path. It closes on test cleanup.
func NewAgent(t testing.TB) *Agent {
	t.Helper()
	dir, errDir := os.MkdirTemp("", "ha")
	if errDir != nil {
		t.Fatalf("temp dir: %v", errDir)
	}
	path := filepath.Join(dir, "agent.sock")
	ln, errListen := net.Listen("unix", path)
	if errListen != nil {
		t.Fatalf("listen: %v", errListen)
	}
	a := &Agent{t: t, Path: path, ln: ln, conns: make(chan net.Conn, 4)}
	go func() {
		for {
			conn, errAccept := ln.Accept()
			if errAccept != nil {
				close(a.conns)
				return
			}
			a.conns <- conn
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		a.mu.Lock()
		if a.conn != nil {
			_ = a.conn.Close()
		}
		a.mu.Unlock()
		_ = os.RemoveAll(dir)
	})
	return a
}

// Accept waits for the proxy to connect and returns its hello message.
func (a *Agent) Accept() map[string]any {
	a.t.Helper()
	select {
	case conn, ok := <-a.conns:
		if !ok {
			a.t.Fatal("agent listener closed")
		}
		a.mu.Lock()
		a.conn = conn
		a.reader = bufio.NewReader(conn)
		a.mu.Unlock()
	case <-time.After(10 * time.Second):
		a.t.Fatal("proxy did not connect")
	}
	hello := a.Read()
	if hello["type"] != "hello" {
		a.t.Fatalf("first message = %v, want hello", hello)
	}
	return hello
}

// Send writes one message.
func (a *Agent) Send(msg any) {
	a.t.Helper()
	payload, errMarshal := json.Marshal(msg)
	if errMarshal != nil {
		a.t.Fatalf("marshal: %v", errMarshal)
	}
	a.mu.Lock()
	conn := a.conn
	a.mu.Unlock()
	if _, errWrite := conn.Write(append(payload, '\n')); errWrite != nil {
		a.t.Fatalf("agent write: %v", errWrite)
	}
}

// Read reads one message from the proxy.
func (a *Agent) Read() map[string]any {
	a.t.Helper()
	a.mu.Lock()
	conn, reader := a.conn, a.reader
	a.mu.Unlock()
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	line, errRead := reader.ReadBytes('\n')
	if errRead != nil {
		a.t.Fatalf("agent read: %v", errRead)
	}
	var msg map[string]any
	if errDecode := json.Unmarshal(line, &msg); errDecode != nil {
		a.t.Fatalf("agent decode %q: %v", line, errDecode)
	}
	return msg
}

// SendAuthority sends an authority message.
func (a *Agent) SendAuthority(auth ha.Authority) {
	a.t.Helper()
	a.Send(struct {
		Type string `json:"type"`
		ha.Authority
	}{Type: "authority", Authority: auth})
}

func (a *Agent) id() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.nextID++
	return fmt.Sprintf("q%d", a.nextID)
}

// Command sends a command and returns its command_result.
func (a *Agent) Command(op string) map[string]any {
	a.t.Helper()
	id := a.id()
	a.Send(map[string]any{"type": "command", "id": id, "op": op})
	result := a.Read()
	if result["type"] != "command_result" || result["id"] != id {
		a.t.Fatalf("command %s result = %v", op, result)
	}
	return result
}

// Drain queries the drain counters. Because messages are handled in order it
// also works as a barrier for everything sent before it.
func (a *Agent) Drain() map[string]any {
	a.t.Helper()
	id := a.id()
	a.Send(map[string]any{"type": "query", "id": id, "what": "drain"})
	result := a.Read()
	if result["type"] != "drain" || result["id"] != id {
		a.t.Fatalf("drain result = %v", result)
	}
	return result
}

// CloseConn drops the current proxy connection.
func (a *Agent) CloseConn() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.conn != nil {
		_ = a.conn.Close()
		a.conn = nil
	}
}

// WriterAuthority returns a writer authority valid for d from clock's now.
func WriterAuthority(clock ha.Clock, seq, incarnation int64, d time.Duration) ha.Authority {
	return ha.Authority{
		Seq:                  seq,
		Role:                 ha.RoleWriter,
		Mode:                 string(ha.ModeEnforce),
		Incarnation:          incarnation,
		ValidUntilBoottimeNs: clock.NowBoottimeNs() + int64(d),
		Admission:            "open",
		GatewayProto:         ha.GatewayProto,
	}
}

// WaitFor polls cond until it holds or the test times out. It synchronizes with
// asynchronous goroutines; it makes no timing assertion.
func WaitFor(t testing.TB, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

// ElapseBoottime simulates suspend or a delayed timer callback.
func (c *FakeClock) ElapseBoottime(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now += int64(d)
}
