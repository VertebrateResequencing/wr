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

// This file checks that a count of a rep group's archived jobs that history's
// commits keep overtaking still finishes, in a bounded number of tries, with
// the count of one state of the store: the 2g.3 fix's review (2026-12-11)
// found one that took itself again until no commit came during it, which,
// with a commit a second, never finished.

import (
	"context"
	"fmt"
	"testing"
	"time"

	. "github.com/smartystreets/goconvey/convey"
)

const (
	// histRaceRepGroup is the rep group the race test counts, and
	// histRaceSegments and histRaceLive how many sealed segments of
	// completions and live keys with a history entry it holds.
	histRaceRepGroup = "race"
	histRaceSegments = 3
	histRaceLive     = 20
)

func TestHistoryCountOvertakenByCommits(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey(fmt.Sprintf("Given rep group %s with completions in sealed segments, live keys with a history entry "+
		"and completions history has yet to fold", histRaceRepGroup), t, func() {
		s := histRaceStore(ctx, t)

		var tries, commits int

		hook := histRaceHook(ctx, s, &tries, &commits)
		logHistCountHook.Store(&hook)
		Reset(func() { logHistCountHook.Store(nil) })

		Convey(fmt.Sprintf("a status count each of whose tries a commit overtakes takes %d tries, the last "+
			"holding the folder off, and counts as the walk does once the commits stop", histCountTries+1),
			func() {
				status, err := s.retrieveCompleteJobStatusByRepGroup(histRaceRepGroup, false)
				So(err, ShouldBeNil)

				logHistCountHook.Store(nil)

				So(tries, ShouldEqual, histCountTries+1)
				So(commits, ShouldEqual, histCountTries)

				want, err := walkCompleteCount(s, histRaceRepGroup)
				So(err, ShouldBeNil)
				So(status.Counts[JobStateComplete], ShouldEqual, want)
			})

		Convey(fmt.Sprintf("a limit 1 query each of whose tries a commit overtakes takes %d tries, and answers as "+
			"the walk does once the commits stop", histCountTries+1), func() {
			query := histCountsQueries()[1]

			got, err := s.retrieveOldestCompleteJobsByRepGroup(histRaceRepGroup, query)
			So(err, ShouldBeNil)

			logHistCountHook.Store(nil)

			So(tries, ShouldEqual, histCountTries+1)
			So(commits, ShouldEqual, histCountTries)

			want, err := walkRetrieveOldest(s, histRaceRepGroup, query)
			So(err, ShouldBeNil)
			So(got.counted, ShouldResemble, want.counted)
			So(got.fetched, ShouldResemble, want.fetched)
			So(jobKeys(got.jobs), ShouldResemble, jobKeys(want.jobs))
		})
	})
}

// histRaceStore returns a log store, its folder paused, whose rep group
// histRaceRepGroup has completions in histRaceSegments sealed segments,
// histRaceLive live keys with a history entry, some resolved (see
// histLiveCounts) and some not, and completions history has yet to fold.
func histRaceStore(ctx context.Context, t *testing.T) *logStore {
	t.Helper()

	pauseLogFolder()

	s := openLogStoreIn(ctx, t.TempDir())

	Reset(func() { So(s.close(ctx), ShouldBeNil) })

	start := time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC)

	for n := range histRaceSegments {
		So(histRaceArchive(ctx, s, fmt.Sprintf("echo race %d", n), 10, false, start), ShouldBeNil)
		So(s.foldNow(), ShouldBeNil)
		So(s.sealNow(), ShouldBeNil)
	}

	So(histRaceArchive(ctx, s, "echo race rerun", histRaceLive/2, true, start), ShouldBeNil)
	So(s.foldNow(), ShouldBeNil)
	So(histRaceArchive(ctx, s, "echo race rerun late", histRaceLive/2, true, start), ShouldBeNil)
	So(histRaceArchive(ctx, s, "echo race unfolded", 5, false, start), ShouldBeNil)

	return s
}

// histRaceHook returns a hook for logHistCountHook that, on each try of a
// count, has a commit to history come during it, by archiving a job of
// histRaceRepGroup and folding it, unless foldMu is held, so it cannot; and
// that stops once the count has had histCountTries+2 tries, so that one that
// would take itself again forever stops. It counts the tries and commits.
func histRaceHook(ctx context.Context, s *logStore, tries, commits *int) func() {
	start := time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)

	return func() {
		*tries++

		if *tries > histCountTries+2 || !s.foldMu.TryLock() {
			return
		}

		s.foldMu.Unlock()

		So(histRaceArchive(ctx, s, fmt.Sprintf("echo race during %d", *tries), 1, false, start), ShouldBeNil)
		So(s.foldNow(), ShouldBeNil)

		*commits++
	}
}

// histRaceArchive adds then archives n jobs of histRaceRepGroup, of commands
// prefix and an index, started from start, keeping them live to run again if
// rerun.
func histRaceArchive(ctx context.Context, s *logStore, prefix string, n int, rerun bool, start time.Time) error {
	jobs := histLiveCostJobs(prefix, histRaceRepGroup, n, start)

	if _, err := s.storeNewJobsGuarded(ctx, jobs, false, nil); err != nil {
		return err
	}

	for _, job := range jobs {
		job.RerunAfterRun = rerun
	}

	return archiveJobsInStore(s, histLiveCostCompleted(jobs))
}
