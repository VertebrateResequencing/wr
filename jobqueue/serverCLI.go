/*******************************************************************************
 * Copyright (c) 2016-2022, 2024-2026 Genome Research Ltd.
 *
 * Author: Sendu Bala <sb10@sanger.ac.uk>
 * Author: Ashwini Chhipa <ac55@sanger.ac.uk>
 * Author: Michael Woolnough <mw31@sanger.ac.uk>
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

// This file contains the command line interface code of the server.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/VertebrateResequencing/wr/clog"
	"github.com/VertebrateResequencing/wr/internal"
	"github.com/VertebrateResequencing/wr/jobqueue/scheduler"
	"github.com/VertebrateResequencing/wr/limiter"
	"github.com/VertebrateResequencing/wr/queue"
	"github.com/gofrs/uuid/v5"
	"github.com/ugorji/go/codec"
	"go.nanomsg.org/mangos/v3"
)

// request method names handled by the server's dispatchMethod. The companion
// constants for the j* and subscription methods live alongside the client in
// client.go (requestMethodStart etc.).
const (
	requestMethodPing          = "ping"
	requestMethodBackupChunk   = "backupchunk"
	requestMethodAdd           = "add"
	requestMethodReserve       = "reserve"
	requestMethodGetByCmd      = "getbc"
	requestMethodGetIncomplete = "getin"
	requestMethodGetRecent     = "getrec"
	requestMethodGetBadServers = "getbcs"

	requestMethodGetByRepGroup     = "getbr"
	requestMethodGetRepGroupStatus = "getrs"
	requestMethodGetLastCompletion = "getlct"
	requestMethodGetLimitGroups    = "getlgs"
	requestMethodKill              = "jkill"
	requestMethodDelete            = "jdel"

	// requestMethodBackupWhole is the method by which an older wr fetched a
	// whole backup in one reply, answered now with ErrClientTooOld.
	requestMethodBackupWhole = "backup"

	// schedGroupWithLimitParts is the number of parts a scheduler group splits
	// into when it carries a limit-groups suffix (the group name and the limit
	// groups).
	schedGroupWithLimitParts = 2
)

// slowRequestThresholdDefault is how long a single client RPC may take before
// handleRequest warns about it.
//
// It has to be quiet on a healthy busy manager and unmissable on a sick one. The
// slowest LEGITIMATE hot-path RPC measured at scale is an archive at p99 2.75s
// (660 concurrent archivers against a 9.99GiB DB, f7e36bc), so 10s sits ~3.6x
// above the worst normal case and a busy manager does not spam the log. At the
// other end, ClientMinRequestTimeout is 60s: warning at 10s reaches an operator
// while the manager is merely degrading, rather than only after clients have
// already given up. Production's silent 12-minute, 12GB request is 72x over it.
const slowRequestThresholdDefault = 10 * time.Second

// slowRequestLogMsg is the message of the slow-request warning; operators and
// log summarisers grep for it, so it is a constant rather than a literal.
const slowRequestLogMsg = "slow request"

// slowRequestDecodeLogMsg is the message of the slow-DECODE warning. It extends
// slowRequestLogMsg so that one grep finds both halves of "the manager sat on a
// request for minutes".
const slowRequestDecodeLogMsg = slowRequestLogMsg + " decode"

// reserveAbandonedLogMsg is the warning that a reservation could not be
// recorded on disk in time, so its job was put back on the ready queue instead
// of being handed out.
const reserveAbandonedLogMsg = "reservation not recorded on disk in time; the job was not handed out and is " +
	"ready again"

// reserveAbandonedKilledLogMsg is reserveAbandonedLogMsg for a job the user
// killed while its reservation was being handed out, which was buried as killed
// instead (see buryKilledAbandoned).
const reserveAbandonedKilledLogMsg = "reservation not recorded on disk in time; the job was not handed out and " +
	"was buried as killed"

const (
	// reserveDurableWaitMax and reserveDurableWaitFraction make
	// reserveDurableWait.
	reserveDurableWaitMax      = 10 * time.Second
	reserveDurableWaitFraction = 4
)

// errReserveNotDurable is persistReservation's error for a reservation that
// was not durable within reserveDurableWait.
var errReserveNotDurable = errors.New("reservation not durable in time")

// persistReservationNoWait makes persistReservation hand a job out without
// waiting for its reservation to be durable. It is a test seam, false outside
// tests.
var persistReservationNoWait atomic.Bool //nolint:gochecknoglobals // a test seam

// slowRequestSelectorParts is the initial capacity for a rendered selector's
// parts: how many clientRequest fields requestSelector can report.
const slowRequestSelectorParts = 6

// slowRequestThresholdNanos holds the live threshold, read via
// slowRequestThreshold(). Only tests change it, but it is atomic because a
// request goroutine of an earlier test's server can still be reading it after
// that server's Stop returns (Stop waits only ServerShutdownWaitTime for its
// goroutines), while the next test is setting it.
//
//nolint:gochecknoglobals // internal tuning knob; a var only so tests can vary it
var slowRequestThresholdNanos = func() *atomic.Int64 {
	v := new(atomic.Int64)
	v.Store(int64(slowRequestThresholdDefault))

	return v
}()

// wrongTokenReason is the detailed reason logged for a request refused because
// its client presented the wrong token.
const wrongTokenReason = "Client presented the wrong token"

// setSlowRequestThreshold changes the live slow-request threshold; only tests
// call it.
func setSlowRequestThreshold(d time.Duration) {
	slowRequestThresholdNanos.Store(int64(d))
}

// unreserveChange returns the change that makes a job whose reservation is
// abandoned ready again, with prev, the details of the run before the
// reservation, which the reservation cleared or replaced. That includes the
// client that reserved the earlier run (none for a job never run before), so
// the owner of a run released as lost can still report it.
func unreserveChange(prev runDetails) func(*Job) {
	return func(job *Job) {
		job.State = JobStateReady
		job.handingOut = false
		job.restoreRunDetailsLocked(prev)
	}
}

type subscriptionCatchUpRecord struct {
	job    *Job
	state  JobState
	atTime time.Time
}

func subscriptionCatchUpRecordForJob(job *Job) (string, subscriptionCatchUpRecord, bool) {
	job.RLock()
	defer job.RUnlock()

	if !subscriptionCatchUpTerminalState(job.State) {
		return "", subscriptionCatchUpRecord{}, false
	}

	atTime := job.EndTime
	if atTime.IsZero() {
		atTime = job.StartTime
	}

	return job.Key(), subscriptionCatchUpRecord{job: job, state: job.State, atTime: atTime}, true
}

func subscriptionCatchUpRepGroupRecordForJob(job *Job) (string, subscriptionCatchUpRecord, bool) {
	job.RLock()
	defer job.RUnlock()

	record := subscriptionCatchUpRecord{job: job, state: job.State}
	if !subscriptionCatchUpTerminalState(job.State) {
		return job.Key(), record, false
	}

	record.atTime = job.EndTime
	if record.atTime.IsZero() {
		record.atTime = job.StartTime
	}

	return job.Key(), record, true
}

func (s *Server) subscriptionCatchUpByKeys(ctx context.Context, keys []string) ([]*JobUpdate, error) {
	records := make(map[string]subscriptionCatchUpRecord, len(keys))
	completeKeys := make([]string, 0, len(keys))

	for _, key := range keys {
		if item, err := s.q.Get(key); err == nil && item != nil {
			addSubscriptionCatchUpRecord(records, s.itemToJob(ctx, item, false, false))

			continue
		}

		completeKeys = append(completeKeys, key)
	}

	complete, err := s.db.retrieveCompleteJobsByKeys(completeKeys)
	if err != nil {
		return nil, err
	}

	for _, job := range complete {
		addSubscriptionCatchUpRecord(records, job)
	}

	return subscriptionCatchUpKeyUpdates(keys, records), nil
}

func (s *Server) subscriptionCatchUpRepGroupRecords(ctx context.Context,
	repGroup string,
) (map[string]subscriptionCatchUpRecord, bool, error) {
	records := make(map[string]subscriptionCatchUpRecord)
	queueTerminal := addSubscriptionCatchUpRepGroupRecords(records, s.getQueueJobsByRepGroup(ctx, repGroup, false, nil))

	complete, err := s.db.retrieveCompleteJobsByRepGroup(repGroup)
	if err != nil {
		return nil, false, err
	}

	completeTerminal := addSubscriptionCatchUpRepGroupRecords(records, complete)

	return records, queueTerminal && completeTerminal, nil
}

func addSubscriptionCatchUpRepGroupRecords(records map[string]subscriptionCatchUpRecord, jobs []*Job) bool {
	allTerminal := true

	for _, job := range jobs {
		if !addSubscriptionCatchUpRepGroupRecord(records, job) {
			allTerminal = false
		}
	}

	return allTerminal
}

func addSubscriptionCatchUpRepGroupRecord(records map[string]subscriptionCatchUpRecord, job *Job) bool {
	key, record, terminal := subscriptionCatchUpRepGroupRecordForJob(job)
	if !terminal {
		records[key] = record

		return false
	}

	previous, exists := records[key]
	if exists && !subscriptionCatchUpTerminalState(previous.state) {
		return true
	}

	if !exists || record.atTime.After(previous.atTime) {
		records[key] = record
	}

	return true
}

func subscriptionCatchUpTerminalState(state JobState) bool {
	return state == JobStateComplete || state == JobStateBuried
}

func addSubscriptionCatchUpRecord(records map[string]subscriptionCatchUpRecord, job *Job) {
	key, record, ok := subscriptionCatchUpRecordForJob(job)
	if !ok {
		return
	}

	previous, exists := records[key]
	if !exists || record.atTime.After(previous.atTime) {
		records[key] = record
	}
}

func subscriptionCatchUpKeyUpdates(keys []string, records map[string]subscriptionCatchUpRecord) []*JobUpdate {
	updates := make([]*JobUpdate, 0, len(records))
	seen := make(map[string]struct{}, len(keys))

	for _, key := range keys {
		if _, exists := seen[key]; exists {
			continue
		}

		seen[key] = struct{}{}

		record, exists := records[key]
		if !exists {
			continue
		}

		updates = append(updates, subscriptionCatchUpJobUpdate(record))
	}

	return updates
}

func subscriptionCatchUpJobUpdate(record subscriptionCatchUpRecord) *JobUpdate {
	job := record.job

	job.RLock()
	defer job.RUnlock()

	return &JobUpdate{
		Started:    jobUnixNano(job.StartTime),
		Ended:      jobUnixNano(job.EndTime),
		Kind:       jobUpdateKind(record.state),
		Key:        job.Key(),
		RepGroup:   job.RepGroup,
		State:      record.state,
		Exitcode:   job.Exitcode,
		FailReason: job.FailReason,
	}
}

func subscriptionCatchUpRepGroupUpdate(repGroup string, records map[string]subscriptionCatchUpRecord) *JobUpdate {
	keys := make([]string, 0, len(records))
	for key := range records {
		keys = append(keys, key)
	}

	sort.Strings(keys)

	update := &JobUpdate{
		Kind:     JobUpdateRepGroupDone,
		RepGroup: repGroup,
		JobKeys:  keys,
		Total:    len(keys),
	}

	for _, key := range keys {
		state := records[key].state
		update.JobStates = append(update.JobStates, state)

		switch state {
		case JobStateComplete:
			update.Complete++
		case JobStateBuried:
			update.Buried++
		default:
		}
	}

	return update
}

type liveJobUpdateData struct {
	update  *JobUpdate
	stdoutC []byte
	stderrC []byte
}

func liveJobUpdateDataFromJob(job *Job) (*liveJobUpdateData, error) {
	job.RLock()
	defer job.RUnlock()

	leaf, err := cwdLeaf(job.Cwd, job.createdCwd())
	if err != nil {
		return nil, err
	}

	return &liveJobUpdateData{
		update: &JobUpdate{
			Kind:       JobUpdateLive,
			Key:        job.Key(),
			RepGroup:   job.RepGroup,
			State:      job.State,
			PeakRAM:    job.PeakRAM,
			PeakDisk:   job.PeakDisk,
			Pid:        job.Pid,
			CPUtime:    job.CPUtime,
			Host:       job.Host,
			HostID:     job.HostID,
			HostIP:     job.HostIP,
			CwdBase:    job.Cwd,
			Cwd:        leaf,
			SSHCommand: sshCommandForRunningJob(job.State, job.Requirements, job.Host, job.HostIP, job.workingDir()),
		},
		stdoutC: slices.Clone(job.StdOutC),
		stderrC: slices.Clone(job.StdErrC),
	}, nil
}

func jobUpdateFromLiveJob(job *Job) (*JobUpdate, error) {
	data, err := liveJobUpdateDataFromJob(job)
	if err != nil {
		return nil, err
	}

	stdout, err := compressedStdString(data.stdoutC)
	if err != nil {
		return nil, err
	}

	stderr, err := compressedStdString(data.stderrC)
	if err != nil {
		return nil, err
	}

	data.update.StdOut = stdout
	data.update.StdErr = stderr

	return data.update, nil
}

func compressedStdString(compressed []byte) (string, error) {
	if len(compressed) == 0 {
		return "", nil
	}

	decompressed, err := decompress(compressed)
	if err != nil {
		return "", err
	}

	return string(decompressed), nil
}

// reserveDurableWait is min(10s, ClientMinRequestTimeout/4): the most a
// reservation waits for its record to be durable, so a runner is always
// answered well before its request times out.
func reserveDurableWait() time.Duration {
	return min(reserveDurableWaitMax, ClientMinRequestTimeout/reserveDurableWaitFraction)
}

// slowRequestThreshold returns the live slow-request threshold.
func slowRequestThreshold() time.Duration {
	return time.Duration(slowRequestThresholdNanos.Load())
}

func liveSnapshotPresent(jes *JobEndState) bool {
	if jes == nil {
		return false
	}

	return jes.Cwd != "" ||
		jes.PeakRAM != 0 ||
		jes.PeakDisk != 0 ||
		jes.CPUtime != 0 ||
		len(jes.Stdout) != 0 ||
		len(jes.Stderr) != 0
}

func applyLiveSnapshot(job *Job, jes *JobEndState) {
	job.Lock()
	defer job.Unlock()

	job.setActualCwd(jes.Cwd)
	job.PeakRAM = jes.PeakRAM
	job.PeakDisk = jes.PeakDisk
	job.CPUtime = jes.CPUtime

	if len(jes.Stdout) != 0 {
		job.StdOutC = jes.Stdout
	}

	if len(jes.Stderr) != 0 {
		job.StdErrC = jes.Stderr
	}
}

// warnIfSlowRequest warns when one client RPC took longer than
// slowRequestThreshold, naming the method, what it was asking about, how long it
// took and how big a reply it produced. Production ran a 12-minute, 12GB request
// and logged NOTHING about it: it was identified only because a profiling
// session happened to be attached.
//
// The fast path is a single duration comparison, so it costs nothing on the
// per-RPC hot path (measured at 88ns and ZERO allocations per RPC, against a
// 5.6us RPC); everything that costs anything (rendering the selector,
// formatting) happens only once the threshold has already been crossed.
//
// It deliberately does NOT sample runtime.ReadMemStats for an allocation delta,
// even on the slow path. ReadMemStats stops the world, and the slow path is
// precisely where that is unaffordable: when the manager is degrading EVERY
// request crosses the threshold, so a per-slow-request stop-the-world would
// amplify the stall being diagnosed - the same observer effect that ruined the
// 2026-07-28 CPU profile. A process-wide cumulative allocation counter could not
// be attributed to one request anyway, because handleRequest runs concurrently
// with the other RPC readers, so it would credit other goroutines' work to
// whichever request happened to be slow. replyBytes is exact, correctly
// attributed and free: production's case was handleGetByRepGroup encoding a
// multi-GB reply for a client that had already given up, and the reply's encoded
// size names that precisely.
//
// It logs at WARN deliberately, and that level is asserted: the manager runs at
// logLevel "warn" unless started with --debug (cmd/manager.go's
// setupManagerLogging), and clog wraps the handler in log.LvlFilterHandler, so
// demoting this line to debug or info would delete it from the shipped manager
// log entirely and silently restore the exact production silence it exists to
// fix. This is Bug 5's lesson: an unexplained outcome must reach an operator at
// the DEFAULT log level.
func warnIfSlowRequest(ctx context.Context, warns *warnAggregator, cr *clientRequest, sr *serverResponse,
	srerr string, replyBytes int, start time.Time,
) {
	// the whole fast path: one duration comparison against a threshold the request
	// itself may legitimately raise. A separate cheaper pre-check against the bare
	// threshold was measured to save ~3ns of the 88ns this costs (the two nanotime
	// reads dominate), and it could never fail a test, because a wait is never
	// negative - so it was dead weight, not an optimisation.
	elapsed := time.Since(start)

	wait := requestWait(cr)
	if elapsed < slowRequestThreshold()+wait {
		return
	}

	// report the reply that was actually SENT: replyToClient discards sr entirely
	// when srerr is set and sends {Err: srerr}, so counting sr.Jobs there would
	// credit the client with jobs it never received.
	jobs := 0
	if srerr == "" && sr != nil {
		jobs = len(sr.Jobs)
	}

	selector := requestSelector(cr)

	args := []any{
		"method", cr.Method, "selector", selector, "duration", elapsed,
		"clientWait", wait, "replyBytes", replyBytes, "replyJobs", jobs,
	}
	if srerr != "" {
		args = append(args, "replyErr", srerr)
	}

	warns.warn(ctx, slowRequestLogMsg, slowRequestLogMsg+" "+cr.Method+" "+selector, elapsed, args...)
}

// requestWait is how long a request explicitly asked the server to HOLD it
// before answering, which is not the manager being slow. Two methods block by
// design: a reserve waits for a job to become ready (a runner polls with -r
// seconds, 2 by default) and a subscription long-poll is held for
// serverSubscriptionHoldTime, 25 SECONDS - so without this every idle subscriber
// would trip any threshold under 25s on every poll, which is exactly the log
// spam that would make the warning worthless. Every other method ignores
// cr.Timeout, so a client cannot use it to hide a genuinely slow request.
//
// The two exemptions differ, and each mirrors what the server actually does with
// the client's number.
func requestWait(cr *clientRequest) time.Duration {
	switch cr.Method {
	case requestMethodReserve:
		// reserveWithLimits passes cr.Timeout straight through to the limiter and
		// then to queue.Reserve without clamping it, so the whole claim really is
		// time the client asked to wait. A zero/negative timeout does not block at
		// all, so it buys no exemption.
		if cr.Timeout > 0 {
			return cr.Timeout
		}
	case requestMethodWaitForUpdates:
		// mirror waitForSubscriptionUpdates' own clamp exactly (see
		// server_subscription.go): it holds the poll for serverSubscriptionHoldTime
		// both when the client asks for nothing (<= 0, which the wire format
		// accepts and which any hand-written client or a refactor dropping
		// Subscription.updateRequest's Timeout would send) AND when it asks for
		// more than the hold. Not mirroring the first half would put one spurious
		// warning per idle subscriber per poll in the log; not mirroring the second
		// would let a client hide a genuinely wedged waitForUpdates - one stuck on
		// csmutex, say - for as long as it cared to claim.
		if cr.Timeout <= 0 || cr.Timeout > serverSubscriptionHoldTime {
			return serverSubscriptionHoldTime
		}

		return cr.Timeout
	}

	return 0
}

// requestSelector renders what a request was asking about, so a slow-request
// warning is actionable without a profiler attached. Only called once the
// duration threshold has been crossed.
func requestSelector(cr *clientRequest) string {
	parts := make([]string, 0, slowRequestSelectorParts)
	parts = appendSelector(parts, "repgroup", requestRepGroup(cr))
	parts = appendSelector(parts, "match", string(cr.RepGroupMatch))
	parts = appendSelector(parts, "state", string(cr.State))
	parts = appendSelector(parts, "limitgroup", cr.LimitGroup)
	parts = appendSelector(parts, "schedgroup", cr.SchedulerGroup)
	parts = appendSelector(parts, "keys", selectorCount(len(cr.Keys)))
	parts = appendSelector(parts, "jobs", selectorCount(len(cr.Jobs)))

	return strings.Join(parts, " ")
}

// appendSelector appends "key=value" to parts, skipping an empty value and
// bounding value's length: RepGroups and limit group names are user-supplied, and
// a warning about an over-sized request must not itself be over-sized.
func appendSelector(parts []string, key, value string) []string {
	if value == "" {
		return parts
	}

	return append(parts, key+"="+internal.Abbreviate(value))
}

// requestRepGroup returns the RepGroup a request selects on, or "" if it does
// not select on one.
func requestRepGroup(cr *clientRequest) string {
	if cr.Job == nil {
		return ""
	}

	return cr.Job.RepGroup
}

// selectorCount renders a count for a selector, or "" when there is nothing to
// report.
func selectorCount(n int) string {
	if n == 0 {
		return ""
	}

	return strconv.Itoa(n)
}

// warnIfSlowDecode warns when a request took longer than slowRequestThreshold
// just to be DECODED off the wire, which handleRequest cannot report as an
// ordinary slow request because a failed decode leaves it with no method and no
// selector to name.
//
// The gap is small but it is exactly the shape of the incident this whole item
// exists for: production's silent request was 12 GB, and a multi-GB body that
// runs out of memory or hits a codec error spends its minutes inside
// dec.Decode() and then returns early. dispatchClientRequest does log the decode
// error itself, but only when ServerLogClientErrors is set and never with a
// duration or a size, so "the manager was wedged for 12 minutes" was still
// invisible. requestBytes is the actionable fact here, and it is free.
func warnIfSlowDecode(ctx context.Context, requestBytes int, start time.Time, decodeErr error) {
	elapsed := time.Since(start)
	if elapsed < slowRequestThreshold() {
		return
	}

	clog.Warn(ctx, slowRequestDecodeLogMsg, "duration", elapsed,
		"requestBytes", requestBytes, "err", decodeErr)
}

// isRoutineClientRefusal reports whether refusing cr with srerr and qerr is the
// expected outcome of normal client behaviour rather than a failure:
//
//   - an add of no jobs, which a client that polls for work to submit sends
//     whenever it has nothing new. It stays a bad
//     request to the client, but is only an error when the environment is
//     also missing.
//   - a waitForUpdates whose subscription was closed while the long poll was
//     held, which is how every finished wait ends once the client unsubscribes
//     (or a reconnect replaces the subscription).
//   - a waitForUpdates naming a subscription this manager does not have, which
//     is how a long-lived client's first poll after a manager restart arrives:
//     it carries the previous manager's id, and the refusal makes the client
//     resubscribe and catch up. Ids are random, so it cannot name another
//     client's subscription. A missing subscription id is still a failure.
//   - a touch from a runner that has already reported how its run of the job
//     ended (see touchAfterOwnRunEnded), which hundreds of runners send just
//     after a manager restart. A touch of a job that never existed, or that
//     another runner ran, is still a failure.
func isRoutineClientRefusal(cr *clientRequest, srerr, qerr string) bool {
	switch cr.Method {
	case requestMethodAdd:
		return srerr == ErrBadRequest && len(cr.Jobs) == 0 && cr.Env != nil
	case requestMethodWaitForUpdates:
		return qerr == errSubscriptionClosed.Error() || qerr == errUnknownSubscription.Error()
	case requestMethodTouch:
		return qerr == touchAfterRunEnded
	default:
		return false
	}
}

// reservedJob returns the item's job, and "" if the request's client holds its
// reservation, else ErrMustReserve. It returns ErrBadJob if the item holds no
// job.
func reservedJob(cr *clientRequest, item *queue.Item) (*Job, string) {
	job, ok := item.Data().(*Job)
	if !ok {
		return nil, ErrBadJob
	}

	if cr.ClientID != job.ReservedBy {
		return job, ErrMustReserve
	}

	return job, ""
}

func (s *Server) subscriptionCatchUpByRepGroup(ctx context.Context, repGroup string) ([]*JobUpdate, error) {
	records, allTerminal, err := s.subscriptionCatchUpRepGroupRecords(ctx, repGroup)
	if err != nil {
		return nil, err
	}

	if !allTerminal || len(records) == 0 {
		return nil, nil
	}

	return []*JobUpdate{subscriptionCatchUpRepGroupUpdate(repGroup, records)}, nil
}

// handleRequest parses the bytes received from a connected client in to a
// clientRequest, does the requested work, then responds back to the client with
// a serverResponse.
func (s *Server) handleRequest(ctx context.Context, m *mangos.Message) error {
	start := time.Now()

	dec := codec.NewDecoderBytes(m.Body, s.ch)
	cr := &clientRequest{}

	errd := dec.Decode(cr)
	if errd != nil {
		requestBytes := len(m.Body)

		m.Free()

		warnIfSlowDecode(ctx, requestBytes, start, errd)

		return errd
	}

	s.ssmutex.RLock()
	up := s.up
	drain := s.drain
	s.ssmutex.RUnlock()

	var (
		sr          *serverResponse
		srerr, qerr string
	)

	if srerr, qerr = s.validateRequest(cr, up, drain); srerr == "" {
		sr, srerr, qerr = s.dispatchMethod(ctx, cr, drain)
	}

	replyBytes, err := s.replyToClient(ctx, m, cr, sr, srerr, qerr)

	warnIfSlowRequest(ctx, s.warns, cr, sr, srerr, replyBytes, start)

	return err
}

// validateRequest checks a request's token and that the server can serve it,
// returning non-empty error strings if it should be rejected.
func (s *Server) validateRequest(cr *clientRequest, up, drain bool) (string, string) {
	// check that the client making the request has the expected token
	if (len(cr.Token) != tokenLength || !tokenMatches(cr.Token, s.token)) && cr.Method != requestMethodPing {
		return ErrPermissionDenied, wrongTokenReason
	}

	if s.q == nil || (!up && !drain) {
		// the server just got shutdown
		return ErrClosedStop, "The server has been stopped"
	}

	// once shutdown has begun (up=false), refuse to register a new client
	// subscription: any subscription created now is torn down moments later when
	// closeClientSubscriptions runs and the command socket closes, so a
	// reconnecting subscriber that bound to this dying server would be forced to
	// reconnect a second time (to the replacement server) and emit a second,
	// spurious JobUpdateResync. Rejecting here makes the subscriber's reconnect
	// retry until the replacement server is up, so it resubscribes exactly once.
	// This matters because concurrent RPC readers (spec B1) let a subscribe be
	// admitted and served during the brief shutdown window that a single reader
	// almost never hit. Pause/drain keep up=true, so graceful draining is
	// unaffected.
	if !up && cr.Method == requestMethodSubscribe {
		return ErrClosedStop, "The server is shutting down"
	}

	return "", ""
}

// replyToClient sends sr (or an error response) back to the client, returning
// how many bytes the reply encoded to and a detailed error for logging when
// srerr is set.
func (s *Server) replyToClient(ctx context.Context, m *mangos.Message, cr *clientRequest,
	sr *serverResponse, srerr, qerr string) (int, error) {
	// on error, just send the error back to client and return a more detailed
	// error for logging
	if srerr != "" {
		return s.replyError(ctx, m, cr, srerr, qerr)
	}

	// some commands don't return anything to the client
	if sr == nil {
		sr = &serverResponse{}
	}

	// send reply to client
	return s.reply(m, sr) // *** log failure to reply?
}

// replyError sends an error response to the client and returns how many bytes it
// encoded to plus a detailed jobqueue Error for logging (defaulting qerr to
// srerr).
func (s *Server) replyError(ctx context.Context, m *mangos.Message, cr *clientRequest,
	srerr, qerr string) (int, error) {
	replyBytes, errr := s.reply(m, &serverResponse{Err: srerr})
	if errr != nil {
		clog.Warn(ctx, "reply to client failed", "err", errr)
	}

	if qerr == "" {
		qerr = srerr
	}

	jqerr := Error{Op: cr.Method, Item: cr.key(), Err: qerr}
	if isRoutineClientRefusal(cr, srerr, qerr) {
		return replyBytes, routineClientRequestError{err: jqerr}
	}

	return replyBytes, jqerr
}

// handlePing returns server info for a ping request.
func (s *Server) handlePing() *serverResponse {
	return &serverResponse{SInfo: s.serverInfoCopy()}
}

// serverInfoCopy returns a copy of the server's info, made under read lock to
// avoid a later race condition when the reply encodes it.
func (s *Server) serverInfoCopy() *ServerInfo {
	s.ssmutex.RLock()
	defer s.ssmutex.RUnlock()

	si := &ServerInfo{}
	*si = *s.ServerInfo

	return si
}

// handleBackupChunk starts a backup of the database for the client to fetch,
// replying with its id, when the request names none; otherwise it replies
// with the next chunk of the backup it names (see backupStreams), or ends that
// backup if the client has given up fetching it. A cancel naming no backup
// does nothing.
func (s *Server) handleBackupChunk(ctx context.Context, cr *clientRequest) (*serverResponse, string, string) {
	switch {
	case cr.BackupCancel:
		if cr.BackupID != "" {
			s.backupStreams.cancel(cr.BackupID)
		}

		return &serverResponse{}, "", ""
	case cr.BackupID == "":
		return s.startBackupStream(ctx)
	}

	data, done, err := s.backupStreams.chunk(cr.BackupID, cr.BackupOffset)
	if err != nil {
		srerr, qerr := backupStreamErr(err)

		return nil, srerr, qerr
	}

	return &serverResponse{BackupID: cr.BackupID, DB: data, BackupDone: done}, "", ""
}

// startBackupStream starts a backup of the database for the client to fetch,
// replying with its id.
func (s *Server) startBackupStream(ctx context.Context) (*serverResponse, string, string) {
	clog.Debug(ctx, "backup requested")

	produce := s.BackupDB
	if hook := backupProduceHook.Load(); hook != nil {
		produce = *hook
	}

	id, err := s.backupStreams.start(produce)
	if err != nil {
		srerr, qerr := backupStreamErr(err)

		return nil, srerr, qerr
	}

	return &serverResponse{BackupID: id}, "", ""
}

// handlePause pauses the server, resuming immediately if it was already paused
// so a later single resume works.
func (s *Server) handlePause(ctx context.Context) (*serverResponse, string, string) {
	clog.Debug(ctx, "pause requested")

	paused, err := s.Pause()
	if err != nil {
		return nil, serverErrString(err), err.Error()
	}

	if paused {
		clog.Info(ctx, "paused by request")
	} else {
		s.resumeAfterExtraneousPause(ctx)
	}

	return &serverResponse{SStats: s.GetServerStats()}, "", ""
}

// resumeAfterExtraneousPause resumes immediately after a pause that found the
// server already paused, keeping the internal pause counter at 1 so a later
// single resume works.
func (s *Server) resumeAfterExtraneousPause(ctx context.Context) {
	// clients are allowed to call pause as many times as they like, but a single
	// resume call later should work, so we resume now to keep the internal pause
	// counter at 1
	resumed, err := s.Resume(ctx)
	if err != nil {
		clog.Error(ctx, "resume following an extraneous pause failed", "error", err)
	} else if resumed {
		clog.Error(ctx, "resumed incorrectly succeeded following a pause that did not")
	}
}

// handleResume resumes the server.
func (s *Server) handleResume(ctx context.Context) (*serverResponse, string, string) {
	clog.Debug(ctx, "resume requested")

	resumed, err := s.Resume(ctx)
	if err != nil {
		return nil, serverErrString(err), err.Error()
	}

	if resumed {
		clog.Info(ctx, "resumed on request")
	}

	return nil, "", ""
}

// handleDrain puts the server into drain mode.
func (s *Server) handleDrain(ctx context.Context) (*serverResponse, string, string) {
	clog.Info(ctx, "drain requested")

	if err := s.Drain(ctx); err != nil {
		return nil, ErrInternalError, err.Error()
	}

	return &serverResponse{SStats: s.GetServerStats()}, "", ""
}

// handleUpload stores an uploaded (compressed) file and returns its path.
func (s *Server) handleUpload(ctx context.Context, cr *clientRequest) (*serverResponse, string, string) {
	// upload file to us
	if cr.File == nil {
		return nil, ErrBadRequest, ""
	}

	data, err := decompress(cr.File)
	if err != nil {
		return nil, ErrInternalError, err.Error()
	}

	path, err := s.uploadFile(ctx, bytes.NewReader(data), cr.Path)
	if err != nil {
		return nil, ErrInternalError, err.Error()
	}

	return &serverResponse{Path: path}, "", ""
}

// serverErrString maps an error to its jobqueue Err* string: the Err field of a
// jobqueue Error, otherwise ErrInternalError.
func serverErrString(err error) string {
	var jqerr Error
	if errors.As(err, &jqerr) {
		return jqerr.Err
	}

	return ErrInternalError
}

// handleAdd stores the request's env and creates its jobs in the queue.
func (s *Server) handleAdd(ctx context.Context, cr *clientRequest) (*serverResponse, string, string) {
	// add jobs to the queue, and along side keep the environment variables
	// they're supposed to execute under.
	if malformed := malformedAddJobMessage(cr.Jobs); malformed != "" {
		return nil, ErrBadRequest, malformed
	}

	missingRequirements := slices.ContainsFunc(cr.Jobs, func(job *Job) bool {
		return job != nil && job.Requirements == nil
	})
	if cr.Env == nil || cr.Jobs == nil || missingRequirements {
		return nil, ErrBadRequest, ""
	}

	// Store Env
	envkey, err := s.db.storeEnv(cr.Env)
	if err != nil {
		return nil, ErrDBError, err.Error()
	}

	// create the jobs server-side
	added, dups, warnings, thisSrerr, err := s.createJobs(ctx, cr.Jobs, envkey, cr.IgnoreComplete)
	if err != nil {
		return nil, thisSrerr, err.Error()
	}

	clog.Debug(ctx, "added jobs", "new", added, "dups", dups.Queued, "complete", dups.Complete)

	existed := dups.Total()

	if !cr.ReturnIDs {
		return &serverResponse{Added: added, Existed: existed, Duplicates: dups, AddWarnings: warnings}, "", ""
	}

	jobs := s.inputToQueuedJobs(ctx, cr.Jobs)

	var ids []string
	for _, job := range jobs {
		ids = append(ids, job.Key())
	}

	return &serverResponse{
		Added: added, Existed: existed, Duplicates: dups, AddedIDs: ids, AddWarnings: warnings,
	}, "", ""
}

// handleSubscribe registers a client subscription and returns its id plus the
// catch-up updates for the already-known state of the subscribed jobs. A
// reconnecting client names the subscription it is replacing in
// cr.SubscriptionID, which is dropped only once the replacement is registered
// and caught up, so a failed resubscribe leaves it for the client's next try.
func (s *Server) handleSubscribe(ctx context.Context, cr *clientRequest) (*serverResponse, string, string) {
	repGroup := ""
	if cr.Job != nil {
		repGroup = cr.Job.RepGroup
	}

	id, err := s.registerClientSubscription(cr.Keys, repGroup)
	if err != nil {
		switch {
		case errors.Is(err, errSubscriptionClosed):
			return nil, ErrClosedStop, err.Error()
		case errors.Is(err, errMissingSubscriptionScope):
			return nil, ErrBadRequest, err.Error()
		default:
			return nil, ErrInternalError, err.Error()
		}
	}

	catchUp, catchUpErr := s.subscriptionCatchUpForRegistered(ctx, id, cr.Keys, repGroup)
	if catchUpErr != nil {
		s.unregisterClientSubscription(id)

		return nil, ErrDBError, catchUpErr.Error()
	}

	if cr.SubscriptionID != "" {
		s.unregisterClientSubscription(cr.SubscriptionID)
	}

	// the info lets a reconnecting client adopt the timings of the manager
	// that registered it, which need not be the one its connect reached
	return &serverResponse{SubscriptionID: id, JobUpdates: catchUp, SInfo: s.serverInfoCopy()}, "", ""
}

// handleUnsubscribe unregisters the request's client subscription.
func (s *Server) handleUnsubscribe(cr *clientRequest) (*serverResponse, string, string) {
	if cr.SubscriptionID == "" {
		return nil, ErrBadRequest, ""
	}

	s.unregisterClientSubscription(cr.SubscriptionID)

	return &serverResponse{}, "", ""
}

// handleWaitForUpdates blocks until the subscription has updates (or times out)
// and returns them.
func (s *Server) handleWaitForUpdates(cr *clientRequest) (*serverResponse, string, string) {
	if cr.SubscriptionID == "" {
		return nil, ErrBadRequest, ""
	}

	updates, err := s.waitForSubscriptionUpdates(cr.SubscriptionID, cr.Timeout)
	if err != nil {
		return nil, ErrBadRequest, err.Error()
	}

	return &serverResponse{JobUpdates: updates}, "", ""
}

// handleReserve returns the next ready job for a client to run, or nothing (as
// if the queue were empty) when draining, when no suitable job is available,
// or when a reservation is not durably recorded within reserveDurableWait and
// so is abandoned (see respondWithReservedJob).
func (s *Server) handleReserve(ctx context.Context, cr *clientRequest, drain bool) (*serverResponse, string, string) {
	if cr.ClientID.String() == "00000000-0000-0000-0000-000000000000" {
		return nil, ErrBadRequest, ""
	}

	if drain {
		// return nothing, as if there were no jobs in the queue
		return nil, "", ""
	}

	if s.skipReserve(cr) {
		return nil, "", ""
	}

	// claim the runner's scheduler element (e.g. an LSF "jobid[index]") before
	// reserving anything, so it is never killed as excess mid-job; an element the
	// scheduler has already decided to kill gets no job and its runner exits as
	// if nothing were ready. An old/non-LSF client sends no SchedulerID.
	if cr.SchedulerID != "" && !s.scheduler.ClaimForReserve(cr.SchedulerID) {
		clog.Debug(ctx, "refused a reserve from a runner being killed as excess", "schedulerID", cr.SchedulerID)

		return nil, "", ""
	}

	item, srerr := s.reserveItem(ctx, cr)
	if srerr != "" || item == nil {
		return nil, srerr, ""
	}

	return s.respondWithReservedJob(ctx, cr, item), "", ""
}

// skipReserve reports whether a reserve should be treated as if nothing were
// ready because the client's first reserve targets a scheduler group we no
// longer want more clients working on: one the ready-added callback counts no
// runners for and that has nothing ready. A group with ready items is not
// skipped even with no count, since items are reservable as soon as they are
// ready, which can be before the callback has counted their group.
func (s *Server) skipReserve(cr *clientRequest) bool {
	if cr.SchedulerGroup == "" || !cr.FirstReserve || s.runnerCommand() == "" {
		return false
	}

	if s.currentGroupCount(cr.SchedulerGroup) > 0 {
		return false
	}

	return !s.q.HasReady(cr.SchedulerGroup)
}

// reserveItem reserves the next item for the client's scheduler group, mapping
// queue errors to our Err* strings (an empty queue is not an error).
func (s *Server) reserveItem(ctx context.Context, cr *clientRequest) (*queue.Item, string) {
	item, err := s.reserveWithLimits(ctx, cr.SchedulerGroup, cr.Timeout)
	if err == nil {
		return item, ""
	}

	var qerr queue.Error
	if !errors.As(err, &qerr) {
		return nil, ""
	}

	switch {
	case errors.Is(qerr.Err, queue.ErrNothingReady):
		return nil, ""
	case errors.Is(qerr.Err, queue.ErrQueueClosed):
		return nil, ErrQueueClosed
	default:
		return nil, ErrInternalError
	}
}

// respondWithReservedJob resets the reserved item's job to a fresh run state and
// returns a client copy of it in a response, once the reservation is durably
// recorded. A reservation whose record fails or is not durable within
// reserveDurableWait is abandoned (see abandonReservation) and nil is
// returned, so the client is answered as if no job were ready.
func (s *Server) respondWithReservedJob(ctx context.Context, cr *clientRequest, item *queue.Item) *serverResponse {
	// clean up any past state to have a fresh job ready to run
	sjob := item.Data().(*Job) //nolint:errcheck,forcetypeassert // queue only ever stores *Job

	if reservationQueuedHook != nil {
		reservationQueuedHook(item.Key)
	}

	sgroup, retries, ub, prev := s.resetJobForReservation(sjob, cr, item.Stats().Reserves)

	delay := s.setItemDelay(ctx, item.Key, retries, ub)

	sjob.Lock()
	sjob.DelayTime = delay
	reservation := sjob.RunnerReservation
	sjob.Unlock()

	persisting := time.Now()

	commit, err := s.persistReservation(sjob)
	if err != nil {
		s.abandonReservation(ctx, sjob, item.Key, prev, err, time.Since(persisting))

		return nil
	}

	s.handOutReservation(ctx, sjob, item.Key, commit, time.Since(persisting))

	// a runner reserving this job has finished with any job it reserved before.
	s.releaseRunsMovedOnFrom(ctx, cr.ClientID, item.Key, reservation)

	// make a copy of the job with some extra stuff filled in (that we don't want
	// taking up memory here) for the client
	job := s.itemToJob(ctx, item, false, true)
	clog.Debug(ctx, "reserved job", "key", item.Key, "cmd", job.loggableCmd(), "schedGrp", sgroup)

	return &serverResponse{Job: job}
}

// persistReservation records a just-reserved job's run state, which recovery
// overlays on its live record, and waits at most reserveDurableWait for it to be
// durable, returning its durability and nil once it is. Otherwise it returns
// the error that stopped it, errReserveNotDurable if time ran out, and the job
// must not be handed out. The record carries the requirements the job may have
// learned in memory since its last full write (see jobRunState), so those stay
// durable too.
//
// The runner starts the command on the strength of the reservation alone,
// before its Started reaches us. A manager that crashed between handing out a
// reservation not yet on disk and the start write came back with the job's
// older record: recovery put it on the ready queue under a ReservedBy that was
// not the live runner's, so a fresh runner ran the command again
// (.docs/bugfixes/260928-reserve-durability.md). So no job is handed out
// before its reservation is durable, even during a filesystem stall: the wait
// is bounded well inside the client's request timeout, and a reservation not
// durable by then is abandoned instead (see abandonReservation).
func (s *Server) persistReservation(job *Job) (pendingCommit, error) {
	commit, err := s.db.reserveRunState(job)
	if err != nil || persistReservationNoWait.Load() {
		return commit, err
	}

	done, err := commit.WaitWithin(reserveDurableWait())
	if err == nil && !done {
		err = errReserveNotDurable
	}

	return commit, err
}

// handOutReservation ends the hand-out of a job's reservation, once its record
// is durable: it counts the reservation's wait, as notDurable if its record is
// not yet durable after all (which only a defect can cause), and restarts the
// item's TTR, so the runner gets a whole TTR from being handed the job to its
// first touch, and only then lets the TTR make the job lost. The TTR of a
// reserved item runs from the moment the queue reserves it, and
// persistReservation can wait for longer than that; without this, a slow write
// had the job marked lost, and its runner checked for death, before the runner
// was even given it.
func (s *Server) handOutReservation(ctx context.Context, sjob *Job, key string, commit pendingCommit,
	waited time.Duration,
) {
	done, err := commit.WaitWithin(0)
	s.waitStats.observeReservation(waited, !done || err != nil)

	if err := s.q.Touch(key); err != nil {
		clog.Debug(ctx, "reserved job left the run sub-queue before being handed out", "key", key, "err", err)
	}

	sjob.Lock()
	sjob.handingOut = false
	sjob.Unlock()
}

// abandonReservation undoes a reservation whose record persistReservation
// could not make durable, given the details of the job's run before it that
// the reservation cleared, its error and how long it waited, and the runner is
// given no job, as when none is ready. It undoes what a release of the
// reservation would: the item goes back to the ready sub-queue with no delay
// and no attempt spent (status counts see it move from running to ready), the
// limit-group usage and runner hold the reservation took are given back, and
// the job, ready again with its earlier run's details and reserving client (so
// wr status still shows why it last failed, and that run's owner can still
// report it), is recorded without waiting for that. Its scheduler group count
// is left alone, as the job still wants a runner, and so is the runner's
// ClaimForReserve claim, as when nothing is ready.
//
// A crash after the reservation became durable but before the release did
// recovers the job as reserved by a runner that never had it, which is then
// released as for any vanished runner (spec C3). On errDBClosed nothing is
// undone: the manager is stopping, and the limit usage and claim go with it.
func (s *Server) abandonReservation(ctx context.Context, sjob *Job, key string, prev runDetails, err error,
	waited time.Duration,
) {
	if errors.Is(err, errDBClosed) {
		s.waitStats.observeReservation(waited, false)

		return
	}

	s.waitStats.observeAbandonedReservation(waited)

	callBeforeJobChangeHook(sjob)

	killed, errr := s.releaseAbandonedItem(ctx, sjob, key, prev)
	if errr != nil {
		clog.Warn(ctx, "abandoned reservation left the run sub-queue first", "key", key, "err", errr)
	} else if reservationAbandonedHook != nil {
		reservationAbandonedHook(key)
	}

	msg := reserveAbandonedLogMsg
	if killed {
		msg = reserveAbandonedKilledLogMsg
	}

	s.warns.warn(ctx, msg, msg, waited, "key", key, "err", err)
}

// releaseAbandonedItem releases the item of a job whose reservation is
// abandoned to the ready sub-queue with no delay. Before the item can be
// reserved again, it gives back the reservation's limit groups (a reserve of
// the item once it is ready notes its own, which a later give-back would take
// instead), forgets the reservation's runner hold, and makes the job ready with
// its earlier run's details and reserving client prev, queueing that change's
// write.
//
// A job marked to run again, because a dep group it depends on gained a member
// while its reservation was being handed out, waits on its dependencies as they
// are now instead, as for a release (see applyReleaseQueueChangeForRerun).
//
// A job the user killed while its reservation was being handed out is buried as
// killed instead (see buryKilledAbandoned). Whichever it does is decided under
// the job's lock, and a kill after a decision to release is refused (see
// Job.killableLocked), so no kill the user is told of is lost. It reports
// whether it buried the job as killed.
func (s *Server) releaseAbandonedItem(ctx context.Context, sjob *Job, key string, prev runDetails) (bool, error) {
	sjob.Lock()
	killed, run, rerun := sjob.killCalled, sjob.runID, false
	sjob.abandoned = !killed

	if !killed {
		rerun, sjob.RerunAfterRun = sjob.RerunAfterRun, false
	}
	sjob.Unlock()

	if abandonDecidedHook != nil {
		abandonDecidedHook(key)
	}

	if killed {
		return true, s.buryKilledAbandoned(ctx, sjob, key, run)
	}

	err := s.requeueAbandonedItem(ctx, sjob, key, prev, rerun)

	// a mark that was not applied above, or that arrived after it was taken but
	// before the item left the run sub-queue, is applied now it has.
	if sjob.takeRerunAfterRun() || (rerun && err != nil) {
		s.applyRerunDependencies(ctx, sjob, s.rerunDependencies(ctx, sjob))
	}

	return false, err
}

// requeueAbandonedItem is releaseAbandonedItem's move of the keyed item out of
// the run sub-queue, given whether the job was marked to run again: to the
// ready sub-queue with no delay, or, for a marked job with dependencies, to wait
// on them in the dependent sub-queue, giving back its scheduler group count, as
// a job waiting on its dependencies wants no runner.
func (s *Server) requeueAbandonedItem(ctx context.Context, sjob *Job, key string, prev runDetails,
	rerun bool) error {
	var rerunDeps []string
	if rerun {
		rerunDeps = s.rerunDependencies(ctx, sjob)
	}

	var sgroup string

	releasing := s.unreserveCallback(ctx, sjob, key, prev, &sgroup)

	if abandonRequeueHook != nil {
		abandonRequeueHook(key)
	}

	if len(rerunDeps) == 0 {
		if err := s.q.SetDelay(key, 0); err != nil {
			clog.Warn(ctx, "reserve queue SetDelay failed", "err", err)
		}

		return s.q.ReleaseWith(ctx, key, releasing)
	}

	if err := s.q.RequeueWith(ctx, key, rerunDeps, releasing); err != nil {
		return err
	}

	s.decrementGroupCount(ctx, sgroup)

	return nil
}

// unreserveCallback returns the queue callback for the keyed item of a job
// whose reservation is abandoned, called as the item leaves the run sub-queue:
// it gives back the reservation's limit groups and runner hold, queues the
// job's change to ready with prev, and sets *sgroup to the job's scheduler
// group.
func (s *Server) unreserveCallback(ctx context.Context, sjob *Job, key string, prev runDetails,
	sgroup *string) func(any) {
	return func(any) {
		sjob.Lock()
		reservedBy, reservation := sjob.ReservedBy, sjob.RunnerReservation
		*sgroup = sjob.schedulerGroup
		sjob.decrementLimitGroupsLocked(s.limiter)
		sjob.Unlock()

		s.runnerHolds.forget(reservedBy, key, reservation)
		s.db.queueJobChange(ctx, sjob, unreserveChange(prev))
	}
}

// buryKilledAbandoned buries the keyed job, whose abandoned reservation began
// run run, as killed, as its runner would have on its first touch had it been
// handed out: like a runner's bury of a job killed before its command started
// (Client.buryKilledBeforeStart), it is buried whatever its retries, with
// FailReasonKilled and a stderr saying the command was not started. As for any
// release, the bury gives back the reservation's limit groups, runner hold and
// scheduler group count, and queues the write of the buried job.
//
// Unlike the runner's bury, it runs none of the job's behaviours other than
// Remove (which the bury honours, as for any): no runner or workspace ever had
// the job, so there is nothing for them to act on.
//
// The job's handingOut stays set, so its TTR cannot make it lost before the
// bury takes its item out of the run sub-queue; nothing reads it of an item
// that is not running, and its next reservation sets it afresh.
func (s *Server) buryKilledAbandoned(ctx context.Context, sjob *Job, key string, run runToken) error {
	notStarted := fmt.Errorf("command [%s] was not started: %w",
		sjob.loggableCmd(), Error{clientOpExecute, key, FailReasonKilled})

	moved, err := s.releaseRun(ctx, sjob, releaseReport{
		endState:     &JobEndState{Stderr: compressStd([]byte(notStarted.Error()))},
		failReason:   FailReasonKilled,
		forceStorage: true,
		forceBury:    true,
		isRun:        func(j *Job) bool { return j.runID == run },
	})
	if err == nil && !moved {
		err = queue.Error{Queue: s.q.Name, Op: "Bury", Item: key, Err: queue.ErrNotRunning}
	}

	return err
}

// resetJobForReservation clears a job's past run state ready for a fresh run by
// the reserving client, returning its scheduler group, retries and
// until-buried count (read under the same lock), and the details of the run
// before, for an abandon to give back. reserves is the job's queue
// item's Reserves count after the reservation, which says the run the item is
// on is this one (see Job.runHeldByLocked). A wr runner's reservation gets a new
// RunnerReservation, and any other's 0.
//
// A RUN of a job begins here, so this is where the manager mints the run's
// identity (see runToken) and clears the fields that described the run before. The
// runner makes its working directory, mounts filesystems and starts the Cmd on
// the strength of the reservation alone, before its Started reaches us.
func (s *Server) resetJobForReservation(sjob *Job, cr *clientRequest, reserves uint32) (string, uint8, uint8,
	runDetails,
) {
	reservation := s.runnerReservation(cr)

	sjob.Lock()
	defer sjob.Unlock()

	// an earlier run that never left the index, such as one released by a user's
	// kill, is over now.
	s.runnerHolds.forget(sjob.ReservedBy, sjob.Key(), sjob.RunnerReservation)
	sjob.RunnerReservation = reservation
	s.runnerHolds.hold(cr.ClientID, sjob.Key(), reservation)

	prev := sjob.runDetailsLocked()

	// Exitcode -1 says "has not exited" to anything that forgets to check Exited
	// first.
	sjob.resetRunLocked(JobStateReserved, -1)

	sjob.ReservedBy = cr.ClientID // *** we should unset this on moving out of run state, to save space
	sjob.reservation = reserves

	// record which runner holds this reservation (its own host+pid) before the
	// command's own pid is reported at Started, so a reserved-not-started job's
	// liveness can be confirmed independently of the RPC stream. An old client
	// sends no host+pid, leaving Host "" and Pid 0. It is under the same lock as
	// the clear, so no reader can catch the job between the two with no host+pid.
	sjob.Host = cr.Host
	sjob.Pid = cr.Pid

	// the identity of the run beginning now, which nothing pinned to an earlier
	// run of this job answers to.
	sjob.runID = s.mintRunToken()

	// until the runner has been handed it; see handOutReservation.
	sjob.handingOut = true

	return sjob.schedulerGroup, sjob.Retries, sjob.UntilBuried, prev
}

// handleStart records that a reserved job's command has started running. It does
// not return until that record is on disk; see the comment on the write below.
func (s *Server) handleStart(ctx context.Context, cr *clientRequest) (*serverResponse, string, string) {
	// update the job's cmd-started-related properties
	if cr.Job == nil {
		return nil, ErrBadRequest, ""
	}

	_, job, srerr := s.getij(cr, true)
	if srerr != "" {
		return nil, srerr, ""
	}

	if srerr = s.applyJobStart(job, cr.Job); srerr != "" {
		return nil, srerr, ""
	}

	// we save-to-disk that we started running this job, so recovery is possible
	// after a crash, and we do NOT acknowledge the start until that write has
	// committed. A manager that acknowledged first and then died before the queued
	// write drained came back reading the job with no state at all, so
	// recoveredItemDef put it on the ready queue and a fresh runner re-ran a
	// command that was still alive - the simultaneous double run DEVELOPERS.md
	// rule 4 exists to prevent (.docs/bugfixes/260917-start-durability.md). This is
	// the symmetry archiving has always had for "job completed".
	//
	// It costs a place in a wal batch, NOT a sync of its own: every record
	// queued between two of the wal writer's syncs shares the next one, so the
	// write-storm amplification PR #555 removed (.docs/reliable4/) stays
	// removed. Suspend, resume and kick queue their state records without
	// waiting (logStore.queueJobChange): they acknowledge nothing a crash could
	// act on, so they stay async.
	//
	// The write here is not the whole job but its small state record, which
	// recovery applies over its spec: an accepted duplicate start writes it
	// too, so a first-seen runner pid it adopted is recorded.
	if err := s.db.updateJobRunStateDurable(job); err != nil {
		// ErrInternalError is not a definitive rejection, so the runner keeps its
		// healthy command running, lets its touch loop hold the job's TTR, and
		// re-sends the start until it persists (retryStartReport) - rather than
		// running on with a start this manager could not record.
		return nil, ErrInternalError, err.Error()
	}

	if startPersistedHook != nil {
		startPersistedHook(job.Key())
	}

	s.releaseRunsMovedOnFromJob(ctx, cr.ClientID, job)

	return nil, "", ""
}

// applyJobStart records the host/pid/start-time of a started job under lock. It
// changes nothing and returns ErrBadRequest if the request lacked a pid or host,
// and ErrBadJob if a successful completion of the job is being archived.
//
// It is where the manager first learns the working directory the runner made for
// this run, created before the runner calls Started. It does not mint the run's
// identity: the run began at Reserve.
func (s *Server) applyJobStart(job, crJob *Job) string {
	job.Lock()
	defer job.Unlock()

	if srerr := startRefusalLocked(job, crJob); srerr != "" {
		return srerr
	}

	// idempotent ack: a DUPLICATE report of the SAME start (e.g. retryStartReport
	// re-sending after a reply was lost) must not re-increment Attempts, which would
	// prematurely erode the retry budget (UntilBuried) and bury the job one real
	// attempt early. A genuinely new attempt is a new process (different pid) or a
	// different host, so Running + same pid + same host uniquely identifies a
	// duplicate of the current start (pids are not reused fast enough to alias). We
	// still clear Lost, because the duplicate report is fresh proof the runner is
	// alive (a spurious TTR-driven markJobLost can set Lost=true while State stays
	// Running); we deliberately do NOT touch Attempts/StartTime/EndTime, which is the
	// whole point of the guard. We DO adopt a first-seen runner pid: a job that went
	// Running with RunnerPid==0 (recovered from the DB, or first-started by an older
	// runner that reported none) needs the current runner's pid recorded so
	// the confirm-dead check keeps the both-pid liveness protection instead of falling
	// back to the command-pid-only verdict; we only fill an unset RunnerPid and never
	// overwrite or clobber an existing one.
	if acceptDuplicateStartLocked(job, crJob) {
		return ""
	}

	job.Host = crJob.Host
	if job.Host != "" {
		job.HostID = s.scheduler.HostToID(job.Host)
	}

	job.HostIP = crJob.HostIP
	job.Pid = crJob.Pid
	job.RunnerPid = crJob.RunnerPid
	job.StartTime = reportedStartTime(crJob.StartTime, time.Now())
	job.EndTime = time.Time{}
	job.Attempts++
	job.setActualCwd(crJob.ActualCwd)

	// a reservation whose reserve-to-Started stretch outlasts the TTR is declared
	// lost while its Cmd starts, under this run's own token, so taking the job off
	// lost here is all that stands between that confirmation and a live Cmd.
	job.Lost = false
	job.State = JobStateRunning

	return ""
}

// startRefusalLocked returns the Err* string with which applyJobStart refuses
// crJob's start report of job, or "" if it may be applied. The caller must hold
// job's lock.
func startRefusalLocked(job, crJob *Job) string {
	if crJob.Pid <= 0 || crJob.Host == "" {
		return ErrBadRequest
	}

	// a start that arrives while its runner's archive waits on its commit finds
	// the job still in the run queue. A runner from before its start reports were
	// settled ahead of its final report can send one then: a background retry of
	// a start already recorded, whose reply was lost. The job is no longer
	// running, so it is not taken for a duplicate, and recording it would make the
	// completed job running again, with a new start and no end time, in memory
	// and in the record being archived if that is yet to be encoded. It is too
	// late, and gets what it would once the archive had removed the job.
	if job.archivePendingLocked() {
		return ErrBadJob
	}

	return ""
}

// acceptDuplicateStartLocked reports whether crJob's start report repeats the
// start already recorded on job, and if so takes job off lost and adopts a
// first-seen runner pid, as applyJobStart describes. The caller must hold job's
// lock.
func acceptDuplicateStartLocked(job, crJob *Job) bool {
	if job.State != JobStateRunning || job.Pid != crJob.Pid || job.Host != crJob.Host {
		return false
	}

	job.Lost = false

	if job.RunnerPid == 0 && crJob.RunnerPid > 0 {
		job.RunnerPid = crJob.RunnerPid
	}

	return true
}

// reportedStartTime returns the start time to record for a run whose runner
// reported that its command started at reported, now being now.
//
// The runner records the time its command started and sends it with its start
// report, so a report that was retried, for example after a manager crash, still
// records when the command really started, not when the report got through. It
// is recorded as given: with the end time the runner also reports, a job's
// walltime is then measured on the runner's clock alone. A runner too old to
// report a start time sends none, and its report's arrival is taken as the
// start, as it always was.
func reportedStartTime(reported, now time.Time) time.Time {
	if reported.IsZero() {
		return now
	}

	return reported
}

// handleTouch refreshes a running job's TTR, recovering it from lost state and
// applying any live status snapshot, or reports that kill has been called.
func (s *Server) handleTouch(ctx context.Context, cr *clientRequest) (*serverResponse, string, string) {
	item, job, srerr := s.getij(cr, true)
	if srerr == ErrBadJob && s.touchAfterOwnRunEnded(cr, item) {
		return nil, srerr, touchAfterRunEnded
	}

	if srerr != "" {
		return nil, srerr, ""
	}

	job.RLock()
	killCalled := job.killCalled
	lost := job.Lost
	job.RUnlock()

	if !killCalled {
		// the server shutting down kills every job
		killCalled = s.inShutdown()
	}

	// a touch keeps the reservation alive even once kill has been called: the
	// runner is still busy killing the command and finishing up, which can take
	// longer than the TTR, and it is its report that buries the job as killed.
	// Were the job left to go lost instead, the manager would release it, maybe
	// to run again, and reject the runner's report. Its live snapshot is not
	// applied, though: that describes a command being killed.
	srerr, qerr := s.touchJob(ctx, cr, item, job, lost, !killCalled)

	s.releaseRunsMovedOnFromJob(ctx, cr.ClientID, job)

	if killCalled {
		// the runner goes on touching until it has finished, so a failed touch
		// here is retried, but KillCalled must still reach it; log the failure
		// rather than lose it.
		if srerr != "" {
			clog.Warn(ctx, "touch of a killed job failed", "job", item.Key, "err", qerr)
		}

		return &serverResponse{KillCalled: true}, "", ""
	}

	return &serverResponse{KillCalled: false}, srerr, qerr
}

// touchAfterOwnRunEnded reports whether a touch refused as a bad job came from
// the runner that last ran the job, after that runner had reported how the run
// ended: the job is complete and was last run by it, or is still queued but no
// longer running and was last reserved by it, without the manager having given
// up on it as lost. A runner's touches carry on until its report is done, and a
// touch held up while the manager was down, or sent alongside the report, can
// arrive after it. item is what getij found for the touch, nil if nothing.
func (s *Server) touchAfterOwnRunEnded(cr *clientRequest, item *queue.Item) bool {
	if item == nil {
		jobs, err := s.db.retrieveCompleteJobsByKeys([]string{cr.key()})

		return err == nil && len(jobs) == 1 && jobs[0].ReservedBy == cr.ClientID
	}

	job, ok := item.Data().(*Job)
	if !ok {
		return false
	}

	job.RLock()
	defer job.RUnlock()

	return job.ReservedBy == cr.ClientID && job.FailReason != FailReasonLost
}

// touchJob updates the job's TTR and routes its lost->running count and, when
// applyLive, any live subscription snapshot through the single transition
// chokepoint.
func (s *Server) touchJob(ctx context.Context, cr *clientRequest, item *queue.Item, job *Job,
	lost, applyLive bool) (string, string) {
	var srerr, qerr string

	// else, update the job's ttr
	if err := s.q.Touch(item.Key); err != nil {
		srerr = ErrInternalError
		qerr = err.Error()
	}

	var counts []countContribution

	if srerr == "" && lost {
		counts = append(counts, s.recoverLostTouchedJob(job))
	}

	// route both projections through the single chokepoint: the lost -> running
	// count (if recovering a lost job) and the live subscription update (if a
	// snapshot is present). The two are independently conditioned, but pairing
	// them here makes it impossible to record one without considering the other.
	// No lock is held here (q.Touch released queue.mutex), and the emitter
	// helpers manage their own job/subscription locking.
	var emitLive func()
	if applyLive {
		emitLive = func() { s.emitLiveTouchSnapshot(ctx, cr, job, srerr) }
	}

	s.emitJobTransition(0, counts, emitLive)

	return srerr, qerr
}

// emitLiveTouchSnapshot applies any live status snapshot from a touch request to
// job and enqueues a subscription update, unless the touch failed or live touch
// updates are disabled/absent.
func (s *Server) emitLiveTouchSnapshot(ctx context.Context, cr *clientRequest, job *Job, srerr string) {
	if srerr != "" || !s.liveJTouchEnabled() || !liveSnapshotPresent(cr.JobEndState) {
		return
	}

	applyLiveSnapshot(job, cr.JobEndState)

	// Building the subscription update decompresses the job's stdout/stderr and
	// enqueues a per-job update; that is wasted work when no client is subscribed
	// to receive per-job updates (the common case - every touch would otherwise
	// pay it). Skip it via the same idle fast-path the change-callback delivery
	// path uses, so a touch with no subscribers stays cheap. The absolute web UI
	// status counts are maintained separately and are unaffected.
	if !s.hasAnyClientSubscriptions() {
		return
	}

	update, err := jobUpdateFromLiveJob(job)
	if err != nil {
		clog.Warn(ctx, "failed to build live subscription update", "err", err)
	} else {
		s.enqueueSubscriptionUpdate(update, false)
	}
}

// recoverLostTouchedJob clears a lost job's lost state on touch and returns the
// lost->running count contribution to record.
func (s *Server) recoverLostTouchedJob(job *Job) countContribution {
	job.Lock()
	job.Lost = false
	job.EndTime = time.Time{}
	repGroup := job.RepGroup
	job.Unlock()

	// our changed callback won't be called, so this lost -> running transition's
	// count is recorded via the chokepoint, which broadcasts it as a jstateCount
	// delta (statusCaster derives the "+all+" aggregate from the contribution).
	return countContribution{from: JobStateLost, to: JobStateRunning, repGroup: repGroup, n: 1}
}

// handleArchive removes a successfully completed job from the queue, rpl and
// the store's live jobs, and adds it to the store's history.
func (s *Server) handleArchive(ctx context.Context, cr *clientRequest) (*serverResponse, string, string) {
	// remove the job from the queue, rpl and live jobs and add to history.
	// getijForReport accepts the owner's successful archive while the item
	// is in ANY in-flight sub-queue (Run, or Delay/Ready after a busy manager
	// speculatively released it) - not just Run - so a completed job's result is
	// not discarded and re-run. A job that is already gone-and-complete is handled
	// idempotently (jobAlreadyComplete), a new owner yields ErrMustReserve
	// (new-run-wins) and a missing item during recovery yields ErrRecovering.
	item, job, srerr := s.getijForReport(cr, itemIsInFlight)
	if srerr != "" {
		if srerr == ErrBadJob && s.jobAlreadyComplete(cr.key()) {
			return nil, "", "" // idempotent: the job is already archived/complete
		}

		return nil, srerr, ""
	}

	key, rgroup, sgroup, srerr := markJobComplete(job, item, cr.JobEndState, s.limiter, cr.ClientID)
	if srerr != "" {
		return nil, srerr, ""
	}

	s.forgetCompletedRunnerHold(job)

	return s.archiveCompletedJob(ctx, job, key, rgroup, sgroup)
}

// markJobComplete applies a successfully exited job's terminal state and marks it
// complete under lock, returning its key, rep group and scheduler group (or an
// Err* string if it cannot be completed). It does NOT gate on the queue item
// state or job.State - that item/ownership gating is done by getijForReport at
// the call site (handleArchive). It validates the owner (the optional
// expectedReservedBy must still hold the run the job's queue item is on, see
// Job.runHeldByLocked, else ErrMustReserve) and the end state
// (canCompleteFromEndState, else ErrBadRequest); on success it applies the end
// state, sets State to JobStateComplete and clears FailReason, but deliberately
// does NOT clear job.Lost (see the inline comment) so a parked-lost job's later
// removal is counted lost->complete.
func markJobComplete(job *Job, item *queue.Item, endState *JobEndState,
	lim *limiter.Limiter, expectedReservedBy ...uuid.UUID,
) (key, rgroup, sgroup, srerr string) {
	job.Lock()
	defer job.Unlock()

	if len(expectedReservedBy) > 0 && !job.runHeldByLocked(expectedReservedBy[0], item.Stats()) {
		return "", "", "", ErrMustReserve
	}

	if !job.canCompleteFromEndState(endState) {
		return "", "", "", ErrBadRequest
	}

	job.applySuccessfulEndStateLocked(endState, lim)
	job.State = JobStateComplete
	job.FailReason = ""
	// a complete job needs no record of whose releases of it were applied, and
	// its complete record must name no runner (see Job.ReleasedBy).
	job.ReleasedBy = nil
	// until archiveCompletedJob has finished with it, this completion holds the
	// job in the run queue (see Job.archivePendingLocked).
	job.archivesPending++
	// deliberately do NOT clear job.Lost here. A job parked Lost (Lost==true in
	// SubQueueRun) is held as `lost` by the web-UI counter; the change-callback
	// chokepoint (changeCallbackCounts) reads job.Lost at removal time to decide
	// whether this exit from the run queue is from the running or the lost bucket.
	// Clearing it before archiveCompletedJob's s.q.Remove would make the removal
	// count running->complete, whose running decrement clamps to nothing and
	// leaves a stale lost:1 that reappears as a phantom lost bar on refresh. We
	// therefore leave Lost set through the removal (exactly as removeDeletableJobs
	// leaves it for a lost job being deleted), so the removal counts lost->complete.
	// Lost is only ever surfaced when State==Running (see buildJStatus), so a
	// Complete job carrying Lost==true is invisible everywhere else.

	return job.Key(), job.RepGroup, job.schedulerGroup, ""
}

func (j *Job) canCompleteFromEndState(endState *JobEndState) bool {
	return endState != nil && endState.Exited && endState.Exitcode == 0 &&
		!j.StartTime.IsZero() && !endState.EndTime.IsZero()
}

func (j *Job) applySuccessfulEndStateLocked(endState *JobEndState, lim *limiter.Limiter) {
	j.decrementLimitGroupsLocked(lim)
	j.Exited = true
	j.Exitcode = endState.Exitcode
	j.PeakRAM = endState.PeakRAM
	j.PeakDisk = endState.PeakDisk
	j.CPUtime = endState.CPUtime
	j.EndTime = endState.EndTime
	j.setActualCwd(endState.Cwd)

	// a successful job keeps no output, including any live tail from a touch.
	j.StdOutC = nil
	j.StdErrC = nil
}

// archiveCompletedJob persists a completed job to history and
// removes it from the live queue and lookups. It releases the hold on the run
// queue that markJobComplete took only once it has finished, so the job cannot
// time out and be handed to another runner while its archive waits on a slow
// commit. If the write fails, the hold is released all the same: the job is left
// Exited in the run queue, where its runner's retry can still archive it and a
// TTR expiry releases it to be run again if none does.
//
// A runner whose archive request timed out on a stalled commit sends it again,
// so two archives of one completion can be in flight at once. Whichever is
// written second writes nothing (see Job.archivedEndTime), and does nothing to
// the queue, since by then an add may have made the job run again from the first
// one's record; it succeeds, the first having committed the completion, instead
// of handing the runner an internal error to retry.
//
// A job marked to run again once its run ends, because a dep group it depends on
// gained a member while it ran (see running_dependent.go), is recorded complete
// but stays live, and the last of its completion's archives to finish sends it
// back to wait on its dependencies. It does so even if its own write failed:
// the run is superseded by the one to come, so it is not left for a retry to
// archive.
func (s *Server) archiveCompletedJob(ctx context.Context, job *Job, key, rgroup, sgroup string) (
	*serverResponse, string, string,
) {
	outcome, err := s.db.archiveCompletion(key, job)

	return s.finishArchive(ctx, job, key, rgroup, sgroup, outcome, err)
}

// finishArchive is archiveCompletedJob once its write has returned: the job's
// queue item, dep group memberships and rep group lookup are dealt with, as the
// write's outcome requires. Only a write that removed the job from the live
// jobs removes its item, and then only if the item is still this job's and the
// job has not been marked to run again since the write (the mark keeps the item
// in the run queue, so the mark and this decision cannot interleave): its
// dependants then keep waiting on it, as they do when the write keeps it live.
// Once the item is removed, an add can bring the job back before its memberships
// and rep group lookup are dropped; cleanUpArchived keeps what that add
// registers (see bringback.go).
func (s *Server) finishArchive(ctx context.Context, job *Job, key, rgroup, sgroup string,
	outcome archiveOutcome, err error) (*serverResponse, string, string) {
	if archiveCommittedHook != nil {
		archiveCommittedHook(key)
	}

	removed, from, errr := s.removeArchivedItem(ctx, job, key, outcome)

	if job.endArchive() {
		s.requeueRerun(ctx, job, key, sgroup)
	}

	switch {
	case err != nil:
		return nil, ErrDBError, err.Error()
	case errr != nil:
		return nil, ErrInternalError, errr.Error()
	case !removed:
		return nil, "", ""
	}

	if archiveRemovedHook != nil {
		archiveRemovedHook(key)
	}

	// this job is no longer live, so it is no longer a live member of its
	// dep groups; any group it was the last live member of now has nothing left
	// to wait for. It is after the archive and the q.Remove, not before, because a
	// group's waiters must not be promoted until the job they waited for has
	// really completed and left the queue. An add may bring it back in the
	// meantime, so this is ordered against that (see bringback.go).
	s.cleanUpArchived(ctx, key, rgroup)
	clog.Debug(ctx, "completed job", "key", key, "cmd", job.loggableCmd(), "schedGrp", sgroup)
	s.giveBackArchivedItem(ctx, sgroup, from)

	return nil, "", ""
}

// giveBackArchivedItem updates the scheduler group count for an archived job
// whose item was removed from the given state. Only a run's own archive gives
// back its runner. A late archive of a run the manager already released must not
// give it back again, since the release did when it took the item out of run:
// an item in delay was never counted again, while one in ready was counted by
// the last scheduling pass, so it recounts at once rather than leave a runner to
// be spawned for nothing.
func (s *Server) giveBackArchivedItem(ctx context.Context, sgroup string, from queue.ItemState) {
	switch from {
	case queue.ItemStateRun:
		s.decrementGroupCount(ctx, sgroup, 1)
	case queue.ItemStateReady:
		s.triggerReadyAddedCallback(ctx)
	default:
	}
}

// removeArchivedItem is finishArchive's removal of the job's queue item, if the
// outcome of its archive's write calls for it, which reports whether it removed
// it, and the state it removed it from. An item already gone is not an error,
// as there is then nothing left to remove.
func (s *Server) removeArchivedItem(ctx context.Context, job *Job, key string,
	outcome archiveOutcome) (removed bool, from queue.ItemState, err error) {
	if outcome != archiveRemovedLive {
		return false, "", nil
	}

	removed, err = s.q.RemoveUnlessState(ctx, key, func(data any, state queue.ItemState) bool {
		from = state

		return data != job || job.rerunAfterRun()
	})
	if queueErrorIs(err, queue.ErrNotFound) {
		err = nil
	}

	if !removed {
		from = ""
	}

	return removed, from, err
}

// handleRelease moves a job from the run queue to the delay queue, or buries it
// (if forceBury, or it has failed too many times). It does not return until the
// job's new state is on disk.
//
// The runner moves on to other jobs as soon as its release or bury is
// acknowledged. A manager that acknowledged first and then died before the
// queued write drained came back with the job's start record: recovery parked
// it in Run as running, and since the runner's pid was still alive it was never
// confirmed dead and never re-run (.docs/bugfixes/260930-release-durability.md).
// As for handleStart, this costs a place in a wal batch, not a sync per
// release, and a failed write is answered with ErrInternalError, which the
// runner re-sends; after a restart that is accepted, since the reservation and
// start it follows are durable.
//
// The wait is unbounded, as the start's is: the client's request timeout already
// bounds how long the runner waits before it re-sends, and a bounded wait that
// expired here could only answer with an error the runner would re-send anyway.
func (s *Server) handleRelease(ctx context.Context, cr *clientRequest, forceBury bool,
	failMsg string) (*serverResponse, string, string) {
	// getijForReport accepts the owner's release/bury report while the item is in
	// ANY in-flight sub-queue (Run, or Delay/Ready/Dependent after the manager
	// released it) - not just Run - mirroring handleArchive, so a
	// genuine failure report is applied rather than discarded and the job re-run.
	// A job that is already gone-and-complete is handled idempotently
	// (jobAlreadyComplete), as is a re-send of a report the manager already
	// applied (handleReportAlreadyApplied). Otherwise a new owner yields
	// ErrMustReserve (new-run-wins). A terminal (e.g. a winning
	// double-reservation runner already buried it) or otherwise-gone item yields
	// ErrBadJob, which lands in the client's give-up set so the losing runner
	// abandons the dead reservation promptly instead of looping for the full 24h
	// retryTime (reliable2 D1); a missing item during recovery yields
	// ErrRecovering.
	_, job, srerr := s.getijForReport(cr, itemIsReleasable)
	if srerr != "" {
		if srerr == ErrBadJob && s.jobAlreadyComplete(cr.key()) {
			return nil, "", "" // idempotent: the job is already terminal
		}

		if srerr == ErrBadJob || srerr == ErrMustReserve {
			return s.handleReportAlreadyApplied(ctx, cr, srerr, failMsg)
		}

		return nil, srerr, ""
	}

	if releaseReportAcceptedHook != nil {
		releaseReportAcceptedHook(job.Key())
	}

	if cr.JobEndState == nil {
		cr.JobEndState = &JobEndState{}
	}

	errq := s.releaseJob(ctx, job, releaseReport{
		endState:     cr.JobEndState,
		failReason:   cr.failReason(),
		attempted:    cr.Attempted,
		forceStorage: true,
		forceBury:    forceBury,
		durable:      true,
		reporter:     cr.ClientID,
	})
	if errors.Is(errq, errReleaseReporterSupplanted) {
		return s.handleReportAlreadyApplied(ctx, cr, ErrMustReserve, failMsg)
	}

	if errq != nil {
		clog.Warn(ctx, failMsg, "err", errq)

		return nil, ErrInternalError, errq.Error()
	}

	return nil, "", ""
}

// handleReportAlreadyApplied answers a release or bury report that handleRelease
// refused with the given refusal, ErrBadJob or ErrMustReserve. If the manager
// already applied a report of this client's on the job, this is a re-send of it,
// such as after the first request timed out on a slow commit, or was applied
// just before the manager crashed and so was never answered. The job may since
// have been buried by that report, or run again by another runner, which may
// still be running it, or have released or buried it too. Rather than the
// refusal, on which the runner gives up at once and reports a failure it does
// not have, the re-send is acknowledged and changes nothing, as releaseJob does
// for a re-send while the job waits to run again.
//
// The manager knows it applied a client's report if the job names that client
// in its ReleasedBy, which survives a restart, or, for a job its runner buried
// under an older manager, if it is buried and still reserved by that client
// (see Job.reportAppliedFor). A client that never held the job, or whose last
// run of it the manager released itself without its report being applied,
// gets the refusal.
//
// The acknowledgement waits until the whole job is on disk, written again after
// the applied report, as releaseJob does for a redundant release; otherwise a
// crash could still lose the report the runner was told was kept. That holds for
// a job another runner is running too: if the applied report's own write had
// failed, a write of the job's run state alone would not carry it.
func (s *Server) handleReportAlreadyApplied(ctx context.Context, cr *clientRequest, refusal,
	failMsg string) (*serverResponse, string, string) {
	item, err := s.q.Get(cr.key())
	if err != nil {
		return nil, refusal, ""
	}

	job, ok := item.Data().(*Job)
	if !ok || !job.reportAppliedFor(cr.ClientID, item.Stats().State) {
		return nil, refusal, ""
	}

	if errw := s.db.updateJobAfterChangeDurable(job); errw != nil {
		clog.Warn(ctx, failMsg, "err", errw)

		return nil, ErrInternalError, errw.Error()
	}

	return nil, "", ""
}

// handleKick moves the keyed jobs from the bury queue to the ready queue. Unlike
// the other j* methods the client need not be the reserver and there is no
// "in run queue" test.
func (s *Server) handleKick(ctx context.Context, cr *clientRequest) (*serverResponse, string, string) {
	if cr.Keys == nil {
		return nil, ErrBadRequest, ""
	}

	var jobs []*Job

	for _, key := range cr.Keys {
		item, err := s.q.Get(key)
		if err != nil || item.Stats().State != queue.ItemStateBury {
			continue
		}

		if job, ok := item.Data().(*Job); ok {
			jobs = append(jobs, job)
		}
	}

	return &serverResponse{Existed: s.kickJobs(ctx, jobs)}, "", ""
}

// handleDelete removes the keyed non-running jobs from the queue and the
// store's live jobs.
func (s *Server) handleDelete(ctx context.Context, cr *clientRequest) (*serverResponse, string, string) {
	// remove the jobs from the bury/delay/dependent/ready queue and the live
	// jobs
	if cr.Keys == nil {
		return nil, ErrBadRequest, ""
	}

	jobs := s.nonRunningJobsByKeys(cr.Keys)

	deleted := s.deleteJobs(ctx, jobs)
	clog.Debug(ctx, "deleted jobs", "count", len(deleted))

	return &serverResponse{Existed: len(deleted)}, "", ""
}

// nonRunningJobsByKeys returns the jobs for the given keys that are present in
// the queue and not currently running.
func (s *Server) nonRunningJobsByKeys(keys []string) []*Job {
	var jobs []*Job

	for _, key := range keys {
		item, err := s.q.Get(key)
		if err != nil || item == nil || item.Stats().State == queue.ItemStateRun {
			continue
		}

		if job, ok := item.Data().(*Job); ok {
			jobs = append(jobs, job)
		}
	}

	return jobs
}

// handleKill sets killCalled on the keyed jobs (changing the behaviour of a
// subsequent touch). As per jkick the client need not be the reserver, but the
// "in run queue" test still applies.
func (s *Server) handleKill(ctx context.Context, cr *clientRequest) (*serverResponse, string, string) {
	if cr.Keys == nil {
		return nil, ErrBadRequest, ""
	}

	killable := 0

	for _, jobkey := range cr.Keys {
		k, err := s.killJob(ctx, jobkey)
		if err != nil {
			continue
		}

		if k {
			killable++
		}
	}

	clog.Debug(ctx, "killed jobs", "count", killable)

	return &serverResponse{Existed: killable}, "", ""
}

// handleModify modifies the keyed non-running jobs. The server is paused while
// modifying to avoid racing jobs that become running mid-modification, and
// resumed afterwards.
func (s *Server) handleModify(ctx context.Context, cr *clientRequest) (*serverResponse, string, string) {
	// modify jobs in the bury/delay/dependent/ready queue and the live jobs
	if cr.Keys == nil {
		return nil, ErrBadRequest, ""
	}

	if validationErr, invalid := cr.Modifier.validationError(); invalid {
		return nil, validationErr.Err, validationErr.Item
	}

	// to avoid race conditions with jobs that are currently pending, but become
	// running in the middle of us trying to modify them, we first pause the
	// server, and resume it afterwards
	if srerr, qerr, ok := s.pauseForModify(ctx); !ok {
		return nil, srerr, qerr
	}

	modified, srerr, qerr := s.modifyJobs(ctx, cr)

	// now resume the server again
	resumed, err := s.Resume(ctx)
	switch {
	case err != nil:
		clog.Error(ctx, err.Error())
	case resumed:
		clog.Debug(ctx, "modify completed, resumed server", "count", len(modified))
	default:
		clog.Debug(ctx, "modify completed", "count", len(modified))
	}

	return &serverResponse{Modified: modified}, srerr, qerr
}

// pauseForModify pauses the server before a modify. ok is false (with error
// strings set) only if pausing failed.
func (s *Server) pauseForModify(ctx context.Context) (string, string, bool) {
	paused, err := s.Pause()
	if err != nil {
		return serverErrString(err), err.Error(), false
	}

	if paused {
		clog.Debug(ctx, "modify requested, paused server")
	} else {
		clog.Debug(ctx, "modify requested")
	}

	return "", "", true
}

// modifyJobs applies cr.Modifier to the keyed non-running jobs, persisting the
// changes and preparing the modified ready jobs again, and returns the old->new
// key mapping plus any error strings.
func (s *Server) modifyJobs(ctx context.Context, cr *clientRequest) (map[string]string, string, string) {
	s.modifyMutex.Lock()
	defer s.modifyMutex.Unlock()

	toModifyJobs, toModifyKeys := s.collectModifiableJobs(cr.Keys)

	modified, err := cr.Modifier.Modify(toModifyJobs, s)
	if err != nil {
		return modified, serverErrString(err), err.Error()
	}

	if len(modified) == 0 {
		return modified, "", ""
	}

	var toModify []*Job

	for _, old := range modified {
		if job := toModifyKeys[old]; job != nil {
			toModify = append(toModify, job)
		}
	}

	s.persistModifiedJobs(ctx, cr, modified, toModify)
	s.prepareModifiedJobs(ctx, toModify)

	return modified, "", ""
}

// collectModifiableJobs returns the non-running jobs for the given keys, along
// with a key->job map for the originally requested keys.
func (s *Server) collectModifiableJobs(keys []string) ([]*Job, map[string]*Job) {
	var toModifyJobs []*Job

	toModifyKeys := make(map[string]*Job)

	for _, jobkey := range keys {
		item, err := s.q.Get(jobkey)
		if err != nil || item == nil || item.Stats().State == queue.ItemStateRun {
			continue
		}

		job, ok := item.Data().(*Job)
		if !ok {
			continue
		}

		toModifyJobs = append(toModifyJobs, job)
		toModifyKeys[jobkey] = job
	}

	return toModifyJobs, toModifyKeys
}

// persistModifiedJobs stores changed limit groups, updates changed keys in the
// queue and rpl lookup, and persists the modifications to the database.
func (s *Server) persistModifiedJobs(ctx context.Context, cr *clientRequest,
	modified map[string]string, toModify []*Job) {
	// additional handling of changed limit groups
	if cr.Modifier.LimitGroupsSet {
		limitGroups := make(map[string]*limiter.GroupData)

		for _, job := range toModify {
			// handleUserSpecifiedJobLimitGroups rewrites job.LimitGroups (and
			// invalidates the job's memoised derived scheduler-group strings), so
			// the job's lock must be held, as its own docs and the equivalent REST
			// path (storeModifiedLimitGroups) require.
			job.Lock()
			s.handleUserSpecifiedJobLimitGroups(job, limitGroups)
			job.Unlock()
		}

		if err := s.storeLimitGroups(limitGroups); err != nil {
			clog.Error(ctx, "failed to store limit groups", "err", err)
		}
	}

	// a new key may be that of a job whose archive is cleaning up (see
	// bringback.go).
	rekeyed := rekeyedKeys(modified)
	s.holdBringBacks(rekeyed)

	defer s.releaseBringBacks(ctx, rekeyed)

	if modifyAppliedHook != nil {
		modifyAppliedHook()
	}

	s.changeModifiedJobKeys(ctx, modified, toModify)

	if len(toModify) > 0 {
		s.persistModifiedJobsToDB(ctx, cr, modified, toModify)
	}
}

// changeModifiedJobKeys applies the modified jobs' key changes to the queue and
// the rpl lookup.
func (s *Server) changeModifiedJobKeys(ctx context.Context, modified map[string]string, toModify []*Job) {
	// update changed keys in the queue and in our rpl lookup
	keyToRP := make(map[string]string)
	for _, job := range toModify {
		keyToRP[job.Key()] = job.RepGroup
	}

	s.rpl.Lock()
	defer s.rpl.Unlock()

	for newKey, oldKey := range modified {
		if oldKey == newKey {
			continue
		}

		if errc := s.q.ChangeKey(oldKey, newKey); errc != nil {
			clog.Error(ctx, "failed to change a job key in the queue", "err", errc)
		}

		rp := keyToRP[newKey]
		s.rpl.Delete(rp, oldKey)
		s.rpl.Add(rp, newKey)
	}
}

// persistModifiedJobsToDB writes the modified jobs to the database's live jobs
// and, if dependencies or priority changed, reflects that in the queue too.
func (s *Server) persistModifiedJobsToDB(ctx context.Context, cr *clientRequest,
	modified map[string]string, toModify []*Job) {
	oldKeys := make([]string, len(toModify))
	for i, job := range toModify {
		oldKeys[i] = modified[job.Key()]
	}

	if errm := s.db.modifyLiveJobs(ctx, oldKeys, toModify); errm != nil {
		clog.Error(ctx, "job modification in database failed", "err", errm)

		return
	}

	// this is above the DependenciesSet || PrioritySet guard below because a
	// DepGroups-only modification never passes that guard, and that is exactly
	// the case that must not wedge a group's waiters.
	s.rekeyDepGroupMembershipForModifiedJobs(ctx, oldKeys, toModify)

	if !cr.Modifier.DependenciesSet && !cr.Modifier.PrioritySet {
		return
	}

	// if we're changing the jobs these jobs are dependant upon or their
	// priority, that must be reflected in the queue as well
	for _, job := range toModify {
		s.reflectModifiedJobInQueue(ctx, job)
	}
}

// reflectModifiedJobInQueue updates a modified job's dependencies in the queue.
func (s *Server) reflectModifiedJobInQueue(ctx context.Context, job *Job) {
	deps, waitingForDepGroups, depErr := job.Dependencies.dependencyKeys(s.db, s.depGroups)
	if depErr != nil {
		clog.Error(ctx, "failed to get job dependencies", "err", depErr)

		return
	}

	job.setWaitingForDepGroups(waitingForDepGroups)

	err := s.q.Update(
		ctx, job.Key(), job.getSchedulerGroup(), job, job.Priority,
		0*time.Second, s.itemTTRDuration(), deps,
	)
	if err != nil {
		clog.Error(ctx, "failed to modify a job in the queue", "err", err)
	}
}

// handleGetByKeys gets jobs by their keys (which come from their Cmds & Cwds).
func (s *Server) handleGetByKeys(ctx context.Context, cr *clientRequest) (*serverResponse, string, string) {
	if cr.Keys == nil {
		return nil, ErrBadRequest, ""
	}

	jobs, srerr, qerr := s.getJobsByKeys(ctx, cr.Keys, cr.GetStd, cr.GetEnv)

	return jobsResponse(jobs), srerr, qerr
}

// handleGetByRepGroup gets jobs by their RepGroup.
func (s *Server) handleGetByRepGroup(ctx context.Context, cr *clientRequest) (*serverResponse, string, string) {
	if cr.Job == nil || cr.Job.RepGroup == "" {
		return nil, ErrBadRequest, ""
	}

	// this is the request `wr status -i` makes, and Client.GetByRepGroupMatch's
	// documented contract is to return complete jobs as well as live ones, so it
	// asks for the history. What keeps a caller that can only act on LIVE jobs off
	// that scan is its State filter: `wr suspend`/`wr resume` send
	// JobStateIncomplete, `wr remove`/`wr mod` JobStateDeletable, and any
	// non-complete state stops getDBJobsByRepGroup before it reads the DB.
	opts := repGroupOptions{
		RepGroup:        cr.Job.RepGroup,
		Match:           normalizeRepGroupMatch(cr.RepGroupMatch, cr.Search),
		IncludeComplete: true,
		limitJobsOptions: limitJobsOptions{
			Limit:               cr.Limit,
			State:               cr.State,
			GetStd:              cr.GetStd,
			GetEnv:              cr.GetEnv,
			WaitingForDepGroups: cr.WaitingForDepGroups,
		},
	}

	jobs, srerr, qerr := s.getJobsByRepGroup(ctx, opts)

	return jobsResponse(jobs), srerr, qerr
}

// handleGetRepGroupStatus returns status summaries for a rep group.
func (s *Server) handleGetRepGroupStatus(cr *clientRequest) (*serverResponse, string, string) {
	repGroup := ""
	if cr.Job != nil {
		repGroup = cr.Job.RepGroup
	}

	summaries, srerr, qerr := s.getStatusByRepGroup(repGroupStatusOptions{
		RepGroup:             repGroup,
		Match:                normalizeRepGroupMatch(cr.RepGroupMatch, cr.Search),
		States:               cr.States,
		IncludeComplete:      cr.IncludeComplete,
		IncludeStatusDetails: cr.IncludeStatusDetails,
	})
	if srerr != "" {
		return nil, srerr, qerr
	}

	return &serverResponse{StatusSummaries: summaries}, "", qerr
}

// handleGetIncomplete gets incomplete jobs, optionally filtered by rep group.
func (s *Server) handleGetIncomplete(ctx context.Context, cr *clientRequest) *serverResponse {
	repGroup := ""
	if cr.Job != nil {
		repGroup = cr.Job.RepGroup
	}

	match := normalizeRepGroupMatch(cr.RepGroupMatch, cr.Search)

	jobs := s.getJobsCurrent(ctx, repGroup, match, cr.Limit, cr.State,
		cr.GetStd, cr.GetEnv, cr.WaitingForDepGroups)

	return jobsResponse(jobs)
}

// handleGetRecent gets archived jobs finished within cr.Period.
func (s *Server) handleGetRecent(ctx context.Context, cr *clientRequest) (*serverResponse, string, string) {
	if cr.Period <= 0 {
		return nil, ErrBadRequest, ""
	}

	jobs, srerr, qerr := s.getJobsRecent(ctx, cr.Period, cr.Limit, cr.GetStd, cr.GetEnv)

	return jobsResponse(jobs), srerr, qerr
}

// handleGetLastCompletionTime returns the last completion times for a rep group.
func (s *Server) handleGetLastCompletionTime(cr *clientRequest) (*serverResponse, string, string) {
	if cr.Job == nil || cr.Job.RepGroup == "" {
		return nil, ErrBadRequest, ""
	}

	match := normalizeRepGroupMatch(cr.RepGroupMatch, cr.Search)

	m, srerr, qerr := s.getLastCompletionTimeByRepGroup(cr.Job.RepGroup, match)
	if srerr != "" {
		return nil, srerr, qerr
	}

	return &serverResponse{CompletionTimes: m}, "", qerr
}

// handleGetBadServers returns the current bad servers, optionally confirming
// them dead (and killing their jobs) first.
func (s *Server) handleGetBadServers(ctx context.Context, cr *clientRequest) *serverResponse {
	servers := s.getBadServers()

	if cr.ConfirmDeadCloudServers {
		confirmed, jobs := s.killBadCloudServers(ctx, servers, cr.CloudServerID)

		return &serverResponse{BadServers: confirmed, Jobs: jobs}
	}

	return &serverResponse{BadServers: servers}
}

// handleDestroyCloudHost destroys a named cloud host and returns it plus its
// affected jobs.
func (s *Server) handleDestroyCloudHost(ctx context.Context, cr *clientRequest) (*serverResponse, string, string) {
	if cr.DestroyCloudHost == "" {
		return nil, ErrBadRequest, ""
	}

	server, jobs := s.killCloudServer(ctx, cr.DestroyCloudHost)
	if server == nil {
		return nil, "", ""
	}

	return &serverResponse{BadServers: []*BadServer{server}, Jobs: jobs}, "", ""
}

// handleGetSetLimitGroup gets or sets a limit group and returns its limit.
func (s *Server) handleGetSetLimitGroup(ctx context.Context, cr *clientRequest) (*serverResponse, string, string) {
	if cr.LimitGroup == "" {
		return nil, ErrBadRequest, ""
	}

	limit, serr, err := s.getSetLimitGroup(ctx, cr.LimitGroup)
	if err != nil {
		return nil, serr, err.Error()
	}

	return &serverResponse{Limit: int(limit.LimitForDisplay())}, "", ""
}

// jobsResponse returns a response containing jobs, or nil if there are none.
func jobsResponse(jobs []*Job) *serverResponse {
	if len(jobs) == 0 {
		return nil
	}

	return &serverResponse{Jobs: jobs}
}

// dispatchMethod runs the handler for the client request's method, returning the
// response (if any) and any server/detailed error strings.
//
//nolint:cyclop,gocyclo,funlen // a flat command dispatch switch; each case delegates to a handler
func (s *Server) dispatchMethod(ctx context.Context, cr *clientRequest, drain bool) (
	sr *serverResponse, srerr, qerr string,
) {
	switch cr.Method {
	case requestMethodPing:
		return s.handlePing(), "", ""
	case requestMethodBackupChunk:
		return s.handleBackupChunk(ctx, cr)
	case requestMethodBackupWhole:
		return nil, ErrClientTooOld, ""
	case "pause":
		return s.handlePause(ctx)
	case "resume":
		return s.handleResume(ctx)
	case "drain":
		return s.handleDrain(ctx)
	case "shutdown":
		clog.Debug(ctx, "shutdown requested")
		go s.Stop(ctx, true) // server stop can't complete while this client request is pending

		return nil, "", ""
	case "upload":
		return s.handleUpload(ctx, cr)
	case requestMethodAdd:
		return s.handleAdd(ctx, cr)
	case requestMethodSubscribe:
		return s.handleSubscribe(ctx, cr)
	case requestMethodUnsubscribe:
		return s.handleUnsubscribe(cr)
	case requestMethodWaitForUpdates:
		return s.handleWaitForUpdates(cr)
	case requestMethodReserve:
		// return the next ready job
		return s.handleReserve(ctx, cr, drain)
	case requestMethodStart:
		return s.handleStart(ctx, cr)
	case requestMethodTouch:
		return s.handleTouch(ctx, cr)
	case "jarchive":
		return s.handleArchive(ctx, cr)
	case "jrelease":
		return s.handleRelease(ctx, cr, false, "releaseJob failed")
	case "jbury":
		return s.handleRelease(ctx, cr, true, "releaseJob to bury failed")
	case "jkick":
		return s.handleKick(ctx, cr)
	case "jsuspend":
		// suspend eligible jobs; client doesn't have to be the Reserve() owner
		// and ineligible or missing keys are ignored.
		if cr.Keys == nil {
			return nil, ErrBadRequest, ""
		}

		suspended := s.suspendJobs(ctx, cr.Keys)
		clog.Debug(ctx, "suspended jobs", "count", suspended)

		return &serverResponse{Existed: suspended}, "", ""
	case "jresume":
		// resume suspended jobs; client doesn't have to be the Reserve() owner
		// and ineligible or missing keys are ignored.
		if cr.Keys == nil {
			return nil, ErrBadRequest, ""
		}

		resumed := s.resumeJobs(ctx, cr.Keys)
		clog.Debug(ctx, "resumed suspended jobs", "count", resumed)

		return &serverResponse{Existed: resumed}, "", ""
	case requestMethodDelete:
		return s.handleDelete(ctx, cr)
	case requestMethodModify:
		return s.handleModify(ctx, cr)
	case requestMethodKill:
		return s.handleKill(ctx, cr)
	case requestMethodGetByCmd:
		return s.handleGetByKeys(ctx, cr)
	case requestMethodGetByRepGroup:
		return s.handleGetByRepGroup(ctx, cr)
	case requestMethodGetRepGroupStatus:
		return s.handleGetRepGroupStatus(cr)
	case requestMethodGetIncomplete:
		return s.handleGetIncomplete(ctx, cr), "", ""
	case requestMethodGetRecent:
		return s.handleGetRecent(ctx, cr)
	case requestMethodGetLastCompletion:
		return s.handleGetLastCompletionTime(cr)
	case requestMethodGetBadServers:
		return s.handleGetBadServers(ctx, cr), "", ""
	case "dch":
		return s.handleDestroyCloudHost(ctx, cr)
	case "getsetlg":
		return s.handleGetSetLimitGroup(ctx, cr)
	case requestMethodGetLimitGroups:
		return &serverResponse{LimitGroups: s.limiter.GetLimits()}, "", ""
	default:
		return nil, ErrUnknownCommand, ""
	}
}

// getijForReport resolves the item and job for a runner's FINAL-state report
// (archive/release/bury). Unlike getij(cr, true) it does NOT require the item to
// still be in the Run sub-queue: an exiting runner is the authority on its
// command's outcome, so while it still holds the reservation (job.ReservedBy ==
// cr.ClientID) its report is applied wherever a busy manager has parked the item
// (Run, or Delay after a speculative lost-release), rather than being rejected as
// ErrBadJob and re-run. A report from a client that no longer holds the
// reservation - a genuinely new runner took the job over - is rejected with
// ErrMustReserve (new-run-wins). A missing item is retryable during recovery
// (ErrRecovering) and otherwise ErrBadJob (the caller may still treat an
// already-completed job idempotently via jobAlreadyComplete). A report with no
// client ID is ErrBadRequest, see getij.
//
// accepts says which item states are in flight for this report: itemIsInFlight
// for an archive, and itemIsReleasable for a release or bury, which also takes
// an item the manager put in the dependent sub-queue to wait on new
// dependencies before it runs again.
func (s *Server) getijForReport(cr *clientRequest, accepts func(queue.ItemState) bool) (*queue.Item, *Job, string) {
	key := cr.key()
	if key == "" || cr.ClientID == uuid.Nil {
		return nil, nil, ErrBadRequest
	}

	item, err := s.q.Get(key)
	if err != nil {
		if s.isRecovering() {
			return nil, nil, ErrRecovering
		}

		return nil, nil, ErrBadJob
	}

	// accept a report only for an IN-FLIGHT item: Run (normal, or parked Lost),
	// or waiting to run again after a busy manager speculatively released it. A TERMINAL
	// item (Bury) or any other state is authoritatively "gone/resolved", so we
	// return ErrBadJob and the runner gives up cleanly (D1) instead of looping on
	// an internal release error - and an already-completed job is handled
	// idempotently by the caller via jobAlreadyComplete.
	if !accepts(item.Stats().State) {
		return nil, nil, ErrBadJob
	}

	job, srerr := reservedJob(cr, item)

	return item, job, srerr
}

// jobAlreadyComplete reports whether the keyed job is already in the store's
// history. It makes a runner's archive/release retry idempotent when a busy
// manager processed the first attempt but the response was lost to a client
// timeout: the job is already done, so the caller returns success rather than
// ErrBadJob (which the runner treats as a reason to re-run an already-complete
// job, discarding the work and doubling it up).
func (s *Server) jobAlreadyComplete(key string) bool {
	complete, err := s.db.checkIfComplete(key)

	return err == nil && complete
}

// for the many j* methods in handleRequest, we do this common stuff to get
// the desired item and job. The returned string is one of our Err* constants.
//
// A request with the zero client ID is ErrBadRequest: a job no one has reserved
// has the zero ReservedBy, so such a request would otherwise pass as that job's
// reserver. wr's own clients always send a random one.
func (s *Server) getij(cr *clientRequest, checkRunning bool) (*queue.Item, *Job, string) {
	key := cr.key()
	if key == "" {
		return nil, nil, ErrBadRequest
	}

	item, err := s.q.Get(key)
	if err != nil {
		// the item is not in the queue. During the recovery window a
		// to-be-restored job legitimately misses; report a retryable error so a
		// reconnecting runner retries rather than treating it as a permanent
		// failure (spec B2). Outside recovery this is a real bad job.
		if s.isRecovering() {
			return item, nil, ErrRecovering
		}

		return item, nil, ErrBadJob
	}

	if cr.ClientID == uuid.Nil {
		return item, nil, ErrBadRequest
	}

	if checkRunning && item.Stats().State != queue.ItemStateRun {
		// the item exists but is in the wrong sub-queue: a real state error, not
		// a recovery-timing miss, so it stays ErrBadJob even while recovering.
		return item, nil, ErrBadJob
	}

	job, srerr := reservedJob(cr, item)

	return item, job, srerr
}

func (s *Server) liveJTouchEnabled() bool {
	s.ssmutex.RLock()
	defer s.ssmutex.RUnlock()

	return s.ServerInfo != nil && s.ServerInfo.WebPort != ""
}

func (s *Server) itemStateToJobState(itemState queue.ItemState, lost bool) JobState {
	state := itemsStateToJobState[itemState]
	if state == "" {
		state = JobStateUnknown
	} else if state == JobStateReserved && lost {
		state = JobStateLost
	}

	return state
}

// setItemDelay is called when a job is reserved, and sets the item's delay to
// a value based on a backoff. Returns the delay that was set.
func (s *Server) setItemDelay(ctx context.Context, key string, maxRetries, untilBuried uint8) time.Duration {
	delay := calculateItemDelay(int(maxRetries)-int(untilBuried)+1, s.timings.ReleaseDelayMin)

	errd := s.q.SetDelay(key, delay)
	if errd != nil {
		clog.Warn(ctx, "reserve queue SetDelay failed", "err", errd)
	}

	return delay
}

// for the many get* methods in handleRequest, we do this common stuff to get
// an item's job from the in-memory queue formulated for the client.
func (s *Server) itemToJob(ctx context.Context, item *queue.Item, getStd bool, getEnv bool) *Job {
	return s.itemToJobIfAdmitted(ctx, item, getStd, getEnv, nil)
}

// copyJobForClient returns a copy of sjob (which must be read-locked) with the
// given state, suitable for sending to a client. The requirements are deep
// copied because the server mutates the original's.
//
//nolint:funlen // a flat field-by-field copy of the many-fielded Job struct
func copyJobForClient(sjob *Job, state JobState) *Job {
	req := &scheduler.Requirements{}
	*req = *sjob.Requirements // copy reqs since server changes these, avoiding a race condition

	return &Job{
		RepGroup:              sjob.RepGroup,
		ReqGroup:              sjob.ReqGroup,
		Group:                 sjob.Group,
		LimitGroups:           sjob.LimitGroups,
		LimitGroupsForDisplay: sjob.LimitGroupsForDisplay,
		Modules:               sjob.Modules,
		DepGroups:             sjob.DepGroups,
		Cmd:                   sjob.Cmd,
		Cwd:                   sjob.Cwd,
		CwdMatters:            sjob.CwdMatters,
		ChangeHome:            sjob.ChangeHome,
		ActualCwd:             sjob.ActualCwd,
		Requirements:          req,
		Override:              sjob.Override,
		Priority:              sjob.Priority,
		Retries:               sjob.Retries,
		DelayTime:             sjob.DelayTime,
		NoRetriesOverWalltime: sjob.NoRetriesOverWalltime,
		PeakRAM:               sjob.PeakRAM,
		PeakDisk:              sjob.PeakDisk,
		Exited:                sjob.Exited,
		Exitcode:              sjob.Exitcode,
		FailReason:            sjob.FailReason,
		StartTime:             sjob.StartTime,
		EndTime:               sjob.EndTime,
		Pid:                   sjob.Pid,
		Host:                  sjob.Host,
		HostID:                sjob.HostID,
		HostIP:                sjob.HostIP,
		CPUtime:               sjob.CPUtime,
		State:                 state,
		Attempts:              sjob.Attempts,
		UntilBuried:           sjob.UntilBuried,
		FailBumpsCleared:      sjob.FailBumpsCleared,
		ModifiedReqs:          cloneRequirements(sjob.ModifiedReqs),
		FailedRunReqs:         cloneRequirements(sjob.FailedRunReqs),
		ReservedBy:            sjob.ReservedBy,
		EnvKey:                sjob.EnvKey,
		EnvOverride:           sjob.EnvOverride,
		Dependencies:          sjob.Dependencies,
		WaitingForDepGroups:   sjob.WaitingForDepGroups,
		Behaviours:            sjob.Behaviours,
		MountConfigs:          sjob.MountConfigs,
		MonitorDocker:         sjob.MonitorDocker,
		WithDocker:            sjob.WithDocker,
		WithSingularity:       sjob.WithSingularity,
		ContainerMounts:       sjob.ContainerMounts,
		ContainerImageUser:    sjob.ContainerImageUser,
		BsubMode:              sjob.BsubMode,
		BsubID:                sjob.BsubID,
	}
}

// clientJobState is the state a client copy of item's job, sjob, which must be
// read-locked, reports.
func (s *Server) clientJobState(item *queue.Item, sjob *Job) JobState {
	state := s.itemStateToJobState(item.State(), sjob.Lost)
	if state == JobStateReserved && !sjob.StartTime.IsZero() {
		state = JobStateRunning
	}

	return state
}

// itemToJobIfAdmitted is itemToJob, except that it returns nil without making
// the (expensive) client copy if the given filter does not admit the job. A nil
// filter admits every job.
func (s *Server) itemToJobIfAdmitted(ctx context.Context, item *queue.Item, getStd bool, getEnv bool,
	filter *liveJobFilter) *Job {
	sjob := item.Data().(*Job) //nolint:errcheck,forcetypeassert // queue only ever stores *Job
	sjob.RLock()

	state := s.clientJobState(item, sjob)

	if !filter.admits(sjob, state) {
		sjob.RUnlock()

		return nil
	}

	// we're going to fill in some properties of the Job and return it to client,
	// but don't want those properties set here for us, so we make a new Job and
	// fill stuff in that
	job := copyJobForClient(sjob, state)

	if state == JobStateDelayed {
		job.ReadyTime = item.ReadyAt()
	}

	if getStd && (state == JobStateReserved || state == JobStateRunning || state == JobStateLost) {
		job.StdErrC = sjob.StdErrC
		job.StdOutC = sjob.StdOutC
	}

	sjob.RUnlock()
	s.jobPopulateStdEnv(ctx, job, getStd, getEnv)

	return job
}

// jobPopulateStdEnv fills in the StdOutC, StdErrC and EnvC values for a Job,
// extracting them from the database.
func (s *Server) jobPopulateStdEnv(ctx context.Context, job *Job, getStd bool, getEnv bool) {
	if !getStd && !getEnv {
		return
	}

	job.Lock()
	defer job.Unlock()

	if getStd && jobCouldHaveStd(job) {
		job.StdOutC, job.StdErrC = s.db.retrieveJobStd(ctx, job.Key())
	}

	if getEnv {
		job.EnvC = s.db.retrieveEnv(ctx, job.EnvKey)
		job.EnvCRetrieved = true
	}
}

func jobCouldHaveStd(job *Job) bool {
	return (job.Exited && job.Exitcode != 0) || job.State == JobStateBuried
}

func (s *Server) subscriptionCatchUpForRegistered(ctx context.Context, id string,
	keys []string, repGroup string,
) ([]*JobUpdate, error) {
	if repGroup == "" {
		return s.subscriptionCatchUp(ctx, keys, repGroup)
	}

	records, _, err := s.subscriptionCatchUpRepGroupRecords(ctx, repGroup)
	if err != nil {
		return nil, err
	}

	update := s.seedRepGroupSubscription(id, records)
	if update == nil {
		return nil, nil
	}

	return []*JobUpdate{update}, nil
}

func (s *Server) subscriptionCatchUp(ctx context.Context, keys []string, repGroup string) ([]*JobUpdate, error) {
	if len(keys) > 0 {
		return s.subscriptionCatchUpByKeys(ctx, keys)
	}

	if repGroup != "" {
		return s.subscriptionCatchUpByRepGroup(ctx, repGroup)
	}

	return nil, nil
}

// reserveWithLimits reserves the next item in the queue (optionally limited to
// the given scheduler group). If (and only if!) a scheduler group was supplied,
// and it is suffixed with limit groups, those limit groups will be incremented.
// On success we reserve and return as normal. On failure, we act as if the
// queue was empty.
func (s *Server) reserveWithLimits(ctx context.Context, group string, wait time.Duration) (*queue.Item, error) {
	limitGroups, wait, ok := s.incrementReserveLimit(ctx, group, wait)
	if !ok {
		return nil, queue.Error{Queue: s.q.Name, Op: "Reserve", Item: "", Err: queue.ErrNothingReady}
	}

	item, err := s.q.Reserve(group, wait)

	s.noteReserveLimitGroups(item, limitGroups)

	return item, err
}

// incrementReserveLimit determines a scheduler group's limit groups and, if any,
// increments their usage before reserving (reducing wait by the time spent).
// ok is false if the limit was reached, in which case the caller should act as
// if the queue were empty.
func (s *Server) incrementReserveLimit(ctx context.Context, group string,
	wait time.Duration) ([]string, time.Duration, bool) {
	if group == "" {
		return nil, wait, true
	}

	limitGroups := s.schedGroupToLimitGroups(group)
	if len(limitGroups) == 0 {
		return limitGroups, wait, true
	}

	// it is better to call Increment before Reserve and possibly use up the
	// limit for up to wait period if there's no item in the queue, than it is to
	// Reserve first and then Release if at the limit, because Releasing causes
	// scheduler churn
	t := time.Now()

	if !s.limiter.Increment(ctx, limitGroups, wait) {
		return limitGroups, wait, false
	}

	return limitGroups, wait - time.Since(t), true
}

// noteReserveLimitGroups updates limit-group accounting after a reserve: it
// decrements the groups if nothing was reserved, otherwise records the
// increment on the reserved job.
func (s *Server) noteReserveLimitGroups(item *queue.Item, limitGroups []string) {
	if len(limitGroups) == 0 {
		return
	}

	if item == nil {
		s.limiter.Decrement(limitGroups)

		return
	}

	if job, ok := item.Data().(*Job); ok {
		job.noteIncrementedLimitGroups(limitGroups)
	}
}

// schedGroupToLimitGroups takes a scheduler group that may be suffixed with
// limit groups (by Job.generateSchedulerGroup()), and returns the extracted
// limit groups.
func (s *Server) schedGroupToLimitGroups(group string) []string {
	parts := strings.Split(group, jobSchedLimitGroupSeparator)
	if len(parts) == schedGroupWithLimitParts {
		return strings.Split(parts[1], jobLimitGroupSeparator)
	}

	return nil
}

// reply to a client.
func (s *Server) reply(m *mangos.Message, sr *serverResponse) (int, error) {
	var encoded []byte

	enc := codec.NewEncoderBytes(&encoded, s.ch)

	err := enc.Encode(sr)
	if err != nil {
		m.Free()

		return 0, err
	}

	m.Body = encoded

	err = s.sock.SendMsg(m)
	if err != nil {
		m.Free()
	}

	return len(encoded), err
}
