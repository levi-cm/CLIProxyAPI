package auth

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"math/rand/v2"
	"reflect"
	"strings"
	"testing"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// protocolJSON writes random JSON built from the names and values that the
// policy looks at, with duplicates, escapes, nesting and odd types.
type protocolJSON struct{ *rand.Rand }

var protocolNames = []string{
	"type", "role", "content", "input", "messages", "reasoning", "encrypted_content", "encrypted_reasoning", "response", "previous_response_id",
	"conversation", "conversation_id", "turn_state", "error", "status", "incomplete_details", "delta", "stop_reason", "choices", "finish_reason",
	"candidates", "finishReason", "text", "Type", "inp\\u0075t", "t\\u0079pe",
}

var protocolValues = []string{
	`"message"`, `"reasoning"`, `"compaction"`, `"item_reference"`, `"user"`, `"assistant"`, `"response.create"`, `"response.append"`,
	`"response.completed"`, `"response.failed"`, `"message_stop"`, `"message_delta"`, `"completed"`, `" Failed "`, `"in_progress"`, `"end_turn"`,
	`"max_tokens"`, `"stop"`, `"length"`, `"STOP"`, `"SAFETY"`, `""`, `" "`, `"\n"`, `"x"`, `"mess\u0061ge"`, `"quote \" { [ \\"`, `"\\\\"`, `"é ] }"`,
	"null", "true", "false", "0", "-1.5e3", "{}", "[]", "[ ]", "{ }",
}

func (r protocolJSON) pick(values []string) string { return values[r.IntN(len(values))] }

func (r protocolJSON) space() string { return r.pick([]string{"", "", "", " ", "\n\t"}) }

func (r protocolJSON) value(depth int) string {
	if depth == 0 || r.IntN(3) == 0 {
		return r.pick(protocolValues)
	}
	open, end := "{", "}"
	if r.IntN(3) == 0 {
		open, end = "[", "]"
	}
	parts := make([]string, 0, 5)
	for range r.IntN(5) {
		part := r.space() + r.value(depth-1) + r.space()
		if open == "{" {
			part = r.space() + `"` + r.pick(protocolNames) + `"` + r.space() + ":" + part
		}
		parts = append(parts, part)
	}
	return open + strings.Join(parts, ",") + end
}

func (r protocolJSON) object(depth int) string {
	fields := make([]string, 1+r.IntN(5))
	for i := range fields {
		fields[i] = r.space() + `"` + r.pick(protocolNames) + `":` + r.value(depth-1) + r.space()
	}
	return r.space() + "{" + strings.Join(fields, ",") + "}" + r.space()
}

// request writes a document shaped like a real request, response or event.
func (r protocolJSON) request() string {
	list := func(element func() string) string {
		elements := make([]string, r.IntN(4))
		for i := range elements {
			elements[i] = r.space() + element()
		}
		return "[" + strings.Join(elements, ",") + "]"
	}
	item := func(content func() string) string {
		fields := []string{`"type":` + r.pick([]string{`"message"`, `"message"`, `"reasoning"`, `"compaction"`, `"item_reference"`, `"x"`, "null"})}
		for _, name := range []string{"role", "encrypted_content", "encrypted_reasoning", "type"} {
			if r.IntN(4) == 0 {
				fields = append(fields, `"`+name+`":`+r.pick(protocolValues))
			}
		}
		return "{" + strings.Join(append(fields, `"content":`+content()), ",") + "}"
	}
	part := func() string { return item(func() string { return r.pick(protocolValues) }) }
	conversation := func() string { return list(func() string { return item(func() string { return list(part) }) }) }
	switch r.IntN(4) {
	case 0:
		return `{"type":` + r.pick([]string{`"response.create"`, `"response.append"`, `"x"`}) + `,"response":{"input":` + conversation() + `}}`
	case 1:
		return `{"type":` + r.pick(protocolValues) + `,"status":` + r.pick(protocolValues) + `,"response":` + r.object(2) + `,"delta":{"stop_reason":` + r.pick(protocolValues) + `}}`
	case 2:
		return `{"choices":` + list(func() string { return `{"finish_reason":` + r.pick(protocolValues) + `}` }) + `,"candidates":` + list(func() string { return `{"finishReason":` + r.pick(protocolValues) + `}` }) + `}`
	default:
		return `{"` + r.pick([]string{"input", "messages", "inp\\u0075t"}) + `":` + conversation() + `}`
	}
}

// The walked result must be what decoding the complete document gives.
func TestWalkedJSONMatchesDecodedJSON(t *testing.T) {
	random := protocolJSON{rand.New(rand.NewPCG(1, 2))}
	categories, replayable, completed := map[string]int{}, 0, 0
	check := func(body string) {
		t.Helper()
		opts := cliproxyexecutor.Options{OriginalRequest: []byte(body)}
		category, want := policyContinuationCategory(opts), decodedPolicyContinuationCategory(opts)
		if category != want {
			t.Fatalf("category = %q, want %q: %s", category, want, body)
		}
		categories[category]++
		replay := policyRequestReplayable(t.Context(), opts)
		if want := decodedPolicyRequestReplayable(t.Context(), opts); replay != want {
			t.Fatalf("replayable = %v, want %v: %s", replay, want, body)
		}
		if replay {
			replayable++
		}
		done, incomplete := jsonObjectCompletionFlags([]byte(body))
		if wantDone, wantIncomplete := decodedJSONObjectCompletionFlags([]byte(body)); done != wantDone || incomplete != wantIncomplete {
			t.Fatalf("completion = %v %v, want %v %v: %s", done, incomplete, wantDone, wantIncomplete, body)
		}
		if done {
			completed++
		}
	}
	for i := range 30000 {
		body := random.object(1 + random.IntN(5))
		if i%2 == 0 {
			body = random.request()
		}
		check(body)
		// The same document cut off or damaged.
		check(body[:random.IntN(len(body)+1)])
		if i := random.IntN(len(body)); random.IntN(2) == 0 {
			check(body[:i] + random.pick([]string{`"`, `\`, `}`, `]`, `{`, `,`, ":", "\x00", "\xff"}) + body[i+1:])
		}
	}
	for range 10000 {
		check(random.value(4))
	}
	nested := func(depth int) string {
		return `{"input":` + strings.Repeat("[", depth) + strings.Repeat("]", depth) + `}`
	}
	for _, body := range []string{"", " ", "null", "[]", `{"input":"x"} x`, nested(9998), nested(9999), nested(10000), nested(10001), `{"input":"` + strings.Repeat("[", 20000) + `"}`} {
		check(body)
	}
	rarest := math.MaxInt
	for _, count := range categories {
		rarest = min(rarest, count)
	}
	if len(categories) != 11 || rarest < 200 || replayable < 500 || completed < 500 {
		t.Fatalf("the documents do not cover the results: %v, %d replayable, %d completed", categories, replayable, completed)
	}
}

func TestJSONFields(t *testing.T) {
	const object = `{"a" : 1, "b":"x\\", "c":{"a":2},"a":[ "]" , {}],"d":null}`
	var values [5]string
	jsonFields(object, []string{"a", "b", "c", "d", "missing"}, values[:])
	if want := [5]string{`[ "]" , {}]`, `"x\\"`, `{"a":2}`, "null", ""}; values != want {
		t.Errorf("fields = %q, want %q", values, want)
	}
	var elements []string
	forEachJSONElement(values[0], func(element string) bool { elements = append(elements, element); return true })
	if want := []string{`"]"`, "{}"}; !reflect.DeepEqual(elements, want) {
		t.Errorf("elements = %q, want %q", elements, want)
	}
}

func BenchmarkPolicyRequestReplayable(b *testing.B) {
	var items []string
	for i := range 300 {
		items = append(items,
			fmt.Sprintf(`{"type":"function_call","call_id":"call_%d","name":"shell","arguments":"{\"command\":\"ls\"}"}`, i),
			fmt.Sprintf(`{"type":"function_call_output","call_id":"call_%d","output":"%s"}`, i, strings.Repeat(`line of output with \"quotes\"\n`, 60)))
	}
	opts := cliproxyexecutor.Options{OriginalRequest: []byte(`{"model":"m","input":[` + strings.Join(items, ",") + `]}`)}
	for name, replayable := range map[string]func(context.Context, cliproxyexecutor.Options) bool{"walked": policyRequestReplayable, "decoded": decodedPolicyRequestReplayable} {
		b.Run(name, func(b *testing.B) {
			b.SetBytes(int64(len(opts.OriginalRequest)))
			b.ReportAllocs()
			for b.Loop() {
				if !replayable(b.Context(), opts) {
					b.Fatal("not replayable")
				}
			}
		})
	}
}

// What follows is the previous implementation, which decoded the document.

func decodedPolicyContinuationCategory(opts cliproxyexecutor.Options) string {
	for _, key := range []string{"turn_state", "previous_response_id", "encrypted_reasoning", "encrypted_content"} {
		if stateValuePresent(opts.Metadata[key]) {
			return "execution_metadata." + key
		}
	}
	var root map[string]any
	if json.Unmarshal(opts.OriginalRequest, &root) != nil {
		return ""
	}
	if category := decodedResponseContinuationCategory(root); category != "" {
		return category
	}
	// Some Responses transports wrap create parameters in response. This is a
	// single protocol envelope, not a recursive walk through application data.
	if kind, _ := root["type"].(string); kind == "response.create" || kind == "response.append" {
		if response, ok := root["response"].(map[string]any); ok {
			return decodedResponseContinuationCategory(response)
		}
	}
	return ""
}

func decodedResponseContinuationCategory(root map[string]any) string {
	if reasoning, ok := root["reasoning"].(map[string]any); ok {
		for _, key := range []string{"encrypted_content", "encrypted_reasoning"} {
			if stateValuePresent(reasoning[key]) {
				return "reasoning." + key
			}
		}
	}

	for _, key := range []string{"previous_response_id", "conversation_id", "conversation", "turn_state", "encrypted_reasoning", "encrypted_content"} {
		if stateValuePresent(root[key]) {
			return key
		}
	}
	for _, key := range []string{"input", "messages"} {
		items, _ := root[key].([]any)
		for _, value := range items {
			item, ok := value.(map[string]any)
			if !ok {
				continue
			}
			if category := decodedContinuationItemCategory(item); category != "" {
				return category
			}
			kind, _ := item["type"].(string)
			role, _ := item["role"].(string)
			if kind == "message" || kind == "" && (role == "assistant" || role == "user") {
				content, _ := item["content"].([]any)
				for _, part := range content {
					if obj, ok := part.(map[string]any); ok {
						if category := decodedContinuationItemCategory(obj); category != "" {
							return category
						}
					}
				}
			}
		}
	}
	return ""
}

func decodedContinuationItemCategory(item map[string]any) string {
	kind, _ := item["type"].(string)
	switch kind {
	case "item_reference", "compaction":
		return kind
	case "reasoning":
		for _, key := range []string{"encrypted_content", "encrypted_reasoning"} {
			if stateValuePresent(item[key]) {
				return "reasoning." + key
			}
		}
	}
	return ""
}

func decodedPolicyRequestReplayable(ctx context.Context, opts cliproxyexecutor.Options) bool {
	if cliproxyexecutor.DownstreamWebsocket(ctx) {
		return false
	}
	if decodedPolicyContinuationCategory(opts) != "" {
		return false
	}
	for _, key := range []string{cliproxyexecutor.ExecutionSessionMetadataKey} {
		if v, ok := opts.Metadata[key]; ok && v != nil && v != "" {
			return false
		}
	}
	var root map[string]any
	if json.Unmarshal(opts.OriginalRequest, &root) != nil {
		return false
	}
	if input, ok := root["input"]; ok {
		switch v := input.(type) {
		case string:
			return strings.TrimSpace(v) != ""
		case []any:
			return len(v) > 0
		}
	}
	if messages, ok := root["messages"].([]any); ok {
		return len(messages) > 0
	}
	return false
}

func decodedJSONObjectCompletionFlags(rawJSON []byte) (completed, incomplete bool) {
	var obj map[string]any
	if err := json.Unmarshal(rawJSON, &obj); err != nil || len(obj) == 0 {
		return false, false
	}
	if obj["error"] != nil {
		return false, true
	}
	eventType, _ := obj["type"].(string)
	eventType = strings.TrimSpace(eventType)
	status, _ := obj["status"].(string)
	status = strings.ToLower(strings.TrimSpace(status))
	if respObj, ok := obj["response"].(map[string]any); ok {
		if respObj["error"] != nil || respObj["incomplete_details"] != nil {
			incomplete = true
		}
		if respStatus, _ := respObj["status"].(string); strings.TrimSpace(respStatus) != "" {
			status = strings.ToLower(strings.TrimSpace(respStatus))
		}
	}
	switch status {
	case "incomplete", "failed", "cancelled", "canceled":
		return false, true
	}
	switch eventType {
	case "response.incomplete", "response.failed", "response.cancelled", "response.canceled", "error":
		return false, true
	case "response.completed", "response.done", "message_stop":
		if status == "" || status == "completed" {
			return true, incomplete
		}
		return false, true
	case "message_delta":
		if deltaObj, ok := obj["delta"].(map[string]any); ok {
			if sr, okSR := deltaObj["stop_reason"].(string); okSR {
				switch strings.ToLower(strings.TrimSpace(sr)) {
				case "max_tokens", "StopSequenceMaxTokens":
					incomplete = true
				case "end_turn", "stop_sequence", "tool_use":
					completed = true
				}
			}
		}
	}
	if choices, ok := obj["choices"].([]any); ok {
		for _, item := range choices {
			choice, okChoice := item.(map[string]any)
			if !okChoice {
				continue
			}
			fr, okFR := choice["finish_reason"].(string)
			if !okFR {
				continue
			}
			switch strings.ToLower(strings.TrimSpace(fr)) {
			case "length", "content_filter":
				incomplete = true
			case "stop", "tool_calls", "function_call", "end_turn":
				completed = true
			}
		}
	}
	if candidates, ok := obj["candidates"].([]any); ok {
		for _, item := range candidates {
			cand, okCand := item.(map[string]any)
			if !okCand {
				continue
			}
			fr, okFR := cand["finishReason"].(string)
			if !okFR {
				continue
			}
			switch strings.ToUpper(strings.TrimSpace(fr)) {
			case "MAX_TOKENS", "SAFETY", "RECITATION", "OTHER":
				incomplete = true
			case "STOP":
				completed = true
			}
		}
	}
	return completed, incomplete
}
