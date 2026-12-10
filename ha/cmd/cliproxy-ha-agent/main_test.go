package main

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestRetireCLI(t *testing.T) {
	requests := make(chan string, 1)
	admin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Header.Get("Authorization") != "Bearer test-retire-token":
			http.Error(w, "unauthorized", http.StatusUnauthorized)
		case r.Method == http.MethodGet && r.URL.Path == "/v1/status":
			// A standby retires at once, without a handover.
			_, _ = w.Write([]byte(`{"role":"standby"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v1/retire":
			requests <- r.URL.Query().Get("handover")
			w.WriteHeader(http.StatusNoContent)
		default:
			http.Error(w, "wrong request", http.StatusNotFound)
		}
	}))
	t.Cleanup(admin.Close)
	_, port, err := net.SplitHostPort(admin.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	configPath, tokenPath := filepath.Join(dir, "agent.yaml"), filepath.Join(dir, "admin-token")
	fixture := "node: a\nconfig_hash: fixture\netcd:\n  endpoints: [http://127.0.0.1:1]\n"
	if errWrite := os.WriteFile(configPath, []byte(fixture), 0600); errWrite != nil {
		t.Fatal(errWrite)
	}
	if errWrite := os.WriteFile(tokenPath, []byte("test-retire-token\n"), 0600); errWrite != nil {
		t.Fatal(errWrite)
	}
	err = run(t.Context(), []string{"retire", "--config", configPath, "--socket", filepath.Join(dir, "agent.sock"),
		"--status.listen", "0.0.0.0:" + port, "--status.token-file", tokenPath,
		"--proxy.livez-url", "http://127.0.0.1:1/livez", "--proxy.startupz-url", "http://127.0.0.1:1/startupz"})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case outcome := <-requests:
		if outcome != "skipped" {
			t.Fatalf("retire CLI reported handover %q, want skipped", outcome)
		}
	default:
		t.Fatal("retire CLI did not call the admin listener with the configured bearer token")
	}
	if marker, errRead := os.ReadFile(filepath.Join(dir, "retired")); errRead != nil || string(marker) != "skipped\n" {
		t.Fatalf("retired marker = %q, %v", marker, errRead)
	}
}

func TestShutdownContextSurvivesServiceCancellation(t *testing.T) {
	services, stopServices := context.WithCancel(t.Context())
	defer stopServices()
	withdraw := func(ctx context.Context) error { return ctx.Err() }
	closeHTTP := func(ctx context.Context) error {
		if services.Err() != context.Canceled {
			t.Fatal("agent services were still running at HTTP shutdown")
		}
		return ctx.Err()
	}
	if err := shutdownAgent(services, time.Second, withdraw, closeHTTP, stopServices); err != nil {
		t.Fatalf("routine shutdown returned %v", err)
	}
}

func TestStartupRefusesUnsafeTakeoverWait(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, "agent.yaml")
	fixture := "node: a\nconfig_hash: fixture\netcd:\n  endpoints: [http://127.0.0.1:1]\n"
	if errWrite := os.WriteFile(configPath, []byte(fixture), 0600); errWrite != nil {
		t.Fatal(errWrite)
	}
	base := []string{"--config", configPath, "--socket", filepath.Join(dir, "agent.sock"),
		"--status.token-file", filepath.Join(dir, "token"),
		"--proxy.livez-url", "http://127.0.0.1:1/livez", "--proxy.startupz-url", "http://127.0.0.1:1/startupz"}
	for _, unsafe := range [][]string{
		{"--takeover-wait=4s"},
		{"--takeover-wait=4509ms"},
		{"--self-fence=5s", "--proxy.hang-threshold=5s"},
	} {
		err := run(t.Context(), append(slices.Clone(base), unsafe...))
		if err == nil || !strings.Contains(err.Error(), "takeover_wait must be at least") {
			t.Fatalf("%v: agent did not refuse to start: %v", unsafe, err)
		}
		if _, errStat := os.Stat(filepath.Join(dir, "agent.sock")); !os.IsNotExist(errStat) {
			t.Fatalf("%v: agent opened its socket before refusing: %v", unsafe, errStat)
		}
	}
}
