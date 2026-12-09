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

The authority key carries no etcd lease. Its ModRevision is the writer's
incarnation. The writer extends its local deadline to `self_fence` after the
send time of each heartbeat that etcd confirms while the key still has that
incarnation (`heartbeat_interval`, `heartbeat_retry`). A standby takes over
only after it has seen no heartbeat change for `takeover_wait`, or at once after
an explicit release. Startup rejects a `takeover_wait` below
`(self_fence + 500ms) * (1 + 1e-3)^2`, which covers the fence slack and clock
drift. `lease_ttl_seconds` and `renew_interval` are still accepted but unused.

The agent binds the gateway listener before campaigning. A local fence closes
writer tunnels before the agent releases its incarnation or completes a
transfer.
