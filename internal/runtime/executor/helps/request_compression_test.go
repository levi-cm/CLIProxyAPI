package helps

import (
	"bufio"
	"bytes"
	stdgzip "compress/gzip"
	"io"
	"math/rand"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/klauspost/compress/zstd"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/httpwire"
)

func plainRequestBody(t *testing.T, encoding string, wire []byte) []byte {
	t.Helper()
	var reader io.Reader = bytes.NewReader(wire)
	var errReader error
	switch encoding {
	case "gzip": // the standard library checks the klauspost writer's output
		reader, errReader = stdgzip.NewReader(reader)
	case "zstd":
		reader, errReader = zstd.NewReader(reader, zstd.WithDecoderConcurrency(1))
	}
	if errReader != nil {
		t.Fatal(errReader)
	}
	plain, errRead := io.ReadAll(reader)
	if errRead != nil {
		t.Fatal(errRead)
	}
	return plain
}

func newCompressionRequest(t *testing.T, target string, body []byte) *http.Request {
	t.Helper()
	req, errNew := http.NewRequestWithContext(t.Context(), http.MethodPost, target, bytes.NewReader(body))
	if errNew != nil {
		t.Fatal(errNew)
	}
	return req
}

func TestRequestCompressorCompressRequest(t *testing.T) {
	text := []byte(`{"messages":"` + strings.Repeat("compressible input ", 400) + `"}`)
	random := make([]byte, 8192)
	_, _ = rand.New(rand.NewSource(1)).Read(random)
	for _, compressor := range []*RequestCompressor{ClaudeRequestGzip, CodexRequestZstd} {
		for _, tt := range []struct {
			name   string
			body   []byte
			header http.Header
			want   bool
		}{
			{name: "text", body: text, want: true},
			{name: "at threshold", body: bytes.Repeat([]byte("a"), compressor.minBytes), want: true},
			{name: "below threshold", body: bytes.Repeat([]byte("a"), compressor.minBytes-1)},
			{name: "no gain", body: random},
			{name: "already encoded", body: text, header: http.Header{"content-encoding": {"br"}}},
		} {
			t.Run(compressor.encoding+"/"+tt.name, func(t *testing.T) {
				req := newCompressionRequest(t, "https://upstream.invalid/", tt.body)
				req.Header["anthropic-beta"] = []string{"wire-cased"}
				for name, values := range tt.header {
					req.Header[name] = values
				}
				got, _ := compressor.compressRequest(req, tt.body)
				if !tt.want {
					if got != nil {
						t.Fatal("request was compressed")
					}
					return
				}
				if got == nil || got.Header.Get("Content-Encoding") != compressor.encoding || got.Header["anthropic-beta"][0] != "wire-cased" {
					t.Fatalf("compressed request = %+v", got)
				}
				if req.Header.Get("Content-Encoding") != "" || req.ContentLength != int64(len(tt.body)) {
					t.Fatal("the original request changed")
				}
				replay, errReplay := got.GetBody()
				if errReplay != nil {
					t.Fatal(errReplay)
				}
				for _, body := range []io.Reader{got.Body, replay} {
					wire, errRead := io.ReadAll(body)
					if errRead != nil || int64(len(wire)) != got.ContentLength || len(wire) >= len(tt.body) {
						t.Fatalf("wire = %d bytes, Content-Length %d, plain %d, error %v", len(wire), got.ContentLength, len(tt.body), errRead)
					}
					if !bytes.Equal(plainRequestBody(t, compressor.encoding, wire), tt.body) {
						t.Fatal("body does not round-trip")
					}
				}
			})
		}
	}
}

// The transport is the real one: a rejected request is repeated once in plain
// form, and later requests skip the encoding until the pause ends.
func TestRequestCompressorRejectionPausesCompression(t *testing.T) {
	compressor := &RequestCompressor{encoding: "gzip", minBytes: 1, compress: gzipRequestBody}
	body := []byte(strings.Repeat("compressible input ", 4000))
	var mu sync.Mutex
	var encodings []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		wire, errRead := io.ReadAll(req.Body)
		encoding := req.Header.Get("Content-Encoding")
		if errRead != nil || req.ContentLength != int64(len(wire)) || !bytes.Equal(plainRequestBody(t, encoding, wire), body) {
			t.Errorf("bad upload: encoding %q, %d bytes, Content-Length %d, error %v", encoding, len(wire), req.ContentLength, errRead)
		}
		mu.Lock()
		encodings = append(encodings, encoding)
		mu.Unlock()
		if encoding != "" {
			w.WriteHeader(http.StatusUnsupportedMediaType)
		}
	}))
	defer server.Close()
	send := func() {
		t.Helper()
		resp, errDo := compressor.Do(server.Client(), newCompressionRequest(t, server.URL, body), body)
		if errDo != nil {
			t.Fatal(errDo)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d", resp.StatusCode)
		}
	}
	send()
	send()
	compressor.Resume()
	send()
	if got := strings.Join(encodings, ","); got != "gzip,,,gzip," {
		t.Fatalf("encodings = %q", got)
	}
}

// A redirect makes the transport repeat the upload through GetBody, as a reused
// connection that turns out to be closed does.
func TestRequestCompressorTransportReplay(t *testing.T) {
	body := []byte(strings.Repeat("compressible input ", 4000))
	var uploads int
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		wire, _ := io.ReadAll(req.Body)
		uploads++
		if req.Header.Get("Content-Encoding") != "zstd" || req.ContentLength != int64(len(wire)) || !bytes.Equal(plainRequestBody(t, "zstd", wire), body) {
			t.Errorf("upload %d arrived damaged", uploads)
		}
		if req.URL.Path == "/redirect" {
			http.Redirect(w, req, "/", http.StatusTemporaryRedirect)
		}
	}))
	defer server.Close()
	compressor := &RequestCompressor{encoding: "zstd", minBytes: 1, compress: zstdRequestBody}
	resp, errDo := compressor.Do(server.Client(), newCompressionRequest(t, server.URL+"/redirect", body), body)
	if errDo != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("%v %v", resp, errDo)
	}
	_ = resp.Body.Close()
	if uploads != 2 {
		t.Fatalf("uploads = %d, want 2", uploads)
	}
}

func TestRequestCompressorFreesBodyWhileResponseStreams(t *testing.T) {
	body := []byte(strings.Repeat("compressible input ", 4000))
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		_, _ = io.Copy(io.Discard, req.Body)
		w.(http.Flusher).Flush()
		<-release
	}))
	defer server.Close()
	defer close(release)
	compressor := &RequestCompressor{encoding: "gzip", minBytes: 1, compress: gzipRequestBody}
	req, sent := compressor.compressRequest(newCompressionRequest(t, server.URL, body), body)
	resp, errDo := server.Client().Do(req)
	sent.release()
	if errDo != nil {
		t.Fatal(errDo)
	}
	defer func() { _ = resp.Body.Close() }()
	sent.mu.Lock()
	defer sent.mu.Unlock()
	if sent.data != nil || sent.first.Size() != 0 {
		t.Fatalf("still holding %d and %d bytes", len(sent.data), sent.first.Size())
	}
}

// Header and body must reach the connection in the same pieces as without
// compression.
func TestRequestCompressorKeepsWritePattern(t *testing.T) {
	body := make([]byte, 60000)
	_, _ = rand.New(rand.NewSource(1)).Read(body)
	body = append(body, make([]byte, 60000)...)
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) { _, _ = io.Copy(io.Discard, req.Body) }))
	defer server.Close()
	firstWrite := func(send func(*http.Client) (*http.Response, error)) int {
		conn := &firstWriteConn{}
		client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true, Dial: func(network, addr string) (net.Conn, error) {
			inner, errDial := net.Dial(network, addr)
			conn.Conn = inner
			return conn, errDial
		}}}
		resp, errDo := send(client)
		if errDo != nil {
			t.Fatal(errDo)
		}
		_ = resp.Body.Close()
		return conn.first
	}
	compressor := &RequestCompressor{encoding: "gzip", minBytes: 1, compress: gzipRequestBody}
	plain := firstWrite(func(c *http.Client) (*http.Response, error) {
		return c.Do(newCompressionRequest(t, server.URL, body))
	})
	compressed := firstWrite(func(c *http.Client) (*http.Response, error) {
		return compressor.Do(c, newCompressionRequest(t, server.URL, body), body)
	})
	if plain != compressed {
		t.Fatalf("first write: %d bytes plain, %d compressed", plain, compressed)
	}
}

type firstWriteConn struct {
	net.Conn
	first int
}

func (c *firstWriteConn) Write(p []byte) (int, error) {
	if c.first == 0 {
		c.first = len(p)
	}
	return c.Conn.Write(p)
}

func BenchmarkRequestCompressor(b *testing.B) {
	// Half vocabulary text, half base64-like noise: compresses to about 45%.
	rnd := rand.New(rand.NewSource(1))
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"
	words := strings.Fields("the router sends request body error return func string context upstream client header token model message content tool result")
	var body []byte
	for len(body) < 1_000_000 {
		for range 60 {
			body = append(append(body, words[rnd.Intn(len(words))]...), ' ')
		}
		for range 200 {
			body = append(body, alphabet[rnd.Intn(64)])
		}
	}
	for _, compressor := range []*RequestCompressor{ClaudeRequestGzip, CodexRequestZstd} {
		b.Run(compressor.encoding, func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(body)))
			size := 0
			for b.Loop() {
				size = len(compressor.compress(make([]byte, 0, len(body)/8*5), body))
			}
			b.ReportMetric(100*float64(size)/float64(len(body)), "%size")
		})
	}
}

// Checks the bytes on the connection: Content-Encoding sits between
// Authorization and Content-Type, and nothing else moves.
func TestClaudeRequestGzipHeaderOrderOnWire(t *testing.T) {
	body := []byte(strings.Repeat("compressible input ", 4000))
	names := func(send func(*http.Client, *http.Request) (*http.Response, error)) string {
		listener, errListen := net.Listen("tcp", "127.0.0.1:0")
		if errListen != nil {
			t.Fatal(errListen)
		}
		defer func() { _ = listener.Close() }()
		lines := make(chan string, 1)
		go func() {
			conn, errAccept := listener.Accept()
			if errAccept != nil {
				lines <- ""
				return
			}
			defer func() { _ = conn.Close() }()
			reader, got := bufio.NewReader(conn), []string{}
			length := 0
			for {
				line, errRead := reader.ReadString('\n')
				name, value, found := strings.Cut(strings.TrimSpace(line), ":")
				if errRead != nil || line == "\r\n" {
					break
				}
				if found {
					got = append(got, name)
				}
				if name == "Content-Length" {
					length, _ = strconv.Atoi(strings.TrimSpace(value))
				}
			}
			_, _ = io.CopyN(io.Discard, reader, int64(length))
			_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
			lines <- strings.Join(got, " ")
		}()
		client := &http.Client{Transport: &http.Transport{Dial: func(network, addr string) (net.Conn, error) {
			conn, errDial := net.Dial(network, addr)
			return httpwire.NewOrderedRequestConn(conn, claudeCodeRequestHeaderOrder), errDial
		}}}
		req := newCompressionRequest(t, "http://"+listener.Addr().String()+"/v1/messages", body)
		req.Header = http.Header{
			"Accept": {"application/json"}, "Authorization": {"Bearer test"}, "Content-Type": {"application/json"},
			"User-Agent": {"test"}, "X-Stainless-Lang": {"js"}, "anthropic-version": {"2023-06-01"}, "x-app": {"cli"}, "Accept-Encoding": {"gzip"},
		}
		resp, errDo := send(client, req)
		if errDo != nil {
			t.Fatal(errDo)
		}
		_ = resp.Body.Close()
		return <-lines
	}
	plain := names(func(c *http.Client, req *http.Request) (*http.Response, error) { return c.Do(req) })
	compressed := names(func(c *http.Client, req *http.Request) (*http.Response, error) {
		return ClaudeRequestGzip.Do(c, req, body)
	})
	if want := strings.Replace(plain, "Authorization ", "Authorization Content-Encoding ", 1); compressed != want || compressed == plain {
		t.Fatalf("header order\n got %s\nwant %s", compressed, want)
	}
}

// All encodings share one slot, so compression never takes more than one core.
func TestRequestCompressionRunsOneBodyAtATime(t *testing.T) {
	var running, peak atomic.Int32
	compress := func(dst, body []byte) []byte {
		if now := running.Add(1); now > peak.Load() {
			peak.Store(now)
		}
		for range 100 {
			runtime.Gosched()
		}
		running.Add(-1)
		return append(dst, body[:len(body)/2]...)
	}
	compressors := []*RequestCompressor{
		{encoding: "gzip", minBytes: 1, compress: compress},
		{encoding: "zstd", minBytes: 1, compress: compress},
	}
	var wg sync.WaitGroup
	for i := range 32 {
		wg.Go(func() {
			req, errNew := http.NewRequest(http.MethodPost, "http://127.0.0.1/", nil)
			if errNew != nil {
				t.Error(errNew)
				return
			}
			if compressed, _ := compressors[i%2].compressRequest(req, make([]byte, 64)); compressed == nil {
				t.Error("body was not compressed")
			}
		})
	}
	wg.Wait()
	if got := peak.Load(); got != 1 {
		t.Fatalf("bodies compressed at the same time = %d, want 1", got)
	}
}
