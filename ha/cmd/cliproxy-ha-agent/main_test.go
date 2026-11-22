package main

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRetireCLI(t *testing.T) {
	requests := make(chan string, 1)
	admin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/retire" {
			http.Error(w, "wrong request", http.StatusNotFound)
			return
		}
		requests <- r.Header.Get("Authorization")
		w.WriteHeader(http.StatusNoContent)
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
	case token := <-requests:
		if token != "Bearer test-retire-token" {
			t.Fatal("retire CLI did not send the configured bearer token")
		}
	default:
		t.Fatal("retire CLI did not call the admin listener")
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
