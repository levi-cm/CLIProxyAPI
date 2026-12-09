"""Long soak: mixed client traffic, random HA faults and periodic resource samples.

Traffic: five client loops run through the forwarder for the whole soak (chat,
streamed chat, Responses, streamed Responses and a persistent Responses
WebSocket). Faults: one per --fault-interval from a seeded shuffle bag of proxy
crash, proxy hang, node pause, node isolation, handover, writer pod delete,
one etcd voter stop and etcd leader pause. Each reuses the existing drill
(drill.py, fix1-drill.py) with its recovery target and invariant checks, then
waits for exactly one writer plus one standby.

Every --sample-interval: RSS and open FDs of proxy and agent on both sites,
forwarder counters, etcd DB size, revision, lease count and slow WAL fsyncs,
fake-provider counters and success rate, host IO pressure.

On a safety violation the soak stops at once and keeps the lab as it is (no
restore, no handback, no pod recycle). It says so on stderr, in soak.jsonl,
progress.json and summary.md, and exits with status 3. It never resumes:
--out must be a new directory.

Run it detached so it survives the shell going away:

  setsid nohup ops/ha-lab/scripts/drill.sh soak --duration 6h --fault-interval 10m \\
      --seed 7 --out "$LAB/results/soak-7" > "$LAB/results/soak-7.log" 2>&1 < /dev/null &

--dry-run prints the schedule and the lab commands and touches nothing.
"""
import argparse
from concurrent.futures import ThreadPoolExecutor
import csv
import importlib
import json
import os
from pathlib import Path
import signal
import ssl
import subprocess
import sys
import threading
import time
from urllib.parse import urlsplit
from urllib.request import HTTPSHandler, ProxyHandler, build_opener

import soak_eval as se
from fix1_websocket import WebSocket
from traffic import FORWARDER, boottime_ns, http, timestamp

KINDS = ("chat", "chat-sse", "responses", "responses-sse", "websocket")
TOKENS = 4
TOKEN_DELAY_MS = "25"
WS_TURNS = 20
WS_END = ("response.completed", "response.failed", "error", "plain_close", "close_frame")
VOTER_HOLD_S = 20
ETCD_PORTS = {12371: "a", 12372: "b", 12373: "w"}
ERRORS = (RuntimeError, OSError, ValueError, KeyError, TypeError, subprocess.TimeoutExpired)
EXIT = {"passed": 0, "completed with findings": 1, "aborted": 2, "violation": 3}
# Runs in each pod's agent container (shared PID namespace). Prints "name RSS_KB FDS".
PROC_PROBE = r"""
for process in /proc/[0-9]*; do
    exe=$(readlink "$process/exe" 2>/dev/null) || continue
    case "$exe" in
        /CLIProxyAPI/CLIProxyAPI) name=proxy ;;
        /usr/local/bin/cliproxy-ha-agent) name=agent ;;
        *) continue ;;
    esac
    rss=?
    while read -r key value _; do
        [ "$key" = VmRSS: ] && rss=$value
    done < "$process/status"
    set -- "$process"/fd/*
    [ -e "$1" ] && fds=$# || fds=?
    printf '%s %s %s\n' "$name" "$rss" "$fds"
done
"""

# Lab modules read the drill.sh environment at import, so --dry-run never loads them.
lab = fix1 = labwatch = None
HOLD = threading.Event()


def load_lab():
    global lab, fix1, labwatch
    lab = importlib.import_module("drill")
    fix1 = importlib.import_module("fix1-drill")
    labwatch = importlib.import_module("labwatch")


def iso(unix_s=None):
    return timestamp(int((time.time() if unix_s is None else unix_s) * 1e9))


def hms(seconds):
    seconds = int(seconds)
    return f"{seconds // 3600:d}:{seconds // 60 % 60:02d}:{seconds % 60:02d}"


def write_atomic(path, text):
    tmp = path.with_name(path.name + ".tmp")
    tmp.write_text(text)
    os.replace(tmp, path)


class Phase:
    """Which fault is running; the generation changes at every start and end."""

    def __init__(self):
        self.lock = threading.Lock()
        self.active, self.generation, self.touched = None, 0, False

    def begin(self, name):
        with self.lock:
            self.active, self.touched = name, True
            self.generation += 1

    def end(self):
        with self.lock:
            self.active = None
            self.generation += 1

    def snapshot(self):
        with self.lock:
            return self.active, self.generation

    def take_touched(self):
        """True when a fault ran at any time since the previous call."""
        with self.lock:
            touched, self.touched = self.touched, self.active is not None
            return touched


class Traffic:
    FIELDS = ("timestamp", "kind", "ok", "status", "latency_ms", "backend", "started_ns", "ended_ns")

    def __init__(self, path):
        self.lock = threading.Lock()
        self.tally = se.Tally()
        self.file = path.open("x", newline="")
        self.writer = csv.DictWriter(self.file, fieldnames=self.FIELDS)
        self.writer.writeheader()

    def add(self, kind, ok, status, started_ns, backend=""):
        ended = boottime_ns()
        row = {"timestamp": timestamp(time.time_ns()), "kind": kind, "ok": int(ok), "status": status,
               "latency_ms": round((ended - started_ns) / 1e6, 2), "backend": backend,
               "started_ns": started_ns, "ended_ns": ended}
        with self.lock:
            self.tally.add(kind, ok)
            if not self.file.closed:
                self.writer.writerow(row)
                self.file.flush()

    def drain(self):
        with self.lock:
            return self.tally.drain()

    def close(self):
        with self.lock:
            self.file.close()


class Soak:
    def __init__(self, args, schedule, out):
        self.args, self.schedule, self.out = args, schedule, out
        self.duration_s = se.parse_duration(args.duration)
        self.stop = threading.Event()
        self.lock = threading.Lock()
        self.write_lock = threading.Lock()
        self.records, self.violations, self.findings = [], [], 0
        self.phase = Phase()
        self.traffic = Traffic(out / "traffic.csv")
        self.journal = (out / "soak.jsonl").open("x")
        self.key = os.environ["LAB_CLIENT_KEY"]
        self.sites_by_ip = {ip: site for site, ip in lab.SITES.items()}
        self.labels = {os.environ.get(name): label for name, label in (
            ("LAB_PROVIDER_KEY", "provider"), ("LAB_CODEX_KEY_1", "codex1"),
            ("LAB_CODEX_KEY_2", "codex2"), ("LAB_CLIENT_KEY", "client")) if os.environ.get(name)}
        context = ssl.create_default_context(cafile=os.environ["ETCD_CA"])
        context.load_cert_chain(os.environ["ETCD_CLIENT_CERT"], os.environ["ETCD_CLIENT_KEY"])
        self.https = build_opener(ProxyHandler({}), HTTPSHandler(context=context))
        self.endpoints = os.environ["ETCD_HOST_ENDPOINTS"].split(",")
        self.threads = []
        self.started_mono = self.started = None
        self.done = 0
        self.last_fault = self.current = None
        self.previous_metrics = None

    # Journal and progress.
    def record(self, entry):
        entry = {"t": time.time(), **entry}
        entry.setdefault("time", iso(entry["t"]))
        with self.lock:
            self.records.append(entry)
            if not self.journal.closed:
                self.journal.write(json.dumps(entry, default=str) + "\n")
                self.journal.flush()
                os.fsync(self.journal.fileno())
        return entry

    def progress(self, state):
        with self.lock:
            elapsed = time.monotonic() - self.started_mono if self.started_mono else 0
            upcoming = next((i for i in self.schedule if i["index"] > self.done), None)
            data = {"state": state, "pid": os.getpid(), "out": str(self.out), "started": self.started,
                    "updated": iso(), "elapsed_s": round(elapsed, 1), "duration_s": self.duration_s,
                    "faults_done": self.done, "faults_scheduled": len(self.schedule),
                    "current_fault": self.current, "next_fault": upcoming, "last_fault": self.last_fault,
                    "violations": list(self.violations), "findings": self.findings}
        with self.write_lock:
            write_atomic(self.out / "progress.json", json.dumps(data, indent=1, default=str) + "\n")

    def summary(self):
        with self.lock:
            records = list(self.records)
        with self.write_lock:
            write_atomic(self.out / "summary.md", se.summarise(records))

    def violation(self, message):
        HOLD.set()
        with self.lock:
            self.violations.append(message)
        self.record({"type": "violation", "message": message})
        bar = "!" * 78
        print(f"\n{bar}\nSAFETY VIOLATION: {message}\nThe soak stopped and left the lab as it is (no restore, "
              f"no handback, no pod recycle).\nInspect the lab before anything else runs on it. "
              f"Evidence: {self.out}\n{bar}\n", file=sys.stderr, flush=True)
        self.stop.set()

    def anomaly(self, message):
        with self.lock:
            self.findings += 1
        self.record({"type": "anomaly", "message": message})
        print(f"soak anomaly: {message}", file=sys.stderr, flush=True)

    def check_safety(self, errors, where):
        safety = [e for e in errors if se.classify_error(e) == "safety"]
        if safety and not HOLD.is_set():
            self.violation(f"{where}: {'; '.join(safety)}")

    # Client traffic.
    def http_loop(self, kind):
        chat = kind.startswith("chat")
        if chat:
            path, data = "/v1/chat/completions", {"model": "lab-small", "max_tokens": TOKENS,
                                                  "messages": [{"role": "user", "content": "soak"}]}
        else:
            path, data = "/v1/responses", {"model": "lab-small", "max_output_tokens": TOKENS, "input": [
                {"type": "message", "role": "user", "content": [{"type": "input_text", "text": "soak"}]}]}
        if kind.endswith("-sse"):
            data["stream"] = True
        while not self.stop.is_set():
            started = boottime_ns()
            code, body = http(FORWARDER + path, key=self.key, data=data, timeout=15,
                              headers={"X-Fake-Delay-Ms": TOKEN_DELAY_MS})
            ok, backend = se.response_outcome(kind, code, body, self.sites_by_ip)
            self.traffic.add(kind, ok, code, started, backend)
            self.stop.wait(self.args.pace)

    def websocket_loop(self):
        address = urlsplit(FORWARDER)
        socket, turns = None, 0
        while not self.stop.is_set():
            started, ok, status = boottime_ns(), False, 0
            try:
                if socket is None:
                    socket, turns = WebSocket(address.hostname, address.port, "/v1/responses", self.key), 0
                status = 101
                socket.turn(TOKENS)
                event = None
                while event not in WS_END:
                    event, _ = socket.receive()
                ok = event == "response.completed"
            except (OSError, RuntimeError, ValueError) as error:
                status = getattr(error, "status", status)
            self.traffic.add("websocket", ok, status, started)
            turns += 1
            if socket and (not ok or turns >= WS_TURNS):
                socket.close()
                socket = None
            self.stop.wait(self.args.pace)
        if socket:
            socket.close()

    # Samples.
    def site_pod(self, site):
        raw = json.loads(lab.run(lab.KUBECTL + ["get", "pods", "-l", f"app=cliproxy-{site}", "-o", "json"]))
        names = [p["metadata"]["name"] for p in raw["items"]
                 if not p["metadata"].get("deletionTimestamp") and p["status"].get("phase") == "Running"]
        if len(names) != 1:
            raise RuntimeError(f"expected one running pod, found {len(names)}")
        return names[0]

    def processes(self, site):
        output = lab.run(lab.KUBECTL + ["exec", "-i", self.site_pod(site), "-c", "agent", "--", "/bin/sh", "-s"],
                         stdin=PROC_PROBE, timeout=8)
        metrics = se.parse_proc(output, site)
        if not metrics:
            raise RuntimeError("no proxy or agent process found")
        return metrics

    @staticmethod
    def forwarder():
        code, body = http(FORWARDER + "/forwarder/status", timeout=1)
        if code != 200:
            raise RuntimeError(f"HTTP {code}")
        return se.forwarder_metrics(json.loads(body))

    @staticmethod
    def etcd_status():
        # etcdctl exits non-zero when one member is down but still prints the others.
        done = subprocess.run(lab.ETCDCTL + ["endpoint", "status"], capture_output=True, text=True, timeout=8)
        rows = json.loads(done.stdout) if done.stdout.strip() else []
        if not rows:
            raise RuntimeError(done.stderr.strip()[:200] or "no endpoint answered")
        return se.etcd_status_metrics(rows, ETCD_PORTS)

    @staticmethod
    def etcd_leases():
        raw = json.loads(lab.run(lab.ETCDCTL + ["lease", "list"]))
        return {"etcd.leases": len(raw.get("leases") or [])}

    def etcd_wal(self, endpoint):
        member = ETCD_PORTS.get(urlsplit(endpoint).port, "other")
        with self.https.open(endpoint + "/metrics", timeout=3) as response:
            return se.parse_wal_metrics(response.read().decode(errors="replace"), member)

    def provider(self):
        metrics = se.provider_metrics(lab.provider(), self.labels, self.sites_by_ip)
        interval = se.interval_success(self.previous_metrics, metrics)
        self.previous_metrics = metrics
        if interval is not None:
            metrics["provider.interval_success_pct"] = interval
        return metrics

    @staticmethod
    def host():
        metrics = {}
        psi = Path("/proc/pressure/io")
        if psi.exists():
            metrics.update(se.parse_psi(psi.read_text()))
        for line in Path("/proc/meminfo").read_text().splitlines():
            if line.startswith("MemAvailable:"):
                metrics["host.mem_available_mb"] = int(line.split()[1]) // 1024
        return metrics

    def collect(self):
        metrics, errors = {}, []
        parts = [(f"site {site} processes", lambda site=site: self.processes(site)) for site in lab.SITES]
        parts += [("forwarder", self.forwarder), ("etcd status", self.etcd_status), ("etcd leases", self.etcd_leases)]
        parts += [(f"etcd {ETCD_PORTS.get(urlsplit(e).port, e)} metrics", lambda e=e: self.etcd_wal(e))
                  for e in self.endpoints]
        parts += [("fake provider", self.provider), ("host", self.host)]
        for name, action in parts:
            try:
                metrics.update(action())
            except ERRORS as error:
                errors.append(f"{name}: {error or type(error).__name__}")
        return metrics, errors

    def topology(self, maximum):
        try:
            return labwatch.settled_topology(maximum)[1]
        except ERRORS as error:
            return [f"Final state unreadable: {error or type(error).__name__}"]

    def between_faults(self):
        """Exactly one writer plus one standby while no fault runs."""
        active, generation = self.phase.snapshot()
        if active or HOLD.is_set():
            return
        problems = self.topology(0) and self.topology(5)
        if not problems or self.phase.snapshot() != (None, generation):
            return
        safety = [p for p in problems if se.classify_error(p) == "safety"]
        if safety:
            self.violation("Between faults: " + "; ".join(safety))
        else:
            self.anomaly("Between faults: " + "; ".join(problems))

    def sample_loop(self):
        interval, count = self.args.sample_interval, 0
        next_at = time.monotonic()
        while not self.stop.is_set():
            began = time.monotonic()
            try:
                metrics, errors = self.collect()
                self.record({"type": "sample", "elapsed_s": round(began - self.started_mono, 1),
                             "took_s": round(time.monotonic() - began, 2), "metrics": metrics,
                             "traffic": {**self.traffic.drain(), "fault_active": self.phase.take_touched()},
                             "errors": errors})
                self.between_faults()
                count += 1
                if count % 10 == 0:
                    self.summary()
                self.progress("violation" if HOLD.is_set() else "running")
            except Exception as error:  # Keep sampling; the journal shows the failure.
                self.anomaly(f"Sampler failed: {error!r}")
            next_at += interval
            while next_at <= time.monotonic():
                next_at += interval
            self.stop.wait(next_at - time.monotonic())

    # Faults.
    @staticmethod
    def voter_stop(member, folder):
        """Stop one etcd voter for VOTER_HOLD_S under load; authority and clients must not notice."""
        folder.mkdir()
        result = {"fault": "etcd-voter-stop", "member": member, "errors": [], "clean": False}
        container = f"cliproxy-lab-etcd-{member}"
        fault_sh = [str(lab.LAB / "scripts/fault.sh")]
        before = after = sampler = None
        history, stopped, interrupted = [], False, False
        with ThreadPoolExecutor(max_workers=4) as pool:
            try:
                lab.restore_a()
                sampler = lab.Sampler(pool, folder)
                lab.wait_for(lambda: any(r["status"] == 200 and r["backend"] == "a" for r in sampler.traffic),
                             20, "fixture-confirmed traffic from writer A")
                initial = lab.authority()
                if not initial["entry"] or initial["entry"]["holder"] != "a" or not lab.status_writer(lab.agent("a")):
                    raise RuntimeError("A was not writer before the etcd fault")
                before = lab.provider()
                result.update(boottime_offset_ns=time.time_ns() - boottime_ns(), fault_ns=boottime_ns(),
                              fault_time=iso())
                print(f"etcd-voter-stop {member} fault {result['fault_time']}", flush=True)
                stopped = True
                lab.run(fault_sh + ["stop", container], timeout=30)
                time.sleep(VOTER_HOLD_S)
                lab.run(fault_sh + ["start", container], timeout=60)
                stopped = False
                result["start_ack_ns"] = boottime_ns()
                lab.wait_for(lambda: quiet(lab.etcd_leader), 60, "three etcd members agreeing on a leader")
                lab.wait_for(lambda: any(r["started_ns"] > result["start_ack_ns"] and r["status"] == 200 and
                                         r["backend"] for r in sampler.traffic),
                             25, "successful fixture request after the member returned")
                after = lab.provider()
                history = lab.authority_history(initial, lab.authority())
                result["authority_changed"] = any(row["entry"] != initial["entry"] for row in history)
                if result["authority_changed"]:
                    first_b = next((r for r in sampler.traffic if r["backend"] == "b"), None)
                    if first_b:
                        result["first_success_ns"] = first_b["ended_ns"]
                    lab.verify(result, before, after, history, sampler.status, sampler.traffic)
                elif (any(lab.status_writer(pair["b"]) for pair in sampler.status) or
                      any(row["backend"] == "b" for row in sampler.traffic)):
                    result["errors"].append("Observed B serving without a change in the authority key")
            except KeyboardInterrupt:
                result["errors"].append("Interrupted")
                interrupted = True
            except ERRORS as error:
                result["errors"].append(str(error) or type(error).__name__)
            finally:
                try:
                    if stopped:
                        lab.run(fault_sh + ["start", container], timeout=60)
                    if sampler:
                        sampler.close()
                    if not HOLD.is_set() and se.classify(result["errors"]) != "safety":
                        lab.restore_a()
                        lab.wait_for(lambda: quiet(lab.etcd_leader), 60, "three etcd members after cleanup")
                        result["clean"] = True
                except ERRORS as error:
                    result["errors"].append(f"Cleanup failed: {error or type(error).__name__}")
        (folder / "evidence.json").write_text(json.dumps({
            "result": result, "provider_before": before, "provider_after": after, "authority_history": history,
            "agent_status": sampler.status if sampler else [], "traffic": sampler.traffic if sampler else [],
        }, indent=2) + "\n")
        return result, interrupted

    def run_fault(self, item, folder):
        fault = item["fault"]
        if fault in lab.FAULTS:
            return lab.trial(fault, folder)
        if fault == "pod-delete":
            return fix1.trial("pod-delete", folder)
        if fault == "etcd-leader-pause":
            return lab.leader_pause(folder)
        return self.voter_stop(item["member"], folder)

    def fault(self, item):
        name = item["fault"]
        folder = self.out / f"fault-{item['index']:03d}-{name}"
        late = time.monotonic() - self.started_mono - item["at_s"]
        began = time.time()
        self.phase.begin(name)
        with self.lock:
            self.current = item
        self.progress("running")
        print(f"soak fault #{item['index']} {name} at {iso(began)}", flush=True)
        try:
            result, interrupted = self.run_fault(item, folder)
        except ERRORS as error:
            result, interrupted = {"fault": name, "errors": [f"Fault runner failed: {error}"], "clean": False}, False
        failed = None
        if result.get("fault_ns") and (folder / "load.csv").exists():
            with (folder / "load.csv").open(newline="") as file:
                failed = se.failed_since(csv.DictReader(file), result["fault_ns"])
        errors = list(result["errors"]) + se.fault_errors(name, result, failed)
        self.check_safety(errors, f"fault #{item['index']} {name}")
        if not HOLD.is_set() and not interrupted:
            errors += [f"After recovery: {p}" for p in self.topology(60)]
            self.check_safety(errors, f"fault #{item['index']} {name}")
        self.phase.end()
        classification = se.classify(errors)
        entry = self.record({"type": "fault", "t": began, "t_end": time.time(), "index": item["index"],
                             "fault": name, "member": item.get("member"), "late_s": round(late, 1),
                             "classification": classification, "errors": errors, "gap_s": result.get("gap_s"),
                             "failed_requests": failed, "clean": result.get("clean"),
                             "leader": result.get("leader"), "folder": str(folder)})
        with self.lock:
            self.done = item["index"]
            self.current = None
            self.last_fault = {k: entry[k] for k in ("index", "fault", "classification", "time")}
            self.findings += classification != "pass"
        self.summary()
        self.progress("violation" if HOLD.is_set() else "running")
        if interrupted:
            raise KeyboardInterrupt
        # Like the drill suites: never inject the next fault into a lab whose cleanup failed.
        if not result.get("clean") and not HOLD.is_set():
            raise RuntimeError(f"Fault #{item['index']} {name} left the lab unclean; evidence {folder}")

    def wait_until(self, at_s):
        """Sleep until at_s after the start; False when the soak is stopping."""
        while not self.stop.is_set():
            remaining = self.started_mono + at_s - time.monotonic()
            if remaining <= 0:
                return True
            self.stop.wait(min(remaining, 5))
        return False

    def run(self):
        self.started_mono, self.started = time.monotonic(), iso()
        self.record({"type": "start", "seed": self.args.seed, "duration_s": self.duration_s,
                     "interval_s": se.parse_duration(self.args.fault_interval), "sample_s": self.args.sample_interval,
                     "pace_s": self.args.pace, "faults": self.args.faults, "schedule": self.schedule,
                     "pid": os.getpid(), "argv": sys.argv[1:]})
        state, reason = "aborted", None
        try:
            lab.restore_a()
            problems = self.topology(30)
            if problems:
                raise RuntimeError("Lab is not one writer plus one standby before the soak: " + "; ".join(problems))
            self.threads = [threading.Thread(target=self.http_loop, args=(kind,), daemon=True, name=kind)
                            for kind in KINDS if kind != "websocket"]
            self.threads += [threading.Thread(target=self.websocket_loop, daemon=True, name="websocket"),
                             threading.Thread(target=self.sample_loop, daemon=True, name="sampler")]
            for thread in self.threads:
                thread.start()
            self.progress("running")
            for item in self.schedule:
                if not self.wait_until(item["at_s"]):
                    break
                self.fault(item)
            if not HOLD.is_set() and self.wait_until(self.duration_s):
                problems = self.topology(60)
                self.check_safety(problems, "End of soak")
                if problems and not HOLD.is_set():
                    self.anomaly("End of soak: " + "; ".join(problems))
            state = "completed with findings" if self.findings else "passed"
        except KeyboardInterrupt:
            reason = "interrupted"
        except ERRORS as error:
            reason = str(error) or type(error).__name__
        finally:
            self.stop.set()
            for thread in self.threads:
                thread.join(timeout=20)
            self.traffic.close()
            if HOLD.is_set():
                state, reason = "violation", self.violations[0] if self.violations else reason
            self.record({"type": "end", "state": state, "reason": reason})
            with self.lock:
                self.journal.close()
            self.summary()
            self.progress(state)
            print(f"Soak {state}{': ' + reason if reason else ''}. Summary {self.out / 'summary.md'}", flush=True)
            if HOLD.is_set():
                print("SAFETY VIOLATION: the lab was left in place for inspection.", file=sys.stderr, flush=True)
        return EXIT[state]


def quiet(fn, *args):
    try:
        return fn(*args)
    except ERRORS:
        return None


def install_hold(soak):
    """Stop restores and handbacks once a verifier reports a safety violation."""
    def watched(original):
        def check(result, *args):
            before = len(result["errors"])
            try:
                return original(result, *args)
            finally:
                soak.check_safety(result["errors"][before:], result.get("fault", "fault"))
        return check

    def guarded(original):
        def guard(*args):
            if HOLD.is_set():
                raise RuntimeError("Lab held after a safety violation; not restoring")
            return original(*args)
        return guard

    # drill.trial, leader_pause and fix1-drill.trial resolve these names at call time.
    lab.verify = watched(lab.verify)
    fix1.verify_fence = watched(fix1.verify_fence)
    lab.restore_a = guarded(lab.restore_a)
    lab.recreate_crashed_pod = guarded(lab.recreate_crashed_pod)


def dry_run(args, schedule):
    duration, interval = se.parse_duration(args.duration), se.parse_duration(args.fault_interval)
    print(f"Soak dry run: seed {args.seed}, duration {hms(duration)}, fault interval {hms(interval)}, "
          f"{len(schedule)} faults, sample every {args.sample_interval} s. Nothing is started.")
    print("\nWhole run:")
    print(f"  - client loops through {FORWARDER} every {args.pace} s each: " + ", ".join(KINDS))
    print(f"  - samples: kubectl exec <site pod> -c agent -- /bin/sh -s (proxy/agent RSS and FDs), "
          "GET /forwarder/status, etcdctl endpoint status and lease list, GET <etcd>/metrics, "
          "GET /_fake/counters, /proc/pressure/io")
    print("  - between faults: exactly one writer plus one standby, else stop on a safety violation")
    for item in schedule:
        member = f" (member {item['member']})" if item.get("member") else ""
        print(f"\n#{item['index']} at {hms(item['at_s'])}: {item['fault']}{member}")
        for step in se.commands_for(item):
            print(f"  - {step}")
    print(f"\nEnd at {hms(duration)}: final topology check, summary.md.")


def main():
    parser = argparse.ArgumentParser(description=__doc__.split("\n\n")[0],
                                     formatter_class=argparse.RawDescriptionHelpFormatter,
                                     epilog=__doc__.split("\n\n", 1)[1])
    parser.add_argument("--duration", default="6h", help="soak length, e.g. 6h, 90m (default 6h)")
    parser.add_argument("--fault-interval", default="10m", help="time between faults (default 10m)")
    parser.add_argument("--seed", type=int, default=None, help="schedule seed (default: time-based, recorded)")
    parser.add_argument("--out", help="new results directory (required unless --dry-run)")
    parser.add_argument("--sample-interval", type=int, default=30, help="seconds between samples (default 30)")
    parser.add_argument("--pace", type=float, default=0.5, help="pause between requests per client loop (s)")
    parser.add_argument("--faults", default=",".join(se.FAULTS), help="comma-separated subset of fault types")
    parser.add_argument("--dry-run", action="store_true", help="print schedule and commands; touch nothing")
    args = parser.parse_args()
    try:
        duration, interval = se.parse_duration(args.duration), se.parse_duration(args.fault_interval)
    except ValueError as error:
        parser.error(str(error))
    faults = tuple(f for f in args.faults.split(",") if f)
    if not faults or any(f not in se.FAULTS for f in faults):
        parser.error(f"--faults must be a subset of {','.join(se.FAULTS)}")
    if args.sample_interval < 5 or args.pace < 0.1:
        parser.error("--sample-interval must be at least 5 and --pace at least 0.1")
    args.faults = list(faults)
    if args.seed is None:
        args.seed = int(time.time())
    schedule = se.build_schedule(args.seed, duration, interval, faults)
    if args.dry_run:
        dry_run(args, schedule)
        return 0
    if not args.out:
        parser.error("--out is required")
    out = Path(args.out)
    if out.exists():
        parser.error(f"{out} exists; the soak never resumes, choose a new directory")

    load_lab()
    lab.ADMIN = (Path(os.environ["LAB_FIXTURES"]) / "admin-token").read_text().strip()
    if len(lab.ADMIN) != 52 or not lab.ADMIN.startswith("lab-") or any(c not in "0123456789abcdef" for c in lab.ADMIN[4:]):
        parser.error("expected a generated lab admin token")
    # Survive the terminal going away; stop cleanly on TERM or INT.
    signal.signal(signal.SIGHUP, signal.SIG_IGN)
    signal.signal(signal.SIGTERM, signal.default_int_handler)
    out.mkdir(parents=True)
    soak = Soak(args, schedule, out)
    install_hold(soak)
    return soak.run()


if __name__ == "__main__":
    sys.exit(main())
