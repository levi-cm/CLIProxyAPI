# 2026-12-12 deploy: effort range + faster startup + equal-renewal session split

- Release `8f67859971`, image `cli-proxyapi-fork:equal-renewal-c2f0c7ff`
  (`sha256:be5a8ac9004d…`), commit `c2f0c7ff8`.
  Rollback handle: `32011c47` (image `sha256:2e889450a1a1…`, release `e3d339e02a`).
- Owner approvals: Q-20261211-04 (effort range, interrupting switchover with a
  ~17 s cut), Q-20261211-09 (equal-renewal session split), Q-20261212-01
  (2026-12-12 08:05, retry at 23:00 with the same image, staged config and the
  fixed runner, RAM added to the quiet-host check).
- Cutover: `interrupt.py` at 23:05:48 CET, interruption 13.9 s (4 requests and
  12 connections cut), status `deployed`, independent Codex verification passed.
  Healthz and authenticated `/v1/models` 200 on loopback, LAN and Tailscale.
  `affinity` still `strict`; automatic redemption `auto_expiring`, required.
- Changes on top of `32011c47`:
  - `e470f7f65` advice gives an effort range agents pick from per task, staged
    config `config-effort-range-e470f7f6.yaml` (`min-effort: medium`,
    `use-more: {effort: xhigh}` for both models). Advice now reads e.g.
    `claude-opus-5-5 effort=medium..high`.
  - `2b8e7d5e0` policy-state copy limit scales with its size.
  - `7cc573050` lookup-tree check runs once per startup and in parallel.
  - `c2f0c7ff8` new sessions are shared across accounts that renew together.
- Host at prepare start (23:01): I/O some avg60 0.40, load 1.74, MemAvailable
  5.24 GiB, 16 GB free on `/`.
- Rehearsal (single measurement, `--outage-budget 90`): candidate first start on
  the fresh copy 24.0 s (limit 45 s), rollback start 12.7 s, forced-failure
  recovery 13.0 s; fixture cutover cycle 11.9 s, forced-watchdog cycle 19.5 s
  with 14.3 s recovery; compose dry run 2.2 / 2.5 / 2.9 s.
- Failed attempts before this one:
  - 2026-12-11 evening (`effort-range-e470f7f6`, then `ledger-startup-7cc57305`):
    three prepares hit the fixed 120 s `rsync` limit copying policy state (fixed
    by `2b8e7d5e0`), two hit a transient `rsync` exit 24, and the isolated first
    start on a copied state exceeded the 45 s budget twice.
  - 2026-12-12 01:01 (`equal-renewal-c2f0c7ff`): first start ~32 s passed, but
    the fixture cutover cycle missed its 15 s switchover budget (~14 s to serve,
    one sample under load from an archive job). The failed rehearsal left a
    fixture watchdog unit running.
- Runner fix `4b0946a33`: a failed rehearsal now stops its fixture worker and
  watchdog units before tearing down the fixture. No `cliproxy-idle*` unit was
  left after this deploy.
