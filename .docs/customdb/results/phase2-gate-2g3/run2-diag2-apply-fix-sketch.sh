#!/usr/bin/env bash
# apply-fix-sketch.sh <tree>: on a tree that already has the seam, sketches fix
# option 1: the OOM monitor is set up in the background, and the runner waits
# for it after cmd.Wait() for at most oomMonitorSetupWait, going without it if
# it is not ready. Evidence only; not a reviewed fix.
set -euo pipefail
c=$1/jobqueue/client.go
python3 -I - "$c" <<'PY'
import sys
p=sys.argv[1]; s=open(p).read()
old="""	var oomMonitor *cgroupOOMMonitor

	monitor, errm := c.cgroupOOMMonitorFor(cmd.Process.Pid)
	if errm == nil {
		oomMonitor = monitor
	}
"""
new="""	var oomMonitor *cgroupOOMMonitor

	oomMonitorCh := make(chan *cgroupOOMMonitor, 1)

	go func(pid int) {
		monitor, errm := c.cgroupOOMMonitorFor(pid)
		if errm != nil {
			monitor = nil
		}

		oomMonitorCh <- monitor
	}(cmd.Process.Pid)
"""
assert s.count(old)==1
s=s.replace(old,new,1)
old2="""	err = cmd.Wait()

	killMu.Lock()
	cmdWaited.Store(true)
"""
new2="""	err = cmd.Wait()

	select {
	case oomMonitor = <-oomMonitorCh:
	case <-time.After(oomMonitorSetupWait):
	}

	killMu.Lock()
	cmdWaited.Store(true)
"""
assert s.count(old2)==1
s=s.replace(old2,new2,1)
s+="\nconst oomMonitorSetupWait = time.Second\n"
open(p,'w').write(s)
PY
echo "fix sketch applied to $c"
