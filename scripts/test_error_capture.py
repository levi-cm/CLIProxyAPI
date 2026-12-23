"""Offline tests for error-capture.py: classification, no content leaks, log rotation."""

import importlib.util
import io
import json
import os
from pathlib import Path
import tempfile
import time
import unittest
from contextlib import redirect_stdout


spec = importlib.util.spec_from_file_location("error_capture", Path(__file__).with_name("error-capture.py"))
cap = importlib.util.module_from_spec(spec)
spec.loader.exec_module(cap)

SECRET_PROMPT = "TOP-SECRET-PROMPT-TEXT"
SECRET_REASONING = "gAAAAA-ENCRYPTED-BLOB"
SECRET_TOKEN = "eyJh-SECRET-ACCESS-TOKEN"


def request_log(response, api_responses, attempts=("codex-a.json",), status=200, transport="http"):
    body = json.dumps({
        "model": "gpt-6.2-sol", "stream": True, "store": False,
        "input": [
            {"type": "message", "role": "user", "content": [{"type": "input_text", "text": SECRET_PROMPT}]},
            {"type": "reasoning", "encrypted_content": SECRET_REASONING, "summary": []},
            {"type": "function_call", "name": "x", "arguments": "{\"type\":\"error\"}"},
        ],
    })
    parts = [
        "=== REQUEST INFO ===",
        "Version: v8.0.41-254-g581aec655",
        "URL: /v1/responses",
        "Method: POST",
        f"Downstream Transport: {transport}",
        "Timestamp: 2026-12-03T06:22:50.1+01:00",
        "",
        "=== HEADERS ===",
        "User-Agent: codex-tui/0.154.0",
        "Session_id: 01a23ade-88ad-7831-9df1-c6ee0b31b989",
        f"Authorization: Bearer {SECRET_TOKEN}",
        "",
        "=== REQUEST BODY ===",
        body,
        "",
    ]
    for i, auth in enumerate(attempts, 1):
        parts += [
            f"=== API REQUEST {i} ===",
            "Timestamp: 2026-12-03T06:22:50.2+01:00",
            "Upstream URL: https://chatgpt.com/backend-api/codex/responses",
            "HTTP Method: POST",
            f"Auth: provider=codex, auth_id={auth}, label={auth[:-5]}, type=oauth",
            "",
            "Headers:",
            f"Authorization: Bearer {SECRET_TOKEN}",
            "Chatgpt-Account-Id: acct-" + str(i),
            "Session-Id: 01a23ade-88ad-7831-9df1-c6ee0b31b989",
            "",
            "Body:",
            body,
            "",
        ]
    for i, text in enumerate(api_responses, 1):
        parts += [f"=== API RESPONSE {i} ===", text, ""]
    parts += ["=== RESPONSE ===", f"Status: {status}", "Content-Type: text/event-stream", "", response, ""]
    return "\n".join(parts).encode()


OK_STREAM = "\n".join([
    'data: {"type":"response.created","response":{"id":"resp_1","error":null}}',
    'data: {"type":"response.output_text.delta","delta":"the \\"type\\":\\"error\\" literal"}',
    'data: {"type":"response.completed","response":{"id":"resp_1","error":null}}',
])
FAILED_EVENT = ('data: {"type":"response.failed","sequence_number":3,"response":{"id":"resp_2","status":"failed",'
                '"error":{"code":"invalid_encrypted_content","message":"The encrypted content gAAA could not be verified. '
                'Reason: Encrypted content organization_id did not match the target organization."}}}')


class Workspace:
    def __init__(self):
        self.tmp = tempfile.TemporaryDirectory(dir=os.environ.get("TMPDIR"))
        root = Path(self.tmp.name)
        self.logs, self.usage, self.out = root / "logs", root / "state", root / "out"
        for p in (self.logs, self.usage):
            p.mkdir()

    def write(self, name, data, age=10):
        path = self.logs / name
        path.write_bytes(data)
        old = time.time() - age
        os.utime(path, (old, old))
        return path

    def close(self):
        self.tmp.cleanup()


class RequestLogTests(unittest.TestCase):
    def setUp(self):
        self.ws = Workspace()

    def tearDown(self):
        self.ws.close()

    def collect(self, state=None):
        state = {} if state is None else state
        return cap.collect_once(state, self.ws.logs, self.ws.usage), state

    def test_in_stream_wrong_account_failure_is_captured_without_content(self):
        self.ws.write("v1-responses-2026-12-03T062250-0637b27c.log",
                      request_log(FAILED_EVENT, [FAILED_EVENT], attempts=("codex-info.json", "codex-dev.json")))
        events, _ = self.collect()
        self.assertEqual(len(events), 1)
        e = events[0]
        self.assertEqual(e["class"], "wrong_account_state")
        self.assertTrue(e["visible"])
        self.assertTrue(e["account_switch"])
        self.assertEqual(e["accounts"], ["codex-dev.json", "codex-info.json"])
        self.assertEqual(e["trace"], "0637b27c")
        self.assertEqual(e["session_id"], "01a23ade-88ad-7831-9df1-c6ee0b31b989")
        self.assertEqual(e["client_errors"][0]["code"], "invalid_encrypted_content")
        self.assertEqual(e["request"]["item_types"]["reasoning_encrypted"], 1)
        dump = json.dumps(e)
        for secret in (SECRET_PROMPT, SECRET_REASONING, SECRET_TOKEN):
            self.assertNotIn(secret, dump)

    def test_successful_stream_with_escaped_marker_is_ignored(self):
        self.ws.write("v1-responses-2026-12-03T062251-11111111.log", request_log(OK_STREAM, [OK_STREAM]))
        events, state = self.collect()
        self.assertEqual(events, [])
        self.assertIn("v1-responses-2026-12-03T062251-11111111.log", state["seen_files"])

    def test_error_log_overloaded_then_transport(self):
        overloaded = '{"error":{"code":"server_is_overloaded","message":"Our servers are currently overloaded."}}'
        self.ws.write("error-v1-responses-2026-12-03T091125-24eff902.log",
                      request_log(overloaded, ["HTTP Status: 503\n" + overloaded], status=503))
        transport = '{"error":{"code":"upstream_transport_error","message":"The upstream connection failed. Retry on the same conversation owner."}}'
        self.ws.write("error-v1-responses-2026-12-03T091126-14dda685.log", request_log(transport, [], attempts=(), status=503))
        events, _ = self.collect()
        by_trace = {e["trace"]: e for e in events}
        self.assertEqual(by_trace["24eff902"]["class"], "upstream_overloaded")
        self.assertEqual(by_trace["24eff902"]["client_status"], 503)
        self.assertEqual(by_trace["14dda685"]["class"], "upstream_transport")

    def test_policy_409_error_log(self):
        body = '{"error":{"code":"unsafe_affinity_unavailable","message":"account-specific continuation cannot move to another account"}}'
        self.ws.write("error-v1-responses-2026-12-03T100000-aaaaaaaa.log", request_log(body, [], attempts=(), status=409))
        events, _ = self.collect()
        self.assertEqual(events[0]["class"], "account_policy_rejection")
        self.assertTrue(events[0]["visible"])

    def test_fresh_files_wait_and_files_are_read_once(self):
        self.ws.write("error-v1-responses-2026-12-03T100001-bbbbbbbb.log", request_log("{}", [], status=500), age=0)
        events, state = self.collect()
        self.assertEqual(events, [])
        os.utime(self.ws.logs / "error-v1-responses-2026-12-03T100001-bbbbbbbb.log", (time.time() - 10,) * 2)
        events, state = self.collect(state)
        self.assertEqual(len(events), 1)
        events, state = self.collect(state)
        self.assertEqual(events, [])

    def test_probe_noise_files_are_skipped(self):
        self.ws.write("error-claude-code-api-hello-2026-12-03T092658-16136.log", b"=== RESPONSE ===\nStatus: 404\n")
        events, _ = self.collect()
        self.assertEqual(events, [])


class MainLogTests(unittest.TestCase):
    def test_classification_and_noise(self):
        lines = [
            '[2026-12-03 03:28:17] [--------] [warn ] [account_policy_continuation.go:130] conversation ownership rejected model=gpt-6.2-sol component="account-policy-rejection" trace_id="01a239bb-0871-7ec1-8cca-d257306585f9" classification="unsafe_affinity_unavailable" session_hash="a1f6" binding_lookup="hit" continuation="previous_response_id"',
            '[2026-12-03 03:28:33] [30a34587] [warn ] [gin_logger.go:111] 409 |       45.385s |      192.0.2.10 | POST    "/v1/responses"',
            '[2026-12-03 03:28:34] [30a34588] [error] [gin_logger.go:109] 503 |       1.2s |      192.0.2.10 | POST    "/v1/responses"',
            '[2026-12-03 09:08:36] [--------] [warn ] [gin_logger.go:111] 404 |            0s |      192.0.2.11 | HEAD    "/claude-code/api/hello"',
            '[2026-12-03 03:27:59] [--------] [warn ] [host_callbacks.go:536] unsupported models excluded from routable catalog',
            '[2026-12-03 03:27:44] [757f3ada] [info ] [gin_logger.go:113] 200 |       10.383s |      192.0.2.10 | POST    "/v1/messages?beta=true"',
        ]
        events = cap.main_log_events(lines)
        self.assertEqual(len(events), 3)
        rejection, gin409, gin503 = events
        self.assertEqual(rejection["class"], "account_policy_rejection")
        self.assertFalse(rejection["visible"])
        self.assertEqual(rejection["continuation"], "previous_response_id")
        self.assertEqual(rejection["binding_lookup"], "hit")
        self.assertEqual(gin409["class"], "account_policy_rejection")
        self.assertTrue(gin409["visible"])
        self.assertEqual(gin409["trace"], "30a34587")
        self.assertEqual(gin503["class"], "upstream_transport")

    def test_cyber_policy_flag_is_content_policy(self):
        self.assertEqual(cap.classify("cyber_policy", "This content was flagged for possible cybersecurity risk.", "invalid_request"), "content_policy")

    def test_usage_policy_invalid_prompt_is_content_policy(self):
        msg = "Invalid prompt: your prompt was flagged as potentially violating our usage policy."
        self.assertEqual(cap.classify(msg, "invalid_prompt", "invalid_request_error"), "content_policy")

    def test_credit_handoff_refusals_are_not_regressions(self):
        for code in ("account_policy_owner_on_credits", "account_policy_owner_credit_floor"):
            self.assertEqual(cap.classify(code, "account-bound state cannot move"), "credit_handoff")
            self.assertNotIn("credit_handoff", cap.REGRESSION_CLASSES)
        self.assertEqual(cap.classify("account_policy_owner_unknown"), "account_policy_rejection")

    def test_truncated_client_upload_is_not_upstream_transport(self):
        self.assertEqual(cap.classify("Invalid request: unexpected EOF", "invalid_request_error"), "client_upload")
        self.assertEqual(cap.classify("read tcp: unexpected EOF"), "upstream_transport")

    def test_tail_follows_rotation_and_partial_lines(self):
        ws = Workspace()
        try:
            main = ws.logs / "main.log"
            main.write_text("a\nb\npart")
            state = {}
            self.assertEqual(cap.tail_file(state, "m", main, ws.logs, "main"), ["a", "b"])
            with open(main, "a") as f:
                f.write("ial\nc\n")
            main.rename(ws.logs / "main-2026-12-02.log")
            main.write_text("d\n")
            self.assertEqual(cap.tail_file(state, "m", main, ws.logs, "main"), ["partial", "c", "d"])
            self.assertEqual(cap.tail_file(state, "m", main, ws.logs, "main"), [])
        finally:
            ws.close()


class UsageAndCheckTests(unittest.TestCase):
    def test_usage_backfill_and_check(self):
        ws = Workspace()
        try:
            rows = [
                {"request_id": "r1", "provider": "codex", "credential_id": "codex-dev.json", "model": "gpt-6.2-sol", "requested_at": "2026-12-01T23:15:35Z", "failed": True, "status_code": 400, "latency_ms": 3345.2},
                {"request_id": "r2", "provider": "codex", "credential_id": "codex-dev.json", "model": "gpt-6.2-sol", "requested_at": "2026-12-01T23:16:00Z", "failed": False, "status_code": 0},
            ]
            (ws.usage / "usage.1.jsonl").write_text(json.dumps(rows[0]) + "\n")
            (ws.usage / "usage.jsonl").write_text(json.dumps(rows[1]) + "\n" + json.dumps({**rows[0], "request_id": "r3", "status_code": 0}) + "\n")
            state = {}
            events = [e for e in cap.collect_once(state, ws.logs, ws.usage) if e["source"] == "usage"]
            self.assertEqual([(e["request_id"], e["class"]) for e in events], [("r1", "invalid_request"), ("r3", "upstream_transport")])
            self.assertEqual([e for e in cap.collect_once(state, ws.logs, ws.usage) if e["source"] == "usage"], [])

            cap.append_events([
                {"source": "main_log", "time": "2026-12-03 03:28:17", "class": "account_policy_rejection", "visible": False},
            ], ws.out)
            with redirect_stdout(io.StringIO()):
                old = cap.OUT_DIR
                cap.OUT_DIR = ws.out
                try:
                    self.assertEqual(cap.cmd_check(type("A", (), {"since": "2026-12-01T00:00:00Z", "include_internal": False})()), 0)
                    self.assertEqual(cap.cmd_check(type("A", (), {"since": "2026-12-01T00:00:00Z", "include_internal": True})()), 1)
                    cap.append_events([{"source": "request_log", "time": "2026-12-03T06:22:50+01:00", "class": "wrong_account_state", "visible": True}], ws.out)
                    self.assertEqual(cap.cmd_check(type("A", (), {"since": "2026-12-01T00:00:00Z", "include_internal": False})()), 1)
                    self.assertEqual(cap.cmd_check(type("A", (), {"since": "2026-12-04T00:00:00Z", "include_internal": True})()), 0)
                    cap.cmd_report(type("A", (), {"since": None, "samples": 5})())
                finally:
                    cap.OUT_DIR = old
            self.assertEqual(oct((ws.out / "events-2026-12.jsonl").stat().st_mode & 0o777), "0o600")
        finally:
            ws.close()


if __name__ == "__main__":
    unittest.main()
