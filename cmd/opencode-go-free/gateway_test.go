//go:build linux

package main

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const prompt = `{"model":"beam-contributor","stream":true,"messages":[],"tools":[{"type":"function","function":{"name":"run"}}]}`

func request(g *gateway, path, body string, keys ...string) *httptest.ResponseRecorder {
	method := "POST"
	if body == "" {
		method = "GET"
	}
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	for _, k := range keys {
		r.Header.Add("Authorization", "Bearer "+k)
	}
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-Api-Key", "irrelevant")
	r.Header.Set("X-Opencode-Session", "stable")
	w := httptest.NewRecorder()
	g.ServeHTTP(w, r)
	return w
}

func TestRejectBeforeUpstream(t *testing.T) {
	g := fixture(t, func(*http.Request) (*http.Response, error) { t.Fatal("unexpected inference"); return nil, nil })
	for _, keys := range [][]string{nil, {"wrong"}, {"server"}, {"fixture", "fixture"}} {
		for _, path := range []string{"/v1/models", chat} {
			if request(g, path, "", keys...).Code != 401 {
				t.Errorf("auth on %s", path)
			}
		}
	}
	for _, tc := range []struct {
		path, body string
		status     int
	}{
		{responses, prompt, 400}, {chat, `{"model":"regular-free"}`, 404}, {chat, `{"model":"opencode-go/beam-contributor"}`, 404},
		{chat, `{"model":"beam-contributor","model":"metered"}`, 400}, {chat, `{"model":"beam-contributor","mod\u0065l":"paid"}`, 400},
		{chat, `{"model":"beam-contributor","Model":"paid"}`, 400}, {chat, `{"model":"beam-contributor","models":["paid"]}`, 400},
		{chat, `{"model":"beam-contributor","tools":[{"type":"web_search"}]}`, 400},
		{chat, `{"model":"beam-contributor","tools":[{"type":"function","type":"web_search"}]}`, 400},
		{chat + "?model=other", prompt, 400}, {"/v1/messages", prompt, 404}, {"/v0/management", "", 404},
		{chat, strings.Repeat("x", (4<<20)+1), 413},
	} {
		if w := request(g, tc.path, tc.body, "fixture"); w.Code != tc.status {
			t.Errorf("%s got %d expected %d", tc.path, w.Code, tc.status)
		}
	}
}

func TestNativeProtocols(t *testing.T) {
	for _, path := range []string{chat, responses} {
		body := prompt
		if path == responses {
			body = `{"model":"subq-savant-1.4-free","input":"next","previous_response_id":"prior"}`
		}
		g := fixture(t, func(r *http.Request) (*http.Response, error) {
			sent, _ := io.ReadAll(r.Body)
			if string(sent) != body || r.URL.String() != inferenceBase+strings.TrimPrefix(path, "/v1") || r.Header.Get("Authorization") != "Bearer server" || r.Header.Get("X-Api-Key") != "" || r.Header.Get("X-Opencode-Session") != "stable" {
				t.Error("wrong wire request")
			}
			return reply(200, `{"ok":true}`), nil
		})
		w := request(g, "/v1/models", "", "fixture")
		if w.Code != 200 || !strings.Contains(w.Body.String(), `"training":true`) || !strings.Contains(w.Body.String(), "subq-savant-1.4-free") {
			t.Fatal("discovery")
		}
		for range 2 {
			w = request(g, path, body, "fixture")
			if w.Code != 200 || w.Body.String() != `{"ok":true}` {
				t.Fatal("inference")
			}
		}
	}
}

func TestFailureAndCooldown(t *testing.T) {
	for _, code := range []int{302, 401, 402, 403, 404, 410, 429, 500} {
		calls := 0
		g := fixture(t, func(r *http.Request) (*http.Response, error) {
			calls++
			resp := reply(code, "private")
			resp.Header.Set("Retry-After", "90")
			resp.Header.Set("Location", "https://example.invalid")
			return resp, nil
		})
		w := request(g, chat, prompt, "fixture")
		if calls != 1 || strings.Contains(w.Body.String(), "private") || w.Header().Get("Location") != "" || w.Header().Get("Retry-After") != "90" || (w.Code != code && code != 302) || (code == 302 && w.Code != 502) {
			t.Errorf("failure %d", code)
		}
		switch code {
		case 401, 402:
			if request(g, "/v1/models", "", "fixture").Code != 503 {
				t.Fatal("credential denial")
			}
		case 403, 404, 410, 429:
			if strings.Contains(request(g, "/v1/models", "", "fixture").Body.String(), "beam") || request(g, chat, prompt, "fixture").Code != 404 || calls != 1 {
				t.Fatal("cooldown ignored")
			}
			if g.catalog.admit(g.now().Add(90*time.Second), "beam-contributor", chat) != 200 {
				t.Fatal("cooldown expiry")
			}
		}
	}
}

func privateDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "gofree-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func TestPrivateSocketAndKeys(t *testing.T) {
	dir := privateDir(t)
	key := filepath.Join(dir, "client.key")
	if err := os.WriteFile(key, []byte(strings.Repeat("k", 32)), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := readKey(key); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(key, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := readKey(key); err == nil {
		t.Fatal("accepted readable key")
	}
	if err := os.Chmod(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if _, err := listenPrivate(dir); err == nil {
		t.Fatal("public directory")
	}
}

func TestUnixStreamingCancellation(t *testing.T) {
	for _, path := range []string{chat, responses} {
		ln, err := listenPrivate(privateDir(t))
		if err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(ln.Addr().String())
		if err != nil || info.Mode().Perm() != 0600 || ln.Addr().Network() != "unix" {
			t.Fatal("socket privacy")
		}
		stopped := make(chan struct{})
		g := fixture(t, func(r *http.Request) (*http.Response, error) {
			rd, wr := io.Pipe()
			go func() {
				defer close(stopped)
				defer wr.Close()
				_, _ = io.WriteString(wr, "data: first\n\n")
				<-r.Context().Done()
			}()
			resp := reply(200, "")
			resp.Body = rd
			resp.Header.Set("Content-Type", "text/event-stream")
			return resp, nil
		})
		srv := &http.Server{Handler: g}
		go func() { _ = srv.Serve(ln) }()
		tr := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", ln.Addr().String())
		}}
		body := prompt
		if path == responses {
			body = `{"model":"subq-savant-1.4-free","stream":true}`
		}
		req, _ := http.NewRequest("POST", "http://fixture"+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer fixture")
		resp, err := tr.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		line, err := bufio.NewReader(resp.Body).ReadString('\n')
		if err != nil || line != "data: first\n" {
			t.Fatal("first SSE event")
		}
		_ = resp.Body.Close()
		<-stopped
		_ = srv.Close()
	}
}

func TestRefreshWhileServing(t *testing.T) {
	g := fixture(t, func(r *http.Request) (*http.Response, error) {
		if r.Method == "GET" {
			return reply(200, list(contributor, subq)), nil
		}
		return reply(200, "{}"), nil
	})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 20 {
			g.refresh(context.Background())
		}
	}()
	for range 30 {
		if request(g, "/v1/models", "", "fixture").Code != 200 || request(g, chat, prompt, "fixture").Code != 200 {
			t.Fatal("valid snapshot lost during refresh")
		}
	}
	<-done
	for range cap(g.slots) {
		g.slots <- struct{}{}
	}
	if request(g, chat, prompt, "fixture").Code != 429 {
		t.Fatal("concurrency bound")
	}
}

func TestFunctionToolBounds(t *testing.T) {
	if functionTools([]byte("null")) || functionTools([]byte("["+strings.Repeat(`{"type":"function"},`, 256)+`{"type":"function"}]`)) {
		t.Fatal("invalid tools accepted")
	}
}
