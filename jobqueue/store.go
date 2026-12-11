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
	"slices"
	"time"

	"github.com/VertebrateResequencing/wr/clog"
	"github.com/VertebrateResequencing/wr/internal"
	"github.com/VertebrateResequencing/wr/jobqueue/scheduler"
	"github.com/VertebrateResequencing/wr/limiter"
)

const (
	// dbDelimiter separates the parts of a compound key, as bbolt's lookup
	// keys did.
	dbDelimiter = "_::_"

	// dbFilePermission is the mode of the files a store creates.
	dbFilePermission = 0o600
)

// managerDBOpenTimeout bounds how long a manager's open waits for the store
// lock (and the converter's for a bbolt file's lock) before failing with
// ErrDBLocked (spec E7). Without it a second manager started while the first is
// still in its startup window would block indefinitely and then acquire the
// database the instant the winner exits - which collides with the documented
// rollback procedure, since it would start writing to the file being restored.
//
// 30s is not derived from ServerShutdownWaitTime: the lock is held well past it,
// because a close makes a final backup before releasing it, which at
// production's size on NFS can alone exceed 30s. It sits between the
// bounded waits inside a shutdown and the at least 120s wr manager stop itself
// allows (daemonStopGiveup), so a start racing a prompt shutdown still wins the
// lock while a start racing a slow one fails with a message naming the file
// rather than lurking until the winner exits. The cost is real and accepted: a restart
// that overlaps a slow shutdown can now fail and need retrying.
//
// It is a package var (not user-configurable) purely so tests can shorten it,
// which is also what keeps their harness deadlines short.
//
//nolint:gochecknoglobals // internal tuning knob; a var only so tests can vary it
var managerDBOpenTimeout = 30 * time.Second

// ErrDBLocked is returned by lockStore when another wr manager holds
// the database lock. It is deliberately NOT treated as a corrupt database: the
// restore-from-backup path would unlink the live file out from under the running
// manager and come up on a stale backup, on a fresh inode so the flock protects
// nothing (spec E7).
var ErrDBLocked = errors.New("another wr manager holds this database")

// ErrDBUnreadable is returned by an open when the database exists but could not
// be opened for a reason that says nothing about its contents.
var ErrDBUnreadable = errors.New("could not open the database")

// errDBClosed is returned when an operation is attempted on a closed database.
var errDBClosed = errors.New("database closed")

// jobExitUpdatePollInterval is how often retrieveJobStd polls for in-progress
// updateJobAfterExit() calls to complete.
const jobExitUpdatePollInterval = 10 * time.Millisecond

// archiveOutcome is what writing the archive of a job's successful completion
// did.
type archiveOutcome int

const (
	// archiveNotWritten failed to write anything.
	archiveNotWritten archiveOutcome = iota
	// archiveRemovedLive recorded the job complete and removed it from the live
	// jobs.
	archiveRemovedLive
	// archiveKeptLive recorded the job complete but kept it live, as it was
	// marked to run again once its run ended (Job.RerunAfterRun). A job an add's
	// rerun guard keeps live is archiveRemovedLive instead (see
	// Job.archiveOutcomeLocked).
	archiveKeptLive
	// archiveAlreadyWritten wrote nothing, because another archive of the same
	// completion already had (see Job.archivedEndTime).
	archiveAlreadyWritten
)

// pendingCommit is one write's durability: WaitWithin reports done false while
// the write is not yet durable, and its result once it is done. A d of 0 or
// less only checks.
type pendingCommit interface {
	WaitWithin(d time.Duration) (done bool, err error)
}

// store is how the server reaches its persistent storage: the live jobs, their
// history, and the environments, limits and learned requirements beside them.
// *logStore implements it.
//
// The rerun guard methods carry an ordering promise: an archive recorded after
// a guard registered sees it, and the addStored function a store gives
// rerunGuards.archiving reports true only if the add's first job was committed
// before the archive was recorded.
//
//nolint:interfacebloat // the whole storage surface the server uses, as one seam
type store interface {
	// depReader answers dependency resolution on the control paths, one read
	// at a time.
	depReader

	recoverIncompleteJobs() ([]*Job, runStateRecovery, error)
	resolveDependencies(ctx context.Context, jobs []*Job,
		groups depGroupState) ([]resolvedJob, error)
	close(ctx context.Context) error
	backup(w io.Writer) error
	upgradedOnOpen() bool

	storeNewJobsGuarded(ctx context.Context, jobs []*Job, ignoreAdded bool,
		guard *rerunGuard) (storedNewJobs, error)
	registerRerunGuard() *rerunGuard
	releaseRerunGuard(g *rerunGuard)
	storeEnv(env []byte) (string, error)
	storeLimitGroups(groups map[string]*limiter.GroupData) (changed,
		removed []string, err error)
	storeRepGroupLookups(ctx context.Context, jobs []*Job) error
	checkIfComplete(key string) (bool, error)

	updateJobRunStateDurable(job *Job) error
	reserveRunState(job *Job) (pendingCommit, error)
	updateJobAfterChangeDurable(job *Job) error
	updateJobAfterExit(ctx context.Context, job *Job, stdo, stde []byte,
		forceStorage bool)
	updateJobAfterExitDurable(job *Job, stdo, stde []byte,
		forceStorage bool) error
	expectJobExitUpdate() func()
	archiveCompletion(key string, job *Job) (archiveOutcome, error)

	queueJobChange(ctx context.Context, job *Job, change func(*Job))

	deleteLiveJobs(ctx context.Context, keys []string) error
	modifyLiveJobs(ctx context.Context, oldKeys []string, jobs []*Job) error
	storeLiveForRerun(jobs []*Job) error
	storeRunningRerunMarks(jobs []*Job) error

	retrieveCompleteJobsByKeys(keys []string) ([]*Job, error)
	retrieveCompleteJobsByRepGroup(repgroup string) ([]*Job, error)
	retrieveOldestCompleteJobsByRepGroup(repgroup string,
		query completeJobsQuery) (*completeJobsPage, error)
	retrieveCompleteJobStatusByRepGroup(repgroup string,
		includeDetails bool) (*RepGroupStatus, error)
	retrieveCompleteJobsRecent(cutoff time.Time) ([]*Job, error)
	retrieveLastCompletionTimeByRepGroup(
		repGroups []string) (map[string]time.Time, error)
	repGroupHasHistory(repGroup string) bool
	retrieveRepGroups() ([]string, error)
	spendArchivedBytesByRepGroup(repgroup string,
		budget *archivedBytesBudget) error
	retrieveJobStd(ctx context.Context, jobkey string) (stdo, stde []byte)

	retrieveEnv(ctx context.Context, envkey string) []byte
	retrieveLimitGroup(ctx context.Context, group string) *limiter.GroupData
	retrieveStoredLimits(groups []string) ([]int64, error)

	cachedReqGroupRecs(reqGroup string) (*scheduler.Requirements, bool)
	refreshReqGroupRecs(reqGroup string) *scheduler.Requirements
	refreshReqGroupRecsLater(reqGroup string)
	warmReqGroupRecs(jobs []*Job)
	reqStatChanges() uint32
	setReqStatRefreshInterval(d time.Duration)
	setRecRounding(secRound, mbRound int)
}

// openStore opens the store described by cfg, returning it along with any
// startup message for the user. Before anything else it takes the store lock
// beside cfg.dbFile (see lockStore), which the store holds until it closes.
// Then it wipes the store if cfg asks for a development wipe (see
// wipeDevStore). It opens the log store in spec E2's order (see
// openLogStoreInOrder), converting a bbolt file at dbFile and restoring from
// backup as that says. An error saying dbFile is not a store says what to do
// (see adviseStart).
//
// If the WR_STORE_RECORD env var names a file, the store returned records every
// call made to it there (see recordingStore); otherwise it is not wrapped at
// all, so recording costs nothing unless asked for.
func openStore(ctx context.Context, cfg storeConfig) (store, string, error) {
	cfg = cfg.cleaned()

	s, msg, err := openStoreUnwrapped(ctx, cfg)
	if err != nil {
		return nil, msg, adviseStart(err, cfg.dbFile)
	}

	path := os.Getenv(storeRecordEnv)
	if path == "" {
		return s, msg, nil
	}

	recording, err := newRecordingStore(ctx, s, path)
	if err != nil {
		return nil, msg, errors.Join(err, s.close(ctx))
	}

	return recording, msg, nil
}

// openStoreUnwrapped opens the log store, unwrapped. The manager is
// unreachable for the whole of this and the recovery phases that follow it, so
// each phase reports its own elapsed time at warn, where the default log level
// shows it and an operator sizing the startup window can see where the time
// went (dep-granularity spec E9); this is the first.
func openStoreUnwrapped(ctx context.Context, cfg storeConfig) (s store, msg string, err error) {
	started := time.Now()

	defer func() {
		if err == nil {
			clog.Warn(ctx, "recovering: opened database", "db", cfg.configuredDBFile,
				"elapsed", time.Since(started).Round(time.Millisecond))
		}
	}()

	cfg = cfg.cleaned()

	lock, err := lockStoreResolving(ctx, &cfg)
	if err != nil {
		return nil, "", err
	}

	if err = wipeDevStore(ctx, cfg); err != nil {
		return nil, "", errors.Join(namedUnder(err, cfg.dbFile, cfg.configuredDBFile), lock.release())
	}

	return openLogStoreInOrder(ctx, cfg, lock)
}

// storeConfig is what openStore needs to open a store.
type storeConfig struct {
	dbFile, dbBkFile, deployment string
	// configuredDBFile is dbFile as configured, before lockStoreResolving
	// follows any symbolic link at it. The ".upgrade" sidecar that `wr manager
	// start` and `wr manager status` read is beside it, and the open's
	// messages and logs name it.
	configuredDBFile        string
	wipeDevDB, forceBackups bool
}

// cleaned returns cfg with its dbFile and dbBkFile cleaned (see
// cleanStorePath).
func (cfg storeConfig) cleaned() storeConfig {
	cfg.dbFile = cleanStorePath(cfg.dbFile)
	cfg.dbBkFile = cleanStorePath(cfg.dbBkFile)

	return cfg
}

// cleanStorePath returns path, a dbFile or a dbBkFile, as internal.CleanPath
// gives it, so that a path configured with a trailing slash, such as "queue.db/",
// names the same file as one without, and the names made by adding to it,
// such as its lock (dbFile + ".lock"), and the ".corrupt", ".restoring" and
// ".upgrade" beside it, are beside it, not in it: else two managers, one
// configured with the slash, would each lock a different file and open the
// same store. Every entry point that takes a dbFile cleans it first, and its
// messages and errors name it cleaned, as wr's config already gives a
// relative path joined to the manager directory, which cleans it. A path
// holding a ".." element keeps it, as wr's config does, so its lock and
// sidecars are beside the file the kernel reaches through a linked directory
// before the "..", where resolveDBFile has the store worked on; its "."
// elements are dropped. If a path's last element is "." or "..", as a
// relative "." or "x/.." keeps after cleaning, the lock and ".upgrade" are
// made beside the absolute path the kernel reaches by it (see
// internal.SidecarBase), not in the store. "" (no backup) and an S3 location
// are returned as they are.
func cleanStorePath(path string) string {
	if path == "" || internal.InS3(path) {
		return path
	}

	return internal.CleanPath(path)
}

// lockStoreResolving takes the lock of the store cfg names, beside its dbFile
// as configured, which it records in cfg.configuredDBFile, then, for a log
// store, sets cfg.dbFile to the path that resolveDBFile gives it.
func lockStoreResolving(ctx context.Context, cfg *storeConfig) (*storeLock, error) {
	cfg.configuredDBFile = cfg.dbFile

	lock, err := lockStore(ctx, cfg.dbFile)
	if err != nil {
		return lock, err
	}

	if cfg.dbFile, err = resolveDBFile(cfg.dbFile); err != nil {
		return nil, errors.Join(unreadableOr(err, cfg.configuredDBFile), lock.release())
	}

	return lock, nil
}

// adviseStart returns err, of a manager start's open of dbFile, as
// configured, saying what to do if it is errNotStoreOrFile, or the
// ErrDBUnreadable of a dbUnreadableError, whose messages give no advice, or
// adding "and start wr again" to the advice of a refusal whose advice does
// not say so (see startAdvice), as other users of a store directory,
// such as `wr manager compact`, and a backup tick start no manager, so advice
// to start wr again does not fit them.
func adviseStart(err error, dbFile string) error {
	if advice := startAdvice(err); advice != "" {
		return fmt.Errorf("%w%s", err, advice)
	}

	if unreadable, ok := errors.AsType[*dbUnreadableError](err); ok && unreadable != nil {
		return fmt.Errorf("%w, so resolve the reported problem and start wr again", err)
	}

	if !errors.Is(err, errNotStoreOrFile) {
		return err
	}

	return fmt.Errorf("%w; move %s aside or configure another managerdbfile, and start wr again", err, dbFile)
}

// hasStartAdvice reports whether adviseStart adds advice to err, as its
// message says what to do already or, for errNotStoreOrFile, adviseStart says
// it.
func hasStartAdvice(err error) bool {
	unreadable, ok := errors.AsType[*dbUnreadableError](err)

	return startAdvice(err) != "" || (ok && unreadable != nil) || errors.Is(err, errNotStoreOrFile)
}

// startAdvice returns what a manager start adds to the advice of a refusal
// that says what to do but not to start wr again: " and start wr again" to
// that of errStoreNameTaken, errStoreForeignFile, a restore's
// errBackupNameTaken or errLeftoverNotWrs, or a conversion's
// errBoltPreExists, to move their entries aside, and
// ", and start wr again" to errCorruptBesideDBFile's list of what to do; or,
// to errDBFileChanged, which says nothing of what to do, what that is; or ""
// for any other error.
func startAdvice(err error) string {
	switch {
	case errors.Is(err, errCorruptBesideDBFile):
		return ", and start wr again"
	case errors.Is(err, errDBFileChanged):
		return "; stop what else writes to it, and start wr again"
	case slices.ContainsFunc([]error{errStoreNameTaken, errStoreForeignFile, errBackupNameTaken,
		errLeftoverNotWrs, errBoltPreExists}, func(refusal error) bool { return errors.Is(err, refusal) }):
		return " and start wr again"
	default:
		return ""
	}
}
