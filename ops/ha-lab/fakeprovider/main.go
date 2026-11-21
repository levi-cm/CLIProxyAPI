package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	defaultTokens = 8
	defaultDelay  = 50 * time.Millisecond
)

type object = map[string]any

type arrival struct {
	AtUnixNS int64  `json:"at_unix_ns"`
	SourceIP string `json:"source_ip"`
	Key      string `json:"key"`
	Path     string `json:"path"`
}

type counters struct {
	ByKey    map[string]uint64       `json:"by_key"`
	BySource map[string]arrivalCount `json:"by_source_ip"`
	InFlight uint64                  `json:"in_flight"`
	Epoch    uint64                  `json:"epoch"`
}

type arrivalCount struct {
	Requests uint64  `json:"requests"`
	InFlight uint64  `json:"in_flight"`
	Last     arrival `json:"last"`
}

type provider struct {
	mu   sync.Mutex
	data counters
	next uint64
	now  func() time.Time
	wait func(context.Context, time.Duration) bool
}

func newProvider() *provider {
	return &provider{
		data: counters{ByKey: make(map[string]uint64), BySource: make(map[string]arrivalCount)},
		now:  time.Now, wait: waitToken,
	}
}

func (p *provider) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/models", p.track(p.models))
	mux.HandleFunc("POST /v1/chat/completions", p.track(p.complete))
	mux.HandleFunc("POST /v1/responses", p.track(p.complete))
	mux.HandleFunc("GET /_fake/counters", p.snapshot)
	mux.HandleFunc("POST /_fake/reset", p.reset)
	return mux
}

type requestInfo struct {
	id, key, source string
	at              time.Time
}

func apiKey(r *http.Request) string {
	scheme, value, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	if ok && strings.EqualFold(scheme, "bearer") {
		return strings.TrimSpace(value)
	}
	return ""
}

func (p *provider) track(next func(http.ResponseWriter, *http.Request, requestInfo)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		key := apiKey(r)
		w.Header().Set("X-Fake-Key", key)
		source, _, err := net.SplitHostPort(r.RemoteAddr)
		if err != nil {
			source = r.RemoteAddr
		}

		p.mu.Lock()
		now := p.now()
		p.next++
		id := strconv.FormatUint(p.next, 10)
		p.data.ByKey[key]++
		p.data.InFlight++
		entry := p.data.BySource[source]
		entry.Requests++
		entry.InFlight++
		entry.Last = arrival{AtUnixNS: now.UnixNano(), SourceIP: source, Key: key, Path: r.URL.Path}
		p.data.BySource[source] = entry
		p.mu.Unlock()

		defer func() {
			p.mu.Lock()
			p.data.InFlight--
			entry := p.data.BySource[source]
			entry.InFlight--
			p.data.BySource[source] = entry
			p.mu.Unlock()
		}()
		next(w, r, requestInfo{id: id, key: key, source: source, at: now})
	}
}

func (p *provider) snapshot(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	data := counters{
		ByKey:    make(map[string]uint64, len(p.data.ByKey)),
		BySource: make(map[string]arrivalCount, len(p.data.BySource)),
		InFlight: p.data.InFlight, Epoch: p.data.Epoch,
	}
	for key, count := range p.data.ByKey {
		data.ByKey[key] = count
	}
	for source, entry := range p.data.BySource {
		data.BySource[source] = entry
	}
	p.mu.Unlock()

	key := apiKey(r)
	w.Header().Set("X-Fake-Key", key)
	writeJSON(w, http.StatusOK, object{"fake_key": key, "by_key": data.ByKey,
		"by_source_ip": data.BySource, "in_flight": data.InFlight, "epoch": data.Epoch})
}

func (p *provider) reset(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	p.data.Epoch++
	clear(p.data.ByKey)
	for source, entry := range p.data.BySource {
		if entry.InFlight == 0 {
			delete(p.data.BySource, source)
		} else {
			p.data.BySource[source] = arrivalCount{InFlight: entry.InFlight}
		}
	}
	epoch := p.data.Epoch
	p.mu.Unlock()

	key := apiKey(r)
	w.Header().Set("X-Fake-Key", key)
	writeJSON(w, http.StatusOK, object{"fake_key": key, "epoch": epoch})
}

func (p *provider) models(w http.ResponseWriter, _ *http.Request, req requestInfo) {
	writeJSON(w, http.StatusOK, object{
		"object": "list", "fake_key": req.key, "fake_source": req.source,
		"data": []object{
			{"id": "fake-small", "object": "model", "created": 0, "owned_by": "fixture"},
			{"id": "fake-large", "object": "model", "created": 0, "owned_by": "fixture"},
		},
	})
}

type completion struct {
	Model               string `json:"model"`
	Stream              bool   `json:"stream"`
	MaxTokens           *int   `json:"max_tokens"`
	MaxCompletionTokens *int   `json:"max_completion_tokens"`
	MaxOutputTokens     *int   `json:"max_output_tokens"`
}

func (c completion) length() int {
	for _, limit := range []*int{c.MaxOutputTokens, c.MaxCompletionTokens, c.MaxTokens} {
		if limit != nil {
			return *limit
		}
	}
	return defaultTokens
}

func (p *provider) complete(w http.ResponseWriter, r *http.Request, req requestInfo) {
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	var spec completion
	if err := decoder.Decode(&spec); err != nil || decoder.Decode(new(any)) != io.EOF {
		writeRequestError(w, req, "expected a JSON request object")
		return
	}
	tokens := spec.length()
	if spec.Model == "" || tokens < 1 || tokens > 4096 {
		writeRequestError(w, req, "model is required and token length must be between 1 and 4096")
		return
	}
	delay := defaultDelay
	if value := r.Header.Get("X-Fake-Delay-Ms"); value != "" {
		ms, err := strconv.Atoi(value)
		if err != nil || ms < 0 || ms > 60000 {
			writeRequestError(w, req, "X-Fake-Delay-Ms must be between 0 and 60000")
			return
		}
		delay = time.Duration(ms) * time.Millisecond
	}

	answer := answer{req: req, model: spec.Model, tokens: tokens}
	responses := r.URL.Path == "/v1/responses"
	if spec.Stream {
		stream, err := startStream(w)
		if err != nil {
			writeRequestError(w, req, "streaming is unavailable")
			return
		}
		if responses {
			p.streamResponses(r.Context(), stream, answer, delay)
		} else {
			p.streamChat(r.Context(), stream, answer, delay)
		}
		return
	}
	for range tokens {
		if !p.wait(r.Context(), delay) {
			return
		}
	}
	if responses {
		writeJSON(w, http.StatusOK, answer.response("completed", []object{answer.item("completed", []object{textPart(answer.text())})}))
	} else {
		body := answer.chat("chat.completion", object{"role": "assistant", "content": answer.text()}, "message", "stop")
		body["usage"] = answer.chatUsage()
		writeJSON(w, http.StatusOK, body)
	}
}

func waitToken(ctx context.Context, delay time.Duration) bool {
	if delay == 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return ctx.Err() == nil
	case <-ctx.Done():
		return false
	}
}

func writeJSON(w http.ResponseWriter, code int, data object) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(data)
}

func writeRequestError(w http.ResponseWriter, req requestInfo, message string) {
	writeJSON(w, http.StatusBadRequest, object{
		"fake_key": req.key, "fake_source": req.source,
		"error": object{"message": message, "type": "invalid_request_error"},
	})
}

func main() {
	listen := flag.String("listen", ":8080", "HTTP listen address")
	flag.Parse()
	server := &http.Server{Addr: *listen, Handler: newProvider().handler(), ReadHeaderTimeout: 5 * time.Second}
	if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Printf("serve fake provider: %v", err)
		os.Exit(1)
	}
}
