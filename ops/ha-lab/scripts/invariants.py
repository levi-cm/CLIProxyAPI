"""Pure safety checks shared by the drills and the soak harness.

Nothing here touches the lab. Every function takes evidence that a drill
already captured, so the checks can be unit-tested with synthetic data.

Timestamps ending in _ns are CLOCK_BOOTTIME nanoseconds on the lab VM unless
named *_unix_ns. offset_ns converts boottime to Unix time (unix = bt + offset).
"""

INF = float("inf")


def status_writer(sample):
    return sample["status"] == 200 and sample["body"].get("role") == "writer"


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


def transitions(history):
    """Collapse consecutive identical authority entries (None means no key)."""
    out = []
    for row in history:
        entry = row["entry"]
        if not out or entry != out[-1]:
            out.append(entry)
    return out


def takeovers(history):
    """Return the authority entries acquired after the first one, in order."""
    seen = [entry for entry in transitions(history) if entry]
    return [entry for previous, entry in zip(seen, seen[1:]) if entry["incarnation"] != previous["incarnation"]]


def authority_build(entries):
    """Name the build that wrote the authority entries: "heartbeat", "lease" or "mixed".

    Heartbeat builds never attach a lease. Lease builds attach one and create the
    key fresh on every acquisition. Anything else means the sites run different builds.
    """
    entries = [entry for entry in entries if entry]
    if all(entry["lease"] == 0 for entry in entries):
        return "heartbeat"
    if all(entry["lease"] != 0 and entry.get("create_revision", entry["mod_revision"]) == entry["mod_revision"]
           for entry in entries):
        return "lease"
    return "mixed"


def history_problems(history, exact):
    """Check the authority key history. Only exact history proves the delete step.

    A lease build deletes the key between holders. A heartbeat build overwrites it
    on a takeover and deletes it only in a committed handover, so both are allowed.
    """
    problems = []
    states = transitions(history)
    build = authority_build(states)
    if build == "mixed":
        problems.append("Authority history mixes lease-backed and heartbeat entries")
    for entry in states:
        if entry and entry["mod_revision"] != entry["incarnation"]:
            problems.append(f"Authority entry for {entry['holder']} was rewritten in place")
    if exact:
        for previous, entry in zip(states, states[1:]):
            if build == "lease" and previous and entry and previous["incarnation"] != entry["incarnation"]:
                problems.append("Authority moved between holders without a deletion in between")
        incarnations = [entry["incarnation"] for entry in states if entry]
        if any(b < a for a, b in zip(incarnations, incarnations[1:])):
            problems.append("Authority incarnation went backwards")
    return problems


def writer_overlaps(rounds):
    """Indexes of status rounds in which two sites held a valid writer deadline."""
    out = []
    for index, pair in enumerate(rounds):
        active = [site for site, sample in pair.items()
                  if status_writer(sample) and (observed_deadline(sample) or 0) > sample["end_ns"]]
        if len(active) > 1:
            out.append(index)
    return out


def writer_windows(rounds):
    """Per-site intervals in which a site may legitimately send provider traffic.

    A window opens at the start of the last non-writer sample before the site
    became writer (or -inf) and closes at the latest deadline it published for
    that incarnation (or +inf when it was still writer at the end). An unseen
    renewal can extend the real deadline, so this bound is stricter than the
    agent's own one and can produce a false positive, never a false negative.
    """
    windows = {}
    for site in sorted({site for pair in rounds for site in pair}):
        samples = [pair[site] for pair in rounds if site in pair]
        current = None
        last_other_start = -INF
        for sample in samples:
            incarnation = sample["body"].get("incarnation") if status_writer(sample) else None
            if incarnation is None:
                if current:
                    windows.setdefault(site, []).append(current)
                    current = None
                last_other_start = sample["start_ns"]
                continue
            if current and current["incarnation"] != incarnation:
                windows.setdefault(site, []).append(current)
                current = None
            if not current:
                current = {"incarnation": incarnation, "start_ns": last_other_start, "end_ns": -INF}
            # Without a published deadline the sample still proves writer at its end.
            deadline = observed_deadline(sample)
            current["end_ns"] = max(current["end_ns"], deadline if deadline is not None else sample["end_ns"])
        if current:
            current["end_ns"] = INF
            windows.setdefault(site, []).append(current)
    return windows


def fenced_traffic(requests, windows, sites_by_ip, offset_ns, slack_ns=0):
    """Provider requests that arrived from a site outside all its writer windows.

    requests are fake-provider log entries (at_unix_ns, source_ip, path).
    Control paths (/_fake) and unknown source addresses are ignored.
    """
    out = []
    for entry in requests:
        site = sites_by_ip.get(entry.get("source_ip"))
        if not site or entry.get("path", "").startswith("/_fake"):
            continue
        at = entry["at_unix_ns"] - offset_ns
        if not any(w["start_ns"] - slack_ns <= at <= w["end_ns"] + slack_ns for w in windows.get(site, [])):
            out.append(entry)
    return out


def serving_runs(readyz):
    """Group each site's readyz samples into runs of one serving incarnation.

    A run's certain interval spans from the end of its first sample to the
    start of its last one. The same authority key (one etcd create revision,
    never reused) backed the site throughout, so no other site may serve then.
    """
    runs = []
    by_site = {}
    for sample in sorted(readyz, key=lambda s: s["start_ns"]):
        by_site.setdefault(sample["site"], []).append(sample)
    for site, samples in sorted(by_site.items()):
        current = None
        for sample in samples:
            if not (sample["code"] == 200 and sample.get("state") == "serving" and
                    (sample.get("incarnation") or 0) > 0):
                current = None
                continue
            if not current or current["incarnation"] != sample["incarnation"]:
                current = {"site": site, "incarnation": sample["incarnation"], "samples": [],
                           "certain_start_ns": sample["end_ns"]}
                runs.append(current)
            current["samples"].append(sample)
            current["certain_end_ns"] = sample["start_ns"]
    return runs


def double_serving(readyz):
    """Serving samples of one site that lie inside another site's certain serving interval."""
    out = []
    runs = serving_runs(readyz)
    for run in runs:
        for other in runs:
            if other["site"] == run["site"] or other["certain_end_ns"] <= other["certain_start_ns"]:
                continue
            for sample in run["samples"]:
                if other["certain_start_ns"] <= sample["start_ns"] and sample["end_ns"] <= other["certain_end_ns"]:
                    out.append({"site": run["site"], "incarnation": run["incarnation"], "at_ns": sample["start_ns"],
                                "inside": other["site"], "other_incarnation": other["incarnation"]})
                    break
    return out


def failed(row):
    return row["status"] != 200 or not row["backend"]


def failed_requests(rows, since_ns=-INF, until_ns=INF):
    """Client requests that ended in the window and failed or were unattributed."""
    return [row for row in rows if since_ns <= row["ended_ns"] <= until_ns and failed(row)]


def first_success(rows, since_ns, backend=None):
    """First request that started after since_ns and succeeded, optionally on one backend."""
    for row in sorted(rows, key=lambda r: r["ended_ns"]):
        if row["started_ns"] >= since_ns and not failed(row) and (backend is None or row["backend"] == backend):
            return row
    return None


def final_topology(entry, status, readyz):
    """Problems with the 'exactly one writer plus one standby' end state.

    entry is the authority entry; status maps site to an agent status sample;
    readyz maps site to (code, body).
    """
    problems = []
    if not entry:
        return ["No authority key at the end"]
    holder = entry["holder"]
    others = [site for site in status if site != holder]
    sample = status.get(holder)
    if not sample or not status_writer(sample) or sample["body"].get("incarnation") != entry["incarnation"]:
        problems.append(f"Authority holder {holder} does not report writer with the current incarnation")
    for site in others:
        other = status[site]
        if other["status"] != 200 or other["body"].get("role") != "standby":
            problems.append(f"Site {site} is not a reachable standby")
        elif other["body"].get("holder") not in (None, holder):
            problems.append(f"Site {site} names {other['body'].get('holder')} as holder, etcd names {holder}")
    serving = [site for site, (code, body) in readyz.items()
               if code == 200 and body.get("state") == "serving"]
    if serving != [holder]:
        problems.append(f"Serving proxies {serving or 'none'}, expected only {holder}")
    return problems


def evaluate(evidence, expected_takeovers=None):
    """Run every invariant over one drill window.

    evidence keys: history, history_exact, status (rounds), readyz (samples),
    requests (fake log), sites_by_ip, offset_ns, final ({entry, status, readyz}
    or None), log_gaps (list of strings). expected_takeovers is a number, a
    collection of allowed numbers, or None for any.
    """
    violations, notes = [], []
    for index in writer_overlaps(evidence.get("status", [])):
        violations.append(f"Status round {index} observed two valid writers")
        break
    for overlap in double_serving(evidence.get("readyz", [])):
        violations.append(f"Site {overlap['site']} served incarnation {overlap['incarnation']} while site "
                          f"{overlap['inside']} served incarnation {overlap['other_incarnation']}")
        break
    history = evidence.get("history", [])
    exact = evidence.get("history_exact", False)
    violations += history_problems(history, exact)
    if not exact:
        notes.append("Authority history was sampled, not read per revision; a missed deletion is possible")
    windows = writer_windows(evidence.get("status", []))
    fenced = fenced_traffic(evidence.get("requests", []), windows, evidence.get("sites_by_ip", {}),
                            evidence.get("offset_ns", 0), evidence.get("slack_ns", 0))
    if fenced:
        sites = sorted({evidence["sites_by_ip"][e["source_ip"]] for e in fenced})
        violations.append(f"Provider received {len(fenced)} request(s) from {', '.join(sites)} outside its "
                          f"observed writer window")
    notes += evidence.get("log_gaps", [])
    moves = takeovers(history)
    count = len(moves)
    if expected_takeovers is not None:
        allowed = {expected_takeovers} if isinstance(expected_takeovers, int) else set(expected_takeovers)
        if count not in allowed:
            notes.append(f"Authority changed holder {count} time(s), expected {sorted(allowed)}")
    final = evidence.get("final")
    topology = final_topology(final["entry"], final["status"], final["readyz"]) if final else ["Final state not captured"]
    return {"violations": violations, "topology": topology, "notes": notes, "takeovers": count,
            "holders": [entry["holder"] if entry else None for entry in transitions(history)]}


def escape(value):
    return str(value).replace("|", "&#124;").replace("\n", " ")


def table(header, rows):
    lines = ["| " + " | ".join(header) + " |", "| " + " | ".join("---" for _ in header) + " |"]
    lines += ["| " + " | ".join(escape(cell) for cell in row) + " |" for row in rows]
    return lines
