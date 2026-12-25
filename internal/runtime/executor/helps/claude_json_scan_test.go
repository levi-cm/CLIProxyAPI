package helps

import (
	"bytes"
	"encoding/json"
	"math/rand"
	"strings"
	"testing"

	"github.com/tidwall/gjson"
)

func TestValidJSONMatchesEncodingJSON(t *testing.T) {
	seeds := []string{
		``, ` `, `{}`, `[]`, `null`, `nul`, `tru`, `"a"`, `"a`, `"\u12`, `"\u12G4"`, `"\x"`, "\"\x01\"", "\"\x7f\"", "\"\xff\xfe\"",
		`-`, `-0`, `01`, `1.`, `1.5e`, `1.5e+7`, `.5`, `+1`, `1 2`, `{"a":1,}`, `[1,]`, `{"a" 1}`, `{a:1}`, `{"a":[1,{"b":"\\\""}]}`,
		"\ufeff{}", "{}\x00", " \t\r\n{} \n", "{}\f", `{"a":"` + strings.Repeat("long text ", 9) + `\n"}`,
		strings.Repeat("[", 10000) + strings.Repeat("]", 10000),
		strings.Repeat("[", 10001) + strings.Repeat("]", 10001),
		strings.Repeat(`{"a":`, 10001) + "1" + strings.Repeat("}", 10001),
		"[" + strings.Repeat("{},", 10001) + `"` + strings.Repeat("[", 10001) + `"]`,
	}
	check := func(raw []byte) {
		t.Helper()
		if got, want := ValidJSON(raw), json.Valid(raw); got != want {
			t.Fatalf("ValidJSON = %v, json.Valid = %v for %.200q", got, want, raw)
		}
	}
	random := rand.New(rand.NewSource(1))
	alphabet := []byte("{}[]\",:\\/ \n\tabfnrtu0123456789eE+-.\x00\x1f\x7f\x80\xff")
	for _, seed := range seeds {
		check([]byte(seed))
		if len(seed) == 0 || len(seed) > 200 {
			continue
		}
		for range 3000 {
			raw := []byte(seed)
			for range 1 + random.Intn(3) {
				raw[random.Intn(len(raw))] = alphabet[random.Intn(len(alphabet))]
			}
			check(raw)
			check(raw[:random.Intn(len(raw)+1)])
		}
	}
}

func TestJSONStringEnd(t *testing.T) {
	reference := func(raw []byte, position int) (int, bool) {
		for position++; position < len(raw); position++ {
			switch raw[position] {
			case '\\':
				position++
			case '"':
				return position + 1, true
			}
		}
		return position, false
	}
	random := rand.New(rand.NewSource(1))
	alphabet := []byte("abcdefgh\x00\x01\xa2\xdc\"\\!#[]")
	for range 200000 {
		raw := make([]byte, 1+random.Intn(40))
		for i := range raw {
			raw[i] = alphabet[random.Intn(8+random.Intn(len(alphabet)-7))]
		}
		end, ok := JSONStringEnd(raw, 0)
		wantEnd, wantOK := reference(raw, 0)
		if ok != wantOK || (ok && end != wantEnd) || (!ok && end < len(raw)) {
			t.Fatalf("JSONStringEnd(%q) = %d, %v, want %d, %v", raw, end, ok, wantEnd, wantOK)
		}
	}
}

func TestClaudeBodyWithoutMessagesKeepsOtherFields(t *testing.T) {
	message := `{"role":"user","content":[{"type":"text","text":"] } \" messages model"}]}`
	bodies := []string{
		`{}`, ``, `[]`, `{"messages":[]}`, `{"messages":"x","model":"m"}`, `{"messages":null,"model":"m"}`,
		`{"model":"m","messages":[` + message + `,` + message + `],"system":"s","max_tokens":1,"thinking":{"type":"adaptive"}}`,
		` { "messages" : [ ` + message + ` ] , "model" : "m" , "messages":[1], "metadata":{"messages":[2]} } `,
		`{"metadata":{"messages":[3]},"messages":[` + message + `],"model":"m"}`,
		`{"m\u0065ssages":[` + message + `],"model":"m"}`,
		`{"model":"m","messages":[` + message,
	}
	for _, body := range bodies {
		original := []byte(body)
		fields := ClaudeBodyWithoutMessages(original)
		if !bytes.Equal(original, []byte(body)) {
			t.Fatalf("body was changed: %s", original)
		}
		for _, path := range []string{"model", "system", "max_tokens", "thinking.type", "metadata", "metadata.messages.0", "absent"} {
			if got, want := gjson.GetBytes(fields, path).Raw, gjson.GetBytes(original, path).Raw; got != want {
				t.Fatalf("%s of %s = %q, want %q", path, body, got, want)
			}
		}
	}
}
