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

// Tests that a directory backup holding something other than a regular file
// under a name a store backup writes is refused, by ticks and restores alike,
// and left untouched, as is whatever it points at.

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/VertebrateResequencing/wr/internal"
	. "github.com/smartystreets/goconvey/convey"
)

// bkNamesCount is how many names bkNamesRepresentative returns, so that the
// tests of each can be made before a backup exists.
const bkNamesCount = 8

// bkNamesPrecious is what the file outside the backup that a planted symbolic
// link points at holds, when the link's name is not one the backup holds.
const bkNamesPrecious = "precious"

// bkNamesKind is a kind of entry, not a regular file, planted in a backup.
type bkNamesKind struct {
	desc  string
	plant func(path, outside string)
}

// bkNamesKinds are the kinds of entry the tests plant: a symbolic link to a
// file outside the backup, an empty directory, a dangling symbolic link, and a
// directory holding a file.
func bkNamesKinds() []bkNamesKind {
	return []bkNamesKind{
		{"a symbolic link to a file outside it", func(path, outside string) {
			So(os.Symlink(outside, path), ShouldBeNil)
		}},
		{"an empty directory", func(path, _ string) {
			So(os.Mkdir(path, logStoreDirPerm), ShouldBeNil)
		}},
		{"a dangling symbolic link", func(path, outside string) {
			So(os.Symlink(outside+".absent", path), ShouldBeNil)
		}},
		{"a non-empty directory", func(path, _ string) {
			So(os.Mkdir(path, logStoreDirPerm), ShouldBeNil)
			plantFileHolding(filepath.Join(path, "inner"), bkNamesPrecious)
		}},
	}
}

// conveyBackupNameNotRegular conveys that a tick and a restore each refuse a
// backup holding kind at the i'th of bkNamesRepresentative's names, leaving it
// and what it points at untouched, the tick changing nothing in the backup.
func conveyBackupNameNotRegular(ctx context.Context, t *testing.T, kind bkNamesKind, i int) {
	t.Helper()

	Convey("Given a log store in production deployment that ticked to a directory backup, then closed, "+
		"with "+kind.desc+" planted at a backup name", t, func() {
		withManualBackupTicks()

		cfg := incBackupConfig(t, internal.Production)
		s, err := openLogStoreLocked(ctx, cfg)
		So(err, ShouldBeNil)

		addIncTestJobs(ctx, s, "bk names", 5)
		So(s.checkpoint(), ShouldBeNil)
		addIncTestJobs(ctx, s, "bk names past checkpoint", 2)
		So(s.backupTick(), ShouldBeNil)
		So(s.close(ctx), ShouldBeNil)

		name := bkNamesRepresentative(cfg.dbBkFile)[i]
		path := filepath.Join(cfg.dbBkFile, name)
		outside := filepath.Join(filepath.Dir(cfg.dbFile), "outside", name)
		data := plantOutside(cfg.dbBkFile, name, outside)
		kind.plant(path, outside)
		entry := bkNamesEntryAt(path)

		Convey("a tick of the reopened store refuses, naming "+name+", leaving it and its target, and "+
			"changing nothing in the backup", func() {
			reopened := openIncBackupStore(ctx, cfg)
			addIncTestJobs(ctx, reopened, "bk names after", 2)

			before := dirTree(t, cfg.dbBkFile)

			soBackupNameTaken(reopened.backupTick(), path)
			soLeftUntouched(path, entry, outside, data)
			So(dirTree(t, cfg.dbBkFile), ShouldResemble, before)
		})

		Convey("an open with no db file refuses to restore, naming "+name+", leaving it and its target", func() {
			So(os.RemoveAll(cfg.dbFile), ShouldBeNil)

			_, _, err = openStore(ctx, cfg)
			soBackupNameTaken(err, path)
			So(err.Error(), ShouldEndWith, path+"; move them aside and start wr again")
			soLeftUntouched(path, entry, outside, data)
			So(cfg.dbFile, shouldNotExist)
			So(cfg.dbFile+storeRestoringSuffix, shouldNotExist)
		})

		Convey("an open of a damaged db file refuses to restore, naming "+name+", leaving it, its target "+
			"and the db file", func() {
			So(os.RemoveAll(cfg.dbFile), ShouldBeNil)
			writeGarbage(cfg.dbFile)
			garbage, errr := os.ReadFile(cfg.dbFile)
			So(errr, ShouldBeNil)

			_, err = openLogStoreLocked(ctx, cfg)
			So(err, ShouldWrap, errBackupNameTaken)
			So(err.Error(), ShouldContainSubstring, path+"; move them aside")
			soLeftUntouched(path, entry, outside, data)

			got, errr := os.ReadFile(cfg.dbFile)
			So(errr, ShouldBeNil)
			So(bytes.Equal(got, garbage), ShouldBeTrue)
		})
	})
}

// bkNamesRepresentative returns representative names a store backup writes,
// from the backup at dir: VERSION, IDENTITY, a checkpoint and a wal part it
// holds, .tmp names its puts write through, and its mark's names (see
// isBackupMarkName).
func bkNamesRepresentative(dir string) []string {
	entries, err := os.ReadDir(dir)
	So(err, ShouldBeNil)

	var ckpt, part string

	for _, entry := range entries {
		if _, ok := checkpointNumber(entry.Name()); ok && ckpt == "" {
			ckpt = entry.Name()
		}

		if _, _, ok := parseBackupPart(entry.Name()); ok && part == "" {
			part = entry.Name()
		}
	}

	So(ckpt, ShouldNotBeEmpty)
	So(part, ShouldNotBeEmpty)

	names := []string{storeVersionFile, storeIdentityFile, ckpt, part, storeVersionFile + storeTmpExt,
		part + storeTmpExt, backupMarkFile, backupMarkTmpName}
	So(names, ShouldHaveLength, bkNamesCount)

	return names
}

// plantOutside makes the file at outside hold what the backup's name holds,
// moving it there, or else bkNamesPrecious, and returns what it holds.
func plantOutside(backup, name, outside string) []byte {
	So(os.MkdirAll(filepath.Dir(outside), logStoreDirPerm), ShouldBeNil)

	err := os.Rename(filepath.Join(backup, name), outside)
	if os.IsNotExist(err) {
		plantFileHolding(outside, bkNamesPrecious)
	} else {
		So(err, ShouldBeNil)
	}

	data, err := os.ReadFile(outside)
	So(err, ShouldBeNil)

	return data
}

// bkNamesEntryAt returns what is at path.
func bkNamesEntryAt(path string) bkNamesEntry {
	info, err := os.Lstat(path)
	So(err, ShouldBeNil)

	entry := bkNamesEntry{mode: info.Mode().Type()}

	if entry.mode&fs.ModeSymlink != 0 {
		entry.target, err = os.Readlink(path)
		So(err, ShouldBeNil)
	}

	return entry
}

// soBackupNameTaken asserts err is the refusal of a backup holding path, not
// a regular file, under a name a store backup writes.
func soBackupNameTaken(err error, path string) {
	So(err, ShouldWrap, errBackupNameTaken)
	So(errors.Is(err, errStoreCorrupt), ShouldBeFalse)
	So(err.Error(), ShouldContainSubstring, path+"; move them aside")
}

// soLeftUntouched asserts the entry at path is still entry, and the file at
// outside still holds data.
func soLeftUntouched(path string, entry bkNamesEntry, outside string, data []byte) {
	So(bkNamesEntryAt(path), ShouldResemble, entry)

	got, err := os.ReadFile(outside)
	So(err, ShouldBeNil)
	So(string(got), ShouldEqual, string(data))
}

// bkNamesEntry is what is at a path, by Lstat: its type and, for a symbolic
// link, its target.
type bkNamesEntry struct {
	mode   fs.FileMode
	target string
}

func TestLogStoreBackupNamesNotRegular(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a new log store in production deployment whose new directory backup then gets only a "+
		"symbolic link at IDENTITY.tmp to a file outside it", t, func() {
		withManualBackupTicks()

		cfg := incBackupConfig(t, internal.Production)
		s := openIncBackupStore(ctx, cfg)
		addIncTestJobs(ctx, s, "bk names tmp", 2)

		outside := filepath.Join(filepath.Dir(cfg.dbFile), "outside", "precious")
		plantFileHolding(outside, bkNamesPrecious)

		link := filepath.Join(cfg.dbBkFile, storeIdentityFile+storeTmpExt)
		So(os.MkdirAll(cfg.dbBkFile, logStoreDirPerm), ShouldBeNil)
		So(os.Symlink(outside, link), ShouldBeNil)

		Convey("its tick refuses, naming the link, which it leaves in place, the file unchanged", func() {
			soBackupNameTaken(s.backupTick(), link)
			soLeftUntouched(link, bkNamesEntry{mode: fs.ModeSymlink, target: outside}, outside,
				[]byte(bkNamesPrecious))
		})
	})

	Convey("Given a log store in production deployment with no db file, whose directory backup holds only "+
		"empty directories named as a checkpoint and VERSION", t, func() {
		withManualBackupTicks()

		cfg := incBackupConfig(t, internal.Production)
		ckpt := filepath.Join(cfg.dbBkFile, "00000001"+checkpointFileExt)
		version := filepath.Join(cfg.dbBkFile, storeVersionFile)

		So(os.MkdirAll(ckpt, logStoreDirPerm), ShouldBeNil)
		So(os.Mkdir(version, logStoreDirPerm), ShouldBeNil)

		Convey("an open refuses to restore or start new, naming both directories, which it leaves", func() {
			_, err := openLogStoreLocked(ctx, cfg)
			soBackupNameTaken(err, ckpt+", "+version)
			So(bkNamesEntryAt(ckpt).mode, ShouldEqual, fs.ModeDir)
			So(bkNamesEntryAt(version).mode, ShouldEqual, fs.ModeDir)
			So(cfg.dbFile, shouldNotExist)
		})
	})

	Convey("Given a log store in production deployment that ticked to a directory backup, whose IDENTITY is "+
		"then replaced mid-run by a symbolic link", t, func() {
		withManualBackupTicks()

		cfg := incBackupConfig(t, internal.Production)
		s := openIncBackupStore(ctx, cfg)
		addIncTestJobs(ctx, s, "bk names mid-run", 2)
		So(s.backupTick(), ShouldBeNil)
		addIncTestJobs(ctx, s, "bk names mid-run after", 2)

		link := filepath.Join(cfg.dbBkFile, storeIdentityFile)
		outside := filepath.Join(filepath.Dir(cfg.dbFile), "outside", storeIdentityFile)
		refused := "the backup holds entries other than regular files under names a store backup writes, " +
			"which have been left untouched: " + link + "; move them aside"

		soMidRunRefused := func(data []byte) {
			So(os.Symlink(outside, link), ShouldBeNil)

			err := s.backupTick()
			So(err, ShouldWrap, errBackupNameTaken)
			So(errors.Is(err, errBackupClaimed), ShouldBeFalse)
			So(err.Error(), ShouldEqual, refused)
			soLeftUntouched(link, bkNamesEntry{mode: fs.ModeSymlink, target: outside}, outside, data)
		}

		Convey("to an outside copy of itself, the next tick refuses, naming the link, leaving it and the "+
			"copy", func() {
			soMidRunRefused(plantOutside(cfg.dbBkFile, storeIdentityFile, outside))
		})

		Convey("to an outside file holding another store's identity, the next tick refuses, naming the link, "+
			"not taking the backup for claimed", func() {
			So(os.Remove(link), ShouldBeNil)

			foreign := "0123456789abcdef0123456789abcdef\n"
			plantFileHolding(outside, foreign)
			soMidRunRefused([]byte(foreign))
		})
	})

	for _, kind := range bkNamesKinds() {
		for i := range bkNamesCount {
			conveyBackupNameNotRegular(ctx, t, kind, i)
		}
	}
}

func TestDirTargetWritesNoLink(t *testing.T) {
	Convey("Given a directory backup and a file outside it holding precious", t, func() {
		dir := t.TempDir()
		backup := filepath.Join(dir, "db_bk")
		So(os.Mkdir(backup, logStoreDirPerm), ShouldBeNil)

		outside := filepath.Join(dir, "outside")
		plantFileHolding(outside, bkNamesPrecious)

		link := bkNamesEntry{mode: fs.ModeSymlink, target: outside}
		target := dirTarget{path: backup}
		name := "00000002.wal"
		write := func(w io.Writer) error {
			_, err := w.Write([]byte("shipped"))

			return err
		}

		Convey("a put through a symbolic link planted at its .tmp refuses, leaving the link and file", func() {
			tmp := filepath.Join(backup, name+storeTmpExt)
			So(os.Symlink(outside, tmp), ShouldBeNil)

			soBackupNameTaken(target.put(name, write), tmp)
			soLeftUntouched(tmp, link, outside, []byte(bkNamesPrecious))
			So(filepath.Join(backup, name), shouldNotExist)
		})

		Convey("a put over a symbolic link planted at its name refuses, leaving the link and file, and no "+
			".tmp", func() {
			path := filepath.Join(backup, name)
			So(os.Symlink(outside, path), ShouldBeNil)

			soBackupNameTaken(target.put(name, write), path)
			soLeftUntouched(path, link, outside, []byte(bkNamesPrecious))
			So(path+storeTmpExt, shouldNotExist)
		})

		Convey("a put through a directory planted at its .tmp refuses, leaving the directory", func() {
			tmp := filepath.Join(backup, name+storeTmpExt)
			So(os.Mkdir(tmp, logStoreDirPerm), ShouldBeNil)

			soBackupNameTaken(target.put(name, write), tmp)
			So(bkNamesEntryAt(tmp).mode, ShouldEqual, fs.ModeDir)
		})

		Convey("a remove of a symbolic link planted at its name refuses, leaving the link and file", func() {
			path := filepath.Join(backup, name)
			So(os.Symlink(outside, path), ShouldBeNil)

			soBackupNameTaken(target.remove(name), path)
			soLeftUntouched(path, link, outside, []byte(bkNamesPrecious))
		})

		Convey("an s3 put staging through a symbolic link planted at its upload name in the store's "+
			"directory refuses, leaving the link and file", func() {
			stage := filepath.Join(dir, "queue.db")
			So(os.Mkdir(stage, logStoreDirPerm), ShouldBeNil)

			upload := filepath.Join(stage, backupUploadName)
			So(os.Symlink(outside, upload), ShouldBeNil)

			err := s3Target{stage: stage}.put(name, write)
			So(err, ShouldWrap, errStoreNameTaken)
			So(err.Error(), ShouldContainSubstring, upload+"; move them aside")
			soLeftUntouched(upload, link, outside, []byte(bkNamesPrecious))
		})
	})
}
