"""Fixture requests and the CSV format shared by load.sh and the drills."""
import argparse
from contextlib import nullcontext
import csv
from http.client import HTTPException
import json
import os
from pathlib import Path
import signal
import sys
import time
from datetime import datetime, timezone
from urllib.error import HTTPError, URLError
from urllib.request import HTTPRedirectHandler, ProxyHandler, Request, build_opener

FORWARDER = "http://127.0.0.1:28317"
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
            payload = json.loads(body)
            if payload["fake_key"] != os.environ["LAB_PROVIDER_KEY"]:
                raise ValueError("unexpected fixture API key")
            backend = {
                os.environ["NODE_A_IP"]: "a",
                os.environ["NODE_B_IP"]: "b",
            }.get(payload["fake_source"], "")
        except (TypeError, ValueError, KeyError):
            pass
    return {
        "timestamp": timestamp(time.time_ns()), "status": code,
        "latency_ms": round((end - start) / 1_000_000, 2), "backend": backend,
        "started_ns": start, "ended_ns": end,
    }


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
