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

package jobqueue

// Execute must wait for and report its command whatever the OOM monitor's
// reads do. On a cgroup v1 host running kernel 5.15 a read of
// /proc/<pid>/cgroup waits uninterruptibly for cgroup_mutex; in 2g.3 Run 2, 72
// runners on node-14-08 blocked there after starting their command, never
// reported it, and 45 of the jobs ran twice. These tests stand in for such
// reads with cgroupOOMMonitorHook and with a FIFO, whose open blocks until a
// writer opens it.

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	jqs "github.com/VertebrateResequencing/wr/jobqueue/scheduler"
	. "github.com/smartystreets/goconvey/convey"
)

// oomBlockWait bounds each wait. The command exits at once and the touch
// interval is 50ms, so a runner that waits for its command reports within a
// second, or within oomMonitorReadWait of it when one of the OOM monitor's
// reads blocks; 20s is the bound the sibling stop tests use.
const oomBlockWait = 20 * time.Second

var errExecuteDidNotReturn = errors.New("Execute did not return")

const fabricatedOOMPid = 1

// fabricatedOOMCgroup is a cgroup v2 memory.events file, and the /proc entry
// that places a process in its cgroup, under a test's temporary directory.
type fabricatedOOMCgroup struct {
	proc, cgroups, events string
}

func newFabricatedOOMCgroup(dir string) fabricatedOOMCgroup {
	f := fabricatedOOMCgroup{proc: filepath.Join(dir, "proc"), cgroups: filepath.Join(dir, "cgroup")}
	f.events = filepath.Join(f.cgroups, "job", "memory.events")

	So(os.MkdirAll(filepath.Join(f.proc, strconv.Itoa(fabricatedOOMPid)), 0o700), ShouldBeNil)
	So(os.MkdirAll(filepath.Dir(f.events), 0o700), ShouldBeNil)
	So(os.WriteFile(filepath.Join(f.proc, strconv.Itoa(fabricatedOOMPid), "cgroup"),
		[]byte("0::/job\n"), 0o600), ShouldBeNil)
	So(os.WriteFile(f.events, []byte("oom 0\noom_kill 0\n"), 0o600), ShouldBeNil)

	return f
}

// TestExecuteAttributesCgroupOOMKill shows the OOM monitor set up in the
// background is still what attributes a SIGKILLed command's death to memory.
func TestExecuteAttributesCgroupOOMKill(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()
	config, serverConfig, addr, _, clientConnectTime := jobqueueTestInit(false)

	Convey("Given a runner whose OOM monitor reads a fabricated cgroup", t, func() {
		server, _, token, err := serve(ctx, serverConfig)
		So(err, ShouldBeNil)

		defer server.Stop(ctx, true)

		jq, err := Connect(addr, config.ManagerCAFile, config.ManagerCertDomain, token, clientConnectTime)
		So(err, ShouldBeNil)

		defer disconnect(jq)

		dir := t.TempDir()
		cg := newFabricatedOOMCgroup(dir)
		ready := filepath.Join(dir, "monitor-ready")

		// the command waits until the monitor has read the initial count
		jq.cgroupOOMMonitorHook = func(int) (*cgroupOOMMonitor, error) {
			monitor, errm := newCgroupOOMMonitor(fabricatedOOMPid, cg.proc, cg.cgroups)

			if errw := os.WriteFile(ready, nil, 0o600); errw != nil {
				return nil, errw
			}

			return monitor, errm
		}

		waitReady := "while [ ! -e " + ready + " ]; do sleep 0.01; done; "
		killSelf := "kill -9 $$"

		run := func(cmd, repGroup string) *Job {
			executed := addReserveExecute(ctx, jq, oomBlockJob(dir, cmd, repGroup))
			execErr := awaitExecute(executed)
			So(execErr, ShouldNotBeNil)
			So(execErr, ShouldNotEqual, errExecuteDidNotReturn)

			return onlyJob(jq, repGroup)
		}

		Convey("a SIGKILL that the cgroup counted as an OOM kill fails for RAM", func() {
			cmd := waitReady + "printf 'oom 1\\noom_kill 1\\n' > " + cg.events + "; " + killSelf

			So(run(cmd, "oom_attributed").FailReason, ShouldEqual, FailReasonRAM)
		})

		Convey("a SIGKILL that the cgroup did not count is not attributed to RAM", func() {
			So(run(waitReady+killSelf, "oom_not_attributed").FailReason, ShouldEqual, FailReasonSignal)
		})
	})
}

// addReserveExecute adds job, reserves it and starts executing it, returning
// the channel Execute's error arrives on.
func addReserveExecute(ctx context.Context, jq *Client, job *Job) chan error {
	added, _, err := jq.Add([]*Job{job}, os.Environ(), true)
	So(err, ShouldBeNil)
	So(added, ShouldEqual, 1)

	reserved, err := jq.Reserve(2 * time.Second)
	So(err, ShouldBeNil)
	So(reserved, ShouldNotBeNil)

	executed := make(chan error, 1)

	go func() { executed <- jq.Execute(ctx, reserved, "/bin/sh") }()

	return executed
}

// oomBlockJob returns a job, in a new directory under dir, that runs cmd with
// a RAM requirement well above what the shell uses, so only the cgroup OOM
// count can attribute its death to memory.
func oomBlockJob(dir, cmd, repGroup string) *Job {
	cwd := filepath.Join(dir, "job")
	if err := os.MkdirAll(cwd, 0o700); err != nil {
		panic(err)
	}

	return &Job{
		Cmd: cmd, Cwd: cwd, CwdMatters: true,
		RepGroup: repGroup, ReqGroup: repGroup,
		Requirements: &jqs.Requirements{RAM: 1000, Time: time.Minute, Cores: 0, Other: make(map[string]string)},
	}
}

// awaitExecute returns Execute's error, or errExecuteDidNotReturn if it does
// not return within oomBlockWait.
func awaitExecute(executed <-chan error) error {
	select {
	case err := <-executed:
		return err
	case <-time.After(oomBlockWait):
		return errExecuteDidNotReturn
	}
}

// onlyJob returns the one job in repGroup.
func onlyJob(jq *Client, repGroup string) *Job {
	jobs, err := jq.GetByRepGroup(repGroup, false, 0, "", false, false)
	So(err, ShouldBeNil)
	So(jobs, ShouldHaveLength, 1)

	return jobs[0]
}

func TestExecuteReportsCommandWhileOOMMonitorSetUpBlocks(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()
	config, serverConfig, addr, _, clientConnectTime := jobqueueTestInit(false)
	serverConfig.Timings.TouchInterval = 50 * time.Millisecond

	Convey("Given a runner whose OOM monitor set-up blocks and whose command exits 0", t, func() {
		server, _, token, err := serve(ctx, serverConfig)
		So(err, ShouldBeNil)

		defer server.Stop(ctx, true)

		jq, err := Connect(addr, config.ManagerCAFile, config.ManagerCertDomain, token, clientConnectTime)
		So(err, ShouldBeNil)

		defer disconnect(jq)

		release := make(chan struct{})

		var (
			pid         atomic.Int64
			releaseOnce sync.Once
		)

		doRelease := func() { releaseOnce.Do(func() { close(release) }) }
		defer doRelease()

		jq.cgroupOOMMonitorHook = blockedOOMMonitorSetUp(release, &pid)

		const repGroup = "oom_monitor_setup_blocks"

		dir := t.TempDir()
		executed := addReserveExecute(ctx, jq, oomBlockJob(dir, exitZeroCmd(dir), repGroup))

		So(commandExitedWithin(&pid, oomBlockWait), ShouldBeTrue)

		Convey("the runner waits for it and reports it complete within the bound", func() {
			execErr := awaitExecute(executed)
			stillZombie := isZombie(int(pid.Load()))

			doRelease()
			drainExecute(executed, execErr)

			So(execErr, ShouldBeNil)
			So(stillZombie, ShouldBeFalse)
			So(onlyJob(jq, repGroup).State, ShouldEqual, JobStateComplete)
		})
	})
}

// This is the node-14-08 case: the OOM monitor set-up blocks, the command
// exits 0, then a clean stop's kill reaches the runner through its touch loop.
// The runner must still wait for the command and report it, so the job is
// complete after a restart rather than run again.
func TestExecuteReportsStopKilledCommandWhileOOMMonitorSetUpBlocks(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()
	config, serverConfig, addr, _, clientConnectTime := jobqueueTestInit(false)
	serverConfig.Timings.TouchInterval = 50 * time.Millisecond
	serverConfig.dontWipeDevDB = true

	Convey("Given a runner whose OOM monitor set-up blocks and whose command exits 0 before a clean stop", t, func() {
		inShutdown := make(chan struct{})
		releaseShutdown := make(chan struct{})

		var shutdownOnce sync.Once

		shutdownRunnersWaitHook = func() {
			close(inShutdown)
			<-releaseShutdown
		}

		defer func() { shutdownRunnersWaitHook = nil }()

		server, _, token, err := serve(ctx, serverConfig)
		So(err, ShouldBeNil)

		jq, err := Connect(addr, config.ManagerCAFile, config.ManagerCertDomain, token, clientConnectTime)
		So(err, ShouldBeNil)

		defer disconnect(jq)

		var kills atomic.Int32

		jq.beforeServerKillHook = func() { kills.Add(1) }

		release := make(chan struct{})

		var (
			pid         atomic.Int64
			releaseOnce sync.Once
		)

		doRelease := func() { releaseOnce.Do(func() { close(release) }) }
		defer doRelease()

		jq.cgroupOOMMonitorHook = blockedOOMMonitorSetUp(release, &pid)

		const repGroup = "oom_monitor_setup_blocks_stop"

		dir := t.TempDir()
		executed := addReserveExecute(ctx, jq, oomBlockJob(dir, exitZeroCmd(dir), repGroup))

		So(commandExitedWithin(&pid, oomBlockWait), ShouldBeTrue)

		stopped := make(chan struct{})

		go func() {
			server.Stop(ctx, true)
			close(stopped)
		}()

		// a runner that has already reported has nothing for the stop to wait
		// for, so either is fine here
		select {
		case <-inShutdown:
		case <-stopped:
		case <-time.After(oomBlockWait):
		}

		Convey("it is reported, and is complete after a restart", func() {
			execErr := awaitExecute(executed)
			stillZombie := isZombie(int(pid.Load()))

			shutdownOnce.Do(func() { close(releaseShutdown) })
			<-stopped

			shutdownRunnersWaitHook = nil

			doRelease()
			drainExecute(executed, execErr)

			// with the set-up blocking the runner's main path, the stop's kill
			// reaches it (kills > 0); a runner that waited for its command at
			// once may report before the stop asks for any
			t.Logf("kills requested by the manager: %d", kills.Load())

			So(execErr, ShouldBeNil)
			So(stillZombie, ShouldBeFalse)

			server, _, token, err = serve(ctx, serverConfig)
			So(err, ShouldBeNil)

			defer server.Stop(ctx, true)

			jq2, errc := Connect(addr, config.ManagerCAFile, config.ManagerCertDomain, token, clientConnectTime)
			So(errc, ShouldBeNil)

			defer disconnect(jq2)

			So(onlyJob(jq2, repGroup).State, ShouldEqual, JobStateComplete)
		})
	})
}

// blockedOOMMonitorSetUp returns a cgroupOOMMonitorHook that records the
// command's pid and then blocks until release is closed, as a read of
// /proc/<pid>/cgroup blocked in the kernel would.
func blockedOOMMonitorSetUp(release <-chan struct{}, pid *atomic.Int64) func(int) (*cgroupOOMMonitor, error) {
	return func(p int) (*cgroupOOMMonitor, error) {
		pid.Store(int64(p))
		<-release

		return nil, os.ErrNotExist
	}
}

// exitZeroCmd is a command that exits 0 at once, leaving a file behind.
func exitZeroCmd(dir string) string {
	return "touch " + filepath.Join(dir, "exited") + "; exit 0"
}

// commandExitedWithin reports whether, within d, the hook has been entered (so
// the OOM monitor set-up is blocked) and the command has exited: it is a
// zombie, or it is gone because the runner has already waited for it.
func commandExitedWithin(pid *atomic.Int64, d time.Duration) bool {
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if p := pid.Load(); p > 0 {
			if _, err := os.Stat(filepath.Join("/proc", strconv.Itoa(int(p)))); err != nil || isZombie(int(p)) {
				return true
			}
		}

		time.Sleep(10 * time.Millisecond)
	}

	return false
}

// isZombie reports whether pid is a process that has exited but has not been
// waited for.
func isZombie(pid int) bool {
	data, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		return false
	}

	s := string(data)

	i := strings.LastIndexByte(s, ')')
	if i < 0 || i+2 >= len(s) {
		return false
	}

	return s[i+2] == 'Z'
}

// drainExecute waits, for a bounded time, for an Execute that was blocked to
// finish once released, so a failing test leaves nothing running.
func drainExecute(executed <-chan error, execErr error) {
	if !errors.Is(execErr, errExecuteDidNotReturn) {
		return
	}

	select {
	case <-executed:
	case <-time.After(3 * oomBlockWait):
	}
}

func TestExecuteReportsCommandWhileOOMKillCountReadBlocks(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()
	config, serverConfig, addr, _, clientConnectTime := jobqueueTestInit(false)

	Convey("Given a runner whose after-exit OOM kill count read blocks", t, func() {
		server, _, token, err := serve(ctx, serverConfig)
		So(err, ShouldBeNil)

		defer server.Stop(ctx, true)

		jq, err := Connect(addr, config.ManagerCAFile, config.ManagerCertDomain, token, clientConnectTime)
		So(err, ShouldBeNil)

		defer disconnect(jq)

		dir := t.TempDir()
		fifo := filepath.Join(dir, "memory.events")
		So(syscall.Mkfifo(fifo, 0o600), ShouldBeNil)

		// opening the FIFO for writing lets a blocked read see EOF
		Reset(func() {
			if w, errw := os.OpenFile(fifo, os.O_WRONLY|syscall.O_NONBLOCK, 0); errw == nil {
				w.Close()
			}
		})

		jq.cgroupOOMMonitorHook = func(int) (*cgroupOOMMonitor, error) {
			return &cgroupOOMMonitor{counters: []cgroupOOMCounter{{path: fifo, key: cgroupV2OOMKillKey}}}, nil
		}

		const repGroup = "oom_kill_count_read_blocks"

		executed := addReserveExecute(ctx, jq, oomBlockJob(dir, "kill -9 $$", repGroup))

		Convey("its SIGKILLed command is reported, without OOM attribution, within the bound", func() {
			execErr := awaitExecute(executed)
			So(execErr, ShouldNotBeNil)
			So(execErr, ShouldNotEqual, errExecuteDidNotReturn)
			So(onlyJob(jq, repGroup).FailReason, ShouldEqual, FailReasonSignal)
		})
	})
}
