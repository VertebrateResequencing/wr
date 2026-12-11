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
}
