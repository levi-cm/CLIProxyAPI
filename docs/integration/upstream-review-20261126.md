# Upstream and model watch, 2026-11-26

Range: `85225381..38fe9295` (upstream/main), 91 commits (87 non-merge), releases
v8.1.3 and v8.1.4.
Served commit: `82406840` (image ff61fe43ec2e, `cli-proxyapi-fork:claude-reset-82406840`),
container running since 2026-11-21 20:23Z, `/healthz` 200.

## Summary

- Disk: 44.1 GB free before cleanup (`ok`), 44.3 GB after (`ok`). The clean pruned
  Docker build cache older than 24 h, dangling images, the npm content cache
  (~70 MB) and the apt cache (`.tmp/upstream-watch/cleanup-20261126.json`).
- Nothing taken and nothing deployed. No class A, B or M change, and no advisor
  switch.
- No deploy was left open by an earlier run (last deploy da5d4a1227, `deployed`).
  No idle-deploy, prepare or watchdog unit is active. The failed
  `cliproxy-prepare-*` units date from 2026-11-21.

## Advisories

No new advisories. GHSA-4w5v-m7vx-jpmh and GHSA-j4xx-x47j-7h54 (2026-10-27) were
already covered in the fork (see the 2026-11-17/18/24 reviews).

## Commit triage

Production profile: Claude OAuth, Codex OAuth and the OpenCode Go plugin. Clients
use `/v1/messages` and `/v1/responses` (HTTP only; 0 WebSocket `GET /v1/responses`
and 0 `/v1/chat/completions` requests in the 30 h log).

- **Unused providers or areas, skipped.** Most of the range is Gemini,
  Antigravity, Vertex, Interactions, Home/pluginhost, Devin, Copilot, MuseCode
  and Meta translator or executor work (b6ef56df … f73b8132 Gemini/Antigravity
  series, 4c8df6d7/27e7618d/ad2edae0 Home, e6eee6b6 Devin, 2a33e205/28e5ae28
  Copilot/MuseCode, 2d50f315, e9dd8bad, 14a95b19, 3b20ee22 and similar). Docs-only
  commits (dd543d09, e599ee60, 04525503) were skipped as well.
- **Protected paths, skipped (no symptom).**
  - 38fe9295: Windows Modern Standby refresh deferral, `internal/auth` (Linux host).
  - 30a7c3bd: vertex request-scoped errors, `internal/config` and `sdk/cliproxy/auth`.
  - d71e9dcd: codex-acp SIWC bypass, `sdk/cliproxy/auth/types.go` (SIWC unused).
  - 3b20ee22: Gemini/Vertex LCP namespaces, `selector.go`.
  - bc74887a: `internal/store` git worktree handling (git store unused).
  - 5b857ecc: registry data only (remote catalog supplies models).
- **Used-adjacent, not applicable or no matching traffic.**
  - 8ba2b683 (thinking effort label buffer aliasing, #8062). The fork extracts
    with `gjson.GetBytes`, which copies strings, so the ojson `NoCopy` retention
    does not exist here.
  - f73b8132 (Claude advisor system placement, #7941). It only changes requests
    that declare an advisor tool. 0 real advisor tool declarations in 385
    `v1-messages` request logs (20 textual matches were this run's own transcript).
  - 0c668192: Gemini-format input to the Claude executor. Clients never send it.
  - 7ec25aaa: Codex Chat Completions stream translator. No `/v1/chat/completions`
    traffic.
  - 335b6987: nil auth in Codex WebSocket streams. No WebSocket traffic, 0 panics.
  - 927ed398: OpenAI Responses-to-Chat translator for OpenAI-compatible providers.
    No such route in use.
  - 5fec95cf, c39b20d4, 237cbdaa: Codex picker fallback and named-template
    metadata. Every routable chat `gpt-*` has an official picker entry, so no
    fallback synthesis applies. Note: the official `codex_client_models.json` still
    lists `audio` input for `gpt-6.2-sol`, which upstream calls stale (#8036). It is
    harmless metadata and needs no action.
  - ff9339fe: Google input-token-limit error prefix (Vertex/Gemini only).
  - 0286e5d1, 6c2308a1: signature-cache model-group case normalization and Gemini
    sentinel. Clients send lower-case model IDs.
  - 237e0740: proxy URL redaction in logs (cosmetic).
  - 62c419e0, ac415c08, 32842348, c8419674, 15ce5470, aa1389a3, ffa55112, 531aea15:
    shared translator/thinking helpers used only by Gemini, Antigravity and
    Interactions paths.

## Model check

- Routable models: 16 `gpt-*` (OpenAI listing) and 18 real Claude IDs
  (Claude-format listing), both 200. No new or removed models compared with
  `known_models`, so no test requests were needed.
- Remote routing catalog: `router-for-me/models` d02fed83 (2026-11-25) removed
  `gpt-6.1-terra` from the `codex-free` section only. It stays in team/plus/pro,
  and production re-registered Codex models at 2026-11-25 06:23 with no effect on
  routability.
- Codex picker catalog: the `cliproxy-catalog-compat` cron runs hourly and reports
  `unchanged` (sha256 ea1f152a…, 14 models). All 11 routable chat `gpt-*` models
  have a picker entry. No repair needed.
- Codex client: 0.170.0 meets the highest `minimal_client_version` (0.166.0). No
  upgrade.
- Advisor: no newer Sol or Opus model is routable. No switch.

## Production log observations

`logs/main.log` covered ~30 h (2026-11-24 22:15 to 2026-11-26 04:02). Window
since the last run (from 2026-11-25 04:00):

- Client statuses: 23930 x 200, 952 x 404 (HEAD `/api/hello` and
  `/claude-code/api/hello` probes), 47 x 499 `/v1/responses`, 2 x 499
  `/v1/messages`, 8 x 409, 4 x 503 and 1 x 502, all on `/v1/responses`.
  0 x 400, 0 x 429, 0 x 5xx on `/v1/messages`.
- **Codex overloads (3 events).** Upstream `server_is_overloaded`:
  - 04:40 on codex-7a5a…, `gpt-6.2-sol`, retry-after 358 s (1 x 503);
  - 08:36 on codex-caf7…, `gpt-6.2-sol`, retry-after 327 s (3 x 503 + 6 x 409);
  - 02:55 on codex-caf7…, `gpt-6.1-sol`, retry-after 326 s (1 x 502 + 2 x 409).

  The 409s are `account_policy_continuation` `unsafe_affinity_unavailable`
  conversation-ownership rejections, the fork's owner guard working as designed.
  This is the watch item deacbf21 + 7dd360d9 trigger again, much smaller than on
  2026-11-25. It stays propose-only.
- No other watch-item triggers: 0 matches for `non-whitespace`, `panic`,
  `uniqueItems`, `budget_tokens`, `invalid_grant`, `tos_violation`,
  `advisor_tool_result`, `unexpected EOF`, `usage_limit_reached`, rate-limit or
  connection resets.

## Gates and reviews

None ran. There was no port, no prepared release and no deploy.
