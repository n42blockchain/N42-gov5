#!/bin/bash
# Stripped restart-safety run. usage: run-plain.sh <variant plain|p1>  (caller holds the slot)
# Binary: main 37710421b build. NO perf env: only N42_MDBX_MAPSIZE_GB (7 nodes on one box). Bench validator keys only.
V=$1; export TZ=America/New_York
L=/data/blockchain/gov5-work/l1a; BIN=/data/blockchain/gov5-work/n42-main-3771; FL=/data/blockchain/gov5-work/txflood-gl
OUT=$L/plain-$V; mkdir -p $OUT; R=$OUT/result.txt; : > $R
say(){ echo "$(date +%T) $*" | tee -a $R; }
PFX=/data/blockchain/g5plain-$V-node; TS=$(date +%H%M); KEEP=/data/blockchain/wr-logs/keep-plain-$V-$TS-node0
case $V in plain) GEN=$L/genesis-9442.json;; p1|p1load) GEN=$L/genesis-p1-plain.json;; *) exit 2;; esac
[ -e ${PFX}0 ] && { say "exists ${PFX}0"; exit 1; }
say "variant=$V genesis=$(basename $GEN) sha256=$(sha256sum $GEN|cut -c1-16) bin sha256=$(sha256sum $BIN|cut -c1-16) uptime:$(uptime|sed 's/.*load/load/')"
# clean env for the node processes: nothing N42_* except the map size
for n in $(env | grep -o '^N42_[A-Z0-9_]*'); do unset $n; done
export QS_ROOT=/data/blockchain QS_VALIDATORS=$HOME/qs-validators.md QS_UDP_BASE=31000 QS_CHAIN=private QS_PROFILE_CONTENTION=0 QS_MOBILEVERIFY=1
ulimit -n 65536
AF_GENESIS=$GEN AF_BIN=$BIN $L/prep-l1a.sh $PFX >> $R 2>&1 || { say "prep failed"; exit 1; }
cd $L/scripts-qs; export QS_NODE_ROOT=$PFX; source ./qs-env.sh; unset N42_TXINDEX_TAIL; export N42_MDBX_MAPSIZE_GB=64
# main refuses to propose with no vote journal and no floor source (AM43); a fresh chain gets the operator floor 1, as the live launcher passes one
export QS_EXTRA_ARGS="--consensus.vote-floor 1"
set +e +u +o pipefail; qs_load_validators
case $V in plain) GASL=21000;; *) GASL=250000;; esac  # P1: a transfer that creates an account pays EIP-8037 state gas 183600 (params StateBytesPerNewAccount 120 x 1530)
PIDS=(); for i in 0 1 2 3 4 5 6; do qs_launch_node $i $BIN >> $R 2>&1; done
sleep 5; say "node pids: $(for i in 0 1 2 3 4 5 6; do qs_node_pid $i || echo dead$i; done | tr '\n' ' ')"
rpc(){ curl -s -m 5 -H 'content-type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"eth_blockNumber","params":[]}' http://127.0.0.1:20012 | sed -n 's/.*"result":"0x\([0-9a-f]*\)".*/\1/p'; }
head_(){ local h; h=$(rpc); [ -n "$h" ] && echo $((16#$h)) || echo -1; }
t0=$SECONDS; while [ $(head_) -lt 3 ] && [ $((SECONDS-t0)) -lt 120 ]; do sleep 5; done
say "head after start: $(head_) ($((SECONDS-t0)) s)"
if [ $(head_) -lt 3 ]; then say "FAIL-FAST: head $(head_) after 120 s, aborting variant"; grep -a '"level":"warning"' ${PFX}0/log/n42.log | tail -5 | cut -c1-250 | tee -a $R; kill -TERM $FP 2>/dev/null; for i in 6 5 4 3 2 1 0; do qs_stop_node $i 120 >> $R 2>&1; done; exit 3; fi
sleep 30; P0=$(qs_node_pid 0)
tr '\0' '\n' < /proc/$P0/environ | grep -E '^(N42_|GO|QS_|OMP)' | sed 's/\(KEY[A-Z_]*\)=.*/\1=<redacted>/' > $OUT/node0-env.txt
say "node0 N42_/GO env at +30s ($(wc -l < $OUT/node0-env.txt) lines): $(tr '\n' ' ' < $OUT/node0-env.txt)"
if [ $(head_) -lt 5 ]; then say "chain not advancing (head $(head_)); tail node0 err:"; tail -5 ${PFX}0/run.err | cut -c1-300 | tee -a $R; fi
setsid $FL -rpc http://127.0.0.1:20012 -senders 200 -pertx 150 -chainid 9442 -gaslimit $GASL -gasprice 3000000000 -rpcbatch 100 -conc 8 >$OUT/flood.out 2>$OUT/flood.err </dev/null &
FP=$!; say "txflood pid $FP gaslimit $GASL"
t0=$SECONDS; TARGET=$(( $(head_) + 200 ))
while [ $(head_) -lt $TARGET ] && [ $((SECONDS-t0)) -lt 1500 ]; do sleep 10; done
HEAD=$(head_); say "head before stop: $HEAD ($((SECONDS-t0)) s); flood tail: $(tail -2 $OUT/flood.out | tr '\n' ' ' | cut -c1-200)"
kill -TERM $FP 2>/dev/null; sleep 2
for i in 6 5 4 3 2 1 0; do qs_stop_node $i 300 >> $R 2>&1 || say "node $i did not stop clean"; done
TXL=$(grep -ao '"txs":[0-9]*' ${PFX}0/log/n42.log | cut -d: -f2); NB=$(echo "$TXL" | grep -c .); NL=$(echo "$TXL" | awk '$1>0' | grep -c .); say "LOAD: $NB blocks logged, $NL with txs; txs/block over loaded blocks: max $(echo "$TXL" | sort -n | tail -1), mean $(echo "$TXL" | awk '$1>0{s+=$1;n++}END{if(n)printf "%.0f",s/n; else print 0}'); flood err: $(tail -1 $OUT/flood.err 2>/dev/null | cut -c1-160)"
[ "$NL" -lt 20 ] && say "LOAD INVALID: fewer than 20 blocks carried transactions, this variant is an IDLE-chain result"
say "all stopped; clean-stop log tail node0: $(tail -1 ${PFX}0/log/n42.log 2>/dev/null | cut -c1-160)"
for i in 0 1 2 3 4 5 6; do mkdir -p $OUT/logs$i; cp -a ${PFX}$i/run.log ${PFX}$i/run.err $OUT/logs$i/ 2>/dev/null; cp -a ${PFX}$i/log $OUT/logs$i/ 2>/dev/null; done
rm -rf $KEEP; mv ${PFX}0 $KEEP; say "ORIGINAL node0 datadir moved (not copied) to $KEEP ($(du -sh $KEEP|cut -f1)); pristine, tests below run on reflink copies"
for i in 1 2 3 4 5 6; do rm -rf ${PFX}$i; done
# test A: restart node0 alone on a copy of the original
CP=/data/blockchain/g5plain-$V-rs-node; rm -rf ${CP}0; cp -a --reflink=auto $KEEP ${CP}0
export QS_NODE_ROOT=$CP; qs_launch_node 0 $BIN >> $R 2>&1; sleep 60
FAIL=0
PA=$(qs_node_pid 0) && say "restart-alone: node0 alive pid $PA after 60s; head $(head_)" || { say "restart-alone: node0 NOT running after 60s; err: $(grep -a 'reload failed\|inconsistent\|Fatal' ${CP}0/run.err ${CP}0/run.log 2>/dev/null | head -3 | cut -c1-300)"; FAIL=1; }
NERR=$(cat ${CP}0/run.log ${CP}0/run.err ${CP}0/log/n42.log 2>/dev/null | grep -a -c 'forest reload failed\|twig metadata inconsistent'); say "restart-alone reload-error lines on COPY: $NERR"; [ "$NERR" != 0 ] && FAIL=1
qs_stop_node 0 300 >> $R 2>&1
cp -a ${CP}0/run.log ${CP}0/run.err $OUT/ 2>/dev/null
# test B: qs-replay --replay.scan on a fresh copy
rm -rf ${CP}0; cp -a --reflink=auto $KEEP ${CP}0
timeout 900 $BIN qs-replay --data.dir ${CP}0 --chain private --profile n42 --replay.scan --replay.depth 128 2>&1 | grep -a -v '^dxb_' | tail -15 | cut -c1-300 > $OUT/scan.out; rc=${PIPESTATUS[0]}; say "scan rc=$rc: $(tail -4 $OUT/scan.out | tr '\n' '|' | cut -c1-600)"
rm -rf ${CP}0
if [ "$rc" != 0 ] && grep -aq "refused on a Profile-1 datadir" $OUT/scan.out; then say "scan NOT APPLICABLE: qs-replay refuses a P1 validator datadir by design (AM41/AM35), not a data fault"; rc=0; fi
[ "$rc" != 0 ] && FAIL=1
if [ $FAIL = 1 ]; then
  EV=/data/blockchain/wr-logs/evidence-plain-$V-$TS-node0; rm -rf $EV; cp -a --reflink=auto $KEEP $EV; say "copy test FAILED: evidence reflink of the original kept at $EV; now restarting node0 alone on the ORIGINAL ($KEEP)"
  export QS_NODE_ROOT=${KEEP%0}; qs_launch_node 0 $BIN >> $R 2>&1; sleep 60
  PO=$(qs_node_pid 0) && say "ORIGINAL restart-alone: alive pid $PO; head $(head_)" || say "ORIGINAL restart-alone: NOT running"
  say "ORIGINAL reload-error lines: $(cat $KEEP/run.log $KEEP/run.err $KEEP/log/n42.log 2>/dev/null | grep -a -c 'forest reload failed\|twig metadata inconsistent') (copy vs original: same result = data really inconsistent; different = copy-induced)"
  qs_stop_node 0 300 >> $R 2>&1
else say "copy tests passed; original not restarted"; fi
say "procs left: $(pgrep -x 'n42-main-3771' | wc -l) nodes, $(pgrep -x txflood-s2 | wc -l) floods"
say "DONE variant=$V original kept: $KEEP"
