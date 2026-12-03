#!/usr/bin/env python3
"""Watch an add-storm-lsf run, in three independent processes so one blocked
on NFS cannot hide what the others see.

usage: aslwatch2.py proc  <wrBinary> <pprofHostPort> <localOutDir> <stopFile>
       aslwatch2.py files <prodRunDir> <outDir> <stopFile>
       aslwatch2.py nfs   <nfsProbeDir> <outDir> <stopFile>

proc  (touches no NFS path itself): every 100ms finds the adders' `timeout`
      and `<wrBinary> add` processes and logs any older than 500ms with
      kernel state and wchan; logs manager pid changes; saves the manager's
      goroutine dump (pprof debug=2) every second to <localOutDir>/g/.
files: every 500ms lists <prodRunDir> two levels deep, logging files that
      appear, vanish or change size.
nfs:  every 250ms creates, writes 4KB, fsyncs and deletes a file in
      <nfsProbeDir>, logging each one over 50ms.
Each logs a heartbeat every second, so a stall shows as a gap.
"""
import os
import sys
import time
import urllib.request

mode = sys.argv[1]


def ts(t=None):
    t = time.time() if t is None else t
    return time.strftime("%H:%M:%S", time.gmtime(t)) + ".%03d" % int((t % 1) * 1000)


def opener(out, name):
    os.makedirs(out, exist_ok=True)
    return open(os.path.join(out, name), "a", buffering=1)


def run_proc(wr, pprof, out, stop):
    ev = opener(out, "proc.log")
    gdir = os.path.join(out, "g")
    os.makedirs(gdir, exist_ok=True)
    hz = os.sysconf("SC_CLK_TCK")
    mgrs, last_dump, last_hb = set(), 0.0, 0.0
    while not os.path.exists(stop):
        now = time.time()
        with open("/proc/uptime") as f:
            up = float(f.read().split()[0])
        held, ms, total = [], set(), 0
        for p in os.listdir("/proc"):
            if not p.isdigit():
                continue
            try:
                with open("/proc/%s/cmdline" % p, "rb") as f:
                    argv = f.read().split(b"\0")
                a0 = argv[0].decode(errors="replace")
                if a0 == wr and len(argv) > 1 and argv[1] == b"manager":
                    ms.add(int(p))
                    continue
                isadd = (a0 == wr and len(argv) > 1 and argv[1] == b"add") or \
                        (a0 == "timeout" and len(argv) > 3 and argv[2].decode(errors="replace") == wr and argv[3] == b"add")
                if not isadd:
                    continue
                total += 1
                with open("/proc/%s/stat" % p) as f:
                    st = f.read()
                fields = st[st.rindex(")") + 2:].split()
                age = up - int(fields[19]) / hz
                if age > 0.5:
                    with open("/proc/%s/wchan" % p) as f:
                        wchan = f.read().strip()
                    held.append("%s:%s:%.2fs:%s:%s" % (p, "wr" if a0 == wr else "timeout", age, fields[0], wchan))
            except (OSError, ValueError, IndexError):
                continue
        if held:
            ev.write("%s HELD %d/%d %s\n" % (ts(now), len(held), total, " ".join(held[:40])))
        if ms != mgrs:
            ev.write("%s MANAGERS %s -> %s\n" % (ts(now), sorted(mgrs), sorted(ms)))
            mgrs = ms
        if ms and now - last_dump >= 1:
            last_dump = now
            t0 = time.time()
            try:
                data = urllib.request.urlopen("http://%s/debug/pprof/goroutine?debug=2" % pprof, timeout=10).read()
                with open(os.path.join(gdir, "%d.txt" % int(t0 * 1000)), "wb") as f:
                    f.write(data)
                d = (time.time() - t0) * 1000
                if d > 200:
                    ev.write("%s SLOWDUMP %.0fms\n" % (ts(), d))
            except Exception as e:  # noqa: BLE001 - keep watching
                ev.write("%s DUMPFAIL %s\n" % (ts(), e))
        if now - last_hb >= 1:
            last_hb = now
            ev.write("%s HB\n" % ts(now))
        time.sleep(0.1)


def run_files(prun, out, stop):
    ev = opener(out, "files.log")
    prev, last_hb = None, 0.0
    while not os.path.exists(stop):
        t0 = time.time()
        cur = {}
        for root, dirs, files in os.walk(prun):
            if root.count(os.sep) - prun.count(os.sep) >= 2:
                dirs[:] = []
            for n in files:
                fp = os.path.join(root, n)
                try:
                    cur[os.path.relpath(fp, prun)] = os.stat(fp).st_size
                except OSError:
                    pass
        d = (time.time() - t0) * 1000
        if d > 200:
            ev.write("%s SLOWLIST %.0fms (began %s)\n" % (ts(), d, ts(t0)))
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
        if time.time() - last_hb >= 1:
            last_hb = time.time()
            ev.write("%s HB\n" % ts())
        time.sleep(0.5)


def run_nfs(nfsdir, out, stop):
    ev = opener(out, "nfs.log")
    os.makedirs(nfsdir, exist_ok=True)
    fp = os.path.join(nfsdir, "probe")
    last_hb = 0.0
    while not os.path.exists(stop):
        t0 = time.time()
        try:
            fd = os.open(fp, os.O_CREAT | os.O_WRONLY | os.O_TRUNC, 0o600)
            os.write(fd, b"x" * 4096)
            os.fsync(fd)
            os.close(fd)
            os.unlink(fp)
            d = (time.time() - t0) * 1000
            if d > 50:
                ev.write("%s NFSSLOW %.0fms (began %s)\n" % (ts(), d, ts(t0)))
        except OSError as e:
            ev.write("%s NFSERR %s\n" % (ts(), e))
        if time.time() - last_hb >= 1:
            last_hb = time.time()
            ev.write("%s HB\n" % ts())
        time.sleep(0.25)


if mode == "proc":
    run_proc(*sys.argv[2:6])
elif mode == "files":
    run_files(*sys.argv[2:5])
elif mode == "nfs":
    run_nfs(*sys.argv[2:5])
