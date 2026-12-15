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

package jobqueue

// This file checks counts of a rep group whose archived dependents an add of
// a member of their dep group puts back live: the 2g.3 fix's seventh review
// (2026-12-15) found that such a key, live with a history entry and no record
// history has yet to fold, which the store had yet to resolve when a count
// read it, was taken out of the count twice once a resolve meanwhile (the
// folder's, or another count's install of what it searched) put it in the
// store's class sums of such keys (adj): by those sums and by the count's own
// correction. Set WR_HIST_STORM_PUTBACK to soak the loops without hooks.

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	. "github.com/smartystreets/goconvey/convey"
)

func TestHistoryCountOfAPutBackKeyResolvedMeanwhile(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	for name, count := range histCountKinds() {
		Convey("Given 30 archived jobs of grow, 10 of them dependents put back by an add of a member of "+
			"their dep group, unresolved; "+name+" during whose gathering the folder's resolve puts them in "+
			"the store's sums of live keys answers as the walk does", t, func() {
			pauseLogFolder()

			s, want := histPutBackStore(ctx, t, 30, 10, "resolve")

			Reset(func() {
				logHistCountBatchHook.Store(nil)
				So(s.close(ctx), ShouldBeNil)
			})

			var (
				fired      atomic.Bool
				resolveErr error
			)

			hook := func() {
				if fired.CompareAndSwap(false, true) {
					resolveErr = s.resolvePending()
				}
			}
			logHistCountBatchHook.Store(&hook)

			got, err := count(s, histGrowRepGroup)

			logHistCountBatchHook.Store(nil)

			So(err, ShouldBeNil)
			So(fired.Load(), ShouldBeTrue)
			So(resolveErr, ShouldBeNil)
			So(histUnresolvedCounted(s), ShouldEqual, 0)
			So(got, ShouldEqual, want)
		})
	}

	Convey("Given the same put-back dependents, a status count during whose gathering another count searches "+
		"for them and resolves them answers as the walk does, as does the other", t, func() {
		pauseLogFolder()

		s, want := histPutBackStore(ctx, t, 30, 10, "install")

		Reset(func() {
			logHistCountBatchHook.Store(nil)
			So(s.close(ctx), ShouldBeNil)
		})

		var (
			fired    atomic.Bool
			inner    int
			innerErr error
		)

		hook := func() {
			if fired.CompareAndSwap(false, true) {
				inner, innerErr = histStatusCount(s, histGrowRepGroup)
			}
		}
		logHistCountBatchHook.Store(&hook)

		got, err := histStatusCount(s, histGrowRepGroup)

		logHistCountBatchHook.Store(nil)

		So(err, ShouldBeNil)
		So(innerErr, ShouldBeNil)
		So(fired.Load(), ShouldBeTrue)
		So(inner, ShouldEqual, want)
		So(s.state.pending.unresolvedCount(), ShouldEqual, 0)
		So(got, ShouldEqual, want)
	})
}

func TestHistoryCountsWhilePutBacksResolveAreExact(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()
	iters := histStormSize("WR_HIST_STORM_PUTBACK", 10)

	for _, batch := range histStormBatches() {
		Convey(fmt.Sprintf("Given %d keys a batch, put-back dependents and the folder running, status counts "+
			"looping in 4 goroutines each answer as the walk does", batch), t, func() {
			histUseBatch(batch)

			var total, wrong atomic.Int64

			for iter := range iters {
				resume := pauseLogFolder()
				s, want := histPutBackStore(ctx, t, 1300, 1000, fmt.Sprintf("folder %d", iter))

				histCountLoops(s, want, 4, iter, &total, &wrong, func() {
					time.Sleep(160 * time.Millisecond)
					resume()
				})

				So(s.close(ctx), ShouldBeNil)
			}

			t.Logf("HISTSTORM PUTBACK FOLDER counts %d wrong %d", total.Load(), wrong.Load())
			So(wrong.Load(), ShouldEqual, 0)
		})

		Convey(fmt.Sprintf("Given %d keys a batch, put-back dependents and no folder, 8 status counts at once, "+
			"each of which may search for and resolve them, each answer as the walk does", batch), t, func() {
			histUseBatch(batch)
			pauseLogFolder()

			var total, wrong atomic.Int64

			for iter := range iters {
				s, want := histPutBackStore(ctx, t, 900, 600, fmt.Sprintf("counts %d", iter))

				histCountLoops(s, want, 8, iter, &total, &wrong, nil)

				So(s.close(ctx), ShouldBeNil)
			}

			t.Logf("HISTSTORM PUTBACK COUNTS counts %d wrong %d", total.Load(), wrong.Load())
			So(wrong.Load(), ShouldEqual, 0)
		})
	}
}

// histPutBackStore returns a store, its folder paused, with n archived jobs
// of grow, of which dependents are dependents of dep group g, folded and
// sealed, then put back by an add of a member of g named member (live with a
// history entry and no record history has yet to fold), the store holding
// them unresolved; and how many of grow's archived jobs the walk counts.
func histPutBackStore(ctx context.Context, t *testing.T, n, dependents int, member string) (*logStore, int) {
	t.Helper()

	s := openLogStoreIn(ctx, t.TempDir())

	deps := make([]*Job, n)
	for i := range deps {
		deps[i] = testDBJob(fmt.Sprintf("echo put back dependent %d", i), histGrowRepGroup)
		if i < dependents {
			deps[i].Dependencies = Dependencies{NewDepGroupDependency("g")}
		}
	}

	_, err := s.storeNewJobsGuarded(ctx, deps, false, nil)
	So(err, ShouldBeNil)
	So(archiveJobsInStore(s, histLiveCostCompleted(deps)), ShouldBeNil)
	So(s.foldNow(), ShouldBeNil)
	So(s.sealNow(), ShouldBeNil)
	So(s.foldNow(), ShouldBeNil)

	m := testDBJob("echo put back member "+member, "member")
	m.DepGroups = []string{"g"}

	stored, err := s.storeNewJobsGuarded(ctx, []*Job{m}, false, nil)
	So(err, ShouldBeNil)
	So(stored.jobsToQueue, ShouldHaveLength, dependents+1)
	So(histUnresolvedCounted(s), ShouldEqual, dependents)

	want, err := walkCompleteCount(s, histGrowRepGroup)
	So(err, ShouldBeNil)
	So(want, ShouldEqual, n-dependents)

	return s, want
}

// histUnresolvedCounted returns how many of the keys s's histPending holds
// unresolved are live with a history entry and have no record history has
// yet to fold, so that once resolved they are in adj.
func histUnresolvedCounted(s *logStore) int {
	p := s.state.pending

	p.mu.RLock()
	defer p.mu.RUnlock()

	var n int

	for k := range p.unresolved {
		if e := p.keys[k]; e.counted() {
			n++
		}
	}

	return n
}

// histCountLoops runs status counts of grow in s in n goroutines, each
// starting a little after the last, counting them in total and those not
// want in wrong: until during, if not nil, returns, else one each.
func histCountLoops(s *logStore, want, n, iter int, total, wrong *atomic.Int64, during func()) {
	var (
		wg   sync.WaitGroup
		stop atomic.Bool
	)

	for g := range n {
		wg.Go(func() {
			time.Sleep(time.Duration(g*(iter%31+1)) * time.Millisecond)

			for {
				got, err := histStatusCount(s, histGrowRepGroup)

				total.Add(1)

				if err != nil || got != want {
					wrong.Add(1)
				}

				if during == nil || stop.Load() {
					return
				}
			}
		})
	}

	if during != nil {
		during()
		stop.Store(true)
	}

	wg.Wait()
}
