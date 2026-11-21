package main

import (
	"context"

	"github.com/router-for-me/CLIProxyAPI/v8/ha/internal/config"
)

type noopGateway struct{}

func (noopGateway) Fence()                        {}
func (noopGateway) CountersMap() map[string]int64 { return map[string]int64{} }

func startGateway(ctx context.Context, cfg config.Gateway, auth gatewayAuthority, now func() int64) (gatewayHandle, error) {
	return noopGateway{}, nil
}
