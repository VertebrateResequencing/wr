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

// Tests of the store identity that tells a log store's incremental backup
// from another store's (spec E4).

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/VertebrateResequencing/wr/clog"
	"github.com/VertebrateResequencing/wr/internal"
	. "github.com/smartystreets/goconvey/convey"
)

// storeTestForeignIdentity is the content of an IDENTITY no store writes.
const storeTestForeignIdentity = "garbage\n"

// identityTestBatch is how many jobs TestLogStoreIncrementalBackupIdentity
// adds at a time while it waits for a store's writer to pass a wal file.
const identityTestBatch = 50

// errIdentityTestDownload is the failure of a download or read of a backup's
// IDENTITY that TestLogStoreIncrementalBackupIdentityEachTick injects.
var errIdentityTestDownload = errors.New("identity download failed")

// errIdentityTestList is the failure of a listing of a backup that
// TestLogStoreIncrementalBackupIdentityEachTick injects.
var errIdentityTestList = errors.New("backup listing failed")

// identityTestSealBatch is how many jobs TestLogStoreIncrementalBackupIdentity
// completes for each history segment it seals.
const identityTestSealBatch = 5

// identityTestHugeBytes is the size of an IDENTITY far longer than any
// store's.
const identityTestHugeBytes = 16 << 20

// TestBackupStoreFilesReadsQuotedLength proves a backup's VERSION of exactly
// storeVersionQuoted bytes is read, as only a longer one is left unread.
func TestBackupStoreFilesReadsQuotedLength(t *testing.T) {
	Convey("backupStoreFiles reads a backup's VERSION of exactly storeVersionQuoted bytes", t, func() {
		content := []byte("wr-store " + strings.Repeat("0", storeVersionQuoted-len("wr-store ")-2) + "1\n")
		So(content, ShouldHaveLength, storeVersionQuoted)
		So(isStoreVersion(content), ShouldBeTrue)

		files, err := backupStoreFiles([]backupEntry{{name: storeVersionFile, size: int64(len(content))}}, false,
			func(string) ([]byte, error) { return content, nil })
		So(err, ShouldBeNil)
		So(files[storeVersionFile], ShouldResemble, content)
	})
}

// TestBackupMarkLength proves only a backup-mark of backupMarkChars base32
// characters and a newline is one a tick puts.
func TestBackupMarkLength(t *testing.T) {
	Convey("Only a backup-mark of backupMarkChars base32 characters and a newline is a tick's mark", t, func() {
		So(isBackupMark([]byte(strings.Repeat("A", backupMarkChars)+"\n")), ShouldBeTrue)
		So(isBackupMark([]byte(strings.Repeat("A", backupMarkChars-1)+"\n")), ShouldBeFalse)
		So(isBackupMark([]byte(strings.Repeat("A", backupMarkChars+1)+"\n")), ShouldBeFalse)
	})
}

// unreadableDownloadTarget is a backupTarget whose downloads succeed but leave
// a file that cannot be read.
type unreadableDownloadTarget struct {
	backupTarget
}

// download downloads name to local, then makes local unreadable.
func (t unreadableDownloadTarget) download(name, local string) error {
	if err := t.backupTarget.download(name, local); err != nil {
		return err
	}

	return os.Chmod(local, 0)
}

func TestLogStoreIncrementalBackupIdentity(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a closed log store in production deployment whose backup holds, in a sealed history "+
		"segment, 10 jobs completed after a self-contained backup of it was taken", t, func() {
		withManualBackupTicks()
		smallWALSegments()
		pauseLogFolder()

		cfg := incBackupConfig(t, internal.Production)
		s, err := openLogStoreLocked(ctx, cfg)
		So(err, ShouldBeNil)

		kept := addIncTestJobs(ctx, s, "identity kept", 10)
		So(s.checkpoint(), ShouldBeNil)
		So(s.backupTick(), ShouldBeNil)
		So(backupNames(cfg.dbBkFile), ShouldContain, storeVersionFile)

		tarPath := filepath.Join(t.TempDir(), "self-contained.tar")
		f, err := os.Create(tarPath)
		So(err, ShouldBeNil)
		So(s.backup(f), ShouldBeNil)
		So(f.Close(), ShouldBeNil)

		lost := addIncTestJobs(ctx, s, "identity lost", 10)
		archiveIncTestJobs(s, lost)
		foldOverlay(s)
		So(s.backupTick(), ShouldBeNil)

		sealed := len(s.segs().segs)
		So(sealed, ShouldBeGreaterThan, 0)

		original := s.identity
		So(readIdentity(cfg.dbBkFile), ShouldEqual, original)
		closeAsCrashed(ctx, s)

		files, err := walFileNumbers(cfg.dbFile)
		So(err, ShouldBeNil)

		lastShipped := files[len(files)-1]
		backupCkpts := backupCheckpoints(cfg.dbBkFile)

		Convey("restored from its incremental backup, it keeps its identity, and its first tick continues "+
			"the backup, deleting nothing from it", func() {
			So(os.RemoveAll(cfg.dbFile), ShouldBeNil)

			r := openIncBackupStore(ctx, cfg)
			So(r.identity, ShouldEqual, original)

			rec := recordBackupOps(r)
			So(r.backupTick(), ShouldBeNil)
			So(opsNamed(rec.recorded(), "remove", func(string) bool { return true }), ShouldBeEmpty)
		})

		Convey("restored from its incremental backup whose IDENTITY holds no store's identity, it gets a new "+
			"identity, the restore warning that it left that file out, and its first tick fails with "+
			"errBackupForeignFile, leaving the backup as it was", func() {
			So(os.RemoveAll(cfg.dbFile), ShouldBeNil)
			So(os.WriteFile(filepath.Join(cfg.dbBkFile, storeIdentityFile), []byte(storeTestForeignIdentity),
				dbFilePermission), ShouldBeNil)

			before := backupSums(cfg.dbBkFile)
			capture := captureLogsAtLevel("warn")

			Reset(clog.ToDefault)

			r := openIncBackupStore(ctx, cfg)
			So(r.identity, ShouldHaveLength, 2*storeIdentityBytes)
			So(r.identity, ShouldNotEqual, original)
			So(readIdentity(cfg.dbFile), ShouldEqual, r.identity)

			skipped := logLinesContaining(capture.String(), restoreForeignSkippedLogMsg)
			So(skipped, ShouldHaveLength, 1)
			So(skipped[0], ShouldContainSubstring, "files=["+storeIdentityFile+"]")

			So(r.backupTick(), ShouldWrap, errBackupForeignFile)
			So(backupSums(cfg.dbBkFile), ShouldResemble, before)
		})

		for _, foreign := range []struct {
			name, content, how string
			noVersion          bool
		}{
			{storeIdentityFile, storeTestForeignIdentity, "", false},
			{storeIdentityFile, storeTestForeignIdentity, " and no VERSION", true},
			{storeVersionFile, storeOpenForeignVersion, "", false},
			{storeVersionFile, strings.Repeat("wr-store 1\n", 64), " (long)", false},
			{storeIdentityFile, strings.Repeat("ab", 64) + "\n", " (long)", false},
		} {
			Convey("with the backup's "+foreign.name+" one no store writes"+foreign.how+", each tick after it "+
				"reopens fails naming it, changing nothing in the backup", func() {
				So(os.WriteFile(filepath.Join(cfg.dbBkFile, foreign.name), []byte(foreign.content),
					dbFilePermission), ShouldBeNil)

				if foreign.noVersion {
					So(os.Remove(filepath.Join(cfg.dbBkFile, storeVersionFile)), ShouldBeNil)
				}

				before := backupSums(cfg.dbBkFile)

				reopened := openIncBackupStore(ctx, cfg)
				rec := recordBackupOps(reopened)

				for range 2 {
					err := reopened.backupTick()
					So(err, ShouldWrap, errBackupForeignFile)
					So(err.Error(), ShouldContainSubstring, foreign.name)
					So(err.Error(), ShouldContainSubstring, cfg.dbBkFile)
				}

				So(rec.recorded(), ShouldBeEmpty)
				So(backupSums(cfg.dbBkFile), ShouldResemble, before)
			})
		}

		Convey("with the backup's IDENTITY unreadable, its first tick after it reopens fails, changing nothing "+
			"in the backup", func() {
			before := backupSums(cfg.dbBkFile)

			path := filepath.Join(cfg.dbBkFile, storeIdentityFile)
			So(os.Chmod(path, 0), ShouldBeNil)
			Reset(func() { So(os.Chmod(path, dbFilePermission), ShouldBeNil) })

			reopened := openIncBackupStore(ctx, cfg)
			rec := recordBackupOps(reopened)

			So(reopened.backupTick(), ShouldWrap, fs.ErrPermission)
			So(rec.recorded(), ShouldBeEmpty)

			So(os.Chmod(path, dbFilePermission), ShouldBeNil)
			So(backupSums(cfg.dbBkFile), ShouldResemble, before)
		})

		Convey("with the download of the backup's IDENTITY unreadable, its first tick after it reopens fails, "+
			"changing nothing in the backup and leaving no download behind", func() {
			before := backupSums(cfg.dbBkFile)

			reopened := openIncBackupStore(ctx, cfg)
			retargetBackup(reopened, unreadableDownloadTarget{reopened.inc.target})
			rec := recordBackupOps(reopened)

			So(reopened.backupTick(), ShouldWrap, fs.ErrPermission)
			So(rec.recorded(), ShouldBeEmpty)
			So(backupSums(cfg.dbBkFile), ShouldResemble, before)

			_, errs := os.Stat(filepath.Join(cfg.dbFile, backupCheckDownloadName))
			So(errs, ShouldWrap, fs.ErrNotExist)
		})

		Convey("with its own IDENTITY unreadable, it fails to open, leaving the file as it was", func() {
			path := filepath.Join(cfg.dbFile, storeIdentityFile)
			before := sha256Of(path)

			So(os.Chmod(path, 0), ShouldBeNil)
			Reset(func() { So(os.Chmod(path, dbFilePermission), ShouldBeNil) })

			_, erro := openLogStoreLocked(ctx, cfg)
			So(erro, ShouldWrap, fs.ErrPermission)

			So(os.Chmod(path, dbFilePermission), ShouldBeNil)
			So(sha256Of(path), ShouldEqual, before)
			So(readIdentity(cfg.dbFile), ShouldEqual, original)
		})

		Convey("restored from the self-contained backup, it gets a new identity", func() {
			restoreSelfContained(cfg, tarPath)

			unbacked := cfg
			unbacked.dbBkFile = ""

			r, errr := openLogStoreLocked(ctx, unbacked)
			So(errr, ShouldBeNil)
			So(r.identity, ShouldNotEqual, original)

			Convey("and run without backups past the backup's wal files, keeping them all as it makes no "+
				"checkpoint, and sealing as many segments as the backup holds, then backed up to it again, "+
				"its first tick deletes the backup's files and makes it again, so it restores to the store's "+
				"own history, not the 10 it never completed", func() {
				made := slices.Concat(addIncTestJobs(ctx, r, "identity made", identityTestSealBatch*sealed),
					addUntilWritingPast(ctx, r, lastShipped))

				for i := range sealed {
					archiveIncTestJobs(r, made[i*identityTestSealBatch:(i+1)*identityTestSealBatch])
					foldOverlay(r)
				}

				So(len(r.segs().segs), ShouldEqual, sealed)
				So(r.checkpointFrom(), ShouldBeLessThanOrEqualTo, slices.Max(backupCkpts))
				So(r.close(ctx), ShouldBeNil)

				reopened := openIncBackupStore(ctx, cfg)
				rec := recordBackupOps(reopened)
				So(reopened.backupTick(), ShouldBeNil)

				ops := rec.recorded()
				So(ops[:min(2, len(ops))], ShouldResemble, []string{"remove " + storeVersionFile, incTestSyncOp})
				So(ops, ShouldContain, "put "+storeIdentityFile)
				So(readIdentity(cfg.dbBkFile), ShouldEqual, reopened.identity)

				So(reopened.backupTick(), ShouldBeNil)
				So(backupNames(cfg.dbBkFile), ShouldContain, storeVersionFile)

				restored := restoredBackup(cfg.dbBkFile)
				all := slices.Concat(kept, made)
				So(heldIn(restored, all), ShouldResemble, sortedKeys(all...))
				So(heldIn(restored, lost), ShouldBeEmpty)
			})

			Convey("and backed up to it again with no run between, its first tick fails with errBackupAhead, "+
				"leaving the backup as it was", func() {
				So(r.close(ctx), ShouldBeNil)

				before := backupSums(cfg.dbBkFile)
				reopened := openIncBackupStore(ctx, cfg)

				So(reopened.backupTick(), ShouldWrap, errBackupAhead)
				So(backupSums(cfg.dbBkFile), ShouldResemble, before)
			})
		})
	})

	Convey("Given a log store in production deployment whose backup another store made", t, func() {
		withManualBackupTicks()
		smallWALSegments()

		cfgA := incBackupConfig(t, internal.Production)
		a, err := openLogStoreLocked(ctx, cfgA)
		So(err, ShouldBeNil)

		other := addIncTestJobs(ctx, a, "identity other", 100)
		archiveIncTestJobs(a, other[:50])
		foldOverlay(a)
		So(a.checkpoint(), ShouldBeNil)
		So(a.backupTick(), ShouldBeNil)
		So(a.close(ctx), ShouldBeNil)

		cfgB := incBackupConfig(t, internal.Production)
		cfgB.dbBkFile = ""
		b, err := openLogStoreLocked(ctx, cfgB)
		So(err, ShouldBeNil)

		mine := addUntilWritingPast(ctx, b, lastWALFile(cfgA.dbFile))
		So(b.checkpoint(), ShouldBeNil)
		So(b.close(ctx), ShouldBeNil)

		cfgB.dbBkFile = cfgA.dbBkFile

		Convey("with files no store writes in the backup too, its first tick deletes the other store's files "+
			"but leaves those, warning that it left them", func() {
			foreign := []string{"precious.txt", filepath.Join("sub", "notes"), filepath.Join("sub", "00000001.ckpt")}
			stores := []string{"00000009.ckpt" + storeTmpExt}

			for _, name := range append(foreign, stores...) {
				plantFile(filepath.Join(cfgB.dbBkFile, name))
			}

			capture := captureLogsAtLevel("warn")
			s := openIncBackupStore(ctx, cfgB)
			So(s.backupTick(), ShouldBeNil)

			for _, name := range foreign {
				So(filepath.Join(cfgB.dbBkFile, name), shouldExist)
			}

			So(logLinesContaining(capture.String(), backupOtherStoreLogMsg), ShouldHaveLength, 1)

			kept := logLinesContaining(capture.String(), backupForeignKeptLogMsg)
			So(kept, ShouldHaveLength, 1)
			So(kept[0], ShouldContainSubstring, "precious.txt")
			So(kept[0], ShouldContainSubstring, "dirs=[sub]")

			for _, name := range stores {
				So(filepath.Join(cfgB.dbBkFile, name), shouldNotExist)
				So(kept[0], ShouldNotContainSubstring, name)
			}
		})

		Convey("with only a subdirectory no store writes in the backup too, its first tick deletes the other "+
			"store's files but leaves that, warning that it left it", func() {
			notes := filepath.Join(cfgB.dbBkFile, "sub", "notes")
			plantFile(notes)

			capture := captureLogsAtLevel("warn")
			s := openIncBackupStore(ctx, cfgB)
			So(s.backupTick(), ShouldBeNil)
			So(notes, shouldExist)

			kept := logLinesContaining(capture.String(), backupForeignKeptLogMsg)
			So(kept, ShouldHaveLength, 1)
			So(kept[0], ShouldContainSubstring, "dirs=[sub]")
		})

		Convey("with one file no store writes in the backup too, its first tick deletes the other store's "+
			"files but leaves that one, warning that it left it", func() {
			precious := filepath.Join(cfgB.dbBkFile, "precious.txt")
			plantFile(precious)

			capture := captureLogsAtLevel("warn")
			s := openIncBackupStore(ctx, cfgB)
			So(s.backupTick(), ShouldBeNil)
			So(precious, shouldExist)

			kept := logLinesContaining(capture.String(), backupForeignKeptLogMsg)
			So(kept, ShouldHaveLength, 1)
			So(kept[0], ShouldContainSubstring, "precious.txt")
			So(kept[0], ShouldNotContainSubstring, backupMarkFile)
		})

		Convey("its first two ticks leave in the backup only files they put, none of the other store's, and "+
			"only its own checkpoint", func() {
			s := openIncBackupStore(ctx, cfgB)
			rec := recordBackupOps(s)
			So(s.backupTick(), ShouldBeNil)
			So(s.backupTick(), ShouldBeNil)

			put := opsNamed(rec.recorded(), "put", func(string) bool { return true })
			notPut := slices.DeleteFunc(backupNames(cfgB.dbBkFile), func(name string) bool {
				return slices.Contains(put, name)
			})
			So(notPut, ShouldBeEmpty)
			So(backupCheckpoints(cfgB.dbBkFile), ShouldResemble, []uint32{s.checkpointFrom()})
		})

		Convey("with a crash at each op of its first tick in turn, each crash before it ships VERSION leaves "+
			"a backup that restores the other store's jobs or refuses to restore, saying to move it aside, "+
			"having removed none of its IDENTITY, and the next tick makes it a backup of this store alone",
			func() {
				restoredOther, refused := 0, 0

				crashes := crashAtEachFirstTickOp(ctx, t, cfgB, func(*logStore) {},
					func(s *logStore, crashCfg storeConfig, ops []string, done bool) {
						identity := func(name string) bool { return name == storeIdentityFile }
						So(opsNamed(ops, "remove", identity), ShouldBeEmpty)

						if done {
							return
						}

						switch {
						case slices.Contains(ops, "put "+storeVersionFile):
							So(heldIn(restoredBackup(crashCfg.dbBkFile), mine), ShouldResemble, sortedKeys(mine...))
						case backupHoldsOrRefuses(crashCfg.dbBkFile, other):
							refused++
						default:
							restoredOther++
						}

						retargetBackup(s, dirTarget{path: crashCfg.dbBkFile})
						So(s.backupTick(), ShouldBeNil)
						So(s.backupTick(), ShouldBeNil)

						restored := restoredBackup(crashCfg.dbBkFile)
						So(heldIn(restored, mine), ShouldResemble, sortedKeys(mine...))
						So(heldIn(restored, other), ShouldBeEmpty)
						So(readIdentity(crashCfg.dbBkFile), ShouldEqual, s.identity)
					})

				So(crashes, ShouldBeGreaterThan, 3)
				So(restoredOther, ShouldBeGreaterThan, 0)
				So(refused, ShouldBeGreaterThan, 0)
			})
	})

	Convey("Given a closed log store in production deployment whose backup holds no identity, as one made "+
		"before stores had identities", t, func() {
		withManualBackupTicks()

		cfg := incBackupConfig(t, internal.Production)
		s, err := openLogStoreLocked(ctx, cfg)
		So(err, ShouldBeNil)

		jobs := addIncTestJobs(ctx, s, "identity none", 10)
		So(s.checkpoint(), ShouldBeNil)
		So(s.backupTick(), ShouldBeNil)
		So(s.close(ctx), ShouldBeNil)
		So(os.Remove(filepath.Join(cfg.dbBkFile, storeIdentityFile)), ShouldBeNil)

		Convey("its first tick after it reopens gives the backup its identity and continues it, deleting "+
			"nothing", func() {
			reopened := openIncBackupStore(ctx, cfg)
			more := addIncTestJobs(ctx, reopened, "identity none more", 10)

			rec := recordBackupOps(reopened)
			So(reopened.backupTick(), ShouldBeNil)

			So(opsNamed(rec.recorded(), "remove", func(string) bool { return true }), ShouldBeEmpty)
			So(readIdentity(cfg.dbBkFile), ShouldEqual, reopened.identity)

			restored := restoredBackup(cfg.dbBkFile)
			all := slices.Concat(jobs, more)
			So(heldIn(restored, all), ShouldResemble, sortedKeys(all...))
		})
	})
}

// readIdentity returns the identity the storeIdentityFile in dir holds, "" if
// none.
func readIdentity(dir string) string {
	data, err := os.ReadFile(filepath.Join(dir, storeIdentityFile))
	if err != nil {
		return ""
	}

	id, _ := parseStoreIdentity(data)

	return id
}

// restoreSelfContained puts the self-contained backup at tarPath in place of
// cfg's store directory, for the next open to restore from.
func restoreSelfContained(cfg storeConfig, tarPath string) {
	So(os.RemoveAll(cfg.dbFile), ShouldBeNil)
	So(os.Rename(tarPath, cfg.dbFile), ShouldBeNil)
}

// addUntilWritingPast adds jobs to s until its writer is past wal file n, and
// returns them.
func addUntilWritingPast(ctx context.Context, s *logStore, n uint32) []*Job {
	var added []*Job

	for i := 0; ; i++ {
		if durFile, _ := s.w.Durable(); durFile > n {
			return added
		}

		So(i, ShouldBeLessThan, 1000)

		added = append(added, addIncTestJobs(ctx, s, fmt.Sprintf("identity past %d", i), identityTestBatch)...)
		So(s.flush(), ShouldBeNil)
	}
}

// lastWALFile returns the number of the last wal file in dir.
func lastWALFile(dir string) uint32 {
	files, err := walFileNumbers(dir)
	So(err, ShouldBeNil)
	So(files, ShouldNotBeEmpty)

	return files[len(files)-1]
}

// readSizeTarget is a backupTarget that records the size of each download it
// makes and of what each readStart returns.
type readSizeTarget struct {
	backupTarget

	mu    sync.Mutex
	sizes []int
}

// download downloads name to local, recording the size of what it wrote.
func (t *readSizeTarget) download(name, local string) error {
	if err := t.backupTarget.download(name, local); err != nil {
		return err
	}

	info, err := os.Stat(local)
	if err != nil {
		return err
	}

	t.record(int(info.Size()))

	return nil
}

// readStart reads the start of name, recording the size of what it returns.
func (t *readSizeTarget) readStart(name string, n int64) ([]byte, error) {
	data, err := t.backupTarget.readStart(name, n)
	t.record(len(data))

	return data, err
}

// record notes a read of size bytes.
func (t *readSizeTarget) record(size int) {
	t.mu.Lock()
	defer t.mu.Unlock()

	t.sizes = append(t.sizes, size)
}

// recorded returns the sizes of the reads made, in order.
func (t *readSizeTarget) recorded() []int {
	t.mu.Lock()
	defer t.mu.Unlock()

	return slices.Clone(t.sizes)
}

func TestLogStoreIncrementalBackupIdentityEachTick(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a log store in production deployment that has made its first backup tick, and more jobs "+
		"since", t, func() {
		withManualBackupTicks()

		cfg := incBackupConfig(t, internal.Production)
		s := openIncBackupStore(ctx, cfg)

		first := addIncTestJobs(ctx, s, "identity each tick", 10)
		So(s.checkpoint(), ShouldBeNil)
		So(s.backupTick(), ShouldBeNil)

		jobs := slices.Concat(first, addIncTestJobs(ctx, s, "identity each tick more", 10))
		shippedCkpt := s.checkpointFrom()
		path := filepath.Join(cfg.dbBkFile, storeIdentityFile)

		for _, gone := range []struct {
			how    string
			remove func()
		}{
			{"directory is removed", func() { So(os.RemoveAll(cfg.dbBkFile), ShouldBeNil) }},
			{"directory is emptied", func() { emptyDir(cfg.dbBkFile) }},
		} {
			Convey("when the backup's "+gone.how+", as when it is moved or deleted, its next tick makes it again "+
				"as a first backup, logging at warn, so that it restores every job", func() {
				gone.remove()
				So(s.checkpoint(), ShouldBeNil)

				capture := captureLogsAtLevel("warn")

				So(s.backupTick(), ShouldBeNil)

				lines := logLinesContaining(capture.String(), backupGoneLogMsg)
				So(lines, ShouldHaveLength, 1)
				So(lines[0], ShouldContainSubstring, "backup directory "+cfg.dbBkFile)
				So(readIdentity(cfg.dbBkFile), ShouldEqual, s.identity)

				restored := restoredBackup(cfg.dbBkFile)
				So(heldIn(restored, jobs), ShouldResemble, sortedKeys(jobs...))
			})
		}

		Convey("when the backup's directory is removed and the tick making it again fails at its first op, the "+
			"store no longer counts the backup as holding the checkpoint it shipped, and the next tick makes "+
			"the backup again", func() {
			So(s.inc.holdsCheckpointFrom(shippedCkpt), ShouldBeTrue)
			So(os.RemoveAll(cfg.dbBkFile), ShouldBeNil)

			rec := recordBackupOps(s)
			rec.failFromNextOp()
			So(s.backupTick(), ShouldWrap, errIncTestCrash)
			So(s.inc.holdsCheckpointFrom(shippedCkpt), ShouldBeFalse)

			rec.mu.Lock()
			rec.failAt = -1
			rec.mu.Unlock()

			So(s.checkpoint(), ShouldBeNil)
			So(s.backupTick(), ShouldBeNil)

			restored := restoredBackup(cfg.dbBkFile)
			So(heldIn(restored, jobs), ShouldResemble, sortedKeys(jobs...))
		})

		Convey("when the backup's IDENTITY is unreadable, its next tick fails, wrapping the failure, and changes "+
			"nothing in the backup; once it is readable again, the next tick ships the new jobs", func() {
			before := backupSums(cfg.dbBkFile)

			So(os.Chmod(path, 0), ShouldBeNil)
			Reset(func() { So(os.Chmod(path, dbFilePermission), ShouldBeNil) })

			rec := recordBackupOps(s)
			So(s.backupTick(), ShouldWrap, fs.ErrPermission)
			So(rec.recorded(), ShouldBeEmpty)

			So(os.Chmod(path, dbFilePermission), ShouldBeNil)
			So(backupSums(cfg.dbBkFile), ShouldResemble, before)

			So(s.backupTick(), ShouldBeNil)
			So(opsNamed(rec.recorded(), "put", isPart), ShouldNotBeEmpty)
		})

		Convey("when a read of the backup's IDENTITY fails once, its next tick fails, wrapping the failure, "+
			"and changes nothing in the backup, and the tick after ships the new jobs", func() {
			before := backupSums(cfg.dbBkFile)

			setBackupTarget(s, &failOnceReadTarget{backupTarget: s.inc.target})
			rec := recordBackupOps(s)

			So(s.backupTick(), ShouldWrap, errIdentityTestDownload)
			So(rec.recorded(), ShouldBeEmpty)
			So(backupSums(cfg.dbBkFile), ShouldResemble, before)

			So(s.backupTick(), ShouldBeNil)
			So(opsNamed(rec.recorded(), "put", isPart), ShouldNotBeEmpty)
		})

		Convey("when the backup's IDENTITY is deleted and the backup cannot be listed, its next tick fails, "+
			"wrapping both failures, and changes nothing in the backup", func() {
			So(os.Remove(path), ShouldBeNil)

			before := backupSums(cfg.dbBkFile)

			So(os.Chmod(cfg.dbBkFile, 0o300), ShouldBeNil)
			Reset(func() { So(os.Chmod(cfg.dbBkFile, logStoreDirPerm), ShouldBeNil) })

			rec := recordBackupOps(s)
			err := s.backupTick()
			So(err, ShouldWrap, fs.ErrNotExist)
			So(err, ShouldWrap, fs.ErrPermission)
			So(rec.recorded(), ShouldBeEmpty)

			So(os.Chmod(cfg.dbBkFile, logStoreDirPerm), ShouldBeNil)
			So(backupSums(cfg.dbBkFile), ShouldResemble, before)
		})

		Convey("when the backup's IDENTITY names another store, then this one again, then another again, its "+
			"ticks fail, ship, then fail, logging at warn each time it finds another's", func() {
			otherDir := filepath.Join(t.TempDir(), "other")
			So(createStoreDir(otherDir, otherDir), ShouldBeNil)

			other, err := storeIdentity(otherDir, otherDir)
			So(err, ShouldBeNil)

			capture := captureLogsAtLevel("warn")

			So(os.WriteFile(path, []byte(other+"\n"), dbFilePermission), ShouldBeNil)
			So(s.backupTick(), ShouldWrap, errBackupClaimed)

			So(os.WriteFile(path, []byte(s.identity+"\n"), dbFilePermission), ShouldBeNil)
			So(s.backupTick(), ShouldBeNil)

			So(os.WriteFile(path, []byte(other+"\n"), dbFilePermission), ShouldBeNil)
			So(s.backupTick(), ShouldWrap, errBackupClaimed)
			So(s.backupTick(), ShouldWrap, errBackupClaimed)

			So(logLinesContaining(capture.String(), backupClaimedLogMsg), ShouldHaveLength, 2)
		})

		Convey("when another store's identity replaces the backup's, as that store's first tick ships it, its "+
			"next ticks fail with errBackupClaimed, logging at warn once, and change nothing in the backup", func() {
			otherDir := filepath.Join(t.TempDir(), "other")
			So(createStoreDir(otherDir, otherDir), ShouldBeNil)

			other, err := storeIdentity(otherDir, otherDir)
			So(err, ShouldBeNil)
			So(os.WriteFile(path, []byte(other+"\n"), dbFilePermission), ShouldBeNil)

			soTicksRefused(s, cfg)
		})

		Convey("when the backup's IDENTITY is damaged, its next ticks fail with errBackupClaimed, logging at "+
			"warn once, and change nothing in the backup", func() {
			So(os.WriteFile(path, []byte(storeTestForeignIdentity), dbFilePermission), ShouldBeNil)

			soTicksRefused(s, cfg)
		})

		Convey("when only the backup's IDENTITY is deleted, its VERSION and the rest left, its next tick makes "+
			"it again as a first backup, so that it holds this store's IDENTITY and restores every job", func() {
			So(os.Remove(path), ShouldBeNil)

			So(s.backupTick(), ShouldBeNil)
			So(readIdentity(cfg.dbBkFile), ShouldEqual, s.identity)

			restored := restoredBackup(cfg.dbBkFile)
			So(heldIn(restored, jobs), ShouldResemble, sortedKeys(jobs...))
		})

		Convey("when the backup names another store, then is removed and made again, then names another store "+
			"again, its ticks fail, ship, then fail, logging at warn each time it finds another's", func() {
			otherDir := filepath.Join(t.TempDir(), "other")
			So(createStoreDir(otherDir, otherDir), ShouldBeNil)

			other, err := storeIdentity(otherDir, otherDir)
			So(err, ShouldBeNil)

			capture := captureLogsAtLevel("warn")

			So(os.WriteFile(path, []byte(other+"\n"), dbFilePermission), ShouldBeNil)
			So(s.backupTick(), ShouldWrap, errBackupClaimed)

			So(os.RemoveAll(cfg.dbBkFile), ShouldBeNil)
			So(s.backupTick(), ShouldBeNil)
			So(readIdentity(cfg.dbBkFile), ShouldEqual, s.identity)

			So(os.WriteFile(path, []byte(other+"\n"), dbFilePermission), ShouldBeNil)
			So(s.backupTick(), ShouldWrap, errBackupClaimed)

			So(logLinesContaining(capture.String(), backupClaimedLogMsg), ShouldHaveLength, 2)
		})

		Convey("when the backup's IDENTITY is still its own, its next tick ships the new jobs", func() {
			rec := recordBackupOps(s)
			So(s.backupTick(), ShouldBeNil)
			So(opsNamed(rec.recorded(), "put", isPart), ShouldNotBeEmpty)
		})

		Convey("when the backup's IDENTITY is replaced by a file of 16MiB starting with its own identity, its "+
			"next two ticks fail as claimed, each reading no more of it than storeVersionQuoted+1 bytes and "+
			"putting nothing large in the store's directory", func() {
			So(os.WriteFile(path, identityTestHuge(s.identity), dbFilePermission), ShouldBeNil)

			sizes := &readSizeTarget{backupTarget: s.inc.target}
			setBackupTarget(s, sizes)

			soTicksRefused(s, cfg)
			So(slices.Max(append(sizes.recorded(), 0)), ShouldBeLessThanOrEqualTo, storeVersionQuoted+1)
			soNothingLargeIn(cfg.dbFile)
		})
	})

	Convey("Given a log store in production deployment converted from bbolt, whose first sealed segment holds "+
		"its complete jobs, that has made its first backup tick", t, func() {
		withManualBackupTicks()

		boltFile, snapshot := boltRestoreBackup(t)

		cfg := incBackupConfig(t, internal.Production)
		copyTestFile(boltFile, cfg.dbFile)

		s := openIncBackupStore(ctx, cfg)
		So(s.checkpoint(), ShouldBeNil)
		So(s.backupTick(), ShouldBeNil)

		Convey("when the backup's directory is removed, its next tick makes it again, segments and all, so "+
			"that it restores every live and complete job", func() {
			So(os.RemoveAll(cfg.dbBkFile), ShouldBeNil)
			So(s.backupTick(), ShouldBeNil)

			So(snapshotOf(restoredBackup(cfg.dbBkFile)), ShouldResemble, snapshot)
		})
	})

	Convey("Given a closed log store with forced backups to S3 in development deployment that has made a "+
		"backup tick", t, func() {
		withManualBackupTicks()

		fake := withFakeS3Objects()
		cfg := incBackupConfig(t, internal.Development)
		cfg.dbBkFile = storeWipeS3Backup
		cfg.forceBackups = true

		s, err := openLogStoreLocked(ctx, cfg)
		So(err, ShouldBeNil)

		first := addIncTestJobs(ctx, s, "identity s3", 10)
		So(s.checkpoint(), ShouldBeNil)
		So(s.backupTick(), ShouldBeNil)
		So(s.close(ctx), ShouldBeNil)

		identityKey := storeWipeS3Key + "/" + storeIdentityFile
		So(fake.keys(), ShouldContain, identityKey)

		Convey("reopened, after its first tick and more jobs", func() {
			reopened := openIncBackupStore(ctx, cfg)
			So(reopened.backupTick(), ShouldBeNil)

			jobs := slices.Concat(first, addIncTestJobs(ctx, reopened, "identity s3 more", 10))

			Convey("with every object of the backup deleted, its next tick makes it again as a first backup, "+
				"so that it restores every job", func() {
				fake.mu.Lock()
				clear(fake.objects)
				fake.mu.Unlock()

				So(reopened.checkpoint(), ShouldBeNil)
				So(reopened.backupTick(), ShouldBeNil)
				So(fake.keys(), ShouldContain, identityKey)

				target, errt := backupTargetAt(storeWipeS3Backup, internal.Development)
				So(errt, ShouldBeNil)

				dir := filepath.Join(t.TempDir(), "restored")
				So(restoreLogStore(ctx, storeConfig{dbFile: dir, configuredDBFile: dir}, target), ShouldBeNil)

				restored := openLogStoreIn(ctx, dir)

				Reset(func() { So(restored.close(ctx), ShouldBeNil) })

				So(heldIn(restored, jobs), ShouldResemble, sortedKeys(jobs...))
			})

			Convey("a failed download of the backup's IDENTITY fails its next tick, wrapping the failure, and "+
				"changes nothing", func() {
				before := fake.keys()
				fake.failDownloading(errIdentityTestDownload, identityKey)

				gets, _ := fake.getsOf()
				rec := recordBackupOps(reopened)
				So(reopened.backupTick(), ShouldWrap, errIdentityTestDownload)
				So(rec.recorded(), ShouldBeEmpty)
				So(fake.keys(), ShouldResemble, before)
				soEveryGetClosed(fake, gets+1)
			})

			Convey("with the backup's IDENTITY still its own, its next tick ships the new jobs, closing the GETs "+
				"it read IDENTITY and the mark with", func() {
				gets, _ := fake.getsOf()
				rec := recordBackupOps(reopened)
				So(reopened.backupTick(), ShouldBeNil)
				So(opsNamed(rec.recorded(), "put", isPart), ShouldNotBeEmpty)
				soEveryGetClosed(fake, gets+2)
			})

			Convey("with the backup's IDENTITY replaced by an object of 16MiB starting with its own identity, "+
				"its next two ticks fail as claimed, each getting no more of it than storeVersionQuoted+1 "+
				"bytes and putting nothing large in the store's directory", func() {
				fake.putData(identityKey, identityTestHuge(reopened.identity))

				before := fake.keys()
				served := fake.servedOf(identityKey)
				gets, _ := fake.getsOf()
				rec := recordBackupOps(reopened)

				So(reopened.backupTick(), ShouldWrap, errBackupClaimed)
				So(reopened.backupTick(), ShouldWrap, errBackupClaimed)
				So(rec.recorded(), ShouldBeEmpty)
				So(fake.keys(), ShouldResemble, before)
				So(fake.servedOf(identityKey)-served, ShouldBeLessThanOrEqualTo, 2*(storeVersionQuoted+1))
				soNothingLargeIn(cfg.dbFile)
				soEveryGetClosed(fake, gets+2)
			})

			Convey("with the backup's IDENTITY deleted and listing failing, its next tick fails, wrapping the "+
				"listing's failure, and changes nothing", func() {
				So(fake.DeleteFile(identityKey), ShouldBeNil)

				before := fake.keys()
				fake.failListing(errIdentityTestList)

				rec := recordBackupOps(reopened)
				So(reopened.backupTick(), ShouldWrap, errIdentityTestList)
				So(rec.recorded(), ShouldBeEmpty)
				So(fake.keys(), ShouldResemble, before)
			})
		})

		Convey("a failed download of the backup's IDENTITY fails its first tick after it reopens, wrapping the "+
			"failure, and deletes nothing", func() {
			before := fake.keys()
			errDownload := errIdentityTestDownload
			fake.failDownloading(errDownload, identityKey)

			reopened := openIncBackupStore(ctx, cfg)
			rec := recordBackupOps(reopened)

			So(reopened.backupTick(), ShouldWrap, errDownload)
			So(rec.recorded(), ShouldBeEmpty)
			So(fake.keys(), ShouldResemble, before)
		})
	})
}

// emptyDir deletes everything in dir, keeping dir.
func emptyDir(dir string) {
	entries, err := os.ReadDir(dir)
	So(err, ShouldBeNil)

	for _, entry := range entries {
		So(os.RemoveAll(filepath.Join(dir, entry.Name())), ShouldBeNil)
	}
}

// setBackupTarget makes s's ticks ship to target, keeping what s noted the
// backup holds.
func setBackupTarget(s *logStore, target backupTarget) {
	s.inc.tickMu.Lock()
	defer s.inc.tickMu.Unlock()

	s.inc.target = target
}

// identityTestHuge returns identityTestHugeBytes of content starting with the
// content of an IDENTITY holding id, so that only a read of all of it, or of
// more than any store's IDENTITY, tells it from one.
func identityTestHuge(id string) []byte {
	data := make([]byte, identityTestHugeBytes)
	copy(data, id+"\n")

	return data
}

// soNothingLargeIn asserts that no file under dir is identityTestHugeBytes or
// longer.
func soNothingLargeIn(dir string) {
	So(filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}

		info, err := entry.Info()
		if err == nil && info.Size() >= identityTestHugeBytes {
			return fmt.Errorf("%s is %d bytes", path, info.Size()) //nolint:err113 // a test's failure
		}

		return err
	}), ShouldBeNil)
}

// soEveryGetClosed asserts that fake's OpenFile has returned want readers,
// and that every one of them has been closed.
func soEveryGetClosed(fake *fakeS3Objects, want int) {
	gets, closed := fake.getsOf()
	So(gets, ShouldEqual, want)
	So(closed, ShouldEqual, gets)
}

// soTicksRefused asserts that s's next two ticks fail with errBackupClaimed,
// logging backupClaimedLogMsg at warn once, and change nothing in the backup
// directory cfg names.
func soTicksRefused(s *logStore, cfg storeConfig) {
	before := backupSums(cfg.dbBkFile)
	capture := captureLogsAtLevel("warn")
	rec := recordBackupOps(s)

	So(s.backupTick(), ShouldWrap, errBackupClaimed)
	So(s.backupTick(), ShouldWrap, errBackupClaimed)
	So(rec.recorded(), ShouldBeEmpty)
	So(backupSums(cfg.dbBkFile), ShouldResemble, before)
	So(logLinesContaining(capture.String(), backupClaimedLogMsg), ShouldHaveLength, 1)
}

func TestLogStoreIncrementalBackupOlderCopy(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a log store in production deployment that has made its first backup tick, with a copy of "+
		"its backup kept", t, func() {
		withManualBackupTicks()
		smallWALSegments()

		cfg := incBackupConfig(t, internal.Production)
		s := openIncBackupStore(ctx, cfg)

		jobs := addIncTestJobs(ctx, s, "older copy", 10)
		So(s.checkpoint(), ShouldBeNil)
		So(s.backupTick(), ShouldBeNil)

		older := filepath.Join(t.TempDir(), "older")
		So(copyCrashStore(cfg.dbBkFile, older), ShouldBeNil)

		putBack := func() {
			So(os.RemoveAll(cfg.dbBkFile), ShouldBeNil)
			So(os.Rename(older, cfg.dbBkFile), ShouldBeNil)
		}

		for _, copied := range []struct {
			how    string
			change func()
		}{
			{"", func() {}},
			{" with no mark, as an earlier build made it,", func() {
				So(os.Remove(filepath.Join(older, backupMarkFile)), ShouldBeNil)
			}},
		} {
			Convey("when the store writes past 2 more wal files, checkpoints and ticks, then the copy"+copied.how+
				" replaces the backup, as when an operator restores a snapshot of it, its next tick reads the "+
				"backup afresh, logging at warn, and leaves a backup that restores every job, with no mark in "+
				"the restored store", func() {
				jobs = slices.Concat(jobs, addUntilWritingPast(ctx, s, lastWALFile(cfg.dbFile)+2))
				So(s.checkpoint(), ShouldBeNil)
				So(s.backupTick(), ShouldBeNil)

				copied.change()
				putBack()

				jobs = slices.Concat(jobs, addIncTestJobs(ctx, s, "older copy after", 10))
				capture := captureLogsAtLevel("warn")

				So(s.backupTick(), ShouldBeNil)
				So(logLinesContaining(capture.String(), backupNotMarkedLogMsg), ShouldHaveLength, 1)

				restored := restoredBackup(cfg.dbBkFile)
				So(heldIn(restored, jobs), ShouldResemble, sortedKeys(jobs...))

				_, err := os.Lstat(filepath.Join(restored.dir, backupMarkFile))
				So(err, ShouldWrap, fs.ErrNotExist)
			})
		}

		Convey("when the next ticks find the backup it left, they log no warning and read nothing afresh, "+
			"each reading the mark once", func() {
			capture := captureLogsAtLevel("warn")
			reads := &markReadTarget{backupTarget: s.inc.target}
			setBackupTarget(s, reads)

			for i := range 3 {
				addIncTestJobs(ctx, s, fmt.Sprintf("older copy unchanged %d", i), 10)
				So(s.backupTick(), ShouldBeNil)
				So(s.inc.prepared, ShouldBeTrue)
			}

			So(s.backupTick(), ShouldBeNil)
			So(capture.String(), ShouldNotContainSubstring, backupNotMarkedLogMsg)
			So(reads.markReads(), ShouldEqual, 4)
		})

		Convey("when a tick fails after shipping a wal part, then the copy replaces the backup, the next "+
			"tick leaves a backup that restores every job", func() {
			jobs = slices.Concat(jobs, addUntilWritingPast(ctx, s, lastWALFile(cfg.dbFile)+2))

			rec := recordBackupOps(s)
			rec.afterPut = func(name string) {
				if isPart(name) {
					rec.afterPut = nil
					rec.failFromNextOp()
				}
			}

			So(s.backupTick(), ShouldWrap, errIncTestCrash)

			rec.mu.Lock()
			rec.failAt = -1
			rec.mu.Unlock()

			putBack()

			So(s.checkpoint(), ShouldBeNil)

			capture := captureLogsAtLevel("warn")

			So(s.backupTick(), ShouldBeNil)
			So(capture.String(), ShouldNotContainSubstring, backupNotMarkedLogMsg)

			restored := restoredBackup(cfg.dbBkFile)
			So(heldIn(restored, jobs), ShouldResemble, sortedKeys(jobs...))
		})

		Convey("when only the backup's mark is replaced, its next tick reads the backup afresh, logging at "+
			"warn, and the tick after finds the mark that tick put", func() {
			mark := filepath.Join(cfg.dbBkFile, backupMarkFile)
			So(os.WriteFile(mark, []byte(rand.Text()+"\n"), dbFilePermission), ShouldBeNil)

			capture := captureLogsAtLevel("warn")

			So(s.backupTick(), ShouldBeNil)
			So(logLinesContaining(capture.String(), backupNotMarkedLogMsg), ShouldHaveLength, 1)

			So(s.backupTick(), ShouldBeNil)
			So(logLinesContaining(capture.String(), backupNotMarkedLogMsg), ShouldHaveLength, 1)
			So(s.inc.prepared, ShouldBeTrue)
		})

		Convey("when the backup's mark cannot be read, its next tick fails, wrapping the failure, and changes "+
			"nothing in the backup; once it is readable again, the next tick ships the new jobs", func() {
			mark := filepath.Join(cfg.dbBkFile, backupMarkFile)
			before := backupSums(cfg.dbBkFile)

			So(os.Chmod(mark, 0), ShouldBeNil)
			Reset(func() { So(os.Chmod(mark, dbFilePermission), ShouldBeNil) })

			addIncTestJobs(ctx, s, "older copy unreadable mark", 10)

			rec := recordBackupOps(s)
			So(s.backupTick(), ShouldWrap, fs.ErrPermission)
			So(rec.recorded(), ShouldBeEmpty)

			So(os.Chmod(mark, dbFilePermission), ShouldBeNil)
			So(backupSums(cfg.dbBkFile), ShouldResemble, before)

			So(s.backupTick(), ShouldBeNil)
			So(opsNamed(rec.recorded(), "put", isPart), ShouldNotBeEmpty)
		})
	})

	Convey("Given a log store in production deployment that has made its first backup tick", t, func() {
		withManualBackupTicks()
		smallWALSegments()

		cfg := incBackupConfig(t, internal.Production)
		s := openIncBackupStore(ctx, cfg)

		jobs := addIncTestJobs(ctx, s, "gone then back", 10)
		So(s.checkpoint(), ShouldBeNil)
		So(s.backupTick(), ShouldBeNil)

		Convey("when the backup is moved away, two ticks make it again, then it is moved back over the one "+
			"they made, as when a mount comes back, the next tick leaves a backup that restores every job",
			func() {
				away := filepath.Join(t.TempDir(), "away")
				So(os.Rename(cfg.dbBkFile, away), ShouldBeNil)

				jobs = slices.Concat(jobs, addUntilWritingPast(ctx, s, lastWALFile(cfg.dbFile)+2))
				So(s.checkpoint(), ShouldBeNil)
				So(s.backupTick(), ShouldBeNil)

				jobs = slices.Concat(jobs, addIncTestJobs(ctx, s, "gone then back between", identityTestBatch))
				So(s.checkpoint(), ShouldBeNil)
				So(s.backupTick(), ShouldBeNil)

				So(os.Rename(cfg.dbBkFile, filepath.Join(t.TempDir(), "hidden")), ShouldBeNil)
				So(os.Rename(away, cfg.dbBkFile), ShouldBeNil)

				jobs = slices.Concat(jobs, addIncTestJobs(ctx, s, "gone then back after", 10))
				So(s.backupTick(), ShouldBeNil)

				restored := restoredBackup(cfg.dbBkFile)
				So(heldIn(restored, jobs), ShouldResemble, sortedKeys(jobs...))
			})
	})

	Convey("Given a log store with forced backups to S3 in development deployment that has made its first "+
		"backup tick, with a copy of its backup's objects kept", t, func() {
		withManualBackupTicks()
		smallWALSegments()

		fake := withFakeS3Objects()
		cfg := incBackupConfig(t, internal.Development)
		cfg.dbBkFile = storeWipeS3Backup
		cfg.forceBackups = true

		s := openIncBackupStore(ctx, cfg)

		jobs := addIncTestJobs(ctx, s, "older copy s3", 10)
		So(s.checkpoint(), ShouldBeNil)
		So(s.backupTick(), ShouldBeNil)

		fake.mu.Lock()
		older := maps.Clone(fake.objects)
		fake.mu.Unlock()

		Convey("when the store writes past 2 more wal files, checkpoints and ticks, then the copy replaces "+
			"the backup's objects, its next tick leaves a backup that restores every job", func() {
			jobs = slices.Concat(jobs, addUntilWritingPast(ctx, s, lastWALFile(cfg.dbFile)+2))
			So(s.checkpoint(), ShouldBeNil)
			So(s.backupTick(), ShouldBeNil)

			fake.mu.Lock()
			fake.objects = older
			fake.mu.Unlock()

			jobs = slices.Concat(jobs, addIncTestJobs(ctx, s, "older copy s3 after", 10))
			So(s.backupTick(), ShouldBeNil)

			target, err := backupTargetAt(storeWipeS3Backup, internal.Development)
			So(err, ShouldBeNil)

			dir := filepath.Join(t.TempDir(), "restored")
			So(restoreLogStore(ctx, storeConfig{dbFile: dir, configuredDBFile: dir}, target), ShouldBeNil)

			restored := openLogStoreIn(ctx, dir)

			Reset(func() { So(restored.close(ctx), ShouldBeNil) })

			So(heldIn(restored, jobs), ShouldResemble, sortedKeys(jobs...))
		})
	})
}

// markReadTarget is a backupTarget that counts the reads of the backup's
// mark.
type markReadTarget struct {
	backupTarget

	mu    sync.Mutex
	reads int
}

// readStart reads the start of name, counting it if it is the mark.
func (t *markReadTarget) readStart(name string, n int64) ([]byte, error) {
	if name == backupMarkFile {
		t.mu.Lock()
		t.reads++
		t.mu.Unlock()
	}

	return t.backupTarget.readStart(name, n)
}

// markReads returns how many reads of the mark t has made.
func (t *markReadTarget) markReads() int {
	t.mu.Lock()
	defer t.mu.Unlock()

	return t.reads
}

// foreignIdentity is the content of an IDENTITY no store wrote, and how a test
// describes it.
type foreignIdentity struct {
	how     string
	content []byte
}

// foreignIdentities returns IDENTITY contents no store writes that look most
// like a store's file: notes, and identityTestHuge of id, which only a read of
// more than any store's IDENTITY tells from id's.
func foreignIdentities(id string) []foreignIdentity {
	return []foreignIdentity{
		{"holding notes", []byte("precious notes, not an identity\n")},
		{"of 16MiB starting with its own identity", identityTestHuge(id)},
	}
}

// failOnceReadTarget is a backupTarget whose first readStart fails with
// errIdentityTestDownload.
type failOnceReadTarget struct {
	backupTarget

	failed bool
}

// readStart fails with errIdentityTestDownload the first time, then reads the
// start of name.
func (t *failOnceReadTarget) readStart(name string, n int64) ([]byte, error) {
	if !t.failed {
		t.failed = true

		return nil, errIdentityTestDownload
	}

	return t.backupTarget.readStart(name, n)
}

func TestLogStoreBackupMarkJudgedByContent(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	for _, mark := range []struct {
		how     string
		content string
	}{
		{"holding the user's notes", "my own notes\n"},
		{"holding what looks like a mark a tick puts", rand.Text() + "\n"},
	} {
		Convey("Given a log store in production deployment made with no backup, whose backup location is then a "+
			"user's directory holding precious.txt and a backup-mark "+mark.how, t, func() {
			withManualBackupTicks()

			cfg := incBackupConfig(t, internal.Production)
			bk := cfg.dbBkFile
			cfg.dbBkFile = ""

			s0, err := openLogStoreLocked(ctx, cfg)
			So(err, ShouldBeNil)
			addIncTestJobs(ctx, s0, "user mark before", 5)
			So(s0.close(ctx), ShouldBeNil)

			cfg.dbBkFile = bk
			plantFileHolding(filepath.Join(cfg.dbBkFile, backupMarkFile), mark.content)
			plantFileHolding(filepath.Join(cfg.dbBkFile, "precious.txt"), "precious\n")
			before := backupSums(cfg.dbBkFile)

			s := openIncBackupStore(ctx, cfg)
			addIncTestJobs(ctx, s, "user mark", 5)

			Convey("each tick fails with errNotABackup naming backup-mark, changing nothing", func() {
				for range 2 {
					err := s.backupTick()
					So(err, ShouldWrap, errNotABackup)
					So(err.Error(), ShouldContainSubstring, backupMarkFile)
				}

				So(backupSums(cfg.dbBkFile), ShouldResemble, before)
			})
		})

		Convey("Given a user's directory holding notes.txt and a backup-mark "+mark.how+" as dbFile", t, func() {
			cfg := incBackupConfig(t, internal.Production)
			plantFileHolding(filepath.Join(cfg.dbFile, backupMarkFile), mark.content)
			plantFileHolding(filepath.Join(cfg.dbFile, "notes.txt"), "notes\n")
			before := backupSums(cfg.dbFile)

			Convey("it is not a store directory, so an open fails with errNotStoreOrFile, changing nothing", func() {
				content, _, err := storeDirContentAt(cfg.dbFile)
				So(err, ShouldBeNil)
				So(content, ShouldEqual, storeDirForeign)

				_, err = openLogStoreLocked(ctx, cfg)
				So(err, ShouldWrap, errNotStoreOrFile)
				So(backupSums(cfg.dbFile), ShouldResemble, before)
			})
		})

		Convey("Given a development manager wiping its db, whose dbFile and dbBkFile are user directories each "+
			"holding notes.txt and a backup-mark "+mark.how, t, func() {
			cfg := incBackupConfig(t, internal.Development)
			cfg.wipeDevDB = true
			cfg.configuredDBFile = cfg.dbFile

			for _, dir := range []string{cfg.dbFile, cfg.dbBkFile} {
				plantFileHolding(filepath.Join(dir, backupMarkFile), mark.content)
				plantFileHolding(filepath.Join(dir, "notes.txt"), "notes\n")
			}

			dbBefore, bkBefore := backupSums(cfg.dbFile), backupSums(cfg.dbBkFile)

			Convey("the wipe deletes nothing in either", func() {
				So(wipeDevStore(ctx, cfg), ShouldWrap, errNotStoreOrFile)
				So(backupSums(cfg.dbFile), ShouldResemble, dbBefore)
				So(backupSums(cfg.dbBkFile), ShouldResemble, bkBefore)
			})
		})
	}

	Convey("Given a log store in production deployment made with no backup, whose backup location is then a "+
		"user's directory holding only a backup-mark.tmp of the user's", t, func() {
		withManualBackupTicks()

		cfg := incBackupConfig(t, internal.Production)
		bk := cfg.dbBkFile
		cfg.dbBkFile = ""

		s0, err := openLogStoreLocked(ctx, cfg)
		So(err, ShouldBeNil)

		addIncTestJobs(ctx, s0, "mark tmp only", 5)
		So(s0.close(ctx), ShouldBeNil)

		cfg.dbBkFile = bk
		plantFileHolding(filepath.Join(cfg.dbBkFile, backupMarkTmpName), "the user's own data\n")
		before := backupSums(cfg.dbBkFile)

		s := openIncBackupStore(ctx, cfg)
		addIncTestJobs(ctx, s, "mark tmp only more", 5)

		Convey("each tick fails with errNotABackup naming it, changing nothing, as a put of the mark comes "+
			"only after files that make the location a store's", func() {
			for range 2 {
				errt := s.backupTick()
				So(errt, ShouldWrap, errNotABackup)
				So(errt.Error(), ShouldContainSubstring, backupMarkTmpName)
			}

			So(backupSums(cfg.dbBkFile), ShouldResemble, before)
		})
	})

	Convey("Given a development manager wiping its db, whose dbBkFile is a user's directory holding only a "+
		"backup-mark.tmp of the user's", t, func() {
		cfg := incBackupConfig(t, internal.Development)
		cfg.wipeDevDB = true
		cfg.configuredDBFile = cfg.dbFile

		plantFileHolding(filepath.Join(cfg.dbBkFile, backupMarkTmpName), "the user's own data\n")
		before := backupSums(cfg.dbBkFile)

		Convey("the wipe leaves it untouched", func() {
			So(wipeDevStore(ctx, cfg), ShouldBeNil)
			So(backupSums(cfg.dbBkFile), ShouldResemble, before)
		})
	})

	Convey("Given a development store's backup made by a tick, holding its mark and a backup-mark.tmp, as a "+
		"put of a mark cut short leaves", t, func() {
		withManualBackupTicks()

		cfg := incBackupConfig(t, internal.Development)
		cfg.forceBackups = true
		s := openIncBackupStore(ctx, cfg)
		addIncTestJobs(ctx, s, "wipe cut short", 5)
		So(s.checkpoint(), ShouldBeNil)
		So(s.backupTick(), ShouldBeNil)
		So(s.close(ctx), ShouldBeNil)
		plantFileHolding(filepath.Join(cfg.dbBkFile, backupMarkTmpName), "partial")

		cfg.wipeDevDB = true
		cfg.configuredDBFile = cfg.dbFile

		Convey("a development wipe cut short at each of its removals in turn leaves a backup the next wipe "+
			"empties, keeping its directory, after which a tick makes a backup there", func() {
			names := backupNames(cfg.dbBkFile)
			base := t.TempDir()

			Reset(func() { wipeRemoveHook.Store(nil) })

			for k, name := range names {
				kc := cfg
				kc.dbFile = filepath.Join(base, fmt.Sprintf("store%d", k))
				kc.dbBkFile = filepath.Join(base, fmt.Sprintf("backup%d", k))
				kc.configuredDBFile = kc.dbFile
				So(os.CopyFS(kc.dbBkFile, os.DirFS(cfg.dbBkFile)), ShouldBeNil)

				stop := func(removing string) error {
					if removing == name {
						return errIncTestCrash
					}

					return nil
				}
				wipeRemoveHook.Store(&stop)

				So(wipeDevStore(ctx, kc), ShouldBeNil)
				So(kc.dbBkFile, shouldExist)

				wipeRemoveHook.Store(nil)

				So(wipeDevStore(ctx, kc), ShouldBeNil)
				So(dirNames(t, kc.dbBkFile), ShouldBeEmpty)

				soTickMakesBackup(ctx, kc, k)
			}
		})
	})

	Convey("Given a development store's backup made by a tick to a fake S3 prefix", t, func() {
		withManualBackupTicks()

		fake := withFakeS3Objects()
		cfg := incBackupConfig(t, internal.Development)
		cfg.dbBkFile = storeWipeS3Backup
		cfg.forceBackups = true

		s := openIncBackupStore(ctx, cfg)
		addIncTestJobs(ctx, s, "s3 wipe cut short", 5)
		So(s.checkpoint(), ShouldBeNil)
		So(s.backupTick(), ShouldBeNil)
		So(s.close(ctx), ShouldBeNil)

		cfg.wipeDevDB = true
		cfg.configuredDBFile = cfg.dbFile

		Convey("a development wipe cut short at each of its deletes in turn leaves a backup the next wipe "+
			"removes", func() {
			fake.mu.Lock()
			made := maps.Clone(fake.objects)
			fake.mu.Unlock()

			for _, key := range slices.Sorted(maps.Keys(made)) {
				fake.mu.Lock()
				fake.objects = maps.Clone(made)
				fake.deleteErrs = nil
				fake.mu.Unlock()

				fake.failDeleting(errIncTestCrash, key)
				So(wipeDevStore(ctx, cfg), ShouldBeNil)
				So(fake.keys(), ShouldContain, key)

				fake.mu.Lock()
				fake.deleteErrs = nil
				fake.mu.Unlock()

				So(wipeDevStore(ctx, cfg), ShouldBeNil)
				So(fake.keys(), ShouldBeEmpty)
			}
		})
	})

	Convey("Given a log store with forced backups to a fake S3 prefix that has made a backup tick", t, func() {
		withManualBackupTicks()

		fake := withFakeS3Objects()
		cfg := incBackupConfig(t, internal.Development)
		cfg.dbBkFile = storeWipeS3Backup
		cfg.forceBackups = true

		s := openIncBackupStore(ctx, cfg)
		addIncTestJobs(ctx, s, "s3 mark tmp", 5)
		So(s.checkpoint(), ShouldBeNil)
		So(s.backupTick(), ShouldBeNil)

		Convey("a restore of a backup holding a backup-mark.tmp object, which no store writes to S3, leaves it "+
			"out, naming it in its warning", func() {
			fake.putData(storeWipeS3Key+"/"+backupMarkTmpName, []byte("the user's own data\n"))

			target, err := backupTargetAt(storeWipeS3Backup, internal.Development)
			So(err, ShouldBeNil)

			capture := captureLogsAtLevel("warn")
			dir := filepath.Join(t.TempDir(), "restored")
			So(restoreLogStore(ctx, storeConfig{dbFile: dir, configuredDBFile: dir}, target), ShouldBeNil)

			skipped := logLinesContaining(capture.String(), restoreForeignSkippedLogMsg)
			So(skipped, ShouldHaveLength, 1)
			So(skipped[0], ShouldContainSubstring, backupMarkTmpName)
			So(filepath.Join(dir, backupMarkTmpName), shouldNotExist)
		})

		Convey("a backup-mark.tmp object, which no store writes to S3, is kept by a tick reading the backup "+
			"afresh, which names it in its warning", func() {
			tmpKey := storeWipeS3Key + "/" + backupMarkTmpName
			fake.putData(tmpKey, []byte("the user's own data\n"))
			fake.putData(storeWipeS3Key+"/"+backupMarkFile, []byte(rand.Text()+"\n"))

			capture := captureLogsAtLevel("warn")

			So(s.backupTick(), ShouldBeNil)
			So(fake.keys(), ShouldContain, tmpKey)

			kept := logLinesContaining(capture.String(), backupForeignTmpKeptLogMsg)
			So(kept, ShouldHaveLength, 1)
			So(kept[0], ShouldContainSubstring, backupMarkTmpName)
		})

		Convey("a development wipe keeps a backup-mark.tmp object, naming it in its warning, and deletes the "+
			"backup's other objects", func() {
			tmpKey := storeWipeS3Key + "/" + backupMarkTmpName
			fake.putData(tmpKey, []byte("the user's own data\n"))

			wc := cfg
			wc.dbFile = filepath.Join(t.TempDir(), "none")
			wc.configuredDBFile = wc.dbFile
			wc.wipeDevDB = true

			capture := captureLogsAtLevel("warn")

			So(wipeDevStore(ctx, wc), ShouldBeNil)
			So(fake.keys(), ShouldResemble, []string{tmpKey})
			So(capture.String(), ShouldContainSubstring, backupMarkTmpName)
		})
	})

	conveyUnlessRoot("Given a store's backup whose backup-mark cannot be read", t, func() {
		withManualBackupTicks()

		cfg := incBackupConfig(t, internal.Production)
		s := openIncBackupStore(ctx, cfg)
		jobs := addIncTestJobs(ctx, s, "unreadable mark", 5)
		So(s.checkpoint(), ShouldBeNil)
		So(s.backupTick(), ShouldBeNil)

		mark := filepath.Join(cfg.dbBkFile, backupMarkFile)
		So(os.Chmod(mark, 0), ShouldBeNil)
		Reset(func() { So(os.Chmod(mark, dbFilePermission), ShouldBeNil) })

		Convey("a restore of it restores every job, naming the mark in its warning, as it never copies it",
			func() {
				capture := captureLogsAtLevel("warn")

				dir := filepath.Join(t.TempDir(), "restored")
				So(restoreLogStore(ctx, storeConfig{dbFile: dir, configuredDBFile: dir}, dirTarget{path: cfg.dbBkFile}),
					ShouldBeNil)

				restored := openLogStoreIn(ctx, dir)

				Reset(func() { So(restored.close(ctx), ShouldBeNil) })
				So(heldIn(restored, jobs), ShouldResemble, sortedKeys(jobs...))

				skipped := logLinesContaining(capture.String(), restoreForeignSkippedLogMsg)
				So(skipped, ShouldHaveLength, 1)
				So(skipped[0], ShouldContainSubstring, backupMarkFile)
			})
	})

	Convey("Given a closed log store in production deployment that has made a backup tick, with a backup-mark "+
		"holding what looks like a mark a tick puts in its store directory", t, func() {
		withManualBackupTicks()

		cfg := incBackupConfig(t, internal.Production)
		s, err := openLogStoreLocked(ctx, cfg)
		So(err, ShouldBeNil)

		addIncTestJobs(ctx, s, "mark wiped", 5)
		So(s.checkpoint(), ShouldBeNil)
		So(s.backupTick(), ShouldBeNil)
		So(s.close(ctx), ShouldBeNil)
		So(filepath.Join(cfg.dbBkFile, backupMarkFile), shouldExist)

		storeMark := filepath.Join(cfg.dbFile, backupMarkFile)
		plantFileHolding(storeMark, rand.Text()+"\n")

		Convey("a development wipe deletes the backup's mark but keeps the store directory's, which no store "+
			"writes there, naming it in a warning", func() {
			cfg.deployment = internal.Development
			cfg.wipeDevDB = true
			cfg.configuredDBFile = cfg.dbFile

			capture := captureLogsAtLevel("warn")

			So(wipeDevStore(ctx, cfg), ShouldBeNil)
			So(filepath.Join(cfg.dbBkFile, backupMarkFile), shouldNotExist)
			So(storeMark, shouldExist)
			So(capture.String(), ShouldContainSubstring, backupMarkFile)
		})
	})

	Convey("Given a log store in production deployment that has made a backup tick", t, func() {
		withManualBackupTicks()

		cfg := incBackupConfig(t, internal.Production)
		s := openIncBackupStore(ctx, cfg)

		jobs := addIncTestJobs(ctx, s, "foreign mark", 10)
		So(s.checkpoint(), ShouldBeNil)
		So(s.backupTick(), ShouldBeNil)

		mark := filepath.Join(cfg.dbBkFile, backupMarkFile)

		Convey("when a user's backup-mark replaces its mark, its ticks fail with errBackupForeignFile naming "+
			"it, changing nothing, and a restore leaves it out, naming it; once it is moved, the next tick "+
			"ships the new jobs", func() {
			So(os.WriteFile(mark, []byte("my own notes\n"), dbFilePermission), ShouldBeNil)

			jobs = slices.Concat(jobs, addIncTestJobs(ctx, s, "foreign mark more", 10))
			before := backupSums(cfg.dbBkFile)

			for range 2 {
				errt := s.backupTick()
				So(errt, ShouldWrap, errBackupForeignFile)
				So(errt.Error(), ShouldContainSubstring, backupMarkFile)
			}

			So(backupSums(cfg.dbBkFile), ShouldResemble, before)

			capture := captureLogsAtLevel("warn")
			restored := restoredBackup(cfg.dbBkFile)
			skipped := logLinesContaining(capture.String(), restoreForeignSkippedLogMsg)
			So(skipped, ShouldHaveLength, 1)
			So(skipped[0], ShouldContainSubstring, backupMarkFile)

			_, errs := os.Lstat(filepath.Join(restored.dir, backupMarkFile))
			So(errs, ShouldWrap, fs.ErrNotExist)

			So(os.Rename(mark, filepath.Join(t.TempDir(), backupMarkFile)), ShouldBeNil)
			So(s.backupTick(), ShouldBeNil)
			So(heldIn(restoredBackup(cfg.dbBkFile), jobs), ShouldResemble, sortedKeys(jobs...))
		})

		Convey("when, with it closed, a user's backup-mark of a mark's length but outside the base32 alphabet "+
			"replaces its mark, the reopened store, judging the mark by its content, fails its first tick "+
			"with errBackupForeignFile, leaving it as it was", func() {
			So(s.close(ctx), ShouldBeNil)

			content := strings.Repeat("0", backupMarkChars) + "\n"
			So(os.WriteFile(mark, []byte(content), dbFilePermission), ShouldBeNil)

			reopened := openIncBackupStore(ctx, cfg)
			So(reopened.backupTick(), ShouldWrap, errBackupForeignFile)

			data, err := os.ReadFile(mark)
			So(err, ShouldBeNil)
			So(string(data), ShouldEqual, content)
		})

		Convey("a restore of a backup holding a backup-mark.tmp, as a crash in the put of a mark leaves, "+
			"leaves it out without naming it", func() {
			plantFileHolding(filepath.Join(cfg.dbBkFile, backupMarkTmpName), "partial")

			capture := captureLogsAtLevel("warn")
			restored := restoredBackup(cfg.dbBkFile)

			So(logLinesContaining(capture.String(), restoreForeignSkippedLogMsg), ShouldBeEmpty)
			So(filepath.Join(restored.dir, backupMarkTmpName), shouldNotExist)
		})

		Convey("when the backup holds a .tmp no store writes and ticks keep failing after changing the "+
			"backup, so each reads it afresh, they warn of it once, and again only once it holds another",
			func() {
				plantFile(filepath.Join(cfg.dbBkFile, "notes.tmp"))

				rec := recordBackupOps(s)
				rec.failOn = "put " + backupMarkFile

				capture := captureLogsAtLevel("warn")

				for i := range 4 {
					if i == 2 {
						plantFile(filepath.Join(cfg.dbBkFile, "more.tmp"))
					}

					addIncTestJobs(ctx, s, fmt.Sprintf("foreign warned %d", i), 5)
					So(s.backupTick(), ShouldWrap, errIncTestCrash)
				}

				kept := logLinesContaining(capture.String(), backupForeignTmpKeptLogMsg)
				So(kept, ShouldHaveLength, 2)
				So(kept[0], ShouldNotContainSubstring, "more.tmp")
				So(kept[1], ShouldContainSubstring, "more.tmp")
			})

		Convey("when the backup holds a backup-mark.tmp, as a crash in the put of a mark leaves, the next tick "+
			"that reads the backup afresh deletes it, naming it in no warning", func() {
			tmp := filepath.Join(cfg.dbBkFile, backupMarkTmpName)
			plantFileHolding(tmp, "partial")
			So(os.WriteFile(mark, []byte(rand.Text()+"\n"), dbFilePermission), ShouldBeNil)

			capture := captureLogsAtLevel("warn")

			So(s.backupTick(), ShouldBeNil)
			So(tmp, shouldNotExist)
			So(logLinesContaining(capture.String(), backupForeignTmpKeptLogMsg), ShouldBeEmpty)
		})
	})
}

// soTickMakesBackup opens a store with cfg, the k-th of a test's, and
// requires its first tick to make a backup at cfg's location.
func soTickMakesBackup(ctx context.Context, cfg storeConfig, k int) {
	cfg.wipeDevDB = false
	s := openIncBackupStore(ctx, cfg)
	addIncTestJobs(ctx, s, fmt.Sprintf("tick after wipe %d", k), 5)
	So(s.checkpoint(), ShouldBeNil)
	So(s.backupTick(), ShouldBeNil)
}

func TestLogStoreIncrementalBackupRemadeMidRun(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a log store in production deployment whose second backup tick found it held every wal file "+
		"from its checkpoint's on", t, func() {
		withManualBackupTicks()
		smallWALSegments()

		cfg := incBackupConfig(t, internal.Production)
		s := openIncBackupStore(ctx, cfg)

		first := addIncTestJobs(ctx, s, "remade mid-run", 10)
		So(s.checkpoint(), ShouldBeNil)
		So(s.backupTick(), ShouldBeNil)

		jobs := slices.Concat(first, addUntilWritingPast(ctx, s, lastWALFile(cfg.dbFile)+2))
		So(s.backupTick(), ShouldBeNil)

		Convey("when the backup's directory is removed and a checkpoint runs during the tick that makes it "+
			"again, after its history step, as it ships its first wal part, that tick leaves a backup that "+
			"restores every job", func() {
			So(os.RemoveAll(cfg.dbBkFile), ShouldBeNil)

			var ckptErr error

			rec := recordBackupOps(s)
			rec.afterPut = func(name string) {
				if !isPart(name) {
					return
				}

				rec.afterPut = nil
				ckptErr = s.checkpoint()
			}

			So(s.backupTick(), ShouldBeNil)
			So(rec.afterPut, ShouldBeNil)
			So(ckptErr, ShouldBeNil)

			restored := restoredBackup(cfg.dbBkFile)
			So(heldIn(restored, jobs), ShouldResemble, sortedKeys(jobs...))
		})
	})

	Convey("Given a log store in production deployment whose second backup tick kept back a checkpoint whose "+
		"histFrom was past the sealed history, then a seal", t, func() {
		withManualBackupTicks()
		smallWALSegments()
		pauseLogFolder()

		cfg := incBackupConfig(t, internal.Production)
		s := openIncBackupStore(ctx, cfg)

		first := addIncTestJobs(ctx, s, "remade kept back", 20)
		So(s.checkpoint(), ShouldBeNil)
		So(s.backupTick(), ShouldBeNil)

		archiveIncTestJobs(s, first[:5])
		So(s.foldNow(), ShouldBeNil)
		So(s.checkpoint(), ShouldBeNil)

		keptBack := s.checkpointFrom()
		jobs := slices.Concat(first, addUnsealedUntilWritingPast(ctx, s, lastWALFile(cfg.dbFile)+2))

		So(s.backupTick(), ShouldBeNil)
		So(backupCheckpoints(cfg.dbBkFile), ShouldNotContain, keptBack)
		So(s.sealNow(), ShouldBeNil)

		Convey("when the backup's directory is removed, then a checkpoint whose histFrom is past the sealed "+
			"history deletes the wal files the kept-back one needs, the next tick leaves a backup that "+
			"restores every job", func() {
			So(os.RemoveAll(cfg.dbBkFile), ShouldBeNil)

			archiveIncTestJobs(s, first[5:10])
			So(s.foldNow(), ShouldBeNil)
			So(s.checkpoint(), ShouldBeNil)

			So(s.backupTick(), ShouldBeNil)

			restored := restoredBackup(cfg.dbBkFile)
			So(heldIn(restored, jobs), ShouldResemble, sortedKeys(jobs...))
		})
	})

	Convey("Given a log store in production deployment that has made its first backup tick", t, func() {
		withManualBackupTicks()

		cfg := incBackupConfig(t, internal.Production)
		s := openIncBackupStore(ctx, cfg)

		addIncTestJobs(ctx, s, "version guard", 10)
		So(s.checkpoint(), ShouldBeNil)
		So(s.backupTick(), ShouldBeNil)

		Convey("when the backup lacks VERSION and the walFrom wal file of the checkpoint it holds, VERSION is "+
			"not shipped, so restore refuses the backup", func() {
			ckpt := s.checkpointFrom()
			b := s.inc

			So(os.Remove(filepath.Join(cfg.dbBkFile, storeVersionFile)), ShouldBeNil)

			for _, part := range b.parts[ckpt] {
				So(os.Remove(filepath.Join(cfg.dbBkFile, part.name)), ShouldBeNil)
			}

			delete(b.parts, ckpt)
			b.versionPending, b.versionFrom = true, 0

			So(s.shipVersion(ckpt), ShouldBeNil)
			So(backupNames(cfg.dbBkFile), ShouldNotContain, storeVersionFile)

			_, _, err := openLogBackupFileInspector(cfg.dbBkFile)
			So(err, ShouldWrap, errNotABackup)
		})
	})
}

// addUnsealedUntilWritingPast is addUntilWritingPast without sealing the open
// history segment.
func addUnsealedUntilWritingPast(ctx context.Context, s *logStore, n uint32) []*Job {
	var added []*Job

	for i := 0; ; i++ {
		if durFile, _ := s.w.Durable(); durFile > n {
			return added
		}

		So(i, ShouldBeLessThan, 1000)

		added = append(added, addIncTestJobs(ctx, s, fmt.Sprintf("unsealed past %d", i), identityTestBatch)...)
	}
}

func TestStoreIdentity(t *testing.T) {
	Convey("Given a new store directory", t, func() {
		dir := filepath.Join(t.TempDir(), "store")
		So(createStoreDir(dir, dir), ShouldBeNil)

		id, err := storeIdentity(dir, dir)
		So(err, ShouldBeNil)
		So(id, ShouldHaveLength, 2*storeIdentityBytes)

		Convey("its identity is kept by a later read", func() {
			again, errs := storeIdentity(dir, dir)
			So(errs, ShouldBeNil)
			So(again, ShouldEqual, id)
		})

		Convey("another store gets another identity", func() {
			otherDir := filepath.Join(t.TempDir(), "other")
			So(createStoreDir(otherDir, otherDir), ShouldBeNil)

			other, errs := storeIdentity(otherDir, otherDir)
			So(errs, ShouldBeNil)
			So(other, ShouldNotEqual, id)
		})

		Convey("an identity file holding no identity fails the read with errStoreForeignFile, naming it, and "+
			"is left as it was", func() {
			path := filepath.Join(dir, storeIdentityFile)

			for _, content := range []string{
				"abcd\n",
				"0123456789abcdefghijklmnopqrstuv\n",
				"0123456789abcdef0123456789abcdef",
				"0123456789abcdef0123456789abcdef0\n",
				"not an identity\n",
				"",
			} {
				So(os.WriteFile(path, []byte(content), dbFilePermission), ShouldBeNil)

				_, errs := storeIdentity(dir, dir)
				So(errs, ShouldWrap, errStoreForeignFile)
				So(errs.Error(), ShouldEndWith, path+"; move it aside")

				data, errr := os.ReadFile(path)
				So(errr, ShouldBeNil)
				So(string(data), ShouldEqual, content)
			}
		})

		Convey("an unreadable identity file fails the read, leaving the file as it was", func() {
			path := filepath.Join(dir, storeIdentityFile)

			So(os.Chmod(path, 0), ShouldBeNil)
			Reset(func() { So(os.Chmod(path, dbFilePermission), ShouldBeNil) })

			_, errs := storeIdentity(dir, dir)
			So(errs, ShouldWrap, fs.ErrPermission)

			So(os.Chmod(path, dbFilePermission), ShouldBeNil)
			So(readIdentity(dir), ShouldEqual, id)
		})
	})
}

func TestLogStoreIncrementalBackupForeignLocation(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a log store in production deployment that has made no backup, with 3 jobs and a checkpoint",
		t, func() {
			withManualBackupTicks()

			cfg := incBackupConfig(t, internal.Production)
			s := openIncBackupStore(ctx, cfg)
			jobs := addIncTestJobs(ctx, s, "foreign location", 3)
			So(s.checkpoint(), ShouldBeNil)

			precious := filepath.Join(cfg.dbBkFile, "precious.txt")

			Convey("whose backup directory holds only precious.txt and a VERSION.tmp, each tick fails naming "+
				"the backup and precious.txt, changing nothing in it", func() {
				plantFileHolding(precious, "user data\n")
				plantFileHolding(filepath.Join(cfg.dbBkFile, "VERSION.tmp"), "wr-store 1\n")

				before := backupSums(cfg.dbBkFile)
				rec := recordBackupOps(s)

				for range 2 {
					err := s.backupTick()
					So(err, ShouldWrap, errNotABackup)
					So(err.Error(), ShouldContainSubstring, cfg.dbBkFile+" holds precious.txt and none of a "+
						"store's files")
				}

				So(rec.recorded(), ShouldBeEmpty)
				So(backupSums(cfg.dbBkFile), ShouldResemble, before)
			})

			Convey("whose backup directory holds only an IDENTITY no store writes, its tick fails naming it, "+
				"as that check comes first, changing nothing", func() {
				plantFileHolding(filepath.Join(cfg.dbBkFile, storeIdentityFile), storeTestForeignIdentity)

				before := backupSums(cfg.dbBkFile)
				rec := recordBackupOps(s)

				err := s.backupTick()
				So(err, ShouldWrap, errBackupForeignFile)
				So(err.Error(), ShouldContainSubstring, storeIdentityFile)
				So(rec.recorded(), ShouldBeEmpty)
				So(backupSums(cfg.dbBkFile), ShouldResemble, before)
			})

			Convey("whose backup directory holds only its own IDENTITY, as a first tick cut short after "+
				"shipping it leaves, its tick ships the backup, which restores every job", func() {
				data, err := os.ReadFile(filepath.Join(cfg.dbFile, storeIdentityFile))
				So(err, ShouldBeNil)
				plantFileHolding(filepath.Join(cfg.dbBkFile, storeIdentityFile), string(data))

				So(s.backupTick(), ShouldBeNil)
				So(heldIn(restoredBackup(cfg.dbBkFile), jobs), ShouldResemble, sortedKeys(jobs...))
			})

			Convey("whose backup directory holds another store's IDENTITY and precious.txt, its tick makes "+
				"the backup again as a first backup, leaving precious.txt, and it restores every job", func() {
				plantFileHolding(filepath.Join(cfg.dbBkFile, storeIdentityFile),
					strings.Repeat("ab", storeIdentityBytes)+"\n")
				plantFileHolding(precious, "user data\n")

				capture := captureLogsAtLevel("warn")

				Reset(clog.ToDefault)

				So(s.backupTick(), ShouldBeNil)
				So(logLinesContaining(capture.String(), backupOtherStoreLogMsg), ShouldHaveLength, 1)
				So(readIdentity(cfg.dbBkFile), ShouldEqual, s.identity)
				So(precious, shouldExist)
				So(heldIn(restoredBackup(cfg.dbBkFile), jobs), ShouldResemble, sortedKeys(jobs...))
			})
		})

	Convey("Given a log store with forced backups to S3 in development deployment that has made no backup, "+
		"with 3 jobs and a checkpoint", t, func() {
		withManualBackupTicks()

		fake := withFakeS3Objects()
		cfg := incBackupConfig(t, internal.Development)
		cfg.dbBkFile = storeWipeS3Backup
		cfg.forceBackups = true

		s := openIncBackupStore(ctx, cfg)
		jobs := addIncTestJobs(ctx, s, "foreign location s3", 3)
		So(s.checkpoint(), ShouldBeNil)

		identityKey := storeWipeS3Key + "/" + storeIdentityFile

		Convey("whose prefix holds only precious.txt and a VERSION.tmp, each tick fails naming the backup "+
			"and precious.txt, changing nothing in it", func() {
			fake.putData(storeWipeS3Key+"/precious.txt", []byte("user data\n"))
			fake.putData(storeWipeS3Key+"/VERSION.tmp", []byte("wr-store 1\n"))

			before := fake.keys()
			rec := recordBackupOps(s)

			for range 2 {
				err := s.backupTick()
				So(err, ShouldWrap, errNotABackup)
				So(err.Error(), ShouldContainSubstring, storeWipeS3Key+" holds precious.txt and none of a "+
					"store's files")
			}

			So(rec.recorded(), ShouldBeEmpty)
			So(fake.keys(), ShouldResemble, before)
		})

		Convey("whose prefix holds a VERSION longer than any store's, its tick fails naming it without "+
			"downloading it, changing nothing", func() {
			fake.putData(storeWipeS3Key+"/"+storeVersionFile, []byte(strings.Repeat("wr-store 1\n", 64)))

			before := fake.keys()
			rec := recordBackupOps(s)

			err := s.backupTick()
			So(err, ShouldWrap, errBackupForeignFile)
			So(err.Error(), ShouldContainSubstring, storeVersionFile)
			So(fake.downloaded(), ShouldBeEmpty)
			So(rec.recorded(), ShouldBeEmpty)
			So(fake.keys(), ShouldResemble, before)
		})

		Convey("whose prefix holds only its own IDENTITY, its tick downloads it once and ships the backup, "+
			"which restores every job", func() {
			data, err := os.ReadFile(filepath.Join(cfg.dbFile, storeIdentityFile))
			So(err, ShouldBeNil)
			fake.putData(identityKey, data)

			So(s.backupTick(), ShouldBeNil)
			So(fake.downloaded(), ShouldResemble, []string{identityKey})

			target, errt := backupTargetAt(storeWipeS3Backup, internal.Development)
			So(errt, ShouldBeNil)

			dir := filepath.Join(t.TempDir(), "restored")
			So(restoreLogStore(ctx, storeConfig{dbFile: dir, configuredDBFile: dir}, target), ShouldBeNil)

			restored := openLogStoreIn(ctx, dir)

			Reset(func() { So(restored.close(ctx), ShouldBeNil) })

			So(heldIn(restored, jobs), ShouldResemble, sortedKeys(jobs...))
		})
	})
}

func TestStoreOpenKeepsIdentityNotWrs(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a closed store holding 2 jobs at the target of a link at the db file", t, func() {
		cfg, _ := logStoreOpenConfig(t)
		target := filepath.Join(t.TempDir(), "target.db")
		So(os.Symlink(target, cfg.dbFile), ShouldBeNil)

		s, err := openLogStoreLocked(ctx, cfg)
		So(err, ShouldBeNil)
		addIncTestJobs(ctx, s, "identity not wr's", 2)
		original := s.identity
		So(s.close(ctx), ShouldBeNil)

		path := filepath.Join(target, storeIdentityFile)
		named := filepath.Join(cfg.dbFile, storeIdentityFile)

		for _, foreign := range append(foreignIdentities(original), []foreignIdentity{
			{"that is empty", nil},
			{"holding its identity without the newline", []byte(original)},
			{"longer than any store's", []byte(strings.Repeat("ab", 64) + "\n")},
		}...) {
			Convey("with an IDENTITY "+foreign.how+", a manager start refuses, naming it under the db file and "+
				"saying to move it aside and start wr again, reading no more than 1MiB, and changes nothing "+
				"in the store", func() {
				So(os.WriteFile(path, foreign.content, dbFilePermission), ShouldBeNil)

				before := backupSums(target)

				var (
					opened store
					errs   error
				)

				allocated := bytesAllocatedBy(func() { opened, _, errs = openStore(ctx, cfg) })

				Reset(func() {
					if opened != nil {
						So(opened.close(ctx), ShouldBeNil)
					}
				})

				So(errs, ShouldWrap, errStoreForeignFile)
				So(errs.Error(), ShouldEndWith, named+"; move it aside and start wr again")
				So(errs.Error(), ShouldNotContainSubstring, target)
				So(allocated, ShouldBeLessThan, 1<<20)
				So(backupSums(target), ShouldResemble, before)

				Convey("as does an open that starts no manager, without advice to start wr again", func() {
					_, errs = openLogStoreLocked(ctx, cfg)
					So(errs, ShouldWrap, errStoreForeignFile)
					So(errs.Error(), ShouldEndWith, named+"; move it aside")
					So(backupSums(target), ShouldResemble, before)
				})
			})
		}

		Convey("with no IDENTITY, as a store made before identities, an open gives it a new one", func() {
			So(os.Remove(path), ShouldBeNil)

			r, errs := openLogStoreLocked(ctx, cfg)
			So(errs, ShouldBeNil)
			Reset(func() { So(r.close(ctx), ShouldBeNil) })

			So(r.identity, ShouldHaveLength, 2*storeIdentityBytes)
			So(r.identity, ShouldNotEqual, original)
			So(readIdentity(target), ShouldEqual, r.identity)
		})

		Convey("with a VERSION of 16MiB starting with this wr's format, an open fails as corrupt, reading no "+
			"more than 1MiB, and changes nothing in the store", func() {
			version := filepath.Join(target, storeVersionFile)
			huge := make([]byte, identityTestHugeBytes)
			copy(huge, fmt.Sprintf("%s%d\n", storeVersionPrefix, storeVersion))
			So(os.WriteFile(version, huge, dbFilePermission), ShouldBeNil)

			before := backupSums(target)

			var errs error

			allocated := bytesAllocatedBy(func() { _, errs = openLogStoreLocked(ctx, cfg) })

			So(errs, ShouldWrap, errStoreCorrupt)
			So(allocated, ShouldBeLessThan, 1<<20)
			So(backupSums(target), ShouldResemble, before)
		})
	})

	Convey("Given a closed store at the target of a link at the db file, with a directory backup", t, func() {
		cfg, _ := logStoreOpenConfig(t)
		target := filepath.Join(t.TempDir(), "target.db")
		So(os.Symlink(target, cfg.dbFile), ShouldBeNil)
		closedLogStoreWithBackup(ctx, cfg)

		identity := filepath.Join(target, storeIdentityFile)
		version := filepath.Join(target, storeVersionFile)
		named := filepath.Join(cfg.dbFile, storeIdentityFile)

		for _, damage := range []struct {
			how    string
			damage func()
		}{
			{"a VERSION that names no store format", func() { plantFileHolding(version, "garbage\n") }},
			{"no VERSION", func() { So(os.Remove(version), ShouldBeNil) }},
		} {
			for _, foreign := range foreignIdentities(readIdentity(target)) {
				Convey("damaged by "+damage.how+" and with an IDENTITY "+foreign.how+", a manager start refuses "+
					"to restore over it, naming the IDENTITY, reading no more than 1MiB, and changes nothing in "+
					"the store or the backup", func() {
					damage.damage()
					So(os.WriteFile(identity, foreign.content, dbFilePermission), ShouldBeNil)

					before := storeDirIdentity(t, target)
					backup := backupSums(cfg.dbBkFile)

					var (
						opened store
						errs   error
					)

					allocated := bytesAllocatedBy(func() { opened, _, errs = openStore(ctx, cfg) })

					Reset(func() {
						if opened != nil {
							So(opened.close(ctx), ShouldBeNil)
						}
					})

					So(errs, ShouldWrap, errDamagedStoreHoldsForeign)
					So(errs, ShouldWrap, errStoreCorrupt)
					So(errs.Error(), ShouldContainSubstring, cfg.dbFile+" is a damaged store, but it holds "+
						storeIdentityFile+", which no store writes")
					So(errs.Error(), ShouldNotContainSubstring, target)
					So(allocated, ShouldBeLessThan, 1<<20)
					So(storeDirIdentity(t, target), ShouldResemble, before)
					So(backupSums(cfg.dbBkFile), ShouldResemble, backup)
					soNoRestoreLeftovers(target)
				})
			}

			conveyUnlessRoot("damaged by "+damage.how+" and with an unreadable IDENTITY, a manager start fails on the "+
				"read, restoring nothing, and changes nothing in the store", func() {
				damage.damage()

				before := storeDirIdentity(t, target)

				So(os.Chmod(identity, 0), ShouldBeNil)
				Reset(func() { So(os.Chmod(identity, dbFilePermission), ShouldBeNil) })

				opened, msg, errs := openStore(ctx, cfg)

				Reset(func() {
					if opened != nil {
						So(opened.close(ctx), ShouldBeNil)
					}
				})

				So(errs, ShouldWrap, fs.ErrPermission)
				So(errs, ShouldWrap, ErrDBUnreadable)
				So(errs.Error(), ShouldContainSubstring, named)
				So(errs.Error(), ShouldNotContainSubstring, target)
				So(msg, ShouldBeBlank)
				So(os.Chmod(identity, dbFilePermission), ShouldBeNil)
				So(storeDirIdentity(t, target), ShouldResemble, before)
				soNoRestoreLeftovers(target)
			})

			Convey("damaged by "+damage.how+" and with its own IDENTITY, a manager start restores it from the "+
				"backup", func() {
				damage.damage()

				opened, msg, errs := openStore(ctx, cfg)
				So(errs, ShouldBeNil)
				So(opened.close(ctx), ShouldBeNil)
				So(msg, ShouldStartWith, "recreated corrupt (?) db file "+cfg.dbFile)
				So(readIdentity(target), ShouldEqual, readIdentity(cfg.dbBkFile))
			})
		}
	})
}
