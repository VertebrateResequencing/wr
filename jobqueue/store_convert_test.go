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
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/VertebrateResequencing/wr/internal"
	"github.com/VertebrateResequencing/wr/jobqueue/wal"
	. "github.com/smartystreets/goconvey/convey"
	"github.com/ugorji/go/codec"
	bolt "go.etcd.io/bbolt"
	berrors "go.etcd.io/bbolt/errors"
)

// downgradeBoltOpenTimeout is the bbolt open timeout C7 test 4 uses, as a
// downgraded wr's initDB would bound its open.
const downgradeBoltOpenTimeout = time.Second

const (
	// convertRG1, convertRG2 and convertDupRG are the rep groups of the
	// conversion fixture's jobs, convertDupRG being one its jobs are looked up
	// under again; convertNeverRG is never added.
	convertRG1     = "convert-rg1"
	convertRG2     = "convert-rg2"
	convertDupRG   = "convert-rg-dup"
	convertNeverRG = "convert-rg-never"

	// convertMovedFromRG is the rep group the fixture's moved job completes
	// under first, before a modify moves it to convertMovedToRG, where it
	// completes again, leaving convertMovedFromRG an end time and no
	// rglookup.
	convertMovedFromRG = "convert-rg-moved-from"
	convertMovedToRG   = "convert-rg-moved-to"

	// convertDepGroup is the dep group of the fixture's parent job, which its
	// child depends on, and convertNeverDepGroup one never added.
	convertDepGroup      = "convert-dg"
	convertNeverDepGroup = "convert-dg-never"

	// convertOldDepGroup is the dep group the fixture's redepended jobs
	// depended on when they completed, before modifies made one a job of
	// another key depending on nothing and the other, keeping its key, depend
	// on convertNewDepGroup instead.
	convertOldDepGroup = "convert-dg-old"
	convertNewDepGroup = "convert-dg-new"

	// convertLimitGroup is the fixture's limit group.
	convertLimitGroup = "convert-limit"

	// convertNeverKey is a job key the fixture never holds.
	convertNeverKey = "0123456789abcdef0123456789abcdef"

	// convertProgressJobs is how many complete jobs the progress fixture holds:
	// enough that the sidecar is written at progress points between 0 and the
	// total, as it is every dbUpgradeProgressEntries jobs.
	convertProgressJobs = 2*dbUpgradeProgressEntries + 1

	// convertBufferedLiveJobs is how many live jobs the live write error
	// fixture holds: enough that their records overflow the checkpoint's write
	// buffer many times over, so a write error surfaces while step 4 adds them
	// rather than when it flushes the checkpoint after.
	convertBufferedLiveJobs = 3000

	// convertPreSuffix follows dbFile in what E1 names its pre name in tests,
	// which build with no ServerVersion.
	convertPreSuffix = storeBoltPreInfix + "dev"

	// convertDBName is the name of the conversion tests' dbFile.
	convertDBName = "queue.db"

	// convertPreName and convertLockName are the names of the conversion
	// tests' dbFile's pre name and lock.
	convertPreName  = convertDBName + convertPreSuffix
	convertLockName = convertDBName + storeLockSuffix

	// convertForeignContent is what tests put at dbFile as a file the store
	// never wrote.
	convertForeignContent = "precious user data\n"

	// boltFaultInPage is how far into a page tests put a byte that cannot be
	// read: past the first 512 bytes, so only a read of the whole 4KiB bbolt
	// reads there covers it.
	boltFaultInPage = 0xF00

	// boltFaultExtendedSize is the size tests extend a bbolt file to, so that
	// bbolt looks for its second meta page up to 16MiB, but not at 32MiB.
	boltFaultExtendedSize = 40 << 20
)

const (
	// these are the upgrade lines an operator must be able to find in the manager
	// log at the default log level.
	dbUpgradeStartLogMatch     = `msg="database upgrade started"`
	dbUpgradeStepStartLogMatch = `msg="database upgrade step started"`
	dbUpgradeStepDoneLogMatch  = `msg="database upgrade step complete"`
	dbUpgradeDoneLogMatch      = `msg="database upgrade complete"`

	// dbUpgradeProgressLogMatch is the per-progress-point line, which must NOT
	// reach that log for every point: a real rebuild processes millions of
	// entries.
	dbUpgradeProgressLogMatch = `msg="database upgrade progress"`

	// dbUpgradeStillRunningLogMatch is the line that does reach it while a phase
	// is running, at most once per dbUpgradeLogInterval. It carries its own
	// message so that a default-level log cannot be mistaken for one line per
	// progress point.
	dbUpgradeStillRunningLogMatch = `msg="database upgrade step still running"`

	// dbUpgradeRateLimitPoints is how many progress points
	// TestDBUpgradeProgressLogRateLimit drives through the reporter, and
	// dbUpgradeRateLimitPointsPerInterval is how many of them it packs into each
	// dbUpgradeLogInterval. At dbUpgradeProgressEntries entries per point that is
	// a million-entry rebuild, the scale at which the difference between "once per
	// interval" and "once per point" is the difference between a readable log and
	// a flooded one.
	dbUpgradeRateLimitPoints            = 100
	dbUpgradeRateLimitPointsPerInterval = 4
)

// fifoOpenWait bounds the wait for an open of a FIFO at dbFile, which
// returns at once unless it blocks opening the FIFO for a writer that never
// comes.
const fifoOpenWait = 10 * time.Second

// errConvertTestCrash is what a convert hook returns to stop a conversion
// where it is, as a crash there would.
var errConvertTestCrash = errors.New("test crash")

// dbcompat fixture constants and helpers, for the conversion tests below of
// the golden bbolt fixture (see testdata/README.md).
const (
	// dbcompatFixture is the committed golden DB produced by pre-removal code.
	dbcompatFixture = "testdata/dbcompat/db.golden"

	// dbcompatCompleteRepGroup holds the two archived (complete) fixture jobs.
	dbcompatCompleteRepGroup = "reliable2-dbcompat-complete"

	// dbcompatIncompleteRepGroup holds the two incomplete fixture jobs left in
	// jobslive, each carrying non-empty WaitingForDepGroups and
	// LimitGroupsForDisplay.
	dbcompatIncompleteRepGroup = "reliable2-dbcompat-incomplete"

	// dbcompatCompleteCount and dbcompatIncompleteCount are the known job counts
	// baked into the fixture.
	dbcompatCompleteCount   = 2
	dbcompatIncompleteCount = 2

	// dbcompatIncompleteCmd1 is the Cmd of the first incomplete fixture job (see
	// testdata/dbcompat/gen.go). Because those jobs set neither CwdMatters nor any
	// mounts, Cmd alone fixes their Job.Key(), so it lets a test address a key
	// that recovery has not yet restored during the recovery window.
	dbcompatIncompleteCmd1 = "true 3"
)

// errNoDependentsQuery is storeDependentJobs' error for a store it does not
// know the dependents query of.
var errNoDependentsQuery = errors.New("no dependents query")

// The bbolt fixtures in boltFixtureDir were each written through the bbolt
// store, or as raw bbolt records, by the tests that use them, before wr
// retired bbolt (spec F5); testdata/README.md says what each holds. Their
// bbolt store's answers, where a test compares a conversion with them, were
// recorded with them.
const (
	boltFixtureDir = "testdata/bolt"

	// boltFixtureConvert holds, as written through the bbolt store, live jobs
	// (a dep group parent and its child, one reserved with a run-state record,
	// one running with a rerun mark, one failed with std), completed jobs (one
	// kept live to run again, and one completed, moved to another rep group by
	// a modify and completed again), two jobs depending on convertOldDepGroup,
	// archived, put back and modified, one into a job of another key
	// depending on nothing and the other, keeping its key, to depend on
	// convertNewDepGroup, an env, a limit, learned-requirement samples and rep
	// group lookups of a live and a complete job under another rep group; and
	// then, as a raw record, a completed job that no rglookup names, as no wr
	// writes but a conversion must keep. boltFixtureConvertAnswers holds its
	// keys, envs and req groups, and convertAnswers of it as the bbolt store
	// gave them.
	boltFixtureConvert        = "convert.bolt"
	boltFixtureConvertAnswers = "convert.json"

	// boltFixtureRestore holds what seedRestoreJobs(ctx, s, "bolt backup")
	// stores, and boltFixtureOneJob one live job.
	boltFixtureRestore = "restore.bolt"
	boltFixtureOneJob  = "one-job.bolt"

	// boltFixtureArchivedDependents holds newArchivedDependentsJobs' m, d, e
	// and k, added and archived; boltFixtureLiveDependent its d, live.
	boltFixtureArchivedDependents = "archived-dependents.bolt"
	boltFixtureLiveDependent      = "live-dependent.bolt"

	// boltFixtureModifyLookups holds TestStoreConvertKeyChangingModify's job,
	// completed and put back live; boltFixturePreUpgrade
	// TestStoreConvertPreUpgradeDB's parent and child, with a retired dep group
	// index entry and no depgroups or jobLookupEntries bucket; and
	// boltFixtureReserved "echo reopened release" of rep group c5, reserved
	// through reserveRunState with Attempts 0.
	boltFixtureModifyLookups = "modify-lookups.bolt"
	boltFixturePreUpgrade    = "pre-upgrade.bolt"
	boltFixtureReserved      = "reserved.bolt"
)

// convertFixtureT0 is the time boltFixtureConvert's job times count from.
var convertFixtureT0 = time.Unix(1_750_000_000, 0) //nolint:gochecknoglobals // a test constant

// boltSizeStatCause is what a free-space check that cannot find the bbolt
// file's size says failed (see failBoltSizeStat).
const boltSizeStatCause = "finding its size"

// envConvertFaultChild makes TestStoreConvertTruncatedBoltChild (the child
// half of TestStoreConvertTruncatedBolt) run the scenario it names instead of
// skipping.
const envConvertFaultChild = "WR_TEST_CONVERT_FAULT_CHILD"

const (
	// convertFaultTruncated is a bbolt file at dbFile cut short of its meta's
	// high-water mark.
	convertFaultTruncated = "truncated"

	// convertFaultTruncatedAside is a conversion that crashed after step 3,
	// whose bbolt file at its pre name is then cut short.
	convertFaultTruncatedAside = "truncated-aside"

	// convertFaultTruncatedInBuild is a bbolt file cut short while step 4
	// reads it, so that step 4 reads a page past its end.
	convertFaultTruncatedInBuild = "truncated-in-build"

	// convertFaultTruncatedBucketInBuild is convertFaultTruncatedInBuild of a
	// bbolt file written with no small transactions, so that the page past
	// its end that step 4 reads is a bucket's, read by bbolt's own code.
	convertFaultTruncatedBucketInBuild = "truncated-bucket-in-build"

	// convertFaultTruncatedBackup is a bbolt backup at dbFile + ".bk", with
	// no dbFile, cut short of its meta's high-water mark.
	convertFaultTruncatedBackup = "truncated-backup"

	// convertFaultCutPages is how many pages short of its high-water mark a
	// truncated bbolt file is cut.
	convertFaultCutPages = 10

	// convertFaultJobs is how many completed jobs a truncatable bbolt file
	// holds before its last, large one.
	convertFaultJobs = 2000

	// convertFaultSmallTxs is how many transactions, each adding a small
	// completed job, a truncatable bbolt file has between its first and its
	// last: bbolt reuses pages they free, so the pages step 0 reads stay
	// before those its last transaction adds at the file's end, which are the
	// large job's alone. With none, its last transaction also writes the
	// pages of the buckets above that job at the end.
	convertFaultSmallTxs = 3

	// convertFaultBigCmd is the size of the Cmd of a truncatable bbolt file's
	// last job, whose overflow pages are the file's last.
	convertFaultBigCmd = 64 << 10

	// convertFaultChildOutputTail is how much of a failed child's output the
	// parent reports.
	convertFaultChildOutputTail = 8 << 10
)

func TestStoreDowngradedWrRefusesStoreDirectory(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a closed log store directory", t, func() {
		cfg, _ := logStoreOpenConfig(t)
		s, _ := seededLogStore(ctx, cfg)
		So(s.close(ctx), ShouldBeNil)

		before := storeDirIdentity(t, cfg.dbFile)

		Convey("opening it as bbolt, as a downgraded wr does, is refused as unreadable, changing nothing", func() {
			opened, err := bolt.Open(cfg.dbFile, dbFilePermission, &bolt.Options{Timeout: downgradeBoltOpenTimeout})
			if opened != nil {
				So(opened.Close(), ShouldBeNil)
			}

			So(opened, ShouldBeNil)
			So(err, ShouldWrap, syscall.EISDIR)
			So(openErrorThatIsNotCorruption(err, cfg.dbFile), ShouldWrap, ErrDBUnreadable)
			So(storeDirIdentity(t, cfg.dbFile), ShouldResemble, before)
		})
	})
}

// TestDBUpgradeFinishCompletesPhase proves finishing a successful upgrade
// completes its last phase, logging that.
func TestDBUpgradeFinishCompletesPhase(t *testing.T) {
	ctx := context.Background()

	Convey("Given an upgrade whose last phase was not completed, finishing it logs the step complete", t, func() {
		r := newDBUpgradeReporter(ctx, filepath.Join(t.TempDir(), "db"))

		var warned []string

		r.warn = func(msg string, _ ...any) { warned = append(warned, msg) }
		r.info = func(string, ...any) {}

		r.startPhase("converting", "jobs")
		r.finish(nil)

		So(strings.Join(warned, "|"), ShouldContainSubstring, "database upgrade step complete")
	})
}

// shouldBeRunStateRunning passes if actual, a *Job, holds runningRunState's run
// state.
func shouldBeRunStateRunning(actual any, _ ...any) string {
	job, ok := actual.(*Job)
	if !ok || job == nil {
		return "expected a *Job"
	}

	if job.State != JobStateRunning || job.Attempts != 5 || job.Host != "h1" || job.Pid != 7 {
		return fmt.Sprintf("expected running, attempt 5, on h1 as pid 7; got %s, attempt %d, on %q as pid %d",
			job.State, job.Attempts, job.Host, job.Pid)
	}

	return ""
}

// shouldBeAsLive passes if actual, a *Job, holds the run state of a ready job
// never attempted, as convertRunStateFixture's live records say.
func shouldBeAsLive(actual any, _ ...any) string {
	job, ok := actual.(*Job)
	if !ok || job == nil {
		return "expected a *Job"
	}

	if job.State != JobStateReady || job.Attempts != 0 || job.Host != "" || job.Pid != 0 {
		return fmt.Sprintf("expected ready, attempt 0, on no host as pid 0; got %s, attempt %d, on %q as pid %d",
			job.State, job.Attempts, job.Host, job.Pid)
	}

	return ""
}

// lastBoltSecondMetaByte is a byte bbolt reads only at the last place it
// looks for the second meta page of a file of size bytes: boltFaultInPage
// bytes into the largest of the page sizes it tries, 1KiB to 16MiB, more
// than 1KiB before the file's end. No earlier read covers it, as each reads
// 4KiB at half the offset of the next.
func lastBoltSecondMetaByte(size int64) int64 {
	last := int64(boltMinPageSize)

	for last<<1 <= boltMaxPageSize && last<<1 < size-boltMinPageSize {
		last <<= 1
	}

	return last + boltFaultInPage
}

// failFreeSpace makes every look at a filesystem's free space fail with EIO
// until the Convey block ends.
func failFreeSpace() {
	hook := func(string) (uint64, error) { return 0, syscall.EIO }

	Reset(func() { storeFreeSpaceHook.Store(nil) })

	storeFreeSpaceHook.Store(&hook)
}

// failBoltSizeStat makes every stat of a bbolt file for its size before a
// conversion fail with EIO, naming the file, until the Convey block ends.
func failBoltSizeStat() {
	hook := func(path string) (fs.FileInfo, error) { //nolint:unparam // the hook's type
		return nil, &fs.PathError{Op: "stat", Path: path, Err: syscall.EIO}
	}

	Reset(func() { boltSizeStatHook.Store(nil) })

	boltSizeStatHook.Store(&hook)
}

// convertFixture is what writeConvertFixture stored, for asking both stores
// about it.
type convertFixture struct {
	keys      []string
	envKeys   []string
	reqGroups []string
	t0        time.Time
}

// writeConvertFixture copies boltFixtureConvert to dbFile and returns what it
// holds.
func writeConvertFixture(dbFile string) convertFixture {
	copyBoltFixtureTo(boltFixtureConvert, dbFile)

	a := readBoltConvertAnswers()

	return convertFixture{keys: a.Keys, envKeys: a.EnvKeys, reqGroups: a.ReqGroups, t0: convertFixtureT0}
}

func TestStoreConvert(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a bbolt DB built by the bbolt store with live, run-state, rerun-marked, failed, complete, "+
		"kept-live and looked-up jobs, an env, a limit and samples", t, func() {
		dir := t.TempDir()
		dbFile := filepath.Join(dir, convertDBName)
		f := writeConvertFixture(dbFile)
		original := sha256Of(dbFile)
		fromBolt := boltAnswers()

		Convey("when the manager starts, dbFile becomes a store answering every query as bbolt does, and the "+
			"bbolt file is kept at its pre name unchanged (E1 tests 1 and 6)", func() {
			So(convertedAnswers(ctx, dbFile, f), ShouldResemble, fromBolt)
			soConvertedToSegments(dbFile+convertPreSuffix, dbFile)

			info, err := os.Stat(dbFile)
			So(err, ShouldBeNil)
			So(info.IsDir(), ShouldBeTrue)
			So(sha256Of(dbFile+convertPreSuffix), ShouldEqual, original)

			_, err = os.Stat(filepath.Join(dbFile, storeConvertSourceFile))
			So(err, ShouldWrap, os.ErrNotExist)
			So(besideDBFile(dbFile), ShouldResemble, []string{convertDBName, convertPreName, convertLockName})

			Convey("and a second start opens the store without converting again", func() {
				So(convertedAnswers(ctx, dbFile, f), ShouldResemble, fromBolt)
				So(sha256Of(dbFile+convertPreSuffix), ShouldEqual, original)
			})
		})

		Convey("when converted with a segment sealed after each record, the store answers every query as bbolt "+
			"does from many segments", func() {
			logHistSegmentBytes.Store(1)
			Reset(func() { logHistSegmentBytes.Store(0) })

			So(convertedAnswers(ctx, dbFile, f), ShouldResemble, fromBolt)
			soConvertedToSegments(dbFile+convertPreSuffix, dbFile)

			numbers, err := histSegmentNumbers(dbFile)
			So(err, ShouldBeNil)
			So(len(numbers), ShouldBeGreaterThan, len(f.keys))
		})

		Convey("when a learned-requirement bucket also holds a key of a sample's length with no delimiter "+
			"before its value, which no wr writes, the conversion skips it, as no load of a req group could "+
			"read it", func() {
			const badGroup = "convert-no-delimiter"

			key := badGroup + strings.Repeat("-", len(dbDelimiter)) + fmt.Sprintf("%*d", reqStatValueDigits, 4242)
			putBoltValue(dbFile, bucketJobRAM, key, []byte("4242"))

			So(convertedAnswers(ctx, dbFile, f), ShouldResemble, fromBolt)

			x, err := loadHistIndex(dbFile)
			So(err, ShouldBeNil)

			for kind := range histSampleKinds {
				So(x.sampleValues(badGroup, kind), ShouldBeEmpty)
			}
		})

		conveyUnlessRoot("when dbFile is read-only, the manager opens it read-only, converts it, and keeps it "+
			"at its pre name unchanged", func() {
			So(os.Chmod(dbFile, 0o444), ShouldBeNil)

			So(convertedAnswers(ctx, dbFile, f), ShouldResemble, fromBolt)
			So(sha256Of(dbFile+convertPreSuffix), ShouldEqual, original)
			So(besideDBFile(dbFile), ShouldResemble, []string{convertDBName, convertPreName, convertLockName})
		})

		Convey("when the conversion stops at a crash point and the manager starts again, the store is as an "+
			"uninterrupted conversion's and the bbolt file is unchanged (E1 test 3)", func() {
			for _, c := range []struct {
				name  string
				point convertPoint
				nth   int
			}{
				{"in step 2 before SOURCE is written", convertAtCreating, 1},
				{"after step 2", convertAtCreated, 1},
				{"after step 3", convertAtRenamed, 1},
				{"mid step 4", convertAtJob, 4},
				{"before step 5", convertAtBuilt, 1},
				{"in step 5 before the rename", convertAtPublishing, 1},
				{"after step 5's rename, before SOURCE is deleted", convertAtPublished, 1},
			} {
				Convey(c.name, func() {
					crashConvertAt(c.point, c.nth)

					_, _, err := openStore(ctx, convertStoreConfig(dbFile))
					So(err, ShouldWrap, errConvertTestCrash)
					So(errors.Is(err, errStoreCorrupt), ShouldBeFalse)

					logConvertHook.Store(nil)

					So(convertedAnswers(ctx, dbFile, f), ShouldResemble, fromBolt)
					So(sha256Of(dbFile+convertPreSuffix), ShouldEqual, original)
					So(besideDBFile(dbFile), ShouldResemble,
						[]string{convertDBName, convertPreName, convertLockName})

					_, err = os.Stat(filepath.Join(dbFile, storeConvertSourceFile))
					So(err, ShouldWrap, os.ErrNotExist)
				})
			}
		})

		Convey("when the conversion crashes in step 5 before the rename, SOURCE is still in .converting beside "+
			"the kept bbolt file, and the next start converts (E1 test 3)", func() {
			crashConvertAt(convertAtPublishing, 1)

			_, _, err := openStore(ctx, convertStoreConfig(dbFile))
			So(err, ShouldWrap, errConvertTestCrash)
			soResumable(dbFile, err)
			soResumeAdvised(dbFile, err, false)

			logConvertHook.Store(nil)

			So(convertedAnswers(ctx, dbFile, f), ShouldResemble, fromBolt)
			So(sha256Of(dbFile+convertPreSuffix), ShouldEqual, original)
		})

		Convey("when the manager was built with a ServerVersion, the bbolt file is kept at a pre name holding "+
			"that version", func() {
			previous := ServerVersion

			Reset(func() { ServerVersion = previous })

			ServerVersion = "v9.9.9"

			So(convertedAnswers(ctx, dbFile, f), ShouldResemble, fromBolt)
			So(sha256Of(dbFile+storeBoltPreInfix+"v9.9.9"), ShouldEqual, original)

			_, err := os.Stat(dbFile + convertPreSuffix)
			So(err, ShouldWrap, os.ErrNotExist)
		})

		Convey("when step 4 fails for a reason of the conversion's own, the source is not corrupt: starting "+
			"fails, leaving the conversion for the next start to resume, which converts", func() {
			Convey("a panic in the converter's code", func() {
				setConvertHook(func(at convertPoint) error {
					if at == convertAtJob {
						panic("a converter fault")
					}

					return nil
				})

				_, _, err := openStore(ctx, convertStoreConfig(dbFile))
				So(err, ShouldWrap, errConvertPanicked)
				So(err.Error(), ShouldContainSubstring, "a converter fault")
				So(err.Error(), ShouldNotContainSubstring, "goroutine ")
				soResumable(dbFile, err)
				soResumeAdvised(dbFile, err, false)
			})

			Convey("its context cancelled between jobs", func() {
				cctx, cancel := context.WithCancel(ctx)
				Reset(cancel)

				setConvertHook(func(at convertPoint) error {
					if at == convertAtJob {
						cancel()
					}

					return nil
				})

				_, _, err := openStore(cctx, convertStoreConfig(dbFile))
				So(err, ShouldWrap, context.Canceled)
				soResumable(dbFile, err)
				soResumeAdvised(dbFile, err, false)
			})

			Convey("a write error on the new store", func() {
				setConvertHook(func(at convertPoint) error {
					if at == convertAtCounting {
						return failWritesTo(checkpointPath(dbFile+storeConvertingSuffix, convertWalFrom))
					}

					return nil
				})

				_, _, err := openStore(ctx, convertStoreConfig(dbFile))
				So(err, ShouldWrap, syscall.ENOSPC)
				soResumable(dbFile, err)
				soResumeAdvised(dbFile, err, false)
			})

			Convey("a write error on the new store as `wr manager compact` converts, whose advice does not say "+
				"to start wr again, as a compaction starts no manager", func() {
				setConvertHook(func(at convertPoint) error {
					if at == convertAtCounting {
						return failWritesTo(checkpointPath(dbFile+storeConvertingSuffix, convertWalFrom))
					}

					return nil
				})

				_, err := CompactDBFileStats(dbFile, "")
				So(err, ShouldWrap, syscall.ENOSPC)
				soResumable(dbFile, err)
				So(err.Error(), ShouldEndWith, resumeAdvice(dbFile, false))
				So(err.Error(), ShouldNotContainSubstring, "start wr again")
			})

			Convey("a refusal that says what to do already, which is not advised twice", func() {
				setConvertHook(func(at convertPoint) error {
					if at == convertAtRenamed {
						return os.Mkdir(checkpointPath(dbFile+storeConvertingSuffix, convertWalFrom), logStoreDirPerm)
					}

					return nil
				})

				_, _, err := openStore(ctx, convertStoreConfig(dbFile))
				So(err, ShouldWrap, errStoreNameTaken)
				So(err.Error(), ShouldEndWith, "; move them aside and start wr again")
				So(err.Error(), ShouldNotContainSubstring, "to resume it")
				soResumable(dbFile, err)
			})

			logConvertHook.Store(nil)

			So(convertedAnswers(ctx, dbFile, f), ShouldResemble, fromBolt)
			So(sha256Of(dbFile+convertPreSuffix), ShouldEqual, original)
		})

		Convey("when the conversion crashes after step 3 and its resumption crashes mid step 4, the next start "+
			"still converts as an uninterrupted run (E1 test 3)", func() {
			crashConvertAt(convertAtRenamed, 1)

			_, _, err := openStore(ctx, convertStoreConfig(dbFile))
			So(err, ShouldWrap, errConvertTestCrash)

			crashConvertAt(convertAtJob, 2)

			_, _, err = openStore(ctx, convertStoreConfig(dbFile))
			So(err, ShouldWrap, errConvertTestCrash)

			logConvertHook.Store(nil)

			So(convertedAnswers(ctx, dbFile, f), ShouldResemble, fromBolt)
			So(sha256Of(dbFile+convertPreSuffix), ShouldEqual, original)
		})

		Convey("when the conversion crashes after step 3, a restart that would crash re-creating .converting "+
			"never does: it resumes on its SOURCE and converts (E1 test 3)", func() {
			crashConvertAt(convertAtRenamed, 1)

			_, _, err := openStore(ctx, convertStoreConfig(dbFile))
			So(err, ShouldWrap, errConvertTestCrash)

			crashConvertAt(convertAtCreating, 1)

			So(convertedAnswers(ctx, dbFile, f), ShouldResemble, fromBolt)
			So(sha256Of(dbFile+convertPreSuffix), ShouldEqual, original)
		})

		Convey("when the conversion crashed after step 3 and free space is 1 byte less than the bbolt file's "+
			"size, the resuming start fails with errNotEnoughSpace naming the kept pre file", func() {
			crashConvertAt(convertAtRenamed, 1)

			_, _, err := openStore(ctx, convertStoreConfig(dbFile))
			So(err, ShouldWrap, errConvertTestCrash)
			logConvertHook.Store(nil)

			pre := dbFile + convertPreSuffix
			info, err := os.Stat(pre)
			So(err, ShouldBeNil)

			need := uint64(info.Size()) //nolint:gosec // a file size
			reportFreeSpace(need - 1)

			_, _, err = openStore(ctx, convertStoreConfig(dbFile))
			So(err, ShouldWrap, errNotEnoughSpace)
			So(err.Error(), ShouldEqual, fmt.Sprintf("%s: converting %s needs %d bytes free in %s, which has %d",
				errNotEnoughSpace, pre, need, dir, need-1))
			So(sha256Of(pre), ShouldEqual, original)
		})

		for what, tc := range map[string]struct {
			fail  func()
			cause string
		}{
			"measuring the free space on its filesystem": {fail: failFreeSpace, cause: "measuring free space in " + dir},
			"the stat of it for its size":                {fail: failBoltSizeStat, cause: boltSizeStatCause},
		} {
			Convey("when "+what+" fails with EIO, starting fails with ErrDBUnreadable naming the db file and "+
				"what failed, not as corrupt, and changes nothing", func() {
				tc.fail()

				_, _, err := openStore(ctx, convertStoreConfig(dbFile))
				So(err, ShouldWrap, ErrDBUnreadable)
				So(err, ShouldWrap, syscall.EIO)
				So(errors.Is(err, errStoreCorrupt), ShouldBeFalse)
				So(err.Error(), ShouldEqual, fmt.Sprintf("%s %s (%s: %s); it has been left untouched, so resolve "+
					"the reported problem and start wr again", ErrDBUnreadable, dbFile,
					tc.cause, syscall.EIO))
				So(sha256Of(dbFile), ShouldEqual, original)
				So(besideDBFile(dbFile), ShouldResemble, []string{convertDBName, convertLockName})
			})
		}

		Convey("when free space is 1 byte less than the bbolt file's size, starting fails with "+
			"errNotEnoughSpace and changes nothing (E1 test 4)", func() {
			info, err := os.Stat(dbFile)
			So(err, ShouldBeNil)

			var asked string

			hook := func(dir string) (uint64, error) { //nolint:unparam // the hook's type
				asked = dir

				return uint64(info.Size()) - 1, nil //nolint:gosec // a file size
			}
			storeFreeSpaceHook.Store(&hook)
			Reset(func() { storeFreeSpaceHook.Store(nil) })

			_, _, err = openStore(ctx, convertStoreConfig(dbFile))
			So(err, ShouldWrap, errNotEnoughSpace)
			So(err.Error(), ShouldContainSubstring, strconv.FormatInt(info.Size(), 10))
			So(err.Error(), ShouldContainSubstring, strconv.FormatInt(info.Size()-1, 10))
			So(asked, ShouldEqual, dir)
			So(sha256Of(dbFile), ShouldEqual, original)
			So(besideDBFile(dbFile), ShouldResemble, []string{convertDBName, convertLockName})

			Convey("and with exactly its size free, it converts", func() {
				hook = func(string) (uint64, error) { return uint64(info.Size()), nil } //nolint:gosec,unparam // a size

				So(convertedAnswers(ctx, dbFile, f), ShouldResemble, fromBolt)
			})
		})

		Convey("when dbFile's pre name already exists, starting fails with errBoltPreExists naming it and "+
			"changes nothing (E1 test 8)", func() {
			pre := dbFile + convertPreSuffix
			So(os.WriteFile(pre, []byte("an earlier conversion's kept file"), dbFilePermission), ShouldBeNil)

			preSum := sha256Of(pre)

			_, _, err := openStore(ctx, convertStoreConfig(dbFile))
			So(err, ShouldWrap, errBoltPreExists)
			So(err.Error(), ShouldEqual, errBoltPreExists.Error()+": "+pre+"; it may be an older copy of the "+
				"database, so move it aside and start wr again")
			So(sha256Of(dbFile), ShouldEqual, original)
			So(sha256Of(pre), ShouldEqual, preSum)
			So(besideDBFile(dbFile), ShouldResemble, []string{convertDBName, convertPreName, convertLockName})
		})

		Convey("when the conversion crashes after step 2 and dbFile's pre name is then taken, the resumed "+
			"conversion fails with errBoltPreExists and never overwrites it (E1 test 8)", func() {
			crashConvertAt(convertAtCreated, 1)

			_, _, err := openStore(ctx, convertStoreConfig(dbFile))
			So(err, ShouldWrap, errConvertTestCrash)

			logConvertHook.Store(nil)

			pre := dbFile + convertPreSuffix
			So(os.WriteFile(pre, []byte("another kept file"), dbFilePermission), ShouldBeNil)

			preSum := sha256Of(pre)

			_, _, err = openStore(ctx, convertStoreConfig(dbFile))
			So(err, ShouldWrap, errBoltPreExists)
			So(err.Error(), ShouldEqual, resumedPreTakenError(dbFile))
			So(sha256Of(pre), ShouldEqual, preSum)
			So(sha256Of(dbFile), ShouldEqual, original)

			Convey("and moving the file at the pre name aside, as dbFile is the database to use, converts it", func() {
				So(os.Rename(pre, filepath.Join(dir, "aside")), ShouldBeNil)

				So(convertedAnswers(ctx, dbFile, f), ShouldResemble, fromBolt)
				So(sha256Of(pre), ShouldEqual, original)
			})
		})

		Convey("when the conversion crashes after step 3 and something, such as an older wr manager, then "+
			"makes a new empty bbolt database at dbFile, the resumed conversion fails with errBoltPreExists, "+
			"not calling the kept bbolt file an older copy, and moving the new one aside converts the kept "+
			"one", func() {
			crashConvertAt(convertAtRenamed, 1)

			_, _, err := openStore(ctx, convertStoreConfig(dbFile))
			So(err, ShouldWrap, errConvertTestCrash)

			logConvertHook.Store(nil)

			pre := dbFile + convertPreSuffix
			So(sha256Of(pre), ShouldEqual, original)

			fresh, err := bolt.Open(dbFile, dbFilePermission, nil)
			So(err, ShouldBeNil)
			So(fresh.Close(), ShouldBeNil)

			_, _, err = openStore(ctx, convertStoreConfig(dbFile))
			So(err, ShouldWrap, errBoltPreExists)
			So(err.Error(), ShouldEqual, resumedPreTakenError(dbFile))
			So(sha256Of(pre), ShouldEqual, original)

			So(os.Rename(dbFile, filepath.Join(dir, "aside")), ShouldBeNil)

			So(convertedAnswers(ctx, dbFile, f), ShouldResemble, fromBolt)
			So(sha256Of(pre), ShouldEqual, original)
		})

		Convey("when step 4's open of the kept bbolt file fails with EIO, starting fails with ErrDBUnreadable "+
			"naming it, not as corrupt, leaving the conversion to resume, and says so once", func() {
			pre := dbFile + convertPreSuffix

			setConvertHook(func(at convertPoint) error {
				if at == convertAtRenamed {
					invalidateBoltMetaPages(pre)
					failBoltSourceByte(pre, boltFaultInPage, syscall.EIO)
				}

				return nil
			})

			_, _, err := openStore(ctx, convertStoreConfig(dbFile))
			So(err, ShouldWrap, ErrDBUnreadable)
			So(err, ShouldWrap, errConvertSourceRead)
			So(err, ShouldWrap, syscall.EIO)
			soResumable(dbFile, err)
			So(err.Error(), ShouldEqual, fmt.Sprintf("%s %s (%s: read at offset 0: %s); it has been left "+
				"untouched%s, then start wr again", ErrDBUnreadable, pre, errConvertSourceRead, syscall.EIO,
				resumeAdvice(dbFile, true)))
		})

		for _, occupant := range []struct {
			name      string
			place     func(path string)
			nextStart error
		}{
			{"a file", func(path string) { plantFileHolding(path, convertForeignContent) }, errConvertDBFileTaken},
			{"a new bbolt database, as an older wr manager makes", func(path string) {
				logConvertHook.Store(nil)
				writeConvertFixture(path)
			}, errBoltPreExists},
		} {
			Convey("when step 5's rename fails as "+occupant.name+" is put at dbFile while the store is built, "+
				"starting fails with errConvertDBFileTaken saying to move it away, the next start refuses too, "+
				"and once that is done the next start converts", func() {
				setConvertHook(func(at convertPoint) error {
					if at == convertAtPublishing {
						occupant.place(dbFile)
					}

					return nil
				})

				_, _, err := openStore(ctx, convertStoreConfig(dbFile))
				So(err, ShouldWrap, errConvertDBFileTaken)
				So(err.Error(), ShouldEqual, dbFileTakenError(dbFile))

				So(sha256Of(dbFile+convertPreSuffix), ShouldEqual, original)

				logConvertHook.Store(nil)

				_, _, err = openStore(ctx, convertStoreConfig(dbFile))
				So(err, ShouldWrap, occupant.nextStart)
				So(sha256Of(dbFile+convertPreSuffix), ShouldEqual, original)

				So(os.Rename(dbFile, filepath.Join(dir, "aside")), ShouldBeNil)

				So(convertedAnswers(ctx, dbFile, f), ShouldResemble, fromBolt)
				So(sha256Of(dbFile+convertPreSuffix), ShouldEqual, original)
			})
		}

		conveyUnlessRoot("when step 5's rename fails with nothing at dbFile, starting fails saying where the "+
			"bbolt file is kept, and the next start converts", func() {
			setConvertHook(func(at convertPoint) error {
				if at == convertAtPublishing {
					return os.Chmod(dir, 0o500)
				}

				return nil
			})
			Reset(func() { So(os.Chmod(dir, logStoreDirPerm), ShouldBeNil) })

			_, _, err := openStore(ctx, convertStoreConfig(dbFile))
			So(err, ShouldWrap, fs.ErrPermission)
			soResumeAdvised(dbFile, err, false)

			logConvertHook.Store(nil)

			So(os.Chmod(dir, logStoreDirPerm), ShouldBeNil)
			So(convertedAnswers(ctx, dbFile, f), ShouldResemble, fromBolt)
			So(sha256Of(dbFile+convertPreSuffix), ShouldEqual, original)
		})

		conveyUnlessRoot("when step 3's directory fsync fails after its rename, starting fails saying where the "+
			"bbolt file is kept, and the next start converts", func() {
			setConvertHook(func(at convertPoint) error {
				if at == convertAtCreated {
					// the rename needs only write and search permission, the
					// fsync's open of the directory read permission
					return os.Chmod(dir, 0o300)
				}

				return nil
			})
			Reset(func() { So(os.Chmod(dir, logStoreDirPerm), ShouldBeNil) })

			_, _, err := openStore(ctx, convertStoreConfig(dbFile))
			So(err, ShouldWrap, fs.ErrPermission)
			So(os.Chmod(dir, logStoreDirPerm), ShouldBeNil)
			soResumable(dbFile, err)
			soResumeAdvised(dbFile, err, false)

			logConvertHook.Store(nil)

			So(convertedAnswers(ctx, dbFile, f), ShouldResemble, fromBolt)
			So(sha256Of(dbFile+convertPreSuffix), ShouldEqual, original)
		})

		Convey("when the conversion crashes after step 3 and a corrupt source cannot be renamed back to dbFile, "+
			"starting fails, not as corrupt, and keeps SOURCE naming the bbolt file at its pre name", func() {
			zeroBoltBucketRoot(dbFile, bucketStdO)

			damaged := sha256Of(dbFile)

			crashConvertAt(convertAtRenamed, 1)

			_, _, err := openStore(ctx, convertStoreConfig(dbFile))
			So(err, ShouldWrap, errConvertTestCrash)

			logConvertHook.Store(nil)

			So(os.MkdirAll(filepath.Join(dbFile, "occupant"), logStoreDirPerm), ShouldBeNil)

			_, _, err = openStore(ctx, convertStoreConfig(dbFile))
			So(err, ShouldNotBeNil)
			So(errors.Is(err, errStoreCorrupt), ShouldBeFalse)
			So(sha256Of(dbFile+convertPreSuffix), ShouldEqual, damaged)

			source, err := os.ReadFile(filepath.Join(dbFile+storeConvertingSuffix, storeConvertSourceFile))
			So(err, ShouldBeNil)
			So(string(source), ShouldEqual, convertPreName)
		})

		Convey("when the conversion crashes after step 3 and a corrupt source would be renamed back over a file "+
			"the store never wrote at dbFile, starting fails, not as corrupt, and renames nothing over it "+
			"(E1 test 9)", func() {
			zeroBoltBucketRoot(dbFile, bucketStdO)

			damaged := sha256Of(dbFile)

			crashConvertAt(convertAtRenamed, 1)

			_, _, err := openStore(ctx, convertStoreConfig(dbFile))
			So(err, ShouldWrap, errConvertTestCrash)

			logConvertHook.Store(nil)

			So(os.WriteFile(dbFile, []byte(convertForeignContent), dbFilePermission), ShouldBeNil)

			for range 2 {
				_, _, err = openStore(ctx, convertStoreConfig(dbFile))
				So(err, ShouldWrap, errConvertDBFileTaken)
				So(errors.Is(err, errStoreCorrupt), ShouldBeFalse)
				So(err.Error(), ShouldContainSubstring, "is at the database's path: "+dbFile)
				So(sha256Of(dbFile+convertPreSuffix), ShouldEqual, damaged)
				So(dirEntryNames(dbFile+storeConvertingSuffix), ShouldResemble, []string{storeConvertSourceFile})

				content, errr := os.ReadFile(dbFile)
				So(errr, ShouldBeNil)
				So(string(content), ShouldEqual, convertForeignContent)

				source, errr := os.ReadFile(filepath.Join(dbFile+storeConvertingSuffix, storeConvertSourceFile))
				So(errr, ShouldBeNil)
				So(string(source), ShouldEqual, convertPreName)
			}
		})

		Convey("when a file the store never wrote is put at dbFile after step 3 and step 4 then finds the "+
			"source corrupt, starting fails, not as corrupt, and the abandon renames nothing over it", func() {
			zeroBoltBucketRoot(dbFile, bucketStdO)

			damaged := sha256Of(dbFile)

			setConvertHook(func(at convertPoint) error {
				if at == convertAtRenamed {
					return os.WriteFile(dbFile, []byte(convertForeignContent), dbFilePermission)
				}

				return nil
			})

			_, _, err := openStore(ctx, convertStoreConfig(dbFile))
			So(err, ShouldWrap, errConvertDBFileTaken)
			So(errors.Is(err, errStoreCorrupt), ShouldBeFalse)
			So(sha256Of(dbFile+convertPreSuffix), ShouldEqual, damaged)

			content, errr := os.ReadFile(dbFile)
			So(errr, ShouldBeNil)
			So(string(content), ShouldEqual, convertForeignContent)
		})

		for _, occupant := range []struct {
			name  string
			place func(path string) error
		}{
			{"a file", func(path string) error {
				return os.WriteFile(path, []byte(convertForeignContent), dbFilePermission)
			}},
			{"an empty directory", func(path string) error { return os.Mkdir(path, logStoreDirPerm) }},
		} {
			Convey("when the conversion crashes after step 3 and "+occupant.name+" the store never wrote is put "+
				"at dbFile, every start fails with errConvertDBFileTaken before building, not as corrupt, and "+
				"changes nothing (E1 test 9)", func() {
				crashConvertAt(convertAtRenamed, 1)

				_, _, err := openStore(ctx, convertStoreConfig(dbFile))
				So(err, ShouldWrap, errConvertTestCrash)

				logConvertHook.Store(nil)

				So(occupant.place(dbFile), ShouldBeNil)

				info, err := os.Lstat(dbFile)
				So(err, ShouldBeNil)

				built := false

				setConvertHook(func(at convertPoint) error {
					if at == convertAtCounting {
						built = true
					}

					return nil
				})

				for range 2 {
					_, _, err = openStore(ctx, convertStoreConfig(dbFile))
					So(err, ShouldWrap, errConvertDBFileTaken)
					So(errors.Is(err, errStoreCorrupt), ShouldBeFalse)
					So(err.Error(), ShouldContainSubstring, "is at the database's path: "+dbFile)
					So(built, ShouldBeFalse)
					So(sha256Of(dbFile+convertPreSuffix), ShouldEqual, original)
					So(dirEntryNames(dbFile+storeConvertingSuffix), ShouldResemble,
						[]string{storeConvertSourceFile})

					now, errl := os.Lstat(dbFile)
					So(errl, ShouldBeNil)
					So(now.Mode(), ShouldEqual, info.Mode())

					if !info.IsDir() {
						content, errr := os.ReadFile(dbFile)
						So(errr, ShouldBeNil)
						So(string(content), ShouldEqual, convertForeignContent)
					} else {
						So(dirEntryNames(dbFile), ShouldBeEmpty)
					}
				}
			})
		}

		Convey("when the kept bbolt file of a conversion that crashed after step 3 is gone and a file the store "+
			"never wrote is at dbFile (E1 test 9)", func() {
			crashConvertAt(convertAtRenamed, 1)

			_, _, err := openStore(ctx, convertStoreConfig(dbFile))
			So(err, ShouldWrap, errConvertTestCrash)

			logConvertHook.Store(nil)

			So(os.Rename(dbFile+convertPreSuffix, filepath.Join(dir, "moved-aside")), ShouldBeNil)
			So(os.WriteFile(dbFile, []byte(convertForeignContent), dbFilePermission), ShouldBeNil)

			soKeptBoltGoneRefused := func(beside []string) {
				for range 2 {
					_, _, err = openStore(ctx, convertStoreConfig(dbFile))
					So(err, ShouldWrap, errConvertKeptBoltGone)
					So(errors.Is(err, errStoreCorrupt), ShouldBeFalse)
					So(err.Error(), ShouldContainSubstring, dbFile+convertPreSuffix)

					content, errr := os.ReadFile(dbFile)
					So(errr, ShouldBeNil)
					So(string(content), ShouldEqual, convertForeignContent)
					So(besideDBFile(dbFile), ShouldResemble, beside)
					So(dirEntryNames(dbFile+storeConvertingSuffix), ShouldResemble,
						[]string{storeConvertSourceFile})

					source, errr := os.ReadFile(filepath.Join(dbFile+storeConvertingSuffix, storeConvertSourceFile))
					So(errr, ShouldBeNil)
					So(string(source), ShouldEqual, convertPreName)
				}
			}

			Convey("every start fails with errConvertKeptBoltGone naming it, not as corrupt, and changes "+
				"nothing", func() {
				soKeptBoltGoneRefused([]string{convertDBName, convertDBName + storeConvertingSuffix,
					convertLockName})
			})

			Convey("and a store backup, every start fails the same way and restores nothing over dbFile", func() {
				other := filepath.Join(t.TempDir(), convertDBName)
				writeConvertFixture(other)
				So(openStoreOf(ctx, other).close(ctx), ShouldBeNil)
				So(os.Rename(other, dbFile+".bk"), ShouldBeNil)

				backup := dirEntryNames(dbFile + ".bk")

				soKeptBoltGoneRefused([]string{convertDBName, convertDBName + ".bk",
					convertDBName + storeConvertingSuffix, convertLockName})
				So(dirEntryNames(dbFile+".bk"), ShouldResemble, backup)
			})
		})

		Convey("when a live job's record cannot be decoded, the source is not corrupt but cannot be converted: "+
			"starting fails with errBoltUnconvertible naming its key, the bbolt file is back at dbFile unchanged "+
			"and nothing is left beside it", func() {
			putBoltValue(dbFile, bucketJobsLive, convertNeverKey, []byte("not a job"))

			damaged := sha256Of(dbFile)

			_, _, err := openStore(ctx, convertStoreConfig(dbFile))
			So(err, ShouldWrap, errBoltUnconvertible)
			So(errors.Is(err, errStoreCorrupt), ShouldBeFalse)
			So(err.Error(), ShouldContainSubstring, convertNeverKey)
			So(sha256Of(dbFile), ShouldEqual, damaged)
			So(besideDBFile(dbFile), ShouldResemble, []string{convertDBName, convertLockName})

			Convey("and found unconvertible again on a resumed conversion, after step 3", func() {
				crashConvertAt(convertAtRenamed, 1)

				_, _, err = openStore(ctx, convertStoreConfig(dbFile))
				So(err, ShouldWrap, errConvertTestCrash)
				So(besideDBFile(dbFile), ShouldResemble,
					[]string{convertPreName, convertDBName + storeConvertingSuffix, convertLockName})

				logConvertHook.Store(nil)

				_, _, err = openStore(ctx, convertStoreConfig(dbFile))
				So(err, ShouldWrap, errBoltUnconvertible)
				So(errors.Is(err, errStoreCorrupt), ShouldBeFalse)
				So(sha256Of(dbFile), ShouldEqual, damaged)
				So(besideDBFile(dbFile), ShouldResemble, []string{convertDBName, convertLockName})
			})

			Convey("and a crash after the bbolt file is renamed back, before .converting is removed, finds it "+
				"unconvertible again on the next start", func() {
				crashConvertAt(convertAtRestored, 1)

				_, _, err = openStore(ctx, convertStoreConfig(dbFile))
				So(err, ShouldWrap, errConvertTestCrash)
				So(sha256Of(dbFile), ShouldEqual, damaged)

				logConvertHook.Store(nil)

				_, _, err = openStore(ctx, convertStoreConfig(dbFile))
				So(err, ShouldWrap, errBoltUnconvertible)
				So(errors.Is(err, errStoreCorrupt), ShouldBeFalse)
				So(sha256Of(dbFile), ShouldEqual, damaged)
				So(besideDBFile(dbFile), ShouldResemble, []string{convertDBName, convertLockName})
			})
		})

		Convey("when an older manager holds the bbolt file, starting fails with ErrDBLocked, not as corrupt, "+
			"and changes nothing", func() {
			held, err := bolt.Open(dbFile, dbFilePermission, nil)
			So(err, ShouldBeNil)
			Reset(func() { So(held.Close(), ShouldBeNil) })

			previous := managerDBOpenTimeout

			Reset(func() { managerDBOpenTimeout = previous })

			managerDBOpenTimeout = 100 * time.Millisecond

			_, _, err = openStore(ctx, convertStoreConfig(dbFile))
			So(err, ShouldWrap, ErrDBLocked)
			So(sha256Of(dbFile), ShouldEqual, original)
			So(besideDBFile(dbFile), ShouldResemble, []string{convertDBName, convertLockName})
		})

		Convey("when another manager holds the kept bbolt file of a conversion that crashed after step 3, "+
			"starting fails with ErrDBLocked, not as corrupt, and leaves the conversion to resume", func() {
			crashConvertAt(convertAtRenamed, 1)

			_, _, err := openStore(ctx, convertStoreConfig(dbFile))
			So(err, ShouldWrap, errConvertTestCrash)

			logConvertHook.Store(nil)

			held, err := bolt.Open(dbFile+convertPreSuffix, dbFilePermission, nil)
			So(err, ShouldBeNil)
			Reset(func() { So(held.Close(), ShouldBeNil) })

			previous := managerDBOpenTimeout

			Reset(func() { managerDBOpenTimeout = previous })

			managerDBOpenTimeout = 100 * time.Millisecond

			_, _, err = openStore(ctx, convertStoreConfig(dbFile))
			So(err, ShouldWrap, ErrDBLocked)
			soResumable(dbFile, err)

			So(held.Close(), ShouldBeNil)

			managerDBOpenTimeout = previous

			So(convertedAnswers(ctx, dbFile, f), ShouldResemble, fromBolt)
		})

		conveyUnlessRoot("when the SOURCE of a conversion that crashed after step 3 cannot be read, starting fails "+
			"with ErrDBUnreadable and changes nothing", func() {
			crashConvertAt(convertAtRenamed, 1)

			_, _, err := openStore(ctx, convertStoreConfig(dbFile))
			So(err, ShouldWrap, errConvertTestCrash)

			logConvertHook.Store(nil)

			source := filepath.Join(dbFile+storeConvertingSuffix, storeConvertSourceFile)
			So(os.Chmod(source, 0), ShouldBeNil)
			Reset(func() { So(os.Chmod(source, dbFilePermission), ShouldBeNil) })

			_, _, err = openStore(ctx, convertStoreConfig(dbFile))
			So(err, ShouldWrap, ErrDBUnreadable)
			So(errors.Is(err, errStoreCorrupt), ShouldBeFalse)
			So(besideDBFile(dbFile), ShouldResemble,
				[]string{convertPreName, convertDBName + storeConvertingSuffix, convertLockName})
			So(sha256Of(dbFile+convertPreSuffix), ShouldEqual, original)
		})

		for _, kind := range append(storeWipeNotRegularKinds(), storeWipeNotRegularKind{
			name: "a symbolic link to a regular file naming the pre name",
			plant: func(dir, path string) (func(), string) {
				named := filepath.Join(dir, storeConvertSourceFile)
				plantFileHolding(named, convertPreName)
				So(os.Symlink(named, path), ShouldBeNil)

				return nil, named
			},
		}) {
			Convey("when the SOURCE of a conversion that crashed after step 3 has since been swapped for "+
				kind.name+", starting returns, failing with ErrDBUnreadable naming it, and changes nothing",
				func() {
					crashConvertAt(convertAtRenamed, 1)

					_, _, err := openStore(ctx, convertStoreConfig(dbFile))
					So(err, ShouldWrap, errConvertTestCrash)

					logConvertHook.Store(nil)

					converting := dbFile + storeConvertingSuffix
					source := filepath.Join(converting, storeConvertSourceFile)
					So(os.Remove(source), ShouldBeNil)

					unblock, _ := kind.plant(t.TempDir(), source)

					before := storeDirIdentity(t, dir)

					done := make(chan error, 1)

					go func() {
						_, _, erro := openStore(ctx, convertStoreConfig(dbFile))
						done <- erro
					}()

					err, returned := receiveUnblocking(done, fifoOpenWait, unblock)
					So(returned, ShouldBeTrue)
					So(err, ShouldWrap, ErrDBUnreadable)
					So(err, ShouldWrap, errNotRegularFile)
					So(errors.Is(err, errStoreCorrupt), ShouldBeFalse)
					So(err.Error(), ShouldEqual, ErrDBUnreadable.Error()+" "+source+" (not a regular file); "+
						"an interrupted conversion writes it as a regular file naming the bbolt file it kept, so "+
						"move it away and put that back to resume converting it, or remove "+converting+" if "+
						dbFile+" is the database to use; it, "+converting+" and "+dbFile+" have been left "+
						"untouched")
					So(storeDirIdentity(t, dir), ShouldResemble, before)
				})
		}

		Convey("when an interrupted conversion's SOURCE is longer than any file name, every start fails with "+
			"errBadConvertSource, reading no more of it, and changes nothing", func() {
			converting := dbFile + storeConvertingSuffix
			So(os.Mkdir(converting, logStoreDirPerm), ShouldBeNil)

			long := convertPreName + strings.Repeat("x", storeConvertSourceMax)
			plantFileHolding(filepath.Join(converting, storeConvertSourceFile), long)
			plantFile(dbFile + storeLockSuffix)

			before := storeDirIdentity(t, dir)

			_, _, err := openStore(ctx, convertStoreConfig(dbFile))
			So(err, ShouldWrap, errBadConvertSource)
			So(errors.Is(err, ErrDBUnreadable), ShouldBeFalse)
			So(err.Error(), ShouldContainSubstring, fmt.Sprintf("%q", long[:storeConvertSourceMax+1]))
			So(err.Error(), ShouldNotContainSubstring, fmt.Sprintf("%q", long[:storeConvertSourceMax+2]))
			So(storeDirIdentity(t, dir), ShouldResemble, before)
		})

		Convey("when an interrupted conversion's SOURCE names a file outside dbFile's pre names, every start "+
			"fails with errBadConvertSource, not errStoreCorrupt, and changes nothing", func() {
			converting := dbFile + storeConvertingSuffix
			So(os.Mkdir(converting, logStoreDirPerm), ShouldBeNil)

			partial := filepath.Base(histSegmentPath("", 1))
			So(os.WriteFile(filepath.Join(converting, partial), []byte("a partial build"),
				dbFilePermission), ShouldBeNil)

			for _, name := range []string{"../elsewhere", convertPreName + "/../elsewhere"} {
				So(os.WriteFile(filepath.Join(converting, storeConvertSourceFile), []byte(name),
					dbFilePermission), ShouldBeNil)

				for range 2 {
					_, _, err := openStore(ctx, convertStoreConfig(dbFile))
					So(err, ShouldWrap, errBadConvertSource)
					So(errors.Is(err, errStoreCorrupt), ShouldBeFalse)
					So(err.Error(), ShouldContainSubstring, name)
					So(sha256Of(dbFile), ShouldEqual, original)
					So(besideDBFile(dbFile), ShouldResemble,
						[]string{convertDBName, convertDBName + storeConvertingSuffix, convertLockName})
					So(dirEntryNames(converting), ShouldResemble, []string{partial, storeConvertSourceFile})
				}
			}
		})

		for _, other := range []string{"other.db", "other.db" + convertPreSuffix, convertDBName + ".old"} {
			Convey("when an interrupted conversion's SOURCE names a bbolt file beside dbFile that is not one of "+
				"its pre names, "+other+", every start fails with errBadConvertSource and never converts it", func() {
				So(os.Rename(dbFile, filepath.Join(dir, other)), ShouldBeNil)

				converting := dbFile + storeConvertingSuffix
				So(os.Mkdir(converting, logStoreDirPerm), ShouldBeNil)
				So(os.WriteFile(filepath.Join(converting, storeConvertSourceFile), []byte(other),
					dbFilePermission), ShouldBeNil)

				beside := []string{convertDBName + storeConvertingSuffix, convertLockName}
				if strings.HasPrefix(other, convertDBName) {
					beside = []string{convertDBName + storeConvertingSuffix, convertLockName, other}
				}

				for range 2 {
					_, _, err := openStore(ctx, convertStoreConfig(dbFile))
					So(err, ShouldWrap, errBadConvertSource)
					So(errors.Is(err, errStoreCorrupt), ShouldBeFalse)
					So(err.Error(), ShouldContainSubstring, other)
					So(sha256Of(filepath.Join(dir, other)), ShouldEqual, original)
					So(besideDBFile(dbFile), ShouldResemble, beside)
					So(dirEntryNames(converting), ShouldResemble, []string{storeConvertSourceFile})
				}
			})
		}

		Convey("when converted, its records take seqs 1 to the highest in the checkpoint header, and a "+
			"change of a converted live job and a re-archive of a converted complete job outrank them", func() {
			var seqs []uint64

			setConvertHook(func(at convertPoint) error {
				if at == convertAtBuilt {
					seqs = convertedSeqs(dbFile + storeConvertingSuffix)
				}

				return nil
			})

			s := openStoreOf(ctx, dbFile)

			want := make([]uint64, len(seqs))
			for i := range want {
				want[i] = uint64(i + 1)
			}

			So(seqs, ShouldNotBeEmpty)
			So(seqs, ShouldResemble, want)

			again := convertedOutranked(ctx, s, f)
			So(s.close(ctx), ShouldBeNil)

			reopened := openStoreOf(ctx, dbFile)
			defer func() { So(reopened.close(ctx), ShouldBeNil) }()

			soConvertedOutranked(reopened, f, again)
		})

		Convey("when converted, the redepended job kept live completes again, after which the dependents of "+
			"its old and new dep groups are bbolt's after it completes again there", func() {
			fromBoltAgain := map[string][]string{convertOldDepGroup: nil, convertNewDepGroup: {f.keys[len(f.keys)-2]}}

			s := openStoreOf(ctx, dbFile)
			defer func() { So(s.close(ctx), ShouldBeNil) }()

			So(redependedCompletedAgain(s, f), ShouldResemble, fromBoltAgain)
		})

		Convey("when converted, the sidecar's Processed reaches its Total, which counts the live and complete "+
			"jobs but not their run-state records (E1 test 5)", func() {
			var atBuilt internal.DBUpgradeStatus

			setConvertHook(func(at convertPoint) error {
				if at != convertAtBuilt {
					return nil
				}

				var err error

				atBuilt, _, err = internal.ReadDBUpgradeStatus(dbFile)

				return err
			})

			s := openStoreOf(ctx, dbFile)
			So(s.close(ctx), ShouldBeNil)

			So(atBuilt.State, ShouldEqual, internal.DBUpgradeConvertState)
			So(atBuilt.Total, ShouldBeGreaterThan, 0)
			So(atBuilt.Processed, ShouldEqual, atBuilt.Total)
		})

		Convey("when a page of the stdout bucket is damaged, which step 4 first reads for a live job, bbolt "+
			"panics and the source is corrupt: starting fails with errStoreCorrupt, with no advice that the "+
			"conversion resumes, and the bbolt file is back at dbFile unchanged", func() {
			zeroBoltBucketRoot(dbFile, bucketStdO)

			damaged := sha256Of(dbFile)

			_, _, err := openStore(ctx, convertStoreConfig(dbFile))
			So(err, ShouldWrap, errStoreCorrupt)
			So(err, ShouldWrap, errBoltPanicked)
			So(isConvertLeft(err), ShouldBeFalse)
			So(err.Error(), ShouldNotContainSubstring, "resumes when the database is next opened")
			So(sha256Of(dbFile), ShouldEqual, damaged)
			So(besideDBFile(dbFile), ShouldResemble, []string{convertDBName, convertLockName})
		})

		Convey("when a page of the run-state bucket is damaged, which step 4 reads with the live jobs, bbolt "+
			"panics and the source is corrupt: starting fails with errStoreCorrupt and the bbolt file is back at "+
			"dbFile unchanged", func() {
			zeroBoltBucketRoot(dbFile, bucketJobRunState)

			damaged := sha256Of(dbFile)

			_, _, err := openStore(ctx, convertStoreConfig(dbFile))
			So(err, ShouldWrap, errStoreCorrupt)
			So(err, ShouldWrap, errBoltPanicked)
			So(sha256Of(dbFile), ShouldEqual, damaged)
			So(besideDBFile(dbFile), ShouldResemble, []string{convertDBName, convertLockName})
		})

		Convey("when a page of the live jobs bucket is damaged, which step 4 counts before it adds any job, bbolt "+
			"panics and the source is corrupt: starting fails with errStoreCorrupt and the bbolt file is back at "+
			"dbFile unchanged", func() {
			zeroBoltBucketRoot(dbFile, bucketJobsLive)

			damaged := sha256Of(dbFile)

			_, _, err := openStore(ctx, convertStoreConfig(dbFile))
			So(err, ShouldWrap, errStoreCorrupt)
			So(err, ShouldWrap, errBoltPanicked)
			So(sha256Of(dbFile), ShouldEqual, damaged)
			So(besideDBFile(dbFile), ShouldResemble, []string{convertDBName, convertLockName})
		})

		Convey("when the page of bbolt's top-level root bucket is damaged, bbolt panics reading the schema "+
			"stamp and the source is corrupt from step 0, changing nothing", func() {
			zeroBoltTopRoot(dbFile)

			damaged := sha256Of(dbFile)

			_, _, err := openStore(ctx, convertStoreConfig(dbFile))
			So(err, ShouldWrap, errStoreCorrupt)
			So(sha256Of(dbFile), ShouldEqual, damaged)
			So(besideDBFile(dbFile), ShouldResemble, []string{convertDBName, convertLockName})
		})

		Convey("when a leaf of bbolt's top-level root bucket that does not hold the schema stamp is damaged, "+
			"bbolt panics looking up a bucket in step 4 and the source is corrupt: starting fails with "+
			"errStoreCorrupt and the bbolt file is back at dbFile unchanged", func() {
			zeroBoltTopLeafWithoutMeta(dbFile)

			damaged := sha256Of(dbFile)

			_, _, err := openStore(ctx, convertStoreConfig(dbFile))
			So(err, ShouldWrap, errStoreCorrupt)
			So(sha256Of(dbFile), ShouldEqual, damaged)
			So(besideDBFile(dbFile), ShouldResemble, []string{convertDBName, convertLockName})
		})

		Convey("when bbolt's meta pages are both damaged, the source is corrupt from step 0", func() {
			damageBoltMetaPages(dbFile)

			damaged := sha256Of(dbFile)

			_, _, err := openStore(ctx, convertStoreConfig(dbFile))
			So(err, ShouldWrap, errStoreCorrupt)
			So(sha256Of(dbFile), ShouldEqual, damaged)
			So(besideDBFile(dbFile), ShouldResemble, []string{convertDBName, convertLockName})
		})

		Convey("when bbolt reads a record the conversion cannot, the source is not corrupt: starting fails with "+
			"errBoltUnconvertible naming the problem and changes nothing", func() {
			job := encodedTestJob(testDBJob("echo convert misfiled", convertRG1))

			for _, c := range []struct {
				name   string
				bucket []byte
				key    string
				value  []byte
				says   string
			}{
				{"a complete record that cannot be decoded", bucketJobsComplete, convertNeverKey,
					[]byte("not a job"), convertNeverKey},
				{"a complete record whose key is not a job key", bucketJobsComplete, notAJobKey, job,
					string(bucketJobsComplete) + " key"},
				{"a live record whose key is not a job key", bucketJobsLive, notAJobKey, job,
					string(bucketJobsLive) + " key"},
				{"a limit of fewer than 8 bytes", bucketLGs, convertLimitGroup, []byte{0, 0, 3}, convertLimitGroup},
				{"a limit of 7 bytes", bucketLGs, convertLimitGroup, make([]byte, limitGroupBytes-1), convertLimitGroup},
			} {
				Convey(c.name, func() {
					putBoltValue(dbFile, c.bucket, c.key, c.value)

					damaged := sha256Of(dbFile)

					_, _, err := openStore(ctx, convertStoreConfig(dbFile))
					So(err, ShouldWrap, errBoltUnconvertible)
					So(errors.Is(err, errStoreCorrupt), ShouldBeFalse)
					So(err.Error(), ShouldContainSubstring, c.says)
					So(sha256Of(dbFile), ShouldEqual, damaged)
					So(besideDBFile(dbFile), ShouldResemble, []string{convertDBName, convertLockName})
				})
			}
		})

		Convey("when dbFile's pre name is a dangling symlink, starting fails with errBoltPreExists and leaves it",
			func() {
				pre := dbFile + convertPreSuffix
				nowhere := filepath.Join(dir, "nowhere")
				So(os.Symlink(nowhere, pre), ShouldBeNil)

				_, _, err := openStore(ctx, convertStoreConfig(dbFile))
				So(err, ShouldWrap, errBoltPreExists)
				So(sha256Of(dbFile), ShouldEqual, original)

				target, err := os.Readlink(pre)
				So(err, ShouldBeNil)
				So(target, ShouldEqual, nowhere)
			})

		for _, kind := range []struct {
			name  string
			plant func(path string)
		}{
			{"a regular file", func(path string) { plantFileHolding(path, "stray") }},
			{storeWipePipeKind, func(path string) { So(syscall.Mkfifo(path, dbFilePermission), ShouldBeNil) }},
			{storeWipeSocketKind, func(path string) { plantSocket("", path) }},
			{storeLinkToDirKind, func(path string) { So(os.Symlink(t.TempDir(), path), ShouldBeNil) }},
		} {
			Convey("when "+kind.name+" is at .converting, which no conversion leaves, starting fails naming it, "+
				"converting, removing and restoring nothing", func() {
				converting := dbFile + storeConvertingSuffix
				kind.plant(converting)
				plantFile(dbFile + storeLockSuffix)

				before := storeDirIdentity(t, dir)

				result := openStoreBounded(ctx, convertStoreConfig(dbFile))
				closeOpenResult(ctx, result)

				So(result.err, ShouldWrap, errLeftoverNotWrs)
				So(errors.Is(result.err, errStoreCorrupt), ShouldBeFalse)
				So(result.err.Error(), ShouldEqual, errLeftoverNotWrs.Error()+": "+converting+" is not a "+
					"directory, the only thing wr leaves there; it has been left untouched, so move it aside and "+
					"start wr again")
				So(storeDirIdentity(t, dir), ShouldResemble, before)
			})
		}

		Convey("when dbFile is a FIFO, it is not taken for bbolt, and opening it returns rather than blocks", func() {
			So(os.Remove(dbFile), ShouldBeNil)
			So(syscall.Mkfifo(dbFile, dbFilePermission), ShouldBeNil)

			opened := make(chan error, 1)

			go func() {
				_, _, err := openStore(ctx, convertStoreConfig(dbFile))
				opened <- err
			}()

			select {
			case err := <-opened:
				So(err, ShouldNotBeNil)
				So(besideDBFile(dbFile), ShouldResemble, []string{convertDBName, convertLockName})
			case <-time.After(fifoOpenWait):
				So("the open blocked", ShouldBeEmpty)
			}
		})

		Convey("when the source cannot be read, the error is unreadable, not corrupt, and nothing changes", func() {
			So(os.Chmod(dbFile, 0), ShouldBeNil)
			Reset(func() { So(os.Chmod(dbFile, dbFilePermission), ShouldBeNil) })

			_, _, err := openStore(ctx, convertStoreConfig(dbFile))
			So(err, ShouldWrap, ErrDBUnreadable)
			So(besideDBFile(dbFile), ShouldResemble, []string{convertDBName, convertLockName})
		})

		pre := dbFile + convertPreSuffix

		const inPreDir = "kept-notes.txt"

		for _, withBackup := range []bool{false, true} {
			given := ""
			if withBackup {
				given = " with a store backup"
			}

			// addBackup puts a store backup at dbFile + ".bk", if withBackup,
			// and returns its file names.
			addBackup := func() []string {
				if !withBackup {
					return nil
				}

				other := filepath.Join(t.TempDir(), convertDBName)
				writeConvertFixture(other)
				So(openStoreOf(ctx, other).close(ctx), ShouldBeNil)
				So(os.Rename(other, dbFile+".bk"), ShouldBeNil)

				return dirEntryNames(dbFile + ".bk")
			}

			// soLeftAsItWas asserts that a start failed with ErrDBUnreadable
			// wrapping cause, not as corrupt, leaving everything beside dbFile,
			// SOURCE and any backup as they were.
			soLeftAsItWas := func(s store, err, cause error, beside, backup []string) {
				if s != nil {
					So(s.close(ctx), ShouldBeNil)
				}

				So(s, ShouldBeNil)
				So(err, ShouldWrap, ErrDBUnreadable)
				So(err, ShouldWrap, cause)
				So(errors.Is(err, errStoreCorrupt), ShouldBeFalse)
				So(besideDBFile(dbFile), ShouldResemble, beside)

				source, errr := os.ReadFile(filepath.Join(dbFile+storeConvertingSuffix, storeConvertSourceFile))
				So(errr, ShouldBeNil)
				So(string(source), ShouldEqual, convertPreName)

				if withBackup {
					So(dirEntryNames(dbFile+".bk"), ShouldResemble, backup)
				}
			}

			for _, occupant := range []struct {
				name  string
				cause error
				place func(aside string)
				left  func(aside string)
			}{
				{storeWipeDirKind, syscall.EISDIR, func(string) {
					So(os.Mkdir(pre, logStoreDirPerm), ShouldBeNil)
					So(os.WriteFile(filepath.Join(pre, inPreDir), []byte("precious"), dbFilePermission),
						ShouldBeNil)
				}, func(string) {
					So(dirEntryNames(pre), ShouldResemble, []string{inPreDir})
				}},
				{"a symlink to the bbolt file", errConvertKeptBoltNotRegular, func(aside string) {
					So(os.Symlink(aside, pre), ShouldBeNil)
				}, func(aside string) {
					target, err := os.Readlink(pre)
					So(err, ShouldBeNil)
					So(target, ShouldEqual, aside)
				}},
			} {
				Convey("when "+occupant.name+" is at the pre name of a conversion that crashed after step 3"+
					given+", every start fails with ErrDBUnreadable, not as corrupt, renames nothing back and "+
					"restores nothing, and once the bbolt file is back the next start converts it", func() {
					backup := addBackup()

					crashConvertAt(convertAtRenamed, 1)

					_, _, err := openStore(ctx, convertStoreConfig(dbFile))
					So(err, ShouldWrap, errConvertTestCrash)

					logConvertHook.Store(nil)

					aside := filepath.Join(dir, "moved-aside")
					So(os.Rename(pre, aside), ShouldBeNil)
					occupant.place(aside)

					beside := besideDBFile(dbFile)

					for range 2 {
						s, _, err := openStore(ctx, convertStoreConfig(dbFile))
						soLeftAsItWas(s, err, occupant.cause, beside, backup)
						So(err.Error(), ShouldEndWith, " and "+dbFile+" have been left untouched")
						occupant.left(aside)
						So(sha256Of(aside), ShouldEqual, original)
					}

					So(os.RemoveAll(pre), ShouldBeNil)
					So(os.Rename(aside, pre), ShouldBeNil)

					So(convertedAnswers(ctx, dbFile, f), ShouldResemble, fromBolt)
					soConvertedToSegments(pre, dbFile)
					So(sha256Of(pre), ShouldEqual, original)
				})
			}

			// damageAfterValidate makes the kept bbolt file, once step 3 has
			// renamed it, so step 0 has validated it, one bbolt takes for
			// invalid: of extend bytes, if more than its size, with both
			// meta pages zeroed, as bbolt takes meta pages it could not read
			// (it drops the read errors). It then calls fault, if set, with
			// the file's size, and returns whether it ran.
			damageAfterValidate := func(extend int64, fault func(size int64)) *bool {
				damaged := false

				setConvertHook(func(at convertPoint) error {
					if at != convertAtRenamed || damaged {
						return nil
					}

					damaged = true

					zeroBoltPage(pre, 0, int64(os.Getpagesize()))
					zeroBoltPage(pre, 1, int64(os.Getpagesize()))

					info, err := os.Stat(pre)
					So(err, ShouldBeNil)

					if extend > info.Size() {
						So(os.Truncate(pre, extend), ShouldBeNil)
					}

					if fault != nil {
						fault(max(extend, info.Size()))
					}

					return nil
				})

				return &damaged
			}

			besideFailed := []string{convertPreName, convertDBName + storeConvertingSuffix, convertLockName}
			if withBackup {
				besideFailed = []string{convertDBName + ".bk", convertPreName, convertDBName + storeConvertingSuffix,
					convertLockName}
			}

			for _, fault := range []struct {
				name   string
				extend int64
				at     func(size int64) int64
				errno  syscall.Errno
			}{
				{"its size", 0, nil, syscall.ESTALE},
				{"its first meta page", 0, func(int64) int64 { return boltFaultInPage }, syscall.EIO},
				{"the last place bbolt looks for its second meta page", 0, lastBoltSecondMetaByte, syscall.EIO},
				{"its first meta page", 0, func(int64) int64 { return boltFaultInPage }, syscall.ETIMEDOUT},
				{"the 16MiB place bbolt looks for the second meta page of a file larger than that",
					boltFaultExtendedSize, lastBoltSecondMetaByte, syscall.EIO},
			} {
				Convey("when reading "+fault.name+" fails with "+fault.errno.Error()+" as step 4 opens the bbolt "+
					"file"+given+", every start fails with ErrDBUnreadable wrapping it, whatever the errno, not "+
					"as corrupt, renames nothing back and restores nothing, and once the read succeeds the next "+
					"start converts it", func() {
					backup := addBackup()
					pristine := filepath.Join(t.TempDir(), "pristine")
					copyTestFile(dbFile, pristine)

					damaged := damageAfterValidate(fault.extend, func(size int64) {
						if fault.at == nil {
							failBoltSourceStat(pre, fault.errno)

							return
						}

						failBoltSourceByte(pre, fault.at(size), fault.errno)
					})

					s, _, err := openStore(ctx, convertStoreConfig(dbFile))

					So(*damaged, ShouldBeTrue)
					soLeftAsItWas(s, err, fault.errno, besideFailed, backup)

					s, _, err = openStore(ctx, convertStoreConfig(dbFile))
					soLeftAsItWas(s, err, fault.errno, besideFailed, backup)

					boltSourceReadHook.Store(nil)
					boltSourceStatHook.Store(nil)
					copyTestFile(pristine, pre)

					So(convertedAnswers(ctx, dbFile, f), ShouldResemble, fromBolt)
					soConvertedToSegments(pre, dbFile)
					So(sha256Of(pre), ShouldEqual, original)
				})
			}

			for _, fault := range []struct {
				name   string
				extend int64
				at     func(size int64) int64
			}{
				{"with no read failing", 0, nil},
				{"with only a read past the last place bbolt looks for the second meta page of a file larger " +
					"than 16MiB failing", boltFaultExtendedSize, func(int64) int64 {
					return 2*boltMaxPageSize + boltFaultInPage
				}},
			} {
				Convey("when the bbolt file's meta pages are invalid when step 4 opens it "+fault.name+given+
					", it is corrupt: the conversion is abandoned, the bbolt file renamed back to dbFile, and "+
					"restored over from any backup", func() {
					addBackup()

					var zeroed string

					damaged := damageAfterValidate(fault.extend, func(size int64) {
						zeroed = sha256Of(pre)

						if fault.at != nil {
							failBoltSourceByte(pre, fault.at(size), syscall.EIO)
						}
					})

					s, msg, err := openStore(ctx, convertStoreConfig(dbFile))

					So(*damaged, ShouldBeTrue)

					if !withBackup {
						So(s, ShouldBeNil)
						So(err, ShouldWrap, errStoreCorrupt)
						So(isBoltInvalid(err), ShouldBeTrue)
						So(errors.Is(err, ErrDBUnreadable), ShouldBeFalse)
						So(besideDBFile(dbFile), ShouldResemble, []string{convertDBName, convertLockName})
						So(sha256Of(dbFile), ShouldEqual, zeroed)

						return
					}

					So(err, ShouldBeNil)
					So(s, ShouldNotBeNil)
					So(s.close(ctx), ShouldBeNil)
					So(msg, ShouldStartWith, "recreated corrupt (?) db file")
					So(besideDBFile(dbFile), ShouldResemble,
						[]string{convertDBName, convertDBName + ".bk", convertLockName})
				})
			}

			Convey("when the bbolt file is shorter than two of the smallest pages bbolt tries but starts with "+
				"a meta page's magic"+given+", every read of it succeeds to its end, so it is corrupt: the "+
				"start fails with errStoreCorrupt, not ErrDBUnreadable, and restores from any backup", func() {
				addBackup()
				So(os.Truncate(dbFile, 2*boltMinPageSize-1), ShouldBeNil)

				short := sha256Of(dbFile)

				s, msg, err := openStore(ctx, convertStoreConfig(dbFile))

				if !withBackup {
					So(s, ShouldBeNil)
					So(err, ShouldWrap, errStoreCorrupt)
					So(isBoltInvalid(err), ShouldBeTrue)
					So(errors.Is(err, ErrDBUnreadable), ShouldBeFalse)
					So(besideDBFile(dbFile), ShouldResemble, []string{convertDBName, convertLockName})
					So(sha256Of(dbFile), ShouldEqual, short)

					return
				}

				So(err, ShouldBeNil)
				So(s, ShouldNotBeNil)
				So(s.close(ctx), ShouldBeNil)
				So(msg, ShouldStartWith, "recreated corrupt (?) db file")
				So(msg, ShouldContainSubstring, berrors.ErrInvalid.Error())
			})

			Convey("when the bbolt file is invalid to step 4's first open but is whole again by the time its "+
				"reads are made again"+given+", the second open succeeds and the start converts it, keeping "+
				"it at its pre name", func() {
				addBackup()

				pristine, err := os.ReadFile(dbFile)
				So(err, ShouldBeNil)

				damaged := damageAfterValidate(0, func(int64) {
					healed := false

					setBoltSourceReadHook(func(b []byte, off int64) (int, error) {
						if !healed {
							healed = true

							if errw := os.WriteFile(pre, pristine, dbFilePermission); errw != nil {
								return 0, errw
							}
						}

						return readFileRange(pre, b, off)
					})
				})

				So(convertedAnswers(ctx, dbFile, f), ShouldResemble, fromBolt)
				So(*damaged, ShouldBeTrue)
				soConvertedToSegments(pre, dbFile)
				So(sha256Of(pre), ShouldEqual, original)
				So(besideDBFile(dbFile), ShouldNotContain, convertDBName+storeConvertingSuffix)
			})
		}
	})
}

// sha256Of returns the hex sha256 of the file at path.
func sha256Of(path string) string {
	content, err := os.ReadFile(path)
	So(err, ShouldBeNil)

	sum := sha256.Sum256(content)

	return hex.EncodeToString(sum[:])
}

// boltAnswers returns convertAnswers of boltFixtureConvert as the bbolt store
// gave them.
func boltAnswers() map[string][32]byte {
	answers := make(map[string][32]byte)

	for query, digest := range readBoltConvertAnswers().Answers {
		decoded, err := hex.DecodeString(digest)
		So(err, ShouldBeNil)
		So(decoded, ShouldHaveLength, sha256.Size)

		answers[query] = [32]byte(decoded)
	}

	return answers
}

// readBoltConvertAnswers returns what boltFixtureConvertAnswers holds.
func readBoltConvertAnswers() boltConvertAnswers {
	content, err := os.ReadFile(filepath.Join(boltFixtureDir, boltFixtureConvertAnswers))
	So(err, ShouldBeNil)

	var a boltConvertAnswers

	So(json.Unmarshal(content, &a), ShouldBeNil)

	return a
}

// soConvertedToSegments asserts that the closed store at dbFile, converted
// from the bbolt file at boltFile, holds its history in sealed segments and no
// other history file: every key of boltFile's jobscomplete has an entry in
// them, as many as there are, every repgroupToKey entry is an rglookup there
// and every rglookup one, every reverseDepgroupToKey posting is a posting
// there, every learned-requirement sample is a sample there, and each rep
// group's end time in repgroupEndTime is its end time there.
func soConvertedToSegments(boltFile, dbFile string) {
	others := slices.DeleteFunc(dirEntryNames(dbFile), func(name string) bool {
		ext := filepath.Ext(name)

		return name == storeVersionFile || name == storeIdentityFile || ext == checkpointFileExt ||
			ext == wal.SegmentExt || ext == histFileExt
	})
	So(others, ShouldBeEmpty)

	x, err := loadHistIndex(dbFile)
	So(err, ShouldBeNil)
	So(x.segs, ShouldNotBeEmpty)

	complete := boltBucketKeys(boltFile, bucketJobsComplete)
	indexed := 0

	for _, seg := range x.segs {
		indexed += len(seg.keys)
	}

	So(indexed, ShouldEqual, len(complete))

	missing := slices.DeleteFunc(slices.Clone(complete), func(key string) bool {
		k, err := parseLogKey(key)
		if err != nil {
			return false
		}

		_, found := x.lookup(k)

		return found
	})
	So(missing, ShouldBeEmpty)
	So(segmentPostings(x.lookedUp, boltBucketKeys(boltFile, bucketRTK)), ShouldResemble,
		boltBucketKeys(boltFile, bucketRTK))
	So(segmentPostings(x.reverseDeps, boltBucketKeys(boltFile, bucketRDTK)), ShouldResemble,
		boltBucketKeys(boltFile, bucketRDTK))
	soSamplesConverted(boltFile, x)
	soGroupEndsConverted(boltFile, x)
}

// boltBucketEntries returns the key=value entries of the bucket name in the
// closed bbolt file at path, in key order; none if it has no such bucket.
func boltBucketEntries(path string, name []byte) []string {
	b, err := bolt.Open(path, dbFilePermission, &bolt.Options{ReadOnly: true})
	So(err, ShouldBeNil)

	defer func() { So(b.Close(), ShouldBeNil) }()

	var entries []string

	So(b.View(func(tx *bolt.Tx) error {
		bucket := tx.Bucket(name)
		if bucket == nil {
			return nil
		}

		return bucket.ForEach(func(k, v []byte) error {
			entries = append(entries, fmt.Sprintf("%q=%q", k, v))

			return nil
		})
	}), ShouldBeNil)

	return entries
}

// boltBucketKeys returns the keys of the bucket name in the closed bbolt file
// at path, in key order.
func boltBucketKeys(path string, name []byte) []string {
	entries := boltBucketEntries(path, name)
	keys := make([]string, 0, len(entries))

	for _, entry := range entries {
		quoted, _, _ := strings.Cut(entry, "=")

		key, err := strconv.Unquote(quoted)
		So(err, ShouldBeNil)

		keys = append(keys, key)
	}

	return keys
}

// segmentPostings returns, sorted as a bbolt bucket's keys, an entry
// (name, delimiter, key) of each key read calls back with for each name an
// entry of entries starts with.
func segmentPostings(read func(name string, fn func(k logKey)) error, entries []string) []string {
	names := make(map[string]bool)

	for _, entry := range entries {
		cut := len(entry) - logKeyHexLen - len(dbDelimiter)
		names[entry[:cut]] = true
	}

	postings := []string{}

	for name := range names {
		So(read(name, func(k logKey) { postings = append(postings, name+dbDelimiter+k.String()) }), ShouldBeNil)
	}

	slices.Sort(postings)

	return slices.Compact(postings)
}

// soSamplesConverted asserts that x holds every learned-requirement sample of
// the closed bbolt file at boltFile, and no other.
func soSamplesConverted(boltFile string, x *histIndex) {
	n := 0

	for kind, bucket := range histSampleBuckets {
		for _, entry := range boltBucketEntries(boltFile, bucket) {
			quoted, value, _ := strings.Cut(entry, "=")
			key, err := strconv.Unquote(quoted)
			So(err, ShouldBeNil)

			unquoted, err := strconv.Unquote(value)
			So(err, ShouldBeNil)

			v, err := strconv.Atoi(unquoted)
			So(err, ShouldBeNil)

			reqGroup := key[:len(key)-reqStatValueDigits-len(dbDelimiter)]
			So(x.sampleValues(reqGroup, histSampleKind(kind)), ShouldContain, v)

			n++
		}
	}

	held := 0

	for _, samples := range x.samples {
		for kind := range histSampleKinds {
			held += len(samples[kind])
		}
	}

	So(held, ShouldEqual, n)
}

// soGroupEndsConverted asserts that each rep group's end time in the closed
// bbolt file at boltFile's repgroupEndTime is its end time in x.
func soGroupEndsConverted(boltFile string, x *histIndex) {
	for _, entry := range boltBucketEntries(boltFile, bucketRGEndTime) {
		quoted, value, _ := strings.Cut(entry, "=")
		rg, err := strconv.Unquote(quoted)
		So(err, ShouldBeNil)

		unquoted, err := strconv.Unquote(value)
		So(err, ShouldBeNil)

		end, ok := x.groupEnd(rg)
		So(ok, ShouldBeTrue)
		So(end, ShouldEqual, int64(binary.BigEndian.Uint64([]byte(unquoted)))) //nolint:gosec // a unix time
	}
}

// besideDBFile returns the names of the entries in dbFile's directory that
// start with dbFile's name, sorted.
func besideDBFile(dbFile string) []string {
	entries, err := os.ReadDir(filepath.Dir(dbFile))
	So(err, ShouldBeNil)

	var names []string

	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), filepath.Base(dbFile)) {
			names = append(names, entry.Name())
		}
	}

	return names
}

// crashConvertAt makes the nth conversion hook call at point fail with
// errConvertTestCrash, as a crash there would end the conversion, until the
// Convey block ends.
func crashConvertAt(point convertPoint, nth int) {
	calls := 0

	setConvertHook(func(at convertPoint) error {
		if at != point {
			return nil
		}

		calls++
		if calls == nth {
			return errConvertTestCrash
		}

		return nil
	})
}

// setConvertHook makes fn the convert hook until the Convey block ends.
func setConvertHook(fn func(at convertPoint) error) {
	logConvertHook.Store(&fn)
	Reset(func() { logConvertHook.Store(nil) })
}

// convertStoreConfig is the storeConfig of a store of kind at dbFile, with no
// development wipe.
func convertStoreConfig(dbFile string) storeConfig {
	return storeConfig{dbFile: dbFile, dbBkFile: dbFile + ".bk", deployment: internal.Development}
}

// soResumable asserts that err, a failed start's, is not a corrupt store's,
// and that the start left the conversion of the bbolt file at dbFile for the
// next to resume: no dbFile, the bbolt file at its pre name, and .converting
// holding SOURCE, naming it.
func soResumable(dbFile string, err error) {
	So(err, ShouldNotBeNil)
	So(errors.Is(err, errStoreCorrupt), ShouldBeFalse)
	So(besideDBFile(dbFile), ShouldResemble,
		[]string{convertPreName, convertDBName + storeConvertingSuffix, convertLockName})

	source, err := os.ReadFile(filepath.Join(dbFile+storeConvertingSuffix, storeConvertSourceFile))
	So(err, ShouldBeNil)
	So(string(source), ShouldEqual, convertPreName)
}

// soResumeAdvised asserts that err, a failed start's that soResumable
// accepts, ends saying where the conversion of the bbolt file at dbFile was
// left and what to do: let the next open resume it, once the reported problem
// is resolved if unreadable, or put the bbolt file back, then start wr again.
func soResumeAdvised(dbFile string, err error, unreadable bool) {
	So(err.Error(), ShouldEndWith, resumeAdvice(dbFile, unreadable)+", then start wr again")
}

// resumeAdvice is how the error of a conversion of the bbolt file at dbFile
// left to resume ends, without the advice a manager start adds: where the
// bbolt file and the conversion are, and what to do, which for an unreadable
// error includes resolving the reported problem.
func resumeAdvice(dbFile string, unreadable bool) string {
	pre, converting := dbFile+convertPreSuffix, dbFile+storeConvertingSuffix

	once := ""
	if unreadable {
		once = " once the reported problem is resolved"
	}

	return fmt.Sprintf("; the bbolt file is kept at %s and the conversion in %s, which resumes when the "+
		"database is next opened%s, or rename %s back to %s and remove %s to keep using the bbolt file",
		pre, converting, once, pre, dbFile, converting)
}

// resumedPreTakenError is a start's errBoltPreExists for a resumed conversion
// of the bbolt file at dbFile whose pre name is taken while a bbolt file is at
// dbFile: either may be the database, so it says to move aside the one that is
// not, and start wr again.
func resumedPreTakenError(dbFile string) string {
	pre := dbFile + convertPreSuffix

	return fmt.Sprintf("%s: %s; %s names it as where this interrupted conversion keeps the bbolt file, but %s "+
		"is a bbolt file, and one of the two was written since the conversion was interrupted, so move aside "+
		"whichever is not the database to use and start wr again", errBoltPreExists, pre,
		filepath.Join(dbFile+storeConvertingSuffix, storeConvertSourceFile), dbFile)
}

// dbFileTakenError is the error of a start finding something the conversion
// of the bbolt file at dbFile did not write at dbFile once the bbolt file is
// at its pre name: what to move away to resume.
func dbFileTakenError(dbFile string) string {
	return fmt.Sprintf("%s: %s; the bbolt file is left at %s and the conversion in %s, to resume once "+
		"whatever is at %s is moved away", errConvertDBFileTaken, dbFile, dbFile+convertPreSuffix,
		dbFile+storeConvertingSuffix, dbFile)
}

// zeroBoltBucketRoot pads the bucket name of the closed bbolt file at path
// with values under keys no job has, until it has pages of its own, then
// zeroes its root page.
func zeroBoltBucketRoot(path string, name []byte) {
	b, err := bolt.Open(path, dbFilePermission, nil)
	So(err, ShouldBeNil)

	pageSize := int64(b.Info().PageSize)

	var root int64

	So(b.Update(func(tx *bolt.Tx) error {
		bucket := tx.Bucket(name)

		for i := range 8 {
			if errp := bucket.Put(fmt.Appendf(nil, "zz-padding-%d", i), make([]byte, pageSize/2)); errp != nil {
				return errp
			}
		}

		return nil
	}), ShouldBeNil)
	So(b.View(func(tx *bolt.Tx) error {
		root = int64(tx.Bucket(name).Root()) //nolint:gosec // a page id

		return nil
	}), ShouldBeNil)
	So(b.Close(), ShouldBeNil)
	So(root, ShouldBeGreaterThan, 1)

	zeroBoltPage(path, root, pageSize)
}

// zeroBoltPage zeroes page id, of pageSize bytes, of the closed bbolt file at
// path.
func zeroBoltPage(path string, id, pageSize int64) {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	So(err, ShouldBeNil)

	_, err = f.WriteAt(make([]byte, pageSize), id*pageSize)
	So(err, ShouldBeNil)
	So(f.Close(), ShouldBeNil)
}

// putBoltValue puts value under key in bucket of the closed bbolt file at
// path, first deleting key from jobscomplete and jobslive.
func putBoltValue(path string, bucket []byte, key string, value []byte) {
	b, err := bolt.Open(path, dbFilePermission, nil)
	So(err, ShouldBeNil)

	So(b.Update(func(tx *bolt.Tx) error {
		err := errors.Join(tx.Bucket(bucketJobsComplete).Delete([]byte(key)),
			tx.Bucket(bucketJobsLive).Delete([]byte(key)))

		return errors.Join(err, tx.Bucket(bucket).Put([]byte(key), value))
	}), ShouldBeNil)
	So(b.Close(), ShouldBeNil)
}

// dirEntryNames returns the names of the entries in dir, sorted.
func dirEntryNames(dir string) []string {
	entries, err := os.ReadDir(dir)
	So(err, ShouldBeNil)

	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}

	return names
}

// convertedSeqs returns the seq of each record of the checkpoint of the
// converted store in dir and of each record of its sealed history segments,
// sorted, asserting the checkpoint header's max seq is the highest and its
// counts of live jobs and records are its spec records and records.
func convertedSeqs(dir string) []uint64 {
	header, offsets, f, err := openCheckpoint(dir, convertWalFrom)
	So(err, ShouldBeNil)

	defer func() { So(f.Close(), ShouldBeNil) }()

	var (
		seqs  []uint64
		specs uint64
	)

	So(eachCheckpointRecord(f, offsets, convertWalFrom|checkpointRefFlag, func(_ wal.Ref, rec []byte) error {
		parsed, errp := parseLogRecord(rec)
		seqs = append(seqs, parsed.seq)

		if parsed.typ == logRecSpec {
			specs++
		}

		return errp
	}), ShouldBeNil)

	So(header.live, ShouldEqual, specs)
	So(header.records, ShouldEqual, len(seqs))

	for _, rec := range convertedSegmentRecords(dir) {
		seqs = append(seqs, binary.LittleEndian.Uint64(rec[1:]))
	}

	slices.Sort(seqs)
	So(header.maxSeq, ShouldEqual, seqs[len(seqs)-1])

	return seqs
}

// convertedSegmentRecords returns each record of the sealed history segments
// of the store in dir, in order: completed-job and rglookup records.
func convertedSegmentRecords(dir string) [][]byte {
	numbers, err := histSegmentNumbers(dir)
	So(err, ShouldBeNil)

	var recs [][]byte

	for _, n := range numbers {
		footer, _, _, errf := readHistFooter(dir, n)
		So(errf, ShouldBeNil)

		f, erro := os.Open(histSegmentPath(dir, n))
		So(erro, ShouldBeNil)

		So(eachCheckpointRecord(f, footer.blocks, n, func(_ wal.Ref, rec []byte) error {
			recs = append(recs, slices.Clone(rec))

			return nil
		}), ShouldBeNil)
		So(f.Close(), ShouldBeNil)
	}

	return recs
}

// openStoreOf opens the store of kind at dbFile, with no development wipe, and
// asserts it opened. The caller closes it.
func openStoreOf(ctx context.Context, dbFile string) store {
	s, _, err := openStore(ctx, convertStoreConfig(dbFile))
	So(err, ShouldBeNil)

	return s
}

// zeroBoltTopRoot zeroes the page of the closed bbolt file at path that holds
// its top-level root bucket, so that looking up any bucket, the meta bucket
// with the schema stamp first, panics.
func zeroBoltTopRoot(path string) {
	pageSize, root := boltTopRoot(path)
	zeroBoltPage(path, root, pageSize)
}

// boltTopRoot returns the page size of the closed bbolt file at path and the
// page id of its top-level root bucket, which holds every named bucket.
func boltTopRoot(path string) (pageSize, root int64) {
	b, err := bolt.Open(path, dbFilePermission, &bolt.Options{ReadOnly: true})
	So(err, ShouldBeNil)

	So(b.View(func(tx *bolt.Tx) error {
		root = int64(tx.Cursor().Bucket().Root()) //nolint:gosec // a page id

		return nil
	}), ShouldBeNil)

	pageSize = int64(b.Info().PageSize)
	So(b.Close(), ShouldBeNil)
	So(root, ShouldBeGreaterThan, 1)

	return pageSize, root
}

// zeroBoltTopLeafWithoutMeta pads the inline buckets of the closed bbolt file
// at path until its top-level root bucket splits into a branch page over
// leaves, then zeroes a leaf that does not hold the meta bucket, so the schema
// stamp still reads but looking up some other bucket panics.
func zeroBoltTopLeafWithoutMeta(path string) {
	b, err := bolt.Open(path, dbFilePermission, nil)
	So(err, ShouldBeNil)

	So(b.Update(func(tx *bolt.Tx) error {
		for _, name := range [][]byte{bucketEnvs, bucketLGs, bucketRGs, bucketDTK, bucketRDTK, bucketJobRAM,
			bucketJobDisk, bucketJobSecs} {
			bucket := tx.Bucket(name)
			if bucket == nil {
				continue
			}

			for i := range 3 {
				if errp := bucket.Put(fmt.Appendf(nil, "zz-padding-%d", i), make([]byte, 200)); errp != nil {
					return errp
				}
			}
		}

		return nil
	}), ShouldBeNil)
	So(b.Close(), ShouldBeNil)

	pageSize, root := boltTopRoot(path)
	children := boltBranchChildren(path, root, pageSize)
	So(len(children), ShouldBeGreaterThan, 1)

	metaChild := 0

	for i, child := range children {
		if bytes.Compare(child.first, bucketMeta) <= 0 {
			metaChild = i
		}
	}

	victim := children[0].id
	if metaChild == 0 {
		victim = children[1].id
	}

	zeroBoltPage(path, victim, pageSize)
}

// boltBranchChildren returns the children of branch page id, of pageSize
// bytes, of the closed bbolt file at path, asserting it is a branch page.
func boltBranchChildren(path string, id, pageSize int64) []boltBranchChild {
	const (
		pageHeaderSize    = 16
		branchElementSize = 16
		branchPageFlag    = 0x01
	)

	f, err := os.Open(path)
	So(err, ShouldBeNil)

	page := make([]byte, pageSize)
	_, err = f.ReadAt(page, id*pageSize)
	So(err, ShouldBeNil)
	So(f.Close(), ShouldBeNil)

	So(binary.LittleEndian.Uint16(page[8:]), ShouldEqual, branchPageFlag)

	count := int(binary.LittleEndian.Uint16(page[10:]))
	children := make([]boltBranchChild, count)

	for i := range count {
		at := pageHeaderSize + i*branchElementSize
		pos := int(binary.LittleEndian.Uint32(page[at:]))
		size := int(binary.LittleEndian.Uint32(page[at+4:]))
		children[i] = boltBranchChild{
			id:    int64(binary.LittleEndian.Uint64(page[at+8:])), //nolint:gosec // a page id
			first: page[at+pos : at+pos+size],
		}
	}

	return children
}

// damageBoltMetaPages flips a byte inside each of the bbolt file's two meta
// pages, past their magic, so both fail their checksum.
func damageBoltMetaPages(path string) {
	b, err := os.OpenFile(path, os.O_RDWR, 0)
	So(err, ShouldBeNil)

	pageSize := int64(os.Getpagesize())

	for page := range int64(2) {
		at := page*pageSize + boltMetaMagicOffset + 8

		one := make([]byte, 1)
		_, err = b.ReadAt(one, at)
		So(err, ShouldBeNil)

		one[0] ^= 0xff
		_, err = b.WriteAt(one, at)
		So(err, ShouldBeNil)
	}

	So(b.Close(), ShouldBeNil)
}

// encodedTestJob is job's bbolt record.
func encodedTestJob(job *Job) []byte {
	var encoded []byte

	So(codec.NewEncoderBytes(&encoded, new(codec.BincHandle)).Encode(job), ShouldBeNil)

	return encoded
}

// failBoltSourceStat makes rereadBoltPageSize's look at the size of the file
// at path fail with errno, until the Convey block ends.
func failBoltSourceStat(path string, errno syscall.Errno) {
	stat := func() (fs.FileInfo, error) { //nolint:unparam // the seam's signature is Stat's; every look fails
		return nil, &fs.PathError{Op: "stat", Path: path, Err: errno}
	}

	boltSourceStatHook.Store(&stat)
	Reset(func() { boltSourceStatHook.Store(nil) })
}

// failBoltSourceByte makes each read rereadBoltPageSize makes that covers
// the byte at offset at fail with errno, as a device with an unreadable sector
// there would, and every other read of the file at path, until the Convey
// block ends.
func failBoltSourceByte(path string, at int64, errno syscall.Errno) {
	setBoltSourceReadHook(func(b []byte, off int64) (int, error) {
		if off <= at && at < off+int64(len(b)) {
			return 0, &fs.PathError{Op: "read", Path: path, Err: errno}
		}

		return readFileRange(path, b, off)
	})
}

// setBoltSourceReadHook makes read the read rereadBoltPageSize makes, until
// the Convey block ends.
func setBoltSourceReadHook(read func(b []byte, off int64) (int, error)) {
	boltSourceReadHook.Store(&read)
	Reset(func() { boltSourceReadHook.Store(nil) })
}

// readFileRange reads len(b) bytes of the file at path from off into b, as
// ReadAt does.
func readFileRange(path string, b []byte, off int64) (int, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}

	n, err := f.ReadAt(b, off)
	if errc := f.Close(); err == nil {
		err = errc
	}

	return n, err
}

// isBoltInvalid reports whether err wraps bbolt's ErrInvalid, for the tests
// of other files, which may not import bbolt (F5 test 1).
func isBoltInvalid(err error) bool {
	return errors.Is(err, berrors.ErrInvalid)
}

// TestStoreFreeSpaceWhereRelativeDBFile covers the directory that a refusal
// for want of free space names, for a db file configured relative to the
// working directory: the db file's directory as configured, adding the
// directory whose space it measured only when that is elsewhere, as when a
// link leads there.
func TestStoreFreeSpaceWhereRelativeDBFile(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	original, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}

	Convey("Given a working directory, and 1 byte of free space", t, func() {
		Reset(func() { So(os.Chdir(original), ShouldBeNil) })

		wd := t.TempDir()

		reportFreeSpace(1)

		sizeOf := func(path string) int64 {
			info, err := os.Stat(path)
			So(err, ShouldBeNil)

			return info.Size()
		}

		Convey("an open of a bbolt db file in it, named relatively, fails with errNotEnoughSpace naming only "+
			"the db file's directory as configured", func() {
			writeConvertFixture(filepath.Join(wd, convertDBName))
			t.Chdir(wd)

			_, _, err := openStore(ctx, convertStoreConfig(convertDBName))
			So(err, ShouldWrap, errNotEnoughSpace)
			So(err.Error(), ShouldEqual, fmt.Sprintf("%s: converting %s needs %d bytes free in ., which has 1",
				errNotEnoughSpace, convertDBName, sizeOf(convertDBName)))
		})

		Convey("an open of a db file in it, named relatively, that links to a bbolt file in another directory, "+
			"fails with errNotEnoughSpace naming the db file's directory as configured, on the target's", func() {
			target := filepath.Join(t.TempDir(), "target.db")
			writeConvertFixture(target)
			So(os.Symlink(target, filepath.Join(wd, convertDBName)), ShouldBeNil)
			t.Chdir(wd)

			_, _, err := openStore(ctx, convertStoreConfig(convertDBName))
			So(err, ShouldWrap, errNotEnoughSpace)
			So(err.Error(), ShouldEqual, fmt.Sprintf("%s: converting %s needs %d bytes free in . (on %s), which "+
				"has 1", errNotEnoughSpace, convertDBName, sizeOf(target), filepath.Dir(target)))
		})

		Convey("an open of a bbolt db file in it, named relatively from a directory in it by going up, fails "+
			"with errNotEnoughSpace naming the db file's directory as configured, keeping its \"..\"", func() {
			writeConvertFixture(filepath.Join(wd, convertDBName))
			reached, err := filepath.EvalSymlinks(wd)
			So(err, ShouldBeNil)
			So(os.Mkdir(filepath.Join(wd, "sub"), 0o700), ShouldBeNil)
			t.Chdir(filepath.Join(wd, "sub"))

			dbFile := filepath.Join("..", convertDBName)
			_, _, err = openStore(ctx, convertStoreConfig(dbFile))
			So(err, ShouldWrap, errNotEnoughSpace)
			So(err.Error(), ShouldEqual, fmt.Sprintf("%s: converting %s needs %d bytes free in .. (on %s), which "+
				"has 1", errNotEnoughSpace, dbFile, sizeOf(dbFile), reached))
		})

		Convey("a production open of no db file in it, named relatively, restoring an old bbolt backup, fails "+
			"with errNotEnoughSpace naming only the db file's directory as configured", func() {
			backup, _ := boltRestoreBackup(t)
			cfg := storeConfig{dbFile: convertDBName, dbBkFile: backup, deployment: internal.Production}

			t.Chdir(wd)

			result := openRestoring(ctx, cfg)
			So(result.err, ShouldWrap, errNotEnoughSpace)
			So(result.err.Error(), ShouldEqual, fmt.Sprintf("%s: converting %s needs %d bytes free in ., which "+
				"has 1", errNotEnoughSpace, backup, sizeOf(backup)))
			So(convertDBName, shouldNotExist)
		})
	})
}

// TestStoreConvertSymlinkedDBFileErrors covers spec 2d.2 for a conversion: a
// db file that is a symbolic link is converted at its target, but the
// conversion's errors name the db file as configured, except where they are
// about the kept pre file: the file to unlock, or, after step 3, the file whose
// size needs free space. It is here, not beside
// TestStoreOpenSymlinkedDBFileErrors, because it reaches bbolt (spec F5).
func TestStoreConvertSymlinkedDBFileErrors(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a db file that is a symbolic link to a path in another directory", t, func() {
		cfg, _ := logStoreOpenConfig(t)
		target := filepath.Join(t.TempDir(), "target.db")
		So(os.Symlink(target, cfg.dbFile), ShouldBeNil)

		Convey("with a bbolt file at the target stamped one past the current schema, an open fails with "+
			"errDBSchemaTooNew naming the db file as configured, not the target", func() {
			writeRawBoltDB(target, schemaStamp(currentDBSchemaVersion+1),
				map[string]map[string][]byte{string(bucketJobsComplete): {}})

			_, _, err := openStore(ctx, cfg)
			So(err, ShouldWrap, errDBSchemaTooNew)
			So(err.Error(), ShouldEqual, fmt.Sprintf("%s: %s has schema version %d, this wr supports up to %d; "+
				"use a newer wr", errDBSchemaTooNew, cfg.dbFile, currentDBSchemaVersion+1, currentDBSchemaVersion))
		})

		Convey("with a bbolt file at the target larger than the free space, an open fails with "+
			"errNotEnoughSpace naming the db file and its directory as configured, and the target's directory "+
			"whose space it measured", func() {
			writeConvertFixture(target)

			info, err := os.Stat(target)
			So(err, ShouldBeNil)

			need := uint64(info.Size()) //nolint:gosec // a file size
			reportFreeSpace(need - 1)

			_, _, err = openStore(ctx, cfg)
			So(err, ShouldWrap, errNotEnoughSpace)
			So(err.Error(), ShouldEqual, fmt.Sprintf("%s: converting %s needs %d bytes free in %s (on %s), which "+
				"has %d", errNotEnoughSpace, cfg.dbFile, need, filepath.Dir(cfg.dbFile), filepath.Dir(target),
				need-1))
		})

		for what, tc := range map[string]struct {
			fail  func()
			cause string
		}{
			"measuring the free space on its filesystem": {
				fail:  failFreeSpace,
				cause: "measuring free space in " + filepath.Dir(cfg.dbFile) + " (on " + filepath.Dir(target) + ")",
			},
			"the stat of it for its size": {fail: failBoltSizeStat, cause: boltSizeStatCause},
		} {
			Convey("with a bbolt file at the target, when "+what+" fails with EIO, an open fails with "+
				"ErrDBUnreadable naming the db file as configured, not the target, and changes nothing", func() {
				writeConvertFixture(target)
				original := sha256Of(target)

				tc.fail()

				_, _, err := openStore(ctx, cfg)
				So(err, ShouldWrap, ErrDBUnreadable)
				So(errors.Is(err, errStoreCorrupt), ShouldBeFalse)
				So(err.Error(), ShouldEqual, fmt.Sprintf("%s %s (%s: %s); it has been left untouched, so resolve "+
					"the reported problem and start wr again", ErrDBUnreadable, cfg.dbFile, tc.cause, syscall.EIO))
				So(sha256Of(target), ShouldEqual, original)
				So(target+storeConvertingSuffix, shouldNotExist)
				soLinkTo(cfg.dbFile, target)
			})
		}

		Convey("with a bbolt file at the target whose conversion crashed after step 3, and less free space "+
			"than it, the resuming open fails with errNotEnoughSpace naming the kept pre file at the target and "+
			"the db file's directory as configured, on the target's", func() {
			writeConvertFixture(target)
			crashConvertAt(convertAtRenamed, 1)

			_, _, err := openStore(ctx, cfg)
			So(err, ShouldWrap, errConvertTestCrash)
			logConvertHook.Store(nil)

			pre := target + convertPreSuffix
			info, err := os.Stat(pre)
			So(err, ShouldBeNil)

			need := uint64(info.Size()) //nolint:gosec // a file size
			reportFreeSpace(need - 1)

			_, _, err = openStore(ctx, cfg)
			So(err, ShouldWrap, errNotEnoughSpace)
			So(err.Error(), ShouldEqual, fmt.Sprintf("%s: converting %s needs %d bytes free in %s (on %s), which "+
				"has %d", errNotEnoughSpace, pre, need, filepath.Dir(cfg.dbFile), filepath.Dir(target), need-1))
			soLinkTo(cfg.dbFile, target)
		})

		Convey("with a bbolt file at the target whose top-level root page is damaged, and no backup, an open "+
			"fails with errStoreCorrupt naming the db file as configured, not the target", func() {
			writeConvertFixture(target)
			zeroBoltTopRoot(target)

			_, _, err := openStore(ctx, cfg)
			So(err, ShouldWrap, errStoreCorrupt)
			So(err.Error(), ShouldStartWith, errStoreCorrupt.Error()+": bbolt database "+cfg.dbFile+": ")
		})

		Convey("with a bbolt file at the target that an older manager holds, an open fails with ErrDBLocked "+
			"naming the db file as configured, not the target", func() {
			writeConvertFixture(target)

			held, err := bolt.Open(target, dbFilePermission, nil)
			So(err, ShouldBeNil)
			Reset(func() { So(held.Close(), ShouldBeNil) })

			previous := managerDBOpenTimeout

			Reset(func() { managerDBOpenTimeout = previous })

			managerDBOpenTimeout = 100 * time.Millisecond

			_, _, err = openStore(ctx, cfg)
			So(err, ShouldWrap, ErrDBLocked)
			So(err.Error(), ShouldEqual, ErrDBLocked.Error()+": "+cfg.dbFile)
		})

		Convey("with a conversion of the target that crashed after step 3, whose kept bbolt file an older "+
			"manager holds, an open fails with ErrDBLocked naming that kept file, which is where it is", func() {
			writeConvertFixture(target)
			crashConvertAt(convertAtRenamed, 1)

			_, _, err := openStore(ctx, cfg)
			So(err, ShouldWrap, errConvertTestCrash)

			logConvertHook.Store(nil)

			held, err := bolt.Open(target+convertPreSuffix, dbFilePermission, nil)
			So(err, ShouldBeNil)
			Reset(func() { So(held.Close(), ShouldBeNil) })

			previous := managerDBOpenTimeout

			Reset(func() { managerDBOpenTimeout = previous })

			managerDBOpenTimeout = 100 * time.Millisecond

			_, _, err = openStore(ctx, cfg)
			So(err, ShouldWrap, ErrDBLocked)
			So(err.Error(), ShouldEqual, ErrDBLocked.Error()+": "+target+convertPreSuffix)
		})

		Convey("with a bbolt file at the target holding a limit it cannot convert, an open fails with "+
			"errBoltUnconvertible naming the db file as configured, not the target", func() {
			writeConvertFixture(target)
			putBoltValue(target, bucketLGs, convertLimitGroup, []byte{0, 0, 3})

			_, _, err := openStore(ctx, cfg)
			So(err, ShouldWrap, errBoltUnconvertible)
			So(err.Error(), ShouldEqual, "bbolt database "+cfg.dbFile+", left as it was: "+
				errBoltUnconvertible.Error()+`: limit group "`+convertLimitGroup+`" has a 3 byte limit`)
		})

		// soReadErrorNames asserts that err, a start's, is ErrDBUnreadable for
		// an EIO reading the first meta page, naming only name.
		soReadErrorNames := func(err error, name string) {
			So(err, ShouldWrap, ErrDBUnreadable)
			So(err, ShouldWrap, syscall.EIO)
			So(err.Error(), ShouldEqual, fmt.Sprintf("%s %s (%s: read at offset 0: %s); it has been left "+
				"untouched, so resolve the reported problem and start wr again", ErrDBUnreadable, name,
				errConvertSourceRead, syscall.EIO))
		}

		Convey("with a bbolt file at the target whose first meta page fails to read with EIO, an open fails "+
			"with ErrDBUnreadable naming the db file as configured, not the target", func() {
			writeConvertFixture(target)
			invalidateBoltMetaPages(target)
			failBoltSourceByte(target, boltFaultInPage, syscall.EIO)

			_, _, err := openStore(ctx, cfg)
			soReadErrorNames(err, cfg.dbFile)
		})

		Convey("with a conversion of the target that crashed after step 3, whose kept bbolt file's first meta "+
			"page fails to read with EIO, an open fails with ErrDBUnreadable naming that kept file, which is "+
			"where it is", func() {
			writeConvertFixture(target)
			crashConvertAt(convertAtRenamed, 1)

			_, _, err := openStore(ctx, cfg)
			So(err, ShouldWrap, errConvertTestCrash)

			logConvertHook.Store(nil)

			invalidateBoltMetaPages(target + convertPreSuffix)
			failBoltSourceByte(target+convertPreSuffix, boltFaultInPage, syscall.EIO)

			_, _, err = openStore(ctx, cfg)
			soReadErrorNames(err, target+convertPreSuffix)
		})
	})
}

// invalidateBoltMetaPages makes the closed bbolt file at path one bbolt takes
// for invalid, as it takes meta pages it could not read (it drops the read
// errors), but hasBoltMagic still takes for bbolt: no magic in its first
// meta page, and a second that fails its checksum.
func invalidateBoltMetaPages(path string) {
	const checksumAt = 56 // after the magic, in a meta page

	pageSize := int64(os.Getpagesize())
	zeroBoltPage(path, 0, pageSize)
	flipByteAt(path, pageSize+boltMetaMagicOffset+checksumAt)
}

// TestStoreConvertSourceFault tests that a memory fault reading the bbolt
// file being converted is a read error of it (spec E1, amended 2026-12-09).
func TestStoreConvertSourceFault(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a bbolt DB built by the bbolt store", t, func() {
		dir := t.TempDir()
		dbFile := filepath.Join(dir, convertDBName)
		f := writeConvertFixture(dbFile)
		fromBolt := boltAnswers()
		original := sha256Of(dbFile)

		Convey("when step 4's read of a page of it faults, as paging in a page the file holds fails with EIO "+
			"over NFS, the start fails with ErrDBUnreadable, not as corrupt nor as the converter's own "+
			"panic, leaving the conversion for the next start to resume, which converts", func() {
			setConvertHook(func(at convertPoint) error {
				if at == convertAtCounted {
					panic(fakePageFaultError{})
				}

				return nil
			})

			s, _, err := openStore(ctx, convertStoreConfig(dbFile))
			So(s, ShouldBeNil)
			So(err, ShouldWrap, ErrDBUnreadable)
			So(err, ShouldWrap, errConvertSourceRead)
			So(err, ShouldWrap, errBoltPageFault)
			So(errors.Is(err, errConvertPanicked), ShouldBeFalse)
			So(err.Error(), ShouldContainSubstring, dbFile+convertPreSuffix)
			soResumable(dbFile, err)
			soResumeAdvised(dbFile, err, true)
			So(err.Error(), ShouldNotContainSubstring, "so resolve the reported problem")

			logConvertHook.Store(nil)

			So(convertedAnswers(ctx, dbFile, f), ShouldResemble, fromBolt)
			So(sha256Of(dbFile+convertPreSuffix), ShouldEqual, original)
		})
	})
}

// TestServeReportsPostUpgradeWhilePreparingListener proves that a Serve whose
// store open converted a bbolt database reports the post-upgrade startup
// phase, as `wr manager status` shows it, from its first report: it holds
// Serve at prepareListener, the first to read the CA file, by making that file
// a FIFO with no writer, reads the sidecar there, then lets Serve read the CA
// as empty, which fails it.
func TestServeReportsPostUpgradeWhilePreparingListener(t *testing.T) {
	if runnermode || servermode {
		return
	}

	Convey("Serve after converting a bbolt DB reports the post-upgrade phase while it prepares to listen", t, func() {
		ctx := context.Background()
		_, serverConfig, _, _, _ := jobqueueTestInit(true)
		serverConfig.dontWipeDevDB = true

		writeConvertFixture(serverConfig.DBFile)

		serverConfig.CAFile = filepath.Join(t.TempDir(), "ca.pem")
		So(syscall.Mkfifo(serverConfig.CAFile, ownerReadWrite), ShouldBeNil)

		serveResult := make(chan serveStartupResult, 1)

		go func() {
			server, _, token, err := Serve(ctx, serverConfig)
			serveResult <- serveStartupResult{server: server, token: token, err: err}
		}()

		// Serve converts the fixture and opens the store, bounded by
		// managerDBOpenTimeout, before it reports either phase
		var status internal.DBUpgradeStatus

		phases := []string{internal.DBUpgradePostStartupState, internal.DBStartupPrepareState}
		deadline := time.Now().Add(managerDBOpenTimeout + dgbDeadlineSlack)

		for status.State == "" && time.Now().Before(deadline) {
			read, _, err := internal.ReadDBUpgradeStatus(serverConfig.DBFile)
			if err == nil && slices.Contains(phases, read.State) {
				status = read
			}

			time.Sleep(10 * time.Millisecond)
		}

		So(releaseFIFOReaderEmpty(serverConfig.CAFile, dgbDeadlineSlack), ShouldBeTrue)

		select {
		case result := <-serveResult:
			if result.server != nil {
				result.server.Stop(ctx, true)
			}

			So(result.err, ShouldNotBeNil)
		case <-time.After(recoveryWaitTimeout):
			So("Serve did not return after reading an empty CA file", ShouldBeBlank)
		}

		So(status.State, ShouldEqual, internal.DBUpgradePostStartupState)
	})
}

// releaseFIFOReaderEmpty opens the FIFO at path for writing and closes it,
// so a reader blocked opening it reads it as empty, trying until within
// before a reader has it open. It reports whether one did.
func releaseFIFOReaderEmpty(path string, within time.Duration) bool {
	deadline := time.Now().Add(within)

	for {
		fd, err := syscall.Open(path, syscall.O_WRONLY|syscall.O_NONBLOCK, 0)
		if err == nil {
			return syscall.Close(fd) == nil
		}

		if time.Now().After(deadline) {
			return false
		}

		time.Sleep(10 * time.Millisecond)
	}
}

// addConvertFaultBackup puts a store backup at dbFile + ".bk".
func addConvertFaultBackup(ctx context.Context, dbFile string) {
	other := filepath.Join(filepath.Dir(dbFile), "backup-src", convertDBName)
	So(os.MkdirAll(filepath.Dir(other), logStoreDirPerm), ShouldBeNil)
	writeConvertFixture(other)
	So(openStoreOf(ctx, other).close(ctx), ShouldBeNil)
	So(os.Rename(other, dbFile+".bk"), ShouldBeNil)
	So(os.RemoveAll(filepath.Dir(other)), ShouldBeNil)
}

// boltConvertAnswers is the content of boltFixtureConvertAnswers.
type boltConvertAnswers struct {
	Keys      []string
	EnvKeys   []string
	ReqGroups []string
	Answers   map[string]string
}

// fakePageFaultError is a panic value as the runtime's for a memory fault under
// debug.SetPanicOnFault: an error with the faulting address.
type fakePageFaultError struct{}

// Error describes the fault.
func (fakePageFaultError) Error() string {
	return "a fake page fault"
}

// Addr returns the faulting address.
func (fakePageFaultError) Addr() uintptr {
	return 1 << 40
}

// soRestoredThenOpens asserts that a start restores dbFile from its backup,
// leaving no pre name or .converting, and that the next start opens the
// restored store without restoring again.
func soRestoredThenOpens(ctx context.Context, dbFile string) {
	s, msg, err := openStore(ctx, convertStoreConfig(dbFile))
	So(err, ShouldBeNil)
	So(s, ShouldNotBeNil)
	So(s.close(ctx), ShouldBeNil)
	So(msg, ShouldStartWith, "recreated corrupt (?) db file")
	So(msg, ShouldContainSubstring, errBoltTruncated.Error())
	So(besideDBFile(dbFile), ShouldResemble, []string{convertDBName, convertDBName + ".bk", convertLockName})

	s, msg, err = openStore(ctx, convertStoreConfig(dbFile))
	So(err, ShouldBeNil)
	So(s, ShouldNotBeNil)
	So(s.close(ctx), ShouldBeNil)
	So(msg, ShouldNotContainSubstring, "recreated")
}

// TestStoreConvertLongestPreName proves that the conversion of a bbolt file
// whose pre name is exactly the longest a SOURCE may hold resumes after a crash
// after step 3, and that a SOURCE one byte longer is refused.
func TestStoreConvertLongestPreName(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a bbolt file whose name makes a pre name of exactly the longest a SOURCE may hold", t, func() {
		dir := t.TempDir()
		base := strings.Repeat("d", storeConvertSourceMax-len(convertPreSuffix))
		dbFile := filepath.Join(dir, base)
		pre := dbFile + convertPreSuffix
		So(len(filepath.Base(pre)), ShouldEqual, storeConvertSourceMax)

		copyBoltFixtureTo(boltFixtureOneJob, dbFile)
		original := sha256Of(dbFile)

		crashConvertAt(convertAtRenamed, 1)

		_, _, err := openStore(ctx, convertStoreConfig(dbFile))
		So(err, ShouldWrap, errConvertTestCrash)

		logConvertHook.Store(nil)

		source := filepath.Join(dbFile+storeConvertingSuffix, storeConvertSourceFile)

		Convey("a start resumes the conversion SOURCE names, keeping the bbolt file at its pre name", func() {
			s, _, err := openStore(ctx, convertStoreConfig(dbFile))
			So(err, ShouldBeNil)
			So(s.close(ctx), ShouldBeNil)
			So(isStoreDir(dbFile), ShouldBeTrue)
			So(sha256Of(pre), ShouldEqual, original)
		})

		Convey("with one byte more in SOURCE, a start fails with errBadConvertSource and changes nothing", func() {
			So(os.WriteFile(source, []byte(filepath.Base(pre)+"x"), dbFilePermission), ShouldBeNil)

			before := storeDirIdentity(t, dir)

			_, _, err := openStore(ctx, convertStoreConfig(dbFile))
			So(err, ShouldWrap, errBadConvertSource)
			So(storeDirIdentity(t, dir), ShouldResemble, before)
		})
	})
}

// copyBoltFixture copies the bbolt fixture of the given name into a new
// temporary directory as convertDBName, returning its path.
func copyBoltFixture(t *testing.T, name string) string {
	t.Helper()

	dbFile := filepath.Join(t.TempDir(), convertDBName)
	copyBoltFixtureTo(name, dbFile)

	return dbFile
}

// copyBoltFixtureTo copies the bbolt fixture of the given name to dbFile.
func copyBoltFixtureTo(name, dbFile string) {
	copyTestFile(filepath.Join(boltFixtureDir, name), dbFile)
	So(os.Chmod(dbFile, dbFilePermission), ShouldBeNil)
}

// copyTestFile copies the file at src to dst.
func copyTestFile(src, dst string) {
	in, err := os.Open(src)
	So(err, ShouldBeNil)

	defer func() { So(in.Close(), ShouldBeNil) }()

	out, err := os.Create(dst)
	So(err, ShouldBeNil)

	_, err = io.Copy(out, in)
	So(err, ShouldBeNil)
	So(out.Close(), ShouldBeNil)
}

// convertedAnswers opens dbFile as the log store, converting it, and returns
// convertAnswers of it.
func convertedAnswers(ctx context.Context, dbFile string, f convertFixture) map[string][32]byte {
	s := openStoreOf(ctx, dbFile)
	defer func() { So(s.close(ctx), ShouldBeNil) }()

	return convertAnswers(ctx, s, f)
}

// convertAnswers asks s every read of the store interface (the A5 query set)
// about f's keys, rep groups, dep groups, envs, limits and req groups, and
// returns each answer's storeDigest by query.
func convertAnswers(ctx context.Context, s store, f convertFixture) map[string][32]byte {
	a := make(map[string][32]byte)

	jobs, _, err := s.recoverIncompleteJobs()
	a["recoverIncompleteJobs"] = storeDigest(jobs, err)

	for _, key := range f.keys {
		live, errl := s.checkIfLive(key)
		a["checkIfLive "+key] = storeDigest(live, errl)
		complete, errc := s.checkIfComplete(key)
		a["checkIfComplete "+key] = storeDigest(complete, errc)
		stdo, stde := s.retrieveJobStd(ctx, key)
		a["retrieveJobStd "+key] = storeDigest(stdo, stde)
	}

	byKeys, err := s.retrieveCompleteJobsByKeys(f.keys)
	a["retrieveCompleteJobsByKeys"] = storeDigest(byKeys, err)

	rgs := []string{convertRG1, convertRG2, convertDupRG, convertNeverRG, convertMovedFromRG, convertMovedToRG}
	for _, rg := range rgs {
		convertRepGroupAnswers(s, rg, a)
	}

	for name, cutoff := range map[string]time.Time{"every": {}, "later": f.t0.Add(15 * time.Second)} {
		recent, errr := s.retrieveCompleteJobsRecent(cutoff)
		a["retrieveCompleteJobsRecent "+name] = storeDigest(recent, errr)
	}

	last, err := s.retrieveLastCompletionTimeByRepGroup(rgs)
	a["retrieveLastCompletionTimeByRepGroup"] = storeDigest(last, err)

	repGroups, err := s.retrieveRepGroups()
	a["retrieveRepGroups"] = storeDigest(repGroups, err)

	for _, envKey := range f.envKeys {
		a["retrieveEnv "+envKey] = storeDigest(s.retrieveEnv(ctx, envKey))
	}

	limitGroups := []string{convertLimitGroup, "convert-never-limit"}
	for _, group := range limitGroups {
		a["retrieveLimitGroup "+group] = storeDigest(s.retrieveLimitGroup(ctx, group))
	}

	limits, err := s.retrieveStoredLimits(limitGroups)
	a["retrieveStoredLimits"] = storeDigest(limits, err)

	seen, err := s.depGroupsEverSeen([]string{convertDepGroup, convertNeverDepGroup})
	a["depGroupsEverSeen"] = storeDigest(seen, err)

	for _, dg := range []string{convertDepGroup, convertOldDepGroup, convertNewDepGroup, convertNeverDepGroup} {
		queue, update, errd := storeDependentJobs(s, map[string]bool{dg: true})
		a["dependentJobs "+dg] = storeDigest(queue, update, errd)
	}

	for _, reqGroup := range f.reqGroups {
		a["refreshReqGroupRecs "+reqGroup] = storeDigest(s.refreshReqGroupRecs(reqGroup))
	}

	return a
}

// convertRepGroupAnswers adds to a the digests of the rep-group reads of rg.
func convertRepGroupAnswers(s store, rg string, a map[string][32]byte) {
	byRG, err := s.retrieveCompleteJobsByRepGroup(rg)
	a["retrieveCompleteJobsByRepGroup "+rg] = storeDigest(byRG, err)

	page, err := s.retrieveOldestCompleteJobsByRepGroup(rg, completeJobsQuery{
		group: func(f *archivedJobFacets) (string, bool) { return fmt.Sprint(f.State), true },
		limit: func(string) int { return 2 },
	})
	So(err, ShouldBeNil)

	a["retrieveOldestCompleteJobsByRepGroup "+rg] = storeDigest(page.jobs, page.counted, page.fetched)

	for _, details := range []bool{false, true} {
		status, errs := s.retrieveCompleteJobStatusByRepGroup(rg, details)
		So(errs, ShouldBeNil)

		a[fmt.Sprintf("retrieveCompleteJobStatusByRepGroup %s %t", rg, details)] = storeDigest(
			historyStatusSummaryOf(status))
	}

	a["repGroupHasHistory "+rg] = storeDigest(s.repGroupHasHistory(rg))

	budget := newArchivedBytesBudget()
	err = s.spendArchivedBytesByRepGroup(rg, budget)
	a["spendArchivedBytesByRepGroup "+rg] = storeDigest(budget.priced, err)
}

// historyStatusSummaryOf is a RepGroupStatus as a string, its times as
// instants, so that statuses whose times differ only in location compare.
func historyStatusSummaryOf(status *RepGroupStatus) string {
	return fmt.Sprintf("%v %+v %+v %+v %+v %d %d", status.Counts, status.Memory, status.Disk, status.Walltime,
		status.CPUtime, status.StartTime.UnixNano(), status.EndTime.UnixNano())
}

// storeDependentJobs is s's dependents query, which is no read of the store
// interface: the log store's dependentJobs, of depGroups and no new keys.
func storeDependentJobs(s store, depGroups map[string]bool) ([]*Job, []*Job, error) {
	switch st := s.(type) {
	case *logStore:
		return st.dependentJobs(depGroups, map[string]bool{})
	default:
		return nil, nil, fmt.Errorf("%w: %T", errNoDependentsQuery, s)
	}
}

// convertedOutranked changes the state of f's reserved job, which s converted
// live, and adds and archives again f's done1 job, which s converted complete,
// with a later end time, returning the archived job.
func convertedOutranked(ctx context.Context, s store, f convertFixture) *Job {
	jobs, _, err := s.recoverIncompleteJobs()
	So(err, ShouldBeNil)

	var reserved *Job

	for _, job := range jobs {
		if job.Key() == f.keys[2] {
			reserved = job
		}
	}

	So(reserved, ShouldNotBeNil)

	reserved.State = JobStateRunning
	reserved.Host = "convert-later-host"
	So(s.updateJobRunStateDurable(reserved), ShouldBeNil)

	again := testDBJob("echo convert done1", convertRG1)
	_, err = s.storeNewJobsGuarded(ctx, []*Job{again}, false, nil)
	So(err, ShouldBeNil)

	archiveTestJob(s, again, f.t0.Add(time.Minute), f.t0.Add(2*time.Minute))

	return again
}

// soConvertedOutranked asserts s holds what convertedOutranked wrote.
func soConvertedOutranked(s store, f convertFixture, again *Job) {
	jobs, _, err := s.recoverIncompleteJobs()
	So(err, ShouldBeNil)

	hosts := make(map[string]string)
	for _, job := range jobs {
		hosts[job.Key()] = job.Host
	}

	So(hosts[f.keys[2]], ShouldEqual, "convert-later-host")

	complete, err := s.retrieveCompleteJobsByKeys([]string{again.Key()})
	So(err, ShouldBeNil)
	So(complete, ShouldHaveLength, 1)
	So(complete[0].EndTime.Equal(f.t0.Add(2*time.Minute)), ShouldBeTrue)
}

// redependedCompletedAgain archives again, in s, the redepended job of f that
// kept its key, and returns, by dep group, the sorted keys of the archived
// jobs depending on convertOldDepGroup and convertNewDepGroup, which an add to
// it would put back.
func redependedCompletedAgain(s store, f convertFixture) map[string][]string {
	jobs, _, err := s.recoverIncompleteJobs()
	So(err, ShouldBeNil)

	var kept *Job

	for _, job := range jobs {
		if job.Cmd == "echo convert redepended kept" {
			kept = job
		}
	}

	So(kept, ShouldNotBeNil)

	archiveTestJob(s, kept, f.t0.Add(time.Minute), f.t0.Add(2*time.Minute))

	queued := make(map[string][]string)

	for _, dg := range []string{convertOldDepGroup, convertNewDepGroup} {
		queue, _, errd := storeDependentJobs(s, map[string]bool{dg: true})
		So(errd, ShouldBeNil)

		queued[dg] = slices.Sorted(slices.Values(jobKeys(queue)))
	}

	return queued
}

func TestServeReportsPostConversionStartupUntilTokenReady(t *testing.T) {
	Convey("Serve on the log store keeps a live startup-progress sidecar after converting a bbolt DB until the "+
		"token is ready", t, func() {
		ctx := context.Background()
		_, serverConfig, _, _, _ := jobqueueTestInit(true)
		serverConfig.dontWipeDevDB = true

		writeConvertFixture(serverConfig.DBFile)
		initialTokenWritten := prepareFIFOBackedToken(t, serverConfig.TokenFile)

		serveResult := make(chan serveStartupResult, 1)

		go func() {
			server, _, token, err := Serve(ctx, serverConfig)
			serveResult <- serveStartupResult{server: server, token: token, err: err}
		}()

		So(waitForFIFOInitialToken(initialTokenWritten), ShouldBeNil)

		status, found := waitForDBUpgradeStatusState(serverConfig.DBFile, internal.DBStartupRecoveryState,
			2*time.Second)

		tokenInfo, statErr := os.Stat(serverConfig.TokenFile)
		So(statErr, ShouldBeNil)
		So(tokenInfo.Size(), ShouldEqual, 0)
		So(found, ShouldBeTrue)
		So(status.State, ShouldEqual, internal.DBStartupRecoveryState)
		So(status.PID, ShouldEqual, os.Getpid())

		tokenRead := readFIFOAsync(serverConfig.TokenFile)

		result := waitForServeStartup(t, serveResult)
		if result.server != nil {
			defer result.server.Stop(ctx, true)
		}

		So(result.err, ShouldBeNil)
		So(result.server.db.upgradedOnOpen(), ShouldBeTrue)

		tokenReadResult := waitForFIFORead(t, serverConfig.TokenFile, tokenRead)
		So(tokenReadResult.err, ShouldBeNil)
		So(tokenReadResult.payload, ShouldResemble, result.token)

		So(waitForServing(result.server), ShouldBeTrue)

		_, _, err := internal.ReadDBUpgradeStatus(serverConfig.DBFile)
		So(os.IsNotExist(err), ShouldBeTrue)
	})
}

// boltBranchChild is a child of a bbolt branch page: the page id it points to
// and the first key it holds.
type boltBranchChild struct {
	id    int64
	first []byte
}

// depGroupAnswer is what a store answers about dependencies on dep groups d,
// e, f, x and x + dbDelimiter + y: whether each is ever seen, and the
// dependency keys and WaitingForDepGroups resolved for a job depending on
// each.
type depGroupAnswer struct {
	Seen    map[string]bool
	Deps    map[string][]string
	Waiting map[string][]string
}

// depGroupAnswers returns s's depGroupAnswer, with no live dep group member.
func depGroupAnswers(ctx context.Context, s store) depGroupAnswer {
	groups := []string{"d", "e", "f", "x", "x" + dbDelimiter + "y"}
	a := depGroupAnswer{Deps: map[string][]string{}, Waiting: map[string][]string{}}

	var err error

	a.Seen, err = s.depGroupsEverSeen(groups)
	So(err, ShouldBeNil)

	for _, group := range groups {
		job := testDBJob("echo convert depends on "+group, convertRG2)
		job.Dependencies = Dependencies{NewDepGroupDependency(group)}

		resolved, errr := s.resolveDependencies(ctx, []*Job{job}, newDepGroupMembers())
		So(errr, ShouldBeNil)
		So(resolved, ShouldHaveLength, 1)

		a.Deps[group] = resolved[0].deps
		a.Waiting[group] = job.WaitingForDepGroups
	}

	return a
}

func TestStoreConvertSchemas(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()
	end := time.Unix(1_750_000_000, 0)

	Convey("Given bbolt DBs whose complete records hold StdOutC and StdErrC (E1 test 2)", t, func() {
		withStd := completedTestJob("echo convert std", end)
		withStd.StdOutC = []byte("kept out")
		withStd.StdErrC = []byte("kept err")
		without := completedTestJob("echo convert no std", end)

		complete := map[string][]byte{withStd.Key(): encodedTestJob(withStd), without.Key(): encodedTestJob(without)}

		for _, stamp := range [][]byte{nil, schemaStamp(1), schemaStamp(dbSchemaVersionRunState)} {
			Convey(fmt.Sprintf("stamped %x, when converted, no history record holds std and the complete count is "+
				"unchanged", stamp), func() {
				dbFile := filepath.Join(t.TempDir(), convertDBName)
				writeRawBoltDB(dbFile, stamp, map[string]map[string][]byte{string(bucketJobsComplete): complete})

				s := openStoreOf(ctx, dbFile)
				for _, key := range []string{withStd.Key(), without.Key()} {
					done, err := s.checkIfComplete(key)
					So(err, ShouldBeNil)
					So(done, ShouldBeTrue)
				}

				So(s.close(ctx), ShouldBeNil)

				records := segmentJobRecords(dbFile)
				So(records, ShouldHaveLength, len(complete))

				for _, job := range records {
					So(job.StdOutC, ShouldBeEmpty)
					So(job.StdErrC, ShouldBeEmpty)
				}
			})
		}
	})

	Convey("Given a schema 0 bbolt DB with no jobslive and no depgroups bucket, whose depgroupToKey holds "+
		"groups d and e, each with one complete member (E1 test 2)", t, func() {
		d := completedTestJob("echo convert d", end)
		d.DepGroups = []string{"d"}
		e := completedTestJob("echo convert e", end)
		e.DepGroups = []string{"e"}

		dbFile := filepath.Join(t.TempDir(), convertDBName)
		writeRawBoltDB(dbFile, nil, map[string]map[string][]byte{
			string(bucketJobsComplete): {d.Key(): encodedTestJob(d), e.Key(): encodedTestJob(e)},
			string(bucketDTK): {
				"d" + dbDelimiter + d.Key():                     nil,
				"e" + dbDelimiter + e.Key():                     nil,
				"x" + dbDelimiter + "y" + dbDelimiter + e.Key(): nil,
			},
		})

		fromBolt := depGroupAnswer{
			Seen: map[string]bool{"d": true, "e": true, "f": false, "x": true, "x" + dbDelimiter + "y": false},
			Deps: map[string][]string{"d": {}, "e": {}, "f": {depGroupDependencyKey("f")}, "x": {},
				"x" + dbDelimiter + "y": {depGroupDependencyKey("x" + dbDelimiter + "y")}},
			Waiting: map[string][]string{"d": nil, "e": nil, "f": {"f"}, "x": nil,
				"x" + dbDelimiter + "y": {"x" + dbDelimiter + "y"}},
		}

		Convey("when converted, jobs depending on d, e and never-seen f resolve, and those groups are seen, "+
			"as bbolt answered", func() {
			s := openStoreOf(ctx, dbFile)
			So(depGroupAnswers(ctx, s), ShouldResemble, fromBolt)
			So(fromBolt.Seen, ShouldResemble, map[string]bool{"d": true, "e": true, "f": false, "x": true,
				"x" + dbDelimiter + "y": false})
			So(s.close(ctx), ShouldBeNil)

			soConvertedToSegments(dbFile+convertPreSuffix, dbFile)
		})
	})
}

// completedTestJob returns a job of cmd in convertRG1, complete at end.
func completedTestJob(cmd string, end time.Time) *Job {
	job := testDBJob(cmd, convertRG1)
	job.State = JobStateComplete
	job.Exited = true
	job.StartTime = end.Add(-time.Second)
	job.EndTime = end

	return job
}

// schemaStamp is a schema version stamp of version.
func schemaStamp(version uint64) []byte {
	return binary.BigEndian.AppendUint64(nil, version)
}

// writeRawBoltDB writes a new bbolt file at path holding buckets: each named
// bucket with its keys and values. A nil stamp leaves it unversioned.
func writeRawBoltDB(path string, stamp []byte, buckets map[string]map[string][]byte) {
	b, err := bolt.Open(path, dbFilePermission, nil)
	So(err, ShouldBeNil)

	So(b.Update(func(tx *bolt.Tx) error {
		if stamp != nil {
			buckets[string(bucketMeta)] = map[string][]byte{string(metaKeySchemaVersion): stamp}
		}

		for name, entries := range buckets {
			bucket, errc := tx.CreateBucket([]byte(name))
			if errc != nil {
				return errc
			}

			for k, v := range entries {
				if errp := bucket.Put([]byte(k), v); errp != nil {
					return errp
				}
			}
		}

		return nil
	}), ShouldBeNil)
	So(b.Close(), ShouldBeNil)
}

// segmentJobRecords returns the jobs of the completed-job records of the
// sealed history segments of the closed store at dbFile.
func segmentJobRecords(dbFile string) []*Job {
	var jobs []*Job

	for _, rec := range convertedSegmentRecords(dbFile) {
		if rec[0] != histRecJob {
			continue
		}

		parsed, err := parseHistJobRecord(rec)
		So(err, ShouldBeNil)

		job, err := jobOfFlat(parsed.spec, parsed.state, new(codec.BincHandle))
		So(err, ShouldBeNil)

		jobs = append(jobs, job)
	}

	return jobs
}

func TestStoreConvertKeepsArchivedDependents(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a bbolt DB holding an archived member of dep group grow, an archived dependent of grow, an "+
		"archived dependent of that dependent's dep group and an archived dependent of the member's command", t,
		func() {
			dbFile := copyBoltFixture(t, boltFixtureArchivedDependents)
			j := newArchivedDependentsJobs()
			fromBolt := newMemberPlan{queued: []string{j.d.Cmd, archivedDepsNewMember, j.e.Cmd}, updated: []string{}}

			Convey("once converted, an add of a new member of grow puts back what it does on bbolt", func() {
				s := openStoreOf(ctx, dbFile)

				Reset(func() { So(s.close(ctx), ShouldBeNil) })

				So(planOfNewMember(ctx, s), ShouldResemble, fromBolt)
			})
		})
}

func TestStoreConvertRemovedLiveDependent(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a bbolt DB holding a live dependent of dep group grow", t, func() {
		dbFile := copyBoltFixture(t, boltFixtureLiveDependent)
		j := newArchivedDependentsJobs()

		// removeReaddAndArchive removes the dependent, adds it again depending
		// on dep group grox instead, archives it and returns what an add of a
		// new member of grow then queues and updates.
		removeReaddAndArchive := func(st store) newMemberPlan {
			So(st.deleteLiveJobs(ctx, []string{j.d.Key()}), ShouldBeNil)

			again := testDBJob(j.d.Cmd, j.d.RepGroup)
			again.Dependencies = Dependencies{NewDepGroupDependency("grox")}
			addAndArchive(ctx, st, again)

			return planOfNewMember(ctx, st)
		}

		fromBolt := newMemberPlan{queued: []string{j.d.Cmd, archivedDepsNewMember}, updated: []string{}}

		Convey("once converted, removed, added again depending on grox instead and archived, an add of a new "+
			"member of grow puts back what it does on bbolt", func() {
			s := openStoreOf(ctx, dbFile)

			Reset(func() { So(s.close(ctx), ShouldBeNil) })

			So(removeReaddAndArchive(s), ShouldResemble, fromBolt)
		})
	})
}

func TestStoreConvertRefusesSchema(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	for _, c := range []struct {
		name  string
		stamp []byte
		want  error
		says  string
	}{
		{"stamped one past the current schema", schemaStamp(currentDBSchemaVersion + 1), errDBSchemaTooNew,
			"use a newer wr"},
		{"whose stamp is 4 bytes", []byte{0, 0, 0, 1}, errBadDBSchemaVersion, "4 bytes"},
	} {
		Convey("Given a bbolt DB "+c.name+" and a backup, when the manager starts, it is refused, converting, "+
			"renaming and restoring nothing (E1 test 7)", t, func() {
			dbFile := filepath.Join(t.TempDir(), convertDBName)
			writeRawBoltDB(dbFile, c.stamp, map[string]map[string][]byte{string(bucketJobsComplete): {}})
			copyTestFile(dbFile, dbFile+".bk")

			original := sha256Of(dbFile)

			_, _, err := openStore(ctx, convertStoreConfig(dbFile))
			So(err, ShouldWrap, c.want)
			So(err.Error(), ShouldContainSubstring, c.says)
			So(sha256Of(dbFile), ShouldEqual, original)
			So(sha256Of(dbFile+".bk"), ShouldEqual, original)
			So(besideDBFile(dbFile), ShouldResemble, []string{convertDBName, convertDBName + ".bk", convertLockName})
		})
	}
}

func TestStoreConvertProgress(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a conversion of a bbolt DB of many jobs, and a bucket nested in jobscomplete and in jobslive, "+
		"in progress (E1 test 5)", t, func() {
		dbFile := filepath.Join(t.TempDir(), convertDBName)
		writeProgressFixture(dbFile)

		var (
			read    []internal.DBUpgradeStatus
			atBuilt internal.DBUpgradeStatus
		)

		setConvertHook(func(at convertPoint) error {
			if at != convertAtJob && at != convertAtBuilt {
				return nil
			}

			status, _, err := internal.ReadDBUpgradeStatus(dbFile)
			if err != nil {
				return err
			}

			if at == convertAtBuilt {
				atBuilt = status
			} else if len(read) == 0 || read[len(read)-1] != status {
				read = append(read, status)
			}

			return nil
		})

		s := openStoreOf(ctx, dbFile)
		So(s.upgradedOnOpen(), ShouldBeTrue)
		So(s.close(ctx), ShouldBeNil)

		Convey("when the sidecar is read, its State is the conversion's, an upgrade state, and Processed rises to "+
			"Total", func() {
			So(internal.IsDBUpgradeState(internal.DBUpgradeConvertState), ShouldBeTrue)
			So(internal.DBUpgradeConvertState, ShouldEqual, "convert database")

			processed := make([]int, len(read))
			for i, status := range read {
				So(status.State, ShouldEqual, internal.DBUpgradeConvertState)
				So(status.Total, ShouldEqual, convertProgressJobs)

				processed[i] = status.Processed
			}

			So(slices.IsSorted(processed), ShouldBeTrue)
			So(processed[0], ShouldEqual, 0)
			So(slices.ContainsFunc(processed, func(p int) bool { return p > 0 && p < convertProgressJobs }),
				ShouldBeTrue)
			So(atBuilt.State, ShouldEqual, internal.DBUpgradeConvertState)
			So(atBuilt.Processed, ShouldEqual, convertProgressJobs)
			So(atBuilt.Total, ShouldEqual, convertProgressJobs)
		})

		Convey("once the store has opened, the sidecar is gone, and a reopen reports no upgrade", func() {
			_, _, err := internal.ReadDBUpgradeStatus(dbFile)
			So(err, ShouldWrap, os.ErrNotExist)

			reopened := openStoreOf(ctx, dbFile)
			So(reopened.upgradedOnOpen(), ShouldBeFalse)
			So(reopened.close(ctx), ShouldBeNil)
		})
	})
}

func TestStoreConvertShowsStartBeforeCounting(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a bbolt DB of many jobs, a manager start converting it shows the conversion has started, in "+
		"the sidecar and the log, before it counts the jobs, whose Total it shows once counted", t, func() {
		dbFile := filepath.Join(t.TempDir(), convertDBName)
		writeProgressFixture(dbFile)

		logPath, serverCtx := managerLogContext(t, ctx)

		var (
			counting, firstJob internal.DBUpgradeStatus
			logged             string
			jobs               int
		)

		setConvertHook(func(at convertPoint) error {
			var err error

			switch {
			case at == convertAtCounting:
				counting, _, err = internal.ReadDBUpgradeStatus(dbFile)
				logged = readLogFile(t, logPath)
			case at == convertAtJob && jobs == 0:
				jobs++
				firstJob, _, err = internal.ReadDBUpgradeStatus(dbFile)
			}

			return err
		})

		s := openStoreOf(serverCtx, dbFile)
		So(s.close(ctx), ShouldBeNil)

		So(counting.State, ShouldEqual, internal.DBUpgradeConvertState)
		So(counting.Detail, ShouldEqual, "counting the jobs to convert")
		So(counting.Total, ShouldEqual, 0)
		So(logLinesContaining(logged, dbUpgradeStartLogMatch), ShouldHaveLength, 1)
		So(convertLogLines(logged, dbUpgradeStepStartLogMatch), ShouldHaveLength, 1)
		So(firstJob.State, ShouldEqual, internal.DBUpgradeConvertState)
		So(firstJob.Total, ShouldEqual, convertProgressJobs)
	})
}

func TestStoreConvertPanickingSource(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a bbolt DB whose meta pages are valid but a branch page of its complete jobs is zeroed, "+
		"so bbolt panics reading it in step 4, the source is corrupt: starting fails with errStoreCorrupt and "+
		"the bbolt file is back at dbFile unchanged", t, func() {
		dbFile := filepath.Join(t.TempDir(), convertDBName)
		writeProgressFixture(dbFile)
		zeroBoltBranchPage(dbFile)

		damaged := sha256Of(dbFile)

		_, _, err := openStore(ctx, convertStoreConfig(dbFile))
		So(err, ShouldWrap, errStoreCorrupt)
		So(err.Error(), ShouldContainSubstring, "assertion failed")
		So(sha256Of(dbFile), ShouldEqual, damaged)
		So(besideDBFile(dbFile), ShouldResemble, []string{convertDBName, convertLockName})
	})
}

func TestStoreConvertLogsAsUpgrade(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a bbolt DB of many jobs, a default manager start converting it logs the conversion as a "+
		"database upgrade, without a line per progress point, and a restart logs no upgrade", t, func() {
		dbFile := filepath.Join(t.TempDir(), convertDBName)
		writeProgressFixture(dbFile)

		logged := openStoreLoggingAsManager(t, ctx, dbFile)

		So(logLinesContaining(logged, dbUpgradeStartLogMatch), ShouldHaveLength, 1)
		So(convertLogLines(logged, dbUpgradeStepStartLogMatch),
			ShouldHaveLength, 1)

		done := convertLogLines(logged, dbUpgradeStepDoneLogMatch)
		So(done, ShouldHaveLength, 1)
		So(logLineValue(done[0], "processed"), ShouldEqual, strconv.Itoa(convertProgressJobs))
		So(logLinesContaining(logged, dbUpgradeDoneLogMatch), ShouldHaveLength, 1)
		So(logLinesContaining(logged, dbUpgradeProgressLogMatch), ShouldBeEmpty)

		So(openStoreLoggingAsManager(t, ctx, dbFile), ShouldNotContainSubstring, "database upgrade")
	})
}

func TestStoreLongConvertReportsProgress(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("A conversion that outlasts the log interval reports its progress in a default manager's log", t, func() {
		previousInterval := dbUpgradeLogInterval

		Reset(func() { dbUpgradeLogInterval = previousInterval })

		dbUpgradeLogInterval = 0

		dbFile := filepath.Join(t.TempDir(), convertDBName)
		writeProgressFixture(dbFile)

		logged := openStoreLoggingAsManager(t, ctx, dbFile)

		var progress []string

		for _, line := range convertLogLines(logged, dbUpgradeStillRunningLogMatch) {
			if strings.Contains(line, `detail="converting database`) {
				progress = append(progress, line)
			}
		}

		So(len(progress), ShouldBeGreaterThanOrEqualTo, convertProgressJobs/dbUpgradeProgressEntries)
		So(logLineValue(progress[len(progress)-1], "processed"),
			ShouldEqual, strconv.Itoa(convertProgressJobs/dbUpgradeProgressEntries*dbUpgradeProgressEntries))
	})
}

// writeProgressFixture writes a bbolt file at dbFile holding
// convertProgressJobs complete jobs, as raw records.
func writeProgressFixture(dbFile string) {
	complete := make(map[string][]byte, convertProgressJobs)
	end := time.Unix(1_750_000_000, 0)

	for i := range convertProgressJobs {
		job := completedTestJob(fmt.Sprintf("echo convert progress %d", i), end)
		complete[job.Key()] = encodedTestJob(job)
	}

	writeRawBoltDB(dbFile, schemaStamp(currentDBSchemaVersion),
		map[string]map[string][]byte{string(bucketJobsComplete): complete, string(bucketJobsLive): {}})
	nestBoltBuckets(dbFile, bucketJobsComplete, bucketJobsLive)
}

// nestBoltBuckets creates a bucket holding a value in each of the buckets
// names of the closed bbolt file at path, which no wr writes, so that a count
// of the jobs in them that took a nested bucket for a job would be wrong.
func nestBoltBuckets(path string, names ...[]byte) {
	b, err := bolt.Open(path, dbFilePermission, nil)
	So(err, ShouldBeNil)

	So(b.Update(func(tx *bolt.Tx) error {
		for _, name := range names {
			nested, errc := tx.Bucket(name).CreateBucket([]byte("nested"))
			if errc != nil {
				return errc
			}

			if errp := nested.Put([]byte("not"), []byte("a job")); errp != nil {
				return errp
			}
		}

		return nil
	}), ShouldBeNil)
	So(b.Close(), ShouldBeNil)
}

// openStoreLoggingAsManager opens the log store at dbFile with logging as a
// default `wr manager start` configures it, closes it, and returns the
// manager log's content.
func openStoreLoggingAsManager(t *testing.T, ctx context.Context, dbFile string) string {
	t.Helper()

	logPath, serverCtx := managerLogContext(t, ctx)

	s := openStoreOf(serverCtx, dbFile)
	So(s.close(ctx), ShouldBeNil)

	return readLogFile(t, logPath)
}

func TestStoreConvertReportsCountingProgress(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("A conversion whose counting outlasts the log interval reports how many jobs it has counted in a "+
		"default manager's log before it converts any, once per count, though it walks run-state records "+
		"after the last job counted", t, func() {
		previousInterval := dbUpgradeLogInterval

		Reset(func() { dbUpgradeLogInterval = previousInterval })

		dbUpgradeLogInterval = 0

		jobs := 2 * dbUpgradeProgressEntries
		dbFile := filepath.Join(t.TempDir(), convertDBName)
		writeCountingFixture(dbFile, jobs)

		logPath, serverCtx := managerLogContext(t, ctx)

		var beforeFirstJob string

		setConvertHook(func(at convertPoint) error {
			if at == convertAtJob && beforeFirstJob == "" {
				beforeFirstJob = readLogFile(t, logPath)
			}

			return nil
		})

		s := openStoreOf(serverCtx, dbFile)
		So(s.close(ctx), ShouldBeNil)

		counting := convertLogLines(beforeFirstJob, dbUpgradeStillRunningLogMatch)
		So(len(counting), ShouldBeGreaterThanOrEqualTo, jobs/dbUpgradeProgressEntries)

		last := counting[len(counting)-1]
		So(last, ShouldContainSubstring, fmt.Sprintf(`detail="counting the jobs to convert (%d counted)"`, jobs))
		So(logLineValue(last, "processed"), ShouldEqual, strconv.Itoa(jobs))

		processed := make([]int, len(counting))

		for i, line := range counting {
			var err error

			processed[i], err = strconv.Atoi(logLineValue(line, "processed"))
			So(err, ShouldBeNil)
		}

		So(processed, ShouldResemble, slices.Compact(slices.Sorted(slices.Values(processed))))
	})
}

func TestStoreConvertSidecarShowsCounting(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("While a conversion counts its jobs, the sidecar `wr manager start` prints from shows how many it has "+
		"counted, both when the progress interval has passed and at each step of entries, and is not rewritten "+
		"for a job counted before either", t, func() {
		jobs := dbUpgradeProgressEntries
		dbFile := filepath.Join(t.TempDir(), convertDBName)
		writeCountingFixture(dbFile, jobs)

		var (
			counted        int
			atFirst        internal.DBUpgradeStatus
			afterInterval  internal.DBUpgradeStatus
			atStep         internal.DBUpgradeStatus
			afterTotal     internal.DBUpgradeStatus
			afterTotalRead bool
		)

		setConvertHook(func(at convertPoint) error {
			var err error

			switch {
			case at == convertAtCounted:
				counted++

				switch counted {
				case 1:
					atFirst, _, err = internal.ReadDBUpgradeStatus(dbFile)

					// so that counting the next job is due by time alone, well short
					// of a step of entries
					time.Sleep(dbUpgradeProgressInterval)
				case 2:
					afterInterval, _, err = internal.ReadDBUpgradeStatus(dbFile)
				case jobs:
					atStep, _, err = internal.ReadDBUpgradeStatus(dbFile)
				}
			case at == convertAtJob && !afterTotalRead:
				afterTotalRead = true
				afterTotal, _, err = internal.ReadDBUpgradeStatus(dbFile)
			}

			return err
		})

		s := openStoreOf(ctx, dbFile)
		So(s.close(ctx), ShouldBeNil)

		So(counted, ShouldEqual, jobs)
		So(atFirst.State, ShouldEqual, internal.DBUpgradeConvertState)
		So(atFirst.Detail, ShouldEqual, "counting the jobs to convert")
		So(atFirst.Processed, ShouldEqual, 0)
		So(afterInterval.State, ShouldEqual, internal.DBUpgradeConvertState)
		So(afterInterval.Detail, ShouldEqual, "counting the jobs to convert (2 counted)")
		So(afterInterval.Processed, ShouldEqual, 2)
		So(atStep.State, ShouldEqual, internal.DBUpgradeConvertState)
		So(atStep.Detail, ShouldEqual, fmt.Sprintf("counting the jobs to convert (%d counted)", jobs))
		So(atStep.Processed, ShouldEqual, jobs)
		So(atStep.Total, ShouldEqual, 0)
		So(afterTotal.Detail, ShouldStartWith, "converting database")
		So(afterTotal.Total, ShouldEqual, jobs)
	})
}

// writeCountingFixture writes a bbolt file at dbFile holding jobs complete
// jobs, as raw records, and a run-state record for each of the first ten of
// them, which, with no live record under them, conversion drops.
func writeCountingFixture(dbFile string, jobs int) {
	complete := make(map[string][]byte, jobs)
	runStates := make(map[string][]byte)
	end := time.Unix(1_750_000_000, 0)

	for i := range jobs {
		job := completedTestJob(fmt.Sprintf("echo convert counting %d", i), end)
		encoded := encodedTestJob(job)
		complete[job.Key()] = encoded

		if i < 10 {
			runStates[job.Key()] = boltRunStateRecord(encoded, []byte("orphaned"))
		}
	}

	writeRawBoltDB(dbFile, schemaStamp(currentDBSchemaVersion), map[string]map[string][]byte{
		string(bucketJobsComplete): complete,
		string(bucketJobRunState):  runStates,
	})
}

// zeroBoltBranchPage zeroes the first branch page of the closed bbolt file at
// path.
func zeroBoltBranchPage(path string) {
	b, err := bolt.Open(path, dbFilePermission, nil)
	So(err, ShouldBeNil)

	pageSize := int64(b.Info().PageSize)
	branch := int64(-1)

	So(b.View(func(tx *bolt.Tx) error {
		for id := 2; branch < 0; id++ {
			info, errp := tx.Page(id)
			if errp != nil || info == nil {
				return errp
			}

			if info.Type == "branch" {
				branch = int64(id)
			}
		}

		return nil
	}), ShouldBeNil)
	So(b.Close(), ShouldBeNil)
	So(branch, ShouldBeGreaterThan, 1)

	zeroBoltPage(path, branch, pageSize)
}

// convertLogLines returns the log lines containing both the given message
// substring and the conversion's upgrade phase state.
func convertLogLines(logged, msgMatch string) []string {
	var lines []string

	for _, line := range logLinesContaining(logged, msgMatch) {
		if strings.Contains(line, `state="`+internal.DBUpgradeConvertState+`"`) {
			lines = append(lines, line)
		}
	}

	return lines
}

func TestStoreConvertRunStates(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given 3 ready live jobs in key order and a bbolt DB of them with run-state records", t, func() {
		jobs := make([]*Job, 3)
		for i := range jobs {
			jobs[i] = testDBJob(fmt.Sprintf("echo convert run state %d", i), convertRG1)
			jobs[i].State = JobStateReady
		}

		slices.SortFunc(jobs, func(a, b *Job) int { return strings.Compare(a.Key(), b.Key()) })

		first, second, third := jobs[0], jobs[1], jobs[2]
		matching := func(job *Job) []byte { return boltRunStateRecord(encodedTestJob(job), runningRunState(job)) }
		convert := func(runStates map[string][]byte) map[string]*Job {
			return convertRunStateFixture(ctx, filepath.Join(t.TempDir(), convertDBName), jobs, runStates)
		}

		Convey("with matching records for the first and third only, those convert running and the second as its "+
			"live record says", func() {
			got := convert(map[string][]byte{first.Key(): matching(first), third.Key(): matching(third)})

			So(got[first.Key()], shouldBeRunStateRunning)
			So(got[second.Key()], shouldBeAsLive)
			So(got[third.Key()], shouldBeRunStateRunning)
		})

		Convey("with the second's record written over an older encoding of it, the second converts as its live "+
			"record says and the others running", func() {
			older := testDBJob(second.Cmd, convertRG1)
			older.State = JobStateReady
			older.Priority = 7

			got := convert(map[string][]byte{
				first.Key():  matching(first),
				second.Key(): boltRunStateRecord(encodedTestJob(older), runningRunState(second)),
				third.Key():  matching(third),
			})

			So(got[first.Key()], shouldBeRunStateRunning)
			So(got[second.Key()], shouldBeAsLive)
			So(got[third.Key()], shouldBeRunStateRunning)
		})

		Convey("orphans sorting before, between and after live keys, and a stale record, leave the others applied",
			func() {
				orphan := matching(first)

				got := convert(map[string][]byte{
					"\x00orphan":          orphan,
					first.Key():           matching(first),
					first.Key() + "\x00":  orphan,
					second.Key():          orphan,
					second.Key() + "\x00": orphan,
					third.Key():           matching(third),
					"\xff\xff\xff":        orphan,
				})

				So(got[first.Key()], shouldBeRunStateRunning)
				So(got[second.Key()], shouldBeAsLive)
				So(got[third.Key()], shouldBeRunStateRunning)
			})

		Convey("an orphan matching the second's live record, keyed to sort just after it, is not applied to it",
			func() {
				got := convert(map[string][]byte{second.Key() + "\x00": matching(second)})

				So(got[second.Key()], shouldBeAsLive)
			})

		Convey("a record over the second's live record whose body does not decode, or shorter than its CRC, is "+
			"not applied, and the others are", func() {
			whole := matching(second)

			for _, bad := range [][]byte{whole[:len(whole)/2], whole[:runStateCRCBytes], {1, 2, 3}} {
				got := convert(map[string][]byte{
					first.Key():  matching(first),
					second.Key(): bad,
					third.Key():  matching(third),
				})

				So(got[first.Key()], shouldBeRunStateRunning)
				So(got[second.Key()], shouldBeAsLive)
				So(got[third.Key()], shouldBeRunStateRunning)
			}
		})

		Convey("with no run-state bucket at all, every job converts as its live record says", func() {
			got := convert(nil)

			for _, job := range jobs {
				So(got[job.Key()], shouldBeAsLive)
			}
		})
	})
}

// boltRunStateRecord returns the run-state record a bbolt store wrote for
// encodedRunState over the live record live: the CRC-32C of live, then
// encodedRunState.
func boltRunStateRecord(live, encodedRunState []byte) []byte {
	record := make([]byte, runStateCRCBytes, runStateCRCBytes+len(encodedRunState))
	binary.BigEndian.PutUint32(record, crc32.Checksum(live, runStateCRCTable))

	return append(record, encodedRunState...)
}

// runningRunState returns the encoded run state of job running on host h1 as
// pid 7 in its fifth attempt.
func runningRunState(job *Job) []byte {
	running := testDBJob(job.Cmd, job.RepGroup)
	running.State = JobStateRunning
	running.Attempts = 5
	running.Host = "h1"
	running.Pid = 7

	rs := newJobRunState(running)

	var encoded []byte

	So(codec.NewEncoderBytes(&encoded, new(codec.BincHandle)).Encode(&rs), ShouldBeNil)

	return encoded
}

// convertRunStateFixture writes a bbolt file at dbFile holding jobs live and
// runStates as its run-state bucket, or no run-state bucket if runStates is
// nil, converts it by opening it as a log store, and returns each job as the
// store then holds it live, by key.
func convertRunStateFixture(ctx context.Context, dbFile string, jobs []*Job,
	runStates map[string][]byte) map[string]*Job {
	live := make(map[string][]byte, len(jobs))
	for _, job := range jobs {
		live[job.Key()] = encodedTestJob(job)
	}

	buckets := map[string]map[string][]byte{string(bucketJobsLive): live}
	if runStates != nil {
		buckets[string(bucketJobRunState)] = runStates
	}

	writeRawBoltDB(dbFile, schemaStamp(currentDBSchemaVersion), buckets)

	s := openStoreOf(ctx, dbFile)
	defer func() { So(s.close(ctx), ShouldBeNil) }()

	got := make(map[string]*Job, len(jobs))

	for _, job := range jobs {
		stored, found, err := inspectorOf(s).liveJob(job.Key())
		So(err, ShouldBeNil)
		So(found, ShouldBeTrue)

		got[job.Key()] = stored
	}

	return got
}

func TestStoreConvertLiveJobWriteError(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a bbolt DB of many live jobs, whose records fill the new store's write buffer while step 4 "+
		"adds them", t, func() {
		dbFile := filepath.Join(t.TempDir(), convertDBName)

		live := make(map[string][]byte, convertBufferedLiveJobs)
		for i := range convertBufferedLiveJobs {
			job := testDBJob(fmt.Sprintf("echo convert live %d with a command long enough to fill blocks", i),
				convertRG1)
			live[job.Key()] = encodedTestJob(job)
		}

		writeRawBoltDB(dbFile, schemaStamp(currentDBSchemaVersion),
			map[string]map[string][]byte{string(bucketJobsLive): live})

		Convey("a write error on the new store while adding them is the conversion's own, not an unconvertible "+
			"source: starting fails, leaving the conversion for the next start to resume, which converts", func() {
			jobs := 0

			setConvertHook(func(at convertPoint) error {
				if at != convertAtJob {
					return nil
				}

				jobs++
				if jobs == 1 {
					return failWritesTo(checkpointPath(dbFile+storeConvertingSuffix, convertWalFrom))
				}

				return nil
			})

			_, _, err := openStore(ctx, convertStoreConfig(dbFile))
			So(err, ShouldWrap, syscall.ENOSPC)
			So(errors.Is(err, errBoltUnconvertible), ShouldBeFalse)
			soResumable(dbFile, err)

			logConvertHook.Store(nil)

			s := openStoreOf(ctx, dbFile)
			So(s.close(ctx), ShouldBeNil)
		})
	})
}

func TestStoreConvertKeyChangingModify(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a converted bbolt DB holding a job of rep group A, depending on dep group A, completed and put "+
		"back live", t, func() {
		pauseLogFolder()

		dbFile := copyBoltFixture(t, boltFixtureModifyLookups)

		job := testDBJob("echo convert modify lookups", "convert-rgA")
		job.Dependencies = Dependencies{NewDepGroupDependency("convert-dgA")}

		ls, err := openLogStoreLocked(ctx, convertStoreConfig(dbFile))
		So(err, ShouldBeNil)

		moved := modifiedCopy(job, "echo convert modify lookups moved")
		moved.RepGroup = "convert-rgB"
		moved.Dependencies = Dependencies{NewDepGroupDependency("convert-dgB")}

		droppedFromA := func(st *logStore) {
			complete, errc := st.checkIfComplete(job.Key())
			So(errc, ShouldBeNil)
			So(complete, ShouldBeTrue)

			byRG, errr := st.retrieveCompleteJobsByRepGroup("convert-rgA")
			So(errr, ShouldBeNil)
			So(byRG, ShouldBeEmpty)

			rgs, errg := st.retrieveRepGroups()
			So(errg, ShouldBeNil)
			So(rgs, ShouldContain, "convert-rgA")

			dependents, errd := st.reverseDepKeys("convert-dgA")
			So(errd, ShouldBeNil)
			So(dependents, ShouldBeEmpty)
		}

		Convey("modified to a new key in rep group B depending on dep group B, once the modify is folded and "+
			"sealed it is still complete, rep and dep group A no longer find it, and A is still a rep group "+
			"ever added", func() {
			So(ls.modifyLiveJobs(ctx, []string{job.Key()}, []*Job{moved}), ShouldBeNil)
			foldOverlay(ls)

			droppedFromA(ls)
			droppedFromA(reopenLogStore(ctx, ls))
		})

		Convey("modified the same way, once the modify is folded into the open segment and not sealed, rep and "+
			"dep group A no longer find it", func() {
			So(ls.modifyLiveJobs(ctx, []string{job.Key()}, []*Job{moved}), ShouldBeNil)
			So(ls.foldNow(), ShouldBeNil)
			So(ls.segs().open, ShouldNotBeNil)

			droppedFromA(ls)
			droppedFromA(reopenLogStore(ctx, ls))
		})

		Convey("modified keeping its key to depend on dep group B instead, then completed again, once folded "+
			"and sealed dep group A no longer finds it and dep group B does", func() {
			redepended := modifiedCopy(job, job.Cmd)
			redepended.Dependencies = Dependencies{NewDepGroupDependency("convert-dgB")}
			So(ls.modifyLiveJobs(ctx, []string{job.Key()}, []*Job{redepended}), ShouldBeNil)

			archiveTestJob(ls, redepended, time.Now(), time.Now())
			foldOverlay(ls)

			dependsOnBAlone := func(st *logStore) {
				onA, erra := st.reverseDepKeys("convert-dgA")
				So(erra, ShouldBeNil)
				So(onA, ShouldBeEmpty)

				onB, errb := st.reverseDepKeys("convert-dgB")
				So(errb, ShouldBeNil)
				So(onB, ShouldResemble, []logKey{mustLogKey(job)})
			}

			dependsOnBAlone(ls)
			dependsOnBAlone(reopenLogStore(ctx, ls))
		})
	})
}

func TestStoreConvertPreUpgradeDB(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a bbolt DB from before the dep group upgrades, with a live parent in a dep group, its "+
		"child, a retired dep group index entry and no seen dep groups or reverse lookups", t, func() {
		dbFile := copyBoltFixture(t, boltFixturePreUpgrade)

		parent := testDBJob("echo convert pre-upgrade parent", convertRG1)
		parent.DepGroups = []string{convertDepGroup}
		child := testDBJob("echo convert pre-upgrade child", convertRG2)
		child.Dependencies = Dependencies{NewDepGroupDependency(convertDepGroup)}

		modified := testDBJob("echo convert pre-upgrade parent modified", convertRG1)
		modified.DepGroups = []string{convertDepGroup}

		// answers resolves child with parent, then modified, as the dep
		// group's live member, and modifies parent's key to modified's.
		answers := func(s store) [][]string {
			resolved := make([][]string, 0, 8) // 4 resolutions, then the recovered jobs

			for _, member := range []*Job{parent, modified} {
				groups := newDepGroupMembers()
				groups.add(member.DepGroups, member.Key())

				deps, waiting, errd := child.Dependencies.dependencyKeys(s, groups)
				So(errd, ShouldBeNil)

				resolved = append(resolved, deps, waiting)

				if member == parent {
					So(s.modifyLiveJobs(ctx, []string{parent.Key()}, []*Job{modified}), ShouldBeNil)
				}
			}

			jobs, _, errr := s.recoverIncompleteJobs()
			So(errr, ShouldBeNil)

			for _, job := range jobs {
				resolved = append(resolved, []string{job.Key()})
			}

			slices.SortFunc(resolved[4:], slices.Compare)

			return resolved
		}

		depGroupKey := depGroupDependencyKey(convertDepGroup)
		fromBolt := [][]string{{depGroupKey}, {}, {depGroupKey}, {}, {child.Key()}, {modified.Key()}}
		slices.SortFunc(fromBolt[4:], slices.Compare)

		Convey("when converted, the child resolves and the key-changing modify works as on bbolt", func() {
			s := openStoreOf(ctx, dbFile)
			defer func() { So(s.close(ctx), ShouldBeNil) }()

			So(s.upgradedOnOpen(), ShouldBeTrue)
			So(answers(s), ShouldResemble, fromBolt)
			So(fromBolt[0], ShouldResemble, []string{depGroupDependencyKey(convertDepGroup)})
		})
	})
}

func TestStoreConvertedDBCompatRecoveryWindow(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("On the converted golden bbolt fixture, a recovery-window j* call for a not-yet-restored key returns "+
		"ErrRecovering not ErrBadJob", t, func() {
		_, serverConfig, _, _, _ := jobqueueTestInit(true)
		convertedDBCompatConfig(t, &serverConfig)

		server, _, release := pausedRecoveringFixtureServer(ctx, serverConfig)

		defer dgsCleanup(ctx, server, release)()

		So(server.isRecovering(), ShouldBeTrue)

		restored, total := server.recoveryProgress()
		So(total, ShouldEqual, dbcompatIncompleteCount)
		So(restored, ShouldEqual, 0)

		cr := &clientRequest{Job: dbcompatIncompleteJob(dbcompatIncompleteCmd1)}

		_, _, errStr := server.getij(cr, true)
		So(errStr, ShouldEqual, ErrRecovering)
	})

	Convey("On the converted golden bbolt fixture, prior incomplete jobs are recovered and become reservable "+
		"once the recovery window finishes, and the complete jobs are complete", t, func() {
		config, serverConfig, addr, _, clientConnectTime := jobqueueTestInit(true)
		convertedDBCompatConfig(t, &serverConfig)

		server, token, release := pausedRecoveringFixtureServer(ctx, serverConfig)

		defer dgsCleanup(ctx, server, release)()

		So(server.isRecovering(), ShouldBeTrue)
		So(server.q.Stats().Items, ShouldEqual, 0)

		release()
		So(waitUntilRecovered(server), ShouldBeTrue)
		So(server.isRecovering(), ShouldBeFalse)
		So(dgsWaitServing(server), ShouldBeTrue)

		restored, total := server.recoveryProgress()
		So(total, ShouldEqual, dbcompatIncompleteCount)
		So(restored, ShouldEqual, dbcompatIncompleteCount)

		jq, errc := Connect(addr, config.ManagerCAFile, config.ManagerCertDomain, token, clientConnectTime)
		So(errc, ShouldBeNil)

		defer disconnect(jq)

		summaries, serr := jq.GetStatusByRepGroupMatch(dbcompatCompleteRepGroup, RepGroupMatchExact, nil, true, false)
		So(serr, ShouldBeNil)
		So(summaries[dbcompatCompleteRepGroup], ShouldNotBeNil)
		So(summaries[dbcompatCompleteRepGroup].Counts[JobStateComplete], ShouldEqual, dbcompatCompleteCount)

		reservedRepGroups := reserveIncompleteJobs(jq)
		So(len(reservedRepGroups), ShouldEqual, dbcompatIncompleteCount)

		for _, rg := range reservedRepGroups {
			So(rg, ShouldEqual, dbcompatIncompleteRepGroup)
		}
	})
}

// convertedDBCompatConfig points serverConfig at a fresh copy of the golden
// dbcompat bbolt fixture, unversioned and uncompacted, which the log store
// converts when the server starts.
func convertedDBCompatConfig(t *testing.T, serverConfig *ServerConfig) {
	t.Helper()

	serverConfig.DBFile = copyFixtureToTempDB(t, serverConfig.DBFile)
	serverConfig.DBFileBackup = serverConfig.DBFile + "_bk"
	serverConfig.dontWipeDevDB = true
}

// copyFixtureToTempDB copies the committed golden fixture into a fresh file in
// t.TempDir() (BoltDB needs an exclusive read-write open, so tests never open
// the committed file in place) and returns the copy's path. The suggestedName's
// base name is reused so the on-disk name is unsurprising.
func copyFixtureToTempDB(t *testing.T, suggestedName string) string {
	t.Helper()

	dstPath := filepath.Join(t.TempDir(), filepath.Base(suggestedName))
	copyTestFile(dbcompatFixture, dstPath)

	return dstPath
}

// dbcompatIncompleteJob rebuilds one of the two incomplete fixture jobs so its
// Key() matches the key recovery will restore. The fixture jobs set neither
// CwdMatters nor any mounts/container image, so Cmd alone determines Key(); the
// remaining fields mirror the fixture (see testdata/dbcompat/gen.go) for
// clarity. A reconnecting runner reconstructs its job this way to reference a
// key that recovery has not yet restored into the queue.
func dbcompatIncompleteJob(cmd string) *Job {
	return &Job{
		Cmd: cmd, Cwd: defaultUploadDir, RepGroup: dbcompatIncompleteRepGroup, ReqGroup: "reliable2-dbcompat",
	}
}

// reserveIncompleteJobs reserves the recovered incomplete jobs and returns each
// distinct job's RepGroup. Each reserved job is immediately Started with this
// process's (alive) PID so a TTR expiry parks it Lost in the run sub-queue
// rather than recycling it back to ready and being re-reserved (which would
// otherwise inflate the count under the test's short TTR). Reserving is bounded
// and stops once a Reserve yields no job.
func reserveIncompleteJobs(jq *Client) []string {
	seen := make(map[string]string)

	for range dbcompatIncompleteCount + 1 {
		job, err := jq.Reserve(2 * time.Second)
		So(err, ShouldBeNil)

		if job == nil {
			break
		}

		So(jq.Started(job, os.Getpid()), ShouldBeNil)

		seen[job.Key()] = job.RepGroup
	}

	repGroups := make([]string, 0, len(seen))
	for _, rg := range seen {
		repGroups = append(repGroups, rg)
	}

	return repGroups
}

// TestDBUpgradeProgressLogRateLimit pins the rate limit itself: the
// default-level output of a long phase is proportional to how long it runs, not
// to how many entries it processes. Without this, a single elapsed interval
// latches promotion on and every remaining progress point reaches the default
// log - a million-entry rebuild going from 7 lines to 87 - which is the flood
// this whole guard exists to prevent, and which every log-file test above still
// passes through.
//
// It drives the reporter directly, with its clock injected, because the cadence
// cannot be measured through the log file without either a rebuild that really
// takes minutes or a wall-clock race on a loaded host. The log file remains the
// boundary for what gets logged; this covers only how often.
func TestDBUpgradeProgressLogRateLimit(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("A long phase promotes one progress line per log interval, not one per progress point", t, func() {
		clock := time.Now()
		reporter := newDBUpgradeReporter(ctx, filepath.Join(t.TempDir(), "queue.db"))
		reporter.now = func() time.Time { return clock }

		var everyPoint, promoted []string

		reporter.info = recordLoggedArgs(&everyPoint, "database upgrade progress")
		reporter.warn = recordLoggedArgs(&promoted, "database upgrade step still running")

		reporter.startPhase(internal.DBUpgradeConvertState, "converting database")

		for point := range dbUpgradeRateLimitPoints {
			clock = clock.Add(dbUpgradeLogInterval / dbUpgradeRateLimitPointsPerInterval)
			processed := (point + 1) * dbUpgradeProgressEntries

			reporter.writeProgress(internal.DBUpgradeConvertState,
				fmt.Sprintf("converting database (%d jobs processed)", processed), processed)
		}

		// every point is still recorded for --debug, and exactly one point per
		// interval is promoted to the default log.
		So(len(everyPoint), ShouldEqual, dbUpgradeRateLimitPoints)
		So(len(promoted), ShouldEqual, dbUpgradeRateLimitPoints/dbUpgradeRateLimitPointsPerInterval)

		// and the promoted line is a progress report, not a bare "still alive": it
		// carries how far the phase has got.
		So(logLineValue(promoted[len(promoted)-1], "processed"),
			ShouldEqual, strconv.Itoa(dbUpgradeRateLimitPoints*dbUpgradeProgressEntries))
	})
}

// recordLoggedArgs returns a dbUpgradeReporter log function that appends the
// arguments of each call made with the given message to lines, rendered in the
// same key=value form the manager log uses, so logLineValue reads them.
func recordLoggedArgs(lines *[]string, msg string) func(string, ...any) {
	return func(logged string, args ...any) {
		if logged != msg {
			return
		}

		var line strings.Builder

		for i := 0; i+1 < len(args); i += 2 {
			fmt.Fprintf(&line, " %v=%v", args[i], args[i+1])
		}

		*lines = append(*lines, line.String())
	}
}

// TestStoreConvertTruncatedBolt runs each scenario of
// TestStoreConvertTruncatedBoltChild in its own child process: a bbolt file
// whose pages bbolt reads past the file's end faults, which, unless the
// conversion turns the fault into a panic, kills the process, so a regression
// fails this test rather than killing its binary.
func TestStoreConvertTruncatedBolt(t *testing.T) {
	if runnermode || servermode {
		return
	}

	Convey("Given a bbolt file cut short of the high-water mark its meta says", t, func() {
		for _, c := range []struct{ scenario, desc string }{
			{convertFaultTruncated, "at dbFile, the start refuses it as corrupt in step 0, without crashing, " +
				"and restores from a backup, or fails the same way on every start without one"},
			{convertFaultTruncatedAside, "at the pre name of a conversion that crashed after step 3, the " +
				"resumed start refuses it as corrupt, renames it back to dbFile and restores from the backup"},
			{convertFaultTruncatedInBuild, "while step 4 reads it, the fault is a read error, leaving the " +
				"conversion to resume, and the resumed start refuses it as corrupt and restores from the backup"},
			{convertFaultTruncatedBucketInBuild, "while step 4 has bbolt look up a bucket in it, the fault is " +
				"a read error too, and the resumed start restores from the backup"},
		} {
			Convey(c.desc, func() {
				So(runConvertFaultChild(t, c.scenario), ShouldBeEmpty)
			})
		}
	})
}

// runConvertFaultChild runs this test binary as
// TestStoreConvertTruncatedBoltChild in scenario, returning "" if it passed,
// else how it ended and the tail of its output.
func runConvertFaultChild(t *testing.T, scenario string) string {
	t.Helper()

	cmd := exec.CommandContext(t.Context(), os.Args[0], //nolint:gosec // this test's own binary
		"-test.run", "^TestStoreConvertTruncatedBoltChild$", "-test.v")

	cmd.Env = append(os.Environ(), envConvertFaultChild+"="+scenario)

	out, err := cmd.CombinedOutput()
	if err == nil && bytes.Contains(out, []byte("--- PASS: TestStoreConvertTruncatedBoltChild")) {
		return ""
	}

	return fmt.Sprintf("child %s ended with %v:\n%s", scenario, err, convertFaultChildReport(out))
}

// convertFaultChildReport returns at most convertFaultChildOutputTail bytes
// of out, a failed child's output, from where it crashed or failed, else its
// end, as a crash's goroutine dump would otherwise push out why it crashed.
func convertFaultChildReport(out []byte) []byte {
	from := len(out) - convertFaultChildOutputTail

	for _, marker := range []string{"fatal error:", "panic:", "Failures:"} {
		if i := bytes.Index(out, []byte(marker)); i >= 0 {
			from = i

			break
		}
	}

	from = max(0, from)

	return out[from:min(len(out), from+convertFaultChildOutputTail)]
}

// TestStoreConvertTruncatedBoltChild is the child half of
// TestStoreConvertTruncatedBolt, and of TestStoreOpenRestoreBoltDBFile's
// truncated bbolt backup: it starts a manager on the scenario
// envConvertFaultChild names.
func TestStoreConvertTruncatedBoltChild(t *testing.T) {
	scenario := os.Getenv(envConvertFaultChild)
	if scenario == "" {
		t.Skip("child of TestStoreConvertTruncatedBolt")
	}

	ctx := context.Background()

	Convey("Given a bbolt file whose last pages are a large job's", t, func() {
		dir := t.TempDir()
		dbFile := filepath.Join(dir, convertDBName)

		smallTxs := convertFaultSmallTxs
		if scenario == convertFaultTruncatedBucketInBuild {
			smallTxs = 0
		}

		cut := writeTruncatableBolt(dbFile, smallTxs)

		switch scenario {
		case convertFaultTruncated:
			soTruncatedRefusedInStep0(ctx, dbFile, cut)
		case convertFaultTruncatedAside:
			soTruncatedAsideRestored(ctx, dbFile, cut)
		case convertFaultTruncatedInBuild, convertFaultTruncatedBucketInBuild:
			soTruncatedInBuildResumed(ctx, dbFile, cut)
		case convertFaultTruncatedBackup:
			soTruncatedBackupRefused(ctx, dbFile, cut)
		default:
			So(scenario, ShouldBeIn, []string{convertFaultTruncated, convertFaultTruncatedAside,
				convertFaultTruncatedInBuild, convertFaultTruncatedBucketInBuild, convertFaultTruncatedBackup})
		}
	})
}

// writeTruncatableBolt writes, at dbFile, a schema-stamped bbolt file of
// convertFaultJobs completed jobs, then smallTxs transactions each adding a
// small one (see convertFaultSmallTxs), then one with a convertFaultBigCmd
// Cmd, whose overflow pages are the file's last. It returns the size
// convertFaultCutPages short of the file's high-water mark.
func writeTruncatableBolt(dbFile string, smallTxs int) int64 {
	b, err := bolt.Open(dbFile, dbFilePermission, nil)
	So(err, ShouldBeNil)

	stamp := binary.BigEndian.AppendUint64(nil, currentDBSchemaVersion)

	err = b.Update(func(tx *bolt.Tx) error {
		meta, errc := tx.CreateBucket(bucketMeta)
		if errc != nil {
			return errc
		}

		if errc = meta.Put(metaKeySchemaVersion, stamp); errc != nil {
			return errc
		}

		if _, errc = tx.CreateBucket(bucketJobsLive); errc != nil {
			return errc
		}

		complete, errc := tx.CreateBucket(bucketJobsComplete)
		if errc != nil {
			return errc
		}

		for i := range convertFaultJobs {
			if errc = complete.Put(fmt.Appendf(nil, "%032x", i), encodeFaultJob(fmt.Sprintf("echo %d", i))); errc != nil {
				return errc
			}
		}

		return nil
	})
	So(err, ShouldBeNil)

	for i := range smallTxs {
		err = b.Update(func(tx *bolt.Tx) error {
			return tx.Bucket(bucketJobsComplete).Put(fmt.Appendf(nil, "%032x", convertFaultJobs+1+i),
				encodeFaultJob("y"))
		})
		So(err, ShouldBeNil)
	}

	err = b.Update(func(tx *bolt.Tx) error {
		return tx.Bucket(bucketJobsComplete).Put(fmt.Appendf(nil, "%032x", convertFaultJobs),
			encodeFaultJob(strings.Repeat("z", convertFaultBigCmd)))
	})
	So(err, ShouldBeNil)

	var highWater int64

	So(b.View(func(tx *bolt.Tx) error {
		highWater = tx.Size()

		return nil
	}), ShouldBeNil)

	pageSize := int64(b.Info().PageSize)
	So(b.Close(), ShouldBeNil)

	return highWater - convertFaultCutPages*pageSize
}

// encodeFaultJob returns a completed job of cmd as a bbolt store encodes one.
func encodeFaultJob(cmd string) []byte {
	var encoded []byte

	So(codec.NewEncoderBytes(&encoded, new(codec.BincHandle)).Encode(&Job{Cmd: cmd, RepGroup: convertRG1}),
		ShouldBeNil)

	return encoded
}

// soTruncatedRefusedInStep0 asserts that the bbolt file at dbFile, once cut to
// cut bytes, is corrupt to a start: with no backup every start fails with
// errStoreCorrupt and changes nothing, and with one the start restores it.
func soTruncatedRefusedInStep0(ctx context.Context, dbFile string, cut int64) {
	So(os.Truncate(dbFile, cut), ShouldBeNil)

	short := sha256Of(dbFile)

	for range 2 {
		_, _, err := openStore(ctx, convertStoreConfig(dbFile))
		So(err, ShouldWrap, errStoreCorrupt)
		So(err, ShouldWrap, errBoltTruncated)
		So(errors.Is(err, ErrDBUnreadable), ShouldBeFalse)
		So(sha256Of(dbFile), ShouldEqual, short)
		So(besideDBFile(dbFile), ShouldResemble, []string{convertDBName, convertLockName})
	}

	addConvertFaultBackup(ctx, dbFile)
	soRestoredThenOpens(ctx, dbFile)
}

// soTruncatedAsideRestored asserts that a conversion of the bbolt file at
// dbFile that crashed after step 3, whose file at its pre name is then cut to
// cut bytes, is undone by the next start, which restores the backup.
func soTruncatedAsideRestored(ctx context.Context, dbFile string, cut int64) {
	addConvertFaultBackup(ctx, dbFile)
	crashConvertAt(convertAtRenamed, 1)

	_, _, err := openStore(ctx, convertStoreConfig(dbFile))
	So(err, ShouldWrap, errConvertTestCrash)

	logConvertHook.Store(nil)
	So(os.Truncate(dbFile+convertPreSuffix, cut), ShouldBeNil)

	soRestoredThenOpens(ctx, dbFile)
}

// soTruncatedInBuildResumed asserts that the bbolt file at dbFile, cut to cut
// bytes once step 4 has opened it, fails step 4 as unreadable, not as
// corrupt, leaving the conversion to resume, and that the resumed start finds
// it corrupt and restores the backup.
func soTruncatedInBuildResumed(ctx context.Context, dbFile string, cut int64) {
	addConvertFaultBackup(ctx, dbFile)
	setConvertHook(func(at convertPoint) error {
		if at == convertAtCounting {
			return os.Truncate(dbFile+convertPreSuffix, cut)
		}

		return nil
	})

	s, _, err := openStore(ctx, convertStoreConfig(dbFile))
	So(s, ShouldBeNil)
	So(err, ShouldWrap, ErrDBUnreadable)
	So(err, ShouldWrap, errBoltPageFault)
	So(errors.Is(err, errConvertPanicked), ShouldBeFalse)
	So(errors.Is(err, errStoreCorrupt), ShouldBeFalse)
	So(besideDBFile(dbFile), ShouldResemble, []string{convertDBName + ".bk", convertPreName,
		convertDBName + storeConvertingSuffix, convertLockName})

	source, err := os.ReadFile(filepath.Join(dbFile+storeConvertingSuffix, storeConvertSourceFile))
	So(err, ShouldBeNil)
	So(string(source), ShouldEqual, convertPreName)

	logConvertHook.Store(nil)

	soRestoredThenOpens(ctx, dbFile)
}

// lookedUp calls fn with each key a history read of x alone gives as looked
// up under repGroup (see historyRead.eachRepGroupKey).
func (x *histIndex) lookedUp(repGroup string, fn func(k logKey)) error {
	r := &historyRead{segs: x, repGroup: repGroup}

	return r.eachRepGroupKey(func(k logKey) error {
		fn(k)

		return nil
	})
}
