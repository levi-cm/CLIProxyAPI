package cliproxy

import (
	"context"
	"errors"
	"os"
	"sync"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/buildinfo"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/ha"
	log "github.com/sirupsen/logrus"
)

// Fork-owned HA wiring for the service lifecycle (two-site failover).
// HA mode is on only when CLIPROXY_HA_SOCKET is set; otherwise both hooks are no-ops.

// Gates use one process-wide client. Keep its owner until teardown has
// stopped the workers and joined the IPC loop.
var serviceHA struct {
	sync.Mutex
	owner  *Service
	client *ha.Client
	cancel context.CancelFunc
	done   chan struct{}
}

func (s *Service) startHA(ctx context.Context) (*ha.Client, error) {
	return s.startHAFromEnv(ctx, os.Getenv)
}

func (s *Service) startHAFromEnv(ctx context.Context, getenv func(string) string) (*ha.Client, error) {
	opts, enabled := ha.OptionsFromEnv(getenv)
	serviceHA.Lock()
	defer serviceHA.Unlock()
	if serviceHA.owner != nil {
		if enabled && serviceHA.owner == s {
			return serviceHA.client, nil
		}
		return nil, errors.New("ha: another service owns the process HA client")
	}
	if !enabled {
		return nil, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	opts.Version = buildinfo.Version
	client := ha.New(opts)
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	serviceHA.owner, serviceHA.client = s, client
	serviceHA.cancel, serviceHA.done = cancel, done
	ha.SetDefault(client)
	log.WithFields(log.Fields{"socket": opts.SocketPath, "mode": client.Mode()}).Info("ha: HA mode enabled")
	go func() {
		defer close(done)
		client.Run(runCtx)
	}()
	return client, nil
}

func (s *Service) stopHA() {
	serviceHA.Lock()
	defer serviceHA.Unlock()
	if serviceHA.owner != s {
		return
	}
	serviceHA.cancel()
	<-serviceHA.done
	ha.ClearDefaultIf(serviceHA.client)
	serviceHA.owner, serviceHA.client = nil, nil
	serviceHA.cancel, serviceHA.done = nil, nil
}
