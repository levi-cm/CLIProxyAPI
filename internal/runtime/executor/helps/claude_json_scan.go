package helps

import (
	"bytes"
	"encoding/binary"
	"math/bits"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	"github.com/tidwall/gjson"
)

// encoding/json rejects documents nested deeper than this.
const maxJSONNesting = 10000

// ValidJSON reports exactly what json.Valid reports, several times faster on
// the long strings of a conversation. gjson checks the same grammar but has no
// nesting limit, so the limit is checked here.
func ValidJSON(raw []byte) bool {
	if bytes.Count(raw, []byte{'{'})+bytes.Count(raw, []byte{'['}) > maxJSONNesting && jsonNestedDeeper(raw, maxJSONNesting) {
		return false
	}
	return gjson.ValidBytes(raw)
}

func jsonNestedDeeper(raw []byte, limit int) bool {
	depth := 0
	for position := 0; position < len(raw); position++ {
		switch raw[position] {
		case '"':
			end, _ := JSONStringEnd(raw, position)
			position = end - 1
		case '{', '[':
			if depth++; depth > limit {
				return true
			}
		case '}', ']':
			depth--
		}
	}
	return false
}

// JSONStringEnd returns the position behind the closing quote of the JSON
// string that starts at raw[position]. Without a closing quote it reports
// false and a position at or behind len(raw).
func JSONStringEnd(raw []byte, position int) (int, bool) {
	position++
	for position < len(raw) {
		if len(raw)-position >= 8 {
			word := binary.LittleEndian.Uint64(raw[position:])
			mask := zeroByteMask(word^0x2222222222222222) | zeroByteMask(word^0x5c5c5c5c5c5c5c5c)
			if mask == 0 {
				position += 8
				continue
			}
			position += bits.TrailingZeros64(mask) >> 3
		}
		switch raw[position] {
		case '\\':
			position += 2
		case '"':
			return position + 1, true
		default:
			position++
		}
	}
	return position, false
}

// zeroByteMask marks zero bytes of word. Only the lowest mark is exact.
func zeroByteMask(word uint64) uint64 {
	return (word - 0x0101010101010101) &^ word & 0x8080808080808080
}

// ClaudeBodyWithoutMessages returns body with the content of its top-level
// messages array removed. Lookups of any other top-level field give the same
// value as on body itself, without walking the conversation each time. The
// result is only for such lookups; it is never sent.
func ClaudeBodyWithoutMessages(body []byte) []byte {
	messages := util.GetGJSONBytesNoCopy(body, "messages")
	if !messages.IsArray() || messages.Index <= 0 || len(messages.Raw) < 2 {
		return body
	}
	end := messages.Index + len(messages.Raw)
	if end > len(body) || body[messages.Index] != '[' || body[end-1] != ']' {
		return body
	}
	out := make([]byte, 0, len(body)-len(messages.Raw)+2)
	out = append(out, body[:messages.Index]...)
	out = append(out, '[', ']')
	return append(out, body[end:]...)
}
