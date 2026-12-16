#!/usr/bin/env python3
"""Dump every E marker paired with its runner outcome line, one TSV row each.

usage: pairs.py <outdir> <runnerlogdir>  > pairs.tsv
columns: e_epoch_ms host pid kind id rc outcome(archive|other|NONE) out_epoch logfile
Pairing as developers/soak/latency.py (host, pid, kind, id; first outcome >= E-1s).
"""
import collections, datetime, glob, os, re, sys

d, rl = sys.argv[1:3]
TS = re.compile(r'^t=(\S+) ')
START = re.compile(r'msg="started executing" jobkey=\S+ cmd="\S*psimjob\.sh (\S+) (\S+) .*pid=(\d+)')
OK = re.compile(r'msg="command ran OK"')
EXIT = re.compile(r'msg="command \[\S*psimjob\.sh (\S+) (\S+) .*?\] exited with code (\d+)')


def ts(s):
    return datetime.datetime.strptime(s, '%Y-%m-%dT%H:%M:%S%z').timestamp()


ack = collections.defaultdict(list)
for p in glob.glob(os.path.join(rl, '*', '*')):
    host = os.path.basename(p).split('.')[1]
    lf = os.path.basename(p)
    cur = None
    for l in open(p, errors='replace'):
        m = START.search(l)
        if m:
            cur = (host, m.group(3), m.group(1), m.group(2))
            continue
        if cur is None:
            continue
        t = TS.match(l)
        if not t:
            continue
        if OK.search(l):
            ack[cur].append((ts(t.group(1)), 'archive', lf)); cur = None
        elif EXIT.search(l):
            ack[cur].append((ts(t.group(1)), 'other', lf)); cur = None

w = sys.stdout.write
for p in glob.glob(os.path.join(d, 'markers', '*.tsv')):
    for l in open(p):
        f = l.rstrip('\n').split('\t')
        if len(f) < 8 or f[0] != 'E' or not f[1].isdigit():
            continue
        e = int(f[1]) / 1000
        a = min((x for x in ack.get((f[4], f[5], f[2], f[3]), ()) if x[0] >= e - 1), default=None)
        if a is None:
            w(f'{f[1]}\t{f[4]}\t{f[5]}\t{f[2]}\t{f[3]}\t{f[7]}\tNONE\t0\t-\n')
        else:
            w(f'{f[1]}\t{f[4]}\t{f[5]}\t{f[2]}\t{f[3]}\t{f[7]}\t{a[1]}\t{int(a[0])}\t{a[2]}\n')
