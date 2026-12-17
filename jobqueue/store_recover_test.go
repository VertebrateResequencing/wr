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

// Tests of the log store's recovery (spec C5).

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/VertebrateResequencing/wr/clog"
	"github.com/VertebrateResequencing/wr/internal"
	"github.com/VertebrateResequencing/wr/jobqueue/wal"
	"github.com/VertebrateResequencing/wr/limiter"
	"github.com/gofrs/uuid/v5"
	. "github.com/smartystreets/goconvey/convey"
)

// errRecoverRun is the error of a random operation that did not do what the
// server relies on.
var errRecoverRun = errors.New("random operation went wrong")

const (
	// recoverRandomOps is how many random operations C5 test 1 makes, and
	// recoverCheckpoints how many checkpoints it makes among them.
	recoverRandomOps   = 500
	recoverCheckpoints = 3

	// recoverRunChoices is how many envs, limit groups and limits (one of
	// them a removal) the random operations choose among.
	recoverRunChoices = 4

	// recoverMemoryJobs and recoverMemoryJobSize are C5 test 6's live jobs:
	// this many, each with a spec of about this many bytes.
	recoverMemoryJobs    = 100000
	recoverMemoryJobSize = 1024

	// recoverMemoryAddChunk is how many of those jobs one add stores.
	recoverMemoryAddChunk = 10000

	// recoverMemoryLimit is the most the store's own heap may grow by in
	// recovering them.
	recoverMemoryLimit = 40 << 20

	// recoverExtraBytes is how many bytes C5 test 4 puts past file 1's durable
	// end.
	recoverExtraBytes = 50
)

// recoverRun makes random operations on a log store, keeping each job live
// after them as the server would hold it, and the first error an operation got.
type recoverRun struct {
	ctx    context.Context //nolint:containedctx // the test's
	s      *logStore
	rng    *rand.Rand
	prefix string
	live   map[string]*Job
	added  int
	made   map[string]int
	err    error
}

// recoverOps are the operations step chooses from, by name.
//
//nolint:gochecknoglobals // a constant table
var recoverOps = map[string]func(r *recoverRun) bool{
	"reserves": (*recoverRun).reserve,
	"starts":   (*recoverRun).start,
	"archives": (*recoverRun).archive,
	"releases": (*recoverRun).release,
	"deletes":  (*recoverRun).remove,
	"modifies": (*recoverRun).modify,
	"kicks":    (*recoverRun).kick,
	"envs":     (*recoverRun).storeEnv,
	"limits":   (*recoverRun).storeLimit,
}

func TestLogStoreTornTail(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a closed log store whose last wal file has 10 garbage bytes appended", t, func() {
		logPath, logCtx := managerLogContext(t, ctx)
		s, dir := openTestLogStore(t, logCtx)

		job := testDBJob("echo torn", "torn")
		_, err := s.storeNewJobsGuarded(ctx, []*Job{job}, false, nil)
		So(err, ShouldBeNil)
		So(s.close(ctx), ShouldBeNil)

		files, err := walFileNumbers(dir)
		So(err, ShouldBeNil)

		last := wal.SegmentPath(dir, files[len(files)-1])
		info, err := os.Stat(last)
		So(err, ShouldBeNil)

		f, err := os.OpenFile(last, os.O_APPEND|os.O_WRONLY, 0)
		So(err, ShouldBeNil)
		_, err = f.WriteString("0123456789")
		So(err, ShouldBeNil)
		So(f.Close(), ShouldBeNil)

		Convey("it reopens with its jobs, the tail truncated and logged", func() {
			reopened := openLogStoreIn(logCtx, dir)

			Reset(func() { So(reopened.close(ctx), ShouldBeNil) })

			after, errs := os.Stat(last)
			So(errs, ShouldBeNil)
			So(after.Size(), ShouldEqual, info.Size())

			live, errl := reopened.checkIfLive(job.Key())
			So(errl, ShouldBeNil)
			So(live, ShouldBeTrue)

			lines := logLinesContaining(readLogFile(t, logPath), walTailTruncatedLogMsg)
			So(lines, ShouldHaveLength, 1)
			So(logLineValue(lines[0], "bytes"), ShouldEqual, "10")

			Convey("and a further reopen keeps every write", func() {
				more := testDBJob("echo torn more", "torn")
				_, err = reopened.storeNewJobsGuarded(ctx, []*Job{more}, false, nil)
				So(err, ShouldBeNil)

				again := reopenLogStore(ctx, reopened)
				So(inspectedCount(again, kindLive), ShouldEqual, 2)
			})
		})
	})
}

// TestLogStoreRecoverAbandonedTail covers spec C5 test 4: bytes past the
// durable end a later header gives an abandoned file, its failed batch's
// included, are truncated and not replayed.
func TestLogStoreRecoverAbandonedTail(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a log store holding job a, whose add of b fails its sync, then whose add of c succeeds", t, func() {
		var failing atomic.Bool

		Reset(wal.SetTestSyncHook(func(path string) error {
			if strings.HasSuffix(path, wal.SegmentExt) && failing.CompareAndSwap(true, false) {
				return syscall.EIO
			}

			return nil
		}))

		s, dir := openTestLogStore(t, ctx)

		a, b, c := testDBJob("echo abandoned a", "c5"), testDBJob("echo abandoned b", "c5"),
			testDBJob("echo abandoned c", "c5")

		_, err := s.storeNewJobsGuarded(ctx, []*Job{a}, false, nil)
		So(err, ShouldBeNil)

		file1 := wal.SegmentPath(dir, 1)
		info, err := os.Stat(file1)
		So(err, ShouldBeNil)

		failing.Store(true)

		_, err = s.storeNewJobsGuarded(ctx, []*Job{b}, false, nil)
		So(err, ShouldWrap, syscall.EIO)

		_, err = s.storeNewJobsGuarded(ctx, []*Job{c}, false, nil)
		So(err, ShouldBeNil)
		So(s.close(ctx), ShouldBeNil)

		prevFile, prevEnd, whole, err := s.walHeader(2)
		So(err, ShouldBeNil)
		So(whole, ShouldBeTrue)
		So(prevFile, ShouldEqual, 1)
		So(prevEnd, ShouldEqual, info.Size())

		f, err := os.OpenFile(file1, os.O_APPEND|os.O_WRONLY, 0)
		So(err, ShouldBeNil)
		_, err = f.Write(make([]byte, recoverExtraBytes))
		So(err, ShouldBeNil)
		So(f.Close(), ShouldBeNil)

		after, err := os.Stat(file1)
		So(err, ShouldBeNil)
		So(after.Size(), ShouldBeGreaterThanOrEqualTo, prevEnd+recoverExtraBytes)

		Convey("when 50 bytes are put past file 1's durable end, reopening truncates file 1 to it, keeps a "+
			"and c and does not replay b", func() {
			reopened := openLogStoreIn(ctx, dir)

			Reset(func() { So(reopened.close(ctx), ShouldBeNil) })

			truncated, errs := os.Stat(file1)
			So(errs, ShouldBeNil)
			So(truncated.Size(), ShouldEqual, prevEnd)

			for job, want := range map[*Job]bool{a: true, b: false, c: true} {
				live, errl := reopened.checkIfLive(job.Key())
				So(errl, ShouldBeNil)
				So(live, ShouldEqual, want)
			}
		})
	})
}

// TestLogStoreRecoverMemory covers spec C5 test 6: recovering 100,000 live
// 1KiB jobs grows the store's own heap by less than 40MB.
func TestLogStoreRecoverMemory(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a closed log store holding 100,000 live 1KiB jobs", t, func() {
		// The folder is paused so that no fold's working set is in flight when
		// the heap is measured: the measure is of the recovered state, here at
		// its largest, with none of its rglookups folded.
		pauseLogFolder()

		s, dir := openTestLogStore(t, ctx)

		pad := strings.Repeat("x", recoverMemoryJobSize)

		for chunk := range recoverMemoryJobs / recoverMemoryAddChunk {
			jobs := make([]*Job, recoverMemoryAddChunk)
			for i := range jobs {
				jobs[i] = testDBJob(fmt.Sprintf("echo %d %s", chunk*recoverMemoryAddChunk+i, pad), "c5memory")
			}

			_, err := s.storeNewJobsGuarded(ctx, jobs, false, nil)
			So(err, ShouldBeNil)
		}

		So(s.close(ctx), ShouldBeNil)

		Convey("recovering them grows the store's own heap by less than 40MB", func() {
			var reopened *logStore

			Reset(func() {
				if reopened != nil {
					So(reopened.close(ctx), ShouldBeNil)
				}
			})

			growth := dgmRetainedGrowth(func() any {
				reopened = openLogStoreIn(ctx, dir)

				jobs, _, err := reopened.recoverIncompleteJobs()
				So(err, ShouldBeNil)
				So(jobs, ShouldHaveLength, recoverMemoryJobs)

				return reopened
			})

			t.Logf("store heap growth recovering %d jobs: %d bytes", recoverMemoryJobs, growth)
			So(growth, ShouldBeLessThan, recoverMemoryLimit)
		})
	})
}

// TestLogStoreRecoverFailedBatch covers spec C5 test 7: an add, an archive and
// an exit whose shared batch fails leave no trace, in memory, after reopen or
// after the folder has run, which reads the abandoned file only up to its
// durable end, so folds neither the failed archive nor the exit's sample.
func TestLogStoreRecoverFailedBatch(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given live k2 running and k3 running after an earlier exit 1 with std x and y", t, func() {
		var (
			armed    atomic.Bool
			appended atomic.Int32
		)

		logAppendedHook = func() { appended.Add(1) }

		Reset(func() { logAppendedHook = nil })

		Reset(wal.SetTestSyncHook(func(path string) error {
			if !strings.HasSuffix(path, wal.SegmentExt) || !armed.CompareAndSwap(true, false) {
				return nil
			}

			if !pollUntilFor(logSyncHoldWait, func() bool { return appended.Load() >= 3 }) {
				return nil
			}

			return syscall.EIO
		}))

		s, _ := openTestLogStore(t, ctx)

		k1, k2, k3 := testDBJob("echo failed batch k1", "c5"), testDBJob("echo failed batch k2", "c5"),
			testDBJob("echo failed batch k3", "c5")

		_, err := s.storeNewJobsGuarded(ctx, []*Job{k2, k3}, false, nil)
		So(err, ShouldBeNil)

		for _, job := range []*Job{k2, k3} {
			job.State, job.Host, job.Pid, job.Attempts = JobStateRunning, "c5host", 1, 1
			So(s.updateJobRunStateDurable(job), ShouldBeNil)
		}

		k3.State, k3.Exited, k3.Exitcode = JobStateDelayed, true, 1
		So(s.updateJobAfterExitDurable(k3, []byte("x"), []byte("y"), false), ShouldBeNil)

		k3.State, k3.Exited, k3.Exitcode, k3.Attempts = JobStateRunning, false, 0, 2
		So(s.updateJobRunStateDurable(k3), ShouldBeNil)

		Convey("when an add of k1, the archive of k2 and k3's exit 1 with std o and e share a batch whose "+
			"sync fails, each returns an error and none has an effect, also after reopen", func() {
			appended.Store(0)
			armed.Store(true)

			k2.State, k2.Exited, k2.EndTime = JobStateComplete, true, time.Now()
			k3.State, k3.Exited, k3.Exitcode, k3.FailReason, k3.PeakRAM = JobStateDelayed, true, 1, FailReasonRAM, 500

			errs := make(chan error, 3)

			go func() {
				_, erra := s.storeNewJobsGuarded(ctx, []*Job{k1}, false, nil)
				errs <- erra
			}()

			go func() {
				_, erra := s.archiveCompletion(k2.Key(), k2)
				errs <- erra
			}()

			go func() {
				errs <- s.updateJobAfterExitDurable(k3, []byte("o"), []byte("e"), false)
			}()

			for range 3 {
				select {
				case erra := <-errs:
					So(erra, ShouldWrap, syscall.EIO)
				case <-time.After(logSyncHoldWait):
					So("a write never returned", ShouldBeEmpty)
				}
			}

			So(armed.Load(), ShouldBeFalse)

			assertUnchanged := func(st *logStore) {
				live, errl := st.checkIfLive(k2.Key())
				So(errl, ShouldBeNil)
				So(live, ShouldBeTrue)

				complete, errc := st.checkIfComplete(k2.Key())
				So(errc, ShouldBeNil)
				So(complete, ShouldBeFalse)

				byKeys, errk := st.retrieveCompleteJobsByKeys([]string{k2.Key()})
				So(errk, ShouldBeNil)
				So(byKeys, ShouldBeEmpty)
				So(inspectedCount(st, kindStat), ShouldEqual, 0)

				stdo, stde := st.retrieveJobStd(ctx, k3.Key())
				So(string(stdo), ShouldEqual, "x")
				So(string(stde), ShouldEqual, "y")
			}

			live, errl := s.checkIfLive(k1.Key())
			So(errl, ShouldBeNil)
			So(live, ShouldBeFalse)
			assertUnchanged(s)

			stored, err := s.storeNewJobsGuarded(ctx, []*Job{k1}, false, nil)
			So(err, ShouldBeNil)
			So(stored.jobsToQueue, ShouldHaveLength, 1)
			So(stored.jobsToQueue[0].Key(), ShouldEqual, k1.Key())

			live, errl = s.checkIfLive(k1.Key())
			So(errl, ShouldBeNil)
			So(live, ShouldBeTrue)

			foldOverlay(s)
			assertUnchanged(s)

			reopened := reopenLogStore(ctx, s)

			live, errl = reopened.checkIfLive(k1.Key())
			So(errl, ShouldBeNil)
			So(live, ShouldBeTrue)
			assertUnchanged(reopened)

			foldOverlay(reopened)
			assertUnchanged(reopened)
			assertUnchanged(reopenLogStore(ctx, reopened))
		})
	})
}

func TestLogStoreWALFromCutMidFileThenMissing(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a closed log store, its folder paused, whose checkpoint's walFrom is its last wal file and "+
		"holds two adds made after the checkpoint, the last of them torn", t, func() {
		pauseLogFolder()

		s, dir := openTestLogStore(t, ctx)

		_, err := s.storeNewJobsGuarded(ctx, testLogJobs("cut walFrom before", "cut", 3), false, nil)
		So(err, ShouldBeNil)
		So(s.checkpoint(), ShouldBeNil)

		walFrom := s.checkpointFrom()

		for i := range 2 {
			_, err = s.storeNewJobsGuarded(ctx, testLogJobs(fmt.Sprintf("cut walFrom after %d", i), "cut", 3),
				false, nil)
			So(err, ShouldBeNil)
		}

		So(s.close(ctx), ShouldBeNil)

		files, err := walFileNumbers(dir)
		So(err, ShouldBeNil)
		So(files[len(files)-1], ShouldEqual, walFrom)

		path := wal.SegmentPath(dir, walFrom)
		info, err := os.Stat(path)
		So(err, ShouldBeNil)
		So(os.Truncate(path, info.Size()-3), ShouldBeNil)

		Convey("an open that dies as soon as recovery has cut walFrom's torn tail, noting that cut mid-file, "+
			"then walFrom missing, makes the next open errStoreCorrupt, not an absent file a torn header "+
			"left", func() {
			died := func() error { return errRecoverRun }
			logWALTruncatedHook.Store(&died)
			Reset(func() { logWALTruncatedHook.Store(nil) })

			_, err = openLogStore(ctx, dir)
			So(err, ShouldWrap, errRecoverRun)

			logWALTruncatedHook.Store(nil)

			So(filepath.Join(dir, recoveryCutsFile), shouldExist)

			cut, errs := os.Stat(path)
			So(errs, ShouldBeNil)
			So(cut.Size(), ShouldBeBetween, int64(wal.FrameHeader+wal.HeaderLen), info.Size()-3)

			files, err = walFileNumbers(dir)
			So(err, ShouldBeNil)
			So(files[len(files)-1], ShouldEqual, walFrom)

			So(os.Remove(path), ShouldBeNil)

			broken, erro := openLogStore(ctx, dir)
			if broken != nil {
				Reset(func() { So(broken.close(ctx), ShouldBeNil) })
			}

			So(erro, ShouldWrap, errStoreCorrupt)
		})
	})
}

// TestLogStoreRecoverKeepsLiveAtItsCompletion checks that recovery keeps live a
// job whose complete record the log still holds with nothing after it, as an
// archive whose delete record a crash lost leaves, though history holds the
// completion: the complete record recovery applies clears the job's std at its
// seq, so the job's latest record is of the completion's seq, not before it,
// as is the case only for a job whose complete record damage cut too (see
// dropFoldedLive).
func TestLogStoreRecoverKeepsLiveAtItsCompletion(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a live job whose complete record, with no delete record after it, is folded into a sealed "+
		"segment", t, func() {
		pauseLogFolder()

		s, _ := openTestLogStore(t, ctx)
		job := testDBJob("echo kept live at its completion", "keptlive")

		_, err := s.storeNewJobsGuarded(ctx, []*Job{job}, false, nil)
		So(err, ShouldBeNil)

		job.State, job.Exited, job.StartTime, job.EndTime = JobStateComplete, true, segTestEnd, segTestEnd
		rs := newLogRunState(job)

		var f logFrames

		s.addState(&f, logRecComplete, mustLogKey(job), &rs)
		So(s.writeAndWait(&f), ShouldBeNil)
		foldOverlay(s)

		soLiveAndComplete := func(st *logStore) {
			live, errl := st.checkIfLive(job.Key())
			So(errl, ShouldBeNil)
			So(live, ShouldBeTrue)

			complete, errc := st.checkIfComplete(job.Key())
			So(errc, ShouldBeNil)
			So(complete, ShouldBeTrue)
		}

		Convey("a reopen keeps it live and complete, also after a checkpoint", func() {
			eachReopen(ctx, &s, soLiveAndComplete)

			So(s.checkpoint(), ShouldBeNil)
			eachReopen(ctx, &s, soLiveAndComplete)
		})
	})
}

// TestLogStoreRecoverKeepsOneForeignTmp proves a reopen keeps, and warns
// about, a single .tmp file no store writes.
func TestLogStoreRecoverKeepsOneForeignTmp(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a closed log store with only an x.tmp, which no store writes, as a .tmp file in its "+
		"directory, a reopen keeps it and warns that it did", t, func() {
		s, dir := openTestLogStore(t, ctx)
		So(s.close(ctx), ShouldBeNil)

		foreign := filepath.Join(dir, "x"+storeTmpExt)
		So(os.WriteFile(foreign, []byte("partial"), dbFilePermission), ShouldBeNil)

		capture := captureLogsAtLevel("warn")

		Reset(clog.ToDefault)

		reopened := openLogStoreIn(ctx, dir)

		Reset(func() { So(reopened.close(ctx), ShouldBeNil) })

		So(foreign, shouldExist)

		kept := logLinesContaining(capture.String(), storeForeignTmpKeptLogMsg)
		So(kept, ShouldHaveLength, 1)
		So(kept[0], ShouldContainSubstring, "x"+storeTmpExt)
	})
}

func TestLogStoreRecoverTmpFilesUnderGlobMetaDir(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("A log store opens in a directory whose path holds an unmatched [", t, func() {
		dir := filepath.Join(t.TempDir(), "a[b", "store")
		So(os.Mkdir(filepath.Dir(dir), logStoreDirPerm), ShouldBeNil)

		s, err := openLogStore(ctx, dir)
		So(err, ShouldBeNil)
		So(s.close(ctx), ShouldBeNil)
	})

	Convey("Given a closed log store in a directory whose path holds [x], with a checkpoint's .tmp and an "+
		"x.tmp in it, a reopen removes the first, keeps the other and warns that it did", t, func() {
		dir := filepath.Join(t.TempDir(), "a[x]", "store")
		So(os.Mkdir(filepath.Dir(dir), logStoreDirPerm), ShouldBeNil)
		So(openLogStoreIn(ctx, dir).close(ctx), ShouldBeNil)

		tmp := filepath.Join(dir, "00000009"+checkpointFileExt+storeTmpExt)
		foreign := filepath.Join(dir, "x"+storeTmpExt)

		for _, path := range []string{tmp, foreign} {
			So(os.WriteFile(path, []byte("partial"), dbFilePermission), ShouldBeNil)
		}

		capture := captureLogsAtLevel("warn")

		Reset(clog.ToDefault)

		reopened := openLogStoreIn(ctx, dir)

		Reset(func() { So(reopened.close(ctx), ShouldBeNil) })

		So(tmp, shouldNotExist)
		So(foreign, shouldExist)

		kept := logLinesContaining(capture.String(), storeForeignTmpKeptLogMsg)
		So(kept, ShouldHaveLength, 1)
		So(kept[0], ShouldContainSubstring, "x"+storeTmpExt)

		entries, err := os.ReadDir(dir)
		So(err, ShouldBeNil)

		var others, warned int

		for _, entry := range entries {
			if strings.HasSuffix(entry.Name(), storeTmpExt) {
				continue
			}

			others++

			if strings.Contains(kept[0], entry.Name()) {
				warned++
			}
		}

		So(others, ShouldBeGreaterThan, 0)
		So(warned, ShouldEqual, 0)
	})

	Convey("A production store opens with its dbFile in a directory whose path holds an unmatched [", t, func() {
		parent := filepath.Join(t.TempDir(), "wr[prod")
		So(os.MkdirAll(parent, logStoreDirPerm), ShouldBeNil)

		db, _, err := openStore(ctx, storeConfig{dbFile: filepath.Join(parent, "queue.db"),
			deployment: internal.Production})
		So(err, ShouldBeNil)
		So(db.close(ctx), ShouldBeNil)
	})
}

func TestRemoveTmpEntryLeavesSymlink(t *testing.T) {
	if runnermode || servermode {
		return
	}

	Convey("Given a symbolic link named as a store's VERSION.tmp to a file outside the store directory, "+
		"removing that entry as a leftover .tmp leaves the link and the file", t, func() {
		dir := t.TempDir()
		outside := filepath.Join(t.TempDir(), "outside")
		plantFileHolding(outside, "precious")

		link := filepath.Join(dir, storeVersionFile+storeTmpExt)
		So(os.Symlink(outside, link), ShouldBeNil)

		entries, err := os.ReadDir(dir)
		So(err, ShouldBeNil)
		So(entries, ShouldHaveLength, 1)

		_, err = removeTmpEntry(dir, entries[0])
		So(err, ShouldBeNil)
		soLinkToPrecious(link, outside)
	})
}

// TestLogStoreTornWALFromNoteOutlived checks that the backup-cuts note of a
// torn walFrom wal file an earlier recovery removed does not excuse losing the
// wal files that hold writes acknowledged after the writer made that file
// again: an open that serves writes moves the checkpoint past the noted file
// before it serves, whether its own recovery or an earlier read-only one
// (ReadStore) removed it.
func TestLogStoreTornWALFromNoteOutlived(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	for _, folder := range []string{"paused", "running"} {
		for _, remover := range []string{"the reopen's recovery", "an earlier ReadStore"} {
			Convey("Given a closed log store whose checkpoint's walFrom, its last wal file, has a torn header, "+
				"its folder "+folder+", removed by "+remover, t, func() {
				logPath, logCtx := managerLogContext(t, ctx)
				s, dir := openTestLogStore(t, logCtx)

				_, err := s.storeNewJobsGuarded(ctx, testLogJobs("before", "torn", 3), false, nil)
				So(err, ShouldBeNil)
				So(s.checkpoint(), ShouldBeNil)

				walFrom := s.checkpointFrom()
				So(s.close(ctx), ShouldBeNil)
				So(os.Truncate(wal.SegmentPath(dir, walFrom), int64(wal.LenFlagsLen+1)), ShouldBeNil)

				if folder == "paused" {
					pauseLogFolder()
				}

				if remover == "an earlier ReadStore" {
					So(ReadStore(dir, func(bool, *Job) error { return nil }), ShouldBeNil)
					So(wal.SegmentPath(dir, walFrom), shouldExist)
				}

				Convey("losing every wal file from the checkpoint's walFrom on, after a reopen made "+
					"acknowledged writes, makes the next open errStoreCorrupt", func() {
					reopened := openLogStoreIn(logCtx, dir)
					_, err = reopened.storeNewJobsGuarded(ctx,
						testLogJobs("acknowledged after the torn walFrom", "torn", 3), false, nil)
					So(err, ShouldBeNil)
					So(inspectedCount(reopened, kindLive), ShouldEqual, 6)

					from := reopened.checkpointFrom()
					So(reopened.close(ctx), ShouldBeNil)

					files, errw := walFilesFrom(dir, from)
					So(errw, ShouldBeNil)
					So(files, ShouldNotBeEmpty)

					for _, n := range files {
						So(os.Remove(wal.SegmentPath(dir, n)), ShouldBeNil)
					}

					before := len(logLinesContaining(readLogFile(t, logPath), walFromAbsentLogMsg))

					broken, erro := openLogStore(logCtx, dir)
					if broken != nil {
						Reset(func() { So(broken.close(ctx), ShouldBeNil) })
					}

					So(erro, ShouldWrap, errStoreCorrupt)
					So(logLinesContaining(readLogFile(t, logPath), walFromAbsentLogMsg), ShouldHaveLength, before)
				})
			})
		}
	}
}

// TestLogStoreTornWALFromNoteCheckpointFails checks how an open whose
// checkpoint past a noted torn walFrom (see TestLogStoreTornWALFromNoteOutlived)
// fails decides: one that failed before publishing, so that the note still
// names the checkpoint's walFrom, fails the open, while one that published, so
// that it no longer does, and then failed to delete a file it made redundant
// is logged as the checkpointer logs it, and the store is served.
func TestLogStoreTornWALFromNoteCheckpointFails(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a closed log store whose checkpoint's walFrom, its last wal file, has a torn header", t, func() {
		logPath, logCtx := managerLogContext(t, ctx)
		s, dir := openTestLogStore(t, logCtx)

		_, err := s.storeNewJobsGuarded(ctx, testLogJobs("before", "torn", 3), false, nil)
		So(err, ShouldBeNil)
		So(s.checkpoint(), ShouldBeNil)

		walFrom := s.checkpointFrom()
		So(s.close(ctx), ShouldBeNil)
		So(os.Truncate(wal.SegmentPath(dir, walFrom), int64(wal.LenFlagsLen+1)), ShouldBeNil)

		Convey("an open whose checkpoint fails before publishing fails, and the next open succeeds", func() {
			failing := func() error { return syscall.ENOSPC }
			logCheckpointWriteHook.Store(&failing)
			Reset(func() { logCheckpointWriteHook.Store(nil) })

			reopened, erro := openLogStore(logCtx, dir)
			if reopened != nil {
				Reset(func() { So(reopened.close(ctx), ShouldBeNil) })
			}

			So(erro, ShouldWrap, syscall.ENOSPC)

			logCheckpointWriteHook.Store(nil)

			again, erra := openLogStore(logCtx, dir)
			So(erra, ShouldBeNil)
			So(again.checkpointFrom(), ShouldBeGreaterThan, walFrom)
			So(inspectedCount(again, kindLive), ShouldEqual, 3)
			So(again.close(ctx), ShouldBeNil)
		})

		Convey("an open whose checkpoint publishes but cannot delete the old checkpoint logs that "+
			"and serves the store, which reopens", func() {
			old := checkpointPath(dir, walFrom)
			undeletable := func() error {
				if errr := os.Remove(old); errr != nil {
					return errr
				}

				if errm := os.Mkdir(old, 0o700); errm != nil {
					return errm
				}

				return os.WriteFile(filepath.Join(old, "x"), nil, 0o600)
			}
			logCheckpointRenameHook.Store(&undeletable)
			Reset(func() { logCheckpointRenameHook.Store(nil) })

			reopened, erro := openLogStore(logCtx, dir)

			logCheckpointRenameHook.Store(nil)

			So(erro, ShouldBeNil)
			So(reopened.checkpointFrom(), ShouldBeGreaterThan, walFrom)

			failed := logLinesContaining(readLogFile(t, logPath), `msg="`+checkpointFailedLogMsg+`"`)
			So(failed, ShouldHaveLength, 1)
			So(failed[0], ShouldContainSubstring, "directory not empty")

			_, err = reopened.storeNewJobsGuarded(ctx, testLogJobs("after", "torn", 3), false, nil)
			So(err, ShouldBeNil)
			So(inspectedCount(reopened, kindLive), ShouldEqual, 6)
			So(reopened.close(ctx), ShouldBeNil)
			So(os.RemoveAll(old), ShouldBeNil)

			again, erra := openLogStore(logCtx, dir)
			So(erra, ShouldBeNil)
			So(inspectedCount(again, kindLive), ShouldEqual, 6)
			So(again.close(ctx), ShouldBeNil)
		})
	})
}

// TestLogStoreRecoverReopenedRelease covers spec C5 test 8: a release made
// after a reopen outranks the reservation recovered by it at the next reopen,
// with or without a checkpoint between the two reopens, and when the first
// open is the one that converts the bbolt store holding the reservation
// (spec E1).
func TestLogStoreRecoverReopenedRelease(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	firstOpens := []struct {
		name string
		open func(k *Job) *logStore
	}{
		{"in a log store, which is reopened", func(k *Job) *logStore {
			s, _ := openTestLogStore(t, ctx)

			_, err := s.storeNewJobsGuarded(ctx, []*Job{k}, false, nil)
			So(err, ShouldBeNil)

			k.State, k.ReservedBy = JobStateReserved, uuid.Must(uuid.NewV4())
			So(s.updateJobRunStateDurable(k), ShouldBeNil)

			return reopenLogStore(ctx, s)
		}},
		{"in a bbolt store, which the first open of a log store converts", func(k *Job) *logStore {
			return convertedWithReserved(ctx, t, k)
		}},
	}

	for _, first := range firstOpens {
		Convey("Given live job k reserved, with Attempts 0, "+first.name, t, func() {
			k := testDBJob("echo reopened release", "c5")
			reopened := first.open(k)

			Convey("when k is released with exit 1 and the store reopened again, k is to be ready with "+
				"Attempts 1", func() {
				recovered, found, errl := reopened.liveJob(k.Key())
				So(errl, ShouldBeNil)
				So(found, ShouldBeTrue)
				So(recovered.State, ShouldEqual, JobStateReserved)
				So(recovered.Attempts, ShouldEqual, 0)

				recovered.State, recovered.Attempts, recovered.Exited, recovered.Exitcode =
					JobStateDelayed, 1, true, 1
				So(reopened.updateJobAfterExitDurable(recovered, nil, nil, false), ShouldBeNil)

				soReleased := func(st *logStore) {
					jobs, _, errr := st.recoverIncompleteJobs()
					So(errr, ShouldBeNil)
					So(jobs, ShouldHaveLength, 1)
					So(jobs[0].Key(), ShouldEqual, k.Key())
					So(jobs[0].State, ShouldEqual, JobStateDelayed)
					So(recoversIntoRun(jobs[0]), ShouldBeFalse)
					So(jobs[0].Attempts, ShouldEqual, 1)
				}

				Convey("with no checkpoint", func() {
					soReleased(reopenLogStore(ctx, reopened))
				})

				Convey("with a checkpoint written between the two reopens", func() {
					cut := checkpointed(reopened)
					So(walFilesBelow(reopened.dir, cut), ShouldBeEmpty)

					again := reopenLogStore(ctx, reopened)
					So(again.checkpointFrom(), ShouldEqual, cut)
					soReleased(again)
				})
			})
		})
	}
}

func TestLogStoreRecoverWALCutBeforeFolded(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	for _, history := range []struct {
		name string
		fold func(s *logStore) error
	}{
		{"a sealed segment", (*logStore).flush},
		{"the unsealed open segment", (*logStore).foldNow},
	} {
		for which := range 3 {
			Convey(fmt.Sprintf("Given a closed log store whose history has folded into %s the completion, in "+
				"wal file 2, of job %d of 3 added in file 1", history.name, which+1), t, func() {
				logPath, logCtx := managerLogContext(t, ctx)
				s, dir := openTestLogStore(t, logCtx)

				jobs := testLogJobs("cut before folded", "cut", 3)
				_, err := s.storeNewJobsGuarded(ctx, jobs, false, nil)
				So(err, ShouldBeNil)

				// the add stays in file 1 when damage cuts the file the completion is
				// in, so only history says the job completed.
				_, err = s.w.Rotate()
				So(err, ShouldBeNil)

				start := time.Now()
				archiveTestJob(s, jobs[which], start, start.Add(time.Second))
				So(history.fold(s), ShouldBeNil)

				s.mu.RLock()
				folded := s.state.folded
				s.mu.RUnlock()

				So(folded.off, ShouldBeGreaterThan, wal.FrameHeader+wal.HeaderLen)
				So(s.close(ctx), ShouldBeNil)

				path := wal.SegmentPath(dir, folded.file)

				soFoldedComplete := func(reopened *logStore, job *Job) {
					_, live, errl := reopened.liveJob(job.Key())
					So(errl, ShouldBeNil)
					So(live, ShouldBeFalse)

					_, complete, errc := reopened.completeJob(job.Key())
					So(errc, ShouldBeNil)
					So(complete, ShouldBeTrue)
				}

				Convey("with its wal cut after the header of the folded position's file, it reopens with that job "+
					"complete and not live, moving the folded position back to the cut", func() {
					So(os.Truncate(path, wal.FrameHeader+wal.HeaderLen), ShouldBeNil)

					reopened := openLogStoreIn(logCtx, dir)

					Reset(func() { So(reopened.close(ctx), ShouldBeNil) })

					soFoldedComplete(reopened, jobs[which])

					reopened.mu.RLock()
					rewound := reopened.state.folded
					reopened.mu.RUnlock()

					So(rewound, ShouldResemble, historyPos{file: folded.file, off: wal.FrameHeader + wal.HeaderLen})

					lines := logLinesContaining(readLogFile(t, logPath), walFoldedRewoundLogMsg)
					So(lines, ShouldHaveLength, 1)
					So(logLineValue(lines[0], "from_file"), ShouldEqual, path)
					So(logLineValue(lines[0], "to_file"), ShouldEqual, path)

					Convey("and the checkpoints after it no longer hold that job's live entry, which the reopen "+
						"dropped", func() {
						k := mustLogKey(jobs[which])

						for range 2 {
							So(reopened.checkpoint(), ShouldBeNil)
							So(checkpointHoldsLive(dir, reopened.checkpointFrom(), k), ShouldBeFalse)
						}

						soFoldedComplete(reopenLogStore(ctx, reopened), jobs[which])
					})

					Convey("and a checkpoint after that job is added again holds it live, as a reopen then "+
						"finds it", func() {
						again := testDBJob(jobs[which].Cmd, "cut")
						_, errs := reopened.storeNewJobsGuarded(ctx, []*Job{again}, false, nil)
						So(errs, ShouldBeNil)

						So(reopened.checkpoint(), ShouldBeNil)
						So(checkpointHoldsLive(dir, reopened.checkpointFrom(), mustLogKey(again)), ShouldBeTrue)

						_, live, errl := reopenLogStore(ctx, reopened).liveJob(again.Key())
						So(errl, ShouldBeNil)
						So(live, ShouldBeTrue)
					})

					Convey("and a checkpoint after that job is added again and completed holds it not live, as a "+
						"reopen then finds it complete", func() {
						again := testDBJob(jobs[which].Cmd, "cut")
						_, errs := reopened.storeNewJobsGuarded(ctx, []*Job{again}, false, nil)
						So(errs, ShouldBeNil)

						archiveTestJob(reopened, again, start, start.Add(time.Second))

						So(reopened.checkpoint(), ShouldBeNil)
						So(checkpointHoldsLive(dir, reopened.checkpointFrom(), mustLogKey(again)), ShouldBeFalse)

						soFoldedComplete(reopenLogStore(ctx, reopened), again)
					})
				})

				Convey("with every wal file from the folded position's file on deleted, it reopens with that job "+
					"complete, logging the move back from that file to the end of the one before it, both named under "+
					"the db file as configured", func() {
					So(folded.file, ShouldEqual, 2)

					files, errf := walFilesFrom(dir, folded.file)
					So(errf, ShouldBeNil)
					So(files, ShouldNotBeEmpty)

					for _, n := range files {
						So(os.Remove(wal.SegmentPath(dir, n)), ShouldBeNil)
					}

					name := filepath.Join(filepath.Dir(dir), "configured")
					So(os.Symlink(dir, name), ShouldBeNil)

					reopened, erro := openBackedLogStore(logCtx, dir, name, nil)
					So(erro, ShouldBeNil)

					Reset(func() { So(reopened.close(ctx), ShouldBeNil) })

					soFoldedComplete(reopened, jobs[which])

					lines := logLinesContaining(readLogFile(t, logPath), walFoldedRewoundLogMsg)
					So(lines, ShouldHaveLength, 1)
					So(logLineValue(lines[0], "from_file"), ShouldEqual, wal.SegmentPath(name, 2))
					So(logLineValue(lines[0], "to_file"), ShouldEqual, wal.SegmentPath(name, 1))
				})

				Convey("with the folded position's file cut inside its header, so removed as torn, it reopens with that "+
					"job complete and not live", func() {
					So(os.Truncate(path, wal.LenFlagsLen), ShouldBeNil)

					reopened := openLogStoreIn(logCtx, dir)
					soFoldedComplete(reopened, jobs[which])

					Convey("and the folded position it moved back is kept, so a reopen finds nothing to move back", func() {
						reopenLogStore(ctx, reopened)
						So(logLinesContaining(readLogFile(t, logPath), walFoldedRewoundLogMsg), ShouldHaveLength, 1)
					})

					Convey("and a job completed after it, in a file of that number again, is folded and complete after "+
						"another reopen", func() {
						later := testDBJob("echo cut before folded later", "cut")
						_, err = reopened.storeNewJobsGuarded(ctx, []*Job{later}, false, nil)
						So(err, ShouldBeNil)

						archiveTestJob(reopened, later, start, start.Add(time.Second))
						So(history.fold(reopened), ShouldBeNil)

						again := reopenLogStore(ctx, reopened)
						soFoldedComplete(again, jobs[which])
						soFoldedComplete(again, later)
					})
				})
			})
		}

		Convey(fmt.Sprintf("Given a closed log store whose history has folded into %s the completions, in wal "+
			"file 2, of all 3 jobs added in file 1, the first job's last, then that file cut after its header",
			history.name), t, func() {
			s, dir := openTestLogStore(t, ctx)

			jobs := testLogJobs("cut before folded rerun", "cut", 3)
			_, err := s.storeNewJobsGuarded(ctx, jobs, false, nil)
			So(err, ShouldBeNil)

			_, err = s.w.Rotate()
			So(err, ShouldBeNil)

			first := time.Now().Add(-time.Hour)
			for _, job := range []*Job{jobs[1], jobs[2], jobs[0]} {
				archiveTestJob(s, job, first, first.Add(time.Second))
			}

			So(history.fold(s), ShouldBeNil)

			s.mu.RLock()
			folded := s.state.folded
			s.mu.RUnlock()

			So(s.close(ctx), ShouldBeNil)
			So(os.Truncate(wal.SegmentPath(dir, folded.file), wal.FrameHeader+wal.HeaderLen), ShouldBeNil)

			reopened := openLogStoreIn(ctx, dir)

			Reset(func() { So(reopened.close(ctx), ShouldBeNil) })

			Convey("the first job put back and completed again has its second run as its history entry, "+
				"before and after that run is folded", func() {
				So(reopened.storeLiveForRerun([]*Job{jobs[0]}), ShouldBeNil)

				second := first.Add(30 * time.Minute)
				archiveTestJob(reopened, jobs[0], second.Add(-time.Minute), second)

				soSecondRun := func() {
					got, errr := reopened.retrieveCompleteJobsByKeys([]string{jobs[0].Key()})
					So(errr, ShouldBeNil)
					So(got, ShouldHaveLength, 1)
					So(got[0].EndTime, ShouldEqual, second)
				}

				soSecondRun()
				So(history.fold(reopened), ShouldBeNil)
				soSecondRun()
			})
		})
	}
}

func TestLogStoreRecoverTornWalFromHeader(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a closed log store checkpointed after a completion, whose checkpoint's walFrom file is its last "+
		"and holds only its header", t, func() {
		s, dir := openTestLogStore(t, ctx)

		jobs := testLogJobs("torn walFrom header", "torn", 3)
		_, err := s.storeNewJobsGuarded(ctx, jobs, false, nil)
		So(err, ShouldBeNil)

		start := time.Now()
		archiveTestJob(s, jobs[0], start, start.Add(time.Second))
		So(s.flush(), ShouldBeNil)
		So(s.checkpoint(), ShouldBeNil)
		foldOverlay(s)

		s.mu.RLock()
		walFrom, folded := s.ckptFrom, s.state.folded
		s.mu.RUnlock()

		So(s.close(ctx), ShouldBeNil)

		files, err := walFileNumbers(dir)
		So(err, ShouldBeNil)
		So(files[len(files)-1], ShouldEqual, walFrom)
		So(folded.file, ShouldEqual, walFrom-1)

		Convey("with that file cut inside its header, it reopens with the completion and the live jobs kept, "+
			"again with no writes between, and a job completed after it is complete after another reopen", func() {
			So(os.Truncate(wal.SegmentPath(dir, walFrom), wal.LenFlagsLen), ShouldBeNil)

			reopened, err := openLogStore(ctx, dir)
			So(err, ShouldBeNil)

			Reset(func() { So(reopened.close(ctx), ShouldBeNil) })

			_, live, err := reopened.liveJob(jobs[0].Key())
			So(err, ShouldBeNil)
			So(live, ShouldBeFalse)

			_, complete, err := reopened.completeJob(jobs[0].Key())
			So(err, ShouldBeNil)
			So(complete, ShouldBeTrue)

			for _, job := range jobs[1:] {
				_, live, err = reopened.liveJob(job.Key())
				So(err, ShouldBeNil)
				So(live, ShouldBeTrue)
			}

			So(reopened.close(ctx), ShouldBeNil)

			second := openLogStoreIn(ctx, dir)

			Reset(func() { So(second.close(ctx), ShouldBeNil) })

			_, complete, err = second.completeJob(jobs[0].Key())
			So(err, ShouldBeNil)
			So(complete, ShouldBeTrue)

			later := testDBJob("echo torn walFrom header later", "torn")
			_, err = second.storeNewJobsGuarded(ctx, []*Job{later}, false, nil)
			So(err, ShouldBeNil)

			archiveTestJob(second, later, start, start.Add(time.Second))
			So(second.flush(), ShouldBeNil)

			again := reopenLogStore(ctx, second)

			_, complete, err = again.completeJob(later.Key())
			So(err, ShouldBeNil)
			So(complete, ShouldBeTrue)

			_, live, err = again.liveJob(later.Key())
			So(err, ShouldBeNil)
			So(live, ShouldBeFalse)
			So(again.close(ctx), ShouldBeNil)
		})
	})

	for _, history := range []struct {
		name string
		fold func(s *logStore) error
	}{
		{"a sealed segment", (*logStore).flush},
		{"the unsealed open segment", (*logStore).foldNow},
	} {
		Convey("Given a closed log store checkpointed before 2 completions, folded into "+history.name+", so its "+
			"folded position is past the header of the checkpoint's walFrom file, its last", t, func() {
			s, dir := openTestLogStore(t, ctx)

			jobs := testLogJobs("torn walFrom past header", "torn", 4)
			_, err := s.storeNewJobsGuarded(ctx, jobs, false, nil)
			So(err, ShouldBeNil)
			So(s.checkpoint(), ShouldBeNil)

			start := time.Now()
			archiveTestJob(s, jobs[0], start, start.Add(time.Second))
			archiveTestJob(s, jobs[1], start, start.Add(time.Second))
			So(history.fold(s), ShouldBeNil)

			s.mu.RLock()
			walFrom, folded := s.ckptFrom, s.state.folded
			s.mu.RUnlock()

			So(s.close(ctx), ShouldBeNil)

			files, err := walFileNumbers(dir)
			So(err, ShouldBeNil)
			So(files[len(files)-1], ShouldEqual, walFrom)
			So(folded.file, ShouldEqual, walFrom)
			So(folded.off, ShouldBeGreaterThan, wal.FrameHeader+wal.HeaderLen)

			Convey("with that file cut inside its header, a job completed after a reopen, in a file of that "+
				"number again, is complete after another reopen", func() {
				So(os.Truncate(wal.SegmentPath(dir, walFrom), wal.LenFlagsLen), ShouldBeNil)

				reopened := openLogStoreIn(ctx, dir)

				Reset(func() { So(reopened.close(ctx), ShouldBeNil) })

				later := testDBJob("echo torn walFrom past header later", "torn")
				_, err = reopened.storeNewJobsGuarded(ctx, []*Job{later}, false, nil)
				So(err, ShouldBeNil)

				archiveTestJob(reopened, later, start, start.Add(time.Second))
				So(history.fold(reopened), ShouldBeNil)

				again := reopenLogStore(ctx, reopened)

				_, complete, err := again.completeJob(later.Key())
				So(err, ShouldBeNil)
				So(complete, ShouldBeTrue)

				_, live, err := again.liveJob(later.Key())
				So(err, ShouldBeNil)
				So(live, ShouldBeFalse)
				So(again.close(ctx), ShouldBeNil)
			})
		})
	}
}

func TestLogStoreRecoverRemovesTmpFiles(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a closed log store with a checkpoint's .tmp and an x.tmp, which no store writes, in its "+
		"directory, a reopen removes the first, keeps the other and warns that it did", t, func() {
		s, dir := openTestLogStore(t, ctx)
		So(s.close(ctx), ShouldBeNil)

		tmp := filepath.Join(dir, "00000009"+checkpointFileExt+storeTmpExt)
		foreign := filepath.Join(dir, "x"+storeTmpExt)
		foreignHist := filepath.Join(dir, "x"+histFileExt+storeTmpExt)

		for _, path := range []string{tmp, foreign, foreignHist} {
			So(os.WriteFile(path, []byte("partial"), dbFilePermission), ShouldBeNil)
		}

		capture := captureLogsAtLevel("warn")

		Reset(clog.ToDefault)

		reopened := openLogStoreIn(ctx, dir)

		Reset(func() { So(reopened.close(ctx), ShouldBeNil) })

		So(tmp, shouldNotExist)
		So(foreign, shouldExist)
		So(foreignHist, shouldExist)

		kept := logLinesContaining(capture.String(), storeForeignTmpKeptLogMsg)
		So(kept, ShouldHaveLength, 1)
		So(kept[0], ShouldContainSubstring, "x"+storeTmpExt)
		So(kept[0], ShouldContainSubstring, "x"+histFileExt+storeTmpExt)
		So(kept[0], ShouldNotContainSubstring, "00000009")
	})
}

func TestLogStoreTornWALFromReopen(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a closed log store whose last wal file is its checkpoint's walFrom, holding only its header", t,
		func() {
			logPath, logCtx := managerLogContext(t, ctx)
			s, dir := openTestLogStore(t, logCtx)

			jobs := testLogJobs("torn walFrom", "torn walFrom", 3)
			_, err := s.storeNewJobsGuarded(ctx, jobs, false, nil)
			So(err, ShouldBeNil)
			So(s.checkpoint(), ShouldBeNil)

			walFrom := s.checkpointFrom()
			So(s.close(ctx), ShouldBeNil)

			files, err := walFileNumbers(dir)
			So(err, ShouldBeNil)
			So(files[len(files)-1], ShouldEqual, walFrom)

			Convey("cut inside its header, an open that dies as soon as recovery has removed it leaves a store "+
				"the next open opens, with the jobs live", func() {
				So(os.Truncate(wal.SegmentPath(dir, walFrom), int64(wal.LenFlagsLen+1)), ShouldBeNil)

				died := func() error { return errRecoverRun }
				logTornRemovedHook.Store(&died)
				Reset(func() { logTornRemovedHook.Store(nil) })

				_, err = openLogStore(logCtx, dir)
				So(err, ShouldWrap, errRecoverRun)
				So(wal.SegmentPath(dir, walFrom), shouldNotExist)

				logTornRemovedHook.Store(nil)

				reopened := openLogStoreIn(logCtx, dir)

				Reset(func() { So(reopened.close(ctx), ShouldBeNil) })

				So(inspectedCount(reopened, kindLive), ShouldEqual, len(jobs))
				So(logLinesContaining(readLogFile(t, logPath), walFromAbsentLogMsg), ShouldHaveLength, 1)
				So(reopened.checkpointFrom(), ShouldBeGreaterThan, walFrom)
				So(wal.SegmentPath(dir, reopened.checkpointFrom()), shouldExist)
			})

			Convey("cut inside its header and reused by a reopen, then the reopen's walFrom missing while a "+
				"later wal file exists, the next open is errStoreCorrupt", func() {
				So(os.Truncate(wal.SegmentPath(dir, walFrom), int64(wal.LenFlagsLen+1)), ShouldBeNil)

				pauseLogFolder()

				reopened := openLogStoreIn(logCtx, dir)
				So(reopened.state.folded.after(historyPos{file: walFrom}), ShouldBeFalse)

				_, err = reopened.storeNewJobsGuarded(ctx, testLogJobs("torn walFrom reused", "torn", 3), false, nil)
				So(err, ShouldBeNil)

				_, err = reopened.rotate()
				So(err, ShouldBeNil)

				_, err = reopened.storeNewJobsGuarded(ctx, testLogJobs("torn walFrom later", "torn", 3), false, nil)
				So(err, ShouldBeNil)

				reusedFrom := reopened.checkpointFrom()
				So(reopened.close(ctx), ShouldBeNil)

				files, err = walFileNumbers(dir)
				So(err, ShouldBeNil)
				So(files, ShouldContain, reusedFrom+1)
				So(os.Remove(wal.SegmentPath(dir, reusedFrom)), ShouldBeNil)

				broken, erro := openLogStore(logCtx, dir)
				if broken != nil {
					Reset(func() { So(broken.close(ctx), ShouldBeNil) })
				}

				So(erro, ShouldWrap, errStoreCorrupt)
			})

			Convey("cut inside its header and removed as torn by an open that died, then a later wal file "+
				"put beside it, the next open is errStoreCorrupt, not an absent walFrom ignoring that file", func() {
				So(os.Truncate(wal.SegmentPath(dir, walFrom), int64(wal.LenFlagsLen+1)), ShouldBeNil)

				died := func() error { return errRecoverRun }
				logTornRemovedHook.Store(&died)
				Reset(func() { logTornRemovedHook.Store(nil) })

				_, err = openLogStore(logCtx, dir)
				So(err, ShouldWrap, errRecoverRun)

				logTornRemovedHook.Store(nil)

				w, errw := wal.NewWriter(dir, walFrom+1, 1<<20, nil)
				So(errw, ShouldBeNil)
				So(w.Close(), ShouldBeNil)

				broken, erro := openLogStore(logCtx, dir)
				if broken != nil {
					Reset(func() { So(broken.close(ctx), ShouldBeNil) })
				}

				So(erro, ShouldWrap, errStoreCorrupt)
			})
		})
}

// step makes one random operation, or an add if none of the jobs live can take
// the one chosen.
func (r *recoverRun) step() {
	names := slices.Sorted(maps.Keys(recoverOps))

	choice := r.rng.IntN(len(names) + 1)
	if choice < len(names) && recoverOps[names[choice]](r) {
		r.count(names[choice])

		return
	}

	r.add()
}

// count notes that an operation of name was made.
func (r *recoverRun) count(name string) {
	r.made[name]++
}

// check keeps err if it is the first.
func (r *recoverRun) check(err error) {
	if r.err == nil {
		r.err = err
	}
}

// pick returns a random live job in one of states, or nil.
func (r *recoverRun) pick(states ...JobState) *Job {
	var keys []string

	for key, job := range r.live {
		if slices.Contains(states, job.State) {
			keys = append(keys, key)
		}
	}

	if len(keys) == 0 {
		return nil
	}

	slices.Sort(keys)

	return r.live[keys[r.rng.IntN(len(keys))]]
}

// add stores a new ready job.
func (r *recoverRun) add() {
	r.added++
	job := testDBJob(fmt.Sprintf("%s add %d", r.prefix, r.added), "c5")
	job.State = JobStateReady
	job.Priority = uint8(r.rng.IntN(256)) //nolint:gosec // in range

	_, err := r.s.storeNewJobsGuarded(r.ctx, []*Job{job}, false, nil)
	r.check(err)

	r.live[job.Key()] = job
	r.count("adds")
}

// reserve reserves a ready or delayed job for a new runner.
func (r *recoverRun) reserve() bool {
	job := r.pick(JobStateReady, JobStateDelayed)
	if job == nil {
		return false
	}

	var id uuid.UUID
	for i := range id {
		id[i] = byte(r.rng.IntN(256)) //nolint:gosec // in range
	}

	job.State, job.ReservedBy = JobStateReserved, id

	r.check(r.s.updateJobRunStateDurable(job))

	return true
}

// start starts a reserved job, as applyJobStart does.
func (r *recoverRun) start() bool {
	job := r.pick(JobStateReserved)
	if job == nil {
		return false
	}

	job.State, job.Host, job.Pid = JobStateRunning, "c5host", 100+r.rng.IntN(1000)
	job.StartTime, job.EndTime = time.Now(), time.Time{}
	job.Attempts++

	r.check(r.s.updateJobRunStateDurable(job))

	return true
}

// archive completes a running job.
func (r *recoverRun) archive() bool {
	job := r.pick(JobStateRunning)
	if job == nil {
		return false
	}

	job.State, job.Exited, job.Exitcode, job.EndTime = JobStateComplete, true, 0, time.Now()

	outcome, err := r.s.archiveCompletion(job.Key(), job)
	r.check(err)

	if outcome != archiveRemovedLive {
		r.check(fmt.Errorf("%w: archive of %s had outcome %d", errRecoverRun, job.Key(), outcome))
	}

	delete(r.live, job.Key())

	return true
}

// release ends a running job's run with exit 1, delaying it to run again or
// burying it, as applyReleaseLocked does, with std or, a third of the time,
// none, clearing any std an earlier exit left.
func (r *recoverRun) release() bool {
	job := r.pick(JobStateRunning)
	if job == nil {
		return false
	}

	job.Exited, job.Exitcode, job.EndTime = true, 1, time.Now()
	job.State = JobStateDelayed

	if r.rng.IntN(2) == 0 {
		job.State, job.UntilBuried = JobStateBuried, 0
	}

	stdo, stde := []byte("o"), []byte("e")
	if r.rng.IntN(3) == 0 {
		stdo, stde = nil, nil
	}

	r.check(r.s.updateJobAfterExitDurable(job, stdo, stde, false))

	return true
}

// storeEnv stores one of a few envs, which may be stored already.
func (r *recoverRun) storeEnv() bool {
	_, err := r.s.storeEnv(fmt.Appendf(nil, "%s env %d", r.prefix, r.rng.IntN(recoverRunChoices)))
	r.check(err)

	return true
}

// storeLimit sets one of a few limit groups' limit, or removes it.
func (r *recoverRun) storeLimit() bool {
	group := fmt.Sprintf("c5limit%d", r.rng.IntN(recoverRunChoices))
	limit := int64(r.rng.IntN(recoverRunChoices) - 1)

	_, _, err := r.s.storeLimitGroups(map[string]*limiter.GroupData{group: limiter.NewCountGroupData(limit)})
	r.check(err)

	return true
}

// kick unburies a buried job, as kickJobs does.
func (r *recoverRun) kick() bool {
	job := r.pick(JobStateBuried)
	if job == nil {
		return false
	}

	kickChange(job)

	r.check(r.s.updateJobAfterChangeDurable(job))

	return true
}

// remove deletes a job that is not running.
func (r *recoverRun) remove() bool {
	job := r.pick(JobStateReady, JobStateDelayed, JobStateBuried)
	if job == nil {
		return false
	}

	r.check(r.s.deleteLiveJobs(r.ctx, []string{job.Key()}))

	delete(r.live, job.Key())

	return true
}

// modify changes a job that is not running: its command, which changes its key,
// or its priority and RAM, which do not.
func (r *recoverRun) modify() bool {
	job := r.pick(JobStateReady, JobStateDelayed, JobStateBuried)
	if job == nil {
		return false
	}

	cmd := job.Cmd

	if r.rng.IntN(2) == 0 {
		r.added++
		cmd = fmt.Sprintf("%s modified %d", r.prefix, r.added)
	}

	modified := testDBJob(cmd, job.RepGroup)
	modified.State, modified.Attempts, modified.ReservedBy = job.State, job.Attempts, job.ReservedBy
	modified.UntilBuried, modified.Exited, modified.Exitcode = job.UntilBuried, job.Exited, job.Exitcode
	modified.Priority = uint8(r.rng.IntN(256)) //nolint:gosec // in range
	modified.Requirements.RAM = 1 + r.rng.IntN(1000)

	r.check(r.s.modifyLiveJobs(r.ctx, []string{job.Key()}, []*Job{modified}))

	delete(r.live, job.Key())
	r.live[modified.Key()] = modified

	return true
}

// TestLogStoreRecoverRandomOps covers spec C5 test 1: a store reopened after
// random operations, with 3 checkpoints among them, gives back the live jobs
// the operations left, closed or not, and rebuilds the same in-memory state its
// done funcs had built.
func TestLogStoreRecoverRandomOps(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	for _, goroutines := range []int{1, 4} {
		Convey(fmt.Sprintf("Given 500 random adds, reserves, starts, archives, releases (some clearing std), "+
			"deletes, modifies, kicks, env stores and limit changes on a log store from %d goroutine(s), and the "+
			"jobs they leave live as the server holds them",
			goroutines), t, func() {
			// The folder is paused so that the state compared is the one the
			// done funcs built: a fold during the operations changes what
			// the overlay holds, and one after the copy below makes the store's
			// state later than the copy's log.
			pauseLogFolder()

			s, dir := openTestLogStore(t, ctx)

			runs := make([]*recoverRun, goroutines)
			for i := range runs {
				runs[i] = &recoverRun{
					ctx: ctx, s: s, prefix: fmt.Sprintf("echo c5 run %d", i),
					rng:  rand.New(rand.NewPCG(5, uint64(i))), //nolint:gosec // a fixed seed, for a reproducible run
					live: make(map[string]*Job), made: make(map[string]int),
				}
			}

			ops := recoverRandomOps / goroutines
			checkpointAt := make(map[int]bool, recoverCheckpoints)

			for len(checkpointAt) < recoverCheckpoints {
				checkpointAt[runs[0].rng.IntN(ops)] = true
			}

			var (
				wg          sync.WaitGroup
				checkpoints int
			)

			for i, run := range runs {
				wg.Go(func() {
					for op := range ops {
						if i == 0 && checkpointAt[op] {
							run.check(s.checkpoint())

							checkpoints++
						}

						run.step()
					}
				})
			}

			wg.Wait()

			So(checkpoints, ShouldEqual, recoverCheckpoints)
			So(s.checkpointFrom(), ShouldBeGreaterThan, 0)

			want := make(map[string]recoverView)

			var unmade []string

			for i, run := range runs {
				So(run.err, ShouldBeNil)

				for _, name := range append(slices.Sorted(maps.Keys(recoverOps)), "adds") {
					if run.made[name] == 0 {
						unmade = append(unmade, fmt.Sprintf("run %d made no %s", i, name))
					}
				}

				maps.Copy(want, recoverViews(slices.Collect(maps.Values(run.live))))
			}

			So(unmade, ShouldBeEmpty)

			crashed := filepath.Join(t.TempDir(), "crashed")
			So(os.CopyFS(crashed, os.DirFS(dir)), ShouldBeNil)

			answers := overlayEndAnswers(s)
			So(s.close(ctx), ShouldBeNil)

			for name, reopenDir := range map[string]string{"closed": dir, "not closed": crashed} {
				Convey("when the "+name+" store is reopened, its live jobs and in-memory state are the same",
					func() {
						reopened := openLogStoreIn(ctx, reopenDir)

						Reset(func() { So(reopened.close(ctx), ShouldBeNil) })

						So(comparableLogState(&reopened.state), ShouldResemble, comparableLogState(&s.state))
						So(overlayEndAnswers(reopened), ShouldResemble, answers)

						jobs, rsr, err := reopened.recoverIncompleteJobs()
						So(err, ShouldBeNil)
						So(rsr.applied, ShouldEqual, len(want))
						So(recoverViews(jobs), ShouldResemble, want)
					})
			}
		})
	}
}

// recoverViews returns the view of each of jobs, by key.
func recoverViews(jobs []*Job) map[string]recoverView {
	views := make(map[string]recoverView, len(jobs))

	for _, job := range jobs {
		views[job.Key()] = recoverView{
			State: job.State, Attempts: job.Attempts, ReservedBy: job.ReservedBy, Cmd: job.Cmd,
			RepGroup: job.RepGroup, Priority: job.Priority, RAM: job.Requirements.RAM,
		}
	}

	return views
}

// overlayEndAnswers returns s's answers that its overlay's latest EndTimes
// (overlayEnds) feed, for every rep group ever added: its last completion time
// and whether it has history.
func overlayEndAnswers(s *logStore) map[string]overlayEndAnswer {
	rgs, err := s.retrieveRepGroups()
	So(err, ShouldBeNil)

	last, err := s.retrieveLastCompletionTimeByRepGroup(rgs)
	So(err, ShouldBeNil)

	answers := make(map[string]overlayEndAnswer, len(rgs))

	for _, rg := range rgs {
		answers[rg] = overlayEndAnswer{last: last[rg].UnixNano(), has: s.repGroupHasHistory(rg)}
	}

	return answers
}

// comparableLogState returns a copy of st in which what is equal compares
// equal: a live key's empty dep group list is nil, an overlay or replaced
// entry's EndTime has no monotonic clock reading, and each key's rep groups
// (keyRepGroups), a set kept in the order its rglookups applied in, are sorted.
// It leaves out overlayEnds, which memory may drop sooner than a replay of the
// log does once a fold commits a completion as late (spec "In-memory state of
// logStore"), giving the same answers; overlayEndAnswers compares those.
func comparableLogState(st *logState) logState {
	c := *st
	c.overlayEnds = nil
	c.segments = nil // the store's own index, compared by the queries that read it
	// counts of what the store dropped or changed since it opened, which a
	// replay starts afresh
	c.overlayDrops, c.unlookedDrops, c.lookupDrops, c.unlookedChanges = 0, 0, nil, 0
	// what history has folded of the pending keys, resolved as the folder
	// reaches them, which a reopen resolves afresh (see pendingDisagreements)
	c.pending = nil
	c.keyRepGroups = make(map[logKey][]string, len(st.keyRepGroups))

	for k, rgs := range st.keyRepGroups {
		c.keyRepGroups[k] = slices.Sorted(slices.Values(rgs))
	}

	c.live = make(map[logKey]*logLive, len(st.live))

	for k, e := range st.live {
		copied := *e
		if len(copied.index.depDeps) == 0 {
			copied.index.depDeps = nil
		}

		c.live[k] = &copied
	}

	c.overlay = make(map[logKey]*logHistory, len(st.overlay))

	for k, h := range st.overlay {
		c.overlay[k] = comparableHistory(h)
	}

	c.replaced = make(map[logKey][]*logHistory, len(st.replaced))

	for k, hs := range st.replaced {
		copied := make([]*logHistory, len(hs))
		for i, h := range hs {
			copied[i] = comparableHistory(h)
		}

		c.replaced[k] = copied
	}

	return c
}

// comparableHistory returns a copy of h whose EndTime has no monotonic clock
// reading.
func comparableHistory(h *logHistory) *logHistory {
	copied := *h
	copied.endTime = time.Unix(0, h.endTime.UnixNano())

	return &copied
}

// TestLogStoreRecoverDamage covers spec C5 tests 3 and 5: damage within a wal
// file that is not the last, or a missing wal file, is corrupt, and a store
// with a byte flipped in a wal file that is not the last is restored from its
// backup when it has one (spec E2).
func TestLogStoreRecoverDamage(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a closed log store with jobs in each of wal files 1, 2 and 3", t, func() {
		s, dir := openTestLogStore(t, ctx)

		for n := range 3 {
			if n > 0 {
				_, err := s.w.Rotate()
				So(err, ShouldBeNil)
			}

			_, err := s.storeNewJobsGuarded(ctx, testLogJobs(fmt.Sprintf("damage %d", n), "c5", 3), false, nil)
			So(err, ShouldBeNil)
		}

		So(s.close(ctx), ShouldBeNil)

		files, err := walFileNumbers(dir)
		So(err, ShouldBeNil)
		So(files, ShouldResemble, []uint32{1, 2, 3})

		Convey("with a byte flipped in file 1, the store lock is released and open's error wraps "+
			"errStoreCorrupt", func() {
			path := wal.SegmentPath(dir, 1)

			data, errr := os.ReadFile(path)
			So(errr, ShouldBeNil)

			off := wal.FrameHeader + wal.HeaderLen + (len(data)-wal.FrameHeader-wal.HeaderLen)/2
			data[off] ^= 0x01
			So(os.WriteFile(path, data, 0o600), ShouldBeNil)

			cfg := storeConfig{dbFile: dir}

			_, _, erro := openStore(ctx, cfg)
			So(erro, ShouldWrap, errStoreCorrupt)

			lock, errl := lockStore(ctx, cfg.dbFile)
			So(errl, ShouldBeNil)
			So(lock.release(), ShouldBeNil)
		})

		Convey("with a whole frame appended to file 3 holding a record of unknown type, open's error wraps "+
			"errStoreCorrupt", func() {
			rec := make([]byte, logRecordHeader)
			rec[0] = 99

			f, erro := os.OpenFile(wal.SegmentPath(dir, 3), os.O_WRONLY|os.O_APPEND, 0)
			So(erro, ShouldBeNil)

			_, errw := f.Write(wal.AppendFrame(nil, rec))
			So(errw, ShouldBeNil)
			So(f.Close(), ShouldBeNil)

			_, erro = openLogStore(ctx, dir)
			So(erro, ShouldWrap, errStoreCorrupt)
		})

		Convey("with file 2 deleted, open's error wraps errStoreCorrupt", func() {
			So(os.Remove(wal.SegmentPath(dir, 2)), ShouldBeNil)

			_, erro := openLogStore(ctx, dir)
			So(erro, ShouldWrap, errStoreCorrupt)
		})
	})

	Convey("Given a closed log store in production deployment with jobs in each of wal files 1, 2 and 3, "+
		"and its incremental backup", t, func() {
		withManualBackupTicks()

		cfg := incBackupConfig(t, internal.Production)
		s, err := openLogStoreLocked(ctx, cfg)
		So(err, ShouldBeNil)

		jobs := make([]*Job, 0, 3*3)

		for n := range 3 {
			if n > 0 {
				_, err = s.w.Rotate()
				So(err, ShouldBeNil)
			}

			jobs = append(jobs, addIncTestJobs(ctx, s, fmt.Sprintf("damage backed %d", n), 3)...)
		}

		So(s.close(ctx), ShouldBeNil)

		files, err := walFileNumbers(cfg.dbFile)
		So(err, ShouldBeNil)
		So(files, ShouldResemble, []uint32{1, 2, 3})
		So(backupParts(cfg.dbBkFile, 1), ShouldNotBeEmpty)

		Convey("with a byte flipped in file 1, open restores the backup, saying the db file was corrupt, "+
			"with every job live", func() {
			path := wal.SegmentPath(cfg.dbFile, 1)

			info, errs := os.Stat(path)
			So(errs, ShouldBeNil)

			flipByteAt(path, wal.FrameHeader+wal.HeaderLen+(info.Size()-wal.FrameHeader-wal.HeaderLen)/2)

			result := openStoreBounded(ctx, cfg)

			defer closeOpenResult(ctx, result)

			So(result.err, ShouldBeNil)
			So(result.msg, ShouldStartWith, "recreated corrupt (?) db file")

			live, _, errr := result.s.recoverIncompleteJobs()
			So(errr, ShouldBeNil)

			got, want := jobKeys(live), jobKeys(jobs)
			slices.Sort(got)
			slices.Sort(want)
			So(got, ShouldResemble, want)
			So(cfg.dbFile+storeCorruptSuffix, shouldNotExist)
		})
	})
}

// overlayEndAnswer is a rep group's overlayEndAnswers.
type overlayEndAnswer struct {
	last int64
	has  bool
}

// recoverView is what C5 test 1 compares of a live job: its key, State,
// Attempts, ReservedBy and spec fields.
type recoverView struct {
	State      JobState
	Attempts   uint32
	ReservedBy uuid.UUID
	Cmd        string
	RepGroup   string
	Priority   uint8
	RAM        int
}

// convertedWithReserved copies to a new db file boltFixtureReserved, which
// holds job, "echo reopened release" of rep group c5, reserved through a bbolt
// store with Attempts 0, and returns the log store that converts it on the
// first open (spec E1), closed when the Convey block ends.
func convertedWithReserved(ctx context.Context, t *testing.T, job *Job) *logStore {
	t.Helper()

	So(job.Key(), ShouldEqual, testDBJob("echo reopened release", "c5").Key())

	dbFile := copyBoltFixture(t, boltFixtureReserved)

	s, err := openLogStoreLocked(ctx, convertStoreConfig(dbFile))
	So(err, ShouldBeNil)
	So(filepath.Join(dbFile, storeVersionFile), shouldExist)

	Reset(func() { So(s.close(ctx), ShouldBeNil) })

	return s
}

// checkpointHoldsLive reports whether checkpoint n in dir holds a live record
// of k: a spec or state record not in its backlog, whose records each follow
// a backlog header.
func checkpointHoldsLive(dir string, n uint32, k logKey) bool {
	_, offsets, f, err := openCheckpoint(dir, n)
	So(err, ShouldBeNil)

	defer func() { So(f.Close(), ShouldBeNil) }()

	held := false

	for _, off := range offsets {
		backlog := false

		So(wal.ReadFrame(f, off, func(_ wal.Ref, rec []byte) error {
			parsed, errp := parseLogRecord(slices.Clone(rec))
			if errp != nil {
				return errp
			}

			live := !backlog && (parsed.typ == logRecSpec || parsed.typ == logRecState)
			held = held || (live && parsed.key == k)
			backlog = parsed.typ == logRecBacklog

			return nil
		}), ShouldBeNil)
	}

	return held
}

// TestLogStoreWALFromLostAtFoldedStart checks that a store whose checkpoint's
// walFrom wal file, and every one after it, is gone, with history's folded
// position at walFrom's start, as a conversion leaves it and as a fold that
// reads a checkpoint's whole backlog does, is errStoreCorrupt when no earlier
// recovery noted removing walFrom as torn: the writes those files held are
// lost, so it is not the absent file a torn header's removal leaves.
func TestLogStoreWALFromLostAtFoldedStart(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	soLostWALFromCorrupt := func(logPath string, open func() error) {
		So(open(), ShouldWrap, errStoreCorrupt)
		So(logLinesContaining(readLogFile(t, logPath), walFromAbsentLogMsg), ShouldBeEmpty)
	}

	Convey("Given a converted store with jobs added after its conversion, then closed", t, func() {
		logPath, logCtx := managerLogContext(t, ctx)

		dbFile := filepath.Join(t.TempDir(), convertDBName)
		writeConvertFixture(dbFile)

		s, ok := openStoreOf(logCtx, dbFile).(*logStore)
		So(ok, ShouldBeTrue)

		jobs := testLogJobs("added after conversion", "converted", 3)
		_, err := s.storeNewJobsGuarded(ctx, jobs, false, nil)
		So(err, ShouldBeNil)
		So(s.checkpointFrom(), ShouldEqual, convertWalFrom)
		So(s.close(ctx), ShouldBeNil)

		Convey("losing every wal file from the checkpoint's walFrom on makes the next open errStoreCorrupt, "+
			"though history's folded position is at walFrom's start", func() {
			files, errw := walFileNumbers(dbFile)
			So(errw, ShouldBeNil)
			So(files, ShouldNotBeEmpty)
			So(files[0], ShouldEqual, convertWalFrom)

			soFoldedAt(logCtx, dbFile, historyPos{file: convertWalFrom})

			for _, n := range files {
				So(os.Remove(wal.SegmentPath(dbFile, n)), ShouldBeNil)
			}

			soLostWALFromCorrupt(logPath, func() error {
				broken, _, erro := openStore(logCtx, convertStoreConfig(dbFile))
				if broken != nil {
					Reset(func() { So(broken.close(ctx), ShouldBeNil) })
				}

				return erro
			})
		})
	})

	Convey("Given a closed log store, its folder paused, whose fold read its checkpoint's whole backlog, "+
		"with jobs added after that", t, func() {
		pauseLogFolder()

		logPath, logCtx := managerLogContext(t, ctx)
		s, dir := openTestLogStore(t, logCtx)

		jobs := testLogJobs("before the checkpoint", "backlog", 3)
		_, err := s.storeNewJobsGuarded(ctx, jobs, false, nil)
		So(err, ShouldBeNil)

		start := time.Now()
		archiveTestJob(s, jobs[0], start, start.Add(time.Second))
		So(s.checkpoint(), ShouldBeNil)

		walFrom := s.checkpointFrom()

		So(s.foldNow(), ShouldBeNil)

		s.mu.RLock()
		folded := s.state.folded
		s.mu.RUnlock()

		So(folded, ShouldResemble, historyPos{file: walFrom})

		_, err = s.storeNewJobsGuarded(ctx, testLogJobs("after the fold", "backlog", 3), false, nil)
		So(err, ShouldBeNil)
		So(s.close(ctx), ShouldBeNil)

		Convey("losing every wal file from the checkpoint's walFrom on makes the next open errStoreCorrupt",
			func() {
				soFoldedAt(logCtx, dir, historyPos{file: walFrom})

				files, errw := walFileNumbers(dir)
				So(errw, ShouldBeNil)
				So(files, ShouldContain, walFrom)

				for _, n := range files {
					if n >= walFrom {
						So(os.Remove(wal.SegmentPath(dir, n)), ShouldBeNil)
					}
				}

				soLostWALFromCorrupt(logPath, func() error {
					broken, erro := openLogStore(logCtx, dir)
					if broken != nil {
						Reset(func() { So(broken.close(ctx), ShouldBeNil) })
					}

					return erro
				})
			})
	})
}

// soFoldedAt asserts that the durable folded position of the closed store in
// dir is want.
func soFoldedAt(ctx context.Context, dir string, want historyPos) {
	r := newLogStore(ctx, dir)

	folded, _, err := r.loadHistory()
	So(errors.Join(err, r.closeOpen()), ShouldBeNil)
	So(folded, ShouldResemble, want)
}
