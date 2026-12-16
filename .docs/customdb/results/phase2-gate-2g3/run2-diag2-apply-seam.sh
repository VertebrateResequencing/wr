#!/usr/bin/env bash
# apply-seam.sh <tree>: adds a test-only seam to a `git archive` copy of wr, so
# an in-package test can stand in for newCgroupOOMMonitor's /proc and cgroupfs
# reads. With the hook unset, behaviour is unchanged. Works on customdb HEAD
# (6ca3a102) and develop (d1a4b6d7): both have the same call site.
set -euo pipefail
t=$1
c=$t/jobqueue/client.go
grep -q 'cgroupOOMMonitorHook' "$c" && { echo "seam already applied"; exit 0; }
# 1. the field, after processStartHook
python3 -I - "$c" <<'PY'
import sys
p=sys.argv[1]; s=open(p).read()
field="\tprocessStartHook func(pid int32) (int64, error)\n"
assert s.count(field)==1, "processStartHook field not found once"
s=s.replace(field, field+"\n\t// cgroupOOMMonitorHook, if set, is used by in-package tests in place of\n\t// newCgroupOOMMonitor (node-14-08 diagnosis seam).\n\tcgroupOOMMonitorHook func(pid int) (*cgroupOOMMonitor, error)\n",1)
call="\tmonitor, errm := newCgroupOOMMonitor(cmd.Process.Pid, procRoot, cgroupRoot)\n"
assert s.count(call)==1, "call site not found once"
s=s.replace(call,"\tmonitor, errm := c.cgroupOOMMonitorFor(cmd.Process.Pid)\n",1)
s+='''
// cgroupOOMMonitorFor is newCgroupOOMMonitor, or the test hook in its place.
func (c *Client) cgroupOOMMonitorFor(pid int) (*cgroupOOMMonitor, error) {
	if c.cgroupOOMMonitorHook != nil {
		return c.cgroupOOMMonitorHook(pid)
	}

	return newCgroupOOMMonitor(pid, procRoot, cgroupRoot)
}
'''
open(p,'w').write(s)
PY
echo "seam applied to $c"
