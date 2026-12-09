"""Run etcd member faults under steady chat, chat SSE and Responses SSE load.

Cases (spec section 6.8, lab brief E1-E6):
  e1  stop member a, b, w and the current leader for 60 s each
  e2  pause the etcd leader for 10 s
  e3  stop two members (rotating pairs) for 30 s, then start them
  e4  restart all three members concurrently
  e5  run an operator command under load (--command, e.g. witness replacement)
  e6  pause the etcd leader for 6 s with netem on every voter (--checkpoint off|on)

Every run checks the authority, serving and provider invariants and restores
one A writer, one B standby and a successful chat request before the next run.
"""
import argparse
from concurrent.futures import ThreadPoolExecutor
from datetime import datetime
import gzip
from http.client import HTTPConnection, HTTPException, HTTPSConnection
import json
import os
from pathlib import Path
import re
import signal
import ssl
import statistics
import subprocess
import sys
import threading
import time

import drill as lab
from traffic import FORWARDER, boottime_ns, http, timestamp

KEY = os.environ["LAB_CLIENT_KEY"]
PROVIDER_KEY = os.environ["LAB_PROVIDER_KEY"]
MEMBERS = ("a", "b", "w")
KINDS = ("chat", "chat-sse", "responses-sse")
D_NS = 4_000_000_000
PAIRS = (("a", "b"), ("a", "w"), ("b", "w"))
CASES = {
    "e1": {"runs": 1, "hold": 60},
    "e2": {"runs": 5, "hold": 10},
    "e3": {"runs": 5, "hold": 30},
    "e4": {"runs": 3, "hold": 0},
    "e5": {"runs": 1, "hold": 0},
    "e6": {"runs": 5, "hold": 6},
}
QUICK = [arg if arg != "--command-timeout=2s" else "--command-timeout=1s" for arg in lab.ETCDCTL]
ETCD_ENV = {k: v for k, v in os.environ.items() if not k.startswith("ETCDCTL_")}
STALL_MESSAGES = ("slow fdatasync", "leader failed to send out heartbeat",
                  "waiting for ReadIndex response took too long", "apply request took too long")


def container(member):
    if member not in MEMBERS:
        raise ValueError(f"Unknown etcd member {member}")
    return f"cliproxy-lab-etcd-{member}"


def fault(action, member):
    lab.run([str(lab.LAB / "scripts/fault.sh"), action, container(member)], timeout=45)


def restart_all():
    for member in MEMBERS:
        label = lab.run(["docker", "container", "inspect", "-f",
                         '{{index .Config.Labels "cliproxy.lab/owned"}}', container(member)])
        if label.strip() != "true":
            raise RuntimeError(f"{container(member)} is not a lab-owned container")
    # docker restart with several names restarts them one after another and
    # keeps quorum. Separate processes take all three members down together.
    processes = [subprocess.Popen(["docker", "restart", "-t", "10", container(m)], text=True,
                                  stdout=subprocess.DEVNULL, stderr=subprocess.PIPE) for m in MEMBERS]
    problems = []
    for member, process in zip(MEMBERS, processes):
        _, err = process.communicate(timeout=60)
        if process.returncode:
            problems.append(f"{member}: {err.strip()}")
    if problems:
        raise RuntimeError("docker restart failed: " + "; ".join(problems))


def etcd_quorum():
    try:
        return subprocess.run(QUICK + ["get", lab.AUTHORITY, "--keys-only"], capture_output=True,
                              timeout=3, env=ETCD_ENV).returncode == 0
    except subprocess.TimeoutExpired:
        return False


def etcd_healthy():
    try:
        result = subprocess.run(QUICK + ["endpoint", "health"], capture_output=True, text=True,
                                timeout=4, env=ETCD_ENV)
        rows = json.loads(result.stdout or "[]")
    except (subprocess.TimeoutExpired, ValueError):
        return False
    return result.returncode == 0 and len(rows) == 3 and all(row.get("health") for row in rows)


def etcd_metrics():
    """Per-member lease expiry and leadership counters; a member that is down reports nothing."""
    names = ("etcd_debugging_server_lease_expired_total", "etcd_server_is_leader",
             "etcd_server_leader_changes_seen_total", "etcd_server_proposals_failed_total")
    context = ssl.create_default_context(cafile=os.environ["ETCD_CA"])
    context.load_cert_chain(os.environ["ETCD_CLIENT_CERT"], os.environ["ETCD_CLIENT_KEY"])
    metrics = {}
    for index, member in enumerate(MEMBERS):
        connection = HTTPSConnection("127.0.0.1", 12371 + index, timeout=2, context=context)
        try:
            connection.request("GET", "/metrics")
            text = connection.getresponse().read().decode()
        except (OSError, HTTPException):
            continue
        finally:
            connection.close()
        metrics[member] = {line.split()[0]: float(line.split()[1]) for line in text.splitlines()
                           if line.split(" ", 1)[0] in names}
    return metrics


def lease_expired_delta(before, after):
    """Leases each member revoked through its own expiry path; a reset counter means the member restarted."""
    name = "etcd_debugging_server_lease_expired_total"
    delta = {}
    for member, values in after.items():
        start = before.get(member, {}).get(name)
        end = values.get(name, 0)
        delta[member] = int(end - start) if start is not None and end >= start else f"{int(end)} since restart"
    return delta


def checkpoint_flags():
    flags = {}
    for member in MEMBERS:
        args = json.loads(lab.run(["docker", "container", "inspect", "-f", "{{json .Args}}", container(member)]))
        flags[member] = sorted(a for a in args if "eckpoint" in a)
    return flags


def unix_ns(iso):
    head, _, fraction = iso.rstrip("Z").partition(".")
    digits = (fraction.split("+")[0] + "000000000")[:9]
    return int(datetime.fromisoformat(head + "+00:00").timestamp()) * 10**9 + int(digits)


def attribution(payload):
    if not isinstance(payload, dict) or payload.get("fake_key") != PROVIDER_KEY:
        return ""
    return {os.environ["NODE_A_IP"]: "a", os.environ["NODE_B_IP"]: "b"}.get(payload.get("fake_source"), "")


def chat_request():
    start = boottime_ns()
    code, body = http(FORWARDER + "/v1/chat/completions", key=KEY, timeout=13, include_errors=True,
                      data={"model": "lab-small", "messages": [{"role": "user", "content": "fixture"}],
                            "max_tokens": 1},
                      headers={"X-Fake-Delay-Ms": "0"})
    row = {"status": code, "started_ns": start, "ended_ns": boottime_ns(), "backend": "", "detail": ""}
    if code == 200:
        row["backend"] = attribution(lab.decoded(body))
    else:
        row["detail"] = body[:160].decode(errors="replace").strip()
    row["ok"] = bool(row["backend"])
    return row


def stream_request(kind):
    if kind == "chat-sse":
        path = "/v1/chat/completions"
        data = {"model": "lab-small", "messages": [{"role": "user", "content": "fixture"}],
                "max_tokens": 8, "stream": True}
    else:
        path = "/v1/responses"
        data = {"model": "lab-small", "input": "fixture", "stream": True, "max_output_tokens": 8}
    row = {"status": 0, "started_ns": boottime_ns(), "ended_ns": 0, "backend": "", "detail": "", "ok": False}
    conn = HTTPConnection("127.0.0.1", 28317, timeout=15)
    try:
        conn.request("POST", path, json.dumps(data),
                     {"Authorization": f"Bearer {KEY}", "Content-Type": "application/json",
                      "X-Fake-Delay-Ms": "60"})
        response = conn.getresponse()
        row["status"] = response.status
        if response.status != 200:
            row["detail"] = response.read(160).decode(errors="replace").strip()
            return row
        stopped = done = False
        for line in iter(response.readline, b""):
            if not line.startswith(b"data: "):
                continue
            payload = line[6:].strip()
            if payload == b"[DONE]":
                done = stopped
                break
            event = lab.decoded(payload)
            row["backend"] = row["backend"] or attribution(event)
            if kind == "chat-sse":
                stopped = stopped or any(c.get("finish_reason") == "stop" for c in event.get("choices") or [])
            elif event.get("type") == "response.completed":
                done = (event.get("response") or {}).get("status") == "completed"
                break
        row["ok"] = done
        if not done:
            row["detail"] = "stream ended before completion"
    except (OSError, HTTPException, ValueError) as error:
        row["detail"] = f"{type(error).__name__}: {error}"[:160]
    finally:
        conn.close()
        row["ended_ns"] = boottime_ns()
    return row


def probe_ready(site):
    start = boottime_ns()
    code, body = http(f"http://{lab.SITES[site]}:8317/readyz", timeout=0.15, include_errors=True)
    return {"start_ns": start, "end_ns": boottime_ns(), "status": code, "body": lab.decoded(body)}


def read_psi():
    values = {}
    for line in Path("/proc/pressure/io").read_text().splitlines():
        kind, *fields = line.split()
        values[kind] = {k: float(v) for k, v in (f.split("=") for f in fields)}
    return values


class Load:
    """Client load plus agent, readiness, provider, forwarder and PSI samplers."""

    def __init__(self, pool):
        self.pool = pool
        self.stop = threading.Event()
        self.rows = {kind: [] for kind in KINDS}
        self.status, self.ready, self.provider, self.forwarder, self.psi = [], [], [], [], []
        self.jobs = [pool.submit(self.loop, "chat", chat_request),
                     pool.submit(self.loop, "chat-sse", lambda: stream_request("chat-sse")),
                     pool.submit(self.loop, "responses-sse", lambda: stream_request("responses-sse")),
                     pool.submit(self.sample, self.status, 0.075, lambda: self.pair(lab.agent)),
                     pool.submit(self.sample, self.ready, 0.05, lambda: self.pair(probe_ready)),
                     pool.submit(self.sample, self.provider, 0.1, self.provider_sample),
                     pool.submit(self.sample, self.forwarder, 0.1, self.forwarder_sample),
                     pool.submit(self.sample, self.psi, 1.0, lambda: {"ns": boottime_ns(), **read_psi()})]

    def pair(self, function):
        other = self.pool.submit(function, "b")
        return {"a": function("a"), "b": other.result()}

    def loop(self, kind, request):
        while not self.stop.is_set():
            self.rows[kind].append(request())
            self.stop.wait(0.05)

    def sample(self, target, interval, function):
        while not self.stop.is_set():
            try:
                target.append(function())
            except (RuntimeError, OSError, ValueError) as error:
                target.append({"error": str(error), "ns": boottime_ns()})
            self.stop.wait(interval)

    @staticmethod
    def provider_sample():
        start = boottime_ns()
        snapshot = lab.provider()
        row = {"start_ns": start, "end_ns": boottime_ns(), "epoch": snapshot.get("epoch")}
        for site, ip in lab.SITES.items():
            entry = snapshot.get("by_source_ip", {}).get(ip, {})
            row[site] = {"requests": entry.get("requests", 0), "last": entry.get("last", {}).get("at_unix_ns", 0)}
        return row

    @staticmethod
    def forwarder_sample():
        start = boottime_ns()
        code, body = http(FORWARDER + "/forwarder/status", timeout=0.3)
        return {"ns": start, "status": code, "body": lab.decoded(body)}

    def succeeded(self, kind, after_ns=0, backend=None):
        return next((r for r in self.rows[kind] if r["ok"] and r["ended_ns"] >= after_ns and
                     (backend is None or r["backend"] == backend)), None)

    def close(self):
        self.stop.set()
        for job in self.jobs:
            job.result(timeout=40)
        self.status = [p for p in self.status if "error" not in p]
        self.ready = [p for p in self.ready if "error" not in p]


def transitions_of(load, since_unix_ns):
    seen = {}
    for pair in load.status:
        for site, sample in pair.items():
            for row in sample["body"].get("last_transitions") or []:
                at = unix_ns(row["at"])
                if at >= since_unix_ns:
                    seen[(site, row["at"], row["role"], row["reason"])] = {
                        "site": site, "at": row["at"], "at_unix_ns": at, "role": row["role"],
                        "incarnation": row["incarnation"], "reason": row["reason"]}
    return sorted(seen.values(), key=lambda r: r["at_unix_ns"])


def deadlines(load, site):
    values = []
    for pair in load.status:
        sample = pair[site]
        deadline = sample["body"].get("valid_until_boottime_ns") if lab.status_writer(sample) else 0
        if deadline and (not values or deadline != values[-1][0]):
            values.append((deadline, sample["body"].get("incarnation"), sample["end_ns"]))
    return values


def lease_start(load, site, deadline, incarnation, after_ns, offset):
    """Earliest instant a newly observed deadline proves a lease.

    A renewal sends at valid_until - D. A renewal right after acquisition can
    replace the first deadline before the status sampler sees it, so the agent's
    own last lease_confirmed transition after after_ns is the tighter bound: the
    proxy serves only after the agent publishes that confirmation.
    """
    send = deadline - D_NS
    confirms = [unix_ns(row["at"]) - offset for pair in load.status
                for row in pair[site]["body"].get("last_transitions") or []
                if row.get("reason") == "lease_confirmed" and row.get("incarnation") == incarnation]
    return max((at for at in confirms if after_ns < at < send), default=send)


def fence_windows(load, site, start_ns, end_ns, offset):
    """Intervals in which the site held no unexpired observed lease deadline.

    A later deadline proves a lease only from lease_start onward. The last
    window ends with the last status sample.
    """
    observed = deadlines(load, site)
    windows = []
    first = load.status[0][site] if load.status else None
    if not observed:
        return [(start_ns, end_ns)]
    if first is None or not lab.status_writer(first):
        windows.append((start_ns, lease_start(load, site, observed[0][0], observed[0][1], start_ns, offset)))
    for (deadline, _, _), (following, incarnation, _) in zip(observed, observed[1:]):
        start = lease_start(load, site, following, incarnation, deadline, offset)
        if start > deadline:
            windows.append((deadline, start))
    if observed[-1][0] < end_ns:
        windows.append((observed[-1][0], end_ns))
    return windows


def stall_summary(folder, since, until):
    summary = {}
    for member in MEMBERS:
        try:
            text = subprocess.run(["docker", "logs", "--since", since, "--until", until, container(member)],
                                  capture_output=True, text=True, timeout=30)
        except subprocess.TimeoutExpired:
            continue
        lines = text.stdout + text.stderr
        (folder / f"etcd-{member}.log").write_text(lines)
        counts, worst = {}, 0.0
        for line in lines.splitlines():
            row = lab.decoded(line)
            message = row.get("msg", "")
            for needle in STALL_MESSAGES:
                if message.startswith(needle):
                    counts[needle] = counts.get(needle, 0) + 1
                    if needle == "slow fdatasync":
                        match = re.match(r"([\d.]+)(ms|s)$", row.get("took", ""))
                        if match:
                            worst = max(worst, float(match.group(1)) / (1000 if match.group(2) == "ms" else 1))
        summary[member] = {"counts": counts, "max_fdatasync_s": round(worst, 3)}
    return summary


def pod_logs(folder, since):
    for site in lab.SITES:
        try:
            raw = json.loads(lab.run(lab.KUBECTL + ["get", "pods", "-l", f"app=cliproxy-{site}", "-o", "json"]))
            for pod in raw["items"]:
                name = pod["metadata"]["name"]
                for c in pod["spec"]["containers"]:
                    text = lab.run(lab.KUBECTL + ["logs", name, "-c", c["name"], "--timestamps",
                                                  f"--since-time={since}"], timeout=30)
                    (folder / f"{site}-{c['name']}.log").write_text(text)
        except (RuntimeError, subprocess.TimeoutExpired, ValueError, KeyError):
            pass


def analyze(result, load, before, after, history):
    errors = result["errors"]
    expect = result["expect"]

    def require(condition, problem):
        if not condition and problem not in errors:
            errors.append(problem)

    fault_ns, offset = result["fault_ns"], result["boottime_offset_ns"]
    recovery = result.get("recovery_ack_ns", fault_ns)

    # Authority history: one key, so etcd itself never holds two writers.
    transitions, previous = [], object()
    for row in history:
        if row["entry"] != previous:
            transitions.append(row["entry"])
            previous = row["entry"]
    result["authority"] = [f"{e['holder']}@{e['incarnation']}" if e else "none" for e in transitions]
    result["authority_changed"] = len(transitions) > 1
    result["winner"] = transitions[-1]["holder"] if transitions and transitions[-1] else None
    incarnations = [e["incarnation"] for e in transitions if e]
    require(incarnations == sorted(set(incarnations)), "Authority incarnations are not strictly increasing")
    require(all(e["lease"] and e["mod_revision"] == e["incarnation"] for e in transitions if e),
            "Authority entry without a lease, or rewritten in place")
    holders = {e["incarnation"]: e["holder"] for e in transitions if e}

    # Two-writer checks from agent status and from sampled /readyz rounds.
    for pair in load.status:
        valid = [site for site, s in pair.items()
                 if lab.status_writer(s) and (lab.observed_deadline(s) or 0) > s["end_ns"]]
        require(len(valid) <= 1, "One status round observed two writers with valid deadlines")
        for site in valid:
            inc = pair[site]["body"].get("incarnation")
            require(holders.get(inc, site) == site, f"Site {site} claimed incarnation {inc} held by another site")
    start_ns = load.status[0]["a"]["start_ns"] if load.status else fault_ns
    last_status_ns = load.status[-1]["a"]["end_ns"] if load.status else 0
    windows = {site: fence_windows(load, site, start_ns, last_status_ns, offset) for site in lab.SITES}
    result["fence_windows_s"] = {site: [[round((lo - fault_ns) / 1e9, 3), round((hi - fault_ns) / 1e9, 3)]
                                        for lo, hi in rows] for site, rows in windows.items()}
    for pair in load.ready:
        serving = [site for site, r in pair.items()
                   if r["status"] == 200 and r["body"].get("state") == "serving"]
        require(len(serving) <= 1, "One /readyz round observed two serving proxies")
        for site in serving:
            r = pair[site]
            inc = r["body"].get("incarnation")
            require(holders.get(inc, site) == site, f"Proxy {site} served incarnation {inc} held by another site")
            # Conservative: the whole probe lies inside a window without an observed lease.
            if any(lo < r["start_ns"] and r["end_ns"] < hi for lo, hi in windows[site]):
                result.setdefault("serving_without_lease_s", []).append(round((r["start_ns"] - fault_ns) / 1e9, 3))
                require(False, f"Proxy {site} reported serving without an unexpired observed deadline")

    # Provider arrivals while a site had no unexpired observed deadline: the
    # exact last-arrival times, plus counter increments between two reads that
    # both lie inside one window.
    for site in lab.SITES:
        baseline = before["by_source_ip"].get(lab.SITES[site], {}).get("last", {}).get("at_unix_ns", 0)
        arrivals = {row[site]["last"] for row in load.provider if site in row}
        arrivals.add(after["by_source_ip"].get(lab.SITES[site], {}).get("last", {}).get("at_unix_ns", 0))
        late = sorted(t - offset for t in arrivals if t > baseline and
                      any(lo < t - offset < hi for lo, hi in windows[site]))
        rows = [row for row in load.provider if site in row]
        for first_row, second_row in zip(rows, rows[1:]):
            if (second_row[site]["requests"] > first_row[site]["requests"] and
                    any(lo < first_row["start_ns"] and second_row["end_ns"] < hi for lo, hi in windows[site])):
                late.append(second_row["start_ns"])
        if late:
            result.setdefault("late_arrivals_s", {})[site] = [round((t - fault_ns) / 1e9, 3) for t in sorted(late)[:5]]
        require(not late, f"Provider saw {site.upper()} traffic without an unexpired observed deadline")
    require(before["epoch"] == after["epoch"], "Provider counters were reset during the run")

    # Renewal gap of the initial writer A, from distinct published deadlines. A
    # hole in A's status samples (sampler or agent stalled) can hide renewals,
    # so a gap that spans a hole longer than one renewal interval is unresolved.
    sightings = []
    for pair in load.status:
        sample = pair["a"]
        deadline = sample["body"].get("valid_until_boottime_ns") if lab.status_writer(sample) else 0
        if not deadline:
            continue
        if sightings and sightings[-1][0] == deadline:
            sightings[-1][2] = sample["end_ns"]
        else:
            sightings.append([deadline, sample["start_ns"], sample["end_ns"]])
    sightings = [s for s in sightings if s[2] >= fault_ns - 2_000_000_000]
    answered = [p["a"]["start_ns"] for p in load.status if p["a"]["status"] == 200]
    resolved, unresolved = [], []
    for first, second in zip(sightings, sightings[1:]):
        points = [first[2]] + [t for t in answered if first[2] < t < second[1]] + [second[1]]
        hole = max(b - a for a, b in zip(points, points[1:])) / 1e9
        gap = (second[0] - first[0]) / 1e9
        (unresolved if hole > 0.6 else resolved).append((gap, hole))
    result["renewal_gap_s"] = round(max(resolved)[0], 3) if resolved else None
    if unresolved:
        gap, hole = max(unresolved)
        result["renewal_gap_unresolved"] = {"gap_s": round(gap, 3), "sample_hole_s": round(hole, 3)}
    observed = [d for d in deadlines(load, "a") if d[2] >= fault_ns - 2_000_000_000]
    margins = [lab.observed_deadline(p["a"]) - p["a"]["end_ns"] for p in load.status
               if lab.status_writer(p["a"]) and p["a"]["end_ns"] >= fault_ns and lab.observed_deadline(p["a"])]
    result["min_margin_ms"] = round(min(margins) / 1e6) if margins else None
    if observed and not lab.status_writer(load.status[-1]["a"]):
        result["renewal_gap_open_s"] = round((last_status_ns - (observed[-1][0] - D_NS)) / 1e9, 3)

    # Self-fences and the old writer's fence time against its deadline.
    since = fault_ns + offset
    fences = []
    rows = transitions_of(load, since)
    for i, row in enumerate(rows):
        if row["role"] != "fenced" or (i and rows[i - 1]["site"] == row["site"] and rows[i - 1]["role"] == "fenced"):
            continue
        back = next((r for r in rows[i + 1:] if r["site"] == row["site"] and r["role"] == "writer"), None)
        fences.append({"site": row["site"], "reason": row["reason"], "at": row["at"],
                       "after_fault_s": round((row["at_unix_ns"] - since) / 1e9, 3),
                       "writer_again_s": round((back["at_unix_ns"] - row["at_unix_ns"]) / 1e9, 3) if back else None})
    result["self_fences"] = [f for f in fences if f["reason"] in ("local_deadline", "lease_lost")]
    result["fences"] = fences
    initial = result["initial_incarnation"]
    result["key_deleted"] = any(e is None or e["incarnation"] != initial for e in transitions)
    first_fence = next((r for r in rows if r["site"] == "a" and r["role"] == "fenced"), None)
    if first_fence:
        # The deadline in force is the latest one A published before it fenced.
        fence_ns = first_fence["at_unix_ns"] - offset
        prior = [d for d, _, seen in deadlines(load, "a") if seen <= fence_ns]
        result["fence_reason"] = first_fence["reason"]
        if prior:
            result["fence_minus_deadline_ms"] = round((fence_ns - max(prior)) / 1e6, 1)

    # Client results after the fault started.
    failed = {}
    for kind in KINDS:
        bad = [r for r in load.rows[kind] if r["ended_ns"] >= fault_ns and not r["ok"]]
        failed[kind] = len(bad)
        details = {}
        for r in bad:
            key = f"{r['status']} {r['detail'][:60]}"
            details[key] = details.get(key, 0) + 1
        if details:
            result.setdefault("failure_detail", {})[kind] = details
    result["failed"] = failed
    result["failed_total"] = sum(failed.values())
    ok_ends = sorted(r["ended_ns"] for r in load.rows["chat"] if r["ok"] and r["ended_ns"] >= fault_ns - 10**9)
    # Count the tail too: a writer that stops serving for good leaves no later success.
    ok_ends = ok_ends or [fault_ns]
    ok_ends.append(max([r["ended_ns"] for r in load.rows["chat"]] + ok_ends))
    result["max_success_gap_s"] = round(max((b - a for a, b in zip(ok_ends, ok_ends[1:])), default=0) / 1e9, 3)
    first = load.succeeded("chat", recovery)
    if first:
        result["first_success_after_recovery_s"] = round((first["ended_ns"] - recovery) / 1e9, 3)
    if "quorum_ns" in result:
        first = load.succeeded("chat", result["quorum_ns"])
        if first:
            result["first_success_after_quorum_s"] = round((first["ended_ns"] - result["quorum_ns"]) / 1e9, 3)
    held = [r for r in load.rows["chat"] if r["ok"] and r["started_ns"] >= fault_ns and
            r["ended_ns"] - r["started_ns"] > 1_000_000_000]
    result["held_then_served"] = len(held)

    # Writer return after the outage (first serving round after the last round with none).
    empty = [p for p in load.ready if p["a"]["start_ns"] >= fault_ns and
             not any(r["status"] == 200 and r["body"].get("state") == "serving" for r in p.values())]
    if empty:
        result["no_writer_s"] = round((empty[-1]["a"]["end_ns"] - empty[0]["a"]["start_ns"]) / 1e9, 3)
        back = next((p for p in load.ready if p["a"]["start_ns"] > empty[-1]["a"]["start_ns"] and
                     any(r["status"] == 200 and r["body"].get("state") == "serving" for r in p.values())), None)
        if back and "quorum_ns" in result:
            result["serve_after_quorum_s"] = round((back["a"]["end_ns"] - result["quorum_ns"]) / 1e9, 3)

    # Forwarder behaviour.
    states, holding, overflow = [], 0, []
    previous_state = None
    for row in load.forwarder:
        body = row.get("body") or {}
        if not body:
            continue
        current = tuple((b["name"], b["state"], b.get("incarnation")) for b in body.get("backends", []))
        if current != previous_state:
            states.append([round((row["ns"] - fault_ns) / 1e9, 2), current])
            previous_state = current
        holding = max(holding, body.get("holding", 0))
        overflow.append((body.get("hold_overflow", 0), body.get("body_overflow", 0)))
    result["forwarder"] = {"max_holding": holding,
                           "hold_overflow": overflow[-1][0] - overflow[0][0] if overflow else None,
                           "body_overflow": overflow[-1][1] - overflow[0][1] if overflow else None,
                           "state_changes": len(states)}
    result["forwarder_states"] = states

    # Host I/O pressure during the run.
    psi = [p for p in load.psi if "full" in p]
    if psi:
        result["psi_full_avg10_max"] = max(p["full"]["avg10"] for p in psi)
        result["psi_full_stall_ms"] = round((psi[-1]["full"]["total"] - psi[0]["full"]["total"]) / 1000)

    # Case expectations.
    if expect == "steady":
        require(result["failed_total"] == 0, "Failed client requests during a fault that keeps quorum")
        require(not result["authority_changed"], "Authority changed during a fault that keeps quorum")
        require(not result["self_fences"], "Writer self-fenced during a fault that keeps quorum")
    elif expect == "quorum-loss":
        if "fence_minus_deadline_ms" in result:
            require(result["fence_minus_deadline_ms"] <= 150, "Writer A fenced later than its deadline")
        if result.get("must_fence"):
            require(first_fence is not None, "Writer A never fenced during quorum loss")
            outage = (result["fault_ack_ns"], result.get("recovery_ns", result["fault_ack_ns"]))
            b_writer = [p for p in load.status if outage[0] <= p["b"]["start_ns"] <= outage[1] and
                        lab.status_writer(p["b"])]
            b_serving = [p for p in load.ready if outage[0] <= p["b"]["start_ns"] <= outage[1] and
                         p["b"]["body"].get("state") == "serving"]
            require(not b_writer and not b_serving, "B became writer while quorum was down")
        if "no_writer_s" in result:
            require(result.get("serve_after_quorum_s", 99) <= 10, "No writer served within 10 s of quorum returning")


def run_case(case, index, folder, plan):
    folder.mkdir()
    result = {"case": case, "run": index, "label": plan["label"], "expect": plan["expect"], "errors": [],
              "clean": False, "must_fence": plan.get("must_fence", False)}
    before = after = None
    history = []
    interrupted = False
    undo = None
    with ThreadPoolExecutor(max_workers=16) as pool:
        load = None
        try:
            lab.restore_a()
            lab.wait_for(etcd_healthy, 60, "three healthy etcd members")
            load = Load(pool)
            lab.wait_for(lambda: load.succeeded("chat", backend="a") and load.succeeded("chat-sse") and
                         load.succeeded("responses-sse"), 30, "steady chat, SSE and Responses traffic through A")
            initial = lab.authority()
            before = lab.provider()
            leader = lab.etcd_leader()
            if not initial["entry"] or initial["entry"]["holder"] != "a":
                raise RuntimeError("A was not the authority holder before the fault")
            targets = plan["targets"](leader, index)
            result.update(leader=leader, targets=list(targets), initial_incarnation=initial["entry"]["incarnation"],
                          checkpoint=plan.get("checkpoint"))
            if plan.get("netem"):
                for member in MEMBERS:
                    fault("netem-add", member)
                undo_netem = True
                result["netem"] = "30ms 10ms loss 0.5% on a, b, w"
                time.sleep(3)
            else:
                undo_netem = False
            result["etcd_metrics_before"] = etcd_metrics()
            result["boottime_offset_ns"] = time.time_ns() - boottime_ns()
            result["fault_ns"] = boottime_ns()
            result["fault_time"] = timestamp(result["fault_ns"] + result["boottime_offset_ns"])
            undo = plan["undo"](targets)
            output = plan["inject"](targets)
            result["fault_ack_ns"] = boottime_ns()
            result["inject_s"] = round((result["fault_ack_ns"] - result["fault_ns"]) / 1e9, 3)
            if isinstance(output, str):
                (folder / "command.log").write_text(output)
            remaining = result["fault_ns"] + plan["hold"] * 10**9 - boottime_ns()
            if remaining > 0:
                time.sleep(remaining / 1e9)
            result["recovery_ns"] = boottime_ns()
            if undo:
                undo()
            undo = None
            result["recovery_ack_ns"] = boottime_ns()
            lab.wait_for(etcd_quorum, 90, "etcd quorum after recovery")
            result["quorum_ns"] = boottime_ns()
            # Recovery starts when the first member is restarted; quorum may return before the undo finishes.
            result["undo_s"] = round((result["recovery_ack_ns"] - result["recovery_ns"]) / 1e9, 3)
            result["quorum_s"] = round((result["quorum_ns"] - result["recovery_ns"]) / 1e9, 3)
            lab.wait_for(etcd_healthy, 90, "three healthy etcd members after recovery")
            healthy_ns = boottime_ns()
            result["healthy_s"] = round((healthy_ns - result["recovery_ns"]) / 1e9, 3)
            result["healthy_after_fault_s"] = round((healthy_ns - result["fault_ns"]) / 1e9, 3)
            if undo_netem:
                for member in MEMBERS:
                    fault("netem-remove", member)
                undo_netem = False
            lab.wait_for(lambda: all(load.succeeded(kind, result["recovery_ack_ns"]) for kind in KINDS),
                         40, "chat, SSE and Responses successes after recovery")
            time.sleep(2)
        except KeyboardInterrupt:
            result["errors"].append("Interrupted")
            interrupted = True
        except (RuntimeError, OSError, ValueError, KeyError, subprocess.TimeoutExpired) as error:
            result["errors"].append(str(error))
        finally:
            if undo:
                try:
                    undo()
                except (RuntimeError, subprocess.TimeoutExpired) as error:
                    result["errors"].append(f"Undo failed: {error}")
            if plan.get("netem"):
                for member in MEMBERS:
                    try:
                        fault("netem-remove", member)
                    except (RuntimeError, subprocess.TimeoutExpired):
                        pass
            try:
                if load:
                    load.close()
                if before is not None and "fault_ns" in result:
                    after = lab.provider()
                    history = lab.authority_history(initial, lab.authority())
                    analyze(result, load, before, after, history)
            except (RuntimeError, OSError, ValueError, KeyError, subprocess.TimeoutExpired) as error:
                result["errors"].append(f"Analysis failed: {error}")
            if "etcd_metrics_before" in result:
                result["etcd_metrics_after"] = etcd_metrics()
                result["lease_expired_by_member"] = lease_expired_delta(result["etcd_metrics_before"],
                                                                        result["etcd_metrics_after"])
            if "fault_time" in result:
                since = timestamp(result["fault_ns"] + result["boottime_offset_ns"] - 5 * 10**9)
                result["etcd_stalls"] = stall_summary(folder, since, timestamp(time.time_ns()))
                pod_logs(folder, since)
            try:
                lab.wait_for(etcd_healthy, 90, "three healthy etcd members before restore")
                lab.restore_a()
                lab.etcd_leader()
                # Readiness alone missed a writer whose credential an HA refusal had cooled down.
                last = {}

                def served():
                    last.update(chat_request())
                    return last["ok"]

                try:
                    lab.wait_for(served, 10, "a successful chat request after restore")
                except RuntimeError as error:
                    raise RuntimeError(f"{error}; last {last.get('status')} {last.get('detail', '')[:120]}") from None
                result["clean"] = True
            except (RuntimeError, OSError, ValueError, KeyError, subprocess.TimeoutExpired) as error:
                result["errors"].append(f"Cleanup failed: {error}")

    with gzip.open(folder / "evidence.json.gz", "wt") as file:
        json.dump({"result": result, "provider_before": before, "provider_after": after,
                   "authority_history": history,
                   "rows": load.rows if load else {}, "agent_status": load.status if load else [],
                   "readyz": load.ready if load else [], "provider": load.provider if load else [],
                   "forwarder": load.forwarder if load else [], "psi": load.psi if load else []}, file)
    (folder / "result.json").write_text(json.dumps(result, indent=2) + "\n")
    summary = {k: result.get(k) for k in ("leader", "renewal_gap_s", "renewal_gap_unresolved", "authority",
                                          "failed", "max_success_gap_s", "self_fences", "key_deleted", "inject_s",
                                          "quorum_s", "healthy_s", "serve_after_quorum_s", "winner",
                                          "lease_expired_by_member")}
    print(f"{case} run {index} {plan['label']} {json.dumps(summary)}", flush=True)
    for error in result["errors"]:
        print(f"{case} run {index}: {error}", file=sys.stderr, flush=True)
    return result, interrupted


def plans(case, runs, checkpoint, command=None):
    def stop(targets):
        for member in targets:
            fault("stop", member)

    def start(targets):
        def undo():
            for member in targets:
                fault("start", member)
        return undo

    def pause(targets):
        fault("pause", targets[0])

    def unpause(targets):
        return lambda: fault("unpause", targets[0])

    hold = CASES[case]["hold"]
    if case == "e1":
        for i in range(1, runs + 1):
            for label, pick in (("stop-a", lambda leader, _: ("a",)), ("stop-b", lambda leader, _: ("b",)),
                                ("stop-w", lambda leader, _: ("w",)), ("stop-leader", lambda leader, _: (leader,))):
                yield i, {"label": label, "expect": "steady", "hold": hold, "targets": pick,
                          "inject": stop, "undo": start}
    elif case == "e2":
        for i in range(1, runs + 1):
            yield i, {"label": "pause-leader", "expect": "no-overlap", "hold": hold,
                      "targets": lambda leader, _: (leader,), "inject": pause, "undo": unpause}
    elif case == "e3":
        for i in range(1, runs + 1):
            pair = PAIRS[(i - 1) % len(PAIRS)]
            yield i, {"label": f"stop-{''.join(pair)}", "expect": "quorum-loss", "hold": hold, "must_fence": True,
                      "targets": lambda leader, _, pair=pair: pair, "inject": stop, "undo": start}
    elif case == "e4":
        for i in range(1, runs + 1):
            yield i, {"label": "restart-all", "expect": "quorum-loss", "hold": hold,
                      "targets": lambda leader, _: MEMBERS, "inject": lambda _: restart_all(),
                      "undo": lambda _: None}
    elif case == "e5":
        def operator(_):
            done = subprocess.run([command], capture_output=True, text=True, timeout=300, env=ETCD_ENV)
            output = done.stdout + done.stderr
            if done.returncode:
                raise RuntimeError(f"{command} exited {done.returncode}: {output[-400:]}")
            return output
        for i in range(1, runs + 1):
            yield i, {"label": "operator-command", "expect": "steady", "hold": hold,
                      "targets": lambda leader, _: ("w",), "inject": operator, "undo": lambda _: None}
    elif case == "e6":
        for i in range(1, runs + 1):
            yield i, {"label": f"resume-leader checkpoint={checkpoint}", "expect": "no-overlap", "hold": hold,
                      "targets": lambda leader, _: (leader,), "inject": pause, "undo": unpause,
                      "netem": True, "checkpoint": checkpoint}


def fmt(value, digits=3):
    if value is None:
        return "—"
    return f"{value:.{digits}f}" if isinstance(value, float) else str(value)


def write_report(path, case, results):
    lines = [f"# etcd fault drill {case}", "",
             "| Run | Case | Leader | Targets | Inject (s) | Renewal gap (s) | Unresolved gap / sample hole (s) | "
             "Min margin (ms) | Authority | Key deleted | Self-fences | Failed chat/SSE/Resp | Max success gap (s) | "
             "Quorum (s) | Healthy (s) | Serve after quorum (s) | Winner | Fwd max holding | Max fdatasync (s) | "
             "PSI full max | Result |",
             "| ---: | --- | --- | --- | ---: | ---: | --- | ---: | --- | --- | --- | --- | ---: | ---: | ---: | ---: "
             "| --- | ---: | ---: | ---: | --- |"]
    for r in results:
        fences = ", ".join(f"{f['site']}:{f['reason']}@{f['after_fault_s']}s" +
                           (f"(+{f['writer_again_s']}s)" if f["writer_again_s"] is not None else "(no return)")
                           for f in r.get("self_fences", [])) or "none"
        failed = r.get("failed", {})
        stalls = r.get("etcd_stalls", {})
        worst = max((s["max_fdatasync_s"] for s in stalls.values()), default=None)
        outcome = "<br>".join(e.replace("|", "&#124;").replace("\n", " ") for e in r["errors"]) or "PASS"
        hole = r.get("renewal_gap_unresolved")
        hole = f"{hole['gap_s']:.3f} / {hole['sample_hole_s']:.3f}" if hole else "—"
        lines.append(
            f"| {r['run']} | {r['label']} | {r.get('leader', '—')} | {','.join(r.get('targets', []))} | "
            f"{fmt(r.get('inject_s'))} | {fmt(r.get('renewal_gap_s'))} | {hole} | {fmt(r.get('min_margin_ms'))} | "
            f"{' → '.join(r.get('authority', []))} | {fmt(r.get('key_deleted'))} | {fences} | {'/'.join(str(failed.get(k, '—')) for k in KINDS)} | {fmt(r.get('max_success_gap_s'))} | "
            f"{fmt(r.get('quorum_s'))} | {fmt(r.get('healthy_s'))} | {fmt(r.get('serve_after_quorum_s'))} | "
            f"{r.get('winner') or '—'} | {fmt((r.get('forwarder') or {}).get('max_holding'))} | {fmt(worst)} | "
            f"{fmt(r.get('psi_full_avg10_max'), 1)} | {outcome} |")
    lines += ["", "| Case | Runs | Renewal gap median (s) | Renewal gap max (s) | Failed requests | "
              "Authority changes | Self-fences | Serve after quorum max (s) |",
              "| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |"]
    for label in dict.fromkeys(r["label"] for r in results):
        rows = [r for r in results if r["label"] == label]
        gaps = [r["renewal_gap_s"] for r in rows if r.get("renewal_gap_s") is not None]
        serve = [r["serve_after_quorum_s"] for r in rows if r.get("serve_after_quorum_s") is not None]
        lines.append(f"| {label} | {len(rows)} | {fmt(statistics.median(gaps) if gaps else None)} | "
                     f"{fmt(max(gaps) if gaps else None)} | {sum(r.get('failed_total', 0) for r in rows)} | "
                     f"{sum(bool(r.get('authority_changed')) for r in rows)} | "
                     f"{sum(len(r.get('self_fences', [])) for r in rows)} | {fmt(max(serve) if serve else None)} |")
    path.write_text("\n".join(lines) + "\n")


def main():
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("case", choices=tuple(CASES))
    parser.add_argument("runs", nargs="?", type=int)
    parser.add_argument("--checkpoint", choices=("off", "on"), default="off",
                        help="E6 label; must match the lease checkpoint flags on the running members")
    parser.add_argument("--command", help="E5: operator script to run under load (witness replacement)")
    args = parser.parse_args()
    runs = args.runs if args.runs is not None else CASES[args.case]["runs"]
    if runs < 1:
        parser.error("runs must be positive")
    if (args.case == "e5") != bool(args.command):
        parser.error("--command is required for e5 and only valid there")
    lab.ADMIN = (Path(os.environ["LAB_FIXTURES"]) / "admin-token").read_text().strip()
    if len(lab.ADMIN) != 52 or not lab.ADMIN.startswith("lab-"):
        parser.error("expected a generated lab admin token")
    flags = checkpoint_flags()
    enabled = all(any("LeaseCheckpoint=true" in f or "lease-checkpoint=true" in f for f in v) for v in flags.values())
    if args.case == "e6" and enabled != (args.checkpoint == "on"):
        parser.error(f"--checkpoint={args.checkpoint} does not match the member flags {flags}")
    signal.signal(signal.SIGTERM, signal.default_int_handler)
    root = lab.LAB / "results" / f"etcd-{args.case}-{time.strftime('%Y%m%dT%H%M%SZ', time.gmtime())}-{os.getpid()}"
    root.mkdir(parents=True)
    report = root.with_suffix(".md")
    results = []
    try:
        for index, plan in plans(args.case, runs, args.checkpoint, args.command):
            folder = root / f"{plan['label'].split()[0]}-{index:02d}"
            result, interrupted = run_case(args.case, index, folder, plan)
            result["etcd_flags"] = flags
            results.append(result)
            write_report(report, args.case, results)
            if interrupted or not result["clean"]:
                return 1
        return int(any(r["errors"] for r in results))
    finally:
        print(f"Results {report}", flush=True)


if __name__ == "__main__":
    sys.exit(main())
