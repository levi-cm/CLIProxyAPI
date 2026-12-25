package helps

import (
	"bytes"
	"io"
	"net/http"
	"strings"
	"time"

	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
)

// errReader replays a read error after the bytes buffered before it.
type errReader struct{ err error }

func (r errReader) Read([]byte) (int, error) { return 0, r.err }

// firstByteCaptureReader records the timestamp of the first non-empty Read.
type firstByteCaptureReader struct {
	r           io.Reader
	now         func() time.Time
	firstByteAt *time.Time
}

func (r *firstByteCaptureReader) Read(p []byte) (int, error) {
	n, errRead := r.r.Read(p)
	if n > 0 && r.firstByteAt != nil && r.firstByteAt.IsZero() {
		*r.firstByteAt = r.now()
	}
	return n, errRead
}

func isEncodingIdentByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') || b == '_' || b == '-' || b == '/'
}

func isQuoteByte(b byte) bool {
	return b == '\'' || b == '"' || b == '`'
}

func hasStandaloneToken(msg, token string) bool {
	offset := 0
	for {
		idx := strings.Index(msg[offset:], token)
		if idx < 0 {
			return false
		}
		start := offset + idx
		end := start + len(token)
		leftOK := start == 0 || (!isEncodingIdentByte(msg[start-1]) && msg[start-1] != '.')
		rightOK := end == len(msg) || (!isEncodingIdentByte(msg[end]) && !(msg[end] == '.' && end+1 < len(msg) && isEncodingIdentByte(msg[end+1])))
		if leftOK && rightOK {
			return true
		}
		offset = start + 1
	}
}

func hasHeaderContextAround(msg string, start, end int) bool {
	before := strings.TrimRight(msg[:start], " \t'\":")
	after := strings.TrimLeft(msg[end:], " \t'\":")
	return strings.HasSuffix(before, "header") || strings.HasPrefix(after, "header")
}

func precededByNonHeaderNoun(prefix string) bool {
	trimmed := strings.TrimRight(prefix, " \t'\":([")
	for _, noun := range []string{
		"parameter", "param", "property", "field", "argument", "arg",
		"attribute", "key", "column", "tool", "tools", "schema", "input", "name",
	} {
		if strings.HasSuffix(trimmed, noun) {
			nounStart := len(trimmed) - len(noun)
			if nounStart == 0 || !isEncodingIdentByte(trimmed[nounStart-1]) {
				return true
			}
		}
	}
	return false
}

// containsContentEncodingHeaderMention reports whether msg references the HTTP
// Content-Encoding header itself rather than a tool parameter, schema property,
// or dotted path segment.
func containsContentEncodingHeaderMention(msg string) bool {
	for _, needle := range []string{"content-encoding", "content encoding"} {
		offset := 0
		for {
			idx := strings.Index(msg[offset:], needle)
			if idx < 0 {
				break
			}
			start := offset + idx
			end := start + len(needle)
			leftOK := start == 0 || (!isEncodingIdentByte(msg[start-1]) && msg[start-1] != '.')
			rightOK := end == len(msg) || (!isEncodingIdentByte(msg[end]) && !(msg[end] == '.' && end+1 < len(msg) && isEncodingIdentByte(msg[end+1])))
			if leftOK && rightOK {
				quoted := (start > 0 && isQuoteByte(msg[start-1])) || (end < len(msg) && isQuoteByte(msg[end]))
				if !precededByNonHeaderNoun(msg[:start]) && (!quoted || hasHeaderContextAround(msg, start, end)) {
					return true
				}
			}
			offset = start + 1
		}
	}
	return false
}

func isEncodingRejectionMessage(msg string) bool {
	for _, code := range []string{
		"request_body_encoding_unsupported",
		"request_body_encoding_invalid",
		"request_body_encoding_malformed",
	} {
		if hasStandaloneToken(msg, code) {
			return true
		}
	}
	// The body was valid JSON before compression, so a server that cannot parse it
	// ignored Content-Encoding. This is the OpenAI API's wording.
	if strings.Contains(msg, "could not parse the json body of your request") {
		return true
	}
	if !containsContentEncodingHeaderMention(msg) {
		return false
	}
	for _, phrase := range []string{
		"unsupported content-encoding",
		"unsupported content encoding",
		"invalid content-encoding",
		"invalid content encoding",
		"unknown content-encoding",
		"unknown content encoding",
		"bad content-encoding",
		"bad content encoding",
		"malformed content-encoding",
		"malformed content encoding",
		"unrecognized content-encoding",
		"unrecognized content encoding",
		"disallowed content-encoding",
		"disallowed content encoding",
		"unsupported",
		"not supported",
		"not accepted",
		"not allowed",
		"unrecognized",
		"unknown encoding",
		"invalid encoding",
		"invalid header",
		"failed to decode",
		"failed to decompress",
		"cannot decode",
		"cannot decompress",
		"decompression",
		"corrupt",
		"malformed",
		"rejected",
	} {
		if strings.Contains(msg, phrase) {
			return true
		}
	}
	return false
}

func isEncodingRejectionBody(body []byte) bool {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return false
	}
	if gjson.ValidBytes(trimmed) {
		errType := strings.ToLower(strings.TrimSpace(gjson.GetBytes(trimmed, "error.type").String()))
		errCode := strings.ToLower(strings.TrimSpace(gjson.GetBytes(trimmed, "error.code").String()))
		errMsg := strings.ToLower(strings.TrimSpace(gjson.GetBytes(trimmed, "error.message").String()))
		if errType == "" {
			topType := strings.ToLower(strings.TrimSpace(gjson.GetBytes(trimmed, "type").String()))
			if topType != "error" {
				errType = topType
			}
		}
		if errCode == "" {
			errCode = strings.ToLower(strings.TrimSpace(gjson.GetBytes(trimmed, "code").String()))
		}
		if errMsg == "" {
			errMsg = strings.ToLower(strings.TrimSpace(gjson.GetBytes(trimmed, "message").String()))
		}
		if strings.HasPrefix(errType, "request_body_encoding_") || strings.HasPrefix(errCode, "request_body_encoding_") {
			return true
		}
		if errMsg == "" {
			// The ChatGPT backend also answers {"detail":"..."}.
			errMsg = strings.ToLower(strings.TrimSpace(gjson.GetBytes(trimmed, "detail").String()))
		}
		return isEncodingRejectionMessage(errMsg)
	}
	return isEncodingRejectionMessage(strings.ToLower(string(trimmed)))
}

// requestEncodingRejected reports whether resp rejects the request body encoding.
// A 400 qualifies only when its structured error type/code or error message rejects the
// request encoding, so ordinary invalid requests are not uploaded twice; resp.Body stays
// readable for the caller and preserves first-byte TTFT on non-retried 400 responses.
func requestEncodingRejected(resp *http.Response, now func() time.Time) bool {
	if resp == nil {
		return false
	}
	if resp.StatusCode == http.StatusUnsupportedMediaType {
		return true
	}
	if resp.StatusCode != http.StatusBadRequest || resp.Body == nil {
		return false
	}
	// Read beneath the usage tracker so this probe does not commit TTFT for a
	// response the retry may discard, while still capturing the true first-byte
	// timestamp to commit if the response is kept.
	body := &resp.Body
	var tracked *usageTTFTReadCloser
	if tBody, ok := resp.Body.(*usageTTFTReadCloser); ok && tBody != nil {
		tracked = tBody
		body = &tBody.ReadCloser
	}
	if *body == nil {
		return false
	}
	var firstByteAt time.Time
	raw, errRead := io.ReadAll(&firstByteCaptureReader{
		r:           *body,
		now:         now,
		firstByteAt: &firstByteAt,
	})
	if errClose := (*body).Close(); errClose != nil {
		log.Errorf("request compression: close rejection body error: %v", errClose)
	}
	if errRead != nil {
		*body = io.NopCloser(io.MultiReader(bytes.NewReader(raw), errReader{errRead}))
		tracked.commitAt(firstByteAt)
		return false
	}
	*body = io.NopCloser(bytes.NewReader(raw))
	decoded, errDecode := DecodeResponseBody(io.NopCloser(bytes.NewReader(raw)), resp.Header)
	if errDecode != nil {
		tracked.commitAt(firstByteAt)
		return false
	}
	defer func() {
		if errClose := decoded.Close(); errClose != nil {
			log.Errorf("request compression: close decoded rejection body error: %v", errClose)
		}
	}()
	message, errDecodedRead := io.ReadAll(decoded)
	if errDecodedRead != nil {
		tracked.commitAt(firstByteAt)
		return false
	}
	if isEncodingRejectionBody(message) {
		return true
	}
	tracked.commitAt(firstByteAt)
	return false
}
