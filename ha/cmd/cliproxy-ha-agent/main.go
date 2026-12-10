package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/ha/internal/authority"
	"github.com/router-for-me/CLIProxyAPI/v8/ha/internal/clock"
	"github.com/router-for-me/CLIProxyAPI/v8/ha/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/ha/internal/handover"
	"github.com/router-for-me/CLIProxyAPI/v8/ha/internal/ipc"
	"github.com/router-for-me/CLIProxyAPI/v8/ha/internal/status"
)

type gatewayAuthority interface {
	Snapshot() (role string, incarnation int64, validUntilBoottimeNs int64)
	Revalidate(ctx context.Context) (incarnation int64, err error)
}

type gatewayHandle interface {
	Fence()
	CountersMap() map[string]int64
}

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, nil)))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:]); err != nil && !errors.Is(err, flag.ErrHelp) {
		slog.Error("HA agent stopped", "error", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	retire := len(args) != 0 && args[0] == "retire"
	if retire {
		args = args[1:]
	}
	cfg, err := config.Load(args)
	if err != nil {
		return fmt.Errorf("load agent configuration: %w", err)
	}
	if retire {
		return status.Retire(ctx, cfg)
	}
	// A marker left by an earlier retire would end the proxy's preStop wait early.
	if errMarker := os.Remove(status.RetiredMarker(cfg)); errMarker != nil && !errors.Is(errMarker, os.ErrNotExist) {
		slog.Warn("retire_marker_cleanup_failed", "error", errMarker.Error())
	}
	for _, field := range cfg.Deprecated() {
		slog.Warn("agent_config_deprecated", "field", field, "detail", "the heartbeat authority uses no lease; the field has no effect")
	}
	logClockDiscipline(cfg)
	store, err := authority.NewStore(cfg)
	if err != nil {
		return err
	}
	defer store.Close()
	proxy, err := ipc.Listen(cfg.Socket, cfg.Mode, cfg.CallTimeout)
	if err != nil {
		return err
	}
	defer proxy.Close()

	// Keep IPC available until the shutdown fence has been acknowledged.
	services, stopServices := context.WithCancel(context.WithoutCancel(ctx))
	defer stopServices()
	runtime, stopRuntime := context.WithCancel(ctx)
	defer stopRuntime()
	c := clock.System{}
	var gateway gatewayHandle
	agent := authority.NewAgent(cfg, store, c, proxy, func() { gateway.Fence() })
	handovers := handover.New(runtime, cfg.Node, store, agent, proxy, c)
	defer func() {
		stopRuntime()
		handovers.Wait()
	}()
	handler, err := status.New(cfg.Status.TokenFile, agent, handovers, func() map[string]int64 { return gateway.CountersMap() })
	if err != nil {
		return err
	}
	ln, err := net.Listen("tcp", cfg.Status.Listen)
	if err != nil {
		return fmt.Errorf("listen for agent status: %w", err)
	}
	defer ln.Close()
	failures := make(chan error, 3)
	gateway, err = startGateway(services, cfg.Gateway, agent, c.Now, failures)
	if err != nil {
		return fmt.Errorf("start agent gateway: %w", err)
	}

	server := &http.Server{Handler: handler}
	go func() { failures <- proxy.Serve(services) }()
	go func() {
		errServe := server.Serve(ln)
		if errors.Is(errServe, http.ErrServerClosed) {
			errServe = nil
		}
		failures <- errServe
	}()
	done := make(chan struct{})
	go func() {
		defer close(done)
		agent.Run(runtime)
	}()

	select {
	case <-ctx.Done():
	case err = <-failures:
	}
	stopRuntime()
	errShutdown := shutdownAgent(ctx, authority.ShutdownBudget(cfg), agent.Shutdown, server.Shutdown, stopServices)
	<-done
	return errors.Join(err, errShutdown)
}

func shutdownAgent(ctx context.Context, budget time.Duration, withdraw, closeHTTP func(context.Context) error, stopServices context.CancelFunc) error {
	shutdown, cancel := context.WithTimeout(context.WithoutCancel(ctx), budget)
	defer cancel()
	errFence := withdraw(shutdown)
	stopServices()
	return errors.Join(errFence, closeHTTP(shutdown))
}

// logClockDiscipline records the clock rate bound at start-up. The agent
// checks it again before every campaign and heartbeat.
func logClockDiscipline(cfg config.Config) {
	d, err := clock.ReadDiscipline()
	if err != nil {
		slog.Warn("clock_discipline", "node", cfg.Node, "error", err)
		return
	}
	slog.Info("clock_discipline", "node", cfg.Node, "bound_ppm", d.RateBound()*1e6+config.OscillatorPPM,
		"limit_ppm", cfg.MaxClockRatePPM, "tick", d.Tick, "freq_ppm", float64(d.Freq)/65536,
		"offset", d.Offset, "status", d.Status, "constant", d.Constant, "pending_us", d.Pending)
}
