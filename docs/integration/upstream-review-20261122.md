# Upstream review 2026-11-22 (upstream/main 69607634, v8.1.0)

Daily watch run per `ops/upstream-watch/README.md`. This review covers the 47
commits in `f5c5681a..69607634` (v8.1.0, published 2026-11-21 19:03Z, plus two
later commits), against production `82406840` (image ff61fe43ec2e
`cli-proxyapi-fork:claude-reset-82406840`, container started
2026-11-21T20:23:03Z, State `running`, healthz 200 at run start). No
`cliproxy-idle-*` unit was active and no release was waiting.

## Previous deploy

Interrupt release `da5d4a1227` (operator-run, not a watch deploy) is final:
`status.json` phase `deployed`, host-verified (running, commit 82406840,
mandatory refills on, history healthy). Interruption 13.015 s, 10 requests and
20 connections cut, 5067 owners preserved. Rollback handle: image df0280d3afe8
(60ed2b2f). It shipped:

- 447a355d (subagent-advice Claude capacity fix), previously
  `pending_unapproved` and released with the operator's approval;
- 8008ff62, the port of upstream 51b98e74 (management bcrypt cache), previously
  `approved_to_ride`.

Both state lists are now empty. The production branch has only test/doc
commits after 82406840 (6f1d20d2, 857af5ac).

## Model check

- Routable models: authenticated `GET /v1/models` (Bearer and Claude format)
  both 200. 16 `gpt-*` and 18 real `claude-*` IDs, identical to `known_models`.
  No new models, so no test requests were due.
- Codex picker catalog: `static/catalogs/codex-client-compat.json` (written
  2026-11-18 19:19, 14 models) lists every routable non-image `gpt-*` model. The
  `cliproxy-catalog-compat` crontab block points at
  `.tmp/retained/cliproxy-catalog/refresh_catalog.py`; hourly runs log
  `unchanged` (latest 03:17, sha256 ea1f152a…), so the official
  `codex_client_models.json` has not changed. No repair needed.
- Codex client: `codex-cli 0.170.0`; highest catalog `minimal_client_version`
  is 0.166.0. No upgrade needed.
- Advisor: no newer Sol (`gpt-6.2-sol` current) or Opus (`claude-opus-5-5`
  current). No switch.

## Advisories

No new advisories. GHSA-4w5v-m7vx-jpmh and GHSA-j4xx-x47j-7h54 (2026-10-27) stay
fixed by `7bcd5867`, an ancestor of the served commit.

## Evidence

`logs/main.log` covers 2026-11-20 21:08 to 2026-11-22 04:01 (about 31 h). Since
the last run (2026-11-21 04:00), `gin_logger` status column, client paths:

- 5948 × 2xx `POST /v1/responses`, 9988 × 2xx `POST /v1/messages`,
  325 × 2xx `count_tokens`;
- 382 × 499 on `/v1/responses` and 11 × 499 on `/v1/messages` (client cancels,
  all under 10 s, 16:00–22:00 peak, mostly one client);
- 0 × 4xx (other than 499 and the `/api/hello` probe 404s) and 0 × 5xx.

Conductor: 8 × 429 `Claude weekly limit reached` from one Claude account
(2 at 14:18:54, 6 at 21:23:22–23, right after the cutover). Failover absorbed
all of them; the clients got 200.

0 `panic`, `non-whitespace thinking`, `bio_policy`,
`misalignment_policy_violation`, `content_policy_violation`,
`Refresh token expired`, `invalid_grant`, `unexpected EOF`,
`connection reset by peer`, `server_is_overloaded`,
`account_policy_owner_unknown`, `account_policy_owner_conflict`,
`usage_limit_reached`, `model_cooldown`, `org:create_api_key`,
`invalid_json_schema`, `uniqueItems`, `empty_stream`, `cooldown` or
`advisor_tool_result` lines. No watch item triggered.

Request logs (537 `v1-responses-*`, 316 `v1-messages-*`, 01:49–04:03, about
2.2 h): `/v1/messages` bodies are 294 × `claude-opus-5-5`, 26 ×
`claude-sonnet-5-5`, 0 × `claude-haiku-5-5`. main.log has 4 Haiku 5.5 requests
(2026-11-21 23:37–23:38), all 200.

No SOCKS5 proxy is configured in `config.yaml` or the auth files.

## Commits

| Commit | Change | Decision |
| --- | --- | --- |
| 7ae771fc, 5dff8b67, d059cf28, 9792ac28, 20211183, b824c052, 1ef770d9 | GitHub Copilot provider, alias selection, preset catalog, Home dispatch | Skip. Copilot unused; the shared hunks touch protected `sdk/cliproxy/auth`, `internal/registry` and `internal/config`. Features. |
| 892fc486, 81018ba4, 204be8b9, cdbda2f2, 8e5a98e8, 9176cb22, e0a1e93d, 80fb55d8, 18a03e40, 91ccf284, a3e75421, 093c7efa, acb56c6c, 533edd38, f48975b4, d3e4db8b, c813f779, 4ea1527c, d88d8dcb, 84b838e1 | Antigravity fixes | Skip. Antigravity unused. The shared helpers they add or touch (`sse_json_assembler.go`, `json_retry_helpers.go`, the `claude_tool_choice.go` matcher) are Antigravity-only; the rest touches protected `sdk/cliproxy/auth`, `internal/auth`, `internal/config`. |
| cb5f62f7 | Devin GPT reasoning across Responses tool calls | Skip. Devin unused. |
| 7a5dee52 | Claude: accept Haiku 5.5 helpers without `prompt-caching-scope` beta on custom base URLs (#7809) | Skip, watch. Unprotected (executor `helps`), 2-line change. Not class B: the 4 Haiku 5.5 requests in main.log all returned 200; the fix only changes whether a native helper keeps its original client and session identity, and no helper request was in the request logs to show which path it took. |
| cec8a7f3 | proxyutil: honor context cancellation on SOCKS5 transports | Skip. No SOCKS5 proxy in use. |
| 6d703fdf | Codex token file fsync before rename (#7718) | Propose only (protected `internal/auth`). Durability on host crash; no observed truncated credential. Low priority. |
| 538f9611, 4aca8df3, df6c8ccb, b4247e19, ab971876, cdd6ae6d, 0147c80f, 8f115808, 486624c7, 2c8b32fd, 8906442b, 5ab97c6d | Conductor stream/attempt fixes: cancel abandoned attempts, close canceled streams during stalls, header preservation, empty-stream classification, metadata isolation, VerifyInference | Propose only (protected `sdk/cliproxy/auth`). No symptom: 0 stalls, 0 `empty_stream`, all 499s under 10 s. |
| 29de31a8, 35afdf07 | Keep disabled / TOS / terminal-401 credentials unavailable through model reconciliation (#7756) | Propose only (protected). No terminal 401s in the window. Watch: a 3 h catalog reconcile reactivating a dead credential. |
| 221d5e08 | Affinity lookup checks for an active plugin scheduler; mixed legacy provider keys | Propose only (protected). No `unsupported` affinity errors observed. |
| 69607634 | Persist server identity, config streaming/upload, git/object/postgres store rework | Skip. Feature; protected `internal/config`, `internal/store`, `internal/watcher`, `config.example.yaml`, `go.mod`. |

Nothing taken, nothing deployed. No class A/B/M candidate and no advisor switch.

## Gates and review

Not run: no port was made.
