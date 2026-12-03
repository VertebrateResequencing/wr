#!/usr/bin/env python3
"""Watch an add-storm-lsf run for add stalls and what coincides with them.

usage: aslwatch.py <wrBinary> <prodRunDir> <nfsProbeDir> <pprofHostPort> <outDir> <stopFile>

Every 100ms it finds the `<wrBinary> add` client processes and their ages
(from /proc starttime). When any is older than 500ms it logs the held
clients' kernel state and wchan, and (at most once per 2s) saves a
goroutine dump from the manager's pprof endpoint. Every 500ms it lists
<prodRunDir> two levels deep and logs files that appear, vanish or change
size, so checkpoints, folds, wal rotations and backup copies can be lined
up with stalls. Every 250ms it times creating and deleting a file in
<nfsProbeDir> (an NFS round trip) and logs any over 100ms. Runs until
<stopFile> exists.
"""
import os
import sys
import time
import urllib.request

wr, prun, nfsdir, pprof, out, stop = sys.argv[1:7]
os.makedirs(out, exist_ok=True)
HZ = os.sysconf("SC_CLK_TCK")
ev = open(os.path.join(out, "events.log"), "a", buffering=1)


def ts():
    t = time.time()
    return time.strftime("%H:%M:%S", time.gmtime(t)) + ".%03d" % int((t % 1) * 1000)


def uptime():
    with open("/proc/uptime") as f:
        return float(f.read().split()[0])


def clients():
    res = []
    up = uptime()
    for p in os.listdir("/proc"):
        if not p.isdigit():
            continue
        try:
            with open("/proc/%s/cmdline" % p, "rb") as f:
                argv = f.read().split(b"\0")
            if len(argv) < 2 or argv[0].decode() != wr or argv[1] != b"add":
                continue
            with open("/proc/%s/stat" % p) as f:
                st = f.read()
            fields = st[st.rindex(")") + 2:].split()
            state, start = fields[0], int(fields[19])
            try:
                with open("/proc/%s/wchan" % p) as f:
                    wchan = f.read().strip()
            except OSError:
                wchan = "?"
            res.append((int(p), up - start / HZ, state, wchan))
        except (OSError, ValueError, IndexError):
            continue
    return res


def managers():
    res = set()
    for p in os.listdir("/proc"):
        if not p.isdigit():
            continue
        try:
            with open("/proc/%s/cmdline" % p, "rb") as f:
                argv = f.read().split(b"\0")
            if argv[0].decode() == wr and len(argv) > 1 and argv[1] == b"manager":
                res.add(int(p))
        except (OSError, ValueError, IndexError):
            continue
    return res


def listing():
    d = {}
    for root, dirs, files in os.walk(prun):
        if root.count(os.sep) - prun.count(os.sep) >= 2:
            dirs[:] = []
        for n in files:
            fp = os.path.join(root, n)
            try:
                d[os.path.relpath(fp, prun)] = os.stat(fp).st_size
            except OSError:
                pass
    return d


last_dump = 0.0
last_list = 0.0
last_nfs = 0.0
prev = None
mgrs = set()
held_prev = False
while not os.path.exists(stop):
    now = time.time()
    cs = clients()
    old = [c for c in cs if c[1] > 0.5]
    if old:
        states = " ".join("%d:%.2fs:%s:%s" % c for c in sorted(old, key=lambda c: -c[1])[:30])
        ev.write("%s HELD %d/%d clients >500ms: %s\n" % (ts(), len(old), len(cs), states))
        if now - last_dump > 2:
            last_dump = now
            name = os.path.join(out, "goroutines-%s.txt" % ts().replace(":", ""))
            try:
                t0 = time.time()
                data = urllib.request.urlopen("http://%s/debug/pprof/goroutine?debug=2" % pprof, timeout=10).read()
                with open(name, "wb") as f:
                    f.write(data)
                ev.write("%s DUMP %s (%.0fms)\n" % (ts(), os.path.basename(name), (time.time() - t0) * 1000))
            except Exception as e:  # noqa: BLE001 - log and keep watching
                ev.write("%s DUMPFAIL %s\n" % (ts(), e))
        held_prev = True
    elif held_prev:
        ev.write("%s CLEAR %d clients, none >500ms\n" % (ts(), len(cs)))
        held_prev = False
    if now - last_list > 0.5:
        last_list = now
        cur = listing()
        if prev is not None:
            for k in sorted(set(cur) | set(prev)):
                a, b = prev.get(k), cur.get(k)
                if a is None:
                    ev.write("%s FILE+ %s %d\n" % (ts(), k, b))
                elif b is None:
                    ev.write("%s FILE- %s\n" % (ts(), k))
                elif a != b and not k.endswith("log"):
                    ev.write("%s FILE~ %s %d -> %d\n" % (ts(), k, a, b))
        prev = cur
        m = managers()
        if m != mgrs:
            ev.write("%s MANAGERS %s -> %s\n" % (ts(), sorted(mgrs), sorted(m)))
            mgrs = m
    if now - last_nfs > 0.25:
        last_nfs = now
        fp = os.path.join(nfsdir, ".nfsprobe")
        t0 = time.time()
        try:
            with open(fp, "w") as f:
                f.write("x")
            os.unlink(fp)
            ms = (time.time() - t0) * 1000
            if ms > 100:
                ev.write("%s NFSSLOW create+unlink %.0fms\n" % (ts(), ms))
        except OSError as e:
            ev.write("%s NFSERR %s\n" % (ts(), e))
    time.sleep(0.1)
ev.write("%s STOP\n" % ts())
