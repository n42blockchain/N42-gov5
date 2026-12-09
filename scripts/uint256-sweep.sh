#!/usr/bin/env bash
# Local CI gate for the holiman/uint256 v1.3 behaviour change (docs/UINT256_UPGRADE.md).
# Fails on (a) an explicit String/MarshalText/MarshalJSON on a uint256.Int in
# non-test code and (b) an edit to a producer allowlisted by internal/rpcjsoncheck.
# Usage: scripts/uint256-sweep.sh [check|update]   (update re-locks producers after review)
# The tool is its own module (tools/uint256sweep), so the main go.mod is untouched.
set -euo pipefail
root=$(cd "$(dirname "$0")/.." && pwd)
mode=${1:-check}
export GOTOOLCHAIN=${GOTOOLCHAIN:-local} GOFLAGS=-mod=mod GOPROXY=${GOPROXY:-off} GOSUMDB=off
bin=$(mktemp "${TMPDIR:-/tmp}/u256sweep.XXXXXX")
trap 'rm -f "$bin"' EXIT
(cd "$root/tools/uint256sweep" && go build -o "$bin" .)
cd "$root"
case "$mode" in
check) "$bin" -gate -tags nosqlite,noboltdb . ;;
update) "$bin" -update-producers . ;;
*) echo "usage: $0 [check|update]" >&2; exit 2 ;;
esac
