#!/usr/bin/env python3
# latcmp.py <label=report.txt>...: print a markdown table of the status-call
# ops (status/*, web*/*, operator/status_plain, operator/limit_list,
# fofn/find_incomplete_prefix) from prodsim report.txt files, side by side.
import sys
ops = None; data = {}
for arg in sys.argv[1:]:
    label, path = arg.split('=', 1)
    rows = {}
    for line in open(path):
        f = line.split()
        if len(f) == 11 and '/' in f[0] and f[1].isdigit():
            rows[f[0]] = f
    data[label] = rows
want = lambda o: o.startswith(('status/', 'web*/')) or o in ('operator/status_plain', 'operator/limit_list', 'fofn/find_incomplete_prefix')
allops = sorted({o for r in data.values() for o in r if want(o)})
print('| op | run | n | errs | slow | p50 | p95 | max | q1 p95 | q4 p95 |')
print('| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |')
for o in allops:
    for label, r in data.items():
        if o in r:
            f = r[o]
            print(f'| `{o}` | {label} | {f[1]} | {f[2]} | {f[3]} | {f[5]} | {f[6]} | {f[7]} | {f[8]} | {f[9]} |')
