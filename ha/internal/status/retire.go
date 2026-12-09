package status

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/ha/internal/authority"
	"github.com/router-for-me/CLIProxyAPI/v8/ha/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/ha/internal/handover"
)

// Handover outcomes that retire reports to the agent with its request.
const (
	handoverDisabled  = "disabled"
	handoverSkipped   = "skipped"
	handoverCommitted = "committed"
	handoverFailed    = "failed"
	handoverTimeout   = "timeout"
)

const retirePollInterval = 50 * time.Millisecond

var errHandoverDeadline = errors.New("retire handover bound reached")

// RetiredMarker is the file that the retire command creates when it exits.
// The proxy's preStop hook waits for it, so the proxy keeps serving until the
// handover and retirement are done.
func RetiredMarker(cfg config.Config) string {
	return filepath.Join(filepath.Dir(cfg.Socket), "retired")
}

// Retire retires the local agent through its admin listener. On a writer it
// first runs a planned handover to the peer, bounded by
// cfg.RetireHandoverTimeout, so admitted requests drain before the fence.
func Retire(ctx context.Context, cfg config.Config) error {
	outcome := handoverFailed
	defer func() { markRetired(RetiredMarker(cfg), outcome) }()
	token, err := readToken(cfg.Status.TokenFile)
	if err != nil {
		return err
	}
	host, port, err := net.SplitHostPort(cfg.Status.Listen)
	if err != nil {
		return fmt.Errorf("parse agent status address: %w", err)
	}
	switch host {
	case "", "0.0.0.0":
		host = "127.0.0.1"
	case "::":
		host = "::1"
	}
	c := &retireClient{
		base: "http://" + net.JoinHostPort(host, port), token: token, peer: peerOf(cfg.Node),
		bound: cfg.RetireHandoverTimeout, retireTimeout: authority.ShutdownBudget(cfg), poll: retirePollInterval,
		http: &http.Client{
			Transport:     &http.Transport{DisableKeepAlives: true},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		now: time.Now, sleep: sleepContext, log: slog.Default(),
	}
	outcome = c.runHandover(ctx)
	return c.retire(ctx, outcome)
}

// reportedHandover keeps only known outcomes from a retire request.
func reportedHandover(value string) string {
	switch value {
	case handoverDisabled, handoverSkipped, handoverCommitted, handoverFailed, handoverTimeout:
		return value
	}
	return "unreported"
}

func peerOf(node string) string {
	if node == "a" {
		return "b"
	}
	return "a"
}

// markRetired creates the marker for the proxy's preStop hook. A failure only
// makes the proxy wait until its own cap.
func markRetired(path, outcome string) {
	if err := os.WriteFile(path, []byte(outcome+"\n"), 0o644); err != nil {
		slog.Warn("retire_marker_failed", "error", err.Error())
	}
}

type retireClient struct {
	base, token, peer string
	bound             time.Duration
	retireTimeout     time.Duration
	poll              time.Duration
	http              *http.Client
	now               func() time.Time
	sleep             func(context.Context, time.Duration) error
	log               *slog.Logger
}

// runHandover hands writer authority to the peer before retirement. It always
// returns within the bound, and every outcome leads to the normal retire.
func (c *retireClient) runHandover(parent context.Context) string {
	if c.bound <= 0 {
		c.log.Info("retire_handover_skipped", "reason", "disabled")
		return handoverDisabled
	}
	start := c.now()
	deadline := start.Add(c.bound)
	// The context bounds hung agent calls; the injected clock bounds polling.
	ctx, cancel := context.WithTimeout(parent, c.bound)
	defer cancel()
	elapsed := func() int64 { return c.now().Sub(start).Milliseconds() }

	var status struct {
		Role string `json:"role"`
	}
	if code, err := c.call(ctx, http.MethodGet, "/v1/status", nil, &status); err != nil || code != http.StatusOK {
		c.log.Warn("retire_handover_skipped", "reason", "status_unavailable", "http_status", code, "error", errorText(err))
		return handoverSkipped
	}
	if status.Role != "writer" {
		c.log.Info("retire_handover_skipped", "reason", "not_writer", "role", status.Role)
		return handoverSkipped
	}
	for try := 1; ; try++ {
		id, err := c.begin(ctx, deadline)
		if err != nil {
			return c.stopped(ctx, "", err, elapsed())
		}
		c.log.Info("retire_handover_started", "attempt", id, "target", c.peer, "try", try, "elapsed_ms", elapsed())
		result, err := c.await(ctx, id, deadline)
		switch {
		case err != nil:
			return c.stopped(ctx, id, err, elapsed())
		case committed(result):
			c.log.Info("retire_handover_committed", "attempt", id, "target", c.peer, "outcome", result.Outcome,
				"elapsed_ms", elapsed())
			return handoverCommitted
		case result.Error == "drain_deadline":
			// Admission reopened; long requests may still finish in the next drain.
			c.log.Info("retire_handover_retry", "attempt", id, "reason", result.Error, "elapsed_ms", elapsed())
			if err := c.wait(ctx, deadline); err != nil {
				return c.stopped(ctx, id, err, elapsed())
			}
		default:
			c.log.Warn("retire_handover_failed", "attempt", id, "outcome", result.Outcome, "reason", result.Error,
				"elapsed_ms", elapsed())
			return handoverFailed
		}
	}
}

func (c *retireClient) stopped(ctx context.Context, id string, err error, elapsed int64) string {
	if errors.Is(err, errHandoverDeadline) || ctx.Err() != nil {
		c.log.Warn("retire_handover_timeout", "attempt", id, "bound_ms", c.bound.Milliseconds(), "elapsed_ms", elapsed)
		return handoverTimeout
	}
	c.log.Warn("retire_handover_failed", "attempt", id, "error", err.Error(), "elapsed_ms", elapsed)
	return handoverFailed
}

// begin starts an attempt. It waits while another attempt is still running,
// for example the reopen after a cancelled drain.
func (c *retireClient) begin(ctx context.Context, deadline time.Time) (string, error) {
	body, _ := json.Marshal(map[string]string{"to": c.peer})
	for {
		var reply struct {
			ID    string `json:"attempt_id"`
			Error string `json:"error"`
		}
		code, err := c.call(ctx, http.MethodPost, "/v1/handover", body, &reply)
		switch {
		case err != nil:
			return "", err
		case code == http.StatusAccepted && reply.ID != "":
			return reply.ID, nil
		case code != http.StatusConflict || reply.Error != handover.ErrBusy.Error():
			return "", fmt.Errorf("start handover: HTTP %d %s", code, reply.Error)
		}
		if err := c.wait(ctx, deadline); err != nil {
			return "", err
		}
	}
}

// await polls an attempt until it commits or ends.
func (c *retireClient) await(ctx context.Context, id string, deadline time.Time) (handover.Result, error) {
	for {
		var result handover.Result
		code, err := c.call(ctx, http.MethodGet, "/v1/handover/"+url.PathEscape(id), nil, &result)
		switch {
		case err != nil:
			return handover.Result{}, err
		case code != http.StatusOK:
			return handover.Result{}, fmt.Errorf("read handover: HTTP %d", code)
		case committed(result) || result.Outcome != "pending":
			return result, nil
		}
		if err := c.wait(ctx, deadline); err != nil {
			return handover.Result{}, err
		}
	}
}

// committed reports whether authority left this node. Retire continues at the
// commit, so a source that is shutting down never campaigns again.
func committed(result handover.Result) bool {
	return result.Outcome == "acquired" ||
		result.Outcome == "pending" && (result.State == "committed" || result.CommittedAt != nil)
}

func (c *retireClient) wait(ctx context.Context, deadline time.Time) error {
	left := deadline.Sub(c.now())
	if left <= 0 {
		return errHandoverDeadline
	}
	return c.sleep(ctx, min(c.poll, left))
}

func (c *retireClient) retire(ctx context.Context, outcome string) error {
	ctx, cancel := context.WithTimeout(ctx, c.retireTimeout)
	defer cancel()
	c.log.Info("retire_requested", "handover", outcome)
	code, err := c.call(ctx, http.MethodPost, "/v1/retire?handover="+outcome, nil, nil)
	if err != nil {
		return fmt.Errorf("request agent retirement: %w", err)
	}
	if code != http.StatusNoContent {
		return fmt.Errorf("agent retirement returned HTTP %d", code)
	}
	c.log.Info("retire_completed", "handover", outcome)
	return nil
}

// call sends one authenticated request and decodes a JSON reply into out.
func (c *retireClient) call(ctx context.Context, method, path string, body []byte, out any) (int, error) {
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, reader)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return resp.StatusCode, err
	}
	if out != nil && len(data) != 0 {
		// Error replies are JSON too; a decode failure only leaves out empty.
		_ = json.Unmarshal(data, out)
	}
	return resp.StatusCode, nil
}

func sleepContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func errorText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
