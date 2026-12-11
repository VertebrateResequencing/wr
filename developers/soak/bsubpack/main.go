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

// Command bsubpack is soak tooling, not part of wr: a stand-in for the LSF
// commands the wr manager's LSF scheduler runs (bsub, bjobs and bkill) that
// packs many wr runners into each real LSF job, so a crash soak can run
// thousands of concurrent runners on a farm without thousands of free slots.
//
// The manager under test still sees every runner as its own LSF job: bsub
// hands out stable fake job ids (and array indices), bjobs reports each fake
// element's real state (PEND until a pack runs it, RUN while its process lives,
// DONE or EXIT after), and bkill kills exactly that runner's process and its
// descendants. Only LSF's own scheduling is not under test.
//
// One daemon per work dir (on the host running the manager, started on demand
// by the first fake command) holds the state, persists it to the work dir on
// shared NFS, submits real "pack" LSF jobs of K slots each, and hands pending
// fake elements to the packs' agents over HTTP. Each pack runs `bsubpack
// agent`, which starts its elements' commands as its own children on the real
// execution host, with LSB_JOBID, LSB_JOBINDEX and LSB_JOBNAME set to the fake
// element's, so runner pids are real pids on the real host.
//
// usage:
//
//	bsubpack install <workdir>   copies this binary to <workdir>/bin, with
//	                             bsub, bjobs and bkill hard links to it
//	bsub|bjobs|bkill ...         (via those links) the fake LSF commands
//	bsubpack status [workdir]    the daemon's elements and packs
//	bsubpack stop [workdir]      kill every live element and pack, stop the daemon
//	bsubpack daemon [workdir]    run the daemon (normally started on demand)
//	bsubpack agent <workdir>     run a pack's agent (bsubpack's own pack jobs)
//
// The work dir is the parent of the bin dir the links are in, unless
// BSUBPACK_DIR says otherwise. Settings come from the environment, or from
// <workdir>/bsubpack.conf (KEY=VALUE lines), the environment winning; see
// developers/soak/README.md for them and for the fidelity limits.
package main

import (
	"fmt"
	"os"
	"path/filepath"
)

const (
	exitOK    = 0
	exitUsage = 2
	exitLSF   = 255
)

func main() {
	os.Exit(run(filepath.Base(os.Args[0]), os.Args[1:]))
}

// run dispatches on the name this binary was invoked as (bsub, bjobs or bkill
// via the install links), or else on its first argument.
func run(name string, args []string) int {
	switch name {
	case cmdBsub, cmdBjobs, cmdBkill:
		return runFake(name, args)
	}

	if len(args) == 0 {
		return usage()
	}

	switch args[0] {
	case "install":
		return runInstall(args[1:])
	case "status", "stop":
		return runControl(args[0], args[1:])
	case "daemon":
		return runDaemon(args[1:])
	case "agent":
		return runAgent(args[1:])
	}

	return usage()
}

func usage() int {
	fmt.Fprintln(os.Stderr, "usage: bsubpack install|status|stop|daemon|agent [workdir]; "+
		"or invoke as bsub, bjobs or bkill")

	return exitUsage
}
