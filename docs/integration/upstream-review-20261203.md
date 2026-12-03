# Upstream and model watch, 2026-12-03

Range: `52532d8f..1c0d1cd5` (upstream/main), 22 commits (no merges), release
v8.1.12.
Served commit: `581aec65` (image 54731ae9ad39, `cli-proxyapi-fork:credit-ledger-581aec65`),
container running since 2026-11-28 09:42Z, `/healthz` 200.
Thursday run (`date +%u` = 4), so the weekly batch did not ship.

## Summary

- Disk: 16.9 GB free at the start (`warn`), so `clean` ran first: 16.9 → 17.1 GB
  (Docker build cache older than 24 h, dangling images, npm and apt caches;
  `.tmp/upstream-watch/cleanup-20261203-early.json`). The final `clean` is in
  `cleanup-20261203.json`. `/DATA/AppData/cliproxy-text-archive` stayed at 29 GB
  since yesterday (it grew 23 → 29 GB the day before), and `CLIProxyAPI` is
  8.3 GB.
- Nothing taken and nothing deployed. No class A, B or M change, and no advisor
  switch.
- No deploy was left open by an earlier run (last deploy 6cddc9b794, `deployed`).
  No idle-deploy, prepare or watchdog unit is active.
- Weekly batch: no rows added.

## Advisories

No new advisories. GHSA-4w5v-m7vx-jpmh and GHSA-j4xx-x47j-7h54 (2026-10-27) are
already covered in the fork.

## Commit triage

`batch_check.py commits` lanes, then the judgment for each commit. None was
queued and none went to Needs operator.

- **Unused providers or test-only (`skip` lane).** 6164b6c1, a643ba2a, d149c75e,
  95392e51, e08c8860 (Antigravity); ca27db63 (Gemini/Antigravity Interactions);
  835ecbd5 (test-only).
- **Unused providers in other lanes.**
  - dfeb3a86 (`operator`, 602 lines): opt-in Antigravity hub transport, with
    protected config/conductor hunks.
  - 3d035003, 46fbdb6e (`operator`): Antigravity credits fallback and session
    bindings in protected `sdk/cliproxy/auth`.
  - 1c0d1cd5 (`operator`): Devin model-level cooling, protected config and
    conductor hunks.
  - 021b7555 (`queue`): Kimi Responses EOF handling. Kimi is unused; the
    checker's unused-provider pattern lacks `kimi`.
  - a446c2c9 (`queue`): AI Studio usage metadata over the WebSocket relay. The
    relay serves only AI Studio, which is unused; the checker's pattern does not
    count `internal/wsrelay`.
- **Skipped after a check.**
  - 44d8cf4f (`queue`): broadens `util.IsClaudeModel` to `fable-`/`opus-`/
    `sonnet-`/`haiku-`/`anthropic/` names for Antigravity alias detection. No
    benefit for Claude OAuth or Codex, and it changes a shared helper.
  - 22bc4bb7 (`queue`): LCP session extraction fixes (Gemini tool parts,
    thoughtSignature stripping, masking of system prompts over 16 KiB). LCP
    affinity in `main.log` (3 h): 296 cache hits and 1 miss across
    claude-opus-5-5, claude-sonnet-5-5 and gpt-6.1-sol, so no instability to fix.
    It also changes how session keys are derived, which key conversation
    ownership, so it would be routing-adjacent anyway.
  - f270c791 (`queue`): terminal overload errors and a 1013 close frame on the
    Responses WebSocket. Production clients use HTTP: 0 `GET /v1/responses` in
    `main.log`. Relevant to the deacbf21 watch item only if WebSocket traffic
    appears.
  - d30609e1 (`queue`): billing version and User-Agent alignment under
    `stabilize-device-profile`. The option defaults to false and production does
    not set it.
  - b5978ab2 (`queue`): OpenAI→Claude stream translator closing early on mid-stream
    usage-only chunks. Applies to Claude-format clients on an OpenAI-format
    provider; `openai-compatibility` is disabled and `main.log` has 0 OpenCode Go
    model requests.
  - 91dedfc5 (`queue`): local count_tokens with `role=system` on a Claude
    credential with a non-Anthropic base URL. Production Claude credentials are
    OAuth against Anthropic.
  - e9b7e9ac (`operator`, 298 lines): Claude OAuth plan-tier metadata in v8
    credentials and the management auth-files API. Protected credential code
    (`internal/auth/claude`, `sdk/auth`, `metadata_merge.go`); the fork's account
    policy already tracks Claude limits via its usage poller, so no concrete
    benefit.
  - 774a50a0 (`operator`): scopes the mixed-route cross-account session pin to
    Antigravity. The fork has no cross-account pin
    (`cachedCrossAccount`/`antigravityAffinityProviders` are absent at 581aec65),
    so it does not apply.
  - cf3a12d4 (`operator`): HTTP status, body and Retry-After on explicit
    scheduler-plugin rejections. Production runs no scheduler plugin; protected
    conductor hunks.

## Model check

- Routable models unchanged: 16 `gpt-*` and 18 Claude IDs, all in
  `known_models`. No test requests needed.
- Official routing catalog: `router-for-me/models` f8956d44 (2026-12-02) only
  adds `supports_decisions` to the Copilot GPT-6 Luna Decisions entry.
- Codex picker catalog: fresh. The compat file has the same 14 entries as the
  official `codex_client_models.json` (last changed 829b3b7f, 2026-11-17); the
  hourly cron block reports `unchanged` (last 03:17).
- Codex client: 0.170.0, highest `minimal_client_version` 0.166.0. No upgrade.
- Advisor: no newer Sol or Opus model, no switch.

## Production log check (`main.log`, 01:01–04:01, ~3 h)

- 1750 × 200 `/v1/responses`, 1785 × 200 `/v1/messages`, 18 × 200 count_tokens.
- 11 × 503 `/v1/responses` at 02:09:44–02:10:04 from three clients: one
  `server_is_overloaded` on codex-7a5a for gpt-6.2-sol (nested retry-after 302 s,
  85.6 s request), then 10 fast (0.5–1 s) 503s without an upstream attempt. This
  is the deacbf21 watch-item pattern again; the Needs operator row
  dec94a7f + 94f03609 addresses it.
- 1 × 400 `/v1/messages` at 03:12:29; the request log has rotated.
- 03:28:17–25: simultaneous connection resets to Anthropic and chatgpt.com
  (10 lines, a network blip). 5 Codex continuations were refused by the
  ownership guard (`unsafe_affinity_unavailable`) and retried; no client-visible
  409 or 5xx at that time. Not the idle-reuse stall pattern of the 2c5b01f4 watch
  item.
- claude-e1118377: 0 `invalid_grant` in the window, its auth file was rewritten at
  03:11:07, and it serves requests again, so the re-login appears to be done.
- 0 panics, 0 `uniqueItems`, 0 `non-whitespace` thinking errors.

## Gates and reviews

None ran: nothing was ported.
