/*******************************************************************************
 * Copyright (c) 2016-2021, 2024-2026 Genome Research Ltd.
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

// This file contains functions for interacting with our database, which is
// boltdb, a simple key/val store with transactions and hot backup ability.
// We don't use a generic ORM for boltdb like Storm, because we can do custom
// queries that are multiple times faster than what Storm can do.

import (
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/VertebrateResequencing/muxfys/v5"
	"github.com/VertebrateResequencing/wr/clog"
	"github.com/VertebrateResequencing/wr/internal"
	"github.com/VertebrateResequencing/wr/limiter"
	"github.com/gofrs/uuid/v5"
	lru "github.com/hashicorp/golang-lru/arc/v2"
	"github.com/sb10/waitgroup"
	"github.com/ugorji/go/codec"
	bolt "go.etcd.io/bbolt"
	berrors "go.etcd.io/bbolt/errors"
)

const (
	dbDelimiter                   = "_::_"
	jobStatWindowPercent          = float32(5)
	dbFilePermission              = 0o600
	rgEndTimeBytes                = 8
	endTimeBytes                  = 8
	envCacheSize                  = 12
	minimumTimeBetweenBackups     = 30 * time.Second
	dbRunningTransactionsWaitTime = 1 * time.Minute

	// backupDirtyPollInterval is how often the backup ticker checks the
	// (lock-free) backupDirty flag. This is only the CHECK cadence: actual
	// backups stay spaced out by backupWait (>= minimumTimeBetweenBackups) via
	// waitBeforeBackup. A short cadence preserves the pre-fix behaviour that the
	// first backup after activity is prompt (only subsequent ones are spaced),
	// which several backup regression tests rely on.
	backupDirtyPollInterval = 1 * time.Second

	// offlineDBOpenTimeout bounds how long each bbolt open by the offline
	// subcommand (CompactDBFileStats) waits for the BoltDB file lock before
	// erroring. CompactDBFileStats first waits up to managerDBOpenTimeout for
	// the store lock (dbFile + ".lock"), so these opens normally get the bbolt
	// lock at once. The up-check in cmd guards against a running manager, but
	// if that check is fooled (e.g. a missing token file) and an older wr
	// manager, which does not take the store lock, still holds the bbolt lock,
	// a bounded timeout makes the subcommand fail cleanly instead of blocking
	// forever.
	// The manager's own initDB opens are bounded too, by managerDBOpenTimeout.
	offlineDBOpenTimeout = 10 * time.Second

	// s3ProfilePathParts is the number of parts in a "profile@path" S3 spec.
	s3ProfilePathParts = 2
)

//nolint:gochecknoglobals // bucket names are shared BoltDB keys.
var (
	bucketJobsLive         = []byte("jobslive")
	bucketJobsComplete     = []byte("jobscomplete")
	bucketRTK              = []byte("repgroupToKey")
	bucketRGs              = []byte("repgroups")
	bucketLGs              = []byte("limitgroups")
	bucketDTK              = []byte("depgroupToKey")
	bucketDepGroups        = []byte("depgroups")
	bucketRDTK             = []byte("reverseDepgroupToKey")
	bucketJobLookupEntries = []byte("jobLookupEntries")
	bucketEnvs             = []byte("envs")
	bucketStdO             = []byte("stdo")
	bucketStdE             = []byte("stde")
	bucketJobRAM           = []byte("jobRAM")
	bucketJobDisk          = []byte("jobDisk")
	bucketJobSecs          = []byte("jobSecs")
	bucketRGEndTime        = []byte("repgroupEndTime") //nolint:gochecknoglobals
	bucketEndTimeToKey     = []byte("endTimeToKey")    //nolint:gochecknoglobals
)

// Rec* variables are only exported for testing purposes (*** though they should
// probably be user configurable somewhere...).
//
//nolint:gochecknoglobals // exported tunables, overridable by tests
var (
	RecMBRound  = 100 // when we recommend amount of memory to reserve for a job, we round up to the nearest RecMBRound MBs
	RecSecRound = 1   // when we recommend time to reserve for a job, we round up to the nearest RecSecRound seconds
)

// managerDBOpenTimeout bounds how long the manager's initDB waits for the
// BoltDB file lock before failing with ErrDBLocked (spec E7). Without it bbolt
// retries the flock every 50ms forever, so a second manager started while the
// first is still in its startup window blocks indefinitely and then acquires the
// database the instant the winner exits - which collides with the documented
// rollback procedure, since it would start writing to the file being restored.
//
// 30s is not derived from ServerShutdownWaitTime: the lock is held well past it,
// because db.close copies the whole database to db_bk before closing bolt, and
// at production's 7GB on NFS that copy alone can exceed 30s. It sits between the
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

// ErrDBLocked is returned by initDB and lockStore when another wr manager holds
// the database file lock. It is deliberately NOT treated as a corrupt database: the
// restore-from-backup path would unlink the live file out from under the running
// manager and come up on a stale backup, on a fresh inode so the flock protects
// nothing (spec E7).
var ErrDBLocked = errors.New("another wr manager holds this database")

// ErrDBUnreadable is returned by initDB when the database file exists but could
// not be opened for a reason that says nothing about its contents.
var ErrDBUnreadable = errors.New("could not open the database file")

// errDBClosed is returned when an operation is attempted on a closed database.
var errDBClosed = errors.New("database closed")

// errArchivePanic is returned to the one caller whose archive panicked, so a
// malformed job fails only itself.
var errArchivePanic = errors.New("panic while archiving job")

// errNewJobsPanic is the same for the one add whose bucket puts panicked, so a
// malformed job fails only its own add.
var errNewJobsPanic = errors.New("panic while storing new jobs")

// errBestEffortWriteAborted is what a caller waiting on a best-effort drain is
// told when that drain did not commit. It is drainBestEffort's DEFAULT, cleared
// only by a successful write, so a panic inside the transaction body - which
// db.bolt.Update rolls back but does not recover - can never be reported to a
// waiter as a write that reached disk.
var errBestEffortWriteAborted = errors.New("best-effort write transaction aborted")

// errNoRunStateBucket is what a best-effort drain returns if it has a run state
// to write to a database without bucketJobRunState, which initDB creates.
var errNoRunStateBucket = errors.New("database has no job run-state bucket")

// jobExitUpdatePollInterval is how often retrieveJobStd polls for in-progress
// updateJobAfterExit() calls to complete.
const jobExitUpdatePollInterval = 10 * time.Millisecond

// jobStatWindowScaleThreshold is the prior-value count above which the 95th
// percentile window is scaled up proportionally.
const jobStatWindowScaleThreshold = 100

const (
	// storeBatchDivisor, storeBatchGranularity and storeBatchRoundThreshold
	// control storeBatched's batch sizing: it aims for batches of len(data) /
	// storeBatchDivisor, at least storeBatchGranularity, rounded to the nearest
	// storeBatchGranularity.
	storeBatchDivisor        = 10
	storeBatchGranularity    = 1000
	storeBatchRoundThreshold = 500
)

// slowBackupTestDelay is an artificial delay used only in tests (when
// db.slowBackups is set) to make backups take a noticeable amount of time.
const slowBackupTestDelay = 100 * time.Millisecond

const (
	dbUpgradeProgressEntries  = 10000
	dbUpgradeProgressInterval = 2 * time.Second

	// dbUpgradeLogIntervalDefault is how often a database upgrade's progress is
	// logged where a default `wr manager start` can show it (see
	// dbUpgradeReporter). It is far coarser than dbUpgradeProgressInterval, which
	// paces the status sidecar: a rebuild of millions of entries must add tens of
	// manager log lines, not thousands, while still showing an operator that a
	// minutes-long phase is moving. A phase shorter than one interval logs no
	// progress at all, its start and completion lines being enough.
	dbUpgradeLogIntervalDefault = 30 * time.Second
)

// dbUpgradeLogInterval is the live interval. It is a var only so tests can
// shorten it; nothing user-facing changes it.
//
//nolint:gochecknoglobals // internal tuning knob; a var only so tests can vary it
var dbUpgradeLogInterval = dbUpgradeLogIntervalDefault

// compactTxMaxSize bounds the size (bytes) of each bolt.Compact destination
// transaction, so compacting a multi-gigabyte database commits regularly instead
// of buffering the whole copy in one transaction (see bolt.Compact). A value of
// 0 would use a single transaction.
const compactTxMaxSize = 64 * 1024 * 1024

// managerMmapMinHeadroom is the least room to grow that managerInitialMmapSize
// maps beyond a manager database's current size. Growth past the mapping during
// a backup copy stalls the database (see openManagerBolt), and a backup window
// lasts seconds for a small database, in which it cannot grow 4 GiB.
const managerMmapMinHeadroom = 4 << 30

// managerMmapMaxSize caps managerInitialMmapSize for a database that is already
// huge, well within the 256 TiB bbolt can map on amd64 and arm64. (mips64's
// 512 GiB limit is below it, so there a database over about 256 GiB would fail
// to open with "mmap too large"; wr is not released for mips64.)
const managerMmapMaxSize = 1 << 40

// backupCopySyncInterval is how many bytes copyBackup writes to the backup file
// before forcing writeback of that region (see backupCopyWriter.pace). It caps
// the delay a concurrent foreground fdatasync (a bbolt commit, or the log
// store's wal sync that a reservation waits for) can suffer to roughly one
// interval's worth of backup writeback, independent of the DB's size. 8 MiB,
// the freeze-floor minimum the bbolt store was tuned to, cost each such sync up
// to about 150ms on NFS (about 50MB/s), past phase 1's 50ms reservation target
// (.docs/bugfixes/261111-reserve-tail-nfs-4766eb70.md); 1 MiB costs about
// 20ms there and copies at about the same speed.
const backupCopySyncInterval = 1024 * 1024

//nolint:gochecknoglobals // prod-inert test seams for exercising the backup copy's pacing.
var (
	// backupCopySyncBytes is the pacing interval copyBackup uses; it defaults to
	// backupCopySyncInterval and is a var only so tests can shrink it to exercise
	// pacing on a small DB. Production never changes it.
	backupCopySyncBytes int64 = backupCopySyncInterval

	// backupPaceHook, when non-nil, is called at the start of each
	// backupCopyWriter.pace(). It is nil in production and exists only so tests
	// can observe that the backup copy is being paced.
	backupPaceHook func()
)

// archiveTxObserver, when non-nil, is called at the start of every archive's
// transactional work with the id of the write transaction it is being applied in
// and the job key being archived. It is nil in production (a single nil compare
// per archive) and affects no behaviour: it is INERT observability in the style
// of Job.derivations, and exists so the reliable4 coalescing tests can count how
// many SEPARATE write transactions M concurrent archives cost (bolt's Tx.ID is
// unique per write transaction), which is the invariant the coalescing archive
// writer exists to hold.
//
//nolint:gochecknoglobals // prod-inert test seam, like backupPaceHook above.
var archiveTxObserver func(txID int, key []byte)

// dependentsReadHook, when non-nil, is called by storeNewJobs once the add has
// read its live and archived dependents and before it writes anything. It is
// nil in production and exists so tests can have a dependent finish in between.
//
//nolint:gochecknoglobals // prod-inert test seam, like archiveTxObserver above.
var dependentsReadHook func()

// archiveGuardsSeenHook, when non-nil, is called with the key of the job an
// archive's transaction is writing once it has looked at the adds in flight
// (rerunGuards.archiving), before the transaction commits. It is nil in
// production and exists so tests can have an add start in between.
//
//nolint:gochecknoglobals // prod-inert test seam, like archiveTxObserver above.
var archiveGuardsSeenHook func(key []byte)

// dependentsGuardHook, when non-nil, is called by storeNewJobs once the add has
// read its live and archived dependents and before it guards them. It is nil in
// production and exists so tests can have a dependent finish in between.
//
//nolint:gochecknoglobals // prod-inert test seam, like archiveTxObserver above.
var dependentsGuardHook func()

// recoverRunStateDropHook, when non-nil, is called by recoverIncompleteJobs
// once its read has found stale, orphaned or undecodable run-state records and
// before the write transaction that drops them. It is nil in production and
// exists so tests can rewrite a record in between.
//
//nolint:gochecknoglobals // prod-inert test seam, like archiveTxObserver above.
var recoverRunStateDropHook func()

// jobChangeEncodedHook, when non-nil, is called by queueJobChange and
// queueJobRunState once they have encoded the job and before they queue the
// write. It is nil in production and exists so tests can change the job in
// between.
//
//nolint:gochecknoglobals // prod-inert test seam, like archiveTxObserver above.
var jobChangeEncodedHook func()

// jobExitSnapshotHook, when non-nil, is called with a job's key by queueJobExit
// once it has encoded the job and before it queues the write. It is nil in
// production and exists so tests can change the job in between.
//
//nolint:gochecknoglobals // prod-inert test seam, like archiveTxObserver above.
var jobExitSnapshotHook func(key string)

// jobChangeAheadQueueingHook, when non-nil, is called with a job's key by
// queueJobChangeAhead once it has the job's current encoding and before it
// queues the write, with the job still write-locked. It is nil in production
// and exists so tests can try to change the job in between.
//
//nolint:gochecknoglobals // prod-inert test seam, like archiveTxObserver above.
var jobChangeAheadQueueingHook func(key string)

// bestEffortSwappedHook, when non-nil, is called by drainBestEffort once it has
// taken the pending writes and before it writes them. It is nil in production
// and exists so tests can queue a write in between.
//
//nolint:gochecknoglobals // prod-inert test seam, like archiveTxObserver above.
var bestEffortSwappedHook func()

const (
	// newJobsFoldMaxBytes bounds how many encoded key and value bytes the adds
	// folded into ONE write transaction may carry. bbolt holds every page a write
	// transaction dirties in memory until it commits, so an unbounded fold makes
	// the writer's peak memory a function of how deep the add queue got. That
	// matters because an add stays on the folded path until storesNeedChunking
	// splits it, which allows nearly storeBatchGranularity items per bucket, and
	// production's real jobs carry ~25KB commands: a handful of concurrent
	// large-but-unchunked adds would dirty gigabytes. It is also self-amplifying,
	// since a longer commit gives the next fold longer to grow.
	//
	// 32MB sits well above the case this writer exists for and well below anything
	// that threatens the manager. The measured 700-concurrent-single-job-add storm
	// folds ~1,750 puts of ~1.5KB, about 2.6MB, so that whole storm still commits
	// in ONE transaction with an order of magnitude of headroom. It is also a
	// couple of times the ~13.5MB freelist that production's 15GB database rewrites
	// on every commit, so the fixed per-commit cost cannot come to dominate the
	// useful bytes a bounded transaction carries: at production's ~25KB commands a
	// full fold is still ~1,300 jobs.
	newJobsFoldMaxBytes = 32 * 1024 * 1024

	// newJobsFoldMaxPuts bounds how many Puts those same folded adds may make,
	// because bytes alone do not bound the work: a lookup-bucket item is a key with
	// no value at all, so a flood of them costs B+tree splits and rebalances (and a
	// page dirtied per touched node) while barely moving the byte budget.
	//
	// 50,000 is ~20,000 folded single-job adds, each of which is only a couple of
	// puts, so it is more than an order of magnitude past the 700-client storm: in
	// practice newJobsFoldMaxBytes governs the large-add case and this bound only
	// catches a pathological tiny-put flood.
	newJobsFoldMaxPuts = 50000

	// newJobsPreferMaxBytes is the most encoded bytes one add may carry and still
	// have the transaction it is folded into go ahead of the other writers
	// waiting for a write turn (see writeTurns and newJobsWriterKind). It is a
	// size, not a job count: what makes an add costly to let through is how long
	// its transaction writes, and a burst's last add of 618 jobs with 10KB
	// commands, about 6MB, is under the 1,000 jobs at which an add is chunked
	// yet took 5 to 7s on a slow filesystem (item 6.4c of
	// .docs/nohold/phase6.md). 1MB is far above the single-job and few-job adds
	// that a client waits on in a storm (about 1.5KB each), but at production's
	// ~25KB commands an add of about 41 jobs already loses the preference. It is
	// judged per add (newJobsWriterKind), so a fold of many small adds, up to
	// newJobsFoldMaxBytes (32MB), deliberately keeps it: each of those adds has
	// a client waiting on it, and such a fold is the add storm the preference
	// exists for.
	newJobsPreferMaxBytes = 1024 * 1024
)

// ErrArchivedHistoryTooBig is what a request that asks for complete jobs with no
// limit gets when the history it matches is too large to materialise. It is a
// deliberate, operator-visible refusal: the alternative is what production
// actually did, which was to take the manager's heap from 0.35GB to over 12GB
// (and, for 2.15M complete jobs, would be over 12GB again through
// `wr status -o plain`). The message names the way out, since every route to
// this request has one.
var ErrArchivedHistoryTooBig = errors.New("too much completed-job history to return at once: " +
	"re-run with --limit, or a state filter, or -o counts")

// maxArchivedBytesDefault caps how many bytes of encoded archived records ONE
// request that cannot push its limit down (see newCompleteJobsBudget) will
// decode. It is a byte budget rather than a job count because archived records
// vary by three orders of magnitude in size - a job with a 130KB command line
// costs as much as a hundred ordinary ones - so only bytes bound the heap.
// Production's 12.1GB excursion came from roughly 3GB of records; at this cap
// that request is refused instead, while everything that fits (the 154,000-record
// group the 2026-08-20 validation gate measured is ~230MB) is returned exactly as
// before.
const maxArchivedBytesDefault = 256 * 1024 * 1024

// maxArchivedBytes is the live cap. It is a var only so tests can drive it down;
// nothing in the manager writes it, so it needs no synchronisation.
//
//nolint:gochecknoglobals // internal tuning knob; a var only so tests can vary it
var maxArchivedBytes = maxArchivedBytesDefault

const (
	limitGroupUnchanged limitGroupOutcome = iota
	limitGroupChanged
	limitGroupRemoved

	// limitGroupBytes is the number of bytes used to store a limit group's
	// count (a uint64).
	limitGroupBytes = 8
)

// limitGroupWrite is the bucket write that achieving a limit group's outcome
// needs.
type limitGroupWrite int

const (
	limitGroupWriteNone limitGroupWrite = iota
	limitGroupWritePut
	limitGroupWriteDelete
)

// archiveOutcome is what writing the archive of a job's successful completion
// did.
type archiveOutcome int

const (
	// archiveNotWritten failed to write anything.
	archiveNotWritten archiveOutcome = iota
	// archiveRemovedLive recorded the job complete and removed it from the live
	// bucket.
	archiveRemovedLive
	// archiveKeptLive recorded the job complete but kept it in the live bucket, to
	// run again (see archiveJobTx).
	archiveKeptLive
	// archiveAlreadyWritten wrote nothing, because another archive of the same
	// completion already had (see Job.archivedEndTime).
	archiveAlreadyWritten
)

// planLimitGroup decides what should happen to a single limit group: the
// outcome to report, and the bucket write (if any) that achieving it needs. The
// outcome does not imply a write, and vice versa: a group whose limit is being
// forgotten is reported removed whether or not it had a record to delete, while
// a group whose limit is stored again unaltered is reported unchanged without a
// write.
//
// existing is the group's stored limit record, or nil if it has none. Planning
// only reads, so a bbolt store can plan in a read transaction, to find out
// whether a write transaction is needed at all.
func planLimitGroup(existing []byte, limitG *limiter.GroupData) (limitGroupOutcome, limitGroupWrite) {
	if limitG.IsCount() {
		return planLimitGroupStore(existing, limitG.Limit())
	}

	// a time-based group derives its limit from its own name, so is never
	// stored, and naming it changes nothing: the limiter's group for it must be
	// left alone.
	if limitG.IsValid() {
		return limitGroupUnchanged, limitGroupWriteNone
	}

	// what is left is the invalid GroupData that limiter.NewCountGroupData()
	// makes of the negative limit a user gives (name:-1) to forget a group's
	// limit entirely. That has to take any record with it: the limiter vivifies
	// groups from this bucket on demand, so a surviving record brings the
	// removed limit straight back. With no record it is still reported removed,
	// so the limiter forgets any limit it has for the group.
	if existing == nil {
		return limitGroupRemoved, limitGroupWriteNone
	}

	return limitGroupRemoved, limitGroupWriteDelete
}

// planLimitGroupStore decides the outcome and write for a limit group with a
// non-negative limit, given the value currently stored for it (nil if it has
// none).
//
// A limit stored for the first time is a change: until then the group had no
// limit, and the limiter may already be counting its jobs without one, so the
// caller must give the new limit to the limiter.
func planLimitGroupStore(existing []byte, limit int64) (limitGroupOutcome, limitGroupWrite) {
	if existing == nil {
		return limitGroupChanged, limitGroupWritePut
	}

	//nolint:gosec // limit is >= 0 here, so fits in a uint64
	if binary.BigEndian.Uint64(existing) == uint64(limit) {
		return limitGroupUnchanged, limitGroupWriteNone
	}

	return limitGroupChanged, limitGroupWritePut
}

// sobsd ('slice of byte slice doublets') implements sort interface so we can
// sort a slice of []byte doublets, sorting on the first byte slice, needed for
// efficient Puts in to the database.
type sobsd [][2][]byte

func (s sobsd) Len() int {
	return len(s)
}

func (s sobsd) Swap(i, j int) {
	s[i], s[j] = s[j], s[i]
}

func (s sobsd) Less(i, j int) bool {
	cmp := bytes.Compare(s[i][0], s[j][0])

	return cmp == -1
}

// sobsdStorer is the kind of function that stores the contents of a sobsd in
// a particular bucket.
type sobsdStorer func(bucket []byte, encodes sobsd) (err error)

// sobsdPutter is the kind of function that puts the contents of a sobsd in the
// given bucket, inside a bolt write transaction.
type sobsdPutter func(tx *bolt.Tx, bucket []byte, encodes sobsd) error

// reverseLookupEntries stores complete keys for bucketJobLookupEntries. During
// old-DB upgrades we collect only these index keys, not job payloads, so they
// can be sorted into destination-bucket order before BoltDB sees any Put.
type reverseLookupEntries [][]byte

// collectReverseLookupRebuildEntries keeps one generated reverse key per
// historical lookup key in memory for this one-time upgrade. That is
// intentionally limited to index keys (not encoded jobs), and lets us sort once
// so the new BoltDB bucket is written in destination-key order instead of doing
// the hours-long random insertion pattern seen on large legacy DBs.
func collectReverseLookupRebuildEntries(tx *bolt.Tx,
	progress *dbUpgradeReporter,
) (reverseLookupEntries, int, error) {
	totalProcessed := 0
	entries := reverseLookupEntries{}

	for _, bucket := range indexedLookupBuckets() {
		processed, err := collectReverseLookupRebuildBucket(tx, bucket, progress, totalProcessed, &entries)
		if err != nil {
			return nil, totalProcessed, err
		}

		totalProcessed += processed
	}

	sort.Sort(entries)

	return compactSortedReverseLookupEntries(entries), totalProcessed, nil
}

func compactSortedReverseLookupEntries(entries reverseLookupEntries) reverseLookupEntries {
	if len(entries) == 0 {
		return entries
	}

	writeAt := 1
	for _, entry := range entries[1:] {
		if bytes.Equal(entry, entries[writeAt-1]) {
			continue
		}

		entries[writeAt] = entry
		writeAt++
	}

	clear(entries[writeAt:])

	return entries[:writeAt]
}

func (r reverseLookupEntries) Len() int {
	return len(r)
}

func (r reverseLookupEntries) Swap(i, j int) {
	r[i], r[j] = r[j], r[i]
}

func (r reverseLookupEntries) Less(i, j int) bool {
	return bytes.Compare(r[i], r[j]) < 0
}

func collectReverseLookupRebuildBucket(tx *bolt.Tx, bucket []byte, progress *dbUpgradeReporter,
	processedBefore int, entries *reverseLookupEntries,
) (int, error) {
	b := tx.Bucket(bucket)
	if b == nil {
		return 0, nil
	}

	processed := 0
	bucketName := string(bucket)

	err := b.ForEach(func(k, _ []byte) error {
		processed++

		totalProcessed := processedBefore + processed
		if progress.progressDue(totalProcessed) {
			progress.progress(internal.DBUpgradeJobLookupState,
				fmt.Sprintf("rebuilding database job lookup index (%d source entries processed so far; currently reading %s)",
					totalProcessed, bucketName),
				totalProcessed)
		}

		appendReverseLookupRebuildEntry(entries, bucket, k)

		return nil
	})

	return processed, err
}

func appendReverseLookupRebuildEntry(entries *reverseLookupEntries, lookupBucket, lookupKey []byte) {
	jobKey := lookupEntryJobKey(lookupKey)
	if len(jobKey) == 0 {
		return
	}

	*entries = append(*entries, reverseLookupEntryKey(jobKey, lookupBucket, lookupKey))
}

func putReverseLookupRebuildEntries(tx *bolt.Tx, entries reverseLookupEntries, progress *dbUpgradeReporter,
	totalProcessed int,
) error {
	b := tx.Bucket(bucketJobLookupEntries)
	if b == nil {
		return fmt.Errorf("%w: %s", berrors.ErrBucketNotFound, bucketJobLookupEntries)
	}

	for i, key := range entries {
		if i > 0 && progress.progressDue(i) {
			progress.writeProgress(internal.DBUpgradeJobLookupState,
				fmt.Sprintf("writing sorted database job lookup index (%d reverse entries written, %d entries processed)",
					i, totalProcessed),
				totalProcessed)
		}

		if err := b.Put(key, nil); err != nil {
			return err
		}
	}

	return nil
}

// archivedJobFacets are the few fields of an archived job needed to place it in a
// bounded page of its RepGroup's history: the two times it is ordered by, and the
// state, exit code, fail reason and lost flag that decide which of limitJobs'
// groups it falls in.
//
// Its field names are deliberately the same as Job's. The codec encodes a Job as
// a map of its exported field names, so decoding a record into this instead
// matches these six by name and structurally SKIPS the rest, without allocating
// the Cmd, Env, StdOut and StdErr values that make a full decode expensive: a
// 130KB-command record costs 1.7us and 48 bytes here versus 46.5us and 134KB
// through decodeArchivedJob.
type archivedJobFacets struct {
	StartTime  time.Time
	EndTime    time.Time
	State      JobState
	Exitcode   int
	FailReason string
	Lost       bool
}

// facetsOf returns job's archivedJobFacets. The caller holds job's read lock,
// or job is not shared.
func facetsOf(job *Job) archivedJobFacets {
	return archivedJobFacets{StartTime: job.StartTime, EndTime: job.EndTime, State: job.State,
		Exitcode: job.Exitcode, FailReason: job.FailReason, Lost: job.Lost}
}

// completeJobsQuery describes how the caller of
// retrieveOldestCompleteJobsByRepGroup will group and limit the archived jobs it
// asks for, so that the ones it could never return are counted instead of
// decoded.
type completeJobsQuery struct {
	// group returns the key of the group the caller will put an archived job with
	// these facets in, and false if the caller's filters discard it outright.
	// It is called once an archived job, in the key order jobs are selected in.
	group func(*archivedJobFacets) (string, bool)

	// limit returns how many more jobs of the given group the caller can still
	// use. Any beyond that are only counted. It is called once a group, on
	// the group's first kept job in key order.
	limit func(string) int
}

// completeJobsPage is a bounded page of one RepGroup's archived jobs.
type completeJobsPage struct {
	// jobs are the archived jobs that were decoded, oldest-started first.
	jobs []*Job

	// fetched is how many of jobs fell in each group.
	fetched map[string]int

	// counted is how many of the RepGroup's archived jobs fall in each group,
	// including the ones jobs does not contain.
	counted map[string]int
}

// archivedJobCandidate is an archived job a bounded page might contain: its bolt
// key (which, like every bolt key, is only valid for the life of the transaction
// it was read in), its group, and the times it is ordered by.
type archivedJobCandidate struct {
	key   []byte
	group string
	start time.Time
	end   time.Time
}

// oldestArchivedJobs keeps the limit oldest-started of the archived jobs offered
// to it, without holding on to the rest.
//
// It sorts and truncates only once it has twice as many candidates as it needs,
// so offering the whole of a RepGroup's history costs O(history log limit) time
// but only O(limit) memory - which is the entire point, since it is the memory
// that took production's manager to a 12.1GB heap. The sort is stable, so jobs
// with identical times stay in the order the cursor produced them.
type oldestArchivedJobs struct {
	limit      int
	pruneAt    int
	candidates []archivedJobCandidate
}

// newOldestArchivedJobs returns a selector that keeps the limit oldest-started of
// the jobs offered to it, pruning once it holds twice that many - or never, if
// twice that many would overflow, which can only mean the limit already exceeds
// any history it could be asked about.
func newOldestArchivedJobs(limit int) *oldestArchivedJobs {
	limit = max(limit, 0)

	pruneAt := limit + limit
	if pruneAt < limit {
		pruneAt = math.MaxInt
	}

	return &oldestArchivedJobs{limit: limit, pruneAt: pruneAt}
}

// offer gives the selector another of the group's archived jobs to consider.
func (o *oldestArchivedJobs) offer(key []byte, group string, facets *archivedJobFacets) {
	// NOTE: this early-out is a memory optimisation, NOT a protected guarantee: with
	// limit 0 pruneAt is 0 too, so without it every offer would append and then
	// immediately have oldest() truncate back to nothing, returning the same (empty)
	// selection. It matters because a group whose budget is already spent is offered
	// every remaining record of the history, and that is exactly the append this fix
	// exists to avoid.
	if o.limit == 0 {
		return
	}

	o.candidates = append(o.candidates, archivedJobCandidate{
		key:   key,
		group: group,
		start: facets.StartTime,
		end:   facets.EndTime,
	})

	if len(o.candidates) >= o.pruneAt {
		o.oldest()
	}
}

// oldest sorts the candidates offered so far oldest-started first, drops any
// beyond the limit, and returns what is left.
func (o *oldestArchivedJobs) oldest() []archivedJobCandidate {
	sort.SliceStable(o.candidates, func(i, j int) bool {
		return startedBefore(o.candidates[i].start, o.candidates[i].end,
			o.candidates[j].start, o.candidates[j].end)
	})

	if len(o.candidates) > o.limit {
		o.candidates = o.candidates[:o.limit]
	}

	return o.candidates
}

// startedBefore orders archived jobs by start time, then end time. Both the
// unbounded fetch and the bounded one must order by it, or a limited request
// would return different jobs from the ones the same request without a limit puts
// first.
func startedBefore(aStart, aEnd, bStart, bEnd time.Time) bool {
	if aStart.Equal(bStart) {
		return aEnd.Before(bEnd)
	}

	return aStart.Before(bStart)
}

// newJobStore is one bucket's worth of the data prepareNewJobs produced, and
// the put that stores it inside a write transaction.
type newJobStore struct {
	bucket  []byte
	encodes sobsd
	put     sobsdPutter
}

// beChange is a job's latest queued live-bucket value, with the arrival order
// (db.beSeq) of the change that queued it, and the latest run state queued
// after that value, with its arrival order.
type beChange struct {
	encoded  []byte // latest full live record queued, nil if none
	seq      uint64
	runState []byte // latest encoded jobRunState queued after encoded
	rsSeq    uint64
}

// fullSeq returns the arrival order of the change's full live record, or 0 if
// it has none.
func (c beChange) fullSeq() uint64 {
	if c.encoded == nil {
		return 0
	}

	return c.seq
}

// jobChangeAhead is a job's live-record write, encoded by prepareJobChange
// ahead of the change it records, for queueJobChangeAhead to queue once the
// change is made.
type jobChangeAhead struct {
	key     string
	encoded []byte
	// writeLocks is the job's write-lock count once encoded was made.
	writeLocks uint64
	// wgKey is the db.wg slot taken for the write, so that queueing it needs no
	// db lock.
	wgKey string
}

// outdate makes queueJobChangeAhead encode the job afresh, for a change that
// turned out not to be the one prepared.
func (a *jobChangeAhead) outdate() {
	if a != nil {
		a.encoded = nil
	}
}

// failStatSamples returns the learned-requirement samples of the job's exit:
// its peak RAM if it is a high one worth recording (see
// shouldRecordHighPeakRAMStat), and the usage a resource-based failure ran
// out of.
func (e jobExitData) failStatSamples() []histSample {
	var samples []histSample

	if e.shouldRecordHighPeakRAMStat() {
		samples = append(samples, histSample{kind: histSampleRAM, reqGroup: e.reqGroup, value: e.peakRAM})
	}

	switch e.failReason {
	case FailReasonRAM:
		return append(samples, histSample{kind: histSampleRAM, reqGroup: e.reqGroup, value: e.peakRAM})
	case FailReasonDisk:
		return append(samples, histSample{kind: histSampleDisk, reqGroup: e.reqGroup, value: int(e.peakDisk)})
	case FailReasonTime:
		return append(samples, histSample{kind: histSampleSecs, reqGroup: e.reqGroup, value: e.secs})
	default:
		return samples
	}
}

// putStatSamples records each of samples in its kind's stat bucket, through
// stats.
func putStatSamples(tx *bolt.Tx, stats *reqStatCache, samples []histSample) error {
	for _, sample := range samples {
		if err := stats.putStat(tx, histSampleBuckets[sample.kind], sample.reqGroup, sample.value); err != nil {
			return err
		}
	}

	return nil
}

// lastExitSeqs returns, for each job with an exit op in the batch that also has a
// change in it, the arrival order of its last exit op.
func (b beBatch) lastExitSeqs() map[string]uint64 {
	if len(b.changes) == 0 || len(b.exits) == 0 {
		return nil
	}

	last := make(map[string]uint64)

	for i := range b.exits {
		if _, changed := b.changes[b.exits[i].key]; changed {
			last[b.exits[i].key] = max(last[b.exits[i].key], b.exits[i].seq)
		}
	}

	return last
}

// liveDependents are the jobs an add read as live dependents (storeNewJobs'
// jobsToUpdate), and the keys of those among them whose run the add's write
// found had been archived since, and so put back in the live bucket to run again
// (see putBackArchivedDependentsTx).
type liveDependents struct {
	jobs    []*Job
	putBack map[string]bool

	// guard is the add's rerunGuard, if it has one.
	guard *rerunGuard
}

// wasPutBack reports whether the keyed dependent was put back in the live
// bucket to run again, by the add's write or, because of the add's guard, by its
// archive.
func (d liveDependents) wasPutBack(key string) bool {
	return d.putBack[key] || d.guard.keptLive(key)
}

// storedNewJobs is what storeNewJobsGuarded did.
type storedNewJobs struct {
	jobsToQueue  []*Job
	dependents   liveDependents
	alreadyAdded DuplicateBreakdown
}

// applyRunStates puts each job's queued run state as its run-state record over
// its live record as this transaction leaves it, unless one of the job's exit
// ops in this batch arrived after it (that exit op's full record is newer) or
// the job is no longer live (archiveJob removed it).
func (b beBatch) applyRunStates(tx *bolt.Tx, lastExits map[string]uint64) error {
	bjl := tx.Bucket(bucketJobsLive)
	brs := tx.Bucket(bucketJobRunState)

	for key, change := range b.changes {
		if change.rsSeq == 0 || change.rsSeq < lastExits[key] {
			continue
		}

		if err := putRunState(bjl, brs, []byte(key), change.runState); err != nil {
			return err
		}
	}

	return nil
}

// putRunState puts encodedRunState as key's run-state record in brs, over key's
// live record in bjl as it is now, if key is still live.
func putRunState(bjl, brs *bolt.Bucket, key, encodedRunState []byte) error {
	live := bjl.Get(key)
	if live == nil {
		return nil
	}

	if brs == nil {
		return errNoRunStateBucket
	}

	return brs.Put(key, runStateRecord(live, encodedRunState))
}

// offer counts the archived job of key, whose facets are a.facets, and offers
// it to its group's selector, if the query keeps it.
func (a *archivedScan) offer(key []byte) {
	if group, keep := a.query.group(&a.facets); keep {
		a.offerIn(key, group)
	}
}

// queuedCommit is the durability of a write queued for the best-effort writer,
// whose drain answers waiter, which is buffered so the drain never blocks.
type queuedCommit struct {
	waiter chan error

	mu   sync.Mutex
	done bool
	err  error
}

// WaitWithin waits at most d for the drain that covers the write, returning
// whether it has answered and, if so, its error. It holds c's mutex for up to
// d, which is fine for its one caller, the reservation, which waits once and
// then checks with a zero d; concurrent callers would queue behind each other.
func (c *queuedCommit) WaitWithin(d time.Duration) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.done {
		return true, c.err
	}

	select {
	case c.err = <-c.waiter:
		c.done = true

		return true, c.err
	default:
	}

	if d <= 0 {
		return false, nil
	}

	timer := time.NewTimer(d)
	defer timer.Stop()

	select {
	case c.err = <-c.waiter:
		c.done = true

		return true, c.err
	case <-timer.C:
		return false, nil
	}
}

// offerIn counts the archived job of key, of a.facets, in group and offers it
// to group's selector.
func (a *archivedScan) offerIn(key []byte, group string) {
	a.counted[group]++
	a.selector(group).offer(key, group, &a.facets)
}

// pace bounds the backup copy's dirty-page backlog for the bytes written since the
// last pace. On Linux it starts asynchronous writeback of the just-written range
// and waits on the previous one (cheap, pipelined, no full-file round-trip);
// elsewhere it falls back to a full fsync (portable, but adds copy duration).
func (w *backupCopyWriter) pace() error {
	if backupPaceHook != nil {
		backupPaceHook()
	}

	curOffset, curLength := w.syncedOffset, w.written-w.syncedOffset
	if handled, err := backupPaceRange(w.f, curOffset, curLength, w.prevOffset, w.prevLength, !w.keepCached); handled {
		w.prevOffset, w.prevLength = curOffset, curLength
		w.syncedOffset = w.written

		return err
	}

	return w.f.Sync()
}

// writePacedChunk writes the leading syncEvery-bounded slice of p to the backup
// file, advancing w.written and w.sinceSync, and paces once if that slice completes
// a syncEvery interval. Sizing each slice to the interval boundary keeps pacing at
// most one interval behind regardless of len(p). It returns the bytes consumed and
// the first error (a short write or a pace failure).
func (w *backupCopyWriter) writePacedChunk(p []byte) (int, error) {
	chunk := p[:min(int64(len(p)), w.syncEvery-w.sinceSync)]

	n, err := w.f.Write(chunk)
	w.written += int64(n)
	w.sinceSync += int64(n)

	if err != nil {
		return n, err
	}

	if w.sinceSync < w.syncEvery {
		return n, nil
	}

	w.sinceSync = 0

	return n, w.pace()
}

// newJobExitData takes the exit op's data from job. A failed job's RAM is
// already raised for its retry by then, so the high-peak stat is judged
// against what its failed run reserved.
func newJobExitData(job *Job, stdo, stde []byte, forceStorage bool) jobExitData {
	requiredRAM := 0
	if reqs := job.lastRunReqs(); reqs != nil {
		requiredRAM = reqs.RAM
	}

	return jobExitData{
		key:          job.Key(),
		stdo:         stdo,
		stde:         stde,
		exitcode:     job.Exitcode,
		forceStorage: forceStorage,
		failReason:   job.FailReason,
		reqGroup:     job.ReqGroup,
		peakRAM:      job.PeakRAM,
		requiredRAM:  requiredRAM,
		peakDisk:     job.PeakDisk,
		secs:         int(math.Ceil(job.EndTime.Sub(job.StartTime).Seconds())),
	}
}

func (e jobExitData) shouldRecordHighPeakRAMStat() bool {
	return e.failReason != "" &&
		e.failReason != FailReasonRAM &&
		commandExceededMemoryEstimate(e.peakRAM, e.requiredRAM)
}

// beBatch is a snapshot of pending best-effort writes, taken by swapBestEffort
// and persisted by the writer in one transaction.
type beBatch struct {
	changes map[string]beChange
	exits   []jobExitData
	wgkeys  []string
	waiters []chan error
	stats   *reqStatCache // the exit ops' fail stats are put through it
	oldest  time.Time     // when the batch's first write was queued (see writeTurns)
}

// apply writes the batch's coalesced live-bucket changes, its ordered exit ops
// and then its run states within tx. A job's stored state ends up as whichever
// of its full change, its exit ops and its run state arrived last: a change or
// run state that arrived before one of the job's exit ops is not written, and an
// exit op that arrived before the job's full change keeps its std and fail-stat
// effects but does not rewrite the live record. A run state is written last,
// over the live record as this transaction leaves it, since it arrived after the
// job's full change (enqueueChangeLocked clears it) and is written only if it
// arrived after every exit op too. Without this a release queued before the
// job's next reservation, in the same drain, was written over the reservation,
// and the job recovered to the ready queue.
func (b beBatch) apply(tx *bolt.Tx) error {
	lastExits := b.lastExitSeqs()

	if err := b.applyChanges(tx, lastExits); err != nil {
		return err
	}

	if err := b.applyExits(tx); err != nil {
		return err
	}

	return b.applyRunStates(tx, lastExits)
}

// applyChanges rewrites each coalesced live job, but only if it is still present,
// preserving the archive-vs-change race guard: a "started" update must not
// resurrect a job that a concurrent archiveJob already removed from the live
// bucket. A change older than one of the job's exit ops in this batch is skipped,
// since that exit op writes the newer record.
func (b beBatch) applyChanges(tx *bolt.Tx, lastExits map[string]uint64) error {
	bjl := tx.Bucket(bucketJobsLive)

	for key, change := range b.changes {
		if change.fullSeq() == 0 || change.seq < lastExits[key] {
			continue
		}

		if bjl.Get([]byte(key)) == nil {
			continue
		}

		if err := putLiveRecord(tx, []byte(key), change.encoded); err != nil {
			return err
		}
	}

	return nil
}

// applyExits runs each exit op's transactional update (live-bucket rewrite, std
// refresh and fail-stat) in order, preserving every per-op side effect. An exit
// op older than the job's full change in this batch leaves the live record to
// that change.
func (b beBatch) applyExits(tx *bolt.Tx) error {
	for i := range b.exits {
		fullSeq := b.changes[b.exits[i].key].fullSeq()
		writeLive := fullSeq == 0 || b.exits[i].seq > fullSeq

		if err := b.exits[i].update(tx, b.stats, writeLive); err != nil {
			return err
		}
	}

	return nil
}

// archivedScan is the state selectOldestArchivedJobs carries across the records it
// walks: the caller's query, the per-group counts and selections being built, and
// a decoder and facets buffer reused for every record so that walking a whole
// history allocates nothing per record.
type archivedScan struct {
	query     completeJobsQuery
	counted   map[string]int
	selectors map[string]*oldestArchivedJobs
	decoder   *codec.Decoder
	facets    archivedJobFacets
}

// consider decodes one archived record's facets and, if the query keeps it, counts
// it and offers it to its group's selector.
func (a *archivedScan) consider(key, encoded []byte) error {
	a.facets = archivedJobFacets{}

	a.decoder.ResetBytes(encoded)

	if err := a.decoder.Decode(&a.facets); err != nil {
		return err
	}

	a.offer(key)

	return nil
}

// selector returns the selector keeping group's oldest jobs, creating it with the
// group's limit if this is the first job seen in it.
func (a *archivedScan) selector(group string) *oldestArchivedJobs {
	selector, exists := a.selectors[group]
	if !exists {
		selector = newOldestArchivedJobs(a.query.limit(group))
		a.selectors[group] = selector
	}

	return selector
}

// spendLen is spend for a record of n bytes.
func (b *archivedBytesBudget) spendLen(n int) error {
	if b == nil {
		return nil
	}

	b.remaining -= n
	b.priced++

	if b.remaining < 0 {
		return fmt.Errorf("%w (over %d bytes at %d complete jobs)", ErrArchivedHistoryTooBig,
			maxArchivedBytes, b.priced)
	}

	return nil
}

type db struct {
	backupLast           time.Time
	backupPath           string
	backupPathTmp        string
	ch                   codec.Handle
	encoders             sync.Pool // of the *codec.Encoder encode() reuses
	backupStopWait       chan bool
	backupMount          *muxfys.MuxFys
	backupNotification   chan bool
	backupWait           time.Duration
	backupTickerStop     chan struct{} // closed by close() to stop the backup ticker
	bolt                 *bolt.DB
	reqStats             *reqStatCache
	rerunGuards          rerunGuards
	envcache             *lru.ARCCache[string, []byte]
	updatingAfterJobExit atomic.Int64
	// archivedDecodes counts how many archived jobs decodeArchivedJob has actually
	// codec-decoded in full. It is INERT observability in the style of
	// Job.derivations and archiveTxObserver: nothing but the history-scan and
	// status tests read it and it affects no behaviour. It lives on the db, rather than being a package global,
	// so a test counts only the decodes of ITS OWN server; a process-wide counter
	// would be perturbed by any other live server in the same test binary.
	archivedDecodes atomic.Uint64
	// depGroupSeenGets counts the dep groups a resolution pass actually read from
	// bucketDepGroups - one per distinct group with no live member, not one per
	// job naming it. resolveDependencies passes it to newSeenDepGroupCache. Like
	// archivedDecodes it is INERT observability, and lives on the db so a test
	// counts only its own server's reads.
	depGroupSeenGets atomic.Uint64
	wg               *waitgroup.WaitGroup
	wgMutex          sync.Mutex // protects wg since we want to call Wait() while another goroutine might call Add()
	sync.RWMutex
	// The best-effort change/exit updates are persisted by a single long-lived
	// writer goroutine (bestEffortWriter) that folds ALL currently-pending work
	// into ONE write transaction per drain, instead of spawning one goroutine plus
	// one tiny bolt batch per state change. The old per-change spawn piled up ~100k
	// goroutines on a mass un-suspend and collapsed into thousands of fsync'd txns
	// that starved the synchronous archive path (the reliable4 prod freeze). beMu
	// guards the pending structures below; the writer never takes db.Lock or
	// db.wgMutex, so enqueuing under those locks can never deadlock against it.
	beMu         sync.Mutex
	beChanges    map[string]beChange // key -> latest queued live value, run state or both (latest-wins)
	beExits      []jobExitData       // exit ops, applied in order (std/fail-stat side effects, not coalesced)
	beSeq        uint64              // arrival order of queued changes and exits, across drains
	beWGKeys     []string            // db.wg keys to Done once the pending batch is persisted
	beWaiters    []chan error        // callers blocked until the pending batch is persisted
	beSignal     chan struct{}       // buffered(1) kick: work is pending
	beStop       chan struct{}       // closed by close() to stop the writer after a final drain
	beWriterDone chan struct{}       // closed by the writer when it has fully stopped
	beStopped    bool                // set before the writer's final drain; nothing queued after it is written
	// Archives are SYNCHRONOUS - the client's archive RPC blocks on the outcome -
	// but they too are persisted by a single long-lived coalescing writer
	// (archiveWriter), which folds every currently-pending archive into ONE
	// db.Update and then replies to each waiter individually. Previously each
	// archive committed its own transaction via db.bolt.Batch, and bbolt's batching
	// could not save it: Batch detaches its current batch the instant one STARTS
	// and arms a fresh MaxBatchDelay timer, so archives arriving further apart than
	// that delay each got a transaction of their own and queued on the single bolt
	// write lock. Live production (2026-08-17, ~660 runners) measured that queue
	// persistently ~600 deep draining at ~12/s, spread over 234 concurrent
	// bbolt.(*batch).run goroutines, for a MEAN archive block of 43s against the
	// 60s ClientMinRequestTimeout floor - which turned successfully exited jobs
	// into `delayed` ones (reliable4 FINDING 2). arMu guards the pending queue; the
	// writer takes neither db.Lock nor db.wgMutex, so the archive path stays off
	// the exclusive db lock exactly as before (bugfix 260727-2 part A).
	arMu         sync.Mutex
	arPending    []*archiveOp  // archives waiting to be folded into the next transaction
	arSignal     chan struct{} // buffered(1) kick: archives are pending
	arStop       chan struct{} // closed by close() to stop the writer after a final drain
	arWriterDone chan struct{} // closed by the writer when it has fully stopped
	arStopped    bool          // guarded by arMu: the writer will drain no more
	// arFold is what the archive writer's folding actually achieved, summarised
	// to the log once per arFoldInterval (see archivefold.go). Atomics only: it
	// adds no lock to the archive path and no behaviour depends on it.
	arFold archiveFoldStats
	// arFoldInterval is this db's own copy of archiveFoldReportInterval, taken
	// here by initDB so the reporter goroutine only reads a value its own db
	// owns. The reporter is deliberately not joined on close (see
	// stopArchiveFoldReporter), so a read of the package var on that goroutine
	// has no happens-before edge with the next test that shortens it, which is
	// a -race failure.
	arFoldInterval time.Duration
	arFoldStop     chan struct{} // closed by close() to stop the fold reporter
	// writerStats is what each writer's transactions cost, summarised to the
	// log alongside arFold (see store_stats.go). Atomics only.
	writerStats dbWriterStats
	// New adds are SYNCHRONOUS too - the client's add RPC blocks until its jobs
	// are durable - and are persisted by their own single coalescing writer
	// (newJobsWriter), for the same reason the archives have one: db.bolt.Batch
	// detaches its current batch the instant one STARTS and arms a fresh
	// MaxBatchDelay timer, so on the production-shaped database, where a commit
	// costs 50-120ms whatever it carries, adds arriving during a commit each got a
	// transaction of their own and queued on bolt's single write lock. Live
	// production (2026-08-27) measured 763 goroutines parked in DB.Batch against
	// 573 transactions queued in beginRWTx, for a MEDIAN single-job add of 12.8s.
	// bbolt coalesces WITHIN a 10ms window but never ACROSS a commit, which is the
	// wrong way round when a commit is an order of magnitude longer than the
	// window; this writer coalesces across the commit instead, so whatever arrives
	// while one transaction is committing rides in the next one. The fold each
	// transaction takes is bounded (see newJobsFoldMaxBytes), so a deep queue
	// cannot turn into unbounded dirty-page memory. njMu guards the pending queue;
	// the writer takes neither db.Lock nor db.wgMutex.
	njMu         sync.Mutex
	njPending    []*newJobsOp  // adds waiting to be folded into the next transaction
	njSignal     chan struct{} // buffered(1) kick: adds are pending
	njStop       chan struct{} // closed by close() to stop the writer after a final drain
	njWriterDone chan struct{} // closed by the writer when it has fully stopped
	njStopped    bool          // guarded by njMu: the writer will drain no more
	// turns orders the transactions of the new jobs, archive and best-effort
	// writers, and the chunks of adds too big for one transaction, so an add is
	// not left behind every archive queued on bolt's write lock, nor an archive
	// behind a stream of adds, nor any of them behind one big add's chunks (see
	// writeturns.go).
	turns writeTurns
	// backupMu guards the backup-state fields below (backingUp, backupFinal,
	// backupQueued, backupStopped, slowBackups, backupLast, backupWait), keeping
	// backup coordination off the exclusive db RWMutex so the archive/exit hot
	// path never contends with it. backupDirty is lock-free (set by every
	// completion, consumed by the backup ticker).
	backupMu       sync.Mutex
	backupDirty    atomic.Bool
	backingUp      bool
	backupFinal    bool
	backupQueued   bool
	backupStopped  bool // set by close() so no further periodic backup starts
	backupsEnabled bool
	s3accessor     s3Objects
	closed         bool
	storeLock      *storeLock // taken by openStore, released by close; nil from initDB alone
	slowBackups    bool       // just for testing purposes
	upgraded       bool
	recSecRound    int // rounding (secs) for recommended reserve times; from the server's timings
	recMBRound     int // rounding (MBs) for recommended memory/disk; from the server's timings
}

// backupCopyWriter streams a consistent DB backup copy to f, forcing writeback of
// the copy every syncEvery bytes via pace(). Without this the copy's writes
// accumulate as gigabytes of dirty (e.g. NFS) pages that starve a concurrent
// foreground archive's fdatasync, freezing the manager for the copy's duration
// (the periodic full-file backup stall).
type backupCopyWriter struct {
	f            *os.File
	written      int64
	sinceSync    int64
	syncedOffset int64
	prevOffset   int64 // previous paced chunk (SFR pipeline: one chunk behind)
	prevLength   int64
	syncEvery    int64

	// keepCached keeps the paced ranges in the page cache, for a file read
	// soon after it is written, as a checkpoint's records are (by folds and
	// queries, through their Refs).
	keepCached bool
}

// Write streams p to the backup file, pacing writeback every syncEvery bytes. It
// splits p into sub-writes that each land on a syncEvery boundary, so a single
// write larger than syncEvery (tx.WriteTo can hand us one) still paces once per
// interval instead of accumulating an unbounded dirty-page backlog behind one late
// pace. It returns the bytes consumed from p and the first error encountered.
func (w *backupCopyWriter) Write(p []byte) (int, error) {
	if w.syncEvery <= 0 {
		n, err := w.f.Write(p)
		w.written += int64(n)

		return n, err
	}

	var total int

	for len(p) > 0 {
		n, err := w.writePacedChunk(p)
		total += n
		p = p[n:]

		if err != nil {
			return total, err
		}
	}

	return total, nil
}

// copyBackup writes a consistent copy of the DB (via a read tx) to path. It always
// streams the copy through a backupCopyWriter that paces writeback every
// backupCopySyncBytes, then fsyncs for durability. This produces the same file
// tx.CopyFile would, but without letting the copy's dirty pages accumulate and
// stall concurrent foreground commits. The fsync happens after the read tx has
// closed: the file's content is already the tx's snapshot by then, and a read tx
// held open any longer than the copy needs could block a remap (see
// openManagerBolt).
func (db *db) copyBackup(path string) error {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_TRUNC, dbFilePermission)
	if err != nil {
		return err
	}

	w := &backupCopyWriter{
		f:         f,
		syncEvery: backupCopySyncBytes,
	}

	werr := db.bolt.View(func(tx *bolt.Tx) error {
		_, errw := tx.WriteTo(w)

		return errw
	})
	if werr == nil {
		werr = f.Sync()
	}

	cerr := f.Close()

	if werr != nil {
		return werr
	}

	return cerr
}

// initDB opens/creates our database and sets things up for use. If dbFile
// doesn't exist or seems corrupted, we copy it from backup if that exists,
// otherwise we start fresh. A dbFile we merely failed to open never counts as
// corrupted; see openErrorThatIsNotCorruption.
//
// dbBkFile can be an S3 url specified like: s3://[profile@]bucket/path/file
// which will cause that s3 path to be mounted in the same directory as dbFile
// and backups will be written there.
//
// Backups are not carried out in development (unless forceBackups is true), so
// there dbBkFile is ignored. A development store is wiped, if asked, by
// openStore before it calls this (see wipeDevStore).
//
//nolint:lll,gocognit,gocyclo,cyclop,funlen,maintidx,nestif // entry point: sequential fallible db open/recovery
func initDB(ctx context.Context, dbFile, dbBkFile, deployment string, forceBackups bool) (*db, string, error) {
	var backupsEnabled bool

	var accessor s3Objects

	// this staging name is deliberately fixed, not os.CreateTemp unique like
	// the client's stageBackup(): copyBackup() opens it O_CREATE|O_TRUNC, so a
	// leftover from a crashed manager is reclaimed by the next backup. Nothing
	// sweeps these, and a busy manager writes one every 30s indefinitely, so a
	// unique name would leak an entire db copy (multi-GB in production) per
	// crash, and O_EXCL would make one stale leftover fail every later backup.
	backupPathTmp := dbBkFile + ".tmp"

	var msg string

	if deployment == internal.Production || forceBackups {
		backupsEnabled = true

		if internal.InS3(dbBkFile) {
			var err error

			accessor, dbBkFile, err = s3BackupLocation(dbBkFile, deployment)
			if err != nil {
				return nil, "", err
			}

			// fixed for the same reason as backupPathTmp above.
			backupPathTmp = dbFile + ".s3backup_tmp"

			if _, err = os.Stat(dbFile); os.IsNotExist(err) {
				err = accessor.DownloadFile(dbBkFile, dbFile)
				if err == nil {
					msg = "recreated missing db file " + dbFile + " from s3 backup file " + dbBkFile
				}
			}
		}
	}

	var (
		boltdb           *bolt.DB
		err              error
		openedExistingDB bool
	)
	if _, err = os.Stat(dbFile); os.IsNotExist(err) {
		if _, err = os.Stat(dbBkFile); os.IsNotExist(err) {
			boltdb, err = openManagerBolt(ctx, dbFile)
			msg = "created new empty db file " + dbFile
		} else {
			err = copyFile(dbBkFile, dbFile)
			if err != nil {
				return nil, msg, err
			}

			boltdb, err = openManagerBolt(ctx, dbFile)
			msg = "recreated missing db file " + dbFile + " from backup file " + dbBkFile
			openedExistingDB = true
		}
	} else {
		openedExistingDB = true

		boltdb, err = openManagerBolt(ctx, dbFile)
		if err != nil {
			if notCorrupt := openErrorThatIsNotCorruption(err, dbFile); notCorrupt != nil {
				return nil, msg, notCorrupt
			}

			// try the backup
			bkPath := dbBkFile
			if accessor != nil {
				bkPath = backupPathTmp

				errdl := accessor.DownloadFile(dbBkFile, bkPath)
				if errdl != nil {
					msg = fmt.Sprintf("tried to recreate corrupt (?) db file %s "+
						"from s3 backup file %s (error with original db file was: %s)",
						dbFile, dbBkFile, err)

					return nil, msg, errdl
				}

				defer func() {
					errr := os.RemoveAll(bkPath)
					if errr != nil {
						clog.Warn(ctx, "failed to remove temporary s3 download of database backup", "err", errr)
					}
				}()
			}

			if _, errbk := os.Stat(bkPath); errbk == nil {
				backupDB, errbk := openManagerBolt(ctx, bkPath)
				if errbk == nil {
					msg = fmt.Sprintf("tried to recreate corrupt (?) db file %s from backup file %s "+
						"(error with original db file was: %s)", dbFile, dbBkFile, err)
					if errbk = backupDB.Close(); errbk != nil {
						return nil, msg, errbk
					}

					origerr := err

					err = os.RemoveAll(dbFile)
					if err != nil {
						return nil, msg, err
					}

					err = copyFile(bkPath, dbFile)
					if err != nil {
						return nil, msg, err
					}

					boltdb, err = openManagerBolt(ctx, dbFile)
					msg = fmt.Sprintf("recreated corrupt (?) db file %s from backup file %s "+
						"(error with original db file was: %s)", dbFile, dbBkFile, origerr)
				}
			}
		}
	}

	if err != nil {
		return nil, msg, err
	}

	// openManagerBolt sets NoFreelistSync, so nothing has been written yet; a
	// database this wr must not use is closed unchanged.
	schemaVersion, err := checkOpenedDBSchemaVersion(boltdb, dbFile, openedExistingDB)
	if err != nil {
		return nil, msg, errors.Join(err, boltdb.Close())
	}

	upgrade := newDBUpgradeReporter(ctx, dbFile)

	// ensure our buckets are in place
	err = boltdb.Update(func(tx *bolt.Tx) error {
		_, errf := tx.CreateBucketIfNotExists(bucketJobsLive)
		if errf != nil {
			return fmt.Errorf("create bucket %s: %w", bucketJobsLive, errf)
		}

		_, errf = tx.CreateBucketIfNotExists(bucketJobsComplete)
		if errf != nil {
			return fmt.Errorf("create bucket %s: %w", bucketJobsComplete, errf)
		}

		_, errf = tx.CreateBucketIfNotExists(bucketRTK)
		if errf != nil {
			return fmt.Errorf("create bucket %s: %w", bucketRTK, errf)
		}

		_, errf = tx.CreateBucketIfNotExists(bucketRGs)
		if errf != nil {
			return fmt.Errorf("create bucket %s: %w", bucketRGs, errf)
		}

		_, errf = tx.CreateBucketIfNotExists(bucketLGs)
		if errf != nil {
			return fmt.Errorf("create bucket %s: %w", bucketLGs, errf)
		}

		_, errf = tx.CreateBucketIfNotExists(bucketDTK)
		if errf != nil {
			return fmt.Errorf("create bucket %s: %w", bucketDTK, errf)
		}

		hadDepGroups := tx.Bucket(bucketDepGroups) != nil

		_, errf = tx.CreateBucketIfNotExists(bucketDepGroups)
		if errf != nil {
			return fmt.Errorf("create bucket %s: %w", bucketDepGroups, errf)
		}

		if openedExistingDB && !hadDepGroups {
			upgrade.startPhase(internal.DBUpgradeDepGroupIndexState, "rebuilding database dependency-group index")

			errf = rebuildDepGroups(tx, upgrade)
			if errf != nil {
				return fmt.Errorf("rebuild bucket %s: %w", bucketDepGroups, errf)
			}
		}

		_, errf = tx.CreateBucketIfNotExists(bucketRDTK)
		if errf != nil {
			return fmt.Errorf("create bucket %s: %w", bucketRDTK, errf)
		}

		hadJobLookupEntries := tx.Bucket(bucketJobLookupEntries) != nil

		_, errf = tx.CreateBucketIfNotExists(bucketJobLookupEntries)
		if errf != nil {
			return fmt.Errorf("create bucket %s: %w", bucketJobLookupEntries, errf)
		}

		if openedExistingDB && !hadJobLookupEntries {
			upgrade.startPhase(internal.DBUpgradeJobLookupState, "rebuilding database job lookup index")

			errf = rebuildJobLookupEntries(tx, upgrade)
			if errf != nil {
				return fmt.Errorf("rebuild bucket %s: %w", bucketJobLookupEntries, errf)
			}
		}

		_, errf = tx.CreateBucketIfNotExists(bucketEnvs)
		if errf != nil {
			return fmt.Errorf("create bucket %s: %w", bucketEnvs, errf)
		}

		_, errf = tx.CreateBucketIfNotExists(bucketStdO)
		if errf != nil {
			return fmt.Errorf("create bucket %s: %w", bucketStdO, errf)
		}

		_, errf = tx.CreateBucketIfNotExists(bucketStdE)
		if errf != nil {
			return fmt.Errorf("create bucket %s: %w", bucketStdE, errf)
		}

		_, errf = tx.CreateBucketIfNotExists(bucketJobRAM)
		if errf != nil {
			return fmt.Errorf("create bucket %s: %w", bucketJobRAM, errf)
		}

		_, errf = tx.CreateBucketIfNotExists(bucketJobDisk)
		if errf != nil {
			return fmt.Errorf("create bucket %s: %w", bucketJobDisk, errf)
		}

		_, errf = tx.CreateBucketIfNotExists(bucketJobSecs)
		if errf != nil {
			return fmt.Errorf("create bucket %s: %w", bucketJobSecs, errf)
		}

		_, errf = tx.CreateBucketIfNotExists(bucketRGEndTime)
		if errf != nil {
			return fmt.Errorf("create bucket %s: %w", bucketRGEndTime, errf)
		}

		_, errf = tx.CreateBucketIfNotExists(bucketEndTimeToKey)
		if errf != nil {
			return fmt.Errorf("create bucket %s: %w", bucketEndTimeToKey, errf)
		}

		_, errf = tx.CreateBucketIfNotExists(bucketJobRunState)
		if errf != nil {
			return fmt.Errorf("create bucket %s: %w", bucketJobRunState, errf)
		}

		// checkOpenedDBSchemaVersion refused an existing unversioned database
		// that holds jobs, so this one is new, empty or at an older version
		// whose contents this one still reads.
		if schemaVersion < currentDBSchemaVersion {
			if errf = putDBSchemaVersion(tx, currentDBSchemaVersion); errf != nil {
				return errf
			}
		}

		if upgrade.active() {
			upgrade.startPhase(internal.DBUpgradeCommitState, "committing database upgrade")
		}

		return nil
	})
	upgradedOnOpen := upgrade.active()
	upgrade.finish(err)
	if err != nil {
		return nil, msg, err
	}

	// we will cache frequently used things to avoid actual db (disk) access.
	// We don't expect that many different ENVs to be in use at once.
	envcache, err := lru.NewARC[string, []byte](envCacheSize)
	if err != nil {
		return nil, msg, err
	}

	dbstruct := &db{
		bolt:               boltdb,
		reqStats:           newReqStatCache(),
		envcache:           envcache,
		ch:                 new(codec.BincHandle),
		backupsEnabled:     backupsEnabled,
		backupPath:         dbBkFile,
		backupPathTmp:      backupPathTmp,
		backupNotification: make(chan bool),
		backupWait:         minimumTimeBetweenBackups,
		backupStopWait:     make(chan bool),
		backupTickerStop:   make(chan struct{}),
		s3accessor:         accessor,
		wg:                 waitgroup.New(),
		beChanges:          make(map[string]beChange),
		beSignal:           make(chan struct{}, 1),
		beStop:             make(chan struct{}),
		beWriterDone:       make(chan struct{}),
		arSignal:           make(chan struct{}, 1),
		arStop:             make(chan struct{}),
		arWriterDone:       make(chan struct{}),
		arFoldInterval:     archiveFoldReportInterval,
		arFoldStop:         make(chan struct{}),
		njSignal:           make(chan struct{}, 1),
		njStop:             make(chan struct{}),
		njWriterDone:       make(chan struct{}),
		upgraded:           upgradedOnOpen,
	}

	go dbstruct.bestEffortWriter(ctx)
	go dbstruct.archiveWriter(ctx)
	go dbstruct.newJobsWriter(ctx)
	go dbstruct.archiveFoldReporter(ctx)

	if backupsEnabled {
		go dbstruct.backupTicker(ctx)
	}

	return dbstruct, msg, err
}

// storeLimitGroups stores a mapping of group names to unsigned ints in a
// dedicated bucket. If a group was not already in the database, or had a
// different value, that group name will be returned in the changed slice. If
// the group is given with a value less than 0, it is not stored in the
// database; any existing entry is removed and the name is returned in the
// removed slice.
func (db *db) storeLimitGroups(limitGroups map[string]*limiter.GroupData) (changed, removed []string, err error) {
	var writeNeeded bool

	changed, removed, writeNeeded, err = db.planLimitGroups(limitGroups)
	if err != nil || !writeNeeded {
		return changed, removed, err
	}

	err = db.batchWrite(len(limitGroups), func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketLGs)

		// classified again in here, discarding what the read transaction found:
		// only the write transaction's view of the bucket is authoritative.
		// Assigning rather than appending also keeps every group reported once if
		// bbolt re-runs this function, which it does to the surviving members of a
		// batch when one member fails.
		changed, removed = nil, nil

		for group, limitG := range limitGroups {
			outcome, errs := storeLimitGroup(b, group, limitG)
			if errs != nil {
				return errs
			}

			changed, removed = recordLimitGroupOutcome(outcome, group, changed, removed)
		}

		return nil
	})

	return changed, removed, err
}

// limitGroupOutcome describes what storeLimitGroup did with a single group.
type limitGroupOutcome int

// storeLimitGroup stores (or deletes) a single limit group in the given bucket,
// reporting what it did. b must come from a write transaction.
func storeLimitGroup(b *bolt.Bucket, group string, limitG *limiter.GroupData) (limitGroupOutcome, error) {
	outcome, write := planLimitGroup(b.Get([]byte(group)), limitG)

	var err error

	switch write {
	case limitGroupWritePut:
		err = putLimitGroup(b, []byte(group), limitG.Limit())
	case limitGroupWriteDelete:
		err = b.Delete([]byte(group))
	case limitGroupWriteNone:
	}

	if err != nil {
		return limitGroupUnchanged, err
	}

	return outcome, nil
}

// recordLimitGroupOutcome appends group to changed or removed as its outcome
// requires, returning both slices.
func recordLimitGroupOutcome(outcome limitGroupOutcome, group string,
	changed, removed []string,
) ([]string, []string) {
	switch outcome {
	case limitGroupRemoved:
		removed = append(removed, group)
	case limitGroupChanged:
		changed = append(changed, group)
	case limitGroupUnchanged:
	}

	return changed, removed
}

// planLimitGroups classifies limitGroups in a read transaction, returning what
// storeLimitGroups' write transaction would report for them, and whether any of
// them actually needs a bucket write. A read transaction fsyncs nothing, while
// bolt's Commit has no early-out: it always rewrites the freelist page and
// fsyncs twice, even for a transaction that wrote nothing.
func (db *db) planLimitGroups(limitGroups map[string]*limiter.GroupData) (
	changed, removed []string, writeNeeded bool, err error,
) {
	if len(limitGroups) == 0 {
		return nil, nil, false, nil
	}

	err = db.bolt.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketLGs)

		for group, limitG := range limitGroups {
			outcome, write := planLimitGroup(b.Get([]byte(group)), limitG)
			if write != limitGroupWriteNone {
				writeNeeded = true
			}

			changed, removed = recordLimitGroupOutcome(outcome, group, changed, removed)
		}

		return nil
	})

	return changed, removed, writeNeeded, err
}

// retrieveCompleteJobsRecent returns archived jobs whose end time is at or past
// cutoff, decoded from bucketJobsComplete, by seeking bucketEndTimeToKey at
// cutoff's UnixNano and scanning forward. A job currently live again (being
// re-run) is skipped. Returns jobs in ascending end-time order. An absent/empty
// index yields an empty slice, no error.
func (db *db) retrieveCompleteJobsRecent(cutoff time.Time) ([]*Job, error) {
	var jobs []*Job

	err := db.bolt.View(func(tx *bolt.Tx) error {
		bucket := tx.Bucket(bucketEndTimeToKey)
		if bucket == nil {
			return nil // absent index -> empty result, matching the doc contract
		}

		var errs error

		jobs, errs = db.scanCompleteJobsRecent(tx, bucket, cutoff)

		return errs
	})

	return jobs, err
}

// scanCompleteJobsRecent seeks bucket (bucketEndTimeToKey) at cutoff and scans
// forward, decoding each indexed archived job from bucketJobsComplete and
// skipping any whose key is live again. Returns the in-window jobs in ascending
// end-time order.
func (db *db) scanCompleteJobsRecent(tx *bolt.Tx, bucket *bolt.Bucket, cutoff time.Time) ([]*Job, error) {
	newJobBucket := tx.Bucket(bucketJobsLive)
	completeJobBucket := tx.Bucket(bucketJobsComplete)
	cursor := bucket.Cursor()

	var jobs []*Job

	for k, _ := cursor.Seek(endTimeSeekKey(cutoff)); k != nil; k, _ = cursor.Next() {
		job, err := db.decodeArchivedJob(completeJobBucket, newJobBucket, lookupEntryJobKey(k))
		if err != nil {
			return nil, err
		}

		if job != nil {
			jobs = append(jobs, job)
		}
	}

	return jobs, nil
}

// endTimeSeekKey returns the bucketEndTimeToKey seek key for a cutoff time: its
// end-time UnixNano as 8 big-endian bytes. Stored index keys use real
// (post-1970, positive) end-time UnixNano values, but a very large recent
// window can put cutoff before 1970, giving a negative UnixNano; uint64(negative)
// would set the high bit and sort the seek key after every entry, matching
// nothing. A non-positive cutoff therefore returns all-zero bytes, which sort at
// or before the first entry, so the forward scan returns every archived job (the
// cutoff precedes them all).
func endTimeSeekKey(cutoff time.Time) []byte {
	return endTimeToBytes(cutoff.UnixNano())
}

// archiveJobTx is the transactional part of archiveJob: it moves the job from
// the live bucket to the complete bucket, removes its std buckets, records its
// resource-usage stats, updates its repgroup end time and records the job's end
// time in the time-ordered per-job end-time index. updateEndTimeIndex runs
// before the complete-record Put because it recovers the job's prior end time
// from that record to drop any stale forward index entry.
//
// A job that must, by the time this transaction runs, run again once its run
// ends (see Job.archiveOutcome and running_dependent.go) is recorded complete
// but also kept in the live bucket, waiting to run again. The returned outcome
// says what is to be done with its queue item.
func (db *db) archiveJobTx(tx *bolt.Tx, key, encoded []byte, job *Job) (archiveOutcome, error) {
	if archiveTxObserver != nil {
		archiveTxObserver(tx.ID(), key)
	}

	live := tx.Bucket(bucketJobsLive)
	outcome, keepLive := job.archiveOutcome(tx.ID(), func(member []byte) bool { return live.Get(member) != nil },
		&db.rerunGuards)

	if archiveGuardsSeenHook != nil {
		archiveGuardsSeenHook(key)
	}

	if keepLive {
		var err error
		if encoded, err = db.keepLiveForRerunTx(tx, key, encoded); err != nil {
			return outcome, err
		}
	}

	return outcome, db.recordCompleteTx(tx, key, encoded, job, keepLive)
}

// keepLiveForRerunTx puts rerunRecords' live record of the encoded job in the
// live bucket, returning its complete record.
func (db *db) keepLiveForRerunTx(tx *bolt.Tx, key, encoded []byte) ([]byte, error) {
	complete, live, err := db.rerunRecords(encoded)
	if err != nil {
		return nil, err
	}

	return complete, putLiveRecord(tx, key, live)
}

// recordCompleteTx is archiveJobTx after its decision whether to keep the job
// live: it removes the job's std buckets and, unless keptLive, its live record,
// and records it complete.
func (db *db) recordCompleteTx(tx *bolt.Tx, key, encoded []byte, job *Job, keptLive bool) error {
	for _, bucket := range [][]byte{bucketStdO, bucketStdE} {
		if err := tx.Bucket(bucket).Delete(key); err != nil {
			return err
		}
	}

	if !keptLive {
		if err := deleteLiveRecord(tx, key); err != nil {
			return err
		}
	}

	if err := updateEndTimeIndex(tx, key, job, db.ch); err != nil {
		return err
	}

	if err := tx.Bucket(bucketJobsComplete).Put(key, encoded); err != nil {
		return err
	}

	if err := putJobStats(tx, db.reqStats, job); err != nil {
		return err
	}

	return updateRGEndTime(tx.Bucket(bucketRGEndTime), job)
}

// updateEndTimeIndex records job's end time in the time-ordered per-job index,
// replacing any previous entry for the same key so only the latest completion
// per key is indexed. Uses job.EndTime.UnixNano as 8 big-endian bytes. The prior
// end time is recovered from the job's existing bucketJobsComplete record, so
// this must run before that record is overwritten. No-op if the stored end time
// is unchanged.
func updateEndTimeIndex(tx *bolt.Tx, jobKey []byte, job *Job, ch codec.Handle) error {
	newNanos := job.EndTime.UnixNano()

	changed, err := dropStaleEndTimeIndex(tx, jobKey, newNanos, ch)
	if err != nil || !changed {
		return err
	}

	newTimeBytes := endTimeToBytes(newNanos)

	return tx.Bucket(bucketEndTimeToKey).Put(endTimeIndexKey(newTimeBytes, jobKey), nil)
}

// rerunRecords returns the complete-bucket and live-bucket records of an encoded
// job that is to run again after the run it is being archived for: neither keeps
// the mark that it must, and the live one is no longer reserved by that run's
// runner.
func (db *db) rerunRecords(encoded []byte) (complete, live []byte, err error) {
	job, err := db.decodeJob(encoded)
	if err != nil {
		return nil, nil, err
	}

	job.RerunAfterRun = false

	if complete, err = db.encodeJob(job); err != nil {
		return nil, nil, err
	}

	job.ReservedBy = uuid.UUID{}
	live, err = db.encodeJob(job)

	return complete, live, err
}

// encodeJob encodes the job, under its read lock.
func (db *db) encodeJob(job *Job) ([]byte, error) {
	job.RLock()
	defer job.RUnlock()

	return db.encode(job)
}

// encode returns v encoded with db.ch, as codec.NewEncoderBytes would, so the
// caller must hold whatever lock stops v changing meanwhile.
//
// It reuses a pooled Encoder instead of making a new one each time because an
// Encoder keeps the scratch slice it gathers a struct's fields in when the
// struct has omitempty fields, as Job does: a new Encoder allocates that afresh,
// 2 KiB for a Job, on every add, state change and archive. A pooled Encoder
// keeps a reference to the last value it encoded until it is next used, or the
// pool drops it.
func (db *db) encode(v any) ([]byte, error) {
	var encoded []byte

	enc, ok := db.encoders.Get().(*codec.Encoder)
	if ok {
		enc.ResetBytes(&encoded)
	} else {
		enc = codec.NewEncoderBytes(&encoded, db.ch)
	}

	if err := enc.Encode(v); err != nil {
		return nil, err
	}

	db.encoders.Put(enc)

	return encoded, nil
}

// storeRunningRerunMarks durably rewrites the live record of each of the jobs,
// marked to run again while they were running, with its mark. Each is encoded in
// the transaction, under its lock, and skipped if it is no longer live, no
// longer marked, or has a successful completion being archived: that archive's
// transaction owns its live record (see archiveJobTx), and a record encoded
// before it could otherwise be written after it.
//
// A reservation's or start's run state encoded just before this direct write
// and drained just after it carries RerunAfterRun false over the new record,
// until the job's next full write. That is the window a stale queued full
// change had here before run states existed, so it is not new.
func (db *db) storeRunningRerunMarks(jobs []*Job) error {
	if len(jobs) == 0 {
		return nil
	}

	err := db.updateUncoalesced(len(jobs), func(tx *bolt.Tx) error {
		for _, job := range jobs {
			if err := db.putRunningRerunMark(tx, job); err != nil {
				return err
			}
		}

		return nil
	})

	db.backupDirty.Store(true)

	return err
}

// putRunningRerunMark is storeRunningRerunMarks for one job.
func (db *db) putRunningRerunMark(tx *bolt.Tx, job *Job) error {
	key := []byte(job.Key())
	if tx.Bucket(bucketJobsLive).Get(key) == nil {
		return nil
	}

	job.RLock()
	defer job.RUnlock()

	if !job.RerunAfterRun || job.archivePendingLocked() {
		return nil
	}

	encoded, err := db.encode(job)
	if err != nil {
		return err
	}

	return putLiveRecord(tx, key, encoded)
}

// storeLiveForRerun durably puts each of the jobs in the live bucket, as
// rerunRecords' live record, whether or not it is there now: they are jobs
// whose run has ended, or is ending, in an archive, but which must run again.
func (db *db) storeLiveForRerun(jobs []*Job) error {
	records := make(sobsd, 0, len(jobs))

	for _, job := range jobs {
		encoded, err := db.encodeJob(job)
		if err != nil {
			return err
		}

		_, live, err := db.rerunRecords(encoded)
		if err != nil {
			return err
		}

		records = append(records, [2][]byte{[]byte(job.Key()), live})
	}

	err := db.updateUncoalesced(len(records), func(tx *bolt.Tx) error {
		return putLiveRecords(tx, records)
	})

	db.backupDirty.Store(true)

	return err
}

// putLiveRecords puts each of the encoded jobs as its key's live record with
// putLiveRecord. You must be inside a bolt transaction when calling this.
func putLiveRecords(tx *bolt.Tx, encodes sobsd) error {
	for _, doublet := range encodes {
		err := putLiveRecord(tx, doublet[0], doublet[1])
		if err != nil {
			return err
		}
	}

	return nil
}

// reserveRunState queues job's run-state record, as updateJobRunStateDurable
// does, and returns its durability without waiting for it. The record goes
// through the best-effort writer, not a bolt.Batch of its own, so that it is
// ordered with the job's other run-state and change records as they encoded
// the job: one committed out of that order could leave an older state stored
// over the reservation, or the reservation over a later state.
//
// The caller must not hold a job's lock, db.arMu, db.beMu or db.wgMutex, as
// for updateJobRunStateDurable.
func (db *db) reserveRunState(job *Job) (pendingCommit, error) {
	waiter := make(chan error, 1)

	if err := db.queueJobRunState(job, waiter); err != nil {
		return nil, err
	}

	return &queuedCommit{waiter: waiter}, nil
}

// eachLiveJobTx calls fn with each job in the live bucket and its key, in key
// order, overlaid with its matching run-state record (counted in rsr), until
// fn or a decode returns an error. It returns the keys of the run-state
// records it did not apply: stale, orphaned or undecodable.
func (db *db) eachLiveJobTx(tx *bolt.Tx, rsr *runStateRecovery, fn func(key []byte, job *Job) error) ([]string,
	error,
) {
	var drop []string

	runStates := newRunStateWalk(tx)

	err := tx.Bucket(bucketJobsLive).ForEach(func(key, encoded []byte) error {
		if encoded == nil {
			return nil
		}

		job, errd := db.decodeJob(encoded)
		if errd != nil {
			return fmt.Errorf("live job %q: %w", key, errd)
		}

		if db.overlayRunState(job, key, encoded, runStates.recordFor(key), rsr) {
			drop = append(drop, string(key))
		}

		return fn(key, job)
	})

	runStates.skipBefore(nil)

	return append(drop, runStates.orphans...), err
}

// decodeStoredJob is decodeJob with the codec handle ch, for callers with no
// *db, such as a conversion reading a bbolt file's records.
func decodeStoredJob(encoded []byte, ch codec.Handle) (*Job, error) {
	job := &Job{}

	if err := codec.NewDecoderBytes(encoded, ch).Decode(job); err != nil {
		return nil, err
	}

	if err := checkStoredElements(job.Dependencies, job.Behaviours); err != nil {
		return nil, err
	}

	job.dropImpossibleCleanups()

	return job, nil
}

// recommendedReqGroupStat is the implementation for the recommend*() methods,
// over the stat buckets of bdb.
func recommendedReqGroupStat(bdb *bolt.DB, statBucket []byte, reqGroup string, roundAmount int) (int, error) {
	var maxVal, recommendation int

	err := bdb.View(func(tx *bolt.Tx) error {
		var errs error

		maxVal, recommendation, errs = scanReqGroupStat(tx.Bucket(statBucket).Cursor(), []byte(reqGroup+dbDelimiter))

		return errs
	})
	if err != nil {
		return 0, err
	}

	return roundRecommendation(recommendation, maxVal, roundAmount), nil
}

// setPhaseTotal records total, how many entries the current phase processes,
// once it is known, which its status then reports as its Total, with detail.
// Processed starts again from 0: what the phase reported before, counting the
// entries, is not progress through them.
func (r *dbUpgradeReporter) setPhaseTotal(detail string, total int) {
	if r == nil || !r.phaseActive {
		return
	}

	r.phaseTotal = total
	r.phaseDetail = detail
	r.phaseProcessed = 0

	r.writeStatus(r.phaseState, detail, r.phaseProcessed)
}

// compactBoltDBFile is CompactDBFileStats of a bbolt file (spec D2). It
// compacts the BoltDB at dbFile, reclaiming the free pages left by churn, and
// stamps it with currentDBSchemaVersion. A database below
// dbSchemaVersionNoCompleteStd also has its completed jobs' stored output
// removed during the copy. A database newer than this wr supports, or with a
// malformed stamp, is refused unchanged.
//
// It opens the source with the map freelist, compacts into a temporary file in
// the SAME directory as dbFile, then atomically replaces the original with
// os.Rename (same directory => same filesystem => atomic rename). On any error
// the original file is left untouched and the temporary file is removed, so a
// failed compaction never corrupts or partially overwrites the database. The
// manager MUST be stopped: BoltDB permits only one process to open the file at
// a time, so the subcommand refuses to run while a manager is up.
func compactBoltDBFile(dbFile string) (CompactStats, error) {
	var stats CompactStats

	beforeInfo, err := os.Stat(dbFile)
	if err != nil {
		return stats, err
	}

	stats.BeforeSize = beforeInfo.Size()

	// compactBoltInto's read-write open of dbFile writes a never-synced
	// freelist, so a database this wr must not compact is refused before it.
	version, err := readOnlyDBFileSchemaVersion(dbFile)
	if err != nil {
		return stats, err
	}

	if err = checkDBSchemaVersion(dbFile, version); err != nil {
		return stats, err
	}

	tmpPath, err := compactToTempFile(dbFile, &stats)
	if err == nil {
		err = os.Rename(tmpPath, dbFile)
	}

	if err != nil && tmpPath != "" {
		_ = os.Remove(tmpPath)
	}

	return stats, err
}

// reqStatWindow is scanReqGroupStat's walk of a req group's samples, given in
// the order their keys sort in (see reqStatKey): the last given, and the
// recommendation, the first of those past the window over the rest.
type reqStatWindow struct {
	count                  int
	window                 float32
	prev                   []int
	maxVal, recommendation int
}

// newReqStatWindow returns a walk given no samples yet.
func newReqStatWindow() reqStatWindow {
	return reqStatWindow{window: jobStatWindowPercent}
}

// add gives w the next sample, val.
func (w *reqStatWindow) add(val int) {
	w.maxVal = val

	w.count++
	if w.count > jobStatWindowScaleThreshold {
		w.window = (float32(w.count) / jobStatWindowScaleThreshold) * jobStatWindowPercent
	}

	w.prev = append(w.prev, val)
	if float32(len(w.prev)) > w.window {
		w.recommendation, w.prev = w.prev[0], w.prev[1:]
	}
}

// dropStaleEndTimeIndex recovers the key's prior end time from its existing
// bucketJobsComplete record (so it must run before that record is overwritten)
// and, if different from newNanos, deletes the prior forward index entry. It
// reports whether the index still needs the new entry written: false only when
// the prior end time equals newNanos (idempotent re-archive). A Get result is
// only valid until the next mutation, so oldEncoded is decoded immediately and
// only the extracted nanos kept; this is safe because we read bucketJobsComplete
// and mutate only bucketEndTimeToKey.
func dropStaleEndTimeIndex(tx *bolt.Tx, jobKey []byte, newNanos int64, ch codec.Handle) (bool, error) {
	oldEncoded := tx.Bucket(bucketJobsComplete).Get(jobKey)
	if len(oldEncoded) == 0 {
		return true, nil
	}

	oldJob, err := decodeStoredJob(oldEncoded, ch)
	if err != nil {
		return false, err
	}

	oldNanos := oldJob.EndTime.UnixNano()
	if oldNanos == newNanos {
		return false, nil
	}

	oldTimeBytes := endTimeToBytes(oldNanos)

	return true, tx.Bucket(bucketEndTimeToKey).Delete(endTimeIndexKey(oldTimeBytes, jobKey))
}

// endTimeToBytes encodes a UnixNano end time as endTimeBytes big-endian bytes,
// clamping a non-positive value to all-zero bytes so a zero/pre-1970 time cannot
// wrap through uint64 into a high-sorting key.
func endTimeToBytes(nanos int64) []byte {
	b := make([]byte, endTimeBytes)
	if nanos > 0 {
		binary.BigEndian.PutUint64(b, uint64(nanos))
	}

	return b
}

// endTimeIndexKey returns the bucketEndTimeToKey key for an archived job:
// 8-byte big-endian end-time UnixNano, then dbDelimiter, then its job key.
// Sorts chronologically as raw bytes.
func endTimeIndexKey(endNanos, jobKey []byte) []byte {
	key := make([]byte, 0, len(endNanos)+len(dbDelimiter)+len(jobKey))
	key = append(key, endNanos...)
	key = append(key, dbDelimiter...)

	return append(key, jobKey...)
}

// decodeJob decodes a Job we previously stored in one of our job buckets, and
// applies the invariants a stored Job must satisfy before anything else sees it.
// Every read of a stored Job goes through here, so that a db written by an older
// wr cannot bring a cwd_matters job carrying a cleanup behaviour back into a
// running server (see Job.dropImpossibleCleanups).
func (db *db) decodeJob(encoded []byte) (*Job, error) {
	return decodeStoredJob(encoded, db.ch)
}

// bestEffortWriter is the single long-lived goroutine that persists all queued
// best-effort change/exit updates. Each wake drains everything currently pending
// into ONE write transaction, so a mass state-change burst can neither spawn an
// unbounded number of write goroutines nor collapse into thousands of tiny
// fsync'd txns that starve the synchronous archive path (the reliable4 freeze).
// Started by initDB; stopped, after a final drain, by close() via
// stopBestEffortWriter.
func (db *db) bestEffortWriter(ctx context.Context) {
	defer close(db.beWriterDone)
	defer internal.LogPanic(ctx, "jobqueue database best-effort writer", true)

	for {
		select {
		case <-db.beStop:
			db.beMu.Lock()
			db.beStopped = true
			db.beMu.Unlock()

			db.drainBestEffort(ctx)

			return
		case <-db.beSignal:
			db.drainBestEffort(ctx)
		}
	}
}

// kickBestEffortWriter wakes the writer to drain pending work. beSignal is
// buffered(1) so this never blocks the caller (which may hold db.Lock/wgMutex)
// and coalesced kicks are harmless: one drain persists everything pending.
func (db *db) kickBestEffortWriter() {
	select {
	case db.beSignal <- struct{}{}:
	default:
	}
}

// drainBestEffort persists every currently-pending best-effort write in a single
// transaction, then releases the batch's wg/exit tracking and replies to any
// caller waiting on this drain. Best-effort for the callers that do not wait: a
// write error is logged, not returned.
func (db *db) drainBestEffort(ctx context.Context) {
	batch := db.swapBestEffort()

	if bestEffortSwappedHook != nil {
		bestEffortSwappedHook()
	}

	if len(batch.wgkeys) == 0 {
		return
	}

	// the default is "did not commit", not nil: db.bolt.Update rolls a panicking
	// transaction back but does not recover it (neither does bbolt.Batch, which
	// reruns a panicking function solo with Update), so a panic inside
	// batch.apply unwinds through this deferred reply carrying no error of its own.
	// A waiter handed nil there would read it as "your write is on disk" for a
	// transaction that rolled back, which is the acknowledge-before-durable bug
	// handleStart's wait exists to close. Only a successful write clears it.
	err := errBestEffortWriteAborted

	defer func() { db.doneBestEffort(batch, err) }()

	if err = db.updateInTurnSince(writerBestEffort, batch.oldest, len(batch.wgkeys), batch.apply); err != nil {
		clog.Error(ctx, "Database best-effort job update failed", "err", err)

		return
	}

	// Only change-updates mark the db dirty for backup, exactly as the pre-fix
	// per-path code did (launchJobChangeUpdate set it; launchJobExitUpdate did
	// not); a periodic backup may lag the last exit-only writes, which is fine for
	// the DR snapshot (see bugfix 260727-2).
	if len(batch.changes) > 0 {
		db.backupDirty.Store(true)
	}
}

// swapBestEffort atomically takes ownership of all currently-pending best-effort
// work and resets the shared structures, so enqueuers keep appending (never
// blocking) while the writer persists the snapshot.
func (db *db) swapBestEffort() beBatch {
	db.beMu.Lock()
	defer db.beMu.Unlock()

	batch := beBatch{
		changes: db.beChanges, exits: db.beExits, wgkeys: db.beWGKeys, waiters: db.beWaiters,
		stats: db.reqStats, oldest: db.turns.swapped(writerBestEffort),
	}
	db.beChanges = make(map[string]beChange)
	db.beExits = nil
	db.beWGKeys = nil
	db.beWaiters = nil

	return batch
}

// doneBestEffort releases a drained batch's db.wg tracking, hands the drain's
// outcome to every caller waiting on it, and decrements the in-progress exit
// counter. It is deferred so it runs even if the write panicked or errored, so
// close()'s wg.Wait, waitForJobExitUpdates and any waiter can never hang.
func (db *db) doneBestEffort(batch beBatch, err error) {
	for _, wgk := range batch.wgkeys {
		db.wg.Done(wgk)
	}

	// each waiter channel is buffered(1) and never closed, so this neither blocks
	// the writer nor can send on a closed channel (as archiveOp.reply does).
	for _, waiter := range batch.waiters {
		waiter <- err
	}

	if len(batch.exits) > 0 {
		db.updatingAfterJobExit.Add(-int64(len(batch.exits)))
	}
}

// stopBestEffortWriter tells the writer to do a final drain and exit, then waits
// for it. Called once from finaliseBackup (close()), before the wg drain and
// final backup, so no queued change/exit write is lost on shutdown.
func (db *db) stopBestEffortWriter() {
	close(db.beStop)
	<-db.beWriterDone
}

// archiveOp is one caller's pending archive, waiting for the coalescing archive
// writer to persist it and hand back its own outcome.
type archiveOp struct {
	key     []byte
	encoded []byte
	job     *Job
	result  chan error // buffered(1): this caller's individual reply
	// outcome is set by the writer to what it did, for the caller to read once
	// it has its reply, and endTime to the EndTime of the completion it wrote.
	outcome archiveOutcome
	endTime time.Time
	// queued is when the caller offered this archive to the writer, so the
	// periodic fold summary can report how long it then waited to be picked up
	// (see archivefold.go). Set by archiveJob before enqueuing, so the wait
	// includes acquiring arMu.
	queued  time.Time
	replied bool // writer-only, so reply() is idempotent
}

// reply gives this archive's own outcome to its waiting caller, at most once.
// result is buffered and never closed, so this neither blocks the writer nor can
// ever send on a closed channel.
func (op *archiveOp) reply(err error) {
	if op.replied {
		return
	}

	op.replied = true
	op.result <- err
}

// archiveWriter is the single long-lived goroutine that persists archives. Each
// wake folds EVERY currently-pending archive into ONE write transaction and then
// replies to each waiter individually, so a deep archive queue drains in one
// commit rather than one commit per job (see the arMu comment on the db struct for
// the production failure this exists to prevent). Started by initDB; stopped,
// after a final drain, by close() via stopArchiveWriter.
func (db *db) archiveWriter(ctx context.Context) {
	defer close(db.arWriterDone)
	defer db.failPendingArchives()
	defer internal.LogPanic(ctx, "jobqueue database archive writer", true)

	for {
		select {
		case <-db.arStop:
			db.drainArchives(true)

			return
		case <-db.arSignal:
			db.drainArchives(false)
		}
	}
}

// enqueueArchive queues op for the archive writer and kicks it. It reports false
// if the writer has already made its final drain, so the caller is told the
// database is closed instead of waiting for a reply that can never come. arSignal
// is buffered(1), so the kick never blocks and coalesced kicks are harmless: one
// drain persists everything pending.
func (db *db) enqueueArchive(op *archiveOp) bool {
	db.arMu.Lock()

	if db.arStopped {
		db.arMu.Unlock()

		return false
	}

	db.arPending = append(db.arPending, op)
	db.turns.queued(writerArchive)
	db.arMu.Unlock()

	select {
	case db.arSignal <- struct{}{}:
	default:
	}

	return true
}

// swapArchives takes ownership of every currently-pending archive and resets the
// queue, so callers keep enqueuing (never blocking) while the writer persists the
// snapshot. It also returns when the first of them was queued, for the
// writer's write turn. When final is true it also latches the queue shut in the
// same critical section, so an archive submitted after the last drain is
// rejected rather than left waiting forever.
func (db *db) swapArchives(final bool) ([]*archiveOp, time.Time) {
	db.arMu.Lock()
	defer db.arMu.Unlock()

	ops, oldest := db.arPending, db.turns.swapped(writerArchive)
	db.arPending = nil

	if final {
		db.arStopped = true
	}

	return ops, oldest
}

// drainArchives persists every currently-pending archive, all of them in ONE write
// transaction, and replies to each waiter with its own outcome.
func (db *db) drainArchives(final bool) {
	ops, oldest := db.swapArchives(final)
	if len(ops) == 0 {
		return
	}

	// how long these callers waited to be picked up, recorded once per archive
	// here rather than per transaction, so a per-job retry cannot double-count it
	// (see archivefold.go).
	db.arFold.observeWaits(ops, time.Now())

	applyFolded(ops, func(ops []*archiveOp, failed *int) error {
		return db.archiveTx(ops, failed, oldest)
	})

	// mark the db dirty for the backup ticker exactly as the pre-fix per-archive
	// path did: unconditionally, after the write attempt.
	db.backupDirty.Store(true)
}

// enqueueExitLocked adds exit, and waiter if not nil, to the pending best-effort
// batch. Must be called with db.RLock (or Lock), db.wgMutex and db.beMu held.
func (db *db) enqueueExitLocked(exit jobExitData, waiter chan error) {
	db.beSeq++
	exit.seq = db.beSeq
	db.beExits = append(db.beExits, exit)
	db.trackBestEffortLocked(db.wg.Add(1))

	if waiter != nil {
		db.beWaiters = append(db.beWaiters, waiter)
	}
}

// enqueueChangeLocked adds key's latest encoded live value, and waiter if not
// nil, to the pending best-effort batch, replacing any run state queued for key
// before it, which the full value is newer than. Must be called with db.RLock
// (or Lock), db.wgMutex and db.beMu held.
func (db *db) enqueueChangeLocked(key string, encoded []byte, waiter chan error) {
	db.enqueueChangeInSlotLocked(key, encoded, db.wg.Add(1))

	if waiter != nil {
		db.beWaiters = append(db.beWaiters, waiter)
	}
}

// enqueueRunStateLocked adds key's latest encoded run state (db.encode of a
// jobRunState), and waiter if not nil, to the pending best-effort batch,
// keeping any full live value queued for key before it. Must be called with
// db.RLock (or Lock), db.wgMutex and db.beMu held.
func (db *db) enqueueRunStateLocked(key string, encoded []byte, waiter chan error) {
	db.beSeq++
	change := db.beChanges[key]
	change.runState = encoded
	change.rsSeq = db.beSeq
	db.beChanges[key] = change
	db.trackBestEffortLocked(db.wg.Add(1))

	if waiter != nil {
		db.beWaiters = append(db.beWaiters, waiter)
	}
}

// enqueueChangeInSlotLocked adds key's latest encoded live value to the pending
// best-effort batch, to release the db.wg slot wgKey once it is written,
// replacing any run state queued for key before it, which the full value is
// newer than. Must be called with db.beMu held.
func (db *db) enqueueChangeInSlotLocked(key string, encoded []byte, wgKey string) {
	db.beSeq++
	db.beChanges[key] = beChange{encoded: encoded, seq: db.beSeq}
	db.trackBestEffortLocked(wgKey)
}

// trackBestEffortLocked adds a write just queued to the pending batch's db.wg
// keys, to be released once the batch is persisted, and tells the write turns
// a request is queued for the writer, unless it has made its final drain (see
// writeTurns). Every best-effort write is queued through here. Must be called
// with db.beMu held.
func (db *db) trackBestEffortLocked(wgKey string) {
	db.beWGKeys = append(db.beWGKeys, wgKey)

	if !db.beStopped {
		db.turns.queued(writerBestEffort)
	}
}

// putNewLiveJobs is putLiveRecords for the jobs of an add, except that it
// leaves alone the live record, and run-state record, of any job that has been
// handed out to a runner (see liveRecordKept).
//
// The add path already leaves out every job the in-memory queue holds, so this
// only matters when two adds of the same new job race: both find it absent from
// the queue, the first queues it and it is reserved, and the second's fresh copy
// is written after that reservation. The second add then finds the job queued
// and counts it a duplicate, so keeping the stored records is what keeps the
// database agreeing with memory; replacing them would have a manager that
// crashed recover the job as never started and run it a second time.
//
// If instead the second add's fresh copy is written after the reservation's run
// state is queued but before it is drained, the drain puts that run state over
// the fresh copy, so until the job's next full write its stored non-run fields
// are the second add's. That window is no wider than that of a stale queued
// full change.
//
// A live record that cannot be decoded, without a matching run-state record, is
// replaced, since the fresh copy is the only readable one there is. It ignores
// its bucket argument (always bucketJobsLive), which the sobsdPutter signature
// requires. You must be inside a bolt transaction when calling this.
func (db *db) putNewLiveJobs(tx *bolt.Tx, _ []byte, encodes sobsd) error {
	bjobs := tx.Bucket(bucketJobsLive)
	runStates := tx.Bucket(bucketJobRunState)

	for _, doublet := range encodes {
		existing := bjobs.Get(doublet[0])
		if existing != nil && db.liveRecordKept(runStates, doublet[0], existing) {
			continue
		}

		if err := putLiveRecord(tx, doublet[0], doublet[1]); err != nil {
			return err
		}
	}

	return nil
}

// liveRecordKept says whether an add must keep key's existing live record:
// a run-state record in runStates (nil for a database without that bucket)
// matches it, or liveRecordHandedOut says so of the job it decodes to.
func (db *db) liveRecordKept(runStates *bolt.Bucket, key, existing []byte) bool {
	if runStates != nil {
		if _, matches := runStateOver(existing, runStates.Get(key)); matches {
			return true
		}
	}

	job, err := db.decodeJob(existing)

	return err == nil && liveRecordHandedOut(job)
}

// liveRecordHandedOut says whether job, decoded from a live record, has been
// handed out to a runner: it is reserved, running, lost, delayed, buried or
// suspended, or has been attempted or started. A complete job's live record is
// one a dependency re-run put there for it to run again, so it does not count.
func liveRecordHandedOut(job *Job) bool {
	return runStateHandedOut(job.State, job.Attempts, job.StartTime)
}

// storeRepGroupLookups stores the RepGroup->key lookup of each of the given
// jobs, and records their RepGroups, so they can be found by those RepGroups
// once complete. It stores nothing else about them: it is for jobs that are
// already queued and have been added again under another RepGroup.
func (db *db) storeRepGroupLookups(ctx context.Context, jobs []*Job) error {
	rgLookups := make(sobsd, 0, len(jobs))

	var rgs sobsd

	seen := make(map[string]bool)

	for _, job := range jobs {
		job.RLock()
		repGroup := job.RepGroup
		job.RUnlock()

		rgLookups = append(rgLookups, [2][]byte{db.generateLookupKey(repGroup, []byte(job.Key())), nil})

		if !seen[repGroup] {
			seen[repGroup] = true
			rgs = append(rgs, [2][]byte{[]byte(repGroup), nil})
		}
	}

	if err := db.storeNewJobData(ctx, nil, rgLookups, nil, nil, rgs); err != nil {
		return err
	}

	db.backupDirty.Store(true)

	return nil
}

// archiveCompletion is archiveJob, also reporting what the write did.
func (db *db) archiveCompletion(key string, job *Job) (archiveOutcome, error) {
	encoded, err := db.encodeJob(job)
	if err != nil {
		return archiveNotWritten, err
	}

	op := &archiveOp{
		key:     []byte(key),
		encoded: encoded,
		job:     job,
		result:  make(chan error, 1),
		queued:  time.Now(),
	}

	if !db.enqueueArchive(op) {
		return archiveNotWritten, errDBClosed
	}

	if err = <-op.result; err != nil {
		return archiveNotWritten, err
	}

	return op.outcome, nil
}

// storeNewJobsGuarded is storeNewJobs, but if the add read any live dependents,
// guard, registered before the add reads them (rerunGuards.register), is given
// their keys and the key of the first job the add will store in the live
// bucket, before anything is written. The write then puts back in the live
// bucket, in the same transaction as that job, any of them whose run guard saw
// archived (see running_dependent.go). With no guard, it looks at all of them.
func (db *db) storeNewJobsGuarded(ctx context.Context, jobs []*Job, ignoreAdded bool,
	guard *rerunGuard) (storedNewJobs, error) {
	var stored storedNewJobs

	encodedJobs, rgLookups, depGroupsSeen, rdgLookups, rgs,
		jobsToQueue, jobsToUpdate, alreadyAdded, err := db.prepareNewJobs(jobs, ignoreAdded)

	stored.jobsToQueue, stored.dependents.jobs, stored.alreadyAdded = jobsToQueue, jobsToUpdate, alreadyAdded
	if err != nil {
		return stored, err
	}

	atRisk := guardDependentsRead(guard, jobsToUpdate, firstKey(encodedJobs))

	if len(encodedJobs) > 0 {
		stores := db.newJobStores(encodedJobs, rgLookups, depGroupsSeen, rdgLookups, rgs)
		stored.dependents.putBack = db.putBackArchivedDependentsWith(stores, atRisk)
		err = db.storeNewJobStores(ctx, stores)
	}

	if err == nil && alreadyAdded.Complete != len(jobs) {
		db.backupDirty.Store(true)
	}

	return stored, err
}

// guardDependentsRead gives guard the keys of the dependents an add read, and
// returns what reports, in the add's write transaction, the keys of those that
// may have left the live bucket: nil if it read none, or all of them if there is
// no guard. The test hooks around it let a dependent finish either side of it.
func guardDependentsRead(guard *rerunGuard, dependents []*Job, member []byte) func() []string {
	if dependentsGuardHook != nil {
		dependentsGuardHook()
	}

	var atRisk func() []string

	keys := jobKeys(dependents)

	switch {
	case guard != nil:
		guard.setDependents(keys, member)

		if len(keys) > 0 {
			atRisk = guard.atRiskKeys
		}
	case len(keys) > 0:
		atRisk = func() []string { return keys }
	}

	if dependentsReadHook != nil {
		dependentsReadHook()
	}

	return atRisk
}

// firstKey returns the smallest of the keys of encodes, which is the first
// stored, however the store is split into transactions (see storeBatched).
func firstKey(encodes sobsd) []byte {
	var first []byte

	for _, doublet := range encodes {
		if first == nil || bytes.Compare(doublet[0], first) < 0 {
			first = doublet[0]
		}
	}

	return first
}

// putBackArchivedDependentsWith makes the live bucket store of stores also, in
// each transaction it writes in, put back the archived dependents atRisk reports
// (see putBackArchivedDependentsTx), returning the set it will record their keys
// in. It returns nil if there is no atRisk.
func (db *db) putBackArchivedDependentsWith(stores []newJobStore, atRisk func() []string) map[string]bool {
	if atRisk == nil {
		return nil
	}

	putBack := make(map[string]bool)
	live := &stores[len(stores)-1]
	put := live.put

	live.put = func(tx *bolt.Tx, bucket []byte, encodes sobsd) error {
		if err := put(tx, bucket, encodes); err != nil {
			return err
		}

		return db.putBackArchivedDependentsTx(tx, atRisk(), putBack)
	}

	return putBack
}

// putBackArchivedDependentsTx puts back in the live bucket, as rerunRecords' live
// record of its complete record, each of the keyed dependents an add read live
// whose run has since been archived, recording its key in putBack. It runs in
// the transaction that stores the add's jobs, so a crash cannot store them
// without also doing this: their dep groups gained a member after these runs
// started, so they must run again. Doing it again in a later transaction of the
// same add finds them live and does nothing.
func (db *db) putBackArchivedDependentsTx(tx *bolt.Tx, keys []string, putBack map[string]bool) error {
	live := tx.Bucket(bucketJobsLive)
	complete := tx.Bucket(bucketJobsComplete)

	for _, k := range keys {
		key := []byte(k)
		if live.Get(key) != nil {
			continue
		}

		encoded := complete.Get(key)
		if encoded == nil {
			continue
		}

		_, record, err := db.rerunRecords(encoded)
		if err != nil {
			return err
		}

		if err = putLiveRecord(tx, key, record); err != nil {
			return err
		}

		putBack[k] = true
	}

	return nil
}

// storeNewJobStores is storeNewJobData for the stores newJobStores returned.
func (db *db) storeNewJobStores(ctx context.Context, stores []newJobStore) error {
	// the sorting below used to happen in per-bucket goroutines, which is where
	// a panic in it was logged and exited on.
	defer internal.LogPanic(ctx, "jobqueue database storeNewJobs", true)

	for _, s := range stores {
		sort.Sort(s.encodes)
	}

	// an add too big for one transaction keeps its own chunked path: those are
	// rare and each of their chunks is already a full transaction's worth, so
	// there is nothing for folding to win.
	if storesNeedChunking(stores) {
		return db.storeNewJobDataChunked(stores)
	}

	foldBytes, foldPuts := newJobsFoldCost(stores)

	op := &newJobsOp{
		stores:    stores,
		result:    make(chan error, 1),
		foldBytes: foldBytes,
		foldPuts:  foldPuts,
	}

	if !db.enqueueNewJobs(op) {
		return errDBClosed
	}

	return <-op.result
}

// prepareJobChange encodes job's live record as it will be once change has been
// made, without making it, and takes a db.wg slot for the write. change may set
// only the job's State and UntilBuried, which are put back after the encode; the
// job is write-locked meanwhile, so nobody sees them changed.
//
// It is for a change made while holding a lock others wait on, such as a kick or
// resume under the queue's lock, so that the whole-job encode, and any wait for
// the db lock behind a job exit's encode, happen before that lock is taken. Pass
// the result to queueJobChangeAhead once the change is being made, or to
// discardJobChangeAhead if it will not be. It returns nil, having logged any
// error but errDBClosed, if the write cannot be queued; the change is then made
// without one, as updateJobAfterChange would.
func (db *db) prepareJobChange(ctx context.Context, job *Job, change func(*Job)) *jobChangeAhead {
	key := job.Key()

	wgKey, ok := db.addOpenWG()
	if !ok {
		return nil
	}

	encoded, writeLocks, err := db.encodeChanged(job, change)
	if err != nil {
		db.wg.Done(wgKey)
		clog.Error(ctx, "Database operation updateJobAfterChange failed due to Encode failure", "err", err)

		return nil
	}

	return &jobChangeAhead{key: key, encoded: encoded, writeLocks: writeLocks, wgKey: wgKey}
}

// encodeChanged is prepareJobChange's encode: it encodes job with change made,
// puts the State and UntilBuried change set back, and begins the job's change
// ahead, returning the count beginChangeAheadLocked gave.
func (db *db) encodeChanged(job *Job, change func(*Job)) ([]byte, uint64, error) {
	job.Lock()
	defer job.Unlock()

	state, untilBuried := job.State, job.UntilBuried
	change(job)
	encoded, err := db.encode(job)
	job.State, job.UntilBuried = state, untilBuried

	if err != nil {
		return nil, 0, err
	}

	return encoded, job.beginChangeAheadLocked(), nil
}

// addOpenWG takes a db.wg slot and returns its key, unless the db is closed.
func (db *db) addOpenWG() (string, bool) {
	db.RLock()
	defer db.RUnlock()

	if db.closed {
		return "", false
	}

	db.wgMutex.Lock()
	defer db.wgMutex.Unlock()

	return db.wg.Add(1), true
}

// queueJobChangeAhead makes change to job under its write lock and queues the
// write ahead prepared. If job has been write-locked since ahead was encoded, or
// ahead was outdated, job may differ from that encoding, so it is encoded afresh
// instead, which is rare. A nil ahead only makes the change.
//
// It takes no db lock, so a caller holding the queue's lock never waits on
// another goroutine's encode. Writes of one job still queue in the order they
// encoded it, as queueJobChange's do: the job stays write-locked until its
// write is queued, and an unchanged job's encoding is its current one.
//
//nolint:funlen // the prod-inert test seam takes it over; the job lock must span it all.
func (db *db) queueJobChangeAhead(ctx context.Context, job *Job, ahead *jobChangeAhead, change func(*Job)) {
	job.Lock()
	defer job.Unlock()

	change(job)

	if ahead == nil {
		return
	}

	key, encoded, err := db.currentJobChange(job, ahead)
	if err != nil {
		db.wg.Done(ahead.wgKey)
		clog.Error(ctx, "Database operation updateJobAfterChange failed due to Encode failure", "err", err)

		return
	}

	if jobChangeAheadQueueingHook != nil {
		jobChangeAheadQueueingHook(key)
	}

	db.beMu.Lock()

	if db.beStopped {
		db.beMu.Unlock()
		db.wg.Done(ahead.wgKey)

		return
	}

	db.enqueueChangeInSlotLocked(key, encoded, ahead.wgKey)
	db.beMu.Unlock()

	db.kickBestEffortWriter()
}

// currentJobChange ends ahead's change and returns the key and live record of
// job, which the caller has just write-locked and changed: ahead's, unless job
// may have changed since ahead was encoded or ahead was outdated, when it
// encodes job afresh.
func (db *db) currentJobChange(job *Job, ahead *jobChangeAhead) (string, []byte, error) {
	if job.endChangeAheadLocked(ahead.writeLocks) && ahead.encoded != nil {
		return ahead.key, ahead.encoded, nil
	}

	encoded, err := db.encode(job)

	return job.Key(), encoded, err
}

// moveJobChangeAhead moves a write prepareJobChange prepared for from onto to,
// a job that has replaced from, and returns it for queueJobChangeAhead with to.
// from's encoding is not to's, so it is outdated, and to is encoded afresh
// when queued. ahead may be nil, when nil is returned.
func (db *db) moveJobChangeAhead(from, to *Job, ahead *jobChangeAhead) *jobChangeAhead {
	if ahead == nil {
		return nil
	}

	from.Lock()
	from.endChangeAheadLocked(ahead.writeLocks)
	from.Unlock()

	to.Lock()
	writeLocks := to.beginChangeAheadLocked()
	to.Unlock()

	return &jobChangeAhead{key: ahead.key, writeLocks: writeLocks, wgKey: ahead.wgKey}
}

// discardJobChangeAhead abandons a write prepareJobChange prepared for job, for
// a change that will not be made. ahead may be nil.
func (db *db) discardJobChangeAhead(job *Job, ahead *jobChangeAhead) {
	if ahead == nil {
		return
	}

	job.Lock()
	job.endChangeAheadLocked(ahead.writeLocks)
	job.Unlock()

	db.wg.Done(ahead.wgKey)
}

// snapshotJobExitLocked encodes the job and snapshots the fields needed to
// persist it after exit. On an encoding error nothing should be done. The caller
// must hold job's lock, read or write.
func (db *db) snapshotJobExitLocked(job *Job, stdo, stde []byte, forceStorage bool) (jobExitData, error) {
	exit := newJobExitData(job, stdo, stde, forceStorage)

	encoded, err := db.encode(job)
	if err != nil {
		return jobExitData{}, err
	}

	exit.encoded = encoded

	return exit, nil
}

// readLiveJobsTx returns every job in the live bucket, overlaid with its
// matching run-state record (counted in rsr), and the keys of the run-state
// records it did not apply: stale, orphaned or undecodable.
func (db *db) readLiveJobsTx(tx *bolt.Tx, rsr *runStateRecovery) ([]*Job, []string, error) {
	var jobs []*Job

	drop, err := db.eachLiveJobTx(tx, rsr, func(_ []byte, job *Job) error {
		jobs = append(jobs, job)

		return nil
	})

	return jobs, drop, err
}

// updateJobRunStateDurable is updateJobAfterChangeDurable for the run state: it
// queues job's run-state record, which recovery overlays on its live record,
// and blocks until the drain that covers it has committed.
//
// The caller must not hold a job's lock, db.arMu or db.beMu: a writer whose
// write turn is kept for it may take any of those on its way to that turn (see
// writeTurns), so no writer would get a turn and this would never return. Nor
// may it hold db.wgMutex, which queueJobRunState takes itself.
func (db *db) updateJobRunStateDurable(job *Job) error {
	return awaitQueuedWrite(db.queueJobRunState, job)
}

// awaitQueuedWrite queues job's write with queue and returns the outcome of the
// drain that covers it.
func awaitQueuedWrite(queue func(*Job, chan error) error, job *Job) error {
	waiter := make(chan error, 1)

	if err := queue(job, waiter); err != nil {
		return err
	}

	return <-waiter
}

// queueJobRunState encodes job's run state outside any transaction and queues
// it for the best-effort writer, which puts it as job's run-state record over
// its live record. Like queueJobChange it holds db.RLock and job.RLock until the
// write is queued, so writes of one job queue in the order they encoded it, and
// a non-nil waiter is answered by the drain that covers this write; on error
// nothing was queued and the waiter will never be answered.
func (db *db) queueJobRunState(job *Job, waiter chan error) error {
	db.RLock()
	defer db.RUnlock()

	if db.closed {
		return errDBClosed
	}

	key := job.Key()

	job.RLock()
	defer job.RUnlock()

	encoded, err := db.encode(newJobRunState(job))
	if err != nil {
		return err
	}

	callJobChangeEncodedHook()

	db.wgMutex.Lock()
	defer db.wgMutex.Unlock()

	db.beMu.Lock()
	db.enqueueRunStateLocked(key, encoded, waiter)
	db.beMu.Unlock()

	db.kickBestEffortWriter()

	return nil
}

// callJobChangeEncodedHook calls jobChangeEncodedHook if a test has set it.
func callJobChangeEncodedHook() {
	if jobChangeEncodedHook != nil {
		jobChangeEncodedHook()
	}
}

// noteArchivesWritten records on each job that its ops' archives of it have
// committed (see Job.archivedEndTime), unless err says they did not. The archive
// writer calls it before it starts another transaction, so that transaction sees
// it.
func noteArchivesWritten(ops []*archiveOp, err error) {
	if err != nil {
		return
	}

	for _, op := range ops {
		if op.outcome == archiveAlreadyWritten {
			continue
		}

		op.job.Lock()
		op.job.archivedEndTime = op.endTime
		op.job.Unlock()
	}
}

// updateJobAfterExitDurable is updateJobAfterExit, but it blocks until the drain
// that covers this job's write has committed, and returns that write's outcome.
// Like updateJobAfterChangeDurable it shares the best-effort writer's coalesced
// drain rather than costing a transaction of its own (see handleRelease).
//
// The caller must not hold a job's lock, db.arMu or db.beMu: a writer whose
// write turn is kept for it may take any of those on its way to that turn (see
// writeTurns), so no writer would get a turn and this would never return. Nor
// may it hold db.wgMutex, which queueJobExit takes itself.
func (db *db) updateJobAfterExitDurable(job *Job, stdo, stde []byte, forceStorage bool) error {
	waiter := make(chan error, 1)

	if err := db.queueJobExit(job, stdo, stde, forceStorage, waiter); err != nil {
		return err
	}

	return <-waiter
}

// queueJobExit snapshots job and queues its exit op for the best-effort writer.
// A non-nil waiter is answered by the drain that covers this write; on error
// nothing was queued and the waiter will never be answered.
//
// job stays read-locked until the op is queued, as in queueJobChange, so writes
// of one job queue in the order they encoded it. A kick's write, which
// queueJobChangeAhead queues without a db lock, then cannot queue between this
// encode and its op, and leave the job stored as buried while it is ready.
func (db *db) queueJobExit(job *Job, stdo, stde []byte, forceStorage bool, waiter chan error) error {
	db.Lock()
	defer db.Unlock()

	if db.closed {
		return errDBClosed
	}

	job.RLock()
	defer job.RUnlock()

	exit, err := db.snapshotJobExitLocked(job, stdo, stde, forceStorage)
	if err != nil {
		return err
	}

	if jobExitSnapshotHook != nil {
		jobExitSnapshotHook(exit.key)
	}

	db.updatingAfterJobExit.Add(1)

	db.wgMutex.Lock()
	defer db.wgMutex.Unlock()

	db.launchJobExitUpdate(exit, waiter)

	return nil
}

// retrieveStoredLimits returns the limit stored for each of the given groups,
// in the same order, or -1 for a group with none stored, all read in one
// transaction.
func (db *db) retrieveStoredLimits(groups []string) ([]int64, error) {
	limits := make([]int64, len(groups))

	err := db.bolt.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketLGs)

		for i, group := range groups {
			limits[i] = -1

			if v := b.Get([]byte(group)); v != nil {
				limits[i] = int64(binary.BigEndian.Uint64(v)) //nolint:gosec // stored from a non-negative int64
			}
		}

		return nil
	})

	return limits, err
}

// newJobsWriterKind is the kind of write turn a transaction of ops takes:
// writerLargeNewJobs, with no preference, if any one of them carries more than
// newJobsPreferMaxBytes, else writerNewJobs. It looks at each add rather than
// the fold, so that many small adds folded together, each with a client
// waiting on it, keep the preference.
func newJobsWriterKind(ops []*newJobsOp) writerKind {
	for _, op := range ops {
		if op.foldBytes > newJobsPreferMaxBytes {
			return writerLargeNewJobs
		}
	}

	return writerNewJobs
}

// foldedOp is one caller's pending write, waiting for a coalescing writer to
// persist it and hand back that caller's own outcome. Both synchronous coalescing
// writers' ops (archiveOp, newJobsOp) are one.
type foldedOp interface {
	reply(err error)
}

// applyFolded folds ops into ONE write transaction, via applyTx, and replies to
// each waiter individually. It mirrors bbolt.Batch's per-caller error semantics,
// so one bad op cannot fail its transaction-mates: an op that fails the shared
// transaction is taken out of it and the rest are retried together, then each
// removed op is re-run in a transaction of its own so its caller gets its own
// error. The loop always terminates because every pass either replies to
// everything left or removes one op.
//
// applyTx must report a failing op's index through its second argument (and
// nothing at all when that argument is nil), so this can tell "the shared
// transaction failed because of one op" from "it failed as a whole".
//
// This is shared by the archive and new jobs writers rather than written twice
// because the error isolation is the subtle part of both - the swap-remove, the
// solo re-runs, and the termination argument above - and a third coalescing
// writer would otherwise copy it a third time.
func applyFolded[T foldedOp](ops []T, applyTx func(ops []T, failed *int) error) {
	var solo []T

	for len(ops) > 0 {
		failed := -1

		err := applyTx(ops, &failed)
		if failed >= 0 {
			solo = append(solo, ops[failed])
			ops[failed], ops = ops[len(ops)-1], ops[:len(ops)-1]

			continue
		}

		for _, op := range ops {
			op.reply(err)
		}

		break
	}

	for _, op := range solo {
		op.reply(applyTx([]T{op}, nil))
	}
}

// archiveTx applies every op's archive within one write transaction, taking a
// write turn for a batch whose first archive was queued at oldest. If an op's
// own work fails, its index is recorded in failed (when non-nil) and the whole
// transaction is rolled back, so the caller can take that op out and retry the
// rest.
func (db *db) archiveTx(ops []*archiveOp, failed *int, oldest time.Time) error {
	started := time.Now()

	var begun time.Time

	err := db.updateInTurnSince(writerArchive, oldest, len(ops), func(tx *bolt.Tx) error {
		begun = time.Now()

		for i, op := range ops {
			if err := db.applyArchiveOp(tx, op); err != nil {
				if failed != nil {
					*failed = i
				}

				return err
			}
		}

		return nil
	})

	// the fold this transaction achieved, how long it took in total, and how much
	// of that was spent waiting for its write turn and bolt's single write lock
	// before the transaction body ran - so other transactions starving the
	// archive writer is distinguishable from this transaction's own commit being
	// expensive (archivefold.go).
	db.arFold.observeTx(len(ops), time.Since(started), begun.Sub(started))

	noteArchivesWritten(ops, err)

	return err
}

// applyArchiveOp applies one archive within tx, turning a panic into that
// archive's own error, so a single malformed job fails one archive instead of
// taking the whole manager down; the transaction is rolled back either way.
// Neither db.bolt.Update nor bbolt.Batch gives this: Batch's safelyCall recovers
// a panic only to have the caller rerun the function solo with Update, where it
// panics again.
func (db *db) applyArchiveOp(tx *bolt.Tx, op *archiveOp) (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("%w: %v", errArchivePanic, p)
		}
	}()

	var already bool

	op.endTime, already = op.job.completionArchived()
	if already {
		op.outcome = archiveAlreadyWritten

		return nil
	}

	op.outcome, err = db.archiveJobTx(tx, op.key, op.encoded, op.job)

	return err
}

// failPendingArchives latches the archive queue shut and fails anything still in
// it. The normal shutdown drain (drainArchives(true)) leaves nothing to do here;
// this is the safety net for a writer that stopped without it, so no archive
// caller can be left waiting forever.
func (db *db) failPendingArchives() {
	ops, _ := db.swapArchives(true)

	for _, op := range ops {
		op.reply(errDBClosed)
	}
}

// stopArchiveWriter tells the archive writer to do a final drain and exit, then
// waits for it. Called once from finaliseBackup (close()), before the wg drain and
// final backup, so no queued archive is lost on shutdown.
func (db *db) stopArchiveWriter() {
	close(db.arStop)
	<-db.arWriterDone
}

// newJobsOp is one add's prepared bucket stores, waiting for the coalescing new
// jobs writer to persist them and hand back its own outcome.
type newJobsOp struct {
	stores []newJobStore
	result chan error // buffered(1): this caller's individual reply
	// foldBytes and foldPuts are what this add costs the fold budget: the encoded
	// key and value bytes it will dirty, and the number of Puts it will make. They
	// are measured once, where the op is built and outside every lock, because
	// swapNewJobs spends the budget while holding njMu and so must not re-walk
	// every pending add's stores on every transaction.
	foldBytes int
	foldPuts  int
	replied   bool // writer-only, so reply() is idempotent
}

// reply gives this add's own outcome to its waiting caller, at most once. result
// is buffered and never closed, so this neither blocks the writer nor can ever
// send on a closed channel.
func (op *newJobsOp) reply(err error) {
	if op.replied {
		return
	}

	op.replied = true
	op.result <- err
}

// newJobsFoldCost measures what an add costs the fold budget. Keys count as well
// as values because they occupy the same dirtied pages, and an item destined for
// an indexed lookup bucket counts twice: putLookups mirrors each of those into
// bucketJobLookupEntries, so it is two keyed puts rather than one (see
// putReverseLookupEntry). That mirror's key is somewhat longer than the lookup key
// it derives from, which this ignores; a budget only has to track the dominant
// term, which is the encoded job payload.
func newJobsFoldCost(stores []newJobStore) (foldBytes, foldPuts int) {
	for _, s := range stores {
		perItem := 1
		if isIndexedLookupBucket(s.bucket) {
			perItem = 2
		}

		for _, doublet := range s.encodes {
			foldBytes += perItem * (len(doublet[0]) + len(doublet[1]))
			foldPuts += perItem
		}
	}

	return foldBytes, foldPuts
}

// splitNewJobsFold divides the pending adds into the leading run one write
// transaction can afford (newJobsFoldMaxBytes, newJobsFoldMaxPuts) and the
// remainder to leave pending, spending the budget in arrival order so no add is
// reordered behind a later one. The first op is always taken even if it alone
// exceeds the budget, so an add bigger than the whole budget makes progress in a
// transaction of its own instead of being starved forever.
//
// The remainder is copied to a fresh slice rather than resliced, so the taken ops
// (up to a budget's worth of encoded bytes) become garbage the moment they are
// persisted, instead of staying reachable through the pending queue's backing
// array - which would hand back the memory the budget exists to bound.
func splitNewJobsFold(pending []*newJobsOp) (fold, remainder []*newJobsOp) {
	foldBytes, foldPuts := 0, 0

	for i, op := range pending {
		if i > 0 && overNewJobsFoldBudget(foldBytes+op.foldBytes, foldPuts+op.foldPuts) {
			return pending[:i], append([]*newJobsOp(nil), pending[i:]...)
		}

		foldBytes += op.foldBytes
		foldPuts += op.foldPuts
	}

	return pending, nil
}

// runStateHandedOut is liveRecordHandedOut of a job with the given State,
// Attempts and StartTime.
func runStateHandedOut(state JobState, attempts uint32, start time.Time) bool {
	switch state {
	case JobStateComplete:
		return false
	case JobStateReserved, JobStateRunning, JobStateLost, JobStateDelayed,
		JobStateBuried, JobStateSuspended:
		return true
	default:
		return attempts > 0 || !start.IsZero()
	}
}

// openErrorThatIsNotCorruption returns the error initDB should fail with when
// an attempt to open an existing database file failed for a reason that says
// nothing about what the file contains, or nil when the file really might be
// damaged and the restore-from-backup path should run.
//
// That path unlinks the database and copies an older backup over it, losing
// every job recorded since that backup, so it must only ever see an error that
// is evidence of damage. A lock timeout is not: another wr manager is running
// and still writing to the file, and it would keep writing to a deleted inode
// and lose everything at exit, while this manager came up on a stale backup on
// a fresh inode where the flock protects nothing (spec E7). Nor are the rest:
// they all mean the file could not be reached at all - most often because
// somebody made the database read-only, or mounted its filesystem read-only,
// before copying or inspecting it, which is the ordinary careful thing to do.
//
// The guidance in the returned error points at the errno it wraps rather than
// at the file, because for several of these the file is blameless: the process
// or the machine is out of descriptors, or there is too little memory to map
// the database.
//
// Everything else stays "corrupt (?)" and still restores from backup, since
// that is what the restore path exists for: bolt's ErrInvalid,
// ErrVersionMismatch and ErrChecksum, a file too short to hold two meta pages,
// and any error not named below. A new case that is not evidence of damage
// belongs in this switch.
func openErrorThatIsNotCorruption(err error, dbFile string) error {
	switch {
	case errors.Is(err, berrors.ErrTimeout):
		return fmt.Errorf("%w: %s", ErrDBLocked, dbFile)
	case errors.Is(err, fs.ErrPermission), // includes EACCES and EPERM
		errors.Is(err, syscall.EROFS),  // read-only filesystem
		errors.Is(err, syscall.EISDIR), // a directory where the database should be
		errors.Is(err, syscall.EIO),    // the device could not be read
		errors.Is(err, syscall.EMFILE), // this process is out of file descriptors
		errors.Is(err, syscall.ENFILE), // the machine is out of file descriptors
		errors.Is(err, syscall.ENOMEM), // too little memory to map the database
		errors.Is(err, syscall.ESTALE), // a stale handle on a network filesystem
		errors.Is(err, syscall.ELOOP):  // symlinks the path could not be resolved through
		return fmt.Errorf("%w %s (%w); it has been left untouched, so resolve "+
			"the reported problem and start wr again", ErrDBUnreadable, dbFile, err)
	}

	return nil
}

// overNewJobsFoldBudget says whether a fold carrying these bytes and puts would
// exceed what one write transaction is allowed to hold dirty.
func overNewJobsFoldBudget(foldBytes, foldPuts int) bool {
	return foldBytes > newJobsFoldMaxBytes || foldPuts > newJobsFoldMaxPuts
}

// newJobsWriter is the single long-lived goroutine that persists new jobs. Each
// wake folds as many currently-pending adds as the fold budget allows into ONE
// write transaction and then replies to each of their waiters individually, so
// adds that arrive while a commit is in flight cost one shared commit rather than
// one commit each (see the njMu comment on the db struct for the production
// failure this exists to prevent, and newJobsFoldMaxBytes for why the fold is
// bounded). A wake that leaves adds pending re-arms njSignal, so the next
// transaction starts at once rather than waiting for another arrival. Started by
// initDB; stopped, after a final drain, by close() via stopNewJobsWriter.
func (db *db) newJobsWriter(ctx context.Context) {
	defer close(db.njWriterDone)
	defer db.failPendingNewJobs()
	defer internal.LogPanic(ctx, "jobqueue database new jobs writer", true)

	for {
		select {
		case <-db.njStop:
			db.drainNewJobs(true)

			return
		case <-db.njSignal:
			db.drainNewJobs(false)
		}
	}
}

// enqueueNewJobs queues op for the new jobs writer and kicks it. It reports false
// if the writer has already made its final drain, so the caller is told the
// database is closed instead of waiting for a reply that can never come.
func (db *db) enqueueNewJobs(op *newJobsOp) bool {
	db.njMu.Lock()

	if db.njStopped {
		db.njMu.Unlock()

		return false
	}

	db.njPending = append(db.njPending, op)
	db.njMu.Unlock()

	db.kickNewJobsWriter()

	return true
}

// kickNewJobsWriter tells the new jobs writer that adds are pending. njSignal is
// buffered(1), so this never blocks (with or without njMu held) and coalesced
// kicks are harmless: a drain persists everything the budget allows and re-arms
// the signal for whatever is left.
func (db *db) kickNewJobsWriter() {
	select {
	case db.njSignal <- struct{}{}:
	default:
	}
}

// swapNewJobs takes ownership of as many currently-pending adds as one write
// transaction can afford and leaves the rest pending, so callers keep enqueuing
// (never blocking) while the writer persists the snapshot, and the writer's
// dirty-page memory stays bounded however deep the queue got. If it leaves
// anything pending it re-arms njSignal, so the writer starts the next transaction
// immediately instead of waiting for the next arrival; when it leaves nothing the
// signal stays unarmed, so an empty queue parks the writer rather than spinning
// it.
//
// When final is true it also latches the queue shut in the same critical section,
// so an add submitted after the last drain is rejected rather than left waiting
// forever. A final swap is bounded like any other, so its caller must keep
// swapping until it returns nothing (see drainNewJobs and failPendingNewJobs).
func (db *db) swapNewJobs(final bool) []*newJobsOp {
	db.njMu.Lock()
	defer db.njMu.Unlock()

	if final {
		db.njStopped = true
	}

	ops, remaining := splitNewJobsFold(db.njPending)
	db.njPending = remaining

	if len(remaining) > 0 {
		db.kickNewJobsWriter()
	}

	return ops
}

// drainNewJobs persists currently-pending adds, at most one fold budget's worth
// per write transaction, and replies to each waiter with its own outcome.
//
// A non-final drain does one transaction and returns, having re-armed njSignal if
// it left anything pending, so the writer gets to check njStop between
// transactions. A final drain has no later wake to rely on, so it loops until the
// queue is empty: it persists EVERYTHING pending, in as many transactions as the
// budget needs, and terminates because the first swap latched the queue shut so
// nothing new can arrive.
func (db *db) drainNewJobs(final bool) {
	for {
		ops := db.swapNewJobs(final)
		if len(ops) == 0 {
			return
		}

		applyFolded(ops, db.newJobsTx)

		if !final {
			return
		}
	}
}

// newJobsTx applies every op's bucket puts within one write transaction. If an
// op's own work fails, its index is recorded in failed (when non-nil) and the
// whole transaction is rolled back, so the caller can take that op out and retry
// the rest.
func (db *db) newJobsTx(ops []*newJobsOp, failed *int) error {
	return db.updateInTurn(newJobsWriterKind(ops), len(ops), func(tx *bolt.Tx) error {
		for i, op := range ops {
			if err := db.applyNewJobsOp(tx, op); err != nil {
				if failed != nil {
					*failed = i
				}

				return err
			}
		}

		return nil
	})
}

// applyNewJobsOp applies one add's stores within tx, turning a panic into that
// add's own error, so a single malformed job fails its add instead of taking the
// whole manager down; the transaction is rolled back either way. Neither
// db.bolt.Update nor bbolt.Batch gives this: Batch's safelyCall recovers a panic
// only to have the caller rerun the function solo with Update, where it panics
// again.
func (db *db) applyNewJobsOp(tx *bolt.Tx, op *newJobsOp) (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("%w: %v", errNewJobsPanic, p)
		}
	}()

	for _, s := range op.stores {
		if err = s.put(tx, s.bucket, s.encodes); err != nil {
			return err
		}
	}

	return nil
}

// failPendingNewJobs latches the add queue shut and fails anything still in it.
// The normal shutdown drain (drainNewJobs(true)) leaves nothing to do here; this
// is the safety net for a writer that stopped without it, so no add caller can be
// left waiting forever. It loops for the same reason that drain does: each swap
// takes only a fold budget's worth, and a caller left in the remainder would wait
// forever.
func (db *db) failPendingNewJobs() {
	for {
		ops := db.swapNewJobs(true)
		if len(ops) == 0 {
			return
		}

		for _, op := range ops {
			op.reply(errDBClosed)
		}
	}
}

// stopNewJobsWriter tells the new jobs writer to do a final drain and exit, then
// waits for it. Called once from finaliseBackup (close()), before the wg drain and
// final backup, so no queued add is lost on shutdown.
func (db *db) stopNewJobsWriter() {
	close(db.njStop)
	<-db.njWriterDone
}

// retrieveOldestCompleteJobsByRepGroup is retrieveCompleteJobsByRepGroup with the
// caller's limit pushed down: it walks the same RTK cursor, but decodes only each
// record's archivedJobFacets, and fully decodes just the oldest-started
// query.limit(group) of each group. On the production database that is the
// difference between materialising 2.15M Jobs (a 12.1GB heap excursion) and
// materialising as many as the request can actually return.
func (db *db) retrieveOldestCompleteJobsByRepGroup(repgroup string,
	query completeJobsQuery) (*completeJobsPage, error) {
	page := &completeJobsPage{
		fetched: make(map[string]int),
		counted: make(map[string]int),
	}

	err := db.bolt.View(func(tx *bolt.Tx) error {
		selected, err := db.selectOldestArchivedJobs(tx, repgroup, query, page.counted)
		if err != nil {
			return err
		}

		return db.decodeArchivedJobs(tx, selected, page)
	})

	return page, err
}

// selectOldestArchivedJobs walks repgroup's archived records, counting them per
// group in counted, and returns the keys of the oldest-started query.limit(group)
// of each group, oldest-started first overall.
func (db *db) selectOldestArchivedJobs(tx *bolt.Tx, repgroup string,
	query completeJobsQuery, counted map[string]int) ([]archivedJobCandidate, error) {
	newJobBucket := tx.Bucket(bucketJobsLive)
	completeJobBucket := tx.Bucket(bucketJobsComplete)
	cursor := tx.Bucket(bucketRTK).Cursor()
	scan := &archivedScan{
		query:     query,
		counted:   counted,
		selectors: make(map[string]*oldestArchivedJobs),
		decoder:   codec.NewDecoderBytes(nil, db.ch),
	}

	prefix := []byte(repgroup + dbDelimiter)
	for k, _ := cursor.Seek(prefix); bytes.HasPrefix(k, prefix); k, _ = cursor.Next() {
		key := bytes.TrimPrefix(k, prefix)

		encoded := completeJobBucket.Get(key)
		if len(encoded) == 0 || newJobBucket.Get(key) != nil {
			continue
		}

		if err := scan.consider(key, encoded); err != nil {
			return nil, err
		}
	}

	return mergeOldestArchivedJobs(scan.selectors), nil
}

// mergeOldestArchivedJobs flattens the per-group selections into the single
// oldest-started-first order retrieveCompleteJobsByRepGroup's caller sorts a
// RepGroup's whole history into.
func mergeOldestArchivedJobs(selectors map[string]*oldestArchivedJobs) []archivedJobCandidate {
	var merged []archivedJobCandidate

	for _, selector := range selectors {
		merged = append(merged, selector.oldest()...)
	}

	// NOTE: this cross-group sort is presentation only, and is NOT a protected
	// guarantee: each selector's output is already oldest-first, and limitJobs
	// re-groups the page by the same key the selectors are keyed on, so removing
	// the sort changes no answer. It is here so that a page reads like the
	// unbounded fetch it stands in for (which sorts the same way), and so that a
	// future caller of this that does not re-group is not silently handed a
	// map-ordered list.
	sort.SliceStable(merged, func(i, j int) bool {
		return startedBefore(merged[i].start, merged[i].end, merged[j].start, merged[j].end)
	})

	return merged
}

// decodeArchivedJobs fully decodes the selected candidates into page.jobs,
// recording how many of them fell in each group.
func (db *db) decodeArchivedJobs(tx *bolt.Tx, selected []archivedJobCandidate, page *completeJobsPage) error {
	newJobBucket := tx.Bucket(bucketJobsLive)
	completeJobBucket := tx.Bucket(bucketJobsComplete)
	page.jobs = make([]*Job, 0, len(selected))

	for i := range selected {
		job, err := db.decodeArchivedJob(completeJobBucket, newJobBucket, selected[i].key)
		if err != nil {
			return err
		}

		if job == nil {
			// unreachable: selectOldestArchivedJobs applied decodeArchivedJob's two
			// guards (a non-empty complete record, and no live record under the same
			// key) to this very key, in this very bolt.View - and a View is a
			// consistent snapshot, so no writer can have changed either bucket since.
			// The count is undone rather than merely skipped so that this cannot be
			// silently WRONG if that ever stops holding: a candidate that yields no
			// job must leave counted as well as fetched, or the difference between
			// them would add a phantom to its group's Similar.
			page.counted[selected[i].group]--

			continue
		}

		page.jobs = append(page.jobs, job)
		page.fetched[selected[i].group]++
	}

	return nil
}

// newJobStores returns the bucket stores for the data prepareNewJobs produced,
// in the order they get written.
func (db *db) newJobStores(encodedJobs, rgLookups, depGroupsSeen, rdgLookups, rgs sobsd) []newJobStore {
	stores := []newJobStore{{bucketRTK, rgLookups, db.putLookups}}

	for _, s := range []newJobStore{
		{bucketRGs, rgs, db.putLookups},
		{bucketDepGroups, depGroupsSeen, db.putLookups},
		{bucketRDTK, rdgLookups, db.putLookups},
	} {
		if len(s.encodes) > 0 {
			stores = append(stores, s)
		}
	}

	return append(stores, newJobStore{bucketJobsLive, encodedJobs, db.putNewLiveJobs})
}

// storeNewJobDataChunked stores each bucket's data in storeBatched-sized write
// transactions, for an add too big to put in one. Each transaction takes a write
// turn (see writeTurns), and a panic in one fails only this add, though, as for
// any error in a chunk, the chunks before it stay committed. When these went
// through bolt.Batch such a panic was rerun solo with Update and so reached
// storeNewJobStores' LogPanic, exiting the manager.
func (db *db) storeNewJobDataChunked(stores []newJobStore) error {
	for _, s := range stores {
		storer := func(bucket []byte, chunk sobsd) error {
			op := &newJobsOp{stores: []newJobStore{{bucket, chunk, s.put}}}

			return db.updateInTurn(writerChunkedAdd, len(chunk), func(tx *bolt.Tx) error {
				return db.applyNewJobsOp(tx, op)
			})
		}

		if err := db.storeBatched(s.bucket, s.encodes, storer); err != nil {
			return err
		}
	}

	return nil
}

// storesNeedChunking says whether any of the stores holds enough data that
// storeBatched would split it over more than one write transaction.
func storesNeedChunking(stores []newJobStore) bool {
	for _, s := range stores {
		if !fitsOneBatch(len(s.encodes)) {
			return true
		}
	}

	return false
}

// fitsOneBatch says whether num items are few enough for storeBatched to store
// them in a single storer call.
func fitsOneBatch(num int) bool {
	return num < batchSizeFor(num)
}

// dbUpgradeReporter reports a one-off database upgrade (the index rebuilds
// initDB does the first time it opens a database an older wr wrote) to both the
// status sidecar `wr manager start` polls and the manager log.
//
// Its milestones - the upgrade starting, each phase starting and completing, and
// the upgrade finishing - are logged at warn, not info, because the log handler
// the manager hands the server is warn-filtered unless --debug is given
// (cmd.setupManagerLogging), and the upgrade runs before the manager serves
// anything: with nothing in the log, a rebuild that takes minutes on a large
// database is indistinguishable from a hang (.docs/bugfixes/260825-3.md item 2).
// That is the same reason prior-state recovery's milestones are warns - see
// recoverPriorJobsAndNote.
//
// Per-entry progress stays at info, ie. --debug only, because a real rebuild
// processes millions of entries and this log has to stay readable (53c323f).
// Alongside it, at most one "still running" line per dbUpgradeLogInterval is
// logged at warn, so that a phase long enough to worry an operator visibly moves
// while the default log stays proportional to the phase's duration rather than
// to how many entries it processed.
type dbUpgradeReporter struct {
	dbFile string
	info   func(string, ...any)
	warn   func(string, ...any)
	// now supplies the time the "still running" rate limit measures, and nothing
	// else (the sidecar's own pacing keeps its own clock). It is time.Now in
	// production, and a test seam only so the rate limit can be pinned exactly,
	// without depending on how long a loaded host takes to run a rebuild.
	now            func() time.Time
	startedAt      time.Time
	lastWrite      time.Time
	lastLog        time.Time
	started        bool
	phaseActive    bool
	phaseStartedAt time.Time
	phaseState     string
	phaseDetail    string
	phaseProcessed int
	phaseTotal     int
}

func newDBUpgradeReporter(ctx context.Context, dbFile string) *dbUpgradeReporter {
	warn := func(msg string, args ...any) {
		clog.Warn(ctx, msg, args...)
	}
	info := func(msg string, args ...any) {
		clog.Info(ctx, msg, args...)
	}

	if err := internal.RemoveDBUpgradeStatus(dbFile); err != nil {
		warn("failed to remove stale database upgrade status", "path", internal.DBUpgradeStatusPath(dbFile), "err", err)
	}

	return &dbUpgradeReporter{
		dbFile:    dbFile,
		info:      info,
		warn:      warn,
		now:       time.Now,
		startedAt: time.Now(),
	}
}

func (r *dbUpgradeReporter) active() bool {
	return r != nil && r.started
}

func (r *dbUpgradeReporter) startPhase(state, detail string) {
	if r == nil {
		return
	}

	if !r.started {
		r.started = true
		r.warn("database upgrade started", "db", r.dbFile)
	}

	r.phaseActive = true
	r.phaseStartedAt = time.Now()
	r.phaseState = state
	r.phaseDetail = detail
	r.phaseProcessed = 0
	r.phaseTotal = 0
	// the phase's own start line is the first thing an operator sees of it, so
	// the rate limit's interval runs from here: a phase shorter than one interval
	// says nothing more.
	r.lastLog = r.now()

	r.writeStatus(state, detail, 0)
	r.warn("database upgrade step started", "state", state, "detail", detail, "processed", 0)
}

func (r *dbUpgradeReporter) progress(state, detail string, processed int) {
	if !r.progressDue(processed) {
		return
	}

	r.writeProgress(state, detail, processed)
}

func (r *dbUpgradeReporter) writeProgress(state, detail string, processed int) {
	if r == nil {
		return
	}

	r.phaseDetail = detail
	r.phaseProcessed = processed

	r.writeStatus(state, detail, processed)
	r.logProgress(state, detail, processed)
}

// logProgress logs every progress point at info, which only --debug records, and
// additionally reports at warn, at most once per dbUpgradeLogInterval, that the
// phase is still running and how far it has got. The warn line is what a default
// `wr manager start` shows, and it carries its own message so that a default-level
// log makes plain it is a sample taken every dbUpgradeLogInterval and not one
// line per progress point (the same reason recovery's heartbeat has its own
// message - see startRecoveryHeartbeat).
func (r *dbUpgradeReporter) logProgress(state, detail string, processed int) {
	r.info("database upgrade progress", "state", state, "detail", detail, "processed", processed)

	now := r.now()
	if now.Sub(r.lastLog) < dbUpgradeLogInterval {
		return
	}

	r.lastLog = now

	r.warn("database upgrade step still running", "state", state, "detail", detail, "processed", processed,
		"took", time.Since(r.phaseStartedAt))
}

func (r *dbUpgradeReporter) progressDue(processed int) bool {
	return r != nil && r.started &&
		(processed%dbUpgradeProgressEntries == 0 || time.Since(r.lastWrite) >= dbUpgradeProgressInterval)
}

func (r *dbUpgradeReporter) completePhase(state, detail string, processed int) {
	if r == nil || !r.phaseActive {
		return
	}

	if state == "" {
		state = r.phaseState
	}

	if detail == "" {
		detail = r.phaseDetail
	}

	r.phaseActive = false
	r.phaseState = state
	r.phaseDetail = detail
	r.phaseProcessed = processed

	r.writeStatus(state, detail, processed)
	r.warn("database upgrade step complete", "state", state, "detail", detail,
		"processed", processed, "took", time.Since(r.phaseStartedAt))
}

func (r *dbUpgradeReporter) writeStatus(state, detail string, processed int) {
	status := internal.DBUpgradeStatus{
		State:     state,
		Detail:    detail,
		Processed: processed,
		Total:     r.phaseTotal,
		StartedAt: r.startedAt,
	}

	if err := internal.WriteDBUpgradeStatus(r.dbFile, status); err != nil {
		r.warn("failed to write database upgrade status", "path", internal.DBUpgradeStatusPath(r.dbFile), "err", err)
	}

	r.lastWrite = time.Now()
}

func (r *dbUpgradeReporter) finish(upgradeErr error) {
	if !r.active() {
		return
	}

	if upgradeErr != nil {
		r.warn("database upgrade failed", "db", r.dbFile, "state", r.phaseState, "err", upgradeErr,
			"took", time.Since(r.startedAt))
	} else {
		r.completePhase(r.phaseState, r.phaseDetail, r.phaseProcessed)
		r.warn("database upgrade complete", "db", r.dbFile, "took", time.Since(r.startedAt))
	}

	if err := internal.RemoveDBUpgradeStatus(r.dbFile); err != nil {
		r.warn("failed to remove database upgrade status", "path", internal.DBUpgradeStatusPath(r.dbFile), "err", err)
	}
}

func rebuildDepGroupEntries(depGroupBucket, lookupBucket *bolt.Bucket, progress *dbUpgradeReporter) (int, error) {
	processed := 0
	err := lookupBucket.ForEach(func(k, _ []byte) error {
		processed++
		if progress.progressDue(processed) {
			progress.progress(internal.DBUpgradeDepGroupIndexState,
				fmt.Sprintf("rebuilding database dependency-group index (%d entries processed)", processed),
				processed)
		}

		return putDepGroupFromLookupKey(depGroupBucket, k)
	})

	return processed, err
}

func putDepGroupFromLookupKey(depGroupBucket *bolt.Bucket, lookupKey []byte) error {
	idx := bytes.Index(lookupKey, []byte(dbDelimiter))
	if idx <= 0 {
		return nil
	}

	return depGroupBucket.Put(lookupKey[:idx], nil)
}

// CompactStats reports what CompactDBFileStats did.
type CompactStats struct {
	// BeforeSize and AfterSize are the database file's size in bytes before
	// and after compaction.
	BeforeSize int64
	AfterSize  int64

	// OutputStripped is true if this compaction removed the output that older
	// wr versions stored with successfully completed jobs (see
	// dbSchemaVersionNoCompleteStd). It happens once per database.
	OutputStripped bool

	// JobsStripped is how many completed jobs had output removed.
	JobsStripped int

	// JobsUnreadable is how many completed jobs' records could not be decoded
	// while stripping output, and so were copied unchanged. UnreadableKeys
	// holds the keys of the first few of them.
	JobsUnreadable int
	UnreadableKeys []string
}

// CompactDBFile compacts the BoltDB at dbFile as CompactDBFileStats does, and
// returns the file size (bytes) before and after. On error it returns the size
// before if it got that far, and the size after only if the compacted copy was
// made but could not replace the original.
func CompactDBFile(dbFile string) (beforeSize, afterSize int64, err error) {
	stats, err := CompactDBFileStats(dbFile)

	return stats.BeforeSize, stats.AfterSize, err
}

// compactToTempFile compacts the BoltDB at dbFile into a fresh temporary file
// in the SAME directory (so compactBoltDBFile's later os.Rename onto dbFile is
// an atomic same-filesystem rename), returning the temp file's path and filling
// in stats.
// On error it returns the temp path (if one was created) so the caller can
// remove it, leaving the original database untouched.
func compactToTempFile(dbFile string, stats *CompactStats) (tmpPath string, err error) {
	tmp, err := os.CreateTemp(filepath.Dir(dbFile), filepath.Base(dbFile)+".compact-*")
	if err != nil {
		return "", err
	}

	tmpPath = tmp.Name()
	if cerr := tmp.Close(); cerr != nil {
		return tmpPath, cerr
	}

	if err = compactBoltInto(tmpPath, dbFile, stats); err != nil {
		return tmpPath, err
	}

	afterInfo, err := os.Stat(tmpPath)
	if err != nil {
		return tmpPath, err
	}

	stats.AfterSize = afterInfo.Size()

	return tmpPath, nil
}

// compactBoltInto opens srcPath (map freelist) and the empty dstPath and copies a
// compacted image of the source into the destination with compactBolt, closing
// both handles before returning.
func compactBoltInto(dstPath, srcPath string, stats *CompactStats) (err error) {
	// a bounded timeout so, if the up-check was fooled and a manager still holds
	// the source file lock, this errors cleanly instead of blocking forever (the
	// dst is a fresh temp file, but it uses the same options for consistency).
	//
	// Compacting reads every page of the source, so it is prefetched as the
	// manager's own opens are.
	src, err := openBoltPrefetched(context.Background(), srcPath, func() (*bolt.DB, error) {
		return bolt.Open(srcPath, dbFilePermission,
			&bolt.Options{FreelistType: bolt.FreelistMapType, Timeout: offlineDBOpenTimeout})
	})
	if err != nil {
		return err
	}

	defer func() {
		if cerr := src.Close(); cerr != nil && err == nil {
			err = cerr
		}
	}()

	dst, err := bolt.Open(dstPath, dbFilePermission,
		&bolt.Options{FreelistType: bolt.FreelistMapType, Timeout: offlineDBOpenTimeout})
	if err != nil {
		return err
	}

	defer func() {
		if cerr := dst.Close(); cerr != nil && err == nil {
			err = cerr
		}
	}()

	return compactBolt(dst, src, stats)
}

// compactBolt copies a compacted image of src into the empty dst, stamped with
// currentDBSchemaVersion: verbatim with bolt.Compact if src is at
// dbSchemaVersionNoCompleteStd or later, else with compactStrippingStd,
// recording the stripping in stats.
func compactBolt(dst, src *bolt.DB, stats *CompactStats) error {
	version, err := dbFileSchemaVersion(src)
	if err != nil {
		return err
	}

	if version >= dbSchemaVersionNoCompleteStd {
		if err = bolt.Compact(dst, src, compactTxMaxSize); err != nil {
			return err
		}

		return dst.Update(func(tx *bolt.Tx) error {
			return putDBSchemaVersion(tx, currentDBSchemaVersion)
		})
	}

	result, err := compactStrippingStd(dst, src, compactTxMaxSize)
	if err != nil {
		return err
	}

	stats.OutputStripped = true
	stats.JobsStripped = result.stripped
	stats.JobsUnreadable = result.unreadable
	stats.UnreadableKeys = result.unreadableKeys

	return nil
}

// openManagerBolt opens one of the manager's BoltDB files, bounding the wait for
// its file lock at managerDBOpenTimeout so a second manager fails with
// ErrDBLocked instead of blocking forever and then acquiring the database the
// instant the winner exits (spec E7). On NFS, or when bbolt must rebuild the
// freelist, it reads the whole file into the page cache as it opens it (see
// openBoltPrefetched).
//
// It maps the file with managerInitialMmapSize's headroom, so the database can
// grow for a long time before bbolt has to remap it. A remap waits for every
// open read transaction while holding the write lock and blocking new reads, so
// a remap during a backup copy (one read transaction for the whole multi-GB
// copy) would stall every database read and write until the copy finished. If
// the process may not map that much address space (eg. under ulimit -v), it
// falls back to bbolt's default mapping.
//
// Commits do not write the freelist (NoFreelistSync). Otherwise every commit,
// however small, writes the id of every free page and has the map freelist
// build and sort a slice of them all to do it: with 585k free pages that was
// 80-100ms and 12MB of garbage per commit, where it is now about 1ms. The cost
// moves to the open after a crash, where bbolt rebuilds the freelist by walking
// the database (reads that the prefetch makes cheap on NFS); a clean close
// writes the freelist once (see syncFreelist), so the next open just reads it.
func openManagerBolt(ctx context.Context, path string) (*bolt.DB, error) {
	return openBoltPrefetched(ctx, path, func() (*bolt.DB, error) { return openBoltWithHeadroom(path) })
}

// openBoltWithHeadroom opens the bbolt file at path with openManagerBolt's
// options, mapped with managerInitialMmapSize's headroom for the file's size,
// or with bbolt's default mapping if the process may not map that much.
func openBoltWithHeadroom(path string) (*bolt.DB, error) {
	var fileSize int64
	if info, err := os.Stat(path); err == nil { //nolint:gosec // G703: path is one of the manager's own db files
		fileSize = info.Size()
	}

	opts := bolt.Options{
		FreelistType:    bolt.FreelistMapType,
		NoFreelistSync:  true,
		Timeout:         managerDBOpenTimeout,
		InitialMmapSize: managerInitialMmapSize(fileSize),
	}

	bdb, err := bolt.Open(path, dbFilePermission, &opts)
	if err == nil || opts.InitialMmapSize == 0 || !errors.Is(err, syscall.ENOMEM) {
		return bdb, err
	}

	opts.InitialMmapSize = 0

	return bolt.Open(path, dbFilePermission, &opts)
}

// managerInitialMmapSize returns the InitialMmapSize to open a manager database
// of fileSize bytes with: the file's size plus the larger of that size again
// and managerMmapMinHeadroom, capped at the larger of the file's size and
// managerMmapMaxSize. The mapping is shared, read-only and file-backed, so it
// costs virtual address space and page tables only for pages actually read, not
// RAM or overcommit (vm.overcommit_memory=2) commit charge; it does count
// against RLIMIT_AS. It returns 0 (bbolt's default) on 32-bit platforms, whose
// maximum mapping is too small for headroom.
func managerInitialMmapSize(fileSize int64) int {
	if math.MaxInt < managerMmapMaxSize {
		return 0
	}

	size := fileSize + max(fileSize, managerMmapMinHeadroom)

	return int(min(size, max(fileSize, managerMmapMaxSize)))
}

// putLimitGroup stores a non-negative limit for a group.
func putLimitGroup(b *bolt.Bucket, key []byte, limit int64) error {
	v := make([]byte, limitGroupBytes)
	binary.BigEndian.PutUint64(v, uint64(limit)) //nolint:gosec // limit is >= 0 here, so fits in a uint64

	return b.Put(key, v)
}

// retrieveLimitGroup gets a value for a particular group from the db that was
// stored with storeLimitGroups(). If the group wasn't stored, returns an
// invalid limiter.GroupData (mode = 0).
func (db *db) retrieveLimitGroup(ctx context.Context, group string) *limiter.GroupData {
	if _, gd := limiter.NameToGroupData(group); gd.IsValid() && !gd.IsCount() {
		return gd
	}

	v := db.retrieve(ctx, bucketLGs, group)
	if v == nil {
		return limiter.NewCountGroupData(-1)
	}

	return limiter.NewCountGroupData(int64(binary.BigEndian.Uint64(v))) //nolint:gosec
}

// storeNewJobs stores jobs in the live bucket, where they will only be used for
// disaster recovery. It also stores a lookup from the Job.RepGroup to the Job's
// key, and since this is independent, and we call this prior to checking for
// dups, we allow the same job to be looked up by multiple RepGroups. Likewise,
// we store a lookup for the Job.DepGroups and .Dependencies.DepGroups().
//
// If ignoreAdded is true, jobs that have already completed will be ignored and
// counted in the returned alreadyAdded, attributed to whether they had
// previously completed under their own RepGroup. Callers should filter jobs
// known to be in the live queue before calling; live DB rows that did not reach
// the queue are then recovered through the normal queue add path.
//
// While storing it also checks if any previously stored jobs depend on a dep
// group that an input job is a member of. If not, jobsToQueue return value will
// be identical to the input job slice (minus any jobs ignored due to being
// complete). Otherwise, if the affected job was Archive()d (and not currently
// being re-run), then it will be returned in jobsToQueue alongside those same
// input jobs. If the affected job was in the live bucket (currently queued), it
// will be returned in the jobsToUpdate slice: you should use queue methods to
// update the job in the queue.
//
// An add that fails normally stores nothing, since everything goes in one write
// transaction. Only an add with enough data to need chunking (see
// storeNewJobData) can leave part of it stored, which is harmless: those jobs
// do not enter the in-memory queue, the user gets an error and adds them again,
// and a lookup pointing at a job that was not stored is silently skipped on
// retrieval.
//
// Finally, it triggers a background database backup.
func (db *db) storeNewJobs(ctx context.Context, jobs []*Job, ignoreAdded bool) (
	jobsToQueue, jobsToUpdate []*Job, alreadyAdded DuplicateBreakdown, err error,
) {
	stored, err := db.storeNewJobsGuarded(ctx, jobs, ignoreAdded, nil)

	return stored.jobsToQueue, stored.dependents.jobs, stored.alreadyAdded, err
}

// storeNewJobData stores the job and lookup data prepared by prepareNewJobs.
// rgLookups and encodedJobs are always stored; the other lookups only if
// non-empty.
//
// It stores them all in ONE write transaction, unless there is enough data that
// storeBatched would chunk it. Bolt write transactions serialise on a single
// mutex, so storing the buckets concurrently overlapped no work; it only cost a
// commit per bucket, and every commit rewrites the freelist page and fsyncs
// twice. One transaction also means a failure stores nothing, instead of
// leaving some buckets written and others not.
//
// The sorting happens here, OUTSIDE any transaction, and the stores are then
// handed to the single coalescing newJobsWriter, which folds them in with as many
// other pending adds as one transaction's budget allows into ONE db.Update and
// replies here with this add's own outcome. That is what makes concurrent adds
// share a commit instead of queueing one transaction each on bolt's single write
// lock; see the njMu comment on the db struct. This call blocks until this add is
// persisted, exactly as the previous db.bolt.Batch did.
//
// Folding does not widen the read-then-write window that prepareNewJobs' own
// dependency resolution reads in (two adds that are each other's resolution input
// can each see the other's jobs as not yet stored). That window is this caller's
// wait for its own commit, and it gets SHORTER: under bbolt.Batch an add's
// transaction queued behind every other add's transaction on the one write lock
// (production measured that queue 573 deep), whereas here it waits for at most the
// commit already in flight.
func (db *db) storeNewJobData(ctx context.Context, encodedJobs, rgLookups,
	depGroupsSeen, rdgLookups, rgs sobsd) error {
	return db.storeNewJobStores(ctx, db.newJobStores(encodedJobs, rgLookups, depGroupsSeen, rdgLookups, rgs))
}

//nolint:gocognit,gocyclo,cyclop,funlen,lll,nestif // Legacy persistence path coordinates several lookup buckets.
func (db *db) prepareNewJobs(jobs []*Job, ignoreAdded bool) (encodedJobs, rgLookups, depGroupsSeen, rdgLookups, rgs sobsd, jobsToQueue []*Job, jobsToUpdate []*Job, alreadyAdded DuplicateBreakdown, err error) {
	// turn the jobs in to sobsd and sort by their keys, likewise for the
	// lookups
	repGroups := make(map[string]bool)
	depGroups := make(map[string]bool)
	newJobKeys := make(map[string]bool)

	var (
		keptJobs   []*Job
		dupCounter duplicateCounter
	)

	for _, job := range jobs {
		keyStr := job.Key()

		if ignoreAdded {
			var (
				complete  bool
				elsewhere *completedElsewhere
			)

			complete, elsewhere, err = db.checkIfCompleteUnderRepGroup(job, keyStr)
			if err != nil {
				return encodedJobs, rgLookups, depGroupsSeen, rdgLookups, rgs,
					jobsToQueue, jobsToUpdate, alreadyAdded, err
			}

			if complete {
				dupCounter.count(elsewhere)

				continue
			}

			keptJobs = append(keptJobs, job)
		}

		newJobKeys[keyStr] = true
		key := []byte(keyStr)

		job.RLock()
		rgLookups = append(rgLookups, [2][]byte{db.generateLookupKey(job.RepGroup, key), nil})
		repGroups[job.RepGroup] = true

		for _, depGroup := range job.DepGroups {
			if depGroup != "" {
				depGroups[depGroup] = true
			}
		}

		for _, depGroup := range job.Dependencies.DepGroups() {
			rdgLookups = append(rdgLookups, [2][]byte{db.generateLookupKey(depGroup, key), nil})
		}

		job.RUnlock()

		var encoded []byte

		job.RLock()
		encoded, err = db.encode(job)
		job.RUnlock()

		if err != nil {
			return encodedJobs, rgLookups, depGroupsSeen, rdgLookups, rgs,
				jobsToQueue, jobsToUpdate, alreadyAdded, err
		}

		encodedJobs = append(encodedJobs, [2][]byte{key, encoded})
	}

	alreadyAdded = dupCounter.duplicates()

	if len(encodedJobs) > 0 {
		if !ignoreAdded {
			keptJobs = jobs
		}

		// first determine if any of these new jobs are the parent of previously
		// stored jobs
		if len(depGroups) > 0 {
			jobsToQueue, jobsToUpdate, err = db.retrieveDependentJobs(depGroups, newJobKeys)

			// arrange to have resurrected complete jobs stored in the live
			// bucket again
			for _, job := range jobsToQueue {
				key := []byte(job.Key())

				var encoded []byte

				job.RLock()
				encoded, err = db.encode(job)
				job.RUnlock()

				if err != nil {
					return encodedJobs, rgLookups, depGroupsSeen, rdgLookups, rgs,
						jobsToQueue, jobsToUpdate, alreadyAdded, err
				}

				encodedJobs = append(encodedJobs, [2][]byte{key, encoded})
			}
		}

		// jobsToQueue now holds any resurrected archived dependents, to which we
		// add the input jobs we actually stored. It must be keptJobs and not
		// jobs: an input job ruled out for being complete was never encoded,
		// so queueing it would run it while it is absent from the live bucket.
		jobsToQueue = append(jobsToQueue, keptJobs...)

		for rg := range repGroups {
			rgs = append(rgs, [2][]byte{[]byte(rg), nil})
		}

		for depGroup := range depGroups {
			depGroupsSeen = append(depGroupsSeen, [2][]byte{[]byte(depGroup), nil})
		}
	}

	return encodedJobs, rgLookups, depGroupsSeen, rdgLookups, rgs, jobsToQueue, jobsToUpdate, alreadyAdded, err
}

// generateLookupKey creates a lookup key understood by the retrieval methods,
// concatenating prefix with a delimiter and the job key.
func (db *db) generateLookupKey(prefix string, jobKey []byte) []byte {
	key := make([]byte, 0, len(prefix)+len(dbDelimiter)+len(jobKey))
	key = append(key, prefix...)
	key = append(key, dbDelimiter...)

	return append(key, jobKey...)
}

// checkIfLive tells you if a job with the given key is currently in the live
// bucket.
func (db *db) checkIfLive(key string) (bool, error) {
	var isLive bool

	err := db.bolt.View(func(tx *bolt.Tx) error {
		isLive = checkIfLiveTx(tx, key)

		return nil
	})

	return isLive, err
}

// checkIfLiveTx is checkIfLive using the given read transaction.
func checkIfLiveTx(tx *bolt.Tx, key string) bool {
	return tx.Bucket(bucketJobsLive).Get([]byte(key)) != nil
}

// completedElsewhere describes the archived record of a job that last completed
// under a RepGroup other than the one it is now being added with.
type completedElsewhere struct {
	repGroup string
	endTime  time.Time
}

// checkIfCompleteUnderRepGroup is checkIfComplete for the given job's key, that
// additionally tells you which other RepGroup the key completed under, if the
// repgroup->key index does not already link that key to the job's own RepGroup.
// A nil elsewhere therefore means the job completed under the RepGroup it is now
// being added with.
//
// It costs one index Get in the same read transaction, and only reads the
// archived record when that Get showed the key belongs to some other RepGroup -
// so a re-add under the same identifier decodes nothing at all.
//
// A record with no index entry of its own (an old or hand-built database) is
// still reported as the same RepGroup when the record itself says so, since
// naming the identifier the caller just typed would tell them nothing.
func (db *db) checkIfCompleteUnderRepGroup(job *Job, key string) (bool, *completedElsewhere, error) {
	job.RLock()
	repGroup := job.RepGroup
	job.RUnlock()

	var (
		complete  bool
		elsewhere *completedElsewhere
	)

	err := db.bolt.View(func(tx *bolt.Tx) error {
		var errt error

		complete, elsewhere, errt = db.checkIfCompleteUnderRepGroupTx(tx, []byte(key), repGroup)

		return errt
	})

	return complete, elsewhere, err
}

// checkIfCompleteUnderRepGroupTx does checkIfCompleteUnderRepGroup's reads
// inside its read transaction.
func (db *db) checkIfCompleteUnderRepGroupTx(tx *bolt.Tx, key []byte, repGroup string) (
	bool, *completedElsewhere, error,
) {
	encoded := tx.Bucket(bucketJobsComplete).Get(key)
	if encoded == nil {
		return false, nil, nil
	}

	if tx.Bucket(bucketRTK).Get(db.generateLookupKey(repGroup, key)) != nil {
		return true, nil, nil
	}

	archived, err := db.decodeJob(encoded)
	if err != nil {
		return true, nil, err
	}

	if archived.RepGroup == repGroup {
		return true, nil, nil
	}

	return true, &completedElsewhere{repGroup: archived.RepGroup, endTime: archived.EndTime}, nil
}

// duplicateCounter accumulates the attribution of an Add's already-complete
// input jobs, so they can be reported as a DuplicateBreakdown.
type duplicateCounter struct {
	complete       int
	sameRepGroup   int
	otherRepGroups map[string]*DuplicateRepGroup
}

// count records one input job that had already completed. A nil elsewhere means
// it had completed under the RepGroup it was being added with; otherwise
// elsewhere describes the RepGroup it had actually completed under.
func (d *duplicateCounter) count(elsewhere *completedElsewhere) {
	d.complete++

	if elsewhere == nil {
		d.sameRepGroup++

		return
	}

	if d.otherRepGroups == nil {
		d.otherRepGroups = make(map[string]*DuplicateRepGroup)
	}

	group, exists := d.otherRepGroups[elsewhere.repGroup]
	if !exists {
		group = &DuplicateRepGroup{RepGroup: elsewhere.repGroup}
		d.otherRepGroups[elsewhere.repGroup] = group
	}

	group.Count++

	if elsewhere.endTime.After(group.LastCompleted) {
		group.LastCompleted = elsewhere.endTime
	}
}

// duplicates returns what was counted, with the other RepGroups ordered biggest
// count first and then by RepGroup, so that what an operator is told is
// deterministic.
func (d *duplicateCounter) duplicates() DuplicateBreakdown {
	dups := DuplicateBreakdown{Complete: d.complete, CompleteSameRepGroup: d.sameRepGroup}

	for _, group := range d.otherRepGroups {
		dups.OtherRepGroups = append(dups.OtherRepGroups, *group)
	}

	slices.SortFunc(dups.OtherRepGroups, func(a, b DuplicateRepGroup) int {
		if byCount := cmp.Compare(b.Count, a.Count); byCount != 0 {
			return byCount
		}

		return cmp.Compare(a.RepGroup, b.RepGroup)
	})

	return dups
}

// checkIfComplete tells you if a job with the given key is currently in the
// complete bucket.
func (db *db) checkIfComplete(key string) (bool, error) {
	var isComplete bool

	err := db.bolt.View(func(tx *bolt.Tx) error {
		completeJobBucket := tx.Bucket(bucketJobsComplete)
		isComplete = completeJobBucket.Get([]byte(key)) != nil

		return nil
	})

	return isComplete, err
}

// archiveJob deletes a job from the live bucket, and adds a new version of it
// (with different properties) to the complete bucket.
//
// Also does what updateJobAfterExit does, except for the storage of any new
// stdout/err.
//
// The key you supply must be the key of the job you supply, or bad things will
// happen - no checking is done! The db is marked dirty afterwards, so the
// backup ticker will back it up (this path takes no db lock).
//
// The job is encoded here, OUTSIDE any transaction, and then handed to the single
// coalescing archiveWriter, which folds it in with every other archive pending at
// that moment into ONE db.Update and replies here with this archive's own outcome.
// That keeps the per-job CPU (encoding) off the one bolt write lock and makes a
// deep archive queue cost one commit rather than one commit per job; see the arMu
// comment on the db struct. This call blocks until its own archive is persisted,
// exactly as the previous db.bolt.Batch did.
func (db *db) archiveJob(key string, job *Job) error {
	_, err := db.archiveCompletion(key, job)

	return err
}

// putJobStats records a completed job's learned-requirement samples (see
// jobStatSamples) in their per-ReqGroup stat buckets, through stats.
func putJobStats(tx *bolt.Tx, stats *reqStatCache, job *Job) error {
	return putStatSamples(tx, stats, jobStatSamples(job))
}

// updateRGEndTime records job.EndTime as its RepGroup's end time, unless a later
// end time is already stored.
func updateRGEndTime(b *bolt.Bucket, job *Job) error {
	rgKey := []byte(job.RepGroup)
	newUnix := job.EndTime.Unix()
	existing := b.Get(rgKey)

	//nolint:gosec // stored value is a non-negative unix time written by us
	if len(existing) == rgEndTimeBytes && int64(binary.BigEndian.Uint64(existing)) >= newUnix {
		return nil
	}

	val := make([]byte, rgEndTimeBytes)
	binary.BigEndian.PutUint64(val, uint64(newUnix)) //nolint:gosec // unix time is non-negative

	return b.Put(rgKey, val)
}

// deleteLiveJobs remove multiple jobs from the live bucket.
func (db *db) deleteLiveJobs(ctx context.Context, keys []string) error {
	err := db.batchWrite(len(keys), func(tx *bolt.Tx) error {
		for _, key := range keys {
			errd := deleteLiveRecord(tx, []byte(key))
			if errd != nil {
				return errd
			}
		}

		return nil
	})
	if err != nil {
		return err
	}

	db.backupDirty.Store(true)
	// *** we're not removing the lookup entries from the bucket*TK buckets, or
	// their reverse entries, because the lookup buckets are historical.

	return nil
}

// recoverIncompleteJobs returns all jobs in the live bucket, for use when
// restarting the server, allowing you start working on any jobs that were
// stored with storeNewJobs() but not yet archived with archiveJob().
//
// Note that you will get back the job as it was in its last recorded state:
// its live record, overlaid with its run-state record if that matches it. The
// state is recorded when a job is reserved, starts to run, exits, and when it
// is kicked. Run-state records that are not applied (stale, orphaned or
// undecodable) are then deleted, unless the database is read-only. A failed
// delete does not fail recovery: it leaves the records, which every reader
// re-checks and the next recovery retries, and goes in the returned dropErr.
func (db *db) recoverIncompleteJobs() ([]*Job, runStateRecovery, error) {
	var (
		jobs []*Job
		rsr  runStateRecovery
		drop []string
	)

	err := db.bolt.View(func(tx *bolt.Tx) error {
		var errr error

		jobs, drop, errr = db.readLiveJobsTx(tx, &rsr)

		return errr
	})
	if err != nil || len(drop) == 0 || db.bolt.IsReadOnly() {
		return jobs, rsr, err
	}

	if recoverRunStateDropHook != nil {
		recoverRunStateDropHook()
	}

	rsr.dropped, rsr.dropErr = db.dropRunStates(drop)
	if rsr.dropErr != nil {
		rsr.dropped = 0
	}

	return jobs, rsr, nil
}

// retrieveCompleteJobsByKeys gets jobs with the given keys from the completed
// jobs bucket (ie. those that have gone through the queue and been Remove()d).
func (db *db) retrieveCompleteJobsByKeys(keys []string) ([]*Job, error) {
	var jobs []*Job

	err := db.bolt.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketJobsComplete)
		for _, key := range keys {
			encoded := b.Get([]byte(key))
			if encoded != nil {
				job, err := db.decodeJob(encoded)
				if err == nil {
					jobs = append(jobs, job)
				}
			}
		}

		return nil
	})

	return jobs, err
}

// retrieveRepGroups gets the rep groups of all jobs that have ever been added.
func (db *db) retrieveRepGroups() ([]string, error) {
	var rgs []string

	err := db.bolt.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketRGs)

		return b.ForEach(func(k, _ []byte) error {
			rgs = append(rgs, string(k))

			return nil
		})
	})

	return rgs, err
}

// repGroupHasHistory says if repGroup has any archived (complete) job, ie. if it
// has completion history in the database.
//
// archiveJobTx always records a RepGroup's end time (updateRGEndTime), so this is
// a single O(log n) B+tree Get: it answers "did anything in this RepGroup ever
// complete?" without the unbounded cursor scan and codec decode of every one of
// those jobs that actually fetching them costs (see
// repGroupOptions.IncludeComplete).
func (db *db) repGroupHasHistory(repGroup string) bool {
	has := false

	if err := db.bolt.View(func(tx *bolt.Tx) error {
		has = len(tx.Bucket(bucketRGEndTime).Get([]byte(repGroup))) == rgEndTimeBytes

		return nil
	}); err != nil {
		return false
	}

	return has
}

// retrieveLastCompletionTimeByRepGroup gets the latest archived completion
// time for each supplied RepGroup as UTC instants.
func (db *db) retrieveLastCompletionTimeByRepGroup(repGroups []string) (map[string]time.Time, error) {
	completionTimes := make(map[string]time.Time)

	err := db.bolt.View(func(tx *bolt.Tx) error {
		bucket := tx.Bucket(bucketRGEndTime)

		for _, repGroup := range repGroups {
			encoded := bucket.Get([]byte(repGroup))
			if len(encoded) != rgEndTimeBytes {
				continue
			}

			completionTimes[repGroup] = time.Unix(int64(binary.BigEndian.Uint64(encoded)), 0).UTC() //nolint:gosec
		}

		return nil
	})

	return completionTimes, err
}

// retrieveCompleteJobsByRepGroup gets jobs with the given RepGroup from the
// completed jobs bucket (ie. those that have gone through the queue and been
// Archive()d), but not those that are also currently live (ie. are being
// re-run).
func (db *db) retrieveCompleteJobsByRepGroup(repgroup string) ([]*Job, error) {
	var jobs []*Job

	err := db.bolt.View(func(tx *bolt.Tx) error {
		newJobBucket := tx.Bucket(bucketJobsLive)
		completeJobBucket := tx.Bucket(bucketJobsComplete)
		lookupBucket := tx.Bucket(bucketRTK).Cursor()

		prefix := []byte(repgroup + dbDelimiter)
		for k, _ := lookupBucket.Seek(prefix); bytes.HasPrefix(k, prefix); k, _ = lookupBucket.Next() {
			key := bytes.TrimPrefix(k, prefix)

			job, err := db.decodeArchivedJob(completeJobBucket, newJobBucket, key)
			if err != nil {
				return err
			}

			if job != nil {
				jobs = append(jobs, job)
			}
		}

		return nil
	})

	return jobs, err
}

// spendArchivedBytesByRepGroup charges budget for every archived record
// retrieveCompleteJobsByRepGroup would decode for this RepGroup, WITHOUT decoding
// any of them: it walks the same index and reads each record's encoded length,
// which costs no allocation. It returns the budget's error as soon as the budget
// is exhausted, so a request that cannot bound how much history it will
// materialise finds out before it has materialised any of it.
//
// A record that is currently live (being re-run), which the decode would skip, is
// charged too. That makes the refusal marginally early rather than late.
func (db *db) spendArchivedBytesByRepGroup(repgroup string, budget *archivedBytesBudget) error {
	return db.bolt.View(func(tx *bolt.Tx) error {
		completeJobBucket := tx.Bucket(bucketJobsComplete)
		lookupBucket := tx.Bucket(bucketRTK).Cursor()

		prefix := []byte(repgroup + dbDelimiter)
		for k, _ := lookupBucket.Seek(prefix); bytes.HasPrefix(k, prefix); k, _ = lookupBucket.Next() {
			if err := budget.spend(completeJobBucket.Get(bytes.TrimPrefix(k, prefix))); err != nil {
				return err
			}
		}

		return nil
	})
}

// jobStatSamples returns a completed job's learned-requirement samples: its
// peak RAM, its peak disk and, if it has an EndTime after its StartTime, its
// runtime in seconds, rounded up.
func jobStatSamples(job *Job) []histSample {
	samples := make([]histSample, 0, histSampleKinds)
	samples = append(samples, histSample{kind: histSampleRAM, reqGroup: job.ReqGroup, value: job.PeakRAM},
		histSample{kind: histSampleDisk, reqGroup: job.ReqGroup, value: int(job.PeakDisk)})

	if job.EndTime.IsZero() {
		return samples
	}

	duration := job.EndTime.Sub(job.StartTime)
	if duration <= 0 {
		return samples
	}

	return append(samples, histSample{kind: histSampleSecs, reqGroup: job.ReqGroup,
		value: int(math.Ceil(duration.Seconds()))})
}

// isArchivedHistoryTooBig reports whether a getJobsByRepGroup error string is the
// ErrArchivedHistoryTooBig refusal rather than a genuine failure. spend wraps the
// sentinel with the numbers that produced it, so it is recognised by its prefix -
// the pricing pass returns no other error of its own. It exists so that a caller
// which has to translate the refusal (restJobsStatusByID, into an HTTP status)
// does not have to decide what the message looks like for itself.
func isArchivedHistoryTooBig(err string) bool {
	return strings.HasPrefix(err, ErrArchivedHistoryTooBig.Error())
}

// archivedBytesBudget is the byte budget one unbounded archived fetch may spend
// across all the RepGroups its request matches, spent by
// spendArchivedBytesByRepGroup before anything is decoded. A nil budget is
// unlimited.
type archivedBytesBudget struct {
	remaining int
	priced    int
}

// newArchivedBytesBudget returns a budget of maxArchivedBytes bytes.
func newArchivedBytesBudget() *archivedBytesBudget {
	return &archivedBytesBudget{remaining: maxArchivedBytes}
}

// spend accounts for one archived record, returning ErrArchivedHistoryTooBig
// once the budget is exhausted. A nil budget spends nothing and never errors.
func (b *archivedBytesBudget) spend(encoded []byte) error {
	return b.spendLen(len(encoded))
}

// decodeArchivedJob decodes the job with the given key from the complete bucket,
// returning nil (and no error) if it is not present there or is currently live
// (being re-run).
func (db *db) decodeArchivedJob(completeJobBucket, newJobBucket *bolt.Bucket, key []byte) (*Job, error) {
	encoded := completeJobBucket.Get(key)
	if len(encoded) == 0 || newJobBucket.Get(key) != nil {
		return nil, nil //nolint:nilnil // absent/live job is a valid non-error nil result
	}

	db.archivedDecodes.Add(1)

	return db.decodeJob(encoded)
}

// retrieveCompleteJobStatusByRepGroup gets a compact status summary for
// archived jobs in the given RepGroup. Count-only mode checks keys and does not
// decode the archived jobs.
//
// Details mode decodes only each record's completeJobUsage, never the whole
// job, so its cost does not include the records' Cmd, Env and other fields.
func (db *db) retrieveCompleteJobStatusByRepGroup(repgroup string, includeDetails bool) (*RepGroupStatus, error) {
	summary := NewRepGroupStatus()
	err := db.bolt.View(func(tx *bolt.Tx) error {
		return db.addCompleteJobStatusByRepGroup(tx, summary, repgroup, includeDetails)
	})

	return summary, err
}

func (db *db) addCompleteJobStatusByRepGroup(tx *bolt.Tx, summary *RepGroupStatus, repgroup string,
	includeDetails bool) error {
	newJobBucket := tx.Bucket(bucketJobsLive)
	completeJobBucket := tx.Bucket(bucketJobsComplete)
	lookupBucket := tx.Bucket(bucketRTK).Cursor()

	var (
		decoder *codec.Decoder
		usage   completeJobUsage
	)

	if includeDetails {
		decoder = codec.NewDecoderBytes(nil, db.ch)
	}

	prefix := []byte(repgroup + dbDelimiter)
	for k, _ := lookupBucket.Seek(prefix); bytes.HasPrefix(k, prefix); k, _ = lookupBucket.Next() {
		key := bytes.TrimPrefix(k, prefix)

		encoded := completeJobBucket.Get(key)
		if len(encoded) == 0 || newJobBucket.Get(key) != nil {
			continue
		}

		if !includeDetails {
			summary.AddState(JobStateComplete, 1)

			continue
		}

		// a field left at its zero value is not stored, so reset before each
		// decode rather than inherit the previous record's value
		usage = completeJobUsage{}

		decoder.ResetBytes(encoded)

		if err := decoder.Decode(&usage); err != nil {
			return err
		}

		summary.addCompleteUsage(&usage)
	}

	return nil
}

// retrieveDependentJobs gets previously stored jobs that had a dependency on
// one for the input depGroups. If the job is found in the live bucket, then it
// is returned in the jobsToUpdate return value. If it is found in the complete
// bucket, and is not true in the supplied newJobKeys map, then it is returned
// in the jobsToQueue return value.
func (db *db) retrieveDependentJobs(depGroups, newJobKeys map[string]bool) (
	jobsToQueue, jobsToUpdate []*Job, err error,
) {
	scan := &dependentJobsScan{
		db:         db,
		depGroups:  depGroups,
		newJobKeys: newJobKeys,
		doneKeys:   make(map[string]bool),
		prefixes:   depGroupPrefixes(depGroups),
	}

	err = db.bolt.View(scan.run)

	return scan.jobsToQueue, scan.jobsToUpdate, err
}

// depGroupPrefixes converts a set of dep groups into sorted lookup-key prefixes,
// for linear searching.
func depGroupPrefixes(depGroups map[string]bool) sobsd {
	prefixes := make(sobsd, 0, len(depGroups))
	for depGroup := range depGroups {
		prefixes = append(prefixes, [2][]byte{[]byte(depGroup + dbDelimiter), nil})
	}

	sort.Sort(prefixes)

	return prefixes
}

// dependentJobsScan holds the state of a retrieveDependentJobs traversal.
type dependentJobsScan struct {
	db           *db
	depGroups    map[string]bool
	newJobKeys   map[string]bool
	doneKeys     map[string]bool
	prefixes     sobsd
	newDepGroups map[string]bool
	jobsToQueue  []*Job
	jobsToUpdate []*Job
}

// run performs the iterative dependency traversal within a read transaction,
// following newly discovered dep groups until none remain.
func (s *dependentJobsScan) run(tx *bolt.Tx) error {
	newJobBucket := tx.Bucket(bucketJobsLive)
	completeJobBucket := tx.Bucket(bucketJobsComplete)
	cursor := tx.Bucket(bucketRDTK).Cursor()

	for {
		s.newDepGroups = make(map[string]bool)

		for _, bsd := range s.prefixes {
			if err := s.scanPrefix(cursor, bsd[0], newJobBucket, completeJobBucket); err != nil {
				return err
			}
		}

		if len(s.newDepGroups) == 0 {
			return nil
		}

		s.prefixes = s.promoteNewDepGroups()
	}
}

// scanPrefix walks all reverse-dependency lookup entries with the given prefix,
// processing each referenced job key once.
func (s *dependentJobsScan) scanPrefix(cursor *bolt.Cursor, prefix []byte,
	newJobBucket, completeJobBucket *bolt.Bucket,
) error {
	for k, _ := cursor.Seek(prefix); bytes.HasPrefix(k, prefix); k, _ = cursor.Next() {
		key := bytes.TrimPrefix(k, prefix)

		keyStr := string(key)
		if s.doneKeys[keyStr] {
			continue
		}

		if err := s.processKey(key, keyStr, newJobBucket, completeJobBucket); err != nil {
			return err
		}

		s.doneKeys[keyStr] = true
	}

	return nil
}

// processKey decodes the job referenced by key (from the live bucket if present,
// else the complete bucket if not a brand-new job), classifies it as one to
// update or queue, and records any new dep groups it belongs to.
func (s *dependentJobsScan) processKey(key []byte, keyStr string, newJobBucket, completeJobBucket *bolt.Bucket) error {
	encoded := newJobBucket.Get(key)

	live := len(encoded) > 0
	if !live && !s.newJobKeys[keyStr] {
		encoded = completeJobBucket.Get(key)
	}

	if len(encoded) == 0 {
		return nil
	}

	job, err := s.db.decodeJob(encoded)
	if err != nil {
		return err
	}

	// since we're going to add this job, we also need to check its DepGroups
	// and repeat this loop on any new ones
	s.recordNewDepGroups(job.DepGroups)

	if live {
		s.jobsToUpdate = append(s.jobsToUpdate, job)
	} else {
		s.jobsToQueue = append(s.jobsToQueue, job)
	}

	return nil
}

// recordNewDepGroups notes any of the given dep groups that we haven't already
// seen, so they get scanned in the next iteration.
func (s *dependentJobsScan) recordNewDepGroups(depGroups []string) {
	for _, depGroup := range depGroups {
		if depGroup != "" && !s.depGroups[depGroup] {
			s.newDepGroups[depGroup] = true
		}
	}
}

// promoteNewDepGroups records the newly discovered dep groups as seen and
// returns the sorted prefixes to scan for them next.
func (s *dependentJobsScan) promoteNewDepGroups() sobsd {
	newPrefixes := make(sobsd, 0, len(s.newDepGroups))

	for depGroup := range s.newDepGroups {
		newPrefixes = append(newPrefixes, [2][]byte{[]byte(depGroup + dbDelimiter), nil})
		s.depGroups[depGroup] = true
	}

	sort.Sort(newPrefixes)

	return newPrefixes
}

// retrieveIncompleteJobKeysByDepGroup gets jobs with the given DepGroup from
// the live bucket (ie. those that have been added to the queue and not yet
// Archive()d - even if they've been added and archived in the past).
func (db *db) retrieveIncompleteJobKeysByDepGroup(depgroup string) ([]string, error) {
	var jobKeys []string

	err := db.bolt.View(func(tx *bolt.Tx) error {
		jobKeys = retrieveIncompleteJobKeysByDepGroupTx(tx, depgroup)

		return nil
	})

	return jobKeys, err
}

// retrieveIncompleteJobKeysByDepGroupTx is retrieveIncompleteJobKeysByDepGroup
// using the given read transaction.
func retrieveIncompleteJobKeysByDepGroupTx(tx *bolt.Tx, depgroup string) []string {
	var jobKeys []string

	newJobBucket := tx.Bucket(bucketJobsLive)
	lookupBucket := tx.Bucket(bucketDTK).Cursor()

	prefix := []byte(depgroup + dbDelimiter)
	for k, _ := lookupBucket.Seek(prefix); bytes.HasPrefix(k, prefix); k, _ = lookupBucket.Next() {
		key := bytes.TrimPrefix(k, prefix)
		if newJobBucket.Get(key) != nil {
			jobKeys = append(jobKeys, string(key))
		}
	}

	return jobKeys
}

func (db *db) depGroupEverSeen(depGroup string) (bool, error) {
	var seen bool

	err := db.bolt.View(func(tx *bolt.Tx) error {
		seen = depGroupEverSeenTx(tx, depGroup)

		return nil
	})

	return seen, err
}

// depGroupEverSeenTx is depGroupEverSeen using the given read transaction.
func depGroupEverSeenTx(tx *bolt.Tx, depGroup string) bool {
	return tx.Bucket(bucketDepGroups).Get([]byte(depGroup)) != nil
}

// depGroupsEverSeen says, for each of the given dep groups, whether a job with
// that dep group has ever been added.
//
// An empty list is answered without opening a transaction: every job's
// dependencies are resolved through here, and a job with no dep group
// dependencies (the common case) has nothing to look up. Paying a bolt read
// transaction for it cost prior-state recovery 150,472 pointless transactions
// against a cold 7 GB database in production (.docs/bugfixes/260825-2.md).
func (db *db) depGroupsEverSeen(depGroups []string) (map[string]bool, error) {
	if len(depGroups) == 0 {
		return make(map[string]bool), nil
	}

	seen := make(map[string]bool, len(depGroups))

	err := db.bolt.View(func(tx *bolt.Tx) error {
		seen = depGroupsEverSeenTx(tx, depGroups)

		return nil
	})

	return seen, err
}

// depGroupsEverSeenTx is depGroupsEverSeen using the given read transaction.
func depGroupsEverSeenTx(tx *bolt.Tx, depGroups []string) map[string]bool {
	seen := make(map[string]bool, len(depGroups))

	b := tx.Bucket(bucketDepGroups)
	for _, depGroup := range depGroups {
		seen[depGroup] = b.Get([]byte(depGroup)) != nil
	}

	return seen
}

// storeEnv stores a clientRequest.Env in db unless it is already stored.
// Returns a key by which the stored Env can be retrieved.
//
// A miss in the envCacheSize-entry cache does not mean the record is absent:
// production holds 549 distinct envs, so a cache miss whose bytes are already in
// bucketEnvs, identical under the same key, is the ordinary case. Asking a read
// transaction first keeps the write transaction - a full commit that rewrites the
// freelist and fsyncs twice, taken sequentially before createJobs on the add
// path - for the envs that are genuinely new (.docs/bugfixes/260827-2.md).
//
// Finding the key stored is as conclusive as finding it cached was: both assume
// no collision of byteKey's 128-bit hash, and bucketEnvs is never deleted from,
// so a stored key cannot go away.
func (db *db) storeEnv(env []byte) (string, error) {
	envkey := byteKey(env)
	if db.envcache.Contains(envkey) {
		return envkey, nil
	}

	var stored bool

	err := db.bolt.View(func(tx *bolt.Tx) error {
		stored = tx.Bucket(bucketEnvs).Get([]byte(envkey)) != nil

		return nil
	})
	if err == nil && !stored {
		err = db.store(bucketEnvs, envkey, env)
	}

	if err != nil {
		return envkey, err
	}

	db.envcache.Add(envkey, env)

	return envkey, nil
}

// retrieveEnv gets a value from the db that was stored with storeEnv(). The
// value may come from the cache, avoiding db access.
//
// Only a hit is cached. retrieve() returns a nil value for a key the database
// does not hold, and caching that would make envcache.Contains report true for
// a key with no record behind it, which is what storeEnv takes as proof that
// those bytes are already stored: storing them would then be a no-op forever.
func (db *db) retrieveEnv(ctx context.Context, envkey string) []byte {
	cached, got := db.envcache.Get(envkey)
	if got {
		return cached
	}

	envc := db.retrieve(ctx, bucketEnvs, envkey)
	if envc == nil {
		return nil
	}

	db.envcache.Add(envkey, envc)

	return envc
}

// updateJobAfterExit stores the Job's peak RAM usage and wall time against the
// Job's ReqGroup, but only if the job failed for using too much RAM or time,
// allowing recommendedReqGroup*(ReqGroup) to work.
//
// So that state can be restored if the server crashes and is restarted, the
// job is rewritten in its current state in to the live bucket.
//
// It also updates the stdout/err associated with a job. We don't want to store
// these in the job, since that would waste a lot of the queue's memory; we
// store in db instead, and only retrieve when a client needs to see these. To
// stop the db file becoming enormous, we only store these if the cmd failed (or
// if forceStorage is true: used when the job got buried) and also delete these
// from db when the cmd completes successfully.
//
// By doing the deletion upfront, we also ensure we have the latest std, which
// may be nil even on cmd failure. Since it is not critical to the running of
// jobs and workflows that this works 100% of the time, we ignore errors and
// queue the write for the best-effort writer, giving us a significant speed
// boost. A caller that must not acknowledge the exit before it is on disk uses
// updateJobAfterExitDurable instead.
func (db *db) updateJobAfterExit(ctx context.Context, job *Job, stdo, stde []byte, forceStorage bool) {
	err := db.queueJobExit(job, stdo, stde, forceStorage, nil)
	if err != nil && !errors.Is(err, errDBClosed) {
		clog.Error(ctx, "Database operation updateJobAfterExit failed due to Encode failure", "err", err)
	}
}

// launchJobExitUpdate queues an exit op, and waiter if not nil, for the
// best-effort writer. Exit ops are not coalesced (their std/fail-stat side
// effects must each run), so the writer applies them in order within its folded
// write tx. db.updatingAfterJobExit was already incremented by queueJobExit and
// is decremented by the writer once the op is persisted. Must be called with
// db.Lock and db.wgMutex held.
func (db *db) launchJobExitUpdate(exit jobExitData, waiter chan error) {
	db.beMu.Lock()
	db.enqueueExitLocked(exit, waiter)
	db.beMu.Unlock()

	db.kickBestEffortWriter()
}

// jobExitData is the snapshot of a job's state needed to persist it after it
// exits, used by updateJobAfterExit.
type jobExitData struct {
	key          string
	encoded      []byte
	seq          uint64 // arrival order, set when queued (db.beSeq)
	stdo         []byte
	stde         []byte
	exitcode     int
	forceStorage bool
	failReason   string
	reqGroup     string
	peakRAM      int
	requiredRAM  int
	peakDisk     int64
	secs         int
}

// update is the transactional part of updateJobAfterExit: it rewrites the live
// job (unless writeLive is false, because a newer change for it is being
// written), refreshes its stored std, and records any resource-based failure
// stat through stats.
func (e jobExitData) update(tx *bolt.Tx, stats *reqStatCache, writeLive bool) error {
	key := []byte(e.key)

	bjl := tx.Bucket(bucketJobsLive)
	if writeLive && bjl.Get(key) != nil {
		if errf := putLiveRecord(tx, key, e.encoded); errf != nil {
			return errf
		}
	}

	if err := e.updateStd(tx, key); err != nil {
		return err
	}

	return e.updateFailStat(tx, stats)
}

// updateStd deletes any existing stored std for the job and, if the job failed
// (or storage is forced), stores the new std.
func (e jobExitData) updateStd(tx *bolt.Tx, key []byte) error {
	bo := tx.Bucket(bucketStdO)
	be := tx.Bucket(bucketStdE)

	if errf := bo.Delete(key); errf != nil {
		return errf
	}

	if errf := be.Delete(key); errf != nil {
		return errf
	}

	if e.exitcode == 0 && !e.forceStorage {
		return nil
	}

	var errf error

	if len(e.stdo) > 0 {
		errf = bo.Put(key, e.stdo)
	}

	if len(e.stde) > 0 {
		errf = be.Put(key, e.stde)
	}

	return errf
}

// updateFailStat records the job's resource usage in the appropriate stat
// bucket, through stats, when it failed for a resource-based reason.
func (e jobExitData) updateFailStat(tx *bolt.Tx, stats *reqStatCache) error {
	return putStatSamples(tx, stats, e.failStatSamples())
}

// updateJobAfterChange rewrites the job's entry in the live bucket, to enable
// complete recovery after a crash. The write is queued for the coalescing
// best-effort writer and not waited for, since it isn't essential this happens,
// and we benefit from the speed. A caller that must not acknowledge the change
// before it is on disk uses updateJobAfterChangeDurable instead.
func (db *db) updateJobAfterChange(ctx context.Context, job *Job) {
	err := db.queueJobChange(job, nil)
	if err != nil && !errors.Is(err, errDBClosed) {
		clog.Error(ctx, "Database operation updateJobAfterChange failed due to Encode failure", "err", err)
	}
}

// updateJobAfterChangeDurable is updateJobAfterChange, but it blocks until the
// drain that covers this job's write has committed, and returns that write's
// outcome. It is what lets a caller acknowledge a change only once recovery
// would see it (see handleReportAlreadyApplied and ackAlreadyReleased).
// Reservations and starts write only the run state, with
// updateJobRunStateDurable.
//
// It does NOT cost a transaction per call: the best-effort writer folds every
// write pending when it next wakes into one commit, so concurrent waiters share
// a single fsync and the write-storm amplification PR #555 removed
// (.docs/reliable4/) is not reintroduced.
//
// The caller must not hold a job's lock, db.arMu or db.beMu: a writer whose
// write turn is kept for it may take any of those on its way to that turn (see
// writeTurns), so no writer would get a turn and this would never return. Nor
// may it hold db.wgMutex, which queueJobChange takes itself.
func (db *db) updateJobAfterChangeDurable(job *Job) error {
	return awaitQueuedWrite(db.queueJobChange, job)
}

// queueJobChange encodes job outside any transaction and queues its latest
// live-bucket value for the best-effort writer. A non-nil waiter is answered by
// the drain that covers this write; on error nothing was queued and the waiter
// will never be answered.
//
// job stays read-locked until the write is queued, so writes of one job queue
// in the order they encoded it. Otherwise a write that encoded an older state
// (a kick) could queue after one that encoded a newer state (a reservation),
// and coalescing, which keeps the latest arrival, would put the older one on
// disk while the newer one's waiter was told its write had committed.
func (db *db) queueJobChange(job *Job, waiter chan error) error {
	db.RLock()
	defer db.RUnlock()

	if db.closed {
		return errDBClosed
	}

	key := []byte(job.Key())
	job.RLock()
	defer job.RUnlock()

	encoded, err := db.encode(job)
	if err != nil {
		return err
	}

	callJobChangeEncodedHook()

	db.wgMutex.Lock()
	defer db.wgMutex.Unlock()

	db.launchJobChangeUpdate(key, encoded, waiter)

	return nil
}

// launchJobChangeUpdate queues the job's latest encoded live-bucket value for the
// best-effort writer, coalescing by key so a churning job is persisted once per
// drain (latest-wins), not once per change. A non-nil waiter is answered once the
// drain that includes this write has finished. The archive-vs-change guard (only
// rewrite a job that is still live) is applied by the writer at drain time. Must
// be called with db.RLock and db.wgMutex held.
func (db *db) launchJobChangeUpdate(key, encoded []byte, waiter chan error) {
	db.beMu.Lock()
	db.enqueueChangeLocked(string(key), encoded, waiter)
	db.beMu.Unlock()

	db.kickBestEffortWriter()
}

// modifyLiveJobs is for use if jobs currently in the queue are modified such
// that their Key() changes, or their dependencies or dependency groups change.
// We simply remove all reference to the old keys in the lookup buckets, as well
// as the old jobs from the live bucket, and then do the equivalent of
// storeNewJobs() on the supplied new version of the jobs. (This is all done in
// one transaction, so won't leave things in a bad state if interuppted half
// way.)
// The order of oldKeys should match the order or new jobs. Ie. oldKeys[0] is
// the old Key() of jobs[0]. This is so that any stdout/err of old jobs is
// associated with the new jobs.
func (db *db) modifyLiveJobs(ctx context.Context, oldKeys []string, jobs []*Job) error {
	//nolint:dogsled // modifyLiveJobs only needs the persistence fields from prepareNewJobs.
	encodedJobs, rgLookups, depGroupsSeen, rdgLookups, rgs, _, _, _, err := db.prepareNewJobs(jobs, false)
	if err != nil {
		return err
	}

	lookups := newJobLookups(rgLookups, rgs, depGroupsSeen, rdgLookups)

	sort.Sort(encodedJobs)

	err = db.batchWrite(len(jobs), func(tx *bolt.Tx) error {
		return db.modifyLiveJobsTx(tx, oldKeys, jobs, encodedJobs, lookups)
	})
	if err != nil {
		clog.Error(ctx, "Database error during modify", "err", err)
	}

	db.backupDirty.Store(true)

	return err
}

// jobLookups groups the various lookup index sobsds that accompany a set of
// jobs in the database.
type jobLookups struct {
	rg         sobsd
	repGroups  sobsd
	depGroups  sobsd
	reverseDep sobsd
}

// newJobLookups sorts and groups the lookup sobsds prepared by prepareNewJobs.
func newJobLookups(rgLookups, rgs, depGroupsSeen, rdgLookups sobsd) jobLookups {
	sort.Sort(rgLookups)
	sort.Sort(rgs)
	sort.Sort(depGroupsSeen)
	sort.Sort(rdgLookups)

	return jobLookups{
		rg:         rgLookups,
		repGroups:  rgs,
		depGroups:  depGroupsSeen,
		reverseDep: rdgLookups,
	}
}

// modifyLiveJobsTx is the transactional part of modifyLiveJobs: it removes the
// old jobs (preserving their std), then stores the new lookups, std and jobs.
func (db *db) modifyLiveJobsTx(tx *bolt.Tx, oldKeys []string, jobs []*Job, encodedJobs sobsd,
	lookups jobLookups,
) error {
	oldStd, err := deleteOldLiveJobs(tx, oldKeys)
	if err != nil {
		return err
	}

	if len(encodedJobs) == 0 {
		return nil
	}

	if err = db.putAllLookups(tx, lookups); err != nil {
		return err
	}

	if err = oldStd.restore(tx, jobs); err != nil {
		return err
	}

	return putLiveRecords(tx, encodedJobs)
}

// jobStd holds the stdout/stderr captured from the old jobs during
// modifyLiveJobs, indexed parallel to the old/new job slices.
type jobStd struct {
	stdo   [][]byte
	stde   [][]byte
	hadStd bool
}

// deleteOldLiveJobs removes the given jobs and their lookup entries from the
// live bucket, returning their captured stdout/stderr for re-association with
// the new jobs.
func deleteOldLiveJobs(tx *bolt.Tx, oldKeys []string) (jobStd, error) {
	bo := tx.Bucket(bucketStdO)
	be := tx.Bucket(bucketStdE)

	std := jobStd{stdo: make([][]byte, len(oldKeys)), stde: make([][]byte, len(oldKeys))}

	for i, oldKey := range oldKeys {
		key := []byte(oldKey)

		if err := deleteLookupEntriesForJobKey(tx, key); err != nil {
			return std, err
		}

		if err := deleteLiveRecord(tx, key); err != nil {
			return std, err
		}

		var err error

		if std.stdo[i], err = takeStd(bo, key, &std.hadStd); err != nil {
			return std, err
		}

		if std.stde[i], err = takeStd(be, key, &std.hadStd); err != nil {
			return std, err
		}
	}

	return std, nil
}

// takeStd reads and deletes any stored std for key from b, setting *hadStd if
// there was any.
func takeStd(b *bolt.Bucket, key []byte, hadStd *bool) ([]byte, error) {
	v := b.Get(key)
	if v == nil {
		return nil, nil
	}

	*hadStd = true

	return v, b.Delete(key)
}

// restore re-stores the captured std against the new jobs' keys.
func (s jobStd) restore(tx *bolt.Tx, jobs []*Job) error {
	if !s.hadStd {
		return nil
	}

	bo := tx.Bucket(bucketStdO)
	be := tx.Bucket(bucketStdE)

	for i, job := range jobs {
		key := []byte(job.Key())

		if err := putIfNotNil(bo, key, s.stdo[i]); err != nil {
			return err
		}

		if err := putIfNotNil(be, key, s.stde[i]); err != nil {
			return err
		}
	}

	return nil
}

// putIfNotNil puts val under key in b only if val is non-nil.
func putIfNotNil(b *bolt.Bucket, key, val []byte) error {
	if val == nil {
		return nil
	}

	return b.Put(key, val)
}

// putAllLookups stores all of a job set's lookup indexes, skipping empty ones.
func (db *db) putAllLookups(tx *bolt.Tx, lookups jobLookups) error {
	puts := []struct {
		bucket  []byte
		entries sobsd
	}{
		{bucketRTK, lookups.rg},
		{bucketRGs, lookups.repGroups},
		{bucketDepGroups, lookups.depGroups},
		{bucketRDTK, lookups.reverseDep},
	}

	for _, p := range puts {
		if len(p.entries) == 0 {
			continue
		}

		if err := db.putLookups(tx, p.bucket, p.entries); err != nil {
			return err
		}
	}

	return nil
}

func deleteLookupEntriesForJobKey(tx *bolt.Tx, jobKey []byte) error {
	b := tx.Bucket(bucketJobLookupEntries)
	if b == nil {
		return fmt.Errorf("%w: %s", berrors.ErrBucketNotFound, bucketJobLookupEntries)
	}

	reverseKeys, deletes := collectLookupDeletes(b, reverseLookupEntryPrefix(jobKey))

	for _, d := range deletes {
		lookupBucket := tx.Bucket(d.bucket)
		if lookupBucket == nil {
			return fmt.Errorf("%w: %s", berrors.ErrBucketNotFound, d.bucket)
		}

		if err := lookupBucket.Delete(d.key); err != nil {
			return err
		}
	}

	for _, key := range reverseKeys {
		err := b.Delete(key)
		if err != nil {
			return err
		}
	}

	return nil
}

// retrieveJobStd gets the values that were stored using updateJobStd() for the
// given job.
func (db *db) retrieveJobStd(ctx context.Context, jobkey string) (stdo []byte, stde []byte) {
	db.waitForJobExitUpdates()

	err := db.bolt.View(func(tx *bolt.Tx) error {
		key := []byte(jobkey)
		stdo = copyBucketValue(tx.Bucket(bucketStdO), key)
		stde = copyBucketValue(tx.Bucket(bucketStdE), key)

		return nil
	})
	if err != nil {
		// impossible, but to keep the linter happy and incase things change in
		// the future
		clog.Error(ctx, "Database retrieve failed", "err", err)
	}

	return stdo, stde
}

// expectJobExitUpdate makes waitForJobExitUpdates wait for an
// updateJobAfterExit() the caller may be about to make, starting now rather than
// when that call is made. The caller must call the returned func once it has
// made the call, or knows it will not.
func (db *db) expectJobExitUpdate() func() {
	db.updatingAfterJobExit.Add(1)

	return func() { db.updatingAfterJobExit.Add(-1) }
}

// waitForJobExitUpdates blocks until there are no in-progress or expected
// updateJobAfterExit() calls.
//
// *** this method of waiting seems really bad and should be improved, but in
// practice we probably never wait.
func (db *db) waitForJobExitUpdates() {
	for db.updatingAfterJobExit.Load() != 0 {
		<-time.After(jobExitUpdatePollInterval)
	}
}

// copyBucketValue returns a copy of the value stored under key in b, or nil if
// there is none.
func copyBucketValue(b *bolt.Bucket, key []byte) []byte {
	v := b.Get(key)
	if v == nil {
		return nil
	}

	out := make([]byte, len(v))
	copy(out, v)

	return out
}

// recommendedReqGroupMemory returns the 95th percentile peak memory usage of
// all jobs that previously ran with the given reqGroup. If there are too few
// prior values to calculate a 95th percentile, or if the 95th percentile is
// very close to the maximum value, returns the maximum value instead. In either
// case, the true value is rounded up to the nearest 100 MB. Returns 0 if there
// are no prior values.
func (db *db) recommendedReqGroupMemory(reqGroup string) (int, error) {
	return recommendedReqGroupStat(db.bolt, bucketJobRAM, reqGroup, db.mbRound())
}

// recommendedReqGroupDisk returns the 95th percentile peak disk usage of
// all jobs that previously ran with the given reqGroup. If there are too few
// prior values to calculate a 95th percentile, or if the 95th percentile is
// very close to the maximum value, returns the maximum value instead. In either
// case, the true value is rounded up to the nearest 100 MB. Returns 0 if there
// are no prior values.
func (db *db) recommendedReqGroupDisk(reqGroup string) (int, error) {
	return recommendedReqGroupStat(db.bolt, bucketJobDisk, reqGroup, db.mbRound())
}

// mbRound returns the MB rounding for recommendations, falling back to the
// RecMBRound package default if this db wasn't given a positive value.
func (db *db) mbRound() int {
	return recommendationRound(db.recMBRound, RecMBRound)
}

// recommendationRound returns round, or defaultRound if round is not positive.
func recommendationRound(round, defaultRound int) int {
	if round <= 0 {
		return defaultRound
	}

	return round
}

// recommendReqGroupTime returns the 95th percentile wall time taken of all jobs
// that previously ran with the given reqGroup. If there are too few prior
// values to calculate a 95th percentile, or if the 95th percentile is very
// close to the maximum value, returns the maximum value instead. In either
// case, the true value is rounded up to the nearest second. Returns 0 if there
// are no prior values.
func (db *db) recommendedReqGroupTime(reqGroup string) (int, error) {
	return recommendedReqGroupStat(db.bolt, bucketJobSecs, reqGroup, recommendationRound(db.recSecRound, RecSecRound))
}

// scanReqGroupStat seeks over a stat bucket for the given prefix (a ReqGroup
// and dbDelimiter, so that a ReqGroup whose name starts with another's is not
// included in the other's stats) and returns the maximum stored value and the
// 95th-percentile recommendation. To avoid scanning twice it keeps a trailing
// 5%-sized window of values, updating the recommendation as the window fills.
func scanReqGroupStat(c *bolt.Cursor, prefix []byte) (maxVal, recommendation int, err error) {
	w := newReqStatWindow()

	for k, v := c.Seek(prefix); bytes.HasPrefix(k, prefix); k, v = c.Next() {
		val, errp := strconv.Atoi(string(v))
		if errp != nil {
			return val, w.recommendation, errp
		}

		w.add(val)
	}

	return w.maxVal, w.recommendation, nil
}

// roundRecommendation applies the recommend*() fallback and rounding rules: it
// falls back to maxVal when the recommendation is unset or very close to the
// max, then rounds up to the nearest roundAmount.
func roundRecommendation(recommendation, maxVal, roundAmount int) int {
	if recommendation == 0 {
		if maxVal == 0 {
			return 0
		}

		recommendation = maxVal
	}

	if maxVal-recommendation < roundAmount {
		recommendation = maxVal
	}

	if recommendation < roundAmount {
		recommendation = roundAmount
	}

	if recommendation%roundAmount > 0 {
		recommendation = int(math.Ceil(float64(recommendation)/float64(roundAmount))) * roundAmount
	}

	return recommendation
}

// store does a basic set of a key/val in a given bucket.
func (db *db) store(bucket []byte, key string, val []byte) error {
	err := db.batchWrite(1, func(tx *bolt.Tx) error {
		b := tx.Bucket(bucket)
		err := b.Put([]byte(key), val)

		return err
	})

	return err
}

// retrieve does a basic get of a key from a given bucket. An error isn't
// possible here.
func (db *db) retrieve(ctx context.Context, bucket []byte, key string) []byte {
	var val []byte

	err := db.bolt.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucket)

		v := b.Get([]byte(key))
		if v != nil {
			val = make([]byte, len(v))
			copy(val, v)
		}

		return nil
	})
	if err != nil {
		// impossible, but to keep the linter happy and incase things change in
		// the future
		clog.Error(ctx, "Database retrieve failed", "err", err)
	}

	return val
}

// storeBatched stores items in the db in batches for efficiency. bucket is the
// name of the bucket to store in.
func (db *db) storeBatched(bucket []byte, data sobsd, storer sobsdStorer) error {
	num := len(data)

	// based on https://github.com/boltdb/bolt/issues/337#issue-64861745
	if fitsOneBatch(num) {
		return storer(bucket, data)
	}

	batchSize := batchSizeFor(num)
	batches := num / batchSize

	for i := range batches {
		if err := storer(bucket, data[i*batchSize:(i+1)*batchSize]); err != nil {
			return err
		}
	}

	// only a partial final batch is left to store: when batchSize divides num
	// exactly there is nothing, and storing it anyway would commit an empty
	// write transaction.
	if rem := num % batchSize; rem != 0 {
		if err := storer(bucket, data[num-rem:]); err != nil {
			return err
		}
	}

	return nil
}

// batchSizeFor returns the storeBatched batch size for num items: num /
// storeBatchDivisor, at least storeBatchGranularity, rounded to the nearest
// storeBatchGranularity.
func batchSizeFor(num int) int {
	batchSize := num / storeBatchDivisor

	rem := batchSize % storeBatchGranularity
	if rem > storeBatchRoundThreshold {
		batchSize = batchSize - rem + storeBatchGranularity
	} else {
		batchSize -= rem
	}

	if batchSize < storeBatchGranularity {
		batchSize = storeBatchGranularity
	}

	return batchSize
}

// storeLookups is a sobsdStorer for storing Job.[somevalue]->Job.Key() lookups
// in the db.
func (db *db) storeLookups(bucket []byte, lookups sobsd) error {
	err := db.batchWrite(len(lookups), func(tx *bolt.Tx) error {
		return db.putLookups(tx, bucket, lookups)
	})

	return err
}

// putLookups does the work of storeLookups(). You must be inside a bolt
// transaction when calling this.
func (db *db) putLookups(tx *bolt.Tx, bucket []byte, lookups sobsd) error {
	lookup := tx.Bucket(bucket)

	for _, doublet := range lookups {
		err := lookup.Put(doublet[0], nil)
		if err != nil {
			return err
		}

		if isIndexedLookupBucket(bucket) {
			err = putReverseLookupEntry(tx, bucket, doublet[0])
			if err != nil {
				return err
			}
		}
	}

	return nil
}

func isIndexedLookupBucket(bucket []byte) bool {
	return bytes.Equal(bucket, bucketRTK) ||
		bytes.Equal(bucket, bucketDTK) ||
		bytes.Equal(bucket, bucketRDTK)
}

func putReverseLookupEntry(tx *bolt.Tx, lookupBucket, lookupKey []byte) error {
	jobKey := lookupEntryJobKey(lookupKey)
	if len(jobKey) == 0 {
		return nil
	}

	b := tx.Bucket(bucketJobLookupEntries)
	if b == nil {
		return fmt.Errorf("%w: %s", berrors.ErrBucketNotFound, bucketJobLookupEntries)
	}

	return b.Put(reverseLookupEntryKey(jobKey, lookupBucket, lookupKey), nil)
}

// close shuts down the db, should be used prior to exiting. It stops
// background learned-requirement loads starting and waits for those running,
// stops the periodic backup ticker, waits for any in-progress periodic backup
// and all ongoing async write transactions to finish, then writes a final
// backup that captures the fully-drained committed state before closing bolt.
func (db *db) close(ctx context.Context) error {
	db.Lock()
	defer db.Unlock()

	if db.closed {
		return nil
	}

	db.closed = true

	// before bolt closes under them, so no learned-requirement load reads a
	// closed database.
	db.reqStats.close()

	db.finaliseBackup(ctx)

	return errors.Join(db.closeBolt(), db.storeLock.release())
}

// finaliseBackup is called once from close() (with db.Lock held). It stops the
// periodic backup ticker (if backups are enabled), waits for any in-progress
// periodic backup and all ongoing async write transactions to finish, then -
// unlike the periodic path - writes a final backup that captures everything, so
// a clean shutdown's backup is complete. No backup-path code takes db.Lock, so
// holding it here does not deadlock the in-progress backup we wait for.
func (db *db) finaliseBackup(ctx context.Context) {
	var inProgress bool

	if db.backupsEnabled {
		inProgress = db.stopBackupTicker()
	}

	// stop the add, archive and best-effort writers and drain their queues first,
	// so every enqueued add and archive is persisted (and its caller replied to)
	// and all enqueued change/exit writes are persisted (and their db.wg tracking
	// released) before the wg drain and final backup below. The add and archive
	// queues are drained first because their callers are synchronously waiting on
	// the outcome.
	db.stopNewJobsWriter()
	db.stopArchiveWriter()
	db.stopBestEffortWriter()

	// after the archive writer's final drain, so its last transactions make it
	// into the final fold summary.
	db.stopArchiveFoldReporter(ctx)

	// drain ongoing async write transactions so the final backup captures them.
	db.wgMutex.Lock()
	db.wg.Wait(dbRunningTransactionsWaitTime)
	db.wgMutex.Unlock()

	db.syncFreelist(ctx)

	if db.backupsEnabled && (db.backupDirty.Swap(false) || inProgress) {
		clog.Debug(ctx, "Jobqueue database doing final backup before close")
		db.backupToBackupFile(ctx, false)
	}
}

// syncFreelist makes one commit that writes bbolt's freelist, which the
// manager's commits otherwise leave out (see openManagerBolt), so the next open
// reads it instead of rebuilding it by walking the whole database. It is for
// close, once every write has finished; a failure only costs the next open that
// walk.
func (db *db) syncFreelist(ctx context.Context) {
	// not counted in the "db writer" line: it runs once, after the final
	// report (see stopArchiveFoldReporter), so nothing would log it.
	err := db.bolt.Update(func(tx *bolt.Tx) error {
		// set inside the transaction so that it is ordered, by bbolt's writer
		// lock, before this and any later commit reads it
		tx.DB().NoFreelistSync = false

		return nil
	})
	if err != nil {
		clog.Warn(ctx, "failed to write the database's freelist; the next start will rebuild it", "err", err)
	}
}

// stopBackupTicker stops the periodic backup ticker and, if a periodic backup is
// currently running, waits for it to finish (cutting short any spacing wait so
// shutdown stays prompt). It returns whether a backup was in progress. Only
// called from close(), when backups are enabled.
func (db *db) stopBackupTicker() bool {
	close(db.backupTickerStop)

	db.backupMu.Lock()
	db.backupStopped = true

	inProgress := db.backingUp
	if inProgress {
		db.backupFinal = true
		close(db.backupStopWait)
	}
	db.backupMu.Unlock()

	if inProgress {
		<-db.backupNotification
	}

	return inProgress
}

// backupTicker is the single long-lived goroutine that drives periodic backups.
// Every backupDirtyPollInterval it consumes the lock-free backupDirty flag and,
// if set, runs one backup (spaced out by backupWait via waitBeforeBackup). It
// runs until close() closes backupTickerStop. Decoupling backup-triggering from
// the archive/exit hot path (which now just sets backupDirty, taking no lock) is
// the point of the fix.
func (db *db) backupTicker(ctx context.Context) {
	defer internal.LogPanic(ctx, "jobqueue database backup ticker", true)

	for db.awaitBackupTick() {
		if db.backupDirty.Swap(false) {
			db.backgroundBackup(ctx)
		}
	}
}

// awaitBackupTick waits one backupDirtyPollInterval, returning true when it is
// time to check backupDirty, or false when close() has stopped the ticker.
func (db *db) awaitBackupTick() bool {
	timer := time.NewTimer(backupDirtyPollInterval)
	defer timer.Stop()

	select {
	case <-db.backupTickerStop:
		return false
	case <-timer.C:
		return true
	}
}

// closeBolt closes the underlying bolt db and unmounts any backup mount,
// combining any errors.
func (db *db) closeBolt() error {
	err := db.bolt.Close()
	if db.backupMount == nil {
		return err
	}

	erru := db.backupMount.Unmount()
	if erru == nil {
		return err
	}

	if err == nil {
		return erru
	}

	return fmt.Errorf("%w (and unmounting backup failed: %w)", err, erru)
}

// backgroundBackup backs up the database to a file (the location given during
// initDB()) in a goroutine, doing one backup at a time and queueing a further
// backup if the ticker fires again while a backup is running. Any errors are
// silently ignored. Spaces out sequential backups so that there is a gap of
// max(30s, [time taken to complete previous backup]) seconds between them. It is
// driven by the backup ticker (and requeues), never by the hot path, and takes
// only backupMu - never the db RWMutex.
func (db *db) backgroundBackup(ctx context.Context) {
	db.backupMu.Lock()
	defer db.backupMu.Unlock()

	if db.backupStopped || !db.backupsEnabled {
		return
	}

	if db.backingUp {
		db.backupQueued = true

		return
	}

	db.backingUp = true

	go db.runBackgroundBackup(ctx, db.backupLast, db.backupWait, db.backupFinal, db.slowBackups)
}

// runBackgroundBackup is the goroutine body of backgroundBackup: it optionally
// waits to space out backups, performs the backup, then either finalises (for
// close()) or runs a queued backup.
func (db *db) runBackgroundBackup(ctx context.Context, last time.Time, wait time.Duration,
	doNotWait, slowBackups bool,
) {
	defer internal.LogPanic(ctx, "backgroundBackup", true)

	db.waitBeforeBackup(last, wait, doNotWait)

	if slowBackups {
		// just for testing purposes
		<-time.After(slowBackupTestDelay)
	}

	start := time.Now()

	db.backupToBackupFile(ctx, slowBackups)

	db.finishBackgroundBackup(ctx, start)
}

// waitBeforeBackup waits, if appropriate, to space sequential backups out, so
// we don't slow down new db accesses all the time. The wait can be cut short by
// a close() via backupStopWait.
func (db *db) waitBeforeBackup(last time.Time, wait time.Duration, doNotWait bool) {
	if doNotWait {
		return
	}

	now := time.Now()
	if last.IsZero() || !last.Add(wait).After(now) {
		return
	}

	select {
	case <-time.After(last.Add(wait).Sub(now)):
	case <-db.backupStopWait:
	}
}

// finishBackgroundBackup updates backup bookkeeping after a backup completes
// and either notifies a waiting close() or kicks off a queued backup.
func (db *db) finishBackgroundBackup(ctx context.Context, start time.Time) {
	db.backupMu.Lock()
	db.backingUp = false
	db.backupLast = time.Now()

	// don't backup more often than backups take
	duration := time.Since(start)
	if duration > minimumTimeBetweenBackups {
		db.backupWait = duration
	}

	if db.backupFinal {
		// close() is waiting for this in-progress backup; tell it we finished
		// and do not start any more backups.
		db.backupFinal = false
		db.backupMu.Unlock()

		db.backupNotification <- true

		return
	}

	if db.backupQueued {
		db.backupQueued = false
		db.backupMu.Unlock()
		db.backgroundBackup(ctx)
	} else {
		db.backupMu.Unlock()
	}
}

// backupToBackupFile writes a consistent snapshot of the committed database to
// the backup file. It is called by the periodic backup ticker (via
// runBackgroundBackup) and by close()'s final backup. bbolt's read transaction
// already yields a consistent view of committed state, so the PERIODIC path does
// NOT drain in-flight async writes here - that would hold db.wgMutex across a
// (up to) dbRunningTransactionsWaitTime wg.Wait, blocking every new async-write
// registration and serialising the exit hot path. A periodic backup may
// therefore miss the last few in-flight writes (they land in the next backup) -
// fine for a disaster-recovery fallback. close() instead drains the wg BEFORE
// calling this, so a clean shutdown's final backup still captures everything.
func (db *db) backupToBackupFile(ctx context.Context, slowBackups bool) {
	// create the new backup file with temp name
	tmpBackupPath := db.backupPathTmp

	err := db.copyBackup(tmpBackupPath)

	if slowBackups {
		<-time.After(slowBackupTestDelay)
	}

	if err != nil {
		db.handleFailedBackup(ctx, tmpBackupPath, err)

		return
	}

	db.handleSucceededBackup(ctx, tmpBackupPath)
}

// handleFailedBackup logs a failed backup and removes any partial backup file.
func (db *db) handleFailedBackup(ctx context.Context, tmpBackupPath string, err error) {
	clog.Error(ctx, "Database backup failed", "err", err)

	// if it failed, delete any partial file that got made
	errr := os.Remove(tmpBackupPath)
	if errr != nil && !os.IsNotExist(errr) {
		clog.Warn(ctx, "Removing bad database backup file failed", "path", tmpBackupPath, "err", errr)
	}
}

// handleSucceededBackup finalises a successful backup, either uploading it to
// S3 (then removing the temp file) or moving it over any old local backup.
func (db *db) handleSucceededBackup(ctx context.Context, tmpBackupPath string) {
	if db.s3accessor == nil {
		// move it over any old backup
		if errr := os.Rename(tmpBackupPath, db.backupPath); errr != nil {
			clog.Warn(ctx, "Renaming new database backup file failed",
				"source", tmpBackupPath, "dest", db.backupPath, "err", errr)
		}

		return
	}

	// upload to s3 then delete it
	errr := db.s3accessor.UploadFile(tmpBackupPath, db.backupPath, "application/octet-stream")
	if errr != nil {
		clog.Warn(ctx, "Uploading new database backup file to S3 failed",
			"source", tmpBackupPath, "dest", db.backupPath, "err", errr)
	}

	if errr = os.Remove(tmpBackupPath); errr != nil {
		clog.Warn(ctx, "failed to delete temporary backup file after uploading to s3",
			"path", tmpBackupPath, "err", errr)
	}
}

// backup backs up the database to the given writer. Can be called at the same
// time as an active backgroundBackup() or even another backup(). You will get
// a consistent view of the database at the time you call this. NB: this can be
// interrupted by calling db.close().
func (db *db) backup(w io.Writer) error {
	db.RLock()

	if db.closed {
		db.RUnlock()

		return errDBClosed
	}

	db.RUnlock()

	return db.bolt.View(func(tx *bolt.Tx) error {
		_, txErr := tx.WriteTo(w)

		return txErr
	})
}

type lookupDelete struct {
	bucket []byte
	key    []byte
}

func collectLookupDeletes(b *bolt.Bucket, prefix []byte) ([][]byte, []lookupDelete) {
	var (
		reverseKeys [][]byte
		deletes     []lookupDelete
	)

	c := b.Cursor()
	for k, _ := c.Seek(prefix); bytes.HasPrefix(k, prefix); k, _ = c.Next() {
		reverseKeys = append(reverseKeys, append([]byte(nil), k...))

		lookupBucket, lookupKey, ok := parseReverseLookupEntry(k, prefix)
		if !ok {
			continue
		}

		deletes = append(deletes, lookupDelete{
			bucket: append([]byte(nil), lookupBucket...),
			key:    append([]byte(nil), lookupKey...),
		})
	}

	return reverseKeys, deletes
}

func parseReverseLookupEntry(entry, prefix []byte) (lookupBucket []byte, lookupKey []byte, ok bool) {
	rest := entry[len(prefix):]

	idx := bytes.Index(rest, []byte(dbDelimiter))
	if idx <= 0 {
		return nil, nil, false
	}

	lookupKeyStart := idx + len(dbDelimiter)
	if lookupKeyStart >= len(rest) {
		return nil, nil, false
	}

	return rest[:idx], rest[lookupKeyStart:], true
}

func rebuildJobLookupEntries(tx *bolt.Tx, progress *dbUpgradeReporter) error {
	entries, totalProcessed, err := collectReverseLookupRebuildEntries(tx, progress)
	if err != nil {
		return err
	}

	if err = putReverseLookupRebuildEntries(tx, entries, progress, totalProcessed); err != nil {
		return err
	}

	progress.completePhase(internal.DBUpgradeJobLookupState,
		fmt.Sprintf("rebuilt database job lookup index (%d entries processed, %d reverse entries written)",
			totalProcessed, len(entries)),
		totalProcessed)

	return nil
}

func indexedLookupBuckets() [][]byte {
	return [][]byte{bucketRTK, bucketDTK, bucketRDTK}
}

func rebuildDepGroups(tx *bolt.Tx, progress *dbUpgradeReporter) error {
	depGroupBucket := tx.Bucket(bucketDepGroups)

	lookupBucket := tx.Bucket(bucketDTK)
	if depGroupBucket == nil || lookupBucket == nil {
		progress.completePhase(internal.DBUpgradeDepGroupIndexState,
			"rebuilt database dependency-group index (0 entries processed)",
			0)

		return nil
	}

	processed, err := rebuildDepGroupEntries(depGroupBucket, lookupBucket, progress)
	if err != nil {
		return err
	}

	progress.completePhase(internal.DBUpgradeDepGroupIndexState,
		fmt.Sprintf("rebuilt database dependency-group index (%d entries processed)", processed),
		processed)

	return nil
}

func lookupEntryJobKey(lookupKey []byte) []byte {
	idx := bytes.LastIndex(lookupKey, []byte(dbDelimiter))
	if idx == -1 {
		return nil
	}

	jobKeyStart := idx + len(dbDelimiter)
	if jobKeyStart >= len(lookupKey) {
		return nil
	}

	return lookupKey[jobKeyStart:]
}

func reverseLookupEntryKey(jobKey, lookupBucket, lookupKey []byte) []byte {
	key := reverseLookupEntryPrefix(jobKey)
	key = append(key, lookupBucket...)
	key = append(key, dbDelimiter...)
	key = append(key, lookupKey...)

	return key
}

func reverseLookupEntryPrefix(jobKey []byte) []byte {
	prefix := make([]byte, 0, len(jobKey)+len(dbDelimiter))
	prefix = append(prefix, jobKey...)
	prefix = append(prefix, dbDelimiter...)

	return prefix
}

// stripBucketFromS3Path removes the first directory from the given path. If
// there are no directories, returns an error.
func stripBucketFromS3Path(path string) (string, error) {
	if _, after, ok := strings.Cut(path, "/"); ok {
		return after, nil
	}

	return "", Error{Err: ErrS3DBBackupPath}
}
