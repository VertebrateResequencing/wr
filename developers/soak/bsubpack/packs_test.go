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
	"fmt"
	"log/slog"
	"testing"
	"time"

	. "github.com/smartystreets/goconvey/convey"
)

// recLauncher records the packs a daemon submits and kills, without running
// any.
type recLauncher struct {
	seq     int
	submits [][]string
	killed  []string
}

func newProvisionDaemon(t *testing.T) (*daemon, *recLauncher) {
	t.Helper()

	set := &settings{dir: t.TempDir(), slots: testSlots, maxPacks: 10, queue: defaultQueue, packMaxAge: time.Hour}
	l := &recLauncher{}

	return newDaemon(set, l, slog.New(slog.DiscardHandler)), l
}

func (l *recLauncher) submit(_ context.Context, n int, _ string) ([]string, error) {
	l.seq++

	ids := make([]string, 0, n)
	for i := range n {
		ids = append(ids, fmt.Sprintf("%d[%d]", 2000+l.seq, i+1))
	}

	l.submits = append(l.submits, ids)

	return ids, nil
}

func (l *recLauncher) states(context.Context, []string) (map[string]string, error) {
	return map[string]string{}, nil
}

func (l *recLauncher) kill(_ context.Context, ids []string) {
	l.killed = append(l.killed, ids...)
}

func TestProvision(t *testing.T) {
	ctx := context.Background()
	t0 := time.Now()

	Convey("Given a daemon whose packs hold 2 runners, with no packs", t, func() {
		d, l := newProvisionDaemon(t)
		interval := d.every.provision

		Convey("3 pending elements get no packs until their shortfall has lasted one provisioning interval, "+
			"then 2", func() {
			addPending(d, firstFakeID, 3)

			d.provisionAt(ctx, t0)
			So(l.submits, ShouldBeEmpty)

			d.provisionAt(ctx, t0.Add(interval/2))
			So(l.submits, ShouldBeEmpty)

			d.provisionAt(ctx, t0.Add(interval+time.Millisecond))
			So(l.submits, ShouldResemble, [][]string{{"2001[1]", "2001[2]"}})

			d.provisionAt(ctx, t0.Add(2*interval+2*time.Millisecond))
			So(l.submits, ShouldHaveLength, 1)
			So(l.killed, ShouldBeEmpty)
		})

		Convey("a shortfall that clears within one provisioning interval starts its wait again", func() {
			els := addPending(d, firstFakeID, 3)

			d.provisionAt(ctx, t0)
			finishAll(els, t0)
			d.provisionAt(ctx, t0.Add(interval/2))

			addPending(d, firstFakeID+10, 3)
			d.provisionAt(ctx, t0.Add(interval+time.Millisecond))
			So(l.submits, ShouldBeEmpty)

			d.provisionAt(ctx, t0.Add(2*interval+2*time.Millisecond))
			So(l.submits, ShouldHaveLength, 1)
		})
	})

	Convey("Given packs of 2 runners queued 10, 6 and 1 minutes ago, and 3 pending elements needing only 2 "+
		"of them", t, func() {
		d, l := newProvisionDaemon(t)

		addQueued(d, "100[1]", t0.Add(-10*time.Minute))
		addQueued(d, "200[1]", t0.Add(-6*time.Minute))
		addQueued(d, "300[1]", t0.Add(-time.Minute))
		addPending(d, firstFakeID, 3)

		Convey("the newest is bkilled once the surplus has lasted surplusAge, and the older keep their queue "+
			"places", func() {
			d.provisionAt(ctx, t0)
			So(l.killed, ShouldBeEmpty)

			d.provisionAt(ctx, t0.Add(surplusAge-time.Second))
			So(l.killed, ShouldBeEmpty)

			d.provisionAt(ctx, t0.Add(surplusAge+time.Second))
			So(l.killed, ShouldResemble, []string{"300[1]"})
			So(d.st.Packs["300[1]"].State, ShouldEqual, packDead)
			So(d.st.Packs["200[1]"].State, ShouldEqual, packQueued)
			So(d.st.Packs["100[1]"].State, ShouldEqual, packQueued)
			So(l.submits, ShouldBeEmpty)
		})

		Convey("a surplus that ends before surplusAge kills nothing, and starts its wait again", func() {
			d.provisionAt(ctx, t0)

			more := addPending(d, firstFakeID+10, 2)
			d.provisionAt(ctx, t0.Add(time.Minute))

			finishAll(more, t0.Add(time.Minute))
			resumed := t0.Add(surplusAge + time.Second)
			d.provisionAt(ctx, resumed)
			So(l.killed, ShouldBeEmpty)

			d.provisionAt(ctx, resumed.Add(surplusAge+time.Second))
			So(l.killed, ShouldResemble, []string{"300[1]"})
		})
	})

	Convey("Given 3 packs of one array queued a minute ago, and 3 pending elements needing only 2 of them", t,
		func() {
			d, l := newProvisionDaemon(t)

			for i := range 3 {
				addQueued(d, fmt.Sprintf("400[%d]", i+1), t0.Add(-time.Minute))
			}

			addPending(d, firstFakeID, 3)

			Convey("the highest index, last in LSF's queue, is bkilled once the surplus has lasted surplusAge",
				func() {
					d.provisionAt(ctx, t0)
					d.provisionAt(ctx, t0.Add(surplusAge+time.Second))
					So(l.killed, ShouldResemble, []string{"400[3]"})
				})
		})
}

// addPending adds n pending non-array elements with ids from first.
func addPending(d *daemon, first int64, n int) []*element {
	els := make([]*element, 0, n)

	for i := range int64(n) {
		e := &element{ID: first + i, State: statePend, Order: uint64(first + i)} //nolint:gosec // small test ids
		d.st.Elements[e.key()] = e
		els = append(els, e)
	}

	return els
}

func finishAll(els []*element, now time.Time) {
	for _, e := range els {
		e.finish(exitKilledPending, now)
	}
}

func addQueued(d *daemon, id string, submitted time.Time) {
	d.st.Packs[id] = &pack{ID: id, State: packQueued, Slots: testSlots, Submitted: submitted}
}
