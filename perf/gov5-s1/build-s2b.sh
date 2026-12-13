#!/bin/bash
# Takes the perf slot, vets and tests the scan-limit change, builds n42-s2b, releases the lock (owner=gov5 only).
cd /data/blockchain/gov5-work/l1a
export TZ=America/New_York GOTOOLCHAIN=local TMPDIR=/data/blockchain/gov5-work/tmp GOTMPDIR=/data/blockchain/gov5-work/tmp
O=/data/blockchain/gov5-work/l1a/build-s2b.out; : > $O
./take-slot.sh "gov5 build+test n42-s2b (scan limit), no fleet" 30 >> $O 2>&1
rel(){ grep -q "^owner=gov5" /data/n42-build/perf/SLOT.lock/info && rm -r /data/n42-build/perf/SLOT.lock; echo "lock released" >> $O; }
trap rel EXIT
cd /data/blockchain/gov5-work/wt-s2 || exit 1
T="nosqlite,noboltdb"
set -o pipefail
{ nice -n 19 go vet -tags $T ./internal/frame/store/ ./internal/miner/ ./internal/ \
 && nice -n 19 go test -tags $T -count=1 ./internal/frame/store/ ./internal/miner/ \
 && nice -n 19 go test -tags $T -count=1 ./internal/ -run 'PerfS' \
 && nice -n 19 go build -tags $T -o /data/blockchain/gov5-work/n42-s2b ./cmd/n42 ; } >> $O 2>&1
echo "EXIT=$?" >> $O
sha256sum /data/blockchain/gov5-work/n42-s2b >> $O 2>&1
