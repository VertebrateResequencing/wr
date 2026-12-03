#!/usr/bin/env python3
"""gsum.py <dump> : summarise a goroutine?debug=2 dump: per goroutine state and
its first two github.com/VertebrateResequencing frames, counted; plus every
goroutine whose stack is in a syscall."""
import collections
import re
import sys

text = open(sys.argv[1], errors="replace").read()
gs = text.split("\n\n")
c = collections.Counter()
sysc = []
for g in gs:
    lines = g.strip().splitlines()
    if not lines or not lines[0].startswith("goroutine "):
        continue
    m = re.match(r"goroutine \d+ \[([^\]]+)\]", lines[0])
    state = m.group(1) if m else "?"
    fr = [re.sub(r"\([^()]*\)$", "", l.strip()).replace("github.com/VertebrateResequencing/wr/", "")
          for l in lines[1::2] if "VertebrateResequencing" in l][:3]
    c[(state.split(",")[0], " <- ".join(fr))] += 1
    if "syscall" in state or any("syscall.Syscall" in l or "Fsync" in l or "Fdatasync" in l for l in lines):
        sysc.append(lines[0] + " " + " <- ".join(fr))
for (st, fr), n in c.most_common(25):
    print("%4d %-22s %s" % (n, st, fr[:200]))
print("-- syscall goroutines:")
for s in sysc:
    print("  ", s[:250])
