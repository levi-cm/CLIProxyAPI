# Upstream and model watch, 2026-12-07 (Monday)

Range: `925a45fe..b2e9927f` (upstream/main), 27 non-merge commits, release v8.1.17.
Served commit: `75b0d139` (image 58427884879a), unchanged since operator interrupt release
`de51c7fba2` (status.json `deployed`). `/healthz` 200. No idle-deploy, prepare or watchdog
unit active.

## Blocker (carried over): watch state still missing

`.tmp/upstream-watch/state.json` and `.tmp/upstream-watch/weekly-batch.md` are still absent
(lost on 2026-12-06; see `upstream-review-20261206.md`). As on 2026-12-06:
- **No deploy of any kind.** `pending_unapproved` and `approved_to_ride` are unknown.
- Neither file was recreated, because a rebuilt `approve` or an empty `pending_unapproved`
  would be unsafe. The operator must restore or re-confirm them.
- Effective `last_reviewed_upstream` for the next run: **`b2e9927f`** (recorded here, since
  there is no state file to update).

## Advisories

No new advisories (only GHSA-4w5v-m7vx-jpmh and GHSA-j4xx-x47j-7h54, already covered).

## Production evidence

`logs/main.log` covers 2026-12-06 02:37 → 2026-12-07 04:02 (~25.5 h).
Client statuses on `/v1/messages` + `/v1/responses` (gin_logger): 200 21,875 · 409 36 ·
499 318 · 503 13. All 13 503s are `/v1/responses`, in two bursts (12-06 14:48 and
15:01–15:02), caused by Codex upstream execution failures on `gpt-6.2-sol`. No
`empty_stream` cooldowns. No `X-Codex-Exclude` header in the last 200 `/v1/responses`
request logs.

## Commit triage

Lanes: `.tmp/upstream-watch/batch-check-20261207.json`. No commit qualifies for Queued or
Needs operator, so the missing batch file would have received no rows tonight.

### Checker lane `queue`, skipped on judgment

- 53e6d28d (Claude x-claude-code header casing/order, tool-provenance beta slot): the
  served commit has no `claudeToolProvenanceBeta` and no `X-Claude-Code-Prompt-Id` /
  `Request-Class` / `Sandy-Plover` headers. It patches upstream fingerprint features the
  fork does not carry, so there is nothing to fix (same as a48831a9 on 12-06).
- b2e9927f (Codex header passthrough on HTTP and WebSocket): no trigger in traffic
  (0/200 recent `/v1/responses` logs carry `X-Codex-Exclude`). The fork has no
  `codex_websockets_request.go`, and upstream Responses WebSocket is effectively unused.
  The fork already passes `X-Codex-Beta-Features` and `X-Codex-Window-Id` on HTTP.
- a72e72b3 (Copilot number tool schemas): behaviour changes only on Copilot routes
  (unused). The shared Codex tool-schema helper only gains options with nil defaults.

### Checker lane `operator`, skipped (no class N benefit)

- 0956c97c (post-refresh stream auth, no `empty_stream` cooldown on canceled bootstrap):
  protected `conductor_stream.go`, cooldown behaviour (routing-adjacent). 0 `empty_stream`
  events in 25 h. Re-check if empty-stream cooldowns appear; then Needs operator.
- bb6c99c3 (lockouts on reconcile, canonical provider keys): protected; targets
  `reconcileAggregatedAuthState`, which the fork does not have. Mostly Kimi/custom alias.
- fa044230 (clone model states before update reconciliation): protected; targets
  `updateInternalLockedWithOptions`, which the fork does not have.
- 0cf8a35f (registry projections for all cooldown updates): protected, cooldown behaviour,
  previously Devin-only; no symptom.
- 5aafdb44 (TOS refresh disablement, lock ordering): protected; builds on the
  `account_on_hold` auto-disable lineage (e171b9ec, skipped 12-06). No on-hold events.
- 086f20f9 (explicit `auto` model aliases): protected; production does not register
  `auto` aliases.
- cd81979d (registry per-client dedupe): protected `internal/registry`; no duplicate
  registration symptom.
- 089e8a9d (plugin compaction takeover): 2,050 lines, new plugin ABI; the OpenCode Go
  plugin does not use it.
- 63a45ee1, 3a2656d6: Antigravity (unused), protected.

### Checker lane `skip`

Unused providers or translator-only for unused paths: 032fa385, 1e9aa8e8, b6594dd1,
3390e40c, c1e6bf4e, 3ef60518, c8cc2abd, 64e7647d, 0d88003c, c444c592, 69a29897,
51bc9b0d, bb6d38a8, 3422c3f6.

## Model check

- Routable: 16 `gpt-*` + 18 Claude = 34, unchanged. `router-for-me/models` head still
  f8956d44 (2026-12-02). No new models, so no test requests.
- Compat catalog: cron healthy, hourly `unchanged` (14 models, sha256 `ea1f152a…`).
- Local Codex 0.170.0; no new `minimal_client_version`, no upgrade.
- Advisor: gpt-6.2-sol and claude-opus-5-5 are still the newest of their lines. No switch.

## Disk

24.0 GB free at the start (`ok`). Final `clean`: 24.0 → 30.5 GB (`ok`), 11 actions,
no skips (`.tmp/upstream-watch/cleanup-20261207.json`).

## Gates and reviews

None ran: nothing was ported or deployed.
