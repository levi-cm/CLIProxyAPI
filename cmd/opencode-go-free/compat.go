//go:build linux

package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	toResponses "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/codex/openai/chat-completions"
	toChat "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/openai/openai/responses"
	"github.com/tidwall/gjson"
)

// OpenCode requires an affinity header even for stateless OpenAI clients.
// Prefer a real conversation ID. The keyed fallback is a cache hint only:
// two conversations can have the same opening message. Never use it to
// recover history or grant access.
func (s *gateway) session(h http.Header, body []byte) string {
	for _, k := range []string{"X-Opencode-Session", "Session-Id", "Session_id", "Thread-Id", "X-Claude-Code-Session-Id", "X-Session-Id", "X-Thread-Id", "X-Conversation-Id"} {
		if id := strings.TrimSpace(h.Get(k)); id != "" {
			return id
		}
	}
	mac := hmac.New(sha256.New, []byte(s.clientKey))
	for _, path := range []string{"prompt_cache_key", `messages.#(role=="user").content`, `input.#(role=="user").content`, "input"} {
		v := gjson.GetBytes(body, path)
		if path == "input" && v.Type != gjson.String {
			continue
		}
		if v.Type == gjson.String && v.Str != "" || v.IsArray() {
			mac.Write([]byte(v.Raw))
			return "go-" + hex.EncodeToString(mac.Sum(nil)[:16])
		}
	}
	return "oneshot-" + rand.Text()
}

type bridge struct {
	model, upstream string
	original, wire  []byte
	state           any
}

var errFormat = errors.New("unsupported request conversion")

// Reuse the router's wire converters without its routing, accounts or
// prompt injection. Remove Codex-specific defaults on the Responses leg.
func (b *bridge) convert() error {
	body := b.original
	stream := gjson.GetBytes(body, "stream").Bool()
	var wire []byte
	var err error
	if b.upstream == responses {
		if !gjson.GetBytes(body, "messages").IsArray() || gjson.GetBytes(body, "n").Int() > 1 {
			return errFormat
		}
		wire, err = toResponses.ConvertOpenAIRequestToCodex(b.model, body, stream)
	} else {
		input := gjson.GetBytes(body, "input")
		if (!input.IsArray() && input.Type != gjson.String) || gjson.GetBytes(body, "previous_response_id").String() != "" || gjson.GetBytes(body, "store").Bool() {
			return errFormat
		}
		wire, err = toChat.ConvertOpenAIResponsesRequestToOpenAIChatCompletions(b.model, body, stream)
	}
	if err != nil {
		return err
	}
	var out, in object
	if json.Unmarshal(wire, &out) != nil || json.Unmarshal(body, &in) != nil {
		return errFormat
	}
	for _, k := range []string{"temperature", "top_p", "metadata", "user", "prompt_cache_key", "safety_identifier"} {
		if v := in[k]; v != nil {
			out[k] = v
		}
	}
	if b.upstream == responses {
		delete(out, "instructions")
		delete(out, "include")
		if in["reasoning_effort"] == nil {
			delete(out, "reasoning")
		}
		if v := in["reasoning"]; v != nil {
			out["reasoning"] = v
		}
		if in["parallel_tool_calls"] == nil {
			delete(out, "parallel_tool_calls")
		}
		for _, k := range []string{"max_completion_tokens", "max_tokens"} {
			if v := in[k]; v != nil {
				out["max_output_tokens"] = v
				break
			}
		}
	} else if stream {
		out["stream_options"] = json.RawMessage(`{"include_usage":true}`)
	}
	b.wire, err = json.Marshal(out)
	// Check the final payload against the same free-only constraints as the input.
	if err != nil || requestModel(b.wire) != b.model {
		return errFormat
	}
	return nil
}

const maxConverted = 8 << 20

var errUpstream = errors.New("invalid or incomplete upstream response")

func (b *bridge) result(ctx context.Context, r io.Reader) ([]byte, error) {
	raw, err := io.ReadAll(io.LimitReader(r, maxConverted+1))
	if err != nil || len(raw) > maxConverted || !json.Valid(raw) {
		return nil, errUpstream
	}
	if b.upstream == chat {
		if !gjson.GetBytes(raw, "choices.0.message").IsObject() {
			return nil, errUpstream
		}
		return toChat.ConvertOpenAIChatCompletionsResponseToOpenAIResponsesNonStream(ctx, b.model, b.original, b.wire, raw, &b.state), nil
	}
	status := gjson.GetBytes(raw, "status").String()
	if status != "completed" && status != "incomplete" {
		return nil, errUpstream
	}
	event := append([]byte(`{"type":"response.`+status+`","response":`), raw...)
	event = append(event, '}')
	return toResponses.ConvertCodexResponseToOpenAINonStream(ctx, b.model, b.original, b.wire, event, &b.state), nil
}

// Convert complete SSE events incrementally. Never synthesize a successful
// terminator for an error, a canceled request, or an incomplete stream.
func (b *bridge) stream(ctx context.Context, w io.Writer, r io.Reader) error {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 32<<10), maxConverted)
	var data []byte
	finished := false
	budget := maxConverted
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) != 0 {
			if bytes.HasPrefix(line, []byte("data:")) {
				if len(data)+len(line) > maxConverted {
					return errUpstream
				}
				if len(data) > 0 {
					data = append(data, '\n')
				}
				data = append(data, bytes.TrimSpace(line[5:])...)
			}
			continue
		}
		if len(data) == 0 {
			continue
		}
		raw := data
		data = data[:0]
		done := bytes.Equal(raw, []byte("[DONE]"))
		if !done && (!json.Valid(raw) || gjson.GetBytes(raw, "error").Value() != nil) {
			return errUpstream
		}
		if b.upstream == chat {
			if gjson.GetBytes(raw, "choices.0.finish_reason").String() != "" {
				finished = true
			}
			if done && !finished {
				return errUpstream
			}
			budget -= len(gjson.GetBytes(raw, "choices.0.delta").Raw)
			if budget < 0 {
				return errUpstream
			}
			events := toChat.ConvertOpenAIChatCompletionsResponseToOpenAIResponses(ctx, b.model, b.original, b.wire, raw, &b.state)
			for _, event := range events {
				if _, err := w.Write(event); err != nil {
					return err
				}
				if bytes.HasPrefix(event, []byte("event: response.completed\n")) || bytes.HasPrefix(event, []byte("event: response.incomplete\n")) {
					return nil
				}
			}
			if done {
				return errUpstream
			}
		} else {
			kind := gjson.GetBytes(raw, "type").String()
			if done || kind == "response.failed" || kind == "error" {
				return errUpstream
			}
			chunks := toResponses.ConvertCodexResponseToOpenAI(ctx, b.model, b.original, b.wire, append([]byte("data: "), raw...), &b.state)
			for _, chunk := range chunks {
				if _, err := w.Write(append(append([]byte("data: "), chunk...), '\n', '\n')); err != nil {
					return err
				}
			}
			if kind == "response.completed" || kind == "response.incomplete" {
				_, err := io.WriteString(w, "data: [DONE]\n\n")
				return err
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	return errUpstream
}
