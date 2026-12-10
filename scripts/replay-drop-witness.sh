#!/usr/bin/env bash
# replay-drop-witness.sh - drop the BlockWitness table from an existing
# replay-v2 target by copying it into a fresh directory (n42-drop-witness).
#
# Usage:
#   SRC=<datadir> DST=<new dir> [BIN=<path to n42-drop-witness>] \
#     scripts/replay-drop-witness.sh
#
#   SRC  the replay target datadir (holds chaindata/mdbx.dat), or a bare
#        chaindata dir. It is never written, moved or deleted.
#   DST  a directory that does not exist or is empty; it receives the copy.
#   BIN  the tool binary; default build/bin/n42-drop-witness relative to the
#        repository root (build it with
#        `go build -tags nosqlite,noboltdb -o build/bin/n42-drop-witness ./cmd/n42-drop-witness`).
#
# The script refuses if a process holds SRC open or DST is not empty, records
# size and mtime of SRC's mdbx.dat before and after the run and fails if they
# changed, and prints the manual swap steps. It never swaps directories.
set -euo pipefail

SRC="${SRC:?set SRC=<datadir>}"
DST="${DST:?set DST=<new dir>}"
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
BIN="${BIN:-$ROOT/build/bin/n42-drop-witness}"

[ -x "$BIN" ] || { echo "tool binary not found or not executable: $BIN" >&2; exit 2; }
[ -d "$SRC" ] || { echo "SRC is not a directory: $SRC" >&2; exit 2; }
if [ -f "$SRC/chaindata/mdbx.dat" ]; then
  DAT="$SRC/chaindata/mdbx.dat"
elif [ -f "$SRC/mdbx.dat" ]; then
  DAT="$SRC/mdbx.dat"
else
  echo "no mdbx.dat under $SRC or $SRC/chaindata" >&2; exit 2
fi
if [ -e "$DST" ] && [ -n "$(ls -A "$DST" 2>/dev/null)" ]; then
  echo "refusing: DST exists and is not empty: $DST" >&2; exit 2
fi

# Refuse if a node (or anything) uses SRC: any process with a file open under it
# or a command line naming it.
SRC_REAL="$(readlink -f "$SRC")"
held=""
for fd in /proc/[0-9]*/fd/*; do
  t="$(readlink "$fd" 2>/dev/null || true)"
  case "$t" in "$SRC_REAL"/*|"$SRC_REAL") held="$held ${fd#/proc/}";; esac
done
if [ -n "$held" ]; then
  echo "refusing: processes hold files under $SRC_REAL:$held" >&2; exit 2
fi
if pgrep -af "n42" 2>/dev/null | grep -F -- "$SRC_REAL" | grep -v "replay-drop-witness\|n42-drop-witness" >/dev/null; then
  echo "refusing: a n42 process names $SRC_REAL on its command line:" >&2
  pgrep -af "n42" | grep -F -- "$SRC_REAL" | grep -v "replay-drop-witness\|n42-drop-witness" >&2 || true
  exit 2
fi

stat_dat() { stat -c '%s %Y' "$DAT"; }
before="$(stat_dat)"
echo "before: size/mtime of $DAT = $before"

if ! "$BIN" --src "$SRC" --dst "$DST"; then
  echo "tool failed; DST may be partial, remove it before retrying: $DST" >&2
  exit 1
fi

after="$(stat_dat)"
echo "after : size/mtime of $DAT = $after"
if [ "$before" != "$after" ]; then
  echo "FAIL: source mdbx.dat changed during the run" >&2; exit 3
fi

echo
echo "source mdbx.dat : $(( ${before%% *} )) bytes"
echo "dst total       : $(du -sb "$DST" | cut -f1) bytes"
cat <<EOF

Done. The source is untouched. Next (manual, operator):
  1. stop every process on $SRC
  2. mv $SRC $SRC.bak
  3. mv $DST $SRC
  4. start the node and check it; once verified: rm -rf $SRC.bak
EOF
