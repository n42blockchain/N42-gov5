#!/bin/bash
# Step 1: W2 vector check on our EVM inside a short gov5 slot (no other lock may exist). Step 2: session 6 launcher (yields to WAITING.*).
cd /data/blockchain/gov5-work/l1a
export TZ=America/New_York GOTOOLCHAIN=local TMPDIR=/data/blockchain/gov5-work/tmp GOTMPDIR=/data/blockchain/gov5-work/tmp
O=/data/blockchain/gov5-work/l1a/w2check.out; : > $O
./take-slot.sh "gov5 W2 vector check on our EVM (short test, no fleet)" 20 >> $O 2>&1
{ cd /data/blockchain/gov5-work/wt-w2check && N42_W2_DIR=/data/n42-build/perf/W2 N42_W2_SENDERS=/data/n42-build/perf/W2/secp256k1/senders-g900000-18750.txt nice -n 19 go test -tags nosqlite,noboltdb -run "TestW2Vectors|TestW2SenderSet" -count=1 -v ./internal/vm/runtime/ ./cmd/txflood/ ; echo "EXIT=$?"; } >> $O 2>&1
grep -q "^owner=gov5" /data/n42-build/perf/SLOT.lock/info && rm -r /data/n42-build/perf/SLOT.lock
echo "lock released" >> $O
cd /data/blockchain/gov5-work/l1a
export SESSION=6 TAGP=s6- KEEP_CORPUS=1 SEQ="Cx1 S12i20x1 S12Lx1 S12i20x1 Cx1 S12i20x1 S12Lx1"
exec ./go-s5.sh
