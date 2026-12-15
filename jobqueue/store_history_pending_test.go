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

// These tests defend what the 2g.3 fix's fifth review (2026-12-14) found
// untested or slow: what the store's histPending holds of each resolved key
// is what the segments hold, and its indexes agree with its keys; a count
// whose view came before a commit, or another count's, answers as the walk
// does; a key looked up under one rep group before a freeze and another
// after counts in both; a limit query reads about as many of the open
// segment's attributions as it takes, holding its lock only to take them,
// and decodes no job history has yet to fold to learn its class; and
// histPending lets go of the room a backlog's keys needed once they are gone.

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math/bits"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	. "github.com/smartystreets/goconvey/convey"
)

const (
	// histOpenAttrsFolds is how many folds of histOpenAttrsPerFold
	// completions of histGrowRepGroup the open attributions test makes.
	histOpenAttrsFolds   = 40
	histOpenAttrsPerFold = 500
)

// histCountSeams are the points of a count at which the seams generator
// makes an operation. A selection's steps are not among them: an operation
// then may leave a group with fewer than the count held, as selectOldest
// documents.
var histCountSeams = []struct { //nolint:gochecknoglobals // a constant table
	name string
	hook *atomic.Pointer[func()]
}{
	{"watch", &logHistWatchHook},
	{"countbatch", &logHistCountBatchHook},
	{"openbatch", &logHistOpenBatchHook},
	{"view", &logViewHistoryHook},
	{"count", &logHistCountHook},
}

// histFoldSeams are the points of a fold at which the seams generator lets
// a count go on.
var histFoldSeams = []*atomic.Pointer[func()]{ //nolint:gochecknoglobals // a constant table
	&logHistCommitHook, &logHistCommitBatchHook, &logHistResolveReadHook,
}

func TestHistoryCountViewedBeforeACommitBegan(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given 10 jobs of "+histRaceRepGroup+" whose rglookups are folded, archived, their completions not",
		t, func() {
			pauseLogFolder()

			s := openLogStoreIn(ctx, t.TempDir())

			Reset(func() { So(s.close(ctx), ShouldBeNil) })

			jobs := histLiveCostJobs("echo begin", histRaceRepGroup, 10, time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC))
			_, err := s.storeNewJobsGuarded(ctx, jobs, false, nil)
			So(err, ShouldBeNil)
			So(s.foldNow(), ShouldBeNil)
			So(archiveJobsInStore(s, histLiveCostCompleted(jobs)), ShouldBeNil)
			So(s.resolvePending(), ShouldBeNil)

			Convey("a count that has read its keys before a fold's commit began, and finishes while the commit "+
				"holds the gate with the open segment changed and the store's pending keys not, is taken once "+
				"and answers 10", func() {
				reached, release := make(chan struct{}), make(chan struct{})

				var once sync.Once

				free := func() { once.Do(func() { close(release) }) }
				commitHook := func() {
					close(reached)
					<-release
				}
				logHistCommitHook.Store(&commitHook)

				foldErr := make(chan error, 1)
				calls := 0
				viewHook := func() {
					if calls++; calls == 1 {
						go func() { foldErr <- s.foldNow() }()

						<-reached
					}
				}
				logViewHistoryHook.Store(&viewHook)

				n, errc := histStatusCount(s, histRaceRepGroup)

				logViewHistoryHook.Store(nil)
				free()
				So(<-foldErr, ShouldBeNil)
				logHistCommitHook.Store(nil)

				So(errc, ShouldBeNil)
				So(n, ShouldEqual, 10)
				So(calls, ShouldEqual, 1)
			})
		})
}

func TestHistoryLimitQueryDecodesNoUnfoldedClass(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	const n = 1000

	Convey(fmt.Sprintf("Given %d jobs of %s archived, history yet to fold them", n, histGrowRepGroup), t, func() {
		pauseLogFolder()

		s := openLogStoreIn(ctx, t.TempDir())

		Reset(func() { So(s.close(ctx), ShouldBeNil) })

		jobs := histLiveCostJobs("echo unfolded class", histGrowRepGroup, n,
			time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC))
		_, err := s.storeNewJobsGuarded(ctx, jobs, false, nil)
		So(err, ShouldBeNil)

		for i, job := range histLiveCostCompleted(jobs) {
			job.Exitcode = i % 3
		}

		So(archiveJobsInStore(s, jobs), ShouldBeNil)

		Convey("a limit 1 query by class decodes only the job it returns of each class, and answers as the "+
			"walk does", func() {
			query := histCountsQueries()[1]
			before := s.archivedDecodes.Load()

			got, err := s.retrieveOldestCompleteJobsByRepGroup(histGrowRepGroup, query)
			So(err, ShouldBeNil)
			So(s.archivedDecodes.Load()-before, ShouldEqual, len(got.jobs))
			So(got.jobs, ShouldHaveLength, 3)

			want, err := walkRetrieveOldest(s, histGrowRepGroup, query)
			So(err, ShouldBeNil)
			So(got.counted, ShouldResemble, want.counted)
			So(jobKeys(got.jobs), ShouldResemble, jobKeys(want.jobs))
		})
	})
}

func TestHistoryPendingLetsGoOfItsPeak(t *testing.T) {
	const (
		n    = 500000
		kept = 100
	)

	Convey(fmt.Sprintf("Given a histPending of %d resolved keys of a rep group, with completions", n), t, func() {
		p := newHistPending()
		folded := histFolded{rgs: []string{"backlog"}, histEntryFacts: histEntryFacts{class: histClass{
			state: JobStateComplete}}, has: true}

		keyOf := func(i uint32) logKey {
			var k logKey

			binary.BigEndian.PutUint32(k[:4], i)

			return k
		}

		heap := func() int64 {
			runtime.GC()

			var ms runtime.MemStats

			runtime.ReadMemStats(&ms)

			return int64(ms.HeapAlloc) //nolint:gosec // far below 2^63
		}

		base := heap()

		for i := range uint32(n) {
			k := keyOf(i)
			p.note(k, histPendingWhy{unfolded: true})
			p.resolveAll([]logKey{k}, []histFolded{folded})
		}

		peak := heap() - base

		Convey(fmt.Sprintf("once all but %d stop being pending it holds an eighth of the memory it did or less",
			kept), func() {
			for i := uint32(kept); i < n; i++ {
				p.note(keyOf(i), histPendingWhy{})
			}

			held := heap() - base

			So(len(p.keys), ShouldEqual, kept)
			So(held, ShouldBeLessThan, peak/8)

			runtime.KeepAlive(p)
		})
	})
}

func TestHistoryCountsDuringABacklogFoldAreExact(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	const backlog = 20000

	Convey(fmt.Sprintf("Given a store reopened with a backlog of %d archived jobs of %s, the folder running",
		backlog, histRaceRepGroup), t, func() {
		resume := pauseLogFolder()

		dir := t.TempDir()
		s := openLogStoreIn(ctx, dir)

		start := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)

		for done := 0; done < backlog; done += 5000 {
			So(histRaceArchive(ctx, s, fmt.Sprintf("echo backlog %d", done), 5000, false, start), ShouldBeNil)
		}

		So(s.close(ctx), ShouldBeNil)

		resume()

		s, err := openLogStore(ctx, dir)
		So(err, ShouldBeNil)

		Reset(func() { So(s.close(ctx), ShouldBeNil) })

		Convey("status counts and limit 1 queries made while the folder folds it, a batch of keys at a time, "+
			"each count all of it", func() {
			var (
				stop   atomic.Bool
				wg     sync.WaitGroup
				mu     sync.Mutex
				counts int
				wrong  []string
			)

			for kind, count := range []func(*logStore, string) (int, error){histStatusCount, histLimitOneCount} {
				wg.Go(func() {
					for !stop.Load() {
						n, errc := count(s, histRaceRepGroup)

						mu.Lock()

						counts++

						if errc != nil || n != backlog {
							wrong = append(wrong, fmt.Sprintf("kind %d: %d (%v)", kind, n, errc))
						}

						mu.Unlock()
					}
				})
			}

			folded := pollUntilFor(time.Minute, func() bool {
				s.mu.RLock()
				defer s.mu.RUnlock()

				return len(s.state.overlay) == 0
			})

			stop.Store(true)
			wg.Wait()

			So(folded, ShouldBeTrue)
			So(counts, ShouldBeGreaterThan, 0)
			So(wrong, ShouldBeEmpty)
		})
	})
}

// histSeamOps counts what the seams generator did.
type histSeamOps struct {
	fired, folds, seamCounts atomic.Int64
}

func TestHistoryCountsAtSeamsAgreeWithWalk(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	const (
		seeds = 8
		steps = 100
	)

	var ops histSeamOps

	for seed := range uint64(seeds) {
		Convey(fmt.Sprintf("Given generated history %d, with an operation made during counts at each of their "+
			"seams, and counts let go on at points of folds", seed), t, func() {
			h := newHistCountsHistory(ctx, t, 13000+seed)

			var diffs []string

			for i := range steps {
				So(h.step(), ShouldBeNil)

				at := fmt.Sprintf("seed %d step %d", seed, i)

				for ci, cs := range histCountSeams {
					if (i+ci)%3 == 0 {
						rg := histCountsRepGroups[(i+ci)%len(histCountsRepGroups)]
						diffs = append(diffs, h.histSeamCountStep(at+" "+cs.name, rg, cs.hook, &ops)...)
					}
				}

				seam := histFoldSeams[i%len(histFoldSeams)]
				rg := histCountsRepGroups[i%len(histCountsRepGroups)]

				if did, err := h.histSeamOne(h.rng.IntN(histSeamKinds)); err != nil {
					diffs = append(diffs, fmt.Sprintf("%s %s: %v", at, did, err))
				}

				got, err := histCountAtSeam(h.s, rg, seam, h.s.foldNow)
				if got.finished {
					ops.seamCounts.Add(1)
				}

				if err != nil || got.err != nil || got.wantErr != nil || (got.finished && got.n != got.want) {
					diffs = append(diffs, fmt.Sprintf("%s fold seam %d %s: count %d (%v, finished %v), walk %d "+
						"(%v), fold %v", at, i%len(histFoldSeams), rg, got.n, got.err, got.finished, got.want,
						got.wantErr, err))
				}

				diffs = append(diffs, histPendingDisagree(h.s)...)
				diffs = append(diffs, histCountsDisagree(h.s, at)...)

				if len(diffs) > 20 {
					break
				}
			}

			So(diffs, ShouldBeEmpty)
		})
	}

	t.Logf("operations at count seams %d (folds %d), counts let go on at fold seams %d", ops.fired.Load(),
		ops.folds.Load(), ops.seamCounts.Load())
}

// histPendingDisagree returns how what s's histPending tracks differs from
// s's pending keys (see pendingDisagreements), how what it holds of each key
// it has resolved differs from what s's segments hold folded of it, and how
// its indexes (byRG, adj, unresolved, done, its interned sets' and classes'
// counts of keys) differ from what its keys make them, as lines, empty if
// none does.
func histPendingDisagree(s *logStore) []string {
	s.mu.RLock()
	tracking := pendingDisagreements(&s.state)
	s.mu.RUnlock()

	return append(tracking, histPendingFolded(s)...)
}

// histPendingFolded is histPendingDisagree but for tracking.
func histPendingFolded(s *logStore) []string {
	p := s.state.pending

	p.mu.RLock()

	var (
		keys  []logKey
		mine  []histFolded
		idx   []int
		diffs []string
	)

	byRG := make(map[string]map[logKey]struct{})
	adj := make(map[string]map[histClass]int64)
	setRefs := make(map[uint32]int)
	classRefs := make(map[uint32]int)

	for k, e := range p.keys {
		if _, inUnresolved := p.unresolved[k]; inUnresolved == e.resolved {
			diffs = append(diffs, fmt.Sprintf("%x: resolved %v but in unresolved %v", k, e.resolved, inUnresolved))
		}

		if _, hasDone := p.done[k]; hasDone != e.has {
			diffs = append(diffs, fmt.Sprintf("%x: has %v but done %v", k, e.has, hasDone))
		}

		if e.rgs != 0 {
			setRefs[e.rgs]++
		}

		if e.has {
			classRefs[p.done[k].class]++
		}

		if !e.resolved {
			continue
		}

		f := p.foldedLocked(k, &e)
		f.rgs = slices.Clone(f.rgs)

		keys, mine, idx = append(keys, k), append(mine, f), append(idx, len(idx))

		histPendingIndexed(p, k, &e, byRG, adj)
	}

	diffs = append(diffs, histPendingIndexDiffs(p, byRG, adj, setRefs, classRefs)...)

	p.mu.RUnlock()

	return append(diffs, histPendingFactsDiffs(s, keys, mine, idx)...)
}

// histPendingIndexed adds resolved key k, whose entry in p is e, to byRG or
// adj, as histPending indexes it.
func histPendingIndexed(p *histPending, k logKey, e *histPendingKey, byRG map[string]map[logKey]struct{},
	adj map[string]map[histClass]int64,
) {
	if e.rgs == 0 {
		return
	}

	for _, rg := range p.sets[e.rgs].names {
		switch {
		case !e.counted():
			if byRG[rg] == nil {
				byRG[rg] = make(map[logKey]struct{})
			}

			byRG[rg][k] = struct{}{}
		case e.has:
			if adj[rg] == nil {
				adj[rg] = make(map[histClass]int64)
			}

			adj[rg][p.classes[p.done[k].class].class]++
		}
	}
}

// histPendingIndexDiffs returns how p's byRG, adj and interned sets' and
// classes' counts of keys differ from those given. The caller holds p's lock.
func histPendingIndexDiffs(p *histPending, byRG map[string]map[logKey]struct{}, adj map[string]map[histClass]int64,
	setRefs, classRefs map[uint32]int,
) []string {
	var diffs []string

	if fmt.Sprint(byRG) != fmt.Sprint(p.byRG) {
		diffs = append(diffs, fmt.Sprintf("byRG %v, recomputed %v", p.byRG, byRG))
	}

	if fmt.Sprint(adj) != fmt.Sprint(p.adj) {
		diffs = append(diffs, fmt.Sprintf("adj %v, recomputed %v", p.adj, adj))
	}

	for i := 1; i < len(p.sets); i++ {
		if p.sets[i].refs != setRefs[uint32(i)] {
			diffs = append(diffs, fmt.Sprintf("set %d %v refs %d, keys %d", i, p.sets[i].names, p.sets[i].refs,
				setRefs[uint32(i)]))
		}
	}

	for i := range p.classes {
		if p.classes[i].refs != classRefs[uint32(i)] {
			diffs = append(diffs, fmt.Sprintf("class %d refs %d, completions %d", i, p.classes[i].refs,
				classRefs[uint32(i)]))
		}
	}

	return diffs
}

// histPendingFactsDiffs returns how mine, what s's histPending holds folded of
// each of keys, differs from what s's segments hold folded of it, idx giving
// each key's index in mine.
func histPendingFactsDiffs(s *logStore, keys []logKey, mine []histFolded, idx []int) []string {
	if len(keys) == 0 {
		return nil
	}

	sortByLogKeyWith(keys, idx)

	gold, err := s.segs().foldedOf(keys)
	if err != nil {
		return []string{"foldedOf: " + err.Error()}
	}

	var diffs []string

	for j, i := range idx {
		got, want := mine[i], gold[j]
		slices.Sort(got.rgs)
		want.rgs = slices.Sorted(slices.Values(want.rgs))

		same := slices.Equal(got.rgs, want.rgs) && got.has == want.has &&
			(!got.has || got.histEntryFacts == want.histEntryFacts)
		if !same {
			diffs = append(diffs, fmt.Sprintf("%x: pending holds %+v, segments %+v", keys[j], got, want))
		}
	}

	return diffs
}

// histSeamCountStep counts rg of h's store, making, the first time seam is
// called, one single-key operation, or a fold if the gate is free, and
// returns how the count differs from both the walk's before it and after it.
func (h *histCountsHistory) histSeamCountStep(at, rg string, seam *atomic.Pointer[func()],
	ops *histSeamOps,
) []string {
	before, err := histSeamAnswers(h.s, rg, true)
	if err != nil {
		return []string{at + ": " + err.Error()}
	}

	var (
		armed atomic.Bool
		did   string
		opErr error
	)

	armed.Store(true)

	kind := h.rng.IntN(histSeamKinds + 2)
	hook := func() {
		if !armed.CompareAndSwap(true, false) {
			return
		}

		ops.fired.Add(1)

		if kind < histSeamKinds {
			did, opErr = h.histSeamOne(kind)

			return
		}

		gate := &h.s.state.pending.gate
		if !gate.TryLock() {
			did = "fold skipped"

			return
		}

		gate.Unlock()

		did, opErr = "fold", h.s.foldNow()

		ops.folds.Add(1)
	}

	seam.Store(&hook)

	got, errg := histSeamAnswers(h.s, rg, false)

	seam.Store(nil)

	after, err := histSeamAnswers(h.s, rg, true)
	if err != nil {
		return []string{at + ": " + err.Error()}
	}

	if opErr != nil || errg != nil || !histSeamBetween(got, before, after) {
		return []string{fmt.Sprintf("%s %s with %s (%v): got %s (%v), walk before %s, after %s", at, rg, did, opErr,
			got, errg, before, after)}
	}

	return nil
}

// histSeamAnswers is what rg's status count and each of histCountsQueries
// count, from the walk if walk, else from the store.
func histSeamAnswers(s *logStore, rg string, walk bool) ([]string, error) {
	var (
		n   int
		err error
	)

	if walk {
		n, err = walkCompleteCount(s, rg)
	} else {
		n, err = histStatusCount(s, rg)
	}

	if err != nil {
		return nil, err
	}

	out := []string{strconv.Itoa(n)}

	for _, q := range histCountsQueries() {
		var page *completeJobsPage

		if walk {
			page, err = walkRetrieveOldest(s, rg, q)
		} else {
			page, err = s.retrieveOldestCompleteJobsByRepGroup(rg, q)
		}

		if err != nil {
			return nil, err
		}

		out = append(out, fmt.Sprint(page.counted))
	}

	return out, nil
}

// histSeamBetween reports whether each of got is the same of before or of
// after.
func histSeamBetween(got, before, after []string) bool {
	if len(got) != len(before) || len(got) != len(after) {
		return false
	}

	for i := range got {
		if got[i] != before[i] && got[i] != after[i] {
			return false
		}
	}

	return true
}

func TestHistoryCountWatchOutlivesOthers(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given 10 jobs of "+histRaceRepGroup+" whose rglookups are folded, archived, their completions not",
		t, func() {
			pauseLogFolder()

			s := openLogStoreIn(ctx, t.TempDir())

			Reset(func() { So(s.close(ctx), ShouldBeNil) })

			jobs := histLiveCostJobs("echo outlive", histRaceRepGroup, 10, time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC))
			_, err := s.storeNewJobsGuarded(ctx, jobs, false, nil)
			So(err, ShouldBeNil)
			So(s.foldNow(), ShouldBeNil)
			So(archiveJobsInStore(s, histLiveCostCompleted(jobs)), ShouldBeNil)

			Convey("a count during which the fold of their completions commits, and other counts start and finish "+
				"after it, answers 10, as do they", func() {
				var (
					inner []int
					errs  []error
					done  bool
				)

				// the counts it makes call it too
				hook := func() {
					if done {
						return
					}

					done = true

					So(s.foldNow(), ShouldBeNil)

					for range 2 {
						n, errc := histStatusCount(s, histRaceRepGroup)
						inner, errs = append(inner, n), append(errs, errc)
					}
				}

				logHistCountHook.Store(&hook)
				Reset(func() { logHistCountHook.Store(nil) })

				n, errc := histStatusCount(s, histRaceRepGroup)

				logHistCountHook.Store(nil)

				So(errc, ShouldBeNil)
				So(errors.Join(errs...), ShouldBeNil)
				So(inner, ShouldResemble, []int{10, 10})
				So(n, ShouldEqual, 10)
				So(histPendingDisagree(s), ShouldBeEmpty)
			})
		})
}

func TestHistoryCountsKeyLookedUpAcrossAFreeze(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a queued job looked up under rga, frozen, then under rgb, and folded without a freeze", t, func() {
		histFreezeMinOverride.Store(1)
		Reset(func() { histFreezeMinOverride.Store(0) })
		pauseLogFolder()

		s := openLogStoreIn(ctx, t.TempDir())

		Reset(func() { So(s.close(ctx), ShouldBeNil) })

		start := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)

		rga, rgb, rgc := histCountsRepGroups[0], histCountsRepGroups[1], histCountsRepGroups[2]

		jobs := histLiveCostJobs("echo across", rga, 1, start)
		_, err := s.storeNewJobsGuarded(ctx, jobs, false, nil)
		So(err, ShouldBeNil)
		So(s.foldNow(), ShouldBeNil)

		// a fold of 40 more, frozen with it, so that one more rglookup is too
		// few to freeze
		more := histLiveCostJobs("echo filler", rgc, 40, start)
		_, err = s.storeNewJobsGuarded(ctx, more, false, nil)
		So(err, ShouldBeNil)
		So(s.foldNow(), ShouldBeNil)

		So(s.storeRepGroupLookups(ctx, []*Job{testDBJob(jobs[0].Cmd, rgb)}), ShouldBeNil)
		So(s.foldNow(), ShouldBeNil)

		Convey("once it is archived and folded, rga and rgb each count it, as the walk does", func() {
			So(archiveJobsInStore(s, histLiveCostCompleted(jobs)), ShouldBeNil)
			So(s.foldNow(), ShouldBeNil)

			for _, rg := range []string{rga, rgb} {
				want, errw := walkCompleteCount(s, rg)
				So(errw, ShouldBeNil)
				So(want, ShouldEqual, 1)

				n, errc := histStatusCount(s, rg)
				So(errc, ShouldBeNil)
				So(n, ShouldEqual, want)
			}

			So(histPendingDisagree(s), ShouldBeEmpty)
		})
	})
}

func TestHistoryLimitQueryReadsFewOpenAttributions(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	total := histOpenAttrsFolds * histOpenAttrsPerFold

	Convey(fmt.Sprintf("Given an open segment holding %d completions of %s, folded %d at a time, each fold's "+
		"started before the last's", total, histGrowRepGroup, histOpenAttrsPerFold), t, func() {
		s := histOpenAttrsStore(ctx, t)
		o := s.segs().open

		Convey("a limit 1 query reads about the log of their number of its attributions, and answers as the "+
			"walk does", func() {
			query := histCountsQueries()[1]
			before := o.attrReads.Load()

			got, err := s.retrieveOldestCompleteJobsByRepGroup(histGrowRepGroup, query)
			So(err, ShouldBeNil)

			read := o.attrReads.Load() - before
			So(read, ShouldBeGreaterThan, 0)
			So(read, ShouldBeLessThanOrEqualTo, 2*bits.Len(uint(total)))

			want, err := walkRetrieveOldest(s, histGrowRepGroup, query)
			So(err, ShouldBeNil)
			So(got.counted, ShouldResemble, want.counted)
			So(jobKeys(got.jobs), ShouldResemble, jobKeys(want.jobs))
		})
	})
}

func TestHistoryLimitQueryLetsGoOfTheOpenSegment(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given an open segment holding completions of "+histGrowRepGroup+", many of them run again", t, func() {
		s := histOpenAttrsStore(ctx, t)
		o := s.segs().open

		Convey("a limit query's selection, which passes over the attributions of those run again, holds the "+
			"open segment's lock at none of its steps, and answers as the walk does", func() {
			again := make([]*Job, 0, histOpenAttrsPerFold)
			for i := range histOpenAttrsPerFold {
				again = append(again, testDBJob(fmt.Sprintf("echo open attrs %d %d", histOpenAttrsFolds-1, i),
					histGrowRepGroup))
			}

			_, err := s.storeNewJobsGuarded(ctx, again, false, nil)
			So(err, ShouldBeNil)
			So(s.foldNow(), ShouldBeNil)

			var steps, free int

			hook := func() {
				steps++

				if o.mu.TryLock() {
					o.mu.Unlock()

					free++
				}
			}

			logHistSelectHook.Store(&hook)
			Reset(func() { logHistSelectHook.Store(nil) })

			query := histCountsQueries()[1]

			got, err := s.retrieveOldestCompleteJobsByRepGroup(histGrowRepGroup, query)
			So(err, ShouldBeNil)

			logHistSelectHook.Store(nil)

			So(steps, ShouldBeGreaterThan, histOpenAttrsPerFold)
			So(free, ShouldEqual, steps)

			want, err := walkRetrieveOldest(s, histGrowRepGroup, query)
			So(err, ShouldBeNil)
			So(got.counted, ShouldResemble, want.counted)
			So(jobKeys(got.jobs), ShouldResemble, jobKeys(want.jobs))
		})
	})
}

// histOpenAttrsStore returns a store, its folder paused, whose open segment
// holds histOpenAttrsFolds folds of histOpenAttrsPerFold completions of
// histGrowRepGroup each, each fold's started before the last's, with no
// history before them.
func histOpenAttrsStore(ctx context.Context, t *testing.T) *logStore {
	t.Helper()

	pauseLogFolder()

	s := openLogStoreIn(ctx, t.TempDir())

	Reset(func() { So(s.close(ctx), ShouldBeNil) })

	start := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)

	for i := range histOpenAttrsFolds {
		jobs := histLiveCostJobs(fmt.Sprintf("echo open attrs %d", i), histGrowRepGroup, histOpenAttrsPerFold,
			start.Add(-time.Duration(i)*time.Hour))
		_, err := s.storeNewJobsGuarded(ctx, jobs, false, nil)
		So(err, ShouldBeNil)
		So(archiveJobsInStore(s, histLiveCostCompleted(jobs)), ShouldBeNil)
		So(s.foldNow(), ShouldBeNil)
	}

	So(s.segs().segs, ShouldBeEmpty)

	return s
}

func TestHistoryCountGathersKeysThatMoveMeanwhile(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	n, kept := 2*histPendingBatch+100, 300

	Convey(fmt.Sprintf("Given %d completions of %s in a sealed segment, all but %d added again, their "+
		"rglookups unfolded", n+kept, histRaceRepGroup, kept), t, func() {
		pauseLogFolder()

		s := openLogStoreIn(ctx, t.TempDir())

		Reset(func() { So(s.close(ctx), ShouldBeNil) })

		start := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)

		So(histRaceArchive(ctx, s, "echo gathered", n+kept, false, start), ShouldBeNil)
		So(s.foldNow(), ShouldBeNil)
		So(s.sealNow(), ShouldBeNil)

		_, err := s.storeNewJobsGuarded(ctx, histLiveCostJobs("echo gathered", histRaceRepGroup, n, start), false,
			nil)
		So(err, ShouldBeNil)
		So(s.resolvePending(), ShouldBeNil)

		want, err := walkCompleteCount(s, histRaceRepGroup)
		So(err, ShouldBeNil)
		So(want, ShouldEqual, kept)

		Convey("a count whose gathering of its keys a fold of their rglookups comes during, moving them out of "+
			"its keys into what it takes out in one go, counts as the walk does", func() {
			var (
				once  sync.Once
				moved bool
			)

			hook := func() {
				once.Do(func() {
					moved = s.foldNow() == nil
				})
			}

			logHistCountBatchHook.Store(&hook)
			Reset(func() { logHistCountBatchHook.Store(nil) })

			got, errc := histStatusCount(s, histRaceRepGroup)

			logHistCountBatchHook.Store(nil)

			So(errc, ShouldBeNil)
			So(moved, ShouldBeTrue)
			So(got, ShouldEqual, want)
			So(histPendingDisagree(s), ShouldBeEmpty)
		})
	})
}

// histSeamOne makes one single-key operation of kind 0 to histSeamKinds-1 of
// h's history, reporting what it did: an add of a job not live, a relookup,
// an archive, a delete, a modify or a put-back of one archived job, by an
// add of a member of the dep group it alone depends on (see ownDepGroup). A
// count during one write of many keys may answer for some as before it and
// others as after (see historyRead.classCounts), so each is of one key that
// counts can see.
func (h *histCountsHistory) histSeamOne(kind int) (string, error) {
	switch kind {
	case 0, 1:
		for _, cmd := range h.cmds(histCountsCmds, false) {
			if h.live[cmd] {
				continue
			}

			job := h.job(cmd, h.repGroup())
			h.jobs[cmd], h.live[cmd] = job, true

			if _, err := h.s.storeNewJobsGuarded(h.ctx, []*Job{job}, kind == 0, nil); err != nil {
				return "add", err
			}

			if _, live, err := h.s.liveJob(job.Key()); err == nil && !live {
				h.live[cmd] = false
			}

			return "add " + cmd, nil
		}

		return "add none", nil
	case 2:
		cmds := h.cmds(1, true)
		if len(cmds) == 0 {
			return "relookup none", nil
		}

		return "relookup", h.s.storeRepGroupLookups(h.ctx, []*Job{testDBJob(cmds[0], h.repGroup())})
	case 3:
		return h.histSeamArchive()
	case 4:
		cmds := h.cmds(1, true)
		if len(cmds) == 0 {
			return "delete none", nil
		}

		h.live[cmds[0]] = false

		return "delete", h.s.deleteLiveJobs(h.ctx, []string{h.jobs[cmds[0]].Key()})
	case 5:
		return "modify", h.modify()
	default:
		return h.histSeamPutBack()
	}
}

// histSeamPutBack puts back one archived job of h's history that depends on
// a dep group of its own, if one is not live, by an add of a member of that
// dep group.
func (h *histCountsHistory) histSeamPutBack() (string, error) {
	for _, cmd := range h.cmds(histCountsCmds, false) {
		if dg, _, ok := ownDepGroup(cmd); ok && !h.live[cmd] {
			return "put back " + cmd, h.addMember(dg)
		}
	}

	return "put back none", nil
}

// histSeamArchive archives one job of h's history, live or not, with a
// varied class and start time, keeping it live to run again a quarter of the
// times it was live.
func (h *histCountsHistory) histSeamArchive() (string, error) {
	cmds := h.cmds(1, h.rng.IntN(5) > 0)
	if len(cmds) == 0 {
		return "archive none", nil
	}

	job, ok := h.jobs[cmds[0]]
	if !ok {
		return "archive none", nil
	}

	job.RerunAfterRun = h.live[cmds[0]] && h.rng.IntN(4) == 0
	job.State, job.Exited = JobStateComplete, true
	job.Exitcode = []int{0, 0, 1}[h.rng.IntN(3)]
	job.FailReason = []string{"", "", FailReasonRAM}[h.rng.IntN(3)]
	job.Lost = h.rng.IntN(6) == 0
	job.StartTime = h.start.Add(time.Duration(h.rng.IntN(12)) * time.Second)
	job.EndTime = job.StartTime.Add(time.Duration(h.rng.IntN(3)) * time.Second)
	h.live[cmds[0]] = job.RerunAfterRun

	if err := archiveJobsInStore(h.s, []*Job{job}); err != nil {
		return "archive", err
	}

	if job.RerunAfterRun {
		h.jobs[job.Cmd] = h.job(job.Cmd, job.RepGroup)
	}

	return "archive " + job.Cmd, nil
}
