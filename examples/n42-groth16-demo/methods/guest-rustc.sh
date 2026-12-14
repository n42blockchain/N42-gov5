#!/usr/bin/env bash
set -euo pipefail
root=$(cd "$(dirname "$0")/.." && pwd -P)
exec "$@" "--remap-path-prefix=$root=/n42-groth16-demo"
