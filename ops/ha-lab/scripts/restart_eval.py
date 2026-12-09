"""Pure case catalogue, verdicts and markdown for drill-restart.py."""
from invariants import escape, table

# target_s bounds the recovery measurement; zero_failures demands no failed
# client request in the measured window; takeovers is the set of allowed
# authority holder changes (None: any); final is the expected holder before
# cleanup (None: any single holder).
CASES = {
    "R1": {"title": "Node reboot of site A while A writes", "target_s": 10, "zero_failures": False,
           "takeovers": {1}, "final": "b", "measure": "first client success through B"},
    "R2": {"title": "Node reboot of site B while A writes", "target_s": None, "zero_failures": True,
           "takeovers": {0}, "final": "a", "measure": "failed requests while B reboots"},
    "R3": {"title": "Control plane down, then A proxy crash", "target_s": 2, "zero_failures": False,
           "takeovers": {1}, "final": "b", "measure": "B serving on /readyz without the API"},
    "R4a": {"title": "Power cycle, etcd before the nodes", "target_s": None, "zero_failures": False,
            "takeovers": None, "final": None, "measure": "first client success after start"},
    "R4b": {"title": "Power cycle, nodes before etcd", "target_s": None, "zero_failures": False,
            "takeovers": None, "final": None, "measure": "first client success after etcd start"},
    "R5": {"title": "Rolling restart of A, then B", "target_s": None, "zero_failures": True,
           "takeovers": {2}, "final": "a", "measure": "failed requests during both rollouts"},
    "R6": {"title": "Crash A's proxy 5 times within 60 s", "target_s": 2, "zero_failures": False,
           "takeovers": {1}, "final": "b", "measure": "first client success through B"},
    "R7": {"title": "Kill B's standby agent", "target_s": None, "zero_failures": True,
           "takeovers": {0}, "final": "a", "measure": "failed requests while B's agent restarts"},
}
ORDER = ("R1", "R2", "R3", "R4a", "R4b", "R5", "R6", "R7")
PASS, FAIL, NOT_RUN, INCOMPLETE = "PASS", "FAIL", "NOT_RUN", "INCOMPLETE"


def first_sample(readyz, site, since_ns, predicate):
    """First /readyz sample of a site that started at or after since_ns and matches predicate."""
    return next((s for s in sorted(readyz, key=lambda s: s["start_ns"])
                 if s["site"] == site and s["start_ns"] >= since_ns and predicate(s)), None)


def serving(sample):
    return sample["code"] == 200 and sample.get("state") == "serving" and (sample.get("incarnation") or 0) > 0


def proxy_restart(readyz, site, since_ns):
    """(down_ns, up_ns): first unreachable sample after since_ns, then the first reachable one after it."""
    down = first_sample(readyz, site, since_ns, lambda s: s["code"] == 0)
    if not down:
        return None, None
    up = first_sample(readyz, site, down["end_ns"], lambda s: s["code"] != 0)
    return down["start_ns"], up["end_ns"] if up else None


def served_between(readyz, start_ns, end_ns):
    """Sites that reported serving on /readyz in a window."""
    return sorted({s["site"] for s in readyz if start_ns <= s["start_ns"] <= end_ns and serving(s)})


def pod_containers(pods):
    """Yield (pod, container status) for a kubectl get pods -o json document."""
    for pod in pods.get("items", []):
        for status in pod.get("status", {}).get("containerStatuses", []):
            yield pod["metadata"]["name"], status


def crash_looping(pods):
    return sorted(f"{pod}/{c['name']}" for pod, c in pod_containers(pods)
                  if (c.get("state", {}).get("waiting") or {}).get("reason") == "CrashLoopBackOff")


def restart_counts(pods):
    return {f"{pod}/{c['name']}": c.get("restartCount", 0) for pod, c in pod_containers(pods)}


def bounces(case_id, takeovers):
    allowed = CASES[case_id]["takeovers"]
    return max(0, takeovers - max(allowed)) if allowed is not None else 0


def case_verdict(case_id, m):
    """Return (verdict, reasons, safety) for one measured case."""
    case = CASES[case_id]
    if m.get("not_run"):
        return NOT_RUN, [m["not_run"]], False
    checks = m.get("checks") or {}
    reasons = []
    safety = bool(checks.get("violations"))
    reasons += [f"invariant: {v}" for v in checks.get("violations", [])]
    final = m.get("final_holder")
    if case["final"] and final != case["final"]:
        reasons.append(f"authority ended on {final or 'nobody'}, expected {case['final']}")
    reasons += [f"end state: {p}" for p in checks.get("topology", [])]
    takeovers = checks.get("takeovers")
    if case["takeovers"] is not None and takeovers is not None and takeovers not in case["takeovers"]:
        reasons.append(f"authority changed holder {takeovers} time(s), expected {sorted(case['takeovers'])}")
    if case["zero_failures"] and m.get("failed", 0):
        reasons.append(f"{m['failed']} failed client request(s), target 0")
    recovery = m.get("recovery_s")
    if case["target_s"] is not None and recovery is not None and recovery > case["target_s"]:
        reasons.append(f"recovery {recovery:.3f} s exceeded {case['target_s']} s")
    reasons += m.get("case_problems", [])
    reasons += m.get("errors", [])
    reasons += [f"cleanup: {e}" for e in m.get("cleanup_errors", [])]
    needs_recovery = case["target_s"] is not None or case_id.startswith("R4")
    if needs_recovery and recovery is None and not reasons:
        return INCOMPLETE, ["recovery was not measured"], safety
    return (FAIL if reasons else PASS), reasons, safety


def label(result):
    return result["case"] + (f" #{result['run']}" if result.get("run") else "")


def seconds(value):
    return f"{value:.3f}" if isinstance(value, (int, float)) else "—"


def report(results, title="Restart and reboot drill"):
    """results: list of dicts with case, measurement and timing fields."""
    lines = [f"# {title}", ""]
    rows = []
    for r in results:
        case = CASES[r["case"]]
        verdict, reasons, safety = case_verdict(r["case"], r)
        checks = r.get("checks") or {}
        takeovers = checks.get("takeovers")
        target = f"≤ {case['target_s']} s" if case["target_s"] is not None else ("0 failed" if case["zero_failures"] else "—")
        rows.append([
            label(r), case["title"], verdict + (" (SAFETY)" if safety else ""), seconds(r.get("recovery_s")),
            target, r.get("failed", "—"), f"{r.get('initial_holder') or '—'} → {r.get('final_holder') or '—'}",
            "—" if takeovers is None else f"{takeovers} ({bounces(r['case'], takeovers)} bounce)",
            len(checks.get("violations", [])) if checks else "—",
            "clean" if r.get("clean") else "not clean",
        ])
    lines += table(["Case", "What", "Verdict", "Recovery (s)", "Target", "Failed requests",
                    "Authority before → after", "Takeovers", "Violations", "Cleanup"], rows)
    for r in results:
        case = CASES[r["case"]]
        verdict, reasons, _ = case_verdict(r["case"], r)
        lines += ["", f"## {label(r)}: {case['title']}", "",
                  f"- Verdict: **{verdict}**. Measured: {case['measure']}.",
                  f"- Started {r.get('fault_time', '—')}; recovery {seconds(r.get('recovery_s'))} s; "
                  f"failed client requests {r.get('failed', '—')} of {r.get('requests', '—')}."]
        checks = r.get("checks") or {}
        if checks.get("holders"):
            lines.append("- Authority holders in order: " + " → ".join(h or "none" for h in checks["holders"]) + ".")
        for key, value in sorted((r.get("extra") or {}).items()):
            lines.append(f"- {escape(key)}: {escape(value)}")
        for note in checks.get("notes", []):
            lines.append(f"- Note: {escape(note)}")
        for reason in reasons:
            lines.append(f"- Problem: {escape(reason)}")
        if r.get("folder"):
            lines.append(f"- Evidence: `{r['folder']}`")
    return "\n".join(lines) + "\n"
