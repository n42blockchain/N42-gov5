#!/bin/bash
# Short gov5 slot: compile and run TestW2ParallelMatchesSerial (+ vet of ./internal) on perf/g5-s2; yields to other waiters.
cd /data/blockchain/gov5-work/l1a
export TZ=America/New_York GOTOOLCHAIN=local TMPDIR=/data/blockchain/gov5-work/tmp GOTMPDIR=/data/blockchain/gov5-work/tmp
P=/data/n42-build/perf; O=/data/blockchain/gov5-work/l1a/w2par3.out; : > $O
until [ "$(ls $P/WAITING.* 2>/dev/null | grep -v WAITING.gov5 | wc -l)" = 0 ]; do [ -f $P/WAITING.gov5 ] || date -u +%FT%TZ > $P/WAITING.gov5; sleep 60; done
/data/blockchain/gov5-work/l1a/take-slot.sh "gov5 W2 parallel-vs-serial test (short, no fleet)" 25 >> $O 2>&1
cd /data/blockchain/gov5-work/wt-s2 && { N42_W2_DIR=/data/n42-build/perf/W2 nice -n 19 go test -tags nosqlite,noboltdb -run "TestW2ParallelMatchesSerial|TestCoreTProcessParallelMatchesSequential" -count=1 -v ./internal/ ; echo "EXIT=$?"; } >> $O 2>&1
grep -q "^EXIT=0" $O && { git -C /data/blockchain/gov5-work/wt-s2 push -q origin perf/g5-s2 && echo "PUSHED" >> $O; } || echo "NOT PUSHED (test exit != 0)" >> $O
/data/blockchain/gov5-work/l1a/release-slot.sh >> $O 2>&1
