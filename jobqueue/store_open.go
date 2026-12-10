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

// This file holds what openStore does before it reads a store: the lock beside
// dbFile that keeps two managers off one store, the VERSION check that refuses
// a store written by a newer wr (spec C7), the store's identity that tells its
// incremental backup from another store's (E4), and the open order (E2).

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/VertebrateResequencing/wr/internal"
)

const (
	// storeLockSuffix makes dbFile's lock file name. The lock is beside the
	// store directory, not in it, because restore and the dev wipe remove or
	// rename dbFile while the lock is held (spec "Location, lock, ...").
	storeLockSuffix = ".lock"

	// storeLockRetry is how often a held lock is tried again, as bbolt
	// retries its own flock.
	storeLockRetry = 50 * time.Millisecond

	// storeVersionFile names the file in a store directory saying which
	// format it is in.
	storeVersionFile = "VERSION"

	// storeVersionPrefix starts storeVersionFile's one line, which ends in
	// the format's number and a newline.
	storeVersionPrefix = "wr-store "

	// storeVersion is the store format this wr reads and writes.
	storeVersion = 1

	// storeIdentityFile names the file in a store directory, and in its
	// incremental backup, holding the store's identity: storeIdentityBytes
	// random bytes in hex and a newline. A store gets a new one when it is
	// made, converted or restored from a self-contained backup, which does
	// not hold it, and keeps the one a restore from its incremental backup
	// copies (spec E4).
	storeIdentityFile  = "IDENTITY"
	storeIdentityBytes = 16

	// storeVersionQuoted is how many bytes of a VERSION naming no store format
	// its errStoreCorrupt quotes, so a large garbage file makes a short error.
	storeVersionQuoted = 64

	// storeTmpExt ends the name of a file still being written.
	storeTmpExt = ".tmp"

	// storeConvertingSuffix, storeRestoringSuffix and storeCorruptSuffix make
	// the names of the directories a conversion (spec E1) and a restore (E2)
	// build or set aside beside dbFile.
	storeConvertingSuffix = ".converting"
	storeRestoringSuffix  = ".restoring"
	storeCorruptSuffix    = ".corrupt"

	// storeForeignTmpKeptLogMsg is logged at warn, with the names, by a
	// recovery that finds .tmp files no store writes in the store's directory,
	// or directories named as files a store writes or was writing, which it
	// leaves (see removeTmpFiles).
	storeForeignTmpKeptLogMsg = "recovery left .tmp files and directories no store writes in the store directory"

	// restoreForeignSkippedLogMsg is logged at warn, with the names, by a
	// restore from a store backup holding files no store writes, or
	// subdirectories or other entries that are not regular files, such as
	// symbolic links, which it does not copy into the store (see
	// copyStoreBackup).
	restoreForeignSkippedLogMsg = "restore left out files and directories no store writes in the backup"

	// devWipeKeptLogMsg is logged at warn, with the path and the names, by a
	// development wipe that keeps files no store writes in the db directory or
	// the backup.
	devWipeKeptLogMsg = "development wipe left files no store writes"

	// storeBoltPreInfix follows dbFile or dbBkFile in the name of a bbolt
	// file a conversion keeps for rollback, and precedes the version that
	// wrote it.
	storeBoltPreInfix = ".bolt-pre-"
)

// SyncedDBSuffix follows a db file's path in the name of the file a cloud
// teardown backs the remote manager's database up to, before renaming it to the
// db file. A manager that finds no db file but this file opens it as the db
// file, as a teardown killed between those renames leaves it.
const SyncedDBSuffix = ".sync"

const (
	// storeTarMagicOffset and storeTarMagic say where a tar header, and so a
	// self-contained backup, holds its "ustar" magic.
	storeTarMagicOffset = 257
	storeTarMagic       = "ustar"
)

var (
	// logRestoreHook, a test seam nil outside tests, is called at each
	// restorePoint of a restore; an error it returns ends the restore there as
	// a crash would, leaving what the restore made so far for the next open.
	logRestoreHook atomic.Pointer[func(at restorePoint) error] //nolint:gochecknoglobals // a test seam

	// errRestoreHalted wraps an error of logRestoreHook's.
	errRestoreHalted = errors.New("restore halted")

	// errNotABackup is a restore's error for a backup it cannot read as a
	// store's files, a self-contained backup or a bbolt file.
	errNotABackup = errors.New("not a store backup, self-contained backup or bbolt file")

	// errNotStoreOrFile is the error of a dbFile that is neither a directory
	// nor a regular file, or that is a directory holding files no store
	// writes and none of a store's (see storeDirContentOf).
	errNotStoreOrFile = errors.New("the db file cannot be opened as a store")

	// errNotSelfContainedBackup is the error of a self-contained backup that
	// is not a tar of regular files named without a directory.
	errNotSelfContainedBackup = errors.New("not a self-contained backup")

	// errDamagedStoreHoldsForeign is the error of a damaged store directory
	// at dbFile that a backup could replace, but that holds a file no store
	// writes, which a restore would delete with it (see
	// refuseRestoringOverForeign).
	errDamagedStoreHoldsForeign = errors.New("the damaged store holds a file no store writes, so it was not " +
		"restored from backup")

	// errStoreDirHoldsLostFound is the error of a damaged store directory at
	// dbFile that holds a lost+found, which a restore would move and remove
	// with it, so it is not replaced (see refuseReplacingLostFound).
	errStoreDirHoldsLostFound = errors.New("it holds " + lostFoundName + ", as a mount point does, which wr " +
		"never moves or removes")

	// errStoreNameTaken is the error of a store directory holding, under the
	// name of a file a store writes (see isStoreWritten), something that is
	// not a regular file, such as a directory or a symbolic link, which no
	// store writes: so nothing is read through, written through, removed or
	// created over it, and it is left (see refuseStoreNamesTaken).
	errStoreNameTaken = errors.New("the store directory holds entries other than regular files under names " +
		"a store writes, which have been left untouched")

	// errStoreForeignFile is the error of a store directory holding, under the
	// name of a file a store writes, a regular file whose content no store
	// writes, such as an IDENTITY holding no store's identity: another
	// program's, which the open neither overwrites nor deletes, so it is left
	// (see storeIdentity).
	errStoreForeignFile = errors.New("the store directory holds a file no store writes under a name a store " +
		"needs, which has been left untouched")

	// errCorruptBesideDBFile is the error of a dbFile that is not a store
	// directory, or is a symbolic link, with a dbFile + ".corrupt" beside it,
	// which only something other than a restore can leave, so either may be
	// the only copy of the data.
	errCorruptBesideDBFile = errors.New("a db file that is not a store directory, or is a symbolic link, " +
		"has a set-aside .corrupt beside it")

	// errLeftoverNotWrs is the error of something at a dbFile + ".converting",
	// ".restoring" or ".corrupt" that no conversion or restore leaves there,
	// such as a named pipe, so a start does not remove, rename or read it
	// (see refuseLeftoversNotWrs).
	errLeftoverNotWrs = errors.New("a name wr leaves beside the db file holds something wr never leaves there")

	// errDBFileChanged is the error of an empty file at dbFile that changed
	// between the open finding it empty and removing it, or renaming the
	// ".sync" beside it over it, which only something that does not take the
	// store lock can do (see recheckEmptyDBFile).
	errDBFileChanged = errors.New("the db file changed while it was being opened")
)

// freshReplacedByBackup and freshReplacedBySynced say what replaces a
// directory at dbFile holding no store, in removeFreshStoreDir's errors.
const (
	freshReplacedByBackup = "a store restored from backup"
	freshReplacedBySynced = "the .sync file beside it"
)

// dbFileForm is what is at dbFile once any conversion is done.
type dbFileForm uint8

const (
	dbFileAbsent        dbFileForm = iota
	dbFileStore                    // a directory
	dbFileSelfContained            // a regular file that is a tar
	dbFileEmpty                    // a regular file of 0 bytes
	dbFileUnrecognised             // any other regular file
)

// dbFileFormOf says what is at dbFile, following a symlink, naming it as name,
// dbFile as configured, in its errors. Something that is neither a directory
// nor a regular file is an error, not unrecognised, so that restore never
// replaces it.
func dbFileFormOf(dbFile, name string) (dbFileForm, error) {
	info, err := os.Stat(dbFile)

	switch {
	case errors.Is(err, fs.ErrNotExist):
		return dbFileAbsent, nil
	case err != nil:
		return dbFileAbsent, unreadableOr(err, name)
	case info.IsDir():
		return dbFileStore, nil
	case !info.Mode().IsRegular():
		return dbFileAbsent, fmt.Errorf("%w: %s is neither a directory nor a regular file; it has been left "+
			"untouched", errNotStoreOrFile, name)
	}

	return regularDBFileForm(dbFile, name, info.Size())
}

// regularDBFileForm is dbFileFormOf for the regular file of size bytes at
// dbFile. An empty one holds no data: it is what a manager killed in its first
// start leaves, between bbolt creating the file and writing its meta pages, so
// it is opened as no dbFile is (see openEmptyLogStore).
func regularDBFileForm(dbFile, name string, size int64) (dbFileForm, error) {
	if size == 0 {
		return dbFileEmpty, nil
	}

	isTar, err := hasTarMagic(dbFile, name)
	if err != nil || isTar {
		return dbFileSelfContained, err
	}

	return dbFileUnrecognised, nil
}

// openDBFileForm is openLogStoreAt once any conversion is done, whether one
// was, converted.
func openDBFileForm(ctx context.Context, cfg storeConfig, converted bool) (*logStore, string, error) {
	form, err := dbFileFormOf(cfg.dbFile, cfg.configuredDBFile)
	if err != nil {
		return nil, "", err
	}

	if form != dbFileStore {
		return openNotStoreDBFile(ctx, cfg, form)
	}

	fresh, err := isFreshStoreDir(cfg.dbFile, cfg.configuredDBFile)
	if err != nil {
		return nil, "", unreadableOr(err, cfg.configuredDBFile)
	}

	if fresh {
		return openFreshStoreDir(ctx, cfg)
	}

	s, err := openLogStoreFor(ctx, cfg)
	if errors.Is(err, errStoreCorrupt) {
		return restoreCorruptLogStore(ctx, cfg, err)
	}

	if err != nil {
		return nil, "", unreadableOr(err, cfg.configuredDBFile)
	}

	s.upgraded = converted

	return s, "", nil
}

// isFreshStoreDir reports whether the store directory dir, named as name,
// holds no store: no VERSION, and nothing else but files a store was writing
// and what counts for nothing (see storeDirContentAt), as an operator's mkdir,
// a mount point holding only lost+found, or a store made new and cut short
// leaves it. A VERSION that cannot be looked up is not known to be
// absent, so dir is not fresh, and the store's open reports what it cannot
// read, as it did before this check. A dir with no VERSION that holds
// anything other than a regular file under a name a store writes is refused
// (see refuseStoreNamesTaken). The error of reading dir is returned, as what
// it holds is not known.
func isFreshStoreDir(dir, name string) (bool, error) {
	_, err := os.Lstat(filepath.Join(dir, storeVersionFile))
	if !errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}

	if err = refuseStoreNamesTaken(dir, name); err != nil {
		return false, err
	}

	content, _, err := storeDirContentAt(dir)

	return content == storeDirFresh, err
}

// openFreshStoreDir opens the log store at cfg.dbFile, a directory holding no
// store (see isFreshStoreDir), as openMissingLogStore does at an absent one:
// with no backup, a new empty store is made in the directory, which is kept,
// so it may be a mount point; else the directory is removed (see
// removeFreshStoreDir) and the backup restored in its place.
func openFreshStoreDir(ctx context.Context, cfg storeConfig) (*logStore, string, error) {
	backup, err := backupToRestore(cfg)
	if err != nil {
		return nil, "", err
	}

	if backup == nil {
		return openNewLogStore(ctx, cfg)
	}

	if err = removeFreshStoreDir(cfg.dbFile, cfg.configuredDBFile, freshReplacedByBackup); err != nil {
		return nil, "", err
	}

	return restoreMissingLogStore(ctx, cfg, backup)
}

// openNewLogStore opens the log store at cfg.dbFile, absent or a directory
// holding no store (see isFreshStoreDir), as a new empty one, saying so.
func openNewLogStore(ctx context.Context, cfg storeConfig) (*logStore, string, error) {
	s, err := openLogStoreFor(ctx, cfg)

	return s, "created new empty db file " + cfg.configuredDBFile, err
}

// removeFreshStoreDir removes the directory dir, which holds no store (see
// isFreshStoreDir), durably, so that replacement, a store restored from
// backup or the .sync file beside it, can take its place: it calls
// logRestoreHook at restoreAtEmptyDBFile, removes what dir holds that a store
// was writing, and its backup stage (see isBackupStage), then dir itself,
// which fails if it holds anything else, as one written to since would, and
// fsyncs dir's parent. One written to is errDBFileChanged, leaving what was
// written; a dir that cannot be removed for another reason, such as a mount
// point, fails saying wr was replacing it with replacement (see
// removeFreshDir), leaving it. Its errors name dir as name, as does every path
// in dir that they give, so dbFile as configured when dir is the target of a
// link at it (see namedUnder).
func removeFreshStoreDir(dir, name, replacement string) error {
	if err := callRestoreHook(restoreAtEmptyDBFile); err != nil {
		return err
	}

	if err := removeFreshEntries(dir, name, replacement); err != nil {
		return err
	}

	if err := removeFreshDir(dir, name, replacement); err != nil {
		return err
	}

	if err := syncDir(filepath.Dir(dir)); err != nil {
		return notDurableError(err, name, "it was a directory holding no store, and has been removed")
	}

	return nil
}

// removeFreshEntries removes what the directory dir, holding no store, holds
// that a store was writing, and its backup stage (see removeFreshEntry), to
// replace dir with replacement. A failure to list dir, before anything is
// removed, is returned as unreadableOr words it; a failure to remove an entry,
// after others may have been, is ErrDBUnreadable saying that only files wr
// writes may have been removed, never that dir was left untouched (see
// dbUnreadableError). Its errors name dir, and the paths in it, as name.
func removeFreshEntries(dir, name, replacement string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return unreadableOr(namedUnder(err, dir, name), name)
	}

	for _, entry := range entries {
		if err = removeFreshEntry(dir, entry); err != nil {
			return &dbUnreadableError{name: name, err: namedUnder(err, dir, name), done: "it holds no store, " +
				"and wr was replacing it with " + replacement + ", but could not remove all wr had left in it; " +
				"only files wr writes may have been removed from it"}
		}
	}

	return nil
}

// removeFreshEntry removes entry, of the directory dir holding no store, if
// it is a file a store was writing or the backup stage, with all in it.
// Anything else is left, for removeFreshStoreDir's removal of dir to refuse.
func removeFreshEntry(dir string, entry fs.DirEntry) error {
	path := filepath.Join(dir, entry.Name())

	switch {
	case isBackupStage(entry):
		return os.RemoveAll(path)
	case entry.Type().IsRegular() && isStoreTmpName(entry.Name()):
		return os.Remove(path)
	default:
		return nil
	}
}

// removeFreshDir removes the directory dir, which removeFreshEntries has
// emptied of what a store was writing, to replace it with replacement: one
// still holding anything but a lost+found, which wr leaves (see isLostFound),
// was written to since, by something that does not take the store lock, which
// is errDBFileChanged, and it is left. Any other failure, such as EACCES, a
// mount point's EBUSY, or a lost+found that keeps dir from being removed, is
// ErrDBUnreadable wrapping it, saying wr was replacing dir with replacement
// but could not remove it (see dbUnreadableError). Both name dir, and the
// paths in it, as name.
func removeFreshDir(dir, name, replacement string) error {
	err := os.Remove(dir)

	switch {
	case err == nil:
		return nil
	case (errors.Is(err, syscall.ENOTEMPTY) || errors.Is(err, fs.ErrExist)) && !holdsOnlyLostFound(dir):
		return fmt.Errorf("%w: %s was a directory holding no store, but was written to by something other "+
			"than wr before wr replaced it with %s; what it holds has been left", errDBFileChanged, name,
			replacement)
	default:
		return &dbUnreadableError{name: name, err: namedUnder(err, dir, name), done: "it holds no store, and wr " +
			"was replacing it with " + replacement + ", but could not remove it"}
	}
}

// holdsOnlyLostFound reports whether the directory dir can be read and holds
// nothing but a lost+found (see isLostFound).
func holdsOnlyLostFound(dir string) bool {
	entries, err := os.ReadDir(dir)

	return err == nil && len(entries) == 1 && isLostFound(entries[0])
}

// restoreMissingLogStore restores the log store at the absent cfg.dbFile from
// backup and opens it, saying so.
func restoreMissingLogStore(ctx context.Context, cfg storeConfig, backup backupTarget) (*logStore, string,
	error) {
	msg := "recreated missing db file " + cfg.configuredDBFile + " from " + backup.describe()

	if err := restoreLogStore(ctx, cfg, backup); err != nil {
		return nil, msg, err
	}

	s, err := openLogStoreFor(ctx, cfg)

	return s, msg, err
}

// openNotStoreDBFile opens the log store at cfg.dbFile, where form, which is
// not dbFileStore, says what is.
func openNotStoreDBFile(ctx context.Context, cfg storeConfig, form dbFileForm) (*logStore, string, error) {
	switch form {
	case dbFileAbsent:
		return openMissingLogStore(ctx, cfg)
	case dbFileEmpty:
		return openEmptyLogStore(ctx, cfg)
	case dbFileSelfContained:
		return openSelfContainedLogStore(ctx, cfg)
	default:
		return restoreCorruptLogStore(ctx, cfg, fmt.Errorf("%w: %s is not a store directory, bbolt file or "+
			"self-contained backup", errStoreCorrupt, cfg.configuredDBFile))
	}
}

// openMissingLogStore opens the log store at an absent dbFile: restored from
// cfg's backup if it has one, else a new empty one.
func openMissingLogStore(ctx context.Context, cfg storeConfig) (*logStore, string, error) {
	backup, err := backupToRestore(cfg)
	if err != nil {
		return nil, "", err
	}

	if backup == nil {
		return openNewLogStore(ctx, cfg)
	}

	return restoreMissingLogStore(ctx, cfg, backup)
}

// openLogStoreFor opens the log store at cfg.dbFile with the incremental
// backups cfg asks for (see newIncBackup).
func openLogStoreFor(ctx context.Context, cfg storeConfig) (*logStore, error) {
	inc, err := newIncBackup(cfg)
	if err != nil {
		return nil, err
	}

	return openBackedLogStore(ctx, cfg.dbFile, cfg.configuredDBFile, inc)
}

// unreadableError returns err, which says nothing about what dbFile holds, as
// ErrDBUnreadable naming dbFile, as openErrorThatIsNotCorruption words the
// errors it claims (see dbUnreadableError).
func unreadableError(err error, dbFile string) error {
	return &dbUnreadableError{name: dbFile, err: err}
}

// openEmptyLogStore opens the log store at cfg.dbFile, an empty regular file,
// as openMissingLogStore does at an absent one, once replaceEmptyDBFile has
// removed the file.
func openEmptyLogStore(ctx context.Context, cfg storeConfig) (*logStore, string, error) {
	if err := replaceEmptyDBFile(cfg.dbFile, cfg.configuredDBFile); err != nil {
		return nil, "", err
	}

	return openMissingLogStore(ctx, cfg)
}

// replaceEmptyDBFile removes the empty regular file at dbFile, durably, so that
// a store can be made or restored in its place, once recheckEmptyDBFile finds
// it still is one. Its errors name dbFile as name.
func replaceEmptyDBFile(dbFile, name string) error {
	if err := recheckEmptyDBFile(dbFile, name, "a store"); err != nil {
		return err
	}

	if err := os.Remove(dbFile); err != nil {
		return unreadableOr(err, name)
	}

	if err := syncDir(filepath.Dir(dbFile)); err != nil {
		return notDurableError(err, name, "it was an empty file, so held no store, and has been removed")
	}

	return nil
}

// recheckEmptyDBFile calls logRestoreHook at restoreAtEmptyDBFile, then checks
// again that dbFile, which was found to be an empty regular file, still is
// one, before it is replaced with replacement, so that one written to or
// replaced since, by something that does not take the store lock, is left as
// it is, failing with errDBFileChanged. Its errors name dbFile as name.
func recheckEmptyDBFile(dbFile, name, replacement string) error {
	if err := callRestoreHook(restoreAtEmptyDBFile); err != nil {
		return err
	}

	info, err := os.Lstat(dbFile)
	if err != nil {
		return unreadableOr(err, name)
	}

	if !info.Mode().IsRegular() || info.Size() != 0 {
		return fmt.Errorf("%w: %s was an empty file, so held no store, but was changed by something other "+
			"than wr before wr replaced it with %s; it has been left untouched", errDBFileChanged, name,
			replacement)
	}

	return nil
}

// notDurableError is ErrDBUnreadable for err, the error of the directory fsync
// that makes durable what done says was done to dbFile, named as name, so that
// it says that, never that dbFile was left untouched.
func notDurableError(err error, name, done string) error {
	return &dbUnreadableError{name: name, err: err, done: done + ", but that could not be made durable"}
}

// dbUnreadableError is ErrDBUnreadable for err, which says nothing about what
// the file name holds. It says the file has been left untouched, or else what
// done says was done to it (see notDurableError), but gives no advice to start
// wr again, which a manager start adds (see adviseStart), as a compaction, an
// export, a read and a backup tick start no manager.
type dbUnreadableError struct {
	name string
	err  error
	done string
}

// Error names the file, says what went wrong and what was done to the file.
func (e *dbUnreadableError) Error() string {
	done := e.done
	if done == "" {
		done = "it has been left untouched"
	}

	return fmt.Sprintf("%s %s (%s); %s", ErrDBUnreadable, e.name, e.err, done)
}

// Unwrap returns ErrDBUnreadable and the error it was made from.
func (e *dbUnreadableError) Unwrap() []error {
	return []error{ErrDBUnreadable, e.err}
}

// hasTarMagic reports whether the regular file at path holds a tar header's
// magic. A read error that openErrorThatIsNotCorruption claims is returned as
// it words it, naming path as name; a file too short to hold the magic is not
// a tar.
func hasTarMagic(path, name string) (bool, error) {
	magic, err := readFileAt(path, name, storeTarMagicOffset, len(storeTarMagic))
	if err != nil || magic == nil {
		return false, err
	}

	return string(magic) == storeTarMagic, nil
}

// readFileAt returns n bytes of the file at path from offset off, or nil if
// it ends before them. Any other error is returned as
// openErrorThatIsNotCorruption words it, if it claims it, naming path as name:
// dbFile as configured when path is the target of a link at it.
func readFileAt(path, name string, off int64, n int) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, unreadableOr(err, name)
	}

	buf := make([]byte, n)
	_, err = f.ReadAt(buf, off)

	if errc := f.Close(); err == nil {
		err = errc
	}

	switch {
	case errors.Is(err, io.EOF):
		return nil, nil
	case err != nil:
		return nil, unreadableOr(err, name)
	}

	return buf, nil
}

// openErrorThatIsNotCorruption returns the error an open should fail with when
// an attempt to open an existing database failed for a reason that says
// nothing about what it contains, or nil when it really might be
// damaged and the restore-from-backup path should run.
//
// That path builds a store from an older backup in dbFile + ".restoring",
// sets the database aside as dbFile + ".corrupt", renames the restored store
// to dbFile, then removes ".corrupt" (see restoreLogStore), losing every job
// recorded since that backup, so it must only ever see an error that is
// evidence of damage. A lock timeout is not: another wr manager is running and
// still writing to the database, and it would keep writing to removed files
// and lose everything at exit, while this manager came up on a stale backup
// (spec E7). Nor are the rest:
// they all mean the file could not be reached at all - most often because
// somebody made the database read-only, or mounted its filesystem read-only,
// before copying or inspecting it, which is the ordinary careful thing to do.
//
// The guidance in the returned error points at the errno it wraps rather than
// at the file, because for several of these the file is blameless: the process
// or the machine is out of descriptors, or there is too little memory to map
// the database.
//
// Everything else stays "corrupt (?)" and still restores from backup, since
// that is what the restore path exists for: bbolt's ErrInvalid reading a file
// being converted once openBoltSource has made again without error the reads
// whose errors bbolt drops for it and opened it a second time with the same
// result (a failed re-read is claimed whatever its errno, by
// boltOpenErrorThatIsNotCorruption and for a restore by fillRestoring),
// ErrVersionMismatch and ErrChecksum, a file too short to hold two meta
// pages, and any error not named below. (A bbolt lock timeout is claimed by
// boltOpenErrorThatIsNotCorruption.) A new case that is not evidence of
// damage belongs in this switch.
func openErrorThatIsNotCorruption(err error, dbFile string) error {
	switch {
	case errors.Is(err, fs.ErrPermission), // includes EACCES and EPERM
		errors.Is(err, syscall.EROFS),   // read-only filesystem
		errors.Is(err, syscall.EISDIR),  // a directory where the database should be
		errors.Is(err, syscall.EIO),     // the device could not be read
		errors.Is(err, syscall.EMFILE),  // this process is out of file descriptors
		errors.Is(err, syscall.ENFILE),  // the machine is out of file descriptors
		errors.Is(err, syscall.ENOMEM),  // too little memory to map the database
		errors.Is(err, syscall.ESTALE),  // a stale handle on a network filesystem
		errors.Is(err, syscall.ELOOP),   // symlinks the path could not be resolved through
		errors.Is(err, syscall.ENOTDIR): // a regular file where the path needs a directory
		return unreadableError(err, dbFile)
	}

	return nil
}

// storeLock is a held flock on dbFile + storeLockSuffix.
type storeLock struct {
	f *os.File
}

// lockStore takes the exclusive lock on dbFile's store, which openStore does
// before anything else, so a manager that cannot take it has changed nothing,
// as do `wr manager compact` (see CompactDBFileStats), an export and a read
// (see openStoppedStore). A lock another holds is tried again until
// managerDBOpenTimeout, then ErrDBLocked. Another error is returned as
// unreadableOr words it. The lock is beside dbFile as given, not resolved,
// unless its last element is "." or "..", when it is beside the directory the
// kernel reaches by it (see internal.SidecarBase), not in it or in the
// directory before it.
//
// The lock is flock(2), as the bbolt store's was: Linux NFS clients carry it
// to the server as a whole-file POSIX lock, so it excludes managers on other
// hosts.
func lockStore(ctx context.Context, dbFile string) (*storeLock, error) {
	lock, err := takeStoreLock(ctx, dbFile)
	if err != nil && !errors.Is(err, ErrDBLocked) {
		return nil, unreadableOr(err, dbFile)
	}

	return lock, err
}

// takeStoreLock is lockStore with an error other than ErrDBLocked as the lock
// file's open or flock gave it.
func takeStoreLock(ctx context.Context, dbFile string) (*storeLock, error) {
	path := internal.SidecarBase(dbFile) + storeLockSuffix

	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, dbFilePermission)
	if err != nil {
		return nil, err
	}

	if err = flockWithin(ctx, f, managerDBOpenTimeout); err != nil {
		return nil, errors.Join(lockFailure(err, path, dbFile), f.Close())
	}

	return &storeLock{f: f}, nil
}

// release unlocks and closes the lock file, leaving it in place. A nil lock
// releases nothing.
func (l *storeLock) release() error {
	if l == nil {
		return nil
	}

	return l.f.Close()
}

// unreadableOr returns err as openErrorThatIsNotCorruption words it, if it is
// one of its errors and not already ErrDBUnreadable, else err unchanged.
func unreadableOr(err error, dbFile string) error {
	if errors.Is(err, ErrDBUnreadable) {
		return err
	}

	if unreadable := openErrorThatIsNotCorruption(err, dbFile); unreadable != nil {
		return unreadable
	}

	return err
}

// openLogStoreInOrder opens the log store at cfg.dbFile in spec E2's order,
// after openStoreUnwrapped has taken lock and made any development wipe: it
// puts back or removes what an interrupted restore left beside dbFile (see
// undoRestoreLeftovers), unless a development wipe was made (see
// openLogStoreAt), resumes or makes a conversion of a bbolt file there (E1),
// then opens what dbFile is: nothing (see openMissingLogStore), a
// self-contained backup (see openSelfContainedLogStore) or a store. A corrupt
// store, a corrupt bbolt file, or anything else at dbFile is restored from
// backup (see restoreCorruptLogStore). The store holds lock until it closes; if
// it cannot be opened, lock is released, and the error names dbFile and every
// path in it as configured (see namedUnder), however deep its cause.
func openLogStoreInOrder(ctx context.Context, cfg storeConfig, lock *storeLock) (*logStore, string, error) {
	s, msg, err := openLogStoreAt(ctx, cfg)
	if err != nil {
		return nil, msg, errors.Join(namedUnder(err, cfg.dbFile, cfg.configuredDBFile), lock.release())
	}

	s.lock = lock

	return s, msg, nil
}

// openLogStoreAt is openLogStoreInOrder without the lock. After a
// development wipe it puts back and removes nothing beside dbFile: the wipe
// removed every leftover a restore or teardown leaves there, keeping only a
// directory at ".sync", which no teardown leaves (see wipedLeftovers), and
// which must neither be put back nor fail the start of a manager that starts
// from an empty DB.
func openLogStoreAt(ctx context.Context, cfg storeConfig) (*logStore, string, error) {
	if !wipesDevStore(cfg) {
		if err := undoRestoreLeftovers(ctx, cfg.dbFile, cfg.configuredDBFile, true); err != nil {
			return nil, "", unreadableOr(err, cfg.configuredDBFile)
		}
	}

	converted, err := convertOnOpen(ctx, cfg)
	if errors.Is(err, errStoreCorrupt) {
		return restoreCorruptLogStore(ctx, cfg, err)
	}

	if err != nil {
		return nil, "", err
	}

	return openDBFileForm(ctx, cfg, converted)
}

// flockWithin takes an exclusive flock on f, trying again every
// storeLockRetry while another holds it, until timeout has passed or ctx is
// done.
func flockWithin(ctx context.Context, f *os.File, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)

	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil || !errors.Is(err, syscall.EWOULDBLOCK) || !time.Now().Before(deadline) {
			return err
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(storeLockRetry):
		}
	}
}

// lockFailure is takeStoreLock's error for a flock that failed with err.
func lockFailure(err error, path, dbFile string) error {
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return fmt.Errorf("%w: %s", ErrDBLocked, dbFile)
	}

	return fmt.Errorf("lock %s: %w", path, err)
}

// prepareStoreDir makes sure dir is a store this wr can read before anything
// in it is read or changed: it holds nothing but regular files under the names
// a store writes (see refuseStoreNamesTaken), and its VERSION is checked, or,
// for an absent or empty dir, written, making a new store. It returns the
// store's identity (see storeIdentity). Its errors name dir as name: dbFile as
// configured when dir is the target of a link at it.
func prepareStoreDir(dir, name string) (string, error) {
	if err := refuseStoreNamesTaken(dir, name); err != nil {
		return "", err
	}

	version, err := readFileStart(filepath.Join(dir, storeVersionFile), storeVersionQuoted)

	switch {
	case err == nil:
		err = checkStoreVersion(name, version)
		if errors.Is(err, errStoreCorrupt) {
			err = notStoreDirOr(dir, name, err)
		}

		if !errors.Is(err, errNotStoreOrFile) {
			err = historyBoltOr(dir, name, err)
		}
	case errors.Is(err, fs.ErrNotExist):
		err = createStoreDir(dir, name)
	}

	if err != nil {
		return "", err
	}

	return storeIdentity(dir, name)
}

// refuseStoreNamesTaken returns errStoreNameTaken, naming each, if the store
// directory dir holds anything that is not a regular file, such as a directory
// or a symbolic link, under the name of a file a store writes (see
// isStoreNameTaken): no store writes that, so the store is not opened, and
// nothing in dir is read or changed, rather than reading or writing through
// it, or removing or replacing it. Every open, compaction, export and read of
// a store checks this first (see recoverLogStore), so what they do after may
// take each such name for a regular file. An absent dir holds nothing. Each
// entry is named under name, dir as configured (see prepareStoreDir). The
// error gives no advice to start wr again, which a manager start adds (see
// adviseStart).
func refuseStoreNamesTaken(dir, name string) error {
	entries, err := os.ReadDir(dir)

	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return err
	}

	var taken []string

	for _, entry := range entries {
		if isStoreNameTaken(entry) {
			taken = append(taken, pathUnder(name, entry.Name()))
		}
	}

	if len(taken) == 0 {
		return nil
	}

	return fmt.Errorf("%w: %s; move them aside", errStoreNameTaken, strings.Join(taken, ", "))
}

// isStoreNameTaken reports whether entry, of a store directory or a directory
// backup, is not a regular file but is named as a file a store, or its
// backup, writes (see isStoreWritten). The backup stage directory,
// backupStageName, is not such a name, so it is never refused. A directory
// backup also takes its mark's names (see isBackupNameTaken).
func isStoreNameTaken(entry fs.DirEntry) bool {
	return isStoreWritten(entry.Name()) && !entry.Type().IsRegular()
}

// checkStoreVersion returns errStoreVersionTooNew for a VERSION naming a
// format after storeVersion, and errStoreCorrupt for one that names none,
// naming the store directory as name.
func checkStoreVersion(name string, version []byte) error {
	line, ok := bytes.CutSuffix(version, []byte("\n"))
	number, hasPrefix := strings.CutPrefix(string(line), storeVersionPrefix)

	v, err := strconv.ParseUint(number, 10, 32)

	switch {
	case !ok || !hasPrefix || err != nil || v == 0:
		return fmt.Errorf("%w: %s starts %q, not a store version", errStoreCorrupt,
			pathUnder(name, storeVersionFile), version[:min(len(version), storeVersionQuoted)])
	case v > storeVersion:
		return fmt.Errorf("store %s is format %d, but this wr reads up to %d: %w", name, v,
			storeVersion, errStoreVersionTooNew)
	}

	return nil
}

// historyBoltOr returns refuseHistoryBolt's error for the store directory dir,
// named as name, in place of err, the error of checking dir's VERSION, if
// there is one: a store holding history.bolt is refused even if its VERSION
// is damaged or missing, never restored over as errStoreCorrupt, which would
// delete history.bolt. Else it returns err.
func historyBoltOr(dir, name string, err error) error {
	if refusal := refuseHistoryBolt(dir, name); refusal != nil {
		return refusal
	}

	return err
}

// refuseHistoryBolt returns errStoreHistoryBolt, naming dir as name and the
// bbolt file kept beside dir, if the store directory dir holds history.bolt,
// which only a wr built from this branch before 2026-11-29 wrote: this wr
// reads history from segments alone, so opening the store would lose the
// history history.bolt holds.
func refuseHistoryBolt(dir, name string) error {
	_, err := os.Lstat(filepath.Join(dir, historyBoltFile))

	switch {
	case err == nil:
		return fmt.Errorf("%w: %s holds %s; convert the bbolt file kept beside %s (%s%s*) again, after "+
			"moving the store aside", errStoreHistoryBolt, name, historyBoltFile, besideWhat(dir, name),
			filepath.Base(dir), storeBoltPreInfix)
	case errors.Is(err, fs.ErrNotExist):
		return nil
	}

	return err
}

// besideWhat is how a message that has named the store directory dir as name
// refers to dir: "it" when name is dir, else dir itself, the target of a link
// at name.
func besideWhat(dir, name string) string {
	if dir == name {
		return "it"
	}

	return dir
}

// createStoreDir makes dir, creating it if it is absent, a new store by
// durably writing its VERSION and dir's entry in its parent, if it holds
// nothing but files a store was writing. A dir holding a store's files has
// lost its VERSION, which is errStoreCorrupt, or, if it holds history.bolt,
// historyBoltOr's refusal; one holding only files no store writes, besides
// any a store was writing, is not a store, which is errNotStoreOrFile, and it
// is left untouched (see storeDirContentOf). Its errors name dir as name.
// Only dir itself is created: a dir whose parent does not exist, as a typo in
// a symbolic link's target leaves it, fails with ENOENT, as bbolt's open of a
// db file there did, creating nothing.
func createStoreDir(dir, name string) error {
	if err := os.Mkdir(dir, logStoreDirPerm); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}

	content, foreign, err := storeDirContentAt(dir)

	switch {
	case err != nil:
		return err
	case content == storeDirStore:
		return historyBoltOr(dir, name, fmt.Errorf("%w: %s has no %s", errStoreCorrupt, name, storeVersionFile))
	case content == storeDirForeign:
		return notStoreDirError(name, foreign)
	}

	if err = writeStoreVersion(dir); err != nil {
		return err
	}

	return syncDir(filepath.Dir(dir))
}

// writeStoreVersion durably writes dir's VERSION.
func writeStoreVersion(dir string) error {
	return writeFileDurably(filepath.Join(dir, storeVersionFile), fmt.Appendf(nil, "%s%d\n", storeVersionPrefix,
		storeVersion))
}

// storeIdentity returns the identity of the store in dir, from its
// storeIdentityFile, first writing a new random one there, durably, if the
// file is absent, as it is from a new store, a converted one, one restored
// from a self-contained backup or a bbolt file, and one made before stores had
// identities. wr writes the file only whole, renaming it into place (see
// writeFileDurably), so one holding anything but an identity, even nothing, is
// another program's: it is errStoreForeignFile, naming it under name, dir as
// configured, and is neither overwritten nor deleted. No more of it is read
// than storeVersionQuoted+1 bytes, as no store's is longer.
func storeIdentity(dir, name string) (string, error) {
	path := filepath.Join(dir, storeIdentityFile)

	data, err := readFileStart(path, storeVersionQuoted)

	switch {
	case errors.Is(err, fs.ErrNotExist):
		raw := make([]byte, storeIdentityBytes)
		_, _ = rand.Read(raw) // crypto/rand.Read never returns an error
		id := hex.EncodeToString(raw)

		return id, writeFileDurably(path, []byte(id+"\n"))
	case err != nil:
		return "", err
	}

	id, ok := parseStoreIdentity(data)
	if !ok {
		return "", fmt.Errorf("%w: %s; move it aside", errStoreForeignFile, pathUnder(name, storeIdentityFile))
	}

	return id, nil
}

// parseStoreIdentity returns the identity data, a storeIdentityFile's content,
// holds, and whether it holds one.
func parseStoreIdentity(data []byte) (string, bool) {
	id, ok := bytes.CutSuffix(data, []byte("\n"))
	if !ok || len(id) != hex.EncodedLen(storeIdentityBytes) {
		return "", false
	}

	if _, err := hex.DecodeString(string(id)); err != nil {
		return "", false
	}

	return string(id), true
}
