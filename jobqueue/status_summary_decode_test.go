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

// Regression test for the prodsim finding that `wr status -i <rg> -o summary`
// slowed with the RepGroup's archived history (25.6s median at 3,000 runners).
// The summary's usage figures need only a handful of each archived record's
// fields, but it fully decoded every record, Cmd and Env included. The cost is
// asserted as the store's count of full archived decodes, not as a timing
// bound, and the summary is compared with what the full decode gave.

import (
	"context"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/VertebrateResequencing/wr/internal"
	. "github.com/smartystreets/goconvey/convey"
)

const (
	statusSummaryDecodeRepGroup = "status-summary-decode"
	statusSummaryDecodeOther    = "status-summary-decode-other"
	statusSummaryDecodeArchived = 300
	statusSummaryDecodeLiveKey  = 3
	statusSummaryDecodeCmdBytes = 32768
)

// TestStatusSummaryWithoutDecodingHistory pins that a RepGroup's detailed
// status summary (counts plus memory, disk, walltime, cputime and start/end)
// is built without fully decoding any archived job, and that it is exactly the
// summary the full decode produced.
func TestStatusSummaryWithoutDecodingHistory(t *testing.T) {
	Convey("Given a RepGroup with a varied archived history, folded", t, func() {
		ctx := context.Background()
		tmpdir := t.TempDir()

		testDB, _, err := openStore(ctx, storeConfig{dbFile: filepath.Join(tmpdir, "queue.db"),
			dbBkFile: filepath.Join(tmpdir, "queue.db.bak"), deployment: internal.Development})
		So(err, ShouldBeNil)

		defer func() { So(testDB.close(ctx), ShouldBeNil) }()

		archivedKeys, err := seedStatusSummaryHistory(ctx, testDB, statusSummaryDecodeArchived,
			statusSummaryDecodeCmdBytes)
		So(err, ShouldBeNil)

		// the folder folds the history out of the in-memory overlay, which holds
		// about the last second's completions, into a segment, which is where
		// a RepGroup's history is read from.
		ls, ok := testDB.(*logStore)
		So(ok, ShouldBeTrue)
		So(ls.foldNow(), ShouldBeNil)

		want := fullDecodeCompleteJobStatus(inspectorOf(testDB), archivedKeys)
		So(want.Counts[JobStateComplete], ShouldEqual, statusSummaryDecodeArchived-1)
		So(want.Memory.NumDataValues(), ShouldEqual, statusSummaryDecodeArchived-1)
		So(want.StartTime.IsZero(), ShouldBeFalse)

		Convey("the detailed summary decodes none of it and matches the full decode exactly", func() {
			before := ls.archivedDecodeCount()
			allocated := allocatedBytes()

			got, errr := testDB.retrieveCompleteJobStatusByRepGroup(statusSummaryDecodeRepGroup, true)
			So(errr, ShouldBeNil)

			// a full decode that keeps its jobs allocates each record's whole
			// Cmd, so this also catches one that bypasses the decode counter
			perRecord := (allocatedBytes() - allocated) / statusSummaryDecodeArchived
			So(perRecord, ShouldBeLessThan, statusSummaryDecodeCmdBytes/2)

			So(ls.archivedDecodeCount()-before, ShouldEqual, 0)
			So(got, ShouldResemble, want)
		})

		Convey("the count-only summary still counts without decoding", func() {
			before := ls.archivedDecodeCount()

			got, errr := testDB.retrieveCompleteJobStatusByRepGroup(statusSummaryDecodeRepGroup, false)
			So(errr, ShouldBeNil)

			So(ls.archivedDecodeCount()-before, ShouldEqual, 0)
			So(got.Counts, ShouldResemble, want.Counts)
		})
	})
}

// seedStatusSummaryHistory adds and archives count jobs of the test RepGroup,
// each with a cmdBytes-long Cmd and its own usage figures, interleaved with
// another RepGroup's. One of them is then added again (to be re-run), so is live
// again, and the RepGroup also has a live-only job, so both must be left out of
// the summary. It returns the keys of the test RepGroup's jobs that are only
// archived.
func seedStatusSummaryHistory(ctx context.Context, testDB store, count, cmdBytes int) ([]string, error) {
	zone := time.FixedZone("summary", 3600)
	base := time.Date(2026, 9, 28, 10, 0, 0, 0, zone)
	padding := strings.Repeat("x", cmdBytes)

	jobs := make([]*Job, 0, 2*count)
	archivedKeys := make([]string, 0, count)

	var rerun *Job

	for i := range count {
		for _, rg := range []string{statusSummaryDecodeRepGroup, statusSummaryDecodeOther} {
			job := statusSummaryArchivedJob(rg, i, base, padding)
			jobs = append(jobs, job)

			switch {
			case rg != statusSummaryDecodeRepGroup:
			case i == statusSummaryDecodeLiveKey:
				rerun = statusSummaryArchivedJob(rg, i, base, padding)
				rerun.State = JobStateReady
			default:
				archivedKeys = append(archivedKeys, job.Key())
			}
		}
	}

	if _, err := testDB.storeNewJobsGuarded(ctx, jobs, false, nil); err != nil {
		return nil, err
	}

	if err := archiveJobsInStore(testDB, jobs); err != nil {
		return nil, err
	}

	liveOnly := testDBJob("echo status-summary-decode-live-only", statusSummaryDecodeRepGroup)
	if _, err := testDB.storeNewJobsGuarded(ctx, []*Job{rerun, liveOnly}, false, nil); err != nil {
		return nil, err
	}

	return archivedKeys, nil
}

// statusSummaryArchivedJob returns the i'th archived job of repGroup. Its usage
// figures vary with i, some are zero (so are not stored at all), and every 23rd
// has no start time, so the summary's handling of each is exercised.
func statusSummaryArchivedJob(repGroup string, i int, base time.Time, padding string) *Job {
	job := testDBJob("echo "+repGroup+" "+strconv.Itoa(i)+" "+padding, repGroup)
	job.State = JobStateComplete
	job.Exited = true
	job.PeakRAM = (i % 17) * 131
	job.PeakDisk = int64(i%5) * 3
	job.CPUtime = time.Duration(i%13)*time.Second + time.Duration(i)*time.Microsecond

	start := base.Add(time.Duration(i) * time.Second)
	job.EndTime = start.Add(time.Duration(i%11+1)*time.Minute + time.Duration(i)*time.Nanosecond)

	if i%23 != 0 {
		job.StartTime = start
	}

	return job
}

// allocatedBytes returns the bytes this process has allocated so far.
func allocatedBytes() uint64 {
	var stats runtime.MemStats
	runtime.ReadMemStats(&stats)

	return stats.TotalAlloc
}

// fullDecodeCompleteJobStatus is the detailed summary as it was built before
// the fix: each of the given keys' archived record, in key order, fully decoded
// and added with AddCompleteJob.
func fullDecodeCompleteJobStatus(inspector storeInspector, keys []string) *RepGroupStatus {
	summary := NewRepGroupStatus()

	for _, key := range slices.Sorted(slices.Values(keys)) {
		job, found, err := inspector.completeJob(key)
		So(err, ShouldBeNil)
		So(found, ShouldBeTrue)

		summary.AddCompleteJob(job)
	}

	return summary
}

// BenchmarkRepGroupStatusDetails measures the detailed status summary of a
// RepGroup with an archived history of 20KB-command jobs, the shape prodsim's
// portal jobs had, reporting full archived decodes per summary alongside the
// usual time and allocations.
func BenchmarkRepGroupStatusDetails(b *testing.B) {
	for _, archived := range []int{1000, 10000} {
		b.Run(strconv.Itoa(archived), func(b *testing.B) {
			benchRepGroupStatusDetails(b, archived)
		})
	}
}

func benchRepGroupStatusDetails(b *testing.B, archived int) {
	b.Helper()

	ctx := context.Background()
	tmpdir := b.TempDir()

	testDB, _, err := openStore(ctx, storeConfig{dbFile: filepath.Join(tmpdir, "queue.db"),
		dbBkFile: filepath.Join(tmpdir, "queue.db.bak"), deployment: internal.Development})
	if err != nil {
		b.Fatal(err)
	}

	defer func() {
		if errc := testDB.close(ctx); errc != nil {
			b.Fatal(errc)
		}
	}()

	if _, err = seedStatusSummaryHistory(ctx, testDB, archived, 20*1024); err != nil {
		b.Fatal(err)
	}

	// as TestStatusSummaryWithoutDecodingHistory does, read the history from
	// a segment, where the folder puts it.
	ls, ok := testDB.(*logStore)
	if !ok {
		b.Fatalf("store is a %T, not a log store", testDB)
	}

	if err = ls.foldNow(); err != nil {
		b.Fatal(err)
	}

	before := ls.archivedDecodeCount()

	for b.Loop() {
		if _, err = testDB.retrieveCompleteJobStatusByRepGroup(statusSummaryDecodeRepGroup, true); err != nil {
			b.Fatal(err)
		}
	}

	b.ReportMetric(float64(ls.archivedDecodeCount()-before)/float64(b.N), "decodes/op")
}
