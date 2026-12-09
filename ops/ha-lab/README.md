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

- **Cap the time daemon's slew rate.** With chrony, set `maxslewrate 500` or lower; chrony's default is 83333 ppm. Any other daemon must keep the kernel's frequency and PLL offset correction within the bound.
- **Do not suspend or hibernate** site A or site B. The proof treats a pause as a stalled process on a running host. Host suspend, and a freeze of the whole VM, are outside it.
- **Share one time namespace.** The agent and the proxy compare deadlines on `CLOCK_BOOTTIME`, so both must read the same clock. Containers in one Pod do this by default; never give either of them time namespace offsets.

The agent reads the kernel clock discipline (`adjtimex`) at start-up and logs it as `clock_discipline`. It reads it again before every campaign and every deadline extension. If the rate bound, plus 100 ppm for the oscillator itself, exceeds `max_clock_rate_ppm`, or the read fails, it logs `clock_rate_exceeded`, stops campaigning and lets its deadline lapse until `clock_rate_restored`. The read is a snapshot, so the daemon cap above is still required.

The lab nodes are containers on the lab VM and share its kernel clock. The VM runs `systemd-timesyncd`, which has not synchronized (`STA_UNSYNC`). On 2026-12-09 its discipline was idle: tick 10000, frequency 0, offset 0, time constant 2. That is a bound of 100 ppm, below the default limit. If timesyncd starts correcting a large offset, its PLL can briefly exceed 1000 ppm, and the agents will then refuse to campaign or extend until the correction settles.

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

Run `ops/ha-lab/scripts/drill.sh fix1 all` for the fix-round scenarios. Use `ops/ha-lab/scripts/drill.sh fix1 --help` for individual drills and their run-count override. These scenarios add proxy readiness, socket, retirement and stream evidence to the usual authority history.

The Markdown report and raw CSV and JSON evidence are under `$LAB/results/increment1-*`. The report includes misses and reports min, median, nearest-rank p95 and max over completed measurements. The safety checks bisect the drill window's etcd revisions to find every authority change (heartbeats add several revisions per second, and the acquired marker that every acquisition rewrites makes the bisection exact), compare sampled agent incarnations to that history, and compare the provider's last A arrival to the latest observed A writer deadline and first B success. A heartbeat between samples can make the observed cutoff earlier than the actual deadline. Agent polling has sampling gaps during failures, so the report records the observed status and authority evidence at their respective resolutions. An absent sample, missing source attribution, reset counter epoch, or incomplete authority history can fail the trial. In a heartbeat build, a takeover must overwrite A's key and a handover must delete it before B acquires. A lease build deletes it on every change. A history with both lease-backed and lease-free entries fails, because the sites run different builds. A window that etcd has already compacted stops the trial with a `HistoryCompacted` error. This timing covers the local fixture and the specified lab faults.

Each drill releases its fault and waits for ready proxies and a single A writer before allowing the next run. After measuring a crash and recording its evidence, the drill recreates A's pod while B holds authority to reset kubelet's cumulative restart backoff. After measuring isolation, cleanup restores A's bridge address and restarts its lab k3d container to rebuild the flannel routes lost when Docker replaced its interface. Hang cleanup sends SIGCONT to the proxy. If cleanup fails, the suite stops and retains the evidence. If a non-catchable interruption leaves a fault in place, use `node-fault.sh unpause` or `node-fault.sh reconnect` from the scripts directory for the corresponding fault. For a stopped proxy process, send SIGCONT using the process-identification logic in `proxy-signal.sh` through the lab kubeconfig and the A pod's agent container.

```bash
ops/ha-lab/scripts/undeploy.sh
```

Stop the foreground forwarder with Ctrl-C. Undeploy removes the two site deployments, fixture provider, and their Kubernetes configuration. `--fake-only` removes just the fixture deployment and Service. The infrastructure namespace, etcd, lab images, local keys and results are available for the next run.
