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
	"strconv"
	"testing"
	"time"

	. "github.com/smartystreets/goconvey/convey"
)

func TestBkill(t *testing.T) {
	Convey("Given a daemon with a running element", t, func() {
		d := newDaemon(&settings{}, nil, slog.New(slog.DiscardHandler))
		e := &element{ID: firstFakeID, State: stateRun, Pack: assignPack}
		now := time.Now()

		Convey("bkill -r tells its pack's agent to kill it and reports it EXIT at once", func() {
			So(d.killElement(e, true, now), ShouldBeTrue)
			So(e.Kill, ShouldBeTrue)
			So(e.State, ShouldEqual, stateExit)
			So(e.Exit, ShouldEqual, exitKilledPending)
			So(e.End, ShouldEqual, now)
		})

		Convey("plain bkill tells its pack's agent to kill it, leaving it RUN until it has", func() {
			So(d.killElement(e, false, now), ShouldBeTrue)
			So(e.Kill, ShouldBeTrue)
			So(e.State, ShouldEqual, stateRun)
		})
	})

	Convey("Given a daemon with a pending element of each of the arrays wrp_a and wrp_b", t, func() {
		d := newDaemon(&settings{}, nil, slog.New(slog.DiscardHandler))
		a, b := int64(firstFakeID), int64(firstFakeID+1)
		d.st.Arrays[a] = &array{ID: a, Name: "wrp_a"}
		d.st.Arrays[b] = &array{ID: b, Name: "wrp_b"}
		els := addPending(d, a, 2)

		Convey("bkill -J wrp_a* 0 kills only wrp_a's", func() {
			resp := d.bkill(&cmdReq{Name: cmdBkill, Args: []string{"-J", "wrp_a*", "0"}})
			So(resp.Exit, ShouldEqual, 0)
			So(els[0].State, ShouldEqual, stateExit)
			So(els[1].State, ShouldEqual, statePend)
		})

		Convey("bkill 0 kills both", func() {
			resp := d.bkill(&cmdReq{Name: cmdBkill, Args: []string{"0"}})
			So(resp.Exit, ShouldEqual, 0)
			So(resp.Stdout, ShouldEqual, "Job <0> is being terminated\n")
			So(els[0].State, ShouldEqual, stateExit)
			So(els[1].State, ShouldEqual, stateExit)
		})

		Convey("once wrp_a's has been killed", func() {
			aID := strconv.FormatInt(a, 10)
			So(d.bkill(&cmdReq{Name: cmdBkill, Args: []string{aID}}).Exit, ShouldEqual, 0)

			Convey("bkill -J wrp_* 0 kills and reports only wrp_b's, the one not finished", func() {
				resp := d.bkill(&cmdReq{Name: cmdBkill, Args: []string{"-J", "wrp_*", "0"}})
				So(resp.Exit, ShouldEqual, 0)
				So(resp.Stderr, ShouldBeEmpty)
				So(resp.Stdout, ShouldEqual, "Job <"+strconv.FormatInt(b, 10)+"> is being terminated\n")
				So(els[1].State, ShouldEqual, stateExit)
			})

			Convey("bkill of its id again says it has already finished, and fails, as LSF does", func() {
				resp := d.bkill(&cmdReq{Name: cmdBkill, Args: []string{aID}})
				So(resp.Exit, ShouldEqual, exitLSF)
				So(resp.Stderr, ShouldEqual, "Job <"+aID+">: "+bkillFinished+"\n")
			})
		})

		Convey("bkill -J wrp_a* with wrp_b's id ignores -J, as LSF does, killing wrp_b's", func() {
			resp := d.bkill(&cmdReq{Name: cmdBkill, Args: []string{"-J", "wrp_a*", strconv.FormatInt(b, 10)}})
			So(resp.Exit, ShouldEqual, 0)
			So(resp.Stdout, ShouldEqual, "Job <"+strconv.FormatInt(b, 10)+"> is being terminated\n")
			So(els[0].State, ShouldEqual, statePend)
			So(els[1].State, ShouldEqual, stateExit)
		})
	})
}
