#!/usr/bin/env bash
# A-fresh: create 7 node datadirs from the fresh bench genesis (n42 init --chain private) and place the
# qs fleet's simulated bench validator keys (~/qs-validators.md, seed 0x42..42) and loopback libp2p keys.
# Prints no key material.   prep-afresh.sh <prefix>   e.g. /data/blockchain/g5af-qs-node
set -euo pipefail
PREFIX=$1
GENESIS=${AF_GENESIS:-/data/blockchain/gov5-work/afresh/genesis-9442.json}
BIN=${AF_BIN:-/data/blockchain/gov5-work/n42-r100a}
cd /data/blockchain/gov5-work/afresh/scripts-qs
source ./env-linux.sh >/dev/null 2>&1
export QS_NODE_ROOT=$PREFIX
source ./qs-env.sh
qs_load_validators
for i in 0 1 2 3 4 5 6; do
  d="$PREFIX$i"
  [[ -e $d ]] && { echo "exists: $d (refusing)"; exit 1; }
  N42_MDBX_MAPSIZE_GB=320 GOMAXPROCS=4 "$BIN" init --data.dir "$d" --chain private --profile n42 "$GENESIS" > "/data/blockchain/gov5-work/afresh/init-$(basename "$d").log" 2>&1 \
    || { echo "init failed: $d (see init-$(basename "$d").log)"; exit 1; }
  qs_place_keys "$i"
  chmod 600 "$d/network-keys"
  echo "prepared $d ($(grep -o 'Successfully wrote genesis state[^}]*' "/data/blockchain/gov5-work/afresh/init-$(basename "$d").log" | grep -o '"hash":"0x[0-9a-f]*"' | head -1))"
done
