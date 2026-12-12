#!/bin/bash
# Launcher that verifies every script is executable BEFORE the lock is taken.
cd /data/blockchain/gov5-work/l1a
export GOTOOLCHAIN=local TMPDIR=/data/blockchain/gov5-work/tmp GOTMPDIR=/data/blockchain/gov5-work/tmp
for f in "./${DRIVER:?}" ./run-s2.sh ./n42-e1-wrapper-s2.sh ./prep-l1a.sh ./agree.sh ./take-slot.sh; do
  [ -x "$f" ] || { echo "NOT EXECUTABLE: $f" > take.log; exit 1; }
  bash -n "$f" 2>/dev/null || [ "${f##*.}" != sh ] || { echo "SYNTAX: $f" > take.log; exit 1; }
done
./take-slot.sh "$LOCKCASE" ${LOCKMIN:-88} > take.log 2>&1
./${DRIVER}
