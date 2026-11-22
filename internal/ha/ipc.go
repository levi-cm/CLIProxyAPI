package ha

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"time"

	log "github.com/sirupsen/logrus"
)

// ProtocolVersion is the IPC protocol version sent in hello.
const ProtocolVersion = 1

// Reconnect backoff bounds (increment-1.md: 100 ms → 1 s).
const (
	reconnectMin = 100 * time.Millisecond
	reconnectMax = time.Second
)

const maxMessageBytes = 1 << 20

// inbound is any message the agent sends; unknown fields are ignored.
type inbound struct {
	Type   string `json:"type"`
	ID     string `json:"id"`
	Op     string `json:"op"`
	Reason string `json:"reason"`
	What   string `json:"what"`
	Error  string `json:"error"`
	Authority
}

type helloMsg struct {
	Type    string `json:"type"`
	Proto   int    `json:"proto"`
	PID     int    `json:"pid"`
	Version string `json:"version"`
}

type commandResultMsg struct {
	Type  string `json:"type"`
	ID    string `json:"id"`
	OK    bool   `json:"ok"`
	Error string `json:"error"`
}

type drainMsg struct {
	Type               string `json:"type"`
	ID                 string `json:"id"`
	Admitted           int64  `json:"admitted"`
	Dispatched         int64  `json:"dispatched"`
	Upgraded           int    `json:"upgraded"`
	BackgroundInflight int64  `json:"background_inflight"`
}

type errorMsg struct {
	Type  string `json:"type"`
	ID    string `json:"id"`
	Error string `json:"error"`
}

// Run keeps one connection to the agent, reconnecting with backoff, until ctx
// ends. A lost connection keeps the last deadline: the local timer fences at
// valid_until unless a reconnected agent extends it. When ctx ends the client
// fences, because the process is shutting down.
func (c *Client) Run(ctx context.Context) {
	c.mu.Lock()
	c.runCtx = ctx
	c.mu.Unlock()
	backoff := reconnectMin
	dialer := net.Dialer{}
	failures := 0
	for ctx.Err() == nil {
		conn, errDial := dialer.DialContext(ctx, "unix", c.socketPath)
		if errDial != nil {
			failures++
			if failures == 1 || failures%50 == 0 {
				log.WithFields(log.Fields{"component": "ha", "socket": c.socketPath, "attempts": failures}).WithError(errDial).Warn("ha: agent socket unavailable")
			}
		} else {
			failures = 0
			backoff = reconnectMin
			errServe := c.serveConn(ctx, conn)
			c.onDisconnect(errServe)
		}
		if !sleepCtx(ctx, backoff) {
			break
		}
		backoff *= 2
		if backoff > reconnectMax {
			backoff = reconnectMax
		}
	}
	c.fenceNow("shutdown", true)
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func (c *Client) serveConn(ctx context.Context, conn net.Conn) error {
	c.mu.Lock()
	c.connected = true
	c.sessionFresh = true
	// Keep the effective handover restrictions until this session supplies
	// its first frame. Commands from the old connection end here.
	if c.cmdAdmissionClosed {
		c.auth.Admission = "closed"
	}
	c.auth.FreezeReads = c.auth.FreezeReads || c.cmdFreezeReads
	c.cmdAdmissionClosed, c.cmdFreezeReads, c.backgroundPaused = false, false, false
	c.mu.Unlock()
	c.writeMu.Lock()
	c.ipcConn = conn
	c.writeMu.Unlock()

	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	defer func() {
		c.writeMu.Lock()
		c.ipcConn = nil
		c.writeMu.Unlock()
		if errClose := conn.Close(); errClose != nil && !errors.Is(errClose, net.ErrClosed) {
			log.WithError(errClose).Debug("ha: close agent connection")
		}
	}()

	if errHello := c.send(helloMsg{Type: "hello", Proto: ProtocolVersion, PID: c.pid, Version: c.version}); errHello != nil {
		return fmt.Errorf("send hello: %w", errHello)
	}
	log.WithFields(log.Fields{"component": "ha", "socket": c.socketPath}).Info("ha: connected to agent")

	scanner := bufio.NewScanner(conn)
	scanner.Buffer(make([]byte, 0, 64*1024), maxMessageBytes)
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}
		var msg inbound
		if errDecode := json.Unmarshal(line, &msg); errDecode != nil {
			log.WithError(errDecode).Warn("ha: invalid message from agent")
			continue
		}
		if errHandle := c.handle(msg); errHandle != nil {
			return errHandle
		}
	}
	if errScan := scanner.Err(); errScan != nil {
		return fmt.Errorf("read agent socket: %w", errScan)
	}
	return errors.New("agent closed the connection")
}

func (c *Client) handle(msg inbound) error {
	switch msg.Type {
	case "authority":
		c.ApplyAuthority(msg.Authority)
		return nil
	case "command":
		result := commandResultMsg{Type: "command_result", ID: msg.ID, OK: true}
		var errCommand error
		if msg.Op == "fence_now" && msg.Reason == "retire" {
			errCommand = c.fenceNow("retire", true)
		} else {
			errCommand = c.ApplyCommand(msg.Op)
		}
		if errCommand != nil {
			result.OK = false
			result.Error = errCommand.Error()
		}
		return c.send(result)
	case "query":
		if msg.What != "drain" {
			return c.send(errorMsg{Type: "error", ID: msg.ID, Error: "unknown_query"})
		}
		c.mu.Lock()
		admitted, dispatched, background := c.Counters()
		reply := drainMsg{Type: "drain", ID: msg.ID, Admitted: admitted, Dispatched: dispatched, BackgroundInflight: background, Upgraded: len(c.conns)}
		c.mu.Unlock()
		return c.send(reply)
	case "error":
		log.WithFields(log.Fields{"component": "ha", "id": msg.ID, "error": msg.Error}).Warn("ha: agent reported an error")
		return nil
	default:
		return c.send(errorMsg{Type: "error", ID: msg.ID, Error: "unknown_type"})
	}
}

func (c *Client) send(v any) error {
	payload, errMarshal := json.Marshal(v)
	if errMarshal != nil {
		return fmt.Errorf("marshal ipc message: %w", errMarshal)
	}
	payload = append(payload, '\n')
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.ipcConn == nil {
		return errors.New("agent not connected")
	}
	if _, errWrite := c.ipcConn.Write(payload); errWrite != nil {
		return fmt.Errorf("write agent socket: %w", errWrite)
	}
	return nil
}

func (c *Client) onDisconnect(cause error) {
	c.mu.Lock()
	c.connected = false
	deadline := c.auth.ValidUntilBoottimeNs
	c.evaluateLocked(c.clock.NowBoottimeNs())
	c.mu.Unlock()
	entry := log.WithFields(log.Fields{"component": "ha", "valid_until_boottime_ns": deadline})
	if cause != nil {
		entry = entry.WithError(cause)
	}
	entry.Warn("ha: agent connection lost; authority holds only until its deadline")
}
