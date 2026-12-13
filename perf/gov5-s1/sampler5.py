#!/usr/bin/env python3
# L1d sampler (1 Hz). Line: t=<ms> nf=<floods> ft=<flood ticks> n0..n6=<ticks per node> a0..a6=<RssAnon kB> s0..s6=<RssShmem kB> bm=<barrier mtime>
#  [fd0..fd6=<frame dir bytes, every 10 s>] | per-cpu non-idle ticks
import os, sys, time, glob
out = open(sys.argv[1], 'a', buffering=1)
def ticks(pid):
    try:
        f = open('/proc/%s/stat' % pid).read(); f = f[f.rindex(')') + 2:].split(); return int(f[11]) + int(f[12])
    except Exception: return 0
def rss(pid):
    a = s = 0
    try:
        for l in open('/proc/%s/status' % pid):
            if l.startswith('RssAnon:'): a = int(l.split()[1])
            elif l.startswith('RssShmem:'): s = int(l.split()[1])
    except Exception: pass
    return a, s
def dsize(p):
    t = 0
    try:
        for r, d, fs in os.walk(p):
            for f in fs:
                try: t += os.lstat(os.path.join(r, f)).st_size
                except Exception: pass
    except Exception: pass
    return t
def procs():
    fl, nodes = [], {}
    for p in os.listdir('/proc'):
        if not p.isdigit(): continue
        try: exe = os.readlink('/proc/%s/exe' % p)
        except Exception: continue
        if exe.endswith('/txflood-n26b') or exe.endswith('/txflood-l1c') or exe.endswith('/txflood-s2'): fl.append(p)
        elif exe.endswith('/n42-r100a') or exe.endswith('/n42-l1c') or exe.endswith('/n42-s1') or exe.endswith('/n42-s2') or exe.endswith('/n42-s2b'):
            try:
                cl = open('/proc/%s/cmdline' % p, 'rb').read().split(b'\0')
                for i, a in enumerate(cl):
                    if a == b'--data.dir' and i + 1 < len(cl):
                        d = cl[i + 1].decode()
                        if 'g5l1-qs-node' in d: nodes[int(d.split('node')[-1])] = p
            except Exception: pass
    return fl, nodes
nxt = time.time(); k = 0; fd = ''
while True:
    nxt += 1; k += 1
    fl, nodes = procs()
    ft = sum(ticks(p) for p in fl)
    nt = ' '.join('n%d=%d' % (i, ticks(nodes[i]) if i in nodes else 0) for i in range(7))
    ra = [rss(nodes[i]) if i in nodes else (0, 0) for i in range(7)]
    am = ' '.join('a%d=%d' % (i, ra[i][0]) for i in range(7)) + ' ' + ' '.join('s%d=%d' % (i, ra[i][1]) for i in range(7))
    if k % 10 == 1:
        fd = ' '.join('fd%d=%d' % (i, dsize('/dev/shm/g5l1-frames-lights/node%d' % i if i else '/data/blockchain/g5l1-qs-node0/framelog')) for i in range(7))
    bm = 0
    for b in glob.glob('/data/blockchain/wr-logs/g5l1-barrier-*'):
        try: bm = max(bm, int(os.stat(b).st_mtime))
        except Exception: pass
    cp = []
    for l in open('/proc/stat'):
        if l.startswith('cpu') and l[3].isdigit():
            v = l.split(); u, n, s, idle, io, irq, sirq = (int(x) for x in v[1:8]); cp.append(u + n + s + irq + sirq)
    out.write('t=%d nf=%d ft=%d %s %s bm=%d %s | %s\n' % (time.time() * 1000, len(fl), ft, nt, am, bm, fd, ' '.join(map(str, cp))))
    d = nxt - time.time()
    if d > 0: time.sleep(d)
