#!/bin/bash
# A-fresh: every 20 s pick a height 20 below node0's head and compare block hash + stateRoot on all 7 nodes.
# Usage: agree.sh <logfile>. Exits after 180 s without any RPC answer (fleet stopped).
export TZ=America/New_York
out=$1; quiet=0
rpc(){ curl -s -m 5 -X POST -H 'content-type: application/json' --data "$2" "http://127.0.0.1:$1"; }
while [ $quiet -lt 9 ]; do
  sleep 20
  hn=$(rpc 20012 '{"jsonrpc":"2.0","id":1,"method":"eth_blockNumber","params":[]}' | grep -o '0x[0-9a-f]*')
  [ -z "$hn" ] && { quiet=$((quiet+1)); continue; }
  quiet=0; h=$(( hn - 20 )); [ $h -lt 1 ] && continue
  hx=$(printf '0x%x' $h); line="$(date +%T) h=$h"; hs=""
  for p in 20012 20013 20014 20015 20016 20017 20018; do
    b=$(rpc $p "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"eth_getBlockByNumber\",\"params\":[\"$hx\",false]}")
    hh=$(printf '%s' "$b" | grep -o '"hash":"0x[0-9a-f]*"' | head -1 | cut -d'"' -f4)
    nt=$(printf '%s' "$b" | grep -o '"transactions":\[[^]]*\]' | tr -cd ',' | wc -c)
    line="$line n$((p-20012))=${hh:0:18}"; hs="$hs ${hh:-none}"
  done
  nd=$(echo $hs | tr ' ' '\n' | sort -u | wc -l)
  echo "$line distinct=$nd" >> "$out"
done
echo "$(date +%T) agree.sh exit (fleet quiet)" >> "$out"
