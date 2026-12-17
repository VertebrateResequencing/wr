/*******************************************************************************
 * Copyright (c) 2026 Genome Research Ltd.
 *
 * Author: Sendu Bala <sb10@sanger.ac.uk>
 *
 * Permission is hereby granted, free of charge, to any person obtaining
 * a copy of this software and associated documentation files (the
 * "Software"), to deal in the Software without restriction, including
 * without limitation the rights to use, copy, modify, merge, publish,
 * distribute, sublicense, and/or sell copies of the Software, and to
 * permit persons to whom the Software is furnished to do so, subject to
 * the following conditions:
 *
 * The above copyright notice and this permission notice shall be included
 * in all copies or substantial portions of the Software.
 *
 * THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND,
 * EXPRESS OR IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF
 * MERCHANTABILITY, FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT.
 * IN NO EVENT SHALL THE AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY
 * CLAIM, DAMAGES OR OTHER LIABILITY, WHETHER IN AN ACTION OF CONTRACT,
 * TORT OR OTHERWISE, ARISING FROM, OUT OF OR IN CONNECTION WITH THE
 * SOFTWARE OR THE USE OR OTHER DEALINGS IN THE SOFTWARE.
 ******************************************************************************/

package main

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	statFields     = 20 // fields after the comm in /proc/<pid>/stat we need
	statPpid       = 1  // ppid's index in those fields
	statStartTime  = 19 // starttime's index in those fields
	killCheckEvery = 500 * time.Millisecond
)

// proc is a process, identified by its pid and start time so a reused pid is
// never mistaken for it.
type proc struct {
	pid   int
	start string
}

// terminateLooking is terminate, looking up root's tree with look, which a
// test can have stand in for a process that exits, its pid then reused, during
// the grace period.
func terminateLooking(look func(int) []proc, root int, grace time.Duration, known []proc) {
	var rootProc proc
	if len(known) > 0 && known[0].pid == root {
		rootProc = known[0]
	}

	tree := treeWhileSame(look, root, rootProc)
	if rootProc.pid == 0 && len(tree) > 0 {
		rootProc = tree[0]
	}

	procs := slices.Concat(tree, known)
	signalAll(procs, syscall.SIGINT)
	signalAll(procs, syscall.SIGTERM)

	deadline := time.Now().Add(grace)
	for time.Now().Before(deadline) && anyAlive(procs) {
		time.Sleep(killCheckEvery)
	}

	signalAll(append(procs, treeWhileSame(look, root, rootProc)...), syscall.SIGKILL)
}

// treeWhileSame returns look(root), or nothing if rootProc is set and the
// process now at root's pid is not it.
func treeWhileSame(look func(int) []proc, root int, rootProc proc) []proc {
	tree := look(root)
	if len(tree) == 0 || rootProc.pid == 0 || tree[0].start == rootProc.start {
		return tree
	}

	return nil
}

// procTable is a snapshot of every process, by pid and by parent pid.
type procTable struct {
	byPid    map[int]proc
	children map[int][]proc
}

// scanProcs takes a snapshot of every process.
func scanProcs() procTable {
	t := procTable{byPid: map[int]proc{}, children: map[int][]proc{}}

	entries, _ := os.ReadDir("/proc") //nolint:errcheck // none readable is no processes

	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}

		if ppid, start, ok := readStat(pid); ok {
			p := proc{pid, start}
			t.byPid[pid] = p
			t.children[ppid] = append(t.children[ppid], p)
		}
	}

	return t
}

// tree returns the process root and all its descendants.
func (t procTable) tree(root int) []proc {
	rootProc, ok := t.byPid[root]
	if !ok {
		return nil
	}

	tree := []proc{rootProc}
	for i := 0; i < len(tree); i++ {
		tree = append(tree, t.children[tree[i].pid]...)
	}

	return tree
}

// processTree returns the process root and all its descendants.
func processTree(root int) []proc {
	return scanProcs().tree(root)
}

// readStat returns a process's ppid and start time.
func readStat(pid int) (int, string, bool) {
	data, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		return 0, "", false
	}

	s := string(data)

	f := strings.Fields(s[strings.LastIndexByte(s, ')')+1:])
	if len(f) < statFields {
		return 0, "", false
	}

	ppid, err := strconv.Atoi(f[statPpid])

	return ppid, f[statStartTime], err == nil
}

// terminate kills root and its descendants as LSF's bkill does a job's
// processes: SIGINT and SIGTERM, then after grace SIGKILL to any left. known
// adds the processes an earlier look found in root's tree, so descendants
// orphaned since (say by root exiting on the first signal) are killed too. Only
// exact pids are signalled, each only while it is still the process it was.
//
// root's pid is looked up afresh only while it is still the process first
// seen there (known[0] when that is root, as for an element that has already
// exited and been reaped), so a reused pid's unrelated tree is never killed.
func terminate(root int, grace time.Duration, known []proc) {
	terminateLooking(processTree, root, grace, known)
}

func signalAll(procs []proc, sig syscall.Signal) {
	self := os.Getpid()

	for _, p := range procs {
		if p.pid > 1 && p.pid != self && stillIs(p) {
			syscall.Kill(p.pid, sig) //nolint:errcheck // it may have just exited
		}
	}
}

func stillIs(p proc) bool {
	_, start, ok := readStat(p.pid)

	return ok && start == p.start
}

func anyAlive(procs []proc) bool {
	for _, p := range procs {
		if stillIs(p) {
			return true
		}
	}

	return false
}
