# Deploy 2026-12-15: weekly batch fe5b4500 (after the combined 60bbbcff release failed its prepare)

Outcome: **weekly batch fe5b4500 deployed** as interrupt release `47a587ee0b` at 03:10:44 CET.
`status.json` phase `deployed`, final, host-verified. The combined release 60bbbcff was not launched.

## Authority

- Weekly batch (upstream 6faa8d20 + e427d6be as `a60a1ccb4` + `fe5b4500a`): owner Inbox Q-20261213-01
  (relayed 2026-12-13): Monday night 2026-12-14, one attempt, quiet window, interrupting cutover, budget 90.
- Combined release 60bbbcff (batch + stall-free Codex routing + equal-renewal dashboard settings): owner
  instruction in the orchestrating thread on 2026-12-13, run as scheduled task 87b6ac89 at 01:00 CET.
- Fallback: the scheduled task's owner-approved fallback, then the orchestrator's relayed instruction
  (about 01:14) to ship plain fe5b4500 tonight, only on a quiet host (no zpaq or other heavy job, buildhost
  not `ram_full`), one prepare attempt, no retry, give up if not quiet by 06:30.

## Attempt 1: release 60bbbcff (not launched)

- Checks passed at 01:00: production be5a8ac9004d (c2f0c7ff), `/healthz` 200, no `cliproxy-idle-*` unit,
  release branch 60bbbcffc (24 commits on c2f0c7ff, first a60a1ccb4, fe5b4500a), batch branch fe5b4500a,
  `pending_unapproved` and `approved_to_ride` empty, batch rows on Q-20261213-01.
- Disk: pre-deploy `clean` 21.2 -> 25.6 GB (`ok`); the failed d1fd932de3 fixture (1.79 GB) was removed and
  confirmed gone. The same clean removed the unused image `weekly-fe5b4500` (691c2deef7aa, older than 24 h).
- Image `cli-proxyapi-fork:release-60bbbcff` built: 6ee2dec7998f, label revision 60bbbcffc.
- Prepare (unit `cliproxy-prepare-60bbbcff`, release dir `88ebc11028`), 01:09:09-01:11:42, failed:
  `complete fixture cutover/watchdog cycle exceeded budget`. In the success cycle the fixture candidate was not
  ready within the fixed 15 s fixture candidate budget, the independent watchdog started a rescue after 15.35 s,
  and the rescue was still recovering at the 35 s cycle deadline; teardown stopped the watchdog cleanly (no
  looping rescue, no leftover containers). A text-archive `zpaq` decode started in the same second as the
  prepare. Not retried; no review or launch. Record: `output/upstream-watch/deploy-20261215/outcome.md`.

## Attempt 2: plain weekly batch fe5b4500 (deployed)

- Image rebuilt from `.worktrees/weekly-20261213` (clean, fe5b4500a): `cli-proxyapi-fork:weekly-fe5b4500` =
  e0055bff18d7, label revision fe5b4500a, VERSION v8.0.41-297-gfe5b4500a.
- Quiet-host wait (helper `output/upstream-watch/deploy-20261215/quiet-start-fe5b4500.sh`, log
  `quiet-watch-fe5b4500.log`): from 01:21 the host was `ram_full` (about 2.9 GB available of 7.6 GB) in 95 of
  106 one-minute samples, with text-archive re-encode `zpaq` decodes nearly continuous. RAM rose above 5 GB at
  03:01; the helper started the one prepare at 03:05:25 after 60 s without zpaq (buildhost `available`,
  4.91 GB, load 1.46).
- Prepare (unit `cliproxy-prepare-fe5b4500`, release `47a587ee0b`), 03:05:25-03:08:31, passed first try:
  candidate start 23.4 s, rollback 12.214 s, stop 2 s, recovery 13.638 s; owners preserved 14,288; success
  cycle committed (14.474 s), forced-watchdog cycle rolled back (18.81 s), both with idle clients retired;
  compose dry run original/candidate/rollback all running with healthz, models and advice 200. No staged
  config. Runner timing check: 23.4 x 1.25 + 2 + 6.5 = 37.75 s < 90 - 35 = 55 s.
- Release review of the exact prepared release (brief `output/upstream-watch/deploy-20261215/brief-release-fe5b4500.md`):
  - GPT gpt-6.3-astra (Codex, high): APPROVE. Diff byte-identical to the reviewed batch; 17.25 s headroom.
    Non-blocking: the wider Codex header recognition also enables Codex metadata forwarding for newly
    recognised SSE/WebSocket clients (known limitation from the 2026-12-13 review).
  - Claude Opus 5.5 (high): APPROVE.
  - DeepSeek V4.1 Flash (Pi, thinking max; the OpenCode provider is not installed): APPROVE.
- Baseline (`ops-state/upstream-watch/baseline-20261215.json`, main.log 2026-12-14 16:12:53 to 2026-12-15
  03:10:29): `/v1/messages` 6492 x 200, 22 x 499; `/v1/responses` 4258 x 200, 128 x 499; client 5xx 0 %.
- Launch: `interrupt.py launch`, 03:10:44, unit `cliproxy-idle-deploy-47a587ee0b`.
- Outcome (`output/verification/idle-deploy/47a587ee0b/status.json`): phase `deployed`, final; host
  verification running, commit fe5b4500, mandatory refills on, history healthy. Transaction: committed,
  interruption 15.3 s, 2 requests and 5 connections interrupted, 14,292 owners preserved. Retired original
  `cli-proxy-api-rollback-47a587ee0b` removed; no compose leftovers.
- `live-verification.json`: passed on 3 interfaces (encrypted continuation on the same owner, complete and
  standard SSE, two WebSocket turns, retained history prefixes). `codex-verdict.json`: passed (only note: the
  container revision label is stale; image revision and served commit agree).
- Rollback handle: image be5a8ac9004d (c2f0c7ff).

## Records

- `weekly-batch.md`: rows 6faa8d20 and e427d6be moved to History as `shipped 47a587ee0b fe5b4500`.
- `state.json`: `served_commit` fe5b4500, deploy record filled in, `weekly_batch.last` and `baseline` set,
  `post_deploy_checks_left` 3, `pending` removed.
- Production branch `feat/usage-split-scheduler`: `merge --no-ff weekly/batch-20261213-r2` = 7400490be
  (no file overlap with the branch's own commits since c2f0c7ff; not pushed).

## Open

- The combined release 60bbbcff (stall-free Codex routing + equal-renewal settings) still waits. Its branch
  `release/stall-free-renewal-20261215` already contains a60a1ccb4 and fe5b4500a, so it now sits 22 commits on
  the served commit. Image `release-60bbbcff` (6ee2dec7998f) is still present; disk_cleanup may remove it
  after 24 h. A new attempt needs a quiet host: this night the 15 s fixture-candidate budget failed under
  zpaq load and passed once the host was quiet.
- The next three nightly watches run the post-deploy comparison against `weekly_batch.baseline`.
