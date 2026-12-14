#!/bin/bash
# Waits for build-main.sh (pid in $1) and its EXIT=0, yields to every WAITING.*, takes ONE short slot, runs plain then p1.
export TZ=America/New_York; L=/data/blockchain/gov5-work/l1a; P=/data/n42-build/perf; O=$L/queue-plain.out; : > $O
while kill -0 $1 2>/dev/null; do sleep 20; done
grep -q '^EXIT=0' $L/build-main.out || { echo "build not ok: $(tail -3 $L/build-main.out)" >> $O; exit 1; }
sleep 150   # grace: build-main just released; give anyone waiting the slot first
until [ -z "$(ls $P/WAITING.* 2>/dev/null | grep -v WAITING.gov5)" ] && [ ! -d $P/SLOT.lock ]; do [ -f $P/WAITING.gov5 ] || date -u +%FT%TZ > $P/WAITING.gov5; sleep 60; done
$L/take-slot.sh "gov5 plain restart-safety: main 37710421b, plain + Profile-1 genesis, 7 bench nodes, small flood (~60 min)" 80 >> $O 2>&1
for v in plain p1; do bash $L/run-plain.sh $v >> $O 2>&1; echo "run-plain $v rc=$?" >> $O; done
$L/release-slot.sh >> $O 2>&1
