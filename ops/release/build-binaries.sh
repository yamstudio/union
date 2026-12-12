#!/usr/bin/env bash
# Builds the four deploy-service binaries for one architecture, reproducibly, and prints the sha256 lines converge requires.
# Needs only Go (run it in a golang container on a machine without it). Usage: build-binaries.sh [-a arm64|amd64] <output-dir>
set -euo pipefail
arch=arm64
while getopts ha: o; do
  case $o in
    a) arch=$OPTARG ;;
    h) echo "usage: ${0##*/} [-h] [-a arm64|amd64] <output-dir>   build union-deploy-api, union-deploy-helper, union-healthd, union-signer"; exit 0 ;;
    *) exit 2 ;;
  esac
done
shift $((OPTIND - 1))
[[ $# == 1 ]] || { echo "usage: ${0##*/} [-h] [-a arm64|amd64] <output-dir>" >&2; exit 2; }
[[ $arch == arm64 || $arch == amd64 ]] || { echo "architecture must be arm64 or amd64" >&2; exit 2; }
out=$1
mkdir -p "$out"
root=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)
cd "$root/deploy"
# Exactly the toolchain go.mod names, whatever Go this machine has: the binaries' sha256 values depend on it.
toolchain=$(sed -n 's/^toolchain //p' go.mod)
[[ $toolchain =~ ^go[0-9]+\.[0-9]+\.[0-9]+$ ]] || { echo "go.mod names no exact toolchain" >&2; exit 1; }
export GOTOOLCHAIN=$toolchain
for b in union-deploy-api union-deploy-helper union-healthd union-signer; do
  # No cgo, no build id, no VCS stamp, no local paths: the same source builds the same bytes anywhere.
  CGO_ENABLED=0 GOOS=linux GOARCH=$arch go build -trimpath -buildvcs=false -ldflags='-s -w -buildid=' -o "$out/$b" "./cmd/$b"
done
(cd "$out" && sha256sum union-deploy-api union-deploy-helper union-healthd union-signer > SHA256SUMS)
sum() { grep " $1\$" "$out/SHA256SUMS" | cut -d' ' -f1; }
echo "UNION_DEPLOY_SHA256_API=$(sum union-deploy-api)"
echo "UNION_DEPLOY_SHA256_HELPER=$(sum union-deploy-helper)"
echo "UNION_DEPLOY_SHA256_HEALTHD=$(sum union-healthd)"
echo "UNION_DEPLOY_SHA256_SIGNER=$(sum union-signer)"
