#!/usr/bin/env bash
set -euo pipefail
# shellcheck source=common.sh
source "$(dirname -- "${BASH_SOURCE[0]}")/common.sh"
load_fixtures
exec python3 "$SCRIPTS/traffic.py" "$@"
