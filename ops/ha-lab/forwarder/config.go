package main

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"time"
)

type duration time.Duration

func (d *duration) UnmarshalText(text []byte) error {
	v, err := time.ParseDuration(string(text))
	if err == nil {
		*d = duration(v)
	}
	return err
}

type backendConfig struct {
	Name     string `json:"name"`
	BaseURL  string `json:"base_url"`
	ReadyURL string `json:"readyz_url"`
}

type config struct {
	Listen               string          `json:"listen"`
	Backends             []backendConfig `json:"backends"`
	HoldMax              duration        `json:"hold_max"`
	ProbeInterval        duration        `json:"probe_interval"`
	ProbeIntervalHolding duration        `json:"probe_interval_holding"`
	ProbeTimeout         duration        `json:"probe_timeout"`
}

func loadConfig(path string) (config, error) {
	c := config{Listen: "127.0.0.1:28317", HoldMax: duration(10 * time.Second), ProbeInterval: duration(250 * time.Millisecond),
		ProbeIntervalHolding: duration(100 * time.Millisecond), ProbeTimeout: duration(200 * time.Millisecond)}
	data, err := os.ReadFile(path)
	if err != nil {
		return c, fmt.Errorf("read config: %w", err)
	}
	if errDecode := json.Unmarshal(data, &c); errDecode != nil {
		return c, fmt.Errorf("decode config: %w", errDecode)
	}
	if c.Listen == "" || len(c.Backends) == 0 || c.HoldMax <= 0 || c.ProbeInterval <= 0 || c.ProbeIntervalHolding <= 0 || c.ProbeTimeout <= 0 {
		return c, fmt.Errorf("listen, backends and positive durations are required")
	}
	names := make(map[string]bool)
	for _, b := range c.Backends {
		if b.Name == "" || names[b.Name] {
			return c, fmt.Errorf("backend names must be nonempty and unique")
		}
		names[b.Name] = true
		for _, raw := range []string{b.BaseURL, b.ReadyURL} {
			u, errParse := url.Parse(raw)
			if errParse != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil || u.Fragment != "" {
				return c, fmt.Errorf("invalid HTTP URL for backend %q", b.Name)
			}
		}
	}
	return c, nil
}
