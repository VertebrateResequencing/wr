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
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"testing"
	"time"

	"github.com/VertebrateResequencing/wr/internal"
	jqs "github.com/VertebrateResequencing/wr/jobqueue/scheduler"
	. "github.com/smartystreets/goconvey/convey"
)

// testStoreEnv names the env var that picks the store kind forEachStore runs.
const testStoreEnv = "WR_TEST_STORE"

// testStoreBackupFile is the name of the backup file openTestStore configures.
const testStoreBackupFile = "queue.db.bak"

// errNoLiveRecord is rewriteStoredLiveJob's error for a key with no live record.
var errNoLiveRecord = errors.New("no live record")

// errNoStoreFileOpener is openStoreFileInspector's error when no store kind
// has registered an opener.
var errNoStoreFileOpener = errors.New("no store file opener is registered")

// storeInspectTestFile is this file, which spec A2 says reaches no bbolt.
const storeInspectTestFile = "store_inspect_test.go"

// storeConvertTestFile holds the converter's tests, which may reach bbolt as
// the converter keeps a bbolt reader (spec F5).
const storeConvertTestFile = "store_convert_test.go"

// boltReachPattern is how spec A2 acceptance test 3 finds a test file that
// reaches bbolt directly.
var boltReachPattern = regexp.MustCompile(`\.bolt\.|\*bolt\.Tx|bolt\.Open`)

// seedArchivers is how many archives seedArchivedJobs has in flight at once, so
// that the store can fold them into few writes.
const seedArchivers = 512

// storeInspector is how a test looks at what a store holds, whatever the store,
// so that one test can run against every store kind (see forEachStore).
type storeInspector interface {
	liveJob(key string) (*Job, bool, error)     // latest durable spec+state
	completeJob(key string) (*Job, bool, error) // from history (+overlay)
	count(kind recordKind) (int, error)
	forceBackup() error // synchronous; returns after the backup is written
	flush() error       // waits until every queued write is durable
}

// storeFileOpeners each open the files of one store kind at a path, read-only,
// returning an inspector over them and a func that closes them, or an error if
// the files are not of that kind. Each kind's inspector file adds its opener in
// an init func, so that openStoreFileInspector, and the tests that use it,
// build without any one kind's file.
var storeFileOpeners []func(path string) (storeInspector, func() error, error) //nolint:gochecknoglobals

// recordKind is a kind of stored record that storeInspector.count counts.
type recordKind uint8

const (
	kindLive recordKind = iota
	kindComplete
	kindStdOut
	kindStdErr
	kindEnv
	kindLimit
	kindStat
)

// inspectedCount is inspector.count(kind), asserting it succeeded.
func inspectedCount(inspector storeInspector, kind recordKind) int {
	n, err := inspector.count(kind)
	So(err, ShouldBeNil)

	return n
}

// inspectorOf returns s as a storeInspector. Every store kind is one in tests.
func inspectorOf(s store) storeInspector {
	inspector, ok := s.(storeInspector)
	if !ok {
		panic(fmt.Sprintf("store %T is not a storeInspector", s))
	}

	return inspector
}

// openStoreFileInspector opens the store files at path, such as a stopped
// manager's database or a backup of one, read-only, and returns an inspector
// over them along with a func that closes them. Close it before anything else
// needs to open path. It tries each store kind's opener in turn, so the files
// pick the kind.
func openStoreFileInspector(path string) (storeInspector, func() error, error) {
	if len(storeFileOpeners) == 0 {
		return nil, nil, errNoStoreFileOpener
	}

	errs := make([]error, 0, len(storeFileOpeners))

	for _, open := range storeFileOpeners {
		inspector, closeFiles, err := open(path)
		if err == nil {
			return inspector, closeFiles, nil
		}

		errs = append(errs, err)
	}

	return nil, nil, errors.Join(errs...)
}

func TestStoreInspector(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	forEachStore(t, func(kind storeKind) {
		Convey(fmt.Sprintf("Given a fresh %s store with 3 jobs added and 1 of them archived", storeKindName(kind)),
			t, func() {
				s, dir := openTestStore(t, ctx, kind)
				inspector := inspectorOf(s)

				jobs := []*Job{
					testDBJob("echo inspect 1", "inspect"),
					testDBJob("echo inspect 2", "inspect"),
					testDBJob("echo inspect 3", "inspect"),
				}
				_, err := s.storeNewJobsGuarded(ctx, jobs, false, nil)
				So(err, ShouldBeNil)

				archived := jobs[0]
				archived.State = JobStateComplete
				archived.Exited = true
				archived.EndTime = time.Now()
				_, err = s.archiveCompletion(archived.Key(), archived)
				So(err, ShouldBeNil)
				So(inspector.flush(), ShouldBeNil)

				Convey("it counts 2 live and 1 complete, and the archived key is not live", func() {
					So(inspectedCount(inspector, kindLive), ShouldEqual, 2)
					So(inspectedCount(inspector, kindComplete), ShouldEqual, 1)

					_, live, errl := inspector.liveJob(archived.Key())
					So(errl, ShouldBeNil)
					So(live, ShouldBeFalse)

					stored, live, errl := inspector.liveJob(jobs[1].Key())
					So(errl, ShouldBeNil)
					So(live, ShouldBeTrue)
					So(stored.Cmd, ShouldEqual, jobs[1].Cmd)

					complete, found, errc := inspector.completeJob(archived.Key())
					So(errc, ShouldBeNil)
					So(found, ShouldBeTrue)
					So(complete.Cmd, ShouldEqual, archived.Cmd)
					So(complete.State, ShouldEqual, JobStateComplete)

					_, found, errc = inspector.completeJob(jobs[1].Key())
					So(errc, ShouldBeNil)
					So(found, ShouldBeFalse)
				})

				Convey("a forced backup holds what the store held when it was made", func() {
					So(inspector.forceBackup(), ShouldBeNil)

					backup, closeBackup, errb := openStoreFileInspector(filepath.Join(dir, testStoreBackupFile))
					So(errb, ShouldBeNil)

					defer func() { So(closeBackup(), ShouldBeNil) }()

					So(inspectedCount(backup, kindLive), ShouldEqual, 2)
					So(inspectedCount(backup, kindComplete), ShouldEqual, 1)
				})
			})

		Convey(fmt.Sprintf("Given a %s store, a job that exited 1 with both std streams and one with only stdout",
			storeKindName(kind)), t, func() {
			s, _ := openTestStore(t, ctx, kind)
			inspector := inspectorOf(s)

			job := testDBJob("echo inspect std", "inspect")
			outOnly := testDBJob("echo inspect stdout only", "inspect")
			_, err := s.storeNewJobsGuarded(ctx, []*Job{job, outOnly}, false, nil)
			So(err, ShouldBeNil)

			for _, failed := range []*Job{job, outOnly} {
				failed.State = JobStateBuried
				failed.Exited = true
				failed.Exitcode = 1
			}

			So(s.updateJobAfterExitDurable(job, []byte("o"), []byte("e"), false), ShouldBeNil)
			So(s.updateJobAfterExitDurable(outOnly, []byte("o2"), nil, false), ShouldBeNil)

			Convey("once flushed, 2 stdouts and 1 stderr are stored and retrieveJobStd returns both streams", func() {
				So(inspector.flush(), ShouldBeNil)
				So(inspectedCount(inspector, kindStdOut), ShouldEqual, 2)
				So(inspectedCount(inspector, kindStdErr), ShouldEqual, 1)

				stdo, stde := s.retrieveJobStd(ctx, job.Key())
				So(string(stdo), ShouldEqual, "o")
				So(string(stde), ShouldEqual, "e")
			})
		})
	})
}

// forEachStore runs fn once for the store kind named by the WR_TEST_STORE env
// var ("log", the default and, since bbolt was retired (spec F5), the only
// kind), or for every kind when it is "all". An unknown kind fails the test.
func forEachStore(t *testing.T, fn func(kind storeKind)) {
	t.Helper()

	for _, kind := range testStoreKinds(t) {
		fn(kind)
	}
}

// testStoreKinds returns the store kinds WR_TEST_STORE selects.
func testStoreKinds(t *testing.T) []storeKind {
	t.Helper()

	switch name := os.Getenv(testStoreEnv); name {
	case "", "log", "all":
		return []storeKind{storeKindLog}
	default:
		t.Fatalf("%s=%q: want log or all", testStoreEnv, name)
	}

	return nil
}

// storeKindName returns the WR_TEST_STORE name of kind.
func storeKindName(storeKind) string {
	return "log"
}

// openTestStore opens a fresh store of the given kind in a temporary directory,
// closed when the Convey block ends, and returns it with its directory.
func openTestStore(t *testing.T, ctx context.Context, kind storeKind) (store, string) {
	t.Helper()

	dir := t.TempDir()
	s := openStoreIn(ctx, kind, dir)

	Reset(func() { So(s.close(ctx), ShouldBeNil) })

	return s, dir
}

// openStoreIn opens a store of the given kind on the database files in dir,
// creating them if they do not exist. The caller closes it.
func openStoreIn(ctx context.Context, kind storeKind, dir string) store {
	s, _, err := openStore(ctx, storeConfig{
		dbFile:     filepath.Join(dir, "queue.db"),
		dbBkFile:   filepath.Join(dir, testStoreBackupFile),
		deployment: internal.Development,
		kind:       kind,
	})
	So(err, ShouldBeNil)

	return s
}

func testDBJob(cmd, repGroup string) *Job {
	return &Job{
		Cmd:      cmd,
		Cwd:      testCwd,
		ReqGroup: "db_test",
		Requirements: &jqs.Requirements{
			RAM:   10,
			Time:  time.Second,
			Cores: 1,
		},
		RepGroup: repGroup,
	}
}

// inspector returns s's store as a storeInspector.
func (s *Server) inspector() storeInspector {
	return inspectorOf(s.db)
}

// storedLiveJobState is the State of storedLiveJob.
func storedLiveJobState(t *testing.T, inspector storeInspector, key string) JobState {
	t.Helper()

	return storedLiveJob(t, inspector, key).State
}

// storedLiveJob returns the job stored live under key, with its latest durable
// state, as recovery would read it, failing the test if there is none.
func storedLiveJob(t *testing.T, inspector storeInspector, key string) *Job {
	t.Helper()

	job, found, err := inspector.liveJob(key)
	if err != nil {
		t.Fatalf("could not read the live job: %v", err)
	}

	if !found {
		t.Fatalf("no live job stored under %s", key)
	}

	return job
}

// TestBoltOnlyTests covers spec A2 acceptance test 3 in its final form: the
// test files that reached bbolt (boltOnlyTests) went with it in Phase 2 (spec
// F5), so only the converter's tests do.
func TestBoltOnlyTests(t *testing.T) {
	if runnermode || servermode {
		return
	}

	Convey("Only the converter's tests reach bbolt directly, now that the tests that did were deleted with it "+
		"(spec F5), and this file is not one", t, func() {
		paths, err := filepath.Glob("*_test.go")
		So(err, ShouldBeNil)
		So(paths, ShouldNotBeEmpty)

		var reaching []string

		for _, path := range paths {
			content, errr := os.ReadFile(path)
			So(errr, ShouldBeNil)

			if boltReachPattern.Match(content) {
				reaching = append(reaching, path)
			}
		}

		So(reaching, ShouldResemble, []string{storeConvertTestFile})
		So(reaching, ShouldNotContain, storeInspectTestFile)
	})
}

// rewriteStoredLiveJob reads the live job stored under key as recovery would,
// lets change alter it, and stores the result as the job's full live record
// through the server's store, without touching the job the server holds in
// memory: what a crash between two of the job's writes can leave on disk.
func rewriteStoredLiveJob(s *Server, key string, change func(*Job)) error {
	job, live, err := s.inspector().liveJob(key)
	if err != nil {
		return err
	}

	if !live {
		return fmt.Errorf("%w: %s", errNoLiveRecord, key)
	}

	change(job)

	return s.db.updateJobAfterChangeDurable(job)
}

// seedArchivedJobs gives config's database an archived history: it opens the
// store there, adds jobs, calls afterAdd (if not nil) to change any of them,
// archives each of them as it then is, folds them into the log store's history
// as its folder would soon after, so the history is an old one, and closes the
// store. The log store's open history segment holds them, not yet sealed.
func seedArchivedJobs(ctx context.Context, config ServerConfig, jobs []*Job, afterAdd func()) {
	seedArchivedJobsSealing(ctx, config, jobs, afterAdd, false)
}

// seedArchivedJobsSealing is seedArchivedJobs, also sealing the log store's
// open history segment once it has folded them if seal, as its folder would in
// time.
func seedArchivedJobsSealing(ctx context.Context, config ServerConfig, jobs []*Job, afterAdd func(), seal bool) {
	s, _, err := openStore(ctx, storeConfig{
		dbFile: config.DBFile, dbBkFile: config.DBFileBackup, deployment: internal.Development,
	})
	So(err, ShouldBeNil)

	_, err = s.storeNewJobsGuarded(ctx, jobs, false, nil)
	So(err, ShouldBeNil)

	if afterAdd != nil {
		afterAdd()
	}

	So(archiveJobsInStore(s, jobs), ShouldBeNil)

	if folder, ok := s.(*logStore); ok {
		So(folder.foldNow(), ShouldBeNil)

		if seal {
			So(folder.sealNow(), ShouldBeNil)
		}
	}

	So(s.close(ctx), ShouldBeNil)
}

// archiveJobsInStore archives each of jobs in s as it is, seedArchivers at a
// time.
func archiveJobsInStore(s store, jobs []*Job) error {
	work := make(chan *Job)
	errs := make(chan error, seedArchivers)

	for range seedArchivers {
		go func() {
			var first error

			for job := range work {
				if _, err := s.archiveCompletion(job.Key(), job); err != nil && first == nil {
					first = err
				}
			}

			errs <- first
		}()
	}

	for _, job := range jobs {
		work <- job
	}

	close(work)

	var first error

	for range seedArchivers {
		if err := <-errs; err != nil && first == nil {
			first = err
		}
	}

	return first
}

// testDBArchivedJob builds a job ready to be archived: it has its end state
// (StartTime, EndTime, exit status and peak usage) populated so archiveJob can
// record stats and the end-time index.
func testDBArchivedJob(cmd, repGroup string, endTime time.Time) *Job {
	job := testDBJob(cmd, repGroup)
	job.State = JobStateComplete
	job.Exited = true
	job.StartTime = endTime.Add(-time.Second)
	job.EndTime = endTime
	job.PeakRAM = 10
	job.PeakDisk = 1
	job.CPUtime = time.Second

	return job
}

// archivedDecodeCounter is a store that counts the complete jobs it decodes in
// full from its history.
type archivedDecodeCounter interface {
	archivedDecodeCount() uint64
}

// archivedDecodeCount returns how many complete jobs s's store has decoded in
// full from its history.
func (s *Server) archivedDecodeCount() uint64 {
	counter, ok := s.db.(archivedDecodeCounter)
	if !ok {
		panic(fmt.Sprintf("store %T does not count its archived decodes", s.db))
	}

	return counter.archivedDecodeCount()
}
