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
	"testing"
	"time"

	. "github.com/smartystreets/goconvey/convey"
)

func TestSyncSettles(t *testing.T) {
	Convey("Given a daemon with an element handed to pack 1[1] in the reply of sequence 5", t, func() {
		d := newDaemon(&settings{}, nil, slog.New(slog.DiscardHandler))
		e := &element{ID: firstFakeID, State: stateAssigned, Pack: assignPack, Seq: 5}
		d.st.Elements[e.key()] = e

		Convey("an agent that acknowledged that reply and does not mention the element has ended it", func() {
			d.settleUnreported(e, 5, time.Now())

			So(e.State, ShouldEqual, stateExit)
			So(e.Exit, ShouldEqual, exitPackGone)
			So(d.pendQ, ShouldBeEmpty)
		})

		Convey("an agent that later reports it ended with exit 0 does not change it from EXIT once bkill -r has "+
			"ended it, as LSF does not", func() {
			p := &pack{ID: assignPack, State: packUp}
			killed := time.Now()
			So(d.killElement(e, true, killed), ShouldBeTrue)

			d.applyFinished(p, endInfo{Key: e.key(), Exit: 0, End: killed.Add(time.Second)})

			So(e.State, ShouldEqual, stateExit)
			So(e.Exit, ShouldEqual, exitKilledPending)
			So(e.End, ShouldEqual, killed)
		})

		Convey("an agent that never acknowledged that reply may not have started it, so it is pending again", func() {
			d.settleUnreported(e, 4, time.Now())

			So(e.State, ShouldEqual, statePend)
			So(d.pendQ, ShouldResemble, []string{e.key()})
		})
	})

	Convey("A restarted daemon whose saved pack sequence is older than its agent acknowledged moves on to "+
		"the acknowledged one", t, func() {
		d := newDaemon(&settings{}, nil, slog.New(slog.DiscardHandler))
		d.st.Packs[assignPack] = &pack{ID: assignPack, State: packUp, Started: time.Now(), Seq: 3}

		p := d.packFor(&syncReq{Pack: assignPack, Host: testHost, Slots: 1, AckSeq: 7}, time.Now())

		So(p.Seq, ShouldEqual, 7)
	})
}
