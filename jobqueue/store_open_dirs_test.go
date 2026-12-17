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
	"archive/tar"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/VertebrateResequencing/wr/clog"
	"github.com/VertebrateResequencing/wr/internal"
	. "github.com/smartystreets/goconvey/convey"
)

// storeOpenKeptDirMode is the mode of an operator's empty directory at the
// db file, which no store directory is made with.
const storeOpenKeptDirMode = os.FileMode(0o711)

const (
	// storeOpenNothingDir names, in these tests, a directory at the db file
	// holding nothing.
	storeOpenNothingDir = "a directory holding nothing"

	// storeOpenVersionTmpData is what these tests write to a VERSION.tmp, as a
	// store cut short writing its VERSION leaves it.
	storeOpenVersionTmpData = "wr-st"

	// storeOpenUpFromX names, relatively, the working directory, going into
	// its subdirectory "x" and up out of it.
	storeOpenUpFromX = "x/.."
)

func TestStoreOpenCorruptBesideDirectory(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a log store set aside as .corrupt by a restore interrupted between its renames, "+
		"with no backup", t, func() {
		f := newRestoreFixture(ctx, t)
		f.cfg.dbBkFile = filepath.Join(f.dir, "absent")
		corrupt := f.cfg.dbFile + storeCorruptSuffix
		So(os.Rename(f.cfg.dbFile, corrupt), ShouldBeNil)

		corruptBefore := storeDirIdentity(t, corrupt)

		soRefusedKeepingBoth := func(result storeOpenResult) {
			So(result.err, ShouldWrap, errCorruptBesideDBFile)
			So(result.err.Error(), ShouldContainSubstring, f.cfg.dbFile+" and "+corrupt)
			So(storeDirIdentity(t, corrupt), ShouldResemble, corruptBefore)
		}

		for name, content := range map[string]map[string]string{
			storeOpenNothingDir:                          {},
			"a directory holding only a VERSION.tmp":     {storeVersionFile + storeTmpExt: storeOpenVersionTmpData},
			"a directory holding a file no store writes": {"notes.txt": "mine"},
		} {
			Convey("and "+name+" made at its db file since, an open fails naming both, removing "+
				"neither", func() {
				So(os.Mkdir(f.cfg.dbFile, logStoreDirPerm), ShouldBeNil)

				for file, data := range content {
					plantFileHolding(filepath.Join(f.cfg.dbFile, file), data)
				}

				dbBefore := dirEntryNames(f.cfg.dbFile)
				restoring := f.cfg.dbFile + storeRestoringSuffix
				So(os.Mkdir(restoring, logStoreDirPerm), ShouldBeNil)

				soRefusedKeepingBoth(openRestoring(ctx, f.cfg))
				So(dirEntryNames(f.cfg.dbFile), ShouldResemble, dbBefore)

				for file, data := range content {
					got, err := os.ReadFile(filepath.Join(f.cfg.dbFile, file))
					So(err, ShouldBeNil)
					So(string(got), ShouldEqual, data)
				}

				So(restoring, shouldExist)
			})
		}

		conveyUnlessRoot("and a store directory whose IDENTITY cannot be read made at its db file since, an open "+
			"fails with that read's error, removing neither", func() {
			So(os.Mkdir(f.cfg.dbFile, logStoreDirPerm), ShouldBeNil)

			identity := filepath.Join(f.cfg.dbFile, storeIdentityFile)
			plantFileHolding(identity, "0123456789abcdef0123456789abcdef\n")
			So(os.Chmod(identity, 0), ShouldBeNil)

			Reset(func() { So(os.Chmod(identity, dbFilePermission), ShouldBeNil) })

			result := openRestoring(ctx, f.cfg)
			So(result.err, ShouldWrap, ErrDBUnreadable)
			So(storeDirIdentity(t, corrupt), ShouldResemble, corruptBefore)
		})

		Convey("and a compaction of an empty directory made at its db file since fails naming both, removing "+
			"neither", func() {
			So(os.Mkdir(f.cfg.dbFile, logStoreDirPerm), ShouldBeNil)

			_, err := CompactDBFileStats(f.cfg.dbFile, "")
			So(err, ShouldWrap, errCorruptBesideDBFile)
			So(storeDirIdentity(t, corrupt), ShouldResemble, corruptBefore)
		})
	})
}

func TestStoreDBFileTrailingSlash(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a log store held open at its db file", t, func() {
		withStoreLockOpenTimeout()

		cfg, _ := logStoreOpenConfig(t)
		closedLogStoreWithBackup(ctx, cfg)

		// the holder's folder would fold what its open recovered into its
		// history segments while the other opens are tried.
		pauseLogFolder()

		holder, err := openLogStoreLocked(ctx, cfg)
		So(err, ShouldBeNil)

		Reset(func() { So(holder.close(ctx), ShouldBeNil) })

		slashed := cfg.dbFile + "/"
		inStoreLock := filepath.Join(cfg.dbFile, storeLockSuffix)

		Convey("a second open of it configured with a trailing slash fails with ErrDBLocked, making no lock "+
			"in the store", func() {
			second := cfg
			second.dbFile = slashed

			result := openStoreBounded(ctx, second)
			closeOpenResult(ctx, result)

			So(result.err, ShouldWrap, ErrDBLocked)
			So(inStoreLock, shouldNotExist)
		})

		Convey("a compaction, an export and a read of it with a trailing slash each fail with ErrDBLocked, "+
			"making no lock in the store", func() {
			_, err = CompactDBFileStats(slashed, "")
			So(err, ShouldWrap, ErrDBLocked)

			So(ExportStore(slashed, io.Discard), ShouldWrap, ErrDBLocked)
			So(ReadStore(slashed, func(bool, *Job) error { return nil }), ShouldWrap, ErrDBLocked)
			So(inStoreLock, shouldNotExist)
		})
	})

	Convey("Given no db file, configured with a trailing slash", t, func() {
		cfg, dir := logStoreOpenConfig(t)
		clean := cfg.dbFile
		cfg.dbFile += "/"
		cfg.dbBkFile = filepath.Join(dir, "absent")

		Convey("an open makes the store with its lock beside it, naming it without the slash", func() {
			result := openRestoring(ctx, cfg)
			So(result.err, ShouldBeNil)
			So(result.msg, ShouldEqual, "created new empty db file "+clean)
			So(clean+storeLockSuffix, shouldExist)
			So(filepath.Join(clean, storeLockSuffix), shouldNotExist)
		})

		Convey("with a .corrupt beside it, PutBackSetAsideDB puts it back", func() {
			corrupt := clean + storeCorruptSuffix
			plantFileHolding(corrupt, "set aside")

			So(PutBackSetAsideDB(ctx, cfg.dbFile), ShouldBeNil)
			So(corrupt, shouldNotExist)

			data, err := os.ReadFile(clean)
			So(err, ShouldBeNil)
			So(string(data), ShouldEqual, "set aside")
		})

		Convey("ResolveDBFile gives it without the slash", func() {
			resolved, err := ResolveDBFile(cfg.dbFile)
			So(err, ShouldBeNil)
			So(resolved, ShouldEqual, clean)
		})
	})

	Convey("Given no db file and a backup directory configured with a trailing slash", t, func() {
		f := newRestoreFixture(ctx, t)
		So(os.RemoveAll(f.cfg.dbFile), ShouldBeNil)
		f.cfg.dbBkFile = f.backupDir + "/"

		Convey("an open restores it, naming the backup without the slash", func() {
			result := openRestoring(ctx, f.cfg)
			soRestored(result, f.backup)
			So(result.msg, ShouldEqual, "recreated missing db file "+f.cfg.dbFile+" from backup directory "+
				f.backupDir)
		})
	})
}

func TestStoreDBFileDotDotAfterLinkedDir(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a db file configured as an absolute path going up out of a linked directory", t, func() {
		cfg, root := logStoreOpenConfig(t)
		sub := filepath.Join(root, "real", "sub")
		So(os.MkdirAll(sub, 0o700), ShouldBeNil)
		So(os.Mkdir(filepath.Join(root, "data"), 0o700), ShouldBeNil)
		So(os.Symlink(sub, filepath.Join(root, "data", "link")), ShouldBeNil)

		cfg.dbFile = filepath.Join(root, "data", "link") + "/../wrdb"
		cfg.dbBkFile = filepath.Join(root, "absent")
		reached := filepath.Join(root, "real", "wrdb")
		lexical := filepath.Join(root, "data", "wrdb")

		Convey("ResolveDBFile, with or without a trailing slash, names the file the kernel reaches", func() {
			plantFileHolding(cfg.dbFile, "db")

			want, err := os.Stat(reached)
			So(err, ShouldBeNil)

			for _, dbFile := range []string{cfg.dbFile, cfg.dbFile + "/"} {
				resolved, errr := ResolveDBFile(dbFile)
				So(errr, ShouldBeNil)

				got, errs := os.Stat(resolved)
				So(errs, ShouldBeNil)
				So(os.SameFile(got, want), ShouldBeTrue)
			}

			t.Chdir(root)

			resolved, err := ResolveDBFile(filepath.Join("data", "link") + "/../wrdb")
			So(err, ShouldBeNil)
			So(filepath.IsAbs(resolved), ShouldBeTrue)

			got, err := os.Stat(resolved)
			So(err, ShouldBeNil)
			So(os.SameFile(got, want), ShouldBeTrue)
		})

		Convey("an open makes the store, and its lock beside it, where the kernel reaches it", func() {
			result := openRestoring(ctx, cfg)
			So(result.err, ShouldBeNil)

			So(filepath.Join(reached, storeVersionFile), shouldExist)
			So(reached+storeLockSuffix, shouldExist)
			So(lexical, shouldNotExist)
			So(lexical+storeLockSuffix, shouldNotExist)
		})

		Convey("with a store there, an export, a read and a compaction of it work on that store", func() {
			reachedCfg := cfg
			reachedCfg.dbFile = reached
			closedLogStoreWithBackup(ctx, reachedCfg)

			So(ExportStore(cfg.dbFile, io.Discard), ShouldBeNil)

			read := 0

			So(ReadStore(cfg.dbFile, func(bool, *Job) error {
				read++

				return nil
			}), ShouldBeNil)
			So(read, ShouldEqual, 1)

			_, err := CompactDBFileStats(cfg.dbFile, "")
			So(err, ShouldBeNil)
			So(lexical, shouldNotExist)
		})

		Convey("with a store there whose files it cannot use, an open's error names them under the db file "+
			"as configured, not under the path its \"..\" cleans to as text", func() {
			reachedCfg := cfg
			reachedCfg.dbFile = reached
			closedLogStoreWithBackup(ctx, reachedCfg)
			So(os.RemoveAll(cfg.dbBkFile), ShouldBeNil)

			configuredVersion := cfg.dbFile + "/" + storeVersionFile
			version := filepath.Join(reached, storeVersionFile)

			conveyUnlessRoot("an unreadable VERSION", func() {
				So(os.Chmod(version, 0), ShouldBeNil)

				result := openRestoring(ctx, cfg)
				So(result.err, ShouldWrap, fs.ErrPermission)
				So(result.err.Error(), ShouldContainSubstring, configuredVersion)
				So(result.err.Error(), ShouldNotContainSubstring, lexical)
			})

			for file, content := range map[string]string{
				storeVersionFile:  "not a version\n",
				storeIdentityFile: "not an identity\n",
			} {
				Convey("a "+file+" holding "+strings.TrimSpace(content), func() {
					So(os.WriteFile(filepath.Join(reached, file), []byte(content), dbFilePermission), ShouldBeNil)

					result := openRestoring(ctx, cfg)
					So(result.err, ShouldNotBeNil)
					So(result.err.Error(), ShouldContainSubstring, cfg.dbFile+"/"+file)
					So(result.err.Error(), ShouldNotContainSubstring, lexical)
				})
			}

			Convey("a VERSION that is a directory", func() {
				So(os.Remove(version), ShouldBeNil)
				So(os.Mkdir(version, logStoreDirPerm), ShouldBeNil)

				result := openRestoring(ctx, cfg)
				So(result.err, ShouldNotBeNil)
				So(result.err.Error(), ShouldContainSubstring, configuredVersion)
				So(result.err.Error(), ShouldNotContainSubstring, lexical)
			})
		})
	})

	Convey("Given a log store held open at the path a db file going up out of a linked directory reaches", t,
		func() {
			withStoreLockOpenTimeout()

			cfg, root := logStoreOpenConfig(t)
			sub := filepath.Join(root, "real", "sub")
			So(os.MkdirAll(sub, 0o700), ShouldBeNil)
			So(os.Mkdir(filepath.Join(root, "data"), 0o700), ShouldBeNil)

			link := filepath.Join(root, "data", "link")
			So(os.Symlink(sub, link), ShouldBeNil)

			cfg.dbFile = filepath.Join(root, "real", "wrdb")
			closedLogStoreWithBackup(ctx, cfg)
			pauseLogFolder()

			holder, err := openLogStoreLocked(ctx, cfg)
			So(err, ShouldBeNil)

			Reset(func() { So(holder.close(ctx), ShouldBeNil) })

			So(os.Mkdir(filepath.Join(cfg.dbFile, "x"), logStoreDirPerm), ShouldBeNil)

			before := dirEntryNames(cfg.dbFile)

			spellings := []string{
				link + "/../wrdb/.",
				cfg.dbFile + "/x/..",
				link + "/../wrdb/x/..",
			}

			Convey("an open, a compaction, an export and a read of it, named with a trailing \".\" or \"..\", "+
				"each fail with ErrDBLocked, making no lock in the store", func() {
				for _, dbFile := range spellings {
					second := cfg
					second.dbFile = dbFile

					result := openStoreBounded(ctx, second)
					closeOpenResult(ctx, result)
					So(result.err, ShouldWrap, ErrDBLocked)

					_, err = CompactDBFileStats(dbFile, "")
					So(err, ShouldWrap, ErrDBLocked)

					So(ExportStore(dbFile, io.Discard), ShouldWrap, ErrDBLocked)
					So(ReadStore(dbFile, func(bool, *Job) error { return nil }), ShouldWrap, ErrDBLocked)
				}

				So(dirEntryNames(cfg.dbFile), ShouldResemble, before)
				So(dirEntryNames(filepath.Join(cfg.dbFile, "x")), ShouldBeEmpty)
			})
		})

	Convey("Given a backup directory configured as an absolute path going up out of a linked directory", t,
		func() {
			withManualBackupTicks()

			cfg := incBackupConfig(t, internal.Production)
			root := filepath.Dir(cfg.dbFile)
			sub := filepath.Join(root, "real", "sub")
			So(os.MkdirAll(sub, 0o700), ShouldBeNil)
			So(os.Mkdir(filepath.Join(root, "data"), 0o700), ShouldBeNil)
			So(os.Symlink(sub, filepath.Join(root, "data", "link")), ShouldBeNil)

			cfg.dbBkFile = filepath.Join(root, "data", "link") + "/../bk/"
			reached := filepath.Join(root, "real", "bk")

			Convey("a tick backs up to, and an open restores from, the directory the kernel reaches", func() {
				s, err := openLogStoreLocked(ctx, cfg)
				So(err, ShouldBeNil)

				addIncTestJobs(ctx, s, "dotdot backup", 2)
				So(s.backupTick(), ShouldBeNil)
				So(s.close(ctx), ShouldBeNil)

				So(filepath.Join(reached, storeVersionFile), shouldExist)
				So(filepath.Join(root, "data", "bk"), shouldNotExist)

				So(os.RemoveAll(cfg.dbFile), ShouldBeNil)

				result := openRestoring(ctx, cfg)
				So(result.err, ShouldBeNil)
				So(result.msg, ShouldStartWith, "recreated missing db file "+cfg.dbFile+" from backup")
			})
		})

	Convey("Given a backup directory going up out of a link whose target is missing at open, beside a directory "+
		"of the name it cleans to as text", t, func() {
		withManualBackupTicks()

		cfg := incBackupConfig(t, internal.Production)
		root := filepath.Dir(cfg.dbFile)
		sub := filepath.Join(root, "mnt", "sub")
		So(os.Mkdir(filepath.Join(root, "mnt"), 0o700), ShouldBeNil)
		So(os.Mkdir(filepath.Join(root, "data"), 0o700), ShouldBeNil)
		So(os.Symlink(sub, filepath.Join(root, "data", "link")), ShouldBeNil)

		lexical := filepath.Join(root, "data", "bk")
		So(os.Mkdir(lexical, 0o700), ShouldBeNil)

		cfg.dbBkFile = filepath.Join(root, "data", "link") + "/../bk"
		reached := filepath.Join(root, "mnt", "bk")

		s, err := openLogStoreLocked(ctx, cfg)
		So(err, ShouldBeNil)

		So(os.Mkdir(sub, 0o700), ShouldBeNil)

		Convey("once the target appears, a tick backs up to, and an open restores from, the directory the "+
			"kernel reaches, writing nothing to the other", func() {
			So(os.MkdirAll(filepath.Join(reached, "empty"), 0o700), ShouldBeNil)

			addIncTestJobs(ctx, s, "dotdot later", 2)
			So(s.backupTick(), ShouldBeNil)

			So(s.checkpoint(), ShouldBeNil)
			So(s.backupTick(), ShouldBeNil)

			oldCkpt := filepath.Base(checkpointPath("", s.checkpointFrom()))
			So(filepath.Join(reached, oldCkpt), shouldExist)
			plantFileHolding(filepath.Join(lexical, oldCkpt), "not this backup's")

			addIncTestJobs(ctx, s, "dotdot later again", 2)
			So(s.checkpoint(), ShouldBeNil)
			So(s.sealNow(), ShouldBeNil)
			So(s.backupTick(), ShouldBeNil)
			So(s.close(ctx), ShouldBeNil)

			So(filepath.Join(reached, storeVersionFile), shouldExist)
			So(filepath.Join(reached, oldCkpt), shouldNotExist)
			So(dirEntryNames(lexical), ShouldResemble, []string{oldCkpt})

			So(os.RemoveAll(cfg.dbFile), ShouldBeNil)

			result := openRestoring(ctx, cfg)
			So(result.err, ShouldBeNil)
			So(result.msg, ShouldStartWith, "recreated missing db file "+cfg.dbFile+" from backup")
			So(dirEntryNames(lexical), ShouldResemble, []string{oldCkpt})
		})

		Convey("once the target appears, a tick refusing a name taken there names it under the backup as "+
			"configured", func() {
			So(os.MkdirAll(filepath.Join(reached, storeVersionFile), 0o700), ShouldBeNil)

			addIncTestJobs(ctx, s, "dotdot later taken", 1)
			err = s.backupTick()
			So(s.close(ctx), ShouldBeNil)

			So(err, ShouldWrap, errBackupNameTaken)
			So(err.Error(), ShouldContainSubstring, cfg.dbBkFile+string(filepath.Separator)+storeVersionFile)
			So(err.Error(), ShouldNotContainSubstring, filepath.Join(lexical, storeVersionFile))
			So(dirEntryNames(lexical), ShouldBeEmpty)
		})
	})
}

func TestStoreDBFileRelativeDotLast(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a log store held open at its absolute path, which is the working directory", t, func() {
		withStoreLockOpenTimeout()

		cfg, _ := logStoreOpenConfig(t)
		closedLogStoreWithBackup(ctx, cfg)
		pauseLogFolder()

		holder, err := openLogStoreLocked(ctx, cfg)
		So(err, ShouldBeNil)

		Reset(func() { So(holder.close(ctx), ShouldBeNil) })

		So(os.Mkdir(filepath.Join(cfg.dbFile, "x"), logStoreDirPerm), ShouldBeNil)

		before := dirEntryNames(cfg.dbFile)

		t.Chdir(cfg.dbFile)

		Convey("an open, a compaction, an export and a read of it, named relatively with a last \".\" or "+
			"\"..\", each fail with ErrDBLocked, making no lock in the store", func() {
			for _, dbFile := range []string{".", "./", storeOpenUpFromX} {
				second := cfg
				second.dbFile = dbFile

				result := openStoreBounded(ctx, second)
				closeOpenResult(ctx, result)
				So(result.err, ShouldWrap, ErrDBLocked)

				_, err = CompactDBFileStats(dbFile, "")
				So(err, ShouldWrap, ErrDBLocked)

				So(ExportStore(dbFile, io.Discard), ShouldWrap, ErrDBLocked)
				So(ReadStore(dbFile, func(bool, *Job) error { return nil }), ShouldWrap, ErrDBLocked)
			}

			So(dirEntryNames(cfg.dbFile), ShouldResemble, before)
			So(dirEntryNames(filepath.Join(cfg.dbFile, "x")), ShouldBeEmpty)
		})
	})

	Convey("Given a store, which is or holds the working directory", t, func() {
		cfg, _ := logStoreOpenConfig(t)
		So(os.MkdirAll(filepath.Join(cfg.dbFile, "x"), logStoreDirPerm), ShouldBeNil)

		Convey("ResolveDBFile of a relative name with a last \".\" or \"..\" gives the store's absolute path", func() {
			t.Chdir(cfg.dbFile)

			for _, rel := range []string{".", "./", storeOpenUpFromX, storeOpenUpFromX + "/."} {
				resolved, err := ResolveDBFile(rel)
				So(err, ShouldBeNil)
				So(resolved, ShouldEqual, cfg.dbFile)
			}

			t.Chdir("x")

			resolved, err := ResolveDBFile("..")
			So(err, ShouldBeNil)
			So(resolved, ShouldEqual, cfg.dbFile)
		})
	})

	for _, rel := range []string{".", "./"} {
		Convey("Given a damaged store with a backup, named relatively as "+rel+" from the working directory", t,
			func() {
				cfg, root := logStoreOpenConfig(t)
				closedLogStoreWithBackup(ctx, cfg)
				So(os.WriteFile(filepath.Join(cfg.dbFile, storeVersionFile), []byte("999\n"), dbFilePermission),
					ShouldBeNil)

				t.Chdir(cfg.dbFile)

				second := cfg
				second.dbFile = rel

				Convey("an open restores it beside the store, as by its absolute path, leaving nothing in it", func() {
					result := openRestoring(ctx, second)
					So(result.err, ShouldBeNil)
					So(result.msg, ShouldStartWith, "recreated corrupt (?) db file . from backup directory ")

					So(filepath.Join(cfg.dbFile, storeVersionFile), shouldExist)
					So(dirEntryNames(cfg.dbFile), ShouldNotContain, "."+storeRestoringSuffix)
					So(dirEntryNames(cfg.dbFile), ShouldNotContain, "."+storeCorruptSuffix)
					So(dirEntryNames(root), ShouldResemble, []string{
						filepath.Base(cfg.dbFile), filepath.Base(cfg.dbBkFile), filepath.Base(cfg.dbFile) + storeLockSuffix,
					})
				})
			})
	}
}

func TestStoreOpenCorruptBesideLinkedWorkingDir(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a db file that is a link to an empty directory, with a .corrupt beside the link and no backup",
		t, func() {
			cfg, root := logStoreOpenConfig(t)
			cfg.dbBkFile = filepath.Join(root, "absent")
			target := filepath.Join(root, "elsewhere")
			So(os.Mkdir(target, logStoreDirPerm), ShouldBeNil)
			So(os.Symlink(target, cfg.dbFile), ShouldBeNil)

			corrupt := cfg.dbFile + storeCorruptSuffix
			plantFileHolding(corrupt, "set aside")

			soRefusedKeepingBoth := func(result storeOpenResult, named string) {
				So(result.err, ShouldWrap, errCorruptBesideDBFile)
				So(result.err.Error(), ShouldContainSubstring, ": "+named+";")
				So(dirEntryNames(target), ShouldBeEmpty)

				got, err := os.ReadFile(corrupt)
				So(err, ShouldBeNil)
				So(string(got), ShouldEqual, "set aside")
			}

			Convey("an open of it by its absolute path fails naming both", func() {
				soRefusedKeepingBoth(openRestoring(ctx, cfg), cfg.dbFile+" and "+corrupt)
			})

			Convey("an open of it by a relative name fails naming both as configured", func() {
				t.Chdir(root)

				second := cfg
				second.dbFile = filepath.Base(cfg.dbFile)

				soRefusedKeepingBoth(openRestoring(ctx, second), second.dbFile+" and "+second.dbFile+storeCorruptSuffix)
			})

			Convey("an open of it as \".\" from the working directory it links to, reached by the link, "+
				"fails naming both, as by its absolute path", func() {
				t.Chdir(cfg.dbFile)

				second := cfg
				second.dbFile = "."

				soRefusedKeepingBoth(openRestoring(ctx, second), ". and "+corrupt)
			})
		})

	Convey("Given a db file that is a link to a second link, to a store, with a .corrupt beside the second link "+
		"only", t, func() {
		cfg, root := logStoreOpenConfig(t)
		s, _ := seededLogStore(ctx, cfg)
		So(s.close(ctx), ShouldBeNil)

		target := filepath.Join(root, "elsewhere")
		middle := filepath.Join(root, "middle")

		So(os.Rename(cfg.dbFile, target), ShouldBeNil)
		So(os.Symlink(target, middle), ShouldBeNil)
		So(os.Symlink(middle, cfg.dbFile), ShouldBeNil)
		plantFileHolding(middle+storeCorruptSuffix, "not beside the db file")

		Convey("an open of it opens the store, as only a .corrupt beside the db file itself is refused", func() {
			result := openRestoring(ctx, cfg)
			So(result.err, ShouldBeNil)
			So(result.s, ShouldNotBeNil)
		})
	})

	Convey("Given a db file that is a link to a store holding an entry named \"..corrupt\"", t, func() {
		cfg, root := logStoreOpenConfig(t)
		s, _ := seededLogStore(ctx, cfg)
		So(s.close(ctx), ShouldBeNil)

		target := filepath.Join(root, "elsewhere")
		So(os.Rename(cfg.dbFile, target), ShouldBeNil)
		So(os.Symlink(target, cfg.dbFile), ShouldBeNil)
		plantFileHolding(filepath.Join(target, "."+storeCorruptSuffix), "mine")

		Convey("an open of it as \".\" from the working directory it links to, reached by the link, "+
			"opens the store", func() {
			t.Chdir(cfg.dbFile)

			second := cfg
			second.dbFile = "."

			result := openRestoring(ctx, second)
			So(result.err, ShouldBeNil)
			So(result.s, ShouldNotBeNil)
		})
	})
}

func TestStoreDevWipeDotDotThroughMissingDir(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a development backup configured as a path going up out of a directory that does not exist", t,
		func() {
			cfg, root := logStoreOpenConfig(t)
			cfg.wipeDevDB = true

			data := filepath.Join(root, "data")
			So(os.Mkdir(data, logStoreDirPerm), ShouldBeNil)

			cfg.dbBkFile = filepath.Join(data, "missing") + "/../bk"
			lexicalBoltPre := filepath.Join(data, "bk"+storeWipeBoltPreOld)
			plantFileHolding(lexicalBoltPre, "another manager's kept bbolt file")

			Convey("a wiping open keeps the bbolt file beside the path its \"..\" cleans to as text, which the "+
				"kernel cannot reach", func() {
				result := openRestoring(ctx, cfg)
				So(result.err, ShouldBeNil)
				So(lexicalBoltPre, shouldExist)
			})
		})
}

func TestStoreDevWipeRelativeDotLastBackup(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	for _, rel := range []string{".", "./", storeOpenUpFromX} {
		Convey("Given a development log store whose backup directory is the working directory, named relatively "+
			"as "+rel+", holding a file no store writes named as a bbolt file kept beside \".\"", t, func() {
			withManualBackupTicks()

			cfg := storeWipeSeeded(ctx, t)
			cfg.wipeDevDB, cfg.forceBackups = true, true
			backup := cfg.dbBkFile

			So(os.Mkdir(filepath.Join(backup, "x"), logStoreDirPerm), ShouldBeNil)

			foreign := filepath.Join(backup, "."+storeWipeBoltPreOld)
			plantFileHolding(foreign, "not wr's")

			t.Chdir(backup)

			cfg.dbBkFile = rel

			Convey("a wiping open keeps that file, and, with it removed, a tick then backs up into the "+
				"directory", func() {
				s := openStoreWiping(ctx, cfg)
				soStoreHoldsNoJobs(s)
				So(foreign, shouldExist)
				So(os.Remove(foreign), ShouldBeNil)

				ls, ok := s.(*logStore)
				So(ok, ShouldBeTrue)

				addIncTestJobs(ctx, ls, "dot backup", 1)
				So(ls.backupTick(), ShouldBeNil)

				So(filepath.Join(backup, storeVersionFile), shouldExist)
			})
		})
	}
}

func TestStoreOpenEmptyDirectory(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a log store with a backup directory", t, func() {
		f := newRestoreFixture(ctx, t)
		So(os.RemoveAll(f.cfg.dbFile), ShouldBeNil)
		f.cfg.dbBkFile = f.backupDir

		for name, content := range map[string]map[string]string{
			storeOpenNothingDir: {},
			"a directory holding only files a store was writing": {
				storeVersionFile + storeTmpExt: storeOpenVersionTmpData, storeIdentityFile + storeTmpExt: "01",
				filepath.Join(backupStageName, "x.part.minio"): "partial",
			},
		} {
			Convey("and "+name+" as its db file, an open restores the backup, as with no db file", func() {
				for file, data := range content {
					plantFileHolding(filepath.Join(f.cfg.dbFile, file), data)
				}

				So(os.MkdirAll(f.cfg.dbFile, logStoreDirPerm), ShouldBeNil)

				result := openRestoring(ctx, f.cfg)
				soRestored(result, f.backup)
				So(result.msg, ShouldEqual, "recreated missing db file "+f.cfg.dbFile+" from backup directory "+
					f.backupDir)
				soNoRestoreLeftovers(f.cfg.dbFile)
			})
		}

		Convey("and an empty directory as its db file, with no backup, an open makes the store in it, saying "+
			"it made a new one", func() {
			So(os.Mkdir(f.cfg.dbFile, logStoreDirPerm), ShouldBeNil)

			// a mode no store directory is made with, which only the
			// operator's directory, kept, still has after the open.
			So(os.Chmod(f.cfg.dbFile, storeOpenKeptDirMode), ShouldBeNil)
			before, err := os.Stat(f.cfg.dbFile)
			So(err, ShouldBeNil)

			f.cfg.dbBkFile = filepath.Join(f.dir, "absent")

			result := openRestoring(ctx, f.cfg)
			So(result.err, ShouldBeNil)
			So(result.msg, ShouldEqual, "created new empty db file "+f.cfg.dbFile)

			after, err := os.Stat(f.cfg.dbFile)
			So(err, ShouldBeNil)
			So(os.SameFile(before, after), ShouldBeTrue)
			So(after.Mode().Perm(), ShouldEqual, storeOpenKeptDirMode)
		})

		Convey("and an empty directory as its db file, with a crash after the restored store recovered, the "+
			"next open restores the backup", func() {
			So(os.Mkdir(f.cfg.dbFile, logStoreDirPerm), ShouldBeNil)

			crashRestoreAt(restoreAtRecovered, 1)

			crashed := openRestoring(ctx, f.cfg)
			So(crashed.err, ShouldWrap, errRestoreTestCrash)

			logRestoreHook.Store(nil)

			result := openRestoring(ctx, f.cfg)
			soRestored(result, f.backup)
			So(result.msg, ShouldStartWith, "recreated missing db file")
			soNoRestoreLeftovers(f.cfg.dbFile)
		})

		Convey("and an empty directory as its db file that a test hook writes a file into after the open "+
			"finds it empty, the open fails with errDBFileChanged, keeping that file", func() {
			So(os.Mkdir(f.cfg.dbFile, logStoreDirPerm), ShouldBeNil)

			notes := filepath.Join(f.cfg.dbFile, "notes.txt")

			setRestoreHook(func(at restorePoint) error {
				if at != restoreAtEmptyDBFile {
					return nil
				}

				return os.WriteFile(notes, []byte("mine"), dbFilePermission)
			})

			result := openRestoring(ctx, f.cfg)
			So(result.err, ShouldWrap, errDBFileChanged)
			So(result.err.Error(), ShouldContainSubstring, f.cfg.dbFile)

			data, err := os.ReadFile(notes)
			So(err, ShouldBeNil)
			So(string(data), ShouldEqual, "mine")
		})

		Convey("and an empty directory as its db file that a test hook puts a symbolic link named as a file a "+
			"store writes into after the open finds it empty, the open fails with errDBFileChanged, keeping "+
			"the link", func() {
			So(os.Mkdir(f.cfg.dbFile, logStoreDirPerm), ShouldBeNil)

			other := filepath.Join(t.TempDir(), "mine")
			plantFileHolding(other, "mine")

			link := filepath.Join(f.cfg.dbFile, storeVersionFile+storeTmpExt)

			setRestoreHook(func(at restorePoint) error {
				if at != restoreAtEmptyDBFile {
					return nil
				}

				return os.Symlink(other, link)
			})

			result := openRestoring(ctx, f.cfg)
			So(result.err, ShouldWrap, errDBFileChanged)
			soLinkTo(link, other)
		})

		Convey("and a directory holding a file no store writes as its db file, an open still refuses it, "+
			"restoring nothing", func() {
			plantFileHolding(filepath.Join(f.cfg.dbFile, "notes.txt"), "mine")

			result := openRestoring(ctx, f.cfg)
			So(result.err, ShouldWrap, errNotStoreOrFile)
			So(errors.Is(result.err, errStoreCorrupt), ShouldBeFalse)
			So(filepath.Join(f.cfg.dbFile, "notes.txt"), shouldExist)
		})
	})
}

func TestStoreOpenEmptyDirectorySynced(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a log store with a backup directory, and its self-contained backup as a .sync beside its "+
		"db file", t, func() {
		f := newRestoreFixture(ctx, t)
		So(os.RemoveAll(f.cfg.dbFile), ShouldBeNil)
		f.cfg.dbBkFile = f.backupDir

		synced := f.cfg.dbFile + SyncedDBSuffix
		So(os.Rename(f.backupTar, synced), ShouldBeNil)
		syncSum := sha256Of(synced)

		soSyncedRestored := func(result storeOpenResult) {
			soRestored(result, f.backup)
			So(result.msg, ShouldEqual, "restored db directory "+f.cfg.dbFile+" from self-contained backup file")
			So(synced, shouldNotExist)
			soNoRestoreLeftovers(f.cfg.dbFile)
		}

		for name, content := range map[string]map[string]string{
			storeOpenNothingDir: {},
			"a directory holding only files a store was writing": {
				storeVersionFile + storeTmpExt: storeOpenVersionTmpData, filepath.Join(backupStageName, "x.part.minio"): "partial",
			},
		} {
			Convey("and "+name+" as its db file, an open puts the .sync back in its place, logging it, and "+
				"restores it, not the backup, as with no db file", func() {
				for file, data := range content {
					plantFileHolding(filepath.Join(f.cfg.dbFile, file), data)
				}

				So(os.MkdirAll(f.cfg.dbFile, logStoreDirPerm), ShouldBeNil)

				logs := clog.ToBufferAtLevel("warn")

				defer clog.ToDefault()

				soSyncedRestored(openRestoring(ctx, f.cfg))
				So(logs.String(), ShouldContainSubstring, `msg="recovering: recovered the database from an `+
					`interrupted teardown's .sync file" db=`+f.cfg.dbFile+" sync="+synced)
			})
		}

		Convey("and an empty directory as its db file and no backup, an open restores the .sync", func() {
			So(os.Mkdir(f.cfg.dbFile, logStoreDirPerm), ShouldBeNil)
			f.cfg.dbBkFile = filepath.Join(f.dir, "absent")

			soSyncedRestored(openRestoring(ctx, f.cfg))
		})

		Convey("and an empty directory as its db file that a test hook writes a file into after the open "+
			"finds it empty, the open fails with errDBFileChanged, keeping that file and the .sync", func() {
			So(os.Mkdir(f.cfg.dbFile, logStoreDirPerm), ShouldBeNil)

			notes := filepath.Join(f.cfg.dbFile, "notes.txt")

			setRestoreHook(func(at restorePoint) error {
				if at != restoreAtEmptyDBFile {
					return nil
				}

				return os.WriteFile(notes, []byte("mine"), dbFilePermission)
			})

			result := openRestoring(ctx, f.cfg)
			So(result.err, ShouldWrap, errDBFileChanged)
			So(notes, shouldExist)
			So(sha256Of(synced), ShouldEqual, syncSum)
		})

		Convey("and an empty directory as its db file and a named pipe at .sync, an open fails with "+
			"errLeftoverNotWrs, leaving both", func() {
			So(os.Mkdir(f.cfg.dbFile, logStoreDirPerm), ShouldBeNil)
			So(os.Remove(synced), ShouldBeNil)
			So(syscall.Mkfifo(synced, dbFilePermission), ShouldBeNil)

			result := openRestoring(ctx, f.cfg)
			So(result.err, ShouldWrap, errLeftoverNotWrs)
			So(dirEntryNames(f.cfg.dbFile), ShouldBeEmpty)

			info, err := os.Lstat(synced)
			So(err, ShouldBeNil)
			So(info.Mode().Type(), ShouldEqual, fs.ModeNamedPipe)
		})

		Convey("and an empty directory as its db file, PutBackSetAsideDB puts the .sync back in its place", func() {
			So(os.Mkdir(f.cfg.dbFile, logStoreDirPerm), ShouldBeNil)

			So(PutBackSetAsideDB(ctx, f.cfg.dbFile), ShouldBeNil)
			So(synced, shouldNotExist)
			So(sha256Of(f.cfg.dbFile), ShouldEqual, syncSum)
		})

		Convey("and an empty directory as its db file, a compaction leaves both", func() {
			So(os.Mkdir(f.cfg.dbFile, logStoreDirPerm), ShouldBeNil)

			_, err := CompactDBFileStats(f.cfg.dbFile, "")
			So(err, ShouldNotBeNil)
			So(dirEntryNames(f.cfg.dbFile), ShouldBeEmpty)
			So(sha256Of(synced), ShouldEqual, syncSum)
		})

		for name, keepSync := range map[string]bool{"the .sync file beside it": true, "a store restored from backup": false} {
			conveyUnlessRoot("and an empty directory as its db file that cannot be removed, replacing it with "+
				name+", an open fails saying so, naming the db file and keeping the remove's error", func() {
				So(os.Mkdir(f.cfg.dbFile, logStoreDirPerm), ShouldBeNil)

				if !keepSync {
					So(os.Remove(synced), ShouldBeNil)
				}

				Reset(func() { So(os.Chmod(f.dir, dbUnreadableDirMode), ShouldBeNil) })
				setRestoreHook(func(at restorePoint) error {
					if at != restoreAtEmptyDBFile {
						return nil
					}

					return os.Chmod(f.dir, 0o500)
				})

				result := openRestoring(ctx, f.cfg)
				So(result.err, ShouldWrap, ErrDBUnreadable)
				So(result.err, ShouldWrap, fs.ErrPermission)
				So(result.err.Error(), ShouldEqual, ErrDBUnreadable.Error()+" "+f.cfg.dbFile+" (remove "+
					f.cfg.dbFile+": permission denied); it holds no store, and wr was replacing it with "+name+
					", but could not remove it, so resolve the reported problem and start wr again")
				So(os.Chmod(f.dir, dbUnreadableDirMode), ShouldBeNil)
				So(dirEntryNames(f.cfg.dbFile), ShouldBeEmpty)
			})
		}
	})
}

func TestStoreRemoveFreshDirErrors(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a log store's self-contained backup as a .sync beside its db file", t, func() {
		f := newRestoreFixture(ctx, t)
		So(os.RemoveAll(f.cfg.dbFile), ShouldBeNil)
		f.cfg.dbBkFile = f.backupDir

		synced := f.cfg.dbFile + SyncedDBSuffix
		So(os.Rename(f.backupTar, synced), ShouldBeNil)

		for name, keepSync := range map[string]bool{freshReplacedBySynced: true, freshReplacedByBackup: false} {
			conveyUnlessRoot("and a directory at its db file holding a VERSION.tmp and a backup stage whose file "+
				"cannot be removed, replacing it with "+name+", an open fails saying wr may have removed its "+
				"own files, not that it left the directory untouched", func() {
				if !keepSync {
					So(os.Remove(synced), ShouldBeNil)
				}

				plantFileHolding(filepath.Join(f.cfg.dbFile, storeVersionFile+storeTmpExt), storeOpenVersionTmpData)

				stage := filepath.Join(f.cfg.dbFile, backupStageName)
				plantFileHolding(filepath.Join(stage, "x.part.minio"), "partial")
				So(os.Chmod(stage, 0o500), ShouldBeNil)

				Reset(func() { So(os.Chmod(stage, logStoreDirPerm), ShouldBeNil) })

				result := openRestoring(ctx, f.cfg)
				So(result.err, ShouldWrap, ErrDBUnreadable)
				So(result.err, ShouldWrap, fs.ErrPermission)

				msg := result.err.Error()
				So(msg, ShouldStartWith, ErrDBUnreadable.Error()+" "+f.cfg.dbFile+" (")
				So(msg, ShouldContainSubstring, filepath.Join(stage, "x.part.minio")+": permission denied); it "+
					"holds no store, and wr was replacing it with "+name+", but could not remove all wr had "+
					"left in it; only files wr writes may have been removed from it")
				So(msg, ShouldNotContainSubstring, "untouched")
				So(filepath.Join(stage, "x.part.minio"), shouldExist)
			})
		}
	})

	Convey("Given a db file that is a symbolic link to an empty directory, with a .sync beside that", t, func() {
		f := newRestoreFixture(ctx, t)
		So(os.RemoveAll(f.cfg.dbFile), ShouldBeNil)

		elsewhere := filepath.Join(f.dir, "elsewhere")
		target := filepath.Join(elsewhere, "queue.db")
		So(os.MkdirAll(target, logStoreDirPerm), ShouldBeNil)
		So(os.Symlink(target, f.cfg.dbFile), ShouldBeNil)
		So(os.Rename(f.backupTar, target+SyncedDBSuffix), ShouldBeNil)

		conveyUnlessRoot("whose wr-written file cannot be removed, PutBackSetAsideDB's error names the db file as "+
			"configured, not the link's target", func() {
			stage := filepath.Join(target, backupStageName)
			plantFileHolding(filepath.Join(stage, "x.part.minio"), "partial")
			So(os.Chmod(stage, 0o500), ShouldBeNil)

			Reset(func() { So(os.Chmod(stage, logStoreDirPerm), ShouldBeNil) })

			err := PutBackSetAsideDB(ctx, f.cfg.dbFile)
			So(err, ShouldWrap, fs.ErrPermission)
			So(err.Error(), ShouldContainSubstring, filepath.Join(f.cfg.dbFile, backupStageName, "x.part.minio"))
			So(err.Error(), ShouldNotContainSubstring, target)
		})

		conveyUnlessRoot("in a directory that cannot be written, PutBackSetAsideDB's error names the db file as "+
			"configured, not the link's target", func() {
			So(os.Chmod(elsewhere, 0o500), ShouldBeNil)

			Reset(func() { So(os.Chmod(elsewhere, dbUnreadableDirMode), ShouldBeNil) })

			err := PutBackSetAsideDB(ctx, f.cfg.dbFile)
			So(err, ShouldWrap, fs.ErrPermission)
			So(err.Error(), ShouldContainSubstring, "remove "+f.cfg.dbFile+": permission denied")
			So(err.Error(), ShouldNotContainSubstring, target)
		})
	})
}

func TestStoreOpenDirectoryHoldingLostFound(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	// damagedWAL, a wal file with no VERSION beside it, makes a damaged store
	// of a directory at the db file.
	const damagedWAL = "00000001.wal"

	conveyUnlessRoot("Given a log store's backups, and a directory at its db file holding only an unreadable "+
		"lost+found, as an ext4 mount point does", t, func() {
		f := newRestoreFixture(ctx, t)
		So(os.RemoveAll(f.cfg.dbFile), ShouldBeNil)
		So(os.Mkdir(f.cfg.dbFile, logStoreDirPerm), ShouldBeNil)

		lostFound := plantUnreadableLostFound(f.cfg.dbFile)

		Convey("with no backup, an open makes a new empty store in it, whose backups leave lost+found out and "+
			"restore its jobs, and which reopens with them, leaving lost+found as it is", func() {
			withManualBackupTicks()

			ticked := filepath.Join(f.dir, "ticked")
			f.cfg.dbBkFile, f.cfg.forceBackups = ticked, true

			want := soNewStoreAtLostFound(ctx, t, f.cfg)
			tarred := filepath.Join(f.dir, "lostfound.tar")
			soBackupLeavesOutLostFound(ctx, f.cfg, tarred)

			reopened := openStoreBounded(ctx, f.cfg)
			So(reopened.err, ShouldBeNil)
			So(snapshotOf(reopened.s), ShouldResemble, want)
			So(reopened.s.close(ctx), ShouldBeNil)

			for _, backup := range []string{ticked, tarred} {
				restored := storeConfig{
					dbFile: filepath.Join(f.dir, filepath.Base(backup)+".restored"), dbBkFile: backup,
					deployment: internal.Development,
				}

				soRestored(openRestoring(ctx, restored), want)
				So(dirNames(t, restored.dbFile), ShouldNotContain, lostFoundName)
			}

			So(dirNames(t, ticked), ShouldNotContain, lostFoundName)
			soLostFoundKept(lostFound)
		})

		for name, keepSync := range map[string]bool{freshReplacedBySynced: true, freshReplacedByBackup: false} {
			Convey("replacing it with "+name+", an open fails saying it could not remove the directory, as at "+
				"a mount point, leaving lost+found", func() {
				f.cfg.dbBkFile = f.backupDir
				synced := f.cfg.dbFile + SyncedDBSuffix

				if keepSync {
					So(os.Rename(f.backupTar, synced), ShouldBeNil)
				}

				result := openRestoring(ctx, f.cfg)
				So(result.err, ShouldWrap, ErrDBUnreadable)
				So(errors.Is(result.err, errDBFileChanged), ShouldBeFalse)
				So(result.err.Error(), ShouldContainSubstring, "it holds no store, and wr was replacing it with "+
					name+", but could not remove it")
				So(dirNames(t, f.cfg.dbFile), ShouldResemble, []string{lostFoundName})
				soLostFoundKept(lostFound)

				if keepSync {
					So(synced, shouldExist)
				}
			})
		}
	})

	conveyUnlessRoot("Given a closed log store holding jobs, whose directory also holds an unreadable "+
		"lost+found", t, func() {
		f := newRestoreFixture(ctx, t)

		before := openStoreBounded(ctx, f.cfg)
		So(before.err, ShouldBeNil)
		want := snapshotOf(before.s)
		So(before.s.close(ctx), ShouldBeNil)
		So(want, ShouldNotResemble, f.backup)

		lostFound := plantUnreadableLostFound(f.cfg.dbFile)

		Convey("an open, with a backup or none, replays its own jobs, leaving lost+found", func() {
			for _, backup := range []string{"", f.backupDir} {
				f.cfg.dbBkFile = backup

				result := openStoreBounded(ctx, f.cfg)
				So(result.err, ShouldBeNil)
				So(snapshotOf(result.s), ShouldResemble, want)
				So(result.s.close(ctx), ShouldBeNil)
			}

			soLostFoundKept(lostFound)
		})
	})

	Convey("Given a directory at a log store's db file", t, func() {
		f := newRestoreFixture(ctx, t)
		So(os.RemoveAll(f.cfg.dbFile), ShouldBeNil)

		for name, plant := range map[string]func(){
			"a regular file named lost+found": func() {
				plantFileHolding(filepath.Join(f.cfg.dbFile, lostFoundName), "not a directory")
			},
			"an empty subdirectory": func() {
				So(os.MkdirAll(filepath.Join(f.cfg.dbFile, "empty"), logStoreDirPerm), ShouldBeNil)
			},
		} {
			Convey("holding only "+name+", an open refuses it as not a store's, leaving it", func() {
				plant()

				before := dirNames(t, f.cfg.dbFile)

				result := openRestoring(ctx, f.cfg)
				So(result.err, ShouldWrap, errNotStoreOrFile)
				So(dirNames(t, f.cfg.dbFile), ShouldResemble, before)
			})
		}
	})

	conveyUnlessRoot("Given a log store's backups, and a damaged store at its db file whose directory also "+
		"holds an unreadable lost+found, as an ext4 mount point does", t, func() {
		f := newRestoreFixture(ctx, t)
		So(os.RemoveAll(f.cfg.dbFile), ShouldBeNil)

		wal := filepath.Join(f.cfg.dbFile, damagedWAL)
		plantFileHolding(wal, "a damaged store's wal")

		lostFound := plantUnreadableLostFound(f.cfg.dbFile)

		for name, backup := range map[string]string{"backup directory": f.backupDir, "self-contained backup": f.backupTar} {
			Convey("with a "+name+", an open does not refuse lost+found as a file no store writes, but fails "+
				"saying it could not remove the directory, as at a mount point, leaving it and the backups "+
				"untouched", func() {
				f.cfg.dbBkFile = backup
				backupDir := storeDirIdentity(t, f.backupDir)
				backupTar := sha256Of(f.backupTar)

				result := openRestoring(ctx, f.cfg)
				So(result.s, ShouldBeNil)
				So(result.err, ShouldWrap, ErrDBUnreadable)
				So(result.err, ShouldWrap, errStoreCorrupt)
				So(errors.Is(result.err, errDamagedStoreHoldsForeign), ShouldBeFalse)
				So(result.err.Error(), ShouldContainSubstring, "it holds a damaged store, and wr was replacing it "+
					"with "+freshReplacedByBackup+", but could not remove it")
				So(dirNames(t, f.cfg.dbFile), ShouldResemble, []string{damagedWAL, lostFoundName})

				data, err := os.ReadFile(wal)
				So(err, ShouldBeNil)
				So(string(data), ShouldEqual, "a damaged store's wal")
				soLostFoundKept(lostFound)
				soNoRestoreLeftovers(f.cfg.dbFile)
				So(storeDirIdentity(t, f.backupDir), ShouldResemble, backupDir)
				So(sha256Of(f.backupTar), ShouldEqual, backupTar)
			})
		}
	})

	Convey("Given a log store's backup, and a damaged store at its db file", t, func() {
		f := newRestoreFixture(ctx, t)
		f.cfg.dbBkFile = f.backupDir
		So(os.RemoveAll(f.cfg.dbFile), ShouldBeNil)
		plantFile(filepath.Join(f.cfg.dbFile, damagedWAL))

		for name, also := range map[string]struct {
			plant   func()
			foreign string
		}{
			"a regular file named lost+found": {func() {
				plantFileHolding(filepath.Join(f.cfg.dbFile, lostFoundName), "not a directory")
			}, lostFoundName},
			"a lost+found and, after it, a file no store writes": {func() {
				So(os.Mkdir(filepath.Join(f.cfg.dbFile, lostFoundName), logStoreDirPerm), ShouldBeNil)
				plantFile(filepath.Join(f.cfg.dbFile, "zzz.txt"))
			}, "zzz.txt"},
		} {
			Convey("also holding "+name+", an open refuses to restore over what no store writes, leaving it "+
				"untouched", func() {
				also.plant()

				before := storeDirIdentity(t, f.cfg.dbFile)

				result := openRestoring(ctx, f.cfg)
				So(result.err, ShouldWrap, errDamagedStoreHoldsForeign)
				So(result.err.Error(), ShouldContainSubstring, " is a damaged store, but it holds "+also.foreign+",")
				So(storeDirIdentity(t, f.cfg.dbFile), ShouldResemble, before)
				soNoRestoreLeftovers(f.cfg.dbFile)
			})
		}
	})
}

// soNewStoreAtLostFound asserts that an open of cfg makes a new empty store at
// its db file, a directory holding a lost+found, then seeds jobs in it, ticks
// its backup and closes it, returning its snapshot.
func soNewStoreAtLostFound(ctx context.Context, t *testing.T, cfg storeConfig) storeSnapshot {
	t.Helper()

	result := openStoreBounded(ctx, cfg)
	So(result.err, ShouldBeNil)
	So(result.msg, ShouldEqual, "created new empty db file "+cfg.dbFile)
	So(result.s, ShouldHaveSameTypeAs, &logStore{})

	s := result.s.(*logStore) //nolint:forcetypeassert,errcheck // asserted just above

	Reset(func() { _ = s.close(ctx) })

	seedRestoreJobs(ctx, s, "at a mount point")
	So(s.backupTick(), ShouldBeNil)

	want := snapshotOf(s)
	So(s.close(ctx), ShouldBeNil)

	return want
}

// soBackupLeavesOutLostFound asserts that the self-contained backup of the
// store cfg names, written to path, holds no lost+found.
func soBackupLeavesOutLostFound(ctx context.Context, cfg storeConfig, path string) {
	result := openStoreBounded(ctx, cfg)
	So(result.err, ShouldBeNil)

	out, err := os.Create(path)
	So(err, ShouldBeNil)
	So(result.s.backup(out), ShouldBeNil)
	So(out.Close(), ShouldBeNil)
	So(result.s.close(ctx), ShouldBeNil)

	in, err := os.Open(path)
	So(err, ShouldBeNil)

	defer in.Close()

	tr := tar.NewReader(in)

	var names []string

	for {
		hdr, errn := tr.Next()
		if errors.Is(errn, io.EOF) {
			break
		}

		So(errn, ShouldBeNil)

		names = append(names, hdr.Name)
	}

	So(names, ShouldNotBeEmpty)
	So(slices.ContainsFunc(names, func(name string) bool { return strings.Contains(name, lostFoundName) }),
		ShouldBeFalse)
}
