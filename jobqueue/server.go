/*******************************************************************************
 * Copyright (c) 2016-2022, 2024-2026 Genome Research Ltd.
 *
 * Author: Sendu Bala <sb10@sanger.ac.uk>
 * Author: [Theo Barber-Bany] <theobarberbany@gmail.com>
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

// This file contains the functions to implement a jobqueue server.

import (
	"cmp"
	"context"
	crand "crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net"
	"net/http"
	"net/http/pprof"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/VertebrateResequencing/wr/backoff"
	backofftime "github.com/VertebrateResequencing/wr/backoff/time"
	"github.com/VertebrateResequencing/wr/clog"
	"github.com/VertebrateResequencing/wr/cloud"
	"github.com/VertebrateResequencing/wr/internal"
	_ "github.com/VertebrateResequencing/wr/internal/mangostlstcp" // register race-clean tls+tcp transport
	"github.com/VertebrateResequencing/wr/internal/publishexit"
	"github.com/VertebrateResequencing/wr/jobqueue/scheduler"
	"github.com/VertebrateResequencing/wr/limiter"
	"github.com/VertebrateResequencing/wr/queue"
	"github.com/gofrs/uuid/v5"
	"github.com/gorilla/websocket"
	"github.com/inconshreveable/log15/v3"
	logext "github.com/inconshreveable/log15/v3/ext"
	"github.com/lindell/go-ordered-set/orderedset"
	"github.com/sb10/waitgroup"
	"github.com/ugorji/go/codec"
	mangos "go.nanomsg.org/mangos/v3"
	"go.nanomsg.org/mangos/v3/protocol/xrep"
)

// Err* constants are found in our returned Errors under err.Err, so you can
// cast and check if it's a certain type of error. ServerMode* constants are
// used to report on the status of the server, found inside ServerInfo.
const (
	ErrInternalError    = "internal error"
	ErrUnknownCommand   = "unknown command"
	ErrBadRequest       = "bad request (missing arguments?)"
	ErrBadJob           = "bad job (not in queue or correct sub-queue)"
	ErrMissingJob       = "corresponding job not found"
	ErrUnknown          = "unknown error"
	ErrClosedInt        = "queues closed due to SIGINT"
	ErrClosedTerm       = "queues closed due to SIGTERM"
	ErrClosedCert       = "queues closed due to certificate expiry"
	ErrClosedStop       = "queues closed due to manual Stop()"
	ErrQueueClosed      = "queue closed"
	ErrNoHost           = "could not determine the non-loopback ip address of this host"
	ErrNoServer         = "could not reach the server"
	ErrMustReserve      = "you must Reserve() a Job before passing it to other methods"
	ErrDBError          = "failed to use database"
	ErrS3DBBackupPath   = "invalid S3 database backup path"
	ErrPermissionDenied = "bad token: permission denied"
	ErrBeingDrained     = "server is being drained"
	ErrStopReserving    = "recovered on a new server; you should stop reserving"
	ErrRecovering       = "server is recovering prior state, please retry"
	ServerModeNormal    = "started"
	ServerModePause     = "paused"
	ServerModeDrain     = "draining"
)

// racRegroupChunk is how many limit-blocked ready jobs a ready-added callback
// regroups in one hold of the queue's lock.
const racRegroupChunk = 1024

// racItemChunk is how many ready jobs' queue items a ready-added callback looks
// up in one hold of the queue's read lock (see racReadyItems).
const racItemChunk = 1024

const (
	maxJobsForStd                  = 1000
	serverWaitPeriodToStartRunning = 1 * time.Millisecond
	serverMaxRetriesToStartRunning = 50
	serverSocketWait               = 50 * time.Millisecond
	serverQueueName                = "cmds"
	jobOverridePreferSystemReqs    = uint8(0)
	jobOverridePreferHigherReqs    = uint8(1)
	jobOverrideAlwaysUseJobReqs    = uint8(2)
	mbPerGB                        = 1024
	defaultUploadDir               = "/tmp"

	// signalChanBuffer is the buffer size for the OS signal channel, large
	// enough to hold a SIGINT and a SIGTERM.
	signalChanBuffer = 2

	// serverListenWait is how long the web interface waits for ServeTLS() to
	// start serving before declaring itself ready.
	serverListenWait = 10 * time.Millisecond

	// serverBindRetryInterval and serverBindRetryBudget are how often, and by
	// default for how long (see ServerTimings.BindRetryBudget), publication
	// retries the RPC port bind before giving up and exiting (spec E1). They are
	// the budget the serve test helper already used for exactly this failure,
	// back when the bind happened inside Serve: time for a server a prior test
	// recently stopped to really stop listening. Serve's port reservation
	// (port_reservation.go) retries on the same interval, for the same budget
	// while something is listening on the port.
	serverBindRetryInterval = 500 * time.Millisecond
	serverBindRetryBudget   = 5 * time.Second

	// ownerReadWrite is the file mode for files only the owning user may read
	// or write (used for the auth token and uploaded files).
	ownerReadWrite = 0o600

	// ownerOnlyDir is the mode for a directory made to hold ownerReadWrite
	// files. Those files being unreadable is not enough on its own: deleting
	// or replacing a file needs write permission on the DIRECTORY rather than
	// on the file, so a directory anybody else can write to lets them swap an
	// uploaded file for one of their own. What `wr add --cloud_config_files`
	// uploads through here is copied to every cloud server the manager spawns,
	// and defaults to ~/.s3cfg, ~/.aws/credentials and ~/.aws/config.
	//
	// This only governs directories MADE here: os.MkdirAll leaves the mode of
	// one that already exists alone, so an upload tree an older wr made keeps
	// whatever mode it was given then.
	ownerOnlyDir = 0o700

	postUpgradeStartupState  = internal.DBUpgradePostStartupState
	postUpgradeStartupDetail = internal.DBUpgradePostStartupDetail

	// startupPrepareDetail, startupDecodeDetail and startupDepGroupDetail
	// describe the three startup phases that precede recovery.
	startupPrepareDetail  = "preparing sockets, certificates and the scheduler"
	startupDecodeDetail   = "reading prior incomplete jobs from the database"
	startupDepGroupDetail = "building dependency-group state from the prior jobs"

	// startupRecoveryDetailPrefix and startupRecoveryDetailSuffix bracket the
	// elapsed time the recovery phase reports as its detail.
	startupRecoveryDetailPrefix = "recovering prior state, "
	startupRecoveryDetailSuffix = " elapsed"

	// ttrReleaseWait is how long the TTR callback waits for a lost item to
	// return to the run queue before releasing it.
	ttrReleaseWait = 50 * time.Millisecond

	// webSocketIDLength is the number of characters in a generated websocket
	// connection identifier.
	webSocketIDLength = 8

	// httpReadHeaderTimeout bounds how long the web server will wait for
	// request headers, mitigating Slowloris-style attacks.
	httpReadHeaderTimeout = 60 * time.Second

	// pprofMutexProfileFraction is the rate passed to
	// runtime.SetMutexProfileFraction when the WR_PPROF_ADDR endpoint is
	// enabled: on average 1 in this many mutex contention events is reported.
	pprofMutexProfileFraction = 5

	// pprofBlockProfileRate is the rate (in nanoseconds) passed to
	// runtime.SetBlockProfileRate when the WR_PPROF_ADDR endpoint is enabled:
	// on average one blocking event is sampled per this many nanoseconds blocked.
	pprofBlockProfileRate = 10000

	// portCheckDialTimeout is how long shutdown waits when probing whether a
	// server port is still being listened to.
	portCheckDialTimeout = 10 * time.Millisecond

	// drainPollInterval is how often Drain() polls the queue to see whether all
	// runners have finished.
	drainPollInterval = 1 * time.Second

	// maxConcurrentLostCleanups is how many lost jobs may have their pinned
	// behaviours running in the manager at once.
	//
	// The cleanup among those behaviours holds open every level of the path it
	// deletes, 6 or 7 descriptors, and a farm-wide loss of contact declares tens of
	// thousands of jobs lost in one breath, each with a goroutine of its own. wr
	// never raises its own RLIMIT_NOFILE, so descriptors run out first at the 1024 a
	// manager commonly inherits, of which 32 cleanups is about a fifth. Jobs beyond
	// the bound WAIT rather than being skipped, a parked goroutine being cheaper.
	maxConcurrentLostCleanups = 32
)

// ServerVersion gets set during build:
// go build -ldflags "-X github.com/VertebrateResequencing/wr/jobqueue.ServerVersion=\
// `git describe --tags --always --long --dirty`".
var ServerVersion string //nolint:gochecknoglobals // set at build time via -ldflags

// these global variables hold the default values for the corresponding
// ServerTimings fields (and a few non-timing knobs). The timing ones are no
// longer read directly during operation -- a Server resolves its own
// ServerTimings in Serve() (see ServerConfig.Timings) -- so different servers
// (eg. in parallel tests) can use different values without racing on shared
// globals.
//
//nolint:gochecknoglobals // mutable package defaults for ServerTimings; tests override them per-server
var (
	ServerInterruptTime                             = 1 * time.Second
	ServerItemTTR                                   = 60 * time.Second
	ServerReserveTicker                             = 1 * time.Second
	ServerCheckRunnerTime                           = 1 * time.Minute
	ServerShutdownWaitTime                          = 5 * time.Second
	ServerLostJobCheckTimeout                       = 15 * time.Second
	ServerLostJobCheckRetryTime                     = 30 * time.Minute
	ServerLostRunnerBackstop                        = 1 * time.Hour
	ServerConfirmDeadConcurrency                    = 16
	ServerMaximumRunForResourceRecommendation       = 100
	ServerMinimumScheduledForResourceRecommendation = 10
	ServerLogClientErrors                           = true
	serverShutdownRunnerTickerTime                  = 50 * time.Millisecond

	// ServerShutdownRunnerWait is the default ServerTimings.ShutdownRunnerWait:
	// the most a shutdown waits for its runners to exit before finishing
	// without them. It is half of the 2 minutes `wr manager stop` waits for the
	// manager to exit before it adds time for the final backup of the
	// database, leaving the other half for the rest of the shutdown.
	ServerShutdownRunnerWait = 60 * time.Second

	// serverSubscriptionIdleTimeout is the default
	// ServerTimings.SubscriptionIdleTimeout.
	serverSubscriptionIdleTimeout = 30 * time.Minute

	// serverReqStatRefreshInterval is the default
	// ServerTimings.ReqStatRefreshInterval.
	serverReqStatRefreshInterval = 1 * time.Second

	// subscriptionIdleTimeoutMin is the shortest
	// ServerTimings.SubscriptionIdleTimeout a server uses. A shorter one would
	// drop live clients' subscriptions during their long polls, which last up
	// to serverSubscriptionHoldTime. It is a var only so tests can lower it.
	subscriptionIdleTimeoutMin = defaultSubscriptionIdleTimeoutMin

	// httpServerShutdownTime is the time we'll wait before forcing
	// http.Server{}.Shutdown() to complete, otherwise it takes 500ms if there
	// were listeners.
	httpServerShutdownTime = 1 * time.Millisecond
)

// BsubID is used to give added jobs a unique (atomically incremented) id when
// pretending to be bsub.
var BsubID uint64 //nolint:gochecknoglobals

// numRPCReaders is the number of concurrent goroutines that call RecvMsg() on
// the single command socket to admit client RPCs (spec B1). A small fixed value
// lets control/status RPCs (wr status, wr limit, wr suspend) be admitted without
// queuing behind a burst of reserve/touch/archive traffic, since Go channel
// receives fan out one message per receiver and mangos routes each reply by the
// message's pipe-ID header regardless of which reader admitted it. It is a
// package var (not user-configurable) purely so tests can lower it to 1 or raise
// it; production always uses the default.
//
//nolint:gochecknoglobals // internal tuning knob; a var only so tests can vary it
var numRPCReaders = 6

// recoveryHeartbeatInterval is how often the background prior-state recovery
// says it is still working while the re-enqueue is in flight (spec B1). The
// enqueue is a single batch, so there is no per-job progress to report (the
// restored count jumps 0 -> total in one step); a time-based heartbeat is the
// only thing that distinguishes a slow recovery from a hung manager. It is
// deliberately longer than a whole warm restart's recovery (~40s for ~148k
// jobs) so the common fast case logs no heartbeat at all. It is a package var
// (not user-configurable) purely so tests can shorten it.
//
//nolint:gochecknoglobals // internal tuning knob; a var only so tests can vary it
var recoveryHeartbeatInterval = time.Minute

// envPprofAddr is the environment variable that, when set to a host:port (eg.
// "localhost:6060"), makes Serve() start an opt-in net/http/pprof endpoint for
// profiling the manager. It is unset by default, in which case no endpoint is
// started and there is no profiling overhead.
const envPprofAddr = "WR_PPROF_ADDR"

// recoveryPauseHookForTest, if non-nil, is copied into each new Server's
// recoveryPauseHook during Serve so a test can install a hook that blocks
// background recovery before it re-enqueues anything. It is a test-only seam
// and is nil in production.
//
//nolint:gochecknoglobals // deliberate test seam, mirroring statusWSDetailsHook
var recoveryPauseHookForTest func()

// priorJobsDecodeHookForTest, if non-nil, is called by decodePriorJobs before it
// reads the store, and an error it returns is returned in place of the read, so
// a test can make prior-state recovery fail to start. It is a test-only seam
// and is nil in production.
//
//nolint:gochecknoglobals // deliberate test seam, mirroring recoveryPauseHookForTest
var priorJobsDecodeHookForTest func() error

// limitGroupsStoredHook, if non-nil, is called by Server.storeLimitGroups once
// the database has stored an add's, modify's or `wr limit`'s limit groups,
// before the limiter is updated. It is a test-only seam and is nil in production.
//
//nolint:gochecknoglobals // deliberate test seam, mirroring deleteOnFailureHook
var limitGroupsStoredHook func()

// limitGroupsAppliedHook, if non-nil, is called by
// Server.applyStoredLimitGroups once it has read the limits back from the
// database, before it gives them to the limiter, with lgmutex held. It is a
// test-only seam and is nil in production.
//
//nolint:gochecknoglobals // deliberate test seam, mirroring limitGroupsStoredHook
var limitGroupsAppliedHook func()

// deleteOnFailureHook, if non-nil, is called by the goroutine that removes a
// buried job with a remove-on-failure behaviour, just before it removes it, so a
// test can hold that goroutine while the server stops. It is a test-only seam
// and is nil in production.
//
//nolint:gochecknoglobals // deliberate test seam, mirroring recoveryPauseHookForTest
var deleteOnFailureHook func()

// shutdownRunnersWaitHook, if non-nil, is called when shutdown starts waiting
// for runners to die, so a test can hold shutdown in that window. It is a
// test-only seam and is nil in production.
//
//nolint:gochecknoglobals // deliberate test seam, mirroring deleteOnFailureHook
var shutdownRunnersWaitHook func()

// confirmServerDeadHook, if non-nil, is called by the goroutine that confirms a
// bad cloud server dead, before it waits, so a test can hold that goroutine
// while the server stops. It is a test-only seam and is nil in production.
//
//nolint:gochecknoglobals // deliberate test seam, mirroring deleteOnFailureHook
var confirmServerDeadHook func()

// startPersistedHook, if non-nil, is called with a job's key once handleStart's
// durable write of that job's start has committed, before the start is
// acknowledged. A crash-recovery test needs that boundary: a manager killed
// before the write commits comes back with the job as never started, and the
// in-memory running state is set before the write, so it cannot tell the two
// apart. It is a test-only seam and is nil in production.
//
//nolint:gochecknoglobals // deliberate test seam, mirroring deleteOnFailureHook
var startPersistedHook func(key string)

// releaseSnapshotTakenHook, if non-nil, is called once releaseRun has taken its
// snapshot of a job and found it still on the run being released, and before it
// changes the job's item: the window in which another release of the same run
// can land. It is nil in production.
//
//nolint:gochecknoglobals // deliberate test seam, mirroring deleteOnFailureHook
var releaseSnapshotTakenHook func()

// releaseReportAcceptedHook, if non-nil, is called with a job's key once
// handleRelease has accepted a runner's release or bury report as the owner's,
// before the release acts on the job, so a test can have the job reserved again
// in between. It is a test-only seam and is nil in production.
//
//nolint:gochecknoglobals // deliberate test seam, mirroring deleteOnFailureHook
var releaseReportAcceptedHook func(key string)

// reservationQueuedHook, if non-nil, is called with a job's key once a
// reservation has moved the job's item to the run sub-queue, before the job is
// reset for the new run and given to its new runner, so a test can have the
// job's previous runner report in between. It is a test-only seam and is nil in
// production.
//
//nolint:gochecknoglobals // deliberate test seam, mirroring deleteOnFailureHook
var reservationQueuedHook func(key string)

// reservationAbandonedHook, if non-nil, is called with a job's key once
// abandonReservation has released the job's item back to the ready sub-queue,
// so a test can have the job reserved again before the abandon returns. It is a
// test-only seam and is nil in production.
//
//nolint:gochecknoglobals // deliberate test seam, mirroring deleteOnFailureHook
var reservationAbandonedHook func(key string)

// abandonDecidedHook, if non-nil, is called with a job's key once
// releaseAbandonedItem has decided whether to release or bury the job, before
// it does either, so a test can kill the job, or mark it to run again, in
// between. It is a test-only seam and is nil in production.
//
//nolint:gochecknoglobals // deliberate test seam, mirroring deleteOnFailureHook
var abandonDecidedHook func(key string)

// abandonRequeueHook, if non-nil, is called with a job's key once
// requeueAbandonedItem is about to move the job's item out of the run
// sub-queue, after releaseAbandonedItem took the job's mark to run again, so a
// test can mark the job again in between. It is a test-only seam and is nil in
// production.
//
//nolint:gochecknoglobals // deliberate test seam, mirroring deleteOnFailureHook
var abandonRequeueHook func(key string)

// kickQueuedHook, if non-nil, is called with a job's key once kickJobs has moved
// the job's item out of the bury sub-queue, so a test can have the job reserved
// before the kick returns. It is a test-only seam and is nil in production.
//
//nolint:gochecknoglobals // deliberate test seam, mirroring deleteOnFailureHook
var kickQueuedHook func(key string)

// resumeQueuedHook, if non-nil, is called with a job's key once resumeJob has
// moved the job's item out of the suspended sub-queue, so a test can have the
// job reserved and started before the resume returns. It is a test-only seam
// and is nil in production.
//
//nolint:gochecknoglobals // deliberate test seam, mirroring deleteOnFailureHook
var resumeQueuedHook func(key string)

// suspendQueuedHook, if non-nil, is called with a job's key once suspendJob has
// suspended the job and moved its item into the suspended sub-queue, so a test
// can act on the job before suspendJob returns. It is a test-only seam and is
// nil in production.
//
//nolint:gochecknoglobals // deliberate test seam, mirroring deleteOnFailureHook
var suspendQueuedHook func(key string)

// lostEndStateAppliedHook, if non-nil, is called with a job's key, before the
// job is written: by ackAlreadyReleased once it has replaced a lost release's
// end state with the owner's report, and by finalizeBuriedWaiting once it has
// applied any bury of a waiting item, whether or not it replaced an end state.
// A test can then have the job kicked or reserved. It is a test-only seam and
// is nil in production.
//
//nolint:gochecknoglobals // deliberate test seam, mirroring deleteOnFailureHook
var lostEndStateAppliedHook func(key string)

// resumeItemReadyHook, if non-nil, is called with a job's key once
// resumeQueueItem's ResumeWith has returned, so a test can have the item
// reserved before the resume returns. It is a test-only seam and is nil in
// production.
//
//nolint:gochecknoglobals // deliberate test seam, mirroring deleteOnFailureHook
var resumeItemReadyHook func(key string)

// dependencyUpdatesHook, if non-nil, is called by an add once its write has
// committed and before it applies its live dependents' new dependencies to the
// queue, so a test can have a dependent finish in between. It is a test-only
// seam and is nil in production.
//
//nolint:gochecknoglobals // deliberate test seam, mirroring deleteOnFailureHook
var dependencyUpdatesHook func()

// newJobsStoredErrHook, if non-nil, is called by an add once its write has
// committed, and an error it returns fails the add there, so a test can have an
// add fail after its write. It is a test-only seam and is nil in production.
//
//nolint:gochecknoglobals // deliberate test seam, mirroring deleteOnFailureHook
var newJobsStoredErrHook func() error

// archiveCommittedHook, if non-nil, is called with a job's key by an archive
// whose write has returned, before it removes the job's queue item, so a test
// can have an add read the job complete while its item is still queued. It is
// a test-only seam and is nil in production.
//
//nolint:gochecknoglobals // deliberate test seam, mirroring deleteOnFailureHook
var archiveCommittedHook func(key string)

// dependentReadHook, if non-nil, is called with a dependent's key once its
// in-memory job has been read from the queue, before the job's queue item is
// given new dependencies, so a test can have the item replaced in between. It is
// a test-only seam and is nil in production.
//
//nolint:gochecknoglobals // deliberate test seam, mirroring deleteOnFailureHook
var dependentReadHook func(key string)

// modifyAppliedHook, if non-nil, is called by a modify whose modifier changed
// some jobs in memory, at the last point before it changes their queue keys and
// persists them, so a test can run another modify in between. It is a test-only
// seam and is nil in production.
//
//nolint:gochecknoglobals // deliberate test seam, mirroring deleteOnFailureHook
var modifyAppliedHook func()

// archiveRemovedHook, if non-nil, is called with a job's key by an archive that
// has removed that job's queue item, before it drops the job's dep group
// memberships and rep group lookup, so a test can have an add bring the job back
// in between. It is a test-only seam and is nil in production.
//
//nolint:gochecknoglobals // deliberate test seam, mirroring deleteOnFailureHook
var archiveRemovedHook func(key string)

// sgroup represents a scheduler group.
const (
	// persistentScheduleFailures is the number of consecutive scheduling
	// failures for a group after which the failure is logged at Error level
	// (rather than Warn) so a permanently-failing submit becomes visible.
	persistentScheduleFailures = 3

	// scheduleRetryBackoffMax caps the jittered exponential backoff between
	// retries of a failing scheduling attempt (used as the retry backoff's Max).
	scheduleRetryBackoffMax = 30 * time.Minute

	// scheduleRetryBackoffFactor is the multiplier applied to the retry backoff
	// after each consecutive scheduling failure (used as the backoff's Factor).
	scheduleRetryBackoffFactor = 2
)

// exitCodeInterruptedShutdown is the exit code of a manager interrupted while
// shutting down (see shutdownIgnoringSignals): 128 plus SIGINT's number, as a
// shell reports a process killed by SIGINT.
const exitCodeInterruptedShutdown = 128 + int(syscall.SIGINT)

// errReleaseReporterSupplanted is returned by releaseJob, having changed
// nothing, when a runner's release or bury report arrives for a job that has
// since been reserved by another runner. getijForReport accepted the report as
// the owner's, but a new reservation landed before releaseJob looked at the
// job, and the old owner's report must not bury or release the new run.
var errReleaseReporterSupplanted = errors.New("job reserved by another runner since the report was accepted")

// touchAfterRunEnded is the detail logged for a touch refused as a bad job
// because its runner has already reported how its run of the job ended.
const touchAfterRunEnded = ErrBadJob + "; its runner already reported how its run ended"

// scheduleRetryEndingHook, if non-nil, is called by a schedule retry loop after
// an attempt has succeeded and before the loop decides whether to end, so a
// test can fail another attempt in between. nil in production.
//
//nolint:gochecknoglobals // deliberate test seam, mirroring archiveCommittedHook
var scheduleRetryEndingHook func()

// beforeJobChangeHook, when non-nil, is called with a job's key by a kick,
// suspend or resume of the job, or the release of its abandoned reservation,
// before it asks the queue to change the job's item, and so before the change
// is made. It is nil in production and exists so tests can change the job in
// between.
//
//nolint:gochecknoglobals // prod-inert test seam
var beforeJobChangeHook func(key string)

const (
	errMissingSubscriptionScope subscriptionRequestError = "missing subscription scope"
	errSubscriptionClosed       subscriptionRequestError = "subscription closed"
	errUnknownSubscription      subscriptionRequestError = "unknown subscription"
)

// releaseOutcome is what applyReleaseQueueChange did with a released job's
// item.
type releaseOutcome int

const (
	// releaseMoved took the item out of the run sub-queue, so
	// finalizeReleasedJob records the release and gives back its run's
	// scheduler group count.
	releaseMoved releaseOutcome = iota

	// releaseAlreadyDone found nothing to change, so finalizeReleasedJob is not
	// called again.
	releaseAlreadyDone

	// releaseBuriedWaiting buried an item waiting to run again.
	// finalizeReleasedJob records the bury, but whoever took the item out of
	// Run already gave back its run's scheduler group count.
	releaseBuriedWaiting
)

// ServerTimings holds the timing parameters a Server operates with. These were
// previously package-level globals that tests mutated, which prevented running
// servers concurrently; they are now per-Server config. Set any subset on
// ServerConfig.Timings; each non-positive duration or rounding value is
// replaced with its default (the matching Server*/Client* package variable
// above, or Rec*Round constant) by Serve().
// Most are fixed once the server starts; ItemTTR, LostJobCheckTimeout, and
// LostJobCheckRetryTime can additionally be adjusted at runtime via the Server's
// setter methods.
type ServerTimings struct {
	// InterruptTime is how long the server blocks waiting to receive from
	// clients before checking for signals etc. (default ServerInterruptTime).
	InterruptTime time.Duration

	// ItemTTR is the time-to-release given to queued items: a reserved job not
	// touched within this long is considered lost (default ServerItemTTR).
	ItemTTR time.Duration

	// CheckRunnerTime is how often the server re-checks whether it needs to
	// spawn runners (default ServerCheckRunnerTime).
	CheckRunnerTime time.Duration

	// LostJobCheckTimeout is how long the server gives a "lost" job's host to
	// respond when confirming the job is really dead (default
	// ServerLostJobCheckTimeout). Adjustable at runtime.
	LostJobCheckTimeout time.Duration

	// LostJobCheckRetryTime is how long the server waits before re-checking a
	// lost job that could not be confirmed dead (default
	// ServerLostJobCheckRetryTime). Adjustable at runtime.
	LostJobCheckRetryTime time.Duration

	// LostRunnerBackstop is how long a job may sit parked Lost -- its command's
	// process gone but its runner process apparently still alive (so the
	// confirm-dead check will not declare it dead) -- before the server treats the
	// runner as wedged and force-kills it on its host, letting the normal
	// dead-confirmation path re-run the job and reclaim its limit-group slot
	// (default ServerLostRunnerBackstop, a generous 1h essentially never hit in
	// normal operation). Non-positive values are replaced by the default, so the
	// backstop is always on. In production it only takes effect if the operator's
	// forced command permits the kill; otherwise it is a safe no-op (see the
	// privatekeypath docs in cmd/conf.go and KillProcessOnHost). Tests set it low.
	LostRunnerBackstop time.Duration

	// ConfirmDeadConcurrency bounds how many HOSTS are confirm-dead ssh-checked at
	// once (default ServerConfirmDeadConcurrency). The confirm-dead coordinator
	// (confirmdead.go) groups a host's lost-job pid checks onto one connection and
	// holds one slot here per host it is checking. Under a mass false-lost event (a
	// freeze/overload firing the TTR on thousands of jobs at once) markJobLost
	// would otherwise spawn an unbounded storm of concurrent ssh sessions (file
	// descriptors, network, CPU, and load on the single ssh auth path); excess
	// hosts' checks wait for a slot. A delayed confirmation is safe: the both-pid
	// check never condemns a live runner, so genuinely-dead jobs are merely
	// reclaimed a little more slowly. Tests set it low. Non-positive values are
	// replaced by the default.
	ConfirmDeadConcurrency int

	// ReleaseDelayMin is the minimum backoff before a released job becomes
	// runnable again (default ClientReleaseDelayMin).
	ReleaseDelayMin time.Duration

	// TouchInterval is how often clients should touch their running jobs. It is
	// sent to connecting clients (which use it as their default touch
	// frequency) and used by the server to decide how long to wait for runners
	// during shutdown (default ClientTouchInterval).
	TouchInterval time.Duration

	// RetryWait is how long a client waits between attempts to reconnect to the
	// server (eg. to report a finished job after the server restarted); sent to
	// connecting clients (default ClientRetryWait).
	RetryWait time.Duration

	// RetryTime is the total time a client keeps retrying to reach the server
	// before giving up; sent to connecting clients (default ClientRetryTime).
	RetryTime time.Duration

	// RecSecRound is the number of seconds that recommended reserve times are
	// rounded up to (default RecSecRound).
	RecSecRound int

	// RecMBRound is the number of megabytes that recommended memory and disk
	// reservations are rounded up to (default RecMBRound).
	RecMBRound int

	// ShutdownSocketWait is how long shutdown waits, after client handling has
	// stopped, before closing the command socket, to let in-flight messages
	// drain (default serverSocketWait). Tests set this low to shut servers down
	// faster.
	ShutdownSocketWait time.Duration

	// ShutdownRunnerWait is the most a shutdown waits, from its start, for the
	// runners it has told to die to exit. After that it finishes shutting down
	// without them, logging how many jobs they were still running (default
	// ServerShutdownRunnerWait).
	ShutdownRunnerWait time.Duration

	// BindRetryBudget is how long the server retries a port something else is
	// listening on before giving up: Serve's reservation of its ports, and
	// publication's bind of the manager port (default serverBindRetryBudget).
	// Tests set it low.
	BindRetryBudget time.Duration

	// SubscriptionIdleTimeout is how long a client subscription (the one behind
	// WaitForJobs, SubmitJobsAndWait or AddAndWait) may go without being polled
	// before the server drops it, as a lost unsubscribe would otherwise strand
	// it until the server stops. A live client polls every
	// serverSubscriptionHoldTime at most, and one whose subscription was dropped
	// anyway resubscribes and catches up on its next poll (default
	// serverSubscriptionIdleTimeout). A value under twice
	// serverSubscriptionHoldTime (50s) is raised to that, since it would drop
	// the subscriptions of clients in the middle of a poll.
	SubscriptionIdleTimeout time.Duration

	// ReqStatRefreshInterval is the least time between two loads of one
	// ReqGroup's learned requirements from the database (default
	// serverReqStatRefreshInterval, 1s). Negative means no limit, for tests.
	ReqStatRefreshInterval time.Duration
}

// dfltDuration returns v, or def if v is not positive.
func dfltDuration(v, def time.Duration) time.Duration {
	if v <= 0 {
		return def
	}

	return v
}

// withDefaults returns a copy of t with every non-positive duration or
// rounding value replaced by its package-default value, except that a negative
// ReqStatRefreshInterval becomes 0, meaning no limit.
func (t ServerTimings) withDefaults() ServerTimings {
	t.InterruptTime = dfltDuration(t.InterruptTime, ServerInterruptTime)
	t.ItemTTR = dfltDuration(t.ItemTTR, ServerItemTTR)
	t.CheckRunnerTime = dfltDuration(t.CheckRunnerTime, ServerCheckRunnerTime)
	t.LostJobCheckTimeout = dfltDuration(t.LostJobCheckTimeout, ServerLostJobCheckTimeout)
	t.LostJobCheckRetryTime = dfltDuration(t.LostJobCheckRetryTime, ServerLostJobCheckRetryTime)
	t.LostRunnerBackstop = dfltDuration(t.LostRunnerBackstop, ServerLostRunnerBackstop)
	t.ReleaseDelayMin = dfltDuration(t.ReleaseDelayMin, ClientReleaseDelayMin)
	t.TouchInterval = dfltDuration(t.TouchInterval, ClientTouchInterval)
	t.RetryWait = dfltDuration(t.RetryWait, ClientRetryWait)
	t.RetryTime = dfltDuration(t.RetryTime, ClientRetryTime)

	if t.ConfirmDeadConcurrency <= 0 {
		t.ConfirmDeadConcurrency = ServerConfirmDeadConcurrency
	}

	if t.RecSecRound <= 0 {
		t.RecSecRound = RecSecRound
	}

	if t.RecMBRound <= 0 {
		t.RecMBRound = RecMBRound
	}

	t.ShutdownSocketWait = dfltDuration(t.ShutdownSocketWait, serverSocketWait)
	t.ShutdownRunnerWait = dfltDuration(t.ShutdownRunnerWait, ServerShutdownRunnerWait)
	t.BindRetryBudget = dfltDuration(t.BindRetryBudget, serverBindRetryBudget)
	t.SubscriptionIdleTimeout = max(dfltDuration(t.SubscriptionIdleTimeout, serverSubscriptionIdleTimeout),
		subscriptionIdleTimeoutMin)

	switch {
	case t.ReqStatRefreshInterval < 0:
		t.ReqStatRefreshInterval = 0
	case t.ReqStatRefreshInterval == 0:
		t.ReqStatRefreshInterval = serverReqStatRefreshInterval
	}

	return t
}

type subscriptionRequestError string

func (e subscriptionRequestError) Error() string {
	return string(e)
}

// Error records an error and the operation and item that caused it.
type Error struct {
	Op   string // name of the method
	Item string // the item's key
	Err  string // one of our Err* vars
}

func (e Error) Error() string {
	return "jobqueue " + e.Op + "(" + e.Item + "): " + e.Err
}

// routineClientRequestError wraps the Error a client request was refused with
// when refusing it is the expected outcome of normal client behaviour, so the
// client still gets its error but the manager does not log it as a failure.
type routineClientRequestError struct {
	err Error
}

func (e routineClientRequestError) Error() string {
	return e.err.Error()
}

func (e routineClientRequestError) Unwrap() error {
	return e.err
}

// serverResponse is the struct that the server sends to clients over the
// network in response to their clientRequest.
type serverResponse struct {
	Err             string // string instead of error so we can decode on the client side
	Added           int
	Existed         int
	Duplicates      DuplicateBreakdown
	AddedIDs        []string
	AddWarnings     AddWarnings
	Modified        map[string]string
	KillCalled      bool
	Job             *Job
	Jobs            []*Job
	Limit           int
	LimitGroups     map[string]int
	SInfo           *ServerInfo
	SStats          *ServerStats
	CompletionTimes map[string]time.Time
	StatusSummaries map[string]*RepGroupStatus
	DB              []byte // a chunk of a backup (see Client.BackupDB)
	BackupID        string // the backup DB is a chunk of
	BackupDone      bool   // DB is the backup's last chunk
	Path            string
	BadServers      []*BadServer
	SubscriptionID  string
	JobUpdates      []*JobUpdate
}

// ServerInfo holds basic addressing info about the server.
type ServerInfo struct {
	Addr       string // ip:port
	Host       string // hostname
	FQDN       string // fully qualified domain name
	Port       string // port
	WebPort    string // port of the web interface
	PID        int    // process id of server
	Deployment string // deployment the server is running under
	Scheduler  string // the name of the scheduler that jobs are being submitted to
	// Mode is ServerModeNormal if the server is running normally, or
	// ServerModeDrain|Paused if draining or paused.
	Mode string

	// the following timing parameters are sent to clients on connection, so
	// that client behaviour (touch frequency, reconnection backoff) defaults to
	// what the server's config specifies rather than to client-side globals. A
	// client may still override them locally (eg. to touch slower than the TTR
	// in a test).
	TouchInterval time.Duration // how often clients should touch running jobs
	RetryWait     time.Duration // how long clients wait between reconnect attempts
	RetryTime     time.Duration // total time clients keep retrying to reach the server
}

// ServerVersions holds the server version (git tag) and API version supported.
type ServerVersions struct {
	Version string
	API     string
}

// ServerStats holds information about the jobqueue server for sending to
// clients.
type ServerStats struct {
	Delayed int           // how many jobs are waiting following a possibly transient error
	Ready   int           // how many jobs are ready to begin running
	Running int           // how many jobs are currently running
	Buried  int           // how many jobs are no longer being processed because of seemingly permanent errors
	ETC     time.Duration // how long until the slowest of the currently running jobs is expected to complete
}

// rgToKeys is a thread-safe map of RepGroup to a PList of keys.
type rgToKeys struct {
	sync.RWMutex
	lookup map[string]*orderedset.OrderedSet[string]
}

func newRGToKeys() *rgToKeys {
	return &rgToKeys{lookup: make(map[string]*orderedset.OrderedSet[string])}
}

// Add adds the key to the list of keys for the given RepGroup. You must hold a
// Lock() when using this method!
func (r *rgToKeys) Add(rg string, key string) {
	if _, ok := r.lookup[rg]; !ok {
		r.lookup[rg] = orderedset.New[string]()
	}

	r.lookup[rg].Add(key)
}

// Delete removes the key from the list of keys for the given RepGroup, and
// forgets the RepGroup once it has no keys left, so that RepGroups that are
// never used again do not accumulate. You must hold a Lock() when using this
// method!
func (r *rgToKeys) Delete(rg string, key string) {
	keys, ok := r.lookup[rg]
	if !ok {
		return
	}

	keys.Delete(key)

	if keys.Size() == 0 {
		delete(r.lookup, rg)
	}
}

// Values gets the keys for the given RepGroup. It does its own RLock(); do not
// try to RLock() before calling this.
func (r *rgToKeys) Values(rg string) []string {
	r.RLock()
	defer r.RUnlock()

	plist, ok := r.lookup[rg]
	if !ok {
		return nil
	}

	return plist.Values()
}

// BadServer is the details of servers that have gone bad that we send to the
// status webpage. Previously bad servers can also be sent if they become good
// again, hence the IsBad boolean.
type BadServer struct {
	ID      string
	Name    string
	IP      string
	Date    int64 // seconds since Unix epoch
	IsBad   bool
	Problem string
}

// jstateCount is a from->to state-count delta sent to the status web page: the
// count in FromState drops by Count, the count in ToState rises by Count. This
// is v0.36.5's status-bar feed, restored (alongside statusCaster) in place of
// the removed absolute per-RepGroup counter. RepGroup "+all+" aggregates all
// live jobs across all RepGroups.
type jstateCount struct {
	RepGroup  string
	FromState JobState
	ToState   JobState
	Count     int

	// seq is the queue change sequence of the move this delta reports, or 0 for
	// a delta that is not a queue move (a job going lost or coming back). It is
	// never sent: the status pump uses it to drop a delta whose move the
	// connection's seed already counted (see wsConnWriter).
	seq uint64
}

// SchedulerIssue is the details of a scheduler problem encountered that we send
// to the status webpage and expose to clients.
type SchedulerIssue struct {
	Msg       string
	FirstDate int64 // seconds since Unix epoch
	LastDate  int64
	Count     int // the number of identical Msg sent
}

// schedulerIssue is retained as the package-internal name used by the existing
// web UI paths.
type schedulerIssue = SchedulerIssue

// SchedulerAlerts contains every scheduler alert currently surfaced by the web
// UI: dismissible scheduler issues and cloud servers thought to be bad.
type SchedulerAlerts struct {
	Issues     []*SchedulerIssue
	BadServers []*BadServer
}

type sgroup struct {
	name     string
	count    int
	skipped  int
	req      *scheduler.Requirements
	priority uint8
	// failures counts consecutive scheduling failures for this group. It drives
	// only the Warn->Error log escalation (at persistentScheduleFailures); the
	// retry delay itself is driven by retryBackoff. It is only accumulated within
	// a single persistent retry loop (clone/snapshot deliberately reset it to 0),
	// and is accessed under the same locking discipline as count.
	failures int
	// retryBackoff is the lazily-created, per-group jittered exponential backoff
	// used to space out schedule retries. clone/snapshot deliberately leave it
	// nil so a fresh group starts with a fresh backoff, while the retry chain
	// reuses the same object it was handed. Accessed under the same locking
	// discipline as failures.
	retryBackoff *backoff.Backoff
	// racID, when not 0, is the id a rac cycle gave the group as it made it,
	// unique to the group (see Server.ensureGroup); clone and snapshot leave it 0.
	racID uint64
	sync.RWMutex
}

// ensureRetryBackoff returns the group's schedule-retry backoff, lazily creating
// it on first use with the given Min and the package-level retry Max/Factor,
// using a real-time Sleeper (whose Sleep aborts on context cancellation). The
// caller must have the same exclusive access as for failures (the group lock, or
// exclusive ownership of a fresh clone/snapshot).
func (s *sgroup) ensureRetryBackoff(minDelay time.Duration) *backoff.Backoff {
	if s.retryBackoff == nil {
		s.retryBackoff = &backoff.Backoff{
			Min:     minDelay,
			Max:     scheduleRetryBackoffMax,
			Factor:  scheduleRetryBackoffFactor,
			Sleeper: &backofftime.Sleeper{},
		}
	}

	return s.retryBackoff
}

// resetRetryState clears the group's consecutive failure count and, if a retry
// backoff has been created, resets it so the next retry sleeps for Min again.
// Called on a successful schedule, under the same locking discipline as
// failures.
func (s *sgroup) resetRetryState() {
	s.failures = 0

	if s.retryBackoff != nil {
		s.retryBackoff.Reset()
	}
}

// clone creates a new copy of the sgroup with the given count.
func (s *sgroup) clone(count int) *sgroup {
	s.RLock()
	defer s.RUnlock()

	return &sgroup{
		name:     s.name,
		count:    count,
		skipped:  s.skipped,
		req:      s.req.Clone(),
		priority: s.priority,
	}
}

// snapshot returns a clone of the sgroup carrying its current count, taken under
// a single read lock. Use this (rather than clone) when the current count is
// wanted, so scheduling can operate on a stable copy without holding any sgroup
// lock across slow scheduler operations.
func (s *sgroup) snapshot() *sgroup {
	s.RLock()
	defer s.RUnlock()

	return &sgroup{
		name:     s.name,
		count:    s.count,
		skipped:  s.skipped,
		req:      s.req.Clone(),
		priority: s.priority,
	}
}

// getCount is a thread-safe way of getting the current count.
func (s *sgroup) getCount() int {
	s.RLock()
	defer s.RUnlock()

	return s.count
}

// decrement is a thread-safe way of dropping the count of the group by the
// given amount.
//
// If the sgroup's skipped is greater than 0, first decrements that and only
// decrements count if given drop is greater than skipped.
//
// Returns the new count, or -1 if the count didn't change.
func (s *sgroup) decrement(drop int) int {
	if drop < 1 {
		return -1
	}

	s.Lock()
	defer s.Unlock()

	if s.skipped > 0 {
		if drop <= s.skipped {
			s.skipped -= drop

			return -1
		}

		drop -= s.skipped
		s.skipped = 0
	}

	prev := s.count

	s.count -= drop
	if s.count < 0 {
		s.count = 0
	}

	if s.count == prev {
		return -1
	}

	return s.count
}

// hasSkips is a thread-safe way of seeing if skipped is greater than 0.
func (s *sgroup) hasSkips() bool {
	s.RLock()
	defer s.RUnlock()

	return s.skipped > 0
}

type casterMember struct {
	group *caster
	In    chan any
	done  chan struct{}
	send  sync.Mutex
	once  sync.Once

	// queue and notify are only used by never-drop members (see caster.neverDrop
	// and casterMember.pump). queue is an unbounded buffer of pending values
	// guarded by send; notify is a coalescing (buffered-1) wake-up for the pump
	// goroutine that drains queue into In at client speed.
	queue  []any
	notify chan struct{}
}

func (cm *casterMember) Close() {
	cm.once.Do(func() {
		cm.group.Lock()
		delete(cm.group.members, cm)
		cm.group.Unlock()
		close(cm.done)
	})
}

type caster struct {
	members map[*casterMember]struct{}
	closed  bool
	// neverDrop, when true, makes members buffer every sent value in an unbounded
	// in-memory queue drained to In at client speed, so no value is ever dropped.
	// This is required for the status feed, whose jstateCount deltas are
	// non-idempotent (a dropped running->complete delta is never re-derived on a
	// live connection). When false, members drop on overflow of a 1-slot buffer,
	// which is safe for the bad-server/scheduler feeds because they carry
	// idempotent full sets recovered by the next set or a client re-request.
	neverDrop bool
	sync.RWMutex
}

func newCaster(neverDrop bool) *caster {
	return &caster{members: make(map[*casterMember]struct{}), neverDrop: neverDrop}
}

func (c *caster) Broadcasting(time.Duration) {}

func (c *caster) Join() *casterMember {
	member := &casterMember{
		group: c,
		In:    make(chan any, 1),
		done:  make(chan struct{}),
	}

	if c.neverDrop {
		member.notify = make(chan struct{}, 1)

		go member.pump()
	}

	c.Lock()
	if !c.closed {
		c.members[member] = struct{}{}
	}
	c.Unlock()

	return member
}

func (c *caster) Send(val any) {
	c.RLock()

	if c.closed {
		c.RUnlock()

		return
	}

	members := make([]*casterMember, 0, len(c.members))
	for member := range c.members {
		members = append(members, member)
	}

	c.RUnlock()

	for _, member := range members {
		member.trySend(val)
	}
}

func (c *caster) Close() {
	c.Lock()
	c.closed = true

	members := make([]*casterMember, 0, len(c.members))
	for member := range c.members {
		members = append(members, member)
	}

	c.members = make(map[*casterMember]struct{})
	c.Unlock()

	for _, member := range members {
		member.Close()
	}
}

// trySend delivers val to this member, using one of two disciplines depending on
// the member's caster mode.
//
// For a never-drop member (the status feed), it appends val to the member's
// unbounded in-memory queue under send.Lock and wakes the pump goroutine, which
// drains the queue into In at client speed. The append is fast and NEVER drops,
// so non-idempotent jstateCount deltas (a running->complete delta is not
// re-derivable on a live connection) always reach the browser. The trade-off,
// as v0.36.5 accepted with bcast, is unbounded memory under a permanently-stuck
// client.
//
// For a drop-on-overflow member (the bad-server and scheduler feeds), it
// serialises via send.Lock then performs a non-blocking send of val into the
// member's 1-slot buffer, dropping val if the buffer is already full or the
// member is done. Those feeds are recoverable: they carry idempotent full sets,
// and a client re-requests "current", which re-broadcasts the latest set, so a
// dropped update is harmless.
func (cm *casterMember) trySend(val any) {
	cm.send.Lock()
	defer cm.send.Unlock()

	if cm.group.neverDrop {
		select {
		case <-cm.done:
			return
		default:
		}

		cm.queue = append(cm.queue, val)

		select {
		case cm.notify <- struct{}{}:
		default:
		}

		return
	}

	select {
	case <-cm.done:
	case cm.In <- val:
	default:
	}
}

// pump runs for a never-drop member only. It waits for the notify wake-up, then
// drains the whole pending queue into In, blocking on In per value at the slow
// client's speed. New values appended while a batch is in flight coalesce a
// fresh notify, so no wake-up is lost and nothing is dropped. It exits when the
// member is closed.
func (cm *casterMember) pump() {
	for {
		select {
		case <-cm.done:
			return
		case <-cm.notify:
		}

		if cm.drainQueue() {
			return
		}
	}
}

// drainQueue moves every currently-queued value into In, blocking per value on a
// slow consumer, until the queue is empty. It returns true if the member was
// closed mid-drain (signalling pump to exit).
func (cm *casterMember) drainQueue() bool {
	for {
		cm.send.Lock()
		batch := cm.queue
		cm.queue = nil
		cm.send.Unlock()

		if len(batch) == 0 {
			return false
		}

		for _, val := range batch {
			select {
			case <-cm.done:
				return true
			case cm.In <- val:
			}
		}
	}
}

type repGroupStatusOptions struct {
	RepGroup             string
	Match                RepGroupMatch
	States               []JobState
	IncludeComplete      bool
	IncludeStatusDetails bool
}

// readyJobCandidate pairs a ready job with a CHEAP scheduler-group snapshot of it
// (priority, current scheduler group and requirements, taken via a single
// job.RLock with no DB access and no q.SetReserveGroup). buildSchedulerGroups takes
// one per ready job, then runs the expensive prepareReadyJob path only on the
// subset it selects as schedulable this cycle.
type readyJobCandidate struct {
	job      *Job
	snapshot schedulerGroupSnapshot
}

// releasedRun is what applyRunEndLocked returned for a release that took its
// item out of Run, for finalizeReleasedJob.
type releasedRun struct {
	group string
	msg   string
}

// releaseReport describes one release of a job: the end state and fail reason
// to record, whether the release must be persisted or forced to a bury, and -
// crucially for the retry budget - whether it was reported by the job's owner
// after it actually tried to run the command.
type releaseReport struct {
	endState   *JobEndState
	failReason string

	// reporter is the client ID of the runner whose own release or bury this
	// is, or zero for a manager-initiated release (TTR/lost/kill). A runner's
	// report is only applied while the job is still reserved by it; see
	// errReleaseReporterSupplanted.
	reporter uuid.UUID

	// unreported is, for a manager-initiated release, the client ID of the
	// runner whose run it ends, if it ends one: the job is in the run
	// sub-queue on that runner's reservation. That runner's report of the run
	// is not applied, so the release takes it out of the job's ReleasedBy (see
	// Job.forgetReleasedByLocked). It is filled in by releaseJobSnapshot, never
	// by a caller.
	unreported uuid.UUID

	// attempted is true when the job's OWNER reported this release having
	// actually tried to run the job's Cmd (a cmd.Start() failure, or a command
	// that ran and then ended badly). Such a release spends one of the job's
	// retries even when the job has no server-side StartTime: StartTime is only
	// set by a landed start report (applyJobStart, which needs a real pid+host)
	// and resetJobForReservation re-zeroes it at every reservation, so without
	// this a command that fails before it can start retries for ever, ignoring
	// --retries and burning a scheduled runner per iteration.
	//
	// It is deliberately false for a MANAGER-initiated release (TTR/lost/kill),
	// and for an owner handing a job straight back without running it (see
	// Client.Release): a job that never reported a start may be a healthy runner
	// merely slow to get its Started() through under load, and taking its
	// retries away would be exactly the false-lost failure this whole effort
	// exists to fight.
	attempted bool

	// forceStorage forces the released job's new state to be written to disk.
	forceStorage bool

	// forceBury buries the job regardless of its remaining retry budget.
	forceBury bool

	// durable makes releaseJob return only once the job's released or buried
	// record has committed, returning that write's error. It is set for the
	// runner's own report (handleRelease), which the runner moves on from; a
	// manager-initiated release (TTR/lost/kill) has nobody waiting on it.
	durable bool

	// spendsRetry is the answer to releaseSpendsARetry for this release, decided
	// ONCE by releaseJobSnapshot and then carried to finalizeReleasedJob. It is
	// filled in by releaseJobSnapshot, never by a caller.
	//
	// It has to be carried rather than recomputed because the two sites that need
	// it take different locks at different times (RLock in releaseJobSnapshot,
	// Lock in finalizeReleasedJob, with applyReleaseQueueChange in between), and
	// job.StartTime is mutable: a jstart landing in that window on a release that
	// is not attempted would make the snapshot decide "do not bury" while
	// finalizeReleasedJob decided "spend a retry", so UntilBuried could reach 0
	// with the item left in Delay - and the next attempted release would then
	// underflow the uint8 to 255, silently restoring the unbounded retrying this
	// field exists to remove.
	spendsRetry bool

	// isRun, when set, says whether the job, which the caller has read-locked, is
	// still on the run being released. If it is not, or its item has left the run
	// sub-queue, the release changes nothing. releaseMovedOnRun and killLostRun set
	// it, so that a run released or reserved again since they looked is left
	// alone.
	isRun func(*Job) bool

	// ended is filled in by the queue change that takes the item out of Run
	// (see runEndCallback), for finalizeReleasedJob. releaseJobSnapshot sets
	// it, never a caller.
	ended *releasedRun
}

// lostJobReleaseReport is the release report the manager makes on its own
// behalf when it gives up on a job whose runner is confirmed dead, or which the
// user killed. It is never "attempted": the manager cannot know whether the
// runner got as far as trying to run the command, so a job that never reported
// a start keeps its full retry budget.
func lostJobReleaseReport() releaseReport {
	return releaseReport{
		endState:   &JobEndState{Exitcode: -1, Exited: true},
		failReason: FailReasonLost,
	}
}

// releaseSpendsARetry reports whether this release counts as one of the job's
// Retries, which it does if the job's command was actually tried: either the
// job reported a start, or its owner reported the release having tried to run
// the command (see releaseReport.attempted, which is what makes a job whose
// command can never start obey --retries instead of retrying for ever).
//
// job must be at least read-locked. Call this ONCE per release, from
// releaseJobSnapshot, and read the answer back off releaseReport.spendsRetry
// afterwards: job.StartTime is mutable, so a second evaluation can disagree with
// the first (see releaseReport.spendsRetry).
func releaseSpendsARetry(job *Job, rep releaseReport) bool {
	return rep.attempted || !job.StartTime.IsZero()
}

// applyRunEndLocked applies a release's end of run to job: the end state (only
// if rep.endState exited and the job has not already recorded one), for a
// manager's release the forgetting of the runner whose run it ends from
// ReleasedBy (rep.unreported), the fail reason, the run's own requirements as
// FailedRunReqs, and the retry budget and state. As this is a new failure, any
// user's modification no longer clears its increase. It then recomputes the
// requirements from rec, the cached learned values, so the job waits at its
// retry size. It returns the scheduler group and log message
// applyReleaseLocked returns. The caller holds job's lock.
func (j *Job) applyRunEndLocked(rep releaseReport, rec *scheduler.Requirements) (string, string) {
	if !j.Exited && rep.endState != nil && rep.endState.Exited {
		j.recordEndStateLocked(rep.endState)
	}

	j.forgetReleasedByLocked(rep.unreported)

	j.FailedRunReqs = runReqs(j.Requirements)
	j.FailBumpsCleared = 0
	j.ModifiedReqs = nil

	group, msg := j.applyReleaseLocked(rep)

	updateJobRequirementsForRetry(j, j.Override, rec)

	return group, msg
}

// applyReleaseLocked sets a released job's retry budget, state and fail
// reason, notes the runner whose report it is, if it is one
// (noteReleasedByLocked), and returns its scheduler group and a message saying
// whether it was buried or released. The caller holds job's lock.
func (j *Job) applyReleaseLocked(rep releaseReport) (string, string) {
	if rep.forceBury {
		j.UntilBuried = 0
	} else if rep.spendsRetry && j.UntilBuried > 0 {
		// obey the job's Retries count by adjusting UntilBuried if a client
		// reserved this job and tried to run the job's cmd. releaseJobSnapshot
		// decided spendsRetry; do not re-derive it here (see
		// releaseReport.spendsRetry).
		//
		// The > 0 clamp is load-bearing, not defensive noise: UntilBuried is a
		// uint8, so decrementing an already-exhausted budget wraps it to 255 and
		// silently restores the unbounded retrying this whole change removes.
		j.UntilBuried--
	}

	j.FailReason = rep.failReason
	j.noteReleasedByLocked(rep.reporter)

	if j.UntilBuried <= 0 {
		j.State = JobStateBuried

		return j.schedulerGroup, "buried job"
	}

	j.State = JobStateDelayed

	return j.schedulerGroup, "released job"
}

// releaseSnapshot is what releaseJobSnapshot read of a job being released.
type releaseSnapshot struct {
	key   string
	state JobState

	// bury says the job's item is to be buried rather than released.
	bury bool

	// waiting says the item was already out of the run sub-queue, waiting in
	// delay or ready to run again: another release of this run, such as the
	// manager's own of a lost job, took it out of Run first.
	waiting bool

	// reservedBy and runnerReservation identify the run being released, if a wr
	// runner reserved it (see moved_on_runner.go).
	reservedBy        uuid.UUID
	runnerReservation uint64

	// notTheRun says the job is no longer on the run releaseReport.isRun names.
	notTheRun bool

	// supplanted says the release is a runner's report and the job is now
	// reserved by a different runner, so the release must change nothing.
	supplanted bool

	// rep is the release being made, as releaseJobSnapshot completed it, for
	// the queue change's runEndCallback.
	rep releaseReport
}

// takeReleaseSnapshot is releaseJobSnapshot, followed, for a job still on the
// run being released, by releaseSnapshotTakenHook.
func takeReleaseSnapshot(job *Job, item *queue.Item, rep *releaseReport) releaseSnapshot {
	snap := releaseJobSnapshot(job, item, rep)

	if !snap.notTheRun && !snap.supplanted && releaseSnapshotTakenHook != nil {
		releaseSnapshotTakenHook()
	}

	return snap
}

// completeJobsBudget tracks how many more archived jobs each of limitJobs' groups
// can still contribute to a getJobsByRepGroup answer. A limit applies to the
// groups as a whole and not to each matching RepGroup, so the budget is spent as
// the RepGroup loop walks them: once a group is full, later RepGroups only count
// their members of it.
type completeJobsBudget struct {
	perGroup  int
	remaining map[string]int
}

// newCompleteJobsBudget returns the budget opts allows each of limitJobs' groups,
// or nil if opts' limit cannot be pushed down to the database at all.
//
// limitJobs groups jobs by state, exit code and fail reason, keeps the first
// Offset+Limit members of each group, and counts the rest in the last kept
// member's Similar (addJobToGroup, applyOffsetToGroups). So no more than
// Offset+Limit jobs of any one group can ever be returned, and the rest only need
// counting - a cursor step rather than a codec decode of a production-sized
// record.
//
// A filter stops the pushdown only when the pre-pass cannot DECIDE it from an
// archived record's facets, since the whole point is that a record the pre-pass
// merely counts stands in for one it never decoded. Of jobMatchesFilters' three
// filters:
//
//   - the State filter is decidable: State and Lost are both facets, and
//     archivedJobGrouper applies matchesStateFilter to them exactly as
//     jobMatchesFilters does (getDBJobsByRepGroup has also already rejected every
//     state filter but complete before the database is read at all);
//   - the FailReason/ExitCode filter is decidable for the same reason:
//     matchesFailureFilter reads only FailReason and Exitcode, and both are
//     facets. Whether an archived record can actually match it is beside the
//     point - markJobComplete clears FailReason, so today's archived records
//     mostly cannot, and discarding them in the pre-pass is precisely how they
//     stop costing a decode. Only the web status page's failed-job drill-down
//     (sendJobDetails) sets it, and it sets a Limit with it;
//   - WaitingForDepGroups is NOT decidable, so it is refused. Its input is a
//     variable-length []string that archivedJobFacets deliberately does not
//     carry, because decoding one per archived record is the very per-record
//     allocation this pushdown exists to remove - and it cannot be assumed away
//     either, since nothing clears the field when a job is archived.
func newCompleteJobsBudget(opts repGroupOptions) *completeJobsBudget {
	if opts.Limit <= 0 || opts.WaitingForDepGroups {
		return nil
	}

	return &completeJobsBudget{
		perGroup:  max(opts.Offset, 0) + opts.Limit,
		remaining: make(map[string]int),
	}
}

// limit says how many more of the given group's archived jobs are worth decoding.
func (b *completeJobsBudget) limit(group string) int {
	if remaining, spent := b.remaining[group]; spent {
		return remaining
	}

	return b.perGroup
}

// spend records that n of the given group's archived jobs have been decoded.
func (b *completeJobsBudget) spend(group string, n int) {
	b.remaining[group] = max(b.limit(group)-n, 0)
}

// startupStatusReporter writes the manager's startup-phase sidecar, which for
// however many minutes prior-state recovery takes is the PRIMARY operator
// channel: nothing is listening, so wr manager start polls this file and wr
// manager status reads it (spec E4).
//
// It is written on every start, not only after a database upgrade, and its
// removal belongs to publication and to shutdown rather than to Serve returning
// - Serve now returns at the instant the sidecar becomes the only channel. The
// PID checks in cmd's currentManagerDBUpgradeStatus are the backstop for a
// process killed without returning, not a licence to leave the file.
//
// Serve is its only constructor and every Server it builds has one, so its
// methods do not tolerate a nil receiver, the same as depGroupMembers.
type startupStatusReporter struct {
	dbFile string
	logger log15.Logger
	// startedAt is carried into every write so the sidecar's StartedAt stays the
	// start of this startup rather than the time of its latest phase.
	startedAt time.Time

	// mu guards the current phase, which refresh (called from the recovery
	// heartbeat's goroutine) rewrites with a fresh elapsed time.
	mu    sync.Mutex
	state string
	total int
}

// newStartupStatusReporter returns a reporter for dbFile's sidecar, having
// written the phase the database open has just left the manager in: at this
// point the database is open, but sockets, certificates, this host's IP and the
// scheduler are still to come and the manager cannot yet accept connections.
//
// Only a start that really did upgrade the database on open reports the
// post-upgrade phase. This file is written on EVERY start (spec E4), so a start
// that upgraded nothing reporting the post-upgrade phase would have every reader
// of the sidecar - `wr manager start`'s log line and `wr manager status` alike -
// tell the operator about a database upgrade that never happened.
func newStartupStatusReporter(dbFile string, logger log15.Logger, upgradedOnOpen bool) *startupStatusReporter {
	r := &startupStatusReporter{dbFile: dbFile, logger: logger, startedAt: time.Now()}

	if upgradedOnOpen {
		r.report(postUpgradeStartupState, postUpgradeStartupDetail, 0)
	} else {
		r.report(internal.DBStartupPrepareState, startupPrepareDetail, 0)
	}

	return r
}

// report writes state as the current startup phase, remembering it so refresh
// can rewrite it with a later elapsed time. total is the size of the wait when
// it is known, and 0 when it is not.
func (r *startupStatusReporter) report(state, detail string, total int) {
	r.mu.Lock()
	r.state, r.total = state, total
	r.mu.Unlock()

	r.write(state, detail, total)
}

// refresh rewrites the current phase with a new detail and a fresh UpdatedAt.
// That pair is the whole signal distinguishing a slow start from a hang, because
// there is no per-job progress to report: recovery enqueues in a single batch.
func (r *startupStatusReporter) refresh(detail string) {
	r.mu.Lock()
	state, total := r.state, r.total
	r.mu.Unlock()

	if state == "" {
		return
	}

	r.write(state, detail, total)
}

func (r *startupStatusReporter) write(state, detail string, total int) {
	err := internal.WriteDBUpgradeStatus(r.dbFile, internal.DBUpgradeStatus{
		State:     state,
		Detail:    detail,
		Total:     total,
		StartedAt: r.startedAt,
	})
	if err != nil {
		r.logger.Warn("failed to write startup status", "path", internal.DBUpgradeStatusPath(r.dbFile), "err", err)
	}
}

// remove deletes the sidecar. Publication calls it once the manager is
// reachable, shutdown calls it so the file does not outlive a manager that died
// in the window, and Serve's error path calls it because neither of those runs
// there.
func (r *startupStatusReporter) remove() {
	if err := internal.RemoveDBUpgradeStatus(r.dbFile); err != nil {
		r.logger.Warn("failed to remove startup status", "path", internal.DBUpgradeStatusPath(r.dbFile), "err", err)
	}
}

// racCycleGroup is one scheduler group's view of a rac cycle: a pointer to the
// shared remaining-capacity budget of each of its limit groups, and, once one of
// its jobs has been skipped, its sgroup.
type racCycleGroup struct {
	name    string
	budgets []*int
	sgroup  *sgroup
}

// limitBlocked reports whether a ready job of this scheduler group is
// limit-blocked this cycle. If it is NOT blocked it consumes one unit of each of
// its limited limit groups' shared budget (so the summed schedulable count for a
// limit group never exceeds its remaining capacity) and returns false; if some
// limit group's budget is already exhausted it consumes nothing and returns true.
// A budget of -1 means "no limit", so it never blocks and is never decremented.
// It is decoupled from the expensive prepareReadyJob work so only schedulable
// jobs incur that. A job's limit groups come from its LimitGroups (fixed), so they
// are unaffected by any requirement change prepareReadyJob later makes to a
// schedulable job.
func (g *racCycleGroup) limitBlocked() bool {
	for _, budget := range g.budgets {
		if *budget == 0 {
			return true
		}
	}

	for _, budget := range g.budgets {
		if *budget > 0 {
			*budget--
		}
	}

	return false
}

// racBlockedJobs is a ready-added callback's state for the limit-blocked ready
// jobs of one cycle: the learned-requirement cache's change stamps from before
// and after the cycle refreshed the blocked ReqGroups (see newRACBlockedJobs),
// the cycle's learned values by ReqGroup, the ReqGroups whose blocked jobs it
// compared, and the keys of the jobs whose reserve group must change.
type racBlockedJobs struct {
	stamp     uint32 // after the refresh: a job with this stamp is current
	markStamp uint32 // before the refresh: what a job found current gets
	recs      map[string]*scheduler.Requirements
	reqGroups map[string]bool
	regroup   []string
}

// remove removes a job with no dependents from the queue, recording it in the
// pass if that worked.
func (p *deletePass) remove(ctx context.Context, q *queue.Queue, job *Job, jobkey string) {
	// mark the job deleted BEFORE removing it, so the queue change callback
	// (which reads each removed job's own State to decide complete vs deleted,
	// see emitChangeCallbackTransition) observes JobStateDeleted and broadcasts
	// a deleted update for this genuinely-removed incomplete job. Capture the
	// previous state so we can revert if the removal fails and the job remains
	// in the queue (otherwise it would be left visibly Deleted).
	job.Lock()
	prevState := job.State
	job.State = JobStateDeleted
	// capture the mutable fields we need after the lock is released, so
	// they are not read unsynchronised (they can be modified by web modify
	// paths). schedulerGroup is the field getSchedulerGroup() reads under
	// its own lock; capture it directly here to avoid re-locking.
	repGroup := job.RepGroup
	cmd := job.loggableCmd()
	schedGroup := job.schedulerGroup
	job.Unlock()

	if err := q.Remove(ctx, jobkey); err != nil {
		// removal failed, so the job is still in the queue; revert its state
		// so it is not left visibly Deleted.
		job.Lock()
		job.State = prevState
		job.Unlock()

		return
	}

	p.toDelete = append(p.toDelete, jobkey)
	p.schedGroups[schedGroup]++
	p.repGroups = append(p.repGroups, repGroup)

	clog.Debug(ctx, "removed job", "key", jobkey, "cmd", cmd)
}

// Server represents the server side of the socket that clients Connect() to.
type Server struct {
	token     []byte
	uploadDir string
	sock      mangos.Socket
	// tlsConfig is the keypair and CA pool prepareListener loaded during Serve,
	// used by the port bind publication does when recovery ends (spec E1).
	tlsConfig *tls.Config
	// serving is closed once the server has published its externally observable
	// surface, and also by beginShutdown so a caller never waits forever on a
	// server that is being stopped (spec E2). servingOnce guards that double
	// close.
	serving     chan struct{}
	servingOnce sync.Once
	// stopping is closed by beginShutdown, so a wait that should not hold up
	// shutdown can end when it starts.
	stopping chan struct{}
	// startupStatus writes the startup-phase sidecar that is the only operator
	// channel while the manager is not yet reachable (spec E4).
	startupStatus *startupStatusReporter
	ch            codec.Handle
	// rcValue holds the runner command string compatible with fmt.Sprintf(...,
	// schedulerGroup, deployment, serverAddr, reserveTimeout, maxMinsAllowed).
	// It is atomic, not under racmutex, because the queue's ready hook reads it
	// under the queue's lock, and waitThenRecheckRAC holds racmutex while it
	// calls the queue. Unset reads as "".
	rcValue atomic.Pointer[string]

	ServerInfo         *ServerInfo
	ServerVersions     *ServerVersions
	db                 store
	done               chan error
	stopSigHandling    chan bool
	stopClientHandling chan bool
	// lostCleanupTokens bounds concurrent lost-job cleanups; see maxConcurrentLostCleanups.
	lostCleanupTokens  chan struct{}
	clientHandlingDone chan struct{}
	wg                 *waitgroup.WaitGroup
	// bgWG tracks only the background goroutines (prior-state recovery, the
	// one-time complete-counter backfill and waitStatsReporter), separately
	// from wg, so shutdown can wait for just them early - before scheduler
	// cleanup, DB close and queue destroy - rather than at the final wg.Wait.
	// bgCancel cancels the context those goroutines observe, so shutdown can
	// tell them to abort promptly and quietly instead of racing the teardown.
	bgWG     *waitgroup.WaitGroup
	bgCancel context.CancelFunc
	q        *queue.Queue
	rpl      *rgToKeys
	// depGroups holds, per dep group with at least one live member job, the keys
	// of those members, so a dep-group dependency resolves to one opaque
	// depgroup:G key instead of one key per member job.
	depGroups *depGroupMembers
	// bringBacks orders an archive's dropping of a job's memberships and rep
	// group lookup against an add bringing it back (see bringback.go).
	bringBacks                bringBacks
	limiter                   *limiter.Limiter
	scheduler                 *scheduler.Scheduler
	previouslyScheduledGroups map[string]*sgroup
	httpServer                *http.Server
	pprofServer               *http.Server
	statusCaster              *caster
	badServerCaster           *caster
	schedCaster               *caster
	racCheckTimer             *time.Timer
	statusWSDetailsHook       func()
	// statusWSUpgradedHook, if non-nil, is called by the status websocket
	// handler just after it has opened the socket, so a test can make the rest
	// of the handler late, as a loaded machine can. nil in production.
	statusWSUpgradedHook func()
	// recoveryPauseHook, if non-nil, is called by the background prior-state
	// recovery just before it re-enqueues the prior jobs, so a test can block
	// recovery and observe the recovering window - including the "still
	// recovering" heartbeat, whose window the hook sits inside (modelled on
	// statusWSDetailsHook). nil in production.
	recoveryPauseHook   func()
	pauseRequests       int
	wsconns             map[string]*websocket.Conn
	wsWriteMutexes      map[string]*wsConnWriter // write mutex per websocket connection
	wsHandlerWG         sync.WaitGroup
	clientSubscriptions map[string]*serverSubscription
	backupStreams       backupStreams
	badServers          map[string]*cloud.Server
	schedIssues         map[string]*schedulerIssue
	scheduleRetries     map[string]bool // groups with a retry loop running; true if wanted again
	racmutex            sync.RWMutex    // to protect the readyaddedcallback
	bsmutex             sync.RWMutex
	simutex             sync.RWMutex
	krmutex             sync.RWMutex
	ssmutex             sync.RWMutex // up, drain, blocking, Mode, shutdown's q-nil, recovering state
	psgmutex            sync.RWMutex // to protect previouslyScheduledGroups
	srmutex             sync.Mutex   // to protect scheduleRetries
	csmutex             sync.RWMutex // to protect clientSubscriptions and subsClosed
	// lgmutex is held across reading stored limit groups back from the
	// database and giving them to the limiter (see applyStoredLimitGroups).
	// Under it only the store's read lock and the limiter's own lock are
	// taken, and nothing holding either takes it.
	lgmutex sync.Mutex
	// modifyMutex is held by each modification from collecting its jobs to
	// persisting and preparing them. A modify that changes a job's key while
	// another is between those steps leaves the other's new->old key mapping
	// naming a key its own lookup does not hold, so that job is changed in
	// memory but never persisted. It is held before any other lock a modify
	// holds, and nothing holding it waits on another modify.
	modifyMutex sync.Mutex
	sync.Mutex
	wsmutex  sync.RWMutex
	up       bool
	drain    bool
	blocking bool
	// recovering, recoveryTotal and recoveryRestored track background prior-state
	// recovery (spec B1); all guarded by ssmutex.
	recovering       bool
	recoveryTotal    int
	recoveryRestored int
	// readersStarted records whether publication got as far as starting the RPC
	// readers, so shutdown inside the startup window does not wait
	// ServerShutdownWaitTime for a clientHandlingDone that nothing will ever
	// close (spec E3). Guarded by ssmutex.
	readersStarted bool
	// boundPorts are the ports publication actually bound, the only ones
	// shutdown waits to see closed. Guarded by ssmutex.
	boundPorts []string
	// portReservations hold the manager's ports from Serve until publication
	// binds them, so a client redialling the manager cannot self-connect on
	// them in the meantime (see port_reservation.go).
	portReservations *serverPortReservations
	racChecking      bool
	killRunners      bool
	// deletesStopped is set, under krmutex, once shutdown is about to close
	// the database, after which deleteJobIfRequested starts no more deletes.
	deletesStopped bool
	// deletesWG counts deleteJobIfRequested's goroutines (as well as s.wg), so
	// shutdown can let them finish before it closes the database they write to.
	deletesWG     sync.WaitGroup
	subsClosed    bool        // shutdown swept the subscriptions; see storeClientSubscription
	subSweepTimer *time.Timer // runs sweepIdleClientSubscriptions; guarded by csmutex

	// lastRunToken is the last runToken this manager minted; only mintRunToken touches it.
	lastRunToken atomic.Uint64

	// racScanWork is INERT observability for the reliable4 rac-scan-bound
	// invariant (issue #1). buildSchedulerGroups resets it to 0 at the start of
	// each cycle, and prepareReadyJob and refreshSkippedReadyJob (the EXPENSIVE
	// per-job paths) increment it once per call. When a runner command is
	// configured (rc != "", the production case the backlog-rescan reproducer
	// drives), buildSchedulerGroups runs prepareReadyJob only for the jobs its
	// priority/limit-group selection deems schedulable this cycle (the cheap
	// pre-pass does not count), and refreshSkippedReadyJob only for the
	// limit-blocked jobs whose ReqGroup has learned other values since they were
	// prepared, so the counter stays bounded by the schedulable count (~limit),
	// not by the ready backlog size, on every cycle that sees no learned change,
	// and grows by each stale job once on a cycle that does. The rc == "" path
	// (a manager with no scheduler command) schedules nothing but still
	// refreshes every ready job's requirements, calling
	// prepareReadyJob once per ready job, so there racScanWork equals the backlog
	// and the bound does not apply. It affects no scheduling behaviour: nothing
	// reads it except that test.
	racScanWork atomic.Int64

	// racRegrouped is INERT observability: the running total of ready items the
	// ready-added callback's bulk regroup moved to a new reserve group (see
	// regroupSkippedReadyJobs). Nothing but tests reads it.
	racRegrouped atomic.Int64

	// racBlockedReqGroups is every ReqGroup a ready-added callback has compared
	// a limit-blocked job of; see newRACBlockedJobs. racBlockedMu guards it.
	racBlockedReqGroups map[string]bool
	racBlockedMu        sync.Mutex

	// racGroupIDs is the last racID ensureGroup gave a group.
	racGroupIDs atomic.Uint64

	// timings holds this server's resolved timing parameters. The fixed ones
	// are set once in Serve() and then only read; the three below
	// (itemTTR, which is read each time a job is queued, and the two
	// lost-job-check durations) can be adjusted at runtime and so are copied
	// out into dedicated fields guarded by timingMu.
	timings               ServerTimings
	timingMu              sync.RWMutex
	itemTTR               time.Duration
	lostJobCheckTimeout   time.Duration
	lostJobCheckRetryTime time.Duration

	// confirmDeadLimiter is a counting semaphore (buffered to
	// timings.ConfirmDeadConcurrency) that bounds how many HOSTS are being
	// confirm-dead ssh-checked at once. The confirm-dead coordinator groups a
	// host's lost-job pid checks onto one connection and holds one slot here per
	// host it is checking, so a mass false-lost event (a whole node's jobs going
	// lost together) cannot spawn an unbounded ssh storm. It is a per-Server field
	// (not a package global) so independent servers, and tests, can size it
	// differently.
	confirmDeadLimiter chan struct{}

	// confirmDead groups lost jobs' confirm-dead ssh checks by host so all of a
	// dead host's pid checks share one ssh connection (see confirmdead.go).
	confirmDead *confirmDeadCoordinator

	// runnerHolds indexes the runs wr runners hold in the run sub-queue, so a
	// job whose runner has moved on to another can be released (see
	// moved_on_runner.go).
	runnerHolds *runnerHolds

	// warns rate-limits the warnings that can fire for every reservation or
	// request, such as when commits are slow (see warn_aggregator.go).
	warns *warnAggregator

	// waitStats is how long adds and reservations waited on the store,
	// summarised to the log by waitStatsReporter (see store_stats.go).
	waitStats serverWaitStats
}

// ensureGroup returns groups[snapshot.group], creating it (seeded with the
// snapshot's requirements, and given a new racID) on first use. The scheduler
// group string encodes the requirements, so every job mapping to the same group
// carries the same requirements, and it does not matter whether a counted or a
// skipped job creates the group first.
func (s *Server) ensureGroup(groups map[string]*sgroup, snapshot schedulerGroupSnapshot) *sgroup {
	group, set := groups[snapshot.group]
	if !set {
		group = &sgroup{
			name:  snapshot.group,
			req:   snapshot.requirements.Clone(),
			racID: s.racGroupIDs.Add(1),
		}
		groups[snapshot.group] = group
	}

	return group
}

// itemTTRDuration returns the current (runtime-adjustable) time-to-release given
// to newly queued items.
func (s *Server) itemTTRDuration() time.Duration {
	s.timingMu.RLock()
	defer s.timingMu.RUnlock()

	return s.itemTTR
}

// SetItemTTR sets the time-to-release given to subsequently queued items. Safe
// to call while the server is running.
func (s *Server) SetItemTTR(d time.Duration) {
	s.timingMu.Lock()
	s.itemTTR = d
	s.timingMu.Unlock()
}

// lostJobCheckDurations returns the current (runtime-adjustable) lost-job-check
// timeout and retry time.
func (s *Server) lostJobCheckDurations() (timeout, retry time.Duration) {
	s.timingMu.RLock()
	defer s.timingMu.RUnlock()

	return s.lostJobCheckTimeout, s.lostJobCheckRetryTime
}

// SetLostJobCheckTimeout sets how long the server gives a lost job's host to
// respond when confirming the job is really dead. Safe to call while the server
// is running.
func (s *Server) SetLostJobCheckTimeout(d time.Duration) {
	s.timingMu.Lock()
	s.lostJobCheckTimeout = d
	s.timingMu.Unlock()
}

// SetLostJobCheckRetryTime sets how long the server waits before re-checking a
// lost job that could not be confirmed dead. Safe to call while the server is
// running.
func (s *Server) SetLostJobCheckRetryTime(d time.Duration) {
	s.timingMu.Lock()
	s.lostJobCheckRetryTime = d
	s.timingMu.Unlock()
}

func (s *Server) queueIfPresent() *queue.Queue {
	s.ssmutex.RLock()
	defer s.ssmutex.RUnlock()

	return s.q
}

// isRecovering reports whether the background prior-state recovery goroutine is
// still running (spec B1).
func (s *Server) isRecovering() bool {
	s.ssmutex.RLock()
	defer s.ssmutex.RUnlock()

	return s.recovering
}

// recoveryProgress returns how many prior jobs have been restored so far and the
// total to restore, for observing recovery progress (spec B1). Because recovery
// enqueues in a single batch, restored is all-or-nothing: it reads 0 until the
// batch completes, then jumps straight to total (it never climbs job by job).
func (s *Server) recoveryProgress() (restored, total int) {
	s.ssmutex.RLock()
	defer s.ssmutex.RUnlock()

	return s.recoveryRestored, s.recoveryTotal
}

// setRecovering marks the server as recovering, records the total number of
// prior jobs to restore and resets the restored count to 0 (spec B1).
func (s *Server) setRecovering(total int) {
	s.ssmutex.Lock()
	defer s.ssmutex.Unlock()

	s.recovering = true
	s.recoveryTotal = total
	s.recoveryRestored = 0
}

// setRecoveryTotal records the real total number of prior jobs to restore once
// the cheap live-job scan has completed, without touching the recovering
// flag or the restored count. This lets Serve mark recovering=true before it
// starts accepting client RPCs (so the recovery window is closed with no false
// losses, spec B2) while the true total is filled in later, before the
// background recovery goroutine (and thus recoveryPauseHook) runs (spec B1).
func (s *Server) setRecoveryTotal(total int) {
	s.ssmutex.Lock()
	defer s.ssmutex.Unlock()

	s.recoveryTotal = total
}

// noteRecovered adds n to the count of prior jobs restored so far (spec B1).
// In practice it is called once, with the full total, after the single-batch
// enqueue completes, so the restored count goes from 0 straight to the total in
// one step rather than climbing incrementally. The additive shape is kept so
// the accounting stays correct should recovery ever move to multiple batches.
func (s *Server) noteRecovered(n int) {
	s.ssmutex.Lock()
	defer s.ssmutex.Unlock()

	s.recoveryRestored += n
}

// finishRecovering marks background prior-state recovery as complete (spec B1).
func (s *Server) finishRecovering() {
	s.ssmutex.Lock()
	defer s.ssmutex.Unlock()

	s.recovering = false
}

// racIdle reports whether no ready-added callback is running or queued to run
// (recall and its break included). Poll it rather than checking it once: an
// operation can queue a callback at any time.
func (s *Server) racIdle() bool {
	return !s.q.ReadyAddedCallbackRunning()
}

func (s *Server) triggerReadyAddedCallback(ctx context.Context) {
	s.q.TriggerReadyAddedCallback(ctx)
}

// jobsNotAlreadyQueued returns the input jobs that are not already in the
// queue, and counts those that are as duplicates. A queued job is a duplicate
// whatever ignoreComplete says: ignoreComplete false only asks for jobs that
// COMPLETED to be run again. Keeping it out of the add means its stored record
// is left alone, so an add never writes a fresh copy of a job over the live
// record of one that is, say, running, which a manager that crashed would
// recover as never started and run a second time.
//
// The one queued job that is not a duplicate, when ignoreComplete is false, is a
// complete one a dependency re-run put back in the queue and that has not been
// handed out again (see queuedCompleteRerunnable): replaceLiveRerunItems re-runs
// it.
//
// With ignoreComplete false it also returns the duplicates that were added under
// a RepGroup other than their queued job's, for recordQueuedRepGroups. A
// duplicate under its queued job's own RepGroup already has that lookup, so a
// client re-adding the same jobs over and over causes no database write.
func (s *Server) jobsNotAlreadyQueued(inputJobs []*Job, ignoreComplete bool) (
	notQueued []*Job, queuedDups int, newRepGroup []*Job,
) {
	notQueued = make([]*Job, 0, len(inputJobs))

	for _, job := range inputJobs {
		item, err := s.q.Get(job.Key())
		if err != nil || (!ignoreComplete && queuedCompleteRerunnable(item)) {
			notQueued = append(notQueued, job)

			continue
		}

		queuedDups++

		if !ignoreComplete && repGroupDiffersFromQueued(job, item) {
			newRepGroup = append(newRepGroup, job)
		}
	}

	return notQueued, queuedDups, newRepGroup
}

// repGroupDiffersFromQueued says whether job's RepGroup is not that of the job
// item holds.
func repGroupDiffersFromQueued(job *Job, item *queue.Item) bool {
	queued, ok := item.Data().(*Job)
	if !ok {
		return true
	}

	queued.RLock()
	queuedRepGroup := queued.RepGroup
	queued.RUnlock()

	job.RLock()
	defer job.RUnlock()

	return job.RepGroup != queuedRepGroup
}

// queuedCompleteRerunnable says whether item holds a complete job that an add
// with ignoreComplete false should re-run: one a dependency re-run put back in
// the queue from history, which is waiting there and has not been
// handed out again. A complete job still in the run sub-queue is one whose
// archive is under way or failed; it has a runner, so it is not re-run.
func queuedCompleteRerunnable(item *queue.Item) bool {
	if item.State() == queue.ItemStateRun {
		return false
	}

	job, ok := item.Data().(*Job)
	if !ok {
		return false
	}

	job.RLock()
	defer job.RUnlock()

	return job.State == JobStateComplete && !job.archivePendingLocked()
}

// getJobsRecent returns archived jobs that finished within period of now,
// across all rep groups, after applying the shared limit/std/env filtering.
func (s *Server) getJobsRecent(ctx context.Context, period time.Duration,
	limit int, getStd, getEnv bool) (jobs []*Job, srerr string, qerr string) {
	cutoff := time.Now().Add(-period)

	jobs, err := s.db.retrieveCompleteJobsRecent(cutoff)
	if err != nil {
		return nil, ErrDBError, err.Error()
	}

	jobs = s.limitJobs(ctx, jobs, limitJobsOptions{Limit: limit, GetStd: getStd, GetEnv: getEnv})

	return jobs, "", ""
}

// registerDepGroupMembers records each job as a live member of its DepGroups,
// releasing nothing: it only adds, so no group can empty. It is recovery's bulk
// rebuild and the add path's first pass. Call it before resolving any dependency
// against this state.
//
// It also indexes each job by its command key, so that a command dependency
// finds it whatever mounts or container image it has.
func (s *Server) registerDepGroupMembers(jobs []*Job) {
	for _, job := range jobs {
		key := job.Key()

		s.depGroups.variants.record(key, job.commandKey(key))

		if len(job.DepGroups) == 0 {
			continue
		}

		s.depGroups.add(job.DepGroups, key)
	}
}

// releaseDepGroupMembership drops jobKey from every group it is a member of and
// satisfies the queue dependency key of every group thereby emptied, and drops
// it from the command key index. Must not be called while holding the queue
// mutex.
func (s *Server) releaseDepGroupMembership(ctx context.Context, jobKey string) {
	s.depGroups.variants.forget(jobKey)
	s.satisfyEmptiedDepGroups(ctx, s.depGroups.remove(jobKey))
}

// replaceDepGroupMembership makes newGroups jobKey's membership and satisfies the
// queue dependency key of every group thereby emptied. On the add path it is the
// second of two passes, after registerDepGroupMembers has recorded the whole
// batch's groups, so it only ever applies drops there. Must not be called while
// holding the queue mutex.
func (s *Server) replaceDepGroupMembership(ctx context.Context, jobKey string, newGroups []string) {
	s.satisfyEmptiedDepGroups(ctx, s.depGroups.replace(jobKey, newGroups))
}

// rekeyDepGroupMembership is replaceDepGroupMembership across a key change, for
// the modify path: newKey takes newGroups before oldKey's membership is dropped,
// so a group both keys belong to is never seen as empty and its waiters are not
// released early. Must not be called while holding the queue mutex.
func (s *Server) rekeyDepGroupMembership(ctx context.Context, oldKey, newKey string, newGroups []string) {
	s.satisfyEmptiedDepGroups(ctx, s.depGroups.rekey(oldKey, newKey, newGroups))
}

// rekeyDepGroupMembershipForModifiedJobs makes each modified job's declared
// DepGroups its membership under its (possibly new) key, dropping the membership
// held under the old key paired with it in oldKeys, which must be index-parallel
// with jobs.
//
// Dropping the old key is not optional: nothing else does it, so a key-changing
// modification would otherwise leave a phantom member keeping the group
// non-empty and wedging its waiters forever.
func (s *Server) rekeyDepGroupMembershipForModifiedJobs(ctx context.Context, oldKeys []string, jobs []*Job) {
	for i, job := range jobs {
		// the modification wrote DepGroups under the job's own lock, and another
		// request could be modifying the same job now, so read it under the lock
		// and release before rekeying: satisfying an emptied group takes the queue
		// mutex, which is above the job lock in the lock order.
		job.RLock()
		newKey, depGroups := job.Key(), job.DepGroups
		commandKey := job.commandKey(newKey)
		job.RUnlock()

		s.depGroups.variants.rekey(oldKeys[i], newKey, commandKey)
		s.rekeyDepGroupMembership(ctx, oldKeys[i], newKey, depGroups)
	}
}

// satisfyEmptiedDepGroups resolves the queue dependency key of each of these dep
// groups, which have no live member left, so that anything waiting only on one of
// them becomes ready. It takes the queue mutex, so no membership shard lock may
// be held here.
func (s *Server) satisfyEmptiedDepGroups(ctx context.Context, emptied []string) {
	for _, depGroup := range emptied {
		if err := s.q.SatisfyDependency(ctx, depGroupDependencyKey(depGroup)); err != nil {
			// the only error is a closed queue, ie. we are shutting down, so the
			// waiters will be resolved afresh by the next server's recovery.
			clog.Debug(ctx, "could not satisfy an emptied dep group's waiters",
				"depGroup", depGroup, "err", err)
		}
	}
}

// startPriorStateRecovery marks the server recovering, reads the prior
// incomplete jobs (a cheap live-job scan), fills in that total, and launches
// a background goroutine that re-enqueues them and then publishes the server's
// externally observable surface, so Serve returns while recovery is still
// running (spec E1). The goroutine calls recoveryPauseHook (if set) just before
// the re-enqueue so a test can block and observe the startup window, updates
// progress via noteRecovered, and calls finishRecovering when done. Recovery
// keeps the single-batch enqueue (recoverPriorJobs -> enqueueItems).
//
// setRecovering must come first, before the decode: it resets recoveryTotal and
// recoveryRestored, whereas setRecoveryTotal deliberately does not touch the
// flag, so calling setRecovering afterwards would zero the total just filled in.
//
// ctx is the background-startup context shutdown cancels; serveCtx is Serve's
// own, which shutdown never cancels, and is what publication hands the web
// interface and the RPC readers - stopBackgroundStartupTasks cancels ctx at the
// top of shutdown, long before the readers are meant to stop.
func (s *Server) startPriorStateRecovery(ctx, serveCtx context.Context, config ServerConfig, db store) error {
	s.setRecovering(0)

	s.startupStatus.report(internal.DBStartupDecodeState, startupDecodeDetail, 0)

	priorJobs, err := s.decodePriorJobs(serveCtx, db)
	if err != nil {
		return err
	}

	// the per-group live-member state has to exist before any dependency is
	// resolved against it, or a group whose members are all still live would
	// resolve as satisfied and its waiters would run in the wrong order.
	s.buildDepGroupState(serveCtx, priorJobs)

	s.setRecoveryTotal(len(priorJobs))

	// written here, as the last synchronous statement, rather than inside
	// recoverInBackground: written there it would usually land before Serve
	// returns and occasionally not, which is a manufactured flake for anything
	// reading the sidecar as soon as Serve has returned (spec E4).
	s.startupStatus.report(internal.DBStartupRecoveryState, startupRecoveryDetail(0), len(priorJobs))

	wgk := s.bgWG.Add(1)

	go s.recoverInBackground(ctx, serveCtx, config, wgk, priorJobs)

	return nil
}

// startupRecoveryDetail describes the recovery phase by how long it has been
// going, since its restored count is all-or-nothing and would read 0 for the
// whole window.
func startupRecoveryDetail(elapsed time.Duration) string {
	return startupRecoveryDetailPrefix + elapsed.Round(time.Millisecond).String() + startupRecoveryDetailSuffix
}

// decodePriorJobs reads the prior incomplete jobs from the store, timing
// the phase. The elapsed field is at warn, not info, so it appears at the
// default log level and an operator sizing this startup window can see where the
// time went (spec E9).
func (s *Server) decodePriorJobs(ctx context.Context, db store) ([]*Job, error) {
	if priorJobsDecodeHookForTest != nil {
		if err := priorJobsDecodeHookForTest(); err != nil {
			return nil, err
		}
	}

	started := time.Now()

	priorJobs, rsr, err := db.recoverIncompleteJobs()
	if err != nil {
		return nil, err
	}

	clog.Warn(ctx, "recovering: decoded live jobs", "jobs", len(priorJobs), "runStates", rsr.applied,
		"elapsed", time.Since(started).Round(time.Millisecond))

	return priorJobs, nil
}

// buildDepGroupState registers the prior jobs' dep-group memberships, timing the
// phase (spec E9).
func (s *Server) buildDepGroupState(ctx context.Context, priorJobs []*Job) {
	s.startupStatus.report(internal.DBStartupDepGroupState, startupDepGroupDetail, len(priorJobs))

	started := time.Now()

	s.registerDepGroupMembers(priorJobs)

	clog.Warn(ctx, "recovering: built dependency-group state", "memberships", s.depGroups.memberships(),
		"elapsed", time.Since(started).Round(time.Millisecond))
}

// Serving returns a channel that is closed once the server has published its
// externally observable surface: the web interface is up, the token file is
// written and the RPC listener is bound and being read (spec E2). Serve returns
// before any of that, while prior-state recovery is still running, so a caller
// that then talks to the server must wait on this first.
//
// It is also closed by shutdown, so a caller never waits forever on a server
// that is being stopped; a receive on it therefore means "reachable, or never
// going to be", not "reachable".
func (s *Server) Serving() <-chan struct{} {
	return s.serving
}

// closeServing closes the serving channel, at most once: publication and
// shutdown can both reach it.
func (s *Server) closeServing() {
	s.servingOnce.Do(func() { close(s.serving) })
}

// noteReadersStarted records that publication started the RPC readers, so
// shutdown knows clientHandlingDone will actually be closed (spec E3).
func (s *Server) noteReadersStarted() {
	s.ssmutex.Lock()
	defer s.ssmutex.Unlock()

	s.readersStarted = true
}

// noteBound records that publication bound port, so shutdown waits for it to
// close.
func (s *Server) noteBound(port string) {
	s.ssmutex.Lock()
	defer s.ssmutex.Unlock()

	s.boundPorts = append(s.boundPorts, port)
}

// portsBound returns the ports publication bound.
func (s *Server) portsBound() []string {
	s.ssmutex.RLock()
	defer s.ssmutex.RUnlock()

	return slices.Clone(s.boundPorts)
}

// clientHandlingStarted reports whether publication got as far as starting the
// RPC readers.
func (s *Server) clientHandlingStarted() bool {
	s.ssmutex.RLock()
	defer s.ssmutex.RUnlock()

	return s.readersStarted
}

// publishServingSurface makes the server externally observable, in the order
// spec E1 lays out: the web interface (which also starts the casters and
// registers the scheduler callbacks), the token file, the RPC port bind, the RPC
// readers, and finally close(s.serving).
//
// It is the last plain statement of recoverInBackground rather than a defer:
// recoverInBackground's LogPanic defer exits the process, and a publication
// defer registered after it would publish a listener microseconds before that
// exit. The cost of a tail statement is that publication happens before
// finishRecovering (a defer), leaving a sub-millisecond window with the listener
// up while isRecovering() is still true. That order is deliberate: it means
// isRecovering() == false implies a bound listener, which is what keeps
// waitUntilRecovered-gated tests race-free, and any request that does land in
// the window gets the retryable ErrRecovering.
//
// bgCtx is the background-startup context: recoverPriorJobsAndNote returns early
// when shutdown cancels it, so this tail IS reached while the socket is being
// torn down, and publishing then would race the teardown.
//
// An invisible manager holding the database lock is worse than a dead one, so a
// token write failure, or a port bind still failing after the retry budget,
// exits the process through publishexit.Exit. Publication returns immediately after
// that call: with the real os.Exit the difference is unobservable, but a test
// double returns, and none of the steps after the bind may run against an
// unbound socket.
func (s *Server) publishServingSurface(bgCtx, ctx context.Context, config ServerConfig) {
	if err := bgCtx.Err(); err != nil {
		clog.Debug(ctx, "not publishing the serving surface during shutdown", "err", err)

		return
	}

	s.startWebInterface(ctx, config)

	if !s.persistTokenAndListen(ctx, config) {
		return
	}

	wgk := s.wg.Add(1)

	go s.serveClients(ctx, s.sock, s.wg, wgk, s.stopClientHandling, s.clientHandlingDone)

	s.noteReadersStarted()

	// the sidecar's job is done: from here the manager answers for itself.
	s.startupStatus.remove()

	s.closeServing()
}

// persistTokenAndListen writes the token file and binds the RPC listener,
// reporting whether both succeeded. On failure it exits the process through
// publishexit.Exit: an invisible manager holding the database lock is worse than a
// dead one. The token write is not retried, because unlike the bind its failure
// is not port contention.
func (s *Server) persistTokenAndListen(ctx context.Context, config ServerConfig) bool {
	if err := persistToken(config.TokenFile, s.token); err != nil {
		clog.Error(ctx, "could not write the token file, so exiting", "path", config.TokenFile, "err", err)
		publishexit.Exit(1)

		return false
	}

	if err := s.listenWithRetries(ctx, config.Port); err != nil {
		clog.Error(ctx, "could not listen on the manager port, so exiting", "port", config.Port, "err", err)
		publishexit.Exit(1)

		return false
	}

	s.noteBound(config.Port)
	s.portReservations.rpcHandedOver()

	return true
}

// startWebInterface starts the web interface and blocks until it reports itself
// ready, which is also when s.httpServer, the casters and the scheduler
// callbacks are in place.
//
// Its waitgroup key is registered here, immediately before its go, rather than
// in Serve: a key issued in Serve would be outstanding on every run where
// publication does not happen (a shutdown inside the startup window, or the
// publishexit.Exit path), and shutdown's s.wg.Wait would then never return.
func (s *Server) startWebInterface(ctx context.Context, config ServerConfig) {
	ready := make(chan bool)
	wgk := s.wg.Add(1)

	go s.serveWebInterface(ctx, config, "0.0.0.0:"+config.WebPort,
		config.CertFile, config.KeyFile, s.wg, wgk, ready)

	<-ready
}

// listenWithRetries binds the command socket to port, retrying every
// serverBindRetryInterval for up to the server's BindRetryBudget before giving
// up.
//
// Serve reserved the port, so no self-connect can have left it in TIME_WAIT;
// what this waits out is a listener that bound beside the reservation.
//
// The retry is not belt and braces: the bind used to happen in Serve, where an
// in-use port came back as a Serve error the caller could retry, and it now
// happens in the recovery goroutine where nothing can. The committed suite
// really does re-bind ports a just-stopped server has not finished releasing
// (TestReliable4RecoveryDependencyState serves again on the ports of the server
// it has just stopped), so without this a whole go test binary would be taken
// down by publishexit.Exit.
func (s *Server) listenWithRetries(ctx context.Context, port string) error {
	err := listenTLS(s.sock, s.tlsConfig, port)
	if err == nil {
		return nil
	}

	clog.Warn(ctx, "could not listen on the manager port yet, retrying", "port", port, "err", err)

	limit := time.After(s.timings.BindRetryBudget)
	ticker := time.NewTicker(serverBindRetryInterval)

	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			if err = listenTLS(s.sock, s.tlsConfig, port); err == nil {
				return nil
			}
		case <-limit:
			return err
		}
	}
}

// recoverInBackground is the body of the background prior-state recovery
// goroutine launched by startPriorStateRecovery (spec B1). It re-enqueues the
// prior jobs in a single batch, records the result via noteRecovered, and marks
// recovery finished on return.
//
// Because the enqueue is a single batch, progress is all-or-nothing: the
// restored count set by noteRecovered goes from 0 straight to the total in one
// step once the batch has been enqueued (it is never incremented job by job).
//
// It is registered on s.bgWG (not s.wg) and observes ctx (s.bgCtx), so shutdown
// can cancel and await it early, before scheduler cleanup, DB close and queue
// destroy. On cancellation it returns quietly (finishRecovering still runs, so
// the recovering flag is cleared) without calling scheduler.Recover, enqueuing,
// or logging the shutdown as a failure.
//
// Publication is its last plain statement, and hangs off recovery ENDING rather
// than succeeding: recoverPriorJobsAndNote logs and returns on failure, so
// gating publication on success would leave a manager that is up, holds the
// database lock, and is invisible forever while wr manager start polls
// indefinitely. The correctness-critical half still fails loudly, because a
// decode or group-build error returns from startPriorStateRecovery and makes
// Serve error out.
func (s *Server) recoverInBackground(ctx, serveCtx context.Context, config ServerConfig,
	wgk string, priorJobs []*Job,
) {
	defer internal.LogPanic(ctx, "jobqueue prior-state recovery", true)
	defer s.bgWG.Done(wgk)
	// re-schedule ready work once recovery has finished. Defers run LIFO, so
	// finishRecovering (registered after this) runs first: by the time this
	// fires, isRecovering() is already false, so any jobs added during the
	// recovery window are now scheduled against capacity that accounts for the
	// recovered running jobs (spec B1: no overcommit during recovery).
	defer s.rescheduleReadyAfterRecovery(ctx)
	defer s.finishRecovering()

	s.recoverPriorJobsAndNote(ctx, config, priorJobs)

	s.publishServingSurface(ctx, serveCtx, config)
}

// recoverPriorJobsAndNote re-enqueues the prior jobs (in a single batch) and
// records the result via noteRecovered, logging the outcome. It first bails if
// shutdown has cancelled ctx (so we never touch the scheduler, DB or queue
// during teardown), and treats a cancellation surfaced by recoverPriorJobs as
// an expected quiet return rather than a failure.
//
// The milestones are logged at warn, not info, because the log handler the
// manager hands the server is warn-filtered unless --debug is given
// (cmd.setupManagerLogging), and on a default start an operator must be able to
// tell a recovering manager from one that has lost every job: production once
// spent 15+ minutes recovering 148,393 jobs with nothing in the log but client
// "server is recovering prior state" errors, which read as total job loss (spec
// B1, .docs/bugfixes/260825-1.md). This is the same reason the "pprof profiling
// endpoint enabled" notice is a warn.
func (s *Server) recoverPriorJobsAndNote(ctx context.Context, config ServerConfig, priorJobs []*Job) {
	if err := ctx.Err(); err != nil {
		clog.Debug(ctx, "prior-state recovery aborted during shutdown", "err", err)

		return
	}

	clog.Warn(ctx, "recovering prior state", "total", len(priorJobs))

	err := s.recoverPriorJobsWithHeartbeat(ctx, config, priorJobs)
	if err != nil && errors.Is(err, context.Canceled) {
		clog.Debug(ctx, "prior-state recovery aborted during shutdown", "err", err)

		return
	}

	if err != nil {
		clog.Error(ctx, "prior-state recovery failed", "err", err)

		return
	}

	s.noteRecovered(len(priorJobs))

	restored, total := s.recoveryProgress()
	clog.Warn(ctx, "recovering: prior state recovered", "restored", restored, "total", total)
}

// recoverPriorJobsWithHeartbeat re-enqueues the prior jobs while a heartbeat
// reports that recovery is still working, and stops that heartbeat before
// returning, so no "still recovering" line can ever follow recovery's outcome
// line.
//
// It also calls recoveryPauseHook (if set) inside the heartbeat's window, so a
// test can block here to exercise a long recovery; the hook is nil in
// production.
func (s *Server) recoverPriorJobsWithHeartbeat(ctx context.Context, config ServerConfig, priorJobs []*Job) error {
	stopHeartbeat := s.startRecoveryHeartbeat(ctx, len(priorJobs))
	defer stopHeartbeat()

	if s.recoveryPauseHook != nil {
		s.recoveryPauseHook()
	}

	return s.recoverPriorJobs(ctx, config, priorJobs)
}

// startRecoveryHeartbeat starts a goroutine that logs, every
// recoveryHeartbeatInterval, that prior-state recovery is still working, with
// how long it has been going. It reports elapsed time rather than a job count
// because the re-enqueue is a single batch (the restored count jumps 0 -> total
// in one step), so there is no per-job progress to report.
//
// The returned function stops the heartbeat and waits for the goroutine to
// exit, so the heartbeat can neither outlive recovery nor leak; the goroutine
// also observes ctx (s.bgCtx), so a shutdown during recovery ends it promptly.
func (s *Server) startRecoveryHeartbeat(ctx context.Context, total int) func() {
	stop := make(chan struct{})
	stopped := make(chan struct{})
	started := time.Now()

	go func() {
		defer close(stopped)
		defer internal.LogPanic(ctx, "jobqueue prior-state recovery heartbeat", false)

		ticker := time.NewTicker(recoveryHeartbeatInterval)
		defer ticker.Stop()

		for {
			select {
			case <-stop:
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
				s.reportStillRecovering(ctx, total, time.Since(started))
			}
		}
	}()

	return func() {
		close(stop)
		<-stopped
	}
}

// reportStillRecovering says, in the log and in the startup sidecar, that
// recovery has been going for elapsed. The sidecar rides this existing tick
// rather than a timer of its own, so an operator watching wr manager start sees
// the same heartbeat through the file (spec E4).
func (s *Server) reportStillRecovering(ctx context.Context, total int, elapsed time.Duration) {
	clog.Warn(ctx, "recovering: still recovering prior state", "total", total,
		"elapsed", elapsed.Round(time.Millisecond))

	s.startupStatus.refresh(startupRecoveryDetail(elapsed))
}

// rescheduleReadyAfterRecovery re-triggers the ready-added callback when the
// queue holds ready jobs, so any jobs added during the recovery window (whose
// dispatch was gated by isRecovering) are now scheduled. It only fires when
// there is ready work, mirroring waitThenRecheckRAC, so recovery never provokes
// a spurious callback invocation. Must be called after finishRecovering.
func (s *Server) rescheduleReadyAfterRecovery(ctx context.Context) {
	q := s.queueIfPresent()
	if q == nil {
		return
	}

	if q.Stats().Ready > 0 {
		s.triggerReadyAddedCallback(ctx)
	}
}

// stopBackgroundStartupTasks cancels and then waits for the background startup
// goroutines (prior-state recovery, the one-time complete-counter backfill and
// waitStatsReporter) registered on s.bgWG. It is called early in shutdown,
// before scheduler cleanup, DB close and queue destroy, so those goroutines
// finish (or abort on the cancellation) before the resources they use are torn
// down. bgCancel fires first and each goroutine checks for cancellation at safe
// points, so they return promptly; ServerShutdownWaitTime is only the threshold
// after which bgWG.Wait logs any still-outstanding tasks (the wait itself does
// not time out). It holds no server locks, so waiting cannot deadlock against
// the goroutines' own lock acquisitions (queue mutex, ssmutex, db locks).
func (s *Server) stopBackgroundStartupTasks() {
	if s.bgCancel != nil {
		s.bgCancel()
	}

	if s.bgWG != nil {
		s.bgWG.Wait(ServerShutdownWaitTime)
	}
}

// serveClientsReader is one RPC reader: it receives client requests from the
// command socket and handles each in its own goroutine until stopClientHandling
// is signalled.
func (s *Server) serveClientsReader(ctx context.Context, sock mangos.Socket, wg *waitgroup.WaitGroup,
	readers *sync.WaitGroup, stopClientHandling <-chan bool) {
	// log panics and die
	defer internal.LogPanic(ctx, "jobqueue serving", true)
	defer readers.Done()

	for {
		select {
		case <-stopClientHandling: // s.shutdown() closes this
			return
		default:
			// receive a clientRequest from a client
			m, ok := s.receiveClientMessage(ctx, sock)
			if !ok {
				continue
			}

			// parse the request, do the desired work and respond to the client
			wgk2 := wg.Add(1)
			go s.dispatchClientRequest(ctx, m, wg, wgk2)
		}
	}
}

// prepareReadyJob updates one ready job's requirements and, when rc is set, its
// scheduler group, returning the snapshot to be counted with ready=true. When rc
// is empty the job's requirements are still (re)computed (so scheduling and
// learning see up-to-date values) but its scheduler group and queue reserve group
// are left untouched, and it is not counted, so ready=false. (The queue's ready
// hook, prepareForReady, gives the item its reserve group as it enters ready; this
// function only moves it, via regroupJob, when rc is set and the group has changed,
// eg. because newer learned values changed the requirements.)
//
// The job is items' ith candidate, whose item it is looked up from.
func (s *Server) prepareReadyJob(ctx context.Context, items *racReadyItems, i int, rc string,
	reqGroupToReqs map[string]*scheduler.Requirements) (schedulerGroupSnapshot, bool) {
	// count one unit of EXPENSIVE per-job scheduling work (see Server.racScanWork):
	// with a runner command, buildSchedulerGroups runs this only for the jobs it
	// selects as schedulable this cycle.
	s.racScanWork.Add(1)

	job := items.candidates[i].job

	job.RLock()
	jobOverride := job.Override
	reqGroup := job.ReqGroup
	failureUpdateNeeded := failureMayUpdateJobRequirements(job)
	job.RUnlock()

	// depending on job.Override, get memory, disk and time recommendations,
	// which are rounded to get fewer larger groups
	recommendedReq := s.recommendedReqForGroup(reqGroup, reqGroupToReqs)

	if recommendedReq != nil || failureUpdateNeeded {
		recomputeIfStillReady(items.item(i), job, jobOverride, recommendedReq)
	}

	if rc == "" {
		return schedulerGroupSnapshot{}, false
	}

	snapshot, _ := regroupJob(ctx, items.q, job)

	return snapshot, true
}

// recomputeIfStillReady recomputes job's requirements, unless its item has
// left the ready sub-queue since the RAC's snapshot. A reserve may by then have
// taken the job at the size the ready hook gave it and reset it for its run,
// which clears the failure that size was raised for, so a recompute would put
// the reserved job back to the learned size: the runner could be handed that
// size, and the manager would record it as the run's. The item's state is read
// under the job's lock, which that reset also takes, and a reserve moves the
// item out of ready before its reset, so no reset can come between the check
// and the recompute. A job with no item (a nil item), which has left the queue,
// is recomputed as before, since no run of it is in progress.
//
// item is the job's queue item, looked up before the call: an item looked up
// earlier is checked just the same, as its state is read here. A nil item must
// have been looked up just before the call (see racReadyItems.item), as one
// looked up earlier may since have moved to the job's new key and been
// reserved.
func recomputeIfStillReady(item *queue.Item, job *Job, jobOverride uint8, rec *scheduler.Requirements) {
	job.Lock()
	defer job.Unlock()

	if item != nil && item.State() != queue.ItemStateReady {
		return
	}

	updateJobRequirementsForRetry(job, jobOverride, rec)
}

// queuedJobs returns the jobs of the queue items with the given keys, skipping
// keys with no item.
func (s *Server) queuedJobs(keys []string) []*Job {
	jobs := make([]*Job, 0, len(keys))

	for _, key := range keys {
		item, err := s.q.Get(key)
		if err != nil || item == nil {
			continue
		}

		if job, ok := item.Data().(*Job); ok {
			jobs = append(jobs, job)
		}
	}

	return jobs
}

// newRACBlockedJobs returns the state for one cycle's limit-blocked jobs, with
// recs as the cycle's learned values. It first refreshes the learned values of
// each ReqGroup that has had a limit-blocked job compared, so that a change
// since the last cycle shows in the stamp: nothing else might load a ReqGroup
// whose ready jobs are all blocked, and a job found current is not compared
// again until the stamp changes. A refresh loads only a ReqGroup whose values
// may have changed and whose refresh is due, as every RAC load.
//
// It reads the stamp both before and after the refresh. A load started
// elsewhere (refreshReqGroupRecsLater) can finish during the refresh, after the
// refresh found that ReqGroup's load in flight and kept its old values, and
// bump the stamp. A job compared with those old values must then not get the
// later stamp, or it would be skipped as current until the next change. So a
// job is skipped only if it has the later stamp, and is given the earlier one,
// which the next cycle does not skip if they differ.
func (s *Server) newRACBlockedJobs(recs map[string]*scheduler.Requirements) *racBlockedJobs {
	s.racBlockedMu.Lock()
	reqGroups := slices.Collect(maps.Keys(s.racBlockedReqGroups))
	s.racBlockedMu.Unlock()

	before := s.db.reqStatChanges()

	for _, reqGroup := range reqGroups {
		s.recommendedReqForGroup(reqGroup, recs)
	}

	return &racBlockedJobs{
		stamp: s.db.reqStatChanges(), markStamp: before,
		recs: recs, reqGroups: make(map[string]bool),
	}
}

// noteBlockedReqGroups adds the ReqGroups a cycle compared blocked jobs of to
// those newRACBlockedJobs refreshes. The set only grows, as the cache's entries
// do (production has about 130 ReqGroups): a ReqGroup whose blocked jobs were
// all found current is not seen again by later cycles, which skip its jobs
// without reading their ReqGroup, so it cannot be told apart from one that has
// none left.
func (s *Server) noteBlockedReqGroups(reqGroups map[string]bool) {
	if len(reqGroups) == 0 {
		return
	}

	s.racBlockedMu.Lock()
	defer s.racBlockedMu.Unlock()

	if s.racBlockedReqGroups == nil {
		s.racBlockedReqGroups = make(map[string]bool, len(reqGroups))
	}

	maps.Copy(s.racBlockedReqGroups, reqGroups)
}

// learnedChanged returns the cycle's learned values for job's ReqGroup, and
// whether they differ from those job was last prepared with. A job whose
// snapshot carries the cycle's stamp was found current since the last change to
// any ReqGroup's rounded learned values, so it is not looked at again: on a
// cycle when no ReqGroup's have changed that is the only cost per job.
// Otherwise its values are compared, without its lock held while the cycle's
// are looked up (which may load them), and if they are current it is given the
// cycle's earlier stamp (see newRACBlockedJobs), so each job is compared at most
// twice per change: the cycle after it, and once more if a load bumped the stamp
// during that cycle's refresh. A ReqGroup with none loaded (nil) has nothing new
// to apply.
func (s *Server) learnedChanged(b *racBlockedJobs, job *Job,
	snapshot schedulerGroupSnapshot) (*scheduler.Requirements, bool) {
	if snapshot.learnedStamp == b.stamp {
		return nil, false
	}

	job.RLock()
	reqGroup, learned := job.ReqGroup, job.preparedLearned
	job.RUnlock()

	b.reqGroups[reqGroup] = true

	rec := s.recommendedReqForGroup(reqGroup, b.recs)
	if rec != nil && learnedReqsOf(rec) != learned {
		return rec, true
	}

	job.markLearnedCurrent(learned, b.markStamp)

	return nil, false
}

// refreshSkippedReadyJob recomputes a limit-blocked ready job with its
// ReqGroup's newly learned values rec, as prepareReadyJob would, unless a
// reserve has taken it since the cycle's snapshot (recomputeIfStillReady), and
// returns its snapshot afterwards. It counts one unit of racScanWork.
func (s *Server) refreshSkippedReadyJob(q *queue.Queue, job *Job, rec *scheduler.Requirements) schedulerGroupSnapshot {
	s.racScanWork.Add(1)

	job.RLock()
	jobOverride := job.Override
	job.RUnlock()

	item, err := q.Get(job.Key())
	if err != nil {
		item = nil
	}

	recomputeIfStillReady(item, job, jobOverride, rec)

	return job.schedulerGroupSnapshot()
}

// regroupSkippedReadyJobs moves the items of the given limit-blocked ready jobs
// to the reserve groups their requirements now call for, racRegroupChunk at a
// time, each chunk in one hold of the queue's lock, giving each job that
// scheduler group in the same hold as its item, so no reserve can find the job
// and its item in different groups. Chunking bounds how long one hold keeps
// reserves waiting. An item a reserve has taken since keeps its group, as its
// job does.
func (s *Server) regroupSkippedReadyJobs(ctx context.Context, q *queue.Queue, keys []string) {
	for chunk := range slices.Chunk(keys, racRegroupChunk) {
		moved, err := q.RegroupReady(chunk, regroupReadyJob)
		warnUnexpectedSetReserveGroupError(ctx, err)

		s.racRegrouped.Add(int64(moved))
	}
}

func warnUnexpectedSetReserveGroupError(ctx context.Context, err error) {
	if err == nil {
		return
	}

	// We could be trying to set the reserve group after the job has already
	// completed, if it completed almost instantly.
	var qerr queue.Error
	if errors.As(err, &qerr) && errors.Is(qerr.Err, queue.ErrNotFound) {
		return
	}

	clog.Warn(ctx, "readycallback queue setreservegroup failed", "err", err)
}

func (s *Server) waitForClientHandling(ctx context.Context) {
	timer := time.NewTimer(ServerShutdownWaitTime)
	defer timer.Stop()

	select {
	case <-s.clientHandlingDone:
	case <-timer.C:
		clog.Warn(ctx, "server shutdown timed out waiting for client handling to stop")
	}
}

// getStatusByRepGroup gets compact per-state status summaries for jobs in the
// given group match.
func (s *Server) getStatusByRepGroup(opts repGroupStatusOptions) (map[string]*RepGroupStatus, string, string) {
	rgs, srerr, qerr := s.getStatusRepGroups(opts)
	if srerr != "" {
		return nil, srerr, qerr
	}

	summaries := make(map[string]*RepGroupStatus)
	if opts.RepGroup == "" {
		s.addAllQueueJobStatuses(summaries, opts)
	} else {
		for _, rg := range rgs {
			s.addQueueJobStatusesByRepGroup(summaries, rg, opts)
		}
	}

	srerr, qerr = s.addCompleteJobStatuses(summaries, rgs, opts)
	if srerr != "" {
		return nil, srerr, qerr
	}

	return summaries, "", ""
}

func (s *Server) addCompleteJobStatuses(summaries map[string]*RepGroupStatus, rgs []string,
	opts repGroupStatusOptions) (string, string) {
	if !opts.IncludeComplete || !statusStateMatches(JobStateComplete, opts.States) {
		return "", ""
	}

	for _, rg := range rgs {
		complete, err := s.db.retrieveCompleteJobStatusByRepGroup(rg, opts.IncludeStatusDetails)
		if err != nil {
			return ErrDBError, err.Error()
		}

		if !statusSummaryEmpty(complete) {
			statusSummaryForRepGroup(summaries, rg).Merge(complete)
		}
	}

	return "", ""
}

func statusStateMatches(state JobState, filters []JobState) bool {
	if len(filters) == 0 {
		return true
	}

	for _, filter := range filters {
		if normalizedStatusFilter(filter) == state {
			return true
		}
	}

	return false
}

func statusSummaryEmpty(summary *RepGroupStatus) bool {
	if summary == nil {
		return true
	}

	for _, count := range summary.Counts {
		if count > 0 {
			return false
		}
	}

	return true
}

func statusSummaryForRepGroup(summaries map[string]*RepGroupStatus, repGroup string) *RepGroupStatus {
	summary, ok := summaries[repGroup]
	if ok {
		return summary
	}

	summary = NewRepGroupStatus()
	summaries[repGroup] = summary

	return summary
}

func (s *Server) getStatusRepGroups(opts repGroupStatusOptions) ([]string, string, string) {
	if opts.RepGroup != "" {
		return s.getRepGroupsList(opts.RepGroup, opts.Match)
	}

	if !opts.IncludeComplete {
		return nil, "", ""
	}

	rgs, err := s.db.retrieveRepGroups()
	if err != nil {
		return nil, ErrDBError, err.Error()
	}

	return rgs, "", ""
}

func (s *Server) addAllQueueJobStatuses(summaries map[string]*RepGroupStatus,
	opts repGroupStatusOptions) {
	for _, item := range s.q.AllItems() {
		s.addQueueItemStatus(summaries, item, opts)
	}
}

func (s *Server) addQueueJobStatusesByRepGroup(summaries map[string]*RepGroupStatus, repGroup string,
	opts repGroupStatusOptions) {
	for _, key := range s.rpl.Values(repGroup) {
		item, _ := s.q.Get(key) //nolint:errcheck
		if item == nil {
			continue
		}

		s.addQueueItemStatus(summaries, item, opts)
	}
}

func (s *Server) addQueueItemStatus(summaries map[string]*RepGroupStatus, item *queue.Item,
	opts repGroupStatusOptions) {
	job, ok := item.Data().(*Job)
	if !ok {
		return
	}

	itemState := item.State()

	job.RLock()
	repGroup := job.RepGroup
	state := queueItemStatusState(itemState, job.Lost)
	exitCode := job.Exitcode
	failReason := job.FailReason
	job.RUnlock()

	if !statusStateMatches(state, opts.States) {
		return
	}

	summary := statusSummaryForRepGroup(summaries, repGroup)
	summary.AddState(state, 1)

	if opts.IncludeStatusDetails && state == JobStateBuried {
		group := fmt.Sprintf("exitcode.%d,\"%s\"", exitCode, failReason)
		summary.AddBuried(group, item.Key)
	}
}

func queueItemStatusState(itemState queue.ItemState, lost bool) JobState {
	state := itemsStateToJobState[itemState]
	if state == "" {
		return JobStateUnknown
	}

	if state != JobStateReserved {
		return state
	}

	if lost {
		return JobStateLost
	}

	return JobStateRunning
}

func (s *Server) replaceLiveRerunItems(
	ctx context.Context,
	itemdefs []*queue.ItemDef,
	ignoreComplete bool,
) ([]*queue.ItemDef, int, error) {
	if ignoreComplete {
		return itemdefs, 0, nil
	}

	var (
		remaining []*queue.ItemDef
		replaced  int
	)

	for _, itemdef := range itemdefs {
		updated, err := s.replaceLiveRerunItem(ctx, itemdef)
		if err != nil {
			return nil, replaced, err
		}

		if updated {
			replaced++

			continue
		}

		remaining = append(remaining, itemdef)
	}

	return remaining, replaced, nil
}

func (s *Server) replaceLiveRerunItem(ctx context.Context, itemdef *queue.ItemDef) (bool, error) {
	item, err := s.q.Get(itemdef.Key)
	if err != nil {
		if queueErrorIs(err, queue.ErrNotFound) {
			return false, nil
		}

		return false, err
	}

	oldRepGroup, ok := resurrectedCompleteRepGroup(item)
	if !ok {
		return false, nil
	}

	newJob, ok := itemdef.Data.(*Job)
	if !ok {
		return false, nil
	}

	if err = s.updateLiveRerunItem(ctx, itemdef); err != nil {
		return false, err
	}

	newRepGroup := newJob.RepGroup
	s.rememberRerunReplacementRepGroup(oldRepGroup, newRepGroup, itemdef.Key)

	return true, nil
}

func queueErrorIs(err error, target error) bool {
	var qerr queue.Error

	return errors.As(err, &qerr) && errors.Is(qerr.Err, target)
}

func resurrectedCompleteRepGroup(item *queue.Item) (string, bool) {
	if !queuedCompleteRerunnable(item) {
		return "", false
	}

	job, ok := item.Data().(*Job)
	if !ok {
		return "", false
	}

	job.RLock()
	defer job.RUnlock()

	return job.RepGroup, true
}

func (s *Server) updateLiveRerunItem(ctx context.Context, itemdef *queue.ItemDef) error {
	return s.q.Update(
		ctx,
		itemdef.Key,
		itemdef.ReserveGroup,
		itemdef.Data,
		itemdef.Priority,
		itemdef.Delay,
		itemdef.TTR,
		itemdef.Dependencies,
	)
}

func (s *Server) rememberRerunReplacementRepGroup(oldRepGroup, newRepGroup, key string) {
	repGroupChanged := oldRepGroup != newRepGroup

	s.rpl.Lock()
	if repGroupChanged {
		s.rpl.Delete(oldRepGroup, key)
	}

	s.rpl.Add(newRepGroup, key)
	s.rpl.Unlock()

	if repGroupChanged {
		s.removeRepGroupSubscriptionKey(oldRepGroup, key)
	}

	s.rememberRepGroupSubscriptionKey(newRepGroup, key)
}

// suspendJobs suspends matching eligible jobs and returns the number affected.
func (s *Server) suspendJobs(ctx context.Context, keys []string) (suspended int) {
	readyCallbackNeeded := false

	for _, key := range keys {
		changed, wasReady := s.suspendJob(ctx, key)

		yieldQueueTurn()

		if !changed {
			continue
		}

		suspended++
		readyCallbackNeeded = readyCallbackNeeded || wasReady
	}

	if readyCallbackNeeded {
		s.triggerReadyAddedCallback(ctx)
	}

	return suspended
}

// yieldQueueTurn yields the processor, as a loop that takes the queue's lock
// once per item does between items, so a reserve that waited on the lock gets
// it before the loop takes it again.
//
// Unlocking wakes one waiter, which must then be scheduled before it can take
// the lock; a loop that goes straight on to its next item takes the lock again
// sooner than that, every time, until the waiter has waited for 1ms and Go's
// mutex hands the lock over. So without the yield a reserve made while a kick,
// resume or suspend of many jobs ran could wait 1ms: the bbolt store's per-item
// encode, done outside the lock, was long enough for a waiter to get in, but
// the log store does no such work. Yielding runs the woken waiter on this
// processor at once.
func yieldQueueTurn() {
	runtime.Gosched()
}

// suspendJob suspends the job with the given key if its item is suspendable,
// returning whether it did and whether the item was ready.
//
// The job is changed and its write queued while the queue holds the item,
// before it can be resumed: a resume then starts from the suspended job, and
// its write queues after this one, so neither the suspend's State nor its write
// can supersede the resume's.
func (s *Server) suspendJob(ctx context.Context, key string) (bool, bool) {
	item, err := s.q.Get(key)
	if err != nil || item == nil {
		return false, false
	}

	job, ok := item.Data().(*Job)
	if !ok {
		return false, false
	}

	state := item.Stats().State
	if !state.Suspendable() {
		return false, false
	}

	callBeforeJobChangeHook(job)

	err = s.q.SuspendWith(ctx, key, func(data any) {
		s.markItemJobChanged(ctx, job, data, suspendChange)
	})
	if err != nil {
		return false, false
	}

	if suspendQueuedHook != nil {
		suspendQueuedHook(key)
	}

	return true, state == queue.ItemStateReady
}

// callBeforeJobChangeHook calls beforeJobChangeHook, if set, with job's key.
func callBeforeJobChangeHook(job *Job) {
	if beforeJobChangeHook != nil {
		beforeJobChangeHook(job.Key())
	}
}

// resumeJobs resumes matching suspended jobs and returns the number affected.
// Callers may pass any keys: only those whose item is suspended are resumed.
func (s *Server) resumeJobs(ctx context.Context, keys []string) (resumed int) {
	s.db.warmReqGroupRecs(s.queuedJobs(keys))

	for _, key := range keys {
		if s.resumeJob(ctx, key) {
			resumed++
		}

		yieldQueueTurn()
	}

	return resumed
}

func (s *Server) resumeJob(ctx context.Context, key string) bool {
	job, ok := s.suspendedJob(key)
	if !ok {
		return false
	}

	callBeforeJobChangeHook(job)

	resuming := func(_ any, to queue.ItemState) {
		s.markResumed(ctx, job, to)
	}

	if !s.resumeQueueItem(ctx, key, resuming) {
		return false
	}

	if resumeQueuedHook != nil {
		resumeQueuedHook(key)
	}

	return true
}

// markResumed updates a job whose suspended item is being resumed to the given
// item state, and queues its write. resumeJob calls it while the queue holds
// the item, so it happens only for an item that really is being resumed, and
// before the item can be reserved: a reservation, and the runner's start
// report, then come after it, so the resume's State cannot overwrite theirs.
func (s *Server) markResumed(ctx context.Context, job *Job, to queue.ItemState) {
	s.db.queueJobChange(ctx, job, s.resumeChange(to))
}

// resumeChange returns the change a resume of a job to the given item state
// makes to it.
func (s *Server) resumeChange(to queue.ItemState) func(*Job) {
	return func(job *Job) {
		job.State = s.itemStateToJobState(to, job.Lost)
	}
}

// suspendedJob returns the job of the suspended item with the given key.
func (s *Server) suspendedJob(key string) (*Job, bool) {
	item, err := s.q.Get(key)
	if err != nil || item == nil || item.Stats().State != queue.ItemStateSuspended {
		return nil, false
	}

	job, ok := item.Data().(*Job)

	return job, ok
}

// resumeQueueItem resumes the suspended item with the given key, calling
// resuming as ResumeWith does. An item resumed to ready is prepared by the
// queue's ready hook before ResumeWith returns, so a reserve can take it at
// once.
func (s *Server) resumeQueueItem(ctx context.Context, key string,
	resuming func(data any, to queue.ItemState),
) bool {
	if err := s.q.ResumeWith(ctx, key, resuming); err != nil {
		return false
	}

	if resumeItemReadyHook != nil {
		resumeItemReadyHook(key)
	}

	return true
}

func failureMayUpdateJobRequirements(job *Job) bool {
	if job == nil {
		return false
	}

	return shouldIncreaseJobRAMAfterHighPeak(job) ||
		job.FailReason == FailReasonDisk ||
		job.FailReason == FailReasonTime
}

// capGroupCountsToLimits ensures that, for every limit group, the summed runner
// request across its sibling scheduler groups does not exceed that limit group's
// limit. The ready count was capped against the limit group's remaining capacity
// (scheduleReadyJobsByPriority), but accountForRunningJobs then adds every running job on top,
// and the running snapshot is not read atomically with that earlier capacity read,
// so reserves landing in between (and lost-parked phantoms) can push the summed
// count over the limit. Reading each limit group's limit once here and trimming
// the summed sibling counts back to it keeps the request bounded, so we never ask
// the scheduler for many multiples of the runnable work. Groups with no (count)
// limit are never touched. Must be called with s.psgmutex held.
func (s *Server) capGroupCountsToLimits(groups map[string]*sgroup) {
	limits := s.limiter.GetLimits()
	if len(limits) == 0 {
		return
	}

	siblingsByLimitGroup := make(map[string][]*sgroup)

	for name, group := range groups {
		for _, lg := range s.schedGroupToLimitGroups(name) {
			if _, limited := limits[lg]; limited {
				siblingsByLimitGroup[lg] = append(siblingsByLimitGroup[lg], group)
			}
		}
	}

	for lg, siblings := range siblingsByLimitGroup {
		trimGroupsToLimit(siblings, limits[lg])
	}
}

// trimGroupsToLimit reduces the counts of the given sibling scheduler groups (all
// sharing one limit group) so their summed count does not exceed limit, trimming
// lower-priority groups first so higher-priority work keeps its runners (each
// group's priority reflects both its ready and its running jobs; see
// accountForRunningJobs). It only reduces counts, so applying it per limit group
// converges even when a scheduler group belongs to several limit groups.
//
// It deliberately does NOT record the trimmed units as skipped. skipped exists to
// remember READY jobs deferred behind a limit, so that a later completion is
// absorbed against them (keeping the runner target) and re-triggers scheduling
// (sgroup.decrement / hasSkippedScheduledGroups); scheduleReadyJobsByPriority already records
// every such ready job as it exhausts the shared per-limit-group budget. What this
// trim removes is different in kind: the shared budget guarantees the summed READY
// count never exceeds the limit group's remaining capacity (limit - held), so any
// amount by which the summed count exceeds limit here is entirely attributable to
// running jobs counted on top of that capacity - reserves that landed after the
// capacity read, or lost-parked phantoms. Those are slots already occupied, not
// deferred ready work; the genuine ready backlog is already in skipped. Recording
// this running over-count as skipped as well would pin the runner target at the
// limit as those running jobs complete even when no ready work is waiting to
// backfill, re-introducing the very over-provisioning this cap exists to remove.
func trimGroupsToLimit(siblings []*sgroup, limit int) {
	total := 0
	for _, group := range siblings {
		total += group.count
	}

	overage := total - limit
	if overage <= 0 {
		return
	}

	slices.SortStableFunc(siblings, func(a, b *sgroup) int {
		return cmp.Compare(a.priority, b.priority)
	})

	for _, group := range siblings {
		if overage <= 0 {
			break
		}

		trim := min(group.count, overage)
		group.count -= trim
		overage -= trim
	}
}

// snapshotReadyJobs takes a CHEAP scheduler-group snapshot of every ready job,
// pairing each with its job. This is the O(backlog) pre-pass that lets
// buildSchedulerGroups decide which jobs are schedulable this cycle without running
// the expensive prepareReadyJob path (requirement recompute + q.SetReserveGroup)
// for the limit-blocked backlog. It does no DB access and does not count towards
// racScanWork (only prepareReadyJob does).
func (s *Server) snapshotReadyJobs(allitemdata []any) []readyJobCandidate {
	candidates := make([]readyJobCandidate, 0, len(allitemdata))

	for _, inter := range allitemdata {
		job, ok := inter.(*Job)
		if !ok {
			continue
		}

		candidates = append(candidates, readyJobCandidate{
			job:      job,
			snapshot: job.schedulerGroupSnapshot(),
		})
	}

	return candidates
}

// scheduleReadyJobsByPriority selects, priority-fair within each limit group, the
// ready jobs that are schedulable this cycle (bounded by each limit group's
// remaining capacity), runs the expensive prepareReadyJob path only for those, and
// counts them into their scheduler groups. Limit-blocked jobs are recorded as
// skipped WITHOUT that expensive work, so a rac cycle's per-job work stays bounded
// by the schedulable count, not the ready-backlog size, except for the blocked
// jobs whose ReqGroup's learned values changed since they were prepared, which
// are recomputed once and then regrouped together in one hold of the queue's
// lock.
//
// Selection shares one remaining-capacity budget per limit group across all
// sibling scheduler groups of the cycle, so the reliable3 over-provision and
// priority-fairness invariants hold: a limit group's summed schedulable count
// never exceeds its remaining capacity, and the budget is handed to the
// highest-priority jobs first. (Keying the budget per scheduler group instead let
// each of N sibling scheduler groups sharing one limit group request that group's
// full remaining capacity within a rac cycle, up to N x the limit runners.) A
// job carrying no limit group is never blocked, so it is always schedulable.
func (s *Server) scheduleReadyJobsByPriority(ctx context.Context, q *queue.Queue,
	groups map[string]*sgroup, candidates []readyJobCandidate, rc string,
	reqGroupToReqs map[string]*scheduler.Requirements) {
	// When any job carries a limit group its shared budget can be contended, so
	// count highest-priority-first: a low-priority job scanned first must not starve
	// a higher-priority one of the budget. When no job carries a limit group nothing
	// can be blocked, so the sort would not change the outcome and is skipped (the
	// gate is on limit-group presence, not GetLimits(), because a limit is enforced
	// via GetRemainingCapacity's callback even before the group is first vivified,
	// so GetLimits() can still be empty here). It is skipped too when every job has
	// the same priority, since a stable sort would leave them as they are.
	if candidatesNeedPrioritySort(candidates) {
		slices.SortStableFunc(candidates, func(a, b readyJobCandidate) int {
			return cmp.Compare(b.snapshot.priority, a.snapshot.priority)
		})
	}

	limitBudgets := make(map[string]*int)

	// the ready backlog shares a handful of scheduler groups, so each one's limit
	// groups are parsed, and their budgets found, once per cycle rather than once
	// per job. The queue hands over its ready jobs grouped by scheduler group, so
	// consecutive jobs usually share one and need no lookup at all.
	cycleGroups := make(map[string]*racCycleGroup)
	groupFor := func(name string) *racCycleGroup {
		return s.racCycleGroupFor(ctx, cycleGroups, limitBudgets, name)
	}

	blocked := s.newRACBlockedJobs(reqGroupToReqs)

	var current *racCycleGroup

	items := newRACReadyItems(q, candidates)

	for i, candidate := range candidates {
		if current == nil || current.name != candidate.snapshot.group {
			current = groupFor(candidate.snapshot.group)
		}

		if current.limitBlocked() {
			s.recordSkippedReadyJob(q, groups, blocked, groupFor, current, candidate)

			continue
		}

		s.prepareAndCountReadyJob(ctx, groups, items, i, rc, reqGroupToReqs)
	}

	s.regroupSkippedReadyJobs(ctx, q, blocked.regroup)
	s.noteBlockedReqGroups(blocked.reqGroups)
}

// candidatesNeedPrioritySort reports whether scheduleReadyJobsByPriority must
// stably sort the ready-job candidates highest-priority-first: only when some
// candidate carries a limit group (its scheduler group string contains
// jobSchedLimitGroupSeparator), so a shared per-limit-group budget could be
// contended this cycle, AND the candidates do not all have the same priority.
func candidatesNeedPrioritySort(candidates []readyJobCandidate) bool {
	if len(candidates) == 0 {
		return false
	}

	first := candidates[0].snapshot.priority
	carry, mixed := false, false

	for _, candidate := range candidates {
		mixed = mixed || candidate.snapshot.priority != first
		carry = carry || strings.Contains(candidate.snapshot.group, jobSchedLimitGroupSeparator)

		if carry && mixed {
			return true
		}
	}

	return false
}

// racCycleGroupFor returns the racCycleGroup of the scheduler group called name,
// creating it on first use. Its limit groups are then parsed from name, and each
// one's remaining-capacity budget is read into limitBudgets, which is shared
// across the sibling scheduler groups of the cycle, unless a sibling already read
// it. So each limit group's capacity is read once per cycle, when the first job
// carrying it is reached.
func (s *Server) racCycleGroupFor(ctx context.Context, cycleGroups map[string]*racCycleGroup,
	limitBudgets map[string]*int, name string) *racCycleGroup {
	if cycleGroup, found := cycleGroups[name]; found {
		return cycleGroup
	}

	limitGroups := s.schedGroupToLimitGroups(name)
	cycleGroup := &racCycleGroup{name: name, budgets: make([]*int, len(limitGroups))}

	for i, lg := range limitGroups {
		budget, set := limitBudgets[lg]
		if !set {
			budget = new(int)
			*budget = s.limiter.GetRemainingCapacity(ctx, []string{lg})
			limitBudgets[lg] = budget
		}

		cycleGroup.budgets[i] = budget
	}

	cycleGroups[name] = cycleGroup

	return cycleGroup
}

// recordSkippedReadyJob records one limit-blocked ready job against its scheduler
// group's skipped count and keeps it reservable, WITHOUT the expensive
// prepareReadyJob work. The skipped count keeps the deferred job accounted so a
// later completion re-triggers scheduling (decrementGroupCount /
// hasSkippedScheduledGroups) and it is fully prepared once it becomes schedulable.
//
// Meanwhile it must still be reservable at the right size, so a runner scheduled
// for its group can pick it up the moment capacity frees. The queue's ready hook
// prepared it as it became ready, so normally this does nothing more: the cheap
// pre-pass snapshot already shows it with the values it was prepared with and in
// the group they call for. If its ReqGroup has learned other values since
// (learnedChanged), it is recomputed with them now (refreshSkippedReadyJob), which
// may give it a new group; that is counted towards racScanWork. Rounded learned
// values change rarely, so on most cycles no blocked job is. A job whose group
// changed is queued for the cycle's one bulk regroup (regroupSkippedReadyJobs)
// and counted in its new group, whose sgroup is found once per cycle, then kept in
// its cycleGroup.
func (s *Server) recordSkippedReadyJob(q *queue.Queue, groups map[string]*sgroup, blocked *racBlockedJobs,
	groupFor func(string) *racCycleGroup, cycleGroup *racCycleGroup, candidate readyJobCandidate) {
	snapshot := candidate.snapshot

	if rec, changed := s.learnedChanged(blocked, candidate.job, snapshot); changed {
		snapshot = s.refreshSkippedReadyJob(q, candidate.job, rec)

		if snapshot.group != cycleGroup.name {
			cycleGroup = groupFor(snapshot.group)
		}
	}

	if cycleGroup.sgroup == nil {
		cycleGroup.sgroup = s.ensureGroup(groups, snapshot)
	}

	cycleGroup.sgroup.skipped++

	if snapshot.previousGroup != snapshot.group {
		blocked.regroup = append(blocked.regroup, snapshot.key)
	}
}

// prepareAndCountReadyJob runs the expensive prepareReadyJob path for one
// schedulable ready job, items' ith candidate (updating its requirements and,
// on change, its scheduler and queue reserve group so runners can reserve it)
// and counts the resulting post-update snapshot against its scheduler group,
// noting that group on the job for accountForRunningJobs. prepareReadyJob
// increments racScanWork, so this is the only per-job path that does.
func (s *Server) prepareAndCountReadyJob(ctx context.Context, groups map[string]*sgroup,
	items *racReadyItems, i int, rc string, reqGroupToReqs map[string]*scheduler.Requirements) {
	snapshot, ready := s.prepareReadyJob(ctx, items, i, rc, reqGroupToReqs)
	if !ready {
		return
	}

	job := items.candidates[i].job

	group := s.ensureGroup(groups, snapshot)
	group.count++
	job.racCountedIn.Store(group.racID)

	if snapshot.priority > group.priority {
		group.priority = snapshot.priority
	}
}

// updateDepGroupMembershipForNewJobs makes each of these jobs' declared
// DepGroups its whole live membership, and releases the waiters of any dep group
// the batch has left with no live member.
//
// It is two passes, and the order is load-bearing: registerDepGroupMembers
// records every job's groups first, so a batch that both drops a group from one
// job and adds another member of it cannot see that group momentarily empty and
// release its waiters ahead of the new member. After that pass, no group named
// anywhere in the batch is empty, so the drops the second pass applies can only
// empty groups the batch no longer declares at all.
//
// Call it after storeNewJobsGuarded, which is what lets a member and a
// dependent added in the same batch see each other, and before anything
// resolves a dependency against this state.
func (s *Server) updateDepGroupMembershipForNewJobs(ctx context.Context, jobsToQueue []*Job) {
	s.registerDepGroupMembers(jobsToQueue)

	for _, job := range jobsToQueue {
		s.replaceDepGroupMembership(ctx, job.Key(), job.DepGroups)
	}
}

// scheduleRunnersAsync schedules runners for the given group in its own
// goroutine, so no caller waits on the external scheduler command (eg. bsub, and
// on LSF a `bjobs -w` over every job in the account) that scheduleRunners
// reaches: scheduleGroup must not hold s.psgmutex across it, and
// decrementGroupCount is the last thing an archive RPC does before replying.
//
// The group must be a clone/snapshot the goroutine then exclusively owns, since
// scheduleRunners mutates its failures and retry-backoff state (and hands it to
// retryScheduleRunnersLater) without taking the sgroup lock.
func (s *Server) scheduleRunnersAsync(ctx context.Context, group *sgroup) {
	wgk := s.wg.Add(1)

	go func() {
		defer internal.LogPanic(ctx, "jobqueue schedule runners", true)
		defer s.wg.Done(wgk)

		s.scheduleRunners(ctx, group)
	}()
}

// confirmServerDeadLater runs confirmServerDeadAfter in a goroutine on s.wg, so
// shutdown waits for it before letting go of the queue, unless shutdown is
// already under way. As in deleteJobIfRequested, holding krmutex across that
// check and the wg.Add orders the Add before shutdown's wg.Wait, since the
// scheduler's bad-server callback that gets here is not on s.wg.
func (s *Server) confirmServerDeadLater(ctx context.Context, serverID string, autoConfirmDead time.Duration) {
	s.krmutex.RLock()
	defer s.krmutex.RUnlock()

	if s.killRunners {
		return
	}

	wgk := s.wg.Add(1)

	go func() {
		defer internal.LogPanic(ctx, "jobqueue confirm server dead", true)
		defer s.wg.Done(wgk)

		s.confirmServerDeadAfter(ctx, serverID, autoConfirmDead)
	}()
}

// decrementGroupCountLater runs decrementGroupCount in a goroutine on s.wg, for
// a caller holding the queue's lock, which decrementGroupCount may take. As in
// confirmServerDeadLater, nothing is given back once shutdown is under way.
func (s *Server) decrementGroupCountLater(ctx context.Context, schedulerGroup string) {
	s.krmutex.RLock()
	defer s.krmutex.RUnlock()

	if s.killRunners {
		return
	}

	wgk := s.wg.Add(1)

	go func() {
		defer internal.LogPanic(ctx, "jobqueue give back runner", true)
		defer s.wg.Done(wgk)

		s.decrementGroupCount(ctx, schedulerGroup)
	}()
}

// buryReleasedItem is applyReleaseQueueChange for a job being buried.
//
// An item already buried was buried by another release of the run, perhaps one
// that landed after this one's snapshot. That release records the bury and gives
// back the run's scheduler group count, so this one changes nothing. Only a
// release buries an item a client reserved: buryImpossibleItem buries only an
// item the manager itself reserved from ready, whose last run, if any, was
// already released.
func (s *Server) buryReleasedItem(ctx context.Context, q *queue.Queue, item *queue.Item,
	snap releaseSnapshot, job *Job, rerunDeps []string) (releaseOutcome, error) {
	if item.Stats().State == queue.ItemStateBury {
		return releaseAlreadyDone, nil
	}

	outcome, errq := s.buryItemWhereItIs(ctx, q, item, snap, job)
	if errq != nil {
		return outcome, errq
	}

	if len(rerunDeps) > 0 {
		stats := item.Stats()

		if errq := q.Update(ctx, snap.key, job.getSchedulerGroup(), job, job.Priority,
			stats.Delay, stats.TTR, rerunDeps); errq != nil {
			clog.Warn(ctx, "failed to give a buried job its new dependencies", "key", snap.key, "err", errq)
		}
	}

	s.deleteJobIfRequested(ctx, job)

	return outcome, nil
}

// buryItemWhereItIs buries a job's item from the run sub-queue, or from delay,
// ready or dependent if another release of the run already moved it there. A
// dependent item keeps its dependencies, so a kick makes it dependent again.
//
// That is an owner's bury after the manager released a lost job itself, which
// the user may since have resumed, or kicked after that release buried it.
// getijForReport still took it as the owner's, since only a new reservation
// changes job.ReservedBy, and stop means buried, so the owner's bury buries
// the waiting item. An item seen waiting and since reserved again is not
// buried: BuryWaiting fails, and the owner's re-sent bury gets ErrMustReserve.
func (s *Server) buryItemWhereItIs(ctx context.Context, q *queue.Queue, item *queue.Item,
	snap releaseSnapshot, job *Job) (releaseOutcome, error) {
	if !snap.waiting && !itemIsWaiting(item.Stats().State) {
		return releaseMoved, q.BuryWith(snap.key, s.runEndCallback(job, snap.rep))
	}

	from, errq := q.BuryWaiting(snap.key)
	if errq != nil {
		return releaseBuriedWaiting, errq
	}

	// a ready item was counted as wanting a runner, so recount at once, as
	// suspendJobs does, rather than leave a runner to be spawned for nothing.
	if from == queue.SubQueueReady {
		s.triggerReadyAddedCallback(ctx)
	}

	return releaseBuriedWaiting, nil
}

// itemIsWaiting says whether an item in the given state is waiting to run
// again, in the delay, ready or dependent sub-queue. A dependent item is one
// the manager released to wait on new dependencies first.
func itemIsWaiting(state queue.ItemState) bool {
	return state == queue.ItemStateDelay || state == queue.ItemStateReady ||
		state == queue.ItemStateDependent
}

// releaseRun is releaseJob, also reporting whether this call took the job's run
// out of the run sub-queue itself, rather than finding another release had.
func (s *Server) releaseRun(ctx context.Context, job *Job, rep releaseReport) (bool, error) {
	// the queue change below is what a waiting client (AddAndWait, `wr add
	// --sync`) is told about, and it happens before finalizeReleasedJob queues
	// the write of the job's std. A client that then asked for the std found
	// none, so retrieveJobStd is made to wait from here on: until the write is
	// queued (after which it waits on that), or until it is clear there will be
	// none.
	defer s.db.expectJobExitUpdate()()

	q := s.queueIfPresent()
	if q == nil {
		return false, queueClosedError("Get", job.Key())
	}

	item, err := q.Get(job.Key())
	if err != nil {
		return false, err
	}

	// check whether the job has already been released/buried, only attempting
	// queue changes if not. This also decides rep.spendsRetry, once, so that
	// finalizeReleasedJob below cannot reach a different verdict from a
	// job.StartTime that changed in between (see releaseReport.spendsRetry).
	snap := takeReleaseSnapshot(job, item, &rep)
	if snap.notTheRun {
		return false, nil
	}

	outcome, errq := s.applyReleaseQueueChangeForRerun(ctx, q, item, snap, job)
	if errq != nil {
		return false, errq
	}

	s.runnerHolds.forget(snap.reservedBy, snap.key, snap.runnerReservation)

	if outcome == releaseAlreadyDone {
		return false, s.ackAlreadyReleased(ctx, job, rep)
	}

	return outcome == releaseMoved, s.finalizeReleasedJob(ctx, job, rep, outcome)
}

// ackAlreadyReleased is releaseRun's answer to a release another release of the
// run already made.
//
// The owner's report of how its command ended, arriving after the manager's own
// lost release, is the job's first real end state. It is written as that
// release's was, std and fail stats included, with the increase its failure
// calls for, and an item already ready is prepared again for its new size.
//
// A redundant report, such as a runner re-sending after its first request timed
// out on a slow commit, must not be acknowledged before that first write is on
// disk, and if that write failed nothing else will retry it. So, as handleStart
// writes a duplicate start's run state again, a durable report writes the job's
// current state again. It is only written if the job is still live, and with a
// later arrival order than anything already queued for it, so this can neither
// resurrect a deleted or archived job nor overwrite a newer record.
func (s *Server) ackAlreadyReleased(ctx context.Context, job *Job, rep releaseReport) error {
	if rep.reporter != (uuid.UUID{}) && s.replaceLostEndState(job, rep) {
		if lostEndStateAppliedHook != nil {
			lostEndStateAppliedHook(job.Key())
		}

		s.prepareReadyJobAgain(ctx, job)

		return s.writeReleasedJob(ctx, job, rep)
	}

	if !rep.durable {
		return nil
	}

	return s.db.updateJobAfterChangeDurable(job)
}

// replaceLostEndState records the owner's report rep over the end state of the
// manager's own lost release of job (replaceLostEndStateLocked) and, if it did,
// notes the owner as one whose report was applied (noteReleasedByLocked) and
// recomputes job's requirements for the failure the report gives it, all under
// one hold of job's lock. It reports whether it replaced the end state.
//
// The job's item is waiting to run again, so a reserve can take it as soon as
// that lock is let go, and the reserve's reset clears the failure. A recompute
// after the reset would find no failure and put the reserved run back to the
// learned size, without the increase it was reserved with: the runner could be
// handed that size, and the manager would record it as the run's. Under one
// hold, a reserve either comes first, so FailReason is no longer
// FailReasonLost and nothing is replaced, or comes after the recompute.
func (s *Server) replaceLostEndState(job *Job, rep releaseReport) bool {
	job.Lock()
	defer job.Unlock()

	if !job.replaceLostEndStateLocked(rep.endState, rep.failReason) {
		return false
	}

	job.noteReleasedByLocked(rep.reporter)
	s.recomputeJobRequirementsLocked(job)

	return true
}

// attemptScheduleRunners asks the scheduler once for group.count runners for
// the group, logging any failure, and returns true if the attempt failed and
// should be retried.
func (s *Server) attemptScheduleRunners(ctx context.Context, group *sgroup) bool {
	rc := s.runnerCommand()
	if rc == "" {
		return false
	}

	scheduleCmd := s.groupToScheduleCmd(ctx, rc, group.name, group.req)

	err := s.scheduler.Schedule(ctx, scheduleCmd, group.req, group.priority, group.count)
	if err == nil {
		group.resetRetryState()

		return false
	}

	problem := true

	var serr scheduler.Error
	if errors.As(err, &serr) && serr.Err == scheduler.ErrImpossible {
		// the requirements are impossible, so bury all jobs in this group
		problem = s.buryImpossibleGroupJobs(ctx, group)
		s.triggerReadyAddedCallback(ctx)
	}

	if problem {
		logScheduleFailure(ctx, group, err)
	}

	return problem
}

// logScheduleFailure counts a failed schedule attempt for the group and logs
// it, escalating to Error once the failure is persistent so a
// permanently-failing submit is visible (not swallowed by an endless stream of
// identical warnings) *** and inform (by email) the user about this problem if
// it's persistent, once per hour (day?)
func logScheduleFailure(ctx context.Context, group *sgroup, err error) {
	group.failures++

	if group.failures >= persistentScheduleFailures {
		clog.Error(ctx, "Server scheduling runners persistently failing",
			"err", err, "group", group.name, "consecutiveFailures", group.failures)

		return
	}

	clog.Warn(ctx, "Server scheduling runners error",
		"err", err, "group", group.name, "consecutiveFailures", group.failures)
}

// claimScheduleRetry records that a retry loop is running for the named
// scheduler group, returning false if one already was. In that case it marks
// that loop as wanted again, so it does not end on an attempt that began before
// this caller's failure.
func (s *Server) claimScheduleRetry(name string) bool {
	s.srmutex.Lock()
	defer s.srmutex.Unlock()

	if s.scheduleRetries == nil {
		s.scheduleRetries = make(map[string]bool)
	}

	if _, running := s.scheduleRetries[name]; running {
		s.scheduleRetries[name] = true

		return false
	}

	s.scheduleRetries[name] = false

	return true
}

// endScheduleRetry ends the named group's retry loop after a successful attempt
// and returns true, unless another attempt has failed since the loop's claim or
// its last call here, in which case it clears that mark and returns false so the
// loop retries again.
func (s *Server) endScheduleRetry(name string) bool {
	s.srmutex.Lock()
	defer s.srmutex.Unlock()

	if s.scheduleRetries[name] {
		s.scheduleRetries[name] = false

		return false
	}

	delete(s.scheduleRetries, name)

	return true
}

// releaseScheduleRetry records that the retry loop for the named scheduler group
// has ended without a successful attempt, as it does when the server stops.
func (s *Server) releaseScheduleRetry(name string) {
	s.srmutex.Lock()
	defer s.srmutex.Unlock()

	delete(s.scheduleRetries, name)
}

// currentGroupCount returns how many runners the named scheduler group currently
// needs: its count if it is still scheduled, otherwise 0.
func (s *Server) currentGroupCount(name string) int {
	s.psgmutex.RLock()
	group, existed := s.previouslyScheduledGroups[name]
	s.psgmutex.RUnlock()

	if !existed {
		return 0
	}

	return group.getCount()
}

// markItemJobChanged makes change to the job of an item being kicked or
// suspended, queues its write, and returns the job it changed. kickJobs and
// suspendJob call it with the item's data while the queue holds the item, so it
// happens only for an item that really is being kicked or suspended, and before
// the item can be reserved or resumed: a reservation or resume then starts from
// the changed job, and its write queues after this one, so neither this
// change's State nor its write can supersede theirs.
//
// If the item's data is no longer job, because an add that re-runs it replaced
// the item's job after the caller looked it up, the item's job is the one changed
// and written, which is rare.
func (s *Server) markItemJobChanged(ctx context.Context, job *Job, data any, change func(*Job)) *Job {
	if current, ok := data.(*Job); ok && current != job {
		job = current
	}

	s.db.queueJobChange(ctx, job, change)

	return job
}

// runEndCallback returns the queue callback that applies rep's end of run to
// job (applyRunEndLocked) under the queue's lock, as the queue takes the
// job's item out of Run, so no reserve can see the item before its retry size
// is set, and gives back the run's limit groups there too: a reserve of the
// item once it is ready notes its own, which a later give-back would take
// instead, leaking the run's. It keeps the scheduler group the run had in
// rep.ended, for finalizeReleasedJob. It must not call the queue.
func (s *Server) runEndCallback(job *Job, rep releaseReport) func(any) {
	return func(any) {
		job.Lock()
		defer job.Unlock()

		job.decrementLimitGroupsLocked(s.limiter)
		rep.ended.group, rep.ended.msg = job.applyRunEndLocked(rep, s.currentReqGroupRecs(job.ReqGroup))
	}
}

// finalizeBuriedWaiting records the bury of an item that was waiting to run
// again, returning its scheduler group and log message.
//
// updateAfterExit keeps the end state of whichever release took the item out
// of Run first, but an owner's bury of an item the manager released as lost
// knows how its command really ended, so its failure's increase is applied
// now.
//
// The report is applied and the job's requirements recomputed under one hold of
// its lock: the item is buried, so a kick can make it ready and a reserve take
// it as soon as the lock is let go, and a recompute after that reserve's reset
// would put the run back to the learned size (see Server.replaceLostEndState).
func (s *Server) finalizeBuriedWaiting(job *Job, rep releaseReport) (string, string) {
	job.updateAfterExit(rep.endState, s.limiter)

	job.Lock()

	if rep.reporter != (uuid.UUID{}) {
		job.replaceLostEndStateLocked(rep.endState, rep.failReason)
	}

	sgroup, msg := job.applyReleaseLocked(rep)
	s.recomputeJobRequirementsLocked(job)

	job.Unlock()

	if lostEndStateAppliedHook != nil {
		lostEndStateAppliedHook(job.Key())
	}

	return sgroup, msg
}

// logClientRequestError logs the error handleRequest returned for a client
// request: at debug level if it is only the routine outcome of normal client
// behaviour, at warn level if the client presented the wrong token, otherwise at
// error level.
//
// A wrong token is only a warning because every long-lived client's first request
// after a clean manager restart presents the previous manager's token (the stop
// deleted it, so the new manager made a new one); the client then re-reads its
// token file and resends. The manager keeps no record of its previous token, so
// cannot tell that case from a misconfigured client or an attacker, and each such
// refusal stays visible at the default log level.
func logClientRequestError(ctx context.Context, herr error) {
	var routine routineClientRequestError
	if errors.As(herr, &routine) {
		clog.Debug(ctx, "Server refused a routine client request", "err", herr)

		return
	}

	var jqerr Error
	if errors.As(herr, &jqerr) && jqerr.Err == wrongTokenReason {
		clog.Warn(ctx, "Server refused a client request with the wrong token", "err", herr)

		return
	}

	clog.Error(ctx, "Server handle client request error", "err", herr)
}

// shutdownIgnoringSignals shuts the server down for reason, logging and ignoring
// any SIGTERM that arrives before the shutdown is complete, and only then stops
// handling signals. Were SIGTERM no longer handled, it would have its default
// action and kill the manager part-way through its shutdown, before its
// database had been closed; `wr manager stop` run again while an earlier one
// waits would send one.
//
// A SIGINT during the shutdown, as from pressing Ctrl-C a second time with the
// manager in the foreground, is an explicit request not to wait, so it makes
// the process exit at once, and the next start recovers as it would after a
// crash. `wr manager stop` never sends SIGINT.
func (s *Server) shutdownIgnoringSignals(ctx context.Context, sigs chan os.Signal, reason string) {
	shutDown := make(chan struct{})
	stoppedIgnoring := make(chan struct{})

	go func() {
		defer close(stoppedIgnoring)

		for {
			select {
			case sig := <-sigs:
				if sig == os.Interrupt {
					clog.Warn(ctx, "manager was interrupted while shutting down, so is exiting without "+
						"finishing its shutdown; the next start will recover as it would after a crash")
					os.Exit(exitCodeInterruptedShutdown)
				}

				clog.Warn(ctx, "manager is already shutting down, so ignored a signal; interrupt it "+
					"(SIGINT) or kill it (SIGKILL) to make it exit without finishing", "signal", sig.String())
			case <-shutDown:
				return
			}
		}
	}()

	s.shutdown(ctx, reason, true, false)

	close(shutDown)
	<-stoppedIgnoring

	signal.Stop(sigs)
}

// recoversIntoRun reports whether a recovered job goes back into the run
// sub-queue: it was running, or it had been handed to a runner whose host and
// pid were recorded with the reservation (persistReservation). Such a runner may
// be running the command already, so the job must not be offered to another
// runner; in Run its runner's start, touches and final report are accepted, and
// if that runner is gone its TTR lapses and it is confirmed dead and re-run. A
// reservation with no runner pid (an old client's) could never be confirmed
// dead, so would park in Run for ever; it is recovered as it always was.
func recoversIntoRun(job *Job) bool {
	switch job.State {
	case JobStateRunning:
		return true
	case JobStateReserved:
		return job.Pid > 0 && job.Host != ""
	default:
		return false
	}
}

// recordQueuedRepGroups is how an add with ignoreComplete false of jobs that
// are already queued, under a RepGroup other than their queued job's, still lets
// them be found by the RepGroup they were added with this time, as it always
// has: it stores that RepGroup's lookup for each one, and nothing else about
// them, then records it in memory too.
func (s *Server) recordQueuedRepGroups(ctx context.Context, jobs []*Job) error {
	if len(jobs) == 0 {
		return nil
	}

	if err := s.db.storeRepGroupLookups(ctx, jobs); err != nil {
		return err
	}

	s.recordJobRepGroupKeys(jobs)

	return nil
}

// recordJobRepGroupKeys adds each job's RepGroup->key mapping to the lookup and
// then remembers each as a subscription key.
func (s *Server) recordJobRepGroupKeys(jobs []*Job) {
	type repGroupKey struct {
		repGroup string
		key      string
	}

	repGroupKeys := make([]repGroupKey, 0, len(jobs))

	s.rpl.Lock()
	for _, job := range jobs {
		rp := job.RepGroup
		key := job.Key()
		s.rpl.Add(rp, key)
		repGroupKeys = append(repGroupKeys, repGroupKey{repGroup: rp, key: key})
	}
	s.rpl.Unlock()

	for _, rgk := range repGroupKeys {
		s.rememberRepGroupSubscriptionKey(rgk.repGroup, rgk.key)
	}
}

func queueClosedError(op, key string) error {
	return queue.Error{Queue: serverQueueName, Op: op, Item: key, Err: queue.ErrQueueClosed}
}

// allCompleteJobsByRepGroup gets every one of rg's complete jobs, oldest-started
// first. This is the unbounded fetch a request whose limit cannot be pushed down
// still needs; see newCompleteJobsBudget, and checkArchivedHistoryFits for what
// keeps its heap use bounded.
func (s *Server) allCompleteJobsByRepGroup(rg string, srerr *string, qerr *string) []*Job {
	var complete []*Job

	complete, *srerr, *qerr = s.getCompleteJobsByRepGroup(rg)

	sort.Slice(complete, func(i, j int) bool {
		return startedBefore(complete[i].StartTime, complete[i].EndTime,
			complete[j].StartTime, complete[j].EndTime)
	})

	return stampRepGroup(complete, rg)
}

// checkArchivedHistoryFits prices the archived history a request is about to
// materialise, and refuses the request if it does not fit in one
// archivedBytesBudget. It only applies to a request that asked for complete jobs
// and whose limit could not be pushed down (see newCompleteJobsBudget): those -
// `wr status -o plain`, `-o summary`, and any explicit `--limit 0`, since
// cmd/status.go zeroes the limit for the ungrouped output formats - decode every
// matching record, which took production's manager from 0.35GB to over 12GB and
// is what DEVELOPERS.md rule 6 forbids on a control path.
//
// There is no result-preserving bound available for those shapes: `-o plain`
// prints one line per job KEY and `-o summary` accumulates per-job statistics, so
// neither can be served from the folded representatives the grouped formats use.
// So the choice is between an unbounded heap and an explicit refusal, and this is
// the refusal. It prices the whole request BEFORE anything is decoded, so a
// refused request costs no heap at all, and it names the ways out, all of which
// work: a limit, a state filter, or the count-only output.
//
// Everything that fits is fetched exactly as it always was.
func (s *Server) checkArchivedHistoryFits(rgs []string, opts repGroupOptions,
	budget *completeJobsBudget) (string, string) {
	if !archivedHistoryNeedsPricing(opts, budget) {
		return "", ""
	}

	return s.priceArchivedHistory(rgs)
}

// archivedHistoryNeedsPricing reports whether this request is one of the ones
// that will decode every matching archived record, and so has to be priced
// first.
func archivedHistoryNeedsPricing(opts repGroupOptions, budget *completeJobsBudget) bool {
	if budget != nil || !opts.IncludeComplete {
		return false
	}

	return opts.State == "" || opts.State == JobStateComplete
}

// priceArchivedHistory spends one budget across every RepGroup the request
// matches, and returns the (srerr, qerr) refusal as soon as it is exhausted. The
// refusal reaches the operator verbatim, so it goes in srerr, which is the half
// of the pair the client turns into its error.
func (s *Server) priceArchivedHistory(rgs []string) (string, string) {
	budget := newArchivedBytesBudget()

	for _, rg := range rgs {
		err := s.db.spendArchivedBytesByRepGroup(rg, budget)
		if err == nil {
			continue
		}

		if errors.Is(err, ErrArchivedHistoryTooBig) {
			return err.Error(), err.Error()
		}

		return dbErrorStrings(err)
	}

	return "", ""
}

// stampRepGroup sets each job's RepGroup to the one they were fetched for, since a
// job that has been re-run can have been archived under a different one.
func stampRepGroup(jobs []*Job, rg string) []*Job {
	for _, job := range jobs {
		job.RepGroup = rg
	}

	return jobs
}

// oldestCompleteJobsByRepGroup gets only as many of rg's complete jobs as budget
// can still use, oldest-started first, plus a per-group count of the ones it
// counted but did not decode. It spends what it used out of budget, so that a
// limit spans the RepGroups getJobsByRepGroup loops over rather than applying to
// each of them separately.
func (s *Server) oldestCompleteJobsByRepGroup(rg string, opts repGroupOptions,
	budget *completeJobsBudget, srerr *string, qerr *string) ([]*Job, map[string]int) {
	page, err := s.db.retrieveOldestCompleteJobsByRepGroup(rg, completeJobsQuery{
		group: s.archivedJobGrouper(opts),
		limit: budget.limit,
	})

	*srerr, *qerr = dbErrorStrings(err)

	if err != nil {
		return nil, nil
	}

	undecoded := make(map[string]int, len(page.counted))

	for group, count := range page.counted {
		budget.spend(group, page.fetched[group])

		if left := count - page.fetched[group]; left > 0 {
			undecoded[group] = left
		}
	}

	return stampRepGroup(page.jobs, rg), undecoded
}

// dbErrorStrings converts a database error into the (srerr, qerr) pair
// getJobsByRepGroup reports, both empty when there was no error.
func dbErrorStrings(err error) (string, string) {
	if err == nil {
		return "", ""
	}

	return ErrDBError, err.Error()
}

// archivedJobGrouper returns the function retrieveOldestCompleteJobsByRepGroup
// uses to decide which of limitJobs' groups an archived record belongs to, and
// whether opts' filters keep it at all. It must agree exactly with
// jobMatchesFilters and groupJobsByCharacteristics, since that is what lets a
// record it merely counts stand in for one it never decoded; newCompleteJobsBudget
// refuses the pushdown for the filters that cannot be answered from the facets.
func (s *Server) archivedJobGrouper(opts repGroupOptions) func(*archivedJobFacets) (string, bool) {
	return func(facets *archivedJobFacets) (string, bool) {
		state := s.normalizeJobState(facets.State, facets.Lost)
		if !s.matchesStateFilter(state, opts.State) {
			return "", false
		}

		if !s.matchesFailureFilter(facets.FailReason, facets.Exitcode, opts.FailReason, opts.ExitCode) {
			return "", false
		}

		return jobGroup(state, facets.Exitcode, facets.FailReason), true
	}
}

// jobGroup is the key limitJobs groups a job under: jobs sharing it are
// interchangeable in the answer, so all but the first Offset+Limit of them are
// only counted, in the last of those jobs' Similar. archivedJobGrouper must
// produce the same key from an archived record's facets alone.
func jobGroup(state JobState, exitCode int, failReason string) string {
	return fmt.Sprintf("%s.%d.%s", state, exitCode, failReason)
}

// writeReleasedJob queues the write of a released job's new state and std. With
// rep.durable it waits for, and returns the error of, that write.
func (s *Server) writeReleasedJob(ctx context.Context, job *Job, rep releaseReport) error {
	if rep.durable {
		return s.db.updateJobAfterExitDurable(job, rep.endState.Stdout, rep.endState.Stderr, rep.forceStorage)
	}

	s.db.updateJobAfterExit(ctx, job, rep.endState.Stdout, rep.endState.Stderr, rep.forceStorage)

	return nil
}

// applyStoredLimitGroups gives the limiter the limits the database now holds
// for the given groups, removing the limit of any it holds none for.
//
// It reads the database again, under lgmutex, rather than applying the limits
// its caller stored: another request may have stored a newer limit for the
// same group since, and applied it already, and a request that stored first
// must not apply last. Every database change to a group is followed by an
// apply of that group whose read comes after it, so the last apply of a group
// leaves the limiter with what the database last stored. Holding lgmutex only
// across this read and the limiter update, not across the database write,
// lets concurrent stores share the store's log commits.
func (s *Server) applyStoredLimitGroups(groups []string) error {
	s.lgmutex.Lock()
	defer s.lgmutex.Unlock()

	// the read must be under the lock too: read before it, A could read 5, B
	// store, read and apply 3, then A apply 5, leaving 5 in memory against 3
	// on disk.
	limits, err := s.db.retrieveStoredLimits(groups)
	if err != nil {
		return err
	}

	if limitGroupsAppliedHook != nil {
		limitGroupsAppliedHook()
	}

	for i, group := range groups {
		if limits[i] < 0 {
			s.limiter.RemoveLimit(group)

			continue
		}

		s.limiter.SetLimit(group, *limiter.NewCountGroupData(limits[i]))
	}

	return nil
}

// runningDataUncountingLeftReady returns the running jobs' data and, as of the
// same moment, takes out of groups' counts each job this rac cycle counted as
// ready that has since left ready and not come back. It costs in proportion to
// the jobs that left ready during the cycle, not to the cycle's ready jobs.
func runningDataUncountingLeftReady(q *queue.Queue, groups map[string]*sgroup) []any {
	running, left := q.GetRunningDataAndLeftReady()
	if len(left) == 0 {
		return running
	}

	byID := make(map[uint64]*sgroup, len(groups))

	for _, group := range groups {
		if group.racID != 0 {
			byID[group.racID] = group
		}
	}

	for _, inter := range left {
		job, ok := inter.(*Job)
		if !ok {
			continue
		}

		if group := byID[job.racCountedIn.Load()]; group != nil {
			group.count--

			job.racCountedIn.Store(0)
		}
	}

	return running
}

// readyItemDefJobs returns the jobs of the item defs that start ready.
func readyItemDefJobs(itemdefs []*queue.ItemDef) []*Job {
	jobs := make([]*Job, 0, len(itemdefs))

	for _, itemdef := range itemdefs {
		if job, ok := itemdef.Data.(*Job); ok && itemDefTriggersReadyAdded(itemdef) {
			jobs = append(jobs, job)
		}
	}

	return jobs
}

// itemDefJobs returns the jobs of the item defs.
func itemDefJobs(itemdefs []*queue.ItemDef) []*Job {
	jobs := make([]*Job, 0, len(itemdefs))

	for _, itemdef := range itemdefs {
		if job, ok := itemdef.Data.(*Job); ok {
			jobs = append(jobs, job)
		}
	}

	return jobs
}

// jobHasDependents says whether anything still depends on this job, either on
// its own key (an essence dependency) or through one of its dep groups. Both
// have to be asked: a dep-group dependency is an edge on the group's own key, so
// a member's key is not among the queue's dependants at all.
func jobHasDependents(q *queue.Queue, job *Job, jobKey string) (bool, error) {
	hasDeps, err := q.HasDependents(jobKey)
	if err != nil || hasDeps {
		return hasDeps, err
	}

	job.RLock()
	depGroups := job.DepGroups
	job.RUnlock()

	for _, depGroup := range depGroups {
		hasDeps, err = q.HasDependents(depGroupDependencyKey(depGroup))
		if err != nil || hasDeps {
			return hasDeps, err
		}
	}

	return false, nil
}

func matchesWaitingForDepGroupsFilter(job *Job, filter bool) bool {
	if !filter {
		return true
	}

	job.RLock()
	defer job.RUnlock()

	return len(job.WaitingForDepGroups) > 0
}

// runStatusWebSocketWorker runs one of a status websocket connection's
// workers, marking it complete so shutdown can wait before closing the database.
func (s *Server) runStatusWebSocketWorker(worker func()) {
	defer s.wsHandlerWG.Done()

	worker()
}

// setRC sets the runner command template. Production sets it once, before the
// queue is created, but tests reconfigure it on a live server, so it is atomic.
func (s *Server) setRC(rc string) {
	s.rcValue.Store(&rc)
}

// countUndecodedJobs adds the jobs that were counted but never decoded to the
// Similar of their group's last member - the very member addJobToGroup would have
// incremented once for each of them. A group can only have had members left
// undecoded once it was already full, so it always has that member.
func countUndecodedJobs(groups map[string][]*Job, undecoded map[string]int) {
	for group, count := range undecoded {
		members := groups[group]
		if len(members) == 0 {
			continue
		}

		members[len(members)-1].Similar += count
	}
}

// shutdownPprofServer gracefully shuts down the pprof endpoint started by
// maybeStartPprofServer (which makes its srv.Serve goroutine return
// http.ErrServerClosed), closing the listener. It is a no-op when srv is nil
// (pprof disabled). Shutdown is forced to complete after httpServerShutdownTime
// so a stuck profiling client can't hold up the manager's shutdown. Once the
// server is down it also disables the global mutex and block profiling that
// maybeStartPprofServer enabled, so the profiling overhead does not persist for
// the rest of the process (and does not pollute other tests in the same run).
func shutdownPprofServer(ctx context.Context, srv *http.Server) {
	if srv == nil {
		return
	}

	httpCtx, cancel := context.WithTimeout(ctx, httpServerShutdownTime)
	defer cancel()

	if err := srv.Shutdown(httpCtx); err != nil && !errors.Is(err, context.Canceled) {
		clog.Warn(ctx, "pprof endpoint shutdown failed", "err", err)
	}

	disablePprofProfiling()
}

// stopDeletes stops deleteJobIfRequested starting any more deletes. Shutdown
// calls it once no more client requests are being read and before the database
// closes, so a delete whose database write could only fail is not started, and
// every started one is on s.wg before shutdown waits on it.
func (s *Server) stopDeletes() {
	s.krmutex.Lock()
	s.deletesStopped = true
	s.krmutex.Unlock()
}

// waitForDeletes waits, for up to ServerShutdownWaitTime, for the deletes
// deleteJobIfRequested started to finish, so their database writes land before
// the database closes. Call it after stopDeletes, so no more can start. The
// deletes need only the queue, which outlives this, and the database, and take
// no lock shutdown holds here. One that is still running when the wait gives up
// stays on s.wg, so it still finishes before the queue is destroyed.
func (s *Server) waitForDeletes(ctx context.Context) {
	done := make(chan struct{})

	go func() {
		s.deletesWG.Wait()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(ServerShutdownWaitTime):
		clog.Warn(ctx, "server shutdown gave up waiting for remove-on-failure deletes",
			"waited", ServerShutdownWaitTime)
	}
}

// logGaveUpOnRunners warns that the shutdown has stopped waiting for runners,
// and how many jobs they were still running.
func (s *Server) logGaveUpOnRunners(ctx context.Context, start time.Time) {
	clog.Warn(ctx, "gave up waiting for runners to exit; finishing the shutdown without them, "+
		"so the scheduler will kill any that are left, and the next manager will recover their jobs",
		"waited", time.Since(start).Round(time.Millisecond), "runningJobs", s.q.Stats().Running)
}

// maybeStartPprofServer starts a dedicated net/http/pprof endpoint if the
// WR_PPROF_ADDR environment variable is set (eg. "localhost:6060"), and does
// nothing (returning nil) otherwise. The pprof handlers are registered on a
// private ServeMux (never http.DefaultServeMux, and never the manager's web
// server) served on the given address only, so operators should bind to
// localhost.
//
// The listener is bound synchronously first: if binding fails (eg. the address
// is already in use or invalid) it logs a warning and returns nil WITHOUT
// enabling profiling, so a failed endpoint never leaves the manager paying
// profiling overhead with nothing to reach. Only once the bind succeeds does it
// enable mutex and block profiling (so contention can be diagnosed) and serve;
// profiling is therefore on if and only if the endpoint is actually serving,
// and disablePprofProfiling() turns it back off on every exit path.
//
// The returned server (nil when disabled or on bind failure) must be passed to
// shutdownPprofServer when the manager stops, so the listener is closed rather
// than left running for the lifetime of the process.
func maybeStartPprofServer(ctx context.Context) *http.Server {
	addr := os.Getenv(envPprofAddr)
	if addr == "" {
		return nil
	}

	var lc net.ListenConfig

	ln, err := lc.Listen(ctx, "tcp", addr)
	if err != nil {
		clog.Warn(ctx, "pprof endpoint not started; could not bind", "addr", addr, "env", envPprofAddr, "err", err)

		return nil
	}

	runtime.SetMutexProfileFraction(pprofMutexProfileFraction)
	runtime.SetBlockProfileRate(pprofBlockProfileRate)

	srv := &http.Server{Addr: ln.Addr().String(), Handler: newPprofMux(), ReadHeaderTimeout: httpReadHeaderTimeout}

	clog.Warn(ctx, "pprof profiling endpoint enabled", "addr", srv.Addr, "env", envPprofAddr)

	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			clog.Warn(ctx, "pprof endpoint stopped", "err", err)
			disablePprofProfiling()
		}
	}()

	return srv
}

// newPprofMux returns a private ServeMux with the net/http/pprof handlers
// registered on it (never http.DefaultServeMux), for maybeStartPprofServer to
// serve on its dedicated listener.
func newPprofMux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/debug/pprof/", pprof.Index)
	mux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
	mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
	mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
	mux.HandleFunc("/debug/pprof/trace", pprof.Trace)

	return mux
}

// disablePprofProfiling turns off the global mutex and block profiling that
// maybeStartPprofServer enables. It is the disable half of that enable, and is
// called from every path that ends the endpoint (clean shutdown and an
// unexpected Serve exit) so profiling never lingers once the endpoint is gone.
// Calling it when profiling is already off is harmless.
func disablePprofProfiling() {
	runtime.SetMutexProfileFraction(0)
	runtime.SetBlockProfileRate(0)
}

// regroupReadyJob is RegroupReady's callback: it gives a ready job the
// scheduler group its current requirements call for and returns it as its
// item's reserve group. It runs under the queue's lock, so it takes only the
// job's and never calls the queue. Other data keeps reserveGroup.
func regroupReadyJob(data any, reserveGroup string) string {
	job, ok := data.(*Job)
	if !ok {
		return reserveGroup
	}

	job.Lock()
	defer job.Unlock()

	return job.setDerivedSchedulerGroupLocked()
}

// suspendChange is the change a suspend makes to a job.
func suspendChange(job *Job) {
	job.State = JobStateSuspended
}

// kickChange is the change a kick makes to a job.
func kickChange(job *Job) {
	job.UntilBuried = initialUntilBuried(job.Retries)
	job.State = JobStateReady
}

// itemIsInFlight says whether an item in the given state can take its owner's
// archive: it is running, or waiting in delay or ready after a busy manager
// released it. A dependent item is not, since it must wait on new dependencies
// and run again.
func itemIsInFlight(state queue.ItemState) bool {
	return state == queue.ItemStateRun || state == queue.ItemStateDelay || state == queue.ItemStateReady
}

// itemIsReleasable says whether an item in the given state can take its
// owner's release or bury: it is running or waiting to run again.
func itemIsReleasable(state queue.ItemState) bool {
	return state == queue.ItemStateRun || itemIsWaiting(state)
}

// shouldIncreaseJobRAMAfterHighPeak says whether job's pending failure calls
// for more RAM: it failed for RAM, or for another reason with a peak above its
// current RAM, whether it is to be retried or was buried (so a kick reruns it
// with more memory). It does not read job.State, which the queue's changed
// callback updates asynchronously. An impossible job (FailReasonResource) is
// never raised back to an impossible size.
func shouldIncreaseJobRAMAfterHighPeak(job *Job) bool {
	if job == nil || job.Requirements == nil || job.FailReason == "" || job.FailReason == FailReasonResource {
		return false
	}

	if job.FailReason == FailReasonRAM {
		return true
	}

	return commandExceededMemoryEstimate(job.PeakRAM, job.Requirements.RAM)
}

func applyRecommendedJobRequirements(
	job *Job,
	jobOverride uint8,
	recommendedReq *scheduler.Requirements,
) {
	if recommendedReq == nil {
		return
	}

	applyRecommendedJobRAM(job, jobOverride, recommendedReq.RAM)
	applyRecommendedJobDisk(job, jobOverride, recommendedReq.Disk)
	applyRecommendedJobTime(job, jobOverride, recommendedReq.Time)
}

func applyRecommendedJobRAM(job *Job, jobOverride uint8, recommendedRAM int) {
	if recommendedRAM <= 0 {
		return
	}

	if job.RequirementsOrig.RAM == 0 {
		job.Requirements.RAM = recommendedRAM

		return
	}

	job.Requirements.RAM = preferredIntRequirement(
		job.Requirements.RAM,
		recommendedRAM,
		jobOverride,
	)
}

func applyRecommendedJobDisk(job *Job, jobOverride uint8, recommendedDisk int) {
	if recommendedDisk <= 0 {
		return
	}

	if job.RequirementsOrig.Disk == 0 && !job.RequirementsOrig.DiskSet {
		job.Requirements.Disk = recommendedDisk

		return
	}

	job.Requirements.Disk = preferredIntRequirement(
		job.Requirements.Disk,
		recommendedDisk,
		jobOverride,
	)
}

func preferredIntRequirement(current, recommended int, jobOverride uint8) int {
	switch jobOverride {
	case jobOverridePreferSystemReqs:
		return recommended
	case jobOverridePreferHigherReqs:
		if recommended > current {
			return recommended
		}
	}

	return current
}

func applyRecommendedJobTime(job *Job, jobOverride uint8, recommendedTime time.Duration) {
	if recommendedTime <= 0 {
		return
	}

	if job.RequirementsOrig.Time == 0 {
		job.Requirements.Time = recommendedTime

		return
	}

	job.Requirements.Time = preferredDurationRequirement(
		job.Requirements.Time,
		recommendedTime,
		jobOverride,
	)
}

func preferredDurationRequirement(
	current,
	recommended time.Duration,
	jobOverride uint8,
) time.Duration {
	switch jobOverride {
	case jobOverridePreferSystemReqs:
		return recommended
	case jobOverridePreferHigherReqs:
		if recommended > current {
			return recommended
		}
	}

	return current
}

func increaseJobRAMAfterHighPeak(job *Job) {
	const ramIncreaseRoundMB = 100

	// increase by 1GB or [100% if under 8GB, 30% if over],
	// whichever is greater, and round up to nearest 100MB.
	// increase to greater than max seen for jobs in our ReqGroup?
	updatedMB := float64(job.PeakRAM)
	if updatedMB <= RAMIncreaseMultBreakpoint {
		updatedMB *= RAMIncreaseMultLow
	} else {
		updatedMB *= RAMIncreaseMultHigh
	}

	if updatedMB < float64(job.PeakRAM)+RAMIncreaseMin {
		updatedMB = float64(job.PeakRAM) + RAMIncreaseMin
	}

	newRAM := int(math.Ceil(updatedMB/ramIncreaseRoundMB) * ramIncreaseRoundMB)
	if newRAM > job.Requirements.RAM {
		job.Requirements.RAM = newRAM
	}
}

func subscriptionUpdateState(_, to JobState) (JobState, bool) {
	switch to {
	case JobStateDelayed, JobStateDependent, JobStateReady, JobStateReserved,
		JobStateRunning, JobStateComplete, JobStateBuried, JobStateSuspended,
		JobStateDeleted:
		return to, true
	default:
	}

	return "", false
}

func waitForJobStartTime(job *Job) {
	for range serverMaxRetriesToStartRunning {
		<-time.After(serverWaitPeriodToStartRunning)

		job.RLock()

		if !job.StartTime.IsZero() {
			job.RUnlock()

			return
		}

		job.RUnlock()
	}
}

func jobUpdateTimes(job *Job) (*int64, *int64) {
	job.RLock()
	defer job.RUnlock()

	return jobUnixNano(job.StartTime), jobUnixNano(job.EndTime)
}

func jobUpdateFromStatus(status JStatus, state JobState, started, ended *int64) *JobUpdate {
	return &JobUpdate{
		Started:    started,
		Ended:      ended,
		Kind:       jobUpdateKind(state),
		Key:        status.Key,
		RepGroup:   status.RepGroup,
		State:      state,
		Exitcode:   status.Exitcode,
		FailReason: status.FailReason,
	}
}

func jobUpdateFromLockedJob(job *Job, state JobState) *JobUpdate {
	return &JobUpdate{
		Started:    jobUnixNano(job.StartTime),
		Ended:      jobUnixNano(job.EndTime),
		Kind:       jobUpdateKind(state),
		Key:        job.Key(),
		RepGroup:   job.RepGroup,
		State:      state,
		Exitcode:   job.Exitcode,
		FailReason: job.FailReason,
	}
}

// lostJobRetryCheck re-reads the job the confirm-dead retry path is about to
// re-check, returning a fresh snapshot of the run currently parked Lost under
// jobKey, and false if there is no longer such a run to check.
func (s *Server) lostJobRetryCheck(jobKey string) (lostJobDetails, bool) {
	item, err := s.q.Get(jobKey)
	if err != nil || item.Stats().State != queue.ItemStateRun {
		return lostJobDetails{}, false
	}

	job, ok := item.Data().(*Job)
	if !ok {
		return lostJobDetails{}, false
	}

	job.RLock()
	defer job.RUnlock()

	// job.Exited is the question ttrCallback asks, and refuses the same archived
	// run.
	if job.Exited || !job.Lost {
		return lostJobDetails{}, false
	}

	timeout, _ := s.lostJobCheckDurations()
	pin := job.pinBehavioursLocked()

	return lostJobDetails{
		key:          pin.workSpace.key,
		host:         job.Host,
		pid:          job.Pid,
		runnerPid:    job.RunnerPid,
		lostFor:      job.lostForLocked(),
		checkTimeout: timeout,
		pin:          pin,
	}, true
}

func itemDefTriggersReadyAdded(itemdef *queue.ItemDef) bool {
	if itemdef.StartQueue == queue.SubQueueRun || itemdef.StartQueue == queue.SubQueueBury {
		return false
	}

	if itemdef.StartQueue == queue.SubQueueSuspended {
		return false
	}

	return itemdef.Delay == 0 && len(itemdef.Dependencies) == 0
}

// ServerConfig is supplied to Serve() to configure your jobqueue server. All
// fields are required with no working default unless otherwise noted.
type ServerConfig struct {
	// Port for client-server communication.
	Port string

	// Port for the web interface.
	WebPort string

	// Name of the desired scheduler (eg. "local" or "lsf" or "openstack") that
	// jobs will be submitted to.
	SchedulerName string

	// SchedulerConfig should define the config options needed by the chosen
	// scheduler, eg. scheduler.ConfigLocal{Deployment: "production", Shell:
	// "bash"} if using the local scheduler.
	SchedulerConfig any

	// The command line needed to bring up a jobqueue runner client, which
	// should contain 6 %s parts which will be replaced with the scheduler
	// group, deployment, ip:host address of the server, domain name that the
	// server's certificate should be valid for, reservation time out and
	// maximum number of minutes allowed, eg. "my_jobqueue_runner_client --group
	// '%s' --deployment %s --server '%s' --domain %s --reserve_timeout %d
	// --max_mins %d". If you supply an empty string (the default), runner
	// clients will not be spawned; for any work to be done you will have to run
	// your runner client yourself manually.
	RunnerCmd string

	// Absolute path to the directory where the database should be saved. The
	// database is used to ensure no loss of added commands, to keep a permanent
	// history of all jobs completed, and to keep various stats, amongst other
	// things. The server also writes the lock file "<DBFile>.lock" next to the
	// directory, so the directory that contains it must be writable. A
	// database made by an older wr is a single file, which the server converts
	// to a directory on start, keeping the old file as
	// "<DBFile>.bolt-pre-<version>".
	DBFile string

	// Absolute path to the directory, or S3 prefix, where the database's files
	// should be backed up to. A backup made by an older wr is a single file,
	// which the server keeps as "<DBFileBackup>.bolt-pre-<version>" before it
	// first backs up.
	DBFileBackup string

	// Absolute path to where the server will store the authorization token
	// needed by clients to communicate with the server. Storing it in a file
	// could make using any CLI clients more convenient. The file will be
	// read-only by the user starting the server. The default of empty string
	// means the token is not saved to disk.
	TokenFile string

	// Absolute path to where CA PEM file is that will be used for
	// securing access to the web interface. If the given file does not exist,
	// a certificate will be generated for you at this path.
	CAFile string

	// Absolute path to where certificate PEM file is that will be used for
	// securing access to the web interface. If the given file does not exist,
	// a certificate will be generated for you at this path.
	CertFile string

	// Absolute path to where key PEM file is that will be used for securing
	// access to the web interface. If the given file does not exist, a
	// key will be generated for you at this path.
	KeyFile string

	// Domain that a generated CertFile should be valid for. If not supplied,
	// defaults to "localhost".
	//
	// When using your own CertFile, this should be set to a domain that the
	// certifcate is valid for, as when the server spawns clients, those clients
	// will validate the server's certifcate based on this domain. For the web
	// interface and REST API, it is up to you to ensure that your DNS has an
	// entry for this domain that points to the IP address of the machine
	// running your server.
	CertDomain string

	// If using a CertDomain, and if you have (or very soon will) set the domain
	// to point to the server's IP address, set this to true. This will result
	// in runner clients spawned by the server being told to access the server
	// at CertDomain (instead of the current IP address), which means if the
	// server's host is lost and you bring it back at a different IP address and
	// update the domain again, those clients will be able to reconnect and
	// continue running.
	DomainMatchesIP bool

	// AutoConfirmDead is the time that a spawned server must be considered
	// dead before it is automatically destroyed and jobs running on it are
	// confirmed lost. The default of 0 time disables automatic destruction.
	// Only relevant when using a scheduler that spawns servers on which to
	// execute jobs.
	AutoConfirmDead time.Duration

	// Name of the deployment ("development" or "production"); development
	// databases are deleted and recreated on start up by default.
	Deployment string

	// CIDR is the IP address range of your network. When the server needs to
	// know its own IP address, it uses this CIDR to confirm it got it correct
	// (ie. it picked the correct network interface). You can leave this unset,
	// in which case it will do its best to pick correctly. (This is only a
	// possible issue if you have multiple network interfaces.)
	CIDR string

	// UploadDir is the directory where files uploaded to the Server will be
	// stored. They get given unique names based on the MD5 checksum of the file
	// uploaded. Defaults to /tmp.
	UploadDir string

	// Logger is a logger object that will be used to log uncaught errors and
	// debug statements. "Uncought" errors are all errors generated during
	// operation that either shouldn't affect the success of operations, and can
	// be ignored (logged at the Warn level, and which is why the errors are not
	// returned by the methods generating them), or errors that could not be
	// returned (logged at the Error level, eg. generated during a go routine,
	// such as errors by the server handling a particular client request).
	// We attempt to recover from panics during server operation and log these
	// at the Crit level.
	//
	// If your logger is levelled and set to the debug level, you will also get
	// information tracking the inner workings of the server.
	//
	// If this is unset, nothing is logged (defaults to a logger using a
	// log15.DiscardHandler()).
	Logger log15.Logger

	// Timings optionally overrides the server's timing parameters. Any zero
	// field uses its package default. Mainly useful for testing (to speed
	// scenarios up) and lets independent servers run with different timings.
	Timings ServerTimings

	// dontWipeDevDB stops a development-deployment server wiping any existing
	// database on startup (production never wipes regardless). Only set by
	// tests that restart a server and want to keep its database.
	dontWipeDevDB bool

	// forceBackups enables database backups even for a development deployment
	// (production always backs up regardless). Only set by tests.
	forceBackups bool
}

// resolveServerLogger returns the logger to use for the server: the one
// configured (namespaced), or a new logger that discards everything if none
// was configured.
func resolveServerLogger(config ServerConfig) log15.Logger {
	if config.Logger == nil {
		// log debug statements and "harmless" errors not worth returning (or
		// not possible to return), along with panics, to a discarding logger
		logger := log15.New()
		logger.SetHandler(log15.DiscardHandler())

		return logger
	}

	return config.Logger.New()
}

// persistToken writes the auth token to tokenFile, doing nothing if tokenFile
// is empty.
func persistToken(tokenFile string, token []byte) error {
	if tokenFile == "" {
		return nil
	}

	return os.WriteFile(tokenFile, token, ownerReadWrite)
}

// joinStartupMessages combines the certificate message (if any) with the
// database startup message, separating them with a full stop when both are set.
func joinStartupMessages(certMsg, dbMsg string) string {
	switch {
	case certMsg == "":
		return dbMsg
	case dbMsg == "":
		return certMsg
	default:
		return certMsg + ". " + dbMsg
	}
}

// closeOnError calls closeFn (typically a deferred resource close) only when
// *errp is already non-nil, wrapping any close error into *errp under name so
// the original error is preserved.
func closeOnError(errp *error, name string, closeFn func() error) {
	if *errp == nil {
		return
	}

	if errc := closeFn(); errc != nil {
		*errp = fmt.Errorf("%w; %s close also failed: %w", *errp, name, errc)
	}
}

// ensureCertificates checks that the configured TLS cert/key files exist,
// generating self-signed ones rooted at certDomain if they don't. It returns a
// message describing any certificate that was created (empty if none was).
func ensureCertificates(config ServerConfig, certDomain string, serverLogger log15.Logger) (string, error) {
	if internal.CheckCerts(config.CertFile, config.KeyFile) == nil {
		return "", nil
	}

	// if not, generate our own
	err := internal.GenerateCerts(config.CAFile, config.CertFile, config.KeyFile, certDomain,
		internal.DefaultBitsForRootRSAKey, internal.DefualtBitsForServerRSAKey, crand.Reader, internal.DefaultCertFileFlags)
	if err != nil {
		serverLogger.Error("GenerateCerts failed", "err", err)

		return "", err
	}

	return "created a new key and certificate for TLS", nil
}

// prepareListener sets the command socket's receive options, verifies the
// certificates have not expired, and loads the TLS keypair and CA pool,
// returning the earliest certificate expiry time and the TLS config the eventual
// bind will use.
//
// It deliberately does NOT bind the port. Everything that can fail on bad input
// - an expired certificate, a mismatched keypair - fails here, fast, through
// Serve's error return, while the bind itself happens only when prior-state
// recovery ends and the server publishes its externally observable surface (spec
// E1).
func prepareListener(sock mangos.Socket, interruptTime time.Duration,
	caFile, certFile, keyFile string) (time.Time, *tls.Config, error) {
	// we open ourselves up to possible denial-of-service attack if a client
	// sends us tons of data, but at least the client doesn't silently hang
	// forever when it legitimately wants to Add() a ton of jobs
	// unlimited Recv() length
	if err := sock.SetOption(mangos.OptionMaxRecvSize, 0); err != nil {
		return time.Time{}, nil, err
	}

	// we'll wait ServerInterruptTime to recv from clients before trying again,
	// allowing us to check if signals have been passed
	if err := sock.SetOption(mangos.OptionRecvDeadline, interruptTime); err != nil {
		return time.Time{}, nil, err
	}

	// check certificate expiry, because everything breaks with generic errors
	// when it expires
	expiry, err := earliestCertExpiry(caFile, certFile)
	if err != nil {
		return time.Time{}, nil, err
	}

	tlsConfig, err := serverTLSConfig(caFile, certFile, keyFile)
	if err != nil {
		return time.Time{}, nil, err
	}

	return expiry, tlsConfig, nil
}

// earliestCertExpiry returns the sooner of the CA and server certificate expiry
// times, erroring if either has already expired or cannot be read.
func earliestCertExpiry(caFile, certFile string) (time.Time, error) {
	expiry, err := internal.CertExpiry(caFile)
	if err != nil {
		return time.Time{}, err
	}

	if time.Now().After(expiry) {
		return time.Time{}, internal.CertError{Type: internal.ErrExpiredCert, Path: caFile}
	}

	expiry2, err := internal.CertExpiry(certFile)
	if err != nil {
		return time.Time{}, err
	}

	if time.Now().After(expiry2) {
		return time.Time{}, internal.CertError{Type: internal.ErrExpiredCert, Path: certFile}
	}

	if expiry2.Before(expiry) {
		expiry = expiry2
	}

	return expiry, nil
}

// listenTLS makes the given socket listen for TLS-over-TCP connections on port,
// using the config prepareListener built.
func listenTLS(sock mangos.Socket, tlsConfig *tls.Config, port string) error {
	return sock.ListenOptions("tls+tcp://0.0.0.0:"+port, map[string]any{mangos.OptionTLSConfig: tlsConfig})
}

// currentServerIP determines the non-loopback IP address other machines should
// use to reach this server, honouring config.DomainMatchesIP.
func currentServerIP(config ServerConfig, serverLogger log15.Logger) (string, error) {
	if config.DomainMatchesIP {
		return config.CertDomain, nil
	}

	ip, err := internal.CurrentIP(config.CIDR)
	if err != nil {
		serverLogger.Error("getting current IP failed", "err", err)
	}

	if ip == "" {
		return "", Error{"Serve", "", ErrNoHost}
	}

	return ip, nil
}

// Serve is for use by a server executable and makes it serve clients on
// localhost at the configured port.
//
// It returns once startup has been validated and prior-state recovery has
// begun, which is BEFORE the server is reachable: the RPC listener, the web
// interface and the token file are published only when recovery ends, which
// takes as long as the recovered live jobs need (minutes, at scale). A caller
// that then talks to the server must wait on Serving() first; a Connect() before
// that gets ErrNoServer, exactly as it would against a manager that is simply
// down.
//
// On Linux it does reserve the configured ports first (bound but not
// listening, so a client's dial is still refused), so that a local client
// redialling the manager in the meantime cannot self-connect on one and keep
// the manager off it. If a port is still held from before, Serve waits: for up to 5s if
// something is listening there, when it fails saying the port is in use by
// another process, and for up to 90s if nothing is, which outlasts a
// self-connect's 60s TIME_WAIT.
//
// It returns a *Server that you will typically call Block() on to block until
// your executable receives a SIGINT or SIGTERM, or you call Stop(), at which
// point the queues will be safely closed (you'd probably just exit at that
// point).
//
// If it creates a database or recreates one from backup, and if it creates TLS
// certificates, it will say what it did in the returned msg string.
//
// The returned token must be provided by any client to authenticate. The server
// is a single user system, so there is only 1 token kept for its entire
// lifetime. If config.TokenFile has been set, the token will also be written to
// that file, potentially making it easier for any CLI clients to authenticate
// with this returned Server. If that file already exists prior to calling this,
// the token in that file will be re-used, allowing reconnection of existing
// clients if this server dies ungracefully.
//
// The possible errors from Serve() will be related to not being able to start
// up at the supplied address; errors encountered while dealing with clients are
// logged but otherwise ignored.
//
// It also spawns your runner clients as needed, running them via the configured
// job scheduler, using the configured shell. It determines the command line to
// execute for your runner client from the configured RunnerCmd string you
// supplied.
//
//nolint:gocyclo,funlen // entry point: sequential fallible setup + large Server literal, already split into helpers
func Serve(ctx context.Context, config ServerConfig) (s *Server, msg string, token []byte, err error) {
	config.DBFile, config.DBFileBackup = cleanStorePath(config.DBFile), cleanStorePath(config.DBFileBackup)
	serverLogger := resolveServerLogger(config)

	defer internal.LogPanic(ctx, "jobqueue serve", true)

	// optionally enable a profiling endpoint (off unless WR_PPROF_ADDR is set).
	// It is stored on the Server below and shut down in s.shutdown(); this defer
	// (via closeOnError, which no-ops unless err is set) only covers the
	// error-return paths before the Server is constructed, after which shutdown()
	// owns it, so the listener is never leaked.
	pprofServer := maybeStartPprofServer(ctx)

	defer func() {
		closeOnError(&err, "pprof", func() error {
			shutdownPprofServer(ctx, pprofServer)

			return nil
		})
	}()

	// resolve our timing parameters (config overrides, otherwise defaults)
	timings := config.Timings.withDefaults()

	// generate a secure token for clients to authenticate with
	token, err = generateToken(config.TokenFile)
	if err != nil {
		return s, msg, token, err
	}

	// check if the cert files are available
	caFile := config.CAFile
	certFile := config.CertFile
	keyFile := config.KeyFile

	certDomain := cmp.Or(config.CertDomain, localhost)

	certMsg, err := ensureCertificates(config, certDomain, serverLogger)
	if err != nil {
		return s, msg, token, err
	}

	// hold our ports from now until publication binds them, so no client
	// redialling us can self-connect on one and keep us off it.
	reservations, err := reserveServerPorts(ctx, config, timings.BindRetryBudget)
	if err != nil {
		return s, certMsg, token, err
	}

	defer func() {
		closeOnError(&err, "port reservations", func() error {
			reservations.release()

			return nil
		})
	}()

	// we need to persist stuff to disk, in the store in config.DBFile
	db, msg, err := openStore(ctx, storeConfig{
		dbFile: config.DBFile, dbBkFile: config.DBFileBackup, deployment: config.Deployment,
		wipeDevDB: !config.dontWipeDevDB, forceBackups: config.forceBackups,
	})
	msg = joinStartupMessages(certMsg, msg)

	if err != nil {
		return s, msg, token, err
	}

	db.setRecRounding(timings.RecSecRound, timings.RecMBRound)
	db.setReqStatRefreshInterval(timings.ReqStatRefreshInterval)

	defer func() { closeOnError(&err, "db", func() error { return db.close(ctx) }) }()

	// the startup sidecar is written from here on. Its removal belongs to
	// publication and to shutdown, so this defer covers only the paths where
	// neither runs: an error return from here on would otherwise leave the file
	// behind for the next reader (spec E4).
	startupStatus := newStartupStatusReporter(config.DBFile, serverLogger, db.upgradedOnOpen())

	defer func() {
		closeOnError(&err, "startup status", func() error {
			startupStatus.remove()

			return nil
		})
	}()

	sock, err := xrep.NewSocket()
	if err != nil {
		return s, msg, token, err
	}

	defer func() { closeOnError(&err, "socket", sock.Close) }()

	var (
		expiry    time.Time
		tlsConfig *tls.Config
	)

	expiry, tlsConfig, err = prepareListener(sock, timings.InterruptTime, caFile, certFile, keyFile)
	if err != nil {
		return s, msg, token, err
	}

	// serving will happen in a goroutine that will stop on SIGINT or SIGTERM,
	// or if something is sent on the stopSigHandling channel. The done channel
	// is used to report back to a user that called Block() when and why we
	// stopped serving. stopClientHandling is used to stop client handling at
	// the right moment during the shutdown process. To know when all the
	// goroutines we start actually finish, the shutdown process will check a
	// waitgroup as well.
	sigs := make(chan os.Signal, signalChanBuffer)
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM)

	stopSigHandling := make(chan bool, 1)
	stopClientHandling := make(chan bool)
	clientHandlingDone := make(chan struct{})
	done := make(chan error, 1)
	wg := waitgroup.New()

	// if we end up spawning clients on other machines, they'll need to know
	// our non-loopback ip address so they can connect to us
	//nolint:contextcheck // transitively calls internal.CurrentIP, a self-contained local-IP lookup with its own context
	ip, err := currentServerIP(config, serverLogger)
	if err != nil {
		return s, msg, token, err
	}

	// we will spawn runner clients via the requested job scheduler
	sch, err := scheduler.New(ctx, config.SchedulerName, config.SchedulerConfig)
	if err != nil {
		return s, msg, token, err
	}

	uploadDir := cmp.Or(config.UploadDir, defaultUploadDir)

	// our limiter will use a callback that gets group limits from our database
	l := limiter.New(db.retrieveLimitGroup)

	// bgCtx is the context the background goroutines (prior-state recovery,
	// the one-time complete-counter backfill and waitStatsReporter) observe;
	// shutdown cancels it via s.bgCancel so those goroutines abort promptly and
	// quietly rather than racing scheduler cleanup, DB close or queue destroy.
	bgCtx, bgCancel := context.WithCancel(ctx)

	s = &Server{
		ServerInfo: &ServerInfo{
			Addr:          ip + ":" + config.Port,
			Host:          certDomain,
			FQDN:          fqdn(ctx),
			Port:          config.Port,
			WebPort:       config.WebPort,
			PID:           os.Getpid(),
			Deployment:    config.Deployment,
			Scheduler:     config.SchedulerName,
			Mode:          ServerModeNormal,
			TouchInterval: timings.TouchInterval,
			RetryWait:     timings.RetryWait,
			RetryTime:     timings.RetryTime,
		},
		ServerVersions:            &ServerVersions{Version: ServerVersion, API: restAPIVersion},
		token:                     token,
		uploadDir:                 uploadDir,
		sock:                      sock,
		tlsConfig:                 tlsConfig,
		portReservations:          reservations,
		serving:                   make(chan struct{}),
		stopping:                  make(chan struct{}),
		startupStatus:             startupStatus,
		ch:                        new(codec.BincHandle),
		rpl:                       newRGToKeys(),
		depGroups:                 newDepGroupMembers(),
		limiter:                   l,
		db:                        db,
		pprofServer:               pprofServer,
		stopSigHandling:           stopSigHandling,
		stopClientHandling:        stopClientHandling,
		lostCleanupTokens:         make(chan struct{}, maxConcurrentLostCleanups),
		clientHandlingDone:        clientHandlingDone,
		done:                      done,
		wg:                        wg,
		bgWG:                      waitgroup.New(),
		bgCancel:                  bgCancel,
		up:                        true,
		scheduler:                 sch,
		previouslyScheduledGroups: make(map[string]*sgroup),
		wsconns:                   make(map[string]*websocket.Conn),
		statusCaster:              newCaster(true),
		badServerCaster:           newCaster(false),
		wsWriteMutexes:            make(map[string]*wsConnWriter),
		clientSubscriptions:       make(map[string]*serverSubscription),
		badServers:                make(map[string]*cloud.Server),
		schedCaster:               newCaster(false),
		schedIssues:               make(map[string]*schedulerIssue),
		recoveryPauseHook:         recoveryPauseHookForTest,
		timings:                   timings,
		itemTTR:                   timings.ItemTTR,
		lostJobCheckTimeout:       timings.LostJobCheckTimeout,
		lostJobCheckRetryTime:     timings.LostJobCheckRetryTime,
		confirmDeadLimiter:        make(chan struct{}, timings.ConfirmDeadConcurrency),
		runnerHolds:               newRunnerHolds(),
		warns:                     newWarnAggregator(warnAggregateInterval),
	}

	// the confirm-dead coordinator groups lost jobs' ssh checks by host; it needs
	// the fully-built Server, so it is wired up after the literal above.
	s.confirmDead = newConfirmDeadCoordinator(s)

	// before createQueue, so the queue's ready hook sees it for every item.
	s.setRC(config.RunnerCmd)

	s.startIdleSubscriptionSweep(ctx)

	// create the queue now (its ready-added callback, which recovery's enqueue
	// relies on, is registered here rather than in serveWebInterface, so it is
	// safe for recovery to run in the background below).
	s.createQueue(ctx)

	// wait for signal or s.Stop() and call s.shutdown(). (We don't use the
	// waitgroup here since we call shutdown, which waits on the group)
	certExpired := time.After(time.Until(expiry))

	// registered on bgWG before handleSignals starts, so a signal-driven
	// shutdown's wait on bgWG cannot come before this Add.
	go s.waitStatsReporter(bgCtx, archiveFoldReportInterval, s.bgWG.Add(1))

	go s.handleSignals(ctx, sigs, certExpired, stopSigHandling)

	// recover any prior incomplete jobs in the background, and publish the
	// externally observable surface (web interface, token file, RPC listener)
	// only when that recovery ends (spec E1). Nothing may serve a request before
	// the per-group live-member state exists, because a dep group the state has
	// not yet learned looks empty, and an empty seen group means satisfied - the
	// newly added job would be released ahead of its dependencies. We read the
	// prior jobs synchronously (a cheap live-job scan) so recoveryProgress's
	// total is known before the background goroutine runs, then re-enqueue them
	// in the goroutine. Recovery keeps the single-batch enqueue so AddMany
	// resolves dependencies within the one batch.
	if err = s.startPriorStateRecovery(bgCtx, ctx, config, db); err != nil {
		// the scan failed before the background goroutine (which would clear
		// the flag) was launched, so clear the recovering flag it set to avoid
		// leaving it stuck true (production die()s on this error, but keep it
		// clean). The stats reporter started above has to go too: it is
		// registered before handleSignals so cannot simply start after this
		// step, and nothing else would cancel bgCtx for a start that failed.
		s.finishRecovering()
		s.stopBackgroundStartupTasks()

		return s, msg, token, err
	}

	return s, msg, token, err
}

// serveWebInterface runs the server's HTTP web interface and REST API, starts
// the status broadcasters, and registers the scheduler callbacks, signalling
// ready once ServeTLS has had time to start.
//
// Publication calls it, so it runs only once prior-state recovery has ended
// (spec E1). Scheduler messages and bad-server updates raised before then are
// therefore DISCARDED rather than queued: the openstack implementation
// nil-checks both callbacks, caster.Broadcasting is a no-op and Send with no
// members drops. That is deliberate and harmless - nothing is watching the web
// interface during the window, since it is not up - but it is written down here
// rather than lost by accident (spec E3).
func (s *Server) serveWebInterface(ctx context.Context, config ServerConfig, httpAddr, certFile,
	keyFile string, wg *waitgroup.WaitGroup, wgk string, ready chan<- bool) {
	// log panics and die
	defer internal.LogPanic(ctx, "jobqueue web server", true)
	defer wg.Done(wgk)

	srv := &http.Server{Addr: httpAddr, Handler: s.newWebMux(ctx), ReadHeaderTimeout: httpReadHeaderTimeout}

	// bound here rather than by ListenAndServeTLS, so shutdown only waits on the
	// web port if this server really holds it.
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", httpAddr)

	s.portReservations.webHandedOver()

	if err != nil {
		clog.Error(ctx, "server web interface had problems", "err", err)
	} else {
		s.noteBound(config.WebPort)

		wgk2 := wg.Add(1)
		go s.runHTTPServer(ctx, srv, listener, certFile, keyFile, wg, wgk2)
	}

	s.httpServer = srv

	s.startBroadcasters(ctx, wg)

	s.scheduler.SetBadServerCallBack(ctx, func(server *cloud.Server) {
		s.handleBadServerUpdate(ctx, server, config.AutoConfirmDead)
	})

	s.scheduler.SetMessageCallBack(ctx, s.recordSchedulerMessage)

	// wait a while for ServeTLS() to start serving
	<-time.After(serverListenWait)

	ready <- true
}

// runHTTPServer serves the web interface over TLS until the server is shut
// down, logging any unexpected error.
func (s *Server) runHTTPServer(ctx context.Context, srv *http.Server, listener net.Listener, certFile,
	keyFile string, wg *waitgroup.WaitGroup, wgk string) {
	defer internal.LogPanic(ctx, "jobqueue web server listenAndServe", true)
	defer wg.Done(wgk)

	// ServeTLS leaves the listener open if it fails before serving, such as on
	// a bad certificate.
	defer func() { _ = listener.Close() }()

	errs := srv.ServeTLS(listener, certFile, keyFile)
	if errs != nil && !errors.Is(errs, http.ErrServerClosed) {
		clog.Error(ctx, "server web interface had problems", "err", errs)
	}
}

// newWebMux builds the HTTP request multiplexer for the web interface and REST
// API.
func (s *Server) newWebMux(ctx context.Context) *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/", webInterfaceStatic(ctx, s))
	mux.HandleFunc("/status_ws", webInterfaceStatusWS(ctx, s))
	mux.HandleFunc(restJobsEndpoint, restJobs(ctx, s))
	mux.HandleFunc(restWarningsEndpoint, restWarnings(ctx, s))
	mux.HandleFunc(restBadServersEndpoint, restBadServers(ctx, s))
	mux.HandleFunc(restFileUploadEndpoint, restFileUpload(ctx, s))
	mux.HandleFunc(restInfoEndpoint, restInfo(ctx, s))
	mux.HandleFunc(restVersionEndpoint, restVersion(ctx, s))

	return mux
}

// startBroadcasters launches the goroutines that broadcast bad-server and
// scheduler-issue updates to web interface clients.
func (s *Server) startBroadcasters(ctx context.Context, wg *waitgroup.WaitGroup) {
	wgk4 := wg.Add(1)

	go func() {
		defer internal.LogPanic(ctx, "jobqueue web server casting", true)
		defer wg.Done(wgk4)

		s.badServerCaster.Broadcasting(0)
	}()

	wgk5 := wg.Add(1)

	go func() {
		defer internal.LogPanic(ctx, "jobqueue web server scheduler casting", true)
		defer wg.Done(wgk5)

		s.schedCaster.Broadcasting(0)
	}()

	wgk6 := wg.Add(1)

	go func() {
		defer internal.LogPanic(ctx, "jobqueue web server status casting", true)
		defer wg.Done(wgk6)

		s.statusCaster.Broadcasting(0)
	}()
}

// serveClients launches numRPCReaders concurrent reader goroutines that admit
// client requests from the single command socket, and closes clientHandlingDone
// only once every reader has stopped, so waitForClientHandling still blocks
// until serving has fully stopped (spec B1). Concurrent RecvMsg() on this raw
// xrep socket is safe: mangos snapshots the shared recvQ channel under a brief
// lock and a Go channel receive delivers each message to exactly one reader, so
// distinct requests fan out to distinct readers without cross-talk, and each
// reply is routed by the message's own pipe-ID header (see reply/SendMsg).
func (s *Server) serveClients(ctx context.Context, sock mangos.Socket, wg *waitgroup.WaitGroup,
	wgk string, stopClientHandling <-chan bool, clientHandlingDone chan<- struct{}) {
	// log panics and die
	defer internal.LogPanic(ctx, "jobqueue serving", true)
	defer wg.Done(wgk)
	defer close(clientHandlingDone)

	n := numRPCReaders
	if n < 1 {
		n = 1
	}

	var readers sync.WaitGroup

	readers.Add(n)

	for range n {
		go s.serveClientsReader(ctx, sock, wg, &readers, stopClientHandling)
	}

	// block until every reader has exited (all observe the same closed
	// stopClientHandling), so clientHandlingDone (deferred above) closes only
	// after serving has fully stopped.
	readers.Wait()
}

// receiveClientMessage receives the next message from the command socket. It
// returns ok=false (logging unexpected errors) when no message was received.
func (s *Server) receiveClientMessage(ctx context.Context, sock mangos.Socket) (*mangos.Message, bool) {
	m, rerr := sock.RecvMsg()
	if rerr != nil {
		if !s.inShutdown() && !errors.Is(rerr, mangos.ErrRecvTimeout) {
			clog.Error(ctx, "Server socket Receive error", "err", rerr)
		}

		return nil, false
	}

	return m, true
}

// inShutdown reports whether the server is currently shutting down.
func (s *Server) inShutdown() bool {
	s.krmutex.RLock()
	defer s.krmutex.RUnlock()

	return s.killRunners
}

// dispatchClientRequest handles a single received client message, logging any
// error unless the server is shutting down.
func (s *Server) dispatchClientRequest(ctx context.Context, m *mangos.Message, wg *waitgroup.WaitGroup, wgk string) {
	// log panics and continue
	defer internal.LogPanic(ctx, "jobqueue server client handling", false)
	defer wg.Done(wgk)

	herr := s.handleRequest(ctx, m)
	if ServerLogClientErrors && herr != nil && !s.inShutdown() {
		logClientRequestError(ctx, herr)
	}
}

// handleSignals waits for an OS signal, certificate expiry, or s.Stop(), and
// shuts the server down with the appropriate reason. It returns once signal
// handling has been stopped.
func (s *Server) handleSignals(ctx context.Context, sigs chan os.Signal,
	certExpired <-chan time.Time, stopSigHandling <-chan bool) {
	// log panics and die
	defer internal.LogPanic(ctx, "jobqueue serving", true)

	select {
	case sig := <-sigs:
		var reason string

		switch sig {
		case os.Interrupt:
			reason = ErrClosedInt
		case syscall.SIGTERM:
			reason = ErrClosedTerm
		}

		s.shutdownIgnoringSignals(ctx, sigs, reason)
	case <-certExpired:
		s.shutdownIgnoringSignals(ctx, sigs, ErrClosedCert)
	case <-stopSigHandling: // s.Stop() causes this to be sent during s.shutdown(), which it calls
		signal.Stop(sigs)
	}
}

// recordBadServerState records or forgets a server based on its current bad
// state, scheduling dead-confirmation for newly bad servers. It returns
// skip=true when the change should not be broadcast (an already-destroyed
// server). Must be called with s.bsmutex held.
func (s *Server) recordBadServerState(ctx context.Context, server *cloud.Server, autoConfirmDead time.Duration) bool {
	if !server.IsBad() {
		delete(s.badServers, server.ID)

		return false
	}

	// double check that due to timing issues this server hasn't been destroyed,
	// which is not something to warn anyone about
	if server.Destroyed() {
		return true
	}

	s.badServers[server.ID] = server

	// arrange to confirm this dead after the configured time
	if autoConfirmDead > 0 {
		s.confirmServerDeadLater(ctx, server.ID, autoConfirmDead)
	}

	return false
}

// handleBadServerUpdate processes a scheduler callback about a (possibly) bad
// cloud server: it records or forgets the server, optionally schedules its
// confirmation as dead after autoConfirmDead, and broadcasts the change to the
// web interface.
func (s *Server) handleBadServerUpdate(ctx context.Context, server *cloud.Server, autoConfirmDead time.Duration) {
	s.bsmutex.Lock()
	skip := s.recordBadServerState(ctx, server, autoConfirmDead)
	s.bsmutex.Unlock()

	if !skip {
		s.badServerCaster.Send(&BadServer{
			ID:      server.ID,
			Name:    server.Name,
			IP:      server.IP,
			Date:    time.Now().Unix(),
			IsBad:   server.IsBad(),
			Problem: server.PermanentProblem(),
		})
	}
}

// confirmServerDeadAfter waits autoConfirmDead and, if the identified server is
// still bad for at least that long, destroys it, kills its jobs and clears the
// web interface warning about it.
func (s *Server) confirmServerDeadAfter(ctx context.Context, serverID string, autoConfirmDead time.Duration) {
	if confirmServerDeadHook != nil {
		confirmServerDeadHook()
	}

	timer := time.NewTimer(autoConfirmDead)
	defer timer.Stop()

	select {
	case <-s.stopping:
		return
	case <-timer.C:
	}
	s.bsmutex.Lock()
	defer s.bsmutex.Unlock()

	badServer, exists := s.badServers[serverID]
	if !exists || badServer.BadDuration() < autoConfirmDead {
		return
	}

	delete(s.badServers, serverID)

	waited := badServer.BadDuration()
	errd := badServer.Destroy(ctx)
	clog.Warn(ctx, "server destroyed after remaining bad for some time",
		"server", serverID, "waited", waited, "err", errd)

	serverIDs := map[string]bool{serverID: true}
	s.killJobsOnServers(ctx, serverIDs)

	if errd == nil {
		// make the message in the web interface about this server go away
		s.badServerCaster.Send(&BadServer{
			ID:      serverID,
			Name:    badServer.Name,
			IP:      badServer.IP,
			Date:    time.Now().Unix(),
			IsBad:   false,
			Problem: badServer.PermanentProblem(),
		})
	}
}

// recordSchedulerMessage records a scheduler issue message (incrementing its
// count if already seen) and broadcasts it to the web interface.
func (s *Server) recordSchedulerMessage(msg string) {
	s.simutex.Lock()

	si, existed := s.schedIssues[msg]
	if existed {
		si.LastDate = time.Now().Unix()
		si.Count++
	} else {
		si = &schedulerIssue{
			Msg:       msg,
			FirstDate: time.Now().Unix(),
			LastDate:  time.Now().Unix(),
			Count:     1,
		}
		s.schedIssues[msg] = si
	}
	s.simutex.Unlock()
	s.schedCaster.Send(si)
}

// recoverPriorJobs builds queue item definitions for jobs that were incomplete
// when a previous server instance stopped, and enqueues them. It is a no-op if
// there were no prior jobs.
func (s *Server) recoverPriorJobs(ctx context.Context, config ServerConfig, priorJobs []*Job) error {
	if len(priorJobs) == 0 {
		return nil
	}

	var (
		loginUser string
		ttd       time.Duration
	)

	if cloudConfig, ok := config.SchedulerConfig.(scheduler.CloudConfig); ok {
		// *** for server recovery purposes, which involves ssh'ing to existing
		// servers and monitoring them, we need to know the login username, but
		// we don't. The best we can do is hope the configured default username
		// is the right one
		loginUser = cloudConfig.GetOSUser()
		ttd = cloudConfig.GetServerKeepTime()
	}

	// every job's dependencies are resolved up front, from the store's
	// in-memory state, rather than per job below: on bbolt, resolving 150,472
	// of them one at a time cost production hundreds of thousands of read
	// transactions on a cold database (.docs/bugfixes/260825-2.md). The pass
	// was made separate then because the loop below calls the scheduler, which
	// could not run inside a bbolt read transaction.
	resolveStarted := time.Now()

	resolved, errd := s.db.resolveDependencies(ctx, priorJobs, s.depGroups)
	if errd != nil {
		return errd
	}

	clog.Warn(ctx, "recovering: resolved prior job dependencies", "jobs", len(resolved),
		"elapsed", time.Since(resolveStarted).Round(time.Millisecond))

	itemdefs := make([]*queue.ItemDef, 0, len(resolved))

	for _, recovered := range resolved {
		// abort promptly if shutdown cancelled us, before doing further
		// per-job scheduler.Recover work or the enqueue below (which would
		// otherwise race scheduler cleanup and queue destroy during shutdown).
		if err := ctx.Err(); err != nil {
			return err
		}

		itemdefs = append(itemdefs, s.recoveredItemDef(ctx, recovered, loginUser, ttd))
	}

	if err := ctx.Err(); err != nil {
		return err
	}

	enqueueStarted := time.Now()

	_, _, err := s.enqueueItems(ctx, itemdefs)

	clog.Warn(ctx, "recovering: enqueued prior jobs", "jobs", len(itemdefs),
		"elapsed", time.Since(enqueueStarted).Round(time.Millisecond))

	return err
}

// recoveredItemDef builds the queue item definition for a single recovered job
// from its already-resolved dependency keys, setting its start sub-queue based
// on the job's prior state and, for running jobs, re-incrementing limit groups
// and asking the scheduler to recover them.
func (s *Server) recoveredItemDef(ctx context.Context, recovered resolvedJob, loginUser string,
	ttd time.Duration) *queue.ItemDef {
	job := recovered.job

	// schedulerGroup is unexported, so it is not gob-serialised and comes back
	// empty on decode. For a recovered running job this must be recomputed from
	// the persisted Requirements+LimitGroups (exactly schedulerGroupSnapshot().
	// group, which matches the scheduler cmd identity recoverRunningJob uses), so
	// both this ItemDef's ReserveGroup and later accountForRunningJobs (which
	// reads job.schedulerGroup directly) bucket the job under its real group
	// rather than the empty group "" - otherwise the manager schedules empty-group
	// runners that immediately exit and never adds the running work to its real
	// group. Only jobs recovered into the run sub-queue need this here: they do
	// not enter ready, so the queue's ready hook (prepareForReady) does not
	// prepare them, whereas it prepares a recovered ready job as it is queued, as
	// it does any other item entering ready. Snapshot (RLock) and set (Lock) are
	// separate statements to avoid self-deadlock.
	intoRun := recoversIntoRun(job)
	if intoRun && job.getSchedulerGroup() == "" {
		group := job.schedulerGroupSnapshot().group
		job.setSchedulerGroup(group)
	}

	itemdef := &queue.ItemDef{
		Key: job.Key(), ReserveGroup: job.getSchedulerGroup(), Data: job,
		Priority: job.Priority, Delay: 0 * time.Second, TTR: s.itemTTRDuration(),
		Dependencies: recovered.deps,
	}

	s.recoverRerunMark(ctx, job, itemdef, intoRun)

	switch {
	case intoRun:
		itemdef.StartQueue = queue.SubQueueRun

		s.recoverRunningJob(ctx, job, loginUser, ttd)
		s.recoverRunnerHold(job)
	case job.State == JobStateBuried:
		itemdef.StartQueue = queue.SubQueueBury
	case job.State == JobStateSuspended:
		itemdef.StartQueue = queue.SubQueueSuspended
	default:
		// any other recovered state keeps the default start queue.
	}

	return itemdef
}

// recoverRunningJob re-increments a recovered running job's limit groups and
// asks the scheduler to recover the host it was running on.
func (s *Server) recoverRunningJob(ctx context.Context, job *Job, loginUser string, ttd time.Duration) {
	if len(job.LimitGroups) > 0 {
		if s.limiter.Increment(ctx, job.LimitGroups) {
			// (our note of incrementation done in the server that died is not
			//  stored in the db)
			job.noteIncrementedLimitGroups(job.LimitGroups)
		}
	}

	req := reqForScheduler(job.Requirements)

	scheduleCmd := s.groupToScheduleCmd(ctx, s.runnerCommand(), req.Stringify(), req)
	recoveredHost := &scheduler.RecoveredHostDetails{Host: job.Host, UserName: loginUser, TTD: ttd}

	errr := s.scheduler.Recover(ctx, scheduleCmd, req, recoveredHost)
	if errr != nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			clog.Debug(ctx, "recovery of an old cmd skipped during shutdown",
				"cmd", job.Cmd, "host", job.Host, "err", errr)
		} else {
			clog.Warn(ctx, "recovery of an old cmd failed", "cmd", job.Cmd, "host", job.Host, "err", errr)
		}
	}
}

// Block makes you block while the server does the job of serving clients. This
// will return with an error indicating why it stopped blocking, which will
// be due to receiving a signal or because you called Stop().
func (s *Server) Block() error {
	s.ssmutex.Lock()
	s.blocking = true
	s.ssmutex.Unlock()

	return <-s.done
}

// Stop will cause a graceful shut down of the server. Supplying an optional
// bool of true will cause Stop() to wait until all runners have exited and
// the server is truly down before returning.
func (s *Server) Stop(ctx context.Context, wait ...bool) {
	s.shutdown(ctx, ErrClosedStop, len(wait) == 1 && wait[0], true)
}

// Drain will stop the server spawning new runners and stop Reserve*() from
// returning any more Jobs. Once all current runners exit, we Stop().
func (s *Server) Drain(ctx context.Context) error {
	s.ssmutex.Lock()
	defer s.ssmutex.Unlock()

	if !s.up {
		return Error{"Drain", "", ErrNoServer}
	}

	if s.drain && s.ServerInfo.Mode == ServerModeDrain {
		return nil
	}

	s.drain = true
	s.ServerInfo.Mode = ServerModeDrain

	go s.waitForDrainComplete(ctx)

	return nil
}

// waitForDrainComplete polls until nothing is running (or the server is
// shutting down) and then Stop()s the server, waiting for runner clients to
// exit so the job scheduler is left clean.
func (s *Server) waitForDrainComplete(ctx context.Context) {
	defer internal.LogPanic(ctx, "jobqueue drain", true)

	ticker := time.NewTicker(drainPollInterval)
	defer ticker.Stop()

	for range ticker.C {
		// grab the queue under lock; shutdown() sets up false (and then nils q)
		// under the same lock, so if a shutdown has already begun we stop here
		// rather than racing its nil of s.q
		s.ssmutex.RLock()
		q := s.q
		up := s.up
		s.ssmutex.RUnlock()

		if !up || q == nil {
			return
		}

		// check our queue for things running, which is cheap
		if q.Stats().Running > 0 {
			continue
		}

		// now that we think nothing should be running, get Stop() to wait for
		// the runner clients to exit so the job scheduler will be nice and clean
		s.Stop(ctx, true)

		return
	}
}

// Pause is like Drain(), except that we don't Stop(). Returns true if we were
// not already paused.
func (s *Server) Pause() (bool, error) {
	s.ssmutex.Lock()
	defer s.ssmutex.Unlock()

	if !s.up {
		return false, Error{"Pause", "", ErrNoServer}
	}

	if s.drain {
		if s.ServerInfo.Mode == ServerModeDrain {
			return false, Error{"Pause", "", ErrBeingDrained}
		}
	}

	s.drain = true
	s.ServerInfo.Mode = ServerModePause
	s.pauseRequests++

	return s.pauseRequests == 1, nil
}

// Resume undoes Pause(). Does not return an error if we were not paused.
// If multiple pauses have been requested at once, actually does nothing until
// the number of resume requests matches the number of pauses.
// Returns true if actually resumed.
func (s *Server) Resume(ctx context.Context) (bool, error) {
	s.ssmutex.Lock()
	defer s.ssmutex.Unlock()

	if !s.up {
		return false, Error{"Resume", "", ErrNoServer}
	}

	if !s.drain {
		return false, nil
	}

	if s.ServerInfo.Mode == ServerModeDrain {
		return false, Error{"Resume", "", ErrBeingDrained}
	}

	s.pauseRequests--
	if s.pauseRequests > 0 {
		return false, nil
	} else if s.pauseRequests < 0 {
		s.pauseRequests = 0
	}

	s.drain = false
	s.ServerInfo.Mode = ServerModeNormal
	s.triggerReadyAddedCallback(ctx)

	return true, nil
}

// GetServerStats returns some simple live stats about what's happening in the
// server's queue.
func (s *Server) GetServerStats() *ServerStats {
	now := time.Now()

	stats := s.q.Stats()
	running, etc := s.runningCountAndETC(now)

	return &ServerStats{
		Delayed: stats.Delayed,
		Ready:   stats.Ready,
		Running: running,
		Buried:  stats.Buried,
		ETC:     etc.Truncate(time.Second).Sub(now.Truncate(time.Second)),
	}
}

// runningCountAndETC returns the number of running jobs and the latest time any
// of them is expected to finish (defaulting to now if none have a known end).
func (s *Server) runningCountAndETC(now time.Time) (int, time.Time) {
	running := 0
	etc := now

	for _, inter := range s.q.GetRunningData() {
		running++

		// work out when this Job is going to end, and update etc if later
		job, ok := inter.(*Job)
		if !ok {
			continue
		}

		job.RLock()

		if !job.StartTime.IsZero() && job.Requirements.Time.Seconds() > 0 {
			endTime := job.StartTime.Add(job.Requirements.Time)
			if endTime.After(etc) {
				etc = endTime
			}
		}

		job.RUnlock()
	}

	return running, etc
}

// BackupDB lets you do a manual live backup of the server's database to a given
// writer. Note that automatic backups occur to the configured location
// without calling this.
func (s *Server) BackupDB(w io.Writer) error {
	return s.db.backup(w)
}

// HasRunners tells you if there are currently runner clients in the job
// scheduler (either running or pending).
func (s *Server) HasRunners(ctx context.Context) bool {
	return s.scheduler.Busy(ctx)
}

// uploadFile uploads the given file data to the given path on the machine where
// the server process is running.
//
// If savePath is an empty string, the file is stored at a path based on the MD5
// checksum of the file data, rooted in the server's configured UploadDir. If it
// turns out such a file already exists, no error is generated. savePath can be
// prefixed with ~/ to have it saved relative to the server's home directory.
//
// Files stored will only be readable by the user that started the server.
//
// Note that this is only intended for a few small files, such as config files
// that need to be passed through to spawned cloud servers, when doing a cloud
// deployment.
//
// Returns the absolute path to the file that now contains the given file data.
func (s *Server) uploadFile(ctx context.Context, source io.Reader, savePath string) (string, error) {
	file, savePath, usedTempFile, err := s.openUploadDestination(ctx, savePath)
	if err != nil {
		return "", err
	}

	_, err = io.Copy(file, source)
	if err != nil {
		clog.Error(ctx, "uploadFile store file error", "err", err)

		if errc := file.Close(); errc != nil {
			clog.Warn(ctx, "uploadFile close file error", "err", errc)
		}

		return "", err
	}

	if errc := file.Close(); errc != nil {
		clog.Warn(ctx, "uploadFile close file error", "err", errc)
	}

	if usedTempFile {
		return s.finalizeTempUpload(ctx, savePath)
	}

	return savePath, nil
}

// openUploadDestination opens the file that uploaded data should be written to.
// If savePath is empty a temporary file is created under the server's upload
// directory (usedTempFile is then true and the returned path is its name);
// otherwise the chosen savePath (with ~/ expanded) is created, truncating any
// existing file so the upload replaces its content instead of overwriting only
// the start of it, and making it owner read/write only whatever its mode was.
func (s *Server) openUploadDestination(ctx context.Context, savePath string) (*os.File, string, bool, error) {
	if savePath == "" {
		file, tempPath, err := s.createUploadTempFile(ctx)

		return file, tempPath, true, err
	}

	savePath = internal.TildaToHome(savePath)

	//nolint:gosec // savePath is the destination an authenticated client deliberately chose to upload to
	if err := os.MkdirAll(filepath.Dir(savePath), ownerOnlyDir); err != nil {
		clog.Error(ctx, "uploadFile create directory error", "err", err)

		return nil, "", false, err
	}

	//nolint:gosec // savePath is the destination an authenticated client deliberately chose to upload to
	file, err := os.OpenFile(savePath, os.O_RDWR|os.O_CREATE|os.O_TRUNC, ownerReadWrite)
	if err != nil {
		clog.Error(ctx, "uploadFile create file error", "err", err)

		return nil, "", false, err
	}

	// OpenFile's mode only applies when it creates the file, so a file already
	// at savePath would keep its wider mode. Chmod before anything is written,
	// so nobody else can open it afterwards; a descriptor someone already had
	// open keeps working, since permissions are only checked on open.
	if err = file.Chmod(ownerReadWrite); err != nil {
		clog.Error(ctx, "uploadFile chmod file error", "err", err)

		if errc := file.Close(); errc != nil {
			clog.Warn(ctx, "uploadFile close file error", "err", errc)
		}

		return nil, "", false, err
	}

	return file, savePath, false, nil
}

// createUploadTempFile creates a temporary file in the server's upload
// directory, creating the directory first if necessary.
func (s *Server) createUploadTempFile(ctx context.Context) (*os.File, string, error) {
	if _, err := os.Stat(s.uploadDir); err != nil && os.IsNotExist(err) {
		if err = os.MkdirAll(s.uploadDir, ownerOnlyDir); err != nil {
			clog.Error(ctx, "uploadFile create directory error", "err", err)

			return nil, "", err
		}
	}

	file, err := os.CreateTemp(s.uploadDir, "file_upload")
	if err != nil {
		clog.Error(ctx, "uploadFile temp file create error", "err", err)

		return nil, "", err
	}

	return file, file.Name(), nil
}

// finalizeTempUpload renames the just-written temp file to a path based on the
// md5 checksum of its contents, returning the final path. If a file already
// exists at that path the temp file is removed instead.
func (s *Server) finalizeTempUpload(ctx context.Context, tempPath string) (string, error) {
	md5, err := internal.FileMD5(ctx, tempPath)
	if err != nil {
		clog.Error(ctx, "uploadFile md5 calculation error", "err", err)

		return "", err
	}

	dir, leaf := calculateHashedDir(s.uploadDir, md5)

	//nolint:gosec // dir is rooted in the server's configured UploadDir, named after an md5 hash
	if err = os.MkdirAll(dir, ownerOnlyDir); err != nil {
		clog.Error(ctx, "uploadFile create directory error", "err", err)

		return "", err
	}

	finalPath := path.Join(dir, leaf)
	if err = placeUploadedFile(ctx, tempPath, finalPath); err != nil {
		return "", err
	}

	return finalPath, nil
}

// placeUploadedFile moves tempPath to finalPath, unless a file already exists
// at finalPath, in which case tempPath is removed instead.
func placeUploadedFile(ctx context.Context, tempPath, finalPath string) error {
	//nolint:gosec // finalPath is rooted in the server's configured UploadDir, named after an md5 hash
	_, err := os.Stat(finalPath)
	if err == nil {
		// already exists, delete the temp file
		//nolint:gosec // tempPath is a temp file created under the server's UploadDir
		if errr := os.Remove(tempPath); errr != nil {
			clog.Warn(ctx, "uploadFile file removal error", "err", errr)
		}

		return nil
	}

	if !os.IsNotExist(err) {
		clog.Error(ctx, "uploadFile stat file error", "err", err)

		return err
	}

	//nolint:gosec // both paths are rooted in the server's configured UploadDir
	if err = os.Rename(tempPath, finalPath); err != nil {
		clog.Error(ctx, "uploadFile rename file error", "err", err)

		return err
	}

	return nil
}

// createQueue creates and stores a queue.Queue on the Server and sets up its
// callbacks.
func (s *Server) createQueue(ctx context.Context) {
	q := queue.New(ctx, serverQueueName)
	s.q = q

	// we set a callback for things entering this queue's ready sub-queue.
	// This function will be called in a go routine and receives a slice of
	// all the ready jobs. Based on the requirements, we add to each job a
	// schedulerGroup, which the runners we spawn will be able to pass to
	// Reserve() so that they run the correct jobs for the machine and
	// resource reservations the job scheduler will run them under. queue
	// package will only call this once at a time, so we don't need to worry
	// about locking across the whole function.
	q.SetReadyAddedCallback(func(_ string, allitemdata []any) {
		s.readyAddedCallback(ctx, q, allitemdata)
	})

	// every item is prepared as it enters ready, before any reserve can take
	// it; set before any item is added.
	q.SetReadyHook(s.prepareForReady)

	// we set a callback for things changing in the queue, which lets us
	// update the status webpage with the minimal work and data transfer
	q.SetChangedCallback(func(fromQ, toQ queue.SubQueue, data []any, seq uint64) {
		s.emitChangeCallbackTransition(ctx, fromQ, toQ, data, seq)
	})

	// we set a callback for running items that hit their ttr because the
	// runner died or because of networking issues: we keep them in the
	// running queue, but mark them up as having possibly failed, leaving it
	// up the user if they want to confirm the jobs are dead by killing
	// them or leaving them to spring back to life if not. If they already
	// killed it, however, we'll do normal releasing behaviour afterwards.
	q.SetTTRCallback(func(data any) queue.SubQueue {
		job := data.(*Job) //nolint:errcheck,forcetypeassert // queue only ever stores *Job

		return s.ttrCallback(ctx, job)
	})
}

// ttrCallback handles a running item hitting its TTR. A TTR-expired job is
// marked lost and kept in the run queue while its death is confirmed
// asynchronously; an on-time touch resets the TTR (via q.Touch), and a late
// touch clears the lost flag and recovers the job. Under socket saturation a
// touch RPC can be processed after the TTR deadline, so this callback can fire
// even for a still-alive, responsive runner. That is benign: a spuriously-lost
// job is parked in Run, is never re-reserved while its runner owns it, and its
// owner's successful archive is still accepted; a later touch clears the lost
// flag. A job that is already lost stays parked in the run queue (a touch will
// recover it, or the in-flight confirmation will kill it) without being
// re-marked or re-confirmed.
//
// Both a started-then-silent job and a reserved-but-never-started job whose TTR
// expires are handled the same way: marked lost and parked in Run, with death
// confirmed asynchronously via the runner's host+pid (recorded at reserve for
// the reserved-not-started case, spec C1/C2). We never requeue a
// reserved-not-started job on a StartTime.IsZero() proxy, so a live-but-
// backlogged runner's job is never re-reserved, while a genuinely dead runner's
// job is still reclaimed once confirmed dead; an old client (pid 0) is not
// confirmed dead and stays parked (a pid-0 job is never confirmed dead), recovering
// only when its Started/Touch finally drains. Only a released/finished item
// (job.Exited) awaiting its delay proceeds to the delay sub-queue.
func (s *Server) ttrCallback(ctx context.Context, job *Job) queue.SubQueue {
	job.Lock()

	// a job whose success is still being archived has run and must not run
	// again: it stays parked for the archive to remove. It is Exited, so without
	// this it would be taken for a released job below, and a commit that stalled
	// for longer than the TTR would hand it to a fresh runner.
	if job.archivePendingLocked() {
		job.Unlock()

		return queue.SubQueueRun
	}

	// a released/finished item awaiting its delay is not a live reservation; let
	// it proceed to the delay sub-queue as before.
	if job.Exited {
		sgroup := job.schedulerGroup
		job.Unlock()
		job.decrementLimitGroups(s.limiter)

		// the run leaves the run sub-queue here, so this gives back its runner;
		// a later archive of it finds it waiting and does not.
		s.decrementGroupCountLater(ctx, sgroup)

		return queue.SubQueueDelay
	}

	// a job whose reservation is still being handed out has a runner that has
	// not been given it yet, so it is not lost; handOutReservation restarts its
	// TTR once it is handed out.
	if job.handingOut {
		job.Unlock()

		return queue.SubQueueRun
	}

	// an already-lost job is left parked; its death is already being confirmed
	// and a touch will recover it, so we neither re-mark nor re-confirm it.
	if job.Lost {
		job.Unlock()

		return queue.SubQueueRun
	}

	job.Lost = true
	job.FailReason = FailReasonLost
	job.EndTime = time.Now()
	lostUpdate := jobUpdateFromLockedJob(job, JobStateLost)

	// a recovered running job (restored on restart) is confirm-checked for death
	// exactly like any other lost job: if its runner never reconnects it must be
	// reclaimed, not parked forever. The confirm-dead both-pid liveness check is
	// what preserves an unrecorded success - it will not declare the job dead
	// while its runner pid is still alive, so a slow/starved runner's command that
	// finished while the server was down still gets to report its archive.
	defer s.markJobLost(ctx, job, lostUpdate)

	return queue.SubQueueRun
}

// markJobLost records a running->lost transition for job (which must be locked;
// it is unlocked here) and asynchronously confirms whether the job is dead,
// killing or releasing it as appropriate. It runs as a deferred call from
// ttrCallback while the queue mutex is still held; ttrCallback has already
// established that the job was not already lost.
func (s *Server) markJobLost(ctx context.Context, job *Job, lostUpdate *JobUpdate) {
	killCalled := job.killCalled
	jobHost := job.Host
	jobPID := job.Pid
	jobRunnerPID := job.RunnerPid
	repGroup := job.RepGroup

	// pinned in the same breath as the decision, and carried to the kill; see pin
	// below. Its snapshot holds the key too, so Key()'s hash runs once, not twice.
	pin := job.pinBehavioursLocked()
	jobKey := pin.workSpace.key

	serverLostJobCheckTimeout, serverLostJobCheckRetryTime := s.lostJobCheckDurations()
	job.Unlock()

	// since our changed callback won't be called, record this running -> lost
	// transition through the single chokepoint: the web-UI status-count delta
	// (statusCaster derives the "+all+" aggregate from the contribution) and the
	// pre-built lost subscription update. Both run after job.Unlock while
	// queue.mutex is still held; neither statusCaster.Send nor the subscription
	// locks are ever taken before the queue lock.
	s.emitJobTransition(0,
		[]countContribution{{from: JobStateRunning, to: JobStateLost, repGroup: repGroup, n: 1}},
		func() { s.enqueueSubscriptionUpdate(lostUpdate, false) },
	)

	go s.confirmOrReleaseLostJob(ctx, lostJobDetails{
		key: jobKey, host: jobHost, pid: jobPID, runnerPid: jobRunnerPID, killCalled: killCalled, pin: pin,
		checkTimeout: serverLostJobCheckTimeout, checkRetryTime: serverLostJobCheckRetryTime,
	})
}

// lostJobDetails captures the fields a lost job's asynchronous confirmation
// needs, snapshotted while the job was locked.
type lostJobDetails struct {
	key            string
	host           string
	pid            int
	runnerPid      int
	killCalled     bool
	checkTimeout   time.Duration
	checkRetryTime time.Duration

	// lostFor is how long the job had been parked Lost when this snapshot was
	// taken, which is what the retry path's backstop uses to spot a wedged runner
	// (Job.lostForLocked measures it).
	//
	// It is meaningful ONLY on the value lostJobRetryCheck returns. Neither path
	// that ENQUEUES a check fills it in (markJobLost, and retryAfter's re-enqueue),
	// because the backstop deliberately reads the freshly re-measured value that
	// lostJobRetryCheck just returned rather than however long the check it is
	// retrying has been in flight. So do not read it off an enqueued check: there
	// it is always zero.
	lostFor time.Duration

	// pin is the lost RUN: its Behaviours and the state they must act on, taken when
	// the job was declared lost and carried to the kill rather than re-fetched,
	// because the job does not stand still for confirmJobDead's ssh round trip
	// (ServerLostJobCheckTimeout, 15s by default). See pinnedBehaviours.
	pin pinnedBehaviours
}

// confirmOrReleaseLostJob handles a lost job: if the user already called kill it
// is released back to the run queue; otherwise its death is confirmed (and it is
// then killed, or retried) via the confirm-dead coordinator, which GROUPS the ssh
// pid check(s) with other lost jobs on the same host so they share one connection
// instead of dialling one per check (see confirmdead.go). The coordinator
// preserves the both-pid liveness semantics and the retry/backstop cadence.
//
// It is given the lost RUN rather than the queue's *Job, which every run of the
// job shares: both branches check the job is still the pinned run first.
func (s *Server) confirmOrReleaseLostJob(ctx context.Context, d lostJobDetails) {
	if !d.killCalled {
		s.confirmDead.enqueue(ctx, d)

		return
	}

	defer internal.LogPanic(ctx, "jobqueue ttr callback releaseJob", true)

	// wait for the item to go back to run queue
	<-time.After(ttrReleaseWait)

	// no behaviours: the user asked for the job to stop, not for its work to be
	// swept. The wait is long enough for a different run to be under this key.
	if _, _, err := s.killRunningJob(ctx, d.key, &d.pin.run); err != nil {
		clog.Warn(ctx, "failed to release job after TTR", "err", err)
	}
}

// readyAddedCallback is the queue's ready-added callback: it groups the ready
// jobs by scheduler group and, if a runner command is configured, schedules
// runners for each group. The queue calls this one at a time.
func (s *Server) readyAddedCallback(ctx context.Context, q *queue.Queue, allitemdata []any) {
	defer internal.LogPanic(ctx, "jobqueue ready added callback", true)

	clog.Debug(ctx, "rac started")
	defer clog.Debug(ctx, "rac finished")

	s.ssmutex.RLock()

	if s.drain || !s.up {
		s.ssmutex.RUnlock()

		return
	}

	s.ssmutex.RUnlock()

	rc := s.runnerCommand()

	groups := s.buildSchedulerGroups(ctx, q, allitemdata, rc)

	// We build scheduler groups above regardless (so ready jobs' requirements
	// and reserve groups pick up newer learned values), but we do NOT dispatch
	// runners for new work while background prior-state recovery is still
	// running (spec B1): recovered running jobs have not yet been fully
	// re-accounted in the scheduler, so scheduling now could overcommit
	// resources those recovered runners still occupy. When recovery finishes
	// it re-triggers this callback (see recoverInBackground), so these ready
	// jobs are then scheduled against capacity that includes the recovered
	// running jobs.
	if rc != "" && !s.isRecovering() {
		s.scheduleGroupRunners(ctx, q, groups)
	}
}

// buildSchedulerGroups calculates, sets and counts the ready jobs by scheduler
// group, updating each schedulable job's requirements and (when rc is set) its
// scheduler group, while respecting limit-group capacities.
//
// It bounds a rac cycle's EXPENSIVE per-job work (prepareReadyJob: requirement
// recompute + q.SetReserveGroup) by the SCHEDULABLE count, not the ready-backlog
// size: a cheap O(backlog) pre-pass snapshots every ready job, then the expensive
// work runs only for the jobs a priority-fair, limit-group-budgeted selection can
// actually schedule this cycle. The limit-blocked remainder is recorded as skipped
// (cheaply), keeping it accounted so a later completion re-triggers the callback
// (decrementGroupCount / hasSkippedScheduledGroups) and schedules it then; a
// deferred job keeps the reserve group the queue's ready hook gave it as it became
// ready, so it stays reservable meanwhile, unless its ReqGroup has learned other
// values since, when it is recomputed and regrouped (see recordSkippedReadyJob).
func (s *Server) buildSchedulerGroups(ctx context.Context, q *queue.Queue,
	allitemdata []any, rc string) map[string]*sgroup {
	groups := make(map[string]*sgroup)
	reqGroupToReqs := make(map[string]*scheduler.Requirements)

	// reset the inert rac-scan-work counter (see Server.racScanWork); prepareReadyJob
	// increments it, so it measures only the expensive per-job work done below.
	s.racScanWork.Store(0)

	// cheap O(backlog) pre-pass: snapshot every ready job WITHOUT the expensive
	// prepareReadyJob work, so we can decide which jobs are schedulable this cycle
	// before spending that work only on them.
	candidates := s.snapshotReadyJobs(allitemdata)

	if rc == "" {
		// no runner command: we schedule nothing (and return empty groups), but
		// still (re)compute every ready job's requirements so scheduling and
		// learning see up-to-date values. prepareReadyJob leaves the scheduler and
		// reserve group untouched when rc is empty.
		items := newRACReadyItems(q, candidates)

		for i := range candidates {
			s.prepareReadyJob(ctx, items, i, rc, reqGroupToReqs)
		}

		return groups
	}

	s.scheduleReadyJobsByPriority(ctx, q, groups, candidates, rc, reqGroupToReqs)

	return groups
}

// recommendedReqForGroup returns the recommended requirements for reqGroup,
// using and populating the per-cycle cache, which it fills from the db's
// learned-requirement cache: a ReqGroup is loaded from the database only when
// its values may have changed and its refresh is due. A nil entry means none
// were ever loaded: a first load is in flight elsewhere, or every load so far
// failed; a failed later load keeps the last loaded values.
func (s *Server) recommendedReqForGroup(reqGroup string,
	cache map[string]*scheduler.Requirements) *scheduler.Requirements {
	if rec, existed := cache[reqGroup]; existed {
		return rec
	}

	recommendedReq := s.db.refreshReqGroupRecs(reqGroup)

	cache[reqGroup] = recommendedReq

	return recommendedReq
}

// scheduleGroupRunners adds running jobs into the group counts, unschedules
// groups no longer needed, schedules runners for the current groups, and
// arranges for the ready-added callback to fire again later. Only called when a
// runner command is configured.
func (s *Server) scheduleGroupRunners(ctx context.Context, q *queue.Queue, groups map[string]*sgroup) {
	for name, group := range groups {
		clog.Debug(ctx, "rac saw ready jobs", "group", name, "count", group.count, "limitskipped", group.skipped)
	}

	s.psgmutex.Lock()
	s.accountForRunningJobs(q, groups)
	s.unscheduleUnneededGroups(ctx, groups)

	// schedule runners for each group in the job scheduler
	for name, group := range groups {
		s.scheduleGroup(ctx, name, group)
	}
	s.psgmutex.Unlock()

	s.scheduleRACRecheck(ctx, q)
}

// scheduleGroup records group as previously scheduled and asynchronously
// schedules its runners against a snapshot of the group. It does NOT hold the
// sgroup lock across scheduleRunners: the external scheduler command (eg. bsub)
// can be slow, and holding the sgroup write lock across it would block
// concurrent count decrements and skip checks (which take the sgroup RLock while
// holding s.psgmutex), deadlocking the archive/scheduling paths. The real group
// stays in previouslyScheduledGroups so decrementGroupCount/hasSkips operate on
// it normally; scheduling correctness for the same cmd is preserved by the
// scheduler's own per-cmd coalescing. Must be called with s.psgmutex held.
func (s *Server) scheduleGroup(ctx context.Context, name string, group *sgroup) {
	if group.count <= 0 {
		clog.Debug(ctx, "rac scheduling no jobs", "group", name, "count", group.count, "limitskipped", group.skipped)
	} else {
		clog.Debug(ctx, "rac scheduling jobs", "group", name, "count", group.count, "limitskipped", group.skipped)
	}

	s.previouslyScheduledGroups[name] = group

	s.scheduleRunnersAsync(ctx, group.snapshot())
}

// accountForRunningJobs adds currently running jobs into the group counts so
// scheduling accounts for them, then caps each limit group's summed request at its
// limit (capGroupCountsToLimits).
//
// Reserves do not wait for a rac cycle, so a job counted from the cycle's ready
// snapshot may since have been reserved, and its run may even have ended. So, as
// of the same moment it gets the running jobs, it takes out of the counts each
// counted job that has left ready since the snapshot: one still running is then
// counted once, as running, and one whose run ended is not counted at all.
//
// As each running job is added, it also raises its group's priority to the max of
// its ready jobs' and running jobs' priorities, so the group's priority reflects
// BOTH its ready and its running work. This matters because the cap trims
// lower-priority groups first: without it, a group that exists ONLY because of its
// running jobs (created by groupForRunningJob) would keep priority 0 and be trimmed
// ahead of a genuinely lower-priority sibling, wrongly dropping the higher-priority
// work's runners.
//
// Must be called with s.psgmutex held. The groups are still private to this rac
// cycle (not yet published to previouslyScheduledGroups), so their fields are
// mutated without the per-sgroup lock, as elsewhere in the build/account path.
func (s *Server) accountForRunningJobs(q *queue.Queue, groups map[string]*sgroup) {
	for _, inter := range runningDataUncountingLeftReady(q, groups) {
		job, ok := inter.(*Job)
		if !ok {
			continue
		}

		job.RLock()
		schedulerGroup := job.schedulerGroup
		priority := job.Priority
		job.RUnlock()

		group, set := groups[schedulerGroup]
		if !set {
			group = s.groupForRunningJob(schedulerGroup, job)
			groups[schedulerGroup] = group
		}

		group.count++

		if priority > group.priority {
			group.priority = priority
		}
	}

	s.capGroupCountsToLimits(groups)
}

// groupForRunningJob returns the sgroup a running job belongs to, reusing a
// previously scheduled group's requirements (and priority) if known, otherwise
// building a new group from the job's own requirements and priority. Seeding the
// priority from the job (rather than leaving it at 0) is what lets a running-only
// group be ordered correctly against its siblings when the cap has to trim (see
// accountForRunningJobs / trimGroupsToLimit).
func (s *Server) groupForRunningJob(schedulerGroup string, job *Job) *sgroup {
	if prev, set := s.previouslyScheduledGroups[schedulerGroup]; set {
		return prev.clone(0)
	}

	// this can happen if a newly added job is reserved the moment it is added,
	// so it becomes running before being processed by this rac
	job.Lock()
	defer job.Unlock()

	return &sgroup{
		name:     schedulerGroup,
		req:      job.Requirements.Clone(),
		priority: job.Priority,
	}
}

// unscheduleUnneededGroups asynchronously unschedules any previously scheduled
// groups that are no longer in groups. Must be called with s.psgmutex held.
func (s *Server) unscheduleUnneededGroups(ctx context.Context, groups map[string]*sgroup) {
	for name, group := range s.previouslyScheduledGroups {
		if _, needed := groups[name]; needed {
			continue
		}

		wgk := s.wg.Add(1)

		go func(group *sgroup) {
			defer internal.LogPanic(ctx, "jobqueue unschedule runners", true)
			defer s.wg.Done(wgk)

			clog.Debug(ctx, "rac unscheduling uneeded group", "group", group.name)
			s.scheduleRunners(ctx, group.clone(0))
		}(group.clone(0))

		delete(s.previouslyScheduledGroups, name)
		clog.Debug(ctx, "rac deleted previous unneeded group", "group", name)
	}
}

// scheduleRACRecheck ensures the ready-added callback fires again after
// CheckRunnerTime, in case spawned runners die or exit without new jobs being
// added.
func (s *Server) scheduleRACRecheck(ctx context.Context, q *queue.Queue) {
	s.racmutex.Lock()
	defer s.racmutex.Unlock()

	if s.racChecking {
		if !s.racCheckTimer.Stop() {
			<-s.racCheckTimer.C
		}

		s.racCheckTimer.Reset(s.timings.CheckRunnerTime)

		return
	}

	s.racCheckTimer = time.NewTimer(s.timings.CheckRunnerTime)

	wgk := s.wg.Add(1)

	go s.waitThenRecheckRAC(ctx, q, wgk)

	s.racChecking = true
}

// waitThenRecheckRAC waits for the RAC re-check timer (or server shutdown) and,
// if there are still ready jobs, re-triggers the ready-added callback.
func (s *Server) waitThenRecheckRAC(ctx context.Context, q *queue.Queue, wgk string) {
	defer internal.LogPanic(ctx, "jobqueue rac checking", true)
	defer s.wg.Done(wgk)

	select {
	case <-s.racCheckTimer.C:
	case <-s.stopClientHandling:
		return
	}

	s.racmutex.Lock()
	s.racChecking = false
	stats := q.Stats()

	if stats.Ready > 0 {
		s.racmutex.Unlock()
		s.triggerReadyAddedCallback(ctx)
	} else {
		s.racmutex.Unlock()
	}
}

// enqueueItems adds new items to a queue, for when we have new jobs to handle.
func (s *Server) enqueueItems(ctx context.Context, itemdefs []*queue.ItemDef) (added, dups int, err error) {
	readyJobs := readyItemDefJobs(itemdefs)
	s.db.warmReqGroupRecs(readyJobs)
	s.prepareBeforeQueueing(readyJobs)

	added, dups, err = s.q.AddMany(ctx, itemdefs)
	if err != nil {
		return added, dups, err
	}

	s.recordRepGroupKeys(itemdefs)

	return added, dups, err
}

// recordRepGroupKeys adds each item's RepGroup->key mapping to the lookup and
// then remembers each as a subscription key.
func (s *Server) recordRepGroupKeys(itemdefs []*queue.ItemDef) {
	s.recordJobRepGroupKeys(itemDefJobs(itemdefs))
}

// prepareInputJobs locks and initialises each input job (env key, retry count,
// scheduler group, bsub id and user-specified limit groups), returning the
// limit groups to store and the set of input job keys.
//
// It is also where a job loses any cleanup behaviour it could never carry out
// (see Job.dropImpossibleCleanups). Every job a client adds passes through here,
// whichever add variant it used, so a Job constructed by hand and handed to
// Client.Add cannot store one either.
func (s *Server) prepareInputJobs(inputJobs []*Job, envkey string,
	rcSet bool) (map[string]*limiter.GroupData, map[string]bool) {
	limitGroups := make(map[string]*limiter.GroupData)
	inputJobKeys := make(map[string]bool, len(inputJobs))

	for _, job := range inputJobs {
		job.Lock()
		job.EnvKey = envkey
		// only the manager may mark a job to run again (see running_dependent.go),
		// or say which runner reservation came first (see moved_on_runner.go).
		job.RerunAfterRun = false
		job.RunnerReservation = 0
		// nor say whose reports of its runs it applied (see Job.ReleasedBy).
		job.ReleasedBy = nil
		// nor say when it will be ready, which is only for the jobs clients are
		// sent, never stored.
		job.ReadyTime = time.Time{}

		job.dropImpossibleCleanups()

		job.UntilBuried = initialUntilBuried(job.Retries)
		if rcSet {
			job.schedulerGroup = job.generateSchedulerGroup(job.Requirements)
		}

		if job.BsubMode != "" {
			job.BsubID = atomic.AddUint64(&BsubID, 1)
		}

		if len(job.LimitGroups) > 0 {
			s.handleUserSpecifiedJobLimitGroups(job, limitGroups)
		}

		inputJobKeys[job.Key()] = true

		job.Unlock()
	}

	return limitGroups, inputJobKeys
}

// createJobs creates new jobs, adding them to the database and the in-memory
// queue. It returns 2 errors; the first is one of our Err constant strings,
// the second is the actual error with more details.
func (s *Server) createJobs(
	ctx context.Context,
	inputJobs []*Job,
	envkey string,
	ignoreComplete bool,
) (added int, dups DuplicateBreakdown, warnings AddWarnings, srerr string, qerr error) {
	rcSet := s.runnerCommand() != ""

	inputJobs, queuedDups, newRepGroupDups := s.jobsNotAlreadyQueued(inputJobs, ignoreComplete)

	// create itemdefs for the jobs
	limitGroups, inputJobKeys := s.prepareInputJobs(inputJobs, envkey, rcSet)

	err := s.storeLimitGroups(limitGroups)
	if err != nil {
		return added, dups, warnings, ErrDBError, err
	}

	// keep an on-disk record of these new jobs; we sacrifice a lot of speed by
	// waiting on this database write to persist to disk. The alternative would
	// be to return success to the client as soon as the jobs were in the in-
	// memory queue, then lazily persist to disk in a goroutine, but we must
	// guarantee that jobs are never lost or a workflow could hopelessly break
	// if the server node goes down between returning success and the write to
	// disk succeeding. (If we don't return success to the client, it won't
	// Remove the job that created the new jobs from the queue and when we
	// recover, at worst the creating job will be run again - no jobs get lost.)
	//
	// Until it has given the live dependents it reads their new dependencies, it
	// guards them (see running_dependent.go).
	guard := s.db.registerRerunGuard()
	defer s.db.releaseRerunGuard(guard)

	storing := time.Now()
	stored, err := s.db.storeNewJobsGuarded(ctx, inputJobs, ignoreComplete, guard)

	s.waitStats.add.observe(time.Since(storing))

	stored.dependents.guard = guard

	jobsToQueue, jobsToUpdate, dups := stored.jobsToQueue, stored.dependents.jobs, stored.alreadyAdded
	if err != nil {
		return added, dups, warnings, ErrDBError, err
	}

	if newJobsStoredErrHook != nil {
		if err = newJobsStoredErrHook(); err != nil {
			return added, dups, warnings, ErrDBError, err
		}
	}

	if err = s.recordQueuedRepGroups(ctx, newRepGroupDups); err != nil {
		return added, dups, warnings, ErrDBError, err
	}

	// any of these may be a job being brought back while its archive cleans up,
	// jobsToUpdate through updateLiveDependents finding it archived.
	broughtBack := jobKeys(jobsToQueue, jobsToUpdate)
	s.holdBringBacks(broughtBack)

	defer s.releaseBringBacks(ctx, broughtBack)

	s.updateDepGroupMembershipForNewJobs(ctx, jobsToQueue)

	itemdefs := s.itemDefsForNewJobs(jobsToQueue, inputJobKeys, &warnings)

	added, dups.Queued, srerr, qerr = s.queueNewJobItems(ctx, stored.dependents, itemdefs, ignoreComplete, queuedDups)

	return added, dups, warnings, srerr, qerr
}

// itemDefsForNewJobs builds the queue item definitions for the jobs returned by
// storeNewJobsGuarded, recording in warnings any never-seen dependency groups
// referenced by the originally input jobs.
func (s *Server) itemDefsForNewJobs(jobsToQueue []*Job,
	inputJobKeys map[string]bool, warnings *AddWarnings) []*queue.ItemDef {
	// now that jobs are in the db we can get dependencies fully, so now we can
	// build our itemdefs *** we really need to test for cycles, because if the
	// user creates one, we won't let them delete the bad jobs!
	// storeNewJobsGuarded() returns jobsToQueue, which is all of cr.Jobs that
	// it actually stored (excluding any ignored for being complete already)
	// plus any previously Archive()d jobs that were resurrected because of one
	// of their DepGroup dependencies being in cr.Jobs
	var itemdefs []*queue.ItemDef

	warningDepGroups := make(map[string]bool)

	for _, job := range jobsToQueue {
		deps, waitingForDepGroups, err := job.Dependencies.dependencyKeys(s.db, s.depGroups)
		if err != nil {
			// srerr/qerr are unconditionally overwritten by
			// updateJobDependencies below, so there is nothing to record here
			// beyond stopping the loop.
			break
		}

		job.setWaitingForDepGroups(waitingForDepGroups)

		if inputJobKeys[job.Key()] {
			collectStrings(waitingForDepGroups, warningDepGroups)
		}

		itemdefs = append(itemdefs, &queue.ItemDef{
			Key: job.Key(), ReserveGroup: job.getSchedulerGroup(), Data: job,
			Priority: job.Priority, Delay: 0 * time.Second, TTR: s.itemTTRDuration(),
			Dependencies: deps,
		})
	}

	warnings.NeverSeenDepGroups = sortedStringSet(warningDepGroups)

	return itemdefs
}

// queueNewJobItems updates dependencies of existing jobs, replaces any live
// rerun items, and enqueues the new item definitions, returning the counts of
// jobs added and duplicated plus any error.
func (s *Server) queueNewJobItems(ctx context.Context, dependents liveDependents, itemdefs []*queue.ItemDef,
	ignoreComplete bool, queuedDups int) (added, dups int, srerr string, qerr error) {
	resurrected, srerr, qerr := s.updateJobDependencies(ctx, dependents)

	var replaced, marked int
	if qerr == nil {
		// before replaceLiveRerunItems takes the item defs of live reruns away
		// from enqueueItems' warm.
		s.db.warmReqGroupRecs(itemDefJobs(itemdefs))

		itemdefs, replaced, qerr = s.replaceLiveRerunItems(ctx, itemdefs, ignoreComplete)
	}

	if qerr == nil {
		itemdefs, marked, qerr = s.rerunArchivingItems(ctx, itemdefs)
		itemdefs = append(itemdefs, resurrected...)
	}

	// if anything has gone wrong up to here, the error is an internal one and
	// nothing more gets queued
	if qerr != nil {
		return added, dups, ErrInternalError, qerr
	}

	// add the jobs to the in-memory job queue
	added, dups, qerr = s.enqueueItems(ctx, itemdefs)
	dups += queuedDups
	added += replaced + marked

	if qerr != nil {
		srerr = ErrInternalError
	}

	return added, dups, srerr, qerr
}

// handleUserSpecifiedJobLimitGroups takes limit groups on a job that may have
// been specified like name:limit, and fixes them to remove the limit suffix,
// dedup and sort the groups, and fill in your supplied limitGroups map with the
// latest limit on groups, if any were specified. You should hold the lock on
// the Job before calling this.
func (s *Server) handleUserSpecifiedJobLimitGroups(job *Job, limitGroups map[string]*limiter.GroupData) {
	displayByName := make(map[string]string, len(job.LimitGroups))

	// remove limit suffixes and remember the last limit per group specified
	for i, group := range job.LimitGroups {
		name, limit := s.splitSuffixedLimitGroup(group)
		displayByName[name] = group

		if limit != nil {
			job.LimitGroups[i] = name
			limitGroups[name] = limit
		}
	}

	// because these later become part of scheduler groups names, store
	// them in sorted order, with no duplicates
	if len(job.LimitGroups) > 1 {
		job.LimitGroups = internal.DedupSortStrings(job.LimitGroups)
	}

	job.LimitGroupsForDisplay = make([]string, 0, len(job.LimitGroups))
	for _, group := range job.LimitGroups {
		job.LimitGroupsForDisplay = append(job.LimitGroupsForDisplay, displayByName[group])
	}

	// LimitGroups is an input of the memoised derived scheduler-group strings
	// (jobDerived), and we may have just rewritten it, so they must be recomputed.
	job.invalidateDerivedLocked()
}

// storeLimitGroups calls db.storeLimitGroups() and handles updating the
// in-memory representation of the groups.
//
// Only the groups the database reports as changed (which includes those stored
// for the first time) or removed are given to the limiter, by
// applyStoredLimitGroups. A limit the database already held needs no update.
func (s *Server) storeLimitGroups(limitGroups map[string]*limiter.GroupData) error {
	if len(limitGroups) == 0 {
		return nil
	}

	changed, removed, err := s.db.storeLimitGroups(limitGroups)
	if err != nil {
		return err
	}

	if limitGroupsStoredHook != nil {
		limitGroupsStoredHook()
	}

	if len(changed) == 0 && len(removed) == 0 {
		return nil
	}

	return s.applyStoredLimitGroups(append(changed, removed...))
}

// updateJobDependencies is used by queueNewJobItems to handle the jobsToUpdate
// from storeNewJobsGuarded(). These are those jobs currently in the queue that
// need their dependencies updated because they just changed when we stored the
// jobs. It returns the item definitions of any that left the queue, archived,
// since storeNewJobsGuarded read them, and so must be queued to run again (see
// running_dependent.go).
// The modify path does not come through here: db.modifyLiveJobs() returns no
// jobsToQueue/jobsToUpdate, so it never refreshes a group's waiters this way.
func (s *Server) updateJobDependencies(ctx context.Context, dependents liveDependents) (
	resurrected []*queue.ItemDef, srerr string, qerr error,
) {
	if dependencyUpdatesHook != nil {
		dependencyUpdatesHook()
	}

	updates, qerr := s.gatherDependencyUpdates(dependents.jobs)
	if qerr != nil {
		return nil, ErrDBError, qerr
	}

	resurrected, qerr = s.updateLiveDependents(ctx, updates, dependents.wasPutBack)

	return resurrected, "", qerr
}

// jobDependencyUpdate holds a job's freshly computed dependencies, ready to be
// applied to the queue.
type jobDependencyUpdate struct {
	job                 *Job
	deps                []string
	waitingForDepGroups []string
}

// gatherDependencyUpdates recomputes each job's incomplete dependencies.
func (s *Server) gatherDependencyUpdates(jobs []*Job) ([]jobDependencyUpdate, error) {
	updates := make([]jobDependencyUpdate, 0, len(jobs))

	for _, job := range jobs {
		deps, waitingForDepGroups, err := job.Dependencies.dependencyKeys(s.db, s.depGroups)
		if err != nil {
			return updates, err
		}

		updates = append(updates, jobDependencyUpdate{job: job, deps: deps, waitingForDepGroups: waitingForDepGroups})
	}

	return updates, nil
}

// mintRunToken hands out the identity of one run of one job; see runToken.
func (s *Server) mintRunToken() runToken {
	return runToken(s.lastRunToken.Add(1))
}

// killLostJobAndTriggerBehaviours releases the lost RUN whose behaviours d
// carries and, only if it really released that run, triggers them, logging any
// problems. killLostRun refuses a job that is no longer that run, so the
// behaviours never fire against a job that may still be RUNNING: killJob reports
// success without releasing anything when the job is not lost, and acting on
// that swept the working directory of a live job while its runner was still
// writing to it. A refused run's workspace is left behind, which is the safe way.
func (s *Server) killLostJobAndTriggerBehaviours(ctx context.Context, d lostJobDetails) {
	if lostJobDeadCheckedHook != nil {
		lostJobDeadCheckedHook()
	}

	released, errk := s.killLostRun(ctx, d.pin)
	if errk != nil {
		clog.Warn(ctx, "failed to kill a job after TTR", "err", errk)
	}

	if lostJobKilledHook != nil {
		lostJobKilledHook(released)
	}

	if !released {
		clog.Info(ctx, "did not kill a job confirmed dead, because the job has moved on "+
			"to another run, was released by another route, or its success is being saved", "key", d.key)

		return
	}

	clog.Info(ctx, "killed a job after confirming it was dead", "key", d.key)

	s.triggerLostRunBehaviours(ctx, d)
}

// triggerLostRunBehaviours runs the pinned behaviours of a lost run that really
// was killed, no more than maxConcurrentLostCleanups of them at a time. Only the
// behaviours are bounded, not the kill above: the cleanup is what holds a
// descriptor per level of the tree it deletes, while a job whose runner is
// confirmed dead has to be killed promptly however long the queue of cleanups is.
// A manager shutting down gives up its place in that queue: the workspace it
// leaves is deleted by the next manager's cleanup of the same lost run.
func (s *Server) triggerLostRunBehaviours(ctx context.Context, d lostJobDetails) {
	select {
	case s.lostCleanupTokens <- struct{}{}:
	case <-s.stopClientHandling:
		return
	}

	defer func() { <-s.lostCleanupTokens }()

	// the manager keeps a job's environment in its database rather than on the
	// job, so the bytes the pinned key names are fetched here: after every lock
	// the pin was taken under was released, and before the behaviours that need
	// them run. See pinnedBehaviours.fillEnvFromDB.
	d.pin.fillEnvFromDB(ctx, s.db)

	//nolint:contextcheck // behaviours run detached from the cancellable job context
	if errt := d.pin.trigger(); errt != nil {
		clog.Warn(ctx, "failed to run behaviours for a killed lost job", "err", errt)
	}
}

// backstopKillWedgedRunner force-kills a wedged runner (and its lost command) on
// the host, best-effort with a warning on failure. After this the normal
// dead-confirmation finds both pids gone and re-runs the job.
func (s *Server) backstopKillWedgedRunner(ctx context.Context, d lostJobDetails) {
	if errk := s.scheduler.KillProcessOnHost(ctx, d.runnerPid, d.host); errk != nil {
		clog.Warn(ctx, "backstop: failed to kill wedged runner",
			"host", d.host, "pid", d.runnerPid, "err", errk)
	}

	if errk := s.scheduler.KillProcessOnHost(ctx, d.pid, d.host); errk != nil {
		clog.Warn(ctx, "backstop: failed to kill lost command",
			"host", d.host, "pid", d.pid, "err", errk)
	}
}

// releaseJob either releases or buries a job as per its retries, and updates
// our scheduling counts as appropriate. With rep.durable it returns only once
// the job's new state is on disk.
func (s *Server) releaseJob(ctx context.Context, job *Job, rep releaseReport) error {
	_, err := s.releaseRun(ctx, job, rep)

	return err
}

// releaseJobSnapshot reads, under the job's read lock, the values releaseJob
// needs: whether the job should be buried, its key, its current state, and
// whether its item is already waiting to run again. It also records
// rep.spendsRetry, which is the only place that gets decided. For a runner's
// report on a job since reserved by another runner, it reads nothing else and
// says the release is supplanted.
func releaseJobSnapshot(job *Job, item *queue.Item, rep *releaseReport) releaseSnapshot {
	job.RLock()
	defer job.RUnlock()

	// read once, so the ownership check and waiting below see the same item
	// state: an item seen waiting and then reserved must not be taken for this
	// run's own.
	stats := item.Stats()

	// checked under the same lock as the rest of the snapshot, since a new
	// reservation can have landed, or be part way through, since
	// getijForReport accepted the report.
	if rep.reporter != (uuid.UUID{}) && !job.runHeldByLocked(rep.reporter, stats) {
		return releaseSnapshot{supplanted: true}
	}

	// a manager's release of a run its runner still holds ends that run with
	// no report of the runner's applied. A run part way through being reserved
	// is not yet its new runner's, and ReservedBy still names the last.
	runnersRun := stats.State == queue.ItemStateRun && job.runHeldByLocked(job.ReservedBy, stats)
	if rep.reporter == (uuid.UUID{}) && runnersRun {
		rep.unreported = job.ReservedBy
	}

	// an item already out of Run, in delay, ready or dependent, had this run released
	// before this report arrived. Either this is a re-send, such as after the
	// runner's first request timed out on a slow commit, and the first report
	// already spent any retry; or it is the owner's first report after the
	// manager's own lost/TTR release, which spent a retry only if the job had
	// started, and which a release does not override (applyReleaseQueueChange
	// finds it done). The user may since have resumed the job, or kicked it
	// after that release buried it, restoring its budget. Either way this run's
	// retry has been dealt with, so it must not be spent again, nor bury judged
	// from the budget left behind: a release would otherwise bury a job its
	// release had just left to run again, or one the user had kicked.
	waiting := itemIsWaiting(stats.State)
	rep.spendsRetry = !waiting && releaseSpendsARetry(job, *rep)

	// bury the ITEM exactly when finalizeReleasedJob below will call the JOB
	// buried, so the two can never disagree. It calls it buried whenever the
	// budget it leaves behind is 0, which is what remaining works out here: a
	// release that spends a retry decrements (clamped at 0), one that does not
	// leaves the budget alone.
	//
	// Testing the whole remaining budget, rather than just "is it 1 and about to
	// be spent", is what stops a live job that somehow reaches 0 from being
	// reported buried by wr status while its item sits in delay - reserved,
	// re-run and re-released for ever, burning a runner slot each time.
	// initialUntilBuried now prevents that at source, so this is defence in
	// depth against a future route to a live 0 (or a job read back from a
	// database an older manager wrote).
	remaining := job.UntilBuried
	if rep.spendsRetry && remaining > 0 {
		remaining--
	}

	rep.ended = &releasedRun{}

	return releaseSnapshot{
		key:               job.Key(),
		state:             job.State,
		bury:              rep.forceBury || remaining == 0,
		waiting:           waiting,
		reservedBy:        job.ReservedBy,
		runnerReservation: job.RunnerReservation,
		notTheRun:         rep.isRun != nil && (stats.State != queue.ItemStateRun || !rep.isRun(job)),
		rep:               *rep,
	}
}

// applyReleaseQueueChange moves the queue item for a job being released to its
// bury or delay sub-queue as appropriate, and says what it did.
//
// A non-empty rerunDeps are dependencies the job must now wait on before it runs
// again: a job being released waits on them in the dependent sub-queue instead of
// the delay one, and a job being buried stays buried with them, so a kick makes
// it dependent.
func (s *Server) applyReleaseQueueChange(ctx context.Context, q *queue.Queue, item *queue.Item,
	snap releaseSnapshot, job *Job, rerunDeps []string) (releaseOutcome, error) {
	state := item.Stats().State

	switch {
	case snap.bury:
		return s.buryReleasedItem(ctx, q, item, snap, job, rerunDeps)
	case snap.waiting, itemIsWaiting(state):
		// the run was already released and the job is waiting to run again, so
		// this release changes nothing. The item may have left delay for ready,
		// or been resumed or kicked into ready, since that release. Should the
		// item have been reserved again since the snapshot, the new run is left
		// alone. Ownership is confirmed by getijForReport before we get here;
		// without this case the report would fall through to the default
		// q.Release and error ErrNotRunning (looping the client's retry).
		return releaseAlreadyDone, nil
	case len(rerunDeps) > 0:
		if errq := q.RequeueWith(ctx, snap.key, rerunDeps, s.runEndCallback(job, snap.rep)); errq != nil {
			return releaseMoved, errq
		}
	default:
		if errq := q.ReleaseWith(ctx, snap.key, s.runEndCallback(job, snap.rep)); errq != nil {
			return releaseMoved, errq
		}
	}

	return releaseMoved, nil
}

// finalizeReleasedJob finishes a release, persisting the job and, for one that
// took its item out of Run, giving back its run's scheduler group count. With
// rep.durable it returns only once that write has committed.
//
// outcome is what applyReleaseQueueChange did. A release that took the item
// out of Run had its end of run applied, and its limit groups given back, by
// the queue change's callback (runEndCallback), which kept the run's scheduler
// group in rep.ended: a zero-delay release's item can be prepared for ready,
// changing job.schedulerGroup, before this runs.
func (s *Server) finalizeReleasedJob(ctx context.Context, job *Job, rep releaseReport,
	outcome releaseOutcome) error {
	var sgroup, msg string

	if outcome == releaseMoved {
		sgroup, msg = rep.ended.group, rep.ended.msg
		s.decrementGroupCount(ctx, sgroup)
	} else {
		sgroup, msg = s.finalizeBuriedWaiting(job, rep)
	}

	clog.Debug(ctx, msg, "key", job.Key(), "cmd", job.loggableCmd(), "schedGrp", sgroup)

	return s.writeReleasedJob(ctx, job, rep)
}

// inputToQueuedJobs shows you which of the inputJobs are now actually in the
// queue.
func (s *Server) inputToQueuedJobs(ctx context.Context, inputJobs []*Job) []*Job {
	// *** queue.AddMany doesn't currently return which jobs were added and
	// which were dups, and server.createJobs doesn't know which were ignored
	// due to being incomplete, so we do this loop even though it's probably
	// slow and wasteful?...
	var jobs []*Job

	for _, job := range inputJobs {
		item, qerr := s.q.Get(job.Key())
		if qerr == nil && item != nil {
			// append the q's version of the job, not the input job, since the
			// job may have been a duplicate and we want to return its current
			// state
			jobs = append(jobs, s.itemToJob(ctx, item, false, false))
		}
	}

	return jobs
}

// killJob sets the killCalled property on a job, to change the subsequent
// behaviour of touching, which should result in an executing job killing
// itself.
//
// If we have lost contact with the job, calling killJob is also the way to
// confirm it is definitely dead and won't spring back to life in the future:
// we release or bury it as appropriate.
//
// If the job wasn't running, returned bool will be false and nothing will have
// been done.
//
// The bool does NOT say the job was released: a job that is running normally is
// only marked. A caller about to act on the directory the job was using must use
// killLostRun instead.
func (s *Server) killJob(ctx context.Context, jobkey string) (bool, error) {
	killCalled, _, err := s.killRunningJob(ctx, jobkey, nil)

	return killCalled, err
}

// killLostRun is killJob for the caller killing one particular RUN of a job rather
// than the job: the manager, once it has confirmed the run it declared lost is
// dead. It reports whether it released THAT run, and releases nothing else.
func (s *Server) killLostRun(ctx context.Context, pin pinnedBehaviours) (bool, error) {
	_, released, err := s.killRunningJob(ctx, pin.workSpace.key, &pin.run)

	return released, err
}

// killRunningJob marks the keyed job killed and, if it is lost, releases it. It
// reports whether it marked the job and whether it released it.
//
// onlyRun, when non-nil, names the run the caller is killing: the job is then
// left entirely untouched - not even marked - unless it is still lost and still
// that run. Marking matters as much as releasing, since killCalled turns the job's
// next touch into a self-kill.
func (s *Server) killRunningJob(ctx context.Context, jobkey string,
	onlyRun *runToken) (bool, bool, error) {
	q := s.queueIfPresent()
	if q == nil {
		return false, false, queueClosedError("Get", jobkey)
	}

	item, err := q.Get(jobkey)
	if err != nil || item.Stats().State != queue.ItemStateRun {
		return false, false, err
	}

	job := item.Data().(*Job) //nolint:errcheck,forcetypeassert // queue only ever stores *Job
	job.Lock()

	if !job.killableLocked(onlyRun) {
		job.Unlock()

		return false, false, nil
	}

	job.killCalled = true
	lost := job.Lost
	job.Unlock()

	if !lost {
		return true, false, err
	}

	// released reports that this call took the run out of Run, or tried to and
	// failed. A run another release took out first, such as the moved-on
	// release, is not released here, since that release triggers its own
	// behaviours. A failed queue change still counts: ttrCallback does not
	// re-mark an already-lost job, so no second confirmation is coming and
	// withholding the behaviours would leak for ever.
	rep := lostJobReleaseReport()

	if onlyRun != nil {
		run := *onlyRun
		rep.isRun = func(j *Job) bool { return j.isLostRunLocked(run) }
	}

	released, err := s.releaseRun(ctx, job, rep)

	return true, released || err != nil, err
}

// deleteJobs deletes the given jobs from the bury/delay/dependent/ready queue
// and the live jobs. Does not delete jobs that have jobs dependant upon them,
// unless all those dependants were also supplied to this method at the same
// time (in any order). Returns the keys of jobs actually deleted, which is none
// once shutdown has let go of the queue.
func (s *Server) deleteJobs(ctx context.Context, jobs []*Job) []string {
	q := s.queueIfPresent()
	if q == nil {
		return nil
	}

	var deleted []string

	for {
		pass := s.removeDeletableJobs(ctx, q, jobs)
		deleted = append(deleted, pass.toDelete...)

		if len(pass.toDelete) == 0 {
			break
		}

		s.finalizeDeletedJobs(ctx, pass)

		// if we skipped any due to deps, repeat and see if we can remove
		// everything desired by going down the dependency tree
		if len(pass.skippedDeps) == 0 {
			break
		}

		jobs = pass.skippedDeps
	}

	return deleted
}

// deletePass records what a single pass of deleteJobs removed, plus the jobs it
// had to skip because they still have dependents.
type deletePass struct {
	toDelete    []string
	schedGroups map[string]int
	repGroups   []string
	skippedDeps []*Job
}

// removeDeletableJobs removes from the queue every job that has no dependents,
// collecting what was removed (and what was skipped) for finalizeDeletedJobs.
func (s *Server) removeDeletableJobs(ctx context.Context, q *queue.Queue, jobs []*Job) deletePass {
	pass := deletePass{schedGroups: make(map[string]int)}

	for _, job := range jobs {
		jobkey := job.Key()

		// we can't allow the removal of jobs that have dependencies, as *queue
		// would regard that as satisfying the dependency and downstream jobs
		// would start
		hasDeps, err := jobHasDependents(q, job, jobkey)
		if err != nil || hasDeps {
			if hasDeps {
				pass.skippedDeps = append(pass.skippedDeps, job)
			}

			continue
		}

		pass.remove(ctx, q, job, jobkey)
	}

	return pass
}

// finalizeDeletedJobs removes a pass's jobs from the database, decrements their
// scheduler group counts, and cleans up the rep-group lookups.
func (s *Server) finalizeDeletedJobs(ctx context.Context, pass deletePass) {
	// delete from the db's live jobs all in one go
	if errd := s.db.deleteLiveJobs(ctx, pass.toDelete); errd != nil {
		clog.Error(ctx, "job deletion from database failed", "err", errd)
	}

	// these jobs are no longer live, so they are no longer live members of
	// their dep groups; any group whose last live member was among them now has
	// nothing left to wait for.
	for _, key := range pass.toDelete {
		s.releaseDepGroupMembership(ctx, key)
	}

	// update scheduler now we have fewer jobs
	for sg, count := range pass.schedGroups {
		s.decrementGroupCount(ctx, sg, count)
	}

	// clean up rpl lookups
	s.rpl.Lock()
	for i, rg := range pass.repGroups {
		s.rpl.Delete(rg, pass.toDelete[i])
	}
	s.rpl.Unlock()
}

// deleteJobIfRequested checks the job's behaviours and, if it asks to be
// removed, deletes it in the background.
//
// The goroutine is on s.wg so shutdown waits for it before destroying and
// letting go of the queue. Jobs buried while shutdown waits for runners to die
// (eg. killed by the shutdown itself) are still deleted; only once
// stopDeletes has run, just before the database closes, is no goroutine
// started. Holding krmutex across that check and the wg.Add orders every Add
// before shutdown's wg.Wait, which matters because not every caller is itself
// on s.wg (the lost-job release is not). It is krmutex rather than ssmutex
// because beginShutdown holds ssmutex while unscheduleAllGroups can reach
// buryImpossibleItem, and so this.
func (s *Server) deleteJobIfRequested(ctx context.Context, job *Job) {
	if !job.RemovalRequested() {
		return
	}

	s.krmutex.RLock()
	defer s.krmutex.RUnlock()

	if s.deletesStopped {
		return
	}

	wgk := s.wg.Add(1)
	s.deletesWG.Add(1)

	go func() {
		defer internal.LogPanic(ctx, "jobqueue delete on failure", true)
		defer s.wg.Done(wgk)
		defer s.deletesWG.Done()

		if deleteOnFailureHook != nil {
			deleteOnFailureHook()
		}

		s.deleteJobs(ctx, []*Job{job})
	}()
}

// killJobsOnServers kills running and confirms lost jobs that were running on
// hosts with the given IDs. Returns the affected jobs.
func (s *Server) killJobsOnServers(ctx context.Context, serverIDs map[string]bool) []*Job {
	if len(serverIDs) == 0 {
		return nil
	}

	running := s.getJobsCurrent(ctx, "", RepGroupMatchExact, 0,
		JobStateRunning, false, false, false)

	lost := s.getJobsCurrent(ctx, "", RepGroupMatchExact, 0,
		JobStateLost, false, false, false)

	var jobs []*Job

	for _, job := range append(running, lost...) {
		if !serverIDs[job.HostID] {
			continue
		}

		if s.killJobOnServer(ctx, job) {
			jobs = append(jobs, job)
		}
	}

	clog.Debug(ctx, "killed jobs on bad servers", "number", len(jobs))

	return jobs
}

// killJobOnServer kills a single job whose server is being destroyed and, on
// success, refreshes its state from the live queue. It reports whether the job
// was killed (and so should be returned to the client).
func (s *Server) killJobOnServer(ctx context.Context, job *Job) bool {
	k, err := s.killJob(ctx, job.Key())
	if err != nil {
		clog.Error(ctx, "failed to kill a job after destroying its server: %s", err)

		return false
	}

	if !k {
		return false
	}

	// try and grab the latest job state after having killed it, but still
	// return the client version of the job
	if q := s.queueIfPresent(); q != nil {
		if item, errg := q.Get(job.Key()); errg == nil && item != nil {
			refreshJobFromLiveItem(job, item)
		}
	}

	return true
}

// refreshJobFromLiveItem copies the latest state from the live queue item onto
// job (used after killing it), adjusting UntilBuried for a still-running job.
func refreshJobFromLiveItem(job *Job, item *queue.Item) {
	liveJob, ok := item.Data().(*Job)
	if !ok {
		return
	}

	job.State = liveJob.State
	job.UntilBuried = liveJob.UntilBuried

	if job.State == JobStateRunning && !liveJob.StartTime.IsZero() {
		// we're going to release the job as soon as it goes from running to lost
		job.UntilBuried--
	}
}

// kickJobs unburies the given jobs and returns the number affected.
func (s *Server) kickJobs(ctx context.Context, jobs []*Job) (kicked int) {
	s.db.warmReqGroupRecs(jobs)

	for _, job := range jobs {
		// hoisted: Key() rebuilds and hashes the whole Cmd, so a job with a 130KB
		// command line paid for that once per call site.
		key := job.Key()

		callBeforeJobChangeHook(job)

		kickedJob := job

		err := s.q.KickWith(ctx, key, func(data any) {
			kickedJob = s.markItemJobChanged(ctx, job, data, kickChange)
		})

		yieldQueueTurn()

		if err != nil {
			continue
		}

		if kickQueuedHook != nil {
			kickQueuedHook(key)
		}

		// logged here rather than in markItemJobChanged, to keep it out of the
		// queue's lock.
		kickedJob.RLock()
		clog.Debug(ctx, "unburied job", "key", key, "cmd", kickedJob.loggableCmd(),
			"schedGrp", kickedJob.schedulerGroup)
		kickedJob.RUnlock()

		kicked++
	}

	return kicked
}

// getJobsByKeys gets jobs with the given keys (current and complete).
func (s *Server) getJobsByKeys(ctx context.Context, keys []string, getStd, getEnv bool) (
	jobs []*Job, srerr string, qerr string,
) {
	jobs, notfound := s.queuedJobsByKeys(ctx, keys, getStd)

	getStd = shouldPopulateStd(jobs, getStd)

	if getStd || getEnv {
		for _, job := range jobs {
			s.jobPopulateStdEnv(ctx, job, getStd, getEnv)
		}
	}

	if len(notfound) > 0 {
		// try and get the jobs from the permanent store
		found, fsrerr, fqerr := s.completeJobsByKeys(ctx, notfound, getEnv)
		jobs = append(jobs, found...)
		srerr = fsrerr
		qerr = fqerr
	}

	return jobs, srerr, qerr
}

// queuedJobsByKeys looks up the given keys in the in-memory queue, returning the
// jobs found and the keys that were not found.
func (s *Server) queuedJobsByKeys(ctx context.Context, keys []string, getStd bool) ([]*Job, []string) {
	var (
		jobs     []*Job
		notfound []string
	)

	for _, jobkey := range keys {
		// try and get the job from the in-memory queue
		item, err := s.q.Get(jobkey)
		if err != nil || item == nil {
			notfound = append(notfound, jobkey)

			continue
		}

		if job := s.itemToJob(ctx, item, getStd, false); job != nil {
			jobs = append(jobs, job)
		}
	}

	return jobs, notfound
}

// completeJobsByKeys retrieves complete (archived) jobs for the given keys from
// the permanent store, populating their env if requested.
func (s *Server) completeJobsByKeys(ctx context.Context, keys []string, getEnv bool) ([]*Job, string, string) {
	found, err := s.db.retrieveCompleteJobsByKeys(keys)
	if err != nil {
		return nil, ErrDBError, err.Error()
	}

	if getEnv { // complete jobs don't have any std
		for _, job := range found {
			s.jobPopulateStdEnv(ctx, job, false, getEnv)
		}
	}

	return found, "", ""
}

// checkJobByKey checks to see if the given key corresponds to a job currently
// in the queue, or complete in the database.
func (s *Server) checkJobByKey(key string) (bool, error) {
	item, err := s.q.Get(key)
	if err != nil {
		var qerr queue.Error
		if !errors.As(err, &qerr) || !errors.Is(qerr.Err, queue.ErrNotFound) {
			return false, err
		}
	}

	if item != nil {
		return true, nil
	}

	found, err := s.db.retrieveCompleteJobsByKeys([]string{key})

	return len(found) == 1, err
}

type repGroupOptions struct {
	RepGroup string // The RepGroup to get jobs for
	Match    RepGroupMatch
	// IncludeComplete must be set by (and only by) callers that genuinely want
	// archived jobs as well as live ones, because satisfying it means
	// cursor-scanning the ENTIRE archived history of every matching RepGroup, with
	// no streaming. On the production DB that cost minutes of CPU per request and
	// 12GB of heap (reliable4 FINDING 1), so it must be an explicit ask: it used to
	// be inferred from State being empty, which silently handed the whole scan to
	// every caller that just did not have a state to filter on.
	//
	// How much of that history is codec-DECODED, which is where the heap went,
	// depends on the Limit below: a pushable Limit (see newCompleteJobsBudget)
	// bounds the decodes by Offset+Limit per limitJobs group, leaving the rest of
	// the history counted but not materialised. Without one - which includes
	// `wr status -o plain` and any `--limit 0`, since cmd/status.go zeroes the
	// limit for the ungrouped output formats - every matching record is still
	// decoded in full.
	IncludeComplete bool
	limitJobsOptions
}

func (opts *repGroupOptions) toLimitOpts() limitJobsOptions {
	return limitJobsOptions{
		Limit:               opts.Limit,
		Offset:              opts.Offset,
		State:               opts.State,
		ExitCode:            opts.ExitCode,
		FailReason:          opts.FailReason,
		GetStd:              opts.GetStd,
		GetEnv:              opts.GetEnv,
		WaitingForDepGroups: opts.WaitingForDepGroups,
	}
}

// getJobsByRepGroup gets the live jobs in the given group, plus its complete ones
// if opts.IncludeComplete is set (which is unbounded work unless opts also has a
// pushable Limit - see the warning there and newCompleteJobsBudget).
func (s *Server) getJobsByRepGroup(ctx context.Context, opts repGroupOptions) (jobs []*Job, srerr string, qerr string) {
	rgs, srerr, qerr := s.getRepGroupsList(opts.RepGroup, opts.Match)
	if srerr != "" {
		return nil, srerr, qerr
	}

	limitOpts := opts.toLimitOpts()
	budget := newCompleteJobsBudget(opts)

	if budget != nil {
		limitOpts.undecodedComplete = make(map[string]int)
	}

	// a request whose limit cannot be pushed down has to materialise every
	// matching archived record, so before any of them is decoded its whole
	// history is priced against a heap budget - see newArchivedBytesBudget.
	if srerr, qerr = s.checkArchivedHistoryFits(rgs, opts, budget); srerr != "" {
		return nil, srerr, qerr
	}

	// live jobs are filtered before they are copied, with one filter across all
	// the RepGroups because limitJobs' groups span them. The filter only skips a
	// job once Offset+Limit earlier live jobs fill its group, so interleaving
	// the archived jobs cannot make it skip one that limitJobs would keep.
	filter := s.newLiveJobFilter("", RepGroupMatchExact, limitOpts)

	for i := range rgs {
		rg := rgs[i]
		queueJobs := s.getQueueJobsByRepGroup(ctx, rg, opts.GetStd, filter)
		jobs = append(jobs, queueJobs...)

		complete, undecoded := s.getDBJobsByRepGroup(rg, opts, budget, &srerr, &qerr)
		jobs = append(jobs, complete...)

		for group, count := range undecoded {
			limitOpts.undecodedComplete[group] += count
		}
	}

	limitOpts.undecodedComplete = filter.addUncopied(limitOpts.undecodedComplete)
	jobs = s.limitJobs(ctx, jobs, limitOpts)

	return jobs, srerr, qerr
}

// getRepGroupsList gets the list of RepGroups based on matching criteria.
func (s *Server) getRepGroupsList(repGroup string, match RepGroupMatch) ([]string, string, string) {
	if match == RepGroupMatchExact {
		return []string{repGroup}, "", ""
	}

	rgs, err := s.db.retrieveRepGroups()
	if err != nil {
		return nil, ErrDBError, err.Error()
	}

	matches := make([]string, 0, len(rgs))

	for i := range rgs {
		rg := rgs[i]
		if RepGroupMatches(rg, repGroup, match) {
			matches = append(matches, rg)
		}
	}

	return matches, "", ""
}

// getQueueJobsByRepGroup gets jobs from the in-memory queue for a given
// RepGroup, copying only those the given filter admits (all of them if it is
// nil).
func (s *Server) getQueueJobsByRepGroup(ctx context.Context, repGroup string, getStd bool,
	filter *liveJobFilter) []*Job {
	var jobs []*Job

	for _, key := range s.rpl.Values(repGroup) {
		item, _ := s.q.Get(key) //nolint:errcheck
		if item == nil {
			continue
		}

		if job := s.itemToJobIfAdmitted(ctx, item, getStd, false, filter); job != nil {
			jobs = append(jobs, job)
		}
	}

	return jobs
}

// getDBJobsByRepGroup gets jobs from the permanent store for a given RepGroup,
// but only if the caller explicitly asked for complete jobs (see
// repGroupOptions.IncludeComplete) and its state filter can match one. With a
// budget it fetches only the jobs that budget can still use, and also returns a
// per-group count of the archived jobs it counted but deliberately did not
// decode.
func (s *Server) getDBJobsByRepGroup(rg string, opts repGroupOptions, budget *completeJobsBudget,
	srerr *string, qerr *string) ([]*Job, map[string]int) {
	if !opts.IncludeComplete {
		return nil, nil
	}

	if opts.State != "" && opts.State != JobStateComplete {
		return nil, nil
	}

	if budget == nil {
		return s.allCompleteJobsByRepGroup(rg, srerr, qerr), nil
	}

	return s.oldestCompleteJobsByRepGroup(rg, opts, budget, srerr, qerr)
}

// getCompleteJobsByRepGroup gets complete jobs in the given group.
func (s *Server) getCompleteJobsByRepGroup(repgroup string) (jobs []*Job, srerr string, qerr string) {
	jobs, err := s.db.retrieveCompleteJobsByRepGroup(repgroup)
	if err != nil {
		srerr = ErrDBError
		qerr = err.Error()
	}

	return jobs, srerr, qerr
}

// getLastCompletionTimeByRepGroup gets the latest completion time by RepGroup
// for matching groups.
func (s *Server) getLastCompletionTimeByRepGroup(repGroup string,
	match RepGroupMatch) (map[string]time.Time, string, string) {
	rgs, srerr, qerr := s.getRepGroupsList(repGroup, match)
	if srerr != "" {
		return nil, srerr, qerr
	}

	completionTimes, err := s.db.retrieveLastCompletionTimeByRepGroup(rgs)
	if err != nil {
		return nil, ErrDBError, err.Error()
	}

	return completionTimes, "", ""
}

// getJobsCurrent gets all current (incomplete) jobs. If repGroup is not
// blank, only jobs whose RepGroup matches repGroup according to match are
// returned.
func (s *Server) getJobsCurrent(ctx context.Context, repGroup string, match RepGroupMatch,
	limit int, state JobState, getStd bool, getEnv bool, waitingForDepGroups bool) []*Job {
	opts := limitJobsOptions{
		Limit:               limit,
		State:               state,
		GetStd:              getStd,
		GetEnv:              getEnv,
		WaitingForDepGroups: waitingForDepGroups,
	}

	filter := s.newLiveJobFilter(repGroup, match, opts)
	jobs := s.getQueueJobsCurrent(ctx, repGroup, match, getStd, filter)
	opts.undecodedComplete = filter.addUncopied(nil)

	return s.limitJobs(ctx, jobs, opts)
}

// getQueueJobsCurrent gets the live jobs matching repGroup (all of them if it
// is blank) that the given filter admits.
func (s *Server) getQueueJobsCurrent(ctx context.Context, repGroup string, match RepGroupMatch, getStd bool,
	filter *liveJobFilter) []*Job {
	if repGroup != "" && match == RepGroupMatchExact {
		return s.getQueueJobsByRepGroup(ctx, repGroup, getStd, filter)
	}

	q := s.queueIfPresent()
	if q == nil {
		return nil
	}

	var jobs []*Job

	for _, item := range q.AllItems() {
		if job := s.itemToJobIfAdmitted(ctx, item, getStd, false, filter); job != nil {
			jobs = append(jobs, job)
		}
	}

	return jobs
}

// serverTLSConfig loads the server certificate and key, adding the CA pool if
// the CA file is readable.
func serverTLSConfig(caFile, certFile, keyFile string) (*tls.Config, error) {
	cer, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, err
	}

	tlsConfig := &tls.Config{Certificates: []tls.Certificate{cer}}

	caCert, err := os.ReadFile(caFile)
	if err == nil {
		certPool := x509.NewCertPool()
		certPool.AppendCertsFromPEM(caCert)
		tlsConfig.RootCAs = certPool
	}

	return tlsConfig, nil
}

func increaseJobDiskAfterFailure(job *Job) {
	const diskIncreaseRoundGB = 100

	updatedGB := float64(job.PeakDisk) / float64(mbPerGB)
	updatedGB *= RAMIncreaseMultHigh
	newDisk := int(math.Ceil(updatedGB/diskIncreaseRoundGB) * diskIncreaseRoundGB)

	if newDisk > job.Requirements.Disk {
		job.Requirements.Disk = newDisk
	}
}

func increaseJobTimeAfterFailure(job *Job) {
	newTime := job.EndTime.Sub(job.StartTime) + (1 * time.Hour)
	if newTime > job.Requirements.Time {
		job.Requirements.Time = newTime
	}
}

func normalizedStatusFilter(filter JobState) JobState {
	if filter == JobStateReserved {
		return JobStateRunning
	}

	return filter
}

func jobUnixNano(t time.Time) *int64 {
	if t.IsZero() {
		return nil
	}

	i := t.UnixNano()

	return &i
}

func jobUpdateKind(state JobState) JobUpdateKind {
	if state == JobStateLost {
		return JobUpdateLost
	}

	if state != JobStateComplete && state != JobStateBuried {
		return JobUpdateStateChange
	}

	return JobUpdateTerminal
}

func normalizeRepGroupMatch(match RepGroupMatch, search bool) RepGroupMatch {
	switch match {
	case RepGroupMatchExact, RepGroupMatchSubStr, RepGroupMatchPrefix, RepGroupMatchSuffix:
		return match
	}

	if search {
		return RepGroupMatchSubStr
	}

	return RepGroupMatchExact
}

type limitJobsOptions struct {
	Limit               int      // Maximum number of jobs to return (<1 = no limit)
	Offset              int      // Starting offset for pagination
	FailReason          string   // Fail reason to filter jobs by
	ExitCode            int      // Exit code to filter jobs by (if FailReason is set)
	State               JobState // Filter jobs by this state
	GetStd              bool     // If true, populate StdOut and StdErr of jobs
	GetEnv              bool     // If true, populate Env of jobs
	WaitingForDepGroups bool     // If true, return jobs waiting on never-seen dep groups

	// undecodedComplete counts, per group, the archived jobs getJobsByRepGroup
	// counted but deliberately did not decode because Limit was already satisfied
	// (see newCompleteJobsBudget). They are added to the Similar of their group's
	// last kept member, which is exactly what addJobToGroup would have done with
	// them had they been decoded.
	undecodedComplete map[string]int
}

// limitJobs handles the limiting of jobs for getJobsByRepGroup() and
// getJobsCurrent(). States 'reserved' and 'running' are treated as the same
// state.
func (s *Server) limitJobs(ctx context.Context, jobs []*Job, opts limitJobsOptions) []*Job {
	if opts.Limit <= 0 && opts.State == "" && !opts.GetStd && !opts.GetEnv && !opts.WaitingForDepGroups {
		return jobs
	}

	opts = s.normalizeOptions(opts)
	limited := s.filterAndGroupJobs(jobs, opts)
	getStd := shouldPopulateStd(limited, opts.GetStd)
	s.populateJobData(ctx, limited, getStd, opts.GetEnv)

	return limited
}

// normalizeOptions ensures the options have valid values.
func (s *Server) normalizeOptions(opts limitJobsOptions) limitJobsOptions {
	if opts.Limit < 0 {
		opts.Limit = 0
	}

	if opts.Offset < 0 {
		opts.Offset = 0
	}

	if opts.State == JobStateRunning {
		opts.State = JobStateReserved
	}

	return opts
}

// filterAndGroupJobs filters jobs by state and groups them by characteristics.
func (s *Server) filterAndGroupJobs(jobs []*Job, opts limitJobsOptions) []*Job {
	if opts.Limit == 0 {
		return s.filterJobsByState(jobs, opts)
	}

	return s.groupAndLimitJobs(jobs, opts)
}

// filterJobsByState returns only jobs matching the state filters.
func (s *Server) filterJobsByState(jobs []*Job, opts limitJobsOptions) []*Job {
	var limited []*Job

	for _, job := range jobs {
		if s.jobMatchesFilters(job, opts) {
			limited = append(limited, job)
		}
	}

	return limited
}

// jobMatchesFilters checks if a job matches the filtering criteria.
func (s *Server) jobMatchesFilters(job *Job, opts limitJobsOptions) bool {
	jState, jExitCode, jFailReason, jLost := getJobProps(job)

	jState = s.normalizeJobState(jState, jLost)

	return s.matchesStateFilter(jState, opts.State) &&
		s.matchesFailureFilter(jFailReason, jExitCode, opts.FailReason, opts.ExitCode) &&
		matchesWaitingForDepGroupsFilter(job, opts.WaitingForDepGroups)
}

func getJobProps(job *Job) (JobState, int, string, bool) {
	job.RLock()
	defer job.RUnlock()

	return job.State, job.Exitcode, job.FailReason, job.Lost
}

// normalizeJobState converts running jobs to either lost or reserved state.
func (s *Server) normalizeJobState(state JobState, lost bool) JobState {
	if state == JobStateRunning {
		if lost {
			return JobStateLost
		}

		return JobStateReserved
	}

	return state
}

// matchesStateFilter checks if a job's state matches the filter criteria.
func (s *Server) matchesStateFilter(jobState JobState, filterState JobState) bool {
	if filterState == "" {
		return true
	}

	if filterState == JobStateDeletable {
		return jobState != JobStateReserved && jobState != JobStateRunning && jobState != JobStateComplete
	}

	if filterState == JobStateIncomplete {
		return jobState != JobStateComplete
	}

	return jobState == filterState
}

// matchesFailureFilter checks if a job's failure reason and exit code match the
// filter criteria.
func (s *Server) matchesFailureFilter(jobFailReason string, jobExitCode int,
	filterFailReason string, filterExitCode int) bool {
	if filterFailReason == "" {
		return true
	}

	return jobFailReason == filterFailReason && jobExitCode == filterExitCode
}

// groupAndLimitJobs groups jobs by characteristics and applies limits.
func (s *Server) groupAndLimitJobs(jobs []*Job, opts limitJobsOptions) []*Job {
	groups := s.groupJobsByCharacteristics(jobs, opts)
	countUndecodedJobs(groups, opts.undecodedComplete)
	groups = s.applyOffsetToGroups(groups, opts.Offset)

	return s.collectJobsFromGroups(groups)
}

// groupJobsByCharacteristics groups jobs by state, exit code, and failure
// reason.
func (s *Server) groupJobsByCharacteristics(jobs []*Job, opts limitJobsOptions) map[string][]*Job {
	groups := make(map[string][]*Job)

	for _, job := range jobs {
		if !s.jobMatchesFilters(job, opts) {
			continue
		}

		jState, jExitCode, jFailReason, jLost := getJobProps(job)
		jState = s.normalizeJobState(jState, jLost)

		s.addJobToGroup(job, jobGroup(jState, jExitCode, jFailReason), groups, opts)
	}

	return groups
}

// applyOffsetToGroups applies pagination offset to each group of jobs.
func (s *Server) applyOffsetToGroups(groups map[string][]*Job, offset int) map[string][]*Job {
	if offset <= 0 {
		return groups
	}

	for group, groupJobs := range groups {
		if offset < len(groupJobs) {
			groups[group] = groupJobs[offset:]
		} else {
			delete(groups, group)
		}
	}

	return groups
}

// collectJobsFromGroups flattens all job groups into a single slice.
func (s *Server) collectJobsFromGroups(groups map[string][]*Job) []*Job {
	var allJobs []*Job
	for _, groupJobs := range groups {
		allJobs = append(allJobs, groupJobs...)
	}

	return allJobs
}

// addJobToGroup adds a job to a group, managing counts and similarity.
func (s *Server) addJobToGroup(job *Job, group string, groups map[string][]*Job, opts limitJobsOptions) {
	jobs, existed := groups[group]
	if !existed {
		jobs = []*Job{job}
		groups[group] = jobs

		return
	}

	lenj := len(jobs)
	if lenj == opts.Offset+opts.Limit {
		jobs[lenj-1].Similar++
	} else {
		jobs = append(jobs, job)
		groups[group] = jobs
	}
}

// populateJobData fills in standard output/error and environment data.
func (s *Server) populateJobData(ctx context.Context, jobs []*Job, getStd, getEnv bool) {
	if !getEnv && !getStd {
		return
	}

	for _, job := range jobs {
		s.jobPopulateStdEnv(ctx, job, getStd, getEnv)
	}
}

// shouldPopulateStd only returns true if the given getStd is true and if the
// number of jobs that could potentially have std is less than or equal to the
// maxJobsForStd.
func shouldPopulateStd(jobs []*Job, getStd bool) bool {
	if !getStd {
		return false
	}

	hasStd := 0

	for _, job := range jobs {
		if jobCouldHaveStd(job) {
			hasStd++
		}
	}

	return hasStd <= maxJobsForStd
}

// schedulerGroupDetails is used for debugging purposes to see how many jobs are
// associated with which scheduler groups.
func (s *Server) schedulerGroupDetails() []string {
	s.psgmutex.RLock()
	defer s.psgmutex.RUnlock()

	result := make([]string, len(s.previouslyScheduledGroups))

	i := 0
	for name, group := range s.previouslyScheduledGroups {
		result[i] = fmt.Sprintf("%s (%d jobs)", name, group.getCount())
		i++
	}

	return result
}

func (s *Server) groupToScheduleCmd(ctx context.Context, rc, group string, req *scheduler.Requirements) string {
	return fmt.Sprintf(
		rc, group, s.ServerInfo.Deployment, s.ServerInfo.Addr, s.ServerInfo.Host,
		s.scheduler.ReserveTimeout(ctx, req), int(s.scheduler.MaxQueueTime(req).Minutes()),
	)
}

// runnerCommand returns the configured runner command template, "" if none is
// set. It takes no lock, so the queue's ready hook may call it.
func (s *Server) runnerCommand() string {
	if rc := s.rcValue.Load(); rc != nil {
		return *rc
	}

	return ""
}

// scheduleRunners asks the scheduler for group.count runners for the group,
// retrying later if that fails.
func (s *Server) scheduleRunners(ctx context.Context, group *sgroup) {
	if s.attemptScheduleRunners(ctx, group) {
		s.retryScheduleRunnersLater(ctx, group)
	}
}

// buryImpossibleGroupJobs buries every ready job in the given scheduler group
// (because its requirements cannot be satisfied), returning true if a problem
// occurred while reserving items.
func (s *Server) buryImpossibleGroupJobs(ctx context.Context, group *sgroup) bool {
	for {
		item, errr := s.q.Reserve(group.name, 0)
		if errr != nil {
			if isNothingReadyError(errr) {
				return false
			}

			clog.Warn(ctx, "scheduleRunners failed to reserve an item", "group", group, "err", errr)

			return true
		}

		if item == nil {
			return false
		}

		s.buryImpossibleItem(ctx, item)
	}
}

// isNothingReadyError reports whether err is the queue's "nothing ready" error.
func isNothingReadyError(err error) bool {
	var qerr queue.Error

	return errors.As(err, &qerr) && errors.Is(qerr.Err, queue.ErrNothingReady)
}

// buryImpossibleItem marks a reserved item's job as failed for resources, buries
// it, and deletes it if the job requested deletion on failure.
func (s *Server) buryImpossibleItem(ctx context.Context, item *queue.Item) {
	job, ok := item.Data().(*Job)
	if !ok {
		return
	}

	job.Lock()
	job.FailReason = FailReasonResource
	job.Unlock()

	if errb := s.q.Bury(item.Key); errb != nil {
		clog.Warn(ctx, "scheduleRunners failed to bury an item", "err", errb)
	} else {
		s.deleteJobIfRequested(ctx, job)
	}
}

// retryScheduleRunnersLater re-attempts scheduling runners for group after a
// delay drawn from the group's per-group backoff (a jittered exponential that
// starts at CheckRunnerTime and is capped at scheduleRetryBackoffMax), until an
// attempt succeeds or the server shuts down. This stops a persistently-failing
// submit (eg. a queue that always rejects) from re-running at a fixed interval,
// while the jitter avoids many groups retrying in lockstep.
//
// Each retry asks for the group's current count, not the count of the attempt
// that failed: 0 once the group's jobs are gone, so a retry neither keeps
// submitting runners nobody needs nor keeps failing to. Only one retry loop runs
// per group name; a failure while one is pending leaves the retrying to it,
// since it will ask for the then-current count anyway, and keeps it from ending
// on an attempt that began before that failure.
func (s *Server) retryScheduleRunnersLater(ctx context.Context, group *sgroup) {
	if !s.claimScheduleRetry(group.name) {
		return
	}

	b := group.ensureRetryBackoff(s.timings.CheckRunnerTime)

	wgk := s.wg.Add(1)

	go func() {
		defer internal.LogPanic(ctx, "jobqueue schedule runners retry", true)
		defer s.wg.Done(wgk)

		// Bridge s.stopClientHandling (closed on shutdown) to a cancellable
		// context so the jittered backoff sleep aborts promptly: a pending sleep
		// (up to scheduleRetryBackoffMax) must not block s.wg and hang manager
		// shutdown. The bridge goroutine also exits when the retries end (cancel
		// via defer closes sleepCtx.Done()).
		sleepCtx, cancel := context.WithCancel(ctx)
		defer cancel()

		go func() {
			select {
			case <-s.stopClientHandling:
				cancel()
			case <-sleepCtx.Done():
			}
		}()

		for {
			b.Sleep(sleepCtx)

			if sleepCtx.Err() != nil {
				s.releaseScheduleRetry(group.name)

				return
			}

			count := s.currentGroupCount(group.name)

			group.Lock()
			group.count = count
			failed := s.attemptScheduleRunners(ctx, group)
			group.Unlock()

			if failed {
				continue
			}

			if scheduleRetryEndingHook != nil {
				scheduleRetryEndingHook()
			}

			if s.endScheduleRetry(group.name) {
				return
			}
		}
	}()
}

// adjust our count of how many jobs with this schedulerGroup we need in the job
// scheduler. Optionally supply the number to decrement by (default 1).
//
// The decrement itself is synchronous, so the group's count is correct the moment
// this returns, but telling the external scheduler about it is not: this is the
// last thing an archive RPC does before replying, and scheduleRunners reaches a
// command (bsub, and on LSF a `bjobs -w` over every job in the account) that can
// take seconds. Concurrent RPC handlers already gave the sync call no ordering
// guarantee over which count reaches the scheduler last, and the scheduler's own
// per-cmd coalescing plus the next rac pass converge on the current count
// regardless.
func (s *Server) decrementGroupCount(ctx context.Context, schedulerGroup string, optionalDrop ...int) {
	drop := 1
	if len(optionalDrop) == 1 {
		drop = optionalDrop[0]
	}

	if s.runnerCommand() == "" {
		return
	}

	s.psgmutex.RLock()
	group, existed := s.previouslyScheduledGroups[schedulerGroup]
	hasSkippedGroups := s.hasSkippedScheduledGroups()
	s.psgmutex.RUnlock()

	if hasSkippedGroups {
		defer s.triggerReadyAddedCallback(ctx)
	}

	if !existed {
		return
	}

	count := group.decrement(drop)
	if count >= 0 {
		s.scheduleRunnersAsync(ctx, group.clone(count))
	}
}

// hasSkippedScheduledGroups reports whether any previously scheduled group had
// jobs skipped due to limits. Must be called with s.psgmutex held.
func (s *Server) hasSkippedScheduledGroups() bool {
	for _, scheduledGroup := range s.previouslyScheduledGroups {
		if scheduledGroup.hasSkips() {
			return true
		}
	}

	return false
}

// getBadServers converts the slice of cloud.Server objects we hold in to a
// slice of badServer structs.
func (s *Server) getBadServers() []*BadServer {
	s.bsmutex.RLock()

	bs := make([]*BadServer, 0, len(s.badServers))
	for _, server := range s.badServers {
		bs = append(bs, cloudServerToBadServer(server))
	}

	s.bsmutex.RUnlock()

	return bs
}

// cloudServerToBadServer converts a cloud.Server to a BadServer.
func cloudServerToBadServer(server *cloud.Server) *BadServer {
	return &BadServer{
		ID:      server.ID,
		Name:    server.Name,
		IP:      server.IP,
		Date:    time.Now().Unix(),
		IsBad:   server.IsBad(),
		Problem: server.PermanentProblem(),
	}
}

// killBadCloudServers confirms currently bad servers are dead. Supply it
// badservers from getBadServers(), and get back the ones actually killed, plus
// affected jobs. Optionally supply a non-blank server id to only work on that
// one, if it is amongst the bad servers.
func (s *Server) killBadCloudServers(ctx context.Context, servers []*BadServer, onlyid string) ([]*BadServer, []*Job) {
	// first destroy or confirm dead currently bad servers
	confirmed, serverIDs := s.confirmBadServersDead(ctx, servers, onlyid)

	clog.Debug(ctx, "confirmed bad servers as dead", "number", len(confirmed))

	// now kill running or lost jobs on those servers. Note that the delay
	// between destroying the servers and managing to eg. bury the affected jobs
	// with the killJob() call below can result in scheduler churn, where it
	// tries to bring up new servers for jobs we're seconds away from burying.
	// *** I don't think there's much to be done about that though; we must be
	// sure the servers are really dead before confirming jobs are dead.
	jobs := s.killJobsOnServers(ctx, serverIDs)

	return confirmed, jobs
}

// confirmBadServersDead destroys (or confirms already dead) the given bad
// servers, optionally restricted to onlyid, returning the confirmed servers and
// the set of their IDs.
func (s *Server) confirmBadServersDead(ctx context.Context, servers []*BadServer,
	onlyid string) ([]*BadServer, map[string]bool) {
	var confirmed []*BadServer

	serverIDs := make(map[string]bool)

	s.bsmutex.Lock()
	defer s.bsmutex.Unlock()

	for _, badServer := range servers {
		if !badServer.IsBad {
			continue
		}

		if onlyid != "" && onlyid != badServer.ID {
			continue
		}

		server := s.badServers[badServer.ID]
		delete(s.badServers, badServer.ID)

		if server != nil && server.IsBad() {
			s.destroyBadCloudServer(ctx, server)
		}

		confirmed = append(confirmed, badServer)

		serverIDs[badServer.ID] = true
	}

	return confirmed, serverIDs
}

// destroyBadCloudServer destroys the given server and removes info about this
// from the web interface. Only call while holding the bsmutex lock.
func (s *Server) destroyBadCloudServer(ctx context.Context, server *cloud.Server) {
	if err := server.Destroy(ctx); err != nil {
		clog.Warn(ctx, "server was bad but could not be destroyed", "server", server.ID, "err", err)

		return
	}

	bs := cloudServerToBadServer(server)
	bs.IsBad = false

	// make the message in the web interface about this server go away
	s.badServerCaster.Send(bs)
}

// killCloudServer is like killBadCloudServers(), but works only on the server
// with the given host name (returning it as a BadServer if found), and doesn't
// care if we currently consider it bad.
func (s *Server) killCloudServer(ctx context.Context, hostName string) (*BadServer, []*Job) {
	host := s.scheduler.GetHost(hostName)
	if host == nil {
		clog.Warn(ctx, "request to kill a non-existent host", "host", hostName)

		return nil, nil
	}

	server, ok := host.(*cloud.Server)
	if !ok {
		clog.Error(ctx, "killCloudServer host was not a cloud.Server", "host", host)

		return nil, nil
	}

	server.GoneBad("manually killed")

	s.bsmutex.Lock()
	delete(s.badServers, server.ID)
	s.destroyBadCloudServer(ctx, server)
	s.bsmutex.Unlock()

	return cloudServerToBadServer(server), s.killJobsOnServers(ctx, map[string]bool{server.ID: true})
}

// getSetLimitGroup does the server side of Client.GetOrSetLimitGroup(), taking
// the same argument. The string return value is one of our Err* constants.
func (s *Server) getSetLimitGroup(ctx context.Context, group string) (*limiter.GroupData, string, error) {
	name, limit := s.splitSuffixedLimitGroup(group)

	if limit == nil {
		return s.limiter.GetLimit(ctx, name), "", nil
	}

	if err := s.setLimitGroup(ctx, name, limit); err != nil {
		return limiter.NewCountGroupData(-1), ErrDBError, err
	}

	return limit, "", nil
}

// setLimitGroup persists a limit group and gives the limiter the change, as an
// add does, then re-triggers scheduling.
//
// Unlike an add, it then gives the limiter the group's stored limit even if the
// database reports it unchanged, so that setting a limit again repairs a limiter
// that disagrees with the database. A time-based group, whose limit comes from
// its name and is never stored, is left alone.
func (s *Server) setLimitGroup(ctx context.Context, name string, limit *limiter.GroupData) error {
	if err := s.storeLimitGroups(map[string]*limiter.GroupData{name: limit}); err != nil {
		return err
	}

	if limit.IsCount() || !limit.IsValid() {
		if err := s.applyStoredLimitGroups([]string{name}); err != nil {
			return err
		}
	}

	s.triggerReadyAddedCallback(ctx)

	return nil
}

// splitSuffixedLimitGroup parses a limit group that might be suffixed with a
// colon and the limit of that group. Returns the group name, and if the final
// bool is true, the int will be the desired limit for that group.
func (s *Server) splitSuffixedLimitGroup(group string) (string, *limiter.GroupData) {
	return limiter.NameToGroupData(group)
}

// storeWebSocketConnection stores a connection and returns a unique identifier
// so that it can be later closed with closeWebSocketConnection(unique) or
// during Server shutdown.
func (s *Server) storeWebSocketConnection(conn *websocket.Conn) (string, bool) {
	s.ssmutex.RLock()
	defer s.ssmutex.RUnlock()

	if !s.up {
		return "", false
	}

	s.wsmutex.Lock()
	defer s.wsmutex.Unlock()

	s.wsHandlerWG.Add(statusWebSocketWorkerCount)

	unique := logext.RandId(webSocketIDLength)
	s.wsconns[unique] = conn
	s.wsWriteMutexes[unique] = &wsConnWriter{}

	return unique, true
}

// closeWebSocketConnection closes the connection that was stored with
// storeWebSocketConnection() and that returned the given unique string.
// Closing it this way means that during Server shutdown we won't try and close
// it again.
func (s *Server) closeWebSocketConnection(ctx context.Context, unique string) {
	s.wsmutex.Lock()

	conn, found := s.wsconns[unique]
	if found {
		delete(s.wsconns, unique)
		delete(s.wsWriteMutexes, unique)
	}

	s.wsmutex.Unlock()

	if found {
		err := conn.Close()
		if err != nil {
			clog.Warn(ctx, "websocket close failed", "err", err)
		}
	}
}

// shutdown stops listening to client connections, close all queues and
// persists them to disk.
//
// Does nothing if already shutdown.
//
// For now it also kills all currently running jobs so that their runners don't
// stay alive uselessly. *** This adds 15s to our shutdown time...
func (s *Server) shutdown(ctx context.Context, reason string, wait bool, stopSigHandling bool) {
	if !s.beginShutdown(ctx, stopSigHandling) {
		return
	}

	// stop the background startup goroutines (prior-state recovery and the
	// one-time complete-counter backfill) before touching the scheduler, DB or
	// queue below, so their late work can't race the teardown: no
	// scheduler.Recover after scheduler.Cleanup, no DB ops after db.close, and
	// no enqueue while s.q.Destroy runs.
	s.stopBackgroundStartupTasks()

	// that wait includes publication, so nothing can write the sidecar after
	// this: remove it here so it does not outlive a manager stopped inside the
	// startup window (spec E4).
	s.startupStatus.remove()

	// and so publication can no longer need the reservations either.
	s.portReservations.release()

	s.waitForRunnersToDie(ctx, wait)

	// stop the scheduler
	s.scheduler.Cleanup(ctx)

	s.closeWebSockets(ctx)
	s.wsHandlerWG.Wait()

	s.badServerCaster.Close()
	s.schedCaster.Close()
	s.statusCaster.Close()

	s.shutdownHTTPServer(ctx)

	shutdownPprofServer(ctx, s.pprofServer)

	s.closeServerCommsAndDB(ctx)

	// wait for our goroutines to finish
	s.wg.Wait(ServerShutdownWaitTime)

	// with no requests left to warn about, log what the warnings still counted
	s.warns.stop()

	s.waitForPortsClosed(ctx)

	// clean up our queues and empty everything out to be garbage collected,
	// in case the same process calls Serve() again after this
	if err := s.q.Destroy(); err != nil {
		clog.Warn(ctx, "server shutdown queue destruction failed", "err", err)
	}

	if wasBlocking := s.resetStateAfterShutdown(); wasBlocking {
		s.done <- Error{"Serve", "", reason}
	}
}

// closeServerCommsAndDB closes the command line interface, command socket and
// database.
//
// Stopping the readers is skipped when publication never started them (a
// shutdown inside the startup window, spec E3): nothing would ever close
// clientHandlingDone, so waitForClientHandling would burn a whole
// ServerShutdownWaitTime and log a spurious timeout warning.
func (s *Server) closeServerCommsAndDB(ctx context.Context) {
	// close our command line interface
	s.closeClientSubscriptions()

	// end the backups clients are fetching, and refuse any more, before the
	// store's close below, which would wait for them: so no backup is left
	// running, and no chunk request starts one, once the store is closing
	s.backupStreams.close()

	if s.clientHandlingStarted() {
		close(s.stopClientHandling)
		s.waitForClientHandling(ctx)
	}

	time.Sleep(s.timings.ShutdownSocketWait)

	if err := s.sock.Close(); err != nil {
		clog.Warn(ctx, "server shutdown socket close failed", "err", err)
	}

	s.stopDeletes()
	s.waitForDeletes(ctx)

	// close the database
	if err := s.db.close(ctx); err != nil {
		clog.Warn(ctx, "server shutdown database close failed", "err", err)
	}
}

// resetStateAfterShutdown clears the queue and shutdown flags so the same
// process can Serve() again, returning whether a caller was blocking in Block().
func (s *Server) resetStateAfterShutdown() bool {
	// nil under ssmutex, since the Drain() goroutine reads s.q under it
	s.ssmutex.Lock()
	s.q = nil
	s.ssmutex.Unlock()

	s.krmutex.Lock()
	s.killRunners = false
	s.deletesStopped = false
	s.krmutex.Unlock()

	s.ssmutex.Lock()
	defer s.ssmutex.Unlock()

	s.drain = false
	wasBlocking := s.blocking
	s.blocking = false

	return wasBlocking
}

// beginShutdown marks the server as down (so touches return a kill signal) and
// unschedules its groups, returning false if the server was already down.
func (s *Server) beginShutdown(ctx context.Context, stopSigHandling bool) bool {
	s.ssmutex.Lock()

	if !s.up {
		s.ssmutex.Unlock()

		return false
	}

	if stopSigHandling {
		close(s.stopSigHandling)
	}

	// a hand-built test Server has none
	if s.stopping != nil {
		close(s.stopping)
	}

	s.unscheduleAllGroups(ctx)

	// change touch to always return a kill signal
	s.up = false
	s.drain = true
	s.ServerInfo.Mode = ServerModeDrain
	s.ssmutex.Unlock()

	s.krmutex.Lock()
	s.killRunners = true
	s.krmutex.Unlock()

	// a caller waiting for publication must not wait forever on a server that is
	// being stopped, and publication is skipped once bgCtx is cancelled - which
	// stopBackgroundStartupTasks does immediately after this returns (spec E2).
	s.closeServing()

	return true
}

// unscheduleAllGroups unschedules every previously scheduled group. Must be
// called with s.ssmutex held.
func (s *Server) unscheduleAllGroups(ctx context.Context) {
	s.psgmutex.Lock()
	defer s.psgmutex.Unlock()

	for name, group := range s.previouslyScheduledGroups {
		s.scheduleRunners(ctx, group.clone(0))
		delete(s.previouslyScheduledGroups, name)
	}
}

// waitForRunnersToDie waits long enough for runners to have attempted a touch
// (and so learn they should die) and, if wait is set, polls until none remain.
//
// It waits at most ShutdownRunnerWait in all, so that the rest of the shutdown
// (the scheduler cleanup, which kills any runners still left, and saving the
// database) always happens: a runner whose command survived being killed, or
// that never touched, would otherwise keep the manager waiting for ever. A
// runner still alive then can report its job to the next manager, which
// recovers the job as still running, just as after a crash.
func (s *Server) waitForRunnersToDie(ctx context.Context, wait bool) {
	if shutdownRunnersWaitHook != nil {
		shutdownRunnersWaitHook()
	}

	start := time.Now()
	giveUp := time.NewTimer(s.timings.ShutdownRunnerWait)

	defer giveUp.Stop()

	if s.HasRunners(ctx) {
		// wait until everything must have attempted a touch
		select {
		case <-time.After(s.timings.TouchInterval):
		case <-giveUp.C:
			s.logGaveUpOnRunners(ctx, start)

			return
		}
	}

	// wait for the runners to actually die
	if !wait {
		return
	}

	ticker := time.NewTicker(serverShutdownRunnerTickerTime)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			if !s.HasRunners(ctx) {
				return
			}
		case <-giveUp.C:
			if s.HasRunners(ctx) {
				s.logGaveUpOnRunners(ctx, start)
			}

			return
		}
	}
}

// closeWebSockets closes and forgets every open websocket connection.
func (s *Server) closeWebSockets(ctx context.Context) {
	s.wsmutex.Lock()
	defer s.wsmutex.Unlock()

	for unique, conn := range s.wsconns {
		if errc := conn.Close(); errc != nil {
			clog.Warn(ctx, "server shutdown failed to close a websocket", "err", errc)
		}

		delete(s.wsconns, unique)
		delete(s.wsWriteMutexes, unique)
	}
}

// shutdownHTTPServer shuts the web interface down, forcing completion after
// httpServerShutdownTime because a graceful shutdown is slow due to a fixed
// 500ms poll.
//
// s.httpServer is set inside serveWebInterface, which publication runs only once
// prior-state recovery has ended, so a SIGTERM inside the startup window arrives
// with nothing to shut down (spec E3).
func (s *Server) shutdownHTTPServer(ctx context.Context) {
	if s.httpServer == nil {
		return
	}

	httpCtx, cancel := context.WithTimeout(ctx, ServerShutdownWaitTime)

	go func() {
		<-time.After(httpServerShutdownTime)
		cancel()
	}()

	err := s.httpServer.Shutdown(httpCtx)
	if err != nil && !errors.Is(err, context.Canceled) {
		clog.Warn(ctx, "server shutdown of web interface failed", "err", err)
	}
}

// waitForPortsClosed blocks until the command and web ports this server bound
// are no longer being listened to (which is the best proxy we have for them
// being free). localPortListening closes any open connection as a side effect.
//
// Since publication moved the binds past Serve's return (spec E1), a manager
// stopped inside the startup window, or whose publication could not bind, holds
// neither port. It must not wait on them then: something else may be listening
// there, and this loop has neither a deadline nor a context check, so it would
// never return.
func (s *Server) waitForPortsClosed(ctx context.Context) {
	ports := s.portsBound()

	for {
		stillUp := slices.ContainsFunc(ports, func(port string) bool {
			return localPortListening(ctx, port, portCheckDialTimeout)
		})

		if !stillUp {
			return
		}
	}
}

// subscribeToJobs adds the specified jobs to a status websocket subscription.
func (s *Server) subscribeToJobs(subscriptionID string, jobKeys []string) {
	if len(jobKeys) == 0 {
		return
	}

	sub, exists := s.clientSubscription(subscriptionID)
	if !exists {
		return
	}

	sub.addKeys(jobKeys)
}

// unsubscribeFromJob removes a specific job, or all jobs when jobKey is empty,
// from a status websocket subscription.
func (s *Server) unsubscribeFromJob(subscriptionID string, jobKey string) {
	sub, exists := s.clientSubscription(subscriptionID)
	if !exists {
		return
	}

	sub.removeKey(jobKey)
}
