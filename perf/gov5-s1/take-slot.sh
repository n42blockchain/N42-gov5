#!/bin/bash
# L1a: wait for the perf slot (WAITING.gov5 while waiting), take it atomically, write the info file.
# usage: take-slot.sh "<case text>" [minutes<=90]
export TZ=America/New_York
mins=${2:-85}
[ -f /data/n42-build/perf/WAITING.gov5 ] || date -u +%FT%TZ > /data/n42-build/perf/WAITING.gov5
until mkdir /data/n42-build/perf/SLOT.lock 2>/dev/null; do sleep 15; done
wl=$(for w in /data/n42-build/perf/WAITING.*; do [ -f "$w" ] && echo "$(basename $w)=$(head -1 $w 2>/dev/null) mtime=$(date -u -r $w +%FT%TZ)"; done | tr '\n' ' ')
rm -f /data/n42-build/perf/WAITING.gov5
s=$(date -u +%FT%TZ); e=$(date -u -d "+$mins min" +%FT%TZ)
tok="$PPID-$$-$(date +%s%N)"; echo "$tok" > /data/blockchain/gov5-work/l1a/slot_token.$PPID
printf 'owner=gov5\ncase=%s\nstart=%s\nexpected_end=%s\ntoken=%s\nwaiting_at_take=%s\n' "$1" "$s" "$e" "$tok" "$wl" > /data/n42-build/perf/SLOT.lock/info
date +%s > /data/blockchain/gov5-work/l1a/slot_start
echo "TOOK SLOT $s (expected_end $e)"
