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

// Spec D2's tests: sealed history segments, their footers and trailers, and
// the in-memory index the store loads from them when it opens.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/VertebrateResequencing/wr/jobqueue/wal"
	"github.com/VertebrateResequencing/wr/limiter"
	. "github.com/smartystreets/goconvey/convey"
	"github.com/ugorji/go/codec"
)

const (
	// segTestSealJobs is how many jobs test 1 completes, and
	// segTestSealBytes the histSegmentBytes it seals at.
	segTestSealJobs  = 10_000
	segTestSealBytes = 1 << 20

	// segTestBigJobs is how many jobs of segTestBigCmd byte commands the open
	// segment memory test folds.
	segTestBigJobs = 2000
	segTestBigCmd  = 16 << 10

	// segTestBigAdd is how many of them each add stores, keeping each add's
	// block, which the store's read buffers keep the size of, small.
	segTestBigAdd = 50

	// segTestRepGroup is the rep group of the jobs segment tests complete,
	// and segTestLookupGroup one only rglookups name.
	segTestRepGroup    = "segrg"
	segTestLookupGroup = "lookedup"

	// segTestKeys is how many keys test 5 indexes, and segTestKeySegments
	// over how many segments.
	segTestKeys        = 1_000_000
	segTestKeySegments = 4

	// segTestKeyIndexMax is the most heap test 5's key index may take: 100MB
	// at 2.15M keys, scaled to 1M.
	segTestKeyIndexMax = 47 << 20

	// segTestFooterKeys is how many keys the footer memSize test's segment
	// holds: enough that each key's few dozen bytes far outweigh heap noise.
	segTestFooterKeys = 200_000

	// segTestFooterSlack is the divisor of the footer's heap growth that
	// memSize may differ from it by: 1%.
	segTestFooterSlack = 100

	// segTestBigFooterKeys is how many keys the footer cache test's oversized
	// segment holds: enough that its footer outweighs two of one key.
	segTestBigFooterKeys = 20

	// segTestBarrierWait is how long a footer read waits for the other
	// concurrent read to start: far longer than starting a goroutine takes.
	segTestBarrierWait = 10 * time.Second
)

// errSegTestBarrier is a footer read's error when the other concurrent read
// never started.
var errSegTestBarrier = errors.New("the other read never started")

// segTestEnd is the end time of the first job segment tests complete; each
// later one ends a second later.
var segTestEnd = time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC) //nolint:gochecknoglobals // a test constant

const (
	// segRevA, segRevB and segRevC are the dep groups
	// TestHistSegmentReverseDeps's job depends on.
	segRevA = "segRevA"
	segRevB = "segRevB"
	segRevC = "segRevC"

	// segRevSeqOrder and segRevLaterFirst are the orders
	// TestHistSegmentReverseDeps writes two completions of its job in.
	segRevSeqOrder = "seq order"

	// histSiblingSegments is the last segment TestHistIndex adds to copies of
	// its index, one after another, so the copies' slices pass several
	// capacities.
	histSiblingSegments = 12
	segRevLaterFirst    = "later completion first"
)

// segDamage is a way of damaging a sealed segment.
type segDamage struct {
	name   string
	damage func(data []byte) []byte
}

// segDamages are the ways a sealed segment can be damaged that make the store
// holding it corrupt.
var segDamages = []segDamage{ //nolint:gochecknoglobals // a test table
	{"its trailer CRC damaged", func(data []byte) []byte {
		data[len(data)-12] ^= 0xff

		return data
	}},
	{"its trailer magic damaged", func(data []byte) []byte {
		data[len(data)-1] ^= 0xff

		return data
	}},
	{"its footer offset damaged", func(data []byte) []byte {
		data[len(data)-histTrailerLen] ^= 0x01

		return data
	}},
	{"a byte of its footer damaged", func(data []byte) []byte {
		data[len(data)-histTrailerLen-3] ^= 0xff

		return data
	}},
	{"its last byte cut off", func(data []byte) []byte { return data[:len(data)-1] }},
	{"less than a trailer left", func(data []byte) []byte { return data[:histTrailerLen-1] }},
	{"a valid trailer naming its first block", func(data []byte) []byte { return withTrailerOffset(data, 0) }},
	{"a valid trailer naming the middle of its footer", func(data []byte) []byte {
		before, _ := segTrailer(data)

		return withTrailerOffset(data, uint64(len(before))+3)
	}},
	{"bytes between its footer and its trailer", func(data []byte) []byte {
		before, footer := segTrailer(data)
		out := append(wal.AppendFrame(slices.Clone(before), footer), 0)

		return append(out, histTrailer(uint64(len(before)))...)
	}},
	{"a whole footer frame that is not a footer", func(data []byte) []byte {
		_, footer := segTrailer(data)

		return withFooter(data, append(slices.Clone(footer), 0))
	}},
}

// TestHistSegmentFolderSealsByAge checks that the folder seals its open
// segment once its first record is histSegmentAge old, whether or not a fold
// then reads anything new, and not before.
func TestHistSegmentFolderSealsByAge(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given 10 completions folded into the open segment, with histSegmentAge 1h", t, func() {
		pauseLogFolder()
		logHistSegmentAge.Store(int64(time.Hour))

		Reset(func() { logHistSegmentAge.Store(0) })

		s, dir := openTestLogStore(t, ctx)
		jobs := testLogJobs("seal age", segTestRepGroup, 10)

		_, err := s.storeNewJobsGuarded(ctx, jobs, false, nil)
		So(err, ShouldBeNil)
		So(archiveConcurrently(s, jobs, segTestEnd), ShouldBeNil)
		So(s.foldNow(), ShouldBeNil)
		So(s.foldNow(), ShouldBeNil)

		numbers, err := histSegmentNumbers(dir)
		So(err, ShouldBeNil)
		So(numbers, ShouldBeEmpty)

		Convey("once it is that old, the next fold seals it, though it reads nothing new", func() {
			logHistSegmentAge.Store(int64(time.Nanosecond))
			So(s.foldNow(), ShouldBeNil)

			numbers, err = histSegmentNumbers(dir)
			So(err, ShouldBeNil)
			So(numbers, ShouldResemble, []uint32{1})
			So(overlayEmpty(s), ShouldBeTrue)
		})
	})
}

// TestHistSegmentNotForNoHistory checks that a fold of records that make no
// history, such as limit groups', starts no open segment, so that the folder
// of a store with no history to fold seals no empty segments.
func TestHistSegmentNotForNoHistory(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a log store with limit groups stored and folded, then sealed", t, func() {
		pauseLogFolder()

		s, dir := openTestLogStore(t, ctx)

		_, _, err := s.storeLimitGroups(map[string]*limiter.GroupData{"seglimit": limiter.NewCountGroupData(5)})
		So(err, ShouldBeNil)

		foldOverlay(s)

		Convey("it holds no history segment", func() {
			numbers, errn := histSegmentNumbers(dir)
			So(errn, ShouldBeNil)
			So(numbers, ShouldBeEmpty)

			tmps, errg := filepath.Glob(filepath.Join(dir, "*"+histFileExt+storeTmpExt))
			So(errg, ShouldBeNil)
			So(tmps, ShouldBeEmpty)
		})
	})
}

// TestHistSegmentCompletedTwice covers spec D2 acceptance test 4: a job
// completed, put back and completed again is returned once by
// retrieveCompleteJobsByRepGroup, with its second run's EndTime, whether the
// two completions are sealed into one segment or two.
func TestHistSegmentCompletedTwice(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	for _, apart := range []bool{false, true} {
		Convey(fmt.Sprintf("Given a job completed, put back and completed again, with a seal between the two "+
			"%t", apart), t, func() {
			pauseLogFolder()

			s, _ := openTestLogStore(t, ctx)
			job := testDBJob("echo seal twice", segTestRepGroup)

			_, err := s.storeNewJobsGuarded(ctx, []*Job{job}, false, nil)
			So(err, ShouldBeNil)

			archiveTestJob(s, job, segTestEnd.Add(-time.Minute), segTestEnd)

			if apart {
				foldOverlay(s)
			}

			So(s.storeLiveForRerun([]*Job{job}), ShouldBeNil)

			second := segTestEnd.Add(time.Hour)
			archiveTestJob(s, job, second.Add(-time.Minute), second)
			foldOverlay(s)

			numbers, err := histSegmentNumbers(s.dir)
			So(err, ShouldBeNil)

			if apart {
				So(numbers, ShouldHaveLength, 2)
			} else {
				So(numbers, ShouldHaveLength, 1)
			}

			Convey("retrieveCompleteJobsByRepGroup returns it once, with the second run's EndTime, also after "+
				"a reopen", func() {
				soReturnedOnce := func(st *logStore) {
					got, errr := st.retrieveCompleteJobsByRepGroup(segTestRepGroup)
					So(errr, ShouldBeNil)
					So(got, ShouldHaveLength, 1)
					So(got[0].EndTime.Equal(second), ShouldBeTrue)
				}

				soReturnedOnce(s)
				soReturnedOnce(reopenLogStore(ctx, s))
			})
		})
	}
}

// TestHistSegmentCompletedTwiceAcrossFreeze checks that a job completed into
// the open segment, frozen there with enough other completions, then put back
// and completed again into the same open segment, is returned with its second
// run's EndTime.
func TestHistSegmentCompletedTwiceAcrossFreeze(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given enough completions folded into the open segment to freeze its footer, then one of those "+
		"jobs put back, completed again and folded", t, func() {
		pauseLogFolder()

		s, _ := openTestLogStore(t, ctx)

		// each completion also adds an rglookup, so this many freeze.
		jobs := testLogJobs("completed twice across freeze", segTestRepGroup, histFreezeMin/2+100)
		_, err := s.storeNewJobsGuarded(ctx, jobs, false, nil)
		So(err, ShouldBeNil)
		So(archiveConcurrently(s, jobs, segTestEnd), ShouldBeNil)
		So(s.foldNow(), ShouldBeNil)

		o := s.segs().open
		So(o, ShouldNotBeNil)

		o.mu.RLock()
		frozen := len(o.foot.frozenJobs)
		o.mu.RUnlock()

		So(frozen, ShouldBeGreaterThan, 0)

		job := jobs[7]
		So(s.storeLiveForRerun([]*Job{job}), ShouldBeNil)

		second := segTestEnd.Add(time.Hour)
		archiveTestJob(s, job, second.Add(-time.Minute), second)
		So(s.foldNow(), ShouldBeNil)
		So(s.segs().open.seg.n, ShouldEqual, o.seg.n)

		Convey("retrieveCompleteJobsByKeys returns it once, with the second run's EndTime, also after a "+
			"reopen", func() {
			soSecondRun := func(st *logStore) {
				got, errr := st.retrieveCompleteJobsByKeys([]string{job.Key()})
				So(errr, ShouldBeNil)
				So(got, ShouldHaveLength, 1)
				So(got[0].EndTime.Equal(second), ShouldBeTrue)
			}

			soSecondRun(s)
			soSecondRun(reopenLogStore(ctx, s))
		})
	})
}

// TestHistSegmentSealClearsOpenSamples checks that a seal clears the open
// segment's published samples once its sealed segment holds them, so that the
// store keeps no copy of a sealed segment's samples, and learns the same from
// the sealed segment.
func TestHistSegmentSealClearsOpenSamples(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given 3 completions in req group q with peak RAMs of 100, 200 and 300MB, folded into the open "+
		"segment", t, func() {
		pauseLogFolder()

		s, _ := openTestLogStore(t, ctx)
		jobs := testLogJobs("seal samples", segTestRepGroup, 3)

		for i, job := range jobs {
			job.ReqGroup, job.PeakRAM = "q", (i+1)*100
		}

		_, err := s.storeNewJobsGuarded(ctx, jobs, false, nil)
		So(err, ShouldBeNil)
		So(archiveConcurrently(s, jobs, segTestEnd), ShouldBeNil)
		So(s.foldNow(), ShouldBeNil)

		So(s.openSampled().values("q", histSampleRAM), ShouldResemble, []int{100, 200, 300})

		before := s.refreshReqGroupRecs("q")
		So(before, ShouldNotBeNil)

		Convey("a seal leaves the open segment with no samples, and the sealed segment's give the same "+
			"learned requirements", func() {
			So(s.sealNow(), ShouldBeNil)
			So(s.openSampled(), ShouldBeEmpty)
			So(s.segs().sampleValues("q", histSampleRAM), ShouldResemble, []int{100, 200, 300})

			rec, errl := s.loadReqGroupRecs("q")
			So(errl, ShouldBeNil)
			So(*rec, ShouldResemble, *before)
		})
	})
}

// TestHistSegmentRepeatedSampleCountsOnce proves that a sample value a sealed
// segment and the open segment both hold counts once towards a req group's
// learned requirements, as the bbolt store kept one sample per (req group,
// value).
func TestHistSegmentRepeatedSampleCountsOnce(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given 6 completions in req group q with peak RAMs of 100 to 600MB, sealed", t, func() {
		pauseLogFolder()

		s, _ := openTestLogStore(t, ctx)
		jobs := testLogJobs("repeated samples", segTestRepGroup, 6)

		for i, job := range jobs {
			job.ReqGroup, job.PeakRAM = "q", (i+1)*100
		}

		_, err := s.storeNewJobsGuarded(ctx, jobs, false, nil)
		So(err, ShouldBeNil)
		So(archiveConcurrently(s, jobs, segTestEnd), ShouldBeNil)
		So(s.foldNow(), ShouldBeNil)
		So(s.sealNow(), ShouldBeNil)

		sealedOnly, errl := s.loadReqGroupRecs("q")
		So(errl, ShouldBeNil)

		Convey("another completion of 200MB folded into the open segment leaves the learned RAM as it was",
			func() {
				again := testLogJobs("repeated samples again", segTestRepGroup, 1)
				again[0].ReqGroup, again[0].PeakRAM = "q", 200

				_, err = s.storeNewJobsGuarded(ctx, again, false, nil)
				So(err, ShouldBeNil)
				So(archiveConcurrently(s, again, segTestEnd), ShouldBeNil)
				So(s.foldNow(), ShouldBeNil)

				So(s.segs().sampleValues("q", histSampleRAM), ShouldResemble, []int{100, 200, 300, 400, 500, 600})
				So(s.openSampled().values("q", histSampleRAM), ShouldResemble, []int{200})

				rec, errl := s.loadReqGroupRecs("q")
				So(errl, ShouldBeNil)
				So(rec.RAM, ShouldEqual, sealedOnly.RAM)
				So(rec.RAM, ShouldEqual, 100)
			})
	})
}

func TestHistSegmentReadAfterSeal(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given 10 completions folded into the open segment, and the segment index a query took then", t,
		func() {
			pauseLogFolder()

			s, _ := openTestLogStore(t, ctx)
			jobs := testLogJobs("read after seal", segTestRepGroup, 10)

			_, err := s.storeNewJobsGuarded(ctx, jobs, false, nil)
			So(err, ShouldBeNil)
			So(archiveConcurrently(s, jobs, segTestEnd), ShouldBeNil)
			So(s.foldNow(), ShouldBeNil)

			taken := s.segs()

			Convey("once the segment seals, renaming its file, the index taken before reads each job's record "+
				"from the sealed file", func() {
				So(s.sealNow(), ShouldBeNil)

				read := 0

				for _, job := range jobs {
					ref, found := taken.lookup(mustLogKey(job))
					So(ref.seg.open, ShouldNotBeNil)

					got, _, errj := taken.jobAt(ref, s.ch)
					if found && errj == nil && got.Cmd == job.Cmd {
						read++
					}
				}

				So(read, ShouldEqual, 10)
			})
		})
}

// TestHistFooterBuilderFreezes checks that a footer builder that freezes its
// keys and rglookups part way through answers every lookup, and gives the same
// footer, as one that never freezes, whatever the order of completions,
// rglookups and drops around the freezes.
func TestHistFooterBuilderFreezes(t *testing.T) {
	Convey("Given 2,000 random completions, rglookups and drops of 50 keys under 5 rep groups, applied to "+
		"a builder that freezes every 37 ops and one that never does", t, func() {
		rng := rand.New(rand.NewSource(7)) //nolint:gosec // reproducible ops
		frozen, plain := newHistFooterBuilder(), newHistFooterBuilder()
		keys := make([]logKey, 50)

		for i := range keys {
			keys[i] = mustLogKey(testDBJob(fmt.Sprintf("echo freeze %d", i), "f"))
		}

		rgs := []string{"a", "b", "c", "d", "e"}
		opDiffer := 0

		for op := range 2000 {
			k, rg, seq := keys[rng.Intn(len(keys))], rgs[rng.Intn(len(rgs))], uint64(op+1)
			kind := rng.Intn(3)

			for _, b := range []*histFooterBuilder{&frozen, &plain} {
				switch kind {
				case 0:
					b.complete(&histFoldJob{key: k, seq: seq, block: uint32(op), repGroup: rg,
						endSec: int64(op), endNano: int64(op)})
				case 1:
					b.lookup(rg, k)
				default:
					b.drop(k, seq)
				}
			}

			if op%37 == 36 {
				frozen.install(frozen.frozen())
			}

			for _, rg := range rgs {
				if frozen.lookedUpUnder(k, rg) != plain.lookedUpUnder(k, rg) {
					opDiffer++
				}

				var fk, pk []logKey

				frozen.lookedUp(rg, func(k logKey) { fk = append(fk, k) })
				plain.lookedUp(rg, func(k logKey) { pk = append(pk, k) })
				slices.SortFunc(fk, compareLogKeys)
				slices.SortFunc(pk, compareLogKeys)

				if !slices.Equal(fk, pk) {
					opDiffer++
				}
			}
		}

		Convey("each key's entry and each rglookup answer the same after every op, and so does the footer", func() {
			So(opDiffer, ShouldEqual, 0)

			differ := 0

			for _, k := range keys {
				fj, fok := frozen.job(k)
				pj, pok := plain.job(k)

				if fj != pj || fok != pok {
					differ++
				}

				for _, rg := range rgs {
					if frozen.lookedUpUnder(k, rg) != plain.lookedUpUnder(k, rg) {
						differ++
					}
				}
			}

			So(differ, ShouldEqual, 0)
			So(frozen.footer(nil, historyPos{}), ShouldResemble, plain.footer(nil, historyPos{}))
		})
	})
}

func TestHistSegmentOpenRecentCutoff(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a completion that ended 2h ago and one that ended now, folded into the open segment and "+
		"not sealed", t, func() {
		pauseLogFolder()

		s, _ := openTestLogStore(t, ctx)

		jobs := testLogJobs("open recent cutoff", "openrecent", 2)
		_, err := s.storeNewJobsGuarded(ctx, jobs, false, nil)
		So(err, ShouldBeNil)

		now := time.Now()
		archiveTestJob(s, jobs[0], now.Add(-3*time.Hour), now.Add(-2*time.Hour))
		archiveTestJob(s, jobs[1], now.Add(-time.Minute), now)
		So(s.foldNow(), ShouldBeNil)
		So(s.segs().open, ShouldNotBeNil)

		Convey("a recent query with a cutoff of 1h ago returns only the one that ended now", func() {
			got, errr := s.retrieveCompleteJobsRecent(now.Add(-time.Hour))
			So(errr, ShouldBeNil)
			So(jobKeys(got), ShouldResemble, []string{jobs[1].Key()})
		})
	})
}

func TestHistSegmentOpenReverseDepsModified(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a job depending on g1, archived and folded into the open segment, put back and modified "+
		"to depend on g2 keeping its key, that modify folded into the same unsealed segment", t, func() {
		pauseLogFolder()

		s, _ := openTestLogStore(t, ctx)

		job := testDBJob("echo open revdeps modified", "openrevdeps")
		job.Dependencies = Dependencies{NewDepGroupDependency("g1")}
		_, err := s.storeNewJobsGuarded(ctx, []*Job{job}, false, nil)
		So(err, ShouldBeNil)

		archiveTestJob(s, job, time.Now().Add(-time.Minute), time.Now())
		So(s.foldNow(), ShouldBeNil)

		So(s.storeLiveForRerun([]*Job{job}), ShouldBeNil)

		same := modifiedCopy(job, job.Cmd)
		same.Dependencies = Dependencies{NewDepGroupDependency("g2")}
		So(s.modifyLiveJobs(ctx, []string{job.Key()}, []*Job{same}), ShouldBeNil)
		So(s.foldNow(), ShouldBeNil)
		So(s.segs().open, ShouldNotBeNil)

		dependents := func(st *logStore, dg string) []string {
			found, errd := st.reverseDepKeys(dg)
			So(errd, ShouldBeNil)

			keys := make([]string, 0, len(found))
			for _, k := range found {
				keys = append(keys, k.String())
			}

			return keys
		}

		Convey("only g2 finds it, before and after a reopen, and after a seal", func() {
			So(dependents(s, "g1"), ShouldBeEmpty)
			So(dependents(s, "g2"), ShouldResemble, []string{job.Key()})

			s = reopenLogStore(ctx, s)
			So(dependents(s, "g1"), ShouldBeEmpty)
			So(dependents(s, "g2"), ShouldResemble, []string{job.Key()})

			So(s.sealNow(), ShouldBeNil)
			So(dependents(s, "g1"), ShouldBeEmpty)
			So(dependents(s, "g2"), ShouldResemble, []string{job.Key()})
		})
	})
}

func TestHistSegmentOpenSamplesSnapshot(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given peak RAMs of 400, 300 and 200MB, each folded by its own fold into the open segment", t, func() {
		pauseLogFolder()

		s, _ := openTestLogStore(t, ctx)

		fold := func(i, peak int) {
			job := testDBJob(fmt.Sprintf("echo open samples snapshot %d", i), "opensnapshot")
			job.ReqGroup = foldTestReqGroup
			_, err := s.storeNewJobsGuarded(ctx, []*Job{job}, false, nil)
			So(err, ShouldBeNil)
			archiveTestJobWith(s, job, segTestEnd, segTestEnd.Add(time.Second), func(j *Job) { j.PeakRAM = peak })
			So(s.foldNow(), ShouldBeNil)
		}

		for i, peak := range []int{400, 300, 200} {
			fold(i, peak)
		}

		published := s.openSampled()
		before := slices.Clone(published.values(foldTestReqGroup, histSampleRAM))
		So(before, ShouldHaveLength, 3)

		Convey("a later fold of 100MB leaves the samples published before it as they were", func() {
			fold(3, 100)
			So(published.values(foldTestReqGroup, histSampleRAM), ShouldResemble, before)
			So(s.openSampled().values(foldTestReqGroup, histSampleRAM), ShouldHaveLength, 4)
		})
	})
}

// TestHistSegmentSealFinishedByNextFold checks that a seal which fails after
// renaming its segment's file is finished by the next fold, which then folds
// into a new open segment.
func TestHistSegmentSealFinishedByNextFold(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given 10 of 20 completions folded into the open segment, and a seal that fails to publish the "+
		"segment after renaming its file", t, func() {
		pauseLogFolder()

		s, dir := openTestLogStore(t, ctx)
		jobs := testLogJobs("seal finished by fold", segTestRepGroup, 20)

		_, err := s.storeNewJobsGuarded(ctx, jobs, false, nil)
		So(err, ShouldBeNil)
		So(archiveConcurrently(s, jobs[:10], segTestEnd), ShouldBeNil)
		So(s.foldNow(), ShouldBeNil)

		path := histSegmentPath(dir, s.open.n)
		aside := path + ".aside"
		moveAside := func() { So(os.Rename(path, aside), ShouldBeNil) }

		logSealedHook.Store(&moveAside)
		Reset(func() { logSealedHook.Store(nil) })

		So(s.sealNow(), ShouldNotBeNil)
		logSealedHook.Store(nil)
		So(os.Rename(aside, path), ShouldBeNil)

		Convey("a fold of the other 10 finishes that seal, and all 20 are held in segments and found", func() {
			So(archiveConcurrently(s, jobs[10:], segTestEnd), ShouldBeNil)
			So(s.foldNow(), ShouldBeNil)

			held := 0

			for _, job := range jobs {
				if _, found := s.segs().lookup(mustLogKey(job)); found {
					held++
				}
			}

			So(held, ShouldEqual, 20)
			So(overlayEmpty(s), ShouldBeTrue)

			numbers, errn := histSegmentNumbers(dir)
			So(errn, ShouldBeNil)
			So(numbers, ShouldHaveLength, 1)

			got, errr := s.retrieveCompleteJobsByRepGroup(segTestRepGroup)
			So(errr, ShouldBeNil)
			So(got, ShouldHaveLength, 20)
		})
	})
}

// TestHistSegmentFoldRetriedAfterFailedCommit pins that a fold retried after
// one that failed before its commit does not commit the failed attempt's key
// index entries, which name where that attempt wrote its records, not where
// the retry does.
func TestHistSegmentFoldRetriedAfterFailedCommit(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a fold that fails before its commit, then a completion under an earlier-sorting rep group",
		t, func() {
			pauseLogFolder()

			s, _ := openTestLogStore(t, ctx)

			late := testDBJob("echo fold retry late", "fold-retry-rgB")
			addAndArchive(ctx, s, late)

			fail := func() error { return errIncTestCrash }

			Reset(func() { logFoldWrittenHook.Store(nil) })

			logFoldWrittenHook.Store(&fail)
			So(s.foldNow(), ShouldWrap, errIncTestCrash)
			logFoldWrittenHook.Store(nil)

			early := testDBJob("echo fold retry early", "fold-retry-rgA")
			addAndArchive(ctx, s, early)

			So(s.foldNow(), ShouldBeNil)

			check := func(st *logStore) {
				jobs, err := st.retrieveCompleteJobsByKeys([]string{late.Key(), early.Key()})
				So(err, ShouldBeNil)

				cmds := make([]string, len(jobs))
				for i, j := range jobs {
					cmds[i] = j.Cmd
				}

				So(cmds, ShouldResemble, []string{late.Cmd, early.Cmd})

				byRG, err := st.retrieveCompleteJobsByRepGroup("fold-retry-rgB")
				So(err, ShouldBeNil)
				So(byRG, ShouldHaveLength, 1)
				So(byRG[0].Cmd, ShouldEqual, late.Cmd)
			}

			Convey("each key's history entry is its own job, in the open segment and once sealed", func() {
				check(s)
				So(s.sealNow(), ShouldBeNil)
				check(s)
			})
		})
}

func TestHistRepGroupPostingRefused(t *testing.T) {
	Convey("Given a sealed segment holding rglookups of 3 keys under one rep group", t, func() {
		dir := t.TempDir()
		complete := make([]historyFolded, 3)
		lookups := make([]logKey, len(complete))

		for i := range complete {
			complete[i] = segCompletion(i, segTestRepGroup, uint64(i+1))
			lookups[i] = complete[i].key
		}

		writeSegment(dir, 1, complete, lookups, nil, historyPos{})

		footer, footerOff, _, err := readHistFooter(dir, 1)
		So(err, ShouldBeNil)
		So(footer.facetOffs, ShouldNotBeEmpty)
		So(footer.facetOffs[0], ShouldNotEqual, 0)

		group := slices.IndexFunc(footer.repGroups, func(p histPosting) bool { return p.name == segTestLookupGroup })
		So(group, ShouldBeGreaterThanOrEqualTo, 0)

		posting := func() ([]logKey, error) {
			x, errl := loadHistIndex(dir)
			So(errl, ShouldBeNil)

			return x.repGroupPosting(1, segTestLookupGroup)
		}

		Convey("its rep group's postings frame gives back its keys, sorted", func() {
			keys, errp := posting()
			So(errp, ShouldBeNil)
			So(keys, ShouldResemble, slices.SortedFunc(slices.Values(lookups), compareLogKeys))
		})

		unsorted := slices.SortedFunc(slices.Values(lookups), compareLogKeys)
		slices.Reverse(unsorted)

		for _, tc := range []struct {
			name  string
			frame []byte
			off   func(before uint64) uint64
		}{
			{"its facets frame", nil, func(uint64) uint64 { return footer.facetOffs[0] }},
			{"its footer", nil, func(before uint64) uint64 { return before }},
			{"a postings frame with its keys out of order", appendHistKeyList([]byte{histRecPosting}, unsorted),
				func(before uint64) uint64 { return before }},
			{"a frame of sorted keys that is not a postings frame",
				appendHistKeyList([]byte{histRecFacets}, slices.SortedFunc(slices.Values(lookups), compareLogKeys)),
				func(before uint64) uint64 { return before }},
		} {
			Convey("a footer pointing the rep group's postings at "+tc.name+" makes reading them corrupt", func() {
				damageSegment(dir, 1, func(data []byte) []byte {
					before, _ := segTrailer(data)
					So(uint64(len(before)), ShouldEqual, footerOff)

					footer.repGroupOffs[group] = tc.off(footerOff)
					out := slices.Clone(before)

					if tc.frame != nil {
						out = wal.AppendFrame(out, tc.frame)
					}

					newFooterOff := uint64(len(out))
					out = wal.AppendFrame(out, footer.encode())

					return append(out, histTrailer(newFooterOff)...)
				})

				_, errp := posting()
				So(errp, ShouldWrap, errStoreCorrupt)
			})
		}

		Convey("a trailer rewritten after the index loaded, to name the postings frame as the footer, makes "+
			"reading them corrupt", func() {
			x, errl := loadHistIndex(dir)
			So(errl, ShouldBeNil)

			damageSegment(dir, 1, func(data []byte) []byte {
				return withTrailerOffset(data, footer.repGroupOffs[group])
			})

			_, errp := x.repGroupPosting(1, segTestLookupGroup)
			So(errp, ShouldWrap, errStoreCorrupt)
		})
	})
}

func TestHistIndexSegmentNotIndexed(t *testing.T) {
	Convey("Given a segment index of sealed segments 1 and 3, each holding an rglookup", t, func() {
		dir := t.TempDir()

		for _, n := range []uint32{1, 3} {
			c := segCompletion(int(n), segTestRepGroup, uint64(n))

			w, err := createHistSegment(dir, n, new(codec.BincHandle))
			So(err, ShouldBeNil)
			So(w.addCompletion(&c), ShouldBeNil)
			So(w.addLookup(segTestLookupGroup, c.key, uint64(n)), ShouldBeNil)
			So(w.seal(historyPos{}), ShouldBeNil)
		}

		x, err := loadHistIndex(dir)
		So(err, ShouldBeNil)

		Convey("reading segment 3's rglookups finds its key", func() {
			keys, errp := x.repGroupPosting(3, segTestLookupGroup)
			So(errp, ShouldBeNil)
			So(keys, ShouldHaveLength, 1)
		})

		Convey("reading those of segment 2 or 4, which it does not hold, fails with errHistSegmentNotIndexed",
			func() {
				for _, n := range []uint32{2, 4} {
					_, errp := x.repGroupPosting(n, segTestLookupGroup)
					So(errp, ShouldWrap, errHistSegmentNotIndexed)
				}
			})
	})
}

// readFooterPostings reads into footer, read from sealed segment n of dir, the
// keys of each of its rep group postings, from their frames.
func readFooterPostings(dir string, n uint32, footer *histFooter) {
	for i := range footer.repGroups {
		keys, err := readHistPosting(dir, n, footer.repGroupOffs[i])
		So(err, ShouldBeNil)

		footer.repGroups[i].keys = keys
	}
}

// withTrailerOffset returns a segment's bytes with a valid trailer naming off.
func withTrailerOffset(data []byte, off uint64) []byte {
	return append(slices.Clone(data[:len(data)-histTrailerLen]), histTrailer(off)...)
}

func TestHistSegmentWriter(t *testing.T) {
	Convey("Given 1000 completions, 2 of one key, rglookups and samples written to a sealed segment", t, func() {
		dir := t.TempDir()

		complete := make([]historyFolded, 0, 1002)
		for i := range 1000 {
			complete = append(complete, segCompletion(i, segTestRepGroup, uint64(i+10)))
		}

		again := segCompletion(7, segTestRepGroup, 5000)
		again.job.EndTime = segTestEnd.Add(time.Hour)
		again.job.PeakRAM = 77
		older := segCompletion(8, segTestRepGroup, 1)
		older.job.PeakRAM = 88
		complete = append(complete, again, older)

		lookups := []logKey{complete[0].key, {0xff, 1}}
		samples := []histSample{
			{kind: histSampleRAM, reqGroup: "q", value: 100},
			{kind: histSampleSecs, reqGroup: "q", value: 3},
			{kind: histSampleRAM, reqGroup: "q", value: 100},
			{kind: histSampleRAM, reqGroup: "a", value: 7},
		}
		folded := historyPos{file: 3, off: 1234}

		writeSegment(dir, 2, complete, lookups, samples, folded)

		Convey("it is NNNNNNNN.hist, with no .tmp left, in more than one block, none over 64KiB", func() {
			So(histSegmentPath(dir, 2), ShouldEqual, filepath.Join(dir, "00000002.hist"))
			So(histSegmentPath(dir, 2)+storeTmpExt, shouldNotExist)

			sizes := segBlockSizes(dir, 2)
			So(len(sizes), ShouldBeGreaterThan, 1)
			So(slices.Max(sizes), ShouldBeLessThanOrEqualTo, 65536)
		})

		Convey("its footer holds what was written, each section sorted", func() {
			footer, _, _, err := readHistFooter(dir, 2)
			So(err, ShouldBeNil)
			readFooterPostings(dir, 2, footer)

			So(footer.folded, ShouldResemble, folded)
			So(footer.maxSeq, ShouldEqual, 5000)
			So(footer.keys, ShouldHaveLength, 1000)

			names := func(postings []histPosting) []string {
				out := make([]string, 0, len(postings))
				for _, p := range postings {
					out = append(out, fmt.Sprintf("%s:%d", p.name, len(p.keys)))
				}

				return out
			}

			So(names(footer.repGroups), ShouldResemble, []string{"lookedup:2"})
			So(names(footer.revDeps), ShouldResemble, []string{"segdep0:334", "segdep1:333", "segdep2:333"})
			So(footer.repGroupEnds, ShouldResemble, []histGroupEnd{
				{name: segTestRepGroup, end: segTestEnd.Add(time.Hour).Unix()},
			})
			So(footer.samples, ShouldResemble, []histSample{
				{kind: histSampleRAM, reqGroup: "a", value: 7},
				{kind: histSampleRAM, reqGroup: "q", value: 100},
				{kind: histSampleSecs, reqGroup: "q", value: 3},
			})
			So(footer.endTimes, ShouldHaveLength, 1000)
			So(footer.endTimes[len(footer.endTimes)-1].end, ShouldEqual, segTestEnd.Add(time.Hour).UnixNano())
			So(footer.endTimes[len(footer.endTimes)-1].key, ShouldEqual, complete[7].key)
			So(footer.wellFormed(), ShouldBeTrue)
		})

		Convey("loading it indexes every key, each to its record of the highest seq", func() {
			x, err := loadHistIndex(dir)
			So(err, ShouldBeNil)

			mismatched := 0

			for i := range 1000 {
				want := complete[i]
				if i == 7 {
					want = again
				}

				if !segJobMatches(x, want.key, want.job, want.seq) {
					mismatched++
				}
			}

			So(mismatched, ShouldEqual, 0)

			ch := new(codec.BincHandle)

			job, seq, found, err := x.job(complete[8].key, ch)
			So(err, ShouldBeNil)
			So(found, ShouldBeTrue)
			So(seq, ShouldEqual, complete[8].seq)
			So(job.PeakRAM, ShouldNotEqual, 88)

			_, _, found, err = x.job(logKey{0xff, 1}, ch)
			So(err, ShouldBeNil)
			So(found, ShouldBeFalse)
		})

		Convey("reading a key's record is errStoreCorrupt if", func() {
			x, err := loadHistIndex(dir)
			So(err, ShouldBeNil)

			seg := x.segs[0]

			Convey("its entry names another key's record", func() {
				seg.keys[0].block, seg.keys[0].idx = seg.keys[1].block, seg.keys[1].idx

				_, _, _, err = x.job(seg.keys[0].key, new(codec.BincHandle))
				So(err, ShouldWrap, errStoreCorrupt)
			})

			Convey("its block is damaged", func() {
				damageSegment(dir, 2, func(data []byte) []byte {
					data[seg.blocks[seg.keys[0].block]+wal.FrameHeader+1] ^= 0xff

					return data
				})

				_, _, _, err = x.job(seg.keys[0].key, new(codec.BincHandle))
				So(err, ShouldWrap, errStoreCorrupt)
			})

			Convey("its entry names a record past the end of its block, read with others of the block", func() {
				past := seg.keys[0]
				past.idx = math.MaxUint32
				calls := 0

				err = x.eachRecord([]histRef{{seg: seg, entry: seg.keys[0]}, {seg: seg, entry: past}},
					func(histJobRecord) error {
						calls++

						return nil
					})
				So(err, ShouldWrap, errStoreCorrupt)
				So(calls, ShouldEqual, 1)
			})
		})
	})
}

func TestHistIndex(t *testing.T) {
	Convey("Given sealed segments 1 and 3, a key in both, when loaded", t, func() {
		dir := t.TempDir()

		first := []historyFolded{segCompletion(0, segTestRepGroup, 10), segCompletion(1, "segother", 11)}
		later := segCompletion(0, segTestRepGroup, 20)
		later.job.EndTime = segTestEnd.Add(time.Hour)
		third := []historyFolded{later, segCompletion(2, "third", 21)}

		writeSegment(dir, 1, first, nil, []histSample{
			{kind: histSampleRAM, reqGroup: "q", value: 300},
			{kind: histSampleRAM, reqGroup: "q", value: 100},
		}, historyPos{file: 2, off: 9})
		writeSegment(dir, 3, third, []logKey{{0xaa}}, []histSample{
			{kind: histSampleRAM, reqGroup: "q", value: 200},
			{kind: histSampleRAM, reqGroup: "q", value: 100},
			{kind: histSampleDisk, reqGroup: "q", value: 5},
		}, historyPos{file: 4, off: 1})

		So(os.WriteFile(filepath.Join(dir, "00000005.hist.tmp"), []byte("being written"), dbFilePermission),
			ShouldBeNil)

		x, err := loadHistIndex(dir)
		So(err, ShouldBeNil)

		Convey("each group maps to the segments holding it, and each segment to its end-time range", func() {
			So(x.segs, ShouldHaveLength, 2)
			So(x.repGroups, ShouldResemble, map[string][]uint32{segTestLookupGroup: {3}})
			So(x.revDeps, ShouldResemble, map[string][]uint32{"segdep0": {1, 3}, "segdep1": {1}, "segdep2": {3}})
			So(x.segs[0].endMin, ShouldEqual, segTestEnd.UnixNano())
			So(x.segs[0].endMax, ShouldEqual, segTestEnd.Add(time.Second).UnixNano())
			So(x.segs[1].endMin, ShouldEqual, segTestEnd.Add(2*time.Second).UnixNano())
			So(x.segs[1].endMax, ShouldEqual, segTestEnd.Add(time.Hour).UnixNano())
		})

		Convey("the samples are each segment's, sorted and once each", func() {
			So(x.sampleValues("q", histSampleRAM), ShouldResemble, []int{100, 200, 300})
			So(x.sampleValues("q", histSampleDisk), ShouldResemble, []int{5})
			So(x.sampleValues("q", histSampleSecs), ShouldBeEmpty)
			So(x.sampleValues("none", histSampleRAM), ShouldBeEmpty)
		})

		Convey("the highest seq is the segments', and the folded position the last one's", func() {
			So(x.maxSeq, ShouldEqual, 21)
			So(x.folded, ShouldResemble, historyPos{file: 4, off: 1})
		})

		Convey("copies each adding a different later segment to one index leave each other as they were", func() {
			for n := uint32(4); n <= histSiblingSegments+1; n++ {
				writeSegment(dir, n, nil, []logKey{{byte(n)}}, nil, historyPos{})
			}

			cur := x
			mixed := 0

			for n := uint32(4); n <= histSiblingSegments; n++ {
				a, _, erra := cur.withSegment(n)
				So(erra, ShouldBeNil)

				_, _, errb := cur.withSegment(n + 1)
				So(errb, ShouldBeNil)

				lookedUp := a.repGroups[segTestLookupGroup][1:]
				if a.segs[len(a.segs)-1].n != n || !slices.Equal(lookedUp, segNumbersFrom(4, n)) {
					mixed++
				}

				cur = a
			}

			So(mixed, ShouldEqual, 0)
		})

		Convey("the key in both is found in the newer segment", func() {
			ref, found := x.lookup(first[0].key)
			So(found, ShouldBeTrue)
			So(ref.seg.n, ShouldEqual, 3)

			job, seq, found, errj := x.job(first[0].key, new(codec.BincHandle))
			So(errj, ShouldBeNil)
			So(found, ShouldBeTrue)
			So(seq, ShouldEqual, 20)
			So(job.EndTime.Equal(later.job.EndTime), ShouldBeTrue)

			ref, found = x.lookup(first[1].key)
			So(found, ShouldBeTrue)
			So(ref.seg.n, ShouldEqual, 1)
		})
	})

	Convey("Given a directory with no segments, the index is empty", t, func() {
		x, err := loadHistIndex(t.TempDir())
		So(err, ShouldBeNil)
		So(x.segs, ShouldBeEmpty)
		So(x.maxSeq, ShouldEqual, 0)

		_, found := x.lookup(logKey{1})
		So(found, ShouldBeFalse)
	})
}

func TestHistSegmentGroupSections(t *testing.T) {
	Convey("Given a key completed under rep group A, then under rep group B", t,
		func() {
			first, second := segRegroupedCompletions()
			wantEnds := segRegroupedEnds(first, second)

			Convey("one segment holding both has bbolt's rep group end times", func() {
				dir := t.TempDir()
				writeSegment(dir, 1, []historyFolded{first, second}, nil, nil, historyPos{})

				footer, _, _, err := readHistFooter(dir, 1)
				So(err, ShouldBeNil)
				So(footer.repGroupEnds, ShouldResemble, wantEnds)
				So(footer.wellFormed(), ShouldBeTrue)
			})

			Convey("two segments, one each, hold the same between them", func() {
				dir := t.TempDir()
				writeSegment(dir, 1, []historyFolded{first}, nil, nil, historyPos{})
				writeSegment(dir, 2, []historyFolded{second}, nil, nil, historyPos{})

				var ends []histGroupEnd

				for n := range uint32(2) {
					footer, _, _, err := readHistFooter(dir, n+1)
					So(err, ShouldBeNil)

					ends = append(ends, footer.repGroupEnds...)
				}

				So(ends, ShouldResemble, wantEnds)
			})

			Convey("one segment holding the second before the first, as a fold grouping its completions by rep "+
				"group writes them when the second's sorts first, has both's end times, as bbolt folding them "+
				"in log order did, and indexes only the second", func() {
				dir := t.TempDir()
				writeSegment(dir, 1, []historyFolded{second, first}, nil, nil, historyPos{})

				footer, _, _, err := readHistFooter(dir, 1)
				So(err, ShouldBeNil)
				So(footer.repGroupEnds, ShouldResemble, wantEnds)
				So(footer.keys, ShouldHaveLength, 1)
				So(footer.keys[0].seq, ShouldEqual, second.seq)
			})
		})
}

// segRegroupedCompletions returns two completions of one key: the first under
// rep group segA, the second, of a higher seq and ending an hour later, under
// rep group segB.
func segRegroupedCompletions() (first, second historyFolded) {
	first = segCompletion(0, "segA", 10)
	second = segCompletion(0, "segB", 20)
	second.job.EndTime = segTestEnd.Add(time.Hour)
	So(second.key, ShouldEqual, first.key)

	return first, second
}

// segRegroupedEnds returns the rep group end times history.bolt held once
// segRegroupedCompletions' first and second were folded: each rep group's, as
// bbolt's repgroupEndTime grew with every completion. A bbolt store gave these
// at commit 29b86170 (testdata/README.md, "bolt/").
func segRegroupedEnds(first, second historyFolded) []histGroupEnd {
	return []histGroupEnd{
		{name: "segA", end: first.job.EndTime.Unix()},
		{name: "segB", end: second.job.EndTime.Unix()},
	}
}

func TestHistFooterCache(t *testing.T) {
	Convey("Given 3 sealed segments and a footer cache that holds 2 of their end time sections", t, func() {
		dir := t.TempDir()

		var largest int64

		for n := range uint32(3) {
			writeSegment(dir, n+1, []historyFolded{segCompletion(int(n), segTestRepGroup, uint64(n+1))}, nil,
				nil, historyPos{})

			largest = max(largest, segSectionSize(dir, n+1, histSectionEndTimes))
		}

		old := histFooterCacheBytes
		histFooterCacheBytes = 2*largest + 1

		Reset(func() { histFooterCacheBytes = old })

		x, err := loadHistIndex(dir)
		So(err, ShouldBeNil)

		reads := func(ns ...uint32) int64 {
			before := x.footers.reads.Load()

			for _, n := range ns {
				footer, errf := x.section(n, histSectionEndTimes)
				So(errf, ShouldBeNil)
				So(footer.endTimes, ShouldHaveLength, 1)
			}

			return x.footers.reads.Load() - before
		}

		Convey("loading the index caches no section", func() {
			So(reads(1), ShouldEqual, 1)
		})

		Convey("a section read twice is read from disk once", func() {
			So(reads(1, 1), ShouldEqual, 1)
		})

		Convey("another section of a cached footer's segment is read from disk, and cached apart", func() {
			So(reads(1), ShouldEqual, 1)

			for _, want := range []int64{1, 0} {
				before := x.footers.reads.Load()
				footer, errf := x.section(1, histSectionRevDeps)
				So(errf, ShouldBeNil)
				So(footer.revDeps, ShouldNotBeEmpty)
				So(footer.endTimes, ShouldBeEmpty)
				So(x.footers.reads.Load()-before, ShouldEqual, want)
			}
		})

		Convey("a cached section holds only its own section, aliasing nothing of the footer's bytes", func() {
			footer, _, _, errr := readHistFooter(dir, 1)
			So(errr, ShouldBeNil)

			only, size := footer.only(histSectionEndTimes)
			So(only.endTimes, ShouldResemble, footer.endTimes)
			So(only.keys, ShouldBeEmpty)
			So(only.repGroups, ShouldBeEmpty)
			So(size, ShouldEqual, only.memSize(0))

			raw := testFooter().encode()
			parsed, errp := parseHistFooter(raw)
			So(errp, ShouldBeNil)

			postings, _ := parsed.only(histSectionRevDeps)

			clear(raw)
			So(postings.revDeps, ShouldResemble, testFooter().revDeps)
		})

		Convey("a third section drops the least recently used one", func() {
			So(reads(1, 2, 1, 3), ShouldEqual, 3)
			So(reads(1), ShouldEqual, 0)
			So(reads(2), ShouldEqual, 1)
		})

		Convey("a section bigger than the cache is never cached", func() {
			histFooterCacheBytes = largest - 1
			x, err = loadHistIndex(dir)
			So(err, ShouldBeNil)
			So(reads(1, 1), ShouldEqual, 2)
		})

		Convey("a section exactly the cache's size is cached", func() {
			histFooterCacheBytes = segSectionSize(dir, 1, histSectionEndTimes)
			x, err = loadHistIndex(dir)
			So(err, ShouldBeNil)
			So(reads(1, 1), ShouldEqual, 1)
		})

		Convey("a section bigger than the cache drops no cached section", func() {
			big := make([]historyFolded, segTestBigFooterKeys)
			for i := range big {
				big[i] = segCompletion(i+3, segTestRepGroup, uint64(i+4))
			}

			writeSegment(dir, 4, big, nil, nil, historyPos{})
			So(segSectionSize(dir, 4, histSectionEndTimes), ShouldBeGreaterThan, histFooterCacheBytes)

			x, err = loadHistIndex(dir)
			So(err, ShouldBeNil)
			So(reads(1), ShouldEqual, 1)

			_, err = x.section(4, histSectionEndTimes)
			So(err, ShouldBeNil)
			So(reads(1), ShouldEqual, 0)
		})

		Convey("a section read by two callers at once is cached once", func() {
			footer, _, _, errr := readHistFooter(dir, 1)
			So(errr, ShouldBeNil)

			only, size := footer.only(histSectionEndTimes)
			both := segReadBarrier(2)
			read := func() (*histFooter, int64, error) {
				if !both() {
					return nil, 0, errSegTestBarrier
				}

				return only, size, nil
			}

			errs := make(chan error, 2)
			key := histSectionKey{n: 1, section: histSectionEndTimes}

			for range 2 {
				go func() {
					_, errg := x.footers.get(key, read)
					errs <- errg
				}()
			}

			So(<-errs, ShouldBeNil)
			So(<-errs, ShouldBeNil)
			So(x.footers.reads.Load(), ShouldEqual, 2)
			So(x.footers.order.Len(), ShouldEqual, 1)
			So(x.footers.size, ShouldEqual, size)
		})

		Convey("a section of a segment since damaged is an error, and is not cached", func() {
			damageSegment(dir, 2, func(data []byte) []byte { return data[:len(data)-1] })

			_, err = x.section(2, histSectionEndTimes)
			So(err, ShouldWrap, errStoreCorrupt)
			So(x.footers.byN, ShouldBeEmpty)
		})
	})
}

func TestHistSegmentOpen(t *testing.T) {
	ctx := context.Background()

	Convey("Given a closed log store holding a sealed segment written by the segment writer", t, func() {
		cfg, _ := logStoreOpenConfig(t)

		s, err := openLogStoreLocked(ctx, cfg)
		So(err, ShouldBeNil)
		So(s.close(ctx), ShouldBeNil)

		complete := segCompletion(1, segTestRepGroup, 1000)
		writeSegment(cfg.dbFile, 1, []historyFolded{complete}, nil, nil, historyPos{file: 1})

		Convey("an open loads it into the store's history index and resumes seqs above its own", func() {
			result := openLogStoreBounded(ctx, cfg)
			So(result.err, ShouldBeNil)

			_, found := result.s.segs().lookup(complete.key)
			So(found, ShouldBeTrue)
			So(result.s.nextSeq(), ShouldBeGreaterThan, 1000)
		})

		Convey("and a later segment holding only rglookups, an open keeps the highest seq the earlier one's", func() {
			writeSegment(cfg.dbFile, 2, nil, []logKey{complete.key}, nil, historyPos{file: 1})

			result := openLogStoreBounded(ctx, cfg)
			So(result.err, ShouldBeNil)
			So(result.s.segs().maxSeq, ShouldEqual, 1000)
			So(result.s.nextSeq(), ShouldBeGreaterThan, 1000)
		})

		Convey("with its trailer CRC damaged, openStore treats the store as corrupt", func() {
			So(os.CopyFS(cfg.dbBkFile, os.DirFS(cfg.dbFile)), ShouldBeNil)
			damageSegment(cfg.dbFile, 1, segDamages[0].damage)

			Convey("failing with no backup, leaving the damaged segment as it was", func() {
				So(os.RemoveAll(cfg.dbBkFile), ShouldBeNil)

				before := sha256Of(histSegmentPath(cfg.dbFile, 1))

				result := openRestoring(ctx, cfg)
				So(result.s, ShouldBeNil)
				So(result.err, ShouldWrap, errStoreCorrupt)
				So(result.err.Error(), ShouldContainSubstring, "history segment 00000001")
				So(sha256Of(histSegmentPath(cfg.dbFile, 1)), ShouldEqual, before)
			})

			Convey("restoring it from a backup directory, whose segment it then loads", func() {
				result := openRestoring(ctx, cfg)
				So(result.err, ShouldBeNil)
				So(result.msg, ShouldStartWith, "recreated corrupt (?) db file "+cfg.dbFile)
				So(result.msg, ShouldContainSubstring, errStoreCorrupt.Error())

				ls, ok := result.s.(*logStore)
				So(ok, ShouldBeTrue)

				_, found := ls.segs().lookup(complete.key)
				So(found, ShouldBeTrue)
			})
		})

		for _, d := range segDamages[1:] {
			Convey("with "+d.name+", an open fails as corrupt", func() {
				damageSegment(cfg.dbFile, 1, d.damage)

				result := openLogStoreBounded(ctx, cfg)
				So(result.s, ShouldBeNil)
				So(result.err, ShouldWrap, errStoreCorrupt)
			})
		}

		Convey("with a whole footer of a newer wr, an open is refused as too new, not corrupt", func() {
			damageSegment(cfg.dbFile, 1, func(data []byte) []byte {
				_, footer := segTrailer(data)
				newer := slices.Clone(footer)
				newer[0] = histFooterVersion + 1

				return withFooter(data, newer)
			})

			result := openLogStoreBounded(ctx, cfg)
			So(result.s, ShouldBeNil)
			So(result.err, ShouldWrap, errStoreVersionTooNew)
			So(errors.Is(result.err, errStoreCorrupt), ShouldBeFalse)
		})

		for _, version := range []byte{1, 2, 3} {
			Convey(fmt.Sprintf("with a whole footer of version %d, which no released wr wrote, an open fails "+
				"as corrupt", version), func() {
				damageSegment(cfg.dbFile, 1, func(data []byte) []byte {
					_, footer := segTrailer(data)
					old := slices.Clone(footer)
					old[0] = version

					return withFooter(data, old)
				})

				result := openLogStoreBounded(ctx, cfg)
				So(result.s, ShouldBeNil)
				So(result.err, ShouldWrap, errStoreCorrupt)
				So(result.err.Error(), ShouldContainSubstring, "history segment 00000001")
			})
		}

		Convey("with an unreadable segment, an open fails with ErrDBUnreadable, not as corrupt", func() {
			So(os.Chmod(histSegmentPath(cfg.dbFile, 1), 0), ShouldBeNil)

			result := openLogStoreBounded(ctx, cfg)
			So(result.s, ShouldBeNil)
			So(result.err, ShouldWrap, ErrDBUnreadable)
			So(errors.Is(result.err, errStoreCorrupt), ShouldBeFalse)
		})
	})
}

func TestHistSegmentRecordType(t *testing.T) {
	Convey("Given a segment holding a completion and, after it, an rglookup of its key", t, func() {
		dir := t.TempDir()
		c := segCompletion(1, segTestRepGroup, 1)

		w, err := createHistSegment(dir, 1, new(codec.BincHandle))
		So(err, ShouldBeNil)
		So(w.addCompletion(&c), ShouldBeNil)
		So(w.addLookup("\x00x", c.key, 2), ShouldBeNil)
		So(w.seal(historyPos{}), ShouldBeNil)

		x, err := loadHistIndex(dir)
		So(err, ShouldBeNil)
		So(x.segs[0].keys, ShouldHaveLength, 1)
		So(x.segs[0].keys[0].idx, ShouldEqual, 0)

		Convey("reading the key through an entry naming the rglookup is errStoreCorrupt", func() {
			x.segs[0].keys[0].idx = 1

			_, _, _, err = x.job(c.key, new(codec.BincHandle))
			So(err, ShouldWrap, errStoreCorrupt)
		})
	})
}

func TestHistSegmentReverseDeps(t *testing.T) {
	if runnermode || servermode {
		return
	}

	Convey("Given a completed job depending on dep groups segRevA and segRevB", t, func() {
		dir := t.TempDir()

		completion := func(seq uint64, depGroups ...string) historyFolded {
			c := segCompletion(1, "segRev", seq)
			c.job.Dependencies = nil

			for _, dg := range depGroups {
				c.job.Dependencies = append(c.job.Dependencies, NewDepGroupDependency(dg))
			}

			return c
		}

		first := completion(5, segRevA, segRevB)
		k := first.key

		revDeps := func() map[string][]string {
			x, err := loadHistIndex(dir)
			So(err, ShouldBeNil)

			found := make(map[string][]string)

			for _, dg := range []string{segRevA, segRevB, segRevC} {
				So(x.reverseDeps(dg, func(key logKey) { found[dg] = append(found[dg], key.String()) }), ShouldBeNil)
			}

			return found
		}

		Convey("a segment holding it has a posting of its key under each, found by the index", func() {
			writeSegmentOps(dir, 1, func(w *histSegmentWriter) { So(w.addCompletion(&first), ShouldBeNil) })

			So(revDeps(), ShouldResemble, map[string][]string{segRevA: {k.String()}, segRevB: {k.String()}})
		})

		Convey("a later completion of it of other dep groups adds their postings, keeping the first's, as "+
			"history.bolt keeps a key's postings across its completions, wherever in the segment each is", func() {
			for _, order := range []string{segRevSeqOrder, segRevLaterFirst} {
				Convey(order, func() {
					second := completion(7, segRevC)
					completions := []*historyFolded{&first, &second}

					if order == segRevLaterFirst {
						slices.Reverse(completions)
					}

					writeSegmentOps(dir, 1, func(w *histSegmentWriter) {
						for _, c := range completions {
							So(w.addCompletion(c), ShouldBeNil)
						}
					})

					So(revDeps(), ShouldResemble, map[string][]string{segRevA: {k.String()}, segRevB: {k.String()},
						segRevC: {k.String()}})
				})
			}
		})

		Convey("a modify of it in the same segment, of a higher seq, drops its postings, but not those of a "+
			"completion of a higher seq still, wherever in the segment each is", func() {
			for _, order := range []string{"completions first", "modify first"} {
				Convey(order, func() {
					second := completion(7, segRevC)

					writeSegmentOps(dir, 1, func(w *histSegmentWriter) {
						if order == "modify first" {
							w.addDrop(k, 6)
						}

						So(w.addCompletion(&first), ShouldBeNil)
						So(w.addCompletion(&second), ShouldBeNil)

						if order == "completions first" {
							w.addDrop(k, 6)
						}
					})

					So(revDeps(), ShouldResemble, map[string][]string{segRevC: {k.String()}})
				})
			}
		})

		Convey("a modify of it between two completions of the same dep group drops only the first's posting, "+
			"so the dep group keeps the second's, as history.bolt puts the second's back, wherever in the "+
			"segment each is", func() {
			for _, order := range []string{segRevSeqOrder, segRevLaterFirst} {
				Convey(order, func() {
					second := completion(7, segRevA)

					writeSegmentOps(dir, 1, func(w *histSegmentWriter) {
						if order == segRevLaterFirst {
							So(w.addCompletion(&second), ShouldBeNil)
						}

						So(w.addCompletion(&first), ShouldBeNil)
						w.addDrop(k, 6)

						if order == segRevSeqOrder {
							So(w.addCompletion(&second), ShouldBeNil)
						}
					})

					So(revDeps(), ShouldResemble, map[string][]string{segRevA: {k.String()}})
				})
			}
		})

		Convey("two modifies of it, the later written first, drop the postings of every completion below the "+
			"later, as history.bolt drops them at each", func() {
			second := completion(7, segRevC)

			writeSegmentOps(dir, 1, func(w *histSegmentWriter) {
				So(w.addCompletion(&first), ShouldBeNil)
				So(w.addCompletion(&second), ShouldBeNil)
				w.addDrop(k, 8)
				w.addDrop(k, 6)
			})

			So(revDeps(), ShouldBeEmpty)
		})

		Convey("a modify of it before every completion of it in the segment drops none of their postings", func() {
			second := completion(7, segRevC)

			writeSegmentOps(dir, 1, func(w *histSegmentWriter) {
				w.addDrop(k, 3)
				So(w.addCompletion(&first), ShouldBeNil)
				So(w.addCompletion(&second), ShouldBeNil)
			})

			So(revDeps(), ShouldResemble, map[string][]string{segRevA: {k.String()}, segRevB: {k.String()},
				segRevC: {k.String()}})
		})

		Convey("a modify of it in a later segment drops the earlier segment's postings, but not those of a "+
			"completion after it in its own segment", func() {
			writeSegmentOps(dir, 1, func(w *histSegmentWriter) { So(w.addCompletion(&first), ShouldBeNil) })
			writeSegmentOps(dir, 2, func(w *histSegmentWriter) { w.addDrop(k, 6) })

			So(revDeps(), ShouldBeEmpty)

			second := completion(7, segRevC)

			writeSegmentOps(dir, 3, func(w *histSegmentWriter) {
				w.addDrop(k, 6)
				So(w.addCompletion(&second), ShouldBeNil)
			})

			So(revDeps(), ShouldResemble, map[string][]string{segRevC: {k.String()}})
		})
	})
}

// TestHistSegmentFolderSeals covers spec D2 acceptance test 1: the folder
// seals its open segment once it holds histSegmentBytes of records.
func TestHistSegmentFolderSeals(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given 10,000 completions folded with histSegmentBytes 1MiB", t, func() {
		pauseLogFolder()
		logHistSegmentBytes.Store(segTestSealBytes)

		Reset(func() { logHistSegmentBytes.Store(0) })

		s, dir := openTestLogStore(t, ctx)
		jobs := testLogJobs("seal bytes", segTestRepGroup, segTestSealJobs)

		for chunk := range slices.Chunk(jobs, 1000) {
			_, err := s.storeNewJobsGuarded(ctx, chunk, false, nil)
			So(err, ShouldBeNil)
		}

		So(archiveConcurrently(s, jobs, segTestEnd), ShouldBeNil)
		So(s.foldNow(), ShouldBeNil)

		Convey("when sealed, more than one .hist file exists, every block decompresses to at most 65,536 "+
			"bytes, and every key is found by the key index", func() {
			So(s.sealNow(), ShouldBeNil)

			numbers, err := histSegmentNumbers(dir)
			So(err, ShouldBeNil)
			So(len(numbers), ShouldBeGreaterThan, 1)

			sizes := make([]int, 0, len(numbers))
			for _, n := range numbers {
				sizes = append(sizes, segBlockSizes(dir, n)...)
			}

			So(slices.Max(sizes), ShouldBeLessThanOrEqualTo, 65536)

			missing := 0

			for _, job := range jobs {
				if _, found := s.segs().lookup(mustLogKey(job)); !found {
					missing++
				}
			}

			So(missing, ShouldEqual, 0)
			So(segmentHolding(s, jobs), ShouldEqual, 0)
			So(overlayEmpty(s), ShouldBeTrue)

			s.mu.RLock()
			mapped := len(s.state.history)
			s.mu.RUnlock()

			So(mapped, ShouldEqual, 0)
		})
	})
}

// TestHistSegmentWriteFailureRefolded checks that a fold whose write into the
// open segment fails, as a full disk fails it, discards the segment, so the
// next fold writes it again from the folded position and every completion is
// sealed.
func TestHistSegmentWriteFailureRefolded(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given 10 completions folded into the open segment, whose file then fails every write", t, func() {
		pauseLogFolder()

		s, _ := openTestLogStore(t, ctx)

		jobs := append(testLogJobs("seal write fails", segTestRepGroup, 10),
			deferTestJobs(rand.New(rand.NewSource(1)), 0)...) //nolint:gosec // reproducible commands

		_, err := s.storeNewJobsGuarded(ctx, jobs, false, nil)
		So(err, ShouldBeNil)
		So(archiveConcurrently(s, jobs[:10], segTestEnd), ShouldBeNil)
		So(s.foldNow(), ShouldBeNil)

		s.foldMu.Lock()
		So(s.open.f.Close(), ShouldBeNil)
		s.foldMu.Unlock()

		Convey("a seal of the 10 fails, and the next fold and seal hold them", func() {
			So(s.sealNow(), ShouldNotBeNil)

			foldOverlay(s)

			missing := 0

			for _, job := range jobs[:10] {
				if _, found := s.segs().lookup(mustLogKey(job)); !found {
					missing++
				}
			}

			So(missing, ShouldEqual, 0)
			So(overlayEmpty(s), ShouldBeTrue)
		})

		Convey("a fold of 20 more, with commands of 4KiB that fill a block, fails, leaving the 10 committed in "+
			"the open segment and the 20 in the overlay, and the next fold and seal hold all 30", func() {
			So(archiveConcurrently(s, jobs[10:], segTestEnd), ShouldBeNil)
			So(s.foldNow(), ShouldNotBeNil)

			So(segmentHolding(s, jobs[:10]), ShouldEqual, 10)

			entries, _ := overlaySize(s)
			So(entries, ShouldEqual, 20)

			got, errr := s.retrieveCompleteJobsByKeys(jobKeys(jobs))
			So(errr, ShouldBeNil)
			So(got, ShouldHaveLength, 30)

			foldOverlay(s)

			missing := 0

			for _, job := range jobs {
				if _, found := s.segs().lookup(mustLogKey(job)); !found {
					missing++
				}
			}

			So(missing, ShouldEqual, 0)
			So(overlayEmpty(s), ShouldBeTrue)
		})

		Convey("a fold of 20 more that fails, then a fold that holds them, leaves the open segment unsealed "+
			"under a histSegmentBytes just above what the 30 records take", func() {
			logHistSegmentBytes.Store(refoldTestRaw(ctx, t) + 1)

			Reset(func() { logHistSegmentBytes.Store(0) })

			So(archiveConcurrently(s, jobs[10:], segTestEnd), ShouldBeNil)
			So(s.foldNow(), ShouldNotBeNil)
			So(s.foldNow(), ShouldBeNil)
			So(segmentHolding(s, jobs), ShouldEqual, 30)
		})
	})
}

// TestHistSegmentTmpRefolded covers spec D2 acceptance test 2: a .hist.tmp a
// crash leaves is kept to its last fold frame when the store opens, a torn tail
// after it cut, the completions it holds found through the open segment's key
// index, not the overlay, and those after it folded again from the log.
func TestHistSegmentTmpRefolded(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given 100 completions, 50 folded into a sealed segment, 30 into the open one, a .hist.tmp, and 20 "+
		"not folded, and a crash copy with a torn tail after the .hist.tmp's last fold frame", t, func() {
		pauseLogFolder()

		s, dir := openTestLogStore(t, ctx)
		jobs := testLogJobs("seal tmp", segTestRepGroup, 100)

		_, err := s.storeNewJobsGuarded(ctx, jobs, false, nil)
		So(err, ShouldBeNil)
		So(archiveConcurrently(s, jobs[:50], segTestEnd), ShouldBeNil)
		foldOverlay(s)
		So(archiveConcurrently(s, jobs[50:80], segTestEnd), ShouldBeNil)
		So(s.foldNow(), ShouldBeNil)
		So(archiveConcurrently(s, jobs[80:], segTestEnd), ShouldBeNil)

		tmps, err := filepath.Glob(filepath.Join(dir, "*"+histFileExt+storeTmpExt))
		So(err, ShouldBeNil)
		So(tmps, ShouldHaveLength, 1)

		info, err := os.Stat(tmps[0])
		So(err, ShouldBeNil)

		committed := info.Size()

		before, err := s.count(kindComplete)
		So(err, ShouldBeNil)
		So(before, ShouldEqual, 100)

		crashed := filepath.Join(t.TempDir(), "crashed")
		So(copyCrashStore(dir, crashed), ShouldBeNil)

		tornTmp := filepath.Join(crashed, filepath.Base(tmps[0]))
		torn, err := os.OpenFile(tornTmp, os.O_WRONLY|os.O_APPEND, 0)
		So(err, ShouldBeNil)
		_, err = torn.Write(bytes.Repeat([]byte{0xab}, 100))
		So(errors.Join(err, torn.Close()), ShouldBeNil)

		reopened := openLogStoreIn(ctx, crashed)

		Reset(func() { So(reopened.close(ctx), ShouldBeNil) })

		Convey("a close of the store keeps the .hist.tmp, to its last fold frame", func() {
			So(s.close(ctx), ShouldBeNil)

			info, err = os.Stat(tmps[0])
			So(err, ShouldBeNil)
			So(info.Size(), ShouldEqual, committed)
		})

		Convey("it is cut to its last fold frame, the 30 it holds are found through the open segment and not "+
			"the overlay, and the 20 after it are folded again from the log, the count unchanged", func() {
			info, err = os.Stat(tornTmp)
			So(err, ShouldBeNil)
			So(info.Size(), ShouldEqual, committed)

			n, errc := reopened.count(kindComplete)
			So(errc, ShouldBeNil)
			So(n, ShouldEqual, before)

			entries, _ := overlaySize(reopened)
			So(entries, ShouldEqual, 20)
			So(segmentHolding(reopened, jobs[50:80]), ShouldEqual, 30)

			So(reopened.foldNow(), ShouldBeNil)

			n, errc = reopened.count(kindComplete)
			So(errc, ShouldBeNil)
			So(n, ShouldEqual, before)
			So(overlayEmpty(reopened), ShouldBeTrue)
			So(segmentHolding(reopened, jobs[50:]), ShouldEqual, 50)

			missing := 0

			for _, job := range jobs {
				if _, found := reopened.segs().lookup(mustLogKey(job)); !found {
					missing++
				}
			}

			So(missing, ShouldEqual, 0)
		})
	})
}

func TestHistSegmentSealCutShort(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given 30 completions folded into the open segment, and a crash copy whose .hist.tmp has the footer "+
		"and trailer of a seal written after its last fold frame, as a crash in the seal before its rename "+
		"leaves it", t, func() {
		pauseLogFolder()

		s, dir := openTestLogStore(t, ctx)
		jobs := testLogJobs("seal cut short", segTestRepGroup, 30)

		_, err := s.storeNewJobsGuarded(ctx, jobs, false, nil)
		So(err, ShouldBeNil)
		So(archiveConcurrently(s, jobs, segTestEnd), ShouldBeNil)
		So(s.foldNow(), ShouldBeNil)

		w := s.open
		committed := w.open.mark().end
		footer := w.open.foot.footer(slices.Clone(w.open.blocks), w.open.mark().folded)
		footer.repGroupOffs = make([]uint64, len(footer.repGroups))
		tail := wal.AppendFrame(nil, footer.encode())
		tail = append(tail, histTrailer(uint64(committed))...) //nolint:gosec // an offset

		crashed := filepath.Join(t.TempDir(), "crashed")
		So(copyCrashStore(dir, crashed), ShouldBeNil)

		tmp := filepath.Join(crashed, filepath.Base(histSegmentPath(dir, w.n))+storeTmpExt)
		f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_APPEND, 0)
		So(err, ShouldBeNil)
		_, err = f.Write(tail)
		So(errors.Join(err, f.Close()), ShouldBeNil)

		Convey("a reopen cuts the .hist.tmp to its last fold frame and finds all 30 through the open segment, "+
			"and a seal then holds them", func() {
			reopened := openLogStoreIn(ctx, crashed)

			Reset(func() { So(reopened.close(ctx), ShouldBeNil) })

			info, errs := os.Stat(tmp)
			So(errs, ShouldBeNil)
			So(info.Size(), ShouldEqual, committed)

			numbers, errn := histSegmentNumbers(crashed)
			So(errn, ShouldBeNil)
			So(numbers, ShouldBeEmpty)
			So(segmentHolding(reopened, jobs), ShouldEqual, 30)
			So(overlayEmpty(reopened), ShouldBeTrue)

			So(reopened.sealNow(), ShouldBeNil)

			got, errr := reopened.retrieveCompleteJobsByRepGroup(segTestRepGroup)
			So(errr, ShouldBeNil)
			So(got, ShouldHaveLength, 30)
		})
	})
}

// TestHistSegmentOpenKeepsNoRecords checks that what the store holds in
// memory of the folder's open segment keeps alive none of the records its
// completions' jobs were decoded from, whose strings those jobs alias: it
// holds them for up to histSegmentAge, so keeping a record per completion
// would cost the bytes of every command archived in that time.
func TestHistSegmentOpenKeepsNoRecords(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given 2,000 completions of jobs with 16KiB commands, rep, req and dep groups and dep group "+
		"dependencies, archived and not yet folded", t, func() {
		pauseLogFolder()

		s, _ := openTestLogStore(t, ctx)
		pad := strings.Repeat("x", segTestBigCmd)
		jobs := make([]*Job, segTestBigJobs)

		for i := range jobs {
			job := testDBJob(fmt.Sprintf("echo open keeps %d %s", i, pad), fmt.Sprintf("segbig%d", i))
			job.ReqGroup = fmt.Sprintf("segbigreq%d", i)
			job.DepGroups = []string{fmt.Sprintf("segbigdg%d", i)}
			job.Dependencies = Dependencies{NewDepGroupDependency(fmt.Sprintf("segbigdep%d", i))}
			jobs[i] = job
		}

		for chunk := range slices.Chunk(jobs, segTestBigAdd) {
			_, err := s.storeNewJobsGuarded(ctx, chunk, false, nil)
			So(err, ShouldBeNil)
		}

		So(archiveConcurrently(s, jobs, segTestEnd), ShouldBeNil)

		Convey("folding them into the open segment grows the heap by far less than their commands' bytes", func() {
			runtime.GC()

			var before, after runtime.MemStats

			runtime.ReadMemStats(&before)

			So(s.foldNow(), ShouldBeNil)

			runtime.GC()
			runtime.ReadMemStats(&after)

			var growth uint64
			if after.HeapInuse > before.HeapInuse {
				growth = after.HeapInuse - before.HeapInuse
			}

			So(growth, ShouldBeLessThan, segTestBigJobs*segTestBigCmd/2)

			entries, _ := overlaySize(s)
			So(entries, ShouldEqual, 0)
			So(segmentHolding(s, jobs), ShouldEqual, segTestBigJobs)
		})
	})
}

func TestHistSegmentFoldFrameOfMissingBlock(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given 10 completions folded into the open segment, and a crash copy whose .hist.tmp has, after its "+
		"last fold frame, a whole fold frame of a completion in a block it does not hold", t, func() {
		pauseLogFolder()

		s, dir := openTestLogStore(t, ctx)
		jobs := testLogJobs("fold frame missing block", segTestRepGroup, 10)

		_, err := s.storeNewJobsGuarded(ctx, jobs, false, nil)
		So(err, ShouldBeNil)
		So(archiveConcurrently(s, jobs, segTestEnd), ShouldBeNil)
		So(s.foldNow(), ShouldBeNil)

		w := s.open
		mark := w.open.mark()
		stray := mustLogKey(testDBJob("echo fold frame stray", segTestRepGroup))
		missing := uint32(len(w.open.blocks)) + 5 //nolint:gosec // a few blocks
		delta := histFoldDelta{complete: []histFoldJob{{key: stray, seq: 1 << 40, block: missing,
			repGroup: segTestRepGroup}}}
		bad := wal.AppendFrame(nil, delta.encode(historyPos{file: mark.folded.file, off: mark.folded.off + 1},
			w.started, mark.raw))

		crashed := filepath.Join(t.TempDir(), "crashed")
		So(copyCrashStore(dir, crashed), ShouldBeNil)

		tmp := filepath.Join(crashed, filepath.Base(histSegmentPath(dir, w.n))+storeTmpExt)
		f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_APPEND, 0)
		So(err, ShouldBeNil)
		_, err = f.Write(bad)
		So(errors.Join(err, f.Close()), ShouldBeNil)

		Convey("a reopen ends the open segment before that frame, holding the 10 and not the stray key", func() {
			reopened := openLogStoreIn(ctx, crashed)

			Reset(func() { So(reopened.close(ctx), ShouldBeNil) })

			info, errs := os.Stat(tmp)
			So(errs, ShouldBeNil)
			So(info.Size(), ShouldEqual, mark.end)
			So(segmentHolding(reopened, jobs), ShouldEqual, 10)

			_, found := reopened.segs().lookup(stray)
			So(found, ShouldBeFalse)
		})
	})
}

func TestHistSegmentOpenTmpLeftovers(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given 10 completions folded and sealed into segment 1, and a crash copy holding a .hist.tmp of "+
		"segment 7, which no open segment can be, and segment 2's .hist.tmp holding a block but no fold "+
		"frame, as a crash before an open segment's first commit leaves it", t, func() {
		pauseLogFolder()

		s, dir := openTestLogStore(t, ctx)
		jobs := testLogJobs("open tmp leftovers", segTestRepGroup, 10)

		_, err := s.storeNewJobsGuarded(ctx, jobs, false, nil)
		So(err, ShouldBeNil)
		So(archiveConcurrently(s, jobs, segTestEnd), ShouldBeNil)
		foldOverlay(s)

		folded := s.segs().folded

		crashed := filepath.Join(t.TempDir(), "crashed")
		So(copyCrashStore(dir, crashed), ShouldBeNil)

		stray := histSegmentPath(crashed, 7) + storeTmpExt
		So(os.WriteFile(stray, []byte("stray"), dbFilePermission), ShouldBeNil)

		block, err := wal.AppendBlock(nil, wal.CodecZstd, wal.AppendFrame(nil, []byte("record")))
		So(err, ShouldBeNil)

		uncommitted := histSegmentPath(crashed, 2) + storeTmpExt
		So(os.WriteFile(uncommitted, block, dbFilePermission), ShouldBeNil)

		Convey("a reopen removes both, keeping the folded position the sealed segment covers", func() {
			reopened := openLogStoreIn(ctx, crashed)

			Reset(func() { So(reopened.close(ctx), ShouldBeNil) })

			So(stray, shouldNotExist)
			So(uncommitted, shouldNotExist)

			reopened.mu.RLock()
			So(reopened.state.folded, ShouldResemble, folded)
			reopened.mu.RUnlock()

			So(segmentHolding(reopened, jobs), ShouldEqual, 0)
		})
	})
}

// writeSegment writes and seals segment n in dir holding complete, rglookups
// of lookups' keys under segTestLookupGroup, and samples, covering the log up
// to folded.
func writeSegment(dir string, n uint32, complete []historyFolded, lookups []logKey, samples []histSample,
	folded historyPos) {
	w, err := createHistSegment(dir, n, new(codec.BincHandle))
	So(err, ShouldBeNil)

	for i := range complete {
		So(w.addCompletion(&complete[i]), ShouldBeNil)
	}

	for i, k := range lookups {
		So(w.addLookup(segTestLookupGroup, k, uint64(i+1)), ShouldBeNil)
	}

	w.addSamples(samples...)

	So(w.seal(folded), ShouldBeNil)
}

// segCompletion returns the i'th completed job of the segment tests, of rep
// group rg, depending on dep group "segdep<i%3>" and in dep group "segdg<i%2>", as a
// fold would hand it to a segment, with seq.
func segCompletion(i int, rg string, seq uint64) historyFolded {
	job := testDBArchivedJob(fmt.Sprintf("echo seg %d", i), rg, segTestEnd)
	job.EndTime = segTestEnd.Add(time.Duration(i) * time.Second)
	job.StartTime = job.EndTime.Add(-time.Second)
	job.DepGroups = []string{fmt.Sprintf("segdg%d", i%2)}
	job.Dependencies = Dependencies{NewDepGroupDependency(fmt.Sprintf("segdep%d", i%3))}

	k, err := parseLogKey(job.Key())
	So(err, ShouldBeNil)

	return historyFolded{key: k, seq: seq, job: job}
}

// segmentHolding returns how many of jobs s's open history segment holds.
func segmentHolding(s *logStore, jobs []*Job) int {
	n := 0

	for _, job := range jobs {
		if ref, found := s.segs().lookup(mustLogKey(job)); found && ref.seg.open != nil {
			n++
		}
	}

	return n
}

// refoldTestRaw returns the uncompressed bytes of records that the 30
// completions of TestHistSegmentWriteFailureRefolded take in an open segment
// they are folded into with no failure.
func refoldTestRaw(ctx context.Context, t *testing.T) int64 {
	t.Helper()

	s, _ := openTestLogStore(t, ctx)

	jobs := append(testLogJobs("seal write fails", segTestRepGroup, 10),
		deferTestJobs(rand.New(rand.NewSource(1)), 0)...) //nolint:gosec // reproducible commands

	_, err := s.storeNewJobsGuarded(ctx, jobs, false, nil)
	So(err, ShouldBeNil)
	So(archiveConcurrently(s, jobs, segTestEnd), ShouldBeNil)
	So(s.foldNow(), ShouldBeNil)

	s.foldMu.Lock()
	defer s.foldMu.Unlock()

	return s.open.raw
}

// segSectionSize returns the memory size the footer cache gives section of
// segment n in dir.
func segSectionSize(dir string, n uint32, section histSection) int64 {
	footer, _, _, err := readHistFooter(dir, n)
	So(err, ShouldBeNil)

	_, size := footer.only(section)

	return size
}

// segReadBarrier returns a func that n callers call at once: each returns
// true once all n have called it, or false if they have not within
// segTestBarrierWait.
func segReadBarrier(n int) func() bool {
	var arrived sync.WaitGroup

	arrived.Add(n)

	all := make(chan struct{})

	go func() {
		arrived.Wait()
		close(all)
	}()

	return func() bool {
		arrived.Done()

		select {
		case <-all:
			return true
		case <-time.After(segTestBarrierWait):
			return false
		}
	}
}

// segNumbersFrom returns the segment numbers from to through, ascending.
func segNumbersFrom(from, through uint32) []uint32 {
	numbers := make([]uint32, 0, through-from+1)
	for n := from; n <= through; n++ {
		numbers = append(numbers, n)
	}

	return numbers
}

// segBlockSizes returns the decompressed size of each block of segment n in
// dir, read through the footer's block offsets.
func segBlockSizes(dir string, n uint32) []int {
	footer, _, _, err := readHistFooter(dir, n)
	So(err, ShouldBeNil)

	f, err := os.Open(histSegmentPath(dir, n))
	So(err, ShouldBeNil)

	defer func() { So(f.Close(), ShouldBeNil) }()

	sizes := make([]int, len(footer.blocks))

	for i, off := range footer.blocks {
		So(wal.ReadFrame(f, off, func(_ wal.Ref, rec []byte) error {
			sizes[i] += wal.FrameHeader + len(rec)

			return nil
		}), ShouldBeNil)
	}

	return sizes
}

// segJobMatches reports whether x gives back want, with seq, as k's history
// entry.
func segJobMatches(x *histIndex, k logKey, want *Job, seq uint64) bool {
	job, gotSeq, found, err := x.job(k, new(codec.BincHandle))
	if err != nil || !found || gotSeq != seq || job.Key() != k.String() {
		return false
	}

	flat, err := flatCopy(want)

	return err == nil && persistedEqual(persistedCopy(job), flat)
}

// flatCopy returns the persisted fields of job as a segment's flat records give
// it back.
func flatCopy(job *Job) (*Job, error) {
	ch := new(codec.BincHandle)

	spec, err := appendFlatSpec(nil, job, ch)
	if err != nil {
		return nil, err
	}

	rs := newLogRunState(job)

	got, err := jobOfFlat(spec, appendFlatRunState(nil, &rs), ch)
	if err != nil {
		return nil, err
	}

	return persistedCopy(got), nil
}

// persistedEqual reports whether a and b, persisted copies, are equal.
func persistedEqual(a, b *Job) bool {
	return string(canonicalBinc(a)) == string(canonicalBinc(b))
}

// damageSegment replaces segment n in dir with damage applied to its bytes.
func damageSegment(dir string, n uint32, damage func(data []byte) []byte) {
	path := histSegmentPath(dir, n)

	data, err := os.ReadFile(path)
	So(err, ShouldBeNil)
	So(os.WriteFile(path, damage(data), dbFilePermission), ShouldBeNil)
}

// withFooter returns a segment's bytes with its footer payload replaced by
// footer, in a whole frame, and its trailer naming it.
func withFooter(data, footer []byte) []byte {
	before, _ := segTrailer(data)
	out := wal.AppendFrame(slices.Clone(before), footer)

	return append(out, histTrailer(uint64(len(before)))...)
}

// segTrailer splits a segment's bytes into everything before its footer and
// its footer's payload.
func segTrailer(data []byte) (before, footer []byte) {
	off := binary.LittleEndian.Uint64(data[len(data)-histTrailerLen:])
	frame := data[off : len(data)-histTrailerLen]

	return data[:off], frame[wal.FrameHeader:]
}

func TestHistSegmentOpenTmpNotRegular(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a closed log store with no history segment", t, func() {
		s, dir := openTestLogStore(t, ctx)
		So(s.close(ctx), ShouldBeNil)

		open := histSegmentPath(dir, 1) + storeTmpExt

		Convey("a directory at the open segment's name, holding a file, fails a reopen naming it, and is left",
			func() {
				So(os.Mkdir(open, logStoreDirPerm), ShouldBeNil)
				plantFileHolding(filepath.Join(open, "precious.txt"), "precious")

				soRefusedOpenSegment(ctx, dir, open)
				So(filepath.Join(open, "precious.txt"), shouldExist)
			})

		Convey("a dangling symbolic link at the open segment's name fails a reopen naming it, and is left",
			func() {
				So(os.Symlink(filepath.Join(t.TempDir(), "absent"), open), ShouldBeNil)

				soRefusedOpenSegment(ctx, dir, open)
				So(open, shouldExist)
			})
	})

	Convey("Given 10 completions folded into the open segment, and a crash copy whose .hist.tmp is a symbolic "+
		"link to that segment's file, moved out of the store", t, func() {
		pauseLogFolder()

		s, dir := openTestLogStore(t, ctx)
		jobs := testLogJobs("open tmp symlink", segTestRepGroup, 10)

		_, err := s.storeNewJobsGuarded(ctx, jobs, false, nil)
		So(err, ShouldBeNil)
		So(archiveConcurrently(s, jobs, segTestEnd), ShouldBeNil)
		So(s.foldNow(), ShouldBeNil)

		n := s.open.n

		crashed := filepath.Join(t.TempDir(), "crashed")
		So(copyCrashStore(dir, crashed), ShouldBeNil)

		open := histSegmentPath(crashed, n) + storeTmpExt
		outside := filepath.Join(t.TempDir(), "outside")
		So(os.Rename(open, outside), ShouldBeNil)
		So(os.Symlink(outside, open), ShouldBeNil)

		before, err := os.ReadFile(outside)
		So(err, ShouldBeNil)

		Convey("a reopen fails naming the link, leaving it and the file it points to as they were", func() {
			soRefusedOpenSegment(ctx, crashed, open)

			target, err := os.Readlink(open)
			So(err, ShouldBeNil)
			So(target, ShouldEqual, outside)

			after, err := os.ReadFile(outside)
			So(err, ShouldBeNil)
			So(after, ShouldResemble, before)
		})
	})

	Convey("Given a store directory and a file outside it", t, func() {
		dir := t.TempDir()
		outside := filepath.Join(t.TempDir(), "outside")
		plantFileHolding(outside, "precious")

		open := histSegmentPath(dir, 1) + storeTmpExt

		Convey("starting segment 1 over a symbolic link to that file at its .tmp's name fails naming it, "+
			"leaving both", func() {
			So(os.Symlink(outside, open), ShouldBeNil)

			_, err := createHistSegment(dir, 1, new(codec.BincHandle))
			soStoreNameTaken(err, open)
			soLinkToPrecious(open, outside)
		})

		Convey("loading open segment 1 with a symbolic link to that file at its .tmp's name fails naming it, "+
			"leaving both", func() {
			So(os.Symlink(outside, open), ShouldBeNil)

			w, err := loadHistOpen(dir, 1, new(codec.BincHandle))
			So(w, ShouldBeNil)
			soStoreNameTaken(err, open)
			soLinkToPrecious(open, outside)
		})

		Convey("starting segment 1 over a directory at its .tmp's name fails naming it, leaving it", func() {
			So(os.Mkdir(open, logStoreDirPerm), ShouldBeNil)

			_, err := createHistSegment(dir, 1, new(codec.BincHandle))
			soStoreNameTaken(err, open)

			info, err := os.Lstat(open)
			So(err, ShouldBeNil)
			So(info.IsDir(), ShouldBeTrue)
		})

		Convey("cutting segment 1 back after its .tmp is replaced by a symbolic link to that file fails "+
			"naming it, leaving both", func() {
			w, err := createHistSegment(dir, 1, new(codec.BincHandle))
			So(err, ShouldBeNil)

			Reset(func() { _ = w.f.Close() })

			So(os.Remove(open), ShouldBeNil)
			So(os.Symlink(outside, open), ShouldBeNil)

			soStoreNameTaken(w.reset(), open)
			soLinkToPrecious(open, outside)
		})
	})
}

// soRefusedOpenSegment asserts that opening the log store in dir fails with
// errStoreNameTaken naming open, the open segment's .tmp, and not with
// errStoreCorrupt, so that nothing is restored over it.
func soRefusedOpenSegment(ctx context.Context, dir, open string) {
	reopened, err := openLogStore(ctx, dir)
	if reopened != nil {
		So(reopened.close(ctx), ShouldBeNil)
	}

	soStoreNameTaken(err, open)
	So(errors.Is(err, errStoreCorrupt), ShouldBeFalse)
}

// soStoreNameTaken asserts that err is errStoreNameTaken naming path.
func soStoreNameTaken(err error, path string) {
	So(err, ShouldWrap, errStoreNameTaken)
	So(err.Error(), ShouldContainSubstring, path)
}

// soLinkToPrecious asserts that path is a symbolic link naming target, which
// still holds "precious".
func soLinkToPrecious(path, target string) {
	soLinkTo(path, target)

	data, err := os.ReadFile(target)
	So(err, ShouldBeNil)
	So(string(data), ShouldEqual, "precious")
}

func TestHistFooterMemSize(t *testing.T) {
	Convey("Given a sealed segment of 200,000 completions, its footer's memSize is within 1% of the heap it takes",
		t, func() {
			dir := t.TempDir()
			job := testDBArchivedJob("echo footer size", segTestRepGroup, segTestEnd)
			job.DepGroups = []string{"segdg"}
			job.Dependencies = Dependencies{NewDepGroupDependency("segdep")}

			w, err := createHistSegment(dir, 1, new(codec.BincHandle))
			So(err, ShouldBeNil)

			failed := 0

			for i := range segTestFooterKeys {
				c := historyFolded{key: segTestKey(i), seq: uint64(i + 1), job: job}
				if w.addCompletion(&c) != nil {
					failed++
				}
			}

			So(failed, ShouldEqual, 0)
			So(w.seal(historyPos{}), ShouldBeNil)

			runtime.GC()

			var before runtime.MemStats

			runtime.ReadMemStats(&before)

			footer, _, length, err := readHistFooter(dir, 1)
			So(err, ShouldBeNil)

			runtime.GC()

			var after runtime.MemStats

			runtime.ReadMemStats(&after)

			var growth int64
			if after.HeapAlloc > before.HeapAlloc {
				growth = int64(after.HeapAlloc - before.HeapAlloc) //nolint:gosec // a heap size
			}

			size := footer.memSize(length)
			t.Logf("footer of %d bytes: memSize %d, heap growth %d", length, size, growth)

			// The heap rounds each big allocation up to whole pages, which
			// memSize leaves out: some KB, where leaving out the raw bytes or
			// the key section would leave out MBs.
			So(footer.keys, ShouldHaveLength, segTestFooterKeys)
			So(size, ShouldBeGreaterThanOrEqualTo, growth-growth/segTestFooterSlack)
			So(size, ShouldBeLessThanOrEqualTo, growth+growth/segTestFooterSlack)

			runtime.KeepAlive(footer)
		})
}

func TestHistKeyIndexMemory(t *testing.T) {
	if testing.Short() {
		t.Skip("indexes a million keys")
	}

	Convey("Given 1,000,000 completed keys in sealed segments, each with a req group sample, when indexed", t, func() {
		dir := t.TempDir()
		job := testDBArchivedJob("echo key index", segTestRepGroup, segTestEnd)
		perSegment := segTestKeys / segTestKeySegments

		for n := range segTestKeySegments {
			w, err := createHistSegment(dir, uint32(n+1), new(codec.BincHandle))
			So(err, ShouldBeNil)

			failed := 0

			for i := range perSegment {
				c := historyFolded{key: segTestKey(n*perSegment + i), seq: uint64(n*perSegment + i + 1), job: job}
				if w.addCompletion(&c) != nil {
					failed++
				}
			}

			So(failed, ShouldEqual, 0)

			w.addSamples(histSample{kind: histSampleRAM, reqGroup: segTestKeyReqGroup(n), value: n + 1})

			So(w.seal(historyPos{}), ShouldBeNil)
		}

		runtime.GC()

		var before runtime.MemStats

		runtime.ReadMemStats(&before)

		x, err := loadHistIndex(dir)
		So(err, ShouldBeNil)

		runtime.GC()

		var after runtime.MemStats

		runtime.ReadMemStats(&after)

		var growth uint64
		if after.HeapAlloc > before.HeapAlloc {
			growth = after.HeapAlloc - before.HeapAlloc
		}

		t.Logf("key index heap growth for %d keys: %d bytes", segTestKeys, growth)

		Convey("the key index's heap growth is under 47MB, and it finds every key and sample", func() {
			So(growth, ShouldBeLessThan, segTestKeyIndexMax)

			missing := 0

			for i := range segTestKeys {
				if _, found := x.lookup(segTestKey(i)); !found {
					missing++
				}
			}

			So(missing, ShouldEqual, 0)

			_, found := x.lookup(segTestKey(segTestKeys))
			So(found, ShouldBeFalse)

			for n := range segTestKeySegments {
				So(x.sampleValues(segTestKeyReqGroup(n), histSampleRAM), ShouldResemble, []int{n + 1})
			}
		})

		runtime.KeepAlive(x)
	})
}

// segTestKey returns the i'th of test 5's keys.
func segTestKey(i int) logKey {
	var k logKey

	binary.BigEndian.PutUint64(k[8:], uint64(i)) //nolint:gosec // not negative
	copy(k[:8], strings.Repeat("k", 8))

	return k
}

// segTestKeyReqGroup returns the req group of test 5's n'th segment's sample:
// one per segment, so the index's samples hold a name from every footer.
func segTestKeyReqGroup(n int) string {
	return fmt.Sprintf("keyidx-rg%d", n)
}

func TestHistFooterParse(t *testing.T) {
	Convey("A footer parses back to what was encoded", t, func() {
		f := testFooter()

		got, err := parseHistFooter(f.encode())
		So(err, ShouldBeNil)
		So(got, ShouldResemble, f)

		got, err = parseHistFooter((&histFooter{}).encode())
		So(err, ShouldBeNil)
		So(got.keys, ShouldBeEmpty)

		f.lookupKeys = []histLookupKey{{key: logKey{1}, rg: 1}} // the last of its 2 rep groups

		got, err = parseHistFooter(f.encode())
		So(err, ShouldBeNil)
		So(got.lookupKeys, ShouldResemble, f.lookupKeys)
	})

	Convey("A footer is refused as malformed", t, func() {
		malformed := map[string]func(f *histFooter){
			"with blocks out of order":        func(f *histFooter) { f.blocks[0], f.blocks[1] = 100, 0 },
			"with keys out of order":          func(f *histFooter) { f.keys[0], f.keys[1] = f.keys[1], f.keys[0] },
			"with a key twice":                func(f *histFooter) { f.keys[1].key = f.keys[0].key },
			"with a key's block not in it":    func(f *histFooter) { f.keys[1].block = 2 },
			"with end times out of order":     func(f *histFooter) { f.endTimes[0].end = 8 },
			"with an end time's block absent": func(f *histFooter) { f.endTimes[0].block = 2 },
			"with rep groups out of order":    func(f *histFooter) { f.repGroups[0].name = "c" },
			"with a posting's keys unsorted":  func(f *histFooter) { f.revDeps[0].keys[0] = logKey{3} },
			"with reverse dep groups out of order": func(f *histFooter) {
				f.revDeps = append(f.revDeps, histPosting{name: "a"})
			},
			"with rep group ends out of order": func(f *histFooter) { f.repGroupEnds[1].name = "a" },
			"with samples out of order":        func(f *histFooter) { f.samples[0].value = 2 },
			"with a sample of no kind":         func(f *histFooter) { f.samples[2].kind = histSampleKinds },
			"with drops out of order":          func(f *histFooter) { f.drops[0], f.drops[1] = f.drops[1], f.drops[0] },
			"with a drop twice":                func(f *histFooter) { f.drops[1] = f.drops[0] },
			"with an rglookup by key of a rep group it lacks": func(f *histFooter) {
				f.lookupKeys = []histLookupKey{{key: logKey{1}, rg: 2}} // it has 2 rep groups
			},
		}

		for name, change := range malformed {
			f := testFooter()
			change(f)

			_, err := parseHistFooter(f.encode())
			So(fmt.Sprintf("%s: %v", name, err), ShouldEqual, name+": "+errHistFooterMalformed.Error())
		}

		encoded := testFooter().encode()

		for _, bad := range [][]byte{nil, {0}, encoded[:len(encoded)-1], append(slices.Clone(encoded), 0)} {
			_, err := parseHistFooter(bad)
			So(err, ShouldEqual, errHistFooterMalformed)
		}
	})

	Convey("A footer claiming more entries than it could hold is refused without allocating them", t, func() {
		huge := binary.AppendUvarint([]byte{histFooterVersion}, 1<<40)

		_, err := parseHistFooter(huge)
		So(err, ShouldEqual, errHistFooterMalformed)
	})
}

// FuzzHistFooter: parsing any bytes never panics, and a footer that parses
// encodes back to bytes that parse to it.
func FuzzHistFooter(f *testing.F) {
	encoded := testFooter().encode()

	f.Add(encoded)
	f.Add((&histFooter{}).encode())
	f.Add(encoded[:len(encoded)/2])
	f.Add([]byte{})
	f.Add([]byte{histFooterVersion + 1})
	f.Add(binary.AppendUvarint([]byte{histFooterVersion}, 1<<40))

	f.Fuzz(func(t *testing.T, b []byte) {
		footer, err := parseHistFooter(b)
		if err != nil {
			return
		}

		again, err := parseHistFooter(footer.encode())
		if err != nil || fmt.Sprint(again) != fmt.Sprint(footer) {
			t.Fatalf("footer %v did not round-trip: %v, %v", footer, again, err)
		}
	})
}

// testFooter returns a footer with an entry in every section.
func testFooter() *histFooter {
	return &histFooter{
		blocks: []uint64{0, 100},
		folded: historyPos{file: 2, off: 77},
		maxSeq: 9,
		keys: []histKeyEntry{
			{key: logKey{1}, seq: 3, block: 0, idx: 1},
			{key: logKey{2}, seq: 9, block: 1, idx: 0},
		},
		endTimes:     []histEndTime{{end: -5, key: logKey{2}, block: 1}, {end: 7, key: logKey{1}, idx: 1}},
		repGroups:    []histPosting{{name: "a"}, {name: "b"}},
		repGroupOffs: []uint64{110, 130},
		revDeps:      []histPosting{{name: "r", keys: []logKey{{1}, {2}}}},
		repGroupEnds: []histGroupEnd{{name: "a", end: 7}, {name: "b", end: -1}},
		samples: []histSample{
			{kind: histSampleRAM, reqGroup: "q", value: 1},
			{kind: histSampleRAM, reqGroup: "q", value: 2},
			{kind: histSampleSecs, reqGroup: "a", value: 0},
		},
		drops:     []logKey{{1}, {3}},
		facetOffs: []uint64{0, 150},
	}
}

func TestHistTrailer(t *testing.T) {
	Convey("A trailer is the footer offset, the CRC-32C of it and WRHIST01", t, func() {
		trailer := histTrailer(0x0102030405060708)

		So(trailer, ShouldHaveLength, histTrailerLen)
		So(binary.LittleEndian.Uint64(trailer), ShouldEqual, uint64(0x0102030405060708))
		So(binary.LittleEndian.Uint32(trailer[8:]), ShouldEqual, segTrailerCRC(0x0102030405060708))
		So(string(trailer[12:]), ShouldEqual, "WRHIST01")
	})
}

// segTrailerCRC returns the CRC a trailer holds of footer offset off, as a
// check that histTrailer computes it over the offset alone.
func segTrailerCRC(off uint64) uint32 {
	return crc32.Checksum(binary.LittleEndian.AppendUint64(nil, off), crc32.MakeTable(crc32.Castagnoli))
}

func TestSortByLogKey(t *testing.T) {
	Convey("sortByLogKey sorts as a comparison sort does", t, func() {
		for _, samePrefix := range []bool{false, true} {
			for _, n := range []int{100, histRadixMin + 3616} {
				keys := spreadLogKeys(n, samePrefix)
				want := slices.Clone(keys)
				slices.SortFunc(want, compareLogKeys)

				sortByLogKey(keys, func(k logKey) logKey { return k })
				So(slices.Equal(keys, want), ShouldBeTrue)
			}
		}
	})
}

func TestHistFoldFrameWideFields(t *testing.T) {
	Convey("Given a fold frame of a commit in wal file 1 with one completed job, in block 1 at index 0", t, func() {
		job := histFoldJob{key: spreadLogKeys(1, false)[0], seq: 1, block: 1, repGroup: "rg"}
		delta := histFoldDelta{complete: []histFoldJob{job}}
		frame := delta.encode(historyPos{file: 1, off: 2}, time.Unix(0, 0), 3)

		parsed, ok := parseHistFoldFrame(frame)
		So(ok, ShouldBeTrue)
		So(parsed.mark.folded, ShouldResemble, historyPos{file: 1, off: 2})
		So(parsed.delta.complete, ShouldHaveLength, 1)
		So(parsed.delta.complete[0].block, ShouldEqual, 1)

		blockAt := bytes.Index(frame, job.append(nil)) + logKeyLen + 1
		So(blockAt, ShouldBeGreaterThan, logKeyLen)

		// widened replaces the 1-byte uvarint at i in frame with one of v.
		widened := func(i int, v uint64) []byte {
			wide := slices.Clone(frame[:i])
			wide = binary.AppendUvarint(wide, v)

			return append(wide, frame[i+1:]...)
		}

		Convey("one whose wal file number, block or index is 2^32 or more is not a whole one", func() {
			for _, v := range []uint64{math.MaxUint32 + 1, math.MaxUint32 + 2, math.MaxUint64} {
				for _, i := range []int{1, blockAt, blockAt + 1} {
					_, ok = parseHistFoldFrame(widened(i, v))
					So(ok, ShouldBeFalse)
				}
			}
		})

		Convey("one whose values are as wide as 32 bits still parses", func() {
			_, ok = parseHistFoldFrame(widened(1, math.MaxUint32))
			So(ok, ShouldBeTrue)

			parsed, ok = parseHistFoldFrame(widened(blockAt, math.MaxUint32))
			So(ok, ShouldBeTrue)
			So(parsed.delta.complete[0].block, ShouldEqual, uint32(math.MaxUint32))
		})

		// rawAt is the raw byte count's, after the 1-byte tag, wal file,
		// offset and start time.
		rawAt := 4
		So(frame[rawAt], ShouldEqual, 3)

		Convey("one whose raw byte count is 2^63 or more is not a whole one", func() {
			for _, v := range []uint64{math.MaxInt64 + 1, math.MaxUint64} {
				_, ok = parseHistFoldFrame(widened(rawAt, v))
				So(ok, ShouldBeFalse)
			}
		})

		Convey("one whose raw byte count is as wide as 63 bits still parses", func() {
			parsed, ok = parseHistFoldFrame(widened(rawAt, math.MaxInt64))
			So(ok, ShouldBeTrue)
			So(parsed.mark.raw, ShouldEqual, int64(math.MaxInt64))
		})
	})
}

// spreadLogKeys returns n log keys, the first bytes of the sha256 sums of 0
// to n-1, so spread evenly as job keys, md5 sums, are; or, if samePrefix,
// with their first two bytes all the same, so that one bucket of sortByLogKey
// holds them all.
func spreadLogKeys(n int, samePrefix bool) []logKey {
	keys := make([]logKey, n)

	for i := range keys {
		var b [8]byte

		binary.BigEndian.PutUint64(b[:], uint64(i))
		sum := sha256.Sum256(b[:])
		keys[i] = logKey(sum[:logKeyLen])

		if samePrefix {
			keys[i][0], keys[i][1] = 7, 7
		}
	}

	return keys
}
