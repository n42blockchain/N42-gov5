#!/usr/bin/env python3
# Build a Profile-1 bench genesis from genesis-f72's alloc and validator set (bench keys only).
# Shape follows internal/testdata/profile1/am39/genesis-mxa1-am39.json. Prints counts only.
import json,sys
src=json.load(open('/data/blockchain/gov5-work/l1a/genesis-9442.json'))
am=json.load(open('/data/blockchain/gov5-work/wt-main/internal/testdata/profile1/am39/genesis-mxa1-am39.json'))
hs=src['config']['hotstuff']
cfg={k:v for k,v in am['config'].items() if k!='hotstuff'}
cfg['chainId']=9442
h=dict(am['config']['hotstuff'])
h['validators']=hs['validators']
h['committeePool']=dict(hs['committeePool'],); h['committeePool'].pop('enabled',None)
h['devFaucetAddress']=hs['devFaucetAddress']
h['blockIntervalMs']=1000
h['baseTimeoutMs']=6000; h['maxTimeoutMs']=30000
cfg['hotstuff']=h
g={k:v for k,v in am.items() if k not in('alloc','config')}
g['config']=cfg; g['alloc']=src['alloc']
json.dump(g,open(sys.argv[1],'w'))
print('p1 genesis: alloc',len(g['alloc']),'validators',len(h['validators']),'chainId',cfg['chainId'])
