#!/usr/bin/env bash
set -euo pipefail
# shellcheck source=common.sh
source "$(dirname -- "${BASH_SOURCE[0]}")/common.sh"

load_fixtures
PYTHONDONTWRITEBYTECODE=1 PYTHONPATH="$SCRIPTS" python3 - <<'PY'
import json
import os
from traffic import FORWARDER, http, load_request

key = os.environ["LAB_CLIENT_KEY"]
status, raw = http(FORWARDER + "/v1/models", key=key, timeout=13)
if status != 200 or not {"lab-small", "lab-large"} <= {m["id"] for m in json.loads(raw)["data"]}:
    raise SystemExit(f"Expected both fixture aliases from /v1/models, HTTP {status}")
status, raw = http(FORWARDER + "/v1/responses", key=key, timeout=13, data={
    "model": "lab-small", "input": "fixture", "stream": True,
})
events = [json.loads(line[6:]) for line in raw.splitlines()
          if line.startswith(b"data: ") and line != b"data: [DONE]"]
if status != 200 or not any(e.get("type") == "response.output_text.delta" for e in events) or not any(
    e.get("type") == "response.completed" and e["response"]["status"] == "completed" for e in events
):
    raise SystemExit(f"Expected text deltas and a completed /v1/responses stream, HTTP {status}")
request = load_request()
if request["status"] != 200 or not request["backend"]:
    raise SystemExit("Unable to identify the serving backend from the fixture response")
print(f"Fixture aliases, Responses SSE and backend attribution passed through site {request['backend']}.")
PY
