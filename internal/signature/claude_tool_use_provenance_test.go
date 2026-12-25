package signature

import (
	"fmt"
	"math/rand"
	"strings"
	"testing"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// referenceStripClaudeToolUseSignatureFields looks every path up on its own.
func referenceStripClaudeToolUseSignatureFields(part gjson.Result) (string, bool) {
	updated := part.Raw
	changed := false
	for _, sigPath := range claudeToolUseProvenancePaths() {
		if !gjson.Get(updated, sigPath).Exists() {
			continue
		}
		updated, _ = sjson.Delete(updated, sigPath)
		changed = true
	}
	for _, path := range []string{"extra_content.google", "extra_content"} {
		if cleaned, ok := deleteEmptyJSONObjectPath(updated, path); ok {
			updated = cleaned
			changed = true
		}
	}
	return updated, changed
}

func TestStripClaudeToolUseSignatureFieldsMatchesReference(t *testing.T) {
	members := []string{
		`"type":"tool_use"`, `"id":"toolu_1"`, `"name":"Bash"`, `"input":{"model":"x","signature":"y","extra_content":{}}`,
		`"signature":"s"`, `"thought_signature":"s"`, `"thoughtSignature":"s"`, `"model":"claude"`, `"model":null`, `"mod\u0065l":"claude"`,
		`"extra_content":{}`, `"extra_content":{"google":{}}`, `"extra_content":{"google":{"thought_signature":"s"}}`,
		`"extra_content":{"google":{"thought_signature":"s"},"kept":1}`, `"extra_content":"text"`, `"cache_control":{"type":"ephemeral"}`,
	}
	rng := rand.New(rand.NewSource(1))
	changes := 0
	for range 50000 {
		var picked []string
		for range rng.Intn(6) {
			picked = append(picked, members[rng.Intn(len(members))])
		}
		part := gjson.Parse("{" + strings.Join(picked, ", ") + "}")
		got, gotChanged := stripClaudeToolUseSignatureFields(part)
		want, wantChanged := referenceStripClaudeToolUseSignatureFields(part)
		if got != want || gotChanged != wantChanged {
			t.Fatalf("strip(%s) = %s (%v), want %s (%v)", part.Raw, got, gotChanged, want, wantChanged)
		}
		if gotChanged {
			changes++
		}
	}
	if changes < 5000 || changes > 45000 {
		t.Fatalf("%d of 50000 parts changed, so one side is hardly covered", changes)
	}
}

func BenchmarkStripClaudeToolUseSignatureFields(b *testing.B) {
	for _, size := range []int{100, 20 << 10} {
		part := gjson.Parse(`{"type":"tool_use","id":"toolu_1","name":"Write","input":{"content":"` + strings.Repeat(`line\n`, size/6) + `"}}`)
		b.Run(fmt.Sprintf("%dB", size), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				stripClaudeToolUseSignatureFields(part)
			}
		})
		b.Run(fmt.Sprintf("%dB/reference", size), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				referenceStripClaudeToolUseSignatureFields(part)
			}
		})
	}
}
