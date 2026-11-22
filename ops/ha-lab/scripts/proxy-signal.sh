#!/bin/sh
# Sent to the lab pod's shell by kubectl exec.
set -eu
case "$1" in
    KILL|STOP|STALL) required=true ;;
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
elif [ "$1" = STALL ]; then
    printf 'ready\n'
    read -r command
    [ "$command" = stall ]
    trap 'kill -CONT "$pid" 2>/dev/null || true' EXIT HUP INT TERM
    kill -STOP "$pid"
    date +%s%N
    sleep 0.3
    kill -CONT "$pid"
    date +%s%N
    trap - EXIT HUP INT TERM
else
    kill "-$1" "$pid"
fi
