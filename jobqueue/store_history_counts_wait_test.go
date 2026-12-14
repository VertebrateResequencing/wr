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

// This file checks that a count of a rep group's archived jobs never waits for
// a fold: the 2g.3 fix's third review (2026-12-13) found a count waited on
// foldMu, which a fold holds from its first chunk to its last, both to resolve
// many live keys with a history entry and for its last try, so that the first
// count after a reopen with a backlog of 1M jobs took 40s, growing with the
// backlog. It also checks that a count racing close fails with errDBClosed,
// now that it resolves those keys without foldMu, which close takes.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	. "github.com/smartystreets/goconvey/convey"
)

const (
	// histHeldReadds is how many of the completions in each of the held fold
	// test's two sealed segments it adds again, more than
	// histCountResolveMin, so that a count resolves them itself.
	histHeldReadds = 1100

	// histBacklogJobs is how many jobs the backlog fold test adds and
	// archives, one at a time, for a fold of a record a chunk to fold.
	histBacklogJobs = 20
)

// histLimitOneCount returns the count of s's repGroup a limit 1 query by class
// answers, summed over the classes.
func histLimitOneCount(s *logStore, repGroup string) (int, error) {
	page, err := s.retrieveOldestCompleteJobsByRepGroup(repGroup, histCountsQueries()[1])
	if err != nil {
		return 0, err
	}

	var n int
	for _, c := range page.counted {
		n += c
	}

	return n, nil
}

// histCountResult is the answer of a count or limit query and its error.
type histCountResult struct {
	n   int
	err error
}

// histCountBeforeRelease returns what count returns, run in another goroutine,
// and whether it returned within logSyncHoldWait, calling release then if not,
// so that a count waiting for what release lets go still returns.
func histCountBeforeRelease(release func(), count func() (int, error)) (histCountResult, bool) {
	done := make(chan histCountResult, 1)

	go func() {
		n, err := count()
		done <- histCountResult{n: n, err: err}
	}()

	select {
	case r := <-done:
		return r, true
	case <-time.After(logSyncHoldWait):
		release()

		return <-done, false
	}
}

func TestHistoryCountDuringAHeldFold(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey(fmt.Sprintf("Given rep group %s with %d completions in each of 2 sealed segments, a fold held once it "+
		"has read its chunk, and %d of the completions added again since its round resolved live keys",
		histGrowRepGroup, histHeldReadds, histHeldReadds), t, func() {
		pauseLogFolder()

		s := openLogStoreIn(ctx, t.TempDir())

		// letGo lets the fold the test holds go on, so that close, which waits
		// for it, closes the store if the test fails while it is held.
		var letGo func()

		Reset(func() {
			if letGo != nil {
				letGo()
			}

			So(s.close(ctx), ShouldBeNil)
		})

		start := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)

		var grow []*Job

		for n := range 2 {
			jobs := histLiveCostJobs(fmt.Sprintf("echo held %d", n), histGrowRepGroup, histHeldReadds,
				start.Add(time.Duration(n)*time.Hour))

			_, err := s.storeNewJobsGuarded(ctx, jobs, false, nil)
			So(err, ShouldBeNil)
			So(archiveJobsInStore(s, histLiveCostCompleted(jobs)), ShouldBeNil)
			So(s.foldNow(), ShouldBeNil)
			So(s.sealNow(), ShouldBeNil)

			grow = append(grow, jobs...)
		}

		So(histRaceArchiveIn(ctx, s, "other", "echo held other", 1, false, start), ShouldBeNil)

		release, folded := holdFoldAtRead(s)
		letGo = release

		again := make([]*Job, 0, histHeldReadds)
		for _, job := range grow[:histHeldReadds] {
			again = append(again, testDBJob(job.Cmd, histGrowRepGroup))
		}

		_, err := s.storeNewJobsGuarded(ctx, again, false, nil)
		So(err, ShouldBeNil)
		So(s.state.pending.unresolvedCount(), ShouldBeGreaterThanOrEqualTo, histCountResolveMin)

		for name, count := range map[string]func(*logStore, string) (int, error){
			"a status count": histStatusCount, "a limit 1 query": histLimitOneCount,
		} {
			Convey(name+" finishes while the fold is held, counting the completions not added again", func() {
				got, finished := histCountBeforeRelease(release, func() (int, error) {
					return count(s, histGrowRepGroup)
				})

				release()

				So(<-folded, ShouldBeNil)
				So(finished, ShouldBeTrue)
				So(got.err, ShouldBeNil)
				So(got.n, ShouldEqual, histHeldReadds)

				want, err := walkCompleteCount(s, histGrowRepGroup)
				So(err, ShouldBeNil)
				So(got.n, ShouldEqual, want)
			})
		}
	})
}

// holdFoldAtRead starts a fold of s, held once it has read its first chunk,
// and returns, once it is held, a func that lets it go on, which may be called
// more than once, and the fold's error. The caller lets it go before it
// closes s.
func holdFoldAtRead(s *logStore) (func(), <-chan error) {
	entered, held := make(chan struct{}), make(chan struct{})

	var enter, release sync.Once

	hook := func() {
		enter.Do(func() {
			close(entered)
			<-held
		})
	}

	logFoldReadHook.Store(&hook)

	letGo := func() { release.Do(func() { close(held) }) }

	folded := make(chan error, 1)

	go func() { folded <- s.foldNow() }()

	Reset(func() { logFoldReadHook.Store(nil) })

	So(pollUntilFor(logSyncHoldWait, func() bool {
		select {
		case <-entered:
			return true
		default:
			return false
		}
	}), ShouldBeTrue)

	return letGo, folded
}

func TestHistoryCountDuringABacklogFold(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey(fmt.Sprintf("Given rep group %s with completions in a sealed segment and a backlog of %d more added "+
		"and archived one at a time, folded a record a chunk", histRaceRepGroup, histBacklogJobs), t, func() {
		pauseLogFolder()

		s := openLogStoreIn(ctx, t.TempDir())

		// letGo lets the fold the test holds go on, so that close, which waits
		// for it, closes the store if the test fails while it is held.
		var letGo func()

		Reset(func() {
			if letGo != nil {
				letGo()
			}

			So(s.close(ctx), ShouldBeNil)
		})

		start := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)

		So(histRaceArchive(ctx, s, "echo backlog sealed", 5, false, start), ShouldBeNil)
		So(s.foldNow(), ShouldBeNil)
		So(s.sealNow(), ShouldBeNil)

		for i := range histBacklogJobs {
			So(histRaceArchive(ctx, s, fmt.Sprintf("echo backlog %d", i), 1, false,
				start.Add(time.Duration(i+1)*time.Hour)), ShouldBeNil)
		}

		logFoldChunkRecords.Store(1)
		Reset(func() { logFoldChunkRecords.Store(0) })

		stepper := newHistFoldStepper()
		letGo = stepper.finish

		folded := make(chan error, 1)

		go func() { folded <- s.foldNow() }()

		live := s.state.pending

		var commits atomic.Int64

		counted := func() { commits.Add(1) }
		logHistCommitHook.Store(&counted)
		Reset(func() { logHistCommitHook.Store(nil) })

		for name, count := range map[string]func(*logStore, string) (int, error){
			"a status count": histStatusCount, "a limit 1 query": histLimitOneCount,
		} {
			Convey(name+" during which chunks' commits of its own backlog come, between its batches of keys and "+
				"after it has read them, is taken once, holding no commit off, counts as the walk does, and "+
				"returns with the fold still going", func() {
				var (
					tries, batches    int
					stepped, gateFree bool
					want              int
					walkErr           error
				)

				// step lets the fold commit one more chunk, and notes whether
				// the gate, which commits wait on, was free meanwhile
				step := func() bool {
					c := commits.Load()

					ok := stepper.step(func() bool { return commits.Load() > c })

					if live.gate.TryLock() {
						live.gate.Unlock()
					} else {
						ok = false
					}

					return ok
				}

				batch := func() {
					if batches++; batches == 1 {
						stepped = step()
					}
				}

				hook := func() {
					if tries++; tries == 1 {
						gateFree = step()
						want, walkErr = walkCompleteCount(s, histRaceRepGroup)
					}
				}

				logHistCountBatchHook.Store(&batch)
				logHistCountHook.Store(&hook)
				Reset(func() {
					logHistCountBatchHook.Store(nil)
					logHistCountHook.Store(nil)
				})

				got, finished := histCountBeforeRelease(stepper.finish, func() (int, error) {
					return count(s, histRaceRepGroup)
				})

				logHistCountBatchHook.Store(nil)
				logHistCountHook.Store(nil)

				So(finished, ShouldBeTrue)
				So(got.err, ShouldBeNil)
				So(stepped, ShouldBeTrue)
				So(gateFree, ShouldBeTrue)
				So(tries, ShouldEqual, 1)
				So(walkErr, ShouldBeNil)
				So(got.n, ShouldEqual, want)

				select {
				case err := <-folded:
					So(err, ShouldBeNil)
					So("the fold", ShouldEqual, "still going once the count returned")
				default:
				}

				stepper.finish()

				So(<-folded, ShouldBeNil)
				So(histCountsDisagree(s, "after the fold"), ShouldBeEmpty)
			})
		}
	})
}

// newHistFoldStepper returns a histFoldStepper set as logFoldReadHook, until
// the Convey block ends. The caller lets folds go on (see finish) before it
// closes the store.
func newHistFoldStepper() *histFoldStepper {
	f := &histFoldStepper{steps: make(chan struct{}), done: make(chan struct{})}

	hook := func() {
		f.reads.Add(1)

		select {
		case <-f.steps:
		case <-f.done:
		}
	}

	logFoldReadHook.Store(&hook)

	Reset(func() { logFoldReadHook.Store(nil) })

	return f
}

// histFoldStepper lets a fold read one chunk at a time (see step), counting
// the chunks it has read.
type histFoldStepper struct {
	steps chan struct{}
	reads atomic.Int64
	done  chan struct{}
	once  sync.Once
}

// finish lets every fold go on unheld from now on.
func (f *histFoldStepper) finish() {
	f.once.Do(func() { close(f.done) })
}

// step lets a fold held once it has read a chunk go on, and returns once
// until says so, letting it go on from each chunk it reads meanwhile, so that
// one of chunks of no history, which make no commit, never stops it; or false
// if no fold was held for logSyncHoldWait, or until said nothing for that
// long.
func (f *histFoldStepper) step(until func() bool) bool {
	deadline := time.After(logSyncHoldWait)

	for {
		select {
		case f.steps <- struct{}{}:
		case <-deadline:
			return false
		}

		reads := f.reads.Load()

		if !pollUntilFor(logSyncHoldWait, func() bool { return until() || f.reads.Load() > reads }) {
			return false
		}

		if until() {
			return true
		}
	}
}

func TestHistoryCountRacingCloseFailsClosed(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey(fmt.Sprintf("Given a store whose rep group %s has %d of its completions in 2 sealed segments added "+
		"again, which the folder has yet to resolve", histGrowRepGroup, histCountResolveMin), t, func() {
		pauseLogFolder()

		dir := t.TempDir()
		s := histLiveCostStoreIn(ctx, dir, 2*histCountResolveMin/histLiveCostPerSeg, 0, histGrowRepGroup)

		Reset(func() { So(s.close(ctx), ShouldBeNil) })

		again := make([]*Job, 0, histCountResolveMin)
		for i := range histCountResolveMin {
			again = append(again, testDBJob(fmt.Sprintf("echo live cost %d %d", i/histLiveCostPerSeg,
				i%histLiveCostPerSeg), histGrowRepGroup))
		}

		_, err := s.storeNewJobsGuarded(ctx, again, false, nil)
		So(err, ShouldBeNil)

		So(s.state.pending.unresolvedCount(), ShouldEqual, histCountResolveMin)

		Convey("a count that resolves them while the store closes, its history then unreadable, fails with "+
			"errDBClosed", func() {
			var (
				closed  bool
				readErr error
			)

			hook := func() {
				closed = s.close(ctx) == nil

				for _, seg := range s.segs().segs {
					if errr := os.Remove(histSegmentPath(dir, seg.n)); errr != nil {
						closed = false
					}
				}

				_, readErr = s.segs().foldedOf(s.state.pending.unresolvedKeys())
			}

			logHistResolveHook.Store(&hook)
			Reset(func() { logHistResolveHook.Store(nil) })

			_, err := histStatusCount(s, histGrowRepGroup)

			So(closed, ShouldBeTrue)
			So(readErr, ShouldNotBeNil)
			So(errors.Is(readErr, errDBClosed), ShouldBeFalse)
			So(err, ShouldEqual, errDBClosed)
		})
	})
}

// histStatusCount returns the status count of s's repGroup.
func histStatusCount(s *logStore, repGroup string) (int, error) {
	status, err := s.retrieveCompleteJobStatusByRepGroup(repGroup, false)
	if err != nil {
		return 0, err
	}

	return status.Counts[JobStateComplete], nil
}
