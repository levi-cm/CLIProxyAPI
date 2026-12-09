// Package ipc implements the agent side of the proxy's v1 Unix socket protocol.
package ipc

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"sync"
	"syscall"
	"time"
)

var ErrDisconnected = errors.New("proxy IPC disconnected")

type Authority struct {
	Role            string `json:"role"`
	Mode            string `json:"mode"`
	Incarnation     int64  `json:"incarnation"`
	ValidUntil      int64  `json:"valid_until_boottime_ns"`
	Admission       string `json:"admission"`
	FreezeReads     bool   `json:"freeze_reads"`
	HandoverAttempt string `json:"handover_attempt"`
}

type Drain struct {
	Admitted           int `json:"admitted"`
	Dispatched         int `json:"dispatched"`
	BackgroundInflight int `json:"background_inflight"`
	Upgraded           int `json:"upgraded"`
}

type Peer struct {
	ID        uint64
	PID       int
	Connected bool
}

type envelope struct {
	Type string `json:"type"`
	ID   string `json:"id"`
}

type Command struct {
	Op     string `json:"op,omitempty"`
	Reason string `json:"reason,omitempty"`
}

type wireRequest struct {
	envelope
	Command
	What string `json:"what,omitempty"`
}

type response struct {
	kind  string
	ok    bool
	drain Drain
}

type outgoing struct {
	cancel <-chan struct{}
	value  any
}

type session struct {
	conn *net.UnixConn
	done chan struct{}
	wake chan struct{}
	send chan outgoing

	mu      sync.Mutex
	pending map[string]chan response
	latest  *frame
}

// GatewayProto is the egress gateway protocol of this binary's gateway,
// sent in every authority frame. From 1 the gateway strips the refusal tag
// from upstream responses to plain-HTTP requests, so the proxy may trust the
// tag there. Keep it equal to GatewayProto in internal/ha/egress.go.
const GatewayProto = 1

type frame struct {
	Type         string `json:"type"`
	Seq          uint64 `json:"seq"`
	GatewayProto int    `json:"gateway_proto"`
	Authority
}

type Server struct {
	listener *net.UnixListener
	timeout  time.Duration
	changes  chan struct{}

	mu     sync.Mutex
	active *session
	peer   Peer
	seq    uint64
	value  Authority
}

func Listen(path, mode string, timeout time.Duration) (*Server, error) {
	info, err := os.Lstat(path)
	switch {
	case err == nil:
		if info.Mode()&os.ModeSocket == 0 {
			return nil, errors.New("IPC path already exists and is not a socket")
		}
		conn, errDial := net.DialTimeout("unix", path, timeout)
		if errDial == nil {
			_ = conn.Close()
			return nil, errors.New("IPC socket is already listening")
		}
		if !errors.Is(errDial, syscall.ECONNREFUSED) {
			return nil, fmt.Errorf("check existing IPC socket: %w", errDial)
		}
		current, errStat := os.Lstat(path)
		if errStat != nil || !os.SameFile(info, current) {
			return nil, errors.New("IPC socket changed while checking it")
		}
		if errRemove := os.Remove(path); errRemove != nil {
			return nil, fmt.Errorf("remove stale IPC socket: %w", errRemove)
		}
	case !errors.Is(err, os.ErrNotExist):
		return nil, fmt.Errorf("check IPC socket path: %w", err)
	}
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, fmt.Errorf("listen on IPC socket: %w", err)
	}
	if errChmod := os.Chmod(path, 0600); errChmod != nil {
		_ = ln.Close()
		return nil, fmt.Errorf("chmod IPC socket: %w", errChmod)
	}
	return &Server{
		listener: ln, timeout: timeout, changes: make(chan struct{}, 1),
		value: Authority{Role: "standby", Mode: mode, Admission: "closed"},
	}, nil
}

func (s *Server) Serve(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(ctx, func() { _ = s.listener.Close() })
	var peers sync.WaitGroup
	defer func() {
		cancel()
		stop()
		_ = s.listener.Close()
		peers.Wait()
	}()
	for {
		conn, err := s.listener.AcceptUnix()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return fmt.Errorf("accept proxy IPC: %w", err)
		}
		peers.Go(func() { s.servePeer(ctx, conn) })
	}
}

func (s *Server) Close() error {
	return s.listener.Close()
}

func (s *Server) Peer() Peer {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.peer
}

func (s *Server) Changes() <-chan struct{} { return s.changes }

func notify(ch chan<- struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

func (s *Server) setFrame(p *session, value Authority) {
	s.seq++
	p.mu.Lock()
	p.latest = &frame{Type: "authority", Seq: s.seq, GatewayProto: GatewayProto, Authority: value}
	p.mu.Unlock()
	notify(p.wake)
}

// Publish binds writer frames to the peer for which liveness was checked.
func (s *Server) Publish(value Authority, peerID uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.value = value
	if s.active != nil && (value.Role != "writer" || peerID == s.peer.ID) {
		s.setFrame(s.active, value)
	}
}

func (s *Server) servePeer(ctx context.Context, conn *net.UnixConn) {
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	_ = conn.SetReadDeadline(time.Now().Add(s.timeout))
	scanner := bufio.NewScanner(conn)
	var first envelope
	if !scanner.Scan() || json.Unmarshal(scanner.Bytes(), &first) != nil {
		return
	}
	var hello struct {
		Proto int `json:"proto"`
		PID   int `json:"pid"`
	}
	if first.Type != "hello" || json.Unmarshal(scanner.Bytes(), &hello) != nil || hello.Proto != 1 || hello.PID <= 0 {
		code := "invalid_hello"
		if first.Type != "hello" {
			code = "unknown_type"
		}
		_ = conn.SetWriteDeadline(time.Now().Add(s.timeout))
		_ = json.NewEncoder(conn).Encode(errorFrame(first.ID, code))
		return
	}
	_ = conn.SetReadDeadline(time.Time{})

	p := &session{
		conn: conn, done: make(chan struct{}), wake: make(chan struct{}, 1),
		send: make(chan outgoing, 8), pending: make(map[string]chan response),
	}
	s.mu.Lock()
	if s.active != nil {
		_ = s.active.conn.Close()
	}
	s.active = p
	s.peer = Peer{ID: s.peer.ID + 1, PID: hello.PID, Connected: true}
	value := s.value
	if value.Role == "writer" {
		value.Role, value.ValidUntil, value.Admission = "fenced", 0, "closed"
	}
	s.setFrame(p, value)
	s.mu.Unlock()
	notify(s.changes)

	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		s.writePeer(p)
	}()
	defer func() {
		s.mu.Lock()
		if s.active == p {
			s.active = nil
			s.peer.Connected = false
			notify(s.changes)
		}
		s.mu.Unlock()
		close(p.done)
		_ = conn.Close()
		<-writerDone
	}()

	for scanner.Scan() {
		var incoming envelope
		if json.Unmarshal(scanner.Bytes(), &incoming) != nil {
			continue
		}
		switch incoming.Type {
		case "command_result", "drain":
			reply, err := decodeResponse(incoming.Type, scanner.Bytes())
			if err != nil {
				continue
			}
			p.mu.Lock()
			result := p.pending[incoming.ID]
			p.mu.Unlock()
			if result != nil {
				select {
				case result <- reply:
				default:
				}
			}
		default:
			select {
			case p.send <- outgoing{value: errorFrame(incoming.ID, "unknown_type")}:
			default:
				return
			}
		}
	}
}

func errorFrame(id, code string) map[string]string {
	return map[string]string{"type": "error", "id": id, "error": code}
}

func (s *Server) writePeer(p *session) {
	defer p.conn.Close()
	encoder := json.NewEncoder(p.conn)
	write := func(value any) error {
		if err := p.conn.SetWriteDeadline(time.Now().Add(s.timeout)); err != nil {
			return err
		}
		return encoder.Encode(value)
	}
	writeLatest := func() error {
		p.mu.Lock()
		value := p.latest
		p.latest = nil
		p.mu.Unlock()
		if value == nil {
			return nil
		}
		return write(value)
	}
	for {
		select {
		case <-p.done:
			return
		case <-p.wake:
			if writeLatest() != nil {
				return
			}
		case request := <-p.send:
			select {
			case <-request.cancel:
				continue
			default:
			}
			// A drain query acknowledges prior state only if its peer
			// processes the latest published frame before the query.
			if writeLatest() != nil || write(request.value) != nil {
				return
			}
		}
	}
}

func (s *Server) call(ctx context.Context, peerID uint64, request wireRequest, responseType string, timeout time.Duration) (response, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	s.mu.Lock()
	p := s.active
	if p == nil || s.peer.ID != peerID {
		s.mu.Unlock()
		return response{}, ErrDisconnected
	}
	s.seq++
	id := strconv.FormatUint(s.seq, 10)
	s.mu.Unlock()
	request.ID = id
	result := make(chan response, 1)
	p.mu.Lock()
	p.pending[id] = result
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		delete(p.pending, id)
		p.mu.Unlock()
	}()
	select {
	case p.send <- outgoing{cancel: ctx.Done(), value: request}:
	case <-p.done:
		return response{}, ErrDisconnected
	case <-ctx.Done():
		return response{}, ctx.Err()
	}
	select {
	case incoming := <-result:
		if incoming.kind != responseType {
			return response{}, errors.New("unexpected proxy IPC response")
		}
		return incoming, nil
	case <-p.done:
		return response{}, ErrDisconnected
	case <-ctx.Done():
		return response{}, ctx.Err()
	}
}

func (s *Server) Command(ctx context.Context, peerID uint64, command Command) error {
	timeout := s.timeout
	if command.Op == "fence_now" {
		timeout = time.Second
	}
	response, err := s.call(ctx, peerID, wireRequest{envelope: envelope{Type: "command"}, Command: command}, "command_result", timeout)
	if err != nil {
		return fmt.Errorf("send proxy command %s: %w", command.Op, err)
	}
	if !response.ok {
		return fmt.Errorf("proxy rejected %s", command.Op)
	}
	return nil
}

func (s *Server) Drain(ctx context.Context, peerID uint64) (Drain, error) {
	response, err := s.call(ctx, peerID, wireRequest{envelope: envelope{Type: "query"}, What: "drain"}, "drain", s.timeout)
	if err != nil {
		return Drain{}, fmt.Errorf("query proxy drain: %w", err)
	}
	if response.drain.Admitted < 0 || response.drain.Dispatched < 0 || response.drain.BackgroundInflight < 0 || response.drain.Upgraded < 0 {
		return Drain{}, errors.New("invalid proxy drain counters")
	}
	return response.drain, nil
}

func decodeResponse(kind string, data []byte) (response, error) {
	if kind == "command_result" {
		var wire struct {
			OK bool `json:"ok"`
		}
		err := json.Unmarshal(data, &wire)
		return response{kind: kind, ok: wire.OK}, err
	}
	var wire struct {
		Admitted           *int `json:"admitted"`
		Dispatched         *int `json:"dispatched"`
		BackgroundInflight *int `json:"background_inflight"`
		Upgraded           *int `json:"upgraded"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return response{}, err
	}
	if wire.Admitted == nil || wire.Dispatched == nil || wire.BackgroundInflight == nil || wire.Upgraded == nil {
		return response{}, errors.New("missing proxy drain counters")
	}
	return response{kind: kind, drain: Drain{*wire.Admitted, *wire.Dispatched, *wire.BackgroundInflight, *wire.Upgraded}}, nil
}
