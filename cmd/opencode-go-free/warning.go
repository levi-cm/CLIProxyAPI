//go:build linux

package main

import (
	"bytes"
	"io"
	"strconv"
	"strings"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// A client may discard headers. Add the warning to ordinary assistant text
// only, after generation. Never edit prompts, tool arguments, or schemas.
type notice struct {
	prefix      string
	emitted     bool
	index, part int
}

func newNotice(warning string, body []byte) *notice {
	if warning == "" {
		return nil
	}
	for _, path := range []string{"response_format", "text.format"} {
		v := gjson.GetBytes(body, path)
		if v.Exists() && v.Get("type").String() != "text" {
			return nil
		}
	}
	return &notice{prefix: "[Warning] " + warning + "\n\n"}
}

func (n *notice) prefixText(raw []byte, path string) []byte {
	text := gjson.GetBytes(raw, path)
	if text.Type != gjson.String || text.Str == "" {
		return raw
	}
	out, err := sjson.SetBytes(raw, path, n.prefix+text.Str)
	if err != nil {
		return raw
	}
	return out
}

func (n *notice) result(raw []byte) []byte {
	if choices := gjson.GetBytes(raw, "choices"); choices.IsArray() {
		msg := choices.Get("0.message")
		if msg.Get("tool_calls.0").Exists() || msg.Get("function_call").Exists() {
			return raw
		}
		return n.prefixText(raw, "choices.0.message.content")
	}
	for i, item := range gjson.GetBytes(raw, "output").Array() {
		if item.Get("type").String() != "message" || item.Get("role").String() != "assistant" {
			continue
		}
		for j, part := range item.Get("content").Array() {
			if part.Get("type").String() == "output_text" && part.Get("text").String() != "" {
				return n.prefixText(raw, outputPath(i, j))
			}
		}
	}
	return raw
}

func outputPath(i, j int) string {
	return "output." + strconv.Itoa(i) + ".content." + strconv.Itoa(j) + ".text"
}

// Responses repeats streamed text in several final snapshots. Keep those
// snapshots consistent with the first marked text delta.
func (n *notice) event(raw []byte) []byte {
	if !gjson.ValidBytes(raw) {
		return raw
	}
	idx := int(gjson.GetBytes(raw, "output_index").Int())
	part := int(gjson.GetBytes(raw, "content_index").Int())
	switch gjson.GetBytes(raw, "type").String() {
	case "response.output_text.delta":
		if !n.emitted && gjson.GetBytes(raw, "delta").String() != "" {
			n.emitted, n.index, n.part = true, idx, part
			return n.prefixText(raw, "delta")
		}
	case "response.output_text.done":
		if n.emitted && idx == n.index && part == n.part {
			return n.prefixText(raw, "text")
		}
	case "response.content_part.done":
		if n.emitted && idx == n.index && part == n.part {
			return n.prefixText(raw, "part.text")
		}
	case "response.output_item.done":
		if n.emitted && idx == n.index {
			return n.prefixText(raw, "item.content."+strconv.Itoa(n.part)+".text")
		}
	case "response.completed", "response.incomplete":
		if n.emitted {
			return n.prefixText(raw, "response."+outputPath(n.index, n.part))
		}
	case "":
		if !n.emitted && gjson.GetBytes(raw, "choices.0.delta.content").String() != "" {
			n.emitted = true
			return n.prefixText(raw, "choices.0.delta.content")
		}
	}
	return raw
}

// Both native and translated streams pass through here. Writes may split a
// data line anywhere or contain more than one event. Leave other lines intact.
type noticeWriter struct {
	dst  io.Writer
	note *notice
	line []byte
}

func (w *noticeWriter) Write(p []byte) (int, error) {
	total := len(p)
	for len(p) > 0 {
		i := bytes.IndexByte(p, '\n')
		if i < 0 {
			if len(w.line)+len(p) > maxConverted {
				return 0, errUpstream
			}
			w.line = append(w.line, p...)
			break
		}
		line := append(w.line, p[:i+1]...)
		p = p[i+1:]
		w.line = nil
		if bytes.HasPrefix(line, []byte("data:")) {
			raw := bytes.TrimSpace(line[5:])
			updated := w.note.event(raw)
			if !bytes.Equal(updated, raw) {
				line = append(append([]byte("data: "), updated...), '\n')
			}
		}
		if _, err := w.dst.Write(line); err != nil {
			return 0, err
		}
	}
	return total, nil
}

func (w *noticeWriter) finish() error {
	if strings.TrimSpace(string(w.line)) != "" {
		return errUpstream
	}
	return nil
}
