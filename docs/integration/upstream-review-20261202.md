# Upstream and model watch, 2026-12-02

Range: `bdf40d52..52532d8f` (upstream/main), 22 commits (21 non-merge), releases
v8.1.10 and v8.1.11.
Served commit: `581aec65` (image 54731ae9ad39, `cli-proxyapi-fork:credit-ledger-581aec65`),
container running since 2026-11-28 09:42Z, `/healthz` 200.
Wednesday run (`date +%u` = 3), so the weekly batch did not ship.

## Summary

- Disk: 13.9 GB free at the start (`low`), so `clean --aggressive` ran first.
  It got to 17.1 GB (`warn`) by removing Docker build cache older than 24 h,
  dangling images, the Go module cache (0.98 GB), the npm cache (0.57 GB) and the
  apt cache, and by trimming the journal to 500 MB
  (`.tmp/upstream-watch/cleanup-20261202-early.json`). The final `clean` found
  nothing more: 17.0 → 17.0 GB, `warn` (`cleanup-20261202.json`, no skips).
  **The drain is `/DATA/AppData/cliproxy-text-archive`: 23 GB yesterday, 29 GB
  today** (`CLIProxyAPI` stays at 8.3 GB). At about 6 GB a day the 10 GB floor
  is about one day away, and it would block Sunday's batch build. The cleanup
  script does not touch that directory, so this needs the operator.
- Nothing taken and nothing deployed. No class A, B or M change, and no advisor
  switch.
- No deploy was left open by an earlier run (last deploy 6cddc9b794, `deployed`).
  No idle-deploy, prepare or watchdog unit is active.
- Weekly batch: one row queued (e427d6be).

## Advisories

No new advisories. GHSA-4w5v-m7vx-jpmh and GHSA-j4xx-x47j-7h54 (2026-10-27) are
already covered in the fork.

## Commit triage

`batch_check.py commits` lanes (`.tmp/upstream-watch/batch-check-20261202.json`),
then the judgment for each commit:

- **Queued: e427d6be** (`queue` lane, 10 non-test lines). Codex detection for
  Responses terminal events now also accepts the `X-Codex-Window-Id` and
  `X-Codex-Turn-Metadata` headers. Of the 456 `/v1/responses` request logs, 327
  carry `Originator: T3 Code` and `X-Codex-Window-Id`, and 129 are `codex-tui`.
  The served `isCodexResponsesClientRequest` (UA via `multiagentv2.IsCodexClientUserAgent`
  plus a fixed originator list) does not match T3 Code's
  `User-Agent: T3 Code/0.172.0 ...`. Those clients therefore get a bare `error`
  frame instead of `response.failed` when an upstream stream fails. Upstream
  #8596 describes exactly this setup. The request logs hold 0 `event: error` or
  `response.failed` frames, so there is no class B evidence. Not
  routing-adjacent: handler framing only.
- **Unused providers or test-only (`skip` lane or unused).** 6ec39992, 1d2fcdb6,
  c79b3ece (test-only); d41b2b83 (3.4k lines), 4ddebdd4, 26f5bf0f (Antigravity,
  with protected config/auth hunks); 522f29be, 309a4a38, 52532d8f (Copilot, with
  protected registry/auth/conductor hunks); fcf3cfc2 (Gemini/Vertex option, with
  protected config hunks).
- **Skipped after a check.**
  - 3d444a02: phases (`final_answer`/`commentary`) on replayed assistant text in
    the Claude→Codex translator. It applies only to gpt-* on `/v1/messages`.
    Request logs hold 0 such requests (548 `/v1/messages` logs), and `main.log`
    has 0 `provider=codex` lines on `/v1/messages`. It also builds on the
    opt-in visible-commentary feature cc4b9949 (`pendingCommentaryMirror`), which
    the fork lacks.
  - 6101a906: Claude→OpenAI chat-completions streaming of tool arguments. 0
    `/v1/chat/completions` requests in `main.log`.
  - 5a7bc062: pluginhost cancellation during host-model stream bootstrap
    (plugin→host model callbacks). 0 `pluginhost` or host-model lines in
    `main.log`, and the OpenCode Go provider plugin is not known to use host
    model callbacks.
  - 0da49b77: debug logging only.
  - 4fba8f1a (`operator`): per-credential model aliases applied on a management
    field patch. It touches protected `internal/watcher/synthesizer` and
    `sdk/cliproxy/auth/oauth_model_alias.go`, and has no class N benefit
    (production does not patch per-credential aliases live).
  - 73bd198b (`operator`, 1.3k lines): new v8 endpoint to release
    session-affinity bindings. A feature on protected selector/session code,
    with no client benefit.
  - dee47b32 (`operator`): Codex refresh journal pre-send classification. The
    fork has no refresh journal (68cd7572 was left out on purpose).
  - 4d5d054b (`operator`): keeps LCP session lineage on a retryable failure and
    stabilizes compaction IDs. Protected selector/conductor code that changes
    session-affinity keys (routing-adjacent). No symptom, so it was added to
    watch items next to ee5225e1.
  - e4c08be1 (`operator`): per-model `session-affinity-rebind-on-models`. A
    routing feature on protected config/conductor code, with no benefit.
  - 63eb891f (`operator`): configurable Claude cloak entrypoint and system-prompt
    prefix. An opt-in feature on protected `internal/config` and
    `internal/auth/claude`, with no need.

## Model check

- Routable: 34 models (gpt-* from the Bearer listing, Claude IDs from the
  Anthropic listing), identical to `known_models`. No new model, so no test
  request.
- `router-for-me/models` e84685a2 (2026-12-01) adds `gpt-6-luna-decisions` with
  `owned_by: copilot`. Copilot is unused, and the model is not routable here.
- Codex picker catalog: the crontab block `cliproxy-catalog-compat` is unchanged
  (hourly at :17) and logged `unchanged` at 01:17, 02:17 and 03:17 (14 models).
  Official `codex_client_models.json` was last changed 2026-11-17 (829b3b7f). No
  routable gpt-* model is missing from the compat file.
- Codex client: 0.170.0, and the highest `minimal_client_version` is 0.166.0, so
  no upgrade is needed.
- Advisor: no newer Sol or Opus, so no switch.

## Production logs

`main.log` covers 2026-12-01 12:12 to 2026-12-02 04:01 (about 15.8 h). Client
statuses for `/v1/messages` + `/v1/responses` (`gin_logger`): 11,511 x 200,
231 x 499, 8 x 429, 5 x 503, and 0 x 400/409/5xx otherwise.

- 8 x 429 `/v1/responses`, one client, 14:19–14:22 and 15:23–15:25, 2–224 ms. The
  log line is `turn_rate_limit_exceeded` ("Codex is at capacity") on
  codex-7a5a for gpt-6.2-sol after an LCP affinity hit.
- 5 x 503 `/v1/responses`, one client, 21:33:13–14 (2) and 02:11:44–02:12:24 (3).
  Codex `server_is_overloaded` on codex-7a5a for gpt-6.2-sol (watch item
  deacbf21: still propose-only).
- 1 `unsafe_affinity_unavailable` rejection at 03:29:25, next to two simultaneous
  upstream connection resets (Codex 22 s, Claude 15.5 s). No client 409 was logged.
- claude-e1118377: refresh still fails with `invalid_grant "Refresh token
  expired"` (31 lines, every 30 min). It needs a re-login (watch item 0bfb3d01).

## Gates and reviews

None: nothing was ported, so no gates or reviews ran.
