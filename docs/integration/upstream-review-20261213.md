# Upstream watch 2026-12-13 (Sunday, weekly batch run)

- Served: c2f0c7ff8abc3679f8f63220588dec6ffa6c83b2 (image be5a8ac9004d,
  `cli-proxyapi-fork:equal-renewal-c2f0c7ff`), container up since 2026-12-12 23:05 local.
  Operator release `8f67859971` (not a watch deploy): `status.json` phase `deployed`, final,
  host-verified (running, commit c2f0c7ff, refills on, history healthy), interruption 13.899 s,
  config staged, rollback image 2e889450a1a1 (32011c47). Recorded in `state.json` `deploys`.
  The served-commit header grep returned nothing this time; the commit comes from the image
  label and `status.json`. `/healthz` 200. No `cliproxy-idle-*` unit active, no release waiting.
- Production branch `feat/usage-split-scheduler` = c2f0c7ff + 4b0946a3 (idle-deploy fixture
  teardown fix) + docs c66a00b4, cd080b10. The batch is built from a worktree at c2f0c7ff.
- Upstream: f5452296..60c4f9a7 (upstream/main) = 4 commits (3 non-merge; v8.1.23).
  Advisories: only the two 2026-10-27 GHSAs (already handled), none new.
- Sunday (`TZ=Europe/Berlin date +%u` = 7): weekly batch runs. No post-deploy comparison due
  (`post_deploy_checks_left` 0).

## Disk

- Start: 10.9 GB free (`low`) -> `clean --aggressive` -> 14.4 GB (`low`, above the 10 GB floor,
  so build and prepare are allowed). Removed: fixtures of release e3d339e02a, image
  `manual-reset-776e6036` (6b313c14a37d), Docker build cache > 24 h, dangling images, Go build
  cache (2.4 GB), Go module cache (0.5 GB), npm cache (0.3 GB), apt cache, journal to 500 MB.
  Output: `ops-state/upstream-watch/cleanup-20261213-aggressive.json`.
- Final `clean`: see the end of this record.

## Commits

`batch_check.py commits` output: `ops-state/upstream-watch/batch-check-20261213.json`.

| Upstream | Lane (batch_check) | Decision | Reason |
|---|---|---|---|
| 4cadbf1e | operator | skip | Vertex per-model context length overrides: unused provider; protected config |
| d059100f | operator | Needs operator row | Codex persistent and ultra modes (#9023). Protected `internal/registry` (new `ThinkingSupport.Modes`). The official catalogs (router-for-me/models b30df53b, 2026-12-12 04:38Z) declare `modes: [ultra, persistent]` for gpt-6.3-astra and the compat picker file lists a `persistent` level with a 24 h `persistent_turn_budget`; the served fork drops `persistent` (not in `codexClientAllowedReasoningLevels`) and ignores `modes`, so Codex 0.177+ cannot pick Persistent through the proxy. gpt-6.3-astra carries 199 of 293 `/v1/responses` request logs. Nothing fails today (0 `disabled` efforts; `levels` in the remote catalog unchanged, so `ultra` handling is unaffected). Class N client-compatibility feature, operator lane |
| 84bb6733 | - | (with d059100f) | merge commit of #9023 |
| 60c4f9a7 | operator | skip | Vertex streamed function-call arguments: unused provider; protected config/watcher |

No class A, B or M.

## Models

- `/v1/models` (Bearer) 200: 17 gpt-*; Claude listing 200: 18 real Claude IDs. No new model
  (all in `known_models`), none gone. No test request needed.
- Codex picker catalog: the official `codex_client_models.json` changed at router-for-me/models
  b30df53b (2026-12-12 04:38Z, "new modes and native capabilities"); the compat file was
  republished 2026-12-12 06:17 local (15 entries, now including gpt-6.3-astra with official
  metadata) and every hourly run since reports `unchanged`. The cron block
  `cliproxy-catalog-compat` is intact. Production restarted at 23:05, so the router serves it.
  No repair needed.
- b30df53b also adds `modes` to the routing catalog without changing `levels`; the served fork
  ignores the unknown field (routing unaffected, gpt-6.3-astra routable), and its picker drops
  the new `persistent` level. See the d059100f row.
- Local Codex (codex-config runtime) is 0.177.3 (state had 0.177.1; upgraded outside the
  watch); the highest `minimal_client_version` among routable models is 0.177.0. No upgrade.
- Advisor: no switch (no newer Sol than gpt-6.2-sol, no newer Opus than claude-opus-5-5).

## Weekly batch (Sunday)

Selection (oldest first, cap 12): Queued 6faa8d20 (added 2026-11-27, 16 days), e427d6be,
local 946fdf96. Needs operator rows with Decision `approve`: only local dec94a7f + 94f03609,
whose `approve` was written by an agent on the operator's chat request (the row says so), not
by the operator, so it was not taken. `batch_check.py commits` again: none in the fork, all lane
`queue`, 0 protected.

Port onto served c2f0c7ff in `.worktrees/weekly-20261213`:
- 6faa8d20 conflicted: upstream changed ojson code in `internal/client/codex/tool-schema`, which
  the fork does not have; the fork's sanitizer lives in
  `internal/runtime/executor/helps/codex_tool_schema.go` (gjson + encoding/json). The fix
  (fast-path guard + delete schema-level `uniqueItems`) was applied there, the tool-schema hunks
  and tests dropped, test assertions translated from ojson to gjson -> a60a1ccb4.
- e427d6be applied cleanly -> fe5b4500a.
- local 946fdf96 applied cleanly -> 3fe56cb80.
- `batch_check.py diff c2f0c7ff 3fe56cb8`: 4 runtime files, protected none, 61 non-test lines.

Review round 1 (3 rows, 3fe56cb8; brief `output/upstream-watch/review-20261213/brief.md`):
- GPT-6.2 Sol (Codex, high): rows 1, 2 APPROVE; row 3 REJECT. A same-name upload of a single
  file-backed plugin credential registered under a plugin-defined ID removes that ID, rebuilds
  without the plugin parser and registers the filename-based ID; on a byte-identical re-upload
  the watcher skips the unchanged file, so management returns success while the original routing
  identity stays absent. Also: an upload still raw-overwrites, so user settings missing from the
  uploaded file are lost (OAuth re-login merges them).
- Opus 5.5 (high): APPROVE all three.
- DeepSeek V4.1 Flash (Pi provider; the OpenCode provider is not installed): APPROVE all three.
- Decision: row 3 dropped (any rejection blocks). The round-1 gate run was stopped.

Round 2 (2 rows, branch `weekly/batch-20261213-r2`, fe5b4500; brief `brief-r2.md`):
- `batch_check.py diff c2f0c7ff fe5b4500`: runtime files `internal/runtime/executor/helps/codex_tool_schema.go`,
  `sdk/api/handlers/openai/openai_responses_handlers.go`; protected none; 23 non-test lines.
- Gates on fe5b4500 (`output/upstream-watch/gates-20261213-r2`): gofmt 0, git diff --check 0,
  go test ./... 0 (113 ok, 30 without tests, 542 s), race accountpolicybindings/client 0 (57 s),
  race policy/api/management/sdk suites 0 (350 s), node UI 0, node codex-auth-headers 0,
  python companion 0, server build 0.
- Reviews: GPT-6.2 Sol APPROVE, Opus 5.5 APPROVE, DeepSeek V4.1 Flash APPROVE (GPT and Opus
  conditional on gates, which then all passed). Known limitations listed by the reviewers:
  row 1 loses array-uniqueness validation (intended) and re-encodes changed `parameters` with
  sorted keys (deterministic, as for the existing pattern/bound fixes); row 2 treats any client
  that sends a non-empty `X-Codex-Window-Id` or `X-Codex-Turn-Metadata` as Codex, so it also
  receives `codex.*` events and `response.metadata` (no current non-Codex client sends them;
  pi 1.10.0 and Claude Code do not).
- Image `cli-proxyapi-fork:weekly-fe5b4500` (691c2deef7aa) built.

Baseline (`ops-state/upstream-watch/baseline-20261213.json`, main.log 2026-12-12 12:24 to
2026-12-13 04:34, 16.2 h only): `/v1/messages` 9082 x 200, 22 x 499, 9 x 429, 1 x 400;
`/v1/responses` 5851 x 200, 331 x 499, 2 x 503 (13:02). Client 5xx 0.013 %.

Deploy: not shipped.
- Idle prepare (budget 40, retire-idle-clients) release dir d1fd932de3: failed
  `isolated startup exceeded budget` (candidate start on copied state above the fixed 16 s idle
  limit; traceback in `ops-state/idle-deploy/private-error.log`). No leftover containers or
  runner units.
- The failed prepare's fixture (1.7 GB) is kept 24 h by `disk_cleanup.py` (fixtures are only
  strippable after a day), leaving 9.5 GB free (`critical`); `clean` freed nothing more, and
  `--aggressive` only reaches ~10.0 GB. A second idle prepare (required before the interrupting
  cutover) would drop under the floor, so no further prepare ran.
- Budget 70 would also likely fail: `validate_interrupt_timing` needs
  candidate x 1.25 + 8.5 s < 35 s, i.e. a candidate start under ~21.2 s; the last two operator
  releases measured 24.0 s (8f67859971) and 33.3 s (e3d339e02a) at budget 90, and the operator's
  own budget-70 prepares (4fc467e3, 5281228c, last-call 67efa700 i70/i70r2) failed.
- Rows 6faa8d20 and e427d6be: `carried over (deploy prepare)`; local 946fdf96: History
  `dropped (review)`.

## Other

- Claude Code (Bun/1.4.6) probes `HEAD /api/hello` and `/claude-code/api/hello` about every
  5 min since 02:45 (148 error logs, 404). Neither upstream nor the fork has the route; no `/v1`
  impact. Added as a watch item.
- Docker volume `trashsort-target` (another project, 0 links) holds 12.2 GB; `disk_cleanup.py`
  never touches other projects. Reported to the operator.

## Disk (end)

- Mid-run: the Docker builds (2.8 GB build cache under 24 h) and the Go test caches took free
  space from 14.4 to 9.7 GB; a `clean` after the gates freed the Go build cache (1.9 GB) and
  scratch (0.3 GB) -> 11.1 GB; the failed prepare then left 9.5 GB.
- Final `clean --aggressive` (`ops-state/upstream-watch/cleanup-20261213.json`): 9.4 -> 10.0 GB,
  verdict `critical`. Largest project dirs: `.worktrees` 4.0 GB, `ops-state/idle-deploy` 3.4 GB
  (includes the 1.7 GB failed-prepare fixture, removable from 2026-12-14 04:35), `.tmp` 2.7 GB,
  `account-policy-state/history` 1.7 GB, `logs` 1.0 GB.

## Owner decisions (Inbox, relayed by the orchestrator 2026-12-13 ~08:15) and follow-up

- **Q-20261213-01:** ship the reviewed batch fe5b4500 on Monday night 2026-12-14, one
  attempt, in a quiet window, outage budget 90 OK, only after the d1fd932de3 fixture has
  cleared and with disk above the floor, rebuild the image if expired, never between 22:35
  and 23:00, stop and report on any change or failed rehearsal. Scheduled as one-shot T3 task
  `scheduled-task:87b6ac89-3c3a-4102-9d46-8f04b63f7c13` (2026-12-15 01:00 CET: guards,
  clean, image check/rebuild, `prepare --outage-budget 90 --retire-idle-clients`, review
  of the exact release by gpt-6.3-astra + Opus 5.5 + DeepSeek, baseline, pending record,
  `interrupt.py launch` before 03:30) and follow-up
  `scheduled-task:49f15a7a-da51-4c10-b32d-4df4ae04d06b` (02:45 CET: records the
  `status.json` outcome if the deploy session lost its connection). 01:00 was chosen because
  the quietest overnight traffic on 12-12/13 was 01:30-03:30 (90-300 requests per half hour
  against 500-700 around 23:00). Release review brief template:
  `output/upstream-watch/review-20261213/brief-release-template.md`; baseline helper:
  `output/upstream-watch/baseline_statuses.py`.
- **Q-20261213-02:** d059100f approved for the next weekly batch; recorded in its Decision
  cell with the Q-id. It still goes through the gates and reviews.
- **Q-20261213-03:** fix local 946fdf96 and requeue after review. Fixes on
  `fix/relogin-replace-auth`, each with a test that fails without it:
  - a1944b23d: an upload resolves a plugin-owned credential's own ID through the plugin
    parser before removing anything (byte-identical re-upload keeps the plugin ID);
  - a6ca910e5 (round-1 gpt-6.3-astra finding): auth dir and path made absolute, and only a
    plugin that really handled the file may change the ID (relative auth-dir no longer turns
    built-in Claude/Codex uploads into absolute-path IDs);
  - 9b5c7f7a5 (round-2 gpt-6.3-astra finding): the plugin replacement registers with
    `WithSkipPersist`, so uploaded proxy/prefix/weight/excluded-models settings are not
    rewritten from plugin storage.
  Review on c2f0c7ff + the four commits (branch `review/relogin-20261213`, 92eb5737b):
  round 3 gpt-6.3-astra APPROVE, Opus 5.5 APPROVE (rounds 1-2: Opus approved, GPT rejected
  with the two findings above). 114 non-test lines, 0 protected paths. Requeued under
  Queued for 2026-12-20.
- dec94a7f + 94f03609: not approved by the owner; the agent-written `approve` in its
  Decision cell was removed.
- Owner rule: GPT reviewer seats use gpt-6.3-astra only, never gpt-6.2. Runbook updated
  (2e7cfb7d3); memory note `feedback-gpt-reviewer-astra`.
