"""Pure verdicts and markdown for drill-continuity.py.

A conversation turn is a list of client tries. Each try records the client
status, the client error code, the latency, and the upstream attempts that the
fake provider logged for it ({key, site, status, error_code}). Keys are role
labels ("key1", "key2"), never raw fixture keys.
"""
import statistics

from invariants import escape, table

KEPT = "continuity kept"
LOST = "continuity lost"
NOT_MEASURED = "not measured"


def label_key(key, keys):
    """Map a raw fixture key to its label using {label: raw} without exposing it."""
    if not key:
        return "none"
    return next((label for label, raw in keys.items() if raw == key), "other")


def user_message(text):
    return {"type": "message", "role": "user", "content": [{"type": "input_text", "text": text}]}


def replay(output):
    """Client-side history for store=false: reasoning items keep their token, messages lose ids."""
    items = []
    for item in output or []:
        if item.get("type") == "reasoning" and item.get("encrypted_content"):
            items.append({k: item[k] for k in ("id", "type", "summary", "encrypted_content") if k in item})
        elif item.get("type") == "message":
            items.append({"type": "message", "role": item.get("role", "assistant"), "content": item.get("content", [])})
    return items


def served(attempts):
    """The attempt that answered 200, else the last attempt, else None."""
    ok = [a for a in attempts if a["status"] == 200]
    return ok[-1] if ok else (attempts[-1] if attempts else None)


def outcome(tried):
    if tried["status"] == 200:
        return "200"
    return f"{tried['status']} {tried.get('error') or ''}".strip() if tried["status"] else "no response"


def conversation_verdict(conversation):
    """Summarise one conversation: A turns, the first B turn and its retries."""
    a_turns = [t for t in conversation["turns"] if t["phase"] == "a"]
    b_turns = [t for t in conversation["turns"] if t["phase"] == "b"]
    result = {"session": conversation["session"], "kept": False}
    a_keys = []
    for turn in a_turns:
        last = turn["tries"][-1] if turn["tries"] else None
        hit = served(last["attempts"]) if last else None
        if not last or last["status"] != 200 or not hit or hit["site"] != "a":
            result["reason"] = f"turn {turn['turn']} on A did not complete through A"
            result["verdict"] = NOT_MEASURED
            return result
        a_keys.append(hit["key"])
    result["a_keys"] = a_keys
    if not a_keys or len(set(a_keys)) != 1:
        result["reason"] = "A did not keep one key across its turns (session affinity not effective)"
        result["verdict"] = NOT_MEASURED
        return result
    result["a_key"] = a_keys[0]
    if not b_turns or not b_turns[0]["tries"]:
        result["reason"] = "no turn reached B"
        result["verdict"] = NOT_MEASURED
        return result
    first_turn = b_turns[0]
    first = first_turn["tries"][0]
    hit = served(first["attempts"])
    result.update(
        b_key=hit["key"] if hit else "none", b_site=hit["site"] if hit else "none",
        b_first=outcome(first), b_first_latency_ms=first["latency_ms"],
        b_retries=len(first_turn["tries"]) - 1, b_upstream_attempts=len(first["attempts"]),
        b_recovered=any(t["status"] == 200 for t in first_turn["tries"]),
        b_final=outcome(first_turn["tries"][-1]),
    )
    if len(b_turns) > 1 and b_turns[1]["tries"]:
        result["next_turn"] = outcome(b_turns[1]["tries"][-1])
    if result["b_site"] != "b":
        result["reason"] = f"the first post-fault turn was served by {result['b_site']}, not B"
        result["verdict"] = NOT_MEASURED
        return result
    result["kept"] = first["status"] == 200 and result["b_key"] == result["a_key"]
    if result["kept"]:
        result["reason"] = "B picked the same key; nothing carried the binding, so this is chance"
    elif result["b_key"] != result["a_key"]:
        result["reason"] = f"B picked {result['b_key']} instead of {result['a_key']}; client saw {result['b_first']}"
    else:
        result["reason"] = f"B used the same key but the client saw {result['b_first']}"
    result["verdict"] = KEPT if result["kept"] else LOST
    return result


def conversations_verdict(verdicts):
    measured = [v for v in verdicts if v["verdict"] != NOT_MEASURED]
    if not measured:
        return NOT_MEASURED, "no conversation was measured"
    kept = sum(v["kept"] for v in measured)
    summary = f"{kept}/{len(measured)} measured conversations kept their key on the first B try"
    if len(measured) < len(verdicts):
        summary += f"; {len(verdicts) - len(measured)} not measured"
    return (KEPT if kept == len(measured) else LOST), summary


def phase_stats(requests, site=None):
    """Attempt and latency counts for a list of client tries."""
    attempts = [a for r in requests for a in r["attempts"]]
    latencies = [r["latency_ms"] for r in requests]
    return {
        "requests": len(requests),
        "key1": sum(a["key"] == "key1" for a in attempts),
        "key2": sum(a["key"] == "key2" for a in attempts),
        "key1_429": sum(a["key"] == "key1" and a["status"] == 429 for a in attempts),
        "extra": max(0, len(attempts) - len(requests)),
        "client_errors": sum(r["status"] != 200 for r in requests),
        "wrong_site": sum(a["site"] != site for a in attempts) if site else 0,
        "unlogged": sum(not r["attempts"] for r in requests),
        "median_ms": round(statistics.median(latencies), 1) if latencies else None,
        "max_ms": round(max(latencies), 1) if latencies else None,
    }


def quota_verdict(quota):
    """Did B already know that key1 was exhausted when it took over?"""
    stats = {
        "warmup": phase_stats(quota["warmup"], "a"), "learn": phase_stats(quota["learn"], "a"),
        "a_after": phase_stats(quota["a_after"], "a"), "b": phase_stats(quota["b"], "b"),
    }
    result = {"stats": stats}
    problems = []
    if not stats["warmup"]["key1"] or not stats["warmup"]["key2"]:
        problems.append("A did not use both keys during warm-up")
    if not stats["learn"]["key1_429"]:
        problems.append("A never saw a key1 429, so it had nothing to learn")
    if stats["a_after"]["key1"]:
        problems.append(f"A still sent {stats['a_after']['key1']} key1 attempt(s) after learning")
    if not quota["b"] or stats["b"]["wrong_site"] or stats["b"]["unlogged"]:
        problems.append("B's requests were not all attributed to B in the provider log")
    if not quota.get("quota_active_through_b", False):
        problems.append("The key1 quota expired before B's requests finished")
    if problems:
        result.update(verdict=NOT_MEASURED, reason="; ".join(problems))
        return result
    b = stats["b"]
    if b["key1"] == 0:
        result.update(verdict="quota knowledge kept", reason="B sent no request to the exhausted key")
    else:
        result.update(verdict="quota knowledge lost (re-learned)",
                      reason=f"B sent {b['key1']} attempt(s) to exhausted key1 ({b['key1_429']} answered 429) "
                             f"and {b['extra']} extra upstream attempt(s) in total; client errors {b['client_errors']}")
    return result


def gap(value):
    return f"{value:.3f}" if isinstance(value, (int, float)) else "—"


def invariant_lines(trial):
    checks = trial.get("checks") or {}
    lines = [f"- Failover: fault {trial.get('fault_time', '—')}, first B success after {gap(trial.get('gap_s'))} s."]
    for label, key in (("Invariant violations", "violations"), ("End state", "topology"), ("Notes", "notes")):
        items = checks.get(key) or []
        lines.append(f"- {label}: " + ("; ".join(escape(i) for i in items) if items else "none"))
    errors = trial.get("errors") or []
    lines.append("- Drill errors: " + ("; ".join(escape(e) for e in errors) if errors else "none"))
    return lines


def scenario_markdown(scenario, conversation_trial, quota_trial):
    lines = [f"## {scenario}", ""]
    if conversation_trial:
        verdicts = conversation_trial.get("verdicts", [])
        verdict, summary = conversations_verdict(verdicts)
        lines += [f"**Conversation: {verdict}.** {summary}.", ""]
        rows = []
        for v in verdicts:
            rows.append([v["session"], v.get("a_key", "—"), v.get("b_key", "—"), v.get("b_first", "—"),
                         v.get("b_retries", "—"), v.get("b_upstream_attempts", "—"),
                         v.get("b_first_latency_ms", "—"), v.get("b_final", "—"), v.get("next_turn", "—"),
                         v["verdict"], v.get("reason", "")])
        lines += table(["Conversation", "Key on A", "Key on B", "First B try", "Client retries",
                        "Upstream attempts", "Latency (ms)", "Final try", "Next turn", "Verdict", "Evidence"], rows)
        lines += ["", *invariant_lines(conversation_trial), ""]
    if quota_trial:
        verdict = quota_trial.get("verdict") or {"verdict": NOT_MEASURED, "reason": "quota trial did not run"}
        lines += [f"**Quota: {verdict['verdict']}.** {verdict.get('reason', '')}.", ""]
        rows = []
        for label, key in (("A warm-up", "warmup"), ("A learning", "learn"), ("A after learning", "a_after"),
                           ("B after failover", "b")):
            s = verdict.get("stats", {}).get(key)
            if s:
                rows.append([label, s["requests"], s["key1"], s["key1_429"], s["key2"], s["extra"],
                             s["client_errors"], s["median_ms"], s["max_ms"]])
        if rows:
            lines += table(["Phase", "Requests", "key1 attempts", "key1 429s", "key2 attempts",
                            "Extra attempts", "Client errors", "Median latency (ms)", "Max latency (ms)"], rows)
        lines += ["", *invariant_lines(quota_trial), ""]
    return lines
