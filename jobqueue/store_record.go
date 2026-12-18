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

// This file is the record half of the store record/replay harness (spec A5):
// recordingStore records every call made across a store.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/VertebrateResequencing/wr/clog"
	"github.com/VertebrateResequencing/wr/jobqueue/scheduler"
	"github.com/VertebrateResequencing/wr/jobqueue/wal"
	"github.com/VertebrateResequencing/wr/limiter"
	"github.com/ugorji/go/codec"
)

const (
	// storeRecordEnv names the env var that, when set at openStore, records the
	// store's calls to the file it names, which must not already exist.
	storeRecordEnv = "WR_STORE_RECORD"

	// expectJobExitUpdateDone is the recorded method name of a call of the func
	// expectJobExitUpdate returned.
	expectJobExitUpdateDone = "expectJobExitUpdate.done"

	// recordedLimitFromName is how a recorded limit group stands for a valid
	// group that is not a count, such as a time-based one, whose GroupData
	// comes from its name.
	recordedLimitFromName = int64(-2)

	// recordFileMode is the permissions of a new recording file.
	recordFileMode = 0o600
)

var (
	errRecordedCallTooBig    = errors.New("recorded store call is too big for a wal frame")
	errUnknownRecordedMethod = errors.New("recording has an unknown store method")
)

// recordingEnd is the record of the frame, recordingEndFrame, that a
// recordingStore's close ends its recording with: the Binc string below, where
// every recorded call is a Binc map (an encoded recordedCall), so no call's
// frame is ever it. It is not a call: replay never gives it as one.
var recordingEnd = encodeRecorded("wr store recording end") //nolint:gochecknoglobals // a constant record

// recordingEndFrame is recordingEnd as the frame that ends a recording.
var recordingEndFrame = wal.AppendFrame(nil, recordingEnd) //nolint:gochecknoglobals // a constant frame

// recordingFailed is the record of the frame, recordingFailedFrame, that a
// recordingStore's close ends a failed recording with in place of
// recordingEndFrame, so that its replay says it is incomplete rather than
// take it for one a crash cut short. Like recordingEnd, it is not a call.
var recordingFailed = encodeRecorded("wr store recording failed") //nolint:gochecknoglobals // a constant record

// recordingFailedFrame is recordingFailed as the frame that ends a failed
// recording.
var recordingFailedFrame = wal.AppendFrame(nil, recordingFailed) //nolint:gochecknoglobals // a constant frame

// recordHandle encodes recorded arguments and, being canonical (maps sorted by
// key), the results storeDigest hashes.
var recordHandle = newRecordHandle() //nolint:gochecknoglobals // a shared, read-only codec handle

// recordedWrites are the store methods whose calls change what a store holds.
// replayRecording compares the result of a call only if no other call to one of
// these ran at the same time, since a concurrent write may legitimately change
// it.
var recordedWrites = map[string]bool{ //nolint:gochecknoglobals // a constant set
	"recoverIncompleteJobs":       true,
	"storeNewJobsGuarded":         true,
	"storeEnv":                    true,
	"storeLimitGroups":            true,
	"storeRepGroupLookups":        true,
	"updateJobRunStateDurable":    true,
	"reserveRunState":             true,
	"updateJobAfterChangeDurable": true,
	"updateJobAfterExit":          true,
	"updateJobAfterExitDurable":   true,
	"archiveCompletion":           true,
	"queueJobChange":              true,
	"deleteLiveJobs":              true,
	"modifyLiveJobs":              true,
	"storeLiveForRerun":           true,
	"storeRunningRerunMarks":      true,
}

var _ store = (*recordingStore)(nil)

// newRecordHandle returns a canonical Binc handle.
func newRecordHandle() *codec.BincHandle {
	h := new(codec.BincHandle)
	h.Canonical = true

	return h
}

// recordedCall is one store call in a recording, one per wal frame, in End
// order.
type recordedCall struct {
	Start, End uint64 // global call sequence at entry and at return
	Method     string
	Args       []byte // Binc of the method's rec* argument struct
	Digest     [32]byte
	Nanos      int64
	Write      bool
}

// The rec* types are the recorded arguments of the store methods, by shape.
type (
	recNone   struct{}
	recKey    struct{ Key string }
	recKeys   struct{ Keys []string }
	recJob    struct{ Job []byte }
	recJobs   struct{ Jobs [][]byte }
	recHandle struct{ ID uint64 }
	recWithin struct {
		Job  []byte
		Wait time.Duration
	}
	recExit struct {
		Job, Stdo, Stde []byte
		Force           bool
	}
	recArchive struct {
		Key string
		Job []byte
	}
	recNewJobs struct {
		Jobs        [][]byte
		IgnoreAdded bool
		Guard       uint64
		GuardKnown  bool
		GuardKeys   []string
		GuardMember []byte
	}
	recEnv    struct{ Env []byte }
	recLimits struct{ Limits map[string]int64 }
	// recChange's Ahead is only ever set in a bbolt recording: the id of the
	// call that prepared the change-ahead handle bbolt wrote the change with.
	recChange struct {
		Job   []byte
		Ahead uint64
	}
	recModify struct {
		OldKeys []string
		Jobs    [][]byte
	}
	recStatus struct {
		RepGroup string
		Details  bool
	}
	recCutoff struct{ Cutoff time.Time }
	recSpend  struct {
		RepGroup  string
		Remaining int
		Budget    bool
	}
	recOldest struct {
		RepGroup string
		Groups   map[string]recGroupAnswer
		Limits   map[string]int
	}
	recGroupAnswer struct {
		Group string
		OK    bool
	}
	recResolve struct {
		Jobs       [][]byte
		HasMembers map[string]bool
		Variants   map[string][]string
	}
	recDuration struct{ D time.Duration }
	recRounding struct{ Sec, MB int }
)

// pendingCall is a call recordingStore has seen enter.
type pendingCall struct {
	start  uint64
	began  time.Time
	method string
}

// recordingDepGroups is a depGroupState that notes each question asked of it
// and the first answer it gave.
type recordingDepGroups struct {
	groups depGroupState

	mu       sync.Mutex
	members  map[string]bool
	variants map[string][]string
}

func (g *recordingDepGroups) hasMembers(depGroup string) bool {
	has := g.groups.hasMembers(depGroup)

	g.mu.Lock()
	defer g.mu.Unlock()

	if _, asked := g.members[depGroup]; !asked {
		g.members[depGroup] = has
	}

	return has
}

func (g *recordingDepGroups) liveCommandVariants(commandKey string) []string {
	variants := g.groups.liveCommandVariants(commandKey)

	g.mu.Lock()
	defer g.mu.Unlock()

	if _, asked := g.variants[commandKey]; !asked {
		g.variants[commandKey] = slices.Clone(variants)
	}

	return variants
}

// answers returns the answers noted so far.
func (g *recordingDepGroups) answers() (map[string]bool, map[string][]string) {
	g.mu.Lock()
	defer g.mu.Unlock()

	return g.members, g.variants
}

// recordingJobsQuery wraps a completeJobsQuery, noting each question asked of
// its funcs and the first answer given.
type recordingJobsQuery struct {
	query completeJobsQuery

	mu     sync.Mutex
	groups map[string]recGroupAnswer
	limits map[string]int
}

// completeJobsQuery returns the noting query to give the store.
func (q *recordingJobsQuery) completeJobsQuery() completeJobsQuery {
	return completeJobsQuery{group: q.group, limit: q.limit}
}

func (q *recordingJobsQuery) group(facets *archivedJobFacets) (string, bool) {
	group, ok := q.query.group(facets)
	key := facetsKey(facets)

	q.mu.Lock()
	defer q.mu.Unlock()

	if _, asked := q.groups[key]; !asked {
		q.groups[key] = recGroupAnswer{Group: group, OK: ok}
	}

	return group, ok
}

func (q *recordingJobsQuery) limit(group string) int {
	limit := q.query.limit(group)

	q.mu.Lock()
	defer q.mu.Unlock()

	if _, asked := q.limits[group]; !asked {
		q.limits[group] = limit
	}

	return limit
}

// answers returns the answers noted so far.
func (q *recordingJobsQuery) answers() (map[string]recGroupAnswer, map[string]int) {
	q.mu.Lock()
	defer q.mu.Unlock()

	return q.groups, q.limits
}

// recordingStore is a store that records each call made to the store it wraps
// (spec A5), written at return as one wal frame holding a Binc recordedCall.
// ctx is never recorded. A handle a call returns (a *rerunGuard,
// expectJobExitUpdate's func) is recorded by the Start of that call, so that a
// replay can pass the handle its own store returned.
//
// close is not recorded: it ends the recording, with recordingEndFrame (or
// recordingFailedFrame, if the recording failed), and the store a recording
// is replayed against belongs to the replay's caller.
type recordingStore struct {
	s   store
	ctx context.Context //nolint:containedctx // only for logging a recording failure
	seq atomic.Uint64

	mu     sync.Mutex
	file   *os.File
	frame  []byte
	err    error
	closed bool

	handlesMu sync.Mutex
	guards    map[*rerunGuard]uint64
}

// newRecordingStore returns a recordingStore wrapping s that records to a new
// file at path.
func newRecordingStore(ctx context.Context, s store, path string) (*recordingStore, error) {
	//nolint:gosec // the developer names the recording file
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, recordFileMode)
	if err != nil {
		return nil, fmt.Errorf("could not create the store recording: %w", err)
	}

	return &recordingStore{
		s:      s,
		ctx:    ctx,
		file:   file,
		guards: make(map[*rerunGuard]uint64),
	}, nil
}

// begin notes a call entering.
func (r *recordingStore) begin(method string) pendingCall {
	return pendingCall{start: r.seq.Add(1), began: time.Now(), method: method}
}

// end records call c, which has returned, with its arguments and results.
func (r *recordingStore) end(c pendingCall, args any, results ...any) {
	call := recordedCall{
		Start:  c.start,
		Method: c.method,
		Args:   encodeRecorded(args),
		Digest: storeDigest(results...),
		Nanos:  time.Since(c.began).Nanoseconds(),
		Write:  recordedWrites[c.method],
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	// End is taken with mu held, so the recording's frames are in End order.
	call.End = r.seq.Add(1)

	if r.closed || r.err != nil {
		return
	}

	encoded := encodeRecorded(call)
	if len(encoded) > wal.MaxFrameLen {
		r.failLocked(fmt.Errorf("%w: %s of %d bytes", errRecordedCallTooBig, call.Method, len(encoded)))

		return
	}

	r.frame = wal.AppendFrame(r.frame[:0], encoded)

	if _, err := r.file.Write(r.frame); err != nil {
		r.failLocked(err)
	}
}

// encodeRecorded Binc-encodes v with recordHandle. Everything recorded is plain
// data that encodes without error, so a failure is a bug in this file.
func encodeRecorded(v any) []byte {
	var encoded []byte

	if err := codec.NewEncoderBytes(&encoded, recordHandle).Encode(v); err != nil {
		panic(fmt.Sprintf("store recording could not encode %T: %v", v, err))
	}

	return encoded
}

// failLocked stops the recording, which is incomplete from here on, logging why;
// close does not report it again. mu must be held.
func (r *recordingStore) failLocked(err error) {
	r.err = err
	clog.Error(r.ctx, "store recording failed; the recording is incomplete", "err", err)
}

// close closes the wrapped store, then the recording, ending it with
// recordingEndFrame so that a replay can tell it whole, or, if the recording
// failed, with recordingFailedFrame so that a replay says it is incomplete. It
// does not return a failure failLocked has logged already, nor a failure to
// write recordingFailedFrame, which a recording that failed for its file's
// writes is likely to have, so a store whose recording failed earlier still
// closes cleanly.
func (r *recordingStore) close(ctx context.Context) error {
	err := r.s.close(ctx)

	r.mu.Lock()
	defer r.mu.Unlock()

	if r.closed {
		return err
	}

	r.closed = true

	var errw error
	if r.err == nil {
		_, errw = r.file.Write(recordingEndFrame)
	} else {
		_, _ = r.file.Write(recordingFailedFrame) //nolint:errcheck // see above
	}

	return errors.Join(err, errw, r.file.Close())
}

func (r *recordingStore) depGroupEverSeen(depGroup string) (bool, error) {
	c := r.begin("depGroupEverSeen")
	seen, err := r.s.depGroupEverSeen(depGroup)
	r.end(c, recKey{Key: depGroup}, seen, err)

	return seen, err
}

func (r *recordingStore) depGroupsEverSeen(depGroups []string) (map[string]bool, error) {
	c := r.begin("depGroupsEverSeen")
	seen, err := r.s.depGroupsEverSeen(depGroups)
	r.end(c, recKeys{Keys: depGroups}, seen, err)

	return seen, err
}

func (r *recordingStore) checkIfLive(jobKey string) (bool, error) {
	c := r.begin("checkIfLive")
	live, err := r.s.checkIfLive(jobKey)
	r.end(c, recKey{Key: jobKey}, live, err)

	return live, err
}

func (r *recordingStore) recoverIncompleteJobs() ([]*Job, runStateRecovery, error) {
	c := r.begin("recoverIncompleteJobs")
	jobs, rsr, err := r.s.recoverIncompleteJobs()
	r.end(c, recNone{}, jobs, rsr, err)

	return jobs, rsr, err
}

// resolveDependencies records each question the store asks groups, and its
// answer, so that a replay can give the same answers.
func (r *recordingStore) resolveDependencies(ctx context.Context, jobs []*Job,
	groups depGroupState) ([]resolvedJob, error) {
	c := r.begin("resolveDependencies")
	args := recResolve{Jobs: recordJobs(jobs)}
	asked := &recordingDepGroups{groups: groups, members: make(map[string]bool),
		variants: make(map[string][]string)}

	resolved, err := r.s.resolveDependencies(ctx, jobs, asked)

	args.HasMembers, args.Variants = asked.answers()
	r.end(c, args, resolved, err)

	return resolved, err
}

// recordJobs is recordJob of each of jobs.
func recordJobs(jobs []*Job) [][]byte {
	encoded := make([][]byte, len(jobs))
	for i, job := range jobs {
		encoded[i] = recordJob(job)
	}

	return encoded
}

func (r *recordingStore) backup(w io.Writer) error {
	c := r.begin("backup")
	err := r.s.backup(w)
	r.end(c, recNone{}, err)

	return err
}

func (r *recordingStore) upgradedOnOpen() bool {
	c := r.begin("upgradedOnOpen")
	upgraded := r.s.upgradedOnOpen()
	r.end(c, recNone{}, upgraded)

	return upgraded
}

// storeNewJobsGuarded records guard by id, with the dependents set on it at
// entry, which a replay sets on its own guard.
func (r *recordingStore) storeNewJobsGuarded(ctx context.Context, jobs []*Job, ignoreAdded bool,
	guard *rerunGuard) (storedNewJobs, error) {
	c := r.begin("storeNewJobsGuarded")
	args := recNewJobs{Jobs: recordJobs(jobs), IgnoreAdded: ignoreAdded}

	if guard != nil {
		args.Guard = handleID(r, r.guards, guard)
		args.GuardKeys, args.GuardMember, args.GuardKnown = guard.dependentsSet()
	}

	stored, err := r.s.storeNewJobsGuarded(ctx, jobs, ignoreAdded, guard)
	r.end(c, args, stored, err)

	return stored, err
}

// handleID returns the recorded id of the handle h, 0 if it has none.
func handleID[H comparable](r *recordingStore, ids map[H]uint64, h H) uint64 {
	r.handlesMu.Lock()
	defer r.handlesMu.Unlock()

	return ids[h]
}

func (r *recordingStore) registerRerunGuard() *rerunGuard {
	c := r.begin("registerRerunGuard")
	guard := r.s.registerRerunGuard()
	setHandleID(r, r.guards, guard, c.start)
	r.end(c, recNone{}, guard)

	return guard
}

func (r *recordingStore) releaseRerunGuard(g *rerunGuard) {
	c := r.begin("releaseRerunGuard")
	id := takeHandleID(r, r.guards, g)
	r.s.releaseRerunGuard(g)
	r.end(c, recHandle{ID: id})
}

// takeHandleID is handleID for a handle the call uses up.
func takeHandleID[H comparable](r *recordingStore, ids map[H]uint64, h H) uint64 {
	r.handlesMu.Lock()
	defer r.handlesMu.Unlock()

	id := ids[h]
	delete(ids, h)

	return id
}

func (r *recordingStore) storeEnv(env []byte) (string, error) {
	c := r.begin("storeEnv")
	key, err := r.s.storeEnv(env)
	r.end(c, recEnv{Env: env}, key, err)

	return key, err
}

func (r *recordingStore) storeLimitGroups(groups map[string]*limiter.GroupData) ([]string, []string, error) {
	c := r.begin("storeLimitGroups")
	args := recLimits{Limits: make(map[string]int64, len(groups))}

	for name, gd := range groups {
		args.Limits[name] = recordedLimit(gd)
	}

	changed, removed, err := r.s.storeLimitGroups(groups)
	r.end(c, args, changed, removed, err)

	return changed, removed, err
}

// recordedLimit is how storeLimitGroups records gd: a count group's limit, -1
// for the invalid GroupData that forgets a group, or recordedLimitFromName.
func recordedLimit(gd *limiter.GroupData) int64 {
	switch {
	case gd.IsCount():
		return gd.Limit()
	case gd.IsValid():
		return recordedLimitFromName
	default:
		return -1
	}
}

func (r *recordingStore) storeRepGroupLookups(ctx context.Context, jobs []*Job) error {
	c := r.begin("storeRepGroupLookups")
	args := recJobs{Jobs: recordJobs(jobs)}
	err := r.s.storeRepGroupLookups(ctx, jobs)
	r.end(c, args, err)

	return err
}

func (r *recordingStore) checkIfComplete(key string) (bool, error) {
	c := r.begin("checkIfComplete")
	complete, err := r.s.checkIfComplete(key)
	r.end(c, recKey{Key: key}, complete, err)

	return complete, err
}

func (r *recordingStore) updateJobRunStateDurable(job *Job) error {
	c := r.begin("updateJobRunStateDurable")
	args := recJob{Job: recordJob(job)}
	err := r.s.updateJobRunStateDurable(job)
	r.end(c, args, err)

	return err
}

func (r *recordingStore) reserveRunState(job *Job) (pendingCommit, error) {
	c := r.begin("reserveRunState")
	args := recJob{Job: recordJob(job)}
	commit, err := r.s.reserveRunState(job)
	r.end(c, args, err)

	return commit, err
}

func (r *recordingStore) updateJobAfterChangeDurable(job *Job) error {
	c := r.begin("updateJobAfterChangeDurable")
	args := recJob{Job: recordJob(job)}
	err := r.s.updateJobAfterChangeDurable(job)
	r.end(c, args, err)

	return err
}

func (r *recordingStore) updateJobAfterExit(ctx context.Context, job *Job, stdo, stde []byte, forceStorage bool) {
	c := r.begin("updateJobAfterExit")
	args := recExit{Job: recordJob(job), Stdo: stdo, Stde: stde, Force: forceStorage}
	r.s.updateJobAfterExit(ctx, job, stdo, stde, forceStorage)
	r.end(c, args)
}

func (r *recordingStore) updateJobAfterExitDurable(job *Job, stdo, stde []byte, forceStorage bool) error {
	c := r.begin("updateJobAfterExitDurable")
	args := recExit{Job: recordJob(job), Stdo: stdo, Stde: stde, Force: forceStorage}
	err := r.s.updateJobAfterExitDurable(job, stdo, stde, forceStorage)
	r.end(c, args, err)

	return err
}

// expectJobExitUpdate returns a func that, when called, calls the wrapped
// store's and records an expectJobExitUpdateDone call with this call's id.
func (r *recordingStore) expectJobExitUpdate() func() {
	c := r.begin("expectJobExitUpdate")
	done := r.s.expectJobExitUpdate()
	r.end(c, recNone{}, done)

	if done == nil {
		return nil
	}

	return func() {
		cd := r.begin(expectJobExitUpdateDone)

		done()
		r.end(cd, recHandle{ID: c.start})
	}
}

func (r *recordingStore) archiveCompletion(key string, job *Job) (archiveOutcome, error) {
	c := r.begin("archiveCompletion")
	args := recArchive{Key: key, Job: recordJob(job)}
	outcome, err := r.s.archiveCompletion(key, job)
	r.end(c, args, outcome, err)

	return outcome, err
}

// recordJob returns job's persisted fields Binc-encoded by recordJobLocked,
// under its read lock; nil for a nil job.
func recordJob(job *Job) []byte {
	if job == nil {
		return nil
	}

	job.RLock()
	defer job.RUnlock()

	return recordJobLocked(job)
}

// queueJobChange records job as change left it, encoded by the closure the
// store runs with the job's lock held; job as it was at entry if the store
// never ran it.
func (r *recordingStore) queueJobChange(ctx context.Context, job *Job, change func(*Job)) {
	c := r.begin("queueJobChange")
	args := recChange{Job: recordJob(job)}
	r.s.queueJobChange(ctx, job, recordingChange(change, &args.Job))
	r.end(c, args)
}

// recordingChange returns a change func that calls change, then encodes the
// job it was given into *recorded. The store runs it with that job's lock held.
func recordingChange(change func(*Job), recorded *[]byte) func(*Job) {
	return func(job *Job) {
		change(job)
		*recorded = recordJobLocked(job)
	}
}

// setHandleID records h as returned by the call with the given Start, unless h
// is the zero handle (nil). It returns the id to record, 0 for nil.
func setHandleID[H comparable](r *recordingStore, ids map[H]uint64, h H, start uint64) uint64 {
	var zero H
	if h == zero {
		return 0
	}

	r.handlesMu.Lock()
	defer r.handlesMu.Unlock()

	ids[h] = start

	return start
}

func (r *recordingStore) deleteLiveJobs(ctx context.Context, keys []string) error {
	c := r.begin("deleteLiveJobs")
	err := r.s.deleteLiveJobs(ctx, keys)
	r.end(c, recKeys{Keys: keys}, err)

	return err
}

func (r *recordingStore) modifyLiveJobs(ctx context.Context, oldKeys []string, jobs []*Job) error {
	c := r.begin("modifyLiveJobs")
	args := recModify{OldKeys: oldKeys, Jobs: recordJobs(jobs)}
	err := r.s.modifyLiveJobs(ctx, oldKeys, jobs)
	r.end(c, args, err)

	return err
}

func (r *recordingStore) storeLiveForRerun(jobs []*Job) error {
	c := r.begin("storeLiveForRerun")
	args := recJobs{Jobs: recordJobs(jobs)}
	err := r.s.storeLiveForRerun(jobs)
	r.end(c, args, err)

	return err
}

func (r *recordingStore) storeRunningRerunMarks(jobs []*Job) error {
	c := r.begin("storeRunningRerunMarks")
	args := recJobs{Jobs: recordJobs(jobs)}
	err := r.s.storeRunningRerunMarks(jobs)
	r.end(c, args, err)

	return err
}

func (r *recordingStore) retrieveCompleteJobsByKeys(keys []string) ([]*Job, error) {
	c := r.begin("retrieveCompleteJobsByKeys")
	jobs, err := r.s.retrieveCompleteJobsByKeys(keys)
	r.end(c, recKeys{Keys: keys}, jobs, err)

	return jobs, err
}

func (r *recordingStore) retrieveCompleteJobsByRepGroup(repgroup string) ([]*Job, error) {
	c := r.begin("retrieveCompleteJobsByRepGroup")
	jobs, err := r.s.retrieveCompleteJobsByRepGroup(repgroup)
	r.end(c, recKey{Key: repgroup}, jobs, err)

	return jobs, err
}

// retrieveOldestCompleteJobsByRepGroup records the answer to each question the
// store asks query's funcs, so that a replay can give the same answers.
func (r *recordingStore) retrieveOldestCompleteJobsByRepGroup(repgroup string,
	query completeJobsQuery) (*completeJobsPage, error) {
	c := r.begin("retrieveOldestCompleteJobsByRepGroup")
	asked := &recordingJobsQuery{query: query, groups: make(map[string]recGroupAnswer),
		limits: make(map[string]int)}

	page, err := r.s.retrieveOldestCompleteJobsByRepGroup(repgroup, asked.completeJobsQuery())

	groups, limits := asked.answers()
	r.end(c, recOldest{RepGroup: repgroup, Groups: groups, Limits: limits}, page, err)

	return page, err
}

func (r *recordingStore) retrieveCompleteJobStatusByRepGroup(repgroup string,
	includeDetails bool) (*RepGroupStatus, error) {
	c := r.begin("retrieveCompleteJobStatusByRepGroup")
	status, err := r.s.retrieveCompleteJobStatusByRepGroup(repgroup, includeDetails)
	r.end(c, recStatus{RepGroup: repgroup, Details: includeDetails}, status, err)

	return status, err
}

func (r *recordingStore) retrieveCompleteJobsRecent(cutoff time.Time) ([]*Job, error) {
	c := r.begin("retrieveCompleteJobsRecent")
	jobs, err := r.s.retrieveCompleteJobsRecent(cutoff)
	r.end(c, recCutoff{Cutoff: cutoff}, jobs, err)

	return jobs, err
}

func (r *recordingStore) retrieveLastCompletionTimeByRepGroup(repGroups []string) (map[string]time.Time, error) {
	c := r.begin("retrieveLastCompletionTimeByRepGroup")
	times, err := r.s.retrieveLastCompletionTimeByRepGroup(repGroups)
	r.end(c, recKeys{Keys: repGroups}, times, err)

	return times, err
}

func (r *recordingStore) repGroupHasHistory(repGroup string) bool {
	c := r.begin("repGroupHasHistory")
	has := r.s.repGroupHasHistory(repGroup)
	r.end(c, recKey{Key: repGroup}, has)

	return has
}

func (r *recordingStore) retrieveRepGroups() ([]string, error) {
	c := r.begin("retrieveRepGroups")
	rgs, err := r.s.retrieveRepGroups()
	r.end(c, recNone{}, rgs, err)

	return rgs, err
}

// spendArchivedBytesByRepGroup records the budget's remaining bytes at entry.
// Its digest covers only whether it returned an error, since stores price
// records differently.
func (r *recordingStore) spendArchivedBytesByRepGroup(repgroup string, budget *archivedBytesBudget) error {
	c := r.begin("spendArchivedBytesByRepGroup")
	args := recSpend{RepGroup: repgroup, Budget: budget != nil}

	if budget != nil {
		args.Remaining = budget.remaining
	}

	err := r.s.spendArchivedBytesByRepGroup(repgroup, budget)
	r.end(c, args, err != nil)

	return err
}

func (r *recordingStore) retrieveJobStd(ctx context.Context, jobkey string) ([]byte, []byte) {
	c := r.begin("retrieveJobStd")
	stdo, stde := r.s.retrieveJobStd(ctx, jobkey)
	r.end(c, recKey{Key: jobkey}, stdo, stde)

	return stdo, stde
}

func (r *recordingStore) retrieveEnv(ctx context.Context, envkey string) []byte {
	c := r.begin("retrieveEnv")
	env := r.s.retrieveEnv(ctx, envkey)
	r.end(c, recKey{Key: envkey}, env)

	return env
}

func (r *recordingStore) retrieveLimitGroup(ctx context.Context, group string) *limiter.GroupData {
	c := r.begin("retrieveLimitGroup")
	gd := r.s.retrieveLimitGroup(ctx, group)
	r.end(c, recKey{Key: group}, gd)

	return gd
}

func (r *recordingStore) retrieveStoredLimits(groups []string) ([]int64, error) {
	c := r.begin("retrieveStoredLimits")
	limits, err := r.s.retrieveStoredLimits(groups)
	r.end(c, recKeys{Keys: groups}, limits, err)

	return limits, err
}

func (r *recordingStore) cachedReqGroupRecs(reqGroup string) (*scheduler.Requirements, bool) {
	c := r.begin("cachedReqGroupRecs")
	req, ok := r.s.cachedReqGroupRecs(reqGroup)
	r.end(c, recKey{Key: reqGroup}, req, ok)

	return req, ok
}

func (r *recordingStore) refreshReqGroupRecs(reqGroup string) *scheduler.Requirements {
	c := r.begin("refreshReqGroupRecs")
	req := r.s.refreshReqGroupRecs(reqGroup)
	r.end(c, recKey{Key: reqGroup}, req)

	return req
}

func (r *recordingStore) refreshReqGroupRecsLater(reqGroup string) {
	c := r.begin("refreshReqGroupRecsLater")
	r.s.refreshReqGroupRecsLater(reqGroup)
	r.end(c, recKey{Key: reqGroup})
}

func (r *recordingStore) warmReqGroupRecs(jobs []*Job) {
	c := r.begin("warmReqGroupRecs")
	args := recJobs{Jobs: recordJobs(jobs)}
	r.s.warmReqGroupRecs(jobs)
	r.end(c, args)
}

func (r *recordingStore) reqStatChanges() uint32 {
	c := r.begin("reqStatChanges")
	changes := r.s.reqStatChanges()
	r.end(c, recNone{}, changes)

	return changes
}

func (r *recordingStore) setReqStatRefreshInterval(d time.Duration) {
	c := r.begin("setReqStatRefreshInterval")
	r.s.setReqStatRefreshInterval(d)
	r.end(c, recDuration{D: d})
}

func (r *recordingStore) setRecRounding(secRound, mbRound int) {
	c := r.begin("setRecRounding")
	r.s.setRecRounding(secRound, mbRound)
	r.end(c, recRounding{Sec: secRound, MB: mbRound})
}

// recordJobLocked is recordJob for a caller that holds job's lock.
func recordJobLocked(job *Job) []byte {
	return encodeRecorded(job)
}
