"""Lab-free tests for the drill verifier's authority history checks."""
import importlib
import json
import os
from types import SimpleNamespace
import unittest
from unittest import mock

# drill reads the lab environment at import; these placeholders never reach a command.
PLACEHOLDERS = {"LAB": "/nonexistent-lab", "NODE_A_IP": "192.0.2.1", "NODE_B_IP": "192.0.2.2",
                "LAB_KUBECONFIG": "unused", "LAB_KUBE_CONTEXT": "unused", "ETCD_CA": "unused",
                "ETCD_CLIENT_CERT": "unused", "ETCD_CLIENT_KEY": "unused", "ETCD_HOST_ENDPOINTS": "unused",
                "LAB_CLIENT_KEY": "unused"}
with mock.patch.dict(os.environ, {k: os.environ.get(k, v) for k, v in PLACEHOLDERS.items()}):
    import drill
    fix1 = importlib.import_module("fix1-drill")


def heartbeat(holder, revision):
    # A heartbeat-build takeover overwrites the key, so its create revision stays old.
    return {"holder": holder, "incarnation": revision, "mod_revision": revision, "create_revision": 3, "lease": 0}


def leased(holder, revision):
    return {"holder": holder, "incarnation": revision, "mod_revision": revision,
            "create_revision": revision, "lease": 7000 + revision}


def history_errors(fault, entries, attempt_id=None, retire_handover=None):
    result = {"fault": fault, "errors": [], "boottime_offset_ns": 0}
    if attempt_id:
        result["attempt_id"] = attempt_id
    if retire_handover:
        result["retire_handover"] = retire_handover
    rows = [{"revision": 100 + i, "entry": entry} for i, entry in enumerate(entries)]
    snapshot = {"epoch": 1, "by_source_ip": {}}
    drill.verify(result, snapshot, snapshot, rows, [], [])
    return [e for e in result["errors"] if e.startswith("etcd history")]


class AuthorityBuildTests(unittest.TestCase):
    def test_builds(self):
        self.assertEqual(drill.authority_build([heartbeat("a", 10), None, heartbeat("b", 20)]), "heartbeat")
        self.assertEqual(drill.authority_build([leased("a", 10), None, leased("b", 20)]), "lease")
        self.assertEqual(drill.authority_build([leased("a", 10), heartbeat("b", 20)]), "mixed")
        self.assertEqual(drill.authority_build([heartbeat("a", 10), None, leased("b", 20)]), "mixed")

    def test_leased_overwrite_is_not_a_lease_build(self):
        # A lease build creates the key on every acquisition, so a leased key with an
        # older create revision was overwritten by something else.
        entry = leased("b", 20)
        entry["create_revision"] = 3
        self.assertEqual(drill.authority_build([leased("a", 10), entry]), "mixed")


class HistoryExpectationTests(unittest.TestCase):
    def test_heartbeat_takeover_overwrites(self):
        for fault in ("proxy-crash", "proxy-hang", "node-pause", "node-isolate", "pod-delete", "agent-loss"):
            with self.subTest(fault=fault):
                self.assertEqual(history_errors(fault, [heartbeat("a", 10), heartbeat("b", 20)]), [])
                self.assertTrue(history_errors(fault, [heartbeat("a", 10), None, heartbeat("b", 20)]))

    def test_heartbeat_handover_deletes(self):
        # Both drill scripts record the handover attempt, including the WebSocket drills.
        for fault in ("handover", "websocket-idle"):
            with self.subTest(fault=fault):
                self.assertEqual(history_errors(fault, [heartbeat("a", 10), None, heartbeat("b", 20)], "h1"), [])
                self.assertTrue(history_errors(fault, [heartbeat("a", 10), heartbeat("b", 20)], "h1"))

    def test_committed_retire_handover_deletes(self):
        # A pod's preStop retire hands authority over first; only a committed one deletes the key.
        entries = {"overwrite": [heartbeat("a", 10), heartbeat("b", 20)],
                   "delete": [heartbeat("a", 10), None, heartbeat("b", 20)]}
        self.assertEqual(history_errors("pod-delete", entries["delete"], retire_handover="committed"), [])
        self.assertTrue(history_errors("pod-delete", entries["overwrite"], retire_handover="committed"))
        for outcome in ("skipped", "failed", "timeout", "unreported"):
            with self.subTest(outcome=outcome):
                self.assertEqual(history_errors("pod-delete", entries["overwrite"], retire_handover=outcome), [])
                self.assertTrue(history_errors("pod-delete", entries["delete"], retire_handover=outcome))

    def test_lease_build_always_deletes(self):
        self.assertEqual(history_errors("node-pause", [leased("a", 10), None, leased("b", 20)]), [])
        self.assertEqual(history_errors("handover", [leased("a", 10), None, leased("b", 20)], "h1"), [])
        self.assertTrue(history_errors("node-pause", [leased("a", 10), leased("b", 20)]))

    def test_mixed_builds_fail(self):
        errors = history_errors("node-pause", [leased("a", 10), heartbeat("b", 20)])
        self.assertIn("etcd history mixes lease-backed and heartbeat authority entries", errors)
        errors = history_errors("handover", [heartbeat("a", 10), None, leased("b", 20)], "h1")
        self.assertIn("etcd history mixes lease-backed and heartbeat authority entries", errors)

    def test_order_and_incarnation(self):
        self.assertTrue(history_errors("node-pause", [heartbeat("b", 10), heartbeat("a", 20)]))
        self.assertTrue(history_errors("node-pause", [heartbeat("a", 20), heartbeat("b", 10)]))
        self.assertTrue(history_errors("node-pause", [heartbeat("a", 10)]))


def agent_lines(*events):
    return [f"2026-12-09T00:00:0{i}.000000000Z {json.dumps(event)}" for i, event in enumerate(events)]


def transition(reason, role="fenced", incarnation=0, previous=10):
    return {"msg": "authority_transition", "node": "a", "role": role, "incarnation": incarnation,
            "previous_incarnation": previous, "reason": reason}


def retire_errors(lines, entry=None):
    entry = entry or heartbeat("a", 10)
    result = {"fault": "pod-delete", "errors": [], "agent_log": lines}
    with mock.patch.object(fix1.lab, "verify"):
        fix1.verify_fence(result, SimpleNamespace(status=[], traffic=[]), {}, {}, [], [], [], entry)
    return result


class RetireReleaseTests(unittest.TestCase):
    HANDED = (transition("handover_transfer", incarnation=10), transition("handover_committed"),
              {"msg": "retire_received", "handover": "committed"}, transition("retire", previous=0))

    def test_committed_handover_needs_no_release(self):
        result = retire_errors(agent_lines(*self.HANDED))
        self.assertEqual(result["errors"], [])
        self.assertEqual((result["retire_handover"], result["handover_logged"], result["release_logged"]),
                         ("committed", True, False))

    def test_release_path_still_required_without_a_committed_handover(self):
        released = {"msg": "authority_released", "incarnation": 10, "applied": True}
        for outcome in ("skipped", "failed", "timeout", "unreported"):
            with self.subTest(outcome=outcome):
                received = {"msg": "retire_received", "handover": outcome}
                ok = retire_errors(agent_lines(received, transition("retire", previous=10), released))
                self.assertEqual(ok["errors"], [])
                self.assertTrue(ok["release_logged"])
                missing = retire_errors(agent_lines(received, transition("retire", previous=10)))
                self.assertIn("Missing ordered retire", missing["errors"][0])
                early = retire_errors(agent_lines(received, released, transition("retire", previous=10)))
                self.assertIn("Missing ordered retire", early["errors"][0])

    def test_handover_must_be_committed_for_the_old_incarnation_before_retire(self):
        received = {"msg": "retire_received", "handover": "committed"}
        other = transition("handover_committed", previous=9)
        self.assertTrue(retire_errors(agent_lines(other, received, transition("retire", previous=0)))["errors"])
        late = agent_lines(received, transition("retire", previous=10), transition("handover_committed"))
        self.assertTrue(retire_errors(late)["errors"])
        # An unreported outcome is not trusted as a handover, even with a committed transition.
        unreported = agent_lines(transition("handover_committed"), {"msg": "retire_received", "handover": "unreported"},
                                 transition("retire", previous=0))
        self.assertTrue(retire_errors(unreported)["errors"])

    def test_writer_after_retire_fails(self):
        lines = agent_lines(*self.HANDED, transition("authority_acquired", role="writer", incarnation=30, previous=0))
        self.assertIn("Old agent reacquired after retirement", retire_errors(lines)["errors"])


class HistoryReadTests(unittest.TestCase):
    def test_compacted_history_raises_clear_error(self):
        def run(argv, **kwargs):
            raise RuntimeError("etcdctl: Error: etcdserver: mvcc: required revision has been compacted")

        with mock.patch.object(drill, "run", side_effect=run):
            with self.assertRaises(drill.HistoryCompacted) as caught:
                drill.authority_history({"revision": 41, "entry": heartbeat("a", 10)}, {"revision": 90})
        self.assertIsInstance(caught.exception, RuntimeError)
        self.assertIn("compacted revision 41", str(caught.exception))
        self.assertIn("Rerun the trial", str(caught.exception))

    def test_bisection_finds_each_change(self):
        # The authority key and acquired marker per revision; heartbeats fill the gaps.
        states = {}
        for revision in range(40, 91):
            if revision < 60:
                states[revision] = (heartbeat("a", 10), 10)
            elif revision < 75:
                states[revision] = (None, 10)
            else:
                states[revision] = (heartbeat("b", 75), 75)

        def etcd_get(key, revision=None):
            entry, marker = states[revision]
            if key == drill.ACQUIRED:
                return revision, {"mod_revision": marker}
            if not entry:
                return revision, None
            value = drill.base64.b64encode(drill.json.dumps({"holder": entry["holder"]}).encode()).decode()
            return revision, {"value": value, "mod_revision": entry["mod_revision"],
                              "create_revision": entry["create_revision"], "lease": entry["lease"]}

        with mock.patch.object(drill, "etcd_get", side_effect=etcd_get):
            rows = drill.authority_history(drill.authority(40), drill.authority(90))
        self.assertEqual([row["revision"] for row in rows], [40, 60, 75, 90])
        self.assertEqual([row["entry"] and row["entry"]["holder"] for row in rows], ["a", None, "b", "b"])


if __name__ == "__main__":
    unittest.main()
