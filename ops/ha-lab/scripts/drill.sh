#!/usr/bin/env bash
set -euo pipefail
# shellcheck source=common.sh
source "$(dirname -- "${BASH_SOURCE[0]}")/common.sh"

[[ $HA_MODE == enforce ]] || die "Drills require enforce mode."
load_fixtures
check_topology
exec 9>"$TMPDIR/cliproxy-lab-drill.lock"
flock -n 9 || die "Another WP4 drill is running."
export PYTHONDONTWRITEBYTECODE=1
if [[ ${1:-} == fix1 ]]; then
    shift
    exec python3 "$SCRIPTS/fix1-drill.py" "$@"
fi
if [[ ${1:-} == etcd ]]; then
    shift
    exec python3 "$SCRIPTS/drill-etcd.py" "$@"
fi
exec python3 "$SCRIPTS/drill.py" "$@"
