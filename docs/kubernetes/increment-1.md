# Increment 1: lab foundation and authority core

> **Standing instruction from the owner (2026-12-10 08:30, relayed by the orchestrator): no production deployment.**
> - Do not deploy CLIProxy with the Kubernetes HA routing.
> - Do not prepare production hosts for it.
> - Do not touch the live CLIProxyAPI on site A (the ThinkCentre).

These hold until the owner says otherwise. Code, reviews and lab testing may continue. The heartbeat authority was adopted (Inbox Q-20261210-04) and merged on `feat/kubernetes-failover` (206bdb35, pushed to the fork).

This is the first implementation increment of `two-site-failover-spec.md` (the spec). It builds and runs everything **only in the lab** on the dev VM at site E, in a k3d cluster under `/DATA/AppData/cliproxy-k8s-lab`, with fixture state and a fake provider. Production A is never touched.

## Goal

Two CLIProxy pods (lab node A and lab node B) in k3d, each with a `cliproxy-ha-agent` sidecar, competing for one lease in the three-member lab etcd. A local failover forwarder sends client traffic to whichever pod serves. Drills measure unplanned failover (proxy crash, proxy hang, node pause, node isolation) and a planned handover.

**In scope:**
- authority (lease, incarnation, renewal, self-fence, revoke on proxy death or hang, SIGTERM);
- planned handover attempts;
- the egress gateway;
- Gate H (admission, probes, fence cancellation);
- the minimal Gate R refusal when not the writer;
- the forwarder;
- the fake provider, image, manifests and drills.

**Out of scope (Increment 2+):**
- S2 replication (credentials, owner records, policy journal), the install API and barrier, intents;
- Gate P, the dispatch gate, the decorator, watcher replacement and `ha doctor`;
- the release controller, the bridge, the archive spool and the tracker sidecar.

The proxy still uses local fixture state per pod in this increment, so a failover keeps serving but does not yet carry conversation ownership.

## Repository layout (all fork-owned)

| Path | Work package | Content |
| --- | --- | --- |
| `ha/go.mod`, `ha/cmd/cliproxy-ha-agent/`, `ha/internal/{config,authority,handover,ipc,status,clock}/` | WP1 | Agent: config, etcd authority, handover attempts, IPC server, status/admin HTTP, main |
| `ha/internal/gateway/` | WP2 | CONNECT and absolute-form HTTP egress gateway with fence, allow-list and periodic re-validation hook (stdlib only) |
| `ops/ha-lab/forwarder/` | WP2 | `cliproxy-failover` prototype (own `go.mod`, stdlib only) |
| `internal/ha/`, `internal/api/server_ha.go`, `sdk/cliproxy/service_ha.go` | WP3 | Proxy side: IPC client, gate state, Gate H middleware, probes, fence cancellation, refused routes |
| `ops/ha-lab/fakeprovider/` | WP4 | Fake OpenAI-compatible provider (own `go.mod`, stdlib only) |
| `deploy/kubernetes/Dockerfile.ha`, `deploy/kubernetes/lab/` | WP4 | Image with proxy + agent; plain manifests for the lab |
| `ops/ha-lab/scripts/` | WP4 | Build, import, deploy, drills, timing capture |

**Upstream-shared lines allowed in Increment 1 (WP3 only):**
- `internal/api/server.go`: one middleware line next to `homeHeartbeatMiddleware`, plus one probe-route registration line;
- `sdk/cliproxy/service_lifecycle.go`: start the HA client before `StartAutoRefresh`, and mark startup complete at the main `select`;
- `sdk/cliproxy/auth/conductor_refresh.go`: one Gate R check at the start of `refreshAuthForRequestAtEpoch`.

Nothing else upstream-shared changes. The router's `go.mod` must not change: the proxy side uses the standard library only (plus packages already in `go.mod`).

## HA mode switch

HA mode is enabled only by the environment variable `CLIPROXY_HA_SOCKET` (path of the agent's Unix socket). Without it, nothing is installed and behaviour is byte-identical to today. `CLIPROXY_HA_MODE=observe|enforce` (default `enforce`) selects observe mode, in which gates log but never block. No config-struct change.

## IPC protocol v1 (Unix socket, newline-delimited JSON)

The agent listens on `CLIPROXY_HA_SOCKET` (mode 0600). The proxy connects once at start and keeps one connection, reconnecting with backoff (100 ms → 1 s). Every message is one JSON object with a `type`. Requests carry `id` (string); responses echo it. Unknown fields are ignored; unknown `type` gets `{"type":"error","id":…,"error":"unknown_type"}`.

| Direction | `type` | Fields | Meaning |
| --- | --- | --- | --- |
| proxy → agent | `hello` | `proto`=1, `pid`, `version` | First message. The agent records the PID (shared process namespace) for crash detection. |
| agent → proxy | `authority` | `seq` (int, increasing), `role` (`writer`\|`standby`\|`fenced`), `mode` (`observe`\|`enforce`), `incarnation` (int64, 0 if none), `valid_until_boottime_ns` (int64, 0 unless writer), `admission` (`open`\|`closed`), `freeze_reads` (bool), `handover_attempt` (string or empty) | Sent on every change and at least every 250 ms while writer. The proxy treats itself as writer only while `role=="writer"` **and** `now_boottime < valid_until_boottime_ns`. |
| agent → proxy | `command` | `id`, `op` (`fence_now`\|`close_admission`\|`freeze_reads`\|`reopen`\|`pause_background`\|`resume_background`) | Imperative changes; the proxy applies them and answers. |
| proxy → agent | `command_result` | `id`, `ok`, `error` | |
| agent → proxy | `query` | `id`, `what`=`drain` | |
| proxy → agent | `drain` | `id`, `admitted` (int), `dispatched` (int), `background_inflight` (int) | Current counters for the planned-handover drain. |

Liveness: the agent also polls `GET http://127.0.0.1:<proxy-port>/livez` every 500 ms (timeout 400 ms). A closed IPC connection plus a missing PID plus a refused `/livez` means "proxy gone".

`CLOCK_BOOTTIME`: both sides read it with `clock_gettime(CLOCK_BOOTTIME)` (Linux; build-tagged fallback to the monotonic clock elsewhere).

### IPC protocol v1.1 amendments (fix round 1, after code review)

These amendments are backward compatible: unknown fields are ignored, and `proto` stays 1.

1. **The drain reply gains `upgraded`** (int): the number of live hijacked connections (WebSockets and relay sockets) still open on the proxy.
2. **Honest freeze.**
   - On `freeze_reads`, the proxy first stops admitting turns on upgraded connections. It then closes every live hijacked connection, sending a WebSocket close frame with code 1012 where it can do so safely and otherwise just closing the TCP connection.
   - Only after that does it answer `command_result{ok:true}`.
   - The agent's drain sequence is:
     1. wait for `admitted == 0 && dispatched == 0` (4 s bound);
     2. send `freeze_reads`;
     3. re-query and require `admitted == 0 && dispatched == 0 && upgraded == 0` before the transfer.
   - Increment 1 limitation: a turn in progress on an upgraded connection is cut at the freeze. The dispatch gate in Increment 2 replaces this.
3. **Frames are authoritative after a reconnect.**
   - On every new IPC session the proxy drops all command overrides and follows the frame fields `admission` and `freeze_reads`.
   - The agent therefore sends `admission: closed` while it has a handover attempt prepared, draining or committed, and `freeze_reads: true` from the freeze until the attempt is resolved.
4. **Standby readiness needs a live session.** `/ready-k8s` reports standby only with a connected session that has received a frame in the last 1 s.
   - Writer status still lasts until `valid_until` after a session loss. This is safe because D < TTL.
   - The agent revokes its lease when, while it holds authority, the IPC session stays disconnected for `hang_threshold`. It is then ineligible for 30 s, as on a hang.
5. **Retire.**
   - New agent endpoint `POST /v1/retire` (token required), with the CLI form `cliproxy-ha-agent retire --config <file>`.
   - It latches the agent permanently ineligible. If the agent is writer, it sends `fence_now`, waits up to 1 s for the acknowledgement, then revokes.
   - Both lab containers get a `preStop` hook: the agent runs `retire`; the proxy runs `sleep 2`, so it is still alive to receive `fence_now`.
   - On SIGTERM without a prior retire, the agent revokes immediately when the proxy PID is gone, and otherwise after the last published `valid_until`.

## Fixed contracts between work packages

The work packages are built in parallel, so these names are fixed. Change them only through the integrator.

**Binaries and images**
- Proxy image (`deploy/kubernetes/Dockerfile.ha`):
  - proxy at `/CLIProxyAPI/CLIProxyAPI`, run as `/CLIProxyAPI/CLIProxyAPI --config /CLIProxyAPI/config.yaml`, listening on port 8317;
  - agent at `/usr/local/bin/cliproxy-ha-agent`, run as `cliproxy-ha-agent --config /etc/cliproxy-ha/agent.yaml`.
- Lab tools image (`ops/ha-lab/Dockerfile`): `/usr/local/bin/fakeprovider --listen :8080` and `/usr/local/bin/cliproxy-failover --config <file>`.

**Proxy environment**
- `CLIPROXY_HA_SOCKET=/run/cliproxy-ha/agent.sock`, an `emptyDir` shared by both containers.
- `CLIPROXY_HA_MODE=enforce|observe`.

**Agent YAML** (`ha/internal/config`; durations use Go syntax):

```yaml
node: a                      # a | b
prefix: /cliproxy-ha/v1/
etcd:
  endpoints: ["https://etcd-a:2379", "https://etcd-b:2379", "https://etcd-w:2379"]
  ca: /etc/cliproxy-ha/pki/ca.crt
  cert: /etc/cliproxy-ha/pki/client.crt
  key: /etc/cliproxy-ha/pki/client.key
  username: ""               # optional; if empty, the cert CN is the etcd user
  password_file: ""          # optional
lease_ttl_seconds: 5
renew_interval: 500ms
call_timeout: 400ms
self_fence: 4s
proxy:
  livez_url: http://127.0.0.1:8317/livez
  startupz_url: http://127.0.0.1:8317/startupz
  hang_threshold: 5s
socket: /run/cliproxy-ha/agent.sock
status:
  listen: 127.0.0.1:8318     # the lab may use 0.0.0.0:8318; every endpoint except /healthz requires the token
  token_file: /etc/cliproxy-ha/admin-token
gateway:
  listen: 127.0.0.1:18080
  standby_allow: []          # host or host:port entries
config_hash: lab-v1
```

**Agent HTTP API** (on `status.listen`)
- `GET /healthz` needs no token.
- With `Authorization: Bearer <token>`:
  - `GET /v1/status`;
  - `POST /v1/handover` with body `{"to":"b"}`, returning `{"attempt_id":…}`;
  - `GET /v1/handover/<id>`.

**Gateway Go API** (`ha/internal/gateway`, written by WP2, stdlib only):

```go
type Authority interface {
    Snapshot() (role string, incarnation int64, validUntilBoottimeNs int64)
    Revalidate(ctx context.Context) (incarnation int64, err error)
}
type Config struct {
    Listen             string
    StandbyAllow       []string
    RevalidateInterval time.Duration // default 250ms
    FenceGrace         time.Duration // default 500ms
}
func New(cfg Config, auth Authority, nowBoottimeNs func() int64) *Gateway
func (g *Gateway) Serve(ctx context.Context, ln net.Listener) error
func (g *Gateway) ListenAndServe(ctx context.Context) error
func (g *Gateway) Fence()                       // close all tunnels now; writer traffic stays refused until Snapshot reports writer with a valid deadline again
func (g *Gateway) CountersMap() map[string]int64
```

WP1 must not create files in `ha/internal/gateway`. Instead, WP1 adds a no-op `startGateway` in `ha/cmd/cliproxy-ha-agent/gateway_hook.go`, with this signature:

```go
func startGateway(ctx context.Context, cfg config.Gateway, auth gatewayAuthority, now func() int64) (gatewayHandle, error)
```

- `gatewayAuthority` has the same method set as `gateway.Authority`.
- `gatewayHandle` has `Fence()` and `CountersMap() map[string]int64`.
- WP1 declares both interfaces in its main package, outside `gateway_hook.go`.
- The integrator replaces the hook body with a call to `gateway.New(...).ListenAndServe` and resolves `ha/go.mod` in WP1's favour.

**Forwarder config** (JSON):

```json
{"listen":"127.0.0.1:28317",
 "backends":[{"name":"a","base_url":"http://<node-a>:8317","readyz_url":"http://<node-a>:8317/readyz"},
             {"name":"b","base_url":"http://<node-b>:8317","readyz_url":"http://<node-b>:8317/readyz"}],
 "hold_max":"10s","probe_interval":"250ms","probe_interval_holding":"100ms","probe_timeout":"200ms"}
```

- The forwarder reserves the path `/forwarder/status` and proxies every other path.

**`/readyz` body** (proxy): `{"state":"serving|draining|fenced|starting|standby","incarnation":N}`. Only `serving` returns HTTP 200.

## WP1: agent core (`ha/`)

**Config** (YAML file, flag `--config`; every field also overridable by flag):
- `node` (`a`|`b`);
- `etcd.endpoints` (list), `etcd.ca`, `etcd.cert`, `etcd.key`, optional `etcd.username`/`etcd.password_file` (otherwise the cert CN is the user);
- `prefix` (default `/cliproxy-ha/v1/`);
- `lease_ttl_seconds` (5), `renew_interval` (500 ms), `call_timeout` (400 ms), `self_fence` D (4 s);
- `proxy.livez_url`, `proxy.hang_threshold` (5 s);
- `socket`;
- `status.listen` (default `127.0.0.1:8318`), `status.token_file`;
- `gateway.listen` (`127.0.0.1:18080`), `gateway.standby_allow` (host list);
- `config_hash` (string; lab constant).

**Authority:**
- Implement §6.2 of the spec for keys `authority`, `seq`, `handover`, `maintenance/<node>` (read only in Increment 1), `s2/acquired` and `s2/config`:
  - each agent keeps its own lease granted (TTL 5 s, verify the server-returned TTL) and alive;
  - normal and directed acquisition as single transactions;
  - renewal every 500 ms to **all** endpoints in parallel with `LeaseKeepAliveOnce` (first success wins);
  - `valid_until = t_send + D` on `CLOCK_BOOTTIME`, published over IPC only while `/livez` answers.
- Proxy gone → close gateway tunnels and revoke immediately. Proxy hung → stop publishing `valid_until` at the first failure, revoke after the hang threshold. SIGTERM → fence, then revoke.
- Campaign eligibility (Increment 1 subset): proxy alive, `/startupz` 200, no maintenance key, `config_hash` ∈ `{active, previous, staged}` (create `s2/config` with `active=config_hash` if absent), not SIGTERMed, a former hung holder ineligible for 30 s.
- Standby: watch `authority` through the local endpoint list with `WithRequireLeader` plus progress requests every 500 ms, re-watch if silent for 1 s, and also `Get authority` every 500 ms.

**Handover** (§6.9, performed by the agent):
- Admin endpoint `POST /v1/handover` with body `{"to":"b"}` and header `Authorization: Bearer <token>` starts an attempt.
- Steps:
  1. commit `handover{attempt_id, from_incarnation, to, state: prepared, mode: normal}`;
  2. send `close_admission`; wait until `drain` reports `admitted == 0 && dispatched == 0` (bound 4 s);
  3. send `freeze_reads`, then re-check;
  4. transfer: `IF state == prepared AND CreateRevision(authority) == X THEN state = committed; delete authority`; otherwise cancel (`IF state == prepared THEN state = cancelled`) and send `reopen` only after the cancel committed.
- Deadline 5 s from `close_admission`.
- If the target has not acquired within 1.5 s after commit, cancel with a compare-and-swap on `state == committed` and re-acquire normally.
- `GET /v1/handover/<id>` reports the outcome and timings.

**Status:** `GET /v1/status` (token) returns role, incarnation, holder, `valid_until` margin, eligibility reasons, last transitions with timestamps, renewal latencies, gateway counters. `GET /healthz` returns 200 without a token.

**Tests:** unit tests with an embedded etcd (`go.etcd.io/etcd/server/v3/embed`, test-only) covering:
- acquisition races and fencing token compares;
- renewal through a dead endpoint;
- self-fence timing with a fake clock;
- revoke on proxy gone;
- handover commit, cancel and late-transfer exclusion.

## WP2: gateway and forwarder

**Gateway** (`ha/internal/gateway`, stdlib only). Interface to the agent:

```go
type Authority interface {
    // Snapshot returns the current role and the local deadline (boottime ns).
    Snapshot() (role string, incarnation int64, validUntil int64)
    // Revalidate performs one linearizable authority read; returns the incarnation seen (0 = none).
    Revalidate(ctx context.Context) (int64, error)
}
```

Behaviour per spec §6.3 Layer 2:
- writer: tunnels open while valid;
- every 250 ms one `Revalidate` for all tunnels: if it fails, fall back to the deadline; if it returns a different incarnation, close all;
- on fence, close all tunnels within 0.5 s and refuse new ones;
- standby: only `standby_allow` hosts;
- no other timeouts on established tunnels;
- supports `CONNECT host:port` and absolute-form plain HTTP requests (the lab fake provider is plain HTTP).

Expose `Fence()`, `Counters()`. Unit tests with a fake `Authority`.

**Forwarder** (`ops/ha-lab/forwarder`, own module, stdlib): requirements F1–F7 of spec §8.1. Specifics:
- config file (JSON or YAML) with listen address and an ordered backend list (`name`, `base_url`, `readyz_url`);
- `/readyz` state parsing (`serving`/`draining`/`fenced`/`starting`; HTTP 200 only for `serving`);
- non-overlapping probes (250 ms after the previous finished, 100 ms while holding);
- mark-down rules;
- cut sessions on mark-down, but not on draining;
- hold undispatched requests up to 10 s;
- re-hold 503 responses carrying `X-CLIProxy-Not-Admitted: 1` with a buffered body;
- WebSocket upgrade pass-through, SSE flushing, TCP keepalive, no stream timeouts;
- a local status endpoint `GET /forwarder/status`;
- structured log lines for mark-down and mark-up.

Unit tests with `httptest` backends.

## WP3: proxy side (main module)

- `internal/ha/`:
  - IPC client implementing the protocol above, with state machine and reconnect;
  - `Writer()`, `AdmissionOpen()`, `MayRefresh()` (writer and `valid_until − now ≥ 2 s`), `Mode()`;
  - an admitted-request counter, a dispatched counter (exported increment/decrement for later use) and a background in-flight counter;
  - a registry of admitted request cancel functions and hijacked `net.Conn`s;
  - `MarkStarted()`.
  - On losing writer status (deadline passed or `fence_now`): cancel all admitted contexts and close all hijacked connections.
- `internal/api/server_ha.go`:
  - a Gin middleware (Gate H) that in HA mode, when not writer or admission is closed, answers 503 with `Retry-After: 1` and `X-CLIProxy-Not-Admitted: 1` for business and management routes. Exempt paths: `/healthz`, `/livez`, `/startupz`, `/readyz`, `/ready-k8s`, `/management.html`.
  - Admitted requests get a cancellable context and are counted until the handler returns; the `ResponseWriter` is wrapped so `Hijack` registers the connection (counted out of the admitted count after upgrade); the response header `X-CLIProxy-Not-Admitted` is removed on admitted responses.
  - It refuses the management routes listed in spec §6.3 (config writes, plugin install/remove, credential file uploads and field edits, api-tools refresh); find the exact routes in `internal/api/server_management*.go`.
  - In observe mode it only logs what it would have done.
  - Probes per spec §6.12: `/livez`, `/startupz`, `/readyz` (JSON `{"state":…}` with 200 only for `serving`), `/ready-k8s` (200 for `serving` or when the agent reports standby eligibility; for Increment 1, 200 when role is `standby` or `serving`).
- `sdk/cliproxy/service_ha.go`: wiring from `CLIPROXY_HA_SOCKET`.
- Gate R: at the start of `refreshAuthForRequestAtEpoch`, if HA mode and `!MayRefresh()`, return a quiet not-writer error that sets no failure state (no `RefreshFailures`, `LastError`, `RequiresSignIn`, persist).
- Tests:
  - middleware behaviour (writer, fenced, closed, observe);
  - probe states;
  - cancellation of admitted contexts and hijacked connections on fence;
  - the Gate R refusal leaving auth state untouched;
  - HA off: no middleware installed, existing tests pass.
- Follow AGENTS.md: `gofmt`, `./scripts/go-limited.sh` for build and tests, no `log.Fatal`, English comments.

## WP4: fake provider, image, manifests, scripts

**Fake provider** (`ops/ha-lab/fakeprovider`, own module, stdlib), OpenAI-compatible:
- `GET /v1/models`;
- `POST /v1/chat/completions` and `POST /v1/responses`, streaming SSE when `stream:true`, with a configurable per-token delay (default 50 ms, header `X-Fake-Delay-Ms` overrides) and length;
- tagging every response with the API key it was called with;
- a counters endpoint `GET /_fake/counters` (requests per key, in-flight);
- `POST /_fake/reset`.

**Image** (`deploy/kubernetes/Dockerfile.ha`): multi-stage, builds `cmd/server` (the proxy, using the repository's normal build flags and `VERSION`/`COMMIT` args) and `ha/cmd/cliproxy-ha-agent`; runtime image based on the same base as the root `Dockerfile`; both binaries at known paths; runs as a dedicated non-root UID. A separate small image for the fake provider and the forwarder.

**Lab manifests** (`deploy/kubernetes/lab/`, plain YAML, namespace `cliproxy-lab`):
- ConfigMaps for proxy config per site and agent config per site (lab constants);
- a Secret created by a script from the lab PKI;
- Deployments `cliproxy-a` / `cliproxy-b`:
  - pinned by `nodeSelector` `cliproxy.lab/site`;
  - `hostNetwork: true`, `strategy: Recreate`, `shareProcessNamespace: true`;
  - containers `proxy` and `agent` sharing an `emptyDir` for the socket;
  - liveness `/livez`, startup `/startupz`, readiness `/ready-k8s`;
  - `HTTPS_PROXY` and the proxy's `proxy-url` set to the gateway;
- a Deployment plus Service for the fake provider.

The proxy config (fixture): `api-keys` with one lab client key; one `openai-compatibility` provider pointing at the fake provider Service with a lab API key and two model aliases; request logging off; account policy as in the repository default; no real credentials; `auth-dir` an `emptyDir`.

**Scripts** (`ops/ha-lab/scripts/`, bash, all refusing to touch anything outside the lab names):
- `build.sh`: docker build, then `k3d image import` into `cliproxy-lab`;
- `deploy.sh` / `undeploy.sh`;
- `forwarder.sh`: run the forwarder on the dev VM host on `127.0.0.1:28317`, with backends at the two node container IPs;
- `load.sh`: a request loop through the forwarder, logging per-request timestamps and status;
- drills, each printing the measured time from fault to the first successful request through the forwarder:
  - `drill-proxy-crash.sh` (kill the proxy process in A's pod);
  - `drill-proxy-hang.sh` (SIGSTOP the proxy);
  - `drill-node-pause.sh` (`docker pause` A's k3d node container);
  - `drill-node-isolate.sh` (disconnect A's node container from the network);
  - `drill-handover.sh` (POST to A's agent);
- `drill-all.sh`: runs each drill N times and writes `results/increment1-<ts>.md`.

## Integration and acceptance (on the dev VM)

1. Build images, deploy, verify both pods `Ready` (standby counts as ready via `/ready-k8s`), exactly one writer.
2. Through the forwarder, a request loop succeeds; `/v1/models` and a streamed `/v1/responses` work.
3. Drills, 10 runs each:
   - crash ≤ 2 s;
   - hang ≤ 7 s;
   - node pause and node isolation ≤ 10 s;
   - handover with no failed request in the loop.
   Report min, median and max.
4. During every drill: never two writers (agent status and etcd authority history), and no provider requests from the fenced pod after its deadline (fake provider counters per pod source).

## Status (2026-11-22)

Increment 1 is implemented, reviewed, fixed and drilled in the site-E lab. The code is on `feat/kubernetes-failover`, not pushed. The lab reports are copied under `.tmp/k8s-plan/increment1-import/` and `.tmp/k8s-plan/increment1-fix1-import/`.

- **Upstream footprint:** +32/−7 lines in 4 shared files. The main `go.mod` is unchanged.
- **Code reviews:** Opus (agent, gateway, forwarder) and Astra (proxy side). Fix round 1 resolved every blocker and most major findings.
- **Disk-backed drills after the fixes** (median / max):
  - crash 0.45 / 0.92 s;
  - hang 6.30 / 6.56 s;
  - node pause 5.18 / 5.58 s;
  - node isolation 5.38 / 11.3 s (2 misses, both during voter WAL stalls);
  - planned handover with 0 failed requests.
- **New drills:**
  - writer pod deletion within 3 s (5 of 5, outside storage stalls);
  - an idle WebSocket and a relay socket closed at the freeze, with the client reconnecting to B;
  - a 300 ms writer CPU stall did not cut SSE streams (10 of 10);
  - agent loss fenced A before its deadline in 5 of 5 runs.
- **Storage control:** with tmpfs voters, all 70 trials met their targets.

**Open items carried to Increment 2:**
1. **Credential state on HA refusal (review finding M4), now observed in the lab.**
   - After an agent-loss fence, a request refused by the gateway left the fixture credential marked unavailable (`egress refused`), so A answered 503 after it regained authority until the pod was recycled.
   - Gateway refusals and fence cancellations must never count as credential failures. This is a priority for Increment 2, because in production a fence could put every in-flight account into cooldown.
2. **Agent-loss campaign policy.** After an agent loss, either agent may win the new lease: B in 2 runs, A's restarted agent in 3, all at about 5 s. This is acceptable as is. Preferring B would need a campaign-policy change (operator decision).
3. **Separate network identities and nftables for the UID egress rule** (review finding M7).
4. **The WebSocket 1012 close and the dispatch gate**, so that in-progress turns on upgraded connections survive a handover.
5. **etcd leader-resume lease deletion** under WAN shaping (see spec §6.8).

## Status (2026-12-10)

A lab campaign ran on 2026-12-09/10 (no deploy). The full report is in `lab-results/campaign-final-20261210.md`.

**Fixed on `feat/kubernetes-failover` (`7b5e98fd`, local):**
- image pinning;
- M4 (HA refusals never damage credentials);
- retire hands over first;
- visible stream cuts;
- the forwarder hold at the switch.

**New finding E-1:** a resumed etcd leader revokes the writer's lease, which breaks the §6.2 safety premise.
- A lease-free heartbeat authority is prototyped on `ha/heartbeat-authority` (`89c55999`). It was reviewed and hardened, then compared with the lease build in the lab: E-1 deletions fell from 8/15 to 0/15.
- A 5.7 h soak on that build had 0 safety violations.
- It merges only with the owner's OK.

**Still open before any deploy:** Phase 1b voter fsync, the host prerequisites (chrony slew cap, etcd alarms and compaction), S2 replication, and the release controller.
