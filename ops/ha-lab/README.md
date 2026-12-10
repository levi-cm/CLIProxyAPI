# CLIProxyAPI Increment 1 failover lab

Run these commands from the integrated worktree on the lab VM. The infrastructure README in `$LAB` describes the k3d cluster, network, fixture PKI, TLS etcd services and local toolchain. The images and scripts use the local `cliproxy-lab` cluster and the namespace of the same name. The namespace and etcd services come from the infrastructure setup.

## Prepare and deploy

Set `LAB` if the infrastructure uses a different directory. Fill in `$LAB/lab.env` using the infrastructure README and [lab.env.example](../../deploy/kubernetes/lab/lab.env.example). Treat this Bash file as local configuration and keep it outside Git. Recheck the node labels and Docker bridge addresses after recreating the cluster.

```bash
export LAB=/DATA/AppData/cliproxy-k8s-lab
ops/ha-lab/scripts/build.sh
ops/ha-lab/scripts/deploy.sh --dry-run
ops/ha-lab/scripts/deploy.sh
```

Both nested modules, the HA agent and forwarder, must be present for a full build. `build.sh --fake-only` builds and imports just the fake-provider target under the lab tools tag. `deploy.sh --fake-only` deploys the fixture and verifies Service DNS plus source-address preservation from host-network Pods on both sites. The provider runs on the k3s server, outside the site A and B fault targets. Its NodePort selects only the local endpoint on that server. The proxy accesses it through the local egress gateway.

The full deploy creates the client key, provider key and admin token under `$LAB/.secrets/wp4` by default. It uploads the fixture agent certificate and token to the lab namespace. Each proxy uses an ephemeral auth directory, repository account-policy defaults, and `--local-model` for the embedded model catalog. After importing changed dev-tagged images or changing the mounted configuration, undeploy and redeploy to recreate the containers and refresh the ConfigMap subpath mounts.

## Host clocks

The heartbeat authority's safety proof bounds how fast each site's `CLOCK_BOOTTIME` can run against real time. The agent's `max_clock_rate_ppm` (default 1000) sets that bound, and the standby stretches its takeover wait by `(1 + ρ) / (1 - ρ)`. Every host that runs an agent must keep to these rules:

- **Run chrony with a capped slew rate.** Set `maxslewrate 500` or lower; chrony's default is 83333 ppm. Do not use `systemd-timesyncd` on site A or site B: it has no slew cap, and the kernel PLL it drives slews offset / 2^(2 + time constant) per second, about 2.5–10 % for an offset up to 0.4 s at time constants 0–2. For production this is a deployment precondition, checked on every host that runs an agent before rollout: chrony is the active time daemon, its `maxslewrate` is set, timesyncd is disabled, and the agent's `clock_discipline` log line shows a bound below `max_clock_rate_ppm`.
- **Do not suspend or hibernate** site A or site B. The proof treats a pause as a stalled process on a running host. Host suspend, and a freeze of the whole VM, are outside it.
- **Share one time namespace.** The agent and the proxy compare deadlines on `CLOCK_BOOTTIME`, so both must read the same clock. Containers in one Pod do this by default; never give either of them time namespace offsets.

The agent reads the kernel clock discipline (`adjtimex`) at start-up and logs it as `clock_discipline`. It samples it again every 25 ms in its publish loop, at every authority poll, and before every campaign and deadline extension. If the rate bound, plus 100 ppm for the oscillator itself, exceeds `max_clock_rate_ppm`, or the read fails, it logs `clock_rate_exceeded` and, until `clock_rate_restored`:

- does not campaign;
- as writer, ends its deadline at once, the same way its local deadline does (the proxy and gateway fence), and sends no heartbeat. It serves again after its next confirmed heartbeat once the samples pass;
- as standby, restarts its takeover wait. The wait counts only from the first passing sample after the last failed one.

The samples are discrete, and if the agent itself stalls, the proxy runs out its last deadline without them. The daemon cap above is what bounds the rate between samples, so it stays required.

The lab nodes are containers on the lab VM and share its kernel clock. The VM runs `systemd-timesyncd`, which has not synchronized (`STA_UNSYNC`). On 2026-12-09 its discipline was idle: tick 10000, frequency 0, offset 0, time constant 2. That is a bound of 100 ppm, below the default limit. If timesyncd starts correcting a large offset, its PLL can exceed 1000 ppm for a while (up to about 10 %, see above). The writer then fences and both agents refuse to campaign until the correction settles. This is acceptable in the lab only.

## Drive requests and run drills

Run the forwarder in a foreground terminal and keep it running.

```bash
ops/ha-lab/scripts/forwarder.sh
```

The forwarder listens on `127.0.0.1:28317`. The script uses `$LAB/.tools/bin/cliproxy-failover` when installed, or runs the binary from the tools image. In a second terminal, check fixture aliases, Responses SSE, backend attribution and CSV output.

```bash
ops/ha-lab/scripts/verify-proxy.sh
ops/ha-lab/scripts/load.sh "$LAB/results/manual-load.csv" --count 20
ops/ha-lab/scripts/drill-all.sh 10
```

Run `drill-proxy-crash.sh`, `drill-proxy-hang.sh`, `drill-node-pause.sh`, `drill-node-isolate.sh`, or `drill-handover.sh` for a single scenario. Use `drill.sh etcd-leader-pause` to pause the current lab etcd leader for six seconds and record any self-fence at A. Each accepts an optional run count. Leave other load loops idle during measurement. Each drill runs `load.sh` and waits for A to serve before injecting the fault. The five site-level drills time the first completed fixture request from B, using the fixture's observed socket source address to attribute it. HTTP status 0 in the CSV denotes a transport failure and a blank backend denotes unavailable attribution. The CSV records request timing on the VM's boot clock and the JSON records fault start and acknowledgement on that clock.

Run `ops/ha-lab/scripts/drill.sh fix1 all` for the fix-round scenarios. Use `ops/ha-lab/scripts/drill.sh fix1 --help` for individual drills and their run-count override. These scenarios add proxy readiness, socket, retirement and stream evidence to the usual authority history. Agent loss also runs streamed chat and streamed Responses probes and fails a run in which any stream ends silently.

Run `ops/ha-lab/scripts/drill.sh etcd e1` through `e6` for the etcd member fault suite under steady chat, chat SSE and Responses SSE load (`drill.sh etcd --help` lists the cases; an optional run count follows the case). It records the writer's renewal gap and deadline margin, authority changes, fences, failed requests, quorum and recovery times, etcd stall messages and `/proc/pressure/io`, and checks the same safety invariants as the site-level drills. Each streamed request is recorded as completed, error (status, error event, transport abort, or both) or silent: a clean end with neither a completion nor an error event, which fails the run because a client cannot tell it from a short answer. E5 runs an operator script under load with `--command`. E6 adds netem to every voter; pass `--checkpoint on` only when the running members have the `LeaseCheckpoint` and `LeaseCheckpointPersist` feature gates. Results are under `$LAB/results/etcd-*`. A cleanup failure stops the suite and keeps the evidence.

The Markdown report and raw CSV and JSON evidence are under `$LAB/results/increment1-*`. The report includes misses and reports min, median, nearest-rank p95 and max over completed measurements. The safety checks bisect the drill window's etcd revisions to find every authority change (heartbeats add several revisions per second, and the acquired marker that every acquisition rewrites makes the bisection exact), compare sampled agent incarnations to that history, and compare the provider's last A arrival to the latest observed A writer deadline and first B success. A heartbeat between samples can make the observed cutoff earlier than the actual deadline. Agent polling has sampling gaps during failures, so the report records the observed status and authority evidence at their respective resolutions. An absent sample, missing source attribution, reset counter epoch, or incomplete authority history can fail the trial. In a heartbeat build, a takeover must overwrite A's key and a handover must delete it before B acquires. A lease build deletes it on every change. A history with both lease-backed and lease-free entries fails, because the sites run different builds. A window that etcd has already compacted stops the trial with a `HistoryCompacted` error. This timing covers the local fixture and the specified lab faults.

Each drill releases its fault and waits for ready proxies and a single A writer before allowing the next run. After measuring a crash and recording its evidence, the drill recreates A's pod while B holds authority to reset kubelet's cumulative restart backoff. After measuring isolation, cleanup restores A's bridge address and restarts its lab k3d container to rebuild the flannel routes lost when Docker replaced its interface. Hang cleanup sends SIGCONT to the proxy. If cleanup fails, the suite stops and retains the evidence. If a non-catchable interruption leaves a fault in place, use `node-fault.sh unpause` or `node-fault.sh reconnect` from the scripts directory for the corresponding fault. For a stopped proxy process, send SIGCONT using the process-identification logic in `proxy-signal.sh` through the lab kubeconfig and the A pod's agent container.

## Writer pod shutdown

When a pod is deleted, rolled or evicted, the agent's preStop hook runs `cliproxy-ha-agent retire`. On a writer, retire first hands authority to the other site with a planned handover through the agent API, so admitted requests drain before the fence. It reads `GET /v1/status`, starts `POST /v1/handover`, and polls `GET /v1/handover/<id>`. It then runs the usual retire (fence, then lease revoke) as soon as the attempt commits, fails, or reaches `retire_handover_timeout` (default `20s`, `0s` disables). An attempt cancelled with `drain_deadline` is retried within the bound, because a long request may end in the next 4 s drain. A standby, or an agent whose status call fails, retires at once.

The proxy's preStop waits up to 28 s for `/run/cliproxy-ha/retired`, which retire creates when it exits. The proxy closes its HTTP server as soon as it receives SIGTERM, so it must outlive the handover; a fixed sleep would also delay every standby deletion. The agent removes a stale marker when it starts.

Keep `terminationGracePeriodSeconds` at least `retire_handover_timeout` plus the retire budget (`self_fence` + 0.5 s fence slack + 3 × `call_timeout` + 1 s, 6.7 s in the lab) plus a margin to stop both containers. Keep the proxy's wait cap between the agent's worst case and the grace period. The lab uses a 20 s bound, a 28 s cap and a 30 s grace period. Change the three together.

Retire's own output stays in the hook; kubelet shows it only in a `FailedPreStopHook` event. The agent log shows the sequence: `handover_transition` (prepared, draining, committed, then acquired, or cancelled with its reason), then `retire_received` with `handover` set to `committed`, `failed`, `timeout`, `skipped` or `disabled`, then `authority_transition` with reason `retire`, and `authority_revoked`.

Production trade-off:

- A longer bound protects longer streams, but every writer rollout, drain or eviction can then take that long, and the grace period grows with it. A rolling restart of both sites pays it once per writer. With the `Recreate` strategy, the site has no replacement pod until the old one is gone.
- Each attempt drains for at most 4 s (the handover drain limit, matched to the forwarder's 10 s hold). A retry helps only if all admitted work ends inside one drain window. Requests held during a drain are admitted in the short reopen before the next attempt. Under steady traffic of long streams, the streams still in flight when the bound ends are cut. To protect minute-long streams, hand over before the rollout, or make the drain limit configurable (a handover change, with a matching forwarder hold).
- Retire cannot see whether the peer is eligible. If the peer cannot take over, the attempt still commits, and neither site writes until the replacement pod acquires. The committed attempt is cancelled after 1.5 s, by the old agent if it is still running, otherwise by the replacement agent's recovery. This is the outage of a plain retire, plus up to that 1.5 s.

## Continuity, restart and soak drills

These tools need the fake-provider image and proxy template from this branch. Run `build.sh` (or `build.sh --fake-only` when only the fake provider changed), then `undeploy.sh` and `deploy.sh`. The deploy adds the two Codex fixture keys (`codex-key-1`, `codex-key-2`) under the fixtures directory and a `lab-codex` group with session affinity to the proxy configuration. Keep the forwarder running and no other load or drill active. All three tools take the drill lock through `drill.sh`, so they never overlap with another drill.

```bash
ops/ha-lab/scripts/drill.sh continuity                 # handover, proxy-crash, node-isolate
ops/ha-lab/scripts/drill.sh continuity handover --skip-quota
ops/ha-lab/scripts/drill.sh restart                    # R1 to R7, R4 runs as R4a and R4b
ops/ha-lab/scripts/drill.sh restart R5 R7 --observe-s 60
python3 ops/ha-lab/scripts/soak.py --dry-run --duration 6h --fault-interval 10m --seed 7
```

`drill.sh continuity` runs Responses conversations on A with encrypted reasoning replayed by the client, moves the writer to B with the chosen fault and sends the next turn to B. The fake provider binds the reasoning token and `previous_response_id` to the upstream key, so the report says whether each conversation continued, failed, or continued only because B happened to pick the same key. Its quota part exhausts key 1 while A writes (`--quota-seconds`, default 90) and counts B's extra key 1 attempts after the fault. Session affinity and the learned quota state are process-local, so failures after a failover are expected findings, not tool errors. The run takes about 15 minutes for all three scenarios. The report is `$LAB/results/continuity-<UTC>-<pid>.md`, with raw evidence in the folder of the same name.

`drill.sh restart` power-cycles site nodes (R1 A, R2 B), stops the k3d server and crashes A without the API (R3), stops and starts the whole lab with `$LAB/scripts/lab.sh` in both orders (R4a starts etcd before the nodes, R4b starts the nodes and holds etcd down for `--etcd-down-s`), rolls both deployments (R5), crash-loops A five times within 60 s (R6) and kills B's standby agent (R7). Each case runs under steady forwarder load and is checked for never two writers, no provider traffic from a fenced site and exactly one writer plus one standby at the end. The case is then cleaned up with A restored as writer. A case that leaves the lab unclean or records a violation stops the remaining cases, which are reported as not run. The full run takes about 35 to 45 minutes, and R4 alone about 10. The report is `$LAB/results/restart-<UTC>-<pid>.md`.

`drill.sh soak` runs five client loops through the forwarder for the whole soak: chat, streamed chat, Responses, streamed Responses, and a Responses WebSocket that reconnects every 20 turns. One fault runs per `--fault-interval`, drawn from a seeded shuffle of proxy crash, proxy hang, node pause, node isolation, handover, writer pod delete, one etcd voter stop and etcd leader pause (`--faults` picks a subset). Each fault reuses the existing drill with its recovery target and invariant checks, then waits for one writer plus one standby. Every `--sample-interval` seconds (default 30) it records proxy and agent RSS and FDs on both sites, forwarder counters, etcd DB size, revision, lease count and slow WAL fsyncs, fake-provider counters and success rate, and host IO pressure. `soak.py --dry-run` prints the schedule and the commands each fault would run. Call it directly as shown above: it needs no lab environment and never touches the lab, whereas `drill.sh` checks the topology and takes the drill lock first. Start a real soak detached so it survives the shell:

```bash
setsid nohup ops/ha-lab/scripts/drill.sh soak --duration 6h --fault-interval 10m --seed 7 \
    --out "$LAB/results/soak-7" > "$LAB/results/soak-7.log" 2>&1 < /dev/null &
tail -f "$LAB/results/soak-7.log"; cat "$LAB/results/soak-7/progress.json"
```

`--out` must be a new directory. It receives `soak.jsonl` (start, sample, fault, anomaly, violation and end records, fsynced as written), `progress.json`, `summary.md` (error budget, recovery per fault type, resource trends and anomalies, rewritten every ten samples and after each fault), `traffic.csv`, and one evidence folder per fault. A soak never resumes; start a new one with a new `--out`. A target miss or failed request is recorded and the soak continues. A safety violation (two writers, provider traffic from a fenced site after its deadline, B serving without an authority change, or a lab not restored to one writer plus one standby) stops the soak at once and leaves the lab as it is (no restore, handback or pod recycle), with a banner on stderr. Exit codes: 0 passed, 1 completed with findings, 2 aborted (interrupt or cleanup failure), 3 safety violation. SIGTERM or Ctrl-C ends the soak after the current step and still writes the summary. The run takes the requested duration plus about two minutes for the start and end checks.

```bash
ops/ha-lab/scripts/undeploy.sh
```

Stop the foreground forwarder with Ctrl-C. Undeploy removes the two site deployments, fixture provider, and their Kubernetes configuration. `--fake-only` removes just the fixture deployment and Service. The infrastructure namespace, etcd, lab images, local keys and results are available for the next run.
