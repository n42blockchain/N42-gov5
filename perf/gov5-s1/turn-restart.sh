#!/bin/bash
# One gov5 turn (order confirmed by the perf coordinator 2026-12-13): main build + plain/P1 reload test.
# Waits only for SLOT.lock to clear (rs releases to gov5 by ruling), takes <=90 min, releases by token.
export TZ=America/New_York GOTOOLCHAIN=local TMPDIR=/data/blockchain/gov5-work/tmp GOTMPDIR=/data/blockchain/gov5-work/tmp
L=/data/blockchain/gov5-work/l1a; P=/data/n42-build/perf; B=$L/build-main.out; O=$L/queue-plain.out; : > $B; : > $O
sleep 120; until [ -z "$(ls $P/WAITING.* 2>/dev/null | grep -v WAITING.gov5)" ] && [ ! -d $P/SLOT.lock ]; do [ -f $P/WAITING.gov5 ] || date -u +%FT%TZ > $P/WAITING.gov5; sleep 60; done  # rerun after the harness fix: yield to every other waiter
$L/take-slot.sh "gov5 restart-safety turn: build main 37710421b + plain/Profile-1 reload test (coordinator order)" 90 >> $B 2>&1
set -o pipefail
( cd /data/blockchain/gov5-work/wt-main && nice -n 19 go vet -tags nosqlite,noboltdb ./cmd/n42/ ./lib/qmdb/ ./internal/ && nice -n 19 go build -tags nosqlite,noboltdb -o /data/blockchain/gov5-work/n42-main-3771 ./cmd/n42 ) >> $B 2>&1
rc=$?; echo "EXIT=$rc" >> $B; sha256sum /data/blockchain/gov5-work/n42-main-3771 >> $B 2>&1
if [ $rc = 0 ]; then for v in plain p1; do bash $L/run-plain.sh $v >> $O 2>&1; echo "run-plain $v rc=$?" >> $O; done; else echo "build failed, no reload test" >> $O; fi
$L/release-slot.sh >> $O 2>&1
