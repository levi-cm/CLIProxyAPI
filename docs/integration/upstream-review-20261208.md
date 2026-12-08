# Upstream and model watch, 2026-12-08 (Tuesday)

Range: `720de54a..4b6f627d` (upstream/main), 67 non-merge commits, releases v8.1.16 to
v8.1.18. `state.json` kept `last_reviewed_upstream` at `720de54a` on purpose (state
restore, 2026-12-07), so this run classified the whole range for the weekly batch.
Commits up to `b2e9927f` had already been triaged on 2026-12-06 and 2026-12-07
(`upstream-review-20261206.md`, `-20261207.md`). Those decisions still hold on the new
served commit and are reused. The 12 commits after `b2e9927f` were triaged fresh.

Served commit: `8917aa64` (image 42d8636cd693, `cli-proxyapi-fork:reset-fix-8917aa64`),
container started 2026-12-07 20:47:32Z by operator interrupt release `cfacf3e2d3`
(already recorded as `deployed`). `/healthz` 200. No idle-deploy, prepare or watchdog
unit active. `run.lock` taken.

## Disk (blocker at start, resolved)

- `check` at 04:00: **0.6 GB free, `critical`** (root fs at 100 %).
- `clean --aggressive`: 0.6 → 17.0 GB (`warn`). Most of it was the Go build cache
  (16.4 GB, from the two operator builds on 2026-12-07), plus the Go module cache
  (0.9 GB). Saved as `ops-state/upstream-watch/cleanup-20261208-start.json`.
- Final `clean`: 17.0 → 17.1 GB (`warn`), 4 actions, no skips
  (`cleanup-20261208.json`).
- Nothing was built, prepared or deployed tonight, so the 10 GB floor was not tested.
- Free space fell from 30.5 GB (12-07 04:02) to 0.6 GB within 24 h. The Go build cache
  regrows by about 8 GB per operator build. At 17 GB, one more build-and-prepare cycle
  can bring the disk back under 10 GB.

## Advisories

No new advisories (only GHSA-4w5v-m7vx-jpmh and GHSA-j4xx-x47j-7h54, already covered).

## Production evidence

`logs/main.log` covers 2026-12-07 20:54 → 2026-12-08 04:02 (~7 h). Client statuses on
`/v1/messages` + `/v1/responses` (gin_logger): 200 7,347 · 400 1 · 499 71. No 5xx,
409 or 429.

The following counts are 0 in main.log: `subscription_sharing_usage_limit`,
`account_on_hold`, `empty_stream`, `chat/completions`, `responses/compact`.

Request logs (~1 h): 293 `/v1/responses`, 107 `/v1/messages`.
- 0 `claude-*` models on `/v1/responses`.
- One `/v1/messages` log contains `subscription_sharing_usage_limit_exceeded`. It is
  this watch run's own request body quoting the upstream issue, so it is not evidence.

## Commit triage (12 new since `b2e9927f`)

Lanes: `ops-state/upstream-watch/batch-check-20261208.json`. No commit qualifies for
Queued or Needs operator.

### Checker lane `queue`, skipped on judgment

- 4264d35a (emit `"tools": []` for cloaked `sdk-cli` requests, #8890): not applicable.
  Fork cloaking always claims `cc_entrypoint=cli`
  (`claude_executor_request.go`), never `sdk-cli`. The fix also targets upstream's
  ojson `applyCloakingInternalDoc`, which the fork does not have.
- c8c22496 (Codex pending tool calls in Chat Completions translation, #8921): 0
  `/v1/chat/completions` requests.
- 5bb82b20 (Claude tool-schema anyOf/oneOf reconciliation, #8894): the fork uses
  `NormalizeClaudeToolInputSchema` only on translated paths (OpenAI chat, Responses,
  Interactions → Claude). There are 0 claude-* requests on `/v1/responses` and 0 chat
  completions. Claude Code on `/v1/messages` sends native schemas.
- 5780455b (Responses compaction for non-Responses plugin executors): 0
  `/responses/compact` requests, and no OpenCode Go traffic on Responses compaction.
- 60be7d9e: Antigravity only (unused). The checker queued it because it touches the
  shared `json_retry_helpers.go`, but the change only parses Antigravity hint formats.

### Checker lane `operator`, skipped (no class N benefit)

- 4b6f627d (Codex `subscription_sharing_usage_limit_exceeded` → credential-scoped 429,
  #8929): protected `sdk/cliproxy/auth/conductor_stream.go`. It changes cooldown
  behaviour, so it is routing-adjacent. 0 occurrences in production. Added as a watch
  item. If the trigger appears, it goes under Needs operator.
- 93ee0b48 (Codex message phase in Chat Completions translation, 768 lines): no chat
  completions traffic.
- a44702ef (per-credential disable-image-generation override): a new config feature on
  protected `internal/config` and `config.example.yaml`. No benefit.
- 0a553ae0 (object store refresh journal): the object store is unused, and the change
  is on a protected path.

### Checker lane `skip`

Unused providers: 012b0eb0 (Interactions/Devin), c0619387 (Antigravity), 78d0f22f
(Devin).

### Earlier range (`720de54a..b2e9927f`, 55 commits)

These are skipped as recorded on 2026-12-06 and 2026-12-07. The checker lanes tonight
match: 24 operator, 9 queue, 22 skip across those commits. None gained a production
trigger. Specifically, 0 `account_on_hold` (e171b9ec, 5aafdb44) and 0 `empty_stream`
(0956c97c).

## Model check

- Routable: 16 `gpt-*` + 18 Claude = 34, unchanged against `known_models`. The
  `router-for-me/models` head is still f8956d44 (2026-12-02). No new models, so no test
  requests were needed.
- Compat catalog: the cron is healthy, reporting `unchanged` every hour (14 models,
  sha256 `ea1f152a…`). Every routable chat `gpt-*` model is in the file, and the newest
  official catalog change is 829b3b7f.
- Local Codex 0.170.0. The highest `minimal_client_version` is 0.166.0
  (gpt-6.2-sol), so no upgrade.
- Advisor: gpt-6.2-sol and claude-opus-5-5 are still the newest of their lines. No
  switch.

## Weekly batch

Not Sunday. No rows added. The queue is unchanged (6faa8d20, e427d6be; a3d18237 held).
Next batch: Sunday 2026-12-13.

## Gates and reviews

None ran: nothing was ported or deployed.
