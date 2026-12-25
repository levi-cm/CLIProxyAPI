package pluginhost

import (
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

type (
	requestTranslatorStub   struct{ pluginapi.RequestTranslator }
	requestNormalizerStub   struct{ pluginapi.RequestNormalizer }
	responseTranslatorStub  struct{ pluginapi.ResponseTranslator }
	responseNormalizerStub  struct{ pluginapi.ResponseNormalizer }
	executorOnlyPluginsStub struct{ pluginapi.ProviderExecutor }
)

func TestTranslatorHooksFollowActiveCapabilities(t *testing.T) {
	var _ sdktranslator.OptionalPluginHooks = (*Host)(nil)
	hooks := func(h *Host) [5]bool {
		return [5]bool{h.HasRequestNormalizer(), h.HasRequestTranslator(), h.HasResponseNormalizerBefore(), h.HasResponseTranslator(), h.HasResponseNormalizerAfter()}
	}
	record := func(c pluginapi.Capabilities) capabilityRecord {
		return capabilityRecord{id: "p", plugin: pluginapi.Plugin{Capabilities: c}}
	}
	cases := []struct {
		name string
		caps pluginapi.Capabilities
		want [5]bool
	}{
		{"executor only", pluginapi.Capabilities{Executor: executorOnlyPluginsStub{}}, [5]bool{}},
		{"request normalizer", pluginapi.Capabilities{RequestNormalizer: requestNormalizerStub{}}, [5]bool{0: true}},
		{"request translator", pluginapi.Capabilities{RequestTranslator: requestTranslatorStub{}}, [5]bool{1: true}},
		{"response before", pluginapi.Capabilities{ResponseBeforeTranslator: responseNormalizerStub{}}, [5]bool{2: true}},
		{"response translator", pluginapi.Capabilities{ResponseTranslator: responseTranslatorStub{}}, [5]bool{3: true}},
		{"response after", pluginapi.Capabilities{ResponseAfterTranslator: responseNormalizerStub{}}, [5]bool{4: true}},
	}
	for _, tc := range cases {
		host := newHostWithRecords(record(tc.caps))
		if got := hooks(host); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
		host.fusePlugin("p", "test", "boom")
		if got := hooks(host); got != [5]bool{} {
			t.Errorf("%s after a panic: %v", tc.name, got)
		}
		// A plugin loaded later takes effect on the next call.
		empty := New()
		if got := hooks(empty); got != [5]bool{} {
			t.Errorf("empty host: %v", got)
		}
		setHostSnapshotForTest(empty, true, record(tc.caps))
		if got := hooks(empty); got != tc.want {
			t.Errorf("%s after loading: %v, want %v", tc.name, got, tc.want)
		}
	}
	if got := hooks(nil); got != [5]bool{} {
		t.Errorf("nil host: %v", got)
	}
}
