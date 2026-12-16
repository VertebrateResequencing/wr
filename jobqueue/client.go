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

// This file contains the functions needed to implement a jobqueue client.

import (
	"bytes"
	"cmp"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/VertebrateResequencing/wr/clog"
	"github.com/VertebrateResequencing/wr/container"
	"github.com/VertebrateResequencing/wr/container/docker"
	"github.com/VertebrateResequencing/wr/fs/local"
	"github.com/VertebrateResequencing/wr/internal"
	"github.com/VertebrateResequencing/wr/internal/mangosreq"
	"github.com/VertebrateResequencing/wr/internal/mangostlstcp"
	"github.com/gofrs/uuid/v5"
	"github.com/kballard/go-shellquote"
	"github.com/moby/moby/client"
	"github.com/shirou/gopsutil/v4/process"
	"github.com/ugorji/go/codec"
	"go.nanomsg.org/mangos/v3"
)

// FailReason* are the reasons for cmd line failure stored on Jobs.
const (
	FailReasonEnv       = "failed to get environment variables"
	FailReasonCwd       = "working directory does not exist"
	FailReasonStart     = "command failed to start"
	FailReasonCPerm     = "command permission problem"
	FailReasonCFound    = "command not found"
	FailReasonCArgs     = "command line too long"
	FailReasonCExit     = "command invalid exit code"
	FailReasonExit      = "command exited non-zero"
	FailReasonRAM       = "command used too much RAM"
	FailReasonDisk      = "ran out of disk space"
	FailReasonTime      = "command used too much time"
	FailReasonDocker    = "could not interact with docker"
	FailReasonAbnormal  = "command failed to complete normally"
	FailReasonLost      = "lost contact with runner"
	FailReasonSignal    = "runner received a signal to stop"
	FailReasonResource  = "resource requirements cannot be met"
	FailReasonMount     = "mounting of remote file system(s) failed"
	FailReasonUpload    = "failed to upload files to remote file system"
	FailReasonKilled    = "killed by user request"
	FailReasonContainer = "container failed to start"
)

// JobCwdEnvVar is the environment variable a run's command finds its Job's own
// Cwd in, when wr gave the run a working directory below that Cwd instead of
// running it in the Cwd itself. `wr add` defaults a new Job's Cwd to it, so that
// a Job added by a Job gets a working directory beside the adding Job's instead
// of inside it.
const JobCwdEnvVar = "WR_JOB_CWD"

// lsfEmulationDir is the name of the directory we store our LSF emulation
// symlinks in.
const lsfEmulationDir = ".wr_lsf_emulation"

// localhost is the name of host we're running on.
const localhost = "localhost"

// terminateGrace is how long we wait after terminating a child process before
// we follow up with a kill signal.
const terminateGrace = 500 * time.Millisecond

// killChildLookupLimit is how long a kill waits for the list of the command's
// child processes before killing the command without it: the command itself
// must always be killed, however long looking for its children takes.
const killChildLookupLimit = 5 * time.Second

// ClientDefaultConnectTimeout is the timeout Connect() (and so
// ConnectWithTokenFile(), ConnectUsingConfig() and client.New()) uses when given
// a timeout that is not positive. It is also the default --timeout of the wr
// add, mod, kill, retry, remove, status, suspend, resume and cloud servers
// commands.
const ClientDefaultConnectTimeout = 120 * time.Second

// defaultConnectTimeout is what Connect() uses for a timeout that is not
// positive: always ClientDefaultConnectTimeout, except in tests that need a
// non-responding manager to time out sooner.
//
//nolint:gochecknoglobals // a test seam; see comment above.
var defaultConnectTimeout = ClientDefaultConnectTimeout

// clientFinalStateTokenRejections is how many consecutive bad token rejections
// of a job's final state update make a runner give up on it; see
// countTokenRejection.
const clientFinalStateTokenRejections = 3

// these global variables are primarily exported for testing purposes; you
// probably shouldn't change them (*** and they should probably be re-factored
// as fields of a config struct...)
//
//nolint:gochecknoglobals // exported tunables, primarily for tests; see comment above.
var (
	ClientTouchInterval                  = 15 * time.Second
	ClientReleaseDelayMin                = 30 * time.Second
	ClientReleaseDelayMax                = 1800 * time.Second
	ClientReleaseDelayStepFactor float64 = 2
	ClientPercentMemoryKill              = 90
	ClientRetryWait                      = 15 * time.Second
	ClientRetryTime                      = 24 * time.Hour
	ClientShutdownTimeout                = 120 * time.Second
	ClientShutdownTestInterval           = 100 * time.Millisecond
	ClientSuggestedPingTimeout           = 10 * time.Millisecond
	ClientMinRequestTimeout              = 60 * time.Second
	RAMIncreaseMin               float64 = 1000
	RAMIncreaseMultLow                   = 2.0
	RAMIncreaseMultHigh                  = 1.3
	RAMIncreaseMultBreakpoint    float64 = 8192
)

const (
	requestMethodStart          = "jstart"
	requestMethodModify         = "jmod"
	requestMethodSubscribe      = "subscribe"
	requestMethodTouch          = "jtouch"
	requestMethodUnsubscribe    = "unsubscribe"
	requestMethodWaitForUpdates = "waitForUpdates"
)

const (
	exitCodeCommandPermission = 126
	exitCodeCommandNotFound   = 127
	exitCodeCommandInvalid    = 128
	exitCodeAbnormal          = 255

	dockerStartFailureExitCode      = 125
	singularityStartFailureExitCode = 255

	// exitCodeUploadFailure is recorded for a job whose command exited zero but
	// whose output could not be uploaded to its writable mount.
	exitCodeUploadFailure = -2
)

const (
	// clientOpExecute is the operation name used in Errors returned by Execute.
	clientOpExecute = "Execute"

	// stdSaverBytes is how many bytes of the head and tail of a command's
	// STDOUT/STDERR we keep.
	stdSaverBytes = 4096

	// executeStopChannelBuffer is the buffer size of the stopTouching and
	// stopChecking channels, which may receive from more than one place.
	executeStopChannelBuffer = 2

	// executeSignalChannelBuffer is the buffer size of the OS signal channel.
	executeSignalChannelBuffer = 5

	// dockerCallTimeout is how long we allow any single docker API call made
	// while monitoring a job's container to take. The moby client sets no HTTP
	// timeout of its own and a runner's job context has no deadline, so without
	// this a docker daemon that accepts connections but never answers blocks
	// its caller for ever: the goroutine that would notice the job has finished
	// stops servicing its stop channel, so a finished job never completes and
	// its runner holds its scheduler slot for ever.
	dockerCallTimeout = 10 * time.Second

	// dockerFailureTolerance is how many consecutive failed docker calls we
	// tolerate before giving up on monitoring a job's container. The job's
	// command runs independently of docker's responsiveness, so it is better to
	// let it finish with incomplete container resource usage than to keep
	// paying dockerCallTimeout on every check.
	dockerFailureTolerance = 3

	// ambiguousContainerMsg is logged when more than one container appeared
	// during a job's run and none of them can be told to be the job's, so that
	// a user wondering why their job reported no container usage can find out
	// why.
	ambiguousContainerMsg = "not monitoring a job's docker container; more than one container appeared while " +
		"it ran and none of them is identifiably the job's, so its usage will be under-reported and no " +
		"container will be killed with the job"

	// checkingReportWait is how long Execute() waits for its resource checking
	// goroutine to confirm that it has stopped before it reports the command's
	// end with the peaks recorded so far. That goroutine can be stuck in a slow
	// read (a /proc walk or a disk walk on a busy node), and a manager being
	// stopped waits only ShutdownRunnerWait for the report: one that misses it
	// leaves a finished job to run again after the restart.
	checkingReportWait = 2 * time.Second

	// checkingFinishTimeout is how long Execute() waits for its resource
	// checking goroutine when that goroutine is killing the command, since the
	// kill's verdict decides how the job is reported. It is a backstop for that
	// kill blocking in something we don't control: a finished job must be able
	// to complete regardless.
	checkingFinishTimeout = 60 * time.Second

	// checkingStillReadingMsg is logged, at info level, when Execute() reports
	// a command's end after checkingReportWait without its resource checking
	// goroutine having stopped, as is routine when that goroutine is in a slow
	// read on a busy node.
	checkingStillReadingMsg = "reporting the command's end without waiting for the resource check in progress"

	// checkingKillAbandonedMsg is logged, at warn level, when Execute() gives up
	// after checkingFinishTimeout on a resource checking goroutine that is
	// killing the command: the kill is stuck.
	checkingKillAbandonedMsg = "gave up waiting for the resource checking goroutine to stop"

	// execSucceededWithProblemsMsg is logged, at warn level, when Execute()
	// archives a command that worked but met other problems along the way, which
	// it cannot return, since it returns nil for a command that worked.
	execSucceededWithProblemsMsg = "command ran OK, but executing it had problem(s)"

	// fusermountRetryDelaySeconds is how long we wait before retrying a mount
	// that failed with "fusermount exited with code 256".
	fusermountRetryDelaySeconds = 5

	// kbPerMB converts between kilobytes and megabytes (bytesPerKB is shared
	// from utils.go).
	kbPerMB = 1024

	// percentDivisor turns a percentage into a fraction of a whole.
	percentDivisor = 100
)

// errGetRecentState is returned by GetRecent when given a non-empty state; it
// only returns complete jobs and does not support a state filter.
var errGetRecentState = errors.New(
	"GetRecent (--recent) only returns complete jobs and does not support a state filter",
)

// errDeadlineType is returned if mangos ever stops reporting one of the
// socket's send or receive deadlines as a time.Duration.
var errDeadlineType = errors.New("socket deadline was not a duration")

// errClientBusy is returned by requestWithinIncludingLockWait when another
// request held the client for the whole of its timeout.
var errClientBusy = errors.New("client busy with another request for the whole timeout")

// errNoFinalStateAttempt is what reportFinalState gives up with if its retry
// budget left it no time to make any attempt.
var errNoFinalStateAttempt = errors.New("no attempt was made to report the final state")

// errChildLookupTimedOut is the error of a kill that stopped waiting for the
// list of its command's child processes.
var errChildLookupTimedOut = errors.New("timed out listing the child processes")

// ErrNoTokenFile is returned by ConnectWithTokenFile when given no path.
var ErrNoTokenFile = errors.New("no token file given")

// ErrResentAddSkippedComplete is returned by an add that was asked to re-add
// complete jobs (ignoreComplete false) when it had to be sent again skipping
// them, and some of its jobs were then complete, so may not have been run
// again (see Add).
var ErrResentAddSkippedComplete = errors.New("add was interrupted and sent again skipping complete jobs; " +
	"some of its jobs are complete and may not have been rerun")

// clientRequestResendTime is the req socket's resend time, long enough that it
// never comes round. mangos resends a request still unanswered after this long
// on the same live connection, and the manager acts on every copy it gets. With
// mangos's one-minute default, a request the manager took over a minute to
// answer was carried out twice whenever the receive deadline was over a minute,
// as it is for a connect timeout over ClientMinRequestTimeout, like the CLI's
// 120s. A request not answered in time fails on its receive deadline instead.
// It is not 0 because mangos reads 0 as also dropping, rather than resending
// once redialled, a request whose connection closed before it was answered,
// which is what lets a request in flight across a manager restart complete.
// An add that re-adds complete jobs is the exception: it is sent with 0 (see
// sendDroppingOnConnectionLossLocked), as sending it again could run a job
// twice.
//
// It is the largest duration rather than a long finite one such as 24h because
// any finite value is a receive deadline (connect timeout) beyond which the
// double execution comes back, and mangos's "wait forever" deadline of 0 is
// beyond all of them. The cost is that mangos replaces a request's resend timer
// without stopping it when it resends after a dropped connection, so that timer
// stays pending for the life of the process instead of firing as a no-op: one
// small timer per request in flight when a connection drops, referencing a
// socket that is either still the Client's or closed, with its messages freed.
const clientRequestResendTime = time.Duration(math.MaxInt64)

const (
	RepGroupMatchExact  RepGroupMatch = "exact"
	RepGroupMatchSubStr RepGroupMatch = "substr"
	RepGroupMatchPrefix RepGroupMatch = "prefix"
	RepGroupMatchSuffix RepGroupMatch = "suffix"
)

// checkingReportOutcome says how checkingRendezvous.awaitReport() ended.
type checkingReportOutcome int

const (
	// checkingStopped means the checking goroutine confirmed that it stopped.
	checkingStopped checkingReportOutcome = iota

	// checkingStillReading means the short wait ended with the goroutine still
	// in a check that had not tried a kill, as a slow read on a busy node
	// routinely is.
	checkingStillReading

	// checkingKillAbandoned means the long wait for a check's kill ended
	// without the goroutine stopping.
	checkingKillAbandoned
)

// AddWarnings describes non-fatal add-time conditions callers may want to
// surface to users.
type AddWarnings struct {
	NeverSeenDepGroups []string
}

// DuplicateRepGroup is how many of an Add's already-complete input jobs had
// last completed under a particular RepGroup other than the one they were being
// added with.
type DuplicateRepGroup struct {
	// RepGroup is the identifier those jobs completed under.
	RepGroup string

	// Count is how many of the Add's input jobs completed under RepGroup.
	Count int

	// LastCompleted is the newest end time amongst those jobs, and is the zero
	// time if none of them recorded one.
	LastCompleted time.Time
}

// DuplicateBreakdown breaks down the input jobs an Add did not add because a
// job with the same key was already known about. The counts are of input jobs,
// so the same command supplied twice in one Add counts twice.
type DuplicateBreakdown struct {
	// Queued is how many were already live in the in-memory queue.
	Queued int

	// Complete is how many had already completed.
	Complete int

	// CompleteSameRepGroup is how many of Complete had previously completed
	// under the RepGroup they were now being added with.
	CompleteSameRepGroup int

	// OtherRepGroups names the RepGroups that the rest of Complete had instead
	// completed under, biggest count first and then by RepGroup.
	OtherRepGroups []DuplicateRepGroup
}

// Total is how many input jobs this accounts for.
func (d DuplicateBreakdown) Total() int {
	return d.Queued + d.Complete
}

// CompleteOtherRepGroups is how many of Complete had only previously completed
// under some other RepGroup, ie. the sum of the OtherRepGroups counts.
func (d DuplicateBreakdown) CompleteOtherRepGroups() int {
	var total int

	for _, group := range d.OtherRepGroups {
		total += group.Count
	}

	return total
}

// AddDuplicates is how many of an Add's input jobs were not added because a job
// with the same key already existed, and - when the server said - why.
type AddDuplicates struct {
	total     int
	breakdown *DuplicateBreakdown
	resent    bool
}

// Total is how many of the Add's input jobs were not added because a job with
// the same key already existed. It is the count the server reported itself, so
// it is right whatever version that server is.
func (a AddDuplicates) Total() int {
	return a.total
}

// Breakdown is why each of Total() was a duplicate, and whether this server
// supplied that breakdown at all: false means only Total() is known.
func (a AddDuplicates) Breakdown() (DuplicateBreakdown, bool) {
	if a.breakdown == nil {
		return DuplicateBreakdown{}, false
	}

	return *a.breakdown, true
}

// NewAddDuplicates pairs the number of duplicates a server reported for an Add
// with that server's breakdown of them, keeping the breakdown only when it
// accounts for exactly that number and has something in it. It is the only way
// to make an AddDuplicates that reports a breakdown, so a total can never come
// from one.
//
// wr has no client/server version handshake, so a manager predating the
// breakdown answers a current client with a total and no breakdown at all; that
// total must still be reported, and its zero breakdown must not be. An Add with
// no duplicates therefore reports no breakdown either, whatever the manager:
// there is nothing to tell apart, and nothing to say.
func NewAddDuplicates(existed int, breakdown DuplicateBreakdown) AddDuplicates {
	dups := AddDuplicates{total: existed}

	if existed > 0 && breakdown.Total() == existed {
		dups.breakdown = &breakdown
	}

	return dups
}

// Resent reports whether the Add may have reached the manager more than once,
// so an earlier copy of this same Add may have added some of the jobs Total()
// counts. That happens when the connection the Add went out on was lost before
// its reply arrived, as when the manager stops mid-Add (it is sent again once
// the client reconnects, skipping complete jobs if it was to re-add them; see
// Add), or when a client that rides out outages sent it
// again after its reply did not arrive in time. Those jobs cannot be told apart
// from identical jobs added by anyone before this Add: they are queued (or, for
// an Add that skips complete jobs, may have completed) either way. Resent can
// also be true when only one copy was acted on.
func (a AddDuplicates) Resent() bool {
	return a.resent
}

func touchEndState(job *Job) *JobEndState {
	return &JobEndState{
		PeakRAM:  job.PeakRAM,
		PeakDisk: job.PeakDisk,
		CPUtime:  job.CPUtime,
		Stdout:   slices.Clone(job.StdOutC),
		Stderr:   slices.Clone(job.StdErrC),
	}
}

func cloneJobEndState(endState *JobEndState) *JobEndState {
	if endState == nil {
		return nil
	}

	clone := *endState
	clone.Stdout = slices.Clone(endState.Stdout)
	clone.Stderr = slices.Clone(endState.Stderr)

	return &clone
}

// clientRequest is the struct that clients send to the server over the network
// to request it do something. (The properties are only exported so the
// encoder doesn't ignore them.)
type clientRequest struct {
	Env                     []byte // compressed binc encoding of []string
	Jobs                    []*Job
	Keys                    []string
	States                  []JobState
	File                    []byte // compressed bytes of file content
	Token                   []byte
	LimitGroup              string
	Method                  string
	SubscriptionID          string
	SchedulerGroup          string
	State                   JobState
	Path                    string // desired path File should be stored at, can be blank
	CloudServerID           string
	FailReason              string
	Host                    string // ADDITIVE wire-only: reserving runner's host (old client sends "")
	SchedulerID             string // ADDITIVE wire-only: reserving runner's scheduler element id (old/non-LSF sends "")
	Job                     *Job
	JobEndState             *JobEndState
	Modifier                *JobModifier
	Limit                   int
	Pid                     int // ADDITIVE wire-only: reserving runner's pid (old client sends 0)
	Timeout                 time.Duration
	Period                  time.Duration
	ClientID                uuid.UUID
	FirstReserve            bool
	Runner                  bool // ADDITIVE wire-only: reserving client is a one-job-at-a-time wr runner (old sends false)
	GetEnv                  bool
	GetStd                  bool
	IgnoreComplete          bool
	IncludeComplete         bool
	IncludeStatusDetails    bool
	Search                  bool
	WaitingForDepGroups     bool
	RepGroupMatch           RepGroupMatch
	ConfirmDeadCloudServers bool
	DestroyCloudHost        string
	ReturnIDs               bool   // when adding jobs, return the IDs of the added jobs
	BackupID                string // the backup to fetch the next chunk of; "" starts one
	BackupOffset            int64  // how many bytes of BackupID the client already has
	BackupCancel            bool   // end BackupID, which the client has given up fetching
	// Attempted is ADDITIVE wire-only: on a release it says the runner actually
	// tried to run the job's Cmd, so the release must spend one of the job's
	// retries even though no start was ever reported (an old client sends false,
	// keeping its pre-existing unbounded-retry behaviour).
	Attempted bool

	// resent is client-side only, never encoded: the request may have reached
	// the manager more than once (see AddDuplicates.Resent).
	resent bool

	// resentSkippingComplete is client-side only, never encoded: an add asked
	// to re-add complete jobs was sent again skipping them (see
	// requestOnceLocked).
	resentSkippingComplete bool
}

// RepGroupMatch controls how RepGroup filters are applied by repgroup-based
// job retrieval calls.
type RepGroupMatch string

// RepGroupMatches reports if jobRepGroup matches repgroup according to match.
func RepGroupMatches(jobRepGroup, repgroup string, match RepGroupMatch) bool {
	switch match {
	case RepGroupMatchSubStr:
		return strings.Contains(jobRepGroup, repgroup)
	case RepGroupMatchPrefix:
		return strings.HasPrefix(jobRepGroup, repgroup)
	case RepGroupMatchSuffix:
		return strings.HasSuffix(jobRepGroup, repgroup)
	default:
		return jobRepGroup == repgroup
	}
}

func (cr *clientRequest) key() string {
	if len(cr.Keys) > 0 {
		return cr.Keys[0]
	}

	if cr.Job != nil {
		return cr.Job.Key()
	}

	return ""
}

func (cr *clientRequest) failReason() string {
	if cr.FailReason != "" || cr.Job == nil {
		return cr.FailReason
	}

	return cr.Job.FailReason
}

type serverContactState struct {
	lost atomic.Bool
}

func (state *serverContactState) recordTouchResult(err error) {
	state.lost.Store(err != nil)
}

func (state *serverContactState) schedulerMemoryFallbackAllowed() bool {
	return !state.lost.Load()
}

// checkingRendezvous lets Execute() wait for its resource checking goroutine to
// confirm that it has stopped.
type checkingRendezvous struct {
	ch          chan bool
	killStarted atomic.Bool
}

// newCheckingRendezvous creates a checkingRendezvous. Its channel is buffered
// so that finished() can never block: await() gives up after a timeout, and an
// unbuffered send would then park the checking goroutine for the lifetime of
// the runner.
func newCheckingRendezvous() *checkingRendezvous {
	return &checkingRendezvous{ch: make(chan bool, 1)}
}

// finished reports that the checking goroutine has stopped. It never blocks: a
// report that the buffer has no room for is dropped, since the buffered one
// says the same thing, and a blocking send would park the caller for the
// lifetime of the runner.
func (r *checkingRendezvous) finished() {
	select {
	case r.ch <- true:
	default:
	}
}

// await waits for finished() to be called, giving up after timeout and
// returning false.
func (r *checkingRendezvous) await(timeout time.Duration) bool {
	select {
	case <-r.ch:
		return true
	case <-time.After(timeout):
		return false
	}
}

// killing notes that the checking goroutine is about to try to kill the
// command.
func (r *checkingRendezvous) killing() {
	r.killStarted.Store(true)
}

// awaitReport is await() for Execute() once it has waited for the command: it
// gives up after reportWait, so that a check stuck in a slow read cannot hold
// up the command's report, unless the checking goroutine has tried a kill,
// whose verdict decides how the job is reported; then it waits up to
// killWait in all. A kill tried after the command was waited for does
// nothing, so one that killing() has not noted by the time the short wait ends
// cannot change the report. It returns which of those waits, if any, gave up.
func (r *checkingRendezvous) awaitReport(reportWait, killWait time.Duration) checkingReportOutcome {
	if r.await(reportWait) {
		return checkingStopped
	}

	if !r.killStarted.Load() {
		return checkingStillReading
	}

	if r.await(killWait - reportWait) {
		return checkingStopped
	}

	return checkingKillAbandoned
}

type executeLiveState struct {
	sync.Mutex
	stdout   *liveTailSaver
	stderr   *liveTailSaver
	cwd      string
	peakRAM  int
	peakDisk int64
	cpuTime  time.Duration
}

func newExecuteLiveState(cwd string, stdout, stderr *liveTailSaver) *executeLiveState {
	return &executeLiveState{
		stdout: stdout,
		stderr: stderr,
		cwd:    cwd,
	}
}

func (state *executeLiveState) updateResources(peakRAM int, peakDisk int64, cpuTime time.Duration) {
	state.Lock()
	defer state.Unlock()

	if peakRAM > state.peakRAM {
		state.peakRAM = peakRAM
	}

	if peakDisk > state.peakDisk {
		state.peakDisk = peakDisk
	}

	if cpuTime > state.cpuTime {
		state.cpuTime = cpuTime
	}
}

func (state *executeLiveState) snapshot() *JobEndState {
	stdout := state.stdout.FlushCompressed()
	stderr := state.stderr.FlushCompressed()

	state.Lock()
	defer state.Unlock()

	return &JobEndState{
		Cwd:      state.cwd,
		PeakRAM:  state.peakRAM,
		PeakDisk: state.peakDisk,
		CPUtime:  state.cpuTime,
		Stdout:   stdout,
		Stderr:   stderr,
	}
}

// pendingStartReport is a post-exec Started() report whose first attempt failed
// transiently, so the server may not yet know that the command is running.
type pendingStartReport struct {
	req           *clientRequest
	serverContact *serverContactState
	stop          chan struct{}
	stopOnce      sync.Once
	settled       atomic.Bool
}

// newPendingStartReport returns a pendingStartReport for req, whose outcomes are
// recorded on serverContact.
func newPendingStartReport(req *clientRequest, serverContact *serverContactState) *pendingStartReport {
	return &pendingStartReport{req: req, serverContact: serverContact, stop: make(chan struct{})}
}

// stopRetrying stops any background retrying of the report. It is safe to call
// more than once, and on a nil pendingStartReport.
func (p *pendingStartReport) stopRetrying() {
	if p == nil {
		return
	}

	p.stopOnce.Do(func() { close(p.stop) })
}

// isSettled reports whether the server has accepted or definitively rejected
// the report.
func (p *pendingStartReport) isSettled() bool {
	return p.settled.Load()
}

// socketDeadline is one of the socket's deadlines, and the value it had before
// requestWithin narrowed it.
type socketDeadline struct {
	option   string
	original time.Duration
}

// adoptLabelledNewContainer adopts the new container that wr started for this
// job, recognised by it carrying container.JobKeyLabel with this job's key,
// and says if it adopted one.
//
// More than one container claiming to be this job's is as ambiguous as none,
// so nothing is adopted then.
//
// jobKey is a Job.Key(), which is a hash and so is never empty; neither this
// nor adoptUnambiguousNewContainer special-cases an empty one, so both agree
// that a container labelled with an empty value is the container of a job
// whose key is empty.
func (dm *dockerMonitor) adoptLabelledNewContainer(newContainers []*container.Container) bool {
	var ours *container.Container

	for _, cntr := range newContainers {
		if key, set := cntr.Label(container.JobKeyLabel); !set || key != dm.jobKey {
			continue
		}

		if ours != nil {
			return false
		}

		ours = cntr
	}

	if ours == nil {
		return false
	}

	dm.containerID = ours.ID

	return true
}

// adoptUnambiguousNewContainer adopts the one new container that could be this
// job's, if exactly one could be.
//
// A container labelled as another job's demonstrably is not this job's, so it
// is not a candidate. If 2 or more candidates remain there is no way to tell
// which is this job's, and adopting the wrong one would charge its usage to
// this job and SIGKILL it with this job - so nothing is adopted, and the
// refusal is latched: a candidate that becomes the only one left later on (its
// rival having exited) is no more identifiable than it was, and adopting it
// would be a coin flip on a kill. A later label match can still win, being the
// one unambiguous answer.
//
// Nothing is logged when there are no candidates at all: this runs on every
// poll of a running job, and "no container yet" is what a job that has not got
// as far as starting its container looks like.
func (dm *dockerMonitor) adoptUnambiguousNewContainer(ctx context.Context, newContainers []*container.Container) {
	if dm.diffAmbiguous {
		return
	}

	var candidates []*container.Container

	for _, cntr := range newContainers {
		if key, set := cntr.Label(container.JobKeyLabel); set && key != dm.jobKey {
			continue
		}

		candidates = append(candidates, cntr)
	}

	if len(candidates) == 1 {
		dm.containerID = candidates[0].ID

		return
	}

	if len(candidates) > 1 {
		dm.diffAmbiguous = true

		clog.Warn(ctx, ambiguousContainerMsg, "container", dm.monitorDocker,
			"candidates", describeContainers(candidates))
	}
}

// describeContainers renders containers as "id[name,name]" values, so that a
// log message can say which containers it could not choose between.
func describeContainers(containers []*container.Container) []string {
	described := make([]string, len(containers))

	for i, cntr := range containers {
		described[i] = cntr.ID + "[" + strings.Join(cntr.Names, ",") + "]"
	}

	return described
}

// execProblem is a problem Execute met besides its command's own outcome, with
// the phrase that introduces it when it follows another error.
type execProblem struct {
	err    error
	phrase string
}

// combineExecOutcomes folds the verdict that unmounting the job's mounts
// reached into the outcome of the command itself.
//
// A command that failed decides its own fate: its fail reason and exit code are
// the more useful ones to report. But a command that worked must not archive as
// a clean success if its output could not be uploaded, since that output is
// gone: the unmount's verdict has to survive to get the job run again.
func combineExecOutcomes(unmount, cmd execOutcome) execOutcome {
	if !unmount.dorelease || cmd.dobury || cmd.dorelease {
		return cmd
	}

	return unmount
}

// execProblems are the problems Execute met besides its command's own outcome,
// in the order it met them.
type execProblems []execProblem

// add records err, if not nil, to be introduced by phrase.
func (p *execProblems) add(err error, phrase string) {
	if err != nil {
		*p = append(*p, execProblem{err: err, phrase: phrase})
	}
}

// resultErr returns the error Execute returns for its job's final outcome: the
// outcome's own error (if any) followed by each of p. A command that worked is
// archived and returns nil, so then p is logged as a warning instead.
func (p execProblems) resultErr(ctx context.Context, job *Job, outcome execOutcome) error {
	err := outcome.myerr
	for _, problem := range p {
		err = appendExecErr(err, problem.err, problem.phrase)
	}

	if !outcome.doarchive || err == nil {
		return err
	}

	clog.Warn(ctx, execSucceededWithProblemsMsg, "cmd", job.loggableCmd(), "err", err)

	return nil
}

// ConnectWithTokenFile is like Connect(), but reads the token from tokenFile,
// the file the manager was configured to write its token to (its
// ServerConfig.TokenFile, which is ManagerTokenFile in wr's config).
//
// Prefer this over Connect() for a long-lived client. A cleanly stopped manager
// deletes its token file, and the next manager started writes a new token to
// it, so a client holding the old token has every request except Ping rejected
// with ErrPermissionDenied. A client made with this function, on such a
// rejection, re-reads tokenFile and, only if it now holds a different token,
// adopts it and sends the rejected request once more. It never retries more
// than once per request, and never if the file is unchanged or unreadable. An
// empty tokenFile path (as opposed to a file with no token in it) returns
// ErrNoTokenFile.
//
// While the manager is down, requests fail as described for Connect(): after
// timeout if they could not be sent, or after the larger of timeout and
// ClientMinRequestTimeout if the manager went after taking them, unless
// RetryWhileManagerUnreachable() was called. An Add in progress when the
// manager stops can be partly applied, and is resent when the client
// reconnects (skipping complete jobs; see Add), so it can then report its own
// jobs as existing. An Add that re-adds complete jobs (ignoreComplete false)
// whose connection is lost is sent again by the client itself, which waits up
// to that larger time for a new connection and then up to it again for the
// reply, so it can take up to twice as long before failing;
// AddDuplicates.Resent, from AddWithDuplicates, says when that may have
// happened. A subscription (as used by AddAndWait) keeps trying to reconnect
// for the manager's RetryTime. The client package's Scheduler uses such a
// client and rides out outages; its package doc describes how.
func ConnectWithTokenFile(addr, caFile, certDomain, tokenFile string, timeout time.Duration) (*Client, error) {
	if tokenFile == "" {
		return nil, ErrNoTokenFile
	}

	// the path is made absolute now, so that a later reload reads the same file
	// even if the process has changed its working directory since. Abs only
	// fails for a relative path whose working directory cannot be found, which
	// the read would not survive either.
	abs, err := filepath.Abs(tokenFile)
	if err != nil {
		return nil, fmt.Errorf("could not resolve token file path %q: %w", tokenFile, err)
	}

	tokenFile = abs

	token, err := os.ReadFile(tokenFile)
	if err != nil {
		return nil, fmt.Errorf("could not read token file; has the manager been started? [%w]", err)
	}

	c, err := Connect(addr, caFile, certDomain, token, timeout)
	if err != nil {
		return c, err
	}

	c.tokenFile = tokenFile

	return c, nil
}

// GetRecent gets archived Jobs across all rep groups that finished running
// (were Archive()d) within the last period. Only exit-0 jobs are ever archived,
// so all returned jobs are complete; state must be "" (a non-"" state is a
// programming error - the CLI rejects state filters before calling). 'limit',
// 'getStd' and 'getEnv' behave as in GetByRepGroup.
func (c *Client) GetRecent(period time.Duration, limit int, state JobState, getStd, getEnv bool) ([]*Job, error) {
	if state != "" {
		return nil, fmt.Errorf("%w, but was given state %q", errGetRecentState, state)
	}

	resp, err := c.request(&clientRequest{
		Method: requestMethodGetRecent, Period: period, Limit: limit, GetStd: getStd, GetEnv: getEnv,
	})
	if err != nil {
		return nil, err
	}

	return resp.Jobs, err
}

// SetReserveSchedulerID records the scheduler element id (e.g. an LSF
// "jobid[index]") of the runner using this client, so subsequent Reserve /
// ReserveScheduled requests tell the server which scheduler element holds the
// reservation, ensuring it is never killed as excess. Pass "" for
// non-scheduler/non-LSF clients (the default).
func (c *Client) SetReserveSchedulerID(schedulerID string) {
	c.reserveSchedulerID = schedulerID
}

// SetReserveAsRunner records whether the client is a wr runner, which runs its
// jobs strictly one at a time, so subsequent ReserveScheduled requests let the
// server release a job of this client's at once when the client moves on to a
// newer one. It is only for use by `wr runner`; other clients, which may hold
// several jobs at once, should leave it false (the default).
func (c *Client) SetReserveAsRunner(runner bool) {
	c.reserveAsRunner = runner
}

// requestWithin is request(), but with this one request's send and receive
// deadlines each narrowed to timeout, restoring the socket's own deadlines
// afterwards. Both need narrowing: with no pipe to write to, as when the manager
// has gone, the req socket's Send blocks until one appears or the send deadline
// (the connect timeout) fires, and an unanswered request waits on the receive
// deadline. A failed restore is joined on to whatever the request itself
// returned rather than replacing it or being dropped: the socket is then stuck
// on the narrow deadline, so the caller needs to be told, and errors.Is still
// finds the request's own error for callers that discriminate on it.
//
// It can only ever narrow. The deadlines it narrows from and restores to are
// read off the socket rather than recomputed from c.timeout, so it puts back
// exactly what the socket had, whatever set it. Connect and reconnect() both
// give it c.timeout to send and requestTimeout(c.timeout) to receive, c.timeout
// being the connect timeout the Client was made with; a reconnect's own shorter
// dial budget does not replace them. A timeout that is not positive asks for no
// bound at all, so it narrows nothing; any other timeout narrows each deadline
// that is wider, which includes a deadline being non-positive, since mangos
// reads that as "wait forever". The send and the receive are bounded
// separately, so a request whose send waits most of timeout for a pipe can then
// wait up to timeout again for its reply.
//
// The subscription reconnect path uses it because it has a retry budget to
// honour: a manager part-way through shutdown can still accept a connection and
// answer the connect-time Ping moments before it stops answering anything, and
// the unanswered request that follows would otherwise block for the socket's
// ClientMinRequestTimeout (60s) floor, overrunning a budget of milliseconds.
// Because only this request is narrowed, every other request keeps that floor
// and a slow-but-alive server is still not mistaken for a dead one.
func (c *Client) requestWithin(cr *clientRequest, timeout time.Duration) (*serverResponse, error) {
	c.Lock()
	defer c.Unlock()

	return c.requestWithinLocked(cr, timeout)
}

// requestWithinIncludingLockWait is requestWithin, except that timeout also
// covers waiting for the client's lock, which requestWithin does not count: a
// request that is itself bounded can still queue behind another that holds the
// lock for the whole ClientMinRequestTimeout floor. If the lock is not ours in
// time, the request is not sent and errClientBusy is returned.
func (c *Client) requestWithinIncludingLockWait(cr *clientRequest, timeout time.Duration) (*serverResponse, error) {
	deadline := time.Now().Add(timeout)

	if !c.lockWithin(timeout) {
		return nil, errClientBusy
	}
	defer c.Unlock()

	remaining := time.Until(deadline)
	if remaining <= 0 {
		return nil, errClientBusy
	}

	return c.requestWithinLocked(cr, remaining)
}

// lockWithin takes the client's lock, giving up after timeout.
func (c *Client) lockWithin(timeout time.Duration) bool {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	return c.lockUnlessDone(ctx)
}

// lockUnlessDone takes the client's lock and reports true, or reports false
// without it if ctx is done first. A lock that arrives after it gave up is
// released straight away. A ctx that can never be done costs no more than
// Lock().
func (c *Client) lockUnlessDone(ctx context.Context) bool {
	if ctx.Err() != nil {
		return false
	}

	if ctx.Done() == nil {
		c.Lock()

		return true
	}

	if c.TryLock() {
		return true
	}

	return c.lockUnlessDoneSlow(ctx)
}

// lockUnlessDoneSlow is lockUnlessDone once the lock was found taken.
func (c *Client) lockUnlessDoneSlow(ctx context.Context) bool {
	locked := make(chan struct{})
	abandoned := make(chan struct{})

	go func() {
		c.Lock()

		select {
		case locked <- struct{}{}:
		case <-abandoned:
			c.Unlock()
		}
	}()

	select {
	case <-locked:
		return true
	case <-ctx.Done():
		close(abandoned)

		return false
	}
}

// requestWithinLocked does the work of requestWithin, and must be called with
// the client's lock held.
func (c *Client) requestWithinLocked(cr *clientRequest, timeout time.Duration) (sr *serverResponse, err error) {
	wider, err := c.deadlinesWiderThan(timeout)
	if err != nil {
		return nil, err
	}

	if timeout <= 0 || len(wider) == 0 {
		return c.requestLocked(cr)
	}

	defer func() {
		if restoreErr := c.restoreDeadlines(wider); restoreErr != nil {
			err = errors.Join(err, restoreErr)
		}
	}()

	if err = c.setDeadlines(wider, timeout); err != nil {
		return nil, err
	}

	deadline := time.Now().Add(timeout)

	return c.requestResendingLocked(cr, func() bool {
		return c.narrowToDeadline(wider, deadline)
	})
}

// deadlinesWiderThan returns those of the socket's send and receive deadlines
// that are wider than timeout, a non-positive deadline counting as wider, since
// mangos reads it as "wait forever". A request can wait on either: Send blocks
// until the req socket has a pipe to write to, and Recv until the reply
// arrives. It must be called with the client's lock held.
func (c *Client) deadlinesWiderThan(timeout time.Duration) ([]socketDeadline, error) {
	var wider []socketDeadline

	for _, option := range [...]string{mangos.OptionSendDeadline, mangos.OptionRecvDeadline} {
		original, err := c.deadline(option)
		if err != nil {
			return nil, err
		}

		if original <= 0 || original > timeout {
			wider = append(wider, socketDeadline{option: option, original: original})
		}
	}

	return wider, nil
}

// setDeadlines sets each of deadlines on the socket to timeout, stopping at the
// first that fails. It must be called with the client's lock held.
func (c *Client) setDeadlines(deadlines []socketDeadline, timeout time.Duration) error {
	for _, d := range deadlines {
		if err := c.sock.SetOption(d.option, timeout); err != nil {
			return err
		}
	}

	return nil
}

// restoreDeadlines puts each of deadlines back to its original value on the
// socket, attempting every one and joining the errors of those that fail. It
// must be called with the client's lock held.
func (c *Client) restoreDeadlines(deadlines []socketDeadline) error {
	var errs error

	for _, d := range deadlines {
		errs = errors.Join(errs, c.sock.SetOption(d.option, d.original))
	}

	return errs
}

// narrowToDeadline narrows each of deadlines on the socket to what is left
// until deadline. It reports false, leaving them unchanged, if nothing is left,
// and false if one could not be set. It must be called with the client's lock
// held.
func (c *Client) narrowToDeadline(deadlines []socketDeadline, deadline time.Time) bool {
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return false
	}

	return c.setDeadlines(deadlines, remaining) == nil
}

// deadline returns the value the client's socket currently has for option, one
// of its send or receive deadlines. It reads c.sock, so callers must hold the
// client's lock.
func (c *Client) deadline(option string) (time.Duration, error) {
	val, err := c.sock.GetOption(option)
	if err != nil {
		return 0, err
	}

	timeout, ok := val.(time.Duration)
	if !ok {
		return 0, errDeadlineType
	}

	return timeout, nil
}

// requestLocked does the work of request(), and must be called with the
// client's lock held.
//
// If the manager rejects the token, and the client knows the file its token
// came from and that file now holds a different token, the request is sent once
// more with the new one. That is safe for every method, because the manager
// rejects a bad token before acting on the request. Holding the lock throughout
// means no other request can reload the token in between.
func (c *Client) requestLocked(cr *clientRequest) (*serverResponse, error) {
	return c.requestResendingLocked(cr, nil)
}

// requestResendingLocked is requestLocked, except that if beforeResend is not
// nil it is called before the resend, and the rejection is returned instead of
// resending if it reports false. The bounded requests use it to give the resend
// only what is left of their bound. It must be called with the client's lock
// held.
func (c *Client) requestResendingLocked(cr *clientRequest, beforeResend func() bool) (*serverResponse, error) {
	sr, err := c.requestOnceLocked(cr)
	if !isPermissionDeniedErr(err) || !c.reloadToken(cr.Token) {
		return sr, err
	}

	if beforeResend != nil && !beforeResend() {
		return sr, err
	}

	return c.requestOnceLocked(cr)
}

// isPermissionDeniedErr reports whether err is the manager rejecting a request
// for a bad token.
func isPermissionDeniedErr(err error) bool {
	var jqerr Error

	return errors.As(err, &jqerr) && jqerr.Err == ErrPermissionDenied
}

// reloadToken re-reads the client's token file, if it has one, and adopts the
// token in it if that is a well-formed token other than rejected, the one the
// manager just refused. It reports whether it adopted a new token. It must be
// called with the client's lock held.
func (c *Client) reloadToken(rejected []byte) bool {
	if c.tokenFile == "" {
		return false
	}

	// the path is the one the caller gave ConnectWithTokenFile, already read there.
	token, err := os.ReadFile(filepath.Clean(c.tokenFile)) //nolint:gosec
	if err != nil || len(token) != tokenLength || bytes.Equal(token, rejected) {
		return false
	}

	c.tokenMu.Lock()
	c.token = token
	c.tokenMu.Unlock()

	c.tokenReloads++

	return true
}

// currentToken returns the token the client authenticates with.
func (c *Client) currentToken() []byte {
	c.tokenMu.Lock()
	defer c.tokenMu.Unlock()

	return c.token
}

// currentTouchInterval returns how often this client touches its running jobs.
func (c *Client) currentTouchInterval() time.Duration {
	c.timingsMu.Lock()
	defer c.timingsMu.Unlock()

	return c.touchInterval
}

// currentRetryWait returns how long this client waits between attempts to
// reach the manager.
func (c *Client) currentRetryWait() time.Duration {
	c.timingsMu.Lock()
	defer c.timingsMu.Unlock()

	return c.retryWait
}

// currentRetryTime returns how long this client keeps trying to reach the
// manager before giving up.
func (c *Client) currentRetryTime() time.Duration {
	c.timingsMu.Lock()
	defer c.timingsMu.Unlock()

	return c.retryTime
}

// adoptServerInfo makes si, from the manager this client now talks to, this
// client's ServerInfo, refreshing the timings derived from it. It may be called
// with or without the client's lock held.
func (c *Client) adoptServerInfo(si *ServerInfo) {
	c.serverInfoMu.Lock()
	defer c.serverInfoMu.Unlock()

	c.adoptServerTimings(c.ServerInfo, si)
	c.ServerInfo = si
}

// CurrentServerInfo returns a copy of what this client knows of the manager it
// talks to, or nil if it knows nothing. Unlike reading ServerInfo, it is safe to
// call while a subscription is reconnecting to a restarted manager.
func (c *Client) CurrentServerInfo() *ServerInfo {
	c.serverInfoMu.Lock()
	defer c.serverInfoMu.Unlock()

	if c.ServerInfo == nil {
		return nil
	}

	si := *c.ServerInfo

	return &si
}

// adoptServerTimings replaces the timings this client derived from oldSI with
// those derived the same way from newSI. A timing that no longer matches what
// oldSI gave was overridden on this client, so it is kept.
func (c *Client) adoptServerTimings(oldSI, newSI *ServerInfo) {
	var oldTimings, newTimings ServerInfo

	if oldSI != nil {
		oldTimings = *oldSI
	}

	if newSI != nil {
		newTimings = *newSI
	}

	c.timingsMu.Lock()
	defer c.timingsMu.Unlock()

	c.touchInterval = refreshDerivedTiming(c.touchInterval,
		oldTimings.TouchInterval, newTimings.TouchInterval, ClientTouchInterval)
	c.retryWait = refreshDerivedTiming(c.retryWait, oldTimings.RetryWait, newTimings.RetryWait, ClientRetryWait)
	c.retryTime = refreshDerivedTiming(c.retryTime, oldTimings.RetryTime, newTimings.RetryTime, ClientRetryTime)
}

// refreshDerivedTiming returns current unchanged if it is not what
// dfltDuration derives from oldServer and def, meaning it was overridden;
// otherwise it returns what dfltDuration derives from newServer and def.
func refreshDerivedTiming(current, oldServer, newServer, def time.Duration) time.Duration {
	if current != dfltDuration(oldServer, def) {
		return current
	}

	return dfltDuration(newServer, def)
}

// requestOnceLocked sends cr and returns the manager's reply, and must be
// called with the client's lock held.
//
// An add is watched for mangos sending it again on a new connection, which marks
// it resent: an add is the request whose caller is told what that means (see
// AddDuplicates.Resent).
//
// An add that re-adds complete jobs must not be sent again as it is, since a
// job its first copy added may have completed since. So mangos is told to drop
// it, rather than send it again, if its connection is lost before the reply
// arrives; it is then sent again skipping complete jobs, which adds what the
// first copy did not and nothing that has completed since. That marks it
// resent and resentSkippingComplete, cr keeping IgnoreComplete true for any
// later attempt. Sending it again waits for a new connection for up to the
// reply deadline, as long as mangos would have waited to send it again itself.
func (c *Client) requestOnceLocked(cr *clientRequest) (*serverResponse, error) {
	if cr.Method == requestMethodAdd && !cr.IgnoreComplete {
		sr, lost, err := c.sendDroppingOnConnectionLossLocked(cr)
		if !lost {
			return replyOrError(cr, sr, err)
		}

		cr.IgnoreComplete = true
		cr.resent = true
		cr.resentSkippingComplete = true

		return c.requestWithSendDeadlineAtLeastLocked(cr, requestTimeout(c.timeout))
	}

	return c.requestWatchingForResendLocked(cr)
}

// replyOrError returns sr, the manager's reply to cr, or err if receiving it
// failed, or sr and an Error if the manager answered with one.
func replyOrError(cr *clientRequest, sr *serverResponse, err error) (*serverResponse, error) {
	if err != nil {
		return nil, err
	}

	if sr.Err != "" {
		return sr, Error{cr.Method, cr.key(), sr.Err}
	}

	return sr, nil
}

// requestWatchingForResendLocked sends cr and returns the manager's reply,
// watching an add for mangos sending it again (see requestOnceLocked). It must
// be called with the client's lock held.
func (c *Client) requestWatchingForResendLocked(cr *clientRequest) (*serverResponse, error) {
	var watch *resendWatch

	if cr.Method == requestMethodAdd {
		watch = watchForResend(c.sock)

		defer func() {
			if watch.stop() {
				cr.resent = true
			}
		}()
	}

	if err := c.encodeAndSend(cr); err != nil {
		return nil, err
	}

	if watch != nil {
		watch.markSent()
	}

	sr, err := c.recvAndDecode()

	return replyOrError(cr, sr, err)
}

// reportStartFailure reports a cmd.Start() failure to the server and returns the
// error to give Execute's caller.
//
// A fork/exec failure that can never succeed (see permanentStartFailReason) is
// buried on this FIRST attempt with a FailReason naming the real cause: releasing
// it just spends another scheduled runner, another reservation, another copy of
// the command over RPC and another store write to learn the same answer again.
// Those retries are no longer unbounded - releaseAfterAttempt below makes a
// pre-start release spend one of the job's Retries, so even an unclassified
// never-startable command now stops after Retries+1 attempts - but Retries+1
// runner slots spent relearning a permanent answer is still Retries+1 too many,
// which is what the permanent bury saves. Any other start failure may be
// transient (host load, a deploy race, a briefly exhausted resource), so it is
// released for a retry, spending one of the job's Retries per attempt.
//
// The bury records the error as the job's stderr (via buryWrapErr), because a
// bury is only operator-recoverable - with `wr kick` - if the operator can see
// what was actually wrong: the FailReason alone cannot distinguish a missing
// shell from a missing command. `wr status` shows it as a "Details:" line, since
// the job never exited. The command line is abbreviated (abbreviateCmdLine) so
// that an over-MAX_ARG_STRLEN Cmd is not copied whole into the error, which is
// what took production's runner log lines to 1.3MB.
func (c *Client) reportStartFailure(job *Job, jc string, startErr error) error {
	failReason, permanent := permanentStartFailReason(startErr)
	if !permanent {
		extra := recoveryExtra("releasing the job", c.releaseAfterAttempt(job, nil, FailReasonStart))
		extra += unmountExtra(job)

		return fmt.Errorf("could not start command [%s]: %w%s", internal.Abbreviate(jc), startErr, extra)
	}

	// unmounted before burying, so that any failure to unmount is recorded in
	// the job's stderr along with the start failure itself.
	buryErr := fmt.Errorf("could not start command [%s]: %w (%s, which is permanent, so it has been buried)%s",
		internal.Abbreviate(jc), startErr, failReason, unmountExtra(job))

	return c.buryWrapErr(job, failReason, buryErr)
}

// permanentStartFailReason classifies a cmd.Start() error, returning the
// FailReason to bury with and true if the fork/exec can never succeed for this
// job however often it is retried, or "" and false if the failure may be
// transient (in which case the job must be released for a retry).
//
// cmd.Start() surfaces a fork/exec failure as an *fs.PathError with Op
// "fork/exec" wrapping the raw errno, so errors.Is finds the errno through the
// wrapper (pinned by TestReliable4ForkExecErrnoWrapping).
//
// The permanent set is deliberately tiny, because misclassifying a transient
// failure buries healthy work - far worse than an extra retry. In particular
// ETXTBSY (the executable is being written right now), ENOMEM, EAGAIN and
// EMFILE/ENFILE are load- or race-dependent and must stay retryable, as must a
// bare-name $PATH lookup miss: that arrives as *exec.Error wrapping
// exec.ErrNotFound rather than an errno, and $PATH is per-host, so another host
// can legitimately succeed.
//
// That $PATH carve-out does NOT make the ENOENT/EACCES cases below inconsistent
// with it, even though a path is per-host too, and the two branches cannot be
// collapsed into each other: exec.Command only pre-resolves the name via
// LookPath when filepath.Base(name) == name, so a bare name can only ever fail
// with *exec.Error{Err: exec.ErrNotFound} and never with an errno, while a
// slash-containing path skips LookPath entirely and fails with the raw errno
// from the exec syscall. The two are therefore disjoint by construction (both
// halves pinned by TestReliable4ForkExecErrnoWrapping), and reaching an errno
// here means an explicit path that does not exist or is not executable. Burying
// that matches wr's existing policy for a command that gets far enough to give
// shell exit code 127 or 126, which classifyExitStatus already buries as
// FailReasonCFound/FailReasonCPerm because it "seems permanent".
func permanentStartFailReason(err error) (string, bool) {
	switch {
	case errors.Is(err, syscall.E2BIG):
		// the command line exceeds Linux's MAX_ARG_STRLEN (128KB for a SINGLE
		// argv element, whatever the much larger total ARG_MAX is), and wr passes
		// the whole command line to the shell as one argument. True on every
		// host, at every time.
		return FailReasonCArgs, true
	case errors.Is(err, syscall.ENOENT):
		return FailReasonCFound, true
	case errors.Is(err, syscall.EACCES):
		return FailReasonCPerm, true
	default:
		return "", false
	}
}

// releaseAfterAttempt is Release for a job whose Cmd we actually tried to run.
// It tells the server to spend one of the job's Retries on this release even if
// the job never got as far as reporting a start, so a command that can never
// start is buried after Retries+1 attempts instead of retrying for ever.
func (c *Client) releaseAfterAttempt(job *Job, jes *JobEndState, failreason string) error {
	return c.release(job, jes, failreason, true)
}

// release sends the jrelease request and applies what the server would have done
// to our local copy of job.
func (c *Client) release(job *Job, jes *JobEndState, failreason string, attempted bool) error {
	c.teMutex.Lock()
	defer c.teMutex.Unlock()

	key := setJobFailReason(job, failreason)

	_, err := c.request(&clientRequest{
		Method:      "jrelease",
		Keys:        []string{key},
		JobEndState: jes,
		FailReason:  failreason,
		Attempted:   attempted,
	})
	if err != nil {
		return err
	}

	c.finishRelease(job, jes, attempted)

	return nil
}

// buryKilledBeforeStart ends a run whose kill arrived before its command was
// started, the way a kill of a running command ends: the job's behaviours run as
// for a failure, it is unmounted, and it is buried as killed. The workspace is
// still reclaimed as for any run that never started (see
// cleanupUnstartedWorkSpace), since nothing ran in it. The unmount does not
// upload, for the same reason.
func (c *Client) buryKilledBeforeStart(job *Job, jc string) error {
	extra := recoveryExtra("triggering behaviours", job.TriggerBehaviours(false))
	extra += unmountExtra(job)

	buryErr := fmt.Errorf("command [%s] was not started: %w%s",
		internal.Abbreviate(jc), Error{clientOpExecute, job.Key(), FailReasonKilled}, extra)

	return c.buryWrapErr(job, FailReasonKilled, buryErr)
}

// newKillCmd returns the function that kills a started job's command: the
// command itself, any docker container adopted as the job's, and the command's
// child processes.
func (c *Client) newKillCmd(ctx context.Context, job *Job, cmd *exec.Cmd, dm *dockerMonitor) func() error {
	return func() error {
		// get children first
		children, errc := c.childProcessesWithin(int32(cmd.Process.Pid)) //nolint:gosec // an OS pid always fits in an int32.

		// then kill *** race condition if cmd spawns more children...
		errk := cmd.Process.Kill()

		if errc != nil {
			logCmdKill(ctx, job, cmd, errk)

			errk = chainKillErr(errk, errc, "getting child processes")
		}

		if dm != nil && dm.containerID != "" {
			// kill the docker container as well
			errk = chainKillErr(errk, dm.killContainer(ctx), "killing the docker container")
		}

		return c.terminateChildren(ctx, job, children, errk)
	}
}

// childProcessesWithin is childProcesses, but gives up with
// errChildLookupTimedOut after killChildLookupLimit. A lookup given up on is
// left to finish in the background.
func (c *Client) childProcessesWithin(pid int32) ([]*process.Process, error) {
	limit := c.childLookupLimit
	if limit == 0 {
		limit = killChildLookupLimit
	}

	type lookup struct {
		children []*process.Process
		err      error
	}

	done := make(chan lookup, 1)

	go func() {
		children, err := c.childProcesses(pid)
		done <- lookup{children: children, err: err}
	}()

	select {
	case l := <-done:
		return l.children, l.err
	case <-time.After(limit):
		return nil, fmt.Errorf("%w after %s", errChildLookupTimedOut, limit)
	}
}

// childProcesses returns all the descendants of the process with the given pid;
// see getChildProcesses.
func (c *Client) childProcesses(pid int32) ([]*process.Process, error) {
	if c.childProcessesHook != nil {
		return c.childProcessesHook(pid)
	}

	return getChildProcesses(pid)
}

// terminateChildren tries to kill the children of a job's killed command, in
// case killing the command did not already result in their death, and returns
// errk with any failure to do so chained on. Each is sent SIGTERM, and then
// SIGKILL after terminateGrace, but only if its pid still belongs to the same
// process (see killIfSameProcess).
func (c *Client) terminateChildren(ctx context.Context, job *Job, children []*process.Process, errk error) error {
	var wg sync.WaitGroup

	wg.Add(len(children))

	for _, child := range children {
		started, errs := c.processStart(child.Pid)

		errc := child.Terminate()
		if errc == nil {
			clog.Info(ctx, "killed child of cmd", "cmd", job.loggableCmd(), "pid", child.Pid)
		} else {
			clog.Warn(ctx, "failed to kill child of cmd", "cmd", job.loggableCmd(), "pid", child.Pid, "err", errc)
		}

		errk = chainKillErr(errk, errc, "killing its child process")

		go func(child *process.Process) {
			defer wg.Done()

			time.Sleep(terminateGrace)
			c.killIfSameProcess(ctx, child, started, errs)
		}(child)
	}

	wg.Wait()

	return errk
}

// killIfSameProcess SIGKILLs child, which started at started (or whose start
// time could not be read, giving errs), but only if its pid still belongs to a
// process that started then. By the end of the grace period a child may have
// exited and had its pid given to an unrelated process, which must not be
// killed; so if that cannot be ruled out, nothing is killed.
func (c *Client) killIfSameProcess(ctx context.Context, child *process.Process, started int64, errs error) {
	if errs != nil {
		clog.Debug(ctx, "not sending SIGKILL to child of cmd, since which process it is can't be told",
			"pid", child.Pid, "err", errs)

		return
	}

	now, errn := c.processStart(child.Pid)
	if errn != nil || now != started {
		return
	}

	child.Kill() //nolint:errcheck
}

// processStart returns the start time of the process with the given pid, which
// tells it apart from any later process given the same pid.
func (c *Client) processStart(pid int32) (int64, error) {
	if c.processStartHook != nil {
		return c.processStartHook(pid)
	}

	p, err := process.NewProcess(pid)
	if err != nil {
		return 0, err
	}

	return p.CreateTime()
}

// sendFinalState makes one attempt to settle start, if it is not nil, and then
// to update the server with the job's end state.
func (c *Client) sendFinalState(ctx context.Context, job *Job, jes *JobEndState, action execAction,
	start *pendingStartReport,
) error {
	// the background retries of start are over: from here on, only these
	// attempts, one before each attempt to send the final state, report it.
	start.stopRetrying()

	if err := c.settleStartReport(ctx, start); err != nil {
		return err
	}

	return c.applyFinalState(job, jes, action)
}

// settleStartReport makes one attempt to have the server acknowledge start, if
// it is a Started() report not yet settled. It returns nil once start is
// settled: the server accepted it, or definitively rejected it, in which case
// the final state is still sent and the server judges that on its own.
// Otherwise it returns the transient error.
func (c *Client) settleStartReport(ctx context.Context, start *pendingStartReport) error {
	if start == nil || start.isSettled() {
		return nil
	}

	return c.reportStartAttempt(ctx, start)
}

// handleFinalStateFailure reacts to err, the failure of an attempt to report a
// job's final state, which was the latest of tokenRejections consecutive bad
// token rejections. It gives up, logging why, once there have been
// clientFinalStateTokenRejections of those, and otherwise defers to
// handleFinalStateError.
func (c *Client) handleFinalStateFailure(ctx context.Context, err error,
	tokenRejections int,
) (disconnected, giveUp bool) {
	if tokenRejections >= clientFinalStateTokenRejections {
		clog.Error(ctx, "giving up trying to update server with cmd's final state, since it keeps "+
			"rejecting our token and the token file has none it accepts", "err", err)

		return false, true
	}

	return c.handleFinalStateError(ctx, err)
}

// GetByEssenceContext is GetByEssence, except that on a client that rides out
// outages (see RetryWhileManagerUnreachable) it stops retrying, returning an
// error matching ctx's, once ctx is done. An attempt already in progress is not
// interrupted, so that can take as long as the connect timeout, or the reply
// deadline (the larger of that and a minute) if the request was sent. On such
// a client, if ctx is already done, nothing is sent and ctx's error is
// returned; any other client ignores ctx.
func (c *Client) GetByEssenceContext(ctx context.Context, je *JobEssence, getstd bool, getenv bool) (*Job, error) {
	return c.getByEssence(je, getstd, getenv, func(cr *clientRequest) (*serverResponse, error) {
		return c.requestContext(ctx, cr)
	})
}

// getByEssence does the work of GetByEssenceContext, sending its request with
// send.
func (c *Client) getByEssence(je *JobEssence, getstd bool, getenv bool,
	send func(*clientRequest) (*serverResponse, error),
) (*Job, error) {
	keys := je.candidateKeys()

	resp, err := send(&clientRequest{Method: "getbc", Keys: keys, GetStd: getstd, GetEnv: getenv})
	if err != nil {
		return nil, err
	}

	jobs := resp.Jobs
	if len(jobs) == 0 {
		return nil, err
	}

	if len(keys) == 1 {
		return jobs[0], err
	}

	return je.pickCandidateJob(jobs), err
}

// requestContext is request(), except that a client riding out an outage stops
// retrying once ctx is done.
func (c *Client) requestContext(ctx context.Context, cr *clientRequest) (*serverResponse, error) {
	if retry := c.outageRetry.Load(); retry != nil {
		return c.requestRidingOutOutages(ctx, retry, cr)
	}

	return c.requestOnce(cr)
}

// AddWithDuplicatesContext is AddWithDuplicates, except that on a client that
// rides out outages it stops retrying once ctx is done, as GetByEssenceContext
// does.
func (c *Client) AddWithDuplicatesContext(
	ctx context.Context,
	jobs []*Job,
	envVars []string,
	ignoreComplete bool,
) (added int, dups AddDuplicates, warnings AddWarnings, err error) {
	if validationErr, invalid := addValidationError(jobs); invalid {
		return 0, AddDuplicates{}, AddWarnings{}, validationErr
	}

	compressed, err := c.CompressEnv(envVars)
	if err != nil {
		return 0, AddDuplicates{}, AddWarnings{}, err
	}

	cr := &clientRequest{Method: requestMethodAdd, Jobs: jobs, Env: compressed, IgnoreComplete: ignoreComplete}

	resp, err := c.requestContext(ctx, cr)
	if err != nil {
		return 0, AddDuplicates{}, AddWarnings{}, err
	}

	dups = NewAddDuplicates(resp.Existed, resp.Duplicates)
	dups.resent = cr.resent

	return resp.Added, dups, resp.AddWarnings, completeSkippedErr(cr, dups)
}

// processTreeCPUtime is currentProcessTreeCPUtime, or the test hook in its
// place.
func (c *Client) processTreeCPUtime(pid int) time.Duration {
	if c.processTreeCPUtimeHook != nil {
		return c.processTreeCPUtimeHook(pid)
	}

	return currentProcessTreeCPUtime(pid)
}

// fetchBackup has the manager start a backup and writes it to w, fetching it a
// chunk per request, so that neither the manager nor this client holds the
// whole backup in memory.
func (c *Client) fetchBackup(w io.Writer) error {
	resp, err := c.request(&clientRequest{Method: requestMethodBackupChunk})
	if err != nil {
		return err
	}

	if resp.BackupID == "" {
		return errBackupNotStarted
	}

	return c.fetchBackupChunks(w, resp.BackupID)
}

// fetchBackupChunks writes each chunk of backup id to w in turn, until the
// last. A chunk it fails to fetch or write ends the backup, so that the manager
// does not keep its store's backup open until the idle timeout; a chunk request
// the manager itself failed had already ended it, and ending it again is
// harmless.
func (c *Client) fetchBackupChunks(w io.Writer, id string) error {
	var offset int64

	for {
		resp, err := c.request(&clientRequest{Method: requestMethodBackupChunk, BackupID: id, BackupOffset: offset})
		if err != nil {
			c.cancelBackup(id)

			return err
		}

		n, err := w.Write(resp.DB)
		if err != nil {
			c.cancelBackup(id)

			return err
		}

		offset += int64(n)

		if resp.BackupDone {
			return nil
		}
	}
}

// cancelBackup tells the manager this client has given up fetching backup id,
// so that it ends the backup at once rather than once it has gone unfetched
// for its idle timeout. It is best effort: a manager that does not hear it
// still ends the backup then. So it is sent once, bounded by the client's
// timeout (including any wait for the client's lock), even on a client that
// rides out outages (see RetryWhileManagerUnreachable), which would otherwise
// keep a failed BackupDB retrying it for up to the manager's RetryTime.
func (c *Client) cancelBackup(id string) {
	cr := &clientRequest{Method: requestMethodBackupChunk, BackupID: id, BackupCancel: true}
	c.requestWithinIncludingLockWait(cr, c.timeout) //nolint:errcheck // best effort, as the doc says
}

// stageBackup calls write to put a backup in a uniquely named file in path's
// own directory, returning that file's name for the caller to rename over
// path. The name is unique because a fixed name is one the user may already
// have a file at, and staging there would destroy it. The directory is path's
// own so that the publishing rename stays within one filesystem.
func stageBackup(path string, write func(w io.Writer) error) (string, error) {
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp.")
	if err != nil {
		return "", err
	}

	tmpPath := tmp.Name()

	if err = writeBackupTemp(tmp, write); err != nil {
		return "", errWithRemoval(err, tmpPath)
	}

	return tmpPath, nil
}

// errWithRemoval removes path, returning err with any removal error joined on
// to it so a leftover staging file is never silently left behind.
func errWithRemoval(err error, path string) error {
	if rerr := os.Remove(path); rerr != nil {
		return errors.Join(err, rerr)
	}

	return err
}

// AddWithDuplicates is like AddWithWarnings, but as well as the total number of
// jobs that already existed it returns the breakdown of why each of them was a
// duplicate, when the server it talked to supplied one.
func (c *Client) AddWithDuplicates(
	jobs []*Job,
	envVars []string,
	ignoreComplete bool,
) (added int, dups AddDuplicates, warnings AddWarnings, err error) {
	return c.AddWithDuplicatesContext(context.Background(), jobs, envVars, ignoreComplete)
}

// addAndReturnIDsWithWarnings is AddAndReturnIDsWithWarnings, except that a
// client riding out an outage stops retrying once ctx is done.
func (c *Client) addAndReturnIDsWithWarnings(
	ctx context.Context,
	jobs []*Job,
	envVars []string,
	ignoreComplete bool,
) (ids []string, warnings AddWarnings, err error) {
	if validationErr, invalid := addValidationError(jobs); invalid {
		return nil, AddWarnings{}, validationErr
	}

	compressed, err := c.CompressEnv(envVars)
	if err != nil {
		return nil, AddWarnings{}, err
	}

	cr := &clientRequest{
		Method: requestMethodAdd, Jobs: jobs, Env: compressed, IgnoreComplete: ignoreComplete, ReturnIDs: true,
	}

	resp, err := c.requestContext(ctx, cr)
	if err != nil {
		return nil, AddWarnings{}, err
	}

	return resp.AddedIDs, resp.AddWarnings, completeSkippedErr(cr, NewAddDuplicates(resp.Existed, resp.Duplicates))
}

// AddContext is Add, except that on a client that rides out outages it stops
// retrying once ctx is done, as GetByEssenceContext does.
func (c *Client) AddContext(ctx context.Context, jobs []*Job, envVars []string,
	ignoreComplete bool,
) (added, existed int, err error) {
	added, dups, _, err := c.AddWithDuplicatesContext(ctx, jobs, envVars, ignoreComplete)

	return added, dups.Total(), err
}

// AddAndReturnIDsContext is AddAndReturnIDs, except that on a client that rides
// out outages it stops retrying once ctx is done, as GetByEssenceContext does.
func (c *Client) AddAndReturnIDsContext(ctx context.Context, jobs []*Job, envVars []string,
	ignoreComplete bool,
) ([]string, error) {
	ids, _, err := c.addAndReturnIDsWithWarnings(ctx, jobs, envVars, ignoreComplete)

	return ids, err
}

// reserveHostAndPid returns this runner's hostname (falling back to localhost if
// it can't be determined) and its own pid, to stamp on a reserve request so the
// server can record which runner holds the reservation before the command's own
// pid is reported at Started.
func reserveHostAndPid() (string, int) {
	host, err := os.Hostname()
	if err != nil {
		host = localhost
	}

	return host, os.Getpid()
}

// isDefinitiveReject reports whether a failed server report - a Started() report or
// a final-state Archive/Release/Bury report - was a definitive server-side rejection
// (the job is not, or is no longer, ours) rather than a transient RPC failure. It is
// the single give-up test shared by every report path, so the set that counts as
// definitive stays identical across them.
//
// The callers act on a definitive verdict differently: the SYNCHRONOUS Started()
// caller in Execute, immediately after exec, kills the still-running command to avoid
// a double-run; a definitive rejection found LATER during the background Started()
// retry (reportStartAttempt via retryStartReport) does NOT kill - it stops retrying
// and leaves the job to the touch loop and the double-run-safe archive-time owner
// check; and handleFinalStateError gives up its retry loop (discarding the completed
// work) rather than looping the full 24h ClientRetryTime, the already-applied terminal
// state or the new owner being authoritative. A timeout, connection loss, or the
// retryable ErrRecovering is NOT definitive: the command/report is kept alive and
// re-tried in the background, mirroring the touch loop, which likewise only acts on an
// explicit server signal and otherwise retries.
func isDefinitiveReject(err error) bool {
	if err == nil {
		return false
	}

	// c.request wraps a server RESPONSE carrying an error into a typed jobqueue.Error
	// whose .Err field is EXACTLY one of our sentinel strings (the server handlers
	// return the raw sentinel). Match on that typed value rather than substring-scanning the
	// rendered message: a transport/timeout/connection failure (a non-Error error, or
	// the retryable ErrRecovering) is NOT a definitive rejection and stays transient.
	var jqErr Error
	if !errors.As(err, &jqErr) {
		return false
	}

	switch jqErr.Err {
	case ErrBadJob, ErrBadRequest, ErrMustReserve:
		return true
	default:
		return false
	}
}

func currentProcessTreeCPUtime(pid int) time.Duration {
	pid32, ok := processPID(pid)
	if !ok {
		return 0
	}

	root, err := process.NewProcess(pid32)
	if err != nil {
		return 0
	}

	total := currentProcessCPUtime(root)

	children, err := getChildProcesses(pid32)
	if err != nil {
		return total
	}

	for _, child := range children {
		total += currentProcessCPUtime(child)
	}

	return total
}

// Client represents the client side of the socket that the jobqueue server is
// Serve()ing, specific to a particular queue.
type Client struct {
	ch          codec.Handle
	clientid    uuid.UUID
	hasReserved bool
	sock        mangos.Socket
	sync.Mutex
	teMutex    sync.Mutex // to protect Touch() from other methods during Execute()
	timeout    time.Duration
	restClient *http.Client

	// restClientNoReuse is restClient with keep-alives disabled; see
	// restHTTPClientNoReuse.
	restClientNoReuse *http.Client

	// ServerInfo describes the manager this client connected to. A
	// subscription that rides out a manager restart (as AddAndWait's does)
	// replaces it with the restarted manager's, so code that reads it while
	// such a subscription may be reconnecting must call CurrentServerInfo()
	// instead. Replacing it after Connect() is guarded by serverInfoMu, not the
	// client's main lock, since requests hold that for their whole round trip
	// and a reader such as GetSchedulerAlerts must not wait behind them.
	ServerInfo   *ServerInfo
	serverInfoMu sync.Mutex
	host         string
	port         string
	args         []string // allowing internal reconnects

	// token is what the client authenticates with. It is guarded by tokenMu,
	// not the client's main lock, because reconnects and subscription polls
	// read it without that lock. Read it with currentToken().
	tokenMu sync.Mutex
	token   []byte

	// tokenFile, if set, is where token came from. A request the manager
	// rejects with ErrPermissionDenied re-reads it, and is sent once more if
	// the file now holds a different token, since a manager that was cleanly
	// stopped and started again has a new one.
	tokenFile string

	// tokenReloads counts the tokens taken from tokenFile after a rejected
	// request, so in-package tests can see whether a reload happened. It is
	// guarded by the client's main lock.
	tokenReloads int

	// timing parameters this client uses; defaulted from the server's
	// ServerInfo at Connect() (falling back to the Client* package defaults for
	// older servers), but may be overridden by in-package code or tests before use.
	// A subscription reconnect refreshes the ones not overridden from the new
	// manager's ServerInfo, so they are guarded by timingsMu, not the client's
	// main lock, which requests hold for their whole round trip. Read them with
	// currentTouchInterval(), currentRetryWait() and currentRetryTime().
	timingsMu     sync.Mutex
	touchInterval time.Duration
	retryWait     time.Duration
	retryTime     time.Duration

	// percentMemoryKill is the percentage of physical machine memory a running
	// command may use before we kill it. Defaults to ClientPercentMemoryKill,
	// but may be overridden locally before Execute() (used by tests).
	percentMemoryKill int

	// liveTouchHook is used by in-package tests to inspect the live touch state
	// assembled during Execute().
	liveTouchHook func(*JobEndState)

	// childProcessesHook, if set, is used by in-package tests in place of
	// getChildProcesses when Execute kills a command, to see which processes
	// the kill would sweep up.
	childProcessesHook func(pid int32) ([]*process.Process, error)

	// processTreeCPUtimeHook, if set, is used by in-package tests in place of
	// currentProcessTreeCPUtime when Execute's resource checking goroutine
	// reads the command's CPU time, so a test can make that read as slow as a
	// /proc walk on a busy node.
	processTreeCPUtimeHook func(pid int) time.Duration

	// childLookupLimit, if set, is used by in-package tests in place of
	// killChildLookupLimit.
	childLookupLimit time.Duration

	// afterWaitHook, if set, is called by Execute() right after it has waited
	// for the command, so in-package tests can make something happen then.
	afterWaitHook func()

	// beforeServerKillHook, if set, is called by Execute()'s touch loop once it
	// has decided to carry out a kill the server asked for, just before it does,
	// so in-package tests can make the command exit in between.
	beforeServerKillHook func()

	// processStartHook, if set, is used by in-package tests in place of reading
	// a process's start time, which is what tells a killed command's child apart
	// from a later process given the same pid.
	processStartHook func(pid int32) (int64, error)

	// cgroupOOMMonitorHook, if set, is used by in-package tests in place of
	// newCgroupOOMMonitor when Execute sets up a command's OOM monitor, so a
	// test can make that set-up as slow as a /proc/<pid>/cgroup read blocked in
	// the kernel, or point it at fabricated cgroup files.
	cgroupOOMMonitorHook func(pid int) (*cgroupOOMMonitor, error)

	// reserveSchedulerID is the scheduler element id (e.g. an LSF "jobid[index]")
	// of the runner using this client, set by the runner via
	// SetReserveSchedulerID and sent on reserve requests so the server can tell
	// the scheduler which element holds the reservation (it must not be killed as
	// excess). Empty for non-scheduler/non-LSF clients.
	reserveSchedulerID string

	// reserveAsRunner is true for the client of a wr runner, set via
	// SetReserveAsRunner and sent on reserve requests so the server knows the
	// client runs one job at a time.
	reserveAsRunner bool

	// outageRetry, set by RetryWhileManagerUnreachable, makes requests ride out
	// the manager being unreachable. It is nil for clients that fail fast,
	// such as wr's commands and runners.
	outageRetry atomic.Pointer[outageRetry]
}

// envStr holds the []string from os.Environ(), for codec compatibility.
type envStr struct {
	Environ []string
}

// Connect creates a connection to the jobqueue server.
//
// addr is the host or IP of the machine running the server, suffixed with a
// colon and the port it is listening on, eg localhost:1234
//
// caFile is a path to the PEM encoded CA certificate that was used to sign the
// server's certificate. If set as a blank string, or if the file doesn't exist,
// the server's certificate will be trusted based on the CAs installed in the
// normal location on the system.
//
// certDomain is a domain that the server's certificate is supposed to be valid
// for.
//
// token is the authentication token that Serve() returned when the server was
// started. The returned Client cannot pick up a new one: after the manager is
// cleanly stopped and started again with a new token, every request it makes
// except Ping fails with ErrPermissionDenied. A long-lived client should use
// ConnectWithTokenFile() or ConnectUsingConfig() instead, which reload the
// token.
//
// timeout bounds connecting, including any later redial after the connection
// drops, and is the send deadline of every request made with the returned
// Client: a request made while the server is unreachable fails after timeout.
// A request already sent waits for the reply for up to the larger of timeout
// and ClientMinRequestTimeout. A timeout that is not positive means
// ClientDefaultConnectTimeout, not "no deadline", so that a manager that is down
// or does not answer always makes Connect, and later requests, fail. To have
// later requests keep trying instead, call RetryWhileManagerUnreachable() on
// the returned Client.
func Connect(addr, caFile, certDomain string, token []byte, timeout time.Duration) (*Client, error) {
	if timeout <= 0 {
		timeout = defaultConnectTimeout
	}

	expiry, err := internal.CertExpiry(caFile)
	if err != nil {
		return nil, err
	}

	if time.Now().After(expiry) {
		return nil, internal.CertError{Type: internal.ErrExpiredCert, Path: caFile}
	}

	sock, err := dialClientSocket(addr, caFile, certDomain, timeout)
	if err != nil {
		return nil, err
	}

	c, err := newClientForSocket(sock, addr, caFile, certDomain, token, timeout)
	if err != nil {
		return nil, err
	}

	if clientOnErr, errp := c.establishServerInfo(timeout); errp != nil {
		return clientOnErr, errp
	}

	if err = setRequestDeadlines(sock, timeout); err != nil {
		return nil, err
	}

	return c, nil
}

// newClientForSocket builds a Client around an already-dialled socket, giving it
// a fresh client UUID.
func newClientForSocket(sock mangos.Socket, addr, caFile, certDomain string,
	token []byte, timeout time.Duration,
) (*Client, error) {
	// clients identify themselves (only for the purpose of calling methods that
	// require the client has previously used Reserve()) with a UUID; v4 is used
	// since speed doesn't matter: a typical client executable will only
	// Connect() once; on the other hand, we avoid any possible problem with
	// running on machines with low time resolution
	u, err := uuid.NewV4()
	if err != nil {
		return nil, err
	}

	addrParts := strings.Split(addr, ":")

	return &Client{
		sock:     sock,
		ch:       new(codec.BincHandle),
		token:    token,
		timeout:  timeout,
		clientid: u,
		host:     addrParts[0],
		port:     addrParts[1],
		args:     []string{addr, caFile, certDomain},
	}, nil
}

// appendExecProblems appends to a finished job's stderr the problems that its
// own stderr cannot carry: the logs of its mounts (only worth reporting for a
// job that failed), any problem running its behaviours, and any problem
// handling the command's stderr.
func appendExecProblems(stderr []byte, jobFailed bool, mountLogs string, berr, errsew error) []byte {
	if jobFailed && mountLogs != "" {
		stderr = append(stderr, "\n\nMount logs:\n"...)
		stderr = append(stderr, mountLogs...)
	}

	if berr != nil {
		stderr = append(stderr, "\n\nBehaviour problems:\n"...)
		stderr = append(stderr, berr.Error()...)
	}

	if errsew != nil {
		stderr = append(stderr, "\n\nSTDERR handling problems:\n"...)
		stderr = append(stderr, errsew.Error()...)
	}

	return stderr
}

// retryStartReportLoop re-sends start every retryWait until reportStartAttempt
// settles it or start's retrying is stopped. It is the periodic fallback used
// by retryStartReport after its immediate first attempt.
func (c *Client) retryStartReportLoop(ctx context.Context, start *pendingStartReport) {
	ticker := time.NewTicker(c.currentRetryWait())
	defer ticker.Stop()

	for {
		select {
		case <-start.stop:
			return
		case <-ticker.C:
			if c.reportStartAttempt(ctx, start) == nil {
				return
			}
		}
	}
}

// chainKillErr returns next if errk is nil, errk if next is nil, or else errk
// noting that the step named by what then failed with next.
func chainKillErr(errk, next error, what string) error {
	if next == nil {
		return errk
	}

	if errk == nil {
		return next
	}

	return fmt.Errorf("%w, and %s failed: %w", errk, what, next)
}

// logCmdKill logs whether killing a job's command, which failed with errk if
// errk is not nil, worked.
func logCmdKill(ctx context.Context, job *Job, cmd *exec.Cmd, errk error) {
	if errk == nil {
		clog.Info(ctx, "killed cmd", "cmd", job.loggableCmd(), "pid", cmd.Process.Pid)

		return
	}

	clog.Warn(ctx, "failed to kill cmd", "cmd", job.loggableCmd(), "pid", cmd.Process.Pid, "err", errk)
}

// signalledAfterExitErr returns myerr led by an error saying the runner was
// signalled, for a signal that arrived after the job's command had exited. The
// signal did not end the command, so the job is reported as the command ended,
// but the signal error comes first so that errors.As finds it and the runner
// stops as the signal asks.
func signalledAfterExitErr(job *Job, myerr error) error {
	sigErr := Error{clientOpExecute, job.Key(), FailReasonSignal}
	if myerr == nil {
		return sigErr
	}

	return fmt.Errorf("%w; %w", sigErr, myerr)
}

// countTokenRejection returns the number of consecutive final state updates
// the manager has rejected for a bad token, given the count before err, the
// latest update's error. A client made with ConnectWithTokenFile has already
// re-read its token file before a rejection reaches here, so a rejection that
// persists means the manager is one whose token this client cannot read, for
// example because its copy of the token file was never updated, or because it
// was made with Connect and has no token file at all. Retrying for c.retryTime
// would then only hold a runner, and its scheduler slot, for a day for
// nothing.
func countTokenRejection(before int, err error) int {
	if isPermissionDeniedErr(err) {
		return before + 1
	}

	return 0
}

// plainExitFailReason returns the fail reason for a non-zero exit that isn't
// otherwise special: FailReasonContainer if the job ran in a container and
// exited with the code that container's runtime uses when it cannot start it
// (docker's 125, or singularity's 255, which is also what it exits with for a
// bad image or bind), otherwise FailReasonExit.
//
// Both runtimes also pass on the exit code of the command inside the container,
// so a command that itself exits with that code gets this reason too. Only the
// reason differs: the job is still released or buried exactly as for any other
// non-zero exit, and its stderr, where the runtime explains itself, is kept as
// usual.
func plainExitFailReason(job *Job, exitcode int) string {
	startFailureCode := 0

	switch {
	case job.WithDocker != "":
		startFailureCode = dockerStartFailureExitCode
	case job.WithSingularity != "":
		startFailureCode = singularityStartFailureExitCode
	}

	if startFailureCode != 0 && exitcode == startFailureCode {
		return FailReasonContainer
	}

	return FailReasonExit
}

// runnerHostAndIP returns the name of this host (localhost if it cannot be
// determined) and its IP address, to report as where a job started.
func runnerHostAndIP() (string, string, error) {
	host, err := os.Hostname()
	if err != nil {
		host = localhost
	}

	hostIP, err := internal.CurrentIP("")
	if err != nil {
		return "", "", err
	}

	return host, hostIP, nil
}

// DeleteContext is Delete, except that on a client that rides out outages it
// stops retrying once ctx is done, as GetByEssenceContext does.
func (c *Client) DeleteContext(ctx context.Context, jes []*JobEssence) (int, error) {
	keys := c.jesToKeys(jes)

	resp, err := c.requestContext(ctx, &clientRequest{Method: requestMethodDelete, Keys: keys})
	if err != nil {
		return 0, err
	}

	return resp.Existed, err
}

// KillContext is Kill, except that on a client that rides out outages it stops
// retrying once ctx is done, as GetByEssenceContext does.
func (c *Client) KillContext(ctx context.Context, jes []*JobEssence) (int, error) {
	keys := c.jesToKeys(jes)

	resp, err := c.requestContext(ctx, &clientRequest{Method: requestMethodKill, Keys: keys})
	if err != nil {
		return 0, err
	}

	return resp.Existed, err
}

// GetByRepGroupMatchContext is GetByRepGroupMatch, except that on a client that
// rides out outages it stops retrying once ctx is done, as GetByEssenceContext
// does.
func (c *Client) GetByRepGroupMatchContext(ctx context.Context, repgroup string, match RepGroupMatch,
	limit int, state JobState, getStd bool, getEnv bool) ([]*Job, error) {
	resp, err := c.requestContext(ctx, &clientRequest{Method: requestMethodGetByRepGroup, Job: &Job{RepGroup: repgroup},
		Search: match != RepGroupMatchExact, RepGroupMatch: match, Limit: limit,
		State: state, GetStd: getStd, GetEnv: getEnv})
	if err != nil {
		return nil, err
	}

	return resp.Jobs, err
}

// GetIncompleteByRepGroupMatchContext is GetIncompleteByRepGroupMatch, except
// that on a client that rides out outages it stops retrying once ctx is done,
// as GetByEssenceContext does.
func (c *Client) GetIncompleteByRepGroupMatchContext(ctx context.Context, repgroup string,
	match RepGroupMatch, limit int, state JobState, getStd bool, getEnv bool) ([]*Job, error) {
	resp, err := c.requestContext(ctx, &clientRequest{Method: requestMethodGetIncomplete, Job: &Job{RepGroup: repgroup},
		Search: match != RepGroupMatchExact, RepGroupMatch: match, Limit: limit,
		State: state, GetStd: getStd, GetEnv: getEnv})
	if err != nil {
		return nil, err
	}

	return resp.Jobs, err
}

// GetLastCompletionTimeByRepGroupContext is GetLastCompletionTimeByRepGroup,
// except that on a client that rides out outages it stops retrying once ctx is
// done, as GetByEssenceContext does.
func (c *Client) GetLastCompletionTimeByRepGroupContext(ctx context.Context, repgroup string,
	match RepGroupMatch) (map[string]time.Time, error) {
	resp, err := c.requestContext(ctx, &clientRequest{
		Method: requestMethodGetLastCompletion, Job: &Job{RepGroup: repgroup},
		Search: match != RepGroupMatchExact, RepGroupMatch: match,
	})
	if err != nil {
		return nil, err
	}

	return resp.CompletionTimes, nil
}

// setRequestDeadlines gives a connected client socket the send and receive
// deadlines its requests use, derived from the client's connect timeout.
//
// Once connect-readiness has been confirmed, the per-request RECEIVE deadline
// is decoupled from the (possibly short) connect timeout, given a generous
// floor so that a slow-but-alive server reply is not mistaken for a timeout
// (the cause of the spurious 'receive time out' flake). The SEND deadline is
// NOT widened: the req socket blocks Send until it has a live pipe to write to,
// so a short send deadline is what makes a NEW request to a gone-away server
// fail fast (with 'send time out'), which is how unreachable servers are
// detected promptly.
func setRequestDeadlines(sock mangos.Socket, timeout time.Duration) error {
	if err := sock.SetOption(mangos.OptionSendDeadline, timeout); err != nil {
		return err
	}

	return sock.SetOption(mangos.OptionRecvDeadline, requestTimeout(timeout))
}

// dialClientSocket creates a req socket configured with TLS for the given
// server and dials it, returning ErrNoServer if the dial fails. The dial,
// including its TLS and SP handshakes, must complete within timeout, as must
// any redial after the connection drops, so a server that accepts connections
// but never responds cannot block it forever.
func dialClientSocket(addr, caFile, certDomain string, timeout time.Duration) (mangos.Socket, error) {
	sock, err := mangosreq.NewSocket()
	if err != nil {
		return nil, err
	}

	if err = setConnectSocketOptions(sock, timeout); err != nil {
		return nil, err
	}

	dialOpts := map[string]any{
		mangos.OptionTLSConfig:              clientTLSConfig(caFile, certDomain),
		mangostlstcp.OptionHandshakeTimeout: timeout,
	}
	if err = sock.DialOptions("tls+tcp://"+addr, dialOpts); err != nil {
		if errc := sock.Close(); errc != nil && !isClosedSocketError(errc) {
			return nil, errc
		}

		return nil, Error{"Connect", "", ErrNoServer}
	}

	return sock, nil
}

// setConnectSocketOptions applies the message size, resend time and
// connect-time send/recv deadlines used while establishing a connection.
func setConnectSocketOptions(sock mangos.Socket, timeout time.Duration) error {
	if err := sock.SetOption(mangos.OptionMaxRecvSize, 0); err != nil {
		return err
	}

	if err := sock.SetOption(mangos.OptionRetryTime, clientRequestResendTime); err != nil {
		return err
	}

	// while connecting, bound send/recv by the supplied timeout so that
	// connect-readiness (the initial Ping below) fails fast if the server can be
	// dialled but does not respond. Once connected, the receive deadline is
	// widened to a generous floor (see requestTimeout / ClientMinRequestTimeout)
	// so individual requests are not subject to spurious 'receive time out's
	// under load; the send deadline stays short so requests still fail fast when
	// the server has gone away.
	if err := sock.SetOption(mangos.OptionRecvDeadline, timeout); err != nil {
		return err
	}

	return sock.SetOption(mangos.OptionSendDeadline, timeout)
}

// clientTLSConfig builds the TLS config for dialling the server, trusting the
// CA in caFile if it can be read.
func clientTLSConfig(caFile, certDomain string) *tls.Config {
	tlsConfig := &tls.Config{ServerName: certDomain}

	if caCert, err := os.ReadFile(filepath.Clean(caFile)); err == nil {
		certPool := x509.NewCertPool()
		certPool.AppendCertsFromPEM(caCert)
		tlsConfig.RootCAs = certPool
	}

	return tlsConfig
}

// establishServerInfo pings the server to confirm the application-level
// connection, populating ServerInfo and the client's derived timing fields, and
// reporting authentication failures consistently. On error it returns the
// client to hand back to the caller (non-nil only if closing the socket also
// failed, matching the original Connect behaviour).
func (c *Client) establishServerInfo(timeout time.Duration) (*Client, error) {
	si, err := c.Ping(timeout)
	if err != nil {
		return c.handlePingFailure(err)
	}

	c.ServerInfo = si
	c.touchInterval = dfltDuration(si.TouchInterval, ClientTouchInterval)
	c.retryWait = dfltDuration(si.RetryWait, ClientRetryWait)
	c.retryTime = dfltDuration(si.RetryTime, ClientRetryTime)
	c.percentMemoryKill = ClientPercentMemoryKill

	return nil, nil //nolint:nilnil // success: no client-to-return-on-error and no error.
}

// handlePingFailure closes the socket after a failed connect-time Ping and
// returns the error to report. It returns a non-nil client only if closing the
// socket also failed, matching the original Connect behaviour.
func (c *Client) handlePingFailure(pingErr error) (*Client, error) {
	if errc := c.sock.Close(); errc != nil {
		return c, errc
	}

	msg := ErrNoServer

	var jqerr Error
	if errors.As(pingErr, &jqerr) && jqerr.Err == ErrPermissionDenied {
		msg = ErrPermissionDenied
	}

	return nil, Error{"Connect", "", msg}
}

// ConnectUsingConfig calls ConnectWithTokenFile(), supplying values from user
// configuration available in the environment (config files and environment
// variables). To load the correct config, a deployment must be provided
// ('production' or 'development', whichever was used when starting the server).
//
// As with ConnectWithTokenFile(), the returned client picks up the new token of
// a manager that was cleanly stopped and started again.
func ConnectUsingConfig(ctx context.Context, deployment string, timeout time.Duration) (*Client, error) {
	config := internal.ConfigLoadFromCurrentDir(ctx, deployment)

	return ConnectWithTokenFile(config.ManagerHost+":"+config.ManagerPort, config.ManagerCAFile,
		config.ManagerCertDomain, config.ManagerTokenFile, timeout)
}

// Disconnect closes the connection to the jobqueue server. It is CRITICAL that
// you call Disconnect() before calling Connect() again in the same process.
func (c *Client) Disconnect() error {
	c.Lock()
	defer c.Unlock()

	if c.restClient != nil {
		c.restClient.CloseIdleConnections()
	}

	return c.sock.Close()
}

// Ping tells you if your connection to the server is working, returning static
// information about the server. If err is nil, it works. This is the only
// command that interacts with the server that works if a blank or invalid
// token had been supplied to Connect().
//
// timeout bounds how long we wait to send the ping and how long we wait for the
// server's reply, so that a ping into a manager that has gone (no pipe to send
// on until the socket's connect-timeout send deadline) or that still listens but
// no longer reads (the window during shutdown between its RPC readers stopping
// and its command socket closing) fails within the caller's own budget instead
// of on the socket's own deadlines. requestWithin can only narrow, so a ping on
// a socket whose deadlines are already shorter (Connect's readiness ping) is
// unaffected.
func (c *Client) Ping(timeout time.Duration) (*ServerInfo, error) {
	resp, err := c.requestWithin(&clientRequest{Method: "ping", Timeout: timeout}, timeout)
	if err != nil {
		return nil, err
	}

	return resp.SInfo, err
}

// DrainServer tells the server to stop spawning new runners, stop letting
// existing runners reserve new jobs, and exit once existing runners stop
// running. You get back a count of existing runners and an estimated time
// until completion for the last of those runners.
func (c *Client) DrainServer() (running int, etc time.Duration, err error) {
	return c.drainOrPauseServer("drain")
}

// drainOrPauseServer handles the response from drain or pause.
func (c *Client) drainOrPauseServer(method string) (running int, etc time.Duration, err error) {
	resp, err := c.request(&clientRequest{Method: method})
	if err != nil {
		return running, etc, err
	}

	s := resp.SStats
	running = s.Running
	etc = s.ETC

	return running, etc, err
}

// PauseServer tells the server to stop spawning new runners and stop letting
// existing runners reserve new jobs. (It is like DrainServer(), without
// stopping the server). You get back a count of existing runners and an
// estimated time until completion for the last of those runners.
func (c *Client) PauseServer() (running int, etc time.Duration, err error) {
	return c.drainOrPauseServer("pause")
}

// ResumeServer tells the server to start spawning new runners and start letting
// existing runners reserve new jobs. Use this after a PauseServer() call to
// resume normal operation.
func (c *Client) ResumeServer() error {
	_, err := c.request(&clientRequest{Method: "resume"})

	return err
}

// ShutdownServer tells the server to immediately cease all operations. Its last
// act will be to backup its internal database. Any existing runners will fail.
// Because the server gets shut down it can't respond with success/failure, so
// we indirectly report if the server was shut down successfully.
func (c *Client) ShutdownServer() bool {
	_, err := c.request(&clientRequest{Method: "shutdown"})
	if err != nil {
		return false
	}

	// wait a while for the server to stop responding to Pings. The deadline is
	// re-checked every pass rather than raced against in a select, so that a
	// ping's own duration cannot carry us past ClientShutdownTimeout.
	deadline := time.Now().Add(ClientShutdownTimeout)
	ticker := time.NewTicker(ClientShutdownTestInterval)

	defer ticker.Stop()

	for time.Now().Before(deadline) {
		<-ticker.C

		if _, err = c.Ping(ClientSuggestedPingTimeout); err != nil {
			return true
		}
	}

	return false
}

// BackupDB backs up the server's database to the given path. Note that
// automatic backups occur to the configured location without calling this.
//
// The backup is staged in a uniquely named file in path's own directory and
// then renamed over path, so a concurrent reader of path sees either the old
// file or the complete new one, and no other file of yours is disturbed. The
// staged bytes are not fsynced before the rename, so that covers a concurrent
// reader, not a machine that loses power mid-backup.
//
// The backup is a single file, a tar of the database's files, which an older
// wr that kept its database in a single BoltDB file cannot open.
//
// The backup is fetched in chunks, and the manager's store holds its
// checkpoint lock for the whole fetch, so its checkpoints and periodic backups
// wait. Up to 4 backups may be fetched from the manager at once, run one after
// another; while 4 are, another is refused with an error saying to try again
// once one has finished.
func (c *Client) BackupDB(path string) error {
	tmpPath, err := stageBackup(path, c.fetchBackup)
	if err != nil {
		return err
	}

	if err = os.Rename(tmpPath, path); err != nil {
		return errWithRemoval(err, tmpPath)
	}

	return nil
}

// Add adds new jobs to the job queue, but only if those jobs aren't already in
// there.
//
// If any were already there, you will not get an error, but the returned
// 'existed' count will be > 0. Note that no cross-queue checking is done, so
// you need to be careful not to add the same job to different queues.
//
// Note that if you add jobs to the queue that were previously added, Execute()d
// and were successfully Archive()d, the existed count will be 0 and the jobs
// will be treated like new ones, though when Archive()d again, the new Job will
// replace the old one in the database. To have such jobs skipped as "existed"
// instead, supply ignoreComplete as true.
//
// If the connection to the manager is lost after an add was sent but before
// its reply arrived, as when the manager stops, the manager may have added some
// or all of the jobs. An add with ignoreComplete true is then sent again as it
// was. One with ignoreComplete false is not, because a job its first copy added
// may have run and completed since, and would be added and run again; it is
// sent again with ignoreComplete true instead. Either way the jobs the first
// copy added are then counted as existing (see AddDuplicates.Resent). If, after
// sending it again with ignoreComplete true, any of the jobs was complete, it
// either completed after the first copy added it or was complete before and so
// was not added again, which cannot be told apart: the counts are returned with
// ErrResentAddSkippedComplete, and you can add those jobs again to rerun them.
// A manager too old to say which existing jobs were complete (see
// AddDuplicates.Breakdown) gives that error if any job existed. The same holds
// for AddAndReturnIDs, whose IDs then exclude the complete jobs, and for
// AddAndWait, which then returns the error without waiting.
//
// The envVars argument is a slice of ("key=value") strings with the environment
// variables you want to be set when the job's Cmd actually runs. Typically you
// would pass in os.Environ().
func (c *Client) Add(jobs []*Job, envVars []string, ignoreComplete bool) (added, existed int, err error) {
	return c.AddContext(context.Background(), jobs, envVars, ignoreComplete)
}

// AddWithWarnings is like Add, and also returns non-fatal warnings about the
// added jobs.
func (c *Client) AddWithWarnings(
	jobs []*Job,
	envVars []string,
	ignoreComplete bool,
) (added int, existed int, warnings AddWarnings, err error) {
	added, dups, warnings, err := c.AddWithDuplicates(jobs, envVars, ignoreComplete)

	return added, dups.Total(), warnings, err
}

// AddAndReturnIDs is like Add(), except that the internal IDs of jobs that are
// now in the queue are returned (including dups, excluding complete jobs). This
// is potentially expensive, so use Add() if you don't need these.
func (c *Client) AddAndReturnIDs(jobs []*Job, envVars []string, ignoreComplete bool) ([]string, error) {
	return c.AddAndReturnIDsContext(context.Background(), jobs, envVars, ignoreComplete)
}

// AddAndReturnIDsWithWarnings is like AddAndReturnIDs, and also returns
// non-fatal warnings about the added jobs.
func (c *Client) AddAndReturnIDsWithWarnings(
	jobs []*Job,
	envVars []string,
	ignoreComplete bool,
) (ids []string, warnings AddWarnings, err error) {
	return c.addAndReturnIDsWithWarnings(context.Background(), jobs, envVars, ignoreComplete)
}

// Modify modifies previously Add()ed jobs that are incomplete and not currently
// running.
//
// The first argument lets you choose which jobs to modify. The second argument
// lets you define what you want to change in them all. If you want to change
// the actual command line of a job, you can only modify 1 job (and you can't
// change it to match another job in the queue or that has completed; those
// requests will be silently ignored).
//
// For each modified job, returns a mapping of new internal job id to the old
// internal job id (which will typically be the same, unless something critical
// like the command line was changed).
func (c *Client) Modify(jes []*JobEssence, modifier *JobModifier) (modified map[string]string, err error) {
	if validationErr, invalid := modifier.validationError(); invalid {
		return nil, validationErr
	}

	keys := c.jesToKeys(jes)

	resp, err := c.request(&clientRequest{Method: requestMethodModify, Keys: keys, Modifier: modifier})
	if err != nil {
		return nil, err
	}

	return resp.Modified, err
}

// Reserve takes a job off the jobqueue. If you process the job successfully you
// should Archive() it. If you can't deal with it right now you should Release()
// it. If you think it can never be dealt with you should Bury() it. If you die
// unexpectedly, the job will automatically be released back to the queue after
// some time.
//
// If no job was available in the queue for as long as the timeout argument, nil
// is returned for both job and error. If your timeout is 0, you will wait
// indefinitely for a job.
//
// NB: if your jobs have schedulerGroups (and they will if you added them to a
// server configured with a RunnerCmd), this will most likely not return any
// jobs; use ReserveScheduled() instead.
func (c *Client) Reserve(timeout time.Duration) (*Job, error) {
	fr := false
	if !c.hasReserved {
		fr = true
		c.hasReserved = true
	}

	host, pid := reserveHostAndPid()

	resp, err := c.request(&clientRequest{
		Method: requestMethodReserve, Timeout: timeout, FirstReserve: fr, Host: host, Pid: pid,
		SchedulerID: c.reserveSchedulerID, Runner: c.reserveAsRunner,
	})
	if err != nil {
		return nil, err
	}

	return resp.Job, err
}

// ReserveScheduled is like Reserve(), except that it will only return jobs from
// the specified schedulerGroup.
//
// Based on the scheduler the server was configured with, it will group jobs
// based on their resource requirements and then submit runners to handle them
// to your system's job scheduler (such as LSF), possibly in different scheduler
// queues. These runners are told the group they are a part of, and that same
// group name is applied internally to the Jobs as the "schedulerGroup", so that
// the runners can reserve only Jobs that they're supposed to. Therefore, it
// does not make sense for you to call this yourself; it is only for use by
// runners spawned by the server.
func (c *Client) ReserveScheduled(timeout time.Duration, schedulerGroup string) (*Job, error) {
	fr := false
	if !c.hasReserved {
		fr = true
		c.hasReserved = true
	}

	host, pid := reserveHostAndPid()

	resp, err := c.request(&clientRequest{
		Method: requestMethodReserve, Timeout: timeout, SchedulerGroup: schedulerGroup, FirstReserve: fr,
		Host: host, Pid: pid, SchedulerID: c.reserveSchedulerID, Runner: c.reserveAsRunner,
	})
	if err != nil {
		return nil, err
	}

	return resp.Job, err
}

// executeCmd bundles the command to run with the plumbing used to capture and
// live-tail its STDOUT and STDERR.
type executeCmd struct {
	cmd                  *exec.Cmd
	errReader, outReader io.ReadCloser
	stderr, stdout       *prefixSuffixSaver
	liveStderr           *liveTailSaver
	liveStdout           *liveTailSaver
	stderrWait           <-chan error
	stdoutWait           <-chan error
}

// writeBackupTemp calls write to put the backup in tmp, then closes it.
// os.CreateTemp's mode is subject to the umask, so the mode the backup is
// meant to have is set explicitly.
func writeBackupTemp(tmp *os.File, write func(w io.Writer) error) error {
	if err := write(tmp); err != nil {
		_ = tmp.Close()

		return err
	}

	if err := tmp.Chmod(dbFilePermission); err != nil {
		_ = tmp.Close()

		return err
	}

	return tmp.Close()
}

// buildExecCmd builds the exec.Cmd that will run the job's command line jc,
// prefixing module loading and pipefail handling as needed and running under
// newgrp if the job has a Group.
func buildExecCmd(ctx context.Context, job *Job, shell, jc string) *exec.Cmd {
	if len(job.Modules) > 0 {
		jc = "module load --force " + shellquote.Join(job.Modules...) + "; " + jc
	}

	// we support arbitrary shell commands that may include semi-colons,
	// quoted stuff and pipes, so it's best if we just pass it to bash
	if strings.Contains(jc, " | ") {
		jc = "set -o pipefail; " + jc
	}

	if job.Group != "" {
		//nolint:gosec // our whole purpose is to run user-supplied commands.
		cmd := exec.CommandContext(ctx, "newgrp", job.Group)
		cmd.Stdin = strings.NewReader(jc)

		return cmd
	}

	return exec.CommandContext(ctx, shell, "-c", jc)
}

// prepareCommand builds the exec.Cmd for the job's (possibly module/pipefail
// adjusted) command line jc, wiring up STDOUT/STDERR capture and live-tailing.
func prepareCommand(ctx context.Context, job *Job, shell, jc string) (*executeCmd, error) {
	cmd := buildExecCmd(ctx, job, shell, jc)

	// we'll filter STDERR/OUT of the cmd to keep only the first and last line
	// of any contiguous block of \r terminated lines (to mostly eliminate
	// progress bars), and we'll store only up to stdSaverBytes of head and tail
	ec := &executeCmd{
		cmd:        cmd,
		stderr:     &prefixSuffixSaver{N: stdSaverBytes},
		stdout:     &prefixSuffixSaver{N: stdSaverBytes},
		liveStderr: &liveTailSaver{},
		liveStdout: &liveTailSaver{},
	}

	var err error

	ec.errReader, err = cmd.StderrPipe()
	if err != nil {
		return nil, fmt.Errorf("failed to create a pipe for STDERR from cmd [%s]: %w", jc, err)
	}

	ec.outReader, err = cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("failed to create a pipe for STDOUT from cmd [%s]: %w", jc, err)
	}

	ec.stderrWait = stdFilter(ec.errReader, io.MultiWriter(ec.stderr, ec.liveStderr))
	ec.stdoutWait = stdFilter(ec.outReader, io.MultiWriter(ec.stdout, ec.liveStdout))

	return ec, nil
}

// dockerMonitor holds the docker client plumbing used to monitor a job's
// container, and the id of the container once it has been identified.
type dockerMonitor struct {
	operator      *container.Operator
	interactor    container.Interactor
	monitorDocker string

	// jobKey is the Key() of the job we monitor for, which is the value of the
	// container.JobKeyLabel label on a container wr started for that job.
	jobKey string

	// callTimeout is how long any single docker API call we make is allowed to
	// take.
	callTimeout     time.Duration
	failures        int
	getFirstAppears bool
	givenUp         bool

	// diffAmbiguous notes that more than one container we could not rule out
	// appeared during this job's run, so no container can be adopted by
	// appearance any more; see adoptUnambiguousNewContainer.
	diffAmbiguous bool
	containerID   string
}

// setupDockerMonitor creates the docker client used to monitor the job's
// container if the job requests docker monitoring, returning nil if it does not.
// On failure the job is buried and an error returned.
func (c *Client) setupDockerMonitor(ctx context.Context, job *Job) (*dockerMonitor, error) {
	if job.MonitorDocker == "" {
		return nil, nil //nolint:nilnil // no docker monitoring requested is a valid, non-error result.
	}

	interactor, err := newDockerInteractor(dockerCallTimeout)
	if err != nil {
		return nil, c.buryWithCause(job, FailReasonDocker, err, "failed to create docker client")
	}

	dm, err := newDockerMonitor(ctx, job.MonitorDocker, job.Key(), interactor, dockerCallTimeout)
	if err != nil {
		return nil, c.buryWithCause(job, FailReasonDocker, err, "failed to get docker containers")
	}

	return dm, nil
}

// newDockerInteractor creates an Interactor for talking to the local docker
// daemon, that gives up on any request that takes longer than timeout.
//
// The timeout is applied to the client's HTTP requests, which no call path can
// bypass: the moby client single-flights its API version negotiation behind a
// plain mutex held across a request, so one deadline-less request to an
// unresponsive daemon would otherwise block every later call on this client
// regardless of their own deadlines.
func newDockerInteractor(timeout time.Duration) (container.Interactor, error) {
	cli, err := client.New(client.FromEnv, client.WithTimeout(timeout))
	if err != nil {
		return nil, err
	}

	return docker.NewInteractor(cli), nil
}

// newDockerMonitor creates a dockerMonitor for the container identified by
// monitorDocker (its --name, the path to its --cidfile, or "?" for the first
// container to appear), monitored using the given interactor and allowing
// timeout for each docker API call. jobKey is the Key() of the job being
// monitored, used to recognise a container that wr itself started for it.
//
// The containers that already exist are remembered, so that only a container
// that appears after this call can be adopted - and so killed - by the job,
// whichever way monitorDocker identifies it.
func newDockerMonitor(ctx context.Context, monitorDocker, jobKey string, interactor container.Interactor,
	timeout time.Duration,
) (*dockerMonitor, error) {
	dm := &dockerMonitor{
		operator:        container.NewOperator(interactor),
		interactor:      interactor,
		monitorDocker:   monitorDocker,
		jobKey:          jobKey,
		callTimeout:     timeout,
		getFirstAppears: monitorDocker == "?",
	}

	callCtx, cancel := dm.callCtx(ctx)
	defer cancel()

	if err := dm.operator.RememberCurrentContainers(callCtx); err != nil {
		return nil, err
	}

	return dm, nil
}

// callCtx returns ctx with dm.callTimeout applied, so that the docker calls
// made with it can't block for ever.
func (dm *dockerMonitor) callCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, dm.callTimeout)
}

// resolveContainerMem looks up (and caches) the monitored container's id and, if
// found, returns the larger of mem and the container's memory plus its CPU
// seconds.
//
// The docker calls it makes get dm.callTimeout to complete, and after
// dockerFailureTolerance consecutive failures it stops monitoring; see
// noteCallResult.
//
// It returns no error, deliberately: noteCallResult logs and counts every
// failure, and the job's command runs independently of docker's
// responsiveness, so all a failed reading costs the user is under-reported
// usage. Returned to Execute(), it would instead accumulate into myerr and so
// make job.TriggerBehaviours() run the on_failure behaviours - a cleanup_all,
// or any command the user chose - of a job whose command succeeded, on nothing
// worse than a docker daemon hiccup.
func (dm *dockerMonitor) resolveContainerMem(ctx context.Context, cmdDir string, mem int) (int, int) {
	if dm == nil || dm.givenUp {
		return mem, 0
	}

	callCtx, cancel := dm.callCtx(ctx)
	defer cancel()

	var findErr error

	if dm.containerID == "" {
		findErr = dm.findContainerID(callCtx, cmdDir)
	}

	if dm.containerID == "" {
		dm.noteCallResult(ctx, findErr)

		return mem, 0
	}

	dockerStats, errs := dm.interactor.ContainerStats(callCtx, dm.containerID)

	dm.noteCallResult(ctx, errors.Join(findErr, errs))

	if errs != nil {
		return mem, 0
	}

	return max(mem, dockerStats.MemoryMB), dockerStats.CPUSec
}

// noteCallResult records whether a round of docker calls worked, and gives up
// on monitoring this job's container after dockerFailureTolerance consecutive
// failures, logging why.
func (dm *dockerMonitor) noteCallResult(ctx context.Context, err error) {
	if err == nil {
		dm.failures = 0

		return
	}

	dm.failures++

	clog.Warn(ctx, "a docker call failed while monitoring a job's container",
		"container", dm.monitorDocker, "failures", dm.failures, "err", err)

	if dm.failures >= dockerFailureTolerance {
		dm.givenUp = true

		clog.Warn(ctx, "giving up on monitoring a job's docker container; its usage will be under-reported",
			"container", dm.monitorDocker)
	}
}

// killContainer kills the container being monitored, giving up after
// dm.callTimeout so that an unresponsive docker daemon can't make a kill
// request hang for ever.
//
// Unlike resolveContainerMem's readings, this error IS returned to Execute()
// and does reach the job's outcome: a kill we were asked to do and could not
// do leaves the user's container running, which is a real failure of this run
// and not something a later check can make good.
//
// With no container adopted there is nothing to kill, so docker is not called
// at all: an empty id is not a container the daemon would refuse, it is a
// request we must not make.
func (dm *dockerMonitor) killContainer(ctx context.Context) error {
	if dm.containerID == "" {
		return nil
	}

	callCtx, cancel := dm.callCtx(ctx)
	defer cancel()

	return dm.operator.KillContainer(callCtx, dm.containerID)
}

// findContainerID tries to identify the container to monitor, caching its id on
// success.
//
// The label match is only consulted when monitorDocker is "?", ie. when we
// would otherwise have to guess from the diff. It buys nothing on the other
// paths and would cost them an extra listing per poll: a --with_docker job's
// monitorDocker is never "?" but always its Key(), because Job.CmdLine() sets
// it before Execute() gets as far as setupDockerMonitor, and DockerRunCmd
// gives the container that same key as both its --name and its label value, so
// the by-name lookup already finds exactly the container the label match would
// have.
func (dm *dockerMonitor) findContainerID(ctx context.Context, cmdDir string) error {
	if dm.getFirstAppears {
		newContainers, newErr := dm.operator.GetNewContainers(ctx)

		// a container labelled as this job's is the one unambiguous answer,
		// since only wr sets that label and it says whose container this is,
		// so the diff is only fallen back on when no container claims us.
		if !dm.adoptLabelledNewContainer(newContainers) {
			dm.adoptUnambiguousNewContainer(ctx, newContainers)
		}

		return newErr
	}

	// monitorDocker might be the name of a new container
	dockerContainer, nameErr := dm.operator.GetNewContainerByName(ctx, dm.monitorDocker)
	if dockerContainer != nil {
		dm.containerID = dockerContainer.ID

		return nameErr
	}

	// monitorDocker might be a file path containing the id of a container
	dockerContainer, pathErr := dm.operator.GetNewContainerByPath(ctx, dm.monitorDocker, cmdDir)
	if dockerContainer != nil {
		dm.containerID = dockerContainer.ID
	}

	// nameErr is joined rather than dropped: it is how an unresponsive docker
	// daemon gets noticed (see noteCallResult) when we're looking for a
	// container by name.
	return errors.Join(nameErr, pathErr)
}

// addBsubEnv augments env with the PATH override and LSF emulation variables a
// bsub-mode job needs, so child jobs created via the bsub symlink can find the
// manager and inherit cloud/mount options.
func (c *Client) addBsubEnv(env []string, job *Job, prependPath, host, shell string) ([]string, error) {
	env = envOverride(env, []string{prependedPath(env, prependPath)})

	jobJSON, err := c.bsubConfigJSON(job, host)
	if err != nil {
		return nil, err
	}

	return envOverride(env, []string{
		"WR_BSUB_CONFIG=" + string(jobJSON),
		"WR_MANAGER_HOST=" + c.host,
		"WR_MANAGER_PORT=" + c.port,
		"LSF_SERVERDIR=/dev/null",
		"LSF_LIBDIR=/dev/null",
		"LSF_ENVDIR=/dev/null",
		"LSF_BINDIR=" + prependPath,
		"SHELL=" + shell,
	}), nil
}

// prependedPath returns a "PATH=" override that puts prependPath before the
// existing PATH value found in env (if any).
//
// An entry with no "=" in it defines nothing, as far as the C library's getenv()
// is concerned, so it is skipped: a job stored with a bare "PATH" gets
// prependPath alone, the same as one with no PATH at all, where reading it used
// to panic and kill the runner.
func prependedPath(env []string, prependPath string) string {
	for _, envvar := range env {
		name, path, ok := strings.Cut(envvar, "=")
		if ok && name == "PATH" {
			return "PATH=" + prependPath + ":" + path
		}
	}

	return "PATH=" + prependPath
}

// bsubConfigJSON marshals a simplified copy of job (carrying the details child
// jobs need) to JSON, burying the job and returning an error on failure.
func (c *Client) bsubConfigJSON(job *Job, host string) ([]byte, error) {
	// child jobs created via our bsub symlink need our requirements, deployment
	// (BsubMode) and host (so they know any mounts are expected to fail if they
	// run on the same host as us)
	simplified := &Job{
		Requirements: job.Requirements,
		BsubMode:     job.BsubMode,
		Host:         host,
	}
	if _, exists := job.Requirements.Other["cloud_shared"]; !exists {
		simplified.MountConfigs = job.MountConfigs
	}

	jobJSON, errm := json.Marshal(simplified)
	if errm != nil {
		errb := c.Bury(job, nil, fmt.Sprintf("could not convert job to JSON: %s", errm))

		extra := ""
		if errb != nil {
			extra = fmt.Sprintf(" (and burying the job failed: %s)", errb)
		}

		return nil, fmt.Errorf("could not convert job to JSON: %w%s", errm, extra)
	}

	return jobJSON, nil
}

// resolveWorkingDir works out the directory the command should run in. If the
// job's Cwd matters it is used directly and ("", "", nil) is returned; otherwise
// a unique hashed working directory is created and its cwd and tmp dir are
// returned (the job is buried and an error returned on failure).
func (c *Client) resolveWorkingDir(job *Job) (actualCwd, tmpDir string, err error) {
	if job.CwdMatters {
		return "", "", nil
	}

	// we'll create a unique location to work in
	actualCwd, tmpDir, err = mkHashedDir(job.Cwd, job.Key())
	if err != nil {
		buryErr := fmt.Errorf("could not create working directory: %w", err)

		errb := c.Bury(job, nil, FailReasonCwd, buryErr)
		if errb != nil {
			buryErr = fmt.Errorf("%w (and burying the job failed: %w)", buryErr, errb)
		}

		return "", "", buryErr
	}

	job.Lock()
	job.setActualCwd(actualCwd)
	job.Unlock()

	return actualCwd, tmpDir, nil
}

// ensureMachineRAM returns machineRAM if it is already known (non-zero),
// otherwise it tries to read the machine's total RAM in MB, falling back to the
// supplied (zero) value if that fails.
func ensureMachineRAM(machineRAM int) int {
	if machineRAM != 0 {
		return machineRAM
	}

	if ram, err := internal.ProcMeminfoMBs(); err == nil {
		return ram
	}

	return machineRAM
}

// peakMemNeedsKill reports whether peakmem has reached the configured kill
// fraction of the machine's RAM, meaning the command should be killed to protect
// the machine.
func (c *Client) peakMemNeedsKill(peakmem, machineRAM int) bool {
	return machineRAM > 0 && peakmem >= ((machineRAM/percentDivisor)*c.percentMemoryKill)
}

// recoveryExtra returns a " (and <action> failed: <err>)" suffix when err is
// non-nil, used to annotate a primary error with a failed recovery step.
func recoveryExtra(action string, err error) string {
	if err == nil {
		return ""
	}

	return fmt.Sprintf(" (and %s failed: %s)", action, err)
}

// unmountExtra attempts to unmount the job and returns a suffix describing any
// failure to do so.
func unmountExtra(job *Job) string {
	_, err := job.Unmount(true)

	return recoveryExtra("unmounting the job", err)
}

// joinExecErr accumulates errors encountered during Execute's cleanup: if newErr
// is nil it returns existing unchanged; if existing is nil it returns newErr;
// otherwise it wraps newErr onto existing using context.
func joinExecErr(existing, newErr error, context string) error {
	if newErr == nil {
		return existing
	}

	if existing == nil {
		return newErr
	}

	return fmt.Errorf("%w (and %s: %w)", existing, context, newErr)
}

// appendExecErr is like joinExecErr but joins with a semicolon, matching the
// post-execution error messages ("<existing>; <phrase>: <newErr>").
func appendExecErr(existing, newErr error, phrase string) error {
	if newErr == nil {
		return existing
	}

	if existing == nil {
		return newErr
	}

	return fmt.Errorf("%w; %s: %w", existing, phrase, newErr)
}

// mountedDirsToSkip decides, for a job with a unique working directory
// (actualCwd) and a set of mounted directories, which directories should be
// skipped when measuring disk usage and whether actualCwd itself should be
// checked. It returns any error from closing the directories it inspected.
func mountedDirsToSkip(uniqueMountedDirs []string, actualCwd, cmdDir string) (map[string]bool, bool, error) {
	dontCheckDirs := make(map[string]bool)

	if actualCwd == "" {
		return dontCheckDirs, false, nil
	}

	if len(uniqueMountedDirs) == 0 {
		return dontCheckDirs, true, nil
	}

	var closeErr error

	for _, dir := range uniqueMountedDirs {
		if dirIsEmpty(dir, &closeErr) {
			continue
		}

		if dir == cmdDir {
			// a mounted dir is the working dir itself, so don't check it.
			return dontCheckDirs, false, closeErr
		}

		if strings.HasPrefix(dir, actualCwd) {
			dontCheckDirs[dir] = true
		}
	}

	return dontCheckDirs, true, closeErr
}

// dirIsEmpty reports whether dir could be opened and is empty, accumulating any
// error from closing it into closeErr.
func dirIsEmpty(dir string, closeErr *error) bool {
	d, erro := os.Open(filepath.Clean(dir))
	if erro != nil {
		return false
	}

	files, errr := d.Readdir(1)
	*closeErr = joinExecErr(*closeErr, d.Close(), "closing dir failed")

	return (errr == nil || errors.Is(errr, io.EOF)) && len(files) == 0
}

// ensureCwdExists makes sure the job's working directory exists, creating it if
// necessary, burying the job and returning an error if it cannot be created.
func (c *Client) ensureCwdExists(job *Job) error {
	if fi, errf := os.Stat(filepath.Clean(job.Cwd)); errf == nil && fi.Mode().IsDir() {
		return nil
	}

	errm := os.MkdirAll(filepath.Clean(job.Cwd), os.ModePerm)

	if _, errs := os.Stat(filepath.Clean(job.Cwd)); errs != nil {
		errb := c.Bury(job, nil, FailReasonCwd)

		extra := ""
		if errb != nil {
			extra = fmt.Sprintf(" (and burying the job failed: %s)", errb)
		}

		return fmt.Errorf("working directory [%s] does not exist%s: %w", job.Cwd, extra, errm)
	}

	return nil
}

// cleanupUnstartedWorkSpace removes the working directory Execute made for a run
// whose command never started. Every failure between resolveWorkingDir and a
// successful cmd.Start() returns without the job's behaviours running, so nothing
// else would remove that directory, and the abandoned leaf also stops
// rmEmptyDirsIn reclaiming the hashed levels above it. The behaviours are
// deliberately not run: OnFailure would execute the user's `run` command on, say,
// a mount failure.
//
// The one exception is a kill that arrives before the start
// (buryKilledBeforeStart), which does run the behaviours: the user asked for the
// kill, and it should act the same whether or not the command had started. The
// directory is still removed here afterwards, if a cleanup behaviour has not
// already done so, since nothing ran in it.
//
// Unmounting comes FIRST, and a failed unmount deletes nothing at all: the
// pre-start failure paths do not all unmount, a Job with no ActualCwd-relative
// Mount has the working directory itself as a mount point, and deleting through a
// live mount would delete the user's remote data. A leaked workspace is
// recoverable; that is not. Job.Unmount is safe to call twice.
//
// Failures are logged rather than returned because Execute's myerr is a plain
// local returned at the end of the function, so a deferred assignment to it
// after an early return would be dropped.
func cleanupUnstartedWorkSpace(ctx context.Context, job *Job) {
	snap := job.workSpaceSnapshot()

	if _, err := job.Unmount(true); err != nil {
		clog.Warn(ctx, "not removing the working directory of a run that never started, "+
			"since unmounting it first failed", "dir", snap.actualCwd, "err", err)

		return
	}

	if err := snap.cleanupWorkSpace(); err != nil {
		clog.Warn(ctx, "could not remove the working directory of a run that never started",
			"dir", snap.actualCwd, "err", err)
	}
}

// removeJobTmpDir reclaims the TMPDIR Execute gave a run, which every exit must
// do: a Job with no cleanup Behaviour keeps its working directory, so nothing
// else would remove the tmp dir beside it. The removal is made through the proven
// workspace descent rather than by path string; see
// jobWorkSpaceSnapshot.removeTmpDir.
//
// Failures are logged rather than returned for the reason
// cleanupUnstartedWorkSpace logs its own: Execute's myerr is a plain local, so
// assigning to it in this defer changes nothing.
func removeJobTmpDir(ctx context.Context, job *Job) {
	snap := job.workSpaceSnapshot()

	if err := snap.removeTmpDir(); err != nil {
		clog.Warn(ctx, "could not remove the job's tmp dir",
			"dir", filepath.Join(filepath.Dir(snap.actualCwd), createdTmpName), "err", err)
	}
}

// Execute runs the given Job's Cmd and blocks until it exits. Then any Job
// Behaviours get triggered as appropriate for the exit status.
//
// The Cmd is run using the environment variables set when the Job was Add()ed,
// or the current environment is used if none were set.
//
// The Cmd is also run within the Job's Cwd. If CwdMatters is false, a unique
// subdirectory is created within Cwd, and that is used as the actual working
// directory. When creating these unique subdirectories, directory hashing is
// used to allow the safe running of 100s of thousands of Jobs all using the
// same Cwd (that is, we will not break the directory listing of Cwd).
// Furthermore, a sister folder will be created in the unique location for this
// Job, the path to which will become the value of the TMPDIR environment
// variable. Once the Cmd exits, this temp directory will be deleted and the
// path to the actual working directory created will be in the Job's ActualCwd
// property. The unique folder structure itself can be wholly deleted through
// the Job behaviour "cleanup".
//
// If any environment modules were set when the Job was Add()ed, they are force
// loaded before execution of the Cmd.
//
// If any remote file system mounts have been configured for the Job, these are
// mounted prior to running the Cmd, and unmounted afterwards.
//
// If WithDocker or WithSingularity has been set, the Cmd is run within the
// corresponding container image, with any additional ContainerMounts mounted.
// With docker, the Cmd runs as the calling user unless ContainerImageUser has
// been set.
//
// Internally, Execute() calls Mount() and Started() and keeps track of peak RAM
// and disk used. It regularly calls Touch() on the Job so that the server knows
// we are still alive and handling the Job successfully. It also intercepts
// SIGTERM, SIGINT, SIGQUIT, SIGUSR1 and SIGUSR2, sending SIGKILL to the running
// Cmd and returning Error.Err(FailReasonSignal); you should check for this and
// exit your process. Finally it calls Unmount() and TriggerBehaviours().
//
// If Kill() is called while executing the Cmd, the next internal Touch() call
// will result in the Cmd being killed and the job being Bury()ied. If that Touch()
// comes before the Cmd has started, the Cmd is not started at all, and the job is
// buried in the same way.
//
// If no error is returned, the Cmd will have run OK, exited with status 0, and
// been Archive()d from the queue while being placed in the permanent store.
// Otherwise, it will have been Release()d or Bury()ied as appropriate.
//
// The supplied shell is the shell to execute the Cmd under, ideally bash
// (something that understands the command "set -o pipefail").
//
// You have to have been the one to Reserve() the supplied Job, or this will
// immediately return an error. NB: the peak RAM tracking assumes we are running
// on a modern linux system with /proc/*/smaps.
//
// The bulk of the per-phase work (command setup, working dir, mounts, env,
// docker monitoring, outcome classification and the final state reporting) has
// been extracted into helpers. What remains here is the orchestration of two
// long-lived goroutines (the touch loop and the resource-monitor loop) that
// share mutable state under stateMutex and a set of channels, plus the
// deferred cleanups that must run in this scope. Splitting that choreography
// across methods would obscure it and risk a concurrency regression in this
// timing-sensitive path, so its residual gocognit/nestif are tolerated here.
//
//nolint:gocognit,nestif,gocyclo,cyclop,funlen,maintidx // see note above: irreducible goroutine/cleanup orchestration.
func (c *Client) Execute(ctx context.Context, job *Job, shell string) error {
	ctx = clog.ContextWithJobKey(ctx, job.Key())
	// quickly check upfront that we Reserve()d the job; this isn't required
	// for other methods since the server does this check and returns an error,
	// but in this case we want to avoid starting to execute the command before
	// finding out about this problem
	if c.clientid != job.ReservedBy {
		return Error{clientOpExecute, job.Key(), ErrMustReserve}
	}

	if err := c.ensureCwdExists(job); err != nil {
		return err
	}

	var dirsToCheckDiskSpace []string

	actualCwd, tmpDir, err := c.resolveWorkingDir(job)
	if err != nil {
		return err
	}

	// registered BEFORE the cleanup below, so that LIFO runs it AFTER: that
	// cleanup unmounts first and deletes nothing at all when the unmount fails,
	// and a Job's TMPDIR can be inside a live mount or hold a mount's cache.
	if tmpDir != "" {
		defer removeJobTmpDir(ctx, job)
	}

	// one seam covers every way this run can fail before its command starts; see
	// cleanupUnstartedWorkSpace.
	cmdStarted := false

	defer func() {
		if cmdStarted || actualCwd == "" {
			return
		}

		cleanupUnstartedWorkSpace(ctx, job)
	}()

	if tmpDir != "" {
		dirsToCheckDiskSpace = append(dirsToCheckDiskSpace, tmpDir)
	}

	// we have a convenience feature that can run Cmd in a container, so get
	// possibly modified Cmd; its cmd file goes in the Job's own TMPDIR, so that
	// it goes with the workspace even if we die before cmdLineCleanup
	jc, cmdLineCleanup, err := job.CmdLine(ctx, tmpDir)
	if err != nil {
		return fmt.Errorf("failed to set up cmd file: %w", err)
	}
	defer cmdLineCleanup()

	ec, err := prepareCommand(ctx, job, shell, jc)
	if err != nil {
		return err
	}

	cmd := ec.cmd
	cmd.Dir = cmp.Or(actualCwd, job.Cwd)
	errReader, outReader := ec.errReader, ec.outReader
	stderr, stdout := ec.stderr, ec.stdout
	liveStderr, liveStdout := ec.liveStderr, ec.liveStdout
	stderrWait, stdoutWait := ec.stderrWait, ec.stdoutWait

	// before doing any other pre-start tasks, which might take time, start
	// touching the job, and keep doing so until after we've run the job and
	// carried out post-exit tasks
	liveState := newExecuteLiveState(actualCwd, liveStdout, liveStderr)
	// server-provided default (< its ItemTTR), overridable per client
	touchTicker := time.NewTicker(c.currentTouchInterval())

	serverContact := &serverContactState{}
	stopTouching := make(chan bool, executeStopChannelBuffer)
	stopChecking := make(chan bool, executeStopChannelBuffer)

	// A kill the server asks for can come back on any touch, including one made
	// before the command has started, when there is nothing yet to kill.
	// killCalled records the request and killCmd, nil until cmd.Start, is how it
	// is carried out; whichever of the touch loop and the start of the command
	// sees both first does the kill, so it happens exactly once, and a kill that
	// arrives before the start stops the command from being started at all.
	//
	// Once the command has been waited for, its pid is free for reuse, so
	// cmdWaited then turns every kill into a no-op, and the touch loop ignores a
	// kill it hears about after that: the command ended of its own accord.
	// killCmd reports whether it acted, and a kill that did not act must not
	// change how the job is reported, whatever asked for it.
	//
	// killMu guards killCalled and killCmd, and cmdWaited is set under it, so
	// that the touch loop's decision to kill is ordered with the wait. It is
	// never held across anything that blocks, or while taking stateMutex, which
	// Execute holds for all of its post-exit work: the touch loop must never
	// wait on stateMutex, or it would stop touching, and stop handling
	// stopTouching, for as long as behaviours, unmounting and uploading take.
	var (
		stateMutex sync.Mutex
		killMu     sync.Mutex
		killCalled bool
		killCmd    func() (bool, error)
		killErr    error
		cmdWaited  atomic.Bool
	)

	// serverKillErr is kept apart from killErr, which the checking goroutine
	// writes, and is written unguarded: Execute reads it only after
	// <-killDoneCh, which orders the two, and taking stateMutex here would
	// deadlock against Execute holding it while waiting on that channel. What
	// killDoneCh carries is whether the kill acted.
	var serverKillErr error

	// killForServer always sends on killDoneCh, since Execute waits on it
	// whenever killCalled is set, and returns whether the kill acted: it does
	// not if the command was waited for after the kill was decided on.
	killDoneCh := make(chan bool, 1)
	killForServer := func() bool {
		acted, errk := killCmd()
		serverKillErr = errk

		killDoneCh <- acted

		if acted {
			stopChecking <- true
		}

		return acted
	}

	go func() {
		for {
			select {
			case <-touchTicker.C:
				kc, errf := c.touch(job, liveState.snapshot())
				if kc {
					killMu.Lock()

					if cmdWaited.Load() {
						killMu.Unlock()

						continue
					}

					first := !killCalled
					killCalled = true
					started := killCmd != nil
					killMu.Unlock()

					if !first {
						continue
					}

					clog.Warn(ctx, "kill requested externally")

					if !started {
						continue
					}

					if c.beforeServerKillHook != nil {
						c.beforeServerKillHook()
					}

					// the kill runs apart from this loop, and whether or not it
					// acts, Execute has still to finish and report, so keep
					// touching until told to stop. Killing can take a while (it
					// waits for the command's children to die), and it is these
					// touches that stop the manager deciding meanwhile that the
					// job is lost.
					go killForServer()

					continue
				}

				if errf != nil {
					// we may have lost contact with the manager; this is OK. We
					// will keep trying to touch until it works
					serverContact.recordTouchResult(errf)
					clog.Warn(ctx, "could not touch", "err", errf)

					continue
				}

				serverContact.recordTouchResult(nil)
			case <-stopTouching:
				touchTicker.Stop()

				return
			}
		}
	}()

	defer func() {
		stopTouching <- true
	}()

	// the problems met besides the command's own outcome; see resultErr.
	var problems execProblems

	var (
		onCwd       bool
		prependPath string
	)
	if job.BsubMode != "" {
		// create our bsub symlinks in a tmp dir
		prependPath, err = os.MkdirTemp("", lsfEmulationDir)
		if err != nil {
			stopTouching <- true

			return c.buryWithCause(job, FailReasonCwd, err, "could not create lsf emulation directory")
		}
		// this runs after Execute has decided what to return, so can only be
		// logged.
		defer func() {
			if errr := os.RemoveAll(prependPath); errr != nil {
				clog.Warn(ctx, "could not remove the lsf emulation dir", "dir", prependPath, "err", errr)
			}
		}()

		err = c.createLSFSymlinks(prependPath, job)
		if err != nil {
			return err
		}

		onCwd = job.CwdMatters
	}

	// if we are a child job of another running on the same host, we expect
	// mounting to fail since we're running in the same directory as our
	// parent
	var mountCouldFail bool

	host, err := os.Hostname()
	if err != nil {
		host = localhost
	}

	if jsonStr := job.Getenv("WR_BSUB_CONFIG"); jsonStr != "" {
		configJob := &Job{}
		if erru := json.Unmarshal([]byte(jsonStr), configJob); erru == nil && configJob.Host == host {
			mountCouldFail = true
			// *** but the problem with this is, the parent job could finish
			// while we're still running, and unmount!...
		}
	}

	// we'll mount any configured remote file systems
	uniqueCacheDirs, uniqueMountedDirs, err := job.Mount(onCwd)
	if err != nil && !mountCouldFail {
		if strings.Contains(err.Error(), "fusermount exited with code 256") {
			// *** not sure what causes this, but perhaps trying again after a
			// few seconds will help?
			<-time.After(fusermountRetryDelaySeconds * time.Second)

			uniqueCacheDirs, uniqueMountedDirs, err = job.Mount()
		}

		if err != nil {
			stopTouching <- true

			buryErr := fmt.Errorf("failed to mount remote file system(s): %w (%s)", err, os.Environ())

			return c.buryWrapErr(job, FailReasonMount, buryErr)
		}
	}

	// later, check mount cache dirs for disk usage
	if len(uniqueCacheDirs) > 0 {
		dirsToCheckDiskSpace = append(dirsToCheckDiskSpace, uniqueCacheDirs...)
	}

	// later, check unmounted parts of unique cwd for disk usage, or mounted
	// parts that start off empty
	dontCheckDirs, addCwd, dirCloseErr := mountedDirsToSkip(uniqueMountedDirs, actualCwd, cmd.Dir)
	problems.add(dirCloseErr, "closing dir failed")

	if addCwd {
		dirsToCheckDiskSpace = append(dirsToCheckDiskSpace, actualCwd)
	}

	// and we'll run it with the environment variables that were present when
	// the command was first added to the queue (or if none, current env vars,
	// and in either case, including any overrides) *** we need a way for users
	// to update a job with new env vars
	env, err := job.Env()
	if err != nil {
		stopTouching <- true

		extra := recoveryExtra("burying the job", c.Bury(job, nil, FailReasonEnv))
		extra += unmountExtra(job)

		return fmt.Errorf("failed to extract environment variables for job [%s]: %w%s", job.Key(), err, extra)
	}

	env = envWithRunDirs(env, jobRunDirs{cwd: job.Cwd, actualCwd: actualCwd, tmp: tmpDir}, job.ChangeHome)

	if prependPath != "" {
		env, err = c.addBsubEnv(env, job, prependPath, host, shell)
		if err != nil {
			return err
		}
	}

	cmd.Env = env

	// if docker monitoring has been requested, try and get the docker client
	// now and fail early if we can't
	dm, err := c.setupDockerMonitor(ctx, job)
	if err != nil {
		stopTouching <- true

		return err
	}

	// intercept certain signals (under LSF and SGE, SIGUSR2 may mean out-of-
	// time, but there's no reliable way of knowing out-of-memory, so we will
	// just treat them all the same)
	sigs := make(chan os.Signal, executeSignalChannelBuffer)

	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM, syscall.SIGQUIT, syscall.SIGUSR1, syscall.SIGUSR2)
	defer signal.Stop(sigs)

	killMu.Lock()
	killedBeforeStart := killCalled
	killMu.Unlock()

	if killedBeforeStart {
		stopTouching <- true

		//nolint:contextcheck // behaviours run detached from the cancellable job context
		return c.buryKilledBeforeStart(job, jc)
	}

	// start running the command
	endT := time.Now().Add(job.Requirements.Time)

	err = cmd.Start()
	if err != nil {
		stopTouching <- true

		return c.reportStartFailure(job, jc, err)
	}

	// the start time reported to the manager, however late the report gets
	// there.
	cmdStartTime := time.Now()

	// taken once the command has exec'd, see commandPeakRSSMB().
	runnerPeakRSS := ownPeakRSS()

	// the run owns its workspace from here on: the c.Started failure path below
	// and the normal exit path both trigger the job's behaviours.
	cmdStarted = true

	killMu.Lock()
	killStartedCmd := c.newKillCmd(ctx, job, cmd, dm)
	killCmd = func() (bool, error) {
		if cmdWaited.Load() {
			return false, nil
		}

		return true, killStartedCmd()
	}
	killedDuringStart := killCalled
	killMu.Unlock()

	if killedDuringStart {
		killForServer()
	}

	clog.Info(ctx, "started executing", "cmd", job.loggableCmd(), "pid", cmd.Process.Pid)

	// set up OOM monitoring in the background: its /proc and cgroupfs reads
	// can wait in the kernel without bound, and nothing may stop us waiting
	// for and reporting the command.
	pendingOOMMonitor := c.startOOMMonitor(cmd.Process.Pid)

	// report to the server that we've started the job (its pid, our host). A
	// definitive rejection (the job is not, or is no longer, ours to run) still
	// kills the command to avoid a double-run, but a TRANSIENT failure of this
	// outbound report (server slow or briefly unreachable, e.g. "receive time
	// out" under saturation) must NOT destroy the healthy running command: we
	// keep it running, let the ongoing touch loop hold the job's TTR, and re-send
	// the report in the background until it lands. Server slowness then costs
	// latency, not lost work - mirroring the touch loop, which likewise tolerates
	// transient errors and only kills on an explicit server signal.
	//nolint:contextcheck // behaviours run detached from the cancellable job context
	killAfterStartFailure := func(startErr error) error {
		// kill the command (and don't bother trying to Release(); it will
		// auto-Release)
		extra := recoveryExtra("killing the cmd", cmd.Process.Kill())
		extra += recoveryExtra("triggering behaviours", job.TriggerBehaviours(false))
		extra += unmountExtra(job)

		return fmt.Errorf("command [%s] started running, but I killed it due to a jobqueue server error: %w%s",
			job.Cmd, startErr, extra)
	}

	//nolint:contextcheck // transitively calls internal.CurrentIP, a self-contained local-IP lookup with its own context
	startReq, err := c.startedRequest(job, cmd.Process.Pid, cmdStartTime)
	if err != nil {
		// we couldn't even build the report (e.g. cannot determine our IP): a
		// local failure, so bail out and kill as before.
		return killAfterStartFailure(err)
	}

	// a start report the manager has not yet acknowledged, which must be settled
	// before the final state is reported.
	var unackedStart *pendingStartReport

	if _, err = c.request(startReq); err != nil {
		if isDefinitiveReject(err) {
			return killAfterStartFailure(err)
		}

		// transient failure: keep the healthy command running and re-report in
		// the background; the touch loop keeps the job alive via its TTR.
		serverContact.recordTouchResult(err)
		clog.Warn(ctx, "could not report command start to server; keeping the healthy "+
			"command running and re-reporting in the background", "err", err)

		unackedStart = newPendingStartReport(startReq, serverContact)
		c.retryStartReport(ctx, unackedStart)

		defer unackedStart.stopRetrying()
	}

	// update peak mem and disk used by command, and check if we use too much
	// resources, every second. Also check for signals
	peakmem := 0

	var peakdisk int64

	dockerCPU := 0
	resourceTicker := time.NewTicker(1 * time.Second)
	machineRAM := 0
	exceededMemEstimate := false
	killedForMem := false
	ranoutTime := false
	ranoutDisk := false
	signalled := false
	signalledAfterExit := false

	var closeErr error

	diskUsageCheck := func() (int64, error) {
		var used int64

		for _, dir := range dirsToCheckDiskSpace {
			var (
				thisUsed int64
				thisErr  error
			)
			if dir == actualCwd {
				thisUsed, thisErr = currentDisk(dir, dontCheckDirs)
			} else {
				thisUsed, thisErr = currentDisk(dir)
			}

			if thisErr != nil {
				return 0, thisErr
			}

			used += thisUsed
		}

		return used, nil
	}
	finishedChecking := newCheckingRendezvous()

	go func() {
		// closeErr and killErr are written here but read by Execute() once the
		// checking rendezvous is over, and that rendezvous can now give up on
		// this goroutine, so their writes take stateMutex like the other shared
		// state does.
		closeReaders := func() {
			stateMutex.Lock()
			defer stateMutex.Unlock()

			errc := errReader.Close()
			if errc != nil {
				closeErr = errc
			}

			errc = outReader.Close()
			if errc != nil {
				closeErr = errc
			}
		}

		// killForCheck kills the command for a reason this goroutine found. The
		// kill is made outside stateMutex, since it can block (killing a docker
		// container, or waiting for children to die), and record then notes,
		// under stateMutex, whether it acted.
		killForCheck := func(record func(acted bool)) {
			finishedChecking.killing()

			acted, errk := killCmd()

			stateMutex.Lock()
			defer stateMutex.Unlock()

			killErr = errk

			record(acted)
		}

		volume := local.NewVolume(job.Cwd)

	CHECKING:
		for {
			select {
			case signal := <-sigs:
				clog.Warn(ctx, "aborting due to signal", "sig", signal.String())

				killForCheck(func(acted bool) {
					if acted && time.Now().After(endT) {
						// we allow things to go over time, but if signalled, we
						// now know it may be because we used too much time
						ranoutTime = true
					}

					// a signal that came after the command had exited did not
					// end it, but still asks the runner to stop.
					signalled = acted
					signalledAfterExit = !acted
				})
				closeReaders()

				break CHECKING
			case <-resourceTicker.C:
				// always see if we've run out of disk space on the machine, in
				// which case abort
				if volume.NoSpaceLeft(ctx) {
					clog.Warn(ctx, "aborting due to lack of disk space")

					killForCheck(func(acted bool) { ranoutDisk = acted })
					closeReaders()

					break CHECKING
				}

				// get current memory usage
				mem, errf := currentMemory(job.Pid)

				// deal with docker monitoring
				mem, cpuS := dm.resolveContainerMem(ctx, cmd.Dir, mem)

				// get current disk usage
				disk, errd := diskUsageCheck()

				// like the reads above, this /proc walk can be slow on a busy
				// node, so is made outside stateMutex, which Execute() needs to
				// report the command's end
				treeCPU := c.processTreeCPUtime(cmd.Process.Pid)

				// now update peaks
				stateMutex.Lock()

				if errf == nil && mem > peakmem {
					peakmem = mem

					if commandExceededMemoryEstimate(peakmem, job.Requirements.RAM) {
						exceededMemEstimate = true

						machineRAM = ensureMachineRAM(machineRAM)

						if c.peakMemNeedsKill(peakmem, machineRAM) {
							stateMutex.Unlock()
							killForCheck(func(acted bool) { killedForMem = acted })

							break CHECKING
						}
					}
				}

				if cpuS > dockerCPU {
					dockerCPU = cpuS
				}

				if errd == nil && disk > peakdisk {
					peakdisk = disk
				}

				cpuTime := treeCPU + time.Duration(dockerCPU)*time.Second
				liveState.updateResources(peakmem, peakdisk, cpuTime)
				stateMutex.Unlock()
			case <-stopChecking:
				closeReaders()

				break CHECKING
			}
		}

		finishedChecking.finished()
	}()

	// wait for the command to exit
	errsew := <-stderrWait
	errsow := <-stdoutWait

	// the command can only be looked up in /proc until we wait for it, so give a
	// monitor still being set up a short time to be ready, then go without.
	oomMonitor := pendingOOMMonitor.await(oomMonitorReadWait)

	err = cmd.Wait()

	killMu.Lock()
	cmdWaited.Store(true)

	serverKillCalled := killCalled

	killMu.Unlock()

	if c.afterWaitHook != nil {
		c.afterWaitHook()
	}

	resourceTicker.Stop()

	stopChecking <- true

	switch finishedChecking.awaitReport(checkingReportWait, checkingFinishTimeout) {
	case checkingStillReading:
		clog.Info(ctx, checkingStillReadingMsg, "cmd", job.Cmd)
	case checkingKillAbandoned:
		clog.Warn(ctx, checkingKillAbandonedMsg, "cmd", job.Cmd)
	case checkingStopped:
	}

	stateMutex.Lock()
	defer stateMutex.Unlock()

	endTime := time.Now()

	if serverKillCalled {
		serverKillCalled = <-killDoneCh

		if killErr == nil {
			killErr = serverKillErr
		}
	}

	// though we have tried to track peak memory while the cmd ran (mainly to
	// know if we use too much memory and kill during a run), our method might
	// miss a peak that cmd.ProcessState can tell us about, so use that if
	// higher
	peakmem = max(peakmem, commandPeakRSSMB(cmd.ProcessState, runnerPeakRSS))

	// include our OWN memory usage in the peakmem of the command, since the
	// peak memory is used to schedule us in the job scheduler, which may
	// kill us for using more memory than expected: we need to allow for our
	// own memory usage.
	//
	// We deliberately measure only our own Pss here, NOT our children: by this
	// point the job command has already exited (cmd.Wait() above) and its peak
	// RSS has already been folded into peakmem via cmd.ProcessState's rusage
	// Maxrss just above. Summing children would therefore add nothing useful
	// (the only child, the job command, is gone) while paying for a full
	// /proc walk (gopsutil Children()), which is expensive per job on a busy
	// host. ownMemoryMB avoids that scan.
	ourmem, cmerr := ownMemoryMB()
	if cmerr != nil {
		ourmem = 10
	}

	peakmem += ourmem

	// get a final read on disk usage, for jobs that produce output after the
	// last ticker fired
	finalDisk, errd := diskUsageCheck()
	if errd == nil && finalDisk > peakdisk {
		peakdisk = finalDisk
	}

	exceededMemEstimate = commandExceededMemoryEstimate(peakmem, job.Requirements.RAM)

	// the unmount below can decide the job must be redone even when the
	// command itself worked, so its verdict is kept here and folded into the
	// command's own outcome after classification.
	var unmountOutcome execOutcome

	var mayBeTemp string
	if job.UntilBuried > 1 {
		mayBeTemp = ", which may be a temporary issue, so it will be tried again"
	}

	finalStdErr := bytes.TrimSpace(stderr.Bytes())

	problems.add(killErr, "killing the cmd also failed")

	if closeErr != nil && !strings.Contains(closeErr.Error(), "file already closed") {
		problems.add(closeErr, "closing stderr/out of the cmd also failed")
	}

	// run behaviours
	//nolint:contextcheck // behaviours run detached from the cancellable job context
	berr := job.TriggerBehaviours(err == nil && len(problems) == 0)
	problems.add(berr, "behaviour(s) also had problem(s)")

	// try and unmount now, because if we fail to upload files, we'll have to
	// start over
	logs, unmountErr := job.Unmount()
	if unmountErr != nil {
		if strings.Contains(unmountErr.Error(), "failed to upload") {
			// muxfys keeps the cache directory that holds the files which
			// failed to upload, and names its path in the unmount error. wr has
			// no way to complete the upload from here, and the job's output
			// only counts once it is on the remote, so the job must be redone -
			// from scratch, whether it is released and retried below, or buried
			// and retried by hand later. Nothing will therefore ever read those
			// kept files, so wr deletes them instead of leaving them on the
			// node's disk for nobody; this is the one place that may, being the
			// only one that knows the upload has already failed.
			unmountOutcome = execOutcome{
				dorelease:  true,
				failreason: FailReasonUpload,
				exitcode:   exitCodeUploadFailure,
			}

			problems.add(job.rmMuxfysCaches(), "deleting the un-uploaded mount cache also failed")
		}

		problems.add(unmountErr, "unmounting also caused problem(s)")
	}

	// the mount logs are only worth adding to the job's stderr if the job did
	// not simply succeed: either the command failed (classifyExecOutcome then
	// always buries or releases it) or its output failed to upload.
	jobFailed := err != nil || unmountOutcome.dorelease

	finalStdErr = appendExecProblems(finalStdErr, jobFailed, logs, berr, errsew)

	finalStdOut := bytes.TrimSpace(stdout.Bytes())
	if errsow != nil {
		finalStdOut = append(finalStdOut, "\n\nSTDOUT handling problems:\n"...)
		finalStdOut = append(finalStdOut, errsow.Error()...)
	}

	outcome := c.classifyExecOutcome(execOutcomeInput{
		err:                 err,
		cmd:                 cmd,
		job:                 job,
		finalStdOut:         finalStdOut,
		finalStdErr:         finalStdErr,
		mayBeTemp:           mayBeTemp,
		oomMonitor:          oomMonitor,
		serverContact:       serverContact,
		peakmem:             peakmem,
		exceededMemEstimate: exceededMemEstimate,
		flags: execRunFlags{
			ranoutDisk: ranoutDisk, signalled: signalled, ranoutTime: ranoutTime,
			killCalled: serverKillCalled, killedForMem: killedForMem,
		},
	})

	outcome = combineExecOutcomes(unmountOutcome, outcome)
	myerr := problems.resultErr(ctx, job, outcome)
	exitcode := outcome.exitcode

	// now we've done everything time-consuming so can stop touching the job
	stopTouching <- true

	jes := &JobEndState{
		Cwd:      actualCwd,
		Exitcode: exitcode,
		PeakRAM:  peakmem,
		PeakDisk: peakdisk,
		CPUtime:  cmd.ProcessState.SystemTime() + cmd.ProcessState.UserTime() + time.Duration(dockerCPU)*time.Second,
		EndTime:  endTime,
		Stdout:   compressStd(finalStdOut),
		Stderr:   compressStd(finalStdErr),
		Exited:   true,
	}

	hadProblems, errReport := c.reportFinalState(ctx, job, jes, execAction{
		bury: outcome.dobury, release: outcome.dorelease, archive: outcome.doarchive,
		failreason: outcome.failreason,
	}, unackedStart)
	if errReport != nil {
		//nolint:contextcheck // behaviours run detached from the cancellable job context
		errt := job.TriggerBehaviours(false)

		extra := ""
		if errt != nil {
			extra = fmt.Sprintf(" (and triggering behaviours failed: %s)", errt)
		}

		return fmt.Errorf("command [%s] finished running, but will need to be rerun due to a jobqueue server error: %w%s",
			job.Cmd, errReport, extra)
	}

	if hadProblems {
		if myerr != nil {
			myerr = fmt.Errorf("%w; %s", myerr, ErrStopReserving)
		} else {
			myerr = Error{clientOpExecute, job.Key(), ErrStopReserving}
		}
	}

	if signalledAfterExit {
		myerr = signalledAfterExitErr(job, myerr)
	}

	return myerr
}

// execAction describes the final action to take on a job and the fail reason to
// record with it.
type execAction struct {
	failreason string
	bury       bool
	release    bool
	archive    bool
}

// reportFinalState repeatedly tries to update the server with the job's final
// state, reconnecting if the connection was lost, until it succeeds or
// c.retryTime elapses. It returns whether it hit any problems along the way
// (which the caller turns into ErrStopReserving), and the error that made it
// give up, or nil if it succeeded.
//
// If start is not nil, it is a Started() report the server has not yet
// acknowledged, and it is settled first, within the same retry budget: the
// final state is not sent until the server has accepted the start, or has
// definitively rejected it. A final state that reached the server first would
// find no record of the start, as could happen when both were re-sent to a
// manager that had crashed and restarted, and the server cannot complete such a
// job.
func (c *Client) reportFinalState(ctx context.Context, job *Job, jes *JobEndState, action execAction,
	start *pendingStartReport,
) (bool, error) {
	retryTime := c.currentRetryTime()
	retryEnd := time.Now().Add(retryTime)
	err := errNoFinalStateAttempt
	tokenRejections := 0

	var disconnected, hadProblems, giveUp bool

	for !time.Now().After(retryEnd) {
		if disconnected && !c.quickReconnect(ctx) {
			continue
		}

		if err = c.sendFinalState(ctx, job, jes, action, start); err == nil {
			return hadProblems, nil
		}

		hadProblems = true
		tokenRejections = countTokenRejection(tokenRejections, err)

		if disconnected, giveUp = c.handleFinalStateFailure(ctx, err, tokenRejections); giveUp {
			return hadProblems, err
		}
	}

	clog.Warn(ctx, "giving up trying to connect to server")

	return hadProblems, fmt.Errorf("gave up after trying for %s: %w", retryTime, err)
}

// handleFinalStateError reacts to a failed state update: it logs the error,
// disconnects, and reports whether the client is now disconnected and whether
// the failure is permanent (giveUp). For transient failures it sleeps the retry
// delay before returning.
func (c *Client) handleFinalStateError(ctx context.Context, err error) (disconnected, giveUp bool) {
	clog.Error(ctx, "failed to update server with cmd's final state", "err", err)

	disconnected = c.disconnectAfterFailure(ctx)

	if isDefinitiveReject(err) {
		// a permanent error: the job is gone/terminal (ErrBadJob/ErrBadRequest) or a
		// new runner has taken it over (ErrMustReserve, new-run-wins). Either way this
		// runner must give up promptly rather than loop the 24h retry - the new owner
		// (or the already-applied terminal state) is authoritative. Matched by typed
		// jobqueue.Error value, not substring, so only an authoritative server
		// rejection - never a transient error whose text merely contains a sentinel -
		// discards this runner's completed work.
		return disconnected, true
	}

	<-time.After(c.currentRetryWait())

	return disconnected, false
}

// quickReconnect performs a quick reconnect attempt, updating the client's
// socket on success. On failure it logs, sleeps a jittered retry delay and
// returns false.
func (c *Client) quickReconnect(ctx context.Context) bool {
	newC, errc := Connect(c.args[0], c.args[1], c.args[2], c.currentToken(), 1*time.Second)
	if errc != nil {
		clog.Warn(ctx, "tried to reconnect to server but failed", "err", errc)

		// keep retrying after a jittered sleep (weak random is fine here)
		retryWait := c.currentRetryWait()
		wait := retryWait + time.Duration(rand.Float64()*0.5*float64(retryWait)) //nolint:gosec
		<-time.After(wait)

		return false
	}

	// server is back, update ourselves and continue (we keep the quick timeout,
	// but that should be good enough just to get through this)
	clog.Info(ctx, "reconnected to server")

	c.Lock()
	c.sock = newC.sock
	c.Unlock()

	return true
}

// applyFinalState updates the server with the job's end state according to the
// chosen action.
func (c *Client) applyFinalState(job *Job, jes *JobEndState, action execAction) error {
	switch {
	case action.bury:
		return c.Bury(job, jes, action.failreason)
	case action.release:
		// releaseAfterAttempt, not Release: the Cmd was run, so this spends one of
		// the job's Retries and buries it after Retries+1 failures in a row - even
		// if the start report never landed and the server has no StartTime for it.
		return c.releaseAfterAttempt(job, jes, action.failreason)
	case action.archive:
		return c.Archive(job, jes)
	default:
		return nil
	}
}

// disconnectAfterFailure disconnects from the server after a failed state
// update, returning whether the client is now considered disconnected.
func (c *Client) disconnectAfterFailure(ctx context.Context) bool {
	errd := c.Disconnect()
	if errd == nil || isClosedSocketError(errd) {
		return true
	}

	clog.Warn(ctx, "failed to disconnect", "err", errd)

	return false
}

// execRunFlags captures the boolean conditions observed while a command ran that
// influence how its non-zero exit is classified.
type execRunFlags struct {
	ranoutDisk   bool
	signalled    bool
	ranoutTime   bool
	killCalled   bool
	killedForMem bool
}

// execOutcomeInput bundles everything classifyExecOutcome needs to decide a
// finished command's fate.
type execOutcomeInput struct {
	err                 error
	cmd                 *exec.Cmd
	job                 *Job
	finalStdOut         []byte
	finalStdErr         []byte
	mayBeTemp           string
	oomMonitor          *cgroupOOMMonitor
	serverContact       *serverContactState
	peakmem             int
	exceededMemEstimate bool
	flags               execRunFlags
}

// execOutcome is the decision about what to do with a finished command.
type execOutcome struct {
	myerr      error
	failreason string
	exitcode   int
	dobury     bool
	dorelease  bool
	doarchive  bool
}

// classifyExecOutcome decides, from how a command finished, whether to bury,
// release or archive its job, the exit code to record and the error (if any) to
// return.
func (c *Client) classifyExecOutcome(in execOutcomeInput) execOutcome {
	if in.err == nil {
		// the command worked fine
		out := execOutcome{doarchive: true}
		if waitStatus, ok := in.cmd.ProcessState.Sys().(syscall.WaitStatus); ok {
			out.exitcode = waitStatus.ExitStatus()
		}

		return out
	}

	cmdOut := execCmdOutput(in.finalStdOut, in.finalStdErr)

	var exitError *exec.ExitError
	if !errors.As(in.err, &exitError) {
		// some obscure internal error unrelated to the exit code
		return abnormalOutcome(in, cmdOut)
	}

	waitStatus, ok := exitError.Sys().(syscall.WaitStatus)
	if !ok {
		return abnormalOutcome(in, cmdOut)
	}

	return c.classifyExitStatus(in, waitStatus, cmdOut)
}

// abnormalOutcome is the outcome for a command that failed to complete normally
// (no usable wait status), releasing the job for a retry.
func abnormalOutcome(in execOutcomeInput, cmdOut string) execOutcome {
	return execOutcome{
		exitcode:   exitCodeAbnormal,
		dorelease:  true,
		failreason: FailReasonAbnormal,
		myerr: fmt.Errorf("command [%s] failed to complete normally (%w)%s%s",
			in.job.loggableCmd(), in.err, in.mayBeTemp, cmdOut),
	}
}

// execCmdOutput renders the captured stdout/stderr for inclusion in an error,
// preferring stderr when both are present (matching the original behaviour).
func execCmdOutput(finalStdOut, finalStdErr []byte) string {
	cmdOut := ""
	if len(finalStdOut) > 0 {
		cmdOut = fmt.Sprintf(" [stdout: %s]", string(finalStdOut))
	}

	if len(finalStdErr) > 0 {
		cmdOut = fmt.Sprintf(" [sterr: %s]", string(finalStdErr))
	}

	return cmdOut
}

// classifyExitStatus classifies a command that exited with a wait status,
// handling the permanent (bury) exit codes directly and delegating other codes
// to classifyReleasedExit.
func (c *Client) classifyExitStatus(in execOutcomeInput, waitStatus syscall.WaitStatus, cmdOut string) execOutcome {
	exitcode := waitStatus.ExitStatus()

	out := execOutcome{exitcode: exitcode, dobury: true}

	switch exitcode {
	case exitCodeCommandPermission:
		out.failreason = FailReasonCPerm
		//nolint:err113
		out.myerr = fmt.Errorf(
			"command [%s] exited with code %d (permission problem, or command is not executable), "+
				"which seems permanent, so it has been buried%s",
			in.job.loggableCmd(), exitcode, cmdOut,
		)
	case exitCodeCommandNotFound:
		out.failreason = FailReasonCFound
		//nolint:err113
		out.myerr = fmt.Errorf(
			"command [%s] exited with code %d (command not found), which seems permanent, so it has been buried%s",
			in.job.loggableCmd(), exitcode, cmdOut,
		)
	case exitCodeCommandInvalid:
		out.failreason = FailReasonCExit
		//nolint:err113
		out.myerr = fmt.Errorf(
			"command [%s] exited with code %d (invalid exit code), which seems permanent, so it has been buried%s",
			in.job.loggableCmd(), exitcode, cmdOut,
		)
	default:
		out = c.classifyReleasedExit(in, waitStatus, exitcode, cmdOut)
	}

	return out
}

// classifyReleasedExit classifies a command whose exit code is not one of the
// permanent-failure codes, deciding the fail reason and whether to (still) bury.
func (c *Client) classifyReleasedExit(in execOutcomeInput, waitStatus syscall.WaitStatus,
	exitcode int, cmdOut string,
) execOutcome {
	out := execOutcome{exitcode: exitcode, dorelease: true}
	job := in.job

	switch {
	case in.flags.ranoutDisk:
		out.failreason, out.myerr = job.simpleFail(FailReasonDisk)
	case in.flags.signalled:
		out.failreason, out.myerr = c.signalledOutcome(job, in.flags.ranoutTime)
	case in.flags.killCalled:
		out.dobury = true
		out.failreason, out.myerr = job.simpleFail(FailReasonKilled)
	case c.memoryDeath(in, waitStatus):
		out.failreason, out.myerr = job.simpleFail(FailReasonRAM)
	case waitStatus.Signaled(): //nolint:misspell // Signaled is syscall's method name.
		out.failreason = FailReasonSignal
		out.myerr = signalExitError(job, waitStatus, in.mayBeTemp, cmdOut)
	default:
		out.failreason = plainExitFailReason(job, exitcode)
		out.dobury, out.myerr = plainExitOutcome(job, exitcode, in.mayBeTemp, cmdOut)
	}

	out.myerr = maybeAppendHighMemoryNote(out.myerr, out.failreason, in)

	return out
}

// simpleFail returns reason and an Execute Error carrying reason for job.
func (job *Job) simpleFail(reason string) (string, error) {
	return reason, Error{clientOpExecute, job.Key(), reason}
}

// signalExitError builds the error for a command terminated by a signal.
func signalExitError(job *Job, waitStatus syscall.WaitStatus, mayBeTemp, cmdOut string) error {
	shellExitCode := shellSignalExitCodeOffset + int(waitStatus.Signal())

	//nolint:err113
	return fmt.Errorf(
		"command [%s] terminated by signal %s (shell exit code %d)%s%s",
		job.loggableCmd(), waitStatus.Signal(), shellExitCode, mayBeTemp, cmdOut,
	)
}

// maybeAppendHighMemoryNote annotates err with a high-memory note when the
// failure was not already a RAM failure but the command exceeded its estimate.
func maybeAppendHighMemoryNote(err error, failreason string, in execOutcomeInput) error {
	if failreason != FailReasonRAM && in.exceededMemEstimate {
		return appendHighMemoryNote(err, in.peakmem, in.job.Requirements.RAM)
	}

	return err
}

// plainExitOutcome classifies a non-zero exit that isn't otherwise special: if
// the job has run past its no-retries-over-walltime it is buried, otherwise it
// is released for a retry. plainExitFailReason gives its fail reason.
func plainExitOutcome(job *Job, exitcode int, mayBeTemp, cmdOut string) (bury bool, err error) {
	if noRetriesTimeExceeded(job) {
		//nolint:err113
		return true, fmt.Errorf(
			"command [%s] exited with code %d%s%s",
			job.loggableCmd(), exitcode, ", after the noretries time, so will not be tried again", cmdOut,
		)
	}

	//nolint:err113
	return false, fmt.Errorf(
		"command [%s] exited with code %d%s%s", job.loggableCmd(), exitcode, mayBeTemp, cmdOut)
}

// signalledOutcome returns the fail reason and error for a job killed by a
// signal, distinguishing an out-of-time kill.
func (c *Client) signalledOutcome(job *Job, ranoutTime bool) (string, error) {
	if ranoutTime {
		return job.simpleFail(FailReasonTime)
	}

	return job.simpleFail(FailReasonSignal)
}

// memoryDeath reports whether the command's death is attributable to running out
// of memory.
func (c *Client) memoryDeath(in execOutcomeInput, waitStatus syscall.WaitStatus) bool {
	cgroupOOM := in.oomMonitor.oomKillIncreasedWithin(oomMonitorReadWait)

	return attributedMemoryDeath(in.flags.killedForMem, cgroupOOM, waitStatus,
		in.peakmem, in.job.Requirements.RAM, c.schedulerName(), in.serverContact.schedulerMemoryFallbackAllowed())
}

// noRetriesTimeExceeded reports whether the job has run for longer than its
// no-retries-over-walltime threshold (and so should not be retried).
func noRetriesTimeExceeded(job *Job) bool {
	return job.UntilBuried > 1 && job.NoRetriesOverWalltime > 0 && job.WallTime() > job.NoRetriesOverWalltime
}

// schedulerName returns the configured scheduler name, or "" if unknown.
func (c *Client) schedulerName() string {
	if si := c.CurrentServerInfo(); si != nil {
		return si.Scheduler
	}

	return ""
}

func isClosedSocketError(err error) bool {
	if err == nil {
		return false
	}

	return errors.Is(err, mangos.ErrClosed) || strings.Contains(err.Error(), "connection closed")
}

// createLSFSymlinks creates symlinks of bsub, bjobs and bkill to own exe,
// inside the given dir.
func (c *Client) createLSFSymlinks(prependPath string, job *Job) error {
	wr, erre := os.Executable()
	if erre != nil {
		return c.buryAndWrap(job, FailReasonCwd, erre, "could not get path to wr")
	}

	for _, name := range []string{"bsub", "bjobs", "bkill"} {
		if err := os.Symlink(wr, filepath.Join(prependPath, name)); err != nil {
			return c.buryAndWrap(job, FailReasonCwd, err, "could not create "+name+" symlink")
		}
	}

	return nil
}

// buryAndWrap buries job with the given failReason and returns an error wrapping
// cause with message, additionally noting any failure to bury the job.
func (c *Client) buryAndWrap(job *Job, failReason string, cause error, message string) error {
	if errb := c.Bury(job, nil, failReason); errb != nil {
		return fmt.Errorf("%s: %w (and burying the job failed: %w)", message, cause, errb)
	}

	return fmt.Errorf("%s: %w", message, cause)
}

// buryWithCause buries job (recording the "message: cause" error as the job's
// stderr) and returns that error, noting any failure to bury.
func (c *Client) buryWithCause(job *Job, failReason string, cause error, message string) error {
	return c.buryWrapErr(job, failReason, fmt.Errorf("%s: %w", message, cause))
}

// buryWrapErr buries job recording buryErr as its stderr, and returns buryErr,
// noting any failure to bury.
func (c *Client) buryWrapErr(job *Job, failReason string, buryErr error) error {
	if errb := c.Bury(job, nil, failReason, buryErr); errb != nil {
		return fmt.Errorf("%w (and burying the job failed: %w)", buryErr, errb)
	}

	return buryErr
}

func compressStd(data []byte) []byte {
	if len(data) == 0 {
		return nil
	}

	compressed, err := compress(data)
	if err != nil {
		return nil
	}

	return compressed
}

// Started updates a Job on the server with information that you've started
// running the Job's Cmd. Started also figures out some host name, ip and
// possibly id (in cloud situations) to associate with the job, so that if
// something goes wrong the user can go to the host and investigate. Note that
// HostID will not be set on job after this call; only the server will know
// about it (use one of the Get methods afterwards to get a new object with the
// HostID set if necessary). The time Started is called is reported as the time
// the Cmd started, so call it as soon as the Cmd has started.
func (c *Client) Started(job *Job, pid int) error {
	req, err := c.startedRequest(job, pid, time.Now())
	if err != nil {
		return err
	}

	_, err = c.request(req)

	return err
}

// startedRequest records the job's host/pid/start-time (under lock, exactly as
// Started() did before this was split out) and returns the jstart request to send
// to the server, which reports startTime as the time the command started. It is
// separated from the send so that the post-exec report can be re-sent in the
// background after a transient failure without re-mutating job (which would race
// the resource monitor's lock-free read of job.Pid): the caller re-sends the SAME
// returned request.
func (c *Client) startedRequest(job *Job, pid int, startTime time.Time) (*clientRequest, error) {
	host, hostIP, err := runnerHostAndIP()
	if err != nil {
		return nil, err
	}

	job.Lock()
	job.Host = host
	job.HostIP = hostIP
	job.Pid = pid
	job.Attempts++ // not considered by server, which does this itself - just for benefit of this process
	job.StartTime = startTime
	requestJob := keyOnlyJob(job)
	requestJob.Host = job.Host
	requestJob.HostIP = job.HostIP
	requestJob.Pid = job.Pid
	requestJob.RunnerPid = os.Getpid() // this client IS the runner process; report it for liveness
	requestJob.StartTime = startTime   // the manager records this as the run's start

	// the working directory resolveWorkingDir already created. Reporting it HERE
	// lets the manager clean up after a run that dies without ever touching, and
	// after every run on a manager with no web port.
	requestJob.ActualCwd = job.ActualCwd
	job.Unlock()

	return &clientRequest{Method: requestMethodStart, Job: requestJob}, nil
}

// retryStartReport re-sends the post-exec Started() report in the background after
// its first attempt failed transiently, so a slow or briefly unreachable server
// eventually learns the running command's pid without the healthy command being
// killed. It re-sends the SAME pre-built request (never re-mutating job): once
// IMMEDIATELY, then every retryWait, until the report is settled (accepted, or
// definitively rejected: the job is no longer ours - left to the touch loop and
// the archive-time owner check rather than killed here, exactly as the touch loop
// tolerates a bad-job touch), or its retrying is stopped (Execute has finished
// with the command). The immediate first attempt matters for a command that
// finishes faster than retryWait: the server only records StartTime on a
// successful Started(), and completion is refused while StartTime is zero.
// reportFinalState settles any report still unsettled when the command ends
// before it sends the final state. The concurrent touch loop keeps the job's TTR
// alive throughout.
func (c *Client) retryStartReport(ctx context.Context, start *pendingStartReport) {
	go func() {
		// try immediately so a short-lived command's start is recorded in time,
		// only falling back to the periodic ticker if this still fails transiently.
		if c.reportStartAttempt(ctx, start) == nil {
			return
		}

		c.retryStartReportLoop(ctx, start)
	}()
}

// reportStartAttempt makes one attempt to re-send the post-exec Started()
// report, recording the outcome on start's serverContact. It returns nil, and
// marks start settled, when no further attempts should be made: the report was
// accepted, or the server definitively rejected it. Otherwise it returns the
// transient error.
func (c *Client) reportStartAttempt(ctx context.Context, start *pendingStartReport) error {
	_, err := c.request(start.req)
	start.serverContact.recordTouchResult(err)

	if err == nil {
		start.settled.Store(true)
		clog.Info(ctx, "reported command start to server after retrying")

		return nil
	}

	if isDefinitiveReject(err) {
		start.settled.Store(true)
		clog.Warn(ctx, "server rejected the delayed command-start report; "+
			"leaving the job to the touch loop", "err", err)

		return nil
	}

	clog.Warn(ctx, "could not report command start to server; will keep retrying", "err", err)

	return err
}

func keyOnlyJob(job *Job) *Job {
	return &Job{
		Cmd:                job.Cmd,
		Cwd:                job.Cwd,
		CwdMatters:         job.CwdMatters,
		MountConfigs:       cloneMountConfigs(job.MountConfigs),
		WithDocker:         job.WithDocker,
		WithSingularity:    job.WithSingularity,
		ContainerMounts:    job.ContainerMounts,
		ContainerImageUser: job.ContainerImageUser,
	}
}

// Touch adds to a job's ttr, allowing you more time to work on it. Note that
// you must have reserved the job before you can touch it. If the returned bool
// is true, you stop doing what you're doing and bury the job, since this means
// that Kill() has been called for this job.
func (c *Client) Touch(job *Job) (bool, error) {
	job.Lock()
	endState := touchEndState(job)
	job.Unlock()

	return c.touch(job, endState)
}

// JobEndState is used to describe the state of a job after it has (tried to)
// execute it's Cmd. You supply these to Client.Bury(), Release() and Archive().
// The cwd you supply should be the actual working directory used, which may be
// different to the Job's Cwd property; if not, supply empty string. Always set
// exited to true, and populate all other fields, unless you never actually
// tried to execute the Cmd, in which case you would just provide a nil
// JobEndState to the methods that need one.
type JobEndState struct {
	Cwd      string
	Exitcode int
	PeakRAM  int
	PeakDisk int64
	CPUtime  time.Duration
	EndTime  time.Time
	Stdout   []byte
	Stderr   []byte
	Exited   bool
}

func (c *Client) touch(job *Job, endState *JobEndState) (bool, error) {
	c.teMutex.Lock()
	defer c.teMutex.Unlock()

	job.Lock()
	key := job.Key()
	job.Unlock()

	c.inspectLiveTouch(endState)

	resp, err := c.request(&clientRequest{
		Method:      requestMethodTouch,
		Keys:        []string{key},
		JobEndState: endState,
	})
	if err != nil {
		return false, err
	}

	return resp.KillCalled, err
}

func (c *Client) inspectLiveTouch(endState *JobEndState) {
	if c.liveTouchHook == nil {
		return
	}

	c.liveTouchHook(cloneJobEndState(endState))
}

// ended updates a Job for the benefit of the client only: this has no effect on
// the server's knowledge of the Job.
//
// teMutex and job must be locked before calling this function.
func (c *Client) ended(job *Job, jes *JobEndState) {
	if jes == nil || !jes.Exited {
		return
	}

	job.Exited = true
	job.Exitcode = jes.Exitcode
	job.PeakRAM = jes.PeakRAM
	job.PeakDisk = jes.PeakDisk
	job.CPUtime = jes.CPUtime
	job.EndTime = jes.EndTime
	job.setActualCwd(jes.Cwd)
	job.StdOutC = jes.Stdout
	job.StdErrC = jes.Stderr
}

// Archive removes a job from the jobqueue and adds it to the database of
// complete jobs, for use after you have run the job successfully. You have to
// have been the one to Reserve() the supplied Job, and the Job must be marked
// as having successfully run, or you will get an error.
func (c *Client) Archive(job *Job, jes *JobEndState) error {
	c.teMutex.Lock()
	defer c.teMutex.Unlock()

	job.Lock()
	key := job.Key()
	job.Unlock()

	_, err := c.request(&clientRequest{Method: "jarchive", Keys: []string{key}, JobEndState: jes})
	if err != nil {
		return err
	}

	job.Lock()
	defer job.Unlock()

	c.ended(job, jes)
	job.State = JobStateComplete

	return nil
}

// Release hands a reserved job back to the jobqueue WITHOUT having tried to run
// its Cmd, for use when you can't handle the job right now (eg. you don't have
// enough time left, or you couldn't read its environment) but maybe someone else
// can later. Note that you must reserve a job before you can release it.
//
// You can only Release() the same job as many times as its Retries value if it
// has been run: once the job has reported a start (Started()), every release of
// it spends one of its Retries however that release is made, and a subsequent
// call to Release() will instead result in a Bury(). If the job's Cmd was never
// started and was not attempted, you can Release() an unlimited number of times.
//
// A release that follows an actual attempt to run the Cmd - which is what
// Execute() reports, whether the command failed to start or ran and ended badly
// - always spends one of the job's Retries, even when no start was ever
// reported, and the job is buried once they are used up.
func (c *Client) Release(job *Job, jes *JobEndState, failreason string) error {
	return c.release(job, jes, failreason, false)
}

// finishRelease updates our local copy of job with the state the server would
// have applied after a release.
//
// attempted mirrors the server's releaseSpendsARetry: an attempted release
// spends a retry whether or not the command got as far as exiting, so without
// it a runner whose cmd.Start() failed (jes is nil there, so job.Exited stays
// false) would be left holding a job.UntilBuried and job.State that disagree
// with the server's.
//
// This closes the client/server divergence for the paths that report an attempt
// - Execute's applyFinalState and reportStartFailure - ONLY. A plain Release()
// made after a start report has landed still diverges when the job did not exit
// non-zero: there the server spends a retry on the strength of its StartTime,
// which the client does not track. Fixing that would need the server's answer on
// the wire, which no caller has ever needed.
func (c *Client) finishRelease(job *Job, jes *JobEndState, attempted bool) {
	job.Lock()
	defer job.Unlock()

	c.ended(job, jes)

	// update our process with what the server would have done
	if attempted || (job.Exited && job.Exitcode != 0) {
		job.UntilBuried--
	}

	if job.UntilBuried <= 0 {
		job.State = JobStateBuried
	} else {
		job.State = JobStateDelayed
	}
}

// setJobFailReason records failreason on job under its lock and returns its key.
func setJobFailReason(job *Job, failreason string) string {
	job.Lock()
	defer job.Unlock()

	job.FailReason = failreason

	return job.Key()
}

// Bury marks a job as unrunnable, so it will be ignored (until the user does
// something to perhaps make it runnable and kicks the job). Note that you must
// reserve a job before you can bury it. Optionally supply an error that will
// be displayed as the Job's stderr.
func (c *Client) Bury(job *Job, jes *JobEndState, failreason string, stderr ...error) error {
	c.teMutex.Lock()
	defer c.teMutex.Unlock()

	if len(stderr) == 1 && stderr[0] != nil {
		if jes == nil {
			jes = &JobEndState{}
		}

		jes.Stderr = compressStd([]byte(stderr[0].Error()))
	}

	key := setJobFailReason(job, failreason)

	_, err := c.request(&clientRequest{
		Method:      "jbury",
		Keys:        []string{key},
		JobEndState: jes,
		FailReason:  failreason,
	})
	if err != nil {
		return err
	}

	job.Lock()
	defer job.Unlock()

	c.ended(job, jes)
	job.State = JobStateBuried

	return nil
}

// Kick makes previously Bury()'d jobs runnable again (it can be Reserve()d in
// the future). It returns a count of jobs that it actually kicked. Errors will
// only be related to not being able to contact the server.
func (c *Client) Kick(jes []*JobEssence) (int, error) {
	keys := c.jesToKeys(jes)

	resp, err := c.request(&clientRequest{Method: "jkick", Keys: keys})
	if err != nil {
		return 0, err
	}

	return resp.Existed, err
}

// Suspend moves delayed, ready, and dependent jobs out of reservation until
// they are resumed. It returns a count of jobs that were actually suspended.
// Errors will only be related to not being able to contact the server.
func (c *Client) Suspend(jes []*JobEssence) (int, error) {
	keys := c.jesToKeys(jes)

	resp, err := c.request(&clientRequest{Method: "jsuspend", Keys: keys})
	if err != nil {
		return 0, err
	}

	return resp.Existed, err
}

// Resume moves suspended jobs back to ready or dependent according to their
// current dependencies. It returns a count of jobs that were actually resumed.
// Errors will only be related to not being able to contact the server.
func (c *Client) Resume(jes []*JobEssence) (int, error) {
	keys := c.jesToKeys(jes)

	resp, err := c.request(&clientRequest{Method: "jresume", Keys: keys})
	if err != nil {
		return 0, err
	}

	return resp.Existed, err
}

// Delete removes incomplete, not currently running jobs from the queue
// completely. For use when jobs were created incorrectly/ by accident, or they
// can never be fixed. It returns a count of jobs that it actually removed.
// Errors will only be related to not being able to contact the server.
func (c *Client) Delete(jes []*JobEssence) (int, error) {
	return c.DeleteContext(context.Background(), jes)
}

// Kill will cause the next Touch() call for the job(s) described by the input
// to return a kill signal. Touches happening as part of an Execute() will
// respond to this signal by terminating their execution and burying the job. As
// such you should note that there could be a delay between calling Kill() and
// execution ceasing; wait until the jobs actually get buried before retrying
// the jobs if desired.
//
// Kill returns a count of jobs that were eligible to be killed (those still in
// running state). Errors will only be related to not being able to contact the
// server.
func (c *Client) Kill(jes []*JobEssence) (int, error) {
	return c.KillContext(context.Background(), jes)
}

// GetByEssence gets a Job given a JobEssence to describe it. With the boolean
// args set to true, this is the only way to get a Job that StdOut() and
// StdErr() will work on, and one of 2 ways that Env() will work (the other
// being Reserve()).
//
// A JobEssence with a Cwd but no JobKey is ambiguous: the Job it describes might
// have been created with CwdMatters true, in which case its Cwd is part of its
// key, or false, in which case it is not, and a user naming the Cwd of the job
// they want cannot be expected to know which. Both keys are therefore looked up.
// At most one Job is returned: the CwdMatters one if it exists, and otherwise the
// non-CwdMatters one only if its Cwd really is the requested Cwd, so that a
// different Job that merely shares the Cmd is never returned.
func (c *Client) GetByEssence(je *JobEssence, getstd bool, getenv bool) (*Job, error) {
	return c.GetByEssenceContext(context.Background(), je, getstd, getenv)
}

// GetByEssences gets multiple Jobs at once given JobEssences that describe
// them, returning the Job each essence describes in the order the essences are
// given, and nothing for an essence that describes no Job.
//
// As in GetByEssence(), an essence with a Cwd but no JobKey is ambiguous, so
// both interpretations of that Cwd are looked up and at most one Job comes back
// for it: the CwdMatters one if it exists, and otherwise the non-CwdMatters one
// only if its Cwd really is the requested Cwd. This is a read, so the looser key
// is offered here but never by the methods that change jobs (see jesToKeys).
func (c *Client) GetByEssences(jes []*JobEssence) ([]*Job, error) {
	resp, err := c.request(&clientRequest{Method: "getbc", Keys: jesToCandidateKeys(jes)})
	if err != nil {
		return nil, err
	}

	return pickCandidateJobs(jes, resp.Jobs), err
}

// jesToKeys deals with the jes arg that the methods which change jobs -
// Modify(), Kick(), Suspend(), Resume(), Delete() and Kill() - take. It gives
// each essence's single Key(), deliberately: those callers build their essences
// from jobs they already have, and an essence's looser candidate key must never
// widen what they change (see JobEssence.candidateKeys).
func (c *Client) jesToKeys(jes []*JobEssence) []string {
	keys := make([]string, 0, len(jes))
	for _, je := range jes {
		keys = append(keys, je.Key())
	}

	return keys
}

// GetByRepGroup gets multiple Jobs at once given their RepGroup (an arbitrary
// user-supplied identifier for the purpose of grouping related jobs together
// for reporting purposes).
//
// If 'subStr' is true, gets Jobs in all RepGroups that the supplied repgroup is
// a substring of.
//
// 'limit', if greater than 0, limits the number of jobs returned that have the
// same State, FailReason and Exitcode, and on the last job of each
// State+FailReason group it populates 'Similar' with the number of other
// excluded jobs there were in that group.
//
// Providing 'state' only returns jobs in that State. 'getStd' and 'getEnv', if
// true, retrieve the stdout, stderr and environement variables for the Jobs.
func (c *Client) GetByRepGroup(repgroup string, subStr bool, limit int, state JobState,
	getStd bool, getEnv bool,
) ([]*Job, error) {
	match := RepGroupMatchExact
	if subStr {
		match = RepGroupMatchSubStr
	}

	return c.GetByRepGroupMatch(repgroup, match, limit, state, getStd, getEnv)
}

// GetByRepGroupMatch gets multiple Jobs at once given their RepGroup and the
// desired match mode.
func (c *Client) GetByRepGroupMatch(repgroup string, match RepGroupMatch, limit int,
	state JobState, getStd bool, getEnv bool) ([]*Job, error) {
	return c.GetByRepGroupMatchContext(context.Background(), repgroup, match, limit, state, getStd, getEnv)
}

// GetStatusByRepGroupMatch gets compact per-state job counts, optionally with
// summary details, for report groups that match repgroup.
func (c *Client) GetStatusByRepGroupMatch(repgroup string, match RepGroupMatch,
	states []JobState, includeComplete bool, includeStatusDetails bool) (map[string]*RepGroupStatus, error) {
	resp, err := c.request(&clientRequest{
		Method:               requestMethodGetRepGroupStatus,
		Job:                  &Job{RepGroup: repgroup},
		Search:               match != RepGroupMatchExact,
		RepGroupMatch:        match,
		States:               states,
		IncludeComplete:      includeComplete,
		IncludeStatusDetails: includeStatusDetails,
	})
	if err != nil {
		return nil, err
	}

	return resp.StatusSummaries, err
}

// GetIncomplete gets all Jobs that are currently in the jobqueue, ie. excluding
// those that are complete and have been Archive()d. The args are as in
// GetByRepGroup().
func (c *Client) GetIncomplete(limit int, state JobState, getStd bool, getEnv bool) ([]*Job, error) {
	resp, err := c.request(&clientRequest{
		Method: requestMethodGetIncomplete, Limit: limit, State: state, GetStd: getStd, GetEnv: getEnv,
	})
	if err != nil {
		return nil, err
	}

	return resp.Jobs, err
}

// GetIncompleteByRepGroupMatch gets all non-archived jobs currently in the
// queue whose RepGroup matches repgroup using the supplied match mode. The
// remaining args are as in GetByRepGroup().
func (c *Client) GetIncompleteByRepGroupMatch(repgroup string, match RepGroupMatch,
	limit int, state JobState, getStd bool, getEnv bool) ([]*Job, error) {
	return c.GetIncompleteByRepGroupMatchContext(context.Background(), repgroup, match, limit, state, getStd, getEnv)
}

// GetIncompleteWaitingForDepGroups gets all non-archived jobs currently in the
// queue whose WaitingForDepGroups field is non-empty. If repgroup is supplied,
// only jobs whose RepGroup matches according to match are returned.
func (c *Client) GetIncompleteWaitingForDepGroups(repgroup string, match RepGroupMatch,
	limit int, getStd bool, getEnv bool) ([]*Job, error) {
	resp, err := c.request(&clientRequest{Method: requestMethodGetIncomplete, Job: &Job{RepGroup: repgroup},
		Search: match != RepGroupMatchExact, RepGroupMatch: match, Limit: limit,
		GetStd: getStd, GetEnv: getEnv, WaitingForDepGroups: true})
	if err != nil {
		return nil, err
	}

	return resp.Jobs, err
}

// GetLastCompletionTimeByRepGroup returns the most recent completion time for
// each matched RepGroup.
func (c *Client) GetLastCompletionTimeByRepGroup(repgroup string,
	match RepGroupMatch) (map[string]time.Time, error) {
	return c.GetLastCompletionTimeByRepGroupContext(context.Background(), repgroup, match)
}

// GetOrSetLimitGroup takes the name of a limit group and returns the current
// limit for that group. If the group isn't known about, returns -1.
//
// If the name is suffixed with :n, where n is an integer, then the limit of
// the group is set to n, and then n is returned. Setting n to -1 makes the
// group forgotten about, effectively making it unlimited.
func (c *Client) GetOrSetLimitGroup(group string) (int, error) {
	resp, err := c.request(&clientRequest{Method: "getsetlg", LimitGroup: group})
	if err != nil {
		return -1, err
	}

	return resp.Limit, err
}

// GetLimitGroups returns all currently known about limit groups, and the limit
// they are set to.
func (c *Client) GetLimitGroups() (map[string]int, error) {
	resp, err := c.request(&clientRequest{Method: requestMethodGetLimitGroups})
	if err != nil {
		return nil, err
	}

	return resp.LimitGroups, err
}

// UploadFile uploads a local file to the machine where the server is running,
// so you can add cloud jobs that need a script or config file on your local
// machine to be copied over to created cloud instances.
//
// If the remote path is supplied as a blank string, the remote path will be
// chosen for you based on the MD5 checksum of your file data, rooted in the
// server's configured UploadDir.
//
// The remote path can be supplied prefixed with ~/ to upload relative to the
// remote's home directory. Otherwise it should be an absolute path.
//
// Returns the absolute path of the uploaded file on the server's machine.
//
// NB: This is only suitable for transferring small files!
func (c *Client) UploadFile(local, remote string) (string, error) {
	compressed, err := compressFile(local)
	if err != nil {
		return "", err
	}

	resp, err := c.request(&clientRequest{Method: "upload", File: compressed, Path: remote})
	if err != nil {
		return "", err
	}

	return resp.Path, err
}

// GetBadCloudServers (if the server is running with a cloud scheduler) returns
// servers that are currently non-responsive and might be dead.
func (c *Client) GetBadCloudServers() ([]*BadServer, error) {
	resp, err := c.request(&clientRequest{Method: "getbcs"})
	if err != nil {
		return nil, err
	}

	return resp.BadServers, err
}

// ConfirmCloudServersDead will confirm that currently non-responsive cloud
// servers (that would be returned by GetBadCloudServers()) are dead, triggering
// their destruction. If id is an empty string, applies to all such servers. If
// it is the ID of a server returned by GetBadCloudServers(), applies to just
// that server. Returns the servers that were successfully confirmed dead.
//
// Additionally, any jobs that were running or lost on those servers will be
// killed or confirmed dead, meaning that they become buried or delayed, as per
// their retry count. Jobs that were successfully killed are returned. Note that
// if a job hadn't become lost before calling this method, it will be returned
// with a state of "running", but as soon as it would normally be marked as
// lost, it will be instead be treated as if you confirmed it dead. The job's
// UntilBuried is what it will be at that future time point, so if it is 0 you
// know this currently running job will be buried.
func (c *Client) ConfirmCloudServersDead(id string) ([]*BadServer, []*Job, error) {
	resp, err := c.request(&clientRequest{Method: "getbcs", ConfirmDeadCloudServers: true, CloudServerID: id})
	if err != nil {
		return nil, nil, err
	}

	return resp.BadServers, resp.Jobs, err
}

// DestroyCloudHost will destroy the cloud server with the given host name. If
// the server was found and destroyed, it will be returned as a slice of
// BadServer (length 1, the slice for consistency with
// ConfirmCloudServersDead()).
//
// Additionally, any jobs that were running or lost on that server will be
// killed or confirmed dead, as per ConfirmCloudServersDead().
func (c *Client) DestroyCloudHost(hostName string) ([]*BadServer, []*Job, error) {
	resp, err := c.request(&clientRequest{Method: "dch", DestroyCloudHost: hostName})
	if err != nil {
		return nil, nil, err
	}

	return resp.BadServers, resp.Jobs, err
}

// request the server do something and get back its response. We can only cope
// with one request at a time per client, or we'll get replies back in the
// wrong order, hence we lock.
//
// A client that rides out outages (see RetryWhileManagerUnreachable) can wait
// for up to the manager's RetryTime.
func (c *Client) request(cr *clientRequest) (*serverResponse, error) {
	return c.requestContext(context.Background(), cr)
}

// encodeAndSend encodes cr (stamping it with this client's token and id) and
// sends it to the server.
func (c *Client) encodeAndSend(cr *clientRequest) error {
	var encoded []byte

	enc := codec.NewEncoderBytes(&encoded, c.ch)
	cr.Token = c.currentToken()
	cr.ClientID = c.clientid

	if err := enc.Encode(cr); err != nil {
		return err
	}

	return c.sock.Send(encoded)
}

// recvAndDecode receives the server's reply and decodes it into a
// serverResponse.
func (c *Client) recvAndDecode() (*serverResponse, error) {
	resp, err := c.sock.Recv()
	if err != nil {
		return nil, err
	}

	sr := &serverResponse{}
	dec := codec.NewDecoderBytes(resp, c.ch)

	if err := dec.Decode(sr); err != nil {
		return nil, err
	}

	return sr, nil
}

// CompressEnv encodes the given environment variables (slice of "key=value"
// strings) and then compresses that, so that for Add() the server can store it
// on disc without holding it in memory, and pass the compressed bytes back to
// us when we need to know the Env (during Execute()).
func (c *Client) CompressEnv(envars []string) ([]byte, error) {
	var encoded []byte

	enc := codec.NewEncoderBytes(&encoded, c.ch)

	err := enc.Encode(&envStr{envars})
	if err != nil {
		return nil, err
	}

	return compress(encoded)
}

// requestTimeout returns the receive deadline to apply to the socket while
// waiting for the server's reply to a request. It is the larger of the supplied
// connect timeout and ClientMinRequestTimeout, so that callers who pass a short
// connect timeout (to fail fast when the server is unreachable) still tolerate a
// slow reply from a reachable-but-busy server: e.g. a large bulk Add, or any
// request on a heavily contended or CPU-starved machine, or under the race
// detector, must not be mistaken for a dead server via a spurious 'receive time
// out'. This is safe because an unreachable server is still detected promptly:
// a new request to a server with no live pipe fails fast on the short send
// deadline, well before this receive deadline is ever reached.
func requestTimeout(connectTimeout time.Duration) time.Duration {
	if connectTimeout > ClientMinRequestTimeout {
		return connectTimeout
	}

	return ClientMinRequestTimeout
}

func processPID(pid int) (int32, bool) {
	const maxProcessPID = int(^uint32(0) >> 1)

	if pid <= 0 || pid > maxProcessPID {
		return 0, false
	}

	return int32(pid), true
}

func currentProcessCPUtime(proc *process.Process) time.Duration {
	times, err := proc.Times()
	if err != nil {
		return 0
	}

	return time.Duration((times.User + times.System) * float64(time.Second))
}

func cloneMountConfigs(mountConfigs MountConfigs) MountConfigs {
	clone := slices.Clone(mountConfigs)
	for i := range clone {
		clone[i].Targets = slices.Clone(clone[i].Targets)
	}

	return clone
}
