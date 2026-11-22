#!/usr/bin/env bash
set -euo pipefail
# shellcheck source=common.sh
source "$(dirname -- "${BASH_SOURCE[0]}")/common.sh"

[[ $# == 1 ]] || die "Usage: $0 {pause|unpause|disconnect|reconnect}"
check_network
container=$NODE_A_CONTAINER
lab_container "$container"
read -r running paused < <(docker container inspect -f '{{.State.Running}} {{.State.Paused}}' "$container")
ip=$(node_bridge_ip "$container")
[[ $running == true && ( -z $ip || $ip == "$NODE_A_IP" ) ]] || die "Unexpected lab node state."
case $1 in
    pause) [[ $paused == false && $ip == "$NODE_A_IP" ]]; docker pause "$container" >/dev/null ;;
    unpause) if [[ $paused == true ]]; then docker unpause "$container" >/dev/null; fi ;;
    disconnect)
        [[ $paused == false && $ip == "$NODE_A_IP" ]]
        docker network disconnect "$LAB_NETWORK" "$container"
        ;;
    reconnect)
        [[ $paused == false ]]
        if [[ -z $ip ]]; then
            docker network connect --ip "$NODE_A_IP" "$LAB_NETWORK" "$container"
            [[ $(node_bridge_ip "$container") == "$NODE_A_IP" ]]
            # Replacing the Docker interface drops flannel's overlay routes.
            # Reinitialize the lab node after measuring recovery so a fresh
            # sidecar can resolve the etcd headless Services again.
            docker restart --timeout 10 "$container" >/dev/null
            [[ $(node_bridge_ip "$container") == "$NODE_A_IP" ]]
        fi
        ;;
    *) die "Usage: $0 {pause|unpause|disconnect|reconnect}" ;;
esac
