#!/usr/bin/env python3
# searchjoin.py <prodsim dir>: pair each web actor's "search <word>" event with
# that actor's first ws_details_first call after it, if one came within the
# click's window: one simulated minute (prodsim's default -simminute 6s), after
# which the actor unsubscribes and moves on. "-" means no reply in the window:
# either an empty result (which sends nothing) or a first reply slower than the
# window, so its cost is censored at the window. Prints t, actor, word, ms.
import sys, collections
d = sys.argv[1]
WINDOW = 6.0  # seconds: one simulated minute at prodsim's default
calls = collections.defaultdict(list)
for line in open(d + '/calls.tsv'):
    f = line.rstrip('\n').split('\t')
    if len(f) >= 4 and f[2] == 'ws_details_first':
        calls[f[1]].append((float(f[0]), int(f[3])))
for line in open(d + '/events.tsv'):
    f = line.rstrip('\n').split('\t')
    if len(f) >= 3 and f[2].startswith('search '):
        t, a, w = float(f[0]), f[1], f[2][7:]
        # the details call's line is stamped when the first reply arrives, and
        # its ms runs from the request, so the request must be this search
        m = [ms for (ct, ms) in calls[a] if t <= ct <= t + WINDOW and abs(ct - ms / 1000.0 - t) <= 0.5]
        print(f'{t:.1f}\t{a}\t{w}\t{m[0] if m else "-"}')
