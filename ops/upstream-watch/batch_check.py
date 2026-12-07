#!/usr/bin/env python3
"""Mechanical facts about upstream commits for the weekly nice-to-have batch.

  python3 ops/upstream-watch/batch_check.py commits SHA [SHA...]
  python3 ops/upstream-watch/batch_check.py range A..B
  python3 ops/upstream-watch/batch_check.py diff BASE HEAD

For each commit it prints JSON with the touched runtime files, which of them
are protected (routing, credentials, config, registry, deploy runner), the
non-test line count, whether the fork already carries it, and whether it only
touches providers production does not use. `diff` applies the same protected
check to an actual port. This script is the single implementation of the
protected-path list in README.md; keep both in sync.

Run it from a checkout that has the `upstream` remote fetched.
"""
import json
import re
import subprocess
import sys

PROTECTED_PREFIXES = (
    'sdk/cliproxy/auth/',
    'internal/accountpolicy',  # every internal/accountpolicy*/ package
    'internal/claudereset/',
    'internal/config/',
    'sdk/config/',
    'internal/registry/',
    'internal/store/',
    'internal/auth/',
    'sdk/auth/',
    'internal/watcher/',
    'ops/idle-deploy/',
)
PROTECTED_FILES = {
    'sdk/cliproxy/service_account_policy.go',
    'sdk/cliproxy/service_claude_reset.go',
    'sdk/cliproxy/claude_reset_observe.go',
    'internal/api/server_account_policy.go',
    'config.example.yaml',
    'go.mod',
    'go.sum',
}
PROTECTED_RE = re.compile(r'^internal/api/handlers/management/account_policy[^/]*\.go$')
NON_RUNTIME_RE = re.compile(r'(_test\.go$|/testdata/|^test/|^docs/|\.md$|^examples/|^\.github/)')
UNUSED_RE = re.compile(r'(gemini|antigravity|devin|vertex|copilot|siwc|muse|kiro|qwen|iflow|aistudio|'
                       r'interactions|internal/home/|wstunnel|tui/)', re.I)
MAX_BATCH_LINES = 500


def git(*args):
    return subprocess.run(['git', *args], capture_output=True, text=True, check=True).stdout


def runtime(path):
    return not NON_RUNTIME_RE.search(path)


def protected(path):
    if not runtime(path):
        return False
    return path in PROTECTED_FILES or path.startswith(PROTECTED_PREFIXES) or bool(PROTECTED_RE.match(path))


def numstat(text):
    """[(path, changed_lines)] from `git ... --numstat` output; binary counts as 0."""
    rows = []
    for line in text.splitlines():
        parts = line.split('\t')
        if len(parts) != 3:
            continue
        added, deleted, path = parts
        if ' => ' in path:  # rename: keep the new path
            path = re.sub(r'\{[^}]* => ([^}]*)\}', r'\1', path).split(' => ')[-1].replace('//', '/')
        lines = (int(added) if added.isdigit() else 0) + (int(deleted) if deleted.isdigit() else 0)
        rows.append((path, lines))
    return rows


def summarize(rows):
    files = [p for p, _ in rows if runtime(p)]
    hits = sorted(p for p, _ in rows if protected(p))
    lines = sum(n for p, n in rows if runtime(p))
    return {
        'runtime_files': files,
        'protected': hits,
        'non_test_lines': lines,
        'unused_providers_only': bool(files) and all(UNUSED_RE.search(p) for p in files),
    }


def in_fork(sha):
    """True when any fork branch carries a `git cherry-pick -x` of this commit."""
    out = git('log', '--all', '--format=%H', '--grep', 'cherry picked from commit ' + sha, '-n', '1')
    return bool(out.strip())


def lane(info):
    """Where a candidate belongs: 'queue', 'operator' or 'skip'."""
    if info['in_fork'] or not info['runtime_files'] or info['unused_providers_only']:
        return 'skip'
    if info['protected'] or info['non_test_lines'] > MAX_BATCH_LINES:
        return 'operator'
    return 'queue'


def commit_info(ref):
    sha = git('rev-parse', ref).strip()
    subject, date = git('show', '-s', '--format=%s%x00%cs', sha).strip().split('\x00')
    info = {'sha': sha, 'short': sha[:8], 'date': date, 'subject': subject}
    info.update(summarize(numstat(git('show', '--numstat', '--format=', sha))))
    info['in_fork'] = in_fork(sha)
    info['lane'] = lane(info)
    return info


def main(argv):
    if len(argv) >= 2 and argv[0] == 'commits':
        out = [commit_info(ref) for ref in argv[1:]]
    elif len(argv) == 2 and argv[0] == 'range':
        out = [commit_info(sha) for sha in git('rev-list', '--reverse', '--no-merges', argv[1]).split()]
    elif len(argv) == 3 and argv[0] == 'diff':
        out = summarize(numstat(git('diff', '--numstat', argv[1], argv[2])))
        del out['unused_providers_only']
    else:
        print(__doc__, file=sys.stderr)
        return 2
    print(json.dumps(out, indent=1))
    return 0


if __name__ == '__main__':
    sys.exit(main(sys.argv[1:]))
