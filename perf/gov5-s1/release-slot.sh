#!/bin/bash
# Release the perf slot only if THIS caller's take-slot token (slot_token.$PPID) is the one in the lock's info file.
# owner=gov5 alone is not enough: another gov5 process may hold the lock.
L=/data/n42-build/perf/SLOT.lock; T=/data/blockchain/gov5-work/l1a/slot_token.$PPID
[ -f "$T" ] || { echo "release-slot: no token file for caller $PPID" >&2; exit 1; }
if [ "$(sed -n 's/^token=//p' $L/info 2>/dev/null)" = "$(cat $T)" ]; then rm -r $L; rm -f $T; echo "released"; else echo "release-slot: lock not ours, left alone" >&2; rm -f $T; exit 1; fi
