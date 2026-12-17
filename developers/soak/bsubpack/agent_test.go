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
	"log/slog"
	"slices"
	"syscall"
	"testing"

	. "github.com/smartystreets/goconvey/convey"
)

func TestAgentElements(t *testing.T) {
	Convey("An element whose command exits 0 while its pack is ending is reported killed, as LSF reports "+
		"a job it killed", t, func() {
		a := newAgent(&settings{slots: 1}, assignPack, testHost)
		a.log = slog.New(slog.DiscardHandler)
		a.stopping.Store(true)

		a.start(startOrder{Key: firstID, ID: firstFakeID, Cmd: "exit 0", Cwd: t.TempDir()})
		a.reapers.Wait()

		a.mu.Lock()
		defer a.mu.Unlock()

		So(a.finished, ShouldHaveLength, 1)
		So(a.finished[0].Exit, ShouldEqual, exitSignalBase+int(syscall.SIGTERM))
	})

	Convey("An element's environment keeps the submission's variables but not its LSB_ ones", t, func() {
		a := &agent{pack: assignPack}
		env := a.envFor(startOrder{ID: firstFakeID, Env: []string{"LSB_SUBMIT_ONLY=1", "KEEP=1"}})

		So(env, ShouldContain, "KEEP=1")
		So(slices.ContainsFunc(env, func(kv string) bool { return kv == "LSB_SUBMIT_ONLY=1" }), ShouldBeFalse)
	})
}
