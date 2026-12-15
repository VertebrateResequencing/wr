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

// This file checks that a count of a rep group's archived jobs answers as the
// walk does at one moment however commits and operations interleave with it:
// the 2g.3 fix's sixth review (2026-12-15) found a count that searched the
// open segment for a key it had yet to resolve while a commit was half
// applied, one that took a key's folded state from a commit that folded a
// completion newer than the overlay entry it had read, a limit query that left
// a job out of its counts once a later commit had moved or superseded its
// entry, and a watch that held every commit's record for as long as a query
// took. Its generators (a fold storm and a step storm) and a loop without
// hooks are here, sized for the suite; set WR_HIST_STORM_SEEDS,
// WR_HIST_STORM_STEPS and WR_HIST_STORM_LOOP to soak them.

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	. "github.com/smartystreets/goconvey/convey"
)

// histLimitOneKind and histStatusKind name a limit 1 query and a status count
// among the counts of a rep group's archived jobs.
const (
	histLimitOneKind = "a limit 1 query"
	histStatusKind   = "a status count"
)

func TestHistoryCountSearchesEachUnresolvedKeyOnce(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()
	start := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)

	Convey("Given 10 archived jobs each of rga and rgb, their rglookups folded, their completions not, none "+
		"resolved; a count of rga searches the segments for them, and resolves them, so a count of rgb searches "+
		"for none, and both answer as the walk does", t, func() {
		pauseLogFolder()

		s := openLogStoreIn(ctx, t.TempDir())

		Reset(func() { So(s.close(ctx), ShouldBeNil) })

		rga, rgb := histCountsRepGroups[0], histCountsRepGroups[1]

		jobs := make([]*Job, 0, 20)

		for _, rg := range []string{rga, rgb} {
			jobs = append(jobs, histLiveCostJobs("echo searched once "+rg, rg, 10, start)...)
		}

		_, err := s.storeNewJobsGuarded(ctx, jobs, false, nil)
		So(err, ShouldBeNil)
		So(s.foldNow(), ShouldBeNil)
		So(archiveJobsInStore(s, histLiveCostCompleted(jobs)), ShouldBeNil)
		So(s.state.pending.unresolvedCount(), ShouldEqual, 20)

		var got int

		So(keySearchesBy(s, func() { got, err = histStatusCount(s, rga) }), ShouldBeGreaterThan, 0)
		So(err, ShouldBeNil)
		So(got, ShouldEqual, 10)
		So(s.state.pending.unresolvedCount(), ShouldEqual, 0)
		So(histPendingDisagree(s), ShouldBeEmpty)

		So(keySearchesBy(s, func() { got, err = histStatusCount(s, rgb) }), ShouldEqual, 0)
		So(err, ShouldBeNil)
		So(got, ShouldEqual, 10)

		want, err := walkCompleteCount(s, rgb)
		So(err, ShouldBeNil)
		So(got, ShouldEqual, want)
	})
}

func TestHistoryCommitLetsGoBetweenBatches(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()
	start := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)

	Convey("Given 513 archived jobs of "+histRaceRepGroup+" resolved, their completions not folded, a commit "+
		"that folds them changes the store's pending keys 256 at a time, letting go of their lock between "+
		"batches, so that the reducer waits for no more than a batch", t, func() {
		pauseLogFolder()

		s := openLogStoreIn(ctx, t.TempDir())

		Reset(func() {
			logHistCommitBatchHook.Store(nil)
			So(s.close(ctx), ShouldBeNil)
		})

		jobs := histLiveCostJobs("echo batched commit", histRaceRepGroup, 513, start)
		_, err := s.storeNewJobsGuarded(ctx, jobs, false, nil)
		So(err, ShouldBeNil)
		So(s.foldNow(), ShouldBeNil)
		So(archiveJobsInStore(s, histLiveCostCompleted(jobs)), ShouldBeNil)
		So(s.resolvePending(), ShouldBeNil)

		var (
			batches int
			free    = true
		)

		hook := func() {
			batches++

			if !s.state.pending.mu.TryLock() {
				free = false

				return
			}

			s.state.pending.mu.Unlock()
		}
		logHistCommitBatchHook.Store(&hook)

		So(s.foldNow(), ShouldBeNil)

		logHistCommitBatchHook.Store(nil)

		So(batches, ShouldEqual, 3)
		So(free, ShouldBeTrue)

		got, err := histStatusCount(s, histRaceRepGroup)
		So(err, ShouldBeNil)
		So(got, ShouldEqual, 513)
	})
}

// histHeldCount is the result of a count let go by a hook.
type histHeldCount struct {
	n        int
	err      error
	finished bool
}

// histAwaitCount returns the count counted sends within logSyncHoldWait,
// finished, or an unfinished one.
func histAwaitCount(counted chan histHeldCount) histHeldCount {
	select {
	case got := <-counted:
		got.finished = true

		return got
	case <-time.After(logSyncHoldWait):
		return histHeldCount{}
	}
}

func TestHistoryCountOfAKeyResolvedMidCommit(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	for name, count := range histCountKinds() {
		for seam, at := range map[string]*atomic.Pointer[func()]{
			"once its counts begin": &logHistCountHook, "as it searches the segments": &logHistSearchHook,
		} {
			histCountHeldAtWhileAFoldCommits(t, name, seam, at, count)
		}

		Convey("Given a queued job of rga whose rglookup history has folded, archived once a fold has read its "+
			"chunk, so unresolved; "+name+" let go once that fold's commit has changed the open segment, which "+
			"folds the archive, answers as the walk does", t, func() {
			hold := newAppendedHold()

			pauseLogFolder()

			s := openLogStoreIn(ctx, t.TempDir())

			Reset(func() {
				logFoldReadHook.Store(nil)
				logHistCommitHook.Store(nil)
				logHistCountHook.Store(nil)
				So(s.close(ctx), ShouldBeNil)
			})

			rga := histCountsRepGroups[0]
			job := testDBJob("echo unresolved mid commit", rga)
			_, err := s.storeNewJobsGuarded(ctx, []*Job{job}, false, nil)
			So(err, ShouldBeNil)
			So(s.foldNow(), ShouldBeNil)

			file, off := s.w.Durable()
			before := historyPos{file: file, off: uint64(off)} //nolint:gosec // an offset

			hold.arm()

			archived := make(chan error, 1)

			go func() { archived <- archiveJobsInStore(s, histLiveCostCompleted([]*Job{job})) }()

			hold.awaitEntered()
			So(pollUntilFor(logSyncHoldWait, func() bool {
				file, off = s.w.Durable()

				return historyPos{file: file, off: uint64(off)}.after(before) //nolint:gosec // an offset
			}), ShouldBeTrue)

			var (
				readOnce, commitOnce, countOnce sync.Once
				unresolved, heldOK              bool
				archiveErr, walkErr             error
				want                            int
				got                             histHeldCount
			)

			held, proceed, counted := make(chan struct{}), make(chan struct{}), make(chan histHeldCount, 1)

			countHook := func() {
				countOnce.Do(func() {
					close(held)
					<-proceed
				})
			}

			read := func() {
				readOnce.Do(func() {
					hold.Release()

					if archiveErr = <-archived; archiveErr != nil {
						return
					}

					unresolved = histKeyUnresolved(s, job)

					logHistCountHook.Store(&countHook)

					go func() {
						n, errc := count(s, rga)
						counted <- histHeldCount{n: n, err: errc}
					}()

					heldOK = histAwait(held)
				})
			}

			commit := func() {
				commitOnce.Do(func() {
					want, walkErr = walkCompleteCount(s, rga)

					close(proceed)

					got = histAwaitCount(counted)
				})
			}

			logFoldReadHook.Store(&read)
			logHistCommitHook.Store(&commit)

			So(s.foldNow(), ShouldBeNil)

			So(archiveErr, ShouldBeNil)
			So(unresolved, ShouldBeTrue)
			So(heldOK, ShouldBeTrue)
			So(walkErr, ShouldBeNil)
			So(want, ShouldEqual, 1)
			So(got.finished, ShouldBeTrue)
			So(got.err, ShouldBeNil)
			So(got.n, ShouldEqual, want)
		})

		Convey("Given a queued job of rga whose rglookup history has folded, archived once a fold has read its "+
			"chunk, so unresolved; "+name+" made once that fold's commit has changed the open segment, before "+
			"it changes the store's pending keys, answers as the walk does then", t, func() {
			hold := newAppendedHold()

			pauseLogFolder()

			s := openLogStoreIn(ctx, t.TempDir())

			Reset(func() {
				logFoldReadHook.Store(nil)
				logHistCommitHook.Store(nil)
				So(s.close(ctx), ShouldBeNil)
			})

			rga := histCountsRepGroups[0]
			job := testDBJob("echo unresolved in hand", rga)
			_, err := s.storeNewJobsGuarded(ctx, []*Job{job}, false, nil)
			So(err, ShouldBeNil)
			So(s.foldNow(), ShouldBeNil)

			file, off := s.w.Durable()
			before := historyPos{file: file, off: uint64(off)} //nolint:gosec // an offset

			hold.arm()

			archived := make(chan error, 1)

			go func() { archived <- archiveJobsInStore(s, histLiveCostCompleted([]*Job{job})) }()

			hold.awaitEntered()
			So(pollUntilFor(logSyncHoldWait, func() bool {
				file, off = s.w.Durable()

				return historyPos{file: file, off: uint64(off)}.after(before) //nolint:gosec // an offset
			}), ShouldBeTrue)

			var (
				readOnce, commitOnce        sync.Once
				unresolved                  bool
				archiveErr, walkErr, cntErr error
				want, got                   int
			)

			read := func() {
				readOnce.Do(func() {
					hold.Release()

					archiveErr = <-archived
					unresolved = histKeyUnresolved(s, job)
				})
			}

			commit := func() {
				commitOnce.Do(func() {
					want, walkErr = walkCompleteCount(s, rga)
					got, cntErr = count(s, rga)
				})
			}

			logFoldReadHook.Store(&read)
			logHistCommitHook.Store(&commit)

			So(s.foldNow(), ShouldBeNil)

			So(archiveErr, ShouldBeNil)
			So(unresolved, ShouldBeTrue)
			So(walkErr, ShouldBeNil)
			So(want, ShouldEqual, 1)
			So(cntErr, ShouldBeNil)
			So(got, ShouldEqual, want)
		})
	}
}

// histCountKinds are the two counts of a rep group's archived jobs, by name.
func histCountKinds() map[string]func(*logStore, string) (int, error) {
	return map[string]func(*logStore, string) (int, error){
		histStatusKind: histStatusCount, histLimitOneKind: histLimitOneCount,
	}
}

// histKeyUnresolved reports whether s's histPending holds job's key
// unresolved.
func histKeyUnresolved(s *logStore, job *Job) bool {
	k, err := parseLogKey(job.Key())
	if err != nil {
		return false
	}

	p := s.state.pending

	p.mu.RLock()
	defer p.mu.RUnlock()

	_, unresolved := p.unresolved[k]

	return unresolved
}

// histAwait reports whether ch closed within logSyncHoldWait.
func histAwait(ch chan struct{}) bool {
	select {
	case <-ch:
		return true
	case <-time.After(logSyncHoldWait):
		return false
	}
}

// histCountHeldAtWhileAFoldCommits is a case of
// TestHistoryCountOfAKeyResolvedMidCommit: count, named name, of a key it holds
// unresolved, held at the seam at, named seam, is let go once a fold's commit
// has changed the open segment, and must answer as the walk does.
func histCountHeldAtWhileAFoldCommits(t *testing.T, name, seam string, at *atomic.Pointer[func()],
	count func(*logStore, string) (int, error),
) {
	t.Helper()

	ctx := context.Background()

	Convey("Given a queued job of rga whose rglookup history has folded, archived; "+name+" that holds it "+
		"unresolved, held "+seam+", let go once a fold's commit has changed the open segment, answers as the "+
		"walk does", t, func() {
		pauseLogFolder()

		s := openLogStoreIn(ctx, t.TempDir())

		Reset(func() {
			logHistCommitHook.Store(nil)
			at.Store(nil)
			So(s.close(ctx), ShouldBeNil)
		})

		rga := histCountsRepGroups[0]
		job := testDBJob("echo gathered unresolved", rga)
		_, err := s.storeNewJobsGuarded(ctx, []*Job{job}, false, nil)
		So(err, ShouldBeNil)
		So(s.foldNow(), ShouldBeNil)
		So(archiveJobsInStore(s, histLiveCostCompleted([]*Job{job})), ShouldBeNil)

		So(histKeyUnresolved(s, job), ShouldBeTrue)

		held, proceed, counted := make(chan struct{}), make(chan struct{}), make(chan histHeldCount, 1)

		var countOnce, commitOnce sync.Once

		countHook := func() {
			countOnce.Do(func() {
				close(held)
				<-proceed
			})
		}
		at.Store(&countHook)

		go func() {
			n, errc := count(s, rga)
			counted <- histHeldCount{n: n, err: errc}
		}()

		So(histAwait(held), ShouldBeTrue)

		var (
			want    int
			walkErr error
			got     histHeldCount
		)

		commit := func() {
			commitOnce.Do(func() {
				want, walkErr = walkCompleteCount(s, rga)

				close(proceed)

				got = histAwaitCount(counted)
			})
		}
		logHistCommitHook.Store(&commit)

		So(s.foldNow(), ShouldBeNil)

		So(walkErr, ShouldBeNil)
		So(want, ShouldEqual, 1)
		So(got.finished, ShouldBeTrue)
		So(got.err, ShouldBeNil)
		So(got.n, ShouldEqual, want)
	})
}

func TestHistoryCountResolvesNoKeyOfTheCommitInHand(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a queued job of rga whose rglookup history has folded, archived once a fold has read its "+
		"chunk, so unresolved; a count made once that fold's commit has changed the open segment, before it "+
		"changes the store's pending keys, during whose search the commit goes on, the job is forgotten and "+
		"added again, leaves it unresolved, and the store's pending keys agree with history", t, func() {
		hold := newAppendedHold()

		pauseLogFolder()

		s := openLogStoreIn(ctx, t.TempDir())

		Reset(func() {
			logFoldReadHook.Store(nil)
			logHistCommitHook.Store(nil)
			logHistSearchedHook.Store(nil)
			So(s.close(ctx), ShouldBeNil)
		})

		rga := histCountsRepGroups[0]
		job := testDBJob("echo in hand then readded", rga)
		_, err := s.storeNewJobsGuarded(ctx, []*Job{job}, false, nil)
		So(err, ShouldBeNil)
		So(s.foldNow(), ShouldBeNil)

		file, off := s.w.Durable()
		before := historyPos{file: file, off: uint64(off)} //nolint:gosec // an offset

		hold.arm()

		archived := make(chan error, 1)

		go func() { archived <- archiveJobsInStore(s, histLiveCostCompleted([]*Job{job})) }()

		hold.awaitEntered()
		So(pollUntilFor(logSyncHoldWait, func() bool {
			file, off = s.w.Durable()

			return historyPos{file: file, off: uint64(off)}.after(before) //nolint:gosec // an offset
		}), ShouldBeTrue)

		var (
			readOnce, commitOnce, searchedOnce sync.Once
			unresolved, searchedOK             bool
			archiveErr                         error
		)

		searched, proceed, counted := make(chan struct{}), make(chan struct{}), make(chan histHeldCount, 1)

		searchedHook := func() {
			searchedOnce.Do(func() {
				close(searched)
				<-proceed
			})
		}

		read := func() {
			readOnce.Do(func() {
				hold.Release()

				archiveErr = <-archived
				unresolved = histKeyUnresolved(s, job)
			})
		}

		commit := func() {
			commitOnce.Do(func() {
				logHistSearchedHook.Store(&searchedHook)

				go func() {
					n, errc := histStatusCount(s, rga)
					counted <- histHeldCount{n: n, err: errc}
				}()

				searchedOK = histAwait(searched)
			})
		}

		logFoldReadHook.Store(&read)
		logHistCommitHook.Store(&commit)

		So(s.foldNow(), ShouldBeNil)
		So(archiveErr, ShouldBeNil)
		So(unresolved, ShouldBeTrue)
		So(searchedOK, ShouldBeTrue)

		s.state.pending.mu.RLock()
		_, tracked := s.state.pending.keys[logKeyOf(job)]
		s.state.pending.mu.RUnlock()

		So(tracked, ShouldBeFalse)

		_, err = s.storeNewJobsGuarded(ctx, []*Job{testDBJob(job.Cmd, rga)}, false, nil)
		So(err, ShouldBeNil)
		So(histKeyUnresolved(s, job), ShouldBeTrue)

		close(proceed)

		got := histAwaitCount(counted)
		So(got.finished, ShouldBeTrue)
		So(got.err, ShouldBeNil)
		So(got.n, ShouldEqual, 1)
		So(histKeyUnresolved(s, job), ShouldBeTrue)
		So(histPendingDisagree(s), ShouldBeEmpty)
	})
}

func TestHistoryCountOfAKeyTwoCommitsTouch(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	for name, count := range histCountKinds() {
		Convey("Given a queued job of rga whose rglookup history has folded, archived once a fold has read its "+
			"chunk, so unresolved; "+name+" made once that fold's commit has changed the open segment, before "+
			"it changes the store's pending keys, during which, once it has settled, that commit goes on and the "+
			"job is archived again and folded, answers as the walk did when it settled", t, func() {
			hold := newAppendedHold()

			pauseLogFolder()

			s := openLogStoreIn(ctx, t.TempDir())

			Reset(func() {
				logFoldReadHook.Store(nil)
				logHistCommitHook.Store(nil)
				logHistCountHook.Store(nil)
				So(s.close(ctx), ShouldBeNil)
			})

			rga := histCountsRepGroups[0]
			job := testDBJob("echo two commits", rga)
			_, err := s.storeNewJobsGuarded(ctx, []*Job{job}, false, nil)
			So(err, ShouldBeNil)
			So(s.foldNow(), ShouldBeNil)

			file, off := s.w.Durable()
			before := historyPos{file: file, off: uint64(off)} //nolint:gosec // an offset

			hold.arm()

			archived := make(chan error, 1)

			go func() { archived <- archiveJobsInStore(s, histLiveCostCompleted([]*Job{job})) }()

			hold.awaitEntered()
			So(pollUntilFor(logSyncHoldWait, func() bool {
				file, off = s.w.Durable()

				return historyPos{file: file, off: uint64(off)}.after(before) //nolint:gosec // an offset
			}), ShouldBeTrue)

			var (
				readOnce, commitOnce, countOnce sync.Once
				unresolved, heldOK              bool
				archiveErr                      error
			)

			held, proceed, counted := make(chan struct{}), make(chan struct{}), make(chan histHeldCount, 1)

			countHook := func() {
				countOnce.Do(func() {
					close(held)
					<-proceed
				})
			}

			read := func() {
				readOnce.Do(func() {
					hold.Release()

					archiveErr = <-archived
					unresolved = histKeyUnresolved(s, job)
				})
			}

			commit := func() {
				commitOnce.Do(func() {
					logHistCountHook.Store(&countHook)

					go func() {
						n, errc := count(s, rga)
						counted <- histHeldCount{n: n, err: errc}
					}()

					heldOK = histAwait(held)
				})
			}

			logFoldReadHook.Store(&read)
			logHistCommitHook.Store(&commit)

			So(s.foldNow(), ShouldBeNil)
			So(archiveErr, ShouldBeNil)
			So(unresolved, ShouldBeTrue)
			So(heldOK, ShouldBeTrue)

			logFoldReadHook.Store(nil)
			logHistCommitHook.Store(nil)

			job.EndTime = job.EndTime.Add(time.Minute)
			So(archiveJobsInStore(s, []*Job{job}), ShouldBeNil)
			So(s.foldNow(), ShouldBeNil)

			close(proceed)

			got := histAwaitCount(counted)
			So(got.finished, ShouldBeTrue)
			So(got.err, ShouldBeNil)
			So(got.n, ShouldEqual, 1)

			want, err := walkCompleteCount(s, rga)
			So(err, ShouldBeNil)
			So(want, ShouldEqual, 1)
			So(histPendingDisagree(s), ShouldBeEmpty)
		})
	}
}

func TestHistoryCountSearchesAsACommitApplies(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	for name, count := range histCountKinds() {
		Convey("Given a queued job of rga whose rglookup history has folded, archived once a fold has read its "+
			"chunk, so unresolved; "+name+" that has settled, let go to search the segments once that fold's "+
			"commit has changed the open segment, before the commit goes on, answers as the walk does", t,
			func() {
				hold := newAppendedHold()

				pauseLogFolder()

				s := openLogStoreIn(ctx, t.TempDir())

				Reset(func() {
					logFoldReadHook.Store(nil)
					logHistApplyHook.Store(nil)
					logHistCountHook.Store(nil)
					So(s.close(ctx), ShouldBeNil)
				})

				rga := histCountsRepGroups[0]
				job := testDBJob("echo searched as applied", rga)
				_, err := s.storeNewJobsGuarded(ctx, []*Job{job}, false, nil)
				So(err, ShouldBeNil)
				So(s.foldNow(), ShouldBeNil)

				file, off := s.w.Durable()
				before := historyPos{file: file, off: uint64(off)} //nolint:gosec // an offset

				hold.arm()

				archived := make(chan error, 1)

				go func() { archived <- archiveJobsInStore(s, histLiveCostCompleted([]*Job{job})) }()

				hold.awaitEntered()
				So(pollUntilFor(logSyncHoldWait, func() bool {
					file, off = s.w.Durable()

					return historyPos{file: file, off: uint64(off)}.after(before) //nolint:gosec // an offset
				}), ShouldBeTrue)

				var (
					readOnce, applyOnce, countOnce sync.Once
					unresolved, heldOK             bool
					archiveErr, walkErr            error
					want                           int
					got                            histHeldCount
				)

				held, proceed, counted := make(chan struct{}), make(chan struct{}), make(chan histHeldCount, 1)

				countHook := func() {
					countOnce.Do(func() {
						close(held)
						<-proceed
					})
				}

				read := func() {
					readOnce.Do(func() {
						hold.Release()

						if archiveErr = <-archived; archiveErr != nil {
							return
						}

						unresolved = histKeyUnresolved(s, job)

						logHistCountHook.Store(&countHook)

						go func() {
							n, errc := count(s, rga)
							counted <- histHeldCount{n: n, err: errc}
						}()

						heldOK = histAwait(held)
					})
				}

				apply := func() {
					applyOnce.Do(func() {
						want, walkErr = walkCompleteCount(s, rga)

						close(proceed)

						got = histAwaitCount(counted)
					})
				}

				logFoldReadHook.Store(&read)
				logHistApplyHook.Store(&apply)

				So(s.foldNow(), ShouldBeNil)

				So(archiveErr, ShouldBeNil)
				So(unresolved, ShouldBeTrue)
				So(heldOK, ShouldBeTrue)
				So(walkErr, ShouldBeNil)
				So(want, ShouldEqual, 1)
				So(got.finished, ShouldBeTrue)
				So(got.err, ShouldBeNil)
				So(got.n, ShouldEqual, want)
				So(histPendingDisagree(s), ShouldBeEmpty)
			})
	}
}

// histQueryHeldInItsSelection checks that a limit 1 query of histRaceRepGroup
// held in its selection watches nothing while resume lets s's folder fold its
// backlog, and counts want.
func histQueryHeldInItsSelection(s *logStore, resume func(), want int) {
	held, release := histHoldOnce(&logHistSelectHook)

	done := make(chan histHeldCount, 1)

	go func() {
		n, errc := histLimitOneCount(s, histRaceRepGroup)
		done <- histHeldCount{n: n, err: errc}
	}()

	So(histAwait(held), ShouldBeTrue)
	So(s.state.pending.watching.Load(), ShouldEqual, 0)

	resume()
	So(s.foldNow(), ShouldBeNil)
	So(s.state.pending.watching.Load(), ShouldEqual, 0)

	close(release)

	got := histAwaitCount(done)
	So(got.finished, ShouldBeTrue)
	So(got.err, ShouldBeNil)
	So(got.n, ShouldEqual, want)
	So(histWatches(s), ShouldEqual, 0)
}

// histHoldOnce makes hook, the first time it is called, close held and wait
// for release to be closed.
func histHoldOnce(hook *atomic.Pointer[func()]) (held, release chan struct{}) {
	var once sync.Once

	held, release = make(chan struct{}), make(chan struct{})
	fn := func() {
		once.Do(func() {
			close(held)
			<-release
		})
	}
	hook.Store(&fn)

	return held, release
}

// histWatches returns how many watches s's histPending holds, of counts
// that have not ended.
func histWatches(s *logStore) int {
	p := s.state.pending

	p.watchMu.Lock()
	defer p.watchMu.Unlock()

	return len(p.watches)
}

// histCountHeldInItsGathering checks that a status count of histRaceRepGroup
// held as it gathers its keys holds no more than its own 300 keys while resume
// lets s's folder fold its backlog, and counts want.
func histCountHeldInItsGathering(s *logStore, resume func(), want int) {
	held, release := histHoldOnce(&logHistCountBatchHook)

	done := make(chan histHeldCount, 1)

	go func() {
		n, errc := histStatusCount(s, histRaceRepGroup)
		done <- histHeldCount{n: n, err: errc}
	}()

	So(histAwait(held), ShouldBeTrue)
	So(s.state.pending.watching.Load(), ShouldEqual, 1)

	resume()
	So(s.foldNow(), ShouldBeNil)
	So(s.state.pending.watching.Load(), ShouldEqual, 1)
	So(histWatchedKeys(s), ShouldBeLessThanOrEqualTo, 300)

	close(release)

	got := histAwaitCount(done)
	So(got.finished, ShouldBeTrue)
	So(got.err, ShouldBeNil)
	So(got.n, ShouldEqual, want)
	So(s.state.pending.watching.Load(), ShouldEqual, 0)
	So(histWatches(s), ShouldEqual, 0)
}

// histWatchedKeys returns how many keys s's counts' watches hold.
func histWatchedKeys(s *logStore) int {
	p := s.state.pending

	p.watchMu.Lock()
	defer p.watchMu.Unlock()

	var n int

	for w := range p.watches {
		n += len(w.retake) + len(w.rewound) + len(w.unset)
	}

	return n
}

// histStepStorm steps a fold a chunk at a time from a count's seams (see
// TestHistoryCountsDuringAStepStormAgreeWithWalk), counting what it did.
type histStepStorm struct {
	counts, wrong, commitsDuring, opsDuring atomic.Int64
}

// unhook stores nil in each of the seams.
func (st *histStepStorm) unhook() {
	for _, hp := range histStormSeams() {
		hp.Store(nil)
	}
}

// step folds h's backlog a record a chunk, held at each chunk's read, while
// counting each of histCountsRepGroups once, from this goroutine, whose seams
// each may let the fold commit one more chunk and one of which may make one
// operation, returning how each count differed from the walk both before and
// after it.
func (st *histStepStorm) step(h *histCountsHistory, at string) []string {
	logFoldChunkRecords.Store(1)

	var commits atomic.Int64

	counted := func() { commits.Add(1) }
	logHistCommitHook.Store(&counted)

	steps, release := make(chan struct{}), make(chan struct{})
	read := func() {
		select {
		case <-steps:
		case <-release:
		}
	}
	logFoldReadHook.Store(&read)

	done := make(chan error, 1)

	var foldDone atomic.Bool

	go func() {
		err := h.s.foldNow()

		foldDone.Store(true)

		done <- err
	}()

	stepOne := func() {
		c := commits.Load()

		for !foldDone.Load() && commits.Load() == c {
			select {
			case steps <- struct{}{}:
			case <-time.After(50 * time.Millisecond):
			}
		}
	}

	var diffs []string

	for _, rg := range histCountsRepGroups {
		diffs = append(diffs, st.count(h, rg, at, &commits, stepOne)...)
	}

	close(release)

	if err := <-done; err != nil {
		diffs = append(diffs, fmt.Sprintf("%s: fold: %v", at, err))
	}

	logFoldReadHook.Store(nil)
	logHistCommitHook.Store(nil)
	logFoldChunkRecords.Store(0)

	return diffs
}

// count counts rg once, its seams each maybe stepping the fold, one maybe
// making one operation, returning how it differed from the walk before and
// after, if it did.
func (st *histStepStorm) count(h *histCountsHistory, rg, at string, commits *atomic.Int64,
	stepOne func(),
) []string {
	before, err := histSeamAnswers(h.s, rg, true)
	if err != nil {
		return []string{fmt.Sprintf("%s %s: walk before: %v", at, rg, err)}
	}

	wantOp := h.rng.IntN(3) == 0

	var (
		opDone, inOp bool
		did          string
		opErr        error
	)

	me := histGoroutineID()

	// the folder's resolve and an operation's add call some seams too: only
	// the count's own calls, outside its operation, step, and only those read
	// inOp, which the count's goroutine alone writes.
	hook := func() {
		if histGoroutineID() != me || inOp {
			return
		}

		if h.rng.IntN(2) == 0 {
			c := commits.Load()

			stepOne()

			st.commitsDuring.Add(commits.Load() - c)
		}

		if wantOp && !opDone && h.rng.IntN(4) == 0 {
			opDone, inOp = true, true

			st.opsDuring.Add(1)

			did, opErr = h.histSeamOne(h.rng.IntN(histSeamKinds))
			inOp = false
		}
	}

	for _, hp := range histStormSeams() {
		hp.Store(&hook)
	}

	got, errg := histSeamAnswers(h.s, rg, false)

	st.unhook()
	st.counts.Add(1)

	after, err := histSeamAnswers(h.s, rg, true)
	if err != nil {
		return []string{fmt.Sprintf("%s %s: walk after: %v", at, rg, err)}
	}

	if opErr != nil || errg != nil || !histSeamBetween(got, before, after) {
		st.wrong.Add(1)

		return []string{fmt.Sprintf("%s %s with %q (%v): got %v (%v), walk before %v, after %v", at, rg, did,
			opErr, got, errg, before, after)}
	}

	return nil
}

// histGoroutineID returns the calling goroutine's id, from its stack's first
// line.
func histGoroutineID() uint64 {
	b := make([]byte, 64)
	b = bytes.TrimPrefix(b[:runtime.Stack(b, false)], []byte("goroutine "))

	if i := bytes.IndexByte(b, ' '); i > 0 {
		b = b[:i]
	}

	id, err := strconv.ParseUint(string(b), 10, 64)
	if err != nil {
		return 0
	}

	return id
}

// histStormSeams are the hooks a step storm's counts step at.
func histStormSeams() []*atomic.Pointer[func()] {
	return []*atomic.Pointer[func()]{&logHistWatchHook, &logHistCountBatchHook, &logHistOpenBatchHook,
		&logViewHistoryHook, &logHistCountHook}
}

func TestHistoryCountsDuringAFoldStormAreExact(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()
	seeds, steps := histStormSize("WR_HIST_STORM_SEEDS", 3), histStormSize("WR_HIST_STORM_STEPS", 20)

	var counts, wrong, folds atomic.Int64

	for seed, batch := range histStormRuns(seeds) {
		Convey(fmt.Sprintf("Given generated history %d, %d keys a batch, counts and limit queries of every rep "+
			"group looping in 3 goroutines while a fold of a backlog of operations commits a few records a chunk "+
			"each equal the walk, which a fold does not change", seed, batch), t, func() {
			histUseBatch(batch)
			pauseLogFolder()

			h := newHistCountsHistory(ctx, t, 61000+seed)

			Reset(func() { logFoldChunkRecords.Store(0) })

			var diffs []string

			for i := range steps {
				So(h.step(), ShouldBeNil)

				if i%2 == 1 {
					continue
				}

				So(histStormBacklog(h, 5+h.rng.IntN(60)), ShouldBeNil)

				want, err := histStormAnswers(h.s, true)
				So(err, ShouldBeNil)

				logFoldChunkRecords.Store(int64(1 + h.rng.IntN(3)))

				diffs = append(diffs, histFoldStormStep(h.s, want, fmt.Sprintf("seed %d step %d", seed, i),
					&counts, &wrong)...)

				logFoldChunkRecords.Store(0)
				folds.Add(1)

				after, err := histStormAnswers(h.s, true)
				So(err, ShouldBeNil)
				So(after, ShouldResemble, want)

				diffs = append(diffs, histPendingDisagree(h.s)...)
				diffs = append(diffs, histCountsDisagree(h.s, fmt.Sprintf("seed %d step %d", seed, i))...)

				if len(diffs) > 10 {
					break
				}
			}

			So(diffs, ShouldBeEmpty)
		})
	}

	t.Logf("HISTSTORM FOLD counts %d wrong %d folds %d put backs %d", counts.Load(), wrong.Load(), folds.Load(),
		histCountsPutBacks.Load())
}

// histStormSize returns the size env names, else def.
func histStormSize(env string, def int) int {
	if n, err := strconv.Atoi(os.Getenv(env)); err == nil && n > 0 {
		return n
	}

	return def
}

// histStormRuns returns, by seed, the keys a batch a storm of n seeds runs
// each at: each seed at each of histStormBatches.
func histStormRuns(n int) map[uint64]int64 {
	batches := histStormBatches()
	runs := make(map[uint64]int64, n*len(batches))

	for i, batch := range batches {
		for seed := range n {
			runs[uint64(i*n+seed)] = batch //nolint:gosec // a small count
		}
	}

	return runs
}

// histStormBatches returns the keys a batch the storms run at:
// histPendingBatch and 1, which makes far more likely the interleavings each
// end of a hold of the store's locks allows, or the one WR_HIST_STORM_BATCH
// names.
func histStormBatches() []int64 {
	if n := histStormSize("WR_HIST_STORM_BATCH", 0); n > 0 {
		return []int64{int64(n)}
	}

	return []int64{histPendingBatch, 1}
}

// histUseBatch makes histBatch return batch until the Convey ends.
func histUseBatch(batch int64) {
	histPendingBatchOverride.Store(batch)
	Reset(func() { histPendingBatchOverride.Store(0) })
}

// histStormBacklog makes n unfolded single-key operations of h's history.
func histStormBacklog(h *histCountsHistory, n int) error {
	for range n {
		var err error

		switch k := h.rng.IntN(histSeamKinds + 4); {
		case k < histSeamKinds:
			_, err = h.histSeamOne(k)
		case k < histSeamKinds+2:
			_, err = h.histSeamArchive()
		default:
			err = h.add()
		}

		if err != nil {
			return err
		}
	}

	return nil
}

// histStormAnswers is histSeamAnswers of each of histCountsRepGroups.
func histStormAnswers(s *logStore, walk bool) (map[string][]string, error) {
	out := make(map[string][]string)

	for _, rg := range histCountsRepGroups {
		a, err := histSeamAnswers(s, rg, walk)
		if err != nil {
			return nil, err
		}

		out[rg] = a
	}

	return out, nil
}

// histFoldStormStep folds s's backlog while 3 goroutines count each of
// histCountsRepGroups in turn, returning how each count differed from want,
// the walk's, counting them in counts and those that differed in wrong.
func histFoldStormStep(s *logStore, want map[string][]string, at string, counts, wrong *atomic.Int64) []string {
	done := make(chan error, 1)

	go func() { done <- s.foldNow() }()

	var (
		wg    sync.WaitGroup
		stop  atomic.Bool
		mu    sync.Mutex
		diffs []string
	)

	for g := range 3 {
		wg.Go(func() {
			for j := 0; !stop.Load(); j++ {
				rg := histCountsRepGroups[(g+j)%len(histCountsRepGroups)]

				got, err := histSeamAnswers(s, rg, false)

				counts.Add(1)

				if err != nil || fmt.Sprint(got) != fmt.Sprint(want[rg]) {
					wrong.Add(1)
					mu.Lock()

					diffs = append(diffs, fmt.Sprintf("%s %s: got %v (%v), walk %v", at, rg, got, err, want[rg]))
					mu.Unlock()
				}
			}
		})
	}

	err := <-done

	stop.Store(true)
	wg.Wait()

	if err != nil {
		diffs = append(diffs, fmt.Sprintf("%s: fold: %v", at, err))
	}

	return diffs
}

func TestHistoryCountsDuringAStepStormAgreeWithWalk(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()
	seeds, steps := histStormSize("WR_HIST_STORM_SEEDS", 3), histStormSize("WR_HIST_STORM_STEPS", 12)

	st := &histStepStorm{}

	for seed, batch := range histStormRuns(seeds) {
		Convey(fmt.Sprintf("Given generated history %d, %d keys a batch, each count and limit query whose seams "+
			"each may let a fold held a record a chunk commit one more chunk, and one of which may make one "+
			"operation, answers as the walk before or after it", seed, batch), t, func() {
			histUseBatch(batch)
			pauseLogFolder()

			h := newHistCountsHistory(ctx, t, 71000+seed)

			Reset(func() {
				logFoldChunkRecords.Store(0)
				logFoldReadHook.Store(nil)
				logHistCommitHook.Store(nil)
				st.unhook()
			})

			var diffs []string

			for i := range steps {
				So(h.step(), ShouldBeNil)
				So(histStormBacklog(h, 5+h.rng.IntN(40)), ShouldBeNil)

				diffs = append(diffs, st.step(h, fmt.Sprintf("seed %d step %d", seed, i))...)
				diffs = append(diffs, histPendingDisagree(h.s)...)
				diffs = append(diffs, histCountsDisagree(h.s, fmt.Sprintf("seed %d step %d", seed, i))...)

				if len(diffs) > 10 {
					break
				}
			}

			So(diffs, ShouldBeEmpty)
		})
	}

	t.Logf("HISTSTORM STEP counts %d wrong %d commits during counts %d ops during counts %d put backs %d",
		st.counts.Load(), st.wrong.Load(), st.commitsDuring.Load(), st.opsDuring.Load(), histCountsPutBacks.Load())
}

func TestHistoryCountGathersKeysResolvedMeanwhile(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()
	start := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)

	for name, count := range histCountKinds() {
		Convey("Given 300 archived jobs of "+histRaceRepGroup+" resolved and 300 not, their rglookups folded, "+
			"their completions not; "+name+" during whose gathering of the unresolved keys, once it has taken "+
			"its resolved ones, they are resolved, counts all 600, as the walk does", t, func() {
			pauseLogFolder()

			s := openLogStoreIn(ctx, t.TempDir())

			Reset(func() {
				logHistCountBatchHook.Store(nil)
				So(s.close(ctx), ShouldBeNil)
			})

			jobs := histLiveCostJobs("echo resolved meanwhile", histRaceRepGroup, 600, start)
			_, err := s.storeNewJobsGuarded(ctx, jobs, false, nil)
			So(err, ShouldBeNil)
			So(s.foldNow(), ShouldBeNil)
			So(archiveJobsInStore(s, histLiveCostCompleted(jobs[:300])), ShouldBeNil)
			So(s.resolvePending(), ShouldBeNil)
			So(archiveJobsInStore(s, histLiveCostCompleted(jobs[300:])), ShouldBeNil)
			So(s.state.pending.unresolvedCount(), ShouldEqual, 300)

			want, err := walkCompleteCount(s, histRaceRepGroup)
			So(err, ShouldBeNil)
			So(want, ShouldEqual, 600)

			var (
				batches         int
				left            int
				resolveErr      error
				resolvedOnBatch bool
			)

			// the count takes the 300 resolved keys, then the unresolved
			// ones, letting go of its locks each 256: at the second, it has
			// taken 212 unresolved keys, and 88 are left to take.
			hook := func() {
				if batches++; batches != 2 {
					return
				}

				left = s.state.pending.unresolvedCount()
				resolveErr = s.resolvePending()
				resolvedOnBatch = s.state.pending.unresolvedCount() == 0
			}
			logHistCountBatchHook.Store(&hook)

			got, err := count(s, histRaceRepGroup)

			logHistCountBatchHook.Store(nil)

			So(err, ShouldBeNil)
			So(resolveErr, ShouldBeNil)
			So(left, ShouldEqual, 300)
			So(resolvedOnBatch, ShouldBeTrue)
			So(got, ShouldEqual, want)
		})
	}
}

// histCountOfAJobArchivedAgain is TestHistoryCountOfAJobArchivedAgainDuringIt
// of count, folding the first completion before the job is archived again if
// foldFirst.
func histCountOfAJobArchivedAgain(t *testing.T, name string, count func(*logStore, string) (int, error),
	foldFirst bool,
) {
	t.Helper()

	ctx := context.Background()

	Convey("Given a job of rga archived, its completion unfolded; "+name+": a count during which, once it "+
		"has read the job's overlay entry, the job is archived again and its completions folded, counts it "+
		"once, as the walk does throughout", t, func() {
		pauseLogFolder()

		s := openLogStoreIn(ctx, t.TempDir())

		Reset(func() {
			logViewHistoryHook.Store(nil)
			So(s.close(ctx), ShouldBeNil)
		})

		rga := histCountsRepGroups[0]
		job := testDBJob("echo archived twice", rga)
		_, err := s.storeNewJobsGuarded(ctx, []*Job{job}, false, nil)
		So(err, ShouldBeNil)
		So(s.foldNow(), ShouldBeNil)
		So(archiveJobsInStore(s, histLiveCostCompleted([]*Job{job})), ShouldBeNil)

		before, err := walkCompleteCount(s, rga)
		So(err, ShouldBeNil)
		So(before, ShouldEqual, 1)

		var (
			armed atomic.Bool
			fired bool
			opErr error
		)

		hook := func() {
			if !armed.CompareAndSwap(true, false) {
				return
			}

			fired = true

			if foldFirst {
				if opErr = s.foldNow(); opErr != nil {
					return
				}
			}

			job.EndTime = job.EndTime.Add(time.Minute)

			if opErr = archiveJobsInStore(s, []*Job{job}); opErr != nil {
				return
			}

			opErr = s.foldNow()
		}

		logViewHistoryHook.Store(&hook)
		armed.Store(true)

		got, errc := count(s, rga)

		logViewHistoryHook.Store(nil)

		after, err := walkCompleteCount(s, rga)
		So(err, ShouldBeNil)

		So(fired, ShouldBeTrue)
		So(opErr, ShouldBeNil)
		So(errc, ShouldBeNil)
		So(after, ShouldEqual, 1)
		So(got, ShouldEqual, after)
	})
}

// histArchiveThenCount adds and archives a job of rg running cmd in s, then
// returns a status count and a limit 1 query's count of rg.
func histArchiveThenCount(ctx context.Context, s *logStore, rg, cmd string) ([]int, error) {
	job := testDBJob(cmd, rg)
	if _, err := s.storeNewJobsGuarded(ctx, []*Job{job}, false, nil); err != nil {
		return nil, err
	}

	if err := archiveJobsInStore(s, histLiveCostCompleted([]*Job{job})); err != nil {
		return nil, err
	}

	got := make([]int, 2)

	for k, count := range []func(*logStore, string) (int, error){histStatusCount, histLimitOneCount} {
		c, err := count(s, rg)
		if err != nil {
			return got, err
		}

		got[k] = c
	}

	return got, nil
}

func TestHistoryCountWatchHoldsNoCommits(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()
	start := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)

	const backlog = 5000

	Convey("Given "+histRaceRepGroup+" with 300 archived jobs resolved, its completions not folded, and a "+
		"resolved backlog of 5,000 archived jobs of another rep group", t, func() {
		resume := pauseLogFolder()

		s := openLogStoreIn(ctx, t.TempDir())

		Reset(func() {
			logHistSelectHook.Store(nil)
			logHistCountBatchHook.Store(nil)
			logFoldChunkRecords.Store(0)
			So(s.close(ctx), ShouldBeNil)
		})

		So(histRaceArchive(ctx, s, "echo held", 300, false, start), ShouldBeNil)

		jobs := histLiveCostJobs("echo watched backlog", "logmem", backlog, start)
		_, err := s.storeNewJobsGuarded(ctx, jobs, false, nil)
		So(err, ShouldBeNil)
		So(archiveJobsInStore(s, histLiveCostCompleted(jobs)), ShouldBeNil)
		So(s.resolvePending(), ShouldBeNil)

		want, err := walkCompleteCount(s, histRaceRepGroup)
		So(err, ShouldBeNil)
		So(want, ShouldEqual, 300)

		logFoldChunkRecords.Store(100)

		Convey("a limit 1 query held in its selection, once its counts are done, watches nothing while the "+
			"backlog folds in many commits", func() {
			histQueryHeldInItsSelection(s, resume, want)
		})

		Convey("with 10 more archived jobs of "+histRaceRepGroup+" not resolved, a limit 1 query held in its "+
			"selection, once its counts, which search the segments for them, are done, watches nothing while "+
			"the backlog folds in many commits", func() {
			more := histLiveCostJobs("echo held unresolved", histRaceRepGroup, 10, start)
			_, err = s.storeNewJobsGuarded(ctx, more, false, nil)
			So(err, ShouldBeNil)
			So(archiveJobsInStore(s, histLiveCostCompleted(more)), ShouldBeNil)
			So(s.state.pending.unresolvedCount(), ShouldBeGreaterThanOrEqualTo, 10)

			histQueryHeldInItsSelection(s, resume, want+10)
		})

		Convey("a status count held as it gathers its keys holds no more than its own 300 keys, which the "+
			"fold touches too, not the backlog's, nor a record of each commit, and answers as the walk does",
			func() {
				histCountHeldInItsGathering(s, resume, want)
			})
	})
}

func TestHistoryCountOfAJobArchivedAgainDuringIt(t *testing.T) {
	if runnermode || servermode {
		return
	}

	for _, c := range []struct {
		name      string
		foldFirst bool
	}{
		{"both completions folded in one commit", false},
		{"each completion folded in a commit of its own", true},
	} {
		for name, count := range histCountKinds() {
			histCountOfAJobArchivedAgain(t, name+", "+c.name, count, c.foldFirst)
		}
	}
}

func TestHistoryArchiveThenCountLoopIsExact(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()
	n, loops := histStormSize("WR_HIST_STORM_LOOP", 300), 4

	for _, batch := range histStormBatches() {
		histArchiveThenCountLoop(ctx, t, n, loops, batch)
	}
}

// histArchiveThenCountLoop is TestHistoryArchiveThenCountLoopIsExact with
// batch keys a batch, n jobs in each of loops goroutines.
func histArchiveThenCountLoop(ctx context.Context, t *testing.T, n, loops int, batch int64) {
	t.Helper()

	Convey(fmt.Sprintf("Given folds back to back, %d keys a batch, 4 goroutines each archiving a job of its own "+
		"rep group, then counting it, and making a limit 1 query of it, each count and query counts every job "+
		"archived so far", batch), t, func() {
		histUseBatch(batch)

		s := openLogStoreIn(ctx, t.TempDir())

		var (
			stop          atomic.Bool
			folds, counts atomic.Int64
			mu            sync.Mutex
			wrong         []string
			wg, lw        sync.WaitGroup
		)

		wg.Go(func() {
			for !stop.Load() {
				if err := s.foldNow(); err == nil {
					folds.Add(1)
				}
			}
		})

		for l := range loops {
			lw.Go(func() {
				rg := fmt.Sprintf("loop%d", l)

				for i := range n {
					got, err := histArchiveThenCount(ctx, s, rg, fmt.Sprintf("echo loop %d %d", l, i))

					counts.Add(int64(len(got)))

					for k, c := range got {
						if err != nil || c != i+1 {
							mu.Lock()

							wrong = append(wrong, fmt.Sprintf("%s kind %d after %d archived: %d (%v)", rg, k, i+1, c,
								err))
							mu.Unlock()
						}
					}
				}
			})
		}

		lw.Wait()
		stop.Store(true)
		wg.Wait()

		t.Logf("HISTSTORM LOOP counts %d wrong %d folds %d", counts.Load(), len(wrong), folds.Load())

		So(s.close(ctx), ShouldBeNil)
		So(wrong, ShouldBeEmpty)
	})
}

func TestHistoryCountResolvesNoKeyACommitTouched(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a queued job of rga whose rglookup history has folded, archived; a count that has searched "+
		"the segments for it, during which history folds its completion, it is forgotten and added again, "+
		"leaves it unresolved, and the store's pending keys agree with history", t, func() {
		pauseLogFolder()

		s := openLogStoreIn(ctx, t.TempDir())

		Reset(func() {
			logHistSearchedHook.Store(nil)
			So(s.close(ctx), ShouldBeNil)
		})

		rga := histCountsRepGroups[0]
		job := testDBJob("echo searched then folded", rga)
		_, err := s.storeNewJobsGuarded(ctx, []*Job{job}, false, nil)
		So(err, ShouldBeNil)
		So(s.foldNow(), ShouldBeNil)
		So(archiveJobsInStore(s, histLiveCostCompleted([]*Job{job})), ShouldBeNil)
		So(histKeyUnresolved(s, job), ShouldBeTrue)

		var (
			once                    sync.Once
			opErr                   error
			forgotten, readdedUnres bool
		)

		hook := func() {
			once.Do(func() {
				if opErr = s.foldNow(); opErr != nil {
					return
				}

				s.state.pending.mu.RLock()
				_, tracked := s.state.pending.keys[logKeyOf(job)]
				s.state.pending.mu.RUnlock()

				forgotten = !tracked

				again := testDBJob(job.Cmd, rga)
				if _, opErr = s.storeNewJobsGuarded(ctx, []*Job{again}, false, nil); opErr != nil {
					return
				}

				readdedUnres = histKeyUnresolved(s, job)
			})
		}
		logHistSearchedHook.Store(&hook)

		got, err := histStatusCount(s, rga)

		logHistSearchedHook.Store(nil)

		So(err, ShouldBeNil)
		So(opErr, ShouldBeNil)
		So(got, ShouldEqual, 1)
		So(forgotten, ShouldBeTrue)
		So(readdedUnres, ShouldBeTrue)
		So(histKeyUnresolved(s, job), ShouldBeTrue)
		So(histPendingDisagree(s), ShouldBeEmpty)

		got, err = histStatusCount(s, rga)
		So(err, ShouldBeNil)

		want, err := walkCompleteCount(s, rga)
		So(err, ShouldBeNil)
		So(got, ShouldEqual, want)
		So(histPendingDisagree(s), ShouldBeEmpty)
	})
}
