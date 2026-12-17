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

// This file checks that a count of a rep group's archived jobs during which
// history's commits come finishes once, with the count of one state of the
// store: the 2g.3 fix's review (2026-12-11) found one that took itself again
// until no commit came during it, which, with a commit a second, never
// finished, and its fifth (2026-12-14) one taken again for each commit of its
// rep group, whose last try held the folder off. It also checks counts made
// while a fold is part done, at states its second review (2026-12-13) found
// no test reached.

import (
	"context"
	"errors"
	"fmt"
	"sync"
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

	// histRaceCommits is how many commits of histRaceRepGroup histRaceHook
	// makes during a count.
	histRaceCommits = 3
)

// errFoldMadeNoBatch is histCountsDisagreeDuringFold's error for a fold that
// made no batch of changes to hold.
var errFoldMadeNoBatch = errors.New("the fold made no batch of changes")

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

		wantBefore, err := walkCompleteCount(s, histRaceRepGroup)
		So(err, ShouldBeNil)

		query := histCountsQueries()[1]

		pageBefore, err := walkRetrieveOldest(s, histRaceRepGroup, query)
		So(err, ShouldBeNil)

		Convey("a status count during which commits of its own rep group come, after it has read its keys, is "+
			"taken once, holding no commit off, and counts as the walk did before them", func() {
			status, err := s.retrieveCompleteJobStatusByRepGroup(histRaceRepGroup, false)
			So(err, ShouldBeNil)

			logHistCountHook.Store(nil)

			So(tries, ShouldEqual, 1)
			So(commits, ShouldEqual, histRaceCommits)
			So(status.Counts[JobStateComplete], ShouldEqual, wantBefore)

			wantAfter, err := walkCompleteCount(s, histRaceRepGroup)
			So(err, ShouldBeNil)
			So(wantAfter, ShouldEqual, wantBefore+histRaceCommits)
		})

		Convey("a limit 1 query during which commits of its own rep group come is taken once, and counts as the "+
			"walk did before them", func() {
			got, err := s.retrieveOldestCompleteJobsByRepGroup(histRaceRepGroup, query)
			So(err, ShouldBeNil)

			logHistCountHook.Store(nil)

			So(tries, ShouldEqual, 1)
			So(commits, ShouldEqual, histRaceCommits)
			So(got.counted, ShouldResemble, pageBefore.counted)
			So(jobKeys(got.jobs), ShouldResemble, jobKeys(pageBefore.jobs))
		})
	})
}

// histRaceStore returns a log store, its folder paused, whose rep group
// histRaceRepGroup has completions in histRaceSegments sealed segments,
// histRaceLive live keys with a history entry, some resolved (see
// histPending) and some not, and completions history has yet to fold.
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

// histRaceHook returns a hook for logHistCountHook that, on the first try of
// a count, has histRaceCommits commits to history come during it, each by
// archiving a job of histRaceRepGroup and folding it, if the count holds no
// gate commits wait on (see histPending); on later tries it does nothing, so
// that one that would take itself again forever stops. It counts the tries
// and commits.
func histRaceHook(ctx context.Context, s *logStore, tries, commits *int) func() {
	start := time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)

	return func() {
		*tries++

		gate := &s.state.pending.gate
		if *tries > 1 || !gate.TryLock() {
			return
		}

		gate.Unlock()

		for i := range histRaceCommits {
			So(histRaceArchive(ctx, s, fmt.Sprintf("echo race during %d", i), 1, false, start), ShouldBeNil)
			So(s.foldNow(), ShouldBeNil)

			*commits++
		}
	}
}

func TestHistoryCountOvertakenByAModify(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey(fmt.Sprintf("Given a completion of rep group %s, added again, then moved by a modify to a new key of "+
		"another rep group, which history has yet to fold", histRaceRepGroup), t, func() {
		pauseLogFolder()

		s := openLogStoreIn(ctx, t.TempDir())

		Reset(func() { So(s.close(ctx), ShouldBeNil) })

		start := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)

		So(histRaceArchive(ctx, s, "echo modified", 3, false, start), ShouldBeNil)
		So(s.foldNow(), ShouldBeNil)
		So(s.sealNow(), ShouldBeNil)

		again := testDBJob("echo modified 0", histRaceRepGroup)
		_, err := s.storeNewJobsGuarded(ctx, []*Job{again}, false, nil)
		So(err, ShouldBeNil)
		So(s.foldNow(), ShouldBeNil)

		moved := testDBJob("echo modified elsewhere", "other")
		So(s.modifyLiveJobs(ctx, []string{again.Key()}, []*Job{moved}), ShouldBeNil)

		Convey("a status count during which the commit of the modify comes, which takes the completion "+
			"out of the rep group alone, counts as the walk does", func() {
			var tries, commits int

			hook := func() {
				tries++

				if tries > 1 {
					return
				}

				So(s.foldNow(), ShouldBeNil)

				commits++
			}

			logHistCountHook.Store(&hook)
			Reset(func() { logHistCountHook.Store(nil) })

			got, err := histStatusCount(s, histRaceRepGroup)
			So(err, ShouldBeNil)

			logHistCountHook.Store(nil)

			want, err := walkCompleteCount(s, histRaceRepGroup)
			So(err, ShouldBeNil)
			So(want, ShouldEqual, 2)
			So(got, ShouldEqual, want)

			So(commits, ShouldEqual, 1)
			So(tries, ShouldEqual, 1)
		})
	})
}

func TestHistoryCountAfterAModifyKeepingTheKey(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey(fmt.Sprintf("Given 2 completions of rep group %s, the oldest added again, then modified keeping its "+
		"key, which drops its rglookups and looks it up again in one commit, then deleted", histRaceRepGroup), t,
		func() {
			pauseLogFolder()

			s := openLogStoreIn(ctx, t.TempDir())

			Reset(func() { So(s.close(ctx), ShouldBeNil) })

			start := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)

			So(histRaceArchive(ctx, s, "echo keepkey", 2, false, start), ShouldBeNil)
			So(s.foldNow(), ShouldBeNil)

			again := testDBJob("echo keepkey 0", histRaceRepGroup)
			_, err := s.storeNewJobsGuarded(ctx, []*Job{again}, false, nil)
			So(err, ShouldBeNil)
			So(s.foldNow(), ShouldBeNil)

			same := testDBJob("echo keepkey 0", histRaceRepGroup)
			same.Priority = 7
			So(same.Key(), ShouldEqual, again.Key())
			So(s.modifyLiveJobs(ctx, []string{again.Key()}, []*Job{same}), ShouldBeNil)
			So(s.deleteLiveJobs(ctx, []string{again.Key()}), ShouldBeNil)

			Convey("the completion counts and is found under the rep group again, as the walk does, before and "+
				"after the modify folds and once sealed", func() {
				want, err := walkCompleteCount(s, histRaceRepGroup)
				So(err, ShouldBeNil)
				So(want, ShouldEqual, 2)

				So(histCountsDisagreeFor(s, "unfolded", []string{histRaceRepGroup}), ShouldBeEmpty)
				So(s.foldNow(), ShouldBeNil)
				So(histCountsDisagreeFor(s, "folded", []string{histRaceRepGroup}), ShouldBeEmpty)
				So(s.sealNow(), ShouldBeNil)
				So(histCountsDisagreeFor(s, "sealed", []string{histRaceRepGroup}), ShouldBeEmpty)
			})
		})
}

// histRaceArchive adds then archives n jobs of histRaceRepGroup, of commands
// prefix and an index, started from start, keeping them live to run again if
// rerun.
func histRaceArchive(ctx context.Context, s *logStore, prefix string, n int, rerun bool, start time.Time) error {
	return histRaceArchiveIn(ctx, s, histRaceRepGroup, prefix, n, rerun, start)
}

func TestHistoryCountWhileAFoldOvertakesAnArchive(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a job of rga whose completion history has yet to fold, archived again while not live, its "+
		"second archive held once written, before it applies", t, func() {
		hold := newAppendedHold()

		pauseLogFolder()

		s := openLogStoreIn(ctx, t.TempDir())

		Reset(func() { So(s.close(ctx), ShouldBeNil) })

		start := time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC)

		So(histRaceArchiveIn(ctx, s, "rga", "echo overtaken other", 1, false, start), ShouldBeNil)
		So(s.foldNow(), ShouldBeNil)

		job := testDBJob("echo overtaken", "rga")
		_, err := s.storeNewJobsGuarded(ctx, []*Job{job}, false, nil)
		So(err, ShouldBeNil)
		So(archiveJobsInStore(s, histLiveCostCompleted([]*Job{job})), ShouldBeNil)

		key := logKeyOf(job)
		So(s.liveKey(key), ShouldBeFalse)

		file, off := s.w.Durable()
		before := historyPos{file: file, off: uint64(off)} //nolint:gosec // an offset

		hold.arm()

		again := histLiveCostCompleted([]*Job{testDBJob(job.Cmd, "rga")})[0]
		again.Exitcode, again.StartTime = 1, start.Add(time.Hour)
		again.EndTime = again.StartTime.Add(time.Minute)

		archived := make(chan error, 1)

		go func() { archived <- archiveJobsInStore(s, []*Job{again}) }()

		hold.awaitEntered()
		So(pollUntilFor(logSyncHoldWait, func() bool {
			file, off = s.w.Durable()

			return historyPos{file: file, off: uint64(off)}.after(before) //nolint:gosec // an offset
		}), ShouldBeTrue)
		So(s.liveKey(key), ShouldBeFalse)

		Convey("counts made once a fold of both completions has committed, before it drops them from memory, "+
			"while the overlay still holds the first, answer as the walk does", func() {
			var overtaken bool

			diffs, err := histCountsDisagreeDuringFold(s, func() []string {
				errv := s.viewHistory("rga", func(r *historyRead) error {
					h, inOverlay := r.overlay[key]
					ref, found := r.segs.lookup(key)
					overtaken = inOverlay && found && ref.entry.seq > h.seq

					return nil
				})
				if errv != nil {
					return []string{errv.Error()}
				}

				return histCountsDisagree(s, "during the fold")
			})

			hold.Release()

			So(err, ShouldBeNil)
			So(<-archived, ShouldBeNil)
			So(overtaken, ShouldBeTrue)
			So(diffs, ShouldBeEmpty)
			So(histCountsDisagree(s, "after the fold"), ShouldBeEmpty)
		})
	})
}

func TestHistoryCountBetweenChunksOfAFold(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a job of rga completed and kept live to run again, whose add and completion history has yet "+
		"to fold, folded a record a chunk", t, func() {
		pauseLogFolder()

		s := openLogStoreIn(ctx, t.TempDir())

		Reset(func() { So(s.close(ctx), ShouldBeNil) })

		start := time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC)

		So(histRaceArchiveIn(ctx, s, "rga", "echo chunked other", 1, false, start), ShouldBeNil)
		So(s.foldNow(), ShouldBeNil)

		jobs := histLiveCostJobs("echo chunked", "rga", 1, start.Add(time.Hour))
		So(histRaceArchiveIn(ctx, s, "rga", "echo chunked", 1, true, start.Add(time.Hour)), ShouldBeNil)

		key := logKeyOf(jobs[0])
		So(s.liveKey(key), ShouldBeTrue)

		logFoldChunkRecords.Store(1)
		Reset(func() { logFoldChunkRecords.Store(0) })

		Convey("counts made once the chunk of its rglookup has committed, before that of its completion, answer "+
			"as the walk does", func() {
			var lookedUpOnly bool

			diffs, err := histCountsDisagreeDuringFold(s, func() []string {
				folded, resolved := s.state.pending.foldedOf([]logKey{key})

				lookedUpOnly = resolved[0] && !folded[0].has && len(folded[0].rgs) > 0

				return histCountsDisagree(s, "between the chunks")
			})

			So(err, ShouldBeNil)
			So(lookedUpOnly, ShouldBeTrue)
			So(diffs, ShouldBeEmpty)
			So(histCountsDisagree(s, "after the fold"), ShouldBeEmpty)
		})
	})
}

// histRaceArchiveIn is histRaceArchive of rep group rg.
func histRaceArchiveIn(ctx context.Context, s *logStore, rg, prefix string, n int, rerun bool,
	start time.Time,
) error {
	jobs := histLiveCostJobs(prefix, rg, n, start)

	if _, err := s.storeNewJobsGuarded(ctx, jobs, false, nil); err != nil {
		return err
	}

	for _, job := range jobs {
		job.RerunAfterRun = rerun
	}

	return archiveJobsInStore(s, histLiveCostCompleted(jobs))
}

// histCountsDisagreeDuringFold folds s, holding the fold once it has committed
// its first batch of changes, before it drops what it folded from memory, and
// returns what during returns meanwhile and the fold's error, having let the
// fold finish.
func histCountsDisagreeDuringFold(s *logStore, during func() []string) ([]string, error) {
	entered, release := make(chan struct{}), make(chan struct{})

	var once sync.Once

	hook := func() {
		once.Do(func() {
			close(entered)
			<-release
		})
	}

	logFoldBatchHook.Store(&hook)
	defer logFoldBatchHook.Store(nil)

	folded := make(chan error, 1)

	go func() { folded <- s.foldNow() }()

	select {
	case <-entered:
	case err := <-folded:
		return nil, errors.Join(errFoldMadeNoBatch, err)
	case <-time.After(logSyncHoldWait):
		close(release)

		return nil, fmt.Errorf("%w in %s", errFoldMadeNoBatch, logSyncHoldWait)
	}

	diffs := during()

	close(release)

	return diffs, <-folded
}
