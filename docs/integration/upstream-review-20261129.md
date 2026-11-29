# Upstream and model watch, 2026-11-29

Range: `dbe641f2..upstream/main`. There are 0 new commits; upstream is still at v8.1.8.
Served commit: `581aec65` (image 54731ae9ad39, `cli-proxyapi-fork:credit-ledger-581aec65`).
The container has been running since 2026-11-28 09:42Z, and `/healthz` returns 200.
This is a Sunday run (`date +%u` = 7), so the weekly batch was evaluated.

## Summary

- Disk: 29.4 GB free before cleanup (`ok`) and 31.8 GB after (`ok`). The clean removed:
  - the fixture of release 484dda3103 (~0.7 GB);
  - image `claude-reset-42e06798`;
  - the Docker build cache older than 24 h and dangling images;
  - the Go build cache (~1.5 GB);
  - the npm content cache and the apt cache.

  The output is in `.tmp/upstream-watch/cleanup-20261129.json`, with no skips.
  Free space fell by ~11 GB since the 2026-11-28 cleanup, because of the
  credit-ledger build and prepare.
- Nothing was taken and nothing was deployed. There was no class A, B or M change
  and no advisor switch.
- Previous deploy: the operator-run interrupt release 6cddc9b794 (credit ledger,
  581aec65) ended `deployed`:
  - `final`, host-verified: running, refills on, history healthy;
  - 11.0 s interruption, 3 requests and 5 connections cut, 6941 owners preserved;
  - rollback image ff61fe43ec2e (82406840).

  No idle-deploy, prepare or watchdog unit is active. The failed
  `cliproxy-prepare-*` units date from 2026-11-21.

## Advisories

There are no new advisories. GHSA-4w5v-m7vx-jpmh and GHSA-j4xx-x47j-7h54
(2026-10-27) are already covered in the fork.

## Commit triage

There are no new upstream commits, so nothing was triaged and no rows were added.

## Model check

- The routable Codex IDs and the Claude IDs (real-ID regex) match `known_models`
  exactly (34). There are no new models, so no test requests were sent.
- Codex picker catalog: the `cliproxy-catalog-compat` cron runs hourly at :17. It
  last reported `unchanged` at 03:17 (14 models). Every routable `gpt-*` model is
  in the file. `router-for-me/models` main is still at d02fed83.
- The local Codex `0.170.0` meets the highest `minimal_client_version` (0.166.0),
  so no upgrade is needed.
- There is no newer Sol or Opus, so no advisor switch.

## Weekly batch (Sunday)

The candidates were the Queued row 6faa8d20 (added 2026-11-27) and the Needs
operator row with local dec94a7f + 94f03609 (Decision `approve`).
`batch_check.py commits 6faa8d20` returns lane `queue`, not in the fork. Neither
local commit is in the served commit.

- **Provenance of `approve`.** The Decision `approve` on the local row was
  written by an agent session at 2026-11-28 18:56, after the operator asked in
  chat "can we make the cli proxy show this errr instead of the generic one in
  the future with the sunday morning deploy?". The operator wrote nothing in the
  column. The session told the operator about this and suggested changing it. The
  runbook says only the operator writes there and nothing else counts as
  approval, so the operator should confirm it themselves.
- **Outcome.** The batch has 2 rows at most, and neither has waited 2 weeks. No
  class A, B or M release and no advisor switch deploys tonight. Both rows are
  therefore `carried over (too small)`, and steps 2 to 8 did not run. The
  outcome holds with or without the local row.
- The other Needs operator rows (4da9f685, 6021aba9) have no decision.

## Traffic

`main.log` covers only ~0.5 h, from 2026-11-29 03:33.

- `/v1/messages` and `/v1/responses` (including count_tokens): 1277 x 200, with
  0 x 4xx and 0 x 5xx.
- There were 0 matches for `account_policy_unavailable`, `server_is_overloaded`,
  `usage_limit_reached`, `invalid_grant`, `connection reset`, `i/o timeout`,
  `panic`, `uniqueItems` and `unsafe_affinity_unavailable`.
- The 2026-11-28 19:39-19:42 Codex overload incident (~1,640
  `account_policy_unavailable` 503s across 416 requests, as reported by the
  operator session) is outside this log window. It is recorded on watch item
  deacbf21.

## Gates and review

No port was made, so there were no gates and no review this run.
