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
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	jqs "github.com/VertebrateResequencing/wr/jobqueue/scheduler"
	"github.com/VertebrateResequencing/wr/jobqueue/wal"
	"github.com/VertebrateResequencing/wr/limiter"
	. "github.com/smartystreets/goconvey/convey"
)

// recStoreNewJobsGuarded is the name a recording gives storeNewJobsGuarded calls.
const recStoreNewJobsGuarded = "storeNewJobsGuarded"

const (
	// storeReplayEnv names the env var holding the recording TestStoreReplay
	// replays.
	storeReplayEnv = "WR_STORE_REPLAY"

	// removedMethodsRecording is the committed bbolt recording of calls to the
	// methods Phase 1 removes from store, which spec A5 acceptance test 4
	// replays onto a store without them.
	removedMethodsRecording = "testdata/store_record/removed_methods.rec"

	// boltWorkloadRecording is the committed recording of recordWorkload, as
	// it was before Phase 1, against a bbolt store, which returned a
	// change-ahead handle from each prepare and move.
	boltWorkloadRecording = "testdata/store_record/bolt_workload.rec"

	// boltDependentRecordings holds the committed recordings, against a bbolt
	// store, of recordDependentRead's add reading a started live dependent
	// after each of dependentWrites, by name (see boltDependentRecording).
	boltDependentRecordings = "testdata/store_record/bolt_dependent"

	// boltLearnedBetweenRecording is the committed recording, against a bbolt
	// store, which learns a sample as it archives, of an archive, a load of its
	// ReqGroup's learned requirements, and a second archive of a higher peak
	// RAM, the last call.
	boltLearnedBetweenRecording = "testdata/store_record/bolt_learned_between.rec"

	// recordTestRepGroup* are the RepGroups recordWorkload adds jobs in.
	recordTestRepGroupA     = "record-a"
	recordTestRepGroupB     = "record-b"
	recordTestRepGroupChild = "record-child"
	recordTestDepGroup      = "record-dg"
	recordTestDepGroup2     = "record-dg-2"
	recordTestChildDepGroup = "record-child-dg"
	recordTestLimitGroup    = "record-lg"
	recordTestReqGroup      = "db_test"

	// recordTestHost is the host the recorded jobs run on.
	recordTestHost = "record-host"
)

// recordTestBase is the fixed time recordWorkload's job times count from, so
// that its cutoff picks the same jobs whenever it runs.
var recordTestBase = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC) //nolint:gochecknoglobals

// removedMethodsCalls are the methods of removedMethodsRecording's calls, in
// order.
var removedMethodsCalls = slices.Concat( //nolint:gochecknoglobals
	slices.Repeat([]string{recStoreNewJobsGuarded}, 3),
	slices.Repeat([]string{"updateJobRunStateDurableWithin"}, 3),
	[]string{"logReserveNotDurable", "setBatchTuning"},
)

const (
	// recordNeverAsked is the question an askingStore asks.
	recordNeverAsked = "record-never-asked"

	// recordRepGroupsMethod is the recorded method name of retrieveRepGroups.
	recordRepGroupsMethod = "retrieveRepGroups"

	// recordResolveMethod is the recorded method name of resolveDependencies.
	recordResolveMethod = "resolveDependencies"
)

// errBoom is the error boomRepGroupsStore adds.
var errBoom = errors.New("boom")

// pausingArchiveWait is the longest a pausingArchiveStore or its test waits
// for the other: far longer than one archive takes.
const pausingArchiveWait = 10 * time.Second

const (
	// recordCachedMethod and recordRefreshMethod are the recorded method names
	// of cachedReqGroupRecs and refreshReqGroupRecs.
	recordCachedMethod  = "cachedReqGroupRecs"
	recordRefreshMethod = "refreshReqGroupRecs"

	// learnedTestReqGroup is the ReqGroup of the jobs the learned-requirements
	// recordings archive.
	learnedTestReqGroup = "record-learned"

	// learnedTestInterval is the refresh interval recordLearnedThrottled sets
	// and then sleeps past, as a manager's clock passes it between two loads,
	// so that its recording loads where a replay at full speed would not.
	learnedTestInterval = 500 * time.Millisecond

	// learnedTestLoadDelay is how long each load of learned requirements takes
	// while recordLearnedBetweenWrites's recording replays: far longer than a
	// replay takes to reach its next calls, so that a load the replay starts in
	// the background cannot finish before them.
	learnedTestLoadDelay = 100 * time.Millisecond
)

// boltDependentWrites are the writes after which bbolt's live record of a job,
// which is what bbolt answered it as when an add read it as a live dependent,
// was not as the job was added (spec A5), each the name of a recording in
// boltDependentRecordings.
var boltDependentWrites = []string{ //nolint:gochecknoglobals
	"modified",
	"modified keeping its key",
	"reserved through reserveRunState and added again",
	"delayed, deleted and added again",
	"alongside a second started dependent with other Dependencies",
	"reserved, put back to run again, and added again",
	"delayed, modified to another key, and added again under its old key",
	"added again in another RepGroup",
	"added again in another RepGroup once reserved",
	"added again in another RepGroup once delayed",
	"kept live by its archive and added again ignoring complete jobs",
	"changed durably",
	"changed ahead with a handle",
	"exited durably",
	"exited",
	"put back to run again",
	"kept live by its archive",
	"marked to run again",
	"not marked to run again, being unmarked",
}

func TestStoreRecordReplayLimitGroups(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a log recording that stores a count limit group, then names a time-based group and "+
		"forgets the count group, then reads the stored limits", t, func() {
		const (
			countGroup = "record-forgotten-lg"
			timeGroup  = "time < 23:59:59"
		)

		_, timeGD := limiter.NameToGroupData(timeGroup)
		So(timeGD.IsValid(), ShouldBeTrue)
		So(timeGD.IsCount(), ShouldBeFalse)

		path := filepath.Join(t.TempDir(), "limits.rec")

		s, err := newRecordingStore(ctx, openStoreIn(ctx, t.TempDir()), path)
		So(err, ShouldBeNil)

		changed, removed, err := s.storeLimitGroups(map[string]*limiter.GroupData{
			countGroup: limiter.NewCountGroupData(5),
		})
		So(err, ShouldBeNil)
		So(changed, ShouldResemble, []string{countGroup})
		So(removed, ShouldBeEmpty)

		changed, removed, err = s.storeLimitGroups(map[string]*limiter.GroupData{
			timeGroup:  timeGD,
			countGroup: limiter.NewCountGroupData(-1),
		})
		So(err, ShouldBeNil)
		So(changed, ShouldBeEmpty)
		So(removed, ShouldResemble, []string{countGroup})

		limits, err := s.retrieveStoredLimits([]string{countGroup, timeGroup})
		So(err, ShouldBeNil)
		So(limits, ShouldResemble, []int64{-1, -1})
		So(s.close(ctx), ShouldBeNil)

		Convey("replayed against a fresh store, every call replays with no mismatch", func() {
			replayTo, _ := openTestStore(t, ctx)

			stats, err := replayRecording(ctx, path, replayTo)
			So(err, ShouldBeNil)
			So(stats.calls, ShouldEqual, 3)
			So(stats.mismatches, ShouldBeEmpty)
		})
	})
}

// TestStoreReplayEmptyClosedRecording proves a recording closed before any
// call, holding only recordingEndFrame, replays as a whole recording of no
// calls, not as one damaged.
func TestStoreReplayEmptyClosedRecording(t *testing.T) {
	ctx := context.Background()

	Convey("A recording closed before any call replays as no calls, without error", t, func() {
		path := filepath.Join(t.TempDir(), "rec")
		rs, err := newRecordingStore(ctx, openStoreIn(ctx, t.TempDir()), path)
		So(err, ShouldBeNil)
		So(rs.close(ctx), ShouldBeNil)

		replayTo, _ := openTestStore(t, ctx)

		stats, err := replayRecording(ctx, path, replayTo)
		So(err, ShouldBeNil)
		So(stats.calls, ShouldEqual, 0)
	})
}

// TestReplayOverlapsWriteStartedJustBeforeEnd proves a write that started
// inside a call, at the sequence number just before the call's End,
// overlapped it, so the call's answer is not compared.
func TestReplayOverlapsWriteStartedJustBeforeEnd(t *testing.T) {
	Convey("A read at [1, 4] overlaps a write that started at 3, just before the read's End", t, func() {
		w := writeSpans{starts: []uint64{3}, maxEnds: []uint64{5}}

		So(w.overlaps(&recordedCall{Start: 1, End: 4}), ShouldBeTrue)
		So(w.overlaps(&recordedCall{Start: 6, End: 7}), ShouldBeFalse)
	})
}

// TestLearnedReplayStampZeroAtMostAny proves a recorded reqStatChanges of 0,
// the stamp of a cache that has loaded nothing, is at most any stamp the
// replayed store gives.
func TestLearnedReplayStampZeroAtMostAny(t *testing.T) {
	Convey("A recorded change stamp of 0 is at most a replayed stamp of 0, and of 3", t, func() {
		So(newLearnedReplay().stampAtMost(storeDigest(uint32(0)), 0), ShouldBeTrue)
		So(newLearnedReplay().stampAtMost(storeDigest(uint32(0)), 3), ShouldBeTrue)
		So(newLearnedReplay().stampAtMost(storeDigest(uint32(4)), 3), ShouldBeFalse)
	})
}

func TestRecordingJobsQueryFirstLimit(t *testing.T) {
	Convey("A recordingJobsQuery asked a group's limit twice notes the first answer", t, func() {
		asked := 0
		q := &recordingJobsQuery{
			query: completeJobsQuery{limit: func(string) int {
				asked++

				return asked
			}},
			groups: make(map[string]recGroupAnswer),
			limits: make(map[string]int),
		}

		So(q.limit("g"), ShouldEqual, 1)
		So(q.limit("g"), ShouldEqual, 2)

		_, limits := q.answers()
		So(limits["g"], ShouldEqual, 1)
	})
}

func TestStoreDigestOfHandles(t *testing.T) {
	Convey("A rerunGuard or func digests as whether one was returned, not which", t, func() {
		So(storeDigest((*rerunGuard)(nil)), ShouldNotEqual, storeDigest(&rerunGuard{}))
		So(storeDigest(&rerunGuard{}), ShouldEqual, storeDigest(&rerunGuard{}))
		So(storeDigest((func())(nil)), ShouldNotEqual, storeDigest(func() {}))
		So(storeDigest(func() {}), ShouldEqual, storeDigest(func() {}))
	})
}

// scanRecordedCalls returns the calls of the recording at path, in order, as
// far as recording.scan gives them, and its error.
func scanRecordedCalls(path string) ([]recordedCall, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}

	defer file.Close()

	info, err := file.Stat()
	if err != nil {
		return nil, err
	}

	var calls []recordedCall

	err = recording{file: file, path: path, size: info.Size()}.scan(func(rec []byte) error {
		var call recordedCall
		if errd := decodeRecorded(rec, &call); errd != nil {
			return errd
		}

		calls = append(calls, call)

		return nil
	})

	return calls, err
}

// recordingFrameStarts returns the offsets of the frames of the recording at
// path, in order.
func recordingFrameStarts(t *testing.T, path string) []int {
	t.Helper()

	file, err := os.Open(path)
	So(err, ShouldBeNil)

	defer file.Close()

	var starts []int

	_, err = wal.ScanFrames(file, func(off int64, _ bool, _ []byte) error {
		starts = append(starts, int(off))

		return nil
	})
	So(err, ShouldBeNil)

	return starts
}

func TestStoreRecordReplayCommandVariants(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a log recording of a command dependency resolved while a live job with that command "+
		"has a container image", t, func() {
		path := filepath.Join(t.TempDir(), "variants.rec")

		s, err := newRecordingStore(ctx, openStoreIn(ctx, t.TempDir()), path)
		So(err, ShouldBeNil)

		variant := testDBJob("echo record variant", "record-variant")
		variant.WithDocker = "record-image"

		_, err = s.storeNewJobsGuarded(ctx, []*Job{variant}, false, nil)
		So(err, ShouldBeNil)

		groups := newDepGroupMembers()
		groups.variants.record(variant.Key(), variant.commandKey(variant.Key()))

		dependent := testDBJob("echo record variant dependent", "record-variant")
		dependent.Dependencies = Dependencies{NewEssenceDependency(variant.Cmd, "")}

		resolved, err := s.resolveDependencies(ctx, []*Job{dependent}, groups)
		So(err, ShouldBeNil)
		So(resolved, ShouldHaveLength, 1)
		So(resolved[0].deps, ShouldResemble, []string{variant.Key()})
		So(s.close(ctx), ShouldBeNil)

		Convey("replayed against a fresh store, both calls replay with no mismatch", func() {
			replayTo, _ := openTestStore(t, ctx)

			stats, err := replayRecording(ctx, path, replayTo)
			So(err, ShouldBeNil)
			So(stats.calls, ShouldEqual, 2)
			So(stats.mismatches, ShouldBeEmpty)
		})

		Convey("replayed against a fresh store asking for another command's variants, the resolution "+
			"mismatches", func() {
			replayTo, _ := openTestStore(t, ctx)
			asking := askingStore{store: replayTo, askGroups: func(g depGroupState) {
				g.liveCommandVariants(recordNeverAsked)
			}}

			stats, err := replayRecording(ctx, path, asking)
			So(err, ShouldBeNil)
			So(mismatchedMethods(stats), ShouldResemble, []string{recordResolveMethod})
		})
	})
}

// recordJobChanges kicks buried b[20], and a job replacing b[42], through
// queueJobChange. bbolt's recording of this workload (see bolt_workload.rec)
// also prepared, discarded and moved change-ahead handles, which a replay
// skips.
func recordJobChanges(ctx context.Context, s store, b []*Job) {
	s.queueJobChange(ctx, b[20], recordKickChange)

	replacement := testDBJob("echo record b 42 replacement", recordTestRepGroupB)
	s.queueJobChange(ctx, replacement, recordKickChange)
}

// TestStoreRecordReplayLiveDependents covers the live dependents of an add in
// spec A5: a committed bbolt recording of an add reading a started live
// dependent, after each write that leaves bbolt's live record of it other than
// as it was added, replays against the log store with no mismatch. bbolt
// answered that dependent as its live record held it, without its run state,
// and the log store answers it with its latest state.
func TestStoreRecordReplayLiveDependents(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	for _, name := range boltDependentWrites {
		Convey("Given a bbolt recording of an add reading a started live dependent "+name, t, func() {
			path := boltDependentRecording(name)

			Convey("replayed against a fresh log store, there is no mismatch", func() {
				replayTo, _ := openTestStore(t, ctx)

				stats, err := replayRecordingFolding(ctx, path, replayTo, replayTo)
				So(err, ShouldBeNil)
				So(stats.calls, ShouldBeGreaterThan, 0)
				So(mismatchedMethods(stats), ShouldBeEmpty)
			})
		})
	}

	Convey("Given a bbolt recording of an add reading a started live dependent changed ahead with no handle, "+
		"which bbolt did not store", t, func() {
		path := boltDependentRecording("flipped")

		Convey("replayed against a fresh log store, there is no mismatch", func() {
			replayTo, _ := openTestStore(t, ctx)

			stats, err := replayRecordingFolding(ctx, path, replayTo, replayTo)
			So(err, ShouldBeNil)
			So(mismatchedMethods(stats), ShouldBeEmpty)
		})
	})

	Convey("Given a bbolt recording of an add reading a started live dependent reserved through "+
		"reserveRunState and added again, with the reservation rewritten as Phase 0's "+
		"updateJobRunStateDurableWithin", t, func() {
		path, rewritten := asPhase0Within(t, boltDependentRecording("reserved through reserveRunState and added again"))
		So(rewritten, ShouldEqual, 1)

		Convey("replayed against a fresh log store, there is no mismatch", func() {
			replayTo, _ := openTestStore(t, ctx)

			stats, err := replayRecordingFolding(ctx, path, replayTo, replayTo)
			So(err, ShouldBeNil)
			So(mismatchedMethods(stats), ShouldBeEmpty)
		})
	})

	Convey("Given a bbolt recording through a store whose add reading a live dependent also fails, "+
		"of that add reading a started live dependent", t, func() {
		path := boltDependentRecording("failing")

		Convey("replayed against such a log store, there is no mismatch", func() {
			replayTo, _ := openTestStore(t, ctx)

			stats, err := replayRecordingFolding(ctx, path, failingDependentsAddStore{store: replayTo}, replayTo)
			So(err, ShouldBeNil)
			So(mismatchedMethods(stats), ShouldBeEmpty)
		})
	})

	Convey("Given a bbolt recording of an add reading a started live dependent, with no error", t, func() {
		path := boltDependentRecording("started")

		Convey("replayed against a log store whose add reading it also fails, that add mismatches", func() {
			replayTo, _ := openTestStore(t, ctx)

			stats, err := replayRecordingFolding(ctx, path, failingDependentsAddStore{store: replayTo}, replayTo)
			So(err, ShouldBeNil)
			So(mismatchedMethods(stats), ShouldResemble, []string{recStoreNewJobsGuarded})
		})
	})
}

// boltDependentRecording returns the path of the committed bbolt recording in
// boltDependentRecordings named name: an add of a job depending on a dep
// group, the write name describes (or, for "flipped", a kick changed ahead
// with no handle, which bbolt did not store; for "failing", none, through a
// store whose add reading a live dependent also fails; for "started", none),
// its start, and then an add of a member of that dep group, which reads the
// started job as a live dependent.
func boltDependentRecording(name string) string {
	return filepath.Join(boltDependentRecordings, strings.NewReplacer(" ", "-", ",", "").Replace(name)+".rec")
}

// asPhase0Within writes a copy of the recording at path with each
// reserveRunState call made the call Phase 0 recorded for a reservation,
// updateJobRunStateDurableWithin, waited for within reserveDurableWait. It
// returns the copy's path and the number of calls it rewrote. No current
// recorder records that call, so this is how a test reaches its replay.
func asPhase0Within(t *testing.T, path string) (string, int) {
	t.Helper()

	calls := recordedCalls(t, path)

	var rewritten int

	for i, call := range calls {
		if call.Method != "reserveRunState" {
			continue
		}

		var args recJob
		So(decodeRecorded(call.Args, &args), ShouldBeNil)

		calls[i].Method = "updateJobRunStateDurableWithin"
		calls[i].Args = encodeRecorded(recWithin{Job: args.Job, Wait: reserveDurableWait()})
		rewritten++
	}

	return writeRecording(t, calls...), rewritten
}

// recordedCalls returns the calls of the recording at path, in order.
func recordedCalls(t *testing.T, path string) []recordedCall {
	t.Helper()

	calls, err := scanRecordedCalls(path)
	So(err, ShouldBeNil)

	return calls
}

// replayRecordingFolding is replayRecording against s, with replayed, the store
// s is or wraps, folded by learnedFold before each probe of learned
// requirements, as spec A5 says a replay must for the log store.
func replayRecordingFolding(ctx context.Context, path string, s, replayed store) (replayStats, error) {
	rp := newReplayer(ctx, s)
	rp.fold = learnedFold(replayed)

	return rp.replayFile(path)
}

// learnedFold returns the fold a replay against s runs before each probe of
// its learned requirements: for the log store, which learns a sample only once
// its folder folds it (spec D1), its foldFlushed; for any other store, such as
// a test's wrapper, nil. It does not seal: sealing at every probe left a big
// recording's replay with thousands of segments, which every history query
// reads.
func learnedFold(s store) func() error {
	if ls, ok := s.(*logStore); ok {
		return ls.foldFlushed
	}

	return nil
}

// undependentStore is a store whose storeNewJobsGuarded answers each live
// dependent with no dependencies: a store that gets wrong the one field of a
// dependent a server reads besides its key.
type undependentStore struct {
	store
}

func (u undependentStore) storeNewJobsGuarded(ctx context.Context, jobs []*Job, ignoreAdded bool,
	guard *rerunGuard) (storedNewJobs, error) {
	stored, err := u.store.storeNewJobsGuarded(ctx, jobs, ignoreAdded, guard)
	for _, job := range stored.dependents.jobs {
		job.Dependencies = nil
	}

	return stored, err
}

// failingDependentsAddStore is a store whose storeNewJobsGuarded, when it
// answers live dependents, also answers errBoom.
type failingDependentsAddStore struct {
	store
}

func (f failingDependentsAddStore) storeNewJobsGuarded(ctx context.Context, jobs []*Job, ignoreAdded bool,
	guard *rerunGuard) (storedNewJobs, error) {
	stored, err := f.store.storeNewJobsGuarded(ctx, jobs, ignoreAdded, guard)
	if len(stored.dependents.jobs) > 0 {
		err = errors.Join(err, errBoom)
	}

	return stored, err
}

// TestStoreReplayQueuedChanges covers replaying job changes (spec A5): a
// recording of two changes queued in the reverse order of their jobs' add
// replays with no mismatch and the changes stored, both as recorded and as a
// bbolt recording held such changes, each queueJobChangeAhead given the handle
// a prepareJobChange returned, which a replay skips.
func TestStoreReplayQueuedChanges(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a log recording of two changes queued in reverse order", t, func() {
		path := filepath.Join(t.TempDir(), "changes.rec")
		first := testDBJob("echo record change 1", "record-change")
		second := testDBJob("echo record change 2", "record-change")

		bury := func(job *Job) { job.State, job.UntilBuried = JobStateBuried, 0 }
		delay := func(job *Job) { job.State, job.UntilBuried = JobStateDelayed, 2 }

		s := openRecordingStoreIn(t, ctx, path)
		_, err := s.storeNewJobsGuarded(ctx, []*Job{first, second}, false, nil)
		So(err, ShouldBeNil)

		s.queueJobChange(ctx, second, delay)
		s.queueJobChange(ctx, first, bury)
		So(s.close(ctx), ShouldBeNil)

		soChangesStored := func(replayTo store) {
			inspector := inspectorOf(replayTo)
			So(inspector.flush(), ShouldBeNil)

			stored := storedLiveJob(t, inspector, first.Key())
			So(stored.State, ShouldEqual, JobStateBuried)
			So(stored.UntilBuried, ShouldEqual, 0)

			stored = storedLiveJob(t, inspector, second.Key())
			So(stored.State, ShouldEqual, JobStateDelayed)
			So(stored.UntilBuried, ShouldEqual, 2)
		}

		Convey("replayed against a fresh store, there is no skip or mismatch and the changes are stored", func() {
			replayTo, _ := openTestStore(t, ctx)

			stats, err := replayRecording(ctx, path, replayTo)
			So(err, ShouldBeNil)
			So(stats.skipped, ShouldEqual, 0)
			So(stats.mismatches, ShouldBeEmpty)
			soChangesStored(replayTo)
		})

		Convey("rewritten as bbolt recorded them, both prepared ahead and then queued with their handles, "+
			"it replays with the 2 prepares skipped, no mismatch, and the changes stored", func() {
			replayTo, _ := openTestStore(t, ctx)

			stats, err := replayRecording(ctx, asChangesAhead(t, path), replayTo)
			So(err, ShouldBeNil)
			So(stats.skipped, ShouldEqual, 2)
			So(stats.mismatches, ShouldBeEmpty)
			soChangesStored(replayTo)
		})
	})
}

// asChangesAhead writes the recording at path as a bbolt store recorded its
// changes, returning the path written: a prepareJobChange answering a handle
// for each queueJobChange, all before the first, each queueJobChange recorded
// as queueJobChangeAhead given its prepare's handle. Calls are renumbered in
// order.
func asChangesAhead(t *testing.T, path string) string {
	t.Helper()

	var calls, prepares []recordedCall

	firstQueue := -1

	for _, call := range recordedCalls(t, path) {
		if call.Method == "queueJobChange" {
			if firstQueue < 0 {
				firstQueue = len(calls)
			}

			var args recChange
			So(decodeRecorded(call.Args, &args), ShouldBeNil)

			prepare := recordedCall{Method: legacyPrepareJobChange, Args: call.Args, Digest: storeDigest(true)}
			prepares = append(prepares, prepare)

			call.Method = legacyQueueJobChange
			args.Ahead = uint64(len(prepares))
			call.Args = encodeRecorded(args)
		}

		calls = append(calls, call)
	}

	So(firstQueue, ShouldBeGreaterThanOrEqualTo, 0)

	calls = slices.Insert(calls, firstQueue, prepares...)

	for i := range calls {
		calls[i].Start, calls[i].End = uint64(2*i+1), uint64(2*i+2)
	}

	return writeRecording(t, calls...)
}

// duringChangeStore is a store whose queueJobChange, having queued the change,
// calls during.
type duringChangeStore struct {
	store

	during func()
}

func (d *duringChangeStore) queueJobChange(ctx context.Context, job *Job, change func(*Job)) {
	d.store.queueJobChange(ctx, job, change)
	d.during()
}

func TestStoreReplayDamagedRecording(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a closed recording of three reads, each answered as a fresh store answers it", t, func() {
		path := filepath.Join(t.TempDir(), "closed.rec")

		rs, err := newRecordingStore(ctx, openStoreIn(ctx, t.TempDir()), path)
		So(err, ShouldBeNil)

		for range 3 {
			_, err = rs.retrieveRepGroups()
			So(err, ShouldBeNil)
		}

		So(rs.close(ctx), ShouldBeNil)

		// the frames of the three calls, then of what ends the recording
		starts := recordingFrameStarts(t, path)
		So(len(starts), ShouldBeGreaterThanOrEqualTo, 3)

		soEnded := func() { So(starts, ShouldHaveLength, 4) }

		info, err := os.Stat(path)
		So(err, ShouldBeNil)

		size := int(info.Size())

		replayed := func() (replayStats, error) {
			replayTo, _ := openTestStore(t, ctx)

			return replayRecording(ctx, path, replayTo)
		}

		rewrite := func(change func(log []byte) []byte) {
			log, errr := os.ReadFile(path)
			So(errr, ShouldBeNil)
			So(log, ShouldHaveLength, size)

			So(os.WriteFile(path, change(log), recordFileMode), ShouldBeNil)
		}

		flipByteOfFrame := func(i int) {
			rewrite(func(log []byte) []byte {
				log[starts[i]+wal.FrameHeader] ^= 0xff

				return log
			})
		}

		soDamagedAt := func(stats replayStats, err error, off int) {
			So(err, ShouldWrap, errRecordingDamaged)
			So(err.Error(), ShouldContainSubstring, path)
			So(err.Error(), ShouldContainSubstring, fmt.Sprintf("offset %d,", off))
			So(stats.calls, ShouldEqual, 0)
		}

		soReplayedCalls := func(stats replayStats, err error, calls int) {
			So(err, ShouldBeNil)
			So(stats.calls, ShouldEqual, calls)
			So(stats.mismatches, ShouldBeEmpty)
		}

		Convey("undamaged, it replays all three calls with no mismatch", func() {
			stats, err := replayed()
			soReplayedCalls(stats, err, 3)
		})

		Convey("with a byte of its first frame flipped, the replay fails naming the recording and offset 0, "+
			"having replayed nothing", func() {
			flipByteOfFrame(0)

			stats, err := replayed()
			soDamagedAt(stats, err, 0)
		})

		Convey("with a byte of its middle frame flipped, the replay fails naming that frame's offset, "+
			"having replayed nothing", func() {
			flipByteOfFrame(1)

			stats, err := replayed()
			soDamagedAt(stats, err, starts[1])
		})

		Convey("with a byte of its last call's frame flipped, the replay fails naming that frame's offset", func() {
			flipByteOfFrame(2)

			stats, err := replayed()
			soDamagedAt(stats, err, starts[2])
		})

		Convey("with its first frame's declared length grown past the file's end, the replay fails naming "+
			"offset 0, having replayed nothing", func() {
			rewrite(func(log []byte) []byte {
				log[2] ^= 0x01

				return log
			})

			stats, err := replayed()
			soDamagedAt(stats, err, 0)
		})

		Convey("with a whole call's frame after its end, the replay fails naming the offset its end was at, "+
			"having replayed nothing", func() {
			rewrite(func(log []byte) []byte {
				return append(log, log[starts[0]:starts[1]]...)
			})

			soEnded()

			stats, err := replayed()
			soDamagedAt(stats, err, starts[3])
		})

		Convey("with a byte after its end, the replay fails naming the offset its end was at", func() {
			rewrite(func(log []byte) []byte {
				return append(log, 0)
			})

			soEnded()

			stats, err := replayed()
			soDamagedAt(stats, err, starts[3])
		})

		Convey("with a failed recording's end between its first and middle calls, the replay fails naming "+
			"the offset of that end", func() {
			rewrite(func(log []byte) []byte {
				return slices.Concat(log[:starts[1]], recordingFailedFrame, log[starts[1]:])
			})

			stats, err := replayed()
			soDamagedAt(stats, err, starts[1])
		})

		// ended as failed, so as close ends a recording that failed: damage
		// before that end is damage, not the failure
		Convey("ended as a failed recording, with bytes that are no frame before that end, the replay fails "+
			"naming their offset", func() {
			rewrite(func(log []byte) []byte {
				return slices.Concat(log[:starts[3]], []byte{0xde, 0xad, 0xbe, 0xef, 1, 2, 3, 4, 5, 6, 7, 8},
					recordingFailedFrame)
			})

			stats, err := replayed()
			soDamagedAt(stats, err, starts[3])
		})

		Convey("ended as a failed recording, with a frame cut short of the length its header declares "+
			"before that end, the replay fails naming that frame's offset", func() {
			rewrite(func(log []byte) []byte {
				whole := wal.AppendFrame(nil, make([]byte, 200))

				return slices.Concat(log[:starts[3]], whole[:wal.FrameHeader+10], recordingFailedFrame)
			})

			stats, err := replayed()
			soDamagedAt(stats, err, starts[3])
		})

		// cut short, a closed recording has lost its end, so it is a recording
		// a crash cut short, and only damage before its torn tail fails it
		Convey("cut short inside what ends it, it replays all three calls with no error", func() {
			So(os.Truncate(path, int64(size-1)), ShouldBeNil)

			stats, err := replayed()
			soReplayedCalls(stats, err, 3)
		})

		Convey("with its last call's frame cut short of the length its header declares, it replays the calls "+
			"before it with no error", func() {
			So(os.Truncate(path, int64(starts[2]+wal.FrameHeader+1)), ShouldBeNil)

			stats, err := replayed()
			soReplayedCalls(stats, err, 2)
		})

		Convey("with its last call's frame cut short of a whole header, it replays the calls before it "+
			"with no error", func() {
			So(os.Truncate(path, int64(starts[2]+wal.FrameHeader-1)), ShouldBeNil)

			stats, err := replayed()
			soReplayedCalls(stats, err, 2)
		})

		Convey("written without what ends it, as a crash or a recording from before close ended one leaves it", func() {
			unended := writeRecording(t, recordedCalls(t, path)...)

			unendedReplayed := func() (replayStats, error) {
				replayTo, _ := openTestStore(t, ctx)

				return replayRecording(ctx, unended, replayTo)
			}

			Convey("it replays all three calls with no error", func() {
				stats, err := unendedReplayed()
				soReplayedCalls(stats, err, 3)
			})

			Convey("with its last frame cut short, it replays the calls before it with no error", func() {
				So(os.Truncate(unended, int64(starts[2]+wal.FrameHeader+1)), ShouldBeNil)

				stats, err := unendedReplayed()
				soReplayedCalls(stats, err, 2)
			})

			Convey("with a byte of its middle frame flipped, the replay still fails naming that frame's offset",
				func() {
					log, errr := os.ReadFile(unended)
					So(errr, ShouldBeNil)

					log[starts[1]+wal.FrameHeader] ^= 0xff
					So(os.WriteFile(unended, log, recordFileMode), ShouldBeNil)

					stats, err := unendedReplayed()
					So(err, ShouldWrap, errRecordingDamaged)
					So(err.Error(), ShouldContainSubstring, fmt.Sprintf("offset %d,", starts[1]))
					So(stats.calls, ShouldEqual, 0)
				})
		})
	})
}

func TestStoreRecordWriteFailure(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a recording store that has recorded a call, whose recording file then fails writes", t, func() {
		path := filepath.Join(t.TempDir(), "failing.rec")

		rs, err := newRecordingStore(ctx, openStoreIn(ctx, t.TempDir()), path)
		So(err, ShouldBeNil)

		_, err = rs.retrieveRepGroups()
		So(err, ShouldBeNil)

		// a read-only descriptor of the recording, whose writes fail as a full
		// or failing disk's would, and whose close succeeds
		So(rs.file.Close(), ShouldBeNil)

		rs.file, err = os.Open(path)
		So(err, ShouldBeNil)

		Convey("the next call stops the recording, logging the write's error once, and close, which does "+
			"not report it again, returns no error", func() {
			capture := captureLogsAtLevel("warn")

			_, err = rs.retrieveRepGroups()
			So(err, ShouldBeNil)

			_, err = rs.retrieveRepGroups()
			So(err, ShouldBeNil)

			So(rs.close(ctx), ShouldBeNil)
			So(strings.Count(capture.String(), "write "+path), ShouldEqual, 1)

			So(recordedMethods(t, path), ShouldResemble, []string{recordRepGroupsMethod})
		})

		Convey("once the next call has stopped the recording, a later call records nothing, even when the "+
			"file would take its write, and close ends the recording as failed, so its replay says so",
			func() {
				_, err = rs.retrieveRepGroups()
				So(err, ShouldBeNil)

				So(rs.file.Close(), ShouldBeNil)

				rs.file, err = os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
				So(err, ShouldBeNil)

				_, err = rs.retrieveRepGroups()
				So(err, ShouldBeNil)

				So(rs.close(ctx), ShouldBeNil)

				calls, errs := scanRecordedCalls(path)
				So(errs, ShouldWrap, errRecordingFailed)
				So(calls, ShouldHaveLength, 1)
				So(calls[0].Method, ShouldEqual, recordRepGroupsMethod)

				replayTo, _ := openTestStore(t, ctx)

				stats, errr := replayRecording(ctx, path, replayTo)
				So(errr, ShouldWrap, errRecordingFailed)
				So(errr.Error(), ShouldContainSubstring, path)
				So(stats.calls, ShouldEqual, 0)
			})
	})

	Convey("Given a recording store that has recorded a call, then failed as a call too big for a wal frame "+
		"fails it", t, func() {
		path := filepath.Join(t.TempDir(), "toobig.rec")

		rs, err := newRecordingStore(ctx, openStoreIn(ctx, t.TempDir()), path)
		So(err, ShouldBeNil)

		_, err = rs.retrieveRepGroups()
		So(err, ShouldBeNil)

		// a call over wal.MaxFrameLen, 1GiB, is too big to make in a test.
		rs.mu.Lock()
		rs.failLocked(fmt.Errorf("%w: a call", errRecordedCallTooBig))
		rs.mu.Unlock()

		_, err = rs.retrieveRepGroups()
		So(err, ShouldBeNil)
		So(rs.close(ctx), ShouldBeNil)

		Convey("its replay fails, saying the recording failed, rather than replay it as one a crash cut short",
			func() {
				replayTo, _ := openTestStore(t, ctx)

				stats, errr := replayRecording(ctx, path, replayTo)
				So(errr, ShouldWrap, errRecordingFailed)
				So(errr.Error(), ShouldContainSubstring, path)
				So(stats.calls, ShouldEqual, 0)
			})
	})

	Convey("Given a recording store with a call in flight when it closes", t, func() {
		path := filepath.Join(t.TempDir(), "closed.rec")

		rs, err := newRecordingStore(ctx, openStoreIn(ctx, t.TempDir()), path)
		So(err, ShouldBeNil)

		inFlight := rs.begin(recordRepGroupsMethod)
		So(rs.close(ctx), ShouldBeNil)

		closed, err := os.ReadFile(path)
		So(err, ShouldBeNil)

		Convey("the call ending after the close writes nothing and logs no failure", func() {
			capture := captureLogsAtLevel("warn")

			rs.end(inFlight, recNone{}, []string(nil), error(nil))

			after, err := os.ReadFile(path)
			So(err, ShouldBeNil)
			So(after, ShouldResemble, closed)
			So(capture.String(), ShouldBeEmpty)
		})
	})
}

// replayedFoldErrors replays the recording at path against a fresh store with
// a fold that fails with errBoom on its failAt'th call (never, for 0). It
// returns the number of folds the replay ran if it then failed with that
// error, or ran them all with no error; -1 otherwise.
func replayedFoldErrors(t *testing.T, ctx context.Context, path string, failAt int) int {
	t.Helper()

	replayTo, _ := openTestStore(t, ctx)

	var folds int

	rp := newReplayer(ctx, replayTo)
	rp.fold = func() error {
		folds++
		if folds == failAt {
			return errBoom
		}

		return nil
	}

	_, err := rp.replayFile(path)
	if (failAt == 0 && err == nil) || (failAt > 0 && errors.Is(err, errBoom)) {
		return folds
	}

	return -1
}

// foldedRunToCompletion is recordRunToCompletion followed by a flush of inner,
// the store s records, so that its learned requirements include job's sample:
// the log store learns a sample only once its folder folds it, which lags the
// archive (spec D1), where bbolt learned it as it archived. A flush is not a
// store call, so it is not recorded.
func foldedRunToCompletion(s, inner store, job *Job, i int) {
	recordRunToCompletion(s, job, i)
	So(inspectorOf(inner).flush(), ShouldBeNil)
}

// flipDepGroups is a depGroupState whose dep groups have members only when
// first asked.
type flipDepGroups struct{ asked int }

func (g *flipDepGroups) hasMembers(string) bool {
	g.asked++

	return g.asked == 1
}

func (g *flipDepGroups) liveCommandVariants(string) []string { return nil }

// TestRecordingDepGroupsFirstAnswer proves a question asked twice of a
// changing depGroupState is recorded with its first answer.
func TestRecordingDepGroupsFirstAnswer(t *testing.T) {
	Convey("A recordingDepGroups asked twice notes the first answer", t, func() {
		g := &recordingDepGroups{groups: &flipDepGroups{}, members: make(map[string]bool),
			variants: make(map[string][]string)}

		So(g.hasMembers("dg"), ShouldBeTrue)
		So(g.hasMembers("dg"), ShouldBeFalse)

		members, _ := g.answers()
		So(members["dg"], ShouldBeTrue)
	})
}

// TestStoreReplay replays the recording named by WR_STORE_REPLAY against a
// fresh store, folding it before each probe of learned requirements as spec A5
// says. It is the A5 gate's runner, and
// skips when WR_STORE_REPLAY is unset.
func TestStoreReplay(t *testing.T) {
	path := os.Getenv(storeReplayEnv)
	if path == "" || runnermode || servermode {
		t.Skipf("%s is not set", storeReplayEnv)
	}

	ctx := context.Background()

	Convey(fmt.Sprintf("The recording at %s replays against a fresh log store with no mismatch", path), t, func() {
		replayTo, _ := openTestStore(t, ctx)

		stats, err := replayRecordingFolding(ctx, path, replayTo, replayTo)
		t.Logf("replayed %d calls, %d skipped, %d mismatches", stats.calls, stats.skipped,
			len(stats.mismatches))
		So(err, ShouldBeNil)
		So(stats.mismatches, ShouldBeEmpty)
	})
}

// recordKickChange is the change recordJobChanges makes.
func recordKickChange(job *Job) {
	job.State = JobStateReady
	job.UntilBuried = 3
}

// dropLastCompleteStore is a store whose retrieveCompleteJobsByKeys drops its
// last result: a store that answers wrongly, which a replay must catch.
type dropLastCompleteStore struct {
	store
}

func (d dropLastCompleteStore) retrieveCompleteJobsByKeys(keys []string) ([]*Job, error) {
	jobs, err := d.store.retrieveCompleteJobsByKeys(keys)
	if len(jobs) > 0 {
		jobs = jobs[:len(jobs)-1]
	}

	return jobs, err
}

func TestStoreRecordReplay(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a scripted workload recorded against a log store", t, func() {
		path := filepath.Join(t.TempDir(), "workload.rec")
		recordWorkloadTo(t, ctx, path)

		methods := recordedMethods(t, path)

		Convey("every store method but close was recorded", func() {
			recorded := make(map[string]bool)
			for _, method := range methods {
				recorded[method] = true
			}

			var missing []string

			for _, name := range storeMethodNames() {
				if name != "close" && !recorded[name] {
					missing = append(missing, name)
				}
			}

			So(missing, ShouldBeEmpty)
			So(recorded[expectJobExitUpdateDone], ShouldBeTrue)
		})

		Convey("replayed against a fresh store, every call replays with no skip or mismatch", func() {
			replayTo, _ := openTestStore(t, ctx)

			stats, err := replayRecordingFolding(ctx, path, replayTo, replayTo)
			So(err, ShouldBeNil)
			So(stats.calls, ShouldEqual, len(methods))
			So(stats.skipped, ShouldEqual, 0)
			So(stats.mismatches, ShouldBeEmpty)
		})

		Convey("replayed against a store whose retrieveCompleteJobsByKeys drops its last result, "+
			"the first mismatch is that call", func() {
			replayTo, _ := openTestStore(t, ctx)

			stats, err := replayRecordingFolding(ctx, path, dropLastCompleteStore{store: replayTo}, replayTo)
			So(err, ShouldBeNil)
			So(stats.mismatches, ShouldNotBeEmpty)
			So(stats.mismatches[0].Method, ShouldEqual, "retrieveCompleteJobsByKeys")
		})

		Convey("replayed against a store asking a dependency question the recording has no answer to, "+
			"the first mismatch is that call", func() {
			replayTo, _ := openTestStore(t, ctx)

			stats, err := replayRecordingFolding(ctx, path, unaskedQuestions()[0].asking(replayTo), replayTo)
			So(err, ShouldBeNil)
			So(stats.mismatches, ShouldNotBeEmpty)
			So(stats.mismatches[0].Method, ShouldEqual, recordResolveMethod)
		})

		Convey("replayed against a store asking any question the recording has no answer to, "+
			"the only mismatch is the call that asked it", func() {
			questions := unaskedQuestions()
			got, want := make([][]string, 0, len(questions)), make([][]string, 0, len(questions))

			for _, question := range questions {
				replayTo, _ := openTestStore(t, ctx)

				stats, err := replayRecordingFolding(ctx, path, question.asking(replayTo), replayTo)
				So(err, ShouldBeNil)

				got = append(got, mismatchedMethods(stats))
				want = append(want, []string{question.method})
			}

			So(got, ShouldResemble, want)
		})

		Convey("replayed against a store whose archiveCompletion reports writing nothing, "+
			"the mismatches are those calls", func() {
			replayTo, _ := openTestStore(t, ctx)

			stats, err := replayRecordingFolding(ctx, path, notWrittenArchiveStore{store: replayTo}, replayTo)
			So(err, ShouldBeNil)
			So(mismatchedMethods(stats), ShouldResemble, []string{"archiveCompletion"})
		})

		Convey("replayed against a store whose add answers its live dependent without its dependencies, "+
			"the mismatch is that call", func() {
			replayTo, _ := openTestStore(t, ctx)

			stats, err := replayRecordingFolding(ctx, path, undependentStore{store: replayTo}, replayTo)
			So(err, ShouldBeNil)
			So(mismatchedMethods(stats), ShouldResemble, []string{recStoreNewJobsGuarded})
		})

		Convey("replayed against a store whose retrieveRepGroups also returns an error, "+
			"the mismatch is that call", func() {
			replayTo, _ := openTestStore(t, ctx)

			stats, err := replayRecordingFolding(ctx, path, boomRepGroupsStore{store: replayTo}, replayTo)
			So(err, ShouldBeNil)
			So(mismatchedMethods(stats), ShouldResemble, []string{recordRepGroupsMethod})
		})

		Convey("replayed against a store giving its unordered results in reverse, there is no mismatch",
			func() {
				replayTo, _ := openTestStore(t, ctx)

				stats, err := replayRecordingFolding(ctx, path, reversingStore{store: replayTo}, replayTo)
				So(err, ShouldBeNil)
				So(stats.mismatches, ShouldBeEmpty)
			})

		Convey("replayed, the replay no longer holds the jobs it saw archived or deleted", func() {
			replayTo, _ := openTestStore(t, ctx)

			rp := newReplayer(ctx, replayTo)
			rp.fold = learnedFold(replayTo)
			stats, err := rp.replayFile(path)
			So(err, ShouldBeNil)
			So(stats.mismatches, ShouldBeEmpty)

			var held []string

			for i := range 50 {
				a := testDBJob(fmt.Sprintf("echo record a %d", i), recordTestRepGroupA).Key()
				b := testDBJob(fmt.Sprintf("echo record b %d", i), recordTestRepGroupB).Key()

				// a[0] and a[1] are named again after they are archived
				if i > 1 && rp.jobs[a] != nil {
					held = append(held, a)
				}

				if i < 10 && rp.jobs[b] != nil {
					held = append(held, b)
				}
			}

			So(held, ShouldBeEmpty)
			So(rp.jobs, ShouldContainKey, testDBJob("echo record b 20", recordTestRepGroupB).Key())
		})

		Convey("with its last call's frame truncated by 3 bytes, as a crash leaves it, it replays every "+
			"complete frame with no error", func() {
			starts := recordingFrameStarts(t, path)
			So(starts, ShouldHaveLength, len(methods)+1)
			So(os.Truncate(path, int64(starts[len(methods)]-3)), ShouldBeNil)

			replayTo, _ := openTestStore(t, ctx)

			stats, err := replayRecordingFolding(ctx, path, replayTo, replayTo)
			So(err, ShouldBeNil)
			So(stats.calls, ShouldEqual, len(methods)-1)
			So(stats.mismatches, ShouldBeEmpty)
		})
	})

	Convey(fmt.Sprintf("Given a log store opened without %s, it is not wrapped", storeRecordEnv),
		t, func() {
			t.Setenv(storeRecordEnv, "")

			s, _ := openTestStore(t, ctx)
			_, recording := s.(*recordingStore)
			So(recording, ShouldBeFalse)
		})

	Convey(fmt.Sprintf("Given %s naming a file that exists, a log store does not open, and is closed so "+
		"that an open without it can take its lock", storeRecordEnv), t, func() {
		path := filepath.Join(t.TempDir(), "exists.rec")
		So(os.WriteFile(path, []byte("kept"), recordFileMode), ShouldBeNil)

		t.Setenv(storeRecordEnv, path)

		dir := t.TempDir()
		cfg := storeConfig{
			dbFile:     filepath.Join(dir, "queue.db"),
			dbBkFile:   filepath.Join(dir, testStoreBackupFile),
			deployment: "development",
		}
		_, _, err := openStore(ctx, cfg)
		So(err, ShouldNotBeNil)

		content, err := os.ReadFile(path)
		So(err, ShouldBeNil)
		So(string(content), ShouldEqual, "kept")

		shortenDBOpenTimeout()
		t.Setenv(storeRecordEnv, "")

		s, _, err := openStore(ctx, cfg)
		So(err, ShouldBeNil)
		So(s.close(ctx), ShouldBeNil)
	})
}

// recordWorkloadTo records recordWorkload against a fresh store to path.
func recordWorkloadTo(t *testing.T, ctx context.Context, path string) {
	t.Helper()

	s := openRecordingStoreIn(t, ctx, path)
	recordWorkload(ctx, s)
	So(s.close(ctx), ShouldBeNil)
}

// openRecordingStoreIn opens a store in a new temporary directory through
// openStore with WR_STORE_RECORD set to path, so that it records every call to
// path. The caller closes it, which ends the recording.
func openRecordingStoreIn(t *testing.T, ctx context.Context, path string) store {
	t.Helper()

	t.Setenv(storeRecordEnv, path)

	s := openStoreIn(ctx, t.TempDir())

	t.Setenv(storeRecordEnv, "")

	return s
}

// recordWorkload makes calls to s covering every store method: it adds 100 jobs
// in 2 calls, reserves, starts and archives 50 of them, deletes 10 and modifies
// 5, reads history every way a server does (status by RepGroup, recent
// completions with a fixed cutoff, by key), kicks a buried job and a job
// replacing another through queueJobChange, makes a guarded add, spends an
// archived-bytes budget and resolves the dependencies of two jobs. s is a
// recordingStore wrapping a store.
func recordWorkload(ctx context.Context, s store) {
	_, _, err := s.recoverIncompleteJobs()
	So(err, ShouldBeNil)
	So(s.upgradedOnOpen(), ShouldBeFalse)

	s.setRecRounding(1, 100)
	s.setReqStatRefreshInterval(time.Minute)

	a, b := make([]*Job, 50), make([]*Job, 50)
	for i := range 50 {
		a[i] = testDBJob(fmt.Sprintf("echo record a %d", i), recordTestRepGroupA)
		b[i] = testDBJob(fmt.Sprintf("echo record b %d", i), recordTestRepGroupB)
	}

	b[30].DepGroups = []string{recordTestDepGroup, recordTestDepGroup2}
	b[31].Dependencies = Dependencies{NewDepGroupDependency(recordTestChildDepGroup)}

	for _, jobs := range [][]*Job{a, b} {
		_, err = s.storeNewJobsGuarded(ctx, jobs, false, nil)
		So(err, ShouldBeNil)
	}

	So(s.storeRepGroupLookups(ctx, b[:2]), ShouldBeNil)

	envKey, err := s.storeEnv([]byte("recorded env"))
	So(err, ShouldBeNil)
	So(string(s.retrieveEnv(ctx, envKey)), ShouldEqual, "recorded env")

	_, _, err = s.storeLimitGroups(map[string]*limiter.GroupData{recordTestLimitGroup: limiter.NewCountGroupData(5)})
	So(err, ShouldBeNil)
	So(s.retrieveLimitGroup(ctx, recordTestLimitGroup).Limit(), ShouldEqual, 5)

	_, err = s.retrieveStoredLimits([]string{recordTestLimitGroup})
	So(err, ShouldBeNil)

	for i, job := range a {
		recordRunToCompletion(s, job, i)
	}

	recordJobExits(ctx, s, b)

	deleted := make([]string, 10)
	for i := range deleted {
		deleted[i] = b[i].Key()
	}

	So(s.deleteLiveJobs(ctx, deleted), ShouldBeNil)

	oldKeys, modified := make([]string, 0, 5), make([]*Job, 0, 5)
	for i, job := range b[10:15] {
		oldKeys = append(oldKeys, job.Key())
		modified = append(modified, testDBJob(fmt.Sprintf("echo record b modified %d", i), recordTestRepGroupB))
	}

	So(s.modifyLiveJobs(ctx, oldKeys, modified), ShouldBeNil)

	recordJobChanges(ctx, s, b)
	recordHistoryReads(ctx, s, a)
	recordGuardedAdd(ctx, s, b[30], b[31])

	// the log store learns a sample only once its folder folds it (spec D1),
	// so without this flush the reads below see however many of a's samples
	// the folder has folded by then, a value a folding replay never notes. A
	// flush is not a store call, so it is not recorded.
	recording, ok := s.(*recordingStore)
	So(ok, ShouldBeTrue)
	So(inspectorOf(recording.s).flush(), ShouldBeNil)
	recordReqGroupCalls(s, a)

	So(s.backup(io.Discard), ShouldBeNil)

	b[24].RerunAfterRun = true
	So(s.storeRunningRerunMarks([]*Job{b[24]}), ShouldBeNil)
	So(s.storeLiveForRerun([]*Job{a[0]}), ShouldBeNil)
}

// recordRunToCompletion reserves, starts and archives job, the i'th of its
// add, at times fixed by i.
func recordRunToCompletion(s store, job *Job, i int) {
	job.State = JobStateReserved
	So(s.updateJobRunStateDurable(job), ShouldBeNil)

	job.State = JobStateRunning
	job.StartTime = recordTestBase.Add(time.Duration(i) * time.Second)
	job.Host = recordTestHost
	So(s.updateJobRunStateDurable(job), ShouldBeNil)

	job.State = JobStateComplete
	job.Exited = true
	job.EndTime = job.StartTime.Add(time.Minute)
	outcome, err := s.archiveCompletion(job.Key(), job)
	So(err, ShouldBeNil)
	So(outcome, ShouldEqual, archiveRemovedLive)
}

// recordJobExits buries b[20] and b[21] with output, durably, and records a
// change and a best-effort exit of others.
func recordJobExits(ctx context.Context, s store, b []*Job) {
	for _, job := range b[20:22] {
		job.State = JobStateBuried
		job.Exited = true
		job.Exitcode = 1
		So(s.updateJobAfterExitDurable(job, []byte("o"), []byte("e"), false), ShouldBeNil)
	}

	stdo, stde := s.retrieveJobStd(ctx, b[20].Key())
	So(string(stdo), ShouldEqual, "o")
	So(string(stde), ShouldEqual, "e")

	done := s.expectJobExitUpdate()
	b[22].State = JobStateBuried
	b[22].Exited = true
	s.updateJobAfterExit(ctx, b[22], []byte("o22"), nil, false)
	done()

	// waits for every expected exit update, so it hangs if done is not called.
	s.retrieveJobStd(ctx, b[22].Key())

	b[23].State = JobStateDelayed
	So(s.updateJobAfterChangeDurable(b[23]), ShouldBeNil)

	b[41].State = JobStateReserved
	reservation, err := s.reserveRunState(b[41])
	So(err, ShouldBeNil)

	durable, err := reservation.WaitWithin(time.Minute)
	So(durable, ShouldBeTrue)
	So(err, ShouldBeNil)
}

// recordGuardedAdd starts dependent, then adds, under a rerun guard, a job
// depending on parent's two dep groups whose own dep group the running
// dependent depends on, archives dependent while the guard is held, which keeps
// it live to run again, then resolves the dependencies of the added job and
// dependent. The add's live dependent is running, so bbolt, which answered it
// as it was added, and the log store, which answers it with its latest state,
// answer it differently.
func recordGuardedAdd(ctx context.Context, s store, parent, dependent *Job) {
	dependent.State = JobStateRunning
	dependent.StartTime = recordTestBase.Add(time.Minute)
	dependent.Host = recordTestHost
	So(s.updateJobRunStateDurable(dependent), ShouldBeNil)

	child := testDBJob("echo record child", recordTestRepGroupChild)
	child.Dependencies = Dependencies{
		NewDepGroupDependency(recordTestDepGroup),
		NewDepGroupDependency(recordTestDepGroup2),
	}
	child.DepGroups = []string{recordTestChildDepGroup}

	live, err := s.checkIfLive(parent.Key())
	So(err, ShouldBeNil)
	So(live, ShouldBeTrue)

	seen, err := s.depGroupEverSeen(recordTestDepGroup)
	So(err, ShouldBeNil)
	So(seen, ShouldBeTrue)

	_, err = s.depGroupsEverSeen([]string{recordTestDepGroup, "record-unseen"})
	So(err, ShouldBeNil)

	guard := s.registerRerunGuard()

	stored, err := s.storeNewJobsGuarded(ctx, []*Job{child}, false, guard)
	So(err, ShouldBeNil)
	So(stored.dependents.jobs, ShouldHaveLength, 1)

	dependent.State = JobStateComplete
	dependent.Exited = true
	dependent.EndTime = recordTestBase.Add(time.Hour)
	outcome, err := s.archiveCompletion(dependent.Key(), dependent)
	So(err, ShouldBeNil)
	So(outcome, ShouldEqual, archiveRemovedLive)

	keptLive, err := s.checkIfLive(dependent.Key())
	So(err, ShouldBeNil)
	So(keptLive, ShouldBeTrue)

	s.releaseRerunGuard(guard)

	groups := newDepGroupMembers()
	groups.add([]string{recordTestDepGroup, recordTestDepGroup2}, parent.Key())

	resolved, err := s.resolveDependencies(ctx, []*Job{child, dependent}, groups)
	So(err, ShouldBeNil)
	So(resolved, ShouldHaveLength, 2)
	So(resolved[0].deps, ShouldHaveLength, 2)
}

// recordReqGroupCalls loads and reads the learned requirements of a's
// ReqGroup.
func recordReqGroupCalls(s store, a []*Job) {
	s.warmReqGroupRecs(a[:2])
	So(s.refreshReqGroupRecs(recordTestReqGroup), ShouldNotBeNil)

	_, cached := s.cachedReqGroupRecs(recordTestReqGroup)
	So(cached, ShouldBeTrue)

	s.refreshReqGroupRecsLater("record-unread-reqgroup")
	s.reqStatChanges()
}

// recordedMethods returns the method of each call in the recording at path, in
// order.
func recordedMethods(t *testing.T, path string) []string {
	t.Helper()

	calls := recordedCalls(t, path)
	methods := make([]string, len(calls))

	for i, call := range calls {
		methods[i] = call.Method
	}

	return methods
}

// storeMethodNames returns the name of every method of the store interface.
func storeMethodNames() []string {
	storeType := reflect.TypeFor[store]()
	names := make([]string, storeType.NumMethod())

	for i := range names {
		names[i] = storeType.Method(i).Name
	}

	return names
}

// recordHistoryReads reads a's archived history every way the store offers.
func recordHistoryReads(ctx context.Context, s store, a []*Job) {
	keys := []string{a[1].Key(), a[2].Key(), a[3].Key()}
	found, err := s.retrieveCompleteJobsByKeys(keys)
	So(err, ShouldBeNil)
	So(found, ShouldHaveLength, 3)

	all, err := s.retrieveCompleteJobsByRepGroup(recordTestRepGroupA)
	So(err, ShouldBeNil)
	So(all, ShouldHaveLength, 50)

	page, err := s.retrieveOldestCompleteJobsByRepGroup(recordTestRepGroupA, completeJobsQuery{
		group: func(facets *archivedJobFacets) (string, bool) { return string(facets.State), true },
		limit: func(string) int { return 10 },
	})
	So(err, ShouldBeNil)
	So(page.jobs, ShouldHaveLength, 10)

	status, err := s.retrieveCompleteJobStatusByRepGroup(recordTestRepGroupA, true)
	So(err, ShouldBeNil)
	So(status.Counts[JobStateComplete], ShouldEqual, 50)

	recent, err := s.retrieveCompleteJobsRecent(recordTestBase.Add(25*time.Second + time.Minute))
	So(err, ShouldBeNil)
	So(len(recent), ShouldBeBetween, 0, 50)

	_, err = s.retrieveLastCompletionTimeByRepGroup([]string{recordTestRepGroupA, recordTestRepGroupB})
	So(err, ShouldBeNil)
	So(s.repGroupHasHistory(recordTestRepGroupA), ShouldBeTrue)

	_, err = s.retrieveRepGroups()
	So(err, ShouldBeNil)

	complete, err := s.checkIfComplete(a[4].Key())
	So(err, ShouldBeNil)
	So(complete, ShouldBeTrue)

	So(s.spendArchivedBytesByRepGroup(recordTestRepGroupA, newArchivedBytesBudget()), ShouldBeNil)

	_ = ctx
}

// askingStore is a store that asks a question before resolving dependencies
// or before reading the oldest complete jobs, through askGroups or askQuery when
// set: a store that asks what the recorded one did not.
type askingStore struct {
	store

	askGroups func(depGroupState)
	askQuery  func(completeJobsQuery)
}

func (a askingStore) resolveDependencies(ctx context.Context, jobs []*Job,
	groups depGroupState) ([]resolvedJob, error) {
	if a.askGroups != nil {
		a.askGroups(groups)
	}

	return a.store.resolveDependencies(ctx, jobs, groups)
}

func (a askingStore) retrieveOldestCompleteJobsByRepGroup(repgroup string,
	query completeJobsQuery) (*completeJobsPage, error) {
	if a.askQuery != nil {
		a.askQuery(query)
	}

	return a.store.retrieveOldestCompleteJobsByRepGroup(repgroup, query)
}

// unaskedQuestion is a store over s asking one question the workload
// recording has no answer to, and the store method that asks it.
type unaskedQuestion struct {
	asking func(s store) askingStore
	method string
}

// unaskedQuestions are an unaskedQuestion for each question a store can ask:
// hasMembers, liveCommandVariants, group and limit.
func unaskedQuestions() []unaskedQuestion {
	return []unaskedQuestion{
		{asking: func(s store) askingStore {
			return askingStore{store: s, askGroups: func(g depGroupState) { g.hasMembers(recordNeverAsked) }}
		}, method: recordResolveMethod},
		{asking: func(s store) askingStore {
			return askingStore{store: s, askGroups: func(g depGroupState) { g.liveCommandVariants(recordNeverAsked) }}
		}, method: recordResolveMethod},
		{asking: func(s store) askingStore {
			return askingStore{store: s, askQuery: func(q completeJobsQuery) {
				q.group(&archivedJobFacets{FailReason: recordNeverAsked})
			}}
		}, method: "retrieveOldestCompleteJobsByRepGroup"},
		{asking: func(s store) askingStore {
			return askingStore{store: s, askQuery: func(q completeJobsQuery) { q.limit(recordNeverAsked) }}
		}, method: "retrieveOldestCompleteJobsByRepGroup"},
	}
}

// notWrittenArchiveStore is a store whose archiveCompletion archives but
// reports that it wrote nothing: a store that answers a write wrongly.
type notWrittenArchiveStore struct {
	store
}

func (n notWrittenArchiveStore) archiveCompletion(key string, job *Job) (archiveOutcome, error) {
	_, err := n.store.archiveCompletion(key, job)

	return archiveNotWritten, err
}

// boomRepGroupsStore is a store whose retrieveRepGroups returns its groups
// with an error: a store that fails where the recorded one did not.
type boomRepGroupsStore struct {
	store
}

func (b boomRepGroupsStore) retrieveRepGroups() ([]string, error) {
	groups, err := b.store.retrieveRepGroups()

	return groups, errors.Join(err, errBoom)
}

// reversingStore is a store returning the results whose order is not part of
// the store's contract in reverse: a store that answers the same in another
// order.
type reversingStore struct {
	store
}

func (r reversingStore) retrieveCompleteJobsByRepGroup(repgroup string) ([]*Job, error) {
	jobs, err := r.store.retrieveCompleteJobsByRepGroup(repgroup)
	slices.Reverse(jobs)

	return jobs, err
}

func (r reversingStore) retrieveRepGroups() ([]string, error) {
	groups, err := r.store.retrieveRepGroups()
	slices.Reverse(groups)

	return groups, err
}

func (r reversingStore) resolveDependencies(ctx context.Context, jobs []*Job,
	groups depGroupState) ([]resolvedJob, error) {
	resolved, err := r.store.resolveDependencies(ctx, jobs, groups)
	slices.Reverse(resolved)

	for _, rj := range resolved {
		slices.Reverse(rj.deps)
	}

	return resolved, err
}

// mismatchedMethods returns the methods of stats' mismatches, sorted, each
// once.
func mismatchedMethods(stats replayStats) []string {
	methods := make([]string, len(stats.mismatches))
	for i, m := range stats.mismatches {
		methods[i] = m.Method
	}

	slices.Sort(methods)

	return slices.Compact(methods)
}

// TestStoreRecordReplayAcrossStores replays a bbolt recording against the log
// store, as the A5 gate replays the Phase 0 recording: the replay skips the
// change-ahead handle calls bbolt recorded, which the log store has no
// counterpart of, and the log store answers an add's running live dependent
// with its latest state where bbolt answered it as it was added, which is not a
// different answer to a server.
func TestStoreRecordReplayAcrossStores(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given the committed scripted workload recorded against a bbolt store", t, func() {
		path := boltWorkloadRecording

		Convey("replayed against a fresh log store, every call replays with no mismatch, skipping only its 5 "+
			"change-ahead handle calls", func() {
			replayTo, _ := openTestStore(t, ctx)

			methods := recordedMethods(t, path)
			handleCalls := map[string]int{}

			for _, method := range methods {
				switch method {
				case legacyPrepareJobChange, legacyMoveJobChangeAhead, legacyDiscardJobChangeAhead:
					handleCalls[method]++
				}
			}

			So(handleCalls, ShouldResemble,
				map[string]int{legacyPrepareJobChange: 3, legacyMoveJobChangeAhead: 1, legacyDiscardJobChangeAhead: 1})

			stats, err := replayRecordingFolding(ctx, path, replayTo, replayTo)
			So(err, ShouldBeNil)
			So(stats.calls, ShouldEqual, len(methods))
			So(stats.skipped, ShouldEqual, 5)
			So(mismatchedMethods(stats), ShouldBeEmpty)
		})
	})
}

// TestStoreRecordRemovedMethodsInput covers spec A5 acceptance test 4: the
// committed bbolt recording of 3 adds, 3 updateJobRunStateDurableWithin calls
// reserving the added jobs, 1 logReserveNotDurable and 1 setBatchTuning, made
// before Phase 1 removed those three methods from store, replays onto each
// kind of store with the two calls that leave nothing to replay skipped, no
// mismatch, and the 3 jobs reserved.
func TestStoreRecordRemovedMethodsInput(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("The committed removed-methods recording holds its calls and replays onto a log store", t, func() {
		So(recordedMethods(t, removedMethodsRecording), ShouldResemble, removedMethodsCalls)

		replayTo, _ := openTestStore(t, ctx)

		stats, err := replayRecording(ctx, removedMethodsRecording, replayTo)
		So(err, ShouldBeNil)
		So(stats.calls, ShouldEqual, len(removedMethodsCalls))
		So(stats.skipped, ShouldEqual, 2)
		So(stats.mismatches, ShouldBeEmpty)

		inspector := inspectorOf(replayTo)
		So(inspector.flush(), ShouldBeNil)

		for i := range 3 {
			job := testDBJob(fmt.Sprintf("echo removed methods %d", i), "removed-methods")
			So(storedLiveJobState(t, inspector, job.Key()), ShouldEqual, JobStateReserved)
		}
	})
}

func TestStoreRecordServe(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey(fmt.Sprintf("Given a manager on a log store serving with %s set", storeRecordEnv),
		t, func() {
			_, serverConfig, addr, standardReqs, clientConnectTime := startDurabilityConfig(t)
			path := filepath.Join(t.TempDir(), "serve.rec")

			t.Setenv(storeRecordEnv, path)

			server, _, token, err := serve(ctx, serverConfig)
			So(err, ShouldBeNil)

			t.Setenv(storeRecordEnv, "")

			stopped := false

			defer func() {
				if !stopped {
					server.Stop(ctx, true)
				}
			}()

			jq, err := Connect(addr, serverConfig.CAFile, serverConfig.CertDomain, token, clientConnectTime)
			So(err, ShouldBeNil)

			defer disconnect(jq)

			recordServedRun(jq, standardReqs)

			server.Stop(ctx, true)

			stopped = true

			Convey("its recording replays against a fresh store with no mismatch", func() {
				methods := recordedMethods(t, path)
				So(methods, ShouldContain, recStoreNewJobsGuarded)
				So(methods, ShouldContain, "archiveCompletion")
				So(methods, ShouldContain, "retrieveCompleteJobsByKeys")

				replayTo, _ := openTestStore(t, ctx)

				stats, err := replayRecordingFolding(ctx, path, replayTo, replayTo)
				So(err, ShouldBeNil)
				So(stats.calls, ShouldEqual, len(methods))
				So(stats.mismatches, ShouldBeEmpty)
			})
		})
}

// recordServedRun adds 3 jobs through jq, runs 2 of them to completion and
// buries the other, then asks for each by key.
func recordServedRun(jq *Client, reqs *jqs.Requirements) {
	jobs := make([]*Job, 3)
	for i := range jobs {
		jobs[i] = &Job{Cmd: fmt.Sprintf("%s record serve %d", restFormTrue, i), Cwd: testCwd,
			RepGroup: "record-serve", ReqGroup: "record-serve", Requirements: reqs}
	}

	inserts, _, err := jq.Add(jobs, os.Environ(), true)
	So(err, ShouldBeNil)
	So(inserts, ShouldEqual, len(jobs))

	for i := range jobs {
		reserved, errr := jq.Reserve(2 * time.Second)
		So(errr, ShouldBeNil)
		So(reserved, ShouldNotBeNil)
		So(jq.Started(reserved, os.Getpid()), ShouldBeNil)

		if i == len(jobs)-1 {
			So(jq.Bury(reserved, &JobEndState{Exited: true, Exitcode: 1, EndTime: time.Now()}, "failed"), ShouldBeNil)

			continue
		}

		So(jq.Archive(reserved, &JobEndState{Exited: true, Exitcode: 0, EndTime: time.Now()}), ShouldBeNil)
	}

	for _, job := range jobs {
		got, errg := jq.GetByEssence(&JobEssence{JobKey: job.Key()}, false, false)
		So(errg, ShouldBeNil)
		So(got, ShouldNotBeNil)
	}
}

// writeRecording writes calls, in the order given, as a recording in a new
// temporary file whose path it returns.
func writeRecording(t *testing.T, calls ...recordedCall) string {
	t.Helper()

	var log []byte
	for _, call := range calls {
		log = wal.AppendFrame(log, encodeRecorded(call))
	}

	path := filepath.Join(t.TempDir(), "written.rec")
	So(os.WriteFile(path, log, recordFileMode), ShouldBeNil)

	return path
}

func TestStoreReplayOverlap(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given storeEnv write calls with their log answer and retrieveRepGroups calls with a "+
		"wrong one", t, func() {
		env := []byte("written env")
		answerFrom, _ := openTestStore(t, ctx)
		envDigest := storeDigest(answerFrom.storeEnv(env))

		write := func(start, end uint64) recordedCall {
			return recordedCall{Start: start, End: end, Method: "storeEnv", Args: encodeRecorded(recEnv{Env: env}),
				Digest: envDigest, Write: true}
		}
		wrongRead := func(start, end uint64) recordedCall {
			return recordedCall{Start: start, End: end, Method: recordRepGroupsMethod,
				Args: encodeRecorded(recNone{}), Digest: [32]byte{1}}
		}
		replayed := func(calls ...recordedCall) []replayMismatch {
			replayTo, _ := openTestStore(t, ctx)

			stats, err := replayRecording(ctx, writeRecording(t, calls...), replayTo)
			So(err, ShouldBeNil)
			So(stats.calls, ShouldEqual, len(calls))

			return stats.mismatches
		}

		Convey("a read inside a write is not a mismatch, but the same read after it is", func() {
			So(replayed(wrongRead(2, 3), write(1, 4), wrongRead(5, 6)), ShouldResemble,
				[]replayMismatch{{Seq: 6, Method: recordRepGroupsMethod}})
		})

		Convey("a read during which a write started is not a mismatch", func() {
			So(replayed(write(2, 3), wrongRead(1, 4)), ShouldBeEmpty)
		})

		Convey("a read after a short write but inside a long write that started before it is not a mismatch",
			func() {
				So(replayed(write(2, 3), wrongRead(5, 6), write(1, 10)), ShouldBeEmpty)
			})

		Convey("a write overlapping no other write is compared like a read", func() {
			wrongWrite := write(1, 2)
			wrongWrite.Digest = [32]byte{1}

			So(replayed(wrongWrite, write(3, 4)), ShouldResemble, []replayMismatch{{Seq: 2, Method: "storeEnv"}})
		})
	})

	Convey("Given a log recording of a wrongly answered read made during a queued job change, "+
		"and of the same read after it", t, func() {
		recorded := filepath.Join(t.TempDir(), "queued.rec")
		job := testDBJob("echo record queued overlap", "record-queued-overlap")
		changing := &duringChangeStore{store: openStoreIn(ctx, t.TempDir())}

		s, err := newRecordingStore(ctx, changing, recorded)
		So(err, ShouldBeNil)

		changing.during = func() {
			_, errr := s.retrieveRepGroups()
			So(errr, ShouldBeNil)
		}

		_, err = s.storeNewJobsGuarded(ctx, []*Job{job}, false, nil)
		So(err, ShouldBeNil)

		s.queueJobChange(ctx, job, func(job *Job) { job.State, job.UntilBuried = JobStateBuried, 0 })

		_, err = s.retrieveRepGroups()
		So(err, ShouldBeNil)
		So(s.close(ctx), ShouldBeNil)

		calls := recordedCalls(t, recorded)
		So(calls, ShouldHaveLength, 4)

		var afterChange uint64

		for i := range calls {
			if calls[i].Method == recordRepGroupsMethod {
				calls[i].Digest = [32]byte{1}
				afterChange = calls[i].End
			}
		}

		Convey("replayed, only the read after the change is a mismatch", func() {
			replayTo, _ := openTestStore(t, ctx)

			stats, err := replayRecording(ctx, writeRecording(t, calls...), replayTo)
			So(err, ShouldBeNil)
			So(stats.calls, ShouldEqual, 4)
			So(stats.mismatches, ShouldResemble,
				[]replayMismatch{{Seq: afterChange, Method: recordRepGroupsMethod}})
		})
	})

	Convey("Given a log recording of a read by key made while an archive of that key had "+
		"written but not returned", t, func() {
		path := filepath.Join(t.TempDir(), "overlap.rec")
		job := testDBJob("echo record overlap", "record-overlap")

		paused := &pausingArchiveStore{store: openStoreIn(ctx, t.TempDir()),
			archived: make(chan struct{}), release: make(chan struct{})}
		s, err := newRecordingStore(ctx, paused, path)
		So(err, ShouldBeNil)

		_, err = s.storeNewJobsGuarded(ctx, []*Job{job}, false, nil)
		So(err, ShouldBeNil)

		job.State = JobStateRunning
		So(s.updateJobRunStateDurable(job), ShouldBeNil)

		job.State, job.Exited, job.EndTime = JobStateComplete, true, recordTestBase

		archiveErr := make(chan error, 1)

		go func() {
			_, erra := s.archiveCompletion(job.Key(), job)
			archiveErr <- erra
		}()

		So(waitFor(paused.archived), ShouldBeTrue)

		found, err := s.retrieveCompleteJobsByKeys([]string{job.Key()})
		So(err, ShouldBeNil)
		So(found, ShouldHaveLength, 1)

		close(paused.release)

		select {
		case err = <-archiveErr:
			So(err, ShouldBeNil)
		case <-time.After(pausingArchiveWait):
			So("archiveCompletion returned", ShouldBeEmpty)
		}

		So(s.close(ctx), ShouldBeNil)

		Convey("replayed, where the read comes before the archive, it is not a mismatch", func() {
			replayTo, _ := openTestStore(t, ctx)

			stats, err := replayRecording(ctx, path, replayTo)
			So(err, ShouldBeNil)
			So(stats.calls, ShouldEqual, 4)
			So(stats.mismatches, ShouldBeEmpty)
		})
	})

	Convey("Given a log recording of a rep group status with buried keys k1 and k2", t, func() {
		path := filepath.Join(t.TempDir(), "buried.rec")

		s, err := newRecordingStore(ctx,
			buriedStatusStore{store: openStoreIn(ctx, t.TempDir()), keys: []string{"k1", "k2"}}, path)
		So(err, ShouldBeNil)

		_, err = s.retrieveCompleteJobStatusByRepGroup("record-buried", true)
		So(err, ShouldBeNil)
		So(s.close(ctx), ShouldBeNil)

		replayedWith := func(keys ...string) []replayMismatch {
			replayTo, _ := openTestStore(t, ctx)

			stats, errr := replayRecording(ctx, path, buriedStatusStore{store: replayTo, keys: keys})
			So(errr, ShouldBeNil)

			return stats.mismatches
		}

		Convey("replayed against a store giving them as k2 and k1, there is no mismatch", func() {
			So(replayedWith("k2", "k1"), ShouldBeEmpty)
		})

		Convey("replayed against a store giving k1 and k3, the status is a mismatch", func() {
			So(replayedWith("k1", "k3"), ShouldResemble,
				[]replayMismatch{{Seq: 2, Method: "retrieveCompleteJobStatusByRepGroup"}})
		})
	})
}

// pausingArchiveStore is a store whose archiveCompletion, having archived,
// closes archived and waits for release to be closed before it returns.
type pausingArchiveStore struct {
	store

	archived, release chan struct{}
}

func (p *pausingArchiveStore) archiveCompletion(key string, job *Job) (archiveOutcome, error) {
	outcome, err := p.store.archiveCompletion(key, job)
	close(p.archived)

	select {
	case <-p.release:
	case <-time.After(pausingArchiveWait):
	}

	return outcome, err
}

// waitFor reports whether ch was closed within pausingArchiveWait.
func waitFor(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	case <-time.After(pausingArchiveWait):
		return false
	}
}

// buriedStatusStore is a store whose retrieveCompleteJobStatusByRepGroup gives
// keys, in that order, as the jobs buried for one reason.
type buriedStatusStore struct {
	store

	keys []string
}

func (b buriedStatusStore) retrieveCompleteJobStatusByRepGroup(repgroup string,
	includeDetails bool) (*RepGroupStatus, error) {
	status, err := b.store.retrieveCompleteJobStatusByRepGroup(repgroup, includeDetails)
	if status != nil {
		status.Buried = map[string][]string{"record-reason": b.keys}
	}

	return status, err
}

func TestStoreReplayLearned(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a log recording that loaded learned requirements once its refresh interval had "+
		"passed", t, func() {
		path := filepath.Join(t.TempDir(), "throttled.rec")
		s := openRecordingStoreIn(t, ctx, path)
		recordLearnedThrottled(ctx, s)
		So(s.close(ctx), ShouldBeNil)

		replayedTo := func(wrap func(store) store) replayStats {
			replayTo, _ := openTestStore(t, ctx)

			stats, err := replayRecordingFolding(ctx, path, wrap(replayTo), replayTo)
			So(err, ShouldBeNil)

			return stats
		}

		Convey("replayed at full speed against a fresh store, there is no mismatch", func() {
			So(replayedTo(func(s store) store { return s }).mismatches, ShouldBeEmpty)
		})

		Convey("replayed against a fresh log store, it folds before each probe without sealing a history "+
			"segment, so the store keeps the segments its own seal policy gives", func() {
			replayTo, dir := openTestLogStore(t, ctx)

			stats, err := replayRecordingFolding(ctx, path, replayTo, replayTo)
			So(err, ShouldBeNil)
			So(stats.mismatches, ShouldBeEmpty)

			sealed, err := histSegmentNumbers(dir)
			So(err, ShouldBeNil)
			So(sealed, ShouldBeEmpty)
		})

		Convey("replayed against a store whose learned requirements are wrong, its reads of them mismatch",
			func() {
				stats := replayedTo(func(s store) store { return wrongLearnedStore{store: s} })
				So(mismatchedMethods(stats), ShouldResemble, []string{recordCachedMethod, recordRefreshMethod})
			})

		Convey("replayed against a store whose learned requirements never change once loaded, its reads of "+
			"them mismatch", func() {
			stats := replayedTo(func(s store) store {
				return &staleLearnedStore{store: s, first: make(map[string]*jqs.Requirements)}
			})
			So(mismatchedMethods(stats), ShouldResemble, []string{recordCachedMethod, recordRefreshMethod})
		})

		Convey("replayed against a store whose cache never reports its learned requirements current, "+
			"cachedReqGroupRecs mismatches", func() {
			stats := replayedTo(func(s store) store { return notCurrentLearnedStore{store: s} })
			So(mismatchedMethods(stats), ShouldResemble, []string{recordCachedMethod})
		})

		Convey("replayed against a store whose cache alone answers wrongly, cachedReqGroupRecs mismatches",
			func() {
				stats := replayedTo(func(s store) store { return wrongCacheOnlyStore{store: s} })
				So(mismatchedMethods(stats), ShouldResemble, []string{recordCachedMethod})
			})

		Convey("replayed against a store whose refreshes alternate between right and wrong answers, its "+
			"refreshReqGroupRecs reads mismatch", func() {
			stats := replayedTo(func(s store) store { return &alternatingLearnedStore{store: s} })
			So(mismatchedMethods(stats), ShouldContain, recordRefreshMethod)
		})

		Convey("replayed against a store whose change stamp never rises, reqStatChanges mismatches", func() {
			stats := replayedTo(func(s store) store { return fixedStampStore{store: s} })
			So(mismatchedMethods(stats), ShouldResemble, []string{"reqStatChanges"})
		})

		Convey("replayed with a fold that fails, whichever fold it is, the replay fails with the fold's error",
			func() {
				folds := replayedFoldErrors(t, ctx, path, 0)
				So(folds, ShouldBeGreaterThan, 1)

				var unreported int

				for n := 1; n <= folds; n++ {
					if replayedFoldErrors(t, ctx, path, n) != n {
						unreported++
					}
				}

				So(unreported, ShouldEqual, 0)
			})
	})

	Convey("Given a bolt recording that read learned requirements between two archives, replayed "+
		"against a log store whose folder is paused", t, func() {
		path := boltLearnedBetweenRecording

		pauseLogFolder()

		replayTo, _ := openTestStore(t, ctx)

		rp := newReplayer(ctx, replayTo)
		rp.fold = learnedFold(replayTo)
		stats, err := rp.replayFile(path)
		So(err, ShouldBeNil)
		So(stats.mismatches, ShouldBeEmpty)

		Convey("the latest learned value it noted after the last archive is the store's", func() {
			So(inspectorOf(replayTo).flush(), ShouldBeNil)
			So(rp.learned.isLatest(learnedTestReqGroup, replayTo.refreshReqGroupRecs(learnedTestReqGroup)),
				ShouldBeTrue)
		})
	})

	Convey("Given a log recording whose ReqGroups were first named by a cache read, a warm and a "+
		"background load", t, func() {
		path := filepath.Join(t.TempDir(), "first.rec")
		recordLearnedFirstReads(t, ctx, path)

		Convey("replayed against a fresh store whose loads are slow, there is no mismatch", func() {
			So(replayedWithSlowLoads(t, ctx, path), ShouldBeEmpty)
		})
	})

	Convey("Given a log recording whose background load of learned requirements read them between "+
		"two archives", t, func() {
		path := filepath.Join(t.TempDir(), "between.rec")
		recordLearnedBetweenWrites(t, ctx, path)

		Convey("replayed against a fresh store whose loads are slow, there is no mismatch", func() {
			So(replayedWithSlowLoads(t, ctx, path), ShouldBeEmpty)
		})
	})
}

// replayedWithSlowLoads replays the recording at path against a fresh store,
// each of whose loads of learned requirements takes learnedTestLoadDelay, and
// returns the mismatches.
func replayedWithSlowLoads(t *testing.T, ctx context.Context, path string) []replayMismatch {
	t.Helper()

	replayTo, _ := openTestStore(t, ctx)

	reqStatLoadHook = func(string) error {
		time.Sleep(learnedTestLoadDelay)

		return nil
	}

	Reset(func() { reqStatLoadHook = nil })

	stats, err := replayRecordingFolding(ctx, path, replayTo, replayTo)
	So(err, ShouldBeNil)

	return stats.mismatches
}

// learnedTestJobs returns a new job in learnedTestReqGroup peaking at each of
// peakRAMs.
func learnedTestJobs(peakRAMs ...int) []*Job {
	jobs := make([]*Job, len(peakRAMs))

	for i, peak := range peakRAMs {
		jobs[i] = testDBJob(fmt.Sprintf("echo record learned %d", i), "record-learned-rg")
		jobs[i].ReqGroup = learnedTestReqGroup
		jobs[i].PeakRAM = peak
	}

	return jobs
}

// recordLearnedThrottled sets a refresh interval of learnedTestInterval,
// archives a job, loads its ReqGroup's learned requirements, waits out the
// interval, archives another job of a higher peak RAM and loads them again,
// then reads them from the cache and reads the change stamp.
func recordLearnedThrottled(ctx context.Context, s store) {
	recording, ok := s.(*recordingStore)
	So(ok, ShouldBeTrue)

	inner := recording.s

	s.setReqStatRefreshInterval(learnedTestInterval)

	jobs := learnedTestJobs(100, 300)
	_, err := s.storeNewJobsGuarded(ctx, jobs, false, nil)
	So(err, ShouldBeNil)

	foldedRunToCompletion(s, inner, jobs[0], 0)
	So(s.refreshReqGroupRecs(learnedTestReqGroup).RAM, ShouldEqual, 100)

	time.Sleep(learnedTestInterval)

	foldedRunToCompletion(s, inner, jobs[1], 1)
	So(s.refreshReqGroupRecs(learnedTestReqGroup).RAM, ShouldEqual, 300)

	rec, current := s.cachedReqGroupRecs(learnedTestReqGroup)
	So(rec.RAM, ShouldEqual, 300)
	So(current, ShouldBeTrue)
	So(s.reqStatChanges(), ShouldEqual, 3)
}

// recordLearnedBetweenWrites records to path, against a store of the given
// kind: an archive and a load of its ReqGroup's learned requirements, a second
// archive, then a background load (refreshReqGroupRecsLater) that reads them
// only after a third archive, and a fourth archive once it has; then a read of
// the cache, which holds the values that held only between the third and
// fourth archives, and of the change stamp.
func recordLearnedBetweenWrites(t *testing.T, ctx context.Context, path string) {
	t.Helper()

	inner := openStoreIn(ctx, t.TempDir())
	s, err := newRecordingStore(ctx, inner, path)
	So(err, ShouldBeNil)

	jobs := learnedTestJobs(100, 300, 500, 700)
	_, err = s.storeNewJobsGuarded(ctx, jobs, false, nil)
	So(err, ShouldBeNil)

	foldedRunToCompletion(s, inner, jobs[0], 0)
	So(s.refreshReqGroupRecs(learnedTestReqGroup).RAM, ShouldEqual, 100)
	foldedRunToCompletion(s, inner, jobs[1], 1)

	loading, release := make(chan struct{}), make(chan struct{})
	reqStatLoadHook = func(string) error {
		close(loading)
		waitFor(release)

		return nil
	}

	Reset(func() { reqStatLoadHook = nil })

	s.refreshReqGroupRecsLater(learnedTestReqGroup)
	So(waitFor(loading), ShouldBeTrue)

	reqStatLoadHook = nil

	foldedRunToCompletion(s, inner, jobs[2], 2)
	close(release)
	So(cacheBecomes(inner, learnedTestReqGroup, func(rec *jqs.Requirements, _ bool) bool {
		return rec != nil && rec.RAM == 500
	}), ShouldBeTrue)

	foldedRunToCompletion(s, inner, jobs[3], 3)

	rec, current := s.cachedReqGroupRecs(learnedTestReqGroup)
	So(rec.RAM, ShouldEqual, 500)
	So(current, ShouldBeFalse)
	So(s.reqStatChanges(), ShouldEqual, 3)
	So(s.close(ctx), ShouldBeNil)
}

// recordLearnedFirstReads records to path, against a fresh store, the first
// naming of three ReqGroups, each with one job archived: the first by a read of
// the cache before any load; the second by a warm, after which a second job is
// archived and the cache read; and the third by a background load, which
// completes before the cache is read.
func recordLearnedFirstReads(t *testing.T, ctx context.Context, path string) {
	t.Helper()

	inner := openStoreIn(ctx, t.TempDir())
	s, err := newRecordingStore(ctx, inner, path)
	So(err, ShouldBeNil)

	jobs := learnedTestJobs(100, 300, 100, 100)
	unloaded, warmed, background := learnedTestReqGroup+"-unloaded", learnedTestReqGroup+"-warmed",
		learnedTestReqGroup+"-background"
	jobs[0].ReqGroup, jobs[1].ReqGroup, jobs[2].ReqGroup, jobs[3].ReqGroup = warmed, warmed, unloaded, background

	_, err = s.storeNewJobsGuarded(ctx, jobs, false, nil)
	So(err, ShouldBeNil)

	foldedRunToCompletion(s, inner, jobs[0], 0)
	foldedRunToCompletion(s, inner, jobs[2], 2)
	foldedRunToCompletion(s, inner, jobs[3], 3)

	rec, current := s.cachedReqGroupRecs(unloaded)
	So(rec, ShouldBeNil)
	So(current, ShouldBeFalse)

	s.warmReqGroupRecs(jobs[1:2])
	foldedRunToCompletion(s, inner, jobs[1], 1)

	rec, current = s.cachedReqGroupRecs(warmed)
	So(rec.RAM, ShouldEqual, 100)
	So(current, ShouldBeFalse)

	s.refreshReqGroupRecsLater(background)

	So(cacheBecomes(inner, background, func(_ *jqs.Requirements, current bool) bool { return current }),
		ShouldBeTrue)

	rec, current = s.cachedReqGroupRecs(background)
	So(rec.RAM, ShouldEqual, 100)
	So(current, ShouldBeTrue)
	So(s.close(ctx), ShouldBeNil)
}

// cacheBecomes reports whether s's cached learned requirements of reqGroup
// became what done accepts within pausingArchiveWait, as a background load
// finishes.
func cacheBecomes(s store, reqGroup string, done func(rec *jqs.Requirements, current bool) bool) bool {
	deadline := time.Now().Add(pausingArchiveWait)

	for time.Now().Before(deadline) {
		if done(s.cachedReqGroupRecs(reqGroup)) {
			return true
		}

		time.Sleep(time.Millisecond)
	}

	return false
}

// wrongLearnedStore is a store whose learned requirements have 1MB more RAM
// than its store's.
type wrongLearnedStore struct {
	store
}

func (w wrongLearnedStore) cachedReqGroupRecs(reqGroup string) (*jqs.Requirements, bool) {
	rec, current := w.store.cachedReqGroupRecs(reqGroup)

	return moreRAM(rec), current
}

func (w wrongLearnedStore) refreshReqGroupRecs(reqGroup string) *jqs.Requirements {
	return moreRAM(w.store.refreshReqGroupRecs(reqGroup))
}

// moreRAM returns a copy of rec with 1MB more RAM; nil for nil.
func moreRAM(rec *jqs.Requirements) *jqs.Requirements {
	if rec == nil {
		return nil
	}

	more := *rec
	more.RAM++

	return &more
}

// wrongCacheOnlyStore is a store whose cachedReqGroupRecs answers with 1MB more
// RAM than its store's, while its refreshReqGroupRecs answers rightly.
type wrongCacheOnlyStore struct {
	store
}

func (w wrongCacheOnlyStore) cachedReqGroupRecs(reqGroup string) (*jqs.Requirements, bool) {
	rec, current := w.store.cachedReqGroupRecs(reqGroup)

	return moreRAM(rec), current
}

// alternatingLearnedStore is a store whose refreshReqGroupRecs answers with 1MB
// more RAM than its store's on every second call, so a refresh can answer with
// a value other than the one the refresh just before it gave.
type alternatingLearnedStore struct {
	store

	calls atomic.Uint64
}

func (a *alternatingLearnedStore) refreshReqGroupRecs(reqGroup string) *jqs.Requirements {
	rec := a.store.refreshReqGroupRecs(reqGroup)
	if a.calls.Add(1)%2 == 0 {
		return moreRAM(rec)
	}

	return rec
}

// staleLearnedStore is a store whose learned requirements of a ReqGroup, once
// its store has given any, stay those first ones, as from a cache that new
// samples never invalidate.
type staleLearnedStore struct {
	store

	first map[string]*jqs.Requirements
}

func (s *staleLearnedStore) cachedReqGroupRecs(reqGroup string) (*jqs.Requirements, bool) {
	rec, current := s.store.cachedReqGroupRecs(reqGroup)

	return s.stale(reqGroup, rec), current
}

func (s *staleLearnedStore) refreshReqGroupRecs(reqGroup string) *jqs.Requirements {
	return s.stale(reqGroup, s.store.refreshReqGroupRecs(reqGroup))
}

// stale returns the first non-nil rec given for reqGroup, rec if none was.
func (s *staleLearnedStore) stale(reqGroup string, rec *jqs.Requirements) *jqs.Requirements {
	if first := s.first[reqGroup]; first != nil {
		return first
	}

	s.first[reqGroup] = rec

	return rec
}

// notCurrentLearnedStore is a store whose cachedReqGroupRecs never reports its
// learned requirements current.
type notCurrentLearnedStore struct {
	store
}

func (n notCurrentLearnedStore) cachedReqGroupRecs(reqGroup string) (*jqs.Requirements, bool) {
	rec, _ := n.store.cachedReqGroupRecs(reqGroup)

	return rec, false
}

// fixedStampStore is a store whose learned-requirements change stamp stays at
// its starting value of 1.
type fixedStampStore struct {
	store
}

func (fixedStampStore) reqStatChanges() uint32 {
	return 1
}
