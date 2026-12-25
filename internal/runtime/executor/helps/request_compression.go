package helps

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptrace"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/klauspost/compress/gzip"
	"github.com/klauspost/compress/zstd"
	log "github.com/sirupsen/logrus"
)

// requestCompressionPause is how long an encoding stays off after the upstream
// rejected it. Without a pause every request would be uploaded twice.
const requestCompressionPause = 10 * time.Minute

// requestCompressionSlot lets one body be compressed at a time, for all
// encodings together, so that compression never takes more than one core. A
// body takes 10-14 ms per MB, far less than its upload, so waiting costs little.
var requestCompressionSlot sync.Mutex

// RequestCompressor compresses finished upstream request bodies with one
// Content-Encoding.
type RequestCompressor struct {
	encoding    string
	minBytes    int
	compress    func(dst, body []byte) []byte // appends to dst; nil on failure
	pausedUntil atomic.Int64                  // Unix nanoseconds
}

// The levels are the last ones before the CPU cost jumps. Measured on an
// i3-6100T with real 0.7 MB bodies: gzip 6 takes 14 ms per MB (level 1: 7 ms,
// level 7: 34 ms) and saves about 5% of the plain size over level 1, which is
// 20 ms per MB on a 21 Mbit/s line; zstd default takes 10-12 ms per MB.
var (
	// ClaudeRequestGzip encodes Anthropic requests. Anthropic accepts only gzip
	// (zstd is answered with 400, br with 415); 4096 bytes is Claude Code's own
	// threshold.
	ClaudeRequestGzip = &RequestCompressor{encoding: "gzip", minBytes: 4096, compress: gzipRequestBody}
	// CodexRequestZstd encodes requests to the ChatGPT Codex backend.
	CodexRequestZstd = &RequestCompressor{encoding: "zstd", minBytes: 1024, compress: zstdRequestBody}
)

var requestGzipWriters = sync.Pool{New: func() any {
	writer, errNew := gzip.NewWriterLevel(io.Discard, 6)
	if errNew != nil {
		return nil
	}
	return writer
}}

var requestZstdEncoders = sync.Pool{New: func() any {
	encoder, errNew := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedDefault), zstd.WithEncoderConcurrency(1))
	if errNew != nil {
		return nil
	}
	return encoder
}}

func gzipRequestBody(dst, body []byte) []byte {
	writer, ok := requestGzipWriters.Get().(*gzip.Writer)
	if !ok {
		return nil
	}
	out := bytes.NewBuffer(dst)
	writer.Reset(out)
	_, errWrite := writer.Write(body)
	errClose := writer.Close()
	writer.Reset(io.Discard) // the pool must not keep the output alive
	if errWrite != nil || errClose != nil {
		return nil
	}
	requestGzipWriters.Put(writer)
	return out.Bytes()
}

func zstdRequestBody(dst, body []byte) []byte {
	encoder, ok := requestZstdEncoders.Get().(*zstd.Encoder)
	if !ok {
		return nil
	}
	defer requestZstdEncoders.Put(encoder)
	return encoder.EncodeAll(body, dst)
}

// Do sends req, whose plain body is body, in compressed form. When the upstream
// rejects the encoding it sends req itself once, so callers see one exchange:
// neither the rejection nor its response time reaches them. req must not carry
// the encoding yet and is sent unchanged when compression does not apply.
func (c *RequestCompressor) Do(client *http.Client, req *http.Request, body []byte) (*http.Response, error) {
	compressedReq, sent := c.compressRequest(req, body)
	if compressedReq == nil {
		return client.Do(req)
	}
	resp, errDo := client.Do(compressedReq)
	sent.release()
	if errDo != nil || !requestEncodingRejected(resp, time.Now) {
		return resp, errDo
	}
	if errClose := resp.Body.Close(); errClose != nil {
		log.Errorf("request compression: close rejected response body error: %v", errClose)
	}
	c.pausedUntil.Store(time.Now().Add(requestCompressionPause).UnixNano())
	LogWithRequestID(req.Context()).Warnf("upstream %s rejected the %s request body (status %d); sending it uncompressed and pausing compression for %s", req.URL.Hostname(), c.encoding, resp.StatusCode, requestCompressionPause)
	return client.Do(req)
}

// Resume ends a pause caused by a rejection.
func (c *RequestCompressor) Resume() { c.pausedUntil.Store(0) }

// compressRequest returns a compressed clone of req, or nil when the body is
// small, already encoded, does not shrink, or the encoding is paused.
func (c *RequestCompressor) compressRequest(req *http.Request, body []byte) (*http.Request, *compressedRequestBody) {
	if len(body) < c.minBytes || hasContentEncodingHeader(req.Header) || time.Now().UnixNano() < c.pausedUntil.Load() {
		return nil, nil
	}
	compressed := c.compressInSlot(body)
	if compressed == nil || len(compressed) >= len(body) {
		return nil, nil
	}
	sent := &compressedRequestBody{data: compressed, first: bytes.NewReader(compressed)}
	clone := req.Clone(httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{WroteRequest: sent.wrote}))
	// The transport recognises a plain bytes.Reader and writes header and body
	// the same way as for an uncompressed request; a custom reader would not be.
	clone.Body = io.NopCloser(sent.first)
	clone.GetBody = sent.replay
	clone.ContentLength = int64(len(compressed))
	if clone.Header == nil {
		clone.Header = make(http.Header)
	}
	clone.Header.Set("Content-Encoding", c.encoding)
	return clone, sent
}

func (c *RequestCompressor) compressInSlot(body []byte) []byte {
	requestCompressionSlot.Lock()
	defer requestCompressionSlot.Unlock()
	// Bodies shrink to 40-55%, so this rarely has to grow.
	return c.compress(make([]byte, 0, len(body)/8*5), body)
}

// compressedRequestBody frees the compressed bytes once they are sent. The
// transport keeps the request, and with it the body, until the response stream
// ends, which can take minutes.
type compressedRequestBody struct {
	mu       sync.Mutex
	data     []byte
	first    *bytes.Reader
	replayed bool
}

// replay serves transport retries and redirects.
func (b *compressedRequestBody) replay() (io.ReadCloser, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.data == nil {
		return nil, http.ErrBodyReadAfterClose
	}
	b.replayed = true
	return io.NopCloser(bytes.NewReader(b.data)), nil
}

// wrote runs on the transport's writer after a completed upload. After a replay
// it cannot tell which upload finished, so it leaves the readers alone.
func (b *compressedRequestBody) wrote(info httptrace.WroteRequestInfo) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if info.Err == nil && !b.replayed {
		b.first.Reset(nil)
	}
}

// release drops the replay copy; no replay happens after client.Do returned.
func (b *compressedRequestBody) release() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.data = nil
}

func hasContentEncodingHeader(h http.Header) bool {
	for key, values := range h {
		if strings.EqualFold(key, "Content-Encoding") && strings.TrimSpace(strings.Join(values, "")) != "" {
			return true
		}
	}
	return false
}
