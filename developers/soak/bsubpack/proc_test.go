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
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	. "github.com/smartystreets/goconvey/convey"
)

func TestReadStat(t *testing.T) {
	Convey("Given a running process whose executable is named \"a) b\", so its comm holds \") \"", t, func() {
		sleep, err := exec.LookPath("sleep")
		So(err, ShouldBeNil)

		data, err := os.ReadFile(sleep)
		So(err, ShouldBeNil)

		exe := filepath.Join(t.TempDir(), "a) b")
		So(os.WriteFile(exe, data, 0o700), ShouldBeNil) //nolint:gosec // an executable copy of sleep

		cmd := exec.CommandContext(context.Background(), exe, "60")
		So(cmd.Start(), ShouldBeNil)

		Reset(func() {
			So(cmd.Process.Kill(), ShouldBeNil)
			So(cmd.Wait(), ShouldNotBeNil) // killed
		})

		Convey("readStat reads its parent and start time from after the comm's last \")\"", func() {
			ppid, start, ok := readStat(cmd.Process.Pid)
			So(ok, ShouldBeTrue)
			So(ppid, ShouldEqual, os.Getpid())
			So(start, ShouldNotBeEmpty)
		})
	})
}

func TestTerminate(t *testing.T) {
	Convey("Given a process that left a child behind when it exited", t, func() {
		dir := t.TempDir()
		pidFile := filepath.Join(dir, "orphan.pid")

		script := "sleep 60 & echo $! > " + pidFile + "; read x || true"
		cmd := exec.CommandContext(context.Background(), jobShell, "-c", script)
		stdin, err := cmd.StdinPipe()
		So(err, ShouldBeNil)
		So(cmd.Start(), ShouldBeNil)

		var orphan int

		So(waitFor(func() bool {
			data, _ := os.ReadFile(pidFile)                           //nolint:errcheck // not written yet
			orphan, _ = strconv.Atoi(strings.TrimSpace(string(data))) //nolint:errcheck // not written yet

			return orphan > 0
		}), ShouldBeTrue)

		Reset(func() {
			if alive(orphan) {
				syscall.Kill(orphan, syscall.SIGKILL) //nolint:errcheck // best effort
			}
		})

		root := cmd.Process.Pid
		known := processTree(root)
		So(known, ShouldHaveLength, 2)

		stdin.Close()
		So(cmd.Wait(), ShouldBeNil)
		So(alive(orphan), ShouldBeTrue)

		Convey("terminate kills it when told of the tree an earlier look found", func() {
			terminate(root, 100*time.Millisecond, known)
			So(waitFor(func() bool { return !alive(orphan) }), ShouldBeTrue)
		})

		Convey("terminate does not find it without that earlier look", func() {
			terminate(root, 100*time.Millisecond, nil)
			So(alive(orphan), ShouldBeTrue)
		})
	})

	Convey("Given a process at a pid an earlier look recorded as a different process", t, func() {
		cmd := exec.CommandContext(context.Background(), "sleep", "60")
		So(cmd.Start(), ShouldBeNil)

		pid := cmd.Process.Pid
		waited := make(chan struct{})

		go func() {
			cmd.Wait() //nolint:errcheck // killed below
			close(waited)
		}()

		Reset(func() {
			syscall.Kill(pid, syscall.SIGKILL) //nolint:errcheck // it may be gone
			<-waited
		})

		Convey("terminate of that pid spares it, as it is a reuse of an exited element's pid", func() {
			terminate(pid, 100*time.Millisecond, []proc{{pid: pid, start: "1"}})

			ended := false

			select {
			case <-waited:
				ended = true
			case <-time.After(killCheckEvery):
			}

			So(ended, ShouldBeFalse)
		})
	})

	Convey("Given a process that ignores SIGINT and SIGTERM and starts a child after terminate's first look", t,
		func() {
			pidFile := filepath.Join(t.TempDir(), "late.pid")
			script := `trap "" INT TERM; sleep 0.5; (trap "" INT TERM; exec sleep 60) & echo $! > ` + pidFile +
				`; wait`

			cmd := exec.CommandContext(context.Background(), jobShell, "-c", script)
			So(cmd.Start(), ShouldBeNil)

			go cmd.Wait() //nolint:errcheck // killed by terminate

			late := 0

			Reset(func() {
				if late > 0 && alive(late) {
					syscall.Kill(late, syscall.SIGKILL) //nolint:errcheck // best effort
				}

				syscall.Kill(cmd.Process.Pid, syscall.SIGKILL) //nolint:errcheck // it may be gone
			})

			Convey("terminate's final SIGKILL reaches that child", func() {
				terminate(cmd.Process.Pid, 2*time.Second, nil)

				data, err := os.ReadFile(pidFile)
				So(err, ShouldBeNil)

				late, err = strconv.Atoi(strings.TrimSpace(string(data)))
				So(err, ShouldBeNil)
				So(waitFor(func() bool { return !alive(late) }), ShouldBeTrue)
			})
		})

	Convey("Given root, its child and its grandchild", t, func() {
		pidFile := filepath.Join(t.TempDir(), "grandchild.pid")
		root, grandchild := startTree(`/bin/bash -c 'sleep 60 & echo $! > `+pidFile+`; wait'; true`, pidFile)

		Reset(func() {
			syscall.Kill(grandchild, syscall.SIGKILL)       //nolint:errcheck // it may be gone
			syscall.Kill(root.Process.Pid, syscall.SIGKILL) //nolint:errcheck // it may be gone
		})

		Convey("terminate of root kills the grandchild too", func() {
			terminate(root.Process.Pid, 0, nil)
			So(endedSoon(grandchild), ShouldBeTrue)
		})
	})

	Convey("Given two unrelated processes started a few clock ticks apart", t, func() {
		other := exec.CommandContext(context.Background(), "sleep", "60")
		So(other.Start(), ShouldBeNil)

		go other.Wait() //nolint:errcheck // killed below

		time.Sleep(100 * time.Millisecond)

		root := exec.CommandContext(context.Background(), "sleep", "60")
		So(root.Start(), ShouldBeNil)

		go root.Wait() //nolint:errcheck // killed below

		Reset(func() {
			syscall.Kill(other.Process.Pid, syscall.SIGKILL) //nolint:errcheck // it may be gone
			syscall.Kill(root.Process.Pid, syscall.SIGKILL)  //nolint:errcheck // it may be gone
		})

		known := processTree(other.Process.Pid)
		So(known, ShouldHaveLength, 1)

		Convey("terminate of one, told of the other as known, kills both", func() {
			terminate(root.Process.Pid, 0, known)
			So(endedSoon(other.Process.Pid), ShouldBeTrue)
			So(endedSoon(root.Process.Pid), ShouldBeTrue)
		})
	})

	Convey("Given a process whose pid terminate's first look found held by a process since gone", t, func() {
		cmd := exec.CommandContext(context.Background(), "sleep", "60")
		So(cmd.Start(), ShouldBeNil)

		pid := cmd.Process.Pid
		waited := make(chan struct{})

		go func() {
			cmd.Wait() //nolint:errcheck // killed below
			close(waited)
		}()

		Reset(func() {
			syscall.Kill(pid, syscall.SIGKILL) //nolint:errcheck // it may be gone
			<-waited
		})

		looks := 0
		look := func(root int) []proc {
			looks++
			if looks == 1 {
				return []proc{{pid: root, start: "1"}}
			}

			return processTree(root)
		}

		Convey("terminate of that pid, knowing nothing of it, spares it, as it is a reuse during the grace "+
			"period", func() {
			terminateLooking(look, pid, 0, nil)

			ended := false

			select {
			case <-waited:
				ended = true
			case <-time.After(killCheckEvery):
			}

			So(looks, ShouldEqual, 2)
			So(ended, ShouldBeFalse)
		})
	})
}

// startTree starts script, which writes the pid of a descendant to pidFile,
// under jobShell, returning the started command and that pid.
func startTree(script, pidFile string) (*exec.Cmd, int) {
	cmd := exec.CommandContext(context.Background(), jobShell, "-c", script)
	So(cmd.Start(), ShouldBeNil)

	go cmd.Wait() //nolint:errcheck // killed by the test

	pid := 0

	So(waitFor(func() bool {
		data, _ := os.ReadFile(pidFile)                        //nolint:errcheck // not written yet
		pid, _ = strconv.Atoi(strings.TrimSpace(string(data))) //nolint:errcheck // not written yet

		return pid > 0
	}), ShouldBeTrue)

	return cmd, pid
}

// endedSoon reports whether the process at pid has ended, gone or a zombie not
// yet reaped, within killCheckEvery: terminate has sent its signals by the time
// it returns, and a signal that kills takes far less than that to.
func endedSoon(pid int) bool {
	deadline := time.Now().Add(killCheckEvery)

	for {
		data, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
		if err != nil {
			return true
		}

		s := string(data)
		if state := strings.Fields(s[strings.LastIndexByte(s, ')')+1:]); len(state) > 0 && state[0] == "Z" {
			return true
		}

		if time.Now().After(deadline) {
			return false
		}

		time.Sleep(testPoll)
	}
}
