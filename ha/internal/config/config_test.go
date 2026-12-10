package config

import (
	"math"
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
	if cfg.Heartbeat != 250*time.Millisecond || cfg.Retry != 100*time.Millisecond || cfg.TakeoverWait != 5*time.Second ||
		cfg.MaxClockRatePPM != DefaultClockRatePPM {
		t.Fatalf("unexpected heartbeat defaults: %+v", cfg)
	}
	if got := cfg.Deprecated(); len(got) != 2 || got[0] != "lease_ttl_seconds" || got[1] != "renew_interval" {
		t.Fatalf("deprecated fields = %v", got)
	}
	write(strings.Replace(strings.Replace(base, "lease_ttl_seconds: 5\n", "", 1), "renew_interval: 500ms\n", "", 1))
	if cfg, errLoad := Load([]string{"--config", path}); errLoad != nil || len(cfg.Deprecated()) != 0 {
		t.Fatalf("defaults set deprecated fields: %v %v", cfg.Deprecated(), errLoad)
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
	if got := MinTakeoverWait(4*time.Second, 1e-3); got < 4509*time.Millisecond || got > 4510*time.Millisecond {
		t.Fatalf("minimum takeover wait for D=4s = %v, want about 4.509s", got)
	}
	// (1+r)/(1-r), not (1+r)^2: at r = 5 % the two differ by about 0.5 %.
	if got := MinTakeoverWait(4*time.Second, 0.05); got != time.Duration(math.Ceil(4.5e9*1.05/0.95)) {
		t.Fatalf("minimum takeover wait at r=5%% = %v", got)
	}
	for _, tc := range []struct {
		args []string
		err  string
	}{
		{[]string{"--takeover-wait=4509ms"}, "takeover_wait must be at least"},
		{[]string{"--takeover-wait=4510ms"}, ""},
		{[]string{"--self-fence=4600ms"}, "takeover_wait must be at least"},
		{[]string{"--self-fence=4600ms", "--takeover-wait=5111ms"}, ""},
		{[]string{"--max-clock-rate-ppm=10000"}, ""},
		{[]string{"--max-clock-rate-ppm=100000"}, "takeover_wait must be at least"},
		{[]string{"--max-clock-rate-ppm=100000", "--takeover-wait=5501ms"}, ""},
		{[]string{"--max-clock-rate-ppm=100"}, "max_clock_rate_ppm must be above 100"},
		{[]string{"--max-clock-rate-ppm=100001"}, "max_clock_rate_ppm must be above 100"},
		{[]string{"--heartbeat-interval=0s"}, "heartbeat_interval must be positive"},
		{[]string{"--heartbeat-interval=-1s"}, "heartbeat_interval must be positive"},
		{[]string{"--heartbeat-retry=0s"}, "heartbeat_retry must be positive"},
		{[]string{"--call-timeout=0s"}, "call_timeout must be positive"},
		{[]string{"--self-fence=0s"}, "self_fence must be positive"},
		{[]string{"--self-fence=-4s"}, "self_fence must be positive"},
		{[]string{"--heartbeat-interval=3600ms"}, "heartbeat_interval plus call_timeout"},
		{[]string{"--heartbeat-retry=3600ms"}, "heartbeat_retry plus call_timeout"},
		{[]string{"--renew-interval=-1s"}, "deprecated renew_interval must not be negative"},
	} {
		_, errLoad := Load(append([]string{"--config", path}, tc.args...))
		if tc.err == "" && errLoad != nil || tc.err != "" && (errLoad == nil || !strings.Contains(errLoad.Error(), tc.err)) {
			t.Errorf("%v: want error %q, got %v", tc.args, tc.err, errLoad)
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
