//go:build loadtest

package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"math"
	"math/rand"
	"net/http"
	"net/http/httptrace"
	"strings"
	"sync/atomic"
	"time"
)

const (
	apiKey     = "loadtest-local-key"
	markPrefix = "LTMARK-"
	markLen    = len(markPrefix) + 12
)

// agent is one conversation. Its body has the shape Claude Code sends: history
// grows every turn, only the newest user message carries the cache breakpoint.
type agent struct {
	id      int
	c       *corpus
	session string
	agentID string
	head    []byte
	history []byte // finished messages, comma-terminated
	last    []byte // newest user message without its closing cache breakpoint
	tail    []byte
	limit   int // compaction size
	turn    int
	toolID  string
}

// bodyQuantile gives agent i of n its starting size, so every run and every
// commit sees the same distribution: log-normal, mean about meanMB, cut at 4 MB.
func bodyQuantile(i, n int, meanMB float64) int {
	const sigma = 0.85
	p := (float64(i) + 0.5) / float64(n)
	z := math.Sqrt2 * math.Erfinv(2*p-1)
	return int(1e6 * min(4, meanMB*math.Exp(sigma*z-sigma*sigma/2)))
}

func newAgent(id, size int) *agent {
	a := &agent{id: id, c: newCorpus(int64(id) + 1000)}
	a.session, a.agentID = a.c.uuid(), "a"+a.c.hex(16)
	a.limit = min(4_200_000, max(size*8/5, 300_000))
	a.head = []byte(`{"model":"claude-opus-5-6","messages":[`)
	t := []byte(`],"system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1.358.b7e; cc_entrypoint=t3-code; cc_is_subagent=true;"},{"type":"text","text":"You are Claude Code, Anthropic's official CLI for Claude, running within the Claude Agent SDK.","cache_control":{"type":"ephemeral"}},{"type":"text","text":`)
	t = append(quote(t, a.c.text(3000)), `,"cache_control":{"type":"ephemeral"}}],"tools":[`...)
	for i, name := range []string{"Agent", "Bash", "Edit", "Read", "Write", "Glob", "Grep", "WebFetch", "WebSearch", "Skill", "TodoWrite", "ToolSearch", "ReportFindings"} {
		if i > 0 {
			t = append(t, ',')
		}
		t = append(quote(append(t, `{"name":"`+name+`","description":`...), a.c.text(1300)), `,"input_schema":{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","properties":{"command":{"description":`...)
		t = append(quote(t, a.c.text(120)), `,"type":"string"},"description":{"description":"short","type":"string"}},"required":["command"],"additionalProperties":false}}`...)
	}
	t = append(t, `],"metadata":{"user_id":"{\"device_id\":\"`+a.c.hex(64)+`\",\"account_uuid\":\"\",\"session_id\":\"`+a.session+`\",\"cc_entrypoint\":\"t3-code\"}"},"max_tokens":128000,"thinking":{"type":"adaptive","display":"summarized"},"context_management":{"edits":[{"type":"clear_thinking_20251015","keep":"all"}]},"output_config":{"effort":"high"},"stream":true}`...)
	a.tail = t
	a.fill(size)
	return a
}

// fill starts the conversation and grows it to about size bytes.
func (a *agent) fill(size int) {
	a.history = append(make([]byte, 0, max(0, size-len(a.tail))+64<<10), `{"role":"user","content":[{"type":"text","text":`...)
	a.history = append(quote(a.history, a.c.text(min(18000, size/4))), `}]},{"role":"system","content":`...)
	a.history = append(quote(a.history, a.c.text(min(18000, size/4))), `},`...)
	a.last = nil
	a.advance()
	for a.size() < size {
		a.advance()
	}
}

func (a *agent) size() int {
	return len(a.head) + len(a.history) + len(a.last) + len(a.tail) + 48
}

// advance adds the assistant's answer and the next tool results.
func (a *agent) advance() {
	if a.size() > a.limit {
		a.fill(max(120_000, a.limit/5))
		return
	}
	if len(a.last) > 0 {
		a.history = append(append(a.history, a.last...), `}]},`...)
	}
	h := append(a.history, `{"role":"assistant","content":[`...)
	if a.c.rnd.Intn(2) == 0 {
		h = quote(append(h, `{"type":"thinking","thinking":`...), a.c.text(a.c.size(500)))
		h = append(h, `,"signature":"`+a.c.signature()+`"},`...)
	}
	if a.c.rnd.Intn(4) == 0 {
		h = append(quote(append(h, `{"type":"text","text":`...), a.c.text(a.c.size(900))), "},"...)
	}
	a.toolID = "toolu_01" + a.c.hex(22)
	h = quote(append(h, `{"type":"tool_use","id":"`+a.toolID+`","name":"Bash","input":{"command":`...), a.c.text(a.c.size(900)))
	a.history = append(quote(append(h, `,"description":`...), a.c.word()+" "+a.c.word()), `},"caller":{"type":"direct"}}]},`...)
	a.last = append(a.last[:0], `{"role":"user","content":[{"tool_use_id":"`+a.toolID+`","type":"tool_result","is_error":false,"content":`...)
	a.last = quote(a.last, a.mark()+" "+a.c.text(a.c.size(5300)))
	a.turn++
}

func (a *agent) mark() string { return fmt.Sprintf("%s%05d%07d", markPrefix, a.id, a.turn) }

func (a *agent) request(ctx context.Context, base string) (*http.Request, string, int) {
	const breakpoint = `,"cache_control":{"type":"ephemeral"}}]}`
	mark := string(a.last[bytes.Index(a.last, []byte(markPrefix)):][:markLen])
	n := len(a.head) + len(a.history) + len(a.last) + len(breakpoint) + len(a.tail)
	body := io.MultiReader(bytes.NewReader(a.head), bytes.NewReader(a.history), bytes.NewReader(a.last), strings.NewReader(breakpoint), bytes.NewReader(a.tail))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/v1/messages?beta=true", body)
	if err != nil {
		panic(err)
	}
	req.ContentLength = int64(n)
	for k, v := range map[string]string{
		"X-App": "cli", "X-Stainless-Package-Version": "0.128.0", "Content-Type": "application/json",
		"Anthropic-Dangerous-Direct-Browser-Access": "true", "X-Stainless-Arch": "x64",
		"Anthropic-Beta":  "claude-code-20250219,interleaved-thinking-2025-05-14,context-management-2025-06-27,per-turn-control-2026-07-01,mid-conversation-tool-changes-2026-07-01,inline-tools-2026-09-15,advisor-tool-2026-03-01,thinking-token-count-2026-05-13,advanced-tool-use-2025-11-20,effort-2025-11-24,fallback-credit-2026-06-01",
		"Accept-Encoding": "gzip, deflate, br, zstd", "X-Stainless-Os": "Linux", "X-Stainless-Retry-Count": "0",
		"X-Api-Key": apiKey, "X-Stainless-Runtime-Version": "v26.12.1", "X-Claude-Code-Agent-Id": a.agentID,
		"X-Claude-Code-Session-Id": a.session, "X-Stainless-Runtime": "node", "Anthropic-Version": "2023-06-01",
		"Accept": "application/json", "X-Stainless-Lang": "js", "X-Stainless-Timeout": "600",
		"User-Agent": "claude-cli/2.1.358 (external, t3-code, agent-sdk/0.3.321)",
	} {
		req.Header.Set(k, v)
	}
	return req, mark, n
}

type load struct {
	opt     *options
	base    string
	ledger  *ledger
	client  *http.Client
	starts  chan struct{} // open loop: one token per arrival
	waiting atomic.Int64  // open loop: arrivals without a free agent
}

// run drives one agent until ctx ends. The first request is spread over a full
// cycle so that agents do not start in one burst.
func (l *load) run(ctx context.Context, a *agent) {
	rnd := rand.New(rand.NewSource(int64(a.id)))
	cycle := l.opt.think + l.opt.stream + l.opt.ttft
	pause := time.Duration(rnd.Float64() * float64(cycle))
	for {
		if l.starts != nil {
			select {
			case <-l.starts:
			case <-ctx.Done():
				return
			}
		} else {
			select {
			case <-time.After(pause):
			case <-ctx.Done():
				return
			}
		}
		l.once(ctx, a)
		a.advance()
		pause = time.Duration(rnd.ExpFloat64() * float64(l.opt.think))
	}
}

func (l *load) once(ctx context.Context, a *agent) {
	req, mark, size := a.request(ctx, l.base)
	r := l.ledger.open(mark, size)
	req = req.WithContext(httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		WroteRequest: func(httptrace.WroteRequestInfo) { l.ledger.set(func() { r.sent = time.Now() }) },
	}))
	resp, err := l.client.Do(req)
	if err != nil {
		l.ledger.set(func() { r.err, r.done = err.Error(), time.Now() })
		return
	}
	defer func() { _ = resp.Body.Close() }()
	var first time.Time
	var end []byte
	buf := make([]byte, 16<<10)
	for err == nil {
		var n int
		n, err = resp.Body.Read(buf)
		if n > 0 && first.IsZero() {
			first = time.Now()
		}
		end = append(end, buf[:n]...)
		if len(end) > 600 {
			end = append(end[:0], end[len(end)-600:]...)
		}
	}
	l.ledger.set(func() {
		r.status, r.reply, r.done = resp.StatusCode, first, time.Now()
		if resp.StatusCode != http.StatusOK {
			r.err = string(end)
		} else if !bytes.Contains(end, []byte("message_stop")) {
			r.err = "stream ended without message_stop: " + err.Error()
		}
	})
}

// arrivals feeds a Poisson process of rate requests per second.
func (l *load) arrivals(ctx context.Context, rate float64) {
	rnd := rand.New(rand.NewSource(3))
	next := time.Now()
	for {
		next = next.Add(time.Duration(rnd.ExpFloat64() / rate * float64(time.Second)))
		select {
		case <-time.After(time.Until(next)):
		case <-ctx.Done():
			return
		}
		select {
		case l.starts <- struct{}{}:
			continue
		default:
			l.waiting.Add(1)
		}
		select {
		case l.starts <- struct{}{}:
		case <-ctx.Done():
			return
		}
	}
}
