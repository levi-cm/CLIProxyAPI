import json
import os
import tempfile
import time
import unittest
from pathlib import Path
from unittest import mock

import disk_cleanup as dc

NOW = 1_800_000_000.0


class Verdict(unittest.TestCase):
    def test_thresholds(self):
        self.assertEqual(dc.verdict(25 * dc.GB), 'ok')
        self.assertEqual(dc.verdict(19 * dc.GB), 'warn')
        self.assertEqual(dc.verdict(14 * dc.GB), 'low')
        self.assertEqual(dc.verdict(9 * dc.GB), 'critical')


class ReleaseRule(unittest.TestCase):
    def test_recent_release_is_kept_whatever_its_state(self):
        for phase in ('deployed', None, 'waiting_for_idle'):
            self.assertFalse(dc.release_strippable(phase, True, 3600))
        self.assertFalse(dc.release_strippable(None, False, 3600))

    def test_finished_or_failed_prepare_is_stripped(self):
        self.assertTrue(dc.release_strippable('deployed', True, 2 * dc.DAY))
        self.assertTrue(dc.release_strippable('rolled_back', True, 2 * dc.DAY))
        self.assertTrue(dc.release_strippable(None, False, 2 * dc.DAY))

    def test_prepared_unlaunched_release_kept_for_a_week(self):
        self.assertFalse(dc.release_strippable(None, True, 3 * dc.DAY))
        self.assertFalse(dc.release_strippable('waiting_for_idle', True, 3 * dc.DAY))
        self.assertTrue(dc.release_strippable('waiting_for_idle', True, 8 * dc.DAY))


class Releases(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        base = Path(self.tmp.name)
        self.releases, self.status = base / 'idle-deploy', base / 'status'
        self.releases.mkdir()
        self.status.mkdir()
        patches = [mock.patch.object(dc, 'RELEASES', self.releases), mock.patch.object(dc, 'STATUS', self.status)]
        for p in patches:
            p.start()
            self.addCleanup(p.stop)

    def tearDown(self):
        self.tmp.cleanup()

    def release(self, name, age, manifest=None, status=None):
        path = self.releases / name
        (path / 'fixture/auths').mkdir(parents=True)
        (path / 'fixture/auths/a.json').write_text('{}')
        (path / 'config.before').write_text('x')
        if manifest is not None:
            (path / 'release.json').write_text(json.dumps(manifest))
        if status is not None:
            (self.status / name).mkdir()
            (self.status / name / 'status.json').write_text(json.dumps(status))
        stamp = NOW - age
        for child in [path, *path.iterdir()]:
            os.utime(child, (stamp, stamp))
        return path

    def test_protected_images_cover_production_rollback_and_live_releases(self):
        self.release('old', 9 * dc.DAY, {'candidate_image_id': 'sha:old'}, {'phase': 'deployed', 'image': 'sha:old', 'rollback_image': 'sha:older'})
        self.release('prev', 5 * dc.DAY, {'candidate_image_id': 'sha:prev'}, {'phase': 'deployed', 'image': 'sha:prev', 'rollback_image': 'sha:old'})
        self.release('cur', 2 * dc.DAY, {'candidate_image_id': 'sha:cur', 'old_image_id': 'sha:prev'}, {'phase': 'deployed', 'image': 'sha:cur', 'rollback_image': 'sha:prev'})
        self.release('pending', 2 * dc.DAY, {'candidate_image_id': 'sha:pending', 'old_image_id': 'sha:cur'})
        self.release('failed', 2 * dc.DAY)
        found = dc.releases(NOW)
        state = {p.name: s for p, _, _, s in found}
        self.assertEqual(state, {'old': True, 'prev': True, 'cur': True, 'pending': False, 'failed': True})
        keep = dc.protected_images(found, 'sha:prod')
        self.assertEqual(keep, {'sha:prod', 'sha:cur', 'sha:prev', 'sha:old', 'sha:pending'})
        self.assertNotIn('sha:older', keep)

    def test_strip_removes_only_heavy_dirs_and_keeps_records(self):
        path = self.release('done', 3 * dc.DAY, {'candidate_image_id': 'x'}, {'phase': 'deployed'})
        self.release('fresh', 3600, None)
        c = dc.Cleaner(dry_run=False, aggressive=False)
        with mock.patch.object(dc, 'deploy_active', return_value=''), \
                mock.patch.object(dc, 'run', return_value=mock.Mock(stdout='')):
            c.deploy_artifacts(NOW)
        self.assertFalse((path / 'fixture').exists())
        self.assertTrue((path / 'config.before').exists())
        self.assertTrue((path / 'release.json').exists())
        self.assertTrue((self.releases / 'fresh/fixture').exists())

    def test_active_deploy_skips_everything(self):
        path = self.release('done', 3 * dc.DAY, {'candidate_image_id': 'x'}, {'phase': 'deployed'})
        c = dc.Cleaner(dry_run=False, aggressive=False)
        with mock.patch.object(dc, 'deploy_active', return_value='unit cliproxy-idle-deploy-x is active'):
            c.deploy_artifacts(NOW)
        self.assertTrue((path / 'fixture').exists())
        self.assertEqual(c.skipped[0]['category'], 'deploy')

    def test_dry_run_deletes_nothing(self):
        path = self.release('done', 3 * dc.DAY, {'candidate_image_id': 'x'}, {'phase': 'deployed'})
        c = dc.Cleaner(dry_run=True, aggressive=False)
        with mock.patch.object(dc, 'deploy_active', return_value=''), \
                mock.patch.object(dc, 'run', return_value=mock.Mock(stdout='')):
            c.deploy_artifacts(NOW)
        self.assertTrue((path / 'fixture/auths/a.json').exists())
        self.assertTrue(any(a['category'] == 'release-fixture' for a in c.actions))


class Scratch(unittest.TestCase):
    def test_pattern_matches_caches_only(self):
        yes = ('review-b-gocache', 'review-b-gomodcache', 'go-build749746733', 'npm-cache', 'pip-cache',
               'node-compile-cache', 'pytest-of-levi', 'TestArchiveRetentionRotationRestartAndStableCursor1923349530')
        no = ('upstream-watch', 'idle-deploy', 'retained', 'gates-20261115.log', 'cliproxy-client-setup-venv',
              'claude-code-destination', 'go-build', 'TestNotes.md')
        for name in yes:
            self.assertTrue(dc.SCRATCH.search(name), name)
        for name in no:
            self.assertFalse(dc.SCRATCH.search(name), name)

    def test_leftover_pattern_never_matches_production(self):
        self.assertFalse(dc.LEFTOVER.match('cli-proxy-api'))
        self.assertTrue(dc.LEFTOVER.match('cli-proxy-api-rollback-e0abf09c'))
        self.assertTrue(dc.LEFTOVER.match('cli-proxy-api-candidate-74f51a9f'))
        self.assertFalse(dc.LEFTOVER.match('cliproxy-text-archive'))


class Busy(unittest.TestCase):
    def test_detection_uses_program_name_not_arguments(self):
        shell = [('bash', ['/bin/bash', '-c', 'pgrep go build docker build npm'])]
        for kind in ('go', 'docker-build', 'npm', 'apt'):
            self.assertFalse(dc.busy(kind, shell), kind)
        self.assertTrue(dc.busy('go', [('compile', ['/x/pkg/tool/linux_amd64/compile'])]))
        self.assertTrue(dc.busy('docker-build', [('docker', ['docker', 'build', '-t', 'x', '.'])]))
        self.assertFalse(dc.busy('docker-build', [('docker', ['docker', 'ps'])]))
        self.assertTrue(dc.busy('npm', [('node', ['node', '/usr/lib/node_modules/npm/bin/npm-cli.js'])]))


class Age(unittest.TestCase):
    def test_docker_timestamps(self):
        now = time.time()
        iso = time.strftime('%Y-%m-%dT%H:%M:%S', time.gmtime(now - 3 * dc.DAY)) + '.123456789Z'
        self.assertAlmostEqual(dc.age_seconds(iso, now), 3 * dc.DAY, delta=2)
        local = time.strftime('%Y-%m-%d %H:%M:%S %z %Z', time.localtime(now - 2 * dc.DAY))
        self.assertAlmostEqual(dc.age_seconds(local, now), 2 * dc.DAY, delta=2)
        self.assertEqual(dc.age_seconds('garbage', now), 0)


if __name__ == '__main__':
    unittest.main()
