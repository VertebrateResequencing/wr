# max concurrent portal_* commands per minute, from soak start/end markers
import glob, sys, collections, datetime
ev = []
open_s = {}
for p in glob.glob(sys.argv[1] + '/markers/*.tsv'):
    for l in open(p):
        f = l.rstrip('\n').split('\t')
        if len(f) < 6 or not f[2].startswith('portal_'):
            continue
        k = (f[3], f[4], f[5])
        if f[0] == 'S':
            open_s[k] = int(f[1])
        elif f[0] == 'E' and k in open_s:
            ev.append((open_s.pop(k), 1)); ev.append((int(f[1]), -1))
for s in open_s.values():
    ev.append((s, 1)); ev.append((s + 60000, -1))  # no end: count 60s
ev.sort()
cur = 0; best = collections.defaultdict(int)
for t, d in ev:
    cur += d
    m = t // 60000
    best[m] = max(best[m], cur)
over = {m: v for m, v in best.items() if v > 6000}
print('peak', max(best.values()), 'minutes over 6000:', len(over))
for m in sorted(over):
    print(datetime.datetime.utcfromtimestamp(m * 60).strftime('%H:%M'), over[m])
