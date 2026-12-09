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

// Tests that a file named as a store's numbered file, but not exactly as wr
// writes that number (upper-case hex, a signed offset, or number 0, as wr
// numbers these files from 1), is a file no store writes, in a store's
// directory and in its backup.

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/VertebrateResequencing/wr/clog"
	. "github.com/smartystreets/goconvey/convey"
)

// nameExactTestContent is what TestStoreNamesMatchedExactly's foreign files
// hold.
const nameExactTestContent = "precious\n"

// nameExactTestLaterJobs is how many jobs TestStoreNamesMatchedExactly adds
// after the backup was made.
const nameExactTestLaterJobs = 3

// nameExactTestFiles are names spelling the number of a wal file, a part of
// one, a checkpoint or a sealed history segment other than as wr writes it:
// in upper case, with a sign, with a digit too many, as an offset past the
// largest a file can have, or as number 0, which wr never writes.
var nameExactTestFiles = []string{ //nolint:gochecknoglobals // A fixed table.
	"0000000A.wal", "0000000a.wal.000000000000000A", "00000001.wal.+00000000000000a", "0000000A.ckpt",
	"0000000A.hist", "000000001.wal", "00000001.wal.ffffffffffffffff",
	"00000000.wal", "00000000.wal.0000000000000000", "00000000.ckpt", "00000000.hist",
}

// nameExactTestTmps are the names of nameExactTestFiles' kinds followed by
// .tmp, which recovery would delete as a store's leftovers.
var nameExactTestTmps = []string{ //nolint:gochecknoglobals // A fixed table.
	"0000000A.wal.tmp", "0000000A.ckpt.tmp", "0000000A.hist.tmp",
	"00000000.wal.tmp", "00000000.ckpt.tmp", "00000000.hist.tmp",
}

func TestStoreNamesMatchedExactly(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey(fmt.Sprintf("Given a closed log store holding a job, with a copy of it as its backup "+
		"directory, and %d more jobs stored since", nameExactTestLaterJobs), t, func() {
		cfg, dir := logStoreOpenConfig(t)
		closedLogStoreWithBackup(ctx, cfg)

		s, err := openLogStoreLocked(ctx, cfg)
		So(err, ShouldBeNil)

		jobs := addIncTestJobs(ctx, s, "names matched exactly", nameExactTestLaterJobs)
		before := snapshotOf(s)
		So(s.close(ctx), ShouldBeNil)

		for _, name := range slices.Concat(nameExactTestFiles, nameExactTestTmps) {
			foreign := filepath.Join(cfg.dbFile, name)

			Convey("and "+name+" planted in its directory", func() {
				plantFileHolding(foreign, nameExactTestContent)

				Convey("with no backup, an open keeps every job and the file", func() {
					cfg.dbBkFile = filepath.Join(dir, "absent")

					soOpensKeeping(ctx, cfg, before, jobs, foreign)
				})

				Convey("with its backup, an open restores nothing, keeping every job and the file", func() {
					soOpensKeeping(ctx, cfg, before, jobs, foreign)
				})

				Convey("damaged, with its backup, an open fails naming it, restoring nothing", func() {
					So(os.Remove(filepath.Join(cfg.dbFile, storeVersionFile)), ShouldBeNil)

					result := openRestoring(ctx, cfg)
					So(result.err, ShouldWrap, errDamagedStoreHoldsForeign)
					So(result.err.Error(), ShouldContainSubstring, "holds "+name+", which no store writes")
					soHoldsContent(foreign, nameExactTestContent)
				})
			})
		}

		Convey("with each .tmp planted in its directory, an open keeps them, warning that it did", func() {
			for _, name := range nameExactTestTmps {
				plantFileHolding(filepath.Join(cfg.dbFile, name), nameExactTestContent)
			}

			capture := captureLogsAtLevel("warn")

			Reset(clog.ToDefault)

			result := openRestoring(ctx, cfg)
			So(result.err, ShouldBeNil)

			kept := logLinesContaining(capture.String(), storeForeignTmpKeptLogMsg)
			So(kept, ShouldHaveLength, 1)
			soNamesEach(kept[0], nameExactTestTmps)
		})
	})

	Convey("Given a closed log store whose wal files a checkpoint has made redundant", t, func() {
		cfg, dir := logStoreOpenConfig(t)
		closedLogStoreWithBackup(ctx, cfg)
		cfg.dbBkFile = filepath.Join(dir, "absent")

		s, err := openLogStoreLocked(ctx, cfg)
		So(err, ShouldBeNil)

		jobs := addIncTestJobs(ctx, s, "names matched exactly, checkpointed", nameExactTestLaterJobs)
		So(s.checkpoint(), ShouldBeNil)
		before := snapshotOf(s)
		So(s.close(ctx), ShouldBeNil)

		for _, name := range slices.Concat(nameExactTestFiles, nameExactTestTmps) {
			Convey("and "+name+" planted in its directory, an open keeps every job and the file", func() {
				foreign := filepath.Join(cfg.dbFile, name)
				plantFileHolding(foreign, nameExactTestContent)

				soOpensKeeping(ctx, cfg, before, jobs, foreign)
			})
		}
	})

	for _, form := range localNamesBackupForms {
		Convey("Given a log store holding jobs and a checkpoint, backing up to a "+form.name, t, func() {
			withManualBackupTicks()

			b := form.make(t)
			s := openIncBackupStore(ctx, b.cfg)
			jobs := addIncTestJobs(ctx, s, "names matched exactly", nameExactTestLaterJobs)
			So(s.checkpoint(), ShouldBeNil)

			all := slices.Concat(nameExactTestFiles, nameExactTestTmps)
			slices.Sort(all)

			Convey("with its backup holding each name once its first tick has made it, a tick that reads the "+
				"backup afresh keeps them, warning of the .tmp ones, and a restore from it leaves them out, "+
				"warning that it did, restoring every job", func() {
				So(s.backupTick(), ShouldBeNil)

				for _, name := range all {
					b.put(name, nameExactTestContent)
				}

				capture := captureLogsAtLevel("warn")

				Reset(clog.ToDefault)

				retargetBackup(s, s.inc.target)
				So(s.backupTick(), ShouldBeNil)

				for _, name := range all {
					So(b.has(name), ShouldBeTrue)
				}

				kept := logLinesContaining(capture.String(), backupForeignTmpKeptLogMsg)
				So(kept, ShouldHaveLength, 1)
				soNamesEach(kept[0], nameExactTestTmps)

				dir := filepath.Join(t.TempDir(), "restored")
				So(restoreLogStore(ctx, storeConfig{dbFile: dir, configuredDBFile: dir}, b.target()), ShouldBeNil)

				for _, name := range all {
					So(filepath.Join(dir, name), shouldNotExist)
				}

				skipped := logLinesContaining(capture.String(), restoreForeignSkippedLogMsg)
				So(skipped, ShouldHaveLength, 1)
				soNamesEach(skipped[0], all)

				restored := openLogStoreIn(ctx, dir)

				Reset(func() { So(restored.close(ctx), ShouldBeNil) })

				So(heldIn(restored, jobs), ShouldResemble, sortedKeys(jobs...))
			})

			Convey("with each name planted in its directory, ticks either side of a checkpoint ship none of "+
				"them, leaving them, and a restore from its backup restores every job", func() {
				for _, name := range all {
					plantFileHolding(filepath.Join(s.dir, name), nameExactTestContent)
				}

				So(s.backupTick(), ShouldBeNil)

				later := addIncTestJobs(ctx, s, "names matched exactly, after planting", nameExactTestLaterJobs)
				So(s.checkpoint(), ShouldBeNil)
				So(s.backupTick(), ShouldBeNil)

				for _, name := range all {
					So(b.has(name), ShouldBeFalse)
					soHoldsContent(filepath.Join(s.dir, name), nameExactTestContent)
				}

				dir := filepath.Join(t.TempDir(), "restored")
				So(restoreLogStore(ctx, storeConfig{dbFile: dir, configuredDBFile: dir}, b.target()), ShouldBeNil)

				restored := openLogStoreIn(ctx, dir)

				Reset(func() { So(restored.close(ctx), ShouldBeNil) })

				stored := slices.Concat(jobs, later)
				So(heldIn(restored, stored), ShouldResemble, sortedKeys(stored...))
			})

			for _, name := range nameExactTestFiles {
				Convey("with its location holding only "+name+", its first tick fails as a location of another "+
					"program's, naming it, changing nothing", func() {
					b.put(name, nameExactTestContent)

					before := b.held()
					rec := recordBackupOps(s)

					err := s.backupTick()
					So(err, ShouldWrap, errNotABackup)
					So(err.Error(), ShouldContainSubstring, b.location+" holds "+name+" and none of a store's files")
					So(rec.recorded(), ShouldBeEmpty)
					So(b.held(), ShouldResemble, before)
				})
			}
		})
	}
}

// soOpensKeeping asserts that the store cfg names opens, restoring nothing,
// holding what before snapshots, jobs among it, and keeping foreign as
// planted.
func soOpensKeeping(ctx context.Context, cfg storeConfig, before storeSnapshot, jobs []*Job, foreign string) {
	result := openRestoring(ctx, cfg)
	So(result.err, ShouldBeNil)
	soHoldsContent(foreign, nameExactTestContent)

	opened, ok := result.s.(*logStore)
	So(ok, ShouldBeTrue)
	So(heldIn(opened, jobs), ShouldResemble, sortedKeys(jobs...))
	So(snapshotOf(opened), ShouldResemble, before)
	So(result.msg, ShouldBeEmpty)
}

// soHoldsContent asserts that the file at path holds content.
func soHoldsContent(path, content string) {
	data, err := os.ReadFile(path)
	So(err, ShouldBeNil)
	So(string(data), ShouldEqual, content)
}
