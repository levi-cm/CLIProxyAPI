#!/usr/bin/env bash
set -euo pipefail
# shellcheck source=common.sh
source "$(dirname -- "${BASH_SOURCE[0]}")/common.sh"

cd "$REPO"
export DOCKER_BUILDKIT=1
check_topology

case "${1:-}" in
    --fake-only)
        [[ $# == 1 ]] || die "Usage: $0 [--fake-only]"
        docker build --target fake-only -f ops/ha-lab/Dockerfile -t cliproxy-lab/tools:dev .
        "$LAB/.tools/bin/k3d" image import -c cliproxy-lab cliproxy-lab/tools:dev
        pin_images cliproxy-lab/tools:dev
        ;;
    '')
        [[ -f ha/go.mod && -f ops/ha-lab/forwarder/go.mod ]] ||
            die "Agent and forwarder modules are required for a full build. Use --fake-only for WP4."
        docker build -f deploy/kubernetes/Dockerfile.ha -t cliproxy-lab/proxy-ha:dev \
            --build-arg "VERSION=${VERSION:-dev}" \
            --build-arg "COMMIT=$(git rev-parse HEAD)" \
            --build-arg "BUILD_DATE=$(date -u +%Y-%m-%dT%H:%M:%SZ)" .
        docker build -f ops/ha-lab/Dockerfile -t cliproxy-lab/tools:dev .
        "$LAB/.tools/bin/k3d" image import -c cliproxy-lab cliproxy-lab/proxy-ha:dev cliproxy-lab/tools:dev
        pin_images cliproxy-lab/proxy-ha:dev cliproxy-lab/tools:dev
        ;;
    --pin-only)
        # Re-pin after a manual import or a node recreation.
        pin_images cliproxy-lab/proxy-ha:dev cliproxy-lab/tools:dev
        ;;
    *) die "Usage: $0 [--fake-only|--pin-only]" ;;
esac
