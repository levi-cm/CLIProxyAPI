"""Lab-free tests for the stream probe: completed, error (event or transport) and silent ends."""
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import threading
import unittest
from unittest import mock

import traffic


def chunk(text):
    data = text.encode()
    return f"{len(data):x}\r\n".encode() + data + b"\r\n"


def chat(text="hi", finish=None):
    return "data: " + json.dumps({"choices": [{"delta": {"content": text}, "finish_reason": finish}]}) + "\n\n"


def responses(kind, **fields):
    return "event: " + kind + "\ndata: " + json.dumps({"type": kind, **fields}) + "\n\n"


CHAT_DONE = [chat(), chat("", "stop"), "data: [DONE]\n\n"]
RESPONSES_DONE = [responses("response.output_text.delta", delta="hi"),
                  responses("response.completed", response={"status": "completed"})]
# Each body is a list of SSE pieces; "end" closes the chunked body cleanly and "cut" closes the socket.
BODIES = {
    "/chat-done": (200, CHAT_DONE, "end"),
    "/chat-silent": (200, [chat()], "end"),
    "/chat-cut": (200, [chat()], "cut"),
    "/chat-error": (200, [chat(), 'data: {"error":{"message":"fenced","type":"server_error"}}\n\n',
                          "data: [DONE]\n\n"], "end"),
    "/chat-error-cut": (200, [chat(), 'data: {"error":{"message":"fenced"}}\n\n'], "cut"),
    "/chat-done-no-stop": (200, [chat(), "data: [DONE]\n\n"], "end"),
    "/responses-done": (200, RESPONSES_DONE, "end"),
    "/responses-failed": (200, [RESPONSES_DONE[0], responses("response.failed", response={
        "status": "failed", "error": {"code": "server_error"}})], "end"),
    "/responses-error": (200, [RESPONSES_DONE[0], responses("error", code="fenced", message="fenced")], "end"),
    "/responses-silent": (200, [RESPONSES_DONE[0]], "end"),
    "/fenced": (503, ['{"error":"fenced","reason":"writer_authority_lost"}'], "end"),
}


class Handler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def do_POST(self):
        self.rfile.read(int(self.headers["Content-Length"]))
        status, pieces, end = BODIES[self.server.route]
        self.send_response(status)
        if status != 200:
            body = "".join(pieces).encode()
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)
            return
        self.send_header("Content-Type", "text/event-stream")
        self.send_header("Transfer-Encoding", "chunked")
        self.end_headers()
        for piece in pieces:
            self.wfile.write(chunk(piece))
        if end == "end":
            self.wfile.write(b"0\r\n\r\n")
        self.wfile.flush()
        self.close_connection = True

    def log_message(self, *args):
        pass


class StreamRequestTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        cls.thread = threading.Thread(target=cls.server.serve_forever, daemon=True)
        cls.thread.start()

    @classmethod
    def tearDownClass(cls):
        cls.server.shutdown()
        cls.server.server_close()

    def request(self, kind, route):
        self.server.route = route
        with mock.patch.object(traffic, "FORWARDER", f"http://127.0.0.1:{self.server.server_port}"):
            return traffic.stream_request(kind, "fixture", attribute=lambda _: "a", timeout=5)

    def check(self, kind, route, outcome, error_kind=""):
        row = self.request(kind, route)
        self.assertEqual((row["outcome"], row["error_kind"]), (outcome, error_kind), row)
        self.assertEqual(row["ok"], outcome == "completed")
        self.assertGreaterEqual(row["ended_ns"], row["started_ns"])
        return row

    def test_chat_completed(self):
        row = self.check("chat-sse", "/chat-done", "completed")
        self.assertEqual(row["backend"], "a")

    def test_chat_clean_end_without_done_is_silent(self):
        self.check("chat-sse", "/chat-silent", "silent")

    def test_chat_done_before_finish_is_silent(self):
        self.check("chat-sse", "/chat-done-no-stop", "silent")

    def test_chat_cut_is_transport_error(self):
        row = self.check("chat-sse", "/chat-cut", "error", "transport")
        self.assertIn("IncompleteRead", row["detail"])

    def test_chat_error_event(self):
        row = self.check("chat-sse", "/chat-error", "error", "event")
        self.assertIn("fenced", row["detail"])

    def test_chat_error_event_then_cut(self):
        self.check("chat-sse", "/chat-error-cut", "error", "event+transport")

    def test_responses_completed(self):
        self.check("responses-sse", "/responses-done", "completed")

    def test_responses_failed_event(self):
        self.check("responses-sse", "/responses-failed", "error", "event")

    def test_responses_error_event(self):
        self.check("responses-sse", "/responses-error", "error", "event")

    def test_responses_silent(self):
        self.check("responses-sse", "/responses-silent", "silent")

    def test_status_error(self):
        row = self.check("chat-sse", "/fenced", "error", "status")
        self.assertEqual(row["status"], 503)
        self.assertIn("writer_authority_lost", row["detail"])

    def test_connection_refused_is_transport_error(self):
        closed = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        port = closed.server_port
        closed.server_close()
        with mock.patch.object(traffic, "FORWARDER", f"http://127.0.0.1:{port}"):
            row = traffic.stream_request("chat-sse", "fixture", attribute=lambda _: "", timeout=5)
        self.assertEqual((row["status"], row["outcome"], row["error_kind"]), (0, "error", "transport"))


class StreamOutcomeTests(unittest.TestCase):
    def test_counts_after_cutoff(self):
        rows = [{"ended_ns": 5, "outcome": "silent"},
                {"ended_ns": 10, "outcome": "completed"},
                {"ended_ns": 11, "outcome": "error", "error_kind": "transport"},
                {"ended_ns": 12, "outcome": "error", "error_kind": "transport"},
                {"ended_ns": 13, "outcome": "error", "error_kind": "status"},
                {"ended_ns": 14, "outcome": "silent"},
                {"ended_ns": 15, "outcome": ""}]
        self.assertEqual(traffic.stream_outcomes(rows, after_ns=10), {
            "completed": 1, "error": 3, "silent": 1, "error_kinds": {"transport": 2, "status": 1}})
        self.assertEqual(traffic.stream_outcomes(rows)["silent"], 2)

    def test_probe_ignores_comments_and_bad_json(self):
        probe = traffic.StreamProbe("chat-sse")
        for line in (b": keepalive\n", b"data: {not json\n", b'data: "text"\n'):
            self.assertFalse(probe.feed(line))
        self.assertEqual(probe.result()["outcome"], "silent")


if __name__ == "__main__":
    unittest.main()
