package thinking

import (
	"testing"

	"github.com/tidwall/gjson"
)

// Reading the two copied fields must give what reading the whole body gives.
func TestClaudeThinkingFieldsKeepConfig(t *testing.T) {
	thinkingValues := []string{
		"", `null`, `7`, `[]`, `"enabled"`, `"{\"type\":\"enabled\"}"`, `{}`,
		`{"type":"disabled"}`, `{"type":"adaptive"}`, `{"type":"auto"}`, `{"type":"enabled"}`, `{"type":"between_tools"}`,
		`{"type":"enabled","budget_tokens":0}`, `{"type":"enabled","budget_tokens":-1}`, ` { "budget_tokens" : 2048 , "type" : "enabled" } `,
	}
	outputValues := []string{"", `null`, `"high"`, `{}`, `{"effort":7}`, `{"effort":""}`, `{"effort":"none"}`, `{"effort":"auto"}`, `{"effort":" High "}`}
	for _, thinking := range thinkingValues {
		for _, output := range outputValues {
			first, second := "", ""
			if thinking != "" {
				first = `"thinking":` + thinking + `,`
			}
			if output != "" {
				second = `"output_config":` + output + `,`
			}
			messages := `"messages":[{"thinking":{"type":"disabled"},"output_config":{"effort":"low"}}]`
			for _, body := range []string{
				`{` + first + second + messages + `}`,
				`{` + second + first + messages + `}`,
				`{` + first + second + `"thinking":{"type":"disabled"},"output_config":{"effort":"max"},` + messages + `}`,
				`{"think\u0069ng":{"type":"adaptive"},` + second + messages + `}`,
				`[{` + first + second + messages + `}]`,
			} {
				if !gjson.Valid(body) {
					t.Fatalf("invalid test body %s", body)
				}
				want := extractClaudeConfig([]byte(body))
				if got := extractClaudeConfig(claudeThinkingFields([]byte(body))); got != want {
					t.Errorf("body %s: got %+v, want %+v", body, got, want)
				}
			}
		}
	}
}
