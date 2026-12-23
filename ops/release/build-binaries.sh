#!/usr/bin/env bash
# Builds the four deploy-service binaries (linux/amd64) reproducibly and prints their sha256 values.
# Needs only Go (run it in a golang container on a machine without it). Usage: build-binaries.sh [-h] <output-dir>
set -euo pipefail
usage="usage: ${0##*/} [-h] <output-dir>"
if [[ ${1:-} == -h ]]; then echo "$usage"; exit 0; fi
[[ $# == 1 ]] || { echo "$usage" >&2; exit 2; }
bins=(union-deploy-api union-deploy-helper union-healthd union-signer)
mkdir -p "$1"
out=$(cd "$1" && pwd)
root=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)
cd "$root/deploy"
# Exactly the toolchain go.mod names, whatever Go this machine has: the binaries' sha256 values depend on it.
toolchain=$(sed -n 's/^toolchain //p' go.mod)
[[ $toolchain =~ ^go[0-9]+\.[0-9]+\.[0-9]+$ ]] || { echo "go.mod names no exact toolchain" >&2; exit 1; }
export GOTOOLCHAIN=$toolchain
for b in "${bins[@]}"; do
  # No cgo, no build id, no VCS stamp, no local paths: the same source builds the same bytes anywhere.
  CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -buildvcs=false -ldflags='-s -w -buildid=' -o "$out/$b" "./cmd/$b"
done
cd "$out" && sha256sum "${bins[@]}" | tee SHA256SUMS
