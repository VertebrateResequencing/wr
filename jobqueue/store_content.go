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

// This file says whether a directory or backup holds a store's files, from
// the names, and for VERSION and IDENTITY the content, of the files in it.

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
)

// errNotRegularFile is readFileStart's error for a path that is not a regular
// file.
var errNotRegularFile = errors.New("not a regular file")

// lostFoundName is the directory at the root of a filesystem in which fsck
// puts the files it finds no name for (see isLostFound).
const lostFoundName = "lost+found"

// storeDirContent is what a directory holds, as the names of its files tell
// (see storeDirContentOf).
type storeDirContent uint8

const (
	storeDirFresh   storeDirContent = iota // nothing, or only files a store was writing
	storeDirStore                          // a store's files
	storeDirForeign                        // files no store writes, and none of a store's
)

// storeDirContentAt is dirContentAt of dir, a store's directory, where a
// backup stage (see isBackupStage) is the store's leftover, and a lost+found
// (see isLostFound) a mount point's, so each counts for nothing.
func storeDirContentAt(dir string) (storeDirContent, string, error) {
	return dirContentAt(dir, true)
}

// dirContentAt is storeDirContentOf the entries of the directory dir, by
// their names (see storeDirEntryName), owning those ownedIn says it does,
// told which the listing gives as regular files, failing with ownedIn's read
// error, and leaving out those that count for nothing (see countsForNothing).
// An absent dir, or a dir that is not a directory, holds nothing.
func dirContentAt(dir string, storeDir bool) (storeDirContent, string, error) {
	entries, err := os.ReadDir(dir)

	switch {
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, syscall.ENOTDIR):
		return storeDirFresh, "", nil
	case err != nil:
		return storeDirFresh, "", err
	}

	names := make([]string, 0, len(entries))
	regular := make(map[string]bool, len(entries))

	for _, entry := range entries {
		if countsForNothing(dir, entry, storeDir) {
			continue
		}

		name := storeDirEntryName(entry)
		names = append(names, name)
		regular[name] = entry.Type().IsRegular()
	}

	return storeDirContentOf(names, storeDir, func(name string) (bool, error) {
		return ownedIn(dir, name, regular[name])
	})
}

// storeDirContentOf says what a store directory, if storeDir, else a store
// backup, holding files named names, relative to it and separated by "/",
// holds: storeDirStore if owns any of them, else storeDirForeign, with the
// first name that is not a file a store was writing (see judgeStoreName), if
// there is one, else storeDirFresh. Names are matched whole, as a store
// writes no file in a subdirectory. A store that lost its VERSION still holds
// files that only a store writes, and a store being made holds nothing but
// VERSION.tmp, so a directory holding only other files, including a VERSION
// or IDENTITY that is not a store's, is not a store and must be left as it
// is. An error owns returns, as of failing to read a VERSION or IDENTITY, is
// returned: what a file it cannot read holds is not known.
func storeDirContentOf(names []string, storeDir bool, owns func(name string) (bool, error)) (storeDirContent, string,
	error) {
	content, foreign := storeDirFresh, ""

	for _, name := range names {
		owned, writing, err := judgeStoreName(name, storeDir, owns)

		switch {
		case err != nil:
			return storeDirFresh, "", err
		case owned:
			return storeDirStore, "", nil
		case writing, foreign != "":
		default:
			content, foreign = storeDirForeign, name
		}
	}

	return content, foreign, nil
}

// backupContent is storeDirContentAt of a directory backup, else
// backupContentOf backup's files, reading its VERSION and IDENTITY through
// downloads into a new temporary directory, which it then removes.
func backupContent(backup backupTarget) (storeDirContent, string, error) {
	if dir, ok := backup.(dirTarget); ok {
		return dirContentAt(dir.path, false)
	}

	entries, _, err := backup.list()
	if err != nil {
		return storeDirFresh, "", err
	}

	stage, err := os.MkdirTemp("", "wr-backup-check")
	if err != nil {
		return storeDirFresh, "", err
	}

	files, err := backupStoreFiles(entries, false, func(name string) ([]byte, error) {
		return downloadBackupFile(backup, name, stage)
	})
	if err = errors.Join(err, os.RemoveAll(stage)); err != nil {
		return storeDirFresh, "", err
	}

	return backupContentOf(entries, backupNonFiles{}, files)
}

// backupContentOf is storeDirContentOf the names of entries, a backup's
// files, of non's dirs, its subdirectories that may hold data (see
// backupTarget.list), followed by "/" (see storeDirEntryName), and of non's
// others, such as its symbolic links, owning those only a store writes (see
// isStoreOnlyName) and a VERSION or IDENTITY whose content in files (see
// backupStoreFiles) is a store's (see isStoreFileContent), so that it says of
// a backup what dirContentAt says of a directory holding the same files.
func backupContentOf(entries []backupEntry, non backupNonFiles, files map[string][]byte) (storeDirContent, string,
	error) {
	names := make([]string, 0, len(entries)+len(non.dirs)+len(non.others))
	for _, entry := range entries {
		names = append(names, entry.name)
	}

	for _, dir := range non.dirs {
		names = append(names, dir+"/")
	}

	names = append(names, non.others...)

	return storeDirContentOf(names, false, func(name string) (bool, error) {
		data, ok := files[name]
		if ok {
			return isStoreFileContent(name, data), nil
		}

		return isStoreOnlyName(name), nil
	})
}

// refuseNotStoreDir returns errNotStoreOrFile, naming dir as name, if dir is a
// directory holding files no store writes and none of a store's (see
// storeDirContentOf).
func refuseNotStoreDir(dir, name string) error {
	content, foreign, err := storeDirContentAt(dir)
	if err != nil || content != storeDirForeign {
		return err
	}

	return notStoreDirError(name, foreign)
}

// notStoreDirError is the errNotStoreOrFile of the directory dir, which holds
// foreign, the first of its files that is not a store's, and none of a
// store's (see storeDirContentOf). It gives no advice, as what to do depends
// on the caller: a manager start adds its own (see openStore).
func notStoreDirError(dir, foreign string) error {
	return fmt.Errorf("%w: %s is not a store directory: it holds %s and none of a store's files; it has been left "+
		"untouched", errNotStoreOrFile, dir, foreign)
}

// notStoreDirOr returns, for the directory dir, whose VERSION names no store
// format, err, which says so, if dir holds a store's files, else the error of
// a directory that is not a store's (see notStoreDirError), naming dir as
// name, so that a directory holding a VERSION of other software's is not
// restored over.
func notStoreDirOr(dir, name string, err error) error {
	content, foreign, errc := storeDirContentAt(dir)

	switch {
	case errc != nil:
		return errc
	case content == storeDirStore:
		return err
	}

	return notStoreDirError(name, foreign)
}

// refuseNotStoreBackup returns errNotABackup if backup is a directory or S3
// prefix holding files no store writes and none of a store's (see
// backupContent).
func refuseNotStoreBackup(backup backupTarget) error {
	form, err := backup.form()
	if err != nil || form != backupStore {
		return err
	}

	content, foreign, err := backupContent(backup)
	if err != nil || content != storeDirForeign {
		return err
	}

	return notStoreBackupError(backup, foreign)
}

// notStoreBackupError is the errNotABackup of backup, which holds foreign, the
// first of its files that is not a store's, and none of a store's (see
// storeDirContentOf).
func notStoreBackupError(backup backupTarget, foreign string) error {
	return fmt.Errorf("%w: backup %s holds %s and none of a store's files; it has been left untouched",
		errNotABackup, backup.location(), foreign)
}

// judgeStoreName says whether the file name, in a store directory if
// storeDir, else in a store backup, shows it is a store's, by owns, and
// whether it is a file a store was writing there (see isStoreTmpName). In a
// backup, a name a store writes only in its own directory (see
// isStoreLocalName) is neither, nor is backup-mark, whatever it holds, so
// that a file of that name never makes a location a store's backup on its
// own; owns is not asked of either. Nor is backup-mark.tmp either, though a
// directory backup's put of the mark writes through it: that put comes only
// after IDENTITY and VERSION, so one a crash leaves is always beside files
// that make the location a store's, and one alone is another program's. A
// store's directory never holds either, so there they are files no store
// writes.
func judgeStoreName(name string, storeDir bool, owns func(name string) (bool, error)) (owned, writing bool,
	err error) {
	if !storeDir && (isStoreLocalName(name) || name == backupMarkFile) {
		return false, false, nil
	}

	owned, err = owns(name)

	return owned, isStoreTmpName(name), err
}

// backupNameDecides reports whether entry, of a backup's directory unless
// storeDir, is a store's by its name alone in a backup, and whether its name
// decides that there: a name a store writes only in its own directory (see
// isStoreLocalName) is not, and a regular backup-mark.tmp, a store's put of
// the mark cut short, is. In a store's directory no name decides here.
func backupNameDecides(entry fs.DirEntry, storeDir bool) (written, decided bool) {
	if storeDir {
		return false, false
	}

	switch name := entry.Name(); {
	case isStoreLocalName(name):
		return false, true
	case name == backupMarkTmpName:
		return entry.Type().IsRegular(), true
	}

	return false, false
}

// isStoreLocalName reports whether name is that of a file a store writes only
// in its own directory, or a restore's or conversion's beside it, never in its
// backup: backup-cuts, backup-merged and a conversion's SOURCE, each also
// followed by ".tmp", and a name it stages a backup's file under (see
// isBackupStagedName). In a backup location, a file of such a name is not a
// store's, so each check, restore and wipe of a backup treats it as it does
// any other file no store writes there.
func isStoreLocalName(name string) bool {
	base, _ := strings.CutSuffix(name, storeTmpExt)

	switch base {
	case recoveryCutsFile, mergedSegmentsFile, storeConvertSourceFile:
		return true
	}

	return isBackupStagedName(name)
}

// isBackupStagedName reports whether name is one a store stages a backup's
// file under, in its own directory or a restore's.
func isBackupStagedName(name string) bool {
	return slices.Contains([]string{
		backupUploadName, backupPreDownloadName, backupDownloadName, backupCheckDownloadName,
	}, name)
}

// openRegularFile opens the regular file at path for reading. If path is not
// a regular file it returns errNotRegularFile, having read nothing, as
// readFileStart does.
func openRegularFile(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)

	switch {
	case errors.Is(err, syscall.ELOOP), errors.Is(err, syscall.ENXIO):
		return nil, fmt.Errorf("%w: %s", errNotRegularFile, path)
	case err != nil:
		return nil, err
	}

	info, err := f.Stat()

	switch {
	case err != nil:
		return nil, errors.Join(err, f.Close())
	case !info.Mode().IsRegular():
		return nil, errors.Join(fmt.Errorf("%w: %s", errNotRegularFile, path), f.Close())
	}

	return f, nil
}

// isBackupMark reports whether data, a backup-mark's content, is a mark a tick
// puts (see markBackup): backupMarkChars characters of the standard base32
// alphabet, as crypto/rand.Text gives, and a newline.
func isBackupMark(data []byte) bool {
	body, ok := bytes.CutSuffix(data, []byte("\n"))
	if !ok || len(body) != backupMarkChars {
		return false
	}

	return !slices.ContainsFunc(body, func(c byte) bool {
		return (c < 'A' || c > 'Z') && (c < '2' || c > '7')
	})
}

// countsForNothing reports whether entry, of the directory dir, counts for
// nothing in what dir holds: if storeDir, as dir is a store's directory, the
// only place a store makes one, its backup stage (see isBackupStage), or a
// filesystem's lost+found (see isLostFound), as a store directory that is a
// mount point holds, else, as dir is a backup's, a subdirectory that holds no
// data (see holdsNoData). An empty subdirectory of any other name counts in a
// store's directory, which a store never makes.
func countsForNothing(dir string, entry fs.DirEntry, storeDir bool) bool {
	if storeDir {
		return isBackupStage(entry) || isLostFound(entry)
	}

	return holdsNoData(dir, entry)
}

// backupHoldsNothing reports whether backup, of form, is a store backup that
// holds nothing: a directory only subdirectories that hold no data (see
// holdsNoData), or an S3 prefix only folder markers. Restore takes it for no
// backup, so a store starts new, and its first tick makes the backup there.
// One it cannot list is not known to hold nothing, so restore reads it and
// fails with that read's error (see restoreLogStore).
func backupHoldsNothing(backup backupTarget, form backupForm) bool {
	if form != backupStore {
		return false
	}

	if dir, ok := backup.(dirTarget); ok {
		return dirHoldsNothing(dir.path)
	}

	entries, non, err := backup.list()

	return err == nil && len(entries) == 0 && non.empty()
}

// dirHoldsNothing reports whether the directory at path can be read and
// holds only subdirectories that hold no data (see holdsNoData).
func dirHoldsNothing(path string) bool {
	entries, err := os.ReadDir(path)
	if err != nil {
		return false
	}

	for _, entry := range entries {
		if !holdsNoData(path, entry) {
			return false
		}
	}

	return true
}

// holdsNoData reports whether entry, of the directory dir, a backup's, is a
// subdirectory that holds no data: a filesystem's lost+found (see
// isLostFound), which is not read, or one that is empty. A backup
// location holding nothing else, as a new filesystem's mount point or a
// directory made for the backup does, is a new backup, and each is left as it
// is. A subdirectory that cannot be read is not known to hold nothing, nor is
// one under a name a store backup writes (see isBackupNameTaken), which every
// tick and restore refuses (see dirTarget.readDir), so that a restore does
// not take its backup for a new one, nor a development wipe leave it unnamed.
func holdsNoData(dir string, entry fs.DirEntry) bool {
	if !entry.IsDir() || isBackupNameTaken(entry) {
		return false
	}

	return isLostFound(entry) || isEmptyDir(pathUnder(dir, entry.Name()))
}

// isLostFound reports whether entry is a filesystem's lost+found: a
// subdirectory named lostFoundName. wr never reads, writes or removes it, as it
// is often root's and unreadable.
func isLostFound(entry fs.DirEntry) bool {
	return entry.IsDir() && entry.Name() == lostFoundName
}

// isEmptyDir reports whether the directory at path can be read and holds
// nothing, reading at most one of its entries.
func isEmptyDir(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}

	_, err = f.ReadDir(1)
	errc := f.Close()

	return errc == nil && errors.Is(err, io.EOF)
}

// isStoreWrittenIn is isStoreWrittenEntry of entry, of the directory dir, but
// for a regular file whose content decides (see contentDecides), which is a
// store's only if it holds a store's (see isStoreFileContent): wr writes
// VERSION, IDENTITY and a backup's backup-mark only whole, and other software
// may use the names too, so one holding anything else is another program's.
// storeDir says whether dir is a store's directory rather than a backup's; in
// a backup, a file under a name a store writes only in its own directory (see
// isStoreLocalName) is not a store's, whatever it holds, and a regular
// backup-mark.tmp, a store's put of the mark cut short, is. Callers judge the
// location first (see refuseNotStoreBackup), as backup-mark never makes one a
// store's (see judgeStoreName). No more of the file is read
// than storeVersionQuoted+1 bytes, as no store's is longer, and the error of
// reading it is returned: a file that cannot be read is not known to be wr's,
// nor another program's.
func isStoreWrittenIn(dir string, entry fs.DirEntry, storeDir bool) (bool, error) {
	name := entry.Name()

	if written, decided := backupNameDecides(entry, storeDir); decided {
		return written, nil
	}

	if !contentDecides(name, storeDir) || !entry.Type().IsRegular() {
		return isStoreWrittenEntry(entry), nil
	}

	data, err := readFileStart(pathUnder(dir, name), storeVersionQuoted)
	if err != nil {
		return false, err
	}

	return isStoreFileContent(name, data), nil
}

// contentDecides reports whether the content of a store's file name, in a
// store's directory if storeDir, else in its backup, decides whether it is a
// store's: an IDENTITY's anywhere, as at an open (see storeIdentity), and a
// VERSION's and a backup-mark's in a backup, as at a tick
// (errBackupForeignFile). A store directory's VERSION naming no store format
// is damage (see checkStoreVersion), which a restore replaces; a store's
// directory never holds a backup-mark, so one there is not a store's.
func contentDecides(name string, storeDir bool) bool {
	return name == storeIdentityFile || (!storeDir && (name == storeVersionFile || name == backupMarkFile))
}

// isStoreWrittenEntry is isStoreWritten of entry, an entry of a store's
// directory or backup, by its name (see storeDirEntryName): a store writes
// regular files there, and no directory but the backup stage in its own
// directory, which callers there check for apart (see isBackupStage).
func isStoreWrittenEntry(entry fs.DirEntry) bool {
	return isStoreWritten(storeDirEntryName(entry))
}

// storeDirEntryName is entry's name, followed by "/" if it is a directory, so
// that a subdirectory, whatever its name, is never taken for a store's file.
func storeDirEntryName(entry fs.DirEntry) string {
	if entry.IsDir() {
		return entry.Name() + "/"
	}

	return entry.Name()
}

// isBackupStage reports whether entry, of a store's directory, is the backup
// stage a tick makes there (see backupStageName): a store makes it in its own
// directory only, so a directory of that name anywhere else is not wr's.
func isBackupStage(entry fs.DirEntry) bool {
	return entry.IsDir() && entry.Name() == backupStageName
}

// backupStoreFiles returns, by name, the content of each of VERSION and
// IDENTITY, and backup-mark if withMark, that entries, a backup's files, hold,
// read with read: nil, unread, for one longer than storeVersionQuoted, which
// no store's is, so that a backup's big file of another program's is never
// read. Only a tick needs the mark's content (see checkBackupFiles): it never
// decides what a location is.
func backupStoreFiles(entries []backupEntry, withMark bool, read func(name string) ([]byte, error)) (
	map[string][]byte, error) {
	names := []string{storeVersionFile, storeIdentityFile}
	if withMark {
		names = append(names, backupMarkFile)
	}

	files := make(map[string][]byte)

	for _, entry := range entries {
		if !slices.Contains(names, entry.name) {
			continue
		}

		var data []byte

		if entry.size <= storeVersionQuoted {
			var err error
			if data, err = read(entry.name); err != nil {
				return nil, err
			}
		}

		files[entry.name] = data
	}

	return files, nil
}

// downloadBackupFile returns the content of backup's file name, read through
// a download into the directory dir, under backupCheckDownloadName, which it
// then removes.
func downloadBackupFile(backup backupTarget, name, dir string) ([]byte, error) {
	local := filepath.Join(dir, backupCheckDownloadName)

	if err := backup.download(name, local); err != nil {
		return nil, err
	}

	data, err := os.ReadFile(local)

	return data, errors.Join(err, os.Remove(local))
}

// isStoreWritten reports whether name, whole, is that of a file a store
// writes, or was writing (see isStoreFileName and isStoreTmpName).
func isStoreWritten(name string) bool {
	return isStoreFileName(name) || isStoreTmpName(name)
}

// isStoreTmpName reports whether name is that of a file a store, its backup or
// a restore was writing: a store file's name (see isStoreFileName) followed by
// ".tmp", or a name it stages a backup's file under.
func isStoreTmpName(name string) bool {
	base, ok := strings.CutSuffix(name, storeTmpExt)
	if !ok {
		return false
	}

	return isStoreFileName(base) || isBackupStagedName(name)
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

// ownedIn reports whether the file name in the directory dir, which regular
// says dir's listing gave as a regular file, shows that dir is a store's: it
// is a file only a store writes (see isStoreOnlyName), a VERSION naming a
// store format, or an IDENTITY holding a store's identity. VERSION and
// IDENTITY are names other software uses too, so their content decides, and
// the error of reading one is returned: a file it cannot read is not known to
// be another program's. One that is not a regular file, such as a named pipe
// or a symbolic link, is no store's, as a store writes only regular files,
// and is never read: opening a named pipe to read it blocks until something
// writes to it.
func ownedIn(dir, name string, regular bool) (bool, error) {
	if name != storeVersionFile && name != storeIdentityFile {
		return isStoreOnlyName(name), nil
	}

	if !regular {
		return false, nil
	}

	data, err := readFileStart(pathUnder(dir, name), storeVersionQuoted)

	switch {
	case errors.Is(err, errNotRegularFile):
		return false, nil
	case err != nil:
		return false, err
	}

	return isStoreFileContent(name, data), nil
}

// isStoreOnlyName reports whether name is that of a file only a store, or its
// backup, writes: backup-cuts, backup-merged, a wal file or a part of one, a
// checkpoint, or a sealed history segment. A file of any other name a store
// writes has a name other software may use too.
func isStoreOnlyName(name string) bool {
	if name == recoveryCutsFile || name == mergedSegmentsFile {
		return true
	}

	_, _, isWAL := parseBackupPart(name)
	_, isCheckpoint := checkpointNumber(name)
	_, isSegment := histSegmentNumber(name)

	return isWAL || isCheckpoint || isSegment
}

// readFileStart returns at most the first n+1 bytes of the regular file at
// path, so a caller can tell a file longer than n from one of n bytes. If
// path is not a regular file, as when another entry replaces one after a
// listing, it returns errNotRegularFile, having read nothing: a symbolic link
// is not followed, a named pipe is opened without waiting for a writer, and a
// socket, whose open fails with ENXIO, is not opened.
func readFileStart(path string, n int64) ([]byte, error) {
	f, err := openRegularFile(path)
	if err != nil {
		return nil, err
	}

	data, err := io.ReadAll(io.LimitReader(f, n+1))

	return data, errors.Join(err, f.Close())
}

// isStoreFileContent reports whether data, the content of a store's file
// name, VERSION, IDENTITY or a backup's backup-mark, is a store's: a VERSION
// naming a store format (see isStoreVersion), a backup-mark holding a mark a
// tick puts (see isBackupMark), or an IDENTITY holding a store's identity.
func isStoreFileContent(name string, data []byte) bool {
	switch name {
	case storeVersionFile:
		return isStoreVersion(data)
	case backupMarkFile:
		return isBackupMark(data)
	}

	_, ok := parseStoreIdentity(data)

	return ok
}

// isStoreVersion reports whether version, a VERSION's content, names a store
// format, this wr's or a later one.
func isStoreVersion(version []byte) bool {
	return !errors.Is(checkStoreVersion("", version), errStoreCorrupt)
}
