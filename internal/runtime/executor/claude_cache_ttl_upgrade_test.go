package executor

import (
	"bytes"
	"testing"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// The batched upgrade must write the same bytes as one sjson edit per block.
func TestUpgradeClaudeCacheControlTTLMatchesSingleEdits(t *testing.T) {
	sequential := func(payload []byte, ttl string) []byte {
		forEachClaudeCacheControlBlock(payload, func(path string, block gjson.Result) {
			control := block.Get("cache_control")
			if !control.IsObject() || control.Get("ttl").Exists() || control.Get("type").Type != gjson.String {
				return
			}
			raw := `{"type":` + marshalJSONStringWithoutHTMLEscape(control.Get("type").String()) + `,"ttl":` + marshalJSONStringWithoutHTMLEscape(ttl)
			if scope := control.Get("scope"); scope.Exists() {
				raw += `,"scope":` + scope.Raw
			}
			updated, err := sjson.SetRawBytes(payload, path+".cache_control", []byte(raw+"}"))
			if err != nil {
				t.Fatal(err)
			}
			payload = updated
		})
		return payload
	}
	payloads := []string{
		`{"messages":[]}`,
		`{"tools":[{"name":"a","cache_control":{"type":"ephemeral"}},{"name":"b"}],"system":[{"type":"text","text":"s","cache_control":{"scope":"global","type":"ephemeral"}}],"messages":[{"role":"user","content":[{"type":"text","text":"q","cache_control":{"type":"ephemeral"}}]},{"role":"user","content":"cache_control"}]}`,
		` { "messages" : [ { "content" : [ { "cache_control" : { "type" : "ephemeral" } , "text" : "\u00e9 \"x\"" } , { "cache_control" : { "type" : "ephemeral" , "ttl" : "5m" } } ] } ] , "system" : [ { "cache_control" : { "type" : "ephemeral" } } ] } `,
		`{"system":[{"cache_control":null},{"cache_control":{"type":1}},{"cache_control":{}},{"cache_control":{"type":"a<b"}}]}`,
		`{"system":[{"cache_control":{"type":"one"},"cache_control":{"type":"two"}}],"system":[{"cache_control":{"type":"three"}}]}`,
		`{"messages":[{"content":[{"cache_contro\u006c":{"type":"ephemeral"}}]}]}`,
		`{"messages":[`,
	}
	for _, payload := range payloads {
		input := []byte(payload)
		want := []byte(payload)
		if gjson.ValidBytes(input) {
			want = sequential(want, "1h")
		}
		got := upgradeClaudeCacheControlTTL(input, "1h")
		if !bytes.Equal(got, want) {
			t.Errorf("payload %s\n got %s\nwant %s", payload, got, want)
		}
		if string(input) != payload {
			t.Errorf("input was modified: %s", input)
		}
	}
}
