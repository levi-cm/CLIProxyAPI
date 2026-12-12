# Upstream watch 2026-12-12 (Saturday)

- Served: 32011c47794d0d10c0977ee9b07a9bbc3dfc9ed8 (image 2e889450a1a1,
  `cli-proxyapi-fork:reset-exhausted-32011c47`), container up since 2026-12-11 09:23 local.
  Operator interrupt release `e3d339e02a`: `status.json` phase `deployed`, final, host-verified
  (running, commit 32011c47, refills on, history healthy), interruption 16.838 s, rollback image
  faa19bdb166e (b0e59b7b). Not a watch-run deploy; recorded in `state.json` `deploys`.
  `/healthz` 200. No `cliproxy-idle-*` unit active, no release waiting.
- Production branch `feat/usage-split-scheduler` carries operator commits past the served commit
  (49bbc724 docs, e470f7f6, 2b8e7d5e, 7cc57305, c2f0c7ff, 4b0946a3). None is in
  `approved_to_ride`; a watch deploy would have to build from a worktree at 32011c47.
- Upstream: 8aaf875c..f5452296 (upstream/main) = 18 commits (15 non-merge; v8.1.21, v8.1.22).
  Advisories: only the two 2026-10-27 GHSAs (already handled), none new.
- Not Sunday (`date +%u` = 6). No post-deploy comparison due (`post_deploy_checks_left` 0).

## Disk

- Start: 20.9 GB free (`ok`), so no early clean.
- Final `clean`: 20.8 -> 25.3 GB (`ok`). Removed image `reset-fix-8917aa64` (42d8636cd693),
  Docker build cache older than 24 h, dangling images, Go build cache (3.2 GB), npm cache
  (0.3 GB), apt cache. Output: `ops-state/upstream-watch/cleanup-20261212.json`.

## Commits

`batch_check.py commits` output: `ops-state/upstream-watch/batch-check-20261212.json`.

| Upstream | Lane (batch_check) | Decision | Reason |
|---|---|---|---|
| d8981c87 | operator | skip | Meta provider transport (unused provider), protected config |
| 3816fc97 | operator | skip | Meta idle-conn default (unused provider), protected config |
| 0037714d | skip | skip | Antigravity only (unused) |
| 0fa60fe5 | operator | skip | Opt-in cloak option (caller system as reminder) for cloaked non-Claude-Code clients; every `/v1/messages` request in the request logs is Claude Code (`claude-cli/2.1.321`-`2.1.345`, 232 of 232), so no beneficiary; protected config and `internal/auth/claude/identity.go` |
| b7a6ad14 | skip | skip | Antigravity version map (unused) |
| fbd0bc92 | operator | skip | Pluginhost schema v13 opt-out of request bodies for response/stream interceptors (952 lines). The benefit needs plugins built for schema v13; the OpenCode Go plugin is not, and the clone-skip saving is unmeasured. No class N benefit with evidence |
| 67303b04 | operator | skip | Gemini Interactions / Google Ultra thought signatures (unused), 1540 lines |
| 89d0772b | skip | skip | Codex -> Gemini usageMetadata translator (unused format) |
| a2f21893 | queue | skip | Claude Responses translator (claude-* models on `/v1/responses`): 0 of 210 `/v1/responses` request logs use a claude-* model; production Responses traffic is gpt-* |
| 4dfba2f5 | operator | skip | Gemini Nano Banana 3 (unused), protected registry |
| 30828f57 | queue | skip | Fixes a regression from 0fa60fe5 (v8.1.21, relocated caller system blocks keep `scope: global`), which the fork does not carry. 0 `cache_control.scope` / "only valid when every preceding block" errors in main.log, 0 `"scope":"global"` in 219 `/v1/messages` request logs, 0 x 400 on `/v1/messages` in main.log |
| 9a48d954 | queue | skip | OpenCode child-session date pins keyed on `x-opencode-session-id`. 0 requests carry that header (the 25 grep hits were agent transcripts quoted in bodies; all have Claude Code User-Agents). The fork's date pin (`helps/claude_diagnostics.go`) predates upstream's `ClaudeDatePinSessionIDForRequest` (901b3aa6 + bbolt store), so a port needs that unqueued chain; session identity is routing-adjacent |
| ffe3be24 | operator | skip | GPT-6.3-Astra embedded catalog data + fetch tool UA; data-only, the remote catalog supplies models at runtime (protected registry) |
| e6a09594 | operator | skip | Removes GPT-6.3-Astra from the embedded models.json again; data-only (protected registry) |
| f5452296 | queue | skip | Reasoning effort in Codex upstream WebSocket usage records; usage metadata only, and production has no Codex upstream WebSocket traffic (0 `websocket` / `codex_websockets` lines, 0 `GET /v1/responses` in main.log); also touches the core `internal/thinking/apply.go` |
| 60fc8b25, 7e21aa1f, 15838b4a | - | skip | merge commits of the rows above |

Nothing taken (no class A, B or M); no weekly batch rows added.

## Models

- `/v1/models` (Bearer) 200: 17 gpt-*; Claude listing 200: 18 real Claude IDs.
- New: `gpt-6.3-astra` (official routing catalog `router-for-me/models` 983ba23c, 2026-12-12
  00:20Z, codex-team/plus/pro). Test request `POST /v1/responses` (effort low, store false,
  "Reply with exactly: ok") at 04:01:33 local: **200**, status `completed`, output "ok", 1.97 s.
  No class M search needed.
- Codex picker catalog: the cron block `cliproxy-catalog-compat` is intact (hourly :17,
  `ops-state/catalog/refresh_catalog.py`); its runs to 03:17 report `unchanged`, 14 entries.
  The official `codex_client_models.json` (last changed 829b3b7f, 2026-11-17) does not list
  gpt-6.3-astra yet, so the compat file is not stale and a refresh cannot add it. Until the
  official file lists it, Codex shows gpt-6.3-astra with fallback-template metadata. Upstream's
  embedded client catalog (ffe3be24) gives it `minimal_client_version` 0.177.0.
- Local Codex (codex-config runtime) is 0.177.1 (state had 0.170.0; upgraded outside the watch),
  which meets 0.177.0. No upgrade.
- Advisor: no switch. gpt-6.3-astra is Astra (never an advisor target); no newer Sol or Opus.

## Traffic (main.log 2026-12-11 21:30 to 2026-12-12 04:02, ~6.5 h only)

- `/v1/messages`: 6892 x 200, 7 x 499, 5 x 429. `/v1/responses`: 6372 x 200, 855 x 503, 3 x 499.
- The 855 x 503 are one burst, 2026-12-11 22:16:51-22:27 (704 in 22:16-22:19), six clients
  retrying fast (3 ms to 1 s). Each is the fork's own conversation-ownership refusal:
  `account_policy_unavailable: no account satisfies account policy` (3420 rejection lines over 856
  traces; 3349 gpt-6.2-sol, 72 gpt-6.1-sol; `continuation="reasoning.encrypted_content"`,
  `binding_lookup="not_attempted"`). In the same window 50 requests were served 200 on
  codex-7a5a. No upstream Codex error precedes the burst (error capture: last codex-7a5a
  overload 21:14 local, next event a 408 at 23:03). This is routing policy, not an upstream bug;
  no upstream commit targets it, so it is not class B. Reported for the operator. The local
  Needs operator row dec94a7f + 94f03609 changes what clients see for this refusal class.

## Other

- `output/verification/idle-deploy/{4f2cba30b0s,c1ab73f499s}/status.json` now read
  `stale_fixture_watchdog_status` (production_affected false); the looping fixture watchdogs were
  stopped by an operator session at 01:10 and 4b0946a3 fixes the runner bug. Nothing to do.
- No gates, reviews or deploys this run.
