//go:build loadtest

package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/klauspost/compress/zstd"
)

// fakeHosts resolve to loopback inside the namespace. The router therefore uses
// its unchanged first-party path: https, port 443, its own TLS fingerprint.
var fakeHosts = []string{"api.anthropic.com", "platform.claude.com", "console.anthropic.com", "chatgpt.com", "auth.openai.com"}

// record is one request as seen by the client and by the mock upstream. Both
// run in this process, so all times come from one clock.
type record struct {
	size, upstreamSize      int       // plain body bytes: sent by the client, received by the upstream
	wireSize                int       // upstream body bytes as they travelled
	sent                    time.Time // client finished sending the body
	upHead, upFirst, upLast time.Time // upstream got the header, first and last body byte
	upReply, reply, done    time.Time // upstream wrote, client got the first event; client finished
	status                  int
	account, err            string
}

type ledger struct {
	mu   sync.Mutex
	all  []*record
	mark map[string]*record
}

func (l *ledger) open(mark string, size int) *record {
	r := &record{size: size}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.mark[mark] = r
	l.all = append(l.all, r)
	return r
}

func (l *ledger) set(f func()) { l.mu.Lock(); f(); l.mu.Unlock() }

// answered counts all requests that got a complete answer.
func (l *ledger) answered() (n int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, r := range l.all {
		if r.status == http.StatusOK && r.err == "" {
			n++
		}
	}
	return n
}

// line is an upstream link shared by all requests (0 = unlimited).
type line struct {
	mu    sync.Mutex
	bytes float64 // per second
	free  time.Time
}

func (l *line) take(n int) {
	if l.bytes == 0 {
		return
	}
	l.mu.Lock()
	now := time.Now()
	if l.free.Before(now) {
		l.free = now
	}
	l.free = l.free.Add(time.Duration(float64(n) / l.bytes * 1e9))
	wait := l.free.Sub(now)
	l.mu.Unlock()
	time.Sleep(wait)
}

type upstream struct {
	opt      *options
	ledger   *ledger
	line     line
	replies  [][][]byte
	next     atomic.Uint64
	received atomic.Int64
	conns    atomic.Int64
	mu       sync.Mutex
	paths    map[string]int
}

// reply renders one gzip event stream, split at its flush points. Rendering
// once keeps compression out of the generator's CPU time.
func reply(c *corpus, events int) [][]byte {
	var buf bytes.Buffer
	var out [][]byte
	zw := gzip.NewWriter(&buf)
	send := func(name, data string) {
		_, _ = fmt.Fprintf(zw, "event: %s\ndata: %s\n\n", name, data)
		_ = zw.Flush()
		out = append(out, bytes.Clone(buf.Bytes()))
		buf.Reset()
	}
	str := func(s string) string { return string(quote(nil, s)) }
	send("message_start", `{"type":"message_start","message":{"model":"claude-opus-5-6","id":"msg_01`+c.hex(22)+`","type":"message","role":"assistant","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":2,"cache_creation_input_tokens":2992,"cache_read_input_tokens":164813,"cache_creation":{"ephemeral_5m_input_tokens":2992,"ephemeral_1h_input_tokens":0},"output_tokens":8,"service_tier":"standard"}}}`)
	send("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}`)
	send("ping", `{"type":"ping"}`)
	for i := 0; i < events/3; i++ {
		send("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":`+str(c.word()+" "+c.word())+`}}`)
	}
	send("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"`+c.signature()+`"}}`)
	send("content_block_stop", `{"type":"content_block_stop","index":0}`)
	send("content_block_start", `{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"toolu_01`+c.hex(22)+`","name":"Bash","input":{}}}`)
	for i := 0; i < events*2/3; i++ {
		part := c.word() + " " + c.word() + " " + c.word()
		if i == 0 {
			part = `{"command":"` + part
		} else if i == events*2/3-1 {
			part += `"}`
		}
		send("content_block_delta", `{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":`+str(part)+`}}`)
	}
	send("content_block_stop", `{"type":"content_block_stop","index":1}`)
	send("message_delta", `{"type":"message_delta","delta":{"stop_reason":"tool_use","stop_sequence":null},"usage":{"input_tokens":2,"cache_creation_input_tokens":2992,"cache_read_input_tokens":164813,"output_tokens":830}}`)
	_, _ = io.WriteString(zw, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	_ = zw.Close()
	return append(out, bytes.Clone(buf.Bytes()))
}

var readBuffers = sync.Pool{New: func() any { b := make([]byte, 64<<10); return &b }}

func (u *upstream) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	head := time.Now()
	u.mu.Lock()
	u.paths[req.Method+" "+req.Host+req.URL.Path]++
	u.mu.Unlock()
	reset := time.Now().Add(80 * time.Hour).Truncate(time.Hour)
	account := strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer sk-ant-oat01-loadtest-")
	switch {
	case req.Method == http.MethodPost && req.URL.Path == "/v1/messages":
		u.messages(w, req, head, account, reset)
	case req.URL.Path == "/api/oauth/usage":
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"five_hour":null,"seven_day":{"utilization":5,"resets_at":%q},"limits":[],"cedar_ember":{"eligible":false,"at_limit":false,"exhausted":[],"grants":[]}}`, reset.UTC().Format(time.RFC3339))
	case req.URL.Path == "/api/oauth/profile":
		w.Header().Set("Content-Type", "application/json")
		id := accountUUID(account)
		_, _ = fmt.Fprintf(w, `{"account":{"uuid":%q,"email":"%s@example.invalid"},"organization":{"uuid":%q,"name":"Load test"}}`, id, account, id)
	default:
		_, _ = io.Copy(io.Discard, req.Body)
		http.Error(w, `{"type":"error","error":{"type":"not_found_error","message":"load test"}}`, http.StatusNotFound)
	}
}

func accountUUID(account string) string { return "00000000-0000-4000-a000-00000000000" + account }

// wireBody passes a body through the shared line as it arrives, still encoded.
type wireBody struct {
	u     *upstream
	body  io.Reader
	total int
	first time.Time
}

func (b *wireBody) Read(p []byte) (int, error) {
	n, err := b.body.Read(p)
	if n > 0 {
		if b.first.IsZero() {
			b.first = time.Now()
		}
		b.total += n
		b.u.received.Add(int64(n))
		b.u.line.take(n)
	}
	return n, err
}

// zstdDecoders keeps the decoder's buffers out of the generator's memory.
var zstdDecoders = sync.Pool{New: func() any {
	d, err := zstd.NewReader(nil, zstd.WithDecoderConcurrency(1))
	if err != nil {
		panic(err)
	}
	return d
}}

// messages reads the whole body and remembers only its last mark.
func (u *upstream) messages(w http.ResponseWriter, req *http.Request, head time.Time, account string, reset time.Time) {
	pooled := readBuffers.Get().(*[]byte)
	buf := *pooled
	keep, total := 0, 0
	mark := make([]byte, 0, markLen)
	wire := &wireBody{u: u, body: req.Body}
	plain, errDecode := io.Reader(wire), error(nil)
	switch encoding := req.Header.Get("Content-Encoding"); encoding {
	case "":
	case "gzip":
		plain, errDecode = gzip.NewReader(bufio.NewReaderSize(wire, 64<<10))
	case "zstd":
		decoder := zstdDecoders.Get().(*zstd.Decoder)
		defer func() { _ = decoder.Reset(nil); zstdDecoders.Put(decoder) }()
		plain, errDecode = decoder, decoder.Reset(wire)
	default:
		errDecode = fmt.Errorf("unknown encoding %q", encoding)
	}
	for errDecode == nil {
		var n int
		n, errDecode = plain.Read(buf[keep:])
		if n > 0 {
			total += n
			window := buf[:keep+n]
			if i := bytes.LastIndex(window, []byte(markPrefix)); i >= 0 && len(window)-i >= markLen {
				mark = append(mark[:0], window[i:i+markLen]...)
			}
			keep = copy(buf, window[max(0, len(window)-markLen):])
		}
	}
	if errDecode != io.EOF {
		readBuffers.Put(pooled)
		http.Error(w, `{"type":"error","error":{"type":"invalid_request_error","message":"load test: unreadable body"}}`, http.StatusBadRequest)
		return
	}
	last := time.Now()
	readBuffers.Put(pooled)
	var r *record
	u.ledger.set(func() {
		if r = u.ledger.mark[string(mark)]; r != nil {
			r.upHead, r.upFirst, r.upLast, r.account = head, wire.first, last, account
			r.upstreamSize, r.wireSize = total, wire.total
		}
	})

	id := u.next.Add(1)
	h := w.Header()
	h.Set("Content-Type", "text/event-stream; charset=utf-8")
	h.Set("Content-Encoding", "gzip")
	h.Set("Cache-Control", "no-cache")
	h.Set("Request-Id", fmt.Sprintf("req_loadtest%010d", id))
	h.Set("Anthropic-Organization-Id", accountUUID(account))
	for k, v := range map[string]string{"7d-Reset": strconv.FormatInt(reset.Unix(), 10), "7d-Status": "allowed", "7d-Utilization": "0.05", "Reset": strconv.FormatInt(reset.Unix(), 10), "Status": "allowed", "Representative-Claim": "seven_day"} {
		h.Set("Anthropic-Ratelimit-Unified-"+k, v)
	}
	if !pauseFor(req, u.opt.ttft) {
		return
	}
	events := u.replies[id%uint64(len(u.replies))]
	gap := u.opt.stream / time.Duration(len(events))
	for i, event := range events {
		if _, err := w.Write(event); err != nil {
			return
		}
		w.(http.Flusher).Flush()
		if i == 0 && r != nil {
			u.ledger.set(func() { r.upReply = time.Now() })
		}
		if i < len(events)-1 && !pauseFor(req, gap) {
			return
		}
	}
}

func pauseFor(req *http.Request, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-req.Context().Done():
		return false
	}
}

// listen serves HTTPS on 127.0.0.1:443 and writes the CA file the router trusts.
func (u *upstream) listen(caFile string) error {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	ca := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "router load test"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(48 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, DNSNames: fakeHosts,
	}
	der, err := x509.CreateCertificate(rand.Reader, ca, ca, &key.PublicKey, key)
	if err != nil {
		return err
	}
	if err = os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		return err
	}
	ln, err := net.Listen("tcp", "127.0.0.1:443")
	if err != nil {
		return err
	}
	srv := &http.Server{
		Handler:   u,
		ErrorLog:  log.New(io.Discard, "", 0),
		TLSConfig: &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}, NextProtos: []string{"http/1.1"}},
		ConnState: func(conn net.Conn, state http.ConnState) {
			if state != http.StateNew {
				return
			}
			u.conns.Add(1)
			if tcp, ok := conn.(*tls.Conn); ok && u.line.bytes > 0 {
				if raw, okRaw := tcp.NetConn().(*net.TCPConn); okRaw {
					_ = raw.SetReadBuffer(64 << 10) // let the slow line push back
				}
			}
		},
	}
	go func() { _ = srv.ServeTLS(ln, "", "") }()
	return nil
}
