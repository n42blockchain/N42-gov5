#!/bin/bash
# After w2par (pid 399599) is done: one S12l x1 leg with node0 datadir kept, then the serial replay check in the same slot (yields to WAITING.*).
cd /data/blockchain/gov5-work/l1a
while kill -0 399599 2>/dev/null; do sleep 20; done
sleep 120
export SESSION=10 TAGP=s10- KEEP_CORPUS=1 SEQ="S12lx1" KEEP_NODE0=1 KEEP_LOCK=1 AFTER=./serial-replay.sh LOCKMIN=70 LOCKCASE="gov5 S12l leg + serial replay root check (node0 datadir copy), n42-s2c"
: > take.log
exec ./go-s10.sh
