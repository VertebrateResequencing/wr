#!/usr/bin/env python3
"""Phase 2 gate item 2g.5: each checkpoint's .ckpt.tmp create-to-rename window
(ckptwatch.tsv) and the "reservation wait" lines covering it (a line covers
the minute before its timestamp), as 1g.5's fix-*-ckptcover.txt.

usage: ckptcover.py <ckptwatch.tsv> <managerlog>...
"""
import re
import sys
from datetime import datetime, timezone

ck, tmp = [], {}
for row in open(sys.argv[1]):
    p = row.rstrip("\n").split("\t")
    if p[0] == "epoch":
        continue
    t, ev, name, size = float(p[0]), p[1], p[2], p[3]
    if ev == "create" and name.endswith(".ckpt.tmp"):
        tmp[name[:-4]] = t
    elif ev == "moved_to" and name.endswith(".ckpt"):
        ck.append((tmp.pop(name, None), t, name, int(size)))
waits, seen = [], set()
for path in sys.argv[2:]:
    for line in open(path, errors="replace"):
        if 'msg="reservation wait"' in line and line not in seen:
            seen.add(line)
            ts = re.search(r"t=(\S+)", line).group(1)
            waits.append((datetime.strptime(ts, "%Y-%m-%dT%H:%M:%S%z").timestamp(), line.rstrip()))
waits.sort()


def hms(e):
    return datetime.fromtimestamp(e, timezone.utc).strftime("%H:%M:%S.%f")[:-3]


print("# reservation-wait lines covering each checkpoint's .ckpt.tmp create-to-rename window "
      "(from ckptwatch.tsv; a line covers the minute before its timestamp)")
for start, end, name, size in ck:
    s = start if start is not None else end - 0.5
    print(f"{name} {size} bytes ({size / 1e6:.2f}MB) write {hms(s)}-{hms(end)} ({end - s:.2f}s)")
    for t, line in waits:
        if s <= t and end >= t - 60:
            print("    " + line)
