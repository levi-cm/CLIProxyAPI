"""Lab-free tests for soak.py: violation hold, phase tracking, traffic log and dry run."""
import contextlib
import csv
import io
from pathlib import Path
import sys
import tempfile
from types import SimpleNamespace
import unittest
from unittest import mock

import soak


class StubSoak:
    def __init__(self):
        self.messages = []

    def check_safety(self, errors, where):
        soak.Soak.check_safety(self, errors, where)

    def violation(self, message):
        soak.HOLD.set()
        self.messages.append(message)


class HoldTests(unittest.TestCase):
    def setUp(self):
        soak.HOLD.clear()
        self.calls = []
        self.lab = SimpleNamespace(
            verify=lambda result, *a: result["errors"].append("One status sampling round observed two valid writers"),
            restore_a=lambda: self.calls.append("restore"),
            recreate_crashed_pod=lambda pod: self.calls.append(pod))
        self.fix1 = SimpleNamespace(verify_fence=lambda result, *a: result["errors"].append("Recovery exceeded 3 s"))
        self.patch = mock.patch.multiple(soak, lab=self.lab, fix1=self.fix1)
        self.patch.start()
        self.stub = StubSoak()
        soak.install_hold(self.stub)

    def tearDown(self):
        self.patch.stop()
        soak.HOLD.clear()

    def test_target_miss_does_not_hold(self):
        self.fix1.verify_fence({"fault": "pod-delete", "errors": []})
        self.lab.restore_a()
        self.assertFalse(soak.HOLD.is_set())
        self.assertEqual(self.calls, ["restore"])

    def test_safety_error_holds_and_blocks_restores(self):
        result = {"fault": "proxy-crash", "errors": ["Recovery exceeded 2 s"]}
        self.lab.verify(result, None, None, [], [], [])
        self.assertTrue(soak.HOLD.is_set())
        # Only errors the verifier added are judged; the earlier target miss is not repeated.
        self.assertEqual(self.stub.messages, ["proxy-crash: One status sampling round observed two valid writers"])
        with self.assertRaisesRegex(RuntimeError, "Lab held"):
            self.lab.restore_a()
        with self.assertRaisesRegex(RuntimeError, "Lab held"):
            self.lab.recreate_crashed_pod("cliproxy-a-0")
        self.assertEqual(self.calls, [])


class PhaseTests(unittest.TestCase):
    def test_touched_covers_the_whole_interval(self):
        phase = soak.Phase()
        self.assertFalse(phase.take_touched())
        phase.begin("proxy-crash")
        self.assertEqual(phase.snapshot(), ("proxy-crash", 1))
        self.assertTrue(phase.take_touched())
        phase.end()
        self.assertEqual(phase.snapshot(), (None, 2))
        self.assertTrue(phase.take_touched())  # the fault was still running during this interval
        self.assertFalse(phase.take_touched())


class TrafficTests(unittest.TestCase):
    def test_rows_and_tally(self):
        with tempfile.TemporaryDirectory() as folder:
            path = Path(folder) / "traffic.csv"
            traffic = soak.Traffic(path)
            traffic.add("chat", True, 200, soak.boottime_ns(), "a")
            traffic.add("websocket", False, 0, soak.boottime_ns())
            self.assertEqual(traffic.drain(), {"ok": 1, "failed": 1, "by_kind": {"chat": [1, 0], "websocket": [0, 1]}})
            traffic.close()
            traffic.add("chat", True, 200, soak.boottime_ns(), "b")  # after close: counted, not written
            with path.open(newline="") as file:
                rows = list(csv.DictReader(file))
        self.assertEqual([(r["kind"], r["ok"], r["backend"]) for r in rows], [("chat", "1", "a"), ("websocket", "0", "")])


class FaultStepTests(unittest.TestCase):
    """One scheduled fault through Soak.fault() with a stub lab: recording, findings and the unclean stop."""

    def setUp(self):
        soak.HOLD.clear()
        self.folder = tempfile.TemporaryDirectory()
        self.result = {}
        stub_lab = SimpleNamespace(SITES={"a": "10.232.44.4", "b": "10.232.44.5"}, FAULTS={"proxy-crash": 2},
                                   trial=lambda fault, folder: (dict(self.result), False))
        env = {"LAB_CLIENT_KEY": "client", "ETCD_CA": "ca", "ETCD_CLIENT_CERT": "cert", "ETCD_CLIENT_KEY": "key",
               "ETCD_HOST_ENDPOINTS": "https://127.0.0.1:1,https://127.0.0.1:2,https://127.0.0.1:3"}
        context = SimpleNamespace(load_cert_chain=lambda *a: None)
        self.patches = [mock.patch.dict(soak.os.environ, env),
                        mock.patch.object(soak, "lab", stub_lab),
                        mock.patch.object(soak.ssl, "create_default_context", lambda cafile=None: context),
                        mock.patch.object(soak.Soak, "topology", lambda self, maximum: []),
                        mock.patch.object(soak.Soak, "summary", lambda self: None)]
        for patch in self.patches:
            patch.start()
        args = SimpleNamespace(duration="1h", fault_interval="10m", seed=1, sample_interval=30, pace=0.5,
                               faults=["proxy-crash"])
        self.soak = soak.Soak(args, [], Path(self.folder.name))
        self.soak.started_mono = soak.time.monotonic()
        self.item = {"index": 1, "fault": "proxy-crash", "at_s": 0}

    def tearDown(self):
        self.soak.traffic.close()
        self.soak.journal.close()
        for patch in reversed(self.patches):
            patch.stop()
        self.folder.cleanup()
        soak.HOLD.clear()

    def faults(self):
        return [r for r in self.soak.records if r["type"] == "fault"]

    def test_target_miss_is_a_finding_and_the_soak_goes_on(self):
        self.result.update(fault="proxy-crash", errors=["Recovery exceeded 2 s"], clean=True, gap_s=2.4)
        with contextlib.redirect_stdout(io.StringIO()):
            self.soak.fault(self.item)
        [entry] = self.faults()
        self.assertEqual((entry["classification"], entry["gap_s"], entry["clean"]), ("target", 2.4, True))
        self.assertEqual(self.soak.findings, 1)
        self.assertFalse(soak.HOLD.is_set())

    def test_unclean_fault_stops_the_soak_after_recording(self):
        self.result.update(fault="proxy-crash", errors=["Cleanup failed: A did not serve"], clean=False)
        with self.assertRaisesRegex(RuntimeError, "left the lab unclean"), contextlib.redirect_stdout(io.StringIO()):
            self.soak.fault(self.item)
        [entry] = self.faults()
        self.assertFalse(entry["clean"])
        self.assertFalse(soak.HOLD.is_set())


class DryRunTests(unittest.TestCase):
    def test_prints_schedule_without_lab(self):
        argv = ["soak.py", "--dry-run", "--duration", "1h", "--fault-interval", "10m", "--seed", "5",
                "--faults", "etcd-voter-stop,handover"]
        output = io.StringIO()
        with mock.patch.object(sys, "argv", argv), contextlib.redirect_stdout(output):
            self.assertEqual(soak.main(), 0)
        text = output.getvalue()
        self.assertIn("seed 5", text)
        expected = len(soak.se.build_schedule(5, 3600, 600, ("etcd-voter-stop", "handover")))
        self.assertIn(f"{expected} faults", text)
        self.assertIn("fault.sh stop cliproxy-lab-etcd-", text)
        self.assertNotIn("proxy-crash", text)
        self.assertIsNone(soak.lab)

    def test_rejects_unknown_fault(self):
        argv = ["soak.py", "--dry-run", "--faults", "proxy-crash,meteor"]
        with mock.patch.object(sys, "argv", argv), contextlib.redirect_stderr(io.StringIO()):
            with self.assertRaises(SystemExit):
                soak.main()


if __name__ == "__main__":
    unittest.main()
