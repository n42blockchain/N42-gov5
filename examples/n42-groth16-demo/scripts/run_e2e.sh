#!/usr/bin/env bash
set -Eeuo pipefail
umask 077
cd "$(dirname "$0")/.."
ROOT=$PWD
N42_ROOT=$(cd "$ROOT/../.." && pwd)
B=$ROOT/.build
mkdir -p "$B"
export PATH="$HOME/.cargo/bin:$HOME/.risc0/bin:/usr/local/cuda/bin:/usr/local/bin:/usr/bin:/bin"
export PYTHONPATH="$B/python" PYTHONDONTWRITEBYTECODE=1
for k in RISC0_DEV_MODE RISC0_MOCK_IMAGE_ID RISC0_SKIP_BUILD PYTHONOPTIMIZE; do
    if [[ ${!k+x} ]]; then echo "Refusing $k" >&2; exit 2; fi
done
unset RISC0_HOME RISC0_PROVER RISC0_SERVER_PATH RISC0_WORK_DIR RISC0_RUST_SRC RISC0_USE_DOCKER
unset RISC0_PIPELINED_PREFLIGHT RISC0_FRI_BATCH_OPEN N42_MPT_HISTORY_PROOFS CARGO_NET_OFFLINE
unset RUSTFLAGS CARGO_ENCODED_RUSTFLAGS CARGO_TARGET_DIR RUSTC_WRAPPER RUSTC
export RUSTUP_TOOLCHAIN=1.97.1 CARGO_BUILD_JOBS=10 CARGO_PROFILE_RELEASE_LTO=false
export RISC0_BUILD_LOCKED=1
mode=${1:-full}
case "$mode" in
    offline)
        evidence="$B/evidence"
        if [[ ! -f "$evidence/results.json" ]]; then evidence="$ROOT/evidence"; fi
        exec timeout 120 python3 -u scripts/experiment.py offline "${2:-$evidence}"
        ;;
    full|build|smoke) ;;
    *) echo "usage: $0 [full|build|smoke|offline [evidence-dir]]" >&2; exit 2 ;;
esac
exec 9>"$B/run.lock"
flock -n 9 || { echo "Another run is active" >&2; exit 2; }
work=$(mktemp -d "$B/run.XXXXXXXX")
child=
cleanup() {
    code=$?
    trap - EXIT INT TERM
    if [[ -n $child ]]; then
        kill -TERM "$child" 2>/dev/null || true
        wait "$child" 2>/dev/null || true
    fi
    if [[ $code != 0 ]]; then
        echo "Run failed ($code). Diagnostics in $work" >&2
    fi
    python3 - "$work" "$code" <<'PY'
import shutil,sys
from pathlib import Path
p=Path(sys.argv[1])
assert p.parent==Path.cwd()/".build" and p.name.startswith("run.")
if sys.argv[2]=="0":
    shutil.rmtree(p)
else:
    for f in ("db","node.log"):
        q=p/f
        if q.is_dir(): shutil.rmtree(q)
        elif q.is_file(): q.unlink()
PY
    exit "$code"
}
trap cleanup EXIT
trap 'exit 130' INT TERM
stage() {
    local label=$1 delay=$2
    shift 2
    echo "[$label]"
    timeout -k 30 "$delay" "$@" >"$work/$label.log" 2>&1 || {
        tail -n 25 "$work/$label.log" >&2; return 1;
    }
}
if ! rustup toolchain list | grep -q '^1\.97\.1-'; then
    stage rust 2400 rustup toolchain install 1.97.1 --profile minimal --no-self-update
fi
rustc +risc0 -V | grep -F '1.94.1'
test -x "$HOME/.local/share/svm/0.8.28/solc-0.8.28"
command -v strace nvcc nvidia-smi >/dev/null
nvidia-smi --query-gpu=name,memory.free,utilization.gpu --format=csv
stage prepare 3000 bash scripts/prepare.sh
export CARGO_HOME="$B/cargo"
(
    cd "$N42_ROOT"
    stage node-test 600 go test -short -count=1 ./internal/node
    stage trace-test 600 go test -short -count=1 -run 'TestTrace|TestStorageIndexChunkKey' ./internal/api ./modules
    stage logs-test 600 go test -short -count=1 ./internal/api/filters ./modules/rawdb
    stage n42 1200 go build -mod=readonly -trimpath -tags nosqlite,noboltdb -buildvcs=false -o "$B/n42" ./cmd/n42
)
(
    cd "$B/risc0"
    export CARGO_TARGET_DIR="$B/prover"
    stage cuda 3600 cargo build --release --locked -p risc0-r0vm --bin r0vm --features cuda,disable-dev-mode
)
stage host 1800 cargo build --locked --release --bin compute-host
stage host-test 600 cargo test --locked --release -p compute-host
if [[ $mode == build ]]; then
    target/release/compute-host info "$work/guest.elf"
    exit
fi
timeout -k 40 5400 python3 -u scripts/experiment.py "$mode" "$work" &
child=$!
wait "$child"
child=
