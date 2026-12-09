"""Session and quota continuity drill: what a client sees when writer A fails over to B.

Conversation part: several Responses conversations run three turns on A
(store=false, encrypted reasoning replayed by the client), the fault moves the
writer to B, and the next turn goes to B. The fake provider binds encrypted
reasoning to the key that issued it, so the turn only succeeds when B picks
the same Codex fixture key. The report states plainly whether continuity was
kept and how (or by chance).

Quota part: key 1 is exhausted while A writes, so A learns it from a 429. After
the fault, B's extra upstream attempts on key 1 show whether that knowledge
survived the failover.

Run through `drill.sh continuity`. Needs the two-key proxy template.
"""
import argparse
import json
import os
from pathlib import Path
import signal
import sys
import time
import uuid

import continuity_eval as ce
import drill as lab
import invariants
import labwatch
from traffic import FORWARDER, boottime_ns, http, timestamp

SCENARIOS = ("handover", "proxy-crash", "node-isolate")
MODEL = "lab-codex"
MARGIN_NS = 5_000_000
KEYS = {}


def fault_start(trial):
    trial["boottime_offset_ns"] = time.time_ns() - boottime_ns()
    trial["fault_ns"] = boottime_ns()
    trial["fault_time"] = timestamp(trial["fault_ns"] + trial["boottime_offset_ns"])
    print(f"{trial['fault']} fault {trial['fault_time']}", flush=True)


def first_b(ev, since_ns):
    return next((row for row in list(ev.traffic) if row["ended_ns"] >= since_ns and
                 row["status"] == 200 and row["backend"] == "b"), None)


def set_quota(label, seconds):
    code, _ = http(os.environ["FAKE_PROVIDER_URL"] + "/_fake/quota", data={"key": KEYS[label], "seconds": seconds},
                   timeout=3)
    if code != 200:
        raise RuntimeError(f"Fake quota update for {label} failed (HTTP {code})")


def quota_active(label):
    stats = lab.provider().get("keys", {}).get(KEYS[label], {})
    return bool(stats.get("quota_active"))


def attempts(ev, start_unix, end_unix, status):
    """Upstream attempts the fake provider logged for one client try."""
    sites = {ip: site for site, ip in lab.SITES.items()}
    deadline = time.monotonic() + 2
    while True:
        ev.log.fetch()
        rows = [e for e in list(ev.log.entries) if e.get("path") == "/v1/responses" and
                start_unix - MARGIN_NS <= e["at_unix_ns"] <= end_unix + MARGIN_NS]
        if any(e["status"] == status for e in rows) or time.monotonic() >= deadline:
            break
        time.sleep(0.1)
    rows.sort(key=lambda e: e["seq"])
    return [{"key": ce.label_key(e.get("key"), KEYS), "site": sites.get(e.get("source_ip"), "other"),
             "status": e["status"], "error_code": e.get("error_code", "")} for e in rows]


def respond(ev, session, items):
    """One client try through the forwarder; returns the try record and the output items."""
    body = {"model": MODEL, "input": items, "store": False, "stream": False,
            "include": ["reasoning.encrypted_content"], "prompt_cache_key": session}
    start_unix, start = time.time_ns(), boottime_ns()
    code, raw = http(FORWARDER + "/v1/responses", key=os.environ["LAB_CLIENT_KEY"], data=body, timeout=15,
                     headers={"Session_id": session, "X-Fake-Delay-Ms": "0"}, include_errors=True)
    elapsed = boottime_ns() - start
    payload = lab.decoded(raw)
    error = payload.get("error") if isinstance(payload.get("error"), dict) else {}
    tried = {"status": code, "error": error.get("code") or error.get("type") or "",
             "latency_ms": round(elapsed / 1e6, 1), "at": timestamp(start_unix),
             "attempts": attempts(ev, start_unix, start_unix + elapsed, code)}
    return tried, payload.get("output") if code == 200 else None


class Conversation:
    def __init__(self, scenario, number):
        self.session = f"continuity-{scenario}-{number}-{uuid.uuid4().hex[:8]}"
        self.items = []
        self.turns = []

    def turn(self, ev, number, phase, retries=0):
        message = ce.user_message(f"{self.session} turn {number}")
        record = {"turn": number, "phase": phase, "tries": []}
        for _ in range(retries + 1):
            tried, output = respond(ev, self.session, self.items + [message])
            record["tries"].append(tried)
            if tried["status"] == 200:
                self.items += [message] + ce.replay(output)
                break
        self.turns.append(record)
        return record["tries"][-1]["status"] == 200

    def public(self):
        return {"session": self.session, "turns": self.turns}


def fresh(ev, label, count, stop=None):
    """Independent one-turn requests with unique sessions and content."""
    out = []
    for _ in range(count):
        session = f"quota-{label}-{uuid.uuid4().hex[:12]}"
        tried, _ = respond(ev, session, [ce.user_message(session)])
        out.append(tried)
        if stop and stop(tried):
            break
    return out


def failover(scenario, folder, before_fault, after_fault):
    """Shared fault frame: restore A, collect evidence, inject, measure B, undo, verify, restore."""
    folder.mkdir()
    trial = {"fault": scenario, "errors": [], "clean": False}
    bundle = before = after = crashed = None
    prepared = injected = undone = interrupted = False
    undo = lambda: None  # noqa: E731
    try:
        lab.restore_a()
        prepared = True
        inject, undo, crashed = lab.fault_actions(scenario)
        with labwatch.Evidence(folder) as ev:
            try:
                lab.wait_for(lambda: ev.first_success(0, "a"), 20, "fixture traffic through A")
                lab.wait_for(lambda: ev.status and lab.status_writer(ev.status[-1]["a"]) and
                             ev.status[-1]["b"]["status"] == 200 and not lab.status_writer(ev.status[-1]["b"]),
                             10, "A writer and B non-writer status")
                if not ev.initial["entry"] or ev.initial["entry"]["holder"] != "a":
                    raise RuntimeError("Authority changed before injection")
                before = lab.provider()
                before_fault(ev, trial)
                fault_start(trial)
                injected = True
                trial["attempt_id"] = inject()
                success = lab.wait_for(lambda: first_b(ev, trial["fault_ns"]), 25,
                                       "first successful request from B through the forwarder")
                trial.update(first_success=success["timestamp"], first_success_ns=success["ended_ns"],
                             gap_s=(success["ended_ns"] - trial["fault_ns"]) / 1e9)
                limit = lab.FAULTS[scenario]
                if limit is not None and trial["gap_s"] > limit:
                    trial["errors"].append(f"Recovery exceeded {limit} s")
                after_fault(ev, trial)
            finally:
                if injected:
                    try:
                        undo()
                        undone = True
                        if not crashed:
                            lab.wait_for(lambda: lab.ready("a", "/startupz")[0] == 200 and
                                         lab.agent("a")["status"] == 200, 75, "A to come back after fault removal")
                    except Exception as error:
                        trial["errors"].append(f"Fault removal or A restart check failed: {error}")
                bundle = ev.close()
                try:
                    after = lab.provider()
                    if injected and bundle["history_exact"]:
                        lab.verify(trial, before, after, bundle["history"], bundle["status"], list(ev.traffic))
                except Exception as error:
                    trial["errors"].append(f"Safety evidence incomplete: {error}")
                ev.save(result=trial, provider_before=before, provider_after=after)
    except KeyboardInterrupt:
        trial["errors"].append("Interrupted")
        interrupted = True
    except Exception as error:
        trial["errors"].append(str(error) or type(error).__name__)
    finally:
        try:
            if injected and not undone:
                undo()
            if crashed and "first_success_ns" in trial:
                lab.recreate_crashed_pod(crashed)
            if prepared:
                lab.restore_a()
            trial["clean"] = prepared
        except (Exception, KeyboardInterrupt) as error:
            trial["errors"].append(f"Cleanup failed: {error or type(error).__name__}")
        state, topology = labwatch.settled_topology(30 if trial["clean"] else 5)
        if bundle:
            bundle["final"] = state
            trial["checks"] = invariants.evaluate(bundle, expected_takeovers=1)
            trial["checks"]["topology"] = topology
            trial["checks"]["notes"] += bundle["collector_errors"][:5]
    for error in trial["errors"]:
        print(f"{scenario}: {error}", file=sys.stderr)
    return trial, interrupted


def conversation_trial(scenario, folder, count):
    conversations = [Conversation(scenario, n + 1) for n in range(count)]

    def before_fault(ev, trial):
        for conv in conversations:
            for number in (1, 2, 3):
                if not conv.turn(ev, number, "a"):
                    break

    def after_fault(ev, trial):
        for conv in conversations:
            if conv.turn(ev, 4, "b", retries=2):
                conv.turn(ev, 5, "b")

    trial, interrupted = failover(scenario, folder, before_fault, after_fault)
    trial["conversations"] = [c.public() for c in conversations]
    trial["verdicts"] = [ce.conversation_verdict(c.public()) for c in conversations if c.turns]
    return trial, interrupted


def quota_trial(scenario, folder, seconds):
    quota = {"warmup": [], "learn": [], "a_after": [], "b": [], "quota_active_through_b": False}

    def saw_429(tried):
        return any(a["key"] == "key1" and a["status"] == 429 for a in tried["attempts"])

    def before_fault(ev, trial):
        quota["warmup"] = fresh(ev, "warmup", 6)
        set_quota("key1", seconds)
        trial["quota_until_monotonic"] = time.monotonic() + seconds
        quota["learn"] = fresh(ev, "learn", 10, stop=saw_429)
        quota["a_after"] = fresh(ev, "after", 4)

    def after_fault(ev, trial):
        quota["b"] = fresh(ev, "b", 6)
        quota["quota_active_through_b"] = quota_active("key1")

    try:
        for label in KEYS:
            set_quota(label, 0)
    except RuntimeError as error:
        return {"fault": scenario, "errors": [str(error)], "clean": False}, False
    trial, interrupted = failover(scenario, folder, before_fault, after_fault)
    trial["quota"] = quota
    trial["verdict"] = ce.quota_verdict(quota)
    # A proxy that saw the 429 keeps key 1 in cooldown until the advertised
    # reset. Wait it out so the next trial starts with both keys usable.
    remaining = trial.get("quota_until_monotonic", 0) - time.monotonic()
    try:
        set_quota("key1", 0)
    except RuntimeError as error:
        trial["errors"].append(str(error))
    if remaining > 0 and not interrupted:
        print(f"Waiting {remaining + 5:.0f} s for proxy key cooldowns to expire", flush=True)
        time.sleep(remaining + 5)
    return trial, interrupted


NOTES = [
    "## What carries a conversation's binding",
    "",
    "Nothing replicates it between sites. Session affinity, the Codex continuation "
    "bindings and the WebSocket transcript live in each proxy process. A conversation "
    "that keeps its key on B does so by chance of B's own key selection; the per-row "
    "evidence says which key each side used and what the client saw.",
    "",
    "WebSocket continuation (previous_response_id on /v1/responses over WebSocket) is "
    "proxy-local by design and is not measured here: after a failover the client must "
    "reconnect and B answers 409 previous_response_not_found for an id it never saw.",
]


def write_report(path, scenarios):
    lines = ["# Session and quota continuity drill", "",
             f"Generated {timestamp(time.time_ns())}. Keys are role labels (key1, key2), never fixture values.", ""]
    for scenario, parts in scenarios.items():
        lines += ce.scenario_markdown(scenario, parts.get("conversation"), parts.get("quota"))
    path.write_text("\n".join(lines + NOTES) + "\n")


def main():
    parser = argparse.ArgumentParser(description=__doc__.split("\n\n")[0])
    parser.add_argument("scenarios", nargs="*", metavar="SCENARIO",
                        help=f"one or more of {', '.join(SCENARIOS)} (default: all)")
    parser.add_argument("--conversations", type=int, default=4, help="conversations per scenario")
    parser.add_argument("--quota-seconds", type=int, default=90, help="how long key 1 stays exhausted")
    parser.add_argument("--skip-quota", action="store_true")
    parser.add_argument("--skip-conversation", action="store_true")
    args = parser.parse_args()
    args.scenarios = args.scenarios or list(SCENARIOS)
    if any(s not in SCENARIOS for s in args.scenarios):
        parser.error(f"scenarios must be among {', '.join(SCENARIOS)}")
    if args.conversations < 1 or not 30 <= args.quota_seconds <= 600:
        parser.error("need at least one conversation and 30 <= --quota-seconds <= 600")
    for n in (1, 2):
        value = os.environ.get(f"LAB_CODEX_KEY_{n}", "")
        if not value.startswith("lab-"):
            parser.error("Codex fixture keys are missing; redeploy with the two-key proxy template")
        KEYS[f"key{n}"] = value
    lab.ADMIN = (Path(os.environ["LAB_FIXTURES"]) / "admin-token").read_text().strip()
    if len(lab.ADMIN) != 52 or not lab.ADMIN.startswith("lab-") or any(c not in "0123456789abcdef" for c in lab.ADMIN[4:]):
        parser.error("expected a generated lab admin token")
    signal.signal(signal.SIGTERM, signal.default_int_handler)
    root = lab.LAB / "results" / f"continuity-{time.strftime('%Y%m%dT%H%M%SZ', time.gmtime())}-{os.getpid()}"
    root.mkdir(parents=True)
    report = root.with_suffix(".md")
    results, failed = {}, False
    try:
        for scenario in args.scenarios:
            parts = results.setdefault(scenario, {})
            runs = []
            if not args.skip_conversation:
                runs.append(("conversation", lambda s=scenario: conversation_trial(s, root / f"{s}-conversation",
                                                                                    args.conversations)))
            if not args.skip_quota:
                runs.append(("quota", lambda s=scenario: quota_trial(s, root / f"{s}-quota", args.quota_seconds)))
            for part, run in runs:
                trial, interrupted = run()
                parts[part] = trial
                write_report(report, results)
                (root / "results.json").write_text(json.dumps(results, indent=1, default=str) + "\n")
                checks = trial.get("checks") or {}
                failed |= bool(trial["errors"] or checks.get("violations") or checks.get("topology"))
                if interrupted or not trial["clean"]:
                    return 1
        return int(failed)
    finally:
        print(f"Results {report}", flush=True)


if __name__ == "__main__":
    sys.exit(main())
