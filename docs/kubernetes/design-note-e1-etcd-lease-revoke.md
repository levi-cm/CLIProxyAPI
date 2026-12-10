# Design note: E-1, a resumed etcd leader revokes the writer's lease

Date 2026-12-09. Analysis only; spec and code unchanged. etcd citations are tag `v3.6.17` unless noted. `release-3.6` head, `v3.7.4` (2026-11-19) and `main` carry identical code (`main` server.go:854–914). Spec citations refer to `two-site-failover-spec.md`.

## 1. Mechanism: confirmed, with refinements

| # | Claim | Verdict | etcd source |
| --- | --- | --- | --- |
| 1 | Keep-alives reach only the leader's lessor and are not replicated | **Confirmed.** A non-primary `Renew` returns `ErrNotPrimary`. Followers forward renewals to the leader over peer HTTP, not through raft. | `server/lease/lessor.go:396–402`; `server/etcdserver/v3_server.go:289–341` |
| 2 | The resumed lessor is still primary | **Confirmed, refined.** `Demote` runs when the raft goroutine consumes the step-down `Ready`, not after an apply. The lessor's own 500 ms ticker delivers the tick it missed during the pause at once, so the expiry scan runs while `isPrimary()` is still true. | `etcdserver/raft.go:181–204`; `server.go:781–785`; `lessor.go:534–550, 620–663` |
| 3 | `isActive` lets the guard pass | **Confirmed.** Every tick stamps `latestTickTs`. The first tick after resume passes the 3 × tickMs test; nothing checks the term. | `raft.go:158–162`; `server.go:869–882, 919–934` |
| 4 | The revoke is forwarded and committed | **Confirmed, refined.** It commits only if the proposal reaches raft after the step-down, when `stepFollower` forwards it. A proposal made in the stale term is overwritten. Apply revokes unconditionally, although the new leader has just extended (`Promote`) and renewed the lease. | `v3_server.go:277–287, 878`; raft v3.6.0 `raft.go:1713–1724`; `apply/apply.go:200–201`; `server.go:1969–1973` |
| 5 | The guard refuses when the higher term arrives first | **Partly.** Three harmless outcomes: `Demote` runs before the scan (no revoke); the scan runs before the first tick, so ReadIndex refuses (log "Ignore the lease revoking request"); or a stale-term proposal is dropped ("failed to revoke lease"). Only the second is the guard. Classify the trials by these log lines. | `server.go:878–881, 896–905` |

The 8/15 rate comes from two races at resume: the first tick against the guard, and the step-down against the proposal.

**Lease checkpointing cannot help.** etcd checkpoints only leases whose remaining TTL exceeds the interval, which defaults to 5 min (`lessor.go:52, 753–758`). A 5 s lease is never checkpointed, and the stale primary judges expiry from memory anyway. The 4/5 versus 2/5 result is noise.

**Upstream.** [#16822](https://github.com/etcd-io/etcd/pull/16822) fixed #15247 with a ReadIndex guard. [#18428](https://github.com/etcd-io/etcd/pull/18428) (Aug 2024; backported in [#18439](https://github.com/etcd-io/etcd/pull/18439) and [#18440](https://github.com/etcd-io/etcd/pull/18440)) added the `isActive` skip to undo a CPU regression, which reopened the pause case. [#22714](https://github.com/etcd-io/etcd/issues/22714) (open) reports premature revokes on 3.6.17 and 3.7.2, including under `docker pause`. Two fixes are open:
- [#22850](https://github.com/etcd-io/etcd/pull/22850): ReadIndex on every expiry batch. A check-then-propose window remains.
- [#22730](https://github.com/etcd-io/etcd/pull/22730): fixes the partition variant only.

[#16285](https://github.com/etcd-io/etcd/pull/16285) was closed as stale. No released version contains a fix.

**Real-world triggers.** E-1 needs the leader to stop for longer than about the TTL while its clocks keep running and its TCP sessions survive:
- SIGSTOP, a debugger, the cgroup freezer (`docker pause`, `systemctl freeze`);
- VM suspend, a backup that saves RAM, or a long live-migration stall (VPS providers migrate without notice);
- QEMU pausing a guest on ENOSPC or EIO (`werror=stop`);
- a witness PC going to sleep;
- swap thrashing or `memory.high` throttling;
- an fdatasync stall that blocks the raft loop while the lessor keeps running (the original #15247 case).

Go GC is not a realistic trigger.

**E-1 also breaks the safety premise.** §6.2 assumes "etcd expires the lease no earlier than t_send + 5.0 s". A stale revoke ignores the new leader's renewals, so it can commit while A's `valid_until` still lies up to 4 s ahead.
- **B can open first.** B campaigns as soon as the key is absent (`agent.go:582–606`) and opens after the barrier (≤ 0.5 s).
- **A usually notices first,** through the 250 ms gateway re-validation (§6.3), the 500 ms poll, or a renewal that returns NotFound (`store.go:217`, `agent.go:361–363`). If A's reads fail, though, the gateway falls back to `valid_until`.
- **Result:** G3 now rests on that detection race, not on construction. The CAS checks and intents still protect state.
- **Check:** audit the L1 E-1 trials for any B admission before A's fence acknowledgement.

## 2. Mitigation options

| Option | Split-brain impossible? | Failover and timing | Size | Burden |
| --- | --- | --- | --- | --- |
| **(a)** Keep leases; reduce triggers | **No.** It lowers the frequency; the race remains | Unchanged | None | High: all three voters (§4.3, §6.10); VPS migration and host stalls stay outside our control |
| **(b)** Incumbent preference | Yes. A delay only postpones a CAS. It restores the premise only if the delay is ≥ D + 0.5 s | Without a release marker: crash 2.2 → 3.7 s (1.5 s delay). With one: crash and hang unchanged, but every genuine expiry pays the delay: site loss 6.7 → 8.2 s, A as leader 9.8 → 11.3 s ✗ | Small | Low; streams still cut |
| **(c)** Heartbeat authority | **Yes** (proof below) | Site loss ≈ 6.2 s for every leader placement; crash and hang unchanged | ≈ 250–400 lines in `ha/internal/authority` | Low |
| **(d)** etcd settings | Nothing closes the window | — | — | — |
| **(e)** Patched etcd (#22850) | Mostly; one window remains | Unchanged | Fork build | High: a custom build on three voters for every patch release |

**(b).** A watch DELETE looks the same for every cause, so a voluntary release must first commit `released{X}` in the same transaction that deletes `authority`. A short delay (1–1.5 s) lets A re-acquire, which takes about 0.6 s. That saves some takeovers but no stream cuts and does not close the race. A delay of 4.5 s or more closes it but breaks G1. Low value.

**(d).** Pre-vote (default on), election timeout and CheckQuorum change candidate behaviour, but a stale leader steps down on any higher-term message regardless. `heartbeat-interval` only scales the `isActive` threshold, which the first tick after resume refreshes. Proposal forwarding is hard-wired (`bootstrap.go:531–537`). A TTL above plausible pauses (≥ 15 s) breaks the targets.

### (c) Safety argument

**Keys.** `authority` is written only by acquisition and handover, and its ModRevision is the incarnation X. Heartbeats go to `authority-hb`, outside `s2/`. Protected writes compare `ModRevision(authority)` (`cmpIncarnation`, `store.go:315`). Keeping "a new CreateRevision" would take two transactions, because a single Txn cannot write one key twice.

**Writer.** Every 250 ms, A sends `Txn(If ModRevision(authority)==X Then Put(hb))` at A-time s_k (`CLOCK_BOOTTIME`). On success it publishes `valid_until = s_k + D`. An ambiguous reply only fails to extend it. A is fenced by s_k + D + r, with r = 0.5 s.

**Standby.** For revision m_k, B records b_k: the local receipt time of its first observation, from a watch or any read (even a serializable one). A value cannot be observed before it commits, so b_k ≥ c_k ≥ s_k in real time. B acquires only with `Txn(If ModRevision(hb)==m_k AND ModRevision(authority)==X …)`, issued at B-time b_k + W.

**Proof.** If that Txn succeeds, A's last success was sent at or before s_k, so A is fenced by real time s_k + (D + r)(1 + ρ). B commits at real time ≥ s_k + W/(1 + ρ). Safety holds when **W ≥ (D + r)(1 + ρ)²**. With ρ = 10⁻³ (NTP slew plus oscillator error) and D = 4 s, W ≥ 4.509 s, so W = 5 s keeps today's 0.49 s margin. On crash, hang, SIGTERM or transfer, A confirms the fence and then writes `hb = {released: X}`, and B may take over at once.

**Assumptions.** (c) needs only raft linearizability (Jepsen found no Txn violations under pauses and showed lease-based locks unsafe: [etcd 3.4.3](https://jepsen.io/analyses/etcd-3.4.3)) and rate-bounded clocks on A and B. It does not depend on synchronized clocks, the leader's clock, lessor behaviour, `Promote` or linearizable reads. The lease design additionally needs revokes never to be premature, and §1 shows that fails. The frozen-hypervisor residual (§6.10, Q6) is unchanged. **(c) removes E-1 entirely.**

**Costs.**
- **Write volume:** 4 raft entries/s (≈ 1–1.5 KB/s of WAL per member) and about 14,400 revisions/h, removed by the hourly compaction (§5.1).
- **Latency:** the IOPS are negligible, but every heartbeat waits for a quorum fsync. Today's keep-alive waits only for the leader's apply (`v3_server.go:301`).

The 3.5–10 s stalls measured in §6.8 break both designs, so the voter storage qualification stays mandatory either way.

## 3. Election timers for WAN voters

**Tick model.** raft draws `E + rand(E)` ticks, with E = election/heartbeat (raft `raft.go:2049–2051`). Only E distinct values exist, each node fires on its own ticker grid, and the worst first candidacy is (2E − 1)·T.

**Split votes.** With pre-vote, a split needs both survivors to fire within w ≈ 20–30 ms (one-way delay plus processing).
- If the two tickers' phase offset exceeds w, splits cannot happen; below w, every same-slot draw splits.
- Averaged over phase, **p ≈ 2w/R** per round (R = election timeout).
- Phase is sticky (locked on a shared kernel clock, drifting slowly across hosts), so after one split the next round splits with probability **≈ 1/E**.
- Loss adds 1–2 points per round, because a lost vote waits for a TCP retransmit (≥ 200 ms).

**Budget.** The election takes E_lect(n) ≈ n·(2R − T + 0.15) + 0.07 s for n rounds. With 250 ms renewals and a 100 ms retry, the writer's gap when another voter's leader dies is E_lect + 0.4 s, which must stay below D = 4 s.

| heartbeat / election | E | 1 round | 2 rounds | p | P(gap > D) per leader loss |
| --- | --- | --- | --- | --- | --- |
| 100 / 1000 ms (§5.1) | 10 | 2.1 s | 4.2 s ✗ | 5–7 % | ≈ 5–7 % (lab: 2/60) |
| 50 / 1000 ms | 20 | 2.1 s | 4.2 s ✗ | 5–7 % | ≈ 5–7 % |
| **50 / 750 ms** | 15 | 1.7 s | 3.3 s ✓ | 6–9 % | **≈ 0.5–1 %** |
| 50 / 500 ms | 10 | 1.1 s | 2.2 s ✓ | 9–13 % | ≈ 0.2 %; a 0.5 s leader stall triggers an election |

The lab's 3–5-round elections exceed this model. All lab voters share one clock, which locks their phases, and netem reordering widens w. Recount rounds on separate hosts from the raft logs.

**Effect on §6.8.**
- **50/750 with leases:** election 2.1 → 1.7 s and lease extension 1.0 → 0.75 s, so "A dies as leader" goes from 9.8 to ≈ 9.1 s. One split still gives ≈ 10.7 s, so the G1 exception stays. False-fence margins are 2.0 s for one round and 3.7 s for two.
- **With (c):** the election overlaps B's wait, so site loss is ≈ 6.2 s even with three rounds and the split exception disappears for site loss.

**If the budget cannot hold.** Under leases, D and TTL cannot grow: TTL 6 s pushes "A dies as leader" past 10 s. Change the timers instead and accept roughly 1 % false fences. Under (c), D = 5 s with W = 6 s fits: site loss ≈ 7.2 s, hang ≈ 7.2 s (its threshold is already 5 s), crash unchanged. The targets do not need to change.

## 4. Recommendation

**Before any production deploy:**
1. **Adopt (c)** with D = 4 s, W = 5 s, 250 ms heartbeats and an explicit release.
   - Update §6.2, §6.7–§6.8, §6.10 and §6.11.
   - The proxy's `valid_until` contract and the promotion barrier stay as they are.
   - Re-run 30 E-1 trials with WAN shaping and expect zero authority losses.
2. **Set `heartbeat-interval=50` and `election-timeout=750`** on all members, plus a 100 ms retry after a failed heartbeat. Repeat Phase 1a on separate hosts, recording rounds per election and the longest writer gap.
3. **Audit the E-1 runs for overlap.** Record any as a G3 finding in §16.
4. **Apply the pause controls to every voter:** no suspend, RAM snapshots or live migration; `MemorySwapMax=0`; CPUWeight without a CPU quota; no sleep on the witness; `werror=report`; stop/restart instead of pause for maintenance.
5. **Upstream:** add our reproduction to #22714 and test #22850.

**Can wait:**
- D = 5 s / W = 6 s, after Phase 1b measures fsync on the real voters.
- Incumbent preference (b).
- A patched etcd, only if (c) is rejected (then also add the release marker from (b) and the new timers).
- Upgrading etcd once a fix ships.
