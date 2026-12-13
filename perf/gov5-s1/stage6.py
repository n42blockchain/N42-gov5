#!/usr/bin/env python3
"""stage6.py <runs/L1a> <tag>...: node0 blockimport phases p50/p90 (ms) over steady full blocks"""
import sys, glob, gzip, json
R=sys.argv[1]
def opn(f): return gzip.open(f,'rt',errors='replace') if f.endswith('.gz') else open(f,errors='replace')
def pct(v,p): v=sorted(v); return v[min(len(v)-1,int(len(v)*p))] if v else 0
for tag in sys.argv[2:]:
    d=f'{R}/{tag}/g5l1-B1/node0'; imp={}
    for f in sorted(glob.glob(d+'/n42-*.log.gz'))+[d+'/n42.log']:
        for l in opn(f):
            if '"msg":"blockimport phases"' in l:
                j=json.loads(l); imp[j['n']]=j
    L=[n for n in imp if imp[n].get('txs',0)>100000]
    if not L: print(tag,'none'); continue
    t0=min(imp[n]['tMs'] for n in L)+30000; t1=max(imp[n]['tMs'] for n in L)-20000
    B=[imp[n] for n in sorted(imp) if t0<=imp[n]['tMs']<=t1 and imp[n].get('txs',0)==326000]
    out=[]
    for k in ('exec','root','rootApply','write','handWait','collect','total'):
        v=[b.get(k,0)/1000 for b in B]; out.append(f'{k} {pct(v,.5):.1f}/{pct(v,.9):.1f}')
    print(tag,len(B),'blocks |',' | '.join(out))
