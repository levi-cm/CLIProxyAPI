package session

import (
	"testing"

	"github.com/tidwall/gjson"
)

// The indexed lookup must find exactly what a full path lookup finds.
func TestClaudeMetadataIdentitiesMatchesPathLookup(t *testing.T) {
	legacy := `"user_` + "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef" + `_account__session_11111111-2222-3333-4444-555555555555"`
	current := `"{\"session_id\":\"s-1\",\"parent_session_id\":\"p-1\",\"agent_id\":\"a-1\"}"`
	metadata := []string{
		`{}`, `null`, `7`, `[]`, `[{"user_id":"x"}]`, `"text"`,
		`"{\"user_id\":\"{\\\"session_id\\\":\\\"quoted\\\"}\"}"`,
		`{"user_id":` + current + `}`,
		`{"user_id":` + legacy + `}`,
		`{"user_id":` + legacy + `,"parent_agent_id":"p","agent_id":"a"}`,
		`{"user_id":` + legacy + `,"parent_session_id":"p","subagent_id":"a"}`,
		`{"user_id":` + legacy + `,"parent_id":"p"}`,
		`{"user_id":null}`, `{"user_id":" "}`,
	}
	var payloads []string
	for _, value := range metadata {
		payloads = append(payloads,
			`{"messages":[],"metadata":`+value+`}`,
			`{"meta\u0064ata":`+value+`,"messages":[{"metadata":{"user_id":"no"}}]}`,
			`{"request":{"metadata":`+value+`}}`,
			`{"contents":[],"request":{"metadata":`+value+`}}`,
			`{"metadata":`+value+`,"request":{"metadata":{"user_id":`+current+`}}}`,
			`{"metadata":{},"metadata":`+value+`}`,
			`{"metadata":`+value+`,"metadata":{"user_id":`+legacy+`}}`,
			`[{"metadata":`+value+`}]`,
		)
	}
	payloads = append(payloads, ``, `null`, `"text"`, `{`)
	found := 0
	for _, payload := range payloads {
		// Without indexed fields every nested lookup has to take the full path.
		direct := func(path string) string { return gjson.Get(payload, path).String() }
		wantUser := direct("metadata.user_id") != "" && direct("metadata.user_id") != " "
		if !wantUser && gjson.Get(payload, "request").Exists() && !gjson.Get(payload, "contents").Exists() {
			wantUser = direct("request.metadata.user_id") != "" && direct("request.metadata.user_id") != " "
		}
		sid, _, _ := ClaudeMetadataIdentities([]byte(payload))
		if (sid != "") != wantUser {
			t.Errorf("payload %s: session %q, want found=%v", payload, sid, wantUser)
		}
		if sid != "" {
			found++
		}
	}
	if found == 0 {
		t.Fatal("no payload carried an identity")
	}
}
