package main

import (
	"context"
	"fmt"
	"net"

	"github.com/router-for-me/CLIProxyAPI/v8/ha/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/ha/internal/gateway"
)

func startGateway(ctx context.Context, cfg config.Gateway, auth gatewayAuthority, now func() int64, failures chan<- error) (gatewayHandle, error) {
	ln, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		return nil, fmt.Errorf("listen for agent gateway: %w", err)
	}
	g := gateway.New(gateway.Config{Listen: cfg.Listen, StandbyAllow: cfg.StandbyAllow}, auth, now)
	go func() {
		failures <- g.Serve(ctx, ln)
	}()
	return g, nil
}
