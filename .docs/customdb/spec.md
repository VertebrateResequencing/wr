# Customdb Storage Engine Specification

## Overview

Replace the manager's bbolt database with a purpose-built store: one
append-only, group-committed log of small typed records for live jobs, the live
state in memory as today, periodic checkpoints, and completed jobs folded in the
background into immutable, compressed history segments with purpose-built
indexes. The owner accepted this design (design D2 in README.md, distinct from
story D2 below) on 2026-10-27; measurements and rationale are in
[README.md](README.md), [requirements.md](requirements.md),
[d2-wal.md](d2-wal.md), [benchmarks.md](benchmarks.md) and
[phase34-compression.md](phase34-compression.md). The `db` methods and their
leaks are in [phase0-prep.md](phase0-prep.md); the throwaway prototype in
[proto/](proto/) is the reference for framing, group commit, the crash test and
compression.

Three phases ship as one PR from branch `customdb-f397b547` (base `develop`):

- Phase 0 puts a `store` interface between the server and bbolt, adds a test
  inspection interface, per-writer stats, a kill -9 crash test and a
  record/replay harness. No behaviour changes.
- Phase 1 implements the live tier on the log (s2-compressed add blocks,
  checkpoints, recovery) with history still in bbolt, filled by a background
  folder that also fills the learned-requirement stats.
- Phase 2 replaces bbolt history with immutable segments and indexes, ships
  backups incrementally, and deletes bbolt.

User-facing behaviour does not change: same commands, flags, outputs, status
answers and config file (minus two removed knobs). wr never special-cases
where the database lives and never requires a fast local disk (design D5
rejected). Design D6 is out. Design D3 (lazy specs) is later, so the format
lets every live job's spec be addressed by file and offset.

## Architecture

### Packages and files

- `jobqueue/wal/` (new package, no jobqueue imports): framing, scanning,
  group-commit writer, block codecs, file naming.
  - `frame.go`, `scan.go`, `writer.go`, `codec.go`, `files.go`, tests beside
    them, `scan_fuzz_test.go`.
- `jobqueue/` (job-aware parts; they need `*Job`):
  - `store.go`: the `store` interface, `storeConfig`, `openStore`.
  - `store_bolt.go`: bbolt-only glue for `*db` (Phase 0-1; deleted in
    Phase 2 with `db.go`, `db_runstate.go`, `writeturns.go`,
    `archivefold.go`, `db_compact.go`, `db_prefetch*.go`, `db_schema.go`;
    `backupCopyWriter` moves to `store_backup.go` and `db_backupsync_*.go`
    becomes `store_backupsync_*.go`). Phase 2 also takes bbolt out of
    `dependency.go` (`txDepReader` and `resolveDependencyChunk` go; the log
    store resolves through its own `depReader` over its in-memory dep-group
    sets) and `reqstat_cache.go` (`putStat` goes; the folder calls
    `invalidate`). `running_dependent.go` loses bbolt in Phase 0 (A1).
    Amended 2026-11-30 (item 2e.1): what the log store shares from the
    deleted files moves by responsibility: the store's errors, constants and
    vocabulary to `store.go`, an add's results and dependent guard to
    `store_add.go`, the run state to `store_runstate.go`, limit-group
    planning to `store_limits.go`, history paging and budgets to
    `store_history_page.go`, learned-requirement samples to
    `reqstat_samples.go`, the conversion's progress reporter to
    `store_convert_progress.go`, `CompactStats` to `store_compact.go`, and
    the converter's bucket names, schema checks, record decoding and run-state
    overlay to `store_convert.go`.
  - `store_stats.go`: per-writer and wait-distribution stats.
  - `store_flat.go`: the flat spec and run-state codec.
  - `store_log.go`: `logStore`, its write path and in-memory indexes.
    Amended 2026-12-04: its change queue moved to `store_log_changes.go`,
    its batched reads of live jobs to `store_log_read.go`, and the steps of
    recovery it ran to `store_recover.go`.
  - `store_records.go`: record types and their encoding.
  - `store_recover.go`, `store_checkpoint.go`, `store_fold.go`.
    Amended 2026-12-07: what a fold writes (`historyFold` and its kin) and
    `inFoldBatches` moved from `store_history_read.go` to `store_fold.go`,
    and the log store's learned-requirement accessors from `store_fold.go`
    to `reqstat_cache.go`.
  - `store_history_bolt.go` (Phase 1 only), `store_history.go` and
    `store_segment.go` (Phase 2). Amended 2026-11-29 (item 2d.1): the
    history queries, which read segments alone, moved from
    `store_history_bolt.go` to `store_history_read.go`.
    Amended 2026-12-07: the footer builder and the sort helpers moved
    from `store_segment.go` to `store_segment_builder.go`, and the
    read-ahead helper `eachInOrder` from `store_history.go` to
    `store_readahead.go`.
  - `store_open.go`: location, lock, version, restore, dev wipe.
    Amended 2026-12-04: restore moved to `store_restore.go`, the dev wipe
    to `store_wipe.go`, store-content classification to `store_content.go`,
    symlink resolution to `store_symlink.go`, durable rename and write
    helpers to `store_fsutil.go`, and wal-part assembly to
    `store_backup_parts.go`.
  - `store_convert.go`: bbolt to store converter.
  - `store_backup.go`: backup locations, `backup -p` archive;
    `store_backup_tick.go`: incremental shipping.
  - `store_export.go`: exported read-only API for developer tools.
  - `store_record.go`: the record/replay wrapper (A5).
    Amended 2026-12-04: the replayer moved to `store_replay.go` and the
    result digest's canonicalisation to `store_record_digest.go`.
  - `store_compact.go`: offline compaction (E6).
  - `store_record_test.go` (record/replay), `store_crash_test.go`,
    `store_inspect_test.go`, `store_bolt_inspect_test.go` (deleted in
    Phase 2).
- `internal/db_upgrade_status.go`: new conversion phase.
- `internal/config.go`, `cmd/conf.go`, `cmd/manager.go`, `cmd/cloud.go`.
- `developers/soak/dbstart/` rewritten; `developers/soak/soakgate.py`
  gains `--source wait` (F4, Phase 1 gate); `developers/soak/bboltexp/` and
  `.docs/reliable2/harness/statinspect/` deleted (Phase 2).

### The store interface

`Server.db` changes type from `*db` to `store`. `openStore` replaces the
`initDB` call in `Serve`. The interface is the 43 methods phase0-prep.md
lists plus the replacements for its leaks, 52 in all, closed as follows:

- The store embeds `depReader` (`depGroupEverSeen`, `depGroupsEverSeen` and
  `checkIfLive`, which comes through it), so dependency resolution on the
  control paths reads through the store.
- `retrieveLimitGroup`, which the server already calls on `*db`, joins the
  interface.
- Change-ahead stays as four methods taking an opaque `*jobChangeAhead`. A
  store may return nil from `prepareJobChange`. The log store's
  `queueJobChangeAhead` with nil records the change afresh; bbolt's makes the
  change to the job and records nothing, as it does today (bbolt returns nil
  only once closed or when it cannot encode the job). Amended 2026-11-30 (phase
  2 pre-gate item 5): with bbolt deleted, no store prepares a change ahead, so
  the seam is gone: `prepareJobChange`, `moveJobChangeAhead`,
  `discardJobChangeAhead` and `jobChangeAhead` are removed, and
  `queueJobChangeAhead` is `queueJobChange(ctx, job, change)`, which makes the
  change and queues its write. The server makes a kick, suspend, resume or
  abandoned reservation's change the same way as before, under the queue's lock.
- `s.db.reqStats.changes`/`.interval` and `db.recSecRound`/`recMBRound`
  become `reqStatChanges`, `setReqStatRefreshInterval` and `setRecRounding`.
- `s.db.rerunGuards.register/release` become `registerRerunGuard` and
  `releaseRerunGuard`. `rerunGuard.keeps`, `rerunGuards.archiving` and
  `Job.archiveOutcome` take `addStored func(member []byte) bool` instead of
  `*bolt.Bucket`. Ordering promise: an archive recorded after a guard registered
  sees it, and `addStored` is true only if the add's first job was committed
  before the archive was recorded (log store: Write path, rerun guard).
- `updateJobRunStateDurableWithin`, `logReserveNotDurable` and
  `setBatchTuning` stay in Phase 0. Phase 1 (C3) removes them and adds
  `reserveRunState` to both stores, leaving 50.
- Writer turns, folding, best-effort batching, backup pacing, prefetch and
  freelist handling stay inside `*db`.

```go
type store interface {
	depReader // depGroupEverSeen, depGroupsEverSeen, checkIfLive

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
	reserveRunState(job *Job) (pendingCommit, error)                  // Phase 1
	updateJobRunStateDurableWithin(job *Job, wait time.Duration) error // Phase 0
	logReserveNotDurable(key string)                                   // Phase 0
	updateJobAfterChangeDurable(job *Job) error
	updateJobAfterExit(ctx context.Context, job *Job, stdo, stde []byte,
		forceStorage bool)
	updateJobAfterExitDurable(job *Job, stdo, stde []byte,
		forceStorage bool) error
	expectJobExitUpdate() func()
	archiveCompletion(key string, job *Job) (archiveOutcome, error)
	prepareJobChange(ctx context.Context, job *Job,
		change func(*Job)) *jobChangeAhead
	queueJobChangeAhead(ctx context.Context, job *Job, ahead *jobChangeAhead,
		change func(*Job))
	moveJobChangeAhead(from, to *Job, ahead *jobChangeAhead) *jobChangeAhead
	discardJobChangeAhead(job *Job, ahead *jobChangeAhead)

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
	setBatchTuning(delay time.Duration, size int) // Phase 0
}

// pendingCommit is one write's durability. done is false while the write
// is not yet durable; err is its result once done. wal.Commit satisfies it.
type pendingCommit interface {
	WaitWithin(d time.Duration) (done bool, err error)
}

type storeKind uint8

const (
	storeKindLog  storeKind = iota // default from Phase 1
	storeKindBolt                  // Phase 0-1 only
)

type storeConfig struct {
	dbFile, dbBkFile, deployment string
	wipeDevDB, forceBackups      bool
	kind                         storeKind
}

func openStore(ctx context.Context, cfg storeConfig) (store, string, error)
```

`ServerConfig` gains unexported `storeKind`, set only by tests. In Phase 0
`openStore` always opens bbolt. Amended 2026-11-30 (phase 2 pre-gate item 5):
with one store kind, `storeKind`, `storeConfig.kind` and
`ServerConfig.storeKind` are removed, and `openStore` always opens the log
store.

### Log format (`jobqueue/wal`)

Frame: `[u32 lenFlags][u32 crc32c(payload)][payload]`, little endian, CRC
Castagnoli. Bit 31 of `lenFlags` marks a block; length is the low 31 bits
and at most 1GiB. A block's payload is `[u8 codec][compressed bytes]`
(codec 1 = s2, 2 = zstd) whose decompressed bytes are a sequence of plain
frames. A block is all or nothing: a block that fails CRC, decompression or
inner framing ends the good data at the block's start, as a torn frame does.
A block's CRC is crc32c over its `lenFlags` (4 bytes, little endian) then
its payload, so a lost or gained bit 31 is damage; a plain frame's CRC
covers its payload only, so A5 recordings keep their format. Records are
never empty: a frame of length 0, plain or inside a block, and a block
that decompresses to nothing are damage, so a zero-filled tail ends the
good data instead of scanning as empty records.

```go
const (
	FrameHeader   = 8
	MaxFrameLen   = 1 << 30
	CodecS2  byte = 1
	CodecZstd byte = 2
)

// Ref addresses one record: the file number, the offset of its outer frame,
// and its index inside that frame (0 for a plain frame). Lazy specs (design
// D3) read a spec through a Ref without a format change.
type Ref struct {
	File uint32
	Off  uint64
	Idx  uint32
}

func AppendFrame(dst, rec []byte) []byte
func AppendBlock(dst []byte, codec byte, frames []byte) ([]byte, error)
func Scan(r io.Reader, fn func(ref Ref, rec []byte) error) (end int64,
	err error) // ref.File is 0; callers set it
func ReadAt(f io.ReaderAt, ref Ref) ([]byte, error)

type Commit struct{ /* durability channel + error */ }

func (c Commit) Wait() error
func (c Commit) WaitWithin(d time.Duration) (done bool, err error)

type Writer struct{ /* one goroutine, one open segment */ }

// ErrClosed is the error of an append made after Close.
var ErrClosed = errors.New("wal: writer closed")

// done, if non-nil, is called by the writer goroutine with the batch's
// result after its sync and before Wait returns. It must not block. After
// Close, done is called with ErrClosed on the caller's goroutine before
// Append returns.
func (w *Writer) Append(rec []byte, done func(error)) (Ref, Commit)
func (w *Writer) AppendBlock(block []byte, n int,
	done func(error)) (Ref, Commit) // pre-built

// AppendBlocks queues blocks together in one segment (rotating first if
// they do not all fit), so they always share one batch.
func (w *Writer) AppendBlocks(blocks [][]byte, ns []int,
	dones []func(error)) ([]Ref, Commit)
func (w *Writer) Rotate() (sealed uint32, err error)
func (w *Writer) Durable() (file uint32, off int64)
func (w *Writer) Stats() WriterStats
func (w *Writer) TakeMaxSync() time.Duration // longest sync since last call

// Close refuses later appends (ErrClosed), then syncs every batch
// already queued, calls its done funcs and closes its channels before it
// returns.
func (w *Writer) Close() error
```

`Append` and `AppendBlock` assign the record's Ref under the writer's mutex,
so Ref order is log order. The writer goroutine takes everything queued, issues
one `write()` and one `fdatasync`, calls the batch's `done` funcs in Ref order,
then closes the batch's channel; no lock is held across the sync (as
`proto/internal/gc`). Segments rotate at `walSegmentSize` (256MiB) on a
record boundary: a batch that would cross it is split, and a record larger
than a segment goes alone into the current one. Rotation makes the new
file's header durable and fsyncs the old file and the directory before any
record is written to the new file. Every file's first
frame is a header written by the writer, `"WRWALHDR"`, u32 previous file number,
u64 previous file's durable end (its size on a normal rotation); `Scan` passes
it to fn like any record and `ParseHeader` recognises it.

Write or sync error:

- Only the failing batch's commits get the error, plus those of any batch
  already queued for the same file: their Refs name the abandoned file, so
  they cannot be written anywhere valid. Batches queued for a later file
  (after a size rotation) are not failed.
- The writer abandons the file (a page cache after a failed fsync cannot be
  trusted: nothing more is written to it), opens the next file number,
  whose header records the abandoned file's last durable end, and carries
  on with later batches. It opens it at once, not when the next batch
  arrives, so the header bounds the abandoned file even if nothing is
  appended again; if that open fails it is retried with the same backoff
  while idle, and `Close` makes a last try.
- If opening, writing or syncing a new file also fails, that batch's
  commits get the error too, and the writer waits a backoff (100ms,
  doubling per consecutive failure, capped at `walRetryCap`, 5s) before
  taking the next batch, which opens a new file. A success resets the
  backoff. A failed open that leaves no file of that number (never
  created, or removed after its header failed) does not spend the number:
  the next open tries it again, still naming the file before it. Only a
  file that is left behind is spent: it holds nothing durable but perhaps
  its header, and the next header skips it, still naming the last file
  opened and that file's durable end, which a spent file whose header never
  became durable could not record. So file numbers never skip one, and
  each file is opened from the one before, even one no batch is for (a
  rotation while none was open). The writer never gives up; the manager
  keeps serving and every failed commit returns its error to its caller,
  as a failed bbolt transaction does today.
- Residual window: if the open after an abandon fails on every try until
  the process dies, `Close`'s last try included, no header bounds the
  abandoned file (unless a spent file's header became durable), and
  recovery treats it as the last file, replaying the failed batch's
  records if they reached the disk. Such an outage fails every write
  meanwhile, as each of those batches' opens fails too. If a crash tears
  the header of the file opened after a spent file whose header is also
  torn, the spent file is neither last nor followed by a whole header, so
  recovery reports `errStoreCorrupt`.
- `onError` is called for every failed batch. The log store's `onError`
  logs `walWriteFailedLogMsg = "wal write failed"` at error at most once a
  minute, with the error and `failures` (count since the last line).

```go
func ParseHeader(rec []byte) (prevFile uint32, prevEnd uint64, ok bool)
func NewWriter(dir string, file uint32, segmentSize int64,
	onError func(error)) (*Writer, error)
```

Tests outside `wal` (C3, C5) hold or fail syncs and shorten `walRetryCap`
through the test-only `wal.SetTestSyncHook(func(path string) error)` and
`wal.SetTestRetryCap(time.Duration)`, each returning a restore func, which
every writer copies at `NewWriter` so changing them never races a running
writer.

Files in the store directory, `NNNNNNNN` being an 8-hex-digit file number
from one counter (max existing + 1 at open). Amended 2026-12-09 (PR review
pass 13, A2): numbers start at `00000001`; a `00000000` name is not the
store's (E2 2026-12-09):

| Name | What |
| --- | --- |
| `VERSION` | `wr-store 1\n` |
| `IDENTITY` | the store's identity, 32 hex digits and `\n` (E4) |
| `NNNNNNNN.wal` | log segment |
| `NNNNNNNN.ckpt` | checkpoint, numbered by its `walFrom` |
| `NNNNNNNN.hist` | sealed history segment (Phase 2) |
| `history.bolt` | bbolt history (Phase 1 only; refused since 2d.1, E1) |
| `*.tmp` | in-progress output, deleted at open |

### Records

Every record payload starts `[u8 type][u64 seq]`. `seq` comes from one
store-wide atomic counter, taken while the job's read lock is held for the
snapshot being encoded, so for one key a higher seq is a later snapshot.
The counter is not persisted on its own; recovery resumes it (Recovery
step 5). Keys are 16 binary bytes (wr's 32-hex md5).

A key has two independent planes, as today's `jobslive` and `jobscomplete`
buckets: live (spec, state, delete, modify) and history (complete). No live
record changes history and a `complete` record changes no live state, so a
key can be complete and live at once, as today after a keep-live archive or
a put-back.

One reducer applies records in memory (the `done` func), at replay and at
checkpoint:

- History: a `complete` record applies only if its seq is higher than the
  key's last applied `complete` seq. One whose key is neither live nor in
  history has no spec to make a history entry of, so it is dropped, as an
  orphan state record is. No archive writes one: an archive of a key not
  live (a lost job removed before its run ended) puts the job's spec record
  before its `complete` record (Archive, below).
- A spec record (add, put-back, modify's new key) makes the key live with
  that spec seq, unless its spec seq is already higher. It drops the key's
  state and std whose last applied seq is below its own and keeps those
  above it, so a state or std record outranks a spec it is later than in
  whichever order the two apply. A spec replacing a live spec moves the key
  in the reverse dep group index from the old spec's dep groups to its own.
  A delete record, an archive's delete or modify's old key removes the key's
  live entry, its state and its std. A modify's old key also leaves the
  reverse dep group index and every rep group's rglookups even if complete
  or not live, as `deleteOldLiveJobs` drops all its lookups
  (`deleteLookupEntriesForJobKey`); a delete keeps a complete key in both,
  as `deleteLiveJobs` does, and a removed deps record keeps a removed key in
  the reverse dep group index whether or not it is complete, as bbolt keeps
  every posting an add wrote until a modify of its key deletes them (Removed
  deps, below). A modify keeping its key drops its rglookups and
  dep groups too, and its block's spec and rglookup add back its new ones;
  its new spec replaces the live one. Both indexes are also kept by key, so
  this costs time in proportion to the key's own rep and dep groups. A
  modify whose new key is an old key modified later in the same call (A to
  B, then B to C) leaves only C live, where bbolt leaves B and C; the
  server never asks for that (`skipForDuplicateKey` skips a modify whose
  new key is queued). In Phase 1 the reducer drops only rglookups not yet
  folded; the folder (D1) deletes the folded ones when it folds the modify,
  and until then queries skip the folded rglookups of a key that a modify
  not yet folded dropped.
- A state or std record applies only if the key is live, its seq is above
  the key's spec seq and above the last applied seq of its kind (state, or
  that std stream; a `complete` record on a keep-live key sets the std seq
  to its own, clearing the std, unless a later std record applied). Else it
  is ignored, as today's orphan drops are
  (`beBatch.applyRunStates`, `storeRunningRerunMarks`,
  `runStateDroppable`). So a best-effort state record or exit block
  snapshotted before an archive, delete or modify but committed after it
  never recreates a live entry or std.
- No tombstone: a re-add's spec seq is taken after the removing block has
  applied and the item left the queue, so it exceeds every seq snapshotted
  from the queued job. A snapshot from a stale `*Job` pointer racing both
  removal and re-add is the window today's key-based live check has too.
  Nor does a removal ever apply before a lower-seq spec, `complete` or
  rglookup record of its key (Write path: claims), nor a state or std
  record before a lower-seq spec record of a put-back or modify making its
  key live (Write path: reviving), so the outcome does not depend on the
  order records apply in.

| Type | Name | Body |
| --- | --- | --- |
| 1 | spec | key, flat spec |
| 2 | state | key, flat run state |
| 3 | delete | key |
| 4 | modify | old key, new key (same block: new spec, new state, std, rglookup) |
| 5 | std | key, u8 out/err, bytes (as `stdo`/`stde` today; empty clears) |
| 6 | env | env key string, blob |
| 7 | limit | group, i64 limit, or removed flag |
| 8 | rglookup | rep group, key (`storeRepGroupLookups`) |
| 9 | complete | key, flat run state (the job's complete record) |
| 10 | depgroup | dep group name, first time it is added |
| 11 | exitstat | key, `jobExitData`'s sample fields (below) |
| 13 | removeddeps | key, the dep groups its removed spec depended on |

- Depgroup: today's `depgroups` bucket (dep groups ever added, never
  removed). An add block carries one per dep group not yet in the store's
  ever-seen set, so `depGroupEverSeen` stays true after every member is
  deleted. Checkpoints carry the whole set; conversion writes one per
  `depgroups` entry, or, when that bucket is absent, one per distinct dep
  group in `depgroupToKey` (as `initDB`'s `rebuildDepGroups` back-fills).
- Exitstat: the exit marker. Every exit op (each `writeReleasedJob` call:
  release, bury and a replaced lost end state alike) writes exactly one in
  its block, holding the fields `newJobExitData` captures today: req group,
  fail reason, PeakRAM, `lastRunReqs().RAM`, PeakDisk and secs. Nothing
  else writes one; replay ignores it for live state. FailReason survives on
  the job after an exit (cleared only by completion and `resetRunLocked`),
  so later state records (kick, `wr mod`, delay changes) carry it too; they
  are never sampled.
- Removed deps: `deleteLiveJobs`'s block holds one after the delete record
  of each key whose live spec depends on dep groups
  (`Dependencies.DepGroups()`), naming them. It puts the key in the reverse
  dep group index under them, and the folder folds it into history's reverse
  dep group postings (D2), so that once the key is complete, by an archive
  before the removal or by the same command added again with other
  dependencies, an add of a member of one of them puts it back, as bbolt's
  `reverseDepgroupToKey` postings, which an add writes and only a modify
  deletes, do. A spec record leaves the index once a later spec of its key
  replaces it or its key is removed, and a checkpoint holds the specs of live
  keys and of completions not yet folded alone, so without it a removed
  key's postings were lost by a checkpoint and a restart (until 2026-11-27:
  `.docs/customdb/phases/incidentals.md`, the 2b.2 entry on two differences
  from bbolt). The bbolt store's `deleteLiveJobs` deletes no posting, so a
  converted store keeps the postings bbolt held.
- Learned-requirement samples are history (Phase 1: `history.bolt`'s
  `jobRAM`, `jobDisk`, `jobSecs`, read as bbolt's are when the cache loads a
  req group; Phase 2: segment footers, loaded into memory at open, and the
  samples of the open segment, published as each fold adds them), extended
  by the folder from `complete` records (as
  `putJobStats`) and exitstat records (as `updateFailStat`, including
  `shouldRecordHighPeakRAMStat`) only.

- Flat spec: every field `encodeJob` persists today that the flat run state
  does not; these are fixed from the add until a modify or put-back writes a
  new spec. Strings and string slices are length-prefixed; Dependencies,
  Behaviours and MountConfigs are one embedded Binc blob, present only when
  one of them is non-nil (as `proto/internal/flat`, but keeping Binc's nil
  versus empty). First byte is the spec codec version (1).
- Flat run state (`logRunState`): every `jobRunState` field plus the
  persisted fields that a transition changes after the add without writing a
  new spec: UntilBuried (release, bury, kick, lost-job refresh),
  FailBumpsCleared, ModifiedReqs and FailedRunReqs (release and bury),
  WaitingForDepGroups (dependency resolution), and ReleasedBy (a runner's
  own release or bury, and the manager's release of that runner's later run,
  which drops it; see `handleReportAlreadyApplied`).
  bbolt writes the whole job on exits and kicks, so these survive a restart
  today; carrying them in every state record keeps that. `jobRunState`
  itself is unchanged, since bbolt's run-state records are its Binc encoding.
  Variable length, first byte version: 1, or 2 for a record that ends with a
  non-empty ReleasedBy (a count, then 16 bytes per client ID).
- Archive (`archiveCompletion`, as `archiveJobTx`): one block of, if the
  key is not live, the job's spec record, then a `complete` record holding
  `recordCompleteTx`'s complete record (for a keep-live archive,
  `rerunRecords`' complete record), then a `delete` record, or for a
  keep-live archive a state record of `rerunRecords`' live record. A
  history entry is a `complete` record plus the key's spec record current
  when it applies; a later `complete` record for the key replaces it, as
  today's `jobscomplete` Put does. Nothing removes a history entry:
  put-backs (`storeLiveForRerun`, `putBackArchivedDependentsTx`, archived
  dependents `retrieveDependentJobs` resurrects), `deleteLiveJobs` and
  re-adds touch only the live plane.
- Every multi-record operation (an add, a delete, a modify, an archive, a
  rerun put-back, an exit) is one s2 block (an add, delete, modify or rerun
  put-back over the block size limit is several, split only between jobs
  and appended together with `AppendBlocks`), built and compressed by the
  calling goroutine before `AppendBlock` or `AppendBlocks`. Single state
  records are plain frames; the writer never compresses.
- Std follows today's lifecycle (`updateStd`, `recordCompleteTx`,
  `deleteOldLiveJobs`/`jobStd.restore`). Every exit's block is its state record,
  its exitstat record and a std record per stream: the new bytes if the exit
  failed or storage is forced, else empty, which clears earlier std. Replay
  drops a key's std on a `complete` record, a delete record or a modify
  record's old key. A modify's block carries the old key's std to the new key
  as std records holding its bytes, as `jobStd.restore` does, so a modify
  keeping its key keeps its std too.

### Write path

- Durable waits are `Commit.Wait` on the record's batch. The rules for what
  waits are today's (requirements.md "Write kinds"): adds, start, archive,
  release, bury, delete, modify, limits, rerun marks wait; best-effort
  changes do not.
- `close` makes every record appended before it durable. `logStore`'s
  appends check a closed flag under a read lock, held until
  `Writer.Append` returns, that `close` takes for writing to set it, so
  an append after `close` gets `errDBClosed` (a reserve gets a handle
  whose `WaitWithin` returns it) and never reaches the writer;
  `wal.ErrClosed` is the writer's own guard and never reaches a caller.
  Then `Writer.Close` syncs every queued batch and calls its `done` funcs
  before returning. So a best-effort change queued before
  `close()` is recovered with its latest state, as today's best-effort
  writer drains on close (`TestStoreCloseDrainsWrites`).
- `queueJobChange` (`queueJobChangeAhead` until the 2026-11-30 amendment above),
  which the server calls with its queue locked, only makes the change and takes
  its state record's seq and run state there. One goroutine at a time
  (`logChangeQueue`) encodes and appends the record afterwards, and `close`
  waits for it before it sets the closed flag, so such a change is durable after
  `close` too. Every other write first appends the changes queued before it, so
  a write made after a change is durable no earlier than the change. A panic
  appending one is logged and loses only that record, as a failed write does.
  Amended 2026-12-09 (PR review pass 23, A1): after waiting for the drain,
  `close` takes `closeMu`'s write lock and calls `closeChanges`, which in one
  hold of the queue's lock sets the closed flag and takes the records still
  queued, then appends them (`appendChanges`). So a change pushed after the
  drain finished but before the flag was set (a server queue callback can
  change a job as the store closes) is durable after `close` too, and a push
  after the flag was set is failed by the drain it starts, which finds the
  store closed.
- Reservation (C3): wait at most `reserveDurableWait()`
  (`min(10s, ClientMinRequestTimeout/4)`, today's bound); on timeout or any
  error, return the job to the ready queue, record a release state record
  (not waited for) and answer "no job". The release takes a higher seq than
  the reserve, so recovery never sees a job handed out before its reservation is
  durable. A crash after the reserve is durable but before the release is
  recovers the job as reserved by a runner that never had it; it is not run
  twice and spends no retry. A record without Host/Pid recovers straight to
  ready. Otherwise `releaseRunsMovedOnFrom` (`moved_on_runner.go`) normally
  releases it when that runner reserves its next job; failing that, TTR
  expiry and confirm-dead release it. Only a live runner that never
  reserves again parks it until `ServerTimings.LostRunnerBackstop` (1h),
  which kills the runner and so depends on the farm forced command.
  Waiting for the release would put the stall back on the reserve handler,
  so it is not waited for.
- `beSeq`, run-state overlays, change-versus-exit skipping and writer turns
  do not exist in `logStore`. `expectJobExitUpdate` keeps its contract:
  `retrieveJobStd` waits for exit updates expected or in flight.
- In-memory state reflects a record only once its commit succeeds. Every
  append passes a `done` func that, on nil, applies the record to the
  in-memory state below with the replay reducer (Records: seq rules and
  orphan drops, so apply order does not matter); on error it does
  nothing. So a failed batch leaves no live key, overlay entry, std, env,
  limit, dep group or Ref behind, and its Refs are never reachable;
  nothing reads them. A caller that waits sees its record applied when
  `Wait` returns nil.
- Keys of an add in flight sit in a pending set; a concurrent add that
  meets a pending key waits for that add's commit, then dedups against the
  result.
- Claims. Every write of a key's spec, rglookup or removal puts the key in the
  pending set (claims it) from before it decides until it has applied: an add
  (its jobs' keys, and each archived dependent it puts back), a delete, a modify
  (old and new keys), an archive, `storeLiveForRerun` and
  `storeRepGroupLookups`. So each decides and takes its seqs after any other of
  them has applied. A write waits for each holder of a key it needs with none of
  its own claimed; an add finding a dependent's key claimed releases its claim
  and plans again claiming that key with the rest, so no write waits holding a
  claim. A guarded add's put-backs (Rerun guard, below) claim nothing: they
  decide, take their seqs and append under `guardMu`, and rely on deletes,
  modifies and archives doing so too, so whichever appends first applies first
  (it has its Refs by then, and its batch is durable first). An add, which does
  not take `guardMu` unless guarded, is ordered with them by noting as re-added
  each key it re-adds that is complete and not live (Reviving, below), so such a
  put-back never writes the archived spec over a re-add it decided after. So no
  removal applies before a lower-seq spec, `complete` or rglookup record of its
  key. An archive decides its outcome and takes its seqs under the job's read
  lock, so a rerun mark set after the decision is followed by a put-back
  (`storeLiveForRerun`) with later seqs, which waits for the archive's claim,
  and the job is live after both, as with bbolt's archive, which decides and
  writes in one transaction.
- Reviving. A write making a key live that the server already knows (a modify's
  new key, which the server rekeys its queue to before the modify, and every
  put-back: `storeLiveForRerun`, an add's archived dependents and a guarded
  add's at-risk keys) notes the key as reviving, under `logStore.stateMu`, from
  before it takes its seqs until its write has applied or failed. A guarded add
  unnotes its keys then, not when it releases its claim, as it may go on to wait
  for deferred put-backs; every other such write releases its claim once its
  write has finished. A transition or exit of a reviving key waits, holding
  neither the job's lock nor `stateMu`, then takes its seqs, so its records are
  later than the write's spec and apply after it, as replay applies them,
  instead of being dropped as orphans for meeting the key not yet live. It looks
  again after each wait, as another write may be reviving the key by then. An
  add's put-back skips a key that is live, as bbolt's second transaction sees
  the first's put-back live. An add re-adding a key that is complete and not
  live (only an add that does not skip complete jobs can) notes the key as
  re-added, under `stateMu` as it decides on it, until its write has applied or
  failed, and released as its reviving keys are. A put-back treats a re-added
  key as one another write is reviving (below), so a guarded add's put-back,
  which claims nothing, decides on it only once the re-add has finished, and
  skips it, as bbolt's transaction after the re-add's sees it live, rather than
  deciding while the re-add is appended but not applied and writing the archived
  spec over it with later seqs. A transition or exit does not wait for a
  re-added key: the add notes keys part way through planning its jobs and then
  waits for state records of the rest, so a transition of several keys
  (`storeRunningRerunMarks`) holding a state record of one in flight while it
  waited for another to be re-added would deadlock with it. `storeLiveForRerun`
  puts its keys back unconditionally, as bbolt's does: its seqs are higher than
  those of any put-back of the key already decided, so its records win in
  whichever order the two apply. A put-back meeting a key another write is
  reviving decides again once that write has finished: so an add's claimed
  put-back and a guarded add's put-back of one key never both put it back, yet
  if the reviving write fails, leaving no effect, the key is still put back, as
  bbolt's serial transactions would. An add's claimed put-back waits for it
  there, holding its claim: with the key claimed, only a guarded add's put-back
  can be reviving it, and that is appended or about to be. A guarded add defers
  the key instead: it appends its block without it, and once that block has
  finished it waits, decides again under `guardMu` and appends any put-backs in
  a further block before it returns, deferring again a key another write is
  reviving by then. If its first block fails, it returns that error without
  waiting. If the further block fails, the add returns that error with its first
  block stored and applied: its jobs are live, and the dependent is neither put
  back nor reported put back. The server then has the jobs stored but not queued
  until a retried add or a restart, as bbolt's chunked adds
  (`storeNewJobDataChunked`) can leave earlier chunks stored when a later one
  fails. A crash between the two blocks likewise leaves the add stored without
  the deferred put-back, as a crash leaves a prefix of a multi-block add (C2):
  the add has not returned, and the user's retried add puts the dependent back
  as any add of a member does. No wait deadlocks: a waiting transition or exit
  is not yet in the in-flight state set, so no add waits for it; a reviving
  write, once noted, waits only for appended batches and brief locks, never for
  a claim or a state record (an add waits for state records only while planning
  its jobs, before it notes any key reviving); only a put-back waits for a
  re-added key, and since the re-add holds the key's claim, that is a guarded
  add's, which waits only once its own block has finished, holding no lock or
  note but its claim, and the re-add never waits for a claim while holding one,
  so nothing the re-add waits for waits for it; and a guarded add waits for a
  reviving write only once its own block has finished, with none of its keys
  still noted, so two guarded adds each reviving a key the other must decide on
  both go on.
- An add deciding the 260929 rule for a key with a state record appended
  but not finished (a transition or an exit) waits for it, then decides on
  the result. It decides and takes its seqs under `logStore.stateMu`,
  which each transition and exit also holds while taking its records'
  seqs and noting its state record as in flight, so a state record the add did
  not wait for has a later seq than the add's spec, and outranks it even
  if it is durable and applied first. Each put-back (an add's archived
  dependent, or a guarded add's at-risk key) likewise decides and takes its
  seqs under `stateMu`: a key that is live by then (another add re-added
  it) is not put back, and an add's archived dependent found live is
  returned as a live dependent to update instead. A put-back need not wait
  for a state record in flight: a key not live has none but a stale one,
  which the put-back's later spec drops.
- Rerun guard. bbolt gets it right because transactions are serial; the
  log store gets the same from `logStore.guardMu` and one rule: never decide
  on a peer that is appended but not committed; wait for its `Commit`, then
  decide again.
  - `guardMu` is held by `registerRerunGuard`, by each archive from
    `rerunGuards.archiving` through building its block and `AppendBlock`,
    and by a guarded add whose guard has dependents from `atRiskKeys`
    through building its block (spec, state and put-back records) and
    `AppendBlock`. Seq order therefore equals decision order. Waits are
    made with `guardMu` released.
  - Amended 2026-12-09 (PR review pass 23, A1): a guarded add builds its
    jobs' spec and state records, and takes their seqs, earlier, under
    `stateMu` (`planAdd`, `planAddJob`). Under `guardMu`
    (`appendGuardedAdd`) it only waits for at-risk archives
    (`awaitAtRisk`), decides and builds its put-back records, taking their
    seqs, and appends. `guardMu` is also held by each delete and modify
    from building its block through appending it (`appendRemoval`), and
    by each further block of `putBackDeferred`, which appends through
    `appendGuardedAdd`, as the Claims bullet above says.
  - `inFlight` maps the key of each archive appended under `guardMu` to its
    `Commit`; `registerRerunGuard` seeds the new guard's archived set with
    those whose `WaitWithin(0)` is not done (bbolt's `scanKeys`). Entries
    found done are dropped; `done` funcs never take `guardMu`.
  - Archive: if a guard has the key as a dependent and its add's `Commit`
    (set under `guardMu` at its `AppendBlock`) is not done, wait for it.
    `addStored(member)` is then "member is live in memory" (committed).
  - Guarded add: if an at-risk key is in `inFlight` and not done, wait for
    it. A key is put back only if not live in memory.
  - Add commit fails: the archive that waited finds the member not live,
    notes the key and archives normally; nothing is put back, as when
    bbolt rolls back a failed add. The add returns the error (Errors); the
    user's retried add reruns the dependent as any add of a member does.
  - Amended 2026-12-09 (PR review pass 22, A1): `inFlight` maps each
    archive's key to a channel closed once that archive settles, not to its
    `Commit`. `writeArchive` sets the entry under `guardMu`;
    `settleArchive`, run from `archiveCompletion`'s defer after the
    archive's commit wait has returned (success or failure), deletes the
    entry under `guardMu` and closes the channel. `registerRerunGuard`
    seeds the new guard's archived set with every entry in `inFlight`, with
    no `WaitWithin(0)` check. A guarded add's `awaitAtRisk` waits, with
    `guardMu` released, for the channel of any at-risk key in `inFlight`,
    then decides again. Settling comes no earlier than the `Commit`, so this
    is the more conservative form of the rule above.

### In-memory state of `logStore`

Per live key: spec seq and last applied state and std seqs, Ref of its spec
record, Ref of its last state record, its rep group, dep groups and reverse dep
groups (index membership, kept by dep group and by key). Plus: envs (blob by
key), limits, dep groups ever seen, std Refs by key, learned-requirement samples
per req group (sorted slices; Phase 2 only, as Phase 1 reads them from
`history.bolt`), history key index (with each key's last applied `complete` seq:
Phase 1 reads it from `history.bolt`'s `completeSeq` bucket, Phase 2 from the
record its Ref points to; in Phase 2 a map holds only the keys of
`history.bolt` and of the overlay, which leave it once a segment's key index,
sealed or the open segment's, holds them; since 2026-11-29, item 2d.1, no
Phase 2 store has `history.bolt`, so the map holds the overlay's keys alone),
history overlay (completions not
yet folded: key to spec Ref, `complete` record Ref, rep group and EndTime,
and, until each folds, the entries a later `complete` of their key replaced,
so that the folder pairs every `complete` with the spec it applied with
whenever it reads it; rglookups
not yet folded, by rep group and by key, and their rep groups, each with the Ref
of its latest rglookup, dropped once F passes that Ref (not its seq, as records
can reach the log out of seq order) and kept when a modify drops the rglookup,
as `repgroups` keeps them; and each rep group's latest EndTime among them, kept
until a fold commits one as late, as `repgroupEndTime` keeps it), the keys whose
folded rglookups a modify not yet folded dropped (each with that modify's seq),
and the folded position F that decides which `complete`, rglookup and modify
records the in-memory state leaves to history (Folder and history), with the
folded position of the last fold that has dropped what it folded from the
overlay, where a checkpoint's backlog starts (Checkpoints, step 2). Live `*Job`
values are never held by the store; methods that return live jobs decode them
through their Refs.

### Recovery

Recovery takes no lock: its caller already holds `dbFile + ".lock"` (C7),
whether `openStore` (including E2's recovery of `.restoring`), E6 compact,
`ReadStore` or `ExportStore`.

1. Check `VERSION`, delete `*.tmp` but the open history segment's (step 3)
   and any `SOURCE` (E1). Amended 2026-12-04: only a store's `.tmp` files,
   by E2's 2026-12-04 rule, are deleted, and of those named `.hist.tmp`
   only an `NNNNNNNN.hist.tmp` is a segment's (step 3); any other `.tmp`
   file, `x.hist.tmp` included, is left and named in a warning.
   Amended 2026-12-05 (PR review pass 5, A5): the `backup-stage.tmp`
   directory a backup tick downloads into (E2) is deleted with all in it;
   otherwise only regular files are deleted: a directory or symbolic link
   with a `.tmp` name, or named `SOURCE`, is left and named in a warning.
   Amended 2026-12-05 (PR review pass 6, A3): before anything in the
   store directory is read or changed, even `VERSION`, an entry under a
   name a store writes that is not a regular file fails the open, naming
   every such entry under `dbFile` as configured, saying they were left
   untouched and to move them aside (and, for a manager start, to start
   wr again). A dangling symbolic link at `VERSION` counts too: compact
   and `ReadStore` give this error, not "has no `VERSION`".
   The names are the wal files and their parts, `.ckpt`, sealed `.hist`,
   `NNNNNNNN.hist.tmp`, `VERSION`, `IDENTITY`, `backup-cuts`,
   `backup-merged` (amended 2026-12-07, E6), `SOURCE` and `history.bolt`,
   and the `.tmp` of each that recovery deletes. The
   `backup-stage.tmp` directory (E2) is not a name a store file uses, so
   it is never refused, and recovery removes it. The error is not
   `errStoreCorrupt`, so E2 restores nothing over it, and nothing is
   warned of as left first: the warning above names only `.tmp` entries
   under names no store writes. Every user of recovery (`openStore`, E2's
   `.restoring`, E6 compact, `ReadStore`, `ExportStore`) checks this,
   so later steps take each such name for a regular file. Before this, a
   symbolic link at a store file's name was opened through, or its wal
   file taken for damage (`errStoreCorrupt`, which E2 restores over), and
   a directory failed the open with `EISDIR`.
   This replaces the A5 amendment for a `.tmp` or `SOURCE` under a store's
   name, which is now refused rather than warned of. A directory backup is
   held to the same rule by a store's first tick, every restore, and each
   later tick's reads, writes and deletes (E2, amended 2026-12-05, PR
   review pass 6, backup names).
2. Load the newest checkpoint with a valid trailer, decoding blocks with 8
   concurrent readers and applying them in file order, since a block can
   hold a key's state record and an earlier block its spec.
   Amended 2026-12-05 (PR review pass 5, A2): only evidence of damage
   makes a checkpoint invalid or `errStoreCorrupt`: a frame that is not
   whole and undamaged (`wal.ErrBadRef`: a CRC mismatch, a bad length, or
   a frame the file ends inside), a wrong length or magic, or a record
   that does not parse. An error reading a file, such as `EIO` or
   `ESTALE`, is returned as it is, here and in every other step, so the
   open fails as `ErrDBUnreadable` (E2) with the store untouched. Before
   this, a read error of the newest checkpoint was taken for a torn
   trailer or a corrupt block, and E2 restored the backup over a healthy
   store, losing every write since the backup.
3. Open history and read its durable folded position F (file, offset):
   the open segment's last commit's, else the last sealed segment's, else
   `history.bolt`'s (Phase 1; in Phase 2, since item 2d.1, the log's start).
   The open segment is `NNNNNNNN.hist.tmp` numbered after the last sealed
   segment (any other `NNNNNNNN.hist.tmp` is deleted): its frames
   are read in order, a block's CRC checked but its records not read, up to
   the last whole fold frame that follows only whole frames, whose footer
   changes rebuild what memory holds of its footer; the file is cut there,
   so a fold whose commit a crash cut short is folded again from the log,
   and removed if it holds no fold frame.
   Amended 2026-12-09 (PR review pass 13, A2): "any other
   `NNNNNNNN.hist.tmp`" means one of a name wr writes. Numbers start at
   `00000001`, so `00000000.hist.tmp`, like any `00000000` name, is not
   the store's and is left (E2 2026-12-09).
   This happens before step 2 applies the checkpoint, so that the records
   of its backlog (Checkpoints, step 3) at or after F rebuild the overlay
   as the wal records they copy would. Then scan every wal file from the
   checkpoint's `walFrom` in file order. Live records are applied to live
   state; `complete` and rglookup records at or after F rebuild the
   overlay. An F before both `walFrom` and the checkpoint's `histFrom` is
   `errStoreCorrupt`: the records between are gone.
   Amended 2026-12-05 (PR review pass 6, A3): only a regular file is a
   segment's `.tmp`. Anything else at the open segment's name fails the
   open (step 1). A segment's `.tmp` is never created, truncated or
   written through a directory, symbolic link or other non-regular file,
   by the folder or by E6 compact: either fails naming it and leaves it.
   A regular file there is written over, as a create that failed before
   its first commit can leave one.
   Amended 2026-12-06 (PR review pass 7, A2): the same holds for every
   file the store creates or truncates, in its directory or one wr made
   for it: a checkpoint's `.ckpt.tmp` (Checkpoints, step 3), the `.tmp`
   of `VERSION`, `IDENTITY`, `backup-cuts`, `backup-merged` and a
   conversion's `SOURCE`, a
   conversion's checkpoint, a wal file a restore assembles from parts in
   `.restoring` (E2), and a file a backup's download makes in the store
   directory, `.restoring` or `backup-stage.tmp`. Each is opened through
   one helper (`openStoreFile`), which looks (`Lstat`) and then opens
   without following a link (`O_NOFOLLOW`); minio writes an S3 download,
   staging it and renaming it into place, so that download only looks.
   Something other than a regular file there, such as one put there after
   the open's check, fails with `errStoreNameTaken` naming it, and is left
   as it is, with nothing written through it and no cleanup removing it.
   Before this, a symbolic link at a checkpoint's `.tmp` was written
   through, overwriting the file it pointed to, renamed into place as the
   `.ckpt`, and the wal files below the cut deleted, leaving a store the
   next open refused.
   The wal writer creates its files `O_EXCL`, which already fails on any
   entry there, and the lock file beside `dbFile` is never written.
   Recovery opens each wal file it replays, which step 4 may truncate,
   through the same helper. Amended 2026-12-06 (PR review pass 8, A1),
   as a general rule: every error that leaves the store, from recovery,
   from any method of the store, from the commit a reservation returns
   when it is waited on, from a background fold, seal, checkpoint, wal
   write or backup tick (in its log line), from E6 compact and from
   `ReadStore` and `ExportStore`, names the store directory and each
   file in it under `dbFile` as configured, not the target of a
   symbolic link at it, wherever its message gives the path: a refusal
   of a non-regular entry, an `*fs.PathError` (an open, read, sync,
   stat or remove of it) and either path of an `*os.LinkError` (a
   rename), even within a wrapped or joined error, keeping what
   `errors.Is` and `errors.As` find; and a message the store itself
   formats naming such a path or `dbFile`, such as that of a malformed
   `backup-cuts` or `backup-merged` or a conversion's, names it as
   configured too. Only the
   path-carrying errors' own messages are rewritten, so no other text
   changes, and a path outside the store directory keeps its real path,
   even one whose name starts with the directory's: a restore's
   `<dbFile>.restoring`, a conversion's `.bolt-pre-` file and the
   leftovers beside a linked `dbFile` (E2), as ruled for leftovers. The
   refusal of a `.corrupt` beside a `dbFile` that is not a directory
   names `dbFile` as configured and the `.corrupt` by its real path, at
   a start and in E6 compact, and advises starting wr again only at a
   manager start. The error of a manager start's whole open path, the
   following of a link at `dbFile`, a development wipe, conversion and
   restore included, names every path in the store, and `dbFile` itself,
   as configured, however deep its cause; an error looking at a link's
   target names `dbFile`, as opening `dbFile` through the link would.
   Errors that already name a wal file or checkpoint by number (step 4)
   keep doing so. An unlinked `dbFile`'s messages are unchanged, but for
   two: E6 compact's refusal of a `.corrupt` beside a `dbFile` that is
   not a directory no longer advises starting wr again; and an error
   reading an old bbolt backup that a restore downloaded from S3 names
   the backup's key, its configured source, not the download in
   `.restoring`. A rename into place after a guarded open (a
   checkpoint's `.ckpt.tmp` to `.ckpt`, a
   durable write's `.tmp`, the seal's and compaction's segment renames)
   moves whatever is then at the `.tmp` name: an entry swapped in between
   the open and the rename is renamed into place, never written through, and
   the next open refuses it. That window, like a link swapped in between
   the look and the open, is accepted.
4. Damage rules over that range: a file followed by another is valid up to
   the `prevEnd` of the first later file with a whole header, if that
   header names it; if it names an earlier file, it skips this one as spent
   (B2), which holds nothing durable and is truncated to empty; a later
   header naming a file after it is `errStoreCorrupt`. Bytes beyond that
   end are an abandoned or torn tail and are truncated (logged at warn
   with the byte count), as is a torn or corrupt tail of the last file. A
   file that no later whole header bounds is valid up to its first damage,
   as the last file is. A last file whose header is torn holds nothing
   durable (no record is written before its header is durable), so it is
   removed (logged at warn with its size), and the file before it is then
   the last file, valid up to its first damage. A torn header is shorter
   than a whole one, all zeros, or whole-length and failing its CRC, and
   is followed by nothing or only zeros; one followed by any non-zero
   byte past a header's length is damage, as a crash cannot write after a
   header that is not durable. A first frame whose length is neither a
   header's nor zero is a wrong header, whole or torn, in any file. Damage
   before `prevEnd`, a missing file number, a wrong header in any file, a
   missing header in any other file not skipped as spent, a damaged header
   with a non-zero byte after it, or no valid checkpoint is
   `errStoreCorrupt`. With no checkpoint the log starts at file 1: only a
   checkpoint deletes wal files, and a store with none starts its first
   writer at file 1, even after recovery removes a torn file 1, whose
   number the writer reuses. So a first file after 1 is a missing file
   number, whatever its header names (amended 2026-12-04: the header is
   not the test, as the writer names no earlier file when none is below
   it), and a checkpoint's merge with no previous checkpoint refuses one
   too. Damage that leaves the log's valid end before F (A4 test 2's
   random cut can) loses records whose completions history holds.
   A key whose spec, state and std records all precede its completion in
   history or the overlay is not live: an archive follows its `complete`
   record with a delete, or, to run the job again, a state record, so its
   delete was cut. None then recovers both complete and live. F is moved
   back to the log's end, durably (Phase 1: in `history.bolt` `meta`; Phase
   2: by sealing the open segment, or an empty one if there is none, as
   covering the log to its end, as a sealed segment is never changed), so
   later writes are folded rather than taken for folded. The log's end is
   never before the checkpoint's `walFrom` file, as the scan starts there and
   that file must exist; if it is removed as a last file with a torn header,
   the log ends at its start. A last file with a torn header is removed only
   once F is no longer past the log's end, so a crash between leaves F at the
   removed file's start. A missing `walFrom` file is then not
   `errStoreCorrupt` when no wal file from it on exists and F is at its start,
   or before it with the removal noted in `backup-cuts` (a cut at 0) (logged
   at warn): the log ends there, and the writer makes that file next.
   Amended 2026-12-09 (PR review pass 22, A2): the note is required with F at
   the start too, so a missing `walFrom` file is not `errStoreCorrupt` only
   when no wal file from it on exists, F is not past its start, and
   `backup-cuts` notes it removed as torn (a cut at 0). Recovery notes that cut
   durably before it reports a file torn, so before it removes it, whatever F
   is; `walFrom` is made durable before a checkpoint names it and before a
   conversion publishes the store; and only a checkpoint deletes wal files,
   those below its `walFrom`. So a `walFrom` missing with no note was lost,
   with the writes it held. Before this, F at the start needed no note, and F
   is there after a conversion and after a fold that read a checkpoint's whole
   backlog, so a store that had lost every wal file from `walFrom` on opened
   with only the checkpoint's state, losing every write since it, and the
   warning said a torn header was removed.
   Amended 2026-12-09 (PR review pass 23, A2): the note excuses the missing
   file only until the writer makes it again. Only a backup tick deletes
   `backup-cuts`, and a store with no backup never makes one. So an open that
   serves writes (a manager start, and E2's recovery of `.restoring`) whose
   `backup-cuts` notes the checkpoint's `walFrom` removed as torn makes a
   checkpoint before it serves, once the writer has made `walFrom` again, so
   the checkpoint's `walFrom` moves past the noted file. This holds whether its own recovery removed the file or
   an earlier `ReadStore` or `ExportStore` open did, as those make no
   checkpoint, write no records, and leave the note for the next open. A
   compaction makes a checkpoint anyway. The note itself stays until a backup
   tick, which needs it to replace the backup's torn parts. Before this, the
   note excused `walFrom` going missing at any later open: a reopen after the
   removal wrote acknowledged jobs into the remade `walFrom`, and losing it
   before a newer checkpoint opened silently without those jobs.
   Amended 2026-12-10 (PR review pass 24, A1): that checkpoint failing fails
   the open only while `backup-cuts` still notes the newest checkpoint's
   `walFrom` removed as torn, as when it failed before publishing. One that
   failed after publishing, so that `walFrom` moved past the noted file (its
   Refs left unswapped, or a file it made redundant not deleted), is logged
   as the checkpointer logs a failed checkpoint, and the store is served.
   Before this, any failure failed the open with an error that did not
   mention the torn file, though the note no longer applied, and the next
   start succeeded.
   Amended 2026-12-05 (PR review pass 6, A2): with no checkpoint and no
   wal file at all, F past file 1's start is a missing file number, so
   `errStoreCorrupt`: history folded records of a file 1 that is gone,
   which held the specs of jobs still live. Before this, the log's end
   was taken as the log's start, F was moved back to it, and the store
   opened with every live job gone. F at or before file 1's start opens,
   and the log ends at file 1's start, which the writer makes next: a new
   store, one a crash left before its first wal file, and one whose
   recovery removed a torn file 1 (moving F back to its start first) and
   closed before the writer made it again. No other state has neither a
   checkpoint nor a wal file: conversion and a self-contained backup always
   hold a checkpoint, and an incremental backup with none ships a part of
   file 1 (its header is durable from the writer's start) in the tick
   that ships `VERSION`, before it, and drops no part of a wal file until
   it holds a checkpoint.
   Amended 2026-12-06 (PR review pass 7, A2): recovery's corruption
   errors name a wal file or checkpoint by its number, as the missing-file
   and wrong-header errors already did, and the store as `dbFile` as
   configured, not the target of a symbolic link at it: "no checkpoint in
   `<dbFile>` has a valid trailer", "wal file `NNNNNNNN` is damaged at
   ..., before its durable end ...", "has no header" and "starts with a
   damaged header, followed by N bytes". The warnings of a truncated tail,
   a removed torn file, an absent `walFrom` file and a `.tmp` left
   (step 1) name the file or directory under `dbFile` as configured.
   Before this, these named the link's target (E2 amendment 2026-11-29).
5. Set the seq counter to 1 + the maximum seq seen in the checkpoint
   header, the scanned wal records and history (Phase 1: `history.bolt`
   `meta`'s highest folded `complete` seq; Phase 2: the highest in the
   segment footers and the open segment's fold frames), so a record
   written after the restart outranks every record for a carried-over key.
   Restore (E2) and compact (E6) keep every record's seq and reach the
   counter only through this step.
6. Return live jobs (spec + latest state), as `recoverIncompleteJobs` does.

Wal deletion rule (the only one): a wal file is deleted only when it is
below the newest checkpoint's `walFrom`, whose backlog holds what history
has yet to fold of it, however far the folder trails, only when no reader
holds it (the folder, reading the log or a backlog, is one), and, while
incremental backup runs, only once the backup has shipped all its bytes
(else a backup still needing the file keeps a torn copy).

### Checkpoints

Every `checkpointInterval` (5 min) or `checkpointLogBytes` (256MiB of wal
since the last), and never sooner after the previous one ended than it took:

1. Rotate the writer; the sealed file number + 1 is the cut `walFrom`.
   Then wait until every write that appended before the rotation has its
   Refs, so has applied (its batch was durable before the rotation's).
2. Take `histFrom`: the folded position of the folder's last fold that has
   dropped what it folded from the overlay, at or before F, so that no
   overlay entry is of a `complete` record before it. The checkpoint never
   waits for the folder: while the folder trails or fails (Folder and
   history), checkpoints go on, and the wal before each cut is deleted.
   Before 2026-11-19 a checkpoint folded to its cut first; at the 1g.3
   soak's add rate the folder fell 17 minutes behind, no checkpoint
   finished for over two hours, and every start replayed 2.3GB of wal
   (`.docs/bugfixes/261119-phase1-gate-defects-4f8ea64c.md`, item A).
3. Merge the previous checkpoint with wal files before the cut using the
   recovery reducer, with the folded position at `histFrom`, writing
   `NNNNNNNN.ckpt.tmp`: a header frame (`walFrom`, `histFrom`, max seq,
   counts), zstd blocks of at most 64KiB uncompressed holding each live
   job's spec and state records, each live key's non-empty std, and every
   env, limit and depgroup record, then the backlog in blocks of its own,
   then a trailer frame (block offsets, magic `WRCKPT01`). The backlog is
   every `complete`, rglookup, modify, exitstat and removeddeps record at or
   after `histFrom` and before the cut, of the previous checkpoint's backlog and
   then of the wal, in log order, each after a header record
   (`logRecBacklog`) holding the position it was written at in the wal
   and, for a modify, whether the reducer applied it; for a `complete`
   record that applied as an overlay or replaced entry (In-memory state of
   `logStore`), the header also holds the Ref of the spec it applied with
   and that spec's rep group. The checkpoint holds one copy of each such
   spec: the live job's if it is one, else a spec record in the backlog,
   after a header marking it a copy, which applies to nothing but, at
   recovery, the reverse dep group index (below). That is one
   spec per entry, not one per key, as a re-add or modify can change a
   key's spec between two of its `complete` records. A header and its
   record are always in the same block. Recovery and the next merge apply
   a backlog record to the overlay only, as the reducer applied it at its
   position (the checkpoint's live records already hold what it did to
   live state): a `complete` record, unless outranked, becomes its key's
   overlay entry with its header's spec; an rglookup is looked up; an
   applied modify drops the overlay's rglookups of its old key and, if
   not folded, marks it unlooked. Recovery also puts a spec copy's key in
   the reverse dep group index under the dep groups it depends on, and
   takes an applied modify's old key out of it but for its live spec,
   which is later: once a key is not live, no live record holds the dep
   groups of a completion not yet folded, and `history.bolt` holds them
   only once folded (Folder and history), so without the copy an add of a
   member of one would not put the completed job back until the fold
   (`.docs/bugfixes/261126-resurrect-after-checkpoint-62b8920b.md`). Max
   seq is the highest of the previous checkpoint's and the merged
   records', as the record of the highest may be gone. A std stream a
   record cleared (an empty std record, or a
   keep-live archive's `complete` record) is held as an empty std record
   at the seq that cleared it, so that an older std record appended after
   the cut is still ignored. A Ref of a record in a checkpoint has bit 31
   of its file number set, so it is never taken for wal file `walFrom`.
   The write forces writeback every `backupCopySyncBytes` (1MiB),
   as the backup copy does (Location, lock, conversion, restore and
   backup), keeping the pages cached for reads of its records, so that
   step 4's fsync never sends a whole `.ckpt` (55-76MB at the end of phase
   1's gate soaks) at once ahead of the wal's syncs, which reservations
   wait for.
4. fsync, rename to `.ckpt`, fsync the directory, then swap every in-memory
   Ref (spec, last state, std, overlay and replaced entry spec and
   `complete`) that points below the cut for its copy in the new
   checkpoint, then delete
   older checkpoints (except one a backup tick holds and, while incremental
   backups run, the newest whose `histFrom` is at or below the last sealed
   history segment's folded position, which a backup can ship next: E4 step
   4) and apply the wal
   deletion rule. A reader of records takes a hold, in the swap's
   generation, while it copies their Refs under the store's lock, and
   releases it once it has read them; the deletion waits until no reader
   holds a generation before the swap. If a Ref below the cut has no copy,
   nothing is deleted and the checkpoint fails.

A checkpoint is a pure function of files on disk, so it is a consistent cut
whatever the hot path does meanwhile. A failed checkpoint is logged as
`checkpointFailedLogMsg = "checkpoint failed"` at error at most once a minute
with `failures`.

Amended 2026-11-29 (item 2d.2): the merge also drops the live entries
recovery dropped (Recovery step 4's lost deletes) that it holds with no
record as late as their key's completion, so they ride along in no later
checkpoint. Only those keys: at a cut, an entry whose delete or rerun
record is after the cut looks the same.

Amended 2026-12-06 (PR review pass 7, A2): step 3 writes the
`NNNNNNNN.ckpt.tmp` only if a regular file or nothing is at that name, and
never through a symbolic link put there after it looked (Recovery, step 3,
amendment of 2026-12-06). Anything else fails the checkpoint with
`errStoreNameTaken` naming it, before step 4, so no checkpoint or wal file
is deleted, the entry is left, and once it is moved aside the store opens
with every write. Before this, the checkpoint wrote through a symbolic link
there, renamed the link into place as the `.ckpt` and deleted the wal files
below the cut.

Amended 2026-12-09 (PR review pass 17, A2): the search in step 4 for the
checkpoint a backup can ship next, which ticks make too, skips a checkpoint
with no valid trailer, as recovery does (Recovery), since no backup can ship
it, and the checkpoint deletes it with the other older ones. It is logged
as `checkpointInvalidSkippedLogMsg` at warn once per file for the life of
the store, naming it under `dbFile` as configured. An error reading one
still fails the checkpoint or tick, being no evidence of damage. Before
this, such a file, left by recovery opening from an older checkpoint, made
every checkpoint fail before deleting anything and every tick fail with
`errCheckpointInvalid` naming no file, until a newer checkpoint qualified.
Amended 2026-12-09 (PR review pass 18, A2): the search never skips the
newest checkpoint, the one the store recovered or last made, since every
checkpoint fails reading it and none deletes it. With no valid trailer it
fails the tick with `errStoreCorrupt` naming its file under `dbFile`, as
shipping it does, and is not logged as skipped. Before this, a tick of a
backup lacking `VERSION` logged it as skipped, saying the next checkpoint
deletes it, though the file stayed.

### Folder and history

The folder is one background goroutine, never on a reply path. At least once
a second it reads the log from its position up to `Writer.Durable()` and
folds into history every `complete` record (with its spec) and rglookup,
and every new learned-requirement sample, from `complete` and exitstat
records only (Records). It reads a file followed by another only up
to the end recovery gives it (step 4), so an abandoned batch is never
folded. From a position before the newest checkpoint's cut it reads that
checkpoint's backlog instead (Checkpoints, step 3), whose records it folds
as it would the wal records they copy, at their positions in the wal, and
whose end moves the folded position to the cut; the wal before the cut may
be gone. While it reads the log or a backlog it holds their Refs, so no
checkpoint deletes what it reads.
Folding is idempotent and resumable from a log position. A fold of more than
`foldChunkRecords` (4,096) records is made in chunks: each ends at the first
frame after that many records and commits its records with the folded position
it moves to in one transaction, so a backlog is folded, held in memory and
under the store's lock a chunk at a time, and a crash between chunks leaves
history holding the log up to its folded position. A chunk never splits a
block, so one large write (an add of many jobs) folds in one chunk. A chunk is
one transaction unless its rglookup puts and then its completions would write
more than its bound of `history.bolt`'s pages of their own (each commit's
freelist write aside): the fold puts rglookups 64 at a time and records
completions one at a time (at least 16 a transaction), each in key order, and
once the transaction's estimated size reaches the bound commits it, the first
also making the chunk's rglookup drops, and makes the rest in further
transactions, the last of which commits the chunk's samples, rep groups ever
added and folded position. The bound is `foldTxBytes` (2MB) while the fold
keeps up, and that times lag/`foldLagStep` (60s) once the oldest record it is
folding may have waited longer than `foldLagStep` to be folded (its lag: since
the start of the last fold that reached the durable end it was given), so a
fold that falls behind makes bigger transactions, cheaper per record, as a
backlog's unsplit chunks were; and never less than the freelist each commit
writes, so that freelist cannot outweigh a transaction's own records. The
estimate is a page for each node the transaction has changed (bbolt's node
count) plus the bytes of the keys and values it has put, scaled by the bytes of
pages the last fold transaction wrote (bbolt's `PageAlloc`, less the freelist
write) per byte estimated, 1 until the first commits after an open. So a chunk
of jobs whose values are larger than a page, written as runs of pages with
their neighbours, is split by what it writes. The folder's `"db writer"` line
logs the longest lag in its interval as `maxLag`. Those puts, drops and
completions are idempotent (`completeSeq` makes a completion recorded again a
no-op) and only add to or take from what the overlay holds of the same records,
so a crash before the chunk's last transaction leaves every history query's
answer as it was, and the chunk folded again makes them again. The exceptions:
a completion's learned-requirement samples go with it, so they can count before
the folded position does; and replay meets complete records that `history.bolt`
already holds past the folded position, which it treats as ones before it,
clearing a live job's std. In a 1.3-2.3GB `history.bolt`, each rglookup and
completion puts keys in random places: one transaction of an add's thousands of
rglookups wrote 7-15MB in 1,500-2,600 runs of pages, and one of several hundred
completions took 1-4s, and on NFS such a commit held the wal's syncs, and so
reservations, 60-350ms behind it
(`.docs/bugfixes/261111-reserve-tail-nfs-4766eb70.md`); a small
`history.bolt`'s folds write far fewer pages, so they are mostly one
transaction each.
Close stops a fold after the chunk it is folding, as a crash between chunks
would, so it never waits for a backlog; the next open folds the rest. A
failed fold (read or history commit) is retried from the last durable position
with the writer's backoff (100ms doubling, capped at `walRetryCap`) and logged
as `foldFailedLogMsg = "history fold failed"` at error at most once a minute
with `failures`; it never stops the manager.

- Phase 1: history is `history.bolt` with today's history buckets
  (`jobscomplete`, `repgroupToKey`, `repgroups`, `depgroupToKey`,
  `reverseDepgroupToKey`, `depgroups`, `endTimeToKey`, `repgroupEndTime`,
  `jobRAM`, `jobDisk`, `jobSecs`), plus `meta` holding the folded position and
  the highest folded `complete` seq, `completeSeq` (key to the seq of its last
  folded `complete` record), and `keyRepgroups` (`repgroupToKey`'s reverse, key
  then rep group, so that a fold of a modify record deletes its old key's folded
  rglookups as `deleteLookupEntriesForJobKey` does), all written in the fold's
  transaction (and by E1 step 4), but that a fold puts each rglookup's reverse
  entry in `keyRepgroupsPending`, keyed by its record's seq first, so at its
  end, and merges them into `keyRepgroups` in key order once 1,048,576
  (`keyRepgroupsPendingMerge`) have gathered, one transaction of the bound
  below before each fold, taking the keys of a sixteenth of the key space
  (by the job key's first hex digit) at a time; a modify's fold deletes its
  old key's from both, scanning `keyRepgroupsPending`. `keyRepgroups` is
  keyed by random job keys: put as each rglookup folded, each entry changed
  a page of its own and the one above it, 3 of the 4 pages an rglookup's
  fold wrote in the 1g.3 soak's 12GB `history.bolt` on NFS (item A of
  `.docs/bugfixes/261119-phase1-gate-defects-4f8ea64c.md`). The folded
  position in `meta` never moves back on a fold; only recovery moves it
  back, to the end of a log damage cut short (Recovery step 4). A fold
  applies a `complete` record only if its seq is above the key's
  `completeSeq` (the reducer's history rule). `jobscomplete`,
  `endTimeToKey`, `repgroupEndTime` and the stats buckets hold completed jobs
  only. `repgroupToKey` and `repgroups` also hold every folded rglookup, and
  those name jobs that are still live: `storeRepGroupLookups` writes one for
  each queued job re-added under another rep group. A fold puts a
  `reverseDepgroupToKey` posting of each completion it records under each
  dep group its job depends on, unless a modify of its key later in the
  fold dropped them, and a modify's fold deletes every posting of its old
  key, as bbolt's add writes and modify deletes them; nothing indexes a
  key's postings by key, so it reads the whole bucket, once per fold
  holding a modify. A conversion copies bbolt's postings, of live keys too.
  Before 2026-11-26 nothing wrote or read them: the reverse dep group index
  held a completed key only while the log or a checkpoint held its spec,
  so after a checkpoint and a restart an add of a member of a dep group no
  longer put back its completed dependents
  (`.docs/bugfixes/261126-resurrect-after-checkpoint-62b8920b.md`).
  Existing bbolt query code is reused with live-bucket checks replaced by
  the store's live set.
- Phase 2: history is sealed `.hist` segments (layout in D2), the open
  segment, and, for a converted store until 2d.1, `history.bolt` as the
  conversion wrote it, which the folder no longer changes and every segment
  is newer than. Since 2026-11-29 (item 2d.1) a conversion writes segments
  (E1) and a store holding `history.bolt` is refused, so history is the
  segments alone. The open segment, numbered after the last sealed one, is
  written as `NNNNNNNN.hist.tmp` and sealed (footer, fsync, rename) at
  `histSegmentBytes` (256MiB of records, uncompressed) or `histSegmentAge`
  (1h since it was started). Each fold (or chunk of one) that reads any
  history writes the records it read into it, as the Phase 1 fold commits
  them into `history.bolt`: rglookups and modifies (the footer's drops) in
  log order, completions but those a segment, sealed or open, holds a
  record of the same key of as high a seq (as `completeSeq` skips one),
  grouped by rep group and in log order within each (D3; the footer notes
  every such record's rep group end time, and indexes a key's record of
  the highest seq, whatever their order), with the samples of those the
  segment indexes, exitstat samples and removed deps postings. It then
  commits them, as Phase 1's transaction did: it ends the block it is
  writing, appends a fold frame (a plain frame holding the footer changes
  the fold makes, the position it reaches, the time the segment was
  started and the bytes of its records so far) and fsyncs the file. Only
  then does it add those changes to what the store holds in memory of the
  open segment's footer (its key index entries, postings, drops, end times
  and samples, under a lock of its own, D2), which queries read as they
  read a sealed segment's (D2, D3),
  and move F to the fold's position, so the folded position durable across
  a crash is the open segment's last commit (the last sealed segment's, else
  `history.bolt`'s, while it has none), and drop from memory, in batches
  under the store's lock, what it folded, as Phase 1's fold does: the
  unlooked keys of its modifies, then its completions' overlay entries,
  replaced entries and history key index entries (the open segment's key
  index now holds them), then its rglookups; then `dropped` is F. Its
  samples are published as each fold commits, and a req group they give a
  sample history did not hold is made stale, publishing first. A fold that
  reads no history writes nothing and moves only the folder's read
  position, not F. A failed write or commit cuts the open segment's file
  back to its last commit and the fold is made again from F; a failed seal
  does so too, unless its file was renamed, in which case the next fold or
  seal finishes it. A seal publishes the segment to the index in place of
  the open one (adding it to a copy, D2); a query that took the index
  before reads the records from the `.hist` file, at the offsets the
  `.tmp` had them. Close closes the open segment's file, and recovery keeps
  it up to its last whole fold frame (Recovery step 3). Damage that leaves
  the log's end before F (Recovery step 4) moves F back by sealing the open
  segment, or an empty one if there is none, as covering the log to its
  end, as a sealed segment is never changed. Before 2026-11-28 nothing
  read the open segment and F moved only at a seal, so the overlay held up
  to an hour of completions, a `--limit 1` status query decoded every one
  of its rep group's, each checkpoint's backlog copied them all, and a
  reopen folded them again (`.docs/customdb/phases/incidentals.md`, the
  2b.2b review entry).
- Until folded, a completion is in the overlay, and every history query
  answers from history plus overlay, so status straight after an archive is
  unchanged.
- The folder may fold a record before the `done` func of its batch applies
  it, since `Writer.Durable()` advances before `done` funcs run. Each fold
  moves the in-memory folded position F forward under the store's lock, and
  a `complete` or rglookup record whose Ref is before F applies as replay
  applies it: to the live plane only, never to the overlay.
- History membership never depends on live state; each query filters live
  keys exactly where today's does (`jobqueue/db.go`):
  - no live filter: `checkIfComplete`, add dedup
    (`checkIfCompleteUnderRepGroup`), `retrieveCompleteJobsByKeys`,
    `retrieveLastCompletionTimeByRepGroup`, `repGroupHasHistory`,
    `retrieveRepGroups` (rep groups ever added) and
    `spendArchivedBytesByRepGroup` (also charges live keys);
  - live keys skipped: `retrieveCompleteJobsByRepGroup`,
    `retrieveOldestCompleteJobsByRepGroup` (selection and count),
    `retrieveCompleteJobStatusByRepGroup`, `retrieveCompleteJobsRecent`;
  - the add's dependent scan (`dependentJobsScan.processKey`) reads a key's
    history entry only when the key is not live and not in the add. It
    finds the keys depending on a dep group in the reverse dep group index
    and in history's reverse dep group postings, skipping a key a modify
    not yet folded dropped (as queries skip its rglookups).
- `reqStatChanges` increments when the folder adds a distinct sample, which
  is where `reqStatCache` invalidation moves to.

### Location, lock, conversion, restore and backup

- `managerdbfile` (default `db`) is the store directory; `managerdbbkfile`
  is a backup directory or S3 prefix. No new config key. The upgrade sidecar
  stays at `dbFile + ".upgrade"`.
- The lock is the file `dbFile + ".lock"`, beside the store directory
  rather than in it, because E2's open order and a restore remove or rename
  `dbFile`. It is taken with `flock(LOCK_EX|LOCK_NB)`, retried until
  `managerDBOpenTimeout`, then `ErrDBLocked`. `openStore` takes it before
  anything else, so a manager that gets `ErrDBLocked` has changed nothing.
  The path is `dbFile` as configured, not resolved, so two configs naming
  one store by different paths (such as a symlink) do not share a lock.
  Amended 2026-12-08 (PR review pass 11, A6): `dbFile` and a local
  `dbBkFile` are cleaned (`filepath.Clean`) before anything is built from
  them, so `queue.db/` and `queue.db` are one path, locked as
  `queue.db.lock`. The config cleans an absolute `managerdbfile` and
  `managerdbbkfile`, as joining a relative one to the manager directory
  already did, and every entry point taking a `dbFile` cleans it again for
  other callers: `openStore`, `Serve`, `CompactDBFileStats`, `ExportStore`
  and `ReadStore`, `PutBackSetAsideDB` and `ResolveDBFile`. Messages and
  errors name the cleaned path, which is `dbFile` as configured. Before
  this, `queue.db/` locked `queue.db/.lock`, inside the store, so a manager
  configured with the slash and one without could open one store at once,
  and `.corrupt`, `.restoring` and the `.upgrade` sidecar landed inside it
  too; develop's bbolt open failed on `queue.db/`.
  Amended 2026-12-10 (PR review pass 24, A9): a path holding a `..`
  element is not cleaned as text, by the config or at those entry points;
  only its trailing and doubled separators are removed (`internal.CleanPath`).
  The kernel goes up from where a linked directory before the `..` leads,
  so `/data/link/../wrdb`, with `link` leading to `/real/sub`, is
  `/real/wrdb`, which develop opened, where cleaning gave `/data/wrdb`.
  The lock and the `.upgrade` sidecar are built from that spelling, so
  they are beside the file the kernel reaches. `resolveDBFile` (and
  `ResolveDBFile`) and a local backup directory follow the links before a
  `..` as the kernel does, so the store and its backup are worked on
  there, as joining names to a path holding `..` would clean it.
- At open, `dbFile` may be: absent; a store directory; a bbolt file (bbolt meta
  magic `0xED0CDAED` on its first meta page, or, as bbolt falls back to it, on
  its second meta page at one of the page sizes bbolt tries, 1KiB to 16MiB, with
  that page size in it) to convert; a self-contained backup (tar, "ustar" at
  offset 257) to restore. Anything else is corrupt and restored from backup as
  today's "corrupt (?)" db file (E2 order step 8), but a directory holding
  files no store writes and none of a store's is refused and left
  (amended 2026-12-04, E2), and an empty regular file is opened as an absent
  `dbFile` (amended 2026-12-07, E2), not as today's.
- The self-contained backup is a tar of `VERSION`, the newest checkpoint C
  (chosen and held first), all history files (Phase 1: `history.bolt` via
  `tx.WriteTo`; Phase 2: sealed `.hist`, then the open segment's bytes to
  its last commit as `NNNNNNNN.hist.tmp`, which a restore's recovery keeps
  as its open segment, so the copied history's folded position is that
  commit's, at or past C's `histFrom`), then the wal files from C's
  `walFrom` through a just-sealed one.
  `backup(w)` writes it; `wr manager backup -p` stores it as one file.
  Amended 2026-11-30 (phase 2 pre-gate item 3): the wal files started at
  min(C's `walFrom`, the copied history's folded position's file). No
  earlier file is needed: C's backlog holds what history had yet to fold
  before `walFrom` from its `histFrom` on, the copied history's folded
  position is at or past that `histFrom`, and recovery replays no wal file
  before C's `walFrom`. A checkpoint deletes those files unless an
  incremental backup still needs them, so only then did the backup copy
  any, and a restore never read them.
- Incremental backup (production, or forced): a tick runs every
  `minimumTimeBetweenBackups` (30s) at most, or as often as ticks take if
  that is longer, as bbolt's backups are spaced. Invariant: the backup's
  checkpoint C has `histFrom` at or below its history's folded position
  F_b, so every completion at or after F_b finds its spec in C or in wal
  the backup keeps. A store's first tick reads what the backup holds
  first. A backup holding a checkpoint after the store's newest, or parts
  of a wal file after the one the store is writing (or, before the store
  has shipped wal bytes, from the one its writer started with on) was not
  made from this store's files: the tick changes nothing in it, ships
  nothing and fails wrapping `errBackupAhead`. Parts that recovery's cuts
  (below) will delete do not count, as a torn file's number is reused.
  Next the tick checks the backup's identity (below), and may delete the
  backup's files to make it again as a first backup.
  Otherwise the tick deletes leftover `.tmp` files (amended 2026-12-04: a
  store's, by E2's 2026-12-04 rule; any other `.tmp` file is left and named
  in a warning) and every part after a gap in a wal file's parts, takes a
  whole `NNNNNNNN.wal` (as a copy of a store directory holds) for a part at
  offset 0, and makes the parts of each wal file recovery truncated end
  where recovery left the local file, deleting the parts after that end and
  shipping again, under its own name, the local bytes of a part that spans
  it. For a file removed as torn, whose number the writer reuses, it deletes
  every part but the first, last first, then ships the reused file's durable
  header (no record) under the first part's name, replacing it in one
  rename, so a crash never leaves the backup without that file, which may be
  its checkpoint's `walFrom`. The reused file's records follow, as a new
  part, only after the tick has shipped `history.bolt`: the backup's old
  copy may have folded past the old file's records, and a restore with it
  would take the new file's records below that position as folded, losing
  their completions. Either way a reused file number never splices old and
  new content. A spent file (B2) recovery truncated to empty, whose bytes a
  copy of a store directory can hold, is handled as a torn one: its durable
  header, the first part's replacement, is then empty. Recovery notes each
  such cut, before it makes it, in the store directory's `backup-cuts` file,
  durably, so a crash before the next tick loses none; the tick makes its
  deletes durable, then deletes that file. A cut of a file below the store's
  first local wal file is skipped: the store deleted that file once its
  checkpoint and history were past it. The backup either no longer needs
  those parts once the tick ships `history.bolt`, or the store's wal files
  do not continue the backup (next), and the parts are deleted.

  The store's local wal files must continue the backup. The backup needs
  no wal file before the store's first local one if its checkpoint's
  `walFrom` is at or past that file, or if it holds no checkpoint and no
  part of an earlier file. Otherwise it must hold the file that the store's
  first local one's header names, ending where that header says the file
  ended, and hold each file between the two, which a failed open spent
  (B2), as its empty part. A run without backups (no `managerdbbkfile`, or
  development without `forceBackups`) can break this. It deletes wal files
  the backup still needs, or it cuts the last of them and later deletes it.
  Shipping on top of such a backup would pair a new `history.bolt` with
  the old checkpoint and wal, losing jobs, or would leave a gap in its wal
  files, which restore refuses as corrupt. So the first tick starts the
  backup again as a first backup. It logs at warn, then deletes `VERSION`,
  durably, before it ships anything or matches recovery's cuts. It ships
  `history.bolt`, the wal files from the store's first local one and the
  newest checkpoint as a first backup does. In Phase 2 it ships every
  sealed segment again too, once (2026-11-28), as the backup's segment of
  a number can be another history's, after a restore from an older point
  and a run without backups that sealed past it. Since store identities
  (2026-11-29) that holds only for a backup made before them, as a restore
  from a self-contained backup gets a new identity, so its first tick
  deletes the backup's files instead (Store identity, below). It deletes
  the old checkpoint and the old parts before that first file. Only then
  does `VERSION` go back. Until then restore refuses the backup and says to
  move it aside.
  Moving it aside does not recover the old backup's data once the tick
  has shipped `history.bolt`, which replaces the old copy; before that,
  the old content is intact but lacks `VERSION`.

  A `backup-cuts` file that cannot be read fails the open, saying to move
  the backup aside and delete the file. The first tick ships
  `history.bolt` whatever its folded position, since what the backup's
  copy holds is not read. A backup with no `VERSION` gets it last, at the
  end of the first tick after which it holds a checkpoint (or the store
  has none, so its wal files from the first on hold every record). For a
  backup started again, that checkpoint's `walFrom` must be at or past
  the store's first local wal file, and the backup must hold no part of a
  file before that. Amended 2026-11-29 (item 2c.1 review): that holds
  for every backup a tick reads afresh (a first tick's, one made again
  mid-run, one wiped as another store's), and the backup must also hold
  that checkpoint's `walFrom` wal file before it gets `VERSION`. Such a
  tick also forgets which local wal files the backup had all the bytes
  of, so the store keeps each until the tick ships it again. Otherwise a
  backup removed mid-run lets a checkpoint delete wal files the new
  backup needs, and the tick ships `VERSION` with a checkpoint whose
  `walFrom` file is gone, which restore refuses as corrupt. As restore
  refuses a backup without `VERSION`, a first backup that a crash cut
  short, or that could not yet take a checkpoint, never restores as a
  store lacking what the checkpoint holds. A tick, in order:
  1. Picks the newest local checkpoint C and holds it, so the store keeps
     it until the tick ends.
  2. Ships history not yet shipped. Phase 1: `history.bolt` copied whole,
     only when its `meta` folded position differs from the last shipped
     copy's, under one read transaction that also reads that position, and
     only when that copy was at most `historyRecopyFloor` (64MiB) or the
     wal bytes shipped since it are at least its size. Otherwise the tick
     puts the copy off: the backup keeps its checkpoint and the wal from
     F_b, which a restore folds again, so the history bytes a backup ships
     are at most the wal bytes it ships, not `history.bolt`'s size every
     tick (whose writeback held reservations' wal syncs past 50ms on NFS:
     `.docs/bugfixes/261111-reserve-tail-nfs-4766eb70.md`). A store's first
     tick always copies it. Phase 2: `history.bolt` as Phase 1 (a
     conversion's, older than every segment, which the folder no longer
     changes, so a store copies it at its first tick alone, with no re-copy
     to put off), then every sealed `.hist` not yet shipped, once each, in
     number order; F_b is then the folded position the last shipped segment
     covers (`history.bolt`'s while there is none). Amended 2026-11-29
     (item 2d.1): no Phase 2 store has `history.bolt`, so the step ships
     segments alone, and F_b is the log's start while there is none. The
     open segment is
     not shipped, so F_b trails F by up to `histSegmentAge`, and C's
     `histFrom`, the open segment's commit when C was made, is mostly past
     F_b; step 4 then ships the checkpoint made last before the last seal,
     which the store keeps for it. A backup holding a segment after the
     store's last sealed one was not made from this store's files: the tick
     fails wrapping `errBackupAhead`, as for a checkpoint. A fold commit or
     seal after this step cannot break the invariant: a checkpoint written
     after it is shipped only by a later tick, after that tick's history
     step.
  3. Ships wal bytes as parts: for each wal file the backup needs (not
     below its checkpoint's `walFrom`, whose backlog, from `histFrom` at
     or below F_b, holds what its history has yet to fold), the durable
     bytes not yet shipped (bounded by the next file's `prevEnd` for an
     abandoned file) go to one new part `NNNNNNNN.wal.OOOOOOOOOOOOOOOO`
     (16-hex start offset; `.tmp` then rename locally, one object on S3).
     No byte is shipped twice; checkpoints rotate the writer every 5 min, so
     a file has a handful of parts. A spent file (B2), which the next
     header bounds at 0, gets one empty part, so a restore makes the empty
     file recovery skips as spent, not a store missing that file number.
     History before log keeps the backup's log at or past F_b once the
     tick ends.
  4. If C is newer than the backup's checkpoint and its `histFrom` is at
     or below F_b, ships C (`.tmp` then rename locally; one object on S3),
     then deletes every other checkpoint from the backup. A C no newer is
     never shipped, as the backup may already lack wal files it needs;
     one whose `histFrom` is past F_b is kept back, with a warn only if it
     is past the store's F too (damage moved F back, Recovery step 4), and
     in Phase 2 the tick ships instead C', the newest local checkpoint
     before C whose `histFrom` is at or below the last sealed segment's
     folded position, if it is newer than the backup's. Step 1 holds C' as
     well as C, and while backups run the store keeps C' when a newer
     checkpoint deletes older ones (Checkpoints, step 4); the checkpoint
     made last before a seal is always one, as no checkpoint's `histFrom`
     is past F, which the seal covers. So between seals the backup's
     checkpoint, and the wal a restore replays from it, trail the store by
     up to `histSegmentAge` plus `checkpointInterval`, as Phase 1's
     put-off `history.bolt` copies made it trail. A backup lacking
     `VERSION` (a first backup, or one started again) cannot wait that
     long to be restorable: a tick to one first seals the open segment, so
     C's `histFrom` is at or below the sealed position. The backup
     holds exactly one checkpoint, two only between the ship and that
     delete; restore uses the newest. The wal bytes go before C so that a
     crash between never leaves the backup's newest checkpoint without its
     `walFrom` file; a first backup that has no checkpoint yet while the
     store has one lacks `VERSION` until after C, so is not restorable
     then.
  5. Deletes all parts of a wal file from the backup only when the file is
     below the shipped C's `walFrom`. The store's own deletion is not the
     test: its checkpoint is newer than the backup's.

  While a tick runs the store keeps C, and at all times it keeps each wal
  file the backup may still need bytes of (Recovery, wal deletion rule),
  which recovery therefore leaves for the first tick; a tick ends by
  deleting the local files that the backup now has and that the newest
  checkpoint to succeed (or the one recovery loaded) made redundant. A
  checkpoint that fails as in Checkpoints step 4 keeps the files its
  unswapped Refs read, so ticks keep them too. Decided: there is no cap on
  that. While ticks keep failing, the store keeps every wal file not yet
  shipped to the backup, so local disk use grows until a tick succeeds, and
  it logs the failure at error at most once a minute. A development
  manager without `forceBackups` makes no ticks and keeps nothing for a
  backup.

  Every local copy goes through today's paced `backupCopyWriter`
  (`jobqueue/db.go` `copyBackup`/`pace`: async writeback every
  `backupCopySyncBytes`, 1MiB, via `backupPaceRange` in
  `db_backupsync_linux.go`, then one fsync), the fix for the backup copy
  burst that starved bbolt's fdatasync on NFS; it moves to
  `store_backup.go` when Phase 2 deletes `db.go`. An S3 ship is first
  written, so paced, to a `.tmp` file in the store directory and uploaded
  whole, as the bbolt store's S3 backup went through a local cache: an
  upload of unknown length buffers a 537MiB part in memory. A stage holds
  one file at a time, the one a put ships (checked 2026-11-29, item 2c.1):
  in Phase 2 a sealed segment, whose records are at most about
  `histSegmentBytes` before compression, a checkpoint, `IDENTITY`,
  `VERSION`, or the wal bytes one tick ships of one wal file. The
  exception was a converted store's first tick, which staged its whole
  `history.bolt` until 2d.1 converted into segments (2026-11-29); a
  conversion's largest file is now a segment, so the stage is bounded
  the same way.
  `history.bolt` is mapped with `managerInitialMmapSize`'s headroom, as
  bbolt is, so a fold commit's remap, which would wait for a copy's read
  transaction while blocking every history read, comes only once it has
  doubled in size since the store opened. Restore rebuilds each wal file by
  concatenating its parts in offset order, after any whole wal file of
  that number, stopping at the first gap (the rest is a torn tail to
  recovery). `close` waits for a tick in progress, then runs one final tick
  after the writer's last commit when anything is unshipped, as today's
  `finaliseBackup` writes a final backup on close; a failure is logged at
  error, however recently a periodic tick's was, not returned.
- Store identity (amended 2026-11-29, item 2c.1). The checks above miss a
  backup made from another store's files whose numbers the store has
  passed. A store restored from an older self-contained backup, then run
  without backups past the numbers of the newer incremental backup beside
  it, would ship over that backup, leaving it the other history's sealed
  segments and wal parts of the numbers both have. So each store directory
  holds `IDENTITY`: 16 random bytes in hex and a newline, written durably
  by the first open that finds it absent or holding no identity. That is
  the open of a new store, a converted one, one restored from a
  self-contained backup or a bbolt file (neither holds `IDENTITY`), and one
  made before identities. A restore from an incremental backup copies the
  backup's `IDENTITY`, so the store goes on backing up to it. Amended
  2026-12-07 (PR review pass 8, A6): only an absent `IDENTITY` is
  written. wr writes it whole, renaming it into place, so one holding
  anything but an identity, even nothing, is another program's. The open
  then fails with `errStoreForeignFile`, naming the file under `dbFile` as
  configured and saying to move it aside (a manager start adds "and start
  wr again"), and writes, deletes and recovers nothing, as a tick treats
  such a file in the backup (`errBackupForeignFile`). The open reads at
  most 65 bytes of `VERSION` and of `IDENTITY`, as no store's is longer.
  A restore leaves out a backup's `IDENTITY` holding no identity and logs
  at warn that it did, as it leaves out a file no store writes, so the
  restored store gets an identity of its own and its first tick fails
  with `errBackupForeignFile`, leaving the backup's file. Before this, the
  open replaced such a file with a new identity, which broke the rule that
  wr never overwrites what it did not write, and, as the store's identity
  changed, made its first tick delete its own backup and ship it all
  again. Also amended 2026-12-07 (PR review pass 8, A6 follow-up): the
  content of an `IDENTITY`, not its name, makes it wr's wherever wr would
  delete it, and at most 65 bytes of it are read. A damaged store (E2)
  whose `IDENTITY` holds no identity is not restored over: the open fails
  with `errDamagedStoreHoldsForeign`, naming `IDENTITY` under `dbFile` as
  configured, as for any file no store writes, and one it cannot read
  fails the open with `ErrDBUnreadable`, restoring nothing. The
  development wipe (E3) keeps such an `IDENTITY` in `dbFile` and in a
  directory or S3 backup, naming it in its warning, so a `dbFile` left
  holding only it fails the open with `errNotStoreOrFile`. One it cannot
  read in `dbFile` fails the wipe before it removes any of the
  directory's files; in a backup, the wipe logs the failure at warn and
  leaves the file. Before this, a restore over a store with a damaged or
  missing `VERSION`, and the wipe, judged `IDENTITY` by its name and
  deleted it. The wipe judges a backup's `VERSION` the same way, as a
  tick does (the 2026-12-04 amendment below): one naming no store
  format is kept and named in its warning, and one it cannot read is
  logged at warn with the backup left. A `VERSION` in `dbFile` naming no
  store format is still damage (E2), and the wipe removes it. The wipe
  also judges `dbFile`'s files before it removes the `.converting`,
  `.restoring`, `.corrupt`, `.sync` and `.bolt-pre-*` leftovers, so a
  file there it cannot read fails it with nothing removed, and judges
  every object of an S3 backup before it deletes any, as it does a
  directory backup's files, so a `VERSION` or `IDENTITY` object it
  cannot read leaves the whole backup. A backup holds the identity of
  the store that ships to it.
  A store's first tick, once the checks above pass, reads the backup's
  `IDENTITY`. If there is none, as in a new backup or one made before
  identities, the tick ships the store's before anything else, so no
  crash leaves this store's files in a backup naming none.
  Amended 2026-12-04: first of all, an `IDENTITY`
  that holds no store's identity, or a `VERSION` that names no store format,
  is another program's file under a name the backup needs (once counted, for
  `IDENTITY`, as damage leaving another store's backup with no identity), so
  the tick fails with `errBackupForeignFile`, naming the file and the
  backup, logged at error as any failed periodic tick is, and deletes,
  overwrites and ships nothing; each tick after it does the same until the
  file is moved. Amended 2026-12-05 (PR review pass 4, A5): then the tick
  judges the backup's location as a whole, as the development wipe does
  (E3): one holding files no store writes and none of a store's, by E2's
  2026-12-04 rule, fails the tick with `errNotABackup`, naming the backup
  and the first such file, logged at error as any failed periodic tick is.
  The tick writes, deletes and ships nothing there, so it leaves a
  `VERSION.tmp` in another program's directory too, until the files are
  moved. A location holding nothing, or only files a store was writing, is
  a new backup. One holding only an `IDENTITY` holding an identity is a
  store's, so a first tick cut short after shipping `IDENTITY` continues,
  and another store's is deleted as below. The tick reads `VERSION` and
  `IDENTITY` once each, and only if no longer than 64 bytes, as no store's
  is (a longer one is not a store's, so is foreign unread), and `IDENTITY`
  is not read again to compare it below. If the backup's `IDENTITY` names
  another store, the backup was made from another store's files, or from
  this store's before a restore from a self-contained backup. The tick
  logs at warn, deletes `VERSION`, durably, then every other file but
  `IDENTITY` (amended 2026-12-04: every other file a store writes, by its
  whole name, as in E2's 2026-12-04 rule; any other file, which the
  backup's location held besides the backup, is left and named in a
  warning), durably, then ships the store's `IDENTITY`, and makes the
  backup again as a first backup. A crash before that ship leaves the
  other identity, so the next tick deletes what is left. The deleted
  backup's data is gone, as a bbolt backup was overwritten by the first
  backup after a restore; a backup holding what the store has not
  reached is still refused, as above, and kept for the operator. Refusing
  every backup of another identity was rejected: a cloud teardown and a
  start from a `wr manager backup -p` file each restore from a
  self-contained backup, and backups would then stop until an operator
  moved the backup aside. Amended 2026-11-29 (item 2c.1 review): every
  later tick of the run reads the backup's `IDENTITY` again first (one
  small read or GET). If it no longer names this store, as when a second
  manager was given the same backup location and its first tick claimed
  the backup, or it is damaged, the tick ships and deletes nothing, and
  fails with an error saying another store is shipping to the backup and
  to give each manager its own backup location. It logs at warn the first
  tick that finds this, and again at the first after a tick found the
  store's identity again, not at every tick that fails. Without this
  check the two stores' files would interleave in one backup. The tick
  deletes nothing because a wipe mid-run would let two stores delete each
  other's backup tick after tick; only a first tick wipes. Amended
  2026-12-08 (PR review pass 11, A5): a tick finding the store's identity
  then checks the backup's `backup-mark` (E4, amended 2026-12-08), so its
  check costs two small reads. A failure to
  read the backup's or the store's `IDENTITY` fails the tick or the open,
  and never counts as another store's identity. Amended 2026-11-29
  (item 2c.1 review): a backup absent mid-run is made again as a first
  backup. A tick that fails to read the backup's `IDENTITY` lists the
  backup; if it holds no `IDENTITY`, as when it was moved or deleted, the
  tick logs at warn and reads what the backup holds as a first tick does,
  so it ships `IDENTITY`, the history, the wal files and a checkpoint,
  then `VERSION`. Failing every tick instead would stop backups until a
  restart and keep every local wal file; shipping on would leave a backup
  that does not restore. If the listing fails, or lists `IDENTITY`, the
  tick fails, changing nothing. Only a failed read lists the backup, so a
  tick's check still costs one read. Amended 2026-12-05 (PR review pass 5,
  A9): a directory backup's subdirectory that holds no data counts for
  nothing when the tick judges the location: `lost+found`, which the tick
  never reads, as a filesystem makes it at a mount point and it is often
  root's and unreadable, and an empty subdirectory, found by reading at most
  one of its entries. So a location holding only those, as a new mount
  point or a directory made for the backup does, is a new backup, and the
  tick makes the backup there, leaving them and naming neither in a
  warning. Before this, such a location failed every tick with
  `errNotABackup`. A subdirectory holding anything else, or one the tick
  cannot read that is not `lost+found`, is not a store's as before. S3 has
  no directories, and its folder markers already counted for nothing.
  Amended 2026-12-05 (PR review pass 6, backup names): anything but a
  regular file under a name a store backup writes, an empty subdirectory
  included, fails a store's first tick with `errBackupNameTaken` before
  anything else, changing nothing; a later tick, which does not list the
  backup, fails the same way at such an entry where it reads, writes or
  deletes one (E2).
  Amended 2026-12-09 (PR review pass 15, A5): a directory backup's entry
  that is neither a subdirectory nor a regular file, such as a symbolic
  link, a named pipe or a socket, under a name no store backup writes,
  counts as a file no store writes when the tick judges the location, as
  the development wipe counts it. So a location holding only such an
  entry fails the tick with `errNotABackup`, naming it, and one beside a
  backup's files is left and named in the tick's warning, as a
  subdirectory is. A restore leaves it out and names it in its warning
  too. Neither follows, reads nor removes it. Before this, the tick and
  the restore passed over such an entry as though it were absent, so a
  first tick made a backup in a location the wipe refused.
  Amended 2026-12-07 (PR review pass 9, store-local names): a store
  writes `backup-cuts`, `backup-merged` and a conversion's `SOURCE`, each
  also followed by `.tmp`, and the names it stages a backup's file under
  (`backup-upload.tmp`, `backup-pre.tmp`, `backup.tmp`, `backup-check.tmp`)
  only in its own directory or a restore's, never in a backup. In a
  directory or S3 backup, a file of such a name is, like any other file
  no store writes there, not a store's: it never makes the location a
  store's (E2's 2026-12-04 rule), nor counts as a file a store was
  writing, so a location holding only such files is `errNotABackup` to a
  tick and to the development wipe (E3). A tick that reads what the backup
  holds (a first tick, or one after the backup lost its `IDENTITY`) fails
  with `errBackupForeignFile`, naming the file and the backup and changing
  nothing, if the backup holds `backup-cuts`, `backup-merged` or `SOURCE`,
  as for a `VERSION` naming no store format: a restore by an earlier build
  copied these into the store, where a `backup-cuts` or `backup-merged`
  would be taken for the store's own note of what to change in the
  backup. The tick keeps the `.tmp` and staged names, naming them in its
  warning, as it keeps any `.tmp` no store writes, and a first tick that
  deletes another store's backup keeps them too. A restore leaves every
  such file out, naming it in its warning, and the development wipe keeps
  each in the backup, naming it in its warning. Before this, the backup
  side judged these names by the store directory's lists: a `backup-cuts`
  or `backup-merged` made the location a store's, a restore copied the
  three into the store, a tick deleted the `.tmp` and staged names as
  its own leftovers, and the wipe and the cleanup of another store's
  backup deleted them all. The store's own directory is judged as before.
- An S3 `dbBkFile` in development deployment (forced backups) keeps
  today's `"." + deployment` suffix (`initDB`), so the prefix is
  `<dbBkFile>.development/`.
- An old backup is a bbolt file at `dbBkFile` (default `db_bk`) or one S3
  object. Before the first incremental ship, if the backup path holds bbolt
  (meta magic), it is renamed to `dbBkFile + ".bolt-pre-" + v` (as E1;
  S3: copy, through a download into the store directory, then delete) and
  kept. If that name already exists, the tick overwrites nothing and ships
  nothing, and logs at error, at most once a minute, an error wrapping
  `errBoltPreExists` that names it; on S3, an object there of the same size
  and bytes, as a crash between the copy and the delete leaves, has the
  tick finish the move instead. A one-file backup that is not bbolt is
  likewise left in place and nothing shipped, the error wrapping
  `errNotABackup`. Restore also accepts such a backup (E2). Amended
  2026-12-10 (spec-free PR review pass 1, A5): a one-file backup that is
  a self-contained backup (a tar, as `wr manager backup -p` writes, which
  E2 restores from) is left in place and nothing shipped too, but the
  error wraps `errBackupSelfContained` instead: it names the file as a
  self-contained backup, which wr restores from but does not back up
  into, and says to move it aside to let backups resume and free the
  local wal files kept for them. Before this it said the file was not a
  bbolt file and gave no advice, though every tick fails and no wal file
  is deleted until it is moved.
- `daemonStopWait` (`cmd/root.go`) adds its 1s per 50MiB for the total
  size of the regular files under the `dbFile` directory (walked
  recursively, a symlink at `dbFile` followed) instead of
  `os.Stat(dbFile).Size()`; a regular file at `dbFile` (unconverted bbolt)
  still counts its own size, so a same-size database gets today's wait.

### Configuration and removals

- Phase 1 removes `managerdbbatchdelay`, `managerdbbatchsize`
  (`internal.Config`, `cmd/conf.go`, `cmd/manager.go`),
  `ServerTimings.DBBatchDelay`, `DBBatchSize`, `ReserveWriteWait`, and
  `serverReserveWriteWait*`. configor ignores unknown keys, so old config
  files load.
- Checkpoint, fold, segment and backup intervals and sizes are unexported
  package vars so tests can shorten them; nothing is user-settable.

### Errors

New sentinels in `jobqueue`: `errStoreCorrupt`, `errNotEnoughSpace`,
`errBoltPreExists`, `errBoltUnconvertible`, `errBadConvertSource`,
`errStoreVersionTooNew`, `errNotABackup`, `errBackupAhead`,
`errCompactNotSupported` (Phase 1 only), `errStoreHistoryBolt` (2d.1, E1).
`ErrDBLocked` and `ErrDBUnreadable` keep their meaning;
`openErrorThatIsNotCorruption`'s errno list applies to the store directory
and its files too. A failed durable write returns its error to the
caller (as today) and the manager keeps serving; a writer error after
`close` returns `errDBClosed`.

## A: Store interface and harnesses (Phase 0)

### A1: Store interface

As a wr developer, I want the server to reach storage only through `store`,
so that Phase 1 can supply a log implementation behind it.

`*db` implements `store` (`var _ store = (*db)(nil)`); `Server.db` is a
`store`; `rerunGuard`, `rerunGuards` and `archiveOutcome` take `addStored`
as above. No behaviour changes.

**Package:** `jobqueue/`
**File:** `jobqueue/store.go`, `jobqueue/store_bolt.go`,
`jobqueue/running_dependent.go`, `jobqueue/server.go`,
`jobqueue/serverCLI.go`
**Test file:** `jobqueue/store_test.go`

**Acceptance tests:**

1. Given every non-test `.go` file in `jobqueue/` except `db.go`,
   `db_*.go`, `dependency.go`, `writeturns.go`, `reqstat_cache.go`,
   `archivefold.go` and `store_bolt.go` (from Phase 1 also
   `store_history_bolt.go`, `store_convert.go` and `store_backup.go`; F5
   test 1 replaces this list in Phase 2), when parsed
   with `go/parser`, then none imports `go.etcd.io/bbolt` and none refers to
   the identifier `db` as a type (count of violations is 0).
2. Given `rerunGuard` g with dependents `["k1"]` and member `"m"`, when
   `g.keeps(func([]byte) bool { return false }, "k1")` is called, then it
   returns false; with `addStored` returning true it returns true and
   `g.keptLive("k1")` is true.
3. Given the existing `jobqueue` suite, when run with `make test` and
   `make race`, then both pass with no test removed or skipped.

### A2: Test inspection interface

As a wr developer, I want tests to inspect stored state through a small
interface, so that the same tests run against bbolt and the log store.

Methods live in `_test.go` files on each implementation. The test files
that reach bbolt (any match for `\.bolt\.|\*bolt\.Tx|bolt\.Open`, which
includes held writer transactions and `Stats().TxN` counts) move onto it,
except tests of bbolt mechanics (freelist, remap, backup pacing, writer
turns, prefetch, compaction of bbolt), which stay bbolt-only and are deleted
in Phase 2. A behavioural test that needs bbolt for one step moves into its
own `*_bolt_test.go` file, so the rest of its file stays. Calling a test
helper that reaches bbolt counts as reaching it, so such a helper lives in a
listed file and only listed files call it. `boltOnlyTests` lists every file
Phase 2 deletes: the matching files, plus any file that tests only bbolt
machinery without matching. `forEachStore(t, fn)` runs `fn` once with the
kind named by env `WR_TEST_STORE` (`log` default from Phase 1, `bolt`), or
both when it is `all`. Amended 2026-11-30 (phase 2 pre-gate item 5): with bbolt
deleted, `forEachStore` and `WR_TEST_STORE` are removed, and the tests that ran
through it are plain tests of the log store.

```go
type recordKind uint8

const (
	kindLive recordKind = iota
	kindComplete
	kindStdOut
	kindStdErr
	kindEnv
	kindLimit
	kindStat
)

type storeInspector interface {
	liveJob(key string) (*Job, bool, error)     // latest durable spec+state
	completeJob(key string) (*Job, bool, error) // from history (+overlay)
	count(kind recordKind) (int, error)
	forceBackup() error // synchronous; returns after the backup is written
	flush() error       // waits until every queued write is durable
}
```

**Package:** `jobqueue/`
**File:** `jobqueue/store_inspect_test.go`; the bbolt methods in
`jobqueue/store_bolt_inspect_test.go`, which is in `boltOnlyTests`
**Test file:** `jobqueue/store_inspect_test.go`

**Acceptance tests:**

1. Given a fresh store with 3 jobs added and 1 of them archived, when
   inspected, then `count(kindLive)` is 2, `count(kindComplete)` is 1, and
   `liveJob` of an archived key returns false.
2. Given `updateJobAfterExitDurable(job, []byte("o"), []byte("e"), false)`
   for a job with Exitcode 1, and `updateJobAfterExitDurable(job2,
   []byte("o2"), nil, false)` for another, when `flush()` returns, then
   `count(kindStdOut)` is 2, `count(kindStdErr)` is 1 and `retrieveJobStd`
   returns `"o"` and `"e"` for the first.
3. Given `grep -lE '\.bolt\.|\*bolt\.Tx|bolt\.Open'` over
   `jobqueue/*_test.go`, when run after the move, then only files named in a
   `boltOnlyTests` list in `store_inspect_test.go` match, apart from
   `store_convert_test.go` (the converter's tests, which F5 keeps), every
   listed file exists, and neither `store_inspect_test.go` nor
   `store_convert_test.go` is listed; `store_inspect_test.go` does not
   match.
4. Given `go vet -overlay` on `jobqueue/` with an overlay that empties
   every file in `boltOnlyTests`, run once per tag set the package's tests
   are built with (`netgo`, `netgo,race`, `netgo,reliability`,
   `netgo,reliability_repro` and `netgo,reliability_repro,reliability`),
   when run (in-test, in parallel, a few seconds with a warm build cache),
   then each passes, and every tag in a `//go:build` line of
   `jobqueue/*_test.go` other than `linux` and `windows` is in one of those
   sets; with an added unlisted test file calling `boltWrites(s.boltDB())`
   (defined only in a listed file), `go vet -tags netgo` fails with
   `undefined: boltWrites`.

### A3: Per-writer stats

As an operator, I want a periodic log line per writer and per wait, so that
a burst can be attributed without a code change.

Follows `archivefold.go`: atomics only, no behaviour derived. Every
`storeStatsReportInterval` (`archivefold.go`'s `archiveFoldReportInterval`,
which Phase 2 moves into `store_stats.go`, since F5 deletes
`archivefold.go`, and renames), for each writer with activity, warn
`dbWriterStatsLogMsg = "db writer"` with `writer` (`newJobs`, `addChunk`,
`archive`, `bestEffort`, `batch`; Phase 1 adds `log` and `fold`), `txs`,
`items`, `meanLock`, `maxLock` (waiting for turn and lock), `meanHold`,
`maxHold` (transaction including commit), `interval`; for `log`: `batches`,
`records`, `bytes`, `meanSync`, `maxSync`; `fold` counts each committed
history.bolt transaction of a fold (one per chunk), with the records it folded
as `items`, but not a fold that folds no record and only moves the folded
position (as the first after an open does), so an idle store logs no line.
Also warn `reservationWaitLogMsg = "reservation wait"` (`n`, `p50`, `p99`,
`max`, `notDurable`, `abandoned`) and `addWaitLogMsg = "add wait"` (`n`,
`p50`, `p99`, `max` over `storeNewJobsGuarded` calls). Lines with `n` or `txs`
0 are not written.

Amended 2026-12-11: the `fold` line has no `meanLock` or `maxLock`. The
folder waits for no turn or lock before its transaction, so they were
always 0 and are dropped; it logs `txs`, `items`, `meanHold`, `maxHold`,
`maxLag` and `interval`.

```go
// waitHistogram is a lock-free log-linear histogram of durations.
type waitHistogram struct{ /* atomic buckets */ }

func (h *waitHistogram) observe(d time.Duration)
func (h *waitHistogram) take() waitSummary // resets

type waitSummary struct {
	n             uint64
	p50, p99, max time.Duration
}
```

`TestAddLatency1000` (`jobqueue/store_addbench_test.go`) is the add gate's
fixed-size measurement, since `"add wait"` mixes add sizes. It skips unless
`WR_ADDBENCH_DIR` is set; it starts a server whose `DBFile` is under that
directory, adds 100,000 jobs, then makes 100 sequential `client.Add` calls
of 1,000 new jobs each with `ignoreAdded` true (as `wr add`), and logs `n`,
`p50` and `p99` of their round trips. It fails when p50 exceeds
`WR_ADDBENCH_P50` (default 200ms).

**Package:** `jobqueue/`
**File:** `jobqueue/store_stats.go`
**Test file:** `jobqueue/store_stats_test.go`,
`jobqueue/store_addbench_test.go`

**Acceptance tests:**

1. Given a histogram observing 1ms, 2ms, ..., 100ms once each, when taken,
   then `n` is 100, `max` is exactly 100ms, `p50` is in [45ms, 55ms] and
   `p99` is in [89ms, 110ms]; a second `take()` has `n` 0.
2. Given a server with the report interval at 50ms, when 3 adds and 5
   reservations are made, then within 500ms the captured log's
   `"add wait"` lines have `n` values summing to 3, its
   `"reservation wait"` lines `n` values summing to 5, and it has a
   `"db writer"` line with `writer=newJobs` (bbolt) or
   `writer=log` (log store).
3. Given an idle server for 3 intervals, when the log is read, then it has
   no `"db writer"`, `"add wait"` or `"reservation wait"` line.
4. Given `WR_ADDBENCH_DIR` a temp dir and `WR_ADDBENCH_P50` 1ns, when
   `TestAddLatency1000` runs as a child process, then it fails and its
   output has `n=100` and a `p50=` value.

### A4: Kill -9 crash test

As a wr developer, I want the prototype's crash test driving `store`, so
that every implementation must keep every acknowledged write.

The test re-executes its own binary as a child (pattern of
`TestOpenManagerBoltLimitChild`). The child opens the store and runs
overlapping waves until it is killed. Each wave adds 300 jobs and runs one
goroutine per job; job i of a wave goes through i%6 cycles of reserve
(`updateJobRunStateDurable`, State reserved), start (running) and release
(`updateJobAfterExitDurable`, exit 1, Attempts + 1), then reserve, start
and archive (`archiveCompletion`). The next wave starts when half of the
current wave's goroutines have finished, so at most about two waves run at
once, the previous wave is still writing while the next one adds (no idle
gap), and archives are spread through each wave rather than bunched at its
end; job 0 of each wave archives within its first three calls, so archives
are in flight even on a slow or loaded host. After each call returns the
child appends `key<TAB>attempts<TAB>step` to an ack file (fsynced).
Steps order as reserve < start < release < archive within an attempt
count. The parent
sends SIGKILL to the child's exact pid after a random 1.5-4.5s, reopens
the store and checks. Rounds: env `WR_CRASHTEST_ROUNDS` (default 2),
directory env `WR_CRASHTEST_DIR` (default `t.TempDir()`), so the gate can
run 16 rounds on NFS. Each round reopens the previous round's store, runs
new waves as above and also cycles 50 random live jobs from earlier rounds
through reserve, start and release until killed, checked as the new ones.
For the log store each round also makes 20 copies of the store as the
killed child left it, before the reopen (which starts a new wal file
holding only its header), with the last wal file truncated at a random
offset or one random byte after its header frame flipped (a changed
length there is a wrong header, and a header failing its CRC with records
after it a damaged one, which Recovery step 4 makes corruption), and
recovers each.

**Package:** `jobqueue/`
**File:** `jobqueue/store_crash_test.go`
**Test file:** `jobqueue/store_crash_test.go`

**Acceptance tests:**

1. Given a killed child, when the store is reopened, then for every acked
   (key, attempts, step) the recovered job is complete, or live with
   (Attempts, step implied by State) at or after the ack in that order;
   missing count is 0, and the child's intents file (a line appended
   before each call) holds at least one call with no ack (it was still
   writing).
2. Given a damaged copy (log store), when recovered, then recovery returns
   no error, and every recovered job's state equals a state the child wrote
   for it (checked against a per-key list the child wrote before each
   append).
3. Given test-only wrapper `ackEarlyStore` around any store, which runs
   each wrapped write in a new goroutine and returns nil at once (so it
   acknowledges before the write is durable, against bbolt in Phase 0 as
   against the log store), when crash-point hook `crashInFlightWrite`
   kills the child inside `ackEarlyStore` after it acknowledges a write and
   before that write's goroutine starts it, then the round reports
   missing > 0 (the test can fail).
4. Given a test-only store wrapper whose `updateJobAfterExitDurable`
   returns nil without writing (a dropped acknowledged release), when 4
   rounds run, then at least one round reports missing > 0.

### A5: Record/replay harness

As a wr developer, I want every call across `store` recorded during a run
and replayable against any implementation, so that bbolt and the log store
can be shown to give the same answers.

`recordingStore` wraps a `store`. When env `WR_STORE_RECORD=<path>` is set
at `openStore`, the server's store is wrapped and each call is written, at
return, as one wal frame holding a Binc `recordedCall`. The recording file
is created exclusively: if `<path>` exists, `openStore` fails and leaves it
unchanged. `close` is not recorded: it ends the recording. Time arguments
(`cutoff`) are recorded, never read from the clock at replay. `storeDigest`
hashes a canonical result: jobs sorted by key, with fields not persisted by
`encodeJob` zeroed, maps sorted. Replay runs calls serially in recorded
`End` order against a fresh store and reports a mismatch only for calls
that did not overlap a write call in the recording ([Start, End] seq
intervals). `ctx` is never recorded; replay passes its own.

An error result is digested by its text, and a handle result
(`*jobChangeAhead`, `*rerunGuard`, the `expectJobExitUpdate` func) only by
whether it is nil. A bbolt replay cannot test either choice, since bbolt
gives the recorded errors and handles, so the first log-store replay (Phase
1 gate 1g.2) revisited both. No error text mismatched. Any store may
prepare no change ahead (The store interface), and the log store prepares
none, so a `prepareJobChange` that returns nil, or a `moveJobChangeAhead`
given none that returns nil, matches a recorded handle too. A
`moveJobChangeAhead` given a handle that returns nil, or either call
returning a handle where the recording has none, still mismatches. A
`*rerunGuard` or `expectJobExitUpdate` func that is nil where the
recording has one still mismatches. Amended 2026-11-30 (phase 2 pre-gate item
5): with the change-ahead seam removed (The store interface), a replay skips a
recorded `prepareJobChange`, `moveJobChangeAhead` or `discardJobChangeAhead`,
counting it in `skipped` as it does Phase 1's removed methods, and replays a
recorded `queueJobChangeAhead` as `queueJobChange`, ignoring its handle except
to note, as before, that bbolt wrote the change it carries.

That replay found one more answer the stores give differently with no
difference to a server: the live dependents in `storeNewJobsGuarded`'s
result. A server reads only each dependent's key and `Dependencies`
(`updateLiveDependents`). bbolt answers a dependent as its live record
holds it, without the run state it keeps apart; the log store answers it
with its latest state. So a recorded `storeNewJobsGuarded` answer with
dependents also matches the replayed one with each dependent replaced by
the job the replay noted bbolt's live record of it holds, given the
replayed dependent's `Dependencies`. A store that answers a dependent's
key or `Dependencies` wrongly, or any other part of the result, still
mismatches.

The replay notes a job's live record, as recorded, at each write that
bbolt makes to it, in the recording's order:

- each of an add's own jobs that it stores (in `jobsToQueue`), unless
  bbolt keeps the existing record: a job handed out, or one whose run state
  bbolt has written since its record;
- each job `modifyLiveJobs` stores, dropping the old keys;
- a full change (`updateJobAfterChangeDurable`, or `queueJobChangeAhead`
  with a recorded handle);
- an exit (`updateJobAfterExit`, `updateJobAfterExitDurable`);
- a job `storeRunningRerunMarks` is given marked to run again;
- each job `storeLiveForRerun` stores, and a job an archive keeps live
  (`archiveKeptLive`), as bbolt puts it back: without `RerunAfterRun` or
  `ReservedBy`.

The replay forgets the record of a job it sees archived
(`archiveRemovedLive`) or deleted. The notes follow the recording's call
order, not bbolt's commits, and the recording does not show every write
bbolt makes or skips, so the notes are not complete. Cases known to go
unnoted or be noted wrongly include:

- a job `recoverIncompleteJobs` recovers, which has only a digest in the
  recording;
- a job a rerun guard keeps live at its archive, which is answered as
  `archiveRemovedLive`, like any archived job;
- a complete dependent an add puts back to run again, which bbolt stores
  in `jobsToQueue` but which is not one of the add's own jobs, and was
  forgotten when it was archived;
- a change, exit or mark to run again that bbolt skips, since it no
  longer holds the key live or (for `storeRunningRerunMarks`) the job's
  archive is pending, but which the replay notes;
- a `modifyLiveJobs`, `storeLiveForRerun` or add whose transaction failed,
  which the replay still notes;
- a best-effort write (`updateJobAfterExit`, `queueJobChangeAhead`) that
  bbolt has queued but not yet committed, so an add that does not overlap
  it in the recording reads bbolt's older record, where the replay has
  noted the newer one.

Where the replay has noted no record for a dependent, it accepts only the
replayed answer; where it noted a wrong one, the alternative is wrong.
Either way the replay may report a false mismatch, but never accepts a
wrong answer: each dependent's key and `Dependencies`, and the rest of the
answer, are still compared.

The learned-requirements cache reads (`cachedReqGroupRecs`,
`refreshReqGroupRecs` and `reqStatChanges`) are not compared by digest.
What they answered while recording depended on when the cache's loads ran:
at most one per ReqGroup per refresh interval of wall clock, and
`refreshReqGroupRecsLater`'s in the background. A recording holds neither,
so a replay at full speed answers differently (the first replay of the
Phase 0 prodsim recording had 30,701 such mismatches and no others).
Instead, replay passes 0 (no limit) for the recorded
`setReqStatRefreshInterval`, and probes the store with
`refreshReqGroupRecs` before each call naming a ReqGroup (each job's
ReqGroup for `warmReqGroupRecs`) and, for every ReqGroup named so far,
after each write call, noting each value the store's learned requirements
take. No replayed load then runs in the background or is held back. A
recorded `refreshReqGroupRecs` or `cachedReqGroupRecs` answer matches if it
is the answer of a cache that has not loaded the ReqGroup (nil, not
current) or one of its noted values with either current flag, and the
replayed call answered the latest noted value (as current, for
`cachedReqGroupRecs`). A recorded `reqStatChanges` stamp matches if it is
at most the replayed store's: the recording's loads saw some of the values
the probes load, so it cannot have counted more changes. A store whose
learned values are wrong, that never takes up a new sample, whose cache
reports a fresh value as not current, or whose stamp does not rise
therefore mismatches; one whose stamp rises more often does not. Since
every learned read is probed first, the replayed cache is always current,
so replay never exercises the stale, throttled or background path: refresh
interval handling, `refreshReqGroupRecsLater`'s loads, or a stale value
wrongly reported current. `TestReqStatCache` and `TestReqStatRefreshLimit`
(B1) cover those. Replay runs in End order, so a recorded load could have
seen a write with a later End that committed first, giving a value no
probe notes; if 1g.2 shows a lone learned-value mismatch beside concurrent
archives, check this first. The log store's learned values change only
when its folder folds a sample, so the 1g.2 replay folds (the D1 flush
hook) before each probe, or a probe can miss a value the recording saw.
On the Phase 2 store the replay folds with `foldFlushed` (the flush hook
without its seal), so the open history segment seals only when due, as
in a server; sealing at every probe left the Phase 0 recording's replay
with thousands of segments, which every later fold listed and every
history query read (bugfix 261130 item 10).

Arguments that are closures or live objects are recorded as data. A handle
(`*jobChangeAhead`, `*rerunGuard`, the func from `expectJobExitUpdate`) is
recorded as the `Start` of the call that returned it (0 for nil); replay
keeps a map from that id to the handle its own store returned and passes
the mapped handle (nil for 0 or unmapped). A `change` func is recorded as
the job it leaves: the wrapper passes the store a closure that calls
`change` and then encodes the job (the store holds the job's lock then); a
call whose store never ran `change` records the job unchanged.

| Call | Recorded | Replay |
| --- | --- | --- |
| `prepareJobChange` | job as `change` left it; result id | change = set the recorded fields; map result |
| `queueJobChangeAhead` | ahead id; job as `change` left it | same change; mapped ahead |
| `moveJobChangeAhead` | from, to, ahead id; result id | mapped ahead; map result |
| `discardJobChangeAhead` | job, ahead id | mapped ahead |
| `queueJobChange` (from 2026-11-30) | job as `change` left it | same change |
| `expectJobExitUpdate` | result id; calling the func records `expectJobExitUpdate.done` with that id | call the mapped func |
| `registerRerunGuard`, `releaseRerunGuard` | result id; guard id | map result; mapped guard |
| `storeNewJobsGuarded` | guard id with its member and dependent keys at entry | mapped guard given them (`setDependents`) first |
| `spendArchivedBytesByRepGroup` | budget's `remaining` at entry | fresh budget with that `remaining` |
| `reserveRunState` | job | call, then `WaitWithin(reserveDurableWait())` on the result; digest is the returned error |
| `resolveDependencies` | each `hasMembers` and `liveCommandVariants` query and answer (wrapped `groups`) | `groups` answering from those; an unrecorded query is a mismatch |
| `retrieveOldestCompleteJobsByRepGroup` | each `group(facets)` and `limit(group)` question and first answer | `query` answering from those; an unrecorded question is a mismatch |

The digest of `spendArchivedBytesByRepGroup` covers only whether it
returned an error, since stores price records differently (D3).

Methods removed in Phase 1: a store without
`updateJobRunStateDurableWithin(job, wait)` gets `reserveRunState(job)`
then `WaitWithin(wait)` on the result (digest not compared), and
`logReserveNotDurable` and `setBatchTuning` are skipped. Skipped calls
count in `skipped`, never as mismatches.

```go
type recordedCall struct {
	Start, End uint64 // global call sequence at entry and at return
	Method     string
	Args       []byte // Binc of the arguments as tabled above
	Digest     [32]byte
	Nanos      int64
	Write      bool
}

func replayRecording(ctx context.Context, path string,
	s store) (replayStats, error)

type replayStats struct {
	calls, skipped int
	mismatches     []replayMismatch
}

type replayMismatch struct {
	Seq    uint64
	Method string
}
```

`TestStoreReplay` runs `replayRecording` on `WR_STORE_REPLAY=<path>` against
a fresh log store, folding the store before each learned-requirements
probe as above (`replayRecordingFolding`, `jobqueue/store_record_test.go`),
and skips when the variable is unset; it is the gate's runner, not an
acceptance test of the harness.

**Package:** `jobqueue/`
**File:** `jobqueue/store_record.go`, `jobqueue/store_replay.go`,
`jobqueue/store_record_digest.go`
**Test file:** `jobqueue/store_record_test.go`

**Acceptance tests:**

1. Given a scripted workload (add 100 jobs in 2 calls, reserve/start/archive
   50, delete 10, modify 5, status by rep group, recent completions with a
   fixed cutoff, one kick through `prepareJobChange`/`queueJobChangeAhead`,
   one discarded change ahead, a guarded add, an archived-bytes spend, a
   dependency resolve) recorded against bbolt, when replayed against a fresh
   bbolt store, then `calls` equals the recorded count, `skipped` is 0 and
   `mismatches` is empty.
2. Given that recording, when replayed against a store whose
   `retrieveCompleteJobsByKeys` drops its last result, then `mismatches` is
   non-empty and its first entry has Method
   `"retrieveCompleteJobsByKeys"`.
3. Given a recording whose last frame is truncated by 3 bytes, when
   replayed, then it replays every complete frame and returns no error.
4. Given a bbolt recording with 3 `updateJobRunStateDurableWithin`, 1
   `logReserveNotDurable` and 1 `setBatchTuning` call, when replayed
   against a store without those three methods (each store, once C3 has
   removed them), then `skipped` is 2, `mismatches` is empty and the 3
   jobs are reserved in the replayed store.
5. Given a recording with two changes prepared and then queued in reverse
   order, when replayed against a bbolt store wrapped to note handles, then
   each `queueJobChangeAhead` received the handle its own job's replayed
   `prepareJobChange` returned, and the replayed jobs' changed fields equal
   the recorded ones.

Amended 2026-11-30 (phase 2 pre-gate item 5): with the change-ahead seam
removed, test 1's workload kicks through `queueJobChange` (a buried job, and a
job replacing another) and has no discarded or moved change; the committed bbolt
recording of it replays against a fresh log store with no mismatch and `skipped`
5, its 3 `prepareJobChange`, 1 `moveJobChangeAhead` and 1
`discardJobChangeAhead` calls. Test 5 becomes: given a log recording of two
changes queued in reverse order, when replayed against a fresh log store, then
`skipped` is 0, `mismatches` is empty and the changes are stored; and when
rewritten as bbolt recorded such changes (a `prepareJobChange` for each before
the first, each queued as `queueJobChangeAhead` with its prepare's handle) and
replayed, then `skipped` is 2, `mismatches` is empty and the changes are stored.

## B: Log engine (Phase 1)

### B1: Framing and scanning

As a wr developer, I want framed, CRC-checked records whose scan stops at the
first damage, so that recovery always yields a prefix.

**Package:** `jobqueue/wal/`
**File:** `jobqueue/wal/frame.go`, `jobqueue/wal/scan.go`
**Test file:** `jobqueue/wal/scan_test.go`,
`jobqueue/wal/scan_fuzz_test.go`

**Acceptance tests:**

1. Given frames for records `"a"`, `"bb"`, `"ccc"`, when scanned, then fn
   sees 3 records in order with Refs `{0,0,0}`, `{0,9,0}`, `{0,19,0}` and
   `end` is 30.
2. Given an s2 block of 64 records followed by a plain record, when the file
   is cut at every byte offset, then each scan returns either 0, 64 or 65
   records, never a partial block, and `end` is the offset after the last
   whole frame.
3. Given a frame whose length field has bit 31 clear and value 2^30 + 1,
   when scanned, then scanning stops there with no error.
4. `FuzzScan`: for any byte input, `Scan` does not panic, `end <= len`, and
   for a valid log of N records with one mutated byte, the records returned
   are the first k original records unchanged, k <= N. Seeds: empty input,
   one frame, one block, a block with a bad codec byte, a length of
   0x7fffffff.

### B2: Group-commit writer

As a wr developer, I want one writer goroutine that makes each batch durable
with one write and one fdatasync, so that small records never wait behind
page rewrites.

**Package:** `jobqueue/wal/`
**File:** `jobqueue/wal/writer.go`
**Test file:** `jobqueue/wal/writer_test.go`

**Acceptance tests:**

1. Given 1,000 goroutines each appending one record and waiting, when all
   return, then `Stats().Records` is 1,000, `Stats().Syncs` is less than
   1,000, and a scan of the file finds the header then 1,000 records.
2. Given a test sync hook that blocks the first sync for 200ms, when a
   record is appended, then `WaitWithin(50ms)` returns `(false, nil)` and
   `Wait()` returns nil after the hook releases.
3. Given a sync hook returning `EIO` once, when record a is appended and
   then record b in a later batch, then a's `Wait()` returns an error
   wrapping `syscall.EIO`, b's returns nil, b's Ref names file 2, nothing
   is written to file 1 after the failure, and file 2's header gives
   `prevFile` 1 and `prevEnd` file 1's size before a's batch.
4. Given `segmentSize` 4KiB and 100 records of 100 bytes, when appended,
   then at least 2 `.wal` files exist, records never span files, and Refs
   name the file each record is in.
5. Given a sync hook returning `EIO` for every sync and `walRetryCap`
   200ms, when 5 records are appended 100ms apart, then each `Wait()`
   returns an error wrapping `syscall.EIO` within 1s of its append and
   `onError` was called once per failed batch; when the hook is then
   cleared and the next record is appended, the writer's next sync
   attempt starts within 1s of that append (its backoff is capped at
   200ms; how long the sync itself takes is the disk's), that record's
   `Wait()` returns nil, a scan finds it in a file numbered above every
   earlier one, and `done` funcs were called with the same results the
   `Wait()`s returned.
6. Given a sync hook that blocks the first sync for 200ms, when 50 records
   are appended without waiting and `Close()` is called while the hook
   holds, then `Close()` returns nil after the hook releases, every
   record's `done` func was called with nil, a later `Append`'s `Wait()`
   returns `wal.ErrClosed`, and a scan finds all 50 records.

### B3: Block codecs

As a wr developer, I want s2 and zstd block helpers, so that adds compress in
their handler and history compresses per 64KiB block.

Uses `github.com/klauspost/compress` (already in `go.mod`; make it direct).
zstd uses `SpeedFastest` with no dictionary.

**Package:** `jobqueue/wal/`
**File:** `jobqueue/wal/codec.go`
**Test file:** `jobqueue/wal/codec_test.go`

**Acceptance tests:**

1. Given 64 frames of a repeated 1KiB command, when blocked with each codec
   and scanned, then all 64 records come back byte-equal and the block is
   smaller than 1/4 of the input.
2. Given a block whose codec byte is 9, when scanned, then scanning stops
   at the block with no error.

## C: Live tier on the log (Phase 1)

### C1: Flat codec

As a wr developer, I want a zero-allocation spec and run-state codec, so
that encoding is off the critical path.

The run state carries the persisted fields a transition changes after the
add as well as every `jobRunState` field (Records, "Flat run state"), so
that a state record alone keeps them across a restart, as bbolt's whole-job
writes do today.

```go
func appendFlatSpec(dst []byte, j *Job, ch codec.Handle) ([]byte, error)
func decodeFlatSpec(src []byte, j *Job, ch codec.Handle) error
func appendFlatRunState(dst []byte, rs *logRunState) []byte
func decodeFlatRunState(src []byte, rs *logRunState) error

// logRunState is jobRunState plus the fields Records' "Flat run state"
// names; newLogRunState snapshots them under j's read lock.
type logRunState struct {
	jobRunState
	UntilBuried, FailBumpsCleared uint8
	ModifiedReqs, FailedRunReqs   *scheduler.Requirements
	WaitingForDepGroups           []string
	ReleasedBy                    []uuid.UUID
}

func newLogRunState(j *Job) logRunState
func (rs *logRunState) applyTo(j *Job)
```

**Package:** `jobqueue/`
**File:** `jobqueue/store_flat.go`
**Test file:** `jobqueue/store_flat_test.go`

**Acceptance tests:**

1. Given a Job with every field `encodeJob` persists set to a non-zero value
   (including Dependencies, Behaviours, MountConfigs and Requirements.Other),
   when spec and run state are flat-encoded and decoded into a fresh Job,
   then it equals `decodeJob(encodeJob(j))`.
2. Given a 10KiB-command Job and a reused destination Job, when decoded
   1,000 times, then allocations per decode are 0 for the spec without a
   blob (`testing.AllocsPerRun`).
3. `FuzzFlatSpec`: any bytes given to `decodeFlatSpec` return an error or
   a Job, never panic.
4. Given a spec whose version byte is 2, when decoded, then the error wraps
   `errStoreVersionTooNew`.
5. Given the spec record of a zero Job and the run-state record of test 1's
   Job, when both are decoded into a fresh Job, then each `jobRunState`
   field and each field Records' "Flat run state" names equals test 1's
   decoded value, and every other persisted field equals the zero Job's.

### C2: Adds, envs, limits and rep group lookups

As a user, I want `wr add` to be durable before it replies, as today, and
faster.

`storeNewJobsGuarded` builds one s2 block per call containing a spec and
state record per new job (and any rglookup, depgroup and put-back spec and
state records the add makes), appends it and waits. A call over the block
size limit is split into several blocks, only ever between one job's
records (its rglookup, spec and state, or a put-back's spec and state) and
the next's, appended together with `AppendBlocks` and waited for together.
They always share one batch, so a failed batch fails them all and none is
applied. The one exception is a guarded add that defers a put-back (Write
path, Reviving): it writes that in a further block, in its own batch,
once the first has finished, so if the further block fails, the first
stays stored and applied. A crash before a batch is durable can still
leave a prefix of its blocks on disk: the jobs of earlier blocks recovered
without those of later ones, as bbolt's chunked adds
(`storeNewJobDataChunked`, `storeBatched`) can leave earlier chunks
stored, but never a later block without an earlier one. The add's jobs'
records come before its depgroup and put-back records, so such a prefix
never holds a put-back without the jobs it was put back for, and the
user's retried add writes what it lacks. Dedup, dependency handling and
the 260929 rule (a re-add never touches a queued or running job's record)
are unchanged. `storeEnv`,
`storeLimitGroups` and `storeRepGroupLookups` append their records and
wait.

**Package:** `jobqueue/`
**File:** `jobqueue/store_log.go`, `jobqueue/store_records.go`
**Test file:** `jobqueue/store_log_add_test.go`

**Acceptance tests:**

1. Given a log store, when 1,000 jobs are added in one direct
   `db.storeNewJobsGuarded` call, then the wal holds exactly one new outer
   frame, it is a block with codec s2, and it contains 1,000 spec records.
2. Given an added job that is running, when the same job is added again,
   then after reopen its state is still running with its ReservedBy.
3. Given an env blob stored twice, when reopened, then `count(kindEnv)` is
   1 and `retrieveEnv` returns the blob.
4. Given limit group `"g"` set to 5 then removed, when reopened, then
   `retrieveStoredLimits(["g"])` returns what it returns for a never-set
   group in bbolt (recorded by running the same steps under `bolt`).

### C3: Transitions and durable reservations

As a user, I want a job never handed to a runner before its reservation is
durable, even during a filesystem stall, so that a crash never runs it twice.

Each transition appends one state record. `persistReservation` calls
`reserveRunState(job)` and then `WaitWithin(reserveDurableWait())` on the
handle. On any failure it answers with no job; on timeout or any error
but `errDBClosed` it also undoes the reservation as below.
`logStore` returns the reserve record's `wal.Commit`. The bbolt store
queues the run state for its best-effort writer, as today's reservation
write does, and returns a handle that is done, with the drain's error, once
the drain covering it answers; `WaitWithin` selects on that against a
timer. A `Batch` of its own would commit out of order with the job's other
run-state and change records still queued for the best-effort writer, so
an older state could be stored over the reservation. The rules below live in the
server and are store-independent, so the bbolt store follows them from 1e
on too. The server undoes each per-reserve side effect that a release
undoes today:

1. releases the item to the ready sub-queue with no delay and no added
   attempt, with `q.ReleaseWith`, whose callback does steps 2 to 5 under the
   queue's lock, before any reserve can see the item. A job marked
   `RerunAfterRun`, because a dep group it depends on gained a member while
   its reservation was being handed out, waits on its dependencies as they
   are now instead, as a release does (`applyReleaseQueueChangeForRerun`):
   the server takes the mark, and `q.RequeueWith` moves the item to the
   dependent sub-queue with the same callback. A mark that arrives after it
   was taken, while the item is still running, or that the move could not
   apply, is applied once the item has left the run sub-queue
   (`applyRerunDependencies`). So the job does not run before the new
   member, then again after it;
2. calls `job.decrementLimitGroupsLocked(s.limiter)` under the job lock, as
   `runEndCallback` (for `finalizeReleasedJob`) and `ttrCallback` do, giving
   back the limit-group usage that `reserveWithLimits` took and
   `noteReserveLimitGroups` recorded. It must precede the item being
   reservable: a reserve of the ready item notes its own usage, which a later
   give-back would take instead, leaking the abandoned reservation's;
3. forgets the runner hold (`s.runnerHolds.forget`);
4. under the job lock sets State ready, clears ReservedBy and `handingOut`
   (which `handOutReservation` clears on hand-out), and gives back the
   details of the job's previous run that the reservation cleared (Exited,
   Exitcode, FailReason, Host, HostID, HostIP, Pid, ActualCwd, StartTime,
   EndTime, PeakRAM, PeakDisk, CPUtime and the std tails), so `wr status`
   still shows why a retrying job last failed. Amended 2026-12-10 (PR
   review pass 24, A8): it gives back the previous ReservedBy instead of
   clearing it (zero only for a job never run before), as no new run
   began, so the owner of a run released as lost can still report it
   (`ackAlreadyReleased`) and have its real end state and RAM bump
   applied;
5. records the reserved-to-ready change with
   `prepareJobChange`/`queueJobChangeAhead`, or with `queueJobChange` since
   the 2026-11-30 amendment to The store interface. Step 1's queue move is
   what moves status-feed counts back, from running to ready (or
   dependent), as the reservation moved them from ready to running;
6. logs `reserveAbandonedLogMsg` through `s.warns` and answers with no job,
   as when nothing is ready.

A job the user killed while its reservation was being handed out is not
released. On develop such a job was handed out and its first touch returned
kill, so its runner buried it as killed. Before step 1, under the job lock,
the server reads `killCalled`. If it is set, the server buries the job
through `releaseRun` instead of steps 1 to 5 (`buryKilledAbandoned`): the
bury is forced whatever the job's retries, with `FailReasonKilled` and a
stderr saying the command was not started, as the runner's
`buryKilledBeforeStart` gives. Like any release, it gives back the limit
groups once, forgets the runner hold, decrements the scheduler group count
(a buried job wants no runner) and queues the buried job's write, and the
status feed counts it from running to buried. Unlike the runner's bury,
it runs none of the job's on-failure or on-exit behaviours other than
Remove, which the bury honours as any does: no runner or workspace ever
had the job. Step 6 then logs `reserveAbandonedKilledLogMsg` instead. If
`killCalled` is not set, the server marks the job `abandoned` in the same
lock hold, in which it also takes step 1's `RerunAfterRun` mark, and
`Job.killableLocked` refuses any later kill until the next reservation
clears `abandoned`, so the user is told the job is not running
rather than told of a kill nothing will act on.

A release does not undo the rest, beyond the previous run's details step 4
gives back. The scheduler group count is not decremented:
the item still wants a runner, and the ready-added recount
(`accountForRunningJobs`) counts it as ready instead of running. A job
step 1 sends to wait on its dependencies wants no runner until it is ready,
so its count is decremented once the move is done, as a release's is. The
runner's `ClaimForReserve` claim stays, as it does today when the queue has
nothing ready; that runner then exits or reserves again.
`releaseRunsMovedOnFrom` is not called, as when nothing is ready. The
minted run token and the item's Reserves count are overwritten by the next
reserve. On `errDBClosed` it answers with no job and undoes nothing, which
is harmless: the limit usage and the runner's claim die with the manager.
Today `persistReservation` (`serverCLI.go`) hands the job out on
`errDBClosed`; answering no job instead is intended: it happens only at
shutdown, the reservation is not durable so recovery sees the job as
before it, and it keeps the invariant that no hand-out is ever
non-durable. The only visible effect is a runner getting no job while the
manager stops, which it already gets once the manager is gone, so it has
no CHANGELOG line.

On success `handOutReservation` restarts the TTR, as today. It checks the
reservation's handle with `WaitWithin(0)`; if it is not done it still
hands out but counts the job in the `"reservation wait"` line's
`notDurable` field (replacing `logReserveNotDurable`'s count), so any
non-durable hand-out is visible in the manager log. Each reservation
abandoned in step 6 is counted in that line's `abandoned` field (its wait
is observed too), since `s.warns` rate-limits `reserveAbandonedLogMsg`.
Removed: `updateJobRunStateDurableWithin`, `logReserveNotDurable`,
`errDurableWriteWaitExpired`, `ReserveWriteWait`, `setBatchTuning`.

```go
// reserveDurableWait is min(10s, ClientMinRequestTimeout/4), today's
// reservation write bound.
func reserveDurableWait() time.Duration
```

**Package:** `jobqueue/`
**File:** `jobqueue/serverCLI.go`, `jobqueue/store_log.go`, `jobqueue/db.go`
**Test file:** `jobqueue/store_reserve_test.go`

**Acceptance tests:**

1. Given a healthy log store, when a runner reserves a job, then it gets
   the job and, after a crash-reopen, the job is reserved with that
   runner's ClientID as ReservedBy.
2. Given `ClientMinRequestTimeout` 800ms (bound 200ms) and a sync hook
   holding every sync for 2s, when a runner reserves, then within 1s it
   gets no job, the item is in the ready sub-queue, Attempts is unchanged,
   and after the hold ends and the store is reopened the job is ready.
3. Given that held reservation, when the wal is scanned after the hold,
   then the job's reserve state record precedes its release state record
   and the release has the higher seq.
4. Given TTR 300ms and a sync hook delaying 150ms, when a reserved job is
   touched 250ms after hand-out, then it is not marked lost.
5. Given two state records for one key appended in reverse seq order
   (seq 7 with State buried, then seq 6 with State ready), when reopened,
   then the job is buried.
6. Given syncs held for 2s and a test hook making `persistReservation` skip
   its wait, when a runner reserves, then the next `"reservation wait"` line
   has `notDurable=1`; without the hook (test 2) it has `notDurable=0` and
   `abandoned=1`.
7. Given a job in limit group `"g"` with limit 1 and a sync hook returning
   `EIO` once, when a runner reserves with the job's scheduler group, then
   it gets no job, the item is in the ready sub-queue with Attempts
   unchanged, State ready, empty ReservedBy (the job never ran before) and
   `handingOut` false,
   `s.limiter.GetRemainingCapacity(ctx, ["g"])` is 1 (usage 0), and the
   status feed received a running-to-ready `jstateCount` delta for it; a
   second reserve with that group gets the job.
8. Given a test hook that drops the release record after a durable reserve
   timed out (test 2), when the store is reopened, then the job recovers as
   reserved by that ClientID, the wal holds no start record for it, and
   the server treats it as a reserved job whose runner vanished (as a
   bbolt store recovered with the same record does).
9. Given a sync hook returning `EIO` for every sync, when 3 adds are made
   within 2s, then each returns an error to the client, the server still
   answers a status request, and the captured log has exactly one
   `"wal write failed"` line with `failures` at least 1; when the hook is
   cleared, a fourth add succeeds and its job is live after reopen.
10. Given a bbolt store whose best-effort drain is held 300ms by a test
    hook, when `reserveRunState(job)` returns, then `WaitWithin(50ms)` on
    its handle returns `(false, nil)` and `WaitWithin(1s)` returns
    `(true, nil)`; with the hold at 2s and test 2's timeouts, a runner gets
    no job and the item is in the ready sub-queue.
11. Given that 2s hold and the abandoned reservation of test 10, when the
    store is closed while the drain is held, then close returns no error
    once the hold ends, the handle is done, `runtime.NumGoroutine()` is
    back within 1s to its value taken before the store was opened, and the
    test passes under `make race` with no race report.

### C4: Delete, modify and reruns

As a user, I want `wr remove` and `wr mod` to be durable and atomic, so
that a crash never resurrects or half-modifies a job.

Delete appends delete records, one block per call. Modify appends one block
per call: per job a modify record, the new spec, the new state, std records
copying the old key's std, and an rglookup of the new key under its RepGroup;
then a depgroup record per dep group not seen before (bbolt's modify writes
the same lookups). Put-backs (`storeLiveForRerun`) append spec and state
records, one block per call, and leave history as it is. A delete, modify or
put-back over the block size limit is split only between jobs, as an add is.
Rerun marks are state records.

**Package:** `jobqueue/`
**File:** `jobqueue/store_log.go`
**Test file:** `jobqueue/store_log_ops_test.go`,
`jobqueue/store_log_guard_test.go`

Rerun guard tests (9 to 11) run a server on a log store with running job d
depending on dep group `"g"` and an add of new member m to `"g"`.

**Acceptance tests:**

1. Given 3 live jobs, when 2 are deleted and the store reopened, then
   `count(kindLive)` is 1.
2. Given a modify of job k1 to key k2 whose block is truncated by 1 byte,
   when reopened, then k1 is live with its old spec and k2 does not exist.
3. Given a completed job put back live (`storeLiveForRerun`), when checked
   before and after reopen, then `checkIfLive` and `checkIfComplete` are
   both true, `retrieveCompleteJobsByKeys` returns it and
   `retrieveCompleteJobsByRepGroup` does not; when it is then deleted
   (`deleteLiveJobs`) and re-added with `ignoreAdded` true, then the add
   reports 1 already complete, stores nothing and `checkIfLive` is false.
4. Given a job that exited 1 with std `"o"`/`"e"`, when it then exits 0
   and the store is reopened, then `retrieveJobStd` returns empty and
   `count(kindStdOut)` is 0.
5. Given two jobs that exited 1 with std, when one is archived and the
   other deleted and the store reopened, then `count(kindStdOut)` and
   `count(kindStdErr)` are 0.
6. Given k1 exited 1 with std `"o"`/`"e"`, when modified to key k2, then
   `retrieveJobStd(k2)` returns `"o"`/`"e"` and `retrieveJobStd(k1)`
   returns empty, both before and after a checkpoint and reopen.
7. Given a running job with RerunAfterRun true, recorded by
   `storeRunningRerunMarks`, when archived and the store reopened, then the
   outcome is `archiveKeptLive`, `checkIfLive` and `checkIfComplete` are both
   true, its live record has RerunAfterRun false and ReservedBy zero, and
   `retrieveCompleteJobStatusByRepGroup` counts 0 complete.
8. Given live jobs k1, k2 and k3, each with a state record and an exit block
   (std `"o"`/`"e"`) snapshotted but not yet appended (test hook), when k1 is
   archived, k2 deleted and k3 modified to k4, and only then the held records
   are appended and committed, then `checkIfLive` is false for k1, k2 and k3,
   `count(kindLive)` is 1 (k4), `count(kindStdOut)` and `count(kindStdErr)`
   equal their values before the held appends, `retrieveJobStd(k4)` is
   unchanged, and re-adding k1 with `ignoreAdded` true reports 1 already
   complete and stores nothing; the same holds after reopen and after a
   checkpoint then reopen.
9. Given a test hook after the add's `AppendBlock` and before its commit
   (a sync hook holding that batch), when d's successful archive starts
   there, then it has not returned 100ms later; when the sync is released,
   the outcome is `archiveKeptLive` if the server's mark of d to run again
   claims d's key before the archive decides, and `archiveRemovedLive`, the
   add putting d back, if the archive decides first (on a server either
   order can happen; at the store level, with no server mark, it is always
   `archiveRemovedLive`, the guard keeping d live). Either way d's item
   state is `queue.ItemStateDependent` then `queue.ItemStateReady` once m
   completes, and d is reserved again; after reopen `checkIfLive(d)` is
   true.
10. Given d's archive appended but its commit held by a sync hook, when
    the add then runs, then it has not stored by 100ms; when the sync is
    released, d's archive outcome is `archiveRemovedLive`, the add puts d
    back (`checkIfLive(d)` true before and after reopen) and d runs again
    once m completes.
11. Given test 9's hold, when the held batch's sync returns `EIO`, then the
    add returns an error wrapping `syscall.EIO`, d's outcome is
    `archiveRemovedLive`, `checkIfLive(d)` is false and
    `checkIfComplete(d)` true before and after reopen; when m is added
    again, it succeeds and d is live and runs again once m completes.

### C5: Recovery

As an operator, I want a restart to rebuild exactly the acknowledged state,
quickly, so that recovery neither loses nor resurrects work.

**Package:** `jobqueue/`
**File:** `jobqueue/store_recover.go`
**Test file:** `jobqueue/store_recover_test.go`

**Acceptance tests:**

1. Given 500 random operations (add, reserve, start, archive, release,
   delete, modify, kick) applied to a log store and to an in-memory model,
   with 3 checkpoints at random points, when reopened, then recovered live
   jobs equal the model's (key, State, Attempts, ReservedBy, spec fields).
2. Given the last wal file with 10 garbage bytes appended, when reopened,
   then recovery succeeds, the file is truncated to its last good frame,
   and a warn line names the 10 bytes dropped.
3. Given a byte flipped in a wal file that is not the last, when reopened,
   then `openStore` returns an error wrapping `errStoreCorrupt` when no
   backup exists, and (run in 1f, with E2) restores from backup if one
   exists.
4. Given a sync error mid-run (B2 test 3) after which file 1 is given 50
   extra bytes past its header-recorded `prevEnd`, when reopened, then
   recovery succeeds, file 1 is truncated to `prevEnd`, the failed batch's
   records are absent, and later records in file 2 are applied.
5. Given wal file 2 deleted while file 3 exists, when reopened, then the
   error wraps `errStoreCorrupt`.
6. Given 100,000 live 1KiB jobs, when recovered, then the store's own heap
   growth (excluding returned jobs, measured after dropping them) is under
   40MB.
7. Given live k2 (running) and k3 (running, earlier exit 1 with std
   `"x"`/`"y"`), a sync hook holding one sync until three writes are queued
   and then returning `EIO`, when a 1-job add of new key k1, the archive of
   k2 and k3's exit 1 with std `"o"`/`"e"` are made into that batch, then
   each returns an error; `checkIfLive(k1)` is false, `checkIfLive(k2)` is
   true and `checkIfComplete(k2)` false, `retrieveJobStd(k3)` returns
   `"x"`/`"y"`, and with the hook cleared a retried add of k1 stores it
   (`checkIfLive(k1)` true, not deduped); the same answers hold after
   reopen and after the folder has run.
8. Given live job k reserved (Attempts 0), when the store is reopened, k
   is released (`updateJobAfterExitDurable`, exit 1) and the store is
   reopened again, then k is ready with Attempts 1. The same holds with a
   checkpoint written between the two reopens, and (run in 1f, with E1)
   when the first open is of a store converted from bbolt holding k
   reserved.

### C6: Checkpoints and spec addressing

As a wr developer, I want background checkpoints that bound recovery and
log size and keep every live spec addressable, so that lazy specs (design
D3) need no format change.

**Package:** `jobqueue/`
**File:** `jobqueue/store_checkpoint.go`
**Test file:** `jobqueue/store_checkpoint_test.go`

**Acceptance tests:**

1. Phase 1: given a checkpoint after 2,000 jobs were added and 1,000
   archived and folded, when it completes, then no wal file below its cut
   remains and reopening gives the same live set as before it.
2. Phase 2: given the same with the 1,000 folded into the open history
   segment, not yet sealed, when the checkpoint completes, then its backlog
   starts at the open segment's last commit (`histFrom` is F, so it holds
   none of the 1,000 completions) and no wal file below its cut remains,
   and reopening gives the same live set and all 1,000 completions, from
   the open segment, with none in the overlay; after the segment seals and
   another checkpoint runs, the same holds of the sealed segment. Until
   2026-11-27 this test said the wal files from the last sealed segment's
   position onward remain, as checkpoints once folded to their cuts first;
   since 2026-11-19 a checkpoint's backlog holds the records history has
   yet to fold instead (Checkpoints, step 2), and since 2026-11-28 the open
   segment holds every fold durably (Folder and history).
3. Given a test hook that kills the checkpoint after writing `.ckpt.tmp`
   but before rename, when reopened, then the previous checkpoint is used,
   the `.tmp` is gone, and the live set equals the model.
4. Given 1,000 live jobs, 100 of them with std, and a checkpoint that
   drops every earlier wal file, when each live entry's spec, last state
   and std Ref is read with `wal.ReadAt`, then it decodes to that job's
   spec, state and std (1,000 specs, 1,000 states and 200 std Refs, a
   stdout and a stderr for each of the 100).
5. Given 4 goroutines writing continuously during 3 checkpoints, when
   reopened, then the live set equals the in-memory model.

### C7: Lock and version

As an operator, I want two managers never to share a store and a store
written by a newer wr to be refused clearly.

**Package:** `jobqueue/`
**File:** `jobqueue/store_open.go`
**Test file:** `jobqueue/store_open_test.go`; test 4 in
`jobqueue/store_convert_test.go` (which may import bbolt, F5)

**Acceptance tests:**

1. Given a store held open, with its backup, a `dbFile + ".restoring"`
   and a `dbFile + ".corrupt"` beside it, when a second `openStore` runs
   with `managerDBOpenTimeout` 100ms, then it returns an error wrapping
   `ErrDBLocked` within 1s, and every file in and beside `dbFile` has its
   inode and sha256 unchanged (`TestStoreOpenLocked` covers this for every
   store kind).
2. Given `VERSION` containing `wr-store 2`, when opened, then the error
   wraps `errStoreVersionTooNew` and says "use a newer wr"; no file in
   `dbFile` changed.
3. Given an unreadable store directory (mode 0), when opened, then the error
   wraps `ErrDBUnreadable` and no restore is attempted.
4. Given a closed store directory, when `bolt.Open(dir, 0600,
   &bolt.Options{Timeout: time.Second})` runs (what a downgraded wr's
   `initDB` does), then it returns an error matching `syscall.EISDIR`,
   `openErrorThatIsNotCorruption` turns it into one wrapping
   `ErrDBUnreadable`, and the directory's file names and every file's
   sha256 are unchanged.

## D: History and folding

### D1: Folder into bbolt history (Phase 1)

As a user, I want status, history and learned requirements to answer as
today while history is written in the background.

Learned stats lag the folder harmlessly: schedulers read them only
through the cache (`currentReqGroupRecs`, `recommendedReqForGroup`), which
already reloads a req group at most once per refresh interval, so no path
reads them synchronously after an archive.

On the Phase 2 store these tests hold as written, a fold committing into the
open segment, which queries read and which a restart keeps (Folder and
history); a flush (test hook) folds, and also seals the open segment where a
test asks for sealed history.

Amended 2026-12-07: the log store's learned-requirement accessors live in
`jobqueue/reqstat_cache.go`.

**Package:** `jobqueue/`
**File:** `jobqueue/store_fold.go`, `jobqueue/store_history_bolt.go`,
`jobqueue/reqstat_cache.go` (amended 2026-12-09, PR review pass 22, A4:
`jobqueue/store_history_bolt.go` was Phase 1's and was deleted in 2d.1)
**Test file:** `jobqueue/store_fold_test.go`

**Acceptance tests:**

1. Given the folder paused by a test hook and rep group `"rg"` never seen
   before, when a job of `"rg"` is archived, then `checkIfComplete` is
   true, `retrieveCompleteJobsByKeys` and
   `retrieveCompleteJobsByRepGroup("rg")` return it,
   `retrieveOldestCompleteJobsByRepGroup("rg", limit 10)` returns it with
   count 1, `retrieveCompleteJobsRecent(before)` includes it,
   `retrieveLastCompletionTimeByRepGroup(["rg"])` is its EndTime,
   `retrieveCompleteJobStatusByRepGroup("rg", false)` counts 1 complete,
   `repGroupHasHistory("rg")` is true and `retrieveRepGroups()` includes
   `"rg"`.
2. Given that job, when the folder resumes and runs, then the same nine
   answers are unchanged and the overlay is empty.
3. Given 3 completions in req group `"q"` with PeakRAM 100, 100, 200; 2
   releases in `"q"` with FailReasonRAM (PeakRAM 300) and FailReasonTime;
   1 bury in `"q"` with FailReasonDisk (PeakDisk 50); and 1 release in
   `"q"` with FailReasonExit, PeakRAM 900 and required RAM 100 (a
   `shouldRecordHighPeakRAMStat` sample); then each released or buried job
   kicked, given a `wr mod` change (`modifyLiveJobs`) and a delay change
   (best-effort state record), when the folder is flushed (test hook: fold
   to `Writer.Durable()` and return), then the rise in `reqStatChanges()`
   and `refreshReqGroupRecs("q")` equal what bbolt gives for the same
   steps, and the wal holds exactly 4 exitstat records.
4. Given a fold killed after its bbolt transaction but before anything
   else, when reopened and folded again, then `count(kindComplete)` is
   unchanged (idempotent).
5. Given a fold hook that blocks the folder for 2s, when 100 archives are
   made meanwhile, then every `archiveCompletion` returns within 500ms and
   the `"db writer"` line has `writer=fold`.
6. Given the folder paused, a job archived and then put back live
   (`storeLiveForRerun`), when the folder resumes and the store is
   reopened, then before and after the fold `checkIfLive` and
   `checkIfComplete` are true, `retrieveLastCompletionTimeByRepGroup` and
   `repGroupHasHistory` still report it, and
   `retrieveCompleteJobsByRepGroup`, `retrieveCompleteJobsRecent` and
   `retrieveCompleteJobStatusByRepGroup` omit it.
7. Given scripted workloads recorded against bbolt (A5), each with every
   history query and a re-add with `ignoreAdded` true after each step:
   (a) archive then `storeLiveForRerun`; (b) a keep-live archive (rerun
   mark set while running); (c) archive, add of a new member to a dep group
   the archived job depends on (resurrection) and archive again; (d)
   archive, put back, `deleteLiveJobs`, re-add; when each is replayed
   against the log store with the folder paused and again with it flushed
   after every write call, then `mismatches` is empty.

### D2: History segments (Phase 2)

As an operator, I want completed jobs in immutable compressed segments, so
that history never rewrites pages and backup copies only new files.

Segment layout: s2 blocks (zstd before 2026-12-03, below) of at most 64KiB
uncompressed (a record bigger than that alone in a block of its own, as in
a checkpoint), each holding
completed-job records (key, `complete` seq, flat spec, flat final state)
and rglookup entries; then a plain frame for each rep group holding the keys
of its rglookups (as `repgroupToKey`), and a facets frame for each 16 blocks
holding the facets and usage of the records the key index names in them
(D3); then a
footer frame holding the block offsets, the folded position it covers, the
highest `complete` seq in it, and sorted sections equivalent to today's
history buckets for the jobs in it: key to Ref, rep group to the offset of
its rglookups frame, reverse dep group to keys, end time to Ref, rep group
end time, new learned-requirement samples,
the keys whose rglookups and reverse dep group postings a modify dropped,
and the offset of each facets frame, and, amended 2026-12-11 (D3), its
rglookups by key, its count deltas and the offset and per-class bounds of
each rep group's attributions frame; then a trailer (footer offset, CRC,
magic `WRHIST01`). In memory: the key index (key to Ref, about 50-100MB at
2.15M jobs), rep group to segment numbers,
reverse dep group to segment numbers, each segment's end-time range, each rep
group's latest end time, each dropped key's last dropping segment, the samples,
and each sealed segment's map of rep group to the offset of its rglookups frame
and the offset of each of its facets frames. A sealed segment is added to a
copy of the in-memory index, which replaces it, so a query reads the index it
took throughout without a lock. The index also holds the open segment
(Folder and history), whose footer so far is in memory (its key index,
rglookup and reverse dep group postings, drops, end times, rep group end
times and samples), which the folder adds each commit to under a lock of its
own, once the commit is durable, so that a query reads its records, through
the same lookups as a sealed segment's, from the moment its fold has dropped
them from the overlay; the fold frames that commits append, between the
blocks, are passed over by a sealed segment's readers, who go by the
footer's block offsets. The keys and rglookups a commit adds go into maps,
which the folder merges, once they hold an eighth as many as the rest and at
least 4,096, into sorted slices, as a sealed segment's footer holds them (80
bytes a key, 56 until the 2026-11-30 amendment below added each key's usage
and its times' zones, 40 until item 2b.3 added each key's start time and
class, and 16 an rglookup; amended 2026-11-29 and 2026-11-30): an hour of
production's completions and rglookups, about 300,000 and 1.2 million,
would take about three times as
much in maps alone. Footer sections are read on demand through a 64MiB LRU
of sections, not whole footers: a rep group's rglookups and a facets frame
are each read alone, so a query of a rep group reads its own rglookups,
not every rep group's (amended 2026-11-28, item 2b.3: with every rep group's
rglookups in one footer section, a `--limit 1` query of a rep group in every
segment of 2 million completions read every segment's whole footer on every
call once their rglookups outgrew the cache, 790-980ms against 230-345ms on
`history.bolt`). Decompressed record blocks are kept in a second 64MiB LRU
(D3), so a store's caches of history hold up to 128MiB. Outside the caches,
a running query also holds the blocks it has read ahead: up to
`histReadAhead` (32) decompressed blocks loading or waiting, plus the one
whose records it is giving, which has already freed its slot: 33 per running
query, about 2MiB of 64KiB blocks, more if one record exceeds a block.
Each record's facets also hold its usage, which a detailed status summary
adds (D3): PeakRAM, PeakDisk, CPUtime and the zones its StartTime and
EndTime have in its flat record, so the summary reads no record block
(amended 2026-11-30,
`.docs/bugfixes/261130-phase2-pregate-dd7315c3.md` item 1: reading every
record's block for its run state made the detailed RepGroup status 3.7-4.6x
slower than on bbolt, which skipped the Cmd bytes on its mmap; the footer
format went to version 3, and fold frames carry the usage too).
Amended 2026-11-30 (`.docs/bugfixes/261130-phase2-pregate-dd7315c3.md`
item 2): the footer no longer holds dep group to keys (`depgroupToKey`'s
equivalent, of each record's DepGroups) or dep groups seen, the index no
longer maps a dep group to segment numbers, and fold frames no longer carry
a record's DepGroups. Every fold and merge wrote them, but no query read
them: dependency resolution reads the live dep group membership and the
reverse dep group postings, and whether a dep group was ever seen is the
depgroup records (Records), which checkpoints keep. Dropping them took a
sealed segment of 100,000 completions, each in its own dep group and one
shared one, from 30.9MB to 18.4MB, its index from 12.7MB to 3.2MB of heap
and the open segment's builder from 35.3MB to 26.9MB; the footer format
went to version 4.
Amended 2026-12-03 (`.docs/bugfixes/261130-phase2-pregate-dd7315c3.md`
item 15): record blocks are s2 (its default encoder), not zstd. Each
block's codec byte names its codec (Log format), so a segment written
before then, or an open segment's commits written before then and
continued as s2 after a restart, reads as before; nothing else in the
format changes, and the footer version stays 4. A compaction rewrites the
segments it merges as s2. Fold frames, rglookups and facets frames and the
footer are plain frames, uncompressed, as before. On history of path-like
Cmds folded 5 to 130 at a time, s2 blocks decompress 2 to 3.7 times as
fast as zstd's (`SpeedFastest`), and segments are 13 to 22% larger for
1.4KB Cmds and 36% for 20KB (5,000 jobs: 2.3 to 5.3MB against 2.0 to
4.4MB, and 45.5 to 49.0MB against 33.4 to 36.1MB; bbolt's file held the
same jobs in 34.8MB and 131MB). s2's better and best encoders made
segments 3 to 12% smaller but no query faster, and encode about 1.8 and 23
times as slowly. Checkpoints keep zstd: no status query reads them.
A posting is valid only while the key index maps its key
to that segment's record, so a superseded record drops out without rewriting
segments; but an rglookup posting
is valid whichever segment holds its key's record, until a later segment drops
its key. A reverse dep group posting, which the add's dependent scan reads as
Phase 1 reads `reverseDepgroupToKey`, is valid the same way, as bbolt keeps a
key's postings across its completions and a modify drops them all: a segment
holds the postings of every completion it holds but those of a lower seq than a
modify of its key it also holds, as a fold of both into `history.bolt` puts them
(`dropSeqs`). While a converted store's `history.bolt` holds history from before
the first segment, a segment's drop of a key also hides that key's
`repgroupToKey` and `reverseDepgroupToKey` entries there (none since 2d.1,
2026-11-29: a conversion writes segments). Live keys are filtered
per query as listed under "Folder and history".

Amended 2026-12-07: the footer builder and the sort helpers live in
`jobqueue/store_segment_builder.go`.

**Package:** `jobqueue/`
**File:** `jobqueue/store_segment.go`, `jobqueue/store_segment_builder.go`,
`jobqueue/store_history.go`
**Test file:** `jobqueue/store_segment_test.go`,
`jobqueue/store_history_blocks_test.go`

**Acceptance tests:**

1. Given 10,000 completions folded with `histSegmentBytes` 1MiB, when
   sealed, then more than one `.hist` file exists, every block decompresses
   to at most 65,536 bytes, and every key is found by the key index.
2. Given a `.hist.tmp` left by a crash with a torn tail after its last fold
   frame, when reopened, then it is cut to that frame, the completions it
   holds are found through the open segment's key index (none in the
   overlay), and those after it are refolded from the log (count
   unchanged). Until 2026-11-28 the `.hist.tmp` was deleted and all its
   completions refolded, as nothing read the open segment (Folder and
   history).
3. Given a sealed segment with its trailer CRC damaged, when opened, then
   `openStore` treats the store as corrupt.
4. Given a job completed, put back, and completed again, when
   `retrieveCompleteJobsByRepGroup` runs, then it returns the job once,
   with the second run's EndTime.
5. Given 1,000,000 completed keys, when indexed, then heap growth of the key
   index is under 47MB (100MB at 2.15M keys). The index is a packed
   structure, not a Go map of keys: a sorted slice of fixed-size entries
   (the job key's 16 bytes, as every key the store holds is 32 hex digits,
   and its Ref; a lookup confirms the key against the record) per sealed
   segment, plus a small map for keys folded since the last seal.
6. Given history folded as zstd blocks, as written before 2026-12-03, into
   a sealed segment and an open one left by a close, then, reopened,
   folded as s2 blocks into that open segment, sealed, and into a new open
   segment, when each rep group's jobs and every key's job are read, from
   disk and from the block cache, after a reopen, and after a compaction
   into one segment, then they equal what was read before they were
   folded, the first segment's blocks are zstd, the second's zstd then s2,
   the rest s2, and the compacted segment's all s2; and a block of either
   codec whose compressed bytes are damaged under a matching frame CRC, so
   that they do not decompress, or decompress to records failing their
   CRCs, fails the read as corrupt and is not cached. Added 2026-12-03
   (`TestHistoryMixedCodecs` in `jobqueue/store_history_blocks_test.go`).

### D3: History queries on segments (Phase 2)

As a user, I want every status and history answer to equal today's.

`spendArchivedBytesByRepGroup` prices each history entry at the
uncompressed flat length of its spec and `complete` records, times
`archivedFlatScale` (unexported, per mille, fixed by test 4), so the guard
trips where today's Binc pricing does.

`retrieveOldestCompleteJobsByRepGroup`, which serves every limited status
query (`wr status` with `--limit`, `-z` across rep groups, offsets and
state, exit code and fail reason filters, and the status web page's job
lists), groups and orders each history entry by its facets (State,
Exitcode, FailReason and Lost, its class, and StartTime and EndTime) and
decodes only the entries it returns. It reads the facets of an entry in a
segment from the segment's facets (D2): a sealed segment's facets frame of
the entry's block, or what memory holds of the open segment's footer, which
each fold frame adds the facets of its completions to. So it reads no
record block of an entry it does not return, and the bytes it reads are
its rep group's rglookups and the facets frames of the blocks holding its
entries, not the records. An entry whose StartTime or EndTime UnixNano
cannot hold (the zero EndTime, or before 1678 or after 2262) has no facets,
and its record is read; a zero StartTime, of a job that never started, is
held as `math.MinInt64`, which no other StartTime is. Added 2026-11-28
(item 2b.3): until then the query read every record of the rep group for its
facets, which took 72s to over 120s on the 1g.3 soak's 11GB history. A zero
StartTime had no facets until 2026-11-30.

Amended 2026-12-11 (the 2g.3 gate failure,
`.docs/bugfixes/261203-customdb-pr-review-16aa1ad7.md`): the query no longer
visits each entry of its rep group, which, with each key's newest entry
found by searching every segment newer than its own, grew with the rep
group's history times its segments (22.7s for 1.45M completions in 58
segments). Each commit to a segment derives, from the rglookups, modifies and
completions it adds and the history before them, how many more or fewer of
each rep group's keys there are of each class (count deltas), and attributes
each key's newest completion to each rep group it newly counts in, with that
completion's seq, times and class. The fold frame holds both, and a sealed
segment's footer their sum and its attributions, a frame for each rep group
sorted oldest-started first, with each class's earliest bound in the footer.
The store sums every sealed segment's count deltas in memory. The query
counts each class from those sums, correcting them only for the keys whose
answer differs from history's folded one (those in the overlay, those looked
up or dropped by a modify that history has yet to fold, and those live with
a history entry, which the store keeps a set of), and finds the
oldest-started of each group it must return by merging the attributions of
the segments whose earliest bound could come first, checking each against
its key's newest completion. A query's group must therefore depend on a
job's class alone. To know a key's rep groups when a commit derives, each
sealed segment's footer also holds its rglookups by key, which memory holds
as it does the key index (about 20 bytes an rglookup). A limit 1 query of
1.5M completions in 60 sealed segments took 7ms cold and 0.2ms warm, against
9.8s, and `retrieveCompleteJobStatusByRepGroup` without details, which
counts the same way, 20-30µs against 7.5s.

`retrieveCompleteJobStatusByRepGroup` with details (`wr status` details and
the status web page) reads each segment entry's usage from the same facets,
in key order, so it reads no record block but those of entries with no
facets, each once. Amended 2026-11-30
(`.docs/bugfixes/261130-phase2-pregate-dd7315c3.md` item 1): it read every
record's block for its run state, decompressing each whole spec, 147ms
against bbolt's 40ms for 10,000 jobs of 20KB Cmds.

`retrieveCompleteJobsByRepGroup` (the status web page's search and `wr
status` showing every job, fully decoded) reads each segment block holding
an entry of the rep group once, decompressing it whole. Each fold writes
its completions grouped by rep group (Folder and history), as a conversion
writes rep group by rep group (E1), so that of a fold whose completions
span several blocks a query of one rep group does not decompress the
others' records too. Each fold ends its block, though, and a fold of a
store's ordinary completion rate fits in one block or a few, so a query
still reads about a block per fold holding its records, which every rep
group completing in that fold shares. Decompressing those blocks is most
of the query's time, so it reads and decompresses up to 32 of a segment's
blocks at once, ahead of the one whose records it is decoding, and keeps
the decompressed blocks in a 64MiB LRU of its own (D2), by segment number
and block offset, which it reads a block from instead while it holds it.
Nothing is invalidated: a running store never writes other bytes at a
segment number and offset a query can read (a block a commit wrote stays
at its offset when its segment seals, a failed commit's blocks are in no
index, and a merge, which numbers its segment as its run's last, runs only
with the store closed, whose caches go with it). Amended 2026-12-02
(`.docs/bugfixes/261130-phase2-pregate-dd7315c3.md` item 15): of 10,000
jobs of 20KB Cmds of two rep groups completing interleaved in one fold, in
log order a query of one took 226ms against bbolt's 158ms and grouped it
is level. History built at ordinary rates (a fold every 5 to 30
completions, of 10 to 50 rep groups, Cmds of varied text) read 1.3 to 8
times slower than bbolt, from zstd decompressing at about 500MB/s on the
test host what bbolt's mmap reads without decompressing; no zstd decoder
or encoder setting decompresses it much faster (item 15). Reading ahead
brings a query of blocks the cache does not hold to 0.8 to 2.6 times
bbolt's time on an 8-CPU host, and a query of blocks it holds is 2 to 4
times faster than bbolt's. Amended 2026-12-03 (item 15): segments are
written as s2 blocks (D2), which decompress 2 to 3.7 times as fast, so a
query of blocks the cache does not hold takes about 20% less time than
on zstd blocks (0.7 to 2.6 times bbolt's), still behind bbolt where its
blocks are mostly other rep groups' records; one of blocks the cache holds
is unchanged. `BenchmarkRepGroupFullDetails` (`make speed`) times both on
such history.

Amended 2026-12-07: the read-ahead helper `eachInOrder` lives in
`jobqueue/store_readahead.go`.

**Package:** `jobqueue/`
**File:** `jobqueue/store_history.go`, `jobqueue/store_facets.go`,
`jobqueue/store_readahead.go`, and (amended 2026-12-09, PR review pass 22,
A4) `jobqueue/store_history_read.go` and `jobqueue/store_history_page.go`,
which hold these queries
**Test file:** `jobqueue/store_history_test.go`,
`jobqueue/store_history_limit_test.go`,
`jobqueue/status_summary_decode_test.go`,
`jobqueue/store_history_fold_test.go`,
`jobqueue/store_history_blocks_test.go`

**Acceptance tests:**

1. Given the A5 workload recording and the four D1 test 7 recordings (all
   made against bbolt), when replayed against the Phase 2 store with
   segments sealed after every write call, then `mismatches` is empty.
2. Given rep group `"big"` with 50,000 completions over 5 segments, when
   `retrieveCompleteJobStatusByRepGroup("big", false)` runs, then it reports
   50,000 complete and reads no record block (footer reads only, counted by
   a test counter).
3. Given `retrieveOldestCompleteJobsByRepGroup` with a limit of 10 on that
   group, when run, then it returns the 10 oldest by StartTime and counts
   50,000.
4. Given a production-shaped completed job (300-byte Cmd, 60-byte Cwd,
   40-byte RepGroup, 30-byte ReqGroup, 3 DepGroups and 2 Dependencies of
   20 bytes, Requirements with RAM, Time, Cores, Disk and one Other entry,
   one Behaviour, EnvKey, Host, HostID, IP, StartTime, EndTime, PeakRAM,
   CPUtime), when n copies are priced against `maxArchivedBytes` by both
   the Phase 2 pricing and `len` of today's Binc record, then the count
   at which `ErrArchivedHistoryTooBig` trips differs by at most 10%.
5. Given a rep group's history, open or sealed, grown tenfold, when
   `retrieveOldestCompleteJobsByRepGroup` runs with a limit of 1 (and
   with a filter and a limit of 3), then it reads as many record blocks
   and decodes as many jobs at both sizes, and returns the oldest-started.
   Added 2026-11-28 (item 2b.3).
6. Given a rep group in each of 8 sealed segments and a footer cache too
   small for every segment's rglookups, when a limited query of it runs
   twice, then the second reads no footer section from disk. Added
   2026-11-28 (item 2b.3).
7. Given jobs of varied facets (classes, StartTimes shared, StartTimes
   UnixNano cannot hold, one on a lost job, and an EndTime UnixNano cannot
   hold on a job sharing its StartTime), when they are archived in bbolt
   and in a log store's open, sealed and half-sealed segments, then every
   limited query answers the same in each. Added 2026-11-28 (item 2b.3).
8. Given a rep group of 300 archived jobs with 32KB Cmds, varied usage, a
   non-UTC zone and every 23rd never started, folded into the open segment
   and then sealed, when `retrieveCompleteJobStatusByRepGroup` runs with
   details, then it equals the summary of the fully decoded jobs and reads
   no record block from either. Added 2026-11-30
   (`TestStatusSummaryWithoutDecodingHistory`).
9. Given two rep groups of 300 archived jobs with 20KB Cmds, archived
   interleaved and folded in one fold, when each's jobs are read fully
   decoded from the open segment and then a sealed one, then they equal
   what was read before the fold, and the two reads together read no more
   blocks than the segment holds plus one. Added 2026-12-02
   (`TestRepGroupFullDetailsFromSegments`).
10. Given two rep groups' jobs of 20KB Cmds completing in turn, one of each
    folded at a time, when each's jobs are read fully decoded from the
    sealed segment, then each reads every block: each fold ends its block,
    which holds both rep groups' records whatever their order. Added
    2026-12-02 (`TestRepGroupFullDetailsFromSegments`).
11. Given a job completed under rep group zzb, then added again under rep
    group aaa and completed again, both completions folded in one fold, when
    the history is read before the fold, after it, once sealed and after a
    reopen, then both rep groups have history and their last completion
    times are each's completion's EndTime: grouping the fold's completions
    by rep group writes the newer record first, and the older's end time
    still stands. Added 2026-12-02 (`TestLogStoreHistoryFolded`).
12. Given a rep group's jobs of varied Cmds completing among 3 others', 5
    folded at a time, the first folds sealed and the rest in the open
    segment, when its jobs are read fully decoded reading blocks ahead and
    reading one block at a time, then the jobs, and the order of their
    records, are the same, each block is read from disk once, a second
    read reads no block from disk, nor does one once the open segment has
    sealed; a block cache smaller than the blocks read holds no more than
    its size and a second read reads again what it dropped; and a damaged
    block fails the read as corrupt and is not cached. Added 2026-12-02
    (`TestHistoryBlockReads`, `TestEachInOrder`).
13. Given that history in 3 sealed segments, read, then the store closed
    and compacted into one segment numbered as the last, at some of the
    same offsets, when the reopened store reads the rep group, then it
    gives the jobs read before. Added 2026-12-02 (`TestHistoryBlockReads`).

## E: Lifecycle (Phase 1, history parts Phase 2)

### E1: Automatic conversion

As an operator, I want my existing bbolt database converted on the first
`wr manager start`, with progress shown and the old file kept for rollback.

Steps, crash-safe: (0) validate the source: open it read-only with
`bolt.Open` (which checks both meta pages' magic, version and checksum);
(1) if the source is at `dbFile` and the pre name `dbFile + ".bolt-pre-" +
v` (`v` = `ServerVersion`, or `dev` when empty) already exists, refuse
with `errBoltPreExists` naming it, renaming and overwriting nothing; check
free space on `dbFile`'s filesystem is at least the bbolt file's size, else
`errNotEnoughSpace` naming needed and available bytes; (2) create
`dbFile + ".converting"` and write `SOURCE` naming the pre name, fsync;
(3) rename `dbFile` to the pre name; (4) build the store inside
`.converting` (Phase 1: checkpoint of live jobs with run-state overlays and
rerun marks applied, envs, limits, depgroups, std, and `history.bolt` from
the history buckets, stats included; Phase 2: `.hist` segments
instead), its records taking seqs 1, 2, ... with the highest in the
checkpoint header, so the first open's counter starts above them (Recovery
step 5); (5) fsync, rename `.converting` to `dbFile`, fsync the parent,
then delete `dbFile/SOURCE` (recovery deletes a leftover one). The bbolt
file at the pre name is kept for rollback. At open, an existing
`.converting/SOURCE` resumes: clear the rest of `.converting` and redo from
step 0 on the source (at `dbFile` or the pre name). A `.converting` with no
`SOURCE` (a crash in step 2) is removed and conversion starts at step 0.

Corrupt source: an error from step 0, or an error or recovered panic of
bbolt's reading the source during step 4 (damaged pages or meta), that
`openErrorThatIsNotCorruption` does not claim, means the source is corrupt.
Then rename the pre name back to `dbFile` if step 3 ran, fsync the parent,
`os.RemoveAll` `.converting`, and restore as E2 order step 8 with today's
corrupt-db message. Renaming back first means a crash in between resumes on
the file at `dbFile`, which fails the same way again. A claimed error is
returned as today with nothing renamed back or restored (a resumed run sees
`SOURCE` and retries). So a corrupt bbolt file never loops on resume.

Not corrupt: a record bbolt reads but the converter cannot, which is an
undecodable live or complete job, a key in `jobslive` or `jobscomplete`
that is not a job key, or a limit shorter than 8 bytes. Undo the conversion
as for a corrupt source, then fail the start with `errBoltUnconvertible`
naming the bucket, key and problem, restoring nothing, so `dbFile` is the
untouched bbolt file, as bbolt's start fails today on an undecodable live
job. A `SOURCE` that names no pre name of `dbFile` fails every start with
`errBadConvertSource`, renaming, removing and restoring nothing. Any other
failure in steps 3 to 5, such as a write error on the new store, a
cancelled context or a panic in the converter's own code, is returned as it
is, leaving `.converting` and `SOURCE` for the next start to resume.

Amended 2026-12-04: a resumed conversion whose `dbFile` is not a bbolt
file and whose pre name, named by `SOURCE`, has nothing at it fails every
start with `errConvertKeptBoltGone`, naming the pre name and saying to put
the bbolt file back there or remove `.converting`. It renames, removes and
restores nothing, as whatever is at `dbFile` is no file the conversion
wrote, so it is not a corrupt source. When the bbolt file is at the pre
name, step 3 left `dbFile` empty, so anything there is not the store's:
a resumed conversion fails every start with `errConvertDBFileTaken`, not
as corrupt and before building anything, and undoing a conversion never
renames the pre name over it. Either way the pre name, `.converting` and
`SOURCE` are left to resume once whatever is at `dbFile` is moved away.

Amended 2026-12-05: a read error is never evidence of damage. bbolt v1.4
drops the error of each read it makes of a file for its page size (its
first page, then each place it tries for the second meta page) and returns
`ErrInvalid`, as for a damaged file. So when opening the source, in step 0
or step 4, or a bbolt backup being restored (E2), gives `ErrInvalid`, those
reads are made again without bbolt, and the error of one that fails other
than at the file's end is `ErrDBUnreadable` in place of `ErrInvalid`,
whatever its errno (EIO, ESTALE, ETIMEDOUT, ENXIO or any other; this
applies only to the re-read, not to `openErrorThatIsNotCorruption`'s list),
so the start fails and renames, removes and restores nothing. The error
names the file as 2d.2 does: `dbFile` as configured while the source is
there, the pre name after step 3, and the backup for a restore. When every
read succeeds the source is opened again, as a fault that has passed is not
damage either: that open's success is used, and any other error of it is
classified as the first open's would be. Only `ErrInvalid` from both opens,
with every read between them succeeding, is corruption. A resumed
conversion whose pre name holds something other than a regular file, such
as a directory or a symlink, fails every start with `ErrDBUnreadable` and
leaves it, `dbFile`, `.converting` and `SOURCE` as they are.

Amended 2026-12-06 (PR review pass 6, A7): `SOURCE` is read only if it is
a regular file: its open follows no symbolic link and waits for no writer,
and the opened file must be a regular one. Anything else at `SOURCE`, such
as a directory, a named pipe, a socket or a symbolic link, even one to a
regular file, fails every start with `ErrDBUnreadable`, never
`errStoreCorrupt`, naming `SOURCE` and saying to move it away and put back
the regular file naming the kept bbolt file, or remove `.converting` if
`dbFile` is the database to use. It renames, removes and restores nothing.
At most 256 bytes of `SOURCE` are read; one longer than 255 bytes, the
most a file name can be, is `errBadConvertSource`. Before this, a named
pipe at `SOURCE` hung the start forever with the store lock held, and a
dangling symbolic link there was taken for a crash before `SOURCE` was
written, so `.converting` was removed. A `.converting` that is not a
directory fails the start too (E2 order, step 2); before, it was removed.

Amended 2026-12-09 (PR review pass 16, A7): bbolt maps the source, and
reading a mapped page the file does not hold, or one that cannot be read
in (EIO paging over NFS), is a memory fault: a fatal error no recover
catches. A source cut short below its meta's high-water mark (page count
times page size) passed step 0, which reads only the meta pages and the
root, then killed the manager in step 4 on every start, so a corrupt
bbolt file looped on resume. Now every open of the source, in step 0, in
step 4 and in a restore of a bbolt backup (E2), refuses a file shorter
than that mark as corrupt (`errBoltTruncated`): no commit leaves one so.
Steps 0 and 4 and that restore read the source with
`debug.SetPanicOnFault` on their goroutine, so a fault panics instead,
including one inside the codec, which recovers it as an error. Having
found every page the meta names inside the file, a later fault is a read
error, not damage, as above: `ErrDBUnreadable` (`errBoltPageFault`),
renaming, removing and restoring nothing, so the next start resumes. Should
the file have been cut short since, that start's step 0 finds it corrupt.
A fault is not the converter's own panic, so it is never
`errConvertPanicked`.

Amended 2026-12-10 (spec-free pass 1, A7), revised 2026-12-11 (spec-free
passes 2 to 4, A7): a failure of step 3 once its rename is done (its
directory fsync), of step 4, or of step 5 before its rename is done, that
leaves the conversion for the next open to resume says where the
bbolt file is kept and the conversion left, and what to do: nothing, as
it resumes when the database is next opened (once the reported problem is
resolved, for `ErrDBUnreadable`, such as an EIO opening the kept file), or
rename the pre name back to `dbFile` and remove `.converting` to keep
using the bbolt file. That includes an error reading the bbolt file that
is not taken for corruption, so not abandoned. A manager start adds
", then start wr again"; `wr manager compact` does not. It still wraps its
cause. A failure of step 5's rename while something is at `dbFile`, such as
a new database an older wr manager made while the store was built, is
instead `errConvertDBFileTaken`, saying to move it away to resume, as the
next start cannot resume until it is, and renaming the pre name back would
fail or replace it. That next start refuses with the resumed
`errBoltPreExists` below when what is at `dbFile` is a bbolt file, and
with the `errConvertDBFileTaken` a resumed conversion's start gives
(amended 2026-12-04) otherwise; either leaves the files as they are.
One that says what to do already, as a manager start's advice does for
`errStoreNameTaken`, is not advised twice, and an `ErrDBUnreadable` is
given this advice in place of a manager start's "so resolve the reported
problem and start wr again". Step 1's `errBoltPreExists` says the file at
the pre name may be an older copy of the database and to move it aside;
for a resumed conversion, whose bbolt file is at `dbFile`, it says instead
that `SOURCE` names the pre name as where the conversion keeps the bbolt
file, that `dbFile` is a bbolt file and one of the two was written since
the conversion was interrupted, and to move aside whichever is not the
database to use, never calling either an older copy, as either may be
the database. A manager start adds "and start wr again" to both. Before,
neither said what to do.

Accepts bbolt schema 0, 1 and 2. In step 0 it reads the stamp as
`readOnlyDBFileSchemaVersion` does and refuses, renaming nothing and creating no
`.converting`, a malformed stamp (`errBadDBSchemaVersion`) or a newer schema
(`checkDBSchemaVersion`'s `errDBSchemaTooNew`, "use a newer wr"); neither is a
corrupt source. Schema 0 is needed for real production DBs: `db_schema.go`
defines it as a DB with no recorded version, which older wr wrote. In every
schema, StdOutC/StdErrC of complete records are dropped. A missing bucket reads
as empty, except where `initDB` back-fills one today: `depgroups` is derived
from `depgroupToKey` (Records); `jobLookupEntries` is a bbolt-only reverse index
the converter never reads. No other bucket is back-filled (`repgroups` and the
rest are created empty), and the schema 1 and 2 bumps only record a version, so
nothing else is derived. Progress uses
`internal.DBUpgradeConvertState = "convert database"` with Processed/Total
in jobs; `IsDBUpgradeState` returns true for it.

Amended 2026-11-29 (item 2d.1), step 4's history: sealed `.hist`
segments, each sealed at `histSegmentBytes` of records and covering the
start of wal file 1, the checkpoint's `histFrom`; a bbolt file with no
history gets one empty segment. Each `repgroupToKey` entry, in its
order, so rep group by rep group, is an rglookup, followed by its key's
complete record (std dropped) unless an earlier entry's was; the complete
records no rglookup names follow in key order. Then come each
`reverseDepgroupToKey` posting, which takes no seq as no record holds it,
and each sample of `jobRAM`, `jobDisk` and `jobSecs`. These postings are
the only ones the segments get: a converted complete record puts none
for the dep groups its job depends on, as a folded one does, since a
modify before the upgrade deleted the job's postings while its
`jobscomplete` record kept the old Dependencies, so deriving them would
have an add to an old dep group put back a job bbolt would not. The last segment's
footer also gets an empty posting for each `repgroups` rep group no
rglookup names and each `repgroupEndTime` entry, which can be later than
any complete record of its rep group holds. `depgroupToKey` and
`endTimeToKey` are not copied: a segment derives its end times from its
records, as the folder's do, and holds no dep group to keys (D2, amended
2026-11-30). Putting a rep group's records together keeps a query
of it to few blocks and facets frames (D3), where key order would spread
every large rep group over every block. Each complete record is read
through a `Get`, a random read when jobscomplete is not cached; counting
has read every record once by then. The build holds the set of keys it
has converted (about 50MB at 2.27M jobs) and one segment's footer.

A store holding `history.bolt`, which only this branch's builds before
2026-11-29 wrote (no release did), is refused at open with
`errStoreHistoryBolt` naming it, restoring and changing nothing: reading
history from segments alone would lose what it holds. Its bbolt file,
kept at a pre name, converts again once the store is moved aside.

```go
func convertBoltDB(ctx context.Context, dbFile, name string,
	upgrade *dbUpgradeReporter) error

// buildStoreFromBolt is step 4: it reads boltFile read-only and writes a
// store into the empty directory dir.
func buildStoreFromBolt(ctx context.Context, boltFile, name, dir string,
	upgrade *dbUpgradeReporter) (err error)
```

Amended 2026-12-09 (PR review pass 22, A7): both take `name`, the name
their errors give the file they read, as the 2026-12-05 amendment above
has it (`dbFile` as configured, or the pre name after step 3).

**Package:** `jobqueue/`, `internal/`
**File:** `jobqueue/store_convert.go`, `internal/db_upgrade_status.go`
**Test file:** `jobqueue/store_convert_test.go`

**Acceptance tests:**

1. Given a bbolt DB built by `*db` with live jobs (some with run-state
   records and rerun marks), completed jobs, std, envs, limits, stats,
   duplicate rep group lookups and dep groups, when the manager starts,
   then `dbFile` is a directory, `dbFile.bolt-pre-dev` has the original's
   sha256, and the A5 query set over all keys and rep groups gives equal
   digests for bbolt and the converted store.
2. Given a schema 0 bbolt DB with StdOutC on complete records, when
   converted, then no history record holds std and the completed count is
   unchanged; schema 1 and 2 DBs convert too. Given a schema 0 DB with no
   `jobslive` and no `depgroups` bucket (so `initDB` accepts it) whose
   `depgroupToKey` holds groups `"d"` and `"e"`, each with one complete
   member, when converted, then jobs added depending on `"d"`, on `"e"` and
   on never-seen `"f"` get the same `resolveDependencies` results and
   `depGroupEverSeen` answers as on a copy of the DB opened by `initDB`.
3. Given a test hook crashing in step 2 before `SOURCE` is written, after
   each of steps 2, 3, 4 (mid-build) and before 5, when started again,
   then each yields the same store as an uninterrupted run and the bbolt
   file's sha256 is unchanged.
4. Given a free-space hook reporting 1 byte less than the bbolt size, when
   started, then the error wraps `errNotEnoughSpace`, `dbFile` is still the
   untouched bbolt file and no `.converting` exists.
5. Given a conversion in progress, when the sidecar is read, then State is
   `"convert database"`, Processed rises to Total, and
   `IsDBUpgradeState("convert database")` is true.
6. Given a finished conversion, when `dbFile` is listed, then it holds no
   `SOURCE`, and `dbFile.bolt-pre-dev` exists with the original's sha256.
7. Given a bbolt DB stamped schema `currentDBSchemaVersion + 1`, when the
   manager starts, then the error wraps `errDBSchemaTooNew` and contains
   "use a newer wr"; given one whose stamp is 4 bytes, the error wraps
   `errBadDBSchemaVersion`; in both, `dbFile` is still the untouched bbolt
   file, no `.converting` or `.bolt-pre-` file exists and no restore ran.
8. Given a bbolt `dbFile` and an existing `dbFile.bolt-pre-dev`, when the
   manager starts, then the error wraps `errBoltPreExists` and names
   `dbFile.bolt-pre-dev`, both files are byte-identical to before, no
   `.converting` exists and no restore ran.
9. Given a conversion that crashed after step 3, its pre name moved away
   and a non-bbolt file at `dbFile`, with or without a store backup, when
   the manager starts twice, then each error wraps
   `errConvertKeptBoltGone`, not `errStoreCorrupt`, and names the pre
   name; `dbFile` is unchanged and `.converting` holds only `SOURCE`.
   Given instead a valid or a corrupt source at the pre name and a file,
   or an empty directory, at `dbFile`, each error wraps
   `errConvertDBFileTaken`, not `errStoreCorrupt`, and names `dbFile`; no
   build ran, `.converting` holds only `SOURCE`, and the pre name and
   `dbFile` are unchanged.

### E2: Open, restore and corruption

As an operator, I want the restore-from-backup behaviour of today for the
new store.

`openStore` order, all under the lock (C7), which it takes first:

1. Dev wipe (E3).
2. If `dbFile` is absent and `dbFile + ".corrupt"` exists, rename
   `.corrupt` back to `dbFile` and fsync the parent, as a restore
   interrupted between its two renames left it, and it can be the only
   copy of the data (a self-contained file restored by step 5). If
   `dbFile` and `.corrupt` are both absent and `dbFile + ".sync"` exists,
   rename it to `dbFile` the same way: it is the remote database a cloud
   teardown killed between its two renames left (E7), and `BackupDB`
   only ever renames a whole backup to that name; the open logs a
   warning that it recovered the database from that `.sync` file, so a
   stale one used in place of `dbBkFile` can be seen. If `dbFile` exists and
   is not a directory while `.corrupt` exists, something other than a
   restore made `dbFile` (a bbolt-kind or older wr open after the crash),
   so either can be the only copy, and the open returns an error naming
   both and removes nothing. Otherwise
   `os.RemoveAll` any leftover `dbFile + ".restoring"`, and
   `dbFile + ".corrupt"` when `dbFile` is a directory, as restore step 3
   always leaves it.
3. Resume conversion.
4. `dbFile` absent: restore (below), or create an empty store (`VERSION`,
   empty checkpoint) when there is no backup.
5. `dbFile` a self-contained file: restore it, then remove the file;
   message `"restored db directory <dbFile> from self-contained backup
   file"`.
6. `dbFile` bbolt (either meta page's magic): convert (E1); a corrupt
   source goes to 8.
7. `dbFile` a store: recover; on `errStoreCorrupt`, go to 8.
8. Otherwise (unrecognised, or corrupt from 6 or 7): restore from the
   backup with today's "corrupt (?) db file" messages; with no backup, or
   a backup that fails restore step 2, return the error as today with
   `dbFile` untouched.

Amended 2026-11-29 (item 2d.1): a `dbFile` that is a symbolic link is
followed, link by link (at most 40, as Linux follows, else `ELOOP`), to
the path the last names, whether or not anything is there; a relative
target is resolved from its link's directory, with that path's directory
links followed before any `..` in it, as the kernel does. That is done
once the lock is taken beside `dbFile` as configured. Every step above
then works at that path, as the bbolt store opened or created its file
at a link's target. The `.upgrade` sidecar, like the lock, stays beside
`dbFile` as configured, where `wr manager start` and `wr manager status`
read it and the bbolt store wrote it. A `.corrupt` beside a `dbFile`
that is a link is refused as beside any `dbFile` that is not a store
directory, since a restore leaves it at the target. Before this, a
dangling link failed the open (`mkdir <db>: file exists`), and a
conversion or restore renamed or replaced the link itself, building the
store beside it.
Amended 2026-11-29 (item 2d.2): the open's errors name `dbFile` as
configured, not the link's target. As the lock is beside `dbFile` as
configured alone, two managers configured through different links to one
target do not exclude each other, where bbolt's flock on its file did;
configure every manager of a store with the same `managerdbfile`.
Amended 2026-12-01 (phase 2 pre-gate item 6): a cloud teardown (E7) is
not an open, and renames a `ManagerDBFile` that is a symbolic link, not
its target. With an S3 `ManagerDBBkFile`, `wr cloud teardown`
(`moveLocalDBAsideForS3`) only sets the database aside, renaming the
link, unless it dangles, to `ManagerDBFile + ".old"`
(`setLocalDBAside`); nothing is synced. Otherwise `syncLocalDB` writes
the remote database to `ManagerDBFile + ".sync"` and renames that to
`ManagerDBFile`. Before the rename, `freeLocalDBForBackup` stats through
the link and sets the link aside at `.old` only when its target is a
store directory; a link to a bbolt file is overwritten by the rename,
making no `.old`. Either way the link itself is moved aside or
replaced, and its target is left untouched. This is kept: it predates
this work, being what develop's teardown did with `os.Rename` and
`BackupDB`, so user-facing behaviour is unchanged. Superseded 2026-12-07
(PR review pass 10, A6): teardown and deploy now work at the link's
target, keeping the link (E7).
Amended 2026-12-07 (PR review pass 8, A6): an open creates the store
directory alone, never a directory above it, so a `dbFile`, or a link's
target, whose directory does not exist fails the open with `ENOENT`, as
bbolt's open failed, and creates nothing. So a typo in a link's target no
longer starts a new empty store there. A `dbFile` whose own directory
does not exist already failed creating the lock beside it.
Amended 2026-12-10 (PR review pass 24, A5): a link's target holding a
`..` element, whose directory does not exist, is `ENOENT` naming
`dbFile` as configured, as the kernel cannot go up through a missing
directory and bbolt's open failed so; it is not cleaned lexically to a
path the link does not lead to. An open, compaction or `ResolveDBFile`
then fails with that error and creates nothing. A cloud teardown's
S3 set-aside and a deploy's put-back find no database there, as for a
missing `dbFile`. A target with no `..` in a missing directory is still
given unresolved, and an open of it fails creating the store directory.

Wiping before the S3 missing-file download loses no dev-mode restore:
today `initDB` downloads first and then wipes both copies, so the wipe
already makes that download moot.

Restore never touches `dbFile` until the backup is proven good, as today
(`initDB` opens the backup before replacing):

1. Copy or download the backup into `dbFile + ".restoring"`: a store
   backup's files, a self-contained file's tar members, or an old bbolt
   backup, opened read-only and built into it by `buildStoreFromBolt`
   after E1 step 1's free-space check against the bbolt file's size (a
   downloaded bbolt object lives inside `.restoring` and is removed before
   step 3). S3 downloads land only inside `.restoring`. An object whose
   name under the key is not local (`filepath.IsLocal`) is
   `errNotABackup`, and nothing is downloaded. A store backup's `.tmp`
   files are not copied (2026-11-28): each is what a put a crash cut short
   staged, and a partial sealed segment, `NNNNNNNN.hist.tmp`, would
   otherwise be kept as the open segment, holding history past the
   backup's wal.
2. Recover the store in `.restoring` fully (as `openStore` would, under
   the `dbFile + ".lock"` it already holds), then close it and fsync. Any
   error: `os.RemoveAll` `.restoring`, leave `dbFile` untouched, return
   the error with today's message.
3. If `dbFile` exists, rename it to `dbFile + ".corrupt"`; rename
   `.restoring` to `dbFile`; fsync the parent; `os.RemoveAll` `.corrupt`.

A crash at any point leaves the original `dbFile` (step 2 of the order
then discards the partial `.restoring`), the original set aside as
`.corrupt` with no `dbFile` (step 2 of the order renames it back, and the
restore reruns from the same backup), or the restored store (step 2 of
the order removes `.corrupt`). The returned message strings are today's,
word for word (`initDB`), "created new empty db file <dbFile>" included
for step 4 with no backup.

Which errors restore, and what counts as a backup, so that nothing is
replaced that might be the only copy of data:

- Only `errStoreCorrupt` routes to step 8: from recovery (step 7), from
  a corrupt bbolt source (step 6), or for an unrecognised regular file at
  `dbFile`. `errBoltUnconvertible`, `errBadConvertSource`,
  `errStoreVersionTooNew`, `errStoreHistoryBolt` (2d.1), `ErrDBLocked`,
  `ErrDBUnreadable` and a
  resumable conversion failure (which can leave no `dbFile`, the bbolt
  file being at its pre name) are returned with nothing restored. A read
  error at `dbFile` that `openErrorThatIsNotCorruption` claims, such as
  `EIO` while checking for bbolt or tar magic, is `ErrDBUnreadable`, not
  an unrecognised file. Something at `dbFile` that is neither a directory
  nor a regular file is an error, left untouched.
- A corrupt bbolt source whose abandoned `.converting` cannot be removed
  returns the cause joined with the removal error, not wrapping
  `errStoreCorrupt`, so nothing is restored; `SOURCE` stays, and each
  start fails the same way until `.converting` can be removed.
- A restore that fails in step 4 or 5 returns its error; step 4 never
  falls back to an empty store, and step 5 leaves the file at `dbFile`.
  In step 8 the error returned joins the corruption and the restore's
  error.
- The backup is `dbBkFile`: a directory is a store backup, a regular file
  a self-contained or old bbolt backup (by magic). On S3, objects under
  `<key>/` are a store backup, preferred over an object at `<key>`, which
  is a one-file backup. A local backup is restored in any deployment, as
  `initDB` restores one; an S3 backup only in production or with
  `forceBackups`, at the development key in development. A filled
  `.restoring` without `VERSION` is `errNotABackup` (step 2), so an empty
  backup directory never replaces a corrupt store with an empty one.
- Amended 2026-12-04 (PR review pass 3, A6): a directory at `dbFile` is
  a store's, so `errStoreCorrupt` and step 8 when it cannot be read as one,
  only if it holds a `VERSION` naming a store format (this wr's or a later
  one), an `IDENTITY` holding a store's identity, or a file only a store
  writes: `backup-cuts`, a wal file or part of one, a `.ckpt` or a sealed
  `.hist`. `VERSION`, `IDENTITY`, `SOURCE` and `history.bolt` are names
  other software uses too, so their names alone decide nothing, and a
  real store, damaged or not, always holds its wal files. Names are
  matched whole: a store writes nothing in a subdirectory. A directory
  holding nothing, or only files a store was writing, becomes a new
  store: such a file is `VERSION`, `IDENTITY`, `SOURCE`, `history.bolt`
  or a file only a store writes, followed by `.tmp` (so `VERSION.tmp`),
  or a name a backup's file is staged under (`backup-upload.tmp`,
  `backup-pre.tmp`, `backup.tmp`, `backup-check.tmp`, named
  `backup-identity.tmp` before 2026-12-05; a leftover
  `backup-identity.tmp` from an earlier build of this branch is now not a
  store's, so it is kept and named in a warning). Any other directory is
  not a store, including one holding only another `.tmp` file, such as
  `x.tmp`, which wr made into a new store before this amendment: the open
  fails with `errNotStoreOrFile`, naming the first of its files that is
  not a store's and saying it has been left untouched, and restores
  nothing, as develop's bbolt open failed on a directory
  (`ErrDBUnreadable`, `EISDIR`) and left it. Before this, such a
  directory was restored over and removed with whatever it held. A store's
  directory that is damaged (step 7's `errStoreCorrupt`) and also holds a
  file whose whole name no store writes is not restored either, since
  restore step 3 removes the directory: when there is a backup to restore
  from, the open fails with `errDamagedStoreHoldsForeign`, naming the first
  such file, saying the store is damaged and wrapping the damage, and leaves
  everything untouched, with no `.restoring` or `.corrupt`. The user moves
  the file out and starts wr again. Recovery likewise deletes only a store's
  `.tmp` files (Recovery step 1), so it never deletes such a file. A restore
  from a store backup copies only the files a store writes, and none of its
  `.tmp` files, as before: any other file the backup's location holds is
  left out and named in a warning, so a restored store never holds one.
- Amended 2026-12-05 (PR review pass 5, A5): a backup tick downloads an S3
  backup's `VERSION` and `IDENTITY`, and the bbolt object it moves aside,
  with any copy of it (E1), into a directory in the store's directory,
  `backup-stage.tmp`, which it makes empty first and removes, with all in
  it, after. An object store stages each download beside its destination
  under a name of its own (minio's `<sha256>.part.minio`), so before this
  a manager killed mid-download left that file in the store's directory
  under a name no store writes: recovery kept it, a development wipe then
  refused the directory as not a store's, and a damaged store holding it
  was refused restore. In the store's directory, and only there, a
  `backup-stage.tmp` directory is the store's leftover: the open's content
  check counts it for nothing, and recovery (step 1), the development wipe
  and a restore over a damaged store remove it, with whatever a killed
  download left in it. A `backup-stage.tmp` anywhere else, such as in a
  directory backup, is not wr's and is kept like any other subdirectory.
  It is the one directory a store makes in its directory, and only for the
  length of a download. Anything else at that name in the store's
  directory, such as a file or a symbolic link, no store writes: recovery
  keeps it and names it in a warning, and a tick that needs the stage
  fails, naming it and leaving it as it is.
- Amended 2026-12-05 (PR review pass 5, incidental): a store writes no
  directory but `backup-stage.tmp`, so a subdirectory, whatever its name
  (say one named `00000001.wal` or `VERSION.tmp`), is never taken for a
  store's file: the open's content check names it with a trailing `/` as
  not a store's, recovery keeps it (warning of one named `.tmp` or
  `SOURCE`; it deletes only regular files: a leftover `.tmp`, another
  history segment's `NNNNNNNN.hist.tmp` and `SOURCE`), the development
  wipe keeps it and names it in its warning, a backup tick counts a
  directory backup's subdirectory as not a store's when judging the
  location as a whole (so a location holding only another program's
  subdirectory is refused with `errNotABackup`, while a subdirectory
  beside a backup's files, such as a mount point's `lost+found`, is only
  named in a warning), and a damaged store holding one is not restored
  over (`errDamagedStoreHoldsForeign`). The wipe likewise keeps a
  directory named as a bbolt file E1 keeps (`<dbFile>.bolt-pre-<v>`), and
  on S3 any object under a deeper prefix than `<key>.bolt-pre-<v>`. A
  failure to read the backup or the restored store during a restore, which
  leaves `dbFile` untouched, is `ErrDBUnreadable`, as at any open, joined
  with the damage that started the restore.
- Amended 2026-12-05 (PR review pass 5, A9): a store backup holding
  nothing is no backup. That is a backup directory holding nothing but
  subdirectories that hold no data, `lost+found` (never read) and empty
  ones, as a new mount point or a directory made for the backup does, or
  an S3 prefix holding nothing but folder markers. Step 4 then creates an
  empty store ("created new empty db file <dbFile>") and step 8 returns
  the damage with `dbFile` untouched, as with no backup, so such a backup
  still never replaces a corrupt store with an empty one; its first tick
  makes the backup there (E4), and nothing removes those subdirectories.
  Before this, restore step 2 failed such a backup with `errNotABackup`
  ("holds no `VERSION`"), so a manager could not start on a fresh mount
  point. A restore from a backup also holding files leaves such
  subdirectories out without naming them in its warning, the tick names
  neither in its warning, and the development wipe does not refuse a
  backup for them (E3) but keeps them, naming them in its warning as any
  it keeps. A backup directory holding any other subdirectory, or any
  other entry, such as a file or a symbolic link, is judged as before, and
  a `.restoring` filled from it without `VERSION` is still
  `errNotABackup`.
- Amended 2026-12-05 (PR review pass 6, backup names): a directory
  backup holding, under a name a store backup writes, anything other than
  a regular file, such as a directory, empty or not, or a symbolic link,
  dangling or not, is refused, as Recovery step 1 refuses one in the store
  directory. The names are those step 1 lists, with their `.tmp` names,
  wal parts (`NNNNNNNN.wal.OOOOOOOOOOOOOOOO`) and the names a backup's
  file is staged under. Listing the backup fails with
  `errBackupNameTaken`, naming every such entry under `dbBkFile` as
  configured, never a link's target, saying they were left untouched and
  to move them aside (and, for a manager start, to start wr again). A
  store's first tick (E4) lists the backup, so it writes, renames over,
  deletes and ships nothing, and logs the failure at error as any failed
  periodic tick does, until the entries are moved; every restore, for a
  missing or a damaged `dbFile`, lists it too, so restores nothing,
  leaving `dbFile` as it was and no `.restoring`. A backup holding only
  such an entry is not a backup holding nothing, so an open with no
  `dbFile` refuses rather than starting new. Later ticks of a run do not
  list the backup, so they refuse only the entries they read, write or
  delete: the `IDENTITY` each reads first (an `IDENTITY` swapped for a
  link mid-run fails the tick with `errBackupNameTaken`, never
  `errBackupClaimed`, nor a backup made again as a first backup), and
  each file a tick ships or deletes. An entry a later tick does not touch,
  such as a `VERSION` swapped for a link mid-run, is not read by it; the
  next first tick or restore refuses it. Whatever is refused, the entry
  and anything it points at are never read, written, removed or
  replaced.
  The error is not `errStoreCorrupt`; a restore over a damaged store
  returns it joined with the damage, as any failed restore does. Before
  this, the listing skipped such an entry, so a tick shipped through a
  symbolic link at a `.tmp` name, overwriting the file it pointed at, and
  renamed over the link, and a restore took the file as absent: one
  missing `VERSION` failed with `errNotABackup`, and one missing a
  checkpoint or wal part restored a store that recovery took for damage
  (`errStoreCorrupt`). Each write into the backup checks again, at the
  `.tmp` and the name it renames to, and opens the `.tmp` without
  following a symbolic link put there since; a delete of a backup file
  likewise leaves anything but a regular file, and each read of one (a
  tick's `IDENTITY` or `VERSION`, a restore's copy) checks first and
  opens it without following a symbolic link put there since. An S3 backup's put stages
  through `backup-upload.tmp` in the store's directory the same way,
  failing with Recovery step 1's `errStoreNameTaken` for anything else
  there. A self-contained backup has no such gap: a restore extracts only
  regular-file members, each created exclusively in the `.restoring`
  directory it has just made, through an `os.Root`. This replaces, for a
  subdirectory under a name a store backup writes, the pass 5 incidental
  amendment's rule that a tick counts it as not a store's.
- Amended 2026-12-09 (PR review pass 16, A5): in a directory backup, the
  mark's names, `backup-mark` and `backup-mark.tmp`, are names a store
  backup writes too, as a tick puts the mark last, through its `.tmp`. So
  anything but a regular file at either, such as a directory, empty or
  not, or a symbolic link, is refused as above: listing the backup fails
  with `errBackupNameTaken`, so a store's first tick changes nothing in
  the backup and every restore restores nothing. An empty directory at
  either name never counts for nothing, so the development wipe keeps it
  and names it in its `development wipe left files no store writes`
  warning, as it does one under any other such name, and a backup holding
  only it is not one holding nothing. A store directory never holds the
  mark, so there neither name is taken: Recovery step 1 is unchanged. S3
  is unchanged too: it has no directories or links, and keys under
  `backup-mark/` sit beside the mark's object without blocking its put.
  Before this, an empty directory at either name counted for nothing, so
  the wipe kept it unnamed, and a first tick shipped the store's files
  into the backup before failing at the mark's put; a non-empty directory
  or a symbolic link there likewise let the tick change the backup first,
  and a restore passed over it.
- Amended 2026-12-05 (PR review pass 4, A5): the `errNotStoreOrFile` of a
  directory that is not a store's names it and its first such file and
  says it has been left untouched, with no advice. Only a manager start
  (`openStore`) adds "move `<managerdbfile>` aside or configure another
  managerdbfile, and start wr again": `wr manager compact`, export and
  read start no manager, so "start wr again" does not fit them.
- Amended 2026-12-06 (PR review pass 6, A6): likewise, an
  `ErrDBUnreadable` that names a file and says nothing about what it
  holds ("could not open the database `<path>` (`<cause>`); it has been
  left untouched") gives no advice, whoever reads the file: a manager
  start, `wr manager compact`, an export, a read, a backup tick or a
  restore. Only a manager start (`openStore`) adds ", so resolve the
  reported problem and start wr again", so its message is as before.
  Compact, export and read take the lock as a manager start does, so an
  error opening or locking the lock file is that `ErrDBUnreadable` too.
  Before this, every such error carried the advice, so `wr manager
  compact` on a bbolt `dbFile` it could not read, or a backup tick on a
  one-file backup it could not read, advised starting wr again.
- Amended 2026-12-06 (PR review pass 6, A7): before order step 2 puts
  back, renames or removes anything, the open, and `wr manager compact`,
  checks the leftovers' types. A conversion or restore makes
  `.converting` and `.restoring` only as directories, and `.corrupt` is
  the `dbFile` a restore set aside: a store directory or a regular file,
  such as a bbolt file. So a `.converting` or `.restoring` that is
  not a directory, or a `.corrupt` that is neither a directory nor a
  regular file, such as a named pipe, a socket or a symbolic link, fails
  with `errLeftoverNotWrs`, naming it (beside the link's target when
  `dbFile` is a link) and saying it has been left untouched, so move it
  aside, with nothing put back, renamed, removed or restored. Putting
  back a `.sync` with no `dbFile` and no `.corrupt` likewise requires a
  regular file, the only thing a teardown leaves there (E7). Only a
  manager start adds "and start wr again". Before this, a start removed
  whatever was at `.restoring` or at `.corrupt` beside a store
  directory, and whatever non-directory was at `.converting`, and put
  back whatever was at `.corrupt` with no `dbFile`.
- Amended 2026-12-06 (PR review pass 7, A5): a restore's errors about
  what a one-file backup holds name the backup as the user configured
  it. For a self-contained file at `dbFile` (step 5), that is `dbFile`
  as configured, never a link's target. For a backup, it is `dbBkFile`,
  or the S3 key, never the temporary download in `.restoring`. Those
  errors are a file that is neither a tar nor bbolt (`errNotABackup`),
  a tar that is not a self-contained backup
  (`errNotSelfContainedBackup`), an `ErrDBUnreadable` reading either
  magic, and a bbolt backup too big for the free space
  (`errNotEnoughSpace`). That last names the directory of `dbFile` as
  configured, followed by "(on `<dir>`)" naming the directory whose
  space was measured when a link leads elsewhere; E1's conversion of a
  bbolt file at a linked `dbFile` words it the same way, naming `dbFile`
  as configured. After E1 step 3 (a resumed conversion), it names the
  kept pre file instead, where the file now is, as `ErrDBLocked` does. A
  self-contained backup always holds `VERSION`, so a
  tar without one is `errNotSelfContainedBackup`: "`<name>` holds no
  `VERSION`; move it aside to let the store start without it". It is
  not `errNotABackup` with step 2's advice about a first backup cut
  short, which fits only a store backup and still applies to one, local
  or on S3. A cause inside such an error, such as a failed `stat` in
  `.restoring`, may still name its real path. Before this, a
  self-contained `dbFile` reached through a link was named by its
  target, a tar without `VERSION` got the store-backup advice, and an
  S3 one-file backup that was neither a tar nor bbolt, or a bbolt one
  too big for the free space, was named by its download,
  `<dbFile>.restoring/backup.tmp`, which the failed restore then
  deleted; the free-space error named only the target's directory.
- Amended 2026-12-06 (PR review pass 7, A7): when E1 step 1's
  free-space check, made by a conversion or by a restore from a bbolt
  backup, cannot find the bbolt file's size or measure the free space
  (a failing `stat` or `statfs`, such as `EIO` or a stale NFS handle),
  the error is `ErrDBUnreadable`, never `errStoreCorrupt`. It names the
  file as the `errNotEnoughSpace` above does and says which failed:
  "could not open the database `<name>` (finding its size: `<errno>`)"
  or "(measuring free space in `<dir>`: `<errno>`)", `<dir>` worded as
  above, then "; it has been left untouched". A manager start adds its
  advice to resolve the problem and start wr again. Nothing is renamed
  or created. Before this, the start failed with the bare errno, such as
  "input/output error", naming no file.
- Amended 2026-12-07 (PR review pass 9, A6): a `dbFile` that is an empty
  regular file, directly or at a symbolic link's target, holds no data.
  It is what a manager killed in its first start leaves, between bbolt
  creating the file and writing its meta pages. Step 4 opens it as an
  absent `dbFile`: restored from the backup ("recreated missing db file
  <dbFile> from ..."), or, with no backup, a new empty store ("created new
  empty db file <dbFile>"). Before the store is made or restored in its
  place, the open checks again, under the lock, that it is still an empty
  regular file, then removes it and fsyncs its directory; a link to it is
  kept. One written to or replaced in between, by something that does not
  take the lock, fails with `errDBFileChanged`, naming `dbFile` as
  configured, and is left; a manager start adds advice to stop what else
  writes to it and start wr again. A failed `stat` or remove stays its
  error (`ErrDBUnreadable` for the errnos that claims), never an empty
  file. A file of one byte or more that is not a store's is still step
  8's. This corrects the Location section, which held an empty file
  corrupt as today's: before this, it was restored over as a "corrupt
  (?)" db file, or with no backup the start failed. Develop's bbolt open
  instead made an empty database in the file and ignored any backup, so
  its next backup replaced the good backup with an empty one; restoring
  from the backup keeps that data. `wr manager export` and the readers of
  a stopped store still refuse any regular file as `errNotStoreDir`,
  changing nothing.
  Amended again 2026-12-07 (PR review pass 10, A6): step 2 counts an
  empty regular `dbFile` as absent too, for `dbFile + ".sync"`. A teardown
  killed between `syncLocalDB`'s backup and its rename over a `dbFile`
  that was empty leaves exactly an empty `dbFile` and the `.sync`, which
  holds the only current copy of the data. With no `.corrupt` beside it,
  step 2 checks again under the lock that `dbFile` is still an empty
  regular file, as step 4 does, failing the same way if not, then renames
  the `.sync` over it, fsyncs the directory and logs the same warning, so
  the `.sync` is used in place of any backup, as it is with no `dbFile`.
  A deploy's `PutBackSetAsideDB` does the same (E7); a compaction, which
  puts back nothing a manager start would (E6), leaves the empty `dbFile`
  and the `.sync` as they are and fails as before. A `.sync` that is not
  a regular file is refused with `errLeftoverNotWrs`, as with no `dbFile`.
  Step 2's other rules are unchanged: a `.corrupt` beside an empty
  `dbFile`, which a restore never leaves, is still refused with
  `errCorruptBesideDBFile`, leaving all three, and step 3 still refuses
  an empty `dbFile` beside an interrupted conversion with
  `errConvertDBFileTaken` (E1). Once step 2 has renamed a `.corrupt` or
  `.sync` to an absent `dbFile` or the `.sync` over an empty one, or step
  4 has removed the empty file, a failed directory fsync is
  `ErrDBUnreadable` naming `dbFile` as configured and saying what was done
  and that it could not be made durable, never that `dbFile` was left
  untouched. Before this, step 2 put back a `.sync`
  only with no `dbFile`: the start came up on the stale backup or a new
  empty store, and the next teardown overwrote the `.sync`.
- Amended 2026-12-07 (PR review pass 10, A2): names are matched exactly.
  A name holding a number is a store's only if it spells that number
  exactly as wr writes it: lower-case hex of the fixed width (8 digits
  for a wal file, checkpoint or history segment, 16 for a wal part's
  offset), with the exact suffix. Any other spelling, such as
  `0000000A.wal`, `0000000A.ckpt`, `0000000A.hist`, a part
  `00000001.wal.000000000000000A`, or an offset with a sign, is a file no
  store writes, wherever it is: it is never taken for a wal file,
  checkpoint, history segment or part, nor its `.tmp` for a store's
  leftover. In the store directory an open leaves it and recovery deletes
  no `.tmp` of such a name, naming that in its warning; a damaged store
  holding one is not restored over (`errDamagedStoreHoldsForeign`). In a
  backup location a tick leaves it, a location holding only such files
  is refused with `errNotABackup`, and a restore leaves it out, naming it
  in its warning. Before this, the names were parsed as numbers in any
  case: a foreign `0000000A.wal` in a healthy store was taken for wal
  file 10, so the open found wal files missing (`errStoreCorrupt`) and,
  with a backup, restored over the store, losing the writes since the
  backup and deleting the file; with none, the start failed. The lines
  of `backup-cuts` and `backup-merged` are wr's own content, not names,
  and are read as before.
- Amended 2026-12-08 (PR review pass 11, A6): step 2 removes a
  `.corrupt` beside a directory at `dbFile` only when that directory holds
  a store's files, judged as the open judges a store directory (pass 3,
  A6), since a restore's rename to `dbFile` always leaves its restored
  store there, which holds `VERSION`. A `.corrupt` beside a directory
  holding nothing, only files a store was writing, or only files no store
  writes, such as an operator's `mkdir` or a mount point made at `dbFile`
  after a restore was interrupted between its renames, is refused with
  `errCorruptBesideDBFile`, naming both, as beside a `dbFile` that is not
  a directory: nothing is removed, `.restoring` included, and either may
  be the only copy of the data. An error reading the directory, such as
  an `IDENTITY` it cannot read, is returned (`ErrDBUnreadable` for the
  errnos that claims), never taken for a store's or another's, and
  likewise removes nothing. A compaction does the same. Every crash point
  of a restore still completes: before the rename to `.corrupt` and after
  it, `dbFile` is as it was or absent, and after the rename to `dbFile`
  the restored store is there. Before this, step 2 removed the `.corrupt`
  beside any directory, so an empty or foreign one deleted the store's
  only copy, after which the open made a new empty store in the empty one
  or refused the foreign one.
- Amended 2026-12-08 (PR review pass 11, A6): a store directory at
  `dbFile` holding no store, that is no `VERSION` and nothing but files a
  store was writing (pass 3, A6) and the backup stage, empty included, is
  opened as an absent `dbFile`, as an empty regular file is (pass 9, A6).
  So step 2 puts a `dbFile + ".sync"` back in its place, as for an absent
  or empty `dbFile`: the cloud's newest database wins over any backup,
  the warning is logged, and step 5 restores it ("restored db directory
  <dbFile> from self-contained backup file"); a `.sync` that is not a
  regular file is `errLeftoverNotWrs`, leaving both; a compaction leaves
  both as they are; and a deploy's `PutBackSetAsideDB` does the same as
  step 2. With no `.sync` and no backup, step 4 makes the store in the
  directory, which is kept (so a mount point works), with the message
  "created new empty db file <dbFile>". To put the `.sync` back, or with
  a backup, the open removes what the directory holds that a store was
  writing, then the directory itself, with `rmdir`, which cannot remove
  anything else, and fsyncs its parent; then it renames the `.sync` to
  `dbFile`, or restores the backup as with no `dbFile` ("recreated
  missing db file <dbFile> from ..."). A file written into the directory
  by something that does not take the lock makes the `rmdir` fail: the
  open fails with `errDBFileChanged`, naming `dbFile` as configured, and
  keeps that file and the `.sync`. A directory that cannot be removed for
  another reason, such as `EACCES` or a mount point's `EBUSY`, fails the
  open with `ErrDBUnreadable` wrapping that error, naming `dbFile` as
  configured and saying it holds no store and wr was replacing it with
  the `.sync` or a store restored from backup but could not remove it,
  leaving it (amended again 2026-12-08, review follow-up; before, the
  start failed with the bare "remove <dbFile>: ..."). Likewise a file wr
  left in the directory that cannot be removed, after others may have
  been, is `ErrDBUnreadable` saying wr could not remove all it had left
  there and only files wr writes may have been removed, never that the
  directory was left untouched; and every path these errors give is named
  under `dbFile` as configured, so a deploy's `PutBackSetAsideDB` on a
  `dbFile` that is a link names the link, not its target (third
  2026-12-08 review follow-up). A crash after the removal leaves no
  `dbFile`, which the next open puts the `.sync` back at or restores. Before this, such a directory became a new empty store,
  with no message, while the backup held the jobs; develop's bbolt open
  failed on a directory. Also amended again 2026-12-08 (review
  follow-up): before, a `.sync` beside such a directory was ignored, the
  older backup restored and the `.sync` left beside the store for good.
- Amended 2026-12-08 (PR review pass 12, A5 follow-up): in a store
  directory at `dbFile`, a subdirectory named `lost+found`, which every
  ext4 mount point holds, counts for nothing, as in a backup directory
  (E2 2026-12-05): a directory holding only it, besides files a store was
  writing and the backup stage, holds no store, and an existing store
  holding it opens and replays as before. wr never reads, writes or
  removes it, as it is often root's and unreadable, and a backup leaves
  it out. With no `.sync` and no backup, the open makes the store in the
  directory ("created new empty db file <dbFile>"). To put a `.sync`
  back, or with a backup, the `rmdir` fails, as at any mount point
  (`EBUSY`), or with `ENOTEMPTY` where `lost+found` alone remains, and
  the open fails with `ErrDBUnreadable` saying wr could not remove the
  directory, never `errDBFileChanged`. Only `lost+found` counts for
  nothing: any other subdirectory, empty included, and a `lost+found`
  that is not a directory, are files no store writes, so the directory
  is still refused (`errNotStoreOrFile`). Before this, a store directory
  at an ext4 mount point was refused as not a store's. Amended again
  2026-12-09 (review follow-up): a damaged store whose directory holds a
  `lost+found` directory, with a backup, is no longer refused with
  `errDamagedStoreHoldsForeign`, which advised moving `lost+found` out,
  but fails, before anything is restored, with `ErrDBUnreadable` saying
  wr could not remove the directory to replace it with a store restored
  from backup, leaving it and the backup untouched, since a restore's
  rename would move `lost+found` and a mount point cannot be renamed.
- Amended 2026-12-09 (PR review pass 13, A2): wr numbers wal files,
  checkpoints and history segments from `00000001`, so number 0 is
  spelled as no store writes it, by the 2026-12-07 exact-name rule:
  `00000000.wal`, `00000000.ckpt`, `00000000.hist`, a part
  `00000000.wal.OOOOOOOOOOOOOOOO` and their `.tmp` forms are files no
  store writes, wherever they are, and are never taken for a store's
  numbered file or leftover. A wal file's header naming previous file 0
  still means it names none. Before this, number 0 parsed as a store's:
  without a checkpoint, a planted `00000000.wal` failed the open as wal
  file `00000001` missing, and a `00000000.ckpt` or `00000000.hist` as
  corrupt; with a backup each restored over a healthy store, losing the
  writes since the backup, and deleted the file; with a checkpoint the
  open deleted a planted `00000000.wal` as redundant, and recovery
  deleted any `00000000` `.tmp`.
- Amended 2026-12-10 (spec-free PR review pass 1, A5): a restore's
  message names a backup directory as "backup directory <backup>", so a
  restore from one says "recreated missing db file <dbFile> from backup
  directory <backup>"; a one-file backup is still "backup file <backup>"
  and an S3 one "s3 backup file <key>". The "recreated corrupt (?) db
  file" message names the backup the same way. Every tick warning and
  error naming a local backup does too, and the tick and recovery
  warnings name the wal files, checkpoints and history segments they
  report by their file names, such as `0000001b.wal`, not by decimal
  numbers. Before this, every local backup was a "backup file", and the
  corrupt message called an S3 backup "backup file <key>".

**Package:** `jobqueue/`
**File:** `jobqueue/store_open.go`, `jobqueue/store_restore.go`,
`jobqueue/store_symlink.go`
**Test file:** `jobqueue/store_open_test.go`, `jobqueue/store_open_dirs_test.go`

**Acceptance tests:**

1. Given no `dbFile` and a backup directory, when opened, then the live and
   complete sets equal those at backup time and the message starts
   `"recreated missing db file"`.
2. Given no `dbFile` and a self-contained file at the backup path, when
   opened, then the same holds.
3. Given `dbFile` is a self-contained file, when opened, then `dbFile`
   becomes a directory holding the restored store and the message is
   `"restored db directory <dbFile> from self-contained backup file"`.
4. Given a corrupt store and a backup, when opened, then the store is
   restored and no file of the corrupt store remains.
5. Given an S3 backup location (fake `backupTarget`), when `dbFile` is
   missing, then every object under the prefix is downloaded and the store
   opens.
6. Given no `dbFile` and a bbolt file at the backup path, when opened, then
   `dbFile` is a converted store whose live and complete sets equal the
   bbolt file's, and the message starts `"recreated missing db file"`.
7. Given the same with the bbolt file as one object in a fake S3 target,
   when opened, then the same holds.
8. Given a corrupt store and a backup directory whose checkpoint trailer is
   damaged, when opened, then the error is returned, every file of the
   corrupt store is byte-identical to before, and no `.restoring` exists.
9. Given a corrupt store, a good backup, and a test hook crashing after
   each restore step (mid-copy, after recovery of `.restoring`, after the
   rename to `.corrupt`, after the rename to `dbFile`), when opened again
   without the hook, then the store equals the backup and neither
   `.restoring` nor `.corrupt` exists. The same holds for a crash at each
   of those points restoring a self-contained file at `dbFile` with no
   other backup (step 5).
10. Given a corrupt store and an old bbolt backup at the backup path, when
    opened, then `dbFile` is a store whose live and complete sets equal the
    bbolt file's, the backup file is unchanged, and the message starts
    `"recreated corrupt (?) db file"`.
11. Given `dbFile` a bbolt file with both meta page checksums damaged and a
    good bbolt backup at `dbBkFile`, when opened, then `dbFile` is a store
    equal to the backup, the message starts `"recreated corrupt (?) db
    file"`, no `.converting` or `dbFile.bolt-pre-dev` exists, and a second
    open recovers the store without restoring or converting.
12. Given the same corrupt `dbFile` and a store-directory backup, when
    opened, then the same holds with the store equal to the backup.
13. Given `dbFile` a bbolt file whose meta pages are valid but a branch
    page is zeroed, and a store-directory backup, when opened, then the
    same holds (the failure arises during E1 step 4).
14. Given `dbFile` holds 4KiB of random bytes and a store-directory
    backup, when opened, then the store equals the backup and the message
    starts `"recreated corrupt (?) db file"`; with no backup, the error is
    returned and `dbFile` is byte-identical.
15. Given a corrupt store, an old bbolt backup at the backup path and a
    free-space hook reporting 1 byte less than its size, when opened, then
    the error wraps `errNotEnoughSpace`, every file of the corrupt store is
    byte-identical to before, and no `.restoring` exists.
16. Given `dbFile` an empty regular file and a store-directory backup, when
    opened, then the store equals the backup and the message is
    `"recreated missing db file <dbFile> from backup directory <backup>"`;
    with no backup, `dbFile` becomes an empty store, the message is
    `"created new empty db file <dbFile>"` and it opens again; with `dbFile`
    a link to an empty file and no backup, the store is made at the target
    and the link kept; with a test hook writing to the file, or replacing it
    with a named pipe or a symbolic link to another empty file, after it
    was found empty, the open fails with
    `errDBFileChanged` naming `dbFile` and leaves what is there; with a
    1-byte `dbFile` and no backup, the error wraps `errStoreCorrupt` and
    `dbFile` is unchanged.
17. Given `dbFile` an empty regular file and a self-contained backup at
    `dbFile + ".sync"`, with no backup or with a store-directory backup,
    when opened, then the store equals the `.sync`'s, the message is
    `"restored db directory <dbFile> from self-contained backup file"`,
    the `.sync` is gone and the warning is logged; with `dbFile` a link to
    an empty file with the `.sync` beside it, the store is made at the
    target and the link kept; with a `.corrupt` beside them, the error
    wraps `errCorruptBesideDBFile` and all three are unchanged; with a
    named pipe at `.sync`, the error wraps `errLeftoverNotWrs` and both are
    unchanged; with a 1-byte `dbFile` and a `.sync`, both are unchanged.
    With the parent made unreadable (mode 0300) after the empty file was
    found, the error wraps `ErrDBUnreadable` and says the file was
    removed, or replaced by the `.sync`, but that could not be made
    durable, not that it was left untouched; likewise, with no `dbFile`
    and the parent mode 0300, it says the `.sync` was renamed to `dbFile`,
    which then holds it. A compaction of an empty `dbFile` with a `.sync`
    beside it fails with `errNotStoreDir`, leaving both unchanged; and
    `PutBackSetAsideDB` leaves a `dbFile` that is a link to an empty file,
    and the `.sync` beside the link, unchanged.
18. Given a store set aside as `.corrupt` by a restore interrupted between
    its renames, no backup, and an empty directory, a directory holding only
    `VERSION.tmp`, or one holding `notes.txt` made at `dbFile` since, when
    opened, then the error wraps `errCorruptBesideDBFile` naming both, and
    the `.corrupt`, the directory and a `.restoring` are unchanged; with a
    directory whose `IDENTITY` cannot be read, the error wraps
    `ErrDBUnreadable` and the `.corrupt` is unchanged; a compaction of the
    empty directory fails the same way.
19. Given a store held open at `dbFile`, when opened, compacted, exported
    or read at `dbFile + "/"`, then each fails with `ErrDBLocked` and no
    `.lock` is made in the store; given no `dbFile`, an open at
    `dbFile + "/"` makes the lock at `dbFile + ".lock"` and says "created
    new empty db file <dbFile>", `PutBackSetAsideDB` puts back the
    `.corrupt` beside `dbFile`, `ResolveDBFile` gives `dbFile`, and a
    backup directory configured with a trailing slash is restored from
    and named without it.
20. Given an empty store directory at `dbFile`, or one holding only
    `VERSION.tmp`, `IDENTITY.tmp` and a backup stage, and a store-directory
    backup, when opened, then the store equals the backup, the message is
    "recreated missing db file <dbFile> from backup directory <backup>"
    and no restore leftovers remain; with no backup, the store is made in
    the same directory and the message is "created new empty db file
    <dbFile>"; with
    a crash after the restored store recovered, the next open restores the
    backup; with a test hook writing `notes.txt` into the directory after
    the open found it empty, the open fails with `errDBFileChanged` and
    `notes.txt` is kept.
21. Given an empty store directory at `dbFile`, or one holding only
    `VERSION.tmp` and a backup stage, with a self-contained backup at
    `dbFile + ".sync"` and a store-directory backup, or with no backup,
    when opened, then the store equals the `.sync`'s, the message is
    "restored db directory <dbFile> from self-contained backup file", the
    `.sync` is gone and the warning is logged; with a test hook writing
    `notes.txt` into the directory after it was found empty, the error
    wraps `errDBFileChanged` and `notes.txt` and the `.sync` are kept;
    with a named pipe at `.sync`, the error wraps `errLeftoverNotWrs` and
    both are left; `PutBackSetAsideDB` puts the `.sync` back at `dbFile`;
    a compaction leaves both. With the directory's parent made read-only
    after it was found empty, with or without the `.sync`, the error wraps
    `ErrDBUnreadable` and `EACCES`, names `dbFile` and says wr was
    replacing it with the `.sync` or a store restored from backup but
    could not remove it.
22. Given a directory at `dbFile` holding `VERSION.tmp` and a backup stage
    whose file cannot be removed, with or without a `.sync`, when opened,
    then the error wraps `ErrDBUnreadable` and `EACCES`, names the stage's
    file under `dbFile`, says only files wr writes may have been removed,
    and does not say "untouched"; given a `dbFile` that is a link to such a
    directory, or to an empty one in a directory that cannot be written,
    with a `.sync` beside the target, `PutBackSetAsideDB`'s error names
    paths under the link, never the target.

### E3: Recursive deletes

As a wr developer, I want the dev wipe and restore paths to remove a directory
or S3 prefix, not fail silently on one.

Every `os.Remove(dbFile)`, `os.Remove(dbBkFile)` and
`accessor.DeleteFile(dbBkFile)` in the open path becomes `os.RemoveAll` or a
prefix delete through `backupTarget`. The dev wipe keeps today's intent,
starting from an empty DB, so it removes everything the DB owns: `dbFile`,
`dbBkFile`, and any `dbFile + ".converting"`, `".restoring"`, `".corrupt"`,
`".sync"` (which E2 step 2 would otherwise put back as `dbFile`),
`dbFile + ".bolt-pre-*"` and `dbBkFile + ".bolt-pre-*"` (S3: objects with
that prefix). The `.upgrade` sidecar is left, as today, and so is the
`.lock` file the wiping manager holds.

Amended 2026-12-04 (PR review pass 3, A6): a failure to remove the
backup logs `Failed to remove database backup file` at warn, with the
backup's path and the error, as develop's wipe did, and the open carries
on, leaving what it could not remove. A manager making a development wipe
never restores from its backup (E2 steps 4 and 8), so it starts from an
empty DB whether or not the backup went, as develop's did when the backup
was on S3. A failure to remove `dbFile` or the leftovers beside it still
fails the open, as opening a half-removed store would be worse. Failing
silently stays forbidden. The wipe removes no directory that is not a
store's by E2's 2026-12-04 rule: such a `dbFile` fails the open with
`errNotStoreOrFile`, saying it has been left untouched, and such a backup
directory is a backup the wipe cannot remove. Amended 2026-12-05 (PR
review pass 4, A5): an S3 prefix's `VERSION` and `IDENTITY` are read, as
a directory's are, each downloaded once into a new temporary directory
that is then removed, so a prefix holding only a store's `IDENTITY`, as
a first tick cut short leaves, is a store's, as the same files in a
directory are. One longer than 64 bytes is not a store's, as no store's
is, and is not downloaded. Before this, only an object only a store
writes, named whole under the prefix, made it a store's. In a store's
directory or prefix the wipe deletes only the files a store writes, by
their whole names (`VERSION`, `IDENTITY`, `SOURCE`, `history.bolt`, a
file only a store writes, any of those followed by `.tmp`, and the
staging names), as the incremental backup does with another store's
backup (E4), and removes the directory, or S3 folder markers, only if
nothing else is left. It keeps any other file, such as a user's
subdirectory, and logs `development wipe left files no store writes` at
warn with the path and the names. A `dbFile` directory left holding only
such files is not a store's, so the open then fails with
`errNotStoreOrFile`, naming one and leaving them, rather than making a
store among them. Whatever else the DB owns, the `.converting`,
`.restoring` and `.corrupt` leftovers, the `.sync` file, a one-file
backup at `dbBkFile` and the `.bolt-pre-*` files, is removed whole, as
before.

Amended 2026-12-05 (PR review pass 6, A5): in judging whether a directory
is a store's, the wipe never opens or reads an entry that is not a regular
file. A `VERSION` or `IDENTITY` that is a named pipe or a symbolic link,
dangling or not, is no evidence that the directory is a store's, as a
store writes only regular files. A `dbFile` or backup directory holding
nothing else is refused as any directory that is not a store's is: the
refusal names the entry and leaves it untouched. One that also holds a
store's files is wiped, and the entry is removed with them (a link, not
what it leads to). Before this, a named pipe there blocked the wipe
forever, and a dangling link holding the directory alone failed it with
the open's raw error.
Also amended 2026-12-05 (PR review pass 6, A5 follow-up): at `dbFile`,
or a backup's path, the wipe removes only a directory's store files, a
regular file (the bbolt file wr wrote) or a symbolic link (the link
only). Anything else there, such as a named pipe, a socket or a device,
or a `dbFile` link that leads to one, makes it refuse before it removes
anything: `dbFile` fails the open with `errNotStoreOrFile` naming it as
configured and saying it has been left untouched; a backup is logged at
warn and left, as one the wipe cannot remove. Before this, such an entry
at `dbFile` was removed and a new store made. The same check covers every
other path the wipe removes: the `.converting`, `.restoring`, `.corrupt`
and `.sync` leftovers beside `dbFile`, and each `.bolt-pre-*` file beside
`dbFile` or a backup's path. All are checked before any is removed, so a
refusal leaves nothing half-wiped; it names the entry by its own path,
which is `dbFile` as configured plus its suffix unless `dbFile` is a
link. A `dbFile` link leading to such an entry is named as configured,
saying where it leads: "<dbFile> leads to <target>, which is neither a
directory nor a regular file".

Amended 2026-12-08 (PR review pass 12, A5): the wipe keeps the
directory at `dbFile` and a directory backup's directory, emptied of
what a store or backup writes, and removes neither: wr may not have made
them, and either may be a mount point, which `rmdir` cannot remove
(`EBUSY`), or sit in a directory wr cannot write. The next open makes a
store in the emptied `dbFile` directory ("created new empty db file
<dbFile>", E2 2026-12-08) and the backup's first tick fills the emptied
backup directory (E4); a restore takes it for no backup (E2 2026-12-05).
On S3, which has no directories, the wipe likewise keeps the folder
markers under the backup's prefix, which no store writes, and creates
none. In a backup directory, a subdirectory that holds no data
(`lost+found`, never read, and an empty one; E2 2026-12-05) counts for
nothing in the wipe's listing, as it does in a tick's and a restore's: it
is neither removed nor named in the `development wipe left files no store
writes` warning; folder markers likewise. Before this, the wipe removed
an emptied directory, so a `dbFile` directory that could not be removed
failed every development start with "wipe development db <dbFile>:
remove <dbFile>: permission denied", a backup directory that could not
be removed logged `Failed to remove database backup file` at every
start, a backup's `lost+found` was named as kept at every start, and the
S3 folder markers were deleted when nothing else was kept. A one-file
`dbFile` or backup, the bbolt file wr wrote, is still removed whole.

Amended 2026-12-08 (PR review pass 12, A5 follow-up): in the directory
at `dbFile`, a `lost+found` subdirectory likewise counts for nothing
(E2 2026-12-08): the wipe neither removes nor names it, and the next
open makes a store beside it. Before this, the wipe named it as kept at
every start, and the open then refused the directory as not a store's.

Amended 2026-12-09 (PR review pass 14, A5): each leftover the wipe
removes beside `dbFile` says whether a directory there is wr's. A
conversion or a restore leaves a directory at `.converting`,
`.restoring` and `.corrupt`, so the wipe removes one there, as before.
A cloud teardown leaves only a regular file at `.sync`, the
self-contained backup E2 step 2 puts back, and the open refuses a
directory there as not wr's (`errLeftoverNotWrs`). So the wipe keeps a
directory at `<dbFile>.sync` untouched, with its contents, as it keeps
a directory named as a bbolt file E1 keeps, and names it in the
`development wipe left files no store writes` warning, with the
directory holding it as the path. A regular file or a symbolic link
there is removed, as before. The open that follows a development wipe
skips E2 step 2: the wipe has removed everything that step puts back or
removes, and the kept `.sync` directory is not put back and does not
fail the start, which goes on to create an empty store. Before this,
the wipe removed a directory at `.sync` with everything in it, though
wr never writes one there.

Amended 2026-12-09 (PR review pass 14, A5 follow-up): the wipe already
kept a directory named as a bbolt file E1 keeps (`<dbFile>.bolt-pre-*`
or `<dbBkFile>.bolt-pre-*`) untouched, with its contents, as no
conversion writes one there; it now names it in the `development wipe
left files no store writes` warning too, with the directory holding it
as the path, as it names a directory at `.sync`. The directories kept
beside `dbFile` are named in one warning, and those kept beside a local
backup in another; S3 has no directories, so keeps none beside the
backup. Before this, the wipe kept such a directory without naming it.

Corrected 2026-12-09 (PR review pass 15, A5): the follow-up above is
wrong that S3 keeps nothing beside the backup. An S3 wipe deletes only
the objects named as a bbolt file E1 keeps (`<key>.bolt-pre-<v>`), and
keeps every object under a deeper prefix, `<key>.bolt-pre-<v>/`, as no
conversion writes one there, just as a local wipe keeps a directory of
that name. The wipe now names each such prefix once, ending in `/`, in
the `development wipe left files no store writes` warning, with the key
of the prefix holding it as the path (`.` at a bucket's top level), in
a warning apart from the one naming objects kept under `<key>/`. Before
this, the S3 wipe kept those objects without naming them.

```go
type backupTarget interface {
	list() ([]string, error)
	upload(local, name string) error
	download(name, local string) error
	rename(from, to string) error
	remove(name string) error
	removeAll() error
}
```

**Package:** `jobqueue/`
**File:** `jobqueue/store_wipe.go`, `jobqueue/store_backup.go`
**Test file:** `jobqueue/store_wipe_test.go`

**Acceptance tests:**

1. Given development deployment with `wipeDevDB` and a populated store
   directory and backup directory, when opened, then both are emptied
   before an empty store is created (0 jobs) (amended 2026-12-08: both
   directories are kept).
2. Given the same with an S3 backup (fake target holding 5 objects), when
   opened, then the fake holds 0 objects.
3. Given development deployment with `wipeDevDB`, a store directory, a
   `dbFile.converting` holding `SOURCE`, `dbFile.bolt-pre-dev` and
   `db_bk.bolt-pre-dev`, when opened, then none of them remains, no
   conversion ran and the new store has 0 jobs.
4. Given a corrupt store restored from backup (E2 test 4), when listed,
   then no file from the corrupt store's directory remains.
5. Given a corrupt store and a fake S3 target, once holding a good backup
   and once a backup with a damaged checkpoint, when opened, then in both
   cases no downloaded file remains anywhere (`.restoring` absent, no other
   new entry in `dbFile`'s parent directory except the `dbFile + ".lock"`
   that open creates).

### E4: Incremental backup

As an operator, I want backups that copy only new files, so that a backup
never stalls the manager or rewrites gigabytes.

Amended 2026-12-07 (PR review pass 9, A5): a backup carries on across
`wr manager compact` (E6). A tick's history step also finds the sealed
segments the backup holds that the store no longer has, below its newest.
Their absence proves nothing, as a segment can be lost other than by a
merge (a delete, a copy missing it), and the backup's may then be its only
copy. So only a segment `backup-merged` in the store directory proves
replaced counts. Compaction notes there durably, before a merge deletes
anything (E6, amended 2026-12-07), a line `n m` in 8-digit lower-case hex
for each segment n the merge replaced, m being the segment it merged n
into. A segment counts as replaced only if its line names m and the
store holds m: a line is written only once m is in place, and after that
the store's m is that segment, unchanged, or a later merge's, which holds
all it held, so m holds its records. As a deliberate extra guard, not
part of that proof, a segment is also kept if a line names its m as
replaced in turn, which only a later merge onto a leftover input leaves.
Amended again 2026-12-07 (PR review pass 10, A5): number
adjacency proves nothing, as a compaction killed between its deletes
leaves inputs beside m, and the next local segment above a replaced one
may be such an input. The step ships each such m again, though the
backup holds one of its number (the merge's old last segment), then
deletes the replaced segments from the backup and syncs it, then drops
from `backup-merged`, durably, the numbers neither the store nor the
backup holds, deleting the file once it names none. A put is durable
once it returns, so a crash at any point leaves a backup holding every
record, some maybe twice, which a restore reads as a store reads a merge
cut short (E6 test 2); a checkpoint names no segment, so no checkpoint
or recovery cut waits on it. Bytes the backup holds are shipped again
only if a crash came between that put and those deletes. A segment the
store lacks that `backup-merged` does not prove replaced is kept in the
backup, never shipped over, and logged at warn, naming it, by the first
tick to find that set of segments. A line of one number, as compaction
wrote before pass 10, proves nothing, so its segment is kept so. A
malformed line, or one whose m is not after its n, fails the tick,
naming the file under `dbFile` as configured. Tests:
`TestCompactThenBackupTickContinues` (directory and fake S3 backups, a
crash at each op of the tick, and a segment deleted from a store that
was not compacted, which the backup keeps and restores),
`TestCompactThenBackupTickReshipsOnlyMerged` (a full segment after the
merged run is not shipped again), `TestCompactKilledMidDeletesThenBackupTick`
(a merge of 2 or 3 segments killed before its rename, before its note,
or after it with each subset of its inputs deleted, then a tick: the
backup restores every completion, holds the store's segments and loses
only those deleted, each after shipping m; with a fake S3 backup too,
and a crash at each op of the tick), `TestCompactTwiceThenBackupTick`
(two compactions before a tick, the second merging the first's merged
segments, and one merged segment then lost another way, whose replaced
segments the backup keeps), `TestCompactOntoLeftoverInputThenBackupTick`
(a later merge onto a leftover input: the backup keeps the segment noted
merged into it) and `TestCompactBackupMergedNotes` (malformed and
one-number lines).

Amended 2026-12-09 (PR review pass 20, A5): a tick that starts the
backup again (a run without backups deleted the wal files it needs)
still knows which sealed segments the backup holds. It ships every
store segment again, as before, but the history step still deletes the
backup's copies of the segments `backup-merged` proves replaced, after
that ship, and drops a note only once neither the store nor the backup
holds its segment. Before this, such a tick forgot what the backup held,
so it dropped the notes without deleting the replaced copies, which the
backup then kept forever and a later tick warned might hold their only
copy. The reship of every segment ends only once a history step has run;
a tick that fails before then leaves the next tick to reship them all.
Test: `TestCompactThenRunWithoutBackupsThenBackupTick` (directory and
fake S3 backups, and a tick failing at each op, then the next).

Amended 2026-12-08 (PR review pass 11, A5): a later tick confirms the
backup is the one its notes describe, not only that it holds this
store's `IDENTITY`. An older copy of the backup put back under the same
identity (an operator restoring a snapshot of the backup, or a mount
coming back over the backup a tick made again elsewhere) otherwise had
the tick ship on, delete and drop parts from notes of another backup,
leaving gaps that a restore took for a torn tail, losing all after them.
A tick that changed the backup ends, after `VERSION`, by putting
`backup-mark`, holding a new random mark (`crypto/rand.Text()` and a
newline), and notes it; any put or delete in the backup forgets the
noted mark first, so a tick that changed the backup and then failed
leaves none noted, and so does a tick that reads the backup afresh. A
tick that changed nothing puts nothing. Each later tick, once
`IDENTITY` names this store, reads at most the noted mark's length plus
one byte of `backup-mark` (one more small read or GET). If no mark is
noted, the tick reads the backup afresh, as a first tick does, without a
warning; if the backup holds another mark, or none, it logs at warn and
does the same; either way it then puts a new mark. A failure to read
`backup-mark` lists the backup, as for `IDENTITY`: one lacking it is
read afresh, and otherwise the tick fails with the read's error,
changing nothing. Comparing the backup's listing against the notes
instead was rejected, as a listing costs a tick O(files) (a sealed
segment an hour), where the mark costs one small read. A copy put back
while a tick runs is not caught: that tick's check has passed, and the
mark it puts then names the copy. Other software may use the name
`backup-mark` too, so, like `VERSION` and `IDENTITY`, its content
decides, and it never makes a location wr's on its own, whatever it
holds: a location is a store's backup only by its other files (E2's
2026-12-04 rule), so one holding only a `backup-mark` and files no
store writes is `errNotABackup` to a tick and to the development wipe,
changing nothing. In a location its other files make a store's backup,
a `backup-mark` holding 26 characters of the standard base32 alphabet
and a newline is wr's: the cleanup of another store's backup and the
development wipe delete it. One holding anything else is another
program's: a tick that reads the backup (a first tick, or one whose
check found another mark) fails with `errBackupForeignFile`, naming it
and the backup and changing nothing, as for a `VERSION` naming no store
format, so no tick puts its mark over it, nor cleans up another store's
backup holding one; the development wipe keeps it, naming it in its
warning. A directory backup's put of the mark writes through
`backup-mark.tmp`, and comes only after `IDENTITY` and `VERSION`, so
one a crash leaves is always beside files that make the location a
store's backup. So `backup-mark.tmp` never counts as a file a store was
writing: alone it is another program's, refused as `errNotABackup` and
left. In a directory backup its other files make a store's, a regular
one is a store's leftover, deleted by a tick reading the backup, the
cleanup of another store's backup and the development wipe. On S3 a
put is one object, so no store writes one there, and each keeps it,
naming it in its warning. The development wipe deletes `backup-mark`
and `backup-mark.tmp` before the backup's other files, so a wipe cut
short never leaves a location holding only wr's mark, which the next
wipe and tick would refuse; the cleanup of another store's backup
keeps `IDENTITY` to the end, so has no such window. A store's
directory never holds either name, so there each is a file no store
writes: it never makes a directory a store's, and the open, recovery
and the development wipe leave it as they leave any such file. A
restore never copies either into the store, and names in its warning a
`backup-mark` that is not wr's or that it cannot read, which fails
nothing; only a tick reads the mark's content, as nothing else needs
it. A first tick of a backup holding no mark, as one
an earlier build made, reads it afresh as before. A crash at the mark's
put leaves the backup the tick made, `VERSION` included. Also amended
2026-12-08 (PR review pass 11, A5): a tick makes the backup's
directory but never one above it, as an open makes none above `dbFile`
(E2, amended 2026-12-07): a `dbBkFile` whose parent does not exist, as
with a typo or an unmounted mount point, fails each tick with `ENOENT`,
naming `dbBkFile` as configured, logged at error at most once a minute
and tried again next tick, as develop's backup failed and was tried
again, so no backup is made on the wrong disk. Tests:
`TestLogStoreIncrementalBackupOlderCopy` (an older copy put back, with
and without its mark; a tick failing after a wal part, then the copy put
back; the backup moved away, made again by two ticks, then moved back; a
fake S3 backup's objects put back; ticks finding their own backup read
only the mark and nothing afresh),
`TestLogStoreBackupMarkJudgedByContent` (a user's `backup-mark`, of
either content, in a user's directory as `dbBkFile`, as `dbFile` and
under a development wipe of both, each left untouched; a store
directory's kept and a backup's deleted by the wipe; a user's
`backup-mark` in this store's backup refused and named by a restore;
a leftover `backup-mark.tmp` deleted, a user's alone refused and left;
a development wipe cut short at each removal, on a directory and a fake
S3 backup, then wiped again; a restore with an unreadable mark) and
`TestLogStoreIncrementalBackupFreshLocation` (a missing parent).

**Package:** `jobqueue/`, `cmd/`
**File:** `jobqueue/store_backup.go`, `jobqueue/store_backup_tick.go`,
`cmd/root.go`
**Test file:** `jobqueue/store_backup_tick_test.go`,
`jobqueue/store_backup_identity_test.go`,
`jobqueue/store_compact_backup_test.go`,
`jobqueue/store_compact_backup_crash_test.go`,
`cmd/manager_stop_shutdown_test.go`

**Acceptance tests:**

1. Given production deployment, two backup ticks with 100 archives between
   them, when the second tick ships, then it uploads only files new or
   changed since the first (counted by the fake target), no sealed file
   twice, and the wal parts it uploads total exactly the wal bytes made
   durable since the first tick.
2. Given a backup directory after a checkpoint deleted old wal files, when
   the next tick ships, then those files are deleted from the backup only
   after the new checkpoint is there.
3. Given a crash at a random point during shipping, when the backup
   directory is opened as a store, then it opens and every history entry
   has State complete.
4. Given development deployment without `forceBackups`, when 3 ticks pass,
   then nothing is shipped.
5. Given a converted store and a bbolt file at `db_bk`, when the first tick
   ships, then `db_bk.bolt-pre-dev` has the old file's sha256, `db_bk` is a
   directory that opens as the store, and the same holds for a bbolt object
   in a fake S3 target.
6. Given production deployment and 10 archives after the last tick, when
   the store is closed before the next tick, then opening the backup
   directory as a store shows all 10 jobs complete.
7. Given one open wal file and 3 ticks with 10 adds before each, when the
   backup directory is listed, then that file has 3 parts whose offsets and
   sizes tile it from 0 without overlap, and restoring the backup (E2)
   yields all 30 jobs live; with the last part deleted, restore yields the
   first 20 and no error.
8. Given development deployment with `forceBackups` and S3 `dbBkFile`
   `s3://b/wr/db_bk` (fake target), when a tick ships, then every object is
   under `wr/db_bk.development/`.
9. Given a tick T1 that ships checkpoint C1 and history at folded
   position F_b in wal file f and deletes from the backup the wal files
   holding the adds of 20 jobs (all below C1's `walFrom` and f), then
   those 20 jobs completing in file f or later, and a test hook that
   during tick T2, after the history step and before the checkpoint
   step, folds and commits (Phase 1) or seals a segment (Phase 2) past
   those completions, then runs a checkpoint whose `walFrom` is past them
   and lets the store delete every wal file it may: when T2 finishes and
   the backup is restored (E2), then restore returns no error and the 20
   jobs and every job completed before T2 are complete, each with the Cmd
   it was added with; the same holds after a tick T3 and another restore,
   and after each tick the backup holds one checkpoint, whose `histFrom`
   is at or below the shipped history's folded position.
10. Phase 1: given `backupCopySyncBytes` set to the page size and
    `backupPaceHook` counting calls, when a tick ships a `history.bolt` of
    n bytes, then the hook ran at least n/pagesize - 1 times; when a second
    tick follows with no fold commit between, then it copies no
    `history.bolt`.
11. Given production deployment and a checkpoint that seals wal file w
    before a tick has shipped w's last 10 adds, when the checkpoint
    finishes, then w still exists locally; after the next tick it is
    deleted, and restoring the backup (E2) yields those 10 jobs live.
12. Given `config.ManagerDBFile` a directory holding a 10MiB file and a
    subdirectory holding a 20*`daemonStopBackupBytesPerSec` file, when
    `daemonStopWait()` runs, then it returns `daemonStopGiveup` + 21s; with
    the directory absent it returns `daemonStopGiveup`.
13. Given a converted store in production deployment, a bbolt file at
    `db_bk` and an existing `db_bk.bolt-pre-dev`, when 2 ticks run within
    a minute, then nothing is shipped, both files are byte-identical to
    before, and the captured log has exactly one error line, naming
    `db_bk.bolt-pre-dev`.
14. Given a backup holding a checkpoint of 2000 jobs and the archives of
    100 more in a part of the last wal file n, then a run without backups
    that folds past n, checkpoints and deletes n and the files before it,
    with or without first truncating n at the start of that part: when the
    next run's first tick crashes at any of its operations, then the
    backup either fails to restore, saying to move it aside, or restores
    with all 2100 jobs live or complete and every history entry complete.
15. (Added 2026-11-29, item 2c.1.) Given a store restored from a
    self-contained backup taken before 10 jobs completed into a sealed
    segment of the incremental backup beside it, then run without backups,
    with no checkpoint, until it has as many sealed segments and writes
    past the backup's wal files: when its first tick ships, then it deletes
    the backup's `VERSION`, durably, before its other files, and after
    the next tick restoring the backup yields the store's jobs and none of
    the 10. A crash at any op of such a tick leaves a backup that restores
    the other store's jobs or fails to restore, saying to move it aside,
    and the next tick leaves a backup of this store alone, holding its
    `IDENTITY`. A store restored from its incremental backup keeps its
    identity, and its first tick deletes nothing from the backup.
    (Amended 2026-11-29.) A later tick in the same run, finding the
    backup's `IDENTITY` replaced by another store's or damaged, fails,
    logs at warn once however many ticks fail, and changes nothing in
    the backup. A failure to read either `IDENTITY` fails the tick or
    the open, changing nothing. (Amended 2026-11-29, item 2c.1 review.)
    The warning comes again if the backup names another store after a
    tick found it naming this one. A later tick finding the backup
    removed, emptied, or (on S3) every object deleted leaves a backup
    that restores every job; one that fails to read the backup's
    `IDENTITY` while the backup still lists it, or fails to list the
    backup, fails, changing nothing. (Amended 2026-11-29, item 2c.1
    review.) The backup restores every job straight after the tick that
    makes it again, with a checkpoint run during that tick, or with one
    run while the backup was gone that deleted the wal files of a
    checkpoint the last tick kept back. A backup lacking `VERSION` and
    its checkpoint's `walFrom` wal file does not get `VERSION`.

### E5: Self-contained backup

As a user, I want `wr manager backup -p <file>` to still write one file
that a manager can start from.

`Client.BackupDB` streams the backup in chunks of at most `backupChunkSize`
(4MiB), one request each (owner's ruling of 2026-11-07), so neither the
manager nor the client holds a whole backup, whichever the store. The first
request starts the store's `backup(w)` writing to a pipe and returns its id;
each later one names that id and the offset the client has, and gets the
next chunk, the last marked done. A chunk asked for at any other offset,
as a resent request would be, ends the backup with an error. A backup left
unfetched for `backupStreamIdleTimeout` (twice `ClientMinRequestTimeout`,
so 120s, as it counts a reply's transfer too) is abandoned, as are all of
them when the manager stops, before its readers stop, so the store's backup
ends and a waiting chunk request is told the manager is stopping. A client
that fails to write a chunk asks the manager to end the backup at once.
Amended 2026-12-08 (PR review pass 11, A8): so does one whose request for
a chunk fails, as when its reply times out, returning the request's error
whether or not the manager hears it. At most `maxBackupStreams` (4) run
at once. The store's backup stays open for the whole fetch: on the log
store it holds `ckptMu`, so checkpoints and E4 backup ticks wait for it
and concurrent backups run one after another. A store backup that
fails, even with an error wrapping `io.EOF`, fails `Client.BackupDB`,
which leaves no file. The file the client writes is byte-for-byte what
`backup(w)` wrote. A client and manager of different versions fail the
backup with an error rather than write part of one.
Amended 2026-12-09 (PR review pass 18, A5): before writing anything, the
log store's `backup(w)` opens its live checkpoint, as an E4 tick does
before shipping one, and one with no valid trailer fails the backup with
`errStoreCorrupt` naming the checkpoint under `dbFile` as configured, as
no manager could start from a backup holding it. An error reading the
file is returned as it is. Damage inside its blocks is not looked for,
which would mean reading the whole checkpoint on every backup.
Amended 2026-12-09 (PR review pass 22, A5): a restore from a
self-contained backup, at `dbFile` or `dbBkFile`, local or from S3,
requires the two zero blocks that `tar.Writer`'s `Close` writes to end
it. `archive/tar` reports a plain end of file at a member boundary just
as at a whole tar's end, so a backup cut short there would restore,
with no error, a store missing every write after the cut (an empty one
if cut after `VERSION`). One that ends without them, at a member
boundary, part way through a member, or within them, fails with
`errNotSelfContainedBackup` naming the file and saying it was cut
short (`extractTar`, `jobqueue/store_restore.go`), leaving the file as
it was and, from `dbBkFile`, creating no `dbFile`. Nothing after them
is read, so a whole backup padded with more zero blocks, as some tools
pad a tar to a record, restores.

**Package:** `jobqueue/`
**File:** `jobqueue/store_backup.go`
**Test file:** `jobqueue/store_backup_test.go`

**Acceptance tests:**

1. Given a running store, when `backup(w)` writes to a buffer while 4
   goroutines keep writing, then the bytes are a tar whose members are
   `VERSION`, one `.ckpt`, `.wal` files and history files, and opening it
   (E2) yields every job acknowledged before `backup` was called.
   (Amended 2026-11-29, item 2c.2.) The history files are
   `history.bolt` (until 2d.1), each sealed `.hist`, byte-identical to
   the store's, and at most one `NNNNNNNN.hist.tmp` holding the open
   segment's bytes to its last commit. A store converted from bbolt
   restores the complete jobs of its `history.bolt` and its segments
   (since 2d.1, of the segments its conversion wrote and those after).
   A fold or seal during the backup changes what the tar holds, not
   what it restores: once folded, the restored store answers every read
   (live and complete jobs, rep-group pages with a limit, facets,
   reverse deps, learned requirements) as the store does.
2. Given `Client.BackupDB(path)`, when called, then `path` is one regular
   file and starting a manager with it as `dbFile` restores it (E2 test 3).
3. Given a store whose backup is over 128 chunks, when `Client.BackupDB`
   runs, then the file holds every job and the live heap grows by less
   than half the file's size.

### E6: Compact

As an operator, I want `wr manager compact` to tidy the new store offline.

Phase 2. Holding the store lock (`dbFile + ".lock"`, taken as C7 says), recover,
fold the log and seal the open segment, write a checkpoint (its rotation leaves
one new empty wal file at the cut), delete covered wal files, merge `.hist`
segments smaller than `histSegmentBytes` into new ones (write, fsync, rename,
then delete inputs). D2's key lookup (the newest segment wins) and its
dropped-rglookup check take segment number order as fold order, so a merge
takes only a contiguous run of segment numbers, the merged segment takes the
run's last number, and the drops inside the run are applied to the postings
it merges, its rglookups and reverse dep group postings alike, and kept in
the merged footer, where they still drop earlier segments' postings.
`CompactStats` before/after are the directory's total bytes, and it reports
nothing else: nothing is decoded, so no record is unreadable (amended
2026-11-29 below; F5 drops its stripped and unreadable fields). Amended
2026-12-05 (PR review pass 6, A5): a store directory's bytes, before and
after, are the total size of its regular files, at the top level only,
named as files a store writes (`VERSION`, `IDENTITY`, `SOURCE`,
`history.bolt`, a file only a store writes, any of those followed by
`.tmp`, and the staging names); a bbolt file's are its size. Compact
neither counts nor reads a subdirectory, such as the backup stage or a
mount point's unreadable `lost+found`, nor counts any other file, so
neither fails nor inflates it. Refusal while
a manager runs is unchanged. On an
unconverted bbolt file, compact first runs `convertBoltDB` (same steps,
free-space check and crash safety as E1), then compacts the new store, so no
older wr is needed. Phase 1: compact on an unconverted bbolt file compacts it as
bbolt exactly as today (`db_compact.go` survives until Phase 2), so
`wrdev.sh compact-fixture` keeps passing; on a store directory it returns
`errCompactNotSupported` (unreleased; Phase 2 deletes it).

Amended 2026-11-29 (item 2d.2). A segment is small when its records'
uncompressed bytes, which its last fold frame notes, are below
`histSegmentBytes`, as the folder fills one; a run's segments total at
most `histSegmentBytes`, so a merged segment is no bigger than a full
one, and a run of one is left as it is. The merged segment holds each
key's record from the newest segment of the run holding one, copied
undecoded with its facets, and its rglookups in its postings frames
alone, where readers read them; its one fold frame notes its bytes.
Compact takes the lock and converts as a manager start does (E2,
amended 2026-11-29), at a link's target, with the lock and the
`.upgrade` sidecar beside `dbFile` as configured; its errors give no
advice to start wr again, which only a manager start adds (E2, amended
2026-12-06). It compacts only an existing `dbFile`: with nothing there it
returns `os.Stat`'s error and creates nothing, putting back no `.corrupt`
or `.sync` that a manager start would (E2 order, step 2). Its checkpoint
is the only one it makes. Nothing is decoded,
so no record is counted unreadable (a conversion refuses an undecodable
one, E1), and the std a conversion drops is not counted as stripped.

Amended 2026-12-07 (PR review pass 9, A5): `CompactDBFileStats(dbFile,
dbBkFile string)` takes the backup location as configured
(`ManagerDBBkFile`, "" for none). With one, compaction's recovery and
checkpoint delete no wal file or checkpoint (`keepRedundantFiles`, as an
export keeps them), so the store's first local wal file still continues
the incremental backup (E4): the next start's first tick ships only the
merged segments, the new sealed segment, the new wal files and the new
checkpoint, never deletes `VERSION` (no `startBackupAgain`), then deletes
the local files kept, as after any tick, and the backup's copies of the
segments the merges replaced (E4, amended 2026-12-07). For that, each merge
notes in `backup-merged` in the store directory, durably, after renaming
the merged segment into place and before deleting anything, each segment
it will delete with the number of the merged segment (the run's last), and
notes any segment an earlier merge merged into one of those as merged into
this one instead, so the proof holds after a second compaction before a
tick (amended again 2026-12-07, PR review pass 10, A5); with no backup
location it writes no such file. Until that start
the store holds those files, so compaction frees less disk then. Without
a backup location compaction is unchanged, and test 1's single wal file
holds.

**Package:** `jobqueue/`, `cmd/`
**File:** `jobqueue/store_compact.go`, `cmd/manager.go`
**Test file:** `jobqueue/store_compact_test.go`,
`jobqueue/store_compact_backup_test.go`,
`jobqueue/store_compact_backup_crash_test.go`

**Acceptance tests:**

1. Given a store with 10 small segments and 5 wal files holding 100
   unsealed completions, when compacted, then 1 segment and 1 wal file
   remain, that file is empty and numbered the checkpoint's `walFrom`,
   and every query answer is unchanged (A5 digest compare).
2. Given a compaction killed after writing the merged segment but before
   deleting inputs, when opened, then each key is found once.
3. Given a manager holding the lock, when `CompactDBFileStats` runs, then
   it returns an error wrapping `ErrDBLocked`.
4. Phase 2: given a bbolt file at `dbFile` and no manager, when
   `CompactDBFileStats` runs, then `dbFile` is a store directory,
   `dbFile.bolt-pre-dev` has the original's sha256, and the A5 query set
   gives equal digests for the bbolt file and the compacted store.
5. Phase 1 only: given a store directory at `dbFile` and no manager, when
   `CompactDBFileStats` runs, then the error is `errCompactNotSupported`,
   its text is exactly `compacting the new database store is not
   supported yet`, and the directory's files and sizes are unchanged.
6. Phase 1 only: given a bbolt file at `dbFile` and no manager, when
   `CompactDBFileStats` runs, then `dbFile` is still a bbolt file (no
   `.converting` or `.bolt-pre-` file exists), the returned stats equal
   those develop's `CompactDBFileStats` returns on a copy, and `wrdev.sh
   compact-fixture` passes.

### E7: Cloud deploy and teardown

As a cloud user, I want deploy and teardown to keep carrying my database.

- `bootstrapDBBackupLocation`: when `ManagerDBFile` is a store directory,
  it uploads a self-contained file made by `jobqueue.ExportStore` (the
  `backup -p` tar, written by `backup(w)`) to the remote's
  `.wr_<deployment>/db` (restored on the remote's first start, E2 test 3);
  when it is still a bbolt file it uploads it unchanged, as today, and the
  remote converts it on first start (E1).
- Deploy already dies if a local manager answers on its port (`cmd/cloud.go`,
  "is already running"); `ExportStore` also takes the store lock
  (`dbDir + ".lock"`) and fails with `ErrDBLocked` if a manager holds it,
  which only a manager not answering on that port can.
- Teardown with a non-S3 backup location calls
  `BackupDB(ManagerDBFile + ".sync")`, then `os.RemoveAll`s any
  `ManagerDBFile + ".old"`, renames an existing store directory to it, and
  renames the `.sync` file to `ManagerDBFile`, renaming the directory back
  if that fails. A failed `BackupDB` leaves `ManagerDBFile` as it was, even
  with `--force`, which carries on to destroy the remote. A teardown killed
  between the two renames leaves no `ManagerDBFile`, so the next local
  start opens the `.sync` file as it (E2 order, step 2), and so does a
  deploy: `bootstrapDBBackupLocation` first calls
  `jobqueue.PutBackSetAsideDB`, which puts back what E2 step 2 would,
  before deciding whether there is a local database to upload. Amended
  2026-12-06 (PR review pass 6, A7): like step 2, it puts back no
  `.corrupt` that is neither a directory nor a regular file and no `.sync`
  that is not a regular file (`BackupDB` writes only a regular file
  there), but fails with `errLeftoverNotWrs` naming it, so a deploy dies
  rather than blocking on a named pipe or uploading what a symbolic link
  leads to. The S3 branch
  also `os.RemoveAll`s `ManagerDBFile + ".old"` before its rename: today's
  `os.Rename` fails on a stale non-empty `.old` directory or a `.old` file
  when the source is a directory, and only warns, so a local start would
  open the stale store instead of restoring from S3.
- Amended 2026-12-07 (PR review pass 10, A6): with a `ManagerDBFile` that
  is a symbolic link, teardown and deploy work at the path
  `jobqueue.ResolveDBFile` gives it, the one a manager start opens (E2's
  2026-11-29 amendment), and keep the link. Teardown writes
  `<target>.sync`, sets a store directory aside at `<target>.old` and
  renames the `.sync` file to the target; the S3 branch renames the target
  to `<target>.old`. `PutBackSetAsideDB` puts back `<target>.corrupt` or
  `<target>.sync`, logging and naming `ManagerDBFile` as configured. A
  deploy makes its export file beside the target, but exports the store
  as `ManagerDBFile`, so under the lock beside it that a manager takes. A
  link to nothing is an absent `ManagerDBFile` at its target, as in E2.
  Unlike an open, `ResolveDBFile` does not refuse a `.corrupt` beside a
  link: teardown never touches it, and the next start refuses it, while
  `PutBackSetAsideDB` still does. If the link cannot be followed (such as
  `ELOOP`), teardown warns, naming the error, and syncs at `ManagerDBFile`
  as configured, as develop did, so `--force` never destroys the remote
  without a local copy of its database. Neither teardown nor deploy takes
  the store lock otherwise, as before.
  Before this, teardown wrote `<link>.sync` and renamed it over the link,
  as develop's `BackupDB` did, so a completed teardown replaced the link
  with a regular file and left the target stale, and one killed between
  its renames left `<link>.sync`, which no start or deploy puts back. This
  replaces E2's 2026-12-01 amendment.

```go
func ExportStore(dbDir string, w io.Writer) error
func ResolveDBFile(dbFile string) (string, error)
```

**Package:** `jobqueue/`, `cmd/`
**File:** `jobqueue/store_export.go`, `cmd/cloud.go`
**Test file:** `jobqueue/store_export_test.go`, `cmd/cloud_test.go`

**Acceptance tests:**

1. Given a stopped store with 10 live and 10 complete jobs, when
   `ExportStore` writes a file and a manager starts with that file as
   `dbFile`, then it has the same 10 live and 10 complete jobs.
2. Given a running manager on the store, when `ExportStore` runs, then it
   returns an error wrapping `ErrDBLocked`.
3. Given a bbolt file as `ManagerDBFile`, when the upload step runs (test
   seam), then the uploaded file has the bbolt file's sha256 and
   `ExportStore` was not called.
4. Given teardown with a local store directory and a stale `db.old`, when
   the rename step runs (test seam), then `db.old` is the store directory
   and `db` is free for the backup file.
5. Given teardown with an S3 backup location, a local store directory
   `db` and a stale `db.old` directory holding files, when the rename step
   runs (test seam), then `db.old` is the store directory, `db` does not
   exist and no warning is logged; the same holds with a stale bbolt file
   at `db.old`.
6. Given the file the upload step sent (test seam) placed at a fresh
   remote deployment's `.wr_<deployment>/db`, when that remote manager
   first starts, then `db` is a store directory with the source store's
   live and complete jobs and the message is E2 test 3's.
7. Given no `db`, a store directory at `db.old` and a backup file at
   `db.sync`, as a teardown killed between its renames leaves, when the
   upload step runs (test seam), then `db` is that file, it is what was
   uploaded, unchanged, and `db.old` is untouched.
8. Given a `ManagerDBFile` that is a symbolic link to a store directory in
   another directory, when teardown syncs (test seam), then the backup is
   written to `<target>.sync`, the store directory is at `<target>.old`,
   the target is the backup file and the link is unchanged; when a
   teardown killed between its renames left `<target>.sync` and no target,
   then the next local manager start restores it at the target, keeping
   the link, and a deploy's upload step puts it back there and sends it.

## F: Server cleanup, config, tools and docs

### F1: Config removal

As an operator, I want removed tuning knobs to be ignored, not fatal.

**Package:** `internal/`, `cmd/`, `jobqueue/`
**File:** `internal/config.go`, `cmd/conf.go`, `cmd/manager.go`,
`jobqueue/server.go`
**Test file:** `internal/config_test.go`

**Acceptance tests:**

1. Given a config file containing `managerdbbatchdelay: 50` and
   `managerdbbatchsize: 10`, when loaded, then loading succeeds and every
   other key keeps its value.
2. Given the source tree, when searched, then `DBBatchDelay`,
   `DBBatchSize`, `ReserveWriteWait` and `managerdbbatch` appear in no
   `.go` file of the wr module (`.docs/` excluded: `.docs/customdb/proto`
   is a separate module).

### F2: Concurrent key-changing modifies (delivery-queue row 15)

As a user, I want two concurrent `wr mod` calls that change keys to persist
both jobs.

**Package:** `jobqueue/`
**File:** `jobqueue/server.go`, `jobqueue/serverCLI.go`,
`jobqueue/serverREST.go`
**Test file:** `jobqueue/store_modify_race_test.go`

**Acceptance tests:**

1. Given jobs A and B and two concurrent Modify calls that each change the
   key of both, run 50 times, when each pair returns and the manager is
   restarted, then every job present in memory before the restart is
   recovered with the same key and command (0 lost persists).

### F3: dbstart over the new store

As a soak operator, I want `dbstart` output unchanged on the new store, so
that `soakgate.py`, `starttimes.py` and `relburycheck.py` keep working.

`dbstart <db dir>` prints the same TSV columns from `jobqueue.ReadStore`;
`-schema` is removed (and `wrdev.sh compact-fixture`, whose purpose was
stamping bbolt fixtures, is deleted in Phase 2).

```go
// ReadStore calls fn for every live then every complete job in a stopped
// manager's store, taking the store lock (dbDir + ".lock").
func ReadStore(dbDir string, fn func(live bool, job *Job) error) error
```

**Package:** `developers/soak/dbstart`, `jobqueue/`
**File:** `developers/soak/dbstart/main.go`, `jobqueue/store_export.go`
**Test file:** `developers/soak/dbstart/main_test.go`

**Acceptance tests:**

1. Given a store with one live psimjob (reserved, host `h1`, pid 7) and one
   complete psimjob (exit 0), when `dbstart` runs, then it prints exactly
   two lines with the columns and values the bbolt `dbstart` printed for
   the same jobs (golden test data regenerated from a bbolt run).

### F4: soakgate reads `"reservation wait"` lines

As a soak operator, I want `soakgate.py` to count non-durable hand-outs
from the new store's log lines, so that the Phase 1 crash-soak gate can be
checked once C3 removes the D1 line (`"reservation handed out before it was
recorded on disk"`) and the warning.

- New `--source wait`: in each manager segment (split and pre-start lines
  ignored as today), every `msg="reservation wait"` line adds its
  `notDurable=` to the hand-out count, placed inside or outside the stall
  windows by its `t=`, and its `abandoned=` to an abandoned total. It
  ignores D1 lines and warnings.
- `--source d1` and `--source warning` are kept unchanged, for soak trees
  from wr before this change; their cases (01 to 31) stay.
- The rotated-log refusal (`ROTATED`, exit 1) applies to every source.
- Output for `wait`: the `nondurable source=wait ...` line as today, then
  `totals n/a`, then a new line `abandoned n=<n> stalls=<k> <ok|NONE>`
  (k = stall windows; NONE when k > 0 and n = 0), then the rest as today.
  Other sources print no `abandoned` line.
- With runs above 0 and no `"reservation wait"` line in any segment, the
  hand-outs were not measured: `inside`, `outside` and `outsidePct` print
  `nan`, the abandoned line ends `NOWAIT` instead of `ok` or `NONE`, and it
  exits 1 after printing the rest (bugfix 261203; cases 37 and 38, the
  latter with no runs, which keeps rc 0 and its counts).
- `RESERVE_WRITE_WAIT_S` becomes `RESERVE_WAIT_S = 10  # jobqueue's
  reserveDurableWait() with the default timeouts`, and the docstring's
  window rule says reserveDurableWait (10s) instead of ReserveWriteWait.
- `run.sh`'s header keeps its rule: every new rule has a case that fails
  under its mutant, or is listed with the reason it cannot.

**Package:** `developers/soak`
**File:** `developers/soak/soakgate.py`
**Test file:** `developers/soak/testdata/soakgate/run.sh` with new case
directories 32 to 36

**Acceptance tests:**

1. Case 32 (wait-counts): two manager segments; lines before the first
   start with `notDurable=5`; in-segment lines with `notDurable=0
   abandoned=2`, `notDurable=1 abandoned=0` inside a stall window and
   `notDurable=2 abandoned=1` outside; one stall. Expected starts
   `nondurable source=wait inside=1 outside=2`, then `totals n/a`, then
   `abandoned n=3 stalls=1 ok`.
2. Case 33 (wait-stall-none): one stall and only `notDurable=0
   abandoned=0` lines: `nondurable source=wait inside=0 outside=0` and
   `abandoned n=0 stalls=1 NONE`.
3. Case 34 (wait-no-stalls): no stall.log, `abandoned=0` lines:
   `abandoned n=0 stalls=0 ok`.
4. Case 35 (wait-ignores-old): D1 lines and `"reservation not yet recorded
   on disk"` warnings (one `(repeated)`) beside one `notDurable=0
   abandoned=1` line: `inside=0 outside=0` and `abandoned n=1 stalls=0
   ok`.
5. Case 36 (wait-rotated): a rotated manager log in the soak manager's
   directory: output `ROTATED <file>`, exit 1.
6. `run.sh` passes with all 36 cases, and each of these mutants of
   `soakgate.py` makes at least one of cases 32 to 36 fail: summing
   `abandoned` into the hand-out count; ignoring segments; dropping the
   window placement; NONE when k = 0; NONE never.

### F5: Retire bbolt (Phase 2)

As a wr developer, I want bbolt gone, so that only one storage engine
remains.

Delete `db.go` and the files listed under "Packages and files",
`developers/soak/bboltexp/`, `.docs/reliable2/harness/statinspect/`, the
files in A2's `boltOnlyTests`, `wrdev.sh` modes `freelist-check`,
`remap-stall-check` and `compact-fixture`, and `go.etcd.io/bbolt` from
`go.mod` (the converter keeps a read-only bbolt reader, so the module stays
if needed only by `store_convert.go`). Delivery-queue row 18 closes with
`archivefold.go`.

**Package:** `jobqueue/`
**File:** as listed
**Test file:** `jobqueue/store_test.go`

**Acceptance tests:**

1. Given the tree, when searched, then `go.etcd.io/bbolt` is imported only
   by `jobqueue/store_convert.go` and its tests.
2. Given `make test`, `make race` and `make lint`, when run, then all pass.

### F6: Documentation

As an operator, I want to know what changed on disk and how to roll back.

CHANGELOG (Unreleased, each section ordered by impact, per repo style).
Under Fixed: faster adds and reservations, no backup stalls, reservations
never handed out undurable. Under Changed: the on-disk format (the
automatic one-way conversion; `managerdbfile` a store directory and
`managerdbbkfile` a backup directory or S3 prefix), rollback = stop, remove
the `db` and `db_bk` directories, rename `db.bolt-pre-<version>` to `db`
and `db_bk.bolt-pre-<version>` to `db_bk`, start the older wr, losing
everything done since the conversion; `wr manager backup -p` now writes a
tar an older wr cannot open, so rollback uses the `.bolt-pre-` files, not
such a backup; the two removed config keys.
`cmd/conf.go` comments for the two paths. `DEVELOPERS.md`: store layout,
`WR_TEST_STORE` (removed 2026-11-30, A2), `WR_STORE_RECORD`, `WR_STORE_REPLAY`,
crash-test env vars, and the fallback below for the key index.

**Package:** docs
**File:** `CHANGELOG.md`, `cmd/conf.go`, `DEVELOPERS.md`
**Test file:** none (reviewed against this list)

**Acceptance tests:**

1. Given `CHANGELOG.md`, when read, then its Unreleased section states the
   rollback procedure, that rolling back loses everything done since the
   conversion, and that an older wr cannot open a `wr manager backup -p`
   file made by this wr.
2. Given `CHANGELOG.md`, when read, then the performance and reliability
   entries listed above sit under Unreleased's `### Fixed` (in one of its
   `####` subsections), the on-disk format, conversion, rollback and
   removed config key entries sit under `### Changed`, and none of them
   under `### Added`.
3. Given `cmd/conf.go`, when read, then the `managerdbfile` comment says
   it is a directory, and the `managerdbbkfile` comment says it is a
   directory or an S3 prefix.

## Implementation Order

Phases are sequential; sub-phases within a phase are sequential unless
noted. Every sub-phase ends with `make test`, `make race` and `make lint`
passing. Work and measurements on NFS go under
`/nfs/hgi/wr/sb10-bigdb/customdb/` (README.md "Where to run on NFS").

### Phase 0: interface and harnesses (bbolt only)

- 0a: A1 (interface, server onto it).
- 0b: A2 (inspection interface, test moves).
- 0c: A3 (stats). Parallel with 0b.
- 0d: A4 (crash test against bbolt) and A5 (record/replay). Record a
  prodsim run on develop-equivalent bbolt (keep it on NFS) for Phase 1.
- Gate: no behaviour change; `make speed` (not `make speed-full`, which
  gates Phases 1 and 2) within 10% of `d1a4b6d7`.

### Phase 1: live tier on the log, history in bbolt

- 1a: B1, B2, B3 (`jobqueue/wal`).
- 1b: C1.
- 1c: C2, C4, C5, C7 (log store live tier, recovery, lock, version), with
  `history.bolt` and the overlay from D1 so history queries work.
- 1d: C6 (checkpoints), D1 (folder, stats).
- 1e: C3 (reservations), F1, F2.
- 1f: E1, E2, E3, E5, E6, E7 (Phase 1 forms), F3, F4; incremental backup
  (E4) with `history.bolt` shipped whole; C5 test 3's backup clause and
  test 8's converted-store clause; then switch default `storeKind` to log.
- Gates:
  - A4 on the log store: 16 rounds local and 16 on NFS, plus 20 damaged
    copies each, 0 missing; `FuzzScan` and `FuzzFlatSpec` 10 minutes each
    with no crasher.
  - A5: the Phase 0 prodsim recording replays against the log store with 0
    mismatches (removed methods mapped or skipped as A5 says); the A2 suite
    passes with `WR_TEST_STORE=all`.
  - Crash soak at production LSF concurrency with a staged ramp (battery10
    shape, about 6,000 runners, at least 3h, injected stalls and crashes,
    with `relbury.sh` batches at the injected kills as in the soak README):
    - 0 acknowledged writes lost: `soakgate.py`'s `missing` line has
      `absent=0` (every job a runner started is in the final
      `dbstart.tsv`, so no acknowledged add was lost) and
      `relburycheck.py` prints `problems: 0` (no acknowledged release or
      bury lost across a kill -9);
    - 0 non-durable hand-outs, including during stalls: `soakgate.py
      --source wait` (F4) prints `nondurable source=wait inside=0
      outside=0`. `notDurable` is the production `WaitWithin(0)` check
      `handOutReservation` makes on every hand-out (C3), not a test hook,
      so it is a regression guard that is nonzero only through a defect.
      Its `abandoned` line must end `ok` with `stalls` at least 1, which
      shows the stall path ran;
    - 0 double runs outside injected stalls (`soakgate.py`'s `doubles`
      line, `outside=0`).

    The soak runs without `FIXTURE` (an empty store), not from the
    converted production fixture, so its `history.bolt` holds only its own
    completions and the soak measures the log. Its backup ticks copy
    `history.bolt` whole (paced) whenever its folded position changed and
    the wal shipped since the last copy is at least its size (or it is
    small), a known caveat since Phase 1 is never released; the Phase 2
    soak gives the authoritative backup-I/O result.
  - `make speed-full`: no regression above 10% against `d1a4b6d7`.
  - Daytime NFS targets, measured apart from the crash soak, whose
    injected stalls push abandoned reservations' waits to
    `reserveDurableWait()`. Both runs fall wholly between 10:00 and 17:00
    on one weekday, with the work directory on NFS:
    - a stall-free soak: `run.sh` with `SOAK_ROOT` on NFS, `USE_FUSE=0`,
      `HOURS=1`, `RESTART_MIN=120` (so no restart falls inside the run)
      and no injectors. Every `"reservation wait"` line the manager writes
      has `p99` at most 50ms and `abandoned=0`; there is no averaging
      across lines. That histogram is the durability wait
      `persistReservation` observes (C3), which is how the target "reserve
      p99 at most 50ms" is read;
    - `TestAddLatency1000` (A3) with `WR_ADDBENCH_DIR` under the NFS work
      directory and `WR_TEST_STORE=log`: 1,000-job add p50 at most 200ms in
      each of 3 runs.
  - wrdev `crash-recovery` and every other `wrdev.sh` scenario pass.

### Phase 2: history segments, incremental backup, no bbolt

- 2a: D2.
- 2b: D3; the folder writes segments; learned samples from footers.
- 2c: E4 final form (sealed `.hist` files), E5 with segments.
- 2d: E1 to segments, E6.
- 2e: F5, F6.
- Gates: A4 and A5 as in Phase 1 against the final store (A5 against the Phase 0
  recording); the crash soak repeated; `make speed-full` within 10%; the daytime
  NFS targets measured as in Phase 1 (both runs, same rules) against the final
  store; wrdev `crash-recovery` and every other remaining `wrdev.sh` scenario
  pass (F5 deletes `freelist-check`, `remap-stall-check` and `compact-fixture`);
  `wr status -i` for production's biggest rep group on the converted
  `runstate-gate/fixtures/prod.db` no slower than develop on the bbolt fixture
  (both timings recorded in the PR).

## Appendix: Key Decisions

- **Checkpoint by merging files, not memory.** The checkpointer runs the
  recovery reducer over the previous checkpoint and sealed wal files, so the
  cut is consistent by construction and the hot path takes no lock for it
  (d2-wal.md "Risks").
- **Folder separate from checkpoints.** The folder trails the log by about
  a second, so learned requirements and history lag by about a second, not
  a checkpoint interval; the overlay covers the gap.
- **Global seq, not log order alone.** Snapshots are encoded outside the
  writer's lock; a seq taken under the job's read lock orders them, and
  replay keeps the highest per key. The reservation release wins because
  it is snapshotted later and so has the higher seq.
- **Compression placement.** s2 per add block in the handler, none on state
  records, zstd per 64KiB block for checkpoints, s2 per 64KiB block for
  history segments (zstd until 2026-12-03, D2) (phase34-compression.md "At
  saturation" and "Conclusions"). No dictionaries.
- **History independent of live state.** Today a key can be in
  `jobscomplete` and `jobslive` at once (keep-live archive, put-backs), and
  some queries filter live keys while `checkIfComplete` and add dedup do
  not. Two record planes keep every one of those answers, so dup counts and
  re-adds after `wr remove` are unchanged.
- **Key index in memory.** About 50-100MB at 2.15M completed jobs. If memory
  becomes a concern, the fallback is on-disk sorted per-segment key indexes
  with a per-segment bloom filter; DEVELOPERS.md records it.
- **No Phase 1 to Phase 2 migration.** Phase 1 never reaches a release;
  fixtures are bbolt files and reach each phase through the converter.
- **Archived-bytes budget** prices records by scaled uncompressed flat
  length (D3), pinned within 10% of Binc pricing for a typical record, so
  the 256MB guard shows no visible threshold change and needs no Binc
  encode on the query path.
- **Testing.** GoConvey per go-conventions; implementors follow
  go-implementor, reviewers go-reviewer. Fault-injection hooks (sync hold,
  sync error, crash points, free space) are unexported package vars reset
  with `Reset`. Every acceptance test has a GoConvey test; A4, A5 and the
  fuzz targets also run in the gates at larger sizes.
- **Error policy.** Durable-write errors reach the caller as today; damage
  at the log's tail (or an abandoned file's) is normal crash recovery,
  damage anywhere else is `errStoreCorrupt` and goes to backup restore; the
  only retries are the writer opening a new file after a failed batch and
  the folder retrying a fold, both with capped backoff, forever; the
  manager never stops on a write failure.
- **Apply on commit.** In-memory state changes only in a commit's `done`
  func, so a failed write leaves nothing to revert.
