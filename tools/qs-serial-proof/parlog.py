#!/usr/bin/env python3
"""Per-block parallel-path hit counters from a perf node's log dir.

usage: parlog.py LOGDIR [FROM TO]
Reads the "parallel block" lines (one per block that went through
ProcessParallel; blocks on the serial Process path print none) of n42.log and
its rotated .gz siblings, and the txs of "blockimport phases", then prints
per-block counters for FROM..TO and a summary. Prints no secrets.
"""
import glob, gzip, json, sys

def lines(d):
    for p in sorted(glob.glob(d + "/n42*.log*")):
        op = gzip.open if p.endswith(".gz") else open
        with op(p, "rt", errors="replace") as f:
            for l in f:
                if '"parallel block"' in l or '"blockimport phases"' in l:
                    try: yield json.loads(l)
                    except ValueError: pass

def main():
    d = sys.argv[1]
    lo = int(sys.argv[2]) if len(sys.argv) > 2 else 0
    hi = int(sys.argv[3]) if len(sys.argv) > 3 else 1 << 62
    par, imp = {}, {}
    for r in lines(d):
        n = r.get("n")
        if n is None or not lo <= n <= hi: continue
        (par if r["msg"] == "parallel block" else imp)[n] = r
    loaded = sorted(n for n, r in imp.items() if r.get("txs", 0) > 0)
    print("block\ttxs\tparallel\tfallback\tlanesUsed\tfastTx\tdirectTx\tplanTx\texecutions\taborts\tfailed")
    tot = dict(blocks=0, par=0, fb=0, lanes=0, txs=0, fast=0, direct=0, plan=0, parTxs=0)
    for n in loaded:
        r = par.get(n)
        t = imp[n]["txs"]
        tot["blocks"] += 1; tot["txs"] += t
        if r is None:
            print(f"{n}\t{t}\t0\t-\t-\t-\t-\t-\t-\t-\t-"); continue
        tot["par"] += 1; tot["parTxs"] += r.get("txs", 0)
        tot["fb"] += bool(r.get("fallback")); tot["lanes"] += bool(r.get("lanesUsed"))
        tot["fast"] += r.get("fastTx", 0); tot["direct"] += r.get("directTx", 0); tot["plan"] += r.get("planTx", 0)
        print(f"{n}\t{t}\t1\t{r.get('fallback')}\t{r.get('lanesUsed')}\t{r.get('fastTx')}\t{r.get('directTx')}\t{r.get('planTx')}\t{r.get('executions')}\t{r.get('aborts')}\t{r.get('failed')}")
    print(f"# loaded blocks {tot['blocks']} ({tot['txs']} txs): on the parallel path {tot['par']} ({tot['parTxs']} txs), "
          f"fallback-to-serial {tot['fb']}, lanes used {tot['lanes']}, fastTx {tot['fast']}, directTx {tot['direct']}, planTx {tot['plan']}", file=sys.stderr)

main()
