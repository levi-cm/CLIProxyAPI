#!/usr/bin/env python3
"""Read-only recorder of reset and usage events for CLIProxyAPI.

Every interval it reads, never writes:
- the Claude reset journal (account-policy-state/claude-resets.json),
- the Codex reset redemptions (account-policy-state/state.json, "operations"),
- the usage dashboard's /api/usage (login status, resets left, weekly quota, controller state),
- new lines of CLIProxy's main.log about token refreshes and resets,
and appends what changed to ops-state/reset-log/events-YYYY-MM.jsonl, one JSON object per line.
Once an hour it also appends a usage snapshot of every account. Nothing here changes the proxy,
its state or the dashboard: it only reads them.

Run: python3 -I scripts/reset-recorder.py run [--interval 60] [--once]
Set CLIPROXY_USAGE_URL when the dashboard runs on another host (keep the address out of Git,
e.g. in a systemd drop-in: cliproxy-reset-recorder.service.d/local.conf).
"""
import argparse
import datetime as dt
import json
import os
import re
import sys
import tempfile
import time
import urllib.request

ROOT = "/DATA/AppData/CLIProxyAPI"
DEFAULTS = {
    "claude_journal": f"{ROOT}/account-policy-state/claude-resets.json",
    "policy_state": f"{ROOT}/account-policy-state/state.json",
    "main_log": f"{ROOT}/logs/main.log",
    "dashboard": os.environ.get("CLIPROXY_USAGE_URL", "http://127.0.0.1:39739/api/usage?range=24h"),
    "out_dir": f"{ROOT}/ops-state/reset-log",
}
# Proxy log lines worth keeping: token refreshes and anything about resets or redemption.
LOG_PATTERN = re.compile(r"token refresh|refresh token|invalid_grant|claude.?reset|redeem|redemption|reset (claim|credit|grant)", re.I)
# Never copy credentials into the log.
SECRET_PATTERN = re.compile(r"(eyJ[\w.-]{10,}|sk-ant-[\w-]+|(access|refresh|id)_token\"?\s*[:=]\s*\"?[^\s\",]+)", re.I)


def now_iso():
    return dt.datetime.now(dt.timezone.utc).isoformat(timespec="seconds")


def read_json(path):
    with open(path, encoding="utf-8") as f:
        return json.load(f)


def fetch_json(url, timeout=20):
    with urllib.request.urlopen(url, timeout=timeout) as r:
        return json.loads(r.read().decode("utf-8"))


def claude_ops(journal):
    keep = ("state", "result", "trigger", "class", "grant_label", "grant_ends_at", "resets_left_before",
            "weekly_before", "fable_before", "credential_id", "attempts", "reason", "recovered",
            "created_at", "confirmed_at", "updated_at")
    return {str(o.get("id")): {k: o.get(k) for k in keep if k in o} for o in (journal or {}).get("operations") or [] if o.get("id")}


def codex_side(snapshot):
    """Before/after of a redemption: the saved resets and the weekly quota, not the whole snapshot."""
    if not isinstance(snapshot, dict):
        return snapshot
    weekly = next((b for b in snapshot.get("buckets") or [] if b.get("duration_seconds") == 604800), {})
    return {"saved_resets": snapshot.get("available_credits"), "weekly_allowed": weekly.get("allowed"),
            "weekly_reset_at": weekly.get("reset_at"), "weekly_used_percent": weekly.get("used_percent")}


def codex_ops(state):
    keep = ("state", "result", "credential_id", "account_id", "credit_id", "error", "created_at", "updated_at")
    out = {}
    for o in (state or {}).get("operations") or []:
        if o.get("id"):
            out[str(o["id"])] = {**{k: o.get(k) for k in keep if k in o}, "before": codex_side(o.get("before")), "after": codex_side(o.get("after"))}
    return out


def weekly_left(windows):
    for w in windows or []:
        if w.get("duration_seconds") == 604800 and not w.get("stale"):
            return w.get("remaining_percent")
    return None


def dashboard_view(d):
    """The parts of /api/usage that matter for resets, normalised for comparison."""
    claude = {}
    for i, a in enumerate((d.get("claude") or {}).get("accounts") or []):
        r = a.get("resets") or {}
        claude[str(a.get("id"))] = {
            "label": f"Claude account {i + 1}",
            "status": a.get("status"),
            "weekly_left": weekly_left(a.get("windows")),
            "grants": sorted(([g.get("class"), g.get("resets_left"), g.get("ends_at"), g.get("usable"), g.get("unusable_reason")]
                              for g in r.get("grants") or []), key=lambda g: json.dumps(g, default=str)),
            "pending": r.get("pending"),
        }
    codex = {}
    for i, a in enumerate(d.get("accounts") or []):
        codex[str(a.get("id"))] = {
            "label": f"ChatGPT account {i + 1}",
            "status": a.get("status"),
            "weekly_left": weekly_left(a.get("buckets")),
            "saved_resets": a.get("available_credits"),
            "saved_reset_expiries": sorted(c.get("expires_at") or "" for c in a.get("credits") or [] if c.get("status") == "available"),
            "inventory_stale": a.get("inventory_stale"),
        }
    cr = d.get("claude_resets") or {}
    controller = {k: cr.get(k) for k in ("available", "active", "mode", "stale", "pending", "weekly_count", "fable_count",
                                         "usable_weekly", "usable_fable", "next_expiry", "expiry_passed")}
    for t in ("weekly", "fable"):
        if isinstance(cr.get(t), dict):
            controller[f"{t}_trigger"] = {k: cr[t].get(k) for k in ("state", "reason") if k in cr[t]}
    return {"claude": claude, "codex": codex, "controller": controller}


def changes(old, new):
    """Field-level differences between two dicts: {field: [old, new]}."""
    out = {}
    for k in sorted(set(old) | set(new)):
        if old.get(k) != new.get(k):
            out[k] = [old.get(k), new.get(k)]
    return out


def diff_keyed(kind, old, new, events, at):
    for key, value in new.items():
        if key not in old:
            events.append({"at": at, "type": kind, "id": key, **value})
        elif old[key] != value:
            events.append({"at": at, "type": f"{kind}_update", "id": key, "changes": changes(old[key], value)})
    for key in old:
        if key not in new:
            events.append({"at": at, "type": f"{kind}_gone", "id": key, "last": old[key]})


def read_log_lines(path, cursor):
    """New matching lines since cursor {inode, offset}; a rotated or truncated file starts over."""
    st = os.stat(path)
    inode, offset = cursor.get("inode"), cursor.get("offset", 0)
    if inode != st.st_ino or offset > st.st_size:
        # First run: start at the end, so old history is not replayed as new events.
        offset = st.st_size if inode is None else 0
    lines = []
    with open(path, "rb") as f:
        f.seek(offset)
        data = f.read(4 * 1024 * 1024)
        end = data.rfind(b"\n") + 1
        for raw in data[:end].splitlines():
            line = raw.decode("utf-8", "replace")
            if LOG_PATTERN.search(line):
                lines.append(SECRET_PATTERN.sub("***", line)[:500])
        offset += end
    return lines, {"inode": st.st_ino, "offset": offset}


def append_events(out_dir, events):
    if not events:
        return
    os.makedirs(out_dir, exist_ok=True)
    month = dt.datetime.now(dt.timezone.utc).strftime("%Y-%m")
    with open(os.path.join(out_dir, f"events-{month}.jsonl"), "a", encoding="utf-8") as f:
        for e in events:
            f.write(json.dumps(e, sort_keys=True, default=str) + "\n")
        f.flush()
        os.fsync(f.fileno())


def save_state(out_dir, state):
    os.makedirs(out_dir, exist_ok=True)
    fd, tmp = tempfile.mkstemp(dir=out_dir, prefix=".state-", suffix=".json")
    with os.fdopen(fd, "w", encoding="utf-8") as f:
        json.dump(state, f, sort_keys=True, default=str)
        f.flush()
        os.fsync(f.fileno())
    os.replace(tmp, os.path.join(out_dir, "state.json"))


def load_state(out_dir):
    try:
        return read_json(os.path.join(out_dir, "state.json"))
    except (OSError, ValueError):
        return {}


def tick(cfg, state, at=None, fetch=fetch_json):
    """One pass: returns (events, new_state). Each source fails on its own and says so once."""
    at = at or now_iso()
    events, new = [], dict(state)
    errors = dict(state.get("errors") or {})

    def source(name, fn):
        try:
            value = fn()
            if errors.pop(name, None) is not None:
                events.append({"at": at, "type": "source_recovered", "source": name})
            return value
        except Exception as exc:  # noqa: BLE001 - every source failure is recorded, never fatal
            message = f"{type(exc).__name__}: {exc}"[:300]
            if errors.get(name) != message:
                events.append({"at": at, "type": "source_error", "source": name, "error": message})
            errors[name] = message
            return None

    first = not state.get("started")
    if first:
        events.append({"at": at, "type": "recorder_started"})
        new["started"] = at

    ops = source("claude_journal", lambda: claude_ops(read_json(cfg["claude_journal"])))
    if ops is not None:
        diff_keyed("claude_reset_claim", state.get("claude_ops") or {}, ops, events, at)
        new["claude_ops"] = ops

    cops = source("policy_state", lambda: codex_ops(read_json(cfg["policy_state"])))
    if cops is not None:
        diff_keyed("codex_reset_redemption", state.get("codex_ops") or {}, cops, events, at)
        new["codex_ops"] = cops

    view = source("dashboard", lambda: dashboard_view(fetch(cfg["dashboard"])))
    if view is not None:
        old = state.get("view") or {}
        diff_keyed("claude_account", old.get("claude") or {}, view["claude"], events, at)
        diff_keyed("codex_account", old.get("codex") or {}, view["codex"], events, at)
        if not old.get("controller"):
            events.append({"at": at, "type": "claude_controller", **view["controller"]})
        elif old["controller"] != view["controller"]:
            events.append({"at": at, "type": "claude_controller_update", "changes": changes(old["controller"], view["controller"])})
        new["view"] = view
        hour = at[:13]
        if state.get("snapshot_hour") != hour:
            events.append({"at": at, "type": "usage_snapshot",
                           "claude": {v["label"]: {"status": v["status"], "weekly_left": v["weekly_left"],
                                                   "resets_left": sum(g[1] for g in v["grants"] if isinstance(g[1], int))} for v in view["claude"].values()},
                           "codex": {v["label"]: {"status": v["status"], "weekly_left": v["weekly_left"], "saved_resets": v["saved_resets"]} for v in view["codex"].values()}})
            new["snapshot_hour"] = hour

    if cfg.get("main_log"):
        result = source("main_log", lambda: read_log_lines(cfg["main_log"], state.get("log_cursor") or {}))
        if result is not None:
            lines, cursor = result
            for line in lines:
                events.append({"at": at, "type": "proxy_log", "line": line})
            new["log_cursor"] = cursor

    new["errors"] = errors
    return events, new


def main(argv=None):
    p = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    p.add_argument("command", choices=["run"])
    p.add_argument("--interval", type=float, default=60)
    p.add_argument("--once", action="store_true")
    for key, value in DEFAULTS.items():
        p.add_argument(f"--{key.replace('_', '-')}", default=value)
    args = p.parse_args(argv)
    cfg = {k: getattr(args, k) for k in DEFAULTS}
    state = load_state(cfg["out_dir"])
    while True:
        events, state = tick(cfg, state)
        append_events(cfg["out_dir"], events)
        save_state(cfg["out_dir"], state)
        if args.once:
            return 0
        time.sleep(max(5.0, args.interval))


if __name__ == "__main__":
    sys.exit(main())
