#!/bin/bash
# After the W2 rerun is done: take a short slot, vet + test the N42_FRAME_LOG_SYNC change, build n42-s2c, release, push on exit 0, then queue slot A.
cd /data/blockchain/gov5-work/l1a
export TZ=America/New_York GOTOOLCHAIN=local TMPDIR=/data/blockchain/gov5-work/tmp GOTMPDIR=/data/blockchain/gov5-work/tmp
O=/data/blockchain/gov5-work/l1a/build-s2c.out; : > $O
while pgrep -x -f "/bin/bash ./w2-rerun.sh" >/dev/null; do [ -f /data/n42-build/perf/WAITING.gov5 ] || date -u +%FT%TZ > /data/n42-build/perf/WAITING.gov5; sleep 30; done
P=/data/n42-build/perf
until [ "$(ls $P/WAITING.* 2>/dev/null | grep -v WAITING.gov5 | wc -l)" = 0 ]; do [ -f $P/WAITING.gov5 ] || date -u +%FT%TZ > $P/WAITING.gov5; sleep 60; done
./take-slot.sh "gov5 build+test n42-s2c (frame log sync switch), no fleet" 30 >> $O 2>&1
rel(){ /data/blockchain/gov5-work/l1a/release-slot.sh; echo "lock released" >> $O; }
cd /data/blockchain/gov5-work/wt-s2 || { rel; exit 1; }
T="nosqlite,noboltdb"
set -o pipefail
{ nice -n 19 go vet -tags $T ./modules/rawdb/ ./internal/ \
 && nice -n 19 go test -tags $T -count=1 ./modules/rawdb/ -run 'FrameLog' \
 && nice -n 19 go test -tags $T -count=1 ./internal/ -run 'PerfS|PerfFrameLogSync' \
 && nice -n 19 go build -tags $T -o /data/blockchain/gov5-work/n42-s2c ./cmd/n42 ; } >> $O 2>&1
rc=$?
echo "EXIT=$rc" >> $O
sha256sum /data/blockchain/gov5-work/n42-s2c >> $O 2>&1
rel
[ $rc = 0 ] || exit 1
sha256sum /data/blockchain/gov5-work/n42-s2c | cut -c1-64 > /data/blockchain/gov5-work/l1a/s2c.sha256
git -C /data/blockchain/gov5-work/wt-s2 push -q origin perf/g5-s2 >> $O 2>&1; echo "PUSH rc=$?" >> $O
cd /data/blockchain/gov5-work/l1a; cp drive-s7.sh go-s7.sh build-s2c.sh n42-e1-wrapper-s3.sh sampler5.py /data/blockchain/gov5-work/wt-s1/perf/gov5-s1/ 2>/dev/null
git -C /data/blockchain/gov5-work/wt-s1 add -A perf/gov5-s1 && git -C /data/blockchain/gov5-work/wt-s1 commit -qm "perf(s1): slot A driver (frame log sync ceiling arms)" && git -C /data/blockchain/gov5-work/wt-s1 push -q origin perf/g5-s1
cd /data/blockchain/gov5-work/l1a || exit 1
export SESSION=7 TAGP=s7- KEEP_CORPUS=1 SEQ="S12lx1 S12nofsx1 S12nofsMx1 S12lx1 S12nofsx1 S12nofsMx1 S12lx1"
: > take.log
exec ./go-s7.sh
