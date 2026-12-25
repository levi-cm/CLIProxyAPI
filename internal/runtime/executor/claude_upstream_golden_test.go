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
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/google/uuid"
	claudeauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/claude"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	"github.com/tidwall/gjson"
)

// goldenClaudeBodies returns named request bodies that reach the branches of
// the Claude request path: thinking, cache markers, tools, helpers, key order,
// escapes, whitespace, duplicate keys and malformed input.
func goldenClaudeBodies(tb testing.TB) map[string]string {
	const (
		user     = `[{"role":"user","content":"Hello <b> & \u003cok\u003e \u0041"}]`
		dialog   = `[{"role":"user","content":[{"type":"text","text":"Fix \"it\" \\u0041 é"}]},{"role":"assistant","content":[{"type":"thinking","thinking":"hm","signature":"sig=="},{"type":"text","text":"ok"},{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"ls"}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":[{"type":"text","text":"a\nb"},{"type":"tool_reference","tool_name":"Bash"}]}]}]`
		cached   = `[{"role":"user","content":[{"type":"text","text":"one","cache_control":{"type":"ephemeral"}},{"type":"text","text":"two","cache_control":{"type":"ephemeral","ttl":"5m"}}]},{"role":"assistant","content":"yes"},{"role":"user","content":[{"type":"text","text":"three","cache_control":{"type":"ephemeral","ttl":"1h"}},{"type":"text","text":"four","cache_control":{"type":"ephemeral"}}]}]`
		midSys   = `[{"role":"user","content":"a"},{"role":"system","content":[{"type":"text","text":"mid system"}]},{"role":"user","content":"b","clear_at":"x","output_config":{"timing":true}}]`
		toolAdd  = `[{"role":"user","content":[{"type":"tool_addition","tool":{"definition":{"name":"late","input_schema":{"type":"object"}}}},{"type":"text","text":"x"}]}]`
		badIDs   = `[{"role":"user","content":"a"},{"role":"assistant","content":[{"type":"tool_use","id":"call:1/2","name":"mcp__srv__do","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"call:1/2","content":"r"}]}]`
		redacted = `[{"role":"user","content":"a"},{"role":"assistant","content":[{"type":"redacted_thinking","data":"abc"},{"type":"text","text":"t"}]},{"role":"user","content":"b"}]`
		system   = `[{"type":"text","text":"You are Claude Code, Anthropic's official CLI for Claude."},{"type":"text","text":"Rules.","cache_control":{"type":"ephemeral"}}]`
		billing  = `[{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1.358.abc; cc_entrypoint=cli; cch=12345; cc_prev_req=req_011abc; cc_prompt_id=11111111-1111-4111-8111-111111111111;"},{"type":"text","text":"Rules."}]`
		tools    = `[{"name":"Bash","description":"run","input_schema":{"type":"object","properties":{"command":{"type":"string"}}}},{"name":"custom_tool","description":"c","input_schema":{"type":"object"},"cache_control":{"type":"ephemeral"}},{"name":"mcp__srv__do","input_schema":{"type":"object"}}]`
		server   = `[{"type":"web_search_20250305","name":"web_search","allowed_domains":[]},{"type":"advisor_20260301","name":"advisor"},{"type":"tool_search_tool_regex_20251119","name":"tool_search_tool_regex"},{"name":"late","defer_loading":true,"input_schema":{"type":"object"}}]`
		meta     = `{"user_id":"{\"device_id\":\"0000000000000000000000000000000000000000000000000000000000000007\",\"account_uuid\":\"\",\"session_id\":\"bbbbbbbb-bbbb-4bbb-8bbb-000000000001\"}"}`
		subMeta  = `{"user_id":"{\"device_id\":\"0000000000000000000000000000000000000000000000000000000000000007\",\"account_uuid\":\"\",\"session_id\":\"bbbbbbbb-bbbb-4bbb-8bbb-000000000001\",\"parent_session_id\":\"cccccccc-bbbb-4bbb-8bbb-000000000001\"}"}`
		title    = `{"format":{"type":"json_schema","schema":{"type":"object","properties":{"title":{"type":"string"}}}}}`
	)
	out := map[string]string{}
	add := func(name, model string, parts ...string) {
		fields := []string{`"model":` + fmt.Sprintf("%q", model)}
		out[name] = "{" + strings.Join(append(fields, parts...), ",") + "}"
	}
	m := func(v string) string { return `"messages":` + v }
	models := []string{"claude-opus-5-6", "claude-opus-5-5", "claude-sonnet-5-5", "claude-haiku-5-5", "claude-haiku-4-5-20251001", "claude-opus-4-8", "claude-fable-5-1", "claude-sonnet-5", "unknown-model"}
	for _, model := range models {
		add("agent/"+model, model, m(dialog), `"system":`+system, `"tools":`+tools, `"metadata":`+meta, `"max_tokens":64000`, `"thinking":{"type":"adaptive"}`, `"context_management":{"edits":[{"type":"clear_thinking_20251015","keep":"all"}]}`, `"output_config":{"effort":"high"}`, `"stream":true`)
		add("plain/"+model, model, m(user), `"max_tokens":100`)
		add("mid/"+model, model, m(midSys), `"max_tokens":100`, `"system":"text system"`)
		add("redacted/"+model, model, m(redacted), `"max_tokens":100`, `"tools":`+tools)
	}
	const o = "claude-opus-5-6"
	for name, thinking := range map[string]string{
		"enabled": `{"type":"enabled","budget_tokens":2048}`, "enabled-nobudget": `{"type":"enabled"}`, "zero": `{"type":"enabled","budget_tokens":0}`,
		"disabled": `{"type":"disabled"}`, "display": `{"type":"adaptive","display":"summarized"}`, "omitted": `{"type":"adaptive","display":"omitted"}`, "updates": `{"type":"adaptive","display":"updates"}`,
		"binding": `{"type":"adaptive","block_binding":{"prefix_mismatch_behavior":"error"}}`, "null": `null`, "string": `"adaptive"`,
	} {
		add("thinking-"+name, o, m(dialog), `"thinking":`+thinking, `"max_tokens":9000`, `"temperature":0.4`, `"top_p":0.5`, `"top_k":3`, `"tools":`+tools)
		add("thinking-first-"+name, "claude-sonnet-5-5", `"thinking":`+thinking, `"max_tokens":9000`, m(dialog))
	}
	for name, effort := range map[string]string{"none": `"none"`, "low": `"low"`, "max": `"max"`, "auto": `"auto"`, "blank": `" "`, "number": `3`} {
		add("effort-"+name, o, m(user), `"output_config":{"effort":`+effort+`}`, `"max_tokens":9000`)
	}
	add("no-max-tokens", o, m(user))
	add("sampling", o, m(user), `"temperature":1`, `"top_p":0.99`, `"top_k":4`, `"max_tokens":5`)
	add("cached", o, m(cached), `"system":`+system, `"tools":`+tools, `"max_tokens":5`)
	add("cached-explicit", o, m(cached), `"prompt_cache_options":{"mode":"explicit"}`, `"max_tokens":5`)
	add("cached-options", o, m(cached), `"prompt_cache_options":{"mode":"auto"}`, `"max_tokens":5`)
	add("evict", o, m(`[{"role":"user","content":[{"type":"text","text":"x","cache_control":{"type":"ephemeral","evict_on_complete":true,"scope":"global"}}]}]`), `"max_tokens":5`)
	add("billing", o, m(dialog), `"system":`+billing, `"tools":`+tools, `"metadata":`+meta, `"max_tokens":5`)
	add("subagent", o, m(dialog), `"system":`+system, `"metadata":`+subMeta, `"max_tokens":5`)
	add("subagent-1h", o, m(cached), `"metadata":`+subMeta, `"max_tokens":5`)
	add("choice-any", o, m(user), `"tools":`+tools, `"tool_choice":{"type":"any"}`, `"thinking":{"type":"adaptive"}`, `"output_config":{"effort":"low"}`, `"max_tokens":5`)
	add("choice-tool", o, m(user), `"tools":`+tools, `"tool_choice":{"type":"tool","name":"custom_tool"}`, `"output_config":{"effort":"low","x":1}`, `"max_tokens":5`)
	add("server-tools", o, m(user), `"tools":`+server, `"max_tokens":5`)
	add("tool-addition", o, m(toolAdd), `"max_tokens":5`)
	add("bad-ids", o, m(badIDs), `"tools":`+tools, `"max_tokens":5`)
	add("probe-quota", o, `"max_tokens":1`, m(`[{"role":"user","content":"quota"}]`), `"metadata":`+meta)
	add("probe-block", "claude-haiku-4-5-20251001", `"max_tokens":1`, m(`[{"role":"user","content":[{"type":"text","text":"Hi","cache_control":{"type":"ephemeral"}}]}]`))
	add("probe-two", o, `"max_tokens":1`, m(dialog))
	add("probe-empty", o, `"max_tokens":1`, m(`[]`))
	add("title-schema", "claude-haiku-4-5-20251001", m(`[{"role":"user","content":[{"type":"text","text":"<session>x</session>"}]}]`), `"output_config":`+title, `"max_tokens":50`)
	add("title-schema-ordinary", o, m(user), `"output_config":`+title, `"max_tokens":50`)
	add("title-system", o, m(user), `"system":[{"type":"text","text":"Return a short title for it"}]`, `"max_tokens":50`)
	add("title-system-string", o, m(user), `"system":"You are naming a coding session"`, `"max_tokens":50`)
	add("title-mid-system", o, m(`[{"role":"system","content":"Write the title in the predominant language"},{"role":"user","content":"x"}]`), `"max_tokens":50`)
	add("title-mid-escaped", o, m(`[{"role":"system","content":[{"type":"text","text":"\u0052eturn a short title"}]},{"role":"user","content":"x"}]`), `"max_tokens":50`)
	add("title-user-quote", o, m(`[{"role":"user","content":"Return a short title"}]`), `"max_tokens":50`, `"output_config":{"effort":"low"}`)
	add("extras", o, m(user), `"betas":["x-beta-1"," effort-2025-11-24 "]`, `"speed":"fast"`, `"fallbacks":[{"model":"claude-opus-4-8"}]`, `"fallback_credit_token":"t"`, `"safeguards":{}`, `"thread":{"id":"t"}`, `"diagnostics":{"a":1}`, `"service_tier":"auto"`, `"max_tokens":5`)
	add("timing", "claude-mythos-5-1", m(midSys), `"output_config":{"timing":{}}`, `"max_tokens":5`)
	add("effort-first", o, `"output_config":{"effort":"medium"}`, `"thinking":{"type":"adaptive"}`, `"max_tokens":77`, `"tools":`+tools, `"system":`+system, m(dialog))
	add("duplicate-keys", o, `"max_tokens":7`, `"max_tokens":8`, `"system":"a"`, `"system":"b"`, m(user), m(dialog), `"thinking":{"type":"adaptive"}`, `"thinking":{"type":"disabled"}`)
	add("duplicate-metadata", o, m(user), `"metadata":{}`, `"metadata":`+meta, `"max_tokens":5`)
	add("nested-names", o, m(`[{"role":"user","content":[{"type":"text","text":"{\"thinking\":{\"type\":\"disabled\"},\"messages\":[]}"}],"thinking":{"type":"disabled"},"tools":[1],"max_tokens":1}]`), `"max_tokens":5`, `"thinking":{"type":"adaptive"}`)
	add("messages-object", o, m(`{"thinking":1}`), `"max_tokens":5`)
	add("messages-null", o, m(`null`), `"max_tokens":5`)
	add("messages-missing", o, `"max_tokens":5`)
	add("messages-empty", o, m(`[]`), `"max_tokens":5`, `"system":`+system)
	add("escaped-keys", o, `"mess\u0061ges":`+user, `"think\u0069ng":{"type":"adaptive"}`, `"max_tokens":5`)
	add("model-field", o, `"model":"claude-opus-4-8"`, m(user), `"max_tokens":5`)
	out["malformed-tail"] = strings.TrimSuffix(out["agent/"+o], "}")
	out["malformed-middle"] = strings.Replace(out["agent/"+o], `"system":`, `"system"`, 1)
	out["malformed-control"] = strings.Replace(out["plain/"+o], "Hello", "Hel\x01lo", 1)
	out["trailing-space"] = " \n" + out["agent/"+o] + "\n "
	var pretty bytes.Buffer
	if err := json.Indent(&pretty, []byte(out["agent/"+o]), "", "  "); err != nil {
		tb.Fatal(err)
	}
	out["pretty"] = pretty.String()
	out["long"] = string(claudeLongConversation(tb, 200<<10))
	out["long-meta"] = strings.TrimSuffix(string(claudeLongConversation(tb, 90<<10)), "}") + `,"metadata":` + meta + "}"
	return out
}

// TestClaudeUpstreamGolden records every upstream request (URL, headers, body)
// for the generated bodies. Run it with CLAUDE_GOLDEN_OUT=<file> on two
// revisions and compare the files; without the variable it is skipped.
func TestClaudeUpstreamGolden(t *testing.T) {
	path := os.Getenv("CLAUDE_GOLDEN_OUT")
	if path == "" {
		t.Skip("CLAUDE_GOLDEN_OUT not set")
	}
	bodies := goldenClaudeBodies(t)
	// Optional: more request bodies, one JSON document per file.
	if extra := os.Getenv("CLAUDE_GOLDEN_BODIES"); extra != "" {
		files, errGlob := filepath.Glob(filepath.Join(extra, "*.json"))
		if errGlob != nil {
			t.Fatal(errGlob)
		}
		for _, name := range files {
			data, errRead := os.ReadFile(name)
			if errRead != nil {
				t.Fatal(errRead)
			}
			bodies["file:"+filepath.Base(name)] = string(data)
		}
	}
	names := make([]string, 0, len(bodies))
	for name := range bodies {
		names = append(names, name)
	}
	sort.Strings(names)
	headerSets := map[string]http.Header{
		"cli":      {"User-Agent": {"claude-cli/2.1.358 (external, sdk-ts, agent-sdk/0.3.0)"}, "X-App": {"cli"}, "X-Claude-Code-Session-Id": {"bbbbbbbb-bbbb-4bbb-8bbb-000000000001"}, "Anthropic-Version": {"2023-06-01"}, "Anthropic-Beta": {"claude-code-20250219,interleaved-thinking-2025-05-14,context-management-2025-06-27,extended-cache-ttl-2025-04-11"}, "X-Stainless-Lang": {"js"}, "X-Stainless-Runtime": {"node"}, "X-Stainless-Package-Version": {"0.94.0"}},
		"subagent": {"User-Agent": {"claude-cli/2.1.358 (external, cli)"}, "X-App": {"cli"}, "X-Claude-Code-Session-Id": {"bbbbbbbb-bbbb-4bbb-8bbb-000000000001"}, "X-Claude-Code-Agent-Id": {"a1234567890abcdef"}},
		"generic":  {"User-Agent": {"generated-agent/1.0"}},
	}
	auths := map[string]*cliproxyauth.Auth{
		"oauth": {ID: "golden-oauth", Provider: "claude", Attributes: map[string]string{"api_key": "sk-ant-oat-golden", "auth_kind": "oauth"}, Metadata: map[string]any{"account_uuid": "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"}},
		"key":   {ID: "golden-key", Provider: "claude", Attributes: map[string]string{"api_key": "sk-ant-api-golden"}},
		"other": {ID: "golden-other", Provider: "claude", Attributes: map[string]string{"api_key": "sk-other", "base_url": "https://gateway.invalid"}},
	}
	configs := map[string]*config.Config{"default": {}}
	configs["rules"] = &config.Config{Payload: config.PayloadConfig{
		Override: []config.PayloadRule{{Models: []config.PayloadModelRule{{Name: "claude-*"}}, Params: map[string]any{"max_tokens": 4321}}},
		Filter:   []config.PayloadFilterRule{{Models: []config.PayloadModelRule{{Name: "claude-*"}}, Params: []string{"top_k"}}},
	}}
	// Fixed identities make two runs comparable.
	devices := make([]string, 5)
	for i := range devices {
		devices[i] = fmt.Sprintf("%064x", i+0xabc)
	}
	defer uuid.SetRand(nil)
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	const stream = "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"type\":\"message\",\"role\":\"assistant\",\"content\":[],\"model\":\"m\",\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
	for _, name := range names {
		body := []byte(bodies[name])
		for _, headerName := range []string{"cli", "subagent", "generic"} {
			for _, authName := range []string{"oauth", "key", "other"} {
				for _, configName := range []string{"default", "rules"} {
					for _, call := range []string{"stream", "execute", "count"} {
						if configName == "rules" && (call == "count" || headerName == "subagent") {
							continue
						}
						helps.ResetClaudeDiagnosticsForTest()
						uuid.SetRand(rand.New(rand.NewSource(1)))
						var record strings.Builder
						upstream := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
							sent, errRead := io.ReadAll(r.Body)
							if errRead != nil {
								return nil, errRead
							}
							keys := make([]string, 0, len(r.Header))
							for key := range r.Header {
								keys = append(keys, key)
							}
							sort.Strings(keys)
							fmt.Fprintf(&record, "%s %s\n", r.Method, r.URL)
							for _, key := range keys {
								fmt.Fprintf(&record, "%s: %q\n", key, r.Header[key])
							}
							fmt.Fprintf(&record, "%s\n", sent)
							answer, kind := stream, "text/event-stream"
							if call != "stream" {
								answer, kind = `{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"text","text":"x"}],"model":"m","input_tokens":3,"usage":{"input_tokens":1,"output_tokens":1}}`, "application/json"
							}
							return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {kind}}, Body: io.NopCloser(strings.NewReader(answer)), Request: r}, nil
						})
						ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(upstream)) //nolint:staticcheck // the executor reads this key
						auth := auths[authName].Clone()
						claudeauth.StoreDeviceIDPool(&auth.Metadata, devices)
						model := "claude-opus-5-6"
						if requested := gjson.GetBytes(body, "model").String(); requested != "" {
							model = requested
						}
						req := cliproxyexecutor.Request{Model: model, Payload: bytes.Clone(body)}
						opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude, OriginalRequest: bytes.Clone(body), Headers: headerSets[headerName].Clone()}
						executor := NewClaudeExecutor(configs[configName])
						var errCall error
						switch call {
						case "stream":
							var result *cliproxyexecutor.StreamResult
							if result, errCall = executor.ExecuteStream(ctx, auth, req, opts); errCall == nil {
								for chunk := range result.Chunks {
									if chunk.Err != nil {
										errCall = chunk.Err
									}
								}
							}
						case "execute":
							_, errCall = executor.Execute(ctx, auth, req, opts)
						case "count":
							_, errCall = executor.CountTokens(ctx, auth, req, opts)
						}
						if !bytes.Equal(req.Payload, body) || !bytes.Equal(opts.OriginalRequest, body) {
							fmt.Fprintf(&record, "INPUT CHANGED\n")
						}
						fmt.Fprintf(&record, "error: %v\n", errCall)
						full := record.String()
						if len(full) > 60000 || strings.HasPrefix(name, "file:") {
							full = fmt.Sprintf("sha256 %x\n", sha256.Sum256([]byte(full)))
						}
						fmt.Fprintf(file, "### %s %s %s %s %s\n%s", name, headerName, authName, configName, call, full)
					}
				}
			}
		}
	}
}
