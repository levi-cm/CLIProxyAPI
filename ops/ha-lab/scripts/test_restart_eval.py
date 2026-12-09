"""Synthetic-data tests for restart_eval.py."""
import unittest

import restart_eval as re_


def clean_checks(takeovers, holders):
    return {"violations": [], "topology": [], "notes": [], "takeovers": takeovers, "holders": holders}


class VerdictTests(unittest.TestCase):
    def test_r1_pass(self):
        m = {"checks": clean_checks(1, ["a", None, "b"]), "recovery_s": 6.2, "failed": 30,
             "final_holder": "b", "clean": True}
        self.assertEqual(re_.case_verdict("R1", m), ("PASS", [], False))

    def test_r1_takeback_and_slow_recovery_fail(self):
        m = {"checks": clean_checks(2, ["a", None, "b", None, "a"]), "recovery_s": 11.0, "final_holder": "a"}
        verdict, reasons, safety = re_.case_verdict("R1", m)
        self.assertEqual((verdict, safety), ("FAIL", False))
        self.assertEqual(len(reasons), 3)
        self.assertEqual(re_.bounces("R1", 2), 1)

    def test_zero_failure_case_counts_failures(self):
        m = {"checks": clean_checks(0, ["a"]), "failed": 2, "final_holder": "a"}
        verdict, reasons, _ = re_.case_verdict("R2", m)
        self.assertEqual(verdict, "FAIL")
        self.assertIn("target 0", reasons[0])

    def test_violation_is_safety(self):
        checks = clean_checks(1, ["a", None, "b"])
        checks["violations"] = ["Status round 3 observed two valid writers"]
        verdict, _, safety = re_.case_verdict("R6", {"checks": checks, "recovery_s": 1.0, "final_holder": "b"})
        self.assertEqual((verdict, safety), ("FAIL", True))

    def test_r4_any_holder_but_needs_recovery(self):
        m = {"checks": clean_checks(1, ["a", None, "b"]), "final_holder": "b"}
        self.assertEqual(re_.case_verdict("R4b", m)[0], "INCOMPLETE")
        m["recovery_s"] = 75.0
        self.assertEqual(re_.case_verdict("R4b", m)[0], "PASS")

    def test_not_run_and_case_problems(self):
        self.assertEqual(re_.case_verdict("R3", {"not_run": "crictl missing"})[0], "NOT_RUN")
        m = {"checks": clean_checks(0, ["a"]), "final_holder": "a",
             "case_problems": ["Proxy container restarted during the agent-only fault"]}
        self.assertEqual(re_.case_verdict("R7", m)[0], "FAIL")


def probe(site, at, code, state=None, incarnation=None):
    return {"site": site, "start_ns": at, "end_ns": at + 5, "code": code, "state": state, "incarnation": incarnation}


class ReadyzTests(unittest.TestCase):
    def setUp(self):
        self.readyz = [probe("a", 100, 200, "serving", 7), probe("b", 100, 503, "standby", 0),
                       probe("a", 200, 0), probe("b", 200, 503, "standby", 0), probe("a", 300, 0),
                       probe("b", 300, 200, "serving", 9), probe("a", 400, 503, "standby", 0)]

    def test_restart_and_serving(self):
        self.assertEqual(re_.proxy_restart(self.readyz, "a", 150), (200, 405))
        self.assertEqual(re_.proxy_restart(self.readyz, "b", 0), (None, None))
        self.assertEqual(re_.first_sample(self.readyz, "b", 150, re_.serving)["start_ns"], 300)
        self.assertEqual(re_.served_between(self.readyz, 150, 350), ["b"])
        self.assertEqual(re_.served_between(self.readyz, 0, 1000), ["a", "b"])

    def test_still_down(self):
        self.assertEqual(re_.proxy_restart(self.readyz[:5], "a", 150), (200, None))


class PodTests(unittest.TestCase):
    def test_crash_loop_and_restarts(self):
        pods = {"items": [
            {"metadata": {"name": "cliproxy-a-1"}, "status": {"containerStatuses": [
                {"name": "proxy", "restartCount": 4, "state": {"waiting": {"reason": "CrashLoopBackOff"}}},
                {"name": "agent", "restartCount": 0, "state": {"running": {}}}]}},
            {"metadata": {"name": "fakeprovider-1"}, "status": {}},
        ]}
        self.assertEqual(re_.crash_looping(pods), ["cliproxy-a-1/proxy"])
        self.assertEqual(re_.restart_counts(pods), {"cliproxy-a-1/proxy": 4, "cliproxy-a-1/agent": 0})


class ReportTests(unittest.TestCase):
    def test_report_lists_every_case(self):
        results = [
            {"case": "R2", "checks": clean_checks(0, ["a"]), "failed": 0, "requests": 400, "final_holder": "a",
             "initial_holder": "a", "clean": True, "extra": {"B node restart (s)": 21.5}, "folder": "/tmp/x"},
            {"case": "R3", "not_run": "server container not found"},
        ]
        text = re_.report(results)
        self.assertIn("| R2 | Node reboot of site B while A writes | PASS |", text)
        self.assertIn("| R3 | Control plane down, then A proxy crash | NOT_RUN |", text)
        self.assertIn("- B node restart (s): 21.5", text)
        self.assertIn("- Authority holders in order: a.", text)

    def test_report_labels_repeated_runs(self):
        results = [{"case": "R7", "run": n, "not_run": "skipped"} for n in (1, 2)]
        text = re_.report(results)
        self.assertIn("| R7 #1 | Kill B's standby agent | NOT_RUN |", text)
        self.assertIn("## R7 #2: Kill B's standby agent", text)


if __name__ == "__main__":
    unittest.main()
