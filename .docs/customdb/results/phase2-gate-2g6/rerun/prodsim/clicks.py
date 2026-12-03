#!/usr/bin/env python3
# clicks.py <prodsim dir>: ws_details_first latencies of plain clicks (a
# rep group with a state and Limit 1), i.e. excluding the first reply after
# each "search" event of the same actor; prints n, p50, p95, max.
import sys, collections
d = sys.argv[1]
searches = collections.defaultdict(list)
for line in open(d + '/events.tsv'):
    f = line.rstrip('\n').split('\t')
    if len(f) >= 3 and f[2].startswith('search '):
        searches[f[1]].append(float(f[0]))
ms = []
for line in open(d + '/calls.tsv'):
    f = line.rstrip('\n').split('\t')
    if len(f) >= 4 and f[2] == 'ws_details_first':
        t, a, v = float(f[0]), f[1], int(f[3])
        sent = t - v / 1000.0
        if any(st - 0.5 <= sent <= st + 0.5 for st in searches[a]):
            continue
        ms.append(v)
ms.sort()
pct = lambda p: ms[min(len(ms) - 1, int(p * len(ms)))]
print(f'n={len(ms)} p50={pct(0.5)} p95={pct(0.95)} p99={pct(0.99)} max={ms[-1]}')
