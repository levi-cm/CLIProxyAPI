"""Restart and reboot drill (R1-R7) under steady forwarder load.

R1/R2 power-cycle one site's k3d node container, R3 stops the control plane and
crashes A's proxy without the API, R4a/R4b power-cycle the whole lab in both
start orders, R5 rolls both deployments, R6 crash-loops A's proxy and R7 kills
B's standby agent. Every case runs inside labwatch.Evidence (fixture load
through the forwarder, agent status, proxy /readyz, sampled etcd authority and
the fake provider's request log), is checked with invariants.evaluate() (never
two writers, no provider traffic from a fenced site, one writer plus one
standby at the end) and is then cleaned up: faults removed, A restored as the
writer. The report lists time to first success, failed requests, authority
before and after, bounces, invariants and cleanup per case.

Run through `drill.sh restart [CASE ...]`. R4 stops the whole lab with
$LAB/scripts/lab.sh and takes its phase-1a lock.
"""
import argparse
import importlib
import json
import os
from pathlib import Path
import signal
import subprocess
import sys
import time

import drill as lab
import invariants
import labwatch
import restart_eval as rv
from traffic import boottime_ns, timestamp

fix1 = importlib.import_module("fix1-drill")

FAULT_SH = lab.LAB / "scripts/fault.sh"
LAB_SH = lab.LAB / "scripts/lab.sh"
LAB_COMMON = lab.LAB / "scripts/common.sh"
NETWORK = "k3d-cliproxy-lab"
MEMBERS = ("a", "b", "w")
NODES = {"a": (os.environ["NODE_A"], os.environ["NODE_A_CONTAINER"], os.environ["NODE_A_IP"]),
         "b": (os.environ["NODE_B"], os.environ["NODE_B_CONTAINER"], os.environ["NODE_B_IP"])}
SERVER = os.environ["FAKE_NODE_CONTAINER"]
SERVER_IP = os.environ["FAKE_NODE_IP"]
OTHER = {"a": "b", "b": "a"}
OPTIONS = {"node_down_s": 15, "power_off_s": 15, "observe_s": 30, "etcd_down_s": 45}


def quiet(fn, *args, **kwargs):
    """Call fn and return None on the errors a lab outage produces."""
    try:
        return fn(*args, **kwargs)
    except (RuntimeError, ValueError, KeyError, OSError, subprocess.TimeoutExpired):
        return None


def since(start_ns):
    return (boottime_ns() - start_ns) / 1e9


def fault_start(m):
    m["boottime_offset_ns"] = time.time_ns() - boottime_ns()
    m["fault_ns"] = boottime_ns()
    m["fault_time"] = timestamp(m["fault_ns"] + m["boottime_offset_ns"])
    print(f"{m['case']} fault {m['fault_time']}", flush=True)


def fault_sh(action, container, timeout=60):
    lab.run([str(FAULT_SH), action, container], timeout=timeout)


def docker_field(container, template):
    return lab.run(["docker", "container", "inspect", "-f", template, container]).strip()


def container_state(container):
    return quiet(docker_field, container, "{{.State.Status}}")


def container_ip(container):
    return docker_field(container, f'{{{{with index .NetworkSettings.Networks "{NETWORK}"}}}}{{{{.IPAddress}}}}{{{{end}}}}')


def ensure_running(container):
    state = container_state(container)
    if state == "paused":
        fault_sh("unpause", container)
    elif state != "running":
        fault_sh("start", container)


def check_ip(container, expected, m):
    actual = quiet(container_ip, container)
    if actual != expected:
        m["errors"].append(f"{container} came back with address {actual or 'none'}, expected {expected}; "
                           "repair the lab topology before further drills")


def kubectl_json(*args, timeout=8):
    return json.loads(lab.run(lab.KUBECTL + list(args) + ["-o", "json"], timeout=timeout))


def node_ready(name):
    raw = quiet(kubectl_json, "get", "node", name)
    return bool(raw) and any(c["type"] == "Ready" and c["status"] == "True" for c in raw["status"]["conditions"])


def api_up():
    return quiet(lab.run, lab.KUBECTL + ["get", "--raw", "/readyz"], timeout=4) is not None


def pods():
    return quiet(kubectl_json, "get", "pods") or {}


def site_pod(site):
    """Name of the single running, non-terminating pod of a site."""
    raw = quiet(kubectl_json, "get", "pods", "-l", f"app=cliproxy-{site}")
    if not raw:
        return None
    names = [p["metadata"]["name"] for p in raw["items"] if not p["metadata"].get("deletionTimestamp")
             and p["status"].get("phase") == "Running" and p["spec"].get("nodeName") == NODES[site][0]]
    return names[0] if len(names) == 1 else None


def coredns_nodes():
    raw = quiet(kubectl_json, "get", "pods", "-n", "kube-system", "-l", "k8s-app=kube-dns")
    return ", ".join(sorted(p["spec"].get("nodeName", "?") for p in raw["items"])) if raw else "unknown"


def eligible_standby(site, holder):
    sample = lab.agent(site)
    body = sample["body"]
    return (sample["status"] == 200 and body.get("role") == "standby" and body.get("holder") == holder and
            body.get("eligibility_reasons") == [])


def back_as_standby(site, holder):
    """Proxy started and ready for kube, agent an eligible standby behind holder."""
    return (lab.ready(site, "/startupz")[0] == 200 and lab.ready(site, "/ready-k8s")[0] == 200 and
            eligible_standby(site, holder))


def first_b_success(ev, m, maximum=30):
    row = lab.wait_for(lambda: ev.first_success(m["fault_ns"], "b"), maximum,
                       "first successful client request through B")
    m["recovery_s"] = (row["ended_ns"] - m["fault_ns"]) / 1e9
    return row


def observe(seconds):
    """Hold the window open so a takeback or late fault shows up in the evidence."""
    time.sleep(seconds)


def node_signal_proxy(container, sig):
    """Signal A's proxy from inside the node container, without the Kubernetes API."""
    lab.run(["docker", "exec", "-i", container, "/bin/sh", "-s", "--", sig],
            stdin=(lab.SCRIPTS / "proxy-signal.sh").read_text(), timeout=10)


def node_reboot(site, m, undo):
    """R1/R2: power-cycle one site's node container with fault.sh stop/start."""
    name, container, ip = NODES[site]
    before = rv.restart_counts(pods())
    fault_start(m)
    undo.append(lambda: ensure_running(container))
    fault_sh("stop", container)
    return name, container, ip, before


def node_return(site, holder, m, name, container, ip, before):
    start = boottime_ns()
    fault_sh("start", container)
    check_ip(container, ip, m)
    lab.wait_for(lambda: node_ready(name), 180, f"node {name} Ready")
    m["extra"][f"{site.upper()} node Ready after start (s)"] = f"{since(start):.1f}"
    lab.wait_for(lambda: quiet(back_as_standby, site, holder), 240, f"{site.upper()} back as an eligible standby")
    m["extra"][f"{site.upper()} back as eligible standby after start (s)"] = f"{since(start):.1f}"
    after = rv.restart_counts(pods())
    m["extra"]["Container restarts during the case"] = ", ".join(
        f"{k} +{after[k] - before.get(k, 0)}" for k in sorted(after) if after[k] != before.get(k, 0)) or "none"
    if loops := rv.crash_looping(pods()):
        m["case_problems"].append(f"Crash loop after the node returned: {', '.join(loops)}")


def r1(ev, m, undo, post):
    state = node_reboot("a", m, undo)
    first_b_success(ev, m)
    time.sleep(max(0, OPTIONS["node_down_s"] - since(m["fault_ns"])))
    node_return("a", "b", m, *state)
    observe(OPTIONS["observe_s"])


def r2(ev, m, undo, post):
    m["extra"]["CoreDNS node(s)"] = coredns_nodes()
    state = node_reboot("b", m, undo)
    time.sleep(OPTIONS["node_down_s"])
    node_return("b", "a", m, *state)
    observe(OPTIONS["observe_s"])


def r3(ev, m, undo, post):
    if docker_field(SERVER, '{{index .Config.Labels "k3d.role"}}') != "server":
        raise RuntimeError(f"{SERVER} is not the k3d server container")
    _, container, _ = NODES["a"]
    # Probe the in-node signal path with a harmless CONT before the API goes away.
    node_signal_proxy(container, "CONT")
    pod = lab.proxy_pod()
    fault_start(m)
    undo.append(lambda: ensure_running(SERVER))
    fault_sh("stop", SERVER)
    lab.wait_for(lambda: not api_up(), 15, "the Kubernetes API to go down")
    m["extra"]["API down after server stop (s)"] = f"{since(m['fault_ns']):.1f}"
    crash = boottime_ns()
    node_signal_proxy(container, "KILL")
    post.append(lambda: lab.recreate_crashed_pod(pod))
    sample = lab.wait_for(lambda: rv.first_sample(list(ev.readyz), "b", crash, rv.serving), 20,
                          "B serving on /readyz without the API")
    m["recovery_s"] = (sample["end_ns"] - crash) / 1e9
    m["extra"]["Recovery is measured from"] = "the A proxy kill to B serving on /readyz (the fake provider runs on the stopped server)"
    restarted = lab.wait_for(lambda: rv.proxy_restart(list(ev.readyz), "a", crash)[1], 60,
                             "kubelet to restart A's proxy without the API")
    m["extra"]["A proxy restarted by kubelet without the API (s)"] = f"{(restarted - crash) / 1e9:.1f}"
    if api_up():
        m["case_problems"].append("The API came back before A's local restart was observed")
    time.sleep(max(0, 20 - since(m["fault_ns"])))
    start = boottime_ns()
    fault_sh("start", SERVER)
    check_ip(SERVER, SERVER_IP, m)
    lab.wait_for(api_up, 120, "the Kubernetes API after server start")
    m["extra"]["API back after server start (s)"] = f"{since(start):.1f}"
    lab.wait_for(lambda: quiet(lab.provider), 120, "the fake provider after server start")
    row = lab.wait_for(lambda: ev.first_success(start, "b"), 120, "first client success through B after server start")
    m["extra"]["First client success after server start (s)"] = f"{(row['ended_ns'] - start) / 1e9:.1f}"
    lab.wait_for(lambda: quiet(back_as_standby, "a", "b"), 120, "A back as an eligible standby")
    observe(OPTIONS["observe_s"])


def lab_running():
    names = [NODES["a"][1], NODES["b"][1], SERVER] + [f"cliproxy-lab-etcd-{m}" for m in MEMBERS]
    return all(container_state(n) == "running" for n in names)


def ensure_lab_running():
    if not lab_running():
        lab.run([str(LAB_SH), "start"], timeout=600)


def start_nodes_only():
    """k3d cluster start without etcd, under the same lock and environment as lab.sh."""
    script = ('source "$1"; exec 9>"$TMPDIR/phase1a.lock"; flock -n 9 || { echo "Phase 1a is running" >&2; exit 1; }; '
              'k3d cluster start "$cluster" --wait --timeout 180s; k3d kubeconfig get "$cluster" > "$KUBECONFIG"; '
              'kubectl wait --for=condition=Ready nodes --all --timeout=180s >/dev/null')
    lab.run(["bash", "-euo", "pipefail", "-c", script, "start-nodes", str(LAB_COMMON)], timeout=420)


def power_cycle_settle(ev, m, start):
    for _, container, ip in NODES.values():
        check_ip(container, ip, m)
    check_ip(SERVER, SERVER_IP, m)
    row = lab.wait_for(lambda: ev.first_success(start), 300, "first successful client request after start")
    m["recovery_s"] = (row["ended_ns"] - start) / 1e9
    m["extra"]["First success served by"] = row["backend"]
    lab.wait_for(lambda: all(lab.ready(s, "/startupz")[0] == 200 for s in lab.SITES), 180, "both proxies started")
    observe(OPTIONS["observe_s"])
    if loops := rv.crash_looping(pods()):
        m["case_problems"].append(f"Crash loop after the power cycle: {', '.join(loops)}")
    restarts = {k: v for k, v in rv.restart_counts(pods()).items() if v}
    m["extra"]["Container restart counts after start"] = ", ".join(f"{k} {v}" for k, v in sorted(restarts.items())) or "none"


def r4a(ev, m, undo, post):
    fault_start(m)
    undo.append(ensure_lab_running)
    lab.run([str(LAB_SH), "stop"], timeout=300)
    m["extra"]["lab.sh stop (s)"] = f"{since(m['fault_ns']):.1f}"
    time.sleep(OPTIONS["power_off_s"])
    start = boottime_ns()
    lab.run([str(LAB_SH), "start"], timeout=600)
    m["extra"]["lab.sh start, etcd then nodes (s)"] = f"{since(start):.1f}"
    power_cycle_settle(ev, m, start)


def r4b(ev, m, undo, post):
    fault_start(m)
    undo.append(ensure_lab_running)
    lab.run([str(LAB_SH), "stop"], timeout=300)
    m["extra"]["lab.sh stop (s)"] = f"{since(m['fault_ns']):.1f}"
    time.sleep(OPTIONS["power_off_s"])
    nodes = boottime_ns()
    start_nodes_only()
    m["extra"]["Nodes Ready with etcd stopped (s)"] = f"{since(nodes):.1f}"
    time.sleep(OPTIONS["etcd_down_s"])
    etcd = boottime_ns()
    if served := rv.served_between(list(ev.readyz), nodes, etcd):
        m["case_problems"].append(f"Site(s) {', '.join(served)} reported serving on /readyz while etcd was stopped")
    for member in MEMBERS:
        fault_sh("start", f"cliproxy-lab-etcd-{member}")
        fault_sh("unpause", f"cliproxy-lab-etcd-{member}")
    lab.wait_for(lambda: quiet(lab.etcd_leader), 120, "an etcd leader agreed by all members")
    m["extra"]["etcd leader after member start (s)"] = f"{since(etcd):.1f}"
    m["extra"]["Recovery is measured from"] = "the etcd member start"
    power_cycle_settle(ev, m, etcd)


def r5(ev, m, undo, post):
    fault_start(m)
    for site in ("a", "b"):
        start = boottime_ns()
        lab.run(lab.KUBECTL + ["rollout", "restart", f"deployment/cliproxy-{site}"])
        lab.run(lab.KUBECTL + ["rollout", "status", f"deployment/cliproxy-{site}", "--timeout=240s"], timeout=250)
        lab.wait_for(lambda: quiet(back_as_standby, site, OTHER[site]), 120,
                     f"{site.upper()} back as an eligible standby after its rollout")
        m["extra"][f"{site.upper()} rollout until eligible standby (s)"] = f"{since(start):.1f}"
    observe(OPTIONS["observe_s"])


def r6(ev, m, undo, post):
    pod = lab.proxy_pod()
    base = fix1.pod_state(pod)["proxy"]["restarts"]
    fault_start(m)
    post.append(lambda: lab.recreate_crashed_pod(pod))
    crashes, end = [], time.monotonic() + 60
    while len(crashes) < 5 and time.monotonic() < end:
        if crashes:
            # Wait for kubelet's restart (after its backoff) before the next kill.
            ready = lambda: ((quiet(fix1.pod_state, pod) or {}).get("proxy", {}).get("restarts", -1) >= base + len(crashes)
                             and lab.ready("a", "/startupz")[0] == 200)  # noqa: E731
            if quiet(lab.wait_for, ready, max(0.1, end - time.monotonic()), "A proxy restart") is None:
                break
        lab.signal_proxy("KILL", pod)
        crashes.append(boottime_ns())
        if len(crashes) == 1:
            first_b_success(ev, m)
    m["extra"]["Crashes within 60 s"] = f"{len(crashes)} at +" + ", +".join(
        f"{(c - crashes[0]) / 1e9:.1f}" for c in crashes) + " s"
    if len(crashes) < 5:
        m["extra"]["Crash count note"] = "kubelet restart backoff allowed fewer than 5 crashes within 60 s"
    lab.wait_for(lambda: quiet(back_as_standby, "a", "b"), 360, "A rejoining as an eligible standby after backoff")
    m["extra"]["A eligible standby after the last crash (s)"] = f"{since(crashes[-1]):.1f}"
    observe(OPTIONS["observe_s"])


def r7(ev, m, undo, post):
    pod = site_pod("b")
    if not pod:
        raise RuntimeError("No single running site B pod")
    before = fix1.pod_state(pod)
    entry = lab.authority()["entry"]
    m["extra"]["B agent restarts before the kill"] = str(before["agent"]["restarts"])
    fault_start(m)
    fix1.signal_agent(pod, "KILL")
    # Kubelet delays each restart of a container that keeps failing: 10 s, doubling up to 300 s,
    # and the delay resets only after 10 minutes of running. Repeated runs reach that cap.
    lab.wait_for(lambda: (quiet(lambda: fix1.pod_state(pod)["agent"]["restarts"]) or 0) > before["agent"]["restarts"],
                 330, "B agent container restart")
    m["extra"]["B agent restarted after (s)"] = f"{since(m['fault_ns']):.1f}"
    lab.wait_for(lambda: quiet(back_as_standby, "b", "a"), 90, "B back as an eligible standby")
    m["extra"]["B eligible standby after (s)"] = f"{since(m['fault_ns']):.1f}"
    after = fix1.pod_state(pod)
    m["extra"]["B proxy container restarts"] = str(after["proxy"]["restarts"] - before["proxy"]["restarts"])
    current = lab.authority()["entry"]
    if not current or (current["holder"], current["incarnation"]) != (entry["holder"], entry["incarnation"]):
        m["case_problems"].append("A's authority entry changed while only B's agent was killed")
    observe(OPTIONS["observe_s"])


CASE_BODIES = {"R1": r1, "R2": r2, "R3": r3, "R4a": r4a, "R4b": r4b, "R5": r5, "R6": r6, "R7": r7}


def run_case(case_id, folder):
    """Restore A, collect evidence around one case, undo faults, check invariants, restore A."""
    folder.mkdir()
    m = {"case": case_id, "folder": str(folder), "errors": [], "case_problems": [], "cleanup_errors": [],
         "extra": {}, "clean": False}
    undo, post = [], []
    bundle = state = None
    topology = ["Final state not captured"]
    prepared = interrupted = False
    try:
        lab.restore_a()
        prepared = True
        with labwatch.Evidence(folder) as ev:
            try:
                lab.wait_for(lambda: ev.first_success(0, "a"), 20, "fixture traffic through A")
                lab.wait_for(lambda: ev.status and lab.status_writer(ev.status[-1]["a"]) and
                             ev.status[-1]["b"]["status"] == 200 and not lab.status_writer(ev.status[-1]["b"]),
                             10, "A writer and B non-writer status")
                m["initial_holder"] = (ev.initial["entry"] or {}).get("holder")
                if m["initial_holder"] != "a":
                    raise RuntimeError("Authority was not on A before the case")
                CASE_BODIES[case_id](ev, m, undo, post)
            except KeyboardInterrupt:
                m["errors"].append("Interrupted")
                interrupted = True
            except Exception as error:
                m["errors"].append(str(error) or type(error).__name__)
            finally:
                while undo:
                    try:
                        undo.pop()()
                    except (Exception, KeyboardInterrupt) as error:
                        m["cleanup_errors"].append(f"Fault removal failed: {error or type(error).__name__}")
                state, topology = labwatch.settled_topology(60 if not m["errors"] else 15)
                m["final_holder"] = ((state or {}).get("entry") or {}).get("holder")
                bundle = ev.close()
                traffic = list(ev.traffic)
                m["requests"] = len(traffic)
                m["failed"] = len(invariants.failed_requests(traffic))
                ev.save(result=m)
    except KeyboardInterrupt:
        m["errors"].append("Interrupted")
        interrupted = True
    except Exception as error:
        m["errors"].append(str(error) or type(error).__name__)
    finally:
        for step in post + ([lab.restore_a] if prepared else []):
            try:
                step()
            except (Exception, KeyboardInterrupt) as error:
                m["cleanup_errors"].append(f"{error or type(error).__name__}")
        m["clean"] = prepared and not m["cleanup_errors"]
        if m["clean"]:
            _, problems = labwatch.settled_topology(30)
            m["cleanup_errors"] += [f"after restore: {p}" for p in problems]
            m["clean"] = not problems
        if bundle:
            bundle["final"] = state
            m["checks"] = invariants.evaluate(bundle, expected_takeovers=rv.CASES[case_id]["takeovers"])
            m["checks"]["topology"] = topology
            m["checks"]["notes"] += bundle["collector_errors"][:5]
    for error in m["errors"] + m["cleanup_errors"]:
        print(f"{case_id}: {error}", file=sys.stderr)
    return m, interrupted


def main():
    parser = argparse.ArgumentParser(description=__doc__.split("\n\n")[0])
    parser.add_argument("cases", nargs="*", metavar="CASE", help=f"one or more of {', '.join(rv.ORDER)} (default: all)")
    parser.add_argument("--node-down-s", type=int, default=OPTIONS["node_down_s"], help="R1/R2 node power-off time")
    parser.add_argument("--power-off-s", type=int, default=OPTIONS["power_off_s"], help="R4 lab power-off time")
    parser.add_argument("--etcd-down-s", type=int, default=OPTIONS["etcd_down_s"], help="R4b nodes-up, etcd-down hold")
    parser.add_argument("--observe-s", type=int, default=OPTIONS["observe_s"], help="hold after recovery per case")
    parser.add_argument("--runs", type=int, default=1, help="run each case this many times in a row")
    args = parser.parse_args()
    cases = args.cases or list(rv.ORDER)
    if any(c not in rv.CASES for c in cases):
        parser.error(f"cases must be among {', '.join(rv.ORDER)}")
    if min(args.node_down_s, args.power_off_s, args.etcd_down_s, args.observe_s) < 0:
        parser.error("durations must not be negative")
    if args.runs < 1:
        parser.error("runs must be positive")
    OPTIONS.update(node_down_s=args.node_down_s, power_off_s=args.power_off_s, etcd_down_s=args.etcd_down_s,
                   observe_s=args.observe_s)
    lab.ADMIN = (Path(os.environ["LAB_FIXTURES"]) / "admin-token").read_text().strip()
    if len(lab.ADMIN) != 52 or not lab.ADMIN.startswith("lab-") or any(c not in "0123456789abcdef" for c in lab.ADMIN[4:]):
        parser.error("expected a generated lab admin token")
    signal.signal(signal.SIGTERM, signal.default_int_handler)
    root = lab.LAB / "results" / f"restart-{time.strftime('%Y%m%dT%H%M%SZ', time.gmtime())}-{os.getpid()}"
    root.mkdir(parents=True)
    report = root.with_suffix(".md")
    results, stop = [], None
    try:
        for case_id, run in ((c, n) for c in cases for n in range(1, args.runs + 1)):
            label = {"run": run} if args.runs > 1 else {}
            if stop:
                results.append({"case": case_id, "not_run": stop, **label})
                continue
            result, interrupted = run_case(case_id, root / (f"{case_id}-{run}" if label else case_id))
            result.update(label)
            results.append(result)
            report.write_text(rv.report(results))
            (root / "results.json").write_text(json.dumps(results, indent=1, default=str) + "\n")
            if interrupted:
                stop = "the drill was interrupted"
            elif not result["clean"]:
                stop = f"{case_id} left the lab unclean"
            elif (result.get("checks") or {}).get("violations"):
                stop = f"{case_id} recorded an invariant violation"
        report.write_text(rv.report(results))
        return int(any(rv.case_verdict(r["case"], r)[0] != rv.PASS for r in results))
    finally:
        print(f"Results {report}", flush=True)


if __name__ == "__main__":
    sys.exit(main())
