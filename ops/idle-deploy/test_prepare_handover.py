import tempfile
import unittest
from pathlib import Path
from unittest import mock

import prepare


class HandoverStopTest(unittest.TestCase):
    def test_runs_original_on_original_config_then_stops_it_cleanly(self):
        with tempfile.TemporaryDirectory() as d:
            fixture = Path(d)
            (fixture / prepare.STATE_SOURCE).mkdir()
            (fixture / 'config.yaml').write_bytes(b'staged')
            calls, created = [], []

            def create(fx, name, image):
                calls.append(('create', name, image, (fx / 'config.yaml').read_bytes()))
                return 'cid'

            def start(c, commit, limit):
                calls.append(('start', c, commit, limit))
                return 41.2345, {}

            def halt(c, state):
                calls.append(('stop', c, state))
                return 2.0

            with mock.patch.object(prepare, 'writers') as writers, mock.patch.object(prepare, 'preserve_owners') as preserve, \
                    mock.patch.object(prepare, 'run', side_effect=lambda args, timeout: calls.append(tuple(args[:2]))):
                seconds = prepare.handover_stop(fixture, 'n-handover', 'old-image', 'a' * 40, {'x': 1}, created, b'original',
                                                create=create, start=start, halt=halt)
            self.assertEqual(seconds, 41.234)
            self.assertEqual(created, ['cid'])
            self.assertEqual([c[0] for c in calls], ['create', 'start', 'sync', 'stop'])
            self.assertEqual(calls[0], ('create', 'n-handover', 'old-image', b'original'))
            self.assertEqual(calls[1], ('start', 'cid', 'a' * 40, prepare.HANDOVER_LIMIT_SECONDS))
            writers.assert_called_once_with(fixture / prepare.STATE_SOURCE, True)
            preserve.assert_called_once_with({'x': 1}, fixture / prepare.STATE_SOURCE)

    def test_failed_start_still_registers_container_for_cleanup(self):
        with tempfile.TemporaryDirectory() as d:
            fixture = Path(d)
            (fixture / 'config.yaml').write_bytes(b'')
            created = []

            def start(c, commit, limit):
                raise RuntimeError('isolated startup exceeded budget; automatic deployment is blocked')

            with self.assertRaises(RuntimeError):
                prepare.handover_stop(fixture, 'n', 'img', 'a' * 40, {}, created, b'cfg',
                                      create=lambda *a: 'cid', start=start, halt=lambda *a: 0)
            self.assertEqual(created, ['cid'])


if __name__ == '__main__':
    unittest.main()
