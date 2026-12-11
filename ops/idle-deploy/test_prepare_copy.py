"""Fixture copy limits: only the policy state scales with its size."""
import os
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

import prepare


class TreeBytesTests(unittest.TestCase):
    def test_counts_regular_files_only(self):
        with tempfile.TemporaryDirectory() as d:
            root = Path(d)
            (root / 'a').write_bytes(b'x' * 1000)
            (root / 'sub').mkdir()
            (root / 'sub' / 'b').write_bytes(b'y' * 24)
            os.symlink(root / 'a', root / 'link')
            self.assertEqual(prepare.tree_bytes(root), 1024)

    def test_skips_files_that_vanish_during_the_walk(self):
        with tempfile.TemporaryDirectory() as d:
            root = Path(d)
            (root / 'keep').write_bytes(b'x' * 10)
            (root / 'gone').write_bytes(b'y' * 99)
            real = os.lstat

            def lstat(path, *args, **kwargs):
                if str(path).endswith('gone'):
                    raise FileNotFoundError(path)
                return real(path, *args, **kwargs)

            with patch('prepare.os.lstat', side_effect=lstat):
                self.assertEqual(prepare.tree_bytes(root), 10)

    def test_stops_at_the_limit(self):
        with tempfile.TemporaryDirectory() as d:
            root = Path(d)
            for i in range(5):
                (root / str(i)).write_bytes(b'x' * 100)
            self.assertEqual(prepare.tree_bytes(root, limit=150), 200)

    def test_gives_up_after_the_deadline(self):
        with tempfile.TemporaryDirectory() as d:
            (Path(d) / 'a').write_bytes(b'x')
            self.assertIsNone(prepare.tree_bytes(Path(d), deadline=0))

    def test_deadline_applies_to_directories_without_files(self):
        # A walk through empty directories that outlasts its deadline must not
        # pass for a small tree: copy_timeout then takes the cap.
        clock = iter(range(0, 1000, 10))
        walk = [(f'/state/{i}', [], []) for i in range(4)]
        with patch('prepare.os.walk', return_value=walk), patch('prepare.time.monotonic', side_effect=lambda: next(clock)):
            self.assertIsNone(prepare.tree_bytes(Path('/state'), deadline=30))
        clock = iter(range(0, 1000, 10))
        with patch('prepare.os.walk', return_value=walk), patch('prepare.time.monotonic', side_effect=lambda: next(clock)):
            self.assertEqual(prepare.copy_timeout(Path('/state')), prepare.COPY_MAX_SECONDS)

    def test_missing_tree_counts_as_empty(self):
        self.assertEqual(prepare.tree_bytes(Path('/nonexistent/fixture/source')), 0)


class CopyTimeoutTests(unittest.TestCase):
    def timeout(self, size):
        with patch('prepare.tree_bytes', return_value=size):
            return prepare.copy_timeout(Path('/x'))

    def test_small_state_keeps_the_old_floor(self):
        self.assertEqual(self.timeout(10 * 1024 * 1024), prepare.COPY_FLOOR_SECONDS)

    def test_scales_with_size(self):
        # 1.6 GiB at 4 MiB/s plus the 60 s base.
        self.assertEqual(self.timeout(int(1.6 * 1024 ** 3)), 469)

    def test_is_capped(self):
        self.assertEqual(self.timeout(100 * 1024 ** 3), prepare.COPY_MAX_SECONDS)

    def test_a_slow_walk_falls_back_to_the_cap(self):
        self.assertEqual(self.timeout(None), prepare.COPY_MAX_SECONDS)


class CopySourcesTests(unittest.TestCase):
    def test_only_the_policy_state_copy_and_flush_scale(self):
        with tempfile.TemporaryDirectory() as src, tempfile.TemporaryDirectory() as dst:
            (Path(src) / 'config.yaml').write_text('x: 1\n')
            calls = []
            with patch('prepare.ROOT', Path(src)), patch('prepare.copy_timeout', return_value=437) as sized, \
                    patch('prepare.run', side_effect=lambda args, timeout=None: calls.append((args[0], args[-1], timeout))):
                prepare.copy_sources(Path(dst))
            sized.assert_called_once_with(Path(src) / 'account-policy-state')
            limits = {(cmd, Path(target).name): timeout for cmd, target, timeout in calls}
            self.assertEqual(limits, {
                ('rsync', 'account-policy-state'): 437,
                ('rsync', 'auths'): prepare.COPY_FLOOR_SECONDS,
                ('rsync', 'plugins'): prepare.COPY_FLOOR_SECONDS,
                ('rsync', 'static'): prepare.COPY_FLOOR_SECONDS,
                ('sync', 'account-policy-state'): 437,
            })
            self.assertTrue((Path(dst) / 'config.yaml').is_file())
            self.assertTrue((Path(dst) / 'logs').is_dir())


if __name__ == '__main__':
    unittest.main()
