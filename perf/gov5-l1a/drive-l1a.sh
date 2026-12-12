#!/bin/bash
# L1a driver: for each flood count N in CONFIGS run LEGS legs of the A-fresh runner (AF_FLOODS=N), sample CPU, archive, clean g5l1-* only.
# The slot lock must already be held (take-slot.sh). Releases it at the end unless KEEP_LOCK=1.
export TZ=America/New_York
L1=/data/blockchain/gov5-work/l1a; W=/data/blockchain/wr-logs; R=/data/n42-build/perf/gov5/runs/L1a; D=$L1/drive.log
CONFIGS=${CONFIGS:-"20 48"}; LEGS=${LEGS:-"B1 B2 B3"}
say(){ echo "$(date '+%F %T') $*" >> $D; }
killfleet(){
  for p in $(pgrep -f "/data/blockchain/gov5-work/n42-r100a .*g5l1-"); do kill -TERM $p; done
  for i in $(seq 1 90); do pgrep -f "/data/blockchain/gov5-work/n42-r100a .*g5l1-" >/dev/null || break; sleep 2; done
  pgrep -f "l1a/agree.sh" | xargs -r kill -TERM
  for p in $(pgrep -x txflood-n26b); do case "$(readlink /proc/$p/exe)" in */gov5-work/txflood-n26b) kill -TERM $p;; esac; done
}
rmdirs(){ # archive logs of every g5l1 datadir, then delete (own prefix only)
  local tag=$1
  for d in /data/blockchain/g5l1-*-node[0-6] /data/blockchain/g5l1-done-*-node[0-6]; do
    [ -d "$d" ] || continue
    case "$(basename $d)" in g5l1-base-*) continue;; esac
    mkdir -p $R/$tag/leftover/$(basename $d); cp -a $d/log/. $R/$tag/leftover/$(basename $d)/ 2>/dev/null; cp -f $d/run.err $d/run.log $R/$tag/leftover/$(basename $d)/ 2>/dev/null
    rm -rf "$d"
  done
  rm -rf /dev/shm/g5l1-frames-lights /dev/shm/g5l1-frames-n0 /dev/shm/g5l1-frames-home-unused $W/g5l1-floods
}
final(){
  killfleet; pkill -f l1a/sampler.py
  rmdirs final
  rm -rf /data/blockchain/g5l1-base-node[0-6]
  say "procs left: $(pgrep -f 'n42-r100a|txflood-n26b' | wc -l); ports listening: $(for p in 20012 20018 9100 9106 29790 32000 32006; do ss -ltn "( sport = :$p )" | tail -n +2; done | wc -l)"
  [ "${KEEP_LOCK:-0}" = 1 ] || { rm -r /data/n42-build/perf/SLOT.lock && say "SLOT.lock released"; }
}
trap 'say "driver trap"; final' INT TERM
mkdir -p $R
say "driver start configs=[$CONFIGS] legs=[$LEGS]; load $(cat /proc/loadavg); mem avail $(awk '/MemAvailable/{print int($2/1048576)}' /proc/meminfo)G; top: $(ps -eo pcpu,comm --sort=-pcpu | sed -n 2,5p | tr -s ' ' | tr '\n' ';')"
rm -f $W/g5l1.log
setsid nohup python3 $L1/sampler.py $R/sampler.log >/dev/null 2>&1 < /dev/null &
if [ ! -d /data/blockchain/g5l1-base-node0/chaindata ]; then
  nice -n 19 $L1/prep-l1a.sh /data/blockchain/g5l1-base-node >> $D 2>&1 || { say "prep failed"; final; exit 1; }
fi
for N in $CONFIGS; do
  tag=cfg$N; mkdir -p $R/$tag
  say "== config $N floods start"
  rmdirs pre-$N
  for i in 0 1 2 3 4 5 6; do for s in qs A2 A3 A4; do
    case $s in qs) t=/data/blockchain/g5l1-qs-node$i;; *) t=/data/blockchain/g5l1-prep-$s-node$i;; esac
    cp -a --reflink=always /data/blockchain/g5l1-base-node$i $t || { say "reflink copy failed $t"; final; exit 1; }
  done; done
  say "config $N: sets prepared"
  setsid nohup $L1/agree.sh $W/g5l1-agree-$N.log >/dev/null 2>&1 < /dev/null &
  SLOT_START=$(cat $L1/slot_start) AF_FLOODS=$N G5AF_LEGS="$LEGS" LEG_BUDGET_SEC=${LEG_BUDGET_SEC:-700} AF_DECAY=${AF_DECAY:-180} \
    taskset -c 0-98,100-226,228-255 bash $L1/run-l1a.sh > $W/g5l1-runner-$N.out 2>&1 < /dev/null
  say "config $N runner exit: $(grep -E 'ROUND|SLOT GUARD' $W/g5l1.log | tail -3 | tr '\n' '|')"
  pgrep -f "l1a/agree.sh" | xargs -r kill -TERM
  legs=$(ls -d $W/g5l1-B? 2>/dev/null)
  python3 /data/blockchain/wr-logs/qs-scratch/r101/scripts/legmix.py $legs > $R/$tag/legmix.txt 2>&1
  cat $R/$tag/legmix.txt >> $D
  cp -a $W/g5l1.log $W/g5l1-runner-$N.out $W/g5l1-agree-$N.log $W/g5l1-vm.log $W/g5l1-mem.log $R/$tag/ 2>/dev/null
  for l in $legs; do cp -a $l $R/$tag/; done; cp -a $W/g5l1-floods $R/$tag/floods 2>/dev/null
  say "config $N agreement: $(grep -c 'distinct=1' $W/g5l1-agree-$N.log) samples distinct=1, $(grep -vc 'distinct=1' $W/g5l1-agree-$N.log) other"
  killfleet
  rmdirs $tag
  mkdir -p $W/g5l1-old-$N; mv $W/g5l1.log $W/g5l1.lastleg $W/g5l1-B? $W/g5l1-vm.log $W/g5l1-mem.log $W/g5l1-runner-$N.out $W/g5l1-agree-$N.log $W/g5l1-old-$N/ 2>/dev/null
  say "== config $N done"
done
cp -a $L1/drive.log $R/ 2>/dev/null
final
( cd $R && find . -type f -not -name SHA256SUMS | sort | xargs sha256sum > SHA256SUMS )
say "DRIVER DONE"
