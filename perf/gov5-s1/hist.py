import sys,json,glob
import sys; R=sys.argv[1]
for t in sys.argv[2:]:
    last=None; mx=0
    for l in open(f'{R}/{t}/g5l1-B1/node0/n42.log',errors='replace'):
        if '"msg":"ingest frames"' in l:
            j=json.loads(l); last=j; mx=max(mx,j.get('recoverPending',0))
    print(t,'recovered',last['recovered'],'recoverPending max',mx,'accepted',last['accepted'],'busy',last['busy'],'committed',last['committed'])
    print('  readyLocal',last['readyLocal']); print('  readyAttested',last['readyAttested'])
