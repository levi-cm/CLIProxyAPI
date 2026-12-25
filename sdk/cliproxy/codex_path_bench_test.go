package cliproxy

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"runtime"
	"runtime/pprof"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/accountpolicy"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/api/middleware"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/pluginhost"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	claudehandler "github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers/claude"
	openaihandler "github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers/openai"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	log "github.com/sirupsen/logrus"
)

// loopbackTransport sends every request over real HTTP/1.1 to a local server,
// so buffers kept by net/http are part of a measurement.
type loopbackTransport struct {
	base   *http.Transport
	target *url.URL
}

func (t loopbackTransport) RoundTripperFor(*coreauth.Auth) http.RoundTripper { return t }

func (t loopbackTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	clone := *r
	target := *r.URL
	target.Scheme, target.Host = t.target.Scheme, t.target.Host
	clone.URL = &target
	return t.base.RoundTrip(&clone)
}

// codexSSE is a generated answer with the given number of text deltas.
func codexSSE(events int) string {
	var out strings.Builder
	out.WriteString("event: response.created\n" + `data: {"type":"response.created","sequence_number":0,"response":{"id":"resp_1","object":"response","status":"in_progress","model":"gpt-6.3-astra","output":[]}}` + "\n\n")
	out.WriteString("event: response.output_item.added\n" + `data: {"type":"response.output_item.added","sequence_number":1,"output_index":0,"item":{"id":"msg_1","type":"message","status":"in_progress","role":"assistant","content":[]}}` + "\n\n")
	for i := range events {
		fmt.Fprintf(&out, "event: response.output_text.delta\n"+`data: {"type":"response.output_text.delta","sequence_number":%d,"item_id":"msg_1","output_index":0,"content_index":0,"delta":"generated \"part\" %d of the answer"}`+"\n\n", i+2, i)
	}
	out.WriteString("event: response.output_item.done\n" + `data: {"type":"response.output_item.done","sequence_number":9000,"output_index":0,"item":{"id":"msg_1","type":"message","status":"completed","role":"assistant","content":[{"type":"output_text","text":"done"}]}}` + "\n\n")
	out.WriteString("event: response.completed\n" + `data: {"type":"response.completed","sequence_number":9001,"response":{"id":"resp_1","object":"response","status":"completed","model":"gpt-6.3-astra","output":[{"id":"msg_1","type":"message","status":"completed","role":"assistant","content":[{"type":"output_text","text":"done"}]}],"usage":{"input_tokens":150000,"input_tokens_details":{"cached_tokens":148000},"output_tokens":500,"output_tokens_details":{"reasoning_tokens":100},"total_tokens":150500}}}` + "\n\n")
	return out.String()
}

// codexAgentBody has the key order and proportions of a Codex CLI request.
func codexAgentBody(size int, session string) []byte {
	output := strings.Repeat(`func main() {\n\tfmt.Println(\"generated output\", 42) // <ok> & done\n}\nThe generated step finished and the next line continues.\n`, 25)
	var body strings.Builder
	body.WriteString(`{"model":"gpt-6.3-astra","instructions":"You are a generated coding agent.` + strings.Repeat(` Follow the generated rules.`, 400) + `","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"Please repair the generated project."}]}`)
	for i := 0; body.Len() < size; i++ {
		fmt.Fprintf(&body, `,{"type":"reasoning","summary":[],"encrypted_content":"gAAAAABo%s%06d"}`, strings.Repeat("Ab3dEf9h", 90), i)
		fmt.Fprintf(&body, `,{"type":"function_call","name":"shell","arguments":"{\"command\":[\"make\",\"step-%d\"]}","call_id":"call_%06d"}`, i, i)
		fmt.Fprintf(&body, `,{"type":"function_call_output","call_id":"call_%06d","output":"%s"}`, i, output)
	}
	body.WriteString(`],"tools":[`)
	for i := range 20 {
		if i > 0 {
			body.WriteByte(',')
		}
		name := fmt.Sprintf("tool_%02d", i)
		if i == 0 {
			name = "shell"
		}
		fmt.Fprintf(&body, `{"type":"function","name":%q,"description":"%s","strict":false,"parameters":{"type":"object","properties":{"command":{"type":"array","items":{"type":"string"}}},"required":["command"],"additionalProperties":false}}`, name, output[:900])
	}
	fmt.Fprintf(&body, `],"tool_choice":"auto","parallel_tool_calls":true,"reasoning":{"effort":"high","summary":"auto"},"store":false,"stream":true,"include":["reasoning.encrypted_content"],"prompt_cache_key":"%s"}`, session)
	return []byte(body.String())
}

type pathRouter struct {
	engine *gin.Engine
	bodies [][]byte
	ids    []string
	path   string
}

// newPathRouter wires the production path of both APIs between "body received"
// and the HTTP transport, with request logging when logDir is set.
func newPathRouter(tb testing.TB, path string, sessions, size int, transport coreauth.RoundTripperProvider, logDir string) *pathRouter {
	tb.Helper()
	log.SetOutput(io.Discard)
	gin.SetMode(gin.ReleaseMode)
	manager := coreauth.NewManager(nil, &coreauth.RoundRobinSelector{}, nil)
	fixture := &policyFixtureProvider{snapshots: map[string]accountpolicy.Snapshot{}}
	now := time.Now().UTC()
	codexModels := []*registry.ModelInfo{{ID: "gpt-6.3-astra", Object: "model", OwnedBy: "openai", Type: "openai", ContextLength: 400000, MaxCompletionTokens: 128000, Thinking: &registry.ThinkingSupport{Levels: []string{"low", "medium", "high", "xhigh"}}}}
	claudeModels := []*registry.ModelInfo{{ID: "claude-opus-5-6", Object: "model", OwnedBy: "anthropic", Type: "claude", ContextLength: 1000000, MaxCompletionTokens: 128000, Thinking: &registry.ThinkingSupport{Levels: []string{"low", "medium", "high"}, DynamicAllowed: true}}}
	for i := range 4 {
		id := fmt.Sprintf("codex-%d", i)
		policyTestAuth(tb, manager, id, "account-"+id)
		registry.GetGlobalRegistry().RegisterClient(id, "codex", codexModels)
		tb.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
		snapshot := accountpolicy.Snapshot{Status: "healthy", Eligible: true, ObservedAt: now, InventoryObservedAt: now, InventoryComplete: true}
		for _, scope := range []string{"ordinary", "spark", "review"} {
			for _, seconds := range []int64{18000, 604800} {
				snapshot.Buckets = append(snapshot.Buckets, accountpolicy.Bucket{Scope: scope, DurationSeconds: seconds, UsedPercent: 20, ObservedAt: now, ResetAt: now.Add(time.Duration(seconds) * time.Second)})
			}
		}
		fixture.snapshots[id] = snapshot
	}
	for i := range 3 {
		id := fmt.Sprintf("claude-%d", i)
		auth := &coreauth.Auth{ID: id, Provider: "claude", Label: id, Status: coreauth.StatusActive, Attributes: map[string]string{"api_key": "sk-ant-oat-bench", "auth_kind": "oauth"}, Metadata: map[string]any{"account_uuid": fmt.Sprintf("aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa%d", i)}}
		if _, err := manager.Register(context.Background(), auth); err != nil {
			tb.Fatal(err)
		}
		registry.GetGlobalRegistry().RegisterClient(id, "claude", claudeModels)
		tb.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
	}
	cfg := &config.Config{AccountPolicy: accountpolicy.DefaultSettings()}
	cfg.RequestLog = logDir != ""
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
		drained := usageDrain(make(chan struct{}))
		coreusage.RegisterNamedPlugin("bench-drain", drained)
		coreusage.PublishRecord(context.Background(), coreusage.Record{Provider: "bench-drain"})
		<-drained
		coreusage.RegisterNamedPlugin("bench-drain", usageDrain(nil))
		cancel()
		service.stopAccountPolicy()
	})
	// Production always runs with the plugin host installed as translator hooks.
	sdktranslator.SetPluginHooks(pluginhost.New())
	tb.Cleanup(func() { sdktranslator.SetPluginHooks(nil) })
	manager.SetRoundTripperProvider(transport)
	manager.RegisterExecutor(executor.NewCodexExecutor(cfg))
	manager.RegisterExecutor(executor.NewClaudeExecutor(cfg))

	base := handlers.NewBaseAPIHandlers(&cfg.SDKConfig, manager)
	engine := gin.New()
	if logDir != "" {
		engine.Use(middleware.RequestLoggingMiddleware(logging.NewFileRequestLogger(true, logDir, "", 0)))
	}
	authenticate := func(c *gin.Context) {
		c.Set("userApiKey", "bench-client")
		middleware.CaptureAuthenticatedRequestBody(c)
	}
	engine.POST("/v1/responses", authenticate, openaihandler.NewOpenAIResponsesAPIHandler(base).Responses)
	engine.POST("/v1/messages", authenticate, claudehandler.NewClaudeCodeAPIHandler(base).ClaudeMessages)
	router := &pathRouter{engine: engine, path: path}
	for i := range sessions {
		id := fmt.Sprintf("bbbbbbbb-bbbb-4bbb-8bbb-%012d", i)
		router.ids = append(router.ids, id)
		if path == "/v1/messages" {
			router.bodies = append(router.bodies, benchAgentBody(tb, size, id))
		} else {
			router.bodies = append(router.bodies, codexAgentBody(size, id))
		}
	}
	return router
}

func (r *pathRouter) request(i int) *http.Request {
	i %= len(r.ids)
	request := httptest.NewRequest(http.MethodPost, r.path, bytes.NewReader(r.bodies[i]))
	request.Header = http.Header{"Content-Type": {"application/json"}, "Accept": {"text/event-stream"}}
	if r.path == "/v1/messages" {
		request.Header.Set("User-Agent", "generated-agent/1.0")
		request.Header.Set("X-Claude-Code-Session-Id", r.ids[i])
		request.Header.Set("Anthropic-Version", "2023-06-01")
	} else {
		request.Header.Set("User-Agent", "codex-tui/0.154.0 (Mac OS 26.5.2; arm64) iTerm.app/3.6.11 (codex-tui; 0.154.0)")
		request.Header.Set("Originator", "codex-tui")
		request.Header.Set("Session-Id", r.ids[i])
		request.Header.Set("Thread-Id", r.ids[i])
	}
	return request
}

func (r *pathRouter) send(tb testing.TB, i int) {
	writer := &discardWriter{header: http.Header{}}
	r.engine.ServeHTTP(writer, r.request(i))
	if (writer.status != 0 && writer.status != http.StatusOK) || writer.bytes < 1000 {
		tb.Errorf("status %d, %d bytes", writer.status, writer.bytes)
	}
}

// openConversations sends a first turn per Codex session, so that later turns
// with encrypted reasoning have a known owner, as in production.
func (r *pathRouter) openConversations(tb testing.TB) *pathRouter {
	if r.path == "/v1/responses" {
		first := &pathRouter{engine: r.engine, path: r.path, ids: r.ids}
		for i, id := range r.ids {
			first.bodies = append(first.bodies, codexAgentBody(0, id))
			first.send(tb, i)
		}
	}
	return r
}

func BenchmarkCodexRequestPath(b *testing.B) {
	for _, logged := range []bool{false, true} {
		for _, size := range []int{4 << 10, 600 << 10} {
			for _, events := range []int{4, 300} {
				b.Run(fmt.Sprintf("log=%t/%dKiB/%devents", logged, size>>10, events), func(b *testing.B) {
					logDir := ""
					if logged {
						logDir = b.TempDir()
					}
					router := newPathRouter(b, "/v1/responses", 4, size, benchTransport{stream: codexSSE(events)}, logDir).openConversations(b)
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
}

// firstWrite reports when a client has received its first bytes.
type firstWrite struct {
	discardWriter
	once sync.Once
	seen *sync.WaitGroup
}

func (w *firstWrite) Write(p []byte) (int, error) {
	defer w.once.Do(w.seen.Done)
	return w.discardWriter.Write(p)
}

// TestOpenStreamMemory reports the memory held per open stream while the
// upstream is still answering. STREAM_MEMORY_PROFILE=<dir> keeps heap profiles.
func TestOpenStreamMemory(t *testing.T) {
	if os.Getenv("STREAM_MEMORY") == "" {
		t.Skip("STREAM_MEMORY not set")
	}
	const streams, size = 30, 600 << 10
	for _, path := range []string{"/v1/responses", "/v1/messages"} {
		for _, logged := range []bool{false, true} {
			name := fmt.Sprintf("%s_log=%t", strings.Trim(strings.ReplaceAll(path, "/", "_"), "_"), logged)
			t.Run(name, func(t *testing.T) {
				answer := codexSSE(4)
				if path == "/v1/messages" {
					answer = benchSSE(4)
				}
				cut := strings.Index(answer, "generated")
				cut += strings.Index(answer[cut:], "\n\n") + 2
				release := make(chan struct{})
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					received, _ := io.Copy(io.Discard, r.Body)
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = io.WriteString(w, answer[:cut])
					w.(http.Flusher).Flush()
					if received > size/2 {
						<-release
					}
					_, _ = io.WriteString(w, answer[cut:])
				}))
				defer server.Close()
				target, _ := url.Parse(server.URL)
				logDir := ""
				if logged {
					logDir = t.TempDir()
				}
				base := &http.Transport{MaxIdleConnsPerHost: streams}
				defer base.CloseIdleConnections()
				router := newPathRouter(t, path, streams, size, loopbackTransport{base: base, target: target}, logDir).openConversations(t)
				heap := func() int64 {
					var stats runtime.MemStats
					for range 4 {
						runtime.GC()
						time.Sleep(20 * time.Millisecond)
					}
					runtime.ReadMemStats(&stats)
					return int64(stats.HeapAlloc)
				}
				before := heap()
				var seen, done sync.WaitGroup
				seen.Add(streams)
				writers := make([]*firstWrite, streams)
				for i := range streams {
					writers[i] = &firstWrite{discardWriter: discardWriter{header: http.Header{}}, seen: &seen}
					done.Add(1)
					go func() {
						defer done.Done()
						router.engine.ServeHTTP(writers[i], router.request(i))
					}()
				}
				seen.Wait()
				held := heap() - before
				if dir := os.Getenv("STREAM_MEMORY_PROFILE"); dir != "" {
					file, err := os.Create(dir + "/" + name + ".heap")
					if err != nil {
						t.Fatal(err)
					}
					if err = pprof.Lookup("heap").WriteTo(file, 0); err != nil {
						t.Fatal(err)
					}
					_ = file.Close()
				}
				close(release)
				done.Wait()
				for _, writer := range writers {
					if writer.status != 0 && writer.status != http.StatusOK {
						t.Errorf("status %d", writer.status)
					}
				}
				t.Logf("held per open stream: %d KiB, %.2f bodies", held/streams>>10, float64(held)/float64(streams*len(router.bodies[0])))
			})
		}
	}
}
