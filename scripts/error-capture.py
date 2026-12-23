#!/usr/bin/env python3
"""Keep a durable, local record of CLIProxyAPI request errors.

The router keeps only 10 error request logs (shared with health-probe 404s),
rotates main.log daily and request logs within minutes, so evidence of rare
failures is gone before anyone looks. This collector runs next to it, read-only,
and appends one JSON line per failure to output/error-capture/events-YYYY-MM.jsonl:

  * request_log  - error-*.log files, plus 2xx request logs whose stream carried
                   an error event (an upstream 400 inside a 200 SSE stream);
  * main_log     - warn/error lines (ownership rejections, upstream failures,
                   4xx/5xx access lines), minus known probe noise;
  * usage        - failed upstream attempts from the account-policy usage journal.

Records hold the serving account per attempt, session/thread ids, statuses,
upstream error codes and messages, and a request *shape* (item counts, whether
encrypted reasoning or previous_response_id was sent). They never hold prompt,
reply, tool or encrypted contents, or credentials.

Commands: run (loop, for the systemd unit), once, report, check.
Linux, Python 3.12+, no third-party packages. `run`/`once` need root because
main.log and the usage journal are root-only.
"""

import argparse
import datetime as dt
import json
import os
from pathlib import Path
import re
import signal
import sys
import time


ROOT = Path(__file__).resolve().parent.parent
LOG_DIR = ROOT / "logs"
USAGE_DIR = ROOT / "account-policy-state"
OUT_DIR = ROOT / "output" / "error-capture"
STATE_FILE = ROOT / "ops-state" / "error-capture" / "state.json"  # durable; .tmp is scratch

MAX_TEXT = 4000
REQUEST_LOG_PREFIXES = ("error-", "v1-", "v1beta-", "api-", "backend-")
STREAM_ERROR_MARKERS = (b'"type":"response.failed"', b'"type":"error"', b"event: error")
NOISE_PATTERNS = (
    re.compile(r'\b404 \|.*"(/claude-code)?/api/hello"'),
    re.compile(r"unsupported models excluded from routable catalog"),
)

# Ordered: the first matching class wins. The first two are the account/session
# family this collector exists for.
CLASSES = (
    ("wrong_account_state", re.compile(
        r"invalid_encrypted_content|encrypted content|could not be (verified|decrypted)|"
        r"organization_id|previous_response_not_found|previous_response_id|"
        r"thinking_signature_invalid|invalid signature in thinking block|"
        r"item with id .{0,80} not found|items are not persisted", re.I)),
    # Intentional refusals: the owner would spend credits (or hit its floor) while the
    # client should restart on another account. Not a regression, so kept apart.
    ("credit_handoff", re.compile(r"account_policy_owner_on_credits|account_policy_owner_credit_floor", re.I)),
    ("account_policy_rejection", re.compile(
        r"unsafe_affinity_unavailable|account_policy_[a-z_]+|owner_mismatch|owner_conflict|"
        r"continuation cannot (move|be routed)|conversation ownership rejected", re.I)),
    # Upstream safety classifiers (e.g. OpenAI cyber_policy), often sent inside a 200 stream.
    ("content_policy", re.compile(
        r"cyber_policy|flagged for possible cybersecurity risk|content_policy_violation|"
        r"invalid_prompt|flagged as potentially violating our usage policy", re.I)),
    ("upstream_overloaded", re.compile(r"overloaded|model_capacity|capacity", re.I)),
    ("rate_limit", re.compile(r"usage_limit_reached|rate_limit|too many requests|\b429\b|model_cooldown", re.I)),
    ("auth", re.compile(r"auth_unavailable|authentication_error|invalid_api_key|unauthori[sz]ed|\b401\b|\b403\b", re.I)),
    ("context", re.compile(r"context_length|context_too_large|maximum context", re.I)),
    ("client_cancel", re.compile(r"\b499\b|context canceled", re.I)),
    # The router could not read the client's request body (upload cut off).
    ("client_upload", re.compile(r"invalid request: unexpected eof", re.I)),
    ("upstream_transport", re.compile(
        r"upstream_transport_error|connection reset|broken pipe|unexpected eof|\beof\b|"
        r"i/o timeout|tls|\b502\b|\b503\b|\b504\b|stream_read_error|without error details", re.I)),
    ("invalid_request", re.compile(r"invalid_request|\b400\b|\b422\b", re.I)),
)
REGRESSION_CLASSES = ("wrong_account_state", "account_policy_rejection")

MAIN_LINE = re.compile(r"^\[(?P<ts>[^\]]+)\] \[(?P<trace>[^\]]*)\] \[(?P<level>[a-z]+)\s*\] \[(?P<src>[^\]]*)\] (?P<msg>.*)$")
KV = re.compile(r'(\w+)=(?:"((?:[^"\\]|\\.)*)"|(\S+))')
GIN = re.compile(r"^(?P<status>\d{3}) \|\s*(?P<latency>\S+) \|\s*(?P<ip>\S+) \| (?P<method>[A-Z]+)\s+\"(?P<path>[^\"]*)\"")
SECTION = re.compile(rb"^=== (.+?) ===\r?$", re.M)
TRACE_IN_NAME = re.compile(r"-([0-9a-f]{8})\.log$")


def now_iso():
    return dt.datetime.now(dt.timezone.utc).isoformat(timespec="seconds")


def clip(text, limit=MAX_TEXT):
    text = str(text)
    return text if len(text) <= limit else text[:limit] + f"...[+{len(text) - limit}]"


def classify(*parts):
    text = " ".join(str(p) for p in parts if p not in (None, ""))
    for name, pattern in CLASSES:
        if pattern.search(text):
            return name
    return "other"


# ---------------------------------------------------------------- output/state

def project_owner():
    st = ROOT.stat()
    return st.st_uid, st.st_gid


def ensure_dir(path):
    """Create missing directories (0700); hand only those to the project owner."""
    missing = [p for p in (path, *path.parents) if not p.exists()]
    path.mkdir(parents=True, exist_ok=True, mode=0o700)
    if os.geteuid() == 0:
        for p in missing:
            try:
                os.chown(p, *project_owner())
            except OSError:
                pass


def append_events(events, out_dir=None):
    if not events:
        return
    out_dir = out_dir or OUT_DIR
    ensure_dir(out_dir)
    by_month = {}
    for event in events:
        by_month.setdefault(event.get("time", now_iso())[:7], []).append(event)
    for month, rows in by_month.items():
        path = out_dir / f"events-{month}.jsonl"
        fd = os.open(path, os.O_WRONLY | os.O_APPEND | os.O_CREAT, 0o600)
        try:
            if os.geteuid() == 0:
                os.fchown(fd, *project_owner())
            os.write(fd, "".join(json.dumps(r, ensure_ascii=False, sort_keys=True) + "\n" for r in rows).encode())
        finally:
            os.close(fd)


def load_state(path=None):
    path = path or STATE_FILE
    try:
        return json.loads(path.read_text())
    except (OSError, ValueError):
        return {}


def save_state(state, path=None):
    path = path or STATE_FILE
    ensure_dir(path.parent)
    tmp = path.with_suffix(".tmp")
    fd = os.open(tmp, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
    with os.fdopen(fd, "w") as f:
        json.dump(state, f)
    os.replace(tmp, path)


# ----------------------------------------------------------- request log parse

def split_sections(data):
    marks = list(SECTION.finditer(data))
    sections = []
    for i, m in enumerate(marks):
        end = marks[i + 1].start() if i + 1 < len(marks) else len(data)
        sections.append((m.group(1).decode("utf-8", "replace"), data[m.end():end]))
    return sections


def header_map(block):
    out = {}
    for line in block.decode("utf-8", "replace").splitlines():
        key, sep, value = line.partition(":")
        if sep and key and " " not in key.strip():
            out.setdefault(key.strip().lower(), value.strip())
    return out


def error_from_json(obj):
    """Return {code,type,message,status?} from an error-ish JSON object."""
    if not isinstance(obj, dict):
        return None
    if obj.get("type") == "response.failed":
        err = (obj.get("response") or {}).get("error") or obj.get("error")
    elif obj.get("type") == "error":
        err = obj.get("error") or obj
    else:
        err = obj.get("error")
    if isinstance(err, str):
        err = {"message": err}
    if not isinstance(err, dict):
        return None
    out = {k: clip(err[k], 1000 if k == "message" else 200) for k in ("code", "type", "message", "param") if err.get(k) not in (None, "")}
    for key in ("status", "status_code"):
        if isinstance(err.get(key), int):
            out["status"] = err[key]
    return out or None


def errors_in_body(block):
    """Error objects in a JSON body or SSE/WebSocket transcript (no other content)."""
    found = []
    text = block.decode("utf-8", "replace")
    for line in text.splitlines():
        line = line.strip()
        if line.startswith("data:"):
            line = line[5:].strip()
        if not line.startswith("{") or '"error"' not in line and '"response.failed"' not in line:
            continue
        # SSE lines may carry a trailing "Error: {...}" copy; take the first object.
        try:
            obj, _ = json.JSONDecoder().raw_decode(line)
        except ValueError:
            continue
        err = error_from_json(obj)
        if err and err not in found:
            found.append(err)
    return found


def status_of(block):
    m = re.search(rb"^(?:HTTP )?Status: (\d{3})", block, re.M)
    return int(m.group(1)) if m else None


def request_shape(body):
    """Counts only: what kind of continuation the client sent."""
    try:
        root = json.loads(body)
    except ValueError:
        return {"parse": "invalid_or_empty", "bytes": len(body.strip())}
    if not isinstance(root, dict):
        return {"parse": "not_object"}
    shape = {"bytes": len(body), "model": root.get("model"), "stream": root.get("stream"), "store": root.get("store")}
    if root.get("previous_response_id"):
        shape["previous_response_id"] = True
    items = root.get("input") if isinstance(root.get("input"), list) else root.get("messages") if isinstance(root.get("messages"), list) else []
    counts = {}
    for item in items:
        if not isinstance(item, dict):
            continue
        kind = item.get("type") or ("message" if item.get("role") else "other")
        counts[kind] = counts.get(kind, 0) + 1
        if kind == "reasoning" and (item.get("encrypted_content") or item.get("encrypted_reasoning")):
            counts["reasoning_encrypted"] = counts.get("reasoning_encrypted", 0) + 1
    shape["items"] = len(items)
    shape["item_types"] = counts
    return {k: v for k, v in shape.items() if v is not None}


def parse_request_log(name, data):
    sections = split_sections(data)
    info, client_headers, shape = {}, {}, None
    attempts, upstream_errors = [], []
    client_status, client_errors = None, []
    for title, block in sections:
        if title == "REQUEST INFO":
            info = header_map(block)
        elif title == "HEADERS":
            client_headers = header_map(block)
        elif title == "REQUEST BODY":
            shape = request_shape(block)
        elif title.startswith("API REQUEST"):
            head = block.split(b"\nBody:", 1)[0]
            h = header_map(head)
            auth = dict(re.findall(r"(\w+)=([^,\s]+)", h.get("auth", "")))
            attempts.append({k: v for k, v in {
                "at": h.get("timestamp"),
                "auth": auth.get("auth_id"),
                "label": auth.get("label"),
                "upstream": h.get("upstream url"),
                "session_id": h.get("session-id") or h.get("session_id"),
                "account_id": h.get("chatgpt-account-id"),
            }.items() if v})
        elif title.startswith("API ERROR RESPONSE") or title.startswith("API RESPONSE"):
            status = status_of(block)
            for err in errors_in_body(block):
                if status and "status" not in err:
                    err = {**err, "http_status": status}
                if err not in upstream_errors:
                    upstream_errors.append(err)
        elif title == "RESPONSE":
            client_status = status_of(block)
            client_errors = errors_in_body(block)
    session = next((client_headers.get(k) for k in ("session_id", "session-id", "x-claude-code-session-id", "conversation_id", "thread-id", "thread_id") if client_headers.get(k)), None)
    if not session:
        session = next((a["session_id"] for a in attempts if a.get("session_id")), None)
    m = TRACE_IN_NAME.search(name)
    visible = bool(client_errors) or (client_status or 0) >= 400
    if not visible and not upstream_errors:
        return None
    auths = [a.get("auth") for a in attempts if a.get("auth")]
    event = {
        "source": "request_log",
        "file": name,
        "trace": m.group(1) if m else None,
        "time": info.get("timestamp") or now_iso(),
        "url": info.get("url"),
        "method": info.get("method"),
        "transport": info.get("downstream transport"),
        "version": info.get("version"),
        "user_agent": clip(client_headers.get("user-agent", ""), 200) or None,
        "session_id": session,
        "client_status": client_status,
        "client_errors": client_errors,
        "visible": visible,
        "attempts": attempts,
        "accounts": sorted(set(auths)),
        "account_switch": len(set(auths)) > 1,
        "upstream_errors": upstream_errors,
        "request": shape,
    }
    event["class"] = classify(json.dumps(client_errors), json.dumps(upstream_errors), client_status if visible else "")
    return {k: v for k, v in event.items() if v not in (None, [], {})}


def scan_request_logs(state, log_dir, settle=1.0):
    seen = state.setdefault("seen_files", {})
    events, present = [], set()
    now = time.time()
    try:
        with os.scandir(log_dir) as it:
            entries = list(it)
    except OSError:
        return events
    for entry in entries:
        name = entry.name
        if not entry.is_file() or not name.endswith(".log") or not name.startswith(REQUEST_LOG_PREFIXES):
            continue
        if "api-hello" in name:
            continue
        present.add(name)
        if name in seen:
            continue
        try:
            st = entry.stat()
        except OSError:
            continue
        if now - st.st_mtime < settle:
            continue  # may still be written
        seen[name] = int(st.st_mtime)
        try:
            with open(entry.path, "rb") as f:
                data = f.read()
        except OSError:
            continue
        if not name.startswith("error-"):
            tail = data.find(b"\n=== API REQUEST")
            if not any(marker in data[max(tail, 0):] for marker in STREAM_ERROR_MARKERS):
                continue
        try:
            event = parse_request_log(name, data)
        except Exception as exc:  # never let one odd file stop the collector
            event = {"source": "request_log", "file": name, "time": now_iso(), "class": "collector_parse_error", "error": clip(repr(exc), 500)}
        if event:
            event["captured_at"] = now_iso()
            events.append(event)
    for name in list(seen):
        if name not in present:
            del seen[name]
    return events


# ------------------------------------------------------------- tailing helpers

def tail_file(state, key, path, directory, glob_prefix):
    """Return complete new lines of a rotating file, following its inode."""
    cur = state.setdefault(key, {})
    lines = []
    try:
        st = path.stat()
    except OSError:
        return lines
    if cur.get("inode") not in (None, st.st_ino):
        # Rotated: finish the old inode if it still exists under another name.
        with os.scandir(directory) as entries:
            for entry in entries:
                if entry.name.startswith(glob_prefix) and entry.inode() == cur["inode"]:
                    lines += read_from(Path(entry.path), cur.get("offset", 0))[0]
                    break
        cur["offset"] = 0
    elif st.st_size < cur.get("offset", 0):
        cur["offset"] = 0  # truncated
    cur["inode"] = st.st_ino
    new, offset = read_from(path, cur.get("offset", 0))
    cur["offset"] = offset
    return lines + new


def read_from(path, offset):
    try:
        with open(path, "rb") as f:
            f.seek(offset)
            data = f.read(64 * 1024 * 1024)
    except OSError:
        return [], offset
    end = data.rfind(b"\n")
    if end < 0:
        return [], offset
    return data[:end].decode("utf-8", "replace").splitlines(), offset + end + 1


def main_log_events(lines):
    events = []
    for line in lines:
        m = MAIN_LINE.match(line)
        if not m or m.group("level") not in ("warn", "warning", "error", "fatal", "panic"):
            continue
        msg = m.group("msg")
        if any(p.search(msg) for p in NOISE_PATTERNS):
            continue
        event = {"source": "main_log", "time": m.group("ts"), "trace": m.group("trace").strip("-") or None,
                 "level": m.group("level"), "src": m.group("src"), "message": clip(msg, 2000)}
        fields = {k: (q if q is not None and q != "" else v) for k, q, v in KV.findall(msg)}
        for key in ("classification", "session_hash", "binding_lookup", "continuation", "model", "trace_id", "provider", "auth_file"):
            if fields.get(key):
                event[key] = fields[key]
        g = GIN.match(msg)
        if g:
            status = int(g.group("status"))
            event.update(status=status, path=g.group("path"), method=g.group("method"), client_ip=g.group("ip"), latency=g.group("latency"), visible=True)
            # Policy refusals are the proxy's only 409s on model routes.
            event["class"] = "account_policy_rejection" if status == 409 else classify(f"{status}")
        elif "classification" in fields:
            # A policy step; the access line shows what the client finally got.
            event["visible"] = False
            event["class"] = "account_policy_rejection"
        else:
            event["class"] = classify(msg)
        events.append({k: v for k, v in event.items() if v is not None})
    return events


def usage_events(lines):
    events = []
    for line in lines:
        try:
            r = json.loads(line)
        except ValueError:
            continue
        if not r.get("failed"):
            continue
        status = r.get("status_code")
        events.append({
            "source": "usage", "time": r.get("requested_at"), "request_id": r.get("request_id"),
            "provider": r.get("provider"), "account": r.get("credential_id"), "model": r.get("model"),
            "status": status, "latency_ms": round(r.get("latency_ms") or 0),
            "class": classify(f"{status}") if status not in (0, None) else "upstream_transport",
        })
    return events


# -------------------------------------------------------------------- commands

def collect_once(state, log_dir=None, usage_dir=None):
    log_dir = Path(log_dir or LOG_DIR)
    usage_dir = Path(usage_dir or USAGE_DIR)
    events = scan_request_logs(state, log_dir)
    events += main_log_events(tail_file(state, "main_log", log_dir / "main.log", log_dir, "main"))
    if "usage" not in state:
        # First run: keep the failures the rotated journals still remember.
        for name in ("usage.2.jsonl", "usage.1.jsonl"):
            events += usage_events(read_from(usage_dir / name, 0)[0])
    events += usage_events(tail_file(state, "usage", usage_dir / "usage.jsonl", usage_dir, "usage"))
    for e in events:
        e.setdefault("captured_at", now_iso())
    return events


def cmd_run(args):
    stop = []
    signal.signal(signal.SIGTERM, lambda *_: stop.append(1))
    signal.signal(signal.SIGINT, lambda *_: stop.append(1))
    state = load_state()
    last_save = 0.0
    while not stop:
        try:
            events = collect_once(state)
            append_events(events)
            if events or time.time() - last_save > 30:
                save_state(state)
                last_save = time.time()
        except Exception as exc:  # keep running; report on stderr (journal)
            print(f"error-capture: {exc!r}", file=sys.stderr, flush=True)
        time.sleep(args.interval)
    save_state(state)


def cmd_once(args):
    state = load_state()
    events = collect_once(state)
    append_events(events)
    save_state(state)
    print(f"captured {len(events)} events")


def read_events(since=None, out_dir=None):
    out_dir = Path(out_dir or OUT_DIR)
    rows = []
    for path in sorted(out_dir.glob("events-*.jsonl")):
        with open(path) as f:
            for line in f:
                try:
                    e = json.loads(line)
                except ValueError:
                    continue
                if since and norm_time(e.get("time")) < since:
                    continue
                rows.append(e)
    return rows


def norm_time(value):
    """ISO or 'YYYY-MM-DD HH:MM:SS' (local) -> aware UTC ISO string for comparisons."""
    if not value:
        return ""
    try:
        t = dt.datetime.fromisoformat(str(value).replace("Z", "+00:00")[:32])
    except ValueError:
        return str(value)
    if t.tzinfo is None:
        t = t.astimezone()
    return t.astimezone(dt.timezone.utc).isoformat(timespec="seconds")


def parse_since(text):
    if not text:
        return None
    if re.fullmatch(r"\d+[hd]", text):
        delta = dt.timedelta(hours=int(text[:-1])) if text.endswith("h") else dt.timedelta(days=int(text[:-1]))
        return (dt.datetime.now(dt.timezone.utc) - delta).isoformat(timespec="seconds")
    return norm_time(text)


def cmd_report(args):
    rows = read_events(parse_since(args.since))
    if not rows:
        print("no events")
        return
    table = {}
    for e in rows:
        day = norm_time(e.get("time"))[:10]
        account = e.get("account") or ",".join(e.get("accounts", [])) or e.get("auth_file") or "-"
        key = (day, e.get("class"), e.get("source"), account)
        table[key] = table.get(key, 0) + 1
    print(f"{'day':10}  {'class':26} {'source':11} {'count':>5}  account")
    for (day, cls, src, account), n in sorted(table.items()):
        print(f"{day:10}  {cls:26} {src:11} {n:>5}  {account}")
    focus = [e for e in rows if e.get("class") in REGRESSION_CLASSES and e.get("source") == "request_log"]
    if focus:
        print("\naccount/session errors seen by request logs (newest last):")
        for e in focus[-args.samples:]:
            errs = e.get("client_errors") or e.get("upstream_errors") or []
            msg = "; ".join(f"{x.get('code') or x.get('type')}: {x.get('message', '')[:160]}" for x in errs[:2])
            print(f"- {e.get('time')} trace={e.get('trace')} visible={e.get('visible')} accounts={e.get('accounts')} "
                  f"session={e.get('session_id')} shape={json.dumps(e.get('request', {}).get('item_types'))}\n    {msg}")


def cmd_check(args):
    since = parse_since(args.since)
    hits = [e for e in read_events(since)
            if e.get("class") in REGRESSION_CLASSES and (e.get("visible") or args.include_internal)]
    for e in hits:
        print(json.dumps(e, ensure_ascii=False, sort_keys=True)[:600])
    print(f"{len(hits)} client-visible account/session errors since {since}")
    return 1 if hits else 0


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    sub = parser.add_subparsers(dest="cmd", required=True)
    run = sub.add_parser("run", help="collect continuously (systemd unit)")
    run.add_argument("--interval", type=float, default=1.0)
    sub.add_parser("once", help="collect one pass")
    rep = sub.add_parser("report", help="summarize captured events")
    rep.add_argument("--since", help="ISO time or e.g. 24h / 7d")
    rep.add_argument("--samples", type=int, default=15)
    chk = sub.add_parser("check", help="exit 1 if account/session errors occurred (regression gate)")
    chk.add_argument("--since", required=True, help="ISO time or e.g. 24h / 7d")
    chk.add_argument("--include-internal", action="store_true", help="also count rejections the client never saw")
    args = parser.parse_args(argv)
    if args.cmd == "run":
        return cmd_run(args)
    if args.cmd == "once":
        return cmd_once(args)
    if args.cmd == "report":
        return cmd_report(args)
    return cmd_check(args)


if __name__ == "__main__":
    sys.exit(main() or 0)
