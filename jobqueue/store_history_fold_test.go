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

// Tests of the log store's history and overlay (spec "Folder and history")
// beyond D1's acceptance tests: history queries answer as the bbolt store's did
// however much of history is folded, and folded history survives reopening.
// Until F5 retired bbolt they asked the bbolt store the same questions; now
// they compare with its answers, recorded at commit 29b86170 (see
// testdata/README.md, "bolt/"). Until 2d.1 (2026-11-29) they also tested
// history.bolt, which no store now holds.

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	jqs "github.com/VertebrateResequencing/wr/jobqueue/scheduler"
	"github.com/VertebrateResequencing/wr/jobqueue/wal"
	. "github.com/smartystreets/goconvey/convey"
)

const (
	// historyNeverRepGroup is a rep group no job is ever added under.
	historyNeverRepGroup = "never"

	// boltHistoryScenarioFile holds historyScenario's answers as a bbolt store
	// gave them, and boltLearnedSamplesFile what a bbolt store holding
	// histLearnedSamples' samples gave, both recorded when wr still had it.
	boltHistoryScenarioFile = "testdata/bolt/history_scenario_answers.json"
	boltLearnedSamplesFile  = "testdata/bolt/hist_learned_samples.json"
)

const (
	// c2SmallHistorySize and c2LargeHistorySize are the completed-only
	// history sizes TestLogStoreFastStartupNoHistoryScan opens a store with.
	c2SmallHistorySize = 25000
	c2LargeHistorySize = 250000

	// c2AbsoluteStartupLimit is the "within a few seconds" absolute bound: even
	// the large-history startup must be responsive.
	c2AbsoluteStartupLimit = 5 * time.Second

	// c2StartupSamples is how many times each startup is timed. The figure used
	// is the FASTEST of them: scheduling noise on a shared runner only ever adds
	// time, never removes it, so the minimum is the best estimate of the real
	// startup cost.
	c2StartupSamples = 3

	c2HistoryRepGroupPrefix = "reliable2-history-group-"
)

const (
	// histSamplesReqGroup is the req group whose samples
	// TestHistorySegmentLearnedSamples puts in both of its segments, and
	// histSamplesBothFrom the first of its 300 RAM samples in both, so that
	// its highest are, and counting them twice would move the recommendation.
	histSamplesReqGroup = "q"
	histSamplesBothFrom = 250

	// histSamplesFirstGroup is a req group whose samples only the first
	// segment holds. Its name is from when that was history.bolt; the
	// recorded answers name it.
	histSamplesFirstGroup = "boltonly"

	// histSamplesPrefixedGroup is a req group whose name starts with
	// histSamplesReqGroup's, whose samples the first segment holds after its
	// keys.
	histSamplesPrefixedGroup = "qx"

	// histSamplesRAM is histSamplesReqGroup's learned RAM: the 285th of its
	// 300 RAM samples in value order, their 95th percentile.
	histSamplesRAM = 100 + 7*284
)

func TestStoreArchivedDependentsFromSegments(t *testing.T) {
	if runnermode || servermode {
		return
	}

	archivedDependentsScenarios(t, []archivedDependentsRestart{
		{name: "folded, its history sealed into segments and reopened", foldBefore: true,
			reopen: reopenFromSegments},
		{name: "folded, checkpointed, its history sealed into segments and reopened", foldBefore: true,
			checkpoint: true, reopen: reopenFromSegments},
	})
}

// historyTestStore is what the history tests ask of a store.
type historyTestStore interface {
	historyQuerier
	historyArchiver
	storeNewJobsGuarded(ctx context.Context, jobs []*Job, ignoreAdded bool,
		guard *rerunGuard) (storedNewJobs, error)
	storeRepGroupLookups(ctx context.Context, jobs []*Job) error
	spendArchivedBytesByRepGroup(repgroup string, budget *archivedBytesBudget) error
}

// historyAnswers is every history query's answer about the scenario, with
// jobs and summaries as strings, so that the stores' answers compare.
type historyAnswers struct {
	Complete  map[string]bool
	ByKeys    []string
	ByRG      map[string][]string
	Oldest    map[string][]string
	Counted   map[string]map[string]int
	Fetched   map[string]map[string]int
	Recent    map[string][]string
	Last      map[string]time.Time
	Status    map[string]string
	Details   map[string]string
	Has       map[string]bool
	RepGroups []string
	Priced    map[string]int
	TooBig    map[string]bool
}

// boltHistoryAnswers is what a bbolt store answered about historyScenario:
// every history query after stage 1, stage 2's breakdown of duplicates, and
// every history query after stage 2.
type boltHistoryAnswers struct {
	Stage1     historyAnswers
	Duplicates DuplicateBreakdown
	Stage2     historyAnswers
}

// boltHistoryScenario returns the answers in boltHistoryScenarioFile, after
// checking they are of a history in which stage 2 changed what stage 1 left,
// so that a store answering as of either stage cannot match both.
func boltHistoryScenario() boltHistoryAnswers {
	content, err := os.ReadFile(boltHistoryScenarioFile)
	So(err, ShouldBeNil)

	var want boltHistoryAnswers

	So(json.Unmarshal(content, &want), ShouldBeNil)

	So(want.Stage2.Recent, ShouldNotResemble, want.Stage1.Recent)
	So(want.Stage1.ByRG[historyTestRepGroup], ShouldHaveLength, 2)
	So(want.Stage2.Last[historyTestRepGroup].After(want.Stage1.Last[historyTestRepGroup]), ShouldBeTrue)
	So(want.Duplicates.Complete, ShouldEqual, 2)
	So(want.Duplicates.CompleteSameRepGroup, ShouldEqual, 1)
	So(want.Duplicates.OtherRepGroups, ShouldHaveLength, 1)
	So(want.Stage2.Last["rg2"].Before(want.Stage2.Last["rgz"]), ShouldBeTrue)

	return want
}

func TestLogStoreHistoryMatchesBolt(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given the answers a bbolt store gave about a history, and the same history in a log store", t, func() {
		pauseLogFolder()

		h := newHistoryScenario()
		want := boltHistoryScenario()

		s, _ := openTestLogStore(t, ctx)
		h.stage1(ctx, s)

		Convey("the log store answers every history query as bbolt did with nothing folded", func() {
			So(historyJSON(h.answers(s)), ShouldEqual, historyJSON(want.Stage1))
			So(historyJSON(h.stage2(ctx, s)), ShouldEqual, historyJSON(want.Duplicates))
			So(historyJSON(h.answers(s)), ShouldEqual, historyJSON(want.Stage2))
			So(historyJSON(h.answers(reopenLogStore(ctx, s))), ShouldEqual, historyJSON(want.Stage2))
		})

		Convey("it answers as bbolt did with everything folded, then more completions in the overlay", func() {
			foldOverlay(s)
			So(overlayEmpty(s), ShouldBeTrue)
			So(historyJSON(h.answers(s)), ShouldEqual, historyJSON(want.Stage1))

			s = reopenLogStore(ctx, s)
			entries, lookups := overlaySize(s)
			So(entries, ShouldEqual, 0)
			So(lookups, ShouldEqual, 0)
			So(historyJSON(h.answers(s)), ShouldEqual, historyJSON(want.Stage1))

			So(historyJSON(h.stage2(ctx, s)), ShouldEqual, historyJSON(want.Duplicates))
			entries, _ = overlaySize(s)
			So(entries, ShouldEqual, 2)
			So(historyJSON(h.answers(s)), ShouldEqual, historyJSON(want.Stage2))
			So(historyJSON(h.answers(reopenLogStore(ctx, s))), ShouldEqual, historyJSON(want.Stage2))
		})

		Convey("it answers as bbolt did with stage 1 folded and stage 2 folded too", func() {
			foldOverlay(s)
			So(historyJSON(h.stage2(ctx, s)), ShouldEqual, historyJSON(want.Duplicates))
			foldOverlay(s)
			So(overlayEmpty(s), ShouldBeTrue)
			So(historyJSON(h.answers(s)), ShouldEqual, historyJSON(want.Stage2))
			So(historyJSON(h.answers(reopenLogStore(ctx, s))), ShouldEqual, historyJSON(want.Stage2))
		})
	})
}

// newHistoryScenario returns the historyScenario boltHistoryScenarioFile's
// answers are of.
func newHistoryScenario() historyScenario {
	return historyScenario{t0: time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)}
}

// historyJSON returns v as JSON, so that answers compare whatever the time
// zones of their times and whether their empty maps and slices are nil.
func historyJSON(v any) string {
	content, err := json.Marshal(v)
	So(err, ShouldBeNil)

	return string(content)
}

func TestLogStoreHistoryFromSegmentsMatchesBolt(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given the answers a bbolt store gave about a history, and the same history in a log store sealed into "+
		"a segment after each write, so that its rglookups and completions are in different segments", t, func() {
		pauseLogFolder()

		h := newHistoryScenario()
		want := boltHistoryScenario()

		s, _ := openTestLogStore(t, ctx)
		h.stage1(ctx, &logReplayStore{logStore: s, flushEach: true, sealEach: true})

		s = reopenFromSegments(ctx, s)

		Convey("the log store answers every history query as bbolt did, from the segments alone, and from "+
			"them and the overlay after more completions", func() {
			So(historyJSON(h.answers(s)), ShouldEqual, historyJSON(want.Stage1))
			So(historyJSON(h.stage2(ctx, s)), ShouldEqual, historyJSON(want.Duplicates))
			So(historyJSON(h.answers(s)), ShouldEqual, historyJSON(want.Stage2))
			So(historyJSON(h.answers(reopenLogStore(ctx, s))), ShouldEqual, historyJSON(want.Stage2))
		})
	})
}

// reopenFromSegments closes s, whose folder has sealed its history into
// segments, asserts that it has a sealed segment, and returns it opened again,
// closed when the Convey block ends. Until 2b.2b the folder folded into
// history.bolt, and this moved that history into segments by hand.
func reopenFromSegments(ctx context.Context, s *logStore) *logStore {
	So(s.close(ctx), ShouldBeNil)

	numbers, err := histSegmentNumbers(s.dir)
	So(err, ShouldBeNil)
	So(numbers, ShouldNotBeEmpty)

	reopened := openLogStoreIn(ctx, s.dir)

	Reset(func() { So(reopened.close(ctx), ShouldBeNil) })

	return reopened
}

// historyScenario makes the same history in any store, in two stages, its
// jobs starting from t0.
type historyScenario struct {
	t0 time.Time
}

// stage1 adds jobs a, b, c and e in "rg" and d in "rg2", archives a and d,
// looks c up under "rgx" (a queued job added again under another rep group)
// and archives it, and archives b kept live (marked to run again). e stays
// live and incomplete. Each archived job has its own PeakDisk and CPUtime, and
// c a non-zero Exitcode, Lost and a FailReason, so that every answer depends
// on them.
func (h historyScenario) stage1(ctx context.Context, st historyTestStore) {
	jobs := map[string]*Job{}
	for _, name := range []string{"a", "b", "c", "e"} {
		jobs[name] = newHistoryJob(name, historyTestRepGroup)
	}

	jobs["d"] = newHistoryJob("d", "rg2")

	_, err := st.storeNewJobsGuarded(ctx, []*Job{jobs["a"], jobs["b"], jobs["c"], jobs["d"], jobs["e"]}, false, nil)
	So(err, ShouldBeNil)

	archiveTestJobWith(st, jobs["a"], h.t0, h.t0.Add(10*time.Second), func(job *Job) {
		job.PeakDisk, job.CPUtime = 5, 7*time.Second
	})
	archiveTestJobWith(st, jobs["d"], h.t0.Add(time.Second), h.t0.Add(20*time.Second), func(job *Job) {
		job.PeakDisk, job.CPUtime = 9, 11*time.Second
	})

	lookup := newHistoryJob("c", "rgx")
	So(st.storeRepGroupLookups(ctx, []*Job{lookup}), ShouldBeNil)
	archiveTestJobWith(st, jobs["c"], h.t0.Add(2*time.Second), h.t0.Add(30*time.Second), func(job *Job) {
		job.Exitcode, job.Lost, job.FailReason = 3, true, FailReasonExit
		job.PeakDisk, job.CPUtime = 13, 17*time.Second
	})

	jobs["b"].RerunAfterRun = true
	archiveTestJob(st, jobs["b"], h.t0.Add(3*time.Second), h.t0.Add(40*time.Second))
}

// stage2 adds a again and archives it with a later EndTime, and adds d again
// under "rgy" and c again under "rgx", ignoring jobs already complete,
// returning that add's breakdown of duplicates: d completed elsewhere, and c
// under the rep group it was looked up under. Then it adds d again under
// "rgz" and archives it, so its history entry moves to "rgz".
func (h historyScenario) stage2(ctx context.Context, st historyTestStore) DuplicateBreakdown {
	again := newHistoryJob("a", historyTestRepGroup)
	_, err := st.storeNewJobsGuarded(ctx, []*Job{again}, false, nil)
	So(err, ShouldBeNil)

	archiveTestJob(st, again, h.t0.Add(45*time.Second), h.t0.Add(50*time.Second))

	stored, err := st.storeNewJobsGuarded(ctx, []*Job{newHistoryJob("d", "rgy"), newHistoryJob("c", "rgx")}, true, nil)
	So(err, ShouldBeNil)
	So(stored.jobsToQueue, ShouldBeEmpty)

	moved := newHistoryJob("d", "rgz")
	_, err = st.storeNewJobsGuarded(ctx, []*Job{moved}, false, nil)
	So(err, ShouldBeNil)

	archiveTestJob(st, moved, h.t0.Add(55*time.Second), h.t0.Add(60*time.Second))

	return stored.alreadyAdded
}

// answers asks st every history query about the scenario.
func (h historyScenario) answers(st historyTestStore) historyAnswers {
	rgs := []string{historyTestRepGroup, "rg2", "rgx", "rgy", "rgz", historyNeverRepGroup}
	keys := make([]string, 0, 6)
	keys = append(keys, "0123456789abcdef0123456789abcdef")

	for _, name := range []string{"a", "b", "c", "d", "e"} {
		keys = append(keys, newHistoryJob(name, "").Key())
	}

	a := historyAnswers{
		Complete: map[string]bool{}, ByRG: map[string][]string{}, Oldest: map[string][]string{},
		Counted: map[string]map[string]int{}, Fetched: map[string]map[string]int{},
		Recent: map[string][]string{}, Status: map[string]string{}, Details: map[string]string{},
		Has: map[string]bool{}, Priced: map[string]int{}, TooBig: map[string]bool{},
	}

	for _, key := range keys {
		complete, err := st.checkIfComplete(key)
		So(err, ShouldBeNil)

		a.Complete[key] = complete
	}

	byKeys, err := st.retrieveCompleteJobsByKeys(keys)
	So(err, ShouldBeNil)

	a.ByKeys = historyJobSummaries(byKeys)

	for _, rg := range rgs {
		h.repGroupAnswers(st, rg, &a)
	}

	for name, cutoff := range map[string]time.Time{"all": {}, "after a's first": h.t0.Add(15 * time.Second)} {
		recent, errr := st.retrieveCompleteJobsRecent(cutoff)
		So(errr, ShouldBeNil)

		a.Recent[name] = historyJobSummaries(recent)
	}

	a.Last, err = st.retrieveLastCompletionTimeByRepGroup(rgs)
	So(err, ShouldBeNil)

	a.RepGroups, err = st.retrieveRepGroups()
	So(err, ShouldBeNil)

	return a
}

// newHistoryJob returns a new job of the scenario's, named name, in repGroup.
func newHistoryJob(name, repGroup string) *Job {
	return testDBJob("echo history "+name, repGroup)
}

// historyJobSummaries is historyJobSummary of each of jobs.
func historyJobSummaries(jobs []*Job) []string {
	summaries := make([]string, len(jobs))
	for i, job := range jobs {
		summaries[i] = historyJobSummary(job)
	}

	return summaries
}

// oldestAgreeingWithWalk returns the page the per-key walk (see
// store_history_walk_test.go) gives of rg, a log store st's, grouping each
// completion by its class and times, which shows which completion of a key
// it counted, as the bbolt store answered it, asserting that st's own
// limited query answers as the walk does when grouping by class alone, as a
// query's group must.
func oldestAgreeingWithWalk(st historyTestStore, rg string) *completeJobsPage {
	s, ok := st.(*logStore)
	So(ok, ShouldBeTrue)

	byClass := completeJobsQuery{
		group: func(f *archivedJobFacets) (string, bool) {
			return fmt.Sprint(f.State, f.Exitcode, f.Lost, f.FailReason), true
		},
		limit: func(string) int { return 2 },
	}

	got, err := s.retrieveOldestCompleteJobsByRepGroup(rg, byClass)
	So(err, ShouldBeNil)

	want, err := walkRetrieveOldest(s, rg, byClass)
	So(err, ShouldBeNil)
	So(got.counted, ShouldResemble, want.counted)
	So(got.fetched, ShouldResemble, want.fetched)
	So(historyJobSummaries(got.jobs), ShouldResemble, historyJobSummaries(want.jobs))

	page, err := walkRetrieveOldest(s, rg, completeJobsQuery{
		group: func(f *archivedJobFacets) (string, bool) {
			return fmt.Sprint(f.State, f.Exitcode, f.Lost, f.FailReason, f.StartTime.Unix(), f.EndTime.Unix()), true
		},
		limit: func(string) int { return 2 },
	})
	So(err, ShouldBeNil)

	return page
}

// repGroupAnswers adds to a the answers of the history queries of rg.
func (h historyScenario) repGroupAnswers(st historyTestStore, rg string, a *historyAnswers) {
	byRG, err := st.retrieveCompleteJobsByRepGroup(rg)
	So(err, ShouldBeNil)

	a.ByRG[rg] = historyJobSummaries(byRG)

	page := oldestAgreeingWithWalk(st, rg)
	a.Oldest[rg], a.Counted[rg], a.Fetched[rg] = historyJobSummaries(page.jobs), page.counted, page.fetched

	for details, into := range map[bool]map[string]string{false: a.Status, true: a.Details} {
		status, errs := st.retrieveCompleteJobStatusByRepGroup(rg, details)
		So(errs, ShouldBeNil)

		into[rg] = historyStatusSummary(status)
	}

	a.Has[rg] = st.repGroupHasHistory(rg)

	budget := newArchivedBytesBudget()
	So(st.spendArchivedBytesByRepGroup(rg, budget), ShouldBeNil)
	a.Priced[rg] = budget.priced

	tight := &archivedBytesBudget{remaining: 1}
	err = st.spendArchivedBytesByRepGroup(rg, tight)
	a.TooBig[rg] = err != nil

	if err != nil {
		So(err, ShouldWrap, ErrArchivedHistoryTooBig)
	}
}

// historyStatusSummary is a RepGroupStatus as a string, its times as instants.
func historyStatusSummary(status *RepGroupStatus) string {
	return fmt.Sprintf("%v %+v %+v %+v %+v %d %d", status.Counts, status.Memory, status.Disk, status.Walltime,
		status.CPUtime, status.StartTime.UnixNano(), status.EndTime.UnixNano())
}

// boltLearnedSampleAnswers is what a bbolt store holding all of
// histLearnedSamples' samples gave: each req group's learned requirements, how
// many samples it held, and q's values of each kind (by histSampleKind, in
// decimal) in its key order; and boltonly's learned requirements once it also
// held a disk sample of 50,000.
type boltLearnedSampleAnswers struct {
	Requirements          map[string]*jqs.Requirements
	SampleCount           int
	Values                map[string][]int
	RequirementsWithFresh *jqs.Requirements
}

// boltLearnedSamples returns the answers in boltLearnedSamplesFile.
func boltLearnedSamples() boltLearnedSampleAnswers {
	content, err := os.ReadFile(boltLearnedSamplesFile)
	So(err, ShouldBeNil)

	var want boltLearnedSampleAnswers

	So(json.Unmarshal(content, &want), ShouldBeNil)
	So(want.Requirements, ShouldHaveLength, 3)
	So(want.Values, ShouldHaveLength, int(histSampleKinds))
	So(want.RequirementsWithFresh, ShouldNotBeNil)

	return want
}

func TestHistorySegmentLearnedSamples(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given learned-requirement samples of req groups q, qx and boltonly in one segment and of q in a "+
		"second, some of q's values in both", t, func() {
		firstSamples, segSamples := histLearnedSamples()
		want := boltLearnedSamples()

		cfg, _ := logStoreOpenConfig(t)
		s, err := openLogStoreLocked(ctx, cfg)
		So(err, ShouldBeNil)
		So(s.close(ctx), ShouldBeNil)

		writeSegment(cfg.dbFile, 1, nil, nil, firstSamples, historyPos{})
		writeSegment(cfg.dbFile, 2, nil, nil, segSamples, historyPos{})

		result := openLogStoreBounded(ctx, cfg)
		So(result.err, ShouldBeNil)

		s = result.s
		s.setRecRounding(1, 1)

		Convey("each req group's learned requirements and the sample count are what bbolt gave holding them "+
			"all", func() {
			for _, reqGroup := range []string{histSamplesReqGroup, histSamplesPrefixedGroup, histSamplesFirstGroup} {
				So(*s.refreshReqGroupRecs(reqGroup), ShouldResemble, *want.Requirements[reqGroup])
			}

			So(s.refreshReqGroupRecs(histSamplesReqGroup).RAM, ShouldEqual, histSamplesRAM)

			So(learnedReqsOf(s.refreshReqGroupRecs(histSamplesReqGroup)),
				ShouldNotResemble, learnedReqsOf(s.refreshReqGroupRecs(histSamplesFirstGroup)))

			So(s.sampleCount(), ShouldEqual, want.SampleCount)
		})

		Convey("q's samples of each kind, merged from both segments, are each once, in the order bbolt's keys of "+
			"them all sorted in, negative ones included", func() {
			wrong := 0

			for kind := range histSampleKinds {
				merged := mergeReqStatValues(s.segs().sampleValues(histSamplesReqGroup, kind))
				if !slices.Equal(merged, want.Values[strconv.Itoa(int(kind))]) {
					wrong++
				}
			}

			So(wrong, ShouldEqual, 0)
		})

		Convey("a segment added while it is open whose samples history holds already leaves q's learned "+
			"requirements current", func() {
			s.refreshReqGroupRecs(histSamplesReqGroup)
			s.refreshReqGroupRecs(histSamplesFirstGroup)
			before := s.reqStatChanges()

			writeSegment(cfg.dbFile, 3, nil, nil, []histSample{firstSamples[0], segSamples[0]}, historyPos{})
			So(s.addSegment(3), ShouldBeNil)

			_, current := s.cachedReqGroupRecs(histSamplesReqGroup)
			So(current, ShouldBeTrue)

			Convey("while one with a new sample of q of each kind leaves the index taken before it as it was",
				func() {
					before := s.segs()

					var held [histSampleKinds][]int

					fresh := make([]histSample, 0, histSampleKinds)

					for kind := range histSampleKinds {
						held[kind] = slices.Clone(before.sampleValues(histSamplesReqGroup, kind))
						fresh = append(fresh, histSample{kind: kind, reqGroup: histSamplesReqGroup, value: 1})
					}

					writeSegment(cfg.dbFile, 4, nil, nil, fresh, historyPos{})
					So(s.addSegment(4), ShouldBeNil)

					for kind := range histSampleKinds {
						So(before.sampleValues(histSamplesReqGroup, kind), ShouldResemble, held[kind])
						So(s.segs().sampleValues(histSamplesReqGroup, kind), ShouldHaveLength, len(held[kind])+1)
					}
				})

			Convey("while one with a sample of q and of boltonly whose values history holds only as samples of "+
				"another kind makes their learned requirements stale", func() {
				So(slices.Contains(s.segs().sampleValues(histSamplesReqGroup, histSampleRAM), 107), ShouldBeTrue)

				writeSegment(cfg.dbFile, 4, nil, nil, []histSample{
					{kind: histSampleDisk, reqGroup: histSamplesReqGroup, value: 107},
					{kind: histSampleDisk, reqGroup: histSamplesFirstGroup, value: 50},
				}, historyPos{})
				So(s.addSegment(4), ShouldBeNil)

				_, current = s.cachedReqGroupRecs(histSamplesReqGroup)
				So(current, ShouldBeFalse)

				_, current = s.cachedReqGroupRecs(histSamplesFirstGroup)
				So(current, ShouldBeFalse)
			})

			Convey("while one with a new sample of boltonly makes its learned requirements stale, and a load "+
				"then counts it", func() {
				fresh := histSample{kind: histSampleDisk, reqGroup: histSamplesFirstGroup, value: 50_000}
				writeSegment(cfg.dbFile, 4, nil, nil, []histSample{fresh}, historyPos{})
				So(s.addSegment(4), ShouldBeNil)

				_, current = s.cachedReqGroupRecs(histSamplesFirstGroup)
				So(current, ShouldBeFalse)

				_, current = s.cachedReqGroupRecs(histSamplesReqGroup)
				So(current, ShouldBeTrue)

				So(want.RequirementsWithFresh.Disk, ShouldBeGreaterThan, 0)
				So(*s.refreshReqGroupRecs(histSamplesFirstGroup), ShouldResemble, *want.RequirementsWithFresh)
				So(s.reqStatChanges(), ShouldBeGreaterThan, before)
			})
		})
	})
}

// histLearnedSamples returns TestHistorySegmentLearnedSamples's samples for
// its first segment and its second: of q, RAM samples alternating between them,
// the highest in both, enough that the recommendation is not the highest; disk
// samples, a 0 among them, in both; and time samples in the segment alone, but
// for negative ones, as a clock stepped back during a job records: one in both,
// and one in the segment wider than the rest, whose key sorts after theirs (see
// reqStatKey); and of boltonly, RAM samples in the first alone, 50 among
// them; and of qx, RAM samples in the first alone, higher than any of q's.
func histLearnedSamples() (inFirst, inSegment []histSample) {
	add := func(to *[]histSample, kind histSampleKind, reqGroup string, value int) {
		*to = append(*to, histSample{kind: kind, reqGroup: reqGroup, value: value})
	}

	for i := range 300 {
		switch {
		case i >= histSamplesBothFrom:
			add(&inFirst, histSampleRAM, histSamplesReqGroup, 100+i*7)
			add(&inSegment, histSampleRAM, histSamplesReqGroup, 100+i*7)
		case i%2 == 0:
			add(&inFirst, histSampleRAM, histSamplesReqGroup, 100+i*7)
		default:
			add(&inSegment, histSampleRAM, histSamplesReqGroup, 100+i*7)
		}
	}

	for i, v := range []int{0, 5000, 70, 900, 12000} {
		add(&inFirst, histSampleDisk, histSamplesReqGroup, v+i%2)
		add(&inSegment, histSampleDisk, histSamplesReqGroup, v)
	}

	add(&inFirst, histSampleSecs, histSamplesReqGroup, -7)
	add(&inSegment, histSampleSecs, histSamplesReqGroup, -7)
	add(&inSegment, histSampleSecs, histSamplesReqGroup, -1000)

	for i := range 40 {
		add(&inSegment, histSampleSecs, histSamplesReqGroup, 30*(i+1))
		add(&inFirst, histSampleRAM, histSamplesFirstGroup, 50*(i+1))
		add(&inFirst, histSampleRAM, histSamplesPrefixedGroup, 1_000_000+i)
	}

	return inFirst, inSegment
}

func TestLogStoreHistoryFolded(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a log store with a job archived and folded into history", t, func() {
		pauseLogFolder()

		s, dir := openTestLogStore(t, ctx)

		job := newHistoryJob("folded", historyTestRepGroup)
		_, err := s.storeNewJobsGuarded(ctx, []*Job{job}, false, nil)
		So(err, ShouldBeNil)

		end := time.Now().Truncate(time.Second).Add(-time.Minute)
		archiveTestJob(s, job, end.Add(-time.Minute), end)
		foldOverlay(s)

		Convey("its complete record survives a checkpoint's deletion of the wal files below the folded position, "+
			"and a later completion outranks it", func() {
			So(s.checkpoint(), ShouldBeNil)
			So(s.close(ctx), ShouldBeNil)

			from := s.checkpointFrom()
			So(from, ShouldBeGreaterThan, 1)

			files, errw := walFileNumbers(dir)
			So(errw, ShouldBeNil)
			So(files, ShouldNotBeEmpty)
			So(files[0], ShouldEqual, from)

			reopened := openLogStoreIn(ctx, dir)

			Reset(func() { So(reopened.close(ctx), ShouldBeNil) })

			checkArchivedAnswers(reopened, job, end.Add(-time.Hour), end)
			So(inspectedCount(reopened, kindComplete), ShouldEqual, 1)

			again := newHistoryJob("folded", historyTestRepGroup)
			_, err = reopened.storeNewJobsGuarded(ctx, []*Job{again}, false, nil)
			So(err, ShouldBeNil)

			later := end.Add(time.Second)
			archiveTestJob(reopened, again, later.Add(-time.Minute), later)

			got, found, errc := reopened.completeJob(job.Key())
			So(errc, ShouldBeNil)
			So(found, ShouldBeTrue)
			So(got.EndTime.Equal(later), ShouldBeTrue)

			checkArchivedAnswers(reopenLogStore(ctx, reopened), job, end.Add(-time.Hour), later)
		})

		Convey("folding the same completion again, or an older one, changes nothing", func() {
			older := newHistoryJob("folded", historyTestRepGroup)
			older.State = JobStateComplete
			older.EndTime = end.Add(-time.Hour)

			So(s.foldHistory(&historyFold{complete: []historyFolded{{key: logKeyOf(job), seq: 1, job: older}}}),
				ShouldBeNil)
			foldOverlay(s)

			check := func(st *logStore) {
				checkArchivedAnswers(st, job, end.Add(-time.Hour), end)

				got, found, errc := st.completeJob(job.Key())
				So(errc, ShouldBeNil)
				So(found, ShouldBeTrue)
				So(got.EndTime.Equal(end), ShouldBeTrue)
			}

			check(s)
			check(reopenLogStore(ctx, s))
		})

		Convey("folding an older completion while a newer one is in the overlay leaves the newer answering", func() {
			k := logKeyOf(job)

			again := newHistoryJob("folded", historyTestRepGroup)
			_, err = s.storeNewJobsGuarded(ctx, []*Job{again}, false, nil)
			So(err, ShouldBeNil)

			later := end.Add(time.Minute)
			archiveTestJob(s, again, later.Add(-time.Second), later)

			s.mu.RLock()
			newer := *s.state.overlay[k]
			s.mu.RUnlock()

			older := newHistoryJob("folded", historyTestRepGroup)
			older.State, older.Exited, older.EndTime = JobStateComplete, true, end

			So(s.foldHistory(&historyFold{complete: []historyFolded{{key: k, seq: newer.seq - 1, job: older}}}),
				ShouldBeNil)

			got, found, errc := s.completeJob(job.Key())
			So(errc, ShouldBeNil)
			So(found, ShouldBeTrue)
			So(got.EndTime.Equal(later), ShouldBeTrue)
		})

		Convey("a job that ended exactly at the cutoff is recent, folded or in the overlay", func() {
			edge := newHistoryJob("edge", historyTestRepGroup)
			_, err = s.storeNewJobsGuarded(ctx, []*Job{edge}, false, nil)
			So(err, ShouldBeNil)

			edgeEnd := end.Add(time.Hour)
			archiveTestJob(s, edge, edgeEnd.Add(-time.Second), edgeEnd)

			recentKeys := func(cutoff time.Time) []string {
				recent, errr := s.retrieveCompleteJobsRecent(cutoff)
				So(errr, ShouldBeNil)

				return jobKeys(recent)
			}

			So(recentKeys(end), ShouldResemble, jobKeys([]*Job{job, edge}))
			So(recentKeys(edgeEnd), ShouldResemble, []string{edge.Key()})

			foldOverlay(s)
			So(overlayEmpty(s), ShouldBeTrue)
			So(recentKeys(edgeEnd), ShouldResemble, []string{edge.Key()})
		})

		Convey("a rep group's last completion time is its latest EndTime, whatever order its completions are "+
			"archived and folded in", func() {
			x, y := newHistoryJob("ends x", "ends"), newHistoryJob("ends y", "ends")
			_, err = s.storeNewJobsGuarded(ctx, []*Job{x, y}, false, nil)
			So(err, ShouldBeNil)

			archiveTestJob(s, x, end, end.Add(2*time.Second))
			archiveTestJob(s, y, end, end.Add(time.Second))

			last := func() time.Time {
				times, errt := s.retrieveLastCompletionTimeByRepGroup([]string{"ends"})
				So(errt, ShouldBeNil)

				return times["ends"]
			}

			So(last(), ShouldEqual, end.Add(2*time.Second).UTC())

			foldOnly(s, y)
			So(last(), ShouldEqual, end.Add(2*time.Second).UTC())

			foldOverlay(s)
			So(overlayEmpty(s), ShouldBeTrue)
			So(last(), ShouldEqual, end.Add(2*time.Second).UTC())
		})

		Convey("a job completed under one rep group, then added again under one sorting before it and completed "+
			"again, keeps both rep groups' history and last completion times once the two completions are folded "+
			"in one fold, sealed and reopened", func() {
			first := newHistoryJob("regrouped", "zzb")
			_, err = s.storeNewJobsGuarded(ctx, []*Job{first}, false, nil)
			So(err, ShouldBeNil)
			archiveTestJob(s, first, end, end.Add(time.Second))

			again := newHistoryJob("regrouped", "aaa")
			So(again.Key(), ShouldEqual, first.Key())
			_, err = s.storeNewJobsGuarded(ctx, []*Job{again}, false, nil)
			So(err, ShouldBeNil)
			archiveTestJob(s, again, end, end.Add(time.Hour))

			want := map[string]time.Time{"zzb": end.Add(time.Second).UTC(), "aaa": end.Add(time.Hour).UTC()}

			check := func(st *logStore) {
				So(st.repGroupHasHistory("zzb"), ShouldBeTrue)
				So(st.repGroupHasHistory("aaa"), ShouldBeTrue)

				times, errt := st.retrieveLastCompletionTimeByRepGroup([]string{"zzb", "aaa"})
				So(errt, ShouldBeNil)
				So(times, ShouldResemble, want)
			}

			check(s)

			So(s.foldNow(), ShouldBeNil)
			So(overlayEmpty(s), ShouldBeTrue)
			check(s)

			So(s.sealNow(), ShouldBeNil)
			check(s)
			check(reopenLogStore(ctx, s))
		})

		Convey("a completion right after the folded position is not taken as folded on reopen", func() {
			next := newHistoryJob("after fold", historyTestRepGroup)
			_, err = s.storeNewJobsGuarded(ctx, []*Job{next}, false, nil)
			So(err, ShouldBeNil)

			foldOverlay(s)
			archiveTestJob(s, next, end, end.Add(time.Second))

			reopened := reopenLogStore(ctx, s)

			entries, lookups := overlaySize(reopened)
			So(entries, ShouldEqual, 1)
			So(lookups, ShouldEqual, 0)

			byRG, errr := reopened.retrieveCompleteJobsByRepGroup(historyTestRepGroup)
			So(errr, ShouldBeNil)
			So(jobKeys(byRG), ShouldResemble, slices.Sorted(slices.Values(jobKeys([]*Job{job, next}))))
		})

		Convey("a folded job depending on a dep group is put back live when a member of it is added", func() {
			dependent := newHistoryJob("dependent", historyTestRepGroup)
			dependent.Dependencies = Dependencies{NewDepGroupDependency("g")}
			_, err = s.storeNewJobsGuarded(ctx, []*Job{dependent}, false, nil)
			So(err, ShouldBeNil)

			archiveTestJob(s, dependent, end, end)
			foldOverlay(s)

			reopened := reopenLogStore(ctx, s)

			member := newHistoryJob("member", historyTestRepGroup)
			member.DepGroups = []string{"g"}

			stored, erra := reopened.storeNewJobsGuarded(ctx, []*Job{member}, false, nil)
			So(erra, ShouldBeNil)
			So(jobKeys(stored.jobsToQueue), ShouldResemble, []string{dependent.Key(), member.Key()})
			So(stored.jobsToQueue[0].Cmd, ShouldEqual, dependent.Cmd)

			live, errl := reopened.checkIfLive(dependent.Key())
			So(errl, ShouldBeNil)
			So(live, ShouldBeTrue)
		})

		Convey("a job depending on a dep group, folded only into the open segment, whose wal a checkpoint "+
			"dropped, is put back live after reopen when a member of it is added", func() {
			dependent := newHistoryJob("dependent", historyTestRepGroup)
			dependent.Dependencies = Dependencies{NewDepGroupDependency("g")}
			_, err = s.storeNewJobsGuarded(ctx, []*Job{dependent}, false, nil)
			So(err, ShouldBeNil)

			archiveTestJob(s, dependent, end, end)
			So(s.foldNow(), ShouldBeNil)
			_, err = s.w.Rotate()
			So(err, ShouldBeNil)
			So(s.foldNow(), ShouldBeNil)
			So(s.checkpoint(), ShouldBeNil)

			reopened := reopenLogStore(ctx, s)

			member := newHistoryJob("member", historyTestRepGroup)
			member.DepGroups = []string{"g"}

			stored, erra := reopened.storeNewJobsGuarded(ctx, []*Job{member}, false, nil)
			So(erra, ShouldBeNil)
			So(jobKeys(stored.jobsToQueue), ShouldResemble, []string{dependent.Key(), member.Key()})
		})

		Convey("a completion kept live and folded keeps its std cleared after reopen", func() {
			kept := newHistoryJob("kept", historyTestRepGroup)
			_, err = s.storeNewJobsGuarded(ctx, []*Job{kept}, false, nil)
			So(err, ShouldBeNil)

			kept.State = JobStateBuried
			kept.Exited = true
			kept.Exitcode = 1
			So(s.updateJobAfterExitDurable(kept, []byte("o"), []byte("e"), false), ShouldBeNil)

			kept.RerunAfterRun = true
			archiveTestJob(s, kept, end, end.Add(time.Second))
			foldOverlay(s)

			reopened := reopenLogStore(ctx, s)
			stdo, stde := reopened.retrieveJobStd(ctx, kept.Key())
			So(stdo, ShouldBeNil)
			So(stde, ShouldBeNil)
			So(inspectedCount(reopened, kindStdOut), ShouldEqual, 0)

			entries, _ := overlaySize(reopened)
			So(entries, ShouldEqual, 0)
		})
	})
}

func TestLogStoreHistoryFoldBeforeApply(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a job's complete, delete and rglookup records, which the folder may fold, reading the log up "+
		"to its durable end, before their done funcs apply them", t, func() {
		pauseLogFolder()

		s, _ := openTestLogStore(t, ctx)

		job := newHistoryJob("early fold", historyTestRepGroup)
		_, err := s.storeNewJobsGuarded(ctx, []*Job{job}, false, nil)
		So(err, ShouldBeNil)

		const lookupRepGroup = "early lookup"

		k := logKeyOf(job)
		end := time.Now().Truncate(time.Second)
		job.State, job.Exited, job.StartTime, job.EndTime = JobStateComplete, true, end, end

		// a wal file after any the store has written, so that the ops' Refs
		// are after every real record.
		const file = 1 << 20

		completeSeq, deleteSeq, lookupSeq := s.nextSeq(), s.nextSeq(), s.nextSeq()
		ops := []logOp{
			{typ: logRecComplete, seq: completeSeq, key: k, ref: wal.Ref{File: file, Off: 100}, endTime: end},
			{typ: logRecDelete, seq: deleteSeq, key: k, ref: wal.Ref{File: file, Off: 200}},
			{typ: logRecRGLookup, seq: lookupSeq, key: k, name: lookupRepGroup, ref: wal.Ref{File: file, Off: 300}},
		}

		// overlaid reports whether the overlay holds k's entry, its rglookup
		// or its rep group's end time.
		overlaid := func() bool {
			s.mu.RLock()
			defer s.mu.RUnlock()

			_, entry := s.state.overlay[k]
			_, lookup := s.state.repGroupKeys[lookupRepGroup][k]
			_, ends := s.state.overlayEnds[historyTestRepGroup]

			return entry || lookup || ends
		}

		fold := func(to historyPos) {
			So(s.foldHistory(&historyFold{
				complete: []historyFolded{{key: k, seq: completeSeq, job: job}},
				lookups:  []historyLookup{{repGroup: lookupRepGroup, key: k, seq: lookupSeq}},
				to:       to,
			}), ShouldBeNil)
		}

		Convey("a fold past them leaves nothing of theirs in the overlay once they apply, and the folded "+
			"completion answers", func() {
			fold(historyPos{file: file, off: 400})
			s.apply(ops)

			So(overlaid(), ShouldBeFalse)

			complete, errc := s.checkIfComplete(job.Key())
			So(errc, ShouldBeNil)
			So(complete, ShouldBeTrue)

			got, found, errc := s.completeJob(job.Key())
			So(errc, ShouldBeNil)
			So(found, ShouldBeTrue)
			So(got.EndTime.Equal(end), ShouldBeTrue)

			byRG, errr := s.retrieveCompleteJobsByRepGroup(lookupRepGroup)
			So(errr, ShouldBeNil)
			So(jobKeys(byRG), ShouldResemble, []string{job.Key()})
		})

		Convey("a fold ending at their start does not fold them, so their apply puts them in the overlay", func() {
			So(s.foldHistory(&historyFold{to: historyPos{file: file, off: 100}}), ShouldBeNil)
			s.apply(ops)

			s.mu.RLock()
			_, entry := s.state.overlay[k]
			_, lookup := s.state.repGroupKeys[lookupRepGroup][k]
			s.mu.RUnlock()

			So(entry, ShouldBeTrue)
			So(lookup, ShouldBeTrue)
		})

		Convey("a fold ending in a later wal file covers them, as after a roll or a reopen", func() {
			fold(historyPos{file: file + 1})
			s.apply(ops)

			So(overlaid(), ShouldBeFalse)
		})

		Convey("a fold of an older completion after a newer one applied keeps the newer's seq, so a middle "+
			"one's apply does not replace it", func() {
			newer := ops[0]
			newer.seq, newer.ref.Off = s.nextSeq()+10, 500
			middle := ops[0]
			middle.seq, middle.ref.Off = newer.seq-1, 600
			s.apply([]logOp{newer})
			fold(historyPos{file: file, off: 150})
			s.apply([]logOp{middle})

			s.mu.RLock()
			h := s.state.overlay[k]
			s.mu.RUnlock()

			So(h, ShouldNotBeNil)
			So(h.seq, ShouldEqual, newer.seq)
		})

		Convey("an earlier fold after a later one does not move the folded position back", func() {
			fold(historyPos{file: file, off: 400})
			fold(historyPos{file: file, off: 50})
			fold(historyPos{})
			s.apply(ops)

			So(overlaid(), ShouldBeFalse)
		})
	})
}

func TestHistorySegmentRemovedReadd(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a job completed depending on dep group grox, added again depending on grow and removed, an add "+
		"of a new member of grow puts it back, as bbolt kept the postings of a removed job that is complete", t,
		func() {
			pauseLogFolder()

			dependent := func() *Job {
				d := testDBJob("echo seg regrouped dependent", "segR")
				d.Dependencies = Dependencies{NewDepGroupDependency("grox")}

				return d
			}
			readdAndRemove := func(st store) newMemberPlan {
				again := dependent()
				again.Dependencies = Dependencies{NewDepGroupDependency(archivedDepsGroup)}

				_, errs := st.storeNewJobsGuarded(ctx, []*Job{again}, false, nil)
				So(errs, ShouldBeNil)
				So(st.deleteLiveJobs(ctx, []string{again.Key()}), ShouldBeNil)

				return planOfNewMember(ctx, st)
			}

			// what the bbolt store planned after the same steps, recorded at
			// commit 29b86170 (testdata/README.md, "bolt/").
			fromBolt := newMemberPlan{queued: []string{archivedDepsNewMember, dependent().Cmd}, updated: []string{}}

			cfg, _ := logStoreOpenConfig(t)
			s, err := openLogStoreLocked(ctx, cfg)
			So(err, ShouldBeNil)
			So(s.close(ctx), ShouldBeNil)

			done := historyFolded{key: logKeyOf(dependent()), seq: 1, job: dependent()}
			done.job.State, done.job.EndTime = JobStateComplete, segTestEnd

			writeSegmentOps(cfg.dbFile, 1, func(w *histSegmentWriter) { So(w.addCompletion(&done), ShouldBeNil) })

			result := openLogStoreBounded(ctx, cfg)
			So(result.err, ShouldBeNil)
			So(readdAndRemove(result.s), ShouldResemble, fromBolt)
		})
}

// foldOnly folds job's overlay entry alone into history, leaving the folded
// position at the log's start.
func foldOnly(s *logStore, job *Job) {
	k := logKeyOf(job)

	s.mu.RLock()
	h := s.state.overlay[k]
	s.mu.RUnlock()

	decoded, err := (&historyRead{s: s, overlay: map[logKey]*logHistory{k: h}}).overlayJob(h)
	So(err, ShouldBeNil)
	So(s.foldHistory(&historyFold{complete: []historyFolded{{key: k, seq: h.seq, job: decoded}}}), ShouldBeNil)
}

// logKeyOf returns job's key as a logKey.
func logKeyOf(job *Job) logKey {
	k, err := parseLogKey(job.Key())
	So(err, ShouldBeNil)

	return k
}

func TestLogStoreHistoryConcurrentFolds(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a log store archiving jobs while folds run and queries read", t, func() {
		s, _ := openTestLogStore(t, ctx)

		const n = 60

		jobs := testLogJobs("concurrent fold", historyTestRepGroup, n)
		_, err := s.storeNewJobsGuarded(ctx, jobs, false, nil)
		So(err, ShouldBeNil)

		var (
			archived atomic.Int64
			missed   atomic.Int64
			wg       sync.WaitGroup
		)

		done := make(chan struct{})
		end := time.Now().Truncate(time.Second)

		wg.Go(func() {
			defer close(done)

			for _, job := range jobs {
				job.Lock()
				job.State, job.Exited, job.StartTime, job.EndTime = JobStateComplete, true, end, end
				job.Unlock()

				if _, errc := s.archiveCompletion(job.Key(), job); errc != nil {
					missed.Add(1)
				}

				archived.Add(1)
			}
		})

		wg.Go(func() {
			// each fold ends at a later offset in wal file 0, before every
			// real record (wal files start at 1), so it folds no record by
			// position yet moves the folded position while archives apply.
			var off uint64

			for {
				select {
				case <-done:
					return
				default:
				}

				off++
				foldConcurrently(s, historyPos{off: off})
			}
		})

		wg.Go(func() {
			for {
				select {
				case <-done:
					return
				default:
				}

				want := archived.Load()

				byRG, errr := s.retrieveCompleteJobsByRepGroup(historyTestRepGroup)
				status, errs := s.retrieveCompleteJobStatusByRepGroup(historyTestRepGroup, false)

				if errr != nil || errs != nil || int64(len(byRG)) < want || int64(status.Counts[JobStateComplete]) < want {
					missed.Add(1)
				}
			}
		})

		wg.Wait()

		Convey("no query misses a completion archived before it began, while its fold moves it", func() {
			So(missed.Load(), ShouldEqual, 0)

			byRG, errr := s.retrieveCompleteJobsByRepGroup(historyTestRepGroup)
			So(errr, ShouldBeNil)
			So(byRG, ShouldHaveLength, n)
		})
	})
}

// foldConcurrently folds the completions of s's overlay into history while
// archives are being made, without asserting, for use off the test's
// goroutine. Its folded position is to, which must be before every real
// record, so that a reopen would not skip a record it did not fold.
func foldConcurrently(s *logStore, to historyPos) {
	s.mu.RLock()
	entries := maps.Clone(s.state.overlay)
	s.mu.RUnlock()

	f := historyFold{to: to}
	r := &historyRead{s: s, overlay: entries}

	for k, h := range entries {
		job, err := r.overlayJob(h)
		if err != nil {
			return
		}

		f.complete = append(f.complete, historyFolded{key: k, seq: h.seq, job: job})
	}

	_ = s.foldHistory(&f) //nolint:errcheck // a failed fold leaves the overlay as it was
}

// TestLogStoreFastStartupNoHistoryScan is the #547 guard for the log store,
// whose 250,000-job history is seeded straight into a sealed segment; bbolt's
// guard was TestReliable2FastStartupNoHistoryScan, removed with bbolt (spec
// F5). The log store loads its history key index from the segments' footers at
// open (spec "In-memory state of logStore", D2), so its startup grows with the
// number of completed keys, where bbolt's did not. What the bbolt test guarded
// still holds:
// startup decodes no history record and seeds no complete count from one, and
// it stays well within the absolute bound.
func TestLogStoreFastStartupNoHistoryScan(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Log store startup reads no history record, however many completed-only jobs it has", t, func() {
		var small, large time.Duration

		for _, n := range []int{c2SmallHistorySize, c2LargeHistorySize} {
			dir := seedLogStoreHistory(ctx, t, n)

			var fastest time.Duration

			for i := range c2StartupSamples {
				started := time.Now()
				s := openLogStoreIn(ctx, dir)
				elapsed := time.Since(started)

				So(inspectedCount(s, kindComplete), ShouldEqual, n)
				So(s.archivedDecodes.Load(), ShouldEqual, 0)
				So(s.close(ctx), ShouldBeNil)

				if i == 0 || elapsed < fastest {
					fastest = elapsed
				}
			}

			small, large = large, fastest
		}

		t.Logf("fastest of %d log store startups took %s with %d completed-only jobs and %s with %d",
			c2StartupSamples, small, c2SmallHistorySize, large, c2LargeHistorySize)

		So(large, ShouldBeLessThan, c2AbsoluteStartupLimit)
	})
}

// seedLogStoreHistory returns the directory of a closed log store whose sealed
// history segment holds n completed-only jobs, each under its own rep group,
// as a fold of them would leave it.
func seedLogStoreHistory(ctx context.Context, t *testing.T, n int) string {
	t.Helper()

	dir := filepath.Join(t.TempDir(), "store")
	So(openLogStoreIn(ctx, dir).close(ctx), ShouldBeNil)

	end := time.Unix(1_750_000_000, 0)
	failed := 0

	writeSegmentOps(dir, 1, func(w *histSegmentWriter) {
		for i := range n {
			var k logKey

			binary.BigEndian.PutUint64(k[logKeyLen-8:], uint64(i))

			rg := fmt.Sprintf("%s%08d", c2HistoryRepGroupPrefix, i)
			done := historyFolded{key: k, seq: uint64(i + 1), job: testDBArchivedJob("echo seeded", rg, end)}

			if w.addLookup(rg, k, done.seq) != nil || w.addCompletion(&done) != nil {
				failed++
			}
		}
	})

	So(failed, ShouldEqual, 0)

	return dir
}

// historyJobSummary is the parts of an archived job the stores must agree on.
func historyJobSummary(job *Job) string {
	return fmt.Sprintf("%s %s %s %s %d %d %d %d", job.Key(), job.Cmd, job.RepGroup, job.State,
		job.StartTime.UnixNano(), job.EndTime.UnixNano(), job.PeakRAM, job.Exitcode)
}
