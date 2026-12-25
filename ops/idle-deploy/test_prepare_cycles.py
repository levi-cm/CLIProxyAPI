"""A failed fixture rehearsal stops and verifies its worker and watchdog, clears
its admission rules, and only then removes containers; problems stay visible
next to the original error."""
import itertools
import subprocess
import tempfile
import unittest
from pathlib import Path
from unittest.mock import MagicMock, patch

import main
import prepare


class FixtureCycleCleanupTests(unittest.TestCase):
    def setUp(self):
        self.startup_limits = []

    def run_cycles(self, fail_startup=False, stop_timeout=False, verify_timeout=False, still_active=None,
                   gate_error=None, old_running=False, rm_fails=(), inspect_timeout=False, rm_timeout=False,
                   cycle_kwargs=None):
        calls = []
        state = {}
        manifests = []
        real_atomic = prepare.atomic

        def record_atomic(path, value):
            if Path(path).name == 'release.json':
                manifests.append(value)
            return real_atomic(path, value)

        def fake_run(args, timeout=8, check=True):
            args = [str(a) for a in args]
            calls.append(args)
            if args[:2] == ['systemctl', 'stop'] and stop_timeout:
                raise subprocess.TimeoutExpired(args, timeout)
            if args[:2] == ['systemctl', 'is-active']:
                if verify_timeout:
                    raise subprocess.TimeoutExpired(args, timeout)
                return '\n'.join('active' if u == still_active else 'inactive' for u in args[2:]).encode()
            if args[:3] == ['docker', 'ps', '-a']:
                cid = next(a for a in args if a.startswith('id=')).removeprefix('id=')
                return state.get(cid, '').encode()
            if args[:3] == ['docker', 'inspect', '--format']:
                if inspect_timeout:
                    raise subprocess.TimeoutExpired(args, timeout)
                return b'4242\n'
            if args[:3] == ['docker', 'rm', '-f'] and args[3] not in rm_fails:
                state.pop(args[3], None)
            if args[:3] == ['docker', 'rm', '-f'] and rm_timeout:
                raise subprocess.TimeoutExpired(args, timeout)
            return b''

        def fake_container(*a, **k):
            cid = 'container-%d' % len(state)
            state[cid] = 'running' if old_running and cid == 'container-0' else 'exited'
            return cid

        def fake_startup(container, commit, limit=16):
            self.startup_limits.append(limit)
            if fail_startup:
                raise RuntimeError('isolated startup exceeded budget; automatic deployment is blocked')
            return 1.0, {}

        def fake_gates(label, ports, pid, host_ports):
            gate = MagicMock()

            def disable(namespace=True):
                calls.append(['gates.disable', label, str(pid), 'namespace' if namespace else 'host-only'])
                if gate_error:
                    raise RuntimeError(gate_error)
            gate.disable.side_effect = disable
            return gate

        writes = []
        with tempfile.TemporaryDirectory() as d:
            directory, fixture = Path(d) / 'release', Path(d) / 'fixture'
            directory.mkdir()
            fixture.mkdir()
            (directory / 'env.before').write_text('X=1\n')
            (fixture / 'config.yaml').write_text('port: 8317\n')
            with patch('prepare.run', side_effect=fake_run), \
                    patch('prepare.Gates', side_effect=fake_gates), \
                    patch('prepare.write_in_place', side_effect=lambda path, raw: writes.append(raw)), \
                    patch('prepare.fixture_container', side_effect=fake_container), \
                    patch('prepare.startup', side_effect=fake_startup), \
                    patch('prepare.inspect', return_value={'State': {'Pid': 41}}), \
                    patch('prepare.time.monotonic', side_effect=itertools.count(0, 50)), \
                    patch('prepare.time.sleep') as sleep, \
                    patch('prepare.atomic', side_effect=record_atomic), \
                    patch('sys.stderr'):
                with self.assertRaises(RuntimeError) as raised:
                    prepare.full_cycles(directory, fixture, 'tok', 'img', 'c' * 40, 'old-img', 'o' * 40, original=b'original\n',
                                        **(cycle_kwargs or {}))
        self.manifests, self.sleeps = manifests, sleep.call_count
        error = raised.exception
        notes = getattr(error, '__notes__', [])
        return calls, str(error), notes[0] if notes else '', writes, state

    @staticmethod
    def index(calls, prefix):
        return [i for i, c in enumerate(calls) if c[:len(prefix)] == prefix]

    def test_old_router_start_uses_given_startup_limit(self):
        self.startup_limits = []
        self.run_cycles()
        self.assertEqual(self.startup_limits, [16])
        self.startup_limits = []
        self.run_cycles(cycle_kwargs={'candidate_budget': 55, 'interruption_limit': 80, 'startup_limit': 45})
        self.assertEqual(self.startup_limits, [45])

    def test_interrupt_window_reaches_manifest_and_deadline(self):
        # The fake clock advances 50s per read: the fixed 35s deadline (15s + 20s)
        # polls zero times, an interrupt window of 55s (75s deadline) polls once.
        _, error, _, _, _ = self.run_cycles()
        self.assertIn('fixture cutover/watchdog cycle exceeded budget', error)
        self.assertEqual(self.manifests[0]['fixture_candidate_budget'], 15)
        idle_sleeps = self.sleeps
        _, error, _, _, _ = self.run_cycles(cycle_kwargs={'candidate_budget': 55, 'interruption_limit': 80})
        self.assertIn('fixture cutover/watchdog cycle exceeded budget', error)
        self.assertEqual(self.manifests[0]['fixture_candidate_budget'], 55)
        self.assertEqual(self.sleeps - idle_sleeps, 1)

    def test_a_recovering_original_gets_the_real_rollback_wait(self):
        self.run_cycles()
        self.assertEqual(self.manifests[0]['timing'], {'rollback': 8})
        self.run_cycles(cycle_kwargs={'rollback_wait': 31})
        self.assertEqual(self.manifests[0]['timing'], {'rollback': 8, 'rollback_wait': 31})

    def test_units_stopped_and_verified_then_rules_then_config_and_containers(self):
        calls, error, note, writes, state = self.run_cycles()
        self.assertIn('fixture cutover/watchdog cycle exceeded budget', error)
        self.assertEqual(note, '')
        stops = self.index(calls, ['systemctl', 'stop'])
        self.assertEqual([calls[i][2:] for i in stops], [
            ['cliproxy-idle-fixture-worker-toks'],
            ['cliproxy-idle-watchdog-toks.timer', 'cliproxy-idle-watchdog-toks.service'],
        ])
        checks = self.index(calls, ['systemctl', 'is-active'])
        self.assertEqual(len(checks), 2)
        self.assertTrue(stops[0] < checks[0] < stops[1] < checks[1])
        gate = self.index(calls, ['gates.disable'])
        self.assertEqual([calls[i] for i in gate], [['gates.disable', 'toks', '0', 'host-only']])
        removals = self.index(calls, ['docker', 'rm', '-f'])
        self.assertEqual(len(removals), 2)
        self.assertLess(checks[1], gate[0])
        self.assertLess(gate[0], min(removals))
        self.assertEqual(writes, [b'original\n', b'original\n'])
        self.assertEqual(state, {})

    def test_running_original_is_cleaned_through_its_current_pid(self):
        calls, _, note, _, _ = self.run_cycles(old_running=True)
        self.assertEqual(note, '')
        self.assertEqual([c for c in calls if c[0] == 'gates.disable'], [['gates.disable', 'toks', '4242', 'namespace']])

    def test_stop_timeout_is_verified_and_reported_next_to_the_error(self):
        calls, error, note, writes, state = self.run_cycles(stop_timeout=True)
        self.assertIn('fixture cutover/watchdog cycle exceeded budget', error)
        self.assertIn('stopping cliproxy-idle-fixture-worker-toks failed: TimeoutExpired', note)
        # The units settled despite the timeout: cleanup completes.
        self.assertEqual(len(self.index(calls, ['systemctl', 'is-active'])), 2)
        self.assertEqual(len(self.index(calls, ['gates.disable'])), 1)
        self.assertEqual(state, {})
        self.assertEqual(len(writes), 2)

    def test_unverifiable_units_keep_rules_config_and_containers(self):
        calls, error, note, writes, state = self.run_cycles(stop_timeout=True, verify_timeout=True)
        self.assertIn('fixture cutover/watchdog cycle exceeded budget', error)
        self.assertIn('could not verify cliproxy-idle-fixture-worker-toks', note)
        self.assertIn('fixture config not restored', note)
        self.assertFalse(self.index(calls, ['gates.disable']), calls)
        self.assertFalse(self.index(calls, ['docker', 'rm', '-f']), calls)
        self.assertEqual(writes, [b'original\n'])
        self.assertEqual(set(state), {'container-0', 'container-1'})

    def test_unit_still_active_keeps_rules_config_and_containers(self):
        calls, _, note, writes, state = self.run_cycles(still_active='cliproxy-idle-watchdog-toks.service')
        self.assertIn('cliproxy-idle-watchdog-toks.service is still active', note)
        self.assertIn('toks admission rules left in place', note)
        self.assertIn('kept fixture container container-0', note)
        self.assertFalse(self.index(calls, ['gates.disable']), calls)
        self.assertFalse(self.index(calls, ['docker', 'rm', '-f']), calls)
        self.assertEqual(writes, [b'original\n'])

    def test_rule_cleanup_failure_is_reported_and_containers_removed(self):
        _, _, note, _, state = self.run_cycles(gate_error='admission cleanup incomplete')
        self.assertIn('toks admission rules: admission cleanup incomplete', note)
        self.assertEqual(state, {})

    def test_container_left_after_removal_is_reported(self):
        _, error, note, _, state = self.run_cycles(rm_fails=('container-1',))
        self.assertIn('fixture cutover/watchdog cycle exceeded budget', error)
        self.assertIn('fixture container container-1 was not removed', note)
        self.assertEqual(set(state), {'container-1'})

    def test_failed_pid_lookup_still_cleans_host_rules(self):
        calls, _, note, _, state = self.run_cycles(old_running=True, inspect_timeout=True)
        self.assertIn('toks namespace admission rules not checked: TimeoutExpired', note)
        self.assertEqual([c for c in calls if c[0] == 'gates.disable'], [['gates.disable', 'toks', '0', 'host-only']])
        self.assertEqual(state, {})

    def test_removal_timeout_is_decided_by_the_container_state(self):
        _, _, note, _, state = self.run_cycles(rm_timeout=True)
        self.assertEqual(note, '')
        self.assertEqual(state, {})
        _, _, note, _, state = self.run_cycles(rm_timeout=True, rm_fails=('container-1',))
        self.assertIn('fixture container container-1 was not removed', note)
        self.assertEqual(set(state), {'container-1'})

    def test_failure_before_any_worker_touches_no_units(self):
        calls, error, note, writes, state = self.run_cycles(fail_startup=True)
        self.assertIn('isolated startup exceeded budget', error)
        self.assertEqual(note, '')
        self.assertFalse(self.index(calls, ['systemctl']), calls)
        self.assertFalse(self.index(calls, ['gates.disable']), calls)
        self.assertEqual(state, {})


class GateCleanupTests(unittest.TestCase):
    def test_ipv4_listing_failure_still_cleans_ipv6(self):
        import gates
        listed = []

        def fake_run(args, timeout=8, check=True):
            listed.append(args[0])
            if args[0] == 'iptables':
                raise OSError('iptables unavailable')
            return b''

        absent = subprocess.CompletedProcess([], 1)
        with patch('gates.run', side_effect=fake_run), patch('gates.subprocess.run', return_value=absent) as checks:
            with self.assertRaises(RuntimeError):
                gates.Gates('toks', [8317], 0, [40000]).disable(namespace=False)
        self.assertEqual(listed, ['iptables', 'ip6tables'])
        self.assertTrue(any(c.args[0][0] == 'ip6tables' for c in checks.call_args_list))


class FixtureAlertTests(unittest.TestCase):
    def published(self, manifest):
        with patch('main.publish') as publish:
            main.outcome(manifest, 'rollback_failed_retrying', alert=main.ALERT)
        return publish.call_args[0][2]

    def test_fixture_rescue_never_claims_production_is_down(self):
        status = self.published({'fixture_repo': '/tmp/fixture'})
        self.assertNotIn('PRODUCTION MAY BE DOWN', status['alert'])
        self.assertIn('production is not affected', status['alert'])
        self.assertTrue(status['fixture'])

    def test_production_alert_unchanged(self):
        status = self.published({'token': 'release'})
        self.assertEqual(status['alert'], main.ALERT)
        self.assertNotIn('fixture', status)


if __name__ == '__main__':
    unittest.main()
