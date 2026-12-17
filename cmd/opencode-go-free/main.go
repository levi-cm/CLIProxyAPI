//go:build linux

// Command opencode-go-free serves a private Unix socket for Tailscale Serve.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

func readKey(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() > 4096 {
		return "", errors.New("expected a private key file")
	}
	raw, err := io.ReadAll(io.LimitReader(file, 4097))
	key := strings.TrimSpace(string(raw))
	if err != nil || len(raw) > 4096 || len(key) < 32 || strings.IndexFunc(key, func(r rune) bool { return r < 33 || r > 126 }) != -1 {
		return "", errors.New("invalid or short key")
	}
	return key, nil
}

func listenPrivate(dir string) (net.Listener, error) {
	info, err := os.Lstat(dir)
	if err != nil || !filepath.IsAbs(dir) || !info.IsDir() || info.Mode().Perm() != 0700 || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) {
		return nil, errors.New("socket requires a private, owned 0700 directory")
	}
	socket := filepath.Join(dir, "api.sock")
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	if err != nil {
		return nil, err
	}
	if err = os.Chmod(socket, 0600); err != nil {
		_ = ln.Close()
		return nil, err
	}
	return ln, nil
}

func (s *gateway) poll(ctx context.Context) {
	ticker := time.NewTicker(refreshInterval)
	defer ticker.Stop()
	for {
		if !s.refresh(ctx) && ctx.Err() == nil {
			log.Print("Go catalog unavailable")
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func run() error {
	dir := flag.String("socket-dir", "", "absolute private directory for api.sock")
	keys := flag.String("keys", "", "directory containing client.key and upstream.key")
	history := flag.String("history", "", "private file of previously available free model IDs and privacy flags")
	flag.Parse()
	if *keys == "" || *dir == "" || flag.NArg() != 0 {
		return errors.New("supply -socket-dir and -keys")
	}
	client, err := readKey(filepath.Join(*keys, "client.key"))
	if err != nil {
		return fmt.Errorf("client credential: %w", err)
	}
	upstream, err := readKey(filepath.Join(*keys, "upstream.key"))
	if err != nil {
		return fmt.Errorf("upstream credential: %w", err)
	}
	if upstream == client {
		return errors.New("credentials must differ")
	}
	ln, err := listenPrivate(*dir)
	if err != nil {
		return err
	}
	defer ln.Close()
	tr := &http.Transport{ForceAttemptHTTP2: true, MaxIdleConnsPerHost: 2, MaxResponseHeaderBytes: 64 << 10}
	defer tr.CloseIdleConnections()
	s := &gateway{clientKey: client, upstreamKey: upstream, transport: tr, now: time.Now, slots: make(chan struct{}, 4)}
	if err := s.catalog.loadHistory(*history); err != nil {
		return fmt.Errorf("load model history: %w", err)
	}
	srv := &http.Server{Handler: s, MaxHeaderBytes: 32 << 10}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go s.poll(ctx)
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ln) }()
	select {
	case <-ctx.Done():
		return srv.Shutdown(context.Background())
	case err := <-done:
		return err
	}
}

func main() {
	if err := run(); err != nil {
		log.Print(err)
		os.Exit(1)
	}
}
