# CLIProxyAPI HA agent

The lab agent manages etcd authority, fences the proxy over IPC v1, and
coordinates planned handovers. The agent and proxy share a Unix socket and a
Linux process namespace for proxy PID checks. Linux IPC deadlines use
`CLOCK_BOOTTIME`. The non-Linux clock fallback is process-local.

From this directory, build and test with the repository's Go helper.

```sh
../scripts/go-limited.sh build -o /tmp/cliproxy-ha-agent ./cmd/cliproxy-ha-agent
../scripts/go-limited.sh test ./...
/tmp/cliproxy-ha-agent --config /etc/cliproxy-ha/agent.yaml
```

Run with `--help` to see field overrides. Set `CLIPROXY_HA_MODE` to the same
mode on the agent and proxy. The default is `enforce`.

The status listener exposes `GET /healthz`. Supply the bearer token from
`status.token_file` for `GET /v1/status`, `POST /v1/handover` with
`{"to":"b"}`, and `GET /v1/handover/<id>`. The source agent keeps the latest
64 attempt results and their observed timestamps in memory.

`cliproxy-ha-agent retire --config <file>` retires the local agent through
`POST /v1/retire`. On a writer it first runs a planned handover to the other
node through the same API, bounded by `retire_handover_timeout` (default
`20s`, `0s` disables). When it exits, it creates `retired` next to the socket
for the proxy's preStop hook. See `ops/ha-lab/README.md` for the timing budget.

The agent binds the gateway listener before campaigning. A local fence closes
writer tunnels before the agent revokes the lease or completes a transfer.
When a provider response body fails to read with an error other than EOF,
the gateway counts it as `upstream_read_errors_<closer>` in the status
counters. The closer is whoever closed the upstream socket first: `fence`,
`shutdown`, `finish`, `transport` (the HTTP transport or tunnel), or `none`.
It logs `gateway_upstream_read_error` at most once per second, and at debug
level when the request itself was cancelled.
