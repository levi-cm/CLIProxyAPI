#!/usr/bin/env python3
"""Keep the CLIProxyAPI host's disk from filling up.

  sudo -n python3 ops/upstream-watch/disk_cleanup.py check
  sudo -n python3 ops/upstream-watch/disk_cleanup.py clean [--aggressive] [--dry-run]

`clean` removes only things that can be rebuilt or are no longer needed:
- test fixtures of finished deploy releases (`fixture/` and the rehearsal
  directories); every release keeps its small records (`release.json`,
  `config.before`, `env.before`, `transaction.json`, ...);
- old `cli-proxyapi-fork` images, except the production image, its rollback
  image, images that releases still need, and images built in the last 24 h;
- stopped runner leftover containers older than 7 days;
- Docker build cache older than 24 h and dangling images;
- Go build caches, project scratch caches, the npm content cache and the apt cache.
`--aggressive` adds the Go module cache and trims the systemd journal to 500 MB.

It never touches production state, `config.yaml`, `auths/`,
`account-policy-state/`, `logs/`, worktrees, or other projects' images and
containers. Deploy-related cleanup is skipped while any deploy, prepare or
watchdog unit is active or a runner lock is held. A cache is skipped while a
process that uses it is running.
"""
import argparse
import json
import os
import pwd
import re
import shutil
import subprocess
import sys
import time
from datetime import datetime
from pathlib import Path

ROOT = Path('/DATA/AppData/CLIProxyAPI')
RELEASES = ROOT / 'ops-state/idle-deploy'  # durable runner state, see ops/idle-deploy/common.py
STATUS = ROOT / 'output/verification/idle-deploy'
GB = 1024 ** 3
WARN_GB, LOW_GB, FLOOR_GB = 20, 15, 10
DAY = 86400
HEAVY = ('fixture', 'compose-fixture', 'forced-cycle', 'success-cycle')
FINAL = {'deployed', 'rolled_back', 'original_retained', 'restaging_required', 'superseded', 'expired'}
DEPLOY_UNITS = re.compile(r'^cliproxy-(idle-deploy|idle-watchdog|prepare)-')
LEFTOVER = re.compile(r'^cli-proxy-api-(candidate|rollback|failed)-|^cliproxy-idle-fixture-|^cliproxy-dryrun-')
SCRATCH = re.compile(r'(gocache|gomodcache)$|^go-build\d+$|^(npm-cache|pip-cache|node-compile-cache)$|^pytest-of-|^Test[A-Za-z0-9_]+\d{6,}$')
GO_TOOLS = {'go', 'compile', 'link', 'asm', 'cgo', 'vet', 'gofmt'}


def free_bytes(path='/'):
    return shutil.disk_usage(path).free


def verdict(free):
    if free < FLOOR_GB * GB:
        return 'critical'
    if free < LOW_GB * GB:
        return 'low'
    if free < WARN_GB * GB:
        return 'warn'
    return 'ok'


def size_of(path):
    total = 0
    for base, dirs, files in os.walk(path, onerror=lambda e: None):
        for name in files:
            try:
                total += os.lstat(os.path.join(base, name)).st_blocks * 512
            except OSError:
                pass
    return total


def run(cmd, timeout=600):
    return subprocess.run(cmd, capture_output=True, text=True, timeout=timeout)


def target_home():
    """Home of the operator account whose caches are cleaned (not root's)."""
    user = os.environ.get('SUDO_USER') or pwd.getpwuid(ROOT.stat().st_uid).pw_name
    return Path(pwd.getpwnam(user).pw_dir)


def processes():
    """(argv0 basename, argv) for every process except this one."""
    found = []
    for pid in os.listdir('/proc'):
        if not pid.isdigit() or int(pid) == os.getpid():
            continue
        try:
            argv = Path('/proc', pid, 'cmdline').read_bytes().split(b'\0')
        except OSError:
            continue
        argv = [a.decode(errors='replace') for a in argv if a]
        if argv:
            found.append((os.path.basename(argv[0]), argv))
    return found


def busy(kind, procs):
    for name, argv in procs:
        if kind == 'go' and name in GO_TOOLS:
            return True
        if kind == 'docker-build' and (name == 'docker-buildx' or (name == 'docker' and ('build' in argv[1:3] or 'buildx' in argv[1:3]))):
            return True
        if kind == 'npm' and (name in ('npm', 'npx') or any(a.endswith('npm-cli.js') for a in argv[1:2])):
            return True
        if kind == 'apt' and name in ('apt', 'apt-get', 'dpkg', 'unattended-upgrade'):
            return True
    return False


def held_lock_inodes():
    held = set()
    try:
        for line in Path('/proc/locks').read_text().splitlines():
            parts = line.split()
            if len(parts) > 5:
                held.add(parts[5])
    except OSError:
        pass
    return held


def lock_held(path, held):
    try:
        st = os.stat(path)
    except OSError:
        return False
    return '%02x:%02x:%d' % (os.major(st.st_dev), os.minor(st.st_dev), st.st_ino) in held


def deploy_active():
    """A reason string when a deploy might be running, else ''."""
    out = run(['systemctl', 'list-units', '--all', '--no-legend', '--plain', 'cliproxy-*'], timeout=10).stdout
    for line in out.splitlines():
        parts = line.split()
        if len(parts) >= 3 and DEPLOY_UNITS.match(parts[0]) and parts[2] in ('active', 'activating', 'deactivating', 'reloading'):
            return 'unit ' + parts[0] + ' is ' + parts[2]
    held = held_lock_inodes()
    for name in ('watcher.lock', 'launch.lock'):
        if lock_held(RELEASES / name, held):
            return name + ' is held'
    return ''


def read_json(path):
    try:
        return json.loads(Path(path).read_text())
    except (OSError, ValueError):
        return {}


def newest_top_level_mtime(path):
    newest = path.stat().st_mtime
    for child in path.iterdir():
        try:
            newest = max(newest, child.lstat().st_mtime)
        except OSError:
            pass
    return newest


def release_strippable(phase, has_manifest, age):
    """Whether a release's test fixtures can go.

    Recent releases may still be prepared or launched. Finished releases and
    failed prepares (no release.json) never need them again. Unfinished
    releases older than 7 days are stale: launching one needs a fresh prepare.
    """
    if age < DAY:
        return False
    if phase in FINAL or not has_manifest:
        return True
    return age > 7 * DAY


def releases(now):
    """[(dir, phase, manifest, strippable)] for every release directory."""
    found = []
    if not RELEASES.is_dir():
        return found
    for path in sorted(RELEASES.iterdir()):
        if not path.is_dir() or path.is_symlink():
            continue
        manifest = read_json(path / 'release.json')
        phase = read_json(STATUS / path.name / 'status.json').get('phase')
        age = now - newest_top_level_mtime(path)
        found.append((path, phase, manifest, release_strippable(phase, bool(manifest), age)))
    return found


def protected_images(found, production_image):
    """Image IDs that must stay: production, rollback handles, live releases."""
    keep = {production_image} if production_image else set()
    deployed = []
    for path, phase, manifest, strippable in found:
        if not strippable:
            keep.update(manifest.get(k) for k in ('candidate_image_id', 'old_image_id'))
        if phase == 'deployed':
            deployed.append((path.stat().st_mtime, path))
    # The two most recent deployed releases hold the current rollback chain.
    for _, path in sorted(deployed)[-2:]:
        status = read_json(STATUS / path.name / 'status.json')
        keep.update(status.get(k) for k in ('image', 'rollback_image'))
    keep.discard(None)
    return keep


class Cleaner:
    def __init__(self, dry_run, aggressive):
        self.dry_run = dry_run
        self.aggressive = aggressive
        self.actions = []
        self.skipped = []

    def remove_path(self, path, category):
        if not os.path.lexists(path):
            return
        freed = size_of(path) if path.is_dir() and not path.is_symlink() else os.lstat(path).st_blocks * 512
        if not self.dry_run:
            if path.is_dir() and not path.is_symlink():
                shutil.rmtree(path, ignore_errors=True)
            else:
                path.unlink(missing_ok=True)
        self.actions.append({'category': category, 'path': str(path), 'bytes': freed})

    def command(self, cmd, category, note=''):
        if self.dry_run:
            self.actions.append({'category': category, 'command': ' '.join(cmd), 'dry_run': True, 'note': note})
            return
        result = run(cmd)
        entry = {'category': category, 'command': ' '.join(cmd), 'rc': result.returncode, 'note': note}
        if result.returncode:
            entry['error'] = (result.stderr or result.stdout).strip()[-300:]
        self.actions.append(entry)

    def deploy_artifacts(self, now):
        reason = deploy_active()
        if reason:
            self.skipped.append({'category': 'deploy', 'reason': reason})
            return
        found = releases(now)
        for path, phase, manifest, strippable in found:
            if strippable:
                for name in HEAVY:
                    self.remove_path(path / name, 'release-fixture')
        production = run(['docker', 'inspect', 'cli-proxy-api', '--format', '{{.Image}}'], timeout=20).stdout.strip()
        if not production:
            self.skipped.append({'category': 'docker-images', 'reason': 'production container not found'})
            return
        self.leftover_containers(now)
        self.old_images(protected_images(found, production), now)

    def leftover_containers(self, now):
        out = run(['docker', 'ps', '-a', '--format', '{{.Names}}\t{{.State}}'], timeout=20).stdout
        for line in out.splitlines():
            name, _, state = line.partition('\t')
            if name == 'cli-proxy-api' or not LEFTOVER.match(name) or state not in ('created', 'exited', 'dead'):
                continue
            created = run(['docker', 'inspect', name, '--format', '{{.Created}}'], timeout=20).stdout.strip()
            if age_seconds(created, now) > 7 * DAY:
                self.command(['docker', 'rm', name], 'leftover-container', state)

    def old_images(self, keep, now):
        out = run(['docker', 'images', '--no-trunc', '--format', '{{.ID}}\t{{.Repository}}:{{.Tag}}\t{{.CreatedAt}}', 'cli-proxyapi-fork'], timeout=20).stdout
        in_use = set(run(['docker', 'ps', '-a', '--no-trunc', '--format', '{{.Image}}'], timeout=20).stdout.split())
        used_ids = set()
        for ref in in_use:
            used_ids.add(run(['docker', 'image', 'inspect', ref, '--format', '{{.Id}}'], timeout=20).stdout.strip())
        for line in out.splitlines():
            image_id, ref, created = (line.split('\t') + ['', ''])[:3]
            if image_id in keep or image_id in used_ids or ref in in_use:
                continue
            if age_seconds(created, now) < DAY:
                continue
            self.command(['docker', 'rmi', ref], 'old-image', image_id[:19])

    def docker_caches(self, procs):
        if busy('docker-build', procs):
            self.skipped.append({'category': 'docker-build-cache', 'reason': 'a docker build is running'})
        else:
            self.command(['docker', 'buildx', 'prune', '--builder', 'default', '-f', '--filter', 'until=24h'], 'docker-build-cache')
        self.command(['docker', 'image', 'prune', '-f'], 'dangling-images')

    def go_caches(self, home, procs):
        if busy('go', procs):
            self.skipped.append({'category': 'go-cache', 'reason': 'a Go toolchain process is running'})
            return
        # Go recreates its build cache on the next build.
        self.remove_path(home / '.cache/go-build', 'go-build-cache')
        if self.aggressive:
            self.remove_path(home / 'go/pkg/mod', 'go-module-cache')

    def scratch(self, now, procs):
        tmp = ROOT / '.tmp'
        if not tmp.is_dir():
            return
        go_busy = busy('go', procs)
        for path in sorted(tmp.iterdir()):
            if not SCRATCH.search(path.name) or path.is_symlink():
                continue
            is_go = 'go' in path.name or path.name.startswith('Test')
            if is_go and go_busy:
                self.skipped.append({'category': 'scratch-cache', 'path': str(path), 'reason': 'a Go toolchain process is running'})
                continue
            if not is_go and now - path.lstat().st_mtime < DAY:
                continue
            self.remove_path(path, 'scratch-cache')

    def package_caches(self, home, procs):
        if busy('npm', procs):
            self.skipped.append({'category': 'npm-cache', 'reason': 'npm is running'})
        else:
            # Only the content cache; ~/.npm/_npx holds running MCP servers.
            self.remove_path(home / '.npm/_cacache', 'npm-cache')
        if busy('apt', procs):
            self.skipped.append({'category': 'apt-cache', 'reason': 'apt/dpkg is running'})
        else:
            self.command(['apt-get', 'clean'], 'apt-cache')
        if self.aggressive:
            self.command(['journalctl', '--vacuum-size=500M'], 'journal')


def age_seconds(stamp, now):
    """Age of a Docker timestamp ('2026-11-14T19:31:42.38Z' or '2026-11-21 17:00:00 +0100 CET')."""
    stamp = stamp.strip()
    candidates = ((re.sub(r'\.\d+', '', stamp).replace('Z', '+00:00'), '%Y-%m-%dT%H:%M:%S%z'),
                  (' '.join(stamp.split()[:3]), '%Y-%m-%d %H:%M:%S %z'))
    for text, fmt in candidates:
        try:
            return now - datetime.strptime(text, fmt).timestamp()
        except ValueError:
            continue
    return 0  # unknown age counts as new: never removed


def clean(dry_run, aggressive):
    now = time.time()
    before = free_bytes()
    home = target_home()
    procs = processes()
    c = Cleaner(dry_run, aggressive)
    c.deploy_artifacts(now)
    c.docker_caches(procs)
    c.go_caches(home, procs)
    c.scratch(now, procs)
    c.package_caches(home, procs)
    after = free_bytes()
    listed = sum(a.get('bytes', 0) for a in c.actions)
    return {'dry_run': dry_run, 'aggressive': aggressive,
            'free_before_gb': round(before / GB, 1), 'free_after_gb': round(after / GB, 1),
            'files_listed_gb': round(listed / GB, 1), 'verdict': verdict(after),
            'actions': c.actions, 'skipped': c.skipped}


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    sub = parser.add_subparsers(dest='cmd', required=True)
    sub.add_parser('check')
    p = sub.add_parser('clean')
    p.add_argument('--aggressive', action='store_true')
    p.add_argument('--dry-run', action='store_true')
    args = parser.parse_args(argv)
    if args.cmd == 'check':
        free = free_bytes()
        print(json.dumps({'free_gb': round(free / GB, 1), 'verdict': verdict(free),
                          'thresholds_gb': {'warn': WARN_GB, 'low': LOW_GB, 'floor': FLOOR_GB}}))
        return 0
    if os.geteuid() != 0:
        print('clean needs root (sudo -n)', file=sys.stderr)
        return 2
    print(json.dumps(clean(args.dry_run, args.aggressive), indent=1))
    return 0


if __name__ == '__main__':
    sys.exit(main())
