package auth

import (
	"bytes"
	"encoding/json"
	"strings"
	"unsafe"

	"github.com/tidwall/gjson"
)

// Reading a few protocol fields out of a conversation. Decoding it into maps
// for that builds thousands of values; these functions only walk over it. They
// see what encoding/json would: the last of duplicate keys counts, and names
// match exactly. Everything here expects valid JSON, see validJSONText.

// maxNestingDepth is the limit of encoding/json.
const maxNestingDepth = 10000

// validJSONText returns data as a string if it is valid JSON. The string shares
// memory with data: use it only while data is unchanged, and do not store it.
func validJSONText(data []byte) (string, bool) {
	if bytes.Count(data, []byte("{"))+bytes.Count(data, []byte("[")) >= maxNestingDepth {
		// gjson has no limit for nesting; it recurses.
		if !json.Valid(data) {
			return "", false
		}
	} else if !gjson.ValidBytes(data) {
		return "", false
	}
	return strings.TrimSpace(unsafe.String(unsafe.SliceData(data), len(data))), true
}

// jsonFields sets values[i] to the raw value of names[i] in object, or to "" if
// that is missing or object is something else.
func jsonFields(object string, names []string, values []string) {
	clear(values)
	if object == "" || object[0] != '{' {
		return
	}
	for i := nextJSONToken(object, 1); object[i] == '"'; {
		end := jsonValueEnd(object, i)
		key := jsonString(object[i:end])
		start := nextJSONToken(object, nextJSONToken(object, end)+1) // after the colon
		end = jsonValueEnd(object, start)
		for n, name := range names {
			if key == name {
				values[n] = object[start:end]
				break
			}
		}
		if i = nextJSONToken(object, end); object[i] != ',' {
			return
		}
		i = nextJSONToken(object, i+1)
	}
}

// forEachJSONElement calls visit with the raw elements of array until it
// returns false. A value that is no array has no elements.
func forEachJSONElement(array string, visit func(string) bool) {
	if array == "" || array[0] != '[' {
		return
	}
	for i := nextJSONToken(array, 1); array[i] != ']'; {
		end := jsonValueEnd(array, i)
		if !visit(array[i:end]) {
			return
		}
		if i = nextJSONToken(array, end); array[i] != ',' {
			return
		}
		i = nextJSONToken(array, i+1)
	}
}

// jsonString decodes a raw string. Other values give "".
func jsonString(raw string) string {
	if raw == "" || raw[0] != '"' {
		return ""
	}
	if strings.IndexByte(raw, '\\') < 0 {
		return raw[1 : len(raw)-1]
	}
	return gjson.Parse(raw).Str
}

// jsonPresent reports whether a field exists and is not null.
func jsonPresent(raw string) bool { return raw != "" && raw != "null" }

func nextJSONToken(text string, i int) int {
	for text[i] == ' ' || text[i] == '\n' || text[i] == '\t' || text[i] == '\r' {
		i++
	}
	return i
}

// jsonValueEnd returns the end of the value that starts at i.
func jsonValueEnd(text string, i int) int {
	switch text[i] {
	case '"':
		return jsonStringEnd(text, i)
	case '{', '[':
		for depth := 0; ; {
			switch text[i] {
			case '"':
				i = jsonStringEnd(text, i)
				continue
			case '{', '[':
				depth++
			case '}', ']':
				if depth--; depth == 0 {
					return i + 1
				}
			}
			i++
		}
	default:
		for i < len(text) && text[i] != ',' && text[i] != '}' && text[i] != ']' && text[i] > ' ' {
			i++
		}
		return i
	}
}

func jsonStringEnd(text string, i int) int {
	for i++; ; i++ {
		i += strings.IndexByte(text[i:], '"')
		escapes := 0
		for text[i-1-escapes] == '\\' {
			escapes++
		}
		if escapes%2 == 0 {
			return i + 1
		}
	}
}
