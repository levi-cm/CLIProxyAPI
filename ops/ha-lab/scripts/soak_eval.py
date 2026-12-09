"""Pure schedule, classification and summary logic for soak.py."""
import json
import math
import random
import re
import statistics

from invariants import escape, table

FAULTS = ("proxy-crash", "proxy-hang", "node-pause", "node-isolate", "handover",
          "pod-delete", "etcd-voter-stop", "etcd-leader-pause")
# Recovery targets enforced by the reused drills (seconds; None: 0 failed requests).
TARGETS = {"proxy-crash": 2, "proxy-hang": 7, "node-pause": 10, "node-isolate": 10, "handover": None,
           "pod-delete": 3, "etcd-voter-stop": None, "etcd-leader-pause": None}
MEMBERS = ("a", "b", "w")
JITTER = 0.1

SAFETY = (
    "two valid writers", "etcd history does not show", "unexpected incarnation", "Provider saw A traffic",
    "Provider A traffic after", "Provider A arrival exceeded", "B serving without a change",
    "B reported writer while", "Unexpected provider traffic from B", "Old agent reacquired",
    "acquired the expired lease", "Unexpected authority history", "changed etcd authority",
    "No A proxy fence observed", "outside its observed writer window", "without a deletion",
    "not a fresh lease-backed key", "incarnation went backwards", "served incarnation", "double serving",
    # Heartbeat build: a history that mixes builds, or an entry rewritten in place.
    "mixes lease-backed", "rewritten in place",
    # Restoration invariant: exactly one writer plus one reachable standby.
    "Restored serving state disagrees", "No authority key at the end", "does not report writer with the current",
    "is not a reachable standby", "etcd names", "Serving proxies",
)
TARGET = (
    "Recovery exceeded", "recovery exceeded", "Handover client loop recorded",
    "Timed out waiting for first successful request", "Timed out waiting for a completed request through",
    "failed client request", "Authority changed during",
)
RANK = {"pass": 0, "other": 1, "target": 2, "safety": 3}


def parse_duration(text):
    """Seconds from '6h', '10m', '90s', '1h30m' or a bare number of seconds."""
    text = str(text).strip()
    if re.fullmatch(r"\d+(\.\d+)?", text):
        value = float(text)
    else:
        match = re.fullmatch(r"(?:(\d+)h)?(?:(\d+)m)?(?:(\d+)s)?", text)
        if not match or not any(match.groups()):
            raise ValueError(f"invalid duration {text!r}")
        hours, minutes, secs = (int(g or 0) for g in match.groups())
        value = hours * 3600 + minutes * 60 + secs
    if value <= 0:
        raise ValueError("duration must be positive")
    return value


def build_schedule(seed, duration_s, interval_s, faults=FAULTS):
    """Deterministic schedule: one fault per interval with +/-10 % jitter.

    Faults come from a shuffled bag, so every type runs once before any repeats.
    The first fault starts after one interval of steady traffic.
    """
    rng = random.Random(seed)
    schedule, bag = [], []
    index = 1
    while True:
        at = index * interval_s + rng.uniform(-JITTER, JITTER) * interval_s
        if at >= duration_s:
            return schedule
        if not bag:
            bag = list(faults)
            rng.shuffle(bag)
        item = {"index": index, "at_s": round(at, 1), "fault": bag.pop()}
        if item["fault"] == "etcd-voter-stop":
            item["member"] = rng.choice(MEMBERS)
        schedule.append(item)
        index += 1


RESTORE = "restore A as writer: wait for both proxies, then POST /v1/handover b -> a when B holds authority"
SIGNAL = "kubectl -n cliproxy-lab exec -i <A pod> -c agent -- /bin/sh -s -- {} < proxy-signal.sh"
COMMANDS = {
    "proxy-crash": [SIGNAL.format("KILL"), "after B serves: kubectl -n cliproxy-lab delete pod <A pod>"],
    "proxy-hang": [SIGNAL.format("STOP"), "after B serves: " + SIGNAL.format("CONT")],
    "node-pause": ["node-fault.sh pause (docker pause of the site A node container)", "node-fault.sh unpause"],
    "node-isolate": ["node-fault.sh disconnect (docker network disconnect of the site A node)",
                     "node-fault.sh reconnect (reconnect, then docker restart of the site A node)"],
    "handover": ["POST http://<site A>:8318/v1/handover {{\"to\": \"b\"}}"],
    "pod-delete": ["kubectl -n cliproxy-lab delete pod <A pod> --wait=false"],
    "etcd-voter-stop": ["$LAB/scripts/fault.sh stop cliproxy-lab-etcd-{member}", "hold 20 s",
                        "$LAB/scripts/fault.sh start cliproxy-lab-etcd-{member}", "wait for 3 healthy etcd members"],
    "etcd-leader-pause": ["$LAB/scripts/fault.sh pause cliproxy-lab-etcd-<current leader>", "hold 6 s",
                          "$LAB/scripts/fault.sh unpause cliproxy-lab-etcd-<current leader>"],
}


def commands_for(item):
    """Human-readable lab actions for one scheduled fault (for --dry-run)."""
    steps = [RESTORE, "start load.sh plus agent status sampling"]
    steps += [step.format(member=item.get("member", "?")) for step in COMMANDS[item["fault"]]]
    steps += ["verify invariants (etcd history, writer overlap, provider arrivals vs deadline)", RESTORE]
    return steps


def fault_errors(fault, result, failed_requests):
    """Soak-level target checks the reused drills do not make for the etcd faults."""
    if fault not in ("etcd-voter-stop", "etcd-leader-pause"):
        return []
    errors = []
    if result.get("authority_changed"):
        errors.append(f"Authority changed during {fault}")
    if failed_requests:
        errors.append(f"{failed_requests} failed client request(s) during {fault}")
    return errors


# Samples: every metric is a flat name -> number map, so trends need no schema.
SLOW_FSYNC_LE = "0.128"


def parse_proc(text, site):
    """Lines 'proxy|agent RSS_KB FDS' from the pod process probe."""
    metrics = {}
    for line in text.splitlines():
        parts = line.split()
        if not parts or parts[0] not in ("proxy", "agent"):
            continue
        for field, value in zip(("rss_kb", "fds"), parts[1:3]):
            if value.isdigit():
                metrics[f"{site}.{parts[0]}.{field}"] = int(value)
    return metrics


def parse_psi(text, prefix="host.io"):
    metrics = {}
    for line in text.splitlines():
        kind, _, rest = line.partition(" ")
        for pair in rest.split():
            key, _, value = pair.partition("=")
            if key == "avg10":
                metrics[f"{prefix}_{kind}_avg10"] = float(value)
    return metrics


def parse_wal_metrics(text, member):
    """WAL fsync count and fsyncs slower than SLOW_FSYNC_LE seconds from etcd /metrics."""
    count = below = None
    for line in text.splitlines():
        if line.startswith("etcd_disk_wal_fsync_duration_seconds_count"):
            count = float(line.split()[-1])
        elif line.startswith("etcd_disk_wal_fsync_duration_seconds_bucket") and f'le="{SLOW_FSYNC_LE}"' in line:
            below = float(line.split()[-1])
    if count is None or below is None:
        return {}
    return {f"etcd.{member}.wal_fsyncs": int(count), f"etcd.{member}.slow_fsync": int(count - below)}


def etcd_status_metrics(rows, ports):
    """etcdctl endpoint status -w json rows -> per-member DB size plus cluster-wide maxima.

    etcdctl omits zero-valued fields, so every field defaults to 0.
    """
    metrics = {}
    for row in rows:
        member = ports.get(int(row["Endpoint"].rsplit(":", 1)[1]), "other")
        status = row.get("Status") or {}
        metrics[f"etcd.{member}.db_size"] = status.get("dbSize", 0)
        metrics[f"etcd.{member}.db_size_in_use"] = status.get("dbSizeInUse", 0)
        metrics[f"etcd.{member}.revision"] = (status.get("header") or {}).get("revision", 0)
    sizes = [v for k, v in metrics.items() if k.endswith(".db_size")]
    if sizes:
        metrics["etcd.db_size_max"] = max(sizes)
        metrics["etcd.revision"] = max(v for k, v in metrics.items() if k.endswith(".revision"))
        metrics["etcd.members_reporting"] = len(rows)
    return metrics


def forwarder_metrics(status):
    metrics = {f"forwarder.{k}": int(status[k]) for k in ("holding", "hold_overflow", "body_overflow")
               if isinstance(status.get(k), (int, bool))}
    for backend in status.get("backends", []):
        name = backend.get("name", "?")
        metrics[f"forwarder.{name}.serving"] = int(backend.get("state") == "serving")
        for field in ("incarnation", "mark_down_count"):
            if isinstance(backend.get(field), int):
                metrics[f"forwarder.{name}.{field}"] = backend[field]
    return metrics


def provider_metrics(counters, labels, sites_by_ip):
    """Fake-provider counters with fixture keys replaced by role labels; unknown keys are only counted."""
    metrics = {"provider.in_flight": counters.get("in_flight", 0)}
    for ip, arrival in (counters.get("by_source_ip") or {}).items():
        site = sites_by_ip.get(ip, "other")
        metrics[f"provider.{site}.requests"] = metrics.get(f"provider.{site}.requests", 0) + arrival.get("requests", 0)
    requests = ok = 0
    for key, state in (counters.get("keys") or {}).items():
        label = labels.get(key)
        stats = state.get("stats", state)
        requests += stats.get("requests", 0)
        ok += stats.get("status_2xx", 0)
        if not label:
            metrics["provider.unlabelled_keys"] = metrics.get("provider.unlabelled_keys", 0) + 1
            continue
        for field in ("requests", "status_2xx", "status_429", "status_4xx_other", "status_5xx", "aborted"):
            metrics[f"provider.{label}.{field}"] = stats.get(field, 0)
        metrics[f"provider.{label}.stored_responses"] = state.get("stored_responses", 0)
    metrics["provider.requests"] = requests
    metrics["provider.status_2xx"] = ok
    if requests:
        metrics["provider.success_pct"] = round(100 * ok / requests, 3)
    return metrics


def interval_success(previous, current):
    """Provider success rate between two samples; None after a counter reset or with no requests."""
    if not previous:
        return None
    requests = current.get("provider.requests", 0) - previous.get("provider.requests", 0)
    ok = current.get("provider.status_2xx", 0) - previous.get("provider.status_2xx", 0)
    if requests <= 0 or ok < 0:
        return None
    return round(100 * ok / requests, 3)


SOURCE = re.compile(rb'"fake_source"\s*:\s*"([^"]*)"')


def response_outcome(kind, code, body, sites_by_ip):
    """(ok, backend) of one soak client request; backend is '' unless the body names a known site."""
    body = body or b""
    match = SOURCE.search(body)
    backend = sites_by_ip.get(match.group(1).decode(errors="replace"), "") if match else ""
    if code != 200:
        return False, backend
    if kind == "chat-sse":
        return b"data: [DONE]" in body, backend
    if kind == "responses-sse":
        return b"response.completed" in body, backend
    try:
        payload = json.loads(body)
    except ValueError:
        return False, backend
    if not isinstance(payload, dict):
        return False, backend
    if kind == "chat":
        return bool(payload.get("choices")), backend
    return payload.get("status") == "completed" or bool(payload.get("output")), backend


def failed_since(rows, since_ns):
    """Failed or unattributed load.csv rows (string fields) that ended at or after since_ns."""
    return sum(int(r["ended_ns"]) >= since_ns and (r["status"] != "200" or not r["backend"]) for r in rows)


class Tally:
    """Per-kind client outcomes since the last drain. Callers serialise access."""

    def __init__(self):
        self.counts = {}

    def add(self, kind, ok):
        pair = self.counts.setdefault(kind, [0, 0])
        pair[0 if ok else 1] += 1

    def drain(self):
        counts, self.counts = self.counts, {}
        return {"ok": sum(p[0] for p in counts.values()), "failed": sum(p[1] for p in counts.values()),
                "by_kind": counts}


def classify_error(text):
    if any(pattern in text for pattern in SAFETY):
        return "safety"
    if any(pattern in text for pattern in TARGET):
        return "target"
    return "other"


def classify(errors):
    """Worst class of a fault's errors: pass, other, target or safety."""
    return max((classify_error(e) for e in errors), key=RANK.get, default="pass")


def slope_per_hour(points):
    """Least-squares slope of (seconds, value) points, per hour; None if undefined."""
    points = [(t, v) for t, v in points if isinstance(v, (int, float))]
    if len(points) < 2:
        return None
    mean_t = sum(t for t, _ in points) / len(points)
    mean_v = sum(v for _, v in points) / len(points)
    var = sum((t - mean_t) ** 2 for t, _ in points)
    if var == 0:
        return None
    return sum((t - mean_t) * (v - mean_v) for t, v in points) / var * 3600


def percentile(values, fraction):
    values = sorted(values)
    return values[max(0, math.ceil(fraction * len(values)) - 1)]


def fmt(value, digits=3):
    if value is None:
        return "—"
    if isinstance(value, float):
        return f"{value:.{digits}f}"
    return str(value)


def storage_hint(fault, samples):
    """Suggest 'storage stall' or 'other' for a missed target from nearby samples."""
    window = [s for s in samples if fault["t"] - 30 <= s["t"] <= fault["t_end"] + 30]
    io_full = max((s["metrics"].get("host.io_full_avg10", 0) for s in window), default=0)
    slow = 0
    for name in {n for s in window for n in s["metrics"] if n.endswith(".slow_fsync")}:
        values = [s["metrics"][name] for s in window if name in s["metrics"]]
        if values:
            slow += max(values) - min(values)
    label = "storage stall" if io_full >= 10 or slow > 0 else "other"
    return f"{label} (io full avg10 max {io_full:.1f}, slow WAL fsyncs {slow:g})"


def summarise(records):
    """Markdown summary of a soak run from its JSONL records."""
    start = next((r for r in records if r["type"] == "start"), None)
    end = next((r for r in reversed(records) if r["type"] == "end"), None)
    samples = [r for r in records if r["type"] == "sample"]
    faults = [r for r in records if r["type"] == "fault"]
    lines = ["# Soak summary", ""]
    if not start:
        return "\n".join(lines + ["No start record."]) + "\n"
    last_t = max([r["t"] for r in records])
    hours = max((last_t - start["t"]) / 3600, 1e-9)
    state = end["state"] if end else "running"
    lines += [
        f"- State: **{state}**" + (f" ({escape(end['reason'])})" if end and end.get("reason") else ""),
        f"- Seed {start['seed']}, duration {fmt(start['duration_s'] / 3600, 2)} h requested, "
        f"{fmt(hours, 2)} h covered, fault interval {fmt(start['interval_s'] / 60, 1)} min.",
        f"- Faults run {len(faults)} of {len(start.get('schedule', []))} scheduled.", "",
    ]

    lines += ["## Error budget", ""]
    total = sum(s["traffic"]["ok"] + s["traffic"]["failed"] for s in samples)
    failed = sum(s["traffic"]["failed"] for s in samples)
    quiet = [s for s in samples if not s["traffic"].get("fault_active")]
    quiet_failed = sum(s["traffic"]["failed"] for s in quiet)
    quiet_hours = len(quiet) * start.get("sample_s", 30) / 3600
    rows = [["All traffic", total, failed, fmt(failed / hours, 1)],
            ["Outside fault windows", sum(s["traffic"]["ok"] + s["traffic"]["failed"] for s in quiet),
             quiet_failed, fmt(quiet_failed / quiet_hours, 1) if quiet_hours else "—"]]
    lines += table(["Scope", "Requests", "Failed", "Failed per hour"], rows)
    kinds = sorted({k for s in samples for k in s["traffic"].get("by_kind", {})})
    if kinds:
        lines.append("")
        rows = []
        for kind in kinds:
            ok = sum(s["traffic"]["by_kind"].get(kind, [0, 0])[0] for s in samples)
            bad = sum(s["traffic"]["by_kind"].get(kind, [0, 0])[1] for s in samples)
            rows.append([kind, ok + bad, bad, fmt(100 * ok / (ok + bad), 2) if ok + bad else "—"])
        lines += table(["Traffic kind", "Requests", "Failed", "Success %"], rows)

    lines += ["", "## Recovery by fault type", ""]
    rows = []
    for name in FAULTS:
        runs = [f for f in faults if f["fault"] == name]
        if not runs:
            continue
        gaps = [f["gap_s"] for f in runs if isinstance(f.get("gap_s"), (int, float))]
        lost = [f["failed_requests"] for f in runs if isinstance(f.get("failed_requests"), int)]
        counts = {c: sum(f["classification"] == c for f in runs) for c in RANK}
        target = TARGETS[name]
        rows.append([name, f"≤ {target} s" if target else "0 failed / no change", len(runs), counts["pass"],
                     counts["target"], counts["safety"], counts["other"],
                     fmt(min(gaps)) if gaps else "—", fmt(statistics.median(gaps)) if gaps else "—",
                     fmt(percentile(gaps, 0.95)) if gaps else "—", fmt(max(gaps)) if gaps else "—",
                     f"{statistics.median(lost):g} / {max(lost)}" if lost else "—"])
    lines += table(["Fault", "Target", "Runs", "Pass", "Target miss", "Safety", "Other", "Min (s)", "Median (s)",
                    "p95 (s)", "Max (s)", "Failed req. median / max"], rows) if rows else ["No fault ran."]

    lines += ["", "## Resource trends", ""]
    names = sorted({n for s in samples for n in s["metrics"]})
    rows, growth = [], []
    for name in names:
        points = [(s["t"] - start["t"], s["metrics"][name]) for s in samples
                  if isinstance(s["metrics"].get(name), (int, float))]
        if not points:
            continue
        values = [v for _, v in points]
        slope = slope_per_hour(points)
        rows.append([name, fmt(values[0], 1), fmt(values[-1], 1), fmt(min(values), 1), fmt(max(values), 1),
                     fmt(slope, 2)])
        watched = name.endswith((".fds", ".rss_kb")) or name in ("etcd.leases", "etcd.db_size_max")
        if watched and values[0] > 0 and values[-1] >= 2 * values[0] and (slope or 0) > 0:
            growth.append(f"{name} grew from {fmt(values[0], 1)} to {fmt(values[-1], 1)}")
    lines += table(["Metric", "Start", "End", "Min", "Max", "Slope per hour"], rows) if rows else ["No samples."]

    lines += ["", "## Anomalies", ""]
    anomalies = []
    for r in records:
        if r["type"] == "violation":
            anomalies.append(f"**SAFETY VIOLATION** at {r.get('time', r['t'])}: {escape(r['message'])}")
        elif r["type"] == "anomaly":
            anomalies.append(f"{r.get('time', r['t'])}: {escape(r['message'])}")
    for f in faults:
        if f["classification"] == "pass":
            continue
        hint = f"; suggested: {storage_hint(f, samples)}" if f["classification"] == "target" else ""
        anomalies.append(f"Fault #{f['index']} {f['fault']} ({f['classification']}): "
                         f"{escape('; '.join(f['errors']))}{hint}" + (f" — `{f['folder']}`" if f.get("folder") else ""))
    sample_errors = [e for s in samples for e in s.get("errors", [])]
    if sample_errors:
        anomalies.append(f"{len(sample_errors)} sampler error(s); first: {escape(sample_errors[0])}")
    anomalies += [f"Resource growth: {g}" for g in growth]
    lines += [f"- {a}" for a in anomalies] or ["- none"]
    return "\n".join(lines) + "\n"
