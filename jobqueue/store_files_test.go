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

// Tests that the log store's periodic work never lists its directory, which
// every sealed history segment grows.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/VertebrateResequencing/wr/internal"
	"github.com/VertebrateResequencing/wr/jobqueue/wal"
	. "github.com/smartystreets/goconvey/convey"
)

// errRecordFileListsRename is the error a checkpoint's failed rename returns.
var errRecordFileListsRename = errors.New("rename failed")

func TestLogStoreDirectoryReadCost(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a log store with incremental backups whose tick has shipped a sealed history segment", t, func() {
		withManualBackupTicks()
		pauseLogFolder()

		cfg := incBackupConfig(t, internal.Production)
		s := openIncBackupStore(ctx, cfg)

		jobs := addIncTestJobs(ctx, s, "dir read sealed", 10)
		archiveIncTestJobs(s, jobs)
		foldOverlay(s)
		So(s.backupTick(), ShouldBeNil)

		Convey("its folds, checkpoints, seals and backup ticks list no directory, and the store and its backup "+
			"hold every job they made complete", func() {
			reads := countStoreDirReads()

			for i := range 3 {
				added := addIncTestJobs(ctx, s, fmt.Sprintf("dir read %d", i), 10)
				So(s.foldNow(), ShouldBeNil)

				archiveIncTestJobs(s, added)
				So(s.checkpoint(), ShouldBeNil)
				foldOverlay(s)
				So(s.backupTick(), ShouldBeNil)

				jobs = append(jobs, added...)
			}

			So(reads.Load(), ShouldEqual, 0)
			So(s.checkpointFrom(), ShouldBeGreaterThan, 1)
			So(wal.SegmentPath(s.dir, 1), shouldNotExist)
			So(completeWithCmd(s, jobs), ShouldResemble, jobKeys(jobs))
			So(completeWithCmd(restoredBackup(cfg.dbBkFile), jobs), ShouldResemble, jobKeys(jobs))
		})
	})
}

// countStoreDirReads counts the store's directory listings (see readStoreDir)
// until the Convey block ends.
func countStoreDirReads() *atomic.Int64 {
	reads := new(atomic.Int64)
	count := func() { reads.Add(1) }

	logDirReadHook.Store(&count)

	Reset(func() { logDirReadHook.Store(nil) })

	return reads
}

func TestLogStoreRecordFileLists(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a new log store with incremental backups whose wal files rotate at 64KiB, its folder paused, "+
		"whose writer rotates more than once before its first fold", t, func() {
		smallWALSegments()
		withManualBackupTicks()
		pauseLogFolder()

		cfg := incBackupConfig(t, internal.Production)
		s := openIncBackupStore(ctx, cfg)
		So(s.backupTick(), ShouldBeNil)

		jobs := addRotatingJobs(ctx, s, "lists first", 2)
		So(walFilesIn(s.dir), ShouldHaveLength, 3)

		Convey("a tick ships every record of the files it rotated to", func() {
			So(s.backupTick(), ShouldBeNil)
			So(liveIn(restoredBackup(cfg.dbBkFile), jobs), ShouldResemble, jobKeys(jobs))
		})

		Convey("folds, checkpoints and ticks keep its lists of wal and checkpoint files those in its "+
			"directory, and it holds every job after it reopens", func() {
			archived := make([]*Job, 0, 30)

			for i := range 3 {
				added := addRotatingJobs(ctx, s, fmt.Sprintf("lists %d", i), 1)
				archiveIncTestJobs(s, added[:10])

				So(s.foldNow(), ShouldBeNil)
				soListsMatchDir(s)

				So(s.checkpoint(), ShouldBeNil)
				soListsMatchDir(s)

				foldOverlay(s)
				So(s.backupTick(), ShouldBeNil)
				soListsMatchDir(s)

				jobs, archived = append(jobs, added[10:]...), append(archived, added[:10]...)
			}

			So(wal.SegmentPath(s.dir, 1), shouldNotExist)

			reopened := reopenIncBackupStore(ctx, s, cfg)
			soListsMatchDir(reopened)
			So(liveIn(reopened, jobs), ShouldResemble, jobKeys(jobs))
			So(completeWithCmd(reopened, archived), ShouldResemble, jobKeys(archived))
		})
	})

	Convey("Given a log store whose checkpoint fails to delete a wal file before its cut", t, func() {
		pauseLogFolder()

		s, dir := openTestLogStore(t, ctx)

		_, err := s.storeNewJobsGuarded(ctx, testLogJobs("lists undeleted", "lists", 10), false, nil)
		So(err, ShouldBeNil)

		first, _ := s.w.Durable()
		path := wal.SegmentPath(dir, first)

		// Once the checkpoint has merged the file, a non-empty directory in
		// its place makes its delete fail.
		blocking := func() error {
			logCheckpointRenameHook.Store(nil)

			return errors.Join(os.Remove(path), os.Mkdir(path, 0o700),
				os.WriteFile(filepath.Join(path, "x"), nil, dbFilePermission))
		}

		logCheckpointRenameHook.Store(&blocking)

		Reset(func() { logCheckpointRenameHook.Store(nil) })

		So(s.checkpoint(), ShouldNotBeNil)
		So(s.checkpointFrom(), ShouldBeGreaterThan, first)

		Convey("the next checkpoint deletes it once it can be", func() {
			So(os.Remove(filepath.Join(path, "x")), ShouldBeNil)
			So(s.checkpoint(), ShouldBeNil)
			So(path, shouldNotExist)
			soListsMatchDir(s)
		})
	})

	Convey("Given a log store with incremental backups, its folder paused, whose checkpoint fails to rename "+
		"its file into place", t, func() {
		withManualBackupTicks()
		pauseLogFolder()

		cfg := incBackupConfig(t, internal.Production)
		s := openIncBackupStore(ctx, cfg)

		jobs := addIncTestJobs(ctx, s, "lists unrenamed", 10)
		So(s.checkpoint(), ShouldBeNil)
		foldOverlay(s)
		So(s.backupTick(), ShouldBeNil)

		failing := func() error {
			logCheckpointRenameHook.Store(nil)

			return errRecordFileListsRename
		}

		logCheckpointRenameHook.Store(&failing)

		Reset(func() { logCheckpointRenameHook.Store(nil) })

		jobs = append(jobs, addIncTestJobs(ctx, s, "lists unrenamed failed", 10)...)
		So(s.checkpoint(), ShouldNotBeNil)

		Convey("later checkpoints and ticks succeed, delete the wal files they make redundant, and its backup "+
			"holds every job", func() {
			for i := range 2 {
				jobs = append(jobs, addIncTestJobs(ctx, s, fmt.Sprintf("lists unrenamed %d", i), 10)...)
				So(s.foldNow(), ShouldBeNil)
				So(s.checkpoint(), ShouldBeNil)
				foldOverlay(s)
				So(s.backupTick(), ShouldBeNil)
			}

			So(walFilesIn(s.dir), ShouldHaveLength, 1)
			So(liveIn(restoredBackup(cfg.dbBkFile), jobs), ShouldResemble, jobKeys(jobs))
		})
	})
}

// addRotatingJobs adds jobs named for prefix to s, 100 at a time, until its
// writer has rotated to rotations more wal files, and returns them.
func addRotatingJobs(ctx context.Context, s *logStore, prefix string, rotations int) []*Job {
	first, _ := s.w.Durable()

	var jobs []*Job

	for i := 0; ; i++ {
		if durFile, _ := s.w.Durable(); durFile >= first+uint32(rotations) { //nolint:gosec // a small count
			return jobs
		}

		jobs = append(jobs, addIncTestJobs(ctx, s, fmt.Sprintf("%s %d", prefix, i), 100)...)
	}
}

// soListsMatchDir asserts that s's lists of its wal and checkpoint files are
// those in its directory, as they are once a fold, checkpoint or tick has
// noted the wal files its writer has made.
func soListsMatchDir(s *logStore) {
	So(s.walFiles(), ShouldResemble, walFilesIn(s.dir))

	ckpts, err := checkpointNumbers(s.dir)
	So(err, ShouldBeNil)

	s.ckptMu.Lock()
	listed := slices.Clone(s.ckptNums)
	s.ckptMu.Unlock()

	So(listed, ShouldResemble, ckpts)
}

// walFilesIn returns the numbers of the wal files in dir.
func walFilesIn(dir string) []uint32 {
	files, err := walFileNumbers(dir)
	So(err, ShouldBeNil)

	return files
}

// reopenIncBackupStore closes s and opens the log store cfg names again,
// closed when the Convey block ends.
func reopenIncBackupStore(ctx context.Context, s *logStore, cfg storeConfig) *logStore {
	So(s.close(ctx), ShouldBeNil)

	return openIncBackupStore(ctx, cfg)
}
