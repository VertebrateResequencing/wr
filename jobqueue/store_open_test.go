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

// Tests of the store lock and VERSION (spec C7): a manager that cannot take
// the lock beside dbFile, or that finds a store from a newer wr, changes
// nothing.

import (
	"archive/tar"
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/VertebrateResequencing/wr/clog"
	"github.com/VertebrateResequencing/wr/internal"
	"github.com/VertebrateResequencing/wr/jobqueue/wal"
	"github.com/minio/minio-go/v7"
	. "github.com/smartystreets/goconvey/convey"
)

const (
	// storeOpenLockedTimeout is the managerDBOpenTimeout C7 test 1 runs with.
	storeOpenLockedTimeout = 100 * time.Millisecond

	// storeOpenLockedBound is how soon C7 test 1's refused open must return.
	storeOpenLockedBound = time.Second

	// storeOpenRepGroup is the RepGroup of the jobs these tests store.
	storeOpenRepGroup = "store-open"

	// storeOpenForeignVersion is a VERSION of other software's, as a source
	// tree holds, which names no store format.
	storeOpenForeignVersion = "1.2.3\n"

	// storeOpenGarbageVersionSize is the size of the garbage VERSION a test
	// writes, far more than an error should quote.
	storeOpenGarbageVersionSize = 4096

	// storeOpenUnwritableDirMode leaves a directory readable but lets nothing
	// be created in it.
	storeOpenUnwritableDirMode os.FileMode = 0o500

	// storeOpenUnreadableFileMode lets nothing read or write a file.
	storeOpenUnreadableFileMode os.FileMode = 0

	// dbUnreadableDirMode is the mode of a directory a test makes, or puts
	// back once it has denied access to it.
	dbUnreadableDirMode os.FileMode = 0o700

	// dgbDeadlineSlack is how much longer than an open's lock timeout a test
	// gives the open before declaring it hung. It is a hang detector, not a
	// latency budget: it turns an unbounded wait for a lock into a named
	// failure instead of go test's 10-minute panic.
	dgbDeadlineSlack = 5 * time.Second

	// storePutBackLongName is longer than any file name a file system takes,
	// so looking for it fails with ENAMETOOLONG, not ENOENT.
	storePutBackLongName = 300
)

// errStoreNotLog is returned by openLogStoreLocked if it opens another kind of
// store.
var errStoreNotLog = errors.New("opened store is not a log store")

const (
	// storeRestoreRepGroup is the RepGroup of the jobs the restore tests
	// store.
	storeRestoreRepGroup = "store-restore"

	// storeRestoreJobs is how many jobs seedRestoreJobs adds, and
	// storeRestoreArchived how many of them it archives.
	storeRestoreJobs     = 4
	storeRestoreArchived = 2

	// storeRestoreMarker is a file planted in a corrupt store, so a test can
	// tell none of its files remains.
	storeRestoreMarker = "fffffffe" + checkpointFileExt

	// storeRestoreGarbageSize is the size of the random bytes a test puts at
	// dbFile, and storeRestoreGarbageSeed seeds them.
	storeRestoreGarbageSize = 4096
	storeRestoreGarbageSeed = 14

	// storeRestoreProdKey and storeRestoreDevKey are the keys a production
	// and a development manager keep storeWipeS3Backup's backup under.
	storeRestoreProdKey = storeWipeS3ProdKey
	storeRestoreDevKey  = storeWipeS3Key
)

// errRestoreTestCrash is what a restore test's hook ends a restore with, as a
// crash at that point would.
var errRestoreTestCrash = errors.New("restore test crash")

// restoreCrashPoints are the points of a restore (spec E2 test 9) a test
// crashes it at, the call of the restore hook there that crashes, and whether
// the crash leaves the original db file set aside as ".corrupt".
var restoreCrashPoints = []struct { //nolint:gochecknoglobals // a test table
	name     string
	point    restorePoint
	nth      int
	setAside bool
}{
	{"mid-copy", restoreAtCopied, 2, false},
	{"after recovering .restoring", restoreAtRecovered, 1, false},
	{"after the rename to .corrupt", restoreAtSetAside, 1, true},
	{"after the rename to the db file", restoreAtReplaced, 1, true},
}

const (
	// pathOpOpen is the Op of the *fs.PathError of an open, as os.Open
	// makes.
	pathOpOpen = "open"

	// pathOpRename is the Op of the *os.LinkError of a rename, as os.Rename
	// makes.
	pathOpRename = "rename"
)

// errRenameRetried is the error of a rename, in TestStoreRenameChecked, that a
// network filesystem retried.
var errRenameRetried = errors.New("rename retried over the network")

// TestStorePutBack proves putBack treats only a db file that does not exist as
// absent, returning any other error from looking for it.
func TestStorePutBack(t *testing.T) {
	Convey("Given a db file path whose name is too long to look up, and nothing set aside", t, func() {
		dir := t.TempDir()
		dbFile := filepath.Join(dir, strings.Repeat("d", storePutBackLongName))
		setAside := filepath.Join(dir, "queue.db"+storeCorruptSuffix)

		Convey("putBack returns the error from looking for the db file", func() {
			_, err := putBack(setAside, dbFile, dbFile, true)
			So(err, ShouldWrap, syscall.ENAMETOOLONG)
		})
	})

	Convey("Given a db file that does not exist, and nothing set aside", t, func() {
		dir := t.TempDir()

		Convey("putBack puts nothing back and returns no error", func() {
			dbFile := filepath.Join(dir, "queue.db")
			moved, err := putBack(dbFile+storeCorruptSuffix, dbFile, dbFile, true)
			So(err, ShouldBeNil)
			So(moved, ShouldBeFalse)
		})
	})
}

func TestStoreRenameChecked(t *testing.T) {
	Convey("Given a file and a rename that fails with an error", t, func() {
		dir := t.TempDir()
		src := filepath.Join(dir, "segment.tmp")
		dst := filepath.Join(dir, "segment")

		So(os.WriteFile(src, []byte("sealed"), dbFilePermission), ShouldBeNil)

		Convey("one that renamed the file before it failed is taken to have succeeded", func() {
			renamedThenFailed := func(from, to string) error {
				return errors.Join(os.Rename(from, to), errRenameRetried)
			}

			So(renameChecked(renamedThenFailed, src, dst), ShouldBeNil)

			content, err := os.ReadFile(dst)
			So(err, ShouldBeNil)
			So(string(content), ShouldEqual, "sealed")
		})

		Convey("one that renamed a directory before it failed is taken to have succeeded", func() {
			srcDir := filepath.Join(dir, "converting")
			dstDir := filepath.Join(dir, "db")

			So(os.Mkdir(srcDir, logStoreDirPerm), ShouldBeNil)

			So(renameChecked(func(from, to string) error {
				return errors.Join(os.Rename(from, to), errRenameRetried)
			}, srcDir, dstDir), ShouldBeNil)

			_, err := os.Lstat(dstDir)
			So(err, ShouldBeNil)
		})

		Convey("one that did not rename the file returns its error, leaving the file in place", func() {
			So(renameChecked(func(string, string) error { return errRenameRetried }, src, dst), ShouldWrap, errRenameRetried)

			_, err := os.Lstat(src)
			So(err, ShouldBeNil)

			_, err = os.Lstat(dst)
			So(err, ShouldWrap, fs.ErrNotExist)
		})

		Convey("one that did not rename the file returns its error even when the destination is there", func() {
			So(os.WriteFile(dst, []byte("older"), dbFilePermission), ShouldBeNil)

			So(renameChecked(func(string, string) error { return errRenameRetried }, src, dst), ShouldWrap, errRenameRetried)
		})

		Convey("one whose source cannot be looked up returns its error, even when the destination is there",
			func() {
				So(os.WriteFile(dst, []byte("older"), dbFilePermission), ShouldBeNil)

				underAFile := filepath.Join(src, "segment.tmp")
				_, err := os.Lstat(underAFile)
				So(err, ShouldWrap, syscall.ENOTDIR)

				So(renameChecked(func(string, string) error { return errRenameRetried }, underAFile, dst),
					ShouldWrap, errRenameRetried)
			})

		Convey("one whose source has gone without reaching the destination returns its error", func() {
			So(renameChecked(func(from, _ string) error {
				return errors.Join(os.Remove(from), errRenameRetried)
			}, src, dst), ShouldWrap, errRenameRetried)
		})

		Convey("storeRename renames the file, and returns the error of renaming a file that is not there", func() {
			So(storeRename(src, dst), ShouldBeNil)

			content, err := os.ReadFile(dst)
			So(err, ShouldBeNil)
			So(string(content), ShouldEqual, "sealed")

			So(storeRename(src, filepath.Join(dir, "other")), ShouldWrap, fs.ErrNotExist)
		})
	})
}

// TestLogStateCommitNamesAppendError proves that a reservation's commit whose
// record failed to append, as with errDBClosed, returns that error with its
// paths named under the db file as configured, as its write error is.
func TestLogStateCommitNamesAppendError(t *testing.T) {
	Convey("Given a store at the target of a symbolic link at the db file, and a commit whose record failed "+
		"to append with an error naming wal file 1 in the target", t, func() {
		dir := filepath.Join(t.TempDir(), "target.db")
		name := filepath.Join(t.TempDir(), "queue.db")
		s := &logStore{dir: dir, name: name}

		appended := make(chan struct{})
		close(appended)

		commit := &logStateCommit{appended: appended, s: s,
			err: &fs.PathError{Op: pathOpOpen, Path: wal.SegmentPath(dir, 1), Err: syscall.EIO}}

		Convey("its wait fails naming the file under the db file", func() {
			done, err := commit.WaitWithin(0)
			So(done, ShouldBeTrue)
			So(err, ShouldWrap, syscall.EIO)
			So(err.Error(), ShouldEqual, "open "+wal.SegmentPath(name, 1)+": input/output error")
		})
	})
}

// TestNamedUnder proves that every refusal in an error's tree of an entry in
// a linked db file's target is named under the db file as configured, and a
// refusal of a path outside it keeps its own.
func TestNamedUnder(t *testing.T) {
	Convey("Given two refusals in the target of a link at the db file and one beside it, joined and wrapped",
		t, func() {
			dir := filepath.Join(t.TempDir(), "target.db")
			name := filepath.Join(t.TempDir(), "queue.db")
			beside := dir + storeCorruptSuffix

			err := fmt.Errorf("tick: %w", errors.Join(
				&nameTakenError{taken: errStoreNameTaken, path: filepath.Join(dir, backupUploadName),
					advice: moveThemAside},
				&nameTakenError{taken: errBackupStageTaken, path: filepath.Join(dir, backupStageName)},
				&nameTakenError{taken: errLeftoverNotWrs, path: beside, advice: moveThemAside}))

			Convey("namedUnder names both in the target under the db file, and leaves the one beside it", func() {
				So(namedUnder(err, dir, name).Error(), ShouldEqual, "tick: "+
					errStoreNameTaken.Error()+": "+filepath.Join(name, backupUploadName)+"; move them aside\n"+
					errBackupStageTaken.Error()+": "+filepath.Join(name, backupStageName)+"\n"+
					errLeftoverNotWrs.Error()+": "+beside+"; move them aside")
			})
		})

	Convey("Given file errors naming paths in the target of a link at the db file and beside it", t, func() {
		dir := filepath.Join(t.TempDir(), "target.db")
		name := filepath.Join(t.TempDir(), "queue.db")
		wal1 := filepath.Join(dir, "00000001.wal")
		beside := dir + storeRestoringSuffix

		pathErr := &fs.PathError{Op: pathOpOpen, Path: wal1, Err: syscall.EACCES}
		linkErr := &os.LinkError{Op: pathOpRename, Old: filepath.Join(dir, "x.tmp"), New: filepath.Join(dir, "x"),
			Err: syscall.EXDEV}
		outside := &fs.PathError{Op: "lstat", Path: beside, Err: syscall.ENOENT}

		Convey("namedUnder names a *fs.PathError's path under the db file, keeping errors.Is and As", func() {
			err := namedUnder(fmt.Errorf("read: %w", pathErr), dir, name)
			So(err.Error(), ShouldEqual, "read: open "+filepath.Join(name, "00000001.wal")+": permission denied")
			So(errors.Is(err, fs.ErrPermission), ShouldBeTrue)

			got, ok := errors.AsType[*fs.PathError](err)
			So(ok, ShouldBeTrue)
			So(got, ShouldEqual, pathErr)
		})

		Convey("namedUnder names both paths of an *os.LinkError under the db file", func() {
			So(namedUnder(linkErr, dir, name).Error(), ShouldEqual, "rename "+filepath.Join(name, "x.tmp")+" "+
				filepath.Join(name, "x")+": invalid cross-device link")
		})

		Convey("namedUnder names the target itself in an *os.LinkError, leaving a path beside it that starts "+
			"with the target's as it is", func() {
			pre := dir + storeBoltPreInfix + "x"
			So(namedUnder(&os.LinkError{Op: pathOpRename, Old: pre, New: dir, Err: syscall.EIO}, dir, name).Error(),
				ShouldEqual, "rename "+pre+" "+name+": input/output error")
		})

		Convey("namedUnder names the target itself in a join, leaving paths beside it and in a sibling whose "+
			"name starts with the target's as they are", func() {
			restoring := filepath.Join(dir+storeRestoringSuffix, "x")
			sibling := filepath.Join(dir+"2", "f")

			So(namedUnder(errors.Join(&fs.PathError{Op: pathOpOpen, Path: dir, Err: syscall.EIO},
				&fs.PathError{Op: pathOpOpen, Path: restoring, Err: syscall.EIO},
				&fs.PathError{Op: pathOpOpen, Path: sibling, Err: syscall.EIO}), dir, name).Error(), ShouldEqual,
				"open "+name+": input/output error\nopen "+restoring+": input/output error\nopen "+sibling+
					": input/output error")
		})

		Convey("namedUnder names each error of a join, leaving a path beside the target as it is", func() {
			So(namedUnder(errors.Join(pathErr, linkErr, outside), dir, name).Error(), ShouldEqual,
				"open "+filepath.Join(name, "00000001.wal")+": permission denied\n"+
					"rename "+filepath.Join(name, "x.tmp")+" "+filepath.Join(name, "x")+": invalid cross-device link\n"+
					"lstat "+beside+": no such file or directory")
		})

		Convey("namedUnder of an error already named, or naming nothing in the target, or of an unlinked db "+
			"file, returns it as it is", func() {
			once := namedUnder(pathErr, dir, name)
			So(namedUnder(once, dir, name), ShouldEqual, once)
			So(namedUnder(fmt.Errorf("again: %w", once), dir, name).Error(), ShouldEqual,
				"again: "+once.Error())
			So(namedUnder(outside, dir, name), ShouldEqual, outside)
			So(namedUnder(pathErr, dir, dir), ShouldEqual, pathErr)
		})
	})
}

func TestPathUnder(t *testing.T) {
	Convey("pathUnder appends rel to name, keeping a \"..\" in name, and gives name for \".\" and rel under "+
		"no name", t, func() {
		So(pathUnder("/a/b/../c", "x"), ShouldEqual, "/a/b/../c/x")
		So(pathUnder("/a/c/", "x"), ShouldEqual, "/a/c/x")
		So(pathUnder("/a/c", "."), ShouldEqual, "/a/c")
		So(pathUnder("", "x"), ShouldEqual, "x")
	})
}

// damageHistTrailer flips a byte of the magic of the trailer of the sealed
// history segment at path, returning a func that flips it back.
func damageHistTrailer(path string) func() {
	flip := func() {
		f, err := os.OpenFile(path, os.O_RDWR, 0)
		So(err, ShouldBeNil)

		info, err := f.Stat()
		So(err, ShouldBeNil)

		b := make([]byte, 1)
		_, err = f.ReadAt(b, info.Size()-1)
		So(err, ShouldBeNil)

		b[0] ^= 0xff
		_, err = f.WriteAt(b, info.Size()-1)
		So(err, ShouldBeNil)
		So(f.Close(), ShouldBeNil)
	}

	flip()

	return flip
}

// soTruncatedBackupRefused asserts that, with no db file at dbFile, the bbolt
// file there, moved to its backup at dbFile + ".bk" and cut to cut bytes, is
// refused by every start, naming the backup, which is left as it was, and
// that nothing is restored.
func soTruncatedBackupRefused(ctx context.Context, dbFile string, cut int64) {
	backup := dbFile + ".bk"
	So(os.Rename(dbFile, backup), ShouldBeNil)
	So(os.Truncate(backup, cut), ShouldBeNil)

	short := sha256Of(backup)
	refusal := fmt.Sprintf("%s: %s: %s: it is %d bytes, its meta says %d", errConvertSourceRead, backup,
		errBoltTruncated, cut, cut+convertFaultCutPages*int64(os.Getpagesize()))

	for range 2 {
		s, _, err := openStore(ctx, convertStoreConfig(dbFile))
		So(s, ShouldBeNil)
		So(err, ShouldWrap, errBoltTruncated)
		So(errors.Is(err, ErrDBUnreadable), ShouldBeFalse)
		So(err.Error(), ShouldEqual, refusal)
		So(sha256Of(backup), ShouldEqual, short)
		So(besideDBFile(dbFile), ShouldResemble, []string{convertDBName + ".bk", convertLockName})
	}
}

// dirNames returns the names of dir's entries, in order.
func dirNames(t *testing.T, dir string) []string {
	t.Helper()

	entries, err := os.ReadDir(dir)
	So(err, ShouldBeNil)

	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}

	return names
}

// soEmptyRegularFile asserts that path is an empty regular file.
func soEmptyRegularFile(path string) {
	info, err := os.Lstat(path)
	So(err, ShouldBeNil)
	So(info.Mode().IsRegular(), ShouldBeTrue)
	So(info.Size(), ShouldEqual, 0)
}

// soOpenFailsCreatingNothing asserts that a manager start's open of the store
// cfg names, whose dbFile, or its link's target, absent, is in a directory that
// does not exist, fails with ENOENT naming named, as bbolt's open failed,
// leaving nothing at absent and no new entry in dir, cfg.dbFile's directory,
// but the lock beside cfg.dbFile.
func soOpenFailsCreatingNothing(ctx context.Context, t *testing.T, cfg storeConfig, dir, absent, named string) {
	t.Helper()

	before := dirNames(t, dir)

	s, _, err := openStore(ctx, cfg)
	if s != nil {
		So(s.close(ctx), ShouldBeNil)
	}

	So(err, ShouldWrap, fs.ErrNotExist)
	So(err.Error(), ShouldContainSubstring, named)
	So(absent, shouldNotExist)
	So(slices.DeleteFunc(dirNames(t, dir), func(name string) bool {
		return name == filepath.Base(cfg.dbFile)+storeLockSuffix
	}), ShouldResemble, before)
}

func TestStoreWriteFileDurably(t *testing.T) {
	Convey("Given a directory at the name writeFileDurably is asked to write", t, func() {
		dir := t.TempDir()
		path := filepath.Join(dir, storeVersionFile)
		plantFile(filepath.Join(path, "mine"))

		Convey("the write fails, as its rename over the directory does, leaving no .tmp behind and the "+
			"directory as it was", func() {
			So(writeFileDurably(path, []byte("content\n")), ShouldNotBeNil)

			So(path+storeTmpExt, shouldNotExist)
			So(filepath.Join(path, "mine"), shouldExist)
		})
	})
}

// TestStoreRuntimeErrorsNameConfigured proves that a read error of a running
// store names the file under the db file as configured, not the target of a
// symbolic link at it, and that an unlinked db file's errors are unchanged.
func TestStoreRuntimeErrorsNameConfigured(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	for _, linked := range []bool{true, false} {
		desc := "an unlinked db file"
		if linked {
			desc = "a db file that is a symbolic link to a directory elsewhere"
		}

		Convey("Given a store at "+desc, t, func() {
			cfg, _ := logStoreOpenConfig(t)
			target := cfg.dbFile

			if linked {
				target = filepath.Join(t.TempDir(), "target.db")
				So(os.Symlink(target, cfg.dbFile), ShouldBeNil)
			}

			unreadable := func(patterns ...string) { chmodUnreadable(target, patterns...) }

			conveyUnlessRoot("holding a job of a dep group and a dependent of it, reopened with its wal files "+
				"unreadable, an add to the dep group, reading the dependent, fails naming wal file 1 under "+
				"the db file", func() {
				s, err := openLogStoreLocked(ctx, cfg)
				So(err, ShouldBeNil)

				member := testDBJob("echo member", storeOpenRepGroup)
				member.DepGroups = []string{"rtdg"}
				dependent := testDBJob("echo dependent", storeOpenRepGroup)
				dependent.Dependencies = Dependencies{NewDepGroupDependency("rtdg")}

				_, err = s.storeNewJobsGuarded(ctx, []*Job{member, dependent}, false, nil)
				So(err, ShouldBeNil)
				So(s.close(ctx), ShouldBeNil)

				reopened, err := openLogStoreLocked(ctx, cfg)
				So(err, ShouldBeNil)
				Reset(func() { So(reopened.close(ctx), ShouldBeNil) })

				unreadable("*"+wal.SegmentExt, "*"+checkpointFileExt)

				another := testDBJob("echo another member", storeOpenRepGroup)
				another.DepGroups = []string{"rtdg"}

				_, err = reopened.storeNewJobsGuarded(ctx, []*Job{another}, false, nil)
				So(err, ShouldWrap, fs.ErrPermission)
				So(err.Error(), ShouldEqual, "open "+wal.SegmentPath(cfg.dbFile, 1)+": permission denied")
			})

			conveyUnlessRoot("holding a job's std, reopened with its wal files unreadable, a read of the std "+
				"logs the error naming wal file 1 under the db file", func() {
				logPath, logCtx := managerLogContext(t, ctx)

				s, err := openLogStoreLocked(ctx, cfg)
				So(err, ShouldBeNil)

				job := testDBJob("echo std", storeOpenRepGroup)
				_, err = s.storeNewJobsGuarded(ctx, []*Job{job}, false, nil)
				So(err, ShouldBeNil)
				So(s.updateJobAfterExitDurable(job, []byte("out"), []byte("err"), true), ShouldBeNil)
				So(s.close(ctx), ShouldBeNil)

				reopened, err := openLogStoreLocked(ctx, cfg)
				So(err, ShouldBeNil)
				Reset(func() { So(reopened.close(ctx), ShouldBeNil) })

				unreadable("*"+wal.SegmentExt, "*"+checkpointFileExt)

				stdo, stde := reopened.retrieveJobStd(logCtx, job.Key())
				So(stdo, ShouldBeNil)
				So(stde, ShouldBeNil)

				lines := logLinesContaining(readLogFile(t, logPath), "Database retrieve failed")
				So(lines, ShouldHaveLength, 1)
				// the stdout and stderr reads each fail
				denied := "open " + wal.SegmentPath(cfg.dbFile, 1) + ": permission denied"
				So(lines[0], ShouldContainSubstring, ` err="`+denied+`\n`+denied+`" `)
			})

			conveyUnlessRoot("closed with wal file 1 unreadable, an open and a compaction fail naming it under "+
				"the db file", func() {
				s, err := openLogStoreLocked(ctx, cfg)
				So(err, ShouldBeNil)

				_, err = s.storeNewJobsGuarded(ctx, []*Job{testDBJob("echo closed", storeOpenRepGroup)}, false, nil)
				So(err, ShouldBeNil)
				So(s.close(ctx), ShouldBeNil)

				unreadable("00000001" + wal.SegmentExt)

				denied := "open " + wal.SegmentPath(cfg.dbFile, 1) + ": permission denied"

				_, _, err = openStore(ctx, cfg)
				So(err, ShouldWrap, ErrDBUnreadable)
				So(err.Error(), ShouldEqual, ErrDBUnreadable.Error()+" "+cfg.dbFile+" ("+denied+"); it has been "+
					"left untouched, so resolve the reported problem and start wr again")

				_, err = CompactDBFileStats(cfg.dbFile, "")
				So(err, ShouldWrap, fs.ErrPermission)
				So(err.Error(), ShouldEqual, denied)
			})

			conveyUnlessRoot("closed with its directory unreadable, a compaction fails naming the db file", func() {
				s, err := openLogStoreLocked(ctx, cfg)
				So(err, ShouldBeNil)
				So(s.close(ctx), ShouldBeNil)

				So(os.Chmod(target, 0), ShouldBeNil)
				Reset(func() { So(os.Chmod(target, logStoreDirPerm), ShouldBeNil) })

				_, err = CompactDBFileStats(cfg.dbFile, "")
				So(err, ShouldWrap, fs.ErrPermission)
				So(err.Error(), ShouldEqual, "open "+cfg.dbFile+": permission denied")
			})

			Convey("holding a job, a reservation whose wal sync fails gives a commit whose wait fails naming "+
				"the wal file under the db file", func() {
				armed := walSyncFailer()

				s, err := openLogStoreLocked(ctx, cfg)
				So(err, ShouldBeNil)
				Reset(func() { So(s.close(ctx), ShouldBeNil) })

				job := testDBJob("echo reserve", storeOpenRepGroup)
				_, err = s.storeNewJobsGuarded(ctx, []*Job{job}, false, nil)
				So(err, ShouldBeNil)

				armed.Store(true)

				job.State = JobStateReserved
				commit, err := s.reserveRunState(job)
				So(err, ShouldBeNil)

				done, err := commit.WaitWithin(foldTestWait)
				So(done, ShouldBeTrue)
				So(err, ShouldWrap, syscall.EIO)
				So(err.Error(), ShouldEqual, "wal: sync segment 00000001: sync "+wal.SegmentPath(cfg.dbFile, 1)+
					": input/output error")
			})

			Convey("closed with "+recoveryCutsFile+" holding garbage, an open and a compaction fail naming it "+
				"under the db file", func() {
				s, err := openLogStoreLocked(ctx, cfg)
				So(err, ShouldBeNil)
				So(s.close(ctx), ShouldBeNil)

				plantFileHolding(filepath.Join(target, recoveryCutsFile), "garbage\n")

				cuts := filepath.Join(cfg.dbFile, recoveryCutsFile)
				want := cuts + ` holds "garbage\n", not a wal file number and offset: expected integer; the ` +
					"backup may no longer match this store, so move the backup aside (if it has one), then delete " +
					cuts + " to let it open"

				_, _, err = openStore(ctx, cfg)
				So(err, ShouldNotBeNil)
				So(err.Error(), ShouldEqual, want)

				_, err = CompactDBFileStats(cfg.dbFile, "")
				So(err, ShouldNotBeNil)
				So(err.Error(), ShouldEqual, want)
			})

			Convey("closed with a backup and "+mergedSegmentsFile+" holding garbage, a backup tick and a "+
				"compaction fail naming it under the db file, leaving the backup's segments", func() {
				pauseLogFolder()
				withManualBackupTicks()

				cfg.deployment = internal.Production
				closedBackedStoreOfSegments(ctx, cfg, 2)
				before := segmentContents(cfg.dbBkFile)

				plantFileHolding(filepath.Join(target, mergedSegmentsFile), "garbage\n")

				merged := filepath.Join(cfg.dbFile, mergedSegmentsFile)
				want := merged + ` holds "garbage\n", not a history segment number: expected integer; delete it ` +
					"to let backups and compaction go on, after which the backup keeps the segments a compaction " +
					"merged"

				s, err := openLogStoreLocked(ctx, cfg)
				So(err, ShouldBeNil)

				err = s.backupTick()
				So(err, ShouldNotBeNil)
				So(err.Error(), ShouldEqual, want)
				So(segmentContents(cfg.dbBkFile), ShouldResemble, before)

				So(s.close(ctx), ShouldBeNil)

				_, err = CompactDBFileStats(cfg.dbFile, cfg.dbBkFile)
				So(err, ShouldNotBeNil)
				So(err.Error(), ShouldEqual, want)
				So(segmentContents(cfg.dbBkFile), ShouldResemble, before)
			})

			conveyUnlessRoot("compacted with a backup, then reopened with "+mergedSegmentsFile+" unreadable, a "+
				"backup tick fails naming it under the db file and deletes no backup segment", func() {
				pauseLogFolder()
				withManualBackupTicks()

				cfg.deployment = internal.Production
				closedBackedStoreOfSegments(ctx, cfg, 2)
				before := segmentContents(cfg.dbBkFile)

				_, err := CompactDBFileStats(cfg.dbFile, cfg.dbBkFile)
				So(err, ShouldBeNil)

				unreadable(mergedSegmentsFile)

				s := openIncBackupStore(ctx, cfg)
				err = s.backupTick()
				So(err, ShouldWrap, fs.ErrPermission)
				So(err.Error(), ShouldEqual, "open "+filepath.Join(cfg.dbFile, mergedSegmentsFile)+
					": permission denied")
				So(segmentContents(cfg.dbBkFile), ShouldResemble, before)
			})

			conveyUnlessRoot("closed with its "+storeVersionFile+" unreadable, a read of the stopped store and a "+
				"start fail naming it under the db file", func() {
				s, err := openLogStoreLocked(ctx, cfg)
				So(err, ShouldBeNil)
				So(s.close(ctx), ShouldBeNil)

				unreadable(storeVersionFile)

				err = ReadStore(cfg.dbFile, func(bool, *Job) error { return nil })
				So(err, ShouldWrap, fs.ErrPermission)
				So(err.Error(), ShouldEqual, "open "+filepath.Join(cfg.dbFile, storeVersionFile)+": permission denied")

				_, _, err = openStore(ctx, cfg)
				So(err, ShouldWrap, ErrDBUnreadable)
				So(err.Error(), ShouldEqual, ErrDBUnreadable.Error()+" "+cfg.dbFile+
					" (open "+filepath.Join(cfg.dbFile, storeVersionFile)+
					": permission denied); it has been left untouched, so resolve the reported problem and start wr again")
			})

			conveyUnlessRoot("closed with its directory unreadable, a start fails naming the db file", func() {
				s, err := openLogStoreLocked(ctx, cfg)
				So(err, ShouldBeNil)
				So(s.close(ctx), ShouldBeNil)

				So(os.Chmod(target, 0), ShouldBeNil)
				Reset(func() { So(os.Chmod(target, logStoreDirPerm), ShouldBeNil) })

				_, _, err = openStore(ctx, cfg)
				So(err, ShouldWrap, ErrDBUnreadable)
				So(err.Error(), ShouldEqual, ErrDBUnreadable.Error()+" "+cfg.dbFile+
					" (open "+cfg.dbFile+": permission denied); it has "+
					"been left untouched, so resolve the reported problem and start wr again")
			})

			conveyUnlessRoot("with an unreadable bbolt file at the target, a start fails naming the db file",
				func() {
					So(os.RemoveAll(target), ShouldBeNil)
					writeProgressFixture(target)
					So(os.Chmod(target, 0), ShouldBeNil)
					Reset(func() { So(os.Chmod(target, dbFilePermission), ShouldBeNil) })

					_, _, err := openStore(ctx, cfg)
					So(err, ShouldWrap, ErrDBUnreadable)
					So(err.Error(), ShouldEqual, ErrDBUnreadable.Error()+" "+cfg.dbFile+
						" (open "+cfg.dbFile+": permission denied); it "+
						"has been left untouched, so resolve the reported problem and start wr again")
				})

			Convey("with a bbolt file at the target whose meta pages are both damaged, and no backup, a start "+
				"fails naming the db file", func() {
				So(os.RemoveAll(target), ShouldBeNil)
				writeProgressFixture(target)
				damageBoltMetaPages(target)

				_, _, err := openStore(ctx, cfg)
				So(err, ShouldWrap, errStoreCorrupt)
				So(err.Error(), ShouldEqual, errStoreCorrupt.Error()+": bbolt database "+cfg.dbFile+
					": "+errConvertSourceRead.Error()+
					": "+cfg.dbFile+": checksum error")
			})

			Convey("with a regular file at the target and a .corrupt beside the target, a start and a "+
				"compaction refuse them, the start advising to start wr again", func() {
				So(os.RemoveAll(target), ShouldBeNil)
				corrupt := target + storeCorruptSuffix
				plantFileHolding(target, "not a store")
				plantFileHolding(corrupt, "set aside")

				refusal := errCorruptBesideDBFile.Error() + ": " + cfg.dbFile + " and " + corrupt + "; both have " +
					"been left untouched, so keep the one holding the data, remove the other"

				_, _, err := openStore(ctx, cfg)
				So(err, ShouldWrap, errCorruptBesideDBFile)
				So(err.Error(), ShouldEqual, refusal+", and start wr again")

				_, err = CompactDBFileStats(cfg.dbFile, "")
				So(err, ShouldWrap, errCorruptBesideDBFile)
				So(err.Error(), ShouldEqual, refusal)
			})

			conveyUnlessRoot("closed with its directory read-only, then unreadable, a development start's wipe "+
				"fails naming the db file", func() {
				s, err := openLogStoreLocked(ctx, cfg)
				So(err, ShouldBeNil)
				So(s.close(ctx), ShouldBeNil)

				cfg.wipeDevDB = true

				So(os.Chmod(target, 0o555), ShouldBeNil)
				Reset(func() { So(os.Chmod(target, logStoreDirPerm), ShouldBeNil) })

				_, _, err = openStore(ctx, cfg)
				So(err, ShouldWrap, fs.ErrPermission)
				So(err.Error(), ShouldEqual, "wipe development db "+cfg.dbFile+": unlinkat "+wal.SegmentPath(cfg.dbFile, 1)+
					": permission denied")

				So(os.Chmod(target, 0), ShouldBeNil)

				_, _, err = openStore(ctx, cfg)
				So(err, ShouldWrap, fs.ErrPermission)
				So(err.Error(), ShouldEqual, "wipe development db "+cfg.dbFile+": open "+cfg.dbFile+": permission denied")
			})

			Convey("holding a sealed history segment whose reads fail, a query of its rep group fails naming "+
				"the segment under the db file", func() {
				pauseLogFolder()

				s, err := openLogStoreLocked(ctx, cfg)
				So(err, ShouldBeNil)
				Reset(func() { So(s.close(ctx), ShouldBeNil) })

				job := testDBJob("echo history", storeOpenRepGroup)
				_, err = s.storeNewJobsGuarded(ctx, []*Job{job}, false, nil)
				So(err, ShouldBeNil)

				job.State, job.Exited, job.EndTime = JobStateComplete, true, time.Now().Truncate(time.Second)
				_, err = s.archiveCompletion(job.Key(), job)
				So(err, ShouldBeNil)
				So(s.foldNow(), ShouldBeNil)
				So(s.sealNow(), ShouldBeNil)

				restore := wal.SetTestReadHook(func(name string) error {
					if strings.HasSuffix(name, histFileExt) {
						return syscall.EIO
					}

					return nil
				})
				Reset(restore)

				_, err = s.retrieveCompleteJobsByRepGroup(storeOpenRepGroup)
				So(err, ShouldWrap, syscall.EIO)
				So(err.Error(), ShouldEqual, "history segment 00000001: read "+
					histSegmentPath(cfg.dbFile, 1)+": input/output error")
			})
		})
	}
}

// TestStoreLockErrorAdvice covers ErrDBUnreadable from a compaction, an export
// or a read of a stopped store that cannot take the store's lock, or, for a
// compaction, cannot read its bbolt db file: none starts a manager, so none
// may advise starting wr again, which only a manager start adds.
func TestStoreLockErrorAdvice(t *testing.T) {
	if runnermode || servermode {
		return
	}

	dbUnreadableSkipIfRoot(t)

	ctx := context.Background()

	const startAdvice = ", so resolve the reported problem and start wr again"

	compact := func(dbFile string) error {
		_, err := CompactDBFileStats(dbFile, "")

		return err
	}

	Convey("Given a stopped store whose lock file cannot be created beside it", t, func() {
		parent := t.TempDir()
		dir := filepath.Join(parent, "store")
		So(openLogStoreIn(ctx, dir).close(ctx), ShouldBeNil)

		err := os.Remove(dir + storeLockSuffix)
		if !errors.Is(err, os.ErrNotExist) {
			So(err, ShouldBeNil)
		}

		Reset(func() { So(os.Chmod(parent, 0o700), ShouldBeNil) })

		So(os.Chmod(parent, 0o555), ShouldBeNil)

		unreadable := ErrDBUnreadable.Error() + " " + dir + " (open " + dir + storeLockSuffix +
			": permission denied); it has been left untouched"

		for _, use := range []struct {
			name string
			fn   func() error
		}{
			{"a compaction", func() error { return compact(dir) }},
			{"an export", func() error { return ExportStore(dir, io.Discard) }},
			{"a read", func() error { return ReadStore(dir, func(bool, *Job) error { return nil }) }},
		} {
			Convey(use.name+" fails with ErrDBUnreadable naming the lock file, with no advice about starting wr",
				func() {
					err := use.fn()
					So(err, ShouldWrap, ErrDBUnreadable)
					So(err, ShouldWrap, os.ErrPermission)
					So(err.Error(), ShouldEqual, unreadable)
				})
		}

		Convey("a manager start fails saying so, and to resolve it and start wr again", func() {
			result := openStoreBounded(ctx, storeConfig{dbFile: dir, deployment: internal.Development})
			closeOpenResult(ctx, result)

			So(result.err, ShouldWrap, ErrDBUnreadable)
			So(result.err.Error(), ShouldEqual, unreadable+startAdvice)
		})
	})

	Convey("Given a bbolt db file that cannot be read", t, func() {
		dbFile := filepath.Join(t.TempDir(), "db")
		So(os.WriteFile(dbFile, make([]byte, 8192), dbFilePermission), ShouldBeNil)

		Reset(func() { So(os.Chmod(dbFile, dbFilePermission), ShouldBeNil) })

		So(os.Chmod(dbFile, 0), ShouldBeNil)

		unreadable := ErrDBUnreadable.Error() + " " + dbFile + " (open " + dbFile +
			": permission denied); it has been left untouched"

		Convey("a compaction fails with ErrDBUnreadable, with no advice about starting wr, and never as "+
			"a corrupt database", func() {
			err := compact(dbFile)
			So(err, ShouldWrap, ErrDBUnreadable)
			So(errors.Is(err, errStoreCorrupt), ShouldBeFalse)
			So(err.Error(), ShouldEqual, unreadable)
		})

		Convey("a manager start fails saying so, and to resolve it and start wr again", func() {
			result := openStoreBounded(ctx, storeConfig{dbFile: dbFile, deployment: internal.Development})
			closeOpenResult(ctx, result)

			So(result.err, ShouldWrap, ErrDBUnreadable)
			So(errors.Is(result.err, errStoreCorrupt), ShouldBeFalse)
			So(result.err.Error(), ShouldEqual, unreadable+startAdvice)
		})
	})
}

// logOpenResult is what a bounded openLogStoreLocked call came back with.
type logOpenResult struct {
	s   *logStore
	err error
}

// openLogStoreBounded calls openLogStoreLocked on a goroutine and returns its
// result or, if it has not returned within managerDBOpenTimeout +
// dgbDeadlineSlack, an empty result having reported the hang as a named
// failure. Any store it opens is closed when the Convey block ends.
func openLogStoreBounded(ctx context.Context, cfg storeConfig) logOpenResult {
	results := make(chan logOpenResult, 1)

	go func() {
		s, err := openLogStoreLocked(ctx, cfg)
		results <- logOpenResult{s: s, err: err}
	}()

	select {
	case result := <-results:
		if result.s != nil {
			Reset(func() { So(result.s.close(ctx), ShouldBeNil) })
		}

		return result
	case <-time.After(managerDBOpenTimeout + dgbDeadlineSlack):
		go func() {
			if result := <-results; result.s != nil {
				_ = result.s.close(ctx)
			}
		}()

		So("openLogStoreLocked did not return within the database open timeout", ShouldBeBlank)

		return logOpenResult{}
	}
}

func TestStoreOpenLock(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a log store held open, with its backup and restore leftovers beside it", t, func() {
		original := managerDBOpenTimeout

		Reset(func() { managerDBOpenTimeout = original })

		managerDBOpenTimeout = storeOpenLockedTimeout

		cfg, dir := logStoreOpenConfig(t)
		closedLogStoreWithBackup(ctx, cfg)

		// the holder's folder would fold what its open recovered into its
		// history segments while a second open is tried, so changing a file
		// that the second open did not touch.
		pauseLogFolder()

		holder, err := openLogStoreLocked(ctx, cfg)
		So(err, ShouldBeNil)

		Reset(func() { So(holder.close(ctx), ShouldBeNil) })

		plantRestoreLeftovers(cfg.dbFile)

		Convey("its lock is the file beside the store directory", func() {
			info, errs := os.Stat(cfg.dbFile + ".lock")
			So(errs, ShouldBeNil)
			So(info.Mode().IsRegular(), ShouldBeTrue)

			_, errs = os.Stat(filepath.Join(cfg.dbFile, ".lock"))
			So(errors.Is(errs, os.ErrNotExist), ShouldBeTrue)
		})

		Convey("a second open fails with ErrDBLocked within 1s, touching no file, and the holder still works", func() {
			before := storeDirIdentity(t, dir)

			started := time.Now()
			result := openLogStoreBounded(ctx, cfg)
			elapsed := time.Since(started)

			So(result.s, ShouldBeNil)
			So(result.err, ShouldWrap, ErrDBLocked)
			So(result.err.Error(), ShouldContainSubstring, cfg.dbFile)
			So(elapsed, ShouldBeLessThan, storeOpenLockedBound)
			So(storeDirIdentity(t, dir), ShouldResemble, before)

			job := testDBJob("echo store open holder", storeOpenRepGroup)

			_, err = holder.storeNewJobsGuarded(ctx, []*Job{job}, false, nil)
			So(err, ShouldBeNil)
			soLogStoreHolds(holder, job)
		})

		Convey("once the holder closes, a second open takes the lock and opens the store", func() {
			So(holder.close(ctx), ShouldBeNil)

			result := openLogStoreBounded(ctx, cfg)
			So(result.err, ShouldBeNil)
			So(result.s, ShouldNotBeNil)
		})
	})

	Convey("Given only the lock held, with no store directory yet", t, func() {
		original := managerDBOpenTimeout

		Reset(func() { managerDBOpenTimeout = original })

		managerDBOpenTimeout = storeOpenLockedTimeout

		cfg, dir := logStoreOpenConfig(t)

		lock, err := lockStore(ctx, cfg.dbFile)
		So(err, ShouldBeNil)

		Reset(func() { So(lock.release(), ShouldBeNil) })

		Convey("an open fails with ErrDBLocked before creating anything", func() {
			before := storeDirIdentity(t, dir)

			result := openLogStoreBounded(ctx, cfg)

			So(result.err, ShouldWrap, ErrDBLocked)
			So(storeDirIdentity(t, dir), ShouldResemble, before)

			_, errs := os.Stat(cfg.dbFile)
			So(errors.Is(errs, os.ErrNotExist), ShouldBeTrue)
		})
	})

	Convey("Given a log store held open through openStore", t, func() {
		withStoreLockOpenTimeout()

		dir, cfg := storeLockSeeded(ctx, t)

		// a log holder's folder would fold what its open recovered into its
		// history segments while the second open is tried, so changing a file
		// that the second open did not touch.
		pauseLogFolder()

		holder := openStoreIn(ctx, dir)

		Reset(func() { So(holder.close(ctx), ShouldBeNil) })

		Convey("a second open that would wipe a development store fails with ErrDBLocked, wiping nothing", func() {
			before := storeDirIdentity(t, dir)

			cfg.wipeDevDB = true
			result := openStoreBounded(ctx, cfg)
			closeOpenResult(ctx, result)

			So(result.err, ShouldWrap, ErrDBLocked)
			So(storeDirIdentity(t, dir), ShouldResemble, before)

			soStoreStillWorks(ctx, holder)
		})
	})
}

// logStoreOpenConfig returns the config of a log store at "queue.db" in a new
// temporary directory, with its backup beside it, and that directory.
func logStoreOpenConfig(t *testing.T) (storeConfig, string) {
	t.Helper()

	dir := t.TempDir()

	return storeConfig{
		dbFile:     filepath.Join(dir, "queue.db"),
		dbBkFile:   filepath.Join(dir, testStoreBackupFile),
		deployment: internal.Development,
	}, dir
}

// closedLogStoreWithBackup creates a closed log store holding one live job,
// with a copy of its directory at the backup path, as a backup directory.
func closedLogStoreWithBackup(ctx context.Context, cfg storeConfig) {
	s, _ := seededLogStore(ctx, cfg)
	So(s.close(ctx), ShouldBeNil)

	So(os.CopyFS(cfg.dbBkFile, os.DirFS(cfg.dbFile)), ShouldBeNil)
}

// seededLogStore opens the log store cfg names through openLogStoreLocked,
// stores one live job in it, and returns it open with that job; the caller
// closes it.
func seededLogStore(ctx context.Context, cfg storeConfig) (*logStore, *Job) {
	s, err := openLogStoreLocked(ctx, cfg)
	So(err, ShouldBeNil)

	job := testDBJob("echo store open", storeOpenRepGroup)

	_, err = s.storeNewJobsGuarded(ctx, []*Job{job}, false, nil)
	So(err, ShouldBeNil)

	return s, job
}

// openLogStoreLocked opens the log store cfg names, under its lock, through
// openStoreUnwrapped.
func openLogStoreLocked(ctx context.Context, cfg storeConfig) (*logStore, error) {
	s, _, err := openStoreUnwrapped(ctx, cfg)
	if err != nil {
		return nil, err
	}

	ls, ok := s.(*logStore)
	if !ok {
		return nil, errors.Join(fmt.Errorf("%w: %T", errStoreNotLog, s), s.close(ctx))
	}

	return ls, nil
}

// soLogStoreHolds asserts that job is stored live in s.
func soLogStoreHolds(s *logStore, job *Job) {
	stored, live, err := s.liveJob(job.Key())
	So(err, ShouldBeNil)
	So(live, ShouldBeTrue)
	So(stored.Cmd, ShouldEqual, job.Cmd)
}

func TestStoreOpenVersion(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a new log store", t, func() {
		cfg, _ := logStoreOpenConfig(t)
		s, job := seededLogStore(ctx, cfg)

		Convey("its VERSION is wr-store 1, and it reopens with its job", func() {
			So(s.close(ctx), ShouldBeNil)

			version, err := os.ReadFile(filepath.Join(cfg.dbFile, "VERSION"))
			So(err, ShouldBeNil)
			So(string(version), ShouldEqual, "wr-store 1\n")

			result := openLogStoreBounded(ctx, cfg)
			So(result.err, ShouldBeNil)
			soLogStoreHolds(result.s, job)
		})

		Convey("with VERSION wr-store 2 and a torn wal tail recovery would truncate", func() {
			So(s.close(ctx), ShouldBeNil)
			So(os.WriteFile(filepath.Join(cfg.dbFile, "VERSION"), []byte("wr-store 2\n"), dbFilePermission),
				ShouldBeNil)

			files, err := walFileNumbers(cfg.dbFile)
			So(err, ShouldBeNil)
			So(files, ShouldNotBeEmpty)

			wal, err := os.OpenFile(wal.SegmentPath(cfg.dbFile, files[len(files)-1]), os.O_WRONLY|os.O_APPEND, 0)
			So(err, ShouldBeNil)

			_, err = wal.Write([]byte{0xff, 0xff, 0xff})
			So(err, ShouldBeNil)
			So(wal.Close(), ShouldBeNil)

			Convey("an open is refused as too new, saying to use a newer wr, changing no file", func() {
				before := storeDirIdentity(t, cfg.dbFile)

				result := openLogStoreBounded(ctx, cfg)

				So(result.s, ShouldBeNil)
				So(result.err, ShouldWrap, errStoreVersionTooNew)
				So(result.err.Error(), ShouldContainSubstring, "use a newer wr")
				So(storeDirIdentity(t, cfg.dbFile), ShouldResemble, before)
			})
		})

		Convey("with VERSION not one wr writes, an open is refused as corrupt", func() {
			So(s.close(ctx), ShouldBeNil)

			for _, content := range []string{
				"wr-store 0\n", "wr-store x\n", "bolt 1\n", "", "1\n", "wr-store 1",
			} {
				So(os.WriteFile(filepath.Join(cfg.dbFile, "VERSION"), []byte(content), dbFilePermission),
					ShouldBeNil)

				result := openLogStoreBounded(ctx, cfg)
				So(result.s, ShouldBeNil)
				So(result.err, ShouldWrap, errStoreCorrupt)
			}
		})

		Convey("with a large garbage VERSION, the refusal quotes only the start of it", func() {
			So(s.close(ctx), ShouldBeNil)

			garbage := strings.Repeat("x", storeOpenGarbageVersionSize)
			So(os.WriteFile(filepath.Join(cfg.dbFile, "VERSION"), []byte(garbage), dbFilePermission),
				ShouldBeNil)

			result := openLogStoreBounded(ctx, cfg)
			So(result.s, ShouldBeNil)
			So(result.err, ShouldWrap, errStoreCorrupt)
			So(result.err.Error(), ShouldContainSubstring, garbage[:storeVersionQuoted])
			So(result.err.Error(), ShouldNotContainSubstring, garbage[:storeVersionQuoted+1])
		})

		Convey("with no VERSION beside its wal files, an open is refused as corrupt", func() {
			So(s.close(ctx), ShouldBeNil)
			So(os.Remove(filepath.Join(cfg.dbFile, "VERSION")), ShouldBeNil)

			result := openLogStoreBounded(ctx, cfg)
			So(result.s, ShouldBeNil)
			So(result.err, ShouldWrap, errStoreCorrupt)
		})
	})

	Convey("Given an empty store directory, an open creates a store in it", t, func() {
		cfg, _ := logStoreOpenConfig(t)
		So(os.Mkdir(cfg.dbFile, logStoreDirPerm), ShouldBeNil)

		result := openLogStoreBounded(ctx, cfg)
		So(result.err, ShouldBeNil)

		version, err := os.ReadFile(filepath.Join(cfg.dbFile, "VERSION"))
		So(err, ShouldBeNil)
		So(string(version), ShouldEqual, "wr-store 1\n")
	})

	Convey("Given a store directory holding only a VERSION.tmp, an open creates a store in it", t, func() {
		cfg, _ := logStoreOpenConfig(t)
		So(os.Mkdir(cfg.dbFile, logStoreDirPerm), ShouldBeNil)
		So(os.WriteFile(filepath.Join(cfg.dbFile, "VERSION.tmp"), []byte("wr-st"), dbFilePermission),
			ShouldBeNil)

		result := openLogStoreBounded(ctx, cfg)
		So(result.err, ShouldBeNil)
		So(result.s, ShouldNotBeNil)

		version, err := os.ReadFile(filepath.Join(cfg.dbFile, "VERSION"))
		So(err, ShouldBeNil)
		So(string(version), ShouldEqual, "wr-store 1\n")
	})
}

func TestStoreOpenUnreadable(t *testing.T) {
	if runnermode || servermode {
		return
	}

	dbUnreadableSkipIfRoot(t)

	ctx := context.Background()

	Convey("Given a log store directory of mode 0, with a backup beside it", t, func() {
		cfg, dir := logStoreOpenConfig(t)
		closedLogStoreWithBackup(ctx, cfg)

		backupBefore := storeDirIdentity(t, cfg.dbBkFile)

		So(os.Chmod(cfg.dbFile, 0), ShouldBeNil)

		Reset(func() { So(os.Chmod(cfg.dbFile, logStoreDirPerm), ShouldBeNil) })

		Convey("an open fails with ErrDBUnreadable, restoring nothing", func() {
			result := openLogStoreBounded(ctx, cfg)

			So(result.s, ShouldBeNil)
			So(result.err, ShouldWrap, ErrDBUnreadable)
			So(result.err.Error(), ShouldNotContainSubstring, "corrupt")

			entries, err := os.ReadDir(dir)
			So(err, ShouldBeNil)

			names := make([]string, 0, len(entries))
			for _, entry := range entries {
				names = append(names, entry.Name())
			}

			So(names, ShouldResemble, []string{"queue.db", "queue.db.bak", "queue.db.lock"})

			info, err := os.Stat(cfg.dbFile)
			So(err, ShouldBeNil)
			So(info.Mode().Perm(), ShouldEqual, os.FileMode(0))
			So(storeDirIdentity(t, cfg.dbBkFile), ShouldResemble, backupBefore)
		})
	})

	Convey("Given a closed log store whose VERSION file is of mode 0", t, func() {
		cfg, _ := logStoreOpenConfig(t)
		closedLogStoreWithBackup(ctx, cfg)

		versionPath := filepath.Join(cfg.dbFile, storeVersionFile)
		So(os.Chmod(versionPath, 0), ShouldBeNil)

		Reset(func() { So(os.Chmod(versionPath, dbFilePermission), ShouldBeNil) })

		Convey("an open fails with ErrDBUnreadable, not as a store without a VERSION", func() {
			result := openLogStoreBounded(ctx, cfg)

			So(result.s, ShouldBeNil)
			So(result.err, ShouldWrap, ErrDBUnreadable)
			So(errors.Is(result.err, errStoreCorrupt), ShouldBeFalse)

			info, err := os.Stat(versionPath)
			So(err, ShouldBeNil)
			So(info.Mode().Perm(), ShouldEqual, os.FileMode(0))
		})
	})

	for _, other := range []struct{ name, version string }{
		{"no VERSION", ""},
		{"a VERSION of another program's", storeOpenForeignVersion},
	} {
		Convey("Given a store directory holding "+other.name+" and a valid IDENTITY of mode 0", t, func() {
			cfg, dir := logStoreOpenConfig(t)
			So(os.Mkdir(cfg.dbFile, logStoreDirPerm), ShouldBeNil)

			if other.version != "" {
				plantFileHolding(filepath.Join(cfg.dbFile, storeVersionFile), other.version)
			}

			identity := filepath.Join(cfg.dbFile, storeIdentityFile)
			plantFileHolding(identity, strings.Repeat("ab", storeIdentityBytes)+"\n")

			Reset(func() { So(os.Chmod(identity, dbFilePermission), ShouldBeNil) })

			So(os.Chmod(identity, 0), ShouldBeNil)

			before := dirNames(t, cfg.dbFile)

			Convey("an open fails with ErrDBUnreadable, not as a directory of another program's, leaving it "+
				"untouched", func() {
				result := openStoreBounded(ctx, cfg)
				closeOpenResult(ctx, result)

				So(result.s, ShouldBeNil)
				So(result.err, ShouldWrap, ErrDBUnreadable)
				So(result.err, ShouldWrap, fs.ErrPermission)
				So(errors.Is(result.err, errNotStoreOrFile), ShouldBeFalse)
				So(errors.Is(result.err, errStoreCorrupt), ShouldBeFalse)
				So(dirNames(t, cfg.dbFile), ShouldResemble, before)
				db := filepath.Base(cfg.dbFile)
				So(dirNames(t, dir), ShouldResemble, []string{db, db + storeLockSuffix})
			})

			Convey("a development wipe fails with the read error, not as a directory of another program's, "+
				"leaving it untouched", func() {
				cfg.wipeDevDB = true

				result := openStoreBounded(ctx, cfg)
				closeOpenResult(ctx, result)

				So(result.s, ShouldBeNil)
				So(result.err, ShouldWrap, fs.ErrPermission)
				So(result.err.Error(), ShouldStartWith, "wipe development db "+cfg.dbFile)
				So(errors.Is(result.err, errNotStoreOrFile), ShouldBeFalse)
				So(dirNames(t, cfg.dbFile), ShouldResemble, before)
			})
		})
	}

	Convey("Given no lock file yet, beside dbFile in a directory nothing can be created in", t, func() {
		cfg, dir := logStoreOpenConfig(t)

		So(os.Chmod(dir, storeOpenUnwritableDirMode), ShouldBeNil)

		Reset(func() { So(os.Chmod(dir, logStoreDirPerm), ShouldBeNil) })

		Convey("an open fails with ErrDBUnreadable, not as corrupt", func() {
			result := openLogStoreBounded(ctx, cfg)

			So(result.s, ShouldBeNil)
			So(result.err, ShouldWrap, ErrDBUnreadable)
			So(result.err.Error(), ShouldContainSubstring, cfg.dbFile)
			So(result.err.Error(), ShouldNotContainSubstring, "corrupt")

			_, err := os.Stat(cfg.dbFile + ".lock")
			So(errors.Is(err, os.ErrNotExist), ShouldBeTrue)
		})
	})

	Convey("Given a bolt database openStore cannot open", t, func() {
		withStoreLockOpenTimeout()

		// with no GC running, a lock file openStore failed to release stays
		// open, as it would for a while in a real manager, instead of being
		// closed by its finalizer and hiding the leak.
		gcPercent := debug.SetGCPercent(-1)

		Reset(func() { debug.SetGCPercent(gcPercent) })

		dbFile := copyBoltFixture(t, boltFixtureOneJob)
		cfg := storeConfig{
			dbFile:     dbFile,
			dbBkFile:   dbFile + "_bk",
			deployment: internal.Development,
		}

		So(os.Chmod(dbFile, storeOpenUnreadableFileMode), ShouldBeNil)

		result := openStoreBounded(ctx, cfg)
		closeOpenResult(ctx, result)

		So(result.s, ShouldBeNil)
		So(result.err, ShouldWrap, ErrDBUnreadable)

		Convey("once it is readable again, a retry in the same process takes the lock and opens it", func() {
			So(os.Chmod(dbFile, dbFilePermission), ShouldBeNil)

			retry := openStoreBounded(ctx, cfg)
			closeOpenResult(ctx, retry)

			So(retry.err, ShouldBeNil)
			So(retry.s, ShouldNotBeNil)
		})
	})
}

// dbUnreadableSkipIfRoot skips the test when the process can open any file
// whatever its mode, since then there is no way to produce the failure being
// covered.
func dbUnreadableSkipIfRoot(t *testing.T) {
	t.Helper()

	if os.Geteuid() == 0 {
		t.Skip("root bypasses file modes, so a database the manager cannot open cannot be simulated")
	}
}

// storeSnapshot is a store's live and complete jobs of storeRestoreRepGroup,
// each as its key and Cmd, sorted.
type storeSnapshot struct {
	live, complete []string
}

// snapshotOf returns s's storeSnapshot.
func snapshotOf(s store) storeSnapshot {
	live, _, err := s.recoverIncompleteJobs()
	So(err, ShouldBeNil)

	complete, err := s.retrieveCompleteJobsByRepGroup(storeRestoreRepGroup)
	So(err, ShouldBeNil)

	described := func(jobs []*Job) []string {
		var out []string

		for _, job := range jobs {
			if job.RepGroup == storeRestoreRepGroup {
				out = append(out, job.Key()+" "+job.Cmd)
			}
		}

		slices.Sort(out)

		return out
	}

	return storeSnapshot{live: described(live), complete: described(complete)}
}

// boltRestoreBackup copies into a new temporary directory a bbolt database
// holding what seedRestoreJobs(ctx, s, "bolt backup") stored in a bbolt store
// (testdata/bolt/restore.bolt), and returns its path and snapshot.
func boltRestoreBackup(t *testing.T) (string, storeSnapshot) {
	t.Helper()

	path := copyBoltFixture(t, boltFixtureRestore)

	jobs := make([]string, storeRestoreJobs)
	for i := range jobs {
		cmd := fmt.Sprintf("echo bolt backup %d", i)
		jobs[i] = testDBJob(cmd, storeRestoreRepGroup).Key() + " " + cmd
	}

	snapshot := storeSnapshot{live: jobs[storeRestoreArchived:], complete: jobs[:storeRestoreArchived]}
	slices.Sort(snapshot.live)
	slices.Sort(snapshot.complete)

	return path, snapshot
}

func TestStoreOpenRestore(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a log store with a backup directory and a self-contained backup of it", t, func() {
		f := newRestoreFixture(ctx, t)

		Convey("with no db file and the backup directory as its backup, an open restores it", func() {
			So(os.RemoveAll(f.cfg.dbFile), ShouldBeNil)
			f.cfg.dbBkFile = f.backupDir
			before := storeDirIdentity(t, f.backupDir)

			result := openRestoring(ctx, f.cfg)
			soRestored(result, f.backup)
			So(result.msg, ShouldEqual, "recreated missing db file "+f.cfg.dbFile+" from backup directory "+f.backupDir)
			So(storeDirIdentity(t, f.backupDir), ShouldResemble, before)
			soNoRestoreLeftovers(f.cfg.dbFile)
		})

		Convey("with no db file and the self-contained backup as its backup, an open restores it", func() {
			So(os.RemoveAll(f.cfg.dbFile), ShouldBeNil)
			f.cfg.dbBkFile = f.backupTar
			before := sha256Of(f.backupTar)

			result := openRestoring(ctx, f.cfg)
			soRestored(result, f.backup)
			So(result.msg, ShouldStartWith, "recreated missing db file")
			So(sha256Of(f.backupTar), ShouldEqual, before)
		})

		Convey("with the self-contained backup as its db file, and a different backup, an open restores the "+
			"db file into a store directory there", func() {
			So(os.RemoveAll(f.cfg.dbFile), ShouldBeNil)
			So(os.Rename(f.backupTar, f.cfg.dbFile), ShouldBeNil)

			other, _ := boltRestoreBackup(t)
			f.cfg.dbBkFile = other

			result := openRestoring(ctx, f.cfg)
			soRestored(result, f.backup)
			So(result.msg, ShouldEqual, "restored db directory "+f.cfg.dbFile+" from self-contained backup file")

			info, err := os.Stat(f.cfg.dbFile)
			So(err, ShouldBeNil)
			So(info.IsDir(), ShouldBeTrue)
			soNoRestoreLeftovers(f.cfg.dbFile)

			Convey("and the next open recovers that store without restoring", func() {
				closeOpenResult(ctx, result)

				again := openRestoring(ctx, f.cfg)
				soRestored(again, f.backup)
				So(again.msg, ShouldBeBlank)
			})
		})

		for _, point := range restoreCrashPoints {
			Convey("with the self-contained backup as its db file, no other backup, and a crash "+point.name+
				" restoring it, the next open leaves a store equal to the backup and no restore leftovers", func() {
				So(os.RemoveAll(f.cfg.dbFile), ShouldBeNil)
				tarSum := sha256Of(f.backupTar)
				So(os.Rename(f.backupTar, f.cfg.dbFile), ShouldBeNil)
				f.cfg.dbBkFile = filepath.Join(f.dir, "absent")

				crashRestoreAt(point.point, point.nth)

				crashed := openRestoring(ctx, f.cfg)
				So(crashed.err, ShouldWrap, errRestoreTestCrash)

				if point.setAside {
					So(sha256Of(f.cfg.dbFile+storeCorruptSuffix), ShouldEqual, tarSum)
				}

				logRestoreHook.Store(nil)

				result := openRestoring(ctx, f.cfg)
				soRestored(result, f.backup)
				soNoRestoreLeftovers(f.cfg.dbFile)
			})
		}

		Convey("with no db file, the store set aside at .old and the self-contained backup at .sync, as a "+
			"teardown killed between its renames leaves them, an open restores the .sync file", func() {
			old := f.cfg.dbFile + ".old"
			So(os.Rename(f.cfg.dbFile, old), ShouldBeNil)
			oldIdentity := storeDirIdentity(t, old)

			synced := f.cfg.dbFile + SyncedDBSuffix
			So(os.Rename(f.backupTar, synced), ShouldBeNil)
			f.cfg.dbBkFile = filepath.Join(f.dir, "absent")

			logs := clog.ToBufferAtLevel("warn")

			defer clog.ToDefault()

			result := openRestoring(ctx, f.cfg)
			soRestored(result, f.backup)
			So(result.msg, ShouldEqual, "restored db directory "+f.cfg.dbFile+" from self-contained backup file")
			So(synced, shouldNotExist)
			So(logs.String(), ShouldContainSubstring, `msg="recovering: recovered the database from an `+
				`interrupted teardown's .sync file" db=`+f.cfg.dbFile+" sync="+synced)
			So(storeDirIdentity(t, old), ShouldResemble, oldIdentity)
			soNoRestoreLeftovers(f.cfg.dbFile)
		})

		conveyUnlessRoot("with no db file, the self-contained backup at .sync and the db file's directory "+
			"unreadable, so putting the .sync file back cannot be made durable, an open fails with "+
			"ErrDBUnreadable saying the .sync file was renamed to the db file, not that it was left untouched",
			func() {
				So(os.RemoveAll(f.cfg.dbFile), ShouldBeNil)

				synced := f.cfg.dbFile + SyncedDBSuffix
				So(os.Rename(f.backupTar, synced), ShouldBeNil)
				syncSum := sha256Of(synced)
				f.cfg.dbBkFile = filepath.Join(f.dir, "absent")

				Reset(func() { So(os.Chmod(f.dir, dbUnreadableDirMode), ShouldBeNil) })
				So(os.Chmod(f.dir, 0o300), ShouldBeNil)

				result := openRestoring(ctx, f.cfg)
				So(result.err, ShouldWrap, ErrDBUnreadable)
				So(result.err.Error(), ShouldEqual, ErrDBUnreadable.Error()+" "+f.cfg.dbFile+" (open "+f.dir+
					": permission denied); it was absent, and "+synced+" has been renamed to it, but that "+
					"could not be made durable, so resolve the reported problem and start wr again")
				So(os.Chmod(f.dir, dbUnreadableDirMode), ShouldBeNil)
				So(sha256Of(f.cfg.dbFile), ShouldEqual, syncSum)
				So(synced, shouldNotExist)
			})

		Convey("with no db file, the self-contained backup at .corrupt, as an interrupted restore leaves it, "+
			"and another file at .sync, an open restores the .corrupt one, leaving the .sync file", func() {
			So(os.RemoveAll(f.cfg.dbFile), ShouldBeNil)
			So(os.Rename(f.backupTar, f.cfg.dbFile+storeCorruptSuffix), ShouldBeNil)
			f.cfg.dbBkFile = filepath.Join(f.dir, "absent")

			synced := f.cfg.dbFile + SyncedDBSuffix
			So(os.WriteFile(synced, []byte("another remote database"), dbFilePermission), ShouldBeNil)
			syncSum := sha256Of(synced)

			logs := clog.ToBufferAtLevel("warn")

			defer clog.ToDefault()

			result := openRestoring(ctx, f.cfg)
			soRestored(result, f.backup)
			So(sha256Of(synced), ShouldEqual, syncSum)
			So(logs.String(), ShouldNotContainSubstring, ".sync file")
			soNoRestoreLeftovers(f.cfg.dbFile)
		})

		Convey("with a db file and a .sync file beside it, as a teardown whose set-aside failed leaves them, an "+
			"open opens the db file, leaving the .sync file", func() {
			synced := f.cfg.dbFile + SyncedDBSuffix
			So(os.Rename(f.backupTar, synced), ShouldBeNil)
			syncSum := sha256Of(synced)

			result := openRestoring(ctx, f.cfg)
			So(result.err, ShouldBeNil)
			So(result.msg, ShouldBeBlank)
			So(sha256Of(synced), ShouldEqual, syncSum)
		})

		Convey("with an empty regular file as its db file and the self-contained backup at .sync, as a "+
			"teardown killed between its backup and its rename leaves them", func() {
			So(os.RemoveAll(f.cfg.dbFile), ShouldBeNil)
			plantFile(f.cfg.dbFile)

			synced := f.cfg.dbFile + SyncedDBSuffix
			So(os.Rename(f.backupTar, synced), ShouldBeNil)
			syncSum := sha256Of(synced)

			soSyncedRestored := func(result storeOpenResult) {
				soRestored(result, f.backup)
				So(result.msg, ShouldEqual, "restored db directory "+f.cfg.dbFile+" from self-contained "+
					"backup file")
				So(synced, shouldNotExist)
				soNoRestoreLeftovers(f.cfg.dbFile)
			}

			Convey("and no backup, an open puts the .sync file back in place of the empty file, logging it, "+
				"and restores it", func() {
				f.cfg.dbBkFile = filepath.Join(f.dir, "absent")

				logs := clog.ToBufferAtLevel("warn")

				defer clog.ToDefault()

				soSyncedRestored(openRestoring(ctx, f.cfg))
				So(logs.String(), ShouldContainSubstring, `msg="recovering: recovered the database from an `+
					`interrupted teardown's .sync file" db=`+f.cfg.dbFile+" sync="+synced)
			})

			Convey("and the backup directory as its backup, an open restores the .sync file, not the backup, "+
				"as with no db file", func() {
				f.cfg.dbBkFile = f.backupDir

				soSyncedRestored(openRestoring(ctx, f.cfg))
			})

			Convey("and a .corrupt beside it, an open fails naming the db file and the .corrupt, leaving all "+
				"three", func() {
				corrupt := f.cfg.dbFile + storeCorruptSuffix
				plantFileHolding(corrupt, "set aside")

				result := openRestoring(ctx, f.cfg)
				So(result.err, ShouldWrap, errCorruptBesideDBFile)
				soEmptyRegularFile(f.cfg.dbFile)
				So(sha256Of(synced), ShouldEqual, syncSum)
				So(corrupt, shouldExist)
			})

			Convey("that a test hook writes to after the open finds it empty, the open fails with "+
				"errDBFileChanged naming the db file, leaving what was written and the .sync file", func() {
				setRestoreHook(func(at restorePoint) error {
					if at != restoreAtEmptyDBFile {
						return nil
					}

					return os.WriteFile(f.cfg.dbFile, []byte("written"), dbFilePermission)
				})

				result := openRestoring(ctx, f.cfg)
				So(result.err, ShouldWrap, errDBFileChanged)
				So(result.err.Error(), ShouldStartWith, errDBFileChanged.Error()+": "+f.cfg.dbFile+" was an "+
					"empty file")

				content, err := os.ReadFile(f.cfg.dbFile)
				So(err, ShouldBeNil)
				So(string(content), ShouldEqual, "written")
				So(sha256Of(synced), ShouldEqual, syncSum)
			})

			Convey("whose .sync file a test hook removes after the open finds the db file empty, so the "+
				"rename fails, the open fails, leaving the empty file", func() {
				setRestoreHook(func(at restorePoint) error {
					if at != restoreAtEmptyDBFile {
						return nil
					}

					return os.Remove(synced)
				})

				result := openRestoring(ctx, f.cfg)
				So(result.err, ShouldWrap, fs.ErrNotExist)
				soEmptyRegularFile(f.cfg.dbFile)
			})

			conveyUnlessRoot("whose directory becomes unreadable after the open finds it empty, so putting "+
				"the .sync file back cannot be made durable, the open fails with ErrDBUnreadable saying the "+
				"file was replaced by the .sync file, not that it was left untouched", func() {
				Reset(func() { So(os.Chmod(f.dir, dbUnreadableDirMode), ShouldBeNil) })
				setRestoreHook(func(at restorePoint) error {
					if at != restoreAtEmptyDBFile {
						return nil
					}

					return os.Chmod(f.dir, 0o300)
				})

				result := openRestoring(ctx, f.cfg)
				So(result.err, ShouldWrap, ErrDBUnreadable)
				So(result.err.Error(), ShouldEqual, ErrDBUnreadable.Error()+" "+f.cfg.dbFile+" (open "+f.dir+
					": permission denied); it was an empty file, so held no store, and has been replaced by "+
					synced+", but that could not be made durable, so resolve the reported problem and start "+
					"wr again")
				So(os.Chmod(f.dir, dbUnreadableDirMode), ShouldBeNil)
				So(sha256Of(f.cfg.dbFile), ShouldEqual, syncSum)
				So(synced, shouldNotExist)
			})
		})

		Convey("with an empty regular file as its db file and a named pipe at .sync, an open fails with "+
			"errLeftoverNotWrs naming the pipe, leaving both, as with no db file", func() {
			So(os.RemoveAll(f.cfg.dbFile), ShouldBeNil)
			plantFile(f.cfg.dbFile)

			synced := f.cfg.dbFile + SyncedDBSuffix
			So(syscall.Mkfifo(synced, dbFilePermission), ShouldBeNil)

			result := openRestoring(ctx, f.cfg)
			So(result.err, ShouldWrap, errLeftoverNotWrs)
			So(result.err.Error(), ShouldContainSubstring, synced)
			soEmptyRegularFile(f.cfg.dbFile)

			info, err := os.Lstat(synced)
			So(err, ShouldBeNil)
			So(info.Mode().Type(), ShouldEqual, fs.ModeNamedPipe)
		})

		Convey("with a 1-byte file as its db file, a .sync file beside it and no backup, an open fails as "+
			"corrupt, leaving both as they were", func() {
			So(os.RemoveAll(f.cfg.dbFile), ShouldBeNil)
			plantFileHolding(f.cfg.dbFile, "x")

			synced := f.cfg.dbFile + SyncedDBSuffix
			So(os.Rename(f.backupTar, synced), ShouldBeNil)
			syncSum := sha256Of(synced)
			f.cfg.dbBkFile = filepath.Join(f.dir, "absent")

			result := openRestoring(ctx, f.cfg)
			So(result.err, ShouldWrap, errStoreCorrupt)

			content, err := os.ReadFile(f.cfg.dbFile)
			So(err, ShouldBeNil)
			So(string(content), ShouldEqual, "x")
			So(sha256Of(synced), ShouldEqual, syncSum)
		})

		Convey("with the self-contained backup set aside as .corrupt by an interrupted restore, and a db file "+
			"put there since, a bbolt file, an open fails naming both, removing neither", func() {
			So(os.RemoveAll(f.cfg.dbFile), ShouldBeNil)
			tarSum := sha256Of(f.backupTar)
			corrupt := f.cfg.dbFile + storeCorruptSuffix
			So(os.Rename(f.backupTar, corrupt), ShouldBeNil)
			f.cfg.dbBkFile = filepath.Join(f.dir, "absent")

			copyBoltFixtureTo(boltFixtureOneJob, f.cfg.dbFile)

			dbSum := sha256Of(f.cfg.dbFile)
			restoring := f.cfg.dbFile + storeRestoringSuffix
			So(os.Mkdir(restoring, logStoreDirPerm), ShouldBeNil)

			result := openRestoring(ctx, f.cfg)
			So(result.err, ShouldWrap, errCorruptBesideDBFile)
			So(result.err.Error(), ShouldContainSubstring, f.cfg.dbFile+" ")
			So(result.err.Error(), ShouldContainSubstring, corrupt)
			So(sha256Of(corrupt), ShouldEqual, tarSum)
			So(sha256Of(f.cfg.dbFile), ShouldEqual, dbSum)
			So(restoring, shouldExist)
		})

		for name, makeDBFile := range map[string]func(dbFile string) error{
			"a named pipe": func(dbFile string) error { return syscall.Mkfifo(dbFile, dbFilePermission) },
			"a symlink to a directory": func(dbFile string) error {
				target := filepath.Join(f.dir, "elsewhere")
				if err := os.Mkdir(target, logStoreDirPerm); err != nil {
					return err
				}

				return os.Symlink(target, dbFile)
			},
		} {
			Convey("with the self-contained backup set aside as .corrupt by an interrupted restore, and "+name+
				" as its db file since, an open fails naming both, removing neither", func() {
				So(os.RemoveAll(f.cfg.dbFile), ShouldBeNil)
				tarSum := sha256Of(f.backupTar)
				corrupt := f.cfg.dbFile + storeCorruptSuffix
				So(os.Rename(f.backupTar, corrupt), ShouldBeNil)
				f.cfg.dbBkFile = filepath.Join(f.dir, "absent")
				So(makeDBFile(f.cfg.dbFile), ShouldBeNil)

				before, err := os.Lstat(f.cfg.dbFile)
				So(err, ShouldBeNil)

				result := openRestoring(ctx, f.cfg)
				So(result.err, ShouldWrap, errCorruptBesideDBFile)
				So(sha256Of(corrupt), ShouldEqual, tarSum)

				after, err := os.Lstat(f.cfg.dbFile)
				So(err, ShouldBeNil)
				So(after.Mode(), ShouldEqual, before.Mode())
			})
		}

		Convey("with a damaged self-contained backup as its db file, an open fails, leaving it as it was", func() {
			So(os.RemoveAll(f.cfg.dbFile), ShouldBeNil)

			data, err := os.ReadFile(f.backupTar)
			So(err, ShouldBeNil)
			So(os.WriteFile(f.cfg.dbFile, data[:len(data)/2], dbFilePermission), ShouldBeNil)

			before := sha256Of(f.cfg.dbFile)

			result := openRestoring(ctx, f.cfg)
			So(result.err, ShouldNotBeNil)
			So(sha256Of(f.cfg.dbFile), ShouldEqual, before)
			soNoRestoreLeftovers(f.cfg.dbFile)
		})

		Convey("with its store corrupt", func() {
			f.corrupt()

			corruptIdentity := storeDirIdentity(t, f.cfg.dbFile)

			Convey("and the backup directory as its backup, an open restores it, keeping no file of the "+
				"corrupt store", func() {
				f.cfg.dbBkFile = f.backupDir

				result := openRestoring(ctx, f.cfg)
				soRestored(result, f.backup)
				So(result.msg, ShouldStartWith, "recreated corrupt (?) db file "+f.cfg.dbFile+" from backup directory "+
					f.backupDir+" (error with original db file was: ")
				So(result.msg, ShouldContainSubstring, errStoreCorrupt.Error())
				soNoCorruptFileRemains(f.dir)
				soNoRestoreLeftovers(f.cfg.dbFile)
			})

			Convey("and files a store was writing in it, and the backup directory as its backup, an open "+
				"restores it", func() {
				for _, name := range []string{"00000009" + checkpointFileExt + storeTmpExt, "VERSION" + storeTmpExt} {
					plantFile(filepath.Join(f.cfg.dbFile, name))
				}

				f.cfg.dbBkFile = f.backupDir

				result := openRestoring(ctx, f.cfg)
				soRestored(result, f.backup)
				soNoCorruptFileRemains(f.dir)
				soNoRestoreLeftovers(f.cfg.dbFile)
			})

			Convey("and the backup directory, also holding files no store writes, as its backup, an open "+
				"restores it without them, warning that it left them, and leaves the backup as it was", func() {
				for _, name := range []string{"precious.txt", filepath.Join("sub", "notes"), "x" + storeTmpExt} {
					plantFile(filepath.Join(f.backupDir, name))
				}

				f.cfg.dbBkFile = f.backupDir
				before := storeDirIdentity(t, f.backupDir)
				capture := captureLogsAtLevel("warn")

				Reset(clog.ToDefault)

				result := openRestoring(ctx, f.cfg)
				soRestored(result, f.backup)
				So(filepath.Join(f.cfg.dbFile, "precious.txt"), shouldNotExist)
				So(filepath.Join(f.cfg.dbFile, "sub"), shouldNotExist)
				So(storeDirIdentity(t, f.backupDir), ShouldResemble, before)

				skipped := logLinesContaining(capture.String(), restoreForeignSkippedLogMsg)
				So(skipped, ShouldHaveLength, 1)
				So(skipped[0], ShouldContainSubstring, "precious.txt")
				So(skipped[0], ShouldContainSubstring, "dirs=[sub]")
				So(skipped[0], ShouldContainSubstring, "x"+storeTmpExt)
			})

			Convey("and the backup directory, also holding only a subdirectory no store writes, as its backup, "+
				"an open restores it without that, warning that it left it", func() {
				plantFile(filepath.Join(f.backupDir, "sub", "notes"))

				f.cfg.dbBkFile = f.backupDir
				capture := captureLogsAtLevel("warn")

				Reset(clog.ToDefault)

				result := openRestoring(ctx, f.cfg)
				soRestored(result, f.backup)
				So(filepath.Join(f.cfg.dbFile, "sub"), shouldNotExist)

				skipped := logLinesContaining(capture.String(), restoreForeignSkippedLogMsg)
				So(skipped, ShouldHaveLength, 1)
				So(skipped[0], ShouldContainSubstring, "dirs=[sub]")
			})

			Convey("and the backup directory, also holding a file no store writes and a symbolic link to a "+
				"directory, as its backup, an open restores it without them, warning that it left both, and "+
				"leaves the link as it was", func() {
				plantFile(filepath.Join(f.backupDir, "readme.txt"))

				elsewhere := t.TempDir()
				plantFileHolding(filepath.Join(elsewhere, "precious.txt"), "precious")

				link := filepath.Join(f.backupDir, "notes")
				So(os.Symlink(elsewhere, link), ShouldBeNil)

				f.cfg.dbBkFile = f.backupDir
				capture := captureLogsAtLevel("warn")

				Reset(clog.ToDefault)

				result := openRestoring(ctx, f.cfg)
				soRestored(result, f.backup)

				_, err := os.Lstat(filepath.Join(f.cfg.dbFile, "notes"))
				So(err, ShouldWrap, fs.ErrNotExist)

				skipped := logLinesContaining(capture.String(), restoreForeignSkippedLogMsg)
				So(skipped, ShouldHaveLength, 1)
				So(skipped[0], ShouldContainSubstring, "readme.txt")
				So(skipped[0], ShouldContainSubstring, "others=[notes]")
				soLinkKept(link, elsewhere)
			})

			Convey("and the backup directory, also holding one file no store writes, as its backup, an open "+
				"restores it without that file, warning that it left it", func() {
				plantFile(filepath.Join(f.backupDir, "precious.txt"))

				f.cfg.dbBkFile = f.backupDir
				capture := captureLogsAtLevel("warn")

				Reset(clog.ToDefault)

				result := openRestoring(ctx, f.cfg)
				soRestored(result, f.backup)
				So(filepath.Join(f.cfg.dbFile, "precious.txt"), shouldNotExist)

				skipped := logLinesContaining(capture.String(), restoreForeignSkippedLogMsg)
				So(skipped, ShouldHaveLength, 1)
				So(skipped[0], ShouldContainSubstring, "precious.txt")
			})

			Convey("and a backup directory whose checkpoint trailer is damaged, an open fails, leaving the "+
				"corrupt store as it was", func() {
				damageCheckpointTrailers(f.backupDir)
				f.cfg.dbBkFile = f.backupDir

				result := openRestoring(ctx, f.cfg)
				So(result.s, ShouldBeNil)
				So(result.err, ShouldWrap, errStoreCorrupt)
				So(result.msg, ShouldStartWith, "tried to recreate corrupt (?) db file "+f.cfg.dbFile)
				So(storeDirIdentity(t, f.cfg.dbFile), ShouldResemble, corruptIdentity)
				soNoRestoreLeftovers(f.cfg.dbFile)
			})

			Convey("and an empty backup directory, which is no backup, an open fails as with none rather than "+
				"restoring an empty store, leaving both as they were", func() {
				f.cfg.dbBkFile = filepath.Join(f.dir, "empty")
				So(os.Mkdir(f.cfg.dbBkFile, logStoreDirPerm), ShouldBeNil)

				result := openRestoring(ctx, f.cfg)
				So(result.err, ShouldWrap, errStoreCorrupt)
				So(errors.Is(result.err, errNotABackup), ShouldBeFalse)
				So(result.msg, ShouldBeEmpty)
				So(storeDirIdentity(t, f.cfg.dbFile), ShouldResemble, corruptIdentity)
				So(dirEntryNames(f.cfg.dbBkFile), ShouldBeEmpty)
				soNoRestoreLeftovers(f.cfg.dbFile)
			})

			Convey("and a backup directory holding only a lost+found, as a new filesystem's mount point does, "+
				"which is no backup, an open fails as with none, leaving both as they were", func() {
				f.cfg.dbBkFile = filepath.Join(f.dir, "mount")
				plantFileHolding(filepath.Join(f.cfg.dbBkFile, "lost+found", "orphan"), "an orphan")

				result := openRestoring(ctx, f.cfg)
				So(result.err, ShouldWrap, errStoreCorrupt)
				So(errors.Is(result.err, errNotABackup), ShouldBeFalse)
				So(storeDirIdentity(t, f.cfg.dbFile), ShouldResemble, corruptIdentity)
				So(dirEntryNames(filepath.Join(f.cfg.dbBkFile, "lost+found")), ShouldResemble, []string{"orphan"})
				soNoRestoreLeftovers(f.cfg.dbFile)
			})

			conveyUnlessRoot("and a backup directory it cannot read, an open fails with ErrDBUnreadable, leaving "+
				"both as they were", func() {
				f.cfg.dbBkFile = f.backupDir

				Reset(func() { So(os.Chmod(f.backupDir, logStoreDirPerm), ShouldBeNil) })

				So(os.Chmod(f.backupDir, 0o300), ShouldBeNil)

				result := openRestoring(ctx, f.cfg)
				So(result.err, ShouldWrap, ErrDBUnreadable)
				So(result.err, ShouldWrap, errStoreCorrupt)
				So(result.err, ShouldWrap, fs.ErrPermission)
				So(storeDirIdentity(t, f.cfg.dbFile), ShouldResemble, corruptIdentity)
				soNoRestoreLeftovers(f.cfg.dbFile)
			})

			Convey("and a backup directory holding only a subdirectory holding a file, an open fails as the "+
				"backup holds no VERSION, leaving both as they were", func() {
				f.cfg.dbBkFile = filepath.Join(f.dir, "notempty")
				plantFile(filepath.Join(f.cfg.dbBkFile, "data", "precious.txt"))

				result := openRestoring(ctx, f.cfg)
				So(result.err, ShouldWrap, errNotABackup)
				So(result.err, ShouldWrap, errStoreCorrupt)
				So(storeDirIdentity(t, f.cfg.dbFile), ShouldResemble, corruptIdentity)
				So(filepath.Join(f.cfg.dbBkFile, "data", "precious.txt"), shouldExist)
				soNoRestoreLeftovers(f.cfg.dbFile)
			})

			Convey("and no backup, an open fails, leaving it as it was", func() {
				f.cfg.dbBkFile = filepath.Join(f.dir, "absent")

				result := openRestoring(ctx, f.cfg)
				So(result.err, ShouldWrap, errStoreCorrupt)
				So(storeDirIdentity(t, f.cfg.dbFile), ShouldResemble, corruptIdentity)
			})

			for _, point := range restoreCrashPoints {
				Convey("and a crash "+point.name+", the next open leaves a store equal to the backup and no "+
					"restore leftovers", func() {
					f.cfg.dbBkFile = f.backupDir

					crashRestoreAt(point.point, point.nth)

					crashed := openRestoring(ctx, f.cfg)
					So(crashed.err, ShouldWrap, errRestoreTestCrash)

					if point.setAside {
						So(storeDirIdentity(t, f.cfg.dbFile+storeCorruptSuffix), ShouldResemble, corruptIdentity)
					}

					logRestoreHook.Store(nil)

					result := openRestoring(ctx, f.cfg)
					soRestored(result, f.backup)
					soNoRestoreLeftovers(f.cfg.dbFile)
					soNoCorruptFileRemains(f.dir)
				})
			}

			Convey("and a crash mid-copy leaves .restoring, which the next open removes before restoring", func() {
				f.cfg.dbBkFile = f.backupDir

				crashRestoreAt(restoreAtCopied, 1)

				crashed := openRestoring(ctx, f.cfg)
				So(crashed.err, ShouldWrap, errRestoreTestCrash)
				So(f.cfg.dbFile+storeRestoringSuffix, shouldExist)
				So(storeDirIdentity(t, f.cfg.dbFile), ShouldResemble, corruptIdentity)
			})

			Convey("and an old bbolt backup, an open converts the backup into the restored store, leaving the "+
				"backup as it was", func() {
				backup, want := boltRestoreBackup(t)
				f.cfg.dbBkFile = backup
				before := sha256Of(backup)

				result := openRestoring(ctx, f.cfg)
				soRestored(result, want)
				So(result.msg, ShouldStartWith, "recreated corrupt (?) db file")
				So(sha256Of(backup), ShouldEqual, before)
				soNoCorruptFileRemains(f.dir)
			})

			Convey("and an old bbolt backup larger than the free space, an open fails with errNotEnoughSpace, "+
				"leaving the corrupt store as it was", func() {
				backup, _ := boltRestoreBackup(t)
				f.cfg.dbBkFile = backup

				info, err := os.Stat(backup)
				So(err, ShouldBeNil)
				reportFreeSpace(uint64(info.Size()) - 1) //nolint:gosec // a file size

				result := openRestoring(ctx, f.cfg)
				So(result.err, ShouldWrap, errNotEnoughSpace)
				So(storeDirIdentity(t, f.cfg.dbFile), ShouldResemble, corruptIdentity)
				So(f.cfg.dbFile+storeRestoringSuffix, shouldNotExist)
			})

			Convey("and an old bbolt backup whose first meta page fails to read with EIO, an open fails with "+
				"ErrDBUnreadable wrapping EIO and naming the backup, not as invalid, leaving the corrupt store "+
				"and the backup as they were, and once the read succeeds an open restores it", func() {
				backup, want := boltRestoreBackup(t)
				f.cfg.dbBkFile = backup
				pristine := filepath.Join(t.TempDir(), "pristine")
				copyTestFile(backup, pristine)

				invalidateBoltMetaPages(backup)

				damaged := sha256Of(backup)

				failBoltSourceByte(backup, boltFaultInPage, syscall.EIO)

				result := openRestoring(ctx, f.cfg)
				So(result.s, ShouldBeNil)
				So(result.err, ShouldWrap, ErrDBUnreadable)
				So(result.err, ShouldWrap, syscall.EIO)
				So(result.err.Error(), ShouldContainSubstring, fmt.Sprintf("%s %s (%s: read at offset 0: %s); ",
					ErrDBUnreadable, backup, errConvertSourceRead, syscall.EIO))
				So(strings.Count(result.err.Error(), ErrDBUnreadable.Error()), ShouldEqual, 1)
				So(result.err.Error(), ShouldNotContainSubstring, ErrDBUnreadable.Error()+" "+f.cfg.dbFile)
				So(isBoltInvalid(result.err), ShouldBeFalse)
				So(storeDirIdentity(t, f.cfg.dbFile), ShouldResemble, corruptIdentity)
				So(sha256Of(backup), ShouldEqual, damaged)
				soNoRestoreLeftovers(f.cfg.dbFile)

				boltSourceReadHook.Store(nil)
				copyTestFile(pristine, backup)

				result = openRestoring(ctx, f.cfg)
				soRestored(result, want)
				So(result.msg, ShouldStartWith, "recreated corrupt (?) db file")
			})

			Convey("and an old bbolt backup bbolt takes for invalid with every read succeeding, an open refuses "+
				"it as corrupt, not as unreadable, leaving the corrupt store and the backup as they were", func() {
				backup, _ := boltRestoreBackup(t)
				f.cfg.dbBkFile = backup

				invalidateBoltMetaPages(backup)

				damaged := sha256Of(backup)

				result := openRestoring(ctx, f.cfg)
				So(result.s, ShouldBeNil)
				So(isBoltInvalid(result.err), ShouldBeTrue)
				So(errors.Is(result.err, ErrDBUnreadable), ShouldBeFalse)
				So(result.msg, ShouldStartWith, "tried to recreate corrupt (?) db file")
				So(storeDirIdentity(t, f.cfg.dbFile), ShouldResemble, corruptIdentity)
				So(sha256Of(backup), ShouldEqual, damaged)
				soNoRestoreLeftovers(f.cfg.dbFile)
			})
		})

		Convey("with 4KiB of random bytes as its db file", func() {
			So(os.RemoveAll(f.cfg.dbFile), ShouldBeNil)
			writeGarbage(f.cfg.dbFile)

			garbage := sha256Of(f.cfg.dbFile)

			Convey("and the backup directory as its backup, an open restores it, without taking the db file "+
				"for bbolt", func() {
				f.cfg.dbBkFile = f.backupDir

				result := openRestoring(ctx, f.cfg)
				soRestored(result, f.backup)
				So(result.msg, ShouldStartWith, "recreated corrupt (?) db file")
				So(result.msg, ShouldContainSubstring, "is not a store directory, bbolt file or self-contained backup")
				So(f.cfg.dbFile+storeBoltPreInfix+"dev", shouldNotExist)
			})

			Convey("and no backup, an open fails, leaving the db file as it was", func() {
				result := openRestoring(ctx, f.cfg)
				So(result.err, ShouldWrap, errStoreCorrupt)
				So(result.err.Error(), ShouldContainSubstring, "is not a store directory, bbolt file or "+
					"self-contained backup")
				So(sha256Of(f.cfg.dbFile), ShouldEqual, garbage)
			})
		})

		Convey("with an empty regular file as its db file, as a manager killed in its first start leaves", func() {
			So(os.RemoveAll(f.cfg.dbFile), ShouldBeNil)
			plantFile(f.cfg.dbFile)

			Convey("and the backup directory as its backup, an open restores it in place of the file, as for "+
				"no db file", func() {
				f.cfg.dbBkFile = f.backupDir

				result := openRestoring(ctx, f.cfg)
				soRestored(result, f.backup)
				So(result.msg, ShouldEqual, "recreated missing db file "+f.cfg.dbFile+" from backup directory "+
					f.backupDir)
				So(filepath.Join(f.cfg.dbFile, storeVersionFile), shouldExist)
				soNoRestoreLeftovers(f.cfg.dbFile)
			})

			Convey("and no backup, an open creates an empty store in place of the file, saying so, which "+
				"opens again", func() {
				f.cfg.dbBkFile = filepath.Join(f.dir, "absent")

				result := openRestoring(ctx, f.cfg)
				soRestored(result, storeSnapshot{})
				So(result.msg, ShouldEqual, "created new empty db file "+f.cfg.dbFile)
				So(result.s.close(ctx), ShouldBeNil)

				reopened := openRestoring(ctx, f.cfg)
				soRestored(reopened, storeSnapshot{})
				So(reopened.msg, ShouldBeBlank)
			})

			conveyUnlessRoot("whose directory becomes unreadable after the open finds it empty, so its "+
				"removal cannot be made durable, the open fails with ErrDBUnreadable saying the file was "+
				"removed, not that it was left untouched", func() {
				Reset(func() { So(os.Chmod(f.dir, dbUnreadableDirMode), ShouldBeNil) })
				setRestoreHook(func(at restorePoint) error {
					if at != restoreAtEmptyDBFile {
						return nil
					}

					return os.Chmod(f.dir, 0o300)
				})

				result := openRestoring(ctx, f.cfg)
				So(result.err, ShouldWrap, ErrDBUnreadable)
				So(result.err.Error(), ShouldEqual, ErrDBUnreadable.Error()+" "+f.cfg.dbFile+" (open "+f.dir+
					": permission denied); it was an empty file, so held no store, and has been removed, but "+
					"that could not be made durable, so resolve the reported problem and start wr again")
				So(os.Chmod(f.dir, dbUnreadableDirMode), ShouldBeNil)
				So(f.cfg.dbFile, shouldNotExist)
			})
		})

		Convey("with a 1-byte file as its db file and no backup, an open fails as corrupt, leaving the file "+
			"as it was", func() {
			So(os.RemoveAll(f.cfg.dbFile), ShouldBeNil)
			plantFileHolding(f.cfg.dbFile, "x")

			result := openRestoring(ctx, f.cfg)
			So(result.err, ShouldWrap, errStoreCorrupt)
			So(result.err.Error(), ShouldContainSubstring, "is not a store directory, bbolt file or "+
				"self-contained backup")

			content, err := os.ReadFile(f.cfg.dbFile)
			So(err, ShouldBeNil)
			So(string(content), ShouldEqual, "x")
		})

		Convey("with no db file and an old bbolt backup, an open converts the backup into the store", func() {
			So(os.RemoveAll(f.cfg.dbFile), ShouldBeNil)

			backup, want := boltRestoreBackup(t)
			f.cfg.dbBkFile = backup
			before := sha256Of(backup)

			result := openRestoring(ctx, f.cfg)
			soRestored(result, want)
			So(result.msg, ShouldStartWith, "recreated missing db file")
			So(sha256Of(backup), ShouldEqual, before)
		})

		Convey("with a named pipe as its db file and the backup directory as its backup, an open fails, "+
			"leaving the pipe as it was", func() {
			So(os.RemoveAll(f.cfg.dbFile), ShouldBeNil)
			So(syscall.Mkfifo(f.cfg.dbFile, dbFilePermission), ShouldBeNil)
			f.cfg.dbBkFile = f.backupDir

			result := openRestoring(ctx, f.cfg)
			So(result.err, ShouldWrap, errNotStoreOrFile)

			info, err := os.Lstat(f.cfg.dbFile)
			So(err, ShouldBeNil)
			So(info.Mode().Type(), ShouldEqual, fs.ModeNamedPipe)
			soNoRestoreLeftovers(f.cfg.dbFile)
		})

		Convey("with no db file and a named pipe as its backup, an open fails with errNotABackup, creating no "+
			"store", func() {
			So(os.RemoveAll(f.cfg.dbFile), ShouldBeNil)
			f.cfg.dbBkFile = filepath.Join(f.dir, "pipe")
			So(syscall.Mkfifo(f.cfg.dbBkFile, dbFilePermission), ShouldBeNil)

			result := openRestoring(ctx, f.cfg)
			So(result.err, ShouldWrap, errNotABackup)
			So(f.cfg.dbFile, shouldNotExist)
		})

		for name, hdrs := range map[string][]*tar.Header{
			"a member named in a directory": {{Name: "dir/" + storeVersionFile, Typeflag: tar.TypeReg, Mode: 0o600}},
			"a symlink member": {{
				Name: storeVersionFile, Typeflag: tar.TypeSymlink, Linkname: f.backupDir + "/" + storeVersionFile,
			}},
			"two members of one name": {
				{Name: storeVersionFile, Typeflag: tar.TypeReg, Mode: 0o600},
				{Name: storeVersionFile, Typeflag: tar.TypeReg, Mode: 0o600},
			},
		} {
			Convey("with no db file and a tar holding "+name+" as its backup, an open fails with "+
				"errNotSelfContainedBackup, creating no store", func() {
				So(os.RemoveAll(f.cfg.dbFile), ShouldBeNil)
				f.cfg.dbBkFile = filepath.Join(f.dir, "bad.tar")
				writeTarOf(f.cfg.dbBkFile, hdrs...)

				result := openRestoring(ctx, f.cfg)
				So(result.err, ShouldWrap, errNotSelfContainedBackup)
				So(f.cfg.dbFile, shouldNotExist)
				soNoRestoreLeftovers(f.cfg.dbFile)
			})
		}

		for _, name := range []string{".", ".."} {
			Convey("with no db file and a tar holding a member named "+name+" as its backup, an open fails "+
				"with errNotSelfContainedBackup for holding that name, creating no store", func() {
				So(os.RemoveAll(f.cfg.dbFile), ShouldBeNil)
				f.cfg.dbBkFile = filepath.Join(f.dir, "bad.tar")
				writeTarOf(f.cfg.dbBkFile, &tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o600})

				result := openRestoring(ctx, f.cfg)
				So(result.err, ShouldWrap, errNotSelfContainedBackup)
				So(result.err.Error(), ShouldEndWith, fmt.Sprintf("holds %q", name))
				So(f.cfg.dbFile, shouldNotExist)
				soNoRestoreLeftovers(f.cfg.dbFile)
			})
		}

		Convey("with no db file and no backup, an open creates an empty store, saying so", func() {
			So(os.RemoveAll(f.cfg.dbFile), ShouldBeNil)
			f.cfg.dbBkFile = filepath.Join(f.dir, "absent")

			result := openRestoring(ctx, f.cfg)
			soRestored(result, storeSnapshot{})
			So(result.msg, ShouldEqual, "created new empty db file "+f.cfg.dbFile)
		})
	})
}

// newRestoreFixture makes a restoreFixture in a new temporary directory.
func newRestoreFixture(ctx context.Context, t *testing.T) restoreFixture {
	t.Helper()

	dir := t.TempDir()
	f := restoreFixture{
		cfg: storeConfig{
			dbFile: filepath.Join(dir, "queue.db"), deployment: internal.Development,
		},
		dir:       dir,
		backupDir: filepath.Join(dir, "backup.dir"),
		backupTar: filepath.Join(dir, "backup.tar"),
	}

	s, err := openLogStoreLocked(ctx, f.cfg)
	So(err, ShouldBeNil)

	seedRestoreJobs(ctx, s, "backed up")
	So(s.checkpoint(), ShouldBeNil)

	f.backup = snapshotOf(s)
	So(f.backup.live, ShouldHaveLength, storeRestoreJobs-storeRestoreArchived)
	So(f.backup.complete, ShouldHaveLength, storeRestoreArchived)

	tarFile, err := os.Create(f.backupTar)
	So(err, ShouldBeNil)
	So(s.backup(tarFile), ShouldBeNil)
	So(tarFile.Close(), ShouldBeNil)
	So(s.close(ctx), ShouldBeNil)

	So(os.CopyFS(f.backupDir, os.DirFS(f.cfg.dbFile)), ShouldBeNil)

	s, err = openLogStoreLocked(ctx, f.cfg)
	So(err, ShouldBeNil)

	seedRestoreJobs(ctx, s, "after backup")
	So(snapshotOf(s), ShouldNotResemble, f.backup)
	So(s.close(ctx), ShouldBeNil)

	return f
}

// seedRestoreJobs adds storeRestoreJobs jobs whose Cmds start with prefix to
// s, archiving storeRestoreArchived of them.
func seedRestoreJobs(ctx context.Context, s store, prefix string) {
	jobs := make([]*Job, storeRestoreJobs)
	for i := range jobs {
		jobs[i] = testDBJob(fmt.Sprintf("echo %s %d", prefix, i), storeRestoreRepGroup)
	}

	_, err := s.storeNewJobsGuarded(ctx, jobs, false, nil)
	So(err, ShouldBeNil)
	So(archiveJobsInStore(s, jobs[:storeRestoreArchived]), ShouldBeNil)
}

// openRestoring opens the store cfg names, bounded, closing any store it gets
// when the Convey block ends.
func openRestoring(ctx context.Context, cfg storeConfig) storeOpenResult {
	result := openStoreBounded(ctx, cfg)

	Reset(func() { closeOpenResult(ctx, result) })

	return result
}

// soNoRestoreLeftovers asserts that neither ".restoring" nor ".corrupt" is
// beside dbFile.
func soNoRestoreLeftovers(dbFile string) {
	So(dbFile+storeRestoringSuffix, shouldNotExist)
	So(dbFile+storeCorruptSuffix, shouldNotExist)
}

// crashRestoreAt makes the nth restore hook call at point fail with
// errRestoreTestCrash until the Convey block ends.
func crashRestoreAt(point restorePoint, nth int) {
	calls := 0

	setRestoreHook(func(at restorePoint) error {
		if at != point {
			return nil
		}

		calls++
		if calls == nth {
			return errRestoreTestCrash
		}

		return nil
	})
}

// setRestoreHook makes fn logRestoreHook until the Convey block ends.
func setRestoreHook(fn func(at restorePoint) error) {
	Reset(func() { logRestoreHook.Store(nil) })

	logRestoreHook.Store(&fn)
}

// soNoCorruptFileRemains asserts that no file planted in a corrupt store as
// storeRestoreMarker remains anywhere under dir.
func soNoCorruptFileRemains(dir string) {
	var found []string

	So(filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err == nil && entry.Name() == storeRestoreMarker {
			found = append(found, path)
		}

		return err
	}), ShouldBeNil)
	So(found, ShouldBeEmpty)
}

// plantFile writes an empty file at path, making its directory if need be.
func plantFile(path string) {
	plantFileHolding(path, "")
}

// plantFileHolding writes content to a file at path, making its directory if
// need be.
func plantFileHolding(path, content string) {
	So(os.MkdirAll(filepath.Dir(path), dbUnreadableDirMode), ShouldBeNil)
	So(os.WriteFile(path, []byte(content), dbFilePermission), ShouldBeNil)
}

// damageCheckpointTrailers flips the last byte of every checkpoint in dir.
func damageCheckpointTrailers(dir string) {
	ckpts, err := filepath.Glob(filepath.Join(dir, "*"+checkpointFileExt))
	So(err, ShouldBeNil)
	So(ckpts, ShouldNotBeEmpty)

	for _, path := range ckpts {
		data, errr := os.ReadFile(path)
		So(errr, ShouldBeNil)

		data[len(data)-1] ^= 0xff
		So(os.WriteFile(path, data, dbFilePermission), ShouldBeNil)
	}
}

// reportFreeSpace makes freeSpace report free bytes until the Convey block
// ends.
func reportFreeSpace(free uint64) {
	hook := func(string) (uint64, error) { return free, nil } //nolint:unparam // the hook's type

	Reset(func() { storeFreeSpaceHook.Store(nil) })

	storeFreeSpaceHook.Store(&hook)
}

// writeGarbage writes storeRestoreGarbageSize seeded random bytes to path.
func writeGarbage(path string) {
	garbage := make([]byte, storeRestoreGarbageSize)

	_, err := rand.NewChaCha8([32]byte{storeRestoreGarbageSeed}).Read(garbage)
	So(err, ShouldBeNil)
	So(os.WriteFile(path, garbage, dbFilePermission), ShouldBeNil)
}

// writeTarOf writes a tar to path holding the members hdrs, in order, the
// content of each regular file being "wr-store 1\n".
func writeTarOf(path string, hdrs ...*tar.Header) {
	content := []byte(storeVersionPrefix + "1\n")

	out, err := os.Create(path)
	So(err, ShouldBeNil)

	tw := tar.NewWriter(out)

	for _, hdr := range hdrs {
		if hdr.Typeflag == tar.TypeReg {
			hdr.Size = int64(len(content))
		}

		So(tw.WriteHeader(hdr), ShouldBeNil)

		if hdr.Typeflag == tar.TypeReg {
			_, err = tw.Write(content)
			So(err, ShouldBeNil)
		}
	}

	So(tw.Close(), ShouldBeNil)
	So(out.Close(), ShouldBeNil)
}

func TestStoreOpenRestoreS3(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a production log store with no db file, and its backup directory's files in a fake S3 "+
		"bucket under the backup's key", t, func() {
		f := newRestoreFixture(ctx, t)
		So(os.RemoveAll(f.cfg.dbFile), ShouldBeNil)

		f.cfg.deployment = internal.Production
		f.cfg.dbBkFile = storeWipeS3Backup

		fake := withFakeS3Objects()
		keys := putStoreBackupObjects(fake, f.backupDir, storeRestoreProdKey)
		fake.put(storeRestoreDevKey+"/VERSION", storeRestoreProdKey+"x/VERSION")

		Convey("an open downloads every object under the key and opens the store", func() {
			result := openRestoring(ctx, f.cfg)
			soRestored(result, f.backup)
			So(result.msg, ShouldEqual, "recreated missing db file "+f.cfg.dbFile+" from s3 backup file "+
				storeRestoreProdKey)
			So(fake.downloaded(), ShouldResemble, keys)
			soNoRestoreLeftovers(f.cfg.dbFile)
		})

		Convey("with a corrupt store at the db file, an open restores it, naming the backup by its key as "+
			"develop's bbolt open did", func() {
			So(os.CopyFS(f.cfg.dbFile, os.DirFS(f.backupDir)), ShouldBeNil)
			f.corrupt()

			result := openRestoring(ctx, f.cfg)
			soRestored(result, f.backup)
			So(result.msg, ShouldStartWith, "recreated corrupt (?) db file "+f.cfg.dbFile+" from s3 backup file "+
				storeRestoreProdKey+" (error with original db file was: ")
		})

		Convey("with an old bbolt backup also as the object at the key itself, an open restores the store "+
			"backup under the key", func() {
			bolt, _ := boltRestoreBackup(t)
			putFileObject(fake, bolt, storeRestoreProdKey)

			result := openRestoring(ctx, f.cfg)
			soRestored(result, f.backup)
			So(fake.downloaded(), ShouldResemble, keys)
		})

		Convey("a development manager with forced backups downloads only the development key's objects", func() {
			devKeys := putStoreBackupObjects(fake, f.backupDir, storeRestoreDevKey)
			f.cfg.deployment = internal.Development
			f.cfg.forceBackups = true

			result := openRestoring(ctx, f.cfg)
			soRestored(result, f.backup)
			So(result.msg, ShouldEndWith, "from s3 backup file "+storeRestoreDevKey)
			So(fake.downloaded(), ShouldResemble, devKeys)
		})

		Convey("a development manager without forced backups does not reach S3, and creates an empty store",
			func() {
				f.cfg.deployment = internal.Development

				result := openRestoring(ctx, f.cfg)
				soRestored(result, storeSnapshot{})
				So(fake.openCount(), ShouldEqual, 0)
			})

		Convey("with an object under the key whose name leads out of it, an open fails with errNotABackup, "+
			"writing nothing outside .restoring", func() {
			fake.putData(storeRestoreProdKey+"/../escaped", []byte("escaped"))

			result := openRestoring(ctx, f.cfg)
			So(result.err, ShouldWrap, errNotABackup)
			So(filepath.Join(f.dir, "escaped"), shouldNotExist)
			So(f.cfg.dbFile, shouldNotExist)
			soNoRestoreLeftovers(f.cfg.dbFile)
		})

		for name, failure := range map[string]error{
			"fails part way":        errStoreWipeDelete,
			"finds the object gone": minio.ErrorResponse{Code: "NoSuchKey", StatusCode: http.StatusNotFound},
		} {
			Convey("when a download "+name+", the open fails, leaving nothing it downloaded", func() {
				fake.failDownloading(failure, keys[len(keys)-1])

				result := openRestoring(ctx, f.cfg)
				So(result.err, ShouldNotBeNil)
				So(f.cfg.dbFile, shouldNotExist)
				So(dirEntryNames(f.dir), ShouldResemble,
					[]string{filepath.Base(f.backupDir), filepath.Base(f.backupTar), "queue.db" + storeLockSuffix})
			})
		}
	})

	Convey("Given a production log store with no db file, and 8KiB that is neither a tar nor bbolt as the one "+
		"object at the backup's key in a fake S3 bucket, an open fails with errNotABackup naming the key, not "+
		"its deleted download", t, func() {
		cfg, _ := logStoreOpenConfig(t)
		cfg.deployment = internal.Production
		cfg.dbBkFile = storeWipeS3Backup

		fake := withFakeS3Objects()
		fake.putData(storeWipeS3ProdKey, bytes.Repeat([]byte("junk"), 2048))

		result := openRestoring(ctx, cfg)
		So(result.err, ShouldWrap, errNotABackup)
		So(result.err.Error(), ShouldEqual, errNotABackup.Error()+": "+storeWipeS3ProdKey)
		So(cfg.dbFile, shouldNotExist)
		soNoRestoreLeftovers(cfg.dbFile)
	})

	Convey("Given a production log store with no db file, and an old bbolt backup larger than the free space "+
		"as the one object at the backup's key in a fake S3 bucket, an open fails with errNotEnoughSpace naming "+
		"the key, not its deleted download", t, func() {
		cfg, dir := logStoreOpenConfig(t)
		cfg.deployment = internal.Production
		cfg.dbBkFile = storeWipeS3Backup

		bolt, _ := boltRestoreBackup(t)
		fake := withFakeS3Objects()
		putFileObject(fake, bolt, storeWipeS3ProdKey)

		info, err := os.Stat(bolt)
		So(err, ShouldBeNil)

		need := uint64(info.Size()) //nolint:gosec // a file size
		reportFreeSpace(need - 1)

		result := openRestoring(ctx, cfg)
		So(result.err, ShouldWrap, errNotEnoughSpace)
		So(result.err.Error(), ShouldEqual, fmt.Sprintf("%s: converting %s needs %d bytes free in %s, which has %d",
			errNotEnoughSpace, storeWipeS3ProdKey, need, dir, need-1))
		So(cfg.dbFile, shouldNotExist)
		soNoRestoreLeftovers(cfg.dbFile)
	})

	Convey("Given a production log store with no db file, and an old bbolt backup whose meta pages are both "+
		"damaged as the one object at the backup's key in a fake S3 bucket, an open fails naming the key, not "+
		"its deleted download", t, func() {
		cfg, _ := logStoreOpenConfig(t)
		cfg.deployment = internal.Production
		cfg.dbBkFile = storeWipeS3Backup

		bolt, _ := boltRestoreBackup(t)
		damaged := filepath.Join(t.TempDir(), "damaged.db")
		copyTestFile(bolt, damaged)
		damageBoltMetaPages(damaged)

		fake := withFakeS3Objects()
		putFileObject(fake, damaged, storeWipeS3ProdKey)

		result := openRestoring(ctx, cfg)
		So(result.err, ShouldNotBeNil)
		So(result.err.Error(), ShouldEqual, errConvertSourceRead.Error()+": "+storeWipeS3ProdKey+": checksum error")
		So(cfg.dbFile, shouldNotExist)
		soNoRestoreLeftovers(cfg.dbFile)
	})

	Convey("Given a production log store with no db file, and only a folder marker under the backup's key in "+
		"a fake S3 bucket, as an empty folder made for the backup leaves", t, func() {
		f := newRestoreFixture(ctx, t)
		So(os.RemoveAll(f.cfg.dbFile), ShouldBeNil)

		f.cfg.deployment = internal.Production
		f.cfg.dbBkFile = storeWipeS3Backup

		fake := withFakeS3Objects()
		fake.putData(storeRestoreProdKey+"/", nil)

		Convey("an open creates an empty store, downloading nothing", func() {
			result := openRestoring(ctx, f.cfg)
			soRestored(result, storeSnapshot{})
			So(result.msg, ShouldEqual, "created new empty db file "+f.cfg.dbFile)
			So(fake.downloaded(), ShouldBeEmpty)
		})

		Convey("when listing what is under the key fails, an open fails with that error rather than creating "+
			"an empty store", func() {
			fake.failListingUnder(errStoreWipeList, storeRestoreProdKey+"/")

			result := openRestoring(ctx, f.cfg)
			So(result.s, ShouldBeNil)
			So(result.err, ShouldWrap, errStoreWipeList)
			So(f.cfg.dbFile, shouldNotExist)
			soNoRestoreLeftovers(f.cfg.dbFile)
		})
	})

	Convey("Given a production log store with no db file, and an old bbolt backup as one object in a fake S3 "+
		"bucket at the backup's key", t, func() {
		f := newRestoreFixture(ctx, t)
		So(os.RemoveAll(f.cfg.dbFile), ShouldBeNil)

		f.cfg.deployment = internal.Production
		f.cfg.dbBkFile = storeWipeS3Backup

		backup, want := boltRestoreBackup(t)

		fake := withFakeS3Objects()
		putFileObject(fake, backup, storeRestoreProdKey)

		Convey("an open converts it into the store, keeping no download", func() {
			result := openRestoring(ctx, f.cfg)
			soRestored(result, want)
			So(result.msg, ShouldStartWith, "recreated missing db file")
			So(filepath.Join(f.cfg.dbFile, backupDownloadName), shouldNotExist)
			So(fake.downloaded(), ShouldResemble, []string{storeRestoreProdKey})
		})
	})
}

// putStoreBackupObjects puts every file of the store backup directory dir into
// fake as an object under key + "/", and returns their keys, sorted.
func putStoreBackupObjects(fake *fakeS3Objects, dir, key string) []string {
	var keys []string

	fsys := os.DirFS(dir)

	So(fs.WalkDir(fsys, ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}

		data, errr := fs.ReadFile(fsys, name)
		if errr != nil {
			return errr
		}

		keys = append(keys, key+"/"+name)
		fake.putData(keys[len(keys)-1], data)

		return nil
	}), ShouldBeNil)

	slices.Sort(keys)

	return keys
}

// putFileObject puts the file at path into fake as the object at key.
func putFileObject(fake *fakeS3Objects, path, key string) {
	data, err := os.ReadFile(path)
	So(err, ShouldBeNil)

	fake.putData(key, data)
}

func TestStoreOpenRestoreBoltDBFile(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a log store's backup directory and a bbolt backup", t, func() {
		f := newRestoreFixture(ctx, t)
		So(os.RemoveAll(f.cfg.dbFile), ShouldBeNil)

		boltBackup, boltWant := boltRestoreBackup(t)

		soRestoredWithoutConverting := func(want storeSnapshot) {
			result := openRestoring(ctx, f.cfg)
			soRestored(result, want)
			So(result.msg, ShouldStartWith, "recreated corrupt (?) db file")

			for _, path := range []string{f.cfg.dbFile + storeConvertingSuffix, f.cfg.dbFile + storeBoltPreInfix + "dev"} {
				So(path, shouldNotExist)
			}

			closeOpenResult(ctx, result)

			again := openRestoring(ctx, f.cfg)
			soRestored(again, want)
			So(again.msg, ShouldBeBlank)
			So(again.s.upgradedOnOpen(), ShouldBeFalse)
		}

		for what, tc := range map[string]struct {
			fail  func()
			cause string
		}{
			"measuring the free space on the db file's filesystem": {
				fail: failFreeSpace, cause: "measuring free space in " + f.dir,
			},
			"finding the backup's size": {fail: failBoltSizeStat, cause: boltSizeStatCause},
		} {
			Convey("and no db file, when "+what+" fails with EIO, an open fails with ErrDBUnreadable naming the "+
				"backup and what failed, creating nothing and leaving the backup as it was", func() {
				f.cfg.dbBkFile = boltBackup
				before := sha256Of(boltBackup)

				tc.fail()

				result := openRestoring(ctx, f.cfg)
				So(result.err, ShouldWrap, ErrDBUnreadable)
				So(result.err, ShouldWrap, syscall.EIO)
				So(errors.Is(result.err, errStoreCorrupt), ShouldBeFalse)
				So(result.err.Error(), ShouldEqual, fmt.Sprintf("%s %s (%s: %s); it has been left untouched, so "+
					"resolve the reported problem and start wr again", ErrDBUnreadable, boltBackup, tc.cause,
					syscall.EIO))
				So(f.cfg.dbFile, shouldNotExist)
				soNoRestoreLeftovers(f.cfg.dbFile)
				So(sha256Of(boltBackup), ShouldEqual, before)
			})
		}

		Convey("and no db file, a bbolt backup cut short of its meta's high-water mark is refused naming the "+
			"backup, without crashing, restoring nothing", func() {
			So(runConvertFaultChild(t, convertFaultTruncatedBackup), ShouldBeEmpty)
		})

		Convey("and no db file, when a read of a page of the bbolt backup faults, as paging in a page it holds "+
			"fails with EIO over NFS, an open fails with ErrDBUnreadable naming the backup, restoring nothing, and "+
			"the next open restores it", func() {
			f.cfg.dbBkFile = boltBackup
			before := sha256Of(boltBackup)

			setConvertHook(func(at convertPoint) error {
				if at == convertAtCounted {
					panic(fakePageFaultError{})
				}

				return nil
			})

			result := openRestoring(ctx, f.cfg)
			So(result.s, ShouldBeNil)
			So(result.err, ShouldWrap, ErrDBUnreadable)
			So(result.err, ShouldWrap, errConvertSourceRead)
			So(result.err, ShouldWrap, errBoltPageFault)
			So(errors.Is(result.err, errConvertPanicked), ShouldBeFalse)
			So(errors.Is(result.err, errStoreCorrupt), ShouldBeFalse)
			So(result.err.Error(), ShouldStartWith, ErrDBUnreadable.Error()+" "+boltBackup+" (")
			So(f.cfg.dbFile, shouldNotExist)
			soNoRestoreLeftovers(f.cfg.dbFile)
			So(sha256Of(boltBackup), ShouldEqual, before)

			logConvertHook.Store(nil)

			again := openRestoring(ctx, f.cfg)
			soRestored(again, boltWant)
			So(again.msg, ShouldEqual, "recreated missing db file "+f.cfg.dbFile+" from backup file "+boltBackup)
		})

		Convey("with a bbolt db file whose meta page checksums are both damaged", func() {
			writeProgressFixture(f.cfg.dbFile)
			damageBoltMetaPages(f.cfg.dbFile)

			Convey("an open restores the bbolt backup", func() {
				f.cfg.dbBkFile = boltBackup

				soRestoredWithoutConverting(boltWant)
			})

			Convey("an open restores the backup directory", func() {
				f.cfg.dbBkFile = f.backupDir

				soRestoredWithoutConverting(f.backup)
			})
		})

		Convey("with a bbolt db file whose meta pages are valid but a branch page is zeroed, an open restores "+
			"the backup directory", func() {
			writeProgressFixture(f.cfg.dbFile)
			zeroBoltBranchPage(f.cfg.dbFile)

			f.cfg.dbBkFile = f.backupDir

			soRestoredWithoutConverting(f.backup)
		})

		Convey("with a bbolt db file whose first meta page is zeroed, which bbolt still opens, an open converts "+
			"it rather than restoring over it", func() {
			copyTestFile(boltBackup, f.cfg.dbFile)

			db, err := os.OpenFile(f.cfg.dbFile, os.O_RDWR, 0)
			So(err, ShouldBeNil)
			_, err = db.WriteAt(make([]byte, os.Getpagesize()), 0)
			So(err, ShouldBeNil)
			So(db.Close(), ShouldBeNil)

			f.cfg.dbBkFile = f.backupDir

			result := openRestoring(ctx, f.cfg)
			soRestored(result, boltWant)
			So(result.msg, ShouldBeBlank)
			So(f.cfg.dbFile+storeBoltPreInfix+"dev", shouldExist)
		})

		Convey("with a bbolt db file that is not corrupt but cannot be converted, an open fails, restoring "+
			"nothing", func() {
			copyTestFile(boltBackup, f.cfg.dbFile)
			putBoltValue(f.cfg.dbFile, bucketJobsLive, convertNeverKey, []byte("not a job"))

			f.cfg.dbBkFile = f.backupDir
			before := sha256Of(f.cfg.dbFile)

			result := openRestoring(ctx, f.cfg)
			So(result.err, ShouldWrap, errBoltUnconvertible)
			So(sha256Of(f.cfg.dbFile), ShouldEqual, before)
			soNoRestoreLeftovers(f.cfg.dbFile)
		})

		Convey("with an interrupted conversion whose SOURCE names no pre name, an open fails, restoring "+
			"nothing", func() {
			copyTestFile(boltBackup, f.cfg.dbFile)

			converting := f.cfg.dbFile + storeConvertingSuffix
			So(os.Mkdir(converting, logStoreDirPerm), ShouldBeNil)
			So(os.WriteFile(filepath.Join(converting, storeConvertSourceFile), []byte("../elsewhere"),
				dbFilePermission), ShouldBeNil)

			f.cfg.dbBkFile = f.backupDir
			before := sha256Of(f.cfg.dbFile)

			result := openRestoring(ctx, f.cfg)
			So(result.err, ShouldWrap, errBadConvertSource)
			So(sha256Of(f.cfg.dbFile), ShouldEqual, before)
			soNoRestoreLeftovers(f.cfg.dbFile)
		})

		Convey("with a conversion that fails after setting the bbolt file aside, an open fails, restoring "+
			"nothing though no db file is left, and the next open finishes the conversion", func() {
			copyTestFile(boltBackup, f.cfg.dbFile)
			f.cfg.dbBkFile = f.backupDir

			crashConvertAt(convertAtRenamed, 1)

			result := openRestoring(ctx, f.cfg)
			So(result.err, ShouldWrap, errConvertTestCrash)
			So(f.cfg.dbFile, shouldNotExist)
			soNoRestoreLeftovers(f.cfg.dbFile)

			logConvertHook.Store(nil)

			again := openRestoring(ctx, f.cfg)
			soRestored(again, boltWant)
			So(again.msg, ShouldBeBlank)
		})

		conveyUnlessRoot("with a corrupt bbolt db file whose abandoned conversion cannot be removed, an open "+
			"fails without claiming corruption, restoring nothing and keeping SOURCE", func() {
			writeProgressFixture(f.cfg.dbFile)
			zeroBoltBranchPage(f.cfg.dbFile)

			damaged := sha256Of(f.cfg.dbFile)
			converting := f.cfg.dbFile + storeConvertingSuffix

			Reset(func() {
				if _, err := os.Stat(converting); err == nil {
					So(os.Chmod(converting, logStoreDirPerm), ShouldBeNil)
				}
			})

			setConvertHook(func(at convertPoint) error {
				if at == convertAtRestored {
					return os.Chmod(converting, storeOpenUnwritableDirMode)
				}

				return nil
			})

			f.cfg.dbBkFile = f.backupDir

			result := openRestoring(ctx, f.cfg)
			So(result.err, ShouldWrap, fs.ErrPermission)
			So(errors.Is(result.err, errStoreCorrupt), ShouldBeFalse)
			So(sha256Of(f.cfg.dbFile), ShouldEqual, damaged)
			So(filepath.Join(converting, storeConvertSourceFile), shouldExist)
			soNoRestoreLeftovers(f.cfg.dbFile)

			Convey("and once it can be removed, the next open restores the backup", func() {
				logConvertHook.Store(nil)
				So(os.Chmod(converting, logStoreDirPerm), ShouldBeNil)

				soRestoredWithoutConverting(f.backup)
			})
		})

		Convey("with a db file that cannot be read, an open fails with ErrDBUnreadable, restoring nothing", func() {
			So(os.Symlink("/proc/self/mem", f.cfg.dbFile), ShouldBeNil)

			f.cfg.dbBkFile = f.backupDir

			result := openRestoring(ctx, f.cfg)
			So(result.err, ShouldWrap, ErrDBUnreadable)

			target, err := os.Readlink(f.cfg.dbFile)
			So(err, ShouldBeNil)
			So(target, ShouldEqual, "/proc/self/mem")
			soNoRestoreLeftovers(f.cfg.dbFile)
		})
	})
}

func TestStoreOpenSymlinkedDBFile(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a db file that is a symbolic link to a path in another directory with nothing at it", t, func() {
		cfg, dir := logStoreOpenConfig(t)
		target := filepath.Join(t.TempDir(), "target.db")
		So(os.Symlink(target, cfg.dbFile), ShouldBeNil)

		Convey("an open creates the store at the target, leaving the link, and a reopen opens it there", func() {
			s, job := seededLogStore(ctx, cfg)
			So(s.close(ctx), ShouldBeNil)

			soLinkTo(cfg.dbFile, target)
			So(filepath.Join(target, storeVersionFile), shouldExist)
			So(besideDBFile(cfg.dbFile), ShouldResemble,
				[]string{filepath.Base(cfg.dbFile), filepath.Base(cfg.dbFile) + storeLockSuffix})
			So(besideDBFile(target), ShouldResemble, []string{filepath.Base(target)})

			reopened, err := openLogStoreLocked(ctx, cfg)
			So(err, ShouldBeNil)

			defer func() { So(reopened.close(ctx), ShouldBeNil) }()

			soLogStoreHolds(reopened, job)
			So(dir, ShouldNotEqual, filepath.Dir(target))
		})

		conveyUnlessRoot("with the target's directory unsearchable, an open fails with ErrDBUnreadable naming "+
			"the db file as configured", func() {
			targetDir := filepath.Dir(target)

			So(os.Chmod(targetDir, 0), ShouldBeNil)
			Reset(func() { So(os.Chmod(targetDir, dbUnreadableDirMode), ShouldBeNil) })

			_, _, err := openStore(ctx, cfg)
			So(err, ShouldWrap, ErrDBUnreadable)
			So(err.Error(), ShouldStartWith, ErrDBUnreadable.Error()+" "+cfg.dbFile+" (")
		})

		conveyUnlessRoot("with a store at the target that cannot be read, an open fails with ErrDBUnreadable "+
			"naming the db file as configured", func() {
			s, _ := seededLogStore(ctx, cfg)
			So(s.close(ctx), ShouldBeNil)

			So(os.Chmod(target, 0), ShouldBeNil)
			Reset(func() { So(os.Chmod(target, logStoreDirPerm), ShouldBeNil) })

			_, _, err := openStore(ctx, cfg)
			So(err, ShouldWrap, ErrDBUnreadable)
			So(err.Error(), ShouldStartWith, ErrDBUnreadable.Error()+" "+cfg.dbFile+" (")
		})

		Convey("an open names the db file as configured, not the target, in its message and its log", func() {
			logs := clog.ToBufferAtLevel("warn")

			defer clog.ToDefault()

			result := openRestoring(ctx, cfg)
			So(result.err, ShouldBeNil)
			So(result.msg, ShouldEqual, "created new empty db file "+cfg.dbFile)
			So(logs.String(), ShouldContainSubstring, `msg="recovering: opened database" db=`+cfg.dbFile+" ")
		})

		Convey("with an empty regular file at the target and no backup, an open creates the store at the target "+
			"in place of the file, keeping the link", func() {
			plantFile(target)

			result := openRestoring(ctx, cfg)
			soRestored(result, storeSnapshot{})
			So(result.msg, ShouldEqual, "created new empty db file "+cfg.dbFile)
			soLinkTo(cfg.dbFile, target)
			So(filepath.Join(target, storeVersionFile), shouldExist)
		})

		Convey("with an empty regular file at the target and a self-contained backup at .sync beside it, an open "+
			"puts the .sync file back in place of the empty one and restores it at the target, keeping the link",
			func() {
				plantFile(target)

				other, _ := logStoreOpenConfig(t)
				remote, job := seededLogStore(ctx, other)
				synced := target + SyncedDBSuffix
				syncedFile, err := os.Create(synced)
				So(err, ShouldBeNil)
				So(remote.backup(syncedFile), ShouldBeNil)
				So(syncedFile.Close(), ShouldBeNil)
				So(remote.close(ctx), ShouldBeNil)

				result := openRestoring(ctx, cfg)
				So(result.err, ShouldBeNil)
				So(result.msg, ShouldEqual, "restored db directory "+cfg.dbFile+" from self-contained backup file")
				restored, ok := result.s.(*logStore)
				So(ok, ShouldBeTrue)
				soLogStoreHolds(restored, job)
				soLinkTo(cfg.dbFile, target)
				So(filepath.Join(target, storeVersionFile), shouldExist)
				So(synced, shouldNotExist)
			})

		Convey("with an empty regular file at the target that is written to after the open finds it empty, the "+
			"open fails naming the db file as configured, leaving what was written", func() {
			plantFile(target)
			setRestoreHook(func(at restorePoint) error {
				if at != restoreAtEmptyDBFile {
					return nil
				}

				return os.WriteFile(target, []byte("written"), dbFilePermission)
			})

			result := openRestoring(ctx, cfg)
			So(result.err, ShouldWrap, errDBFileChanged)
			So(result.err.Error(), ShouldEqual, errDBFileChanged.Error()+": "+cfg.dbFile+" was an empty file, "+
				"so held no store, but was changed by something other than wr before wr replaced it with a store; "+
				"it has been left untouched; stop what else writes to it, and start wr again")

			content, err := os.ReadFile(target)
			So(err, ShouldBeNil)
			So(string(content), ShouldEqual, "written")
			soLinkTo(cfg.dbFile, target)
		})

		Convey("with an empty regular file at the target that is replaced by a named pipe after the open finds "+
			"it empty, the open fails, leaving the pipe", func() {
			plantFile(target)
			setRestoreHook(func(at restorePoint) error {
				if at != restoreAtEmptyDBFile {
					return nil
				}

				return errors.Join(os.Remove(target), syscall.Mkfifo(target, dbFilePermission))
			})

			result := openRestoring(ctx, cfg)
			So(result.err, ShouldWrap, errDBFileChanged)

			info, err := os.Lstat(target)
			So(err, ShouldBeNil)
			So(info.Mode().Type(), ShouldEqual, fs.ModeNamedPipe)
		})

		Convey("with an empty regular file at the target that is replaced by a symbolic link to another empty "+
			"file after the open finds it empty, the open fails, leaving the link", func() {
			plantFile(target)

			other := target + ".other"
			plantFile(other)
			setRestoreHook(func(at restorePoint) error {
				if at != restoreAtEmptyDBFile {
					return nil
				}

				return errors.Join(os.Remove(target), os.Symlink(other, target))
			})

			result := openRestoring(ctx, cfg)
			So(result.err, ShouldWrap, errDBFileChanged)
			soLinkTo(target, other)
		})

		conveyUnlessRoot("with an empty regular file at the target whose directory becomes unsearchable after "+
			"the open finds it empty, the open fails with ErrDBUnreadable naming the db file as configured, "+
			"leaving the file", func() {
			plantFile(target)

			targetDir := filepath.Dir(target)

			Reset(func() { So(os.Chmod(targetDir, dbUnreadableDirMode), ShouldBeNil) })
			setRestoreHook(func(at restorePoint) error {
				if at != restoreAtEmptyDBFile {
					return nil
				}

				return os.Chmod(targetDir, 0)
			})

			result := openRestoring(ctx, cfg)
			So(result.err, ShouldWrap, ErrDBUnreadable)
			So(result.err.Error(), ShouldStartWith, ErrDBUnreadable.Error()+" "+cfg.dbFile+" (")
			So(os.Chmod(targetDir, dbUnreadableDirMode), ShouldBeNil)

			info, err := os.Lstat(target)
			So(err, ShouldBeNil)
			So(info.Mode().IsRegular(), ShouldBeTrue)
			So(info.Size(), ShouldEqual, 0)
		})

		Convey("with jobs stored at the target, a development open that wipes empties the store at the target, "+
			"keeping the link", func() {
			s, _ := seededLogStore(ctx, cfg)
			So(s.close(ctx), ShouldBeNil)

			cfg.wipeDevDB = true
			result := openRestoring(ctx, cfg)
			So(result.err, ShouldBeNil)
			soStoreHoldsNoJobs(result.s)
			So(result.msg, ShouldEqual, "created new empty db file "+cfg.dbFile)
			soLinkTo(cfg.dbFile, target)
			So(filepath.Join(target, storeVersionFile), shouldExist)
		})

		conveyUnlessRoot("with the target's directory unlistable, a development open that wipes fails naming "+
			"the db file as configured", func() {
			So(os.WriteFile(target+storeWipeBoltPre, []byte("bbolt"), dbFilePermission), ShouldBeNil)

			targetDir := filepath.Dir(target)

			Reset(func() { So(os.Chmod(targetDir, dbUnreadableDirMode), ShouldBeNil) })

			So(os.Chmod(targetDir, storeWipeUnlistableDirMode), ShouldBeNil)

			cfg.wipeDevDB = true
			_, _, err := openStore(ctx, cfg)
			So(err, ShouldWrap, fs.ErrPermission)
			So(err.Error(), ShouldStartWith, "wipe development db "+cfg.dbFile+": ")
		})

		Convey("with an old bbolt backup, an open restores it at the target, reporting the conversion's "+
			"progress beside the db file as configured", func() {
			backup, want := boltRestoreBackup(t)
			cfg.dbBkFile = backup

			var (
				status  internal.DBUpgradeStatus
				errRead error
			)

			setConvertHook(func(at convertPoint) error {
				if at == convertAtJob {
					status, _, errRead = internal.ReadDBUpgradeStatus(cfg.dbFile)
				}

				return nil
			})

			result := openRestoring(ctx, cfg)
			soRestored(result, want)
			So(result.msg, ShouldStartWith, "recreated missing db file "+cfg.dbFile+" from backup file ")
			soLinkTo(cfg.dbFile, target)
			So(errRead, ShouldBeNil)
			So(status.State, ShouldEqual, internal.DBUpgradeConvertState)
			So(internal.DBUpgradeStatusPath(cfg.dbFile), shouldNotExist)
			So(internal.DBUpgradeStatusPath(target), shouldNotExist)
		})
	})

	Convey("Given a db file that is a relative symbolic link, through another, to a bbolt database", t, func() {
		cfg, dir := logStoreOpenConfig(t)
		targetDir := filepath.Join(dir, "elsewhere")
		So(os.Mkdir(targetDir, logStoreDirPerm), ShouldBeNil)

		target := filepath.Join(targetDir, convertDBName)
		f := writeConvertFixture(target)
		original := sha256Of(target)
		fromBolt := boltAnswers()

		So(os.Symlink(filepath.Join("elsewhere", convertDBName), filepath.Join(dir, "middle.db")), ShouldBeNil)
		So(os.Symlink("middle.db", cfg.dbFile), ShouldBeNil)

		Convey("an open converts it at the target, keeping the bbolt file beside it, and leaves the links", func() {
			s, _, err := openStore(ctx, cfg)
			So(err, ShouldBeNil)
			So(convertAnswers(ctx, s, f), ShouldResemble, fromBolt)
			So(s.close(ctx), ShouldBeNil)

			soLinkTo(cfg.dbFile, "middle.db")
			soLinkTo(filepath.Join(dir, "middle.db"), filepath.Join("elsewhere", convertDBName))
			So(sha256Of(target+convertPreSuffix), ShouldEqual, original)
			So(besideDBFile(target), ShouldResemble, []string{convertDBName, convertPreName})
			soConvertedToSegments(target+convertPreSuffix, target)
		})

		Convey("an open reports the conversion's progress beside the db file as configured, where "+
			"`wr manager start` and `wr manager status` read it", func() {
			var (
				status  internal.DBUpgradeStatus
				errRead error
			)

			setConvertHook(func(at convertPoint) error {
				if at == convertAtBuilt {
					status, _, errRead = internal.ReadDBUpgradeStatus(cfg.dbFile)
				}

				return nil
			})

			s, _, err := openStore(ctx, cfg)
			So(err, ShouldBeNil)
			So(s.close(ctx), ShouldBeNil)
			So(errRead, ShouldBeNil)
			So(status.State, ShouldEqual, internal.DBUpgradeConvertState)
			So(internal.DBUpgradeStatusPath(cfg.dbFile), shouldNotExist)
		})
	})

	Convey("Given a db file that is a symbolic link to a corrupt log store, and a backup directory", t, func() {
		f := newRestoreFixture(ctx, t)
		f.corrupt()

		target := f.cfg.dbFile
		f.cfg.dbFile = filepath.Join(f.dir, "link.db")
		f.cfg.dbBkFile = f.backupDir
		So(os.Symlink(target, f.cfg.dbFile), ShouldBeNil)

		Convey("an open restores the backup at the target, leaving the link", func() {
			result := openRestoring(ctx, f.cfg)
			soRestored(result, f.backup)
			So(result.msg, ShouldStartWith, "recreated corrupt (?) db file "+f.cfg.dbFile+" from backup directory ")
			soLinkTo(f.cfg.dbFile, target)
			So(filepath.Join(target, storeRestoreMarker), shouldNotExist)
			soNoRestoreLeftovers(target)
		})
	})

	Convey("Given a db file that is a symbolic link to a self-contained backup file", t, func() {
		f := newRestoreFixture(ctx, t)
		target := filepath.Join(f.dir, "self-contained.db")
		So(os.Rename(f.backupTar, target), ShouldBeNil)

		link := filepath.Join(f.dir, "link.db")
		So(os.Symlink(target, link), ShouldBeNil)
		f.cfg.dbFile = link

		Convey("an open restores it into a store directory at the target, naming the link", func() {
			result := openRestoring(ctx, f.cfg)
			soRestored(result, f.backup)
			So(result.msg, ShouldEqual, "restored db directory "+link+" from self-contained backup file")
			soLinkTo(link, target)
			So(filepath.Join(target, storeVersionFile), shouldExist)
		})
	})

	Convey("Given a db file that is a symbolic link to a file that is not a store, with no backup", t, func() {
		cfg, dir := logStoreOpenConfig(t)
		target := filepath.Join(dir, "unrecognised.db")
		So(os.WriteFile(target, []byte("not a store"), dbFilePermission), ShouldBeNil)
		So(os.Symlink(target, cfg.dbFile), ShouldBeNil)

		Convey("an open fails, naming the link", func() {
			result := openRestoring(ctx, cfg)
			So(result.err, ShouldWrap, errStoreCorrupt)
			So(result.err.Error(), ShouldContainSubstring, cfg.dbFile+" is not a store directory")
		})
	})

	Convey("Given a db file that is a relative symbolic link to a path in a directory that does not exist", t,
		func() {
			cfg, dir := logStoreOpenConfig(t)
			So(os.Symlink("absent/target.db", cfg.dbFile), ShouldBeNil)

			Convey("ResolveDBFile gives that path", func() {
				resolved, err := ResolveDBFile(cfg.dbFile)
				So(err, ShouldBeNil)
				So(resolved, ShouldEqual, filepath.Join(dir, "absent", "target.db"))
			})

			Convey("an open fails with ENOENT, naming the link, and creates nothing, as bbolt's did", func() {
				soOpenFailsCreatingNothing(ctx, t, cfg, dir, filepath.Join(dir, "absent"), "mkdir "+cfg.dbFile+": ")
			})
		})

	Convey("Given a db file that is a relative symbolic link to sub/../wrdb/, with sub an existing directory and "+
		"nothing at wrdb", t, func() {
		cfg, dir := logStoreOpenConfig(t)
		So(os.Mkdir(filepath.Join(dir, "sub"), logStoreDirPerm), ShouldBeNil)
		So(os.Symlink("sub/../wrdb/", cfg.dbFile), ShouldBeNil)

		reached := filepath.Join(dir, "wrdb")

		Convey("ResolveDBFile gives the path the kernel reaches, as for sub/wrdb/", func() {
			resolved, err := ResolveDBFile(cfg.dbFile)
			So(err, ShouldBeNil)
			So(resolved, ShouldEqual, reached)
		})

		Convey("an open makes the store there, leaving the link", func() {
			result := openRestoring(ctx, cfg)
			So(result.err, ShouldBeNil)
			So(filepath.Join(reached, storeVersionFile), shouldExist)
			soLinkTo(cfg.dbFile, "sub/../wrdb/")
		})
	})

	for name, tc := range map[string]struct {
		target string
		absent []string
	}{
		"missing/../other, with other an existing directory": {
			target: "missing/../other",
			absent: []string{filepath.Join("other", storeVersionFile)},
		},
		"nothere/../shared/q.db, with shared an existing directory": {
			target: "nothere/../shared/q.db",
			absent: []string{filepath.Join("shared", "q.db")},
		},
		"l/nothere/../../shared/q.db, with l a link to real/sub and shared an existing directory": {
			target: "l/nothere/../../shared/q.db",
			absent: []string{filepath.Join("shared", "q.db"), filepath.Join("real", "shared")},
		},
		"missing/.., whose last element goes up through it": {
			target: "missing/..",
			absent: []string{storeVersionFile},
		},
	} {
		Convey("Given a db file that is a relative symbolic link to "+name+", so a \"..\" through a "+
			"directory that does not exist", t, func() {
			cfg, dir := logStoreOpenConfig(t)
			So(os.MkdirAll(filepath.Join(dir, "real", "sub"), logStoreDirPerm), ShouldBeNil)
			So(os.Symlink(filepath.Join(dir, "real", "sub"), filepath.Join(dir, "l")), ShouldBeNil)
			So(os.Mkdir(filepath.Join(dir, "other"), logStoreDirPerm), ShouldBeNil)
			So(os.Mkdir(filepath.Join(dir, "shared"), logStoreDirPerm), ShouldBeNil)
			So(os.Symlink(tc.target, cfg.dbFile), ShouldBeNil)

			opening := "open " + cfg.dbFile + ": " + syscall.ENOENT.Error()

			Convey("ResolveDBFile fails with ENOENT naming the db file as configured, as the kernel's "+
				"lookup does", func() {
				_, err := ResolveDBFile(cfg.dbFile)
				So(err, ShouldWrap, syscall.ENOENT)
				So(err.Error(), ShouldEqual, opening)
			})

			Convey("an open fails with ENOENT, naming the link, and creates nothing, as bbolt's did", func() {
				soOpenFailsCreatingNothing(ctx, t, cfg, dir, filepath.Join(dir, tc.absent[0]), opening)

				for _, absent := range tc.absent[1:] {
					So(filepath.Join(dir, absent), shouldNotExist)
				}

				So(dirNames(t, filepath.Join(dir, "other")), ShouldBeEmpty)
				So(dirNames(t, filepath.Join(dir, "shared")), ShouldBeEmpty)
				So(dirNames(t, filepath.Join(dir, "real", "sub")), ShouldBeEmpty)
				soLinkTo(cfg.dbFile, tc.target)
			})

			if lexical := filepath.Join(dir, tc.target); lexical != dir {
				Convey("PutBackSetAsideDB, as a cloud deploy calls it, does nothing, leaving a .corrupt beside the "+
					"path the link's target cleans to", func() {
					So(os.MkdirAll(lexical+storeCorruptSuffix, logStoreDirPerm), ShouldBeNil)

					So(PutBackSetAsideDB(ctx, cfg.dbFile), ShouldBeNil)
					So(lexical+storeCorruptSuffix, shouldExist)
					So(filepath.Join(lexical, storeVersionFile), shouldNotExist)
					soLinkTo(cfg.dbFile, tc.target)
				})
			}
		})
	}

	Convey("Given a db file that is a symbolic link to a path two directories below one that does not exist, "+
		"as a typo in the link's target makes", t, func() {
		cfg, dir := logStoreOpenConfig(t)
		outside := t.TempDir()
		target := filepath.Join(outside, "missing", "sub", "queue.db")
		So(os.Symlink(target, cfg.dbFile), ShouldBeNil)

		Convey("an open fails with ENOENT, naming the link, and creates nothing, as bbolt's did", func() {
			soOpenFailsCreatingNothing(ctx, t, cfg, dir, target, "mkdir "+cfg.dbFile+": ")
			So(filepath.Join(outside, "missing"), shouldNotExist)
		})

		Convey("with a backup directory holding a store, an open fails, naming the restore's directory beside "+
			"the target, as an error names a leftover beside it, and creates nothing", func() {
			closedLogStoreWithBackup(ctx, storeConfig{dbFile: filepath.Join(outside, "seed.db"),
				dbBkFile: cfg.dbBkFile, deployment: internal.Development})
			So(os.RemoveAll(filepath.Join(outside, "seed.db")), ShouldBeNil)
			So(os.Remove(filepath.Join(outside, "seed.db"+storeLockSuffix)), ShouldBeNil)

			soOpenFailsCreatingNothing(ctx, t, cfg, dir, target, "mkdir "+target+storeRestoringSuffix+": ")
			So(filepath.Join(outside, "missing"), shouldNotExist)
		})
	})

	Convey("Given a db file in a directory that does not exist", t, func() {
		cfg, dir := logStoreOpenConfig(t)
		cfg.dbFile = filepath.Join(dir, "missing", "queue.db")

		Convey("an open fails with ENOENT, naming the db file, and creates nothing, as bbolt's did", func() {
			soOpenFailsCreatingNothing(ctx, t, cfg, dir, filepath.Join(dir, "missing"),
				"open "+cfg.dbFile+storeLockSuffix+": ")
		})
	})

	Convey("Given a db file that is the first of a chain of 40 symbolic links, as many as Linux follows, to a "+
		"path with nothing at it", t, func() {
		cfg, dir := logStoreOpenConfig(t)
		target := filepath.Join(t.TempDir(), "target.db")
		linkChain(cfg.dbFile, dir, storeMaxLinks, target)

		Convey("an open creates the store at the target", func() {
			s, _ := seededLogStore(ctx, cfg)
			So(s.close(ctx), ShouldBeNil)
			So(filepath.Join(target, storeVersionFile), shouldExist)
		})

		Convey("with one more link in the chain, an open fails with ELOOP", func() {
			longer := filepath.Join(dir, "longer.db")
			So(os.Symlink(cfg.dbFile, longer), ShouldBeNil)

			cfg.dbFile = longer
			_, _, err := openStore(ctx, cfg)
			So(err, ShouldWrap, syscall.ELOOP)
			So(target, shouldNotExist)
		})
	})

	Convey("Given a db file that is a relative symbolic link whose target goes up out of a symbolically linked "+
		"directory", t, func() {
		cfg, dir := logStoreOpenConfig(t)
		realDir := t.TempDir()
		So(os.Mkdir(filepath.Join(realDir, "inner"), logStoreDirPerm), ShouldBeNil)
		So(os.Symlink(filepath.Join(realDir, "inner"), filepath.Join(dir, "sub")), ShouldBeNil)
		So(os.Symlink("sub/../target.db", cfg.dbFile), ShouldBeNil) // not cleaned, as Join would

		Convey("an open creates the store where the link leads, as the kernel resolves it, beside the "+
			"linked directory's target rather than the link", func() {
			s, _ := seededLogStore(ctx, cfg)
			So(s.close(ctx), ShouldBeNil)
			So(filepath.Join(realDir, "target.db", storeVersionFile), shouldExist)
			So(filepath.Join(dir, "target.db"), shouldNotExist)
		})
	})

	Convey("Given a db file that is a symbolic link to itself, an open fails with ELOOP, changing nothing and "+
		"leaving the store unlocked, so the next open, once the link is gone, takes the lock at once", t,
		func() {
			shortenDBOpenTimeout()

			cfg, _ := logStoreOpenConfig(t)
			So(os.Symlink(filepath.Base(cfg.dbFile), cfg.dbFile), ShouldBeNil)

			_, _, err := openStore(ctx, cfg)
			So(err, ShouldWrap, syscall.ELOOP)
			soLinkTo(cfg.dbFile, filepath.Base(cfg.dbFile))
			So(besideDBFile(cfg.dbFile), ShouldResemble,
				[]string{filepath.Base(cfg.dbFile), filepath.Base(cfg.dbFile) + storeLockSuffix})

			So(os.Remove(cfg.dbFile), ShouldBeNil)

			s, _, err := openStore(ctx, cfg)
			So(err, ShouldBeNil)
			So(s.close(ctx), ShouldBeNil)
		})

	Convey("Given a db file that is a symbolic link to a named pipe, an open fails naming the db file as "+
		"configured, not the pipe, leaving the pipe as it was", t, func() {
		cfg, _ := logStoreOpenConfig(t)
		target := filepath.Join(t.TempDir(), "pipe.db")
		So(syscall.Mkfifo(target, dbFilePermission), ShouldBeNil)
		So(os.Symlink(target, cfg.dbFile), ShouldBeNil)

		_, _, err := openStore(ctx, cfg)
		So(err, ShouldWrap, errNotStoreOrFile)
		So(err.Error(), ShouldEqual, errNotStoreOrFile.Error()+": "+cfg.dbFile+" is neither a directory nor a "+
			"regular file; it has been left untouched; move "+cfg.dbFile+" aside or configure another "+
			"managerdbfile, and start wr again")

		soLinkTo(cfg.dbFile, target)

		info, err := os.Lstat(target)
		So(err, ShouldBeNil)
		So(info.Mode().Type(), ShouldEqual, fs.ModeNamedPipe)
	})
}

// soLinkTo asserts that path is a symbolic link naming target.
func soLinkTo(path, target string) {
	got, err := os.Readlink(path)
	So(err, ShouldBeNil)
	So(got, ShouldEqual, target)
}

// linkChain makes first a symbolic link to a link in dir, and so on, n links
// in all, the last naming target.
func linkChain(first, dir string, n int, target string) {
	next := target

	for i := n - 1; i > 0; i-- {
		link := filepath.Join(dir, fmt.Sprintf("chain%d.db", i))
		So(os.Symlink(next, link), ShouldBeNil)

		next = link
	}

	So(os.Symlink(next, first), ShouldBeNil)
}

// soRestored asserts that result opened a store holding want.
func soRestored(result storeOpenResult, want storeSnapshot) {
	So(result.err, ShouldBeNil)
	So(result.s, ShouldNotBeNil)
	So(snapshotOf(result.s), ShouldResemble, want)
}

// restoreFixture is a closed log store at cfg.dbFile, in dir, that has moved on
// since its backups were made: a copy of its directory at backupDir and its
// self-contained backup at backupTar, both holding backup. cfg names no
// backup; a test picks one.
type restoreFixture struct {
	cfg                  storeConfig
	dir                  string
	backupDir, backupTar string
	backup               storeSnapshot
}

// corrupt makes the fixture's store one recovery refuses as corrupt, by
// removing its VERSION, and plants storeRestoreMarker in it.
func (f restoreFixture) corrupt() {
	So(os.Remove(filepath.Join(f.cfg.dbFile, storeVersionFile)), ShouldBeNil)
	So(os.WriteFile(filepath.Join(f.cfg.dbFile, storeRestoreMarker), []byte("corrupt"), dbFilePermission),
		ShouldBeNil)
}

func TestStoreOpenCheckpointReadError(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	// Each leaf fails the .ckpt frame reads its pick accepts, by their order
	// in the open: the trailer is read first, then the header, then the
	// blocks.
	leaves := []struct {
		name string
		pick func(read int64) bool
	}{
		{"its trailer", func(int64) bool { return true }},
		{"its header", func(read int64) bool { return read == 2 }},
		{"its blocks", func(read int64) bool { return read > 2 }},
	}

	// A disk gives EIO, a network filesystem ESTALE: neither is damage.
	errnos := []struct {
		name  string
		errno syscall.Errno
	}{
		{"EIO", syscall.EIO},
		{"ESTALE", syscall.ESTALE},
	}

	for _, readErr := range errnos {
		for _, leaf := range leaves {
			soCheckpointReadErrorUnreadable(ctx, t, readErr.name+" reading "+leaf.name, readErr.errno, leaf.pick)
		}
	}
}

// soCheckpointReadErrorUnreadable checks that an open of a closed log store
// holding 2 jobs, whose backup holds 1, fails as unreadable when errno fails
// the reads of its checkpoint frames that pick accepts, by their order in the
// open, leaving the store and backup untouched, and that an open without the
// read error has both jobs.
func soCheckpointReadErrorUnreadable(ctx context.Context, t *testing.T, what string, errno syscall.Errno,
	pick func(read int64) bool) {
	t.Helper()

	Convey("Given a closed log store holding 2 jobs whose backup holds 1, and "+what, t,
		func() {
			cfg, dir := logStoreOpenConfig(t)
			closedLogStoreWithBackup(ctx, cfg)

			s, err := openLogStoreLocked(ctx, cfg)
			So(err, ShouldBeNil)
			_, err = s.storeNewJobsGuarded(ctx, []*Job{testDBJob("echo second", storeOpenRepGroup)}, false, nil)
			So(err, ShouldBeNil)
			So(s.checkpoint(), ShouldBeNil)
			So(s.close(ctx), ShouldBeNil)

			ckpts, err := filepath.Glob(filepath.Join(cfg.dbFile, "*"+checkpointFileExt))
			So(err, ShouldBeNil)
			So(ckpts, ShouldNotBeEmpty)

			storeBefore := storeDirIdentity(t, cfg.dbFile)
			backupBefore := storeDirIdentity(t, cfg.dbBkFile)

			var reads atomic.Int64

			restore := wal.SetTestReadHook(func(name string) error {
				if filepath.Dir(name) != cfg.dbFile || !strings.HasSuffix(name, checkpointFileExt) {
					return nil
				}

				if pick(reads.Add(1)) {
					return errno
				}

				return nil
			})

			Reset(restore)

			result := openStoreBounded(ctx, cfg)
			closeOpenResult(ctx, result)
			restore()

			Convey("the open fails as unreadable with the "+errno.Error()+", leaving the store and backup untouched",
				func() {
					So(result.s, ShouldBeNil)
					So(result.err, ShouldWrap, ErrDBUnreadable)
					So(result.err, ShouldWrap, errno)
					So(errors.Is(result.err, errStoreCorrupt), ShouldBeFalse)
					So(result.msg, ShouldNotContainSubstring, "corrupt")

					entries, err := os.ReadDir(dir)
					So(err, ShouldBeNil)

					names := make([]string, 0, len(entries))
					for _, entry := range entries {
						names = append(names, entry.Name())
					}

					db := filepath.Base(cfg.dbFile)
					So(names, ShouldResemble, []string{db, filepath.Base(cfg.dbBkFile), db + storeLockSuffix})
					So(storeDirIdentity(t, cfg.dbFile), ShouldResemble, storeBefore)
					So(storeDirIdentity(t, cfg.dbBkFile), ShouldResemble, backupBefore)

					Convey("and once the read error is gone, an open has both jobs", func() {
						again := openStoreBounded(ctx, cfg)

						defer closeOpenResult(ctx, again)

						So(again.err, ShouldBeNil)
						So(again.s, ShouldNotBeNil)

						ls, ok := again.s.(*logStore)
						So(ok, ShouldBeTrue)

						jobs, _, err := ls.recoverIncompleteJobs()
						So(err, ShouldBeNil)
						So(jobs, ShouldHaveLength, 2)
					})
				})
		})
}

func TestStoreOpenHistoryReadError(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	for _, readErr := range []struct {
		name  string
		errno syscall.Errno
	}{
		{"EIO", syscall.EIO},
		{"ESTALE", syscall.ESTALE},
	} {
		// The open segment's fold frames are read by one scan of the file.
		soHistoryReadErrorUnreadable(ctx, t, readErr.name+" reading its open history segment",
			readErr.errno, histFileExt+storeTmpExt, nil)

		// The sealed segment's trailer is its first read. Its magic is
		// damaged, so that the open would restore were the read error taken
		// for what the trailer holds.
		soHistoryReadErrorUnreadable(ctx, t, readErr.name+" reading its sealed history segment's damaged trailer",
			readErr.errno, histFileExt, damageHistTrailer)

		soRestoredHistoryReadErrorUnreadable(ctx, t, readErr.name, readErr.errno)
	}
}

// soHistoryReadErrorUnreadable checks that an open of a closed log store with a
// job complete in a sealed history segment and one in its open segment, whose
// backup is a copy of it, fails as unreadable when errno fails the first read
// of its file whose name ends in ext, after damage changes the store, leaving
// the store and backup untouched, and that an open without the read error, and
// with the damage repaired, has both complete jobs.
func soHistoryReadErrorUnreadable(ctx context.Context, t *testing.T, what string, errno syscall.Errno, ext string,
	damage func(path string) (repair func())) {
	t.Helper()

	Convey("Given a closed log store with a job complete in a sealed history segment and one in its open "+
		"segment, whose backup is a copy of it, and "+what, t, func() {
		pauseLogFolder()

		cfg, dir := logStoreOpenConfig(t)
		closedLogStoreWithHistory(ctx, cfg)

		paths, err := filepath.Glob(filepath.Join(cfg.dbFile, "*"+ext))
		So(err, ShouldBeNil)
		So(paths, ShouldHaveLength, 1)

		repair := func() {}
		if damage != nil {
			repair = damage(paths[0])
		}

		storeBefore := storeDirIdentity(t, cfg.dbFile)
		backupBefore := storeDirIdentity(t, cfg.dbBkFile)

		var reads atomic.Int64

		restore := wal.SetTestReadHook(func(name string) error {
			if name == paths[0] && reads.Add(1) == 1 {
				return errno
			}

			return nil
		})

		Reset(restore)

		result := openStoreBounded(ctx, cfg)
		closeOpenResult(ctx, result)
		restore()

		Convey("the open fails as unreadable with the "+errno.Error()+", leaving the store and backup untouched",
			func() {
				So(result.s, ShouldBeNil)
				So(result.err, ShouldWrap, ErrDBUnreadable)
				So(result.err, ShouldWrap, errno)
				So(errors.Is(result.err, errStoreCorrupt), ShouldBeFalse)

				db := filepath.Base(cfg.dbFile)
				So(dirNames(t, dir), ShouldResemble, []string{db, filepath.Base(cfg.dbBkFile), db + storeLockSuffix})
				So(storeDirIdentity(t, cfg.dbFile), ShouldResemble, storeBefore)
				So(storeDirIdentity(t, cfg.dbBkFile), ShouldResemble, backupBefore)

				Convey("and once the read error is gone, an open has both complete jobs", func() {
					repair()

					again := openStoreBounded(ctx, cfg)

					defer closeOpenResult(ctx, again)

					So(again.err, ShouldBeNil)

					ls, ok := again.s.(*logStore)
					So(ok, ShouldBeTrue)

					n, err := ls.count(kindComplete)
					So(err, ShouldBeNil)
					So(n, ShouldEqual, 2)
				})
			})
	})
}

// soRestoredHistoryReadErrorUnreadable checks that an open of a closed log
// store with history, whose backup is a copy of it, after its VERSION is
// removed, so that it is restored from the backup, fails as unreadable when
// errno fails every read of the restored store's sealed history segment,
// leaving the store and backup untouched, and that an open without the read
// error restores it with both complete jobs.
func soRestoredHistoryReadErrorUnreadable(ctx context.Context, t *testing.T, name string, errno syscall.Errno) {
	t.Helper()

	Convey("Given a closed log store with history, whose backup is a copy of it, without its VERSION, and "+
		name+" reading the restored store's sealed history segment", t, func() {
		pauseLogFolder()

		cfg, dir := logStoreOpenConfig(t)
		closedLogStoreWithHistory(ctx, cfg)

		So(os.Remove(filepath.Join(cfg.dbFile, storeVersionFile)), ShouldBeNil)

		sealed, err := filepath.Glob(filepath.Join(cfg.dbFile, "*"+histFileExt))
		So(err, ShouldBeNil)
		So(sealed, ShouldHaveLength, 1)

		restoredSealed := filepath.Join(cfg.dbFile+storeRestoringSuffix, filepath.Base(sealed[0]))
		storeBefore := storeDirIdentity(t, cfg.dbFile)
		backupBefore := storeDirIdentity(t, cfg.dbBkFile)

		restore := wal.SetTestReadHook(func(name string) error {
			if name == restoredSealed {
				return errno
			}

			return nil
		})

		Reset(restore)

		result := openStoreBounded(ctx, cfg)
		closeOpenResult(ctx, result)
		restore()

		Convey("the open fails as unreadable with the "+errno.Error()+", leaving the store and backup untouched",
			func() {
				So(result.s, ShouldBeNil)
				So(result.err, ShouldWrap, ErrDBUnreadable)
				So(result.err, ShouldWrap, errno)

				db := filepath.Base(cfg.dbFile)
				So(dirNames(t, dir), ShouldResemble, []string{db, filepath.Base(cfg.dbBkFile), db + storeLockSuffix})
				So(storeDirIdentity(t, cfg.dbFile), ShouldResemble, storeBefore)
				So(storeDirIdentity(t, cfg.dbBkFile), ShouldResemble, backupBefore)

				Convey("and once the read error is gone, an open restores both complete jobs", func() {
					again := openStoreBounded(ctx, cfg)

					defer closeOpenResult(ctx, again)

					So(again.err, ShouldBeNil)

					ls, ok := again.s.(*logStore)
					So(ok, ShouldBeTrue)

					n, err := ls.count(kindComplete)
					So(err, ShouldBeNil)
					So(n, ShouldEqual, 2)
				})
			})
	})
}

// closedLogStoreWithHistory creates a closed log store with a job complete in
// a sealed history segment and one in its open segment, with a copy of its
// directory at the backup path, as a backup directory.
func closedLogStoreWithHistory(ctx context.Context, cfg storeConfig) {
	s, err := openLogStoreLocked(ctx, cfg)
	So(err, ShouldBeNil)

	start := time.Now()

	for i, name := range []string{"to seal", "kept open"} {
		job := testDBJob("echo history read error "+name, storeOpenRepGroup)

		_, err = s.storeNewJobsGuarded(ctx, []*Job{job}, false, nil)
		So(err, ShouldBeNil)

		archiveTestJob(s, job, start.Add(time.Duration(i)*time.Second), start.Add(time.Minute))
		So(s.foldNow(), ShouldBeNil)

		if i == 0 {
			So(s.sealNow(), ShouldBeNil)
		}
	}

	So(s.close(ctx), ShouldBeNil)
	So(os.CopyFS(cfg.dbBkFile, os.DirFS(cfg.dbFile)), ShouldBeNil)
}

func TestStoreOpenRefusesStoreNamesNotRegular(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	for _, kind := range []struct {
		name  string
		plant func(path, outside string)
	}{
		{"symbolic link to it", func(path, outside string) { So(os.Symlink(outside, path), ShouldBeNil) }},
		{"dangling symbolic link", func(path, _ string) {
			So(os.Symlink(filepath.Join(t.TempDir(), "absent"), path), ShouldBeNil)
		}},
		{"directory holding a file", func(path, _ string) {
			So(os.Mkdir(path, logStoreDirPerm), ShouldBeNil)
			plantFileHolding(filepath.Join(path, "precious.txt"), "precious")
		}},
	} {
		for _, file := range []string{"wal file", "checkpoint", "sealed history segment", storeVersionFile,
			storeIdentityFile} {
			Convey("Given a closed log store with a backup, a checkpoint and a sealed history segment, whose "+
				file+" is replaced by a "+kind.name+", the file moved out of the store", t, func() {
				cfg, _ := logStoreOpenConfig(t)
				closedLogStoreWithCheckpointAndHistory(ctx, cfg)

				path := filepath.Join(cfg.dbFile, storeFileNamed(cfg.dbFile, file))
				outside := filepath.Join(t.TempDir(), filepath.Base(path))
				So(os.Rename(path, outside), ShouldBeNil)

				kind.plant(path, outside)

				before := storeDirIdentity(t, filepath.Dir(cfg.dbFile))
				outsideBefore := storeDirIdentity(t, filepath.Dir(outside))

				soRefused := func(err error, advice string) {
					So(err, ShouldWrap, errStoreNameTaken)
					So(err.Error(), ShouldEqual, errStoreNameTaken.Error()+": "+path+"; move them aside"+advice)
					So(errors.Is(err, errStoreCorrupt), ShouldBeFalse)
					So(storeDirIdentity(t, filepath.Dir(cfg.dbFile)), ShouldResemble, before)
					So(storeDirIdentity(t, filepath.Dir(outside)), ShouldResemble, outsideBefore)
				}

				Convey("a manager's open fails naming it, restoring nothing and leaving everything as it was",
					func() {
						result := openStoreBounded(ctx, cfg)
						closeOpenResult(ctx, result)

						soRefused(result.err, " and start wr again")
					})

				Convey("compacting fails naming it, leaving everything as it was", func() {
					_, err := CompactDBFileStats(cfg.dbFile, "")
					soRefused(err, "")
				})

				Convey("reading the store fails naming it, leaving everything as it was", func() {
					soRefused(ReadStore(cfg.dbFile, func(bool, *Job) error { return nil }), "")
				})
			})
		}
	}
}

// closedLogStoreWithCheckpointAndHistory creates a closed log store with a
// complete job in a sealed history segment, a checkpoint and a live job after
// it, with a copy of its directory at the backup path, as a backup directory.
func closedLogStoreWithCheckpointAndHistory(ctx context.Context, cfg storeConfig) {
	s, err := openLogStoreLocked(ctx, cfg)
	So(err, ShouldBeNil)

	done := testDBJob("echo store name taken done", storeOpenRepGroup)
	_, err = s.storeNewJobsGuarded(ctx, []*Job{done}, false, nil)
	So(err, ShouldBeNil)

	archiveTestJob(s, done, time.Now(), time.Now().Add(time.Second))
	So(s.foldNow(), ShouldBeNil)
	So(s.sealNow(), ShouldBeNil)
	So(s.checkpoint(), ShouldBeNil)

	_, err = s.storeNewJobsGuarded(ctx, []*Job{testDBJob("echo store name taken live", storeOpenRepGroup)},
		false, nil)
	So(err, ShouldBeNil)
	So(s.close(ctx), ShouldBeNil)
	So(os.CopyFS(cfg.dbBkFile, os.DirFS(cfg.dbFile)), ShouldBeNil)
}

// storeFileNamed returns the name of the first of the store directory dir's
// files that file describes: "wal file", "checkpoint", "sealed history
// segment", or a name.
func storeFileNamed(dir, file string) string {
	entries, err := os.ReadDir(dir)
	So(err, ShouldBeNil)

	for _, entry := range entries {
		name := entry.Name()
		_, _, isWAL := parseBackupPart(name)
		_, isCheckpoint := checkpointNumber(name)
		_, isSegment := histSegmentNumber(name)

		switch {
		case name == file, file == "wal file" && isWAL, file == "checkpoint" && isCheckpoint,
			file == "sealed history segment" && isSegment:
			return name
		}
	}

	So(file, ShouldBeEmpty)

	return ""
}

func TestStoreOpenKeepsDirectoriesNamedAsStoreFiles(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	for _, variant := range []struct {
		name  string
		empty bool
	}{
		{"each holding a file no store writes", false},
		{"each empty", true},
	} {
		Convey("Given a closed log store with a backup, holding directories named as files a store writes or "+
			"was writing, "+variant.name+", a file named as its backup stage, and directories named as a "+
			"backup's mark, which a store directory never holds", t, func() {
			cfg, _ := logStoreOpenConfig(t)
			closedLogStoreWithBackup(ctx, cfg)

			kept := make([]string, 0, 6)

			for _, name := range []string{
				storeVersionFile + storeTmpExt, "00000005" + histFileExt + storeTmpExt, storeConvertSourceFile,
			} {
				dir := filepath.Join(cfg.dbFile, name)
				So(os.Mkdir(dir, logStoreDirPerm), ShouldBeNil)

				if !variant.empty {
					plantFile(filepath.Join(dir, "precious.txt"))
				}

				kept = append(kept, dir)
			}

			taken := slices.Clone(kept)

			stage := filepath.Join(cfg.dbFile, backupStageName)
			plantFileHolding(stage, "precious")
			kept = append(kept, stage)

			for _, name := range []string{backupMarkFile, backupMarkTmpName} {
				mark := filepath.Join(cfg.dbFile, name)
				So(os.Mkdir(mark, logStoreDirPerm), ShouldBeNil)
				kept = append(kept, mark)
			}

			Convey("an open fails naming each directory named as a store's file, restoring nothing and keeping "+
				"them all", func() {
				result := openStoreBounded(ctx, cfg)
				closeOpenResult(ctx, result)

				So(result.err, ShouldWrap, errStoreNameTaken)
				So(errors.Is(result.err, errStoreCorrupt), ShouldBeFalse)
				soNoneMissing(kept)

				for _, path := range taken {
					So(result.err.Error(), ShouldContainSubstring, path)
				}

				for _, path := range kept[len(taken):] {
					So(result.err.Error(), ShouldNotContainSubstring, path)
				}

				data, err := os.ReadFile(stage)
				So(err, ShouldBeNil)
				So(string(data), ShouldEqual, "precious")
			})

			Convey("a development wipe keeps them all, then the open fails naming them", func() {
				cfg.wipeDevDB = true

				result := openStoreBounded(ctx, cfg)
				closeOpenResult(ctx, result)

				So(result.err, ShouldWrap, errStoreNameTaken)
				So(result.err.Error(), ShouldEqual, errStoreNameTaken.Error()+": "+strings.Join([]string{
					filepath.Join(cfg.dbFile, "00000005"+histFileExt+storeTmpExt),
					filepath.Join(cfg.dbFile, storeConvertSourceFile),
					filepath.Join(cfg.dbFile, storeVersionFile+storeTmpExt),
				}, ", ")+"; move them aside and start wr again")
				soNoneMissing(kept)
			})

			Convey("with the store damaged, an open fails naming them, not restoring over them", func() {
				So(os.Remove(filepath.Join(cfg.dbFile, storeVersionFile)), ShouldBeNil)

				result := openStoreBounded(ctx, cfg)
				closeOpenResult(ctx, result)

				So(result.err, ShouldWrap, errStoreNameTaken)
				soNoneMissing(kept)
			})
		})
	}
}

// soNoneMissing asserts that every one of paths exists.
func soNoneMissing(paths []string) {
	for _, path := range paths {
		So(path, shouldExist)
	}
}

func TestStoreOpenSymlinkedDBFileErrors(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a db file that is a symbolic link to a path in another directory", t, func() {
		cfg, _ := logStoreOpenConfig(t)
		target := filepath.Join(t.TempDir(), "target.db")
		So(os.Symlink(target, cfg.dbFile), ShouldBeNil)

		conveyUnlessRoot("with an unreadable regular file at the target, an open fails with ErrDBUnreadable "+
			"naming the db file as configured", func() {
			So(os.WriteFile(target, []byte("not readable"), dbFilePermission), ShouldBeNil)
			Reset(func() { So(os.Chmod(target, dbFilePermission), ShouldBeNil) })
			So(os.Chmod(target, 0), ShouldBeNil)

			_, _, err := openStore(ctx, cfg)
			So(err, ShouldWrap, ErrDBUnreadable)
			So(err.Error(), ShouldStartWith, ErrDBUnreadable.Error()+" "+cfg.dbFile+" (")
			soLinkTo(cfg.dbFile, target)
		})

		conveyUnlessRoot("with an unreadable SOURCE in the conversion directory beside the target, an open "+
			"fails with ErrDBUnreadable naming the db file as configured", func() {
			source := filepath.Join(target+storeConvertingSuffix, storeConvertSourceFile)
			So(os.Mkdir(target+storeConvertingSuffix, logStoreDirPerm), ShouldBeNil)
			So(os.WriteFile(source, []byte(filepath.Base(target)+storeBoltPreInfix+convertDevVersion),
				dbFilePermission), ShouldBeNil)
			Reset(func() { So(os.Chmod(source, dbFilePermission), ShouldBeNil) })
			So(os.Chmod(source, 0), ShouldBeNil)

			_, _, err := openStore(ctx, cfg)
			So(err, ShouldWrap, ErrDBUnreadable)
			So(err.Error(), ShouldStartWith, ErrDBUnreadable.Error()+" "+cfg.dbFile+" (")
		})

		conveyUnlessRoot("with an interrupted conversion of the target and an unreadable regular file at the "+
			"target, an open fails with ErrDBUnreadable naming the db file as configured", func() {
			So(os.Mkdir(target+storeConvertingSuffix, logStoreDirPerm), ShouldBeNil)
			So(os.WriteFile(filepath.Join(target+storeConvertingSuffix, storeConvertSourceFile),
				[]byte(filepath.Base(target)+storeBoltPreInfix+convertDevVersion), dbFilePermission), ShouldBeNil)
			So(os.WriteFile(target, []byte("not readable"), dbFilePermission), ShouldBeNil)
			Reset(func() { So(os.Chmod(target, dbFilePermission), ShouldBeNil) })
			So(os.Chmod(target, 0), ShouldBeNil)

			_, _, err := openStore(ctx, cfg)
			So(err, ShouldWrap, ErrDBUnreadable)
			So(err.Error(), ShouldStartWith, ErrDBUnreadable.Error()+" "+cfg.dbFile+" (")
		})

		for name, tc := range map[string]struct {
			hdrs []*tar.Header
			cut  int64
			says string
		}{
			"a member named in a directory": {
				hdrs: []*tar.Header{{Name: "sub/" + storeVersionFile, Typeflag: tar.TypeReg, Mode: 0o600}},
				says: fmt.Sprintf(" holds %q", "sub/"+storeVersionFile),
			},
			"two members of one name": {
				hdrs: []*tar.Header{
					{Name: storeVersionFile, Typeflag: tar.TypeReg, Mode: 0o600},
					{Name: storeVersionFile, Typeflag: tar.TypeReg, Mode: 0o600},
				},
				says: fmt.Sprintf(" holds %q more than once: openat %s: file exists", storeVersionFile,
					storeVersionFile),
			},
			"a second member cut off part way through its header": {
				hdrs: []*tar.Header{
					{Name: storeVersionFile, Typeflag: tar.TypeReg, Mode: 0o600},
					{Name: storeIdentityFile, Typeflag: tar.TypeReg, Mode: 0o600},
				},
				cut:  2*tarBlockLen + tarBlockLen/2,
				says: " was cut short: it ends without the two zero blocks that end a whole tar",
			},
		} {
			Convey("with a tar at the target holding "+name+", an open fails with errNotSelfContainedBackup "+
				"naming the db file as configured, leaving the file and the link", func() {
				writeTarOf(target, tc.hdrs...)

				if tc.cut > 0 {
					So(os.Truncate(target, tc.cut), ShouldBeNil)
				}

				original, err := os.ReadFile(target)
				So(err, ShouldBeNil)

				_, _, err = openStore(ctx, cfg)
				So(err, ShouldWrap, errNotSelfContainedBackup)
				So(err.Error(), ShouldEqual, errNotSelfContainedBackup.Error()+": "+cfg.dbFile+tc.says)

				kept, errr := os.ReadFile(target)
				So(errr, ShouldBeNil)
				So(kept, ShouldResemble, original)
				soLinkTo(cfg.dbFile, target)
				soNoRestoreLeftovers(target)
			})
		}

		Convey("with a tar at the target holding only IDENTITY, an open fails with errNotSelfContainedBackup "+
			"naming the db file as configured, with no advice about an incremental backup", func() {
			writeTarOf(target, &tar.Header{Name: storeIdentityFile, Typeflag: tar.TypeReg, Mode: 0o600})
			original, err := os.ReadFile(target)
			So(err, ShouldBeNil)

			_, _, err = openStore(ctx, cfg)
			So(err, ShouldWrap, errNotSelfContainedBackup)
			So(err.Error(), ShouldEqual, errNotSelfContainedBackup.Error()+": "+cfg.dbFile+" holds no "+
				storeVersionFile+"; move it aside to let the store start without it")

			kept, errr := os.ReadFile(target)
			So(errr, ShouldBeNil)
			So(kept, ShouldResemble, original)
			soLinkTo(cfg.dbFile, target)
			soNoRestoreLeftovers(target)
		})

		Convey("with nothing at the target and an old bbolt backup larger than the free space, an open fails "+
			"with errNotEnoughSpace naming the backup and the db file's directory as configured, and the "+
			"target's directory whose space it measured", func() {
			backup, _ := boltRestoreBackup(t)
			cfg.dbBkFile = backup

			info, err := os.Stat(backup)
			So(err, ShouldBeNil)

			need := uint64(info.Size()) //nolint:gosec // a file size
			reportFreeSpace(need - 1)

			_, _, err = openStore(ctx, cfg)
			So(err, ShouldWrap, errNotEnoughSpace)
			So(err.Error(), ShouldEqual, fmt.Sprintf("%s: converting %s needs %d bytes free in %s (on %s), which "+
				"has %d", errNotEnoughSpace, backup, need, filepath.Dir(cfg.dbFile), filepath.Dir(target), need-1))
			So(target, shouldNotExist)
			soNoRestoreLeftovers(target)
		})

		Convey("with a store at the target that has lost its VERSION, and no backup, an open fails with "+
			"errStoreCorrupt naming the db file as configured, not the target", func() {
			s, _ := seededLogStore(ctx, cfg)
			So(s.close(ctx), ShouldBeNil)
			So(os.Remove(filepath.Join(target, storeVersionFile)), ShouldBeNil)

			_, _, err := openStore(ctx, cfg)
			So(err, ShouldWrap, errStoreCorrupt)
			So(err.Error(), ShouldEqual, errStoreCorrupt.Error()+": "+cfg.dbFile+" has no "+storeVersionFile)
		})

		Convey("with a store at the target whose only checkpoint has lost its trailer, and no backup, an open "+
			"fails with errStoreCorrupt naming the db file as configured, not the target", func() {
			s, _ := seededLogStore(ctx, cfg)
			So(s.checkpoint(), ShouldBeNil)
			So(s.close(ctx), ShouldBeNil)

			nums, err := checkpointNumbers(target)
			So(err, ShouldBeNil)
			So(nums, ShouldHaveLength, 1)
			truncateByOne(checkpointPath(target, nums[0]))

			_, _, err = openStore(ctx, cfg)
			So(err, ShouldWrap, errStoreCorrupt)
			So(err.Error(), ShouldEqual, errStoreCorrupt.Error()+": no checkpoint in "+cfg.dbFile+
				" has a valid trailer")
		})

		Convey("with a store at the target whose wal file 1 is damaged before the durable end file 2 records, "+
			"and no backup, an open fails with errStoreCorrupt naming the file by number", func() {
			s, _ := seededLogStore(ctx, cfg)
			_, err := s.w.Rotate()
			So(err, ShouldBeNil)
			So(s.close(ctx), ShouldBeNil)

			durable := truncateByOne(wal.SegmentPath(target, 1))

			_, _, err = openStore(ctx, cfg)
			So(err, ShouldWrap, errStoreCorrupt)
			So(err.Error(), ShouldEqual, fmt.Sprintf("%s: wal file 00000001 is damaged at %d, before its durable "+
				"end %d", errStoreCorrupt, wal.FrameHeader+wal.HeaderLen, durable))
		})

		Convey("with a store at the target whose wal files 1 and 2 both have damaged headers, and no backup, an "+
			"open fails with errStoreCorrupt naming file 1 by number", func() {
			s, _ := seededLogStore(ctx, cfg)
			_, err := s.w.Rotate()
			So(err, ShouldBeNil)
			So(s.close(ctx), ShouldBeNil)

			damageWALHeader(wal.SegmentPath(target, 1))
			damageWALHeader(wal.SegmentPath(target, 2))

			_, _, err = openStore(ctx, cfg)
			So(err, ShouldWrap, errStoreCorrupt)
			So(err.Error(), ShouldEqual, errStoreCorrupt.Error()+": wal file 00000001 has no header")
		})

		Convey("with a store at the target whose last wal file has a damaged header followed by records, and no "+
			"backup, an open fails with errStoreCorrupt naming the file by number", func() {
			s, _ := seededLogStore(ctx, cfg)
			So(s.close(ctx), ShouldBeNil)

			path := wal.SegmentPath(target, 1)
			damageWALHeader(path)

			info, err := os.Stat(path)
			So(err, ShouldBeNil)

			_, _, err = openStore(ctx, cfg)
			So(err, ShouldWrap, errStoreCorrupt)
			So(err.Error(), ShouldEqual, fmt.Sprintf("%s: wal file 00000001 starts with a damaged header, followed "+
				"by %d bytes", errStoreCorrupt, info.Size()-(wal.FrameHeader+wal.HeaderLen)))
		})

		Convey("with a store at the target whose last wal file has 10 garbage bytes appended, an open truncates "+
			"them, logging the file under the db file as configured", func() {
			logPath, logCtx := managerLogContext(t, ctx)
			s, _ := seededLogStore(ctx, cfg)
			So(s.close(ctx), ShouldBeNil)

			f, err := os.OpenFile(wal.SegmentPath(target, 1), os.O_APPEND|os.O_WRONLY, 0)
			So(err, ShouldBeNil)
			_, err = f.WriteString("0123456789")
			So(err, ShouldBeNil)
			So(f.Close(), ShouldBeNil)

			reopened, _, err := openStore(logCtx, cfg)
			So(err, ShouldBeNil)
			So(reopened.close(ctx), ShouldBeNil)

			lines := logLinesContaining(readLogFile(t, logPath), walTailTruncatedLogMsg)
			So(lines, ShouldHaveLength, 1)
			So(logLineValue(lines[0], "file"), ShouldEqual, wal.SegmentPath(cfg.dbFile, 1))
		})

		Convey("with a store at the target whose last wal file 2 has a torn header, an open removes it, logging "+
			"the file under the db file as configured", func() {
			logPath, logCtx := managerLogContext(t, ctx)
			s, _ := seededLogStore(ctx, cfg)
			So(s.close(ctx), ShouldBeNil)

			writeWALFile(target, 2, walHeaderFrame(1, 0)[:5])

			reopened, _, err := openStore(logCtx, cfg)
			So(err, ShouldBeNil)
			So(reopened.close(ctx), ShouldBeNil)

			lines := logLinesContaining(readLogFile(t, logPath), walTornHeaderLogMsg)
			So(lines, ShouldHaveLength, 1)
			So(logLineValue(lines[0], "file"), ShouldEqual, wal.SegmentPath(cfg.dbFile, 2))
		})

		Convey("with a store at the target whose last wal file has a garbage tail and is swapped for a symbolic "+
			"link to a copy outside the store after the open's check, an open refuses it, naming it under the db "+
			"file as configured, without truncating the copy", func() {
			s, _ := seededLogStore(ctx, cfg)
			So(s.close(ctx), ShouldBeNil)

			path := wal.SegmentPath(target, 1)
			outside := filepath.Join(t.TempDir(), "outside.wal")

			f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
			So(err, ShouldBeNil)
			_, err = f.WriteString("0123456789")
			So(err, ShouldBeNil)
			So(f.Close(), ShouldBeNil)

			before, err := os.ReadFile(path)
			So(err, ShouldBeNil)

			var swapped atomic.Bool

			swap := func() {
				if swapped.CompareAndSwap(false, true) {
					So(os.Rename(path, outside), ShouldBeNil)
					So(os.Symlink(outside, path), ShouldBeNil)
				}
			}

			logDirReadHook.Store(&swap)
			Reset(func() { logDirReadHook.Store(nil) })

			_, _, err = openStore(ctx, cfg)

			So(swapped.Load(), ShouldBeTrue)
			So(err, ShouldWrap, errStoreNameTaken)
			So(err.Error(), ShouldEqual, errStoreNameTaken.Error()+": "+wal.SegmentPath(cfg.dbFile, 1)+
				"; move them aside and start wr again")
			soLinkTo(path, outside)

			after, err := os.ReadFile(outside)
			So(err, ShouldBeNil)
			So(after, ShouldResemble, before)
		})

		Convey("with a store at the target whose open history segment's name gets a symbolic link after the "+
			"open's check, an open refuses it, naming it under the db file as configured", func() {
			pauseLogFolder()

			s, _ := seededLogStore(ctx, cfg)
			So(s.close(ctx), ShouldBeNil)

			open := histSegmentPath(target, 1) + storeTmpExt
			So(open, shouldNotExist)

			var planted atomic.Bool

			plant := func() {
				if planted.CompareAndSwap(false, true) {
					So(os.Symlink(filepath.Join(t.TempDir(), "absent"), open), ShouldBeNil)
				}
			}

			logDirReadHook.Store(&plant)
			Reset(func() { logDirReadHook.Store(nil) })

			_, _, err := openStore(ctx, cfg)

			So(planted.Load(), ShouldBeTrue)
			So(err, ShouldWrap, errStoreNameTaken)
			So(err.Error(), ShouldEqual, errStoreNameTaken.Error()+": "+histSegmentPath(cfg.dbFile, 1)+storeTmpExt+
				"; move them aside and start wr again")
		})

		Convey("with a running store at the target whose folder is paused", func() {
			pauseLogFolder()

			s, _ := seededLogStore(ctx, cfg)

			Reset(func() { So(s.close(ctx), ShouldBeNil) })

			name := filepath.Base(histSegmentPath(target, 1)) + storeTmpExt
			open := filepath.Join(target, name)
			refusal := errStoreNameTaken.Error() + ": " + filepath.Join(cfg.dbFile, name) + "; move them aside"

			Convey("a fold refuses a symbolic link put at its new segment's name, naming it under the db file "+
				"as configured", func() {
				So(os.Symlink(filepath.Join(t.TempDir(), "absent"), open), ShouldBeNil)

				err := s.foldNow()
				So(err, ShouldWrap, errStoreNameTaken)
				So(err.Error(), ShouldEqual, refusal)
			})

			Convey("a fold that fails after writing, whose segment is swapped for a symbolic link meanwhile, "+
				"refuses to cut the link back, naming it under the db file as configured", func() {
				outside := filepath.Join(t.TempDir(), "outside")

				failed := func() error {
					So(os.Rename(open, outside), ShouldBeNil)
					So(os.Symlink(outside, open), ShouldBeNil)

					return errRecoverRun
				}

				logFoldWrittenHook.Store(&failed)
				Reset(func() { logFoldWrittenHook.Store(nil) })

				err := s.foldNow()
				So(err, ShouldWrap, errRecoverRun)
				So(err, ShouldWrap, errStoreNameTaken)
				So(err.Error(), ShouldEqual, errRecoverRun.Error()+"\n"+refusal)
				soLinkTo(open, outside)
			})
		})

		Convey("with a store at the target whose last wal file has a garbage tail, and a symbolic link put at "+
			recoveryCutsFile+storeTmpExt+" after the open's check, an open refuses it, naming it under the db "+
			"file as configured", func() {
			s, _ := seededLogStore(ctx, cfg)
			So(s.close(ctx), ShouldBeNil)

			f, err := os.OpenFile(wal.SegmentPath(target, 1), os.O_APPEND|os.O_WRONLY, 0)
			So(err, ShouldBeNil)
			_, err = f.WriteString("0123456789")
			So(err, ShouldBeNil)
			So(f.Close(), ShouldBeNil)

			cuts := filepath.Join(target, recoveryCutsFile+storeTmpExt)

			var planted atomic.Bool

			plant := func() {
				if planted.CompareAndSwap(false, true) {
					So(os.Symlink(filepath.Join(t.TempDir(), "absent"), cuts), ShouldBeNil)
				}
			}

			logDirReadHook.Store(&plant)
			Reset(func() { logDirReadHook.Store(nil) })

			_, _, err = openStore(ctx, cfg)

			So(planted.Load(), ShouldBeTrue)
			So(err, ShouldWrap, errStoreNameTaken)
			So(err.Error(), ShouldEqual, errStoreNameTaken.Error()+": "+
				filepath.Join(cfg.dbFile, recoveryCutsFile+storeTmpExt)+"; move them aside and start wr again")
		})

		Convey("with a running store at the target whose open history segment, closed under it, is swapped for "+
			"a symbolic link, a seal that fails writing refuses to cut the link back, naming it under the db "+
			"file as configured", func() {
			pauseLogFolder()

			s, _ := seededLogStore(ctx, cfg)

			Reset(func() { So(s.close(ctx), ShouldBeNil) })

			So(s.foldNow(), ShouldBeNil)
			So(s.open, ShouldNotBeNil)

			name := filepath.Base(histSegmentPath(target, s.open.n)) + storeTmpExt
			open := filepath.Join(target, name)
			outside := filepath.Join(t.TempDir(), "outside")

			So(s.open.f.Close(), ShouldBeNil)
			So(os.Rename(open, outside), ShouldBeNil)
			So(os.Symlink(outside, open), ShouldBeNil)

			err := s.sealNow()
			So(err, ShouldWrap, errStoreNameTaken)
			So(err.Error(), ShouldEndWith, "\n"+errStoreNameTaken.Error()+": "+filepath.Join(cfg.dbFile, name)+
				"; move them aside")
			soLinkTo(open, outside)
		})

		Convey("with a store at the target whose next checkpoint's .tmp name holds a symbolic link put there "+
			"while it runs, the checkpoint refuses it, naming it under the db file as configured", func() {
			s, _ := seededLogStore(ctx, cfg)

			file, _ := s.w.Durable()
			name := filepath.Base(checkpointPath(target, file+1)) + storeTmpExt
			So(os.Symlink(filepath.Join(t.TempDir(), "absent"), filepath.Join(target, name)), ShouldBeNil)

			err := s.checkpoint()
			So(err, ShouldWrap, errStoreNameTaken)
			So(err.Error(), ShouldEqual, errStoreNameTaken.Error()+": "+filepath.Join(cfg.dbFile, name)+
				"; move them aside")
			So(s.close(ctx), ShouldBeNil)
		})

		Convey("with an open store at the target, reading records of a wal file that has gone is errStoreCorrupt "+
			"naming the file by number", func() {
			s, job := seededLogStore(ctx, cfg)

			Reset(func() { So(s.close(ctx), ShouldBeNil) })

			k, err := parseLogKey(job.Key())
			So(err, ShouldBeNil)

			s.mu.RLock()
			ref := s.state.live[k].spec
			s.mu.RUnlock()

			So(ref.File, ShouldEqual, 1)
			So(os.Remove(wal.SegmentPath(target, 1)), ShouldBeNil)

			_, err = s.collectRecords(map[wal.Ref]bool{ref: true})
			So(err, ShouldWrap, errStoreCorrupt)
			So(err.Error(), ShouldEqual, errStoreCorrupt.Error()+": wal file 00000001 is missing")
		})

		Convey("with a store at the target whose checkpoint's walFrom an earlier recovery removed as torn, an "+
			"open logs the absent file under the db file as configured", func() {
			logPath, logCtx := managerLogContext(t, ctx)
			s, _ := seededLogStore(ctx, cfg)
			So(s.checkpoint(), ShouldBeNil)

			walFrom := s.checkpointFrom()
			So(s.close(ctx), ShouldBeNil)
			So(os.Truncate(wal.SegmentPath(target, walFrom), int64(wal.LenFlagsLen+1)), ShouldBeNil)

			died := func() error { return errRecoverRun }
			logTornRemovedHook.Store(&died)
			Reset(func() { logTornRemovedHook.Store(nil) })

			_, _, err := openStore(ctx, cfg)
			So(err, ShouldWrap, errRecoverRun)

			logTornRemovedHook.Store(nil)

			reopened, _, err := openStore(logCtx, cfg)
			So(err, ShouldBeNil)
			So(reopened.close(ctx), ShouldBeNil)

			lines := logLinesContaining(readLogFile(t, logPath), walFromAbsentLogMsg)
			So(lines, ShouldHaveLength, 1)
			So(logLineValue(lines[0], "file"), ShouldEqual, wal.SegmentPath(cfg.dbFile, walFrom))
		})

		Convey("with a store at the target holding x.tmp, which no store writes, an open keeps it, logging "+
			"the db file as configured", func() {
			logPath, logCtx := managerLogContext(t, ctx)
			s, _ := seededLogStore(ctx, cfg)
			So(s.close(ctx), ShouldBeNil)
			plantFileHolding(filepath.Join(target, "x"+storeTmpExt), "not wr's")

			reopened, _, err := openStore(logCtx, cfg)
			So(err, ShouldBeNil)
			So(reopened.close(ctx), ShouldBeNil)

			lines := logLinesContaining(readLogFile(t, logPath), storeForeignTmpKeptLogMsg)
			So(lines, ShouldHaveLength, 1)
			So(logLineValue(lines[0], "dir"), ShouldEqual, cfg.dbFile)
		})

		Convey("with a store at the target holding a directory at "+storeVersionFile+storeTmpExt+", an open "+
			"refuses it, naming it under the db file as configured, not the target", func() {
			s, _ := seededLogStore(ctx, cfg)
			So(s.close(ctx), ShouldBeNil)
			So(os.Mkdir(filepath.Join(target, storeVersionFile+storeTmpExt), logStoreDirPerm), ShouldBeNil)

			_, _, err := openStore(ctx, cfg)
			So(err, ShouldWrap, errStoreNameTaken)
			So(err.Error(), ShouldEqual, errStoreNameTaken.Error()+": "+
				filepath.Join(cfg.dbFile, storeVersionFile+storeTmpExt)+"; move them aside and start wr again")
		})

		conveyUnlessRoot("with nothing at the target, a .corrupt beside it and the target's directory "+
			"read-only, a start that cannot put the .corrupt back fails naming the db file as configured", func() {
			corrupt := target + storeCorruptSuffix
			plantFileHolding(corrupt, "set aside")

			parent := filepath.Dir(target)
			So(os.Chmod(parent, 0o555), ShouldBeNil)
			Reset(func() { So(os.Chmod(parent, logStoreDirPerm), ShouldBeNil) })

			_, _, err := openStore(ctx, cfg)
			So(err, ShouldWrap, ErrDBUnreadable)
			So(err.Error(), ShouldEqual, ErrDBUnreadable.Error()+" "+cfg.dbFile+" (rename "+corrupt+" "+
				cfg.dbFile+": permission denied); it has been left untouched, so resolve the reported problem "+
				"and start wr again")
		})

		Convey("with nothing at the target and a .sync beside it, a start puts it back, logging the db file as "+
			"configured", func() {
			logPath, logCtx := managerLogContext(t, ctx)
			synced := target + SyncedDBSuffix
			plantFileHolding(synced, "not a database")

			s, _, err := openStore(logCtx, cfg)
			if err == nil {
				So(s.close(ctx), ShouldBeNil)
			}

			lines := logLinesContaining(readLogFile(t, logPath), "interrupted teardown's .sync file")
			So(lines, ShouldHaveLength, 1)
			So(logLineValue(lines[0], "db"), ShouldEqual, cfg.dbFile)
			So(logLineValue(lines[0], "sync"), ShouldEqual, synced)
		})

		Convey("with an interrupted conversion of the target whose SOURCE is a directory, an open refuses, "+
			"naming the db file as configured", func() {
			source := filepath.Join(target+storeConvertingSuffix, storeConvertSourceFile)
			So(os.MkdirAll(source, logStoreDirPerm), ShouldBeNil)
			plantFileHolding(target, "not the store")

			converting := target + storeConvertingSuffix

			_, _, err := openStore(ctx, cfg)
			So(err, ShouldWrap, errNotRegularFile)

			So(err.Error(), ShouldEqual, ErrDBUnreadable.Error()+" "+source+" ("+errNotRegularFile.Error()+"); an "+
				"interrupted conversion writes it as a regular file naming the bbolt file it kept, so move it "+
				"away and put that back to resume converting it, or remove "+converting+" if "+cfg.dbFile+
				" is the database to use; it, "+converting+" and "+cfg.dbFile+" have been left untouched")
		})

		Convey("with an interrupted conversion of the target whose SOURCE names no kept bbolt file, an open "+
			"refuses, naming the db file as configured", func() {
			source := filepath.Join(target+storeConvertingSuffix, storeConvertSourceFile)
			plantFileHolding(source, "elsewhere")
			plantFileHolding(target, "not the store")

			converting := target + storeConvertingSuffix

			_, _, err := openStore(ctx, cfg)
			So(err, ShouldWrap, errBadConvertSource)

			So(err.Error(), ShouldEqual, errBadConvertSource.Error()+": "+source+` names "elsewhere", not a `+
				"bbolt file kept beside "+cfg.dbFile+"; it, "+converting+" and "+cfg.dbFile+" are left as they are")
		})

		Convey("with an interrupted conversion of the target whose kept bbolt file is a directory, an open "+
			"refuses, naming the db file as configured", func() {
			pre := target + storeBoltPreInfix + convertDevVersion
			source := filepath.Join(target+storeConvertingSuffix, storeConvertSourceFile)
			plantFileHolding(source, filepath.Base(pre))
			So(os.MkdirAll(pre, logStoreDirPerm), ShouldBeNil)
			plantFileHolding(target, "not the store")

			converting := target + storeConvertingSuffix

			_, _, err := openStore(ctx, cfg)
			So(err, ShouldWrap, errConvertKeptBoltNotRegular)

			So(err.Error(), ShouldEqual, ErrDBUnreadable.Error()+" "+pre+" ("+errConvertKeptBoltNotRegular.Error()+
				": is a directory); "+source+" names it, so move it away and put the bbolt file back at "+pre+
				" to resume converting it; it, "+converting+" and "+cfg.dbFile+" have been left untouched")
		})

		Convey("with an interrupted conversion of the target whose kept bbolt file is gone and a file the "+
			"conversion never wrote at the target, an open refuses, naming the db file as configured", func() {
			pre := target + storeBoltPreInfix + convertDevVersion
			source := filepath.Join(target+storeConvertingSuffix, storeConvertSourceFile)
			plantFileHolding(source, filepath.Base(pre))
			plantFileHolding(target, "not the store")

			_, _, err := openStore(ctx, cfg)
			converting := target + storeConvertingSuffix

			So(err, ShouldWrap, errConvertKeptBoltGone)
			So(err.Error(), ShouldEqual, errConvertKeptBoltGone.Error()+": "+source+" names "+pre+", which is not "+
				"there, and "+cfg.dbFile+" is not a bbolt file; put the bbolt file back at "+pre+" to resume "+
				"converting it, or remove "+converting+" if "+cfg.dbFile+" is the database to use; "+converting+
				", "+storeConvertSourceFile+" and "+cfg.dbFile+" are left as they are")
		})

		Convey("with an interrupted conversion of the target whose kept bbolt file is beside it and a file the "+
			"conversion never wrote at the target, an open refuses, naming the db file as configured", func() {
			pre := target + storeBoltPreInfix + convertDevVersion
			plantFileHolding(filepath.Join(target+storeConvertingSuffix, storeConvertSourceFile), filepath.Base(pre))
			plantFileHolding(pre, "kept bbolt file")
			plantFileHolding(target, "not the store")

			_, _, err := openStore(ctx, cfg)
			So(err, ShouldWrap, errConvertDBFileTaken)
			So(err.Error(), ShouldEqual, errConvertDBFileTaken.Error()+": "+cfg.dbFile+"; the bbolt file is left at "+
				pre+" and the conversion in "+target+storeConvertingSuffix+", to resume once whatever is at "+
				cfg.dbFile+" is moved away")
		})

		conveyUnlessRoot("with the target's directory unreadable, a start, a compaction and a read fail naming "+
			"the db file as configured", func() {
			parent := filepath.Dir(target)
			So(os.Chmod(parent, 0), ShouldBeNil)
			Reset(func() { So(os.Chmod(parent, logStoreDirPerm), ShouldBeNil) })

			_, _, err := openStore(ctx, cfg)
			So(err, ShouldWrap, ErrDBUnreadable)
			So(err.Error(), ShouldEqual, ErrDBUnreadable.Error()+" "+cfg.dbFile+" (lstat "+cfg.dbFile+": permission denied); "+
				"it has been left untouched, so resolve the reported problem and start wr again")

			_, err = CompactDBFileStats(cfg.dbFile, "")
			So(err, ShouldWrap, fs.ErrPermission)
			So(err.Error(), ShouldEqual, "stat "+cfg.dbFile+": permission denied")

			err = ReadStore(cfg.dbFile, func(bool, *Job) error { return nil })
			So(err, ShouldWrap, fs.ErrPermission)
			So(err.Error(), ShouldEqual, "stat "+cfg.dbFile+": permission denied")
		})

		Convey("with a directory at the target holding only a file no store writes", func() {
			So(os.Mkdir(target, logStoreDirPerm), ShouldBeNil)
			So(os.WriteFile(filepath.Join(target, "notes.txt"), []byte("notes"), dbFilePermission), ShouldBeNil)

			refusal := errNotStoreOrFile.Error() + ": " + cfg.dbFile + " is not a store directory: it holds " +
				"notes.txt and none of a store's files; it has been left untouched"
			advice := "; move " + cfg.dbFile + " aside or configure another managerdbfile, and start wr again"

			Convey("an open refuses it, naming the db file as configured, not the target", func() {
				_, _, err := openStore(ctx, cfg)
				So(err, ShouldWrap, errNotStoreOrFile)
				So(err.Error(), ShouldEqual, refusal+advice)
			})

			Convey("a development open that wipes refuses it, naming the db file as configured, not the target",
				func() {
					cfg.wipeDevDB = true
					_, _, err := openStore(ctx, cfg)
					So(err, ShouldWrap, errNotStoreOrFile)
					So(err.Error(), ShouldEqual, "wipe development db "+cfg.dbFile+": "+refusal+advice)
				})
		})

		Convey("with a directory at the target holding only a VERSION that names no store format, an open "+
			"refuses it, naming the db file as configured, not the target", func() {
			So(os.Mkdir(target, logStoreDirPerm), ShouldBeNil)
			So(os.WriteFile(filepath.Join(target, storeVersionFile), []byte("other software\n"), dbFilePermission),
				ShouldBeNil)

			_, _, err := openStore(ctx, cfg)
			So(err, ShouldWrap, errNotStoreOrFile)
			So(err.Error(), ShouldEqual, errNotStoreOrFile.Error()+": "+cfg.dbFile+" is not a store directory: "+
				"it holds "+storeVersionFile+" and none of a store's files; it has been left untouched; move "+
				cfg.dbFile+" aside or configure another managerdbfile, and start wr again")
		})

		Convey("with a store of a newer format at the target", func() {
			So(os.Mkdir(target, logStoreDirPerm), ShouldBeNil)
			So(os.WriteFile(filepath.Join(target, storeVersionFile), []byte(storeVersionPrefix+"99\n"),
				dbFilePermission), ShouldBeNil)

			tooNew := fmt.Sprintf("store %s is format 99, but this wr reads up to %d: %s", cfg.dbFile,
				storeVersion, errStoreVersionTooNew)

			Convey("an open fails with errStoreVersionTooNew naming the db file as configured, not the target",
				func() {
					_, _, err := openStore(ctx, cfg)
					So(err, ShouldWrap, errStoreVersionTooNew)
					So(err.Error(), ShouldEqual, tooNew)
				})

			Convey("CompactDBFileStats and ReadStore fail with it naming the db file as given, not the target",
				func() {
					_, err := CompactDBFileStats(cfg.dbFile, "")
					So(err, ShouldWrap, errStoreVersionTooNew)
					So(err.Error(), ShouldEqual, tooNew)

					err = ReadStore(cfg.dbFile, func(bool, *Job) error { return nil })
					So(err, ShouldWrap, errStoreVersionTooNew)
					So(err.Error(), ShouldEqual, tooNew)
				})
		})

		Convey("with a store holding history.bolt at the target", func() {
			s, _ := seededLogStore(ctx, cfg)
			So(s.close(ctx), ShouldBeNil)
			So(os.WriteFile(filepath.Join(target, historyBoltFile), []byte("old history"), dbFilePermission),
				ShouldBeNil)

			refusal := errStoreHistoryBolt.Error() + ": " + cfg.dbFile + " holds " + historyBoltFile +
				"; convert the bbolt file kept beside " + target + " (" + filepath.Base(target) +
				storeBoltPreInfix + "*) again, after moving the store aside"

			Convey("an open fails with errStoreHistoryBolt naming the db file as configured, and the bbolt file "+
				"kept beside the target", func() {
				_, _, err := openStore(ctx, cfg)
				So(err, ShouldWrap, errStoreHistoryBolt)
				So(err.Error(), ShouldEqual, refusal)
			})

			Convey("CompactDBFileStats, ExportStore and ReadStore fail with it naming the db file as given, and "+
				"the bbolt file kept beside the target", func() {
				_, err := CompactDBFileStats(cfg.dbFile, "")
				So(err, ShouldWrap, errStoreHistoryBolt)
				So(err.Error(), ShouldEqual, refusal)

				err = ExportStore(cfg.dbFile, io.Discard)
				So(err, ShouldWrap, errStoreHistoryBolt)
				So(err.Error(), ShouldEqual, refusal)

				err = ReadStore(cfg.dbFile, func(bool, *Job) error { return nil })
				So(err, ShouldWrap, errStoreHistoryBolt)
				So(err.Error(), ShouldEqual, refusal)
			})
		})
	})

	for name, tc := range map[string]struct {
		target func(dir string) string
		errno  syscall.Errno
	}{
		"whose directory path runs through a regular file": {
			target: func(dir string) string {
				afile := filepath.Join(dir, "afile")
				So(os.WriteFile(afile, nil, dbFilePermission), ShouldBeNil)

				return filepath.Join(afile, "sub", "target.db")
			},
			errno: syscall.ENOTDIR,
		},
		"whose directory path loops": {
			target: func(dir string) string {
				So(os.Symlink("loop", filepath.Join(dir, "loop")), ShouldBeNil)

				return filepath.Join(dir, "loop", "target.db")
			},
			errno: syscall.ELOOP,
		},
	} {
		Convey("Given a db file that is a symbolic link to a path "+name, t, func() {
			cfg, _ := logStoreOpenConfig(t)
			target := tc.target(t.TempDir())
			So(os.Symlink(target, cfg.dbFile), ShouldBeNil)

			opening := "open " + cfg.dbFile + ": " + tc.errno.Error()

			Convey("ResolveDBFile fails with its errno, naming the db file as configured", func() {
				_, err := ResolveDBFile(cfg.dbFile)
				So(err, ShouldWrap, tc.errno)
				So(err.Error(), ShouldEqual, opening)
			})

			Convey("a start fails with ErrDBUnreadable naming the db file as configured, with a start's "+
				"advice, leaving the link", func() {
				_, _, err := openStore(ctx, cfg)
				So(err, ShouldWrap, ErrDBUnreadable)
				So(err, ShouldWrap, tc.errno)
				So(err.Error(), ShouldEqual, ErrDBUnreadable.Error()+" "+cfg.dbFile+" ("+opening+"); it has "+
					"been left untouched, so resolve the reported problem and start wr again")
				soLinkTo(cfg.dbFile, target)
			})
		})
	}
}

// truncateByOne cuts the last byte off the file at path, returning the size it
// had.
func truncateByOne(path string) int64 {
	info, err := os.Stat(path)
	So(err, ShouldBeNil)
	So(os.Truncate(path, info.Size()-1), ShouldBeNil)

	return info.Size()
}

// damageWALHeader changes the first byte of the header record of the wal file
// at path, so its header frame fails its CRC but keeps a header's length.
func damageWALHeader(path string) {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	So(err, ShouldBeNil)

	_, err = f.WriteAt([]byte{0xff}, wal.FrameHeader)
	So(err, ShouldBeNil)
	So(f.Close(), ShouldBeNil)
}

// TestStoreWritersRefuseNotRegular proves that each writer of a file under a
// name a store writes, in the store's directory or one wr made for it, refuses
// anything other than a regular file put there since the open checked, and
// writes nothing through it.
func TestStoreWritersRefuseNotRegular(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a store directory", t, func() {
		dir := t.TempDir()

		Convey("writing "+storeVersionFile+" durably through its .tmp", func() {
			version := filepath.Join(dir, storeVersionFile)

			soWritesNoPlanted(t, version+storeTmpExt, func() error { return writeStoreVersion(dir) },
				func() { So(version, shouldNotExist) })
		})

		Convey("a conversion starting its checkpoint", func() {
			soWritesNoPlanted(t, checkpointPath(dir, convertWalFrom), func() error {
				b, err := newStoreBuild(ctx, dir, nil)
				if err != nil {
					return err
				}

				return b.close()
			}, nil)
		})

		Convey("a restore assembling wal file 2 from a part", func() {
			plantFileHolding(filepath.Join(dir, backupPartName(2, 0)), "part")

			soWritesNoPlanted(t, wal.SegmentPath(dir, 2), func() error { return assembleWALParts(dir) }, nil)
		})

		Convey("a download from a directory backup", func() {
			backup := filepath.Join(t.TempDir(), "db_bk")
			plantFileHolding(filepath.Join(backup, storeIdentityFile), "identity")

			local := filepath.Join(dir, backupCheckDownloadName)

			soWritesNoPlanted(t, local, func() error {
				return dirTarget{path: backup}.download(storeIdentityFile, local)
			}, nil)
		})

		Convey("with an S3 backup holding a bbolt file and the copy moved aside beside it", func() {
			key := "bucket/queue.db"
			pre := key + storeBoltPreInfix + convertDevVersion
			fake := &fakeS3Objects{objects: map[string][]byte{key: []byte("bolt"), pre: []byte("bolt"),
				key + "/" + storeIdentityFile: []byte("identity")}}
			target := s3Target{objects: fake, key: key}

			Convey("a download of a backup file", func() {
				local := filepath.Join(dir, backupCheckDownloadName)

				soWritesNoPlanted(t, local, func() error { return target.download(storeIdentityFile, local) },
					nil)
			})

			Convey("a fetch of the bbolt file", func() {
				soWritesNoPlanted(t, filepath.Join(dir, backupDownloadName), func() error {
					_, done, err := target.fetchFile(dir)
					if err != nil {
						return err
					}

					return done()
				}, nil)
			})

			Convey("a comparison with the copy moved aside", func() {
				soWritesNoPlanted(t, filepath.Join(dir, backupPreDownloadName), func() error {
					_, err := target.sameObjects(dir, pre)

					return err
				}, func() { So(filepath.Join(dir, backupDownloadName), shouldNotExist) })
			})
		})
	})
}

// soWritesNoPlanted asserts that write, writing a file at path, fails with
// errStoreNameTaken naming it when each of bkNamesKinds is there, leaving the
// entry and what it points to as planted (see soPlantedLeft), then calls
// soAfter, if not nil.
func soWritesNoPlanted(t *testing.T, path string, write func() error, soAfter func()) {
	t.Helper()

	for _, kind := range bkNamesKinds() {
		Convey("with "+kind.desc+" there, it refuses, naming it, and leaves it", func() {
			outside, entry := plantNotRegular(t, kind, path)

			err := write()
			So(err, ShouldWrap, errStoreNameTaken)
			So(err.Error(), ShouldEqual, errStoreNameTaken.Error()+": "+path+"; move them aside")
			soPlantedLeft(path, entry, outside)

			if soAfter != nil {
				soAfter()
			}
		})
	}
}

// plantNotRegular plants kind at path, given a file outside the store holding
// bkNamesPrecious for a symbolic link to point at, returning that file's path
// and what is at path.
func plantNotRegular(t *testing.T, kind bkNamesKind, path string) (string, bkNamesEntry) {
	t.Helper()

	outside := filepath.Join(t.TempDir(), "outside")
	plantFileHolding(outside, bkNamesPrecious)
	kind.plant(path, outside)

	return outside, bkNamesEntryAt(path)
}

// soPlantedLeft asserts that entry, planted at path by plantNotRegular, and the
// file outside it are as they were, and that nothing was made at the name a
// dangling symbolic link there points to.
func soPlantedLeft(path string, entry bkNamesEntry, outside string) {
	soLeftUntouched(path, entry, outside, []byte(bkNamesPrecious))
	So(outside+".absent", shouldNotExist)
}

// TestStoreOpenDirectoryWithoutVersion proves that a directory at dbFile that
// holds no VERSION is taken for a store that lost it, and restored, only if it
// holds a store's file; one holding only files no store writes is refused and
// left, as develop's bbolt open refused a directory (spec E2).
func TestStoreOpenDirectoryWithoutVersion(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a good backup and a directory at the db file holding a file no store writes", t, func() {
		_, cfg := storeLockSeeded(ctx, t)

		So(os.RemoveAll(cfg.dbFile), ShouldBeNil)
		So(os.Mkdir(cfg.dbFile, dbUnreadableDirMode), ShouldBeNil)
		So(os.WriteFile(filepath.Join(cfg.dbFile, "precious.txt"), []byte("user data"), dbFilePermission),
			ShouldBeNil)

		for _, beside := range []struct{ name, path, content, first string }{
			{"alone", "", "", ""},
			{"and a VERSION.tmp, as a store writes", "VERSION.tmp", "", ""},
			{"and a backup-upload.tmp, as a store stages", backupUploadName, "", ""},
			{"and a directory holding a wal file", filepath.Join("sub", "00000001.wal"), "", ""},
			{"and an x.tmp, which no store writes", "x.tmp", "", ""},
			{"and a VERSION that names no store format, as a source tree has", storeVersionFile, storeOpenForeignVersion,
				storeVersionFile},
			{"and an IDENTITY that is not a store's", storeIdentityFile, "x\n", storeIdentityFile},
			{"and a SOURCE", storeConvertSourceFile, "queue.db.bolt-pre-dev", storeConvertSourceFile},
			{"and a history.bolt", historyBoltFile, "", historyBoltFile},
		} {
			Convey(beside.name+", an open fails saying it is not a store directory, leaving it untouched", func() {
				if beside.path != "" {
					plantFileHolding(filepath.Join(cfg.dbFile, beside.path), beside.content)
				}

				first := cmp.Or(beside.first, "precious.txt")
				soOpenRefusedAsNotStore(ctx, t, cfg, first)
			})
		}

		Convey("and a VERSION that names no store format beside a history.bolt, an open fails saying it is "+
			"not a store directory, not that its history.bolt needs converting", func() {
			plantFileHolding(filepath.Join(cfg.dbFile, storeVersionFile), storeOpenForeignVersion)
			plantFile(filepath.Join(cfg.dbFile, historyBoltFile))

			soOpenRefusedAsNotStore(ctx, t, cfg, storeVersionFile)
		})

		Convey("and a store's VERSION naming a newer format, an open is refused as too new, leaving it", func() {
			plantFileHolding(filepath.Join(cfg.dbFile, storeVersionFile), "wr-store 2\n")

			before := storeDirIdentity(t, cfg.dbFile)

			result := openStoreBounded(ctx, cfg)
			closeOpenResult(ctx, result)

			So(result.err, ShouldWrap, errStoreVersionTooNew)
			So(storeDirIdentity(t, cfg.dbFile), ShouldResemble, before)
		})

		for _, store := range []struct{ name, content string }{
			{storeIdentityFile, strings.Repeat("ab", storeIdentityBytes) + "\n"},
			{recoveryCutsFile, ""},
			{"00000001.wal", ""},
			{"00000002.wal.0000000000000040", ""},
			{"00000001.ckpt", ""},
			{"00000001.hist", ""},
		} {
			Convey("and a store's "+store.name+" after a file no store writes, an open takes it for a damaged "+
				"store but refuses to restore over the other files, leaving it untouched", func() {
				plantFile(filepath.Join(cfg.dbFile, "AAA.txt"))
				plantFileHolding(filepath.Join(cfg.dbFile, store.name), store.content)

				before := storeDirIdentity(t, cfg.dbFile)
				backup := sha256Of(cfg.dbBkFile)

				result := openStoreBounded(ctx, cfg)
				closeOpenResult(ctx, result)

				So(result.s, ShouldBeNil)
				So(result.err, ShouldWrap, errDamagedStoreHoldsForeign)
				So(result.err, ShouldWrap, errStoreCorrupt)
				So(errors.Is(result.err, errNotStoreOrFile), ShouldBeFalse)
				So(result.err.Error(), ShouldContainSubstring, cfg.dbFile+" is a damaged store, but it holds AAA.txt")
				So(storeDirIdentity(t, cfg.dbFile), ShouldResemble, before)
				So(sha256Of(cfg.dbBkFile), ShouldEqual, backup)
				soNoRestoreLeftovers(cfg.dbFile)
			})
		}
	})

	Convey("Given a good backup and a directory at the db file holding a store's wal file and a subdirectory, "+
		"which no store writes, an open takes it for a damaged store but refuses to restore over the "+
		"subdirectory, leaving it untouched", t, func() {
		_, cfg := storeLockSeeded(ctx, t)

		So(os.RemoveAll(cfg.dbFile), ShouldBeNil)
		plantFile(filepath.Join(cfg.dbFile, "00000001.wal"))
		plantFile(filepath.Join(cfg.dbFile, "sub", "precious.txt"))

		before := storeDirIdentity(t, cfg.dbFile)

		result := openStoreBounded(ctx, cfg)
		closeOpenResult(ctx, result)

		So(result.err, ShouldWrap, errDamagedStoreHoldsForeign)
		So(result.err.Error(), ShouldContainSubstring, cfg.dbFile+" is a damaged store, but it holds sub,")
		So(storeDirIdentity(t, cfg.dbFile), ShouldResemble, before)
		soNoRestoreLeftovers(cfg.dbFile)
	})

	Convey("Given a good backup and a directory at the db file holding only an x.tmp, which no store writes, an "+
		"open fails saying it is not a store directory, leaving it untouched", t, func() {
		_, cfg := storeLockSeeded(ctx, t)

		So(os.RemoveAll(cfg.dbFile), ShouldBeNil)
		plantFile(filepath.Join(cfg.dbFile, "x.tmp"))

		soOpenRefusedAsNotStore(ctx, t, cfg, "x.tmp")
	})

	for _, name := range []string{
		"VERSION.tmp", "IDENTITY.tmp", "00000001.hist.tmp", "00000001.ckpt.tmp", backupUploadName,
		backupPreDownloadName, backupDownloadName, backupCheckDownloadName,
	} {
		Convey("Given a directory at the db file holding only "+name+", as a store writes it, an open creates a "+
			"store in it, saying it made a new one", t, func() {
			cfg, _ := logStoreOpenConfig(t)
			plantFile(filepath.Join(cfg.dbFile, name))

			result := openRestoring(ctx, cfg)
			So(result.err, ShouldBeNil)
			So(result.msg, ShouldEqual, "created new empty db file "+cfg.dbFile)
			So(filepath.Join(cfg.dbFile, storeVersionFile), shouldExist)
		})
	}

	Convey("Given a directory at the db file holding only a backup stage, as a tick killed mid-download leaves "+
		"it, an open creates a store in it, removing the stage", t, func() {
		cfg, _ := logStoreOpenConfig(t)
		plantFile(filepath.Join(cfg.dbFile, backupStageName, "x.part.minio"))

		result := openRestoring(ctx, cfg)
		So(result.err, ShouldBeNil)
		So(filepath.Join(cfg.dbFile, storeVersionFile), shouldExist)
		So(filepath.Join(cfg.dbFile, backupStageName), shouldNotExist)
	})

	Convey("Given a good backup and a directory at the db file holding only an empty subdirectory, which "+
		"counts for nothing only in a backup, and a lost+found", t, func() {
		_, cfg := storeLockSeeded(ctx, t)

		So(os.RemoveAll(cfg.dbFile), ShouldBeNil)
		So(os.MkdirAll(filepath.Join(cfg.dbFile, "empty"), logStoreDirPerm), ShouldBeNil)
		So(os.MkdirAll(filepath.Join(cfg.dbFile, "lost+found"), logStoreDirPerm), ShouldBeNil)

		Convey("an open fails saying it is not a store directory, naming the first, leaving it untouched",
			func() {
				soOpenRefusedAsNotStore(ctx, t, cfg, "empty/")
			})
	})

	Convey("Given a good backup and a directory at the db file holding only a lost+found, as a new "+
		"filesystem's mount point does", t, func() {
		_, cfg := storeLockSeeded(ctx, t)

		So(os.RemoveAll(cfg.dbFile), ShouldBeNil)
		plantFile(filepath.Join(cfg.dbFile, "lost+found", "orphan"))

		Convey("an open takes it for a directory holding no store, but fails saying it could not remove it to "+
			"restore the backup, as at a mount point, leaving it and the backup untouched", func() {
			before := storeDirIdentity(t, cfg.dbFile)
			backup := sha256Of(cfg.dbBkFile)

			result := openStoreBounded(ctx, cfg)
			closeOpenResult(ctx, result)

			So(result.s, ShouldBeNil)
			So(result.err, ShouldWrap, ErrDBUnreadable)
			So(errors.Is(result.err, errNotStoreOrFile), ShouldBeFalse)
			So(result.err.Error(), ShouldContainSubstring, "it holds no store, and wr was replacing it with "+
				freshReplacedByBackup+", but could not remove it")
			So(storeDirIdentity(t, cfg.dbFile), ShouldResemble, before)
			So(sha256Of(cfg.dbBkFile), ShouldEqual, backup)
			soNoRestoreLeftovers(cfg.dbFile)
		})
	})
}

// soOpenRefusedAsNotStore asserts that an open of cfg fails with
// errNotStoreOrFile, not errStoreCorrupt, naming cfg.dbFile and foreign, the
// first file in it no store writes, and changes neither dbFile nor its backup.
func soOpenRefusedAsNotStore(ctx context.Context, t *testing.T, cfg storeConfig, foreign string) {
	t.Helper()

	before := storeDirIdentity(t, cfg.dbFile)
	backup := sha256Of(cfg.dbBkFile)

	result := openStoreBounded(ctx, cfg)
	closeOpenResult(ctx, result)

	So(result.s, ShouldBeNil)
	So(result.err, ShouldWrap, errNotStoreOrFile)
	So(errors.Is(result.err, errStoreCorrupt), ShouldBeFalse)
	So(errors.Is(result.err, errStoreHistoryBolt), ShouldBeFalse)
	So(result.err.Error(), ShouldContainSubstring, cfg.dbFile+" is not a store directory: it holds "+foreign+
		" and none of a store's files; it has been left untouched")
	So(result.msg, ShouldBeBlank)
	So(storeDirIdentity(t, cfg.dbFile), ShouldResemble, before)
	So(sha256Of(cfg.dbBkFile), ShouldEqual, backup)
	soNoRestoreLeftovers(cfg.dbFile)
}

func TestStoreOpenRefusesHistoryBolt(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a closed log store holding history.bolt, as a pre-release wr's conversion left it, and a "+
		"backup directory", t, func() {
		cfg, _ := logStoreOpenConfig(t)
		closedLogStoreWithBackup(ctx, cfg)
		So(os.WriteFile(filepath.Join(cfg.dbFile, historyBoltFile), []byte("old history"), dbFilePermission),
			ShouldBeNil)

		before := storeDirIdentity(t, cfg.dbFile)

		Convey("an open fails with errStoreHistoryBolt naming it, restores nothing and changes nothing", func() {
			_, _, err := openStore(ctx, cfg)
			So(err, ShouldWrap, errStoreHistoryBolt)
			So(errors.Is(err, errStoreCorrupt), ShouldBeFalse)
			So(err.Error(), ShouldEqual, errStoreHistoryBolt.Error()+": "+cfg.dbFile+" holds "+historyBoltFile+
				"; convert the bbolt file kept beside it ("+filepath.Base(cfg.dbFile)+storeBoltPreInfix+
				"*) again, after moving the store aside")
			So(storeDirIdentity(t, cfg.dbFile), ShouldResemble, before)
			soNoRestoreLeftovers(cfg.dbFile)
		})

		Convey("whose VERSION names no format, an open still fails with errStoreHistoryBolt, not as a corrupt "+
			"store, and restores nothing over history.bolt", func() {
			So(os.WriteFile(filepath.Join(cfg.dbFile, storeVersionFile), []byte("wr-store x\n"),
				dbFilePermission), ShouldBeNil)

			damaged := storeDirIdentity(t, cfg.dbFile)
			backup := storeDirIdentity(t, cfg.dbBkFile)

			result := openStoreBounded(ctx, cfg)
			closeOpenResult(ctx, result)

			So(result.s, ShouldBeNil)
			So(result.err, ShouldWrap, errStoreHistoryBolt)
			So(errors.Is(result.err, errStoreCorrupt), ShouldBeFalse)
			So(result.msg, ShouldBeBlank)
			So(storeDirIdentity(t, cfg.dbFile), ShouldResemble, damaged)
			So(storeDirIdentity(t, cfg.dbBkFile), ShouldResemble, backup)
			soNoRestoreLeftovers(cfg.dbFile)
		})

		Convey("whose VERSION is missing, an open fails with errStoreHistoryBolt naming it, not as a corrupt "+
			"store, and restores nothing over history.bolt", func() {
			So(os.Remove(filepath.Join(cfg.dbFile, storeVersionFile)), ShouldBeNil)

			soRefusedHistoryBoltUnchanged := func() {
				damaged := storeDirIdentity(t, cfg.dbFile)

				result := openStoreBounded(ctx, cfg)
				closeOpenResult(ctx, result)

				So(result.s, ShouldBeNil)
				So(result.err, ShouldWrap, errStoreHistoryBolt)
				So(errors.Is(result.err, errStoreCorrupt), ShouldBeFalse)
				So(result.err.Error(), ShouldStartWith, errStoreHistoryBolt.Error()+": "+cfg.dbFile+" holds "+
					historyBoltFile+";")
				So(result.msg, ShouldBeBlank)
				So(storeDirIdentity(t, cfg.dbFile), ShouldResemble, damaged)
				soNoRestoreLeftovers(cfg.dbFile)
			}

			Convey("with its backup, leaving the backup as it was", func() {
				backup := storeDirIdentity(t, cfg.dbBkFile)

				soRefusedHistoryBoltUnchanged()
				So(storeDirIdentity(t, cfg.dbBkFile), ShouldResemble, backup)
			})

			Convey("with no backup", func() {
				cfg.dbBkFile = filepath.Join(t.TempDir(), "absent")

				soRefusedHistoryBoltUnchanged()
			})
		})
	})
}

func TestStoreNotStoreDirectoryAdvice(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a directory holding a VERSION that names no store format and a file no store writes", t, func() {
		dir := filepath.Join(t.TempDir(), "src")
		plantFileHolding(filepath.Join(dir, storeVersionFile), storeOpenForeignVersion)
		plantFile(filepath.Join(dir, "precious.txt"))

		before := storeDirIdentity(t, dir)
		refusal := dir + " is not a store directory: it holds " + storeVersionFile + " and none of a store's " +
			"files; it has been left untouched"

		for _, use := range []struct {
			name string
			fn   func() error
		}{
			{"a compaction", func() error {
				_, err := CompactDBFileStats(dir, "")

				return err
			}},
			{"an export", func() error { return ExportStore(dir, io.Discard) }},
			{"a read", func() error { return ReadStore(dir, func(bool, *Job) error { return nil }) }},
		} {
			Convey(use.name+" fails saying it is not a store directory, with no advice about starting wr",
				func() {
					err := use.fn()
					So(err, ShouldWrap, errNotStoreOrFile)
					So(err.Error(), ShouldContainSubstring, refusal)
					So(err.Error(), ShouldNotContainSubstring, "start wr again")
					So(err.Error(), ShouldNotContainSubstring, "managerdbfile")
					So(err.Error(), ShouldNotContainSubstring, "nor a regular file")
					So(storeDirIdentity(t, dir), ShouldResemble, before)
				})
		}

		Convey("a manager start fails saying so, and to move it aside or configure another managerdbfile, "+
			"and start wr again", func() {
			result := openStoreBounded(ctx, storeConfig{dbFile: dir, deployment: internal.Development})
			closeOpenResult(ctx, result)

			So(result.err, ShouldWrap, errNotStoreOrFile)
			So(result.err.Error(), ShouldContainSubstring, refusal+"; move "+dir+" aside or configure another "+
				"managerdbfile, and start wr again")
			So(result.err.Error(), ShouldNotContainSubstring, "nor a regular file")
			So(storeDirIdentity(t, dir), ShouldResemble, before)
		})
	})
}

func TestStoreOpenRefusesLeftoversNotWrs(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	leftovers := []struct {
		suffix  string
		fileToo bool
	}{
		{storeConvertingSuffix, false}, {storeRestoringSuffix, false}, {storeCorruptSuffix, true},
	}

	kinds := []struct {
		name    string
		plant   func(path string)
		regular bool
	}{
		{storeWipePipeKind, func(path string) { So(syscall.Mkfifo(path, dbFilePermission), ShouldBeNil) }, false},
		{storeWipeSocketKind, func(path string) { plantSocket("", path) }, false},
		{storeLinkToDirKind, func(path string) { So(os.Symlink(t.TempDir(), path), ShouldBeNil) },
			false},
		{"a regular file", func(path string) { plantFileHolding(path, "precious") }, true},
	}

	refusal := func(path string, fileToo bool) string {
		what := " is not a directory, the only thing wr leaves there"
		if fileToo {
			what = " is neither a directory nor a regular file, the only things wr leaves there"
		}

		return errLeftoverNotWrs.Error() + ": " + path + what + "; it has been left untouched, so move it aside"
	}

	for _, leftover := range leftovers {
		for _, kind := range kinds {
			if kind.regular && leftover.fileToo {
				continue
			}

			Convey("Given a closed log store with a backup, and "+kind.name+" at its db file plus "+
				leftover.suffix+", beside the other leftover directories wr makes", t, func() {
				cfg, dir := logStoreOpenConfig(t)
				closedLogStoreWithBackup(ctx, cfg)

				for _, other := range leftovers {
					if other.suffix != leftover.suffix {
						plantFileHolding(filepath.Join(cfg.dbFile+other.suffix, "precious.txt"), "precious")
					}
				}

				path := cfg.dbFile + leftover.suffix
				kind.plant(path)

				before := storeDirIdentity(t, dir)

				soRefused := func(err error, advice string) {
					So(err, ShouldWrap, errLeftoverNotWrs)
					So(err.Error(), ShouldEqual, refusal(path, leftover.fileToo)+advice)
					So(errors.Is(err, errStoreCorrupt), ShouldBeFalse)
					So(storeDirIdentity(t, dir), ShouldResemble, before)
				}

				Convey("a manager start fails naming it, removing nothing", func() {
					result := openStoreBounded(ctx, cfg)
					closeOpenResult(ctx, result)

					soRefused(result.err, " and start wr again")
				})

				Convey("compacting fails naming it, removing nothing", func() {
					_, err := CompactDBFileStats(cfg.dbFile, "")
					soRefused(err, "")
				})
			})
		}
	}

	for _, kind := range kinds {
		if kind.regular {
			continue
		}

		Convey("Given a backup, no db file, and "+kind.name+" at the db file plus "+storeCorruptSuffix, t,
			func() {
				cfg, dir := logStoreOpenConfig(t)
				closedLogStoreWithBackup(ctx, cfg)
				So(os.RemoveAll(cfg.dbFile), ShouldBeNil)

				path := cfg.dbFile + storeCorruptSuffix
				kind.plant(path)

				before := storeDirIdentity(t, dir)

				Convey("a manager start fails naming it, putting nothing back, restoring nothing and removing "+
					"nothing", func() {
					result := openStoreBounded(ctx, cfg)
					closeOpenResult(ctx, result)

					So(result.err, ShouldWrap, errLeftoverNotWrs)
					So(result.err.Error(), ShouldEqual, refusal(path, true)+" and start wr again")
					So(storeDirIdentity(t, dir), ShouldResemble, before)
				})
			})
	}

	for _, leftover := range leftovers[:2] {
		for _, kind := range kinds {
			Convey("Given no db file, the store a restore set aside at its plus "+storeCorruptSuffix+", and "+
				kind.name+" at its plus "+leftover.suffix, t, func() {
				cfg, dir := logStoreOpenConfig(t)
				closedLogStoreWithBackup(ctx, cfg)
				So(os.Rename(cfg.dbFile, cfg.dbFile+storeCorruptSuffix), ShouldBeNil)

				path := cfg.dbFile + leftover.suffix
				kind.plant(path)

				before := storeDirIdentity(t, dir)

				Convey("a manager start fails naming it before putting the store back", func() {
					result := openStoreBounded(ctx, cfg)
					closeOpenResult(ctx, result)

					So(result.err, ShouldWrap, errLeftoverNotWrs)
					So(result.err.Error(), ShouldEqual, refusal(path, false)+" and start wr again")
					So(storeDirIdentity(t, dir), ShouldResemble, before)
				})
			})
		}
	}

	Convey("Given a closed log store with a regular file at its db file plus "+storeCorruptSuffix+
		", as a restore of a bbolt file sets one aside", t, func() {
		cfg, _ := logStoreOpenConfig(t)
		closedLogStoreWithBackup(ctx, cfg)
		plantFileHolding(cfg.dbFile+storeCorruptSuffix, "bbolt")

		Convey("a manager start removes it and opens the store", func() {
			result := openStoreBounded(ctx, cfg)
			closeOpenResult(ctx, result)

			So(result.err, ShouldBeNil)
			soNoRestoreLeftovers(cfg.dbFile)
		})
	})
}

func TestStorePutBackSetAsideDBNotWrs(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	kinds := []struct {
		name  string
		plant func(path string)
		dir   bool
	}{
		{storeWipePipeKind, func(path string) { So(syscall.Mkfifo(path, dbFilePermission), ShouldBeNil) }, false},
		{storeWipeSocketKind, func(path string) { plantSocket("", path) }, false},
		{storeLinkToDirKind, func(path string) { So(os.Symlink(t.TempDir(), path), ShouldBeNil) },
			false},
		{"a symbolic link to a regular file", func(path string) {
			target := filepath.Join(t.TempDir(), "db")
			plantFileHolding(target, "bbolt")
			So(os.Symlink(target, path), ShouldBeNil)
		}, false},
		{storeWipeDirKind, func(path string) { plantFileHolding(filepath.Join(path, "precious.txt"), "precious") }, true},
	}

	for _, setAside := range []struct {
		suffix string
		dirOK  bool
		what   string
	}{
		{storeCorruptSuffix, true, " is neither a directory nor a regular file, the only things wr leaves there"},
		{SyncedDBSuffix, false, " is not a regular file, the only thing wr leaves there"},
	} {
		for _, kind := range kinds {
			if kind.dir && setAside.dirOK {
				continue
			}

			Convey("Given no db file and "+kind.name+" at the db file plus "+setAside.suffix, t, func() {
				dir := t.TempDir()
				dbFile := filepath.Join(dir, "queue.db")
				path := dbFile + setAside.suffix
				kind.plant(path)

				before := storeDirIdentity(t, dir)
				refusal := errLeftoverNotWrs.Error() + ": " + path + setAside.what +
					"; it has been left untouched, so move it aside"

				Convey("PutBackSetAsideDB, as a cloud deploy calls it, fails naming it and puts nothing back",
					func() {
						err := PutBackSetAsideDB(ctx, dbFile)
						So(err, ShouldWrap, errLeftoverNotWrs)
						So(err.Error(), ShouldEqual, refusal)
						So(storeDirIdentity(t, dir), ShouldResemble, before)
					})

				Convey("a manager start fails naming it, putting nothing back and creating no store", func() {
					cfg := storeConfig{dbFile: dbFile, dbBkFile: filepath.Join(dir, "absent"),
						deployment: internal.Development}
					plantFile(dbFile + storeLockSuffix)

					before = storeDirIdentity(t, dir)

					result := openStoreBounded(ctx, cfg)
					closeOpenResult(ctx, result)

					So(result.err, ShouldWrap, errLeftoverNotWrs)
					So(result.err.Error(), ShouldEqual, refusal+" and start wr again")
					So(storeDirIdentity(t, dir), ShouldResemble, before)
				})
			})
		}
	}

	Convey("Given a db file and a named pipe at the db file plus "+SyncedDBSuffix+", which nothing puts back", t,
		func() {
			dir := t.TempDir()
			dbFile := filepath.Join(dir, "queue.db")
			plantFileHolding(dbFile, "db")
			So(syscall.Mkfifo(dbFile+SyncedDBSuffix, dbFilePermission), ShouldBeNil)

			before := storeDirIdentity(t, dir)

			Convey("PutBackSetAsideDB does nothing and returns no error", func() {
				So(PutBackSetAsideDB(ctx, dbFile), ShouldBeNil)
				So(storeDirIdentity(t, dir), ShouldResemble, before)
			})
		})
}

func TestStorePutBackSetAsideDBOverEmpty(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a db file that is a symbolic link to an empty file, and a regular file at the link plus "+
		SyncedDBSuffix+", PutBackSetAsideDB leaves both, as a teardown leaves its "+SyncedDBSuffix+" file beside "+
		"the link's target, not the link", t, func() {
		dir := t.TempDir()
		target := filepath.Join(dir, "target.db")
		plantFile(target)

		dbFile := filepath.Join(dir, "queue.db")
		So(os.Symlink(target, dbFile), ShouldBeNil)
		plantFileHolding(dbFile+SyncedDBSuffix, "remote database")

		So(PutBackSetAsideDB(ctx, dbFile), ShouldBeNil)

		soLinkTo(dbFile, target)
		soEmptyRegularFile(target)

		content, err := os.ReadFile(dbFile + SyncedDBSuffix)
		So(err, ShouldBeNil)
		So(string(content), ShouldEqual, "remote database")
	})

	Convey("Given a db file that is a symbolic link to a path in another directory, and a regular file at "+
		"that path plus "+SyncedDBSuffix+", as a teardown killed between its renames leaves them", t, func() {
		dir := t.TempDir()
		target := filepath.Join(t.TempDir(), "target.db")
		dbFile := filepath.Join(dir, "queue.db")
		So(os.Symlink(target, dbFile), ShouldBeNil)
		plantFileHolding(target+SyncedDBSuffix, "remote database")

		soPutBackAtTarget := func() {
			logged := clog.ToBufferAtLevel("warn")

			defer clog.ToDefault()

			So(PutBackSetAsideDB(ctx, dbFile), ShouldBeNil)
			So(logged.String(), ShouldContainSubstring, "db="+dbFile+" ")

			soLinkTo(dbFile, target)

			content, err := os.ReadFile(target)
			So(err, ShouldBeNil)
			So(string(content), ShouldEqual, "remote database")
			So(target+SyncedDBSuffix, shouldNotExist)
			So(besideDBFile(dbFile), ShouldResemble, []string{filepath.Base(dbFile)})
		}

		Convey("and nothing at that path, PutBackSetAsideDB puts the "+SyncedDBSuffix+" file back there, "+
			"keeping the link", func() {
			soPutBackAtTarget()
		})

		Convey("and an empty file at that path, PutBackSetAsideDB puts the "+SyncedDBSuffix+" file back in "+
			"its place, keeping the link", func() {
			plantFile(target)
			soPutBackAtTarget()
		})
	})

	Convey("Given an empty db file and a regular file at the db file plus "+SyncedDBSuffix+", as a teardown "+
		"killed between its backup and its rename leaves them, PutBackSetAsideDB puts the "+SyncedDBSuffix+
		" file back in place of the empty one", t, func() {
		dir := t.TempDir()
		dbFile := filepath.Join(dir, "queue.db")
		plantFile(dbFile)
		plantFileHolding(dbFile+SyncedDBSuffix, "remote database")

		So(PutBackSetAsideDB(ctx, dbFile), ShouldBeNil)

		content, err := os.ReadFile(dbFile)
		So(err, ShouldBeNil)
		So(string(content), ShouldEqual, "remote database")
		So(dbFile+SyncedDBSuffix, shouldNotExist)
	})
}
