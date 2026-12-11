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

// This file converts a bbolt database at dbFile into a log store the first
// time a manager opens it (spec E1), crash-safely: the store is built beside
// dbFile in dbFile + ".converting", whose SOURCE file names where the bbolt
// file is kept for rollback, and renamed into place once whole.
//
// The store is a checkpoint of the live jobs, envs, limits and dep groups,
// and sealed history segments holding what the bbolt history buckets hold,
// learned-requirement samples included (see storeBuild).

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"

	"github.com/VertebrateResequencing/wr/clog"
	"github.com/VertebrateResequencing/wr/internal"
	"github.com/VertebrateResequencing/wr/jobqueue/wal"
	"github.com/ugorji/go/codec"
	bolt "go.etcd.io/bbolt"
	berrors "go.etcd.io/bbolt/errors"
	"golang.org/x/sys/unix"
)

const (
	// storeConvertSourceFile names the file in dbFile + ".converting", and
	// in a store a crash left it in, naming the bbolt file being converted.
	storeConvertSourceFile = "SOURCE"

	// storeConvertSourceMax is the most bytes of SOURCE that name a file: a
	// pre name, which is a file name, is at most Linux's NAME_MAX of 255.
	storeConvertSourceMax = 255

	// boltMetaMagicOffset is where a bbolt meta page's magic is, after its
	// page header. Its page size is boltMetaPageSizeAt bytes after that, and
	// ends boltMetaPageSizeEnd bytes after it.
	boltMetaMagicOffset = 16
	boltMetaPageSizeAt  = 8
	boltMetaPageSizeEnd = boltMetaPageSizeAt + 4

	// boltMinPageSize and boltMaxPageSize bound the page sizes bbolt tries
	// for a file's second meta page when its first is damaged.
	boltMinPageSize = 1024
	boltMaxPageSize = 16 << 20

	// boltPageSizeReadBytes is how much bbolt reads at each place it looks
	// for a meta page to find a file's page size.
	boltPageSizeReadBytes = 0x1000

	// convertWalFrom is the cut of a converted store's checkpoint, and the
	// wal file of its history segments' folded position: the store's first
	// wal file, which its first open starts.
	convertWalFrom uint32 = 1

	// convertDevVersion is the version in a pre name when ServerVersion is
	// empty, as it is for a wr not built by the Makefile.
	convertDevVersion = "dev"
)

var (
	// errNotEnoughSpace is a conversion's error when dbFile's filesystem has
	// less free space than the bbolt file's size.
	errNotEnoughSpace = errors.New("not enough free space to convert the database")

	// errBoltPreExists is a conversion's error when the name it would keep
	// the bbolt file under for rollback is taken.
	errBoltPreExists = errors.New("the name a database conversion keeps the bbolt file under is taken")

	// errConvertSourceRead marks an error reading the bbolt file being
	// converted, which means it is corrupt unless openErrorThatIsNotCorruption
	// says otherwise.
	errConvertSourceRead = errors.New("could not read the bbolt database being converted")

	// errBoltUnconvertible is a conversion's error when the bbolt file holds
	// a record that bbolt reads but the conversion cannot: the file is left at
	// dbFile as it was, and is not taken for corrupt.
	errBoltUnconvertible = errors.New("the bbolt database holds a record that cannot be converted")

	// errBadConvertSource is the error of a start finding an interrupted
	// conversion whose SOURCE names no file a conversion keeps a bbolt file
	// under.
	errBadConvertSource = errors.New("an interrupted database conversion names no bbolt file it kept")

	// errConvertKeptBoltGone is the error of a start finding an interrupted
	// conversion whose kept bbolt file, named by SOURCE, is gone while
	// dbFile is no bbolt file.
	errConvertKeptBoltGone = errors.New("the bbolt file an interrupted database conversion kept is gone")

	// errConvertDBFileTaken is the error of an interrupted conversion whose
	// bbolt file is at its pre name while something the store did not write
	// is at dbFile, which neither the store nor the bbolt file can be renamed
	// over.
	errConvertDBFileTaken = errors.New("something a database conversion did not write is at the database's path")

	// errBoltPanicked is the cause of an errConvertSourceRead that was a
	// panic of bbolt's reading the bbolt file being converted.
	errBoltPanicked = errors.New("bbolt panicked")

	// errBoltTruncated is the cause of the errConvertSourceRead of a bbolt
	// file shorter than its meta's high-water mark, the end of the pages it
	// says it has: a corrupt file.
	errBoltTruncated = errors.New("the bbolt database is shorter than its meta page says")

	// errBoltPageFault is the cause of the errConvertSourceRead of a memory
	// fault reading a page of the bbolt file being converted that the file
	// holds, as when paging it in fails with EIO over NFS: a read error.
	errBoltPageFault = errors.New("a page of the bbolt database could not be read into memory")

	// errConvertPanicked is the error of a conversion that panicked other
	// than in bbolt's reading the bbolt file.
	errConvertPanicked = errors.New("the database conversion panicked")

	// errConvertKeptBoltNotRegular is the cause of the ErrDBUnreadable of a
	// start finding an interrupted conversion whose pre name, where its bbolt
	// file must be, holds something other than a regular file.
	errConvertKeptBoltNotRegular = errors.New("the bbolt file an interrupted database conversion kept is not a " +
		"regular file")
)

// boltMetaMagic is the magic of a bbolt file's meta pages.
const boltMetaMagic uint32 = 0xED0CDAED

//nolint:gochecknoglobals // bucket names are shared BoltDB keys.
var (
	bucketJobsLive     = []byte("jobslive")
	bucketJobsComplete = []byte("jobscomplete")
	bucketRTK          = []byte("repgroupToKey")
	bucketRGs          = []byte("repgroups")
	bucketLGs          = []byte("limitgroups")
	bucketDTK          = []byte("depgroupToKey")
	bucketDepGroups    = []byte("depgroups")
	bucketRDTK         = []byte("reverseDepgroupToKey")
	bucketEnvs         = []byte("envs")
	bucketStdO         = []byte("stdo")
	bucketStdE         = []byte("stde")
	bucketJobRAM       = []byte("jobRAM")
	bucketJobDisk      = []byte("jobDisk")
	bucketJobSecs      = []byte("jobSecs")
	bucketRGEndTime    = []byte("repgroupEndTime") //nolint:gochecknoglobals
)

// runStateCRCBytes is the length of the CRC-32C of the live record that starts
// a run-state record.
const runStateCRCBytes = 4

//nolint:gochecknoglobals // a read-only lookup table, built once.
var runStateCRCTable = crc32.MakeTable(crc32.Castagnoli)

// dbSchemaVersion values. A bbolt database records the version its contents are
// known to satisfy. A database with no recorded version is version 0: it may
// hold anything older wr versions wrote. No wr writes bbolt databases any more
// (spec F5), so currentDBSchemaVersion is the last version; the converter reads
// every version up to it.
const (
	// dbSchemaVersionRunState means the database may hold bucketJobRunState
	// records, which a manager that does not overlay them would ignore. (1
	// meant no bucketJobsComplete record held std, and 0, or no stamp, that
	// one might.)
	dbSchemaVersionRunState uint64 = 2

	// currentDBSchemaVersion is the version the last bbolt wr created a
	// database at, and the newest version the converter reads.
	currentDBSchemaVersion = dbSchemaVersionRunState

	dbSchemaVersionBytes = 8
)

//nolint:gochecknoglobals // bucket names are shared BoltDB keys.
var (
	bucketMeta           = []byte("meta")
	metaKeySchemaVersion = []byte("schemaVersion")

	// bucketJobRunState holds a job's run-state record, keyed as in
	// bucketJobsLive.
	bucketJobRunState = []byte("jobRunState")
)

var (
	errBadDBSchemaVersion = errors.New("malformed database schema version")
	errDBSchemaTooNew     = errors.New("database schema version is newer than this wr supports")
)

// histSampleBuckets are the learned-requirement sample buckets, by
// histSampleKind.
var histSampleBuckets = [histSampleKinds][]byte{ //nolint:gochecknoglobals // a constant table
	bucketJobRAM, bucketJobDisk, bucketJobSecs,
}

// rgEndTimeBytes is how many bytes the end time in a bbolt file's
// repgroupEndTime bucket takes.
const rgEndTimeBytes = 8

// convertPoint is a point in a conversion that logConvertHook is called at.
type convertPoint uint8

const (
	convertAtCreating   convertPoint = iota // step 2, before SOURCE is written
	convertAtCreated                        // after step 2
	convertAtRenamed                        // after step 3
	convertAtCounting                       // in step 4, before the jobs are counted
	convertAtCounted                        // in step 4, after each job counted
	convertAtJob                            // in step 4, after each job
	convertAtBuilt                          // after step 4, before step 5
	convertAtPublishing                     // in step 5, before the rename
	convertAtPublished                      // in step 5, before SOURCE is deleted
	convertAtRestored                       // abandoning, before .converting is removed
)

// Test seams, nil outside tests.
var (
	// logConvertHook is called at each convertPoint of a conversion; an error
	// it returns ends the conversion there, as a crash would.
	logConvertHook atomic.Pointer[func(at convertPoint) error] //nolint:gochecknoglobals // a test seam

	// storeFreeSpaceHook, if set, replaces freeSpace's look at a directory's
	// filesystem.
	storeFreeSpaceHook atomic.Pointer[func(dir string) (uint64, error)] //nolint:gochecknoglobals // a test seam

	// boltSourceReadHook, if set, makes each read readBoltPageAt makes in
	// place of the file's ReadAt, as a device failing it would.
	boltSourceReadHook atomic.Pointer[func(b []byte, off int64) (int, error)] //nolint:gochecknoglobals // a test seam

	// boltSourceStatHook, if set, gives readBoltSecondMetaPlaces the file's
	// FileInfo in place of its Stat, as a device failing it would.
	boltSourceStatHook atomic.Pointer[func() (fs.FileInfo, error)] //nolint:gochecknoglobals // a test seam

	// boltSizeStatHook, if set, gives checkFreeSpaceFor the bbolt file's
	// FileInfo in place of its Stat, as a device failing it would.
	boltSizeStatHook atomic.Pointer[func(path string) (fs.FileInfo, error)] //nolint:gochecknoglobals // a test seam
)

// convertLeftError is the error of a conversion left for a later open to
// resume (see failedLeft): err, then advice saying where the bbolt file and
// the conversion are, and what to do.
type convertLeftError struct {
	err    error
	advice string
}

// Error is err's message, then the advice.
func (e *convertLeftError) Error() string {
	return e.err.Error() + e.advice
}

// Unwrap returns err.
func (e *convertLeftError) Unwrap() error {
	return e.err
}

// isConvertLeft reports whether err is, or wraps, a convertLeftError.
func isConvertLeft(err error) bool {
	left, ok := errors.AsType[*convertLeftError](err)

	return ok && left != nil
}

// boltConversion is one conversion of a bbolt file at dbFile: the name an
// unreadable dbFile's error gives it (see readFileAt), where it builds the
// store, the pre name it keeps the bbolt file under, where the bbolt file is
// now, and whether it resumes one a crash interrupted.
type boltConversion struct {
	dbFile, name, converting, pre, source string
	resumed                               bool
}

// pendingConversion returns the conversion to make at open, or nil if there
// is none: a resumed one if dbFile + ".converting" holds SOURCE, whose other
// files it removes, else one of dbFile if it is a bbolt file. A
// ".converting" without SOURCE, left by a crash before SOURCE was written, is
// removed: it is a directory, as an open refuses anything else there first
// (see refuseLeftoversNotWrs). A SOURCE that is not a regular file is not
// read (see sourceNotRegular). An unreadable dbFile's error names it as name.
func pendingConversion(dbFile, name string) (*boltConversion, error) {
	c := &boltConversion{dbFile: dbFile, name: name, converting: dbFile + storeConvertingSuffix}

	source, err := readFileStart(filepath.Join(c.converting, storeConvertSourceFile), storeConvertSourceMax)

	switch {
	case err == nil:
		return c.resume(string(source))
	case errors.Is(err, errNotRegularFile):
		return nil, c.sourceNotRegular()
	case !errors.Is(err, fs.ErrNotExist):
		return nil, unreadableOr(err, name)
	}

	if err = os.RemoveAll(c.converting); err != nil {
		return nil, err
	}

	isBolt, err := isBoltFile(dbFile, name)
	if err != nil || !isBolt {
		return nil, err
	}

	c.pre = dbFile + storeBoltPreInfix + convertVersion()
	c.source = dbFile

	return c, nil
}

// sourceNotRegular returns ErrDBUnreadable wrapping errNotRegularFile, naming
// c's SOURCE, which is not a regular file, such as a directory, a named pipe
// or a symbolic link, and what to do. No conversion writes anything else
// there, and it is never read, as opening a named pipe to read it would wait
// for a writer, and a link may lead anywhere.
func (c *boltConversion) sourceNotRegular() error {
	return fmt.Errorf("%w %s (%w); an interrupted conversion writes it as a regular file naming the bbolt "+
		"file it kept, so move it away and put that back to resume converting it, or remove %s if %s is the "+
		"database to use; it, %s and %s have been left untouched", ErrDBUnreadable,
		filepath.Join(c.converting, storeConvertSourceFile), errNotRegularFile, c.converting, c.name,
		c.converting, c.name)
}

// resume sets c to resume the interrupted conversion whose SOURCE names name:
// its bbolt file is at dbFile if step 3 did not run, else at name. A name
// longer than storeConvertSourceMax, or not a pre name of dbFile, is
// errBadConvertSource. If the bbolt file is at neither, it returns
// errConvertKeptBoltGone; if it is at name while something is at dbFile,
// errConvertDBFileTaken, as step 3 leaves nothing there and no store built
// could be renamed over it (see checkResumableFromPre). Otherwise it removes
// everything else in c's ".converting", to build afresh.
func (c *boltConversion) resume(name string) (*boltConversion, error) {
	kept := strings.HasPrefix(name, filepath.Base(c.dbFile)+storeBoltPreInfix)
	if !kept || strings.ContainsRune(name, os.PathSeparator) || len(name) > storeConvertSourceMax {
		return nil, fmt.Errorf("%w: %s names %q, not a bbolt file kept beside %s; it, %s and %s are left as "+
			"they are", errBadConvertSource, filepath.Join(c.converting, storeConvertSourceFile), name, c.name,
			c.converting, c.name)
	}

	c.pre = filepath.Join(filepath.Dir(c.dbFile), name)
	c.source = c.pre
	c.resumed = true

	isBolt, err := isBoltFile(c.dbFile, c.name)
	if err != nil {
		return nil, err
	}

	if isBolt {
		c.source = c.dbFile
	} else if err = c.checkResumableFromPre(); err != nil {
		return nil, err
	}

	return c, clearConverting(c.converting)
}

// clearConverting removes every file in dir but SOURCE.
func clearConverting(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}

	for _, entry := range entries {
		if entry.Name() == storeConvertSourceFile {
			continue
		}

		if err = os.RemoveAll(filepath.Join(dir, entry.Name())); err != nil {
			return err
		}
	}

	return nil
}

// isBoltFile reports whether path is a regular file starting with a bbolt
// meta page's magic. An absent path is not. Its errors name path as name.
func isBoltFile(path, name string) (bool, error) {
	info, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) || (err == nil && !info.Mode().IsRegular()) {
		return false, nil
	}

	if err != nil {
		return false, unreadableOr(err, name)
	}

	return hasBoltMagic(path, name)
}

// checkResumableFromPre returns checkKeptBolt's error, or else
// checkDBFileFree's: a conversion whose bbolt file is at its pre name resumes
// only if it is there and nothing is at dbFile.
func (c *boltConversion) checkResumableFromPre() error {
	if err := c.checkKeptBolt(); err != nil {
		return err
	}

	return c.checkDBFileFree()
}

// checkDBFileFree returns errConvertDBFileTaken, naming dbFile, the pre name
// and ".converting", if anything is at dbFile, which step 3 left empty, so
// that the store did not put there.
func (c *boltConversion) checkDBFileFree() error {
	_, err := os.Lstat(c.dbFile)
	if err == nil {
		return fmt.Errorf("%w: %s; the bbolt file is left at %s and the conversion in %s, to resume once "+
			"whatever is at %s is moved away", errConvertDBFileTaken, c.name, c.pre, c.converting, c.name)
	}

	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}

	return err
}

// checkKeptBolt returns errConvertKeptBoltGone, naming what is missing and
// what to do, if nothing is at c's pre name, where the conversion's bbolt
// file must be when it is not at dbFile, and ErrDBUnreadable wrapping
// errConvertKeptBoltNotRegular if something other than a regular file is
// there, which cannot be read as one. Whatever is at dbFile, it is no file
// the conversion wrote, so it is not taken for a corrupt database to restore
// over: the start fails, leaving it, the pre name, ".converting" and SOURCE as
// they are.
func (c *boltConversion) checkKeptBolt() error {
	info, err := os.Lstat(c.pre)

	switch {
	case err == nil && info.Mode().IsRegular():
		return nil
	case err == nil:
		return c.keptBoltNotRegular(info.Mode())
	case !errors.Is(err, fs.ErrNotExist):
		return unreadableOr(err, c.pre)
	}

	return fmt.Errorf("%w: %s names %s, which is not there, and %s is not a bbolt file; put the bbolt file "+
		"back at %s to resume converting it, or remove %s if %s is the database to use; %s, %s and %s are left "+
		"as they are", errConvertKeptBoltGone, filepath.Join(c.converting, storeConvertSourceFile), c.pre,
		c.name, c.pre, c.converting, c.name, c.converting, storeConvertSourceFile, c.name)
}

// keptBoltNotRegular returns ErrDBUnreadable wrapping
// errConvertKeptBoltNotRegular, and EISDIR if mode is a directory's, naming
// c's pre name, which holds a file of mode, and what to do.
func (c *boltConversion) keptBoltNotRegular(mode fs.FileMode) error {
	cause := fmt.Errorf("%w: its mode is %v", errConvertKeptBoltNotRegular, mode.Type())
	if mode.IsDir() {
		cause = fmt.Errorf("%w: %w", errConvertKeptBoltNotRegular, syscall.EISDIR)
	}

	return fmt.Errorf("%w %s (%w); %s names it, so move it away and put the bbolt file back at %s to resume "+
		"converting it; it, %s and %s have been left untouched", ErrDBUnreadable, c.pre, cause,
		filepath.Join(c.converting, storeConvertSourceFile), c.pre, c.converting, c.name)
}

// validate is step 0: it opens the bbolt file read-only, which checks its
// meta pages and refuses a file shorter than they say (see openBoltSource),
// and refuses a malformed or too new schema stamp.
func (c *boltConversion) validate() error {
	version, err := boltSourceSchema(c.source, c.sourceName())
	if err != nil {
		return err
	}

	return checkDBSchemaVersion(c.name, version)
}

// boltSourceSchema returns the schema version of the bbolt file at path,
// opened read-only. An error opening or reading it, or a panic of bbolt's,
// wraps errConvertSourceRead, naming path as name; a memory fault reading it
// is a panic, not a crash (see panicOnSourceFault).
func boltSourceSchema(path, name string) (version uint64, err error) {
	defer panicOnSourceFault()()

	src, err := openBoltSource(path, name)
	if err != nil {
		return 0, err
	}

	defer func() {
		if r := recover(); r != nil {
			err = sourcePanicError(name, r)
		}

		err = errors.Join(err, src.Close())
	}()

	return dbFileSchemaVersion(src)
}

// checkDBSchemaVersion returns errDBSchemaTooNew, naming dbFile, if version is
// newer than currentDBSchemaVersion; otherwise nil.
func checkDBSchemaVersion(dbFile string, version uint64) error {
	if version <= currentDBSchemaVersion {
		return nil
	}

	return fmt.Errorf("%w: %s has schema version %d, this wr supports up to %d; use a newer wr",
		errDBSchemaTooNew, dbFile, version, currentDBSchemaVersion)
}

// failed returns err, a step's error, as the conversion's. One of bbolt's
// reading the bbolt file that boltOpenErrorThatIsNotCorruption does not claim
// means the file is corrupt: the conversion is abandoned (see abandon) and
// the error wraps errStoreCorrupt. A claimed one is returned as that function
// words it. One wrapping errBoltUnconvertible is abandoned too, but the file
// is not corrupt, so the error does not say it is. Any other, such as a write
// error on the new store or a panic of the conversion's own, is returned
// unchanged, for a later open to resume from (see resumable).
func (c *boltConversion) failed(err error) error {
	switch {
	case errors.Is(err, errConvertSourceRead):
		if claimed := boltOpenErrorThatIsNotCorruption(err, c.sourceName()); claimed != nil {
			return claimed
		}

		return c.abandon(err, fmt.Errorf("%w: bbolt database %s: %w", errStoreCorrupt, c.name, err))
	case errors.Is(err, errBoltUnconvertible):
		return c.abandon(err, fmt.Errorf("bbolt database %s, left as it was: %w", c.name, err))
	}

	return err
}

// boltOpenErrorThatIsNotCorruption is openErrorThatIsNotCorruption for an
// error of bbolt's reading the file being converted, which also claims a
// timeout taking the bbolt file's lock: an older wr manager, which does not
// take the store lock, still holds the file, so it is not corrupt; and an
// error of openBoltSource's reading again what bbolt read, whatever its errno
// (see boltReadError).
func boltOpenErrorThatIsNotCorruption(err error, dbFile string) error {
	if errors.Is(err, berrors.ErrTimeout) {
		return fmt.Errorf("%w: %s", ErrDBLocked, dbFile)
	}

	if isBoltReadError(err) {
		return unreadableError(err, dbFile)
	}

	return openErrorThatIsNotCorruption(err, dbFile)
}

// failedLeft is failed for err, an error of step 3 once its rename is done,
// of step 4, or of step 5 before its rename is done, adding to one failed leaves for a later open to resume (see
// resumable) where the bbolt file, at its pre name since step 3, and
// ".converting" are, and what to do: nothing, for the next open to resume it,
// once the reported problem is resolved if it is ErrDBUnreadable, or put the
// bbolt file back at dbFile and remove ".converting" to keep using it. A
// manager start adds that it is to start wr again (see startAdvice). One whose
// refusal says what to do already (see startAdvice), or that a manager start
// advises itself, as errNotStoreOrFile, is returned unchanged, as is
// errConvertDBFileTaken, whose advice to move away what is at dbFile is the
// only way to resume.
func (c *boltConversion) failedLeft(err error) error {
	failure := c.failed(err)
	if failure == nil || !c.resumable(err) || startAdvice(failure) != "" {
		return failure
	}

	if errors.Is(failure, errNotStoreOrFile) || errors.Is(failure, errConvertDBFileTaken) {
		return failure
	}

	once := ""
	if errors.Is(failure, ErrDBUnreadable) {
		once = " once the reported problem is resolved"
	}

	return &convertLeftError{err: failure, advice: fmt.Sprintf("; the bbolt file is kept at %s and the "+
		"conversion in %s, which resumes when the database is next opened%s, or rename %s back to %s and "+
		"remove %s to keep using the bbolt file", c.pre, c.converting, once, c.pre, c.dbFile, c.converting)}
}

// resumable reports whether failed leaves the conversion for a later open to
// resume, not abandoning it: for an error reading the bbolt file, only one
// that boltOpenErrorThatIsNotCorruption claims, and never errBoltUnconvertible.
func (c *boltConversion) resumable(err error) bool {
	switch {
	case errors.Is(err, errConvertSourceRead):
		return boltOpenErrorThatIsNotCorruption(err, c.sourceName()) != nil
	case errors.Is(err, errBoltUnconvertible):
		return false
	}

	return true
}

// sourceName names the bbolt file being converted in an error about reading
// it: dbFile as configured while the file is at dbFile, else its pre name,
// where an error that is not corruption leaves it for the conversion to
// resume.
func (c *boltConversion) sourceName() string {
	if c.source == c.dbFile {
		return c.name
	}

	return c.source
}

// abandon undoes the conversion of a bbolt file that failed for cause: it
// renames the file back to dbFile if step 3 moved it, then removes
// ".converting", so that a crash between the two resumes on the file at
// dbFile, which fails the same way again, and the next open never loops. It
// returns failure, or cause and the error undoing the conversion.
func (c *boltConversion) abandon(cause, failure error) error {
	if err := c.renameBack(); err != nil {
		return errors.Join(cause, err)
	}

	if err := callConvertHook(convertAtRestored); err != nil {
		return err
	}

	if err := os.RemoveAll(c.converting); err != nil {
		return errors.Join(cause, err)
	}

	return failure
}

// callConvertHook returns the error of logConvertHook at at, if it is set.
func callConvertHook(at convertPoint) error {
	if hook := logConvertHook.Load(); hook != nil {
		return (*hook)(at)
	}

	return nil
}

// renameBack renames the bbolt file back to dbFile, durably, if step 3 moved
// it to its pre name. Step 3 left nothing at dbFile, so if something is there
// the store did not put it there: it returns errConvertDBFileTaken (see
// checkDBFileFree), renaming nothing over it. resume has refused that case
// already; this keeps it refused should something appear at dbFile since.
// The check also means storeRename cannot take a missing bbolt file for one
// renamed already, as it would with something at dbFile.
func (c *boltConversion) renameBack() error {
	if c.source != c.pre {
		return nil
	}

	if err := c.checkDBFileFree(); err != nil {
		return err
	}

	if err := storeRename(c.pre, c.dbFile); err != nil {
		return err
	}

	return syncDir(filepath.Dir(c.dbFile))
}

// checkRoom is step 1: a bbolt file still at dbFile is refused if its pre
// name is taken, and the conversion if dbFile's filesystem has less free
// space than the bbolt file's size.
func (c *boltConversion) checkRoom() error {
	if err := c.checkPreFree(); err != nil {
		return err
	}

	return checkFreeSpaceFor(c.source, c.sourceName(), filepath.Dir(c.dbFile), internal.DirOf(c.name))
}

// checkFreeSpaceFor returns errNotEnoughSpace, naming the bytes needed and
// available, if dir's filesystem has less free space than the size of the
// bbolt file at boltFile, which a store built from it may take. The error
// calls the file name and dir configuredDir, the directory of dbFile as
// configured, adding dir when that, made absolute as absDBFile makes it, is
// not dir, as when dbFile is a link leading elsewhere. A failure to
// find the file's size or to measure the free space is ErrDBUnreadable naming
// name and saying which failed, never damage, as the file is left untouched.
func checkFreeSpaceFor(boltFile, name, dir, configuredDir string) error {
	stat := os.Stat
	if hook := boltSizeStatHook.Load(); hook != nil {
		stat = *hook
	}

	info, err := stat(boltFile)
	if err != nil {
		if pathErr, ok := errors.AsType[*fs.PathError](err); ok {
			err = pathErr.Err // its path is boltFile, which may be a download or a link's target, not name
		}

		return unreadableError(fmt.Errorf("finding its size: %w", err), name)
	}

	where := configuredDir
	if !sameAbsPath(configuredDir, dir) {
		where += " (on " + dir + ")"
	}

	free, err := freeSpace(dir)
	if err != nil {
		return unreadableError(fmt.Errorf("measuring free space in %s: %w", where, err), name)
	}

	if need := uint64(info.Size()); free < need { //nolint:gosec // a file size
		return fmt.Errorf("%w: converting %s needs %d bytes free in %s, which has %d", errNotEnoughSpace,
			name, need, where, free)
	}

	return nil
}

// renameIntoPlace makes ".converting" durable and renames it to dbFile. Step
// 3 left nothing at dbFile, so a rename failing with something there, as an
// older wr manager makes a new database while the store is built, returns
// checkDBFileFree's errConvertDBFileTaken in place of the rename's error. The
// next open refuses too until it is moved away: with the resumed
// errBoltPreExists when it is a bbolt file, with errConvertDBFileTaken
// otherwise.
func (c *boltConversion) renameIntoPlace() error {
	if err := syncDir(c.converting); err != nil {
		return err
	}

	if err := callConvertHook(convertAtPublishing); err != nil {
		return err
	}

	err := storeRename(c.converting, c.dbFile)
	if err == nil {
		return nil
	}

	if taken := c.checkDBFileFree(); errors.Is(taken, errConvertDBFileTaken) {
		return taken
	}

	return err
}

// panicOnSourceFault makes a memory fault of the calling goroutine a panic,
// not a crash, until the function it returns is called, which restores what
// it was: bbolt maps the file it reads, so a page that cannot be read into
// memory, as when the device fails with EIO, faults, and a fault is otherwise
// a fatal error no recover catches. Its panic is turned into an error by
// sourceFaultError. It applies to the calling goroutine only, so the source
// must be read only on it.
func panicOnSourceFault() (restore func()) {
	old := debug.SetPanicOnFault(true)

	return func() { debug.SetPanicOnFault(old) }
}

// openBoltFile is openBoltSource's open of the file, before its length is
// checked.
func openBoltFile(path, name string) (src *bolt.DB, err error) {
	defer func() {
		if r := recover(); r != nil {
			src, err = nil, sourcePanicError(name, r)
		}
	}()

	src, err = openBoltReadOnly(path)
	if errors.Is(err, berrors.ErrInvalid) {
		if errr := rereadBoltPageSize(path); errr != nil {
			return nil, fmt.Errorf("%w: %w", errConvertSourceRead, errr)
		}

		src, err = openBoltReadOnly(path)
	}

	if err != nil {
		return nil, fmt.Errorf("%w: %s: %w", errConvertSourceRead, name, err)
	}

	return src, nil
}

// sourcePanicError returns r, a panic recovered opening or reading the bbolt
// file being converted, as an error wrapping errConvertSourceRead, naming it
// as name: a read error for a memory fault (see sourceFaultError), else
// bbolt's panic.
func sourcePanicError(name string, r any) error {
	if err := sourceFaultError(r); err != nil {
		return err
	}

	return fmt.Errorf("%w: %s: %v", errConvertSourceRead, name, r)
}

// sourceFaultError returns r, a recovered panic, as an error wrapping
// errConvertSourceRead and errBoltPageFault if it is a memory fault (see
// panicOnSourceFault), which carries the address that faulted; else nil.
//
// The fault is a read error, a *boltReadError, not evidence of damage (spec
// E1, amended 2026-12-09): checkBoltLength has found the file to hold every
// page its meta says it has, so a fault is a page it holds that could not be
// read, as when paging it in fails with EIO over NFS. Should the file have
// been cut short since, the next start's step 0 finds it corrupt.
func sourceFaultError(r any) error {
	fault, ok := r.(memoryFault)
	if !ok {
		return nil
	}

	return sourceReadError(&boltReadError{what: fmt.Sprintf("memory fault at %#x", fault.Addr()),
		err: errBoltPageFault})
}

// openBoltReadOnly opens the bbolt file at path read-only, waiting up to
// managerDBOpenTimeout for its lock.
func openBoltReadOnly(path string) (*bolt.DB, error) {
	return bolt.Open(path, dbFilePermission,
		&bolt.Options{ReadOnly: true, Timeout: managerDBOpenTimeout, FreelistType: bolt.FreelistMapType})
}

// rereadBoltPageSize makes the reads of the file at path that bbolt v1.4's
// getPageSize makes, returning the first error other than the file ending, as
// a *boltReadError: boltPageSizeReadBytes at its start, then its size, then as
// many at each page size it tries for the second meta page, up to
// boltMaxPageSize, that starts more than boltMinPageSize before the end.
func rereadBoltPageSize(path string) (err error) {
	f, err := os.Open(path)
	if err != nil {
		return newBoltReadError("open", err)
	}

	defer func() {
		if errc := f.Close(); errc != nil && err == nil {
			err = newBoltReadError("close", errc)
		}
	}()

	if err = readBoltPageAt(f, 0); err != nil {
		return err
	}

	return readBoltSecondMetaPlaces(f)
}

// newBoltReadError returns err, of what, as a *boltReadError, without the
// path an *fs.PathError names.
func newBoltReadError(what string, err error) *boltReadError {
	if pe, ok := errors.AsType[*fs.PathError](err); ok {
		err = pe.Err
	}

	return &boltReadError{what: what, err: err}
}

// readBoltPageAt reads boltPageSizeReadBytes of f at off, as bbolt does
// looking for a meta page, returning the read's error, as a *boltReadError,
// unless it is the file ending.
func readBoltPageAt(f *os.File, off int64) error {
	readAt := f.ReadAt
	if hook := boltSourceReadHook.Load(); hook != nil {
		readAt = *hook
	}

	_, err := readAt(make([]byte, boltPageSizeReadBytes), off)
	if err == nil || errors.Is(err, io.EOF) {
		return nil
	}

	return newBoltReadError("read at offset "+strconv.FormatInt(off, 10), err)
}

// readBoltSecondMetaPlaces is rereadBoltPageSize's reads of f after its
// first: its size, then each place bbolt looks for its second meta page.
func readBoltSecondMetaPlaces(f *os.File) error {
	stat := f.Stat
	if hook := boltSourceStatHook.Load(); hook != nil {
		stat = *hook
	}

	info, err := stat()
	if err != nil {
		return newBoltReadError("stat", err)
	}

	for off := int64(boltMinPageSize); off <= boltMaxPageSize && off < info.Size()-boltMinPageSize; off <<= 1 {
		if err = readBoltPageAt(f, off); err != nil {
			return err
		}
	}

	return nil
}

// checkBoltLength returns an error wrapping errConvertSourceRead and
// errBoltTruncated, naming path as name, if the file at path, opened as src,
// is shorter than its meta's high-water mark, the end of the pages it says it
// has: corrupt, as no commit leaves it so. A failing stat is a read error, a
// *boltReadError.
func checkBoltLength(src *bolt.DB, path, name string) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = sourcePanicError(name, r)
		}
	}()

	var highWater int64

	if err = src.View(func(tx *bolt.Tx) error {
		highWater = tx.Size()

		return nil
	}); err != nil {
		return fmt.Errorf("%w: %s: %w", errConvertSourceRead, name, err)
	}

	info, err := os.Stat(path)
	if err != nil {
		return sourceReadError(newBoltReadError("stat", err))
	}

	if info.Size() < highWater {
		return fmt.Errorf("%w: %s: %w: it is %d bytes, its meta says %d", errConvertSourceRead, name,
			errBoltTruncated, info.Size(), highWater)
	}

	return nil
}

// convertFolded is the folded position of a converted store's history
// segments and its checkpoint's histFrom: the start of wal file
// convertWalFrom, as the store holds no wal record yet.
func convertFolded() historyPos {
	return historyPos{file: convertWalFrom}
}

// boltReadError is an error of rereadBoltPageSize's: what failed, the open,
// the size or a read at an offset, and its cause, naming no path, as the
// caller names the file.
type boltReadError struct {
	what string
	err  error
}

// Error says what failed and why.
func (e *boltReadError) Error() string {
	return e.what + ": " + e.err.Error()
}

// Unwrap returns the cause, such as an errno.
func (e *boltReadError) Unwrap() error {
	return e.err
}

// isBoltReadError reports whether err wraps a *boltReadError.
func isBoltReadError(err error) bool {
	e, ok := errors.AsType[*boltReadError](err)

	return ok && e != nil
}

// memoryFault is the runtime's panic value for a memory fault under
// debug.SetPanicOnFault: an error with the address that faulted.
type memoryFault interface {
	error
	Addr() uintptr
}

// decodeSource decodes encoded, read from the bbolt file being converted,
// into v with ch. The codec recovers a panic as its error, so a memory fault
// reading encoded is panicked again, for the read to recover as a read error
// (see sourceFaultError), not taken for a record that cannot be decoded.
func decodeSource(encoded []byte, ch codec.Handle, v any) error {
	err := codec.NewDecoderBytes(encoded, ch).Decode(v)
	if fault, ok := errors.AsType[memoryFault](err); ok {
		panic(fault)
	}

	return err
}

// countJobs returns how many values, not nested buckets, tx's jobslive and
// jobscomplete hold. It also walks jobrunstate, counting nothing, so that
// every bucket eachSourceLiveJob walks has been read through eachSource first.
//
// It reports how many it has counted as the phase's progress, as converting
// does: on a large file read cold, counting is most of the conversion's time
// (5m47s of 7m03s for 3,000,000 jobs on NFS), which would otherwise show an
// operator nothing.
func (b *storeBuild) countJobs(tx *bolt.Tx) (int, error) {
	n := 0

	for _, name := range [][]byte{bucketJobsLive, bucketJobsComplete, bucketJobRunState} {
		err := eachSource(tx, name, func(_, v []byte) error {
			return b.countJob(name, v, &n)
		})
		if err != nil {
			return 0, err
		}
	}

	return n, nil
}

// countJob is countJobs of v, a value of tx's bucket name: a job, counted in
// *n, and in b.completes if it is complete, unless it is a nested bucket's
// (nil) or of jobrunstate.
func (b *storeBuild) countJob(name, v []byte, n *int) error {
	if v == nil || bytes.Equal(name, bucketJobRunState) {
		return nil
	}

	*n++

	if bytes.Equal(name, bucketJobsComplete) {
		b.completes++
	}

	b.jobCounted(*n)

	return callConvertHook(convertAtCounted)
}

// jobCounted reports n, how many jobs countJobs has counted, when progress is
// due.
func (b *storeBuild) jobCounted(n int) {
	if b.upgrade.progressDue(n) {
		b.upgrade.writeProgress(internal.DBUpgradeConvertState,
			fmt.Sprintf("counting the jobs to convert (%d counted)", n), n)
	}
}

// segment returns the segment being written, starting the next if there is
// none.
func (b *storeBuild) segment() (*histSegmentWriter, error) {
	if b.seg != nil {
		return b.seg, nil
	}

	w, err := createHistSegment(b.dir, b.segN+1, b.ch)
	if err != nil {
		return nil, err
	}

	w.prior = b.prior
	b.seg = w
	b.segN++

	return w, nil
}

// added counts one more thing added to the segment being written, sealing it
// once it is full, else committing it every foldChunkRecords, as a fold
// commits a chunk, so that what a commit holds in memory until it is written
// stays small.
func (b *storeBuild) added() error {
	b.uncommitted++

	switch {
	case b.seg.full():
		return b.sealSegment()
	case b.uncommitted >= foldChunkRecords:
		b.uncommitted = 0

		return b.seg.commit(convertFolded())
	}

	return nil
}

// sealSegment seals the segment being written as covering convertFolded. The
// build's last is the one convertRepGroups notes rep groups and end times in,
// which it starts if the last record filled the one before (so then it holds
// no record), and which is the build's only segment if there was nothing else
// to convert, so that recovery reads its folded position from it.
func (b *storeBuild) sealSegment() error {
	if err := b.seg.seal(convertFolded()); err != nil {
		return err
	}

	if b.prior == nil {
		b.prior = newHistIndex(b.dir)
	}

	prior, _, err := b.prior.withSegment(b.seg.n)
	if err != nil {
		return err
	}

	b.prior, b.seg, b.uncommitted = prior, nil, 0

	return nil
}

// convertLookups converts each entry of tx's repgroupToKey, in its order, so
// rep group by rep group, as an rglookup, followed by its key's completed job
// if it has one that no rglookup before converted. An entry whose job key is
// not a job's is skipped, as the bbolt store finds no job of it.
func (b *storeBuild) convertLookups(tx *bolt.Tx) error {
	complete, err := sourceBucket(tx, bucketJobsComplete)
	if err != nil {
		return err
	}

	return eachSource(tx, bucketRTK, func(entry, _ []byte) error {
		return b.convertLookupEntry(complete, entry)
	})
}

// convertLookupEntry is convertLookups of entry, a repgroupToKey key, whose
// key's complete record is in complete, jobscomplete.
func (b *storeBuild) convertLookupEntry(complete *bolt.Bucket, entry []byte) error {
	jobKey := lookupEntryJobKey(entry)

	k, err := parseLogKey(string(jobKey))
	if err != nil {
		return nil //nolint:nilerr // skipped, as the bbolt store finds no job of it
	}

	if err = b.convertLookup(string(entry[:len(entry)-len(jobKey)-len(dbDelimiter)]), k); err != nil {
		return err
	}

	if _, done := b.looked[k]; done {
		return nil
	}

	b.looked[k] = struct{}{}

	v, err := sourceGet(complete, jobKey)
	if err != nil || v == nil {
		return err
	}

	return b.convertComplete(k, v)
}

func lookupEntryJobKey(lookupKey []byte) []byte {
	idx := bytes.LastIndex(lookupKey, []byte(dbDelimiter))
	if idx == -1 {
		return nil
	}

	jobKeyStart := idx + len(dbDelimiter)
	if jobKeyStart >= len(lookupKey) {
		return nil
	}

	return lookupKey[jobKeyStart:]
}

// convertLookup adds an rglookup of k under repGroup to the segments.
func (b *storeBuild) convertLookup(repGroup string, k logKey) error {
	b.lookedGroups[repGroup] = struct{}{}

	w, err := b.segment()
	if err != nil {
		return err
	}

	if err = w.addLookup(repGroup, k, b.nextSeq()); err != nil {
		return err
	}

	return b.added()
}

// convertComplete adds the completed job of k, whose jobscomplete record is v,
// to the segments, without its StdOutC and StdErrC (which wr before v0.37.3
// kept, and which every schema drops), and without reverse dep group postings
// of its Dependencies, which convertReverseDeps adds from reverseDepgroupToKey.
func (b *storeBuild) convertComplete(k logKey, v []byte) error {
	job, err := decodeStoredJob(v, b.ch)
	if err != nil {
		return fmt.Errorf("%w: %s record of %q cannot be decoded: %w", errBoltUnconvertible, bucketJobsComplete,
			k.String(), err)
	}

	job.StdOutC, job.StdErrC = nil, nil

	w, err := b.segment()
	if err != nil {
		return err
	}

	if err = w.addConvertedCompletion(&historyFolded{key: k, seq: b.nextSeq(), job: job}); err != nil {
		return err
	}

	b.converted++

	if err = b.added(); err != nil {
		return err
	}

	return b.jobDone()
}

// decodeStoredJob decodes, with the codec handle ch, a Job a bbolt store
// encoded in one of its job records, as a conversion reads them, checking its
// Dependencies and Behaviours and dropping cleanups it cannot do.
func decodeStoredJob(encoded []byte, ch codec.Handle) (*Job, error) {
	job := &Job{}

	if err := decodeSource(encoded, ch, job); err != nil {
		return nil, err
	}

	if err := checkStoredElements(job.Dependencies, job.Behaviours); err != nil {
		return nil, err
	}

	job.dropImpossibleCleanups()

	return job, nil
}

// convertUnlooked converts each completed job of tx's jobscomplete that
// convertLookups did not, as no rglookup names its key, in key order. It reads
// jobscomplete only if there is one, as every job wr adds has an rglookup.
func (b *storeBuild) convertUnlooked(tx *bolt.Tx) error {
	if b.converted == b.completes {
		return nil
	}

	return eachSource(tx, bucketJobsComplete, func(key, v []byte) error {
		if v == nil {
			return nil
		}

		k, err := parseLogKey(string(key))
		if err != nil {
			return unconvertibleError(fmt.Errorf("%s key: %w", bucketJobsComplete, err))
		}

		if _, done := b.looked[k]; done {
			return nil
		}

		return b.convertComplete(k, v)
	})
}

// convertReverseDeps adds each posting of tx's reverseDepgroupToKey to the
// segments, as a removed live job's are (see histSegmentWriter.addRemovedDeps):
// the bbolt store keeps a posting from a job's add until a modify of it, live
// or complete, and the segments keep one until a later modify too, whose seq
// is above every converted record's. A posting is no record, so it takes no
// seq. One whose key is not a job's is skipped, as the bbolt store finds no
// job of it.
func (b *storeBuild) convertReverseDeps(tx *bolt.Tx) error {
	return eachSource(tx, bucketRDTK, func(posting, _ []byte) error {
		jobKey := lookupEntryJobKey(posting)

		k, err := parseLogKey(string(jobKey))
		if err != nil {
			return nil //nolint:nilerr // skipped, as the bbolt store finds no job of it
		}

		w, err := b.segment()
		if err != nil {
			return err
		}

		w.addRemovedDeps(k, 0, []string{string(posting[:len(posting)-len(jobKey)-len(dbDelimiter)])})

		return b.added()
	})
}

// convertSamples adds each learned-requirement sample of tx's jobRAM, jobDisk
// and jobSecs buckets to the segments. Each is keyed by its req group and its
// value (see reqStatKey), which it holds as a decimal string; one whose key or
// value is not so is skipped, as no load of its req group could read it.
func (b *storeBuild) convertSamples(tx *bolt.Tx) error {
	for kind, bucket := range histSampleBuckets {
		err := eachSource(tx, bucket, func(key, v []byte) error {
			return b.convertSample(histSampleKind(kind), key, v) //nolint:gosec // kinds fit
		})
		if err != nil {
			return err
		}
	}

	return nil
}

// convertSample is convertSamples of the sample of kind keyed key, holding v.
func (b *storeBuild) convertSample(kind histSampleKind, key, v []byte) error {
	value, err := strconv.Atoi(string(v))
	cut := len(key) - reqStatValueDigits - len(dbDelimiter)

	if err != nil || cut < 0 || !bytes.Equal(key[cut:cut+len(dbDelimiter)], []byte(dbDelimiter)) {
		return nil //nolint:nilerr // skipped: not a sample
	}

	w, err := b.segment()
	if err != nil {
		return err
	}

	w.addSamples(histSample{kind: kind, reqGroup: string(key[:cut]), value: value})

	return b.added()
}

// convertRepGroups notes, in the segment being written, each rep group of tx's
// repgroups that no rglookup names, so that retrieveRepGroups gives every rep
// group ever added, as the bbolt store's does, and each rep group's latest end
// time in repgroupEndTime, which can be later than any of its completed jobs
// hold, when a job completed under it and then again under another.
func (b *storeBuild) convertRepGroups(tx *bolt.Tx) error {
	w, err := b.segment()
	if err != nil {
		return err
	}

	err = eachSource(tx, bucketRGs, func(name, _ []byte) error {
		if _, looked := b.lookedGroups[string(name)]; !looked {
			w.noteFooter(func(f *histFooterBuilder) { f.noteRepGroup(string(name)) })
		}

		return nil
	})
	if err != nil {
		return err
	}

	return eachSource(tx, bucketRGEndTime, func(name, v []byte) error {
		if len(v) == rgEndTimeBytes {
			w.noteFooter(func(f *histFooterBuilder) {
				f.noteGroupEnd(string(name), int64(binary.BigEndian.Uint64(v))) //nolint:gosec // a unix time
			})
		}

		return nil
	})
}

// eachSourceLiveJob calls fn with each job in live, the live bucket of tx, and
// its key, in key order, overlaid with its run-state record if it has one
// written over exactly its live record, until fn or a decode returns an error.
// A stale run-state record, or one whose body fails to decode, is not applied,
// the live record being the durable fallback, as a bbolt manager's recovery
// did.
func eachSourceLiveJob(tx *bolt.Tx, live *bolt.Bucket, ch codec.Handle, fn func(key []byte, job *Job) error) error {
	runStates := newSourceRunStates(tx)

	return live.ForEach(func(key, encoded []byte) error {
		if encoded == nil {
			return nil
		}

		job, err := decodeStoredJob(encoded, ch)
		if err != nil {
			return fmt.Errorf("live job %q: %w", key, err)
		}

		overlaySourceRunState(job, encoded, runStates.recordFor(key), ch)

		return fn(key, job)
	})
}

// sourceRunStates steps through the run-state bucket of the bbolt file being
// converted in key order alongside a walk of its live bucket, so each live
// job's run-state record is read without a Get per job. A file without the
// bucket walks as empty.
type sourceRunStates struct {
	cursor *bolt.Cursor
	key    []byte
	value  []byte
}

// newSourceRunStates returns a sourceRunStates positioned at the first
// run-state record in tx.
func newSourceRunStates(tx *bolt.Tx) *sourceRunStates {
	w := &sourceRunStates{}

	if bucket := tx.Bucket(bucketJobRunState); bucket != nil {
		w.cursor = bucket.Cursor()
		w.key, w.value = w.cursor.First()
	}

	return w
}

// recordFor returns liveKey's run-state record, or nil if it has none. Calls
// must be in ascending liveKey order.
func (w *sourceRunStates) recordFor(liveKey []byte) []byte {
	for w.key != nil && bytes.Compare(w.key, liveKey) < 0 {
		w.key, w.value = w.cursor.Next()
	}

	if w.key == nil || !bytes.Equal(w.key, liveKey) {
		return nil
	}

	value := w.value
	w.key, w.value = w.cursor.Next()

	return value
}

// freeSpace returns how many bytes are free to this process on dir's
// filesystem.
func freeSpace(dir string) (uint64, error) {
	if hook := storeFreeSpaceHook.Load(); hook != nil {
		return (*hook)(dir)
	}

	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		return 0, err
	}

	return uint64(st.Bavail) * uint64(st.Bsize), nil //nolint:gosec,unconvert // types vary by platform
}

// checkPreFree returns errBoltPreExists, naming the pre name and what to move
// aside, if the bbolt file is still at dbFile and its pre name is taken: what
// is at the pre name, which may be an older copy of the database; or, if the
// conversion is resumed, whichever of that and dbFile is not the database to
// use, as either may be: one was written since the conversion was
// interrupted, which is the one at dbFile if step 3 ran.
func (c *boltConversion) checkPreFree() error {
	if c.source != c.dbFile {
		return nil
	}

	_, err := os.Lstat(c.pre)

	switch {
	case err == nil && c.resumed:
		return fmt.Errorf("%w: %s; %s names it as where this interrupted conversion keeps the bbolt file, but "+
			"%s is a bbolt file, and one of the two was written since the conversion was interrupted, so move "+
			"aside whichever is not the database to use", errBoltPreExists, c.pre,
			filepath.Join(c.converting, storeConvertSourceFile), c.dbFile)
	case err == nil:
		return fmt.Errorf("%w: %s; it may be an older copy of the database, so move it aside", errBoltPreExists,
			c.pre)
	case errors.Is(err, fs.ErrNotExist):
		return nil
	}

	return err
}

// begin is step 2: it creates ".converting" holding SOURCE, which names the
// pre name, durably. A resumed conversion has it already.
func (c *boltConversion) begin() error {
	if c.resumed {
		return nil
	}

	if err := os.Mkdir(c.converting, logStoreDirPerm); err != nil {
		return err
	}

	if err := callConvertHook(convertAtCreating); err != nil {
		return err
	}

	err := writeFileDurably(filepath.Join(c.converting, storeConvertSourceFile), []byte(filepath.Base(c.pre)))
	if err == nil {
		err = syncDir(filepath.Dir(c.dbFile))
	}

	if err != nil {
		return err
	}

	return callConvertHook(convertAtCreated)
}

// setAside is step 3: it renames a bbolt file still at dbFile to its pre
// name, durably. An error once the rename is done is advised as step 4's (see
// failedLeft), as the bbolt file is then kept at its pre name.
func (c *boltConversion) setAside() error {
	if c.source != c.dbFile {
		return nil
	}

	if err := storeRename(c.dbFile, c.pre); err != nil {
		return err
	}

	c.source = c.pre

	if err := syncDir(filepath.Dir(c.dbFile)); err != nil {
		return c.failedLeft(err)
	}

	return c.failedLeft(callConvertHook(convertAtRenamed))
}

// publish is step 5: it makes ".converting" durable, renames it to dbFile,
// durably, then deletes SOURCE from it, which recovery deletes if a crash
// leaves it. An error before the rename is done is advised as step 4's (see
// failedLeft), unless something was put at dbFile (see renameIntoPlace).
func (c *boltConversion) publish() error {
	if err := c.failedLeft(c.renameIntoPlace()); err != nil {
		return err
	}

	if err := syncDir(filepath.Dir(c.dbFile)); err != nil {
		return err
	}

	if err := callConvertHook(convertAtPublished); err != nil {
		return err
	}

	return removeConvertSource(c.dbFile)
}

// removeConvertSource deletes SOURCE from the store directory dir, if it is
// there as a regular file (spec "Recovery", step 1). Anything else of that
// name, such as a directory, no store writes, so it is left, and fails the
// store's open (see refuseStoreNamesTaken).
func removeConvertSource(dir string) error {
	path := filepath.Join(dir, storeConvertSourceFile)

	info, err := os.Lstat(path)

	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return err
	case !info.Mode().IsRegular():
		return nil
	}

	return os.Remove(path)
}

// convertBoltDB converts the bbolt file at dbFile into a store at dbFile,
// keeping the bbolt file at its pre name, or resumes a conversion a crash
// interrupted (spec E1). It does nothing if dbFile is not a bbolt file and no
// conversion was interrupted. A corrupt bbolt file is put back at dbFile, and
// the error wraps errStoreCorrupt. An unreadable dbFile's error names it as
// name.
func convertBoltDB(ctx context.Context, dbFile, name string, upgrade *dbUpgradeReporter) error {
	c, err := pendingConversion(dbFile, name)
	if err != nil || c == nil {
		return err
	}

	if err = c.validate(); err != nil {
		return c.failed(err)
	}

	steps := []func() error{
		c.checkRoom,
		c.begin,
		c.setAside,
		func() error {
			return c.failedLeft(buildStoreFromBolt(ctx, c.source, c.sourceName(), c.converting, upgrade))
		},
		func() error { return callConvertHook(convertAtBuilt) },
		c.publish,
	}

	for _, step := range steps {
		if err = step(); err != nil {
			return err
		}
	}

	return nil
}

// buildStoreFromBolt is step 4: it reads boltFile read-only and writes a
// store into the empty directory dir: its VERSION, sealed history segments of
// the bbolt history buckets, a checkpoint of the live jobs, overlaid with their
// run-state records, their std, and the envs, limits and dep groups, and the
// first wal file, holding only its header.
// Its records take seqs 1, 2, ..., history first, so the store's first open
// starts its counter above them and a live job's records outrank its
// completion. An error or panic of bbolt's reading boltFile wraps
// errConvertSourceRead, and a record bbolt reads that the build cannot
// errBoltUnconvertible; any other error is the build's own, such as
// errConvertPanicked for a panic of its own reading boltFile. A memory fault
// reading boltFile is a panic, not a crash (see panicOnSourceFault), and its
// error wraps errConvertSourceRead and errBoltPageFault. Its errors name
// boltFile as name.
func buildStoreFromBolt(ctx context.Context, boltFile, name, dir string, upgrade *dbUpgradeReporter) (err error) {
	defer panicOnSourceFault()()

	src, err := openBoltSource(boltFile, name)
	if err != nil {
		return err
	}

	defer func() { err = errors.Join(err, src.Close()) }()

	if err = os.MkdirAll(dir, logStoreDirPerm); err != nil {
		return err
	}

	if err = writeStoreVersion(dir); err != nil {
		return err
	}

	b, err := newStoreBuild(ctx, dir, upgrade)
	if err != nil {
		return err
	}

	err = errors.Join(b.read(src), b.close())
	if err != nil {
		return err
	}

	return startConvertedWAL(dir)
}

// openBoltSource opens the bbolt file at path read-only, so the open writes
// nothing. An error, or a panic of bbolt's, wraps errConvertSourceRead, naming
// path as name: dbFile as configured, when path is the target of a link at it.
//
// bbolt drops an error reading the file for its page size and returns
// ErrInvalid, as for a damaged file, but a read error is no evidence of
// damage. So for ErrInvalid the reads are made again (see
// rereadBoltPageSize): the error of one that fails, whatever its errno, is
// returned in its place as a *boltReadError, for the caller to word as
// ErrDBUnreadable naming the file as it knows it (see unreadableError). If
// they all succeed, the file is opened again, as a failure that has passed
// (a read that failed and now succeeds) is not damage either: only
// ErrInvalid from both opens, with the reads succeeding between them, is.
//
// A file shorter than its meta's high-water mark is refused (see
// checkBoltLength), as bbolt maps the file and would read the pages past its
// end, which faults.
func openBoltSource(path, name string) (*bolt.DB, error) {
	src, err := openBoltFile(path, name)
	if err != nil {
		return nil, err
	}

	if err = checkBoltLength(src, path, name); err != nil {
		return nil, errors.Join(err, src.Close())
	}

	return src, nil
}

// newStoreBuild opens the checkpoint in dir for writing. Something other than
// a regular file at its name is errStoreNameTaken, and left (see
// openStoreFile).
func newStoreBuild(ctx context.Context, dir string, upgrade *dbUpgradeReporter) (*storeBuild, error) {
	b := &storeBuild{ctx: ctx, upgrade: upgrade, ch: new(codec.BincHandle), dir: dir,
		looked: make(map[logKey]struct{}), lookedGroups: make(map[string]struct{}),
		header: checkpointHeader{walFrom: convertWalFrom, histFrom: convertFolded()}}

	ckpt, err := openStoreFile(checkpointPath(dir, convertWalFrom), os.O_WRONLY|os.O_CREATE|os.O_TRUNC,
		errStoreNameTaken)
	if err != nil {
		return nil, err
	}

	b.ckpt = ckpt
	b.cw = &checkpointWriter{w: bufio.NewWriter(b.ckpt), codec: wal.CodecZstd, refFile: convertWalFrom | checkpointRefFlag}

	if err = b.cw.frame(b.header.append(nil)); err != nil {
		return nil, errors.Join(err, b.close())
	}

	return b, nil
}

// startConvertedWAL writes the header of the converted store's wal file
// convertWalFrom, which recovery requires as its checkpoint's cut, durably,
// and nothing else.
func startConvertedWAL(dir string) error {
	w, err := wal.NewWriter(dir, convertWalFrom, walSegmentSize, func(error) {})
	if err != nil {
		return err
	}

	return w.Close()
}

// storeBuild is buildStoreFromBolt's writing of a store: the history segments,
// each sealed at histSegmentBytes of records, and the checkpoint.
//
// Completed jobs go into the segments by rep group, in repgroupToKey's order
// (see convertLookups), so that a query of one rep group reads few blocks and
// facets frames, as it would of history the folder wrote as the rep group's
// jobs completed together; in jobscomplete's key order every rep group of more
// than a few thousand jobs would span every block. It reads each completed
// job's record through a Get, which a store whose jobscomplete is not in the
// page cache pays for with a random read; counting the jobs first has read
// every record once (see countJobs).
type storeBuild struct {
	ctx     context.Context //nolint:containedctx // the build's, checked between jobs
	upgrade *dbUpgradeReporter
	ch      codec.Handle
	dir     string

	// seg is the segment being written, nil before the first and after each
	// seal; segN is the number of the last one started; uncommitted counts
	// what was added to seg since its last commit.
	seg         *histSegmentWriter
	segN        uint32
	uncommitted int

	// prior is the index of the segments sealed so far, nil before the
	// first, against which each segment's commits derive their count deltas
	// and attributions (see histFoldDelta.derive).
	prior *histIndex

	// looked holds the key of each rglookup converted, whose completed job,
	// if it has one, is converted with its first; lookedGroups their rep
	// groups. completes is how many completed jobs countJobs counted and
	// converted how many have been converted.
	looked               map[logKey]struct{}
	lookedGroups         map[string]struct{}
	completes, converted int

	ckpt   *os.File
	cw     *checkpointWriter
	header checkpointHeader
	seq    uint64

	processed, total int
}

// close closes the checkpoint, and the file of a segment left unsealed by a
// failed build, which the next start removes with the rest of ".converting".
func (b *storeBuild) close() error {
	if b.seg != nil {
		_ = b.seg.f.Close() // a failed commit or seal may have closed it already
	}

	return b.ckpt.Close()
}

// read reads src in one transaction, writing the history segments then the
// checkpoint, after starting the conversion's phase, as counting the jobs
// first takes most of a large conversion's time.
//
// bbolt reads src through sourceBucket, eachSource and sourceGet, which turn
// a panic of bbolt's into an error wrapping errConvertSourceRead. The
// exception is eachSourceLiveJob, called by addLiveJobs, which walks jobslive
// and jobrunstate unguarded; countJobs walks both through eachSource first, in
// the same transaction, so a damaged page in either is found there. A memory
// fault, wherever src's mapped pages are read, is a read error of src (see
// sourceFaultError). Any other panic is the build's own, and read returns it
// wrapping errConvertPanicked.
func (b *storeBuild) read(src *bolt.DB) (err error) {
	defer b.recoverPanic(&err)

	b.upgrade.startPhase(internal.DBUpgradeConvertState, "counting the jobs to convert")

	tx, err := src.Begin(false)
	if err != nil {
		return sourceReadError(err)
	}

	defer func() { err = errors.Join(err, tx.Rollback()) }()

	if err = callConvertHook(convertAtCounting); err != nil {
		return err
	}

	if b.total, err = b.countJobs(tx); err != nil {
		return err
	}

	b.upgrade.setPhaseTotal(b.progressDetail(), b.total)

	if err = b.write(tx); err != nil {
		return err
	}

	b.upgrade.completePhase(internal.DBUpgradeConvertState, b.progressDetail(), b.processed)

	return nil
}

// sourceReadError wraps err, an error of bbolt's reading the bbolt file being
// converted, in errConvertSourceRead.
func sourceReadError(err error) error {
	return fmt.Errorf("%w: %w", errConvertSourceRead, err)
}

// recoverPanic, deferred by read, sets *err to a panic of the build's own,
// wrapping errConvertPanicked, and logs the stack it panicked on; or, for a
// memory fault, which reading the source's mapped pages makes wherever they
// are read, to a read error of the source (see sourceFaultError).
func (b *storeBuild) recoverPanic(err *error) {
	if r := recover(); r != nil {
		if *err = sourceFaultError(r); *err != nil {
			return
		}

		clog.Warn(b.ctx, "the database conversion panicked", "panic", r, "stack", string(debug.Stack()))

		*err = fmt.Errorf("%w: %v", errConvertPanicked, r)
	}
}

// write writes the history segments then the checkpoint from tx.
func (b *storeBuild) write(tx *bolt.Tx) error {
	steps := []func() error{
		func() error { return b.convertLookups(tx) },
		func() error { return b.convertUnlooked(tx) },
		func() error { return b.convertReverseDeps(tx) },
		func() error { return b.convertSamples(tx) },
		func() error { return b.convertRepGroups(tx) },
		b.sealSegment,
		func() error { return b.addLiveJobs(tx) },
		func() error { return b.addUnreferenced(tx) },
		b.writeCheckpoint,
	}

	for _, step := range steps {
		if err := step(); err != nil {
			return err
		}
	}

	return nil
}

// progressDetail is the conversion's status detail.
func (b *storeBuild) progressDetail() string {
	return fmt.Sprintf("converting database (%d of %d jobs processed)", b.processed, b.total)
}

// jobDone counts a job converted, reporting progress when due, and stops the
// build if its context is done.
func (b *storeBuild) jobDone() error {
	b.processed++

	if b.upgrade.progressDue(b.processed) {
		b.upgrade.writeProgress(internal.DBUpgradeConvertState, b.progressDetail(), b.processed)
	}

	if err := b.ctx.Err(); err != nil {
		return err
	}

	return callConvertHook(convertAtJob)
}

// nextSeq returns the next record's seq.
func (b *storeBuild) nextSeq() uint64 {
	b.seq++

	return b.seq
}

// eachSource calls fn with each key and value of tx's bucket name, tx being of
// the bbolt file being converted, in key order, until fn returns an error;
// none if tx has no such bucket. A panic of bbolt's finding or moving through
// the bucket wraps errConvertSourceRead; fn's errors and panics are its own.
func eachSource(tx *bolt.Tx, name []byte, fn func(k, v []byte) error) error {
	bucket, err := sourceBucket(tx, name)
	if err != nil || bucket == nil {
		return err
	}

	c := bucket.Cursor()

	k, v, err := sourceMove(c, true)
	for ; err == nil && k != nil; k, v, err = sourceMove(c, false) {
		if err = fn(k, v); err != nil {
			return err
		}
	}

	return err
}

// unconvertibleError wraps err, about a record of the bbolt file being
// converted that the conversion cannot read, in errBoltUnconvertible.
func unconvertibleError(err error) error {
	return fmt.Errorf("%w: %w", errBoltUnconvertible, err)
}

// depGroups returns the dep groups ever added: depgroups' keys, or, if tx
// has no depgroups bucket, each dep group named in depgroupToKey, as a bbolt
// manager back-filled depgroups from it.
func depGroups(tx *bolt.Tx) ([][]byte, error) {
	seen, err := sourceBucket(tx, bucketDepGroups)
	if err != nil {
		return nil, err
	}

	if seen != nil {
		return sourceKeys(tx, bucketDepGroups)
	}

	var groups [][]byte

	err = eachSource(tx, bucketDTK, func(k, _ []byte) error {
		if idx := bytes.Index(k, []byte(dbDelimiter)); idx > 0 {
			groups = append(groups, slices.Clone(k[:idx]))
		}

		return nil
	})

	return slices.CompactFunc(groups, bytes.Equal), err
}

// addLiveJobs adds to the checkpoint each live job, overlaid with its
// run-state record, as recovery reads it: its spec and state records, and a
// std record for each std stream it has.
func (b *storeBuild) addLiveJobs(tx *bolt.Tx) error {
	live, err := sourceBucket(tx, bucketJobsLive)
	if err != nil || live == nil {
		return err
	}

	std, err := sourceStdBuckets(tx)
	if err != nil {
		return err
	}

	var addErr error

	err = eachSourceLiveJob(tx, live, b.ch, func(key []byte, job *Job) error {
		addErr = b.addLiveJob(std, key, job)

		return addErr
	})

	switch {
	case addErr != nil:
		return addErr
	case err != nil:
		return unconvertibleError(err)
	}

	return nil
}

// sourceBucket returns tx's bucket name, or nil if tx has none, tx being of
// the bbolt file being converted. A panic of bbolt's wraps
// errConvertSourceRead.
func sourceBucket(tx *bolt.Tx, name []byte) (bucket *bolt.Bucket, err error) {
	defer recoverSourcePanic(&err)

	return tx.Bucket(name), nil
}

// sourceStdBuckets returns tx's stdout and stderr buckets, either nil if tx
// has none, tx being of the bbolt file being converted.
func sourceStdBuckets(tx *bolt.Tx) ([2]*bolt.Bucket, error) {
	var std [2]*bolt.Bucket

	for stream, name := range [][]byte{bucketStdO, bucketStdE} {
		bucket, err := sourceBucket(tx, name)
		if err != nil {
			return std, err
		}

		std[stream] = bucket
	}

	return std, nil
}

// addLiveJob adds job, live under key, with its std from the buckets std, to
// the checkpoint.
func (b *storeBuild) addLiveJob(std [2]*bolt.Bucket, key []byte, job *Job) error {
	k, err := parseLogKey(string(key))
	if err != nil {
		return unconvertibleError(fmt.Errorf("%s key: %w", bucketJobsLive, err))
	}

	spec, err := appendFlatSpec(nil, job, b.ch)
	if err != nil {
		return err
	}

	rs := newLogRunState(job)
	recs := [][]byte{
		appendKeyedRecord(nil, logRecSpec, b.nextSeq(), k, spec),
		appendKeyedRecord(nil, logRecState, b.nextSeq(), k, appendFlatRunState(nil, &rs)),
	}

	if recs, err = b.appendStdRecords(recs, std, key, k); err != nil {
		return err
	}

	if err = b.addRecords(recs); err != nil {
		return err
	}

	b.header.live++

	return b.jobDone()
}

// appendStdRecords appends to recs a std record of k for each of the buckets
// std, stdout then stderr, holding output under key.
func (b *storeBuild) appendStdRecords(recs [][]byte, std [2]*bolt.Bucket, key []byte, k logKey) ([][]byte, error) {
	for stream, bucket := range std {
		out, err := sourceGet(bucket, key)
		if err != nil {
			return nil, err
		}

		if len(out) > 0 {
			recs = append(recs, appendStdRecord(nil, b.nextSeq(), k, uint8(stream), out))
		}
	}

	return recs, nil
}

// sourceGet returns key's value in bucket, a bucket of the bbolt file being
// converted, or nil if bucket is nil. A panic of bbolt's wraps
// errConvertSourceRead.
func sourceGet(bucket *bolt.Bucket, key []byte) (v []byte, err error) {
	if bucket == nil {
		return nil, nil
	}

	defer recoverSourcePanic(&err)

	return bucket.Get(key), nil
}

// addRecords adds each of recs to the checkpoint.
func (b *storeBuild) addRecords(recs [][]byte) error {
	for _, rec := range recs {
		if _, err := b.cw.add(rec); err != nil {
			return err
		}

		b.header.records++
	}

	return nil
}

// addUnreferenced adds to the checkpoint an env record of each env, a limit
// record of each limit and a depgroup record of each dep group ever added.
func (b *storeBuild) addUnreferenced(tx *bolt.Tx) error {
	var recs [][]byte

	err := eachSource(tx, bucketEnvs, func(k, v []byte) error {
		recs = append(recs, appendEnvRecord(nil, b.nextSeq(), string(k), v))

		return nil
	})
	if err != nil {
		return err
	}

	if recs, err = b.appendLimitRecords(recs, tx); err != nil {
		return err
	}

	groups, err := depGroups(tx)
	if err != nil {
		return err
	}

	for _, group := range groups {
		recs = append(recs, appendDepGroupRecord(nil, b.nextSeq(), string(group)))
	}

	return b.addRecords(recs)
}

// appendLimitRecords appends to recs a limit record of each limit in tx's
// limit groups bucket, reading each as bbolt does, from its first 8 bytes.
func (b *storeBuild) appendLimitRecords(recs [][]byte, tx *bolt.Tx) ([][]byte, error) {
	err := eachSource(tx, bucketLGs, func(k, v []byte) error {
		if len(v) < limitGroupBytes {
			return fmt.Errorf("%w: limit group %q has a %d byte limit", errBoltUnconvertible, k, len(v))
		}

		recs = append(recs, appendLimitRecord(nil, b.nextSeq(), string(k),
			int64(binary.BigEndian.Uint64(v)), false)) //nolint:gosec // stored limits are never negative

		return nil
	})

	return recs, err
}

// writeCheckpoint writes the checkpoint's last block and trailer, then its
// header, now that it knows its counts and highest seq, over the placeholder
// newStoreBuild wrote, and syncs it.
func (b *storeBuild) writeCheckpoint() error {
	b.header.maxSeq = b.seq

	steps := []func() error{
		b.cw.flush,
		func() error { return b.cw.frame(checkpointTrailer(b.cw.offsets)) },
		b.cw.w.Flush,
		func() error {
			_, err := b.ckpt.WriteAt(wal.AppendFrame(nil, b.header.append(nil)), 0)

			return err
		},
		b.ckpt.Sync,
	}

	for _, step := range steps {
		if err := step(); err != nil {
			return err
		}
	}

	return nil
}

// overlaySourceRunState applies record, a run-state record, to job, decoded
// from its live record live, if record was written over exactly live and its
// body decodes.
func overlaySourceRunState(job *Job, live, record []byte, ch codec.Handle) {
	encodedRunState, matches := runStateOver(live, record)
	if !matches {
		return
	}

	var runState jobRunState

	if decodeSource(encodedRunState, ch, &runState) != nil {
		return
	}

	runState.applyTo(job)
}

// runStateOver returns the encoded jobRunState in record, and true, if record
// was written over exactly the live record live; otherwise nil and false.
// The match is by CRC-32C, so a stale record matches a changed live record by
// chance with odds of about 1 in 2^32.
func runStateOver(live, record []byte) ([]byte, bool) {
	if len(record) < runStateCRCBytes {
		return nil, false
	}

	if binary.BigEndian.Uint32(record) != crc32.Checksum(live, runStateCRCTable) {
		return nil, false
	}

	return record[runStateCRCBytes:], true
}

// sourceKeys returns a copy of each key of tx's bucket name, tx being of the
// bbolt file being converted, in key order.
func sourceKeys(tx *bolt.Tx, name []byte) ([][]byte, error) {
	var keys [][]byte

	err := eachSource(tx, name, func(k, _ []byte) error {
		keys = append(keys, slices.Clone(k))

		return nil
	})

	return keys, err
}

// sourceMove moves c, a cursor of the bbolt file being converted, to its first
// entry if first is set, else its next, returning the entry. A panic of
// bbolt's wraps errConvertSourceRead.
func sourceMove(c *bolt.Cursor, first bool) (k, v []byte, err error) {
	defer recoverSourcePanic(&err)

	if first {
		k, v = c.First()
	} else {
		k, v = c.Next()
	}

	return k, v, nil
}

// recoverSourcePanic, deferred by a read of the bbolt file being converted,
// sets *err to a panic of bbolt's reading it, wrapping errConvertSourceRead:
// a read error for a memory fault (see sourceFaultError), else wrapping
// errBoltPanicked.
func recoverSourcePanic(err *error) {
	if r := recover(); r != nil {
		if *err = sourceFaultError(r); *err == nil {
			*err = sourceReadError(fmt.Errorf("%w: %v", errBoltPanicked, r))
		}
	}
}

// hasBoltMagic reports whether the regular file at path starts with a bbolt
// meta page holding its magic, or, as bbolt falls back to its second meta page
// when the first is damaged, holds that page's magic and page size at one of
// the page sizes bbolt tries. A read error that openErrorThatIsNotCorruption
// claims, such as EIO, is returned as it words it, naming path as name, rather
// than taking the file for one that is not bbolt and so restoring over it.
func hasBoltMagic(path, name string) (bool, error) {
	meta, err := readFileAt(path, name, boltMetaMagicOffset, 4) //nolint:mnd // the magic's 4 bytes
	if err != nil || meta == nil {
		return false, err
	}

	if binary.NativeEndian.Uint32(meta) == boltMetaMagic {
		return true, nil
	}

	// A self-contained backup is a tar, a member of which can start at one
	// of the offsets where hasSecondBoltMeta looks, as history.bolt's did
	// when the checkpoint before it was small, and hold anything; a bbolt
	// file's first page holds no tar magic.
	if isTar, errt := hasTarMagic(path, name); errt != nil || isTar {
		return false, errt
	}

	return hasSecondBoltMeta(path, name)
}

// hasSecondBoltMeta reports whether the file at path holds a bbolt meta page,
// with the magic and its own page size, as its second page at one of the page
// sizes bbolt tries, as bbolt looks for it when the first is damaged. Its
// errors name path as name.
func hasSecondBoltMeta(path, name string) (bool, error) {
	info, err := os.Stat(path)
	if err != nil {
		return false, unreadableOr(err, name)
	}

	return secondBoltMetaIn(info.Size(), func(off int64, n int) ([]byte, error) {
		return readFileAt(path, name, off, n)
	})
}

// secondBoltMetaIn reports whether a file of size bytes holds a bbolt meta
// page, with the magic and its own page size, as its second page at one of
// the page sizes bbolt tries (see hasSecondBoltMeta), reading each place it
// looks through readAt, which returns n bytes of the file from offset off, or
// nil if it ends before them.
func secondBoltMetaIn(size int64, readAt func(off int64, n int) ([]byte, error)) (bool, error) {
	last := min(int64(boltMaxPageSize), size-boltMinPageSize-1)

	for pageSize := int64(boltMinPageSize); pageSize <= last; pageSize <<= 1 {
		found, err := boltMetaAt(readAt, pageSize)
		if err != nil || found {
			return found, err
		}
	}

	return false, nil
}

// boltMetaAt reports whether the file readAt reads (see secondBoltMetaIn)
// holds, as its second page at pageSize, a bbolt meta page with the magic and
// that page size.
func boltMetaAt(readAt func(off int64, n int) ([]byte, error), pageSize int64) (bool, error) {
	meta, err := readAt(pageSize+boltMetaMagicOffset, boltMetaPageSizeEnd)
	if err != nil || meta == nil {
		return false, err
	}

	magic, size := binary.NativeEndian.Uint32(meta), binary.NativeEndian.Uint32(meta[boltMetaPageSizeAt:])

	return magic == boltMetaMagic && int64(size) == pageSize, nil
}

// convertOnOpen converts cfg.dbFile to a store if it is a bbolt file or a
// conversion of one was interrupted (spec E2 order, steps 3 and 6), reporting
// progress in the upgrade sidecar of cfg.configuredDBFile, and reports whether
// it converted.
func convertOnOpen(ctx context.Context, cfg storeConfig) (bool, error) {
	upgrade := newDBUpgradeReporter(ctx, cfg.configuredDBFile)
	err := convertBoltDB(ctx, cfg.dbFile, cfg.configuredDBFile, upgrade)
	converted := upgrade.active() && err == nil

	upgrade.finish(err)

	return converted, err
}

// convertVersion is the version in a pre name: ServerVersion, or "dev".
func convertVersion() string {
	if ServerVersion == "" {
		return convertDevVersion
	}

	return ServerVersion
}

// dbFileSchemaVersion returns the schema version recorded in bdb, or 0 if none
// is recorded.
func dbFileSchemaVersion(bdb *bolt.DB) (uint64, error) {
	var version uint64

	err := bdb.View(func(tx *bolt.Tx) error {
		var errv error

		version, errv = readDBSchemaVersion(tx)

		return errv
	})

	return version, err
}

// readDBSchemaVersion returns the schema version recorded in tx's database, or 0
// if none is recorded.
func readDBSchemaVersion(tx *bolt.Tx) (uint64, error) {
	b := tx.Bucket(bucketMeta)
	if b == nil {
		return 0, nil
	}

	v := b.Get(metaKeySchemaVersion)
	if v == nil {
		return 0, nil
	}

	if len(v) != dbSchemaVersionBytes {
		return 0, fmt.Errorf("%w: %d bytes", errBadDBSchemaVersion, len(v))
	}

	return binary.BigEndian.Uint64(v), nil
}
