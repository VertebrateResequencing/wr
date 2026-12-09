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

// This file is the development wipe (spec E3), which removes a development
// manager's DB and backup so it starts from an empty DB.

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"

	"github.com/VertebrateResequencing/wr/clog"
	"github.com/VertebrateResequencing/wr/internal"
)

// wipeRemoveHook, a test seam nil outside tests, is called by a development
// wipe before it removes each file of a directory it judged, with the file's
// name; an error it returns stops the wipe there, as a crash would.
var wipeRemoveHook atomic.Pointer[func(name string) error] //nolint:gochecknoglobals // a test seam

// wipeDevStore, if cfg asks for a development wipe (see wipesDevStore), removes
// everything the DB at cfg.dbFile owns, so that a development manager starts
// from an empty DB (spec E3): dbFile, a file, or a directory's files a store
// writes (see storeFilesRemoval), the directories a conversion or restore left
// beside it, the ".sync" file a cloud teardown left beside it (which an open
// would otherwise put back as dbFile), but not a directory there, which no
// teardown leaves, so is kept and logged at warn (see wipedLeftovers), the
// bbolt files a conversion kept for rollback beside dbFile and the backup, but
// not a directory named as one, which is kept and logged at warn likewise (see
// boltPreSiblings), nor, beside an S3 backup, the objects under a prefix named
// as one, which are kept and their prefix logged likewise (see
// s3Target.removeAll), and the backup at cfg.dbBkFile (see wipeDevBackup). The
// ".upgrade" sidecar is left, as is the ".lock" file, which the caller holds.
// Files no store writes in dbFile or the backup are kept, and logged at warn;
// a dbFile directory left holding them is not a store, so the open then
// refuses it, naming one. A dbFile it cannot remove fails the wipe, as an open
// of a half-removed store would be worse, and so does one that is a directory
// holding files no store writes and none of a store's, which it leaves
// untouched (see storeDirContentOf), and one, or a leftover or bbolt file
// beside it, that is neither a directory, a regular file nor a symbolic link,
// of which only the link is removed (see refuseNotRemovable), which it refuses
// before removing anything. A backup it cannot remove is logged at warn, as
// develop's wipe logged it, and left: the open then starts from an empty DB
// all the same (see restoresFrom).
func wipeDevStore(ctx context.Context, cfg storeConfig) error {
	if !wipesDevStore(cfg) {
		return nil
	}

	if err := wipeDevDBFile(ctx, cfg); err != nil {
		return fmt.Errorf("wipe development db %s: %w", cfg.configuredDBFile, err)
	}

	kept, keptBeside, err := wipeDevBackup(cfg.dbBkFile, cfg.forceBackups)
	if err != nil {
		clog.Warn(ctx, "Failed to remove database backup file", "path", cfg.dbBkFile, "err", err)
	}

	warnWipeKept(ctx, cfg.dbBkFile, kept)
	warnWipeKeptBeside(ctx, keptBeside)

	return nil
}

// wipesDevStore reports whether a manager of cfg makes a development wipe.
func wipesDevStore(cfg storeConfig) bool {
	return cfg.wipeDevDB && cfg.deployment == internal.Development
}

// wipeDevDBFile is wipeDevStore's wipe of cfg.dbFile and the leftovers beside
// it (see removeOwned), logging at warn the files no store writes it kept in a
// dbFile directory, and, under the directory holding them, the leftovers it
// kept (see wipedLeftovers) and the directories named as bbolt files E1 keeps
// (see boltPreSiblings).
func wipeDevDBFile(ctx context.Context, cfg storeConfig) error {
	if err := refuseNotStoreDir(cfg.dbFile, cfg.configuredDBFile); err != nil {
		return err
	}

	suffixes, keptLeftovers, err := wipedLeftovers(cfg.dbFile)
	if err != nil {
		return err
	}

	kept, keptBeside, err := removeOwned(cfg.dbFile, cfg.configuredDBFile, true, suffixes...)
	if err != nil {
		return err
	}

	warnWipeKept(ctx, cfg.configuredDBFile, kept)
	warnWipeKeptBeside(ctx, append(keptLeftovers, keptBeside...))

	return nil
}

// wipedLeftovers returns the suffixes, of those naming what a conversion, a
// restore or a cloud teardown leaves beside dbFile, at which a development
// wipe removes what is there, and, apart, the paths it keeps: a directory
// where wr leaves none, which is not wr's. A conversion or a restore leaves a
// directory at its ".converting", ".restoring" or ".corrupt", as an open
// allows (see refuseLeftoversNotWrs), but a teardown leaves only the regular
// file a backup writes at ".sync", as an open puts back (see putBackSynced),
// so a directory there is kept, as one named as a bbolt file E1 keeps is (see
// boltPreSiblings).
func wipedLeftovers(dbFile string) ([]string, []string, error) {
	var suffixes, kept []string

	for _, leftover := range []struct {
		suffix string
		dirOK  bool
	}{
		{storeConvertingSuffix, true}, {storeRestoringSuffix, true}, {storeCorruptSuffix, true},
		{SyncedDBSuffix, false},
	} {
		path := dbFile + leftover.suffix

		info, err := os.Lstat(path)

		switch {
		case errors.Is(err, fs.ErrNotExist):
			continue
		case err != nil:
			return nil, nil, err
		case info.IsDir() && !leftover.dirOK:
			kept = append(kept, path)
		default:
			suffixes = append(suffixes, leftover.suffix)
		}
	}

	return suffixes, kept, nil
}

// removeOwned removes path + each of suffixes, every sibling of path whose
// name is path's followed by storeBoltPreInfix, then path (see
// storeFilesRemoval, with storeDir saying whether path is a store's directory
// rather than a backup's), returning the names of the files it kept in a path
// that is a directory, and the paths of the directories beside path it kept
// (see boltPreSiblings). An empty path owns nothing, so nothing is removed. The
// suffixed paths go first, so that a crash part way never leaves a
// ".converting" whose SOURCE names a bbolt file already removed. Before
// removing any of them, it refuses them all if any is not wr's to remove (see
// refuseNotRemovable), naming path as name, and each other by its own path,
// which is name plus its suffix unless path is the target of a link at name,
// so a refusal never leaves a half-wiped store. It judges path's files (see
// storeFilesRemoval) before removing anything too, so a file there it cannot
// read fails it with nothing removed.
func removeOwned(path, name string, storeDir bool, suffixes ...string) ([]string, []string, error) {
	if path == "" {
		return nil, nil, nil
	}

	paths, keptBeside, err := leftoverPaths(path, suffixes)
	if err != nil {
		return nil, nil, err
	}

	if err = refuseAnyNotRemovable(path, name, storeDir, paths); err != nil {
		return nil, nil, err
	}

	removeFiles, err := storeFilesRemoval(path, storeDir)
	if err != nil {
		return nil, nil, err
	}

	for _, p := range paths {
		if err = os.RemoveAll(p); err != nil {
			return nil, nil, err
		}
	}

	kept, err := removeFiles()

	return kept, keptBeside, err
}

// leftoverPaths returns path + each of suffixes, then every sibling of path
// whose name is path's followed by storeBoltPreInfix, and, apart, the paths of
// the directories of such a name, which are kept (see boltPreSiblings).
func leftoverPaths(path string, suffixes []string) ([]string, []string, error) {
	siblings, kept, err := boltPreSiblings(path)
	if err != nil {
		return nil, nil, err
	}

	paths := make([]string, 0, len(suffixes)+len(siblings))
	for _, suffix := range suffixes {
		paths = append(paths, path+suffix)
	}

	return append(paths, siblings...), kept, nil
}

// boltPreSiblings returns the paths beside path whose names are path's
// followed by storeBoltPreInfix, and, apart, those that are directories: E1
// keeps a bbolt file there, so a directory of such a name is not wr's, and is
// kept.
func boltPreSiblings(path string) ([]string, []string, error) {
	dir := filepath.Dir(path)

	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, nil, err
	}

	pre := filepath.Base(path) + storeBoltPreInfix

	var paths, dirs []string

	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), pre) {
			continue
		}

		sibling := filepath.Join(dir, entry.Name())

		if entry.IsDir() {
			dirs = append(dirs, sibling)
		} else {
			paths = append(paths, sibling)
		}
	}

	return paths, dirs, nil
}

// refuseAnyNotRemovable is the first error of refuseNotRemovable of path,
// naming it as name, then of each of leftovers, naming it by its own path.
func refuseAnyNotRemovable(path, name string, storeDir bool, leftovers []string) error {
	if err := refuseNotRemovable(path, name, storeDir); err != nil {
		return err
	}

	for _, p := range leftovers {
		if err := refuseNotRemovable(p, p, storeDir); err != nil {
			return err
		}
	}

	return nil
}

// refuseNotRemovable returns errNotStoreOrFile if storeDir, else
// errNotABackup, naming path as name and saying it has been left untouched,
// if path is neither absent, a directory, a regular file, such as the bbolt
// file wr wrote, nor a symbolic link, of which only the link is removed: wr
// writes no named pipe, socket or device there. A path that is not name, as
// the target of a link at name is, is said to be where name leads.
func refuseNotRemovable(path, name string, storeDir bool) error {
	info, err := os.Lstat(path)

	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return err
	case info.IsDir(), info.Mode().IsRegular(), info.Mode()&fs.ModeSymlink != 0:
		return nil
	}

	taken, what := errNotStoreOrFile, name
	if !storeDir {
		taken, what = errNotABackup, "backup "+name
	}

	if path != name {
		return fmt.Errorf("%w: %s leads to %s, which is neither a directory nor a regular file; it has been left "+
			"untouched", taken, what, path)
	}

	return fmt.Errorf("%w: %s is neither a directory, a regular file nor a symbolic link; it has been left "+
		"untouched", taken, what)
}

// storeFilesRemoval returns a function that removes path if it is not a
// directory: a regular file or a symbolic link, as removeOwned refuses
// anything else. If it is, the function removes each of its files a store
// writes, judged now (see storeDirFilesToRemove, which storeDir is passed
// to), by their whole names, and returns the names of the files it kept,
// which no store writes. It keeps the directory, even emptied: wr may not
// have made it, it may be a mount point, which cannot be removed, and the
// next open makes a store in it, or the next tick a backup.
func storeFilesRemoval(path string, storeDir bool) (func() ([]string, error), error) {
	info, err := os.Lstat(path)

	switch {
	case errors.Is(err, fs.ErrNotExist):
		return func() ([]string, error) { return nil, nil }, nil
	case err != nil:
		return nil, err
	case !info.IsDir():
		return func() ([]string, error) { return nil, os.Remove(path) }, nil
	}

	removed, kept, err := storeDirFilesToRemove(path, storeDir)
	if err != nil {
		return nil, err
	}

	return func() ([]string, error) { return removeJudged(path, removed, kept) }, nil
}

// storeDirFilesToRemove returns the names of the entries in the directory dir
// that a development wipe removes, and of those it keeps: each it wipes (see
// isWipedIn) is removed; one that counts for nothing in what dir holds (see
// countsForNothing), as a lost+found does, is neither; any other is
// kept, such as a subdirectory named as a store's file, or an IDENTITY, or a
// backup's VERSION, holding no store's.
func storeDirFilesToRemove(dir string, storeDir bool) ([]string, []string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, nil, err
	}

	var removed, kept []string

	for _, entry := range entries {
		wiped, errw := isWipedIn(dir, entry, storeDir)

		switch {
		case errw != nil:
			return nil, nil, errw
		case wiped:
			removed = append(removed, entry.Name())
		case !countsForNothing(dir, entry, storeDir):
			kept = append(kept, entry.Name())
		}
	}

	return removed, kept, nil
}

// isWipedIn reports whether a development wipe removes entry, of the
// directory dir: a file a store writes (see isStoreWrittenIn, which storeDir
// is passed to), or, if storeDir, as dir is a store's directory, its backup
// stage (see isBackupStage).
func isWipedIn(dir string, entry fs.DirEntry, storeDir bool) (bool, error) {
	written, err := isStoreWrittenIn(dir, entry, storeDir)
	if err != nil {
		return false, err
	}

	return written || (storeDir && isBackupStage(entry)), nil
}

// removeJudged removes the entries removed of the directory dir, kept naming
// the others, and returns kept.
func removeJudged(dir string, removed, kept []string) ([]string, error) {
	for _, name := range marksFirst(removed) {
		if hook := wipeRemoveHook.Load(); hook != nil {
			if err := (*hook)(name); err != nil {
				return nil, err
			}
		}

		if err := os.RemoveAll(filepath.Join(dir, name)); err != nil {
			return nil, err
		}
	}

	return kept, nil
}

// marksFirst returns names with those whose last element is backup-mark or
// backup-mark.tmp first, the rest after them in their order, so that a wipe
// removing them in that order and cut short never leaves a backup holding
// only wr's mark, which no later wipe or tick takes for a store's backup, as
// the mark never makes a location a store's on its own (see judgeStoreName).
func marksFirst(names []string) []string {
	isMark := func(name string) bool {
		base := path.Base(name)

		return base == backupMarkFile || base == backupMarkTmpName
	}

	marks := slices.DeleteFunc(slices.Clone(names), func(name string) bool { return !isMark(name) })

	return append(marks, slices.DeleteFunc(slices.Clone(names), isMark)...)
}

// warnWipeKeptBeside logs at warn, as warnWipeKept does, the paths of what a
// development wipe kept beside dbFile or the backup, once for each directory
// holding them, naming them in it in their order. A path ending in "/", an S3
// prefix's key (see s3Target.removeAll), is named with that "/", under the
// key of the prefix holding it, "." for a bucket's top level.
func warnWipeKeptBeside(ctx context.Context, kept []string) {
	var dirs []string

	names := make(map[string][]string)

	for _, path := range kept {
		trimmed, prefix := strings.CutSuffix(path, "/")

		dir, name := filepath.Dir(trimmed), filepath.Base(trimmed)
		if prefix {
			name += "/"
		}

		if _, seen := names[dir]; !seen {
			dirs = append(dirs, dir)
		}

		names[dir] = append(names[dir], name)
	}

	for _, dir := range dirs {
		warnWipeKept(ctx, dir, names[dir])
	}
}

// warnWipeKept logs at warn, if there are any, the names of the files no store
// writes that a development wipe kept in the directory or S3 prefix path.
func warnWipeKept(ctx context.Context, path string, kept []string) {
	if len(kept) > 0 {
		clog.Warn(ctx, devWipeKeptLogMsg, "path", path, "files", kept)
	}
}

// wipeDevBackup removes a development manager's backup at dbBkFile and the
// bbolt files a conversion kept beside it, returning the names of the files
// no store writes it kept in the backup, and the paths of the directories, or
// the keys of the S3 prefixes, it kept beside it (see backupTarget.removeAll).
// An S3 backup is removed only when forceBackups, as a development manager
// otherwise makes none.
func wipeDevBackup(dbBkFile string, forceBackups bool) ([]string, []string, error) {
	if internal.InS3(dbBkFile) && !forceBackups {
		return nil, nil, nil
	}

	backup, err := backupTargetAt(dbBkFile, internal.Development)
	if err != nil {
		return nil, nil, err
	}

	if err = refuseNotStoreBackup(backup); err != nil {
		return nil, nil, err
	}

	return backup.removeAll()
}
