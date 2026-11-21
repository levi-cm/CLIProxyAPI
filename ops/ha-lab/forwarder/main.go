package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
)

type clientConnKey struct{}

func newServer(ctx context.Context, f *forwarder) *http.Server {
	return &http.Server{Addr: f.cfg.Listen, Handler: f, DisableGeneralOptionsHandler: true,
		BaseContext: func(net.Listener) context.Context { return ctx },
		ConnContext: func(ctx context.Context, c net.Conn) context.Context {
			return context.WithValue(ctx, clientConnKey{}, c)
		},
	}
}

func run(ctx context.Context, path string, log *slog.Logger) error {
	cfg, err := loadConfig(path)
	if err != nil {
		return err
	}
	f := newForwarder(cfg, log)
	ctx, cancel := context.WithCancel(ctx)
	wait := f.startProbes(ctx)
	server := newServer(ctx, f)
	stop := context.AfterFunc(ctx, func() { _ = server.Close() })
	err = server.ListenAndServe()
	cancel()
	stop()
	wait()
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func main() {
	path := flag.String("config", "", "forwarder JSON config")
	flag.Parse()
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	if err := run(ctx, *path, log); err != nil {
		log.Error("forwarder stopped", "error", err)
		os.Exit(1)
	}
}
