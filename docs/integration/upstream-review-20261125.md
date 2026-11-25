# Upstream and model watch, 2026-11-25

Range: `85225381..upstream/main` (`85225381`), 0 new commits, latest release still v8.1.2.
Served commit: `82406840` (image ff61fe43ec2e, `cli-proxyapi-fork:claude-reset-82406840`),
container running since 2026-11-21 20:23Z, `/healthz` 200.

## Summary

- Disk: 43.9 GB free before cleanup (`ok`), 44.1 GB after (`ok`). The clean pruned
  Docker build cache older than 24 h, dangling images, the npm content cache
  (~85 MB) and the apt cache (`.tmp/upstream-watch/cleanup-20261125.json`).
- Nothing taken and nothing deployed. No class A, B or M change, and no advisor
  switch.
- No deploy was left open by an earlier run (last deploy da5d4a1227, `deployed`).
  No idle-deploy, prepare or watchdog unit is active; the failed
  `cliproxy-prepare-*` units are the old 2026-11-21 ones.

## Advisories

No new advisories. GHSA-4w5v-m7vx-jpmh and GHSA-j4xx-x47j-7h54 (2026-10-27) are
already covered in the fork (ad8bdd3f, 477605dc).

## Model check

- Routable models: 16 `gpt-*` (OpenAI listing) and 18 real Claude IDs
  (Claude-format listing), both 200. No new or removed models compared with
  `known_models`, so no test requests were needed.
- Codex picker catalog: the `cliproxy-catalog-compat` cron runs hourly, and every
  run in the last 26 h reported `unchanged` (sha256 ea1f152a…, 14 models). The
  official `codex_client_models.json` last changed 2026-11-17 (829b3b7f), and all 11
  routable chat `gpt-*` models have a picker entry. No repair needed.
- Codex client: 0.170.0 meets the highest `minimal_client_version` (0.166.0). No
  upgrade.
- Advisor: no newer Sol or Opus model is routable. No switch.

## Production log observations

`logs/main.log` covered only ~5.8 h (2026-11-24 22:15 to 2026-11-25 04:01).

- Client statuses other than 200/101: 49 x 503 and 10 x 499 on `/v1/responses`,
  6 x 409 on `/v1/responses`, 1 x 499 on `/v1/messages`, 184 x 404 HEAD
  `/api/hello` probes. 0 x 400, 0 x 429, 0 x 5xx on `/v1/messages`.
- **Codex overload, 03:10 to 03:22 (46 x 503), plus 02:04 to 02:05 (3 x 503,
  6 x 409).** Upstream `server_is_overloaded` (nested retry-after 319 s) on one
  Codex account (codex-7a5a…, pro) for `gpt-6.2-sol`. 10 overload events were
  logged in `conductor_execution.go`. Of the 28 error request logs in the 03:10
  burst, the client responses were:
  - 21 x 503 `upstream_transport_error` "Retry on the same conversation owner":
    the fork's conversation-owner guard holding pinned conversations;
  - 6 x 503 relayed `server_is_overloaded`, with the retry-after only inside the
    JSON body (no `Retry-After` header). The upstream stream had started with 200
    and failed at sequence 3;
  - 1 x 503 "capacity recovery credential is no longer eligible".

  The 02:04 409s are `account_policy_continuation` `unsafe_affinity_unavailable`
  rejections that follow the same overload. This is the custom routing behaving as
  designed. It matches the trigger of watch item deacbf21 + 7dd360d9 (overload
  errors reaching clients without `Retry-After`). That item stays propose-only,
  because its parsed Retry-After feeds Codex capacity recovery and cooldown timing.
- 1 Claude `connection reset by peer` at 03:36:56 (claude-opus-5-5, after 35 s),
  absorbed by failover: the client got 200 after 37 s.
- No other watch-item triggers: 0 matches for `non-whitespace`, `panic`,
  `uniqueItems`, `budget_tokens`, `invalid_grant`, `tos_violation`,
  `advisor_tool_result`, `unexpected EOF` or `usage_limit_reached`.

## Gates and reviews

None ran. There was no port, no prepared release and no deploy.
