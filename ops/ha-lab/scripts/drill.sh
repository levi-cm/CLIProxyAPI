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
case ${1:-} in
    fix1) shift; exec python3 "$SCRIPTS/fix1-drill.py" "$@" ;;
    etcd) shift; exec python3 "$SCRIPTS/drill-etcd.py" "$@" ;;
    continuity) shift; exec python3 "$SCRIPTS/drill-continuity.py" "$@" ;;
    restart) shift; exec python3 "$SCRIPTS/drill-restart.py" "$@" ;;
    # The drill lock (fd 9) stays held for the whole soak because exec keeps it open.
    soak) shift; exec python3 "$SCRIPTS/soak.py" "$@" ;;
esac
exec python3 "$SCRIPTS/drill.py" "$@"
