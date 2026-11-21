package cliproxy

import (
	"context"
	"os"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/buildinfo"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/ha"
	log "github.com/sirupsen/logrus"
)

// Fork-owned HA wiring for the service lifecycle (two-site failover).
// HA mode is on only when CLIPROXY_HA_SOCKET is set; otherwise both hooks are no-ops.

// startHA creates the HA client from the environment, installs it as the
// process default (read by Gate H, the probes and Gate R) and connects to the
// agent. It must run before the HTTP server is built and before auto-refresh starts.
func (s *Service) startHA(ctx context.Context) {
	startHAFromEnv(ctx, os.Getenv)
}

func startHAFromEnv(ctx context.Context, getenv func(string) string) *ha.Client {
	if current := ha.Default(); current != nil {
		return current
	}
	opts, enabled := ha.OptionsFromEnv(getenv)
	if !enabled {
		return nil
	}
	opts.Version = buildinfo.Version
	client := ha.New(opts)
	ha.SetDefault(client)
	log.WithFields(log.Fields{"socket": opts.SocketPath, "mode": client.Mode()}).Info("ha: HA mode enabled")
	go client.Run(ctx)
	return client
}

// markHAStarted signals that Run reached its main select (/startupz turns 200).
func (s *Service) markHAStarted() {
	if client := ha.Default(); client != nil {
		client.MarkStarted()
	}
}
