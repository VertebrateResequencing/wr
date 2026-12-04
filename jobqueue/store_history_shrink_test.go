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

// Tests that a history query costs what the in-memory state now holds, not
// what it once held: Go maps never shrink, and each query copies the state's
// overlay, unlooked keys and its rep group's rglookups.

import (
	"context"
	"fmt"
	"testing"

	. "github.com/smartystreets/goconvey/convey"
)

// histShrinkJobs is how many jobs the shrink tests grow the in-memory state
// by before a fold empties it again.
const histShrinkJobs = 20000

func TestHistoryQueryAllocationAfterFoldShrinks(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("A history query allocates less than twice what it does after a restart", t, func() {
		Convey("once the overlay has grown and folded empty", func() {
			s := histGrowStore(ctx, t, histShrinkJobs, true)

			grown := histLimitQueryBytes(s)

			So(grown, ShouldBeLessThan, 2*histLimitQueryBytes(reopenLogStore(ctx, s)))
		})

		Convey("once a modify of many keys has folded", func() {
			pauseLogFolder()

			s := openLogStoreIn(ctx, t.TempDir())
			jobs := histShrinkJobsOf(ctx, s, "shrink modified")

			So(s.foldNow(), ShouldBeNil)

			modified := make([]*Job, len(jobs))
			keys := make([]string, len(jobs))

			for i, job := range jobs {
				keys[i] = job.Key()
				modified[i] = modifiedCopy(job, job.Cmd)
				modified[i].RepGroup = histGrowOtherRepGroup
			}

			So(s.modifyLiveJobs(ctx, keys, modified), ShouldBeNil)
			So(s.foldNow(), ShouldBeNil)
			So(s.sealNow(), ShouldBeNil)

			s.mu.RLock()
			unlooked := len(s.state.unlooked)
			s.mu.RUnlock()
			So(unlooked, ShouldEqual, 0)

			grown := histLimitQueryBytes(s)

			So(grown, ShouldBeLessThan, 2*histLimitQueryBytes(reopenLogStore(ctx, s)))
		})

		Convey("once a fold has dropped most of its rep group's rglookups", func() {
			pauseLogFolder()

			s := openLogStoreIn(ctx, t.TempDir())
			histShrinkJobsOf(ctx, s, "shrink looked up")

			late := testDBJob("echo shrink late", histGrowRepGroup)
			added := false

			onFoldBatch(func() {
				if !added {
					added = true

					_, err := s.storeNewJobsGuarded(ctx, []*Job{late}, false, nil)
					So(err, ShouldBeNil)
				}
			})

			So(s.foldNow(), ShouldBeNil)
			So(added, ShouldBeTrue)
			So(s.sealNow(), ShouldBeNil)

			s.mu.RLock()
			lookups := len(s.state.repGroupKeys[histGrowRepGroup])
			s.mu.RUnlock()
			So(lookups, ShouldEqual, 1)

			grown := histLimitQueryBytes(s)

			So(grown, ShouldBeLessThan, 2*histLimitQueryBytes(reopenLogStore(ctx, s)))
		})
	})
}

// histShrinkJobsOf adds histShrinkJobs jobs under histGrowRepGroup to s, closed
// when the Convey block ends, returning them.
func histShrinkJobsOf(ctx context.Context, s *logStore, cmd string) []*Job {
	Reset(func() { So(s.close(ctx), ShouldBeNil) })

	jobs := make([]*Job, histShrinkJobs)

	for i := range jobs {
		jobs[i] = testDBJob(fmt.Sprintf("echo %s %d", cmd, i), histGrowRepGroup)
	}

	_, err := s.storeNewJobsGuarded(ctx, jobs, false, nil)
	So(err, ShouldBeNil)

	return jobs
}
