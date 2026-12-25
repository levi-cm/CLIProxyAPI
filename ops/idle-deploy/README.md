# Idle deployment and independent Codex verification

This is a one-shot, explicitly staged deployment controller. It never pulls or
merges upstream automatically. It deploys only the immutable Docker image and
source revision in its private release manifest.

The user authorized a five-minute period with no model API requests and a target
below 40 seconds of maintenance, including rollback. This task-specific budget
allows a short interruption; it does not make the existing router capable of a
zero-downtime listener handoff. Existing requests, SSE streams and WebSocket
connections must finish before the serving writer can stop.

## Never cut over by hand

On 2026-11-14 a manual `docker compose up -d --no-deps cli-proxy-api` recreated
the router and left it in State `created` (exit 0, nothing listening on 8317)
for about 20 minutes. Cause: earlier cutovers left the retired original
(`cli-proxy-api-rollback-TOKEN`) with the live compose labels; compose treated it
as an extra replica, removed it, recreated the service container and skipped the
start. Every agent routes its model traffic through this proxy, so the agent that
ran the command lost its connection and nobody rolled back.

Rules that follow from it:

- Every cutover goes through this runner. Never run `docker compose up`,
  `restart`, `stop` or `rm` against the production service for a deploy.
- The runner is a detached systemd unit with an independent watchdog. It never
  depends on the launching agent, which will lose its connection mid-cutover.
- After switching, the runner starts the container and requires, within about
  60 seconds after admission reopens, State `running`, `/healthz` 200 and an
  authenticated `/v1/models` 200 through the host port (plus commit and refill
  guards). Otherwise it restores the previous `.env` pin, `config.yaml` and image,
  starts that, verifies it the same way and keeps retrying until it serves.
- `status.json` in the report directory is the outcome: `deployed`,
  `rolled_back`, `original_retained`, `restaging_required`, or the loud
  `rolling_back` / `rollback_failed_retrying` with an `alert`.
- No runner container that carries the production compose labels is left
  behind: the retired original is removed after a verified deploy (its image is
  the rollback handle), a failed candidate after a verified rollback.
  Preparation removes stopped runner leftovers and refuses any other labelled
  container; preflight blocks if one appears.

## Compose-path dry run

Preparation also renders the production compose files (`docker compose config`)
under a separate project (`cliproxy-dryrun-TOKEN`) on a spare loopback port with
a credential-free fixture (empty auths and policy state), and runs
`docker compose up -d` original -> candidate -> original. Each step must exit 0,
reach State `running` and serve `/healthz`, an authenticated `/v1/models` and the
subagent-advice text and JSON within 60 seconds. A container left in `created`
fails at once. A release without this proof cannot be deployed. To run it alone:

```bash
sudo -n python3 ops/idle-deploy/main.py compose-dryrun --image IMAGE [--config STAGED.yaml]
```

## Staged configuration

`prepare --config PATH` (a file inside the project) pins a new `config.yaml`.
Fixture rehearsals start the candidate on it and the original on the live bytes.
During the cutover it is written in place (same inode) only after the old writer
stopped and before the candidate starts; any rollback restores the exact previous
bytes before the original restarts. An operator edit is never overwritten.

## Prepare, launch, inspect

Run from this isolated checkout, with all artifacts inside the project:

```bash
sudo -n python3 ops/idle-deploy/main.py prepare \
  --image cliproxyapi-fork:metadata-6be26d0e \
  --commit 6be26d0ef413437cdaff5ab1b7e79205dbc5851f
sudo -n python3 ops/idle-deploy/main.py launch \
  --release /DATA/AppData/CLIProxyAPI/ops-state/idle-deploy/RELEASE/release.json
sudo -n python3 ops/idle-deploy/main.py status \
  --release /DATA/AppData/CLIProxyAPI/ops-state/idle-deploy/RELEASE/release.json
```

Preparation copies protected configuration, credentials and state to private
fixture directories. Every test writer mounts those copies in a network-isolated
container. Production data is never mounted into a running test container.
A final production candidate may be pre-created with its real mounts, but stays
stopped until the old writer has exited and every ownership lock is free.

Preparation measures candidate and rollback startup, preserved owner state,
existing-connection retention at the admission gate, a full actual cutover, and
an independently triggered watchdog rollback against candidate-written fixture
state. Complete host gate code runs on a reserved unused host port; namespace
rules use the fixture's real port. No production port is gated in a rehearsal.
Preparation fails if configuration drifted or measured recovery leaves too little
margin. The fixture and private backups retain their existing credential access
restrictions. They are excluded from Git and Docker build contexts.

Launch creates a background systemd service named `cliproxy-idle-deploy-RELEASE`.
It waits for up to seven days and performs at most one deployment. Live status and
verification reports are in
`/DATA/AppData/CLIProxyAPI/output/verification/idle-deploy/RELEASE/`.
To cancel while still waiting, stop that exact service.

Deployments are single-flight per host. Every controller (idle watcher,
maintenance and interrupt worker) holds `ops-state/idle-deploy/watcher.lock` for
its whole lifetime, and the watchdog rescue holds it during recovery when it is
free. All three `launch` commands are serialized by `launch.lock` and refuse
while another controller holds the lock or any `cliproxy-idle-watchdog-*` unit
is active. A launch succeeds only after the worker, holding both the host and
release locks, writes `controller-ack.json` with its own systemd invocation ID.
Workers tolerate a launcher's momentary lock probe for two seconds. To replace
a waiting release with a newer combined one, stop the waiting unit first (only
while its status is `waiting_for_idle`), then launch the new release. The separate watchdog
retains responsibility for recovery if a cutover was already in progress.

When the operator explicitly requests deployment now, add `--now` to `launch`.
This skips the five-minute quiet period. Fresh healthy capture, no pending parser
state, zero active requests/connections, final admission/drain, writer fencing,
the measured 40-second budget and independent rollback watchdog remain required.

## Retire dormant client connections after the idle window

The default mode waits for every client connection to close naturally. When an
operator authorizes retirement of dormant client sockets, pin that policy during
preparation:

```bash
sudo -n python3 ops/idle-deploy/main.py prepare \
  --image cli-proxyapi-fork:backport-7bcd5867 \
  --commit 7bcd5867d9250f50ba8a25107cdea9a0f7cb6359 \
  --retire-idle-clients
```

Launch the resulting release normally, without `--now`. Retirement is stored in
the private manifest and exercised in both successful and forced-rollback fixture
rehearsals with a real idle client socket. It cannot be enabled as a launch flag.
The five-minute observed quiet window and zero authoritative active requests are
still required. After admission closes, existing client input is frozen, active
requests are checked again, and only then are dormant sockets retired, excluding
the exact pre-established control connection. Clients may need to reconnect;
durable conversation ownership, credentials, and journals remain in place.

The final drain still requires fresh healthy capture, no incomplete parser state,
zero active leases, and no remaining client connections. Intentional retirement
packets do not start another five-minute timer after all client input is frozen.
No monitoring exception applies to unknown, incomplete, upgraded, body-bearing,
or ambiguously sequenced traffic.

A fully parsed monitoring-only connection may end with a matching empty TCP reset
without resetting the idle window. A reset from unknown or business traffic still
resets it. Status includes `idle_required_seconds`, `retire_idle_clients`, capture
drop counts, and a persistent `last_block` with sanitized reason/counts. A normal
status heartbeat no longer hides the last deployment gate failure.

## Interrupting cutover (operator-authorized)

Production traffic may never reach zero. When the operator explicitly authorizes
interrupting in-flight requests, SSE streams and WebSockets, deploy a prepared
release with the separate interrupt controller instead of `main.py launch`:

```bash
sudo -n python3 ops/idle-deploy/main.py prepare \
  --image IMAGE --commit COMMIT --retire-idle-clients
sudo -n python3 ops/idle-deploy/interrupt.py launch \
  /DATA/AppData/CLIProxyAPI/ops-state/idle-deploy/RELEASE/release.json
```

`launch` starts the worker in the transient unit `cliproxy-idle-deploy-RELEASE`
(`KillMode=control-group`) and prints JSON; the worker cuts over immediately.
The release must be prepared with this controller version (`interrupt.py` hash
pinned) and less than 24 hours ago. `--retire-idle-clients` is recommended so the
fixture rehearsals exercise the same client freeze and `ss -K` path.

The first start after a long uptime imports legacy usage logs rotated since the
last start, which can take tens of seconds. The operator may then pin a longer
outage budget during preparation with `--outage-budget SECONDS` (at most 150).
Such a release keeps a fixed 35-second rollback reserve, waits that long for a
recovering original, measures rehearsal startups up to 45 seconds, and can only
be deployed by this interrupt controller; the idle and maintenance modes reject
any budget above 40 seconds. Its full fixture cutover cycle gives the candidate
the same window this controller grants (`validate_interrupt_timing`), gives a
recovering original the same wait as the real rollback, and requires a fixture
interruption below the budget minus 10 seconds; the idle modes keep the fixed
15-second window and 30-second limit.

Each `docker stop`, `start` and `rename` may take up to `DOCKER_TIMEOUT` (30
seconds): on a busy disk Docker records a state change seconds after the process
exited. The watchdog still bounds the whole outage, and its unit restarts until
one version serves, so a timed-out Docker call never ends a rollback.

The serving router saves its open history segment indexes only on a clean stop,
which the cutover performs before the candidate starts. The fixture is copied
mid-uptime, so `prepare` first starts the current image once on it, untimed (up
to 180 seconds), and stops it the way the cutover does; the timed starts then
see the state the cutover hands over (`handover_start_seconds` in
`rehearsal.json`). The original router's start in each full fixture cycle is
setup, not outage, and uses the same 16- or 45-second startup limit as the
timed starts.

Only the idle window, capture evidence and zero-activity/connection requirements
are removed. Everything else is the unchanged cutover: container, candidate,
config/.env, rehearsal and controller identity; measured timing budget;
independent watchdog and rescue; admission gates; writer fencing; readiness;
state preservation; `.env` image commit; ungating; journaling; `deployment.json`
and Codex verification. The old container must not use host networking.

- Automatic reset redemption is never interrupted. `redemption.lock` is taken
  before any other step; an in-flight redemption is awaited for up to 120 seconds,
  after which the attempt blocks without touching production.
- After admission closes, client input is frozen (control socket excepted), the
  authoritative active-request count and client connection count are journaled as
  `interrupted_requests` / `interrupted_connections`, and every other client TCP
  socket on the router ports is killed with `ss -K` in the old namespace.
- If client sockets remain after about three seconds, the attempt blocks before
  stop and the original is retained. The pre-stop window is six seconds and
  preflight refuses releases whose measured budget cannot absorb it.
- The journal and `failure.json` carry `mode: interrupt`. Interrupted clients must
  reconnect or retry; durable conversation ownership, credentials and journals are
  retained exactly as in the default mode.

## Idle and preservation rules

- A passive IPv4/IPv6 observer runs in the serving network namespace. It sends no
  API requests. Only a bounded request line and parser counters are retained;
  credentials, header values and business bodies are not logged or saved.
- Positively identified GET/HEAD health, model-list and management-read requests
  do not reset the timer. POSTs, model API calls, WebSocket upgrades, unknown
  protocols, malformed framing, reassembly uncertainty and capture drops do.
- Five minutes must be observed after the watcher starts. A stale/dead observer,
  incomplete request, active request lease or open/pending client connection
  blocks deployment in the default mode. Idle WebSockets close naturally unless
  dormant socket retirement was explicitly pinned during preparation.
- The controller rechecks the exact container, config/environment hashes, image,
  source identity, fresh rehearsal and controller file hashes. It never silently
  replaces a changed release or live configuration.
- Admission closes across loopback/LAN/Tailscale, host INPUT/OUTPUT/Docker traffic,
  root clients, IPv4/IPv6 and the old namespace. Existing connections are not
  reset. New connections are dropped silently (filter-table `DROP` of the SYN),
  not refused with a TCP reset: the client's kernel retransmits its SYN (Linux
  after about 1, 3, 7 and 15 seconds) and connects to whichever container serves
  once admission reopens, so a short cutover appears as connect latency. A
  dropped SYN never confirms a conntrack entry, so the retransmission is NATed
  afresh. Clients with a connect timeout shorter than the remaining outage still
  fail. Preparation proves in the old fixture namespace that a connection opened
  while closed is served after reopening. A final drain and fresh quiet
  observation happen before any stop.
- Both `owner.lock` and `history/writer.lock` are required; `redemption.lock` is
  briefly fenced only after an in-flight redemption has completed. Automatic
  redemption stays enabled. No policy mode or readonly switch is used to pause it.
- All three writer locks must be free after the old process exits. Readiness
  requires the reviewed source, working authenticated models/history, writable
  authority and mandatory `auto_expiring` settings with the original expiry guard.
- Credentials, bindings and policy journals stay in place. Config YAML changes
  only when a staged file was pinned during preparation (see above). The
  deployment image variable in `.env` changes in place after readiness. Rollback
  retains current durable state and never restores stale credential/journal copies.
- Existing binding owners, credential files and raw-history identity/length are
  checked before admission reopens. Full retained-history prefix hashes are
  compared afterward without extending the outage.

## Failure and timing behavior

An independent systemd watchdog has explicit 50ms timer accuracy, no randomized
extra delay and its own cgroup. Candidate readiness cannot consume the measured
rollback reserve. It kills only the stuck deployment worker, confirms exclusive
worker ownership and rereads the durable transaction before recovery.

Commit and rescue share a lock. A committed, restored or retained serving writer
is a terminal outcome: later firewall-cleanup retries never stop it again. Rule
cleanup uses bounded xtables waits, checks errors, and positively verifies both
host rule sets before recording the interruption as finished. A transient cleanup
failure leaves the independent rescue service retrying.

The entire interruption is measured from admission gating to confirmed ungating.
The target below 40 seconds is supported by complete isolated rehearsals and a
recovery reserve; arbitrary host/kernel/Docker failure cannot be promised a fixed
recovery time. Every actual measured result is retained rather than reported as
zero downtime.

## Post-deployment verification

After reopening admission, deterministic real checks verify all interfaces, a
genuine pre-deployment encrypted continuation on its same durable owner, complete
SSE, standard-client output, two native WebSocket turns, history and mandatory
refills. Opaque continuation data stays in the private release directory.

The controller then launches a fresh ephemeral Codex session using the existing
`cod` saved-ChatGPT-login entrypoint. That verifier is independent of the router's
model provider, so a broken router cannot prevent the verification session from
starting. Its writable workspace is the report directory, with network access
for read-only probes. Production mutations, restarts, refills and credential
printing are explicitly forbidden. It independently checks the live commit and
interfaces and reviews sanitized protocol/ownership evidence. Its JSON verdict
and private session log are retained.

Failed or inconclusive extended verification is reported explicitly. It never
causes an immediate restart after clients have been readmitted. Automatic
rollback happens on any pre-admission readiness failure, and after readmission
only when the bounded host check (State running, `/healthz`, authenticated
`/v1/models`) fails for 60 seconds, which means clients are already failing.
A later repair or rollback requires another safely drained release.

## Validation

```bash
TMPDIR=/DATA/AppData/CLIProxyAPI/.tmp \
  python3 -m unittest discover -s ops/idle-deploy -p 'test_*.py' -v
```

Synthetic tests exercise traffic privacy/classification, malformed and fragmented
HTTP, IPv4/IPv6, capture uncertainty, model-vs-health behavior, idle freshness,
writer exclusion, cutover ordering, rollback failure phases, watchdog commit races,
xtables errors, surviving gates and terminal recovery idempotency. Full isolated
Docker/systemd rehearsals are required separately before a release can be armed.
