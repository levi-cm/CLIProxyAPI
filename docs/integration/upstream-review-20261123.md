# Upstream review 2026-11-23 (upstream/main 6eb8554f, v8.1.1)

Daily watch run per `ops/upstream-watch/README.md`. This review covers the 35
non-merge commits in `69607634..6eb8554f` (v8.1.1, published 2026-11-22 16:10Z),
against production `82406840` (image ff61fe43ec2e
`cli-proxyapi-fork:claude-reset-82406840`, container started
2026-11-21T20:23:03Z, State `running`, healthz 200 at run start). No
`cliproxy-idle-*` unit was active and no release was waiting. No deploy was
left open by the previous run.

## Model check

- Routable models: authenticated `GET /v1/models` (Bearer and Claude format)
  both 200. 16 `gpt-*` and 18 real `claude-*` IDs, identical to `known_models`.
  No new models, so no test requests were due.
- Codex picker catalog: `static/catalogs/codex-client-compat.json` (written
  2026-11-18 19:19, 14 models) lists every routable non-image `gpt-*` model. The
  `cliproxy-catalog-compat` crontab block points at
  `.tmp/retained/cliproxy-catalog/refresh_catalog.py`; hourly runs log
  `unchanged` (latest 03:17, sha256 ea1f152a…). No repair needed.
- Codex client: `codex-cli 0.170.0`; highest catalog `minimal_client_version`
  is 0.166.0. No upgrade needed.
- Advisor: no newer Sol (`gpt-6.2-sol` current) or Opus (`claude-opus-5-5`
  current). No switch.

## Advisories

No new advisories. GHSA-4w5v-m7vx-jpmh and GHSA-j4xx-x47j-7h54 (2026-10-27) stay
fixed by `7bcd5867`, an ancestor of the served commit.

## Evidence

`logs/main.log` covers 2026-11-22 08:58 to 2026-11-23 04:01 (about 19 h; the
first five hours since the last run have rotated out). `gin_logger` status
column, client paths:

- 5082 × 2xx `POST /v1/messages`, 2967 × 2xx `POST /v1/responses`;
- 285 × 499 on `/v1/responses` and 21 × 499 on `/v1/messages` (client cancels);
- 10 × 400 `POST /v1/responses`, one client (100.101.11.48), 18:14:19–18:17:35,
  durations 31 s to 2 m 48 s. No other log line carries those request IDs and
  the request logs have rotated, so the cause is not established. No upstream
  commit in this range targets it; not class B.
- 6 × 429 `POST /v1/messages` (19:45, 20:27, 20:30, 21:09, 22:21, 22:25), all
  `claude-opus-5-5` on one Claude account, each paired with
  `claude_ratelimit.go` "Anthropic rate limit window rejected; falling back to
  generic exponential backoff". 120 × "claude limit window full" in the log.
  Spread over the evening, comparable with the 8 × 429 of 2026-11-20; not the
  "regular terminal 429s with the whole pool cooling" trigger of 4da9f685.
- 0 × 5xx.
- 866 × 404 `HEAD /api/hello` and `/claude-code/api/hello` (Claude Code / Bun
  reachability probes; not routed, harmless).

Conductor: 1 × `connection reset by peer` (2026-11-23 03:38:57, Claude
sonnet-5-5, 28 ms); failover to the second Claude account, client got 200 in
880 ms. Not the idle-reuse stall/EOF pattern of 2c5b01f4.

0 `panic`, `non-whitespace thinking`, `bio_policy`,
`misalignment_policy_violation`, `content_policy_violation`,
`Refresh token expired`, `invalid_grant`, `unexpected EOF`,
`server_is_overloaded`, `account_policy_owner_unknown`,
`account_policy_owner_conflict`, `usage_limit_reached`, `model_cooldown`,
`org:create_api_key`, `invalid_json_schema`, `uniqueItems`, `empty_stream` or
`advisor_tool_result` lines. 1 Haiku 5.5 request (14:10, bound normally).

Request logs (494 `v1-responses-*`, 655 `v1-messages-*`, 02:00–04:02): 0
`claude-*` models on `/v1/responses`; every `include` is
`["reasoning.encrypted_content"]` (873 occurrences), none carries
`web_search_call.*` or `output.encrypted_content`.

Plugins: only the `opencode-go-cliproxyapi` provider plugin is configured; no
scheduler plugin.

## Commits

| Commit | Change | Decision |
| --- | --- | --- |
| 6eb8554f | Go module bump, moego alpha.5 | Skip: no advisory, `go.mod`/`go.sum` protected; fork uses gjson |
| 8a8c2343 | Gemini 4 Neon catalog entry | Skip: unused provider, `internal/registry` protected, catalog is remote |
| f89d408e | Copilot/Devin published routes | Skip: unused providers; `sdk/cliproxy/auth` protected |
| 254d0c2c | pluginhost multi-scheduler fallthrough | Skip: no scheduler plugin configured; touches `sdk/cliproxy/auth` conductor (protected) |
| f9ac9ffc | Header-based session subagent isolation | Skip, watch: changes session IDs, which key the fork's conversation-ownership bindings (`account_policy_bindings.go`); routing-adjacent, test hunk in `sdk/cliproxy/auth`; no symptom |
| 7f22743a | Codex Responses `include` allowlist and restore for non-ChatGPT upstreams | Skip, watch: production clients send only `reasoning.encrypted_content`, which is already kept; restore path is for SIWC / `codex-api-key` upstreams (unused) |
| c71aa824 | Claude-on-Responses adjacent thinking block order | Skip, watch: 0 `claude-*` requests on `/v1/responses` |
| 8cab158f | Claude-on-Responses tool-output `cache_control` | Skip, watch: same; translator-only |
| b2151d64 | Thinking: orphan includeThoughts after Antigravity budget strip | Skip: triggered only by the Antigravity applier |
| dd0d80c8 | Antigravity credits session metadata | Skip: unused provider; `sdk/cliproxy/auth` protected |
| 679166b8 | xAI WebSocket ID-state eviction | Skip: unused provider |
| c9e6e2e3, cad3ae5d | Native Gemini schema normalisation | Skip: Gemini-only paths |
| 28b281d5 | Devin Responses replay signatures | Skip: unused provider |
| feadc90b, cbfc90ad | Copilot OAuth / static lookup | Skip: unused provider |
| 16bf182f, 555bdb4b, 28134004, 08098d24, ec25cc83, 327b4c61, fb989e5f, ca43428b, 55e5a7ea, 127c50bc, 3988a389, 14e12fb5, acf238f6, 737ba4c6, d214f881, d2086b4c, 94b164bf, e0cc1cf8, 753bfa19 | Antigravity fixes | Skip: Antigravity unused |

Nothing was taken. No class A, B or M change and no advisor switch, so there was
no port, gate run, review or deploy.

## State

- `last_reviewed_upstream` = 6eb8554f0ede597b2aa3e508ffb3f111d3c2b9e6.
- `approved_to_ride` and `pending_unapproved` stay empty.
- New watch items: f9ac9ffc (propose only), 7f22743a, c71aa824 + 8cab158f.
