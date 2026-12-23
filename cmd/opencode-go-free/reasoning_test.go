//go:build linux

package main

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestReasoningDiscovery(t *testing.T) {
	const tools = `"tools":{"supported":true}`
	for _, tc := range []struct{ name, caps, want string }{
		{"levels and default", `{` + tools + `,"reasoning":{"supported":true,"default":{"type":"effort","value":"high"},"effort":["low","high","max"]}}`,
			`"capabilities":{"tools":{"supported":true},"reasoning":{"supported":true,"default":{"type":"effort","value":"high"},"effort":["low","high","max"]}},"reasoning":{"supported_efforts":["low","high","max"],"default_effort":"high"},"supported_parameters":["tools","reasoning","reasoning_effort"]}`},
		{"no published levels", `{` + tools + `,"reasoning":{"supported":true}}`,
			`"capabilities":{"tools":{"supported":true},"reasoning":{"supported":true}},"reasoning":{},"supported_parameters":["tools","reasoning","reasoning_effort"]}`},
		{"malformed levels and unlisted default", `{` + tools + `,"reasoning":{"supported":true,"default":{"type":"effort","value":"high"},"effort":["low",3]}}`,
			`"capabilities":{"tools":{"supported":true},"reasoning":{"supported":true}},"reasoning":{},"supported_parameters":["tools","reasoning","reasoning_effort"]}`},
		{"no reasoning", `{` + tools + `,"reasoning":{"supported":false,"effort":["low"]}}`,
			`"capabilities":{"tools":{"supported":true},"reasoning":{"supported":false}},"supported_parameters":["tools"]}`},
		{"unknown tools", `{"reasoning":{"supported":true,"effort":["low"]}}`,
			`"capabilities":{"reasoning":{"supported":true,"effort":["low"]}},"reasoning":{"supported_efforts":["low"]}}`},
		{"missing", `null`, `"capabilities":{}}`},
	} {
		row := strings.Replace(contributor, `"type":"chat"`, `"type":"chat","capabilities":`+tc.caps, 1)
		models, _, err := parseCatalog(strings.NewReader(list(row)))
		if err != nil || len(models) != 1 {
			t.Fatalf("%s: metadata must not affect eligibility: %v %v", tc.name, models, err)
		}
		got, _ := json.Marshal(models["beam-contributor"])
		if !strings.HasSuffix(string(got), tc.want) {
			t.Errorf("%s:\ngot  %s\nwant %s", tc.name, got, tc.want)
		}
	}
}

func TestNativeChatEffort(t *testing.T) {
	const prefix = `{"model":"beam-contributor","messages":[{"role":"user","content":"hi"}]`
	for _, tc := range []struct{ in, want string }{
		{`,"reasoning_effort":"max"}`, `,"reasoning_effort":"max"}`},
		{`,"reasoning":{"enabled":true,"effort":"high"}}`, `,"reasoning_effort":"high"}`},
		{`,"reasoning":{"effort":"high"},"reasoning_effort":"low"}`, `,"reasoning_effort":"low"}`},
		{`,"reasoning":{"enabled":true}}`, `}`},
		{`,"reasoning":null}`, `}`},
	} {
		sent := ""
		g := fixture(t, func(r *http.Request) (*http.Response, error) {
			raw, _ := io.ReadAll(r.Body)
			sent = string(raw)
			return reply(200, `{"ok":true}`), nil
		})
		if w := request(g, chat, prefix+tc.in, "fixture"); w.Code != 200 || sent != prefix+tc.want {
			t.Errorf("%s: %d sent %s", tc.in, w.Code, sent)
		}
	}
}
