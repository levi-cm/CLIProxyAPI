# Upstream watch 2026-12-15 (Tuesday)

- Served: fe5b4500a78d3721cf8ef79b80ad9287c67434b1 (image e0055bff18d7,
  `cli-proxyapi-fork:weekly-fe5b4500`), container up since 2026-12-15 03:10:52 local
  (weekly-batch interrupt release `47a587ee0b`; `status.json` phase `deployed`, final,
  host-verified: running, commit fe5b4500, refills on, history healthy). `/healthz` 200.
  No `cliproxy-idle-*` unit active, no release waiting.
- `approved_to_ride` and `pending_unapproved` are both empty.
- Upstream: 4481f790..466d4c96 (upstream/main) = 11 commits (9 non-merge; tags v8.1.26,
  v8.1.27). Advisories: only the two 2026-10-27 GHSAs (already handled), none new.
- Not Sunday (`TZ=Europe/Berlin date +%u` = 2). Post-deploy comparison 1 of 3 for the
  weekly batch (see below).

## Disk

- Start: 18.5 GB free (`warn`), so `clean` ran at once: 18.5 -> 18.5 GB (`warn`). Only Docker
  build cache, dangling images and apt; nothing else was eligible. Output:
  `ops-state/upstream-watch/cleanup-20261215-warn.json`.
- The remaining space is held by the two fixtures from the night's prepares (88ebc11028 failed at
  01:11, 47a587ee0b deployed at 03:10) and the images built last night. All are under 24 h old, so
  `disk_cleanup` keeps them. Nothing was built, prepared or deployed in this run.
- End-of-run `clean`: 18.5 -> 18.5 GB (`warn`); again only build cache, dangling images and apt.
  Output: `ops-state/upstream-watch/cleanup-20261215.json`. The next run should regain the
  fixture space once those fixtures are 24 h old (after about 01:11 and 03:08 on 2026-12-16).

## Commits

`batch_check.py commits` output: `ops-state/upstream-watch/batch-check-20261215.json`.

Evidence sources: `logs/main.log` 2026-12-14 16:12 to 2026-12-15 04:02 (~11.8 h); request logs
2026-12-15 03:03 to 04:02 (412 `/v1/responses`).

| Upstream | Lane (batch_check) | Decision | Reason |
|---|---|---|---|
| 26179c49 (+merge d0d2b081) | operator | skip | Relaxes the remote-management-key plaintext checks on config save and upload. The fork has neither `internal/config/config_upload.go` nor `ValidateV8ConfigArchives`, so the rejection it fixes cannot happen here. Protected `internal/config` |
| f087ce0c | queue | skip | Devin content-policy 403 mapped to `unauthorized_client` (unused provider). The shared handler hunks only fire on Devin error text |
| 29d894c6 | skip | skip | Test only |
| 47db84b6 | operator | skip | Aggregated blocking reasons in the 503 `auth_unavailable` message. Diagnostic text only, protected `sdk/cliproxy/auth`, and it builds on the unported shared-credential refactor (`UsesPublishedCredentialModels`, `effectiveAuthForceUntil`, `credentialRetryAfter` and others do not exist in the fork). The fork's selection errors go through account policy. 0 x 5xx on `/v1/messages` and `/v1/responses` in 11.8 h |
| 1d54b2d5 | queue | skip | `supports_openai_grammar_tools` on `/v1/models?client_version=pi`, plus grammar descriptions kept on bridged (cross-format) tools. 0 `client_version=pi` listings in main.log (only Codex 0.174.0 to 0.177.4 and plain `/v1/models`); 0 claude-* requests in 412 `/v1/responses` request logs; 0 Chat Completions requests. No production path |
| 5a7c4a43 | operator | skip | Codex refresh journal (execute-only ancestor dirs). The fork does not carry the refresh journal (`internal/auth/codex/refresh_journal_*` missing; upstream 68cd7572 was left out as not rollback-safe) |
| ce9abb59 | queue | skip | Chat Completions -> Claude mid-session system messages kept in place. 0 `/v1/chat/completions` requests in main.log. It also builds on the unported in-place system-item work (`pinResponsesSystemItemPlacement`, `WithTopLevelSystemItems`, `insertClaudeMidConversationSystemBlocksDoc` are missing in the fork) |
| 99df9c6d | skip | skip | Antigravity bare Gemini IDs (unused provider), protected `sdk/auth` |
| 4c365e1b (+merge 466d4c96) | operator | skip | SDK refactor (shared credential and probe helpers), protected `sdk/cliproxy/auth`, `internal/config`, `internal/watcher`; no benefit |

Nothing was taken as class A, B or M. No weekly-batch rows were added.

## Models

- Routable: 17 `gpt-*` (Bearer `GET /v1/models`) and 18 real Claude IDs (Claude-format listing),
  identical to `known_models`. No new model, so no test requests.
- Codex picker catalog: the official `codex_client_models.json` last changed in router-for-me/models
  b30df53b (2026-12-12 04:38Z). The compat file `static/catalogs/codex-client-compat.json` was
  written 2026-12-12 06:17 local, has 15 entries and covers every routable non-image `gpt-*`.
  The `cliproxy-catalog-compat` cron block is unchanged and reports `unchanged` hourly (last
  03:17 local).
- Local Codex: `codex-cli 0.177.3`; the highest `minimal_client_version` is 0.177.0
  (gpt-6.3-astra). No upgrade needed.
- Advisor: `gpt-6.2-sol` and `claude-opus-5-5` are still the newest of their lines. No switch.

## Post-deploy comparison (1 of 3, weekly batch 47a587ee0b)

Baseline (`ops-state/upstream-watch/baseline-20261215.json`, 2026-12-14 16:12:53 to
2026-12-15 03:10:29): `/v1/messages` 6492 x 200, 22 x 499; `/v1/responses` 4258 x 200,
128 x 499; 0 x 5xx.

Since the cutover (03:10:44 to 04:02:25, ~52 min): `/v1/messages` 285 x 200;
`/v1/responses` 335 x 200; 0 x 4xx, 0 x 5xx. Nothing worse. No rollback release prepared.

Other non-2xx since the cutover: 24 `HEAD /claude-code/api/hello` 404 and 1 `HEAD /api/hello` 404
(known Claude Code probe), 1 `HEAD /v8/management/config` 404, and 1
`GET /v8/management/plugins/opencode-go-cliproxyapi/quota` 502 (03:15:55). The same plugin-quota
502 also appeared before the cutover (01:20:37), so it is not new.

## Watch items

Triggers checked in main.log (11.8 h): 0 `invalid_grant`, 0 `refresh_token_reused`,
0 `Refresh token expired`, 0 `uniqueItems`, 0 `subscription_sharing_usage_limit_exceeded`,
0 `server_is_overloaded`, 0 `insufficient_quota`, 0 `tos_violation`, 0 `panic`,
0 `non-whitespace`, 0 `i/o timeout`, 0 `account_policy_unavailable`,
0 `unsafe_affinity_unavailable`, 0 `account_policy_owner`. No watch item triggered.

## Gates and reviews

None: nothing was ported or deployed.
