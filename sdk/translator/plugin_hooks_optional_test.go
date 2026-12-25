package translator

import (
	"context"
	"reflect"
	"testing"
)

// optionalFakeHooks reports the hooks named in active as provided.
type optionalFakeHooks struct {
	fakePluginHooks
	active map[string]bool
}

func (h *optionalFakeHooks) HasRequestNormalizer() bool { return h.active["normalize-request"] }
func (h *optionalFakeHooks) HasRequestTranslator() bool { return h.active["translate-request"] }
func (h *optionalFakeHooks) HasResponseNormalizerBefore() bool {
	return h.active["normalize-response-before"]
}
func (h *optionalFakeHooks) HasResponseTranslator() bool { return h.active["translate-response"] }
func (h *optionalFakeHooks) HasResponseNormalizerAfter() bool {
	return h.active["normalize-response-after"]
}

func TestOnlyProvidedPluginHooksRun(t *testing.T) {
	calls := map[string]func(*Registry){
		"request":   func(r *Registry) { r.TranslateRequest("a", "b", "m", []byte(`{"model":"m"}`), false) },
		"normalize": func(r *Registry) { r.NormalizeRequest(context.Background(), "a", "b", "m", []byte(`{}`), false) },
		"stream": func(r *Registry) {
			r.TranslateStream(context.Background(), "b", "a", "m", nil, nil, []byte(`{}`), nil)
		},
		"nonstream": func(r *Registry) {
			r.TranslateNonStream(context.Background(), "b", "a", "m", nil, nil, []byte(`{}`), nil)
		},
	}
	request := []string{"normalize-request", "translate-request"}
	response := []string{"normalize-response-before", "translate-response", "normalize-response-after"}
	all := map[string][]string{"request": request, "normalize": request[:1], "stream": response, "nonstream": response}
	native := map[string][]string{"request": request[:1], "normalize": request[:1], "stream": {response[0], response[2]}, "nonstream": {response[0], response[2]}}
	for _, withNative := range []bool{false, true} {
		for name, call := range calls {
			want := all[name]
			if withNative {
				want = native[name]
			}
			// Every hook alone, then all and none of them.
			sets := [][]string{nil, append(append([]string{}, request...), response...)}
			for _, hook := range sets[1] {
				sets = append(sets, []string{hook})
			}
			for _, set := range sets {
				hooks := &optionalFakeHooks{active: map[string]bool{}}
				for _, hook := range set {
					hooks.active[hook] = true
				}
				var expected []string
				for _, hook := range want {
					if hooks.active[hook] {
						expected = append(expected, hook)
					}
				}
				r := NewRegistry()
				if withNative {
					r.Register("a", "b", func(_ string, body []byte, _ bool) ([]byte, error) { return body, nil }, ResponseTransform{
						Stream: func(_ context.Context, _ string, _, _, event []byte, _ *any) [][]byte { return [][]byte{event} },
						NonStream: func(_ context.Context, _ string, _, _, body []byte, _ *any) []byte {
							return body
						},
					})
				}
				r.SetPluginHooks(hooks)
				call(r)
				if !reflect.DeepEqual(hooks.calls, expected) {
					t.Errorf("%s native=%t active=%v: calls %v, want %v", name, withNative, set, hooks.calls, expected)
				}
			}
		}
	}
}

func TestInactivePluginHooksDoNotCopyBodies(t *testing.T) {
	r := NewRegistry()
	r.Register("a", "b", nil, ResponseTransform{Stream: func(_ context.Context, _ string, _, _, event []byte, _ *any) [][]byte { return [][]byte{event} }})
	r.SetPluginHooks(&optionalFakeHooks{})
	event := []byte("data: {}")
	out := r.TranslateStream(context.Background(), "b", "a", "m", nil, nil, event, nil)
	if len(out) != 1 || &out[0][0] != &event[0] {
		t.Fatalf("event was copied or changed: %q", out)
	}
	body := []byte(`{"model":"m"}`)
	if got := r.NormalizeRequest(context.Background(), "a", "b", "m", body, true); &got[0] != &body[0] {
		t.Fatal("request body was copied")
	}
}

func TestStreamNeedsOnlyModelRequiresOptInAndNoResponseHooks(t *testing.T) {
	r := NewRegistry()
	from, to := FormatOpenAIResponse, FormatCodex
	transform := ResponseTransform{Stream: func(_ context.Context, _ string, _, _, event []byte, _ *any) [][]byte { return [][]byte{event} }}
	if r.StreamNeedsOnlyModel(to, from) {
		t.Fatal("nothing is registered")
	}
	r.RegisterModelOnlyStream(from, to, nil, transform)
	if !r.StreamNeedsOnlyModel(to, from) {
		t.Fatal("missing model-only transform")
	}
	r.SetPluginHooks(&fakePluginHooks{})
	if r.StreamNeedsOnlyModel(to, from) {
		t.Fatal("hooks that do not say what they provide may read the request")
	}
	for hook, want := range map[string]bool{
		"":                          true,
		"normalize-request":         true,
		"translate-request":         true,
		"normalize-response-before": false,
		"translate-response":        false,
		"normalize-response-after":  false,
	} {
		r.SetPluginHooks(&optionalFakeHooks{active: map[string]bool{hook: true}})
		if got := r.StreamNeedsOnlyModel(to, from); got != want {
			t.Errorf("hook %q: StreamNeedsOnlyModel = %v, want %v", hook, got, want)
		}
	}
	r.SetPluginHooks(nil)
	r.Register(from, to, nil, transform)
	if r.StreamNeedsOnlyModel(to, from) {
		t.Fatal("a replacement transform inherited the previous opt-in")
	}
}
