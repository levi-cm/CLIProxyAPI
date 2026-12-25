package auth

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"weak"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// boundSessions lists the sessions of a selector with their accounts.
func boundSessions(s *SessionAffinitySelector) map[string]string {
	s.cache.mu.RLock()
	defer s.cache.mu.RUnlock()
	bound := make(map[string]string, len(s.cache.entries))
	for key, entry := range s.cache.entries {
		bound[key] = entry.authID
	}
	return bound
}

func TestReleasedStreamRequestKeepsSessionAffinity(t *testing.T) {
	const conversation = `"input":[{"role":"user","content":"first"},{"role":"assistant","content":"answer"},{"role":"user","content":"next"}]`
	requests := map[string]struct {
		headers  http.Header
		body     string
		metadata map[string]any
		released bool
	}{
		"codex header":         {headers: http.Header{"Session-Id": {"s1"}}, body: `{` + conversation + `}`, released: true},
		"codex thread in body": {headers: http.Header{"Session-Id": {"s1"}}, body: `{"thread_id":"t1",` + conversation + `}`, released: true},
		"codex subagent":       {headers: http.Header{"Session-Id": {"s1"}, "Thread-Id": {"t1"}, "X-Codex-Parent-Thread-Id": {"p1"}, "X-Openai-Subagent": {"review"}}, body: `{` + conversation + `}`, released: true},
		"claude header":        {headers: http.Header{"X-Claude-Code-Session-Id": {"c1"}}, body: `{"metadata":{"agent_id":"a1"},` + conversation + `}`, released: true},
		"claude user id":       {body: `{"metadata":{"user_id":"{\"session_id\":\"11111111-2222-3333-4444-555555555555\"}"},` + conversation + `}`, released: true},
		"body fork":            {body: `{"session_id":"child","forked_from_id":"parent",` + conversation + `}`, released: true},
		"body parent":          {body: `{"metadata":{"session_id":"child","parent_session_id":"parent"},` + conversation + `}`, released: true},
		"prompt cache key":     {body: `{"prompt_cache_key":"key","conversation":{"id":"conv"},` + conversation + `}`, released: true},
		"nested request":       {body: `{"request":{"session_id":"nested",` + conversation + `}}`, released: true},
		"execution session":    {body: `{` + conversation + `}`, metadata: map[string]any{cliproxyexecutor.ExecutionSessionMetadataKey: "e1"}, released: true},
		"no identity":          {body: `{` + conversation + `}`},
		"invalid body":         {body: `{"input":`},
	}
	failures := map[string]*Error{"success": nil, "quota": {HTTPStatus: 429, Message: "limit"}, "request": {HTTPStatus: 400, Message: "bad"}}
	for name, request := range requests {
		for outcome, failure := range failures {
			t.Run(name+"/"+outcome, func(t *testing.T) {
				var bound [2]map[string]string
				var metadata [2]map[string]any
				for i, release := range []bool{false, true} {
					selector := NewSessionAffinitySelector(nil)
					defer selector.Stop()
					m := NewManager(nil, selector, nil)
					auths := []*Auth{{ID: "a", Provider: "codex", Status: StatusActive}, {ID: "b", Provider: "codex", Status: StatusActive}}
					opts := cliproxyexecutor.Options{Headers: request.headers, OriginalRequest: []byte(request.body), SourceFormat: sdktranslator.FormatOpenAIResponse, Metadata: maps.Clone(request.metadata)}
					if opts.Metadata == nil {
						opts.Metadata = map[string]any{}
					}
					picked, errPick := selector.Pick(t.Context(), "codex", "m", opts, auths)
					if errPick != nil {
						t.Fatal(errPick)
					}
					result := Result{AuthID: picked.ID, Provider: "codex", Model: "m", Success: failure == nil, Error: failure, Options: opts}
					if release {
						before := maps.Clone(opts.Metadata)
						result.Options, result.session = m.releaseStreamRequest(opts)
						if released := result.session != nil; released != request.released || released != (result.Options.OriginalRequest == nil) {
							t.Fatalf("released = %v, want %v", released, request.released)
						}
						if string(opts.OriginalRequest) != request.body {
							t.Fatal("the caller lost its request")
						}
						if !reflect.DeepEqual(before, opts.Metadata) {
							t.Fatalf("metadata changed before the result: %v, was %v", opts.Metadata, before)
						}
					}
					selector.OnResult(result)
					bound[i], metadata[i] = boundSessions(selector), result.Options.Metadata
				}
				if !reflect.DeepEqual(bound[0], bound[1]) {
					t.Errorf("bindings differ: complete %v, released %v", bound[0], bound[1])
				}
				delete(metadata[0], cliproxyexecutor.LCPAccessGenerationMetadataKey)
				delete(metadata[1], cliproxyexecutor.LCPAccessGenerationMetadataKey)
				if fmt.Sprint(metadata[0]) != fmt.Sprint(metadata[1]) {
					t.Errorf("metadata differs:\n%v\n%v", metadata[0], metadata[1])
				}
			})
		}
	}
}

type customSelector struct{ RoundRobinSelector }

func TestStreamRequestIsKeptForOtherConsumers(t *testing.T) {
	opts := cliproxyexecutor.Options{Headers: http.Header{"Session-Id": {"s1"}}, OriginalRequest: []byte(`{"input":"x"}`)}
	policy := func(fallback, disabled Selector) Selector {
		s := NewEarliestDeadlineSelector(nil, fallback)
		if disabled != nil {
			s.SetDisabledFallback(disabled)
		}
		return s
	}
	for name, test := range map[string]struct {
		manager  *Manager
		released bool
	}{
		"built-in selector":       {NewManager(nil, nil, nil), true},
		"account policy":          {NewManager(nil, policy(nil, nil), nil), true},
		"account policy affinity": {NewManager(nil, policy(nil, NewSessionAffinitySelector(nil)), nil), true},
		"policy over custom":      {NewManager(nil, policy(&customSelector{}, nil), nil), false},
		"policy disabled custom":  {NewManager(nil, policy(nil, &customSelector{}), nil), false},
		"custom selector":         {NewManager(nil, &customSelector{}, nil), false},
		"hook":                    {NewManager(nil, nil, &captureResultHook{}), false},
	} {
		t.Run(name, func(t *testing.T) {
			if _, session := test.manager.releaseStreamRequest(opts); (session != nil) != test.released {
				t.Errorf("released = %v, want %v", session != nil, test.released)
			}
			test.manager.SetResultPolicy(ResultPolicyFunc(func(_ context.Context, result Result) Result { return result }))
			if kept, session := test.manager.releaseStreamRequest(opts); session != nil || kept.OriginalRequest == nil {
				t.Error("a result policy must see the request")
			}
		})
	}
}

func TestOpenStreamDoesNotHoldItsRequest(t *testing.T) {
	m := NewManager(nil, NewEarliestDeadlineSelector(nil, nil), nil)
	credential, errRegister := m.Register(t.Context(), &Auth{ID: t.Name(), Provider: "codex", Status: StatusActive})
	if errRegister != nil {
		t.Fatal(errRegister)
	}
	remaining := make(chan cliproxyexecutor.StreamChunk)
	open := func(ephemeral bool) (weak.Pointer[byte], *cliproxyexecutor.StreamResult) {
		body := []byte(`{"input":"` + strings.Repeat("x", 1<<20) + `"}`)
		opts := cliproxyexecutor.Options{Headers: http.Header{"Session-Id": {"s1"}}, OriginalRequest: body, Metadata: map[string]any{}}
		return weak.Make(&body[0]), m.wrapStreamResult(t.Context(), credential, "codex", "m", "m", nil, nil, remaining, OAuthModelAliasResult{}, ephemeral, opts, 1)
	}
	request, stream := open(false)
	home, homeStream := open(true)
	runtime.GC()
	runtime.GC()
	if request.Value() != nil {
		t.Error("the open stream still holds its request")
	}
	if home.Value() == nil {
		t.Error("a Home result needs the complete request")
	}
	close(remaining)
	for range stream.Chunks {
	}
	for range homeStream.Chunks {
	}
}
