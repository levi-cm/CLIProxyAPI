# Upstream and model watch, 2026-11-24

Range: `6eb8554f..upstream/main` (`85225381`), 51 commits, release v8.1.2.
Served commit: `82406840` (image ff61fe43ec2e, `cli-proxyapi-fork:claude-reset-82406840`),
container running since 2026-11-21 20:23Z, `/healthz` 200.

## Summary

- Disk: 44.6 GB free before cleanup (`ok`), 44.7 GB after (`ok`). The clean pruned
  Docker build cache older than 24 h, dangling images and the apt cache
  (`.tmp/upstream-watch/cleanup-20261124.json`).
- Nothing taken and nothing deployed. No class A, B or M change, and no advisor
  switch.
- No deploy was left open by an earlier run (last deploy da5d4a1227, `deployed`).
  The failed `cliproxy-prepare-*` units from 2026-11-21 are old and inactive. No
  idle-deploy or watchdog unit is active.

## Advisories

No new advisories. GHSA-4w5v-m7vx-jpmh and GHSA-j4xx-x47j-7h54 (2026-10-27) were
already covered by the fork's hardening backport (7bcd5867).

## Model check

- Routable models: 16 `gpt-*` (OpenAI listing) and 18 real Claude IDs
  (Claude-format listing), both 200. No new or removed models compared with
  `known_models`, so no test requests were needed.
- Codex picker catalog: the `cliproxy-catalog-compat` cron runs hourly, and every
  run in the last 26 h reported `unchanged` (sha256 ea1f152a…, 14 models) against the
  official `codex_client_models.json`. Every routable chat `gpt-*` model has a
  picker entry. The `router-for-me/models` repo's newest commits (11-20 to 11-22)
  are Gemini/Copilot only.
- Codex client: 0.170.0. The highest `minimal_client_version` is 0.166.0
  (gpt-6.2-*), so no upgrade was needed.
- Advisor: no newer Sol (`gpt-6.2-sol`) or Opus (`claude-opus-5-5`) exists, so no
  switch.

## Production evidence

`logs/main.log` starts at 2026-11-23 22:45:15, so it covers only about 5.3 h
(rotation). The request logs cover 03:25–04:01. Counts come from `gin_logger`
status lines:

- 2561 x 200 `/v1/responses` and 2503 x 200 `/v1/messages`.
- 5 x 503 `/v1/responses` from 22:46:03 to 22:46:34. Cause: Codex upstream
  `server_is_overloaded` on gpt-6.2-sol (one 502 at 22:46:01). This is the known
  overload pattern behind watch item deacbf21 (propose-only, routing-adjacent).
- 6 x 409 `/v1/responses` from 22:56:47 to 22:56:55: the fork's
  `account_policy_owner_unknown` guard, all for one session hash on gpt-6.2-sol.
  This is fork behavior, not an upstream bug.
- 2 x 429 `/v1/messages` (23:10:34 and 23:13:19). Cause: Anthropic rate-limit
  window rejections on one client and account (opus-5-5), the same pattern as
  earlier runs.
- 9 x 499 (all under 2 s); 175 x 404 HEAD `*/api/hello` probes.
- 0 x 400, 0 panics, 0 `non-whitespace`, `uniqueItems`, `invalid_grant`,
  `tos_violation`, `advisor_tool`, `budget_tokens` or policy-block lines.
- 3 connection resets, all absorbed (clients got 200):
  - 03:27:42, Claude sonnet-5-5: reset 29 ms into the request. It failed over to
    another account, and the client got 200 after 1.99 s.
  - 03:37:50: simultaneous resets on Anthropic (opus-5-5) and Codex (gpt-6.2-sol),
    which points to a host or network blip. Both retried, and the clients got 200.

  No zero-byte stall, so watch item 2c5b01f4 is not triggered.
- gpt-* on `/v1/messages`: 39 request logs, all `Status: 200`.

## Per-commit decisions

| Commit(s) | Area | Decision |
|---|---|---|
| 85225381, bffe6e7e, d3d2817d, 3307446a, ae3d80f7, dc2455d9, f663935d, 28a00389, 7e2b6323, bb8be964, bfed6e89, fc118713, 84856805, 2f86992c, 5ddbfbaf, 65ba7863, 4087007c, d0da9a9a, c2dcf748, 16bcf5a0, 9ac1cd7d, 4df055de, ae88b00c, 3a353935, 590284bd, 1b730a1d, 0e981b9f, b8e3bc66 | Antigravity | Skip: provider unused (b8e3bc66 also touches protected `sdk/auth`) |
| e049c336, aeed9715, dd866f6c, 2b7af40e, 5ece0cde, 5621004e, be39c4d5 | Gemini/Vertex translators and schema helper | Skip: unused (the `gemini_schema` helper is not on the Codex or Claude paths) |
| 657ffc19, 9abeef8c, f911b453 | Copilot | Skip: unused |
| 8e0641c9, 8860264b | Antigravity credits fallback (`conductor_home.go`) | Skip: Home/Antigravity unused, protected path |
| 0d251842, 0027b8cf | README, plugin example deps | Skip: no runtime effect |
| f5ef0c0f | Stream bootstrap attempt ID (`conductor_stream.go`) | Skip: error metadata only, protected path |
| ee5225e1 | Keep the parent LCP affinity after a failed fork (`selector.go`) | Watch, propose only: protected selector. The fork has the same fork-affinity code (`selector.go:1138-1392`) and no symptom |
| 14cc6ad1 | Terminal TOS state applied regardless of status (`conductor_cooldown.go`) | Watch, propose only: protected. 0 `tos_violation` lines. Grouped with watch item 35afdf07 |
| d2b7dbbd | Codex translator: blank Claude `tool_use.input` becomes `{}` | Watch, evaluate: unprotected and translator-only. 39 gpt-* `/v1/messages` requests, all 200, 0 x 400 |
| 75d03aea | Disable Claude thinking when `max_tokens` cannot fit the minimum budget | Watch, evaluate: unprotected. 0 x 400, 0 `budget_tokens` errors |
| f110136a, a308c55b, 114ae68b, a516bf3b | Thinking: budget-to-level clamping for OpenAI hybrid models; budgets above 32768 map to `max` | Skip, watch: canonical pipeline behavior change with no failure seen. a516bf3b edits protected `config.example.yaml` |

## Gates and reviews

None ran, because nothing was ported.

## Watch items added

- ee5225e1: parent affinity lost after a failed fork (propose only).
- 14cc6ad1 joins 35afdf07/29de31a8 (TOS state while cooling is skipped or disabled).
- d2b7dbbd: 400s on gpt-* via `/v1/messages` for Claude tool_use with an empty input.
- 75d03aea: Claude 400s when thinking is on and `max_tokens` is below the
  minimum budget.
- f110136a/a308c55b: Claude-format clients on gpt-* getting the wrong reasoning
  effort, or 400 unsupported effort, from budget-to-level conversion.
