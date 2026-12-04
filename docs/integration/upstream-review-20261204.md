# Upstream and model watch, 2026-12-04

Range: `1c0d1cd5..c5e4a6d6` (upstream/main), 40 commits (no merges), releases
v8.1.13 and v8.1.14.
Served commit: `581aec65` (image 54731ae9ad39, `cli-proxyapi-fork:credit-ledger-581aec65`),
container running since 2026-11-28 09:42Z, `/healthz` 200.
Friday run (`date +%u` = 5), so the weekly batch did not ship.

## Summary

- Disk: **5.7 GB free at the start (`critical`)**, so `clean --aggressive` ran
  first: 5.7 → 15.4 GB (`warn`), above the 10 GB build floor
  (`.tmp/upstream-watch/cleanup-20261204-pre.json`). The space came back mostly
  from the Go build cache (8.5 GB), plus the Go module cache (0.5 GB), the npm
  cache (0.7 GB), `.tmp` scratch (0.3 GB), Docker build cache and the journal.
  Free space had fallen from 17.0 GB at the end of the 2026-12-03 run. The
  cause was mainly Go build output from other sessions; the text archive grew
  29 → 30 GB. `CLIProxyAPI` is 8.6 GB. The final `clean` is in
  `cleanup-20261204.json`.
- Nothing taken and nothing deployed. No class A, B or M change, and no advisor
  switch.
- No deploy was left open by an earlier run (last deploy 6cddc9b794, `deployed`).
  No idle-deploy, prepare or watchdog unit is active.
- Weekly batch: one **Needs operator** row added (6a44d386). No Queued rows
  added.

## Advisories

No new advisories. GHSA-4w5v-m7vx-jpmh and GHSA-j4xx-x47j-7h54 (2026-10-27) are
already covered in the fork.

## Production evidence (main.log 2026-12-03 20:21 → 2026-12-04 04:02, ~7.7 h)

Client statuses (gin_logger):
- `/v1/messages?beta=true`: 9774 × 200, 15 × 400, 4 × 499.
- `/v1/messages`: 686 × 200, 5 × 499.
- `/v1/messages/count_tokens`: 368 × 200.
- `/v1/responses`: 5036 × 200, 26 × 503, 210 × 499.

The 503s on `/v1/responses` come in 6 bursts (20:53, 20:56, 01:41, 01:54,
02:16–02:17, 02:47). All are upstream Codex errors on codex-7a5a for gpt-6.2-sol:
"server_is_overloaded", "Unable to verify model access right now" and a generic
"An error occurred while processing your request". This recurs the deacbf21
watch item. No new upstream commit addresses it.

The 15 × 400 on `/v1/messages?beta=true` (mostly client 100.120.138.39,
1.3–4.2 s, none with a selector or executor line) have no recorded cause. No
`error-v1-messages-*` request log exists, and error-capture has only the gin
line. They are not class B evidence. Watch item added.

The in-stream Codex 400s on `/v1/responses` (error-capture `invalid_request`,
12 request logs) are upstream `cyber_policy` content refusals. That is not a
proxy fault.

## Commit triage

`batch_check.py commits` lanes (`.tmp/upstream-watch/batch-check-20261204.json`),
then the judgment for each commit.

### Needs operator (added)

- **6a44d386** (`operator`, 40 lines): sends the current Claude Code TLS
  ClientHello (X25519MLKEM768 first, key shares X25519MLKEM768 + x25519, Ed25519
  and ECDSA-P521 signature schemes, Node cipher order for the OAuth profile).
  - It touches protected `internal/auth/claude/utls_transport.go`, the OAuth
    refresh transport. The inference half is in unprotected
    `helps/utls_client.go`.
  - Evidence: the request logs show client Claude Code 2.1.321 (15),
    2.1.325 (116), 2.1.327 (87) and 2.1.336 (29), all in the 2.1.321–2.1.334+
    range that offers X25519MLKEM768. The served fork advertises CLI 2.1.321 in
    headers but still sends the 2.1.220 x25519-only hello. So every Claude
    OAuth request has a TLS fingerprint that matches no current Claude Code
    build.
  - The fork's `refraction-networking/utls v1.8.2` supports X25519MLKEM768.
  - No routing change.

### Skipped

- **Unused providers (`skip` lane).** 4c66c37e, 90a1b2f7, 8a913832, c016622a,
  cefb5a66, 8999634a, e70e4442, 0abfcc5f, 37bb1f91, 5cbb1255, c85d7f31,
  b71cba5b, 7b852ae1, 0ba62cda, 07dea1d0, 0a9e8414, 2609fdf2 (Antigravity /
  Gemini Interactions); 59b8369b (test-only).
- **Unused providers in other lanes.**
  - e6a2d559 (`queue`, 232 lines): Antigravity continuation credits. The
    checker misses it because it touches shared `helps/` files.
  - 251c401d (`queue`): snake_case `retry_delay` / `quota_reset_delay` in the
    Google retry helpers. Only Google-format errors carry these fields.
  - e4188d4d (`queue`): Kimi SSE terminal frames. Kimi is unused (the checker
    still lacks `kimi`).
  - a5e27d3b, 79299573, ecf210ae (`operator`): Antigravity failover, refresh
    and lazy discovery in protected `sdk/cliproxy/auth`.
  - 46e5c9f3 (`operator`, 517 lines): Home LCP route release; Home is unused.
  - 40e57c5e, ef723ed2, d0706c2f (`operator`) and 20b2dc35 (`queue`): the new
    "Decisions" capability routing (Copilot / Home / GPT-6 Luna Decisions). It
    is a feature on protected registry and conductor code. 20b2dc35 depends on
    the others. No production client uses Decisions.
- **Skipped after a check.**
  - fff7817b (`queue`, 3 lines): o200k token estimate for gpt-6 in Codex
    count_tokens. Both count_tokens request logs are claude-opus-5-5, and Claude
    count_tokens does not use this tokenizer. No gpt-* count_tokens traffic was
    seen.
  - 1256eef2 (`queue`): forwards `anthropic-ratelimit-*` headers on Claude
    429s. Forwarding is gated by `passthrough-headers`, which production does
    not set (default off), so there is no client-visible effect. It also changes
    `claudeRateLimitError` to a pointer type, a risk for the fork's type checks.
  - c5e4a6d6 (`queue`, 145 lines):
    - Claude tool-argument buffering (string concatenation to `strings.Builder`)
      plus shared `service_tier` normalization.
    - Clients send no `fast`/`priority` tier: request logs carry only
      `auto`/`default`/`standard`.
    - The buffering change exists for ojson byte ownership, which does not
      apply under gjson. The quadratic cost is negligible at the observed sizes
      (38 of 243 `/v1/messages` logs mention gpt-*).
    - It needs a new `internal/translator/common` file.
  - 7e251896 (`queue`): Responses → Chat Completions JSON-string tool output.
    No openai-compat or chat-format provider is used.
  - 63ae1fdc (`queue`): non-string `error.code` in Responses WebSocket frames.
    0 `GET /v1/responses` in `main.log`; clients use HTTP.
  - a7a294cb (`queue`): TTFT parsing for coalesced plugin stream events. It is
    usage-statistics only (`accountpolicyusage` `ttft_ms`), and routing does not
    consume it (same reasoning as ecce67f0 on 2026-12-01).
  - 704d76b3 (`operator`, 791 lines): first-party Claude Code headers
    (Request-Class, Prompt-Id, Sandy-Plover), new betas, and
    `cc_turn_origin`/`cc_prompt_index`/`cc_turn_index` billing turn fields.
    - It builds on 63eb891f and d30609e1, which the fork does not have
      (skipped 2026-12-02/03).
    - It is a large ojson-heavy rewrite of the fork's diverged cloaking.
    - No Claude 400/403 on header or beta grounds was seen.
    - Watch item added.
  - 609c7e80 (`operator`): `MergeRefreshedAuth` preserves active cooldowns and
    clones ModelStates. Protected and routing-adjacent (cooldowns), with no
    symptom observed. Watch item added.
  - 5d20d810 (`operator`): `execution_auth_refresh.go` does not exist in the
    fork, so it does not apply.
  - 88afd712 (`operator`, 799 lines): `.json` filenames for plugin OAuth
    credentials. Production has no extensionless auth files (only `.json` plus
    `.json.lock`). Protected store and auth code.

## Model check

- Routable models: 34, the same as `known_models` (no new or removed models).
- No test requests were needed.
- Codex picker catalog: the cron `cliproxy-catalog-compat` runs hourly and
  reports `unchanged` (sha256 ea1f152a…, 14 models).
  - Official `codex_client_models.json` was last changed 2026-11-17 (829b3b7f).
  - The newest models-repo commits (f8956d44, e84685a2: GPT-6 Luna Decisions)
    touch the routing catalog only.
  - No routable gpt-* model is missing from the compat file.
- Local Codex 0.170.0 is sufficient; no upgrade.
- Advisor: no newer Sol or Opus model, so no switch.

## Gates and reviews

None. Nothing was ported.
