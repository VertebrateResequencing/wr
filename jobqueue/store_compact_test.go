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
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/VertebrateResequencing/wr/internal"
	"github.com/VertebrateResequencing/wr/jobqueue/wal"
	. "github.com/smartystreets/goconvey/convey"
)

const (
	// compactSmallSegments and compactUnsealedFiles are how many small sealed
	// segments and wal files of unsealed completions E6 test 1's store has,
	// and compactUnsealedJobs how many completions those wal files hold.
	compactSmallSegments = 10
	compactUnsealedFiles = 5
	compactUnsealedJobs  = 100

	// compactTestSegmentBytes is the histSegmentBytes of the tests that need
	// a segment that is not small: a fold of compactFullJobs completions fills
	// it, one of a few does not.
	compactTestSegmentBytes = 16 << 10
	compactFullJobs         = 200
)

// errCompactTestFault is the fault the compact hook injects.
var errCompactTestFault = errors.New("compact test fault")

const (
	// compactTimedRunSeconds is about how long, in seconds, each completion
	// of TestStoreCompactMerge's timed fixture ran, so that its end is long
	// after its start, and after every other's start.
	compactTimedRunSeconds = 100

	// compactTimedSegments and compactTimedPerSegment are how many small
	// segments TestStoreCompactMerge's timed fixture has, and how many
	// completions each holds, so that a segment holds records other than its
	// first.
	compactTimedSegments   = 2
	compactTimedPerSegment = 2

	// compactBackupSegments and compactBackupJobs are how many small sealed
	// segments TestStoreCompactThenBackup's store has, and how many
	// completions each holds.
	compactBackupSegments = 3
	compactBackupJobs     = 5

	// compactClusteredSegmentBytes, compactClusteredJobs and
	// compactClusteredPadding make segments, each of a fold of
	// compactClusteredJobs completions of commands padded by
	// compactClusteredPadding bytes, of more blocks than one facets cluster
	// covers, small enough for 2 to merge.
	compactClusteredSegmentBytes = 64 << 20
	compactClusteredJobs         = 6000
	compactClusteredPadding      = 400
)

func TestCompactRuns(t *testing.T) {
	Convey("compactRuns groups contiguous segments smaller than the limit into runs of at most the limit's "+
		"bytes, leaving out runs of one", t, func() {
		segs := func(raws ...int64) []histSegmentRaw {
			s := make([]histSegmentRaw, len(raws))
			for i, raw := range raws {
				s[i] = histSegmentRaw{n: uint32(i + 1), raw: raw}
			}

			return s
		}

		cases := []struct {
			name string
			segs []histSegmentRaw
			want [][]uint32
		}{
			{"none", nil, nil},
			{"one small", segs(10), nil},
			{"two small", segs(10, 20), [][]uint32{{1, 2}}},
			{"a full one between", segs(10, 100, 10, 10), [][]uint32{{3, 4}}},
			{"one at the limit is full", segs(10, 100, 99), nil},
			{"one at the limit is full, though one of no bytes follows", segs(100, 0), nil},
			{"a full one after one of no bytes", segs(0, 100, 0), nil},
			{"just under the limit is small", segs(10, 99), nil},
			{"runs end at the limit", segs(50, 50, 50, 49), [][]uint32{{1, 2}, {3, 4}}},
			{"a run may total the limit exactly", segs(60, 40, 1), [][]uint32{{1, 2}}},
		}

		for _, c := range cases {
			So(compactRuns(c.segs, 100), ShouldResemble, c.want)
		}
	})
}

func TestStoreCompactLeavesSyncBesideEmptyDBFile(t *testing.T) {
	if runnermode || servermode {
		return
	}

	Convey("Given an empty db file and a regular file at the db file plus "+SyncedDBSuffix+", as a teardown "+
		"killed between its backup and its rename leaves them", t, func() {
		dir := t.TempDir()
		dbFile := filepath.Join(dir, convertDBName)
		plantFile(dbFile)
		plantFileHolding(dbFile+SyncedDBSuffix, "remote database")

		Convey("compacting fails, putting back nothing a manager start would, and leaves both", func() {
			_, err := CompactDBFileStats(dbFile, "")
			So(err, ShouldWrap, errNotStoreDir)
			soEmptyRegularFile(dbFile)

			content, errr := os.ReadFile(dbFile + SyncedDBSuffix)
			So(errr, ShouldBeNil)
			So(string(content), ShouldEqual, "remote database")
		})
	})
}

// isHistTmp reports whether name is a segment's temporary file.
func isHistTmp(name string) bool {
	return filepath.Ext(name) == storeTmpExt && filepath.Ext(name[:len(name)-len(storeTmpExt)]) == histFileExt
}

// compactTimes is what the history queries of a store say of the start and
// end times of its completions: the keys of those that ended after a cutoff
// after every start, most recent last, and each one's facets (start and end
// times and class) as a rep group query groups it.
type compactTimes struct {
	recent []string
	facets []string
}

// timeAnswers returns the compactTimes of s's completions under repGroup.
func timeAnswers(s *logStore, repGroup string) compactTimes {
	recent, err := s.retrieveCompleteJobsRecent(segTestEnd.Add(compactTimedRunSeconds / 2 * time.Second))
	So(err, ShouldBeNil)

	var answers compactTimes

	for _, job := range recent {
		answers.recent = append(answers.recent, job.Key())
	}

	// the per-key walk gives its group func each completion's facets, as a
	// store's query, which asks it of each class alone, does not
	_, err = walkRetrieveOldest(s, repGroup, completeJobsQuery{
		group: func(f *archivedJobFacets) (string, bool) {
			answers.facets = append(answers.facets, fmt.Sprintf("%+v", *f))

			return "", true
		},
		limit: func(string) int { return 0 },
	})
	So(err, ShouldBeNil)

	return answers
}

func TestStoreCompactMerge(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a job moved from one rep group to a second, then a third, in 3 small segments", t, func() {
		pauseLogFolder()

		dbFile := filepath.Join(t.TempDir(), convertDBName)
		s := openLogStoreIn(ctx, dbFile)
		rgs := []string{convertMovedFromRG, convertRG2, convertMovedToRG}
		writeMovedTwice(ctx, s, rgs)

		before := repGroupCounts(s, rgs)
		So(before, ShouldResemble, []int{0, 0, 1})
		So(s.close(ctx), ShouldBeNil)
		So(histNumbers(dbFile), ShouldResemble, []uint32{1, 2, 3})

		Convey("compacting merges them into one in which the job is found only under the third", func() {
			_, err := CompactDBFileStats(dbFile, "")
			So(err, ShouldBeNil)
			So(histNumbers(dbFile), ShouldResemble, []uint32{3})

			s = openLogStoreIn(ctx, dbFile)
			defer func() { So(s.close(ctx), ShouldBeNil) }()

			So(repGroupCounts(s, rgs), ShouldResemble, before)
		})

		merged := histSegmentPath(dbFile, 3) + storeTmpExt

		Convey("with a symbolic link to a file outside the store at the merge's .tmp name, compacting fails "+
			"naming it, leaving it, the file and the segments", func() {
			outside := filepath.Join(t.TempDir(), "outside")
			plantFileHolding(outside, "precious")
			So(os.Symlink(outside, merged), ShouldBeNil)

			_, err := CompactDBFileStats(dbFile, "")
			soStoreNameTaken(err, merged)
			soLinkToPrecious(merged, outside)
			So(histNumbers(dbFile), ShouldResemble, []uint32{1, 2, 3})

			info, err := os.Lstat(histSegmentPath(dbFile, 3))
			So(err, ShouldBeNil)
			So(info.Mode().IsRegular(), ShouldBeTrue)
		})

		Convey("with an empty directory at the merge's .tmp name, merging the 3 fails naming it, leaving it and "+
			"the segments", func() {
			So(os.Mkdir(merged, logStoreDirPerm), ShouldBeNil)

			err := mergeSegments(dbFile, []uint32{1, 2, 3}, nil)
			soStoreNameTaken(err, merged)
			So(merged, shouldExist)
			So(histNumbers(dbFile), ShouldResemble, []uint32{1, 2, 3})
		})
	})

	Convey("Given small segments each of several completions whose start and end times and classes differ",
		t, func() {
			pauseLogFolder()

			dbFile := filepath.Join(t.TempDir(), convertDBName)
			s := openLogStoreIn(ctx, dbFile)
			keys := writeTimedSegments(ctx, s)

			before := timeAnswers(s, convertRG1)
			So(before.recent, ShouldHaveLength, compactTimedSegments*compactTimedPerSegment)
			So(before.facets, ShouldHaveLength, compactTimedSegments*compactTimedPerSegment)

			details := fullDecodeCompleteJobStatus(s, keys)
			So(s.close(ctx), ShouldBeNil)

			Convey("compacting keeps each one's start and end time, their zones, its class and its usage, as the "+
				"recent and rep group queries and the detailed status summary give them", func() {
				_, err := CompactDBFileStats(dbFile, "")
				So(err, ShouldBeNil)
				So(histNumbers(dbFile), ShouldResemble, []uint32{compactTimedSegments})

				s = openLogStoreIn(ctx, dbFile)
				defer func() { So(s.close(ctx), ShouldBeNil) }()

				So(timeAnswers(s, convertRG1), ShouldResemble, before)

				blocks := s.segs().blockReads.Load()

				got, err := s.retrieveCompleteJobStatusByRepGroup(convertRG1, true)
				So(err, ShouldBeNil)
				So(got, ShouldResemble, details)
				So(s.segs().blockReads.Load()-blocks, ShouldEqual, 0)
			})
		})

	Convey("Given small segments each of more records than one facets cluster covers", t, func() {
		pauseLogFolder()
		logHistSegmentBytes.Store(compactClusteredSegmentBytes)
		Reset(func() { logHistSegmentBytes.Store(0) })

		dbFile := filepath.Join(t.TempDir(), convertDBName)
		s := openLogStoreIn(ctx, dbFile)

		keys := make([]string, 0, 2*compactClusteredJobs)

		for i := range 2 {
			jobs := testLogJobs(fmt.Sprintf("compact clustered %d", i), convertRG1, compactClusteredJobs)
			for _, job := range jobs {
				job.Cmd += " " + strings.Repeat("x", compactClusteredPadding)
			}

			_, err := s.storeNewJobsGuarded(ctx, jobs, false, nil)
			So(err, ShouldBeNil)
			So(archiveConcurrently(s, jobs, segTestEnd), ShouldBeNil)
			foldOverlay(s)

			keys = append(keys, jobKeys(jobs)...)
		}

		So(s.close(ctx), ShouldBeNil)

		x, err := loadHistIndex(dbFile)
		So(err, ShouldBeNil)
		So(x.segs, ShouldHaveLength, 2)

		for _, seg := range x.segs {
			So(len(seg.facetOffs), ShouldBeGreaterThan, 1)
		}

		Convey("compacting merges them into one holding the facets of every record, and every key", func() {
			_, err := CompactDBFileStats(dbFile, "")
			So(err, ShouldBeNil)
			So(histFileCount(dbFile), ShouldEqual, 1)
			So(keysInSegments(dbFile, keys), ShouldBeTrue)
			So(segmentFacetsIndexed(dbFile, histNumbers(dbFile)[0]), ShouldBeTrue)
		})
	})

	Convey("Given 2 small segments of records with a start time before 1678, which UnixNano cannot hold, "+
		"so of unknown class", t, func() {
		pauseLogFolder()

		dbFile := filepath.Join(t.TempDir(), convertDBName)
		s := openLogStoreIn(ctx, dbFile)
		cmds := []string{"echo compact unknown class 1", "echo compact unknown class 2"}
		keys := make([]string, 0, len(cmds))

		for _, cmd := range cmds {
			job := testDBJob(cmd, convertRG1)
			_, err := s.storeNewJobsGuarded(ctx, []*Job{job}, false, nil)
			So(err, ShouldBeNil)
			archiveTestJob(s, job, time.Date(1600, 1, 1, 0, 0, 0, 0, time.UTC), segTestEnd)
			foldOverlay(s)

			keys = append(keys, job.Key())
		}

		So(s.close(ctx), ShouldBeNil)
		So(histNumbers(dbFile), ShouldHaveLength, 2)

		Convey("compacting merges them into one holding every key", func() {
			_, err := CompactDBFileStats(dbFile, "")
			So(err, ShouldBeNil)
			So(histNumbers(dbFile), ShouldHaveLength, 1)
			So(keysInSegments(dbFile, keys), ShouldBeTrue)
		})
	})
}

// writeMovedTwice adds a job under rgs[0] to s, archives it and folds it
// into a sealed segment, then twice moves it to the next of rgs with a
// modify, archives it again and folds that into a sealed segment of its own.
// The caller has paused the folder.
func writeMovedTwice(ctx context.Context, s *logStore, rgs []string) {
	job := testDBJob("echo compact moved twice", rgs[0])
	_, err := s.storeNewJobsGuarded(ctx, []*Job{job}, false, nil)
	So(err, ShouldBeNil)

	archiveTestJob(s, job, segTestEnd, segTestEnd.Add(time.Second))
	foldOverlay(s)

	for i, rg := range rgs[1:] {
		job.State = JobStateReady
		So(s.storeLiveForRerun([]*Job{job}), ShouldBeNil)

		next := modifiedCopy(job, job.Cmd)
		next.RepGroup = rg
		So(s.modifyLiveJobs(ctx, []string{job.Key()}, []*Job{next}), ShouldBeNil)

		end := segTestEnd.Add(time.Duration(2*i+3) * time.Second)
		archiveTestJob(s, next, end.Add(-time.Second), end)
		foldOverlay(s)

		job = next
	}
}

// repGroupCounts returns how many completed jobs s finds under each of rgs.
func repGroupCounts(s *logStore, rgs []string) []int {
	counts := make([]int, len(rgs))

	for i, rg := range rgs {
		jobs, err := s.retrieveCompleteJobsByRepGroup(rg)
		So(err, ShouldBeNil)

		counts[i] = len(jobs)
	}

	return counts
}

// histNumbers returns the numbers of the sealed segments in dir.
func histNumbers(dir string) []uint32 {
	numbers, err := histSegmentNumbers(dir)
	So(err, ShouldBeNil)

	return numbers
}

// writeTimedSegments adds to s compactTimedSegments small sealed segments,
// each of compactTimedPerSegment completions under convertRG1, and returns
// their keys. Completion d, counting from 0 over them all, started d seconds
// after segTestEnd, in a zone d+1 hours ahead of UTC, and ended
// compactTimedRunSeconds-d seconds after it, in a zone d+1 half hours behind
// UTC, exited d's parity, and used d+1 bytes of disk and seconds of CPU, so
// that each record of a segment has its own start and end times, zones and
// usage, and each segment both classes. The caller has paused the folder.
func writeTimedSegments(ctx context.Context, s *logStore) []string {
	keys := make([]string, 0, compactTimedSegments*compactTimedPerSegment)

	for i := range compactTimedSegments {
		for j := range compactTimedPerSegment {
			d := compactTimedPerSegment*i + j
			job := testDBJob(fmt.Sprintf("echo compact timed %d %d", i, j), convertRG1)
			_, err := s.storeNewJobsGuarded(ctx, []*Job{job}, false, nil)
			So(err, ShouldBeNil)

			start := segTestEnd.Add(time.Duration(d) * time.Second).In(time.FixedZone("ahead", (d+1)*3600))
			end := segTestEnd.Add(time.Duration(compactTimedRunSeconds-d) * time.Second).
				In(time.FixedZone("behind", -(d+1)*1800))
			archiveTestJobWith(s, job, start, end, func(job *Job) {
				job.Exitcode = d % 2
				job.PeakDisk = int64(d + 1)
				job.CPUtime = time.Duration(d+1) * time.Second
			})

			keys = append(keys, job.Key())
		}

		foldOverlay(s)
	}

	return keys
}

// histFileCount returns how many sealed segments dir holds.
func histFileCount(dir string) int {
	return len(histNumbers(dir))
}

// keysInSegments reports whether the sealed segments in dir have a key index
// entry of each of keys.
func keysInSegments(dir string, keys []string) bool {
	x, err := loadHistIndex(dir)
	So(err, ShouldBeNil)

	return !slices.ContainsFunc(keys, func(key string) bool {
		k, err := parseLogKey(key)
		So(err, ShouldBeNil)

		_, found := x.lookup(k)

		return !found
	})
}

// segmentFacetsIndexed reports whether sealed segment n in dir holds the
// facets of each record its key index names, with its class.
func segmentFacetsIndexed(dir string, n uint32) bool {
	x, err := loadHistIndex(dir)
	So(err, ShouldBeNil)

	seg, found := x.segment(n)
	So(found, ShouldBeTrue)
	So(seg.keys, ShouldNotBeEmpty)

	facets := newHistFacetReader(x)

	return !slices.ContainsFunc(seg.keys, func(e histKeyEntry) bool {
		_, _, ok, errf := facets.indexed(histRef{seg: seg, entry: e})
		So(errf, ShouldBeNil)

		return !ok
	})
}

func TestStoreCompact(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a log store's manager holding the lock (E6 test 3)", t, func() {
		dbFile := filepath.Join(t.TempDir(), convertDBName)
		s := openStoreOf(ctx, dbFile)

		Reset(func() { So(s.close(ctx), ShouldBeNil) })

		previous := managerDBOpenTimeout

		Reset(func() { managerDBOpenTimeout = previous })

		managerDBOpenTimeout = 100 * time.Millisecond

		Convey("CompactDBFileStats returns an error wrapping ErrDBLocked", func() {
			before := besideDBFile(dbFile)

			_, err := CompactDBFileStats(dbFile, "")
			So(err, ShouldWrap, ErrDBLocked)
			So(besideDBFile(dbFile), ShouldResemble, before)
		})
	})

	Convey("Given no file at dbFile", t, func() {
		dir := t.TempDir()

		paths := map[string]string{
			"in an existing directory":      filepath.Join(dir, convertDBName),
			"in a missing parent directory": filepath.Join(dir, "missing", convertDBName),
		}

		for name, dbFile := range paths {
			Convey(name+", CompactDBFileStats returns stat's not-exist error for dbFile and creates nothing", func() {
				_, err := CompactDBFileStats(dbFile, "")
				So(err, ShouldWrap, fs.ErrNotExist)
				So(err.Error(), ShouldEqual, "stat "+dbFile+": no such file or directory")

				entries, err := os.ReadDir(dir)
				So(err, ShouldBeNil)
				So(entries, ShouldBeEmpty)
			})
		}
	})

	conveyUnlessRoot("Given a bbolt file at dbFile in a directory that cannot be written", t, func() {
		dir := t.TempDir()
		dbFile := filepath.Join(dir, convertDBName)
		writeConvertFixture(dbFile)

		original := sha256Of(dbFile)

		So(os.Chmod(dir, 0o500), ShouldBeNil)
		Reset(func() { So(os.Chmod(dir, dbUnreadableDirMode), ShouldBeNil) })

		Convey("CompactDBFileStats fails creating the lock, with ErrDBUnreadable and no advice to start wr, "+
			"and leaves dbFile unchanged", func() {
			_, err := CompactDBFileStats(dbFile, "")
			So(err, ShouldWrap, fs.ErrPermission)
			So(err, ShouldWrap, ErrDBUnreadable)
			So(err.Error(), ShouldEqual, ErrDBUnreadable.Error()+" "+dbFile+" (open "+dbFile+storeLockSuffix+
				": permission denied); it has been left untouched")
			So(sha256Of(dbFile), ShouldEqual, original)
			So(besideDBFile(dbFile), ShouldResemble, []string{convertDBName})
		})
	})

	Convey("Given a bbolt file at dbFile and no manager (E6 test 4)", t, func() {
		dbFile := filepath.Join(t.TempDir(), convertDBName)
		f := writeConvertFixture(dbFile)
		original := sha256Of(dbFile)
		fromBolt := boltAnswers()

		info, err := os.Stat(dbFile)
		So(err, ShouldBeNil)

		Convey("CompactDBFileStats converts it to a compacted store directory, keeping the bbolt file at its "+
			"pre name, whose answers are the bbolt file's", func() {
			stats, err := CompactDBFileStats(dbFile, "")
			So(err, ShouldBeNil)

			So(isStoreDir(dbFile), ShouldBeTrue)
			So(sha256Of(dbFile+convertPreSuffix), ShouldEqual, original)
			So(besideDBFile(dbFile), ShouldResemble, []string{convertDBName, convertPreName, convertLockName})
			So(stats.BeforeSize, ShouldEqual, info.Size())
			So(stats.AfterSize, ShouldEqual, testDirBytes(dbFile))
			So(convertedAnswers(ctx, dbFile, f), ShouldResemble, fromBolt)
		})
	})

	Convey("Given a store directory at dbFile with a restore's .restoring and .corrupt leftovers beside it",
		t, func() {
			dbFile := filepath.Join(t.TempDir(), convertDBName)
			So(openLogStoreIn(ctx, dbFile).close(ctx), ShouldBeNil)

			for _, suffix := range []string{storeRestoringSuffix, storeCorruptSuffix} {
				So(os.Mkdir(dbFile+suffix, logStoreDirPerm), ShouldBeNil)
			}

			Convey("CompactDBFileStats removes them, as a manager open does, and compacts the store", func() {
				_, err := CompactDBFileStats(dbFile, "")
				So(err, ShouldBeNil)
				soNoRestoreLeftovers(dbFile)
				So(isStoreDir(dbFile), ShouldBeTrue)
			})
		})

	Convey("Given a db file that is a symbolic link to a store directory with a restore's .restoring and "+
		".corrupt leftovers beside it", t, func() {
		link := filepath.Join(t.TempDir(), convertDBName)
		target := filepath.Join(t.TempDir(), convertDBName)
		So(openLogStoreIn(ctx, target).close(ctx), ShouldBeNil)

		for _, suffix := range []string{storeRestoringSuffix, storeCorruptSuffix} {
			So(os.Mkdir(target+suffix, logStoreDirPerm), ShouldBeNil)
		}

		So(os.Symlink(target, link), ShouldBeNil)

		Convey("CompactDBFileStats removes them at the target, as a manager open does, and compacts the store "+
			"there, keeping the link", func() {
			_, err := CompactDBFileStats(link, "")
			So(err, ShouldBeNil)
			soNoRestoreLeftovers(target)
			soLinkTo(link, target)
			So(isStoreDir(target), ShouldBeTrue)
		})
	})

	Convey("Given a store directory at dbFile and no manager", t, func() {
		dbFile := filepath.Join(t.TempDir(), convertDBName)
		So(openLogStoreIn(ctx, dbFile).close(ctx), ShouldBeNil)

		previous := managerDBOpenTimeout

		Reset(func() { managerDBOpenTimeout = previous })

		managerDBOpenTimeout = 0

		// with GC off, a leaked lock file's finalizer cannot release the lock
		// for CompactDBFileStats, so only its own release can.
		gcPercent := debug.SetGCPercent(-1)

		Reset(func() { debug.SetGCPercent(gcPercent) })

		Convey("once CompactDBFileStats returns, its lock is free at once: another compaction, then a "+
			"manager open, take it without waiting", func() {
			_, err := CompactDBFileStats(dbFile, "")
			So(err, ShouldBeNil)

			_, err = CompactDBFileStats(dbFile, "")
			So(err, ShouldBeNil)

			s, _, err := openStore(ctx, convertStoreConfig(dbFile))
			So(err, ShouldBeNil)
			So(s.close(ctx), ShouldBeNil)
		})
	})

	Convey("Given a bbolt file at dbFile with a .corrupt beside it", t, func() {
		dbFile := filepath.Join(t.TempDir(), convertDBName)
		writeConvertFixture(dbFile)
		original := sha256Of(dbFile)
		corrupt := dbFile + storeCorruptSuffix
		So(os.Mkdir(corrupt, logStoreDirPerm), ShouldBeNil)

		Convey("CompactDBFileStats refuses it, as a manager open does, converting and removing nothing", func() {
			_, err := CompactDBFileStats(dbFile, "")
			So(err, ShouldWrap, errCorruptBesideDBFile)
			So(sha256Of(dbFile), ShouldEqual, original)
			So(corrupt, shouldExist)
			So(dbFile+convertPreSuffix, shouldNotExist)
		})
	})

	Convey("Given a db file that is a symbolic link to a bbolt file in another directory", t, func() {
		dir := t.TempDir()
		link := filepath.Join(dir, convertDBName)
		target := filepath.Join(t.TempDir(), convertDBName)
		f := writeConvertFixture(target)
		original := sha256Of(target)
		fromBolt := boltAnswers()
		info, err := os.Stat(target)
		So(err, ShouldBeNil)

		So(os.Symlink(target, link), ShouldBeNil)

		Convey("CompactDBFileStats converts and compacts it at the target, keeping the link, the lock beside the "+
			"link, the conversion's progress reported beside the link and the target's sizes", func() {
			var (
				status  internal.DBUpgradeStatus
				errRead error
			)

			setConvertHook(func(at convertPoint) error {
				if at == convertAtBuilt {
					status, _, errRead = internal.ReadDBUpgradeStatus(link)
				}

				return nil
			})

			stats, err := CompactDBFileStats(link, "")
			So(err, ShouldBeNil)

			soLinkTo(link, target)
			So(isStoreDir(target), ShouldBeTrue)
			So(sha256Of(target+convertPreSuffix), ShouldEqual, original)
			So(besideDBFile(link), ShouldResemble, []string{convertDBName, convertLockName})
			So(besideDBFile(target), ShouldResemble, []string{convertDBName, convertPreName})
			So(errRead, ShouldBeNil)
			So(status.State, ShouldEqual, internal.DBUpgradeConvertState)
			So(internal.DBUpgradeStatusPath(link), shouldNotExist)
			So(internal.DBUpgradeStatusPath(target), shouldNotExist)
			So(stats.BeforeSize, ShouldEqual, info.Size())
			So(stats.AfterSize, ShouldEqual, testDirBytes(target))
			So(convertedAnswers(ctx, link, f), ShouldResemble, fromBolt)
		})
	})

	Convey("Given a self-contained backup at dbFile, as a teardown or `wr manager backup -p` leaves it", t, func() {
		dbDir, _ := exportSourceStore(ctx, t)
		dbFile := filepath.Join(t.TempDir(), convertDBName)
		exportStoreTo(dbDir, dbFile)
		original := sha256Of(dbFile)

		Convey("CompactDBFileStats refuses it, advising a manager start first, changing nothing and leaving "+
			"no lock beside it", func() {
			_, err := CompactDBFileStats(dbFile, "")
			So(err, ShouldWrap, errCompactSelfContained)
			So(err.Error(), ShouldEqual, errCompactSelfContained.Error()+" ("+dbFile+"), which the manager "+
				"restores from when it next starts; start the manager once, then compact")
			So(sha256Of(dbFile), ShouldEqual, original)
			So(besideDBFile(dbFile), ShouldResemble, []string{convertDBName})
		})
	})

	Convey("Given a db file that is a symbolic link to a file that is neither a bbolt file nor a store", t, func() {
		link := filepath.Join(t.TempDir(), convertDBName)
		target := filepath.Join(t.TempDir(), "other")
		So(os.WriteFile(target, []byte("not a database"), dbFilePermission), ShouldBeNil)
		So(os.Symlink(target, link), ShouldBeNil)

		Convey("CompactDBFileStats refuses it, naming the db file as configured", func() {
			_, err := CompactDBFileStats(link, "")
			So(err, ShouldWrap, errNotStoreDir)
			So(err.Error(), ShouldEqual, errNotStoreDir.Error()+": "+link)
		})
	})
}

// isStoreDir reports whether path is a directory holding a VERSION.
func isStoreDir(path string) bool {
	_, err := os.Stat(filepath.Join(path, storeVersionFile))

	return err == nil
}

func TestStoreCompactDirectory(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a store with 10 small segments and 5 wal files holding 100 unsealed completions "+
		"(E6 test 1)", t, func() {
		pauseLogFolder()

		dbFile := filepath.Join(t.TempDir(), convertDBName)
		f, want := writeCompactFixture(ctx, dbFile)

		before := testDirBytes(dbFile)
		So(histFileCount(dbFile), ShouldEqual, compactSmallSegments)

		walFiles, err := walFileNumbers(dbFile)
		So(err, ShouldBeNil)
		So(len(walFiles), ShouldBeGreaterThanOrEqualTo, compactUnsealedFiles)

		Convey("when compacted, 1 segment and 1 wal file remain, that file is empty and numbered the "+
			"checkpoint's walFrom, and every query answer is unchanged", func() {
			stats, err := CompactDBFileStats(dbFile, "")
			So(err, ShouldBeNil)
			So(stats.BeforeSize, ShouldEqual, before)
			So(stats.AfterSize, ShouldEqual, testDirBytes(dbFile))

			So(histFileCount(dbFile), ShouldEqual, 1)
			So(slices.ContainsFunc(dirEntryNames(dbFile), isHistTmp), ShouldBeFalse)
			So(filepath.Join(dbFile, mergedSegmentsFile), shouldNotExist)
			So(keysInSegments(dbFile, f.keys[1:]), ShouldBeTrue)

			walFiles, err := walFileNumbers(dbFile)
			So(err, ShouldBeNil)
			So(walFiles, ShouldHaveLength, 1)

			ckpts, err := checkpointNumbers(dbFile)
			So(err, ShouldBeNil)
			So(ckpts, ShouldResemble, walFiles)
			So(walRecordCount(wal.SegmentPath(dbFile, walFiles[0])), ShouldEqual, 1)

			So(compactedAnswers(ctx, dbFile, f), ShouldResemble, want)
		})

		Convey("when a compaction is killed after writing the merged segment but before deleting its inputs "+
			"(E6 test 2), the store, opened, finds each key once", func() {
			setCompactHook(func(at compactPoint) error {
				if at == compactAtMerged {
					return errCompactTestFault
				}

				return nil
			})

			_, err := CompactDBFileStats(dbFile, "")
			So(err, ShouldWrap, errCompactTestFault)
			So(histFileCount(dbFile), ShouldBeGreaterThan, 1)

			s := openStoreOf(ctx, dbFile)
			defer func() { So(s.close(ctx), ShouldBeNil) }()

			jobs, err := s.retrieveCompleteJobsByRepGroup(convertRG1)
			So(err, ShouldBeNil)
			So(jobs, ShouldHaveLength, compactSmallSegments+compactUnsealedJobs/2)
			So(convertAnswers(ctx, s, f), ShouldResemble, want)
		})

		Convey("when renaming the merged segment into place fails, CompactDBFileStats returns the error, "+
			"removes the merged segment's temporary file and keeps its inputs", func() {
			setCompactHook(func(at compactPoint) error {
				if at == compactAtRename {
					return errCompactTestFault
				}

				return nil
			})

			_, err := CompactDBFileStats(dbFile, "")
			So(err, ShouldWrap, errCompactTestFault)
			So(histFileCount(dbFile), ShouldEqual, compactSmallSegments+1)
			So(slices.ContainsFunc(dirEntryNames(dbFile), isHistTmp), ShouldBeFalse)
			So(compactedAnswers(ctx, dbFile, f), ShouldResemble, want)
		})

		Convey("when a sealed segment has no fold frame after its last block, CompactDBFileStats fails with "+
			"errStoreCorrupt naming it", func() {
			first := histNumbers(dbFile)[0]
			unfoldLastBlock(dbFile, first)

			_, err := CompactDBFileStats(dbFile, "")
			So(err, ShouldWrap, errStoreCorrupt)
			So(err.Error(), ShouldContainSubstring, fmt.Sprintf("history segment %08x", first))
			So(err.Error(), ShouldContainSubstring, "no fold frame after its last block")
		})
	})

	Convey("Given a store whose full first segment holds an rglookup a small later one's modify drops, and "+
		"small segments holding rglookups and reverse dep group postings later ones drop", t, func() {
		pauseLogFolder()
		setCompactSegmentBytes()

		dbFile := filepath.Join(t.TempDir(), convertDBName)
		f, want := writeCompactDropsFixture(ctx, dbFile)
		So(histNumbers(dbFile), ShouldResemble, []uint32{1, 2, 3, 4})

		highest := histHighestSeq(dbFile)

		Convey("compacting merges the small ones into one taking the last's number, applying their drops "+
			"and keeping them, so every answer is unchanged", func() {
			_, err := CompactDBFileStats(dbFile, "")
			So(err, ShouldBeNil)
			So(histNumbers(dbFile), ShouldResemble, []uint32{1, 4})
			So(segmentFacetsIndexed(dbFile, 4), ShouldBeTrue)
			So(segRecordCount(dbFile, 4), ShouldEqual, segKeyCount(dbFile, 4))
			So(histHighestSeq(dbFile), ShouldEqual, highest)

			s := openStoreOf(ctx, dbFile)
			defer func() { So(s.close(ctx), ShouldBeNil) }()

			for _, rg := range []string{convertMovedFromRG, convertRG2} {
				jobs, errr := s.retrieveCompleteJobsByRepGroup(rg)
				So(errr, ShouldBeNil)
				So(jobs, ShouldBeEmpty)
			}

			So(convertAnswers(ctx, s, f), ShouldResemble, want)
		})
	})

	Convey("Given a store of 2 small segments, a full one, then 2 more small ones", t, func() {
		pauseLogFolder()
		setCompactSegmentBytes()

		dbFile := filepath.Join(t.TempDir(), convertDBName)
		s := openLogStoreIn(ctx, dbFile)
		f := convertFixture{t0: segTestEnd, keys: []string{convertNeverKey}}

		for i, n := range []int{1, 1, compactFullJobs, 1, 1} {
			f.keys = append(f.keys, foldSealedJobs(ctx, s, fmt.Sprintf("compact run %d", i), convertRG1, n)...)
		}

		want := convertAnswers(ctx, s, f)
		So(s.close(ctx), ShouldBeNil)
		So(histNumbers(dbFile), ShouldResemble, []uint32{1, 2, 3, 4, 5})

		Convey("compacting merges each run either side of the full one, as a merge takes a contiguous run, "+
			"and every answer is unchanged", func() {
			_, err := CompactDBFileStats(dbFile, "")
			So(err, ShouldBeNil)
			So(histNumbers(dbFile), ShouldResemble, []uint32{2, 3, 5})
			So(compactedAnswers(ctx, dbFile, f), ShouldResemble, want)
		})
	})

	Convey("Given a store directory holding, besides its own files, a file no store writes and a subdirectory "+
		"holding one", t, func() {
		dbFile := filepath.Join(t.TempDir(), convertDBName)
		So(openLogStoreIn(ctx, dbFile).close(ctx), ShouldBeNil)

		before := testDirBytes(dbFile)
		foreign := map[string]string{
			"notes.txt":                   "a file no store writes",
			filepath.Join("sub", "a.txt"): "a file in a subdirectory",
		}

		var foreignBytes int64

		for path, content := range foreign {
			plantFileHolding(filepath.Join(dbFile, path), content)
			foreignBytes += int64(len(content))
		}

		Convey("CompactDBFileStats sizes only the store's files, before and after, and keeps the others", func() {
			stats, err := CompactDBFileStats(dbFile, "")
			So(err, ShouldBeNil)
			So(stats.BeforeSize, ShouldEqual, before)
			So(stats.AfterSize, ShouldEqual, testDirBytes(dbFile)-foreignBytes)

			for path, content := range foreign {
				data, errr := os.ReadFile(filepath.Join(dbFile, path))
				So(errr, ShouldBeNil)
				So(string(data), ShouldEqual, content)
			}
		})

		conveyUnlessRoot("and a lost+found holding a file, which it cannot read, as a mount point's may be, "+
			"CompactDBFileStats succeeds, sizing only the store's files, and leaves it", func() {
			lostFound := filepath.Join(dbFile, lostFoundName)
			lost := "a file fsck found"
			plantFileHolding(filepath.Join(lostFound, "#1234"), lost)
			foreignBytes += int64(len(lost))

			Reset(func() { So(os.Chmod(lostFound, dbUnreadableDirMode), ShouldBeNil) })

			So(os.Chmod(lostFound, 0), ShouldBeNil)

			stats, err := CompactDBFileStats(dbFile, "")
			So(err, ShouldBeNil)
			So(stats.BeforeSize, ShouldEqual, before)

			So(os.Chmod(lostFound, dbUnreadableDirMode), ShouldBeNil)
			So(stats.AfterSize, ShouldEqual, testDirBytes(dbFile)-foreignBytes)

			data, err := os.ReadFile(filepath.Join(lostFound, "#1234"))
			So(err, ShouldBeNil)
			So(string(data), ShouldEqual, lost)
		})
	})
}

// TestStoreCompactMakesOneCheckpoint proves compaction's store makes no
// checkpoint but compactLog's, even when one is due while it closes, so none
// rotates the writer after it.
func TestStoreCompactMakesOneCheckpoint(t *testing.T) {
	ctx := context.Background()

	Convey("A compaction kept slow at its close while checkpoints are always due makes only its own", t, func() {
		pauseLogFolder()

		dbFile := filepath.Join(t.TempDir(), convertDBName)
		writeCompactFixture(ctx, dbFile)

		before, err := checkpointNumbers(dbFile)
		So(err, ShouldBeNil)

		Reset(func() {
			logCheckpointEvery.Store(0)
			logCloseWaitedHook.Store(nil)
		})

		logCheckpointEvery.Store(1)

		// long enough for the checkpointer's poll to tick twice while the
		// close waits.
		slow := func() { time.Sleep(2*checkpointPoll + checkpointPoll/2) }
		logCloseWaitedHook.Store(&slow)

		_, err = CompactDBFileStats(dbFile, filepath.Join(t.TempDir(), "backup"))
		So(err, ShouldBeNil)

		after, err := checkpointNumbers(dbFile)
		So(err, ShouldBeNil)
		So(len(after)-len(before), ShouldEqual, 1)
	})
}

// writeCompactFixture makes a closed log store at dbFile with
// compactSmallSegments sealed segments, each of one completion under
// convertRG1, then compactUnsealedJobs completions, half under each of
// convertRG1 and convertRG2, archived over compactUnsealedFiles wal files and
// not folded. It returns the fixture and convertAnswers of the store. The
// caller has paused the folder.
func writeCompactFixture(ctx context.Context, dbFile string) (convertFixture, map[string][32]byte) {
	s := openLogStoreIn(ctx, dbFile)
	f := convertFixture{t0: segTestEnd, keys: []string{convertNeverKey}}

	for i := range compactSmallSegments {
		f.keys = append(f.keys, foldSealedJobs(ctx, s, fmt.Sprintf("compact small %d", i), convertRG1, 1)...)
	}

	jobs := slices.Concat(testLogJobs("compact unsealed 1", convertRG1, compactUnsealedJobs/2),
		testLogJobs("compact unsealed 2", convertRG2, compactUnsealedJobs/2))

	_, err := s.storeNewJobsGuarded(ctx, jobs, false, nil)
	So(err, ShouldBeNil)

	for i, chunk := range slices.Collect(slices.Chunk(jobs, compactUnsealedJobs/compactUnsealedFiles)) {
		if i > 0 {
			_, err = s.w.Rotate()
			So(err, ShouldBeNil)
		}

		So(archiveConcurrently(s, chunk, segTestEnd), ShouldBeNil)
	}

	for _, job := range jobs {
		f.keys = append(f.keys, job.Key())
		f.reqGroups = append(f.reqGroups, job.ReqGroup)
	}

	f.reqGroups = slices.Compact(slices.Sorted(slices.Values(f.reqGroups)))
	want := convertAnswers(ctx, s, f)

	So(s.close(ctx), ShouldBeNil)

	return f, want
}

// testDirBytes returns the total size of the files under dir.
func testDirBytes(dir string) int64 {
	var total int64

	for _, size := range storeFileSizes(dir) {
		total += size
	}

	return total
}

// storeFileSizes returns the size of every file under dir, keyed by its path
// relative to dir.
func storeFileSizes(dir string) map[string]int64 {
	sizes := make(map[string]int64)

	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}

		info, err := entry.Info()
		if err != nil {
			return err
		}

		rel, err := filepath.Rel(dir, path)
		sizes[rel] = info.Size()

		return err
	})
	So(err, ShouldBeNil)

	return sizes
}

// walRecordCount returns how many records the wal file at path holds,
// counting its header.
func walRecordCount(path string) int {
	file, err := os.Open(path)
	So(err, ShouldBeNil)

	defer func() { So(file.Close(), ShouldBeNil) }()

	n := 0

	_, err = wal.Scan(file, func(_ wal.Ref, rec []byte) error {
		if n == 0 {
			_, _, ok := wal.ParseHeader(rec)
			So(ok, ShouldBeTrue)
		}

		n++

		return nil
	})
	So(err, ShouldBeNil)

	return n
}

// compactedAnswers opens the store at dbFile and returns convertAnswers of it.
func compactedAnswers(ctx context.Context, dbFile string, f convertFixture) map[string][32]byte {
	s := openStoreOf(ctx, dbFile)
	defer func() { So(s.close(ctx), ShouldBeNil) }()

	return convertAnswers(ctx, s, f)
}

// setCompactHook makes fn the compact hook until the Convey block ends.
func setCompactHook(fn func(at compactPoint) error) {
	logCompactHook.Store(&fn)
	Reset(func() { logCompactHook.Store(nil) })
}

// unfoldLastBlock rewrites the frame after the last block of sealed segment n
// in dir, its first fold frame, as a whole frame of the same length that is not
// a fold frame, so that no fold frame follows that block.
func unfoldLastBlock(dir string, n uint32) {
	path := histSegmentPath(dir, n)

	footer, footerOff, _, err := readHistFooter(dir, n)
	So(err, ShouldBeNil)
	So(footer.blocks, ShouldNotBeEmpty)

	b, err := os.ReadFile(path)
	So(err, ShouldBeNil)

	last := footer.blocks[len(footer.blocks)-1]

	var (
		foldOff int64 = -1
		rec     []byte
	)

	_, err = wal.ScanFrames(bytes.NewReader(b[last:footerOff]), func(off int64, isBlock bool, payload []byte) error {
		if !isBlock && foldOff < 0 {
			foldOff = int64(last) + off //nolint:gosec // an offset
			rec = slices.Clone(payload)
		}

		return nil
	})
	So(err, ShouldBeNil)
	So(foldOff, ShouldBeGreaterThan, 0)
	So(rec[0], ShouldEqual, histRecFold)

	rec[0] = histRecFold + 1
	copy(b[foldOff:], wal.AppendFrame(nil, rec))

	So(os.WriteFile(path, b, dbFilePermission), ShouldBeNil)
}

// setCompactSegmentBytes makes histSegmentBytes compactTestSegmentBytes until
// the Convey block ends.
func setCompactSegmentBytes() {
	logHistSegmentBytes.Store(compactTestSegmentBytes)
	Reset(func() { logHistSegmentBytes.Store(0) })
}

// writeCompactDropsFixture makes a closed log store at dbFile, with
// histSegmentBytes compactTestSegmentBytes, of 4 segments: the first full,
// holding a job's completion and rglookup under convertMovedFromRG; the second
// small, holding a modify moving it to convertMovedToRG, so dropping that
// rglookup, and its completion again; the third small, holding completions,
// under convertRG2, of two jobs depending on convertOldDepGroup, and, under
// convertRG1, of a job of dep group convertDepGroup, one depending on it and
// one, twice, that completes again in the last; the last small, holding
// modifies that drop the rglookups and reverse dep group postings of the two
// jobs depending on convertOldDepGroup, and twice's second completion. It
// returns the fixture and convertAnswers of the store.
func writeCompactDropsFixture(ctx context.Context, dbFile string) (convertFixture, map[string][32]byte) {
	s := openLogStoreIn(ctx, dbFile)
	f := convertFixture{t0: segTestEnd, keys: []string{convertNeverKey}}

	moved := testDBJob("echo compact moved", convertMovedFromRG)
	_, err := s.storeNewJobsGuarded(ctx, []*Job{moved}, false, nil)
	So(err, ShouldBeNil)

	archiveTestJob(s, moved, segTestEnd, segTestEnd.Add(time.Second))
	f.keys = append(f.keys, moved.Key())
	f.keys = append(f.keys, foldSealedJobs(ctx, s, "compact full", convertRG1, compactFullJobs)...)

	moved.State = JobStateReady
	So(s.storeLiveForRerun([]*Job{moved}), ShouldBeNil)

	again := modifiedCopy(moved, moved.Cmd)
	again.RepGroup = convertMovedToRG
	So(s.modifyLiveJobs(ctx, []string{moved.Key()}, []*Job{again}), ShouldBeNil)

	archiveTestJob(s, again, segTestEnd.Add(2*time.Second), segTestEnd.Add(3*time.Second))
	foldOverlay(s)

	away := testDBJob("echo compact away", convertRG2)
	kept := testDBJob("echo compact kept", convertRG2)
	redepended := []*Job{away, kept}

	for _, job := range redepended {
		job.Dependencies = Dependencies{NewDepGroupDependency(convertOldDepGroup)}
	}

	parent := testDBJob("echo compact parent", convertRG1)
	parent.DepGroups = []string{convertDepGroup}
	child := testDBJob("echo compact child", convertRG1)
	child.Dependencies = Dependencies{NewDepGroupDependency(convertDepGroup)}
	twice := testDBJob("echo compact twice", convertRG1)
	others := []*Job{parent, child, twice}

	_, err = s.storeNewJobsGuarded(ctx, slices.Concat(redepended, others), false, nil)
	So(err, ShouldBeNil)

	for _, job := range slices.Concat(redepended, others) {
		archiveTestJob(s, job, segTestEnd, segTestEnd.Add(4*time.Second))
		job.State = JobStateReady
	}

	foldOverlay(s)
	So(s.storeLiveForRerun(slices.Concat(redepended, []*Job{twice})), ShouldBeNil)
	archiveTestJob(s, twice, segTestEnd.Add(5*time.Second), segTestEnd.Add(6*time.Second))

	replacement := testDBJob("echo compact replacement", convertRG1)
	moved2 := modifiedCopy(kept, kept.Cmd)
	moved2.RepGroup = convertDupRG
	moved2.Dependencies = Dependencies{NewDepGroupDependency(convertNewDepGroup)}
	So(s.modifyLiveJobs(ctx, []string{away.Key(), kept.Key()}, []*Job{replacement, moved2}), ShouldBeNil)
	foldOverlay(s)

	f.keys = append(f.keys, away.Key(), kept.Key(), replacement.Key(), parent.Key(), child.Key(), twice.Key())
	f.reqGroups = []string{moved.ReqGroup}
	want := convertAnswers(ctx, s, f)

	So(s.close(ctx), ShouldBeNil)

	return f, want
}

// histHighestSeq returns the highest complete seq the footers of the sealed
// segments in dir hold, which recovery starts the seq counter above.
func histHighestSeq(dir string) uint64 {
	x, err := loadHistIndex(dir)
	So(err, ShouldBeNil)

	return x.highestSeq()
}

// segRecordCount returns how many records the blocks of sealed segment n in
// dir hold.
func segRecordCount(dir string, n uint32) int {
	footer, _, _, err := readHistFooter(dir, n)
	So(err, ShouldBeNil)

	f, err := os.Open(histSegmentPath(dir, n))
	So(err, ShouldBeNil)

	defer func() { So(f.Close(), ShouldBeNil) }()

	count := 0

	for _, off := range footer.blocks {
		So(wal.ReadFrame(f, off, func(wal.Ref, []byte) error {
			count++

			return nil
		}), ShouldBeNil)
	}

	return count
}

// segKeyCount returns how many keys the key index of sealed segment n in dir
// has an entry of.
func segKeyCount(dir string, n uint32) int {
	footer, _, _, err := readHistFooter(dir, n)
	So(err, ShouldBeNil)

	return len(footer.keys)
}

// foldSealedJobs adds n jobs of prefix under repGroup to s, archives them,
// folds them and seals the open segment, returning their keys.
func foldSealedJobs(ctx context.Context, s *logStore, prefix, repGroup string, n int) []string {
	jobs := testLogJobs(prefix, repGroup, n)

	_, err := s.storeNewJobsGuarded(ctx, jobs, false, nil)
	So(err, ShouldBeNil)
	So(archiveConcurrently(s, jobs, segTestEnd), ShouldBeNil)
	foldOverlay(s)

	return jobKeys(jobs)
}

func TestStoreCompactThenBackup(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	for _, shipped := range []int{1, compactBackupSegments} {
		Convey(fmt.Sprintf("Given a backed up store whose backup shipped %d of its %d small segments", shipped,
			compactBackupSegments), t, func() {
			withManualBackupTicks()
			pauseLogFolder()

			cfg := incBackupConfig(t, internal.Production)
			all := writeBackedUpSegments(ctx, cfg, shipped)
			So(histNumbers(cfg.dbFile), ShouldResemble, []uint32{1, 2, 3})

			Convey("when compacted, reopened and given more completions, a backup tick ships a backup that "+
				"restores every job", func() {
				_, err := CompactDBFileStats(cfg.dbFile, cfg.dbBkFile)
				So(err, ShouldBeNil)
				So(histNumbers(cfg.dbFile), ShouldResemble, []uint32{compactBackupSegments})

				s := openIncBackupStore(ctx, cfg)
				more := addIncTestJobs(ctx, s, "compact backup after", compactBackupJobs)
				archiveIncTestJobs(s, more)
				foldOverlay(s)
				So(s.backupTick(), ShouldBeNil)

				all = append(all, more...)
				So(completeWithCmd(s, all), ShouldResemble, jobKeys(all))

				r := restoredBackup(cfg.dbBkFile)
				So(completeWithCmd(r, all), ShouldResemble, jobKeys(all))

				jobs, err := r.retrieveCompleteJobsByRepGroup(incTestRepGroup)
				So(err, ShouldBeNil)
				So(jobs, ShouldHaveLength, len(all))
			})
		})
	}
}

// writeBackedUpSegments makes a closed log store as cfg configures, of
// compactBackupSegments small sealed segments, each of compactBackupJobs
// completions under incTestRepGroup, making a backup tick after each of the
// first shipped of them. It returns the jobs. The caller has paused the
// folder and made backup ticks manual.
func writeBackedUpSegments(ctx context.Context, cfg storeConfig, shipped int) []*Job {
	s, err := openLogStoreLocked(ctx, cfg)
	So(err, ShouldBeNil)

	var all []*Job

	for i := range compactBackupSegments {
		jobs := addIncTestJobs(ctx, s, fmt.Sprintf("compact backup %d", i), compactBackupJobs)
		archiveIncTestJobs(s, jobs)
		foldOverlay(s)

		all = append(all, jobs...)

		if i < shipped {
			So(s.backupTick(), ShouldBeNil)
		}
	}

	So(s.close(ctx), ShouldBeNil)

	return all
}

// TestStoreCompactRefusalUnderName proves that compaction's refusal of
// something other than a regular file at its merge's name, put there after
// the open's check, names it under the db file as given, not the target of a
// symbolic link at it.
func TestStoreCompactRefusalUnderName(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given 3 small segments in a store at the target of a symbolic link at the db file, and a "+
		"symbolic link put at the merge's .tmp name once recovery lists the directory", t, func() {
		pauseLogFolder()

		target := filepath.Join(t.TempDir(), "target.db")
		s := openLogStoreIn(ctx, target)
		writeMovedTwice(ctx, s, []string{convertMovedFromRG, convertRG2, convertMovedToRG})
		So(s.close(ctx), ShouldBeNil)
		So(histNumbers(target), ShouldResemble, []uint32{1, 2, 3})

		dbFile := filepath.Join(t.TempDir(), convertDBName)
		So(os.Symlink(target, dbFile), ShouldBeNil)

		name := filepath.Base(histSegmentPath(target, 3)) + storeTmpExt
		merged := filepath.Join(target, name)

		var planted atomic.Bool

		plant := func() {
			if planted.CompareAndSwap(false, true) {
				So(os.Symlink(filepath.Join(t.TempDir(), "absent"), merged), ShouldBeNil)
			}
		}

		logDirReadHook.Store(&plant)
		Reset(func() { logDirReadHook.Store(nil) })

		Convey("compacting refuses it, naming it under the db file, and leaves it and the segments", func() {
			_, err := CompactDBFileStats(dbFile, "")

			So(planted.Load(), ShouldBeTrue)
			So(err, ShouldWrap, errStoreNameTaken)
			So(err.Error(), ShouldEqual, errStoreNameTaken.Error()+": "+filepath.Join(dbFile, name)+
				"; move them aside")
			So(merged, shouldExist)
			So(histNumbers(target), ShouldResemble, []uint32{1, 2, 3})
		})
	})
}
