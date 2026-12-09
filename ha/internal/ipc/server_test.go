package ipc

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"
)

func TestIPCProtocol(t *testing.T) {
	dir, err := os.MkdirTemp("", "wp1-ipc-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "agent.sock")
	server, err := Listen(path, "observe", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- server.Serve(ctx) }()
	defer func() {
		cancel()
		if errServe := <-done; errServe != nil {
			t.Error(errServe)
		}
	}()
	conn, err := net.Dial("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	encoder, decoder := json.NewEncoder(conn), json.NewDecoder(conn)
	encode := func(msg map[string]any) {
		t.Helper()
		if errEncode := encoder.Encode(msg); errEncode != nil {
			t.Fatal(errEncode)
		}
	}
	decode := func(dst any) {
		t.Helper()
		if errDecode := decoder.Decode(dst); errDecode != nil {
			t.Fatal(errDecode)
		}
	}
	encode(map[string]any{"type": "hello", "proto": 1, "pid": os.Getpid(), "version": "fixture", "ok": []string{"ignored"}})
	var initial frame
	decode(&initial)
	if initial.Type != "authority" || initial.Role != "standby" || initial.Mode != "observe" || initial.GatewayProto != GatewayProto {
		t.Fatalf("unexpected hello response %+v", initial)
	}

	peer := server.Peer()
	server.Publish(Authority{Role: "writer", Mode: "observe", Incarnation: 12, ValidUntil: 1234, Admission: "open"}, peer.ID)
	var writer frame
	decode(&writer)
	if writer.Seq <= initial.Seq || writer.Role != "writer" || writer.Incarnation != 12 || writer.ValidUntil != 1234 || writer.GatewayProto != GatewayProto {
		t.Fatalf("unexpected authority frame %+v", writer)
	}
	encode(map[string]any{"type": "future_request", "id": "request-1", "pid": map[string]int{"unknown": 4}})
	var unknown map[string]string
	decode(&unknown)
	if unknown["type"] != "error" || unknown["id"] != "request-1" || unknown["error"] != "unknown_type" {
		t.Fatalf("unexpected error response %+v", unknown)
	}
	server.Publish(Authority{Role: "writer", Mode: "observe", Incarnation: 12, ValidUntil: 1234,
		Admission: "closed", FreezeReads: true, HandoverAttempt: "fixture-attempt"}, peer.ID)
	_ = conn.Close()
	reconnected, err := net.Dial("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer reconnected.Close()
	_ = reconnected.SetDeadline(time.Now().Add(time.Second))
	encoder, decoder = json.NewEncoder(reconnected), json.NewDecoder(reconnected)
	encode(map[string]any{"type": "hello", "proto": 1, "pid": os.Getpid()})
	var reconnect frame
	decode(&reconnect)
	if reconnect.Role != "fenced" || reconnect.ValidUntil != 0 || reconnect.Admission != "closed" ||
		!reconnect.FreezeReads || reconnect.HandoverAttempt != "fixture-attempt" {
		t.Fatalf("reconnect lost the handover state: %+v", reconnect)
	}
}

func TestDrainRequiresUpgradeCount(t *testing.T) {
	wire := []byte(`{"admitted":0,"dispatched":0,"background_inflight":0}`)
	if _, err := decodeResponse("drain", wire); err == nil {
		t.Fatal("legacy drain reply was treated as proof that upgraded sockets are closed")
	}
}

func TestFenceNowAllowsOneSecondForAcknowledgement(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := &session{
			done: make(chan struct{}), send: make(chan outgoing),
			pending: make(map[string]chan response),
		}
		s := &Server{active: p, peer: Peer{ID: 1, Connected: true}, timeout: 400 * time.Millisecond}
		done := make(chan error, 1)
		go func() { done <- s.Command(t.Context(), 1, Command{Op: "fence_now"}) }()
		request := <-p.send
		// synctest advances the clock after the command has been queued.
		time.Sleep(500 * time.Millisecond)
		synctest.Wait()
		id := request.value.(wireRequest).ID
		p.mu.Lock()
		waiter := p.pending[id]
		p.mu.Unlock()
		if waiter == nil {
			t.Fatal("fence_now stopped waiting before the retirement acknowledgement deadline")
		}
		waiter <- response{kind: "command_result", ok: true}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	})
}
