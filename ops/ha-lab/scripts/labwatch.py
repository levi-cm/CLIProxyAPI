"""Background evidence for the continuity, restart and soak drills.

Evidence wraps drill.Sampler (fixture load through the forwarder plus agent
status on both sites) and adds proxy /readyz on both sites, sampled etcd
authority, and the fake provider's request log. close() returns the bundle
that invariants.evaluate() checks. Requires the drill.sh environment.
"""
from concurrent.futures import ThreadPoolExecutor
import json
import os
import subprocess
import threading
import time

import drill as lab
import invariants
from traffic import boottime_ns, http

PAGE = 1024


class FakeLog:
    """Pages GET /_fake/requests by completion index. Thread-safe."""

    def __init__(self):
        self.lock = threading.Lock()
        self.entries = []
        self.problems = []
        # A cursor beyond every entry returns no rows; last_index is then the total.
        self.cursor = int(self.page(2**62, 1).get("last_index", 0))

    @staticmethod
    def page(after, limit=PAGE):
        code, body = http(f"{os.environ['FAKE_PROVIDER_URL']}/_fake/requests?after={after}&limit={limit}",
                          timeout=3)
        if code != 200:
            raise RuntimeError(f"Fake-provider request log unreachable (HTTP {code})")
        return lab.decoded(body)

    def fetch(self):
        """Append and return entries completed since the last fetch."""
        with self.lock:
            new = []
            while True:
                page = self.page(self.cursor)
                rows = page.get("requests") or []
                last = int(page.get("last_index", 0))
                if last < self.cursor:
                    self.problems.append(f"Fake provider restarted (log index {last} < cursor {self.cursor}); "
                                         "requests before the restart may be missing")
                    self.cursor = 0
                    continue
                if rows and rows[0]["index"] > self.cursor + 1:
                    self.problems.append(f"Fake-provider log dropped entries {self.cursor + 1}..{rows[0]['index'] - 1}")
                new += rows
                if rows:
                    self.cursor = rows[-1]["index"]
                if len(rows) < PAGE:
                    break
            self.entries += new
            return new


def final_state():
    """Authority entry, agent status and /readyz of both sites, for invariants.final_topology."""
    return {"entry": lab.authority()["entry"], "status": {site: lab.agent(site) for site in lab.SITES},
            "readyz": {site: lab.ready(site) for site in lab.SITES}}


def settled_topology(maximum=60):
    """Wait up to maximum seconds for one writer plus one standby; return (state, problems)."""
    end = time.monotonic() + maximum
    while True:
        try:
            state = final_state()
            problems = invariants.final_topology(state["entry"], state["status"], state["readyz"])
        except (RuntimeError, OSError, subprocess.TimeoutExpired) as error:
            state, problems = None, [f"Final state unreadable: {error}"]
        if not problems or time.monotonic() >= end:
            return state, problems
        time.sleep(0.5)


def readyz_sample(site):
    start = boottime_ns()
    code, body = http(f"http://{lab.SITES[site]}:8317/readyz", timeout=0.3, include_errors=True)
    body = lab.decoded(body)
    return {"site": site, "start_ns": start, "end_ns": boottime_ns(), "code": code,
            "state": body.get("state"), "incarnation": body.get("incarnation")}


class Evidence:
    """Collect drill evidence until close(). Use as a context manager."""

    def __init__(self, folder, readyz_interval=0.1, authority_interval=0.25, log_interval=1.0):
        self.folder = folder
        self.stop = threading.Event()
        self.readyz, self.authority, self.errors = [], [], []
        self.offset_ns = time.time_ns() - boottime_ns()
        self.log = FakeLog()
        self.initial = lab.authority()
        self.pool = ThreadPoolExecutor(max_workers=10)
        self.sampler = lab.Sampler(self.pool, folder)
        self.jobs = [self.pool.submit(self.poll_readyz, site, readyz_interval) for site in lab.SITES]
        self.jobs += [self.pool.submit(self.poll_authority, authority_interval),
                      self.pool.submit(self.poll_log, log_interval)]
        self.bundle = None

    def __enter__(self):
        return self

    def __exit__(self, *_):
        if self.bundle is None:
            try:
                self.close()
            except Exception as error:  # Keep the original exception, if any.
                self.errors.append(f"Evidence close failed: {error}")
        self.pool.shutdown(wait=True)

    @property
    def traffic(self):
        return self.sampler.traffic

    @property
    def status(self):
        return self.sampler.status

    def poll_readyz(self, site, interval):
        while not self.stop.is_set():
            self.readyz.append(readyz_sample(site))
            self.stop.wait(interval)

    def poll_authority(self, interval):
        while not self.stop.is_set():
            start = boottime_ns()
            try:
                row = lab.authority()
                row["at_ns"] = start
                self.authority.append(row)
            except (RuntimeError, ValueError, KeyError, OSError, subprocess.TimeoutExpired) as error:
                self.errors.append(f"authority poll at {start}: {error}")
            self.stop.wait(interval)

    def poll_log(self, interval):
        while not self.stop.is_set():
            try:
                self.log.fetch()
            except (RuntimeError, ValueError, KeyError) as error:
                self.errors.append(f"fake log poll: {error}")
            self.stop.wait(interval)

    def first_success(self, since_ns, backend=None):
        return invariants.first_success(list(self.traffic), since_ns, backend)

    def close(self):
        """Stop sampling and return the evidence bundle (without the final state)."""
        self.stop.set()
        try:
            self.sampler.close()
        except (RuntimeError, OSError) as error:
            self.errors.append(f"Load sampler: {error}")
        for job in self.jobs:
            job.result()
        notes = []
        try:
            self.log.fetch()
        except (RuntimeError, ValueError, KeyError) as error:
            notes.append(f"Final fake log fetch failed: {error}")
        end = None
        try:
            end = lab.authority()
            history = lab.authority_history(self.initial, end)
            exact = True
        except (RuntimeError, ValueError, KeyError, OSError, subprocess.TimeoutExpired) as error:
            notes.append(f"Exact authority history unavailable ({error}); using sampled history")
            history = [self.initial] + [{"revision": r["revision"], "entry": r["entry"]} for r in self.authority]
            if end:
                history.append(end)
            exact = False
        drift = abs(time.time_ns() - boottime_ns() - self.offset_ns)
        if drift > 2_000_000:
            notes.append(f"Wall/boottime offset drifted {drift / 1e6:.1f} ms; provider arrival checks are approximate")
        self.bundle = {
            "history": history, "history_exact": exact, "status": list(self.status), "readyz": list(self.readyz),
            "requests": list(self.log.entries), "sites_by_ip": {ip: site for site, ip in lab.SITES.items()},
            "offset_ns": self.offset_ns, "slack_ns": 0, "log_gaps": self.log.problems + notes,
            "authority_samples": self.authority, "collector_errors": self.errors,
        }
        return self.bundle

    def save(self, name="evidence.json", **extra):
        data = dict(self.bundle or {}, traffic=list(self.traffic), **extra)
        (self.folder / name).write_text(json.dumps(data, indent=1, default=str) + "\n")
