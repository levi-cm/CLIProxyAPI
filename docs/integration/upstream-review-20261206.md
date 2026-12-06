# Upstream and model watch, 2026-12-06 (Sunday)

Range: `720de54a..925a45fe` (upstream/main), 27 non-merge commits, release v8.1.16.
Served commit: `75b0d139` (image 58427884879a), container started 2026-12-06 01:51:54Z
by operator interrupt release `de51c7fba2` (status.json `deployed`, host-verified,
mandatory refills on). Not a watch release. `/healthz` 200. No idle-deploy, prepare or
watchdog unit active.

## Blocker: watch state deleted

`/DATA/AppData/CLIProxyAPI/.tmp` was emptied between 00:17 and 01:17 local on
2026-12-06. Evidence: the hourly `cliproxy-catalog` cron succeeded at 00:17 and failed
at 01:17 with "can't open file .../.tmp/retained/cliproxy-catalog/refresh_catalog.py".
All remaining `.tmp` entries were created after 01:32. `disk_cleanup.py` cannot match
these paths (its `SCRATCH` regex covers only Go, npm, pip and pytest caches), so it did
not remove them. The deleting process is unknown; a T3 Claude session was active from
00:46.

Lost: `.tmp/upstream-watch/state.json` (`last_reviewed_upstream`, `pending_unapproved`,
`approved_to_ride`, `known_models`, deploy records, watch items),
`.tmp/upstream-watch/weekly-batch.md` (Queued, Needs operator with operator Decisions,
History), earlier cleanup and batch-check JSON, and `.tmp/retained/cliproxy-catalog/`.

Consequences for this run:
- **No deploy of any kind.** `pending_unapproved` and `approved_to_ride` are unknown,
  so no release could be checked against them.
- **Weekly batch did not run.** The queue and the operator's Decision column are gone.
  This run did not rebuild them, because an `approve` must never be reconstructed by
  an agent.
- `state.json` and `weekly-batch.md` were **not** recreated. A partial state with an
  empty `pending_unapproved` would let a later run ship unapproved commits.

## Repaired: Codex compat catalog cron

The crontab block `cliproxy-catalog-compat` was unchanged, but its helper directory
was gone. It was restored without editing the crontab:
- `refresh_catalog.py` copied from `ops/catalog-compat/refresh_catalog.py`
  (commit 86b47949a);
- `legacy-template.json` taken from the `gpt-5.5` entry of the live published file;
- `crontab -l` backed up to `.tmp/retained/cliproxy-catalog/backups/`.

Proof: a staging run produced a byte-identical file (sha256 `ea1f152a…`, 14 models),
and the cron command itself then reported `unchanged`. The live file was not rewritten.

## Advisories

No new advisories (only GHSA-4w5v-m7vx-jpmh and GHSA-j4xx-x47j-7h54, already covered).

## Production evidence

`logs/main.log` covers only 02:37 → 04:03 (~1.5 h, rotated by the 02:51 deploy).
No `account_on_hold`, `claude.ai/restricted` or `invalid_grant` lines.

## Commit triage

Lanes: `.tmp/upstream-watch/batch-check-20261206.json`. No row qualifies for Queued or
Needs operator, so the lost batch file would have received no rows tonight.

### Skipped

- Unused providers (Antigravity, Copilot, Gemini, Home KV): a15c8f24, 1d16ee48,
  fbee9657, 19822983, a9eeb938, 9194754d, 99eb4a3b, 6c779d14, 1d5b7389, 94b066ba,
  42436825, 957ac8f3, fb08bedf, cc281aab, 59d61d02, 9bc279ef, 7d3e9b88, 97135176,
  39c7e9f3, c67be0ca, 925a45fe.
- f0f914fe: test-only.
- a48831a9 (Claude passthrough entrypoint UA parsing): the fork has no
  `claudePassthroughEntrypoint`. It needs the upstream passthrough-entrypoint feature,
  so there is nothing to fix.
- e171b9ec (auto-disable Claude credentials on `account_on_hold` refresh errors):
  protected `sdk/cliproxy/auth` and `internal/auth`, and it changes routing behaviour
  (it disables credentials). No symptom in logs. Re-check if an account is ever put on
  hold; then it belongs under Needs operator.
- 4957c31c (transient refresh failures, block and stream checks): protected, 915 lines,
  mostly Antigravity attempt handling. No symptom.
- bc842e5e (plugin executors report upstream-metered usage): new plugin API, 837 lines.
  The OpenCode Go plugin does not report metered usage, so there is no benefit.
- 187dc5e6 (nested Retry-After on Responses WebSocket): Retry-After is
  routing-adjacent, and Responses WebSocket is effectively unused. Same lineage as the
  deacbf21/7dd360d9/df35c451 rows from 2026-12-05.

## Model check

- Routable: 16 `gpt-*` + 18 Claude = 34, the same count as `known_models` on
  2026-12-05. The `router-for-me/models` head is still f8956d44 (2026-12-02). No new
  models, so no test requests were needed.
- Compat catalog: covers every routable chat `gpt-*` model; the cron is repaired (above).
- Local Codex 0.170.0. No new `minimal_client_version`, so no upgrade.
- Advisor: gpt-6.2-sol and claude-opus-5-5 are still the newest of their lines.
  No switch.

## Disk

20.9 GB free at the start (`ok`). Final `clean`: 20.9 → 24.3 GB (`ok`), 9 actions,
no skips (`.tmp/upstream-watch/cleanup-20261206.json`).

## Gates and reviews

None ran: nothing was ported or deployed.
