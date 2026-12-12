#!/bin/bash
cd /data/blockchain/gov5-work/l1a
export GOTOOLCHAIN=local TMPDIR=/data/blockchain/gov5-work/tmp GOTMPDIR=/data/blockchain/gov5-work/tmp
./take-slot.sh "$LOCKCASE" ${LOCKMIN:-88} > take.log 2>&1
./${DRIVER:-drive-l1x.sh}
