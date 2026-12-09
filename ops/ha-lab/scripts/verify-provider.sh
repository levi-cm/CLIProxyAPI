#!/usr/bin/env bash
set -euo pipefail
# shellcheck source=common.sh
source "$(dirname -- "${BASH_SOURCE[0]}")/common.sh"

check_kubeconfig
pods=()
cleanup() {
    if (( ${#pods[@]} )); then
        k delete pod "${pods[@]}" --ignore-not-found --wait=false
    fi
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

for site in a b; do
    case $site in
        a) ip=$NODE_A_IP ;;
        b) ip=$NODE_B_IP ;;
    esac
    pod="cliproxy-lab-provider-check-$site-$$"
    pods+=("$pod")
    k create -f - <<YAML
apiVersion: v1
kind: Pod
metadata:
  name: $pod
  namespace: cliproxy-lab
spec:
  restartPolicy: Never
  hostNetwork: true
  dnsPolicy: ClusterFirstWithHostNet
  automountServiceAccountToken: false
  nodeSelector:
    cliproxy.lab/site: $site
  containers:
    - name: check
      image: cliproxy-lab/tools:dev
      imagePullPolicy: Never
      command: ["/bin/sh", "-ec"]
      args:
        - |
          nslookup "$FAKE_SERVICE_DNS"
          wget -T 5 -qO- "$FAKE_PROVIDER_URL/v1/models"
YAML
    k wait --for=jsonpath='{.status.phase}'=Succeeded "pod/$pod" --timeout=60s
    k logs "pod/$pod" | python3 -c '
import json
import sys
body = json.loads(sys.stdin.read().splitlines()[-1])
models = {model["id"] for model in body["data"]}
if body["fake_source"] != sys.argv[1] or not {"fake-small", "fake-large", "fake-codex"} <= models:
    raise SystemExit("NodePort did not preserve the expected source IP or return the fixture models")
print(f"Site {sys.argv[2]} resolved the Service and reached the NodePort from {body["fake_source"]}")
' "$ip" "$site"
done
