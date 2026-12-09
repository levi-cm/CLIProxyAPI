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
	if cfg.Heartbeat != 250*time.Millisecond || cfg.Retry != 100*time.Millisecond || cfg.TakeoverWait != 5*time.Second {
		t.Fatalf("unexpected heartbeat defaults: %+v", cfg)
	}
	// The deprecated lease fields still load, so existing manifests keep working.
	for _, ttl := range []string{"4", "1", "0"} {
		write(strings.Replace(base, "lease_ttl_seconds: 5", "lease_ttl_seconds: "+ttl, 1))
		if _, errLoad := Load([]string{"--config", path}); errLoad != nil {
			t.Errorf("rejected deprecated TTL %s: %v", ttl, errLoad)
		}
	}
	for _, ttl := range []string{"5.1", "5.0", `"5"`, "-1"} {
		write(strings.Replace(base, "lease_ttl_seconds: 5", "lease_ttl_seconds: "+ttl, 1))
		if _, errLoad := Load([]string{"--config", path}); errLoad == nil {
			t.Errorf("accepted invalid TTL %s", ttl)
		}
	}
	write(base)
	if got := MinTakeoverWait(4 * time.Second); got < 4509*time.Millisecond || got > 4510*time.Millisecond {
		t.Fatalf("minimum takeover wait for D=4s = %v, want about 4.509s", got)
	}
	for _, tc := range []struct {
		args []string
		ok   bool
	}{
		{[]string{"--takeover-wait=4509ms"}, false},
		{[]string{"--takeover-wait=4510ms"}, true},
		{[]string{"--self-fence=4600ms"}, false},
		{[]string{"--self-fence=4600ms", "--takeover-wait=5111ms"}, true},
		{[]string{"--heartbeat-interval=0s"}, false},
		{[]string{"--heartbeat-retry=0s"}, false},
		{[]string{"--heartbeat-interval=3600ms"}, false},
	} {
		_, errLoad := Load(append([]string{"--config", path}, tc.args...))
		if (errLoad == nil) != tc.ok {
			t.Errorf("%v: ok=%v, got %v", tc.args, tc.ok, errLoad)
		}
	}
	write(base + "heartbeat_interval: 200ms\nheartbeat_retry: 50ms\ntakeover_wait: 6s\n")
	if cfg, errLoad := Load([]string{"--config", path}); errLoad != nil || cfg.Heartbeat != 200*time.Millisecond ||
		cfg.Retry != 50*time.Millisecond || cfg.TakeoverWait != 6*time.Second {
		t.Fatalf("heartbeat YAML fields: %+v %v", cfg, errLoad)
	}
	write(base + "\nrenewal_typo: true\n")
	if _, errLoad := Load([]string{"--config", path}); errLoad == nil {
		t.Error("accepted unknown YAML field")
	}
}
