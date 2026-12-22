//go:build linux

package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func reply(code int, body string) *http.Response {
	return &http.Response{StatusCode: code, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}
}

const contributor = `{"id":"beam-contributor","type":"chat","cost":{"text":{"input":{"price":0,"cache":{"read":0}},"output":{"price":0}}},"go":{"monthly_usage":null,"training":true,"zdr":false,"limited_regions":true},"api":{"chat-completions":{"base_url":"https://opencode.ai/inference/go/openai/v1"}}}`

var subq = strings.NewReplacer("beam-contributor", "subq-savant-1.4-free", "chat-completions", "responses", `"training":true`, `"training":false`).Replace(contributor)

func list(rows ...string) string { return `{"object":"list","data":[` + strings.Join(rows, ",") + `]}` }
func fixture(t *testing.T, transport roundTrip) *gateway {
	t.Helper()
	g := &gateway{clientKey: "fixture", upstreamKey: "server", now: func() time.Time { return time.Unix(1000, 0) }, slots: make(chan struct{}, 4)}
	g.transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		if r.Method != "GET" || r.URL.String() != catalogURL || r.Header.Get("Authorization") != "Bearer server" {
			t.Error("wrong discovery route or auth")
		}
		return reply(200, list(contributor, subq)), nil
	})
	if !g.refresh(context.Background()) {
		t.Fatal("failed to seed")
	}
	g.transport = transport
	return g
}

func TestCatalogExclusion(t *testing.T) {
	for _, pair := range [][2]string{
		{`"monthly_usage":null`, `"monthly_usage":{}`}, {`"monthly_usage":null,`, ""}, {`"training":true,`, ""},
		{`"price":0`, `"price":0.001`}, {`"price":0`, `"price":1e-999`}, {`"price":0`, `"price":null`},
		{`"price":0`, `"Price":0`}, {`"read":0`, `"read":1`}, {`"cost":{`, `"cost":{"other":1,`},
		{"go/openai", "openai"}, {"chat-completions", "messages"}, {`"type":"chat"`, `"type":"embedding"`},
	} {
		row := strings.Replace(contributor, pair[0], pair[1], 1)
		models, _, err := parseCatalog(strings.NewReader(list(row)))
		if err != nil || len(models) != 0 {
			t.Errorf("%v should exclude, got %v %v", pair, models, err)
		}
	}
	for _, raw := range []string{list(contributor, contributor), list(strings.Replace(contributor, `"id":`, `"id":"paid","id":`, 1)), list() + "{}", `{"object":"list","data":null}`, `{}`} {
		if _, _, err := parseCatalog(strings.NewReader(raw)); err == nil {
			t.Error("accepted invalid catalog")
		}
	}
}

func TestRefreshAdmission(t *testing.T) {
	data := list()
	g := fixture(t, func(r *http.Request) (*http.Response, error) { return reply(200, data), nil })
	now := g.now()
	g.now = func() time.Time { return now }
	refresh := func() {
		t.Helper()
		if !g.refresh(context.Background()) {
			t.Fatal("refresh")
		}
	}
	if g.catalog.admit(now, "beam-contributor", chat) != 200 {
		t.Fatal("contributor filtered")
	}
	refresh()
	if models, ok := g.catalog.list(now); !ok || len(models) != 0 {
		t.Fatal("empty result")
	}
	data = list(strings.Replace(contributor, "beam-contributor", "new-model", 1))
	refresh()
	if g.catalog.admit(now, "new-model", chat) != 200 {
		t.Fatal("new model missing")
	}
	data = strings.Replace(data, `"price":0`, `"price":3`, 1)
	refresh()
	if g.catalog.admit(now, "new-model", chat) != 404 {
		t.Fatal("repriced model admitted")
	}
	data = list(subq)
	refresh()
	now = now.Add(maxAge)
	if _, ok := g.catalog.list(now); ok || g.catalog.admit(now, "subq-savant-1.4-free", responses) != 503 {
		t.Fatal("stale catalog")
	}
	refresh()
	g.transport = roundTrip(func(*http.Request) (*http.Response, error) { return nil, fmt.Errorf("offline") })
	if g.refresh(context.Background()) || g.catalog.admit(now, "subq-savant-1.4-free", responses) != 503 {
		t.Fatal("catalog outage")
	}
}
