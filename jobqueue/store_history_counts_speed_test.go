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

// These tests defend what keeps counts of rep groups' archived jobs, and the
// folds they share the store with, cheap (the 2g.3 fix's fourth review,
// 2026-12-14), by counters rather than clocks: a commit of other rep groups
// overtakes no count; a count reads its own rep group's pending keys alone; a
// fold's commit searches the segments for no key the store has resolved; a
// search of the segments for keys searches for a few and walks the segments
// for many; the open segment finds a key's rep groups by the key's own
// rglookups; and no count or search holds a lock adds or the folder need
// across all the keys it reads.

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	. "github.com/smartystreets/goconvey/convey"
)

// errNoWatch is histCountAtSeam's error for a count that started no watch.
var errNoWatch = errors.New("the count started no watch")

func TestHistoryCountNotOvertakenByOtherRepGroups(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given rep group "+histRaceRepGroup+", and a fold of rep group other committed during each try of a "+
		"count of it", t, func() {
		s := histRaceStore(ctx, t)
		So(s.foldNow(), ShouldBeNil)

		start := time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)

		tries, commits := 0, 0
		hook := func() {
			tries++
			if tries > 1 {
				return
			}

			So(histRaceArchiveIn(ctx, s, "other", fmt.Sprintf("echo other during %d", tries), 1, false, start),
				ShouldBeNil)

			gate := &s.state.pending.gate
			if !gate.TryLock() {
				return
			}

			gate.Unlock()
			So(s.foldNow(), ShouldBeNil)

			commits++
		}

		logHistCountHook.Store(&hook)
		Reset(func() { logHistCountHook.Store(nil) })

		Convey("the count is taken once, and answers as the walk does", func() {
			status, err := s.retrieveCompleteJobStatusByRepGroup(histRaceRepGroup, false)
			So(err, ShouldBeNil)

			logHistCountHook.Store(nil)

			want, err := walkCompleteCount(s, histRaceRepGroup)
			So(err, ShouldBeNil)
			So(status.Counts[JobStateComplete], ShouldEqual, want)
			So(commits, ShouldEqual, 1)
			So(tries, ShouldEqual, 1)
		})
	})
}

func TestHistoryOpenSegmentLetsGoBetweenBatches(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey(fmt.Sprintf("Given an open segment of %d rglookups", 2*histPendingBatch+1), t, func() {
		pauseLogFolder()

		s := openLogStoreIn(ctx, t.TempDir())

		Reset(func() { So(s.close(ctx), ShouldBeNil) })

		jobs := histLiveCostJobs("echo batch", histGrowRepGroup, 2*histPendingBatch+1,
			time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC))

		_, err := s.storeNewJobsGuarded(ctx, jobs, false, nil)
		So(err, ShouldBeNil)
		So(s.foldNow(), ShouldBeNil)

		x := s.segs()
		So(x.open, ShouldNotBeNil)

		keys := make([]logKey, len(jobs))
		for i, job := range jobs {
			keys[i] = logKeyOf(job)
		}

		sortByLogKey(keys, func(k logKey) logKey { return k })

		Convey("finding their rep groups lets go of its lock after each batch of keys", func() {
			batches, free := 0, 0
			hook := func() {
				batches++

				if x.open.mu.TryLock() {
					x.open.mu.Unlock()

					free++
				}
			}

			logHistOpenBatchHook.Store(&hook)
			Reset(func() { logHistOpenBatchHook.Store(nil) })

			rgs := x.lookupRGsOf(keys, nil)

			So(batches, ShouldEqual, 3)
			So(free, ShouldEqual, batches)
			So(rgs[len(rgs)-1], ShouldResemble, []string{histGrowRepGroup})
		})
	})
}

func TestHistoryCountLetsGoBetweenBatches(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey(fmt.Sprintf("Given %d jobs of rep group %s added and archived, that history has yet to fold",
		2*histPendingBatch+1, histGrowRepGroup), t, func() {
		pauseLogFolder()

		s := openLogStoreIn(ctx, t.TempDir())

		Reset(func() { So(s.close(ctx), ShouldBeNil) })

		So(histRaceArchiveIn(ctx, s, histGrowRepGroup, "echo count batch", 2*histPendingBatch+1, false,
			time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)), ShouldBeNil)

		Convey("a count of it lets go of the store's lock, and its histPending's, after each batch of keys it "+
			"gathers, and counts them", func() {
			batches, free := 0, 0
			hook := func() {
				batches++

				if s.mu.TryLock() {
					s.mu.Unlock()

					if s.state.pending.mu.TryLock() {
						s.state.pending.mu.Unlock()

						free++
					}
				}
			}

			logHistCountBatchHook.Store(&hook)
			Reset(func() { logHistCountBatchHook.Store(nil) })

			So(histLiveCount(s), ShouldEqual, 2*histPendingBatch+1)
			So(batches, ShouldBeGreaterThanOrEqualTo, 3)
			So(free, ShouldEqual, batches)
		})
	})
}

// histSeamCount is what histCountAtSeam found: the count, whether it finished
// while the seam waited for it, and the walk's count then.
type histSeamCount struct {
	n, want      int
	err, wantErr error
	finished     bool
}

// histCountAtSeam starts a status count of rg, holds it once it has started
// its watch of commits (see logStore.watchCounts), then calls fold, and, when
// seam is first called, lets the count go on and waits up to logSyncHoldWait
// for it in seam's caller, then walks rg's count: a count that needed a lock
// seam's caller holds would not finish.
func histCountAtSeam(s *logStore, rg string, seam *atomic.Pointer[func()], fold func() error) (histSeamCount,
	error,
) {
	watched, release := make(chan struct{}), make(chan struct{})

	var watchOnce, releaseOnce, seamOnce sync.Once

	letGo := func() { releaseOnce.Do(func() { close(release) }) }

	watch := func() {
		watchOnce.Do(func() {
			close(watched)
			<-release
		})
	}

	logHistWatchHook.Store(&watch)
	defer logHistWatchHook.Store(nil)

	counted := make(chan histSeamCount, 1)

	go func() {
		n, err := histStatusCount(s, rg)
		counted <- histSeamCount{n: n, err: err}
	}()

	select {
	case <-watched:
	case <-time.After(logSyncHoldWait):
		letGo()

		return histSeamCount{}, errNoWatch
	}

	var got histSeamCount

	hook := func() {
		seamOnce.Do(func() {
			letGo()

			select {
			case c := <-counted:
				got.n, got.err, got.finished = c.n, c.err, true
			case <-time.After(logSyncHoldWait):
			}

			got.want, got.wantErr = walkCompleteCount(s, rg)
		})
	}

	seam.Store(&hook)

	err := fold()

	seam.Store(nil)
	letGo()

	if !got.finished {
		<-counted
	}

	return got, err
}

func TestHistoryCountDuringAHalfAppliedCommit(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	for _, c := range []struct {
		n     int
		again bool
	}{{10, false}, {2*histPendingBatch + 1, false}, {10, true}, {2*histPendingBatch + 1, true}} {
		n := c.n

		given := fmt.Sprintf("Given %d jobs of rep group %s whose rglookups history has folded, then archived, "+
			"their completions folded by a commit", n, histRaceRepGroup)
		if c.again {
			given = fmt.Sprintf("Given %d jobs of rep group %s whose completions history has folded, then added "+
				"again and archived again, their new completions folded by a commit", n, histRaceRepGroup)
		}

		Convey(given, t, func() {
			pauseLogFolder()

			s := openLogStoreIn(ctx, t.TempDir())

			Reset(func() { So(s.close(ctx), ShouldBeNil) })

			start := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
			jobs := histLiveCostJobs("echo half", histRaceRepGroup, n, start)
			_, err := s.storeNewJobsGuarded(ctx, jobs, false, nil)
			So(err, ShouldBeNil)
			So(s.foldNow(), ShouldBeNil)
			So(archiveJobsInStore(s, histLiveCostCompleted(jobs)), ShouldBeNil)

			if c.again {
				So(s.foldNow(), ShouldBeNil)
				So(histRaceArchiveIn(ctx, s, histRaceRepGroup, "echo half", n, false, start), ShouldBeNil)
			}

			seams := map[string]*atomic.Pointer[func()]{
				"once the commit has changed the open segment, before the store's pending keys": &logHistCommitHook,
				"once the commit has changed the first batch of the store's pending keys":       &logHistCommitBatchHook,
			}

			for at, seam := range seams {
				if n <= histPendingBatch && seam == &logHistCommitBatchHook {
					continue
				}

				Convey("a count started "+at+" finishes while the commit holds the gate, waiting for none of "+
					"its change of the store's pending keys, and answers as the walk does after it", func() {
					counted := make(chan histSeamCount, 1)

					var (
						started  bool
						finished bool
					)

					hook := func() {
						if started {
							return
						}

						started = true

						go func() {
							c, errc := histStatusCount(s, histRaceRepGroup)
							counted <- histSeamCount{n: c, err: errc}
						}()

						select {
						case c := <-counted:
							finished = true

							counted <- c
						case <-time.After(5 * time.Second):
						}
					}

					seam.Store(&hook)
					Reset(func() { seam.Store(nil) })

					So(s.foldNow(), ShouldBeNil)

					got := <-counted

					So(finished, ShouldBeTrue)
					So(got.err, ShouldBeNil)

					want, err := walkCompleteCount(s, histRaceRepGroup)
					So(err, ShouldBeNil)
					So(want, ShouldEqual, n)
					So(got.n, ShouldEqual, want)
				})
			}

			for at, seam := range seams {
				if n <= histPendingBatch && seam == &logHistCommitBatchHook {
					continue
				}

				Convey("a count started before the commit, which views and reads the store's pending keys "+at+
					", finishes while the commit holds the gate, and answers as the walk does then", func() {
					got, err := histCountAtSeam(s, histRaceRepGroup, seam, s.foldNow)
					So(err, ShouldBeNil)
					So(got.finished, ShouldBeTrue)
					So(got.err, ShouldBeNil)
					So(got.wantErr, ShouldBeNil)
					So(got.want, ShouldEqual, n)
					So(got.n, ShouldEqual, got.want)

					count, err := histStatusCount(s, histRaceRepGroup)
					So(err, ShouldBeNil)
					So(count, ShouldEqual, n)
				})
			}
		})
	}
}

func TestHistoryCountSumsAndWatchAgree(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey(fmt.Sprintf("Given 10 jobs of rep group %s whose rglookups history has folded, then archived",
		histRaceRepGroup), t, func() {
		pauseLogFolder()

		s := openLogStoreIn(ctx, t.TempDir())

		Reset(func() { So(s.close(ctx), ShouldBeNil) })

		jobs := histLiveCostJobs("echo sums", histRaceRepGroup, 10, time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC))
		_, err := s.storeNewJobsGuarded(ctx, jobs, false, nil)
		So(err, ShouldBeNil)
		So(s.foldNow(), ShouldBeNil)
		So(archiveJobsInStore(s, histLiveCostCompleted(jobs)), ShouldBeNil)

		Convey("a fold that begins once a count has taken its sums changes neither the open segment nor the "+
			"store's pending keys before the count starts its watch, and the count answers as the walk does",
			func() {
				reached, counted := make(chan struct{}), make(chan struct{})
				folded := make(chan error, 1)

				var started, commitFirst, committed bool

				commitHook := func() {
					if committed {
						return
					}

					committed = true

					close(reached)

					select {
					case <-counted:
					case <-time.After(5 * time.Second):
					}
				}

				sumsHook := func() {
					if started {
						return
					}

					started = true

					go func() { folded <- s.foldNow() }()

					// long enough for a commit that need not wait to change
					// the open segment
					select {
					case <-reached:
						commitFirst = true
					case <-time.After(300 * time.Millisecond):
					}
				}

				logHistCommitHook.Store(&commitHook)
				logHistSumsHook.Store(&sumsHook)
				Reset(func() {
					logHistCommitHook.Store(nil)
					logHistSumsHook.Store(nil)
				})

				got, errc := histStatusCount(s, histRaceRepGroup)

				close(counted)

				So(<-folded, ShouldBeNil)
				So(errc, ShouldBeNil)

				want, err := walkCompleteCount(s, histRaceRepGroup)
				So(err, ShouldBeNil)
				So(want, ShouldEqual, 10)
				So(got, ShouldEqual, want)
				So(commitFirst, ShouldBeFalse)
			})
	})
}

func TestHistoryCountSearchesForFewKeysAndWalksForMany(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given 3 sealed segments of 3000 completions each, 10 of them added again, a count searches the "+
		"segments for those 10 and walks no segment", t, func() {
		s := histSpeedStore(ctx, t, 3, 3000)
		histSpeedReadd(ctx, s, 10)

		walks, searches := keyWalksBy(s, func() { So(histLiveCount(s), ShouldEqual, 3*3000-10) })
		So(walks, ShouldEqual, 0)
		So(searches, ShouldBeBetweenOrEqual, 10, 2*10*3)
	})

	Convey("Given 40 sealed segments of 20 completions each, 800 of them added again, a count walks each "+
		"segment's keys and rglookups at most once and searches the segments for few keys", t, func() {
		s := histSpeedStore(ctx, t, 40, 20)
		histSpeedReadd(ctx, s, 20)

		for n := 1; n < 40; n++ {
			again := make([]*Job, 20)
			for i := range again {
				again[i] = testDBJob(fmt.Sprintf("echo speed %d %d", n, i), histGrowRepGroup)
			}

			_, err := s.storeNewJobsGuarded(ctx, again, false, nil)
			So(err, ShouldBeNil)
		}

		So(s.state.pending.unresolvedCount(), ShouldEqual, 800)

		// it searches the oldest segment, of the last 20 to find, for those
		// alone, as there are no more of them than its keys
		walks, searches := keyWalksBy(s, func() { So(histLiveCount(s), ShouldEqual, 0) })
		So(searches, ShouldBeLessThanOrEqualTo, 20)
		So(walks, ShouldBeBetweenOrEqual, 40, 2*40*20)
	})
}

func TestHistoryCountReadsItsOwnPendingKeys(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given 2 sealed segments of rep group grow, then 3000 jobs added and archived over rep groups a, b "+
		"and c that history has yet to fold, resolved", t, func() {
		s := histSpeedStore(ctx, t, 2, 100)
		start := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)

		for _, rg := range []string{"a", "b", "c"} {
			So(histRaceArchiveIn(ctx, s, rg, "echo own "+rg, 1000, false, start), ShouldBeNil)
		}

		So(s.resolvePending(), ShouldBeNil)

		read := func(rg string) (int64, int64) {
			before := s.countKeyReads.Load()

			searched := keySearchesBy(s, func() {
				_, err := s.retrieveCompleteJobStatusByRepGroup(rg, false)
				So(err, ShouldBeNil)
			})

			return s.countKeyReads.Load() - before, searched
		}

		Convey("a count of grow reads none of them, a count of a only its own, and neither searches the "+
			"segments", func() {
			grow, growSearched := read(histGrowRepGroup)
			a, aSearched := read("a")

			So(grow, ShouldEqual, 0)
			So(growSearched, ShouldEqual, 0)
			So(a, ShouldEqual, 1000)
			So(aSearched, ShouldEqual, 0)
			So(histLiveCount(s), ShouldEqual, 200)
			So(histCountsDisagreeFor(s, "with the backlog", []string{"a", "b", "c", histGrowRepGroup}),
				ShouldBeEmpty)
		})
	})
}

func TestHistoryFoldTakesResolvedKeysFromPending(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given 20 sealed segments, then 500 jobs added and archived, and 50 of the first segment's added "+
		"again, that history has yet to fold, resolved", t, func() {
		s := histSpeedStore(ctx, t, 20, 100)
		histSpeedReadd(ctx, s, 50)
		So(histRaceArchiveIn(ctx, s, "fresh", "echo fresh", 500, false, time.Date(2026, 12, 15, 0, 0, 0, 0,
			time.UTC)), ShouldBeNil)
		So(s.resolvePending(), ShouldBeNil)
		So(s.state.pending.unresolvedCount(), ShouldEqual, 0)

		Convey("their fold searches the segments for none of them, and counts answer as the walk does", func() {
			So(keySearchesBy(s, func() { So(s.foldNow(), ShouldBeNil) }), ShouldEqual, 0)
			So(histCountsDisagreeFor(s, "after the fold", []string{"fresh", histGrowRepGroup}), ShouldBeEmpty)
		})
	})
}

// histSpeedStore returns a store, its folder paused, holding segments sealed
// segments, each of perSeg completions of histGrowRepGroup, of commands
// "echo speed <segment> <index>".
func histSpeedStore(ctx context.Context, t *testing.T, segments, perSeg int) *logStore {
	t.Helper()

	pauseLogFolder()

	s := openLogStoreIn(ctx, t.TempDir())

	Reset(func() { So(s.close(ctx), ShouldBeNil) })

	start := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)

	for n := range segments {
		jobs := histLiveCostJobs(fmt.Sprintf("echo speed %d", n), histGrowRepGroup, perSeg,
			start.Add(time.Duration(n*perSeg)*time.Second))

		_, err := s.storeNewJobsGuarded(ctx, jobs, false, nil)
		So(err, ShouldBeNil)
		So(archiveJobsInStore(s, histLiveCostCompleted(jobs)), ShouldBeNil)
		So(s.foldNow(), ShouldBeNil)
		So(s.sealNow(), ShouldBeNil)
	}

	return s
}

// histSpeedReadd adds again n of the completions of histSpeedStore's first
// segment, so live keys with a history entry the store has yet to resolve.
func histSpeedReadd(ctx context.Context, s *logStore, n int) {
	again := make([]*Job, n)
	for i := range again {
		again[i] = testDBJob(fmt.Sprintf("echo speed 0 %d", i), histGrowRepGroup)
	}

	_, err := s.storeNewJobsGuarded(ctx, again, false, nil)
	So(err, ShouldBeNil)
	So(s.state.pending.unresolvedCount(), ShouldEqual, n)
}

func TestHistoryOpenSegmentFindsRepGroupsByKey(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given an open segment holding rglookups of 300 rep groups, one key each", t, func() {
		pauseLogFolder()

		s := openLogStoreIn(ctx, t.TempDir())

		Reset(func() { So(s.close(ctx), ShouldBeNil) })

		jobs := make([]*Job, 300)
		for i := range jobs {
			jobs[i] = testDBJob(fmt.Sprintf("echo open rg %d", i), fmt.Sprintf("open%03d", i))
		}

		_, err := s.storeNewJobsGuarded(ctx, jobs, false, nil)
		So(err, ShouldBeNil)
		So(s.foldNow(), ShouldBeNil)

		x := s.segs()
		So(x.open, ShouldNotBeNil)

		keys := make([]logKey, 10)
		for i := range keys {
			keys[i] = logKeyOf(jobs[i*7])
		}

		sortByLogKey(keys, func(k logKey) logKey { return k })

		Convey("finding 10 keys' rep groups examines each key's one rglookup alone", func() {
			var rgs [][]string

			walks, _ := keyWalksBy(s, func() { rgs = x.lookupRGsOf(keys, nil) })

			So(walks, ShouldEqual, 10)

			for i := range rgs {
				So(rgs[i], ShouldHaveLength, 1)
			}
		})
	})
}

// keyWalksBy returns how many segment entries are walked, and how many
// times a segment is searched for a key, while fn runs.
func keyWalksBy(s *logStore, fn func()) (walks, searches int64) {
	x := s.segs()
	w, k := x.keyWalks.Load(), x.keySearches.Load()

	fn()

	return x.keyWalks.Load() - w, x.keySearches.Load() - k
}

func TestHistoryResolveRacingACommit(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey(fmt.Sprintf("Given %d completions of rga folded, one completed again with another exit code "+
		"unfolded, a fold of it held once it has read, then all of them added again under rgb", histCountResolveMin),
		t, func() {
			pauseLogFolder()

			s := openLogStoreIn(ctx, t.TempDir())

			// letGo lets the fold the test holds go on, so that close, which
			// waits for it, closes the store if the test fails while it is held.
			var letGo func()

			Reset(func() {
				if letGo != nil {
					letGo()
				}

				So(s.close(ctx), ShouldBeNil)
			})

			start := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)

			// one more than histCountResolveMin, as the one completed again is
			// pending, so resolved, before they are added again
			jobs := histLiveCostJobs("echo gate", "rga", histCountResolveMin+1, start)
			_, err := s.storeNewJobsGuarded(ctx, jobs, false, nil)
			So(err, ShouldBeNil)
			So(archiveJobsInStore(s, histLiveCostCompleted(jobs)), ShouldBeNil)
			So(s.foldNow(), ShouldBeNil)
			So(s.sealNow(), ShouldBeNil)

			k := testDBJob("echo gate 0", "rga")
			_, err = s.storeNewJobsGuarded(ctx, []*Job{k}, false, nil)
			So(err, ShouldBeNil)

			k.StartTime = start.Add(48 * time.Hour)
			histLiveCostCompleted([]*Job{k})
			k.Exitcode = 1
			So(archiveJobsInStore(s, []*Job{k}), ShouldBeNil)

			var folded <-chan error

			letGo, folded = holdFoldAtRead(s)

			again := make([]*Job, 0, histCountResolveMin+1)
			for i := range histCountResolveMin + 1 {
				again = append(again, testDBJob(fmt.Sprintf("echo gate %d", i), "rgb"))
			}

			_, err = s.storeNewJobsGuarded(ctx, again, false, nil)
			So(err, ShouldBeNil)
			So(s.state.pending.unresolvedCount(), ShouldBeGreaterThanOrEqualTo, histCountResolveMin)

			var (
				once                sync.Once
				committed, commitOK atomic.Bool
			)

			commit := func() { commitOK.Store(true) }
			logHistCommitHook.Store(&commit)
			Reset(func() { logHistCommitHook.Store(nil) })

			hook := func() {
				once.Do(func() {
					letGo()

					committed.Store(pollUntilFor(time.Second, commitOK.Load))
				})
			}

			logHistResolveReadHook.Store(&hook)
			Reset(func() { logHistResolveReadHook.Store(nil) })

			Convey("a count that resolves them while the fold goes on makes the fold wait to commit, and "+
				"counts of both rep groups then answer as the walk does", func() {
				_, err := s.retrieveCompleteJobStatusByRepGroup("rgb", false)
				So(err, ShouldBeNil)

				logHistResolveReadHook.Store(nil)
				letGo()

				So(<-folded, ShouldBeNil)
				So(committed.Load(), ShouldBeFalse)
				So(histCountsDisagreeFor(s, "after the fold", []string{"rga", "rgb"}), ShouldBeEmpty)
			})
		})
}

func TestHistoryFoldOfAKeyNotedMidChunk(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a queued job of rga whose rglookup history has folded", t, func() {
		pauseLogFolder()

		s := openLogStoreIn(ctx, t.TempDir())

		Reset(func() { So(s.close(ctx), ShouldBeNil) })

		rga, rgb := histCountsRepGroups[0], histCountsRepGroups[1]
		job := testDBJob("echo noted mid chunk", rga)
		_, err := s.storeNewJobsGuarded(ctx, []*Job{job}, false, nil)
		So(err, ShouldBeNil)
		So(s.foldNow(), ShouldBeNil)

		Convey("added again under rgb, the add held once written, before it applies, a fold whose chunk the "+
			"add applies during, once the folder has resolved what it then knew, keeps both rep groups of the "+
			"job, so that once it completes, before a fold of that, counts of both answer as the walk does",
			func() {
				foldWithTheJobAddedMidChunk(ctx, s, job, rgb)

				So(histCountsDisagreeFor(s, "with the completion unfolded", []string{rga, rgb}), ShouldBeEmpty)
				So(s.foldNow(), ShouldBeNil)
				So(histCountsDisagreeFor(s, "after the fold", []string{rga, rgb}), ShouldBeEmpty)
			})

		Convey("sealed, with another job folded into the open segment, and the store reopened, the same "+
			"fold finds the job's rglookup in the segments sealed before the reopen, so counts of both rep "+
			"groups answer as the walk does", func() {
			So(s.sealNow(), ShouldBeNil)

			_, err = s.storeNewJobsGuarded(ctx, []*Job{testDBJob("echo noted mid chunk other", rgb)}, false, nil)
			So(err, ShouldBeNil)
			So(s.foldNow(), ShouldBeNil)

			reopened := reopenLogStore(ctx, s)
			So(reopened.open, ShouldNotBeNil)

			foldWithTheJobAddedMidChunk(ctx, reopened, job, rgb)

			So(histCountsDisagreeFor(reopened, "with the completion unfolded", []string{rga, rgb}), ShouldBeEmpty)
			So(reopened.foldNow(), ShouldBeNil)
			So(histCountsDisagreeFor(reopened, "after the fold", []string{rga, rgb}), ShouldBeEmpty)
		})
	})
}

// foldWithTheJobAddedMidChunk folds s while job is added again under rg: the
// add is held once written, before it applies, and let go by the fold once
// the folder has resolved what it then knew, so that the add applies during
// the fold's chunk; job then completes, before the fold commits.
func foldWithTheJobAddedMidChunk(ctx context.Context, s *logStore, job *Job, rg string) {
	hold := newAppendedHold()

	file, off := s.w.Durable()
	before := historyPos{file: file, off: uint64(off)} //nolint:gosec // an offset

	hold.arm()

	added := make(chan error, 1)

	go func() {
		_, erra := s.storeNewJobsGuarded(ctx, []*Job{testDBJob(job.Cmd, rg)}, false, nil)
		added <- erra
	}()

	hold.awaitEntered()
	So(pollUntilFor(logSyncHoldWait, func() bool {
		file, off = s.w.Durable()

		return historyPos{file: file, off: uint64(off)}.after(before) //nolint:gosec // an offset
	}), ShouldBeTrue)

	var (
		once   sync.Once
		during bool
	)

	read := func() {
		once.Do(func() {
			hold.Release()

			during = <-added == nil &&
				archiveJobsInStore(s, histLiveCostCompleted([]*Job{job})) == nil
		})
	}

	logFoldReadHook.Store(&read)
	Reset(func() { logFoldReadHook.Store(nil) })

	So(s.foldNow(), ShouldBeNil)

	logFoldReadHook.Store(nil)

	So(during, ShouldBeTrue)
}

// histCountsDisagreeFor is histCountsDisagree of rgs.
func histCountsDisagreeFor(s *logStore, at string, rgs []string) []string {
	saved := histCountsRepGroups
	histCountsRepGroups = rgs

	defer func() { histCountsRepGroups = saved }()

	return histCountsDisagree(s, at)
}
