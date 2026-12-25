package executor

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// goldenCodexBodies returns named request bodies, per source format, that
// reach the branches of the Codex request path: tools, reasoning, images,
// search history, item IDs, configuration updates, key order, escapes,
// duplicate keys and malformed input.
func goldenCodexBodies(tb testing.TB) map[sdktranslator.Format]map[string]string {
	const (
		msg    = `{"type":"message","role":"user","content":[{"type":"input_text","text":"Hello <b> & \u003cok\u003e \u0041 é"}]}`
		dev    = `{"type":"message","role":"developer","content":[{"type":"input_text","text":"rules"}]}`
		sys    = `{"type":"message","role":"system","content":"be brief"}`
		reason = `{"type":"reasoning","id":"rs_1","summary":[{"type":"summary_text","text":"hm"}],"encrypted_content":"gAAAAABoVGVzdGluZw=="}`
		bare   = `{"type":"reasoning","id":"rs_2","summary":[],"content":null,"encrypted_content":null}`
		call   = `{"type":"function_call","id":"fc_1","call_id":"call_1","name":"shell","arguments":"{\"cmd\":\"ls\"}","status":"completed"}`
		output = `{"type":"function_call_output","call_id":"call_1","output":"a\nb"}`
		orphan = `{"type":"function_call_output","call_id":"call_none","output":"lost"}`
		custom = `{"type":"custom_tool_call","id":"ctc_1","call_id":"call_2","name":"apply_patch","input":"*** Begin"},{"type":"custom_tool_call_output","call_id":"call_2","output":"ok"}`
		search = `{"type":"web_search_call","id":"ws_1","status":"completed","action":{"type":"search","query":"x"}}`
		answer = `{"type":"message","role":"assistant","id":"msg_1","phase":"final","content":[{"type":"output_text","text":"done"}]}`
		update = `{"type":"configuration_update","reasoning":{"effort":"high"}}`
		image  = `{"type":"message","role":"user","content":[{"type":"input_image","image_url":"data:image/png;base64,aGVsbG8="},{"type":"input_text","text":"see"}]}`
		fn     = `{"type":"function","name":"shell","description":"run","strict":false,"parameters":{"type":"object","properties":{"cmd":{"type":"string"}}}}`
		tools  = `"tools":[` + fn + `,{"type":"custom","name":"apply_patch","description":"p","format":{"type":"grammar","syntax":"lark","definition":"x"}}]`
		client = `"client_metadata":{"x-codex-installation-id":"00000000-0000-4000-8000-000000000001"}`
	)
	responses := map[string]string{}
	add := func(name string, parts ...string) { responses[name] = "{" + strings.Join(parts, ",") + "}" }
	in := func(items ...string) string { return `"input":[` + strings.Join(items, ",") + `]` }
	model := func(name string) string { return `"model":"` + name + `"` }
	for _, name := range []string{"gpt-6.3-astra", "gpt-6.2", "gpt-5.5-codex", "gpt-5.3-codex-spark", "unknown-model"} {
		add("agent/"+name, model(name), `"instructions":"You are Codex."`, in(dev, msg, reason, call, output, custom, answer, msg), tools, `"tool_choice":"auto"`, `"parallel_tool_calls":true`, `"reasoning":{"effort":"high","summary":"auto"}`, `"store":false`, `"stream":true`, `"include":["reasoning.encrypted_content"]`, `"prompt_cache_key":"01990000-0000-7000-8000-000000000001"`, client)
		add("plain/"+name, model(name), in(msg))
		add("text/"+name, model(name), `"input":"just text"`)
	}
	const m = "gpt-6.3-astra"
	add("system-role", model(m), in(sys, msg))
	add("reasoning-bare", model(m), in(msg, bare, answer, msg), tools)
	add("reasoning-only", model(m), in(reason), `"reasoning":{"effort":"none"}`)
	add("orphan", model(m), in(msg, orphan, msg), tools)
	add("search-no-tool", model(m), in(msg, search, answer, msg))
	add("search-with-tools", model(m), in(msg, search, msg), tools)
	add("search-declared", model(m), in(msg, search, msg), `"tools":[{"type":"web_search_preview"}]`)
	add("search-in-text", model(m), in(strings.Replace(msg, "Hello", "web_search_call", 1)))
	add("update", model(m), in(msg, update, answer, msg), `"reasoning":{"effort":"low"}`)
	add("update-two", model(m), in(update, msg, strings.Replace(update, "high", "low", 1), msg))
	add("images", model(m), in(image, msg, image), tools)
	add("image-tool", model(m), in(msg), `"tools":[{"type":"image_generation","model":"gpt-image-3","output_format":"webp"}]`)
	add("limits", model(m), in(msg), `"max_output_tokens":10`, `"max_completion_tokens":11`, `"temperature":0.2`, `"top_p":0.3`, `"truncation":"auto"`, `"user":"u"`, `"context_management":[{"type":"compaction"}]`, `"safety_identifier":"s"`, `"prompt_cache_retention":"24h"`)
	add("deleted", model(m), `"previous_response_id":"resp_1"`, `"generate":false`, in(msg), `"stream_options":{"include_usage":true,"reasoning_summary_delivery":"sequential_cutoff"}`)
	add("tier", model(m), in(msg), `"service_tier":"priority"`)
	add("tier-fast", model(m), in(msg), `"service_tier":"fast"`)
	add("tier-odd", model(m), in(msg), `"service_tier":7`)
	add("null-instructions", model(m), `"instructions":null`, in(msg))
	add("parallel-no-tools", model(m), in(msg), `"parallel_tool_calls":true`)
	add("long-id", model(m), in(strings.Replace(answer, "msg_1", "msg_"+strings.Repeat("x", 90), 1), strings.Replace(call, "fc_1", "bad id/1", 1), output, msg))
	add("long-call-id", model(m), in(strings.Replace(call, "call_1", "call_"+strings.Repeat("y", 90), 1), strings.Replace(output, "call_1", "call_"+strings.Repeat("y", 90), 1), msg))
	add("tool-schemas", model(m), in(msg), `"tools":[{"type":"function","name":"a","parameters":{"type":"object"}},{"type":"function","name":"b","parameters":null},{"type":"function","name":"c","parameters":{"type":"object","properties":{"x":{"type":["string","null"],"enum":[]}},"required":null}},{"type":"namespace","name":"n","tools":[`+fn+`]}]`)
	add("text-format", model(m), in(msg), `"text":{"verbosity":"low","format":{"type":"json_schema","name":"t","schema":{"type":"object"}}}`)
	add("duplicate-keys", model("other"), model(m), in(sys), in(msg), `"stream":false`, `"stream":true`)
	add("escaped-keys", model(m), `"\u0069nput":[`+msg+`]`, `"instr\u0075ctions":"x"`)
	add("input-null", model(m), `"input":null`)
	add("input-empty", model(m), `"input":[]`)
	add("input-missing", model(m))
	add("input-object", model(m), `"input":{"type":"message"}`)
	add("odd-items", model(m), in(`"text"`, `null`, `7`, `{}`, `{"type":"future_item","id":"x"}`, msg))
	add("compaction", model(m), in(`{"type":"compaction","encrypted_content":"abc"}`, msg))
	responses["malformed-tail"] = strings.TrimSuffix(responses["agent/"+m], "}")
	responses["malformed-middle"] = strings.Replace(responses["agent/"+m], `"instructions":`, `"instructions"`, 1)
	responses["trailing-space"] = " \n" + responses["agent/"+m] + "\n "
	var pretty bytes.Buffer
	if err := json.Indent(&pretty, []byte(responses["agent/"+m]), "", "  "); err != nil {
		tb.Fatal(err)
	}
	responses["pretty"] = pretty.String()
	items := []string{dev, msg}
	for i := range 300 {
		id := fmt.Sprintf("call_l%d", i)
		items = append(items, strings.Replace(reason, "rs_1", fmt.Sprintf("rs_l%d", i), 1), strings.Replace(call, "call_1", id, 1), strings.Replace(strings.Replace(output, "call_1", id, 1), `a\nb`, strings.Repeat(`line \"x\" é\n`, 40), 1))
	}
	add("long", model(m), `"instructions":"You are Codex."`, in(append(items, msg)...), tools, `"stream":true`)

	chatTools := `"tools":[{"type":"function","function":{"name":"shell","description":"run","parameters":{"type":"object","properties":{"cmd":{"type":"string"}}}}}]`
	chatTurn := `[{"role":"system","content":"s"},{"role":"user","content":[{"type":"text","text":"hi \u0041"},{"type":"image_url","image_url":{"url":"data:image/png;base64,aGVsbG8="}}]},{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"shell","arguments":"{}"}}]},{"role":"tool","tool_call_id":"call_1","content":"r"},{"role":"user","content":"go"}]`
	claudeTools := `"tools":[{"name":"Bash","description":"run","input_schema":{"type":"object","properties":{"command":{"type":"string"}}}},{"type":"web_search_20250305","name":"web_search"}]`
	claudeTurn := `[{"role":"user","content":"hi"},{"role":"assistant","content":[{"type":"thinking","thinking":"hm","signature":"gAAAAABoVGVzdGluZw=="},{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"ls"}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":[{"type":"text","text":"a"}]},{"type":"text","text":"go"}]}]`
	return map[sdktranslator.Format]map[string]string{
		sdktranslator.FormatOpenAIResponse: responses,
		sdktranslator.FormatOpenAI: {
			"agent":     `{"model":"gpt-6.3-astra","messages":` + chatTurn + `,` + chatTools + `,"reasoning_effort":"high","stream":true,"max_tokens":9,"temperature":1}`,
			"plain":     `{"model":"gpt-6.2","messages":[{"role":"user","content":"x"}]}`,
			"schema":    `{"model":"gpt-6.3-astra","messages":[{"role":"user","content":"x"}],"response_format":{"type":"json_schema","json_schema":{"name":"t","schema":{"type":"object"}}},"tool_choice":"none",` + chatTools + `}`,
			"empty":     `{"model":"gpt-6.3-astra","messages":[]}`,
			"malformed": `{"model":"gpt-6.3-astra","messages":[`,
		},
		sdktranslator.FormatClaude: {
			"agent":     `{"model":"gpt-6.3-astra","system":[{"type":"text","text":"s"}],"messages":` + claudeTurn + `,` + claudeTools + `,"thinking":{"type":"enabled","budget_tokens":4096},"max_tokens":9000,"stream":true}`,
			"plain":     `{"model":"gpt-6.2","messages":[{"role":"user","content":"x"}],"max_tokens":5}`,
			"choice":    `{"model":"gpt-6.3-astra","messages":[{"role":"user","content":"x"}],"tool_choice":{"type":"tool","name":"Bash"},` + claudeTools + `}`,
			"empty":     `{"model":"gpt-6.3-astra","messages":[]}`,
			"malformed": `{"model":"gpt-6.3-astra","messages":[`,
		},
	}
}

// TestCodexUpstreamGolden records every upstream request (URL, headers, body)
// and every chunk returned to the client for the generated bodies. Run it with
// CODEX_GOLDEN_OUT=<file> on two revisions and compare the files; without the
// variable it is skipped.
func TestCodexUpstreamGolden(t *testing.T) {
	path := os.Getenv("CODEX_GOLDEN_OUT")
	if path == "" {
		t.Skip("CODEX_GOLDEN_OUT not set")
	}
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	defer uuid.SetRand(nil)

	auths := map[string]*cliproxyauth.Auth{
		"oauth": {ID: "golden-oauth", Provider: "codex", Metadata: map[string]any{"access_token": "at-golden", "account_id": "acct-golden", "email": "golden@example.invalid"}},
		"key":   {ID: "golden-key", Provider: "codex", Attributes: map[string]string{"api_key": "sk-golden", "base_url": "https://gateway.invalid/v1"}},
	}
	headerSets := map[string]http.Header{
		"codex":   {"User-Agent": {"codex-tui/0.154.0 (Linux; x86_64)"}, "Originator": {"codex-tui"}, "Session-Id": {"01990000-0000-7000-8000-000000000001"}, "Thread-Id": {"01990000-0000-7000-8000-000000000002"}, "X-Codex-Turn-Metadata": {`{"turn_id":"1"}`}},
		"lite":    {"User-Agent": {"codex-tui/0.154.0 (Linux; x86_64)"}, "Originator": {"codex-tui"}, "X-Openai-Internal-Codex-Responses-Lite": {"true"}},
		"generic": {"User-Agent": {"generated-agent/1.0"}},
	}
	rule := []config.PayloadModelRule{{Name: "gpt-*"}}
	configs := map[string]*config.Config{
		"plain":   {},
		"noimage": {SDKConfig: config.SDKConfig{DisableImageGeneration: config.DisableImageGenerationAll}},
		"default": {Payload: config.PayloadConfig{
			// One parameter per rule: a rule with several applies them in map order.
			Default: []config.PayloadRule{
				{Models: rule, Params: map[string]any{"service_tier": "priority"}},
				{Models: rule, Params: map[string]any{"reasoning.effort": "medium"}},
				{Models: rule, Params: map[string]any{"instructions": "from rule"}},
			},
			DefaultRaw: []config.PayloadRule{{Models: rule, Params: map[string]any{"text": `{"verbosity":"high"}`}}},
		}},
		"rules": {Payload: config.PayloadConfig{
			Override: []config.PayloadRule{
				{Models: rule, Params: map[string]any{"reasoning.effort": "low"}},
				{Models: rule, Params: map[string]any{"store": true}},
			},
			Filter: []config.PayloadFilterRule{{Models: rule, Params: []string{"parallel_tool_calls", "input.0"}}},
		}},
	}
	configs["buffered"] = &config.Config{}
	configs["buffered"].Codex.StreamBootstrapBuffering = true

	const (
		created   = "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_1\",\"status\":\"in_progress\",\"model\":\"gpt\",\"output\":[]}}\n\n"
		delta     = "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"item_id\":\"msg_1\",\"output_index\":0,\"content_index\":0,\"delta\":\"hi \\u0041\"}\n\n"
		callDone  = "event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"output_index\":1,\"item\":{\"type\":\"function_call\",\"id\":\"fc_9\",\"call_id\":\"call_9\",\"name\":\"Bash\",\"arguments\":\"{}\"}}\n\n"
		completed = "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"status\":\"completed\",\"model\":\"gpt\",\"output\":[],\"usage\":{\"input_tokens\":10,\"output_tokens\":2,\"total_tokens\":12},\"tool_usage\":{\"image_gen\":{\"input_tokens\":1,\"output_tokens\":2}}}}\n\n"
		failed    = "event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"id\":\"resp_1\",\"status\":\"failed\",\"error\":{\"code\":\"server_is_overloaded\",\"message\":\"busy\"}}}\n\n"
	)
	answers := map[string]string{"ok": created + ": keep\n\n" + delta + callDone + completed, "failed": created + failed, "cut": created + delta}

	// The chat completions translator stamps its answer with the current time.
	createdAt := regexp.MustCompile(`(\\"created\\":)\d+`)

	formats := goldenCodexBodies(t)
	for _, format := range []sdktranslator.Format{sdktranslator.FormatOpenAIResponse, sdktranslator.FormatOpenAI, sdktranslator.FormatClaude} {
		names := make([]string, 0, len(formats[format]))
		for name := range formats[format] {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			body := []byte(formats[format][name])
			var probe struct {
				Model string `json:"model"`
			}
			_ = json.Unmarshal(body, &probe)
			if probe.Model == "" {
				probe.Model = "gpt-6.3-astra"
			}
			for _, headerName := range []string{"codex", "lite", "generic"} {
				for _, authName := range []string{"oauth", "key"} {
					for _, configName := range []string{"plain", "noimage", "default", "rules", "buffered"} {
						for _, call := range []string{"stream", "stream-changed", "stream-suffix", "stream-failed", "stream-cut", "execute", "compact", "count"} {
							if headerName == "lite" && configName != "plain" {
								continue
							}
							if call != "stream" && call != "stream-changed" && (headerName != "codex" || authName != "oauth") {
								continue
							}
							uuid.SetRand(rand.New(rand.NewSource(1)))
							var record strings.Builder
							upstream := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
								sent, errRead := io.ReadAll(r.Body)
								if errRead != nil {
									return nil, errRead
								}
								_ = r.Body.Close()
								keys := make([]string, 0, len(r.Header))
								for key := range r.Header {
									keys = append(keys, key)
								}
								sort.Strings(keys)
								fmt.Fprintf(&record, "%s %s %d\n", r.Method, r.URL, r.ContentLength)
								for _, key := range keys {
									fmt.Fprintf(&record, "%s: %q\n", key, r.Header[key])
								}
								fmt.Fprintf(&record, "%s\n", sent)
								answer, kind := answers["ok"], "text/event-stream"
								if kind2, found := strings.CutPrefix(call, "stream-"); found && answers[kind2] != "" {
									answer = answers[kind2]
								}
								if call == "compact" {
									answer, kind = `{"id":"resp_1","object":"response.compaction","output":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`, "application/json"
								}
								return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {kind}}, Body: io.NopCloser(strings.NewReader(answer)), Request: r}, nil
							})
							ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(upstream)) //nolint:staticcheck // the executor reads this key
							original := bytes.Clone(body)
							req := cliproxyexecutor.Request{Model: probe.Model, Payload: bytes.Clone(body)}
							if call == "stream-suffix" {
								req.Model += "(low)"
							}
							if call == "stream-changed" {
								original = bytes.Replace(original, []byte(`"model"`), []byte(`"service_tier":"flex","model"`), 1)
							}
							wantOriginal := bytes.Clone(original)
							opts := cliproxyexecutor.Options{Stream: strings.HasPrefix(call, "stream"), SourceFormat: format, OriginalRequest: original, Headers: headerSets[headerName].Clone(), Metadata: map[string]any{}}
							if call == "compact" {
								opts.Alt = "responses/compact"
							}
							executor := NewCodexExecutor(configs[configName])
							auth := auths[authName].Clone()
							var response cliproxyexecutor.Response
							var errCall error
							switch {
							case opts.Stream:
								var result *cliproxyexecutor.StreamResult
								if result, errCall = executor.ExecuteStream(ctx, auth, req, opts); errCall == nil {
									for chunk := range result.Chunks {
										fmt.Fprintf(&record, "chunk %q incomplete=%t err=%v\n", chunk.Payload, chunk.Incomplete, chunk.Err)
									}
								}
							case call == "count":
								response, errCall = executor.CountTokens(ctx, auth, req, opts)
							default:
								response, errCall = executor.Execute(ctx, auth, req, opts)
							}
							if !bytes.Equal(req.Payload, body) || !bytes.Equal(opts.OriginalRequest, wantOriginal) {
								fmt.Fprintf(&record, "INPUT CHANGED\n")
							}
							fmt.Fprintf(&record, "response %q\nerror: %v\n", response.Payload, errCall)
							full := createdAt.ReplaceAllString(record.String(), `${1}0`)
							if len(full) > 60000 {
								full = fmt.Sprintf("sha256 %x\n", sha256.Sum256([]byte(full)))
							}
							fmt.Fprintf(file, "### %s %s %s %s %s %s\n%s", format, name, headerName, authName, configName, call, full)
						}
					}
				}
			}
		}
	}
}
