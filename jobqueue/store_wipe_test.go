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

// Tests of the development wipe (spec E3): it removes everything the DB owns,
// directories and S3 prefixes included, before an empty store is created.

import (
	"bytes"
	"context"
	"crypto/md5" //nolint:gosec // S3 etags are md5 sums
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/iotest"
	"time"

	"github.com/VertebrateResequencing/muxfys/v5"
	"github.com/VertebrateResequencing/wr/clog"
	"github.com/VertebrateResequencing/wr/internal"
	"github.com/minio/minio-go/v7"
	. "github.com/smartystreets/goconvey/convey"
)

const (
	// storeWipeS3Backup is the S3 dbBkFile of the S3 wipe test, whose
	// objects are reached with the credentials of storeWipeS3Profile in
	// storeWipeS3Dir, and storeWipeS3Key the key a development manager keeps
	// its backup under.
	storeWipeS3Backup  = "s3://" + storeWipeS3Profile + "@" + storeWipeS3Dir + "/db_bk"
	storeWipeS3Profile = "wrtest"
	storeWipeS3Dir     = "bucket/wr"
	storeWipeS3Key     = "wr/db_bk.development"

	// storeWipeS3ProdKey is the key a production manager keeps the backup of
	// storeWipeS3Backup under.
	storeWipeS3ProdKey = "wr/db_bk"

	// storeWipeBoltPre and storeWipeBoltPreOld end the names of bbolt files
	// E1 keeps for rollback, written by different versions.
	storeWipeBoltPre    = ".bolt-pre-dev"
	storeWipeBoltPreOld = ".bolt-pre-v0.38.0"

	// storeWipeUnlistableDirMode lets a directory's entries be created,
	// removed and opened by name, but not listed.
	storeWipeUnlistableDirMode os.FileMode = 0o300

	// storeWipeMaxListings is the number of listings after which the fake S3
	// fails every listing, so a wipe that lists without end fails the test
	// instead of overflowing the stack.
	storeWipeMaxListings = 1000

	// storeWipeNotRegularWait is how long a development wipe of a directory
	// of at most two entries, or a read of one, is given to return. It takes
	// milliseconds; the rest allows for a loaded machine.
	storeWipeNotRegularWait = 10 * time.Second

	// storeWipePipeKind names a named pipe in the wipe tests' Conveys.
	storeWipePipeKind = "a named pipe"

	// storeWipeSocketKind names a socket in the wipe tests' Conveys.
	storeWipeSocketKind = "a socket"

	// storeWipeDirKind names a directory in the wipe tests' Conveys.
	storeWipeDirKind = "a directory"

	// storeLinkToDirKind names a symbolic link to a directory in the
	// leftover tests' Conveys.
	storeLinkToDirKind = "a symbolic link to a directory"
)

var (
	// errStoreWipeList is the error the fake S3 fails a listing with.
	errStoreWipeList = errors.New("fake S3 listing failure")

	// errStoreWipeDelete is the error the fake S3 fails a deletion with.
	errStoreWipeDelete = errors.New("fake S3 deletion failure")

	// errStoreWipeListLoop is the error the fake S3 fails a listing with once
	// it has listed storeWipeMaxListings times.
	errStoreWipeListLoop = errors.New("fake S3 listed too many times")

	// errStoreWipeUnreachable is the error newS3Objects fails with when the
	// fake S3 cannot be reached.
	errStoreWipeUnreachable = errors.New("fake S3 unreachable")

	// errStoreWipeHung is what wipeDevStoreWithin returns for a wipe that did
	// not return in time.
	errStoreWipeHung = errors.New("development wipe did not return in time")
)

// shouldExist is a GoConvey assertion that the path actual exists.
func shouldExist(actual any, _ ...any) string {
	if _, err := os.Lstat(fmt.Sprint(actual)); err != nil {
		return fmt.Sprintf("expected %s to exist: %s", actual, err)
	}

	return ""
}

// shouldNotExist is a GoConvey assertion that the path actual does not exist.
func shouldNotExist(actual any, _ ...any) string {
	if _, err := os.Lstat(fmt.Sprint(actual)); !os.IsNotExist(err) {
		return fmt.Sprintf("expected %s not to exist, but Lstat gave error %v", actual, err)
	}

	return ""
}

// plantSocket makes a socket at path, through which nothing listens.
func plantSocket(_, path string) (func(), string) {
	So(syscall.Mknod(path, syscall.S_IFSOCK|uint32(dbFilePermission), 0), ShouldBeNil)

	return nil, ""
}

// write stores data as the object at key, a new version of it, noting its
// MTime and MD5 for listings. f.mu must be held.
func (f *fakeS3Objects) write(key string, data []byte) {
	if f.writes == nil {
		f.writes, f.etags = make(map[string]int), make(map[string]string)
	}

	sum := md5.Sum(data) //nolint:gosec // S3 etags are md5 sums

	f.objects[key] = data
	f.writes[key]++
	f.etags[key] = hex.EncodeToString(sum[:])
}

// dropETags makes later listings give no MD5, as some S3 stores' do.
func (f *fakeS3Objects) dropETags() {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.etagless = true
}

// wipeForeignContents returns contents of a backup's VERSION or IDENTITY that
// no store writes, which a development wipe keeps, and how a test describes
// each: a tick refuses each as another program's (errBackupForeignFile).
func wipeForeignContents() []struct{ how, content string } {
	return []struct{ how, content string }{
		{"holding notes", "precious notes\n"},
		{"that is empty", ""},
	}
}

// fakeS3Reader reads an object of fake at key from r, counting the bytes it
// gives in fake's served.
type fakeS3Reader struct {
	fake *fakeS3Objects
	key  string
	r    io.Reader
}

// Read reads from r, counting what it gives.
func (r *fakeS3Reader) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)

	r.fake.mu.Lock()
	r.fake.serve(r.key, n)
	r.fake.mu.Unlock()

	return n, err
}

// Close counts the close in fake's closedGets.
func (r *fakeS3Reader) Close() error {
	r.fake.mu.Lock()
	defer r.fake.mu.Unlock()

	r.fake.closedGets++

	return nil
}

// fakeS3Objects is an in-memory bucket standing in for S3. Its ListEntries
// lists as S3 does with the "/" delimiter: the objects whose keys start with
// the prefix and have no "/" after it, and once each, ending in "/", the
// common prefixes of the rest. Like minio, it lists an object whose key is the
// prefix itself, such as a "dir/" folder marker, as an object. It counts the
// times newS3Objects returned it, records the profile and path that call was
// given, fails every ListEntries with listErr when that is set, or once it has
// listed storeWipeMaxListings times, fails ListEntries of each prefix in
// listDirErrs with that prefix's error, and fails DeleteFile of each key in
// deleteErrs, and UploadFile to each key in uploadErrs, with that key's error.
type fakeS3Objects struct {
	mu           sync.Mutex
	objects      map[string][]byte
	opens        int
	profile      string
	path         string
	listings     int
	listErr      error
	listDirErrs  map[string]error
	deleteErrs   map[string]error
	uploadErrs   map[string]error
	downloadErrs map[string]error
	downloads    []string
	parts        []string
	served       map[string]int
	gets         int
	closedGets   int

	// writes counts the writes of each key by putData and UploadFile, which
	// a listing gives as its MTime in seconds, and etags holds the md5 sum
	// of what each wrote, which a listing gives as its MD5 unless etagless.
	writes   map[string]int
	etags    map[string]string
	etagless bool
}

// withFakeS3Objects makes newS3Objects return a new fakeS3Objects holding
// empty objects at keys until the Convey block ends, and returns it.
func withFakeS3Objects(keys ...string) *fakeS3Objects {
	fake := &fakeS3Objects{objects: make(map[string][]byte)}
	fake.put(keys...)

	original := newS3Objects

	Reset(func() { newS3Objects = original })

	newS3Objects = func(profile, path string) (s3Objects, error) {
		fake.mu.Lock()
		defer fake.mu.Unlock()

		fake.opens++
		fake.profile = profile
		fake.path = path

		return fake, nil
	}

	return fake
}

// openCount returns the number of times newS3Objects returned f.
func (f *fakeS3Objects) openCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.opens
}

// openedWith returns the profile and path newS3Objects was last given when it
// returned f.
func (f *fakeS3Objects) openedWith() (string, string) {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.profile, f.path
}

// failListing makes every later ListEntries fail with err, or, if err is nil,
// succeed again.
func (f *fakeS3Objects) failListing(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.listErr = err
}

// failListingUnder makes every later ListEntries of the prefix dir fail with
// err, leaving listings of other prefixes as they were.
func (f *fakeS3Objects) failListingUnder(err error, dir string) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.listDirErrs == nil {
		f.listDirErrs = make(map[string]error)
	}

	f.listDirErrs[dir] = err
}

// failDeleting makes every later DeleteFile of each of keys fail with err,
// leaving the object.
func (f *fakeS3Objects) failDeleting(err error, keys ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.deleteErrs == nil {
		f.deleteErrs = make(map[string]error)
	}

	for _, key := range keys {
		f.deleteErrs[key] = err
	}
}

// failUploading makes every later UploadFile to key fail with err, storing
// nothing.
func (f *fakeS3Objects) failUploading(err error, key string) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.uploadErrs == nil {
		f.uploadErrs = make(map[string]error)
	}

	f.uploadErrs[key] = err
}

// put stores an empty object at each of keys.
func (f *fakeS3Objects) put(keys ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()

	for _, key := range keys {
		f.objects[key] = nil
	}
}

// keys returns the keys of the objects held, sorted.
func (f *fakeS3Objects) keys() []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	return slices.Sorted(maps.Keys(f.objects))
}

// DownloadFile writes the object at source to dest as minio v7.3.0's
// FGetObject, which muxfys calls, does: it first creates any missing parent
// directories of dest, even for a missing object; a missing object is a
// minio.ErrorResponse coded NoSuchKey, which errors.Is does not match to
// os.ErrNotExist; it stages the object beside dest in a ".part.minio" file
// named from dest's base name and the object's etag, appending to any such
// file a killed download left, then renames it to dest. A download
// failDownloading made fail stages half the object, then removes the part file
// and returns the error, as minio does on a failed read. It records the path
// of each part file, which stagedParts returns, and counts the bytes it
// staged, which servedOf returns.
func (f *fakeS3Objects) DownloadFile(source, dest string) error {
	dir := filepath.Dir(dest)
	if err := os.MkdirAll(dir, dbUnreadableDirMode); err != nil {
		return err
	}

	f.mu.Lock()
	data, ok := f.objects[source]
	failure := f.downloadErrs[source]
	f.downloads = append(f.downloads, source)
	f.mu.Unlock()

	if !ok {
		return fakeS3NoSuchKey(source)
	}

	etag := md5.Sum(data) //nolint:gosec // an etag, as S3 makes one
	sum := sha256.Sum256([]byte(filepath.Base(dest) + hex.EncodeToString(etag[:])))
	part := filepath.Join(dir, hex.EncodeToString(sum[:])+".part.minio")

	staged := data
	if failure != nil {
		staged = data[:len(data)/2]
	}

	f.mu.Lock()
	f.parts = append(f.parts, part)
	f.serve(source, len(staged))
	f.mu.Unlock()

	if err := appendFile(part, staged); err != nil {
		return err
	}

	if failure != nil {
		return errors.Join(failure, os.Remove(part))
	}

	return os.Rename(part, dest)
}

// fakeS3NoSuchKey returns the error minio gives for a GET of the missing
// object at key: a minio.ErrorResponse coded NoSuchKey.
func fakeS3NoSuchKey(key string) error {
	return minio.ErrorResponse{Code: "NoSuchKey", Message: "The specified key does not exist.", Key: key,
		StatusCode: http.StatusNotFound}
}

// appendFile appends data to the file at path, creating it if need be.
func appendFile(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, dbFilePermission)
	if err != nil {
		return err
	}

	_, err = f.Write(data)

	return errors.Join(err, f.Close())
}

// serve notes that size bytes of the object at key were handed out. f.mu must
// be held.
func (f *fakeS3Objects) serve(key string, size int) {
	if f.served == nil {
		f.served = make(map[string]int)
	}

	f.served[key] += size
}

// getsOf returns how many readers OpenFile has returned, and how many of
// them have been closed.
func (f *fakeS3Objects) getsOf() (int, int) {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.gets, f.closedGets
}

// servedOf returns how many bytes of the object at key f has handed out.
func (f *fakeS3Objects) servedOf(key string) int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.served[key]
}

// OpenFile returns a reader of the object at path from offset, as a GET of it
// gives: a missing object is a minio.ErrorResponse coded NoSuchKey; for one
// failDownloading made fail, the reader gives half the object, then the
// error. It counts the bytes read from it, which servedOf returns, and the
// readers it returns and those closed, which getsOf returns.
func (f *fakeS3Objects) OpenFile(path string, offset int64) (io.ReadCloser, error) {
	f.mu.Lock()
	data, ok := f.objects[path]
	failure := f.downloadErrs[path]
	f.mu.Unlock()

	if !ok {
		return nil, fakeS3NoSuchKey(path)
	}

	var r io.Reader = bytes.NewReader(data[min(offset, int64(len(data))):])
	if failure != nil {
		r = io.MultiReader(io.LimitReader(r, int64(len(data)/2)), iotest.ErrReader(failure))
	}

	f.mu.Lock()
	f.gets++
	f.mu.Unlock()

	return &fakeS3Reader{fake: f, key: path, r: r}, nil
}

// failDownloading makes every later DownloadFile of key fail with err part way
// through.
func (f *fakeS3Objects) failDownloading(err error, key string) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.downloadErrs == nil {
		f.downloadErrs = make(map[string]error)
	}

	f.downloadErrs[key] = err
}

// downloaded returns the keys DownloadFile was asked for, sorted.
func (f *fakeS3Objects) downloaded() []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	return slices.Sorted(slices.Values(f.downloads))
}

// stagedParts returns the paths of the part files DownloadFile staged
// objects in, in order: where a download killed part way leaves one.
func (f *fakeS3Objects) stagedParts() []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	return slices.Clone(f.parts)
}

// putData stores data as the object at key.
func (f *fakeS3Objects) putData(key string, data []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.write(key, data)
}

// UploadFile stores the content of source as the object at dest. It fails as
// failUploading set for dest.
func (f *fakeS3Objects) UploadFile(source, dest, _ string) error {
	data, err := os.ReadFile(source)
	if err != nil {
		return err
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	if err = f.uploadErrs[dest]; err != nil {
		return err
	}

	f.write(dest, data)

	return nil
}

// DeleteFile deletes the object at path; as on S3, a missing one is no error.
// It fails as failDeleting set for path.
func (f *fakeS3Objects) DeleteFile(path string) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	if err := f.deleteErrs[path]; err != nil {
		return err
	}

	delete(f.objects, path)

	return nil
}

// ListEntries lists under prefix dir as S3 does with the "/" delimiter, in
// key order, as ListObjectsV2 does, giving each object's MTime and MD5 as
// write noted them.
func (f *fakeS3Objects) ListEntries(dir string) ([]muxfys.RemoteAttr, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.listErr != nil {
		return nil, f.listErr
	}

	if err := f.listDirErrs[dir]; err != nil {
		return nil, err
	}

	f.listings++
	if f.listings > storeWipeMaxListings {
		return nil, errStoreWipeListLoop
	}

	var entries []muxfys.RemoteAttr

	for _, key := range slices.Sorted(maps.Keys(f.objects)) {
		data := f.objects[key]

		rest, ok := strings.CutPrefix(key, dir)
		if !ok {
			continue
		}

		if before, _, found := strings.Cut(rest, "/"); found {
			common := dir + before + "/"
			if !slices.ContainsFunc(entries, func(e muxfys.RemoteAttr) bool { return e.Name == common }) {
				entries = append(entries, muxfys.RemoteAttr{Name: common})
			}

			continue
		}

		entry := muxfys.RemoteAttr{Name: key, Size: int64(len(data)), MTime: time.Unix(int64(f.writes[key]), 0)}
		if !f.etagless {
			entry.MD5 = f.etags[key]
		}

		entries = append(entries, entry)
	}

	return entries, nil
}

func TestStoreDevWipe(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a development log store holding a job, with a backup", t, func() {
		cfg := storeWipeSeeded(ctx, t)
		cfg.wipeDevDB = true

		Convey("an open empties the store's and backup's directories, keeping them, before creating an empty "+
			"store", func() {
			s := openStoreWiping(ctx, cfg)

			soStoreHoldsNoJobs(s)
			So(dirNames(t, cfg.dbBkFile), ShouldBeEmpty)
			So(cfg.dbFile+storeLockSuffix, shouldExist)
		})

		Convey("with the leftovers of a conversion and a restore, an open removes them all without converting",
			func() {
				plantConversionLeftovers(cfg)
				plantRestoreLeftovers(cfg.dbFile)

				olderPres := []string{cfg.dbFile + storeWipeBoltPreOld, cfg.dbBkFile + storeWipeBoltPreOld}
				for _, path := range olderPres {
					So(os.WriteFile(path, []byte("bbolt"), dbFilePermission), ShouldBeNil)
				}

				s := openStoreWiping(ctx, cfg)

				soStoreHoldsNoJobs(s)

				for _, path := range append([]string{
					cfg.dbFile + ".converting", cfg.dbFile + storeWipeBoltPre,
					cfg.dbBkFile + storeWipeBoltPre, cfg.dbFile + ".restoring", cfg.dbFile + ".corrupt",
				}, olderPres...) {
					So(path, shouldNotExist)
				}
			})

		Convey("with a directory in the backup directory named as the backup stage a store makes in its own "+
			"directory, holding a file no store writes, an open keeps it", func() {
			precious := filepath.Join(cfg.dbBkFile, backupStageName, "precious.txt")
			plantFile(precious)

			soStoreHoldsNoJobs(openStoreWiping(ctx, cfg))
			So(precious, shouldExist)
		})

		Convey("with directories named as bbolt files a conversion keeps, beside the db and backup, each "+
			"holding a file no store writes, an open keeps them, warning that it did for each", func() {
			beside := []string{cfg.dbFile + storeWipeBoltPreOld, cfg.dbBkFile + storeWipeBoltPreOld}
			precious := make([]string, 0, len(beside))

			for _, dir := range beside {
				precious = append(precious, filepath.Join(dir, "precious.txt"))
			}

			for _, path := range precious {
				plantFile(path)
			}

			capture := captureLogsAtLevel("warn")

			Reset(clog.ToDefault)

			soStoreHoldsNoJobs(openStoreWiping(ctx, cfg))

			for _, path := range precious {
				So(path, shouldExist)
			}

			kept := logLinesContaining(capture.String(), devWipeKeptLogMsg)
			So(kept, ShouldHaveLength, len(beside))

			for i, dir := range beside {
				So(kept[i], ShouldContainSubstring, "path="+filepath.Dir(dir)+" ")
				So(kept[i], ShouldContainSubstring, "files=["+filepath.Base(dir)+"]")
			}
		})

		Convey("with directories at .sync and named as a bbolt file a conversion keeps, beside the db, an open "+
			"keeps both, naming them in one warning", func() {
			synced, pre := cfg.dbFile+SyncedDBSuffix, cfg.dbFile+storeWipeBoltPreOld

			for _, dir := range []string{synced, pre} {
				plantFile(filepath.Join(dir, "precious.txt"))
			}

			capture := captureLogsAtLevel("warn")

			Reset(clog.ToDefault)

			soStoreHoldsNoJobs(openStoreWiping(ctx, cfg))

			kept := logLinesContaining(capture.String(), devWipeKeptLogMsg)
			So(kept, ShouldHaveLength, 1)
			So(kept[0], ShouldContainSubstring, "path="+filepath.Dir(cfg.dbFile)+" ")
			So(kept[0], ShouldContainSubstring, "files=\"["+filepath.Base(synced)+" "+filepath.Base(pre)+"]\"")
		})

		Convey("with a self-contained backup holding a job at .sync, as a cloud teardown leaves it, an open "+
			"removes it before creating an empty store", func() {
			synced := cfg.dbFile + SyncedDBSuffix
			plantSelfContainedBackup(ctx, synced)

			s := openStoreWiping(ctx, cfg)

			soStoreHoldsNoJobs(s)
			So(synced, shouldNotExist)
		})

		for _, dbAbsent := range []bool{false, true} {
			beside := "the store"
			if dbAbsent {
				beside = "no db file"
			}

			Convey("with a directory at .sync beside "+beside+", holding a file no store writes, which no cloud "+
				"teardown leaves, an open keeps it, warning that it did, and creates an empty store", func() {
				if dbAbsent {
					So(os.RemoveAll(cfg.dbFile), ShouldBeNil)
				}

				synced := cfg.dbFile + SyncedDBSuffix
				precious := filepath.Join(synced, "precious.txt")
				plantFile(precious)

				capture := captureLogsAtLevel("warn")

				Reset(clog.ToDefault)

				soStoreHoldsNoJobs(openStoreWiping(ctx, cfg))
				So(precious, shouldExist)

				kept := logLinesContaining(capture.String(), devWipeKeptLogMsg)
				So(kept, ShouldHaveLength, 1)
				So(kept[0], ShouldContainSubstring, "path="+filepath.Dir(cfg.dbFile))
				So(kept[0], ShouldContainSubstring, "files=["+filepath.Base(synced)+"]")
			})
		}

		Convey("with its backup path in a directory that does not exist, an open succeeds", func() {
			cfg.dbBkFile = filepath.Join(t.TempDir(), "absent", testStoreBackupFile)

			soStoreHoldsNoJobs(openStoreWiping(ctx, cfg))
		})

		Convey("with an empty backup path, an open removes nothing from the working directory", func() {
			planted := plantInWorkingDir(t, ".bolt-pre-x", "..bolt-pre-x")
			cfg.dbBkFile = ""

			soStoreHoldsNoJobs(openStoreWiping(ctx, cfg))

			for _, path := range planted {
				So(path, shouldExist)
			}
		})

		Convey("with look-alikes of the bbolt files kept for rollback, and of the conversion and restore "+
			"leftovers beside the backup, an open leaves them", func() {
			paths := []string{cfg.dbFile, cfg.dbBkFile}
			lookAlikes := make([]string, 0, 3*len(paths)+3)

			for _, path := range paths {
				dir, base := filepath.Split(path)
				lookAlikes = append(lookAlikes,
					filepath.Join(dir, "x"+base+storeWipeBoltPre), path+".bolt-prefoo", path+".bolt-prev")
			}

			lookAlikes = append(lookAlikes, cfg.dbBkFile+storeConvertingSuffix,
				cfg.dbBkFile+storeRestoringSuffix, cfg.dbBkFile+storeCorruptSuffix)

			for _, path := range lookAlikes {
				So(os.WriteFile(path, nil, dbFilePermission), ShouldBeNil)
			}

			soStoreHoldsNoJobs(openStoreWiping(ctx, cfg))

			for _, path := range lookAlikes {
				So(path, shouldExist)
			}
		})

		Convey("with a file no store writes in a subdirectory of the db directory and of the backup directory, "+
			"an open removes the store's files from both, keeps the others, warning that it did, and refuses "+
			"the db directory as not a store's", func() {
			dbPrecious := filepath.Join(cfg.dbFile, "sub", "precious.txt")
			bkPrecious := filepath.Join(cfg.dbBkFile, "sub", "precious.txt")
			stray := filepath.Join(cfg.dbBkFile, "00000009.ckpt"+storeTmpExt)

			for _, path := range []string{dbPrecious, bkPrecious, stray} {
				plantFile(path)
			}

			capture := captureLogsAtLevel("warn")

			Reset(clog.ToDefault)

			result := openStoreBounded(ctx, cfg)
			closeOpenResult(ctx, result)

			So(result.err, ShouldWrap, errNotStoreOrFile)
			So(result.err.Error(), ShouldContainSubstring, "it holds sub/ and none of a store's files")

			for _, dir := range []string{cfg.dbFile, cfg.dbBkFile} {
				entries, err := os.ReadDir(dir)
				So(err, ShouldBeNil)
				So(entries, ShouldHaveLength, 1)
				So(entries[0].Name(), ShouldEqual, "sub")
			}

			So(dbPrecious, shouldExist)
			So(bkPrecious, shouldExist)

			kept := logLinesContaining(capture.String(), devWipeKeptLogMsg)
			So(kept, ShouldHaveLength, 2)
			So(kept[0], ShouldContainSubstring, "path="+cfg.dbFile)
			So(kept[1], ShouldContainSubstring, "path="+cfg.dbBkFile)
		})

		for _, foreign := range foreignIdentities(readIdentity(cfg.dbFile)) {
			Convey("with an IDENTITY "+foreign.how+" in the db directory and in the backup directory, an open "+
				"removes the store's other files from both, keeps each IDENTITY, warning that it did, reading "+
				"no more than 1MiB, and refuses the db directory as not a store's", func() {
				content := foreign.content

				identities := []string{
					filepath.Join(cfg.dbFile, storeIdentityFile), filepath.Join(cfg.dbBkFile, storeIdentityFile),
				}

				for _, path := range identities {
					So(os.WriteFile(path, content, dbFilePermission), ShouldBeNil)
				}

				capture := captureLogsAtLevel("warn")

				Reset(clog.ToDefault)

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

				So(errs, ShouldWrap, errNotStoreOrFile)
				So(errs.Error(), ShouldContainSubstring, "it holds "+storeIdentityFile+
					" and none of a store's files")
				So(allocated, ShouldBeLessThan, 1<<20)

				for _, path := range identities {
					So(dirNames(t, filepath.Dir(path)), ShouldResemble, []string{storeIdentityFile})

					data, err := os.ReadFile(path)
					So(err, ShouldBeNil)
					So(data, ShouldResemble, content)
				}

				kept := logLinesContaining(capture.String(), devWipeKeptLogMsg)
				So(kept, ShouldHaveLength, 2)
				So(kept[0], ShouldContainSubstring, "path="+cfg.dbFile)
				So(kept[1], ShouldContainSubstring, "path="+cfg.dbBkFile)

				for _, line := range kept {
					So(line, ShouldContainSubstring, storeIdentityFile)
				}
			})
		}

		Convey("with a VERSION naming no store format in the db directory, which is damage, not another "+
			"program's file, an open removes it with the store and creates an empty store", func() {
			version := filepath.Join(cfg.dbFile, storeVersionFile)
			plantFileHolding(version, "garbage\n")

			soStoreHoldsNoJobs(openStoreWiping(ctx, cfg))

			data, err := os.ReadFile(version)
			So(err, ShouldBeNil)
			So(string(data), ShouldEqual, fmt.Sprintf("%s%d\n", storeVersionPrefix, storeVersion))
		})

		for _, name := range []string{storeIdentityFile, storeVersionFile} {
			for _, foreign := range wipeForeignContents() {
				Convey("with "+name+" "+foreign.how+" in the backup directory only, an open removes the store's "+
					"IDENTITY and the backup's other files, keeps the backup's "+name+", warning that it did, "+
					"and creates an empty store with a new identity", func() {
					original := readIdentity(cfg.dbFile)
					So(original, ShouldNotBeBlank)

					backupFile := filepath.Join(cfg.dbBkFile, name)
					plantFileHolding(backupFile, foreign.content)

					warnings := wipingOpenWarnings(ctx, cfg)

					So(dirNames(t, cfg.dbBkFile), ShouldResemble, []string{name})

					data, err := os.ReadFile(backupFile)
					So(err, ShouldBeNil)
					So(string(data), ShouldEqual, foreign.content)
					So(warnings, ShouldContainSubstring, `msg="`+devWipeKeptLogMsg+`" path=`+cfg.dbBkFile+
						` files=[`+name+`]`)
					So(warnings, ShouldNotContainSubstring, "path="+cfg.dbFile+" ")
					So(readIdentity(cfg.dbFile), ShouldNotEqual, original)
				})
			}

			conveyUnlessRoot("with an unreadable "+name+" in the backup directory, an open warns that it could "+
				"not remove the backup, keeps all its files and the bbolt file kept beside it, and creates an empty "+
				"store", func() {
				path := filepath.Join(cfg.dbBkFile, name)
				pre := cfg.dbBkFile + storeWipeBoltPre
				So(os.WriteFile(pre, []byte("bbolt"), dbFilePermission), ShouldBeNil)

				files := dirNames(t, cfg.dbBkFile)

				So(os.Chmod(path, 0), ShouldBeNil)
				Reset(func() { So(os.Chmod(path, dbFilePermission), ShouldBeNil) })

				warnings := wipingOpenWarnings(ctx, cfg)

				So(warnings, ShouldContainSubstring, `msg="Failed to remove database backup file" path=`+
					cfg.dbBkFile)
				So(warnings, ShouldContainSubstring, "permission denied")
				So(dirNames(t, cfg.dbBkFile), ShouldResemble, files)
				So(pre, shouldExist)
			})
		}

		conveyUnlessRoot("with an unreadable IDENTITY in the db directory, and the leftovers of a conversion and "+
			"a restore beside it, an open fails on the read, removing nothing from the db directory and none "+
			"of the leftovers", func() {
			plantConversionLeftovers(cfg)
			plantRestoreLeftovers(cfg.dbFile)

			leftovers := []string{
				cfg.dbFile + storeConvertingSuffix, cfg.dbFile + storeWipeBoltPre, cfg.dbFile + storeRestoringSuffix,
				cfg.dbFile + storeCorruptSuffix,
			}

			path := filepath.Join(cfg.dbFile, storeIdentityFile)
			before := storeDirIdentity(t, cfg.dbFile)

			So(os.Chmod(path, 0), ShouldBeNil)
			Reset(func() { So(os.Chmod(path, dbFilePermission), ShouldBeNil) })

			result := openStoreBounded(ctx, cfg)
			closeOpenResult(ctx, result)

			So(result.err, ShouldWrap, fs.ErrPermission)
			So(result.err.Error(), ShouldContainSubstring, path)
			So(os.Chmod(path, dbFilePermission), ShouldBeNil)
			So(storeDirIdentity(t, cfg.dbFile), ShouldResemble, before)

			for _, leftover := range leftovers {
				So(leftover, shouldExist)
			}
		})

		Convey("with directories named as a store's files, holding a file no store writes, in the db directory "+
			"and the backup directory, and a backup stage holding a part file in the db directory, an open "+
			"removes the store's files and the stage, keeps the directories, warning that it did, and refuses "+
			"the db directory for holding them", func() {
			names := []string{"00000001.wal", storeVersionFile + storeTmpExt}

			precious := make([]string, 0, 2*len(names))

			for _, dir := range []string{cfg.dbFile, cfg.dbBkFile} {
				for _, name := range names {
					precious = append(precious, filepath.Join(dir, name, "precious.txt"))
				}
			}

			for _, path := range precious {
				plantFile(path)
			}

			part := filepath.Join(cfg.dbFile, backupStageName, "x.part.minio")
			plantFile(part)

			capture := captureLogsAtLevel("warn")

			Reset(clog.ToDefault)

			result := openStoreBounded(ctx, cfg)
			closeOpenResult(ctx, result)

			So(result.err, ShouldWrap, errStoreNameTaken)
			So(result.err.Error(), ShouldContainSubstring, filepath.Join(cfg.dbFile, names[0]))

			for _, path := range precious {
				So(path, shouldExist)
			}

			So(filepath.Join(cfg.dbFile, backupStageName), shouldNotExist)

			for _, dir := range []string{cfg.dbFile, cfg.dbBkFile} {
				So(dirNames(t, dir), ShouldResemble, names)
			}

			kept := logLinesContaining(capture.String(), devWipeKeptLogMsg)
			So(kept, ShouldHaveLength, 2)

			for _, line := range kept {
				for _, name := range names {
					So(line, ShouldContainSubstring, name)
				}
			}
		})

		Convey("with a backup directory holding a store's VERSION and otherwise only files no store writes, "+
			"an open removes VERSION, keeps the others, warning that it did, and creates an empty store", func() {
			So(os.RemoveAll(cfg.dbBkFile), ShouldBeNil)

			precious := filepath.Join(cfg.dbBkFile, "sub", "precious.txt")
			plantFile(precious)
			plantFileHolding(filepath.Join(cfg.dbBkFile, storeVersionFile), "wr-store 1\n")

			warnings := wipingOpenWarnings(ctx, cfg)

			So(filepath.Join(cfg.dbBkFile, storeVersionFile), shouldNotExist)
			So(precious, shouldExist)
			So(warnings, ShouldContainSubstring, `msg="`+devWipeKeptLogMsg+`" path=`+cfg.dbBkFile)
			So(warnings, ShouldNotContainSubstring, "Failed to remove database backup file")
		})

		for _, held := range []struct{ name, path, content string }{
			{"only a file no store writes", "", ""},
			{"a file no store writes beside a wal file in a subdirectory", filepath.Join("sub", "00000001.wal"), ""},
			{"a file no store writes and a VERSION that names no store format", storeVersionFile, storeOpenForeignVersion},
		} {
			Convey("with a backup directory holding "+held.name+", an open warns that it could not remove the "+
				"backup, leaves it, and creates an empty store", func() {
				So(os.RemoveAll(cfg.dbBkFile), ShouldBeNil)

				precious := filepath.Join(cfg.dbBkFile, "sub", "precious.txt")
				plantFile(precious)

				if held.path != "" {
					plantFileHolding(filepath.Join(cfg.dbBkFile, held.path), held.content)
				}

				before := storeDirIdentity(t, cfg.dbBkFile)

				warnings := wipingOpenWarnings(ctx, cfg)

				So(storeDirIdentity(t, cfg.dbBkFile), ShouldResemble, before)
				So(warnings, ShouldContainSubstring, `msg="Failed to remove database backup file" path=`+
					cfg.dbBkFile)
				So(warnings, ShouldContainSubstring, "left untouched")
			})
		}

		conveyUnlessRoot("with a .converting directory it cannot empty, an open fails saying why", func() {
			converting := cfg.dbFile + storeConvertingSuffix
			So(os.Mkdir(converting, dbUnreadableDirMode), ShouldBeNil)
			So(os.WriteFile(filepath.Join(converting, "SOURCE"), nil, dbFilePermission), ShouldBeNil)

			Reset(func() { So(os.Chmod(converting, dbUnreadableDirMode), ShouldBeNil) })

			So(os.Chmod(converting, storeOpenUnwritableDirMode), ShouldBeNil)

			_, _, err := openStore(ctx, cfg)
			So(err, ShouldWrap, fs.ErrPermission)
			So(err.Error(), ShouldContainSubstring, "wipe development db "+cfg.dbFile)
		})

		conveyUnlessRoot("with its directory unlistable, beside a bbolt file kept for rollback, "+
			"an open fails saying why", func() {
			pre := cfg.dbFile + storeWipeBoltPre
			So(os.WriteFile(pre, []byte("bbolt"), dbFilePermission), ShouldBeNil)

			dir := filepath.Dir(cfg.dbFile)

			Reset(func() { So(os.Chmod(dir, dbUnreadableDirMode), ShouldBeNil) })

			So(os.Chmod(dir, storeWipeUnlistableDirMode), ShouldBeNil)

			_, _, err := openStore(ctx, cfg)
			So(err, ShouldWrap, fs.ErrPermission)
			So(err.Error(), ShouldStartWith, "wipe development db "+cfg.dbFile)
		})
	})

	for _, forceBackups := range []bool{false, true} {
		Convey(fmt.Sprintf("Given a development log store holding a job, with a backup, not asked to wipe and "+
			"forceBackups %v", forceBackups), t, func() {
			cfg := storeWipeSeeded(ctx, t)
			cfg.forceBackups = forceBackups

			Convey("an open keeps the store and its backup", func() {
				n, err := inspectorOf(openStoreWiping(ctx, cfg)).count(kindLive)
				So(err, ShouldBeNil)
				So(n, ShouldEqual, 1)
				So(cfg.dbBkFile, shouldExist)
			})
		})
	}

	for _, deployment := range []string{internal.Production, ""} {
		Convey(fmt.Sprintf("Given a log store of deployment %q holding a job, with a backup", deployment), t,
			func() {
				cfg := storeWipeSeeded(ctx, t)
				cfg.deployment = deployment
				cfg.wipeDevDB = true

				Convey("an open asking for a development wipe keeps the store and its backup", func() {
					n, err := inspectorOf(openStoreWiping(ctx, cfg)).count(kindLive)
					So(err, ShouldBeNil)
					So(n, ShouldEqual, 1)
					So(cfg.dbBkFile, shouldExist)
				})
			})
	}

	Convey("Given a development log store with an S3 backup path but no forced backups", t,
		func() {
			cfg := storeWipeSeeded(ctx, t)
			cfg.wipeDevDB = true
			cfg.dbBkFile = storeWipeS3Backup

			keys := []string{storeWipeS3Key, storeWipeS3Key + "/VERSION"}
			fake := withFakeS3Objects(keys...)

			Convey("an open wipes the store without reaching S3", func() {
				soStoreHoldsNoJobs(openStoreWiping(ctx, cfg))
				So(fake.keys(), ShouldResemble, keys)
				So(fake.openCount(), ShouldEqual, 0)
			})
		})

	Convey("Given a development log store with a forced S3 backup of 7 objects", t, func() {
		cfg := storeWipeSeeded(ctx, t)
		cfg.wipeDevDB = true
		cfg.forceBackups = true
		cfg.dbBkFile = storeWipeS3Backup

		fake := withFakeS3Objects(
			storeWipeS3Key+"/VERSION",
			storeWipeS3Key+"/00000001.ckpt",
			storeWipeS3Key+"/00000001.wal.0000000000000000",
			storeWipeS3Key+"/00000002.hist",
			storeWipeS3Key,
			storeWipeS3Key+storeWipeBoltPre,
			storeWipeS3Key+storeWipeBoltPreOld,
		)

		fake.mu.Lock()
		fake.objects[storeWipeS3Key+"/"+storeVersionFile] = fmt.Appendf(nil, "%s%d\n", storeVersionPrefix, storeVersion)
		fake.mu.Unlock()

		Convey("with objects no store writes beside them under the backup's prefix, an open deletes only the "+
			"store's and creates an empty store, warning that it kept the others", func() {
			foreign := []string{storeWipeS3Key + "/sub/precious.txt", storeWipeS3Key + "/a/00000001.ckpt",
				storeWipeS3Key + storeWipeBoltPreOld + "/precious.txt"}
			fake.put(foreign...)
			fake.put(storeWipeS3Key+"/", storeWipeS3Key+"/VERSION.tmp")

			capture := captureLogsAtLevel("warn")

			Reset(clog.ToDefault)

			soStoreHoldsNoJobs(openStoreWiping(ctx, cfg))

			for _, key := range foreign {
				So(fake.keys(), ShouldContain, key)
			}

			So(fake.keys(), ShouldContain, storeWipeS3Key+"/")

			for _, key := range []string{
				storeWipeS3Key + "/VERSION.tmp", storeWipeS3Key + "/00000002.hist", storeWipeS3Key,
				storeWipeS3Key + storeWipeBoltPre, storeWipeS3Key + storeWipeBoltPreOld,
			} {
				So(fake.keys(), ShouldNotContain, key)
			}

			kept := logLinesContaining(capture.String(), devWipeKeptLogMsg)
			So(kept, ShouldHaveLength, 2)
			So(kept[0], ShouldContainSubstring, "path="+storeWipeS3Backup)
			So(kept[0], ShouldContainSubstring, "sub/precious.txt")
			So(kept[0], ShouldNotContainSubstring, "VERSION")
			So(kept[0], ShouldNotContainSubstring, storeWipeBoltPreOld)
			So(kept[1], ShouldContainSubstring, "path=wr ")
			So(kept[1], ShouldContainSubstring, "files=[db_bk.development"+storeWipeBoltPreOld+"/]")
		})

		Convey("with objects only under a prefix named as a bbolt file E1 keeps beside the backup, an open "+
			"keeps them and names that prefix once, as a local wipe names such a directory", func() {
			precious := []string{
				storeWipeS3Key + storeWipeBoltPreOld + "/",
				storeWipeS3Key + storeWipeBoltPreOld + "/precious.txt",
				storeWipeS3Key + storeWipeBoltPreOld + "/deeper/notes",
			}
			fake.put(precious...)

			capture := captureLogsAtLevel("warn")

			Reset(clog.ToDefault)

			soStoreHoldsNoJobs(openStoreWiping(ctx, cfg))

			for _, key := range precious {
				So(fake.keys(), ShouldContain, key)
			}

			So(fake.keys(), ShouldNotContain, storeWipeS3Key+storeWipeBoltPreOld)

			kept := logLinesContaining(capture.String(), devWipeKeptLogMsg)
			So(kept, ShouldHaveLength, 1)
			So(kept[0], ShouldContainSubstring, "path=wr ")
			So(kept[0], ShouldContainSubstring, "files=[db_bk.development"+storeWipeBoltPreOld+"/]")
		})

		for _, name := range []string{storeIdentityFile, storeVersionFile} {
			key := storeWipeS3Key + "/" + name

			for _, foreign := range wipeForeignContents() {
				Convey("with "+name+" "+foreign.how+" under the backup's prefix, an open deletes the store's "+
					"other objects, keeps the "+name+", warning that it did, and creates an empty store", func() {
					fake.mu.Lock()
					fake.objects[key] = []byte(foreign.content)
					fake.mu.Unlock()

					capture := captureLogsAtLevel("warn")

					Reset(clog.ToDefault)

					soStoreHoldsNoJobs(openStoreWiping(ctx, cfg))

					So(fake.keys(), ShouldResemble, []string{key})

					fake.mu.Lock()
					kept := string(fake.objects[key])
					fake.mu.Unlock()

					So(kept, ShouldEqual, foreign.content)

					warnings := capture.String()
					So(warnings, ShouldContainSubstring, `msg="`+devWipeKeptLogMsg+`" path=`+storeWipeS3Backup+
						` files=[`+name+`]`)
					So(warnings, ShouldNotContainSubstring, "Failed to remove database backup file")
				})
			}

			Convey("with "+name+" of 100 bytes under the backup's prefix that fails part way through reading, "+
				"an open warns with that error, deleting nothing, and creates an empty store", func() {
				fake.mu.Lock()
				fake.objects[key] = bytes.Repeat([]byte("x"), 100)
				fake.mu.Unlock()
				fake.failDownloading(errIdentityTestDownload, key)

				before := fake.keys()
				capture := captureLogsAtLevel("warn")

				Reset(clog.ToDefault)

				soStoreHoldsNoJobs(openStoreWiping(ctx, cfg))

				So(fake.keys(), ShouldResemble, before)
				So(capture.String(), ShouldContainSubstring, `msg="Failed to remove database backup file" path=`+
					storeWipeS3Backup+` err="`+errIdentityTestDownload.Error())
			})
		}

		Convey("with a store's IDENTITY under the backup's prefix, an open deletes them all", func() {
			fake.mu.Lock()
			fake.objects[storeWipeS3Key+"/"+storeIdentityFile] = []byte(strings.Repeat("ab", storeIdentityBytes) + "\n")
			fake.mu.Unlock()

			soStoreHoldsNoJobs(openStoreWiping(ctx, cfg))
			So(fake.keys(), ShouldBeEmpty)
		})

		Convey("an open deletes them all, reaching the bucket with the url's profile", func() {
			s := openStoreWiping(ctx, cfg)

			soStoreHoldsNoJobs(s)
			So(fake.keys(), ShouldBeEmpty)

			profile, path := fake.openedWith()
			So(profile, ShouldEqual, storeWipeS3Profile)
			So(path, ShouldEqual, storeWipeS3Dir)
		})

		Convey("with no profile in the url, an open deletes them all, reaching the bucket with the default "+
			"profile", func() {
			cfg.dbBkFile = internal.S3Prefix + storeWipeS3Dir + "/db_bk"

			soStoreHoldsNoJobs(openStoreWiping(ctx, cfg))
			So(fake.keys(), ShouldBeEmpty)

			profile, path := fake.openedWith()
			So(profile, ShouldEqual, "default")
			So(path, ShouldEqual, storeWipeS3Dir)
		})

		Convey("with an unclean url, an open deletes them all, reaching the bucket at the cleaned path", func() {
			cfg.dbBkFile = internal.S3Prefix + storeWipeS3Profile + "@" + storeWipeS3Dir + "//db_bk"

			soStoreHoldsNoJobs(openStoreWiping(ctx, cfg))
			So(fake.keys(), ShouldBeEmpty)

			_, path := fake.openedWith()
			So(path, ShouldEqual, storeWipeS3Dir)
		})

		Convey("an open deletes no object outside the development backup's prefix", func() {
			outside := []string{
				"wr/db_bk", "wr/db_bk.development.bolt-prev", "wr/db_bk.development.tmp", "wr/db_bk.development2/VERSION",
				"wr/db_bk.developmentX", "wr/other/db_bk.development",
				storeWipeS3Key + storeRestoringSuffix + "/VERSION", storeWipeS3Key + storeConvertingSuffix,
				storeWipeS3Key + storeCorruptSuffix,
			}
			slices.Sort(outside)
			fake.put(outside...)

			openStoreWiping(ctx, cfg)

			So(fake.keys(), ShouldResemble, outside)
		})

		Convey("and folder marker objects at and under the backup's prefix, which no store writes, an open "+
			"deletes all but them, naming none as kept", func() {
			markers := []string{storeWipeS3Key + "/", storeWipeS3Key + "/" + lostFoundName + "/"}
			fake.put(markers...)

			capture := captureLogsAtLevel("warn")

			Reset(clog.ToDefault)

			soStoreHoldsNoJobs(openStoreWiping(ctx, cfg))
			So(fake.keys(), ShouldResemble, markers)
			So(logLinesContaining(capture.String(), devWipeKeptLogMsg), ShouldBeEmpty)
		})

		Convey("when S3 cannot be reached, an open warns that it could not remove the backup, then fails with "+
			"that error setting up its backups, and once it can opens again", func() {
			reachable := newS3Objects
			newS3Objects = func(_, _ string) (s3Objects, error) { return nil, errStoreWipeUnreachable }

			Reset(clog.ToDefault)

			logs := clog.ToBufferAtLevel("warn")

			_, _, err := openStore(ctx, cfg)
			So(err, ShouldWrap, errStoreWipeUnreachable)
			So(logs.String(), ShouldContainSubstring, `msg="Failed to remove database backup file" path=`+
				storeWipeS3Backup+` err="`+errStoreWipeUnreachable.Error())

			newS3Objects = reachable

			soStoreHoldsNoJobs(openStoreWiping(ctx, cfg))
			So(fake.keys(), ShouldBeEmpty)
		})

		Convey("when listing the bucket fails, an open warns with that error, leaving the backup, and creates an "+
			"empty store, and once listing works an open removes the backup", func() {
			fake.failListing(errStoreWipeList)

			before := fake.keys()

			warnings := wipingOpenWarnings(ctx, cfg)
			So(warnings, ShouldContainSubstring, `msg="Failed to remove database backup file" path=`+
				storeWipeS3Backup+` err="`+errStoreWipeList.Error())
			So(fake.keys(), ShouldResemble, before)

			fake.failListing(nil)

			soStoreHoldsNoJobs(openStoreWiping(ctx, cfg))
			So(fake.keys(), ShouldBeEmpty)
		})

		for _, key := range []string{
			storeWipeS3Key + "/VERSION",
			storeWipeS3Key + "/00000001.wal.0000000000000000",
			storeWipeS3Key,
		} {
			Convey("when deleting "+key+" fails, an open warns with that error, leaving it, and creates an "+
				"empty store", func() {
				fake.failDeleting(errStoreWipeDelete, key)

				warnings := wipingOpenWarnings(ctx, cfg)
				So(warnings, ShouldContainSubstring, `msg="Failed to remove database backup file" path=`+
					storeWipeS3Backup+` err="`+errStoreWipeDelete.Error())
				So(fake.keys(), ShouldContain, key)
			})
		}
	})

	Convey("Given a development log store with a forced S3 backup whose prefix holds only objects no store "+
		"writes", t, func() {
		cfg := storeWipeSeeded(ctx, t)
		cfg.wipeDevDB = true
		cfg.forceBackups = true
		cfg.dbBkFile = storeWipeS3Backup

		keys := []string{
			storeWipeS3Key + "/VERSION", storeWipeS3Key + "/a/00000001.ckpt", storeWipeS3Key + "/a/b/precious.txt",
			storeWipeS3Key + "/notes",
		}
		fake := withFakeS3Objects(keys...)

		Convey("an open warns that it could not remove the backup, deletes none of them, and creates an empty "+
			"store", func() {
			warnings := wipingOpenWarnings(ctx, cfg)

			for _, key := range keys {
				So(fake.keys(), ShouldContain, key)
			}

			So(warnings, ShouldContainSubstring, `msg="Failed to remove database backup file" path=`+
				storeWipeS3Backup)
			So(warnings, ShouldContainSubstring, "left untouched")
		})
	})

	Convey("Given a development db file that is a directory holding a file no store writes", t, func() {
		dir := t.TempDir()
		cfg := storeConfig{
			deployment: internal.Development, wipeDevDB: true,
			dbFile: filepath.Join(dir, "data"), dbBkFile: filepath.Join(dir, testStoreBackupFile),
		}

		plantFile(filepath.Join(cfg.dbFile, "precious.txt"))
		plantFileHolding(filepath.Join(cfg.dbBkFile, storeVersionFile), "wr-store 1\n")

		for _, version := range []string{"", storeOpenForeignVersion} {
			Convey(fmt.Sprintf("with VERSION %q, a wiping open fails saying it is not a store directory, "+
				"leaving it and the backup", version), func() {
				if version != "" {
					plantFileHolding(filepath.Join(cfg.dbFile, storeVersionFile), version)
				}

				soWipeRefused(ctx, t, cfg)
			})
		}
	})

	for _, version := range []string{"wr-store 1\n", "wr-store 2\n"} {
		Convey("Given a development db directory holding a file no store writes and VERSION "+
			strings.TrimSpace(version), t, func() {
			dir := t.TempDir()
			cfg := storeConfig{
				deployment: internal.Development, wipeDevDB: true, dbFile: filepath.Join(dir, "data"),
			}

			precious := filepath.Join(cfg.dbFile, "sub", "precious.txt")
			plantFile(precious)
			plantFileHolding(filepath.Join(cfg.dbFile, storeVersionFile), version)

			Convey("a wipe removes VERSION but keeps the other, warning that it did, and an open then "+
				"refuses the directory as not a store's, leaving it", func() {
				capture := captureLogsAtLevel("warn")

				Reset(clog.ToDefault)

				So(wipeDevStore(ctx, cfg), ShouldBeNil)
				So(filepath.Join(cfg.dbFile, storeVersionFile), shouldNotExist)
				So(precious, shouldExist)

				kept := logLinesContaining(capture.String(), devWipeKeptLogMsg)
				So(kept, ShouldHaveLength, 1)
				So(kept[0], ShouldContainSubstring, "files=[sub]")

				cfg.wipeDevDB = false
				result := openStoreBounded(ctx, cfg)
				closeOpenResult(ctx, result)

				So(result.err, ShouldWrap, errNotStoreOrFile)
				So(precious, shouldExist)
			})
		})
	}

	Convey("A production store whose db file is missing is recreated from its S3 backup at the url's key, "+
		"with no deployment suffix, a bbolt file an older wr made, converting it", t, func() {
		cfg := storeWipeSeeded(ctx, t)
		cfg.deployment = internal.Production
		cfg.wipeDevDB = true
		cfg.dbBkFile = storeWipeS3Backup

		backup, err := os.ReadFile(filepath.Join(boltFixtureDir, boltFixtureOneJob))
		So(err, ShouldBeNil)
		So(os.RemoveAll(cfg.dbFile), ShouldBeNil)

		fake := withFakeS3Objects()
		fake.mu.Lock()
		fake.objects[storeWipeS3ProdKey] = backup
		fake.mu.Unlock()

		s, msg, err := openStore(ctx, cfg)
		So(err, ShouldBeNil)

		Reset(func() { So(s.close(ctx), ShouldBeNil) })

		So(msg, ShouldEqual, "recreated missing db file "+cfg.dbFile+" from s3 backup file "+storeWipeS3ProdKey)

		n, err := inspectorOf(s).count(kindLive)
		So(err, ShouldBeNil)
		So(n, ShouldEqual, 1)
	})

	Convey("A development wipe removes the db and its backup, but leaves the lock file and upgrade sidecar", t,
		func() {
			dir := t.TempDir()
			cfg := storeConfig{
				deployment: internal.Development, wipeDevDB: true,
				dbFile: filepath.Join(dir, "queue.db"), dbBkFile: filepath.Join(dir, testStoreBackupFile),
			}
			kept := []string{cfg.dbFile + storeLockSuffix, internal.DBUpgradeStatusPath(cfg.dbFile)}

			for _, path := range append([]string{cfg.dbFile, cfg.dbBkFile}, kept...) {
				So(os.WriteFile(path, nil, dbFilePermission), ShouldBeNil)
			}

			So(wipeDevStore(ctx, cfg), ShouldBeNil)
			So(cfg.dbFile, shouldNotExist)
			So(cfg.dbBkFile, shouldNotExist)

			for _, path := range kept {
				So(path, shouldExist)
			}
		})

	Convey("A development wipe of empty db and backup paths removes nothing from the working directory", t, func() {
		planted := plantInWorkingDir(t, ".bolt-pre-x", "..bolt-pre-x", ".converting", ".restoring", ".corrupt")

		err := wipeDevStore(ctx, storeConfig{deployment: internal.Development, wipeDevDB: true})
		So(err, ShouldBeNil)

		for _, path := range planted {
			So(path, shouldExist)
		}
	})
}

// storeWipeSeeded is storeLockSeeded, returning only the config, but with the
// log store's backup a backup directory, as spec E3 test 1 has it: its
// self-contained backup is replaced with a copy of its directory.
func storeWipeSeeded(ctx context.Context, t *testing.T) storeConfig {
	t.Helper()

	_, cfg := storeLockSeeded(ctx, t)

	So(os.Remove(cfg.dbBkFile), ShouldBeNil)
	So(os.CopyFS(cfg.dbBkFile, os.DirFS(cfg.dbFile)), ShouldBeNil)

	So(cfg.dbBkFile, shouldExist)

	return cfg
}

// openStoreWiping opens the store cfg describes, which must succeed, and
// closes it when the Convey block ends.
func openStoreWiping(ctx context.Context, cfg storeConfig) store {
	s, _, err := openStore(ctx, cfg)
	So(err, ShouldBeNil)

	Reset(func() { So(s.close(ctx), ShouldBeNil) })

	return s
}

// soStoreHoldsNoJobs asserts that s stores no live and no complete job.
func soStoreHoldsNoJobs(s store) {
	inspector := inspectorOf(s)

	for _, kind := range []recordKind{kindLive, kindComplete} {
		n, err := inspector.count(kind)
		So(err, ShouldBeNil)
		So(n, ShouldEqual, 0)
	}
}

// plantConversionLeftovers puts beside cfg.dbFile what an interrupted E1
// conversion leaves: a bbolt file holding a job at dbFile's pre name, and a
// ".converting" directory whose SOURCE names it, so a conversion resumed
// before the wipe would store that job. A pre-named file goes beside the
// backup too.
func plantConversionLeftovers(cfg storeConfig) {
	pre := cfg.dbFile + storeWipeBoltPre
	copyBoltFixtureTo(boltFixtureOneJob, pre)

	converting := cfg.dbFile + ".converting"
	So(os.Mkdir(converting, dbUnreadableDirMode), ShouldBeNil)
	So(os.WriteFile(filepath.Join(converting, "SOURCE"), []byte(pre+"\n"), dbFilePermission), ShouldBeNil)
	So(os.WriteFile(cfg.dbBkFile+storeWipeBoltPre, []byte("bbolt"), dbFilePermission), ShouldBeNil)
}

// plantSelfContainedBackup writes, at path, a self-contained backup of a new
// store of kind holding one live job.
func plantSelfContainedBackup(ctx context.Context, path string) {
	dir := filepath.Join(filepath.Dir(path), "planted")
	So(os.Mkdir(dir, logStoreDirPerm), ShouldBeNil)

	s := openStoreIn(ctx, dir)

	_, err := s.storeNewJobsGuarded(ctx, []*Job{testDBJob("echo planted", storeLockRepGroup)}, false, nil)
	So(err, ShouldBeNil)

	file, err := os.Create(path)
	So(err, ShouldBeNil)
	So(s.backup(file), ShouldBeNil)
	So(file.Close(), ShouldBeNil)
	So(s.close(ctx), ShouldBeNil)
}

// plantInWorkingDir makes a new temporary directory the working directory
// until the Convey block ends, creates a file in it at each of names, and
// returns their absolute paths.
func plantInWorkingDir(t *testing.T, names ...string) []string {
	t.Helper()

	dir := t.TempDir()

	oldWd, err := os.Getwd()
	So(err, ShouldBeNil)

	Reset(func() { So(os.Chdir(oldWd), ShouldBeNil) })

	So(os.Chdir(dir), ShouldBeNil)

	paths := make([]string, len(names))

	for i, name := range names {
		paths[i] = filepath.Join(dir, name)
		So(os.WriteFile(paths[i], nil, dbFilePermission), ShouldBeNil)
	}

	return paths
}

// wipingOpenWarnings opens the store cfg names, asserting that the open
// succeeds and the store holds no job, closes it, and returns what was logged
// at warn meanwhile.
func wipingOpenWarnings(ctx context.Context, cfg storeConfig) string {
	Reset(clog.ToDefault)

	logs := clog.ToBufferAtLevel("warn")

	s, _, err := openStore(ctx, cfg)
	So(err, ShouldBeNil)

	soStoreHoldsNoJobs(s)
	So(s.close(ctx), ShouldBeNil)

	clog.ToDefault()

	return logs.String()
}

// conveyUnlessRoot is Convey, or SkipConvey when running as root, which
// bypasses directory modes, so a directory it cannot list cannot be made.
func conveyUnlessRoot(items ...any) {
	if os.Geteuid() == 0 {
		SkipConvey(items...)

		return
	}

	Convey(items...)
}

// soWipeRefused asserts that a wiping open of cfg fails with errNotStoreOrFile,
// changing neither its db directory nor its backup's VERSION.
func soWipeRefused(ctx context.Context, t *testing.T, cfg storeConfig) {
	t.Helper()

	before := storeDirIdentity(t, cfg.dbFile)

	result := openStoreBounded(ctx, cfg)
	closeOpenResult(ctx, result)

	So(result.s, ShouldBeNil)
	So(result.err, ShouldWrap, errNotStoreOrFile)
	So(result.err.Error(), ShouldStartWith, "wipe development db "+cfg.dbFile)
	So(result.err.Error(), ShouldContainSubstring, "left untouched")
	So(storeDirIdentity(t, cfg.dbFile), ShouldResemble, before)
	So(filepath.Join(cfg.dbBkFile, storeVersionFile), shouldExist)
}

func TestStoreRestoreRemoves(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a corrupt log store and a backup directory, an open restores it, and no file from the corrupt "+
		"store's directory remains", t, func() {
		f := newRestoreFixture(ctx, t)
		f.corrupt()
		f.cfg.dbBkFile = f.backupDir

		result := openRestoring(ctx, f.cfg)
		soRestored(result, f.backup)

		soNoCorruptFileRemains(f.dir)
		So(dirEntryNames(f.dir), ShouldResemble, []string{
			filepath.Base(f.backupDir), filepath.Base(f.backupTar), "queue.db", "queue.db" + storeLockSuffix,
		})
	})

	Convey("Given a corrupt production log store, with a backup in a fake S3 bucket and a stale part of a "+
		"killed download in a .restoring a crash left", t, func() {
		f := newRestoreFixture(ctx, t)
		f.corrupt()

		f.cfg.deployment = internal.Production
		f.cfg.dbBkFile = storeWipeS3Backup

		restoring := f.cfg.dbFile + storeRestoringSuffix
		So(os.Mkdir(restoring, logStoreDirPerm), ShouldBeNil)
		So(os.WriteFile(filepath.Join(restoring, "stale.part.minio"), []byte("stale"), dbFilePermission),
			ShouldBeNil)

		before := dirEntryNames(f.dir)
		fake := withFakeS3Objects()

		Convey("when the backup is good, the store is restored and no downloaded file remains", func() {
			putStoreBackupObjects(fake, f.backupDir, storeRestoreProdKey)

			result := openRestoring(ctx, f.cfg)
			soRestored(result, f.backup)

			So(dirEntryNames(f.dir), ShouldResemble, slices.DeleteFunc(slices.Clone(before), func(name string) bool {
				return name == filepath.Base(restoring)
			}))
			soNoCorruptFileRemains(f.dir)

			var parts []string

			So(filepath.WalkDir(f.dir, func(path string, _ fs.DirEntry, err error) error {
				if strings.HasSuffix(path, ".part.minio") {
					parts = append(parts, path)
				}

				return err
			}), ShouldBeNil)
			So(parts, ShouldBeEmpty)
		})

		Convey("when the backup's checkpoint is damaged, the open fails and no downloaded file remains", func() {
			damageCheckpointTrailers(f.backupDir)
			putStoreBackupObjects(fake, f.backupDir, storeRestoreProdKey)

			result := openRestoring(ctx, f.cfg)
			So(result.err, ShouldWrap, errStoreCorrupt)
			So(restoring, shouldNotExist)
			So(dirEntryNames(f.dir), ShouldResemble, slices.DeleteFunc(slices.Clone(before), func(name string) bool {
				return name == filepath.Base(restoring)
			}))
		})
	})
}

func TestStoreRefuseNotStoreBackup(t *testing.T) {
	if runnermode || servermode {
		return
	}

	validIdentity := strings.Repeat("ab", storeIdentityBytes) + "\n"
	validVersion := storeVersionPrefix + "1\n"

	for _, form := range []struct {
		name string
		make func(t *testing.T) refuseTestBackup
	}{
		{"directory", refuseTestDirBackup},
		{"S3 prefix", refuseTestS3Backup},
	} {
		Convey("Given a backup "+form.name, t, func() {
			b := form.make(t)

			for _, store := range []struct{ name, content string }{
				{storeIdentityFile, validIdentity},
				{storeVersionFile, validVersion},
			} {
				Convey("holding only a "+store.name+" a store writes, as a first tick cut short leaves, it is a "+
					"store's", func() {
					b.put(store.name, store.content)
					So(refuseNotStoreBackup(b.target), ShouldBeNil)
					b.soLeftNoDownload()
				})
			}

			for _, foreign := range []struct{ name, content string }{
				{storeIdentityFile, storeTestForeignIdentity},
				{storeVersionFile, storeOpenForeignVersion},
				{storeVersionFile, strings.Repeat("wr-store 1\n", storeVersionQuoted)},
			} {
				Convey(fmt.Sprintf("holding only a %s of %d bytes no store writes, it is refused naming it",
					foreign.name, len(foreign.content)), func() {
					b.put(foreign.name, foreign.content)

					err := refuseNotStoreBackup(b.target)
					So(err, ShouldWrap, errNotABackup)
					So(err.Error(), ShouldContainSubstring, b.target.location()+" holds "+foreign.name+
						" and none of a store's files")
					b.soLeftNoDownload()

					if b.fake != nil && len(foreign.content) > storeVersionQuoted {
						So(b.fake.downloaded(), ShouldBeEmpty)
					}
				})
			}

			if dir, ok := b.target.(dirTarget); ok {
				Convey("holding only a directory named as the backup stage a store makes in its own directory, "+
					"it is refused naming it", func() {
					plantFile(filepath.Join(dir.path, backupStageName, "precious.txt"))

					err := refuseNotStoreBackup(b.target)
					So(err, ShouldWrap, errNotABackup)
					So(err.Error(), ShouldContainSubstring, "holds "+backupStageName+"/ and none")
				})

				conveyUnlessRoot("holding only an empty directory and a lost+found it cannot read, as a new "+
					"filesystem's mount point does, it is not refused", func() {
					So(os.MkdirAll(filepath.Join(dir.path, "empty"), logStoreDirPerm), ShouldBeNil)

					lostFound := filepath.Join(dir.path, "lost+found")
					plantFile(filepath.Join(lostFound, "orphan"))

					Reset(func() { So(os.Chmod(lostFound, logStoreDirPerm), ShouldBeNil) })

					So(os.Chmod(lostFound, 0), ShouldBeNil)

					So(refuseNotStoreBackup(b.target), ShouldBeNil)
				})

				Convey("holding only a regular file named lost+found, which is not a filesystem's, it is refused "+
					"naming it", func() {
					b.put("lost+found", "data")

					err := refuseNotStoreBackup(b.target)
					So(err, ShouldWrap, errNotABackup)
					So(err.Error(), ShouldContainSubstring, "holds lost+found and none")
				})

				for _, store := range []struct{ name, content string }{
					{storeIdentityFile, validIdentity},
					{storeVersionFile, validVersion},
				} {
					conveyUnlessRoot("holding only a "+store.name+" a store writes that it cannot read, the check "+
						"fails with the read error, not as a backup of another program's", func() {
						path := filepath.Join(dir.path, store.name)
						b.put(store.name, store.content)

						Reset(func() { So(os.Chmod(path, dbFilePermission), ShouldBeNil) })

						So(os.Chmod(path, 0), ShouldBeNil)

						err := refuseNotStoreBackup(b.target)
						So(err, ShouldWrap, fs.ErrPermission)
						So(errors.Is(err, errNotABackup), ShouldBeFalse)
					})
				}
			}

			if b.fake != nil {
				Convey("holding a valid IDENTITY whose download fails, the check fails wrapping the failure",
					func() {
						b.put(storeIdentityFile, validIdentity)
						b.fake.failDownloading(errIdentityTestDownload, storeWipeS3Key+"/"+storeIdentityFile)

						So(refuseNotStoreBackup(b.target), ShouldWrap, errIdentityTestDownload)
						b.soLeftNoDownload()
					})
			}
		})
	}
}

// refuseTestBackup is a backup TestStoreRefuseNotStoreBackup checks: its
// target, put, which gives it a file, and, for an S3 one, its fake bucket and
// tmp, the TMPDIR its checks run with.
type refuseTestBackup struct {
	target backupTarget
	put    func(name, content string)
	fake   *fakeS3Objects
	tmp    string
}

// refuseTestDirBackup returns a refuseTestBackup of a backup directory that
// does not yet exist.
func refuseTestDirBackup(t *testing.T) refuseTestBackup {
	t.Helper()

	dir := filepath.Join(t.TempDir(), testStoreBackupFile)

	return refuseTestBackup{
		target: dirTarget{path: dir},
		put:    func(name, content string) { plantFileHolding(filepath.Join(dir, name), content) },
	}
}

// refuseTestS3Backup returns a refuseTestBackup of an empty S3 prefix in a
// fake bucket, with TMPDIR a new empty directory until the Convey block ends.
func refuseTestS3Backup(t *testing.T) refuseTestBackup {
	t.Helper()

	b := refuseTestBackup{fake: withFakeS3Objects(), tmp: t.TempDir()}
	b.put = func(name, content string) { b.fake.putData(storeWipeS3Key+"/"+name, []byte(content)) }

	old, had := os.LookupEnv("TMPDIR")

	Reset(func() {
		if had {
			So(os.Setenv("TMPDIR", old), ShouldBeNil)
		} else {
			So(os.Unsetenv("TMPDIR"), ShouldBeNil)
		}
	})

	So(os.Setenv("TMPDIR", b.tmp), ShouldBeNil)

	var err error

	b.target, err = backupTargetAt(storeWipeS3Backup, internal.Development)
	So(err, ShouldBeNil)

	return b
}

// soLeftNoDownload asserts that b's checks left nothing in its TMPDIR.
func (b refuseTestBackup) soLeftNoDownload() {
	if b.tmp != "" {
		So(dirEntryNames(b.tmp), ShouldBeEmpty)
	}
}

// storeWipeNotRegularKind is an entry that is not a regular file, which plant
// makes at path, with anything it leads to in dir, returning what unblocks a
// read of path blocked on a named pipe (nil if none can block), and the path
// a symbolic link at path leads to ("" if none). openable says an open made
// to read a regular file can be swapped for it without failing, listed that a
// directory listing names it as a file, not a directory, and special that it
// is, or leads to, neither a directory nor a regular file.
type storeWipeNotRegularKind struct {
	name     string
	plant    func(dir, path string) (func(), string)
	openable bool
	listed   bool
	special  bool
}

// storeWipeNotRegularKinds returns the kinds of entry, not regular files, that
// a development wipe must judge without reading: a named pipe, a symbolic link
// to one, a symbolic link to nothing, a socket, which cannot be opened, and a
// directory, which a listing names as one.
func storeWipeNotRegularKinds() []storeWipeNotRegularKind {
	return []storeWipeNotRegularKind{
		{name: storeWipePipeKind, openable: true, listed: true, special: true, plant: func(_, path string) (func(), string) {
			So(syscall.Mkfifo(path, dbFilePermission), ShouldBeNil)

			return unblockFifoReader(path), ""
		}},
		{name: "a symbolic link to a named pipe", openable: true, listed: true, special: true,
			plant: func(dir, path string) (func(), string) {
				fifo := filepath.Join(dir, "pipe")
				So(syscall.Mkfifo(fifo, dbFilePermission), ShouldBeNil)
				So(os.Symlink(fifo, path), ShouldBeNil)

				return unblockFifoReader(fifo), fifo
			}},
		{name: "a dangling symbolic link", openable: true, listed: true,
			plant: func(dir, path string) (func(), string) {
				So(os.Symlink(filepath.Join(dir, "absent"), path), ShouldBeNil)

				return nil, ""
			}},
		{name: storeWipeSocketKind, listed: true, special: true, plant: plantSocket},
		{name: storeWipeDirKind, openable: true, plant: func(_, path string) (func(), string) {
			So(os.Mkdir(path, dbUnreadableDirMode), ShouldBeNil)

			return nil, ""
		}},
	}
}

// unblockFifoReader returns a func that unblocks a reader blocked opening the
// named pipe fifo, by opening it as a writer and closing it again: on Linux,
// an open for reading and writing never blocks, and counts as a writer.
func unblockFifoReader(fifo string) func() {
	return func() {
		f, err := os.OpenFile(fifo, os.O_RDWR, 0)
		So(err, ShouldBeNil)
		So(f.Close(), ShouldBeNil)
	}
}

func TestStoreDevWipeNotRegular(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	for _, kind := range storeWipeNotRegularKinds() {
		if !kind.listed {
			continue
		}

		for _, name := range []string{storeVersionFile, storeIdentityFile} {
			for _, inBackup := range []bool{false, true} {
				location := "db"
				if inBackup {
					location = "backup"
				}

				Convey(fmt.Sprintf("Given a development %s directory holding only %s at %s", location, kind.name,
					name), t, func() {
					dir := t.TempDir()
					cfg := storeConfig{
						deployment: internal.Development, wipeDevDB: true,
						dbFile: filepath.Join(dir, "data"), configuredDBFile: filepath.Join(dir, "data"),
						dbBkFile: filepath.Join(dir, testStoreBackupFile),
					}

					target := cfg.dbFile
					if inBackup {
						target = cfg.dbBkFile
					}

					So(os.Mkdir(target, dbUnreadableDirMode), ShouldBeNil)

					entry := filepath.Join(target, name)
					unblock, leadsTo := kind.plant(dir, entry)

					Convey("a wipe returns, refusing the directory as not a store's, naming "+name+" and leaving "+
						"it untouched", func() {
						before := storeDirIdentity(t, target)
						capture := captureLogsAtLevel("warn")

						Reset(clog.ToDefault)

						err := wipeDevStoreWithin(ctx, cfg, unblock)
						refusal := "holds " + name + " and none of a store's files"

						if inBackup {
							So(err, ShouldBeNil)
							So(capture.String(), ShouldContainSubstring, `msg="Failed to remove database backup file" path=`+
								cfg.dbBkFile)
							So(capture.String(), ShouldContainSubstring, refusal)
						} else {
							So(err, ShouldWrap, errNotStoreOrFile)
							So(err.Error(), ShouldContainSubstring, refusal)
						}

						So(storeDirIdentity(t, target), ShouldResemble, before)
					})

					owned := recoveryCutsFile
					if inBackup {
						owned = "00000001" + checkpointFileExt
					}

					Convey("beside a store's "+owned+", a wipe returns, removing both, but not the directory, "+
						"nor what a link leads to", func() {
						plantFile(filepath.Join(target, owned))

						So(wipeDevStoreWithin(ctx, cfg, unblock), ShouldBeNil)
						So(entry, shouldNotExist)
						So(dirNames(t, target), ShouldBeEmpty)

						if leadsTo != "" {
							So(leadsTo, shouldExist)
						}
					})
				})
			}
		}
	}

	for _, kind := range storeWipeNotRegularKinds() {
		if !kind.openable {
			continue
		}

		Convey("Given a VERSION and an IDENTITY a directory listing found regular files, but each since swapped "+
			"for "+kind.name, t, func() {
			dir := t.TempDir()

			for _, name := range []string{storeVersionFile, storeIdentityFile} {
				unblock, _ := kind.plant(t.TempDir(), filepath.Join(dir, name))

				Convey("ownedIn returns, saying "+name+" is not a store's", func() {
					soOwnedInNotWithin(dir, name, unblock)
				})
			}
		})
	}

	Convey("Given a VERSION a directory listing found a regular file, but since swapped for a named pipe whose "+
		"writer has written a store's VERSION to it and keeps it open", t, func() {
		dir := t.TempDir()
		fifo := filepath.Join(dir, storeVersionFile)
		So(syscall.Mkfifo(fifo, dbFilePermission), ShouldBeNil)

		// on Linux, an open for reading and writing never blocks
		writer, err := os.OpenFile(fifo, os.O_RDWR, 0)
		So(err, ShouldBeNil)

		closeWriter := sync.OnceValue(writer.Close)

		Reset(func() { So(closeWriter(), ShouldBeNil) })

		_, err = writer.WriteString(storeVersionPrefix + "1\n")
		So(err, ShouldBeNil)

		Convey("ownedIn returns, saying it is not a store's, without reading it", func() {
			soOwnedInNotWithin(dir, storeVersionFile, func() { So(closeWriter(), ShouldBeNil) })
		})
	})

	for _, special := range []struct {
		name  string
		plant func(dir, path string) (func(), string)
	}{
		{storeWipePipeKind, func(_, path string) (func(), string) {
			So(syscall.Mkfifo(path, dbFilePermission), ShouldBeNil)

			return nil, ""
		}},
		{storeWipeSocketKind, plantSocket},
	} {
		for _, leftover := range []struct {
			suffix   string
			inBackup bool
		}{
			{storeConvertingSuffix, false}, {storeRestoringSuffix, false}, {storeCorruptSuffix, false},
			{SyncedDBSuffix, false}, {storeWipeBoltPre, false}, {storeWipeBoltPreOld, false},
			{storeWipeBoltPre, true}, {storeWipeBoltPreOld, true},
		} {
			location := "db file"
			if leftover.inBackup {
				location = "backup"
			}

			Convey(fmt.Sprintf("Given a development bbolt %s with %s at its path plus %s, beside other leftovers",
				location, special.name, leftover.suffix), t, func() {
				dir := t.TempDir()
				cfg := storeConfig{
					deployment: internal.Development, wipeDevDB: true,
					dbFile: filepath.Join(dir, "data"), configuredDBFile: filepath.Join(dir, "data"),
					dbBkFile: filepath.Join(dir, testStoreBackupFile),
				}

				base := cfg.dbFile
				if leftover.inBackup {
					base = cfg.dbBkFile
				} else {
					plantFileHolding(cfg.dbBkFile, "bbolt")
				}

				plantFileHolding(base, "bbolt")
				special.plant(dir, base+leftover.suffix)

				for _, suffix := range []string{storeCorruptSuffix, storeWipeBoltPre, storeWipeBoltPreOld} {
					if suffix != leftover.suffix && (!leftover.inBackup || suffix != storeCorruptSuffix) {
						plantFileHolding(base+suffix, "a leftover")
					}
				}

				Convey("a wipe refuses it, naming it, and removes nothing", func() {
					before := storeDirIdentity(t, dir)
					capture := captureLogsAtLevel("warn")

					Reset(clog.ToDefault)

					err := wipeDevStoreWithin(ctx, cfg, nil)

					reason := base + leftover.suffix + " is neither a directory, a regular file nor a symbolic " +
						"link; it has been left untouched"

					if leftover.inBackup {
						So(err, ShouldBeNil)
						So(capture.String(), ShouldContainSubstring, `msg="Failed to remove database backup file" path=`+
							cfg.dbBkFile+` err="`+errNotABackup.Error()+": backup "+reason+`"`)
					} else {
						So(err, ShouldWrap, errNotStoreOrFile)
						So(err.Error(), ShouldEqual, "wipe development db "+cfg.configuredDBFile+": "+
							errNotStoreOrFile.Error()+": "+reason)
					}

					So(storeDirIdentity(t, dir), ShouldResemble, before)
				})
			})
		}
	}

	for _, dangling := range []bool{false, true} {
		Convey(fmt.Sprintf("Given a development store whose backup path is a symbolic link, dangling %v", dangling),
			t, func() {
				dir := t.TempDir()
				cfg := storeConfig{
					deployment: internal.Development, wipeDevDB: true,
					dbFile: filepath.Join(dir, "data"), configuredDBFile: filepath.Join(dir, "data"),
					dbBkFile: filepath.Join(dir, testStoreBackupFile),
				}

				target := filepath.Join(t.TempDir(), "backup")
				if !dangling {
					plantFileHolding(target, "a backup elsewhere")
				}

				So(os.Symlink(target, cfg.dbBkFile), ShouldBeNil)

				Convey("a wiping open removes the link, not what it leads to, and creates an empty store", func() {
					warnings := wipingOpenWarnings(ctx, cfg)

					So(warnings, ShouldNotContainSubstring, "Failed to remove database backup file")
					So(cfg.dbBkFile, shouldNotExist)

					if !dangling {
						So(target, shouldExist)
					}
				})
			})
	}

	for _, kind := range storeWipeNotRegularKinds() {
		if !kind.special {
			continue
		}

		Convey("Given a development db file that is "+kind.name+", with a bbolt file kept for rollback beside "+
			"it", t, func() {
			dir := t.TempDir()
			cfg := storeConfig{
				deployment: internal.Development, wipeDevDB: true,
				dbFile: filepath.Join(dir, "data"), configuredDBFile: filepath.Join(dir, "data"),
				dbBkFile: filepath.Join(dir, testStoreBackupFile),
			}

			_, leadsTo := kind.plant(t.TempDir(), cfg.dbFile)
			plantFile(cfg.dbFile + storeWipeBoltPre)

			Convey("a wiping open fails, naming the db file as configured, and removes nothing but makes "+
				"its lock file", func() {
				before := storeDirIdentity(t, dir)

				result := openStoreBounded(ctx, cfg)
				closeOpenResult(ctx, result)

				So(result.s, ShouldBeNil)
				So(result.err, ShouldWrap, errNotStoreOrFile)

				reason := " is neither a directory, a regular file nor a symbolic link"
				if leadsTo != "" {
					reason = " leads to " + leadsTo + ", which is neither a directory nor a regular file"
				}

				So(result.err.Error(), ShouldEqual, "wipe development db "+cfg.configuredDBFile+": "+
					errNotStoreOrFile.Error()+": "+cfg.configuredDBFile+reason+"; it has been left untouched; move "+
					cfg.configuredDBFile+" aside or configure another managerdbfile, and start wr again")

				after := storeDirIdentity(t, dir)
				delete(after, filepath.Base(cfg.dbFile)+storeLockSuffix)
				So(after, ShouldResemble, before)

				if leadsTo != "" {
					So(leadsTo, shouldExist)
				}
			})
		})

		Convey("Given a development store whose backup path is "+kind.name, t, func() {
			dir := t.TempDir()
			cfg := storeConfig{
				deployment: internal.Development, wipeDevDB: true,
				dbFile: filepath.Join(dir, "data"), configuredDBFile: filepath.Join(dir, "data"),
				dbBkFile: filepath.Join(dir, testStoreBackupFile),
			}

			_, leadsTo := kind.plant(t.TempDir(), cfg.dbBkFile)

			Convey("a wiping open warns that it could not remove the backup, leaves it, and creates an empty "+
				"store", func() {
				info, err := os.Lstat(cfg.dbBkFile)
				So(err, ShouldBeNil)

				warnings := wipingOpenWarnings(ctx, cfg)

				So(warnings, ShouldContainSubstring, `msg="Failed to remove database backup file" path=`+
					cfg.dbBkFile)
				So(warnings, ShouldContainSubstring, "neither a directory nor a regular file")

				after, err := os.Lstat(cfg.dbBkFile)
				So(err, ShouldBeNil)
				So(after.Mode().Type(), ShouldEqual, info.Mode().Type())

				if leadsTo != "" {
					So(leadsTo, shouldExist)
				}
			})
		})
	}
}

// wipeDevStoreWithin returns wipeDevStore of cfg, or errStoreWipeHung if it
// does not return within storeWipeNotRegularWait, when it calls unblock, if
// not nil, so no goroutine is left behind.
func wipeDevStoreWithin(ctx context.Context, cfg storeConfig, unblock func()) error {
	done := make(chan error, 1)

	go func() { done <- wipeDevStore(ctx, cfg) }()

	err, returned := receiveUnblocking(done, storeWipeNotRegularWait, unblock)
	if !returned {
		return errStoreWipeHung
	}

	return err
}

// soOwnedInNotWithin asserts that ownedIn of name in dir, given as a regular
// file, returns within storeWipeNotRegularWait, without error, saying it is
// not a store's; if it does not return, it calls unblock, if not nil.
func soOwnedInNotWithin(dir, name string, unblock func()) {
	type result struct {
		owned bool
		err   error
	}

	done := make(chan result, 1)

	go func() {
		owned, err := ownedIn(dir, name, true)
		done <- result{owned, err}
	}()

	got, returned := receiveUnblocking(done, storeWipeNotRegularWait, unblock)
	So(returned, ShouldBeTrue)
	So(got.err, ShouldBeNil)
	So(got.owned, ShouldBeFalse)
}

// receiveUnblocking returns what done receives within wait, and true, or, if
// nothing does, false, having called unblock, if not nil, to unblock the
// sender, and waited up to wait again for it to send.
func receiveUnblocking[T any](done <-chan T, wait time.Duration, unblock func()) (T, bool) {
	var zero T

	select {
	case v := <-done:
		return v, true
	case <-time.After(wait):
	}

	if unblock == nil {
		return zero, false
	}

	unblock()

	select {
	case <-done:
	case <-time.After(wait):
	}

	return zero, false
}

func TestStoreDevWipeKeepsDirs(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	conveyUnlessRoot("Given a development db directory holding a store's wal file, in a directory wr cannot "+
		"write, as a mount point's directory cannot be removed", t, func() {
		parent := t.TempDir()
		dbFile := filepath.Join(parent, "queue.db")
		cfg := storeConfig{
			deployment: internal.Development, wipeDevDB: true, dbFile: dbFile, configuredDBFile: dbFile,
		}

		plantFile(filepath.Join(dbFile, "00000001.wal"))
		unwritableUntilEnd(parent)

		Convey("each of two wipes removes the wal file and keeps the emptied directory", func() {
			for range 2 {
				So(wipeDevStore(ctx, cfg), ShouldBeNil)
				So(dirNames(t, dbFile), ShouldBeEmpty)
			}
		})
	})

	for _, where := range []struct{ name, sub string }{
		{"both in a directory wr cannot write, as mount points' directories cannot be removed", ""},
		{"its backup directory alone in a directory wr cannot write, as a mount point's cannot be removed",
			"bkmount"},
	} {
		conveyUnlessRoot("Given a development log store holding a job, with a backup directory, "+where.name+
			", and forced backups", t, func() {
			withManualBackupTicks()

			cfg := storeWipeSeeded(ctx, t)
			cfg.wipeDevDB, cfg.forceBackups = true, true

			if where.sub != "" {
				moved := filepath.Join(filepath.Dir(cfg.dbBkFile), where.sub, testStoreBackupFile)
				So(os.Mkdir(filepath.Dir(moved), dbUnreadableDirMode), ShouldBeNil)
				So(os.Rename(cfg.dbBkFile, moved), ShouldBeNil)
				cfg.dbBkFile = moved
			}

			unwritableUntilEnd(filepath.Dir(cfg.dbBkFile))

			Convey("each of two starts wipes both, keeping their directories, makes a new store in the db "+
				"directory, and its first tick fills the backup directory", func() {
				for range 2 {
					soDevStartKeepsDirs(ctx, t, cfg, nil)
				}
			})
		})
	}

	conveyUnlessRoot("Given a development log store holding a job, with a backup directory also holding an "+
		"unreadable lost+found and an empty subdirectory, as a new filesystem's mount point does, and forced "+
		"backups", t, func() {
		withManualBackupTicks()

		cfg := storeWipeSeeded(ctx, t)
		cfg.wipeDevDB, cfg.forceBackups = true, true

		So(os.Mkdir(filepath.Join(cfg.dbBkFile, "empty"), dbUnreadableDirMode), ShouldBeNil)
		lostFound := plantUnreadableLostFound(cfg.dbBkFile)

		Convey("a start wipes the store's files from both, naming neither subdirectory as kept, makes a new "+
			"store in the db directory, and its first tick fills the backup directory", func() {
			soDevStartKeepsDirs(ctx, t, cfg, []string{"empty", lostFoundName})
			soLostFoundKept(lostFound)
		})
	})

	for _, taken := range []string{"0000ffff.ckpt", backupMarkFile, backupMarkTmpName} {
		Convey("Given a development log store holding a job, with a backup directory also holding an empty "+
			"subdirectory named "+taken+", a name a store backup writes, and forced backups", t, func() {
			withManualBackupTicks()

			cfg := storeWipeSeeded(ctx, t)
			cfg.wipeDevDB, cfg.forceBackups = true, true

			So(os.Mkdir(filepath.Join(cfg.dbBkFile, taken), dbUnreadableDirMode), ShouldBeNil)

			Convey("a start wipes the store's files from both, keeps the subdirectory, warning that it did, "+
				"and the first tick refuses the backup for holding it, changing nothing in it", func() {
				soDevStartKeepsTakenTickRefuses(ctx, t, cfg, taken)
			})

			Convey("and nothing else, a start warns that it could not remove the backup, which holds the "+
				"subdirectory and none of a store's files, keeps it, and creates an empty store", func() {
				for _, name := range dirNames(t, cfg.dbBkFile) {
					if name != taken {
						So(os.Remove(filepath.Join(cfg.dbBkFile, name)), ShouldBeNil)
					}
				}

				warnings := wipingOpenWarnings(ctx, cfg)

				So(warnings, ShouldContainSubstring, `msg="Failed to remove database backup file" path=`+
					cfg.dbBkFile)
				So(warnings, ShouldContainSubstring, "holds "+taken+"/ and none of a store's files")
				So(dirNames(t, cfg.dbBkFile), ShouldResemble, []string{taken})
			})
		})
	}

	for _, taken := range []string{backupMarkFile, backupMarkTmpName} {
		for _, kind := range []string{"non-empty subdirectory", "symbolic link"} {
			Convey("Given a development log store holding a job, with a backup directory also holding a "+kind+
				" named "+taken+", a name a store backup writes, and forced backups", t, func() {
				withManualBackupTicks()

				cfg := storeWipeSeeded(ctx, t)
				cfg.wipeDevDB, cfg.forceBackups = true, true

				path := filepath.Join(cfg.dbBkFile, taken)

				if kind == "symbolic link" {
					target := filepath.Join(t.TempDir(), "target")
					plantFileHolding(target, "not wr's")
					So(os.Symlink(target, path), ShouldBeNil)
				} else {
					plantFileHolding(filepath.Join(path, "inner"), "not wr's")
				}

				Convey("a start wipes the store's files from both, keeps it, warning that it did, and the first "+
					"tick refuses the backup for holding it, changing nothing in it", func() {
					soDevStartKeepsTakenTickRefuses(ctx, t, cfg, taken)
				})
			})
		}
	}

	conveyUnlessRoot("Given a development log store holding a job, whose db directory also holds an unreadable "+
		"lost+found, as an ext4 mount point does, with a backup directory and forced backups", t, func() {
		withManualBackupTicks()

		cfg := storeWipeSeeded(ctx, t)
		cfg.wipeDevDB, cfg.forceBackups = true, true

		lostFound := plantUnreadableLostFound(cfg.dbFile)

		Convey("each of two starts wipes the store's files, leaving lost+found and naming nothing as kept, "+
			"and makes a new store in the db directory", func() {
			for range 2 {
				soDevStartKeepsDirs(ctx, t, cfg, nil)
			}

			soLostFoundKept(lostFound)
		})
	})
}

// unwritableUntilEnd makes the directory dir one wr cannot write, so that no
// entry of it can be removed, as a mount point cannot, until the Convey block
// ends.
func unwritableUntilEnd(dir string) {
	Reset(func() { So(os.Chmod(dir, dbUnreadableDirMode), ShouldBeNil) })

	So(os.Chmod(dir, storeOpenUnwritableDirMode), ShouldBeNil)
}

// soDevStartKeepsDirs asserts that a wiping open of cfg, a development store
// with forced backups and its backup at a directory, succeeds, warning of
// nothing it kept or failed to remove, making a new empty store in the kept
// db directory, and leaves the backup directory holding only held, after
// which a first tick makes the store's backup there.
func soDevStartKeepsDirs(ctx context.Context, t *testing.T, cfg storeConfig, held []string) {
	t.Helper()

	capture := captureLogsAtLevel("warn")

	Reset(clog.ToDefault)

	result := openStoreBounded(ctx, cfg)
	So(result.err, ShouldBeNil)

	So(result.s, ShouldHaveSameTypeAs, &logStore{})

	s := result.s.(*logStore) //nolint:forcetypeassert,errcheck // asserted just above

	So(result.msg, ShouldEqual, "created new empty db file "+cfg.dbFile)
	soStoreHoldsNoJobs(s)

	logged := capture.String()
	So(logLinesContaining(logged, devWipeKeptLogMsg), ShouldBeEmpty)
	So(logLinesContaining(logged, "Failed to remove database backup file"), ShouldBeEmpty)

	if held == nil {
		So(dirNames(t, cfg.dbBkFile), ShouldBeEmpty)
	} else {
		So(dirNames(t, cfg.dbBkFile), ShouldResemble, held)
	}

	addIncTestJobs(ctx, s, "dev start keeps dirs", 2)
	So(s.backupTick(), ShouldBeNil)
	So(s.close(ctx), ShouldBeNil)

	So(dirNames(t, cfg.dbBkFile), ShouldContain, storeVersionFile)
}

// soDevStartKeepsTakenTickRefuses asserts that a wiping open of cfg, a
// development store with forced backups and its backup at a directory holding
// something other than a regular file under taken, a name a store backup
// writes, makes a new empty store, keeps taken alone in the backup, warning
// that it did, and that the store's first tick is errBackupNameTaken, leaving
// everything in the backup as it was.
func soDevStartKeepsTakenTickRefuses(ctx context.Context, t *testing.T, cfg storeConfig, taken string) {
	t.Helper()

	capture := captureLogsAtLevel("warn")

	Reset(clog.ToDefault)

	result := openStoreBounded(ctx, cfg)
	So(result.err, ShouldBeNil)
	So(result.s, ShouldHaveSameTypeAs, &logStore{})

	s := result.s.(*logStore) //nolint:forcetypeassert,errcheck // asserted just above
	soStoreHoldsNoJobs(s)

	So(capture.String(), ShouldContainSubstring, `msg="`+devWipeKeptLogMsg+`" path=`+cfg.dbBkFile+
		` files=[`+taken+`]`)
	So(dirNames(t, cfg.dbBkFile), ShouldResemble, []string{taken})

	before := dirTree(t, cfg.dbBkFile)

	addIncTestJobs(ctx, s, "dev start keeps taken entry", 1)
	So(s.backupTick(), ShouldWrap, errBackupNameTaken)
	So(dirTree(t, cfg.dbBkFile), ShouldResemble, before)
	So(s.close(ctx), ShouldBeNil)
}

// dirTree returns, for each entry under the directory dir, not following
// symbolic links, its path relative to dir, its type, and a regular file's
// size or a symbolic link's target.
func dirTree(t *testing.T, dir string) []string {
	t.Helper()

	var tree []string

	So(filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}

		var detail string

		switch {
		case entry.Type().IsRegular():
			info, erri := entry.Info()
			if erri != nil {
				return erri
			}

			detail = strconv.FormatInt(info.Size(), 10)
		case entry.Type()&fs.ModeSymlink != 0:
			if detail, err = os.Readlink(path); err != nil {
				return err
			}
		}

		tree = append(tree, fmt.Sprintf("%s %s %s", rel, entry.Type(), detail))

		return nil
	}), ShouldBeNil)

	return tree
}
