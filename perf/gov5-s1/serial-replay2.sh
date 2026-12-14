#!/bin/bash
# Serial replay check on the kept node0 datadir copy (never the original). Own short slot, yields to WAITING.*.
cd /data/blockchain/gov5-work/l1a
export TZ=America/New_York GOTOOLCHAIN=local
W=/data/blockchain/wr-logs; TAG=s10-S12lx1-1; K=$W/keep-node0-$TAG; P=/data/n42-build/perf; O=/data/blockchain/gov5-work/l1a/serial-replay2.out; : > $O
while kill -0 760901 2>/dev/null; do sleep 20; done          # after w2-par-test2
until [ "$(ls $P/WAITING.* 2>/dev/null | grep -v WAITING.gov5 | wc -l)" = 0 ]; do [ -f $P/WAITING.gov5 ] || date -u +%FT%TZ > $P/WAITING.gov5; sleep 60; done
/data/blockchain/gov5-work/l1a/take-slot.sh "gov5 serial replay check on node0 datadir copy (no fleet)" 40 >> $O 2>&1
BIN=/data/blockchain/gov5-work/n42-s2c
loadenv(){ # $1 = "full" keeps every captured var; "serial" drops the parallel/lanes/S2/E1 switches
  while IFS= read -r l; do k=${l%%=*}; v=${l#*=}
    if [ "$1" = serial ]; then case $k in N42_PARALLEL_WORKERS|N42_E1_SERVE|N42_EXEC_TRANSFER_LANES|N42_PERF_S2_TRUST_SENDERS|N42_PERF_S2_AUDIT|N42_E1_SOURCE|N42_PERF_S1_NOFRAMES) continue;; esac; fi
    export "$k=$v"; done < $W/node0-env-$TAG.txt; }
run(){ # label envmode extra-flags...
  local label=$1 mode=$2; shift 2
  echo "=== $label (env $mode)" >> $O
  ( loadenv $mode; [ "$mode" = serial ] && export N42_EXEC_TRANSFER_LANES=0 N42_LAG_PIPELINE=0; export N42_SLOW_BLOCK_MS=0 GOMAXPROCS=96
    timeout ${TMO:-1800} nice -n 19 $BIN qs-replay --data.dir $K --chain private --profile n42 "$@" 2>&1 | grep -a -v "^dxb_\|sender cache probe" | tail -${TAILN:-60}; exit ${PIPESTATUS[0]} ) >> $O 2>&1
  local rc=$?; echo "RC[$label]=$rc" >> $O; return $rc
}
echo "kept $K $(du -sh $K | cut -f1); node0 exited before copy: log end $(tail -1 $K/log/n42.log | cut -c1-120)" >> $O
# A: does the copy load at all with the node's own full environment?  (scan only, no mutation)
if run scanA full --replay.scan --replay.depth 256; then OKENV=full; elif run scanB serial --replay.scan --replay.depth 256; then OKENV=serial; else OKENV=; fi
echo "scan env that loads: ${OKENV:-NONE}" >> $O
if [ -n "$OKENV" ]; then
  # the serial replay itself: parallel-evm off, lanes off, lag pipeline off, senders recovered
  run replaySerial serial --replay.depth 256 --replay.min-txs 100000 --replay.repeat 1
  echo "RC[replaySerial]=$?" >> $O
fi
/data/blockchain/gov5-work/l1a/release-slot.sh >> $O 2>&1
