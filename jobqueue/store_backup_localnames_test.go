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

// Tests that a backup location's files under the names a store writes only in
// its own directory, or stages a backup's file under there, are no store's:
// a tick refuses them, a restore leaves them out, and the development wipe
// and the cleanup of another store's backup keep them.

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/VertebrateResequencing/wr/clog"
	"github.com/VertebrateResequencing/wr/internal"
	. "github.com/smartystreets/goconvey/convey"
)

// localNamesTestJobs is how many jobs TestStoreBackupLocalNames adds.
const localNamesTestJobs = 3

// localNamesTestOtherIdentity is the content of an IDENTITY of a store other
// than the one TestStoreBackupLocalNames backs up.
const localNamesTestOtherIdentity = "abababababababababababababababab\n"

// localNamesTestStoreFiles are the names, with plausible content, of the
// files a store writes in its own directory, under names a store uses, but
// never in its backup.
var localNamesTestStoreFiles = []struct{ name, content string }{ //nolint:gochecknoglobals // A fixed table.
	{recoveryCutsFile, "00000001 0\n"},
	{mergedSegmentsFile, "00000001\n"},
	{storeConvertSourceFile, "queue.db.bolt-pre-dev"},
}

// localNamesTestTmps are the names of the files a store was writing in its
// own directory, or stages a backup's file under there, but never writes in
// its backup.
var localNamesTestTmps = []string{ //nolint:gochecknoglobals // A fixed table.
	recoveryCutsFile + storeTmpExt, mergedSegmentsFile + storeTmpExt, storeConvertSourceFile + storeTmpExt,
	backupUploadName, backupPreDownloadName, backupDownloadName, backupCheckDownloadName,
}

// localNamesBackup is a backup location TestStoreBackupLocalNames checks:
// cfg, the config of a store backing up to it; location, what errors call
// it; put, which gives it a file; has, which says whether it holds one; held,
// the content of each file it holds, by name; and target, which returns it.
type localNamesBackup struct {
	cfg      storeConfig
	location string
	put      func(name, content string)
	has      func(name string) bool
	held     func() map[string]string
	target   func() backupTarget
}

// localNamesBackupForms are the backup locations, by what they are, each with
// the function that makes one.
var localNamesBackupForms = []struct { //nolint:gochecknoglobals // A fixed table.
	name string
	make func(t *testing.T) localNamesBackup
}{
	{"directory", localNamesDirBackup},
	{"S3 prefix", localNamesS3Backup},
}

// localNamesDirBackup returns a localNamesBackup of a production store's
// backup directory.
func localNamesDirBackup(t *testing.T) localNamesBackup {
	t.Helper()

	cfg := incBackupConfig(t, internal.Production)

	return localNamesBackup{
		cfg:      cfg,
		location: cfg.dbBkFile,
		put:      func(name, content string) { plantFileHolding(filepath.Join(cfg.dbBkFile, name), content) },
		has: func(name string) bool {
			_, err := os.Lstat(filepath.Join(cfg.dbBkFile, name))

			return err == nil
		},
		held: func() map[string]string { return backupSums(cfg.dbBkFile) },
		target: func() backupTarget {
			target, err := backupTargetAt(cfg.dbBkFile, internal.Production)
			So(err, ShouldBeNil)

			return target
		},
	}
}

// localNamesS3Backup returns a localNamesBackup of a development store's
// forced backup to an S3 prefix in a fake bucket.
func localNamesS3Backup(t *testing.T) localNamesBackup {
	t.Helper()

	fake := withFakeS3Objects()
	cfg := incBackupConfig(t, internal.Development)
	cfg.dbBkFile = storeWipeS3Backup
	cfg.forceBackups = true

	key := func(name string) string { return storeWipeS3Key + "/" + name }

	return localNamesBackup{
		cfg:      cfg,
		location: storeWipeS3Key,
		put:      func(name, content string) { fake.putData(key(name), []byte(content)) },
		has:      func(name string) bool { return slices.Contains(fake.keys(), key(name)) },
		held:     fake.held,
		target: func() backupTarget {
			target, err := backupTargetAt(storeWipeS3Backup, internal.Development)
			So(err, ShouldBeNil)

			return target
		},
	}
}

func TestStoreBackupLocalNames(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	for _, form := range localNamesBackupForms {
		Convey("Given a log store holding jobs and a checkpoint, backing up to a "+form.name, t, func() {
			withManualBackupTicks()

			b := form.make(t)
			s := openIncBackupStore(ctx, b.cfg)
			jobs := addIncTestJobs(ctx, s, "local names", localNamesTestJobs)
			So(s.checkpoint(), ShouldBeNil)

			for _, file := range localNamesTestStoreFiles {
				Convey("with its backup holding "+file.name+" once its first tick has made it, each tick after "+
					"it reads the backup afresh fails with errBackupForeignFile naming the file and backup, "+
					"changing nothing", func() {
					So(s.backupTick(), ShouldBeNil)
					b.put(file.name, file.content)

					before := b.held()

					retargetBackup(s, s.inc.target)
					rec := recordBackupOps(s)

					for range 2 {
						err := s.backupTick()
						So(err, ShouldWrap, errBackupForeignFile)
						So(err.Error(), ShouldContainSubstring, file.name+" in ")
						So(err.Error(), ShouldContainSubstring, b.location)
					}

					So(rec.recorded(), ShouldBeEmpty)
					So(b.held(), ShouldResemble, before)
				})
			}

			for _, name := range localNamesTestTmps {
				Convey("with its location holding only "+name+", its first tick fails as a location of another "+
					"program's, naming it, changing nothing", func() {
					b.put(name, "staged\n")

					before := b.held()
					rec := recordBackupOps(s)

					err := s.backupTick()
					So(err, ShouldWrap, errNotABackup)
					So(err.Error(), ShouldContainSubstring, b.location+" holds "+name+" and none of a store's files")
					So(rec.recorded(), ShouldBeEmpty)
					So(b.held(), ShouldResemble, before)
				})
			}

			Convey("with its backup holding each name a store stages or writes as .tmp in its own directory, a "+
				"tick that reads the backup afresh leaves them, warning that it did", func() {
				So(s.backupTick(), ShouldBeNil)

				for _, name := range localNamesTestTmps {
					b.put(name, "staged\n")
				}

				capture := captureLogsAtLevel("warn")

				Reset(clog.ToDefault)

				retargetBackup(s, s.inc.target)
				So(s.backupTick(), ShouldBeNil)

				for _, name := range localNamesTestTmps {
					So(b.has(name), ShouldBeTrue)
				}

				kept := logLinesContaining(capture.String(), backupForeignTmpKeptLogMsg)
				So(kept, ShouldHaveLength, 1)
				soNamesEach(kept[0], localNamesTestTmps)
			})

			Convey("with its backup holding each name a store stages or writes as .tmp in its own directory "+
				"and another store's IDENTITY, a tick that reads the backup afresh deletes the other store's "+
				"files but keeps those, warning that it did", func() {
				So(s.backupTick(), ShouldBeNil)

				for _, name := range localNamesTestTmps {
					b.put(name, "staged\n")
				}

				b.put(storeIdentityFile, localNamesTestOtherIdentity)

				capture := captureLogsAtLevel("warn")

				Reset(clog.ToDefault)

				retargetBackup(s, s.inc.target)
				So(s.backupTick(), ShouldBeNil)
				So(logLinesContaining(capture.String(), backupOtherStoreLogMsg), ShouldHaveLength, 1)

				for _, name := range localNamesTestTmps {
					So(b.has(name), ShouldBeTrue)
				}

				kept := logLinesContaining(capture.String(), backupForeignKeptLogMsg)
				So(kept, ShouldHaveLength, 1)
				soNamesEach(kept[0], localNamesTestTmps)
			})

			Convey("with its backup holding every name a store writes only in its own directory, a restore "+
				"from it leaves them out, warning that it did, and the store restored holds every job", func() {
				So(s.backupTick(), ShouldBeNil)
				putAllLocalNames(b)

				capture := captureLogsAtLevel("warn")

				Reset(clog.ToDefault)

				dir := filepath.Join(t.TempDir(), "restored")
				So(restoreLogStore(ctx, storeConfig{dbFile: dir, configuredDBFile: dir}, b.target()), ShouldBeNil)

				for _, name := range localNamesTestAll() {
					So(filepath.Join(dir, name), shouldNotExist)
				}

				skipped := logLinesContaining(capture.String(), restoreForeignSkippedLogMsg)
				So(skipped, ShouldHaveLength, 1)
				soNamesEach(skipped[0], localNamesTestAll())

				restored := openLogStoreIn(ctx, dir)

				Reset(func() { So(restored.close(ctx), ShouldBeNil) })

				So(heldIn(restored, jobs), ShouldResemble, sortedKeys(jobs...))
			})

			Convey("with its backup holding every name a store writes only in its own directory, a "+
				"development wipe of it removes the store's files but keeps those, returning their names for "+
				"its warning", func() {
				So(s.backupTick(), ShouldBeNil)
				putAllLocalNames(b)

				kept, _, err := wipeDevBackup(b.cfg.dbBkFile, true)
				So(err, ShouldBeNil)

				slices.Sort(kept)
				So(kept, ShouldResemble, localNamesTestAll())

				for _, name := range localNamesTestAll() {
					So(b.has(name), ShouldBeTrue)
				}

				So(b.held(), ShouldHaveLength, len(localNamesTestAll()))
			})

			for _, name := range localNamesTestAll() {
				Convey("with its location holding only "+name+", a development wipe of it fails as a location "+
					"of another program's, naming it, changing nothing", func() {
					b.put(name, "x\n")

					before := b.held()

					_, _, err := wipeDevBackup(b.cfg.dbBkFile, true)
					So(err, ShouldWrap, errNotABackup)
					So(err.Error(), ShouldContainSubstring, b.location+" holds "+name+" and none of a store's files")
					So(b.held(), ShouldResemble, before)
				})
			}
		})
	}
}

// soNamesEach asserts that the files field of line, a log line, lists each of
// names.
func soNamesEach(line string, names []string) {
	_, after, found := strings.Cut(line, "files=")
	So(found, ShouldBeTrue)

	list, _, found := strings.Cut(strings.TrimPrefix(after, `"`), "]")
	So(found, ShouldBeTrue)

	listed := strings.Fields(strings.TrimPrefix(list, "["))

	missing := slices.DeleteFunc(slices.Clone(names), func(name string) bool { return slices.Contains(listed, name) })
	So(missing, ShouldBeEmpty)
}

// localNamesTestAll returns the names of localNamesTestStoreFiles and
// localNamesTestTmps, sorted.
func localNamesTestAll() []string {
	names := slices.Clone(localNamesTestTmps)
	for _, file := range localNamesTestStoreFiles {
		names = append(names, file.name)
	}

	slices.Sort(names)

	return names
}

// putAllLocalNames gives b every file of localNamesTestStoreFiles and
// localNamesTestTmps.
func putAllLocalNames(b localNamesBackup) {
	for _, file := range localNamesTestStoreFiles {
		b.put(file.name, file.content)
	}

	for _, name := range localNamesTestTmps {
		b.put(name, "staged\n")
	}
}

// held returns the content of each object f holds, by key.
func (f *fakeS3Objects) held() map[string]string {
	f.mu.Lock()
	defer f.mu.Unlock()

	held := make(map[string]string, len(f.objects))
	for key, data := range f.objects {
		held[key] = string(data)
	}

	return held
}
