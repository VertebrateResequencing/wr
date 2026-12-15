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

// This file checks counts of a rep group while the store makes again the map
// of the pending keys the count corrects for that the count ranges over, as
// a map keeps the room it once needed: the count's range goes on over the old
// map. The 2g.3 fix's eighth review (2026-12-15) found that a key still in the
// old map, forgotten by a fold, put back live by an add of a member of its
// dep group and resolved into the store's class sums of such keys (adj)
// before the count reached it, was taken out of the count twice, by adj and by
// the count's own correction, as the resolve told only the counts that had
// read it. Set WR_HIST_STORM_REMADE to soak the generated rounds.

import (
	"context"
	"fmt"
	"math/rand/v2"
	"sync/atomic"
	"testing"
	"time"

	. "github.com/smartystreets/goconvey/convey"
)

// histRemadeJobs is how many archived jobs of grow the tests fold, so that
// the map of grow's pending keys is made again once an eighth of them is
// left (see shrinkDue).
const histRemadeJobs = 1024

// histRemadeFold is a fold of a store's backlog, chunk records a chunk, each
// chunk's commit held until step lets it go.
type histRemadeFold struct {
	steps, release chan struct{}
	done           chan error
	folded         atomic.Bool
	commits        atomic.Int64
}

// newHistRemadeFold starts a fold of s's backlog, chunk records a chunk, held
// at each chunk's read until step or finish.
func newHistRemadeFold(s *logStore, chunk int64) *histRemadeFold {
	f := &histRemadeFold{steps: make(chan struct{}), release: make(chan struct{}), done: make(chan error, 1)}

	logFoldChunkRecords.Store(chunk)

	committed := func() { f.commits.Add(1) }
	logHistCommitHook.Store(&committed)

	read := func() {
		select {
		case <-f.steps:
		case <-f.release:
		}
	}
	logFoldReadHook.Store(&read)

	go func() {
		err := s.foldNow()

		f.folded.Store(true)

		f.done <- err
	}()

	return f
}

// step lets the fold commit one more chunk, if it has one, waiting until it
// has.
func (f *histRemadeFold) step() {
	c := f.commits.Load()

	for !f.folded.Load() && f.commits.Load() == c {
		select {
		case f.steps <- struct{}{}:
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// finish lets the fold run to its end, returning its error.
func (f *histRemadeFold) finish() error {
	close(f.release)

	err := <-f.done

	logFoldReadHook.Store(nil)
	logHistCommitHook.Store(nil)
	logFoldChunkRecords.Store(0)

	return err
}

// histRemadeRound is a round of TestHistoryCountsAsTheirMapsAreMadeAgainAreExact:
// a store with jobs of grow, each a dependent of a dep group of its own,
// archived and folded, before each count most put back live, of which most
// archived again, not yet folded (see refill).
type histRemadeRound struct {
	ctx     context.Context //nolint:containedctx // a test's
	rng     *rand.Rand
	s       *logStore
	tag     string
	jobs    []*Job
	keys    []logKey
	live    []bool
	members int
}

// newHistRemadeRound returns a round named tag, its store's folder paused,
// its history drawn from rng.
func newHistRemadeRound(ctx context.Context, t *testing.T, rng *rand.Rand, tag string) *histRemadeRound {
	t.Helper()

	r := &histRemadeRound{ctx: ctx, rng: rng, s: openLogStoreIn(ctx, t.TempDir()), tag: tag}

	n := 40 + rng.IntN(200)
	r.jobs, r.keys, r.live = make([]*Job, n), make([]logKey, n), make([]bool, n)

	for i := range r.jobs {
		r.jobs[i] = r.job(i)

		var err error

		r.keys[i], err = parseLogKey(r.jobs[i].Key())
		So(err, ShouldBeNil)
	}

	_, err := r.s.storeNewJobsGuarded(ctx, r.jobs, false, nil)
	So(err, ShouldBeNil)
	So(r.s.foldNow(), ShouldBeNil)

	for i := range r.jobs {
		So(r.archive(i), ShouldBeNil)
	}

	So(r.s.foldNow(), ShouldBeNil)

	return r
}

// refill puts back most of r's jobs not live and archives most of those
// again, not folded, and half the time resolves them, so that they are the
// pending keys a count of grow corrects for, in byRG or unresolved, while
// those it leaves live are in adj or unresolved.
func (r *histRemadeRound) refill() error {
	for i := range r.jobs {
		if r.live[i] || r.rng.IntN(4) == 0 {
			continue
		}

		if err := r.putBack(i); err != nil {
			return err
		}

		if r.rng.IntN(4) == 0 {
			continue
		}

		if err := r.archive(i); err != nil {
			return err
		}
	}

	if r.rng.IntN(2) == 0 {
		return r.s.resolvePending()
	}

	return nil
}

// job returns the i-th job of r, of grow, a dependent of a dep group of its
// own.
func (r *histRemadeRound) job(i int) *Job {
	job := testDBJob(fmt.Sprintf("echo remade %s %d", r.tag, i), histGrowRepGroup)
	job.Dependencies = Dependencies{NewDepGroupDependency(fmt.Sprintf("remade %s dg %d", r.tag, i))}

	return job
}

// archive archives the i-th job of r, with an exit code of 0 or 1, as a job of
// its own, as a job's archive is written once (see Job.completionArchived).
func (r *histRemadeRound) archive(i int) error {
	job := r.job(i)
	job.Exitcode = r.rng.IntN(2)
	r.live[i] = false

	return archiveJobsInStore(r.s, histLiveCostCompleted([]*Job{job}))
}

// putBack puts the i-th job of r back live by an add of a member of its dep
// group.
func (r *histRemadeRound) putBack(i int) error {
	r.members++
	r.live[i] = true

	return histRemadePutBack(r.ctx, r.s, r.jobs[i], fmt.Sprintf("remade %s %d", r.tag, r.members))
}

// histRemadePutBack puts job, archived, back live by an add of a member,
// named for cmd, of the one dep group it depends on.
func histRemadePutBack(ctx context.Context, s *logStore, job *Job, cmd string) error {
	dg := job.Dependencies[0].DepGroup

	m := testDBJob(fmt.Sprintf("echo %s member of %s", cmd, dg), "member")
	m.DepGroups = []string{dg}

	stored, err := s.storeNewJobsGuarded(ctx, []*Job{m}, false, nil)
	if err != nil {
		return err
	}

	if len(stored.jobsToQueue) != 2 {
		return fmt.Errorf("member of %s put back %d jobs", dg, len(stored.jobsToQueue)-1) //nolint:err113 // a test's
	}

	return nil
}

// count counts grow once and makes each of histCountsQueries of it, while a
// fold steps from the gathering of each, which also puts back jobs not live
// and resolves the store's pending keys, and returns how each answer
// differed from the walk's before and after, counting them in counts and
// wrong, and the jobs put back in putBacks.
func (r *histRemadeRound) count(counts, wrong, putBacks *atomic.Int64) []string {
	var diffs []string

	queries := append([]*completeJobsQuery{nil}, histRemadeQueries()...)

	for _, q := range queries {
		if err := r.refill(); err != nil {
			return append(diffs, fmt.Sprintf("%s: refill: %v", r.tag, err))
		}

		f := newHistRemadeFold(r.s, int64(1+r.rng.IntN(3)))

		before, err := histRemadeAnswer(r.s, q, true)
		if err != nil {
			return append(diffs, fmt.Sprintf("%s: walk before: %v", r.tag, err))
		}

		var opErr error

		hook := func() {
			if opErr == nil {
				opErr = r.during(f, putBacks)
			}
		}
		logHistCountBatchHook.Store(&hook)

		got, errg := histRemadeAnswer(r.s, q, false)

		logHistCountBatchHook.Store(nil)

		if err = f.finish(); err != nil {
			return append(diffs, fmt.Sprintf("%s: fold: %v", r.tag, err))
		}

		after, err := histRemadeAnswer(r.s, q, true)
		if err != nil {
			return append(diffs, fmt.Sprintf("%s: walk after: %v", r.tag, err))
		}

		counts.Add(1)

		if opErr != nil || errg != nil || !histClassesBetween(got, before, after) {
			wrong.Add(1)

			diffs = append(diffs, fmt.Sprintf("%s query %d: got %v (%v, %v), walk before %v, after %v", r.tag,
				len(diffs), got, errg, opErr, before, after))
		}
	}

	return diffs
}

// histRemadeQueries are the limit queries the generated rounds make: by
// class at limits 0 and 1.
func histRemadeQueries() []*completeJobsQuery {
	qs := histCountsQueries()

	return []*completeJobsQuery{&qs[0], &qs[1]}
}

// histRemadeAnswer returns, if q is nil, grow's status count, else what q
// counts of grow by class, from the walk if walk, else from the store.
func histRemadeAnswer(s *logStore, q *completeJobsQuery, walk bool) (map[string]int, error) {
	if q == nil {
		count := histStatusCount
		if walk {
			count = walkCompleteCount
		}

		n, err := count(s, histGrowRepGroup)

		return map[string]int{"": n}, err
	}

	retrieve := s.retrieveOldestCompleteJobsByRepGroup
	if walk {
		retrieve = func(rg string, q completeJobsQuery) (*completeJobsPage, error) {
			return walkRetrieveOldest(s, rg, q)
		}
	}

	page, err := retrieve(histGrowRepGroup, *q)
	if err != nil {
		return nil, err
	}

	return page.counted, nil
}

// histClassesBetween reports whether each class of got is between that of
// before and after, inclusive, a class none holds being 0: each job answers
// as at one moment, and put-backs only take jobs out.
func histClassesBetween(got, before, after map[string]int) bool {
	classes := make(map[string]bool)

	for _, m := range []map[string]int{got, before, after} {
		for cl := range m {
			classes[cl] = true
		}
	}

	for cl := range classes {
		lo, hi := min(before[cl], after[cl]), max(before[cl], after[cl])
		if got[cl] < lo || got[cl] > hi {
			return false
		}
	}

	return true
}

// during is what a round's count does at the end of each batch of its
// gathering: it may step the fold, put back a job not live, or resolve the
// store's pending keys, one write of one key at a time.
func (r *histRemadeRound) during(f *histRemadeFold, putBacks *atomic.Int64) error {
	if r.rng.IntN(2) == 0 {
		f.step()
	}

	if err := r.maybePutBack(putBacks); err != nil {
		return err
	}

	if r.rng.IntN(4) == 0 {
		return r.s.resolvePending()
	}

	return nil
}

// maybePutBack puts back, a third of the times, one of r's jobs not live,
// half the times one the store has forgotten, counting it in putBacks.
func (r *histRemadeRound) maybePutBack(putBacks *atomic.Int64) error {
	if r.rng.IntN(3) > 0 {
		return nil
	}

	i := r.notLive(r.rng.IntN(2) == 0)
	if i < 0 {
		return nil
	}

	putBacks.Add(1)

	return r.putBack(i)
}

// notLive returns the index of one of r's jobs not live, if forgotten one
// the store no longer holds pending, such as one a fold has just forgotten
// that a count may yet read from an old map, or -1 if there is none.
func (r *histRemadeRound) notLive(forgotten bool) int {
	start := r.rng.IntN(len(r.jobs))

	p := r.s.state.pending

	p.mu.RLock()
	defer p.mu.RUnlock()

	for j := range r.jobs {
		i := (start + j) % len(r.jobs)
		if r.live[i] {
			continue
		}

		if _, pending := p.keys[r.keys[i]]; !forgotten || !pending {
			return i
		}
	}

	return -1
}

func TestHistoryCountOfKeysPutBackFromAMapMadeAgain(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	for name, count := range histCountKinds() {
		Convey(fmt.Sprintf("Given %d archived jobs of grow the store has yet to fold, %s, during whose "+
			"gathering a fold forgets them, making their map again, and 5 of those it has yet to read from the "+
			"old map are each put back and resolved, answers between the walk before and after, and as the walk "+
			"once done", histRemadeJobs, name), t, func() {
			histUseBatch(1)
			pauseLogFolder()

			s, jobs := histRemadeStore(ctx, t, "put back")
			p := s.state.pending

			Reset(func() { logHistCountBatchHook.Store(nil) })

			before, err := walkCompleteCount(s, histGrowRepGroup)
			So(err, ShouldBeNil)
			So(before, ShouldEqual, histRemadeJobs)

			var (
				fired   atomic.Bool
				hookErr error
				putBack int
			)

			hook := func() {
				if !fired.CompareAndSwap(false, true) {
					return
				}

				old := histRemadeByRG(p)

				if hookErr = s.foldNow(); hookErr != nil {
					return
				}

				read := histRemadeRead(p)

				for k := range old {
					if _, ok := read[k]; ok || putBack == 5 {
						continue
					}

					if hookErr = histRemadePutBack(ctx, s, jobs[k], "put back"); hookErr != nil {
						return
					}

					putBack++
				}

				hookErr = s.resolvePending()
			}
			logHistCountBatchHook.Store(&hook)

			got, err := count(s, histGrowRepGroup)

			logHistCountBatchHook.Store(nil)

			So(err, ShouldBeNil)
			So(hookErr, ShouldBeNil)
			So(fired.Load(), ShouldBeTrue)
			So(putBack, ShouldEqual, 5)

			after, err := walkCompleteCount(s, histGrowRepGroup)
			So(err, ShouldBeNil)
			So(after, ShouldEqual, histRemadeJobs-5)
			So(got, ShouldBeBetweenOrEqual, after, before)

			again, err := count(s, histGrowRepGroup)
			So(err, ShouldBeNil)
			So(again, ShouldEqual, after)
		})
	}
}

// histRemadeStore returns a store, its folder paused, closed when the Convey
// ends, with histRemadeJobs jobs of grow, each a dependent of a dep group of
// its own named for cmd, whose adds are folded, archived with exit code 0
// and resolved but not folded, so that they are the pending keys a count of
// grow corrects for; and the jobs, by key.
func histRemadeStore(ctx context.Context, t *testing.T, cmd string) (*logStore, map[logKey]*Job) {
	t.Helper()

	s := openLogStoreIn(ctx, t.TempDir())

	Reset(func() { So(s.close(ctx), ShouldBeNil) })

	jobs := make([]*Job, histRemadeJobs)
	byKey := make(map[logKey]*Job, len(jobs))

	for i := range jobs {
		jobs[i] = testDBJob(fmt.Sprintf("echo %s %d", cmd, i), histGrowRepGroup)
		jobs[i].Dependencies = Dependencies{NewDepGroupDependency(fmt.Sprintf("%s dg %d", cmd, i))}

		k, err := parseLogKey(jobs[i].Key())
		So(err, ShouldBeNil)

		byKey[k] = jobs[i]
	}

	_, err := s.storeNewJobsGuarded(ctx, jobs, false, nil)
	So(err, ShouldBeNil)
	So(s.foldNow(), ShouldBeNil)
	So(archiveJobsInStore(s, histLiveCostCompleted(jobs)), ShouldBeNil)
	So(s.resolvePending(), ShouldBeNil)
	So(len(histRemadeByRG(s.state.pending)), ShouldEqual, histRemadeJobs)

	return s, byKey
}

// histRemadeByRG returns the map of p's pending keys of grow a count of grow
// corrects for, as p holds it now.
func histRemadeByRG(p *histPending) map[logKey]struct{} {
	p.mu.RLock()
	defer p.mu.RUnlock()

	return p.byRG[histGrowRepGroup]
}

// histRemadeRead returns the keys the one count p's watches watch has read.
func histRemadeRead(p *histPending) map[logKey]int32 {
	p.mu.RLock()
	defer p.mu.RUnlock()

	p.watchMu.Lock()
	defer p.watchMu.Unlock()

	read := make(map[logKey]int32)

	for w := range p.watches {
		for k, i := range w.view.cset {
			read[k] = i
		}
	}

	return read
}

func TestHistoryCountsAsTheirMapsAreMadeAgainAreExact(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()
	seeds, rounds := histStormSize("WR_HIST_STORM_SEEDS", 3), histStormSize("WR_HIST_STORM_REMADE", 12)

	var counts, wrong, putBacks atomic.Int64

	for seed, batch := range histStormRuns(seeds) {
		Convey(fmt.Sprintf("Given generated history %d, %d keys a batch, archived dependents of grow put back and "+
			"archived again, each count and limit query of grow, during whose gathering a fold steps a few "+
			"records a chunk, making again the maps it ranges over as it forgets their keys, while jobs are put "+
			"back one at a time and resolved, answers, class by class, between the walk before and after", seed,
			batch), t, func() {
			histUseBatch(batch)
			histUseShrink()
			pauseLogFolder()

			rng := rand.New(rand.NewPCG(seed, 71000+seed)) //nolint:gosec // a test's

			var diffs []string

			for round := range rounds {
				r := newHistRemadeRound(ctx, t, rng, fmt.Sprintf("%d.%d", seed, round))

				diffs = append(diffs, r.count(&counts, &wrong, &putBacks)...)

				So(r.s.close(ctx), ShouldBeNil)

				if len(diffs) > 10 {
					break
				}
			}

			So(diffs, ShouldBeEmpty)
		})
	}

	t.Logf("HISTSTORM REMADE counts %d wrong %d put backs during counts %d", counts.Load(), wrong.Load(),
		putBacks.Load())
}

// histUseShrink makes histPending make each of its maps again as each key
// leaves it, until it holds fewer than histCountsShrinkMin, until the Convey
// ends (see shrinkDue), so that a count's range goes on over an old map
// whenever a key leaves the one it ranges over.
func histUseShrink() {
	histShrinkMinOverride.Store(histCountsShrinkMin)
	histShrinkRatioOverride.Store(histCountsShrinkRatio)

	Reset(func() {
		histShrinkMinOverride.Store(0)
		histShrinkRatioOverride.Store(0)
	})
}

func TestHistoryCountOfAKeyPutBackAsItsMapIsMadeAgain(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey(fmt.Sprintf("Given %d archived jobs of grow, folded, put back and archived again with another exit "+
		"code, a limit 1 query made as a fold of those archives leaves an eighth of them pending, during "+
		"whose gathering one it has yet to read is put back, answers as the walk before or after", histRemadeJobs),
		t, func() {
			histUseBatch(1)
			pauseLogFolder()

			s, jobs := histRemadeStore(ctx, t, "renote")
			So(s.foldNow(), ShouldBeNil)

			for _, job := range jobs {
				So(histRemadePutBack(ctx, s, job, "renote again"), ShouldBeNil)
			}

			for _, job := range jobs {
				again := testDBJob(job.Cmd, histGrowRepGroup)
				again.Dependencies, again.Exitcode = job.Dependencies, 1
				So(archiveJobsInStore(s, histLiveCostCompleted([]*Job{again})), ShouldBeNil)
			}

			So(s.resolvePending(), ShouldBeNil)

			p := s.state.pending
			So(len(histRemadeByRG(p)), ShouldEqual, histRemadeJobs)

			q := histCountsQueries()[1]

			var (
				fired               atomic.Bool
				putBack             atomic.Bool
				before, got, after  *completeJobsPage
				queryErr, hookErr   error
				beforeErr, afterErr error
			)

			put := func() {
				if putBack.Load() {
					return
				}

				read := histRemadeRead(p)

				for k := range histRemadeByRG(p) {
					if _, ok := read[k]; !ok {
						putBack.Store(true)

						hookErr = histRemadePutBack(ctx, s, jobs[k], "renote mid count")

						return
					}
				}
			}

			read := func() {
				if len(histRemadeByRG(p)) > histRemadeJobs/histShrinkRatio+1 || !fired.CompareAndSwap(false, true) {
					return
				}

				before, beforeErr = walkRetrieveOldest(s, histGrowRepGroup, q)

				logHistCountBatchHook.Store(&put)

				got, queryErr = s.retrieveOldestCompleteJobsByRepGroup(histGrowRepGroup, q)

				logHistCountBatchHook.Store(nil)

				after, afterErr = walkRetrieveOldest(s, histGrowRepGroup, q)
			}

			logFoldChunkRecords.Store(1)
			logFoldReadHook.Store(&read)

			Reset(func() {
				logFoldReadHook.Store(nil)
				logHistCountBatchHook.Store(nil)
				logFoldChunkRecords.Store(0)
			})

			So(s.foldNow(), ShouldBeNil)

			logFoldReadHook.Store(nil)
			logFoldChunkRecords.Store(0)

			So(fired.Load(), ShouldBeTrue)
			So(putBack.Load(), ShouldBeTrue)
			So(hookErr, ShouldBeNil)
			So(beforeErr, ShouldBeNil)
			So(afterErr, ShouldBeNil)
			So(queryErr, ShouldBeNil)
			So(fmt.Sprint(before.counted), ShouldNotEqual, fmt.Sprint(after.counted))
			So(fmt.Sprint(got.counted), ShouldBeIn, fmt.Sprint(before.counted), fmt.Sprint(after.counted))
		})
}
