#!/usr/bin/env bash
set -euo pipefail
# shellcheck source=common.sh
source "$(dirname -- "${BASH_SOURCE[0]}")/common.sh"

check_kubeconfig
case "${1:-}" in
    '') k delete deployment cliproxy-a cliproxy-b --ignore-not-found --timeout=120s
        k delete configmap cliproxy-proxy-a cliproxy-proxy-b cliproxy-agent-a cliproxy-agent-b --ignore-not-found
        k delete secret cliproxy-ha-agent --ignore-not-found
        ;;
    --fake-only) [[ $# == 1 ]] || die "Usage: $0 [--fake-only]" ;;
    *) die "Usage: $0 [--fake-only]" ;;
esac
k delete deployment fakeprovider --ignore-not-found --timeout=120s
k delete service fakeprovider --ignore-not-found
