#!/usr/bin/env python3
"""L1a analysis. usage: analyze.py <cfgdir> <sampler.log> [per-second-leg]
Per leg (node0 log): window like legmix (blocks with >100k txs, +30 s / -20 s), TPS, full share (txs==326000),
period p50, cycle fit period_ms = fixed + us_per_tx*txs/1000 (least squares, R2), admission (ingest frames, x500 tx),
ingest backlog (pending/recoverPending/busyDelta), CPU of floods/node0/light nodes and per-CPU spread from the sampler."""
import sys, glob, gzip, json, statistics as st, os, re, datetime
cfg = sys.argv[1]; samp = sys.argv[2]; FULL = int(os.environ.get("FULLTXS", "326000"))
def opn(f): return gzip.open(f, 'rt', errors='replace') if f.endswith('.gz') else open(f, errors='replace')
S = []  # sampler rows
for l in open(samp):
    a, b = l.split('|')
    v = a.split(); S.append((int(v[0]) / 1000.0, int(v[1]), int(v[2]), int(v[3]), int(v[4]), int(v[5]), [int(x) for x in b.split()]))
def fit(xs, ys):
    n = len(xs); mx = sum(xs) / n; my = sum(ys) / n
    sxx = sum((x - mx) ** 2 for x in xs); sxy = sum((x - mx) * (y - my) for x, y in zip(xs, ys))
    if sxx == 0: return float('nan'), float('nan'), float('nan')
    b = sxy / sxx; a = my - b * mx
    ss = sum((y - my) ** 2 for y in ys); sr = sum((y - a - b * x) ** 2 for x, y in zip(xs, ys))
    return a, b, 1 - sr / ss
def pct(v, p):
    v = sorted(v); return v[min(len(v) - 1, int(len(v) * p))]
rows = []
for d in sorted(glob.glob(cfg + '/g5l1-B?')):
    leg = os.path.basename(d)[-2:]
    fs = sorted(glob.glob(d + '/node0/n42-*.log.gz')) + [d + '/node0/n42.log']
    imp = {}; adm = []
    for f in fs:
        for l in opn(f):
            if '"msg":"blockimport phases"' in l:
                j = json.loads(l); imp[j['n']] = (j['tMs'], j.get('txs', 0))
            elif '"msg":"ingest frames"' in l:
                j = json.loads(l)
                t = datetime.datetime.strptime(j['time'], '%Y-%m-%d %H:%M:%S').timestamp()  # TZ=America/New_York in the harness
                adm.append((t, j['admitPerSec'], j.get('busyDelta', 0), j.get('pending', 0), j.get('recoverPending', 0)))
    L = [n for n in imp if imp[n][1] > 100000]
    if not L: print(leg, 'none'); continue
    t0 = min(imp[n][0] for n in L) + 30000; t1 = max(imp[n][0] for n in L) - 20000
    ns = sorted(n for n in imp if t0 <= imp[n][0] <= t1)
    el = (imp[ns[-1]][0] - imp[ns[0]][0]) / 1000.0; tx = sum(imp[n][1] for n in ns[1:])
    pairs = [(imp[n][1], imp[n][0] - imp[n - 1][0]) for n in ns if n - 1 in imp]
    full = [p for x, p in pairs if x == FULL]
    a, b, r2 = fit([x for x, _ in pairs], [y for _, y in pairs])
    aw = [x for x in adm if t0 / 1000.0 <= x[0] <= t1 / 1000.0]
    ap = [x[1] * 500 for x in aw]
    # per-second inclusion
    sec = {}
    for n in ns: sec[imp[n][0] // 1000] = sec.get(imp[n][0] // 1000, 0) + imp[n][1]
    ws0, ws1 = t0 / 1000.0, t1 / 1000.0
    W = [s for s in S if ws0 <= s[0] <= ws1]
    def rate(i, scale=100.0):
        return (W[-1][i] - W[0][i]) / scale / (W[-1][0] - W[0][0])
    pc = []
    for k in range(len(W) - 1):
        dt = W[k + 1][0] - W[k][0]
        pc.append([(y - x) / 100.0 / dt for x, y in zip(W[k][6], W[k + 1][6])])
    tot = [sum(r) for r in pc]; hot = [sum(1 for c in r if c > .9) for r in pc]
    # sign phase: contiguous nflood>0 segment that contains the window, barrier mtime
    seg0 = None; k = next(i for i, s in enumerate(S) if s[0] >= ws0)
    i = k
    while i > 0 and S[i][1] > 0: i -= 1
    seg0 = i + 1
    bm = max(s[5] for s in S[seg0:k + 1])
    ib = next((i for i in range(seg0, k + 1) if S[i][0] >= bm), k)
    fl_sign = (S[ib][2] - S[seg0][2]) / 100.0
    fl_send_whole = (W[-1][2] - S[ib][2]) / 100.0
    nfl = max(s[1] for s in W)
    r = dict(leg=leg, win=el, tps=tx / el / 1e6, blocks=len(ns), full=len(full) / max(1, len(pairs)), p50=pct(full, .5) if full else 0,
             allp50=pct([y for _, y in pairs], .5), txblk=tx / max(1, len(ns) - 1) / 1e3, fixed=a, us=b * 1000, r2=r2,
             admit=st.median(ap) / 1e6 if ap else 0, busy=sum(x[2] for x in aw), pend=st.median([x[3] for x in aw]) if aw else 0,
             pendmax=max([x[3] for x in aw] or [0]), rpend=st.median([x[4] for x in aw]) if aw else 0, rpendmax=max([x[4] for x in aw] or [0]),
             nfl=nfl, flcores=rate(2), n0cores=rate(3), ltcores=rate(4), totcores=st.mean(tot), hotcpu=st.median(hot),
             flsign=fl_sign, flsend=fl_send_whole, presign_s=S[ib][0] - S[seg0][0],
             incl_sec_p50=st.median(sec.values()) / 1e6, incl_sec_p10=pct(list(sec.values()), .1) / 1e6, incl_sec_p90=pct(list(sec.values()), .9) / 1e6)
    r['flcores_per'] = r['flcores'] / max(1, nfl)
    rows.append(r)
hdr = 'leg win_s TPS_M blocks full p50_full_ms p50_all_ms txs/blk_k admit_Mtx/s incl_sec_p10/50/90_M busyFrames pending_p50/max recPend_p50/max'
print(hdr)
for r in rows:
    print('%s %4.0f %.2f %d %.2f %.0f %.0f %.0f %.2f %.2f/%.2f/%.2f %d %d/%d %d/%d' % (r['leg'], r['win'], r['tps'], r['blocks'], r['full'], r['p50'], r['allp50'], r['txblk'], r['admit'], r['incl_sec_p10'], r['incl_sec_p50'], r['incl_sec_p90'], r['busy'], r['pend'], r['pendmax'], r['rpend'], r['rpendmax']))
print('cycle fit  (period_ms = fixed + us/tx * txs):')
for r in rows: print('  %s fixed %.1f ms  %.4f us/tx  R2 %.3f' % (r['leg'], r['fixed'], r['us'], r['r2']))
print('CPU in window (cores = cpu-seconds / s):')
for r in rows:
    print('  %s floods %d: %.1f cores total (%.2f per flood) | node0 %.1f | light nodes (6) %.1f | box busy %.1f cores, CPUs>90%% busy median %d of 254 | flood CPU-s presign %.0f (%.0f s) ; window send %.0f' % (
        r['leg'], r['nfl'], r['flcores'], r['flcores_per'], r['n0cores'], r['ltcores'], r['totcores'], r['hotcpu'], r['flsign'], r['presign_s'], r['flsend']))
if len(rows):
    print('median TPS %.2fM (min %.2f max %.2f), median full share %.2f, median p50 %.0f' % (st.median(r['tps'] for r in rows), min(r['tps'] for r in rows), max(r['tps'] for r in rows), st.median(r['full'] for r in rows), st.median(r['p50'] for r in rows)))
