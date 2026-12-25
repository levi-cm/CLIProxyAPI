#!/usr/bin/env bash
# Build the load test and one router binary per commit, all with the same flags.
# usage: test/load/build.sh <output-dir> <commit>...
set -euo pipefail
repo=$(cd "$(dirname "$0")/../.." && pwd)
out=$(mkdir -p "$1" && cd "$1" && pwd); shift
export GOTOOLCHAIN=local
cd "$repo"
./scripts/go-limited.sh build -tags loadtest -trimpath -buildvcs=false -o "$out/loadtest" ./test/load
for commit; do
  sha=$(git rev-parse --short=9 "$commit^{commit}")
  src="$out/src-$sha"
  mkdir "$src"
  git archive "$commit" | tar -x -C "$src"
  printf '{"Replace":{"%s":"%s"}}' "$src/cmd/server/loadtest_profile.go" "$repo/test/load/profile_overlay.go.txt" >"$src/overlay.json"
  (cd "$src" && CGO_ENABLED=1 ./scripts/go-limited.sh build -trimpath -buildvcs=false -overlay overlay.json \
    -ldflags="-X main.Version=loadtest -X main.Commit=$sha" -o "$out/router-$sha" ./cmd/server)
  rm -r "$src"
done
ls -l "$out"
