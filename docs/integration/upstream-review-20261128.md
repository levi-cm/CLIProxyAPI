# Upstream and model watch, 2026-11-28

Range: `47f18e4d..dbe641f2` (upstream/main), 17 commits (15 non-merge), release
v8.1.8.
Served commit: `82406840` (image ff61fe43ec2e, `cli-proxyapi-fork:claude-reset-82406840`),
container running since 2026-11-21 20:23Z, `/healthz` 200.
Saturday run (`date +%u` = 6), so the weekly batch did not ship.

## Summary

- Disk: 34.8 GB free before cleanup (`ok`), 40.3 GB after (`ok`). The clean pruned
  Docker build cache older than 24 h, dangling images, the Go build cache
  (~1.9 GB), a `.tmp` Go scratch cache (~0.14 GB), the npm content cache
  (~0.6 GB) and the apt cache (`.tmp/upstream-watch/cleanup-20261128.json`). No
  skips.
- Nothing taken and nothing deployed. No class A, B or M change, and no advisor
  switch.
- No deploy was left open by an earlier run (last deploy da5d4a1227, `deployed`).
  No idle-deploy, prepare or watchdog unit is active. The failed
  `cliproxy-prepare-*` units date from 2026-11-21.
- Weekly batch: one **Needs operator** row added (6021aba9). Nothing queued.

## Advisories

No new advisories. GHSA-4w5v-m7vx-jpmh and GHSA-j4xx-x47j-7h54 (2026-10-27) are
covered in the fork (ad8bdd3f, 477605dc).

## Commit triage

Production profile: Claude OAuth, Codex OAuth and the OpenCode Go provider plugin
(no scheduler plugin). `config.yaml` is a single-file bind mount, `auths/` a
directory bind mount, and `stream-bootstrap-buffering` is on.

`batch_check.py commits` lanes, then the judgment for each commit:

- **Unused providers or test-only, skipped (`skip` lane).** 66f3ad17 (Antigravity
  perf), 249ea68d (Gemini SSE errors), 54ed2ba2 (Gemini schema enums), 13e06420
  (Gemini functionResponse turns), 1cf870b4, e3795562, e1e87409 (tests).
- **Protected (`operator` lane), skipped without a row.**
  - dbe641f2: config watcher across atomic renames (`internal/watcher`). It
    cannot help here: `config.yaml` is a single-file bind mount, so an atomic
    rename on the host never reaches the container's inode.
  - 37caab7d: credential_quota release on operator verify. The fork has no
    `VerifyInference` operator-verify feature.
  - 7b4b3503: request cancellation for `scheduler.pick` plugins (481 lines). No
    scheduler plugin is configured.
  - 402d4586, merged as 91619936: empty model header override isolation
    (`internal/registry`). No model override headers are configured.
  - 32c0c459: wait for in-flight auto-refresh saves during shutdown
    (`sdk/cliproxy/auth`). The trigger is a refresh overlapping a cutover. Only 5
    auth-file writes in 24 h and 0 `invalid_grant` today, and the wait could
    lengthen the shutdown inside the outage budget. Watch item.
  - b2e33162: Codex in-stream billing quota failover during bootstrap buffering
    (#8527). It reclassifies `insufficient_quota`/`credit_balance_exhausted` as
    credential-scoped 429s (cooldown behaviour) and edits protected
    `internal/config` and `config.example.yaml`. 0 such errors in `main.log`, and
    the credit reserve keeps a floor. Watch item.
  - 42b13fff: reconcile disabled-era and orphaned Unavailable flags (selector,
    scheduler, lifecycle). The fork never disables accounts, and no stuck
    credential has been seen. Watch item.
  - ee8b3f0c: absent auth file snapshots under the mutation lock (management
    upload/delete races). This is a rare operator-only path with no symptom.
    Watch item.
- **Protected, added under Needs operator.**
  - 6021aba9: atomic auth file writes (temp file, fsync, rename). The served
    `FileTokenStore.Save` rewrites in place with `O_TRUNC`, and Claude
    `SaveTokenToFile` uses `os.Create`. A kill or crash mid-write can leave an empty
    or partial OAuth file. This is a reliability benefit on the credential path
    production uses, but a low-probability one: 5 auth-file writes in 24 h and
    0 empty files. A port must confirm the fork's auth watcher treats the
    rename-over as an update.

## Model check

- Routable Codex IDs (Bearer `/v1/models`) and Claude IDs (Claude-format listing,
  real-ID regex) match `known_models` exactly (34). No new models, so no test
  requests.
- Codex picker catalog: the `cliproxy-catalog-compat` cron runs hourly at :17 and
  last reported `unchanged` at 03:17 (14 models). Every routable `gpt-*` model is
  in the file. `router-for-me/models` main is still d02fed83.
- Local Codex `0.170.0` meets every routable model's minimum. No upgrade.
- No newer Sol or Opus, so no advisor switch.

## Traffic (`main.log`, ~4.2 h from 2026-11-27 23:50)

- `/v1/messages` and `/v1/responses`: 4934 x 200, 1 x 429, 3 x 409, 0 x 5xx,
  0 x 400, 0 x 499.
- 429 at 02:07:18 on `/v1/messages`: Anthropic rate-limit window (reset headers
  parsed), one account, `claude-opus-5-5`.
- 409 x 3 at 03:33:36-38 on `/v1/responses`: the fork's ownership guard
  (`unsafe_affinity_unavailable`, `gpt-6.2-sol`, `reasoning.encrypted_content`
  continuations, one client). No Codex overload this time.
- 0 matches for `server_is_overloaded`, `usage_limit_reached`, `invalid_grant`,
  `connection reset`, `i/o timeout`, `panic`, `non-whitespace` and `uniqueItems`.
  No watch item was triggered.

## Weekly batch outlook

Queued: 6faa8d20 (added 2026-11-27). Tomorrow's Sunday run has fewer than 3 rows
and none older than 2 weeks, so unless another deploy runs it will mark the row
`carried over (too small)`. Needs operator: 4da9f685 and 6021aba9, no decision
yet.

## Gates and review

No port, so no gates and no review this run.
