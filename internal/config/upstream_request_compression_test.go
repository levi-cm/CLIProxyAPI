package config

import "testing"

func TestParseConfigBytesUpstreamRequestCompression(t *testing.T) {
	for _, tt := range []struct {
		name, yaml    string
		claude, codex bool
	}{
		{name: "defaults to false", yaml: "port: 8317\n"},
		{name: "legacy layout", yaml: "claude: {upstream-request-compression: true}\ncodex: {upstream-request-compression: true}\n", claude: true, codex: true},
		{name: "v8 claude", yaml: "config-version: 8\nupstream: {claude: {upstream-request-compression: true}}\n", claude: true},
		{name: "v8 codex", yaml: "config-version: 8\nupstream: {codex: {upstream-request-compression: true}}\n", codex: true},
		{name: "v8 explicit false", yaml: "config-version: 8\nupstream: {claude: {upstream-request-compression: false}, codex: {upstream-request-compression: false}}\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg, errParse := ParseConfigBytes([]byte(tt.yaml))
			if errParse != nil {
				t.Fatalf("ParseConfigBytes() error = %v", errParse)
			}
			for scope, got := range map[string]*Config{"config": cfg, "api key": cfg.ForAPIKey()} {
				if got.Claude.UpstreamRequestCompression != tt.claude || got.Codex.UpstreamRequestCompression != tt.codex {
					t.Fatalf("%s: claude=%t codex=%t, want %t %t", scope, got.Claude.UpstreamRequestCompression, got.Codex.UpstreamRequestCompression, tt.claude, tt.codex)
				}
			}
		})
	}
}
