# Upstream watch 2026-12-16 (Wednesday)

- Served: fe5b4500a78d3721cf8ef79b80ad9287c67434b1 (image e0055bff18d7,
  `cli-proxyapi-fork:weekly-fe5b4500`), container running since 2026-12-15 03:10:52 local
  (weekly-batch release `47a587ee0b`, `status.json` phase `deployed`, final). `/healthz` 200.
  No `cliproxy-idle-*` unit active, no release waiting. No deploy was left unknown.
- `approved_to_ride` and `pending_unapproved` are both empty.
- Upstream: 466d4c96..d5c7cba2 (upstream/main) = 11 commits (9 non-merge; tag v8.1.28).
  Advisories: only the two 2026-10-27 GHSAs (already handled), none new.
- Not Sunday (`TZ=Europe/Berlin date +%u` = 3). Post-deploy comparison 2 of 3 for the
  weekly batch (see below).

## Disk

- Start: 16.7 GB free (`warn`), so `clean` ran at once: 16.6 -> 24.5 GB (`ok`). It removed the
  fixtures of releases 47a587ee0b and 88ebc11028 (now over 24 h old), the unshipped
  `cli-proxyapi-fork:release-60bbbcff` image (6ee2dec7998f; it must be rebuilt if that release is
  retried), Docker build cache, dangling images, npm and apt caches. Output:
  `ops-state/upstream-watch/cleanup-20261216-warn.json`.
- Nothing was built, prepared or deployed in this run.
- End-of-run `clean`: 24.5 -> 24.5 GB (`ok`); only build cache, dangling images and apt.
  Output: `ops-state/upstream-watch/cleanup-20261216.json`.

## Commits

`batch_check.py commits` output: `ops-state/upstream-watch/batch-check-20261216.json`.

Evidence sources: `logs/main.log` 2026-12-15 16:57 to 2026-12-16 04:02 (~11 h); request logs
(391 `/v1/responses`, 239 `/v1/messages`, up to 04:02); the error-capture journal for
2026-12-15 04:02 to 16:57.

| Upstream | Lane (batch_check) | Decision | Reason |
|---|---|---|---|
| d5c7cba2 | queue | skip | Docs and a sponsor image only |
| 365b0e92 | operator | skip | Refactor follow-up of 7b9234d6 (moves Codex effort-update code); protected `internal/registry`; no behaviour benefit on its own |
| da826924 | operator | skip | Windows S0 Modern Standby refresh deferral. The fork has no `internal/auth/power_windows*.go` power-state machinery and production runs on Linux, so the deferral it relaxes never happens here. Protected `internal/auth`, `sdk/cliproxy/auth` (401 lines) |
| d039fe22 | operator (563 lines) | skip | Tool-result images relayed to user messages on the OpenAI-compatible executor and the `openai/openai/responses` translator. The only openai-compatibility entry (`opencode-go-remote`) is `disabled: true`, and main.log shows 0 requests on any non-Claude/non-Codex model (all executor lines are `claude-*` or `gpt-*` on the Claude/Codex providers). No production path |
| 9d1df84a | operator | skip | Google Ultra credential-wide cooldown (unused provider) |
| 7b9234d6 | operator | skip | Derives `SupportConfigurationUpdate` for Codex models from the client catalog's `supports_reasoning_effort_updates` instead of the routing catalog's legacy flag. The fork still gets the flag: the official `models.json` sets `support_configuration_update: true` on every codex-free/team/plus/pro entry, and the fork's `internal/thinking/apply.go` consumes it. 0 of 391 `/v1/responses` request logs carry a `configuration_update` item. Protected `internal/registry`, `sdk/cliproxy/auth`. Added as a watch item |
| a10db56b | skip | skip | Docs only |
| 72cc50e4 | skip | skip | Gemini/Vertex/AI Studio usage metadata (unused providers) |
| 70dca671 (merge 719f91c6, #8546) | queue | skip | Avoids copying merged Responses WebSocket transcripts. 0 `GET /v1/responses` (client WebSocket) in main.log; the saving is specific to upstream's ojson `SetRaw`, and the fork's gjson/sjson path copies either way. No production benefit |

Merge 52ec4466 (#9102) carries 7b9234d6. Nothing was taken as class A, B or M. No weekly-batch
rows were added.

## Models

- Routable: 17 `gpt-*` (Bearer `GET /v1/models`) and 18 real Claude IDs (Claude-format listing),
  identical to `known_models`. No new model, so no test requests.
- Codex picker catalog: the official `codex_client_models.json` last changed in router-for-me/models
  b30df53b (2026-12-12 04:38Z). The compat file `static/catalogs/codex-client-compat.json` was
  written 2026-12-12 06:17 local, has 15 entries and covers all 12 routable non-image `gpt-*`.
  The `cliproxy-catalog-compat` cron block is unchanged and reports `unchanged` hourly (last
  03:17 local).
- Local Codex: `codex-cli 0.177.3`; the highest `minimal_client_version` is 0.177.0
  (gpt-6.3-astra). No upgrade needed.
- Advisor: `gpt-6.2-sol` and `claude-opus-5-5` are still the newest of their lines. No switch.

## Post-deploy comparison (2 of 3, weekly batch 47a587ee0b)

Baseline (`ops-state/upstream-watch/baseline-20261215.json`, 2026-12-14 16:12:53 to
2026-12-15 03:10:29): `/v1/messages` 6492 x 200, 22 x 499; `/v1/responses` 4258 x 200,
128 x 499; 0 x 5xx.

main.log window 2026-12-15 16:57:19 to 2026-12-16 04:02:10:

| Endpoint | 200 | 400 | 499 | 503 |
|---|---|---|---|---|
| `POST /v1/messages` | 7011 | 0 | 1 | 0 |
| `POST /v1/responses` | 6583 | 1 | 266 | 6 |

Gap 2026-12-15 04:02:26 to 16:57:18 (error-capture journal, non-2xx only): `/v1/responses`
205 x 499 (`client_cancel`) and 3 x 503 (`upstream_transport`); nothing on `/v1/messages`.

- The 503s are not new and not from the batch. All are class `upstream_transport`: Codex edge
  resets on account caf7f237 (`upstream connect error or disconnect/reset before headers. reset
  reason: connection termination`, gpt-6.3-astra) at 18:47:38 and 00:41:46, each followed by one
  or two fast client retries that got the same 503. The error-capture journal shows this class
  1 to 3 times a day before the deploy (12-05: 3, 12-10: 2, 12-11: 2, 12-12: 1, 12-14: 1) and
  2 since (12-15, 12-16). Neither batch row (uniqueItems strip, Codex client headers on
  terminal events) touches the transport.
- The 400 (e8b024fa, 21:45:47, 58 s) is `client_upload`: a 0-byte body, the known truncated
  client upload.
- `/v1/responses` 499 share 3.9% vs 2.9% in the baseline; client cancellations, within the
  pre-deploy range (5.4% on 2026-12-13).
- Client-visible 5xx: 6 of 13,868 requests (0.04%), far below the 2% rollback trigger.
- `scripts/error-capture.py check --since 2026-12-15T03:10:44+01:00`: 0 client-visible
  account/session errors (exit 0). One internal `unsafe_affinity_unavailable` ownership
  rejection at 03:15:06 (binding hit, gpt-6.3-astra) did not reach the client.

Verdict: no regression. No rollback release prepared. One comparison left.

## Watch items

Triggers checked in main.log (~11 h): 0 `invalid_grant`, 0 `refresh_token_reused`,
0 `Refresh token expired`, 0 `uniqueItems`, 0 `subscription_sharing_usage_limit_exceeded`,
0 `server_is_overloaded`, 0 `insufficient_quota`, 0 `credit_balance_exhausted`,
0 `tos_violation`, 0 `panic`, 0 `non-whitespace`, 0 `i/o timeout`, 0 `account_policy_unavailable`,
1 `unsafe_affinity_unavailable` (internal, see above), 0 `account_policy_owner`, 0 `bio_policy`,
0 `content_policy_violation`, 0 `budget_tokens`, 0 `unknown provider for model`. No watch item
triggered.

New watch item: 7b9234d6 (+ 365b0e92). Trigger: router-for-me/models drops the legacy
`support_configuration_update` flag from `models.json` (the fork would then collapse Codex
`configuration_update` items into a top-level effort), or Codex clients start sending
`configuration_update` items. Action: propose only (protected `internal/registry`,
`sdk/cliproxy/auth`).

## Weekly batch

Unchanged: 1 Queued row (local 946fdf96 + 3 review fixes), 7 Needs operator rows (d059100f
approved by the owner via Inbox). Next batch Sunday 2026-12-20, 04:00.
