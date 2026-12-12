#!/bin/bash
# lock session: wait for the slot, then run the driver (CONFIGS/LEGS from env)
cd /data/blockchain/gov5-work/l1a
export GOTOOLCHAIN=local TMPDIR=/data/blockchain/gov5-work/tmp GOTMPDIR=/data/blockchain/gov5-work/tmp
./take-slot.sh "L1a ingest supply sweep: floods ${CONFIGS:-20 48}, legs ${LEGS:-B1 B2 B3}, fresh genesis 9442" 88 > take.log 2>&1
./drive-l1a.sh
