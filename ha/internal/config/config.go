package config

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

type seconds int64

func (s *seconds) UnmarshalYAML(n *yaml.Node) error {
	if n.Tag != "!!int" {
		return errors.New("lease_ttl_seconds must be an integer")
	}
	return n.Decode((*int64)(s))
}

type Etcd struct {
	Endpoints    []string `yaml:"endpoints"`
	CA           string   `yaml:"ca"`
	Cert         string   `yaml:"cert"`
	Key          string   `yaml:"key"`
	Username     string   `yaml:"username"`
	PasswordFile string   `yaml:"password_file"`
}

type Proxy struct {
	LivezURL      string        `yaml:"livez_url"`
	StartupzURL   string        `yaml:"startupz_url"`
	HangThreshold time.Duration `yaml:"hang_threshold"`
}

type Status struct {
	Listen    string `yaml:"listen"`
	TokenFile string `yaml:"token_file"`
}

type Gateway struct {
	Listen       string   `yaml:"listen"`
	StandbyAllow []string `yaml:"standby_allow"`
}

// Heartbeat timing bounds. A writer's gates close within FenceSlack after its
// local deadline. A standby waits TakeoverWait after it first sees the latest
// heartbeat, which must cover SelfFence plus FenceSlack, stretched by the
// clock rate error on both sides (see MinTakeoverWait).
const (
	FenceSlack = 500 * time.Millisecond
	// DefaultClockRatePPM is the default max_clock_rate_ppm.
	DefaultClockRatePPM = 1000
	// OscillatorPPM is the rate error assumed for the clock source itself.
	// The kernel does not report it, so the agent adds it to the discipline
	// rate it reads before comparing with max_clock_rate_ppm.
	OscillatorPPM = 100
	// MaxClockRatePPM caps max_clock_rate_ppm, and any rate a heartbeat carries.
	MaxClockRatePPM = 100_000
)

type Config struct {
	Node   string `yaml:"node"`
	Prefix string `yaml:"prefix"`
	Etcd   Etcd   `yaml:"etcd"`
	// Deprecated: the heartbeat authority uses no etcd lease. The field is
	// still accepted so existing manifests keep loading; it has no effect.
	LeaseTTL seconds `yaml:"lease_ttl_seconds"`
	// Deprecated: no lease is renewed. Accepted and ignored.
	Renew        time.Duration `yaml:"renew_interval"`
	Heartbeat    time.Duration `yaml:"heartbeat_interval"`
	Retry        time.Duration `yaml:"heartbeat_retry"`
	TakeoverWait time.Duration `yaml:"takeover_wait"`
	CallTimeout  time.Duration `yaml:"call_timeout"`
	SelfFence    time.Duration `yaml:"self_fence"`
	// MaxClockRatePPM bounds the local boottime rate error, in parts per
	// million. The agent refuses to campaign or extend its deadline while the
	// kernel's clock discipline could exceed it.
	MaxClockRatePPM int64   `yaml:"max_clock_rate_ppm"`
	Proxy           Proxy   `yaml:"proxy"`
	Socket          string  `yaml:"socket"`
	Status          Status  `yaml:"status"`
	Gateway         Gateway `yaml:"gateway"`
	ConfigHash      string  `yaml:"config_hash"`
	// RetireHandoverTimeout bounds the planned handover that retire runs on a
	// writer before it retires. Zero disables the handover.
	RetireHandoverTimeout time.Duration `yaml:"retire_handover_timeout"`
	Mode                  string        `yaml:"-"`
}

// ClockRate returns max_clock_rate_ppm as a fraction.
func (c Config) ClockRate() float64 { return float64(c.MaxClockRatePPM) / 1e6 }

// Deprecated lists the deprecated fields that are set.
func (c Config) Deprecated() []string {
	var fields []string
	if c.LeaseTTL != 0 {
		fields = append(fields, "lease_ttl_seconds")
	}
	if c.Renew != 0 {
		fields = append(fields, "renew_interval")
	}
	return fields
}

// MinTakeoverWait is the smallest safe standby wait for a writer's SelfFence
// when both clocks keep their rate error within rate. The writer's deadline
// plus FenceSlack can last up to (D+r)/(1-rate) real time, and the standby's
// wait W lasts at least W/(1+rate), so W >= (D+r)(1+rate)/(1-rate).
func MinTakeoverWait(selfFence time.Duration, rate float64) time.Duration {
	return time.Duration(math.Ceil(float64(selfFence+FenceSlack) * (1 + rate) / (1 - rate)))
}

func defaults() Config {
	mode := os.Getenv("CLIPROXY_HA_MODE")
	if mode == "" {
		mode = "enforce"
	}
	return Config{
		Prefix:    "/cliproxy-ha/v1/",
		Heartbeat: 250 * time.Millisecond, Retry: 100 * time.Millisecond, TakeoverWait: 5 * time.Second,
		CallTimeout: 400 * time.Millisecond, SelfFence: 4 * time.Second, MaxClockRatePPM: DefaultClockRatePPM,
		Proxy:  Proxy{HangThreshold: 5 * time.Second},
		Status: Status{Listen: "127.0.0.1:8318"}, Gateway: Gateway{Listen: "127.0.0.1:18080"},
		Socket: os.Getenv("CLIPROXY_HA_SOCKET"), Mode: mode,
		RetireHandoverTimeout: 20 * time.Second,
	}
}

func Load(args []string) (Config, error) {
	cfg := defaults()
	fs := flag.NewFlagSet("cliproxy-ha-agent", flag.ContinueOnError)
	var path string
	list := func(dst *[]string, name, description string) {
		fs.Func(name, description, func(value string) error {
			*dst = nil
			if value != "" {
				*dst = strings.Split(value, ",")
			}
			return nil
		})
	}
	fs.StringVar(&path, "config", "", "agent YAML file")
	fs.StringVar(&cfg.Node, "node", cfg.Node, "node a or b")
	fs.StringVar(&cfg.Prefix, "prefix", cfg.Prefix, "etcd key prefix")
	list(&cfg.Etcd.Endpoints, "etcd.endpoints", "comma-separated etcd URLs")
	fs.StringVar(&cfg.Etcd.CA, "etcd.ca", "", "etcd CA file")
	fs.StringVar(&cfg.Etcd.Cert, "etcd.cert", "", "etcd client certificate")
	fs.StringVar(&cfg.Etcd.Key, "etcd.key", "", "etcd client key")
	fs.StringVar(&cfg.Etcd.Username, "etcd.username", "", "etcd username")
	fs.StringVar(&cfg.Etcd.PasswordFile, "etcd.password-file", "", "etcd password file")
	fs.Int64Var((*int64)(&cfg.LeaseTTL), "lease-ttl-seconds", int64(cfg.LeaseTTL), "deprecated and ignored")
	fs.DurationVar(&cfg.Renew, "renew-interval", cfg.Renew, "deprecated and ignored")
	fs.DurationVar(&cfg.Heartbeat, "heartbeat-interval", cfg.Heartbeat, "writer heartbeat interval")
	fs.DurationVar(&cfg.Retry, "heartbeat-retry", cfg.Retry, "writer heartbeat retry delay after a failure")
	fs.DurationVar(&cfg.TakeoverWait, "takeover-wait", cfg.TakeoverWait, "standby wait after the latest heartbeat")
	fs.DurationVar(&cfg.CallTimeout, "call-timeout", cfg.CallTimeout, "etcd call timeout")
	fs.DurationVar(&cfg.SelfFence, "self-fence", cfg.SelfFence, "local writer deadline from heartbeat send")
	fs.Int64Var(&cfg.MaxClockRatePPM, "max-clock-rate-ppm", cfg.MaxClockRatePPM, "largest accepted boottime rate error in ppm")
	fs.StringVar(&cfg.Proxy.LivezURL, "proxy.livez-url", "", "proxy liveness probe URL")
	fs.StringVar(&cfg.Proxy.StartupzURL, "proxy.startupz-url", "", "proxy startup probe URL")
	fs.DurationVar(&cfg.Proxy.HangThreshold, "proxy.hang-threshold", cfg.Proxy.HangThreshold, "revoke after continuous liveness failure")
	fs.StringVar(&cfg.Socket, "socket", cfg.Socket, "proxy Unix socket path")
	fs.StringVar(&cfg.Status.Listen, "status.listen", cfg.Status.Listen, "status listen address")
	fs.StringVar(&cfg.Status.TokenFile, "status.token-file", "", "status bearer token file")
	fs.StringVar(&cfg.Gateway.Listen, "gateway.listen", cfg.Gateway.Listen, "gateway listen address")
	list(&cfg.Gateway.StandbyAllow, "gateway.standby-allow", "comma-separated standby hosts or host:port entries")
	fs.StringVar(&cfg.ConfigHash, "config-hash", "", "eligible config hash")
	fs.DurationVar(&cfg.RetireHandoverTimeout, "retire-handover-timeout", cfg.RetireHandoverTimeout, "bound for the planned handover before retire; 0 disables it")
	if err := fs.Parse(args); err != nil {
		return Config{}, err
	}
	if fs.NArg() != 0 {
		return Config{}, errors.New("unexpected positional arguments")
	}
	if path != "" {
		cfg = defaults()
		if err := loadYAML(path, &cfg); err != nil {
			return Config{}, err
		}
		if err := fs.Parse(args); err != nil {
			return Config{}, err
		}
	}
	if err := cfg.validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func loadYAML(path string, cfg *Config) error {
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open agent config: %w", err)
	}
	defer f.Close()
	decoder := yaml.NewDecoder(f)
	decoder.KnownFields(true)
	if err := decoder.Decode(cfg); err != nil {
		// YAML type errors can contain literal values from the input.
		return errors.New("invalid agent YAML (check schema and field types)")
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return errors.New("agent config must contain exactly one YAML document")
	}
	return nil
}

func (c Config) validate() error {
	switch {
	case c.Node != "a" && c.Node != "b":
		return errors.New("node must be a or b")
	case c.Mode != "observe" && c.Mode != "enforce":
		return errors.New("CLIPROXY_HA_MODE must be observe or enforce")
	case !strings.HasPrefix(c.Prefix, "/") || c.Prefix != strings.TrimSuffix(filepath.ToSlash(filepath.Clean(c.Prefix)), "/")+"/" || c.Prefix == "/":
		return errors.New("prefix must be a non-root absolute key prefix with a trailing slash")
	case c.LeaseTTL < 0:
		return errors.New("deprecated lease_ttl_seconds must not be negative")
	case c.Renew < 0:
		return errors.New("deprecated renew_interval must not be negative")
	case c.SelfFence <= 0 || c.SelfFence > time.Hour:
		return errors.New("self_fence must be positive and at most one hour")
	case c.Heartbeat <= 0:
		return errors.New("heartbeat_interval must be positive")
	case c.Retry <= 0:
		return errors.New("heartbeat_retry must be positive")
	case c.CallTimeout <= 0:
		return errors.New("call_timeout must be positive")
	case c.Heartbeat+c.CallTimeout >= c.SelfFence:
		return errors.New("heartbeat_interval plus call_timeout must be shorter than self_fence")
	case c.Retry+c.CallTimeout >= c.SelfFence:
		return errors.New("heartbeat_retry plus call_timeout must be shorter than self_fence")
	case c.MaxClockRatePPM <= OscillatorPPM || c.MaxClockRatePPM > MaxClockRatePPM:
		return fmt.Errorf("max_clock_rate_ppm must be above %d and at most %d", OscillatorPPM, MaxClockRatePPM)
	case c.TakeoverWait < MinTakeoverWait(c.SelfFence, c.ClockRate()):
		return fmt.Errorf("takeover_wait must be at least (self_fence + %v)(1 + r)/(1 - r) = %v, with r = max_clock_rate_ppm/10^6",
			FenceSlack, MinTakeoverWait(c.SelfFence, c.ClockRate()))
	case c.Proxy.HangThreshold < c.SelfFence:
		return errors.New("proxy.hang_threshold must be at least self_fence")
	case !filepath.IsAbs(c.Socket) || strings.HasSuffix(c.Socket, "/"):
		return errors.New("socket must be an absolute Unix socket path")
	case c.Status.TokenFile == "" || strings.TrimSpace(c.ConfigHash) == "":
		return errors.New("status.token_file and config_hash are required")
	case c.RetireHandoverTimeout < 0:
		return errors.New("retire_handover_timeout must not be negative")
	}
	for _, address := range []string{c.Status.Listen, c.Gateway.Listen} {
		if _, port, err := net.SplitHostPort(address); err != nil || port == "" {
			return errors.New("status.listen and gateway.listen must be host:port addresses")
		}
	}
	for _, probe := range []struct{ raw, path string }{{c.Proxy.LivezURL, "/livez"}, {c.Proxy.StartupzURL, "/startupz"}} {
		u, err := url.Parse(probe.raw)
		if err != nil || u.Scheme != "http" || !loopback(u.Hostname()) || u.Port() == "" ||
			u.User != nil || u.Path != probe.path || u.RawQuery != "" || u.Fragment != "" {
			return fmt.Errorf("proxy probe must be a loopback HTTP URL for %s", probe.path)
		}
	}
	for _, host := range c.Gateway.StandbyAllow {
		if host == "" || strings.ContainsAny(host, " /\t\r\n?#@*") {
			return errors.New("gateway.standby_allow entries must be hosts or host:port")
		}
	}
	return c.Etcd.validate()
}

func (c Etcd) validate() error {
	if len(c.Endpoints) == 0 {
		return errors.New("etcd.endpoints must contain at least one URL")
	}
	seen := make(map[string]bool)
	for _, endpoint := range c.Endpoints {
		u, err := url.Parse(endpoint)
		if err != nil || u.Hostname() == "" || u.Port() == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" || seen[endpoint] {
			return errors.New("etcd.endpoints must contain distinct host:port URLs")
		}
		seen[endpoint] = true
		switch {
		case u.Scheme == "https" && c.CA != "" && c.Cert != "" && c.Key != "":
		case u.Scheme == "http" && loopback(u.Hostname()) && c.CA == "" && c.Cert == "" && c.Key == "" && c.Username == "" && c.PasswordFile == "":
		default:
			return errors.New("etcd HTTPS requires CA, certificate and key; plain HTTP is for unauthenticated loopback fixtures")
		}
	}
	if (c.Username == "") != (c.PasswordFile == "") {
		return errors.New("etcd username and password_file must be set together")
	}
	return nil
}

func loopback(host string) bool {
	return host == "localhost" || net.ParseIP(host).IsLoopback()
}
