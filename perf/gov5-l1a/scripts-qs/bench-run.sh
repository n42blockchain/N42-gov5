#!/usr/bin/env bash
# One qs throughput-benchmark round: launch the fleet, flood it, measure, stop.
#
#   ./bench-run.sh --offset 1600000 --tag pool300k --pool-slots 300000
#   ./bench-run.sh --offset 1700000 --tag bcast --broadcast --decay-sec 90
#
# Hard-won rules encoded here (docs/QS_TPS_BENCHMARK.md):
#   * --offset MUST be fresh per round. Reusing a drained/nonce-used sender set
#     produces a demote spiral that looks exactly like a node failure.
#   * The pool journal is cleared first: a restored journal replays the previous
#     round's unmined txs, and a round whose flood never launched still reported
#     ~10k TPS purely from leftovers.
#   * RPC readiness is polled, never slept on: a fixed sleep raced the MDBX open
#     and the flood died on "connection refused" with a 0-tx window.
#   * --decay-sec idles empty blocks first so a baseFee left ELEVATED by a
#     previous full-block round decays back to the floor. Without it a
#     back-to-back round inherits the prior baseFee, the fixed 10 gwei flood
#     cannot fill every block, and occupancy collapses to ~53% (alternating
#     full/empty) -- incomparable with a decayed-start round. 90 s is about 90
#     blocks at 1 s pacing, and 0.875^90 reaches the floor.
#   * Compare like-numbered windows across rounds. baseFee also climbs WITHIN a
#     round (12.5% per full block), so win3 of a full-block round measures the
#     flood's fixed price cap, not the chain.
set -uo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")"
source ./qs-env.sh

POOL_SLOTS=300000; POOL_QUEUE=100000; INTERVAL_MS=1000
OFFSET=900000; WINDOWS=3; SENDERS=3000; PERTX=3000
# Supply knobs. Defaults are the historical rig settings, so a round that does
# not pass them stays comparable with every recorded round. Raise them when the
# CHAIN outruns the load generator -- the signature is occupancy falling while
# block time keeps dropping, which is the harness's ceiling, not the chain's.
CONC=32; RPCBATCH=100
# Number of txflood processes. One generator tops out well below what the chain
# can absorb once block time drops: at 0.571 s blocks a single flood at conc 96
# filled only 68% of them. Each process gets its own sender range, and each
# funds its own senders -- so the faucet cost multiplies by FLOODS too.
FLOODS=1
# Submissions per second, 0 = as fast as possible. Unpaced, a generator dumps
# its whole pre-signed set and EXITS: 12M transactions in 81 s, after which the
# pool (300k slots, ~13 blocks) drains and occupancy falls while the chain is
# still healthy. Pace it slightly above what the chain consumes and the supply
# lasts the whole round.
RATE=0
BROADCAST=0; TAG=run; PROFILING=0; DECAY_SEC=0
# Spread the flood over N recipients instead of the single 0x..dEaD sink. This
# decides WHAT the round measures: at 0 a full block writes ~1,201 accounts (the
# senders plus the sink) and the state work is nearly nothing; at 22857 it writes
# one per transaction. Every cross-client number in docs/QS_TPS_BENCHMARK.md
# before 2026-09-02 was taken at 0 and is not comparable with a spread workload.
RECIPIENTS=0
# Block size is set by the gas ceiling, not by --interval-ms: at 21000 gas a
# transfer, 480M gas is 22,857 transactions and the block fills before the
# interval expires. Vary this to separate a real per-block cost from one that
# only looks large because it is divided by a small block (rule 20).
GASCEIL=0
# 5% over the 1.0 gwei floor: the floor itself reads back a few wei high.
DECAY_FLOOR_WEI=1050000000
BIN=$QS_BIN
while (( $# )); do
  case $1 in
    --pool-slots)  POOL_SLOTS=$2; shift 2 ;;
    --pool-queue)  POOL_QUEUE=$2; shift 2 ;;
    --interval-ms) INTERVAL_MS=$2; shift 2 ;;
    --gasceil)     GASCEIL=$2; shift 2 ;;
    --offset)      OFFSET=$2; shift 2 ;;
    --windows)     WINDOWS=$2; shift 2 ;;
    --senders)     SENDERS=$2; shift 2 ;;
    --pertx)       PERTX=$2; shift 2 ;;
    --conc)        CONC=$2; shift 2 ;;
    --rpcbatch)    RPCBATCH=$2; shift 2 ;;
    --floods)      FLOODS=$2; shift 2 ;;
    --rate)        RATE=$2; shift 2 ;;
    --recipients)  RECIPIENTS=$2; shift 2 ;;
    --decay-sec)   DECAY_SEC=$2; shift 2 ;;
    --tag)         TAG=$2; shift 2 ;;
    --bin)         BIN=$2; shift 2 ;;
    --broadcast)   BROADCAST=1; shift ;;
    --profiling)   PROFILING=1; shift ;;
    -h|--help)     sed -n '2,25p' "$0"; exit 0 ;;
    *) echo "unknown argument: $1" >&2; exit 2 ;;
  esac
done

TXFLOOD=${QS_TXFLOOD:-$QS_TOOLS/txflood}   # QS_TXFLOOD: a generator under test (round 31)
[[ -x $TXFLOOD ]] || { echo "txflood not found at $TXFLOOD" >&2; exit 1; }
JOURNAL_RESET=$QS_TOOLS/txpool-journal-reset
[[ -x $JOURNAL_RESET ]] || {
  echo "txpool-journal-reset not found at $JOURNAL_RESET" >&2
  echo "build it from ./cmd/txpool-journal-reset before benchmarking" >&2
  exit 1
}
OUT=$QS_ROOT/bench-flood-$TAG.out
ERR=$QS_ROOT/bench-flood-$TAG.err

echo "=== $TAG : bin=$(basename "$BIN") pool=$POOL_SLOTS/$POOL_QUEUE interval=${INTERVAL_MS}ms gasceil=${GASCEIL:-default} offset=$OFFSET broadcast=$BROADCAST recipients=${RECIPIENTS} supply=${FLOODS}x${SENDERS}x${PERTX}@conc${CONC}/batch${RPCBATCH}/rate${RATE} ==="

# A benchmark is a different launch profile, not an in-place mutation. If a
# normal fleet is already listening, readiness probes can accidentally measure
# those old processes after the benchmark launch loses its port race.
running=0
for i in {0..6}; do qs_node_pid "$i" >/dev/null && running=1; done
if (( running )); then
  echo "stopping existing fleet before applying benchmark parameters..."
  if ! ./stop-fleet.sh --no-inspect; then
    echo "fleet did not stop cleanly; refusing to open live MDBX journals" >&2
    exit 1
  fi
fi

# The current txpool journal lives in MDBX TxPoolJournal and is flushed during
# the graceful stop above. Removing the old file path is therefore insufficient
# (and doing it before stop is backwards): the benchmark would restore normal
# txgen traffic, spend the faucet and contaminate its first blocks. Reset only
# while every node is stopped, using the purpose-built tool. Keep the legacy
# file cleanup for node generations created before the MDBX journal migration.
for i in {0..6}; do
  d="$QS_NODE_ROOT$i"
  if ! "$JOURNAL_RESET" -datadir "$d/chaindata" -apply; then
    echo "failed to clear persisted txpool journal for node $i" >&2
    exit 1
  fi
  rm -f "$d/txpool.journal"
done

bench_args=(--bin "$BIN" --pool-slots "$POOL_SLOTS" --pool-queue "$POOL_QUEUE" --interval-ms "$INTERVAL_MS")
if (( GASCEIL )); then bench_args+=(--gasceil "$GASCEIL"); fi
if (( PROFILING )); then bench_args+=(--profiling); fi
./bench-7node.sh "${bench_args[@]}" >/dev/null

sleep 2
launch_ok=1
want_ceil=$GASCEIL; (( want_ceil )) || want_ceil=480000000
for i in {0..6}; do
  pid=$(qs_node_pid "$i") || { echo "benchmark node $i failed to start" >&2; launch_ok=0; continue; }
  args=$(tr '\0' ' ' <"/proc/$pid/cmdline")
  [[ $args == *"--block-interval-ms $INTERVAL_MS"* &&
     $args == *"--miner.gasceil $want_ceil"* &&
     $args == *"--txpool.globalslots $POOL_SLOTS"* ]] || {
    echo "node $i is not running the requested benchmark profile" >&2
    launch_ok=0
  }
done
if (( ! launch_ok )); then
  ./stop-fleet.sh --no-inspect || true
  exit 1
fi

rpc() {
  curl -s -m 6 -X POST -H 'Content-Type: application/json' \
    -d "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"$2\",\"params\":[]}" "http://127.0.0.1:$1"
}

ready=0; deadline=$(( SECONDS + 900 ))   # a QMDB reload at 222M slots after a big-block leg can take 4+ min (round 32); since 35z3 the miner pre-warm (another full load) runs BEFORE consensus starts, ~7 min total
while (( SECONDS < deadline )); do
  sleep 5; ok=0
  for (( p = QS_HTTP_BASE; p <= QS_HTTP_BASE + 6; p++ )); do
    case "$(rpc "$p" eth_blockNumber)" in *'"result"'*) ok=$(( ok + 1 )) ;; esac
  done
  if (( ok == 7 )); then ready=1; break; fi
done
if (( ! ready )); then
  echo "RPC not ready on all 7 nodes - aborting round" >&2
  for i in {0..6}; do curl -s -m 3 -o /dev/null http://127.0.0.1:$((QS_HTTP_BASE + i)) || echo "  node $i: RPC not answering" >&2; done
  ./stop-fleet.sh --no-inspect || true   # round 30: an abort here left six nodes running
  exit 1
fi
echo "all 7 RPC ready"

if (( DECAY_SEC > 0 )); then
  # The decay is only real if the chain is PRODUCING. After a heavy round the
  # fleet can spend minutes re-converging (large journal clears, follower
  # alignment), and a fixed sleep then reports "0 empty blocks produced" while
  # the baseFee sits exactly where the previous round left it -- which is rule
  # 6 all over again, and the round that follows dies in FUNDING (rule 8).
  # So: sleep the requested decay, then keep waiting until the chain has both
  # produced blocks and reached the 1.0 gwei floor. Refuse the round rather
  # than measure an inherited fee market.
  echo "decaying baseFee for ${DECAY_SEC}s of empty blocks before the flood..."
  n0=$(rpc "$QS_HTTP_BASE" eth_blockNumber | grep -o '0x[0-9a-f]*')
  sleep "$DECAY_SEC"
  decayed=0; deadline=$(( SECONDS + 600 ))
  while (( SECONDS < deadline )); do
    n1=$(rpc "$QS_HTTP_BASE" eth_blockNumber | grep -o '0x[0-9a-f]*')
    gp=$(rpc "$QS_HTTP_BASE" eth_gasPrice | grep -o '0x[0-9a-f]*')
    if (( n1 > n0 && gp <= DECAY_FLOOR_WEI )); then decayed=1; break; fi
    sleep 10
  done
  echo "decay done: $(( n1 - n0 )) empty blocks produced, gasPrice=$(( gp )) wei"
  if (( ! decayed )); then
    echo "baseFee did not reach the floor (${DECAY_FLOOR_WEI} wei) and/or the chain is not producing" >&2
    echo "refusing to measure a round that inherits the previous round's fee market" >&2
    ./stop-fleet.sh --no-inspect
    exit 1
  fi
fi

rpcs=""
for (( p = QS_HTTP_BASE; p <= QS_HTTP_BASE + 6; p++ )); do rpcs="$rpcs""http://127.0.0.1:$p,"; done

# One generator per FLOODS, each on its own sender range. The ranges are spaced
# a million apart rather than by SENDERS: an overlap silently reuses accounts
# that the other generator has already advanced the nonce on, which is rule 1's
# demote spiral with a harder-to-see cause.
FLOOD_PIDS=(); FLOOD_OUTS=()
for (( f = 0; f < FLOODS; f++ )); do
  fout=$OUT; ferr=$ERR
  if (( FLOODS > 1 )); then fout=$OUT.$f; ferr=$ERR.$f; fi
  # QS_FLOOD_GASPRICE: the flood's gas price in wei (default 10 gwei). Funding
  # is (pertx+10) x 21000 x price per sender, so 8 generators x 1000 senders at
  # pertx 4500 cost 7,600 ETH of faucet a leg at 10 gwei -- four legs drained a
  # 32,000 ETH faucet on 2026-09-09. With the builder's fill capped at the gas
  # target the base fee stays at zero, so 1 gwei is as includable as 10.
  flood=(-rpc "${rpcs%,}" -senders "$SENDERS" -pertx "$PERTX" -gasprice "${QS_FLOOD_GASPRICE:-10000000000}"
         -rpcbatch "$RPCBATCH" -conc "$CONC" -sender-offset "$(( OFFSET + f * 1000000 ))")
  if (( RATE > 0 )); then flood+=(-rate "$RATE"); fi
  if (( RECIPIENTS > 0 )); then flood+=(-recipients "$RECIPIENTS"); fi
  if (( BROADCAST )); then flood+=(-broadcast); else flood+=(-shard-senders); fi
  # QS_FLOOD_EXTRA: extra txflood flags verbatim (round 27: -target-depth N, the
  # closed loop that lets the CHAIN set the offered rate).
  if [[ -n ${QS_FLOOD_EXTRA:-} ]]; then local_fx=(); read -ra local_fx <<<"$QS_FLOOD_EXTRA"; flood+=("${local_fx[@]}"); fi
  # QS_FLOOD_BARRIER (S49, docs/QS_BLOCK_TIME_BUDGET.md 6f1/6f2): every
  # generator waits at this file, after its own funding/pre-signing, until
  # ALL generators have reached the same point -- see the release block
  # below. Without it, N42_TX_INGEST_HIGH_WATER let the first generator to
  # finish funding flood unthrottled while the others were still funding,
  # and it alone held every node's pool at the high-water mark, rejecting
  # the others' own funding forever (round 35zzzaa: one generator recorded
  # deferred=16,903,400 and never reached the flooding stage).
  # S98: QS_FLOOD_PRESIGN_DIR -> per-generator corpus (-presign runs after funding, before the barrier line).
  if [[ -n ${QS_FLOOD_PRESIGN_DIR:-} ]]; then flood+=(-sign-workers "${QS_FLOOD_SIGN_WORKERS:-4}" -presign "$QS_FLOOD_PRESIGN_DIR/corpus-$f.bin"); fi
  if [[ -n ${QS_FLOOD_BARRIER:-} ]]; then flood+=(-wait-for-file "$QS_FLOOD_BARRIER"); fi
  # Track 2: stream every batch to the fleet's hint-only ingest endpoints too.
  if [[ ${QS_INGEST_HINT:-0} == 1 ]]; then
    hp=""; for (( p = QS_INGEST_BASE; p <= QS_INGEST_BASE + 6; p++ )); do hp="$hp""127.0.0.1:$p,"; done
    flood+=(-hint-peers "${hp%,}")
  fi
  setsid "$TXFLOOD" "${flood[@]}" >"$fout" 2>"$ferr" </dev/null &
  FLOOD_PIDS+=($!)
  FLOOD_OUTS+=("$fout")

  # Every generator funds its senders FROM THE SAME dev faucet, so two of them
  # funding at once race on that one account's nonce: the second gets
  # "replacement transaction underpriced" and its funding never confirms, while
  # the first floods happily and the round looks like it has half its supply.
  # Start the next one only once this one is past funding and submitting.
  #
  # With -wait-for-file set, a generator prints "waiting for barrier" the
  # instant its OWN funding is done and BEFORE it starts flooding, so that
  # line (not "flooding ", which now only appears once the barrier below
  # releases everyone) is what proves funding is complete here too.
  if (( f + 1 < FLOODS )); then
    echo "waiting for flood $f to finish funding before starting the next..."
    deadline=$(( SECONDS + 600 ))
    while (( SECONDS < deadline )); do
      if [[ -n ${QS_FLOOD_PRESIGN_DIR:-} ]]; then
        # S98: presign runs in parallel; funding done ("funded after") is enough to start the next generator.
        grep -qE '^(funded after|skipping funding|waiting for barrier|flooding )' "$fout" 2>/dev/null && break
      else
        grep -qE '^(waiting for barrier|flooding )' "$fout" 2>/dev/null && break
      fi
      kill -0 "${FLOOD_PIDS[f]}" 2>/dev/null || break
      sleep 5
    done
  fi
done

# Kill this round's generators. Two mechanisms, because neither alone works:
# the recorded PID is the `setsid` parent, which forks and exits when it is
# already a process-group leader, so the real generator ends up with PPID 1 and
# a PID nobody recorded (2026-09-08: five of them survived a watchdog abort,
# and eight survived an earlier one for 5.7 h at 8 GB and 2.5 cores until the
# neighbouring session reported them). So also sweep by executable path.
kill_floods() {
  local pid
  for pid in ${FLOOD_PIDS[@]+"${FLOOD_PIDS[@]}"}; do kill -TERM "$pid" 2>/dev/null || true; done
  for pid in $(pgrep -x "$(basename "$TXFLOOD")" 2>/dev/null); do
    [ "$(readlink -f /proc/$pid/exe 2>/dev/null)" = "$(readlink -f "$TXFLOOD")" ] || continue
    kill -TERM "$pid" 2>/dev/null || true
  done
}
# The measurement path calls kill_floods explicitly; this covers every other
# exit -- the memory watchdog's SIGTERM, a BAD BLOCK abort, an interrupt.
trap 'kill_floods' EXIT INT TERM

# QS_FLOOD_BARRIER release (S49, 6f1/6f2): every generator was started with
# -wait-for-file and is now either funding or already parked at the barrier
# printing "waiting for barrier". Detected the same way as funding-complete
# is detected everywhere else in this script -- grepping each generator's
# OWN stdout for a line it prints itself -- because there is no other signal:
# the generator's funding step has no exit code or file of its own, and the
# whole point of the barrier is that NONE of them may start flooding (the
# only other observable event) until all of them are here. Once every one
# has reached it, touch the file: every generator's own 200ms poll (txflood
# -wait-for-file) picks it up and they all start flooding together instead
# of one at a time.
if [[ -n ${QS_FLOOD_BARRIER:-} ]]; then
  rm -f "$QS_FLOOD_BARRIER"
  echo "funding barrier: waiting for all $FLOODS flood(s) to finish funding..."
  deadline=$(( SECONDS + 600 ))
  if [[ -n ${QS_FLOOD_PRESIGN_DIR:-} ]]; then deadline=$(( SECONDS + 900 )); fi   # S98: presign runs before the barrier line
  funded=0
  while (( SECONDS < deadline )); do
    funded=0; alive=0
    for (( f = 0; f < FLOODS; f++ )); do
      if grep -qE '^(waiting for barrier|flooding )' "${FLOOD_OUTS[f]}" 2>/dev/null; then funded=$(( funded + 1 )); fi
      if kill -0 "${FLOOD_PIDS[f]}" 2>/dev/null; then alive=$(( alive + 1 )); fi
    done
    if (( funded == FLOODS )); then break; fi
    if (( alive == 0 )); then break; fi
    sleep 5
  done
  if (( funded == FLOODS )); then
    echo "funding barrier: all $FLOODS funded; releasing"
    touch "$QS_FLOOD_BARRIER"
  else
    echo "funding barrier: a flood died before funding completed - check $ERR*" >&2
    for (( f = 0; f < FLOODS; f++ )); do
      tail -2 "${FLOOD_OUTS[f]/$OUT/$ERR}" 2>/dev/null
    done
    kill_floods
    ./stop-fleet.sh --no-inspect
    exit 1
  fi
fi

# Funding and pre-signing must finish before the measured windows open — for
# EVERY generator. Opening the windows while one is still funding measures a
# supply ramp, not the chain.
flooding=0; deadline=$(( SECONDS + 600 ))
while (( SECONDS < deadline )); do
  sleep 5
  ready=0; alive=0
  for (( f = 0; f < FLOODS; f++ )); do
    if grep -q '^flooding ' "${FLOOD_OUTS[f]}" 2>/dev/null; then ready=$(( ready + 1 )); fi
    if kill -0 "${FLOOD_PIDS[f]}" 2>/dev/null; then alive=$(( alive + 1 )); fi
  done
  if (( ready == FLOODS )); then flooding=1; break; fi
  if (( alive == 0 )); then break; fi
done
if (( flooding )); then
  echo "all $FLOODS flood(s) submitting; opening measurement windows"
  sleep 15   # let the pool reach depth
else
  echo "a flood never reached the flooding stage - check $ERR*" >&2
  for (( f = 0; f < FLOODS; f++ )); do
    tail -2 "${FLOOD_OUTS[f]/$OUT/$ERR}" 2>/dev/null
  done
  kill_floods
  ./stop-fleet.sh --no-inspect
  exit 1
fi

./measure-tps.sh --windows "$WINDOWS" --window-sec 60 --port "${QS_MEASURE_PORT:-$QS_HTTP_BASE}"   # S101: QS_MEASURE_PORT moves the heavy block fetch off the leader; default = today

# E1_CATCHUP_DONE_FILE (catch-up legs only; unset = no-op): keep nodes + floods running until
# catchup-leg.sh writes the marker (caught up / TIMEOUT / skipped), bounded by E1_CATCHUP_HOLD_SEC.
if [ -n "${E1_CATCHUP_DONE_FILE:-}" ]; then
  echo "catch-up hold: waiting for $E1_CATCHUP_DONE_FILE (max ${E1_CATCHUP_HOLD_SEC:-1500}s)"
  _ch=$SECONDS
  while [ ! -e "$E1_CATCHUP_DONE_FILE" ] && (( SECONDS - _ch < ${E1_CATCHUP_HOLD_SEC:-1500} )); do sleep 5; done
  echo "catch-up hold released after $(( SECONDS - _ch )) s (marker $([ -e "$E1_CATCHUP_DONE_FILE" ] && echo present || echo MISSING))"
fi
kill_floods
# Round 35o: stopping the fleet with blocks in flight left five nodes at H, two
# at H+1 and every tree at H+2; the next leg's persisted HotStuff state named a
# committed block five nodes lacked and the fleet looped in catch-up for 400 s.
# Let the head settle (no new block for 6 s, up to 60 s) before the stop.
drain_head() { curl -s -m 3 -X POST -H 'content-type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"eth_blockNumber","params":[]}' http://127.0.0.1:20012 | grep -o '0x[0-9a-f]*'; }
prev=""; same=0; t0=$SECONDS
while (( SECONDS - t0 < 60 )); do
  cur=$(drain_head)
  if [[ -n $cur && $cur == "$prev" ]]; then same=$(( same + 1 )); else same=0; fi
  (( same >= 2 )) && break
  prev=$cur; sleep 3
done
echo "drained: head $cur settled after $(( SECONDS - t0 )) s"
./stop-fleet.sh --no-inspect
echo "=== $TAG done ==="
