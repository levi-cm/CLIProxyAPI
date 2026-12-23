#!/usr/bin/env python3
"""Temporarily lift the subagent advice so agents use Claude's expiring reset allowance.

  claude-push.py apply   back up config.yaml, then add the push thresholds
  claude-push.py revert  remove the push thresholds again (run by cliproxy-claude-push-revert.timer)

config.yaml is a single-file bind mount, so it is always rewritten in place (same inode);
the proxy hot-reloads it. Only the lines between the markers are added or removed.
"""
import datetime
import os
import shutil
import sys

ROOT = "/DATA/AppData/CLIProxyAPI"
CONFIG = f"{ROOT}/config.yaml"
BACKUPS = f"{ROOT}/ops-state/backups/config"
ANCHOR = "subagent-advisor:\n"
BEGIN = "    # BEGIN claude-push (temporary, scripts/claude-push.py)\n"
END = "    # END claude-push\n"
BLOCK = (
    BEGIN
    + "    # Until Fri 2026-12-11 15:00 UTC: Claude's two expiring weekly resets add about 216% of one\n"
    + "    # account that is lost unless used, but the trend alone advises conserve. Both providers\n"
    + "    # advise use-more below a 3.0 trend ratio; cliproxy-claude-push-revert.timer removes this block.\n"
    + "    xhigh-below-ratio: 3.0\n"
    + "    conserve-above-ratio: 3.0\n"
    + END
)


def write_in_place(text):
    with open(CONFIG, "r+", encoding="utf-8") as f:
        f.seek(0)
        f.write(text)
        f.truncate()
        f.flush()
        os.fsync(f.fileno())


def strip_block(text):
    if BEGIN not in text:
        return text
    start = text.index(BEGIN)
    end = text.index(END, start) + len(END)
    return text[:start] + text[end:]


def main():
    action = sys.argv[1] if len(sys.argv) > 1 else ""
    with open(CONFIG, encoding="utf-8") as f:
        text = f.read()
    stamp = datetime.datetime.now().strftime("%Y%m%d-%H%M%S")
    if action == "apply":
        if BEGIN in text:
            print("already applied")
            return
        if text.count(ANCHOR) != 1:
            sys.exit("subagent-advisor section not found exactly once; nothing changed")
        backup = f"{BACKUPS}/config.yaml.before-claude-push-{stamp}"
        shutil.copy2(CONFIG, backup)
        write_in_place(text.replace(ANCHOR, ANCHOR + BLOCK, 1))
        print(f"applied; backup {backup}")
    elif action == "revert":
        if BEGIN not in text:
            print("nothing to revert")
            return
        shutil.copy2(CONFIG, f"{BACKUPS}/config.yaml.before-claude-push-revert-{stamp}")
        write_in_place(strip_block(text))
        print("reverted")
    else:
        sys.exit("usage: claude-push.py apply|revert")


if __name__ == "__main__":
    main()
