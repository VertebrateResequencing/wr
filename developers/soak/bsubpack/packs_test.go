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
	"sync"
	"testing"
	"time"

	. "github.com/smartystreets/goconvey/convey"
)

// The ids of the packs these tests add.
const (
	oldestPack = "100[1]"
	olderPack  = "200[1]"
	newestPack = "300[1]"
	upPack     = "500[1]"
	queuedPack = "600[1]"
	assignPack = "1[1]"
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

		addQueued(d, oldestPack, t0.Add(-10*time.Minute))
		addQueued(d, olderPack, t0.Add(-6*time.Minute))
		addQueued(d, newestPack, t0.Add(-time.Minute))
		addPending(d, firstFakeID, 3)

		Convey("the newest is bkilled once the surplus has lasted surplusAge, and the older keep their queue "+
			"places", func() {
			d.provisionAt(ctx, t0)
			So(l.killed, ShouldBeEmpty)

			d.provisionAt(ctx, t0.Add(surplusAge-time.Second))
			So(l.killed, ShouldBeEmpty)

			d.provisionAt(ctx, t0.Add(surplusAge+time.Second))
			So(l.killed, ShouldResemble, []string{newestPack})
			So(d.st.Packs[newestPack].State, ShouldEqual, packDead)
			So(d.st.Packs[olderPack].State, ShouldEqual, packQueued)
			So(d.st.Packs[oldestPack].State, ShouldEqual, packQueued)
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
			So(l.killed, ShouldResemble, []string{newestPack})
		})
	})

	Convey("Given packs of 2 runners queued 10, 6 and 1 minutes ago, and 4 pending elements needing the older "+
		"2", t, func() {
		d, l := newProvisionDaemon(t)

		addQueued(d, oldestPack, t0.Add(-10*time.Minute))
		addQueued(d, olderPack, t0.Add(-6*time.Minute))
		addQueued(d, newestPack, t0.Add(-time.Minute))
		els := addPending(d, firstFakeID, 4)

		Convey("packs that became surplus seconds before the newest had been for surplusAge keep their queue "+
			"places", func() {
			d.provisionAt(ctx, t0)

			finishAll(els, t0.Add(surplusAge-2*time.Second))
			d.provisionAt(ctx, t0.Add(surplusAge-time.Second))

			d.provisionAt(ctx, t0.Add(surplusAge+time.Second))
			So(l.killed, ShouldResemble, []string{newestPack})
			So(d.st.Packs[olderPack].State, ShouldEqual, packQueued)
			So(d.st.Packs[oldestPack].State, ShouldEqual, packQueued)

			Convey("and are bkilled, newest first, once they have been surplus for surplusAge", func() {
				d.provisionAt(ctx, t0.Add(2*surplusAge))
				So(l.killed, ShouldResemble, []string{newestPack, olderPack, oldestPack})
			})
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

func TestPackEndsLogged(t *testing.T) {
	ctx := context.Background()
	t0 := time.Now()

	Convey("Given a daemon with a pack up and one queued, logging to a recorder", t, func() {
		set := &settings{dir: t.TempDir(), slots: testSlots, maxPacks: 10, queue: defaultQueue, packMaxAge: time.Hour}
		h := &recHandler{}
		d := newDaemon(set, &recLauncher{}, slog.New(h))

		d.st.Packs[upPack] = &pack{ID: upPack, State: packUp, Slots: testSlots, Started: t0}
		addQueued(d, queuedPack, t0)

		Convey("the up pack is logged as ended when its agent reports it is exiting, as on LSF's kill signal",
			func() {
				resp := d.sync(ctx, &syncReq{Pack: upPack, Host: testHost, Slots: testSlots, Exiting: true})
				So(resp.Exit, ShouldBeTrue)
				So(h.ended(), ShouldResemble, []string{"500[1] agent exiting"})
			})

		Convey("the up pack is logged as ended when its idle agent wants to exit", func() {
			resp := d.sync(ctx, &syncReq{Pack: upPack, Host: testHost, Slots: testSlots, WantExit: true})
			So(resp.Exit, ShouldBeTrue)
			So(h.ended(), ShouldResemble, []string{"500[1] agent idle"})
		})

		Convey("the up pack is logged as ended when the daemon is stopping", func() {
			d.stopping = true

			resp := d.sync(ctx, &syncReq{Pack: upPack, Host: testHost, Slots: testSlots})
			So(resp.Exit, ShouldBeTrue)
			So(h.ended(), ShouldResemble, []string{"500[1] stopping"})
		})

		Convey("the up pack is logged as ended once it is older than packMaxAge", func() {
			d.st.Packs[upPack].Started = t0.Add(-2 * set.packMaxAge)

			resp := d.sync(ctx, &syncReq{Pack: upPack, Host: testHost, Slots: testSlots})
			So(resp.Exit, ShouldBeTrue)
			So(h.ended(), ShouldResemble, []string{"500[1] too old"})
		})

		Convey("the up pack whose exiting agent still reports a process running is not closed: the agent is "+
			"told to kill it, and nothing is logged as ended", func() {
			stray := runInfo{Key: "999[1]", Pid: 12345, Start: t0}

			resp := d.sync(ctx, &syncReq{Pack: upPack, Host: testHost, Slots: testSlots, Exiting: true,
				Running: []runInfo{stray}})
			So(resp.Exit, ShouldBeFalse)
			So(resp.Kill, ShouldResemble, []string{stray.Key})
			So(h.ended(), ShouldBeEmpty)
			So(d.st.Packs[upPack].State, ShouldEqual, packUp)
		})

		Convey("each pack bjobs says has ended is logged as ended", func() {
			d.applyPackStates([]string{upPack, queuedPack},
				map[string]string{upPack: stateExit, queuedPack: stateDone}, t0.Add(time.Second))
			So(h.ended(), ShouldResemble, []string{"500[1] lsf EXIT", "600[1] lsf DONE"})
		})

		Convey("a surplus queued pack bkilled is logged as ended", func() {
			d.provisionAt(ctx, t0)
			d.provisionAt(ctx, t0.Add(surplusAge+time.Second))
			So(h.ended(), ShouldResemble, []string{"600[1] surplus"})
		})
	})
}

// recHandler is a slog.Handler that keeps every record.
type recHandler struct {
	mu      sync.Mutex
	records []slog.Record
}

func (h *recHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *recHandler) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.records = append(h.records, r.Clone())

	return nil
}

func (h *recHandler) WithAttrs([]slog.Attr) slog.Handler { return h }

func (h *recHandler) WithGroup(string) slog.Handler { return h }

// ended returns the "<id> <how>" of each "pack ended" record, in order.
func (h *recHandler) ended() []string {
	h.mu.Lock()
	defer h.mu.Unlock()

	var ended []string

	for _, r := range h.records {
		if r.Message != "pack ended" {
			continue
		}

		var id, how string

		r.Attrs(func(a slog.Attr) bool {
			switch a.Key {
			case "id":
				id = a.Value.String()
			case "how":
				how = a.Value.String()
			}

			return true
		})

		ended = append(ended, id+" "+how)
	}

	return ended
}
