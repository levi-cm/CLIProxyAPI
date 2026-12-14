# Upstream watch 2026-12-14 (Monday)

- Served: c2f0c7ff8abc3679f8f63220588dec6ffa6c83b2 (image be5a8ac9004d,
  `cli-proxyapi-fork:equal-renewal-c2f0c7ff`), container up since 2026-12-12 23:05 local
  (operator interrupt `8f67859971`, `status.json` phase `deployed`, recorded 2026-12-13).
  `/healthz` 200. No `cliproxy-idle-*` unit active, no release waiting.
- Production branch `feat/usage-split-scheduler` carries commits past the served commit
  (4b0946a3 runner fix and docs commits). None is in `approved_to_ride`; `pending_unapproved`
  is empty.
- Upstream: 60c4f9a7..4481f790 (upstream/main) = 43 commits (39 non-merge; tags v8.1.24,
  v8.1.25). Advisories: only the two 2026-10-27 GHSAs (already handled), none new.
- Not Sunday (`TZ=Europe/Berlin date +%u` = 1). No post-deploy comparison due
  (`post_deploy_checks_left` 0).
- Scheduled: the owner-approved one-shot deploy of batch commit fe5b4500 (Inbox Q-20261213-01)
  runs as its own T3 task at 2026-12-15 01:00 (follow-up 02:45). This run did not touch it.

## Disk

- Start: 17.3 GB free (`warn`), so `clean` ran at once: 17.3 -> 21.8 GB (`ok`). It removed the
  8f67859971 release fixtures (1.8 GB), Docker build cache older than 24 h, dangling images, the
  Go build cache (1.3 GB), `.tmp/review-gocache` (0.5 GB), npm and apt caches. Output:
  `ops-state/upstream-watch/cleanup-20261214-warn.json`.
- The failed 12-13 prepare `d1fd932de3` still holds its 1.7 GB fixture (written 2026-12-13
  04:35; `disk_cleanup` strips failed-release fixtures only after 24 h).
- Final `clean` (04:05): 21.8 -> 21.8 GB (`ok`); only build cache, dangling images and apt.
  Output: `ops-state/upstream-watch/cleanup-20261214.json`. The `weekly-fe5b4500` image (built
  2026-12-13 04:22) and the d1fd932de3 fixture were still under 24 h old, so both remain; the
  next `clean` after 04:22 / 04:35 removes them (neither is pinned by a release manifest). The
  scheduled fe5b4500 deploy task rebuilds the image if it has expired, as approved.

## Commits

`batch_check.py commits` output: `ops-state/upstream-watch/batch-check-20261214.json`.

Evidence sources: `logs/main.log` 2026-12-13 12:50 to 2026-12-14 04:03 (~15.2 h); request logs
2026-12-14 00:09 to 04:02 (824 `/v1/responses`, 636 `/v1/messages`). Grep hits were checked
against the right log section, because agent transcripts quoted in request bodies mention these
keywords.

| Upstream | Lane (batch_check) | Decision | Reason |
|---|---|---|---|
| b1230f96 | queue | skip | Meta provider usage after WebSocket close (unused provider) |
| 762ad7c3 | operator | skip | Embedded gpt-5.5 client catalog data + `cmd/fetch_codex_models`; data-only, the official catalog and the compat file supply the picker (protected registry) |
| 19e651fa | queue | skip | Chat Completions -> Codex `video_url` rejection: 0 `/v1/chat/completions` requests in main.log, 0 real `"type":"video_url"` parts in request logs |
| 3401d71e | queue | skip | Codex `input_audio` -> `audio_url` normalization: 0 real `"type":"input_audio"` parts in 1460 request logs (the 9 keyword hits are quoted text) |
| 78cea79d | skip | skip | Antigravity version map (unused) |
| 7936d66d | operator | skip | Antigravity 403 continue rules (unused provider), protected `sdk/cliproxy/auth` |
| 51c650ab | skip | skip | Test only |
| 8c472879 | queue | skip | Muse image_generation injection (unused provider) |
| 4f105a70 | operator | skip | Responses `additional_tools` as inline `tool_addition` blocks for cloaked Claude models on `/v1/responses` (1194 lines). 0 of 824 `/v1/responses` request logs use a claude-* model; the 553 logs with `additional_tools` all go to gpt-* (Codex) and are not affected |
| 599adaa5 | operator | skip | Refactor (shared credential groups/execution options), protected config, no benefit |
| 5fb04c4c | operator | skip | Refactor (shared scheduler, retry, session binding), protected `sdk/cliproxy/auth`, no benefit; would replace the fork's routing code |
| 2c267f3e | operator | skip | Refactor (shared credential lookup, alias resolution), protected, 1074 lines, no benefit |
| c3c60b9d | operator | skip | Refactor (shared failure classification, cooldown decisions), protected, 1943 lines, no benefit |
| d48653e1 | operator | skip | Home credential outcome forwarding (Home unused), protected |
| a3055755 | operator | skip | Quota-reset preservation in credential feedback merging. Builds on the shared-credential refactor series (`credential_feedback.go`, `credential_rules.go`, `credential_snapshot.go` do not exist in the fork); the fork's cooldowns run through account policy. 0 x 429 on `/v1/messages` and `/v1/responses` in 15.2 h. Not portable without the refactors |
| 283de4e6 | operator | skip | Restored cooldowns vs. published model routes; same dependency on the unported refactor series (`credential_model_keys.go` missing), routing core, 1379 changed lines |
| bfb0697f | operator | skip | Refactor (shared refresh scheduling), protected, no benefit |
| 38397e40 | operator | skip | Codex refresh acknowledged after the authoritative save; touches protected `internal/auth/codex`, `internal/store` (git/object/Postgres stores) and `sdk/cliproxy/auth`. No trigger: 0 `invalid_grant`, 0 `refresh_token_reused`, 0 failed saves in main.log. Watch item added |
| 51ed5602 | operator | skip | Refactor (Codex outer/SIWC grant rotation), protected, no benefit |
| 6544ed86 | operator | skip | Antigravity / Google Ultra token exchange refactor (unused) |
| 5446ef0d | operator | skip | SDK exposure of built-in provider refresh (refactor/feature, 1245 lines), protected, no benefit |
| 4fe40706 | operator | skip | Refactor (provider login completion), protected, no benefit |
| e9a10936 | operator | skip | Refactor (OAuth file metadata, routing defaults), protected watcher/auth, no benefit |
| 4c9f73cd | queue | skip | Codex client catalog `input_modalities` from models.json (audio for declaring models). No beneficiary: Codex/pi clients send no audio (0 real `input_audio` parts), and the picker is served from the compat file |
| 677f175a | operator | skip | Stricter credential model-alias validation: changes credential semantics, protected watcher/auth |
| 9a737bfa | queue | skip | Refactor (Codex HTTP request cleanup), no benefit on its own |
| 39c5cfce | operator | skip | Opt-in Codex HTTP-to-WebSocket transport conversion; touches protected config and `sdk/cliproxy/auth/classification.go`. No concrete benefit: Codex upstream works over HTTP (6598 x 200, 0 x 5xx on `/v1/responses`) |
| 9316c9a2 | skip | skip | Test only |
| ad0d73a2 | queue | skip | Codex WebSocket cancellation/session context; 0 upstream `WEBSOCKET` in 824 `/v1/responses` request logs and 0 `GET /v1/responses` in main.log; the HTTP-to-WS half needs 39c5cfce |
| af42293c | queue | skip | README assets only |
| 0b7bcbd2 | operator | skip | SDK credential validation/routing/OAuth refactor, 2424 lines, protected, no benefit |
| 2966ab11 | queue | skip | Changes the compose default timezone to Asia/Shanghai: a default change on the production compose file, no benefit |
| cc6a59b3 | operator | skip | Nested prefixes on single plugin credentials during PATCH; builds on `sdk/auth/credential_patch.go` (not in the fork); 0 PATCH requests in main.log |
| f01bcc8f | operator | skip | xAI browser token exchange (unused) |
| b3849b33 | queue | skip | SIWC callback forwarding (unused) |
| 22b2f790 | skip | skip | Devin catalog data (unused) |
| 176af06a | skip | skip | Docs only |
| 57bf1812 | operator | skip | Opt-in gzip of Claude upstream request bodies (default off, protected config). No concrete benefit: Claude Code clients send uncompressed bodies (0 of 636 `/v1/messages` request logs have a request-side `Content-Encoding`), so turning it on would make OAuth traffic differ from real Claude Code; upload size is not a measured problem. Watch item added |
| 4481f790 | operator | skip | `auth_kind` preservation across file-backed loaders (1071 lines), follow-up to the SDK refactor series, protected, no benefit |
| e465cf4f, 0fd262fb, 07e4a28a, 6460c126 | - | skip | Merge commits of the rows above |

Nothing taken (no class A, B or M). No weekly batch rows added (Queued or Needs operator).

## Models

- `/v1/models` (Bearer) 200: 17 gpt-*; Claude listing 200: 18 real Claude IDs. No new model,
  none gone. No test request needed, no class M search.
- Codex picker catalog: cron block `cliproxy-catalog-compat` intact (hourly :17,
  `ops-state/catalog/refresh_catalog.py`); runs to 03:17 report `unchanged`, 15 entries. The
  compat file (2026-12-12 06:17 local) is newer than the official `codex_client_models.json`
  (b30df53b, 2026-12-12 04:38Z) and lists every routable non-image gpt-* model. The newest
  models-repo commit (e8a41dbf, 2026-12-13) is Devin-only.
- Local Codex (codex-config runtime) 0.177.3; the highest official `minimal_client_version` is
  0.177.0 (gpt-6.3-astra). No upgrade.
- Advisor: no switch (no newer Sol or Opus).

## Traffic (main.log 2026-12-13 12:50 to 2026-12-14 04:03, ~15.2 h)

- `/v1/messages`: 7581 x 200, 15 x 499, 1 x 400. `/v1/responses`: 6598 x 200, 85 x 499.
- 0 x 5xx and 0 x 429 on either endpoint. No class B candidate.

## Watch items added

- 38397e40: Codex `invalid_grant` / `refresh_token_reused` after a failed or interrupted auth
  file save. Propose only (protected `internal/auth/codex`, `internal/store`,
  `sdk/cliproxy/auth`).
- 57bf1812: slow Claude uploads on large bodies (long time to first byte correlating with body
  size). Opt-in, protected config; also check whether Claude Code itself starts compressing
  request bodies.
