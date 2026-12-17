# Upstream watch 2026-12-17 (Thursday)

- Served: fe5b4500a78d3721cf8ef79b80ad9287c67434b1 (image e0055bff18d7,
  `cli-proxyapi-fork:weekly-fe5b4500`). `/healthz` 200. No `cliproxy-idle-*` unit active, no
  release waiting. No deploy was left unknown.
- **The host rebooted on 2026-12-16 at 22:13** (power cut; `last -x`), and the container restarted at
  22:21:17 on the same image. It was not a deploy.
- **Operator activity since the last run.** Local commit 8650cdbab on `feat/usage-split-scheduler`
  ("fix(registry): retry failed model catalog refresh with backoff", protected `internal/registry`).
  - Its image `cli-proxyapi-fork:catalog-retry-8650cdba` (df30cd1c3b28) was built at 22:48.
  - Three prepares failed: f227493d17 at 22:49, 4b0facec87 at 22:53 and 3d8d68e295 at 23:04. The last
    failed with "complete fixture cutover/watchdog cycle exceeded budget". None has a
    `release.json`, nothing was launched, and no watchdog unit is looping.
  - It is not in `approved_to_ride`, and this run did not touch it.
- `approved_to_ride` and `pending_unapproved` are both empty.
- Upstream: d5c7cba2..b2b8f863 (upstream/main) = 20 commits (16 non-merge; tag v8.1.29).
  Advisories: only the two 2026-10-27 GHSAs (already handled), none new.
- Not Sunday (`TZ=Europe/Berlin date +%u` = 4). Post-deploy comparison 3 of 3 for the weekly batch
  (see below).

## Disk

- Start: 14.2 GB free (`low`), so `clean --aggressive` ran at once: 14.2 -> 16.0 GB (`warn`).
  - It removed the Go build cache (0.78 GB), the Go module cache (0.54 GB), Docker build cache,
    dangling images, the npm and apt caches, and trimmed the journal to 500 MB.
  - Nothing was skipped. Output: `ops-state/upstream-watch/cleanup-20261217-aggressive.json`.
- Nothing was built, prepared or deployed in this run.
- End-of-run `clean`: 16.0 -> 16.0 GB (`warn`); only build cache, dangling images and apt.
  Output: `ops-state/upstream-watch/cleanup-20261217.json`.
- **Still on disk, under 24 h old:** the three failed operator prepare fixtures (1.9 GB each,
  ~5.7 GB) and the undeployed `catalog-retry-8650cdba` image (0.3 GB). `disk_cleanup.py` removes
  the fixtures after about 23:04 tonight.

## Commits

`batch_check.py commits` output: `ops-state/upstream-watch/batch-check-20261217.json`.

Evidence sources:
- `logs/main.log` 2026-12-16 19:19 to 2026-12-17 04:03 (~8.7 h);
- request logs (671 `/v1/responses` + `/v1/messages`, up to 04:03);
- the error-capture journal;
- the served management panel (2026-12-09) and the latest panel release v1.29.8 (2026-12-16).

| Upstream | Lane (batch_check) | Decision | Reason |
|---|---|---|---|
| c4465956 (merge b2b8f863, #9086) | queue | skip | Grok 1080p image sizes (xAI, unused provider) |
| d07379ab (merge 5eebc6db, #9106) | operator (1926 lines) | skip | Opt-in MP4 uploads and server-side video reads for Codex Responses. 0 of 671 request logs carry `video/mp4`, `input_video` or `video_url` (the 163 `.mp4` hits are file names in transcript text). Protected `internal/config`, `config.example.yaml`, `sdk/cliproxy/auth`. No production use |
| 4d69fd02, 2e4afffe, c30d3a73, 42c48661 | queue | skip | Follow-ups of d07379ab; the fork has no `internal/codexvideo` or `codex_video.go` |
| 9e2394a4 (merge 74fca0ac) | queue | skip | Follow-up of d07379ab (hosted video validation); same reason |
| dc0c5a7e, 702272c4 | skip | skip | Home heartbeats (unused) |
| 534ab5d9 | operator | skip | Embedded catalog data only (`internal/registry/models/models.json`). The remote catalog supplies it: router-for-me/models 15e901d9 (2026-12-16) already corrected the GPT-6.2 Sol descriptions |
| f31bdc4f | queue | skip | `GET /v8/management/config.yaml?raw=true`. Neither the served panel nor panel v1.29.8 calls `raw=`; there is no consumer, so no benefit |
| fada88f2 (merge 90fd830d, #9115) | operator (1102 lines) | skip | v8 plugin runtime routes and `/v8/management/plugin-routes/:id/*`. Neither panel version references `plugin-routes` or the new runtime fields. The OpenCode Go plugin needs no plugin-owned management routes |
| 21ecb715 | operator (1236 lines) | skip | Plugin "session binding advisor" capability. Protected `sdk/cliproxy/auth` selector, conductor and session_cache, and it changes session-binding behaviour (routing-adjacent). No production plugin implements the capability |
| be4991ff | operator | skip | Follow-up of 21ecb715 (advisor outcome reporting), protected |
| 88bc4f75 | queue | skip | Sponsor docs and images |
| fa312c2b | operator (410 lines) | skip, watch item | Configurable extra Codex client User-Agents (`client.codex.extra-user-agents`, opt-in). In the fork, Codex-client detection gates three things. SIWC credential use: unused. Responses failure framing: already recognises T3 Code by its `X-Codex-*` headers since e427d6be. Codex built-in tool integer normalization: a UA substring check for `codex`. 264 of the 269 Responses request logs on disk already match. The other 5 are T3 Code 0.177.3 on Linux (UA `... unknown (T3 Code; 0.1.16)`) and miss the check; the 2 still on disk when inspected carry `wait_agent` tools and `X-Codex-*` headers. 0 tool-argument errors were seen. A port needs protected config, watcher and `sdk/cliproxy/auth` files plus a production config entry, so the benefit is marginal. Recorded as a watch item |

Nothing was taken as class A, B or M. No weekly-batch rows were added.

## Models

- Routable: 17 `gpt-*` (Bearer `GET /v1/models`) and 18 real Claude IDs (Claude-format listing),
  identical to `known_models`. No new model, so no test requests.
- Codex picker catalog: the official `codex_client_models.json` last changed in router-for-me/models
  b30df53b (2026-12-12 04:38Z). The compat file `static/catalogs/codex-client-compat.json` was
  written 2026-12-12 06:17 local, has 15 entries and covers all 12 routable non-image `gpt-*`.
  The `cliproxy-catalog-compat` cron block is unchanged and reported `unchanged` hourly, including
  after the reboot (22:17 through 03:17).
- The newest models repo commit is 15e901d9 (2026-12-16, GPT-6.2 Sol descriptions, routing
  catalog only).
- Local Codex: `codex-cli 0.177.3`; the highest `minimal_client_version` is 0.177.0. No upgrade
  needed.
- Advisor: `gpt-6.2-sol` and `claude-opus-5-5` are still the newest of their lines. No switch.

## Reboot impact (2026-12-16 22:13 power cut)

The router started before the host network was ready.
- **Catalog.** The remote catalog refresh failed with `network error` at 22:20:12, 22:20:24 and
  22:21:17, and the router kept the embedded catalog. Codex models were re-registered from the
  remote catalog at 22:34:05.
- **1 x 500 on `/v1/responses` at 22:22:03.** Every attempt on both Codex accounts failed with
  `dial tcp: lookup chatgpt.com on 127.0.0.53:53` (DNS not up). Error capture: `upstream_transport`.
- **4 x 400 on `/v1/responses` from 22:24:04 to 22:28:28.** All were `unknown provider for model
  gpt-6.3-astra` (error capture `invalid_request`), from T3 Code 0.177.3 clients. gpt-6.3-astra is
  missing from the embedded catalog.
- The operator's local 8650cdba targets exactly this (retry a failed refresh after 30 s with
  backoff). It is not deployed; see above.

## Post-deploy comparison (3 of 3, weekly batch 47a587ee0b)

Baseline (`ops-state/upstream-watch/baseline-20261215.json`, 2026-12-14 16:12:53 to
2026-12-15 03:10:29): `/v1/messages` 6492 x 200, 22 x 499; `/v1/responses` 4258 x 200,
128 x 499; 0 x 5xx.

main.log window 2026-12-16 19:19:11 to 2026-12-17 04:03:37:

| Endpoint | 200 | 400 | 499 | 500 |
|---|---|---|---|---|
| `POST /v1/messages` | 1846 | 0 | 2 | 0 |
| `POST /v1/responses` | 1186 | 4 | 2 | 1 |

Gap 2026-12-16 04:02:10 to 19:19:07 (error-capture journal, non-2xx only):
- `/v1/responses`: 3 x 503 (`upstream_transport`, one burst at 07:03:30 to 07:03:42, one client)
  and 7 x 499 (`client_cancel`);
- `/v1/messages`: 1 x 499.

- **The 500 and the four 400s are new classes, and they come from the reboot, not from the batch.**
  - The batch rows are the `uniqueItems` strip (6faa8d20) and the Codex client headers on terminal
    events (e427d6be).
  - Neither touches DNS or catalog loading.
  - The rollback image (c2f0c7ff) has the same startup behaviour, so a rollback would not help. No
    rollback release was prepared.
- The 503 burst is the pre-existing `upstream_transport` class (1 to 3 a day before the deploy).
- Client-visible 5xx: 1 of 3,041 requests in the main.log window (0.03%), plus 3 in the gap. That
  is far below the 2% rollback trigger.
- `scripts/error-capture.py check --since 2026-12-15T03:10:44+01:00`: 0 client-visible
  account/session errors (exit 0).

Verdict: no batch regression over the three comparisons. The post-deploy watch for 47a587ee0b
is complete.

## Watch items

Triggers checked in main.log (~8.7 h):
- 0 hits each: `invalid_grant`, `refresh_token_reused`, `Refresh token expired`, `uniqueItems`,
  `subscription_sharing_usage_limit_exceeded`, `server_is_overloaded`, `insufficient_quota`,
  `credit_balance_exhausted`, `tos_violation`, `panic`, `non-whitespace`, `i/o timeout`,
  `account_policy_unavailable`, `unsafe_affinity_unavailable`, `account_policy_owner`,
  `bio_policy`, `content_policy_violation`, `budget_tokens`, `advisor_tool_result`,
  `configuration_update`.
- 2 `connection reset`: Claude pre-response resets at 03:30:45 (26 to 27 ms, two accounts) were
  absorbed by failover, and the client got 200 in 723 ms. The previous Claude request was 13 s
  earlier, so this is not the idle-stall pattern of 2c5b01f4. Not triggered.

New watch items:
- **fa312c2b.** Trigger: T3 Code on Linux (no `codex` in the UA) gets Codex tool-call argument
  errors on integer fields. Action: propose only. The port touches protected files and needs a
  config entry. A smaller fork-local alternative: let the tool-schema check also accept
  `X-Codex-*` headers.
- **Boot-time catalog fetch failure** (no upstream change; operator's local 8650cdba). Trigger:
  `unknown provider for model` 400s or DNS 500s after a router start before the network is up.
  Action: operator; 8650cdba's prepares failed three times on 2026-12-16.

## Weekly batch

Unchanged:
- 1 Queued row (local 946fdf96 + 3 review fixes);
- 7 Needs operator rows (d059100f approved by the owner via Inbox).

Next batch: Sunday 2026-12-20, 04:00. Its 2 candidate rows (the queued row plus approved d059100f,
both added 2026-12-13) are below the 3-row minimum, and neither will have waited 2 weeks by then.
So the batch gets its own cutover only if more rows arrive by Sunday, or it rides along with a class
A/B/M release or advisor switch that ships that night.
