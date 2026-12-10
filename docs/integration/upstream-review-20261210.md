# Upstream watch 2026-12-10 (Thursday)

- Served: b0e59b7bc3e4ba35a15c90bffff4361068a5dfce (operator interrupt release a1f48ab92f,
  `deployed`, final, host-verified; container up since 2026-12-09 18:06 local). `/healthz` 200.
- Upstream: 4b6f627d..8aaf875c (upstream/main) = 12 commits (v8.1.19, v8.1.20). Advisories: only the
  two 2026-10-27 GHSAs (already handled), none new.
- Not Sunday (`date +%u` = 4). Weekly batch unchanged: 3 queued, next run 2026-12-13.

## Disk

- Start: 3.7 GB free (critical). `clean --aggressive`: 3.5 -> 10.5 GB (low). Freed: fixtures of
  releases 5f24c28033 and e1e4f40cad (~2.9 GB), images last-call-67efa700 and stt-75b0d139,
  Docker build cache older than 24 h, Go build cache (1.0 GB), Go module cache (0.5 GB), apt cache,
  journal trimmed to 500 MB.
- Not critical after the cleanup, but nothing was to be built anyway.
- Remaining: Docker volumes 11.1 GB (99% reclaimable per `docker system df`, not ours to touch),
  build cache 8.0 GB (mostly < 24 h, from the 2026-12-09 operator builds), project tree 15 GB.

## Commits

| Upstream | Lane (batch_check) | Decision | Reason |
|---|---|---|---|
| 76804cec | skip | skip | examples/go.sum only |
| 5e970453 | skip | skip | examples only |
| 50c994ce | queue | skip | Codex WebSocket turn context under Home dispatch; Home unused, Codex traffic is HTTP |
| eb589ad9 | queue | skip | n/a: fixes quadratic root-relative ojson `doc.Get` per tool_use (#8933). The fork's gjson sanitizer (`stripClaudeToolUseSignatureFields`, `sanitizeClaudeToolUseSignature`) already works on `part.Raw` locally, so the fork does not have the quadratic path |
| 66b9a20b | skip | skip | merge of the examples fix |
| 9e3ef93d | operator | skip | protected `internal/registry`; OAuth plugin model candidates in v8 model definitions; no OAuth plugin channel in production, no panel symptom |
| 96fcbaa9 | operator | skip | Antigravity only (unused), protected `sdk/cliproxy/auth` |
| 13e1e018 | operator | skip | Meta Muse model data (unused) |
| 44c9b4e0 | skip | skip | Gemini/Vertex only (unused) |
| 2d4b635d | operator | skip | Antigravity replay guard scope, protected conductor |
| a5f818fb | operator | skip | Antigravity only (unused), protected |
| 8aaf875c | operator | skip | Google AI Ultra OAuth login (unused provider), 4797 lines, protected config/auth/registry |

Nothing taken; no batch rows added.

## Models

- `/v1/models` (Bearer) 200: 16 gpt-*; Claude listing 200: 18 real Claude IDs. No new or removed
  models against `known_models`.
- Models repo head 0e626dad (2026-12-10, Gemini Google Ultra only). `codex_client_models.json`
  last changed 829b3b7f (2026-11-17).
- Codex compat catalog: cron block unchanged (hourly :17, `ops-state/catalog`), last runs
  `unchanged`, 14 entries incl. gpt-6.2-sol/astra. Fresh.
- Local Codex 0.170.0, sufficient. No advisor switch candidate.

## Traffic (main.log 03:00-04:02, ~1 h only)

- `/v1/messages` + `/v1/responses`: 1522 x 200, 0 errors.
- 0 `subscription_sharing_usage_limit_exceeded`, 0 `server_is_overloaded`, 0 `invalid_grant`.

## Other

- `output/verification/idle-deploy/4f2cba30b0s/status.json` (2026-12-09 18:17) reads
  `rollback_failed_retrying` / "PRODUCTION MAY BE DOWN". It is not production: production serves
  b0e59b7b healthy since 18:06, no `cliproxy-idle-watchdog-*` or `cliproxy-idle-deploy-*` unit is
  active, and the `s` suffix matches a fixture success-cycle release from an operator prepare. Left
  untouched; reported for the operator.
- No gates, reviews or deploys this run.
