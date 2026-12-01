# Upstream and model watch, 2026-12-01

Range: `dbe641f2..bdf40d52` (upstream/main), 28 commits (27 non-merge), release
v8.1.9.
Served commit: `581aec65` (image 54731ae9ad39, `cli-proxyapi-fork:credit-ledger-581aec65`),
container running since 2026-11-28 09:42Z, `/healthz` 200.
Tuesday run (`date +%u` = 2), so the weekly batch did not ship.

## Summary

- Disk: 20.9 GB free at the start (`ok`). The cleanup went from 20.8 to 21.0 GB
  (`ok`): Docker build cache older than 24 h, dangling images, the npm cache
  (10 MB) and the apt cache (`.tmp/upstream-watch/cleanup-20261201.json`, no
  skips). Free space is still falling about 4.5 GB a day with no build or
  prepare. The largest directory is `/DATA/AppData/cliproxy-text-archive` (23 GB);
  `CLIProxyAPI` itself is 8.3 GB.
- Nothing taken and nothing deployed. No class A, B or M change, and no advisor
  switch.
- No deploy was left open by an earlier run (last deploy 6cddc9b794, `deployed`).
  No idle-deploy, prepare or watchdog unit is active.
- Weekly batch: no rows added.

## Advisories

No new advisories. GHSA-4w5v-m7vx-jpmh and GHSA-j4xx-x47j-7h54 (2026-10-27) are
already covered in the fork.

## Commit triage

`batch_check.py commits` lanes, then the judgment for each commit:

- **Unused providers or test-only (`skip` lane).** eca82855, 6d4e9057, 3bb0986e,
  6f8aa9ca (Gemini/Vertex); 84bc68d7, 69db2b0e, b0e846fc (Antigravity); 81f52375,
  fa24a8e9, c288bf93, ab58efda (Copilot); 3481c031 (test-only).
- **Unused providers in the `operator` lane, skipped without a row.**
  b90c5a58 (20k lines), 99bc0001 (12k), f5d017af (4.9k), bdf40d52 (6.4k)
  (Antigravity Hub alignment, with protected `sdk/cliproxy/auth`, `internal/config`
  and `config.example.yaml` hunks); daecdc90, abcfd1cd, 40471d86, c1483b0e
  (Copilot auto/Fusion routing, with protected conductor hunks); c023f9f5 (Home
  dispatch caller scope; Home is unused).
- **Skipped after a check.**
  - 2d992d12: Codex zero-byte refresh failures classified as pre-send. It
    edits `internal/auth/codex/refresh_journal.go`, which the fork does not have
    (upstream's refresh journal 68cd7572 was deliberately left out as not
    rollback-safe), plus protected `conductor_refresh.go`.
  - 40beca02: base64 allocation performance (732 non-test lines). 61 of 686
    request logs carry base64 content, and requests reach about 5 MB, but most
    of the change does not apply here. Production has no payload rules, and the
    fork lacks `payload_query_eval.go`, `payload_replace.go` and
    `ReadRawRequestBody`. What would remain is the `ClaudeInputTokenState`
    release (4 lines). The container uses 450 MiB, so there is no measurable
    benefit.
  - ecce67f0: pluginhost post-terminal disconnect usage reconciliation. The
    OpenCode Go plugin is in use, but the change only affects usage accounting:
    a stream whose client disconnects right after the terminal event is no
    longer recorded as a failure. Client statuses do not change. `main.log`
    shows 0 OpenCode Go 499s in about 10 h (122 OpenCode Go lines). No evidence,
    so no row.
  - e673c3e9: tool-call ID disambiguation in the Claude→Responses translator.
    The only path production uses is claude-* on `/v1/responses`, and that has
    no traffic (0 in earlier request-log samples).
  - 6bfc6568: refactor (shared Claude stream reconstruction) with no benefit.
  - 9af1ab62: logging-only (thinking log provider field).

## Production logs

`main.log` covers 2026-11-30 18:18 to 2026-12-01 04:01 (about 9.7 h). Its
`gin_logger` status counts: 25,132 x 200, 3 x 202, 1 x 400 (`/v1/responses`,
18:27, one client), 850 x 404 (HEAD probes), 134 x 499 (126 `/v1/responses`,
8 `/v1/messages`, all short). 0 x 5xx, 0 x 429, 0 x 409, 0 x 401.
5 connection resets were absorbed. 0 `server_is_overloaded`, 0 panics, 0
`uniqueItems`.

**Watch-item trigger (0bfb3d01):** Claude account `claude-e1118377` has failed
every refresh since 2026-11-30 22:02:51 with `invalid_grant` "Refresh token
expired" (28 lines). The retries back off to every 30 min. Its access token
expired at 2026-12-01 02:02 (local). The account was not selected in the log
window, and no client saw a failure. The account needs a fresh OAuth login by
the operator. 0bfb3d01 (stop retrying expired refresh tokens) touches protected
`sdk/cliproxy/auth`, so it can only be proposed. The current retry rate is
harmless.

## Model check

- Routable models: 34 real IDs (gpt-* plus the Claude regex), identical to
  `known_models`. No new models, so no test requests.
- Codex picker catalog: the cron block `cliproxy-catalog-compat` runs hourly and
  reported `unchanged` at 03:17 local (14 models). Official `codex_client_models.json`
  last changed 2026-11-17 (829b3b7f), and every routable gpt-* is in the compat
  file. The models repo head is still d02fed83 (2026-11-25).
- Local Codex: 0.170.0, which is enough. No upgrade.
- Advisor: no newer Sol or Opus. No switch.

## Gates and reviews

None ran, because nothing was ported.
