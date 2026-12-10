"""Lab-free tests for etcd authority reads during a host IO stall."""
import base64
import json
import os
import subprocess
import unittest
from unittest import mock

# drill reads the lab environment at import; these placeholders never reach a command.
PLACEHOLDERS = {"LAB": "/nonexistent-lab", "NODE_A_IP": "192.0.2.1", "NODE_B_IP": "192.0.2.2",
                "LAB_KUBECONFIG": "unused", "LAB_KUBE_CONTEXT": "unused", "ETCD_CA": "unused",
                "ETCD_CLIENT_CERT": "unused", "ETCD_CLIENT_KEY": "unused", "ETCD_HOST_ENDPOINTS": "unused"}
with mock.patch.dict(os.environ, {k: os.environ.get(k, v) for k, v in PLACEHOLDERS.items()}):
    import drill
    import labwatch

ENTRY = {"holder": "a"}
REPLY = json.dumps({"header": {"revision": 42}, "kvs": [{
    "value": base64.b64encode(json.dumps(ENTRY).encode()).decode(), "create_revision": 7,
    "mod_revision": 9, "lease": 5}]})


def stall(*args, **kwargs):
    raise subprocess.TimeoutExpired("etcdctl", 8)


class AuthorityTimeoutTests(unittest.TestCase):
    def test_timeout_is_retried(self):
        replies = iter([stall, lambda *a, **k: REPLY])
        with mock.patch.object(drill, "run", side_effect=lambda *a, **k: next(replies)(*a, **k)), \
                mock.patch.object(drill.time, "sleep"):
            got = drill.authority()
        # The incarnation is the key's mod revision on both builds; the create revision stays as evidence.
        self.assertEqual(got, {"revision": 42, "entry": {"holder": "a", "incarnation": 9, "mod_revision": 9,
                                                          "create_revision": 7, "lease": 5}})

    def test_timeout_after_retry_window_raises(self):
        clock = iter([0, 25])
        with mock.patch.object(drill, "run", side_effect=stall), \
                mock.patch.object(drill.time, "monotonic", side_effect=lambda: next(clock)):
            with self.assertRaises(subprocess.TimeoutExpired):
                drill.authority()

    def test_settled_topology_reports_timeout(self):
        with mock.patch.object(labwatch, "final_state", side_effect=stall):
            state, problems = labwatch.settled_topology(0)
        self.assertIsNone(state)
        self.assertEqual(len(problems), 1)
        self.assertIn("Final state unreadable", problems[0])

    def test_authority_poller_survives_timeout(self):
        ev = object.__new__(labwatch.Evidence)
        ev.stop, ev.authority, ev.errors = labwatch.threading.Event(), [], []

        def read():
            if ev.errors:
                ev.stop.set()
                return {"revision": 42, "entry": None}
            stall()

        with mock.patch.object(labwatch.lab, "authority", side_effect=read):
            ev.poll_authority(0)
        self.assertEqual(len(ev.errors), 1)
        self.assertIn("timed out", ev.errors[0])
        self.assertEqual(len(ev.authority), 1)


if __name__ == "__main__":
    unittest.main()
