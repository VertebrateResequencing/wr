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
// 2.6s a count, and a count racing the folder's commits never finished.

import (
	"context"
	"fmt"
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

	// histLiveCostSlower is how many times as long as the smaller store's the
	// cost test lets a warm count of the larger take, and histLiveCostRepeats
	// how many it takes the quickest of. One that corrected for each live key
	// took thousands of times as long.
	histLiveCostSlower  = 5
	histLiveCostRepeats = 20
)

// histLiveCost is what the cost test measures of a store's histGrowRepGroup:
// its status count and limit 1 query, the bytes each allocates and the
// quickest of each warm.
type histLiveCost struct {
	count, counted         int
	countBytes, queryBytes uint64
	countWarm, queryWarm   time.Duration
}

// histLiveCostMeasure returns what the cost test measures of s.
func histLiveCostMeasure(s *logStore) histLiveCost {
	var c histLiveCost

	count := func() {
		status, err := s.retrieveCompleteJobStatusByRepGroup(histGrowRepGroup, false)
		So(err, ShouldBeNil)

		c.count = status.Counts[JobStateComplete]
	}

	query := func() { c.counted = histLimitQuery(s, 1, false).counted[""] }

	count()
	query()

	c.countBytes, c.queryBytes = bytesAllocatedBy(count), bytesAllocatedBy(query)
	c.countWarm, c.queryWarm = quickestOf(count), quickestOf(query)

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
			t.Logf("%-27s count=%d (%dB, warm %v) limit 1 query counted=%d (%dB, warm %v)", c.name, c.cost.count,
				c.cost.countBytes, c.cost.countWarm, c.cost.counted, c.cost.queryBytes, c.cost.queryWarm)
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

		Convey(fmt.Sprintf("a warm count and limit 1 query take under %d times as long with the live keys in "+
			"either rep group, in 15 times the segments", histLiveCostSlower), func() {
			So(segs.countWarm, ShouldBeLessThan, histLiveCostSlower*small.countWarm)
			So(segs.queryWarm, ShouldBeLessThan, histLiveCostSlower*small.queryWarm)
			So(same.countWarm, ShouldBeLessThan, histLiveCostSlower*small.countWarm)
			So(other.countWarm, ShouldBeLessThan, histLiveCostSlower*small.countWarm)
			So(same.queryWarm, ShouldBeLessThan, histLiveCostSlower*small.queryWarm)
			So(other.queryWarm, ShouldBeLessThan, histLiveCostSlower*small.queryWarm)
		})
	})
}

// histLiveCostStore returns a reopened log store holding segments sealed
// segments, each of histLiveCostPerSeg completions of histGrowRepGroup, and, in
// the last, live completions of liveRepGroup run again, so live keys with a
// history entry, whose count the store's folder has had a round to note.
func histLiveCostStore(ctx context.Context, t *testing.T, segments, live int, liveRepGroup string) *logStore {
	t.Helper()

	dir := t.TempDir()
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

	Reset(func() { So(s.close(ctx), ShouldBeNil) })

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

// quickestOf returns the quickest of histLiveCostRepeats calls of fn.
func quickestOf(fn func()) time.Duration {
	var quickest time.Duration

	for range histLiveCostRepeats {
		began := time.Now()

		fn()

		if d := time.Since(began); quickest == 0 || d < quickest {
			quickest = d
		}
	}

	return quickest
}
