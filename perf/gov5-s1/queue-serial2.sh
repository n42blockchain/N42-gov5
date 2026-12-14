#!/bin/bash
# S12l x1 leg with node0 N42_QMDB_FLUSH_TWIG_SET=0 (so the persisted QMDB metadata is whole), keep node0 datadir, serial replay in the same slot.
cd /data/blockchain/gov5-work/l1a
export SESSION=11 TAGP=s11- KEEP_CORPUS=1 SEQ="S12lx1" KEEP_NODE0=1 KEEP_LOCK=1 AFTER=./serial-replay3.sh LOCKMIN=70 E1_EXEC_QMDB_TWIGSET=0 LOCKCASE="gov5 S12l leg (twig-set flush off) + serial replay root check, n42-s2c"
: > take.log
exec ./go-s10.sh
