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

// This file is the replay half of the store record/replay harness (spec A5):
// replayRecording replays a recording against another store, reporting where
// the answers differ.

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/VertebrateResequencing/wr/jobqueue/wal"
	"github.com/VertebrateResequencing/wr/limiter"
	"github.com/gofrs/uuid/v5"
	"github.com/ugorji/go/codec"
)

// The recorded method names of the change-ahead seam's calls, which only a
// bbolt recording holds. replay skips the handle calls and replays
// legacyQueueJobChange as queueJobChange.
const (
	legacyPrepareJobChange      = "prepareJobChange"
	legacyMoveJobChangeAhead    = "moveJobChangeAhead"
	legacyDiscardJobChangeAhead = "discardJobChangeAhead"
	legacyQueueJobChange        = "queueJobChangeAhead"
)

// errRecordingDamaged is the error of a replay of a recording damaged other
// than by the torn last frame a crash may leave (see recording.scan).
var errRecordingDamaged = errors.New("store recording is damaged")

// errRecordingFailed is the error of a replay of a recording that failed while
// it was made, which a recordingStore's close ends with recordingFailedFrame:
// it misses every call from the one whose recording failed on, so its replay
// fails before replaying any call (see recording.scan).
var errRecordingFailed = errors.New("store recording failed while it was made (its manager logged why), " +
	"so it misses the calls from then on")

// skippedReplays are the removed methods whose recorded calls have nothing
// left to replay: logReserveNotDurable and setBatchTuning, removed in Phase 1,
// and the change-ahead handle calls, removed with the change-ahead seam once
// the log store, which prepares no handle, was the only store. replay counts
// each in skipped.
//
//nolint:gochecknoglobals // a constant set
var skippedReplays = map[string]bool{
	"logReserveNotDurable":      true,
	"setBatchTuning":            true,
	legacyPrepareJobChange:      true,
	legacyMoveJobChangeAhead:    true,
	legacyDiscardJobChangeAhead: true,
}

// facetsKeyTimes is how many fields a facetsKey starts with, its times,
// before its class's.
const facetsKeyTimes = 2

// replayFunc replays one recorded call from its Binc arguments, returning the
// digest of its results.
type replayFunc func(rp *replayer, args []byte) ([32]byte, error)

// storeReplays replay each recorded method.
//
//nolint:gochecknoglobals // a constant table
var storeReplays = map[string]replayFunc{
	"depGroupEverSeen": replayWith(func(rp *replayer, a *recKey) [32]byte {
		return storeDigest(rp.s.depGroupEverSeen(a.Key))
	}),
	"depGroupsEverSeen": replayWith(func(rp *replayer, a *recKeys) [32]byte {
		return storeDigest(rp.s.depGroupsEverSeen(a.Keys))
	}),
	"checkIfLive": replayWith(func(rp *replayer, a *recKey) [32]byte {
		return storeDigest(rp.s.checkIfLive(a.Key))
	}),
	"recoverIncompleteJobs": replayWith(func(rp *replayer, _ *recNone) [32]byte {
		return storeDigest(rp.s.recoverIncompleteJobs())
	}),
	"resolveDependencies": replayWith(func(rp *replayer, a *recResolve) [32]byte {
		groups := replayedDepGroups{rp: rp, members: a.HasMembers, variants: a.Variants}

		return storeDigest(rp.s.resolveDependencies(rp.ctx, rp.jobList(a.Jobs), groups))
	}),
	"backup": replayWith(func(rp *replayer, _ *recNone) [32]byte {
		return storeDigest(rp.s.backup(io.Discard))
	}),
	"upgradedOnOpen": replayWith(func(rp *replayer, _ *recNone) [32]byte {
		return storeDigest(rp.s.upgradedOnOpen())
	}),
	"storeNewJobsGuarded": replayWith(func(rp *replayer, a *recNewJobs) [32]byte {
		guard := rp.guards[a.Guard]
		if guard != nil && a.GuardKnown {
			guard.setDependents(a.GuardKeys, a.GuardMember)
		}

		jobs := rp.jobList(a.Jobs)
		stored, err := rp.s.storeNewJobsGuarded(rp.ctx, jobs, a.IgnoreAdded, guard)
		digest := storeDigest(stored, err)

		// acceptDependentsAsStored reads the live records noted before this
		// add, which noteAdded replaces for the add's own jobs, so it comes
		// first. The other order could only make a false mismatch.
		rp.acceptDependentsAsStored(stored, err, digest)
		rp.noteAdded(a.Jobs, jobs, stored.jobsToQueue)

		return digest
	}),
	"registerRerunGuard": replayWith(func(rp *replayer, _ *recNone) [32]byte {
		guard := rp.s.registerRerunGuard()
		rp.guards[rp.call.Start] = guard

		return storeDigest(guard)
	}),
	"releaseRerunGuard": replayWith(func(rp *replayer, a *recHandle) [32]byte {
		rp.s.releaseRerunGuard(rp.guards[a.ID])
		delete(rp.guards, a.ID)

		return storeDigest()
	}),
	"storeEnv": replayWith(func(rp *replayer, a *recEnv) [32]byte {
		return storeDigest(rp.s.storeEnv(a.Env))
	}),
	"storeLimitGroups": replayWith(func(rp *replayer, a *recLimits) [32]byte {
		groups := make(map[string]*limiter.GroupData, len(a.Limits))
		for name, limit := range a.Limits {
			groups[name] = replayedLimit(name, limit)
		}

		return storeDigest(rp.s.storeLimitGroups(groups))
	}),
	"storeRepGroupLookups": replayWith(func(rp *replayer, a *recJobs) [32]byte {
		return storeDigest(rp.s.storeRepGroupLookups(rp.ctx, rp.jobList(a.Jobs)))
	}),
	"checkIfComplete": replayWith(func(rp *replayer, a *recKey) [32]byte {
		return storeDigest(rp.s.checkIfComplete(a.Key))
	}),
	"updateJobRunStateDurable": replayWith(func(rp *replayer, a *recJob) [32]byte {
		job := rp.job(a.Job)
		rp.noteRunState(job)

		return storeDigest(rp.s.updateJobRunStateDurable(job))
	}),
	"reserveRunState": replayWith(func(rp *replayer, a *recJob) [32]byte {
		job := rp.job(a.Job)
		rp.noteRunState(job)

		return storeDigest(rp.reserve(job, reserveDurableWait()))
	}),
	// removed in Phase 1: a reservation, waited for as the recording waited,
	// whose answer is not compared, since reserveRunState does not wait.
	"updateJobRunStateDurableWithin": replayWith(func(rp *replayer, a *recWithin) [32]byte {
		rp.accept = func([32]byte) bool { return true }
		job := rp.job(a.Job)
		rp.noteRunState(job)

		return storeDigest(rp.reserve(job, a.Wait))
	}),
	"updateJobAfterChangeDurable": replayWith(func(rp *replayer, a *recJob) [32]byte {
		job := rp.job(a.Job)
		rp.noteLive(job, a.Job)

		return storeDigest(rp.s.updateJobAfterChangeDurable(job))
	}),
	"updateJobAfterExit": replayWith(func(rp *replayer, a *recExit) [32]byte {
		job := rp.job(a.Job)
		rp.noteLive(job, a.Job)
		rp.s.updateJobAfterExit(rp.ctx, job, a.Stdo, a.Stde, a.Force)

		return storeDigest()
	}),
	"updateJobAfterExitDurable": replayWith(func(rp *replayer, a *recExit) [32]byte {
		job := rp.job(a.Job)
		rp.noteLive(job, a.Job)

		return storeDigest(rp.s.updateJobAfterExitDurable(job, a.Stdo, a.Stde, a.Force))
	}),
	"expectJobExitUpdate": replayWith(func(rp *replayer, _ *recNone) [32]byte {
		done := rp.s.expectJobExitUpdate()
		rp.exitDones[rp.call.Start] = done

		return storeDigest(done)
	}),
	expectJobExitUpdateDone: replayWith(func(rp *replayer, a *recHandle) [32]byte {
		if done := rp.exitDones[a.ID]; done != nil {
			done()
		}

		delete(rp.exitDones, a.ID)

		return storeDigest()
	}),
	"archiveCompletion": replayWith(func(rp *replayer, a *recArchive) [32]byte {
		job := rp.job(a.Job)

		outcome, err := rp.s.archiveCompletion(a.Key, job)
		switch outcome {
		case archiveRemovedLive:
			rp.forget(a.Key)
		case archiveKeptLive:
			rp.noteRerunLive(job, a.Job)
		case archiveNotWritten, archiveAlreadyWritten:
		}

		return storeDigest(outcome, err)
	}),
	"queueJobChange":     replayWith(replayQueueJobChange),
	legacyQueueJobChange: replayWith(replayQueueJobChange),
	"deleteLiveJobs": replayWith(func(rp *replayer, a *recKeys) [32]byte {
		err := rp.s.deleteLiveJobs(rp.ctx, a.Keys)
		rp.forget(a.Keys...)

		return storeDigest(err)
	}),
	"modifyLiveJobs": replayWith(func(rp *replayer, a *recModify) [32]byte {
		jobs := rp.jobList(a.Jobs)
		err := rp.s.modifyLiveJobs(rp.ctx, a.OldKeys, jobs)

		rp.forgetLive(a.OldKeys...)

		for i, job := range jobs {
			rp.noteLive(job, a.Jobs[i])
		}

		return storeDigest(err)
	}),
	"storeLiveForRerun": replayWith(func(rp *replayer, a *recJobs) [32]byte {
		jobs := rp.jobList(a.Jobs)
		for i, job := range jobs {
			rp.noteRerunLive(job, a.Jobs[i])
		}

		return storeDigest(rp.s.storeLiveForRerun(jobs))
	}),
	"storeRunningRerunMarks": replayWith(func(rp *replayer, a *recJobs) [32]byte {
		jobs := rp.jobList(a.Jobs)
		for i, job := range jobs {
			if job.rerunAfterRun() {
				rp.noteLive(job, a.Jobs[i])
			}
		}

		return storeDigest(rp.s.storeRunningRerunMarks(jobs))
	}),
	"retrieveCompleteJobsByKeys": replayWith(func(rp *replayer, a *recKeys) [32]byte {
		return storeDigest(rp.s.retrieveCompleteJobsByKeys(a.Keys))
	}),
	"retrieveCompleteJobsByRepGroup": replayWith(func(rp *replayer, a *recKey) [32]byte {
		return storeDigest(rp.s.retrieveCompleteJobsByRepGroup(a.Key))
	}),
	"retrieveOldestCompleteJobsByRepGroup": replayWith(func(rp *replayer, a *recOldest) [32]byte {
		return storeDigest(rp.s.retrieveOldestCompleteJobsByRepGroup(a.RepGroup, rp.replayedJobsQuery(a)))
	}),
	"retrieveCompleteJobStatusByRepGroup": replayWith(func(rp *replayer, a *recStatus) [32]byte {
		return storeDigest(rp.s.retrieveCompleteJobStatusByRepGroup(a.RepGroup, a.Details))
	}),
	"retrieveCompleteJobsRecent": replayWith(func(rp *replayer, a *recCutoff) [32]byte {
		return storeDigest(rp.s.retrieveCompleteJobsRecent(a.Cutoff))
	}),
	"retrieveLastCompletionTimeByRepGroup": replayWith(func(rp *replayer, a *recKeys) [32]byte {
		return storeDigest(rp.s.retrieveLastCompletionTimeByRepGroup(a.Keys))
	}),
	"repGroupHasHistory": replayWith(func(rp *replayer, a *recKey) [32]byte {
		return storeDigest(rp.s.repGroupHasHistory(a.Key))
	}),
	"retrieveRepGroups": replayWith(func(rp *replayer, _ *recNone) [32]byte {
		return storeDigest(rp.s.retrieveRepGroups())
	}),
	"spendArchivedBytesByRepGroup": replayWith(func(rp *replayer, a *recSpend) [32]byte {
		var budget *archivedBytesBudget
		if a.Budget {
			budget = &archivedBytesBudget{remaining: a.Remaining}
		}

		return storeDigest(rp.s.spendArchivedBytesByRepGroup(a.RepGroup, budget) != nil)
	}),
	"retrieveJobStd": replayWith(func(rp *replayer, a *recKey) [32]byte {
		return storeDigest(rp.s.retrieveJobStd(rp.ctx, a.Key))
	}),
	"retrieveEnv": replayWith(func(rp *replayer, a *recKey) [32]byte {
		return storeDigest(rp.s.retrieveEnv(rp.ctx, a.Key))
	}),
	"retrieveLimitGroup": replayWith(func(rp *replayer, a *recKey) [32]byte {
		return storeDigest(rp.s.retrieveLimitGroup(rp.ctx, a.Key))
	}),
	"retrieveStoredLimits": replayWith(func(rp *replayer, a *recKeys) [32]byte {
		return storeDigest(rp.s.retrieveStoredLimits(a.Keys))
	}),
	"cachedReqGroupRecs":  replayWith(replayCachedReqGroupRecs),
	"refreshReqGroupRecs": replayWith(replayRefreshReqGroupRecs),
	"refreshReqGroupRecsLater": replayWith(func(rp *replayer, a *recKey) [32]byte {
		rp.probeLearned(a.Key)
		rp.s.refreshReqGroupRecsLater(a.Key)

		return storeDigest()
	}),
	"warmReqGroupRecs": replayWith(func(rp *replayer, a *recJobs) [32]byte {
		jobs := rp.jobList(a.Jobs)
		for _, job := range jobs {
			rp.probeLearned(job.ReqGroup)
		}

		rp.s.warmReqGroupRecs(jobs)

		return storeDigest()
	}),
	"reqStatChanges": replayWith(replayReqStatChanges),
	"setReqStatRefreshInterval": replayWith(func(rp *replayer, _ *recDuration) [32]byte {
		rp.s.setReqStatRefreshInterval(0) // see probeLearned

		return storeDigest()
	}),
	"setRecRounding": replayWith(func(rp *replayer, a *recRounding) [32]byte {
		rp.s.setRecRounding(a.Sec, a.MB)

		return storeDigest()
	}),
}

// recordingEnding is how a recording ends: with recordingEndFrame,
// recordingFailedFrame, or neither.
type recordingEnding int

const (
	recordingUnended recordingEnding = iota
	recordingEndedWhole
	recordingEndedFailed
)

// replayedLimit is the GroupData recordedLimit recorded as limit for the named
// group.
func replayedLimit(name string, limit int64) *limiter.GroupData {
	if limit == recordedLimitFromName {
		_, gd := limiter.NameToGroupData(name)

		return gd
	}

	return limiter.NewCountGroupData(limit)
}

// replayMismatch is a replayed call whose result differed from the recording's,
// by its End.
type replayMismatch struct {
	Seq    uint64
	Method string
}

// replayStats is what replayRecording did: calls replayed (skipped included),
// calls skipped, and the calls whose results differed from the recording's.
type replayStats struct {
	calls, skipped int
	mismatches     []replayMismatch
}

// replayRecording replays the recording at path against s, serially in the
// recorded End order, and reports a mismatch for each call whose result digest
// differs from the recorded one, unless the call overlapped a write call in
// the recording, which may legitimately have changed its answer. A recording
// close ended must be whole; one it did not, as a crash leaves, may end in a
// torn last frame, which ends it without error. A recording close ended as
// failed fails the replay, before any call is replayed, with
// errRecordingFailed naming path; other damage does too, with
// errRecordingDamaged naming path and the offset of the damage (see
// recording.scan). Handles are passed as the ones s returned for the calls
// that returned them; ctx is passed to every call that takes one.
func replayRecording(ctx context.Context, path string, s store) (replayStats, error) {
	return newReplayer(ctx, s).replayFile(path)
}

// writeSpans are the [Start, End] intervals of a recording's write calls,
// sorted by Start, with the greatest End of each prefix.
type writeSpans struct {
	starts  []uint64
	maxEnds []uint64
}

// recordedWriteSpans scans a recording for its write calls' intervals, failing
// as recording.scan does if it is damaged.
func recordedWriteSpans(recorded recording) (writeSpans, error) {
	var spans []recordedSpan

	err := recorded.scan(func(rec []byte) error {
		var span recordedSpan
		if err := decodeRecorded(rec, &span); err != nil {
			return err
		}

		if span.Write {
			spans = append(spans, span)
		}

		return nil
	})
	if err != nil {
		return writeSpans{}, err
	}

	slices.SortFunc(spans, func(a, b recordedSpan) int { return cmp.Compare(a.Start, b.Start) })

	w := writeSpans{starts: make([]uint64, len(spans)), maxEnds: make([]uint64, len(spans))}

	var maxEnd uint64

	for i, span := range spans {
		maxEnd = max(maxEnd, span.End)
		w.starts[i], w.maxEnds[i] = span.Start, maxEnd
	}

	return w, nil
}

// overlaps reports whether a write call other than c ran at any time during c.
// Starts are unique, so such a write either started before c and ended after
// c's Start, or started inside c.
func (w writeSpans) overlaps(c *recordedCall) bool {
	before, _ := slices.BinarySearch(w.starts, c.Start)
	if before > 0 && w.maxEnds[before-1] > c.Start {
		return true
	}

	inside, _ := slices.BinarySearch(w.starts, c.End)
	inside -= before

	if c.Write {
		inside-- // c itself
	}

	return inside > 0
}

// recording is a recording file of size bytes, opened from path.
type recording struct {
	file *os.File
	path string
	size int64
}

// scan calls fn with each recorded call's encoding in the recording, in order,
// until fn returns an error, which it returns. A recording a recordingStore
// closed ends with recordingEndFrame, which is not a call, and must scan
// exactly to it; or, if the recording failed, with recordingFailedFrame, so
// scans exactly to that and then fails with errRecordingFailed. One with
// neither, as a crash, a recording made before close ended one, or a failed
// recording whose file took no more writes leaves, may end in a torn last
// frame (see wal.TornTail), which ends it without error. Any other damage,
// which wal.Scan takes for the end of the log, and either end record anywhere
// but the file's end, fail it with errRecordingDamaged naming the recording
// and the offset of the damage, so that a damaged recording is never replayed
// as a whole one.
func (r recording) scan(fn func(rec []byte) error) error {
	callsEnd, ending, err := r.callsEnd()
	if err != nil {
		return err
	}

	end, err := wal.Scan(io.NewSectionReader(r.file, 0, callsEnd), func(ref wal.Ref, rec []byte) error {
		if bytes.Equal(rec, recordingEnd) || bytes.Equal(rec, recordingFailed) {
			return r.damagedAt(int64(ref.Off)) //nolint:gosec // an offset in a file of int64 size
		}

		return fn(rec)
	})
	if err != nil {
		return err
	}

	return r.scanEnded(end, callsEnd, ending)
}

// scanEnded returns scan's error for a scan of a recording that ends as
// ending, its recorded calls at callsEnd, that stopped at end.
func (r recording) scanEnded(end, callsEnd int64, ending recordingEnding) error {
	switch {
	case end == callsEnd && ending == recordingEndedFailed:
		return fmt.Errorf("%w: %s", errRecordingFailed, r.path)
	case end == callsEnd:
		return nil
	case ending != recordingUnended:
		return r.damagedAt(end)
	}

	return r.damagedUnlessTorn(end)
}

// callsEnd returns the offset its recorded calls end at, and how the
// recording ends: with recordingEndFrame or recordingFailedFrame following
// them, or neither.
func (r recording) callsEnd() (int64, recordingEnding, error) {
	tail := make([]byte, min(r.size, int64(max(len(recordingEndFrame), len(recordingFailedFrame)))))
	if _, err := r.file.ReadAt(tail, r.size-int64(len(tail))); err != nil {
		return 0, recordingUnended, fmt.Errorf("could not read the end of store recording %s: %w", r.path, err)
	}

	switch {
	case bytes.HasSuffix(tail, recordingEndFrame):
		return r.size - int64(len(recordingEndFrame)), recordingEndedWhole, nil
	case bytes.HasSuffix(tail, recordingFailedFrame):
		return r.size - int64(len(recordingFailedFrame)), recordingEndedFailed, nil
	}

	return r.size, recordingUnended, nil
}

// damagedUnlessTorn returns nil if the bytes from end, where a scan of the
// recording stopped, are a torn last frame (see wal.TornTail), and otherwise
// errRecordingDamaged at end.
func (r recording) damagedUnlessTorn(end int64) error {
	torn, err := wal.TornTail(r.file, end, r.size)
	if err != nil || torn {
		return err
	}

	return r.damagedAt(end)
}

// damagedAt returns errRecordingDamaged naming the recording and off, the
// offset of the damage.
func (r recording) damagedAt(off int64) error {
	return fmt.Errorf("%w: %s at offset %d, before its end at %d", errRecordingDamaged, r.path, off, r.size)
}

// replayer replays one recording's calls against s, keeping the state a server
// keeps between calls: one *Job per key until it is archived or deleted, whose
// persisted fields each call sets to the recorded ones, and the handles s
// returned, by the recorded id of the call that returned them.
type replayer struct {
	ctx    context.Context //nolint:containedctx // the replay's own, passed to each call
	s      store
	jobs   map[string]*Job
	guards map[uint64]*rerunGuard

	// stored is, by key, the recorded encoding of the job bbolt's live record
	// held, as the replay notes it at each write that rewrites that record
	// (see noteLive): what bbolt answered the job as when an add reads it as a
	// live dependent (see acceptDependentsAsStored). runStateOver holds the
	// keys of those whose run state bbolt had written since. The notes follow
	// the recording's call order, not bbolt's commits, and are not complete
	// (spec A5): a missing or wrong note can only add a mismatch.
	stored       map[string][]byte
	runStateOver map[string]bool

	exitDones map[uint64]func()
	lastEnd   uint64

	// learned is what the replay has seen of s's learned requirements.
	learned *learnedReplay

	// fold, if set, runs before each probe of s's learned requirements, so
	// that s has taken up every sample it has written: the log store learns
	// only when its folder folds (spec A5). A test sets it to the replayed
	// store's storeInspector flush.
	fold func() error

	// call is the call being replayed, and unrecorded is set when it asked a
	// question the recording has no answer to, which makes it a mismatch.
	// accept, if set, says whether the call's recorded digest is an answer it
	// accepts, in place of comparing it with the replayed one.
	call       *recordedCall
	unrecorded bool
	accept     func(recorded [32]byte) bool
	err        error
}

// newReplayer returns a replayer for s.
func newReplayer(ctx context.Context, s store) *replayer {
	return &replayer{
		ctx:          ctx,
		s:            s,
		jobs:         make(map[string]*Job),
		stored:       make(map[string][]byte),
		runStateOver: make(map[string]bool),
		guards:       make(map[uint64]*rerunGuard),
		exitDones:    make(map[uint64]func()),
		learned:      newLearnedReplay(),
	}
}

// replayFile replays the recording at path, as replayRecording.
func (rp *replayer) replayFile(path string) (replayStats, error) {
	var stats replayStats

	file, err := os.Open(path) //nolint:gosec // the developer names the recording to replay
	if err != nil {
		return stats, err
	}

	defer file.Close()

	info, err := file.Stat()
	if err != nil {
		return stats, err
	}

	recorded := recording{file: file, path: path, size: info.Size()}

	writes, err := recordedWriteSpans(recorded)
	if err != nil {
		return stats, err
	}

	err = recorded.scan(func(rec []byte) error {
		var call recordedCall
		if errd := decodeRecorded(rec, &call); errd != nil {
			return fmt.Errorf("could not decode recorded call after End %d: %w", rp.lastEnd, errd)
		}

		return rp.replay(&call, writes, &stats)
	})

	return stats, err
}

// decodeRecorded decodes encoded, made by encodeRecorded, into v.
func decodeRecorded(encoded []byte, v any) error {
	return codec.NewDecoderBytes(encoded, recordHandle).Decode(v)
}

// replay replays call, counting it in stats.
func (rp *replayer) replay(call *recordedCall, writes writeSpans, stats *replayStats) error {
	replayFn, ok := storeReplays[call.Method]
	if !ok && !skippedReplays[call.Method] {
		return fmt.Errorf("%w: %q", errUnknownRecordedMethod, call.Method)
	}

	stats.calls++

	if !ok {
		stats.skipped++

		return nil
	}

	digest, err := rp.replayed(call, replayFn)
	if err != nil {
		return fmt.Errorf("could not replay %s (End %d): %w", call.Method, call.End, err)
	}

	if rp.mismatched(digest, writes) {
		stats.mismatches = append(stats.mismatches, replayMismatch{Seq: call.End, Method: call.Method})
	}

	return nil
}

// replayed replays call with replayFn, returning the digest of its results
// and any error replaying it met. After a write it probes every learned
// requirement the replay has seen, since a write may add a sample that changes
// them.
func (rp *replayer) replayed(call *recordedCall, replayFn replayFunc) ([32]byte, error) {
	rp.call, rp.unrecorded, rp.accept, rp.err = call, false, nil, nil
	rp.lastEnd = call.End

	digest, err := replayFn(rp, call.Args)
	if err == nil {
		err = rp.err
	}

	if err == nil && call.Write {
		err = rp.probeAllLearned()
	}

	return digest, err
}

// mismatched reports whether the call being replayed, which gave the given
// digest, is a mismatch: its recorded answer is not the replayed one (or one
// the call's accept accepts), or it asked a question the recording has no
// answer to; and it did not overlap a write in the recording.
func (rp *replayer) mismatched(digest [32]byte, writes writeSpans) bool {
	same := digest == rp.call.Digest
	if rp.accept != nil {
		same = rp.accept(rp.call.Digest)
	}

	return (!same || rp.unrecorded) && !writes.overlaps(rp.call)
}

// decodedJob decodes a recorded job afresh; nil for nil.
func (rp *replayer) decodedJob(encoded []byte) *Job {
	if encoded == nil {
		return nil
	}

	job := &Job{}
	if err := decodeRecorded(encoded, job); err != nil {
		rp.err = err
	}

	return job
}

// forget drops the replay's jobs for keys, which have left the live queue, so
// that a long recording's jobs are not all held at once. A later call naming
// one of them gets it decoded afresh.
func (rp *replayer) forget(keys ...string) {
	for _, key := range keys {
		delete(rp.jobs, key)
	}

	rp.forgetLive(keys...)
}

// forgetLive drops what the replay noted of bbolt's live records of keys,
// which bbolt no longer held.
func (rp *replayer) forgetLive(keys ...string) {
	for _, key := range keys {
		delete(rp.stored, key)
		delete(rp.runStateOver, key)
	}
}

// sharedJob returns the replay's job for decoded's key, decoded itself if it
// has none yet. If set, the shared job's persisted fields are set to decoded's.
func (rp *replayer) sharedJob(decoded *Job, set bool) *Job {
	if decoded == nil {
		return nil
	}

	key := decoded.Key()

	job, ok := rp.jobs[key]
	if !ok {
		rp.jobs[key] = decoded

		return decoded
	}

	if set {
		job.Lock()
		setPersistedFields(job, decoded)
		job.Unlock()
	}

	return job
}

// setPersistedFields sets dst's persisted fields, its exported ones, which a
// Binc encoding of it holds, to src's. The caller holds dst's write lock.
func setPersistedFields(dst, src *Job) {
	d, s := reflect.ValueOf(dst).Elem(), reflect.ValueOf(src).Elem()
	t := d.Type()

	for i := range t.NumField() {
		if field := t.Field(i); field.IsExported() && !field.Anonymous {
			d.Field(i).Set(s.Field(i))
		}
	}
}

// noteLive notes encoded, the recorded encoding of job, as what bbolt's live
// record of job's key held after a write the replay is replaying: an add or a
// modify that stores job, a full change (updateJobAfterChangeDurable, or
// queueJobChangeAhead with the handle bbolt prepared), an exit
// (updateJobAfterExit, updateJobAfterExitDurable) or a running job's mark to
// run again (storeRunningRerunMarks). bbolt wrote the last of a job's full
// changes and exits to arrive, and the replay notes them in the recording's
// order.
func (rp *replayer) noteLive(job *Job, encoded []byte) {
	key := job.Key()
	rp.stored[key] = encoded
	delete(rp.runStateOver, key)
}

// noteRerunLive is noteLive of the live record bbolt put back for job,
// recorded as encoded, to run again, at storeLiveForRerun or an archive that
// keeps job live: job without its RerunAfterRun mark or its ReservedBy.
func (rp *replayer) noteRerunLive(job *Job, encoded []byte) {
	rerun := rp.decodedJob(encoded)
	rerun.RerunAfterRun = false
	rerun.ReservedBy = uuid.UUID{}

	rp.noteLive(job, encodeRecorded(rerun))
}

// noteRunState notes that bbolt wrote job's run state, apart from its live
// record, if the replay has noted that record.
func (rp *replayer) noteRunState(job *Job) {
	if key := job.Key(); rp.stored[key] != nil {
		rp.runStateOver[key] = true
	}
}

// noteAdded is noteLive of each of an add's own jobs, recorded as encoded, that
// bbolt stored in its live bucket: each in queued, the add's jobsToQueue, but
// not one whose live record bbolt kept (see liveRecordKept). A complete
// dependent the add puts back in jobsToQueue to run again is not one of its own
// jobs, so it goes unnoted.
func (rp *replayer) noteAdded(encoded [][]byte, jobs, queued []*Job) {
	keys := make(map[string]bool, len(queued))
	for _, job := range queued {
		keys[job.Key()] = true
	}

	for i, job := range jobs {
		if key := job.Key(); keys[key] && !rp.liveRecordKept(key) {
			rp.noteLive(job, encoded[i])
		}
	}
}

// liveRecordKept reports whether bbolt kept its live record of key when an
// add stored the job again: the replay noted that record, and bbolt had since
// written the job's run state, or the record is of a job handed out.
func (rp *replayer) liveRecordKept(key string) bool {
	existing, ok := rp.stored[key]
	if !ok {
		return false
	}

	return rp.runStateOver[key] || liveRecordHandedOut(rp.decodedJob(existing))
}

// acceptDependentsAsStored accepts, for an add whose results, with the given
// digest, include live dependents, the recorded answer with each dependent as
// the replay noted bbolt's live record of it (see noteLive) but with the
// replayed dependent's Dependencies, as well as the replayed answer. A server
// reads only a dependent's key and Dependencies (updateLiveDependents), and
// bbolt answered a dependent as its live record held it, without the run state
// it kept apart, where the log store answers it with its latest state (spec
// A5). If the replay noted no live record for a dependent, it accepts only the
// replayed answer.
func (rp *replayer) acceptDependentsAsStored(stored storedNewJobs, err error, digest [32]byte) {
	dependents := stored.dependents.jobs
	if len(dependents) == 0 {
		return
	}

	asStored := make([]*Job, len(dependents))

	for i, dependent := range dependents {
		encoded, ok := rp.stored[dependent.Key()]
		if !ok {
			return
		}

		asStored[i] = rp.decodedJob(encoded)

		dependent.RLock()
		asStored[i].Dependencies = dependent.Dependencies
		dependent.RUnlock()
	}

	stored.dependents.jobs = asStored
	alternative := storeDigest(stored, err)

	rp.accept = func(recorded [32]byte) bool { return recorded == digest || recorded == alternative }
}

// job is the replay's job for a recorded job, set as recorded.
func (rp *replayer) job(encoded []byte) *Job {
	return rp.sharedJob(rp.decodedJob(encoded), true)
}

// jobList is job of each of the recorded jobs.
func (rp *replayer) jobList(encoded [][]byte) []*Job {
	jobs := make([]*Job, len(encoded))
	for i, e := range encoded {
		jobs[i] = rp.job(e)
	}

	return jobs
}

// change returns the replay's job for a job recorded as a change func left
// it, unchanged, and a change func that sets its persisted fields to the
// recorded ones.
func (rp *replayer) change(encoded []byte) (*Job, func(*Job)) {
	changed := rp.decodedJob(encoded)

	return rp.sharedJob(changed, false), func(job *Job) {
		if job != changed {
			setPersistedFields(job, changed)
		}
	}
}

// replayedJobsQuery is a completeJobsQuery answering from a recording, noting a
// question it has no answer to.
func (rp *replayer) replayedJobsQuery(a *recOldest) completeJobsQuery {
	return completeJobsQuery{
		group: func(facets *archivedJobFacets) (string, bool) {
			answer, ok := a.Groups[facetsKey(facets)]
			if !ok {
				answer, ok = classAnswer(a, facets)
			}

			if !ok {
				rp.unrecorded = true
			}

			return answer.Group, answer.OK
		},
		limit: func(group string) int {
			limit, ok := a.Limits[group]
			if !ok {
				rp.unrecorded = true
			}

			return limit
		},
	}
}

// facetsKey identifies facets by value, times as UTC instants, so that the
// same archived job's facets give the same key from any store.
func facetsKey(facets *archivedJobFacets) string {
	return fmt.Sprintf("%s|%s|%s|%d|%q|%t", facets.StartTime.UTC().Format(time.RFC3339Nano),
		facets.EndTime.UTC().Format(time.RFC3339Nano), facets.State, facets.Exitcode, facets.FailReason, facets.Lost)
}

// classAnswer returns the recorded answer of a's group func for an archived
// job of facets' class, ignoring times: a store asks the group of each class
// once, with facets holding no times (see historyRead.selectOldest), while a
// recording made against the bbolt store asked it of each job, with its times.
// Every group func a server gives depends on a job's class alone (see
// Server.archivedJobGrouper), so each answer of a class is the same.
func classAnswer(a *recOldest, facets *archivedJobFacets) (recGroupAnswer, bool) {
	want := facetsClassKey(facetsKey(facets))

	for key, answer := range a.Groups {
		if facetsClassKey(key) == want {
			return answer, true
		}
	}

	return recGroupAnswer{}, false
}

// reserve reserves job in the store being replayed against, as a server does,
// waiting at most wait for the reservation to be durable, and returns
// reserveRunState's error.
func (rp *replayer) reserve(job *Job, wait time.Duration) error {
	commit, err := rp.s.reserveRunState(job)
	if err == nil {
		_, _ = commit.WaitWithin(wait) //nolint:errcheck // the recording has reserveRunState's answer only
	}

	return err
}

// replayQueueJobChange replays a queueJobChange, or a bbolt recording's
// queueJobChangeAhead, whose change-ahead handle, if any, it ignores: the log
// store makes every change afresh.
func replayQueueJobChange(rp *replayer, a *recChange) [32]byte {
	job, change := rp.change(a.Job)
	rp.s.queueJobChange(rp.ctx, job, change)

	// bbolt wrote the change only with the handle it prepared
	if a.Ahead != 0 {
		rp.noteLive(job, a.Job)
	}

	return storeDigest()
}

// replayWith returns a replayFunc that decodes the arguments into an A and
// replays with fn.
func replayWith[A any](fn func(rp *replayer, a *A) [32]byte) replayFunc {
	return func(rp *replayer, args []byte) ([32]byte, error) {
		a := new(A)
		if err := decodeRecorded(args, a); err != nil {
			return [32]byte{}, err
		}

		return fn(rp, a), nil
	}
}

// recordedSpan is the part of a recordedCall that says when it ran.
type recordedSpan struct {
	Start, End uint64
	Write      bool
}

// replayedDepGroups is a depGroupState answering from a recording, noting a
// question it has no answer to.
type replayedDepGroups struct {
	rp       *replayer
	members  map[string]bool
	variants map[string][]string
}

func (g replayedDepGroups) hasMembers(depGroup string) bool {
	has, ok := g.members[depGroup]
	if !ok {
		g.rp.unrecorded = true
	}

	return has
}

func (g replayedDepGroups) liveCommandVariants(commandKey string) []string {
	variants, ok := g.variants[commandKey]
	if !ok {
		g.rp.unrecorded = true
	}

	return variants
}

// facetsClassKey returns the part of key, a facetsKey, after its times.
func facetsClassKey(key string) string {
	parts := strings.SplitN(key, "|", facetsKeyTimes+1)

	return parts[len(parts)-1]
}
