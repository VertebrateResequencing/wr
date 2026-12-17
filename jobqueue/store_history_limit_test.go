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

// Item 2b.3's tests: a limited history status query reads only the records it
// returns, however much history its rep group has.

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"slices"
	"testing"
	"time"

	. "github.com/smartystreets/goconvey/convey"
	"github.com/ugorji/go/codec"
)

const (
	// histGrowRepGroup is the rep group whose history the limit tests grow,
	// from histGrowSmall to histGrowSmall*histGrowFactor completions, beside
	// histGrowOtherRepGroup's.
	histGrowRepGroup      = "grow"
	histGrowOtherRepGroup = "grow-other"
	histGrowSmall         = 300
	histGrowFactor        = 10

	// histGrowSegments is how many sealed segments the limit tests also grow
	// histGrowRepGroup's history over.
	histGrowSegments = 4
)

const (
	// histTiedJobs is how many completions the tied starts test has, started
	// at histTiedTimes different times, and histTiedLimit its query's limit, big enough that the selector's sort of
	// twice it is not an insertion sort, which is stable whatever it is asked.
	histTiedJobs  = 200
	histTiedLimit = 40
	histTiedTimes = 3
)

const (
	// histAllocSmall is how many completions the allocation test's smaller
	// rep group has.
	histAllocSmall = 2000
)

const (
	// histSpreadSegments is how many sealed segments the cache test spreads
	// histGrowRepGroup's histSpreadJobs completions a segment over, beside
	// histSpreadNoise rglookups a segment of other rep groups.
	histSpreadSegments = 8
	histSpreadJobs     = 40
	histSpreadNoise    = 5000

	// histSpreadCacheBytes is the footer cache the cache test gives the
	// store: less than two segments' rglookups of every rep group, but more
	// than what histGrowRepGroup's limited query needs of all of them.
	histSpreadCacheBytes = 128 << 10
)

const (
	// histEqRepGroup is the rep group of the equivalence test, histEqJobs how
	// many jobs complete in it, and histEqOtherRepGroup the rep group every
	// histEqAlsoEvery'th of them is added under again once complete.
	histEqRepGroup      = "eq"
	histEqOtherRepGroup = "eq-also"
	histEqJobs          = 90
	histEqAlsoEvery     = 4
)

// boltHistEqAnswersFile holds histEqAnswers of a bbolt store histEqSeed
// seeded, recorded when wr still had it.
const boltHistEqAnswersFile = "testdata/bolt/hist_eq_answers.json"

const (
	// histSegsPerSegment is how many completions of each of histGrowRepGroup
	// and histGrowOtherRepGroup each sealed segment of the across-segments
	// test holds, histSegsSmall how many segments its smaller history has, and
	// histSegsRepeats how many times it repeats a query to time it warm.
	histSegsPerSegment = 2000
	histSegsSmall      = 2
	histSegsRepeats    = 20

	// histSegsSlower is how many times as long as the smaller history's the
	// across-segments test lets a warm limit 1 query of 10 times the history
	// in 10 times the segments take: one that visits every key took 26 to 28
	// times as long (the 2g.3 gate failure of 2026-12-11).
	histSegsSlower = 5
)

func TestHistFacetsFromRecordKeyChecked(t *testing.T) {
	Convey("Given a sealed segment of 2 completions started in 1600, which have no facets", t, func() {
		dir := t.TempDir()
		complete := []historyFolded{segCompletion(0, segTestRepGroup, 1), segCompletion(1, segTestRepGroup, 2)}
		started := time.Date(1600, 1, 1, 0, 0, 0, 0, time.UTC)

		for i := range complete {
			complete[i].job.StartTime = started
		}

		writeSegment(dir, 1, complete, nil, nil, historyPos{})

		facetsOf := func(k logKey) (archivedJobFacets, error) {
			x, err := loadHistIndex(dir)
			So(err, ShouldBeNil)

			ref, found := x.lookup(k)
			So(found, ShouldBeTrue)

			return newHistFacetReader(x).facets(ref)
		}

		Convey("a key's facets are read from its record", func() {
			facets, err := facetsOf(complete[1].key)
			So(err, ShouldBeNil)
			So(facets.StartTime.Equal(started), ShouldBeTrue)
			So(facets.EndTime.Equal(complete[1].job.EndTime), ShouldBeTrue)
		})

		Convey("a footer naming the other key's record as a key's makes reading its facets corrupt", func() {
			damageSegment(dir, 1, func(data []byte) []byte {
				footer, _, _, err := readHistFooter(dir, 1)
				So(err, ShouldBeNil)
				So(footer.keys, ShouldHaveLength, 2)

				a, b := &footer.keys[0], &footer.keys[1]
				a.block, a.idx, b.block, b.idx = b.block, b.idx, a.block, a.idx

				return withFooter(data, footer.encode())
			})

			_, err := facetsOf(complete[0].key)
			So(err, ShouldWrap, errStoreCorrupt)
		})
	})
}

func TestHistoryLimitQueryZeroStarts(t *testing.T) {
	ctx := context.Background()

	Convey("Given 2 completions that never started, one ending at the zero time and one in 1700, folded", t,
		func() {
			s, _ := openTestLogStore(t, ctx)

			endless := testDBJob("echo zero start zero end", histEqRepGroup)
			ended := testDBJob("echo zero start ended 1700", histEqRepGroup)
			ended.EndTime = time.Date(1700, 1, 1, 0, 0, 0, 0, time.UTC)
			jobs := []*Job{ended, endless}

			_, err := s.storeNewJobsGuarded(ctx, jobs, false, nil)
			So(err, ShouldBeNil)

			for _, job := range jobs {
				job.State, job.Exited = JobStateComplete, true
			}

			So(archiveJobsInStore(s, jobs), ShouldBeNil)
			So(s.foldNow(), ShouldBeNil)

			Convey("limited queries put them in the order the full answer does, the zero end first, from the "+
				"open segment or a sealed one", func() {
				for range 2 {
					all, errr := s.retrieveCompleteJobsByRepGroup(histEqRepGroup)
					So(errr, ShouldBeNil)

					slices.SortStableFunc(all, func(a, b *Job) int {
						switch {
						case startedBefore(a.StartTime, a.EndTime, b.StartTime, b.EndTime):
							return -1
						case startedBefore(b.StartTime, b.EndTime, a.StartTime, a.EndTime):
							return 1
						default:
							return 0
						}
					})

					full := jobKeys(all)
					So(full, ShouldResemble, []string{endless.Key(), ended.Key()})

					for _, limit := range []int{1, 2} {
						page, errq := s.retrieveOldestCompleteJobsByRepGroup(histEqRepGroup, completeJobsQuery{
							group: func(*archivedJobFacets) (string, bool) { return allCompleteGroup, true },
							limit: func(string) int { return limit },
						})
						So(errq, ShouldBeNil)
						So(jobKeys(page.jobs), ShouldResemble, full[:limit])
					}

					So(s.sealNow(), ShouldBeNil)
				}
			})
		})
}

func TestHistoryLimitQueryTiedStarts(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey(fmt.Sprintf("Given %d completions, each started and ended at the same times as every %dth other, "+
		"folded and sealed", histTiedJobs, histTiedTimes), t, func() {
		s, _ := openTestLogStore(t, ctx)

		started := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
		jobs := make([]*Job, histTiedJobs)

		for i := range jobs {
			jobs[i] = testDBJob(fmt.Sprintf("echo tied %d", i), histEqRepGroup)
			jobs[i].StartTime = started.Add(time.Duration(i%histTiedTimes) * time.Second)
		}

		_, err := s.storeNewJobsGuarded(ctx, jobs, false, nil)
		So(err, ShouldBeNil)

		for _, job := range jobs {
			job.State, job.Exited = JobStateComplete, true
			job.EndTime = job.StartTime.Add(time.Minute)
		}

		So(archiveJobsInStore(s, jobs), ShouldBeNil)
		foldOverlay(s)

		Convey("a limited query returns the first in key order of those that started first, as the full "+
			"answer's stable sort puts them", func() {
			var keys []string

			for i, job := range jobs {
				if i%histTiedTimes == 0 {
					keys = append(keys, job.Key())
				}
			}

			slices.Sort(keys)

			page, errq := s.retrieveOldestCompleteJobsByRepGroup(histEqRepGroup, completeJobsQuery{
				group: func(*archivedJobFacets) (string, bool) { return allCompleteGroup, true },
				limit: func(string) int { return histTiedLimit },
			})
			So(errq, ShouldBeNil)
			So(jobKeys(page.jobs), ShouldResemble, keys[:histTiedLimit])
		})
	})
}

func TestHistFacetFrameWideFields(t *testing.T) {
	Convey("Given facets frames of one class and one entry, written with any block, index and class", t, func() {
		// frame returns a facets frame whose one entry has fields block, index
		// and class.
		frame := func(fields [3]uint64) []byte {
			b := (&histFacetCluster{classes: []histClass{{state: JobStateComplete}}}).encode()
			b = binary.AppendUvarint(b[:len(b)-1], 1)

			for _, v := range fields {
				b = binary.AppendUvarint(b, v)
			}

			for range 7 {
				b = binary.AppendVarint(b, 0)
			}

			return b
		}

		ok := [3]uint64{1, 2, 0}

		c, err := parseHistFacetCluster(frame(ok))
		So(err, ShouldBeNil)
		So(c.entries, ShouldHaveLength, 1)
		So(c.entries[0].block, ShouldEqual, 1)
		So(c.entries[0].idx, ShouldEqual, 2)
		So(c.entries[0].class, ShouldEqual, 0)

		Convey("one whose block, index or class is 2^32 or more is malformed", func() {
			for _, v := range []uint64{math.MaxUint32 + 1, math.MaxUint32 + 2, math.MaxUint64} {
				for field := range ok {
					wide := ok
					wide[field] = v

					_, err = parseHistFacetCluster(frame(wide))
					So(fmt.Sprintf("field %d of %d: %v", field, v, err), ShouldEqual,
						fmt.Sprintf("field %d of %d: %v", field, v, errHistFacetsMalformed))
				}
			}
		})

		Convey("one whose block, index or class is as wide as 32 bits still parses", func() {
			for field := range ok {
				wide := ok
				wide[field] = math.MaxUint32

				c, err = parseHistFacetCluster(frame(wide))
				So(err, ShouldBeNil)

				e := c.entries[0]
				So([3]uint64{uint64(e.block), uint64(e.idx), uint64(e.class)}, ShouldEqual, wide)
			}
		})
	})
}

func TestHistOpenFacetEntryOfRefRecord(t *testing.T) {
	Convey("Given an open segment whose key index names a completion of a key at block 1 index 3", t, func() {
		o := newHistOpen(t.TempDir(), 1)
		k := logKeyOf(testDBJob("echo open facets", histEqRepGroup))
		cl := histClass{state: JobStateComplete}
		o.foot.jobs[k] = histBuiltJob{seq: 2, block: 1, idx: 3, class: o.foot.class(cl), end: 7}

		Convey("its facets answer for a ref naming that record", func() {
			e, got, ok := o.facetEntry(k, histKeyEntry{key: k, seq: 2, block: 1, idx: 3})
			So(ok, ShouldBeTrue)
			So(got, ShouldResemble, cl)
			So(e.end, ShouldEqual, 7)
		})

		Convey("they do not answer for a ref naming an earlier record of the key, in another block or at "+
			"another index, which the newer one replaced since the ref was taken", func() {
			for _, entry := range []histKeyEntry{{key: k, seq: 1, block: 0, idx: 3}, {key: k, seq: 1, block: 1, idx: 2}} {
				_, _, ok := o.facetEntry(k, entry)
				So(ok, ShouldBeFalse)
			}
		})

		Convey("they do not answer for a record of unknown class", func() {
			o.foot.jobs[k] = histBuiltJob{seq: 2, block: 1, idx: 3, class: histClassUnknown}

			_, _, ok := o.facetEntry(k, histKeyEntry{key: k, seq: 2, block: 1, idx: 3})
			So(ok, ShouldBeFalse)
		})
	})
}

// histLimitCost is what one limited query of histGrowRepGroup read: the record
// blocks it read and the jobs it decoded in full, and what it answered.
type histLimitCost struct {
	blocks, decodes int64
	keys            []string
	counted         map[string]int
}

// histLimitQuery runs a query of histGrowRepGroup on s with limit, grouping
// by FailReason and keeping only those without one if cleanOnly, returning
// what it cost and answered.
func histLimitQuery(s *logStore, limit int, cleanOnly bool) histLimitCost {
	query := completeJobsQuery{
		group: func(f *archivedJobFacets) (string, bool) {
			return f.FailReason, !cleanOnly || f.FailReason == ""
		},
		limit: func(string) int { return limit },
	}

	blocks, decodes := s.segs().blockReads.Load(), s.archivedDecodeCount()

	page, err := s.retrieveOldestCompleteJobsByRepGroup(histGrowRepGroup, query)
	So(err, ShouldBeNil)

	return histLimitCost{
		blocks:  s.segs().blockReads.Load() - blocks,
		decodes: int64(s.archivedDecodeCount() - decodes), //nolint:gosec // a small count
		keys:    jobKeys(page.jobs),
		counted: page.counted,
	}
}

func TestHistoryLimitQueryIndependentOfHistory(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	for _, segments := range []int{0, 1, histGrowSegments} {
		Convey(fmt.Sprintf("Given rep group %s with %d completions, then %d times as many, in %d sealed segments, "+
			"or the open one for 0", histGrowRepGroup, histGrowSmall, histGrowFactor, segments), t, func() {
			small := histGrowStore(ctx, t, histGrowSmall, segments)
			big := histGrowStore(ctx, t, histGrowSmall*histGrowFactor, segments)

			Convey("a limit 1 query, of each of its two groups, reads and decodes only the 2 jobs it returns "+
				"at both sizes", func() {
				s, b := histLimitQuery(small, 1, false), histLimitQuery(big, 1, false)

				So(s.keys, ShouldHaveLength, 2)
				So(b.keys, ShouldHaveLength, 2)
				So(s.counted[""]+s.counted[FailReasonRAM], ShouldEqual, histGrowSmall)
				So(b.counted[""]+b.counted[FailReasonRAM], ShouldEqual, histGrowSmall*histGrowFactor)
				So(s.decodes, ShouldEqual, 2)
				So(b.decodes, ShouldEqual, 2)
				So(s.blocks, ShouldBeBetweenOrEqual, 1, 2)
				So(b.blocks, ShouldBeBetweenOrEqual, 1, 2)
			})

			Convey("a filtered query with a limit of 3, as an offset of 2 asks, reads and decodes only the 3 "+
				"jobs it returns at both sizes", func() {
				s, b := histLimitQuery(small, 3, true), histLimitQuery(big, 3, true)

				So(s.keys, ShouldHaveLength, 3)
				So(b.keys, ShouldHaveLength, 3)
				So(b.counted, ShouldHaveLength, 1)
				So(s.decodes, ShouldEqual, 3)
				So(b.decodes, ShouldEqual, 3)
				So(s.blocks, ShouldBeBetweenOrEqual, 1, 3)
				So(b.blocks, ShouldBeBetweenOrEqual, 1, 3)
			})

			Convey("the jobs it returns are the oldest-started", func() {
				b := histLimitQuery(big, 1, false)
				n := histGrowSmall * histGrowFactor
				oldest := []string{
					testDBJob(fmt.Sprintf("echo grow %d", n-1), histGrowRepGroup).Key(),
					testDBJob(fmt.Sprintf("echo grow %d", n-1-(n-1)%7), histGrowRepGroup).Key(),
				}

				slices.Sort(oldest)

				got := slices.Clone(b.keys)
				slices.Sort(got)

				So(got, ShouldResemble, oldest)
			})
		})
	}
}

// histGrowStore returns a log store holding n completions under
// histGrowRepGroup and 2n under histGrowOtherRepGroup, added at once, then
// archived interleaved, folded, and, unless segments is 0, archived and sealed
// a part at a time into that many segments, so that each later segment's
// completions are of jobs the first looked up. Job i of histGrowRepGroup
// started n-i seconds after start, so the oldest is its last; every 7th failed
// to exit 0 cleanly in the past, as its FailReason says.
func histGrowStore(ctx context.Context, t *testing.T, n, segments int) *logStore {
	t.Helper()

	s := openLogStoreIn(ctx, t.TempDir())

	Reset(func() { So(s.close(ctx), ShouldBeNil) })

	start := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	jobs := make([]*Job, 0, 3*n)

	for i := range n {
		for o := range 2 {
			other := testDBJob(fmt.Sprintf("echo grow other %d %d", i, o), histGrowOtherRepGroup)
			other.StartTime = start.Add(time.Duration(i) * time.Second)
			jobs = append(jobs, other)
		}

		job := testDBJob(fmt.Sprintf("echo grow %d", i), histGrowRepGroup)
		job.StartTime = start.Add(time.Duration(n-i) * time.Second)

		if i%7 == 0 {
			job.FailReason = FailReasonRAM
		}

		jobs = append(jobs, job)
	}

	_, err := s.storeNewJobsGuarded(ctx, jobs, false, nil)
	So(err, ShouldBeNil)

	for _, job := range jobs {
		job.State, job.Exited = JobStateComplete, true
		job.EndTime = job.StartTime.Add(time.Minute)
	}

	parts := max(segments, 1)
	per := (len(jobs) + parts - 1) / parts

	for part := range parts {
		So(archiveJobsInStore(s, jobs[min(part*per, len(jobs)):min((part+1)*per, len(jobs))]), ShouldBeNil)
		So(s.foldNow(), ShouldBeNil)

		if segments > 0 {
			So(s.sealNow(), ShouldBeNil)
		}
	}

	return s
}

func TestHistoryLimitQueryFooterCache(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a rep group in every one of many sealed segments, and a footer cache too small for every "+
		"segment's rglookups", t, func() {
		old := histFooterCacheBytes
		histFooterCacheBytes = histSpreadCacheBytes

		Reset(func() { histFooterCacheBytes = old })

		cfg, _ := logStoreOpenConfig(t)
		s, err := openLogStoreLocked(ctx, cfg)
		So(err, ShouldBeNil)
		So(s.close(ctx), ShouldBeNil)

		writeSpreadSegments(cfg.dbFile)

		result := openLogStoreBounded(ctx, cfg)
		So(result.err, ShouldBeNil)

		s = result.s

		Convey("a limited query repeated reads no footer section from disk the second time", func() {
			first := histLimitQuery(s, 1, false)
			So(first.counted[""], ShouldEqual, histSpreadSegments*histSpreadJobs)
			So(first.keys, ShouldResemble, []string{testDBJob("echo spread 0 0", histGrowRepGroup).Key()})

			reads := s.segs().footers.reads.Load()
			again := histLimitQuery(s, 1, false)

			So(again.keys, ShouldResemble, first.keys)
			So(s.segs().footers.reads.Load()-reads, ShouldEqual, 0)
		})
	})
}

// writeSpreadSegments writes sealed segments 1 to histSpreadSegments into dir,
// each holding histSpreadJobs completions under histGrowRepGroup, started
// later in each later segment, and histSpreadNoise rglookups of keys under
// other rep groups.
func writeSpreadSegments(dir string) {
	start := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	seq := uint64(0)
	failed := 0

	for n := range histSpreadSegments {
		w, err := createHistSegment(dir, uint32(n+1), new(codec.BincHandle))
		So(err, ShouldBeNil)

		for i := range histSpreadNoise {
			seq++
			noise := testDBJob(fmt.Sprintf("echo noise %d %d", n, i), histGrowOtherRepGroup)

			k, errk := parseLogKey(noise.Key())
			if errk != nil || w.addLookup(fmt.Sprintf("noise%d", i%50), k, seq) != nil {
				failed++
			}
		}

		for i := range histSpreadJobs {
			seq++
			job := testDBArchivedJob(fmt.Sprintf("echo spread %d %d", n, i), histGrowRepGroup, start)
			job.StartTime = start.Add(time.Duration(n*histSpreadJobs+i) * time.Second)
			job.EndTime = job.StartTime.Add(time.Second)

			k, errk := parseLogKey(job.Key())
			c := historyFolded{key: k, seq: seq, job: job}

			if errk != nil || w.addLookup(histGrowRepGroup, k, seq) != nil || w.addCompletion(&c) != nil {
				failed++
			}
		}

		So(failed, ShouldEqual, 0)
		So(w.seal(historyPos{}), ShouldBeNil)
	}
}

// histLimitQueryBytes returns the bytes a limit 1 query of s allocates, after
// one that warms s's caches, counting only what the query allocates, not what
// other goroutines allocate meanwhile (see bytesAllocatedBy).
func histLimitQueryBytes(s *logStore) uint64 {
	histLimitQuery(s, 1, false)

	return bytesAllocatedBy(func() { histLimitQuery(s, 1, false) })
}

// histSegsCost is what limit 1 queries of histGrowRepGroup cost on one store:
// the first's answer, record blocks and footer sections read and decodes,
// and the fastest of histSegsRepeats more.
type histSegsCost struct {
	first    histLimitCost
	sections int64
	warm     time.Duration
}

// histSegsMeasure returns what limit 1 queries of histGrowRepGroup cost on s.
func histSegsMeasure(s *logStore) histSegsCost {
	sections := s.segs().footers.reads.Load()
	cost := histSegsCost{first: histLimitQuery(s, 1, false)}

	cost.sections = s.segs().footers.reads.Load() - sections

	for range histSegsRepeats {
		began := time.Now()

		histLimitQuery(s, 1, false)

		if d := time.Since(began); cost.warm == 0 || d < cost.warm {
			cost.warm = d
		}
	}

	return cost
}

func TestHistoryLimitQueryAcrossSegments(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()
	big := histSegsSmall * histGrowFactor

	Convey(fmt.Sprintf("Given rep group %s with %d completions in %d sealed segments, then %d in %d, each "+
		"store reopened", histGrowRepGroup, histSegsSmall*histSegsPerSegment, histSegsSmall,
		big*histSegsPerSegment, big), t, func() {
		small := histSegsMeasure(histSegsStore(ctx, t, histSegsSmall, histSegsPerSegment))
		large := histSegsMeasure(histSegsStore(ctx, t, big, histSegsPerSegment))

		for _, c := range []struct {
			name string
			cost histSegsCost
		}{{"small", small}, {"10x history, 10x segments", large}} {
			t.Logf("%-26s counted=%d decodes=%d blocks=%d coldSections=%d warm=%v", c.name,
				c.cost.first.counted[""], c.cost.first.decodes, c.cost.first.blocks, c.cost.sections,
				c.cost.warm)
		}

		Convey("a limit 1 query counts every completion and returns the oldest-started at both sizes", func() {
			So(small.first.counted, ShouldResemble, map[string]int{"": histSegsSmall * histSegsPerSegment})
			So(large.first.counted, ShouldResemble, map[string]int{"": big * histSegsPerSegment})
			So(small.first.keys, ShouldResemble, []string{testDBJob("echo segs 0 0", histGrowRepGroup).Key()})
			So(large.first.keys, ShouldResemble, small.first.keys)
		})

		Convey("a cold limit 1 query reads no more record blocks, decodes and footer sections at 10x the "+
			"history in 10x the segments", func() {
			So(small.first.decodes, ShouldEqual, 1)
			So(large.first.decodes, ShouldEqual, 1)
			So(large.first.blocks, ShouldBeLessThanOrEqualTo, small.first.blocks)
			So(large.sections, ShouldBeLessThanOrEqualTo, small.sections)
		})

		Convey(fmt.Sprintf("a warm limit 1 query takes under %d times as long at 10x the history in 10x the "+
			"segments", histSegsSlower), func() {
			So(large.warm, ShouldBeLessThan, histSegsSlower*small.warm)
		})
	})
}

// histSegsStore returns a reopened log store, so with its footer cache cold,
// as a restarted manager's is, whose sealed segments each hold perSeg
// completions of histGrowRepGroup and perSeg of histGrowOtherRepGroup.
func histSegsStore(ctx context.Context, t *testing.T, segments, perSeg int) *logStore {
	t.Helper()

	dir := t.TempDir()
	s := openLogStoreIn(ctx, dir)
	start := time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC)

	for n := range segments {
		jobs := make([]*Job, 0, 2*perSeg)

		for i := range perSeg {
			at := start.Add(time.Duration(n*perSeg+i) * time.Second)

			job := testDBJob(fmt.Sprintf("echo segs %d %d", n, i), histGrowRepGroup)
			job.StartTime = at

			other := testDBJob(fmt.Sprintf("echo segs other %d %d", n, i), histGrowOtherRepGroup)
			other.StartTime = at

			jobs = append(jobs, job, other)
		}

		_, err := s.storeNewJobsGuarded(ctx, jobs, false, nil)
		So(err, ShouldBeNil)

		for _, job := range jobs {
			job.State, job.Exited = JobStateComplete, true
			job.EndTime = job.StartTime.Add(time.Minute)
		}

		So(archiveJobsInStore(s, jobs), ShouldBeNil)
		So(s.foldNow(), ShouldBeNil)
		So(s.sealNow(), ShouldBeNil)
	}

	So(s.close(ctx), ShouldBeNil)

	s = openLogStoreIn(ctx, dir)

	Reset(func() { So(s.close(ctx), ShouldBeNil) })

	So(len(s.segs().segs), ShouldEqual, segments)

	return s
}

func TestHistoryLimitQueryAllocationIndependentOfHistory(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey(fmt.Sprintf("Given sealed rep group %s with %d completions, then %d times as many",
		histGrowRepGroup, histAllocSmall, histGrowFactor), t, func() {
		small := histGrowStore(ctx, t, histAllocSmall, 1)
		big := histGrowStore(ctx, t, histAllocSmall*histGrowFactor, 1)

		Convey("a limit 1 query allocates less than twice as much at the bigger size", func() {
			So(histLimitQueryBytes(big), ShouldBeLessThan, 2*histLimitQueryBytes(small))
		})
	})
}

func TestHistoryLimitQueryMatchesBolt(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given what a bbolt store answered with jobs of varied facets archived in it", t, func() {
		want := boltHistEqAnswers()

		for _, variant := range []string{"open", "sealed", "half sealed", "reopened open"} {
			Convey("a log store holding the same in an "+variant+" segment answers every limited query the "+
				"same", func() {
				dir := t.TempDir()
				s := openLogStoreIn(ctx, dir)
				closed := false

				Reset(func() {
					if !closed {
						So(s.close(ctx), ShouldBeNil)
					}
				})

				histEqSeed(ctx, s, func() {
					So(s.foldNow(), ShouldBeNil)

					if variant == "half sealed" {
						So(s.sealNow(), ShouldBeNil)
					}
				})

				So(s.foldNow(), ShouldBeNil)

				if variant == "sealed" {
					So(s.sealNow(), ShouldBeNil)
				}

				if variant == "reopened open" {
					closed = true

					So(s.close(ctx), ShouldBeNil)

					s = openLogStoreIn(ctx, dir)
					closed = false
				}

				So(histEqAnswers(s), ShouldResemble, want)
			})
		}
	})
}

// boltHistEqAnswers returns the answers in boltHistEqAnswersFile.
func boltHistEqAnswers() map[string]string {
	content, err := os.ReadFile(boltHistEqAnswersFile)
	So(err, ShouldBeNil)

	var answers map[string]string

	So(json.Unmarshal(content, &answers), ShouldBeNil)

	return answers
}

// histEqSeed adds and archives the equivalence test's jobs in s in halves,
// calling between after the first, then adds every histEqAlsoEvery'th under
// histEqOtherRepGroup.
func histEqSeed(ctx context.Context, s store, between func()) {
	jobs := histEqJobsOf()

	for half, part := range [][]*Job{jobs[:histEqJobs/2], jobs[histEqJobs/2:]} {
		_, err := s.storeNewJobsGuarded(ctx, part, false, nil)
		So(err, ShouldBeNil)

		for _, job := range part {
			job.State, job.Exited = JobStateComplete, true
		}

		So(archiveJobsInStore(s, part), ShouldBeNil)

		if half == 0 {
			between()
		}
	}

	also := make([]*Job, 0, histEqJobs/histEqAlsoEvery+1)

	for i := 0; i < histEqJobs; i += histEqAlsoEvery {
		also = append(also, testDBJob(fmt.Sprintf("echo eq %d", i), histEqOtherRepGroup))
	}

	_, err := s.storeNewJobsGuarded(ctx, also, false, nil)
	So(err, ShouldBeNil)
}

// histEqJobsOf returns the equivalence test's jobs: of varied classes, many
// starting at the same time, one starting in 2300, one lost job starting at the
// zero time and one ending in 2300 that shares its StartTime with two others,
// whose times UnixNano cannot hold.
func histEqJobsOf() []*Job {
	start := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	reasons := []string{"", FailReasonRAM, FailReasonTime}
	jobs := make([]*Job, histEqJobs)

	for i := range jobs {
		job := testDBJob(fmt.Sprintf("echo eq %d", i), histEqRepGroup)
		job.StartTime = start.Add(time.Duration(i/3) * time.Second)
		job.EndTime = job.StartTime.Add(time.Duration(i%5) * time.Second)
		job.FailReason = reasons[i%len(reasons)]
		job.Exitcode = i % 2
		job.Lost = i%7 == 0
		jobs[i] = job
	}

	jobs[10].StartTime = time.Date(2300, 1, 1, 0, 0, 0, 0, time.UTC)
	jobs[11].StartTime = time.Time{}
	jobs[11].Lost = true
	jobs[13].EndTime = time.Date(2300, 1, 1, 0, 0, 0, 0, time.UTC)

	return jobs
}

// histEqAnswers returns s's answer to each equivalence query of each rep group
// and limit, as text.
func histEqAnswers(s historyQuerier) map[string]string {
	answers := make(map[string]string)

	for name, group := range histEqQueries() {
		for _, rg := range []string{histEqRepGroup, histEqOtherRepGroup} {
			for _, limit := range []int{0, 1, 2, 5, histEqJobs} {
				page, err := s.retrieveOldestCompleteJobsByRepGroup(rg, completeJobsQuery{
					group: group,
					limit: func(string) int { return limit },
				})

				key := fmt.Sprintf("%s %s %d", name, rg, limit)
				answers[key] = fmt.Sprint(jobKeys(page.jobs), page.counted, page.fetched, err)
			}
		}
	}

	return answers
}

// histEqQueries are the equivalence test's groupers, by name.
func histEqQueries() map[string]func(*archivedJobFacets) (string, bool) {
	return map[string]func(*archivedJobFacets) (string, bool){
		"one group": func(*archivedJobFacets) (string, bool) { return allCompleteGroup, true },
		"by fail reason and exit code": func(f *archivedJobFacets) (string, bool) {
			return fmt.Sprintf("%s.%d.%s.%v", f.State, f.Exitcode, f.FailReason, f.Lost), true
		},
		"clean only": func(f *archivedJobFacets) (string, bool) {
			return allCompleteGroup, f.FailReason == "" && f.Exitcode == 0
		},
	}
}

func TestHistFacetClusterParse(t *testing.T) {
	Convey("A facets frame parses back to what was encoded, and gives each entry's facets", t, func() {
		c := testFacetCluster()

		got, err := parseHistFacetCluster(c.encode())
		So(err, ShouldBeNil)
		So(got, ShouldResemble, c)

		start, end := time.Unix(0, -5).In(time.FixedZone("", 3600)), time.Unix(0, 7).In(time.FixedZone("", -330*60))

		facets, ok := got.facets(16, 0)
		So(ok, ShouldBeTrue)
		So(facets, ShouldResemble, archivedJobFacets{StartTime: start, EndTime: end,
			State: JobStateBuried, Exitcode: -3, FailReason: FailReasonRAM, Lost: true})

		e, cl, ok := got.classified(16, 0)
		So(ok, ShouldBeTrue)
		So(e.completeUsage(cl), ShouldResemble, completeJobUsage{PeakRAM: 131, PeakDisk: 3, StartTime: start,
			EndTime: end, CPUtime: 2 * time.Second, State: JobStateBuried})

		facets, ok = got.facets(31, 3)
		So(ok, ShouldBeTrue)
		So(facets.StartTime, ShouldResemble, time.Time{})

		_, ok = got.facets(16, 4)
		So(ok, ShouldBeFalse)

		_, ok = got.facets(16, 1)
		So(ok, ShouldBeFalse)
	})

	Convey("A facets frame is refused as malformed", t, func() {
		malformed := map[string]func(c *histFacetCluster){
			"with entries out of order":           func(c *histFacetCluster) { c.entries[0].block = 40 },
			"with an entry twice":                 func(c *histFacetCluster) { c.entries[1] = c.entries[0] },
			"with a class it lacks":               func(c *histFacetCluster) { c.entries[2].class = 2 },
			"with no type byte":                   nil,
			"with a byte after its end":           nil,
			"cut short":                           nil,
			"claiming too many entries":           nil,
			"of a fold frame's type":              nil,
			"with fewer classes than it names":    func(c *histFacetCluster) { c.classes = c.classes[:1] },
			"with a zone a flat time cannot keep": func(c *histFacetCluster) { c.entries[0].startZone = 1 << 13 },
		}

		encoded := testFacetCluster().encode()
		raw := map[string][]byte{
			"with no type byte":         encoded[1:],
			"with a byte after its end": append(slices.Clone(encoded), 0),
			"cut short":                 encoded[:len(encoded)-1],
			"claiming too many entries": binary.AppendUvarint([]byte{histRecFacets, 0}, 1<<40),
			"of a fold frame's type":    append([]byte{histRecFold}, encoded[1:]...),
		}

		for name, change := range malformed {
			b := raw[name]

			if change != nil {
				c := testFacetCluster()
				change(c)
				b = c.encode()
			}

			_, err := parseHistFacetCluster(b)
			So(fmt.Sprintf("%s: %v", name, err), ShouldEqual, name+": "+errHistFacetsMalformed.Error())
		}
	})
}

// FuzzHistFacetCluster: parsing any bytes never panics, and a facets frame
// that parses encodes back to bytes that parse to it.
func FuzzHistFacetCluster(f *testing.F) {
	encoded := testFacetCluster().encode()

	f.Add(encoded)
	f.Add((&histFacetCluster{}).encode())
	f.Add(encoded[:len(encoded)/2])
	f.Add([]byte{})
	f.Add(binary.AppendUvarint([]byte{histRecFacets, 0}, 1<<40))

	f.Fuzz(func(t *testing.T, b []byte) {
		c, err := parseHistFacetCluster(b)
		if err != nil {
			return
		}

		again, err := parseHistFacetCluster(c.encode())
		if err != nil || fmt.Sprint(again) != fmt.Sprint(c) {
			t.Fatalf("facets frame %v did not round-trip: %v, %v", c, again, err)
		}
	})
}

// testFacetCluster returns a facets frame with two classes, an entry of each,
// one zoned with usage and one that never started, and one of no class.
func testFacetCluster() *histFacetCluster {
	return &histFacetCluster{
		classes: []histClass{
			{state: JobStateComplete},
			{state: JobStateBuried, exitcode: -3, failReason: FailReasonRAM, lost: true},
		},
		entries: []histFacetEntry{
			{block: 16, idx: 0, class: 1, start: -5, end: 7, startZone: 60, endZone: -330,
				usage: histUsage{ram: 131, disk: 3, cpu: int64(2 * time.Second)}},
			{block: 16, idx: 4, class: histClassUnknown, start: 1, end: 2},
			{block: 31, idx: 2, class: 0, start: math.MaxInt64, end: math.MinInt64},
			{block: 31, idx: 3, class: 0, start: histZeroNano, end: 9},
		},
	}
}
