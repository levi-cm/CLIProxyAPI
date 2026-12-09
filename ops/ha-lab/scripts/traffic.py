"""Fixture requests and the CSV format shared by load.sh and the drills."""
import argparse
from contextlib import nullcontext
import csv
from http.client import HTTPConnection, HTTPException
import json
import os
from pathlib import Path
import signal
import sys
import time
from datetime import datetime, timezone
from urllib.error import HTTPError, URLError
from urllib.parse import urlsplit
from urllib.request import HTTPRedirectHandler, ProxyHandler, Request, build_opener

FORWARDER = "http://127.0.0.1:28317"
STREAM_KINDS = ("chat-sse", "responses-sse")
CSV_FIELDS = ("timestamp", "status", "latency_ms", "backend", "started_ns", "ended_ns")


def boottime_ns():
    return time.clock_gettime_ns(time.CLOCK_BOOTTIME)


def timestamp(ns):
    return datetime.fromtimestamp(ns / 1_000_000_000, timezone.utc).isoformat(timespec="milliseconds")


class NoRedirect(HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None


def http(url, *, key=None, data=None, timeout=0.5, headers=None, include_errors=False):
    request_headers = dict(headers or {})
    if key:
        request_headers["Authorization"] = f"Bearer {key}"
    if data is not None:
        request_headers["Content-Type"] = "application/json"
        data = json.dumps(data).encode()
    request = Request(url, data, request_headers)
    try:
        with build_opener(ProxyHandler({}), NoRedirect()).open(request, timeout=timeout) as response:
            return response.status, response.read()
    except HTTPError as error:
        with error:
            return error.code, error.read(4096) if include_errors else b""
    except (OSError, URLError, HTTPException):
        return 0, b""


def attribution(payload):
    """Return the serving site a or b from a fake-provider payload, or "" when it is not one."""
    if not isinstance(payload, dict) or payload.get("fake_key") != os.environ["LAB_PROVIDER_KEY"]:
        return ""
    return {os.environ["NODE_A_IP"]: "a", os.environ["NODE_B_IP"]: "b"}.get(payload.get("fake_source"), "")


def load_request():
    start = boottime_ns()
    code, body = http(
        FORWARDER + "/v1/chat/completions",
        key=os.environ["LAB_CLIENT_KEY"], timeout=13,
        data={"model": "lab-small", "messages": [{"role": "user", "content": "fixture"}], "max_tokens": 1},
        headers={"X-Fake-Delay-Ms": "0"},
    )
    end = boottime_ns()
    backend = ""
    if code == 200:
        try:
            backend = attribution(json.loads(body))
        except ValueError:
            pass
    return {
        "timestamp": timestamp(time.time_ns()), "status": code,
        "latency_ms": round((end - start) / 1_000_000, 2), "backend": backend,
        "started_ns": start, "ended_ns": end,
    }


def error_event(event):
    """True for a chat SSE error chunk or a Responses error or response.failed event."""
    return isinstance(event.get("error"), dict) or event.get("type") in ("error", "response.failed")


class StreamProbe:
    """Sort one SSE body into completed, error (an error event or a transport abort) or silent.

    A silent end is a clean end of the body with neither a completion nor an
    error event: the client cannot tell a cut stream from a short answer.
    """

    def __init__(self, kind, attribute=None):
        self.kind = kind
        self.attribute = attribute or (lambda _: "")
        self.backend = ""
        self.stopped = self.completed = False
        self.event_error = self.end = ""

    def feed(self, line):
        """Read one body line; return True once the stream reached its last event."""
        if not line.startswith(b"data: "):
            return False
        payload = line[6:].strip()
        if payload == b"[DONE]":
            self.completed = self.kind == "chat-sse" and self.stopped and not self.event_error
            self.end = "" if self.completed else "[DONE] without a finished answer"
            return True
        try:
            event = json.loads(payload)
        except ValueError:
            event = None
        if not isinstance(event, dict):
            return False
        if error_event(event):
            self.event_error = self.event_error or json.dumps(event.get("error") or event)[:160]
            return False
        self.backend = self.backend or self.attribute(event)
        if self.kind == "chat-sse":
            self.stopped = self.stopped or any(c.get("finish_reason") == "stop" for c in event.get("choices") or [])
        elif event.get("type") == "response.completed":
            status = (event.get("response") or {}).get("status")
            self.completed = status == "completed" and not self.event_error
            self.end = "" if self.completed else f"response.completed with status {status}"
            return True
        return False

    def result(self, transport=""):
        kinds = [k for k, v in (("event", self.event_error), ("transport", transport)) if v]
        if self.completed:
            outcome, detail = "completed", ""
        elif kinds:
            outcome, detail = "error", self.event_error or transport
        else:
            outcome, detail = "silent", self.end or "stream ended before completion"
        return {"backend": self.backend, "ok": outcome == "completed", "outcome": outcome,
                "error_kind": "+".join(kinds) if outcome == "error" else "", "detail": detail}


def stream_request(kind, key, *, attribute=attribution, timeout=15, delay_ms="60"):
    """Send one streaming request through the forwarder and classify how its body ended."""
    if kind == "chat-sse":
        path = "/v1/chat/completions"
        data = {"model": "lab-small", "messages": [{"role": "user", "content": "fixture"}],
                "max_tokens": 8, "stream": True}
    else:
        path = "/v1/responses"
        data = {"model": "lab-small", "input": "fixture", "stream": True, "max_output_tokens": 8}
    row = {"kind": kind, "status": 0, "started_ns": boottime_ns(), "ended_ns": 0, "backend": "", "detail": "",
           "ok": False, "outcome": "", "error_kind": ""}
    address = urlsplit(FORWARDER)
    conn = HTTPConnection(address.hostname, address.port, timeout=timeout)
    probe, transport = StreamProbe(kind, attribute), ""
    try:
        conn.request("POST", path, json.dumps(data),
                     {"Authorization": f"Bearer {key}", "Content-Type": "application/json",
                      "X-Fake-Delay-Ms": delay_ms})
        response = conn.getresponse()
        row["status"] = response.status
        if response.status != 200:
            row.update(outcome="error", error_kind="status",
                       detail=response.read(160).decode(errors="replace").strip())
            return row
        # read1 raises IncompleteRead on a chunked body cut before its last chunk;
        # HTTPResponse.readline would report that cut as a clean end.
        pending, finished = b"", False
        while not finished:
            data = response.read1(65536)
            if not data:
                probe.feed(pending)
                break
            *lines, pending = (pending + data).split(b"\n")
            finished = any(probe.feed(line) for line in lines)
    except (OSError, HTTPException, ValueError) as error:
        transport = f"{type(error).__name__}: {error}"[:160]
    finally:
        conn.close()
        row["ended_ns"] = boottime_ns()
    if row["outcome"] != "error":
        row.update(probe.result(transport))
    return row


def stream_outcomes(rows, after_ns=0):
    """Count stream outcomes that ended at or after after_ns: completed, silent and errors by kind."""
    counts = {"completed": 0, "error": 0, "silent": 0, "error_kinds": {}}
    for row in rows:
        if row["ended_ns"] < after_ns or not row.get("outcome"):
            continue
        counts[row["outcome"]] += 1
        if row["outcome"] == "error":
            kinds = counts["error_kinds"]
            kinds[row["error_kind"]] = kinds.get(row["error_kind"], 0) + 1
    return counts


def csv_writer(file):
    writer = csv.DictWriter(file, fieldnames=CSV_FIELDS, extrasaction="ignore")
    writer.writeheader()
    file.flush()
    return writer


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("csv", type=Path, help="new CSV file, or - for standard output")
    parser.add_argument("--count", type=int, default=0, help="0 runs until interrupted")
    parser.add_argument("--interval", type=float, default=0.05, help="seconds between requests")
    args = parser.parse_args()
    if args.count < 0 or args.interval < 0:
        parser.error("count and interval must be nonnegative")
    stopping = False

    def stop(*_):
        nonlocal stopping
        stopping = True

    signal.signal(signal.SIGINT, stop)
    signal.signal(signal.SIGTERM, stop)
    output = nullcontext(sys.stdout) if args.csv == Path("-") else args.csv.open("x", newline="")
    with output as file:
        writer = csv_writer(file)
        rows = 0
        while not stopping and (args.count == 0 or rows < args.count):
            writer.writerow(load_request())
            file.flush()
            rows += 1
            time.sleep(args.interval)


if __name__ == "__main__":
    main()
