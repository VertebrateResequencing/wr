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
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	. "github.com/smartystreets/goconvey/convey"
)

const (
	// histCountsSeeds is how many generated histories the count tests check,
	// histCountsSteps how many operations each makes and histCountsCmds how
	// many commands they draw jobs from.
	histCountsSeeds = 24
	histCountsSteps = 160
	histCountsCmds  = 36

	// histCountsDependentEvery is how often, by command, a generated job is a
	// dependent of one of histCountsDepGroups, so that an add of a member of
	// it puts back those archived (see histCountsHistory.addMember).
	histCountsDependentEvery = 3

	// histSeamKinds is how many kinds of single-key operation histSeamOne
	// makes.
	histSeamKinds = 7

	// histCountsCrashSeeds is how many generated histories the crash test
	// takes a copy of at each crash point, and histCountsCrashTail how many
	// adds and archives each makes for history to fold before then.
	histCountsCrashSeeds = 6
	histCountsCrashTail  = 6

	// histCountsFreezeMin is the fewest keys and rglookups the count tests let
	// an open segment's footer builder hold before it freezes them (see
	// histFreezeMinOverride), so that its frozen key index and rglookups, and
	// the drops of frozen ones, are read as a store with thousands of
	// completions a segment reads them.
	histCountsFreezeMin = 4

	// histCountsShrinkMin and histCountsShrinkRatio are the fewest keys a
	// map of the store's pending keys must once have held, and how many times
	// fewer it must hold now, for the count tests to make it again (see
	// shrinkDue): each key that leaves a map of 4 or more makes it again, so
	// that, in histories of a few keys a rep group, a count's range goes on
	// over an old map whenever a key leaves the one it ranges over, as one
	// over a backlog of thousands does once an eighth is left.
	histCountsShrinkMin   = 4
	histCountsShrinkRatio = 1
)

// histCountsRepGroups are the rep groups generated histories add jobs under.
var histCountsRepGroups = []string{"rga", "rgb", "rgc"} //nolint:gochecknoglobals // a constant table

// histCountsDepGroups are the dep groups generated histories' dependents
// depend on.
var histCountsDepGroups = []string{"dga", "dgb"} //nolint:gochecknoglobals // a constant table

// histCountsPutBacks is how many jobs generated histories' adds of members of
// dep groups have put back live, which the storms report.
var histCountsPutBacks atomic.Int64 //nolint:gochecknoglobals // a test's tally

// TestHistoryCountsSealLeavesEarlierIndexAlone pins that a seal replaces,
// rather than changes, a rep group's count sums: an index published before the
// seal shares them, and a count still holding it (which counts the sealed
// segment as the open one) must not see the seal's deltas in its sealed sums
// too.
func TestHistoryCountsSealLeavesEarlierIndexAlone(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a rep group with a sealed completion and another folded into the open segment", t, func() {
		pauseLogFolder()

		s, _ := openTestLogStore(t, ctx)

		const rg = "seal-counts"

		addAndArchive(ctx, s, testDBJob("echo seal counts 1", rg))
		foldOverlay(s)

		addAndArchive(ctx, s, testDBJob("echo seal counts 2", rg))
		So(s.foldNow(), ShouldBeNil)

		old := s.segs()
		So(old.counts[rg], ShouldNotBeEmpty)

		snapshot := maps.Clone(old.counts[rg])

		Convey("sealing the open segment leaves the earlier index's sums of the rep group as they were", func() {
			So(s.sealNow(), ShouldBeNil)
			So(s.segs(), ShouldNotEqual, old)
			So(old.counts[rg], ShouldResemble, snapshot)
		})
	})
}

// histCountsHistory generates a history in a log store: adds of jobs, some
// again under other rep groups while queued, re-adds of complete jobs to run
// again, archives of live and deleted jobs with varied classes and start
// times, some keeping their jobs live to run again, deletes, modifies that
// move a job to a new key, adds of members of dep groups that put back the
// archived jobs depending on them, folds, seals, reopens and compactions,
// which merge the sealed segments, from a seeded generator.
type histCountsHistory struct {
	ctx     context.Context //nolint:containedctx // a test's
	rng     *rand.Rand
	s       *logStore
	jobs    map[string]*Job // by cmd, as last added or modified
	live    map[string]bool // by cmd
	moved   int
	members int
	start   time.Time
}

// newHistCountsHistory returns a generator of seed's history in a new store,
// closed when the Convey block ends.
func newHistCountsHistory(ctx context.Context, t *testing.T, seed uint64) *histCountsHistory {
	t.Helper()

	histFreezeMinOverride.Store(histCountsFreezeMin)
	Reset(func() { histFreezeMinOverride.Store(0) })

	histShrinkMinOverride.Store(histCountsShrinkMin)
	histShrinkRatioOverride.Store(histCountsShrinkRatio)
	Reset(func() {
		histShrinkMinOverride.Store(0)
		histShrinkRatioOverride.Store(0)
	})

	h := &histCountsHistory{ctx: ctx, rng: rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15)), //nolint:gosec // a test's
		s: openLogStoreIn(ctx, t.TempDir()), jobs: make(map[string]*Job), live: make(map[string]bool),
		start: time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC)}

	Reset(func() { So(h.s.close(ctx), ShouldBeNil) })

	return h
}

// cmds returns n distinct commands, from those live if live, else from any.
func (h *histCountsHistory) cmds(n int, live bool) []string {
	var pool []string

	for i := range histCountsCmds {
		cmd := fmt.Sprintf("echo counts %d", i)
		if !live || h.live[cmd] {
			pool = append(pool, cmd)
		}
	}

	h.rng.Shuffle(len(pool), func(i, j int) { pool[i], pool[j] = pool[j], pool[i] })

	return pool[:min(n, len(pool))]
}

// job returns a new job running cmd under rg, if cmd is a dependent (see
// ownDepGroup), depending on one of histCountsDepGroups and on its own dep
// group.
func (h *histCountsHistory) job(cmd, rg string) *Job {
	job := testDBJob(cmd, rg)

	if own, i, ok := ownDepGroup(cmd); ok {
		dg := histCountsDepGroups[(i/histCountsDependentEvery)%len(histCountsDepGroups)]
		job.Dependencies = Dependencies{NewDepGroupDependency(dg), NewDepGroupDependency(own)}
	}

	return job
}

// ownDepGroup returns, if cmd is the i-th of histCountsCmds and i one of every
// histCountsDependentEvery, so a dependent, the dep group it alone depends on,
// and i.
func ownDepGroup(cmd string) (string, int, bool) {
	var i int
	if _, err := fmt.Sscanf(cmd, "echo counts %d", &i); err != nil || i%histCountsDependentEvery != 0 {
		return "", 0, false
	}

	return fmt.Sprintf("dg%d", i), i, true
}

// addMember adds a job of a command not drawn from otherwise under a rep
// group, a member of dg, which puts back live each archived job that depends
// on it, in one write, noting those it put back live.
func (h *histCountsHistory) addMember(dg string) error {
	h.members++
	job := testDBJob(fmt.Sprintf("echo counts member %d", h.members), h.repGroup())
	job.DepGroups = []string{dg}

	stored, err := h.s.storeNewJobsGuarded(h.ctx, []*Job{job}, false, nil)
	if err != nil {
		return err
	}

	for _, put := range stored.jobsToQueue {
		if _, ok := h.jobs[put.Cmd]; ok && put.Cmd != job.Cmd {
			h.jobs[put.Cmd], h.live[put.Cmd] = h.job(put.Cmd, put.RepGroup), true

			histCountsPutBacks.Add(1)
		}
	}

	return nil
}

// repGroup returns one of histCountsRepGroups.
func (h *histCountsHistory) repGroup() string {
	return histCountsRepGroups[h.rng.IntN(len(histCountsRepGroups))]
}

// step makes one operation of the history.
func (h *histCountsHistory) step() error {
	switch op := h.rng.IntN(15); {
	case op < 3:
		return h.add()
	case op == 3:
		return h.relookup()
	case op < 7:
		return h.archive()
	case op == 7:
		return h.deleteLive()
	case op == 8:
		return h.modify()
	case op < 11:
		return h.s.foldNow()
	case op == 11:
		if err := h.s.foldNow(); err != nil {
			return err
		}

		return h.s.sealNow()
	case op == 12:
		return h.reopen()
	case op == 13:
		return h.compact()
	default:
		return h.addMember(histCountsDepGroups[h.rng.IntN(len(histCountsDepGroups))])
	}
}

// add adds a few jobs under a rep group, skipping those already complete or,
// half the time, adding them again to run again.
func (h *histCountsHistory) add() error {
	rg := h.repGroup()

	var jobs []*Job

	for _, cmd := range h.cmds(1+h.rng.IntN(5), false) {
		if h.live[cmd] {
			continue
		}

		job := h.job(cmd, rg)
		jobs = append(jobs, job)
		h.jobs[cmd] = job
		h.live[cmd] = true
	}

	_, err := h.s.storeNewJobsGuarded(h.ctx, jobs, h.rng.IntN(2) == 0, nil)
	if err != nil {
		return err
	}

	for _, job := range jobs {
		if _, live, errl := h.s.liveJob(job.Key()); errl == nil && !live {
			h.live[job.Cmd] = false
		}
	}

	return nil
}

// relookup adds a few queued jobs again under another rep group.
func (h *histCountsHistory) relookup() error {
	cmds := h.cmds(1+h.rng.IntN(3), true)
	jobs := make([]*Job, 0, len(cmds))

	for _, cmd := range cmds {
		job := testDBJob(cmd, h.repGroup())
		jobs = append(jobs, job)
	}

	return h.s.storeRepGroupLookups(h.ctx, jobs)
}

// archive archives a few jobs, mostly live ones, a few of those marked to run
// again, so kept live, with a class and start time drawn from a few, so that
// classes repeat and starts tie.
func (h *histCountsHistory) archive() error {
	var jobs, kept []*Job

	for _, cmd := range h.cmds(1+h.rng.IntN(6), h.rng.IntN(5) > 0) {
		job, ok := h.jobs[cmd]
		if !ok {
			continue
		}

		job.RerunAfterRun = h.live[cmd] && h.rng.IntN(5) == 0
		if job.RerunAfterRun {
			kept = append(kept, job)
		}

		job.State, job.Exited = JobStateComplete, true
		job.Exitcode = []int{0, 0, 1}[h.rng.IntN(3)]
		job.FailReason = []string{"", "", FailReasonRAM}[h.rng.IntN(3)]
		job.Lost = h.rng.IntN(6) == 0
		job.StartTime = h.start.Add(time.Duration(h.rng.IntN(12)) * time.Second)
		job.EndTime = job.StartTime.Add(time.Duration(h.rng.IntN(3)) * time.Second)
		jobs = append(jobs, job)
		h.live[cmd] = job.RerunAfterRun
	}

	if err := archiveJobsInStore(h.s, jobs); err != nil {
		return err
	}

	// a job's archive is written once (see Job.completionArchived), so one
	// kept live archives again as a job of its own
	for _, job := range kept {
		h.jobs[job.Cmd] = h.job(job.Cmd, job.RepGroup)
	}

	return nil
}

// deleteLive deletes a few live jobs.
func (h *histCountsHistory) deleteLive() error {
	cmds := h.cmds(1+h.rng.IntN(2), true)
	keys := make([]string, 0, len(cmds))

	for _, cmd := range cmds {
		keys = append(keys, h.jobs[cmd].Key())
		h.live[cmd] = false
	}

	return h.s.deleteLiveJobs(h.ctx, keys)
}

// modify moves a live job to a new key, a command not drawn from otherwise,
// under a rep group, dropping its old key's rglookups.
func (h *histCountsHistory) modify() error {
	cmds := h.cmds(1, true)
	if len(cmds) == 0 {
		return nil
	}

	old := h.jobs[cmds[0]]
	h.moved++
	job := testDBJob(fmt.Sprintf("echo counts moved %d", h.moved), h.repGroup())

	if err := h.s.modifyLiveJobs(h.ctx, []string{old.Key()}, []*Job{job}); err != nil {
		return err
	}

	h.live[cmds[0]] = false
	h.jobs[job.Cmd] = job
	h.live[job.Cmd] = true

	return nil
}

// compact closes the store, compacts it as wr manager compact does, which
// merges its small sealed segments into one (see compactStoreDir), and opens
// it again.
func (h *histCountsHistory) compact() error {
	if err := h.s.close(h.ctx); err != nil {
		return err
	}

	dir := h.s.dir

	if err := compactStoreDir(h.ctx, storeConfig{dbFile: dir, configuredDBFile: dir}); err != nil {
		return err
	}

	s, err := openLogStore(h.ctx, dir)
	if err != nil {
		return err
	}

	h.s = s

	return nil
}

// reopen closes the store and opens it again, as a restart would.
func (h *histCountsHistory) reopen() error {
	if err := h.s.close(h.ctx); err != nil {
		return err
	}

	s, err := openLogStore(h.ctx, h.s.dir)
	if err != nil {
		return err
	}

	h.s = s

	return nil
}

func TestHistoryCountsAgreeWithWalk(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	for seed := range uint64(histCountsSeeds) {
		Convey(fmt.Sprintf("Given generated history %d of adds, re-adds, archives, deletes, modifies, folds, "+
			"seals and reopens", seed), t, func() {
			h := newHistCountsHistory(ctx, t, seed)

			Convey("every rep group's limited queries and status count agree with the per-key walk after "+
				"every step, and in a crash copy of the store every 20 steps, and what the store holds of its "+
				"pending keys agrees with its segments and itself", func() {
				var diffs []string

				for i := range histCountsSteps {
					So(h.step(), ShouldBeNil)

					diffs = append(diffs, histCountsDisagree(h.s, fmt.Sprintf("step %d", i))...)

					for _, d := range histPendingDisagree(h.s) {
						diffs = append(diffs, fmt.Sprintf("step %d: %s", i, d))
					}

					if i%20 == 19 {
						diffs = append(diffs, histCountsCrashCopyDisagree(ctx, t, h.s, i)...)
					}
				}

				So(diffs, ShouldBeEmpty)
			})
		})
	}
}

// histCountsDisagree returns how s's limited queries and status count of each
// rep group differ from those the per-key walk answers (see
// store_history_walk_test.go), as lines naming at, empty if none does.
func histCountsDisagree(s *logStore, at string) []string {
	var diffs []string

	for _, rg := range histCountsRepGroups {
		for qi, query := range histCountsQueries() {
			got, err := s.retrieveOldestCompleteJobsByRepGroup(rg, query)
			want, errw := walkRetrieveOldest(s, rg, query)

			if err != nil || errw != nil {
				return append(diffs, fmt.Sprintf("%s %s query %d: errors %v, %v", at, rg, qi, err, errw))
			}

			gotKeys, wantKeys := jobKeys(got.jobs), jobKeys(want.jobs)
			slices.Sort(gotKeys)
			slices.Sort(wantKeys)

			if fmt.Sprint(got.counted, got.fetched, gotKeys) != fmt.Sprint(want.counted, want.fetched, wantKeys) {
				diffs = append(diffs, fmt.Sprintf("%s %s query %d: got %v %v %v, the walk %v %v %v", at, rg, qi,
					got.counted, got.fetched, gotKeys, want.counted, want.fetched, wantKeys))
			}
		}

		status, err := s.retrieveCompleteJobStatusByRepGroup(rg, false)
		want, errw := walkCompleteCount(s, rg)

		if err != nil || errw != nil || status.Counts[JobStateComplete] != want {
			diffs = append(diffs, fmt.Sprintf("%s %s status: got %d (%v), the walk %d (%v)", at, rg,
				status.Counts[JobStateComplete], err, want, errw))
		}
	}

	return diffs
}

// histCountsQueries are the limited queries the count tests ask of each rep
// group: grouped by class, by fail reason alone, and keeping only those
// without one, at limits of 0 to 3.
func histCountsQueries() []completeJobsQuery {
	byClass := func(f *archivedJobFacets) (string, bool) {
		return fmt.Sprintf("%s.%d.%s.%v", f.State, f.Exitcode, f.FailReason, f.Lost), true
	}
	byFail := func(f *archivedJobFacets) (string, bool) { return f.FailReason, true }
	clean := func(f *archivedJobFacets) (string, bool) { return "", f.FailReason == "" }

	groups := []func(*archivedJobFacets) (string, bool){byClass, byFail, clean}
	limits := []int{0, 1, 3}
	queries := make([]completeJobsQuery, 0, len(groups)*len(limits))

	for _, group := range groups {
		for _, limit := range limits {
			queries = append(queries, completeJobsQuery{group: group, limit: func(string) int { return limit }})
		}
	}

	return queries
}

// histCountsCrashCopyDisagree returns how the queries of a copy of s's
// directory, taken while s is open, as a crash leaves it, differ from the
// per-key walk's of the copy once it is opened and recovered.
func histCountsCrashCopyDisagree(ctx context.Context, t *testing.T, s *logStore, step int) []string {
	t.Helper()

	dir := t.TempDir()
	if err := copyCrashStore(s.dir, dir); err != nil {
		return []string{fmt.Sprintf("step %d: crash copy: %v", step, err)}
	}

	c, err := openLogStore(ctx, dir)
	if err != nil {
		return []string{fmt.Sprintf("step %d: opening crash copy: %v", step, err)}
	}

	diffs := histCountsDisagree(c, fmt.Sprintf("crash copy at step %d", step))

	if err = c.close(ctx); err != nil {
		diffs = append(diffs, fmt.Sprintf("step %d: closing crash copy: %v", step, err))
	}

	return diffs
}

func TestHistoryCountsSurviveCrashes(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()
	points := histCountsCrashPoints()

	for _, point := range slices.Sorted(maps.Keys(points)) {
		for seed := range uint64(histCountsCrashSeeds) {
			Convey(fmt.Sprintf("Given generated history %d, then adds and archives history has yet to fold, and a "+
				"copy of the store taken as a crash leaves it once %s", seed, point), t, func() {
				pauseLogFolder()

				h := newHistCountsHistory(ctx, t, seed)

				for range histCountsSteps / 2 {
					So(h.step(), ShouldBeNil)
				}

				for range histCountsCrashTail {
					So(h.add(), ShouldBeNil)
					So(h.archive(), ShouldBeNil)
				}

				dir := t.TempDir()

				var (
					once    sync.Once
					taken   bool
					copyErr error
				)

				uninstall := points[point](func() {
					once.Do(func() { taken, copyErr = true, copyCrashStore(h.s.dir, dir) })
				})

				So(h.s.foldNow(), ShouldBeNil)
				So(h.s.sealNow(), ShouldBeNil)
				uninstall()
				So(taken, ShouldBeTrue)
				So(copyErr, ShouldBeNil)

				Convey("the copy, recovered, answers every rep group's queries as the per-key walk does, and its "+
					"status counts are the store's", func() {
					c, err := openLogStore(ctx, dir)
					So(err, ShouldBeNil)

					Reset(func() { So(c.close(ctx), ShouldBeNil) })

					So(histCountsDisagree(c, "recovered copy"), ShouldBeEmpty)

					for _, rg := range histCountsRepGroups {
						got, errc := c.retrieveCompleteJobStatusByRepGroup(rg, false)
						So(errc, ShouldBeNil)

						want, errs := h.s.retrieveCompleteJobStatusByRepGroup(rg, false)
						So(errs, ShouldBeNil)
						So(got.Counts, ShouldResemble, want.Counts)
					}
				})
			})
		}
	}
}

// histCountsCrashPoints installs, for each point a crash can come at in a fold
// or seal, a hook calling take there, returning what uninstalls it.
func histCountsCrashPoints() map[string]func(take func()) func() {
	return map[string]func(take func()) func(){
		"a fold has written its records, before it commits them": func(take func()) func() {
			hook := func() error { //nolint:unparam // logFoldWrittenHook's type, whose error fails the fold
				take()

				return nil
			}
			logFoldWrittenHook.Store(&hook)

			return func() { logFoldWrittenHook.Store(nil) }
		},
		"a fold has committed, before it drops what it folded from memory": func(take func()) func() {
			logFoldBatchHook.Store(&take)

			return func() { logFoldBatchHook.Store(nil) }
		},
		"a seal's segment is durable, before it is published": func(take func()) func() {
			logSealedHook.Store(&take)

			return func() { logSealedHook.Store(nil) }
		},
	}
}

func TestHistoryIndexSearchesAgreeKeyByKey(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	for seed := range uint64(histCountsCrashSeeds) {
		Convey(fmt.Sprintf("Given generated history %d, folded", seed), t, func() {
			h := newHistCountsHistory(ctx, t, seed)

			for range histCountsSteps {
				So(h.step(), ShouldBeNil)
			}

			So(h.s.foldNow(), ShouldBeNil)

			Convey("searching its segments for many keys at once finds, for each, the history entry and rep "+
				"groups searching for it alone does", func() {
				x := h.s.segs()
				keys, smallest := histIndexKeys(x)

				So(len(keys), ShouldBeGreaterThan, smallest)

				rng := rand.New(rand.NewPCG(seed, 1)) //nolint:gosec // a test's
				diffs := make([]string, 0)

				for _, n := range []int{1, 2, len(keys) / 4, len(keys) / 2, len(keys)} {
					diffs = append(diffs, histIndexSearchDiffs(x, histIndexSubset(rng, keys, n), rng)...)
				}

				So(diffs, ShouldBeEmpty)
			})
		})
	}
}

// histIndexKeys returns the keys x's sealed segments hold an entry or an
// rglookup of, and as many that x holds none of, sorted, and the fewest keys
// a sealed segment holds.
func histIndexKeys(x *histIndex) ([]logKey, int) {
	set := make(map[logKey]struct{})
	smallest := -1

	for _, seg := range x.segs {
		for _, e := range seg.keys {
			set[e.key] = struct{}{}
		}

		for _, l := range seg.lookupKeys {
			set[l.key] = struct{}{}
		}

		if smallest < 0 || len(seg.keys) < smallest {
			smallest = len(seg.keys)
		}
	}

	held := len(set)
	for i := range held {
		set[logKeyOf(testDBJob(fmt.Sprintf("echo absent %d", i), "rga"))] = struct{}{}
	}

	return keysOfSet(set), smallest
}

// histIndexSearchDiffs returns how x's newestRefs and lookupRGsOf of keys,
// wanting the rep groups of each drawn by rng, differ from those of each key
// alone, as lines, empty if they do not.
func histIndexSearchDiffs(x *histIndex, keys []logKey, rng *rand.Rand) []string {
	var diffs []string

	want := make([]bool, len(keys))
	for i := range want {
		want[i] = rng.IntN(4) > 0
	}

	refs, found := x.newestRefs(keys)
	rgs := x.lookupRGsOf(keys, want)

	for i, k := range keys {
		ref, alone := x.newestRefs([]logKey{k})
		if found[i] != alone[0] || found[i] && refs[i] != ref[0] {
			diffs = append(diffs, fmt.Sprintf("%d keys: key %x found %v at %+v, alone %v at %+v",
				len(keys), k, found[i], refs[i], alone[0], ref[0]))
		}

		if rg := x.lookupRGsOf([]logKey{k}, []bool{want[i]}); !slices.Equal(rgs[i], rg[0]) {
			diffs = append(diffs, fmt.Sprintf("%d keys: key %x rep groups %v, alone %v", len(keys), k, rgs[i],
				rg[0]))
		}
	}

	return diffs
}

// histIndexSubset returns n of keys, sorted, drawn by rng.
func histIndexSubset(rng *rand.Rand, keys []logKey, n int) []logKey {
	subset := slices.Clone(keys)
	rng.Shuffle(len(subset), func(i, j int) { subset[i], subset[j] = subset[j], subset[i] })
	subset = subset[:max(n, 1)]

	slices.SortFunc(subset, compareLogKeys)

	return subset
}

func TestHistoryCountsAcrossFreeze(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given an open history segment whose footer builder froze the rglookups of jobs added under rga", t,
		func() {
			pauseLogFolder()
			histFreezeMinOverride.Store(histCountsFreezeMin)
			Reset(func() { histFreezeMinOverride.Store(0) })

			s := openLogStoreIn(ctx, t.TempDir())

			Reset(func() { So(s.close(ctx), ShouldBeNil) })

			jobs := make([]*Job, histCountsFreezeMin)
			for i := range jobs {
				jobs[i] = testDBJob(fmt.Sprintf("echo freeze %d", i), "rga")
			}

			_, err := s.storeNewJobsGuarded(ctx, jobs, false, nil)
			So(err, ShouldBeNil)
			So(s.foldNow(), ShouldBeNil)
			So(s.open.open.foot.frozenLookupCount, ShouldEqual, histCountsFreezeMin)

			complete := func(job *Job) {
				job.State, job.Exited = JobStateComplete, true
				job.StartTime = time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC)
				job.EndTime = job.StartTime.Add(time.Minute)

				So(archiveJobsInStore(s, []*Job{job}), ShouldBeNil)
				So(s.foldNow(), ShouldBeNil)
			}

			Convey("a job looked up under rga again, then completed before the next freeze, is counted in rga once",
				func() {
					So(s.storeRepGroupLookups(ctx, []*Job{testDBJob(jobs[0].Cmd, "rga")}), ShouldBeNil)
					So(s.foldNow(), ShouldBeNil)

					complete(jobs[0])

					So(s.open.open.foot.recentLookups, ShouldBeGreaterThan, 0)
					So(histCountsDisagree(s, "after the completion"), ShouldBeEmpty)
				})

			Convey("a job moved to a new key, then added again under rgb and completed before the next freeze, is "+
				"counted in rgb and not rga", func() {
				So(s.modifyLiveJobs(ctx, []string{jobs[0].Key()}, []*Job{testDBJob("echo freeze moved", "rgc")}),
					ShouldBeNil)
				So(s.foldNow(), ShouldBeNil)

				again := testDBJob(jobs[0].Cmd, "rgb")
				_, err = s.storeNewJobsGuarded(ctx, []*Job{again}, false, nil)
				So(err, ShouldBeNil)
				So(s.foldNow(), ShouldBeNil)

				complete(again)

				So(s.open.open.foot.frozenDropped, ShouldContainKey, logKeyOf(again))
				So(histCountsDisagree(s, "after the completion"), ShouldBeEmpty)
			})
		})
}
