package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

const token = "fixture "

type answer struct {
	req    requestInfo
	model  string
	tokens int
	// reasoning is a key-bound encrypted reasoning token, or empty.
	reasoning string
}

func (a answer) text() string { return strings.Repeat(token, a.tokens) }

func (a answer) chat(kind string, part object, field string, finish any) object {
	return object{
		"id": "chatcmpl_fixture_" + a.req.id, "object": kind, "created": a.req.at.Unix(),
		"model": a.model, "fake_key": a.req.key, "fake_source": a.req.source,
		"choices": []object{{"index": 0, field: part, "finish_reason": finish}},
	}
}

func (a answer) chatUsage() object {
	return object{"prompt_tokens": 1, "completion_tokens": a.tokens, "total_tokens": a.tokens + 1}
}

func (a answer) responseID() string { return "resp_fixture_" + a.req.id }

func (a answer) response(status string, output []object) object {
	body := object{
		"id": a.responseID(), "object": "response", "created_at": a.req.at.Unix(),
		"model": a.model, "status": status, "output": output, "fake_key": a.req.key,
		"fake_source": a.req.source, "usage": nil,
	}
	if status == "completed" {
		body["usage"] = object{"input_tokens": 1, "output_tokens": a.tokens, "total_tokens": a.tokens + 1}
	}
	return body
}

func (a answer) item(status string, content []object) object {
	return object{"id": "msg_fixture_" + a.req.id, "type": "message", "role": "assistant",
		"status": status, "content": content}
}

// reasoningItem returns the reasoning output item; encrypted adds the token.
func (a answer) reasoningItem(encrypted bool) object {
	item := object{"id": "rs_fixture_" + a.req.id, "type": "reasoning", "summary": []any{}}
	if encrypted {
		item["encrypted_content"] = a.reasoning
	}
	return item
}

// output returns the response output items: the reasoning item first when a
// token was issued, then the assistant message.
func (a answer) output(status string, content []object) []object {
	message := a.item(status, content)
	if a.reasoning == "" {
		return []object{message}
	}
	return []object{a.reasoningItem(true), message}
}

func textPart(text string) object {
	return object{"type": "output_text", "text": text, "annotations": []any{}}
}

type eventStream struct {
	writer  http.ResponseWriter
	flusher http.Flusher
}

func startStream(w http.ResponseWriter) (eventStream, error) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		return eventStream{}, errors.New("HTTP writer does not support flushing")
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	return eventStream{writer: w, flusher: flusher}, nil
}

func (s eventStream) send(event string, data object) bool {
	body, err := json.Marshal(data)
	if err != nil {
		return false
	}
	if event != "" {
		if _, errEvent := fmt.Fprintf(s.writer, "event: %s\n", event); errEvent != nil {
			return false
		}
	}
	return s.sendData(string(body))
}

func (s eventStream) sendData(data string) bool {
	if _, err := fmt.Fprintf(s.writer, "data: %s\n\n", data); err != nil {
		return false
	}
	s.flusher.Flush()
	return true
}

func (p *provider) streamChat(ctx context.Context, s eventStream, a answer, delay time.Duration) {
	const chunk = "chat.completion.chunk"
	if !s.send("", a.chat(chunk, object{"role": "assistant"}, "delta", nil)) {
		return
	}
	for range a.tokens {
		if !p.wait(ctx, delay) || !s.send("", a.chat(chunk, object{"content": token}, "delta", nil)) {
			return
		}
	}
	last := a.chat(chunk, object{}, "delta", "stop")
	last["usage"] = a.chatUsage()
	if s.send("", last) {
		s.sendData("[DONE]")
	}
}

func (p *provider) streamResponses(ctx context.Context, s eventStream, a answer, delay time.Duration) {
	sequence := 0
	send := func(event string, fields object) bool {
		fields["type"] = event
		fields["sequence_number"] = sequence
		fields["fake_key"] = a.req.key
		fields["fake_source"] = a.req.source
		sequence++
		return s.send(event, fields)
	}
	if !send("response.created", object{"response": a.response("in_progress", []object{})}) {
		return
	}
	index := 0
	if a.reasoning != "" {
		if !send("response.output_item.added", object{"output_index": 0, "item": a.reasoningItem(false)}) ||
			!send("response.output_item.done", object{"output_index": 0, "item": a.reasoningItem(true)}) {
			return
		}
		index = 1
	}
	item := a.item("in_progress", []object{})
	itemID := item["id"]
	if !send("response.output_item.added", object{"output_index": index, "item": item}) ||
		!send("response.content_part.added", object{"item_id": itemID, "output_index": index, "content_index": 0, "part": textPart("")}) {
		return
	}
	for range a.tokens {
		if !p.wait(ctx, delay) || !send("response.output_text.delta", object{
			"item_id": itemID, "output_index": index, "content_index": 0, "delta": token,
		}) {
			return
		}
	}
	text := a.text()
	part := textPart(text)
	item = a.item("completed", []object{part})
	if send("response.output_text.done", object{"item_id": itemID, "output_index": index, "content_index": 0, "text": text}) &&
		send("response.content_part.done", object{"item_id": itemID, "output_index": index, "content_index": 0, "part": part}) &&
		send("response.output_item.done", object{"output_index": index, "item": item}) {
		send("response.completed", object{"response": a.response("completed", a.output("completed", []object{part}))})
	}
}
