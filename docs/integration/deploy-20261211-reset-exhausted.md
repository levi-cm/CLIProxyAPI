# 2026-12-11 deploy: exhausted reset trigger + background history import

- Release `e3d339e02a`, image `cli-proxyapi-fork:reset-exhausted-32011c47`, commit `32011c47`.
  Rollback handle: `b0e59b7bc` (image `sha256:faa19bdb…`).
- Owner approval: Q-20261211-01 (relayed 2026-12-11 08:07).
- Cutover: `interrupt.py` at 09:23 CET, interruption 16.8 s, status `deployed`,
  independent Codex verification passed.
- Changes:
  - `exhausted` trigger: a weekly reset that ends before its used-up account
    renews is spent at once when every serving account is at 0% weekly left.
  - Legacy usage-log import runs in the background after startup (linked under
    `history/legacy-pending`, lock held per batch ≤256 lines / ≤100 ms).
- Reviews: GPT 6.2 Sol (three rounds, all findings fixed), GPT 6.1 Sol approved.
- Prepare needed `--outage-budget 90`: the rehearsal's first start on a copied
  state spends ~30 s in the pre-existing lookup-signature check in
  `accountpolicyledger.initialize`, not in the legacy import. Live first start
  served well inside that. Two prepares failed on a transient `rsync` exit 24.
