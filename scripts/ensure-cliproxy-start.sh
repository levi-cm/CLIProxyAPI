#!/usr/bin/env bash
# Ensure the production CLIProxyAPI container is running, attached to its
# network and serving after boot. Docker can start before the Tailscale and
# LAN addresses used by the published ports exist; in that case the container
# stays exited (or starts without a network) and is never retried. This script
# waits for every bound host address, starts the existing container if needed,
# restores the network attachment if needed, then verifies /healthz and an
# authenticated /v1/models through each published address.
#
# It never recreates the container, changes its image/config or touches files
# under operations ownership. If an idle-deploy controller is active it leaves
# the container alone.
set -euo pipefail

CONTAINER="cli-proxy-api"
PROJECT_DIR="/DATA/AppData/CLIProxyAPI"
LOCK_DIR="${PROJECT_DIR}/ops-state/idle-deploy"
PORT="8317"
MAX_IP_WAIT="${CLIPROXY_ENSURE_MAX_IP_WAIT:-240}"
MAX_READY_WAIT="${CLIPROXY_ENSURE_MAX_READY_WAIT:-60}"

log() {
	printf '[ensure-cliproxy-start] %s\n' "$*"
}

controller_active() {
	if systemctl list-units --state=active --no-legend --plain \
		'cliproxy-idle-deploy-*' 'cliproxy-idle-watchdog-*' 2>/dev/null | grep -q .; then
		return 0
	fi
	if [[ -e "${LOCK_DIR}/watcher.lock" ]] && ! flock -n "${LOCK_DIR}/watcher.lock" true; then
		return 0
	fi
	return 1
}

if controller_active; then
	log "deployment controller active; leaving container untouched"
	exit 0
fi

for bin in docker ip curl; do
	if ! command -v "$bin" >/dev/null 2>&1; then
		log "missing required tool: $bin"
		exit 1
	fi
done

if ! docker inspect "$CONTAINER" >/dev/null 2>&1; then
	log "container $CONTAINER does not exist; nothing to do"
	exit 0
fi

mapfile -t HOST_IPS < <(
	docker inspect --format '{{range $k, $v := .HostConfig.PortBindings}}{{range $v}}{{.HostIp}} {{.HostPort}}{{"\n"}}{{end}}{{end}}' "$CONTAINER" |
		awk '$2 == "'"$PORT"'" && $1 != "" && $1 != "0.0.0.0" && $1 != "::" {print $1}' |
		sort -u
)
NETWORK="$(docker inspect --format '{{.HostConfig.NetworkMode}}' "$CONTAINER")"

if ((${#HOST_IPS[@]} == 0)); then
	log "no explicit IPv4 host bindings for port $PORT; using loopback"
	HOST_IPS=("127.0.0.1")
fi

wait_for_host_addresses() {
	local deadline=$((SECONDS + MAX_IP_WAIT))
	local ip
	local -a missing
	while :; do
		missing=()
		for ip in "${HOST_IPS[@]}"; do
			if ! ip -4 -o addr show | awk '{print $4}' | cut -d/ -f1 | grep -qxF "$ip"; then
				missing+=("$ip")
			fi
		done
		if ((${#missing[@]} == 0)); then
			return 0
		fi
		if ((SECONDS >= deadline)); then
			log "timed out waiting for host addresses: ${missing[*]}"
			return 1
		fi
		log "waiting for host addresses: ${missing[*]}"
		sleep 2
	done
}

wait_for_host_addresses

if controller_active; then
	log "deployment controller became active; leaving container untouched"
	exit 0
fi

if [[ "$(docker inspect --format '{{.State.Running}}' "$CONTAINER")" != "true" ]]; then
	log "starting container $CONTAINER"
	docker start "$CONTAINER" >/dev/null
fi

if [[ -n "$NETWORK" && "$NETWORK" != "host" && "$NETWORK" != "none" && "$NETWORK" != container:* ]]; then
	NETWORKS="$(docker inspect --format '{{range $k, $v := .NetworkSettings.Networks}}{{$k}} {{end}}' "$CONTAINER")"
	if ! tr ' ' '\n' <<<"$NETWORKS" | grep -qxF "$NETWORK"; then
		log "connecting container to network $NETWORK"
		docker network connect "$NETWORK" "$CONTAINER"
	fi
fi

API_KEY=""
if [[ -f "${PROJECT_DIR}/.env" ]]; then
	API_KEY="$(sed -n 's/^CLI_PROXY_API_KEY=//p' "${PROJECT_DIR}/.env" | tail -n1 | sed -e 's/^"//' -e 's/"$//' -e "s/^'//" -e "s/'$//")"
fi

ready() {
	local ip
	if [[ "$(docker inspect --format '{{.State.Running}}' "$CONTAINER")" != "true" ]]; then
		return 1
	fi
	for ip in "${HOST_IPS[@]}"; do
		if ! curl -fsS -m 3 -o /dev/null "http://${ip}:${PORT}/healthz"; then
			return 1
		fi
		if [[ -n "$API_KEY" ]]; then
			if ! curl -fsS -m 5 -o /dev/null -H "Authorization: Bearer ${API_KEY}" \
				"http://${ip}:${PORT}/v1/models"; then
				return 1
			fi
		fi
	done
	return 0
}

deadline=$((SECONDS + MAX_READY_WAIT))
until ready; do
	if ((SECONDS >= deadline)); then
		log "container $CONTAINER did not become ready in time"
		exit 1
	fi
	sleep 2
done

log "container $CONTAINER is running and serving on: ${HOST_IPS[*]}"
