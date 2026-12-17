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
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	. "github.com/smartystreets/goconvey/convey"
)

const (
	stubPackID   = "826011[1]"
	stubElement  = firstID + "[1]"
	stubOutage   = `echo "LSF is down. Please wait..." >&2; exit 255`
	stubHangWait = time.Second
)

func TestPollPacks(t *testing.T) {
	Convey("Given a daemon with a pack running an element, polling LSF through a stub bjobs", t, func() {
		ctx := context.Background()

		packState := func(d *daemon) string { return d.st.Packs[stubPackID].State }
		elementState := func(d *daemon) string { return d.st.Elements[stubElement].State }

		Convey("an LSF outage, where bjobs only complains on stderr and exits 255, leaves the pack and its "+
			"element running", func() {
			d := newStubbedDaemon(t, stubOutage)
			d.pollPacks(ctx)

			So(packState(d), ShouldEqual, packUp)
			So(elementState(d), ShouldEqual, stateRun)
		})

		Convey("a bjobs killed at its timeout after listing only part of its answer leaves the packs running, "+
			"the one it listed as ended too", func() {
			d := newStubbedDaemon(t, `echo "826012 1 DONE"; exec sleep 30`)
			d.st.Packs["826012[1]"] = &pack{ID: "826012[1]", State: packUp, Slots: testSlots,
				Submitted: time.Now().Add(-2 * missingGrace)}

			tctx, cancel := context.WithTimeout(ctx, stubHangWait)
			defer cancel()

			d.pollPacks(tctx)

			So(packState(d), ShouldEqual, packUp)
			So(elementState(d), ShouldEqual, stateRun)
			So(d.st.Packs["826012[1]"].State, ShouldEqual, packUp)
		})

		Convey("a pack bjobs does not list, without saying it is not found, is still running", func() {
			d := newStubbedDaemon(t, `exit 0`)
			d.pollPacks(ctx)

			So(packState(d), ShouldEqual, packUp)
			So(elementState(d), ShouldEqual, stateRun)
		})

		Convey("a pack whose array bjobs says is not found is gone, with its element", func() {
			d := newStubbedDaemon(t, `echo "Job <826011> is not found" >&2; exit 255`)
			d.pollPacks(ctx)

			So(packState(d), ShouldEqual, packDead)
			So(elementState(d), ShouldEqual, stateExit)
			So(d.st.Elements[stubElement].Exit, ShouldEqual, exitPackGone)
		})

		Convey("a pack bjobs lists as ended is gone, even when another array is not found", func() {
			d := newStubbedDaemon(t, `echo "826011 1 EXIT"; echo "Job <826099> is not found" >&2; exit 255`)
			d.st.Packs["826099[1]"] = &pack{ID: "826099[1]", State: packQueued, Slots: testSlots,
				Submitted: time.Now()}
			d.pollPacks(ctx)

			So(packState(d), ShouldEqual, packDead)
			So(elementState(d), ShouldEqual, stateExit)

			Convey("but a pack submitted within missingGrace is not taken as gone for being not found", func() {
				So(d.st.Packs["826099[1]"].State, ShouldEqual, packQueued)
			})
		})

		Convey("a not-found line among other complaints is still an LSF failure", func() {
			d := newStubbedDaemon(t, `echo "Job <826011> is not found" >&2; echo "LSF is down." >&2; exit 255`)
			d.pollPacks(ctx)

			So(packState(d), ShouldEqual, packUp)
			So(elementState(d), ShouldEqual, stateRun)
		})
	})
}

// newStubbedDaemon returns a daemon whose real bjobs is a bash stub running
// script, with one pack, up since before missingGrace, running one element.
func newStubbedDaemon(t *testing.T, script string) *daemon {
	t.Helper()

	dir := t.TempDir()
	bjobs := filepath.Join(dir, "bjobs")

	if err := os.WriteFile(bjobs, []byte("#!/bin/bash\n"+script+"\n"), 0o700); err != nil { //nolint:gosec // a test stub
		t.Fatal(err)
	}

	set := &settings{dir: dir, slots: testSlots, packMaxAge: time.Hour}
	d := newDaemon(set, &lsfLauncher{set: set, bjobs: bjobs}, slog.New(slog.DiscardHandler))

	began := time.Now().Add(-2 * missingGrace)
	d.st.Packs[stubPackID] = &pack{ID: stubPackID, State: packUp, Slots: testSlots, Submitted: began, Started: began}
	d.st.Elements[stubElement] = &element{
		ID: firstFakeID, Index: 1, Array: true, State: stateRun, Pack: stubPackID, Pid: 1, Start: began,
	}

	return d
}
