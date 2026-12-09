package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLoad(t *testing.T) {
	t.Setenv("CLIPROXY_HA_MODE", "")
	t.Setenv("CLIPROXY_HA_SOCKET", "")
	base := `
node: a
lease_ttl_seconds: 5
renew_interval: 500ms
etcd:
  endpoints: ["http://127.0.0.1:12345"]
proxy:
  livez_url: http://127.0.0.1:8317/livez
  startupz_url: http://127.0.0.1:8317/startupz
socket: /run/cliproxy-ha/agent.sock
status:
  token_file: /fixture/token
gateway:
  standby_allow: ["catalog.example"]
config_hash: fixture
`
	path := filepath.Join(t.TempDir(), "agent.yaml")
	write := func(text string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(base)
	cfg, err := Load([]string{"--config", path, "--node=b", "--renew-interval=300ms", "--gateway.standby-allow="})
	if err != nil || cfg.Node != "b" || cfg.LeaseTTL != 5 || cfg.Renew != 300*time.Millisecond ||
		cfg.Prefix != "/cliproxy-ha/v1/" || len(cfg.Gateway.StandbyAllow) != 0 {
		t.Fatalf("unexpected configuration: %+v %v", cfg, err)
	}
	if cfg.RetireHandoverTimeout != 20*time.Second {
		t.Fatalf("retire handover timeout default = %s", cfg.RetireHandoverTimeout)
	}
	write(base + "retire_handover_timeout: 12s\n")
	if cfg, err = Load([]string{"--config", path}); err != nil || cfg.RetireHandoverTimeout != 12*time.Second {
		t.Fatalf("retire handover timeout from YAML = %s, %v", cfg.RetireHandoverTimeout, err)
	}
	if cfg, err = Load([]string{"--config", path, "--retire-handover-timeout=0s"}); err != nil || cfg.RetireHandoverTimeout != 0 {
		t.Fatalf("retire handover timeout from flag = %s, %v", cfg.RetireHandoverTimeout, err)
	}
	write(base + "retire_handover_timeout: -1s\n")
	if _, errLoad := Load([]string{"--config", path}); errLoad == nil {
		t.Error("accepted negative retire handover timeout")
	}
	write(base)
	for _, ttl := range []string{"5.1", "5.0", `"5"`, "4"} {
		write(strings.Replace(base, "lease_ttl_seconds: 5", "lease_ttl_seconds: "+ttl, 1))
		if _, errLoad := Load([]string{"--config", path}); errLoad == nil {
			t.Errorf("accepted invalid TTL %s", ttl)
		}
	}
	write(base + "\nrenewal_typo: true\n")
	if _, errLoad := Load([]string{"--config", path}); errLoad == nil {
		t.Error("accepted unknown YAML field")
	}
}
