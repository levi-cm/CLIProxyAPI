//go:build linux

package ipctest

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/ha/internal/ipc"
	proxy "github.com/router-for-me/CLIProxyAPI/v8/internal/ha"
)

func startServer(t *testing.T, path string) (*ipc.Server, func()) {
	t.Helper()
	server, err := ipc.Listen(path, "enforce", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- server.Serve(ctx) }()
	stop := func() {
		cancel()
		if errServe := <-done; errServe != nil {
			t.Error(errServe)
		}
	}
	return server, stop
}

func nextPeer(t *testing.T, server *ipc.Server) uint64 {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for {
		if peer := server.Peer(); peer.Connected {
			return peer.ID
		}
		select {
		case <-server.Changes():
		case <-ctx.Done():
			t.Fatal("proxy did not open an IPC session")
		}
	}
}

func TestAgentProxyIPC(t *testing.T) {
	for _, scenario := range []string{"planned_transfer", "retire_during_freeze", "reconnect"} {
		t.Run(scenario, func(t *testing.T) {
			dir, err := os.MkdirTemp("", "ha-ipc-")
			if err != nil {
				t.Fatal(err)
			}
			defer os.RemoveAll(dir)
			path := filepath.Join(dir, "agent.sock")
			server, stop := startServer(t, path)
			defer func() { stop() }()
			clock := proxy.SystemClock()
			client := proxy.New(proxy.Options{SocketPath: path, Clock: clock})
			client.MarkStarted()
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan struct{})
			go func() {
				defer close(done)
				client.Run(ctx)
			}()
			defer func() {
				cancel()
				<-done
			}()

			peer := nextPeer(t, server)
			command := func(op, reason string) {
				t.Helper()
				if errCommand := server.Command(ctx, peer, ipc.Command{Op: op, Reason: reason}); errCommand != nil {
					t.Fatal(errCommand)
				}
			}
			drain := func() ipc.Drain {
				t.Helper()
				counts, errDrain := server.Drain(ctx, peer)
				if errDrain != nil {
					t.Fatal(errDrain)
				}
				return counts
			}
			expect := func(state string, frozen bool) {
				t.Helper()
				if actual, _ := client.ReadyState(); actual != state || client.FreezeReads() != frozen {
					t.Fatalf("state=%s freeze_reads=%t, want %s/%t", actual, client.FreezeReads(), state, frozen)
				}
			}
			writer := ipc.Authority{Role: "writer", Mode: "enforce", Incarnation: 12,
				ValidUntil: clock.NowBoottimeNs() + int64(30*time.Second), Admission: "open"}
			server.Publish(writer, peer)
			drain()
			expect(proxy.StateServing, false)

			handler, socket := net.Pipe()
			defer handler.Close()
			defer socket.Close()
			admission, err := client.Admit(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if admission.RegisterHijacked(handler) == nil {
				t.Fatal("writer refused upgrade")
			}
			admission.Done() // mimic a relay handler returning with its socket still open

			prepared := writer
			prepared.Admission, prepared.HandoverAttempt = "closed", "fixture"
			server.Publish(prepared, peer)
			command("close_admission", "")
			if counts := drain(); counts != (ipc.Drain{Upgraded: 1}) {
				t.Fatalf("first drain must retain the open upgrade: %+v", counts)
			}
			if errDeadline := socket.SetReadDeadline(time.Now().Add(time.Second)); errDeadline != nil {
				t.Fatal(errDeadline)
			}
			prepared.FreezeReads = true
			server.Publish(prepared, peer)
			command("freeze_reads", "")
			if _, errRead := socket.Read(make([]byte, 1)); !errors.Is(errRead, io.EOF) {
				t.Fatalf("acknowledged freeze with a live socket: %v", errRead)
			}
			expect(proxy.StateDraining, true)

			switch scenario {
			case "planned_transfer":
				fenced := prepared
				fenced.Role, fenced.ValidUntil = "fenced", 0
				server.Publish(fenced, peer)
				if counts := drain(); counts != (ipc.Drain{}) {
					t.Fatalf("transfer fence left live work: %+v", counts)
				}
				expect(proxy.StateFenced, true)
				command("reopen", "")
				server.Publish(writer, peer)
				drain()
				expect(proxy.StateServing, false)
			case "retire_during_freeze":
				command("fence_now", "retire")
				command("reopen", "")
				writer.Incarnation++
				server.Publish(writer, peer)
				drain()
				if state, _ := client.ReadyState(); state != proxy.StateFenced {
					t.Fatalf("retired client accepted a fresh writer frame: %s", state)
				}
				if admitted, errAdmit := client.Admit(ctx); !errors.Is(errAdmit, proxy.ErrNotWriter) {
					if admitted != nil {
						admitted.Done()
					}
					t.Fatalf("retired client reopened admission: %v", errAdmit)
				}
			case "reconnect":
				stop()
				server, stop = startServer(t, path)
				server.Publish(prepared, 0)
				peer = nextPeer(t, server)
				server.Publish(prepared, peer)
				drain()
				expect(proxy.StateDraining, true)
				server.Publish(writer, peer)
				drain()
				expect(proxy.StateServing, false)
			}
		})
	}
}
