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

// This file restores a store from its backup (spec E2): what openStore restores
// from, the restore's steps, a self-contained backup's tar extraction, and
// putting back what an interrupted restore or cloud teardown set aside.

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"syscall"

	"github.com/VertebrateResequencing/wr/clog"
	"github.com/VertebrateResequencing/wr/internal"
)

const (
	// tarBlockLen is the length of a tar block, which a header fills.
	tarBlockLen = 512

	// tarEndLen is the length of the two zero blocks that end a whole tar, as
	// tar.Writer's Close writes them.
	tarEndLen = 2 * tarBlockLen
)

// restorePoint is a point in a restore (spec E2), or, for
// restoreAtEmptyDBFile, in an open before any restore, that logRestoreHook is
// called at.
type restorePoint uint8

const (
	restoreAtCopied      restorePoint = iota // in step 1, after each file is copied
	restoreAtRecovered                       // after step 2
	restoreAtSetAside                        // in step 3, after dbFile is renamed to ".corrupt"
	restoreAtReplaced                        // in step 3, after ".restoring" is renamed to dbFile
	restoreAtEmptyDBFile                     // before an empty dbFile is checked again and replaced
)

// callRestoreHook returns the error of logRestoreHook at at, if it is set,
// wrapping errRestoreHalted.
func callRestoreHook(at restorePoint) error {
	hook := logRestoreHook.Load()
	if hook == nil {
		return nil
	}

	if err := (*hook)(at); err != nil {
		return fmt.Errorf("%w: %w", errRestoreHalted, err)
	}

	return nil
}

// countingReader is r, counting the bytes read from it in n. It is no
// io.Seeker, so a tar.Reader reading it reads, and so counts, every byte it
// skips.
type countingReader struct {
	r io.Reader
	n int64
}

// Read reads from r, adding what it read to n.
func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)

	return n, err
}

// notWholeTar returns errNotSelfContainedBackup for err, an error of
// tar.Reader's Next reading the tar its errors call name, saying it was cut
// short if it ended too soon (see tarCutShort).
func notWholeTar(name string, err error) error {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return tarCutShort(name)
	}

	return fmt.Errorf("%w: %s: %w", errNotSelfContainedBackup, name, err)
}

// tarCutShort returns errNotSelfContainedBackup for the tar its errors call
// name, ending before the two zero blocks that end a whole tar, as a copy or
// download cut short leaves it: restoring the members it holds would restore
// a store missing every write after the cut, or, cut after VERSION, an empty
// one.
func tarCutShort(name string) error {
	return fmt.Errorf("%w: %s was cut short: it ends without the two zero blocks that end a whole tar",
		errNotSelfContainedBackup, name)
}

// endOfTar returns nil if err, what tar.Reader's Next returned having read
// consumed bytes of the tar its errors call name since the end of the last
// member's content, is the io.EOF of a whole tar, and otherwise the error
// refusing it. Next reads the last member's padding, less than a block, then
// returns io.EOF at the end of the tar after no zero block, after one, or
// after the two that end a whole tar, so it read both only if consumed is at
// least tarEndLen.
func endOfTar(name string, err error, consumed int64) error {
	if errors.Is(err, io.EOF) && consumed >= tarEndLen {
		return nil
	}

	return notWholeTar(name, err)
}

// undoRestoreLeftovers puts back what a restore interrupted between its two
// renames set aside (spec E2 order, step 2): with no dbFile, a dbFile +
// ".corrupt" is renamed back to dbFile, durably, as it may be the only copy of
// the data, such as a self-contained backup restored in place. With no dbFile,
// or, if overEmpty, as at a manager start but not a compaction, an empty
// regular one, which holds no data (see putBackOverEmpty), and no ".corrupt",
// a dbFile + ".sync" is renamed to dbFile the same way: it is the
// remote database a cloud teardown killed between its renames left (spec E7),
// and only a whole backup is ever renamed to that name. Then it removes any
// dbFile + ".restoring", and any ".corrupt" beside a directory holding a
// store's files (see storeDirContentAt), the restored store a restore's rename
// to dbFile leaves, so the restore, if still needed, runs again from the
// original dbFile. A ".corrupt" beside a dbFile that is not a directory, even
// an empty file, or is a directory holding none of a store's files, such as an
// empty one or one holding only files no store writes, was not left by a
// restore, whose restored store always holds its VERSION, so it returns
// errCorruptBesideDBFile, removing nothing, naming dbFile as name, as
// configured, and the ".corrupt" by its real path; the error of reading such
// a directory is returned the same way, as what it holds is not known. A
// ".sync" put back is
// logged, so a stale one used in place of dbBkFile can be seen. Before any of
// this, it refuses any ".converting", ".restoring" or ".corrupt" of a type no
// conversion or restore leaves (see refuseLeftoversNotWrs), so that it, and
// the conversion that follows, remove and rename nothing wr did not leave.
func undoRestoreLeftovers(ctx context.Context, dbFile, name string, overEmpty bool) error {
	if err := refuseLeftoversNotWrs(dbFile); err != nil {
		return err
	}

	corrupt := dbFile + storeCorruptSuffix

	if err := putBackOrRefuse(ctx, dbFile, name, corrupt, overEmpty); err != nil {
		return err
	}

	return errors.Join(os.RemoveAll(dbFile+storeRestoringSuffix), os.RemoveAll(corrupt))
}

// refuseLeftoversNotWrs returns errLeftoverNotWrs, naming the first and
// saying it has been left untouched, if dbFile + ".converting" or
// ".restoring" is there but not a directory, which is all a conversion or
// restore makes there, or dbFile + ".corrupt" is there but neither a
// directory nor a regular file, as the dbFile a restore sets aside is a store
// directory or a regular file, such as a bbolt file. Anything else, such as
// a named pipe, a socket or a symbolic link, wr never leaves there, so it is
// not removed, renamed or read. The error gives no advice to start wr again,
// which a manager start adds (see adviseStart).
func refuseLeftoversNotWrs(dbFile string) error {
	for _, leftover := range []struct {
		suffix string
		fileOK bool
	}{
		{storeConvertingSuffix, false}, {storeRestoringSuffix, false}, {storeCorruptSuffix, true},
	} {
		if err := refuseLeftoverNotWrs(dbFile+leftover.suffix, true, leftover.fileOK); err != nil {
			return err
		}
	}

	return nil
}

// PutBackSetAsideDB puts back, as dbFile, what an interrupted restore or
// cloud teardown set aside when it left no dbFile (spec E2 order, step 2): a
// dbFile + ".corrupt", or else a dbFile + ".sync", renamed durably, the
// ".sync" also over an empty regular dbFile (see putBackOverEmpty). It does
// nothing if any other dbFile exists. A ".corrupt" that is neither a
// directory nor a regular file, or a ".sync" that is not a regular file, the
// only things a restore or a teardown leaves there, is not put back, but
// returns errLeftoverNotWrs, leaving it (see putBack). A cloud deploy calls it
// before deciding whether there is a local database to upload, so it sees the
// database the next local manager start would open, and never uploads, or
// blocks reading, a named pipe or what a symbolic link at a ".corrupt" or
// ".sync" leads to. A dbFile that is a symbolic link is worked on at the path
// ResolveDBFile gives it, as a manager start's is, keeping the link, and its
// errors and log name dbFile as configured. One whose path cannot be found,
// as it goes up through a missing directory, leads to nothing set aside, so
// nothing is done, as for a missing dbFile with nothing beside it.
func PutBackSetAsideDB(ctx context.Context, dbFile string) error {
	dbFile = cleanStorePath(dbFile)

	target, err := resolveDBFile(dbFile)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}

	if err != nil {
		return err
	}

	return putBackSetAside(ctx, target, dbFile, true)
}

// putBackOrRefuse is undoRestoreLeftovers before it removes what a restore
// left: it puts back what was set aside beside an absent dbFile, or a ".sync"
// over an empty one, or refuses a corrupt beside a dbFile that a restore did
// not leave there.
func putBackOrRefuse(ctx context.Context, dbFile, name, corrupt string, overEmpty bool) error {
	info, err := os.Lstat(dbFile)

	switch {
	case errors.Is(err, fs.ErrNotExist):
		return putBackSetAside(ctx, dbFile, name, overEmpty)
	case err != nil:
		return err
	case info.IsDir():
		err = refuseCorruptBesideNotStore(dbFile, name, corrupt)
	default:
		err = refuseCorruptBeside(name, corrupt)
	}

	if err != nil {
		return err
	}

	return putBackSynced(ctx, dbFile, name, overEmpty)
}

// putBackSetAside is PutBackSetAsideDB, logging dbFile as name, as
// configured, putting a ".sync" back over an empty dbFile only if overEmpty
// (see putBackSynced).
func putBackSetAside(ctx context.Context, dbFile, name string, overEmpty bool) error {
	if _, err := putBack(dbFile+storeCorruptSuffix, dbFile, name, true); err != nil {
		return err
	}

	return putBackSynced(ctx, dbFile, name, overEmpty)
}

// refuseCorruptBesideNotStore returns errCorruptBesideDBFile, naming the
// directory dir as name and corrupt, if corrupt is there and dir holds none of
// a store's files (see storeDirContentAt), so is not the restored store a
// restore's rename to dir leaves, or the error of reading dir.
func refuseCorruptBesideNotStore(dir, name, corrupt string) error {
	there, err := corruptThere(corrupt)
	if err != nil || !there {
		return err
	}

	content, _, err := storeDirContentAt(dir)
	if err != nil || content == storeDirStore {
		return err
	}

	return corruptBesideError(name, corrupt)
}

// refuseCorruptBeside returns errCorruptBesideDBFile, naming dbFile and
// corrupt, if corrupt is there.
func refuseCorruptBeside(dbFile, corrupt string) error {
	there, err := corruptThere(corrupt)
	if err != nil || !there {
		return err
	}

	return corruptBesideError(dbFile, corrupt)
}

// corruptThere reports whether something is at corrupt.
func corruptThere(corrupt string) (bool, error) {
	_, err := os.Lstat(corrupt)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}

	return err == nil, err
}

// corruptBesideError is the errCorruptBesideDBFile of dbFile, with corrupt
// beside it.
func corruptBesideError(dbFile, corrupt string) error {
	return fmt.Errorf("%w: %s and %s; both have been left untouched, so keep the one holding the data, "+
		"remove the other", errCorruptBesideDBFile, dbFile, corrupt)
}

// syncedBesideFresh reports whether something is at synced and dbFile is a
// directory holding no store (see isFreshStoreDir), named as name.
func syncedBesideFresh(synced, dbFile, name string) (bool, error) {
	_, err := os.Lstat(synced)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}

	if err != nil {
		return false, err
	}

	info, err := os.Lstat(dbFile)
	if err != nil || !info.IsDir() {
		return false, err
	}

	return isFreshStoreDir(dbFile, name)
}

// putBackOverNoStore is putBackOverEmpty, or, if that did not put synced
// back, putBackOverFresh: a dbFile that holds no data, an empty regular file
// or a directory holding no store, counts as absent.
func putBackOverNoStore(synced, dbFile, name string) (bool, error) {
	moved, err := putBackOverEmpty(synced, dbFile, name)
	if err != nil || moved {
		return moved, err
	}

	return putBackOverFresh(synced, dbFile, name)
}

// putBackOverEmpty renames synced, if it is there, over dbFile, if that is an
// empty regular file, durably, saying if it did: an empty dbFile holds no
// data, so it counts as absent (see openEmptyLogStore). A teardown killed
// between writing synced and renaming it over a db file it found empty leaves
// them, and synced holds the only current copy of the data. First it checks
// again that dbFile is still an empty regular file (see recheckEmptyDBFile).
// A synced that is not a regular file is errLeftoverNotWrs, and both are left,
// as beside an absent dbFile. Its errors name dbFile as name.
func putBackOverEmpty(synced, dbFile, name string) (bool, error) {
	besideEmpty, err := syncedBesideEmpty(synced, dbFile)
	if err != nil || !besideEmpty {
		return false, err
	}

	if err = recheckEmptyDBFile(dbFile, name, "the .sync file beside it"); err != nil {
		return false, err
	}

	if err = storeRename(synced, dbFile); err != nil {
		return false, err
	}

	if err = syncDir(filepath.Dir(dbFile)); err != nil {
		return true, notDurableError(err, name, "it was an empty file, so held no store, and has been "+
			"replaced by "+synced)
	}

	return true, nil
}

// syncedBesideEmpty reports whether dbFile is an empty regular file with
// something at synced beside it, returning errLeftoverNotWrs, naming synced,
// if that is not a regular file (see refuseLeftoverNotWrs).
func syncedBesideEmpty(synced, dbFile string) (bool, error) {
	info, err := os.Lstat(dbFile)

	switch {
	case errors.Is(err, fs.ErrNotExist):
		return false, nil
	case err != nil:
		return false, err
	case !info.Mode().IsRegular() || info.Size() != 0:
		return false, nil
	}

	if _, err = os.Lstat(synced); errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}

	return true, refuseLeftoverNotWrs(synced, false, true)
}

// refuseLeftoverNotWrs returns errLeftoverNotWrs, naming path, if it is there
// but is neither a directory, if dirOK, nor a regular file, if fileOK.
func refuseLeftoverNotWrs(path string, dirOK, fileOK bool) error {
	info, err := os.Lstat(path)

	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return err
	case dirOK && info.IsDir(), fileOK && info.Mode().IsRegular():
		return nil
	}

	return fmt.Errorf("%w: %s %s wr leaves there; it has been left untouched, so move it aside",
		errLeftoverNotWrs, path, leftoverNotWrsWhat(dirOK, fileOK))
}

// leftoverNotWrsWhat says what refuseLeftoverNotWrs's path is not, given
// which of a directory and a regular file wr leaves there.
func leftoverNotWrsWhat(dirOK, fileOK bool) string {
	switch {
	case dirOK && fileOK:
		return "is neither a directory nor a regular file, the only things"
	case fileOK:
		return "is not a regular file, the only thing"
	default:
		return "is not a directory, the only thing"
	}
}

// putBackSynced puts back the dbFile + ".sync" a cloud teardown left, which
// is the regular file a backup writes (see putBack), in place of no dbFile,
// or, if overEmpty, of an empty one or a directory holding no store (see
// putBackOverNoStore), logging a warning, naming dbFile as name, as
// configured, if it did. A compaction, which puts back nothing a manager
// start would (spec E6), leaves such a dbFile and its ".sync" as they are.
func putBackSynced(ctx context.Context, dbFile, name string, overEmpty bool) error {
	synced := dbFile + SyncedDBSuffix

	moved, err := putBack(synced, dbFile, name, false)
	if err == nil && !moved && overEmpty {
		moved, err = putBackOverNoStore(synced, dbFile, name)
	}

	if moved {
		clog.Warn(ctx, "recovering: recovered the database from an interrupted teardown's .sync file",
			"db", name, "sync", synced)
	}

	return err
}

// putBack renames setAside, if it is there and dbFile is not, to dbFile,
// durably, saying if it did. A setAside that is neither a regular file nor,
// if dirOK, a directory is errLeftoverNotWrs, and is left (see
// refuseLeftoverNotWrs). A failed directory fsync after the rename says it
// was done (see notDurableError), naming dbFile as name.
func putBack(setAside, dbFile, name string, dirOK bool) (bool, error) {
	_, err := os.Lstat(dbFile)
	if err == nil {
		return false, nil
	}

	if !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}

	if err = refuseLeftoverNotWrs(setAside, dirOK, true); err != nil {
		return false, err
	}

	err = storeRename(setAside, dbFile)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}

	if err != nil {
		return false, err
	}

	if err = syncDir(filepath.Dir(dbFile)); err != nil {
		return true, notDurableError(err, name, "it was absent, and "+setAside+" has been renamed to it")
	}

	return true, nil
}

// putBackOverFresh renames synced, if it is there, to dbFile, if that is a
// directory holding no store (see isFreshStoreDir), durably, saying if it did:
// such a directory holds no data, so it counts as absent, as an empty dbFile
// does (see putBackOverEmpty), and synced holds the cloud's newest database.
// The directory is removed first (see removeFreshStoreDir), which never
// removes a file no store writes: one written into it since fails with
// errDBFileChanged, leaving both. A synced that is not a regular file is
// errLeftoverNotWrs, and both are left. Its errors name dbFile as name.
func putBackOverFresh(synced, dbFile, name string) (bool, error) {
	besideFresh, err := syncedBesideFresh(synced, dbFile, name)
	if err != nil || !besideFresh {
		return false, err
	}

	if err = refuseLeftoverNotWrs(synced, false, true); err != nil {
		return false, err
	}

	if err = removeFreshStoreDir(dbFile, name, freshReplacedBySynced); err != nil {
		return false, err
	}

	return putBack(synced, dbFile, name, false)
}

// openSelfContainedLogStore restores the self-contained backup at cfg.dbFile
// into a store directory there, removing the file, and opens it. If the file
// cannot be restored it is left as it was.
func openSelfContainedLogStore(ctx context.Context, cfg storeConfig) (*logStore, string, error) {
	if err := restoreLogStore(ctx, cfg, dirTarget{path: cfg.dbFile, name: cfg.configuredDBFile}); err != nil {
		return nil, "", err
	}

	s, err := openLogStoreFor(ctx, cfg)

	return s, "restored db directory " + cfg.configuredDBFile + " from self-contained backup file", err
}

// restoreCorruptLogStore restores the log store at cfg.dbFile, which cause
// says is corrupt, from cfg's backup and opens it, with the messages a corrupt
// bbolt file got. With no backup, or one that cannot be
// restored, it returns cause, and dbFile is left as it was.
func restoreCorruptLogStore(ctx context.Context, cfg storeConfig, cause error) (*logStore, string, error) {
	backup, err := backupToRestore(cfg)
	if err != nil || backup == nil {
		return nil, "", errors.Join(cause, err)
	}

	if err = refuseRestoringOverForeign(cfg, cause); err != nil {
		return nil, "", err
	}

	if err = refuseReplacingLostFound(cfg, cause); err != nil {
		return nil, "", err
	}

	if err = restoreLogStore(ctx, cfg, backup); err != nil {
		return nil, fmt.Sprintf("tried to recreate corrupt (?) db file %s from %s (error with original db file "+
			"was: %s)", cfg.configuredDBFile, backup.describe(), cause), errors.Join(cause, err)
	}

	s, err := openLogStoreFor(ctx, cfg)

	return s, fmt.Sprintf("recreated corrupt (?) db file %s from backup file %s (error with original db file "+
		"was: %s)", cfg.configuredDBFile, backup.location(), cause), err
}

// backupToRestore returns the backup cfg names, or nil if there is none,
// including a store backup that holds nothing (see backupHoldsNothing). An S3
// backup is restored from only by a manager that makes backups there: one in
// production deployment, or with forceBackups; a local one by any.
func backupToRestore(cfg storeConfig) (backupTarget, error) {
	if !restoresFrom(cfg) {
		return nil, nil //nolint:nilnil // no backup is not an error
	}

	backup, err := backupTargetAt(cfg.dbBkFile, cfg.deployment)
	if err != nil {
		return nil, err
	}

	form, err := backup.form()
	if err != nil || form == backupNone {
		return nil, err
	}

	if backupHoldsNothing(backup, form) {
		return nil, nil //nolint:nilnil // no backup is not an error
	}

	return backup, nil
}

// restoresFrom reports whether a manager of cfg restores from its dbBkFile.
// One making a development wipe does not: the wipe removed the backup, or,
// when it could not, left it, and the manager starts from an empty DB all the
// same, as develop's did (see wipeDevStore).
func restoresFrom(cfg storeConfig) bool {
	if cfg.dbBkFile == "" || wipesDevStore(cfg) {
		return false
	}

	return !internal.InS3(cfg.dbBkFile) || cfg.deployment == internal.Production || cfg.forceBackups
}

// refuseRestoringOverForeign returns errDamagedStoreHoldsForeign, naming the
// first such file and wrapping cause, the damage, if cfg.dbFile is a
// directory holding a file no store writes (see isStoreWrittenIn), such as an
// IDENTITY holding no store's identity, which a restore, setting the
// directory aside and removing it, would delete; but what counts for nothing
// in a store's directory (see countsForNothing), its backup stage and a
// lost+found, which refuseReplacingLostFound judges, is not such a file. An
// IDENTITY it cannot read fails it with that error, as it is not known to be
// wr's to delete.
func refuseRestoringOverForeign(cfg storeConfig, cause error) error {
	entries, err := os.ReadDir(cfg.dbFile)

	switch {
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, syscall.ENOTDIR):
		return nil
	case err != nil:
		return unreadableOr(err, cfg.configuredDBFile)
	}

	for _, entry := range entries {
		written, errw := isStoreWrittenIn(cfg.dbFile, entry, true)
		if errw != nil {
			return unreadableOr(errw, cfg.configuredDBFile)
		}

		if !written && !countsForNothing(cfg.dbFile, entry, true) {
			return fmt.Errorf("%w: %s is a damaged store, but it holds %s, which no store writes; it has been "+
				"left untouched, so move that file out of it and start wr again to restore it from backup "+
				"(the damage: %w)", errDamagedStoreHoldsForeign, cfg.configuredDBFile, entry.Name(), cause)
		}
	}

	return nil
}

// refuseReplacingLostFound returns ErrDBUnreadable wrapping
// errStoreDirHoldsLostFound and cause, the damage, saying wr could not remove
// cfg.dbFile, if it is a directory holding a lost+found (see isLostFound), as
// an ext4 mount point does: a restore, setting the directory aside by rename
// and removing it, would move and remove the lost+found, which wr never does,
// and a mount point cannot be renamed. Nothing is restored, so nothing is
// left beside dbFile, and dbFile is left untouched, as the removal of a
// directory holding no store leaves one it cannot remove (see removeFreshDir).
func refuseReplacingLostFound(cfg storeConfig, cause error) error {
	info, err := os.Lstat(filepath.Join(cfg.dbFile, lostFoundName))

	switch {
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, syscall.ENOTDIR):
		return nil
	case err != nil:
		return unreadableOr(err, cfg.configuredDBFile)
	case !isLostFound(fs.FileInfoToDirEntry(info)):
		return nil
	}

	return &dbUnreadableError{name: cfg.configuredDBFile, err: fmt.Errorf("%w (the damage: %w)",
		errStoreDirHoldsLostFound, cause), done: "it holds a damaged store, and wr was replacing it with " +
		freshReplacedByBackup + ", but could not remove it; it has been left untouched"}
}

// restoreLogStore replaces cfg.dbFile, dbFile below, with a store restored
// from backup (spec E2), never touching dbFile until the restored store has recovered: it is
// built and recovered in dbFile + ".restoring", which on any error is
// removed, then dbFile, if there, is renamed to dbFile + ".corrupt", the
// restored store renamed to dbFile, and ".corrupt" removed. A crash at any
// point leaves dbFile as it was, set aside as ".corrupt" with no dbFile, which
// the next open renames back (see undoRestoreLeftovers), or the restored store;
// the next open removes the rest of what this one left, and restores again if
// it still needs to. A failure to read the backup or the restored store, which
// leaves dbFile untouched, is ErrDBUnreadable as at any open (see
// unreadableOr), never taken for damage.
func restoreLogStore(ctx context.Context, cfg storeConfig, backup backupTarget) error {
	dbFile := cfg.dbFile
	restoring := dbFile + storeRestoringSuffix

	if err := prepareRestore(ctx, cfg, restoring, backup); err != nil {
		if !errors.Is(err, errRestoreHalted) {
			err = errors.Join(err, os.RemoveAll(restoring))
		}

		return unreadableOr(err, cfg.configuredDBFile)
	}

	return replaceWithRestored(dbFile, restoring)
}

// prepareRestore is restore steps 1 and 2: it fills restoring with a store
// from backup, then recovers it, closes it and makes it durable.
func prepareRestore(ctx context.Context, cfg storeConfig, restoring string, backup backupTarget) error {
	if err := os.RemoveAll(restoring); err != nil {
		return err
	}

	if err := os.Mkdir(restoring, logStoreDirPerm); err != nil {
		return err
	}

	if err := fillRestoring(ctx, cfg, restoring, backup); err != nil {
		return err
	}

	// Only a store backup gets here without VERSION: requireVersionMember
	// refuses a self-contained one that lacks it, and a bbolt build writes one.
	if _, err := os.Stat(filepath.Join(restoring, storeVersionFile)); err != nil {
		return fmt.Errorf("%w: backup %s holds no %s, as a first backup, or one started again, cut short "+
			"before it was whole does not; move it aside to let the store start without it: %w", errNotABackup,
			backup.location(), storeVersionFile, err)
	}

	s, err := openLogStore(ctx, restoring)
	if err != nil {
		return err
	}

	if err = errors.Join(s.close(ctx), syncTree(restoring)); err != nil {
		return err
	}

	return callRestoreHook(restoreAtRecovered)
}

// fillRestoring copies backup's files into restoring: a store backup's files,
// a self-contained backup's tar members, or a store built from an old bbolt
// backup, read-only; but not an IDENTITY holding no store's identity (see
// leaveOutForeignIdentity).
func fillRestoring(ctx context.Context, cfg storeConfig, restoring string, backup backupTarget) error {
	if err := copyBackupInto(ctx, cfg, restoring, backup); err != nil {
		return err
	}

	return leaveOutForeignIdentity(ctx, restoring, backup)
}

// copyBackupInto is fillRestoring before it leaves out a foreign IDENTITY.
func copyBackupInto(ctx context.Context, cfg storeConfig, restoring string, backup backupTarget) error {
	form, err := backup.form()
	if err != nil {
		return err
	}

	if form == backupStore {
		return copyStoreBackup(ctx, restoring, backup)
	}

	path, done, err := backup.fetchFile(restoring)
	if err != nil {
		return err
	}

	err = errors.Join(fillFromFile(ctx, cfg, restoring, path, backup.location()), done())
	if isBoltReadError(err) {
		return unreadableError(err, backup.location())
	}

	return err
}

// copyStoreBackup copies every file of the store backup into restoring, then
// rebuilds each wal file from the parts an incremental backup holds of it (see
// assembleWALParts). A backup holding a name that leads out of it, as an S3
// object's can, is errNotABackup, and nothing is copied. A .tmp file is not
// copied: it is what a put that a crash cut short staged, never part of the
// backup, and recovery would take a partial copy of a sealed segment,
// NNNNNNNN.hist.tmp, as the open segment, holding history past the backup's
// log. Nor is the backup's mark, which only says which tick last changed the
// backup; one that holds no mark a tick puts (see isBackupMark), or that cannot
// be read, is not known to be wr's, so it is named in the warning below too
// (see withForeignMark). Nor is a file whose whole name no store writes (see
// isStoreWritten), which the backup's location held besides the backup: it is
// left out, and its name logged at warn, so the restored store holds only a
// store's files, as is a subdirectory, which no store writes: it is not read,
// and anything else that is not a regular file, such as a symbolic link: it
// is neither followed nor read (see backupNonFiles).
func copyStoreBackup(ctx context.Context, restoring string, backup backupTarget) error {
	entries, non, err := backup.list()
	if err != nil {
		return err
	}

	leadsOut := func(e backupEntry) bool { return !filepath.IsLocal(filepath.FromSlash(e.name)) }
	if i := slices.IndexFunc(entries, leadsOut); i >= 0 {
		return fmt.Errorf("%w: backup %s holds %q, a name leading out of it", errNotABackup, backup.location(),
			entries[i].name)
	}

	copied, skipped := partitionBackupFiles(entries, backup.putsThroughTmp())
	skipped = withForeignMark(backup, entries, skipped)

	for _, entry := range copied {
		if err = backup.download(entry.name, filepath.Join(restoring, filepath.FromSlash(entry.name))); err != nil {
			return err
		}

		if err = callRestoreHook(restoreAtCopied); err != nil {
			return err
		}
	}

	warnRestoreSkipped(ctx, backup, skipped, non)

	return assembleWALParts(restoring)
}

// partitionBackupFiles returns the files of entries, a store backup's, that a
// restore copies: a store's (see isStoreFileName), but not those it was writing
// (see isStoreTmpName), nor the backup's mark (see backupMarkFile), which a
// store's directory never holds, nor, if markTmpOurs, as the backup's put
// writes through it (see backupTarget.putsThroughTmp), its .tmp; and the names
// of the files no store writes there, those a store writes only in its own
// directory (see isStoreLocalName) among them, and a backup-mark.tmp no store
// writes there, which it leaves out.
func partitionBackupFiles(entries []backupEntry, markTmpOurs bool) ([]backupEntry, []string) {
	var (
		copied  []backupEntry
		skipped []string
	)

	for _, entry := range entries {
		switch {
		case isStoreLocalName(entry.name):
			skipped = append(skipped, entry.name)
		case isStoreTmpName(entry.name), entry.name == backupMarkFile, markTmpOurs && entry.name == backupMarkTmpName:
		case isStoreFileName(entry.name):
			copied = append(copied, entry)
		default:
			skipped = append(skipped, entry.name)
		}
	}

	return copied, skipped
}

// withForeignMark returns skipped, with backupMarkFile added if entries,
// backup's files, hold it and it holds no mark a tick puts (see isBackupMark),
// reading no more of it than storeVersionQuoted+1 bytes. One it cannot read is
// not known to be wr's, so it is named too; as the restore never copies it, a
// failure to read it fails nothing.
func withForeignMark(backup backupTarget, entries []backupEntry, skipped []string) []string {
	if !slices.ContainsFunc(entries, func(e backupEntry) bool { return e.name == backupMarkFile }) {
		return skipped
	}

	if data, err := backup.readStart(backupMarkFile, storeVersionQuoted); err == nil && isBackupMark(data) {
		return skipped
	}

	return append(skipped, backupMarkFile)
}

// leaveOutForeignIdentity removes from restoring the copy of backup's IDENTITY
// if it holds no store's identity, logging at warn that the restore left it
// out (see warnRestoreSkipped): the restored store then gets an identity of
// its own when it opens, as one restored from a backup holding no IDENTITY
// does, rather than its open refusing the copy (see storeIdentity). The
// backup's file, another program's, is left as it was, for the store's first
// tick to refuse (errBackupForeignFile). No more of the copy is read than
// storeVersionQuoted+1 bytes, as no store's IDENTITY is longer.
func leaveOutForeignIdentity(ctx context.Context, restoring string, backup backupTarget) error {
	path := filepath.Join(restoring, storeIdentityFile)

	data, err := readFileStart(path, storeVersionQuoted)

	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return err
	case isStoreFileContent(storeIdentityFile, data):
		return nil
	}

	if err = os.Remove(path); err != nil {
		return err
	}

	warnRestoreSkipped(ctx, backup, []string{storeIdentityFile}, backupNonFiles{})

	return nil
}

// warnRestoreSkipped logs at warn, if there are any, skipped, the names of the
// files no store writes that a restore from backup left out, and non, the
// names of the backup's subdirectories and its other entries that are not
// regular files, which it did not read.
func warnRestoreSkipped(ctx context.Context, backup backupTarget, skipped []string, non backupNonFiles) {
	if len(skipped) > 0 || !non.empty() {
		clog.Warn(ctx, restoreForeignSkippedLogMsg, "backup", backup.describe(), "files", skipped, "dirs", non.dirs,
			"others", non.others)
	}
}

// fillFromFile fills restoring from the one-file backup at path, which its
// errors call name, the backup's location (path itself is a temporary download
// of an S3 backup, or a link's target): the members of a self-contained
// backup, or a store built from a bbolt file, once cfg.dbFile's filesystem is
// known to have room for it, reporting the build's progress in the upgrade
// sidecar of cfg.configuredDBFile.
func fillFromFile(ctx context.Context, cfg storeConfig, restoring, path, name string) error {
	isTar, err := hasTarMagic(path, name)
	if err != nil {
		return err
	}

	if isTar {
		return extractStoreBackup(path, name, restoring)
	}

	isBolt, err := hasBoltMagic(path, name)
	if err != nil {
		return err
	}

	if !isBolt {
		return fmt.Errorf("%w: %s", errNotABackup, name)
	}

	if err = checkFreeSpaceFor(path, name, filepath.Dir(cfg.dbFile), internal.DirOf(cfg.configuredDBFile)); err != nil {
		return err
	}

	upgrade := newDBUpgradeReporter(ctx, cfg.configuredDBFile)
	err = buildStoreFromBolt(ctx, path, name, restoring, upgrade)
	upgrade.finish(err)

	return err
}

// extractStoreBackup writes each member of the self-contained backup at path,
// which its errors call name, into dir, refusing a file that is not a whole
// tar (see extractTar) of regular files named without a directory, one of them
// VERSION.
func extractStoreBackup(path, name, dir string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}

	root, err := os.OpenRoot(dir)
	if err != nil {
		return errors.Join(err, f.Close())
	}

	err = extractTar(&countingReader{r: f}, root, name)
	if err == nil {
		err = requireVersionMember(root, name)
	}

	return errors.Join(err, root.Close(), f.Close())
}

// extractTar writes each member of the tar r, which its errors call name, into
// root. It refuses a tar that ends without the two zero blocks that end a
// whole one, as a copy cut short at a member's end leaves it, for which
// tar.Reader's Next returns io.EOF all the same (see tarCutShort); it reads
// nothing after them, so any zero padding that follows is no matter.
func extractTar(r *countingReader, root *os.Root, name string) error {
	tr := tar.NewReader(r)

	hdr, err := tr.Next()
	if err != nil {
		return notWholeTar(name, err)
	}

	for {
		if !isBackupMember(hdr) {
			return fmt.Errorf("%w: %s holds %q", errNotSelfContainedBackup, name, hdr.Name)
		}

		if err = extractBackupMember(tr, root, name, hdr.Name); err != nil {
			return err
		}

		read := r.n

		hdr, err = tr.Next()
		if err != nil {
			return endOfTar(name, err, r.n-read)
		}
	}
}

// isBackupMember reports whether hdr can be a member of a self-contained
// backup: a regular file named without a directory. "." and ".." name
// directories, so are refused.
func isBackupMember(hdr *tar.Header) bool {
	return hdr.Typeflag == tar.TypeReg && filepath.Base(hdr.Name) == hdr.Name && hdr.Name != "." && hdr.Name != ".."
}

// extractBackupMember writes the rest of tr's current member, of the tar its
// errors call tarName, to name in root, refusing a name an earlier member had.
func extractBackupMember(tr *tar.Reader, root *os.Root, tarName, name string) error {
	out, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, dbFilePermission)
	if errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("%w: %s holds %q more than once: %w", errNotSelfContainedBackup, tarName, name, err)
	}

	if err != nil {
		return err
	}

	_, err = io.Copy(out, tr)
	if errors.Is(err, io.ErrUnexpectedEOF) {
		err = tarCutShort(tarName)
	}

	if err = errors.Join(err, out.Close()); err != nil {
		return err
	}

	return callRestoreHook(restoreAtCopied)
}

// requireVersionMember refuses the self-contained backup its error calls name,
// extracted into root, if it held no VERSION: a self-contained backup always
// holds one, and, unlike an incremental backup, none is a first backup cut
// short.
func requireVersionMember(root *os.Root, name string) error {
	_, err := root.Stat(storeVersionFile)
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%w: %s holds no %s; move it aside to let the store start without it",
			errNotSelfContainedBackup, name, storeVersionFile)
	}

	return err
}

// syncTree fsyncs every regular file and directory under dir, dir included.
func syncTree(dir string) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}

	err = fs.WalkDir(root.FS(), ".", func(path string, entry fs.DirEntry, err error) error {
		if err != nil || (!entry.IsDir() && !entry.Type().IsRegular()) {
			return err
		}

		f, err := root.Open(path)
		if err != nil {
			return err
		}

		return errors.Join(f.Sync(), f.Close())
	})

	return errors.Join(err, root.Close())
}

// replaceWithRestored is restore step 3: it sets dbFile aside as
// dbFile + ".corrupt", if it is there, renames restoring to dbFile, durably,
// then removes ".corrupt".
func replaceWithRestored(dbFile, restoring string) error {
	corrupt := dbFile + storeCorruptSuffix

	err := setAside(dbFile, corrupt)
	if err != nil {
		return err
	}

	if err = storeRename(restoring, dbFile); err != nil {
		return err
	}

	if err = syncDir(filepath.Dir(dbFile)); err != nil {
		return err
	}

	if err = callRestoreHook(restoreAtReplaced); err != nil {
		return err
	}

	return os.RemoveAll(corrupt)
}

// setAside renames dbFile, if it is there, to corrupt.
func setAside(dbFile, corrupt string) error {
	_, err := os.Lstat(dbFile)

	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return err
	}

	if err = storeRename(dbFile, corrupt); err != nil {
		return err
	}

	return callRestoreHook(restoreAtSetAside)
}
