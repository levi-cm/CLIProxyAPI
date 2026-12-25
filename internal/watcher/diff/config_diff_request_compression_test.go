package diff

import (
	"slices"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

func TestBuildConfigChangeDetailsUpstreamRequestCompression(t *testing.T) {
	newCfg := &config.Config{}
	newCfg.Claude.UpstreamRequestCompression = true
	newCfg.Codex.UpstreamRequestCompression = true
	changes := BuildConfigChangeDetails(&config.Config{}, newCfg)
	for _, want := range []string{"claude.upstream-request-compression: false -> true", "codex.upstream-request-compression: false -> true"} {
		if !slices.Contains(changes, want) {
			t.Errorf("missing %q in %q", want, changes)
		}
	}
}
