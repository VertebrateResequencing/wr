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
	"strings"
	"testing"

	. "github.com/smartystreets/goconvey/convey"
)

func TestBjobsRunning(t *testing.T) {
	Convey("bjobs -r lists an element handed to a pack whose agent has not yet said it started, as LSF lists "+
		"a dispatched job, as RUN", t, func() {
		d := newDaemon(&settings{}, nil, slog.New(slog.DiscardHandler))
		d.st.Arrays[firstFakeID] = &array{ID: firstFakeID, Name: "x", Spec: "x", Queue: defaultQueue, User: "u"}
		e := &element{ID: firstFakeID, State: stateAssigned, Pack: assignPack, Host: testHost}
		d.st.Elements[e.key()] = e

		resp := d.bjobs(&cmdReq{Name: cmdBjobs, Args: []string{"-r", "-w", "-noheader"}})

		So(resp.Stderr, ShouldBeEmpty)
		So(strings.Fields(resp.Stdout), ShouldContain, firstID)
		So(strings.Fields(resp.Stdout), ShouldContain, stateRun)
	})
}

func TestBjobsSelects(t *testing.T) {
	Convey("Given a daemon with a pending element in the default queue and another in queue long", t, func() {
		d := newDaemon(&settings{}, nil, slog.New(slog.DiscardHandler))
		els := addPending(d, firstFakeID, 2)
		d.st.Arrays[els[0].ID] = &array{ID: els[0].ID, Name: "x", Spec: "x", Queue: defaultQueue, User: "u"}
		d.st.Arrays[els[1].ID] = &array{ID: els[1].ID, Name: "y", Spec: "y", Queue: "long", User: "u"}

		Convey("bjobs -q long lists only the one in queue long", func() {
			resp := d.bjobs(&cmdReq{Name: cmdBjobs, Args: []string{"-q", "long", "-o", "jobid", optNoHeader}})
			So(resp.Stderr, ShouldBeEmpty)
			So(resp.Stdout, ShouldEqual, els[1].key()+"\n")
		})

		Convey("bjobs of an id that names no job says only that it is not found, as LSF does", func() {
			resp := d.bjobs(&cmdReq{Name: cmdBjobs, Args: []string{"999"}})
			So(resp.Stdout, ShouldBeEmpty)
			So(resp.Stderr, ShouldEqual, "Job <999> is not found\n")
		})
	})
}
