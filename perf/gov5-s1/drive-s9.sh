#!/bin/bash
# L3 interleaved driver: SEQ="x1 x2 x3 x1 x2 x3" -- one runner invocation (one B1 leg) per element, fresh genesis per size,
# one corpus dir per size kept for the session. Slot lock must be held. Records vmstat/free at the slot start and before each leg.
export TZ=America/New_York
L1=/data/blockchain/gov5-work/l1a; W=/data/blockchain/wr-logs; R=/data/n42-build/perf/gov5/runs/L1a; D=$L1/drive.log
SEQ=${SEQ:-"S1x1 Cx1 S1x2 Cx2 S1x1 Cx1 S1x2 Cx2 S1x1 Cx1"}
say(){ echo "$(date '+%F %T') $*" >> $D; }
killfleet(){
  for p in $(pgrep -f "/data/blockchain/gov5-work/n42-(r100a|l1c|s1|s2|s2b|s2c) .*g5l1-"); do kill -TERM $p; done
  for i in $(seq 1 90); do pgrep -f "/data/blockchain/gov5-work/n42-(r100a|l1c|s1|s2|s2b|s2c) .*g5l1-" >/dev/null || break; sleep 2; done
  kill $pgp 2>/dev/null; pgrep -f "l1a/agree.sh" | xargs -r kill -TERM
  for p in $(pgrep -x txflood-l1c) $(pgrep -x txflood-n26b) $(pgrep -x txflood-s2); do case "$(readlink /proc/$p/exe)" in */gov5-work/txflood-n26b|*/gov5-work/txflood-l1c|*/gov5-work/txflood-s2) kill -TERM $p;; esac; done
}
rmdirs(){
  local tag=$1
  for d in /data/blockchain/g5l1-qs-node[0-6] /data/blockchain/g5l1-prep-*-node[0-6] /data/blockchain/g5l1-done-*-node[0-6]; do
    [ -d "$d" ] || continue
    mkdir -p $R/$tag/leftover/$(basename $d); cp -a $d/log/. $R/$tag/leftover/$(basename $d)/ 2>/dev/null; cp -f $d/run.err $d/run.log $R/$tag/leftover/$(basename $d)/ 2>/dev/null
    rm -rf "$d"
  done
  rm -rf /dev/shm/g5l1-frames-lights /dev/shm/g5l1-frames-n0 /dev/shm/g5l1-frames-home-unused $W/g5l1-floods
}
final(){
  killfleet; pkill -f "l1a/sampler5.py"
  rmdirs final
  rm -rf /data/blockchain/g5l1-base-*-node[0-6]; for c in /data/blockchain/wr-logs/g5l1-corpus-*; do case $c in *S12long*) [ "${KEEP_CORPUS:-0}" = 1 ] || rm -rf $c;; *) rm -rf $c;; esac; done
  say "procs left: $(pgrep -f 'n42-(r100a|l1c|s1|s2|s2b|s2c)|txflood-n26b|txflood-l1c|txflood-s2' | wc -l); ports listening: $(for p in 20012 20018 9100 9106 29790 32000 32006; do ss -ltn "( sport = :$p )" | tail -n +2; done | wc -l)"
  [ "${KEEP_LOCK:-0}" = 1 ] || { $L1/release-slot.sh && say "SLOT.lock released"; }
}
trap 'say "driver trap"; final' INT TERM
setsize(){ # S12x1 S12x2 S1mx1 Cx1 Cx2 : arm + size
  unset L1_FRAME_TXS L1_MAXFRAMES L1_GASCEIL L1_FILL AF_PERTX AF_GENESIS FULLTXS L1_CORPUSDIR L1_PROFILING L1_TENURE L1_BCAST L1_FRAMEPEERS E1_EXEC_FRAMELOG_SYNC E1_EXEC_MDBXSYNC2 L1_STORE_BYTES L1_EXECCPU L1_EXECW S1_LIGHT E1_EXEC_RECOVW L1_ATTEST S2_TRUST S2_AUDIT L1_FRAMESENDERS E1_EXEC_GOMEMLIMIT N42_FRAME_SCAN_LIMIT L1_INTERVAL
  export L1_NODEBIN=n42-s2c L1_FLOODBIN=txflood-s2 AF_BIN=/data/blockchain/gov5-work/n42-s2c L1_FRAME_TXS=500 E1_EXEC_GOMEMLIMIT=48GiB
  local arm=${1%%x*} sz=${1#*x}
  case $sz in
    1) export FULLTXS=326000 AF_PERTX=84000 AF_GENESIS=$L1/genesis-f72.json ;;
    2) export FULLTXS=652000 AF_PERTX=105000 AF_GENESIS=$L1/genesis-x2-f72.json L1_GASCEIL=27384000000 L1_FILL=13692000000 L1_MAXFRAMES=4096 ;;
    *) return 1 ;;
  esac
  export AF_FLOODS=48 L1_CORPUSDIR=$W/g5l1-corpus-$arm-x$sz-f48
  export L1_INTERVAL=40
  case $arm in
    S12l)  export S1_LIGHT=1 L1_TENURE=1000000000 L1_FRAMEPEERS=127.0.0.1:9100 L1_BCAST= L1_EXECCPU=160 L1_STORE_BYTES=2147483648 E1_EXEC_RECOVW=128 L1_ATTEST=0 S2_TRUST=1 S2_AUDIT=64 L1_FRAMESENDERS=1 L1_PROFILING=1 AF_PERTX=180000 L1_CORPUSDIR=$W/g5l1-corpus-S12long-x$sz-f48 ;;
    S12i20) export S1_LIGHT=1 L1_TENURE=1000000000 L1_FRAMEPEERS=127.0.0.1:9100 L1_BCAST= L1_EXECCPU=160 L1_STORE_BYTES=2147483648 E1_EXEC_RECOVW=128 L1_ATTEST=0 S2_TRUST=1 S2_AUDIT=64 L1_FRAMESENDERS=1 L1_PROFILING=1 AF_PERTX=180000 L1_CORPUSDIR=$W/g5l1-corpus-S12long-x$sz-f48 L1_INTERVAL=20 ;;
    S12nofs)  export S1_LIGHT=1 L1_TENURE=1000000000 L1_FRAMEPEERS=127.0.0.1:9100 L1_BCAST= L1_EXECCPU=160 L1_STORE_BYTES=2147483648 E1_EXEC_RECOVW=128 L1_ATTEST=0 S2_TRUST=1 S2_AUDIT=64 L1_FRAMESENDERS=1 L1_PROFILING=1 AF_PERTX=180000 L1_CORPUSDIR=$W/g5l1-corpus-S12long-x$sz-f48 E1_EXEC_FRAMELOG_SYNC=off ;;
    S12nofsM) export S1_LIGHT=1 L1_TENURE=1000000000 L1_FRAMEPEERS=127.0.0.1:9100 L1_BCAST= L1_EXECCPU=160 L1_STORE_BYTES=2147483648 E1_EXEC_RECOVW=128 L1_ATTEST=0 S2_TRUST=1 S2_AUDIT=64 L1_FRAMESENDERS=1 L1_PROFILING=1 AF_PERTX=180000 L1_CORPUSDIR=$W/g5l1-corpus-S12long-x$sz-f48 E1_EXEC_FRAMELOG_SYNC=off E1_EXEC_MDBXSYNC2=safe-nosync ;;
    S12L)  export S1_LIGHT=1 L1_TENURE=1000000000 L1_FRAMEPEERS=127.0.0.1:9100 L1_BCAST= L1_EXECCPU=160 L1_STORE_BYTES=8589934592 E1_EXEC_RECOVW=128 L1_ATTEST=0 S2_TRUST=1 S2_AUDIT=64 L1_FRAMESENDERS=1 L1_PROFILING=1 N42_FRAME_SCAN_LIMIT=32768 L1_CORPUSDIR=$W/g5l1-corpus-S12L-x$sz-f48 ;;
    C) export L1_TENURE=8 ;;
    *) return 1 ;;
  esac
}
pgrab(){ # tag: after the barrier of this leg + 75 s capture CPU/goroutine (and mutex/block) from node0 and node3
  local tag=$1 bar=/data/blockchain/wr-logs/g5l1-barrier-B1 t0; t0=$(date +%s)
  while :; do [ -f $bar ] && [ $(stat -c %Y $bar) -ge $t0 ] && break; sleep 2; [ $(( $(date +%s) - t0 )) -gt 1500 ] && return; done
  sleep 75; mkdir -p $R/$tag/pprof
  for n in 0 3; do
    ( curl -s -m 45 "http://127.0.0.1:$((6090+n))/debug/pprof/profile?seconds=30" -o $R/$tag/pprof/node$n-cpu.pb.gz ) &
  done
  wait
  for n in 0 3; do
    curl -s -m 20 "http://127.0.0.1:$((6090+n))/debug/pprof/goroutine?debug=1" -o $R/$tag/pprof/node$n-goroutine.txt
    if [ -n "${L1_PROFILING:-}" ]; then
      curl -s -m 20 "http://127.0.0.1:$((6090+n))/debug/pprof/mutex?debug=1" -o $R/$tag/pprof/node$n-mutex.txt
      curl -s -m 20 "http://127.0.0.1:$((6090+n))/debug/pprof/block?debug=1" -o $R/$tag/pprof/node$n-block.txt
    fi
  done
}
mkdir -p $R
[ "$(sha256sum /data/blockchain/gov5-work/n42-s2c | cut -c1-64)" = "$(cat /data/blockchain/gov5-work/l1a/s2c.sha256)" ] && [ "$(sha256sum /data/blockchain/gov5-work/txflood-s2 | cut -c1-16)" = 1a2aaf2629fc1bbb ] || { echo "binary sha mismatch" >> $D; final; exit 1; }
say "driver(s9) start seq=[$SEQ] ; load $(cat /proc/loadavg); top: $(ps -eo pcpu,comm --sort=-pcpu | sed -n 2,5p | tr -s ' ' | tr '\n' ';')"
say "SLOT-START vmstat: $(grep -E 'compact_stall|thp_fault_fallback ' /proc/vmstat | tr '\n' ' ')"
say "SLOT-START free -g: $(free -g | sed -n 2p | tr -s ' ')"
rm -f $W/g5l1.log
setsid nohup python3 $L1/sampler5.py $R/sampler-s9.log >/dev/null 2>&1 < /dev/null &
declare -A seen
for sz in $SEQ; do
  k=$(( ${seen[$sz]:-0} + 1 )); seen[$sz]=$k; tag=${TAGP:-s5-}$sz-$k; mkdir -p $R/$tag
  setsize $sz || { say "bad size $sz"; final; exit 1; }
  say "== leg $tag start; vmstat: $(grep -E 'compact_stall|thp_fault_fallback ' /proc/vmstat | tr '\n' ' ') mem avail $(awk '/MemAvailable/{print int($2/1048576)}' /proc/meminfo)G"
  rmdirs pre-$tag
  nice -n 19 $L1/prep-l1a.sh /data/blockchain/g5l1-qs-node >> $D 2>&1 || { say "prep failed $tag"; final; exit 1; }
  pgrab $tag & pgp=$!
  ( sleep 150; np=$(pgrep -f '^/data/blockchain/gov5-work/n42-s2c .*g5l1-qs-node0' | head -1); [ -n "$np" ] && tr '\0' '\n' < /proc/$np/environ | grep -E '^(N42_|GOMEMLIMIT|GOGC|GODEBUG)' | grep -v 'KEY\|SECRET\|SEED' > $W/node0-env-$tag.txt; tr '\0' ' ' < /proc/$np/cmdline > $W/node0-cmd-$tag.txt ) >/dev/null 2>&1 &
  setsid nohup $L1/agree.sh $W/g5l1-agree-$tag.log >/dev/null 2>&1 < /dev/null &
  SLOT_START=$(cat $L1/slot_start) SLOT_MAX_SEC=${SLOT_MAX_SEC:-5100} G5AF_LEGS="B1" LEG_BUDGET_SEC=${LEG_BUDGET_SEC:-1000} AF_DECAY=${AF_DECAY:-180} \
    taskset -c 0-98,100-226,228-255 bash $L1/run-s3.sh > $W/g5l1-runner-$tag.out 2>&1 < /dev/null
  say "leg $tag runner exit: $(grep -E 'ROUND|SLOT GUARD' $W/g5l1.log | tail -2 | tr '\n' '|')"
  kill $pgp 2>/dev/null; pgrep -f "l1a/agree.sh" | xargs -r kill -TERM
  cp -a $W/g5l1.log $W/g5l1-runner-$tag.out $W/g5l1-agree-$tag.log $W/g5l1-vm.log $W/g5l1-mem.log $R/$tag/ 2>/dev/null
  [ -d $W/g5l1-B1 ] && cp -a $W/g5l1-B1 $R/$tag/g5l1-B1; cp -a $W/g5l1-floods $R/$tag/floods 2>/dev/null
  say "leg $tag min MemAvailable: $(grep -o 'avail=[0-9]*G' $W/g5l1-mem.log | tr -dc '0-9\n' | sort -n | head -1)G"
  if [ -d $R/$tag/g5l1-B1 ]; then
    say "leg $tag PERF-S1 WARN per node: $(for i in 0 1 2 3 4 5 6; do echo -n "n$i=$(cat $R/$tag/g5l1-B1/node$i/n42.log* 2>/dev/null | grep -c 'PERF S1: light node votes') "; done)"
    say "leg $tag leader-build triggers per node: $(for i in 0 1 2 3 4 5 6; do echo -n "n$i=$(cat $R/$tag/g5l1-B1/node$i/n42.log* 2>/dev/null | grep -c 'build triggered (leader view)') "; done)"
    say "leg $tag node0 RULE-BREAKING warns: $(zcat -f $R/$tag/g5l1-B1/node0/n42*.log* | grep -ac 'RULE-BREAKING: not durable' 2>/dev/null | tr '\n' ' ') MDBX-reduced: $(zcat -f $R/$tag/g5l1-B1/node0/n42*.log* 2>/dev/null | grep -ac 'MDBX durability reduced')"
  fi
  say "leg $tag S2 counters node0: $(cat $R/$tag/g5l1-B1/node0/n42.log 2>/dev/null | grep 'ingest frames perf S2' | tail -1 | grep -o '"trusted":[0-9]*\|"audited":[0-9]*\|"auditMismatch":[0-9]*' | tr '\n' ' ')"
  [ -d "$L1_CORPUSDIR" ] && [ ! -f $R/$tag/corpus.sha256 ] && ( cd $L1_CORPUSDIR && for f in *; do echo "$(head -c 16777216 $f | sha256sum | cut -c1-64)  $(stat -c %s $f)  $f"; done > $R/$tag/corpus.sha256 2>/dev/null; say "leg $tag corpus sha256 file: $(wc -l < $R/$tag/corpus.sha256) files" )
  killfleet
  if [ "${KEEP_NODE0:-0}" = 1 ]; then rm -rf $W/keep-node0-$tag; cp -a --reflink=auto /data/blockchain/g5l1-qs-node0 $W/keep-node0-$tag && say "kept node0 datadir $W/keep-node0-$tag ($(du -sh $W/keep-node0-$tag | cut -f1))"; fi
  rmdirs $tag
  rm -rf $W/g5l1-B1 $W/g5l1.log $W/g5l1.lastleg $W/g5l1-vm.log $W/g5l1-mem.log $W/g5l1-runner-$tag.out $W/g5l1-agree-$tag.log
  say "== leg $tag done"
  [ -f $L1/STOP ] && { say "STOP file seen"; break; }
done
final
( cd $R && find . -type f -not -name SHA256SUMS | sort | xargs sha256sum > SHA256SUMS )
cp -a $D $R/drive-s9.log
say "DRIVER DONE"
