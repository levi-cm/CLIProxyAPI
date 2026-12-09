#!/usr/bin/env bash
set -euo pipefail

SCRIPTS=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd -P)
REPO=$(cd -- "$SCRIPTS/../../.." && pwd -P)
LAB=$(realpath -- "${LAB:-/DATA/AppData/cliproxy-k8s-lab}")
export LAB SCRIPTS REPO
export PATH="$LAB/.tools/go/bin:$LAB/.tools/bin:$PATH"
export GOTOOLCHAIN=local TMPDIR="$LAB/.tmp" GOCACHE="$LAB/.cache/go-build" GOMODCACHE="$LAB/.cache/gomod" GOFLAGS=-mod=mod
export DOCKER_HOST=unix:///var/run/docker.sock DOCKER_CONFIG="$TMPDIR/docker-wp4"
unset DOCKER_CONTEXT BASH_ENV
umask 077

die() { printf '%s\n' "$*" >&2; exit 1; }

[[ -f $LAB/lab.env ]] || die "Fill in $LAB/lab.env using deploy/kubernetes/lab/lab.env.example."
set -a
# shellcheck disable=SC1091
source "$LAB/lab.env"
set +a

[[ $LAB_KUBE_CONTEXT == k3d-cliproxy-lab && $LAB_KUBE_SERVER =~ ^https://127\.0\.0\.1:[0-9]+$ ]] ||
    die "Expected the loopback API for k3d-cliproxy-lab."
[[ $LAB_NETWORK == k3d-cliproxy-lab && $HA_MODE =~ ^(enforce|observe)$ ]] ||
    die "Invalid lab bridge or HA mode."
for value in "$NODE_A_CONTAINER" "$NODE_B_CONTAINER" "$FAKE_NODE_CONTAINER"; do
    [[ $value =~ ^k3d-cliproxy-lab-[a-z0-9-]+$ ]] || die "Invalid k3d lab container name."
done
for value in "$NODE_A" "$NODE_B" "$FAKE_NODE"; do
    [[ $value =~ ^(cliproxy-lab-|k3d-cliproxy-lab-)[a-z0-9-]+$ ]] || die "Invalid lab node name."
done
for pair in "a:$ETCD_A_POD_URL" "b:$ETCD_B_POD_URL" "w:$ETCD_W_POD_URL"; do
    [[ $pair =~ ^([abw]):https://etcd-([abw])\.cliproxy-lab\.svc\.[a-z0-9.-]+:2379$ &&
        ${BASH_REMATCH[1]} == "${BASH_REMATCH[2]}" ]] || die "Invalid lab etcd service URL."
done
[[ $FAKE_SERVICE_DNS =~ ^fakeprovider\.cliproxy-lab\.svc\.[a-z0-9.-]+$ ]] || die "Invalid fixture service DNS."
if ! [[ $FAKE_NODE_PORT =~ ^3[0-2][0-9]{3}$ ]] || (( FAKE_NODE_PORT > 32767 )); then
    die "Invalid fixture NodePort."
fi
[[ $ETCD_HOST_ENDPOINTS =~ ^https://127\.0\.0\.1:[0-9]+(,https://127\.0\.0\.1:[0-9]+){2}$ ]] ||
    die "Expected three loopback etcd endpoints."
[[ $(realpath -- "$LAB_KUBECONFIG") == "$LAB/"* ]] || die "Kubeconfig must be under the lab."
for file in "$ETCD_CA" "$ETCD_CLIENT_CERT" "$ETCD_CLIENT_KEY"; do
    [[ -f $file && $(realpath -- "$file") == "$LAB/pki/"* ]] || die "Expected fixture PKI under the lab."
done
[[ $(realpath -m -- "$LAB_FIXTURES") == "$LAB/.secrets/"* ]] || die "Fixture directory must be under the lab."
python3 - "$LAB_SUBNET" "$NODE_A_IP" "$NODE_B_IP" "$FAKE_NODE_IP" <<'PY'
from ipaddress import IPv4Address, IPv4Network
import sys

loopback_free_private = tuple(IPv4Network(cidr) for cidr in ("10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16"))
subnet = IPv4Network(sys.argv[1])
ips = set(map(IPv4Address, sys.argv[2:]))
if len(ips) != 3 or not any(subnet.subnet_of(net) for net in loopback_free_private) or not all(ip in subnet for ip in ips):
    sys.exit("Expected three distinct node IPs on a private Docker lab subnet.")
PY
mkdir -p "$TMPDIR" "$GOCACHE" "$GOMODCACHE" "$DOCKER_CONFIG"
export FAKE_PROVIDER_URL="http://$FAKE_NODE_IP:$FAKE_NODE_PORT"

k() {
    "$LAB/.tools/bin/kubectl" --kubeconfig "$LAB_KUBECONFIG" --context "$LAB_KUBE_CONTEXT" -n cliproxy-lab "$@"
}

check_kubeconfig() {
    [[ $(k config view --minify -o jsonpath='{.clusters[0].cluster.server}') == "$LAB_KUBE_SERVER" ]] ||
        die "Kubeconfig does not point to the loopback lab API."
}

lab_container() {
    [[ $1 =~ ^(k3d-cliproxy-lab-|cliproxy-lab-)[a-z0-9-]+$ ]] || die "Refusing non-lab container."
    [[ $(docker container inspect -f '{{.Name}} {{index .Config.Labels "k3d.cluster"}}' "$1") == "/$1 cliproxy-lab" ]] ||
        die "Container $1 is not owned by the k3d lab."
}

check_network() {
    [[ $(docker network inspect -f '{{.Name}} {{index .Labels "cliproxy.lab/owned"}} {{(index .IPAM.Config 0).Subnet}}' "$LAB_NETWORK") == \
        "$LAB_NETWORK true $LAB_SUBNET" ]] || die "Unexpected Docker lab network."
}

node_bridge_ip() {
    lab_container "$1"
    docker container inspect -f "{{with index .NetworkSettings.Networks \"$LAB_NETWORK\"}}{{.IPAddress}}{{end}}" "$1"
}

check_topology() {
    check_kubeconfig
    check_network
    local site name container ip actual
    for site in a b fake; do
        case $site in
            a) name=$NODE_A container=$NODE_A_CONTAINER ip=$NODE_A_IP ;;
            b) name=$NODE_B container=$NODE_B_CONTAINER ip=$NODE_B_IP ;;
            fake) name=$FAKE_NODE container=$FAKE_NODE_CONTAINER ip=$FAKE_NODE_IP ;;
        esac
        [[ $(node_bridge_ip "$container") == "$ip" ]] ||
            die "Docker address for $container differs from lab.env."
        actual=$(k get "node/$name" -o jsonpath='{.status.addresses[?(@.type=="InternalIP")].address}')
        [[ $actual == "$ip" ]] || die "Unexpected Kubernetes address for $name."
        if [[ $site != fake ]]; then
            [[ $(k get nodes -l "cliproxy.lab/site=$site" -o name) == "node/$name" ]] ||
                die "Expected exactly one lab node labelled site=$site."
        fi
    done
}

# Kubelet image GC and the eviction manager's image reclaim skip images that
# CRI reports as pinned. Pin the imported lab images (pull policy Never) and the
# sandbox image on every node, so disk pressure cannot delete them.
pin_images() {
    local node ref sandbox pinned
    for node in "$NODE_A_CONTAINER" "$NODE_B_CONTAINER" "$FAKE_NODE_CONTAINER"; do
        lab_container "$node"
        sandbox=$(docker exec "$node" sed -n 's/^ *sandbox = "\(.*\)"$/\1/p' \
            /var/lib/rancher/k3s/agent/etc/containerd/config.toml)
        [[ $sandbox == */* ]] || sandbox=library/$sandbox
        for ref in "$@" "$sandbox"; do
            [[ $ref == docker.io/* ]] || ref=docker.io/$ref
            docker exec "$node" ctr -n k8s.io images label "$ref" io.cri-containerd.pinned=pinned >/dev/null
            pinned=$(docker exec "$node" crictl inspecti -o go-template --template '{{.status.pinned}}' "$ref")
            [[ $pinned == true ]] || die "Image $ref is not pinned on $node."
            echo "pinned $ref on $node"
        done
    done
}

load_fixtures() {
    LAB_CLIENT_KEY=$(<"$LAB_FIXTURES/client-key")
    LAB_PROVIDER_KEY=$(<"$LAB_FIXTURES/provider-key")
    [[ $LAB_CLIENT_KEY =~ ^lab-[a-f0-9]{48}$ && $LAB_PROVIDER_KEY =~ ^lab-[a-f0-9]{48}$ ]] ||
        die "Invalid generated lab API keys."
    export LAB_CLIENT_KEY LAB_PROVIDER_KEY
    # The Codex fixture keys exist after the first deploy with the two-key template.
    local n value
    for n in 1 2; do
        [[ -e $LAB_FIXTURES/codex-key-$n ]] || continue
        value=$(<"$LAB_FIXTURES/codex-key-$n")
        [[ $value =~ ^lab-[a-f0-9]{48}$ ]] || die "Invalid generated Codex fixture key."
        export "LAB_CODEX_KEY_$n=$value"
    done
}

new_fixtures() (
    mkdir -p "$LAB_FIXTURES"
    chmod 700 "$LAB_FIXTURES"
    flock 9
    for kind in client-key provider-key admin-token codex-key-1 codex-key-2; do
        file="$LAB_FIXTURES/$kind"
        if [[ ! -e $file ]]; then
            tmp=$(mktemp "$LAB_FIXTURES/.key.XXXXXX")
            key=$(openssl rand -hex 24)
            printf 'lab-%s\n' "$key" > "$tmp"
            mv -- "$tmp" "$file"
        fi
    done
) 9>"$TMPDIR/wp4-fixtures.lock"

render() {
    python3 - "$1" "${2:-}" <<'PY'
from pathlib import Path
from string import Template
import os
import sys

print(Template(Path(sys.argv[1]).read_text()).substitute(os.environ, SITE=sys.argv[2]), end="")
PY
}
