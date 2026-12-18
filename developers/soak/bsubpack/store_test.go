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
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	. "github.com/smartystreets/goconvey/convey"
)

func TestPruneArraysAndEnvs(t *testing.T) {
	Convey("Pruning keeps the environment of an array that still has an element, and drops one no kept "+
		"array uses", t, func() {
		d := newDaemon(&settings{}, nil, slog.New(slog.DiscardHandler))
		d.st.Arrays[firstFakeID] = &array{ID: firstFakeID, EnvKey: "live"}
		d.st.Arrays[firstFakeID+1] = &array{ID: firstFakeID + 1, EnvKey: "gone"}
		d.st.Envs["live"] = []string{"PATH=/bin"}
		d.st.Envs["gone"] = []string{"PATH=/usr/bin"}
		addPending(d, firstFakeID, 1)

		d.pruneArraysAndEnvs()

		So(d.st.Envs, ShouldContainKey, "live")
		So(d.st.Envs, ShouldNotContainKey, "gone")
	})
}

func TestPrune(t *testing.T) {
	Convey("Given a daemon that keeps finished elements an hour and exits after a minute idle", t, func() {
		d := newDaemon(&settings{keepFinished: time.Hour, daemonIdle: time.Minute}, nil,
			slog.New(slog.DiscardHandler))
		now := time.Now()
		shut := false
		d.shutdown = func() { shut = true }

		Convey("prune keeps an element that finished under an hour ago, and drops one that finished over "+
			"an hour ago", func() {
			recent := &element{ID: firstFakeID, State: stateDone, End: now.Add(-time.Minute)}
			old := &element{ID: firstFakeID + 1, State: stateDone, End: now.Add(-2 * time.Hour)}
			d.st.Elements[recent.key()] = recent
			d.st.Elements[old.key()] = old

			d.prune(now)

			So(d.st.Elements, ShouldContainKey, recent.key())
			So(d.st.Elements, ShouldNotContainKey, old.key())
		})

		Convey("idle for an hour", func() {
			d.idleSince = now.Add(-time.Hour)

			Convey("prune does not exit while its only live thing is a queued pack", func() {
				d.st.Packs["1[1]"] = &pack{ID: "1[1]", State: packQueued}

				d.prune(now)

				So(shut, ShouldBeFalse)
			})

			Convey("prune exits with nothing live", func() {
				d.prune(now)

				So(shut, ShouldBeTrue)
			})
		})
	})
}

func TestLoadQueuesPendingInOrder(t *testing.T) {
	Convey("A restarted daemon queues its saved pending elements in submission order", t, func() {
		set := &settings{dir: t.TempDir()}
		d := newDaemon(set, nil, slog.New(slog.DiscardHandler))

		const pending = 20

		var order uint64 = 100

		want := make([]string, 0, pending)

		for i := range int64(pending) {
			e := &element{ID: firstFakeID + i, State: statePend, Order: order}
			d.st.Elements[e.key()] = e
			want = append(want, e.key())
			order--
		}

		slices.Reverse(want)

		d.dirty = true
		So(d.save(), ShouldBeNil)

		restarted := newDaemon(set, nil, slog.New(slog.DiscardHandler))
		So(restarted.load(), ShouldBeNil)
		So(restarted.pendQ, ShouldResemble, want)
	})
}

func TestWriteAtomicReplaces(t *testing.T) {
	Convey("writeAtomic replaces the file whole: a reader of the old file still reads its old content", t, func() {
		path := filepath.Join(t.TempDir(), "state.json")
		So(os.WriteFile(path, []byte("old"), 0o600), ShouldBeNil)

		f, err := os.Open(path)
		So(err, ShouldBeNil)

		defer f.Close()

		So(writeAtomic(path, []byte("new!")), ShouldBeNil)

		got, err := io.ReadAll(f)
		So(err, ShouldBeNil)
		So(string(got), ShouldEqual, "old")

		now, err := os.ReadFile(path)
		So(err, ShouldBeNil)
		So(string(now), ShouldEqual, "new!")
	})
}
