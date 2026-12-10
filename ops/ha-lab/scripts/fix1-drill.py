"""Fix-round availability and socket drills for the cliproxy-lab namespace."""
import argparse
from concurrent.futures import ThreadPoolExecutor
from contextlib import ExitStack
from datetime import datetime
from http.client import HTTPConnection, HTTPException
import json
import os
from pathlib import Path
import re
import select
import signal
import subprocess
import sys
import time
from urllib.parse import quote

import drill as lab
from fix1_websocket import UpgradeError, WebSocket
from traffic import (FORWARDER, STREAM_KINDS, boottime_ns, http, load_request, stream_outcomes,
                     stream_request, timestamp)

DRILLS = {"pod-delete": 5, "websocket-idle": 5, "websocket-active": 1,
          "agent-loss": 5, "cpu-stall": 10, "relay-fence": 5}
KEY = os.environ["LAB_CLIENT_KEY"]
AGENT = "/usr/local/bin/cliproxy-ha-agent"
AUTH_DIR = "/var/lib/cliproxy/auth"
# Proxy log lines that may indicate a credential-state change or a gateway 403/502.
# Dropped "egress refused" results are counted separately: they are expected.
CREDENTIAL_LOG = re.compile(r"cooldown|cooling|auth_unavailable|disabled|quota|suspend|retry.after|"
                            r"\b403\b|\b502\b", re.IGNORECASE)
# The proxy's own deadline timer logs its fence just after valid_until; Admit
# already refuses at the deadline, so allow the timer and logging latency.
FENCE_LOG_SLACK_NS = 20_000_000
HANDBACK = False
# Drills that also run chat SSE and Responses SSE probes and check how each stream ended.
STREAM_PROBES = ("agent-loss",)


def source(snapshot, site):
    return snapshot["by_source_ip"].get(lab.SITES[site], {})


def unix_ns(iso):
    whole, fraction = iso.replace("Z", "+00:00").split(".") if "." in iso else (iso, "")
    if not fraction:
        return int(datetime.fromisoformat(whole.replace("Z", "+00:00")).timestamp()) * 10**9
    digits, zone = fraction.split("+")
    return int(datetime.fromisoformat(whole + "+" + zone).timestamp()) * 10**9 + int(digits.ljust(9, "0"))


def logs(pod, container, result):
    lines = lab.run(lab.KUBECTL + ["logs", pod, "-c", container, "--timestamps",
                                  "--since-time=" + result["fault_time"]])
    start_unix = result["fault_ns"] + result["boottime_offset_ns"]
    return [line for line in lines.splitlines() if unix_ns(line.split()[0]) >= start_unix]


def structured_agent(lines):
    return [lab.decoded(line.partition(" ")[2]) for line in lines]


def pod_state(pod):
    raw = json.loads(lab.run(lab.KUBECTL + ["get", "pod", pod, "-o", "json"]))
    return {c["name"]: {"id": c.get("containerID"), "restarts": c["restartCount"]}
            for c in raw["status"]["containerStatuses"]}


def signal_agent(pod, sig):
    script = f'''
set -eu
pid=
for p in /proc/[0-9]*; do
    if [ "$(readlink "$p/exe" 2>/dev/null || true)" = "{AGENT}" ]; then
        [ -z "$pid" ] || exit 1
        pid=${{p##*/}}
    fi
done
test -n "$pid"
kill -"$1" "$pid"
'''
    lab.run(lab.KUBECTL + ["exec", "-i", pod, "-c", "proxy", "--", "sh", "-s", "--", sig],
            stdin=script)


def forwarder_state():
    status, payload = http(FORWARDER + "/forwarder/status", timeout=0.3)
    if status != 200:
        return {}
    return next((entry for entry in lab.decoded(payload).get("backends", []) if entry["name"] == "a"), {})


def keep_last_a(sampler, result, after):
    deadline = result["old_deadline_ns"]
    first_b = result.get("first_success_ns", deadline)
    cutoff = min(deadline, first_b)
    last_a = source(after, "a").get("last", {}).get("at_unix_ns", 0)
    result["a_deadline_bound_unix_ns"] = cutoff + result["boottime_offset_ns"]
    if not last_a or last_a > result["a_deadline_bound_unix_ns"]:
        result["errors"].append("Provider A arrival exceeded the old deadline or B recovery bound")
    for pair in sampler.status:
        writers = sum(lab.status_writer(s) and (lab.observed_deadline(s) or 0) > s["end_ns"] for s in pair.values())
        if writers > 1:
            result["errors"].append("One status sampling round observed two valid writers")
            break


def monitor_proxy(stop, observations):
    while not stop.is_set():
        start = boottime_ns()
        code, body = http(f"http://{lab.SITES['a']}:8317/readyz", timeout=0.15, include_errors=True)
        observations.append({"start_ns": start, "end_ns": boottime_ns(), "status": code, "body": lab.decoded(body)})
        stop.wait(0.025)


def monitor_provider(stop, observations):
    while not stop.is_set():
        start = boottime_ns()
        try:
            counter = source(lab.provider(), "a")
            observations.append({"start_ns": start, "end_ns": boottime_ns(),
                                 "last_a_unix_ns": counter.get("last", {}).get("at_unix_ns")})
        except RuntimeError:
            pass
        stop.wait(0.075)


def monitor_streams(stop, kind, rows):
    """Chat SSE or Responses SSE through the forwarder; each row records how the stream ended."""
    while not stop.is_set():
        rows.append(stream_request(kind, KEY))
        stop.wait(0.05)


def stream_summary(result, streams):
    result["stream_outcomes"] = {kind: stream_outcomes(rows) for kind, rows in streams.items()}
    silent = sum(o["silent"] for o in result["stream_outcomes"].values())
    if silent:
        result["errors"].append(f"{silent} stream(s) ended silently, without completion or error")


def direct_request():
    """One chat request straight to A's proxy, keeping the status and the HA headers."""
    body = json.dumps({"model": "lab-small", "messages": [{"role": "user", "content": "fixture"}], "max_tokens": 1})
    row = {"start_ns": boottime_ns()}
    connection = HTTPConnection(lab.SITES["a"], 8317, timeout=5)
    try:
        connection.request("POST", "/v1/chat/completions", body, {
            "Authorization": f"Bearer {KEY}", "Content-Type": "application/json", "X-Fake-Delay-Ms": "0"})
        response = connection.getresponse()
        payload = response.read(4096)
        row.update(status=response.status, not_admitted=response.getheader("X-CLIProxy-Not-Admitted"),
                   retry_after=response.getheader("Retry-After"))
        if response.status != 200:
            row["body"] = payload[:300].decode(errors="replace")
    except (OSError, HTTPException) as exc:
        row.update(status=0, error=str(exc) or type(exc).__name__)
    finally:
        connection.close()
    row["end_ns"] = boottime_ns()
    return row


def monitor_direct(stop, observations):
    while not stop.is_set():
        observations.append(direct_request())
        stop.wait(0.1)


def auth_dir(pod):
    return lab.run(lab.KUBECTL + ["exec", pod, "-c", "proxy", "--", "ls", "-la", "--time-style=full-iso", AUTH_DIR])


def credential_files(listing):
    """Regular-file rows of an auth-dir listing; the proxy's logs/ directory is not credential state."""
    return [row for row in listing.splitlines() if row.startswith("-")]


def gateway_series(status, fault_ns):
    """A's gateway counters whenever they changed, relative to the fault."""
    out, previous = [], None
    for pair in status:
        sample = pair.get("a", {})
        counters = sample.get("body", {}).get("gateway_counters")
        if counters is not None and counters != previous:
            out.append({"t_s": round((sample["start_ns"] - fault_ns) / 1e9, 3),
                        "role": sample["body"].get("role"), "counters": counters})
            previous = counters
    return out


def m4_summary(result, sampler, direct):
    """Agent-loss M4 evidence gathered before the handback."""
    fault_ns, deadline = result["fault_ns"], result.get("old_deadline_ns", 0)
    m4 = result.setdefault("m4", {})
    m4["gateway"] = gateway_series(sampler.status, fault_ns)
    after_deadline = [row for row in m4["gateway"] if row["t_s"] * 1e9 + fault_ns > deadline]
    m4["gateway_after_deadline"] = after_deadline
    rows = [row for row in direct if row["start_ns"] >= fault_ns]
    shapes = {}
    for row in rows:
        shape = f"{row['status']} not_admitted={row.get('not_admitted')} retry_after={row.get('retry_after')}"
        shapes[shape] = shapes.get(shape, 0) + 1
    m4["direct_a_after_fault"] = shapes
    m4["direct_a_other_errors"] = [row for row in rows if row["status"] not in (200, 503) or
                                   (row["status"] == 503 and row.get("not_admitted") != "1")][:20]
    m4["direct_a_200_after_deadline"] = sum(row["status"] == 200 and row["start_ns"] > deadline for row in rows)
    failed = [row for row in sampler.traffic if row["ended_ns"] >= fault_ns and (row["status"] != 200 or not row["backend"])]
    m4["forwarder_failed_after_fault"] = len(failed)
    m4["forwarder_failed_statuses"] = sorted({row["status"] for row in failed})
    if m4["direct_a_other_errors"]:
        result["errors"].append("A answered a refused request with something other than the not-admitted 503")


def handback_check(pod, result):
    """M4 item 6: hand authority back to the same A pod; its first request must succeed."""
    m4 = result.setdefault("m4", {})
    m4["auth_dir_outage"] = auth_dir(pod)
    lab.restore_a()
    m4["handback_first_request"] = first = direct_request()
    m4["status_after_handback"] = lab.agent("a")["body"].get("gateway_counters")
    m4["containers_after_handback"] = state = pod_state(pod)
    m4["auth_dir_after_handback"] = auth_dir(pod)
    lines = logs(pod, "proxy", result)
    m4["proxy_log_lines"] = len(lines)
    m4["proxy_log_credential_matches"] = [line for line in lines if CREDENTIAL_LOG.search(line)][:50]
    m4["proxy_log_egress_refused"] = sum("egress refused" in line for line in lines)
    if first["status"] != 200:
        result["errors"].append(f"First direct request to A after handback failed (HTTP {first['status']})")
    if state["proxy"] != result["containers_before"]["proxy"]:
        result["errors"].append("Proxy container restarted before the handback")
    if credential_files(m4["auth_dir_before"]) != credential_files(m4["auth_dir_after_handback"]):
        result["errors"].append("Credential files changed during the agent-loss trial")


def complete_socket(socket):
    while True:
        event, payload = socket.receive()
        if event in ("response.completed", "error", "plain_close", "close_frame"):
            return event, payload


def wait_socket_delta(socket, site):
    while True:
        event, _ = socket.receive()
        if event == "response.output_text.delta":
            snapshot = lab.provider()
            inflight = {role: source(snapshot, role).get("in_flight", 0) for role in lab.SITES}
            if not inflight[site]:
                raise RuntimeError(f"No in-flight provider requests from {site.upper()} during the WebSocket turn")
            return inflight
        if event in ("response.completed", "error", "plain_close", "close_frame"):
            raise RuntimeError(f"WebSocket turn ended before its first delta: {event}")


def socket_handover(active, result):
    with WebSocket("127.0.0.1", 28317, "/v1/responses", KEY) as socket:
        if active:
            socket.turn(128)
            result["turn_inflight_at_a"] = wait_socket_delta(socket, "a")
        fault_start(result)
        result["attempt_id"] = lab.handover("a", "b")
        result["fault_ack_ns"] = boottime_ns()
        event, _ = complete_socket(socket)
        result["socket_end"] = event
        result["socket_end_ns"] = boottime_ns()
        if active:
            result["a_inflight_after_close"] = source(lab.provider(), "a").get("in_flight", 0)
        if event != "plain_close":
            result["errors"].append(f"Expected a plain WebSocket close, got {event}")
        # A write on a locally open TCP socket can appear to succeed after FIN.
        # The provider snapshot determines whether it reached the old writer.
        try:
            socket.turn(1)
        except OSError:
            pass
    result["reconnect_statuses"] = []

    def reconnect():
        try:
            new_socket = WebSocket("127.0.0.1", 28317, "/v1/responses", KEY)
        except UpgradeError as err:
            result["reconnect_statuses"].append(err.status)
            if err.status in (502, 503):
                # This client sent only upgrade headers. Connect a fresh
                # socket without replaying an application turn.
                return None
            raise
        result["reconnect_statuses"].append(101)
        return new_socket

    with lab.wait_for(reconnect, 12, "a clean WebSocket reconnect") as socket:
        socket.turn(24)
        result["turn_inflight_at_b"] = wait_socket_delta(socket, "b")
        event, payload = complete_socket(socket)
        result["reconnected_to_b"] = (event == "response.completed" and
                                      payload.get("response", {}).get("status") == "completed")
        if not result["reconnected_to_b"]:
            result["errors"].append(f"WebSocket reconnect lacked a completed B turn ({event})")


def relay_retire(result):
    with WebSocket(lab.SITES["a"], 8317, "/v1/ws", KEY) as socket:
        fault_start(result)
        code, _ = http(f"http://{lab.SITES['a']}:8318/v1/retire", key=lab.ADMIN, data={}, timeout=8)
        result.update(fault_ack_ns=boottime_ns(), retire_http=code)
        event, _ = socket.receive()
        result.update(socket_end=event, socket_end_ns=boottime_ns())
        if code != 204 or event != "plain_close":
            result["errors"].append(f"Retire HTTP {code}, relay ended with {event}")


def stall_events(start, end):
    log = os.environ.get("CLIPROXY_LAB_FORWARDER_LOG")
    if not log:
        return []
    path = Path(log).resolve()
    if not path.is_relative_to(lab.LAB / "results"):
        raise RuntimeError("Expected an optional forwarder log under lab results")
    with path.open() as file:
        return [event for line in file if (event := lab.decoded(line)).get("backend") == "a" and
                event.get("msg") == "unconfirmed_readiness" and start <= unix_ns(event["time"]) <= end]


def cpu_stall(pod, result):
    conn = HTTPConnection("127.0.0.1", 28317, timeout=8)
    response = None
    try:
        conn.request("POST", "/v1/responses",
                     json.dumps({"model": "lab-small", "input": "fixture", "stream": True,
                                 "max_output_tokens": 48}),
                     {"Authorization": f"Bearer {KEY}", "Content-Type": "application/json",
                      "X-Fake-Delay-Ms": "50"})
        response = conn.getresponse()
        if response.status != 200:
            raise RuntimeError(f"Opening SSE returned HTTP {response.status}")

        def next_event():
            for line in iter(response.readline, b""):
                if line.startswith(b"data: {"):
                    return json.loads(line[6:])
            return {}

        while event := next_event():
            if event.get("type") == "response.output_text.delta":
                if not source(lab.provider(), "a").get("in_flight"):
                    raise RuntimeError("No in-flight provider requests from A during the SSE stream")
                break
        else:
            raise RuntimeError("SSE stream ended before its first delta")

        command = lab.KUBECTL + ["exec", "-i", pod, "-c", "agent", "--", "sh", "-c",
                                 (lab.SCRIPTS / "proxy-signal.sh").read_text(), "sh", "STALL"]
        with subprocess.Popen(command, stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True) as process:
            if not select.select([process.stdout], [], [], 5)[0] or process.stdout.readline().strip() != "ready":
                process.kill()
                raise RuntimeError("Proxy signal helper did not arm")
            previous = forwarder_state()
            if previous.get("state") != "serving":
                raise RuntimeError("A was not serving before CPU stall")
            probe = lab.wait_for(lambda: (state if (state := forwarder_state()).get("last_probe")
                                          != previous["last_probe"] and state.get("state") == "serving" else None),
                                 2, "the next forwarder probe")
            # The next normal probe starts 250 ms after this one, so the
            # 300 ms stop spans that probe and its 200 ms timeout.
            time.sleep(max(0, (unix_ns(probe["last_probe"]) + 195_000_000 - time.time_ns()) / 1e9))
            fault_start(result)
            process.stdin.write("stall\n")
            process.stdin.flush()
            checks = []
            end = time.monotonic() + 1
            while time.monotonic() < end:
                checks.append(forwarder_state())
                if process.poll() is not None and any(s.get("state") == "suspect" for s in checks):
                    break
                time.sleep(0.015)
            output, _ = process.communicate(timeout=4)
            result.update(fault_ack_ns=boottime_ns(), forwarder_samples=checks,
                          signal_times_unix_ns=[int(line) for line in output.splitlines() if line.isdigit()])
            if process.returncode or len(result["signal_times_unix_ns"]) != 2:
                raise RuntimeError("Failed to apply and release SIGSTOP")
            final = lab.wait_for(forwarder_state, 12, "the forwarder status endpoint after SIGCONT")
            start, end = result["signal_times_unix_ns"]
            result["forwarder_unconfirmed_events"] = stall_events(start, end)
            if not any(s.get("state") == "suspect" for s in checks) and not result["forwarder_unconfirmed_events"]:
                result["errors"].append("No failed forwarder probe observed during SIGSTOP")
            if final["mark_down_count"] != previous["mark_down_count"]:
                result["errors"].append("Forwarder marked A down during the CPU stall")

        result["sse_completed"] = False
        while event := next_event():
            if event.get("type") == "response.completed":
                result["sse_completed"] = event["response"]["status"] == "completed"
                break
        if not result["sse_completed"]:
            result["errors"].append("Original A stream did not complete after SIGCONT")
        if final.get("incarnation") != result["initial"]["entry"]["incarnation"]:
            result["errors"].append("CPU stall changed the serving incarnation")
    finally:
        if response:
            response.close()
        conn.close()


def fault_start(result):
    result["boottime_offset_ns"] = time.time_ns() - boottime_ns()
    result["fault_ns"] = boottime_ns()
    result["fault_time"] = timestamp(result["fault_ns"] + result["boottime_offset_ns"])


def first_success(sampler, result):
    target = "a" if result["fault"] == "cpu-stall" else "b"

    def recovered():
        for row in sampler.traffic:
            if row["ended_ns"] >= result["fault_ns"] and row["status"] == 200 and row["backend"] == target:
                return row
        if result["fault"] == "agent-loss":
            probe = lab.ready("a")[1]
            inc = result["initial"]["entry"]["incarnation"]
            if probe.get("state") == "serving" and probe.get("incarnation", 0) > inc:
                result["replacement_a_incarnation"] = probe["incarnation"]
                raise RuntimeError("Replacement A agent took over the silent authority before B")

    success = lab.wait_for(recovered, 22, f"a completed request through {target.upper()}")
    result.update(first_success_ns=success["ended_ns"], first_success=success["timestamp"],
                  gap_s=(success["ended_ns"] - result["fault_ns"]) / 1e9)
    if result["fault"] == "pod-delete" and result["gap_s"] > 3:
        result["errors"].append("Pod deletion recovery exceeded 3 s")


def verify_fence(result, sampler, before, after, history, readiness, provider_samples, old_entry):
    errors = result["errors"]
    if result["fault"] == "cpu-stall":
        if any(row["entry"] != result["initial"]["entry"] for row in history):
            errors.append("CPU stall changed etcd authority")
        if source(after, "a").get("requests", 0) <= source(before, "a").get("requests", 0):
            errors.append("Missing provider requests from A")
        if source(after, "b") != source(before, "b"):
            errors.append("Unexpected provider traffic from B during CPU stall")
        keep_last_a(sampler, result, before)
        return
    if result["fault"] == "agent-loss":
        for line in result.get("proxy_log", []):
            if match := re.search(r"valid_until_boottime_ns=([0-9]+)", line):
                deadline = int(match.group(1))
                if deadline:
                    result["old_deadline_ns"] = deadline
                    break
        fence = next((entry for entry in readiness if entry["start_ns"] >= result["fault_ns"] and
                      entry["body"].get("state") in ("fenced", "standby")), None)
        result["proxy_first_fenced"] = fence
        deadline_unix = result["old_deadline_ns"] + result["boottime_offset_ns"]
        if not fence or fence["end_ns"] > result["old_deadline_ns"]:
            line = next((s for s in result.get("proxy_log", []) if
                         "writer authority lost; fencing admitted requests" in s), "")
            slack = FENCE_LOG_SLACK_NS if 'reason="deadline passed"' in line else 0
            if not line or unix_ns(line.split()[0]) > deadline_unix + slack:
                errors.append("No A proxy fence observed by the previous valid_until")
        if replacement := result.get("replacement_a_incarnation"):
            inc = result["initial"]["entry"]["incarnation"]
            entries = [entry["entry"] for entry in history]
            # A heartbeat build overwrites the silent key. A lease build deletes it first.
            if (not entries or not entries[-1] or entries[-1]["holder"] != "a" or entries[-1]["incarnation"] != replacement or
                    lab.authority_build(entries) == "mixed" or
                    any(e and (e["holder"] != "a" or e["incarnation"] not in (inc, replacement)) for e in entries)):
                errors.append("Unexpected authority history during A agent replacement")
            acquired = next((unix_ns(line.split()[0]) for line in result.get("proxy_log", [])
                             if "writer authority acquired" in line), 0)
            result["replacement_a_writer_log_unix_ns"] = acquired
            observations = [row for row in provider_samples if result["old_deadline_ns"] < row["start_ns"] and
                            row["end_ns"] + result["boottime_offset_ns"] < acquired]
            result["provider_samples_between_grants"] = len(observations)
            if not observations:
                errors.append("No provider snapshots between old A deadline and replacement A writer")
            if any((row["last_a_unix_ns"] or 0) > deadline_unix for row in observations):
                errors.append("Provider saw A traffic between its old deadline and replacement grant")
            if any(lab.status_writer(row["b"]) for row in sampler.status):
                errors.append("B reported writer while authority history only shows A")
            return
        keep_last_a(sampler, result, after)
    events = []
    if result["fault"] in ("pod-delete", "relay-fence"):
        events = structured_agent(result.get("agent_log", []))
        # The preStop retire hands authority to the peer first and reports how that ended.
        received = next((event for event in events if event.get("msg") == "retire_received"), {})
        result["retire_handover"] = received.get("handover")
    lab.verify(result, before, after, history, sampler.status, sampler.traffic)
    if result["fault"] in ("pod-delete", "relay-fence"):
        retired_at = next((i for i, event in enumerate(events) if
                           event.get("msg") == "authority_transition" and event.get("reason") == "retire"), None)
        # A committed handover ends the original incarnation before the retire, so a
        # heartbeat build has nothing left to release. Otherwise heartbeat builds
        # release the original incarnation and lease builds revoke the original lease.
        handed_at = next((i for i, event in enumerate(events) if
                          event.get("msg") == "authority_transition" and event.get("reason") == "handover_committed" and
                          event.get("previous_incarnation") == old_entry["incarnation"]), None)
        released_at = next((i for i, event in enumerate(events) if
                            (event.get("msg") == "authority_released" and event.get("applied") is True and
                             event.get("incarnation") == old_entry["incarnation"]) or
                            (event.get("msg") == "authority_revoked" and old_entry["lease"] and
                             str(event.get("lease")) == str(old_entry["lease"]))), None)
        handed_over = (retired_at is not None and handed_at is not None and handed_at < retired_at and
                       result["retire_handover"] == "committed")
        released = retired_at is not None and released_at is not None and retired_at < released_at
        if not handed_over and not released:
            errors.append("Missing ordered retire and either a committed handover or an applied release of the "
                          "original authority from the old agent")
        else:
            result["retire_logged"] = True
            result["release_logged"] = released
            result["handover_logged"] = handed_over
            if any(event.get("role") == "writer" for event in events[retired_at + 1:]):
                errors.append("Old agent reacquired after retirement")
    if result["fault"].startswith("websocket-") and result.get("attempt_id"):
        attempt = lab.agent("a", f"/v1/handover/{quote(result['attempt_id'])}")["body"]
        result["handover_status"] = attempt
        freeze, committed = attempt.get("freeze_confirmed_at"), attempt.get("committed_at")
        counts = attempt.get("frozen_drain") or {}
        if any(counts.get(name) != 0 for name in ("admitted", "dispatched", "upgraded")) or not freeze or not committed or unix_ns(freeze) > unix_ns(committed):
            errors.append("No confirmed zero-upgrade drain before commit")
        upper_bound = result.get("socket_end_ns", 0) + result["boottime_offset_ns"]
        last_a = source(after, "a").get("last", {}).get("at_unix_ns", 0)
        if not freeze or not last_a or last_a > min(unix_ns(freeze), upper_bound):
            errors.append("Provider A traffic after the socket closed or the freeze was confirmed")


def trial(fault, folder):
    folder.mkdir()
    result = {"fault": fault, "errors": [], "clean": False}
    before = after = sampler = None
    history, readiness, provider_samples, direct = [], [], [], []
    streams = {kind: [] for kind in STREAM_KINDS} if fault in STREAM_PROBES else {}
    pod, follower, direct_job = None, None, None
    stream_jobs = []
    interrupted = False
    with ExitStack() as resources, ThreadPoolExecutor(max_workers=6 + len(streams)) as pool:
        try:
            lab.restore_a()
            pod = lab.proxy_pod()
            sampler = lab.Sampler(pool, folder)
            proxy_job = pool.submit(monitor_proxy, sampler.stop, readiness)
            provider_job = (pool.submit(monitor_provider, sampler.stop, provider_samples)
                            if fault == "agent-loss" else None)
            direct_job = (pool.submit(monitor_direct, sampler.stop, direct)
                          if fault == "agent-loss" and HANDBACK else None)
            stream_jobs = [pool.submit(monitor_streams, sampler.stop, kind, rows) for kind, rows in streams.items()]
            lab.wait_for(lambda: any(row["status"] == 200 and row["backend"] == "a" for row in sampler.traffic),
                         12, "fixture load on A")
            current = lab.authority()
            result["initial"] = current
            if not current["entry"] or current["entry"]["holder"] != "a":
                raise RuntimeError("A must own authority before injection")
            before = lab.provider()
            if fault == "pod-delete":
                log_file = resources.enter_context((folder / "old-a-agent.log").open("w+"))
                follower = subprocess.Popen(lab.KUBECTL + ["logs", pod, "-c", "agent", "--follow",
                                            "--timestamps", "--tail=1"], stdout=log_file, stderr=subprocess.DEVNULL)
                lab.wait_for(lambda: os.fstat(log_file.fileno()).st_size, 5, "old A agent log follower")
                fault_start(result)
                lab.run(lab.KUBECTL + ["delete", "pod", pod, "--wait=false"])
                result["fault_ack_ns"] = boottime_ns()
            elif fault.startswith("websocket-"):
                try:
                    socket_handover(fault == "websocket-active", result)
                except (RuntimeError, OSError) as exc:
                    if "fault_ns" not in result:
                        raise
                    result["errors"].append(str(exc))
            elif fault == "relay-fence":
                relay_retire(result)
            elif fault == "agent-loss":
                result["containers_before"] = pod_state(pod)
                if HANDBACK:
                    result["m4"] = {"auth_dir_before": auth_dir(pod)}
                sample = lab.agent("a")
                result["old_deadline_ns"] = lab.observed_deadline(sample)
                if not result["old_deadline_ns"]:
                    raise RuntimeError("Missing published deadline before agent loss")
                fault_start(result)
                signal_agent(pod, "KILL")
                result["fault_ack_ns"] = boottime_ns()
            else:
                sample = lab.agent("a")
                result["old_deadline_ns"] = lab.observed_deadline(sample)
                if not result["old_deadline_ns"]:
                    raise RuntimeError("Missing A deadline before CPU stall")
                cpu_stall(pod, result)
            if fault != "cpu-stall":
                first_success(sampler, result)
            if fault == "agent-loss":
                # B's first success can land between two status samples; keep sampling until B reports writer.
                lab.wait_for(lambda: any(lab.status_writer(p["b"]) for p in sampler.status[-3:]), 2,
                             "a B writer status sample after its first success")
            if fault == "pod-delete":
                lab.run(lab.KUBECTL + ["wait", "--for=delete", "pod", pod, "--timeout=45s"], timeout=48)
        except KeyboardInterrupt:
            result["errors"].append("Interrupted")
            interrupted = True
        except Exception as exc:
            result["errors"].append(str(exc) or type(exc).__name__)
        finally:
            def cleanup(action, description):
                try:
                    return action()
                except Exception as exc:
                    result["errors"].append(f"{description}: {exc or type(exc).__name__}")
                    return None

            if fault == "cpu-stall" and "fault_ns" in result:
                cleanup(lambda: lab.signal_proxy("CONT", pod), "Ensure proxy resumed")
            if sampler:
                cleanup(sampler.close, "Stop load and evidence collection")
                cleanup(proxy_job.result, "Proxy readiness sampler")
                if provider_job:
                    cleanup(provider_job.result, "Agent-loss provider sampler")
                if direct_job:
                    cleanup(direct_job.result, "Direct A prober")
                for job in stream_jobs:
                    cleanup(job.result, "Stream prober")
                if streams:
                    stream_summary(result, streams)
            if follower:
                if follower.poll() is None:
                    follower.terminate()
                cleanup(lambda: follower.wait(timeout=5), "Old agent log follower")
                log_file.seek(0)
                result["agent_log"] = log_file.read().splitlines()
            if "fault_ns" in result:
                if fault == "relay-fence":
                    result["agent_log"] = cleanup(lambda: logs(pod, "agent", result), "Retirement log") or []
                if fault == "agent-loss":
                    result["containers_after"] = cleanup(lambda: pod_state(pod), "Agent-loss container identities") or {}
                    before_containers, after_containers = result["containers_before"], result["containers_after"]
                    if before_containers["proxy"] != after_containers.get("proxy"):
                        result["errors"].append("Proxy container restarted during the agent-only fault")
                    if before_containers["agent"] == after_containers.get("agent"):
                        result["errors"].append("Agent container did not restart")
                    result["proxy_log"] = cleanup(lambda: logs(pod, "proxy", result), "Proxy fence log") or []
                after = cleanup(lab.provider, "Final provider snapshot")
                history = cleanup(lambda: lab.authority_history(result["initial"], lab.authority()), "Authority history") or []
                if before and after and history and sampler:
                    cleanup(lambda: verify_fence(result, sampler, before, after, history, readiness,
                                                 provider_samples, result["initial"]["entry"]), "Safety verifier")
                if fault == "agent-loss" and HANDBACK and sampler:
                    cleanup(lambda: m4_summary(result, sampler, direct), "M4 summary")
                    cleanup(lambda: handback_check(pod, result), "Planned handback to the same A pod")
            try:
                if "fault_ns" in result and fault in ("agent-loss", "relay-fence"):
                    # A gateway refusal can poison the original proxy's fixture
                    # credential. Preserve the measured fault and replace that
                    # pod while B serves, before handing authority back.
                    if fault == "agent-loss" and lab.serving("a"):
                        lab.handover("a", "b")
                    lab.wait_for(lambda: load_request()["backend"] == "b", 30, "B fixture traffic before A recycle")
                    lab.recreate_crashed_pod(pod)
                lab.restore_a()
                lab.wait_for(lambda: load_request()["backend"] == "a", 15, "restored A fixture traffic")
                result["clean"] = True
            except Exception as exc:
                result["errors"].append(f"Cleanup failed: {exc}")
    (folder / "evidence.json").write_text(json.dumps({
        "result": result, "provider_before": before, "provider_after": after,
        "authority_history": history, "proxy_a": readiness, "provider_samples": provider_samples,
        "agent_status": sampler.status if sampler else [], "traffic": sampler.traffic if sampler else [],
        "direct_a": direct, "streams": streams,
    }, indent=2) + "\n")
    return result, interrupted


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("drill", choices=(*DRILLS, "all"), default="all", nargs="?")
    parser.add_argument("runs", type=int, nargs="?")
    parser.add_argument("--handback", action="store_true",
                        help="agent-loss: probe A directly, then hand back to the same pod before recycling it")
    args = parser.parse_args()
    global HANDBACK
    HANDBACK = args.handback
    if args.runs is not None and args.runs < 1:
        parser.error("runs must be positive")
    lab.ADMIN = (Path(os.environ["LAB_FIXTURES"]) / "admin-token").read_text().strip()
    if len(lab.ADMIN) != 52 or not lab.ADMIN.startswith("lab-") or any(c not in "0123456789abcdef" for c in lab.ADMIN[4:]):
        parser.error("expected a generated lab admin token")
    signal.signal(signal.SIGTERM, signal.default_int_handler)
    root = lab.LAB / "results" / f"increment1-fix1-drills-{time.strftime('%Y%m%dT%H%M%SZ', time.gmtime())}-{os.getpid()}"
    root.mkdir()
    print(f"Evidence {root}", flush=True)
    failed = False
    for fault in DRILLS if args.drill == "all" else (args.drill,):
        for index in range(args.runs or DRILLS[fault]):
            result, interrupted = trial(fault, root / f"{fault}-{index + 1:02d}")
            print(json.dumps({key: result[key] for key in ("fault", "errors", "clean", "gap_s",
                                                          "socket_end", "sse_completed", "stream_outcomes")
                              if key in result}), flush=True)
            if "m4" in result:
                m4 = result["m4"]
                print(json.dumps({key: m4.get(key) for key in (
                    "direct_a_after_fault", "gateway_after_deadline", "forwarder_failed_after_fault",
                    "handback_first_request", "proxy_log_credential_matches")}, default=str), flush=True)
            failed |= bool(result["errors"])
            if interrupted or not result["clean"]:
                return 1
    return int(failed)


if __name__ == "__main__":
    sys.exit(main())
