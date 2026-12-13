# sourced by go-s10.sh while it still holds the slot: replay the kept node0 datadir's last blocks SERIALLY (no --parallel-evm, lanes off, senders recovered) and compare.
W=/data/blockchain/wr-logs; TAG=${TAGP}S12lx1-1; K=$W/keep-node0-$TAG; O=/data/blockchain/gov5-work/l1a/serial-replay.out
: > $O
{
echo "kept: $K ($(du -sh $K 2>/dev/null | cut -f1)); env file lines: $(wc -l < $W/node0-env-$TAG.txt 2>/dev/null)"
( while IFS= read -r l; do k=${l%%=*}; v=${l#*=}; case $k in N42_PARALLEL_WORKERS|N42_E1_SERVE|N42_EXEC_TRANSFER_LANES|N42_PERF_S2_TRUST_SENDERS|N42_PERF_S2_AUDIT|N42_E1_SOURCE|N42_PERF_S1_NOFRAMES) ;; *) export "$k=$v";; esac; done < $W/node0-env-$TAG.txt
  export N42_EXEC_TRANSFER_LANES=0 N42_LAG_PIPELINE=0 N42_SLOW_BLOCK_MS=0 GOMAXPROCS=96
  BIN=/data/blockchain/gov5-work/n42-s2c
  echo "--- scan"; timeout 600 nice -n 19 $BIN qs-replay --data.dir $K --chain private --profile n42 --replay.scan --replay.depth 256 2>&1 | tail -40
  echo "--- replay (serial)"; timeout 3000 nice -n 19 $BIN qs-replay --data.dir $K --chain private --profile n42 --replay.depth 256 --replay.min-txs 100000 2>&1 | tail -80
) 
echo "EXIT=$?"
} >> $O 2>&1
/data/blockchain/gov5-work/l1a/release-slot.sh >> $O 2>&1
