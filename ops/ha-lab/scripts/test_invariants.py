"""Synthetic-data tests for invariants.py. Run: python3 -m unittest discover -s ops/ha-lab/scripts"""
import unittest

import invariants as inv

MS = 1_000_000


def status(site_role, start_ms, incarnation=None, margin_ms=None, code=200, holder=None):
    body = {"role": site_role}
    if incarnation is not None:
        body["incarnation"] = incarnation
    if margin_ms is not None:
        body["valid_until_margin_ms"] = margin_ms
    if holder is not None:
        body["holder"] = holder
    return {"status": code, "start_ns": start_ms * MS, "end_ns": (start_ms + 5) * MS, "body": body}


def entry(holder, incarnation, lease=7, mod=None):
    return {"holder": holder, "incarnation": incarnation, "mod_revision": incarnation if mod is None else mod,
            "lease": lease}


def history(*entries):
    return [{"revision": 100 + i, "entry": e} for i, e in enumerate(entries)]


def readyz(site, start_ms, incarnation=None, code=200):
    state = "serving" if incarnation else "standby"
    return {"site": site, "start_ns": start_ms * MS, "end_ns": (start_ms + 2) * MS, "code": code,
            "state": state, "incarnation": incarnation or 0}


class HistoryTests(unittest.TestCase):
    def test_failover_history_is_clean_and_counts_one_takeover(self):
        rows = history(entry("a", 10), entry("a", 10), None, entry("b", 14))
        self.assertEqual(inv.history_problems(rows, exact=True), [])
        self.assertEqual([e["holder"] for e in inv.takeovers(rows)], ["b"])

    def test_direct_move_without_delete_is_a_violation_only_when_exact(self):
        rows = history(entry("a", 10), entry("b", 14))
        self.assertIn("without a deletion", inv.history_problems(rows, exact=True)[0])
        self.assertEqual(inv.history_problems(rows, exact=False), [])

    def test_modified_key_is_a_violation_on_both_builds(self):
        self.assertTrue(inv.history_problems(history(entry("a", 10, mod=11)), exact=False))
        self.assertTrue(inv.history_problems(history(entry("a", 10, lease=0, mod=11)), exact=False))

    def test_heartbeat_takeover_overwrites_and_handover_deletes(self):
        overwrite = history(entry("a", 10, lease=0), entry("b", 14, lease=0))
        self.assertEqual(inv.history_problems(overwrite, exact=True), [])
        self.assertEqual([e["holder"] for e in inv.takeovers(overwrite)], ["b"])
        handover = history(entry("a", 10, lease=0), None, entry("b", 14, lease=0))
        self.assertEqual(inv.history_problems(handover, exact=True), [])

    def test_mixed_history_is_a_violation(self):
        for rows in (history(entry("a", 10), None, entry("b", 14, lease=0)),
                     history(entry("a", 10, lease=0), entry("b", 14))):
            with self.subTest(rows=rows):
                self.assertIn("mixes lease-backed and heartbeat", inv.history_problems(rows, exact=False)[0])

    def test_build_names(self):
        self.assertEqual(inv.authority_build([entry("a", 10, lease=0), None]), "heartbeat")
        self.assertEqual(inv.authority_build([entry("a", 10), None, entry("b", 14)]), "lease")
        overwritten = dict(entry("b", 14), create_revision=3)
        self.assertEqual(inv.authority_build([entry("a", 10), overwritten]), "mixed")

    def test_heartbeat_incarnation_must_not_go_backwards(self):
        rows = history(entry("a", 14, lease=0), entry("b", 10, lease=0))
        self.assertIn("went backwards", inv.history_problems(rows, exact=True)[0])

    def test_same_holder_new_incarnation_counts_as_takeover(self):
        rows = history(entry("a", 10), None, entry("a", 20))
        self.assertEqual(len(inv.takeovers(rows)), 1)

    def test_renewals_do_not_count(self):
        rows = history(entry("a", 10), entry("a", 10))
        self.assertEqual(inv.takeovers(rows), [])


class WriterTests(unittest.TestCase):
    def test_overlap_requires_two_valid_deadlines(self):
        rounds = [
            {"a": status("writer", 0, 10, 3000), "b": status("standby", 0)},
            # A's deadline already passed when the sample ended: not active.
            {"a": status("writer", 100, 10, 1), "b": status("writer", 100, 14, 3000)},
            {"a": status("writer", 200, 10, 3000), "b": status("writer", 200, 14, 3000)},
        ]
        self.assertEqual(inv.writer_overlaps(rounds), [2])

    def test_windows_close_at_latest_deadline_and_open_before_first_writer(self):
        rounds = [
            {"a": status("writer", 0, 10, 4000), "b": status("standby", 0)},
            {"a": status("writer", 500, 10, 4000), "b": status("standby", 500)},
            {"a": status("fenced", 1000, code=0), "b": status("standby", 1000)},
            {"a": status("standby", 6000), "b": status("writer", 6000, 14, 4000)},
        ]
        windows = inv.writer_windows(rounds)
        self.assertEqual(windows["a"], [{"incarnation": 10, "start_ns": -inv.INF, "end_ns": 4500 * MS}])
        self.assertEqual(windows["b"], [{"incarnation": 14, "start_ns": 1000 * MS, "end_ns": inv.INF}])

    def test_missing_deadline_falls_back_to_sample_end(self):
        windows = inv.writer_windows([{"a": status("writer", 0, 10)}, {"a": status("standby", 100)}])
        self.assertEqual(windows["a"][0]["end_ns"], 5 * MS)

    def test_fenced_traffic_flags_only_known_sites_outside_windows(self):
        windows = {"a": [{"incarnation": 10, "start_ns": -inv.INF, "end_ns": 4500 * MS}],
                   "b": [{"incarnation": 14, "start_ns": 1000 * MS, "end_ns": inv.INF}]}
        offset = 10**18
        sites = {"10.232.44.4": "a", "10.232.44.5": "b"}
        requests = [
            {"at_unix_ns": offset + 4000 * MS, "source_ip": "10.232.44.4", "path": "/v1/responses"},
            {"at_unix_ns": offset + 4600 * MS, "source_ip": "10.232.44.4", "path": "/v1/responses"},
            {"at_unix_ns": offset + 4600 * MS, "source_ip": "10.232.44.4", "path": "/_fake/counters"},
            {"at_unix_ns": offset + 500 * MS, "source_ip": "10.232.44.5", "path": "/v1/chat/completions"},
            {"at_unix_ns": offset + 9000 * MS, "source_ip": "10.232.44.5", "path": "/v1/chat/completions"},
            {"at_unix_ns": offset + 9000 * MS, "source_ip": "10.232.44.99", "path": "/v1/chat/completions"},
        ]
        flagged = inv.fenced_traffic(requests, windows, sites, offset)
        self.assertEqual([(e["source_ip"], e["at_unix_ns"] - offset) for e in flagged],
                         [("10.232.44.4", 4600 * MS), ("10.232.44.5", 500 * MS)])
        self.assertEqual(len(inv.fenced_traffic(requests, windows, sites, offset, slack_ns=600 * MS)), 0)


class ReadyzTests(unittest.TestCase):
    def test_clean_handover_has_no_double_serving(self):
        samples = [readyz("a", t, 10) for t in range(0, 1000, 100)]
        samples += [readyz("b", t, None) for t in range(0, 1000, 100)]
        samples += [readyz("a", t, None) for t in range(1000, 2000, 100)]
        samples += [readyz("b", t, 14) for t in range(1050, 2000, 100)]
        self.assertEqual(inv.double_serving(samples), [])

    def test_sample_inside_other_sites_run_is_flagged(self):
        samples = [readyz("a", t, 10) for t in range(0, 1000, 100)] + [readyz("b", 450, 14)]
        found = inv.double_serving(samples)
        self.assertEqual(len(found), 1)
        self.assertEqual((found[0]["site"], found[0]["inside"]), ("b", "a"))

    def test_skewed_edge_samples_are_not_flagged(self):
        # B's first serving sample overlaps A's last serving sample in time only.
        samples = [readyz("a", 0, 10), readyz("a", 100, 10), readyz("b", 101, 14), readyz("b", 200, 14)]
        self.assertEqual(inv.double_serving(samples), [])

    def test_new_incarnation_starts_new_run(self):
        runs = inv.serving_runs([readyz("a", 0, 10), readyz("a", 100, 11), readyz("a", 200, 11)])
        self.assertEqual([(r["incarnation"], len(r["samples"])) for r in runs], [(10, 1), (11, 2)])


class TrafficTests(unittest.TestCase):
    rows = [
        {"status": 200, "backend": "a", "started_ns": 0, "ended_ns": 10},
        {"status": 0, "backend": "", "started_ns": 20, "ended_ns": 30},
        {"status": 200, "backend": "", "started_ns": 40, "ended_ns": 50},
        {"status": 200, "backend": "b", "started_ns": 60, "ended_ns": 70},
    ]

    def test_failed_includes_unattributed(self):
        self.assertEqual(len(inv.failed_requests(self.rows, since_ns=15)), 2)

    def test_first_success_by_backend(self):
        self.assertEqual(inv.first_success(self.rows, 15)["backend"], "b")
        self.assertIsNone(inv.first_success(self.rows, 15, backend="a"))


class TopologyTests(unittest.TestCase):
    def test_one_writer_one_standby(self):
        status_map = {"a": status("writer", 0, 10, 3000), "b": status("standby", 0, holder="a")}
        ready = {"a": (200, {"state": "serving"}), "b": (503, {"state": "standby"})}
        self.assertEqual(inv.final_topology(entry("a", 10), status_map, ready), [])

    def test_problems_are_reported(self):
        status_map = {"a": status("writer", 0, 9, 3000), "b": status("standby", 0, code=0)}
        ready = {"a": (200, {"state": "serving"}), "b": (200, {"state": "serving"})}
        problems = inv.final_topology(entry("a", 10), status_map, ready)
        self.assertEqual(len(problems), 3)
        self.assertEqual(inv.final_topology(None, status_map, ready), ["No authority key at the end"])


class EvaluateTests(unittest.TestCase):
    def evidence(self):
        return {
            "history": history(entry("a", 10), None, entry("b", 14)), "history_exact": True,
            "status": [{"a": status("writer", 0, 10, 4000), "b": status("standby", 0)},
                       {"a": status("standby", 6000), "b": status("writer", 6000, 14, 4000)}],
            "readyz": [readyz("a", 0, 10), readyz("b", 6000, 14)],
            "requests": [], "sites_by_ip": {"10.232.44.4": "a"}, "offset_ns": 0,
            "final": {"entry": entry("b", 14),
                      "status": {"b": status("writer", 7000, 14, 4000), "a": status("standby", 7000, holder="b")},
                      "readyz": {"b": (200, {"state": "serving"}), "a": (503, {})}},
        }

    def test_clean_failover(self):
        result = inv.evaluate(self.evidence(), expected_takeovers=1)
        self.assertEqual((result["violations"], result["topology"], result["notes"]), ([], [], []))
        self.assertEqual(result["holders"], ["a", None, "b"])

    def test_unexpected_takeover_count_is_a_note_and_fenced_traffic_a_violation(self):
        evidence = self.evidence()
        evidence["requests"] = [{"at_unix_ns": 8000 * MS, "source_ip": "10.232.44.4", "path": "/v1/models"}]
        result = inv.evaluate(evidence, expected_takeovers={0, 2})
        self.assertIn("expected [0, 2]", result["notes"][0])
        self.assertIn("outside its observed writer window", result["violations"][0])

    def test_sampled_history_is_noted(self):
        evidence = self.evidence()
        evidence["history_exact"] = False
        self.assertIn("sampled", inv.evaluate(evidence)["notes"][0])

    def test_markdown_table_escapes_cells(self):
        self.assertEqual(inv.table(["x"], [["a|b"]])[2], "| a&#124;b |")


if __name__ == "__main__":
    unittest.main()
