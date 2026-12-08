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
	"fmt"
	"math"
	"math/rand/v2"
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

	// statusSummaryFullCmdBytes is the padding of the Cmds of the jobs whose
	// full details are read: 20KB, as prodsim's portal jobs had, so that 3
	// records fill a 64KiB segment block.
	statusSummaryFullCmdBytes = 20 * 1024

	// statusSummaryStartZoneMinutes is how many minutes ahead of UTC the zone
	// archived jobs start in is.
	statusSummaryStartZoneMinutes = 60

	// fullDetailsSmallCmdBytes is the length of the smaller Cmds of
	// BenchmarkRepGroupFullDetails' jobs, about production's.
	fullDetailsSmallCmdBytes = 1400

	// fullDetailsJobs jobs of fullDetailsRepGroups RepGroups make
	// BenchmarkRepGroupFullDetails' history, folded fullDetailsFoldEvery
	// completions at a time; it reads fullDetailsRepGroup's.
	fullDetailsJobs      = 1000
	fullDetailsRepGroups = 10
	fullDetailsFoldEvery = 5
	fullDetailsRepGroup  = "full-details-0"

	// statusSummaryEndZoneMinutes is how many minutes behind UTC the zone some
	// archived jobs end in is, unlike the one they started in.
	statusSummaryEndZoneMinutes = 330
)

const (
	// statusSummaryUnfacetedRG is the RepGroup of unfacetedJob's jobs.
	statusSummaryUnfacetedRG = "status-summary-unfaceted"

	// statusSummaryUnfacetedJobs is how many jobs seedUnfacetedHistory adds
	// of each kind.
	statusSummaryUnfacetedJobs = 3

	// statusSummaryMixedRG is the RepGroup of seedMixedFacetBlocks's jobs,
	// whose records with no facets are in statusSummaryMixedUnfacetedBlocks
	// blocks.
	statusSummaryMixedRG              = "status-summary-mixed"
	statusSummaryMixedUnfacetedBlocks = 2
)

const (
	// manySegsJobs is how many jobs BenchmarkRepGroupStatusManySegments'
	// rep group has, in the oldest of 1+manySegsOthers sealed segments, each
	// of the others holding manySegsOtherJobs jobs of another rep group.
	manySegsJobs      = 10000
	manySegsOthers    = 40
	manySegsOtherJobs = 2000

	// manySegsFoldEvery is how often a job of another rep group completes
	// and folds into the open segment during the "folding" benchmarks, as the
	// folder folds a busy manager's completions about once a second.
	manySegsFoldEvery = 5 * time.Millisecond

	manySegsRepGroup = "many-segs"
)

// manySegsFolder completes and folds one job of another rep group at a time
// into its store's open segment.
type manySegsFolder struct {
	s *logStore
	n int
}

// foldOne adds a job, archives it and folds it.
func (f *manySegsFolder) foldOne(ctx context.Context) error {
	f.n++

	job := testDBJob(fmt.Sprintf("echo %s folding %d", manySegsRepGroup, f.n), manySegsRepGroup+"-folding")
	if _, err := f.s.storeNewJobsGuarded(ctx, []*Job{job}, false, nil); err != nil {
		return err
	}

	if err := archiveJobsInStore(f.s, []*Job{job}); err != nil {
		return err
	}

	return f.s.foldNow()
}

// foldEvery calls foldOne every interval until the returned func is called,
// which waits for it to stop.
func (f *manySegsFolder) foldEvery(ctx context.Context, b *testing.B, interval time.Duration) func() {
	b.Helper()

	stop, done := make(chan struct{}), make(chan error, 1)

	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()

		for {
			select {
			case <-stop:
				done <- nil

				return
			case <-ticker.C:
				if err := f.foldOne(ctx); err != nil {
					done <- err

					return
				}
			}
		}
	}()

	return func() {
		close(stop)

		if err := <-done; err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkRepGroupStatusManySegments measures the status summary, with and
// without details, of a rep group whose jobs completed in the oldest of many
// sealed segments: quiet, and while other jobs complete and fold into the
// open segment, so that each query sees its open segment change, as a long
// query on a busy manager does.
func BenchmarkRepGroupStatusManySegments(b *testing.B) {
	ctx := context.Background()

	pauseFolder := func() bool { return false }
	logFoldHook.Store(&pauseFolder)

	defer logFoldHook.CompareAndSwap(&pauseFolder, nil)

	s, err := openLogStore(ctx, filepath.Join(b.TempDir(), "store"))
	if err != nil {
		b.Fatal(err)
	}

	defer func() {
		if errc := s.close(ctx); errc != nil {
			b.Fatal(errc)
		}
	}()

	if err = seedSealedRepGroup(ctx, s, manySegsRepGroup, manySegsJobs); err != nil {
		b.Fatal(err)
	}

	for i := range manySegsOthers {
		if err = seedSealedRepGroup(ctx, s, fmt.Sprintf("%s-other-%d", manySegsRepGroup, i), manySegsOtherJobs); err != nil {
			b.Fatal(err)
		}
	}

	folds := &manySegsFolder{s: s}
	if err = folds.foldOne(ctx); err != nil {
		b.Fatal(err)
	}

	for _, folding := range []bool{false, true} {
		for _, details := range []bool{false, true} {
			name := fmt.Sprintf("%s/details-%t", map[bool]string{false: "quiet", true: "folding"}[folding], details)

			b.Run(name, func(b *testing.B) {
				if folding {
					stop := folds.foldEvery(ctx, b, manySegsFoldEvery)
					defer stop()
				}

				for b.Loop() {
					if _, errr := s.retrieveCompleteJobStatusByRepGroup(manySegsRepGroup, details); errr != nil {
						b.Fatal(errr)
					}
				}
			})
		}
	}
}

// seedSealedRepGroup adds n jobs of repGroup to s, archives them, folds them
// and seals the open segment.
func seedSealedRepGroup(ctx context.Context, s *logStore, repGroup string, n int) error {
	jobs := make([]*Job, n)
	for i := range jobs {
		jobs[i] = testDBJob(fmt.Sprintf("echo %s %d", repGroup, i), repGroup)
	}

	if _, err := s.storeNewJobsGuarded(ctx, jobs, false, nil); err != nil {
		return err
	}

	if err := archiveJobsInStore(s, jobs); err != nil {
		return err
	}

	if err := s.foldNow(); err != nil {
		return err
	}

	return s.sealNow()
}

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
			statusSummaryDecodeCmdBytes, statusSummaryStartZoneMinutes, -statusSummaryEndZoneMinutes)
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

		// the summary needs only each record's usage, so like bbolt, which
		// skipped a record's Cmd bytes on its mmap, it must not read the
		// segment blocks that hold the records' specs: its cost would grow
		// with their Cmds.
		Convey("the detailed summary reads no record block, from the open segment or a sealed one", func() {
			blocks := ls.segs().blockReads.Load()

			got, errr := testDB.retrieveCompleteJobStatusByRepGroup(statusSummaryDecodeRepGroup, true)
			So(errr, ShouldBeNil)
			So(got, ShouldResemble, want)
			So(ls.segs().blockReads.Load()-blocks, ShouldEqual, 0)

			So(ls.sealNow(), ShouldBeNil)

			blocks = ls.segs().blockReads.Load()

			got, errr = testDB.retrieveCompleteJobStatusByRepGroup(statusSummaryDecodeRepGroup, true)
			So(errr, ShouldBeNil)
			So(got, ShouldResemble, want)
			So(ls.segs().blockReads.Load()-blocks, ShouldEqual, 0)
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

// TestStatusSummaryDetailsMatchFullDecode pins that the detailed summary's
// usage of each archived job, read from its segment's facets or, for one they
// hold none of, from its record, is what the full decode gives: after a
// restart rebuilds the open segment's facets from its fold frames, for times
// facets cannot hold, and for a job deleted while live, or archived again,
// while the summary is read.
func TestStatusSummaryDetailsMatchFullDecode(t *testing.T) {
	ctx := context.Background()

	Convey("Given a RepGroup's archived history, folded into the open segment", t, func() {
		s, _ := openTestLogStore(t, ctx)

		archivedKeys, err := seedStatusSummaryHistory(ctx, s, statusSummaryDecodeArchived, 0,
			statusSummaryStartZoneMinutes, -statusSummaryEndZoneMinutes)
		So(err, ShouldBeNil)
		So(s.foldNow(), ShouldBeNil)

		want := fullDecodeCompleteJobStatus(s, archivedKeys)

		Convey("after a restart, which replays its fold frames, the detailed summary matches the full decode, "+
			"reading no record block", func() {
			s = reopenLogStore(ctx, s)
			So(s.segs().segs, ShouldBeEmpty)

			blocks := s.segs().blockReads.Load()

			got, errr := s.retrieveCompleteJobStatusByRepGroup(statusSummaryDecodeRepGroup, true)
			So(errr, ShouldBeNil)
			So(got, ShouldResemble, want)
			So(s.segs().blockReads.Load()-blocks, ShouldEqual, 0)
		})
	})

	Convey("Given archived jobs of times facets cannot hold, a RepGroup of each, folded", t, func() {
		s, _ := openTestLogStore(t, ctx)
		keys := seedUnfacetedHistory(ctx, s)

		So(s.foldNow(), ShouldBeNil)

		Convey("the detailed summary of each matches the full decode, from the open segment or a sealed one",
			func() {
				for range 2 {
					for rg, rgKeys := range keys {
						got, errr := s.retrieveCompleteJobStatusByRepGroup(rg, true)
						So(errr, ShouldBeNil)
						So(got, ShouldResemble, fullDecodeCompleteJobStatus(s, rgKeys))
					}

					So(s.sealNow(), ShouldBeNil)
				}
			})
	})

	Convey("Given 2 archived jobs of times facets cannot hold, folded, the second added again", t, func() {
		s, _ := openTestLogStore(t, ctx)

		jobs := []*Job{unfacetedJob(0), unfacetedJob(1)}
		_, err := s.storeNewJobsGuarded(ctx, jobs, false, nil)
		So(err, ShouldBeNil)
		So(archiveJobsInStore(s, jobs), ShouldBeNil)
		So(s.foldNow(), ShouldBeNil)

		want := fullDecodeCompleteJobStatus(s, jobKeys(jobs))

		again := unfacetedJob(1)
		again.State = JobStateReady
		_, err = s.storeNewJobsGuarded(ctx, []*Job{again}, false, nil)
		So(err, ShouldBeNil)

		Convey("a detailed summary that reads the first's record, then finds the second no longer live, adds "+
			"the second's usage from its record", func() {
			summary := NewRepGroupStatus()

			err = s.viewHistory(statusSummaryUnfacetedRG, func(r *historyRead) error {
				keys, errk := r.repGroupKeys()
				if errk != nil {
					return errk
				}

				usages := r.newSegUsages(keys)

				for _, k := range keys {
					if errs := r.addStatus(summary, k, true, usages); errs != nil {
						return errs
					}
				}

				if errd := s.deleteLiveJobs(ctx, []string{again.Key()}); errd != nil {
					return errd
				}

				for _, k := range keys {
					if !r.s.liveKey(k) && k.String() == again.Key() {
						return r.addStatus(summary, k, true, usages)
					}
				}

				return nil
			})
			So(err, ShouldBeNil)
			So(summary, ShouldResemble, want)
		})
	})

	Convey("Given 2 archived jobs of times facets cannot hold, folded", t, func() {
		s, _ := openTestLogStore(t, ctx)

		jobs := []*Job{unfacetedJob(0), unfacetedJob(1)}
		_, err := s.storeNewJobsGuarded(ctx, jobs, false, nil)
		So(err, ShouldBeNil)
		So(archiveJobsInStore(s, jobs), ShouldBeNil)
		So(s.foldNow(), ShouldBeNil)

		Convey("a key read into the no-facets map, then archived again with other usage and folded, adds its "+
			"new record's usage", func() {
			summary := NewRepGroupStatus()
			again := unfacetedJob(1)

			err = s.viewHistory(statusSummaryUnfacetedRG, func(r *historyRead) error {
				keys, errk := r.repGroupKeys()
				if errk != nil {
					return errk
				}

				// the first key's usage reads both keys' records into the
				// no-facets map, the second's as it was then
				usages := r.newSegUsages(keys)
				second := keys[slices.IndexFunc(keys, func(k logKey) bool { return k.String() == again.Key() })]

				for _, k := range keys {
					if k != second {
						if errs := r.addStatus(summary, k, true, usages); errs != nil {
							return errs
						}
					}
				}

				if erra := archiveAgainWithUsage(ctx, s, again); erra != nil {
					return erra
				}

				return r.addStatus(summary, second, true, usages)
			})
			So(err, ShouldBeNil)
			So(summary, ShouldResemble, fullDecodeCompleteJobStatus(s, jobKeys(jobs)))
		})
	})

	Convey("Given a RepGroup of jobs with and without facets in blocks of each and of both, folded", t, func() {
		s, _ := openTestLogStore(t, ctx)
		keys, unfaceted := seedMixedFacetBlocks(ctx, s)

		Convey("the detailed summary reads only the blocks holding records with no facets, each once, and "+
			"matches the full decode, from the open segment or a sealed one", func() {
			for range 2 {
				want := unfacetedBlocks(s, unfaceted)
				So(want, ShouldEqual, statusSummaryMixedUnfacetedBlocks)

				blocks := s.segs().blockReads.Load()

				got, errr := s.retrieveCompleteJobStatusByRepGroup(statusSummaryMixedRG, true)
				So(errr, ShouldBeNil)
				So(s.segs().blockReads.Load()-blocks, ShouldEqual, want)
				So(got, ShouldResemble, fullDecodeCompleteJobStatus(s, keys))

				So(s.sealNow(), ShouldBeNil)
			}
		})
	})
}

// TestRepGroupFullDetailsFromSegments pins that a RepGroup's fully decoded
// archived jobs (the status web page's search, `wr status` showing every job)
// read from history segments are the jobs read before they were folded, and
// that of two RepGroups whose jobs completed interleaved, reading each reads
// only blocks holding its own records, but where the two meet: a query
// decompresses every block it reads whole, so a block shared with another
// RepGroup's records costs it their decompression too. It also pins that this
// holds only of a fold whose completions span blocks: each fold ends its
// block, so of folds small enough to fit in one, every RepGroup completing in
// them reads every block.
func TestRepGroupFullDetailsFromSegments(t *testing.T) {
	ctx := context.Background()

	Convey("Given two RepGroups' interleaved archived histories of 20KB Cmds, not yet folded", t, func() {
		pauseLogFolder()

		s, _ := openTestLogStore(t, ctx)

		_, err := seedStatusSummaryHistory(ctx, s, statusSummaryDecodeArchived, statusSummaryFullCmdBytes,
			statusSummaryStartZoneMinutes, -statusSummaryEndZoneMinutes)
		So(err, ShouldBeNil)

		read := func(rg string) ([]*Job, int64) {
			blocks := s.segs().blockReads.Load()

			jobs, errr := s.retrieveCompleteJobsByRepGroup(rg)
			So(errr, ShouldBeNil)

			return jobs, s.segs().blockReads.Load() - blocks
		}

		want, _ := read(statusSummaryDecodeRepGroup)
		wantOther, _ := read(statusSummaryDecodeOther)

		So(want, ShouldHaveLength, statusSummaryDecodeArchived-1)
		So(wantOther, ShouldHaveLength, statusSummaryDecodeArchived)
		So(distinctPaddedCmds(statusSummaryFullCmdBytes, want, wantOther), ShouldEqual,
			2*statusSummaryDecodeArchived-1)

		Convey("folded into the open segment in one fold, then sealed, each reads the same jobs, and the two "+
			"read no block twice but the one where their records meet", func() {
			So(s.foldNow(), ShouldBeNil)

			for range 2 {
				got, reads := read(statusSummaryDecodeRepGroup)
				So(got, ShouldResemble, want)

				gotOther, readsOther := read(statusSummaryDecodeOther)
				So(gotOther, ShouldResemble, wantOther)

				So(reads, ShouldBeGreaterThan, 1)
				So(readsOther, ShouldBeGreaterThan, 1)
				So(reads+readsOther, ShouldBeLessThanOrEqualTo, histBlockCount(s)+1)

				So(s.sealNow(), ShouldBeNil)
			}
		})
	})

	Convey("Given two RepGroups' jobs of 20KB Cmds completing in turn, one of each folded at a time", t, func() {
		pauseLogFolder()

		s, _ := openTestLogStore(t, ctx)

		const folds = 12

		base := time.Date(2026, 9, 28, 10, 0, 0, 0, time.UTC)
		padding := strings.Repeat("x", statusSummaryFullCmdBytes)

		pairs := make([][]*Job, folds)
		for i := range pairs {
			pairs[i] = []*Job{statusSummaryArchivedJob(statusSummaryDecodeRepGroup, i, base, padding),
				statusSummaryArchivedJob(statusSummaryDecodeOther, i, base, padding)}

			_, err := s.storeNewJobsGuarded(ctx, pairs[i], false, nil)
			So(err, ShouldBeNil)
		}

		for _, pair := range pairs {
			So(archiveJobsInStore(s, pair), ShouldBeNil)
			So(s.foldNow(), ShouldBeNil)
		}

		So(s.sealNow(), ShouldBeNil)

		Convey("each fold ends its block, which holds both RepGroups' records whatever their order, so reading "+
			"each RepGroup's full details reads every block", func() {
			So(histBlockCount(s), ShouldEqual, folds)

			for _, rg := range []string{statusSummaryDecodeRepGroup, statusSummaryDecodeOther} {
				blocks := s.segs().blockReads.Load()

				jobs, err := s.retrieveCompleteJobsByRepGroup(rg)
				So(err, ShouldBeNil)
				So(jobs, ShouldHaveLength, folds)
				So(s.segs().blockReads.Load()-blocks, ShouldEqual, folds)
			}
		})
	})
}

// seedStatusSummaryHistory adds and archives count jobs of the test RepGroup,
// each with a cmdBytes-long Cmd and its own usage figures, interleaved with
// another RepGroup's. One of them is then added again (to be re-run), so is live
// again, and the RepGroup also has a live-only job, so both must be left out of
// the summary. Jobs start in a zone startMinutes from UTC, and most end in one
// endMinutes from it, as jobs running across a change to or from summer time
// do; with the two different, the first to start (1) and the last to end (296
// of 300) are among those, so that the summary's times show it. It returns the
// keys of the test RepGroup's jobs that are only archived.
func seedStatusSummaryHistory(ctx context.Context, testDB store, count, cmdBytes, startMinutes,
	endMinutes int,
) ([]string, error) {
	endZone := time.FixedZone("summary-end", endMinutes*secondsPerMinute)
	zone := time.FixedZone("summary", startMinutes*secondsPerMinute)
	base := time.Date(2026, 9, 28, 10, 0, 0, 0, zone)
	padding := strings.Repeat("x", cmdBytes)

	jobs := make([]*Job, 0, 2*count)
	archivedKeys := make([]string, 0, count)

	var rerun *Job

	for i := range count {
		for _, rg := range []string{statusSummaryDecodeRepGroup, statusSummaryDecodeOther} {
			job := statusSummaryArchivedJob(rg, i, base, padding)
			if i%3 != 0 {
				job.EndTime = job.EndTime.In(endZone)
			}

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

// distinctPaddedCmds returns how many distinct Cmds jobs have of the form
// seedStatusSummaryHistory gives them, ending in padding of cmdBytes.
func distinctPaddedCmds(cmdBytes int, jobs ...[]*Job) int {
	padding := " " + strings.Repeat("x", cmdBytes)
	cmds := make(map[string]bool)

	for _, js := range jobs {
		for _, job := range js {
			if strings.HasSuffix(job.Cmd, padding) {
				cmds[job.Cmd] = true
			}
		}
	}

	return len(cmds)
}

// histBlockCount returns how many record blocks s's history segments, sealed
// and open, hold.
func histBlockCount(s *logStore) int64 {
	x := s.segs()

	n := 0
	for _, seg := range x.segs {
		n += len(seg.blocks)
	}

	if x.open != nil {
		x.open.mu.RLock()
		n += len(x.open.blocks)
		x.open.mu.RUnlock()
	}

	return int64(n)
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

// seedUnfacetedHistory adds and archives statusSummaryUnfacetedJobs jobs in a
// RepGroup for each kind of time a facets time does not hold, each with its
// own usage, and returns their keys by RepGroup.
func seedUnfacetedHistory(ctx context.Context, s *logStore) map[string][]string {
	end := time.Date(2026, 11, 30, 12, 0, 0, 0, time.FixedZone("unfaceted-end", -3600))
	kinds := map[string]func(i int) (time.Time, time.Time){
		"started-1600": func(i int) (time.Time, time.Time) {
			return time.Date(1600, 1, 1, 0, 0, i, 0, time.UTC), end
		},
		"started-2300": func(i int) (time.Time, time.Time) {
			start := time.Date(2300, 1, 1, 0, 0, i, 0, time.FixedZone("unfaceted-start", 7200))

			return start, start.Add(time.Hour)
		},
		// the start whose UnixNano is the one a facets start time holds a zero
		// start as
		"started-least-unixnano": func(int) (time.Time, time.Time) { return time.Unix(0, math.MinInt64), end },
		"never-started-or-ended": func(int) (time.Time, time.Time) { return time.Time{}, time.Time{} },
	}

	keys := make(map[string][]string, len(kinds))
	jobs := make([]*Job, 0, statusSummaryUnfacetedJobs*len(kinds))

	for rg, times := range kinds {
		for i := range statusSummaryUnfacetedJobs {
			job := testDBJob(fmt.Sprintf("echo %s %d", rg, i), rg)
			job.State, job.Exited = JobStateComplete, true
			job.StartTime, job.EndTime = times(i)
			job.PeakRAM, job.PeakDisk, job.CPUtime = 50*(i+1), int64(i+1), time.Duration(i+1)*time.Second

			jobs = append(jobs, job)
			keys[rg] = append(keys[rg], job.Key())
		}
	}

	_, err := s.storeNewJobsGuarded(ctx, jobs, false, nil)
	So(err, ShouldBeNil)
	So(archiveJobsInStore(s, jobs), ShouldBeNil)

	return keys
}

// unfacetedJob returns the i'th of a RepGroup's archived jobs, all started in
// 2300, which no facets time holds, each with its own usage.
func unfacetedJob(i int) *Job {
	job := testDBJob(fmt.Sprintf("echo unfaceted %d", i), statusSummaryUnfacetedRG)
	job.State, job.Exited = JobStateComplete, true
	job.StartTime = time.Date(2300, 1, 1, 0, 0, i, 0, time.FixedZone("unfaceted", 3600))
	job.EndTime = job.StartTime.Add(time.Duration(i+1) * time.Minute)
	job.PeakRAM, job.PeakDisk, job.CPUtime = 100+i, int64(7+i), time.Duration(i+3)*time.Second

	return job
}

// archiveAgainWithUsage adds job again, then archives it with usage unlike
// unfacetedJob's and folds it.
func archiveAgainWithUsage(ctx context.Context, s *logStore, job *Job) error {
	job.State = JobStateReady
	if _, err := s.storeNewJobsGuarded(ctx, []*Job{job}, false, nil); err != nil {
		return err
	}

	job.State, job.Exited = JobStateComplete, true
	job.PeakRAM, job.PeakDisk, job.CPUtime = 9999, 888, 77*time.Second

	if err := archiveJobsInStore(s, []*Job{job}); err != nil {
		return err
	}

	return s.foldNow()
}

// seedMixedFacetBlocks adds, archives and folds statusSummaryMixedRG's jobs
// a fold at a time, each fold ending its block: one of jobs with facets
// alone, one of both kinds, one of jobs with no facets (started in 2300)
// alone, then another of jobs with facets alone. It returns the keys of all
// of them and of those with no facets.
func seedMixedFacetBlocks(ctx context.Context, s *logStore) ([]string, []string) {
	start := time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)
	folds := [][]bool{{true, true, true}, {false, true, false}, {false, false}, {true, true}}

	var keys, unfaceted []string

	for f, faceted := range folds {
		jobs := make([]*Job, len(faceted))

		for i, hasFacets := range faceted {
			job := testDBJob(fmt.Sprintf("echo mixed %d %d", f, i), statusSummaryMixedRG)
			job.State, job.Exited = JobStateComplete, true
			job.StartTime = start.Add(time.Duration(10*f+i) * time.Minute)

			if !hasFacets {
				job.StartTime = time.Date(2300, 1, 1, 0, f, i, 0, time.UTC)
				unfaceted = append(unfaceted, job.Key())
			}

			job.EndTime = job.StartTime.Add(time.Duration(i+1) * time.Second)
			job.PeakRAM, job.PeakDisk, job.CPUtime = 10*(f+1)+i, int64(f+i), time.Duration(f+i+1)*time.Second
			jobs[i] = job
			keys = append(keys, job.Key())
		}

		_, err := s.storeNewJobsGuarded(ctx, jobs, false, nil)
		So(err, ShouldBeNil)
		So(archiveJobsInStore(s, jobs), ShouldBeNil)
		So(s.foldNow(), ShouldBeNil)
	}

	return keys, unfaceted
}

// unfacetedBlocks returns how many distinct record blocks of s's segments hold
// the history entries of keys.
func unfacetedBlocks(s *logStore, keys []string) int {
	type block struct {
		seg   *histSegment
		block uint32
	}

	blocks := make(map[block]bool)

	for _, key := range keys {
		k, err := parseLogKey(key)
		So(err, ShouldBeNil)

		ref, found := s.segs().lookup(k)
		So(found, ShouldBeTrue)

		blocks[block{seg: ref.seg, block: ref.entry.block}] = true
	}

	return len(blocks)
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
// usual time and allocations. Its "two-zones" cases end most jobs in a zone
// other than the one they started in, as jobs running across a change to or
// from summer time do: one whole-hour zone and one not, or two zones that are
// not whole hours (Adelaide's).
func BenchmarkRepGroupStatusDetails(b *testing.B) {
	for _, archived := range []int{1000, 10000} {
		b.Run(strconv.Itoa(archived), func(b *testing.B) {
			benchRepGroupStatusDetails(b, archived, statusSummaryStartZoneMinutes, statusSummaryStartZoneMinutes)
		})
	}

	b.Run("1000-two-zones", func(b *testing.B) {
		benchRepGroupStatusDetails(b, 1000, statusSummaryStartZoneMinutes, -statusSummaryEndZoneMinutes)
	})

	b.Run("1000-two-half-hour-zones", func(b *testing.B) {
		benchRepGroupStatusDetails(b, 1000, 570, 630) // +9:30 and +10:30
	})
}

func benchRepGroupStatusDetails(b *testing.B, archived, startMinutes, endMinutes int) {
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

	if _, err = seedStatusSummaryHistory(ctx, testDB, archived, 20*1024, startMinutes, endMinutes); err != nil {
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

// BenchmarkRepGroupFullDetails measures reading every archived job of one
// RepGroup fully decoded, as the status web page's search and `wr status`
// showing every job do, from history built as a manager builds it (see
// seedVariedHistory), of Cmds of about 1.4KB and of 20KB: cold, with none of
// its blocks in the store's cache of decompressed blocks, as the first query
// of a RepGroup reads them, and warm, as a repeated query does (spec D3).
func BenchmarkRepGroupFullDetails(b *testing.B) {
	for _, cmdBytes := range []int{fullDetailsSmallCmdBytes, statusSummaryFullCmdBytes} {
		b.Run(strconv.Itoa(cmdBytes), func(b *testing.B) {
			ctx := context.Background()
			tmpdir := b.TempDir()

			pauseFolder := func() bool { return false }
			logFoldHook.Store(&pauseFolder)

			defer logFoldHook.CompareAndSwap(&pauseFolder, nil)

			s, err := openLogStore(ctx, filepath.Join(tmpdir, "store"))
			if err != nil {
				b.Fatal(err)
			}

			defer func() {
				if errc := s.close(ctx); errc != nil {
					b.Fatal(errc)
				}
			}()

			if err = seedVariedHistory(ctx, s, fullDetailsJobs, fullDetailsRepGroups, cmdBytes, s.foldNow); err != nil {
				b.Fatal(err)
			}

			if err = s.sealNow(); err != nil {
				b.Fatal(err)
			}

			for _, cold := range []bool{true, false} {
				b.Run(map[bool]string{true: "cold", false: "warm"}[cold], func(b *testing.B) {
					for b.Loop() {
						if cold {
							b.StopTimer()
							dropHistBlocks(s)
							b.StartTimer()
						}

						if _, errr := s.retrieveCompleteJobsByRepGroup(fullDetailsRepGroup); errr != nil {
							b.Fatal(errr)
						}
					}
				})
			}
		})
	}
}

// seedVariedHistory adds count jobs, of groups RepGroups full-details-0
// (fullDetailsRepGroup) to full-details-<groups-1>, with Cmds of cmdBytes of
// path-like text from a vocabulary of 300 words, as real Cmds are more varied
// than padding but share much, then archives them in a seeded random
// interleaving of the RepGroups, calling fold after every
// fullDetailsFoldEvery, as the folder folds a manager's completions about
// once a second.
func seedVariedHistory(ctx context.Context, st store, count, groups, cmdBytes int, fold func() error) error {
	rng := rand.New(rand.NewPCG(1, 2)) //nolint:gosec // a reproducible test history
	text := variedCmdText(rng, 4*cmdBytes)
	per := count / groups
	base := time.Date(2026, 9, 28, 10, 0, 0, 0, time.UTC)
	byGroup := make([][]*Job, groups)
	all := make([]*Job, 0, count)

	for g := range byGroup {
		for i := range per {
			off := rng.IntN(len(text) - cmdBytes)
			job := testDBJob(fmt.Sprintf("echo %d %d %s", g, i, text[off:off+cmdBytes]),
				fmt.Sprintf("full-details-%d", g))
			job.State = JobStateComplete
			job.Exited = true
			job.PeakRAM = i % 977
			job.StartTime = base.Add(time.Duration(len(all)) * time.Second)
			job.EndTime = job.StartTime.Add(time.Minute)
			byGroup[g] = append(byGroup[g], job)
			all = append(all, job)
		}
	}

	if _, err := st.storeNewJobsGuarded(ctx, all, false, nil); err != nil {
		return err
	}

	next := make([]int, groups)

	for archived := 0; archived < len(all); {
		g := rng.IntN(groups)
		if next[g] == per {
			continue
		}

		job := byGroup[g][next[g]]
		next[g]++

		if _, err := st.archiveCompletion(job.Key(), job); err != nil {
			return err
		}

		if archived++; archived%fullDetailsFoldEvery == 0 {
			if err := fold(); err != nil {
				return err
			}
		}
	}

	return nil
}

// variedCmdText returns at least n bytes of path-like text: words of a
// vocabulary of 300, some followed by a number, joined by separators.
func variedCmdText(rng *rand.Rand, n int) string {
	const (
		vocabulary = 300
		alphabet   = "abcdefghijklmnopqrstuvwxyz"
	)

	words := make([]string, vocabulary)
	for i := range words {
		w := make([]byte, 3+rng.IntN(10))
		for j := range w {
			w[j] = alphabet[rng.IntN(len(alphabet))]
		}

		words[i] = string(w)
	}

	seps := []string{"/", " --", "_", ".", " ", "/", "="}

	var sb strings.Builder

	for sb.Len() < n {
		sb.WriteString(words[rng.IntN(vocabulary)])

		if rng.IntN(4) == 0 {
			sb.WriteString(strconv.Itoa(rng.IntN(100000)))
		}

		sb.WriteString(seps[rng.IntN(len(seps))])
	}

	return sb.String()
}

// dropHistBlocks empties s's cache of decompressed history blocks.
func dropHistBlocks(s *logStore) {
	c := s.segs().blocks

	c.mu.Lock()
	defer c.mu.Unlock()

	c.order.Init()
	clear(c.byN)
	c.size = 0
}
