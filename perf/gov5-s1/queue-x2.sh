#!/bin/bash
# Queue the x2 slot behind slot A: wait for its driver, leave a 5 min gap for other sessions, then go-s8 (which yields to WAITING.*).
cd /data/blockchain/gov5-work/l1a
while kill -0 4161190 2>/dev/null; do sleep 30; done
sleep 300
export SESSION=8 TAGP=s8- KEEP_CORPUS=1 SEQ="S12lx1 S12lx2 S12lx1 S12lx2 S12lx1" LOCKCASE="gov5 S12 x2 vs x1 (kept corpus via symlink), n42-s2c"
: > take.log
exec ./go-s8.sh
