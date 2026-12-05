# Upstream and model watch, 2026-12-05

Range: `c5e4a6d6..720de54a` (upstream/main), 46 commits (44 non-merge),
release v8.1.15.
Served commit: `578bb6bb` (image 0743bfe57dc7, `cli-proxyapi-fork:owner-fallback-578bb6bb`),
container running since 2026-12-04 22:25Z, `/healthz` 200.
Saturday run (`date +%u` = 6), so the weekly batch did not ship.

## Summary

- Disk: **10.4 GB free at the start (`low`)**, so `clean --aggressive` ran first:
  10.4 → 11.2 GB (`low`), just above the 10 GB build floor
  (`.tmp/upstream-watch/cleanup-20261205-pre.json`). It removed the Go build and
  module caches (0.6 GB), Docker build cache, dangling images, apt, npm and the
  journal. Free space fell from 15.4 GB at the end of the 2026-12-04 run, after
  the operator's 578bb6bb build and prepare. The final `clean` is in
  `cleanup-20261205.json`.
- Nothing taken and nothing deployed. No class A, B or M change, and no advisor
  switch.
- Last deploy (not a watch run): operator interrupt release `4215128eac`,
  status.json `deployed` (final), commit 578bb6bb, interruption 11.96 s,
  0 requests and 5 connections cut. Now recorded in `state.json`.
  No idle-deploy, prepare or watchdog unit is active.
- Weekly batch: two **Needs operator** rows added (deacbf21 + 7dd360d9, and
  df35c451). No Queued rows added.

## Advisories

No new advisories. GHSA-4w5v-m7vx-jpmh and GHSA-j4xx-x47j-7h54 (2026-10-27) are
already covered in the fork.

## Production evidence (main.log 2026-12-04 16:08 → 2026-12-05 04:01, ~12 h)

Client statuses (gin_logger, `/v1/messages*` and `/v1/responses`):
- `/v1/messages*`: 9089 × 200, 3 × 400, 9 × 499.
- `/v1/responses`: 2880 × 200 (POST), 1 × 200 (GET, one WebSocket session),
  1 × 400, 43 × 499.
- 0 × 5xx, 0 × 409, 0 × 429. The Codex overload bursts of 12-03/12-04 did not
  recur in this window.

**Watch item resolved: unexplained 400s on `/v1/messages?beta=true`.** The
error collector classifies them as `client_upload`: request body 0 bytes,
`Invalid request: unexpected EOF`, user agent
`claude-cli/2.1.327 (external, t3-code, agent-sdk/0.3.321)`, one session, client
100.120.138.39 (12-04: 15, 12-05: 3). The client's upload ends before the body
arrives. This is client or network side, not a router fault, and no upstream
fix applies.

## Commit triage

`batch_check.py commits` lanes are in `.tmp/upstream-watch/batch-check-20261205.json`.
The judgment for each commit follows.

### Needs operator (added)

- **deacbf21 + 7dd360d9** (Codex nested Retry-After on overload errors and
  inferred WS statuses). The checker lane is `queue`, but it moves to Needs
  operator: `retryAfterFromError` feeds the fork's Codex capacity recovery and
  cooldown timing, so it is routing-adjacent. It is the prerequisite of
  df35c451.
- **df35c451** (#8789, reconcile overload Retry-After and WS failover).
  Protected `sdk/cliproxy/auth` (conductor selection, execution, cooldown,
  stream, errors, home_concurrency), 762 non-test lines. It builds on
  deacbf21/7dd360d9 and 4da9f685 (an existing row). It targets the recurring
  Codex overload 503s, but it overlaps the operator's local dec94a7f + 94f03609.
  Recommendation: pick one approach first.

### Skipped

- Unused providers (Antigravity, Gemini, Copilot): bef4e229, bae1224e, 43f07925,
  517e94e5, 615ba030, 3de9698c, a3e65a5c, 7f09ac5e (checker said `queue`, but it
  is Antigravity-only), 27e3c837, e296df89, eec53e0b, aa1decff, 6417389c,
  f46cc8fd, 0e81cba1, dcd2a50b, 25c0e34a, fa297351, 74087102, ee2d75d3,
  78cb8cb4, ddf214c5, 4f4c120d, 34be002e, 0b5e85c4, 720de54a, 9476af88,
  a7422fcd.
- 36a31363 (plugin-stream post-terminal delivery): protected
  `conductor_stream.go`. OpenCode Go plugin traffic shows 148 main.log lines
  with 0 warn/error, so no symptom.
- 684bf158: needs `helps/plugin_stream_terminal.go` from 36a31363. Its
  WebSocket half is unused (1 WS request in 12 h).
- 8d9ee55a, fc32eca2 (stream completion bookkeeping on early cancel):
  protected, no symptom.
- 901b3aa6 (per-credential UUIDv4 session IDs for cloaked Claude): session
  identity is routing-adjacent and protected (`selector.go`). Production
  callers are Claude Code with native session passthrough, so there is no
  benefit.
- bb282dba (cloak cache TTL): adds a config key (protected config and
  `config.example.yaml`). It is cloaked-only, and Claude Code passes through.
- fb522bb3 (PersistMetadataEntry runtime state), de7e84f7 (credential_quota
  model projections): protected auth, no symptom.
- 63b80cfd (catalog fetch timeout and proxy-url): protected registry and config.
  Catalog fetches work (models current, compat cron `unchanged` hourly).
- a5b377ee ("reset after" → "retry after" in the Claude 429 text): n/a. The
  fork does not emit that message (it comes from 4da9f685).
- cc450105 (TransportCache lock): in the fork, TransportCache is used only by
  the Antigravity executor.
- 06c1534a (499 instead of an empty 200 on cancel before the first chunk): it
  changes only the recorded status for clients that are already gone. No
  client-visible benefit.
- 88347052 (atomic auth `disabled` PATCH): the operator never disables
  accounts through the panel.
- 92eac95a (restore plugin auth records after a failed re-login): no plugin
  OAuth re-login traffic. No benefit.
- e740a337 (WS terminal close): Responses WebSocket is effectively unused.

## Model check

- Routable: 34 models, identical to `known_models`. No new models, so no test
  requests were needed.
- Codex compat catalog: covers every routable gpt-* model. The cron
  `cliproxy-catalog-compat` runs hourly with `unchanged` (sha ea1f152a). The
  models repo head is still f8956d44 (2026-12-02).
- Local Codex 0.170.0 meets every `minimal_client_version`. No upgrade.
- Advisor: no newer Sol or Opus. No switch.

## Gates and reviews

None ran: nothing was ported.
