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

// Tests that a history query answers as of its overlay copy when a re-run of
// a job completes, or a completed job is re-added, between the copy and the
// query's read of the key (logViewHistoryHook is between the two).

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	. "github.com/smartystreets/goconvey/convey"
)

// rerunTestCmd is the command of the job the tests re-run.
const rerunTestCmd = "echo rerun during query"

// rerunTestRepGroup is the rep group of the job the tests re-run.
const rerunTestRepGroup = "rerunrg"

// rerunFirstEnd and rerunSecondEnd are when the first run and the re-run of
// the job the tests re-run end, so a query's answer shows which it read.
var (
	rerunFirstEnd  = time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC) //nolint:gochecknoglobals // a test constant
	rerunSecondEnd = rerunFirstEnd.Add(time.Hour)                //nolint:gochecknoglobals // a test constant
	rerunThirdEnd  = rerunFirstEnd.Add(2 * time.Hour)            //nolint:gochecknoglobals // a test constant
	rerunCutoff    = rerunFirstEnd.Add(-time.Hour)               //nolint:gochecknoglobals // a test constant
)

// overtakenRead is when queryDuringOvertakingFold's query reads.
type overtakenRead int

const (
	// readAfterFold reads once the fold is done and the archive applied.
	readAfterFold overtakenRead = iota

	// readBeforeDrop reads once the archive has applied, before the fold
	// drops anything from the overlay.
	readBeforeDrop

	// readMidDrop reads once the fold has dropped the first completion from
	// the overlay and the archive has applied, before the fold is done.
	readMidDrop
)

// segmentsChange is how the store's segments change during eachReadDuring's
// reads.
type segmentsChange int

const (
	// openSegmentChanged is a commit to the read's open segment, the
	// segment index still the read's.
	openSegmentChanged segmentsChange = iota

	// segmentIndexChanged is a new segment index, such as a seal publishes.
	segmentIndexChanged
)

func TestHistoryQueryRerunDuringQuery(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a job that completed and was re-added, so is live again", t, func() {
		pauseLogFolder()

		s, _ := openTestLogStore(t, ctx)
		So(addRerunJob(ctx, s), ShouldBeNil)
		So(archiveRerunJob(s, rerunFirstEnd), ShouldBeNil)

		Convey("with its first completion sealed in a segment", func() {
			So(s.foldNow(), ShouldBeNil)
			So(s.sealNow(), ShouldBeNil)
			So(addRerunJob(ctx, s), ShouldBeNil)
			So(s.liveKey(rerunKey()), ShouldBeTrue)

			Convey("a query during which the re-run completes never answers with the first", func() {
				duringEachQuery(s, func() error { return archiveRerunJob(s, rerunSecondEnd) },
					[]time.Time{rerunSecondEnd}, false)
			})

			Convey("a query during which the re-run completes and folds never answers with the first", func() {
				duringEachQuery(s, func() error { return archiveAndFoldRerunJob(s) },
					[]time.Time{rerunSecondEnd}, false)
			})

			Convey("a query during which the job re-runs twice answers with neither earlier run", func() {
				duringEachQuery(s, func() error { return rerunTwice(ctx, s, false) },
					[]time.Time{rerunThirdEnd}, false)
			})

			Convey("a query during which the job re-runs twice, each run folding, answers with neither "+
				"earlier run", func() {
				duringEachQuery(s, func() error { return rerunTwice(ctx, s, true) },
					[]time.Time{rerunThirdEnd}, false)
			})

			Convey("a read during which the re-run completes and folds into a segment its index does not "+
				"hold never answers with the first", func() {
				So(s.segs().open, ShouldBeNil)

				duringEachRead(s, func() error { return archiveAndFoldRerunJob(s) })
			})

			Convey("and another completion folded into the open segment, a read during which the re-run "+
				"completes, that segment seals and the re-run folds into a new one never answers with "+
				"the first", func() {
				other := testDBJob("echo other during read", "otherrg")
				_, err := s.storeNewJobsGuarded(ctx, []*Job{other}, false, nil)
				So(err, ShouldBeNil)

				other.State, other.Exited, other.StartTime, other.EndTime = JobStateComplete, true,
					rerunCutoff.Add(-time.Hour), rerunCutoff.Add(-time.Hour)
				_, err = s.archiveCompletion(other.Key(), other)
				So(err, ShouldBeNil)
				So(s.foldNow(), ShouldBeNil)
				So(s.segs().open, ShouldNotBeNil)

				duringEachRead(s, func() error {
					if errc := archiveRerunJob(s, rerunSecondEnd); errc != nil {
						return errc
					}

					if errc := s.sealNow(); errc != nil {
						return errc
					}

					return s.foldNow()
				})
			})
		})

		Convey("with its first completion in the overlay, not folded", func() {
			So(addRerunJob(ctx, s), ShouldBeNil)
			So(s.liveKey(rerunKey()), ShouldBeTrue)

			Convey("a query during which the re-run completes never answers with the first", func() {
				duringEachQuery(s, func() error { return archiveRerunJob(s, rerunSecondEnd) },
					[]time.Time{rerunSecondEnd}, false)
			})

			Convey("a query during which the re-run completes and folds never answers with the first", func() {
				duringEachQuery(s, func() error { return archiveAndFoldRerunJob(s) },
					[]time.Time{rerunSecondEnd}, false)
			})

			Convey("a query during which the job re-runs twice answers with neither earlier run", func() {
				duringEachQuery(s, func() error { return rerunTwice(ctx, s, false) },
					[]time.Time{rerunThirdEnd}, false)
			})

			Convey("a query during which the job re-runs twice, each run folding, answers with neither "+
				"earlier run", func() {
				duringEachQuery(s, func() error { return rerunTwice(ctx, s, true) },
					[]time.Time{rerunThirdEnd}, false)
			})
		})
	})

	Convey("Given a job that completed and is not live", t, func() {
		pauseLogFolder()

		s, _ := openTestLogStore(t, ctx)
		So(addRerunJob(ctx, s), ShouldBeNil)
		So(archiveRerunJob(s, rerunFirstEnd), ShouldBeNil)

		readd := func() error { return addRerunJob(ctx, s) }

		Convey("with its completion sealed in a segment, a query during which it is re-added "+
			"answers with that completion or skips it", func() {
			So(s.foldNow(), ShouldBeNil)
			So(s.sealNow(), ShouldBeNil)

			duringEachQuery(s, readd, []time.Time{rerunFirstEnd}, false)
		})

		Convey("with its completion in the overlay, a query during which it is re-added "+
			"answers with that completion or skips it", func() {
			duringEachQuery(s, readd, []time.Time{rerunFirstEnd}, false)
		})

		Convey("with its completion in the overlay, an oldest page during whose selection it is re-added "+
			"counts only the jobs it answers with", func() {
			var readded atomic.Bool

			hook := func() {
				if readded.CompareAndSwap(false, true) {
					_, errs := s.storeNewJobsGuarded(ctx, []*Job{rerunJob()}, false, nil)
					So(errs, ShouldBeNil)
				}
			}

			logFrameReadHook.Store(&hook)
			Reset(func() { logFrameReadHook.Store(nil) })

			page, err := s.retrieveOldestCompleteJobsByRepGroup(rerunTestRepGroup, completeJobsQuery{
				group: func(*archivedJobFacets) (string, bool) { return "", true },
				limit: func(string) int { return 10 },
			})
			So(err, ShouldBeNil)
			So(readded.Load(), ShouldBeTrue)
			So(s.liveKey(rerunKey()), ShouldBeTrue)
			So(page.jobs, ShouldBeEmpty)
			So(page.counted[""], ShouldEqual, page.fetched[""])
		})

		Convey("with its completion in the overlay, a query during which it folds answers with it", func() {
			duringEachQuery(s, s.foldNow, []time.Time{rerunFirstEnd}, true)
		})

		Convey("with its completion in the overlay, a query during which it folds, that segment seals and "+
			"another completion folds into a new one answers with it", func() {
			duringEachQuery(s, func() error {
				return sealBetween(s, s.foldNow, func() error { return foldAnother(ctx, s) })
			}, []time.Time{rerunFirstEnd}, true)
		})

		// duringCheckpoint is duringEachQuery of a change that starts a
		// checkpoint, which ends once the query has read, as change says.
		duringCheckpoint := func(change func(checkpoint func()) error) {
			var checkpointed chan error

			duringEachQuery(s, func() error {
				return change(func() { checkpointed = checkpointUntilSwapped(s) })
			}, []time.Time{rerunFirstEnd}, true)

			if checkpointed != nil {
				select {
				case err := <-checkpointed:
					So(err, ShouldBeNil)
				case <-time.After(logSyncHoldWait):
					So("the checkpoint never returned", ShouldBeBlank)
				}
			}
		}

		Convey("with its completion in the overlay, a query during which it folds, then a checkpoint "+
			"swaps Refs, answers with it", func() {
			duringCheckpoint(func(checkpoint func()) error {
				err := s.foldNow()

				checkpoint()

				return err
			})
		})

		Convey("with its completion in the overlay, a query during which a checkpoint swaps Refs, then it "+
			"folds, answers with it", func() {
			duringCheckpoint(func(checkpoint func()) error {
				checkpoint()

				return s.foldNow()
			})
		})

		Convey("with its completion folded into the open segment", func() {
			other := testDBJob("echo other during query", "otherrg")
			_, err := s.storeNewJobsGuarded(ctx, []*Job{other}, false, nil)
			So(err, ShouldBeNil)
			So(s.foldNow(), ShouldBeNil)
			So(s.segs().open, ShouldNotBeNil)

			foldOther := func() error {
				other.State, other.Exited, other.StartTime, other.EndTime = JobStateComplete, true,
					rerunCutoff.Add(-time.Hour), rerunCutoff.Add(-time.Hour)

				if _, errc := s.archiveCompletion(other.Key(), other); errc != nil {
					return errc
				}

				return s.foldNow()
			}

			Convey("a query during which another completion folds answers with it", func() {
				duringEachQuery(s, foldOther, []time.Time{rerunFirstEnd}, true)
			})

			Convey("a query during which that segment seals and another completion folds answers with it", func() {
				duringEachQuery(s, func() error {
					if errc := s.sealNow(); errc != nil {
						return errc
					}

					return foldOther()
				}, []time.Time{rerunFirstEnd}, true)
			})
		})
	})

	Convey("Given a job that completed, in the overlay, and is not live", t, func() {
		pauseLogFolder()

		s, _ := openTestLogStore(t, ctx)
		So(addRerunJob(ctx, s), ShouldBeNil)
		So(archiveRerunJob(s, rerunFirstEnd), ShouldBeNil)

		Convey("a query during which a checkpoint swaps its overlay entry's Refs answers with it", func() {
			var checkpointed chan error

			duringEachQuery(s, func() error {
				before := overlayEntry(s, rerunKey())
				checkpointed = checkpointUntilSwapped(s)
				So(overlayEntry(s, rerunKey()), ShouldNotEqual, before)

				return nil
			}, []time.Time{rerunFirstEnd}, true)

			if checkpointed == nil {
				return
			}

			select {
			case err := <-checkpointed:
				So(err, ShouldBeNil)
			case <-time.After(logSyncHoldWait):
				So("the checkpoint never returned", ShouldBeBlank)
			}
		})
	})

	Convey("Given a job that completed, in the overlay, and was re-added, so is live again", t, func() {
		hold := newAppendedHold()

		pauseLogFolder()

		s, _ := openTestLogStore(t, ctx)
		So(addRerunJob(ctx, s), ShouldBeNil)
		So(archiveRerunJob(s, rerunFirstEnd), ShouldBeNil)
		So(addRerunJob(ctx, s), ShouldBeNil)

		// eachOvertakingFold checks each query, run during a fold of the
		// re-run's completion that overtakes its archive (see
		// queryDuringOvertakingFold), never answers with the first.
		eachOvertakingFold := func(at overtakenRead) {
			queries := rerunQueries(s)

			for _, name := range slices.Sorted(maps.Keys(queries)) {
				Convey(name, func() {
					ends, n := queryDuringOvertakingFold(s, hold, at, queries[name])
					So(n, ShouldBeLessThanOrEqualTo, 1)

					for _, end := range ends {
						So(end, ShouldEqual, rerunSecondEnd)
					}
				})
			}
		}

		Convey("a query that copies the overlay while a fold of the re-run's completion, overtaking its "+
			"archive, drops the first, and reads once the fold is done, never answers with the first", func() {
			eachOvertakingFold(readAfterFold)
		})

		Convey("a query that copies the overlay while a fold of the re-run's completion, overtaking its "+
			"archive, drops the first, and reads once the archive has applied but before the fold drops "+
			"anything, never answers with the first", func() {
			eachOvertakingFold(readBeforeDrop)
		})

		Convey("a query that copies the overlay while a fold of the re-run's completion, overtaking its "+
			"archive, drops the first, and reads once the fold has dropped it but before the fold is done, "+
			"never answers with the first", func() {
			eachOvertakingFold(readMidDrop)
		})
	})

	Convey("Given a job that completed and was sealed, another completion folded into the open segment, "+
		"and the job re-added, so live again", t, func() {
		pauseLogFolder()

		s, _ := openTestLogStore(t, ctx)
		So(addRerunJob(ctx, s), ShouldBeNil)
		So(archiveRerunJob(s, rerunFirstEnd), ShouldBeNil)
		So(s.foldNow(), ShouldBeNil)
		So(s.sealNow(), ShouldBeNil)

		other := testDBJob("echo other before re-run", "otherrg")
		_, err := s.storeNewJobsGuarded(ctx, []*Job{other}, false, nil)
		So(err, ShouldBeNil)

		other.State, other.Exited, other.StartTime, other.EndTime = JobStateComplete, true,
			rerunCutoff.Add(-2*time.Hour), rerunCutoff.Add(-2*time.Hour)
		_, err = s.archiveCompletion(other.Key(), other)
		So(err, ShouldBeNil)
		So(s.foldNow(), ShouldBeNil)
		So(s.segs().open, ShouldNotBeNil)
		So(addRerunJob(ctx, s), ShouldBeNil)

		// lookUpThenCheck looks the job up in a read's segments, makes change,
		// then checks the entry it looked up, returning whether the read kept
		// it.
		lookUpThenCheck := func(change func() error) bool {
			k := rerunKey()

			var kept bool

			err = s.viewHistory(rerunTestRepGroup, func(r *historyRead) error {
				ref, ok := r.segRef(k)
				So(ok, ShouldBeTrue)

				if errc := change(); errc != nil {
					return errc
				}

				kept = !r.segSkips(k, ref)

				return nil
			})
			So(err, ShouldBeNil)

			return kept
		}

		Convey("a read that looks the job up in its segments, then checks it once the re-run has "+
			"completed and folded into its open segment, skips the first", func() {
			So(lookUpThenCheck(func() error { return archiveAndFoldRerunJob(s) }), ShouldBeFalse)
		})

		Convey("a read that looks the job up in its segments, then checks it once the re-run has "+
			"completed and folded into its open segment and that segment has sealed, skips the first", func() {
			So(lookUpThenCheck(func() error {
				return sealBetween(s, func() error { return archiveAndFoldRerunJob(s) }, nil)
			}), ShouldBeFalse)
		})

		Convey("a read that looks the job up in its segments, then checks it once the re-run has "+
			"completed and folded into its open segment, that segment has sealed and another completion "+
			"has folded into a new one, skips the first", func() {
			So(lookUpThenCheck(func() error {
				return sealBetween(s, func() error { return archiveAndFoldRerunJob(s) },
					func() error { return foldAnother(ctx, s) })
			}), ShouldBeFalse)
		})
	})

	Convey("Given a job that completed and was sealed, not live", t, func() {
		pauseLogFolder()

		s, _ := openTestLogStore(t, ctx)
		So(addRerunJob(ctx, s), ShouldBeNil)
		So(archiveRerunJob(s, rerunFirstEnd), ShouldBeNil)
		So(s.foldNow(), ShouldBeNil)
		So(s.sealNow(), ShouldBeNil)

		Convey("an oldest page that selects it, then finds it re-added when it decodes the selection, "+
			"leaves it out", func() {
			page := &completeJobsPage{fetched: make(map[string]int), counted: make(map[string]int)}

			err := s.viewHistory(rerunTestRepGroup, func(r *historyRead) error {
				selected, err := r.selectOldest(completeJobsQuery{
					group: func(*archivedJobFacets) (string, bool) { return "", true },
					limit: func(string) int { return 10 },
				}, page.counted)
				if err != nil {
					return err
				}

				So(selected, ShouldHaveLength, 1)

				if err = addRerunJob(ctx, s); err != nil {
					return err
				}

				return r.decodeSelected(selected, page)
			})
			So(err, ShouldBeNil)
			So(page.jobs, ShouldBeEmpty)
			So(page.counted[""], ShouldEqual, page.fetched[""])
		})
	})

	Convey("Given a job that completed and was folded into the open segment, not live", t, func() {
		pauseLogFolder()

		s, _ := openTestLogStore(t, ctx)
		So(addRerunJob(ctx, s), ShouldBeNil)
		So(archiveRerunJob(s, rerunFirstEnd), ShouldBeNil)

		other := testDBJob("echo other during read", "otherrg")
		_, err := s.storeNewJobsGuarded(ctx, []*Job{other}, false, nil)
		So(err, ShouldBeNil)
		So(s.foldNow(), ShouldBeNil)
		So(s.segs().open, ShouldNotBeNil)

		Convey("a read of recent completions during which another completion folds into that segment "+
			"answers with it", func() {
			var recent []historyRecent

			err = s.viewHistory("", func(r *historyRead) error {
				other.State, other.Exited, other.StartTime, other.EndTime = JobStateComplete, true,
					rerunCutoff.Add(-time.Hour), rerunCutoff.Add(-time.Hour)

				if _, errc := s.archiveCompletion(other.Key(), other); errc != nil {
					return errc
				}

				if errf := s.foldNow(); errf != nil {
					return errf
				}

				So(s.segs(), ShouldEqual, r.segs)
				So(r.segs.open.commits.Load(), ShouldNotEqual, r.openCommits)

				var errr error

				recent, errr = r.segRecent(rerunCutoff)

				return errr
			})
			So(err, ShouldBeNil)
			So(recent, ShouldHaveLength, 1)
			So(recent[0].job.EndTime.UTC(), ShouldEqual, rerunFirstEnd)
		})
	})

	Convey("Given a job that completed and was folded into the open segment, not live, a read whose "+
		"segment index is taken before", t, func() {
		pauseLogFolder()

		s, _ := openTestLogStore(t, ctx)
		So(addRerunJob(ctx, s), ShouldBeNil)
		So(archiveRerunJob(s, rerunFirstEnd), ShouldBeNil)
		So(s.foldNow(), ShouldBeNil)
		So(s.segs().open, ShouldNotBeNil)

		Convey("another completion folds into that segment answers with it", func() {
			eachReadDuring(s, func() error { return foldAnother(ctx, s) }, openSegmentChanged,
				[]time.Time{rerunFirstEnd}, true)
		})

		Convey("that segment seals and another completion folds into a new one answers with it", func() {
			eachReadDuring(s, func() error { return sealBetween(s, nil, func() error { return foldAnother(ctx, s) }) },
				segmentIndexChanged, []time.Time{rerunFirstEnd}, true)
		})
	})

	Convey("Given a job that completed and was sealed, another completion folded into the open segment, "+
		"and the job re-added, a read whose segment index is taken before the re-run", t, func() {
		pauseLogFolder()

		s, _ := openTestLogStore(t, ctx)
		So(addRerunJob(ctx, s), ShouldBeNil)
		So(archiveRerunJob(s, rerunFirstEnd), ShouldBeNil)
		So(s.foldNow(), ShouldBeNil)
		So(s.sealNow(), ShouldBeNil)
		So(foldAnother(ctx, s), ShouldBeNil)
		So(s.segs().open, ShouldNotBeNil)
		So(addRerunJob(ctx, s), ShouldBeNil)

		Convey("completes and folds into the open segment never answers with the first", func() {
			eachReadDuring(s, func() error { return archiveAndFoldRerunJob(s) }, openSegmentChanged,
				[]time.Time{rerunSecondEnd}, false)
		})

		Convey("completes, folds and that segment seals never answers with the first", func() {
			eachReadDuring(s, func() error { return sealBetween(s, func() error { return archiveAndFoldRerunJob(s) }, nil) },
				segmentIndexChanged, []time.Time{rerunSecondEnd}, false)
		})

		Convey("completes, folds, that segment seals and another completion folds into a new one never "+
			"answers with the first", func() {
			eachReadDuring(s, func() error {
				return sealBetween(s, func() error { return archiveAndFoldRerunJob(s) },
					func() error { return foldAnother(ctx, s) })
			}, segmentIndexChanged, []time.Time{rerunSecondEnd}, false)
		})
	})
}

// addRerunJob adds the job the tests re-run to s, live.
func addRerunJob(ctx context.Context, s *logStore) error {
	_, err := s.storeNewJobsGuarded(ctx, []*Job{rerunJob()}, false, nil)
	So(s.liveKey(rerunKey()), ShouldBeTrue)

	return err
}

// rerunJob returns a new copy of the job the tests re-run.
func rerunJob() *Job {
	return testDBJob(rerunTestCmd, rerunTestRepGroup)
}

// rerunKey returns the key of the job the tests re-run.
func rerunKey() logKey {
	k, err := parseLogKey(rerunJob().Key())
	So(err, ShouldBeNil)

	return k
}

// archiveRerunJob archives the job the tests re-run in s, as a run that
// started a minute before end and ended at end.
func archiveRerunJob(s *logStore, end time.Time) error {
	job := rerunJob()
	job.State, job.Exited, job.StartTime, job.EndTime = JobStateComplete, true, end.Add(-time.Minute), end

	_, err := s.archiveCompletion(job.Key(), job)
	So(s.liveKey(rerunKey()), ShouldBeFalse)

	return err
}

// duringEachQuery checks, in a Convey of its own for each history query of
// rerunTestRepGroup that skips live keys, that the query, during which change
// is called once it has copied the overlay, answers for the job the tests
// re-run with a completion that ended at one of allowed, or, unless exactly,
// skips it.
func duringEachQuery(s *logStore, change func() error, allowed []time.Time, exactly bool) {
	queries := rerunQueries(s)

	for _, name := range slices.Sorted(maps.Keys(queries)) {
		Convey(name, func() {
			var (
				once      sync.Once
				changeErr error
			)

			hook := func() { once.Do(func() { changeErr = change() }) }

			logViewHistoryHook.Store(&hook)
			Reset(func() { logViewHistoryHook.Store(nil) })

			ends, n, err := queries[name]()
			So(err, ShouldBeNil)
			So(changeErr, ShouldBeNil)
			So(n, ShouldBeLessThanOrEqualTo, 1)

			if exactly {
				So(n, ShouldEqual, 1)
			}

			for _, end := range ends {
				So(end, ShouldBeIn, allowed)
			}
		})
	}
}

// rerunQueries returns, by name, each history query of rerunTestRepGroup that
// skips live keys, each returning the EndTime of each completion of the job
// the tests re-run it answered with that its answer shows, and how many
// completions it answered with.
func rerunQueries(s *logStore) map[string]func() ([]time.Time, int, error) {
	return map[string]func() ([]time.Time, int, error){
		"by rep group": func() ([]time.Time, int, error) {
			jobs, err := s.retrieveCompleteJobsByRepGroup(rerunTestRepGroup)

			return jobEnds(jobs), len(jobs), err
		},
		"oldest page": func() ([]time.Time, int, error) {
			// grouping by EndTime shows which completion each count counted
			page, err := s.retrieveOldestCompleteJobsByRepGroup(rerunTestRepGroup, completeJobsQuery{
				group: func(f *archivedJobFacets) (string, bool) { return f.EndTime.UTC().Format(time.RFC3339), true },
				limit: func(string) int { return 10 },
			})
			if err != nil {
				return nil, 0, err
			}

			ends, n := jobEnds(page.jobs), 0

			for group, count := range page.counted {
				end, errp := time.Parse(time.RFC3339, group)
				if errp != nil {
					return nil, 0, errp
				}

				ends = append(ends, end.UTC())
				n += count
			}

			return ends, n, nil
		},
		"recent": func() ([]time.Time, int, error) {
			jobs, err := s.retrieveCompleteJobsRecent(rerunCutoff)

			return jobEnds(jobs), len(jobs), err
		},
		"status count": func() ([]time.Time, int, error) {
			summary, err := s.retrieveCompleteJobStatusByRepGroup(rerunTestRepGroup, false)
			if err != nil {
				return nil, 0, err
			}

			return nil, summary.Counts[JobStateComplete], nil
		},
		"status details": func() ([]time.Time, int, error) {
			summary, err := s.retrieveCompleteJobStatusByRepGroup(rerunTestRepGroup, true)
			if err != nil || summary.Counts[JobStateComplete] == 0 {
				return nil, 0, err
			}

			return []time.Time{summary.EndTime.UTC()}, summary.Counts[JobStateComplete], nil
		},
	}
}

// jobEnds returns the EndTime of each of jobs, in UTC.
func jobEnds(jobs []*Job) []time.Time {
	ends := make([]time.Time, len(jobs))
	for i, job := range jobs {
		ends[i] = job.EndTime.UTC()
	}

	return slices.Clip(ends)
}

// archiveAndFoldRerunJob archives the re-run of the job the tests re-run in s,
// then folds it, which drops it, and any first completion still there, from
// the overlay.
func archiveAndFoldRerunJob(s *logStore) error {
	if err := archiveRerunJob(s, rerunSecondEnd); err != nil {
		return err
	}

	return s.foldNow()
}

// rerunTwice archives the re-run of the job the tests re-run in s, re-adds
// it and archives it again, as ending at rerunThirdEnd, folding after each
// archive if fold.
func rerunTwice(ctx context.Context, s *logStore, fold bool) error {
	archive := func(end time.Time) error {
		if err := archiveRerunJob(s, end); err != nil || !fold {
			return err
		}

		return s.foldNow()
	}

	if err := archive(rerunSecondEnd); err != nil {
		return err
	}

	if err := addRerunJob(ctx, s); err != nil {
		return err
	}

	return archive(rerunThirdEnd)
}

// duringEachRead checks, in a Convey of its own for each of rerunReads, that
// the read, during which change is called once it has taken the segment index,
// and folds the re-run into a segment that index does not hold, answers for
// the job the tests re-run with the re-run's completion, or skips it.
func duringEachRead(s *logStore, change func() error) {
	reads := rerunReads()

	for _, name := range slices.Sorted(maps.Keys(reads)) {
		Convey(name, func() {
			var ends []time.Time

			err := s.viewHistory(rerunTestRepGroup, func(r *historyRead) error {
				if err := change(); err != nil {
					return err
				}

				newest := s.segs().open
				So(newest, ShouldNotBeNil)
				So(r.segs.open, ShouldNotEqual, newest)

				var err error

				ends, err = reads[name](r)

				return err
			})
			So(err, ShouldBeNil)
			So(len(ends), ShouldBeLessThanOrEqualTo, 1)

			for _, end := range ends {
				So(end, ShouldEqual, rerunSecondEnd)
			}
		})
	}
}

// rerunReads returns, by name, the reads of a historyRead of
// rerunTestRepGroup that retrieveCompleteJobsByRepGroup and
// retrieveCompleteJobStatusByRepGroup with details make, each returning what
// rerunQueries' do.
func rerunReads() map[string]func(r *historyRead) ([]time.Time, error) {
	return map[string]func(r *historyRead) ([]time.Time, error){
		"by rep group": func(r *historyRead) ([]time.Time, error) {
			keys, err := r.repGroupKeys()
			if err != nil {
				return nil, err
			}

			jobs, err := r.archivedJobs(keys)

			return jobEnds(jobs), err
		},
		"status details": func(r *historyRead) ([]time.Time, error) {
			summary := NewRepGroupStatus()
			if err := r.addRepGroupStatus(summary, true); err != nil || summary.Counts[JobStateComplete] == 0 {
				return nil, err
			}

			return []time.Time{summary.EndTime.UTC()}, nil
		},
	}
}

// sealBetween calls before, if not nil, seals s's open segment, then calls
// after, if not nil.
func sealBetween(s *logStore, before, after func() error) error {
	if before != nil {
		if err := before(); err != nil {
			return err
		}
	}

	if err := s.sealNow(); err != nil {
		return err
	}

	if after == nil {
		return nil
	}

	return after()
}

// foldAnother adds a job of another rep group to s, archives it, as ending
// before rerunCutoff, and folds it.
func foldAnother(ctx context.Context, s *logStore) error {
	another := testDBJob(fmt.Sprintf("echo another %d", time.Now().UnixNano()), "otherrg")
	if _, err := s.storeNewJobsGuarded(ctx, []*Job{another}, false, nil); err != nil {
		return err
	}

	another.State, another.Exited, another.StartTime, another.EndTime = JobStateComplete, true,
		rerunCutoff.Add(-time.Hour), rerunCutoff.Add(-time.Hour)

	if _, err := s.archiveCompletion(another.Key(), another); err != nil {
		return err
	}

	return s.foldNow()
}

// checkpointUntilSwapped starts a checkpoint of s and returns once it has
// swapped the Refs of the in-memory state, before it waits for the readers
// holding the old ones, returning a channel of its error.
func checkpointUntilSwapped(s *logStore) chan error {
	swapped := make(chan struct{})

	var once sync.Once

	hook := func() { once.Do(func() { close(swapped) }) }

	logAwaitReadersHook.Store(&hook)
	Reset(func() { logAwaitReadersHook.Store(nil) })

	checkpointed := make(chan error, 1)

	go func() { checkpointed <- s.checkpoint() }()

	select {
	case <-swapped:
	case <-time.After(logSyncHoldWait):
		So("the checkpoint never swapped", ShouldBeBlank)
	}

	return checkpointed
}

// overlayEntry returns k's overlay entry in s.
func overlayEntry(s *logStore, k logKey) *logHistory {
	s.mu.RLock()
	defer s.mu.RUnlock()

	return s.state.overlay[k]
}

// eachReadDuring checks, in a Convey of its own for each of rerunReads, that
// the read, during which change is called once it has taken the segment
// index, changing the store's segments as want says, answers for the job the
// tests re-run with a completion that ended at one of allowed, or, unless
// exactly, skips it.
func eachReadDuring(s *logStore, change func() error, want segmentsChange, allowed []time.Time, exactly bool) {
	reads := rerunReads()

	for _, name := range slices.Sorted(maps.Keys(reads)) {
		Convey(name, func() {
			var ends []time.Time

			err := s.viewHistory(rerunTestRepGroup, func(r *historyRead) error {
				if err := change(); err != nil {
					return err
				}

				if want == openSegmentChanged {
					So(s.segs(), ShouldEqual, r.segs)
					So(r.segs.open.commits.Load(), ShouldNotEqual, r.openCommits)
				} else {
					So(s.segs(), ShouldNotEqual, r.segs)
				}

				var err error

				ends, err = reads[name](r)

				return err
			})
			So(err, ShouldBeNil)
			So(len(ends), ShouldBeLessThanOrEqualTo, 1)

			if exactly {
				So(ends, ShouldHaveLength, 1)
			}

			for _, end := range ends {
				So(end, ShouldBeIn, allowed)
			}
		})
	}
}

// queryDuringOvertakingFold archives the re-run of the job the tests re-run
// in s with its write held by hold once durable, folds the log, which folds
// the re-run's completion before it applies, and runs query once the fold
// has moved the folded position but before it drops the first completion
// from the overlay. The query reads when at says, the archive having applied
// to the live plane alone, the fold having overtaken it. It returns what
// query returned.
func queryDuringOvertakingFold(s *logStore, hold *appendedHold, at overtakenRead,
	query func() ([]time.Time, int, error),
) ([]time.Time, int) {
	archived := holdRerunArchive(s, hold)
	k := rerunKey()

	copied, proceed := make(chan struct{}), make(chan struct{})
	result := make(chan queryResult, 1)

	var (
		viewOnce      sync.Once
		started, read bool
		entryAtRead   *logHistory
		liveAtRead    bool
		resultAtRead  queryResult
	)

	// readNow lets the archive apply, then the query read, and waits for its
	// answer.
	readNow := func() {
		read = true

		hold.Release()
		awaitArchived(archived)

		entryAtRead, liveAtRead = overlayEntry(s, k), s.liveKey(k)

		close(proceed)

		resultAtRead = awaitResult(result)
	}

	viewHook := func() {
		viewOnce.Do(func() {
			close(copied)

			select {
			case <-proceed:
			case <-time.After(logSyncHoldWait):
			}
		})
	}

	foldHook := func() {
		switch {
		case !started:
			started = true

			go func() {
				ends, n, err := query()
				result <- queryResult{ends: ends, n: n, err: err}
			}()

			select {
			case <-copied:
			case <-time.After(logSyncHoldWait):
			}

			if at == readBeforeDrop {
				readNow()
			}
		case at == readMidDrop && !read && overlayEntry(s, k) == nil:
			readNow()
		}
	}

	logViewHistoryHook.Store(&viewHook)
	logFoldBatchHook.Store(&foldHook)
	Reset(func() {
		logViewHistoryHook.Store(nil)
		logFoldBatchHook.Store(nil)
	})

	So(s.foldNow(), ShouldBeNil)
	So(isClosed(copied), ShouldBeTrue)

	if at == readAfterFold {
		readNow()
	}

	So(read, ShouldBeTrue)
	So(liveAtRead, ShouldBeFalse)
	So(entryAtRead == nil, ShouldEqual, at != readBeforeDrop)

	return resultAtRead.ends, resultAtRead.n
}

// holdRerunArchive archives the re-run of the job the tests re-run in s, as
// ending at rerunSecondEnd, with its write held by hold, returning once the
// write is durable, with a channel of the archive's error.
func holdRerunArchive(s *logStore, hold *appendedHold) chan error {
	file, off := s.w.Durable()
	before := historyPos{file: file, off: uint64(off)} //nolint:gosec // an offset

	hold.arm()

	archived := make(chan error, 1)

	job := rerunJob()
	job.State, job.Exited, job.StartTime, job.EndTime = JobStateComplete, true,
		rerunSecondEnd.Add(-time.Minute), rerunSecondEnd

	go func() {
		_, err := s.archiveCompletion(job.Key(), job)
		archived <- err
	}()

	hold.awaitEntered()
	So(pollUntilFor(logSyncHoldWait, func() bool {
		file, off = s.w.Durable()

		return historyPos{file: file, off: uint64(off)}.after(before) //nolint:gosec // an offset
	}), ShouldBeTrue)

	return archived
}

// awaitArchived checks that archived, holdRerunArchive's channel, gives nil
// in time.
func awaitArchived(archived chan error) {
	select {
	case err := <-archived:
		So(err, ShouldBeNil)
	case <-time.After(logSyncHoldWait):
		So("the held archive never returned", ShouldBeBlank)
	}
}

// awaitResult returns what result gives, checking it gives a nil error in
// time.
func awaitResult(result chan queryResult) queryResult {
	select {
	case got := <-result:
		So(got.err, ShouldBeNil)

		return got
	case <-time.After(logSyncHoldWait):
		So("the query never returned", ShouldBeBlank)
	}

	return queryResult{}
}

// queryResult is what one of rerunQueries returned.
type queryResult struct {
	ends []time.Time
	n    int
	err  error
}
