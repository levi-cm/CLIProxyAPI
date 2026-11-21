#!/usr/bin/env bash
set -euo pipefail
# shellcheck source=common.sh
source "$(dirname -- "${BASH_SOURCE[0]}")/common.sh"

fake_only=false
dry_run=false
for arg in "$@"; do
    case $arg in
        --fake-only) fake_only=true ;;
        --dry-run) dry_run=true ;;
        *) die "Usage: $0 [--fake-only] [--dry-run]" ;;
    esac
done
check_topology
k get namespace cliproxy-lab -o name >/dev/null

apply=(apply --server-side --field-manager=cliproxy-lab-wp4 -f -)
if "$dry_run"; then apply+=(--dry-run=server); fi
templates="$REPO/deploy/kubernetes/lab"
render "$templates/fakeprovider.yaml.tmpl" | k "${apply[@]}"
if ! "$fake_only"; then
    new_fixtures
    load_fixtures
    k create secret generic cliproxy-ha-agent --dry-run=client -o yaml \
        --from-file="ca.crt=$ETCD_CA" --from-file="client.crt=$ETCD_CLIENT_CERT" \
        --from-file="client.key=$ETCD_CLIENT_KEY" --from-file="admin-token=$LAB_FIXTURES/admin-token" |
        k "${apply[@]}"
    for site in a b; do
        render "$templates/proxy.yaml.tmpl" "$site" | k "${apply[@]}"
    done
fi

if ! "$dry_run"; then
    k rollout status deployment/fakeprovider --timeout=120s
    "$SCRIPTS/verify-provider.sh"
    if ! "$fake_only"; then
        for site in a b; do
            k rollout status "deployment/cliproxy-$site" --timeout=120s
        done
    fi
fi
