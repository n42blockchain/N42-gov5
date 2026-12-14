#!/bin/bash
# Session-3 launcher: checks scripts and binary sha256 BEFORE touching the lock, then yields to WAITING.* of others, then takes the slot.
cd /data/blockchain/gov5-work/l1a
export GOTOOLCHAIN=local TMPDIR=/data/blockchain/gov5-work/tmp GOTMPDIR=/data/blockchain/gov5-work/tmp
export DRIVER=drive-s9.sh SLOT_MAX_SEC=${SLOT_MAX_SEC:-5250} LEG_BUDGET_SEC=${LEG_BUDGET_SEC:-760}
export SEQ=${SEQ:-"Cx1 S12lx1 Cx1 S12lx1 Cx1 S12lx1"} KEEP_CORPUS=${KEEP_CORPUS:-1} TAGP=${TAGP:-s5-}
export LOCKCASE=${LOCKCASE:-"gov5 S1+S2 session ${SESSION:-5}: long-corpus S12 vs control, n42-s2c"}
for f in ./drive-s9.sh ./run-s3.sh ./n42-e1-wrapper-s3.sh ./prep-l1a.sh ./agree.sh ./take-slot.sh ./sampler5.py; do
  [ -r "$f" ] || { echo "MISSING $f" > take.log; exit 1; }
  case $f in *.sh) [ -x "$f" ] && bash -n "$f" || { echo "NOT EXEC/SYNTAX $f" > take.log; exit 1; };; esac
done
[ "$(sha256sum /data/blockchain/gov5-work/n42-s2c | cut -c1-64)" = "$(cat /data/blockchain/gov5-work/l1a/s2c.sha256)" ] || { echo "n42-s2 sha mismatch" > take.log; exit 1; }
[ "$(sha256sum /data/blockchain/gov5-work/txflood-s2 | cut -c1-16)" = 1a2aaf2629fc1bbb ] || { echo "txflood-s2 sha mismatch" > take.log; exit 1; }
P=/data/n42-build/perf
# yield: wait until the slot is free and nobody else is waiting (max 4 h)
t0=$(date +%s)
while :; do
  others=$(ls $P/WAITING.* 2>/dev/null | grep -v WAITING.gov5 | wc -l)
  [ "$others" = 0 ] && [ ! -d $P/SLOT.lock ] && break
  [ $(( $(date +%s) - t0 )) -gt 14400 ] && break
  [ -f $P/WAITING.gov5 ] || date -u +%FT%TZ > $P/WAITING.gov5; sleep 60
done
./take-slot.sh "$LOCKCASE" ${LOCKMIN:-88} > take.log 2>&1
./$DRIVER; [ -n "${AFTER:-}" ] && . $AFTER
