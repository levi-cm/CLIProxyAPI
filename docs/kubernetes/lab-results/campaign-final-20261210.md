# HA lab campaign, 2026-12-09/10: final report

This was lab-only testing of the two-site Kubernetes HA setup, in the k3d lab on the site-E VM.
- **Nothing deployed:** the live CLIProxyAPI, its config and its accounts were not touched.
- **Nothing pushed.**
- **Lab state:** stopped at the end (all 7 containers exited).
- **Workers:** Opus workers and reviewers throughout.

All reports are in `$LAB/results/` on the lab VM. Copies of the main ones are next to this file.

## What was tested

| Area | Runs |
| --- | --- |
| Lab restore after the disk-pressure image loss | root cause, image pinning, forced-GC check |
| Standard failover drills (crash, hang, node pause, node isolation, planned handover) | `drill-all` × 10 on three builds, plus a 5-run baseline |
| etcd faults: one voter down, leader pause, quorum loss, all voters restarted, witness replacement, lease checkpointing | 28 runs (L1) + 15 + 15 E-1 trials (lease vs heartbeat) + E2/E3 rechecks |
| Restarts and reboots (R1–R7): node reboot, control plane down, full power cycle in both orders, rolling restart, crash loop, standby agent loss | 3 runs each on the lease build, 1 each on the heartbeat build |
| Agent loss and writer pod deletion | 29 agent-loss runs and 20 pod deletions across builds |
| Session and quota continuity across failover | handover, crash, isolation |
| Soak on the heartbeat build | 5.7 h, 34 random faults, 133,532 requests |

## What broke and was fixed

All fixes are on the local `feat/kubernetes-failover` branch unless stated otherwise.

1. **Lab images lost under disk pressure.** On 2026-11-23 kubelet's image GC and evictions left the pair down for 16 days.
   - **Fix:** imported images are now pinned (`4dc68678`).
   - **Production:** pin release images, and size the disk alert below the GC watermark.
2. **M4: HA refusals damaged credentials.**
   - **Lab reproduction:** an etcd fault caused a 30-minute cooldown of the only credential, while `/readyz` said serving, so there was no failover.
   - **Fix:** the gateway sends tagged 503 refusals, the proxy recognises them only through transport hooks bound to the gateway address and protocol, and credential accounting skips all HA refusals. 11 commits.
   - **Review:** three Opus review rounds; the final scores were 8 and 7, with the remaining edge cases documented.
   - **Lab:** verified in 23 runs, 0 credential marks.
3. **E-1: a resumed etcd leader revokes the writer's lease** (etcd bug #22714, unfixed in 3.7.4).
   - **Frequency:** 8 of 15 trials, with B taking over in 6.
   - **Why it matters for safety:** A's own deadline was still 3–4 s ahead, so "one writer" depended on how fast A noticed.
   - **Fix (prototype, not merged):** a lease-free heartbeat authority on `ha/heartbeat-authority` (`89c55999`).
   - **Review:** reviewed twice and verified once. The hardening enforces the D/W relation across sites, a clock-rate guard, a legacy-lease guard and release retries.
   - **Lab A/B:** E-1 deletions went from 8/15 to **0/15**, and agent loss went to B 5/5, against 7/11 on the lease build. Medians were equal or better.
4. **Writer pod deletion cut in-flight requests.**
   - **Fix:** retire now hands over first, with a bound.
   - **Lab:** 0 failed requests, and B served within ≤ 2.1 s.
5. **Fence-cut streams ended silently,** so a truncated answer looked complete.
   - **Fix:** the connection is now aborted visibly.
   - **Lab:** 0 silent endings in 164 probe streams.
6. **The forwarder answered 502 at the A→B switch** for a request that had sent no bytes.
   - **Fix:** it now holds and replays such requests.
7. **Lab tooling:** a forwarder retry loop at about 650 transitions/s, etcd read timeouts, and stream classification, among about 15 harness fixes.

## The soak (heartbeat build, 5.7 h)

- **Safety:** 0 safety violations and 0 mixed authority histories.
- **Fault results:**

  | Fault | Result |
  | --- | --- |
  | Proxy crash | median 0.45 s |
  | Node pause | 5.6 s |
  | Node isolation | 5.4 s |
  | Pod delete | 0.65 s |
  | Handover | 0.44 s, 0 failed requests |
  | etcd voter stop and leader pause | 9 of 9 with 0 failed requests and no authority change |
  | Proxy hang | median 8.2 s |

- **Misses:** 4 target misses (two hangs, one node pause, one node isolation), all during storage stalls.
- **Errors:** 954 of 133,532 requests failed (0.71 %).
  - Most fell outside fault windows. The writer self-fences during the lab disk's 7–15 s `fdatasync` stalls.
  - I/O pressure "full" was above 20 % for 38 % of the soak and peaked at 93 %.
- **Resources:** RSS and file-descriptor counts showed no leak trend. etcd grows by 12.5k revisions/h and its database by about 365 KB/h, so compaction and defragmentation are required.
- **How it ended:** the soak stopped after fault 34 of 35, when a cleanup timed out at I/O pressure "full" of about 80 %.
  - **Fault 17** was a false positive in the harness's ordering check: handover committed, then retire, then B acquired, with 0 failed requests.

## Open, or still unproven before any deploy

1. **Decision: adopt the heartbeat authority?** If yes, merge `ha/heartbeat-authority` and apply the spec amendment (`spec-amendment-heartbeat-authority-20261209T214020Z.md`).
2. **Real voter disks (Phase 1b).**
   - The heartbeat build fences the writer on any storage stall longer than about 4 s. Every lab miss was a stall on the shared disk.
   - Measure WAL fsync p99 below 25 ms on site A, site B and witness W. Site A's disk is nearly full.
3. **Host prerequisites:**
   - chrony with a capped `maxslewrate`; timesyncd is not allowed;
   - no suspend;
   - etcd auto-compaction and defragmentation, with NOSPACE and CORRUPT alarm monitoring, because a full etcd now means an outage after 4 s.
4. **S2 replication (Increment 2).** Conversation-to-account binding survives a failover only by chance today. Quota knowledge is lost, which costs one extra 429 per exhausted key.
5. **Long streams** are still cut by an unplanned writer deletion after the 4 s drain. The idle-gated release controller is not built.
6. **Smaller open items:**
   - The gateway's unexplained `unexpected EOF` cuts (diagnostics are now in place).
   - After a cold start against a provider that isn't listening yet, there is a 60 s credential cooldown (R4a).
   - kubelet's crash back-off.
7. **Not tested at all:**
   - a real WAN between two hosts (only netem on one VM with one shared clock and disk);
   - the Windows forwarder;
   - WebSocket turns in progress across a handover (the dispatch gate);
   - the bootstrap and rollback rehearsal (Q18);
   - separate UIDs and nftables (M7).

## Branches (local only, not pushed)

| Branch | Tip | Content |
| --- | --- | --- |
| `feat/kubernetes-failover` | `7b5e98fd` | Increment 1 plus all the fixes above; lease authority. |
| `ha/heartbeat-authority` | `89c55999` | Heartbeat authority prototype; needs the owner's OK to merge. |
| `lab/heartbeat-ab` | `8a408463` | Lab-only merge of the two, used for the A/B and the soak. |

**Upstream-shared footprint:** 11 non-test files, +66/−9 against `4dfd6dbf`. The main `go.mod` is unchanged.
