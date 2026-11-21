#!/usr/bin/env bash
set -euo pipefail
# shellcheck source=common.sh
source "$(dirname -- "${BASH_SOURCE[0]}")/common.sh"

[[ $# == 0 ]] || die "Usage: $0"
check_topology
config=$(mktemp "$TMPDIR/cliproxy-lab-forwarder.XXXXXX.json")
trap 'rm -f -- "$config"' EXIT
cat > "$config" <<JSON
{
  "listen": "127.0.0.1:28317",
  "backends": [
    {"name": "a", "base_url": "http://$NODE_A_IP:8317", "readyz_url": "http://$NODE_A_IP:8317/readyz"},
    {"name": "b", "base_url": "http://$NODE_B_IP:8317", "readyz_url": "http://$NODE_B_IP:8317/readyz"}
  ],
  "hold_max": "10s",
  "probe_interval": "250ms",
  "probe_interval_holding": "100ms",
  "probe_timeout": "200ms"
}
JSON
if [[ -x $LAB/.tools/bin/cliproxy-failover ]]; then
    "$LAB/.tools/bin/cliproxy-failover" --config "$config"
else
    chmod 644 "$config"
    docker run --rm --pull=never --network host --cap-drop ALL --security-opt no-new-privileges \
        --name cliproxy-lab-forwarder --label cliproxy.lab/owned=true \
        --mount "type=bind,source=$config,target=/etc/cliproxy-failover.json,readonly" \
        cliproxy-lab/tools:dev /usr/local/bin/cliproxy-failover --config /etc/cliproxy-failover.json
fi
