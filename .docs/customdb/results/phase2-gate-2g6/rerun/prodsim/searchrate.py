#!/usr/bin/env python3
# searchrate.py <prodsim dir> <searchjoin.tsv>: for each "ibackup" search, the
# ibackup_fofn jobs submitted before it (from events.tsv "fofn ... jobs=N"
# lines) and its first-reply ms per 1,000 of those jobs.
import sys, re
d, sj = sys.argv[1], sys.argv[2]
subs = []
for line in open(d + '/events.tsv'):
    f = line.rstrip('\n').split('\t')
    if len(f) >= 3 and f[1] == 'fofn':
        m = re.search(r'jobs=(\d+)', f[2])
        if m:
            subs.append((float(f[0]), int(m.group(1))))
for line in open(sj):
    t, a, w, ms = line.rstrip('\n').split('\t')
    if w != 'ibackup' or ms == '-':
        continue
    n = sum(j for (st, j) in subs if st < float(t))
    print(f'{float(t):.0f}\t{n}\t{ms}\t{int(ms) * 1000 / n:.1f}')
