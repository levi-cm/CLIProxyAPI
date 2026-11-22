package status

import (
	"context"
	"fmt"
	"net"
	"net/http"

	"github.com/router-for-me/CLIProxyAPI/v8/ha/internal/authority"
	"github.com/router-for-me/CLIProxyAPI/v8/ha/internal/config"
)

// Retire requests retirement from the agent's local admin listener.
func Retire(ctx context.Context, cfg config.Config) error {
	token, err := readToken(cfg.Status.TokenFile)
	if err != nil {
		return err
	}
	host, port, err := net.SplitHostPort(cfg.Status.Listen)
	if err != nil {
		return fmt.Errorf("parse agent status address: %w", err)
	}
	switch host {
	case "", "0.0.0.0":
		host = "127.0.0.1"
	case "::":
		host = "::1"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+net.JoinHostPort(host, port)+"/v1/retire", nil)
	if err != nil {
		return fmt.Errorf("create retire request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	client := &http.Client{
		Transport:     &http.Transport{DisableKeepAlives: true},
		Timeout:       authority.ShutdownBudget(cfg),
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("request agent retirement: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("agent retirement returned HTTP %d", resp.StatusCode)
	}
	return nil
}
