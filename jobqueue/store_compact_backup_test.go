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

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/VertebrateResequencing/wr/internal"
	. "github.com/smartystreets/goconvey/convey"
)

// compactBackedJobs is how many jobs each batch of the tests of a backup after
// compaction completes.
const compactBackedJobs = 20

func TestCompactThenBackupTickContinues(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a closed production store whose directory backup is up to date and holds sealed segments "+
		"1 and 2, each of 20 completions", t, func() {
		pauseLogFolder()
		withManualBackupTicks()

		cfg := incBackupConfig(t, internal.Production)
		done := closedBackedStoreOfSegments(ctx, cfg, 2)
		before := segmentContents(cfg.dbBkFile)
		So(slices.Sorted(maps.Keys(before)), ShouldResemble, []uint32{1, 2})

		heldEnds := partEnds(cfg.dbBkFile)
		So(heldEnds, ShouldNotBeEmpty)

		Convey("once compacted, which merges them into one, the next start's tick continues the backup, "+
			"shipping only the merged segment and the new wal and checkpoint, then deleting the segment it "+
			"replaced", func() {
			_, err := CompactDBFileStats(cfg.dbFile, cfg.dbBkFile)
			So(err, ShouldBeNil)
			So(histNumbers(cfg.dbFile), ShouldResemble, []uint32{2})

			capture := captureLogsAtLevel("warn")
			reopened := openIncBackupStore(ctx, cfg)
			rec := recordBackupOps(reopened)

			So(reopened.backupTick(), ShouldBeNil)

			ops := rec.recorded()

			So(capture.String(), ShouldNotContainSubstring, backupStartedAgainLogMsg)
			So(opsNamed(ops, "remove", func(name string) bool { return name == storeVersionFile }), ShouldBeEmpty)
			So(opsNamed(ops, "put", isHistName), ShouldResemble, changedSegments(cfg.dbFile, before))
			So(opsNamed(ops, "put", isHistName), ShouldResemble, []string{histName(2)})
			So(opsNamed(ops, "remove", isHistName), ShouldResemble, []string{histName(1)})
			So(slices.Index(ops, "put "+histName(2)), ShouldBeLessThan, slices.Index(ops, "remove "+histName(1)))
			So(histNumbers(cfg.dbBkFile), ShouldResemble, histNumbers(cfg.dbFile))
			soNoPartShippedTwice(ops, heldEnds)

			files, errw := walFileNumbers(cfg.dbFile)
			So(errw, ShouldBeNil)
			So(files[0], ShouldEqual, reopened.ckptFrom)

			ckpts, errc := checkpointNumbers(cfg.dbFile)
			So(errc, ShouldBeNil)
			So(ckpts, ShouldResemble, []uint32{reopened.ckptFrom})

			restored := restoredBackup(cfg.dbBkFile)
			So(completeWithCmd(restored, done), ShouldResemble, jobKeys(done))

			So(filepath.Join(cfg.dbFile, mergedSegmentsFile), shouldNotExist)

			So(reopened.backupTick(), ShouldBeNil)
			So(opsNamed(rec.recorded(), "put", isHistName), ShouldBeEmpty)
		})

		Convey("with segment 1 lost from the store, not merged, the next start's ticks keep the backup's copy, "+
			"warning once, and the backup restores every completion", func() {
			So(os.Remove(histSegmentPath(cfg.dbFile, 1)), ShouldBeNil)

			capture := captureLogsAtLevel("warn")
			reopened := openIncBackupStore(ctx, cfg)
			rec := recordBackupOps(reopened)

			So(reopened.backupTick(), ShouldBeNil)
			So(reopened.backupTick(), ShouldBeNil)

			ops := rec.recorded()
			So(opsNamed(ops, "remove", isHistName), ShouldBeEmpty)
			So(opsNamed(ops, "put", isHistName), ShouldBeEmpty)
			So(histNumbers(cfg.dbBkFile), ShouldResemble, []uint32{1, 2})
			So(strings.Count(capture.String(), backupSegmentsKeptLogMsg), ShouldEqual, 1)

			restored := restoredBackup(cfg.dbBkFile)
			So(completeWithCmd(restored, done), ShouldResemble, jobKeys(done))
		})

		Convey("once compacted, a tick crashing at any op leaves a backup that restores every completion", func() {
			_, err := CompactDBFileStats(cfg.dbFile, cfg.dbBkFile)
			So(err, ShouldBeNil)

			crashes := crashAtEachFirstTickOp(ctx, t, cfg, func(*logStore) {},
				func(_ *logStore, crashCfg storeConfig, _ []string, _ bool) {
					_, errs := os.Stat(filepath.Join(crashCfg.dbBkFile, storeVersionFile))
					So(errs, ShouldBeNil)

					restored := restoredBackup(crashCfg.dbBkFile)
					So(completeWithCmd(restored, done), ShouldResemble, jobKeys(done))
				})
			So(crashes, ShouldBeGreaterThan, 0)
		})
	})

	Convey("Given a closed production store whose S3 backup is up to date and holds sealed segments 1 and 2",
		t, func() {
			pauseLogFolder()
			withManualBackupTicks()

			fake := withFakeS3Objects()
			cfg := incBackupConfig(t, internal.Production)
			cfg.dbBkFile = storeWipeS3Backup
			closedBackedStoreOfSegments(ctx, cfg, 2)

			So(s3HistKeys(fake), ShouldResemble, []string{histName(1), histName(2)})

			Convey("once compacted, the next start's tick continues the backup and deletes the replaced "+
				"segment", func() {
				_, err := CompactDBFileStats(cfg.dbFile, cfg.dbBkFile)
				So(err, ShouldBeNil)

				capture := captureLogsAtLevel("warn")
				reopened := openIncBackupStore(ctx, cfg)
				rec := recordBackupOps(reopened)

				So(reopened.backupTick(), ShouldBeNil)

				ops := rec.recorded()

				So(capture.String(), ShouldNotContainSubstring, backupStartedAgainLogMsg)
				So(opsNamed(ops, "remove", func(name string) bool { return name == storeVersionFile }),
					ShouldBeEmpty)
				So(opsNamed(ops, "put", isHistName), ShouldResemble, []string{histName(2)})
				So(s3HistKeys(fake), ShouldResemble, []string{histName(2)})
			})

			Convey("with segment 1 lost from the store, not merged, the next start's tick keeps the backup's "+
				"copy", func() {
				So(os.Remove(histSegmentPath(cfg.dbFile, 1)), ShouldBeNil)

				reopened := openIncBackupStore(ctx, cfg)
				rec := recordBackupOps(reopened)

				So(reopened.backupTick(), ShouldBeNil)
				So(opsNamed(rec.recorded(), "remove", isHistName), ShouldBeEmpty)
				So(s3HistKeys(fake), ShouldResemble, []string{histName(1), histName(2)})
			})
		})
}

func TestCompactThenBackupTickReshipsOnlyMerged(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a closed production store whose directory backup holds small sealed segments 1 and 2 and "+
		"full ones after them", t, func() {
		pauseLogFolder()
		withManualBackupTicks()
		setCompactSegmentBytes()

		cfg := incBackupConfig(t, internal.Production)
		s, err := openLogStoreLocked(ctx, cfg)
		So(err, ShouldBeNil)

		var done []*Job

		for _, batch := range []struct {
			prefix string
			n      int
		}{{"compact only first", compactBackedJobs}, {"compact only second", compactBackedJobs},
			{"compact only full", compactFullJobs}} {
			jobs := addIncTestJobs(ctx, s, batch.prefix, batch.n)
			archiveIncTestJobs(s, jobs)
			foldOverlay(s)
			So(s.backupTick(), ShouldBeNil)

			done = append(done, jobs...)
		}

		So(s.close(ctx), ShouldBeNil)

		sealed := histNumbers(cfg.dbFile)
		So(len(sealed), ShouldBeGreaterThan, 2)
		So(sealed[:2], ShouldResemble, []uint32{1, 2})
		So(histNumbers(cfg.dbBkFile), ShouldResemble, sealed)

		Convey("once compacted, which merges only 1 and 2, the next start's tick ships only segment 2 again "+
			"and deletes the backup's segment 1", func() {
			_, err = CompactDBFileStats(cfg.dbFile, cfg.dbBkFile)
			So(err, ShouldBeNil)
			So(histNumbers(cfg.dbFile), ShouldResemble, sealed[1:])

			reopened := openIncBackupStore(ctx, cfg)
			rec := recordBackupOps(reopened)

			So(reopened.backupTick(), ShouldBeNil)

			ops := rec.recorded()
			So(opsNamed(ops, "put", isHistName), ShouldResemble, []string{histName(2)})
			So(opsNamed(ops, "remove", isHistName), ShouldResemble, []string{histName(1)})
			So(histNumbers(cfg.dbBkFile), ShouldResemble, sealed[1:])

			restored := restoredBackup(cfg.dbBkFile)
			So(completeWithCmd(restored, done), ShouldResemble, jobKeys(done))
		})
	})
}

func TestCompactThenRunWithoutBackupsThenBackupTick(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a closed production store whose directory backup holds sealed segments 1 and 2, compacted "+
		"into 2, then run without backups, which deletes the wal files the backup needs", t, func() {
		pauseLogFolder()
		withManualBackupTicks()

		cfg := incBackupConfig(t, internal.Production)
		done := compactedThenRunWithoutBackups(ctx, cfg)
		So(histNumbers(cfg.dbBkFile), ShouldResemble, []uint32{1, 2})

		merged := filepath.Join(cfg.dbFile, mergedSegmentsFile)

		Convey("the next start's tick starts the backup again, ships every store segment and only then "+
			"deletes the backup's 1 and "+mergedSegmentsFile+", so a later start's tick warns of no kept "+
			"segment, and the backup restores every completion", func() {
			capture := captureLogsAtLevel("warn")

			s, err := openLogStoreLocked(ctx, cfg)
			So(err, ShouldBeNil)

			rec := recordBackupOps(s)
			So(s.backupTick(), ShouldBeNil)
			So(s.close(ctx), ShouldBeNil)

			ops := rec.recorded()

			So(capture.String(), ShouldContainSubstring, backupStartedAgainLogMsg)
			So(opsNamed(ops, "put", isHistName), ShouldResemble, histNames(histNumbers(cfg.dbFile)))
			So(opsNamed(ops, "remove", isHistName), ShouldResemble, []string{histName(1)})
			So(slices.Index(ops, "put "+histName(2)), ShouldBeLessThan, slices.Index(ops, "remove "+histName(1)))
			So(histNumbers(cfg.dbBkFile), ShouldResemble, histNumbers(cfg.dbFile))
			So(merged, shouldNotExist)

			reopened := openIncBackupStore(ctx, cfg)
			So(reopened.backupTick(), ShouldBeNil)
			So(capture.String(), ShouldNotContainSubstring, backupSegmentsKeptLogMsg)
			So(histNumbers(cfg.dbBkFile), ShouldResemble, histNumbers(cfg.dbFile))

			restored := restoredBackup(cfg.dbBkFile)
			So(completeWithCmd(restored, done), ShouldResemble, jobKeys(done))
		})

		Convey("the next start's tick failing at any op keeps "+mergedSegmentsFile+" until it has deleted the "+
			"backup's 1, and the tick after it ships every store segment again if the history step had not "+
			"run, deletes the backup's 1 and the notes, and leaves a backup that restores every completion",
			func() {
				fails := failEachFirstTickOpThenTick(ctx, t, cfg, func(kc storeConfig, failed []string) {
					if !slices.Contains(failed, "remove "+histName(1)) {
						So(filepath.Join(kc.dbFile, mergedSegmentsFile), shouldExist)
					}
				}, func(kc storeConfig, failed, retry []string) {
					if !historyStepRan(failed) {
						So(opsNamed(retry, "put", isHistName), ShouldResemble, histNames(histNumbers(kc.dbFile)))
					}

					So(histNumbers(kc.dbBkFile), ShouldResemble, histNumbers(kc.dbFile))
					So(filepath.Join(kc.dbFile, mergedSegmentsFile), shouldNotExist)

					restored := restoredBackup(kc.dbBkFile)
					So(completeWithCmd(restored, done), ShouldResemble, jobKeys(done))
				})
				So(fails, ShouldBeGreaterThan, 0)
			})
	})

	Convey("Given a closed production store whose S3 backup holds sealed segments 1 and 2, compacted into 2, "+
		"then run without backups", t, func() {
		pauseLogFolder()
		withManualBackupTicks()

		fake := withFakeS3Objects()
		cfg := incBackupConfig(t, internal.Production)
		cfg.dbBkFile = storeWipeS3Backup
		done := compactedThenRunWithoutBackups(ctx, cfg)

		Convey("the next start's tick starts the backup again, ships every store segment, deletes the "+
			"backup's 1 and "+mergedSegmentsFile+", and the backup restores every completion", func() {
			capture := captureLogsAtLevel("warn")
			reopened := openIncBackupStore(ctx, cfg)
			rec := recordBackupOps(reopened)

			So(reopened.backupTick(), ShouldBeNil)

			ops := rec.recorded()

			So(capture.String(), ShouldContainSubstring, backupStartedAgainLogMsg)
			So(opsNamed(ops, "put", isHistName), ShouldResemble, histNames(histNumbers(cfg.dbFile)))
			So(opsNamed(ops, "remove", isHistName), ShouldResemble, []string{histName(1)})
			So(s3HistKeys(fake), ShouldResemble, histNames(histNumbers(cfg.dbFile)))
			So(filepath.Join(cfg.dbFile, mergedSegmentsFile), shouldNotExist)

			restored := restoredBackup(s3BackupAsDir(t, fake))
			So(completeWithCmd(restored, done), ShouldResemble, jobKeys(done))
		})
	})
}

// compactedThenRunWithoutBackups makes the store cfg names, whose folder is
// paused, with a backup holding its sealed segments 1 and 2 (see
// closedBackedStoreOfSegments), compacts it, so that mergedSegmentsFile notes
// 1 merged into 2, then runs it without backups, completing more jobs and
// checkpointing twice, which deletes the wal files the backup needs. It
// returns every job it completed.
func compactedThenRunWithoutBackups(ctx context.Context, cfg storeConfig) []*Job {
	done := closedBackedStoreOfSegments(ctx, cfg, 2)

	_, err := CompactDBFileStats(cfg.dbFile, cfg.dbBkFile)
	So(err, ShouldBeNil)
	So(histNumbers(cfg.dbFile), ShouldResemble, []uint32{2})

	unbacked := cfg
	unbacked.dbBkFile = ""

	s, err := openLogStoreLocked(ctx, unbacked)
	So(err, ShouldBeNil)

	more := addIncTestJobs(ctx, s, "compact then unbacked", 5)
	archiveIncTestJobs(s, more)
	So(s.checkpoint(), ShouldBeNil)
	So(s.checkpoint(), ShouldBeNil)
	So(s.close(ctx), ShouldBeNil)

	So(filepath.Join(cfg.dbFile, mergedSegmentsFile), shouldExist)

	return append(done, more...)
}

// partEnds returns, by wal file number, the offset just after the last byte
// the backup directory dir holds of each wal file.
func partEnds(dir string) map[uint32]int64 {
	ends := make(map[uint32]int64)

	for _, name := range backupNames(dir) {
		n, off, ok := parseBackupPart(name)
		if !ok {
			continue
		}

		info, err := os.Stat(filepath.Join(dir, name))
		So(err, ShouldBeNil)

		ends[n] = max(ends[n], off+info.Size())
	}

	return ends
}

// changedSegments returns the names, in number order, of the sealed segments
// in dir whose content is not that of the segment of the same number in
// before.
func changedSegments(dir string, before map[uint32][]byte) []string {
	var names []string

	for n, data := range segmentContents(dir) {
		if !bytes.Equal(before[n], data) {
			names = append(names, histName(n))
		}
	}

	slices.Sort(names)

	return names
}

// segmentContents returns the content of each sealed segment in dir, by
// number.
func segmentContents(dir string) map[uint32][]byte {
	contents := make(map[uint32][]byte)

	for _, n := range histNumbers(dir) {
		data, err := os.ReadFile(histSegmentPath(dir, n))
		So(err, ShouldBeNil)

		contents[n] = data
	}

	return contents
}

// failEachFirstTickOpThenTick copies the closed store cfg names, and its
// directory backup, once for each op of a first tick: it opens the copy and
// ticks, failing that op and every later one, calls afterFail with the copy's
// config and the ops the tick made, then ticks again, failing none, and calls
// check with the copy's config, the ops the failing tick made and those the
// next made. It stops once the first tick completes, returning how many
// failed.
func failEachFirstTickOpThenTick(ctx context.Context, t *testing.T, cfg storeConfig,
	afterFail func(kc storeConfig, failed []string), check func(kc storeConfig, failed, retry []string),
) int {
	t.Helper()

	base := t.TempDir()

	for k := range incTestCrashPoints {
		kc := cfg
		kc.dbFile = filepath.Join(base, fmt.Sprintf("store%d", k))
		kc.dbBkFile = filepath.Join(base, fmt.Sprintf("backup%d", k))
		So(os.CopyFS(kc.dbFile, os.DirFS(cfg.dbFile)), ShouldBeNil)
		So(os.CopyFS(kc.dbBkFile, os.DirFS(cfg.dbBkFile)), ShouldBeNil)

		s, err := openLogStoreLocked(ctx, kc)
		So(err, ShouldBeNil)

		rec := newRecordingTarget(dirTarget{path: kc.dbBkFile}, k)
		retargetBackup(s, rec)

		errt := s.backupTick()
		if errt == nil {
			So(s.close(ctx), ShouldBeNil)

			return k
		}

		So(errt, ShouldWrap, errIncTestCrash)

		failed := rec.recorded()
		afterFail(kc, failed)

		rec.mu.Lock()
		rec.failAt = -1
		rec.mu.Unlock()

		So(s.backupTick(), ShouldBeNil)
		check(kc, failed, rec.recorded())
		So(s.close(ctx), ShouldBeNil)
	}

	So(fmt.Sprintf("no tick completed in %d tries", incTestCrashPoints), ShouldBeEmpty)

	return incTestCrashPoints
}

// historyStepRan reports whether ops, a tick's after it started the backup of
// compactedThenRunWithoutBackups again, include its history step's last op
// on the backup: the sync after it deleted the backup's segment 1.
func historyStepRan(ops []string) bool {
	i := slices.Index(ops, "remove "+histName(1))

	return i >= 0 && i < len(ops)-1
}

// histName returns the file name of sealed segment n.
func histName(n uint32) string {
	return filepath.Base(histSegmentPath("", n))
}

// soNoPartShippedTwice asserts that no wal part ops put starts before the end
// of what the backup held of its wal file, held, so that none repeats a byte.
func soNoPartShippedTwice(ops []string, held map[uint32]int64) {
	var repeated []string

	for _, name := range opsNamed(ops, "put", isPart) {
		if n, off, _ := parseBackupPart(name); off < held[n] {
			repeated = append(repeated, name)
		}
	}

	So(repeated, ShouldBeEmpty)
}

// s3HistKeys returns the names, sorted, of the sealed segments under the
// production backup key in fake.
func s3HistKeys(fake *fakeS3Objects) []string {
	var names []string

	for _, key := range fake.keys() {
		name, ok := strings.CutPrefix(key, storeWipeS3ProdKey+"/")
		if ok && isHistName(name) {
			names = append(names, name)
		}
	}

	return names
}

// isHistName reports whether name is a sealed segment's.
func isHistName(name string) bool {
	_, ok := histSegmentNumber(name)

	return ok
}
