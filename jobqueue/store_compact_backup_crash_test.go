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
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/VertebrateResequencing/wr/internal"
	. "github.com/smartystreets/goconvey/convey"
)

// compactCrash is a point at which a test kills `wr manager compact`'s merge
// of a run of segments: at, its compactPoint, and, at compactAtMerged, whether
// it had yet to note the segments it replaces, and those it had deleted.
type compactCrash struct {
	name    string
	at      compactPoint
	unnoted bool
	deleted []uint32
}

func TestCompactKilledMidDeletesThenBackupTick(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a closed production store whose directory backup is up to date and holds sealed segments "+
		"1, 2 and 3, each of 20 completions", t, func() {
		pauseLogFolder()
		withManualBackupTicks()

		cfg := incBackupConfig(t, internal.Production)
		done := closedBackedStoreOfSegments(ctx, cfg, 3)
		So(histNumbers(cfg.dbBkFile), ShouldResemble, []uint32{1, 2, 3})

		Convey("a compaction merging them into 3, killed once it has deleted segment 1, leaves a store whose "+
			"next tick ships the merged 3 before deleting the backup's 1, keeping 2, and the backup restores "+
			"every completion", func() {
			killCompaction(cfg, compactCrash{at: compactAtMerged, deleted: []uint32{1}})
			So(histNumbers(cfg.dbFile), ShouldResemble, []uint32{2, 3})

			reopened := openIncBackupStore(ctx, cfg)
			rec := recordBackupOps(reopened)

			So(reopened.backupTick(), ShouldBeNil)

			restored := restoredBackup(cfg.dbBkFile)
			So(len(completeWithCmd(restored, done)), ShouldEqual, len(done))

			ops := rec.recorded()
			So(opsNamed(ops, "put", isHistName), ShouldResemble, []string{histName(3)})
			So(opsNamed(ops, "remove", isHistName), ShouldResemble, []string{histName(1)})
			So(slices.Index(ops, "put "+histName(3)), ShouldBeLessThan, slices.Index(ops, "remove "+histName(1)))
			So(histNumbers(cfg.dbBkFile), ShouldResemble, []uint32{2, 3})
			So(completeWithCmd(restored, done), ShouldResemble, jobKeys(done))
		})

		conveyEachCompactCrash(ctx, cfg, 3, done)

		Convey("a compaction killed once it has deleted segment 1, then a tick crashing at any op, leaves a "+
			"backup that restores every completion", func() {
			killCompaction(cfg, compactCrash{at: compactAtMerged, deleted: []uint32{1}})

			crashes := crashAtEachFirstTickOp(ctx, t, cfg, func(*logStore) {},
				func(_ *logStore, crashCfg storeConfig, _ []string, _ bool) {
					restored := restoredBackup(crashCfg.dbBkFile)
					So(completeWithCmd(restored, done), ShouldResemble, jobKeys(done))
				})
			So(crashes, ShouldBeGreaterThan, 0)
		})
	})

	Convey("Given a closed production store whose directory backup is up to date and holds sealed segments "+
		"1 and 2", t, func() {
		pauseLogFolder()
		withManualBackupTicks()

		cfg := incBackupConfig(t, internal.Production)
		done := closedBackedStoreOfSegments(ctx, cfg, 2)

		conveyEachCompactCrash(ctx, cfg, 2, done)
	})

	Convey("Given a closed production store whose S3 backup is up to date and holds sealed segments 1, 2 and 3",
		t, func() {
			pauseLogFolder()
			withManualBackupTicks()

			fake := withFakeS3Objects()
			cfg := incBackupConfig(t, internal.Production)
			cfg.dbBkFile = storeWipeS3Backup
			done := closedBackedStoreOfSegments(ctx, cfg, 3)

			So(s3HistKeys(fake), ShouldResemble, []string{histName(1), histName(2), histName(3)})

			Convey("a compaction killed once it has deleted segment 1 leaves a store whose next tick ships the "+
				"merged 3 before deleting the backup's 1, and the backup restores every completion", func() {
				killCompaction(cfg, compactCrash{at: compactAtMerged, deleted: []uint32{1}})

				reopened := openIncBackupStore(ctx, cfg)
				rec := recordBackupOps(reopened)

				So(reopened.backupTick(), ShouldBeNil)

				ops := rec.recorded()
				So(opsNamed(ops, "put", isHistName), ShouldResemble, []string{histName(3)})
				So(opsNamed(ops, "remove", isHistName), ShouldResemble, []string{histName(1)})
				So(slices.Index(ops, "put "+histName(3)), ShouldBeLessThan,
					slices.Index(ops, "remove "+histName(1)))
				So(s3HistKeys(fake), ShouldResemble, []string{histName(2), histName(3)})

				restored := restoredBackup(s3BackupAsDir(t, fake))
				So(completeWithCmd(restored, done), ShouldResemble, jobKeys(done))
			})
		})
}

// closedBackedStoreOfSegments makes the store cfg names, whose folder is
// paused: k batches of 20 completions, each folded into its own sealed
// segment, numbered 1 to k, with a tick after each but the last, then a close,
// whose final tick ships the last. It returns the completed jobs.
func closedBackedStoreOfSegments(ctx context.Context, cfg storeConfig, k int) []*Job {
	sizes := make([]int, k)
	for i := range sizes {
		sizes[i] = compactBackedJobs
	}

	return closedBackedStoreOfSizes(ctx, cfg, sizes...)
}

// closedBackedStoreOfSizes is closedBackedStoreOfSegments with a batch of each
// of sizes completions.
func closedBackedStoreOfSizes(ctx context.Context, cfg storeConfig, sizes ...int) []*Job {
	s, err := openLogStoreLocked(ctx, cfg)
	So(err, ShouldBeNil)

	var done []*Job

	want := make([]uint32, 0, len(sizes))

	for i, size := range sizes {
		jobs := addIncTestJobs(ctx, s, fmt.Sprintf("compact backup batch %d", i), size)
		archiveIncTestJobs(s, jobs)
		foldOverlay(s)

		if i < len(sizes)-1 {
			So(s.backupTick(), ShouldBeNil)
		}

		done = append(done, jobs...)
		want = append(want, uint32(i+1))
	}

	So(s.close(ctx), ShouldBeNil)
	So(histNumbers(cfg.dbFile), ShouldResemble, want)

	return done
}

// conveyEachCompactCrash conveys, for each compactCrash of a merge of the
// sealed segments 1 to k of the closed store cfg names, with a directory
// backup holding them, that the next start's tick deletes from the backup only
// the segments the crash deleted from the store, each after shipping k, the
// segment they were merged into, leaving a backup that holds the segments the
// store does and restores done, every completion.
func conveyEachCompactCrash(ctx context.Context, cfg storeConfig, k int, done []*Job) {
	merged := uint32(k) //nolint:gosec // k is small

	for _, crash := range compactCrashes(k) {
		Convey("a compaction merging them into "+histName(merged)+" killed "+crash.name+" leaves a store whose "+
			"next tick deletes only those from the backup, after shipping the merged segment", func() {
			killCompaction(cfg, crash)

			ops := tickReopened(ctx, cfg)

			restored := restoredBackup(cfg.dbBkFile)
			So(completeWithCmd(restored, done), ShouldResemble, jobKeys(done))

			removed := opsNamed(ops, "remove", isHistName)
			So(removed, ShouldResemble, histNames(crash.deleted))
			So(histNumbers(cfg.dbBkFile), ShouldResemble, histNumbers(cfg.dbFile))

			if len(removed) > 0 {
				So(slices.Index(ops, "put "+histName(merged)), ShouldBeBetween, -1,
					slices.Index(ops, "remove "+removed[0]))
			}
		})
	}
}

// tickReopened opens the closed store cfg names, closed when the Convey block
// ends, and makes one tick, returning the ops it made on the backup.
func tickReopened(ctx context.Context, cfg storeConfig) []string {
	reopened := openIncBackupStore(ctx, cfg)
	rec := recordBackupOps(reopened)

	So(reopened.backupTick(), ShouldBeNil)

	return rec.recorded()
}

// histNames returns the file names of sealed segments numbers.
func histNames(numbers []uint32) []string {
	if len(numbers) == 0 {
		return nil
	}

	names := make([]string, len(numbers))

	for i, n := range numbers {
		names[i] = histName(n)
	}

	return names
}

// s3BackupAsDir copies the objects under the production backup key in fake to
// a new temporary directory, as a directory backup, and returns its path.
func s3BackupAsDir(t *testing.T, fake *fakeS3Objects) string {
	t.Helper()

	dir := t.TempDir()

	for key, data := range fake.held() {
		if name, ok := strings.CutPrefix(key, storeWipeS3ProdKey+"/"); ok {
			So(os.WriteFile(filepath.Join(dir, name), []byte(data), dbFilePermission), ShouldBeNil)
		}
	}

	return dir
}

func TestCompactTwiceThenBackupTick(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a closed production store whose directory backup is up to date and holds small sealed "+
		"segments 1 to 4, compacted with a limit that merges 1 and 2 into 2, and 3 and 4 into 4", t, func() {
		pauseLogFolder()
		withManualBackupTicks()

		cfg := incBackupConfig(t, internal.Production)
		done := closedBackedStoreOfSegments(ctx, cfg, 4)

		raws := segmentRaws(cfg.dbFile)
		pairs := max(raws[1]+raws[2], raws[3]+raws[4])
		So(raws[1]+raws[2]+raws[3], ShouldBeGreaterThan, pairs)

		logHistSegmentBytes.Store(pairs)
		Reset(func() { logHistSegmentBytes.Store(0) })

		_, err := CompactDBFileStats(cfg.dbFile, cfg.dbBkFile)
		So(err, ShouldBeNil)
		So(histNumbers(cfg.dbFile), ShouldResemble, []uint32{2, 4})

		raws = segmentRaws(cfg.dbFile)
		logHistSegmentBytes.Store(raws[2] + raws[4] + 1)

		Convey("then compacted again, merging 2 and 4 into 4, the next start's tick ships 4 and only then "+
			"deletes the backup's 1, 2 and 3, and the backup restores every completion", func() {
			_, err = CompactDBFileStats(cfg.dbFile, cfg.dbBkFile)
			So(err, ShouldBeNil)
			So(histNumbers(cfg.dbFile), ShouldResemble, []uint32{4})

			ops := tickReopened(ctx, cfg)
			So(opsNamed(ops, "put", isHistName), ShouldResemble, []string{histName(4)})
			So(opsNamed(ops, "remove", isHistName), ShouldResemble, []string{histName(1), histName(2), histName(3)})
			So(slices.Index(ops, "put "+histName(4)), ShouldBeLessThan, slices.Index(ops, "remove "+histName(1)))
			So(histNumbers(cfg.dbBkFile), ShouldResemble, []uint32{4})
			So(filepath.Join(cfg.dbFile, mergedSegmentsFile), shouldNotExist)

			restored := restoredBackup(cfg.dbBkFile)
			So(completeWithCmd(restored, done), ShouldResemble, jobKeys(done))
		})

		Convey("then compacted again, killed before deleting 2, the next start's tick ships 4 and only then "+
			"deletes the backup's 1 and 3, and the backup restores every completion", func() {
			killCompaction(cfg, compactCrash{at: compactAtMerged})
			So(histNumbers(cfg.dbFile), ShouldResemble, []uint32{2, 4})

			ops := tickReopened(ctx, cfg)
			So(opsNamed(ops, "put", isHistName), ShouldResemble, []string{histName(4)})
			So(opsNamed(ops, "remove", isHistName), ShouldResemble, []string{histName(1), histName(3)})
			So(slices.Index(ops, "put "+histName(4)), ShouldBeLessThan, slices.Index(ops, "remove "+histName(1)))
			So(histNumbers(cfg.dbBkFile), ShouldResemble, []uint32{2, 4})

			restored := restoredBackup(cfg.dbBkFile)
			So(completeWithCmd(restored, done), ShouldResemble, jobKeys(done))
		})

		Convey("with 2 then lost from the store some other way, the next start's tick keeps the backup's 1, "+
			"whose merged segment the store lacks, and 2, deleting only 3, and the backup restores every "+
			"completion", func() {
			So(os.Remove(histSegmentPath(cfg.dbFile, 2)), ShouldBeNil)
			So(syncDir(cfg.dbFile), ShouldBeNil)

			ops := tickReopened(ctx, cfg)

			restored := restoredBackup(cfg.dbBkFile)
			So(len(completeWithCmd(restored, done)), ShouldEqual, len(done))
			So(completeWithCmd(restored, done), ShouldResemble, jobKeys(done))
			So(opsNamed(ops, "remove", isHistName), ShouldResemble, []string{histName(3)})
			So(histNumbers(cfg.dbBkFile), ShouldResemble, []uint32{1, 2, 4})
		})
	})
}

// segmentRaws returns the raw bytes of each sealed segment in dir, by number
// (see readSegmentRaw).
func segmentRaws(dir string) map[uint32]int64 {
	raws := make(map[uint32]int64)

	for _, n := range histNumbers(dir) {
		raw, err := readSegmentRaw(dir, n)
		So(err, ShouldBeNil)

		raws[n] = raw.raw
	}

	return raws
}

func TestCompactOntoLeftoverInputThenBackupTick(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a closed production store whose directory backup holds a full sealed segment 1 and small "+
		"2 and 3, a compaction merging 2 and 3 into 3, killed before deleting 2, then one merging 1 and the "+
		"leftover 2 into 2", t, func() {
		pauseLogFolder()
		withManualBackupTicks()

		cfg := incBackupConfig(t, internal.Production)
		done := closedBackedStoreOfSizes(ctx, cfg, 3*compactBackedJobs, compactBackedJobs, compactBackedJobs)

		raws := segmentRaws(cfg.dbFile)
		So(raws[1], ShouldBeGreaterThanOrEqualTo, raws[2]+raws[3])

		logHistSegmentBytes.Store(raws[2] + raws[3])
		Reset(func() { logHistSegmentBytes.Store(0) })

		killCompaction(cfg, compactCrash{at: compactAtMerged})
		So(histNumbers(cfg.dbFile), ShouldResemble, []uint32{1, 2, 3})

		raws = segmentRaws(cfg.dbFile)
		logHistSegmentBytes.Store(raws[1] + raws[2])

		_, err := CompactDBFileStats(cfg.dbFile, cfg.dbBkFile)
		So(err, ShouldBeNil)
		So(histNumbers(cfg.dbFile), ShouldResemble, []uint32{2, 3})

		notes, err := os.ReadFile(filepath.Join(cfg.dbFile, mergedSegmentsFile))
		So(err, ShouldBeNil)
		So(string(notes), ShouldEqual, "00000001 00000002\n00000002 00000003\n")

		Convey("the next start's ticks keep the backup's 1, as 2, which it was merged into, is noted as "+
			"merged into 3, warning once, and the backup restores every completion", func() {
			capture := captureLogsAtLevel("warn")
			reopened := openIncBackupStore(ctx, cfg)
			rec := recordBackupOps(reopened)

			So(reopened.backupTick(), ShouldBeNil)
			So(reopened.backupTick(), ShouldBeNil)
			So(opsNamed(rec.recorded(), "remove", isHistName), ShouldBeEmpty)
			So(histNumbers(cfg.dbBkFile), ShouldResemble, []uint32{1, 2, 3})
			So(strings.Count(capture.String(), backupSegmentsKeptLogMsg), ShouldEqual, 1)

			restored := restoredBackup(cfg.dbBkFile)
			So(completeWithCmd(restored, done), ShouldResemble, jobKeys(done))
		})
	})
}

// compactCrashes returns each compactCrash of a merge of segments 1 to k: before
// its rename, after it but before its note, and after its note, having
// deleted each subset of the segments it replaces, in whatever order.
func compactCrashes(k int) []compactCrash {
	crashes := make([]compactCrash, 0, 2+1<<(k-1))
	crashes = append(crashes,
		compactCrash{name: "before its rename", at: compactAtRename},
		compactCrash{name: "after its rename, before its note", at: compactAtMerged, unnoted: true})

	for mask := range 1 << (k - 1) {
		var deleted []uint32

		for n := range k - 1 {
			if mask&(1<<n) != 0 {
				deleted = append(deleted, uint32(n+1))
			}
		}

		crashes = append(crashes, compactCrash{name: fmt.Sprintf("after its note, having deleted %v", deleted),
			at: compactAtMerged, deleted: deleted})
	}

	return crashes
}

// killCompaction compacts the closed store cfg names, as `wr manager compact`
// would, killing its merge at crash.
func killCompaction(cfg storeConfig, crash compactCrash) {
	setCompactHook(func(at compactPoint) error {
		if at != crash.at {
			return nil
		}

		if crash.unnoted {
			So(os.Remove(filepath.Join(cfg.dbFile, mergedSegmentsFile)), ShouldBeNil)
		}

		return errIncTestCrash
	})

	_, err := CompactDBFileStats(cfg.dbFile, cfg.dbBkFile)
	So(err, ShouldWrap, errIncTestCrash)

	logCompactHook.Store(nil)

	for _, n := range crash.deleted {
		So(os.Remove(histSegmentPath(cfg.dbFile, n)), ShouldBeNil)
	}

	So(syncDir(cfg.dbFile), ShouldBeNil)
}

func TestCompactBackupMergedNotes(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a closed production store whose directory backup holds sealed segments 1, 2 and 3, "+
		"compacted into 3", t, func() {
		pauseLogFolder()
		withManualBackupTicks()

		cfg := incBackupConfig(t, internal.Production)
		done := closedBackedStoreOfSegments(ctx, cfg, 3)

		_, err := CompactDBFileStats(cfg.dbFile, cfg.dbBkFile)
		So(err, ShouldBeNil)
		So(histNumbers(cfg.dbFile), ShouldResemble, []uint32{3})

		merged := filepath.Join(cfg.dbFile, mergedSegmentsFile)
		before := segmentContents(cfg.dbBkFile)

		for _, line := range []string{
			"00000001 00000001\n", "00000002 00000001\n", "00000001 00000003 00000004\n", "00000001 x\n",
			"00000001 00000003garbage\n", "x 00000003\n", "\n",
		} {
			Convey(fmt.Sprintf("with %s holding %q, a tick fails naming it under the db file, leaving the "+
				"backup's segments", mergedSegmentsFile, line), func() {
				plantFileHolding(merged, line)

				s := openIncBackupStore(ctx, cfg)
				err := s.backupTick()
				So(err, ShouldNotBeNil)
				So(err.Error(), ShouldStartWith, fmt.Sprintf("%s holds %q, not a history segment number: ", merged,
					line))
				So(segmentContents(cfg.dbBkFile), ShouldResemble, before)
			})
		}

		Convey("with "+mergedSegmentsFile+" noting 1 and 2 but not the segment they were merged into, the next "+
			"start's ticks keep the backup's 1 and 2, warning once, and the backup restores every completion",
			func() {
				plantFileHolding(merged, "00000001\n00000002\n")

				capture := captureLogsAtLevel("warn")
				reopened := openIncBackupStore(ctx, cfg)
				rec := recordBackupOps(reopened)

				So(reopened.backupTick(), ShouldBeNil)
				So(reopened.backupTick(), ShouldBeNil)
				So(opsNamed(rec.recorded(), "remove", isHistName), ShouldBeEmpty)
				So(histNumbers(cfg.dbBkFile), ShouldResemble, []uint32{1, 2, 3})
				So(strings.Count(capture.String(), backupSegmentsKeptLogMsg), ShouldEqual, 1)

				restored := restoredBackup(cfg.dbBkFile)
				So(completeWithCmd(restored, done), ShouldResemble, jobKeys(done))
			})
	})
}
