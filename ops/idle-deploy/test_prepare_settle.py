import tempfile
import unittest
from pathlib import Path

import prepare


class Clock:
    def __init__(self):
        self.now = 0.0

    def __call__(self):
        return self.now

    def sleep(self, seconds):
        self.now += seconds


class SettleTest(unittest.TestCase):
    def state(self, directory):
        state = Path(directory) / 'state'
        (state / 'sub').mkdir(parents=True)
        (state / 'sub' / 'a.bin').write_bytes(b'x' * 10)
        return state

    def test_returns_once_pressure_is_low(self):
        with tempfile.TemporaryDirectory() as d:
            clock = Clock()
            values = iter([50.0, 30.0, 4.0])
            prepare.settle_fixture_state(self.state(d), pressure=lambda: next(values), sleep=clock.sleep, clock=clock)
            self.assertEqual(clock.now, 4)

    def test_bounded_when_pressure_stays_high(self):
        with tempfile.TemporaryDirectory() as d:
            clock = Clock()
            prepare.settle_fixture_state(self.state(d), deadline_seconds=10, pressure=lambda: 90.0, sleep=clock.sleep, clock=clock)
            self.assertLessEqual(clock.now, 12)

    def test_unreadable_pressure_does_not_wait(self):
        with tempfile.TemporaryDirectory() as d:
            clock = Clock()
            prepare.settle_fixture_state(self.state(d), pressure=lambda: None, sleep=clock.sleep, clock=clock)
            self.assertEqual(clock.now, 0)

    def test_parses_pressure_file(self):
        with tempfile.TemporaryDirectory() as d:
            p = Path(d) / 'io'
            p.write_text('some avg10=12.50 avg60=1.00 avg300=0.00 total=1\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=1\n')
            self.assertEqual(prepare.io_pressure_avg10(str(p)), 12.5)
            self.assertIsNone(prepare.io_pressure_avg10(str(Path(d) / 'missing')))


if __name__ == '__main__':
    unittest.main()
