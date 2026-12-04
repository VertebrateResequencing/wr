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
// incremental backup from another store's (E4), the development wipe (E3),
// and the open order and restore from backup (E2).

import (
	"archive/tar"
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
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/VertebrateResequencing/wr/clog"
	"github.com/VertebrateResequencing/wr/internal"
	"github.com/VertebrateResequencing/wr/jobqueue/wal"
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
	// which it leaves (see removeTmpFiles).
	storeForeignTmpKeptLogMsg = "recovery left .tmp files no store writes in the store directory"

	// restoreForeignSkippedLogMsg is logged at warn, with the names, by a
	// restore from a store backup holding files no store writes, which it
	// does not copy into the store (see copyStoreBackup).
	restoreForeignSkippedLogMsg = "restore left out files no store writes in the backup"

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

// storeMaxLinks is how many symbolic links resolveDBFile follows before it
// gives up, as Linux's path lookup does.
const storeMaxLinks = 40

// restorePoint is a point in a restore (spec E2) that logRestoreHook is
// called at.
type restorePoint uint8

const (
	restoreAtCopied    restorePoint = iota // in step 1, after each file is copied
	restoreAtRecovered                     // after step 2
	restoreAtSetAside                      // in step 3, after dbFile is renamed to ".corrupt"
	restoreAtReplaced                      // in step 3, after ".restoring" is renamed to dbFile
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
	errNotStoreOrFile = errors.New("the db file is neither a store directory nor a regular file")

	// errNotSelfContainedBackup is the error of a self-contained backup that
	// is not a tar of regular files named without a directory.
	errNotSelfContainedBackup = errors.New("not a self-contained backup")

	// errDamagedStoreHoldsForeign is the error of a damaged store directory
	// at dbFile that a backup could replace, but that holds a file no store
	// writes, which a restore would delete with it (see
	// refuseRestoringOverForeign).
	errDamagedStoreHoldsForeign = errors.New("the damaged store holds a file no store writes, so it was not " +
		"restored from backup")

	// errCorruptBesideDBFile is the error of a dbFile that is not a store
	// directory with a dbFile + ".corrupt" beside it, which only something
	// other than a restore can leave, so either may be the only copy of the
	// data.
	errCorruptBesideDBFile = errors.New("a db file that is not a store directory has a set-aside .corrupt beside it")
)

// dbFileForm is what is at dbFile once any conversion is done.
type dbFileForm uint8

const (
	dbFileAbsent        dbFileForm = iota
	dbFileStore                    // a directory
	dbFileSelfContained            // a regular file that is a tar
	dbFileUnrecognised             // any other regular file
)

// storeDirContent is what a directory holds, as the names of its files tell
// (see storeDirContentOf).
type storeDirContent uint8

const (
	storeDirFresh   storeDirContent = iota // nothing, or only files a store was writing
	storeDirStore                          // a store's files
	storeDirForeign                        // files no store writes, and none of a store's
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
		return dbFileAbsent, fmt.Errorf("%w: %s; it has been left untouched", errNotStoreOrFile, name)
	}

	isTar, err := hasTarMagic(dbFile)
	if err != nil || isTar {
		return dbFileSelfContained, err
	}

	return dbFileUnrecognised, nil
}

// openDBFileForm is openLogStoreAt once any conversion is done, whether one
// was, converted.
func openDBFileForm(ctx context.Context, cfg storeConfig, converted bool) (*logStore, string, error) {
	form, err := dbFileFormOf(cfg.dbFile, cfg.configuredDBFile)

	switch {
	case err != nil:
		return nil, "", err
	case form == dbFileAbsent:
		return openMissingLogStore(ctx, cfg)
	case form == dbFileSelfContained:
		return openSelfContainedLogStore(ctx, cfg)
	case form == dbFileUnrecognised:
		return restoreCorruptLogStore(ctx, cfg, fmt.Errorf("%w: %s is not a store directory, bbolt file or "+
			"self-contained backup", errStoreCorrupt, cfg.configuredDBFile))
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

// openMissingLogStore opens the log store at an absent dbFile: restored from
// cfg's backup if it has one, else a new empty one.
func openMissingLogStore(ctx context.Context, cfg storeConfig) (*logStore, string, error) {
	backup, err := backupToRestore(cfg)
	if err != nil {
		return nil, "", err
	}

	if backup == nil {
		s, erro := openLogStoreFor(ctx, cfg)

		return s, "created new empty db file " + cfg.configuredDBFile, erro
	}

	msg := "recreated missing db file " + cfg.configuredDBFile + " from " + backup.describe()

	if err = restoreLogStore(ctx, cfg, backup); err != nil {
		return nil, msg, err
	}

	s, err := openLogStoreFor(ctx, cfg)

	return s, msg, err
}

// backupToRestore returns the backup cfg names, or nil if there is none. An
// S3 backup is restored from only by a manager that makes backups there: one
// in production deployment, or with forceBackups; a local one by any.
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

// wipesDevStore reports whether a manager of cfg makes a development wipe.
func wipesDevStore(cfg storeConfig) bool {
	return cfg.wipeDevDB && cfg.deployment == internal.Development
}

// openLogStoreFor opens the log store at cfg.dbFile with the incremental
// backups cfg asks for (see newIncBackup).
func openLogStoreFor(ctx context.Context, cfg storeConfig) (*logStore, error) {
	inc, err := newIncBackup(cfg)
	if err != nil {
		return nil, err
	}

	return openBackedLogStore(ctx, cfg.dbFile, inc)
}

// restoreLogStore replaces cfg.dbFile, dbFile below, with a store restored
// from backup (spec E2), never touching dbFile until the restored store has recovered: it is
// built and recovered in dbFile + ".restoring", which on any error is
// removed, then dbFile, if there, is renamed to dbFile + ".corrupt", the
// restored store renamed to dbFile, and ".corrupt" removed. A crash at any
// point leaves dbFile as it was, set aside as ".corrupt" with no dbFile, which
// the next open renames back (see undoRestoreLeftovers), or the restored store;
// the next open removes the rest of what this one left, and restores again if
// it still needs to.
func restoreLogStore(ctx context.Context, cfg storeConfig, backup backupTarget) error {
	dbFile := cfg.dbFile
	restoring := dbFile + storeRestoringSuffix

	if err := prepareRestore(ctx, cfg, restoring, backup); err != nil {
		if !errors.Is(err, errRestoreHalted) {
			err = errors.Join(err, os.RemoveAll(restoring))
		}

		return err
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
// backup, read-only.
func fillRestoring(ctx context.Context, cfg storeConfig, restoring string, backup backupTarget) error {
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

	return errors.Join(fillFromFile(ctx, cfg, restoring, path), done())
}

// copyStoreBackup copies every file of the store backup into restoring, then
// rebuilds each wal file from the parts an incremental backup holds of it (see
// assembleWALParts). A backup holding a name that leads out of it, as an S3
// object's can, is errNotABackup, and nothing is copied. A .tmp file is not
// copied: it is what a put that a crash cut short staged, never part of the
// backup, and recovery would take a partial copy of a sealed segment,
// NNNNNNNN.hist.tmp, as the open segment, holding history past the backup's
// log. Nor is a file whose whole name no store writes (see isStoreWritten),
// which the backup's location held besides the backup: it is left out, and
// its name logged at warn, so the restored store holds only a store's files.
func copyStoreBackup(ctx context.Context, restoring string, backup backupTarget) error {
	entries, err := backup.list()
	if err != nil {
		return err
	}

	leadsOut := func(e backupEntry) bool { return !filepath.IsLocal(filepath.FromSlash(e.name)) }
	if i := slices.IndexFunc(entries, leadsOut); i >= 0 {
		return fmt.Errorf("%w: backup %s holds %q, a name leading out of it", errNotABackup, backup.location(),
			entries[i].name)
	}

	copied, skipped := partitionBackupFiles(entries)

	for _, entry := range copied {
		if err = backup.download(entry.name, filepath.Join(restoring, filepath.FromSlash(entry.name))); err != nil {
			return err
		}

		if err = callRestoreHook(restoreAtCopied); err != nil {
			return err
		}
	}

	if len(skipped) > 0 {
		clog.Warn(ctx, restoreForeignSkippedLogMsg, "backup", backup.describe(), "files", skipped)
	}

	return assembleWALParts(restoring)
}

// partitionBackupFiles returns the files of entries, a store backup's, that a
// restore copies: a store's (see isStoreFileName), but not those it was
// writing (see isStoreTmpName); and the names of the files no store writes,
// which it leaves out.
func partitionBackupFiles(entries []backupEntry) ([]backupEntry, []string) {
	var (
		copied  []backupEntry
		skipped []string
	)

	for _, entry := range entries {
		switch {
		case isStoreTmpName(entry.name):
		case isStoreFileName(entry.name):
			copied = append(copied, entry)
		default:
			skipped = append(skipped, entry.name)
		}
	}

	return copied, skipped
}

// isStoreTmpName reports whether name is that of a file a store, its backup or
// a restore was writing: a store file's name (see isStoreFileName) followed by
// ".tmp", or a name it stages a backup's file under.
func isStoreTmpName(name string) bool {
	base, ok := strings.CutSuffix(name, storeTmpExt)
	if !ok {
		return false
	}

	return isStoreFileName(base) || slices.Contains([]string{
		backupUploadName, backupPreDownloadName, backupDownloadName, backupIdentityDownloadName,
	}, name)
}

// isStoreFileName reports whether name is that of a file a store directory or
// a store backup keeps: VERSION, IDENTITY, a conversion's SOURCE,
// history.bolt, or one only a store writes (see isStoreOnlyName).
func isStoreFileName(name string) bool {
	switch name {
	case storeVersionFile, storeIdentityFile, storeConvertSourceFile, historyBoltFile:
		return true
	}

	return isStoreOnlyName(name)
}

// isStoreOnlyName reports whether name is that of a file only a store, or its
// backup, writes: backup-cuts, a wal file or a part of one, a checkpoint, or a
// sealed history segment. A file of any other name a store writes has a name
// other software may use too.
func isStoreOnlyName(name string) bool {
	if name == recoveryCutsFile {
		return true
	}

	_, _, isWAL := parseBackupPart(name)
	_, isCheckpoint := checkpointNumber(name)
	_, isSegment := histSegmentNumber(name)

	return isWAL || isCheckpoint || isSegment
}

// assembleWALParts rebuilds, in dir, each wal file whose parts an incremental
// backup holds (spec E4, "Location, lock, ..."): it concatenates them in
// offset order, from a whole wal file of that number if there is one, and
// stops at the first gap, leaving what follows to recovery as a torn tail;
// then it removes the parts.
func assembleWALParts(dir string) error {
	parts, err := walPartsIn(dir)
	if err != nil {
		return err
	}

	for n, ps := range parts {
		if err = assembleWALFile(dir, n, sortedParts(ps)); err != nil {
			return err
		}
	}

	return nil
}

// walPartsIn returns the wal parts and whole wal files in dir, by number.
func walPartsIn(dir string) (map[uint32][]backupPart, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}

	parts := make(map[uint32][]backupPart)

	for _, entry := range entries {
		n, off, ok := parseBackupPart(entry.Name())
		if !ok || !entry.Type().IsRegular() {
			continue
		}

		info, erri := entry.Info()
		if erri != nil {
			return nil, erri
		}

		parts[n] = append(parts[n], backupPart{name: entry.Name(), off: off, size: info.Size()})
	}

	return parts, nil
}

// assembleWALFile appends to wal file n in dir, created if need be, each of
// parts, sorted by offset, that starts where the file ends, until one does
// not, then removes every part but the whole file. Parts holding nothing from
// offset 0 make no file.
func assembleWALFile(dir string, n uint32, parts []backupPart) error {
	whole := filepath.Base(wal.SegmentPath(dir, n))

	var end int64

	if parts[0].name == whole {
		end = parts[0].size
		parts = parts[1:]
	}

	tiled := 0

	for _, p := range parts {
		if p.off != end {
			break
		}

		end += p.size
		tiled++
	}

	var err error
	if tiled > 0 {
		err = appendParts(dir, wal.SegmentPath(dir, n), parts[:tiled])
	}

	for _, p := range parts {
		err = errors.Join(err, os.Remove(filepath.Join(dir, p.name)))
	}

	return err
}

// appendParts appends the content of each of parts, files in dir, to the file
// at path, creating it if need be, and fsyncs it.
func appendParts(dir, path string, parts []backupPart) error {
	out, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, dbFilePermission)
	if err != nil {
		return err
	}

	for _, p := range parts {
		if err = appendFileTo(out, filepath.Join(dir, p.name)); err != nil {
			return errors.Join(err, out.Close())
		}
	}

	return errors.Join(out.Sync(), out.Close())
}

// appendFileTo copies the file at path to out.
func appendFileTo(out io.Writer, path string) error {
	in, err := os.Open(path)
	if err != nil {
		return err
	}

	_, err = io.Copy(out, in)

	return errors.Join(err, in.Close())
}

// fillFromFile fills restoring from the one-file backup at path: the members
// of a self-contained backup, or a store built from a bbolt file, once
// cfg.dbFile's filesystem is known to have room for it, reporting the build's
// progress in the upgrade sidecar of cfg.configuredDBFile.
func fillFromFile(ctx context.Context, cfg storeConfig, restoring, path string) error {
	isTar, err := hasTarMagic(path)
	if err != nil {
		return err
	}

	if isTar {
		return extractStoreBackup(path, restoring)
	}

	isBolt, err := hasBoltMagic(path)
	if err != nil {
		return err
	}

	if !isBolt {
		return fmt.Errorf("%w: %s", errNotABackup, path)
	}

	if err = checkFreeSpaceFor(path, filepath.Dir(cfg.dbFile)); err != nil {
		return err
	}

	upgrade := newDBUpgradeReporter(ctx, cfg.configuredDBFile)
	err = buildStoreFromBolt(ctx, path, restoring, upgrade)
	upgrade.finish(err)

	return err
}

// hasTarMagic reports whether the regular file at path holds a tar header's
// magic. A read error that openErrorThatIsNotCorruption claims is returned as
// it words it; a file too short to hold the magic is not a tar.
func hasTarMagic(path string) (bool, error) {
	magic, err := readFileAt(path, storeTarMagicOffset, len(storeTarMagic))
	if err != nil || magic == nil {
		return false, err
	}

	return string(magic) == storeTarMagic, nil
}

// readFileAt returns n bytes of the file at path from offset off, or nil if
// it ends before them. Any other error is returned as
// openErrorThatIsNotCorruption words it, if it claims it.
func readFileAt(path string, off int64, n int) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, unreadableOr(err, path)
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
		return nil, unreadableOr(err, path)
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
// that is what the restore path exists for: bbolt's ErrInvalid,
// ErrVersionMismatch and ErrChecksum reading a file being converted, a file too
// short to hold two meta pages, and any error not named below. (A bbolt lock
// timeout is claimed by boltOpenErrorThatIsNotCorruption.) A new case that is
// not evidence of damage belongs in this switch.
func openErrorThatIsNotCorruption(err error, dbFile string) error {
	switch {
	case errors.Is(err, fs.ErrPermission), // includes EACCES and EPERM
		errors.Is(err, syscall.EROFS),  // read-only filesystem
		errors.Is(err, syscall.EISDIR), // a directory where the database should be
		errors.Is(err, syscall.EIO),    // the device could not be read
		errors.Is(err, syscall.EMFILE), // this process is out of file descriptors
		errors.Is(err, syscall.ENFILE), // the machine is out of file descriptors
		errors.Is(err, syscall.ENOMEM), // too little memory to map the database
		errors.Is(err, syscall.ESTALE), // a stale handle on a network filesystem
		errors.Is(err, syscall.ELOOP):  // symlinks the path could not be resolved through
		return fmt.Errorf("%w %s (%w); it has been left untouched, so resolve "+
			"the reported problem and start wr again", ErrDBUnreadable, dbFile, err)
	}

	return nil
}

// extractStoreBackup writes each member of the self-contained backup at path
// into dir, refusing a file that is not a tar of regular files named without
// a directory.
func extractStoreBackup(path, dir string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}

	root, err := os.OpenRoot(dir)
	if err != nil {
		return errors.Join(err, f.Close())
	}

	return errors.Join(extractTar(tar.NewReader(f), root, path), root.Close(), f.Close())
}

// extractTar writes each member of tr, the tar at path, into root.
func extractTar(tr *tar.Reader, root *os.Root, path string) error {
	hdr, err := tr.Next()
	if err != nil {
		return fmt.Errorf("%w: %s: %w", errNotSelfContainedBackup, path, err)
	}

	for ; err == nil; hdr, err = tr.Next() {
		if !isBackupMember(hdr) {
			return fmt.Errorf("%w: %s holds %q", errNotSelfContainedBackup, path, hdr.Name)
		}

		if err = extractBackupMember(tr, root, path, hdr.Name); err != nil {
			return err
		}
	}

	if errors.Is(err, io.EOF) {
		return nil
	}

	return fmt.Errorf("%w: %s: %w", errNotSelfContainedBackup, path, err)
}

// isBackupMember reports whether hdr can be a member of a self-contained
// backup: a regular file named without a directory. "." and ".." name
// directories, so are refused.
func isBackupMember(hdr *tar.Header) bool {
	return hdr.Typeflag == tar.TypeReg && filepath.Base(hdr.Name) == hdr.Name && hdr.Name != "." && hdr.Name != ".."
}

// extractBackupMember writes the rest of tr's current member, of the tar at
// path, to name in root, refusing a name an earlier member had.
func extractBackupMember(tr *tar.Reader, root *os.Root, path, name string) error {
	out, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, dbFilePermission)
	if errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("%w: %s holds %q more than once: %w", errNotSelfContainedBackup, path, name, err)
	}

	if err != nil {
		return err
	}

	_, err = io.Copy(out, tr)
	if err = errors.Join(err, out.Close()); err != nil {
		return err
	}

	return callRestoreHook(restoreAtCopied)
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

// storeRename renames src to dst, as every rename of the store's files does:
// it is renameChecked of os.Rename.
func storeRename(src, dst string) error {
	return renameChecked(os.Rename, src, dst)
}

// renameChecked renames src to dst with rename. When rename reports an error
// yet src is gone and dst is there, the rename happened, as one that a network
// filesystem retried after it succeeded can report, so it returns nil; else it
// returns rename's error. The check is made wherever the store lives. It cannot
// tell that from src having been removed by something else while dst was
// already there, which nothing but the store's own renames does.
func renameChecked(rename func(src, dst string) error, src, dst string) error {
	err := rename(src, dst)
	if err == nil {
		return nil
	}

	_, errSrc := os.Lstat(src)
	_, errDst := os.Lstat(dst)

	if errors.Is(errSrc, fs.ErrNotExist) && errDst == nil {
		return nil
	}

	return err
}

// openSelfContainedLogStore restores the self-contained backup at cfg.dbFile
// into a store directory there, removing the file, and opens it. If the file
// cannot be restored it is left as it was.
func openSelfContainedLogStore(ctx context.Context, cfg storeConfig) (*logStore, string, error) {
	if err := restoreLogStore(ctx, cfg, dirTarget{path: cfg.dbFile}); err != nil {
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

	if err = restoreLogStore(ctx, cfg, backup); err != nil {
		return nil, fmt.Sprintf("tried to recreate corrupt (?) db file %s from %s (error with original db file "+
			"was: %s)", cfg.configuredDBFile, backup.describe(), cause), errors.Join(cause, err)
	}

	s, err := openLogStoreFor(ctx, cfg)

	return s, fmt.Sprintf("recreated corrupt (?) db file %s from backup file %s (error with original db file "+
		"was: %s)", cfg.configuredDBFile, backup.location(), cause), err
}

// refuseRestoringOverForeign returns errDamagedStoreHoldsForeign, naming the
// first such file and wrapping cause, the damage, if cfg.dbFile is a
// directory holding a file no store writes (see isStoreWritten), which a
// restore, setting the directory aside and removing it, would delete.
func refuseRestoringOverForeign(cfg storeConfig, cause error) error {
	entries, err := os.ReadDir(cfg.dbFile)

	switch {
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, syscall.ENOTDIR):
		return nil
	case err != nil:
		return unreadableOr(err, cfg.configuredDBFile)
	}

	for _, entry := range entries {
		if !isStoreWritten(entry.Name()) {
			return fmt.Errorf("%w: %s is a damaged store, but it holds %s, which no store writes; it has been "+
				"left untouched, so move that file out of it and start wr again to restore it from backup "+
				"(the damage: %w)", errDamagedStoreHoldsForeign, cfg.configuredDBFile, entry.Name(), cause)
		}
	}

	return nil
}

// isStoreWritten reports whether name, whole, is that of a file a store
// writes, or was writing (see isStoreFileName and isStoreTmpName).
func isStoreWritten(name string) bool {
	return isStoreFileName(name) || isStoreTmpName(name)
}

// storeDirContentAt is storeDirContentOf the entries of the directory dir,
// owning those ownedIn says it does. An absent dir, or a dir that is not a
// directory, holds nothing.
func storeDirContentAt(dir string) (storeDirContent, string, error) {
	entries, err := os.ReadDir(dir)

	switch {
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, syscall.ENOTDIR):
		return storeDirFresh, "", nil
	case err != nil:
		return storeDirFresh, "", err
	}

	names := make([]string, len(entries))
	for i, entry := range entries {
		names[i] = entry.Name()
	}

	content, foreign := storeDirContentOf(names, func(name string) bool { return ownedIn(dir, name) })

	return content, foreign, nil
}

// storeDirContentOf says what a store directory, or a store backup, holding
// files named names, relative to it and separated by "/", holds:
// storeDirStore if owns any of them, else storeDirForeign, with the first
// name that is not a file a store was writing (see isStoreTmpName), if there
// is one, else storeDirFresh. Names are matched whole, as a store writes no
// file in a subdirectory. A store that lost its VERSION still holds files
// that only a store writes, and a store being made holds nothing but
// VERSION.tmp, so a directory holding only other files, including a VERSION
// or IDENTITY that is not a store's, is not a store and must be left as it
// is.
func storeDirContentOf(names []string, owns func(name string) bool) (storeDirContent, string) {
	content, foreign := storeDirFresh, ""

	for _, name := range names {
		switch {
		case owns(name):
			return storeDirStore, ""
		case isStoreTmpName(name), foreign != "":
		default:
			content, foreign = storeDirForeign, name
		}
	}

	return content, foreign
}

// backupContent is storeDirContentAt of a directory backup, else
// storeDirContentOf the names of backup's files, owning those only a store
// writes.
func backupContent(backup backupTarget) (storeDirContent, string, error) {
	if dir, ok := backup.(dirTarget); ok {
		return storeDirContentAt(dir.path)
	}

	entries, err := backup.list()
	if err != nil {
		return storeDirFresh, "", err
	}

	names := make([]string, len(entries))
	for i, entry := range entries {
		names[i] = entry.name
	}

	content, foreign := storeDirContentOf(names, isStoreOnlyName)

	return content, foreign, nil
}

// refuseNotStoreDir returns errNotStoreOrFile if dir is a directory holding
// files no store writes and none of a store's (see storeDirContentOf).
func refuseNotStoreDir(dir string) error {
	content, foreign, err := storeDirContentAt(dir)
	if err != nil || content != storeDirForeign {
		return err
	}

	return notStoreDirError(dir, foreign)
}

// notStoreDirError is the errNotStoreOrFile of the directory dir, which holds
// foreign, the first of its files that is not a store's, and none of a
// store's (see storeDirContentOf).
func notStoreDirError(dir, foreign string) error {
	return fmt.Errorf("%w: %s is not a store directory: it holds %s and none of a store's files; it has been left "+
		"untouched, so move it aside or configure another managerdbfile, and start wr again",
		errNotStoreOrFile, dir, foreign)
}

// notStoreDirOr returns, for the directory dir, whose VERSION names no store
// format, err, which says so, if dir holds a store's files, else the error of
// a directory that is not a store's (see notStoreDirError), so that a
// directory holding a VERSION of other software's is not restored over.
func notStoreDirOr(dir string, err error) error {
	content, foreign, errc := storeDirContentAt(dir)

	switch {
	case errc != nil:
		return errc
	case content == storeDirStore:
		return err
	}

	return notStoreDirError(dir, foreign)
}

// refuseNotStoreBackup returns errNotABackup if backup is a directory or S3
// prefix holding files no store writes and none of a store's (see
// storeDirContentOf). A directory's VERSION and IDENTITY are read (see
// ownedIn); an S3 prefix's are not, so only a name only a store writes makes
// it a store's.
func refuseNotStoreBackup(backup backupTarget) error {
	form, err := backup.form()
	if err != nil || form != backupStore {
		return err
	}

	content, foreign, err := backupContent(backup)
	if err != nil || content != storeDirForeign {
		return err
	}

	return fmt.Errorf("%w: backup %s holds %s and none of a store's files; it has been left untouched",
		errNotABackup, backup.location(), foreign)
}

// storeLock is a held flock on dbFile + storeLockSuffix.
type storeLock struct {
	f *os.File
}

// lockStore takes the exclusive lock on dbFile's store, which openStore does
// before anything else, so a manager that cannot take it has changed nothing.
// A lock another holds is tried again until managerDBOpenTimeout, then
// ErrDBLocked. The path is dbFile as given, not resolved.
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
// file's open or flock gave it, rather than worded for a manager start, for
// `wr manager compact` (see CompactDBFileStats).
func takeStoreLock(ctx context.Context, dbFile string) (*storeLock, error) {
	path := dbFile + storeLockSuffix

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
// one of its errors, else err unchanged.
func unreadableOr(err error, dbFile string) error {
	if unreadable := openErrorThatIsNotCorruption(err, dbFile); unreadable != nil {
		return unreadable
	}

	return err
}

// openLogStoreInOrder opens the log store at cfg.dbFile in spec E2's order,
// after openStoreUnwrapped has taken lock and made any development wipe: it
// puts back or removes what an interrupted restore left beside dbFile (see
// undoRestoreLeftovers), resumes or makes a conversion of a bbolt file there
// (E1), then opens what dbFile is: nothing (see openMissingLogStore), a
// self-contained backup (see openSelfContainedLogStore) or a store. A corrupt
// store, a corrupt bbolt file, or anything else at dbFile is restored from
// backup (see restoreCorruptLogStore). The store holds lock until it closes; if
// it cannot be opened, lock is released.
func openLogStoreInOrder(ctx context.Context, cfg storeConfig, lock *storeLock) (*logStore, string, error) {
	s, msg, err := openLogStoreAt(ctx, cfg)
	if err != nil {
		return nil, msg, errors.Join(err, lock.release())
	}

	s.lock = lock

	return s, msg, nil
}

// openLogStoreAt is openLogStoreInOrder without the lock.
func openLogStoreAt(ctx context.Context, cfg storeConfig) (*logStore, string, error) {
	if err := undoRestoreLeftovers(ctx, cfg.dbFile); err != nil {
		return nil, "", unreadableOr(err, cfg.configuredDBFile)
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

// undoRestoreLeftovers puts back what a restore interrupted between its two
// renames set aside (spec E2 order, step 2): with no dbFile, a dbFile +
// ".corrupt" is renamed back to dbFile, durably, as it may be the only copy of
// the data, such as a self-contained backup restored in place. With no dbFile
// and no ".corrupt", a dbFile + ".sync" is renamed to dbFile the same way: it
// is the remote database a cloud teardown killed between its renames left
// (spec E7), and only a whole backup is ever renamed to that name. Then it
// removes any dbFile + ".restoring", and any ".corrupt" beside a store
// directory, the restored store a restore's rename to dbFile leaves, so the
// restore, if still needed, runs again from the original dbFile. A ".corrupt"
// beside a dbFile that is not a directory was not left by a restore, so it
// returns errCorruptBesideDBFile, removing nothing. A ".sync" put back is
// logged, so a stale one used in place of dbBkFile can be seen.
func undoRestoreLeftovers(ctx context.Context, dbFile string) error {
	corrupt := dbFile + storeCorruptSuffix

	info, err := os.Lstat(dbFile)

	switch {
	case errors.Is(err, fs.ErrNotExist):
		err = PutBackSetAsideDB(ctx, dbFile)
	case err == nil && !info.IsDir():
		err = refuseCorruptBeside(dbFile, corrupt)
	}

	if err != nil {
		return err
	}

	return errors.Join(os.RemoveAll(dbFile+storeRestoringSuffix), os.RemoveAll(corrupt))
}

// PutBackSetAsideDB puts back, as dbFile, what an interrupted restore or
// cloud teardown set aside when it left no dbFile (spec E2 order, step 2): a
// dbFile + ".corrupt", or else a dbFile + ".sync", renamed durably. It does
// nothing if dbFile exists. A cloud deploy calls it before deciding whether
// there is a local database to upload, so it sees the database the next local
// manager start would open.
func PutBackSetAsideDB(ctx context.Context, dbFile string) error {
	if _, err := putBack(dbFile+storeCorruptSuffix, dbFile); err != nil {
		return err
	}

	return putBackSynced(ctx, dbFile)
}

// putBack renames setAside, if it is there and dbFile is not, to dbFile,
// durably, saying if it did.
func putBack(setAside, dbFile string) (bool, error) {
	_, err := os.Lstat(dbFile)
	if err == nil {
		return false, nil
	}

	if !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}

	err = storeRename(setAside, dbFile)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}

	if err != nil {
		return false, err
	}

	return true, syncDir(filepath.Dir(dbFile))
}

// putBackSynced puts back the dbFile + ".sync" a cloud teardown left (see
// putBack), logging a warning if it did.
func putBackSynced(ctx context.Context, dbFile string) error {
	synced := dbFile + SyncedDBSuffix

	moved, err := putBack(synced, dbFile)
	if moved {
		clog.Warn(ctx, "recovering: recovered the database from an interrupted teardown's .sync file",
			"db", dbFile, "sync", synced)
	}

	return err
}

// refuseCorruptBeside returns errCorruptBesideDBFile, naming dbFile and
// corrupt, if corrupt is there.
func refuseCorruptBeside(dbFile, corrupt string) error {
	_, err := os.Lstat(corrupt)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}

	if err != nil {
		return err
	}

	return fmt.Errorf("%w: %s and %s; both have been left untouched, so keep the one holding the data, "+
		"remove the other, and start wr again", errCorruptBesideDBFile, dbFile, corrupt)
}

// ownedIn reports whether the file name in the directory dir shows that dir is
// a store's: it is a file only a store writes (see isStoreOnlyName), a VERSION
// naming a store format, or an IDENTITY holding a store's identity. VERSION
// and IDENTITY are names other software uses too, so their content decides.
func ownedIn(dir, name string) bool {
	if name != storeVersionFile && name != storeIdentityFile {
		return isStoreOnlyName(name)
	}

	data, err := readFileStart(filepath.Join(dir, name), storeVersionQuoted)

	return err == nil && isStoreFileContent(name, data)
}

// readFileStart returns at most the first n+1 bytes of the file at path, so a
// caller can tell a file longer than n from one of n bytes.
func readFileStart(path string, n int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}

	data, err := io.ReadAll(io.LimitReader(f, n+1))

	return data, errors.Join(err, f.Close())
}

// isStoreFileContent reports whether data, the content of a store's file
// name, VERSION or IDENTITY, is a store's: a VERSION naming a store format
// (see isStoreVersion) or an IDENTITY holding a store's identity.
func isStoreFileContent(name string, data []byte) bool {
	if name == storeVersionFile {
		return isStoreVersion(data)
	}

	_, ok := parseStoreIdentity(data)

	return ok
}

// isStoreVersion reports whether version, a VERSION's content, names a store
// format, this wr's or a later one.
func isStoreVersion(version []byte) bool {
	return !errors.Is(checkStoreVersion("", version), errStoreCorrupt)
}

// wipeDevStore, if cfg asks for a development wipe (see wipesDevStore),
// removes everything the DB at cfg.dbFile owns, so that a development manager
// starts from an empty DB (spec E3): dbFile, a file, or a directory's files a
// store writes (see removeStoreFiles), the directories a conversion or
// restore left beside it, the ".sync" file a cloud teardown left beside it
// (which an open would otherwise put back as dbFile), the bbolt files a
// conversion kept for rollback, and the backup at cfg.dbBkFile (see
// wipeDevBackup). The ".upgrade" sidecar is left, as is the ".lock" file,
// which the caller holds. Files no store writes in dbFile or the backup are
// kept, and logged at warn; a dbFile directory left holding them is not a
// store, so the open then refuses it, naming one. A dbFile it cannot remove
// fails the wipe, as an open of a half-removed store would be worse, and so
// does one that is a directory holding files no store writes and none of a
// store's, which it leaves untouched (see storeDirContentOf). A backup it
// cannot remove is logged at warn, as develop's wipe logged it, and left: the
// open then starts from an empty DB all the same (see restoresFrom).
func wipeDevStore(ctx context.Context, cfg storeConfig) error {
	if !wipesDevStore(cfg) {
		return nil
	}

	var kept []string

	err := refuseNotStoreDir(cfg.dbFile)
	if err == nil {
		kept, err = removeOwned(cfg.dbFile, storeConvertingSuffix, storeRestoringSuffix, storeCorruptSuffix,
			SyncedDBSuffix)
	}

	if err != nil {
		return fmt.Errorf("wipe development db %s: %w", cfg.configuredDBFile, err)
	}

	warnWipeKept(ctx, cfg.configuredDBFile, kept)

	if kept, err = wipeDevBackup(cfg.dbBkFile, cfg.forceBackups); err != nil {
		clog.Warn(ctx, "Failed to remove database backup file", "path", cfg.dbBkFile, "err", err)
	}

	warnWipeKept(ctx, cfg.dbBkFile, kept)

	return nil
}

// removeOwned removes path (see removeStoreFiles), path + each of suffixes,
// and every sibling of path whose name is path's followed by
// storeBoltPreInfix, returning the names of the files it kept in a path that
// is a directory. An empty path owns nothing, so nothing is removed.
func removeOwned(path string, suffixes ...string) ([]string, error) {
	if path == "" {
		return nil, nil
	}

	paths, err := boltPreSiblings(path)
	if err != nil {
		return nil, err
	}

	for _, suffix := range suffixes {
		paths = append(paths, path+suffix)
	}

	for _, p := range paths {
		if err = os.RemoveAll(p); err != nil {
			return nil, err
		}
	}

	return removeStoreFiles(path)
}

// boltPreSiblings returns the paths beside path whose names are path's
// followed by storeBoltPreInfix.
func boltPreSiblings(path string) ([]string, error) {
	dir := filepath.Dir(path)

	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}

	pre := filepath.Base(path) + storeBoltPreInfix

	var paths []string

	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), pre) {
			paths = append(paths, filepath.Join(dir, entry.Name()))
		}
	}

	return paths, nil
}

// removeStoreFiles removes path if it is not a directory. If it is, it removes
// each of its files a store writes (see isStoreFileName and isStoreTmpName),
// by their whole names, then path if that leaves it empty, and returns the
// names of the files it kept, which no store writes.
func removeStoreFiles(path string) ([]string, error) {
	info, err := os.Lstat(path)

	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, nil
	case err != nil:
		return nil, err
	case !info.IsDir():
		return nil, os.Remove(path)
	}

	kept, err := removeStoreDirFiles(path)
	if err != nil || len(kept) > 0 {
		return kept, err
	}

	return nil, os.Remove(path)
}

// removeStoreDirFiles removes each file in the directory dir that a store
// writes (see isStoreWritten), returning the names of the others, which it
// keeps.
func removeStoreDirFiles(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}

	var kept []string

	for _, entry := range entries {
		name := entry.Name()
		if !isStoreWritten(name) {
			kept = append(kept, name)

			continue
		}

		if err = os.RemoveAll(filepath.Join(dir, name)); err != nil {
			return nil, err
		}
	}

	return kept, nil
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
// no store writes it kept in the backup (see backupTarget.removeAll). An S3
// backup is removed only when forceBackups, as a development manager
// otherwise makes none.
func wipeDevBackup(dbBkFile string, forceBackups bool) ([]string, error) {
	if internal.InS3(dbBkFile) && !forceBackups {
		return nil, nil
	}

	backup, err := backupTargetAt(dbBkFile, internal.Development)
	if err != nil {
		return nil, err
	}

	if err = refuseNotStoreBackup(backup); err != nil {
		return nil, err
	}

	return backup.removeAll()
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
// in it is read or changed: its VERSION is checked, or, for an absent or
// empty dir, written, making a new store. It returns the store's identity
// (see storeIdentity).
func prepareStoreDir(dir string) (string, error) {
	version, err := os.ReadFile(filepath.Join(dir, storeVersionFile))

	switch {
	case err == nil:
		err = checkStoreVersion(dir, version)
		if errors.Is(err, errStoreCorrupt) {
			err = notStoreDirOr(dir, err)
		}

		if !errors.Is(err, errNotStoreOrFile) {
			err = errors.Join(err, refuseHistoryBolt(dir))
		}
	case errors.Is(err, fs.ErrNotExist):
		err = createStoreDir(dir)
	}

	if err != nil {
		return "", err
	}

	return storeIdentity(dir)
}

// checkStoreVersion returns errStoreVersionTooNew for a VERSION naming a
// format after storeVersion, and errStoreCorrupt for one that names none.
func checkStoreVersion(dir string, version []byte) error {
	line, ok := bytes.CutSuffix(version, []byte("\n"))
	number, hasPrefix := strings.CutPrefix(string(line), storeVersionPrefix)

	v, err := strconv.ParseUint(number, 10, 32)

	switch {
	case !ok || !hasPrefix || err != nil || v == 0:
		return fmt.Errorf("%w: %s starts %q, not a store version", errStoreCorrupt,
			filepath.Join(dir, storeVersionFile), version[:min(len(version), storeVersionQuoted)])
	case v > storeVersion:
		return fmt.Errorf("store %s is format %d, but this wr reads up to %d: %w", dir, v,
			storeVersion, errStoreVersionTooNew)
	}

	return nil
}

// refuseHistoryBolt returns errStoreHistoryBolt if the store directory dir
// holds history.bolt, which only a wr built from this branch before
// 2026-11-29 wrote: this wr reads history from segments alone, so opening the
// store would lose the history history.bolt holds.
func refuseHistoryBolt(dir string) error {
	_, err := os.Lstat(filepath.Join(dir, historyBoltFile))

	switch {
	case err == nil:
		return fmt.Errorf("%w: %s holds %s; convert the bbolt file kept beside it (%s%s*) again, after "+
			"moving the store aside", errStoreHistoryBolt, dir, historyBoltFile, filepath.Base(dir),
			storeBoltPreInfix)
	case errors.Is(err, fs.ErrNotExist):
		return nil
	}

	return err
}

// createStoreDir makes dir, creating it if it is absent, a new store by
// durably writing its VERSION and dir's entry in its parent, if it holds
// nothing but files a store was writing. A dir holding a store's files has
// lost its VERSION, which is errStoreCorrupt; one holding only files no store
// writes, besides any a store was writing, is not a store, which is
// errNotStoreOrFile, and it is left untouched (see storeDirContentOf).
func createStoreDir(dir string) error {
	if err := os.MkdirAll(dir, logStoreDirPerm); err != nil {
		return err
	}

	content, foreign, err := storeDirContentAt(dir)

	switch {
	case err != nil:
		return err
	case content == storeDirStore:
		return fmt.Errorf("%w: %s has no %s", errStoreCorrupt, dir, storeVersionFile)
	case content == storeDirForeign:
		return notStoreDirError(dir, foreign)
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
// file is absent or holds none, as a store made before stores had identities,
// or restored from a self-contained backup, has.
func storeIdentity(dir string) (string, error) {
	path := filepath.Join(dir, storeIdentityFile)

	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}

	if id, ok := parseStoreIdentity(data); ok {
		return id, nil
	}

	raw := make([]byte, storeIdentityBytes)
	_, _ = rand.Read(raw) // crypto/rand.Read never returns an error
	id := hex.EncodeToString(raw)

	return id, writeFileDurably(path, []byte(id+"\n"))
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

// writeFileDurably writes content to path through a .tmp file, fsynced then
// renamed into place, and fsyncs path's directory, so that path is never seen
// partly written.
func writeFileDurably(path string, content []byte) error {
	tmp := path + storeTmpExt

	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, dbFilePermission)
	if err != nil {
		return err
	}

	_, err = f.Write(content)
	if err == nil {
		err = f.Sync()
	}

	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}

	if err = storeRename(tmp, path); err != nil {
		return err
	}

	return syncDir(filepath.Dir(path))
}

// syncDir fsyncs dir, making renames and creations in it durable.
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}

	return errors.Join(d.Sync(), d.Close())
}

// resolveDBFile returns dbFile, or, if it is a symbolic link, the path the
// last of the links it leads through names, whether or not anything is there
// (spec E2): the store is opened, converted, restored and wiped there, as the
// bbolt store opened or created its file at a link's target, while its lock
// stays beside dbFile. Working at the link itself would rename or replace the
// link, and build the store beside it rather than where it points. A ".corrupt"
// beside a dbFile that is a link was not left by a restore, which works at the
// target, so it is refused as beside any dbFile that is not a store directory
// (see refuseCorruptBeside).
func resolveDBFile(dbFile string) (string, error) {
	path := dbFile

	for followed := 0; ; followed++ {
		target, err := linkTarget(path)
		if err != nil || target == "" {
			return path, err
		}

		if err = mayFollowLink(dbFile, followed); err != nil {
			return "", err
		}

		if path, err = linkedPath(path, target); err != nil {
			return "", err
		}
	}
}

// linkTarget returns the path the symbolic link at path names, as the link
// holds it, or "" if path is not a link or does not exist.
func linkTarget(path string) (string, error) {
	info, err := os.Lstat(path)

	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "", nil
	case err != nil:
		return "", err
	case info.Mode()&os.ModeSymlink == 0:
		return "", nil
	}

	return os.Readlink(path)
}

// mayFollowLink returns ELOOP if resolveDBFile has followed storeMaxLinks
// links from dbFile already, so as many as Linux follows, and before it follows
// the first refuses a ".corrupt" beside dbFile (see resolveDBFile).
func mayFollowLink(dbFile string, followed int) error {
	switch followed {
	case storeMaxLinks:
		return fmt.Errorf("%s: %w", dbFile, syscall.ELOOP)
	case 0:
		return refuseCorruptBeside(dbFile, dbFile+storeCorruptSuffix)
	default:
		return nil
	}
}

// linkedPath returns the path that target, read from the symbolic link at
// link, names, as the kernel resolves it: relative to link's directory if it is
// relative, with its directory's links followed before any ".." in it, so that
// one goes up from where a linked directory leads rather than from the link.
// Its last element is left unresolved, for resolveDBFile to follow if it is a
// link, as is all of it if its directory does not exist, which no ".." then
// passes through. A last element of "." or ".." joins the resolved directory
// as the kernel would take it.
func linkedPath(link, target string) (string, error) {
	if !filepath.IsAbs(target) {
		target = filepath.Dir(link) + string(filepath.Separator) + target
	}

	i := strings.LastIndexByte(target, filepath.Separator) // target holds one now
	dir, base := target[:i+1], target[i+1:]

	resolved, err := filepath.EvalSymlinks(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return filepath.Clean(target), nil
	}

	if err != nil {
		return "", err
	}

	return filepath.Join(resolved, base), nil
}
