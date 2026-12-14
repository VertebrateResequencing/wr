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

// This file checks what a rep group's count costs with many sealed segments
// and many live keys with a history entry (jobs run again): the 2g.3 fix's
// review (2026-12-11) found a count corrected for every such key, store-wide,
// searching every segment for each, so 20,000 of them in 300 segments took
// 2.6s a count, and a count racing the folder's commits never finished; its
// second review (2026-12-13) found each count still searched the segments for
// each such key the folder had yet to note, after a reopen or a burst of
// re-adds: 1.2s a count with 236,000 of them in 300 segments, until the
// folder's next round.

import (
	"context"
	"fmt"
	"iter"
	"maps"
	"slices"
	"sync"
	"testing"
	"time"

	. "github.com/smartystreets/goconvey/convey"
)

const (
	// histLiveCostSegsSmall and histLiveCostSegsLarge are how many sealed
	// segments the stores the cost test compares hold, each of
	// histLiveCostPerSeg completions of histGrowRepGroup, and histLiveCostLive
	// how many live keys with a history entry the larger one also holds.
	histLiveCostSegsSmall = 4
	histLiveCostSegsLarge = 60
	histLiveCostPerSeg    = 100
	histLiveCostLive      = 3000

	// histLiveCostRepeats is how many counts and limit 1 queries the cost
	// test makes of each store, and histLiveCostCounters how many it makes at
	// once.
	histLiveCostRepeats  = 20
	histLiveCostCounters = 8
)

func TestHistoryPendingForgetsRepGroupsNoKeyHas(t *testing.T) {
	Convey("Given pending keys, two resolved, under rep groups a and b, and b, one live with a history entry", t,
		func() {
			p := newHistPending()
			k1, k2 := logKey{1}, logKey{2}
			complete := histClass{state: JobStateComplete}
			failed := histClass{state: JobStateBuried, exitcode: 1}

			keys := p.reset(slices.Values([]logKey{k2}), []iter.Seq[logKey]{slices.Values([]logKey{k1})})
			So(keys, ShouldResemble, []logKey{k1, k2})
			p.resolveAll(keys, []histFolded{
				{rgs: []string{"a", "b"}, histEntryFacts: histEntryFacts{class: complete}, has: true},
				{rgs: []string{"b"}, histEntryFacts: histEntryFacts{class: failed}, has: true}})

			held := func() ([]string, int) {
				p.mu.RLock()
				defer p.mu.RUnlock()

				return slices.Sorted(maps.Keys(p.setIdx)), len(p.classIdx)
			}

			sets, classes := held()
			So(sets, ShouldResemble, []string{"1:a1:b", "b"})
			So(classes, ShouldEqual, 2)
			So(slices.Sorted(maps.Keys(p.byRG)), ShouldResemble, []string{"a", "b"})
			So(p.adj, ShouldResemble, map[string]map[histClass]int64{"b": {failed: 1}})

			Convey("they hold no rep group set or class once a commit leaves no key with it, nor once its keys "+
				"stop being pending", func() {
				rgs := []string{"a", "b", "c"}
				p.beginCommit(rgs)
				p.endCommit([]histKeyFolded{{key: k1, histFolded: histFolded{rgs: []string{"c"},
					histEntryFacts: histEntryFacts{class: failed}, has: true}}}, rgs)
				So(p.committing, ShouldBeEmpty)

				sets, classes = held()
				So(sets, ShouldResemble, []string{"b", "c"})
				So(classes, ShouldEqual, 1)
				So(slices.Sorted(maps.Keys(p.byRG)), ShouldResemble, []string{"c"})

				p.note(k2, histPendingWhy{})

				sets, _ = held()
				So(sets, ShouldResemble, []string{"c"})
				So(p.adj, ShouldBeEmpty)

				p.note(k1, histPendingWhy{})

				sets, classes = held()
				So(sets, ShouldBeEmpty)
				So(classes, ShouldEqual, 0)
				So(p.byRG, ShouldBeEmpty)
				So(p.keys, ShouldBeEmpty)
				So(p.done, ShouldBeEmpty)
			})
		})
}

// histLiveCost is what the cost test measures of a store's histGrowRepGroup:
// its status count and limit 1 query, the bytes each allocates, and how many
// times all histLiveCostRepeats of each, from the first, search a segment for
// a key (see histIndex.keySearches).
type histLiveCost struct {
	count, counted               int
	countBytes, queryBytes       uint64
	countSearches, querySearches int64
}

// histLiveCostMeasure returns what the cost test measures of s.
func histLiveCostMeasure(s *logStore) histLiveCost {
	var c histLiveCost

	count := func() { c.count = histLiveCount(s) }
	query := func() { c.counted = histLimitQuery(s, 1, false).counted[""] }
	repeat := func(fn func()) func() {
		return func() {
			for range histLiveCostRepeats {
				fn()
			}
		}
	}

	c.countSearches, c.querySearches = keySearchesBy(s, repeat(count)), keySearchesBy(s, repeat(query))
	c.countBytes, c.queryBytes = bytesAllocatedBy(count), bytesAllocatedBy(query)

	return c
}

func TestHistoryCountsIndependentOfLiveKeysAndSegments(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey(fmt.Sprintf("Given rep group %s with %d completions in each of %d sealed segments, then of %d with "+
		"%d live keys with a history entry in it, or in another rep group", histGrowRepGroup, histLiveCostPerSeg,
		histLiveCostSegsSmall, histLiveCostSegsLarge, histLiveCostLive), t, func() {
		small := histLiveCostMeasure(histLiveCostStore(ctx, t, histLiveCostSegsSmall, 0, histGrowRepGroup))
		segs := histLiveCostMeasure(histLiveCostStore(ctx, t, histLiveCostSegsLarge, 0, histGrowRepGroup))
		same := histLiveCostMeasure(histLiveCostStore(ctx, t, histLiveCostSegsLarge, histLiveCostLive,
			histGrowRepGroup))
		other := histLiveCostMeasure(histLiveCostStore(ctx, t, histLiveCostSegsLarge, histLiveCostLive,
			histGrowOtherRepGroup))

		for _, c := range []struct {
			name string
			cost histLiveCost
		}{{"small", small}, {"15 times the segments", segs}, {"live keys in the rep group", same},
			{"live keys in another", other}} {
			t.Logf("%-27s count=%d (%dB, %d key searches) limit 1 query counted=%d (%dB, %d key searches)", c.name,
				c.cost.count, c.cost.countBytes, c.cost.countSearches, c.cost.counted, c.cost.queryBytes,
				c.cost.querySearches)
		}

		Convey("its status count and limit 1 query count every completion but those live", func() {
			So(small.count, ShouldEqual, histLiveCostSegsSmall*histLiveCostPerSeg)
			So(small.counted, ShouldEqual, small.count)
			So(same.count, ShouldEqual, histLiveCostSegsLarge*histLiveCostPerSeg)
			So(same.counted, ShouldEqual, same.count)
			So(segs.count, ShouldEqual, same.count)
			So(segs.counted, ShouldEqual, same.count)
			So(other.count, ShouldEqual, same.count)
			So(other.counted, ShouldEqual, same.count)
		})

		Convey("a count allocates under twice as much with the live keys in either rep group, in 15 times the "+
			"segments", func() {
			So(segs.countBytes, ShouldBeLessThan, 2*small.countBytes)
			So(same.countBytes, ShouldBeLessThan, 2*small.countBytes)
			So(other.countBytes, ShouldBeLessThan, 2*small.countBytes)
		})

		Convey("a limit 1 query allocates under twice as much with the live keys in either rep group as in as "+
			"many segments without them (its selection notes each segment holding the rep group)", func() {
			So(same.queryBytes, ShouldBeLessThan, 2*segs.queryBytes)
			So(other.queryBytes, ShouldBeLessThan, 2*segs.queryBytes)
		})

		Convey(fmt.Sprintf("%d counts and limit 1 queries, from the first after the folder's round, search the "+
			"segments for no key, with the live keys in either rep group, in 15 times the segments",
			histLiveCostRepeats), func() {
			for _, cost := range []histLiveCost{small, segs, same, other} {
				So(cost.countSearches, ShouldEqual, 0)
				So(cost.querySearches, ShouldEqual, 0)
			}
		})
	})
}

// histLiveCostStore returns a reopened log store holding segments sealed
// segments, each of histLiveCostPerSeg completions of histGrowRepGroup, and, in
// the last, live completions of liveRepGroup run again, so live keys with a
// history entry, whose count the store's folder has had a round to note.
func histLiveCostStore(ctx context.Context, t *testing.T, segments, live int, liveRepGroup string) *logStore {
	t.Helper()

	s := histLiveCostStoreIn(ctx, t.TempDir(), segments, live, liveRepGroup)

	Reset(func() { So(s.close(ctx), ShouldBeNil) })

	return s
}

// histLiveCostStoreIn is histLiveCostStore in dir, which the caller closes.
func histLiveCostStoreIn(ctx context.Context, dir string, segments, live int, liveRepGroup string) *logStore {
	s := openLogStoreIn(ctx, dir)
	start := time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC)

	for n := range segments {
		jobs := histLiveCostJobs(fmt.Sprintf("echo live cost %d", n), histGrowRepGroup, histLiveCostPerSeg,
			start.Add(time.Duration(n*histLiveCostPerSeg)*time.Second))

		if n == segments-1 && live > 0 {
			rerun := histLiveCostJobs("echo live cost rerun", liveRepGroup, live, start.Add(time.Hour))
			for _, job := range rerun {
				job.RerunAfterRun = true
			}

			jobs = append(jobs, rerun...)
		}

		_, err := s.storeNewJobsGuarded(ctx, jobs, false, nil)
		So(err, ShouldBeNil)
		So(archiveJobsInStore(s, histLiveCostCompleted(jobs)), ShouldBeNil)
		So(s.foldNow(), ShouldBeNil)
		So(s.sealNow(), ShouldBeNil)
	}

	So(s.close(ctx), ShouldBeNil)

	s = openLogStoreIn(ctx, dir)
	So(s.foldNow(), ShouldBeNil)

	return s
}

// histLiveCostJobs returns n jobs of rep group rg, of commands prefix and an
// index, started a second apart from start.
func histLiveCostJobs(prefix, rg string, n int, start time.Time) []*Job {
	jobs := make([]*Job, n)

	for i := range jobs {
		jobs[i] = testDBJob(fmt.Sprintf("%s %d", prefix, i), rg)
		jobs[i].StartTime = start.Add(time.Duration(i) * time.Second)
	}

	return jobs
}

// histLiveCostCompleted marks jobs complete, each ending a minute after it
// started, and returns them.
func histLiveCostCompleted(jobs []*Job) []*Job {
	for _, job := range jobs {
		job.State, job.Exited = JobStateComplete, true
		job.EndTime = job.StartTime.Add(time.Minute)
	}

	return jobs
}

func TestHistoryCountsSearchForUnnotedLiveKeysOnce(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	segments := histCountResolveMin/histLiveCostPerSeg + 1

	Convey(fmt.Sprintf("Given rep group %s with %d completions in each of %d sealed segments, %d of them added "+
		"again, so live keys with a history entry the folder has yet to note", histGrowRepGroup, histLiveCostPerSeg,
		segments, histCountResolveMin), t, func() {
		pauseLogFolder()

		dir := t.TempDir()
		s := histLiveCostStoreIn(ctx, dir, segments, 0, histGrowRepGroup)

		Reset(func() { So(s.close(ctx), ShouldBeNil) })

		again := make([]*Job, 0, histCountResolveMin)
		for i := range histCountResolveMin {
			again = append(again, testDBJob(fmt.Sprintf("echo live cost %d %d", i/histLiveCostPerSeg,
				i%histLiveCostPerSeg), histGrowRepGroup))
		}

		_, err := s.storeNewJobsGuarded(ctx, again, false, nil)
		So(err, ShouldBeNil)

		want := segments*histLiveCostPerSeg - histCountResolveMin

		// oneSearch returns how much one search of the segments for the live
		// keys the folder has yet to note, resolving them, costs.
		oneSearch := func() int64 {
			keys := s.state.pending.unresolvedKeys()
			So(keys, ShouldHaveLength, histCountResolveMin)

			return keySearchesBy(s, func() {
				_, err := s.segs().foldedOf(keys)
				So(err, ShouldBeNil)
			})
		}

		// soSearchedNoMore checks that counts and limit 1 queries search the
		// segments for no key, all counting the rest.
		soSearchedNoMore := func() {
			So(keySearchesBy(s, func() { So(histLiveCount(s), ShouldEqual, want) }), ShouldEqual, 0)
			So(keySearchesBy(s, func() { So(histLimitQuery(s, 1, false).counted[""], ShouldEqual, want) }),
				ShouldEqual, 0)
		}

		Convey("the first count searches the segments for each of them once, and later counts and limit 1 "+
			"queries for none, all counting the rest", func() {
			once := oneSearch()
			So(once, ShouldBeGreaterThanOrEqualTo, histCountResolveMin)

			So(keySearchesBy(s, func() { So(histLiveCount(s), ShouldEqual, want) }), ShouldEqual, once)
			soSearchedNoMore()
		})

		Convey(fmt.Sprintf("%d counts made at once search the segments for each of them once between them, all "+
			"counting the rest", histLiveCostCounters), func() {
			once := oneSearch()

			counts := make([]int, histLiveCostCounters)
			errs := make([]error, histLiveCostCounters)

			searches := keySearchesBy(s, func() {
				var wg sync.WaitGroup

				for i := range histLiveCostCounters {
					wg.Go(func() {
						var status *RepGroupStatus

						status, errs[i] = s.retrieveCompleteJobStatusByRepGroup(histGrowRepGroup, false)
						if errs[i] == nil {
							counts[i] = status.Counts[JobStateComplete]
						}
					})
				}

				wg.Wait()
			})

			So(searches, ShouldEqual, once)

			for i := range histLiveCostCounters {
				So(errs[i], ShouldBeNil)
				So(counts[i], ShouldEqual, want)
			}
		})

		Convey("once the store is reopened, which resolves them, counts and limit 1 queries search the segments "+
			"for none, from the first, all counting the rest", func() {
			So(s.foldNow(), ShouldBeNil)
			So(s.close(ctx), ShouldBeNil)

			s = openLogStoreIn(ctx, dir)

			So(s.state.pending.unresolvedCount(), ShouldEqual, 0)
			soSearchedNoMore()
		})
	})
}

func TestHistoryCountsSearchOpenSegmentForUnnotedLiveKeys(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey(fmt.Sprintf("Given rep group %s with %d completions history has folded into its open segment alone, %d "+
		"of them added again", histGrowRepGroup, histCountResolveMin+histLiveCostPerSeg, histCountResolveMin), t,
		func() {
			pauseLogFolder()

			s := openLogStoreIn(ctx, t.TempDir())

			Reset(func() { So(s.close(ctx), ShouldBeNil) })

			jobs := histLiveCostJobs("echo open cost", histGrowRepGroup, histCountResolveMin+histLiveCostPerSeg,
				time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC))

			_, err := s.storeNewJobsGuarded(ctx, jobs, false, nil)
			So(err, ShouldBeNil)
			So(archiveJobsInStore(s, histLiveCostCompleted(jobs)), ShouldBeNil)
			So(s.foldNow(), ShouldBeNil)
			So(s.segs().segs, ShouldBeEmpty)
			So(s.segs().open, ShouldNotBeNil)

			again := make([]*Job, 0, histCountResolveMin)
			for _, job := range jobs[:histCountResolveMin] {
				again = append(again, testDBJob(job.Cmd, histGrowRepGroup))
			}

			_, err = s.storeNewJobsGuarded(ctx, again, false, nil)
			So(err, ShouldBeNil)

			Convey("the first count searches the open segment for each of them once, for its entry and its rep "+
				"groups, examining its one rglookup there, and the next for none, both counting the rest", func() {
				So(keySearchesBy(s, func() { So(histLiveCount(s), ShouldEqual, histLiveCostPerSeg) }),
					ShouldEqual, 3*histCountResolveMin)
				So(keySearchesBy(s, func() { So(histLiveCount(s), ShouldEqual, histLiveCostPerSeg) }),
					ShouldEqual, 0)
			})
		})
}

// keySearchesBy returns how many times s's segments are searched for a key,
// and how many of their entries are walked, while fn runs (see
// histIndex.keySearches).
func keySearchesBy(s *logStore, fn func()) int64 {
	x := s.segs()
	before := x.keySearches.Load() + x.keyWalks.Load()

	fn()

	return x.keySearches.Load() + x.keyWalks.Load() - before
}

// histLiveCount returns the status count of s's histGrowRepGroup.
func histLiveCount(s *logStore) int {
	status, err := s.retrieveCompleteJobStatusByRepGroup(histGrowRepGroup, false)
	So(err, ShouldBeNil)

	return status.Counts[JobStateComplete]
}
