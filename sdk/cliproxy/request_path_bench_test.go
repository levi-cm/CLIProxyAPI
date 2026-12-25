package cliproxy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/accountpolicy"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	claudehandler "github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers/claude"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	log "github.com/sirupsen/logrus"
)

type benchTransport struct{ stream string }

func (t benchTransport) RoundTripperFor(*coreauth.Auth) http.RoundTripper { return t }

func (t benchTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Body != nil {
		if _, err := io.Copy(io.Discard, r.Body); err != nil {
			return nil, err
		}
	}
	header := http.Header{
		"Content-Type":                               {"text/event-stream"},
		"Anthropic-Ratelimit-Unified-7d-Reset":       {fmt.Sprint(time.Now().Add(72 * time.Hour).Unix())},
		"Anthropic-Ratelimit-Unified-7d-Utilization": {"0.31"},
	}
	return &http.Response{StatusCode: http.StatusOK, Header: header, Body: io.NopCloser(strings.NewReader(t.stream)), Request: r}, nil
}

type discardWriter struct {
	header http.Header
	status int
	bytes  int
}

func (w *discardWriter) Header() http.Header         { return w.header }
func (w *discardWriter) WriteHeader(status int)      { w.status = status }
func (w *discardWriter) Write(p []byte) (int, error) { w.bytes += len(p); return len(p), nil }
func (w *discardWriter) Flush()                      {}

// benchSSE is a generated answer with the given number of text deltas.
func benchSSE(events int) string {
	var out strings.Builder
	out.WriteString("event: message_start\n" + `data: {"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","content":[],"model":"claude-opus-5-6","stop_reason":null,"usage":{"input_tokens":3,"cache_read_input_tokens":120000,"cache_creation_input_tokens":900,"output_tokens":1}}}` + "\n\n")
	out.WriteString("event: content_block_start\n" + `data: {"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"Bash","input":{}}}` + "\n\n")
	for i := range events {
		fmt.Fprintf(&out, "event: content_block_delta\n"+`data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"generated \"part\" %d of the answer"}}`+"\n\n", i)
	}
	out.WriteString("event: content_block_stop\n" + `data: {"type":"content_block_stop","index":0}` + "\n\n")
	out.WriteString("event: message_delta\n" + `data: {"type":"message_delta","delta":{"stop_reason":"tool_use","stop_sequence":null},"usage":{"output_tokens":500}}` + "\n\n")
	out.WriteString("event: message_stop\n" + `data: {"type":"message_stop"}` + "\n\n")
	return out.String()
}

// benchAgentBody has the key order and proportions of a Claude Code request.
func benchAgentBody(tb testing.TB, size int, session string) []byte {
	tb.Helper()
	quote := func(value string) string {
		var data bytes.Buffer
		encoder := json.NewEncoder(&data)
		encoder.SetEscapeHTML(false)
		if err := encoder.Encode(value); err != nil {
			tb.Fatal(err)
		}
		return strings.TrimSuffix(data.String(), "\n")
	}
	output := strings.Repeat("func main() {\n\tfmt.Println(\"generated output\", 42) // <ok> & done\n}\n"+strings.Repeat("The generated step finished and the next line continues.\n", 4), 14)
	var body strings.Builder
	body.WriteString(`{"model":"claude-opus-5-6","messages":[{"role":"user","content":[{"type":"text","text":"Please repair the generated project."}]}`)
	for i := 0; body.Len() < size; i++ {
		fmt.Fprintf(&body, `,{"role":"assistant","content":[{"type":"text","text":"Step %d."},{"type":"tool_use","id":"toolu_%06d","name":"Bash","input":{"command":"make step-%d","description":"Run one step"}}]}`, i, i, i)
		fmt.Fprintf(&body, `,{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_%06d","content":[{"type":"text","text":%s}]}]}`, i, quote(output))
	}
	body.WriteString(`],"system":[{"type":"text","text":"You are Claude Code, Anthropic's official CLI for Claude."},{"type":"text","text":"Generated instructions.","cache_control":{"type":"ephemeral"}}],"tools":[`)
	for i := range 30 {
		if i > 0 {
			body.WriteByte(',')
		}
		name := fmt.Sprintf("tool_%02d", i)
		if i == 0 {
			name = "Bash"
		}
		fmt.Fprintf(&body, `{"name":%q,"description":%s,"input_schema":{"type":"object","properties":{"command":{"type":"string"},"description":{"type":"string"}}}}`, name, quote(output[:1500]))
	}
	user := fmt.Sprintf(`{"device_id":"%064d","account_uuid":"","session_id":"%s"}`, 7, session)
	fmt.Fprintf(&body, `],"metadata":{"user_id":%s},"max_tokens":128000,"thinking":{"type":"adaptive"},"context_management":{"edits":[{"type":"clear_thinking_20251015","keep":"all"}]},"output_config":{"effort":"high"},"stream":true}`, quote(user))
	return []byte(body.String())
}

type usageDrain chan struct{}

func (d usageDrain) HandleUsage(_ context.Context, record coreusage.Record) {
	if d != nil && record.Provider == "bench-drain" {
		close(d)
	}
}

type benchRouter struct {
	engine *gin.Engine
	bodies [][]byte
	ids    []string
}

// newBenchRouter wires the production path between "body received" and the
// HTTP transport: handler, account selection with the account policy, executor
// and the durable usage plugins. Request logging is not part of it.
func newBenchRouter(tb testing.TB, sessions, size, events int) *benchRouter {
	tb.Helper()
	log.SetOutput(io.Discard)
	tb.Cleanup(func() { log.SetOutput(log.StandardLogger().Out) })
	gin.SetMode(gin.ReleaseMode)
	manager := coreauth.NewManager(nil, &coreauth.RoundRobinSelector{}, nil)
	fixture := &policyFixtureProvider{snapshots: map[string]accountpolicy.Snapshot{}}
	now := time.Now().UTC()
	for i := range 4 {
		id := fmt.Sprintf("codex-%d", i)
		policyTestAuth(tb, manager, id, "account-"+id)
		snapshot := accountpolicy.Snapshot{Status: "healthy", Eligible: true, ObservedAt: now, InventoryObservedAt: now, InventoryComplete: true}
		for _, scope := range []string{"ordinary", "spark", "review"} {
			for _, seconds := range []int64{18000, 604800} {
				snapshot.Buckets = append(snapshot.Buckets, accountpolicy.Bucket{Scope: scope, DurationSeconds: seconds, UsedPercent: 20, ObservedAt: now, ResetAt: now.Add(time.Duration(seconds) * time.Second)})
			}
		}
		for c := range 4 {
			expiry := now.Add(time.Duration(c+5) * 24 * time.Hour)
			snapshot.Credits = append(snapshot.Credits, accountpolicy.Credit{ID: fmt.Sprintf("credit-%d", c), Type: "codex_rate_limits", Status: "available", Title: "Generated", GrantedAt: now, DetailsKnown: true, Scopes: []string{"ordinary"}, ExpiresAt: &expiry})
		}
		fixture.snapshots[id] = snapshot
	}
	models := []*registry.ModelInfo{{ID: "claude-opus-5-6", Object: "model", OwnedBy: "anthropic", Type: "claude", ContextLength: 1000000, MaxCompletionTokens: 128000, Thinking: &registry.ThinkingSupport{Levels: []string{"low", "medium", "high"}, DynamicAllowed: true}}}
	for i := range 3 {
		id := fmt.Sprintf("claude-%d", i)
		auth := &coreauth.Auth{ID: id, Provider: "claude", Label: id, Status: coreauth.StatusActive, Attributes: map[string]string{"api_key": "sk-ant-oat-bench", "auth_kind": "oauth"}, Metadata: map[string]any{"account_uuid": fmt.Sprintf("aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa%d", i)}}
		if _, err := manager.Register(context.Background(), auth); err != nil {
			tb.Fatal(err)
		}
		registry.GetGlobalRegistry().RegisterClient(id, "claude", models)
		tb.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
	}
	cfg := &config.Config{AccountPolicy: accountpolicy.DefaultSettings()}
	cfg.AccountPolicy.StateDir = tb.TempDir()
	cfg.AccountPolicy.Enabled, cfg.AccountPolicy.ObservationsEnabled, cfg.AccountPolicy.UsageHistoryEnabled = true, true, true
	cfg.AccountPolicy.Automation = "notify"
	service, err := NewBuilder().WithConfig(cfg).WithConfigPath("config.yaml").WithCoreAuthManager(manager).WithAccountPolicyProvider(fixture).Build()
	if err != nil {
		tb.Fatal(err)
	}
	if err = service.accountPolicy.Refresh(context.Background(), ""); err != nil {
		tb.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	if err = service.startAccountPolicy(ctx); err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() {
		// Records are written one after the other, so all of them are on disk
		// when this last one arrives and the directory can be removed.
		drained := usageDrain(make(chan struct{}))
		coreusage.RegisterNamedPlugin("bench-drain", drained)
		coreusage.PublishRecord(context.Background(), coreusage.Record{Provider: "bench-drain"})
		<-drained
		coreusage.RegisterNamedPlugin("bench-drain", usageDrain(nil))
		cancel()
		service.stopAccountPolicy()
	})
	manager.SetRoundTripperProvider(benchTransport{stream: benchSSE(events)})
	manager.RegisterExecutor(executor.NewClaudeExecutor(cfg))

	handler := claudehandler.NewClaudeCodeAPIHandler(handlers.NewBaseAPIHandlers(&cfg.SDKConfig, manager))
	engine := gin.New()
	engine.POST("/v1/messages", func(c *gin.Context) { c.Set("userApiKey", "bench-client") }, handler.ClaudeMessages)
	router := &benchRouter{engine: engine}
	for i := range sessions {
		id := fmt.Sprintf("bbbbbbbb-bbbb-4bbb-8bbb-%012d", i)
		router.ids = append(router.ids, id)
		router.bodies = append(router.bodies, benchAgentBody(tb, size, id))
	}
	return router
}

func (r *benchRouter) send(tb testing.TB, i int) {
	i %= len(r.bodies)
	request := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(r.bodies[i]))
	request.Header = http.Header{
		"Content-Type":             {"application/json"},
		"User-Agent":               {"generated-agent/1.0"}, // cloaked, as the recorded production traffic
		"X-Claude-Code-Session-Id": {r.ids[i]},
		"X-App":                    {"cli"},
		"Anthropic-Version":        {"2023-06-01"},
		"Anthropic-Beta":           {"claude-code-20250219,interleaved-thinking-2025-05-14,context-management-2025-06-27"},
	}
	writer := &discardWriter{header: http.Header{}}
	r.engine.ServeHTTP(writer, request)
	if (writer.status != 0 && writer.status != http.StatusOK) || writer.bytes < 1000 {
		tb.Errorf("status %d, %d bytes", writer.status, writer.bytes)
	}
}

func BenchmarkClaudeRequestPath(b *testing.B) {
	for _, size := range []int{4 << 10, 550 << 10} {
		for _, events := range []int{4, 300} {
			b.Run(fmt.Sprintf("%dKiB/%devents", size>>10, events), func(b *testing.B) {
				router := newBenchRouter(b, 4, size, events)
				b.ReportAllocs()
				i := 0
				for b.Loop() {
					router.send(b, i)
					i++
				}
			})
		}
	}
}

func BenchmarkClaudeRequestPathParallel(b *testing.B) {
	router := newBenchRouter(b, 16, 100<<10, 300)
	b.ReportAllocs()
	b.SetParallelism(40)
	var next atomic.Int64
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			router.send(b, int(next.Add(1)))
		}
	})
}
