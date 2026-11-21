#!/bin/sh
# Sent to the lab pod's shell by kubectl exec.
set -eu
case "$1" in
    KILL|STOP) required=true ;;
    CONT) required=false ;;
    *) exit 2 ;;
esac
pid=
for process in /proc/[0-9]*; do
    if [ "$(readlink "$process/exe" 2>/dev/null || true)" = /CLIProxyAPI/CLIProxyAPI ]; then
        [ -z "$pid" ] || exit 1
        pid=${process##*/}
    fi
done
if [ -z "$pid" ]; then
    [ "$required" = false ]
else
    kill "-$1" "$pid"
fi
