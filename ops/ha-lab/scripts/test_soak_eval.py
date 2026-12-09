"""Synthetic-data tests for soak_eval.py."""
import unittest

import soak_eval as se


class DurationTests(unittest.TestCase):
    def test_parse(self):
        self.assertEqual([se.parse_duration(v) for v in ("6h", "10m", "1h30m", "90s", "45", "2.5")],
                         [21600, 600, 5400, 90, 45.0, 2.5])

    def test_rejects_bad_values(self):
        for value in ("", "0", "0m", "10x", "h", "-5"):
            with self.assertRaises(ValueError, msg=value):
                se.parse_duration(value)


class ScheduleTests(unittest.TestCase):
    def test_deterministic_per_seed(self):
        self.assertEqual(se.build_schedule(7, 21600, 600), se.build_schedule(7, 21600, 600))
        self.assertNotEqual(se.build_schedule(7, 21600, 600), se.build_schedule(8, 21600, 600))

    def test_spacing_bounds_and_coverage(self):
        schedule = se.build_schedule(42, 6 * 3600, 600)
        self.assertEqual(len(schedule), 35)  # k = 1..35; k = 36 lands at or after 6 h unless jitter is negative
        for item in schedule:
            self.assertLessEqual(abs(item["at_s"] - item["index"] * 600), 60.05)
            self.assertLess(item["at_s"], 6 * 3600)
            self.assertIn(item["fault"], se.FAULTS)
            self.assertEqual("member" in item, item["fault"] == "etcd-voter-stop")
            if "member" in item:
                self.assertIn(item["member"], se.MEMBERS)
        # The shuffle bag runs every fault once before any repeats.
        self.assertEqual(sorted(i["fault"] for i in schedule[:8]), sorted(se.FAULTS))
        self.assertEqual(sorted(i["fault"] for i in schedule[8:16]), sorted(se.FAULTS))
        self.assertEqual([i["index"] for i in schedule], list(range(1, len(schedule) + 1)))

    def test_short_run_has_no_fault(self):
        self.assertEqual(se.build_schedule(1, 300, 600), [])

    def test_commands_name_the_member(self):
        steps = se.commands_for({"index": 1, "at_s": 600, "fault": "etcd-voter-stop", "member": "w"})
        self.assertIn("$LAB/scripts/fault.sh stop cliproxy-lab-etcd-w", steps)
        for fault in se.FAULTS:
            self.assertGreater(len(se.commands_for({"fault": fault, "member": "a"})), 3)


class ClassifyTests(unittest.TestCase):
    def test_existing_verifier_messages(self):
        cases = {
            "One status sampling round observed two valid writers": "safety",
            "etcd history does not show lease-backed A, deletion, then a fresh lease-backed B": "safety",
            "Provider saw A traffic after the last observed deadline bound or B recovery": "safety",
            "Provider A arrival exceeded the old deadline or B recovery bound": "safety",
            "Observed B serving without a change in the authority key": "safety",
            "Site a served incarnation 10 while site b served incarnation 12": "safety",
            "Restored serving state disagrees with etcd or agent status": "safety",
            "Site b is not a reachable standby": "safety",
            "etcd history mixes lease-backed and heartbeat authority entries": "safety",
            "Authority entry for a was rewritten in place": "safety",
            "Recovery exceeded 2 s": "target",
            "Pod deletion recovery exceeded 3 s": "target",
            "Handover client loop recorded 2 failed or unattributed requests": "target",
            "Timed out waiting for first successful request through B": "target",
            "load.sh exited with status 1": "other",
            "kubectl: connection refused": "other",
        }
        for message, expected in cases.items():
            self.assertEqual(se.classify_error(message), expected, message)

    def test_worst_class_wins(self):
        self.assertEqual(se.classify([]), "pass")
        self.assertEqual(se.classify(["kubectl: x", "Recovery exceeded 7 s"]), "target")
        self.assertEqual(se.classify(["Recovery exceeded 7 s", "Status round 4 observed two valid writers"]),
                         "safety")


class FaultErrorTests(unittest.TestCase):
    def test_etcd_faults_add_target_errors(self):
        errors = se.fault_errors("etcd-leader-pause", {"authority_changed": True}, 3)
        self.assertEqual(errors, ["Authority changed during etcd-leader-pause",
                                  "3 failed client request(s) during etcd-leader-pause"])
        self.assertEqual(se.classify(errors), "target")
        self.assertEqual(se.fault_errors("etcd-voter-stop", {}, 0), [])
        self.assertEqual(se.fault_errors("proxy-crash", {"authority_changed": True}, 5), [])


METRICS = """# HELP etcd_disk_wal_fsync_duration_seconds x
etcd_disk_wal_fsync_duration_seconds_bucket{le="0.064"} 990
etcd_disk_wal_fsync_duration_seconds_bucket{le="0.128"} 997
etcd_disk_wal_fsync_duration_seconds_bucket{le="+Inf"} 1000
etcd_disk_wal_fsync_duration_seconds_sum 3.2
etcd_disk_wal_fsync_duration_seconds_count 1000
"""


class SampleParserTests(unittest.TestCase):
    def test_proc_psi_and_wal(self):
        self.assertEqual(se.parse_proc("proxy 51234 37\nagent 20480 12\nnoise\nproxy x 3\n", "a"),
                         {"a.proxy.rss_kb": 51234, "a.proxy.fds": 3, "a.agent.rss_kb": 20480, "a.agent.fds": 12})
        psi = "some avg10=1.50 avg60=0.40 avg300=0.10 total=123\nfull avg10=0.75 avg60=0.20 avg300=0.05 total=45\n"
        self.assertEqual(se.parse_psi(psi), {"host.io_some_avg10": 1.5, "host.io_full_avg10": 0.75})
        self.assertEqual(se.parse_wal_metrics(METRICS, "b"), {"etcd.b.wal_fsyncs": 1000, "etcd.b.slow_fsync": 3})
        self.assertEqual(se.parse_wal_metrics("other 1\n", "b"), {})

    def test_etcd_status(self):
        rows = [{"Endpoint": "https://127.0.0.1:12371", "Status": {"header": {"revision": 900}, "dbSize": 4096,
                                                                    "dbSizeInUse": 2048}},
                {"Endpoint": "https://127.0.0.1:12373", "Status": {"header": {"revision": 901}, "dbSize": 8192}}]
        metrics = se.etcd_status_metrics(rows, {12371: "a", 12372: "b", 12373: "w"})
        self.assertEqual(metrics["etcd.a.db_size"], 4096)
        self.assertEqual(metrics["etcd.w.db_size_in_use"], 0)
        self.assertEqual((metrics["etcd.db_size_max"], metrics["etcd.revision"], metrics["etcd.members_reporting"]),
                         (8192, 901, 2))
        self.assertEqual(se.etcd_status_metrics([], {}), {})

    def test_forwarder(self):
        status = {"holding": 0, "hold_overflow": 2, "body_overflow": 0, "backends": [
            {"name": "a", "state": "serving", "incarnation": 41, "mark_down_count": 3},
            {"name": "b", "state": "standby", "incarnation": 0, "mark_down_count": 4}]}
        self.assertEqual(se.forwarder_metrics(status), {
            "forwarder.holding": 0, "forwarder.hold_overflow": 2, "forwarder.body_overflow": 0,
            "forwarder.a.serving": 1, "forwarder.a.incarnation": 41, "forwarder.a.mark_down_count": 3,
            "forwarder.b.serving": 0, "forwarder.b.incarnation": 0, "forwarder.b.mark_down_count": 4})

    def test_provider_labels_keys_and_drops_unknown_ones(self):
        counters = {"in_flight": 1, "by_key": {"secret-provider": 70},
                    "by_source_ip": {"10.232.44.4": {"requests": 60}, "10.232.44.9": {"requests": 25},
                                     "10.232.44.7": {"requests": 5}},
                    "keys": {"secret-provider": {"stats": {"requests": 70, "status_2xx": 69, "status_5xx": 1},
                                                 "stored_responses": 4},
                             "secret-codex-1": {"stats": {"requests": 20, "status_2xx": 18, "status_429": 2}},
                             "stray": {"stats": {"requests": 10, "status_2xx": 10}}}}
        labels = {"secret-provider": "provider", "secret-codex-1": "codex1"}
        metrics = se.provider_metrics(counters, labels, {"10.232.44.4": "a", "10.232.44.9": "b"})
        self.assertNotIn("secret", " ".join(metrics))
        self.assertEqual(metrics["provider.a.requests"], 60)
        self.assertEqual(metrics["provider.other.requests"], 5)
        self.assertEqual(metrics["provider.provider.status_5xx"], 1)
        self.assertEqual(metrics["provider.provider.stored_responses"], 4)
        self.assertEqual(metrics["provider.codex1.status_429"], 2)
        self.assertEqual(metrics["provider.unlabelled_keys"], 1)
        self.assertEqual((metrics["provider.requests"], metrics["provider.status_2xx"]), (100, 97))
        self.assertEqual(metrics["provider.success_pct"], 97.0)
        later = dict(metrics, **{"provider.requests": 150, "provider.status_2xx": 146})
        self.assertEqual(se.interval_success(metrics, later), 98.0)
        self.assertIsNone(se.interval_success(None, later))
        self.assertIsNone(se.interval_success(later, metrics))

    def test_response_outcome(self):
        sites = {"10.232.44.4": "a", "10.232.44.9": "b"}
        chat = b'{"choices":[{"index":0}],"fake_source":"10.232.44.9"}'
        self.assertEqual(se.response_outcome("chat", 200, chat, sites), (True, "b"))
        self.assertEqual(se.response_outcome("chat", 502, b"", sites), (False, ""))
        self.assertEqual(se.response_outcome("chat", 200, b"not json", sites), (False, ""))
        sse = b'data: {"fake_source": "10.232.44.4"}\n\ndata: [DONE]\n\n'
        self.assertEqual(se.response_outcome("chat-sse", 200, sse, sites), (True, "a"))
        self.assertEqual(se.response_outcome("chat-sse", 200, sse[:-14], sites), (False, "a"))
        self.assertEqual(se.response_outcome("responses", 200, b'{"status":"completed","output":[]}', sites),
                         (True, ""))
        self.assertEqual(se.response_outcome("responses", 200, b'{"status":"in_progress"}', sites), (False, ""))
        self.assertEqual(se.response_outcome("responses-sse", 200, b"event: response.completed\n", sites),
                         (True, ""))

    def test_failed_since(self):
        rows = [{"status": "200", "backend": "a", "ended_ns": "100"}, {"status": "0", "backend": "", "ended_ns": "200"},
                {"status": "200", "backend": "", "ended_ns": "300"}, {"status": "503", "backend": "", "ended_ns": "50"}]
        self.assertEqual(se.failed_since(rows, 100), 2)
        self.assertEqual(se.failed_since(rows, 0), 3)

    def test_tally(self):
        tally = se.Tally()
        for kind, ok in (("chat", True), ("chat", False), ("ws", True)):
            tally.add(kind, ok)
        self.assertEqual(tally.drain(), {"ok": 2, "failed": 1, "by_kind": {"chat": [1, 1], "ws": [1, 0]}})
        self.assertEqual(tally.drain(), {"ok": 0, "failed": 0, "by_kind": {}})


class SlopeTests(unittest.TestCase):
    def test_linear(self):
        self.assertAlmostEqual(se.slope_per_hour([(0, 10), (1800, 15), (3600, 20)]), 10.0)
        self.assertAlmostEqual(se.slope_per_hour([(0, 5), (600, 5)]), 0.0)

    def test_undefined(self):
        self.assertIsNone(se.slope_per_hour([(0, 1)]))
        self.assertIsNone(se.slope_per_hour([(5, 1), (5, 2)]))
        self.assertIsNone(se.slope_per_hour([(0, None), (10, 1)]))


def sample(t, fds, failed=0, fault_active=False, rss=50000, io=0.0, slow=0):
    return {"type": "sample", "t": t, "time": f"T+{t}", "elapsed_s": t,
            "metrics": {"a.proxy.fds": fds, "a.proxy.rss_kb": rss, "etcd.leases": 2,
                        "host.io_full_avg10": io, "etcd.a.slow_fsync": slow},
            "traffic": {"ok": 100 - failed, "failed": failed, "fault_active": fault_active,
                        "by_kind": {"chat": [60 - failed, failed], "ws": [40, 0]}},
            "errors": []}


class SummaryTests(unittest.TestCase):
    def records(self):
        start = {"type": "start", "t": 0, "seed": 3, "duration_s": 7200, "interval_s": 600, "sample_s": 30,
                 "schedule": se.build_schedule(3, 7200, 600)}
        samples = [sample(30 * i, fds=40 + 2 * i, failed=4 if i == 20 else 0, fault_active=i == 20,
                          io=25.0 if i == 40 else 0.0, slow=1 if i >= 40 else 0) for i in range(1, 121)]
        faults = [
            {"type": "fault", "t": 600, "t_end": 640, "index": 1, "fault": "proxy-crash", "classification": "pass",
             "errors": [], "gap_s": 1.2, "failed_requests": 4, "folder": "/x/1"},
            {"type": "fault", "t": 1200, "t_end": 1240, "index": 2, "fault": "proxy-crash", "classification": "target",
             "errors": ["Recovery exceeded 2 s"], "gap_s": 2.6, "failed_requests": 9, "folder": "/x/2"},
            {"type": "fault", "t": 1800, "t_end": 1830, "index": 3, "fault": "handover", "classification": "pass",
             "errors": [], "gap_s": 0.0, "failed_requests": 0},
        ]
        end = {"type": "end", "t": 3600, "state": "violation", "reason": "two writers"}
        violation = {"type": "violation", "t": 3500, "time": "T+3500", "message": "Status round 3 observed two valid writers"}
        return [start, *samples, *faults, violation, end]

    def test_summary_sections(self):
        text = se.summarise(self.records())
        self.assertIn("- State: **violation** (two writers)", text)
        self.assertIn("1.00 h covered", text)
        # 4 failed requests in 1 hour; the only failures were inside a fault window.
        self.assertIn("| All traffic | 12000 | 4 | 4.0 |", text)
        self.assertIn("| Outside fault windows | 11900 | 0 | 0.0 |", text)
        self.assertIn("| chat | 7200 | 4 | 99.94 |", text)
        self.assertIn("| proxy-crash | ≤ 2 s | 2 | 1 | 1 | 0 | 0 | 1.200 | 1.900 | 2.600 | 2.600 | 6.5 / 9 |", text)
        self.assertIn("| handover | 0 failed / no change | 1 | 1 |", text)
        self.assertIn("**SAFETY VIOLATION** at T+3500: Status round 3 observed two valid writers", text)
        self.assertIn("Fault #2 proxy-crash (target): Recovery exceeded 2 s; suggested: storage stall", text)
        self.assertNotIn("Fault #1", text)
        # fds rose from 42 to 280: more than doubled with a positive slope.
        self.assertIn("Resource growth: a.proxy.fds grew from 42 to 280", text)
        self.assertIn("| a.proxy.fds | 42 | 280 | 42 | 280 | 240.00 |", text)
        self.assertNotIn("Resource growth: a.proxy.rss_kb", text)

    def test_storage_hint_other_without_pressure(self):
        fault = {"t": 600, "t_end": 640}
        hint = se.storage_hint(fault, [sample(30 * i, 40) for i in range(15, 25)])
        self.assertTrue(hint.startswith("other"), hint)

    def test_running_and_empty(self):
        records = self.records()[:-2]
        self.assertIn("- State: **running**", se.summarise(records))
        self.assertIn("No start record.", se.summarise([]))
        text = se.summarise([records[0]])
        self.assertIn("No fault ran.", text)
        self.assertIn("No samples.", text)
        self.assertIn("- none", text)


if __name__ == "__main__":
    unittest.main()
