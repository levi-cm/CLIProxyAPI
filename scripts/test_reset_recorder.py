#!/usr/bin/env python3
"""Tests for reset-recorder.py. Run: python3 -I scripts/test_reset_recorder.py"""
import importlib.util
import json
import os
import tempfile
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
spec = importlib.util.spec_from_file_location("reset_recorder", os.path.join(HERE, "reset-recorder.py"))
rr = importlib.util.module_from_spec(spec)
spec.loader.exec_module(rr)


def dashboard(status="active", weekly=40, grants=None, active=True, saved=2):
    return {
        "claude": {"accounts": [{"id": "claude-a", "status": status,
                                 "windows": [{"duration_seconds": 604800, "remaining_percent": weekly, "stale": False}],
                                 "resets": {"grants": grants if grants is not None else [{"class": "weekly", "resets_left": 1, "ends_at": "2026-12-10T22:00:00Z", "usable": True}], "pending": False}}]},
        "accounts": [{"id": "codex-a", "status": "active", "available_credits": saved, "inventory_stale": False,
                      "buckets": [{"duration_seconds": 604800, "remaining_percent": 55, "stale": False}],
                      "credits": [{"status": "available", "expires_at": "2026-12-12T22:21:00Z"}] * saved}],
        "claude_resets": {"available": True, "active": active, "mode": "auto", "weekly": {"state": "ok"}},
    }


class RecorderTest(unittest.TestCase):
    def setUp(self):
        self.dir = tempfile.mkdtemp(dir=os.environ.get("TMPDIR"))
        self.journal = os.path.join(self.dir, "claude-resets.json")
        self.policy = os.path.join(self.dir, "state.json")
        self.log = os.path.join(self.dir, "main.log")
        self.write(self.journal, {"version": 1, "operations": []})
        self.write(self.policy, {"operations": []})
        open(self.log, "w").close()
        self.dash = dashboard()
        self.cfg = {"claude_journal": self.journal, "policy_state": self.policy, "main_log": self.log,
                    "dashboard": "fixture", "out_dir": os.path.join(self.dir, "out")}

    def write(self, path, data):
        with open(path, "w") as f:
            json.dump(data, f)

    def tick(self, state, at="2026-12-10T21:40:00+00:00"):
        return rr.tick(self.cfg, state, at=at, fetch=lambda url: self.dash)

    def types(self, events):
        return [e["type"] for e in events]

    def test_first_tick_records_start_controller_accounts_and_snapshot(self):
        events, state = self.tick({})
        self.assertEqual(self.types(events), ["recorder_started", "claude_account", "codex_account", "claude_controller", "usage_snapshot"])
        events, _ = self.tick(state, at="2026-12-10T21:41:00+00:00")
        self.assertEqual(events, [], "nothing changed, nothing written")

    def test_claude_claim_lifecycle(self):
        _, state = self.tick({})
        op = {"id": "op1", "state": "pending", "trigger": "expiry", "class": "weekly", "resets_left_before": 1, "created_at": "2026-12-10T21:42:00Z"}
        self.write(self.journal, {"operations": [op]})
        events, state = self.tick(state, at="2026-12-10T21:42:00+00:00")
        self.assertEqual([(e["type"], e.get("state"), e.get("trigger")) for e in events], [("claude_reset_claim", "pending", "expiry")])
        self.write(self.journal, {"operations": [{**op, "state": "done", "result": "reset", "confirmed_at": "2026-12-10T21:42:01Z"}]})
        events, state = self.tick(state, at="2026-12-10T21:43:00+00:00")
        self.assertEqual(events[0]["type"], "claude_reset_claim_update")
        self.assertEqual(events[0]["changes"]["state"], ["pending", "done"])
        self.assertEqual(events[0]["changes"]["result"], [None, "reset"])

    def test_codex_redemption_recorded(self):
        _, state = self.tick({})
        self.write(self.policy, {"operations": [{"id": "r1", "state": "done", "result": "redeemed", "credit_id": "c1", "before": {"saved": 2}, "after": {"saved": 1}}]})
        events, _ = self.tick(state, at="2026-12-12T22:12:00+00:00")
        self.assertEqual(events[0]["type"], "codex_reset_redemption")
        self.assertEqual(events[0]["after"]["saved_resets"], None, "only the counts are kept, not whole snapshots")
        self.write(self.policy, {"operations": [{"id": "r2", "state": "done", "before": {"available_credits": 2, "buckets": [{"duration_seconds": 604800, "allowed": False, "used_percent": 100}], "huge": "x" * 1000}, "after": {"available_credits": 1, "buckets": []}}]})
        events, _ = self.tick(state, at="2026-12-12T22:13:00+00:00")
        added = [e for e in events if e["type"] == "codex_reset_redemption"][0]
        self.assertEqual(added["before"], {"saved_resets": 2, "weekly_allowed": False, "weekly_reset_at": None, "weekly_used_percent": 100})
        self.assertEqual(added["after"]["saved_resets"], 1)

    def test_login_error_and_grant_change_are_recorded(self):
        _, state = self.tick({})
        self.dash = dashboard(status="error")
        events, state = self.tick(state, at="2026-12-10T21:44:00+00:00")
        self.assertEqual(events[0]["type"], "claude_account_update")
        self.assertEqual(events[0]["changes"]["status"], ["active", "error"])
        self.dash = dashboard(status="error", grants=[])
        events, _ = self.tick(state, at="2026-12-10T22:01:00+00:00")
        self.assertIn("grants", events[0]["changes"], "a grant that disappears is recorded")

    def test_snapshot_once_per_hour(self):
        _, state = self.tick({}, at="2026-12-10T21:00:05+00:00")
        self.dash = dashboard(weekly=30)
        events, state = self.tick(state, at="2026-12-10T21:30:00+00:00")
        self.assertNotIn("usage_snapshot", self.types(events))
        events, _ = self.tick(state, at="2026-12-10T22:00:01+00:00")
        snap = [e for e in events if e["type"] == "usage_snapshot"][0]
        self.assertEqual(snap["claude"]["Claude account 1"], {"status": "active", "weekly_left": 30, "resets_left": 1})

    def test_source_error_once_then_recovery(self):
        _, state = self.tick({})
        os.remove(self.journal)
        events, state = self.tick(state, at="2026-12-10T21:45:00+00:00")
        self.assertEqual(self.types(events), ["source_error"])
        events, state = self.tick(state, at="2026-12-10T21:46:00+00:00")
        self.assertEqual(events, [], "the same error is written once")
        self.assertIn("claude_ops", state, "the last known claims are kept while the source fails")
        self.write(self.journal, {"operations": []})
        events, _ = self.tick(state, at="2026-12-10T21:47:00+00:00")
        self.assertEqual(self.types(events), ["source_recovered"])

    def test_log_lines_start_at_end_scrub_secrets_and_follow_rotation(self):
        with open(self.log, "w") as f:
            f.write("[old] Token refresh attempt 1 failed: old history\n")
        _, state = self.tick({})
        with open(self.log, "a") as f:
            f.write("[2026-12-10 21:50] [warn] Token refresh attempt 1 failed: invalid_grant access_token=\"abc123\" eyJhbGciOiJIUzI1NiJ9.payload.sig\n")
            f.write("[2026-12-10 21:50] [info] unrelated request line\n")
        events, state = self.tick(state, at="2026-12-10T21:50:00+00:00")
        logs = [e["line"] for e in events if e["type"] == "proxy_log"]
        self.assertEqual(len(logs), 1, "only new matching lines, not old history")
        self.assertNotIn("abc123", logs[0])
        self.assertNotIn("eyJhbGciOiJIUzI1NiJ9", logs[0])
        os.remove(self.log)
        with open(self.log, "w") as f:
            f.write("[2026-12-10 21:52] claude reset claim sent\n")
        events, _ = self.tick(state, at="2026-12-10T21:52:00+00:00")
        self.assertEqual([e["line"] for e in events if e["type"] == "proxy_log"], ["[2026-12-10 21:52] claude reset claim sent"], "a rotated log is read from its start")

    def test_main_once_writes_events_and_state(self):
        self.cfg["dashboard"] = "http://127.0.0.1:9/unreachable"
        argv = ["run", "--once"] + sum(([f"--{k.replace('_', '-')}", v] for k, v in self.cfg.items()), [])
        self.assertEqual(rr.main(argv), 0)
        out = self.cfg["out_dir"]
        files = [f for f in os.listdir(out) if f.startswith("events-")]
        self.assertEqual(len(files), 1)
        with open(os.path.join(out, files[0])) as f:
            lines = [json.loads(l) for l in f]
        self.assertEqual(lines[0]["type"], "recorder_started")
        self.assertIn("source_error", [l["type"] for l in lines], "an unreachable dashboard is recorded, not fatal")
        self.assertTrue(os.path.exists(os.path.join(out, "state.json")))


if __name__ == "__main__":
    unittest.main(verbosity=1)
