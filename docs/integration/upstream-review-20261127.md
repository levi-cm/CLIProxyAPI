# Upstream and model watch, 2026-11-27

Range: `38fe9295..47f18e4d` (upstream/main), 75 commits (74 non-merge), releases
v8.1.5, v8.1.6 and v8.1.7.
Served commit: `82406840` (image ff61fe43ec2e, `cli-proxyapi-fork:claude-reset-82406840`),
container running since 2026-11-21 20:23Z, `/healthz` 200.

## Summary

- Disk: 37.3 GB free before cleanup (`ok`), 38.2 GB after (`ok`). The clean pruned
  Docker build cache older than 24 h, dangling images, the Go build cache
  (~0.75 GB), the npm content cache (~30 MB) and the apt cache
  (`.tmp/upstream-watch/cleanup-20261127.json`). Free space fell about 7 GB since
  the previous run (44.3 GB after cleanup). 4.1 GB of Docker build cache is younger
  than 24 h and was not eligible yet; no new `cli-proxyapi-fork` image appeared.
- Nothing taken and nothing deployed. No class A, B or M change, and no advisor
  switch.
- No deploy was left open by an earlier run (last deploy da5d4a1227, `deployed`).
  No idle-deploy, prepare or watchdog unit is active. The failed
  `cliproxy-prepare-*` units date from 2026-11-21.

## Advisories

No new advisories. GHSA-4w5v-m7vx-jpmh and GHSA-j4xx-x47j-7h54 (2026-10-27) are
covered in the fork (ad8bdd3f, 477605dc, both ancestors of 82406840).

## Commit triage

Production profile: Claude OAuth, Codex OAuth and the OpenCode Go plugin (a
provider plugin, no scheduler plugin, no `openai-compatibility` block). Clients use
`/v1/messages` and `/v1/responses` over HTTP: 0 WebSocket `GET /v1/responses` in
the 13 h `main.log`, and 0 of the 40 newest `v1-responses` request logs used an
upstream Codex WebSocket.

- **Unused providers or areas, skipped.** About 50 commits are Antigravity,
  Gemini, Vertex, AI Studio, Interactions, Kimi, xAI/Meta/Copilot, Home and
  pluginhost-Home work (7fa52365, 6acc778c, 13d87daf, 914399f6, 9cc3ad8f, 721d22dd,
  c5d48cb2, 19665c7c, 54fc8c42, the 0d8d8d08 … c9fc5d5a Antigravity series,
  a07d3582, 389ded43, 3d0f9e8b, b50b9b70, 3e7faea9, 3239801a, 096f7793, b7195395,
  0855f630, 24fb240c, 8cb15f27, 542dacc0, 3122431f, f4ff417e). Test-only
  (830b9cac, 8fa71b62) and docs-only (74b78774, fbbc0424) commits were skipped too.
- **Protected paths, skipped (no symptom).**
  - 47f18e4d: pluginhost scheduler lifecycle across reconfigure and hot reload
    (#8519); also edits `sdk/cliproxy/auth/conductor_selection.go`. No scheduler
    plugin is configured.
  - 7863a816: message-hash continuations as Home session aliases
    (`sdk/cliproxy/auth/home_session_alias.go`); Home unused.
  - 06a6e4bd, 1f4f5fa7, 641667c9, 6902810a: Antigravity credits and Home owner
    handling in `sdk/cliproxy/auth`.
  - f35943ab, 355c1e2c: response model rewriter (`sdk/cliproxy/auth`). See watch
    items.
  - 88638fed: Interactions SSE completion flags (`conductor_stream.go`).
  - c3570f75, cd87f8c5: executor registration key normalization, VerifyInference.
  - 189fd0d3, cdbde6e6: `internal/registry` ordering and web-search aggregation.
  - a9aaaac8, 1197f549: `internal/config` OAuth map merge and YAML bool save.
- **Used-adjacent, not applicable or no matching traffic.**
  - 46c3467a: Codex WebSocket read deadline renewal on Ping/Pong (#8514: in-progress
    responses cut at 300 s). Production's Codex upstream and clients both use HTTP,
    and `main.log` has 0 `i/o timeout` or `read deadline` lines.
  - 27e298cf: canceled or truncated streams in the `openai_compat` executor. No
    OpenAI-compatible provider is configured.
  - 7075ec9e: Claude-on-Responses translator. 0 `claude-*` requests on
    `/v1/responses` in earlier samples.
  - 6065b82d, 36c837c6, 9b1484c7, d3ec7abe: Chat Completions, legacy completions
    and video handlers. No such traffic.
  - b8ef7539: null thinking fields and NONE/AUTO normalization (#8159). 0 x 400 on
    `/v1/messages` or `/v1/responses` in 13 h.
  - d02fc682: config_index trust in model registration. Applies to API-key
    configs; production uses OAuth and the plugin.
  - ff09fcb1: signature cache TOCTOU. In the fork the cache is used only by the
    Antigravity translator.
  - 7fa46e9d: SSE JSON assembler for Antigravity replay; not in the fork.

## Model check

- Routable Codex IDs (Bearer `/v1/models`) and Claude IDs (Claude-format listing,
  real-ID regex) match `known_models` exactly. No new models, so no test requests.
- Codex picker catalog: the `cliproxy-catalog-compat` cron runs hourly at :17 and
  last reported `unchanged` at 03:17 (14 models). Fresh, no repair needed.
- Local Codex `0.170.0` meets every routable model's minimum. No upgrade.
- Advisor: no newer Sol or Opus. No switch.

## Production log evidence (`main.log`, 2026-11-26 15:03 to 2026-11-27 04:01, ~13 h)

- 2xx: 11,730 `POST /v1/messages`, 6,649 `POST /v1/responses`.
- 0 x 400, 0 x 429, 0 x 5xx except one 502.
- 2026-11-27 03:41:09: Codex `server_is_overloaded` on one account (codex-caf7,
  gpt-6.1-sol): 1 x 502, then 2 x 409 `unsafe_affinity_unavailable` (03:41:09,
  03:41:40) for the same session. This is the deacbf21 watch item again;
  propose-only.
- 2026-11-27 03:34:47: one Claude `connection reset by peer` (opus-5-5, after
  22.9 s), absorbed by failover.
- 178 x 499 (177 `/v1/responses`), all under 8 s; client cancellations.
- 1,056 x 404 `HEAD /claude-code/api/hello` and `/api/hello` probes; 1 x 401
  `GET /v1/models` at 22:46.

## Gates and review

No port, so no gates, no Codex review and no multi-family review were needed.
