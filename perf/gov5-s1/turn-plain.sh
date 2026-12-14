#!/bin/bash
# gov5 turn (coordinator 12-14): plain variant + loaded P1 leg on main 37710421b; build the txflood -gaslimit tool first.
export TZ=America/New_York GOTOOLCHAIN=local TMPDIR=/data/blockchain/gov5-work/tmp GOTMPDIR=/data/blockchain/gov5-work/tmp
L=/data/blockchain/gov5-work/l1a; P=/data/n42-build/perf; O=$L/queue-plain2.out; : > $O
until [ ! -d $P/SLOT.lock ]; do [ -f $P/WAITING.gov5 ] || date -u +%FT%TZ > $P/WAITING.gov5; sleep 20; done  # next after the current holder, ahead of the other waiters (coordinator)
$L/take-slot.sh "gov5 short turn: plain variant + loaded P1 leg, reload test on main 37710421b (coordinator 12-14)" 20 >> $O 2>&1 || { echo "take failed" >> $O; exit 1; }
set -o pipefail
( cd /data/blockchain/gov5-work/wt-s2 && nice -n 19 go vet -tags nosqlite,noboltdb ./cmd/txflood/ && nice -n 19 go build -p 8 -tags nosqlite,noboltdb -o /data/blockchain/gov5-work/txflood-gl ./cmd/txflood ) >> $O 2>&1
rc=$?; echo "txflood build EXIT=$rc" >> $O
if [ $rc = 0 ]; then for v in ${VARIANTS:-plain p1load}; do bash $L/run-plain.sh $v >> $O 2>&1; echo "run-plain $v rc=$?" >> $O; done; fi
$L/release-slot.sh >> $O 2>&1
