package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type postResult struct {
	status int
	body   string
	err    error
}

func postAsync(s *httptest.Server, body string) <-chan postResult {
	done := make(chan postResult, 1)
	go func() {
		resp, err := s.Client().Post(s.URL+"/v1", "text/plain", strings.NewReader(body))
		if err != nil {
			done <- postResult{err: err}
			return
		}
		defer resp.Body.Close()
		data, errRead := io.ReadAll(resp.Body)
		done <- postResult{resp.StatusCode, string(data), errRead}
	}()
	return done
}

func awaitPost(t *testing.T, done <-chan postResult) postResult {
	t.Helper()
	select {
	case got := <-done:
		return got
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for the client")
		return postResult{}
	}
}

// Drill handover-06: the probe fenced A while a request assigned to A was
// still dialing. Nothing reached A, so the request must wait for B.
func TestFenceDuringDialHoldsForPeer(t *testing.T) {
	a := site(t, "a", "serving", nil)
	b := site(t, "b", "standby", func(w http.ResponseWriter, r *http.Request) { _, _ = io.Copy(w, r.Body) })
	b.incarnation.Store(2)
	f, s := frontend(t, a, b)
	sample(t, f, 0)
	sample(t, f, 1)
	var armed atomic.Bool
	armed.Store(true)
	dialing, release := make(chan struct{}), make(chan struct{})
	t.Cleanup(func() { close(release) })
	dial := f.dial
	f.dial = func(ctx context.Context, network, address string) (net.Conn, error) {
		if armed.CompareAndSwap(true, false) {
			close(dialing)
			<-release
			return nil, errors.New("dial released after the test")
		}
		return dial(ctx, network, address)
	}
	done := postAsync(s, "payload")
	await(t, dialing)
	a.state.Store("fenced")
	sample(t, f, 0)
	b.state.Store("serving")
	sample(t, f, 1)
	got := awaitPost(t, done)
	if got.err != nil || got.status != 200 || got.body != "payload" || a.calls.Load() != 0 || b.calls.Load() != 1 {
		t.Fatal(got, a.calls.Load(), b.calls.Load())
	}
}

// A request that reached A before the fence is never sent to B.
func TestFenceAfterDispatchIsNotReplayed(t *testing.T) {
	reached := make(chan struct{})
	a := site(t, "a", "serving", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		close(reached)
		<-r.Context().Done()
	})
	b := site(t, "b", "standby", nil)
	b.incarnation.Store(2)
	f, s := frontend(t, a, b)
	sample(t, f, 0)
	sample(t, f, 1)
	done := postAsync(s, "payload")
	await(t, reached)
	a.state.Store("fenced")
	sample(t, f, 0)
	b.state.Store("serving")
	sample(t, f, 1)
	got := awaitPost(t, done)
	if got.status != http.StatusBadGateway || a.calls.Load() != 1 || b.calls.Load() != 0 {
		t.Fatal(got, a.calls.Load(), b.calls.Load())
	}
}

// A backend that aborts a stream after its first event (a fence cut) must
// surface as a transport error at the client, and the stream is not replayed.
func TestBackendStreamAbortReachesClient(t *testing.T) {
	a := site(t, "a", "serving", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintln(w, "data: one")
		w.(http.Flusher).Flush()
		conn, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		_ = conn.Close()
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
	if line, errRead := br.ReadString('\n'); errRead != nil || line != "data: one\n" {
		t.Fatalf("%q, %v", line, errRead)
	}
	if rest, errRead := io.ReadAll(br); !errors.Is(errRead, io.ErrUnexpectedEOF) {
		t.Fatalf("stream ended with %q, %v; want unexpected EOF", rest, errRead)
	}
	if a.calls.Load() != 1 || b.calls.Load() != 0 {
		t.Fatal(a.calls.Load(), b.calls.Load())
	}
}

func TestWriteGuardSealsUnwrittenConnection(t *testing.T) {
	for _, writeFirst := range []bool{false, true} {
		t.Run(fmt.Sprint(writeFirst), func(t *testing.T) {
			client, server := net.Pipe()
			defer client.Close()
			defer server.Close()
			go func() { _, _ = io.Copy(io.Discard, server) }()
			guard := new(writeGuard)
			conn := guardedConn{client, guard}
			if writeFirst {
				if _, err := conn.Write([]byte("x")); err != nil {
					t.Fatal(err)
				}
			}
			if sealed := guard.seal(); sealed == writeFirst {
				t.Fatalf("seal after write=%v returned %v", writeFirst, sealed)
			}
			_, err := conn.Write([]byte("y"))
			if (err == nil) != writeFirst {
				t.Fatalf("write after seal attempt: %v", err)
			}
		})
	}
}
