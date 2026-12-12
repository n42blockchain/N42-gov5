#!/usr/bin/env python3
# L1a sampler: once a second, CPU-tick sums per process group (floods, node0, nodes1-6) and per-CPU busy ticks.
# Output: one line per second: epoch_ms nflood floodTicks n0Ticks lightTicks barrierMtime | 256 per-cpu busy ticks (non-idle, non-iowait)
import os, sys, time, glob
out = open(sys.argv[1], 'a', buffering=1)
barrier_glob = '/data/blockchain/wr-logs/g5l1-barrier-*'
def ticks(pid):
    try:
        f = open('/proc/%s/stat' % pid).read()
        f = f[f.rindex(')') + 2:].split()
        return int(f[11]) + int(f[12])
    except Exception:
        return 0
def procs():
    fl, nodes = [], {}
    for p in os.listdir('/proc'):
        if not p.isdigit():
            continue
        try:
            exe = os.readlink('/proc/%s/exe' % p)
        except Exception:
            continue
        if exe.endswith('/txflood-n26b') or exe.endswith('/txflood-l1c'):
            fl.append(p)
        elif exe.endswith('/n42-r100a') or exe.endswith('/n42-l1c'):
            try:
                cl = open('/proc/%s/cmdline' % p, 'rb').read().split(b'\0')
                for i, a in enumerate(cl):
                    if a == b'--data.dir' and i + 1 < len(cl):
                        d = cl[i + 1].decode()
                        if 'g5l1-qs-node' in d:
                            nodes[int(d.split('node')[-1])] = p
            except Exception:
                pass
    return fl, nodes
nxt = time.time()
while True:
    nxt += 1
    fl, nodes = procs()
    ft = sum(ticks(p) for p in fl)
    n0 = ticks(nodes.get(0, 0)) if 0 in nodes else 0
    lt = sum(ticks(p) for i, p in nodes.items() if i != 0)
    bm = 0
    for b in glob.glob(barrier_glob):
        try:
            bm = max(bm, int(os.stat(b).st_mtime))
        except Exception:
            pass
    cpus = []
    for l in open('/proc/stat'):
        if l.startswith('cpu') and l[3].isdigit():
            v = l.split()
            u, n, s, idle, io, irq, sirq, steal = (int(x) for x in v[1:9])
            cpus.append(u + n + s + irq + sirq)
    out.write('%d %d %d %d %d %d | %s\n' % (time.time() * 1000, len(fl), ft, n0, lt, bm, ' '.join(map(str, cpus))))
    d = nxt - time.time()
    if d > 0:
        time.sleep(d)
