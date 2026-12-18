# Upstream watch 2026-12-18 (Friday)

- Served: 8650cdbab91c1d88c358cf8a0153af543a9324f8 (image df30cd1c3b28,
  `cli-proxyapi-fork:catalog-retry-8650cdba`), container started 2026-12-17 10:05:30 local.
  `/healthz` 200. No `cliproxy-idle-*` unit active, no release waiting.
- **Operator deploy since the last run.** Release `5942e59971` (interrupt, retire-idle-clients,
  operator-run) shipped the operator's local 8650cdba ("fix(registry): retry failed model
  catalog refresh with backoff") on 2026-12-17 at 10:05.
  - `status.json`: phase `deployed`, final, host-verified (running, commit 8650cdba, refills on,
    history healthy).
  - `transaction.json`: interruption 15.655 s, 1 request and 7 connections cut, 14,715 owners
    preserved.
  - `live-verification.json` passed on 3 interfaces (encrypted continuation same owner, complete
    and standard SSE, two WebSocket turns, retained history prefixes). `codex-verdict.json` passed.
  - Rollback: image e0055bff18d7 (fe5b4500).
  - An earlier prepare that morning, `fba0e8d0d6` (09:55), left no `release.json` and was not
    launched.
- `feat/usage-split-scheduler` carries two unserved runner commits after 8650cdba
  (b20fcd16a, 7f34a68e9: interrupt fixture-cycle rehearsal). This run did not touch them.
- `approved_to_ride` and `pending_unapproved` are both empty.
- Upstream: b2b8f863..4bcc50d0 (upstream/main) = 16 commits (15 non-merge; tags v8.1.30,
  v8.1.31). Advisories: only the two 2026-10-27 GHSAs (already handled), none new.
- Not Sunday (`TZ=Europe/Berlin date +%u` = 5). The post-deploy comparison for the weekly
  batch 47a587ee0b finished on 2026-12-17 (3 of 3).

## Disk (blocker)

- Start: **1.0 GB free (`critical`)**. `clean --aggressive` ran at once: 1.0 -> 9.0 GB, still
  `critical`.
  - It removed the three failed 2026-12-16 operator prepare fixtures (3d8d68e295, 4b0facec87,
    f227493d17; ~5.9 GB), the old image `reset-exhausted-32011c47`, Docker build cache, dangling
    images, the npm and apt caches, and trimmed the journal to 500 MB. Nothing was skipped.
  - Output: `ops-state/upstream-watch/cleanup-20261218-aggressive.json`.
- Because the disk stayed under the 10 GB floor, this run would not have built, prepared or
  deployed anything. Nothing needed it.
- End-of-run `clean`: 9.0 -> 9.0 GB (`critical`). Output:
  `ops-state/upstream-watch/cleanup-20261218.json`.
- Still kept because they are younger than 24 h: the fixtures of the deployed release 5942e59971
  (1.9 GB) and of the failed prepare fba0e8d0d6 (1.9 GB). `disk_cleanup.py` can remove them after
  about 10:05 today (~12.8 GB then).
- Largest directories:
  - `/DATA/AppData/CLIProxyAPI` 19 GB: `ops-state/idle-deploy` 5.7 GB (the two fixtures above),
    `.worktrees` 4.1 GB, `.tmp` 3.9 GB (`opencode-go-free-20261217` 0.9 GB), `account-policy-state`
    1.9 GB, `logs` 1.0 GB, `.tools` 0.9 GB.
  - Outside the project: `/DATA/AppData/cliproxy-text-archive` 12 GB (`data/archive.redb` 10.5 GB,
    written up to 04:06), `/home/levi` 29 GB, `/var/lib` 16 GB (containerd 8.2 GB, systemd
    4.0 GB), `/usr` 12 GB.
  - Root filesystem: 117 GB, 102 GB used.

## Commits

`batch_check.py range` output: `ops-state/upstream-watch/batch-check-20261218.json`.

Evidence sources:
- `logs/main.log` 2026-12-17 22:06 to 2026-12-18 04:07 (~6 h);
- the 200 newest `/v1/messages` request logs (last 2 h);
- the fork tree at 8650cdba.

| Commit | Lane | Decision | Reason |
|---|---|---|---|
| 436ef3de | operator | skip | Dependency churn (moego bump; the fork uses gjson). `go.mod`/`go.sum` |
| f88753fe | skip | skip | README only |
| 4942b80d | operator | skip | Scheduler perf: defer the expired-token scan until the earliest expiry. Protected `sdk/cliproxy/auth/scheduler.go`, and it changes when expired tokens are demoted. Production has 8 auth files, so the per-pick scan is negligible; container CPU is bursty with traffic (1 to 39 %), not sustained. No measurable benefit |
| 97b97f22 | operator (3165 lines) | skip | Plugin native session-binding restore after restart. Builds on 21ecb715 (skipped 2026-12-17); protected selector, conductor and session_cache, routing-adjacent. No production plugin uses session bindings |
| f683195e | queue | skip | Meta provider (unused) |
| 68f280da | queue | skip | Meta provider (unused), follow-up of f683195e |
| 19161ca5 | queue | skip | Video auth bindings via Home KV. Home is unused and the fork has no video endpoint |
| b2e05a91 | operator | skip | Opt-in `status-code` for the all-credentials-cooling response (default stays 429). Protected config, watcher diff and conductor; routing-adjacent. 0 x 429 in the main.log window, so no need |
| 6cbfa06e | queue | skip | Treats Cloudflare 403 "error code: 1010" as a request fault, which stops credential fallback and cooldown for it. That is routing-adjacent (Needs operator at most). 0 occurrences in main.log, ojson-based. Watch item added |
| c59cd6c1 | operator | skip | Treats 405 as a request fault (protected `credential_rules.go`, cooldown classification). 0 x 405 in main.log. Watch item added with 6cbfa06e |
| 5032d8e7 | operator (7471 lines) | skip | Plugin binary native ABI v2. The fork has no `sdk/pluginabi`, and the OpenCode Go plugin does not need it |
| e1a259ee | queue | skip | `internal/codexvideo`, which the fork does not have |
| 1fb379b7 | operator | skip | Claude Code fingerprint baseline 2.1.321 -> 2.1.351, entrypoint preservation, `x-claude-1p-request-class` for 2.1.345+. Touches `config.example.yaml` (comment). It builds on the unported entrypoint chain (63eb891f, d30609e1, 542a525f, 59304330: `ClaudeUserAgentWithEntrypoint`, `profileUserAgent`) and the ojson-heavy cloaking rewrite the fork skipped (watch item 704d76b3). Clients are now Claude Code 2.1.351 (174 of 200 recent request logs), 2.1.348 (22) and 2.1.321 (4), and all `/v1/messages` requests in the window returned 200 or 499. Added to the 704d76b3 watch item |
| 1d06808f | skip | skip | CI only |
| 4bcc50d0 | queue | skip | Windows native ABI v2 bridge; the fork has neither |

Nothing was taken as class A, B or M. No rows were added to the weekly batch (Queued or Needs
operator).

## Production log check (main.log 2026-12-17 22:06 to 2026-12-18 04:07)

| Endpoint | 200 | 409 | 499 | 503 |
|---|---|---|---|---|
| `POST /v1/messages` | 4458 | 0 | 4 | 0 |
| `POST /v1/messages/count_tokens` | 100 | 0 | 0 | 0 |
| `POST /v1/responses` | 1740 | 33 | 48 | 1 |

- The 33 x 409 are the fork's conversation-ownership guard (`unsafe_affinity_unavailable`, encrypted
  continuation) for one Codex session (`session_hash` e8595376...), 23:41 to 00:03. That is
  fork routing behaviour, not an upstream defect.
- The 503 at 01:25:55 is an upstream edge reset ("disconnect/reset before headers", codex-7a5a,
  gpt-6.1-sol), the known `upstream_transport` class.
- 274 x 404 `HEAD /api/hello` and `/claude-code/api/hello` are the known Claude Code connectivity
  probe (watch item).

## Models

- Routable: 17 `gpt-*` (Bearer `GET /v1/models`) and 18 real Claude IDs (Claude-format listing),
  identical to `known_models`. No new model, so no test requests.
- Codex picker catalog: the official `codex_client_models.json` last changed in router-for-me/models
  b30df53b (2026-12-12 04:38Z). The compat file (written 2026-12-12 06:17 local) has 15 entries and
  covers every routable non-image `gpt-*`. The `cliproxy-catalog-compat` cron block is unchanged and
  reported `unchanged` hourly (last 03:17).
- Local Codex: `codex-cli 0.177.3`; the highest `minimal_client_version` is 0.177.0. No upgrade.
- Advisor: `gpt-6.2-sol` and `claude-opus-5-5` are still the newest of their lines. No switch.

## Outcome

Nothing deployed and no release prepared. The disk blocker is reported to the operator.
