"""Run Increment 1 fixture faults and retain the client, agent and etcd evidence."""
import argparse
import base64
from concurrent.futures import ThreadPoolExecutor
import csv
from datetime import datetime
import json
import math
import os
from pathlib import Path
from urllib.parse import quote, urlsplit
import signal
import statistics
import subprocess
import sys
import threading
import time

from traffic import boottime_ns, csv_writer, http, timestamp

LAB = Path(os.environ["LAB"])
SCRIPTS = Path(__file__).resolve().parent
SITES = {site: os.environ[f"NODE_{site.upper()}_IP"] for site in ("a", "b")}
FAULTS = {"proxy-crash": 2, "proxy-hang": 7, "node-pause": 10, "node-isolate": 10, "handover": None}
AUTHORITY = "/cliproxy-ha/v1/authority"
ACQUIRED = "/cliproxy-ha/v1/s2/acquired"
LEADER_PAUSE = "etcd-leader-pause"

KUBECTL = [str(LAB / ".tools/bin/kubectl"), "--kubeconfig", os.environ["LAB_KUBECONFIG"],
           "--context", os.environ["LAB_KUBE_CONTEXT"], "-n", "cliproxy-lab"]
ETCDCTL = [str(LAB / ".tools/bin/etcdctl"), "--cacert", os.environ["ETCD_CA"],
           "--cert", os.environ["ETCD_CLIENT_CERT"], "--key", os.environ["ETCD_CLIENT_KEY"],
           "--endpoints", os.environ["ETCD_HOST_ENDPOINTS"], "--dial-timeout=1s",
           "--command-timeout=2s", "-w", "json"]


def run(argv, *, timeout=8, stdin=None, env=None):
    result = subprocess.run(argv, input=stdin, text=True, capture_output=True, timeout=timeout, env=env)
    if result.returncode:
        detail = result.stderr.strip() or f"exit {result.returncode}"
        raise RuntimeError(f"{Path(argv[0]).name}: {detail}")
    return result.stdout


def wait_for(predicate, maximum, description):
    end = time.monotonic() + maximum
    while time.monotonic() < end:
        if value := predicate():
            return value
        time.sleep(0.1)
    raise RuntimeError(f"Timed out waiting for {description}")


def decoded(data):
    try:
        value = json.loads(data)
        return value if isinstance(value, dict) else {}
    except (UnicodeDecodeError, ValueError):
        return {}


def agent(site, path="/v1/status", data=None):
    start = boottime_ns()
    code, body = http(f"http://{SITES[site]}:8318{path}", key=ADMIN, data=data)
    return {"status": code, "start_ns": start, "end_ns": boottime_ns(), "body": decoded(body)}


def provider():
    code, body = http(os.environ["FAKE_PROVIDER_URL"] + "/_fake/counters")
    if code != 200:
        raise RuntimeError("Fake-provider counters unreachable")
    return decoded(body)


def ready(site, path="/readyz"):
    code, body = http(f"http://{SITES[site]}:8317{path}")
    return code, decoded(body)


def serving(site):
    code, body = ready(site)
    return code == 200 and body.get("state") == "serving" and body.get("incarnation", 0) > 0


def status_writer(sample):
    return sample["status"] == 200 and sample["body"].get("role") == "writer"


def handover(source, target):
    response = agent(source, "/v1/handover", {"to": target})
    attempt = response["body"].get("attempt_id")
    if response["status"] not in (200, 201, 202) or not isinstance(attempt, str) or not attempt:
        raise RuntimeError(f"Handover {source} -> {target} rejected (HTTP {response['status']})")
    return attempt


class HistoryCompacted(RuntimeError):
    """A historical read hit an etcd compaction, so the evidence cannot be complete."""


def etcd_get(key, revision=None):
    args = ["get", key]
    if revision is not None:
        args.append(f"--rev={revision}")
    env = {k: v for k, v in os.environ.items() if not k.startswith("ETCDCTL_")}
    # Retain the same historical revision across retries. A transient observer
    # timeout after the measurement must not leave a hole in authority history.
    retry_until = time.monotonic() + 20
    while True:
        try:
            raw = json.loads(run(ETCDCTL + args, env=env))
            break
        except RuntimeError as error:
            if "required revision has been compacted" in str(error):
                raise HistoryCompacted(
                    f"etcd compacted revision {revision} of {key} before the drill read it, so the "
                    "authority history is incomplete. Rerun the trial; the lab compacts hourly.") from error
            transient = ("context deadline exceeded", "code = Unavailable", "etcdserver: no leader",
                         "etcdserver: leader changed")
            if time.monotonic() >= retry_until or not any(s in str(error) for s in transient):
                raise
            time.sleep(0.1)
    rows = raw.get("kvs", [])
    if len(rows) > 1:
        raise RuntimeError(f"Read of {key} returned more than one key")
    return int(raw["header"]["revision"] if revision is None else revision), rows[0] if rows else None


def authority(revision=None):
    revision, kv = etcd_get(AUTHORITY, revision)
    entry = None
    if kv:
        value = json.loads(base64.b64decode(kv["value"]))
        # The agent's incarnation is the authority key's ModRevision. Lease builds
        # created the key fresh on every acquisition, so both revisions were equal
        # there. The create revision and lease stay as evidence of the build.
        entry = {"holder": value["holder"], "incarnation": int(kv["mod_revision"]),
                 "mod_revision": int(kv["mod_revision"]), "create_revision": int(kv["create_revision"]),
                 "lease": int(kv.get("lease", 0))}
    return {"revision": revision, "entry": entry}


def authority_history(initial, end):
    """Return the initial row, the first revision of every later authority state, and the end row.

    Heartbeats add several etcd revisions per second, so the window is bisected
    instead of read revision by revision. Every acquisition rewrites the acquired
    marker, which is never deleted, and only an acquisition can recreate a deleted
    authority key. Equal (authority, marker) pairs at both ends of a range therefore
    prove that the authority did not change inside it.
    """
    def probe(revision):
        row = authority(revision)
        marker = etcd_get(ACQUIRED, revision)[1]
        row["acquired_mod_revision"] = int(marker["mod_revision"]) if marker else 0
        return row

    def same(lo, hi):
        return lo["entry"] == hi["entry"] and lo["acquired_mod_revision"] == hi["acquired_mod_revision"]

    def split(lo, hi):
        if same(lo, hi):
            return
        if hi["revision"] - lo["revision"] == 1:
            rows.append(hi)
            return
        middle = probe((lo["revision"] + hi["revision"]) // 2)
        split(lo, middle)
        split(middle, hi)

    first, last = probe(initial["revision"]), probe(end["revision"])
    if first["entry"] != initial["entry"]:
        raise RuntimeError("Authority history disagrees with the initial read")
    rows = [first]
    split(first, last)
    if rows[-1]["revision"] != last["revision"]:
        rows.append(last)
    return rows


def etcd_leader():
    # The lab publishes one loopback port per member. Select the member whose
    # response identifies itself as leader, with all three agreeing.
    member_ports = {12371: "a", 12372: "b", 12373: "w"}
    rows = json.loads(run(ETCDCTL + ["endpoint", "status"]))
    leaders = {row["Status"]["leader"] for row in rows}
    if len(rows) != 3 or len(leaders) != 1:
        raise RuntimeError("Lab etcd endpoints disagree on the leader")
    leader = leaders.pop()
    for row in rows:
        if leader and row["Status"]["header"]["member_id"] == leader:
            return member_ports[urlsplit(row["Endpoint"]).port]
    raise RuntimeError("Lab etcd leader could not be identified")


def signal_proxy(sig, pod):
    run(KUBECTL + ["exec", "-i", pod, "-c", "agent", "--", "/bin/sh", "-s", "--", sig],
        stdin=(SCRIPTS / "proxy-signal.sh").read_text())


def proxy_pod():
    def running_pod():
        raw = json.loads(run(KUBECTL + ["get", "pods", "-l", "app=cliproxy-a", "-o", "json"]))
        pods = [p for p in raw["items"] if not p["metadata"].get("deletionTimestamp")
                and p["status"].get("phase") == "Running"
                and p["spec"].get("nodeName") == os.environ["NODE_A"]]
        return pods[0]["metadata"]["name"] if len(pods) == 1 else None

    # The host-network listeners can start before the replacement Pod reaches
    # Running in the apiserver. Wait for a unique target before injecting.
    return wait_for(running_pod, 20, "one running site A proxy pod")


def undo_node(action):
    run([str(SCRIPTS / "node-fault.sh"), action], timeout=35)


def fault_actions(fault):
    if fault == "proxy-crash":
        pod = proxy_pod()
        return lambda: signal_proxy("KILL", pod), lambda: None, pod
    if fault == "proxy-hang":
        pod = proxy_pod()
        return lambda: signal_proxy("STOP", pod), lambda: signal_proxy("CONT", pod), None
    if fault == "node-pause":
        return lambda: undo_node("pause"), lambda: undo_node("unpause"), None
    if fault == "node-isolate":
        return lambda: undo_node("disconnect"), lambda: undo_node("reconnect"), None
    return lambda: handover("a", "b"), lambda: None, None


def recreate_crashed_pod(pod):
    current = authority()["entry"]
    target = agent("b")
    if (not current or current["holder"] != "b" or not status_writer(target) or
            target["body"]["incarnation"] != current["incarnation"] or serving("a")):
        raise RuntimeError("Cannot recycle the crashed A pod without a confirmed B writer")
    # Between independent crash trials, clear kubelet's cumulative crash
    # restart backoff. Measure and verify failover before touching the pod.
    # The old pod can briefly restart its proxy before termination completes.
    # Its host-network listeners must be gone before attempting handback.
    run(KUBECTL + ["delete", "pod", pod, "--ignore-not-found", "--wait=true", "--timeout=40s"], timeout=45)


def restore_a():
    wait_for(lambda: ready("a", "/startupz")[0] == 200 and ready("b", "/startupz")[0] == 200,
             75, "both proxies to start")
    writer = wait_for(lambda: next((s for s in SITES if serving(s)), None), 30, "a serving proxy")
    wait_for(lambda: all(ready(site, "/ready-k8s")[0] == 200 for site in SITES),
             75, "both proxy readiness probes")
    if writer == "b" and not serving("a"):
        def eligible_a():
            sample = agent("a")
            body = sample["body"]
            return (sample["status"] == 200 and body.get("role") == "standby" and
                    body.get("holder") == "b" and body.get("eligibility_reasons") == [])

        wait_for(eligible_a, 75, "A's campaign eligibility after recovery")
        handover("b", "a")
    wait_for(lambda: serving("a") and not serving("b"), 20, "only A serving")
    wait_for(lambda: all(ready(site, "/ready-k8s")[0] == 200 for site in SITES),
             20, "both proxies ready")
    current = authority()["entry"]
    status_a, status_b = agent("a"), agent("b")
    if (not current or current["holder"] != "a" or not status_writer(status_a) or
            status_a["body"].get("incarnation") != current["incarnation"] or
            status_b["status"] != 200 or status_writer(status_b)):
        raise RuntimeError("Restored serving state disagrees with etcd or agent status")


def observed_deadline(sample):
    raw = sample["body"]
    time_ns = raw.get("valid_until_boottime_ns")
    if type(time_ns) is int and time_ns > 0:
        return time_ns
    for field, ns_per_unit in (("valid_until_margin_ns", 1), ("valid_until_margin_ms", 1_000_000)):
        margin = raw.get(field)
        if type(margin) in (float, int) and margin > 0:
            # Request start bounds the earliest instant at which the agent measured its margin.
            return sample["start_ns"] + int(margin * ns_per_unit)
    return None


def authority_build(entries):
    """Name the build that wrote the authority entries: "heartbeat", "lease" or "mixed".

    Heartbeat builds never attach a lease. Lease builds attach one and create the
    key fresh on every acquisition. Anything else means the sites run different builds.
    """
    entries = [entry for entry in entries if entry]
    if all(entry["lease"] == 0 for entry in entries):
        return "heartbeat"
    if all(entry["lease"] != 0 and entry["create_revision"] == entry["mod_revision"] for entry in entries):
        return "lease"
    return "mixed"


def verify(result, before, after, history, samples, traffic):
    def require(condition, problem):
        if not condition and problem not in result["errors"]:
            result["errors"].append(problem)

    transitions = []
    previous = None
    for row in history:
        entry = row["entry"]
        if entry != previous:
            transitions.append(entry)
            previous = entry
    build = authority_build(transitions)
    require(build != "mixed", "etcd history mixes lease-backed and heartbeat authority entries")
    # A heartbeat build deletes the key only in a committed handover; a takeover
    # overwrites it (A, B). A lease build deletes it on every change (A, None, B).
    deleted = build == "lease" or bool(result.get("attempt_id"))
    history_ok = (
        build != "mixed" and len(transitions) >= 2 and transitions[1:-1] == ([None] if deleted else []) and
        transitions[0] and transitions[0]["holder"] == "a" and
        transitions[-1] and transitions[-1]["holder"] == "b" and
        transitions[-1]["incarnation"] > transitions[0]["incarnation"]
    )
    require(history_ok, f"etcd history does not show A, {'no holder, ' if deleted else ''}"
                        f"then a newer B incarnation ({build} build)")
    incarnations = {"a": transitions[0]["incarnation"], "b": transitions[-1]["incarnation"]} if history_ok else {}
    # A and B requests are issued concurrently. Compare only reported writers with valid deadlines.
    saw_writer = set()
    deadlines_a = []
    for pair in samples:
        active = set()
        for site, sample in pair.items():
            if not status_writer(sample):
                continue
            incarnation = sample["body"].get("incarnation")
            if history_ok:
                require(incarnation == incarnations[site], f"Site {site} claimed an unexpected incarnation")
            deadline = observed_deadline(sample)
            require(deadline is not None, f"Site {site} reported writer without a deadline")
            if deadline is not None and deadline > sample["end_ns"]:
                active.add(site)
                saw_writer.add(site)
                if site == "a":
                    deadlines_a.append(deadline)
        require(len(active) <= 1, "One status sampling round observed two valid writers")
    require(saw_writer == {"a", "b"}, "Missing valid writer status/deadline evidence for A or B")

    def counts(snapshot, site):
        return snapshot["by_source_ip"].get(SITES[site], {})

    a_before, a_after = counts(before, "a"), counts(after, "a")
    b_before, b_after = counts(before, "b"), counts(after, "b")
    require(before["epoch"] == after["epoch"], "Provider counters were reset during the drill")
    require(b_after.get("requests", 0) > b_before.get("requests", 0), "Missing provider traffic from B")
    if deadlines_a:
        # An unseen heartbeat may extend the actual deadline. The observed bound is stricter.
        cutoff = min(max(deadlines_a), result.get("first_success_ns", max(deadlines_a)))
        latest = a_after.get("last", {})
        offset = result["boottime_offset_ns"]
        result["a_deadline_bound_unix_ns"] = cutoff + offset
        require(a_after.get("requests", 0) >= a_before.get("requests", 0), "A provider counter went backwards")
        if a_after.get("requests", 0) > a_before.get("requests", 0):
            require(0 < latest.get("at_unix_ns", 0) <= cutoff + offset,
                    "Provider saw A traffic after the last observed deadline bound or B recovery")
    if result["fault"] == "handover":
        failures = [row for row in traffic if row["ended_ns"] >= result["fault_ns"] and
                    (row["status"] != 200 or not row["backend"])]
        result["failed_requests"] = len(failures)
        require(not failures, f"Handover client loop recorded {len(failures)} failed or unattributed requests")


class Sampler:
    def __init__(self, executor, folder):
        self.stop = threading.Event()
        self.traffic = []
        self.status = []
        self.load_process = subprocess.Popen([str(SCRIPTS / "load.sh"), "-"],
                                             stdout=subprocess.PIPE, text=True)
        self.jobs = [executor.submit(self.load, folder / "load.csv"), executor.submit(self.monitor, executor)]

    def load(self, path):
        with self.load_process.stdout as stream, path.open("x", newline="") as file:
            writer = csv_writer(file)
            for row in csv.DictReader(stream):
                for field in ("status", "started_ns", "ended_ns"):
                    row[field] = int(row[field])
                row["latency_ms"] = float(row["latency_ms"])
                writer.writerow(row)
                file.flush()
                self.traffic.append(row)

    def monitor(self, executor):
        while not self.stop.is_set():
            checks = {site: executor.submit(agent, site) for site in SITES}
            self.status.append({site: check.result() for site, check in checks.items()})
            self.stop.wait(0.075)

    def close(self):
        self.stop.set()
        self.load_process.terminate()
        try:
            status = self.load_process.wait(timeout=15)
        except subprocess.TimeoutExpired:
            self.load_process.kill()
            self.load_process.wait()
            raise
        finally:
            for job in self.jobs:
                job.result()
        if status:
            raise RuntimeError(f"load.sh exited with status {status}")


def trial(fault, folder):
    folder.mkdir()
    result = {"fault": fault, "errors": [], "clean": False}
    before = after = None
    history = []
    interrupted = False
    prepared = False
    injected = False
    undone = False

    with ThreadPoolExecutor(max_workers=4) as executor:
        sampler = None
        try:
            restore_a()
            prepared = True
            inject, undo, crashed_pod = fault_actions(fault)
            sampler = Sampler(executor, folder)
            wait_for(lambda: any(row["status"] == 200 and row["backend"] == "a" for row in sampler.traffic),
                     20, "fixture-confirmed client traffic through A")
            wait_for(lambda: sampler.status and status_writer(sampler.status[-1]["a"]) and
                     sampler.status[-1]["b"]["status"] == 200 and not status_writer(sampler.status[-1]["b"]),
                     10, "A writer and B non-writer status")
            initial = authority()
            if not initial["entry"] or initial["entry"]["holder"] != "a":
                raise RuntimeError("Authority changed before injection")
            before = provider()
            if not before["by_source_ip"].get(SITES["a"], {}).get("requests"):
                raise RuntimeError("Missing provider evidence from A before injection")

            result["boottime_offset_ns"] = time.time_ns() - boottime_ns()
            fault_ns = boottime_ns()
            result["fault_ns"] = fault_ns
            result["fault_time"] = timestamp(fault_ns + result["boottime_offset_ns"])
            print(f"{fault} fault {result['fault_time']}", flush=True)
            injected = True
            result["attempt_id"] = inject()
            result["fault_ack_ns"] = boottime_ns()

            success = wait_for(lambda: next((row for row in sampler.traffic
                                             if row["ended_ns"] >= fault_ns and row["status"] == 200 and
                                             row["backend"] == "b"), None), 25,
                               "first successful request from B through the forwarder")
            gap = (success["ended_ns"] - fault_ns) / 1_000_000_000
            result.update(first_success=success["timestamp"], first_success_ns=success["ended_ns"], gap_s=gap)
            print(f"{fault} first success {success['timestamp']} gap {gap:.3f} s", flush=True)
            if FAULTS[fault] is not None and gap > FAULTS[fault]:
                result["errors"].append(f"Recovery exceeded {FAULTS[fault]} s")

        except KeyboardInterrupt:
            result["errors"].append("Interrupted")
            interrupted = True
        except (RuntimeError, OSError, ValueError, KeyError, subprocess.TimeoutExpired) as error:
            result["errors"].append(str(error))
        finally:
            if injected:
                # Release the injected fault before collecting final evidence or handing authority back.
                try:
                    undo()
                    undone = True
                    if not crashed_pod:
                        wait_for(lambda: ready("a", "/startupz")[0] == 200 and agent("a")["status"] == 200,
                                 75, "A to come back after fault removal")
                    time.sleep(0.6)
                except (Exception, KeyboardInterrupt) as error:
                    result["errors"].append(f"Fault removal or A restart check failed: {error or type(error).__name__}")
            if sampler:
                try:
                    sampler.close()
                except (Exception, KeyboardInterrupt) as error:
                    result["errors"].append(f"Evidence collector failed: {error or type(error).__name__}")
            if injected:
                try:
                    if result.get("attempt_id"):
                        attempt = agent("a", "/v1/handover/" + quote(result["attempt_id"], safe=""))
                        result["handover_status"] = attempt["body"]
                        if attempt["status"] != 200:
                            result["errors"].append("Handover attempt status unavailable")
                    after = provider()
                    end = authority()
                    history = authority_history(initial, end)
                    if abs(time.time_ns() - boottime_ns() - result["boottime_offset_ns"]) > 2_000_000:
                        raise RuntimeError("Wall/boottime offset changed during provider evidence capture")
                    verify(result, before, after, history, sampler.status, sampler.traffic)
                except (Exception, KeyboardInterrupt) as error:
                    result["errors"].append(f"Safety evidence incomplete: {error or type(error).__name__}")

            try:
                if injected:
                    if not undone:
                        undo()
                    if crashed_pod and "first_success_ns" in result:
                        recreate_crashed_pod(crashed_pod)
                if prepared:
                    restore_a()
                result["clean"] = prepared
            except (Exception, KeyboardInterrupt) as error:
                result["errors"].append(f"Cleanup failed: {error or type(error).__name__}")

    (folder / "evidence.json").write_text(json.dumps({
        "result": result, "provider_before": before, "provider_after": after, "authority_history": history,
        "agent_status": sampler.status if sampler else [], "traffic": sampler.traffic if sampler else [],
    }, indent=2) + "\n")
    for error in result["errors"]:
        print(f"{fault}: {error}", file=sys.stderr)
    return result, interrupted


def leader_pause(folder):
    folder.mkdir()
    result = {"fault": LEADER_PAUSE, "errors": [], "clean": False}
    history, before, after = [], None, None
    interrupted = False
    paused = None

    def fault(action, member):
        run([str(LAB / "scripts/fault.sh"), action, f"cliproxy-lab-etcd-{member}"], timeout=20)

    with ThreadPoolExecutor(max_workers=4) as executor:
        sampler = None
        try:
            restore_a()
            sampler = Sampler(executor, folder)
            wait_for(lambda: any(r["status"] == 200 and r["backend"] == "a" for r in sampler.traffic),
                     20, "fixture-confirmed traffic from writer A")
            initial = authority()
            before = provider()
            leader = etcd_leader()
            if not initial["entry"] or initial["entry"]["holder"] != "a" or not status_writer(agent("a")):
                raise RuntimeError("A was not writer before the etcd fault")
            offset = time.time_ns() - boottime_ns()
            result.update(leader=leader, fault_ns=boottime_ns(), fault_time=timestamp(time.time_ns()),
                          boottime_offset_ns=offset)
            paused = leader
            fault("pause", leader)
            result["fault_ack_ns"] = boottime_ns()
            time.sleep(6)
            result["unpause_ns"] = boottime_ns()
            fault("unpause", leader)
            paused = None
            result["unpause_ack_ns"] = boottime_ns()
            wait_for(lambda: any(r["started_ns"] > result["unpause_ack_ns"] and
                                 r["status"] == 200 and r["backend"] for r in sampler.traffic),
                     25, "successful fixture request after etcd leader resumed")
            wait_for(lambda: all(agent(site)["status"] == 200 for site in SITES),
                     10, "both agent statuses after etcd leader resumed")
            final_a = agent("a")
            after = provider()
            history = authority_history(initial, authority())
            result["authority_changed"] = any(row["entry"] != initial["entry"] for row in history)
            transitions = final_a["body"]["last_transitions"]
            # Both agent and runner use UTC wall time for these retained transition records.
            fault_time = datetime.fromisoformat(result["fault_time"])
            transitions = [row for row in transitions if datetime.fromisoformat(row["at"]) >= fault_time]
            fences = []
            for i, transition in enumerate(transitions):
                if transition["role"] != "fenced" or transition["reason"] != "local_deadline":
                    continue
                recovery = next((row for row in transitions[i + 1:] if row["role"] == "writer"), None)
                duration = (datetime.fromisoformat(recovery["at"]) -
                            datetime.fromisoformat(transition["at"])).total_seconds() if recovery else None
                fences.append({"at": transition["at"], "duration_s": duration})
            result["self_fences"] = fences
            result["failed_requests"] = sum(r["ended_ns"] >= result["fault_ns"] and
                                            (r["status"] != 200 or not r["backend"]) for r in sampler.traffic)
            if result["authority_changed"]:
                first_b = next((r for r in sampler.traffic if r["backend"] == "b"), None)
                if first_b:
                    result["first_success_ns"] = first_b["ended_ns"]
                verify(result, before, after, history, sampler.status, sampler.traffic)
            elif (any(status_writer(pair["b"]) for pair in sampler.status) or
                  any(row["backend"] == "b" for row in sampler.traffic)):
                result["errors"].append("Observed B serving without a change in the authority key")
        except KeyboardInterrupt:
            result["errors"].append("Interrupted")
            interrupted = True
        except (RuntimeError, OSError, ValueError, KeyError, subprocess.TimeoutExpired) as error:
            result["errors"].append(str(error))
        finally:
            try:
                if paused is not None:
                    fault("unpause", paused)
                if sampler:
                    sampler.close()
                restore_a()
                etcd_leader()
                result["clean"] = True
            except (RuntimeError, OSError, ValueError, KeyError, subprocess.TimeoutExpired) as error:
                result["errors"].append(f"Cleanup failed: {error}")

    (folder / "evidence.json").write_text(json.dumps({
        "result": result, "provider_before": before, "provider_after": after, "authority_history": history,
        "agent_status": sampler.status if sampler else [], "traffic": sampler.traffic if sampler else [],
    }, indent=2) + "\n")
    for error in result["errors"]:
        print(f"{LEADER_PAUSE}: {error}", file=sys.stderr)
    return result, interrupted


def write_report(path, results):
    lines = ["# Increment 1 failover drills", "", "| Fault | Started | First B success | Gap (s) | Result |",
             "| --- | --- | --- | ---: | --- |"]
    for row in results:
        gap = f"{row['gap_s']:.3f}" if "gap_s" in row else "—"
        outcome = "<br>".join(e.replace("|", "&#124;").replace("\n", " ") for e in row["errors"]) or "PASS"
        lines.append(f"| {row['fault']} | {row.get('fault_time', '—')} | {row.get('first_success', '—')} | {gap} | {outcome} |")
    lines += ["", "| Fault | Target | Completed measurements | Min (s) | Median (s) | p95 (s) | Max (s) |",
              "| --- | --- | ---: | ---: | ---: | ---: | ---: |"]
    for fault in FAULTS:
        values = sorted(row["gap_s"] for row in results if row["fault"] == fault and "gap_s" in row)
        if values:
            target = f"≤ {FAULTS[fault]} s" if FAULTS[fault] is not None else "0 failed requests"
            p95 = values[math.ceil(0.95 * len(values)) - 1]
            lines.append(f"| {fault} | {target} | {len(values)} | {values[0]:.3f} | "
                         f"{statistics.median(values):.3f} | {p95:.3f} | {values[-1]:.3f} |")
    for row in results:
        if row["fault"] != LEADER_PAUSE or "self_fences" not in row:
            continue
        pauses = ", ".join(f"{f['duration_s']:.3f} s" if f["duration_s"] is not None else "still fenced"
                           for f in row["self_fences"]) or "none"
        lines.extend(["", f"Paused etcd member {row['leader'].upper()} for 6 s.",
                      f"A self-fences and durations: {pauses}.",
                      f"Authority key changed: {row['authority_changed']}. "
                      f"Failed or unattributed client requests: {row['failed_requests']}."])
    path.write_text("\n".join(lines) + "\n")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("drill", choices=(*FAULTS, LEADER_PAUSE, "all"))
    parser.add_argument("runs", nargs="?", type=int)
    args = parser.parse_args()
    runs = args.runs if args.runs is not None else (10 if args.drill == "all" else 1)
    if runs < 1:
        parser.error("runs must be positive")

    global ADMIN
    ADMIN = (Path(os.environ["LAB_FIXTURES"]) / "admin-token").read_text().strip()
    if len(ADMIN) != 52 or not ADMIN.startswith("lab-") or any(c not in "0123456789abcdef" for c in ADMIN[4:]):
        parser.error("expected a generated lab admin token")
    signal.signal(signal.SIGTERM, signal.default_int_handler)
    root = LAB / "results" / f"increment1-{time.strftime('%Y%m%dT%H%M%SZ', time.gmtime())}-{os.getpid()}"
    root.mkdir(parents=True)
    report = root.with_suffix(".md")
    results = []
    try:
        for fault in FAULTS if args.drill == "all" else (args.drill,):
            for i in range(1, runs + 1):
                folder = root / f"{fault}-{i:02d}"
                result, interrupted = leader_pause(folder) if fault == LEADER_PAUSE else trial(fault, folder)
                results.append(result)
                write_report(report, results)
                if interrupted or not result["clean"]:
                    return 1
        return int(any(row["errors"] for row in results))
    finally:
        print(f"Results {report}", flush=True)


if __name__ == "__main__":
    sys.exit(main())
