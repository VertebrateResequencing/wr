# customdb PR review findings

- Branch: customdb-f397b547
- Base: origin/develop (d1a4b6d7)
- Queue owner: customdb-f397b547 orchestrator (.docs/delivery-queue.md row 20)
- Caller: PR review, spec-aware pass 1 (batched; orchestrator pushes)

## Items

- [x] A job change queued while its key is being revived is lost if the
  store closes first: `queueJobChange` (jobqueue/store_log.go ~307) runs
  it on a detached goroutine (`go (&logStateCommit{...}).append(...)`)
  that `close()` does not wait for; its `writeOpen` then fails with
  `errDBClosed`, `c.err` is never read or logged, and the change (kick,
  suspend, bury or abandoned-reserve release at shutdown) is not
  recovered. Spec "Write path" requires close to make queued changes
  durable.
  - Source: PR review pass 1, store-core reviewer; reproduced by the
    orchestrator.
  - Red command: TestPRR1A1RevivingChangeLostOnClose (scratch copy
    prr1/a1-copy/jobqueue/zz_prr1_a1_reviving_close_test.go), `go test
    -count=3 -run TestPRR1A1RevivingChangeLostOnClose ./jobqueue/`: FAIL
    3/3, `Expected: JobState("buried") Actual: JobState("")`.
  - Regression test: TestLogStoreRevivingJobChange
    (jobqueue/store_log_change_test.go), Conveys "made before close, is
    durable after close" (the ported red test, no sleeps; red 20/20 on
    HEAD with `go test -tags netgo -count 20 -run
    '^TestLogStoreRevivingJobChange$' ./jobqueue/`) and "made once close
    is waiting for the put-back, is refused and the refusal logged".
  - Approach: logChangeQueue counts each change queueJobChange hands to a
    goroutine of its own (startReviving, before queueJobChange returns;
    endReviving, deferred in queueRevivingChange). That goroutine waits
    for the reviving write (lockUnlessReviving), takes the record's seq and
    run state as queueJobChange does, and pushes it to the change queue,
    so it gets the queue's encoding, panic recovery, failure logging and
    closed handling. `wait`, which close calls before it takes closeMu,
    waits for the changes counted when called, then for the running
    drain, which by then holds them. Lock and seq ordering are unchanged.
    failQueuedChanges now logs the changes it drops after close, one line
    with their count per drain pass, not one per change.
  - Review pass 1 follow-ups: TestLogChangeQueueWaitsOverlappingRevivals
    (kills R1, startReviving replacing `revived`);
    TestLogStoreRevivingJobChangePanic (a panic appending a reviving change
    loses only it); TestLogStoreRevivingJobChangeBeforeSeqs (kills R6: it
    holds the put-back after it notes the key, before it takes its seqs,
    by holding the job's write lock, then waits for the change to either
    wait (logStoreWaitHook) or take its seq (logTransitionSeqsHook), so it
    is deterministic either way).
  - Review pass 2 follow-ups: a test seam, logRevivingPushHook, called by
    queueRevivingChange after it takes its seq and before it pushes; a
    TestLogStoreRevivingJobChange Convey ("close waits for a change of it,
    made before close, until it has been pushed") holds the change there,
    checks close has not returned within changeAppendHoldFor, then
    releases it and checks close returns and the change is recovered
    (kills endReviving before the hook and before takeStateLocked; an
    endReviving between the hook and the push is undetectable, as nothing
    yields there). TestLogChangeQueueWaitsOverlappingRevivals now also
    checks wait has not returned while the later change is still counted.
    `wait`'s doc now says it waits until the reviving count next falls to
    zero, which can include changes counted after the call.
  - Not changed, as not the same defect: appendState (reserve) returns
    its commit, whose WaitWithin gives the caller errDBClosed, and the
    reserve then answers "no job"; appendExit's caller blocks through the
    reviving wait, so no exit has returned before close starts and is then
    lost. An exit racing close (such as a lost-run release on a background
    goroutine) is refused with errDBClosed whether or not its key is
    reviving, as the spec has every append after close refused.
  - Mutants (scratch copy, covering tests only, -count 5), all 17
    KILLED: R1 startReviving always replaces revived; R6 reviving change
    skips the reviving wait; close not waiting for reviving changes;
    counting inside the goroutine; wait taking one snapshot; dropped
    changes not logged; bypassing the queue (the old direct append);
    endReviving before the hook; endReviving before takeStateLocked; wait
    draining first; endReviving never closing; wait skipping the drain;
    no startReviving; no endReviving (close hangs: test timeout);
    endReviving closing one early; logging only more than one drop; a
    zeroed run state.
  - Files: jobqueue/store_log.go, jobqueue/store_log_change_test.go.
  - Gates (farmgate runs/bf1): test, race, lint, vet and speed all PASS.
  - Gates after the follow-ups (farmgate runs/bf1b): test, race, lint and
    vet PASS. Speed not rerun: the only non-test changes are on the
    reviving path (rare), close's wait and logging after close; the
    queueJobChange hot path is unchanged.
  - Gates after the pass 2 follow-ups (farmgate runs/bf1c): test, race,
    lint and vet PASS.
- [x] `runStateRecovery`'s `dropped`, `undecodable` and `dropErr`
  (jobqueue/store_runstate.go) are reportedly never set, so the
  server.go branches reading them (~2350-2362) are dead, yet
  store_record.go (~1785) records them in the A5 digest. Verify; remove
  or wire up.
  - Source: PR review pass 1, store-core reviewer (unverified).
  - Verified: the only producer, logStore.recoverIncompleteJobs
    (jobqueue/store_log.go), sets only `applied`; nothing assigns
    `dropped`, `undecodable` or `dropErr` (bbolt-era fields).
  - Approach: runStateRecovery is reduced to `applied`, whose comment now
    says it counts the live jobs recovered, each with its latest state
    record applied. decodePriorJobs drops its three dead warning
    branches. The A5 digest keeps its shape: canonicalRunStateRecovery
    gives `[applied, 0, nil []string, nil]`, as bbolt's report digested
    when it dropped nothing, because the Phase 0 recording (item 2g.2)
    and the bolt fixtures in jobqueue/testdata/store_record hold
    recoverIncompleteJobs digests of that shape. A mutant digesting only
    `[applied]` fails TestStoreRecordReplayAcrossStores.
  - No new test: no supported behaviour changes (the removed warnings
    could never fire); the record/replay tests cover the digest.
  - Files: jobqueue/store_runstate.go, jobqueue/server.go,
    jobqueue/store_record.go.
- [x] jobqueue/store_recover.go duplicates jobqueue/wal's file naming and
  header length (`walFileExt`, `walFileDigits`, `walHeaderLen`,
  `walFilePath`, `walFileNumbers`); drift would make recovery treat
  every wal file as corrupt. Export them from wal and reuse.
  - Source: PR review pass 1, two reviewers independently.
  - Approach: wal exports `SegmentExt`, `SegmentDigits`, `SegmentPath`,
    `SegmentNumber`, `HeaderLen` (untyped, as jobqueue's copy was) and
    `LenFlagsLen` (FrameHeader is now LenFlagsLen + 4). jobqueue deletes
    `walFileExt`, `walFileDigits`, `walHeaderLen`, `walLenFlagsLen` and
    `walFilePath`, and uses wal's names everywhere, including the
    checkpoint, hist and backup-part names that share the segment
    number's digits. `walFileNumbers` stays, as it lists a directory
    through readStoreDir's test hook, but parses names with
    wal.SegmentNumber. Behaviour is unchanged; existing tests pin the
    header length (TestParseHeader, and TestWriterSyncHold's first
    record offset of `headerEnd`), so no new test.
  - Files: jobqueue/wal/files.go, jobqueue/wal/frame.go,
    jobqueue/wal/writer.go, jobqueue/store_recover.go and the jobqueue
    files using the deleted names (store_backup.go, store_backup_tick.go,
    store_checkpoint.go, store_log.go, store_open.go, store_seal.go,
    store_segment.go and 17 test files).
- [x] `wal.Writer.AppendBlocks` with no blocks (open or closed writer)
  returns a `Commit` with a nil batch, and `Wait`/`WaitWithin` on it
  panic with a nil pointer dereference (jobqueue/wal/writer.go:359-376,
  174-178). Latent: the only caller (store_log.go ~963) discards the
  Commit and never passes zero blocks. Reject zero blocks and mismatched
  `ns`/`dones` lengths up front, as `checkBlock` does for malformed
  blocks.
  - Source: PR review pass 1, wal/recovery area reviewer; red test
    TestPRRAppendBlocksEmptyOpen / TestPRRAppendBlocksClosedNoDones
    (scratch, deleted): both panic.
  - Verified: the only caller, writeFramesCounted (store_log.go), calls
    AppendBlocks only for more than one op, with blocks, ns and dones
    all sized from f.chunks, which always returns at least one chunk.
  - Approach: AppendBlocks first calls checkBlocksArgs, which panics with
    a clear message given no blocks or an ns or dones whose length is not
    blocks', before taking the lock or queueing anything (a mismatched
    ns used to panic on an index with w.mu held, hanging Close). The
    cost is two length compares per call.
  - Regression test: TestWriterAppendBlocks, Convey "AppendBlocks panics,
    before queueing anything, given" (no blocks, open and closed; too few
    ns; too many dones; too few dones after Close), checking that the
    writer then closes with no records. Red before the fix: no panic for
    no blocks, and a test timeout (Close hung) for too few ns.
  - Files: jobqueue/wal/writer.go, jobqueue/wal/writer_test.go.
- Gates for items 2-4 together (farmgate runs/bf234): test, race, lint
  and vet PASS. Speed not run: none touches a hot path; item 4 adds two
  length compares per AppendBlocks call.
- [x] Small follow-ups from the items 2-4 review: tie `wal.HeaderLen`
  to `len(headerMagic)` with a compile-time assertion (wal/writer.go:49);
  use `wal.SegmentExt` for `crashWalSuffix` (store_crash_test.go:128);
  make the item 4 Convey's Close fail fast with a bounded wait instead of
  hanging to the binary timeout (wal/writer_test.go ~851).
  - Source: items 2-4 reviewer, incidental.
  - Red: none (no behaviour changes); each is proven by a mutant.
  - Approach: wal/writer.go has
    `var _ = [1]struct{}{}[HeaderLen-len(headerMagic)-4-8]`, which does
    not compile unless HeaderLen is the magic's length plus a u32 and a
    u64 (HeaderLen stays untyped); `crashWalSuffix` is
    `wal.SegmentExt`; TestWriterAppendBlocks' panic Convey makes its
    writer with NewWriter, not newTestWriter (whose Reset Close is
    unbounded), and both `appendsNothing` and its Reset close it through
    closesWithin, which gives up after testTimeout (10s).
  - Mutants (scratch copy, covering tests only): a headerMagic one byte
    longer does not compile (`index ... (constant -1 of type int) must
    not be negative`); checkBlocksArgs not checking ns now FAILs in 20s
    (it ran to the 10 minute binary timeout with only appendsNothing
    bounded, as newTestWriter's Reset Close hung).
  - Files: jobqueue/wal/writer.go, jobqueue/wal/writer_test.go,
    jobqueue/store_crash_test.go.
- [x] An archive whose `s.write` fails returns its decided outcome (e.g.
  `archiveRemovedLive`) with the error: `archiveCompletion`
  (jobqueue/store_log.go ~2771-2774) returns `a.outcome, err` when
  `appendArchive`'s `writeArchive` fails, while the batch-failure path
  returns `archiveNotWritten`. `Server.finishArchive` (serverCLI.go
  ~1839) calls `removeArchivedItem(ctx, job, key, outcome)` before
  checking `err`, so it would drop the queue item of a job the store
  still holds live. Reachable only when `f.blocks` fails (a frame over
  `wal.MaxFrameLen`), but the two failure paths should agree: return
  `archiveNotWritten` whenever `err != nil`.
  - Source: PR review pass 1, store_log area reviewer (quotes verified
    by the orchestrator; unproven: needs a seam to fail `s.write`).
  - Red command: `go test -tags netgo --count 1 ./jobqueue -run
    '^TestLogStoreArchiveWriteFails$'` FAILs on HEAD: `Expected:
    archiveOutcome(0) Actual: archiveOutcome(1)` (archiveRemovedLive with
    the error), and the server Convey's queue Get is `not found`.
  - Approach: archiveCompletion returns archiveNotWritten whenever
    appendArchiveOpen fails, and its decided outcome only with no error
    and nothing written. New test seam `logBlocksHook` (atomic, called
    with a multi-record write's ops at the start of `logFrames.blocks`)
    fails the write as an unframeable block does.
  - Regression test: TestLogStoreArchiveWriteFails
    (jobqueue/store_log_ops_test.go): the store reports
    archiveNotWritten with the error and keeps the job live and not
    complete across reopen; on a real server, finishArchive given that
    result answers ErrDBError and keeps the job's queue item in run.
  - Files: jobqueue/store_log.go, jobqueue/store_records.go,
    jobqueue/store_log_ops_test.go.
- [x] `parseLimit` reads its removed byte as `fr.u8() == limitRemovedFlag`
  (jobqueue/store_records.go:639), so a byte other than 0 or 1 is read
  as "not removed" instead of malformed, unlike the file's other
  parsers. Reject values above `limitRemovedFlag` with
  `errLogRecordMalformed`.
  - Source: PR review pass 1, records area reviewer (smell; wal CRCs
    keep disk damage out, so only a writer bug could produce it).
  - Red command: `go test -tags netgo --count 1 ./jobqueue -run
    '^TestLogLimitRecordRemovedByte$'` FAILs on HEAD: a removed byte of 2
    parses with a nil error (`ShouldWrap` given `<nil>`).
  - Approach: parseLimit keeps the byte and returns errLogRecordMalformed
    (with the byte) when it is above limitRemovedFlag.
  - Regression test: TestLogLimitRecordRemovedByte
    (jobqueue/store_log_test.go): bytes 0 and 1 parse as the limit and the
    removal; 2 and 0xff are malformed.
  - Mutants (covering test only), both KILLED: the check dropped; `>=`
    for `>`.
  - Files: jobqueue/store_records.go, jobqueue/store_log_test.go.
- [x] Fold-frame parsing narrows two fields to 32 bits without a range
  check (jobqueue/store_seal.go:246 `j.block = uint32(r.uvarint())`,
  :290 `historyPos{file: uint32(r.uvarint()), ...}`), so a value of 2^32
  or more wraps and can pass `blocksExist`; the footer parser uses
  `r.u32()` for the same fields. Use `r.u32()`.
  - Source: PR review pass 1, segments area reviewer (smell; needs a
    CRC-valid frame with wrong contents).
  - Red command: `go test -tags netgo --count 1 ./jobqueue -run
    '^TestHistFoldFrameWideFields$'` FAILs on HEAD: a frame whose wal file
    number, block or index is 2^32 or more parses (`Expected: false
    Actual: true`).
  - Approach: parseHistFoldFrame reads the folded position's file, and
    parseHistFoldJob the block and the index (which narrowed the same
    way), with `r.u32()`, which marks the reader bad above MaxUint32, so
    the frame is not a whole one.
  - Regression test: TestHistFoldFrameWideFields
    (jobqueue/store_segment_test.go): 2^32, 2^32+1 and MaxUint64 in each
    of the three fields are refused; MaxUint32 still parses.
  - Mutants (covering test only), all 3 KILLED: each field narrowed back
    with `uint32(r.uvarint())`.
  - Files: jobqueue/store_seal.go, jobqueue/store_segment_test.go.
- [x] A segment seal whose `os.Rename(path+".tmp", path)` reports an error
  after actually renaming (an NFS retry can do this) leaves the writer
  reopening the missing `.tmp` on every later fold, so history stops
  folding until restart (jobqueue/store_segment.go ~1410, store_seal.go
  ~731 `w.reset()`). Production's DB is on NFS. On a rename error, check
  whether the destination exists and the source is gone, and treat that
  as success; check other rename sites (checkpoint publish, compaction,
  backup) for the same pattern. Not a location special case: the check
  applies everywhere.
  - Source: PR review pass 1, segments area reviewer (unproven; needs a
    rename seam to fake the error).
  - Same pattern found by the backup area reviewer at
    jobqueue/store_backup.go ~598 (`dirTarget.put`, which also joins a
    spurious ENOENT from `os.Remove(tmp)`; lasting effect: a checkpoint
    that landed is never added to `b.ckpts`, so a stray one stays until
    restart), ~658 (`dirTarget.moveAside`, skips its `syncDir`) and
    store_open.go ~1295 (`writeFileDurably`). Fix all sites with one
    shared helper.
  - Red: none at the sites (no rename seam); the helper's unit test is
    the regression test.
  - Approach: `storeRename` (jobqueue/store_open.go) is
    `renameChecked(os.Rename, ...)`: on a rename error it Lstats both
    paths and returns nil if the source is gone and the destination is
    there; otherwise, including a source Lstat error other than
    not-exist, it returns the rename's error. No location special case.
    Used at every store rename: segment seal, `dirTarget.put` (now
    `removeIfExists(tmp)`, dropping the spurious ENOENT),
    `dirTarget.moveAside`, `writeFileDurably`, `publishCheckpoint` (also
    `removeIfExists`), compaction `placeMerged`, conversion
    `renameBack`/`setAside`/`publish`, and restore's
    `replaceWithRestored`/`setAside`/`putBack`. Not changed (not store
    code): `Client.BackupDB` (client.go ~2754) and the server's
    `uploadFile` (server.go ~6537).
  - Regression test: TestStoreRenameChecked
    (jobqueue/store_open_test.go): a rename that renamed a file or a
    directory then failed is success; one that did not rename returns
    its error (also with the destination already there, and with a
    source that cannot be looked up); a source gone without reaching the
    destination returns the error.
  - Files: jobqueue/store_open.go, jobqueue/store_backup.go,
    jobqueue/store_segment.go, jobqueue/store_checkpoint.go,
    jobqueue/store_compact.go, jobqueue/store_convert.go,
    jobqueue/store_open_test.go.
- [x] `retrieveCompleteJobsByKeys` turns a history read error into "no
  such job": its callback (jobqueue/store_history_read.go ~657-665) keeps
  only `errj == nil` jobs and always returns nil, so `errStoreCorrupt`,
  `wal.ErrBadRef`, I/O errors and a mid-read close become an empty
  result. Callers then answer "does not exist" (`checkJobByKey`, used by
  the modify key-collision check at job.go ~3190), or show nothing
  instead of a DB error (`completeJobsByKeys`, web `completedJobByKey`,
  `touchAfterOwnRunEnded`, `subscriptionCatchUpByKeys`). Develop could
  fail there only on decode. Every other history query reports these as
  corrupt (D3 test 12). Skip only decode failures; return the rest.
  - Source: PR review pass 1, history-read area reviewer.
  - Red: in `TestHistoryBlockReads`'s damaged-block Convey,
    `s.retrieveCompleteJobsByKeys([]string{key})` returns `jobs=0
    err=<nil>`; `So(errk, ShouldWrap, errStoreCorrupt)` fails.
  - Red command: `go test -tags netgo --count 1 ./jobqueue -run
    '^TestHistoryBlockReads$'` FAILs on HEAD at that assertion (`you
    provided: '<nil>'`).
  - Approach: the callback reads through `historyRead.decodableJobs`,
    which skips a key with no entry or whose entry fails to decode
    (`errFlatMalformed`, as bbolt's decodeJob skip) and returns every
    other error; retrieveCompleteJobsByKeys returns no jobs with it, so
    `closedOr` and ErrDBError reach callers. checkJobByKey and so the
    modify key-collision check (job.go ~3190) already return the error.
  - Regression tests: the damaged-block Convey of TestHistoryBlockReads
    (jobqueue/store_history_blocks_test.go) also asserts a Server's
    checkJobByKey wraps errStoreCorrupt; TestStoreCheckIfComplete
    (jobqueue/store_jobs_test.go) "skips an entry that cannot be decoded,
    as bbolt did" (a nil Behaviour) keeps the skip.
  - Files: jobqueue/store_history_read.go,
    jobqueue/store_history_blocks_test.go, jobqueue/store_jobs_test.go.
- [x] A `--limit 1` history query allocates in proportion to the rep
  group's history: `repGroupKeys` (store_history_read.go ~209-224)
  builds a map and sorted slice of every key, and `selectOldest` (~346)
  allocates `[]byte(k.String())` for every offered key. Measured ~430
  bytes/job (2,000 jobs 0.89MB, 20,000 jobs 8.5MB), so ~0.9GB churn for
  a 2M-job group per `wr status -z --limit 1`; develop walked a cursor.
  Merge the sorted per-segment postings and overlay keys lazily, pass
  `logKey` to the selector and stringify only selected keys; add a test
  that allocation for a limited query does not grow with history.
  Also: remove the unused `archivedScan.decoder` (store_history_page.go
  ~230, set at store_history_read.go ~296) and fix the stale
  `selectOldestArchivedJobs` comment (store_history_page.go ~222-225).
  - Source: PR review pass 1, history-read area reviewer (measured).
  - Red command: `go test -tags netgo --count 1 ./jobqueue -run
    '^TestHistoryLimitQueryAllocationIndependentOfHistory$'` FAILs on
    HEAD: `Expected '6776864' to be less than '1350640'` (a limit 1 query
    allocates 675KB at 2,000 completions and 6.78MB at 20,000). After the
    fix: about 6.6KB and 7.4KB.
  - Approach: historyRead.eachRepGroupKey merges, through a heap of
    cursors, the sealed segments' rglookup postings (sorted already, read
    through the footer cache, filtered per key by `unlooked` and
    droppedSince as before) with the overlay's and the open segment's
    keys, which it sorts; equal keys from several sources are given once,
    in key order. selectOldest offers each key as it comes; candidates
    carry a logKey, so decodeSelected parses nothing and only the
    selected are decoded. oldest() uses slices.SortStableFunc
    (sort.SliceStable allocated a swapper on every prune, every 2 offers
    at limit 1). repGroupKeys, for the other rep group queries, collects
    eachRepGroupKey. archivedScan.decoder is gone and its comment names
    historyRead.selectOldest. histIndex.lookedUp, then used only by
    store_convert_test.go, moved there as a test helper over
    eachRepGroupKey, so the conversion test now checks the merge against
    bbolt's bucket.
  - Regression test: TestHistoryLimitQueryAllocationIndependentOfHistory
    (jobqueue/store_history_limit_test.go): sealed histGrowStore stores of
    2,000 and 20,000 completions, reopened, and a limit 1 query's fewest
    bytes over 5 runs (MemStats TotalAlloc, after a warming query) at
    20,000 is under twice that at 2,000. TestHistoryLimitQueryTiedStarts
    (same file): of 200 completions started at 3 different times, a limit
    40 query returns the first 40 in key order of those started first, as
    the full answer's stable sort does. The existing limit, order and
    equivalence tests pass unchanged.
  - Mutants (scratch copy, the history tests `-run
    'Hist|RepGroup|StatusSummary|Convert|Oldest'`), all 11 KILLED: no
    dedupe of a key in several sources; `unlooked` ignored; droppedSince
    ignored; heap descending; overlay keys dropped; open keys unsorted;
    open keys dropped; a cursor's first key not checked; selectOldest
    collecting every key first; each offered key stringified; and
    oldest() with slices.SortFunc (it SURVIVED until
    TestHistoryLimitQueryTiedStarts was added, as was sort.Slice for
    sort.SliceStable before).
  - Found, not fixed (routed to the caller): viewHistory's
    `maps.Clone(s.state.overlay)` copies the overlay map at the size it
    grew to, as Go maps never shrink, so every history query pays for the
    overlay's peak, not what it holds: without the reopen, the 20,000
    store's (60,000 archived before one fold) costs about 1.7MB a query
    with an empty overlay. The test reopens its stores to measure history
    alone.
  - Files: jobqueue/store_history_read.go, jobqueue/store_history_page.go,
    jobqueue/store_history.go, jobqueue/store_history_limit_test.go,
    jobqueue/store_convert_test.go.
- [x] `ExportStore`/`ReadStore` (jobqueue/store_export.go ~101) open the
  store with backups off (`openLogStore` -> `openBackedLogStore(ctx, dir,
  nil)`), so `deleteRedundantAtOpen` (store_log.go ~486-492) deletes wal
  files the store's incremental backup still needs (nil
  `incBackup.mayDelete` returns true). After `wr cloud deploy` exports a
  production store whose last tick failed, the next manager start must
  re-ship everything and the backup cannot be restored meanwhile. An
  export should not change the store it reads: skip deleting redundant
  files when opening for export or read.
  - Source: PR review pass 1, backup area reviewer (traced; unproven).
  - Red command: `go test -tags netgo --count 1 ./jobqueue -run
    '^TestLogStoreIncrementalBackupShipsWhatItLacks$'` FAILs on HEAD:
    `expected .../queue.db/00000001.wal to exist` after ExportStore.
  - Approach: recoverLogStore takes a `redundantFiles` option;
    openStoppedStore (ExportStore, ReadStore) recovers with
    `keepRedundantFiles` and starts the background itself, and
    deleteRedundant deletes nothing for such a store, covering open,
    the checkpointer and close alike. The manager and compaction pass
    `deleteRedundantFiles` (unchanged behaviour). .golangci.yml's G703
    exclusion gains store_export.go, where the changed call graph made
    the unstable taint rule fire on checkStoreDir's os.Stat.
  - Regression test: TestLogStoreIncrementalBackupShipsWhatItLacks
    (jobqueue/store_backup_tick_test.go), Convey "once it is closed,
    exporting and reading it keep w, and a tick of the store reopened
    makes a backup that restores its jobs".
  - Files: jobqueue/store_log.go, jobqueue/store_checkpoint.go,
    jobqueue/store_compact.go, jobqueue/store_export.go,
    jobqueue/store_backup_tick_test.go, .golangci.yml.
- Gates for the four items above (archive outcome, rename, retrieval
  error, export deletion) together (farmgate runs/bfA): test, race, lint,
  vet and speed PASS (speed: no benchmark or scenario worse by more than
  10% beyond its limit). Mutants, each run with its covering tests only:
  retrieval 4/4 KILLED; archive outcome 2/2 KILLED; rename helper 5/5
  KILLED, and `storeRename` calling `os.Rename` directly SURVIVES (no
  seam fakes a misreporting rename at the sites); export 4/4 KILLED.
- [x] When an archive's write fails, rerun guards have already noted it:
  `appendArchive` -> `decideArchive` -> `archiveOutcomeLocked`
  (jobqueue/running_dependent.go ~546) calls `guards.archiving`, which
  calls `noteArchived(key)` on every guard before the write. Check
  whether a guard acting on an archive that never landed can make an add
  skip or wrongly rerun a dependent; fix if so (note only after the write
  succeeds, or un-note on failure).
  - Source: batch A reviewer, incidental (predates the fix; untested).
  - Finding: two parts, one a defect. (1) An archive a guard KEPT live
    (rerunGuards.archiving -> keeps, as the add had written) whose write
    then fails leaves `kept[key]` set, so `guard.keptLive(key)`, and so
    the add's `wasPutBack(key)`, reports the job put back live to run
    again when nothing was written: a misreport. The server consults
    wasPutBack only for a dependent that has left the queue
    (resurrectArchivedDependents), which a failed archive does not cause
    (finishArchive keeps the item in run), so it acts on it only if the
    job is also released and removed in the add's window; it would then
    queue the job as already live with no live record. (2) A guard that
    NOTED an archive that never landed is harmless: the add's write
    (addGuardPutBack) puts back only a noted key that is no longer live
    and is complete; after a failed archive the key is live, and if
    something else (a delete) makes it not live, putting a complete
    dependent back is what an add that read its dependents after the
    delete does too (the delete keeps its reverse dep group postings), so
    no add skips a rerun or wrongly reruns one.
  - Red command: `go test -tags netgo --count 1 ./jobqueue -run
    '^TestLogStoreRerunGuardFailedArchive$'` FAILs on HEAD: after the
    archive's write fails (logBlocksHook) and after its batch fails with
    EIO, `guard.keptLive(d)` is `true` (`Expected: false Actual: true`).
  - Approach: un-keep on failure. archiveCompletion's two failure paths
    (appendArchiveOpen's error, the batch's) return through
    logStore.failedArchive, which calls rerunGuards.archiveFailed to drop
    the key from every registered guard's kept set. The claim on the key
    holds until archiveCompletion returns, so no other archive of it
    keeps it meanwhile. Notes stay as they are, so the ordering guarantee
    (an archive notes under guardMu before it appends) is untouched.
  - Regression test: TestLogStoreRerunGuardFailedArchive
    (jobqueue/store_log_guard_test.go): with a guarded add written and its
    guard held, an archive of d whose write fails, or whose batch fails
    with EIO, leaves keptLive false and d live across reopen; one that
    writes keeps d live for the add.
  - Mutants (covering test only), all 4 KILLED: archiveFailed never
    called; the write failure path not un-keeping; the batch failure path
    not un-keeping; unkeep a no-op.
  - Files: jobqueue/running_dependent.go, jobqueue/store_log.go,
    jobqueue/store_log_guard_test.go.
- Gates for the last five items together (farmgate runs/bfB): test
  (1360 passed), race (1360 passed), lint (0 issues), vet and speed PASS
  (speed: no benchmark or scenario worse by more than 10% beyond its
  limit; the rep group reads are faster or within their accepted
  limits). No benchmark covers the limited query alone; its cost is
  pinned by TestHistoryLimitQueryAllocationIndependentOfHistory.
  - Reviewed (clean context): PASS on items 1-5 of batch B; reds fail on
    HEAD and pass with the fixes, 20 of 20 mutants KILLED, farmgate
    `runs/rbfB` test, race, lint, vet and speed PASS.
- [x] Every history query pays for the overlay map's peak size:
  `viewHistory` (jobqueue/store_history_read.go ~919) does
  `r.overlay = maps.Clone(s.state.overlay)` (and clones `unlooked` at
  ~922). Go maps never shrink and `maps.Clone` copies every group of the
  source table, so after a big archive burst or a startup replay of the
  overlay, each later history query copies that peak until restart
  (about 1.7MB a query with an empty overlay in a 20,000-job store that
  archived 60,000 jobs before one fold).
  - Source: found by the batch B implementor, confirmed by its reviewer
    (go1.27.1 internal/runtime/maps/table.go `table.clone`).
  - Same cause, same cost: `viewHistory` also clones the queried rep
    group's `repGroupKeys` map, and `reverseDepKeys` (store_log.go) clones
    `unlooked`. A sized copy at the read sites alone would fix the
    allocation but not the time: copying a 1,000,000-peak map that holds
    100 entries still walks the whole table (5.4ms a query, measured).
  - Red command: `go test -tags netgo --count 1 ./jobqueue -run
    '^TestHistoryQueryAllocationAfterFoldShrinks$'` FAILs on HEAD, with
    the bytes a limit query allocates against the same store reopened:
    overlay grown to 60,000 then folded empty `Expected '1754856' to be
    less than '14800'`; 20,000 keys modified then folded (`unlooked`
    empty) `Expected '874896' to be less than '2336'`; 20,000 rglookups
    of the queried rep group folded, 1 left `Expected '874984' to be less
    than '2928'`.
  - Approach: shrink the state maps instead of copying differently.
    logState counts the deletes from `overlay` (unfold), `unlooked`
    (relook) and each rep group's `repGroupKeys` (new dropLookup, used by
    unlookUp and dropLookups). At the end of each fold, dropFolded calls
    logState.shrinkDropped under the store's lock, which replaces each
    map with a copy sized to its entries once its deletes since it was
    made are at least its entries (`shrunk`), and forgets the counts of
    rep groups with no rglookups left. The map stays within a constant
    factor of its entries at an amortised constant cost per delete.
    Readers still copy under the read lock, so they see the same
    snapshot as before. The copy runs in one lock hold, in time
    proportional to the entries left, after the fold dropped at least as
    many in batches.
  - Regression test: TestHistoryQueryAllocationAfterFoldShrinks
    (jobqueue/store_history_shrink_test.go), one Convey per map. The
    second and third pause the background folder (pauseLogFolder), since
    one under `-race` folded the late rglookup first.
    TestHistoryLimitQueryAllocationIndependentOfHistory no longer reopens
    its stores to dodge this bug. overlayEmpty (store_fold_test.go) now
    also requires no rep group entry in `repGroupKeys` and no drop count.
    comparableLogState (store_recover_test.go) leaves out the drop
    counts, which a replay starts afresh.
  - Files: jobqueue/store_records.go, jobqueue/store_seal.go,
    jobqueue/store_history_shrink_test.go,
    jobqueue/store_history_limit_test.go, jobqueue/store_fold_test.go,
    jobqueue/store_recover_test.go.
  - Mutants (scratch copy; the regression test, plus TestStoreFold.* for
    the rep group count cleanup): 11 KILLED, 2 SURVIVED. KILLED: no
    shrinkDropped call; overlay, unlooked or rglookups not shrunk (3);
    unfold, relook or dropLookup not counting (3); shrunk never copying;
    shrunk's copy losing entries; the count of a rep group with no
    rglookups kept; the shrink without a presence check (re-creates an
    empty map). SURVIVED: shrunk not zeroing the count, which only makes
    later folds copy again, a cost the query never sees; and a shrink
    threshold of 2x entries, an equivalent tuning choice at the test's
    inputs (0 or 1 entries left).
  - Targeted `-race` (CGO_ENABLED=1), 3 runs, all ok, no races:
    `-run '^(TestStoreFold|TestStoreModify|TestHistoryQueryAllocationAfterFoldShrinks)'`.
  - Gates (farmgate runs/bfC): test PASS (1361 passed), race PASS (1361
    passed), lint PASS (0 issues), vet PASS (5 tag sets) and speed PASS
    (no benchmark or scenario worsened by more than 10% at p<0.05 beyond
    its own limit, and every scenario met its thresholds).
  - Reviewed (clean context): PASS. Red fails on HEAD and passes with the
    fix; no reader holds a state map across a lock hold, so replacing
    one loses nothing; 11 mutants KILLED, 4 SURVIVED that change only
    when a same-content copy is made (performance, not results);
    farmgate `runs/rbfC` test, race, lint, vet and speed PASS.
- [x] A `wr kill` made while a reservation waits on `persistReservation`
  (up to `reserveDurableWait`) is counted as a kill (`killRunningJob` sets
  `job.killCalled`, jobqueue/server.go ~7700), but if that reservation is
  then abandoned (spec C3), `releaseAbandonedItem`
  (jobqueue/serverCLI.go ~1310) makes the job ready via
  `unreserveChange` (~153) and the next reservation's `resetRunLocked`
  clears `killCalled` (jobqueue/job.go ~814), so the job runs anyway.
  On develop the job was always handed out and its first touch returned
  kill.
  - Source: spec-aware PR review pass 1, server/caller area.
  - Red: `go test -tags netgo -count 1 ./jobqueue/ -run
    '^TestPRRKillDuringAbandonedReservation$'` (scratch test
    prr-server/prr_kill_abandon_test.go): second reservation's Touch
    `Expected: true Actual: false`.
  - Red (regression test, HEAD copy with only the test and a stub
    `abandonDecidedHook` declaration added): `CGO_ENABLED=1 go test -tags
    netgo -count 1 ./jobqueue/ -run '^TestStoreReserveKillDuringAbandon$'`:
    FAIL, the kill reported true, then `Expected: queue.ItemState("bury")
    Actual: queue.ItemState("ready")`.
  - Regression test: TestStoreReserveKillDuringAbandon
    (jobqueue/store_reserve_test.go). The first Convey ports the red test:
    a kill made as the abandon begins (beforeJobChangeHook) is reported, a
    second kill once the bury is decided is reported too, and the job's
    item is buried with FailReasonKilled and a "was not started" stderr,
    also after a restart; the other running job's limit group usage is
    still held (given back once), the runner hold is gone, the status
    feed moves it running to buried, a further reserve gets nothing, and
    no runner is wanted afterwards. The second Convey kills once the
    manager has decided to release (new test seam `abandonDecidedHook`):
    the kill is refused, the job is reserved again, its touch is not a
    kill, and a kill of that new run works.
  - Approach: `releaseAbandonedItem` reads `killCalled` under the job's
    lock and, in the same hold, marks the job `abandoned` if it is not
    killed. A killed job is buried by `buryKilledAbandoned` through the
    existing `releaseRun` (forceBury, FailReasonKilled, stderr `command
    [...] was not started: ... killed by user request`, pinned to the
    reservation's run token): the same end state a runner's
    `buryKilledBeforeStart` gives on develop after its first touch returns
    kill, without the runner or the behaviours (no workspace was made).
    `releaseRun`'s queue callback gives back the limit groups once,
    forgets the runner hold, decrements the scheduler group count (the job
    no longer wants a runner) and queues the buried job's write; the queue
    move gives the status feed its running to buried delta.
    `Job.killableLocked` refuses a kill of an `abandoned` job, so a kill
    landing after the decision is answered "not running" rather than
    reported and lost; `resetRunLocked` clears the mark at the next
    reservation. Other paths checked: `ReleaseWith` in
    `applyReleaseQueueChange` and `BuryWith` in `buryItemWhereItIs` are
    runner or lost/kill releases, unchanged from develop; `resetRunLocked`
    in serverWebI reruns a completed job; the `errDBClosed` abandon undoes
    nothing and a restart loses an in-memory kill as on develop.
  - Files: jobqueue/serverCLI.go, jobqueue/job.go, jobqueue/server.go,
    jobqueue/store_reserve_test.go.
  - Mutants (scratch copy, the regression test): 10 KILLED, 2 SURVIVED.
    KILLED: never marking abandoned; killableLocked ignoring abandoned;
    never burying a killed job; resetRunLocked keeping abandoned; no
    forceBury (delay); FailReasonLost; no stderr; deciding after the
    hook; isRun always false; marking abandoned even when killed.
    SURVIVED, equivalent: no forceStorage (a buried job's std is stored as
    a failure anyway); dropping the ErrNotRunning error when the bury
    moved nothing (only reachable if the item left the run sub-queue,
    which handingOut prevents; it changes a warn line).
  - Gates (farmgate runs/bfD): test PASS (1362 passed), race PASS (1362
    passed), lint PASS (0 issues), vet PASS (5 tag sets). Speed not run:
    the change is on the abandon path only, not the reserve hot path.
  - Follow-ups (coordinator request): the killed branch now logs
    `reserveAbandonedKilledLogMsg` ("... the job was not handed out and
    was buried as killed") through `s.warns`, and the release branch keeps
    `reserveAbandonedLogMsg` ("... and is ready again");
    `releaseAbandonedItem` now reports whether it buried the job. No test
    asserts this path's log lines, so none was added; a -v run of the
    regression test shows one line of each. Spec C3
    (.docs/customdb/spec.md, after step 6) now describes the
    bury-as-killed branch and the refusal of a kill after the release
    decision, and the next paragraph is scoped to a release. Targeted
    `-race` run of `^(TestStoreReserve.*|TestKill.*|TestKilled.*)$` ok;
    farmgate runs/bfD2 lint PASS (0 issues).
  - Review fixes: the regression test's `killed()` check now also
    requires `Exited` false and `Exitcode` -1 (the reservation's reset
    value), which kills the mutant `&JobEndState{Exited: true, Exitcode:
    -1, Stderr: ...}` (`Expected: false Actual: true`); that mutant would
    have made `wr status` print an exit code for a command that never ran.
    Spec C3's kill-branch paragraph and the `buryKilledAbandoned` doc
    comment now say the path runs none of the job's on-failure or on-exit
    behaviours other than Remove (honoured by the bury), because no runner
    or workspace ever had the job, unlike develop's runner-side
    `buryKilledBeforeStart`. Regression test with `-race -count 3`: ok,
    no races; farmgate runs/bfD3 lint PASS (0 issues).
  - Reviewed (clean context, cycle 2): PASS. 11 of 11 mutants KILLED
    (M3 `Exited: true` now caught); farmgate `runs/rbfD` test, race,
    lint, vet PASS and `runs/rbfD2` lint, vet PASS after the test and
    doc edits.
- [x] The speed judge passes by omission: `regresses`
  (developers/speedjudge/judge.go:346-348) only judges `f.compared`
  figures, so a benchmark base ran and head did not (renamed, dropped,
  harness stopped reporting, `SPEED_BENCH` typo) gives no line, and
  empty benchstat CSVs give no output and no error; speed.sh (~414-420)
  then prints PASS.
  - Source: spec-aware PR review pass 1, developer tooling area.
  - Red: scratch tests TestRedHeadDroppedBenchmarkIsReported and
    TestRedNoFiguresIsNotAPass fail ("speed.sh would print PASS").
  - Red (regression tests, HEAD's judge with only the tests and stub
    `errNothingCompared`/`boltCountsWhy` declarations added):
    `go test -count 1 ./developers/speedjudge/` FAILs
    TestAFigureHeadDroppedIsMissing (`Expected: "MISSING Dropped-8
    sec/op: base reports it, head does not\n" Actual: ""`),
    TestNothingComparedIsAnError (nil error for empty, base-only,
    head-only and p-less CSVs), TestOneTreeBenchmarksInASharedTable
    (`Old-8` base-only gives no line), TestNoNoteForABenchmarkOneTreeLacks
    and TestRawRuleWithoutWindowFigures (head lacking the window figures
    gives no MISSING line).
  - Real gate checked first: rev15b's `make speed` run against
    d1a4b6d7's speed base (this branch's harness) has exactly 7 figures
    base reports and head does not, all bbolt counts: `bolt_pages/job` and
    `bolt_writes/job` of AddJobs, UpdateJobState and ArchiveJobs, and
    ArchiveJobs' `bolt_txns/job` (d1a4b6d7's db_bench_test.go; the log
    store has none). No whole benchmark is base-only. Head-only rows
    (RepGroupStatusDetails' two zone rows) stay no failure.
  - Regression tests: TestAFigureHeadDroppedIsMissing and
    TestNothingComparedIsAnError (developers/speedjudge/judge_test.go);
    TestOneTreeBenchmarksInASharedTable keeps its REGRESSION assertion and
    now also requires `MISSING Old-8 sec/op` and no line for the head-only
    `New-8`; TestNoNoteForABenchmarkOneTreeLacks gains a compared row
    (an input with nothing compared is now an error) and requires MISSING
    for the base-only case, nothing for head-only;
    TestRawRuleWithoutWindowFigures' head-without-window case requires
    MISSING for the window figures head lacks.
  - Approach: `missingFigures` (judge.go) prints `MISSING <bench> <unit>:
    base reports it, head does not` for each primary-CSV figure with a
    base and no head value, except a windowed benchmark's window units
    (the window-aware rule already fails a criterion head does not
    report, so no double line) and figures matching `retiredFigures`
    (limits.go), which print `NOTE ...; retired: <why>`. The one retired
    entry is jobqueue's AddJobs/UpdateJobState/ArchiveJobs
    `bolt_(pages|writes|txns)/job`, scoped by package, benchmark and unit.
    The tolerant CSV is not checked: base's raw `-tol/op` units are
    base-only there by construction. `run` returns `errNothingCompared`
    when the primary CSV has no figure with a p-value (empty, one tree
    only, or a `SPEED_BENCH` matching nothing), so speedjudge exits 1 and
    speed.sh dies with FAIL. speed.sh collects `^(REGRESSION|MISSING) `
    into its failures and keeps MISSING out of the notes block, whose
    heading now reads "notes, and the window-aware rule ...". DEVELOPERS.md
    (Performance gate) describes both directions: a baseline lacking a
    benchmark is not a failure; the tree under test lacking a baseline
    figure is, unless retired; a CSV comparing nothing is an error.
  - Files: developers/speedjudge/judge.go, limits.go, main.go,
    judge_test.go; developers/speed.sh; DEVELOPERS.md.
  - End to end: HEAD's and the new judge give byte-identical output on
    testdata 1g4-run3-scenarios, addmany-hold-5pc-longer and slower-op;
    on rev15b's real CSVs the new output adds only the 7 retired NOTE
    lines, and speed.sh's verdict block (extracted) still prints PASS;
    on one-tree-benchmarks it prints the MISSING line and FAIL (rc 1);
    an empty CSV gives `speedjudge: no figure is compared on both
    trees`, rc 1.
  - Mutants (scratch copy, `go test ./developers/speedjudge/`): 14
    KILLED, 1 SURVIVED. KILLED: compared figures flagged; window units not
    excluded; MISSING lines dropped; retired note printed as MISSING;
    retired note dropped; retired never matching; every missing figure
    retired; retired ignoring package; retired any benchmark; retired any
    `bolt_` unit; no nothing-compared check; both-trees instead of
    p-value; any figure; non-empty only. SURVIVED, equivalent: dropping
    `!f.hasBase` from the skip (a figure with neither tree's value is
    never produced from benchstat's CSV, and a head-only one is skipped
    by `f.hasHead` anyway).
  - Review fixes (cycle 1): TestAFigureHeadDroppedIsMissing now requires
    MISSING, not a retired NOTE, for jobqueue's base-only `BulkAddJobs-8
    bolt_txns/job`, `ArchiveJobsBatch-8 bolt_txns/job` and `ArchiveJobs-8
    bolt_txns/jobs`, and a new Convey requires no line for a both-tree row
    with an empty P column (`Both-8,5,1%,5,1%,~,`). Reviewer's surviving
    mutants now KILLED (scratch copy): M3 bench regex without `^`, M4
    without `(-[0-9]+)?$`, M5 unit regex without `$`, M9 skipping on
    `f.compared` instead of `f.hasHead`. `missingFigures`' comment and
    DEVELOPERS.md now say a window-judged benchmark's window figures are
    not checked for presence, its informational ones included (they never
    gate); DEVELOPERS.md's Performance gate paragraph is rewrapped.
    `go test -tags netgo ./developers/speedjudge/` ok; farmgate runs/bfE2
    lint PASS (0 issues).
  - Gates (items 1 to 3 together): `go test -tags netgo ./developers/...`
    with an empty HOME ok; soakgate run.sh PASS (38 cases); lint on
    developers/speedjudge 0 issues; farmgate runs/bfE test PASS (1364
    passed), lint PASS (0 issues), vet PASS (5 tag sets) and speed PASS
    against d1a4b6d7's speed base: no MISSING line, the 7 retired bbolt
    counts printed as NOTE, the 4 cold full-details rows ACCEPTED.
- [x] `soakgate.py --source wait` (developers/soak/soakgate.py ~205)
  cannot tell "no non-durable hand-outs" from "no reservation wait
  lines": a manager log with none still prints `inside=0 outside=0` and
  `abandoned ... ok`.
  - Source: spec-aware PR review pass 1, developer tooling area.
  - Red: soakgate case 34 with its two wait lines deleted gives output
    identical to the original, rc=0.
  - Red (regression case): `bash developers/soak/testdata/soakgate/run.sh`
    with case 37 added and soakgate.py unchanged: `FAIL 37-wait-no-lines`,
    got `inside=0 outside=0 ... outsidePct=0.0000` and `abandoned n=0
    stalls=1 NONE`, rc 0.
  - Consumers checked: no script parses soakgate's output; the soak
    README and spec F5's crash-soak criteria are read by a person
    (`nondurable source=wait inside=0 outside=0`, abandoned line ending
    `ok`), and the 1g3run3 analyse scripts redirect it to soakgate.txt and
    record `soakgate rc=$?` (using their own src-5404c706 copy, so this
    change does not reach them).
  - Approach: with `--source wait`, runs above 0 and no wait line in any
    manager segment, soakgate prints `inside=nan outside=nan` and
    `outsidePct=nan` (as for no runs: unmeasured, fails any bound), ends
    the abandoned line `NOWAIT` (ahead of NONE), prints the rest, then
    exits 1. Every printed criterion and the exit status fail. run.sh
    expects exit 1 for a case whose abandoned line ends NOWAIT.
  - Regression cases: 37-wait-no-lines (a pre-start wait line, an
    "add wait" and a D1 line, one stall, runs=10000: NOWAIT, nan, rc 1)
    and 38-wait-no-runs (no wait lines and runs=0: counts 0,
    `outsidePct=nan`, `ok`, rc 0; pins the runs-above-0 condition).
  - Files: developers/soak/soakgate.py (docstring too),
    developers/soak/testdata/soakgate/run.sh,
    developers/soak/testdata/soakgate/37-wait-no-lines/,
    developers/soak/testdata/soakgate/38-wait-no-runs/,
    developers/soak/README.md, .docs/customdb/spec.md (F4).
  - Mutants (scratch copy, run.sh): 9 KILLED, 0 SURVIVED (after case 38;
    before it, dropping `runs_total > 0` SURVIVED). KILLED: no runs>0
    condition; any source; segments instead of hand-outs; counts not nan;
    only outsidePct nan; NONE before NOWAIT; no NOWAIT; no exit 1; exit
    before printing the rest.
  - Gates (items 1 to 3 together): `go test -tags netgo ./developers/...`
    with an empty HOME ok; soakgate run.sh PASS (38 cases); lint on
    developers/speedjudge 0 issues; farmgate runs/bfE test PASS (1364
    passed), lint PASS (0 issues), vet PASS (5 tag sets) and speed PASS
    against d1a4b6d7's speed base: no MISSING line, the 7 retired bbolt
    counts printed as NOTE, the 4 cold full-details rows ACCEPTED.
- [x] developers/wrdev.sh:1139 says add-storm was "retired with bbolt",
  but `cmd_add_storm` exists and `make speed-full` runs it.
  - Source: spec-aware PR review pass 1, developer tooling area.
  - Approach: the comment now says the in-process gate (add-storm) has
    a real server, socket and clients but a mock scheduler, so it can
    neither watch the writer under real runner traffic nor kill the
    manager; "retired with bbolt" is gone and the tense is present.
    Comment only: no behaviour changed, so no test; `bash -n` passes.
  - Files: developers/wrdev.sh.
  - Gates (items 1 to 3 together): `go test -tags netgo ./developers/...`
    with an empty HOME ok; soakgate run.sh PASS (38 cases); lint on
    developers/speedjudge 0 issues; farmgate runs/bfE test PASS (1364
    passed), lint PASS (0 issues), vet PASS (5 tag sets) and speed PASS
    against d1a4b6d7's speed base: no MISSING line, the 7 retired bbolt
    counts printed as NOTE, the 4 cold full-details rows ACCEPTED.
  - Batch E reviewed (clean context, cycle 2): PASS. 19 of 20 valid
    mutants KILLED (N9 equivalent: moves NOTE lines between sections);
    `make speed-full` inputs from 2g.4/2g.8 judged with the new judge
    give no MISSING; farmgate `runs/rbfE` test, lint, vet and
    `runs/rbfE2` lint, vet PASS; `runs/bfE` speed PASS.
- [x] A guarded add's put-back (`addGuardPutBack` -> `putBack`,
  jobqueue/store_log.go ~3409-3432 and ~3211-3232) takes no claim and
  skips a key only if it is live or noted reviving. A plain re-add of the
  same key (`planAddJob`, ~3050-3071) claims it but does not note it
  reviving, so if the re-add has appended but not applied when the
  put-back decides, the put-back writes the archived spec with later seqs
  and wins, in memory and after reopen, and the add reports
  `wasPutBack` true. Spec "Write path" (Reviving): "An add's put-back
  skips a key that is live, as bbolt's second transaction sees the
  first's put-back live". Seen by the user as a `wr add` re-add (new
  priority, requirements, etc.) reverting to the archived spec after a
  restart.
  - Source: spec-aware PR review pass 2, area A1 (live log).
  - Red: `go test -tags netgo -count 3 -v -run
    '^TestPRR2GuardedPutBackOverInFlightReAdd$' ./jobqueue/` (scratch
    test p2-a1/zz_prr2_a1_test.go): 3 of 3 fail, `wasPutBack(d) = true`,
    priority `Expected: 9 Actual: 0`, before and after reopen.
  - Red (regression test, HEAD with only the test added): `CGO_ENABLED=1
    go test -tags netgo -count 3 ./jobqueue/ -run
    '^TestLogStoreGuardedPutBacks$'`: 3 of 3 FAIL at the new Convey, d's
    live priority `Expected: 9 Actual: 0` (with the asserts in the
    reverse order, `wasPutBack(d)` `Expected: false Actual: true`).
  - Regression test: TestLogStoreGuardedPutBacks
    (jobqueue/store_log_guard_test.go), Convey "once d is archived, a
    re-add of d with a new priority, appended but not applied when the add
    decides on d, is not overwritten by a put back of d, also after
    reopen". The ported red test without its sleep: the re-add is held at
    logAppendedHook, and released by the guarded add's first wait
    (logStoreWaitHook, which it reaches only once it has decided on d and
    deferred it) or, on HEAD, once the add returns without waiting. It
    asserts d live with priority 9 before and after reopen, and
    `wasPutBack(d)` false.
  - First fix, rejected in review (cycle 1 FAIL): planAddJob noted a
    re-added key (complete, not live) in `reviving`. That deadlocks: a
    re-add of [k, a] notes k part way through planning, then waits in
    awaitStateWrites(a); rerun marks of [a, k] (addRerunMarks, as the
    server makes them for several running dependents) note a in
    stateWrites, then wait in lockUnlessReviving for k. Reviewer's
    reproducer: rbfF/zz_rbff_deadlock_test.go
    TestRBFFReAddRerunMarksDeadlock.
  - Deadlock regression test: TestLogStoreReAddWithRerunMarks
    (jobqueue/store_log_add_test.go), the reviewer's reproducer bounded:
    an add of k and a held (a's job locked) once it has noted k
    (awaitNoted), then rerun marks of a and k, which must return within
    logSyncHoldWait; once a is unlocked the add must return too, with k
    live. Red with the first fix (mutant M7 below): 5 of 5 FAIL, the
    marks `Expected: nil Actual: 'still pending'`. The reviewer's own
    test (its poll widened to readding) passes with `-race -count 5`.
  - Approach: a separate note. planAddJob, under stateMu where it decides
    and takes its seqs, notes a key it re-adds that is not live but
    complete in a new `logStore.readding` map
    (`logClaim.noteReaddingLocked`, released with the claim's reviving
    keys). putBack treats a key in readding as one being revived: it
    returns the re-add's idle channel, so a guarded put-back defers it and
    decides again in putBackDeferred once the re-add has finished. Only
    put-backs consult readding; transitions and exits (lockUnlessReviving)
    still wait for `reviving` alone, so nothing that can hold a
    stateWrites note waits for a re-add. Completeness is checked only for
    an add that does not skip complete jobs (`!ignoreAdded`): one that
    does has skipped every complete key, and none can become complete
    while the add holds its claim, so the hot `wr add` path does no
    extra history lookup.
  - Why it restores bbolt parity: stateMu orders the re-add's decision
    and the guarded put-back's (putBack decides under stateMu too). If the
    re-add decides first, the put-back finds the key in readding, defers,
    then finds it live and skips it (bbolt: the guarded add's transaction
    after the re-add's sees it live). If the put-back decides first, the
    re-add takes later seqs and wins in either apply order (bbolt: the
    re-add overwrites the put-back). If the re-add fails, the put-back is
    still made, as with any failed reviving write. Deferring on another
    write's claim (the reviewer's first suggestion) was not taken: deciding
    it soundly needs claimMu under stateMu, against the claimMu-alone lock
    order. No lock order changed.
  - Wait audit (every wait made holding a note or claim):
    awaitStateWrites is called only by planAddJob, while an add plans its
    jobs, before it notes any key reviving (its claimed put-backs, in
    planDependents, and guarded put-backs, in appendGuardedAdd, come
    after; a re-plan releases its claim and notes first). A transition of
    several keys (addRerunMarks) may wait in lockUnlessReviving holding
    earlier keys' stateWrites notes, which only an add in that planning
    phase waits for, and such an add holds no reviving note, only
    readding ones, which transitions do not wait for. Reviving writers
    (modify, storeLiveForRerun) never wait for state records. Waits for
    readding: only putBack; the re-add holds the key's claim, so a claimed
    put-back cannot meet it, and a guarded add waits for it only in
    putBackDeferred, after its own block, holding no lock or note but its
    claim, and the re-add never waits for a claim while holding one.
    awaitAtRisk and unfinishedGuardAdd wait for archives and guarded adds
    already appended, which wait for neither. Comments updated: logStore
    stateMu (readding), logClaim's no-deadlock paragraph,
    lockUnlessReviving (the multi-key transition case), putBack, the
    revived field.
  - Spec: "Write path" Claims bullet says an add is ordered with a guarded
    add's put-backs by noting as re-added each key it re-adds that is
    complete and not live. The Reviving bullet says how a re-added key is
    noted and released, that a put-back treats it as being revived, that
    transitions and exits do not wait for it and why (the multi-key
    deadlock), and its no-deadlock paragraph now says an add waits for
    state records only while planning its jobs, before it notes any key
    reviving, and who waits for a re-added key. The two bullets were
    rewrapped.
  - Mutants (scratch copy, TestLogStoreGuardedPutBacks and
    TestLogStoreReAddWithRerunMarks, -count 5; pristine passes): 8
    KILLED, 1 SURVIVED. KILLED: never noting; `ignoreAdded` for
    `!ignoreAdded`; completeness inverted; completeness always false;
    noting only live keys; the first fix (noting in reviving: the marks
    still pending); putBack ignoring readding (priority 0). SURVIVED,
    equivalent: noting every non-live key regardless of history (extra
    allocation only: a key with no history is never put back, and
    nothing but a put-back reads readding).
  - Targeted `-race`: `-count 5` of the two regression tests and the
    reviewer's deadlock test; `-count 5` of all guard, put-back, reviving,
    add, re-add, rerun and change-queue log store tests; `-count 3` of
    add, rerun, dependent, modify and delete tests: ok, no races.
  - Files: jobqueue/store_log.go, jobqueue/store_log_claims.go,
    jobqueue/store_log_guard_test.go, jobqueue/store_log_add_test.go,
    .docs/customdb/spec.md.
  - Gates for the first fix (farmgate runs/bfF): all PASS; superseded.
  - Gates (farmgate runs/bfF2): test PASS (1365 passed), race PASS (1365
    passed), lint PASS (0 issues), vet PASS (5 tag sets) and speed PASS
    (no benchmark or scenario worse by more than 10% beyond its limit,
    every scenario met its thresholds).
  - Review cycle 2 follow-ups: the reviewer's mutant M3 (putBack skipping
    a key in readding instead of deferring it) survived and would lose
    the put-back when the re-add's write fails. Ported the reviewer's
    TestRBFF2ReAddFailsPutBackStillMade as a TestLogStoreGuardedPutBacks
    Convey ("once d is archived, a re-add of d that the add defers d for,
    and whose write then fails with EIO, does not stop the add putting d
    back, also after reopen"): the re-add of [d, x] is held on x's job
    lock once it has noted d, the guarded add defers d and waits, the
    re-add's sync fails with EIO; the add returns nil with
    `wasPutBack(d)` true and d live before and after reopen. The Given
    now installs the sync fail holds before the store opens. M3 KILLED 5
    of 5 (`wasPutBack(d)` `Expected: true Actual: false`).
    TestLogStoreReAddWithRerunMarks' doc now says the add is held on a's
    job lock, before it decides on a. `-race -count 5` of the three
    regression tests and the reviewer's deadlock test: ok. Farmgate
    runs/bfF3: lint PASS (0 issues), vet PASS (5 tag sets).
  - Review cycle 3 follow-ups (test boundedness): GoConvey runs Resets in
    registration order, and releasing a rerun guard takes guardMu, which a
    guarded add held in a hook holds; so the EIO Convey and
    startRevivingAdd now register the guard and its release after
    `Reset(letGoOn)`, and a failed So before the add is let go fails the
    test instead of hanging it to the 10m timeout. The "re-add of d with a
    new priority" Convey runs its guarded add on a goroutine, bounded by
    receiveStored. Mutants in a scratch copy, one `go test` run of
    TestLogStoreGuardedPutBacks and TestLogStoreReAddWithRerunMarks:
    never noting readding KILLED, package 20.8s (awaitNoted, priority
    0); readding never unnoted KILLED, package 20.8s ("the add never
    returned"). Unmutated: `-race -count 5` of those two tests plus
    TestLogStoreDeferredPutBackFailures and TestLogStoreRevivingPutBacks
    ok; `go vet -tags netgo ./jobqueue/` clean; golangci-lint 0 issues.
  - Review cycle 4: PASS. Only test files changed since cycle 3, whose
    farmgate test and race runs (1365 passed each) still cover the product
    code. Mutants (never noting readding, readding never unnoted, putBack
    skipping on readding, noting in reviving) all KILLED within 21s, none by
    timeout; pristine `-race -count 5` of the guard, re-add, reviving and
    deferred put-back tests ok; vet clean.

- [x] A spent wal file (one a later header skips, limit 0) whose header is
  whole-length but fails its CRC, followed by non-zero bytes, is truncated
  to empty by `settleWALEnd`'s `size > end` case instead of failing as
  `errStoreCorrupt`: `checkTornHeader` runs only for `limit < 0`. Spec
  "Recovery": "a damaged header with a non-zero byte after it ... is
  `errStoreCorrupt`".
  - Source: spec-aware PR review pass 2, area A2 (wal and recovery).
  - Red: scratch `TestPRRA2SpentDamagedHeader` (file 2 = header with
    `header[wal.LenFlagsLen] ^= 0x01` plus a state record frame; file 3 =
    `walHeaderFrame(1, size1)`; `openLogStore`): `open err=<nil>; file 2
    size now 0`, exit 1.
  - Red (in the suite): new TestLogStoreRecoveryFileRules Convey "a spent
    file 2 whose whole-length header fails its CRC, with records after it,
    skipped by file 3's header naming file 1, is corrupt, and file 2 is
    left as it was". `CGO_ENABLED=1 go test -tags netgo --count 1
    ./jobqueue/ -run 'TestLogStoreRecoveryFileRules$'`: exit 1, `Line
    1535` (corrupt's `ShouldWrap`): `you provided: '<nil>' and
    '*errors.errorString'`, so openLogStore succeeded. Its counterpart
    (same spent file, only zeros after the bad-CRC header: accepted, file
    2 truncated to empty) passed before the fix and still passes, as the
    spec's torn header allows.
  - Approach: replayAt already reads each file's header with walHeader,
    which says whether it is whole (whole-length with a valid CRC); it now
    passes that through replayFile to settleWALEnd. settleWALEnd runs
    checkTornHeader for any file without a whole header that
    walEndCorrupt has not already rejected, not only for limit -1: with
    limit > 0 such a file is already damage before its end, with limit -1
    it is a last file's torn header as before, and with limit 0 (spent) a
    non-zero byte after the header is now `errStoreCorrupt` before the
    `size > end` truncation. A spent file with a whole header is still
    truncated to empty. walValidEnd needs no change: it only skips later
    files whose header is not whole, and each such file is then settled
    by its own replayAt. settleWALEnd's, replayFile's, replayAt's and
    checkTornHeader's doc comments say so. No spec change: "Recovery"
    already makes a damaged header with a non-zero byte after it corrupt
    in any file.
  - Files: jobqueue/store_recover.go, jobqueue/store_log_test.go.
  - Mutants (scratch copy, TestLogStoreRecoveryFileRules unless noted;
    pristine ok): all 4 KILLED. `!whole` check limited to `limit < 0` (the
    old condition): KILLED, 1 failure, the new Convey. Never checking:
    KILLED (3 failures). Check inverted to `whole`: KILLED (TestLogStoreRecover*
    fail). replayAt passing whole as always true: KILLED (3 failures).
  - Targeted: `-race -count 3` of TestLogStoreRecover* (includes
    TestLogStoreRecoveryFileRules and every store_recover_test.go test),
    TestLogStoreTornTail, TestLogStoreWALFromCutMidFileThenMissing and
    TestLogStoreTornWALFromReopen: ok (59.4s). `go vet -tags` netgo;
    netgo,race; netgo,reliability; netgo,reliability_repro;
    netgo,reliability_repro,reliability `./...`: clean.
  - Gates (farmgate runs/a2fix): test PASS (1365 passed), race PASS (1365
    passed), lint PASS (0 issues).
  - Review: PASS. Every other spec recovery case behaves as before; the
    writer can leave a spent file only with a partial, whole or bad-CRC
    header followed by nothing or zeros, all still accepted. Reviewer
    mutants M1-M6 KILLED; a `checkTornHeader` guard off-by-N survived (no
    test pins a single non-zero byte after a bad header), routed below.

- [x] Test gap: no test pins `checkTornHeader`'s size guard; a bad-CRC
  header followed by exactly one non-zero byte and nothing else must be
  `errStoreCorrupt`, but mutants `size <= headerSize+1` and
  `size <= headerSize+wal.HeaderLen` survive every recovery test.
  - Source: review of the spent damaged-header fix (pass 2, area A2).
  - Approach: test only; the code is right. `checkTornHeader` already
    returns `errStoreCorrupt` for a bad-CRC header plus one non-zero byte
    (`size == headerSize+1` passes the guard). Two new
    TestLogStoreRecoveryFileRules Conveys write file 2 as the bad-CRC
    header plus a single `0x01` and nothing else: one as the last file,
    one spent (file 3's header names file 1). Both expect
    `errStoreCorrupt` and file 2's bytes unchanged.
  - Files: jobqueue/store_log_test.go.
  - Mutants (scratch copies from `git archive HEAD` plus the new test
    file, `-run 'TestLogStoreRecoveryFileRules$'`): pristine ok. Guard
    `size <= headerSize+1`: KILLED, 2 failures (line 1535, corrupt's
    `ShouldWrap`). Guard `size <= headerSize+wal.HeaderLen`: KILLED, 2
    failures (same line).
  - Targeted: `CGO_ENABLED=1 go test -tags netgo -race -count 3
    ./jobqueue/ -run '^TestLogStoreRecover'`: ok (58.7s). `go vet -tags
    netgo ./jobqueue/`: clean. `golangci-lint run ./jobqueue/`: 0
    issues. `cleanorder -min-diff`: no change.

- [x] `parseHistFacetEntry` (jobqueue/store_facets.go:187-188) narrows
  block, idx and class with `uint32(r.uvarint())`, the narrowing the
  checked item "Fold-frame parsing narrows two fields to 32 bits" fixed in
  the fold parsers: a CRC-valid facets frame with a field of 2^32 or more
  parses as a different (block, idx) or as class 0 with no error.
  - Source: spec-aware PR review pass 2, area A3 (segments).
  - Red: scratch `TestZZFacetEntryWideFields` (each field + 2^32, via
    `parseHistFacetCluster`): `field 0 of 2^32+v parsed as {block:1 idx:2
    class:0 ...}` for fields 0-2, FAIL.
  - Red command: `CGO_ENABLED=1 go test -tags netgo --count 1 ./jobqueue
    -run '^TestHistFacetFrameWideFields$'` FAILs on HEAD (0aaa200c): a
    frame whose block is 2^32 parses (`Expected: "field 0 of 4294967296:
    malformed history segment facets frame" Actual: "field 0 of
    4294967296: <nil>"`).
  - Approach: parseHistFacetEntry reads block, idx and class with
    `r.u32()`, as the fold parsers and footer do, which marks the reader
    bad above MaxUint32, so `r.end()` fails and the frame is
    `errHistFacetsMalformed`. Both `//nolint:gosec` comments are gone.
  - Regression test: TestHistFacetFrameWideFields
    (jobqueue/store_history_limit_test.go, beside the facets tests): a
    one-class, one-entry facets frame with 2^32, 2^32+1 and MaxUint64 in
    each of block, idx and class is refused as malformed; MaxUint32 in
    each still parses to that value.
  - Mutants (scratch copies from `git archive HEAD` plus the diff,
    covering test only): pristine ok; each of block, idx and class read
    back with `uint32(r.uvarint())`: all 3 KILLED (`field N of
    4294967296: <nil>` for N = 0, 1, 2).
  - Files: jobqueue/store_facets.go, jobqueue/store_history_limit_test.go.
  - Targeted: `CGO_ENABLED=1 go test -tags netgo -race -count 2
    ./jobqueue -run 'Facet|Segment|HistFold'`: ok (71.4s). `go vet
    ./...` with tags netgo; netgo,race; netgo,reliability;
    netgo,reliability_repro; netgo,reliability_repro,reliability: clean.
    `cleanorder -min-diff` on both files: applied.
  - Full gates (farmgate, runs/facetfix/summary.txt): test PASS (1366
    passed, 26 skipped, 37 packages, farm22-hgi01); race PASS (1366
    passed, 25 skipped, 37 packages, farm22-ibackup01); lint PASS (0
    issues).
  - Review: orchestrator read the diff; it mirrors the reviewed fold-frame
    fix, and the test pins both the refusal and the MaxUint32 boundary.

- [x] Comments and tooling name code deleted with bbolt: `eachLiveJobTx`,
  `scanReqGroupStat`, `prepareNewJobs`, `storeNewJobs`,
  `recommendedReqGroupMemory`, `archiveFoldStats`, `db.modifyLiveJobs`,
  and the deleted files `db_bench_test.go` and
  `reliable2_dbcompat_test.go`; developers/soak/stopwatch.sh's stop-phase
  regex lists only bbolt close functions, so it reports no log store close
  phase.
  - Source: spec-aware PR review pass 2, area A7 (convert and glue).
  - Red: `git grep -nwE "db_bench_test|reliable2_dbcompat_test|storeNewJobs|recommendedReqGroupMemory|archiveFoldStats|eachLiveJobTx|scanReqGroupStat|prepareNewJobs" -- ':!.docs'`
    lists 25 lines; none of those functions exist.
  - Approach: comments only, plus the stopwatch.sh regex; no code changed
    (`git diff -U0 -- '*.go'` has no non-comment line). Each stale name was
    replaced by the current code, found by grep: `eachSourceLiveJob`,
    `loadReqGroupRecs` (reqStatWindow's only caller), `logAdd.keep` (skips
    the empty dep group name), `storeNewJobsGuarded`,
    `recommendedReqForGroup`, `store_bench_test.go`, `logStore.dependentJobs`
    and `reqStatWindow`. store_stats.go now cites "the bbolt store's
    archive-fold stats" without the deleted name. server.go's port-rebind
    note cites `TestReliable4RecoveryDependencyState`: the dbcompat suite is
    one serving test now and every test gets its own ports, so the old
    "each test binds the previous one's ports" claim and the stale :551-554
    line reference were dropped. gen.go and store_convert_test.go say the
    fixture was first used by the bbolt store's test and is now converted by
    store_convert_test.go. `db.modifyLiveJobs` was NOT deleted (it is
    `logStore.modifyLiveJobs` on the store interface), so only its claim was
    corrected: it returns no jobsToQueue/jobsToUpdate.
  - Also fixed beyond the reviewer's list: depgranularity_memory_test.go:231
    (`prepareNewJobs`) and store_fold_test.go:1221 (`scanReqGroupStat`).
  - stopwatch.sh: the bbolt close names are replaced by the log store's
    close path, each checked by grep: `(*logStore).close`,
    `wal.(*Writer).Close`, `stopFolder`, `closeOpen`,
    `(*logStore).checkpoint` (a checkpoint close waits on), `finishBackups`,
    `backupTick`, `(*reqStatCache).close`, `closeFiles`,
    `(*storeLock).release`. `stopCheckpointer` is left out: it only closes a
    channel, and close's wait for the checkpointer shows as
    `(*logStore).close`. Non-store entries kept.
  - Files: developers/soak/stopwatch.sh, jobqueue/{behaviours_bench_test,
    bringback, depgranularity_memory_test, depgroups,
    kick_resume_bench_test, queues_avoid_scheduling_test, reqstat_samples,
    server, store_add, store_convert, store_convert_test, store_fold_test,
    store_stats}.go, jobqueue/testdata/dbcompat/gen.go.
  - Gates: red grep (plus `modifyLiveJobs`) now prints only live
    `modifyLiveJobs` code and comments, and testdata/README.md:10, which
    already names `reliable2_dbcompat_test.go` as historical ("first
    used by ... Since wr retired bbolt ... converts it instead"). `bash -n`
    on stopwatch.sh: OK; its regex, run on a synthetic goroutine dump,
    matched every new name and not `compress/gzip.(*Writer).Close` or
    `(*logStore).checkpointDue`. `go vet -tags netgo ./jobqueue/...`: OK.
    `go build ./...`: OK. gofmt: clean. `golangci-lint run ./jobqueue/...`
    (fresh cache, OS_* unset): 0 issues. Full make test not run
    (comments and shell script only). cleanorder not run: comment-only
    diff, and it could move code.
  - Review: orchestrator checked the Go diff is comment-only and the
    stopwatch regex names only existing close-path functions.

- [x] An abandoned reservation of a job marked `RerunAfterRun` (a new member
  joined a dep group it depends on while the reservation's sync was in
  flight) is released straight to ready by `releaseAbandonedItem`'s
  `q.ReleaseWith` (jobqueue/serverCLI.go ~1347), which never reads the mark,
  unlike `applyReleaseQueueChangeForRerun`: the job can run before its new
  dependency, then again after it. On develop the reservation was always
  handed out and the runner's release or archive applied the mark. Spec C3
  step 1 has the same gap.
  - Source: spec-aware PR review pass 2, area A8 (server and client).
  - Red: scratch `TestP2A8AbandonedReservationOfRunningDependent`
    (dependent on p2a8dg, reservation sync fails, `beforeJobChangeHook`
    adds a second p2a8dg member before the abandon): `dependent item state
    ready, RerunAfterRun true, unresolved deps []`, `Expected:
    queue.ItemState("dependent") Actual: queue.ItemState("ready")`, FAIL.
  - Red (regression test, HEAD copy with only the test added):
    `CGO_ENABLED=1 go test -tags netgo --count 1 ./jobqueue -run
    '^TestStoreReserveAbandonedRerunDependent$'`: FAIL in both release
    Conveys, `Expected: queue.ItemState("dependent") Actual:
    queue.ItemState("ready")` (reserveTestWaitingOn's item state check).
  - Approach: `releaseAbandonedItem` takes the job's `RerunAfterRun` mark
    in the lock hold that reads `killCalled` and sets `abandoned`, unless
    the job is killed (a killed job keeps its mark for
    `buryKilledAbandoned`'s `releaseRun`, which applies it). The new
    `requeueAbandonedItem` then mirrors `applyReleaseQueueChangeForRerun`:
    a marked job's `rerunDependencies` are worked out and, if any,
    `q.RequeueWith` moves the item to the dependent sub-queue; otherwise
    `SetDelay(0)` and `q.ReleaseWith` to ready, as before. Both use the same
    callback (new `unreserveCallback`): limit groups given back,
    `runnerHolds.forget`, `queueJobChange(unreserveChange(prev))`. A job
    requeued to dependent also has its scheduler group count decremented
    (taken in the callback), as a release's is, since it wants no runner
    until it is ready (found by a test check: without it the count stays 1).
    After the move, a mark that arrived after it was taken, or one the
    move could not apply, is applied with `applyRerunDependencies`, as the
    release path does. Taking the mark before `abandonDecidedHook` puts
    that hook in the late-mark window, so the late check is testable.
  - Stored state: `queueJobChange` takes the record's run state in the
    callback, after the mark was cleared, so the record says ready and
    unmarked; recovery gives a not-running job its dependencies from its
    spec (so it is recovered dependent, checked by the test's restart) and
    clears any stale mark. A crash before that record recovers the job
    reserved with an unresolved dep group dependency, which
    `recoverRunningDependent` marks again.
  - Regression test: TestStoreReserveAbandonedRerunDependent
    (jobqueue/store_reserve_test.go, after TestStoreReserveKillDuringAbandon).
    A job in limit group g:1 depends on dep group dg, whose only member
    is complete. (1) The new member is added as the abandon begins
    (`beforeJobChangeHook`): the job's item is dependent with unresolved
    deps, `wr status` state dependent, unmarked, limit capacity given
    back, no runner hold, feed running to dependent, its scheduler group
    count reaches 0, a reserve gets nothing; after a restart it is still
    dependent; then the member runs to completion, the job is reserved and
    completes with Attempts 1, and a further reserve gets nothing. (2) The
    member is added after the decision (`abandonDecidedHook`, the late
    mark): same checks, the feed seeing ready to dependent. (3) A kill and
    the add as the abandon begins: buried as killed, and a kick makes it
    dependent on the member, then it runs after it.
  - Mutants (scratch copy from `git archive HEAD` plus the diff, `-run
    '^(TestStoreReserveAbandonedRerunDependent|TestStoreReserveKillDuringAbandon)$'`):
    pristine ok. KILLED: always plain `ReleaseWith` (ready); HEAD's code
    (no take, no late check); no late check; late check only on error
    (both ready in Convey 2); no group count decrement (count stays 1);
    `RequeueWith` with no callback and no limit give-back (capacity 0);
    no runner hold forget (hold kept); no `unreserveChange` write (after
    restart the item is `run`); taking the mark after the hook (feed has
    no ready to dependent); taking the mark even when killed (kicked job
    ready, Convey 3). SURVIVED, equivalent: reading the mark without
    clearing it (the late check then takes it and applies the same deps to
    the item already dependent: redundant work only).
  - Files: jobqueue/serverCLI.go (releaseAbandonedItem,
    requeueAbandonedItem, unreserveCallback), jobqueue/server.go
    (abandonDecidedHook doc), jobqueue/store_reserve_test.go,
    .docs/customdb/spec.md (C3 step 1, step 5's feed counts, the kill
    paragraph's lock hold and the scheduler group count paragraph).
  - Hot path: the common unmarked abandon adds one bool read and write in
    an existing lock hold and one uncontended `takeRerunAfterRun` lock
    after the release; the abandon path runs only when a reservation is not
    durable in time, and the successful hand-out path is unchanged, so no
    benchmark was run.
  - Targeted: `CGO_ENABLED=1 go test -tags netgo -race -count 3
    ./jobqueue -run '^(TestStoreReserve.*|TestKill.*|TestKilled.*|.*Rerun.*|TestRunningDependent.*|.*Abandon.*)$'
    -skip 'TestJobqueueRunnerKillRequests|TestCgroupOOM'`: ok (200.7s).
    A first run found a race in the new test only (`ShouldNotBeNil` on a
    queued *Job formats it unlocked); that assertion was dropped
    (`m.queued` already checks the item), then `-race -count 5` of the
    test was clean. `go vet ./...` with tags netgo; netgo,race;
    netgo,reliability; netgo,reliability_repro;
    netgo,reliability_repro,reliability: clean. `golangci-lint run
    ./jobqueue/`: 0 issues. `cleanorder -min-diff` on the edited files:
    no change.
  - Full gates (farmgate, runs/abfix/summary.txt): test PASS (1367
    passed, 26 skipped, 37 packages, farm22-hgi01); race PASS (1367
    passed, 25 skipped, farm22-ibackup01); lint PASS (0 issues); vet PASS
    (5 tag sets).
  - Review fixes (test gaps; product code judged correct): mutants `dbl`
    (`decrementGroupCount(ctx, sgroup, 2)`, hidden by the count's clamp at
    0 with the job alone in its group) and `earlylate` (the late
    `takeRerunAfterRun` moved before `requeueAbandonedItem`, not told apart
    by a mark made in `abandonDecidedHook`) survived. Changes: the test's
    limit group is now g:2; new Convey "another job in its scheduler group
    is ready": `beforeJobChangeHook` adds the member and a second ready job
    in the group and waits for the group's count to reach 2, then after
    the abandon the count settles at exactly 1, stays 1 while the other
    job is reserved, and reaches 0 once it completes. New test seam
    `abandonRequeueHook` (jobqueue/server.go, nil in production), called
    in `requeueAbandonedItem` just before the queue move; new Convey adds
    the member there and asserts the job still ends dependent and runs
    after the member. Kills after the release decision are now checked for
    a marked job (Convey 1, mark made as the abandon begins) and an
    unmarked one (Convey 2): both refused. `requeueAbandonedItem`'s
    declarations were reshuffled to stay within funlen.
  - Review-fix mutants (scratch copy from `git archive HEAD` plus the
    diff, same -run): pristine ok; `dbl` KILLED (count never reaches 1,
    `Expected: true Actual: false`); `earlylate` KILLED (new Convey,
    `Expected: queue.ItemState("dependent") Actual:
    queue.ItemState("ready")`); `abflag` (`abandoned` not set for a job
    marked at the decision) KILLED (Convey 1's kill reported, `Expected:
    false Actual: true`).
  - Review-fix gates: `-race -count 3` of the new test and
    TestStoreReserveKillDuringAbandon: ok. `go vet ./...` (5 tag sets):
    clean. `golangci-lint run ./jobqueue/`: 0 issues. cleanorder: no
    change.
  - Review-fix full gates (farmgate, runs/abfix2/summary.txt, as the seam
    is product code): test PASS (1367 passed, 26 skipped, 37 packages,
    farm22-hgi01); race PASS (1367 passed, 25 skipped, farm22-ibackup01).
  - Review cycle 2 fix (test only): mutant `own-requeueerrswallow`
    (`requeueAbandonedItem` returns nil when `RequeueWith` fails) survived,
    as no test reached the `rerun && err != nil` fallback. New Convey: the
    member is added as the abandon begins (so the job is marked), and
    `abandonRequeueHook` releases the item out of the run sub-queue, as a
    TTR expiry would; the job still ends dependent on the member and runs
    once after it. Mutant (scratch copy from `git archive HEAD` plus the
    diff): pristine ok; swallow KILLED (`Expected:
    queue.ItemState("dependent") Actual: queue.ItemState("delay")`).
    `-race -count 3` of the new test and TestStoreReserveKillDuringAbandon:
    ok. `go vet ./...` (5 tag sets): clean. `golangci-lint run
    ./jobqueue/`: 0 issues. cleanorder: no change. No farmgate (test-only
    change).
  - Follow-up (incidental, predates this fix, not fixed here): mutant
    `own-readydec`, a scheduler group count decrement after `ReleaseWith`
    on the unmarked path to ready, survives every reserve and abandon test.
    Spec C3 says that path does not decrement (the item still wants a
    runner), but no test pins it.
  - Review: cycle 1 FAIL (dbl, earlylate mutants survived), cycle 2 FAIL
    (requeue-error swallow survived); cycle 3 test-only addition of the
    reviewer's probe checked by the orchestrator, mutant KILLED. Product
    code judged correct, deadlock-free and matching release's group count
    by both reviewers.

- [x] `wrdev.sh add-storm-lsf`'s `WRDEV_ASL_BOLTBUCKETS` offline
  cross-check (wrdev.sh ~1188, ~1259-1268, help ~5107; passed through by
  sweep.sh's `SWEEP_BOLTBUCKETS`, lines 25 and 36) can never read the log
  store directory `add-storm-fixture` now writes, so it always reports that
  it says nothing.
  - Source: spec-aware PR review pass 2, area A9.
  - Red: boltbuckets on a store directory: `rc=1 out=open: invalid
    database`, `bblive=''`.
  - Fix (tooling only): the knob is removed, not replaced.
    `developers/soak/dbstart` reads the store, but prints only psimjob.sh
    and relbury.sh jobs, and no other `jobqueue.ReadStore` tool counts live
    jobs, so no cheap offline count exists; layers 1-4 (manifest stamp, the
    0 limit, the post-start count and command audit) still guard the
    fixture. `developers/wrdev.sh`: the layer 1 comment's boltbuckets
    sentences, the `bb`/`bblive` cross-check block after the manifest
    check, and the help line. `developers/soak/sweep.sh`: the
    `SWEEP_BOLTBUCKETS` header line, `BB=`, and `$BB` in the add-storm-lsf
    and add-storm-lsf-fix120k MODES entries. A grep of `developers/` and
    `DEVELOPERS.md` for boltbuckets finds nothing else.
  - Gates: `bash -n` on both scripts: ok. `developers/soak/testdata/soakgate/run.sh`:
    PASS (38 cases).
- [x] `developers/soak/sweep.sh` says it runs every `wrdev.sh` mode, but its
  `MODES` lacks add-storm, archive-rate, archive-ceiling and
  archive-capacity (incidentals.md, "from 2g.6, 2026-12-02", owner the PR
  review stage).
  - Source: spec-aware PR review pass 2, area A9.
  - Red: `grep -cE '"(add-storm|archive-rate|archive-ceiling|archive-capacity)\|' developers/soak/sweep.sh` prints 0.
  - Fix (tooling only): four MODES entries after web-burst, where 2e.1
    removed the bbolt ones (`git log -S'"archive-rate|'`, be5dba3b):
    add-storm `$B/prod.db` with `WRDEV_AS_WORK=$SW/root`; archive-rate
    `$B/pristine10` (it has no work knob and copies into
    `$WRDEV_ROOT/archrate_work_db`, which the sweep sets to `$SW/root`);
    archive-ceiling and archive-capacity `$B/pristine6` with
    `WRDEV_AC_WORK=$SW/root` (archive-capacity runs archive-ceiling's
    function, so it reads the same knob). Fixtures match each function's
    "eg." and 2g.8's runs. Budgets 20/15/20/15 min against 2g.6's measured
    366s/248s/408s/167s on local `/tmp` (results/phase2-gate-2g6/speed),
    about 3x for the NFS copy of a 3-5GB fixture and a first `go test`
    build. With these, every `wrdev.sh` dispatch mode but help and the
    helpers job-token and reap-runners is in MODES. Ticked the matching
    incidentals.md item ("from 2g.6, 2026-12-02") with a note naming this
    item.
  - Gates: the red grep now prints 4. `bash -n` on sweep.sh: ok. soakgate
    `run.sh`: PASS (38 cases). No sweep was run.
- [x] `internal/db_upgrade_status.go:39-43` says the dep-group index, job
  lookup and commit states are phases the manager runs on an older wr's
  database; nothing writes them now (bbolt's index rebuilds went with it),
  they are kept only so a sidecar an older wr left still reads as an
  upgrade.
  - Source: spec-aware PR review pass 2, area A9.
  - Fix (comment only): the comment now says the three states are written
    only by an older wr's start, this wr never writes them, and they are
    kept so `wr manager status` still classifies a sidecar an older wr
    left as an upgrade. A grep confirms no non-test code sets them; only
    `IsDBUpgradeState` reads them.
  - Gates: `go vet -tags netgo ./jobqueue/ ./internal/ ./developers/...
    ./cmd/`: clean. `golangci-lint run ./jobqueue/ ./internal/`: 0 issues.
    cleanorder: no change.
- [x] Test gap: no test pins that an abandoned reservation released to
  ready (unmarked) does not decrement the scheduler group count (spec C3);
  the mutant adding `s.decrementGroupCount(ctx, sgroup)` after
  `ReleaseWith` in `requeueAbandonedItem` survives every reserve and
  abandon test.
  - Source: review cycle 2 of the abandoned-reservation run-again fix.
  - Spec and code agree: C3 says the release to ready does not decrement
    (the item still wants a runner), and `requeueAbandonedItem` decrements
    only after `RequeueWith` to dependent.
  - Fix (test only, jobqueue/store_reserve_test.go): the check went into
    TestStoreReserveKillDuringAbandon's second Convey (kill refused once
    the release is decided), the unmarked release to ready, whose Given
    already has a second job of the same scheduler group running, so the
    count is 2 (limit g:2). The Convey first polls for a count of 2, then
    reads the count in `reservationAbandonedHook`, called synchronously
    once `releaseAbandonedItem` returns: the ready-added recount counts
    afresh, so a decrement read after it would be hidden. It asserts
    exactly 2 there, then waits for `ReadyAddedCallbackRunning()` to be
    false and asserts exactly 2 again. The Convey title and the test's
    doc comment say so. A new `reserveTestManager.scheduled(group)`
    replaces TestStoreReserveAbandonedRerunDependent's inline count
    closure, which now calls it.
  - Mutant (scratch copy from `git archive HEAD` plus `git diff`, under
    the scratchpad's a9fix/): `s.decrementGroupCount(ctx, sgroup)` after
    `ReleaseWith` in `requeueAbandonedItem`. KILLED 6 of 6 runs at the
    new `So(afterAbandon, ShouldEqual, limit)` (`Expected: 2 Actual: 1`).
    Pristine: pass.
  - Gates: `-race -count 3` (CGO_ENABLED=1) of `TestStoreReserve*`,
    TestStoreFoldSkipsAbandonedBatch and TestLogStoreRecoverAbandonedTail:
    ok (73s). `go vet -tags netgo ./jobqueue/ ./internal/ ./developers/...
    ./cmd/`: clean. `golangci-lint run ./jobqueue/ ./internal/`: 0 issues.
    cleanorder: no change. No make test: product code changes in this
    batch are comment-only.
  - Review (all four): orchestrator checked the diffs: tooling/comment
    changes, MODES entries use each mode's real fixture and work-dir
    vars, and the test kills the decrement mutant 6/6.

- [x] `logClaim.unnoteReviving` (jobqueue/store_log_claims.go ~116-127)
  also unnotes `readding` keys since the re-add fix, but its name and doc
  say only reviving.
  - Source: spec-aware PR review pass 3, area A1 (smell).
  - Fix (rename only): `unnoteReviving` is now `unnoteRevived`, matching
    the `revived` field it walks. All 7 references renamed: its definition
    and `release` call, the doc comments of `noteReviving` and
    `noteReaddingLocked` (store_log_claims.go), `appendGuardedAdd`'s
    `s.write(f, claim.unnoteRevived)` and `putBack`'s doc comment
    (store_log.go). Its doc comment now says it unnotes the keys noted in
    reviving or readding. The spec's "Write path" text and other docs never
    named the method, so they needed no change.
  - Gates: shared with the store_log.go split below.
- [x] jobqueue/store_log.go (3539 lines) mixes the change queue, recovery,
  batched job reads and every write kind, against go-conventions' one
  responsibility per file.
  - Source: spec-aware PR review pass 3, area A1 (smell).
  - Fix (pure moves, no code changes): whole top-level declarations, with
    their doc comments, moved out of store_log.go (3539 to 2830 lines) by a
    script, then goimports and `cleanorder -min-diff` on each file.
    - New jobqueue/store_log_changes.go (342 lines), the change queue:
      `logQueuedChange`, `appendChange`, `queueJobChange`,
      `queueRevivingChange`, `changePanicked`, `logChangeQueue` and its
      methods, `drainChanges`, `appendQueuedChanges`,
      `failQueuedChanges`.
    - New jobqueue/store_log_read.go (223 lines), batched reads of live
      jobs: `readBufsMax`, `jobRecordTypes`, `jobRecord`, `liveJobsOf`,
      `liveRefsOf`, `readJobBodies`, `frameRun`, `readFrameJobBodies`,
      `takeJobBodies`, `takeReadBufs`, `putReadBufs`.
    - Recovery joined the existing jobqueue/store_recover.go (714 to 925
      lines), already the replay half of spec "Recovery", rather than a
      second recovery file: `recoverLogStore`, `recover`, `startRecovery`,
      `loadHistory`, `loadCheckpointAfter`, `replayFromCheckpoint`,
      `rewindFoldedTo`, `deleteRedundantAtOpen`, `recoverIncompleteJobs`.
      Its file comment now covers loading history and the checkpoint, not
      only replay.
    - Kept in store_log.go: the test-seam `var` block (splitting it would
      add lines), `takeStateLocked` (transitions use it too), `keyedBody`
      (history reads use it), and the open/start funcs.
    - Both new files have the copyright header and a one-paragraph file
      comment. The spec's file list (amended 2026-12-04) and DEVELOPERS.md's
      code map name the new files.
  - Pure-move proof (a throwaway Python script): the multiset of
    non-blank lines after each file's import block, old store_log.go plus
    store_recover.go against the four new files, matches exactly (3308
    lines each side, nothing only in either). `git diff --stat -M`:
    store_log.go -713, store_recover.go +218, two new files.
  - Gates: `go build ./...` ok; `go vet ./...` clean with tags netgo,
    netgo,race, netgo,reliability, netgo,reliability_repro and
    netgo,reliability_repro,reliability. farmgate (runs/split/summary.txt):
    test PASS (1367 passed, 26 skipped, 37 packages), race PASS (1367
    passed, 25 skipped), lint PASS (0 issues).
  - Review (both): orchestrator checked the rename and the scripted
    pure-move proof (3308 lines each side); farmgate test/race/lint PASS.

- [x] With no checkpoint, recovery never checks that the log starts at wal
  file 1 (`walFilesFrom` checks the first file only when `from != 0`), so
  a store whose wal file 1 or whose only checkpoint is lost opens without
  error and silently drops live jobs. Spec "Recovery" step 4: a missing
  file number or no valid checkpoint is `errStoreCorrupt`. The checkpoint
  merge (`newCheckpointMerge`, `m.prev == 0`) has the same blind spot and
  can publish an incomplete checkpoint.
  - Source: spec-aware PR review pass 3, area A2.
  - Red: scratch `TestPRRA2NoCheckpointFirstWALMissing` (add a, rotate,
    add b, close, remove wal file 1): `open succeeded with wal file 1
    missing and no checkpoint: a live=false b live=true`, FAIL; and
    `TestPRRA2CheckpointFileMissing` (add a, checkpoint, add b, close,
    remove every .ckpt): `open succeeded with its only checkpoint missing:
    a live=false b live=true`, FAIL.
  - Red (committed regression test, against HEAD 1fde4e17 code):
    `CGO_ENABLED=1 go test -tags netgo --count 1 ./jobqueue/ -run
    'TestLogStoreRecoveryLogStart$'`: FAIL. Both reviewer scenarios fail
    at the `corrupt()` assertion (`The first and last arguments to this
    assertion must both be error values (you provided: '<nil>' ...)`: the
    open succeeded). The merge scenario fails with `Expected
    error("in-memory Refs below the cut have no copy in the checkpoint:
    2") to wrap error("store is corrupt")`. By then the incomplete
    checkpoint was already renamed into place.
  - Analysis of what the store can leave on disk with no checkpoint:
    - (a) Torn file 1: `replay` returns the torn file's own number as the
      next file, so the writer makes file 1 again. It never starts at 2,
      and `[2]` or `[2,3]` with no checkpoint cannot arise. With no files,
      `replay` returns 1.
    - (b) Spent numbers: a failed open with no file left unspends its
      number (`unspend`), so numbers never skip. A spent file is left on
      disk and the next header skips it. File 1 is never spent with a
      file 2 after it. It is created in `NewWriter`, whose failure fails
      the open, and the next recovery removes it as torn or keeps its
      whole header.
    - (c) Conversion writes a checkpoint with `walFrom = convertWalFrom
      = 1`. The self-contained tar always has a checkpoint (`backup`
      makes one first). An incremental backup gets `VERSION` without a
      checkpoint only while the store has none. The store's wal then
      starts at 1, and step 5 deletes parts only below a shipped
      checkpoint's `walFrom`. Compact makes a checkpoint.
    - (d) backup-cuts: a cut at 0 of a torn file 1 only notes the removal
      for the backup. The local file is then reused as in (a). The
      `walFromAbsent` exception needs a checkpoint (`from != 0`).
    - Only a checkpoint deletes wal files, so with no checkpoint the log
      always starts at file 1. The header is not a sound test. After a
      checkpoint's `walFrom` file is removed as torn and made again, the
      writer finds no file below it (they were deleted) and names prev 0,
      prevEnd 0. Losing that checkpoint would then pass a header-based
      check. So the rule is number-based, as the reviewer suggested.
  - Fix: `walFilesFrom` (jobqueue/store_recover.go) with `from == 0` and
    any file now requires the first to be file 1 (new `checkLogStart`),
    else `errStoreCorrupt` ("wal file 00000001 is missing, and no
    checkpoint holds the files before N"). `newCheckpointMerge`
    (jobqueue/store_checkpoint.go) requires its first file to be
    `max(m.prev, 1)`. With no previous checkpoint, the cut is at least 2
    (the sealed file + 1), so file 1 must be there. Its doc comments say
    "else file 1". Spec "Recovery" step 4 now states the rule
    (amended 2026-12-04).
  - Tests: new `TestLogStoreRecoveryLogStart` (jobqueue/store_log_test.go,
    after TestLogStoreRecoveryFileRules) covers:
    - both reviewer scenarios;
    - the lost checkpoint whose first wal file's header names no earlier
      file;
    - a checkpoint made after wal file 1 is lost at runtime: it fails
      `errStoreCorrupt`, leaves no `.ckpt` and keeps `checkpointFrom` 0;
    - the legitimate state (a)+(d): a torn file 1 is removed and noted
      (`backup-cuts` = `00000001 0`), the writer makes file 1 again, and
      after rotate and close the files are `[1, 2]`, which reopen with 2
      live and no checkpoint.
    - (b) is covered by the existing no-checkpoint spent-file Conveys of
      TestLogStoreRecoveryFileRules. (c) is covered by the convert and
      restore tests, and by TestLogStoreIncrementalBackup's "has made no
      checkpoint" restore. All of these pass in the gates below.
    - TestLogStoreHistoryFolded's first Convey (store_history_fold_test.go)
      deleted wal files with no checkpoint. It now makes a checkpoint,
      asserts the first wal file left is its cut (> 1), and keeps its
      checks: the folded completion survives, and a later one outranks
      it.
  - Mutation test (scratch copies under scratchpad/nockpt/mut, all
    killed by TestLogStoreRecoveryLogStart): `checkLogStart` always nil
    (2 failures); a header-based check (reject only when the first
    file's header names a predecessor), killed by the header Convey; the
    merge check reverted to `m.prev != 0` only, killed by the merge
    Convey.
  - Gates: `-race -count 3` (CGO_ENABLED=1) of `-run
    'TestLogStoreRecover|TestLogStoreRecovery|Checkpoint|Convert|Restore|Backup|TestLogStoreHistoryFolded$'`
    (114 tests): ok (1114s), 0 FAIL. `go vet ./...` is clean with tags
    netgo, netgo,race, netgo,reliability, netgo,reliability_repro and
    netgo,reliability_repro,reliability. cleanorder: no change. farmgate
    (runs/nockpt/summary.txt): test PASS (1368 passed, 26 skipped, 37
    packages), race PASS (1368 passed, 25 skipped), lint PASS (0 issues).
  - Review: PASS. Reviewer verified from code that no legitimate state
    (torn file 1, spent numbers, conversion, restores, compact, crash
    orderings around the first checkpoint) is rejected; 6 own mutants
    KILLED. Spec wrap nit fixed by the orchestrator.

- [x] `parseHistFoldFrame` narrows the fold frame's raw byte count with
  `int64(r.uvarint())` (jobqueue/store_seal.go:292): a CRC-valid frame with
  raw ≥ 2^63 parses as whole with a negative raw, so the open segment then
  seals only by age, never by size. The only unchecked decode narrowing
  left (grep of non-test code).
  - Source: spec-aware PR review pass 3, area A3 (smell).
  - Red: scratch `TestZZFoldFrameRawWide` (empty delta, raw uvarint
    replaced by MaxUint64): `ok=true raw=-1`, FAIL.
  - Red (committed test): `TestHistFoldFrameWideFields` gains two Conveys
    that widen the frame's raw uvarint (byte 4) in place. On HEAD,
    `CGO_ENABLED=1 go test -tags netgo --count 1 ./jobqueue -run
    'TestHistFoldFrameWideFields$'` failed at the 2^63 case with
    `Expected: false Actual: true` (the frame parsed as whole).
  - Approach: new `flatReader.size()` beside `u32` in
    jobqueue/store_flat.go reads a uvarint byte count and marks the reader
    bad above math.MaxInt64, so `r.end()` refuses the frame.
    `parseHistFoldFrame` reads raw with it; the `//nolint:gosec` is gone.
    It is used only there, so no farmgate.
  - Tests: raw 2^63 and MaxUint64 are refused; raw math.MaxInt64 parses
    with `mark.raw == math.MaxInt64`. Mutants in a scratch copy: bound
    removed (`false && v > math.MaxInt64`) fails the 2^63 case; off by
    one (`v >= math.MaxInt64`) fails the MaxInt64 case. Both KILLED.
  - Files: jobqueue/store_flat.go, jobqueue/store_seal.go,
    jobqueue/store_segment_test.go.
  - Gates: `-race -count 2` (CGO_ENABLED=1) of `-run
    '(?i)segment|seal|fold'` (105 tests): ok (79s), 0 FAIL. `go vet
    ./...` is clean with tags netgo, netgo,race, netgo,reliability,
    netgo,reliability_repro and netgo,reliability_repro,reliability.
    golangci-lint ./jobqueue/: 0 issues. cleanorder: no change. go.sum
    unchanged.
  - Review: orchestrator read the diff (bounded flatReader.size, used
    once); boundary tests kill the no-bound and off-by-one mutants.

- [x] A non-store directory at `dbFile` (no VERSION, holding any file) is
  treated as a corrupt store by `createStoreDir` (jobqueue/store_open.go
  ~1236-1250): with a backup reachable, restore sets it aside and
  `os.RemoveAll`s it, deleting unrelated data (and the backup, if it lives
  inside). The E3 dev wipe `RemoveAll`s it too. Develop failed with
  `ErrDBUnreadable` (EISDIR) and left it untouched.
  - Source: spec-aware PR review pass 3, area A6.
  - Red: scratch `TestP3A6UnrelatedDirAtDBFile` (dbFile replaced by a
    directory holding precious.txt, backup present, `openStore`):
    `recreated corrupt (?) db file ... has no VERSION`, then `stat
    .../queue.db/precious.txt: no such file or directory`, FAIL; and
    `TestP3A6UnrelatedDirAtDBFileDevWipe` the same.
  - Red (committed tests, before the fix): `CGO_ENABLED=1 go test -tags
    netgo --count 1 ./jobqueue -run
    'TestStoreOpenLeavesForeignDirectory$|TestStoreDevWipe$'` (the first
    since renamed TestStoreOpenDirectoryWithoutVersion): FAIL. All 5
    foreign-directory Conveys opened a store (`Expected: nil Actual:
    '&{.../queue.db ...}'`): it restored over the directory. The wipe
    Conveys failed too: the backup dir's `sub/precious.txt` was removed
    ("no such file or directory"), the S3 prefix's foreign objects were
    deleted (`Expected: [".../a/b/precious.txt", ".../notes"] Actual:
    nil`), and a wiping open of a foreign `dbFile` dir succeeded
    (`Expected: nil`).
  - Approach, round 1 (superseded in part by round 2 below):
    (jobqueue/store_open.go) `storeDirContentOf` sorts a directory's entry
    names, by base name, into fresh, store or foreign.
    A name is a store file (`isStoreFileName`, a list taken from the code)
    if it is `VERSION`, `IDENTITY`, `backup-cuts`, `SOURCE`,
    `history.bolt`, a wal file or part (`parseBackupPart`), a `.ckpt`
    (`checkpointNumber`) or a sealed `.hist` (`histSegmentNumber`). A file
    the store was writing (`isStoreTmpName`) is a store file name plus
    `.tmp`, or one of the staging names `backup-upload.tmp`,
    `backup-pre.tmp`, `backup.tmp` and `backup-identity.tmp`. Any store
    file makes the directory a store; failing that, any other name makes
    it foreign; only tmp names, or none, make it fresh. `createStoreDir`
    returns `errStoreCorrupt` only for a store, still creates a store in
    a fresh directory, and for a foreign one returns `notStoreDirError`,
    which wraps `errNotStoreOrFile` and not `errStoreCorrupt`: "the db
    file is neither a store directory nor a regular file: <dir> is a
    directory holding <name>, which no wr store writes, and no store's
    files; it has been left untouched, so move it aside or configure
    another managerdbfile, and start wr again". Develop's `ErrDBUnreadable`
    wording ("left untouched ... start wr again") is followed, but the
    error does not wrap it, matching the existing `errNotStoreOrFile`
    case. Nothing outside tests checks `ErrDBUnreadable`.
    The E3 wipe calls `refuseNotStoreDir(dbFile)` before `removeOwned`, so
    a foreign `dbFile` fails the open ("wipe development db ...: ... left
    untouched"). `wipeDevBackup` calls `refuseNotStoreBackup`, which
    lists a directory or S3 prefix backup (`form` == `backupStore`) and
    returns `errNotABackup` "... left untouched" for a foreign one. Item 2
    then makes that a warning.
  - Other removal sites checked: `replaceWithRestored`/`setAside` now
    never see a foreign directory, because only `errStoreCorrupt` routes
    to restore. `prepareRestore` and `undoRestoreLeftovers` remove only
    `.restoring` and `.corrupt`, which carry our suffixes. A resumed
    conversion's `publish` renames onto an existing non-empty `dbFile`,
    which fails (ENOTEMPTY) without removing it. One theoretical case
    remains: a `.corrupt` beside a foreign `dbFile` directory is removed
    by `undoRestoreLeftovers`, as spec E2 step 2 says for any directory.
    That needs someone to make the directory between a restore's two
    renames, so it is left as it is.
  - Tests: TestStoreOpenDirectoryWithoutVersion
    (jobqueue/store_open_test.go). A dir holding precious.txt, alone, with
    VERSION.tmp, with backup-upload.tmp, with a sub-directory holding a
    wal file, or with x.tmp, is refused (`errNotStoreOrFile`, not
    `errStoreCorrupt`, "left untouched", dir and backup byte-identical,
    no `.restoring`/`.corrupt`). precious.txt plus each store file kind
    (IDENTITY, backup-cuts, SOURCE, history.bolt, wal, wal part, ckpt,
    hist) is restored as "recreated corrupt (?)". A dir holding only
    VERSION.tmp, IDENTITY.tmp, 00000001.hist.tmp, 00000001.ckpt.tmp or
    each staging name becomes a new store. TestStoreDevWipe adds: a
    foreign `dbFile` dir fails the wiping open and is left; a backup dir
    holding only `sub/precious.txt` is left with a warning and the store
    is empty; an S3 prefix of only foreign objects keeps them with a
    warning. The existing lost-VERSION, `.converting`/`.restoring`/
    `.corrupt`, empty-dir, bbolt and E2 #1-15 tests pass unchanged.
  - Mutation test (scratch copy under scratchpad/nonstore/mut, -run
    'TestStoreOpenDirectoryWithoutVersion$|TestStoreDevWipe$|TestStoreOpenVersion$|TestStoreOpenRestore$';
    baseline passes): every mutant was KILLED. The failing-assertion count
    is in brackets. Always a store (17); never a store (46); no ckpt (2);
    no IDENTITY (2); no backup-identity.tmp staging name (1); no wal/part
    (2); no hist (2); no tmp names (9); wipe without the `dbFile` check
    (1); wipe without the backup check (2); foreign treated as
    `errStoreCorrupt` (5). Item 2's mutants were run in the same pass and
    are recorded there.
  - Incidental finding (not fixed, for routing): an incremental backup
    (production, or forced) ships its first backup into a backup
    directory or prefix that holds foreign files, leaving them in place,
    as the S3 test saw. A later tick that finds another store's identity
    there (`wipeOtherStoresBackup`, jobqueue/store_backup_tick.go ~873)
    deletes every listed entry, foreign files included. So the wipe's
    protection lasts one start once backups are made into such a
    location.
  - Review round 1: FAIL. Mutants R15 (any X.tmp fresh) and R12 (return
    at the first foreign name) survived; any file named VERSION (such as
    a source tree's "1.2.3") made a directory a store, so it was restored
    over and the wipe removed it; base-name matching let a backup's
    `sub/00000001.wal` mark it a store (R5); and the error's foreign name
    was unasserted (R6). The spec wording needed fixes.
  - Round 2 red: `CGO_ENABLED=1 go test -tags netgo --count 1 ./jobqueue
    -run 'TestStoreOpenDirectoryWithoutVersion$|TestStoreDevWipe$|TestLogStoreIncrementalBackupIdentity$'`
    on the round-1 code FAILed in all 3 tests. A dir holding precious.txt
    plus a VERSION "1.2.3\n", an IDENTITY "x\n", a SOURCE or a
    history.bolt opened a store (`Expected: nil Actual: '&{...}'`, so it
    restored over it). The wiping open of a foreign dir with VERSION
    "1.2.3\n" succeeded. Backup dirs holding `sub/00000001.wal` or VERSION
    "1.2.3\n" beside `sub/precious.txt` were removed (`open
    .../queue.db.bak: no such file or directory`). Every refusal message
    lacked "is not a store directory: it holds <first foreign>". (A dir of
    only x.tmp was already refused; the Convey pins it against R15.)
  - Approach, round 2: a name is now matched whole (a store writes nothing
    in a subdirectory). A directory is a store's (`storeDirStore`) only if
    it holds a file only a store writes (`isStoreOnlyName`: `backup-cuts`,
    a wal file or part, a `.ckpt` or a sealed `.hist`), a VERSION that
    parses as a store format (this wr's or later, `isStoreVersion`), or
    an IDENTITY holding a store's identity (`parseStoreIdentity`).
    `ownedIn` reads at most 65 bytes (`storeVersionQuoted` + 1) of each,
    only to bound the read of a large file. A store's IDENTITY is 33 bytes
    and its VERSION under 20, so any file longer than either fails the
    parse anyway. `SOURCE` and
    `history.bolt` decide nothing alone. A real store, damaged or not,
    always holds its wal files, so no real damaged store is misread. Tmp
    names keep the full name list (VERSION.tmp, SOURCE.tmp, ...) plus the
    staging names. `prepareStoreDir` routes a VERSION that names no format
    (`errStoreCorrupt`) through `notStoreDirOr`. If nothing else marks the
    dir a store's, it returns `notStoreDirError` and skips
    `refuseHistoryBolt`. A directory backup is classified by
    `storeDirContentAt` (top-level entries, content read). An S3 prefix
    is classified by its listed names alone, counting only names only a
    store writes. Its VERSION and IDENTITY are not downloaded, so a
    prefix holding nothing else is left with a warning. Message: "<dir>
    is not a store directory: it holds <first non-store file> and none of
    a store's files; it has been left untouched, so move it aside or
    configure another managerdbfile, and start wr again". The first such
    file can be VERSION itself, as names sort uppercase first.
  - Round 2 tests:
    - TestStoreOpenDirectoryWithoutVersion: refused variants also cover
      VERSION "1.2.3\n", IDENTITY "x\n", SOURCE and history.bolt, and
      every refusal asserts the first foreign name. A dir of only x.tmp
      is refused and left. VERSION "wr-store 2\n" plus precious.txt is
      refused as too new and left. Each store kind (valid IDENTITY,
      backup-cuts, wal, wal part, ckpt, hist) beside an earlier-sorting
      AAA.txt is restored.
    - TestStoreDevWipe: the wiping open of a foreign dbFile dir is refused
      with or without VERSION "1.2.3\n". A dir holding precious.txt and
      VERSION "wr-store 1\n" is wiped. Backup dirs holding `sub/precious.txt`
      alone, beside `sub/00000001.wal`, or beside VERSION "1.2.3\n" are
      left byte-identical, with the warning. The S3 foreign prefix now
      also holds `VERSION` and `a/00000001.ckpt`, all kept.
  - Round 2 mutation test (scratch copy scratchpad/nonstore/mut2, -run
    'TestStoreOpenDirectoryWithoutVersion$|TestStoreDevWipe$|TestStoreOpenVersion$|TestStoreOpenRestore$|TestLogStoreIncrementalBackupIdentity$';
    baseline passes): every mutant was KILLED (failing assertions in
    brackets). R5 base-name matching (1, the S3 `a/00000001.ckpt`); R6a
    error names no file (10); R6b names the last foreign file (6); R12
    returns at the first foreign name (11); R15 any X.tmp fresh (1);
    VERSION content unchecked (3); IDENTITY content unchecked (1);
    `prepareStoreDir` without `notStoreDirOr` (1); S3 owning
    VERSION/IDENTITY/SOURCE/history.bolt by name (1); SOURCE and
    history.bolt owning a local dir (2); `wipeOtherStoresBackup` deleting
    every entry (1, recorded under that item).
  - Files: jobqueue/store_open.go, jobqueue/store.go,
    jobqueue/store_open_test.go, jobqueue/store_wipe_test.go,
    .docs/customdb/spec.md ("Location, lock, ..." bullet, E2 and E3
    amendments dated 2026-12-04, reworded in round 2).
  - Review round 3: FAIL. The dev wipe still removed a store-classified
    backup or dbFile directory whole (`os.RemoveAll`, or every object
    under the S3 prefix), foreign files included. The reviewer showed it
    with forced dev backups: start 1 warned and left `sub/precious.txt`, a
    tick then shipped store files beside it, and start 2's wipe deleted it.
    Mutants M7, M11, M12 and M15 survived.
  - Ruling and approach, round 3: the dev wipe deletes only names a store
    writes, in dbFile and in the backup (directory and S3).
    - `removeOwned` (jobqueue/store_open.go) now removes the suffixed
      leftovers and bolt-pre siblings whole, then `removeStoreFiles(path)`.
      That removes a file outright. For a directory, it removes only
      entries whose whole names pass `isStoreFileName` or `isStoreTmpName`,
      removes the directory only if that empties it, and returns what it
      kept.
    - `backupTarget.removeAll` now returns `([]string, error)`.
      `dirTarget` uses `removeOwned`. `s3Target` uses the new
      `removeStoreObjects(key + "/")`, which deletes store-named objects,
      keeps the rest, deletes folder markers only when nothing is kept,
      then removes the bolt-pre objects and the one-file object at the key
      as before.
    - `wipeDevStore` logs `devWipeKeptLogMsg` ("development wipe left files
      no store writes") at warn with `path` and `files` for each location
      that kept something.
    - A directory still classified foreign is refused before any delete,
      as in round 2. Without that, a foreign VERSION would be deleted by
      name.
    - A dbFile directory left holding only foreign files is not a store,
      so the next open refuses it with `errNotStoreOrFile`, naming the
      first file and leaving it. That is the "refused open is acceptable"
      outcome; spec E3 states it.
    - `removeStoreBackup` in jobqueue_test.go follows the new signature.
    - `prepareStoreDir` already skipped `refuseHistoryBolt` for a non-store
      directory since round 2. M15 survived only for lack of a test.
  - Round 3 tests:
    - TestStoreDevWipe: a seeded store's dbFile and backup directories each
      get `sub/precious.txt`, and the backup also a stray
      `00000009.ckpt.tmp`. The open fails with `errNotStoreOrFile` ("it
      holds sub ..."), both directories hold only `sub` with precious.txt
      intact, and two kept-warnings name each path.
    - TestStoreDevWipe, S3: the 7-object fixture now uses only whole store
      names (`00000001.wal.0000000000000000` and `00000002.hist` replace
      the nested `parts/...` and `a/b/c`, which are foreign under the
      rule). A new Convey adds `sub/precious.txt`, `a/00000001.ckpt`, a
      marker and `VERSION.tmp`. The foreign objects and the marker stay;
      `VERSION.tmp`, the store objects, the key object and the bolt-pre
      objects go; one warning names `sub/precious.txt`.
    - TestStoreDevWipe: "Given a development db directory holding a file no
      store writes and VERSION wr-store 1|2" replaces "... removes it". The
      wipe removes VERSION, keeps `sub/precious.txt`, warns `files=[sub]`,
      and the next open fails with `errNotStoreOrFile`, leaving it. The
      `wr-store 2` case covers "this wr's or a later one" (M7).
    - TestLogStoreIncrementalBackupIdentity's foreign Convey also plants
      `00000009.ckpt.tmp` and `SOURCE`, and asserts both are deleted and
      not named in the warning (M11, M12).
    - TestStoreOpenDirectoryWithoutVersion: VERSION "1.2.3\n" plus
      history.bolt plus precious.txt is refused naming VERSION.
      `soOpenRefusedAsNotStore` now also asserts the error does not wrap
      `errStoreHistoryBolt` (M15).
    - These tests were written with the fix. The red evidence is the
      point-1 mutants below, each a return to the round-2 whole-directory
      removal.
  - Round 3 mutation test (scratch copy scratchpad/nonstore/mut4, -run
    'TestStoreOpenDirectoryWithoutVersion$|TestStoreDevWipe$|TestStoreOpenVersion$|TestStoreOpenRestore$|TestLogStoreIncrementalBackupIdentity$|TestLogStoreIncrementalBackup$';
    baseline passes): every mutant was KILLED (failing assertions in
    brackets).
    - M7 `isStoreVersion` as `checkStoreVersion == nil` (1).
    - M11 `splitOtherStoresFiles` without `isStoreTmpName` (1).
    - M12 `splitOtherStoresFiles` with `isStoreOnlyName` (1).
    - M15 always joining `refuseHistoryBolt` (1).
    - A local directory removed whole (3). A first version of this mutant
      did not compile, so it was rewritten to compile and rerun.
    - S3 deleting every object under the prefix (1).
    - No kept-files warning (4).
    - S3 markers deleted even when objects are kept (1).
  - Round 3 gates (this item and the wipeOtherStoresBackup item together):
    - `-race -count 2` (CGO_ENABLED=1) of `-run 'TestStoreOpen|TestStoreLock|TestStorePutBack|TestStoreRenameChecked|TestStoreDevWipe|TestStoreRestoreRemoves|Restore|Convert|Backup|Wipe|Tick|Identity'`
      (70 tests): ok (495s), 0 DATA RACE.
    - Lint then reported 3 issues. gocyclo hit `removeStoreFiles` and
      `removeStoreObjects`, now split into `removeStoreDirFiles` and
      `deleteObjects` with the shared `isStoreWritten`, which
      `splitOtherStoresFiles` also uses. prealloc hit a test slice. After
      the fix, `golangci-lint run ./jobqueue/` reports 0 issues.
    - `go vet ./...` is clean with all 5 tag sets.
    - The targeted tests pass after the refactor.
    - farmgate (runs/nonstore3/summary.txt), run after the refactor: test
      PASS (1369 passed, 26 skipped, 37 packages), race PASS (1369 passed,
      25 skipped).
    - cleanorder ran on every edited .go file. go.sum unchanged.
  - Review round 4: FAIL. A store-classified dbFile directory that was
    damaged and held a foreign file was still restored over, and the
    restore's `os.RemoveAll` of `.corrupt` deleted the foreign file; the
    round-3 Convey pinned that. Recovery's `removeTmpFiles` deleted any
    `*.tmp`. Mutant N12 survived. The E2 amendment had an 88-column line
    and a garbled clause.
  - Round 4 red, run before the fix: `CGO_ENABLED=1 go test -tags netgo
    --count 1 ./jobqueue -run 'TestStoreOpenDirectoryWithoutVersion$|TestLogStoreRecover|TestLogStoreIncrementalBackupIdentity$|TestLogStoreIncrementalBackup$|TestStoreOpenRestore$|TestStoreRestoreRemoves$'`
    FAILed in 3 tests. Each of the 6 "a store's <kind> after a file no
    store writes ... refuses to restore" Conveys got `Expected: nil`, as
    a store opened: the directory had been restored over.
    TestLogStoreRecoverRemovesTmpFiles got `expected .../store/x.tmp to
    exist: ... no such file or directory`. The two identity Conveys of the
    foreign VERSION/IDENTITY item failed too (that item records them).
    Only the new sentinel and log message names were defined before this
    run, so it could compile.
  - Round 4 approach:
    - Restore refusal: `restoreCorruptLogStore` calls the new
      `refuseRestoringOverForeign` once a backup to restore from is found.
      If dbFile is a directory holding any entry whose whole name fails
      `isStoreWritten`, it returns `errDamagedStoreHoldsForeign`:
      "<dbFile> is a damaged store, but it holds <first such file>, which
      no store writes; it has been left untouched, so move that file out
      of it and start wr again to restore it from backup (the damage:
      <cause>)". It wraps the cause and runs before anything is made, so
      no `.restoring` or `.corrupt` is left. With no backup, the cause is
      returned as before.
    - Restore fixture: `storeRestoreMarker`, the file `restoreFixture.corrupt`
      plants to prove no corrupt file survives a restore, is now
      `fffffffe.ckpt`, a store's name the restored store never holds,
      instead of the foreign `corrupt-marker`.
    - Recovery: `removeTmpFiles(ctx, dir)` (store_checkpoint.go) deletes
      only `isStoreTmpName` names, still skips `.hist.tmp`, and logs
      `storeForeignTmpKeptLogMsg` ("recovery left .tmp files no store
      writes in the store directory") at warn with `dir` and `files`.
  - Round 4 tests:
    - TestStoreOpenDirectoryWithoutVersion: the 6 store-kind Conveys now
      assert `errDamagedStoreHoldsForeign`, not `errNotStoreOrFile`; that
      the message names "AAA.txt"; and that the dir, the backup and the
      absence of `.restoring`/`.corrupt` are unchanged.
    - TestLogStoreRecoverRemovesTmpFiles: a reopen removes
      `00000009.ckpt.tmp` and keeps `x.tmp`, and one warning names `x.tmp`
      and not the checkpoint's.
    - TestLogStoreIncrementalBackup's leftover-.tmp Convey also asserts
      the foreign-tmp warning does not name `00000009.ckpt.tmp` (N12).
    - The existing restore tests, which now plant `fffffffe.ckpt`, still
      restore.
  - Round 4 spec: the E2 amendment is rewrapped (the 88-column line
    gone). "which a store made it" now reads "which wr made into a new
    store before this amendment". It now states the damaged-store refusal
    and that recovery deletes only a store's `.tmp` files. Recovery step 1
    has a 2026-12-04 amendment saying the same.
  - Round 4 gates (this item, the wipeOtherStoresBackup item and the
    foreign VERSION/IDENTITY item together): see the last item.
  - Review round 5: FAIL. Recovery still deleted any `*.hist.tmp`
    silently: `removeTmpFiles` skipped every `*.hist.tmp`, then
    `removeOtherHistTmps` deleted all but the open segment's.
    `copyStoreBackup` copied a backup's foreign files into the restored
    store, which then refused later restores. Mutants Rc
    (`isStoreFileName` in `refuseRestoringOverForeign`), Rd (`%v` for the
    damage) and M27 (a directory backup classified by names only)
    survived. Some spec lines were ragged.
  - Round 5 red, run before the fix: `CGO_ENABLED=1 go test -tags netgo
    --count 1 ./jobqueue -run 'TestLogStoreRecoverRemovesTmpFiles$|TestStoreOpenRestore$|TestStoreOpenDirectoryWithoutVersion$|TestStoreDevWipe$'`
    FAILed in 2 tests. TestLogStoreRecoverRemovesTmpFiles: `expected
    .../store/x.hist.tmp to exist: ... no such file or directory`.
    TestStoreOpenRestore: `expected .../queue.db/precious.txt not to
    exist, but Lstat gave error <nil>`, so the restore had copied the
    backup's foreign file. The Rc, Rd and M27 Conveys passed, as they
    pin behaviour that was already right and exist to kill those mutants.
  - Round 5 approach:
    - Recovery: the new `isHistSegmentTmp` (store_seal.go) matches only
      `NNNNNNNN.hist.tmp` (`histSegmentNumber` of the name without
      `.tmp`). `removeTmpFiles` skips only those, so `x.hist.tmp` reaches
      the foreign-tmp warning. `removeOtherHistTmps` deletes only those
      (but the open segment's).
    - Restore copy: `copyStoreBackup(ctx, ...)` copies only what
      `partitionBackupFiles` returns: a store's files (`isStoreFileName`),
      not its `.tmp` files. It logs the rest at warn with
      `restoreForeignSkippedLogMsg` ("restore left out files no store
      writes in the backup"), with `backup` and `files`. A foreign
      `x.tmp`, silently skipped before, is now named too. The split into
      `partitionBackupFiles` was for gocognit.
  - Round 5 tests:
    - TestLogStoreRecoverRemovesTmpFiles also plants `x.hist.tmp`: it is
      kept and named in the one warning.
    - TestStoreOpenRestore, "with its store corrupt", has 2 new Conveys:
      - planting `00000009.ckpt.tmp` and `VERSION.tmp` in the corrupt
        store still restores (Rc);
      - a backup directory also holding `precious.txt` and `sub/notes`
        restores without them, leaves the backup byte-identical, and
        warns once naming both.
    - The 6 store-kind refusal Conveys also assert the error wraps
      `errStoreCorrupt` (Rd).
    - TestStoreDevWipe: a backup directory holding `VERSION` "wr-store
      1\n" and otherwise only `sub/precious.txt` has VERSION removed and
      the rest kept, with the kept-files warning and no "Failed to remove"
      (M27).
  - Round 5 mutation test (scratch copy scratchpad/nonstore/mut6, -run
    'TestStoreOpenDirectoryWithoutVersion$|TestStoreOpenRestore$|TestStoreRestoreRemoves$|TestLogStoreRecoverRemovesTmpFiles$|TestStoreDevWipe$';
    baseline passes, every mutant compiles): every mutant was KILLED
    (failing assertions in brackets).
    - Rc (1); Rd (6); M27 (1).
    - `removeOtherHistTmps` back to any `.hist.tmp` (1).
    - `removeTmpFiles` back to skipping any `.hist.tmp` (1).
    - The restore copying foreign files (1), first on the pre-refactor
      code and again after `partitionBackupFiles` (1).
  - Round 5 spec:
    - The E4 paragraph and the "Store identity" amendment are reflowed.
    - Recovery step 1's amendment says only `NNNNNNNN.hist.tmp` is a
      segment's and other `.tmp` files, `x.hist.tmp` included, are left
      and named.
    - Step 3 says "any other `NNNNNNNN.hist.tmp` is deleted".
    - The E2 amendment adds that a restore copies only a store's files
      and names the others in a warning.
  - Round 5 gates: see the last item.
  - Review round 6: code judged correct; test-only round to kill 7
    surviving non-equivalent mutants. No product code changed; no new test
    found a bug.
  - Round 6 tests:
    - TestLogStoreIncrementalBackupIdentity: the "one no store writes"
      Convey gains a variant with IDENTITY "garbage\n" and VERSION removed.
      Each tick still fails with `errBackupForeignFile`, and the backup is
      unchanged (N3).
    - TestLogStoreIncrementalBackupIdentity: a new Convey has exactly one
      foreign file, `precious.txt`, in another store's backup. It is kept
      and named in `backupForeignKeptLogMsg` (N13).
    - TestStoreOpenDirectoryWithoutVersion: a new Given has a dir holding
      only `00000001.wal` and `sub/precious.txt`. It is refused with
      `errDamagedStoreHoldsForeign` naming `sub` and left untouched (N21).
    - TestLogStoreIncrementalBackup's leftover-.tmp Convey: the foreign-tmp
      warning names neither `VERSION` nor a `.wal` part (N8).
    - TestStoreOpenRestore: the foreign-files restore Convey's backup also
      holds `x.tmp`, which the skipped warning must name (N23). A new
      single-foreign-file Convey checks that one `precious.txt` is left
      out and named (N1).
    - New TestLogStoreRecoverKeepsOneForeignTmp: a reopen keeps a lone
      `x.tmp` and warns once naming it (N12).
  - Round 6 mutation test (scratch copy scratchpad/nonstore/mut7, -run
    'TestLogStoreIncrementalBackupIdentity$|TestLogStoreIncrementalBackup$|TestStoreOpenRestore$|TestStoreOpenDirectoryWithoutVersion$|TestLogStoreRecoverRemovesTmpFiles$|TestLogStoreRecoverKeepsOneForeignTmp$';
    baseline passes, all compile): N3, N21, N8, N23, N1, N12 and N13
    each KILLED (1 failure each).
  - Round 6 gates:
    - `-race -count 3` (CGO_ENABLED=1) of the 6 tests above: ok (55s), 0
      DATA RACE.
    - `go vet ./jobqueue/` is clean with all 5 tag sets.
    - `golangci-lint run ./jobqueue/` first flagged one gci (struct field
      alignment in store_backup_identity_test.go); after
      `golangci-lint fmt` on that file it reports 0 issues.
    - cleanorder ran on the edited test files.
    - No farmgate (test-only change).
    - go.sum unchanged.
- [x] The dev wipe's failure to remove the backup (`wipeDevBackup`,
  store_open.go ~1063-1071) now stops the manager starting; develop warned
  ("Failed to remove database (backup) file") and carried on. Orchestrator
  ruling (behaviour must match develop; E3 only forbids failing silently):
  a failed backup removal warns and continues; a failed `dbFile` removal
  stays fatal, as opening a half-removed store is worse.
  - Source: spec-aware PR review pass 3, area A6.
  - Red: the ruling changes behaviour that existing Conveys pinned. On
    the fix for item 1 with the old fatal path, TestStoreDevWipe's new
    "backup directory holding only a file no store writes" Convey and the
    S3 "when deleting <key> fails" Conveys fail. The latter assert an
    error from the open, which the ruling replaces with a warning.
  - Approach: `wipeDevStore(ctx, cfg)` logs `clog.Warn(ctx, "Failed to
    remove database backup file", "path", dbBkFile, "err", err)` (develop's
    wording) for any failure of `wipeDevBackup`: unreachable S3, a failed
    listing or delete, or a foreign backup, and carries on. A failure to
    remove `dbFile` or its leftovers still fails the open. Judgment call
    for the caller: `restoresFrom` now returns false for a manager making a
    development wipe (`wipesDevStore`). Without that, the open restores
    from what the failed removal left: a partial S3 backup (map-ordered
    deletes, so nondeterministic) or a foreign directory, which fails the
    start (`errNotABackup`) or restores stale jobs. Develop's S3 wipe also
    started empty in that case, because it did not re-download. After a
    successful wipe there is no backup, so nothing changes.
  - Tests (TestStoreDevWipe): "when deleting <key> fails" (all 3 keys,
    including `wr/db_bk.development/VERSION`) now asserts that the open
    succeeds with an empty store, the warning carries the error, and the
    key remains. "when listing the bucket fails" warns, leaves every
    object, creates an empty store, then a later open removes them.
    "when S3 cannot be reached" warns with the error, then the open still
    fails wrapping it, now from setting up its forced S3 backups
    (`newIncBackup`), not from the wipe. The new helper
    `wipingOpenWarnings` reads the log buffer only after the store closes,
    so background logging cannot race the read.
  - Mutation test (same scratch pass as item 1): backup failure made
    fatal again (7 failures), restore after a wipe (6 failures). Both
    KILLED.
  - Spec: E3 amendment dated 2026-12-04 states the warn-and-continue
    rule, the no-restore-after-wipe rule, that a `dbFile` removal failure
    is fatal, and the foreign-directory refusal. CHANGELOG: checked, it
    claims nothing about wipe failures (no change).
  - Files: jobqueue/store_open.go, jobqueue/store.go,
    jobqueue/store_wipe_test.go, .docs/customdb/spec.md.
- [x] Stale docs: store_backlog.go:28-30 and `applyBacklog`'s doc omit
  removed-deps records, which `folds` and `applyBacklog` handle;
  `openErrorThatIsNotCorruption`'s doc (store_open.go ~616) says restore
  "unlinks the database and copies an older backup over it".
  - Source: spec-aware PR review pass 3, area A6 (smell).
  - Approach: the store_backlog.go file comment now lists "complete,
    rglookup, modify, exitstat and removed-deps records". `applyBacklog`'s
    doc says the reverse dep group index follows removed-deps records too,
    and that a removed-deps record not before the folded position puts
    its key back under its dep groups (see applyRemovedDeps).
    `openErrorThatIsNotCorruption`'s doc now describes the current
    restore: build `dbFile + ".restoring"` from the backup, set the
    database aside as `.corrupt`, rename the restored store to `dbFile`,
    then remove `.corrupt` (see restoreLogStore). The bbolt "deleted
    inode" wording is gone. Doc-only, so no test (no behaviour changed).
  - Files: jobqueue/store_backlog.go, jobqueue/store_open.go.
  - Gates (items 1 to 3 together): `-race -count 2` (CGO_ENABLED=1) of
    `-run 'TestStoreOpen|TestStoreLock|TestStorePutBack|TestStoreRenameChecked|TestStoreDevWipe|TestStoreRestoreRemoves|Restore|Convert|Backup|Wipe'`
    (68 tests): ok (490s), 0 FAIL, 0 DATA RACE. `go vet ./...` is clean
    with tags netgo, netgo,race, netgo,reliability, netgo,reliability_repro
    and netgo,reliability_repro,reliability. cleanorder ran on every edited
    .go file. In store_open_test.go it also moved `errRenameRetried` above
    TestStorePutBack, which my change did not cause.
    farmgate (runs/nonstore/summary.txt): test PASS (1369 passed, 26
    skipped, 37 packages) and race PASS (1369 passed, 25 skipped). Lint
    first FAILed on 1 wsl_v5 issue (store_wipe_test.go:499, a missing
    blank line). After the fix it was rerun alone: PASS, 0 issues. go.sum
    unchanged.
- [x] store_open.go (1425 lines) mixes the lock, VERSION/IDENTITY, dev
  wipe, restore, tar extraction, backup wal-part assembly, symlink
  resolution and package-wide fs helpers; store_record.go (1891 lines)
  mixes recorder, replayer and digest canonicalisation.
  - Source: spec-aware PR review pass 3, area A6 (smell).
  - Approach: pure moves of whole top-level declarations (doc comments
    included) with a go/ast mover, then goimports and
    `cleanorder -min-diff` on each changed file. No code changed; each new
    file has the copyright header and a file comment. store_open.go (1838
    lines after 6a34cd46) keeps the lock, VERSION/IDENTITY, the open order
    and the open-error wording, and its const and var blocks whole (625
    lines). Moved out of it: the restore steps, tar extraction and
    put-back of set-aside files to store_restore.go (589); wal-part
    assembly to store_backup_parts.go (168), a new file because
    store_backup_tick.go, home of `parseBackupPart`/`sortedParts`, is
    already 1942 lines; the dev wipe to store_wipe.go (236), beside
    store_wipe_test.go; store-content classification to store_content.go
    (289); `storeRename`, `renameChecked`, `writeFileDurably` and
    `syncDir` to store_fsutil.go (121); symlink resolution to
    store_symlink.go (147). store_record.go (918) keeps the recorder; the
    replayer, `storeReplays` and the rest of the replay side moved to
    store_replay.go (889), and the digest canonicalisation to
    store_record_digest.go (190). The `.golangci.yml` G703 exclusion,
    which listed store_open.go by path, now also lists the six files split
    from it, so they keep the exclusion the code had. The DEVELOPERS.md
    code map, the spec's file list and the File lines of A5, E2 and E3
    name the new files.
  - Pure-move proof: a script compared the sorted multiset of non-blank
    lines after each file's import block, HEAD's store_open.go and
    store_record.go against the 10 files now holding them: 2958 lines
    each side, identical.
  - Files: jobqueue/store_open.go, jobqueue/store_record.go, and new
    jobqueue/store_restore.go, store_backup_parts.go, store_wipe.go,
    store_content.go, store_fsutil.go, store_symlink.go, store_replay.go,
    store_record_digest.go; .golangci.yml, DEVELOPERS.md,
    .docs/customdb/spec.md.
  - Gates: `go build ./...` ok. `go vet ./...` is clean with tags netgo,
    netgo,race, netgo,reliability, netgo,reliability_repro and
    netgo,reliability_repro,reliability. farmgate (runs/split2/summary.txt):
    test PASS (1370 passed, 26 skipped, 37 packages) and race PASS (1370
    passed, 25 skipped). Lint first FAILed on 9 gosec G703 issues in
    store_content.go, store_fsutil.go and store_restore.go, all in moved
    code that the store_open.go path exclusion had covered. After the
    `.golangci.yml` fix it was rerun alone (runs/split2-lint/summary.txt):
    PASS, 0 issues. go.sum unchanged.

- [x] `wipeOtherStoresBackup` (jobqueue/store_backup_tick.go ~873) deletes
  every listed entry of a backup location holding another store's
  identity, foreign files included, so a backup location that also holds
  unrelated files loses them on a later tick.
  - Source: implementor of the non-store directory fix (incidental).
  - Red: new Convey in TestLogStoreIncrementalBackupIdentity ("with files
    no store writes in the backup too, its first tick deletes the other
    store's files but leaves those, warning that it left them",
    jobqueue/store_backup_identity_test.go). It plants precious.txt,
    sub/notes and sub/00000001.ckpt in another store's backup directory.
    On the unfixed code, `CGO_ENABLED=1 go test -tags netgo --count 1
    ./jobqueue -run 'TestLogStoreIncrementalBackupIdentity$'` FAILed:
    `expected .../db_bk/precious.txt to exist: ... no such file or
    directory`.
  - Approach (jobqueue/store_backup_tick.go): `wipeOtherStoresBackup`
    deletes, besides VERSION first, only entries whose whole name is one a
    store writes (`isStoreFileName` or `isStoreTmpName`, as in the
    non-store directory fix). It leaves the rest and logs
    `backupForeignKeptLogMsg` ("incremental backup left files no store
    writes in the backup it started again") at warn, with `files=[...]`.
    A nested name such as sub/00000001.ckpt is not a store's, so it is
    kept.
  - Tests: the Convey above asserts that all three files remain, that the
    other-store warning appears once, and that the kept-files warning
    names precious.txt and sub/notes. The existing identity Conveys pass
    unchanged.
  - Mutation: deleting every entry again (`case true:`) was KILLED (1
    failure).
  - Spec: the "Store identity" bullet gains a 2026-12-04 amendment.
  - Follow-up (coordinator, same item): `noteEntries` (store_backup_tick.go
    ~670) collected every backup entry ending in `.tmp`, and
    `prepareBackup` deleted them all, so a first tick, or any tick
    reading the backup afresh, deleted a foreign `x.tmp`.
    - Red: TestLogStoreIncrementalBackup's leftover-.tmp Given
      (store_backup_tick_test.go) now plants a store's leftover
      `00000009.ckpt.tmp` and a foreign `x.tmp` beside the stale part.
      Before this, it planted only `x.tmp` and asserted it was deleted.
      On the unfixed code, `CGO_ENABLED=1 go test -tags netgo --count 1
      ./jobqueue -run 'TestLogStoreIncrementalBackup$'` FAILed: `expected
      .../db_bk/x.tmp to exist: ... no such file or directory`.
    - Approach: `noteEntries` returns only whole names `isStoreTmpName`
      matches. Another `.tmp` entry is skipped (not noted, not deleted).
      `prepareBackup` calls the new `warnForeignTmps`, which logs
      `backupForeignTmpKeptLogMsg` ("incremental backup left .tmp files no
      store writes in the backup") at warn with `files=[...]`.
    - Tests: the Convey asserts the store's `.tmp` and the stale part are
      deleted, `x.tmp` is kept, the warning appears once over two ticks
      naming `x.tmp`, and the backup still restores every job live.
    - Mutation (scratch copy scratchpad/nonstore/mut3): back to the
      any-`.tmp` rule (1 failure), and no warning (1 failure). Both
      KILLED.
    - Gates: `-race -count 2` (CGO_ENABLED=1) of `-run
      'TestLogStoreIncrementalBackup|TestLogStoreBackup|Tick|Identity'`
      (20 tests): ok (124s), 0 DATA RACE. `go vet ./jobqueue/` is clean
      with all 5 tag sets. `golangci-lint run ./jobqueue/`: 0 issues.
      cleanorder ran on both edited files. go.sum unchanged. No farmgate
      rerun, as this is a local change and lint needed no refactor.
    - Files: jobqueue/store_backup_tick.go,
      jobqueue/store_backup_tick_test.go, .docs/customdb/spec.md (E4
      leftover-`.tmp` sentence, amended 2026-12-04).
  - Round 3 (with the non-store directory item's round 3): the foreign
    Convey also plants `00000009.ckpt.tmp` and `SOURCE` and asserts both
    are deleted and not named in the warning. Mutants M11 (no
    `isStoreTmpName` in `splitOtherStoresFiles`) and M12 (`isStoreOnlyName`
    there) are now KILLED.
  - Files: jobqueue/store_backup_tick.go,
    jobqueue/store_backup_identity_test.go, .docs/customdb/spec.md.
  - Gates, round 2 (this item and items 1 to 3 together): `-race -count
    2` (CGO_ENABLED=1) of `-run 'TestStoreOpen|TestStoreLock|TestStorePutBack|TestStoreRenameChecked|TestStoreDevWipe|TestStoreRestoreRemoves|Restore|Convert|Backup|Wipe'`
    (68 tests, the backup tick tests included): ok (483s), 0 FAIL, 0
    DATA RACE. `go vet ./...` is clean with tags netgo, netgo,race,
    netgo,reliability, netgo,reliability_repro and
    netgo,reliability_repro,reliability. cleanorder ran on every edited
    .go file. farmgate (runs/nonstore2/summary.txt): test PASS (1369
    passed, 26 skipped, 37 packages) and race PASS (1369 passed, 25
    skipped). Lint first FAILed on 3 issues: goconst for the repeated
    "1.2.3\n", now the test constant `storeOpenForeignVersion`, and
    gocyclo for `wipeOtherStoresBackup`, whose split is now
    `splitOtherStoresFiles`. After the fix: lint rerun alone PASS (0
    issues); `-race -count 2` of
    TestStoreOpenDirectoryWithoutVersion, TestStoreDevWipe and
    TestLogStoreIncrementalBackupIdentity ok; vet of all 5 tag sets
    clean. go.sum unchanged.

- [x] The incremental backup tick adopts a backup location holding a
  foreign `VERSION` or `IDENTITY` by name: `wipeOtherStoresBackup` and
  `startBackupAgain` remove VERSION, and `claimBackup` overwrites
  IDENTITY, without checking their contents (a foreign `VERSION`
  "1.2.3\n" became "wr-store 1\n"); with only a foreign VERSION present,
  `versionPending` stays false, so the backup may keep the foreign VERSION
  and never be restorable (unproven).
  - Source: round 4 review of the non-store directory fix (incidental).
  - Red, run before the fix (the same run as the non-store directory
    item's round 4 red). TestLogStoreIncrementalBackupIdentity's Convey
    "with the backup's IDENTITY damaged, its first tick ... counts the
    backup another store's ..." became "with the backup's <IDENTITY|
    VERSION> one no store writes, each tick after it reopens fails naming
    it, changing nothing in the backup". It writes IDENTITY "garbage\n"
    or VERSION "1.2.3\n" into a production store's backup directory,
    reopens, and asserts two ticks each wrap `errBackupForeignFile` and
    name the file and the backup, with no backup op recorded and the
    backup's files byte-identical. On the unfixed code both variants
    FAILed at the first tick: it succeeded (`Expected: error`, line 150).
    By the code, the IDENTITY variant deleted VERSION and made the backup
    again. The VERSION variant's tick succeeded with the foreign VERSION
    in place. `noteEntries` sets `versionPending` false for any entry named
    VERSION, so the tick never ships VERSION over it, and a restore of
    that backup fails on the foreign VERSION. That confirms the unproven
    point.
  - Approach (jobqueue/store_backup_tick.go):
    - `prepareBackup` now calls `refuseForeignBackupFiles(entries)` right
      after reading the backup, before anything can change it. For
      whichever of VERSION and IDENTITY the backup holds, it reads the
      content through the new `readBackupFile`, a download into the
      store's directory under the existing `backupIdentityDownloadName`
      (`readBackupIdentity` now uses it too). It checks the content with
      `isStoreFileContent`, shared with `ownedIn`, and returns
      `errBackupForeignFile` ("... <name> in <backup>") when either is
      not a store's.
    - `prepared` stays false, so every tick re-reads and fails the same
      way and nothing is deleted, overwritten or shipped.
      `wipeOtherStoresBackup`, `claimBackup` and `startBackupAgain` are
      only reached after the check passes. A periodic tick's failure is
      logged at error by the existing `noteFailure`, rate-limited by
      `backupFailedLogEvery` as for any failing tick, and close's final
      tick logs it at error too.
    - A damaged IDENTITY, which before was taken as another store's and
      the backup wiped, now fails the same way. The ruling treats an
      invalid IDENTITY as foreign; a damaged one cannot be told apart.
    - Mid-run, `checkBackupStillOurs` already fails such a tick with
      `errBackupClaimed` and changes nothing; that is unchanged.
  - Mutation (scratch copy scratchpad/nonstore/mut5): check removed (2
    failures); VERSION unchecked (1); IDENTITY unchecked (1). All KILLED.
  - Spec: the "Store identity" bullet has a 2026-12-04 amendment saying
    so.
  - Files: jobqueue/store_backup_tick.go, jobqueue/store_open.go
    (`isStoreFileContent`), jobqueue/store_backup_identity_test.go,
    .docs/customdb/spec.md.
  - Round 4 mutation test (all three items; -run
    'TestStoreOpenDirectoryWithoutVersion$|TestStoreOpenRestore$|TestStoreRestoreRemoves$|TestLogStoreRecoverRemovesTmpFiles$|TestLogStoreIncrementalBackupIdentity$|TestLogStoreIncrementalBackup$';
    baseline passes, every mutant compiles): every mutant was KILLED
    (failing assertions in brackets).
    - Point 1: restore refusal not called (6); never matching (6);
      always refusing (16).
    - Point 2: back to deleting any `.tmp` (1); no warning (1).
    - N12: `warnForeignTmps` warning on any `.tmp` (1).
    - Point 5: the three above.
  - Round 4 gates (all three items):
    - `-race -count 2` (CGO_ENABLED=1) of `-run 'TestStoreOpen|TestStoreLock|TestStorePutBack|TestStoreRenameChecked|TestStoreDevWipe|TestStoreRestoreRemoves|Restore|Convert|Backup|Wipe|Tick|Identity|TestLogStoreRecover'`
      (87 tests): ok (524s), 0 DATA RACE.
    - `go vet ./...` is clean with all 5 tag sets.
    - `golangci-lint run ./jobqueue/`: 0 issues.
    - cleanorder ran on every edited .go file.
    - farmgate (runs/nonstore4/summary.txt): test PASS (1369 passed, 26
      skipped, 37 packages), race PASS (1369 passed, 25 skipped).
    - go.sum unchanged.
  - Round 5 gates (all three items):
    - `-race -count 2` (CGO_ENABLED=1) of the same 87 tests: ok (542s),
      0 DATA RACE.
    - `go vet ./...` is clean with all 5 tag sets.
    - `golangci-lint run ./jobqueue/`: 0 issues, after splitting out
      `partitionBackupFiles` for gocognit.
    - cleanorder ran on every edited .go file.
    - farmgate (runs/nonstore5/summary.txt): test PASS (1369 passed, 26
      skipped, 37 packages), race PASS (1369 passed, 25 skipped).
    - go.sum unchanged.

  Review (items above: non-store dbFile, dev-wipe backup failure, stale
  docs, wipeOtherStoresBackup, foreign backup VERSION/IDENTITY): six
  review rounds; round 6 judged the code correct everywhere (full-package
  recorder run: a real store and backup lose nothing) and its seven
  surviving mutants are killed by test-only additions (mut7: 7/7, checked
  by the orchestrator). farmgate nonstore5 test/race PASS on the final
  product code; lint 0 issues.
  - Review: orchestrator checked the scripted pure-move proof (2958 lines
    each side) and that the G703 exclusion only follows the moved code;
    farmgate test/race PASS, lint PASS after the exclusion update.

- [x] A resumed conversion whose kept bbolt file (`.bolt-pre-*`, named by
  `.converting/SOURCE`) has gone, with a non-bbolt file at dbFile, fails
  validation with ENOENT; `failed` abandons, `renameBack`'s
  `storeRename(pre, dbFile)` reports success via `renameChecked` (src
  gone, dst present), `.converting` is removed and the error says "store is
  corrupt: bbolt database <dbFile>", so open restores over dbFile from a
  backup, deleting a file the store did not write
  (jobqueue/store_convert.go ~282-287, ~375-388, ~434-443).
  - Source: spec-aware PR review pass 3, area A7.
  - Red: scratch `TestP3A7...` (crash at `convertAtRenamed`, move the pre
    file aside, write "precious user data\n" to dbFile, reopen with a
    store backup): `open err: <nil>`, then `read .../queue.db: is a
    directory`, FAIL.
  - Red, run before the fix with only the two new sentinels declared:
    `CGO_ENABLED=1 go test -tags netgo -count 1 -run 'TestStoreConvert$'
    ./jobqueue` FAILed with 3 failures, one per new Convey leaf in
    TestStoreConvert:
    - "the kept bbolt file ... is gone ... every start fails with
      errConvertKeptBoltGone" (no backup), line 663: `Expected error("store
      is corrupt: bbolt database .../queue.db: could not read the bbolt
      database being converted: .../queue.db.bolt-pre-dev: open ...: no
      such file or directory") to wrap error("the bbolt file an interrupted
      database conversion kept is gone")`.
    - "... and a store backup, every start fails the same way and restores
      nothing over dbFile", line 663: `you provided: '<nil>'`, so the open
      succeeded, having restored the backup over dbFile.
    - "a corrupt source would be renamed back over a file the store never
      wrote at dbFile", line 633: `Expected error("store is corrupt: bbolt
      database .../queue.db: ... bbolt panicked: ...") to wrap
      error("cannot put the bbolt file back: something is at the
      database's path")`. This variant is new: with the pre file there
      but corrupt, `renameBack` renamed it over the foreign file at
      dbFile (os.Rename replaces a file), and the open then restored.
  - Approach (jobqueue/store_convert.go):
    - `resume` now checks dbFile with `isBoltFile` before
      `clearConverting`; when dbFile is not a bbolt file, the new
      `checkKeptBolt` Lstats the pre name. If nothing is there it returns
      the new `errConvertKeptBoltGone` (not wrapping `errStoreCorrupt`),
      naming SOURCE, the pre name and dbFile, and saying to put the bbolt
      file back at the pre name or remove `.converting` if dbFile is the
      database to use. `.converting`, SOURCE and dbFile are left as they
      are, so every start fails the same way. Another Lstat error goes
      through `unreadableOr`. `errBadConvertSource` did not fit: it means
      SOURCE names something other than a pre name, which needs a
      different remedy.
    - `renameBack` now Lstats dbFile first. Step 3 left dbFile empty, so
      anything there is not the store's: it returns the new
      `errConvertDBFileTaken`, naming dbFile, the pre name and
      `.converting`, and renames nothing. `abandon` then returns the
      cause joined with it, not as corrupt, and keeps `.converting`.
      This also covers the suggested "check `c.pre` exists" guard:
      `renameChecked` can only report a rename it did not do when dst
      exists, and dst is now checked absent first. A separate pre check
      would be redundant and no test could kill its removal, so it was
      not added.
    - Other `renameChecked` callers: none can misreport. `putBack` and
      `setAside` (store_restore.go) Lstat their dst/src first;
      `replaceWithRestored` renames a directory restore just built after
      setting dbFile aside; `moveAside` (store_backup.go) checks the pre
      name is free and the source is bbolt; convert's `setAside` and
      `publish` rename a source checked present; every other caller
      renames a `.tmp` it just wrote.
  - Mutation (scratch copy scratchpad/cvfix/mut, `-run 'TestStoreConvert$'`,
    baseline passes): `checkKeptBolt` not called (2 failures); it always
    returns nil (2); a missing pre name treated as present (2);
    `renameBack`'s dbFile check removed (2). All KILLED.
  - Spec: E1 has a 2026-12-04 amendment after the `errBadConvertSource`
    rule, and new acceptance test 9 (the three leaves above are tagged
    "E1 test 9").
  - Files: jobqueue/store_convert.go, jobqueue/store_convert_test.go,
    .docs/customdb/spec.md.
  - Gates (with the item below):
    - `-race -count 2` (CGO_ENABLED=1) of `-run
      'TestStoreConvert|TestStoreDowngraded|TestStoreOpen|TestStoreRestore|Restore'`
      (33 tests): ok (259s), 66 PASS, 0 DATA RACE.
    - `go vet ./...` is clean with all 5 tag sets (netgo; netgo,race;
      netgo,reliability; netgo,reliability_repro;
      netgo,reliability_repro,reliability).
    - `golangci-lint run ./jobqueue/`: 0 issues.
    - cleanorder ran on every edited .go file.
    - farmgate (runs/cvfix/summary.txt): test PASS (1370 passed, 26
      skipped, 37 packages), race PASS (1370 passed, 25 skipped), lint
      PASS (0 issues).
    - go.sum unchanged.
  - Round 2 (review FAIL, one gap). A valid kept bbolt file with a foreign
    file or an empty directory at dbFile passed `resume`, so every start
    rebuilt the whole store and step 5 then failed with a raw rename
    error.
    - Red: two new TestStoreConvert leaves ("when the conversion crashes
      after step 3 and <a file|an empty directory> the store never wrote is
      put at dbFile, every start fails with errConvertDBFileTaken before
      building ..."). `go test -run 'TestStoreConvert$'` FAILed both at
      line 685: `Expected error("rename .../queue.db.converting
      .../queue.db: not a directory") to wrap error(...)` and the same with
      `file exists`.
    - Approach: the dbFile check moved into the new `checkDBFileFree`.
      When dbFile is not a bbolt file, `resume` calls the new
      `checkResumableFromPre`, which runs `checkKeptBolt` and then it, so a
      missing kept file still gets `errConvertKeptBoltGone` (a helper
      rather than an else-if chain, for nestif and funlen).
      Anything at dbFile then fails the start with `errConvertDBFileTaken`
      before `clearConverting` or any build. `renameBack` keeps the same
      check as defence in depth. The sentinel now reads "something a
      database conversion did not write is at the database's path", since
      it is no longer only about renaming back. The message names dbFile,
      the pre name and `.converting`, "to resume once whatever is at
      <dbFile> is moved away".
    - Tests: the two leaves assert the error wraps
      `errConvertDBFileTaken`, is not corrupt, and contains "is at the
      database's path: <dbFile>". They also assert that a hook saw no
      `convertAtCounting`, so no build ran, that `.converting` holds only
      SOURCE, and that the kept file and dbFile are unchanged. The
      corrupt-source leaf now asserts the same text and that
      `.converting` holds only SOURCE.
    - Point 3: `removeOwned` (store_wipe.go) now removes the suffixed
      paths (`.converting` first) before the `.bolt-pre-*` siblings, so a
      crash mid-wipe cannot leave SOURCE naming a removed kept file. It
      is a reorder only. No test was added: the order shows only under a
      crash between removals, and the wipe has no seam to inject one.
      TestStoreDevWipe still passes.
    - Spec: the E1 2026-12-04 amendment and acceptance test 9 now cover a
      valid or corrupt source with a file or empty directory at dbFile,
      and say "once whatever is at `dbFile` is moved away".
    - Mutation (scratch copy scratchpad/cvfix2/mut, `-run
      'TestStoreConvert$'`, baseline passes):
      - M_i, dbFile dropped from the message: KILLED (3 failures).
      - `resume`'s `checkDBFileFree` call removed: KILLED (3).
      - Both dbFile checks removed: KILLED (3).
      - `checkKeptBolt` not called (2), always nil (2), and a missing pre
        treated as present (2): all KILLED.
      - `renameBack`'s check removed alone SURVIVES, as expected. `resume`
        now refuses every state that check guards, so no open reaches it.
        It is kept only as defence in depth, as the review asked.
    - Files: jobqueue/store_convert.go, jobqueue/store_convert_test.go,
      jobqueue/store_wipe.go, .docs/customdb/spec.md.
    - Gates:
      - `-race -count 2` (CGO_ENABLED=1) of `-run
        'TestStoreConvert|TestStoreDowngraded|TestStoreOpen|Restore|Wipe'`:
        34 tests, ok (260s), 68 PASS, 0 DATA RACE.
      - `go vet ./...` is clean with all 5 tag sets.
      - `golangci-lint run ./jobqueue/`: 0 issues.
      - cleanorder ran on every edited .go file.
      - farmgate (runs/cvfix2/summary.txt): test PASS (1370 passed, 26
        skipped, 37 packages), race PASS (1370 passed, 25 skipped), lint
        PASS (0 issues).
      - go.sum unchanged.
- [x] reqstat_cache.go:44's nolint comment compares with
  `jobExitSnapshotHook`, deleted with db.go.
  - Source: spec-aware PR review pass 3, area A7 (smell).
  - Red: none; a comment-only change with no behaviour to test.
    `grep -rn jobExitSnapshotHook --include=*.go` found only this comment.
  - Approach: dropped the comparison. The comment now reads
    `//nolint:gochecknoglobals // a test seam, nil in production`, as
    other seams' do (for example `logConvertHook`).
  - Files: jobqueue/reqstat_cache.go.
  - Gates: those of the item above.
  - Review: round 1 FAIL (valid kept file + foreign dbFile rebuilt the
    store each start, raw rename error; M_i survived); round 2 changes
    were exactly the reviewer's prescription, checked by the orchestrator
    (resume refuses before building; M_i and new-check mutants KILLED;
    farmgate cvfix2 test/race/lint PASS).

- [x] CHANGELOG.md does not mention the operator-visible foreign-file
  behaviours (start/restore refused over a `managerdbfile` directory
  holding a file wr did not write; backups fail at error while a backup
  location's VERSION or IDENTITY is not a store's; foreign `.tmp` files
  kept with a warning; resumed conversion refusals), and DEVELOPERS.md:614
  still says an open deletes any other `*.tmp`.
  - Source: spec-aware PR review pass 3, area A9.
  - Red: none; a docs-only change with no behaviour to test.
  - Approach: CHANGELOG.md gained one `### Changed` entry, after the
    `db.lock` entry, so with the other entries about the new database
    format, above the compact and config removals. It covers: the refusal
    of a `managerdbfile` directory holding files wr did not write and none
    of its own (`createStoreDir`, `notStoreDirError`); the refusal to
    restore a damaged store holding such a file
    (`refuseRestoringOverForeign`); a restore leaving out a backup's
    foreign files (`partitionBackupFiles`); the dev wipe deleting only
    store files and warning about the rest (`removeStoreDirFiles`,
    `warnWipeKept`); recovery and backup ticks keeping foreign `.tmp`
    files with a warning (`removeTmpFiles`, `warnForeignTmps`); every
    backup failing at error, at most once a minute (`noteFailure`), while
    the backup's `VERSION` or `IDENTITY` is not a store's
    (`refuseForeignBackupFiles`); and a resumed conversion refusing when
    the kept `db.bolt-pre-<version>` file is gone or something is at
    `managerdbfile` (`checkKeptBolt`, `checkDBFileFree`).
  - Left out on purpose: "Previously wr could restore over such a
    directory and delete what it held." That held only for this branch
    before 6a34cd46. Released wr (master `initDB`) failed to open a
    directory at `managerdbfile` as bbolt, and `os.Remove` cannot delete
    a non-empty directory, so no release deleted such files. The entry
    also says "holds files wr did not write and none of its own", not
    "any file": a healthy store holding a foreign file opens, and
    recovery keeps the file.
  - DEVELOPERS.md: the `other *.tmp` row of the on-disk table became two
    rows. A store file's name plus `.tmp`, or a backup staging name
    (`isStoreTmpName`), is output a crash cut short, which an open
    deletes. Any other `.tmp` is kept and named in a warning. The other
    rows match the code: `wr-store 1` (`storeVersionPrefix`,
    `storeVersion`), 16 random bytes as 32 hex digits
    (`storeIdentityBytes`), wal rotation at each checkpoint and at 256MiB
    (`walSegmentSize`), a checkpoint every 5 minutes or 256MiB
    (`checkpointInterval`, `checkpointLogBytes`) named by its `walFrom`,
    segments sealed at 256MiB or an hour (`histSegmentBytes`,
    `histSegmentAge`), and `backup-cuts` (`recoveryCutsFile`).
  - Files: CHANGELOG.md, DEVELOPERS.md.
  - Review: orchestrator read both texts; each claim was checked against
    the code by the writer, who also corrected two claims in the brief.

- [x] Live reads (`liveJobsOf`, `liveRefsOf`, `readStd`, via
  `segmentFile`) answer after the store has closed and reopen a wal file
  that is then never closed, against the store's own rule (`isClosed`,
  store_history_read.go) that a closed store must not answer as if open;
  develop's bbolt View errored after Close.
  - Source: spec-aware PR review pass 4, area A1 (minor).
  - Red: scratch `TestP4A1LiveReadAfterClose` (store one job, close,
    `s.liveJob(key)`): `after close: live=true job!=nil=true err=<nil>
    open files=1`, FAIL.
  - Red: `TestLogStoreLiveReadsAfterClose` (jobqueue/store_log_test.go)
    against HEAD's store_log.go and store_log_read.go, in a scratch copy:
    3 Conveys, each FAIL. "once it is closed" and "while a close waits
    for a backup" fail at Line 2265 (`liveJob`'s err `ShouldWrap
    errDBClosed`: "you provided: '<nil>'"). "a live read that a close
    overtakes before it opens its file" fails at Line 2332 (same, nil
    err). A debug run of the same steps on HEAD printed: `liveJob:
    live=true job!=nil=true err=<nil>`, `readStd: std=["o" "e"]
    err=<nil>`, `retrieveJobStd: "o" "e"`, `modifyLiveJobs: database
    closed` (its write refused, after its std read reopened the wal), and
    `open files under store dir: [".../store/00000001.wal"]`.
  - Approach: two guards, because the bare suggestion (`segmentFile`
    refusing once `isClosed`) breaks close itself. Close sets `closed`
    first and then stops the checkpointer and the folder, which both still
    read through `segmentFile` (`scanFile`, `readBacklog`,
    `readRecordBodies`, `readFrameRecords`) until they stop. With that
    mutant `TestStoreFoldStopsAtClose` FAILs at Line 3265 (a failed fold
    is logged at close). The final backup tick does not use
    `segmentFile`; nothing else in close does.
    - The live entry points refuse as history queries do: `readJobBodies`
      (so `liveJobsOf`, and the `liveJob` test helper) and `readStd` (so
      `liveStds`, `writeModifies`, `retrieveJobStd`) return
      `errDBClosed` once `s.isClosed()`. They are not reached from close.
      The check is in `readJobBodies`, not `liveJobsOf`, which was then
      over gocognit's limit. `liveRefsOf` only takes Refs from memory and
      opens nothing, so it needs no check.
    - `segmentFile` returns `errDBClosed` once `closeFiles` has run (a new
      `filesClosed`, set under `filesMu` by `closeFiles`). This closes the
      race where a read passes the `isClosed` check, close completes,
      and the read then reopens a wal file that nothing closes again. It
      also stops a history overlay read that close overtakes from
      reopening one. Close runs `closeFiles` last, after the folder,
      checkpointer and backups have stopped, so no internal reader hits it.
      The failed-open paths in `openLogStore` discard the store.
  - Test: `TestLogStoreLiveReadsAfterClose`, folder paused, one live
    buried job with std "o"/"e". (1) After close: `liveJob`, `readStd`
    wrap `errDBClosed`, `retrieveJobStd` is empty, `modifyLiveJobs` wraps
    `errDBClosed`, and no descriptor under the store dir is open
    (`/proc/self/fd`, new helper `filesOpenUnder`). (2) The same reads
    while close waits for a held backup (`startBackup`, then `Done`),
    then close returns nil and leaves nothing open. (3) A
    `logSegmentFileHook` that closes the store as `liveJob` reaches
    `segmentFile`: `liveJob` wraps `errDBClosed` and nothing is open.
  - Mutants (scratch copy, `TestLogStoreLiveReadsAfterClose` unless
    named): drop `segmentFile`'s `filesClosed` check KILLED (Line 2332);
    `closeFiles` never sets `filesClosed` KILLED (Line 2332); drop
    `readJobBodies`' `isClosed` check KILLED (Line 2265); drop
    `readStd`'s `isClosed` check KILLED (Line 2268); `segmentFile`
    refusing on `isClosed()` instead of `filesClosed` breaks
    `TestStoreFoldStopsAtClose` (Line 3265), so that placement is wrong.
  - Tests that relied on the bug: 7 loops of the form `for _, st :=
    range []*logStore{s, reopenLogStore(ctx, s)}` build the slice first,
    so `reopenLogStore` closes `s` before the loop reads it: the "before
    reopen" pass read a closed store. The first farmgate run caught this
    (`TestLogStoreConcurrentAdds` Lines 146 and 200: `Expected: nil
    Actual: 'database closed'`). They now use a new helper,
    `beforeAndAfterReopen(ctx, s, check)` (store_log_inspect_test.go),
    which checks `s` and only then reopens it. Affected:
    `TestLogStoreConcurrentAdds`, `TestLogStoreAddRaces`,
    `TestLogStoreAddDedupAndDependents` (store_log_add_test.go),
    `TestLogStoreReducerSeqRules` and `TestLogStoreRerunGuard`
    (store_log_test.go). `soLookedUpLikeReplay`'s loop
    (store_fold_test.go) reopens a copy, leaving `s` open, so it is
    correct as it is.
  - Files: jobqueue/store_log.go, jobqueue/store_log_read.go,
    jobqueue/store_log_test.go, jobqueue/store_log_add_test.go,
    jobqueue/store_log_inspect_test.go.
  - Gates:
    - `-race -count 2` (CGO_ENABLED=1) of `-run
      'Close|Reopen|Checkpoint|Backup|Recover|LiveReads'`: 132 tests, ok
      (554s), 262 PASS, 0 FAIL, 0 DATA RACE. After the loop fix, also
      `-race -count 2` of the 5 tests above plus
      `TestLogStoreLiveReadsAfterClose`: ok, 18 PASS, 0 DATA RACE.
    - `go vet ./...` is clean with all 5 tag sets.
    - `golangci-lint run ./jobqueue/`: 0 issues.
    - cleanorder ran on every edited .go file.
    - farmgate (runs/closedread/summary.txt), second run: test PASS
      (1371 passed, 26 skipped, 37 packages), race PASS (1371 passed, 25
      skipped), lint PASS (0 issues). The first run failed test and race
      only on `TestLogStoreConcurrentAdds`, as above.
    - go.sum unchanged.
  - Review: PASS. Close unaffected (folder, checkpointer, backups stop
    before closeFiles; nothing in close reaches readJobBodies/readStd);
    develop-equivalent retrieveJobStd; reviewer mutants R1-R4 KILLED.

- [x] `removeTmpFiles` (jobqueue/store_checkpoint.go ~314) builds a
  `filepath.Glob` pattern from the store directory's path: a `managerdbfile`
  path containing `[` stops every open with "syntax error in pattern"
  (`wr manager start` cannot start; develop opened any path), and one
  containing a matched pattern (`[x]`, `*`, `?`, `\`) never deletes the
  store's leftover `.tmp` files or warns about foreign ones. Also, it is
  Recovery step 1 but lives in store_checkpoint.go.
  - Source: spec-aware PR review pass 4, area A2.
  - Red: scratch `TestPRRA2P4GlobMetaDir` / `...OpenStore`
    (`<tmp>/a[b/store`; `<tmp>/a[x]/store` with a planted
    `00000009.ckpt.tmp`; `openStore` of `<tmp>/wr[prod/queue.db`):
    `Expected: nil Actual: 'syntax error in pattern'` and the tmp
    surviving, FAIL.
  - Regression test (ported from the scratch red):
    `TestLogStoreRecoverTmpFilesUnderGlobMetaDir` (store_recover_test.go,
    beside `TestLogStoreRecoverKeepsOneForeignTmp`, where cleanorder put
    it). (1) `openLogStore` of `<tmp>/a[b/store`. (2) A closed store in
    `<tmp>/a[x]/store` with `00000009.ckpt.tmp` and `x.tmp` planted: the
    reopen deletes the first, keeps `x.tmp`, warns once naming it, and the
    warning names none of the directory's non-.tmp files. (3) `openStore`
    of a production dbFile `<tmp>/wr[prod/queue.db`.
  - Red at HEAD: (1) and (3) `Expected: nil Actual: 'syntax error in
    pattern'`; (2) `expected .../a[x]/store/00000009.ckpt.tmp not to
    exist, but Lstat gave error <nil>`; `--- FAIL`.
  - Fix: `removeTmpFiles` lists the directory with `readStoreDir(dir)`, as
    `walFileNumbers` and `removeOtherHistTmps` do, skips names without the
    `storeTmpExt` suffix and the open history segment's tmp in one switch
    case, then keeps the existing `isStoreTmpName` / foreign switch, so no
    path is read as a pattern. Moved from store_checkpoint.go to
    store_recover.go beside `startRecovery`, its only caller. The doc
    comment is unchanged. `readStoreDir` errors on a missing directory
    where Glob did not, but `prepareStoreDir` has made it before recovery.
  - Other pattern uses: no `filepath.Glob`, `filepath.Match`, `path.Match`
    or `fs.Glob` in non-test jobqueue or jobqueue/wal code. Outside the
    store, `stageBackup` (client.go) passes `filepath.Base(path)+".tmp."`
    to `os.CreateTemp`, which reads a `*` in it as the random part. The
    name stays unique and the rename still works, and master has the same
    code, so it is left.
  - Mutants (scratch copy, the new test plus
    `TestLogStoreRecoverRemovesTmpFiles` and
    `TestLogStoreRecoverKeepsOneForeignTmp`): revert to Glob KILLED (Lines
    607, 631, 645); drop the suffix filter (every non-.tmp file warned
    about as foreign) KILLED (Line 656, `Expected: 0 Actual: 3`) once the
    test checked the warning's names (it SURVIVED before); `os.Remove` of
    the bare name KILLED (Line 276); drop the open history segment's keep
    KILLED by the history, segment and recover tests
    (`TestHistSegmentTmpRefolded` and 7 others).
  - Files: jobqueue/store_recover.go, jobqueue/store_checkpoint.go,
    jobqueue/store_recover_test.go.
  - Gates:
    - `-race -count 2` (CGO_ENABLED=1) of `-run
      'Recover|Tmp|Open|Checkpoint'`: ok (459s), 234 PASS, 0 FAIL, 0 DATA
      RACE.
    - `go vet ./...` clean with tags `netgo`, `reliability`,
      `reliability_repro`, `race`, and `netgo reliability
      reliability_repro`.
    - `golangci-lint run ./jobqueue/`: 0 issues; cleanorder ran on every
      edited .go file.
    - farmgate (runs/globfix/summary.txt): test PASS (1372 passed, 26
      skipped, 37 packages), race PASS (1372 passed, 25 skipped), lint
      PASS (0 issues).
    - go.sum unchanged.
  - Review: orchestrator read the fix (the reviewer's prescription: list
    the dir, filter by suffix, same switch; pure move to store_recover.go);
    4 mutants KILLED; farmgate globfix test/race/lint PASS.

- [x] `isClosed`'s doc (jobqueue/store_history_read.go ~1010) still
  explains itself by `history.bolt`, gone with bbolt.
  - Source: spec-aware PR review pass 4, area A4 (doc nit).
  - Red: none; a comment-only change with no behaviour to test.
  - Approach: the doc now says a history query, and a live read of job
    bodies or std (`readJobBodies`, `readStd`), checks it first and fails
    with `errDBClosed`, because much of what they read (in-memory indexes,
    sealed segments) stays readable after close, but a closed store must not
    answer as if open, as develop's closed bbolt database did not. The
    closeMu explanation is unchanged.
  - Files: jobqueue/store_history_read.go.
  - Gates: those of the items below.

- [x] The backup tick never classifies the backup location as a whole: in
  a directory holding only another program's files plus a `VERSION.tmp`
  (which the open and wipe paths refuse as foreign), the first tick writes
  IDENTITY, ships the store and deletes the `VERSION.tmp`
  (`noteEntries`/`prepareBackup`, store_backup_tick.go ~315, ~698).
  - Source: spec-aware PR review pass 4, area A5.
  - Red: scratch `TestP4A5TickDeletesForeignTmpInForeignBackup`:
    `expected .../db_bk/VERSION.tmp to exist`, FAIL.
  - Red (committed test, before the fix):
    `TestLogStoreIncrementalBackupForeignLocation`
    (jobqueue/store_backup_identity_test.go), `CGO_ENABLED=1 go test -tags
    netgo -count 1 ./jobqueue -run
    'TestLogStoreIncrementalBackupForeignLocation$'`: FAIL. The directory
    Given (production store, no backup yet, 3 jobs, `checkpoint()`, then
    `db_bk/` given `precious.txt` and `VERSION.tmp`) failed at Line 1098,
    `ShouldWrap errNotABackup`: "you provided: '<nil>'", so the tick
    succeeded. The S3 Given (the same two objects under the development
    prefix) failed the same way at Line 1160. The leaves for an own
    IDENTITY-only backup and another store's IDENTITY with precious.txt
    passed before and after, as guards.
  - Approach (jobqueue/store_backup_tick.go, store_content.go):
    `readBackupAfresh` now returns a `backupRead` (entries, the store's
    tmps, the foreign tmps, the identity) and ends with the new
    `checkBackupFiles(entries)`, which replaces
    `refuseForeignBackupFiles`. It reads VERSION and IDENTITY once each
    (`backupStoreFiles`, through `readBackupFile`), refuses a foreign one
    with `errBackupForeignFile` as before, then classifies the whole
    location with the new `backupContentOf(entries, files)`, the
    `storeDirContentOf` rule the wipe uses, owning store-only names and a
    VERSION/IDENTITY whose content is a store's. A foreign location fails
    the tick with `notStoreBackupError` (`errNotABackup`: "backup <location>
    holds <file> and none of a store's files; it has been left
    untouched"), the wipe's own error, now shared. The tick then has
    written, deleted and shipped nothing; `prepared` stays false so every
    tick fails the same way; a periodic tick's failure is logged at error
    by the rate-limited `noteFailure`. Fresh/empty and store locations
    proceed as before; an IDENTITY-only location (ours or another's) is a
    store's, so another store's still goes through
    `wipeOtherStoresBackup`.
  - The tick classifies by the listed entries for both forms, not by
    `storeDirContentAt` for a directory: `dirTarget.list` lists regular
    files only, so a location holding only a symlink, an empty
    subdirectory or a special file counts as fresh to the tick (the wipe
    calls it foreign). The tick still never deletes or overwrites such
    entries, as it only deletes names it listed; using the listing keeps
    one code path, which also works through the test wrappers
    (`recordBackupOps`).
  - Tests: `TestLogStoreIncrementalBackupForeignLocation`. Directory:
    foreign location (two ticks each wrap `errNotABackup` naming the
    backup and precious.txt; no backup op recorded; `backupSums`
    unchanged, so `VERSION.tmp` survives); own IDENTITY only (tick ships,
    backup restores all 3 jobs); another store's IDENTITY plus precious.txt
    (one other-store warning, IDENTITY becomes ours, precious.txt kept,
    restores all jobs). S3: foreign prefix (as the directory case, keys
    unchanged); own IDENTITY only (one download of IDENTITY, restores all
    jobs).
  - Spec: "Store identity" (E4) has a 2026-12-05 amendment.
  - Files: jobqueue/store_backup_tick.go, jobqueue/store_content.go,
    jobqueue/store_backup_identity_test.go, .docs/customdb/spec.md,
    CHANGELOG.md (the backup-failure sentence now also covers a location
    holding only files wr did not write).
- [x] `backupContent` classifies an S3 prefix by names alone
  (`isStoreOnlyName`), so a store's own S3 backup holding only its
  IDENTITY (a first tick whose next put failed) is called foreign by the
  dev wipe ("holds IDENTITY and none of a store's files"), while the same
  backup as a directory counts as the store's.
  - Source: spec-aware PR review pass 4, area A5.
  - Red: scratch `TestP4A5WipeS3IdentityOnly`: the fake-S3 target with a
    valid IDENTITY fails `refuseNotStoreBackup`.
  - Red (committed test, before the fix): `TestStoreRefuseNotStoreBackup`
    (jobqueue/store_wipe_test.go), `-run 'TestStoreRefuseNotStoreBackup$'`:
    FAIL at Line 1209 for the S3 prefix holding only a valid IDENTITY
    ("Expected: nil Actual: '... backup wr/db_bk.development holds
    IDENTITY and none of a store's files; ...'") and only a store's
    VERSION ("... holds VERSION ..."), and at Line 1239 (a failing IDENTITY
    download was not wrapped, as nothing was downloaded). The directory
    form passed.
  - Approach: `backupContent` of an S3 target lists it, then reads VERSION
    and IDENTITY with `backupStoreFiles` through the new
    `downloadBackupFile` (shared with the tick's `readBackupFile`) into an
    `os.MkdirTemp` directory it removes, and classifies with
    `backupContentOf`, the tick's function. Reads are bounded and few: at
    most two downloads, each only for an object no longer than
    `storeVersionQuoted` (64 bytes; no store's VERSION or IDENTITY is
    longer), a longer one counting as foreign unread. The tick uses the
    same bound.
  - Tests: `TestStoreRefuseNotStoreBackup`, the same leaves for a directory
    and an S3 prefix: only a valid IDENTITY or a store's VERSION passes;
    a garbage IDENTITY, VERSION "1.2.3\n" and a 704-byte VERSION are
    refused naming the file (S3: the long one never downloaded); a failing
    IDENTITY download is wrapped; TMPDIR is left empty after each check.
  - Spec: E3's S3 sentence has a 2026-12-05 amendment.
  - Files: jobqueue/store_content.go, jobqueue/store_wipe_test.go,
    .docs/customdb/spec.md.
- [x] `notStoreDirError` tells `wr manager compact` and export/read
  callers to "configure another managerdbfile, and start wr again", and
  opens with "neither a store directory nor a regular file" for a
  directory.
  - Source: spec-aware PR review pass 4, area A5.
  - Red: scratch `TestP4A5CompactForeignVersionMessage`: the compact error
    contains "start wr again", FAIL.
  - Red (committed test, before the fix): `TestStoreNotStoreDirectoryAdvice`
    (jobqueue/store_open_test.go), `-run 'TestStoreNotStoreDirectoryAdvice$'`:
    FAIL at Line 2369 for compaction, export and read of a directory holding
    VERSION "1.2.3\n" and precious.txt: "Expected 'the db file is neither a
    store directory nor a regular file: .../src is not a store directory: it
    holds VERSION and none of a store's files; it has been left untouched,
    so move it aside or configure another managerdbfile, and start wr
    again' NOT to contain substring 'start wr again'", and at Line 2382 for
    the manager start, which lacked the new advice wording.
  - Approach: `notStoreDirError` ends at "it has been left untouched", with
    no advice. `openStore` (the manager start, store.go) wraps any
    `errNotStoreOrFile` with the new `adviseStart`: "; move <managerdbfile>
    aside or configure another managerdbfile, and start wr again". The
    sentinel `errNotStoreOrFile` now reads "the db file cannot be opened as
    a store", and `dbFileFormOf`'s non-directory, non-regular case says
    "<name> is neither a directory nor a regular file; it has been left
    untouched", so both cases read naturally.
  - Tests: the new test asserts compaction, export and read wrap
    `errNotStoreOrFile`, name the directory and VERSION, and contain none
    of "start wr again", "managerdbfile" or "nor a regular file", and that
    a manager start contains the advice. The named-pipe exact-text
    assertion in TestStoreOpenSymlinkedDBFile was updated to the new
    wording. Other tests assert only "is not a store directory: it holds
    ...", which is unchanged.
  - Spec: E2 has a 2026-12-05 amendment saying only a manager start adds
    the advice.
  - Files: jobqueue/store_content.go, jobqueue/store_open.go,
    jobqueue/store.go, jobqueue/store_open_test.go, .docs/customdb/spec.md.
- [x] Smells left by the fix rounds: `warnForeignTmps` re-runs the
  predicate `noteEntries` already branches on; a first tick downloads
  IDENTITY twice (`refuseForeignBackupFiles`, then `readBackupIdentity`);
  `backupIdentityDownloadName` now also names VERSION's download.
  - Source: spec-aware PR review pass 4, area A5 (smells).
  - Red: S2 only, as the others change no behaviour. The S3 own-IDENTITY
    leaf of `TestLogStoreIncrementalBackupForeignLocation` asserts one
    download; before the fix it failed at Line 1176: "Expected:
    []string{\"wr/db_bk.development/IDENTITY\"} Actual:
    []string{\"wr/db_bk.development/IDENTITY\",
    \"wr/db_bk.development/IDENTITY\"}".
  - S1: `noteEntries` returns `(tmps, foreign []string)`, collecting the
    foreign `.tmp` names in the branch it already had; `warnForeignTmps`
    takes that list and only logs.
  - S2: `checkBackupFiles` returns the identity it parsed, kept in
    `backupRead.identity`; `claimBackup(read)` compares it with the
    store's, so `backupOfOtherStore` is gone and a first tick downloads
    IDENTITY once. `readBackupIdentity` remains for later ticks'
    `checkBackupStillOurs`.
  - S3: `backupIdentityDownloadName` is now `backupCheckDownloadName`,
    value `backup-check.tmp` (was `backup-identity.tmp`), still a staging
    name `isStoreTmpName` owns. DEVELOPERS.md's on-disk table and the
    spec's E2 staging list name it (the spec notes the old name).
  - Files: jobqueue/store_backup_tick.go, jobqueue/store_content.go,
    jobqueue/store_backup_identity_test.go, jobqueue/store_open_test.go,
    DEVELOPERS.md, .docs/customdb/spec.md.
  - Mutation, all five items (scratch copy scratchpad/a5p4/mut, `-run`
    the three new tests plus TestLogStoreIncrementalBackupIdentity,
    TestLogStoreIncrementalBackup, TestStoreDevWipe,
    TestStoreOpenDirectoryWithoutVersion; baseline passes): every mutant
    KILLED (failures in brackets).
    - M1 tick location check removed (2); M2 `backupContentOf` ignoring
      VERSION/IDENTITY content (6); M3 no size bound (1); M4 `claimBackup`
      re-downloading IDENTITY (1); M5 `adviseStart` a no-op (1); M6 advice
      back in `notStoreDirError` (4); M7 temp stage dir not removed (6);
      M8 foreign tmps not collected, so no warning (1); M9 IDENTITY not
      read (13); M10 foreign VERSION/IDENTITY check removed (3); M11 parsed
      identity dropped (6).
  - Gates, all five items:
    - `-race -count 2` (CGO_ENABLED=1) of `-run 'Backup|Tick|Identity|Wipe|Restore|TestStoreOpen|Compact|Export|ReadStore|TestStoreNotStore|TestStoreRefuse|TestLogStoreRecover|TestStoreLock|TestStorePutBack|TestStoreRenameChecked'`
      (81 tests): ok (374s), 0 DATA RACE.
    - `go vet ./...` is clean with all 5 tag sets.
    - `golangci-lint run ./jobqueue/`: 0 issues, after shortening
      `prepareBackup` (the check moved into `readBackupAfresh`), a test
      constant `storeTestForeignIdentity` for goconst, and test helpers
      `refuseTestDirBackup`/`refuseTestS3Backup` for nestif.
    - cleanorder ran on every edited .go file.
    - farmgate (runs/a5p4/summary.txt): test PASS (1375 passed, 26
      skipped, 37 packages), race PASS (1375 passed, 25 skipped), lint
      PASS (0 issues).
    - go.sum unchanged.
  - Review round 1 (FAIL; product logic judged correct, all gates passed):
    - N13 survived: `backupStoreFiles` skipping a long entry instead of
      recording it as nil. Fixed in tests only:
      TestLogStoreIncrementalBackupIdentity's foreign table gains a long
      VERSION (`strings.Repeat("wr-store 1\n", 64)`) and a long IDENTITY
      (`strings.Repeat("ab", 64)+"\n"`), each " (long)", and
      TestLogStoreIncrementalBackupForeignLocation gains an S3 leaf: a
      704-byte VERSION fails the tick with `errBackupForeignFile`, naming
      it, with nothing downloaded, recorded or changed.
    - N12 survived: the foreign VERSION/IDENTITY check removed while the
      location check stays. New leaf in
      TestLogStoreIncrementalBackupForeignLocation: a backup directory
      holding only `storeTestForeignIdentity` fails the tick with
      `errBackupForeignFile`, naming IDENTITY, changing nothing.
    - Mutation (scratch copy, `-run` the identity, foreign-location and
      refuse tests): N12 KILLED (7 failures, both tick tests); N13 KILLED
      (3 failures: the two long rows at Line 165 and the S3 leaf at Line
      1196, which got `errNotABackup` instead).
    - CHANGELOG.md: the 128-column line rewrapped to 80; "until those
      files are moved".
    - Rationale corrected: `wr manager compact` is given
      `config.ManagerDBFile`, so the reason for no advice is that compact,
      export and read start no manager. Reworded in the `adviseStart` doc
      and the spec E2 amendment; the ruling is unchanged.
    - Spec: ragged lines reflowed (E2 "before this"/"amendment", E3
      "directory or", and the E4 lines after the amendment); E4 now states
      the 64-byte bound; E2 notes that a leftover `backup-identity.tmp`
      from an earlier build of this branch is not a store's, so is kept
      and named in a warning.
    - Gates: `-race -count 2` of TestLogStoreIncrementalBackupForeignLocation,
      TestLogStoreIncrementalBackupIdentity, TestStoreRefuseNotStoreBackup
      and TestStoreNotStoreDirectoryAdvice: ok, 0 DATA RACE. `go vet ./...`
      clean with all 5 tag sets. `golangci-lint run ./jobqueue/`: 0
      issues. cleanorder ran on the edited .go files. go.sum unchanged.
      No farmgate: the only product change is the `adviseStart` comment.

  Review (pass-4 A5 batch and isClosed doc): round 1 FAIL (N13, N12 test
  gaps; CHANGELOG wrap; compact rationale); round 2 made exactly those
  changes (N12, N13 KILLED), checked by the orchestrator; farmgate a5p4
  test/race/lint PASS on the product code.

- [x] Opening through a symlinked `dbFile` names the link's target, not
  `dbFile` as configured (spec 2d.2; develop named the configured path), in
  (a) `ErrDBUnreadable` from `readFileAt`/`hasTarMagic`
  (store_open.go ~284-302, store_convert.go ~1714, ~1758) for an
  unreadable linked regular file, and (b) `prepareStoreDir`'s
  `errStoreVersionTooNew`, `errStoreHistoryBolt` and `notStoreDirError`
  texts (store_open.go ~491-566), so a foreign linked directory's message
  names the target and then advises moving the link.
  - Source: spec-aware PR review pass 4, area A6.
  - Red: scratch `TestP4A6LinkedUnreadableFile` (error starts with the
    target's path) and `TestP4A6LinkedErrorsNameConfigured` (foreign-dir
    and too-new errors contain the target's path), FAIL.
  - Regression test: TestStoreOpenSymlinkedDBFileErrors
    (jobqueue/store_open_test.go, beside TestStoreOpenSymlinkedDBFile), a
    db file linked to a path in another directory. Leaves: a mode-000
    regular file at the target (ErrDBUnreadable starts "could not open the
    database <configured> ("; the errno in brackets still names the file
    it failed on); a target directory holding only `notes.txt`, for an
    open and for a wiping development open; a target holding only a
    foreign VERSION; a target whose VERSION is "wr-store 99", for an open,
    CompactDBFileStats and ReadStore; a store at the target holding
    history.bolt, for an open and CompactDBFileStats. Each asserts the
    whole message.
  - Red (before the fix): 8 failures. The unreadable file gave "could not
    open the database <target>/target.db (open ...: permission denied)";
    the foreign, wipe and foreign-VERSION leaves gave "<target> is not a
    store directory: it holds ..."; the too-new leaves (open, compact)
    gave "store <target> is format 99"; the history.bolt leaves (open,
    compact) gave "<target> holds history.bolt; convert the bbolt file
    kept beside it (target.db.bolt-pre-*)".
  - Approach: following `dbFileFormOf(dbFile, name)`, the functions that
    word these errors take the name to report separately from the path
    they read: `readFileAt`, `hasTarMagic`, `hasBoltMagic`,
    `hasSecondBoltMeta`, `boltMetaAt`, `isBoltFile`, `pendingConversion`
    (and a `name` field on `boltConversion` for `resume`), `convertBoltDB`,
    `prepareStoreDir`, `checkStoreVersion` (whose dir argument only named
    the store, so it is now name), `refuseHistoryBolt`, `createStoreDir`,
    `notStoreDirOr`, `refuseNotStoreDir`, `recoverLogStore` and
    `openBackedLogStore`. The open passes `cfg.configuredDBFile`
    (`openLogStoreFor`, `convertOnOpen`, `dbFileFormOf`, `wipeDevStore`);
    compact passes `cfg.configuredDBFile`, the path it was given, so it
    names the link; export and read (`openStoppedStore`) resolve no link
    and already name the path they were given (dbDir, dbDir); backup and
    restore probes of backup files pass the path twice. The history.bolt
    hint keeps develop's shape but names where the bbolt file really is:
    "<configured> holds history.bolt; convert the bbolt file kept beside
    <target> (<target base>.bolt-pre-*) again, after moving the store
    aside" (for an unlinked store the two paths are the same). Messages
    from inside a conversion about the files it moves (errBadConvertSource,
    errConvertDBFileTaken, errConvertKeptBoltGone) still name the real
    paths beside the target, as they must to be acted on.
  - Files: jobqueue/store_open.go, store_content.go, store_convert.go,
    store_recover.go, store_log.go, store_compact.go, store_export.go,
    store_wipe.go, store_backup.go, store_restore.go; tests
    store_open_test.go (new test), store_backup_identity_test.go,
    store_log_inspect_test.go, store_magic_test.go (signature updates).
  - Mutation (scratch copy under the scratchpad's cfgname/mut, `-run`
    TestStoreOpenSymlinkedDBFile|TestStoreOpenRefusesHistoryBolt|
    TestStoreNotStoreDirectoryAdvice|TestStoreMagic): readFileAt naming
    path, createStoreDir naming dir, notStoreDirOr naming dir,
    checkStoreVersion given dir, history.bolt naming dir, history.bolt's
    pre hint beside name, compact/wipe/open/convert passing the target as
    name: all 10 KILLED. `dbFileFormOf`'s `hasTarMagic(dbFile, name)` →
    `(dbFile, dbFile)` SURVIVED: unreachable, as an unreadable regular
    file always fails the conversion's bbolt probe first, which reads the
    same file; kept for consistency.
  - Gates: `-race -count 2` (CGO_ENABLED=1) of TestStoreOpen.*,
    TestStoreConvert.*, TestStoreLongConvertReportsProgress,
    TestStoreCompact.*, TestCompactRuns, TestStoreRestoreRemoves,
    TestStoreCorruptRestoredFromBackup,
    TestLogStoreIncrementalBackupAfterRestore,
    TestLogStoreRestoreAfterCrashMidSegmentPut, TestStoreDevWipe,
    TestExportStore, TestReadStore, TestStoreNotStoreDirectoryAdvice,
    TestLogStoreIncrementalBackupIdentity,
    TestLogStoreIncrementalBackupForeignLocation and
    TestStoreRefuseNotStoreBackup: ok (315s), 0 DATA RACE. `go vet ./...`
    clean with all 5 tag sets. cleanorder ran on every edited .go file.
    farmgate (runs/cfgname/summary.txt): test PASS (1376 passed, 26
    skipped, 37 packages), race PASS (1376 passed, 25 skipped), lint PASS
    (0 issues). go.sum unchanged.
  - Review round 1 (FAIL; product correct, swap mutants killed):
    - M15 survived (`createStoreDir`'s "has no VERSION" errStoreCorrupt
      naming dir). New leaf: a store at the target that lost its VERSION,
      with no backup; the open fails with exactly "store is corrupt:
      <configured> has no VERSION".
    - M12/M13 gaps. New leaves: an unreadable (mode 000) `.converting/SOURCE`
      beside the target (pendingConversion), and a `.converting/SOURCE`
      naming `<target base>.bolt-pre-dev` with a mode-000 regular file at
      the target (resume's isBoltFile); both fail with ErrDBUnreadable
      starting "could not open the database <configured> (".
    - Ruling applied: an unlinked store's history.bolt message is
      byte-identical to before. `refuseHistoryBolt` says "beside it" when
      name is dir (`besideWhat`), else "beside <target>".
      TestStoreOpenRefusesHistoryBolt now asserts the whole message.
    - ExportStore/ReadStore: `openStoppedStore` now resolves a linked dbDir
      with `resolveDBFile` after taking the lock beside it, as a manager
      start and compact do, and recovers the store there, naming dbDir; so
      the history.bolt hint points beside the target. The history.bolt
      leaf now also covers ExportStore and ReadStore.
    - `jobqueue/jobqueue_cwd` (untracked, not ignored, dated 2026-08-29):
      job working directories left by an old jobqueue_test run, not by
      this item's runs; removed.
    - Mutation (fresh scratch copy, `-run`
      TestStoreOpenSymlinkedDBFile|TestStoreOpenRefusesHistoryBolt|
      TestStoreNotStoreDirectoryAdvice|TestStoreMagic|TestExportStore|
      TestReadStore): M12, M13, M15 KILLED; also killed: export/read
      not resolving the link, `besideWhat` always the dir, `besideWhat`
      always "it".
    - Gates: `-race -count 2` (CGO_ENABLED=1) of TestStoreOpen.*,
      TestStoreConvert.*, TestStoreLongConvertReportsProgress,
      TestStoreCompact.*, TestCompactRuns, TestExportStore, TestReadStore
      and TestStoreNotStoreDirectoryAdvice: ok (284s), 0 DATA RACE.
      `go vet ./...` clean with all 5 tag sets; `golangci-lint run
      ./jobqueue/`: 0 issues; cleanorder ran on the edited .go files.
      farmgate (runs/cfgname2/summary.txt): test PASS (1376 passed, 26
      skipped, 37 packages), race PASS (1376 passed, 25 skipped). go.sum
      unchanged.
  - Review: round 1 FAIL (code correct, all swap mutants killed; M15/M12/
    M13 unasserted; unlinked history.bolt wording changed); round 2 made
    exactly those changes (M12/M13/M15 KILLED, unlinked wording restored,
    export/read resolve the link like start), checked by the orchestrator;
    farmgate cfgname2 test/race PASS.

- [x] Through a symlinked dbFile, four conversion errors still name the
  link's target (spec 2d.2): `validate`'s `checkDBSchemaVersion(c.dbFile,
  ...)`, `failed`'s `boltOpenErrorThatIsNotCorruption(err, c.source)`
  (ErrDBLocked/ErrDBUnreadable) and its two `bbolt database %s` messages
  (jobqueue/store_convert.go ~399, ~444-450). Develop named the configured
  path for ErrDBLocked and the schema error.
  - Source: spec-aware PR review pass 4, area A7.
  - Red: scratch `TestP4A7Symlink*` (too-new schema, zeroed root, held
    lock, unconvertible limit group; each through a link): the four errors
    name `.../target.db`, not the configured `.../queue.db`, FAIL.
  - Red (committed): four new leaves of
    `TestStoreOpenSymlinkedDBFileErrors` (jobqueue/store_open_test.go),
    each through a link, failed before the fix: the schema error, the
    zeroed-root errStoreCorrupt, the held-lock ErrDBLocked and the
    limit-group errBoltUnconvertible all named `.../target.db`, not
    `.../queue.db`.
  - Approach: the four sites name `c.name`, dbFile as configured. For
    `boltOpenErrorThatIsNotCorruption` a new `c.sourceName()` gives
    `c.name` while the bbolt file is at dbFile, and the kept pre name once
    step 3 has moved it there. A claimed error (ErrDBLocked or
    ErrDBUnreadable) is not abandoned, so the file stays at its pre name
    for the conversion to resume: that file is the one to unlock or fix.
    The two `bbolt database %s` messages name `c.name` in both cases,
    because abandon renames the file back to dbFile first. A fifth leaf
    pins the pre-name choice: a conversion that crashed after step 3, with
    its kept file held, fails with ErrDBLocked naming `target.db` + the
    pre suffix. Unlinked, `c.name == c.dbFile` (resolveDBFile returns a
    path that is not a link unchanged), so those messages are
    byte-identical. The inner errConvertSourceRead text still names the
    file bbolt read (the target), which is the read error's own detail.
  - Files: jobqueue/store_convert.go, jobqueue/store_open_test.go.
  - Mutants (scratch copy, each run against the symlink test): validate
    back to `c.dbFile`, claimed back to `c.source`, `sourceName` always
    `c.name`, corrupt message `c.dbFile`, unconvertible message
    `c.dbFile`: all 5 KILLED.
  - Gates: `CGO_ENABLED=1 go test -tags netgo -race -count 2 ./jobqueue
    -run 'TestStoreConvert|TestStoreOpen|TestStoreDowngraded'`: ok
    (364.5s).
    `go vet ./...` clean with all 5 tag sets; `golangci-lint run
    ./jobqueue/` (and with `--build-tags race`): 0 issues; cleanorder ran
    on both edited files. farmgate not run: the only product change is
    which path the messages name. go.sum unchanged.
  - Review: orchestrator read the diff (argument changes plus sourceName,
    which names the kept pre file once step 3 moved it there, where an
    unlock or fix is needed); 5 mutants KILLED; race/vet/lint clean.

- [x] `Serve` starts `waitStatsReporter` (new on this branch) before
  `startPriorStateRecovery`, and on that step's error returns without
  `bgCancel`, so the reporter goroutine and its ticker outlive the failed
  start until the parent ctx ends (jobqueue/server.go ~5700-5721).
  - Red (committed): `TestServeStopsStatsReporterWhenRecoveryCannotStart`
    (jobqueue/server_startup_test.go), with the new test seam
    `priorJobsDecodeHookForTest` making `decodePriorJobs` fail: before the
    fix, after Serve returned the error, one `waitStatsReporter` goroutine
    remained (`Expected '1' to be less than or equal to '0'`), FAIL.
  - Approach: ordering matters, as the reporter's `bgWG.Add` must come
    before `handleSignals` starts (a signal-driven shutdown waits on bgWG),
    so the reporter is not moved after recovery. Instead the error branch
    calls `s.stopBackgroundStartupTasks()` (bgCancel, then bgWG.Wait),
    which shutdown already uses; a later Stop calling it again is a no-op.
    Develop has no reporter; its order (sweep, createQueue, handleSignals,
    recovery) is unchanged. The test counts the goroutines running
    `(*Server).waitStatsReporter(` in a goroutine profile, as
    subscriptionDeliveryGoroutines does.
  - Files: jobqueue/server.go, jobqueue/server_startup_test.go.

- [x] `wrdev.sh prodsim` (and so the soak's `run.sh`, which passes
  `FIXTURE` as `WRDEV_PRODSIM_DB`) copies the fixture with `cp -f`
  (developers/wrdev.sh ~4397-4400), which refuses the store directory
  `add-storm-fixture` now writes, so a soak from a fresh fixture dies before
  the manager starts; wrdev.sh ~4346-4347 and developers/README.md:57 still
  say `<file>` and mention "freelist".
  - Source: spec-aware PR review pass 4, area A9.
  - Red: wrdev.sh 4387-4400 run verbatim with `WRDEV_PRODSIM_DB` a store
    directory: `cp: -r not specified; omitting directory`, `DIE: could
    not copy`. Re-run here: the copy block (wrdev.sh 4387-4401) extracted
    into a function with `cp -f` and a store directory fixture gave the same
    two lines.
  - Approach: `cp -RLf`, as add-storm-lsf and the pristine copies use, with
    a comment saying why. With `WRDEV_PRODSIM_DBDIR` set, `dbpath` is
    already `$WRDEV_PRODSIM_DBDIR/db`, the symlink's target, removed just
    before, so the copy lands there rather than through the link. The
    header comment says `<path>` and drops "freelist"; developers/README.md
    says `<path>` (it never mentioned freelist). soak/run.sh checks
    `FIXTURE` with `[ -r ]`, which a directory passes, and its README
    assumes no file, so neither needed a change.
  - Verify (no prodsim run): the extracted copy block against a scratch
    store directory (wal/ subdir plus a file) reached through a symlink:
    without DBDIR, `$PROD_RUN/db` is a real directory matching the store
    (`diff -r`); with DBDIR (and an old `db/` there), `$DBDIR/db` matches,
    `$PROD_RUN/db` links to it, no nested `db/db`; with DBDIR and no
    fixture, an empty `$DBDIR/db` is linked; a plain-file fixture copies
    byte-identical. `bash -n developers/wrdev.sh`: OK.
  - Files: developers/wrdev.sh, developers/README.md.
- [x] `ExportStore`/`ReadStore` (`openStoppedStore`) take the lock via
  `lockStore`, whose `unreadableOr` error tells the user to "start wr
  again", against the 2026-12-05 E2 amendment (only a manager start gives
  that advice); seen from `wr cloud deploy` and `soak/dbstart`.
  - Source: spec-aware PR review pass 4, area A9.
  - Red: scratch `TestP4A9ReadStoreLockErrorAdvice` (parent dir 0555):
    both errors end "...and start wr again", FAIL.
  - Red (committed): `TestStoreLockErrorAdvice`
    (jobqueue/store_open_test.go, beside
    `TestStoreNotStoreDirectoryAdvice`): a real stopped store whose parent
    is 0555 and whose lock file was removed; both leaves failed with
    `could not open the database .../store (open .../store.lock: permission
    denied); it has been left untouched, so resolve the reported problem
    and start wr again`. The parent is chmodded back to 0700 in a Reset
    registered before the chmod.
  - Approach: `openStoppedStore` takes the lock with `takeStoreLock`, as
    compaction does, so a lock-file error is the open's own (`open
    .../store.lock: permission denied`, wrapping os.ErrPermission) and
    ErrDBLocked is unchanged (both come from lockFailure). takeStoreLock's
    comment names export and read as users.
  - Files: jobqueue/store_export.go, jobqueue/store_open.go,
    jobqueue/store_open_test.go.
- [x] DEVELOPERS.md:8-12 says `make test` runs prodsim's tests, "the only
  ones there", but developers/speedjudge and developers/soak/dbstart have
  tests too.
  - Source: spec-aware PR review pass 4, area A9 (docs).
  - Red: none (docs). Checked: `make test` and `make race` run
    `go run ./cmd/wr-testsuite`, which lists packages with `go list ./...`
    and excludes only client, cmd, jobqueue, jobqueue/scheduler (own lanes)
    and, for race, cloud and queue; so the "other" lane runs
    developers/prodsim, developers/speedjudge and developers/soak/dbstart,
    the three developers packages with tests (fusestall and psinspect have
    none).
  - Approach: DEVELOPERS.md names `developers/speedjudge` beside prodsim
    among the Go commands, the soak helpers as `developers/soak/*/`, and
    says `make test` and `make race` run the tests of prodsim, speedjudge
    and `soak/dbstart`, the one soak helper with tests. developers/README.md
    said only prodsim and speedjudge have tests; it now adds soak/dbstart
    and `make race`, so the two files agree.
  - Files: DEVELOPERS.md, developers/README.md.
  - Gates (shared by the four items): `CGO_ENABLED=1 go test -race -tags
    netgo -count 2 ./jobqueue -run <names>` over
    TestServeStopsStatsReporterWhenRecoveryCannotStart,
    TestServeFailsCleanlyWhenPortTaken,
    TestServeOnFreshPortsReturnsOtherErrorsAtOnce,
    TestDepGranularityStartupPublishesAfterFailedRecovery,
    TestDepGranularityShutdownClosesServing, TestStoreLockErrorAdvice,
    TestStoreNotStoreDirectoryAdvice, TestExportStore, TestReadStore and
    TestStoreFoldIdleNoWriterLine: ok (18.2s). `go vet ./...` clean with
    netgo, +reliability, +reliability_repro, +both, +race. `go test
    ./developers/...`: ok (prodsim, soak/dbstart, speedjudge).
    `developers/soak/testdata/soakgate/run.sh`: PASS, 38 cases. cleanorder
    ran on the edited .go files (no change). farmgate (runs/p4batch/
    summary.txt): lint PASS (0 issues); test FAIL and race FAIL, NOT from
    this batch: `TestBoltOnlyTests` and `TestStoreInterface` fail because
    fc63718a added `bolt "go.etcd.io/bbolt"` to
    jobqueue/store_open_test.go (it is not in 1b464409), so that file now
    imports bbolt and is not on the allow-lists (reproduced locally, fails
    deterministically); race also failed
    `TestHistoryLimitQueryAllocationIndependentOfHistory` (15512 vs <13568
    bytes) with lint sharing farm22-ibackup01, which passed `-race -count 3`
    locally (load ~1). go.sum unchanged.
  - Follow-up (same batch): fc63718a's bbolt use is moved out of
    jobqueue/store_open_test.go. Its five symlink-conversion leaves (schema
    too new, damaged root, held lock, held kept pre file, unconvertible
    limit) are now `TestStoreConvertSymlinkedDBFileErrors` in
    jobqueue/store_convert_test.go, already the one file on both allow-
    lists, with the same "Given a db file that is a symbolic link" setup and
    every assertion unchanged; the `bolt` import is gone from
    store_open_test.go and the allow-lists are not widened.
    `TestBoltOnlyTests` and `TestStoreInterface` pass. Mutants of
    jobqueue/store_convert.go in a scratch source copy (git archive HEAD
    plus this tree's changes), run against the moved test: validate back
    to `c.dbFile`, claimed back to `c.source`, `sourceName` always
    `c.name`, the corrupt `bbolt database %s` message back to `c.dbFile`,
    the unconvertible one back to `c.dbFile`: all 5 KILLED; unmutated ok.
  - Incidental, not reproduced, not attributed:
    `TestHistoryLimitQueryAllocationIndependentOfHistory` failed once under
    farmgate race (15512 vs < 13568 bytes) on farm22-ibackup01 while lint
    shared the host. Load-matched A/B with `-race` binaries of A = HEAD
    fc63718a and B = this tree, interleaved A,B,A,B on farm22-wrstat01 (8
    CPUs) with 5 busy-loop spinners (exact PIDs, killed on exit; load
    5.4-8.5): the test alone `-count 5` twice each, A 0/10 and B 0/10
    failed; with the `TestServe*` tests first in the same process `-count
    3` twice each, A 0/6 and B 0/6 failed. The measurement is process-wide
    `TotalAlloc`, so other goroutines in the lane's process can inflate it;
    neither side fails under CPU load alone. Left unfixed here.
  - farmgate after the follow-up (runs/p4batch2/summary.txt): test PASS
    (1379 passed, 26 skipped, 37 packages), race PASS (1379 passed, 25
    skipped). Also: `go vet ./jobqueue` clean with all 5 tag sets,
    `golangci-lint run ./jobqueue/` (and `--build-tags race`): 0 issues,
    cleanorder (no change), `-race -count 2` of the moved test, the open
    symlink test, both bbolt guards and TestStoreLockErrorAdvice: ok.
    go.sum unchanged.

  Review (pass-4 A8/A9 batch, with the bbolt test move out of
  store_open_test.go): PASS after adding the root skip the reviewer asked
  for; reviewer mutants M1, M2b, M4-M6 KILLED; farmgate p4batch2 test/race
  PASS; the race-only allocation failure did not reproduce in a
  load-matched A/B (0/16 each side), recorded as incidental.

- [x] Live reads racing close (`readStd`, `readJobBodies`) check
  `isClosed` once, then can have their file closed under them by
  `closeFiles`, failing with "file already closed" instead of
  `errDBClosed`; history reads map this via `closedOr`
  (store_history_read.go ~985), the live reads added in 03b95513 do not.
  - Source: spec-aware PR review pass 5, area A1 (minor).
  - Red: scratch `TestP5A1LiveRead*` (8 goroutines reading while close
    runs, 200 rounds): 5 (readStd) and 14 (liveJob) errors not wrapping
    `errDBClosed`, e.g. `wal: read ... file already closed`, FAIL.
  - Deterministic red: no hook sat between `segmentFile` and the read on
    the live paths (`logSegmentFileHook` fires before the file is taken,
    where segmentFile already refuses), so `logFrameReadHook` is now also
    called by `readRecord` (readStd's path) and `readFrameJobBodies`
    (liveJob's), after `segmentFile` and before the read. New leaves in
    `TestLogStoreLiveReadsAfterClose` use `closeOnFrameRead` to run close
    (through `closeFiles`) in that window, then assert `liveJob` and
    `readStd` return exactly `errDBClosed` and leave no store file open.
    `ShouldEqual`, not `ShouldWrap`: readStd's second stream reaches
    segmentFile after close, so the pre-fix `errors.Join` already wraps
    errDBClosed and `ShouldWrap` would pass. Red before the fix (`go test
    -run TestLogStoreLiveReadsAfterClose`): line 2330 liveJob got `wal:
    read frame at 28: read .../00000001.wal: file already closed`; line
    2339 readStd got a joinError of `wal: read {File:1 Off:230 Idx:2}:
    ... file already closed` and `database closed`; FAIL.
  - Fix: `readJobBodies` returns `s.closedOr(err)` on a frame read error;
    `readStd` returns `s.closedOr(errors.Join(errs...))`. `closedOr` maps
    a non-nil error to `errDBClosed` only once `isClosed`, so an open
    store's real read error passes through; its doc now names live reads
    too. Added a leaf to `TestLogStoreRecoverMissingWAL`: with wal file 1
    deleted on an open store, `liveJob` fails wrapping `os.ErrNotExist`
    (the existing readStd leaf already guards that path).
  - Files: jobqueue/store_log.go, jobqueue/store_log_read.go,
    jobqueue/store_history_read.go (doc), jobqueue/store_log_test.go,
    jobqueue/store_checkpoint_test.go.
  - Mutants (scratch copy: git archive HEAD plus this diff), run against
    TestLogStoreLiveReadsAfterClose, TestHistoryQueriedWhileClosing,
    TestHistoryQueriesAfterClose and TestLogStoreRecoverMissingWAL:
    readStd without closedOr KILLED; readJobBodies without closedOr
    KILLED; closedOr never mapping KILLED; closedOr mapping every error
    even while open KILLED (readStd and the new liveJob leaf);
    readJobBodies always returning errDBClosed KILLED (new liveJob leaf).
    Unmutated ok.
  - Gates: `CGO_ENABLED=1 go test -race -tags netgo -count 3 ./jobqueue
    -run 'TestLogStoreLiveReadsAfterClose|Clos|TestHistory|
    TestLogStoreFrameRead|TestLogStoreStd'`: ok (295s); `-race -count 3`
    of TestLogStoreRecoverMissingWAL and TestLogStoreLiveReadsAfterClose
    after the last test edit: ok. `go vet ./jobqueue/` clean with netgo,
    +reliability, +reliability_repro, +both, +race. `golangci-lint run
    ./jobqueue/` (and `--build-tags race`): 0 issues. cleanorder (no
    change). farmgate (runs/closerace/summary.txt): test PASS (1379
    passed, 26 skipped, 37 packages), race PASS (1379 passed, 25
    skipped). go.sum unchanged.
  - Review: orchestrator read the diff (the reviewer's prescribed closedOr
    mapping, plus logFrameReadHook calls on the live read paths, nil in
    production); 5 mutants KILLED; farmgate closerace test/race PASS.

- [x] A read error (EIO, ESTALE) while loading the newest checkpoint is
  reported as damage: `loadCheckpoint` wraps every block-read error as
  `errStoreCorrupt` (store_checkpoint.go ~1109), and `readCheckpointTrailer`
  / `readCheckpointMeta` join read errors with `errCheckpointInvalid`
  (~207, ~932), so `newestCheckpoint` skips the checkpoint and ends in "no
  checkpoint ... has a valid trailer". `openDBFileForm` then restores the
  backup over a healthy store, losing every write since the backup, against
  the branch's own rule (`openErrorThatIsNotCorruption`: EIO/ESTALE are not
  evidence of damage) and develop's behaviour.
  - Source: spec-aware PR review pass 5, area A2.
  - Red: scratch `TestPRRP5A2CheckpointReadEIO` with a scratch wal read-fault
    seam (transient EIO on `.ckpt` reads): both leaves "recreated corrupt
    (?) db file ... from backup", the job added after the backup gone
    (`Expected length 2, was 1`), FAIL.
  - Red (committed test, before the fix): `go test -run
    TestStoreOpenCheckpointReadError` with the new wal read hook failing
    `.ckpt` frame reads of dbFile with EIO: all 3 leaves FAIL at "the open
    fails" (`Expected: nil`, got the open store). Each open "recreated
    corrupt (?) db file ... from backup file ...queue.db.bak", the error with
    the original being "store is corrupt: no checkpoint in ... has a valid
    trailer" (trailer and header leaves) and "store is corrupt: checkpoint
    00000003: wal: read frame at 56: read .../00000003.ckpt: input/output
    error" (blocks leaf).
  - Fix: a checkpoint is invalid or corrupt only on evidence of damage. The
    wal readers already tell the two apart: a frame cut short by the file's
    end (io.EOF / ErrUnexpectedEOF), a bad length or a CRC mismatch is
    `wal.ErrBadRef`, any other read error is returned wrapped as "wal: read
    ...". New `invalidIfDamaged` joins `errCheckpointInvalid` only to an
    error wrapping `wal.ErrBadRef`; `readCheckpointTrailer` and
    `readCheckpointMeta` use it, and the trailer's wrong length is its own
    `errCheckpointInvalid` check. `decodeCheckpointBlock` now marks damage
    itself: a record or backlog header that does not parse is
    `errStoreCorrupt` (via the existing `corruptAt`), as is a block read
    failing with `wal.ErrBadRef`; `loadCheckpoint` no longer wraps every
    error as `errStoreCorrupt`, only naming the checkpoint. A read error now
    leaves `openDBFileForm` through `unreadableOr` as `ErrDBUnreadable`
    wrapping the EIO, the store untouched. Spec Recovery step 2 amended
    (2026-12-05) to state the rule.
  - Sweep of the other open/recovery sites (no further mislabelling found):
    - wal replay (`walFileReplay.scan`, `replayFile`): `wal.Scan` returns a
      read error unchanged (`damageIsEnd` maps only EOF/ErrUnexpectedEOF to
      the end), and only a record that does not parse is wrapped
      `errStoreCorrupt`. Confirmed, as the reviewer said.
    - `settleWALEnd` / `walEndCorrupt` / `checkTornHeader`: corruption only
      from offsets and a non-zero byte; `io.ReadAll`'s error is returned
      as it is. `walHeader` / `readWALPrefix`: only EOF/ErrUnexpectedEOF are
      a short file; other errors returned as they are; corruption only from
      the length field or `ParseHeader`. `walValidEnd`: passes errors on.
    - `checkpointTrailerAt`: a stat or tail read error is returned as it is;
      only a short size, wrong magic or negative start is invalid.
      `newestCheckpoint` passes on any error not `errCheckpointInvalid`.
    - `loadHistory` / `loadHistIndex` / `readHistFooter(Of)` /
      `histFooterOffset` / `histFooterFills` / `readHistSection` /
      `readHistPosting` / `readHistFacetCluster` / `histIndex.record` /
      `blockRecords`: `errStoreCorrupt` only for `wal.ErrBadRef`, a bad
      trailer CRC or magic, a too-short file, a footer not ending at the
      trailer, or a parse failure; read errors returned as they are.
      `loadHistOpen` / `readFolds` / `lastFoldRaw`: `wal.ScanFrames` returns
      read errors; damage is the open segment's end, not corruption.
    - Backlog reads (`readBacklogBlock`, `firstBacklogPos`, `backlogOf`,
      `foldRead.backlogRecord`/`record`, `scanFile`), and the checkpoint
      merge (`eachInPrevious`, `eachInWAL`, `reduce`): run after open, and
      corruption only from parse errors, ErrBadRef-free end checks, or a
      short durable end; read errors pass through. `backlogOf` and
      `eachInPrevious` use the fixed trailer/meta readers, so a read error
      there no longer carries `errCheckpointInvalid` either.
    - VERSION / IDENTITY / backup-cuts reads (`prepareStoreDir`,
      `storeIdentity`, `readRecoveryCuts`): `os.ReadFile` errors returned
      as they are; corruption only from VERSION's content. `hasTarMagic` /
      `readFileAt` / `dbFileFormOf` already use `unreadableOr`. bbolt
      conversion (`boltConversion.failed`) routes through
      `boltOpenErrorThatIsNotCorruption`.
    - Restore-time reads (`restoreCorruptLogStore`, `prepareRestore`,
      `copyStoreBackup`, `fillRestoring`): an error there fails the restore
      with dbFile untouched; the recovery of `.restoring` now inherits the
      checkpoint fix. `collectFileRecords` (post-open `liveJobs`) wraps only
      a missing file.
  - Seam: `wal.SetTestReadHook(func(name string) error) (restore func())`,
    an `atomic.Pointer` nil by default, following `SetTestSyncHook`. `ReadAt`
    and `readFrameAt` (so `ReadFrame`, `ReadFrameInto`, `ReadRecords`) pass
    their reader through `hookedReaderAt`, which with no hook is one atomic
    load; with one it calls it with the file's name and, on an error,
    reads through `faultedReaderAt`, failing as `*os.File` does
    (`*fs.PathError{Op: "read"}`). Micro-benchmark of `readFrameAt` on a
    200-byte frame (scratch, -count 5 twice each): HEAD 2175-2240 ns/op,
    patched 2185-2297 ns/op, no measurable change (pread dominates).
  - Tests: `TestStoreOpenCheckpointReadError` (store_open_test.go), ported
    from the reviewer's scratch test: a closed store with 2 jobs, a
    checkpoint, and a backup directory holding 1; leaves fail with EIO the
    trailer read (every `.ckpt` read), the header read (2nd only) or the
    block reads (3rd on), of dbFile's checkpoints only, so the backup stays
    readable and a regression restores it. Each asserts the open returns no
    store and an error wrapping both `ErrDBUnreadable` and `syscall.EIO`,
    not `errStoreCorrupt`, no "corrupt" in its message, the parent holding
    only dbFile, the backup and the lock (no `.corrupt` or `.restoring`),
    the store and backup directories' identities (inode, size, mtime of
    every file) unchanged, and that an open with the hook gone has both
    jobs. Damage stays damage: `TestLogStoreRecoverCheckpointChoice` gains
    "has a trailer frame failing its CRC" and "has a header frame failing
    its CRC" (falls back to the previous checkpoint);
    `TestLogStoreRecoverCheckpointBlocks` gains block 1 replaced by a
    smaller valid block holding a record, or a backlog header, that does
    not parse (`errStoreCorrupt`). The existing torn-trailer, miscounted
    trailer, other-walFrom, no-valid-checkpoint and damaged-block leaves
    pass unchanged.
  - Mutants (scratch copy `<scratchpad>/eiofix/mut`: git archive HEAD plus
    this diff; run against TestStoreOpenCheckpointReadError,
    TestLogStoreRecoverCheckpointChoice, TestLogStoreRecoverCheckpointBlocks;
    unmutated ok): trailer read revert to `errors.Join(errCheckpointInvalid,
    err)` KILLED (read error test); header read revert KILLED (read error
    test); `loadCheckpoint` wrapping `errStoreCorrupt` again KILLED (read
    error test); `invalidIfDamaged` never joining KILLED (Choice, CRC
    leaves); `invalidIfDamaged` always joining KILLED (read error test);
    block ErrBadRef not wrapped KILLED (Blocks, damaged block);
    every block error wrapped `errStoreCorrupt` KILLED (read error test);
    `r.op` error not wrapped KILLED (Blocks, unparsable record); backlog
    header error not wrapped KILLED (Blocks, unparsable backlog header);
    trailer length check dropped KILLED (Choice, miscount); read hook
    ignoring its error KILLED (read error test). 11/11 KILLED.
  - Files: jobqueue/wal/scan.go, jobqueue/store_checkpoint.go,
    jobqueue/store_open_test.go, jobqueue/store_checkpoint_test.go,
    .docs/customdb/spec.md (Recovery step 2).
  - Gates: `CGO_ENABLED=1 go test -race -tags netgo -count 2 ./jobqueue/wal
    ./jobqueue -run 'Recover|Checkpoint|StoreOpen|Restore|History|Backup|
    ReadAt|ReadFrame'` (180 jobqueue tests): ok (943s), wal ok. `go test
    ./jobqueue/wal`: ok. `go vet ./jobqueue/...` clean with netgo,
    +reliability, +reliability_repro, +both, +race. `golangci-lint run
    ./jobqueue/...` (and `--build-tags race`): 0 issues, after replacing
    the new test's literal "queue.db" names (goconst) with names from cfg.
    cleanorder on every edited file (no change). farmgate
    (runs/eiofix/summary.txt): test PASS (1380 passed, 26 skipped, 37
    packages), race PASS (1380 passed, 25 skipped), lint PASS (0 issues).
    go.sum unchanged.
  - Review (first pass): FAIL on a test gap only, the fix judged correct.
    The read-error test injected only EIO, so 3 reviewer mutants that
    special-case EIO survived, each taking ESTALE (prod's NFS case) for
    damage: A `invalidIfDamaged` joining invalid unless EIO; B every block
    error but EIO wrapped `errStoreCorrupt`; C `loadCheckpoint` wrapping
    `errStoreCorrupt` unless EIO.
  - Follow-up (tests only): `TestStoreOpenCheckpointReadError` now runs
    {EIO, ESTALE} x {trailer, header, blocks} through
    `soCheckpointReadErrorUnreadable`; each leaf asserts the error wraps
    that errno and `ErrDBUnreadable` and not `errStoreCorrupt`, plus the
    untouched store and backup and the later 2-job open, as before. Ported
    the reviewer's 16 damage forms as table leaves, with helpers
    `checkpointTrailerStart`, `writeCheckpointAt` and
    `rewriteTrailerOffset` (store_checkpoint_test.go):
    `TestLogStoreRecoverCheckpointChoice` falls back to the previous
    checkpoint when the newest is empty, cut to half, has 0xff in place of
    its header, a header frame of length 0, longer than the file or over
    the frame limit, a block count larger than the file, or zeros in place
    of its trailer frame's header; `TestLogStoreRecoverCheckpointBlocks`
    gives `errStoreCorrupt` for block 1's offset past the end, over any
    file's size or 3 bytes before the end, and block 1 of length 0, over
    the limit, longer than the file, failing its CRC or of an unknown
    codec. The unparsable-record leaf now uses `writeCheckpointAt`.
  - Mutants (scratch copy `<scratchpad>/eiofix2/mut`, the reviewer's
    mut.py, same 3 tests): A KILLED, B KILLED, C KILLED (all by
    TestStoreOpenCheckpointReadError); H header ReadAt error returned raw
    KILLED and I trailer ReadAt error returned raw KILLED (Choice); J
    `newestCheckpoint` skipping any error KILLED (read error test); E
    trailer length `!=` to `<` SURVIVED, an equivalent mutant: the trailer
    frame starts where the count puts it, 8n+12 bytes before the file's
    end, so a longer frame whose CRC matched would end past the file and
    is already `wal.ErrBadRef`.
  - Follow-up gates: `-race -count 2` of TestStoreOpenCheckpointReadError,
    TestLogStoreRecoverCheckpointChoice and
    TestLogStoreRecoverCheckpointBlocks: ok. `go vet ./jobqueue/...` clean
    with all 5 tag sets. `golangci-lint run ./jobqueue/...` (and
    `--build-tags race`): 0 issues, after dropping 3 unused `mnd` nolint
    directives. cleanorder (no change). farmgate
    (runs/eiofix2/summary.txt): test PASS (1380 passed, 26 skipped, 37
    packages). go.sum
    unchanged.
  - Review: round 1 FAIL (fix correct; 16 damage forms still damage;
    EIO-only leaves let ESTALE mutants survive); round 2 test-only, as
    prescribed (EIO and ESTALE x trailer/header/blocks, 16 damage forms
    ported), checked by the orchestrator; farmgate eiofix test/race/lint
    and eiofix2 test PASS.

- [x] Test gap: `wal.SetTestReadHook` does not reach `wal.ScanFrames` (the
  open history segment's fold-frame scan) or `histFooterOffset`'s direct
  trailer `f.ReadAt`, so no test pins that a read error there leaves the
  store untouched rather than restoring (both are correct today; a scratch
  probe passed).
  - Source: spec-aware PR review pass 5, area A3 (test strength).
  - Red: `TestStoreOpenHistoryReadError` (store_open_test.go), 4 leaves
    {EIO, ESTALE} x {open segment `.hist.tmp` scan, sealed segment
    trailer}: the open-segment leaves opened the store (`result.s` not nil:
    the hook never reached `ScanFrames`); the trailer leaves (trailer magic
    damaged, so a read taken as content restores) went down the corrupt
    path and restored, the error naming the restored segment's footer read,
    not `ErrDBUnreadable`. FAIL.
  - Approach: `wal.SetTestReadHook` now also covers `ScanFrames` (its
    reader goes through `hookedReader`, a reader failing every Read with the
    hook's error when the reader has a hooked name) and any read through the
    newly exported `wal.HookedReaderAt`, which `histFooterOffset` now uses
    for its trailer `ReadAt`. Both are one atomic load and return the reader
    unchanged with no hook. No product logic changed (both paths were
    already correct). Each leaf asserts `ErrDBUnreadable` wrapping the
    errno, not `errStoreCorrupt`, the dir's names and store and backup
    `storeDirIdentity` untouched, then (trailer repaired) an open with both
    complete jobs. Fixture `closedLogStoreWithHistory`; helpers
    `damageHistTrailer`, `dirNames`.
  - Files: jobqueue/wal/scan.go, jobqueue/store_segment.go,
    jobqueue/store_open_test.go.
  - Mutants (`<scratchpad>/a5p5/mut.sh`, scratch copies of HEAD + diff):
    ScanFrames unhooked KILLED; trailer read error wrapped as
    `errStoreCorrupt` KILLED; `readFolds` dropping every scan error KILLED.
  - Gates (all four items together, uncommitted tree): `-race -count 2`
    of `./jobqueue/...` -run
    `TestLogStoreIncrementalBackup|Identity|Wipe|Restore|TestStoreOpen|`
    `TestStoreRefuseNotStoreBackup|Content|Export|CheckpointReadError|`
    `HistoryReadError|ReadError`: ok (jobqueue 229s, wal ok). `go vet
    ./...` clean with netgo, netgo+reliability, netgo+reliability_repro,
    netgo+reliability+reliability_repro and netgo+race.
    `golangci-lint run ./jobqueue/...` and `--build-tags race`: 0 issues
    (after fixing 2 goconst and a gocyclo in `copyStoreBackup`); fmt
    clean; cleanorder run on every edited .go file. farmgate
    (runs/a5p5/summary.txt): test PASS (1382 passed, 26 skipped, 37
    packages), race PASS (1382 passed, 25 skipped), lint PASS (0 issues).
    go.sum unchanged.
  - Observed, not changed: before the fix, the restore path's read error of
    the restored store (footer `ReadAt`) surfaced without
    `ErrDBUnreadable`. A probe showed a footer read error on the normal
    open path is `ErrDBUnreadable`, so only a read error after a restore
    is affected; reported to the caller for routing.

- [x] `dirTarget.list` (store_backup.go ~614) walks every subdirectory of a
  directory backup's location and returns the first read error, so an
  unreadable subdirectory no store writes (e.g. a mount point's root-owned
  `lost+found`) fails every first tick, every restore and opening a store
  at an absent dbFile ("open lost+found: permission denied"), though the
  tick and restore use only top-level names.
  - Source: spec-aware PR review pass 5, area A5.
  - Red: scratch `TestP5A5UnreadableForeignSubdir`: tick, restore and
    fresh open all fail with `open lost+found: permission denied`, FAIL.
  - Red (repo): `TestLogStoreIncrementalBackup` leaf "directory backup
    holds a subdirectory it cannot read, as a mount point's lost+found is"
    (chmod 0, `conveyUnlessRoot`, chmod back in `Reset`): reopened store's
    first tick, restore of a store whose VERSION is gone, and an open at
    the absent db file all failed `open lost+found: permission denied`.
    FAIL.
  - Approach: `dirTarget.list` reads only the top level (`os.ReadDir`):
    regular files as entries, and subdirectory names returned apart
    (`list() ([]backupEntry, []string, error)`; S3 returns none). Callers:
    the tick (`backupEntries` -> `readBackupAfresh`) names them in the
    existing warning, now "incremental backup left .tmp files and
    directories no store writes in the backup" (`dirs=[...]`), and in the
    started-again warning (`wipeOtherStoresBackup`); `copyStoreBackup`
    names them in the restore warning (now "files and directories",
    helper `warnRestoreSkipped`); `startAgainIfIdentityGone`,
    `backupContent` (S3 only) and `downloadStoreBackup` (test) ignore
    them. None needs nested names: `noteEntry` already skipped names with
    "/", restore copies only store names, content checks by whole name. A
    subdirectory no longer counts as a foreign name in the tick's
    `backupContentOf` (as an empty readable lost+found never did).
    `refuseNotStoreBackup` of a directory uses `storeDirContentAt`
    (top-level names, a subdirectory counts as foreign), unchanged.
    Wipe: `removeStoreDirFiles` keeps a subdirectory, by top-level name,
    and logs it; `removeOwned` only `RemoveAll`s path + its suffixes and
    bolt-pre siblings. Two existing assertions moved from the nested name
    `sub/notes` to `dirs=[sub]`.
  - Observed, not changed: `removeStoreDirFiles` `RemoveAll`s a
    subdirectory whose name is a store file's (say a directory named
    `00000001.wal`), deleting content wr did not write; reported to the
    caller for routing.
  - Files: jobqueue/store_backup.go, jobqueue/store_backup_tick.go,
    jobqueue/store_restore.go, jobqueue/store_open.go,
    jobqueue/store_content.go, jobqueue/jobqueue_test.go,
    jobqueue/store_backup_tick_test.go, jobqueue/store_open_test.go,
    jobqueue/store_backup_identity_test.go.
  - Mutants: subdirectory not recorded KILLED; subdirectory read (WalkDir
    behaviour) KILLED; warning only for .tmp files KILLED; tick dropping
    the dirs KILLED.
  - Gates (all four items together, uncommitted tree): `-race -count 2`
    of `./jobqueue/...` -run
    `TestLogStoreIncrementalBackup|Identity|Wipe|Restore|TestStoreOpen|`
    `TestStoreRefuseNotStoreBackup|Content|Export|CheckpointReadError|`
    `HistoryReadError|ReadError`: ok (jobqueue 229s, wal ok). `go vet
    ./...` clean with netgo, netgo+reliability, netgo+reliability_repro,
    netgo+reliability+reliability_repro and netgo+race.
    `golangci-lint run ./jobqueue/...` and `--build-tags race`: 0 issues
    (after fixing 2 goconst and a gocyclo in `copyStoreBackup`); fmt
    clean; cleanorder run on every edited .go file. farmgate
    (runs/a5p5/summary.txt): test PASS (1382 passed, 26 skipped, 37
    packages), race PASS (1382 passed, 25 skipped), lint PASS (0 issues).
    go.sum unchanged.
- [x] `ownedIn` (store_content.go ~300) turns a read error on VERSION or
  IDENTITY into "not a store's file", so a store's location with an
  unreadable IDENTITY (first tick cut short) is reported as foreign
  (errNotABackup / errNotStoreOrFile) instead of the read error; spec:
  failing to read IDENTITY never counts as another store's.
  - Source: spec-aware PR review pass 5, area A5.
  - Red: scratch `TestP5A5OwnedInSwallowsReadError` (valid IDENTITY,
    chmod 0): `refuseNotStoreBackup` wraps errNotABackup, FAIL.
  - Red (repo): `TestStoreRefuseNotStoreBackup` directory leaf "holding
    only a valid IDENTITY it cannot read" got errNotABackup;
    `TestStoreOpenUnreadable` "store directory holding {no VERSION, a
    VERSION of another program's} and a valid IDENTITY of mode 0": the open
    and the development wipe both failed with errNotStoreOrFile ("holds
    IDENTITY and none of a store's files"). 5 leaves FAIL. All under
    `conveyUnlessRoot`/`dbUnreadableSkipIfRoot` and runner/server mode
    guards.
  - Approach: `ownedIn` returns `(bool, error)` with the read error;
    `storeDirContentOf`'s callback returns `(bool, error)` and it returns
    the first error; `storeDirContentAt` and `backupContentOf` (callback
    never fails) return it. Callers: `createStoreDir` and `notStoreDirOr`
    (the restore refusal of a VERSION naming no store format) on the open
    path surface `ErrDBUnreadable` wrapping EACCES (tested);
    `refuseNotStoreDir` fails the dev wipe of dbFile with the read error
    (established: a dbFile it cannot wipe fails the wipe; tested);
    `refuseNotStoreBackup` returns it, so the dev wipe of a backup logs it
    at warn and leaves the backup (established for that path; unit-tested
    at `refuseNotStoreBackup`); the tick's `checkBackupFiles` propagates
    `backupContentOf`'s (always nil) error.
  - Files: jobqueue/store_content.go, jobqueue/store_backup_tick.go,
    jobqueue/store_open_test.go, jobqueue/store_wipe_test.go.
  - Mutants: `ownedIn` swallowing the error KILLED; `storeDirContentOf`
    skipping an erroring name KILLED.
  - Gates (all four items together, uncommitted tree): `-race -count 2`
    of `./jobqueue/...` -run
    `TestLogStoreIncrementalBackup|Identity|Wipe|Restore|TestStoreOpen|`
    `TestStoreRefuseNotStoreBackup|Content|Export|CheckpointReadError|`
    `HistoryReadError|ReadError`: ok (jobqueue 229s, wal ok). `go vet
    ./...` clean with netgo, netgo+reliability, netgo+reliability_repro,
    netgo+reliability+reliability_repro and netgo+race.
    `golangci-lint run ./jobqueue/...` and `--build-tags race`: 0 issues
    (after fixing 2 goconst and a gocyclo in `copyStoreBackup`); fmt
    clean; cleanorder run on every edited .go file. farmgate
    (runs/a5p5/summary.txt): test PASS (1382 passed, 26 skipped, 37
    packages), race PASS (1382 passed, 25 skipped), lint PASS (0 issues).
    go.sum unchanged.
- [x] S3 downloads into the store directory (`readBackupFile` via
  `downloadBackupFile(..., s.dir)`, and `moveAside(s.dir)`) leave minio's
  staging `<sha>.part.minio` there if the manager is killed mid-download;
  no store name matches it, so recovery and the wipe keep it and a dev wipe
  then refuses the store directory, and a damaged store holding it is
  refused restore.
  - Source: spec-aware PR review pass 5, area A5.
  - Red: scratch `TestP5A5MinioPartLeftInStoreDir` (planted part file):
    kept on reopen; wiping open refused "holds ....part.minio", FAIL.
  - Red (repo): `TestLogStoreIncrementalBackupS3DownloadKilled`: a
    converted store's two ticks against the fake S3 download the bbolt
    object, its `.bolt-pre-` copy, VERSION and IDENTITY; the fake now
    records each part file it stages (`stagedParts`), and the test plants
    a file at every one, as a kill mid-download leaves it. Recovery kept
    them, the dev wipe refused "holds <sha>.part.minio", and a store
    missing VERSION was refused restore (errDamagedStoreHoldsForeign).
    3 leaves FAIL.
  - Approach: per-download staging directory with a store-owned name,
    `backup-stage.tmp`, in the store's directory (same filesystem; no
    move needed). `logStore.inBackupStage` `RemoveAll`s then makes it,
    runs the download(s) in it, then `RemoveAll`s it; `readBackupFile`
    and `backupEntries`' `moveAside` both go through it. The name is in
    `isStoreTmpName`, so content checks treat it as a store's leftover,
    the wipe (`removeStoreDirFiles`) and `refuseRestoringOverForeign`
    accept it, and `removeTmpFiles` `RemoveAll`s it (only that name; other
    store .tmp names stay `os.Remove`). After a SIGKILL at any point the
    store dir holds at most `backup-stage.tmp/` with what minio staged.
    The test also asserts the ticks leave only store files.
  - Docs: spec Recovery step 1 and E2 amended 2026-12-05 (pass 5, A5);
    DEVELOPERS.md on-disk table row `backup-stage.tmp/`.
  - Files: jobqueue/store_backup_tick.go, jobqueue/store_content.go,
    jobqueue/store_recover.go, jobqueue/store_backup_tick_test.go,
    jobqueue/store_wipe_test.go, .docs/customdb/spec.md, DEVELOPERS.md.
  - Mutants: VERSION/IDENTITY downloaded into the store dir KILLED;
    `moveAside(s.dir)` KILLED; recovery not removing the stage KILLED;
    name not in `isStoreTmpName` KILLED; stage not removed after a
    download KILLED.
  - Gates (all four items together, uncommitted tree): `-race -count 2`
    of `./jobqueue/...` -run
    `TestLogStoreIncrementalBackup|Identity|Wipe|Restore|TestStoreOpen|`
    `TestStoreRefuseNotStoreBackup|Content|Export|CheckpointReadError|`
    `HistoryReadError|ReadError`: ok (jobqueue 229s, wal ok). `go vet
    ./...` clean with netgo, netgo+reliability, netgo+reliability_repro,
    netgo+reliability+reliability_repro and netgo+race.
    `golangci-lint run ./jobqueue/...` and `--build-tags race`: 0 issues
    (after fixing 2 goconst and a gocyclo in `copyStoreBackup`); fmt
    clean; cleanorder run on every edited .go file. farmgate
    (runs/a5p5/summary.txt): test PASS (1382 passed, 26 skipped, 37
    packages), race PASS (1382 passed, 25 skipped), lint PASS (0 issues).
    go.sum unchanged.

- [x] The dev wipe's `removeStoreDirFiles` `RemoveAll`s a subdirectory
  whose name matches a store file's (e.g. a directory named
  `00000001.wal`), deleting content wr did not write; and a read error on
  the restored store's footer during restore comes back without
  `ErrDBUnreadable`.
  - Source: implementor of the pass-5 A5 batch (incidental).
  - Part 1, directories named as store files. Red (repo):
    `TestStoreDevWipe` leaf "with directories named as a store's files"
    (`00000001.wal/` and `VERSION.tmp/` holding precious.txt in the db and
    backup dirs, plus `backup-stage.tmp/x.part.minio`): the wipe
    `RemoveAll`ed them and made a new store (err nil, expected
    errNotStoreOrFile). The same name-only check sat in recovery and the
    restore refusal: new `TestStoreOpenKeepsDirectoriesNamedAsStoreFiles`
    (`VERSION.tmp/` holding a file, empty `IDENTITY.tmp/`): recovery failed
    the open (`os.Remove` ENOTEMPTY; an empty one it removed), and a
    damaged store holding them was restored over (red shown by mutants
    m5a/m5b below, which restore exactly the pre-fix checks).
  - Approach: one rule, a store writes no directory but `backup-stage.tmp`.
    `storeDirEntryName` gives a directory's name a trailing "/" (except
    the stage), so `storeDirContentAt` names it as not a store's;
    `isStoreWrittenEntry` uses it, and `removeStoreDirFiles` (dev wipe of
    the db dir and of a directory backup) and `refuseRestoringOverForeign`
    use that; recovery's `removeTmpFiles` (loop body extracted to
    `removeTmpEntry` for gocyclo) leaves a directory with a store .tmp name,
    warning of it as a foreign .tmp. The kept-files warning names the
    directories. Existing assertion "it holds sub and" now "it holds sub/
    and".
  - S3 check: `removeStoreObjects` matches whole names relative to
    `<key>/`, so nested keys (`sub/VERSION`, `00000001.wal/x`) are kept and
    a folder marker is deleted only when nothing was kept: already safe.
    Found the same defect for E1's kept bbolt files: locally
    `boltPreSiblings` returned directories named `<db>.bolt-pre-*`, which
    `removeOwned` `RemoveAll`ed, and on S3 `removeUnder(<key>.bolt-pre-)`
    descended into deeper prefixes. Red: `TestStoreDevWipe` leaves (local
    `<db>.bolt-pre-v0.38.0/precious.txt` deleted; S3
    `<key>.bolt-pre-v0.38.0/precious.txt` deleted). Fixed: siblings skip
    directories; `removeBoltPres` deletes only objects with no "/" after
    the prefix (replaces `removeUnder`).
  - Part 2, restore read error. Red (repo):
    `TestStoreOpenHistoryReadError` new leaves (EIO, ESTALE) via
    `soRestoredHistoryReadErrorUnreadable`: a store without VERSION, so
    restored, with every read of `.restoring/00000001.hist` failing, gave
    "store is corrupt ... has no VERSION\nhistory segment 00000001: read
    ...: input/output error" without `ErrDBUnreadable`. FAIL.
  - Approach: the wrapping was lost in `restoreLogStore`, which returned
    `prepareRestore`'s error (the copy, or `openLogStore` of `.restoring`)
    raw to its three callers (`restoreCorruptLogStore`, which joins it with
    the damage, `openMissingLogStore` and `openSelfContainedLogStore`). It
    now returns `unreadableOr(err, cfg.configuredDBFile)` for a
    `prepareRestore` failure (dbFile is untouched then); a
    `replaceWithRestored` failure is left as it was, as dbFile may already
    be set aside. The leaf asserts ErrDBUnreadable and the errno, the dir's
    names, store and backup `storeDirIdentity` untouched, then a clean
    restore with both complete jobs.
  - Docs: spec E2 amendment 2026-12-05 (pass 5, incidental).
  - Files: jobqueue/store_content.go, jobqueue/store_wipe.go,
    jobqueue/store_restore.go, jobqueue/store_recover.go,
    jobqueue/store_backup.go, jobqueue/store_open_test.go,
    jobqueue/store_wipe_test.go, .docs/customdb/spec.md.
  - Mutants (scratch copies, `<scratchpad>/a5p5b/mut.sh`): removeTmpFiles
    removing a dir with a store .tmp name KILLED (m5a, re-run after the
    refactor); restore refusal by name only KILLED (m5b); wipe by name only
    KILLED (m5c); no "/" for directories in the content check KILLED (m5d);
    bolt-pre siblings including directories KILLED (m6a); S3 bolt-pre
    descending KILLED (m6b); restore error unwrapped KILLED (m7a).
  - Gates: `-race -count 2` of `./jobqueue/...` -run
    `TestLogStoreIncrementalBackup|Identity|Wipe|Restore|TestStoreOpen|`
    `TestStoreRefuseNotStoreBackup|Content|Export|CheckpointReadError|`
    `HistoryReadError|ReadError|Recover`: ok (jobqueue 314s). `go vet
    ./...` clean with all 5 tag sets. `golangci-lint run ./jobqueue/...`
    and `--build-tags race`: 0 issues (after 2 prealloc and a gocyclo in
    `removeTmpFiles`); fmt clean; cleanorder on every edited .go file.
    farmgate (runs/a5p5b/summary.txt): test PASS (1383 passed, 26
    skipped, 37 packages), race PASS (1383 passed, 25 skipped). go.sum
    unchanged.
  - Review round 1 FAIL, fixed:
    - Regression (blocking): with `dirTarget.list` returning subdirectories
      apart, the tick's `backupContentOf` no longer saw them, so a location
      holding only a user's non-empty subdirectory (`data/precious.txt`)
      was adopted, against E4. Red: `TestLogStoreIncrementalBackup` leaf
      "backup directory came to hold only a subdirectory of files no store
      writes": tick returned nil. Fix: `checkBackupFiles(entries, dirs)`
      passes `read.dirs` to `backupContentOf(entries, dirs, files)`, which
      names them with a trailing "/" (as `storeDirEntryName` does); S3's
      `backupContent` passes nil. Lost+found leaf still passes (the
      backup's files make it a store's).
    - Ruling (blocking): the `backup-stage.tmp` exception applied
      everywhere, so the dev wipe of a directory backup `RemoveAll`ed a
      user's `backup-stage.tmp/`. Red: `TestStoreDevWipe` leaf "a directory
      in the backup directory named as the backup stage": precious.txt
      deleted. Fix: `backupStageName` left `isStoreTmpName`;
      `storeDirEntryName` now adds "/" to every directory; new
      `isBackupStage(entry)` is checked only in store-directory contexts:
      `storeDirContentAt` (now `dirContentAt(dir, true)`; the directory
      backup's `backupContent` uses `dirContentAt(path, false)`),
      `removeOwned`/`removeStoreFiles`/`removeStoreDirFiles` (new
      `storeDir` parameter: true for the dev wipe of dbFile, false for
      `dirTarget.removeAll`), `refuseRestoringOverForeign` and
      `removeTmpEntry`. A regular file named `backup-stage.tmp` is now a
      foreign .tmp everywhere. Extra leaf: `TestStoreRefuseNotStoreBackup`
      directory backup holding only `backup-stage.tmp/` is refused naming
      `backup-stage.tmp/`.
    - Test gaps: R4 `TestStoreRefuseNotStoreBackup` directory leaves now
      cover VERSION and IDENTITY at mode 0 (fs.ErrPermission, not
      errNotABackup; `conveyUnlessRoot`); R6 `TestStoreOpenRestore` leaf
      with only a subdirectory besides the store's files (restore warning
      `dirs=[sub]`); R7 `TestLogStoreIncrementalBackupIdentity` leaf with
      only `sub/notes` (started-again warning `dirs=[sub]`); R8
      `TestLogStoreIncrementalBackup` leaf: stage dir planted after
      recovery, then an S3 tick reading VERSION/IDENTITY succeeds and
      leaves no stage.
    - Spec: pass 5 A5 amendment now says the stage is the store's leftover
      only in the store's directory; incidental amendment adds the tick's
      judging of subdirectories; Recovery step 1 notes other directories
      are left. DEVELOPERS.md row says the stage is only in the store's
      directory.
    - Mutants (scratch copies, `<scratchpad>/a5p5c/mut.sh`), each killed by
      its intended leaf: f1 dirs not passed to `backupContentOf` KILLED
      (TestLogStoreIncrementalBackup); f2a wipe exempting the stage in a
      backup KILLED (TestStoreDevWipe); f2b content check skipping the
      stage in a backup KILLED (TestStoreRefuseNotStoreBackup); R4 KILLED;
      R6 KILLED (TestStoreOpenRestore); R7 KILLED
      (TestLogStoreIncrementalBackupIdentity); R8 KILLED
      (TestLogStoreIncrementalBackup).
    - Gates: targeted `-race -count 2` (same pattern as above, with
      Recover): ok (jobqueue 323s). `go vet ./...` clean with all 5 tag
      sets. `golangci-lint run ./jobqueue/...` and `--build-tags race`: 0
      issues (after a goconst: `validVersion` in
      TestStoreRefuseNotStoreBackup); fmt clean; cleanorder on every edited
      .go file. farmgate (runs/a5p5c/summary.txt): test PASS (1383 passed,
      26 skipped, 37 packages), race PASS (1383 passed, 25 skipped). go.sum
      unchanged.
  - Review round 2 FAIL, fixed:
    - B1 (blocking): `inBackupStage` `RemoveAll`ed whatever was at
      `backup-stage.tmp`, so a user's regular file (or symlink) of that name,
      which recovery keeps as a foreign .tmp, was deleted by the next tick
      reading VERSION/IDENTITY. Red: `TestLogStoreIncrementalBackup` leaf (S3
      backup, regular file `backup-stage.tmp` holding "precious" planted
      before reopen): tick returned nil and deleted it. Fix: `Lstat` first;
      absent is fine, a real directory is `RemoveAll`ed, anything else is the
      new `errBackupStageTaken`, naming the path, with the file left.
    - B2: M27 (`isBackupStage` without `IsDir`) survived. The rewritten
      `TestStoreOpenKeepsDirectoriesNamedAsStoreFiles` now also plants a
      regular file `backup-stage.tmp` in the db dir and asserts recovery
      keeps it (content intact) and names it in the foreign-.tmp warning,
      the dev wipe keeps it, and a damaged store holding it is refused with
      errDamagedStoreHoldsForeign.
    - N1: `removeOtherHistTmps` and `removeConvertSource` removed by name
      alone. Red: the same test, run for empty and non-empty
      `00000005.hist.tmp/` and `SOURCE/` (with `VERSION.tmp/`): recovery
      failed with "remove .../SOURCE: directory not empty" (non-empty) and
      deleted the empty `00000005.hist.tmp/`. Fix: both act on regular files
      only (`removeConvertSource` via `Lstat`); `removeTmpEntry` now deletes
      only regular files (a directory or symlink with a .tmp name is
      foreign) and reports a non-regular `SOURCE` as foreign, so recovery's
      warning names it. Warning text now "recovery left .tmp files and
      directories no store writes in the store directory".
    - N2: `TestStoreOpenDirectoryWithoutVersion` leaf: a db dir holding only
      `backup-stage.tmp/x.part.minio` opens as a new store and the stage is
      removed (kills M4).
    - Spec: Recovery step 1 (only regular files are deleted; a directory or
      symlink with a .tmp name, or named SOURCE, is left and warned of),
      A5 amendment (anything but a directory at the stage name fails a tick
      needing it), incidental amendment (recovery deletes only regular
      files).
    - Mutants (scratch copies, `<scratchpad>/a5p5d/mut.sh`): M27 KILLED
      (TestLogStoreIncrementalBackup, TestStoreOpenKeepsDirectoriesNamed...);
      M4 KILLED (TestStoreOpenDirectoryWithoutVersion); B1 non-directory
      check dropped KILLED (TestLogStoreIncrementalBackup); N1
      `removeOtherHistTmps` without the regular check KILLED;
      `removeConvertSource` without it KILLED; `removeTmpEntry` without the
      non-regular case KILLED; SOURCE not reported foreign KILLED (last four
      by TestStoreOpenKeepsDirectoriesNamedAsStoreFiles). Two mutants first
      failed to build (unused variable) and were rewritten to compile
      before counting.
    - Gates: targeted `-race -count 2` (same pattern, with Recover): ok
      (jobqueue 313s). `go vet ./...` clean with all 5 tag sets.
      `golangci-lint run ./jobqueue/...` and `--build-tags race`: 0 issues;
      fmt clean; cleanorder on every edited .go file. farmgate
      (runs/a5p5d/summary.txt): test PASS (1383 passed, 26 skipped, 37
      packages), race PASS (1383 passed, 25 skipped). go.sum unchanged.

  Review (pass-5 A5 batch and read-hook gap): round 1 FAIL (tick adopted
  a subdirectory-only location; stage exempt in backups), round 2 FAIL
  (inBackupStage RemoveAll of a user file; M27; name-only removals of
  hist.tmp/SOURCE directories); round 3 made exactly the prescribed
  changes, checked by the orchestrator; all mutants KILLED; farmgate a5p5d
  test/race PASS.

- [x] A store holding `history.bolt` whose VERSION names no format is
  restored from backup, deleting `history.bolt`, instead of refused:
  `prepareStoreDir` (store_open.go ~494-502) joins `refuseHistoryBolt`'s
  error to `checkStoreVersion`'s errStoreCorrupt, and `openDBFileForm`
  tests errStoreCorrupt first.
  - Source: spec-aware PR review pass 5, area A6 (low).
  - Red: scratch `TestA6ProbeHistoryBoltDamagedVersion`: open succeeds,
    "recreated corrupt (?) db file ... holds history.bolt; convert ...",
    history.bolt gone, FAIL.
  - Red (ported): new leaf of `TestStoreOpenRefusesHistoryBolt` (VERSION
    "wr-store x\n" written into the store holding history.bolt, backup
    directory present; `openStoreBounded`): FAIL at the first assertion,
    `So(result.s, ShouldBeNil)` got an open store (restored from backup).
    The leaf also asserts the error wraps errStoreHistoryBolt and not
    errStoreCorrupt, a blank restore message, the store directory
    (history.bolt and damaged VERSION) and the backup directory unchanged,
    and no restore leftovers.
  - Fix: `prepareStoreDir` now calls the new `historyBoltOr`, which returns
    `refuseHistoryBolt`'s error alone in place of the VERSION check's when
    there is one, instead of `errors.Join`ing them, so a damaged VERSION's
    errStoreCorrupt never reaches `openDBFileForm`'s restore branch. An
    Lstat error on history.bolt now also wins, so an unreadable store
    directory is refused rather than restored over. The other
    errStoreCorrupt branches checked: `openLogStoreAt` tests it on
    `convertOnOpen`'s error, which comes only from validating a bbolt
    source, not from a store directory; `openDBFileForm`'s second test
    receives `prepareStoreDir`'s error through `recoverLogStore`, its only
    caller, so it is covered by the fix; `isStoreVersion` only classifies
    VERSION content and never restores.
  - Files: jobqueue/store_open.go, jobqueue/store_open_test.go.
  - Mutants (scratch copy `<scratchpad>/hbolt/mut`, removed): original
    `errors.Join(err, refuseHistoryBolt(...))` KILLED; `historyBoltOr`
    returning `errors.Join(refusal, err)` KILLED; refusal only when the
    VERSION check passed KILLED; history.bolt check skipped for
    errStoreCorrupt KILLED (all by `TestStoreOpenRefusesHistoryBolt`).
  - Gates: `-race -count 2` (CGO_ENABLED=1) of `./jobqueue -run
    'TestStoreConvert|TestStoreOpen|TestStoreDowngraded|Restore|TestStoreNotStore|TestStoreRefuse|Recover'`:
    ok (418.6s). `go vet ./...` clean with all 5 tag sets.
    `golangci-lint fmt --diff` clean; `golangci-lint run ./jobqueue/...`
    and `--build-tags race`: 0 issues; cleanorder on both edited .go
    files (no change). farmgate (runs/hbolt/summary.txt): test PASS (1383
    passed, 26 skipped, 37 packages), race PASS (1383 passed, 25 skipped).
    go.sum unchanged.
  - Review: orchestrator read the fix (the refusal replaces, not joins,
    the VERSION error); 4 mutants KILLED; farmgate hbolt test/race PASS.

- [x] A read error on the bbolt source during conversion (EIO, ESTALE,
  EISDIR on bbolt's meta-page read) is taken for corruption: bbolt v1.4.3's
  `getPageSize` drops the ReadAt error and returns `ErrInvalid`, so
  `openBoltSource` (store_convert.go ~1198) reports "invalid database",
  `failed` cannot claim it, the conversion is abandoned (kept pre file
  renamed back, `.converting`/SOURCE removed) and the store is restored
  from backup, which deletes the only copy of the database on a transient
  error; `checkKeptBolt` only Lstats the pre file, accepting a directory.
  - Source: spec-aware PR review pass 5, area A7.
  - Red: scratch `TestP5A7KeptPreReadError[WithBackup]` (crash at
    `convertAtRenamed`, a directory at the pre name): "store is corrupt:
    ... invalid database", `.converting` removed; with a backup, the open
    restores and deletes the kept source, FAIL.
  - Red (ported, `TestStoreConvert`, six new leaves, fix absent):
    - "when a directory is at the pre name of a conversion that crashed
      after step 3" (the probes, with and without a store backup): without,
      "store is corrupt: ... queue.db.bolt-pre-dev: invalid database", FAIL
      at `ShouldWrap ErrDBUnreadable`; with, the directory was renamed back
      to dbFile and the restore refused only because it held a file ("the
      damaged store holds a file no store writes ... (the damage: store is
      corrupt: ... invalid database)"), FAIL.
    - "when reading its first meta page / the last place bbolt looks for
      its second meta page fails with EIO as step 4 opens the bbolt file"
      (with and without a backup): without, "invalid database", FAIL;
      with, the open returned a store restored from the backup over the
      only copy (`So(s, ShouldBeNil)` got a store), FAIL.
    - `TestStoreOpenRestore` "and an old bbolt backup whose first meta page
      fails to read with EIO" (red under mutant M1, the re-read removed):
      the error did not wrap ErrDBUnreadable, FAIL.
  - Fault injection: EIO cannot be put into bbolt's own reads of a regular
    file without FUSE or root, so the chosen seam is a nil-by-default test
    hook, `boltSourceReadHook`, called by `readBoltPageAt` (the re-read
    path) before each read; an error it returns is that read's. bbolt's
    side of the fault is made real: a convert hook at `convertAtRenamed`
    (after step 0 validated the file, so it is step 4's second open that
    meets it) zeroes the kept file's two meta pages, so bbolt genuinely
    returns ErrInvalid, as it does when its reads fail. The leaves then
    assert two starts fail with ErrDBUnreadable wrapping EIO (the second
    meeting it in step 0 of the resume), nothing beside dbFile renamed or
    removed, SOURCE naming the pre name, any backup unchanged; then the
    hook is cleared and the pristine bytes copied back and the next start
    converts (`convertedAnswers` equals bbolt's, `soConvertedToSegments`,
    kept file's sha unchanged). The restore leaf does the same to an old
    bbolt backup (page 0 zeroed, page 1's checksum flipped, so
    `hasBoltMagic` still takes it for bbolt while bbolt returns
    ErrInvalid) and asserts the corrupt store, the backup and no
    `.restoring` are left, then a restore once the read succeeds.
  - Fix:
    - `openBoltSource`: on `berrors.ErrInvalid` it calls the new
      `rereadBoltPageSize`, which makes the reads bbolt v1.4.3's
      `getPageSize` makes (0x1000 bytes at 0; Stat; 0x1000 bytes at each
      1KiB<<i, i<=14, while < size-1KiB), treating EOF as bbolt does, and
      returns the first error. That error replaces ErrInvalid inside
      errConvertSourceRead, so `failed` -> `boltOpenErrorThatIsNotCorruption`
      claims EIO/ESTALE/EISDIR/... as ErrDBUnreadable and nothing is
      abandoned or restored. When every read succeeds ErrInvalid stands
      and is corruption, as before (existing corrupt-source leaves pass).
    - `checkKeptBolt`: the pre name must hold a regular file (Lstat);
      anything else returns the new `keptBoltNotRegular`'s ErrDBUnreadable
      wrapping `errConvertKeptBoltNotRegular` (and EISDIR for a
      directory), naming SOURCE and saying to move it away and put the
      bbolt file back, before step 0, renaming and restoring nothing. A
      symlink at the pre name is refused too (bbolt would open through it
      and abandon would rename the link to dbFile); by reading, not
      tested, a FIFO there would have blocked bbolt's open.
  - Other bbolt opens checked: `openBoltSource` is the only production
    `bolt.Open` on the branch, used by step 0 (`boltSourceSchema`), step 4
    (`buildStoreFromBolt`) and the restore of an old bbolt backup
    (`fillFromFile` -> `buildStoreFromBolt`), so all three get the rule.
    `boltOpenErrorThatIsNotCorruption`'s only caller is `failed`. The
    restore path never deleted anything on this error (a failed restore
    leaves dbFile and the backup), but now reports ErrDBUnreadable rather
    than "invalid database". `hasBoltMagic`/`hasSecondBoltMeta` already
    surface read errors via `readFileAt`.
  - Develop had the same weakness: develop's `initDB` (jobqueue/db.go
    ~1496 at origin/develop d1a4b6d7) passes bolt.Open's error to
    `openErrorThatIsNotCorruption`, which does not claim ErrInvalid, so a
    transient EIO/ESTALE on dbFile's meta-page reads restored from backup
    over the live bbolt file there too. Not fixed on develop; the branch
    no longer does it.
  - Follow-up ruling (coordinator, 2026-12-05): any non-EOF re-read error
    is an I/O failure, ErrDBUnreadable whatever its errno; the change is
    limited to the re-read, not `openErrorThatIsNotCorruption`'s list.
    - Red: new leaf "when reading its first meta page fails with
      connection timed out as step 4 opens the bbolt file" (with and
      without a backup; ETIMEDOUT is not in the list): without, "store is
      corrupt: ... read ...bolt-pre-dev: connection timed out", FAIL at
      `ShouldWrap ErrDBUnreadable`; with, the store was restored from the
      backup over the kept file (`So(s, ShouldBeNil)` got a store), FAIL.
    - Fix: openErrorThatIsNotCorruption's wording moved into the new
      `unreadableError` (store_open.go); `openBoltSource` words any
      re-read error with it, and `boltOpenErrorThatIsNotCorruption`
      returns an error already wrapping ErrDBUnreadable unchanged, so
      `failed` claims it. (Superseded by review round 1 below: the
      wording, and which file it names, moved to the callers.)
    - Mutants (scratch `<scratchpad>/boltrd2/mut`, removed): MA re-read
      through `unreadableOr` (the errno filter) KILLED; MB
      `boltOpenErrorThatIsNotCorruption` not passing ErrDBUnreadable
      through KILLED; MC raw re-read error KILLED; M1 re-read removed
      KILLED (TestStoreConvert, TestStoreOpenRestore).
  - Spec: E1 amended 2026-12-05 (read errors never corruption; the re-read
    rule for step 0, step 4 and E2's bbolt-backup restore; a non-regular
    pre name fails every start with ErrDBUnreadable).
  - Files: jobqueue/store_convert.go, jobqueue/store_convert_test.go,
    jobqueue/store_open.go (doc comment), jobqueue/store_open_test.go,
    .docs/customdb/spec.md.
  - Mutants (scratch copy `<scratchpad>/boltrd/mut`, removed): M1 re-read
    removed KILLED (TestStoreConvert, TestStoreOpenRestore); M2 re-read
    error ignored KILLED (both); M3 first page only KILLED; M4 second-meta
    loop stops at 4KiB KILLED; M5 checkKeptBolt accepts any type KILLED
    (symlink leaf; it first SURVIVED with only the directory leaves, as
    the re-read also catches EISDIR, so the symlink leaf was added); M6
    no EISDIR in the refusal KILLED; M7 refusal not ErrDBUnreadable
    KILLED; M8 first page not re-read KILLED (both).
  - Gates: `-race -count 2` (CGO_ENABLED=1) of `./jobqueue -run
    'TestStoreConvert|TestStoreDowngraded|TestStoreOpen|Restore'`: ok
    (253.5s). `go vet` clean with all 5 tag sets (none, netgo,
    netgo+race, netgo+reliability, netgo+reliability_repro).
    `golangci-lint fmt --diff` clean; `golangci-lint run ./jobqueue/...`
    and `--build-tags race`: 0 issues; cleanorder on every edited .go
    file. farmgate first run FAILED TestStoreInterface (F5 test 1: the
    restore leaf imported bbolt's errors into store_open_test.go); the
    ErrInvalid check moved to `isBoltInvalid` in store_convert_test.go.
    farmgate rerun (runs/boltrd/summary.txt): test PASS (1383 passed, 26
    skipped, 37 packages), race PASS (1383 passed, 25 skipped). go.sum
    unchanged.
    - Gates (after the ruling): `-race -count 2` of `./jobqueue -run
      'TestStoreConvert|TestStoreDowngraded|TestStoreOpen|Restore'`: ok
      (249.925s). `go vet ./...` clean with all 5 tag sets; lint fmt
      clean, `run` and `--build-tags race` 0 issues; cleanorder no
      change. farmgate test (runs/boltrd2/summary.txt): PASS (1383
      passed, 26 skipped, 37 packages). go.sum unchanged.
  - Review round 1 (coordinator): FAIL. N15 survived (no test reached
    genuine ErrInvalid corruption); N3 and N8 survived (the hook returned
    before `f.ReadAt`, so the EOF classification never saw an injected
    error); the error named the symlink target, against 2d.2; and a ruling
    to close the race with a second open. N1 (16MiB bound) to kill too.
    - Red (fix of round 0 in place, new leaves): the heal leaf (hook makes
      the file whole at the first re-read) FAILED with "store is corrupt:
      ... bolt-pre-dev: invalid database" and, with a backup, the kept
      file was gone (abandoned and restored); both new
      `TestStoreConvertSymlinkedDBFileErrors` leaves FAILED on the whole
      message ("could not read the bbolt database being converted:
      <target>: could not open the database <target> (read <target>:
      input/output error); ..."); the restore leaf FAILED on naming the
      backup.
    - Seam: `boltSourceReadHook` is now `func(b []byte, off int64) (int,
      error)` and replaces `f.ReadAt` in `readBoltPageAt`, so the injected
      result goes through the EOF classification. Tests fault a byte
      (`failBoltSourceByte`): a read fails only if it covers byte
      0xF00 into the page (`boltFaultInPage`), as a bad sector would, and
      otherwise reads the real file, so a 512-byte read misses it.
    - Fix:
      - `rereadBoltPageSize` returns a `*boltReadError` (what failed:
        open, stat, close or "read at offset N"; its cause with any
        `*fs.PathError`'s path dropped). `openBoltSource` returns it in
        errConvertSourceRead without a path.
      - `boltOpenErrorThatIsNotCorruption` (via `isBoltReadError`) words
        it with `unreadableError(err, c.sourceName())`: dbFile as
        configured while the file is there, the pre name after step 3.
        `fillRestoring` words it naming `backup.location()`.
        `unreadableOr` now returns an error already ErrDBUnreadable
        unchanged, so a restore's is not worded twice.
      - When the re-read succeeds, `openBoltSource` opens the file again
        (`openBoltReadOnly`) and uses that open's result, classified as
        any open's; only ErrInvalid from both opens, with the reads
        succeeding between, is corruption.
      - `rereadBoltPageSize`'s Stat and loop moved to
        `readBoltSecondMetaPlaces` (gocognit).
    - New leaves (`TestStoreConvert`, each with and without a backup):
      EIO at the 16MiB place of a file sparse-extended to 40MiB
      (unreadable); corruption twins with the same damage and no failing
      read, and with only a read at 32MiB failing, which bbolt never makes
      (errStoreCorrupt, ErrInvalid in the chain, bolt file renamed back;
      with a backup, restored); the heal leaf (converts, keeps the pre
      file). `TestStoreOpenRestore`: the restore leaf asserts the message
      names the backup; a corruption twin (page 0 zeroed, page 1's
      checksum flipped, no fault) is refused as corrupt ("tried to
      recreate corrupt (?)", ErrInvalid in the chain, not
      ErrDBUnreadable). `TestStoreConvertSymlinkedDBFileErrors`: EIO at
      the target (whole message names dbFile as configured) and at the
      kept file after step 3 (names the pre name).
    - Mutants (scratch `<scratchpad>/boltrd3/mut`, removed; my
      reconstructions of the reviewer's): N1 16MiB bound removed KILLED;
      N1b bound exclusive KILLED; N3 read error swallowed (`return nil`)
      KILLED; N8 512-byte reads KILLED; N15 ErrInvalid always taken for a
      read error KILLED; N4 no second open KILLED; M1 no re-read KILLED;
      MB read error not claimed KILLED; MD wrong name KILLED (symlink
      leaves); M5 any type at the pre name KILLED; M3 first page only
      KILLED.
    - Files this round: also jobqueue/store_restore.go.
    - Gates (round 1): `-race -count 2` of `./jobqueue -run
      'TestStoreConvert|TestStoreDowngraded|TestStoreOpen|Restore'`: ok
      (258.5s). `go vet ./...` clean with all 5 tag sets; lint fmt clean,
      `run` and `--build-tags race` 0 issues (after fixing errcheck on
      the discarded AsType value, gocognit and wsl); cleanorder on every
      edited .go file. farmgate (runs/boltrd3/summary.txt): test PASS
      (1383 passed, 26 skipped, 37 packages), race PASS (1383 passed, 25
      skipped). go.sum unchanged.
  - Review round 2 (coordinator): FAIL on test gaps only (production
    logic judged correct, 17 of 20 mutants killed). P (`unreadableOr`'s
    pass-through removed), B2 (EOF not success in `readBoltPageAt`) and V
    (the Stat error in `readBoltSecondMetaPlaces` swallowed) survived.
    - Tests:
      - The restore EIO leaf now also asserts ErrDBUnreadable's text
        appears exactly once and never names dbFile (kills P).
      - New `TestStoreConvert` leaf, with and without a backup: a bbolt
        file truncated to 2047 bytes, magic intact, is errStoreCorrupt
        with ErrInvalid in the chain and not ErrDBUnreadable, left at
        dbFile; with a backup, restored (kills B2: the mutant made the
        short read's EOF an ErrDBUnreadable).
      - Seam: new nil-by-default `boltSourceStatHook` (Stat's signature)
        replaces `f.Stat` in `readBoltSecondMetaPlaces`; new fault-table
        leaf "when reading its size fails with stale NFS file handle"
        (ESTALE), with and without a backup: ErrDBUnreadable wrapping it,
        nothing renamed or restored, then converts once healed (kills V).
    - Doc: `openErrorThatIsNotCorruption`'s comment rewrapped and now
      names the second open and who claims a failed re-read.
    - Mutants (scratch `<scratchpad>/boltrd4/mut`, removed): P KILLED
      (TestStoreOpenRestore); B2 KILLED (the short-file leaf; a first
      form dropping the `io.EOF` test failed to build on the unused
      import, so it was rewritten to test `io.ErrUnexpectedEOF`
      instead); V KILLED (the size leaf).
    - Lint: `unparam` on the test's always-failing Stat hook silenced with
      a reason (the seam's signature is Stat's).
    - Gates (round 2): `-race -count 2` of `./jobqueue -run
      'TestStoreConvert|TestStoreDowngraded|TestStoreOpen|Restore'`: ok
      (253.2s). `go vet ./...` clean with all 5 tag sets; lint fmt clean,
      `run` and `--build-tags race` 0 issues; cleanorder on every edited
      .go file. farmgate test (runs/boltrd4/summary.txt): PASS (1383
      passed, 26 skipped, 37 packages). go.sum unchanged.
  - Review: round 1 FAIL (race, N3/N8/N15, naming), round 2 FAIL (test
    gaps P/B2/V; logic correct, 17/20 mutants killed); round 3 test-only
    plus a nil Stat seam, as prescribed, checked by the orchestrator;
    farmgate boltrd3 test/race and boltrd4 test PASS.

- [x] A fresh start fails when `managerdbbkfile` is an existing empty
  directory or a mount point holding only `lost+found`: `backupToRestore`
  takes it as a store backup, `prepareRestore` (store_restore.go ~311)
  fails "holds no VERSION, as a first backup ... cut short", and the tick
  likewise refuses such a location (`backupContentOf` counts
  `lost+found/`). Orchestrator ruling: an empty subdirectory holds no data
  and `lost+found` is a filesystem artefact, so a location holding only
  those is fresh for restore and tick; a subdirectory holding anything
  else stays foreign.
  - Source: spec-aware PR review pass 5, area A9 (out-of-area).
  - Red: scratch `TestP5A9FreshEmptyBackupDir` and
    `TestP5A9FreshMountPointBackup`: open fails "holds no VERSION ...";
    `TestP5A9TickSubdirOnly`: tick refuses `lost+found/`, FAIL.
  - Red (ported; the scratch names map to new leaves): new
    `TestLogStoreIncrementalBackupFreshLocation` (store_backup_tick_test.go)
    has the empty `db_bk` (`TestP5A9FreshEmptyBackupDir`), `db_bk` holding
    only an unreadable `lost+found` holding a file
    (`TestP5A9FreshMountPointBackup`), `db_bk` holding only an empty
    subdirectory, and, after an open, `db_bk/lost+found` then a tick
    (`TestP5A9TickSubdirOnly`), plus an empty-subdirectory twin. Before the
    fix the three opens failed `errNotABackup: backup .../db_bk holds no
    VERSION, as a first backup ... cut short` and the ticks failed `backup
    .../db_bk holds lost+found/ and none of a store's files` (and `holds
    empty/`). `TestStoreRefuseNotStoreBackup` (wipe check, directory form):
    an empty directory beside an unreadable `lost+found` failed `holds
    empty/ and none`. `TestStoreOpenRestore`: a corrupt store with an empty
    backup directory or one holding only `lost+found` got `errNotABackup`.
    `TestStoreOpenRestoreS3`: a prefix holding only a folder marker failed
    "holds no VERSION". All FAIL before the fix.
  - Approach: new `holdsNoData(dir, entry)` (store_content.go): a
    directory entry named `lost+found` (never read), or a subdirectory that
    `isEmptyDir` (one `Open` + `ReadDir(1)` returning `io.EOF`) finds empty.
    An unreadable subdirectory that is not `lost+found` holds data as
    before; a regular file named `lost+found` is not one. Used in three
    places, all for backup locations only (the store directory's rule is
    unchanged):
    - `dirTarget.list` leaves such subdirectories out of `dirs`, so the
      tick's `checkBackupFiles`/`backupContentOf`, its "left ... directories"
      warnings and the restore's skipped warning neither count nor name
      them.
    - `dirContentAt(dir, false)` (via `countsForNothing`) leaves them out,
      so the dev wipe's `refuseNotStoreBackup` does not refuse a location
      holding only them (the wipe still keeps them and names them in its
      kept warning).
    - `backupToRestore` returns no backup when `backupHoldsNothing`: a
      directory holding only such subdirectories (`dirHoldsNothing`), or an
      S3 prefix whose `list` returns nothing (only folder markers). A
      backup it cannot list is not known to be empty, so it is restored
      from and fails as before (`ErrDBUnreadable` for a directory). With
      no backup, a missing `dbFile` gets a new empty store and a corrupt
      one fails with its damage, untouched, as with no backup at all.
    - Nothing deletes these subdirectories.
  - Behaviour change to existing tests: `TestStoreOpenRestore`'s "empty
    backup directory" leaf now expects `errStoreCorrupt` without
    `errNotABackup` (as with no backup; still no empty store over a corrupt
    one). `TestLogStoreIncrementalBackup`'s unreadable-subdirectory leaf
    used `lost+found`; it now uses `unreadable`, keeping its point (an
    unreadable subdirectory beside a backup is kept and named in the warn).
  - New tests besides the reds: open leaves for a backup directory holding
    a subdirectory with a file (still `errNotABackup`, file kept) and one
    wr cannot read (`ErrDBUnreadable` + `fs.ErrPermission`, store
    untouched); tick leaf `data/precious.txt` still refused; wipe leaf
    regular file named `lost+found` refused; S3 leaf listing under the key
    failing (open fails with it, no store; fake gained
    `failListingUnder`); `TestStoreOpenDirectoryWithoutVersion` leaf: a
    store directory holding only an empty subdirectory and `lost+found` is
    still `errNotStoreOrFile` naming `empty/`.
  - Spec: E4 Store identity and E2 amended 2026-12-05 (PR review pass 5,
    A9).
  - Files: jobqueue/store_content.go, jobqueue/store_backup.go,
    jobqueue/store_restore.go, jobqueue/store_backup_tick_test.go,
    jobqueue/store_open_test.go, jobqueue/store_wipe_test.go,
    .docs/customdb/spec.md.
  - Mutants (scratch `<scratchpad>/freshbk/mut`, removed): lost+found not
    special KILLED; empty check always true KILLED; never true KILLED;
    restore check dropped KILLED; `list` filter dropped KILLED; wipe
    content filter dropped KILLED; filter also applied to the store
    directory KILLED (only after the store-directory leaf was added; it
    first SURVIVED); S3 never empty KILLED; directory always empty KILLED;
    `IsDir` check dropped KILLED; open error taken for empty KILLED;
    `ReadDir` error other than EOF taken for empty KILLED; backup
    `ReadDir` error taken for empty KILLED; S3 list error taken for empty
    KILLED (only after the S3 list-failure leaf was added; it first
    SURVIVED); form ignored KILLED.
  - Gates: `-race -count 2` (CGO_ENABLED=1) of `./jobqueue -run
    'TestLogStoreIncrementalBackup|Identity|Wipe|Restore|TestStoreOpen|RefuseNotStore'`:
    ok (219.8s). `go vet ./...` clean with tags none, netgo, reliability,
    reliability_repro and race; `make lint` 0 issues (after splitting
    `countsForNothing` and `dirHoldsNothing` out for gocyclo); cleanorder on
    every edited .go file. farmgate (runs/freshbk/summary.txt): test PASS
    (1384 passed, 26 skipped, 37 packages), race PASS (1384 passed, 25
    skipped). go.sum unchanged.
  - Review round 1 (coordinator): FAIL on test gaps only (code judged
    correct and data-safe). Mutants `countsForNothing` ignoring
    `lost+found` in the store directory, `backupHoldsNothing` without its
    dirTarget branch, and P (`holdsNoData` without its `IsDir` check, on
    the tick) survived the reviewer's runs.
    - Tests: `TestStoreOpenDirectoryWithoutVersion` leaf: a store
      directory holding only `lost+found` (holding a file) is
      `errNotStoreOrFile` naming `lost+found/`, left untouched.
      `TestLogStoreIncrementalBackupFreshLocation`: with no db file and a
      backup directory holding only a dangling symbolic link, the open
      fails `errNotABackup` ("holds no VERSION"), creates no db file and
      leaves the link; a tick leaf with a regular file named `lost+found`
      in the backup directory is refused (`errNotABackup`, "holds
      lost+found and none"), shipping no VERSION and leaving the file.
    - Spec: the E2 amendment now says "restore step 2", and that any
      other entry, such as a file or a symbolic link, is judged as before.
    - Mutants (scratch `<scratchpad>/freshbk2/mut`, removed): store
      directory ignoring `lost+found` KILLED
      (`TestStoreOpenDirectoryWithoutVersion`); no dirTarget branch KILLED
      (`TestLogStoreIncrementalBackupFreshLocation`); P KILLED
      (`TestLogStoreIncrementalBackupFreshLocation`,
      `TestStoreRefuseNotStoreBackup`).
    - Gates (round 2): `-race -count 2` of the same run pattern: ok
      (222.8s). `go vet ./...` clean with all 5 tag sets; `make lint` 0
      issues; cleanorder on both edited test files. farmgate
      (runs/freshbk2/summary.txt): test PASS (1384 passed, 26 skipped, 37
      packages). go.sum unchanged.
- [x] Docs: CHANGELOG.md:73-76 says only "files" wr did not write (the
  tick also counts subdirectories); DEVELOPERS.md:615/617 say an open
  deletes store-named `.tmp` (only regular files are) and do not say other
  subdirectories are kept.
  - Source: spec-aware PR review pass 5, area A9.
  - Approach: CHANGELOG.md now says "files or directories wr did not
    write and none of its own" and that an empty directory and
    `lost+found` hold nothing, so a backup directory holding only those,
    such as a new mount point, is a new backup. DEVELOPERS.md: the `.tmp`
    row now says "a regular file named as a store file plus `.tmp`"; a new
    row says any other subdirectory is not the store's, whatever its name,
    and an open keeps it, warning of one named `.tmp` or `SOURCE`; the
    `managerdbbkfile` paragraph says a backup directory holding only
    `lost+found` (never read) and empty subdirectories is a new backup,
    which an open does not restore from, the first tick makes the backup
    in, and neither removes.
  - Files: CHANGELOG.md, DEVELOPERS.md.
  - Gates: docs only; covered by the item above's gates.

  Review (fresh backup location and docs): round 1 FAIL (code correct and
  data-safe; store-dir lost+found and symlink-only restore unpinned);
  round 2 test-only as prescribed, checked by the orchestrator; all
  mutants KILLED; farmgate freshbk test/race and freshbk2 test PASS.

- [x] With no checkpoint, a store whose wal files are all gone opens and
  silently drops every live job: `replay` (store_recover.go ~774) returns
  the log's end as {0,0} when no wal file exists, `rewindFoldedTo` moves F
  back with a warn, and no backup is restored; the store cannot produce
  this state (only a checkpoint deletes wal files), and losing only file 1
  is already `errStoreCorrupt` (`checkLogStart`).
  - Source: spec-aware PR review pass 6, area A2.
  - Red: scratch `TestPRRP6A2AllWALMissingNoCheckpoint` (3 jobs in file 1,
    rotate, archive in file 2, fold, close, delete every wal file, reopen):
    open returns nil, "live jobs of the 2 unarchived: 0", FAIL.
  - Red (ported): `TestLogStoreRecoveryLogStart` leaves "with no
    checkpoint, losing every wal file once history has folded past file
    1's start, into file 1/2, is corrupt": job a in file 1, b added,
    (rotate,) a archived and folded, close, every wal file removed. Before
    the fix both leaves fail: open returns nil (`ShouldWrap` given
    `<nil>`), after warning "recovery moved history's folded position back
    to the log's damaged end ... to_file=0 to_offset=0". The legitimate
    leaf "a torn last file 1 whose removal moved history's folded position
    back to its start, then an open that dies once it has removed the
    file" is red too: a second, spurious move back (from {1,0} to {0,0},
    sealing an empty segment) was logged.
  - Approach: `replay` hands a store with no checkpoint and no wal file to
    new `emptyLogEnd`: F after {1,0} is `errStoreCorrupt` ("wal file
    00000001 is missing, and history has folded the log to wal file N at
    O with no checkpoint"); otherwise the log ends at {1,0} (not {0,0}),
    so F at {1,0} is not moved back again. This mirrors `walFromAbsent`.
    The legitimate states with no checkpoint and no wal file:
    - Fresh store: the writer makes file 1 and syncs its header at open
      (`wal.NewWriter` -> `openSegment`), so a closed fresh store has file
      1. Without it, F is {0,0}: opens.
    - Crash between store-directory creation and the first wal file:
      nothing folded, F {0,0}: opens (new leaf, kills "always corrupt").
    - Torn file 1 removed: torn means no record in it was durable, so
      nothing legitimately folded past {1,0}; if damage left F past it,
      `rewindFoldedTo` durably moves F to {1,0} before the file is
      removed. The writer remakes file 1 at once (`recoverLogStore`), so
      only a crash between removal and `NewWriter` leaves no wal file,
      with F {0,0} or {1,0}: opens (new leaf, F {1,0} by damage + the
      `logTornRemovedHook` death; kills "corrupt when F after {0,0}").
    - Conversion and a self-contained backup always hold a checkpoint
      (`backup` makes one if there is none), so `from != 0`.
    - Restore from an incremental backup with no checkpoint: `VERSION` is
      shipped by a tick only after its history and wal steps
      (`shipBackup`), with `neededFrom` 0 so every local wal file up to
      the durable end is shipped; file 1's header is durable from the
      writer's start, so the tick that ships `VERSION` ships a part of
      file 1, and `dropUnneededParts` drops nothing before a checkpoint.
      A restorable backup with no checkpoint therefore always holds file
      1. (A later tick whose wal step fails after its history step leaves
      parts ending before F_b: that is the existing log-end-before-F
      damage, rewound with a warn, not this path.)
    So F is never past {1,0} in a legitimate no-checkpoint, no-wal state,
    and the suggested rule needed no refining, only the log end of {1,0}.
    No checkpoint, no wal, F at {0,0} with history holding folded jobs:
    only the pre-fix code could make it (its rewind to {0,0}); after the
    fix every log end is at or after {1,0}, so no rewind targets {0,0}.
    History holding completions with F at {1,0} arises only after a
    recovery already accepted (and warned of) a torn file 1 holding
    folded records, which this state cannot be told apart from, so it
    opens, consistent with that earlier open. The branch is unreleased,
    so no store was opened by the pre-fix code in production.
    The probe's third shape (only the last file, 2, lost) still opens with
    a warn: it is the spec's accepted "log's valid end before F" damage,
    unchanged and left untested here.
  - Spec: Recovery step 4 amended 2026-12-05 (PR review pass 6, A2).
  - Files: jobqueue/store_recover.go, jobqueue/store_log_test.go,
    .docs/customdb/spec.md.
  - Mutants (scratch `<scratchpad>/nowal/mut`, removed): check dropped
    KILLED; F after {0,0} KILLED; always corrupt KILLED; log end {0,0}
    KILLED (warn count); only F past file 1 corrupt (`folded.file > 1`)
    KILLED (file-1 leaf).
  - Gates: `-race -count 2` (CGO_ENABLED=1) of `./jobqueue -run
    '(?i)Recover|LogStart|Checkpoint|Convert|Restore|Backup'`: ok
    (818.0s). `go vet ./...` clean with tags none, netgo, reliability,
    reliability_repro and race; `make lint` 0 issues; cleanorder on both
    edited .go files (no change). farmgate (runs/nowal/summary.txt): test
    PASS (1384 passed, 26 skipped, 37 packages), race PASS (1384 passed,
    25 skipped). go.sum unchanged.
  - Review: PASS. Every no-checkpoint, no-wal state derived from the code
    leaves F at or before {1,0}; log end {1,0} is right for its only
    consumer; 8 reviewer mutants KILLED.

- [x] A directory or symlink at the open history segment's own name
  (`NNNNNNNN.hist.tmp`) is warned about as "left" by recovery but then used
  by `loadHistOpen` (store_seal.go ~569): a directory fails the open with
  EISDIR, a symlink with no fold frame is deleted (`os.Remove`), and one to
  a file holding fold frames would be loaded and written through outside
  the store directory. Orchestrator ruling: refuse the open naming the
  entry and leave it; no segment file is ever created through a symlink.
  - Source: spec-aware PR review pass 6, area A3.
  - Red: scratch `TestP6A3OpenSegmentNameNotRegular`: directory gives
    "is a directory"; symlink is removed after the "left" warning, FAIL.
  - Red (ported as `TestHistSegmentOpenTmpNotRegular` in
    jobqueue/store_segment_test.go, plus two cases in
    `TestStoreCompactMerge`, with only the new sentinel defined): FAIL.
    Directory at 00000001.hist.tmp: `read .../00000001.hist.tmp: is a
    directory`, not errHistSegmentTaken. Dangling symlink and symlink to
    the moved-out open segment (10 folded completions): reopen returned
    nil (opened). createHistSegment over a symlink and reset after the
    .tmp is swapped for a symlink: nil (written through); over a
    directory: `open ...: is a directory`. Compaction with an empty
    directory at 00000003.hist.tmp: `open ...: is a directory` and the
    directory deleted; with a symlink to an outside file: nil (merged
    segment written through it and the link renamed over segment 3).
  - Approach: new sentinel `errHistSegmentTaken` (store_segment.go),
    modelled on `errBackupStageTaken`: "the store directory holds a file
    no store writes under the name of a history segment being written; it
    has been left untouched, so move it aside", wrapped with the path.
    Not errNotStoreOrFile (that is about dbFile itself, and adviseStart
    then says to move the whole dbFile aside) nor
    errDamagedStoreHoldsForeign (a restore refusal); neither wraps
    errStoreCorrupt, so E2 restores nothing over it. `histSegmentTmpTaken`
    Lstats the path; `openHistSegmentTmp` checks it then opens
    O_WRONLY|O_NOFOLLOW. loadHistOpen checks before reading, so a
    non-regular entry is never read, removed or written; createHistSegment
    and reset open through openHistSegmentTmp. createHistSegment keeps
    O_TRUNC, not O_EXCL: a create whose syncDir failed leaves a regular
    .tmp that the folder's next openSegmentFor must reuse. placeMerged
    skips its tmp removal on errHistSegmentTaken. Seal's and compaction's
    renames move the regular .tmp entry itself (rename never follows the
    source); the seal's target n.hist cannot exist, as recovery numbers
    the open segment after every listed .hist name. Recovery's warning is
    unchanged (the entry is still "left"); the refusal says it was left
    untouched too, and removeTmpFiles' doc says so.
  - Spec: Recovery steps 1 and 3 amended 2026-12-05 (PR review pass 6,
    A3).
  - Files: jobqueue/store_segment.go, jobqueue/store_seal.go,
    jobqueue/store_compact.go, jobqueue/store_recover.go (doc),
    jobqueue/store_segment_test.go, jobqueue/store_compact_test.go,
    .docs/customdb/spec.md.
  - Mutants (scratch `<scratchpad>/histreg/mut`, removed): loadHistOpen
    without the regular check KILLED; create opening directly KILLED;
    reset opening directly KILLED; placeMerged removing the tmp on
    errHistSegmentTaken KILLED; openHistSegmentTmp without the Lstat
    check (O_NOFOLLOW only) KILLED; check accepting symlinks KILLED;
    accepting directories KILLED; error not naming the path KILLED; error
    wrapping errStoreCorrupt KILLED. Survivors, equivalent unless the
    entry is swapped between check and open: loadHistOpen's writer open
    without the helper; O_NOFOLLOW dropped.
  - Gates: `-race -count 2` (CGO_ENABLED=1) of `./jobqueue -run
    '(?i)Seal|Segment|Fold|Recover|History|Compact'`: ok (716.3s).
    `go vet ./...` clean with tags none, netgo, reliability,
    reliability_repro and race; `make lint` 0 issues; cleanorder on every
    edited .go file (no change). farmgate (runs/histreg/summary.txt):
    test PASS (1385 passed, 26 skipped, 37 packages), race PASS (1385
    passed, 25 skipped). go.sum unchanged.
  - Superseded in part by the next item: the sentinel is now the general
    `errStoreNameTaken`, and the open-time check there refuses every such
    entry first, so this item's loadHistOpen check and placeMerged guard
    are now defence against a swap after that check. After review round 1
    of the next item, each guard is tested directly (loadHistOpen and
    mergeSegments called on a symlink and an empty directory), and M1 to
    M4 are all KILLED again.

- [x] Any store-written name in the store directory (wal files, `.ckpt`,
  sealed `.hist`, VERSION, IDENTITY, backup-cuts, SOURCE, ...) is used
  whatever its type: a symlinked sealed `.hist` is read through the link,
  and compaction removes or renames over it; wal and checkpoint files are
  likewise read, truncated or deleted by name. Orchestrator ruling: at
  open, any entry with a store-written name that is not a regular file
  (except the `backup-stage.tmp/` directory) refuses the open, naming it,
  and is left untouched.
  - Source: implementor of the pass-6 A3 fix (incidental).
  - Red (scratch copy of the fix with the check's call removed from
    prepareStoreDir; new table `TestStoreOpenRefusesStoreNamesNotRegular`
    in jobqueue/store_open_test.go, {symbolic link, directory} x {wal
    file, checkpoint, sealed history segment, VERSION, IDENTITY} x
    {manager open with a backup, compact, ReadStore}): FAIL. 14 of the 15
    symlink cases opened (nil error); the other, a symlinked wal file,
    was taken for damage (`store is corrupt: wal file 00000002 is damaged
    at 28, before its durable end 72`), which E2 restores over. Every
    directory case failed with a raw `read .../NAME: is a directory`
    (`history segment 00000001: read ...` for the .hist), wrapped as
    ErrDBUnreadable by a manager's open, not naming the entry as
    something to move aside.
  - Approach: `errHistSegmentTaken` generalised to `errStoreNameTaken`
    (store_open.go, beside errNotStoreOrFile): "the store directory holds
    something other than a regular file under the name of a file a store
    writes; it has been left untouched, so move it aside", followed by
    every such path. `refuseStoreNamesTaken(dir)` runs first in
    prepareStoreDir, before VERSION is read or written. It flags each
    entry with `isStoreWritten(name)` (wal files and parts, `.ckpt`,
    `.hist`, `NNNNNNNN.hist.tmp`, VERSION, IDENTITY, backup-cuts, SOURCE,
    history.bolt, and their `.tmp` names) that is not a regular file and
    is not the backup-stage directory. prepareStoreDir is the first step
    of recoverLogStore, which every open, E2's `.restoring` recovery,
    compaction (compactStoreDir), ReadStore and ExportStore
    (openStoppedStore) go through, so `histSegmentNumbers`,
    `walFileNumbers`, checkpoint listing, mergeSegments and the wal writer
    can take those names for regular files. The error is not
    errStoreCorrupt, so nothing is restored over it.
    - Recovery's warning: `removeTmpEntry` now warns only of `.tmp`
      names no store writes, of any type; a non-regular store `.tmp`
      reaching it (only after a swap since the check) is left silently.
      The SOURCE branch is gone: a non-regular SOURCE is refused at open.
      So nothing is warned of as "left" and then refused.
    - `isStoreWritten`/`storeDirEntryName` are unchanged: they decide
      whether a directory is a store's (content), where a subdirectory
      named as a store file is no evidence of a store. The new check
      uses the bare name (`isStoreWritten(entry.Name())`), so it refuses
      whatever the type. `refuseRestoringOverForeign` still counts such a
      directory as foreign, but is reached only after errStoreCorrupt,
      which this check now precedes.
    - Kept: `openHistSegmentTmp` (Lstat, then O_NOFOLLOW) in
      createHistSegment and reset, loadHistOpen's check and placeMerged's
      guard, as defence against a swap after the open-time check.
    - Changed tests: `TestStoreOpenKeepsDirectoriesNamedAsStoreFiles`
      (directories VERSION.tmp/, 00000005.hist.tmp/, SOURCE/): an open
      now fails with errStoreNameTaken naming each (not the
      backup-stage.tmp file), restoring nothing and keeping all; the
      damaged-store variant gets errStoreNameTaken, not
      errDamagedStoreHoldsForeign; the dev-wipe variant, and
      `TestStoreDevWipe`'s directories-named-as-store-files case, get
      errStoreNameTaken, not errNotStoreOrFile (the wipe still keeps the
      directories). This reverses the pass-5 A5 ruling that a directory
      or symlink at a store `.tmp` name or SOURCE is left and warned of.
    - Not changed: a development wipe still removes a symbolic link
      named as a store file (`removeStoreDirFiles`), removing the link,
      not its target. Raise it if that should also be refused.
  - Spec: Recovery step 1's pass-6 A3 amendment (2026-12-05) replaced by
    the general rule; step 3's A3 amendment kept.
  - Files: jobqueue/store_open.go, jobqueue/store_recover.go,
    jobqueue/store_seal.go, jobqueue/store_segment.go,
    jobqueue/store_compact.go, jobqueue/store_convert.go (doc),
    jobqueue/store_open_test.go, jobqueue/store_wipe_test.go,
    .docs/customdb/spec.md.
  - Mutants (scratch `<scratchpad>/histreg2/mut`, removed; tests `-run
    'TestStoreOpenRefuses|TestStoreOpenKeepsDirectories|TestStoreDevWipe|
    TestHistSegmentOpenTmp|TestStoreCompactMerge|TestLogStoreRecover|
    TestStoreOpen|TestStoreBackup|TestStoreRestore'`): no open-time check
    KILLED; check ignoring symlinks KILLED; ignoring directories KILLED;
    only store-only names (no VERSION, IDENTITY, SOURCE) KILLED; no `.tmp`
    names KILLED; no backup-stage exception KILLED
    (TestStoreOpenDirectoryWithoutVersion); naming only the first KILLED;
    wrapping errStoreCorrupt KILLED; checking only after VERSION is read
    KILLED. Survivors, all defence behind the open-time check:
    removeTmpEntry removing a non-regular store `.tmp`; loadHistOpen
    without its check; placeMerged removing the `.tmp` on
    errStoreNameTaken. (Mutants ran before a lint-only refactor that
    moved the condition into `isStoreNameTaken`.)
  - Gates: `-race -count 2` (CGO_ENABLED=1) of `./jobqueue -run
    '(?i)Seal|Segment|Fold|Recover|History|Compact|StoreOpen|DevWipe|
    Export|ReadStore'`: ok (801.3s). `go vet ./...` clean with tags none,
    netgo, reliability, reliability_repro and race; `make lint` 0 issues;
    cleanorder on every edited .go file (no change). farmgate
    (runs/histreg2/summary.txt): test PASS (1386 passed, 26 skipped, 37
    packages); race FAIL rc=2 with no counts in the summary, its log
    deleted before it was read (implementor's error), so its cause is
    unknown. Rerun on identical code (runs/histreg2-race/summary.txt):
    race PASS (1386 passed, 25 skipped). go.sum unchanged.
  - Review round 1: FAIL. F1 (blocking): `refuseStoreNamesTaken`
    joined entries onto the resolved dir, so with managerdbfile a
    symlink the error named the link's target, regressing pass-4 A6.
    Test gap: the defence guards (loadHistOpen's check, placeMerged's
    return, removeTmpEntry's regular check) were untested past the
    open-time check. Minor: singular wording over several paths and no
    "start wr again"; a dangling symlink at VERSION got errNotStoreDir
    "has no VERSION" from checkStoreDir (compact, ReadStore); two
    over-long doc lines; the dev-wipe variant asserted only ShouldWrap.
  - Fixes (round 1):
    - `refuseStoreNamesTaken(dir, name)` joins each entry onto name,
      dbFile as configured. Red (reviewer's): managerdbfile
      `.../001/queue.db` a symlink to `.../002/target.db` with
      `target.db/VERSION.tmp/` named `.../002/target.db/VERSION.tmp`;
      new case in `TestStoreOpenSymlinkedDBFileErrors` asserts the whole
      message, naming `<dbFile>/VERSION.tmp`.
    - Wording: errStoreNameTaken is "the store directory holds entries
      other than regular files under names a store writes, which have
      been left untouched", then ": <paths>; move them aside";
      adviseStart adds " and start wr again" for a manager start only,
      as compaction and reads start no manager.
    - checkStoreDir Lstats VERSION, so a dangling symlink there reaches
      the name check; the table test gained a dangling-symlink kind
      (all 5 names x open, compact, ReadStore).
    - Direct defence tests: loadHistOpen on a symlink at
      00000001.hist.tmp (TestHistSegmentOpenTmpNotRegular);
      mergeSegments([1,2,3]) with an empty directory at
      00000003.hist.tmp (TestStoreCompactMerge, replacing the
      CompactDBFileStats directory case); `TestRemoveTmpEntryLeavesSymlink`
      (a VERSION.tmp symlink to an outside file).
    - Rewrapped prepareStoreDir's and loadHistOpen's doc comments; the
      dev-wipe variant asserts the exact message and paths.
    - Left as ruled: a foreign directory holding a subdirectory named
      SOURCE gets errStoreNameTaken before errNotStoreOrFile.
    - Spec Recovery step 1 amendment: names under dbFile as configured,
      the manager-only "start wr again", the dangling VERSION case.
    - Files added this round: jobqueue/store.go, jobqueue/store_export.go,
      jobqueue/store_recover_test.go.
  - Mutants (round 1, scratch `<scratchpad>/histreg3/mut`, removed): the
    three asked for: loadHistOpen with a plain Lstat KILLED
    (TestHistSegmentOpenTmpNotRegular); placeMerged without its
    errStoreNameTaken return KILLED (TestStoreCompactMerge);
    removeTmpEntry removing a non-regular store .tmp KILLED
    (TestRemoveTmpEntryLeavesSymlink). Also KILLED: names under the
    resolved dir; checkStoreDir with Stat; no "start wr again"; and,
    re-run, no open-time check, ignoring symlinks, ignoring
    directories, store-only names, no .tmp names, no backup-stage
    exception, wrapping errStoreCorrupt, create and reset opening
    directly. None survived.
  - Gates (round 1): `-race -count 2` (CGO_ENABLED=1) of `./jobqueue
    -run '(?i)Seal|Segment|Fold|Recover|History|Compact|StoreOpen|
    DevWipe|Export|ReadStore|RemoveTmpEntry'`: ok (798.2s). `go vet
    ./...` clean with tags none, netgo, reliability, reliability_repro
    and race; `make lint` 0 issues; cleanorder on every edited .go file
    (no change). farmgate (runs/histreg3, race.log read, no DATA RACE,
    FAIL or panic, kept with summary.txt): test PASS (1387 passed, 26
    skipped, 37 packages), race PASS (1387 passed, 25 skipped). go.sum
    unchanged.
  - Review round 2: FAIL. B1 (blocking): `make lint` is intermittent: 1
    of 3 fresh-cache runs reported gosec G703 on histSegmentTmpTaken's
    os.Lstat (store_segment.go), so the earlier "make lint 0 issues"
    claims in this item and the A3 item held only for the runs made.
    S1: the backup-stage clause in isStoreNameTaken was dead
    (isStoreWritten("backup-stage.tmp") is false); a mutant dropping it
    survived, so the earlier "no backup-stage exception KILLED" was a
    different mutant (one refusing the stage) and not proof the clause
    did anything. S2: a mutant moving "and start wr again" into the base
    error and dropping adviseStart's addition survived. S3: the round-1
    notes sat under the backup list() item (moved here). Minor:
    histSegmentTmpTaken's error lacked "; move them aside".
  - Fixes (round 2):
    - .golangci.yml: `segment` added to the store_(...)\.go G703
      exclusion, and its comment notes the NNNNNNNN.hist.tmp Lstat/open.
    - isStoreNameTaken is `isStoreWritten(name) && !regular`; its and
      refuseStoreNamesTaken's docs, and the spec, now say
      backup-stage.tmp is not a name a store file uses, so it is never
      refused. The existing "Given a directory at the db file holding
      only a backup stage ... an open creates a store in it, removing
      the stage" case (store_open_test.go) covers it.
    - The table test's compact and ReadStore arms assert the exact
      message (no "start wr again"); the manager arm asserts it with "
      and start wr again".
    - histSegmentTmpTaken's error is `<sentinel>: <path>; move them aside`.
  - Mutants (round 2, scratch `<scratchpad>/histreg4/mut`, removed): S2's
    (advice in the base error, adviseStart passing it through) KILLED
    (TestStoreOpenRefusesStoreNamesNotRegular).
  - Gates (round 2): `make lint` 3 times, each with a fresh
    GOLANGCI_LINT_CACHE: 0 issues, 0 issues, 0 issues. `go vet ./...`
    clean with tags none, netgo, reliability, reliability_repro and
    race. cleanorder on every edited .go file (no change). farmgate
    (runs/histreg4; race.log read, no DATA RACE, FAIL or panic, kept
    with summary.txt): test PASS (1387 passed, 26 skipped, 37 packages),
    race PASS (1387 passed, 25 skipped). go.sum unchanged.

- [x] The backup directory's `dirTarget.put` -> `writePacedFile` opens
  `<name>.tmp` with O_CREATE|O_TRUNC and follows a symlink planted at that
  name, so a backup tick overwrites whatever the link points at.
  - Source: pass 6 review of the store-name refusal (reviewer note,
    pre-existing, outside that diff).
  - Orchestrator ruling: mirror the store-dir rule (previous item) in
    the backup directory: refuse, name the entries as configured, leave
    them and their targets untouched, never wrap errStoreCorrupt; writes
    check (Lstat) then open with O_NOFOLLOW.
  - Red (new `TestLogStoreBackupNamesNotRegular` and
    `TestDirTargetWritesNoLink` in jobqueue/store_backup_names_test.go,
    with only the sentinel `errBackupNameTaken` defined; `<scratch>/t.sh
    <repo> 'TestLogStoreBackupNamesNotRegular|TestDirTargetWritesNoLink'
    -v`): FAIL, 61 failed assertions. A store's first tick with a
    symbolic link at `db_bk/IDENTITY.tmp` to an outside file holding
    "precious" returned nil; a probe of the same case read `tick
    err=<nil> outside="1551ddfc401f955229480078b72a7d3d\n" link lstat
    err=... IDENTITY.tmp: no such file or directory`: the identity was
    written through the link over "precious" and the link renamed to
    IDENTITY. `dirTarget.put` with a symlink at its .tmp or at its name
    returned nil (written through, or renamed over); with a directory at
    the .tmp: `open .../00000002.wal.tmp: is a directory`. Removing a
    symlink at a backup name: nil (link removed). The S3 put staging
    through a symlinked `backup-upload.tmp` wrote through it and went on
    to upload (nil-pointer panic on the test's nil objects).
  - Approach: sentinel `errBackupNameTaken` (store_backup.go), a sibling
    of errStoreNameTaken, as that one says "store directory": "the backup
    holds entries other than regular files under names a store backup
    writes, which have been left untouched: <paths>; move them aside".
    `refuseNotRegular(path, taken)` Lstats a path (absent or regular:
    nil). `dirTarget.put` refuses a non-regular entry at the name it
    renames to and, through `writePacedFile`, at its .tmp, which is then
    opened O_NOFOLLOW; `dirTarget.remove` leaves a non-regular entry with
    the same error. `writePacedFile` takes the sentinel to use, so
    `s3Target.put`, staging through `backup-upload.tmp` in the store
    directory, gets errStoreNameTaken, and now returns on a failed write
    without its `os.Remove` of the upload name (which removed a planted
    link; a failed write still removes its own file inside
    writePacedFile). adviseStart adds " and start wr again" to
    errBackupNameTaken as to errStoreNameTaken (a manager start's
    restore).
  - Not changed: the development wipe (`removeOwned` via
    `dirTarget.removeAll`) still removes a symbolic link named as a store
    file in the backup (the link, not its target), as in the store dir
    (previous item). `dirTarget.download` still copies through `copyFile`
    (`os.Open`, `os.Create`) into a directory wr has just made
    (`.restoring` or the store's `backup-stage.tmp`), so a link swapped
    into the backup after the listing would be read, not written. The
    `backup-stage.tmp/` the ruling mentions exists only in the store
    directory, never in a backup: `inBackupStage` already refuses a
    non-directory there (errBackupStageTaken) and makes it afresh.
  - Tar: no analogous gap. A self-contained backup is restored by
    `extractStoreBackup` into the `.restoring` directory prepareRestore
    has just removed and made again, through an `os.Root`, accepting only
    `TypeReg` members named without a directory, each created
    O_CREATE|O_EXCL; nothing writes a tar into a backup location.
  - Spec: E2 bullet "Amended 2026-12-05 (PR review pass 6, backup
    names)", E4's location paragraph, and a pointer from Recovery step 1.
  - Files: jobqueue/store_backup.go, jobqueue/store_content.go,
    jobqueue/store_open.go (doc), jobqueue/store.go,
    jobqueue/store_backup_names_test.go (new), .docs/customdb/spec.md.
  - Mutants and gates: see the next item (one fix covers both).
- [x] A backup's `list()` silently skips a store file that is a symlink (or
  other non-regular entry), so a restore or tick could act on a backup with
  that file treated as absent instead of refusing it.
  - Source: pass 6 review of the store-name refusal (reviewer note,
    pre-existing, outside that diff).
  - Red (same run as the previous item): the table {symbolic link to an
    outside file, empty directory, dangling symbolic link} x {VERSION,
    IDENTITY, the backup's checkpoint, a wal part, VERSION.tmp, the wal
    part's .tmp} x {tick of the reopened store, open with no db file,
    open of a damaged db file}. Ticks: symlink cases returned nil;
    directory cases failed with a raw `rename .../VERSION.tmp
    .../VERSION: file exists` (likewise IDENTITY, 00000002.ckpt,
    00000002.wal.0000000000000000). Restores with a symlinked or
    directory checkpoint or wal part restored a store taken for damage:
    `store is corrupt: the checkpoint's walFrom wal file is missing: wal
    file 00000002` and `store is corrupt: wal file 00000001 is missing,
    and no checkpoint holds the files before 00000002` (errStoreCorrupt);
    VERSION cases failed `holds no VERSION` (errNotABackup); the .tmp
    cases restored (nil). A backup holding only an empty directory named
    as a checkpoint was taken for no backup: the open created a new empty
    store (nil).
  - Approach: `dirTarget.list` reads through `readDir`, which checks the
    directory's entries first (isStoreNameTaken, now documented for a
    backup too), naming every one under `dbBkFile` as configured, before
    lost+found, empty and other subdirectories are judged, so a tick
    (prepareBackup's first listing) and a restore (copyStoreBackup) fail
    before changing anything. The open's restore returns it through
    `unreadableOr` unchanged (not errStoreCorrupt; over a damaged store
    it is joined with the damage, as any failed restore is).
    `dirHoldsNothing` no longer counts such an entry as nothing, so a
    restore lists, and refuses, rather than starting new.
    `backupContent`/`dirContentAt` (the dev wipe's judgment) is
    unchanged. This reverses, for a subdirectory under a store backup's
    name, the pass-5 incidental rule that a tick counts it as not a
    store's; no existing test asserted that case.
  - Mutants (scratch `<scratchpad>/bkreg/mut`, removed; tests `-run
    'TestLogStoreBackupNamesNotRegular|TestDirTargetWritesNoLink|
    TestStoreOpenRefuses|TestLogStoreIncrementalBackup|TestStoreOpen'`):
    list without the check KILLED; check ignoring symlinks KILLED;
    ignoring directories KILLED; dirHoldsNothing without it KILLED; put
    without the final-name check KILLED; writePacedFile without the
    Lstat check (O_NOFOLLOW only) KILLED; remove without the check
    KILLED; s3 put removing the upload name after a refused write KILLED;
    adviseStart not advising errBackupNameTaken KILLED; naming only the
    first entry KILLED; wrapping errStoreCorrupt KILLED; refuseNotRegular
    with Stat KILLED; naming by bare name KILLED; check after holdsNoData
    KILLED; refuseNotRegular accepting directories KILLED. Survivor,
    equivalent unless the entry is swapped in between the check and the
    open: writePacedFile without O_NOFOLLOW. (Mutants ran before a
    lint-only refactor moving list's ReadDir and check into `readDir`.)
  - Gates (final code): targeted `-run 'TestLogStoreBackupNamesNotRegular|
    TestDirTargetWritesNoLink'` ok; `-run '(?i)Backup|Restore|StoreOpen|
    DevWipe|Wipe|Content|Convert|Symlink|Export|ReadStore|Compact|
    Recover'` ok (97.9s, before the lint refactors). `go vet ./...` clean
    with tags netgo; netgo,race; netgo,reliability;
    netgo,reliability_repro; netgo,reliability_repro,reliability. `make
    lint` 3 times, each with a fresh GOLANGCI_LINT_CACHE: 0, 0, 0 issues
    (an earlier round's gocyclo on list and a wsl blank line fixed by
    `readDir` and a blank line). cleanorder on every edited .go file (no
    change). farmgate (runs/bkreg/summary.txt; race.log read, no DATA
    RACE, FAIL or panic, then pruned to summary.txt): test PASS (1389
    passed, 26 skipped, 37 packages), race PASS (1389 passed, 25
    skipped). An earlier farmgate run was interrupted for the last
    refactor (its race.log read: no DATA RACE; its one `--- FAIL` the
    child TestAddLatency1000FailsOverItsLimit expects). go.sum
    unchanged.
  - Review round 1: FAIL, one finding. Later ticks do not list the
    backup: `checkBackupStillOurs` reads IDENTITY through
    `readBackupFile` -> `downloadBackupFile` -> `dirTarget.download` ->
    `copyFile`, which followed a symbolic link. An IDENTITY moved outside
    and replaced by a link to it gave later ticks nil, leaving a backup a
    restore refuses, unwarned; a link to a foreign identity gave a
    misleading errBackupClaimed; the spec's "never read" was violated.
  - Fix (round 1), per orchestrator ruling:
    - `dirTarget.download` runs `refuseNotRegular(path,
      errBackupNameTaken)` first, then opens the source
      O_RDONLY|O_NOFOLLOW and copies it itself (no longer `copyFile`,
      which a test still uses). This covers mid-run ticks' IDENTITY and
      VERSION reads and a restore's copies after its listing.
    - `startAgainIfIdentityGone` returns a readErr wrapping
      errBackupNameTaken as it is, before listing: the IDENTITY is
      refused, not gone, so the backup is neither made again nor called
      claimed, and the message is not doubled by the listing's refusal.
    - Spec E2 bullet narrowed: the first tick's listing and every restore
      refuse any such entry; later ticks refuse only those they read
      (IDENTITY each tick), write or delete; a VERSION swapped for a link
      mid-run is not read by them, and the next first tick or restore
      refuses it. E4's sentence and Recovery step 1's pointer likewise.
      No per-tick VERSION Lstat.
    - Tests (in `TestLogStoreBackupNamesNotRegular`): IDENTITY replaced
      mid-run by a link to an outside copy of itself, and by a link to a
      file holding another store's identity: the next tick's error equals
      exactly "the backup holds entries other than regular files under
      names a store backup writes, which have been left untouched:
      <dbBkFile>/IDENTITY; move them aside", wraps errBackupNameTaken,
      not errBackupClaimed, and the link and its target are unchanged.
  - Red (round 1; scratch copy of the round's code with download and
    startAgainIfIdentityGone reverted, `-run
    TestLogStoreBackupNamesNotRegular -v`): FAIL. Copy case: the tick
    returned nil ("you provided: '<nil>'"). Foreign case: `the backup no
    longer holds this store's identity, so another store is shipping to
    it; ... backup file .../db_bk` (errBackupClaimed), not
    errBackupNameTaken.
  - Mutants (round 1, scratch `<scratchpad>/bkreg/mut`, removed; same
    test set as above): download without the Lstat check (O_NOFOLLOW
    only) KILLED; download checking with Stat, following links, KILLED;
    startAgainIfIdentityGone listing after a refused read KILLED (exact
    message); refuseNotRegular with Stat for all callers KILLED; download
    refusal wrapping errStoreCorrupt KILLED. Survivor, equivalent unless
    the entry is swapped in between the check and the open: download
    without O_NOFOLLOW.
  - Files added this round: jobqueue/store_backup_tick.go.
  - Gates (round 1): targeted tests ok; `go vet ./...` clean with tags
    netgo; netgo,race; netgo,reliability; netgo,reliability_repro;
    netgo,reliability_repro,reliability. `make lint` 3 times, each with a
    fresh GOLANGCI_LINT_CACHE: 0, 0, 0 issues. cleanorder on every edited
    .go file (no change). farmgate (runs/bkreg2/summary.txt; race.log
    read, no DATA RACE, FAIL or panic, then pruned to summary.txt): test
    PASS (1389 passed, 26 skipped, 37 packages), race PASS (1389 passed,
    25 skipped). go.sum unchanged.

- [x] `retrieveCompleteJobsByKeys` (via `historyRead.decodableJobs`,
  store_history_read.go ~769) reads each folded key through `r.job` ->
  `histIndex.record`: one segment-file open/close plus a whole 64KiB block
  decompress per key, never batching by block, so 9,000 keys in 37 blocks
  cost 9,000 block reads (562ms on local disk vs 17ms / 31 reads for
  `historyJobs` on the same store), linear in keys and an NFS round trip
  each. Callers: completeJobsByKeys (server.go), subscriptionCatchUpByKeys
  (serverCLI.go), running_dependent.go.
  - Source: PR review pass 6, area A4.
  - Red: scratchpad probe `p6-a4/zz_p6a4_probe_test.go`
    (`TestZZP6A4ByKeysPerKeyBlockReads`): `keys=9000 segment blocks=37
    byKeys: reads=9000 took=562.342657ms; historyJobs: reads=31
    took=17.02151ms` / `Expected '9000' to be less than or equal to '37'`.
  - Red (test): `TestRetrieveCompleteJobsByKeysBlockReads`
    (jobqueue/store_history_blocks_test.go) on HEAD's code (scratch copy):
    `Expected '3000' to be less than or equal to '13'` (3,000 sealed keys,
    13 blocks); its other Conveys pass on HEAD, pinning today's results.
  - Approach: `decodableJobs` first reads every key's segment entry (sealed
    or open, not in the overlay copy) through `histIndex.eachRecord`, each
    block once (`decodableSegJobs`), decoding one job per occurrence of the
    key in keys (`addDecodableSegJobs`, `decodableSegJob`), from cloned
    bytes, as the per-key read did; only errFlatMalformed is skipped, every
    other decode or read error is returned (eachRecord/blockRecords map
    ErrBadRef to errStoreCorrupt). It then walks keys in order: an overlay
    key reads through `r.job` as before (errFlatMalformed skipped), a
    segment key takes its next decoded job, a key with no entry is skipped
    (`decodableJob`). Repeated keys still give one distinct job per
    occurrence; unlooked keys are untouched, as `r.job` ignored them.
  - Tests (`TestRetrieveCompleteJobsByKeysBlockReads`, histGrowStore of
    1,000 plus 20 folded into the open segment and 20 unfolded): block
    reads <= the sealed segment's blocks for all 3,000 sealed keys, in
    shuffled order, results equal to a rep-group read's in keys' order;
    sealed, open, unfolded, missing and repeated keys mixed (two distinct
    jobs per repeat); a sealed record planted with flat version 0
    (`plantRecordVersion`, block recompressed with zstd to fit) skipped,
    the others returned; one planted with flatVersion+1 fails with
    errStoreVersionTooNew; an EIO (wal.SetTestReadHook) on .hist reads,
    and separately on the log files the unfolded entry is read from, is
    returned, not errStoreCorrupt, with no jobs.
  - Timing (probe scenario, 9,000 keys in 37 blocks, local disk, 3 runs
    each): before 558-608ms, 9,000 block reads; after 26-32ms, 31 block
    reads (historyJobs on the same store 15-19ms, 31 reads).
  - Mutants (scratch copy `<scratchpad>/bykeys/mut`, removed; tests
    TestRetrieveCompleteJobsByKeysBlockReads, TestStoreCheckIfComplete,
    TestHistoryBlockReads, TestHistoryMixedCodecs): per-key reads for
    segment keys KILLED; callback swallowing non-decode errors KILLED;
    segment read error ignored KILLED; malformed segment record not
    skipped KILLED; one decode per key not per occurrence KILLED; repeated
    key reusing its first job KILLED; overlay malformed not skipped
    KILLED; overlay keys taken from segment jobs KILLED; overlay read
    error swallowed KILLED; nil jobs appended KILLED. Survivor, equivalent
    in results: decoding from the cached block's bytes without cloning
    (the cache's blocks are never changed; the clone stops jobs pinning
    them, as segJobs does).
  - Gates: `go vet ./...` clean with tags netgo; netgo,race;
    netgo,reliability; netgo,reliability_repro;
    netgo,reliability_repro,reliability. `make lint` 3 times, each with a
    fresh GOLANGCI_LINT_CACHE: 0, 0, 0 issues (after splitting two
    gocognit hits). cleanorder on both edited .go files. farmgate
    (runs/bykeys/summary.txt; race.log read, no DATA RACE, FAIL or panic,
    then pruned to summary.txt): test PASS (1390 passed, 26 skipped, 37
    packages), race PASS (1390 passed, 25 skipped). go.sum unchanged.
  - Files: jobqueue/store_history_read.go,
    jobqueue/store_history_blocks_test.go.

- [x] The development wipe hangs forever on a named pipe (or a symlink to
  one) at VERSION or IDENTITY in the db dir or the backup dir: `ownedIn`
  (store_content.go ~428) opens the entry to read its start whatever its
  type, and opening a FIFO for reading blocks. A dangling link there alone
  fails the wipe with a raw `open .../VERSION: no such file or directory`.
  - Source: PR review pass 6, area A5 (finding 1).
  - Red: scratchpad `p6-a5/p6a5_red_test.go`
    `TestP6A5WipeFifoAtVersionInDBFile` / `...InBackupDir`: `development
    wipe of a db dir holding a named pipe at VERSION did not return within
    5s` (both FAIL at 5.02s).
  - Red (repo): new `TestStoreDevWipeNotRegular` (store_wipe_test.go),
    each wipe run in a goroutine given 10s (`wipeDevStoreWithin`); on a
    timeout the test opens the pipe O_RDWR, which never blocks, to unblock
    the reader, so no goroutine is left. Table {named pipe, symbolic link
    to one outside the directory, dangling symbolic link} x {VERSION,
    IDENTITY} x {db dir, backup dir}, each alone and beside a store's
    `backup-cuts`. Before the fix (scratchpad `fifo/red-evidence.log`,
    ownedIn's new parameter unused): every pipe and link-to-pipe leaf hung
    (`development wipe did not return in time`, 16 leaves); the dangling
    link failed with the raw `open .../VERSION: no such file or directory`
    (db: `wipe development db ...`; backup: in the warn), also beside
    `backup-cuts`, as VERSION and IDENTITY sort before it. Also red: ownedIn
    given a regular entry since swapped for a pipe or a link to one did not
    return (4 leaves). 30 failures with the compact item's 2, 201s. The
    socket kind and the writer-held pipe below were added after the fix and
    are proven by the mutants that kill them.
  - Approach (ruling 1): `dirContentAt` records, per name, whether the
    listing's DirEntry type is regular, and `ownedIn(dir, name, regular)`
    counts a VERSION or IDENTITY that is not as no store's (false, nil),
    never opening it. As defence against a swap after the listing,
    `readFileStart` opens O_RDONLY|O_NOFOLLOW|O_NONBLOCK and returns
    `errNotRegularFile` for ELOOP (a link) or a non-regular Fstat (a pipe),
    which `ownedIn` also counts as no store's. A directory holding only
    such an entry is then `storeDirForeign`, so the wipe refuses it as any
    directory that is not a store's: dbFile fails with errNotStoreOrFile
    ("holds VERSION and none of a store's files ... left untouched"); a
    backup is warned of ("Failed to remove database backup file") and
    left. Beside a store's file the directory is a store's and the wipe
    removes the entry (the link, not its target), as accepted before. The
    open path is unchanged: `refuseStoreNamesTaken` still refuses a
    non-regular store name first.
  - Tests besides the table: a socket (mknod S_IFSOCK) at the name, which
    the open defence alone cannot cover (open fails ENXIO), proves the
    listing check; ownedIn told an entry is regular when it is now a pipe,
    a link to one, or a dangling link returns (false, nil) within 10s; and
    a pipe whose writer has written "wr-store 1\n" and keeps it open is
    still no store's (proves the Fstat check: without it the read takes
    the VERSION, then blocks).
  - Spec: E3 "Amended 2026-12-05 (PR review pass 6, A5)".
  - Files: jobqueue/store_content.go, jobqueue/store_wipe_test.go,
    .docs/customdb/spec.md.
  - Review round 1: FAIL on one test gap (F1): the Fstat check was tested
    with named pipes only, so a mutant testing `ModeNamedPipe` instead of
    `!IsRegular()` survived. Round 2: the swap table gained a directory
    kind (VERSION or IDENTITY listed as regular, then a directory): the
    mutant now fails it with `read .../VERSION: is a directory`, KILLED.
    N2: the kinds carry per-kind `openable`, `listed` and `special`
    fields, replacing the `storeWipeOpenableKinds = 3` prefix count, so
    the list can be reordered.
- [x] `wr manager compact` fails on a store the manager opens fine when the
  store dir holds an unreadable subdirectory wr did not write (e.g. a mount
  point's `lost+found`): `treeBytes` (store_compact.go ~579) WalkDirs the
  whole tree, returns the first read error, and counts files the store did
  not write.
  - Source: PR review pass 6, area A5 (finding 2).
  - Red: `TestP6A5CompactUnreadableSubdir`: open+close succeeds, then
    `CompactDBFileStats` fails `open .../queue.db/lost+found: permission
    denied`.
  - Red (repo): `TestStoreCompactDirectory`, new Convey "Given a store
    directory holding, besides its own files, a file no store writes and a
    subdirectory holding one": BeforeSize was 118 for 72 bytes of store
    files (`notes.txt` and `sub/a.txt` counted); with a 0-mode `lost+found`
    holding a file (`conveyUnlessRoot`, mode restored in `Reset`)
    `CompactDBFileStats` failed `open .../queue.db/lost+found: permission
    denied`. FAIL.
  - Approach (ruling 2): `treeBytes` returns a bbolt file's own size (Stat),
    else `storeFilesBytes(dir)`: the total of the top-level regular files
    named as a store writes them (`isStoreWritten`), from one `os.ReadDir`,
    no walk. The backup stage (a subdirectory) is not counted: the
    CompactStats doc says "a store directory's files". Both sides use
    treeBytes, so BeforeSize and AfterSize, and `wr manager compact`'s
    "compacted <db>: X -> Y", count the same files. The test-only callers
    (reliability_repro fixtures sizing store dirs they made) are unaffected.
  - Spec: E6 "Amended 2026-12-05 (PR review pass 6, A5)". CompactStats doc
    unchanged in meaning; treeBytes doc rewritten.
  - Review round 2 (N1): `treeBytes` renamed `storeBytes` (it sizes the
    database: a bbolt file, or a store directory's files), doc updated;
    the two reliability_repro test callers follow.
  - Files: jobqueue/store_compact.go, jobqueue/store_compact_test.go,
    .docs/customdb/spec.md.
  - Mutants (both items; scratch copy `<scratchpad>/fifo/mut`, removed;
    `-run 'TestStoreDevWipeNotRegular|TestStoreCompactDirectory|
    TestStoreCompact$|TestStoreDevWipe$|TestStoreRefuseNotStoreBackup|
    TestStoreOpenDirectoryWithoutVersion|TestStoreOpenUnreadable'`, baseline
    passes): listing type ignored (regular always true) KILLED (socket);
    ownedIn ignoring `regular` KILLED; no O_NOFOLLOW KILLED; no O_NONBLOCK
    KILLED; no Fstat regular check KILLED (writer-held pipe); ELOOP
    returned raw KILLED; ownedIn returning errNotRegularFile KILLED; a
    non-regular VERSION/IDENTITY owned KILLED; storeFilesBytes counting
    every regular file KILLED; old WalkDir treeBytes KILLED; bbolt file
    sized 0 KILLED. Survivors, equivalent: storeFilesBytes without its
    IsRegular check (a non-regular store name makes compact fail
    errStoreNameTaken, discarding the stats, and Info is an Lstat, which
    reads nothing); an `entry.Info` error skipped rather than returned
    (only an entry vanishing between ReadDir and Lstat, which the store
    lock compact holds prevents).
  - Gates (both items, uncommitted tree): `go vet ./...` clean with tags
    netgo; netgo,race; netgo,reliability; netgo,reliability_repro;
    netgo,reliability_repro,reliability. `make lint` 3 times, each with a
    fresh GOLANGCI_LINT_CACHE: 0, 0, 0 issues (after splitting
    `storeFilesBytes` out of `treeBytes` for gocyclo). cleanorder on every
    edited .go file. farmgate (runs/fifo/summary.txt; race.log read, no
    DATA RACE, FAIL or panic, then pruned to summary.txt): test PASS (1391
    passed, 26 skipped, 37 packages), race PASS (1391 passed, 25 skipped).
    go.sum unchanged.

- [x] A development wipe deletes whatever non-directory sits at dbFile,
  even a named pipe, socket or device node wr never wrote: `removeStoreFiles`
  (store_wipe.go) `os.Remove`s any non-directory path.
  - Source: PR review pass 6, review of the A5 FIFO fix (reviewer N3,
    pre-existing). Probe: a FIFO at dbFile was removed and a new store made.
  - Ruling (coordinator): at dbFile the wipe removes only a regular file
    (the bbolt file wr wrote) or a symbolic link (the link only); any other
    non-directory makes it refuse, naming dbFile as configured and saying
    it was left untouched, in errNotStoreOrFile's style. The same rule for
    the backup path.
  - Red (repo): `TestStoreDevWipeNotRegular` Conveys "Given a development
    db file that is {a named pipe, a symbolic link to a named pipe, a
    socket}, with a bbolt file kept for rollback beside it", through
    `openStoreBounded` (so dbFile is resolved, as in a manager start):
    all 3 FAIL, the open succeeding (scratchpad `fifo/red-evidence-n3.log`):
    the wipe removed the pipe or socket, or, for the link, the pipe it led
    to, and made a new store there. The backup-path twins ("Given a
    development store whose backup path is ...") passed before the fix:
    `dirTarget.form` Stats the path and refuses anything neither a
    directory nor a regular file (errNotABackup, "neither a directory nor
    a regular file"), so the wipe warns and leaves it before
    `removeAll`.
  - Approach: `removeOwned(path, name, storeDir, ...)` first calls the new
    `refuseNotRemovable(path, name, storeDir)`: an Lstat of path; absent,
    a directory, a regular file or a symbolic link pass; anything else is
    `errNotStoreOrFile` (storeDir) or `errNotABackup` ("backup <name>"),
    "<name> is neither a directory, a regular file nor a symbolic link; it
    has been left untouched", before anything is removed, leftovers and
    bolt-pre siblings included. The wipe passes `cfg.configuredDBFile` as
    name, `dirTarget.removeAll` its path; the wipe wraps it as before
    ("wipe development db <configured>: ..."). Through dbFile's
    resolution the wipe sees a link's target, so a link to a pipe is
    refused, leaving link and pipe (stricter than "the link only", which
    applies to a link at the backup path, where `form` sees a dangling
    link as absent and a link to a regular file as a one-file backup).
    In the backup path the check is defence only: `form` refuses first.
    `removeStoreFiles`'s `os.Remove` of a non-directory is now reached
    only for a regular file or link.
  - Tests besides the reds: backup path a symbolic link to a regular file
    elsewhere, and a dangling one: the wipe removes the link only, with
    no warning, keeping the target (pre-existing behaviour, pinned so the
    symlink allowance cannot be dropped).
  - Spec: E3 "Also amended 2026-12-05 (PR review pass 6, A5 follow-up)".
  - Files: jobqueue/store_wipe.go, jobqueue/store_backup.go,
    jobqueue/store_wipe_test.go, .docs/customdb/spec.md.
  - Mutants (scratch copy `<scratchpad>/fifo/mut`, removed; `-run
    'TestStoreDevWipeNotRegular|TestStoreDevWipe$|TestStoreRefuseNotStoreBackup|
    TestStoreOpenDirectoryWithoutVersion|TestStoreRestoreRemoves|
    TestLogStoreIncrementalBackupFreshLocation|TestStoreOpenUnreadable'`,
    baseline passes): F1 (`ModeNamedPipe` for `!IsRegular()` in
    readFileStart) KILLED; check not applied KILLED; sockets allowed
    KILLED; named pipes allowed KILLED; error naming the resolved path
    not the configured one KILLED (link kind); errNotABackup for dbFile
    KILLED; symbolic links not allowed KILLED (only after the backup-link
    leaves were added; it first SURVIVED); regular files not allowed
    KILLED; directories not allowed KILLED; an absent path not allowed
    KILLED.
  - Gates (round 2, all three items, uncommitted tree): `go vet ./...`
    clean with tags netgo; netgo,race; netgo,reliability;
    netgo,reliability_repro; netgo,reliability_repro,reliability. `make
    lint` 3 times, each with a fresh GOLANGCI_LINT_CACHE: 0, 0, 0 issues.
    cleanorder on every edited .go file. farmgate (runs/fifo2/summary.txt;
    race.log read, no DATA RACE, FAIL or panic, then pruned to
    summary.txt): test PASS (1391 passed, 26 skipped, 37 packages), race
    PASS (1391 passed, 25 skipped). go.sum unchanged.
  - Review round 2: FAIL on N3 (R1, blocking): only `path` was checked;
    the leftovers beside it (`.converting`, `.restoring`, `.corrupt`,
    `.sync`) and each non-directory `.bolt-pre-*` sibling still went to
    `os.RemoveAll` whatever their type, in the wipe and in
    `dirTarget.removeAll`. Reviewer red (scratchpad
    `fiforev2/zz_rev_test.go.txt`): a pipe at db + .bolt-pre-dev, .sync,
    .converting, .restoring and at backup + .bolt-pre-dev was removed and
    the wipe returned nil. R2 (wording): a dbFile link to a pipe was
    reported as "<configured> is neither a directory, a regular file nor a
    symbolic link", which is false of the link.
  - Ruling (coordinator): every path the wipe removes gets the same check;
    anything not absent, a directory, a regular file or a symbolic link
    makes it refuse, naming it as configured plus its suffix, leaving it,
    all checks before any removal; a link at dbFile is reported as
    "<configured> leads to <resolved>, which is neither a directory nor a
    regular file".
  - Red (repo): `TestStoreDevWipeNotRegular` Conveys "Given a development
    bbolt {db file, backup} with {a named pipe, a socket} at its path plus
    <suffix>, beside other leftovers": db with each of .converting,
    .restoring, .corrupt, .sync, .bolt-pre-dev, .bolt-pre-v0.38.0, backup
    with each .bolt-pre-*, 16 leaves, each beside regular .corrupt and
    .bolt-pre-* leftovers; the wipe must return the refusal (db) or warn
    (backup) and leave the whole directory unchanged (storeDirIdentity).
    Run against the round-2 code (the mutant dropping the leftover checks,
    which is that code; scratchpad `fifo/red-evidence-r1.log`): all 16
    FAIL (db: `wipe development db` returned nil; backup: no "Failed to
    remove database backup file" warning).
  - Approach: `removeOwned` builds its leftover paths (`leftoverPaths`:
    path + each suffix, then `boltPreSiblings`), then
    `refuseAnyNotRemovable(path, name, storeDir, leftovers)` checks path
    (named as name) and each leftover (named by its own path, which is
    name plus its suffix unless dbFile is a link, when the leftovers sit
    beside the target) before any `os.RemoveAll`. `refuseNotRemovable`
    words a path other than its name (the target of a dbFile link) as
    "<name> leads to <path>, which is neither a directory nor a regular
    file; it has been left untouched", else as before. The dbFile leaf
    now asserts the whole error, advice included, in both forms
    (`ShouldEqual`). wipeDevStore's doc now states the symlink allowance
    and the leftovers.
  - Spec: E3 "Also amended 2026-12-05" extended to the leftovers, the
    bolt-pre files, check-all-first, the naming and the link wording.
  - Mutants (scratch `<scratchpad>/fifo/mut`, removed; `-run
    'TestStoreDevWipeNotRegular|TestStoreDevWipe$|TestStoreRestoreRemoves|
    TestStoreOpenUnreadable'`, baseline passes; rerun after the gocyclo
    split): leftovers not checked KILLED (16 failures); each leftover
    checked just before its removal (half-wipe) KILLED; only the first
    leftover checked KILLED; the first leftover skipped KILLED; leftovers
    named as dbFile KILLED; path checked after the leftovers are removed
    KILLED; "leads to" form never used KILLED; always used KILLED.
  - Gates (round 3, all three items, uncommitted tree): `go vet ./...`
    clean with tags netgo; netgo,race; netgo,reliability;
    netgo,reliability_repro; netgo,reliability_repro,reliability. `make
    lint` 3 times, each with a fresh GOLANGCI_LINT_CACHE: 0, 0, 0 issues
    (after splitting `leftoverPaths` and `refuseAnyNotRemovable` out of
    `removeOwned` and naming the pipe kind as a constant). cleanorder on
    every edited .go file. farmgate (runs/fifo3/summary.txt; race.log
    read, no DATA RACE, FAIL or panic, then pruned to summary.txt): test
    PASS (1391 passed, 26 skipped, 37 packages), race PASS (1391 passed,
    25 skipped). go.sum unchanged.

- [x] `wr manager compact` on an unreadable bbolt dbFile says "resolve the
  reported problem and start wr again": the conversion read path
  (`convertOnOpen` -> ... -> `hasBoltMagic` -> `readFileAt` ->
  `unreadableOr` -> `unreadableError`, store_open.go ~282) bakes the manager
  start advice into ErrDBUnreadable, so compaction (and, unproven, the backup
  tick's `moveAside`/`uploadBolt` and restore's `hasBoltMagic` calls) give
  start advice outside a manager start. Develop's compact returned bbolt's
  raw open error.
  - Source: PR review pass 6, area A6.
  - Red: scratchpad `p6-a6/zz_p6a6_test.go.txt`
    (`TestP6A6CompactUnreadableAdvice`, dbFile chmod 000): `Expected 'could
    not open the database .../001/db (open .../001/db: permission denied);
    it has been left untouched, so resolve the reported problem and start wr
    again' NOT to contain substring 'start wr again' (but it did)!`
  - Ruling (coordinator): start advice only for a manager start (E2,
    amended 2026-12-05); fix at the root: ErrDBUnreadable is worded
    without the advice and `adviseStart` adds it, so a manager start's
    message is byte-identical; compaction, export/read, the backup tick
    and the restore give none; remove per-path special-casing this makes
    redundant; never let a read error become errStoreCorrupt.
  - Red (repo, before the fix, scratchpad `advice/red.log`):
    `TestStoreLockErrorAdvice`'s new "Given a bbolt db file that cannot be
    read" compaction leaf got `could not open the database .../005/db (open
    .../005/db: permission denied); it has been left untouched, so resolve
    the reported problem and start wr again`; the new
    `TestLogStoreIncrementalBackupUnreadableBolt` (mode-0 regular file at a
    local db_bk; the tick's `dirTarget.moveAside` -> `hasBoltMagic`) got the
    same advice naming db_bk; the lock leaves for compaction, export and
    read failed, the error being the raw `open .../store.lock: permission
    denied`, not ErrDBUnreadable. Both manager-start leaves passed (the
    unchanged message).
  - Approach: `unreadableError` returns a `*dbUnreadableError` whose text
    is "could not open the database <name> (<cause>); it has been left
    untouched" and which unwraps to ErrDBUnreadable and the cause.
    `adviseStart` (openStore, the manager start only) appends ", so
    resolve the reported problem and start wr again" to an error holding
    one (`errors.AsType`), so a start's message is as before. Only that
    type gets it: `keptBoltNotRegular`'s ErrDBUnreadable, which never had
    the advice, still has none. The special-casing made redundant:
    `takeStoreLock` was used by compaction and `openStoppedStore` only to
    avoid the advice (incidentals 2d.2, pass 4 A9); both now use
    `lockStore`, so a lock-file error is the same advice-free
    ErrDBUnreadable everywhere (`takeStoreLock` stays as lockStore's
    helper). `TestStoreCompact`'s unwritable-directory leaf now expects
    that ErrDBUnreadable. Not reachable: `uploadBolt` reads the S3 object
    wr itself just downloaded into the stage, so it cannot be unreadable;
    the restore (`fillFromFile`) runs only inside a manager start, whose
    message keeps the advice via adviseStart.
  - Producers checked: `unreadableError` (via `openErrorThatIsNotCorruption`,
    `boltOpenErrorThatIsNotCorruption`, `fillRestoring`), `unreadableOr`
    (store.go lockStoreResolving; store_open.go dbFileFormOf, openLogStore
    paths, readFileAt, lockStore; store_convert.go 276/355/406/1931;
    store_restore.go 261/295), `keptBoltNotRegular` (own advice, no
    start advice). Consumers: `unreadableOr` (errors.Is), `adviseStart`,
    tests. No consumer in cmd/ or developers/; no other "start wr again"
    tied to ErrDBUnreadable.
  - Behaviour changes: compaction, export, read and a backup tick no
    longer advise starting wr again on an unreadable file; compaction,
    export and read lock-file errors are now ErrDBUnreadable ("could not
    open the database <db> (open <db>.lock: ...); it has been left
    untouched") instead of the raw open error; the conversion's "database
    upgrade failed" log line at a manager start no longer carries the
    advice (it is logged before openStore adds it). A manager start's
    returned message is unchanged, except if a second, joined error (a
    failed lock release or `.restoring` removal) follows the unreadable
    one, when the advice now comes last.
  - Spec: E2 "Amended 2026-12-06 (PR review pass 6, A6)"; E6's compact
    lock sentence now says its errors give no start advice.
  - Tests: `TestStoreLockErrorAdvice` (compaction leaf added to the lock
    case, exact message for all three, manager-start leaf with the exact
    full advice; new unreadable-bbolt case: compaction exact, not
    errStoreCorrupt, manager start exact with advice);
    `TestLogStoreIncrementalBackupUnreadableBolt` (new); `TestStoreCompact`
    (lock leaf); `TestStoreConvert` kept-bolt leaves assert the message
    ends "... have been left untouched" (no start advice).
  - Mutants (scratch copies `<scratchpad>/advice/mut`, `mut2`, removed;
    `-run 'TestStoreLockErrorAdvice$|TestLogStoreIncrementalBackupUnreadableBolt$|
    TestStoreCompact$|TestStoreConvert$|TestStoreConvertSymlinkedDBFileErrors$|
    TestStoreOpenUnreadable$'`, baseline passes): adviseStart adds no
    advice KILLED; Error() keeps the advice (root unfixed) KILLED;
    adviseStart advises any ErrDBUnreadable (keptBoltNotRegular too)
    KILLED; compaction takes the lock raw KILLED; export/read take the
    lock raw KILLED; Unwrap drops ErrDBUnreadable KILLED; Unwrap drops the
    cause KILLED; advice text altered (byte identity) KILLED. M1 and M3
    rerun after the errcheck fix to adviseStart's condition: KILLED.
  - Gates (uncommitted tree): `go vet ./...` clean with tags netgo;
    netgo,race; netgo,reliability; netgo,reliability_repro;
    netgo,reliability_repro,reliability. `make lint` 3 times, each with a
    fresh GOLANGCI_LINT_CACHE: 0, 0, 0 issues (after the first run's
    errcheck on `_, ok := errors.AsType`, fixed as `isBoltReadError`
    does). cleanorder on every edited .go file. farmgate
    (runs/advice/summary.txt; race.log read, no DATA RACE, FAIL or
    panic, then pruned to summary.txt): test PASS (1392 passed, 26
    skipped, 37 packages), race PASS (1392 passed, 25 skipped). go.sum
    unchanged.
  - Files: jobqueue/store.go, store_open.go, store_compact.go,
    store_export.go; tests store_open_test.go, store_backup_tick_test.go,
    store_compact_test.go, store_convert_test.go; .docs/customdb/spec.md.

- [x] A named pipe at `dbFile.converting/SOURCE` hangs a manager start
  forever with the store lock held: `pendingConversion`
  (store_convert.go ~271) `os.ReadFile`s SOURCE whatever its type.
  - Source: PR review pass 6, area A7 (finding 1).
  - Red: scratchpad `p6-a7/zz_p6a7_test.go.txt`
    `TestP6A7FifoAtConvertingSource`: `manager start with a named pipe at
    .../db.converting/SOURCE did not return within 5s`.
  - Ruling (coordinator): read SOURCE as `readFileStart` does; a SOURCE
    that is not a regular file fails the start, naming it, saying it has
    been left untouched and removing nothing, worded like
    `keptBoltNotRegular`; a read error never becomes errStoreCorrupt and
    the start never hangs.
  - Red (repo, before the fix, scratchpad `convleft/red.log`, summary
    `convleft/red-summary.txt`; only `errLeftoverNotWrs` and
    `storeConvertSourceMax` were defined so it compiled): the new
    TestStoreConvert leaves "when the SOURCE of a conversion that crashed
    after step 3 has since been swapped for <kind>": a named pipe and a
    link to one hung (`returned` false after 10s); a socket got the raw
    `open .../SOURCE: no such device or address`; a directory got
    ErrDBUnreadable `(read .../SOURCE: is a directory)` without
    errNotRegularFile; a dangling link was taken for a missing SOURCE, so
    `.converting` was removed and an empty store opened (nil error, the
    kept bbolt file orphaned); a link to a regular file naming the pre
    name was followed and the conversion resumed (then refused by
    errStoreNameTaken for the SOURCE link). The overlong-SOURCE leaf got
    `lstat .../queue.db.bolt-pre-devxxx...: file name too long`.
  - Approach: `pendingConversion` reads SOURCE with
    `readFileStart(..., storeConvertSourceMax)` (O_NOFOLLOW|O_NONBLOCK,
    Fstat regular check). `errNotRegularFile` becomes the new
    `sourceNotRegular`: "could not open the database <.converting>/SOURCE
    (not a regular file); an interrupted conversion writes it as a regular
    file naming the bbolt file it kept, so move it away and put that back
    to resume converting it, or remove <.converting> if <dbFile> is the
    database to use; it, <.converting> and <dbFile> have been left
    untouched" (ErrDBUnreadable, own advice, no start advice, as
    `keptBoltNotRegular`). `readFileStart` now maps ENXIO (a socket's
    open) to errNotRegularFile, as it does ELOOP. `storeConvertSourceMax`
    = 255 (NAME_MAX): at most 256 bytes are read, and `resume` refuses a
    name longer than 255 as errBadConvertSource. The ENOTDIR branch is
    gone: `.converting` is checked first (next item).
  - Tests (jobqueue/store_convert_test.go, TestStoreConvert): SOURCE
    swapped, after a crash after step 3, for each of
    `storeWipeNotRegularKinds` (named pipe, link to a named pipe, dangling
    link, socket, directory) plus a link to a regular file naming the pre
    name: the start returns within `fifoOpenWait` (`receiveUnblocking`
    unblocks a pipe on timeout), wraps ErrDBUnreadable and
    errNotRegularFile, not errStoreCorrupt, with the exact message, and
    the directory is unchanged (`storeDirIdentity`). New leaf: a SOURCE of
    the pre name plus 255 bytes is errBadConvertSource quoting exactly
    256 bytes, directory unchanged.
  - Behaviour changes: a symbolic link at SOURCE, even to a regular file
    naming the pre name, is no longer followed; a dangling one no longer
    lets `.converting` be removed; a SOURCE longer than 255 bytes is
    errBadConvertSource (only 256 bytes are read); `readFileStart` treats
    a socket (ENXIO) as not a regular file, so `ownedIn` of a VERSION or
    IDENTITY swapped for a socket after its listing says "not a store's"
    instead of failing with ENXIO.
  - Mutants and gates: see the next item.
- [x] A manager start deletes whatever non-directory sits at
  `dbFile.converting` (`pendingConversion` RemoveAlls it on ENOTDIR), and
  `undoRestoreLeftovers` (store_restore.go ~103) RemoveAlls `.restoring` and
  `.corrupt` whatever their type, though wr never writes a special file
  there.
  - Source: PR review pass 6, area A7 (finding 2; `.restoring`/`.corrupt`
    noted by the same reviewer).
  - Red: `TestP6A7FifoAtConverting`: `openStore err: <nil>` / `manager start
    removed the named pipe at .../db.converting it never wrote`.
  - Ruling (coordinator): wr makes `.converting` and `.restoring` only as
    directories, so a start removes them only if they are; `.corrupt` may
    be a set-aside store directory or regular file, so only those are
    removed; anything else refuses the start, naming it, saying it has
    been left untouched, removing nothing, all checks before any removal;
    start advice only via adviseStart.
  - Ticked items checked: no ticked item has wr leave another type at
    these names. `prepareRestore` makes `.restoring` with `os.Mkdir`;
    `begin` makes `.converting` with `os.Mkdir`; `setAside` renames the
    resolved dbFile, which `dbFileFormOf` has already required to be a
    directory or regular file, to `.corrupt`. The pass-1 nonstore item's
    note ("a `.corrupt` beside a foreign `dbFile` directory is removed")
    still holds for a directory or regular `.corrupt`. One existing leaf
    pinned the old behaviour: TestStoreConvert "when a regular file is at
    .converting, no conversion left it: it is removed and dbFile converts"
    (from fb894fb1, phase 1f.2, not a ticked bugfix); per the ruling it
    now expects the refusal.
  - Red (same run as the item above): TestStoreOpenRefusesLeftoversNotWrs
    (new, jobqueue/store_open_test.go) failed every refusal leaf: all 22
    manager-start and compaction leaves (11 leftover/kind pairs) returned
    a nil error where errLeftoverNotWrs was expected (the p6-a7 red test
    shows the pipe at `.converting` removed); with no dbFile, a pipe and a
    socket at `.corrupt` were put back as dbFile and then refused as
    errNotStoreOrFile ("... queue.db is neither a directory nor a regular
    file"), and a link to a directory was put back and opened (nil). The
    positive control (regular `.corrupt` removed) passed.
  - Approach: new sentinel `errLeftoverNotWrs` ("a name wr leaves beside
    the db file holds something wr never leaves there"), not
    errNotStoreOrFile, whose start advice is to move dbFile aside or
    configure another managerdbfile, which does not fit a leftover beside
    a good dbFile. `undoRestoreLeftovers`, the first step of both a
    manager start (`openLogStoreAt`) and a compaction (`compactLocked`),
    first calls the new `refuseLeftoversNotWrs`, which Lstats
    `.converting` and `.restoring` (absent or directory) and `.corrupt`
    (absent, directory or regular file), before any put back, rename or
    removal, there or in the conversion that follows. Message: "<sentinel>:
    <path> is not a directory, the only thing wr leaves there; it has been
    left untouched, so move it aside" (`.corrupt`: "is neither a directory
    nor a regular file, the only things wr leaves there"). `adviseStart`
    adds " and start wr again", as for errStoreNameTaken. The path is the
    leftover's own path: dbFile as configured plus its suffix, or beside
    the link's target when dbFile is a link, which is where it is (as the
    wipe and E1's messages name leftovers).
  - Tests: TestStoreOpenRefusesLeftoversNotWrs: for each of `.converting`,
    `.restoring`, `.corrupt` x {named pipe, socket, link to a directory,
    regular file (not `.corrupt`)}, beside a closed store with a backup
    and the other two leftovers as directories holding a file: a manager
    start and a compaction fail with errLeftoverNotWrs and the exact
    message (start advice only at the start), not errStoreCorrupt, the
    directory unchanged (`storeDirIdentity`). With no dbFile, a pipe,
    socket or link to a directory at `.corrupt`: the start refuses, nothing
    put back. Positive control: a regular `.corrupt` beside a store is
    removed and the store opens. TestStoreConvert: a regular file, pipe,
    socket or link to a directory at `.converting` beside a bbolt dbFile:
    the start refuses with the exact message, nothing converted, directory
    unchanged.
  - Behaviour changes: a manager start and `wr manager compact` refuse,
    rather than remove, a non-directory `.converting` or `.restoring`
    (including a regular file or a link to a directory) and a `.corrupt`
    that is neither a directory nor a regular file, and no longer put back
    such a `.corrupt` as dbFile. A development wipe keeps its own rule
    (it removes a link at these names). `PutBackSetAsideDB`, which a
    cloud deploy (cmd/cloud.go `bootstrapDBBackupLocation`) also calls on
    its own, now refuses to put back a `.corrupt` that is neither a
    directory nor a regular file, or a `.sync` that is not a regular file
    (round 2, below).
  - Mutants (all three items; scratch copy `<scratchpad>/convleft/mut`
    from `git archive HEAD` plus `git diff`, removed; `-run
    'TestStoreOpenRefusesLeftoversNotWrs$|TestStoreConvert$|TestStoreOpenRestore$|TestStoreCompact$|TestStoreDevWipeNotRegular$'`,
    baseline passes; failing assertions in brackets): M1 SOURCE read with
    os.ReadFile (root unfixed) KILLED (7); M2 errNotRegularFile not mapped
    to sourceNotRegular KILLED (6); M3 no leftover check KILLED (29); M4
    `.converting` allows a regular file KILLED (12); M5 `.restoring`
    allows a regular file KILLED (8); M6 `.corrupt` refuses a regular file
    KILLED (15); M7 check after the put back KILLED (3); M8 adviseStart
    gives errLeftoverNotWrs no start advice KILLED (18); M9 readFileStart
    without the ENXIO mapping KILLED (1); M10 no SOURCE length check
    KILLED (1); M11 Stat in place of Lstat KILLED (8); M12 `.converting`
    checked only in pendingConversion, after the restore removals, KILLED
    (8); M13 readFileStart without O_NOFOLLOW KILLED (4).
  - Gates (all three items, uncommitted tree; OS_* unset, empty scratch
    HOME, shared GOCACHE/GOMODCACHE/GOPATH): `go vet ./...` clean with
    tags netgo; netgo,race; netgo,reliability; netgo,reliability_repro;
    netgo,reliability_repro,reliability. `make lint` 3 times, each with a
    fresh GOLANGCI_LINT_CACHE: 0, 0, 0 issues (after naming the socket
    kind as the constant `storeWipeSocketKind` for goconst). cleanorder on
    every edited .go file. farmgate (runs/convleft/summary.txt; race.log
    read, no DATA RACE, FAIL or panic, then pruned to summary.txt): test
    PASS (1393 passed, 26 skipped, 37 packages), race PASS (1393 passed,
    25 skipped). go.sum unchanged.
  - Files: jobqueue/store.go, store_content.go, store_convert.go,
    store_open.go, store_restore.go, store_limits.go; tests
    store_convert_test.go, store_open_test.go, store_wipe_test.go,
    double_run_fixture_test.go; .docs/customdb/spec.md (E1 and E2
    amended 2026-12-06, PR review pass 6, A7).
  - Review round 1: FAIL. F1 (blocking): `PutBackSetAsideDB`, which
    cmd/cloud.go's `bootstrapDBBackupLocation` calls on its own before a
    deploy, still renamed a named pipe, socket or symbolic link at
    `.corrupt` to dbFile, which `uploadLocalDB` then read (a pipe hangs
    the deploy, a link to a directory is uploaded as the db). F2 (minor):
    `len(name) > storeConvertSourceMax` survived the `>=` mutant, which is
    not equivalent, as a real pre name can be exactly 255 bytes.
  - Round 2 red (run in a scratch copy as mutants of the round-2 tree;
    pre-F1 code = putBack checking nothing): `TestStorePutBackSetAsideDBNotWrs`
    failed 14 assertions: `PutBackSetAsideDB` returned nil for every
    special file or link at `.corrupt` or `.sync` (the reviewer's
    `TestZZCloudPutBackSpecialCorrupt` case), and a manager start put it
    back and then failed as errNotStoreOrFile, errStoreCorrupt or (a
    directory at `.sync`) "not a store directory" instead. F2: with `>=`,
    `TestStoreConvertLongestPreName`'s resume leaf got errBadConvertSource
    (`Expected: nil`).
  - Round 2 approach: `putBack(setAside, dbFile, dirOK)` calls
    `refuseLeftoverNotWrs(setAside, dirOK, true)` once dbFile is known to
    be absent, before renaming, so `PutBackSetAsideDB` (start and cloud
    alike) puts back only a `.corrupt` directory or regular file and a
    `.sync` regular file: `BackupDB` stages and renames a regular file to
    `.sync` (cmd/cloud.go `syncLocalDB`), and nothing else writes it.
    `refuseLeftoverNotWrs` now takes `dirOK, fileOK`; a `.sync` refusal
    says "is not a regular file, the only thing wr leaves there". Nothing
    is checked when dbFile exists, as nothing is then put back. No
    cmd-level test: `bootstrapDBBackupLocation` needs a cloud provider and
    server and dies on error, so the jobqueue tests of the exported
    function cover the path cmd/cloud.go takes.
  - Round 2 tests: `TestStorePutBackSetAsideDBNotWrs` (new): with no
    dbFile, a named pipe, socket, link to a directory or link to a regular
    file at `.corrupt`, and those plus a directory at `.sync`:
    `PutBackSetAsideDB` returns errLeftoverNotWrs with the exact message
    and a manager start the same plus " and start wr again", the
    directory unchanged; with a dbFile, a pipe at `.sync` is left and
    `PutBackSetAsideDB` returns nil. `TestStoreConvertLongestPreName`
    (new): a dbFile whose pre name is exactly 255 bytes, crashed after
    step 3, resumes and converts; with one byte more in SOURCE the start
    is errBadConvertSource, directory unchanged.
    `TestStoreOpenRefusesLeftoversNotWrs` gains: no dbFile, a set-aside
    store at `.corrupt`, and each kind at `.converting` or `.restoring`:
    the start refuses before putting the store back (this kills M7, which
    the putBack check had made survive). `TestStorePutBack` updated to the
    new signature.
  - Round 2 mutants (scratch copy `<scratchpad>/convleft/mut2`, removed;
    the round-1 `-run` plus `TestStorePutBackSetAsideDBNotWrs$`,
    `TestStoreConvertLongestPreName$`, `TestStorePutBack$`; baseline
    passes): F2 `>=` KILLED (1); pre-F1 putBack KILLED (14); M14 `.sync`
    allows a directory KILLED (10); M15 `.corrupt` put back refuses a
    directory KILLED (5); M16 putBack refuses a regular file KILLED (17);
    M17 putBack checks before looking for dbFile KILLED (1); round-1
    M1-M13 rerun: all KILLED, M7 after the new ordering leaf (8); M3 (34).
  - Round 2 gates (uncommitted tree): `go vet ./...` clean with all 5 tag
    sets. `make lint` 3 times, each with a fresh GOLANGCI_LINT_CACHE: 0,
    0, 0 issues (after naming `storeWipeDirKind` and `storeLinkToDirKind`
    for goconst, splitting `leftoverNotWrsWhat` out of
    `refuseLeftoverNotWrs` for gocyclo, and a wsl blank line).
    cleanorder on every edited .go file. farmgate
    (runs/convleft2/summary.txt; race.log read, no DATA RACE, FAIL or
    panic, then pruned to summary.txt): test PASS (1395 passed, 26
    skipped, 37 packages), race PASS (1395 passed, 25 skipped). go.sum
    unchanged.
- [x] Stale comments naming deleted identifiers: store_limits.go:110
  (`storeLimitGroup`, now `planLimitGroup`) and
  double_run_fixture_test.go:54-55 (`startDurabilityAckWait`).
  - Source: PR review pass 6, area A7 (findings 3, 4).
  - Fix: store_limits.go's `limitGroupOutcome` doc now says "what
    planLimitGroup decided"; double_run_fixture_test.go's
    `errStartNeverReturned` doc now says it stands in for the error of a
    runner's Execute that did not return within the test's wait (its only
    use, archive_before_start_test.go). Comment-only; no test.

- [x] `.golangci.yml`'s G703 exclusion comment says compaction sizes "the
  configured dbFile's tree", stale since 57bf34dd (storeFilesBytes sizes only
  top-level store-written files).
  - Source: PR review pass 6, area A9 (smell).
  - Fixed: comment reworded; farmgate test+lint (runs/golcicomment).

- [x] A checkpoint writes through a symlink at its own `.tmp` name:
  `writeCheckpoint` (store_checkpoint.go ~1331) opens `NNNNNNNN.ckpt.tmp`
  O_CREATE|O_TRUNC following links, overwrites the link's target, then
  renames the link into place as the `.ckpt` and deletes the wal files below
  the cut, leaving a store the next start refuses and that "move it aside"
  would make unrecoverable. Other store writers (writeFileDurably's
  VERSION.tmp/IDENTITY.tmp, the conversion's checkpoint, wal-part assembly)
  have the same gap; only the history segment `.tmp` is guarded.
  - Source: PR review pass 7, area A2 (finding 1).
  - Red: scratchpad `p7-a2/prr_p7a2_test.go.txt`
    `TestPRRP7A2CheckpointTmpThroughSymlink`: `checkpoint err: <nil>` /
    `a file wr did not write, .../precious.txt, was overwritten through a
    symlink at .../queue.db/00000002.ckpt.tmp`.
  - Orchestrator ruling: every writer that creates or truncates a
    store-written name in the store directory, or a directory wr made for
    it, goes through one helper: Lstat (only a regular file or nothing),
    then open O_NOFOLLOW; anything else is errStoreNameTaken naming it,
    left untouched, with no cleanup removing it. A checkpoint that hits one
    fails before any wal file is deleted.
  - Red (new tests, HEAD code with the new test files; scratch copy
    `<scratchpad>/ckpttmp/red`, removed): `TestLogStoreCheckpointTmpNotRegular`
    (store_checkpoint_test.go; bkNamesKinds at the next `.ckpt.tmp`, planted
    after the open) FAIL 3/3: symlink and dangling link `checkpoint` nil
    (written through), directory `open .../00000003.ckpt.tmp: is a
    directory`. `TestStoreWritersRefuseNotRegular` (store_open_test.go;
    VERSION.tmp via writeStoreVersion, the conversion's checkpoint via
    newStoreBuild, wal file 2 via assembleWALParts, `backup-check.tmp` via
    dirTarget.download) FAIL 12/12: symlink and dangling link nil, directory
    `open ...: is a directory`.
  - Approach: `openStoreFile(path, flag, taken)` (store_fsutil.go):
    `refuseNotRegular` (moved here from store_backup.go), then
    `os.OpenFile(path, flag|O_NOFOLLOW, dbFilePermission)`. Through it:
    writeCheckpoint's `.ckpt.tmp`, writeFileDurably's `.tmp` (VERSION,
    IDENTITY, backup-cuts, a conversion's SOURCE), newStoreBuild's
    checkpoint, appendParts' wal file, dirTarget.download's local file,
    writePacedFile (backup `.tmp`s with errBackupNameTaken; s3 staging with
    errStoreNameTaken), and the hist segment `.tmp` (openHistSegmentTmp is
    gone: createHistSegment, reset and loadHistOpen call openStoreFile;
    histSegmentTmpTaken stays as loadHistOpen's existence check).
  - Writer audit (every O_CREATE / os.Create in non-test jobqueue code):
    - Changed (through openStoreFile): store_checkpoint.go writeCheckpoint;
      store_fsutil.go writeFileDurably; store_convert.go newStoreBuild;
      store_backup_parts.go appendParts (O_APPEND); store_backup.go
      writePacedFile and dirTarget.download's `os.Create(local)` (local is
      in the store directory, `.restoring` or `backup-stage.tmp`);
      store_segment.go/store_seal.go hist `.tmp`.
    - Left: wal/writer.go:797 O_CREATE|O_EXCL fails on any existing entry,
      a link included; store_open.go:429 lock file is O_CREATE without
      O_TRUNC beside dbFile and never written (flock only);
      store_record.go:316 recording file O_EXCL; store_restore.go:590
      `root.OpenFile` O_EXCL inside an os.Root over the fresh `.restoring`;
      server.go:6476 and :5305 are not the store; utils.go copyFile has no
      non-test caller in jobqueue.
    - S3 downloads (orchestrator ruling, after round 1): s3Target.download,
      fetchFile and sameObjects write `local` through muxfys DownloadFile ->
      minio v7.3.0 FGetObject, which stages a `.part.minio` file beside
      `local` and renames it over `local`, so a link there is replaced, not
      followed; it Stats (follows) `local` and refuses a directory, or a
      link to one, unnamed ("fileName is a directory."). Each now runs
      `refuseNotRegular(local, errStoreNameTaken)` first, so a planted link,
      directory or dangling link is refused, named and left; sameObjects'
      refusal of `backup-pre.tmp` also removes the `backup.tmp` it fetched
      first and skips its os.Remove of `backup-pre.tmp`.
  - Red (S3, round 2; all three checks removed in a scratch copy): new
    cases in TestStoreWritersRefuseNotRegular (fakeS3Objects; download to
    `backup-check.tmp`, fetchFile to `backup.tmp`, sameObjects to
    `backup-pre.tmp`) FAIL 9/9: symlink and dangling link nil (the link
    renamed over and then, for fetch/compare, removed), directory `rename
    .../<sha>.part.minio .../backup-check.tmp: file exists`.
  - Behaviour changes: those writers now fail with errStoreNameTaken (not
    EISDIR or a silent write-through) on a non-regular entry; dirTarget
    downloads now create files with dbFilePermission rather than
    os.Create's 0666 before umask.
  - Spec: Recovery step 3 amended 2026-12-06; Checkpoints amended
    2026-12-06.
- [x] Recovery's corruption errors name a symlinked dbFile's target, not
  dbFile as configured: newestCheckpoint (store_checkpoint.go ~256 "no
  checkpoint in %s has a valid trailer"), walEndCorrupt / "has no header"
  (store_recover.go ~265-268) and checkTornHeader (~292).
  - Source: PR review pass 7, area A2 (finding 2).
  - Red: `TestPRRP7A2RecoveryErrorsNameConfigured`: `store is corrupt: no
    checkpoint in .../002/target.db has a valid trailer`; `store is corrupt:
    wal file .../002/target.db/00000001.wal is damaged at 28, before its
    durable end 217`.
  - Orchestrator ruling: keep the configured name where recovery can reach
    it; word recovery and checkpoint corruption errors under it
    consistently; the walTailTruncated and walTornHeader warnings too.
  - Red (HEAD code, new cases in `TestStoreOpenSymlinkedDBFileErrors`,
    whole messages): FAIL 8/8: `no checkpoint in .../target.db has a valid
    trailer`; `wal file .../target.db/00000001.wal is damaged at 28, before
    its durable end 222`; `... has no header`; `... starts with a damaged
    header, followed by 194 bytes`; the tail-truncated, torn-header and
    walFrom-absent warnings' `file` and the foreign-tmp warning's `dir`
    named `.../target.db`.
  - Approach: `logStore.name` (dbFile as configured; recoverLogStore sets
    it from its `name`). Files are named by number only, as
    checkWALSequence/checkLogStart/readWALFile already did: walEndCorrupt
    and checkTornHeader take the file number; the store directory is named
    as configured: newestCheckpoint(dir, name). settleWALEnd became a
    method; its torn-header and tail-truncated warnings, the walFrom-absent
    warning and removeTmpFiles' foreign-tmp warning log under s.name. Other
    errStoreCorrupt sites on the open/recovery path already use numbers or
    the configured name.
  - Spec: Recovery step 4 amended 2026-12-06.
  - Files (both items): jobqueue/store_fsutil.go, store_backup.go,
    store_backup_parts.go, store_checkpoint.go, store_convert.go,
    store_segment.go, store_seal.go, store_recover.go, store_log.go,
    store_checkpoint_test.go, store_checkpoint_backlog_test.go,
    store_open_test.go, .docs/customdb/spec.md.
  - Mutants (both items; scratch `<scratchpad>/ckpttmp/mut`, removed; `-run
    'TestLogStoreCheckpointTmpNotRegular|TestStoreWritersRefuseNotRegular|
    TestStoreOpenSymlinkedDBFileErrors|TestDirTargetWritesNoLink|
    TestHistSegmentOpenTmpNotRegular'`): KILLED: writeCheckpoint direct
    open; writeFileDurably direct; conversion checkpoint direct; appendParts
    direct; download os.Create; openStoreFile without the Lstat (O_NOFOLLOW
    only); refuseNotRegular with Stat; openStoreFile ignoring `taken`;
    writeCheckpoint removing the entry on an open error; createHistSegment
    direct; writePacedFile direct; newestCheckpoint naming dir; s.name =
    dir; torn-header, tail-truncated, walFrom-absent and foreign-tmp warns
    under the target; damaged-at and torn-header errors naming a path.
    SURVIVED (accepted, equivalent unless swapped between Lstat and open):
    openStoreFile without O_NOFOLLOW.
  - Mutants (S3, round 2, `-run TestStoreWritersRefuseNotRegular`; scratch
    copy removed): download without the check KILLED; fetchFile without it
    KILLED; sameObjects without it KILLED; sameObjects' refusal not removing
    its fetched `backup.tmp` KILLED; all three removed KILLED.
  - Speed: one Lstat per checkpoint and per VERSION/IDENTITY/backup-cuts
    write; measured on the store's NFS (/nfs/hgi/wr/sb10-bigdb/customdb):
    3-4us cached, 281us for a never-seen name, against a checkpoint of
    tens of MB every 5 minutes. Negligible; no speed gate run.
  - Gates (both items, uncommitted tree): `go vet ./...` clean with tags
    netgo; netgo,race; netgo,reliability; netgo,reliability_repro;
    netgo,reliability_repro,reliability. `make lint` 3 times, each with a
    fresh GOLANGCI_LINT_CACHE: 0, 0, 0 issues (after the new tests reused
    bkNamesKinds instead of a second table, which goconst flagged).
    cleanorder on every edited .go file. farmgate (runs/ckpttmp/summary.txt;
    race.log read, no DATA RACE, FAIL or panic, then pruned to
    summary.txt): test PASS (1397 passed, 26 skipped, 37 packages), race
    PASS (1397 passed, 25 skipped). go.sum unchanged.
  - Gates (round 2, after the S3 checks): targeted tests pass; `go vet
    ./...` clean with all 5 tag sets; `make lint` 3 times, fresh caches: 0,
    0, 0 issues; cleanorder on the edited files. farmgate
    (runs/ckpttmp2/summary.txt; race.log read, no DATA RACE, FAIL or panic;
    both pruned to summary.txt): race PASS (1397 passed, 25 skipped); test
    FAIL rc=2: `TestStoreFoldNotOnReplyPath` (store_fold_test.go:1949) max
    archive latency `504.235097ms` not less than 500ms, on farm22-hgi01
    under the full suite. That path (archiveCompletion while the folder is
    blocked) opens nothing through openStoreFile or the S3 downloads.
    Load-matched A/B (HEAD vs this tree, run concurrently): 20 vs 20 runs
    unloaded, then 4 parallel instances x 10 runs per side (load ~5.5): 0
    failures on either side, so the 4ms overrun did not reproduce on
    either. Rerun of the test gate on identical code
    (runs/ckpttmp2-test/summary.txt): test PASS (1397 passed, 26 skipped,
    37 packages). Recorded as a load-sensitive timing bound, not caused by
    this change; not masked. go.sum unchanged.
  - Review (fresh reviewer): FAIL on F1 (blocking): `replayFile`
    (store_recover.go:199) opened each wal file O_RDWR unguarded, and
    truncateWALTail / the torn path truncate that handle, so a link
    swapped in after the open's check would have its target truncated.
    Non-blocking: name runtime refusals under s.name; collectFileRecords
    returned the raw open error (target path); histSegmentTmpTaken
    duplicated refuseNotRegular; record the rename-into-place window.
  - Fixes (round 3):
    - F1: replayFile opens through `openStoreFile(..., os.O_RDWR,
      errStoreNameTaken)`. Red (mutant restoring the plain O_RDWR open):
      new case in TestStoreOpenSymlinkedDBFileErrors swaps wal file 1
      (with a 10-byte garbage tail) for a link to a copy outside the
      store from logDirReadHook, which first fires in removeTmpFiles,
      after refuseStoreNamesTaken (os.ReadDir, no hook); see mutants.
    - Audit widened (O_RDWR, O_WRONLY, O_APPEND, Truncate, WriteAt in
      non-test jobqueue and jobqueue/wal): store_recover.go:199 replayFile
      O_RDWR now guarded; store_recover.go:275 `f.Truncate` acts on that
      guarded handle; store_segment.go:516 `f.Truncate` acts on reset's
      guarded handle; store_convert.go:1836 `WriteAt` is on newStoreBuild's
      guarded checkpoint handle; wal/writer.go:742 `WriteAt` is on the
      writer's own O_EXCL file; store_open.go:429 lock O_RDWR|O_CREATE
      (never written, kept); server.go:6476 not the store; every other
      O_WRONLY/O_RDWR/O_APPEND hit is an openStoreFile call or O_EXCL
      (store_record.go:316, store_restore.go:590, wal/writer.go:797).
    - Runtime refusals: `nameTakenError` (store_fsutil.go) carries the
      path; `logStore.underName(err)` renames an entry in s.dir under
      s.name. Applied in writeCheckpoint, replayFile, recover's
      loadHistOpen, openSegmentFor's createHistSegment, sealOpen's and
      foldIntoSegment's reset, and the backup-cuts write.
    - collectFileRecords: a missing file is `errStoreCorrupt: wal file
      NNNNNNNN is missing` / `checkpoint NNNNNNNN is missing`
      (`refFileName`), not the raw open error.
    - `histSegmentTmpTaken` removed: refuseNotRegular is now
      `notRegular` (returns fs.ErrNotExist for nothing there) filtered;
      loadHistOpen calls notRegular.
    - Renames into place after a guarded open (publishCheckpoint,
      writeFileDurably, seal, compaction's placeMerged) move whatever is at
      the `.tmp` then: a swap between open and rename is renamed into
      place, never written through, and refused at the next open. Same
      accepted swap-only class as the O_NOFOLLOW survivor; recorded in
      the spec amendment.
    - New cases in TestStoreOpenSymlinkedDBFileErrors (whole messages,
      under the symlinked dbFile): the wal swap (refused, link and copy
      left, copy not truncated); a link at the open segment's name planted
      from logDirReadHook (loadHistOpen's refusal under dbFile); a link at
      the next `.ckpt.tmp` (checkpoint refusal under dbFile); a removed wal
      file read through collectRecords (`wal file 00000001 is missing`);
      with the folder paused, a link at segment 1's `.tmp` before a fold
      (openSegmentFor's refusal), and a fold whose logFoldWrittenHook swaps
      the open segment for a link and fails (foldIntoSegment's reset
      refusal, joined with the hook's error, link left); a link at
      `backup-cuts.tmp` planted from logDirReadHook before a torn-tail
      truncation (noteRecoveryCut's refusal).
    - Spec: Recovery step 3 amendment (2026-12-06) extended.
  - Mutants (round 3; scratch copy, removed; `-run` the symlinked-dbFile,
    writer, checkpoint, hist, dirTarget, LogStoreRecover, StoreOpenRefuses
    and LogStoreTorn tests): replayFile O_RDWR unguarded KILLED (F1);
    refusal not under s.name in writeCheckpoint KILLED, replayFile
    KILLED, loadHistOpen KILLED, openSegmentFor KILLED, foldIntoSegment
    KILLED, backup-cuts KILLED; underName a no-op KILLED;
    collectFileRecords returning the raw error KILLED; notRegular taking
    nothing there for regular KILLED (28 tests). SURVIVED: sealOpen's
    reset refusal not under s.name: reaching it needs a seal that fails
    before its rename and a swap of the open segment before the reset, and
    no hook makes a seal fail (a read-only directory fails the rename but
    also stops the swap); kept for consistency, untested.
  - Gates (round 3): `go vet ./...` clean with all 5 tag sets. `make lint`
    3 times, fresh caches: 0, 0, 0 issues (after 5 wsl blank lines in the
    new test cases, which a first set of 3 runs reported). cleanorder on
    the edited files. farmgate (runs/ckpttmp3/summary.txt; race.log and
    test.log read, no DATA RACE, FAIL or panic, then pruned to
    summary.txt): test PASS (1397 passed, 26 skipped, 37 packages), race
    PASS (1397 passed, 25 skipped). go.sum unchanged.
  - Review round 3 (fresh reviewer): FAIL, two findings with red tests
    (scratchpad `ckpttmprev2-zz_rev_test.go.txt`). F1: a backup tick's
    refusal named a symlinked dbFile's target: `TestRevTickRefusalUnderName`
    (dangling link at `target.db/backup-upload.tmp`, then `backupTick`)
    named `.../target.db/backup-upload.tmp`; errBackupStageTaken was a
    plain fmt.Errorf, so not renameable; underName renamed only the first
    refusal; compaction's merge refusal named the target. F2: the sealOpen
    survivor is reachable: `TestRevSealResetUnderName` (fold, close the
    open segment's file, swap it for a link, `sealNow`: writeTail's Flush
    fails and reset refuses the link).
  - Fixes (round 4):
    - `namedUnder(err, dir, name)` (store_fsutil.go) walks the whole error
      tree (`walkErrors`: single and multi Unwrap) collecting every
      nameTakenError in dir, and returns a `renamedError` wrapping err
      whose message replaces each such path with the path under name, so
      wrappers whose messages fmt.Errorf fixed at creation are renamed too
      (an in-place rename of the inner refusal, as round 3 did, left a
      `fmt.Errorf("...: %w", ...)` wrapper's message unrenamed; found by
      TestNamedUnder). `logStore.underName` is namedUnder(err, s.dir,
      s.name). A refusal outside dir (a leftover beside the target, a
      restore's `<target>.restoring`) keeps its real path.
    - backupTick names its returned error once, at the top level (deferred
      s.underName).
    - inBackupStage returns `&nameTakenError{taken: errBackupStageTaken,
      path: stage}` (no advice suffix: the sentinel gives it), so it is
      renamed; nameTakenError gained an `advice` field (notRegular's is
      "; move them aside").
    - compactStoreDir: `namedUnder(mergeSmallSegments(cfg.dbFile),
      cfg.dbFile, cfg.configuredDBFile)`. compactLog's refusals are already
      named where its checkpoint, fold and seal make them; a second
      s.underName there was an equivalent mutant (survived), so dropped.
    - Spec Recovery step 3 amendment (2026-12-06) now lists exactly which
      refusals are named under dbFile as configured, and that a restore's
      wal-part assembly in `<dbFile>.restoring` and leftovers beside a
      linked dbFile keep their real paths.
    - Tests (whole messages): TestLogStoreBackupTickRefusalsUnderName
      (store_backup_tick_test.go; the reviewer's tick case, and a file at
      `backup-stage.tmp` refused by the first tick after a reopen);
      TestStoreCompactRefusalUnderName (store_compact_test.go; a dangling
      link at the merge's `00000003.hist.tmp` planted from logDirReadHook
      after the open's check, under a symlinked dbFile, segments left);
      TestNamedUnder (store_open_test.go; a fmt.Errorf-wrapped join of two
      refusals in the target and a leftover beside it); the reviewer's
      seal case in TestStoreOpenSymlinkedDBFileErrors.
  - Mutants (round 4; scratch copy, removed): sealOpen's `return err`
    (store_seal.go:759) KILLED (was the round-3 survivor); backupTick
    without underName KILLED; stage refusal a plain fmt.Errorf KILLED;
    namedUnder renaming only the first refusal KILLED; compaction merge
    refusal not renamed KILLED; renamedError giving the unrenamed message
    KILLED; compactLog error not renamed SURVIVED (equivalent: its sites
    already rename), so that call was removed.
  - Gates (round 4): `go vet ./...` clean with all 5 tag sets. `make lint`
    3 times, fresh caches: 0, 0, 0 issues (after 2 wsl blank lines a first
    set of 3 runs reported). cleanorder on the edited files. farmgate
    (runs/ckpttmp4/summary.txt; logs read, then pruned): test PASS (1400
    passed, 26 skipped, 37 packages); race FAIL rc=2:
    `TestHistoryLimitQueryAllocationIndependentOfHistory`
    (store_history_limit_test.go:570) `15448` not less than `13664`, a
    process-wide TotalAlloc comparison of history limit queries, a path
    this change does not touch. Load-matched race A/B (HEAD vs this tree,
    2 parallel instances x 5 runs per side): 0/10 vs 0/10 failures; the
    new tests run in one race process with it, 3 times: no failure. Race
    rerun on identical code (runs/ckpttmp4-race/summary.txt; race.log
    read, no DATA RACE, FAIL or panic, pruned): race PASS (1400 passed, 25
    skipped). Recorded as a load-sensitive allocation bound, not caused by
    this change; not masked. go.sum unchanged.

- [x] `wr add` of jobs already complete under another rep group reads one
  segment record per job (`planAdd` -> `countIfComplete` ->
  `completeUnderRepGroup` -> `completedElsewhere` -> `r.job` ->
  `histIndex.record`: a `.hist` open/close and a whole block decompress
  each, one history view per key), so re-adding 10,000 such jobs takes
  570-630ms on local disk and 2.66-3.02s on NFS vs develop's 88-98ms
  (~32x, linear in jobs).
  - Source: PR review pass 7, area A4.
  - Red: scratchpad `p7-a4/zz_p7a4_test.go.txt` (`TestP7A4ReaddElsewhere`,
    10,000 jobs in 79 blocks re-added under rg-b): `re-add other rep group:
    2.693631163s ... blockReads 10000` / `Expected '2.693631163s' to be less
    than '300ms'` (NFS); 630ms locally. Develop equivalent
    `p7-a4/zz_p7a4_bolt_test.go.txt`: 88.5-98ms.
  - Red (test): `TestAddCompleteElsewhereBlockReads`
    (jobqueue/store_history_blocks_test.go) on HEAD's code (scratch copy,
    `<scratchpad>/addelse/red-head.log`): `Expected '9999' to be less than
    or equal to '81'` (10,000 sealed jobs in 81 blocks re-added under
    another rep group); with that assertion off, the time bound failed
    too: `Expected '575.734194ms' to be less than '199.993944ms'` (by-key
    read of the same jobs 25ms). Its other Conveys pass on HEAD, pinning
    today's results.
  - Approach: planAdd first settles every job's completion
    (`completeUnderRepGroups`, store_log.go): per job, as before, its key,
    its RepGroup under the job's read lock, then hasHistory and the
    state's rglookup under s.mu; each complete job not looked up there
    becomes an `elsewhereCheck`. All checks are settled in ONE
    viewHistoryKeys (`historyRead.completedElsewhere`,
    store_history_read.go): completedUnder of each (overlay rep group,
    unlooked, segment postings, as before), then `completedAs` of the
    unlinked keys: an overlay key (or one with no entry) through `r.job`
    as before, every segment key (sealed or open) through
    `histIndex.eachRecord`, each segment file opened once and each block
    read once, decoding each record with jobOfFlat and keeping only its
    RepGroup (cloned, as it aliases the cached block) and EndTime, so an
    add of millions holds no decoded jobs. A job gets an elsewhere only if
    it has an entry whose rep group differs, as before. planAdd then walks
    the jobs in order (`planNotComplete`): a complete job is counted in the
    duplicateCounter (unchanged), the rest planned with planAddJob. No
    error is skipped: decode errors (errFlatMalformed and
    errStoreVersionTooNew included, as `r.job` returned them here before),
    read errors and corrupt blocks fail the add, as before.
    Ordering: the keys stay claimed for the whole plan and planAdd still
    reads state before history, and changes no state while planning, so
    one view over all checks sees what the per-key views did; folds and
    seals are covered by the view's held refs, as before. Nothing moved
    onto or off the add's reply path.
  - Tests (`TestAddCompleteElsewhereBlockReads`, 10,000 jobs with
    250-byte padded Cmds sealed in one segment, plus 20 of the add's own
    rep group sealed, one sealed job looked up under the add's rep group
    before the seal, 3 folded into the open segment and 2 unfolded):
    re-adding all 10,000 under another rep group reads at most the
    segment's blocks, takes under 4x a by-key read of the same jobs plus
    100ms, and gives Complete 10,000, CompleteSameRepGroup 1, OtherRepGroups
    [{a, 9,999, last EndTime}]; a shuffled mix (sealed other-group jobs,
    one twice, own sealed jobs, one looked up in state after the seal, the
    one looked up before it, open and unfolded jobs of two more groups, a
    live job and a new one) gives the exact breakdown (counts, order,
    LastCompleted) and keeps only the live and new jobs, in input order; a
    sealed record planted with flat version 0 fails a re-add under another
    rep group with errFlatMalformed but not one under its own (3 same); one
    with flatVersion+1 fails with errStoreVersionTooNew; an EIO on .hist
    reads, and separately on the log an unfolded entry is read from, fails
    the add with EIO, not errStoreCorrupt; with the entry's block cached
    and the footer cache emptied (`dropHistFooters`), an EIO reading the
    add rep group's postings fails the add. TestStoreModifyDropsRepGroupLookups
    gained a case: modified keeping its key into rep group C, an add under
    A counts it complete under its own rep group (entry's rep group equals
    the add's, with no rglookup under it), before and after the fold and
    after reopen. TestLogStoreConcurrentAdds's lookup case now calls
    completeUnderRepGroups. All the new Conveys but the block-read and
    time bounds pass on HEAD's code, pinning today's results.
  - Timing (10,000 jobs, 3 runs each; NFS = TMPDIR under
    /nfs/hgi/wr/sb10-bigdb/customdb/addelse/, since removed): before
    564-576ms local, 2.64-2.88s NFS, 10,000 block reads; after 43-48ms
    local, 46ms NFS, 74-79 block reads (of 81-86). Develop's bbolt
    (`zz_p7a4_bolt_test.go.txt`, same host): 92-117ms local, 87-92ms NFS.
    Under -race locally: 323-359ms against a 893-917ms bound.
  - Mutants (scratch copy, removed; -run TestAddCompleteElsewhereBlockReads,
    TestLogStoreConcurrentAdds, TestHistorySegmentLookups,
    TestHistorySegmentLookupModified, TestStoreModifyDropsRepGroupLookups,
    TestLogStoreAddDedupAndDependents, TestStoreArchivedDependentsFromSegments,
    TestAlreadyCompleteDuplicateAttribution, TestAddDuplicatesReporting,
    TestRetrieveCompleteJobsByKeysBlockReads): segment keys read per key
    through r.job KILLED; segment decode error swallowed KILLED;
    errFlatMalformed skipped KILLED; segment read error ignored KILLED;
    overlay read error ignored KILLED; completedUnder not consulted KILLED;
    completedUnder error ignored KILLED (survived until the postings-EIO
    Convey was added); elsewhere set without comparing rep groups KILLED
    (survived until the modify-into-C case was added); elsewhere set on the
    wrong job KILLED; state rglookup ignored KILLED; one history view per
    job KILLED; view error dropped KILLED; complete jobs planned anyway
    KILLED. SURVIVED, equivalent in results: RepGroup not cloned from the
    cached block (the clone only stops the result pinning the block).
  - Gates: `go vet ./...` clean with tags netgo; netgo,race;
    netgo,reliability; netgo,reliability_repro;
    netgo,reliability_repro,reliability. `make lint` 3 times, each with a
    fresh GOLANGCI_LINT_CACHE: 0, 0, 0 issues. cleanorder on every edited
    .go file. farmgate (runs/addelse/summary.txt; test.log and race.log
    read, no DATA RACE, FAIL or panic, then pruned to summary.txt and
    speed-results/): test PASS (1401 passed, 26 skipped, 37 packages), race
    PASS (1401 passed, 25 skipped), speed PASS vs d1a4b6d7 (no benchmark or
    scenario worse beyond its limit; AddJobs -83.6% sec/op; only the
    already-accepted cold RepGroupFullDetails rows over 10%). go.sum
    unchanged.
  - Files: jobqueue/store_log.go, jobqueue/store_history_read.go,
    jobqueue/store_history_blocks_test.go, jobqueue/store_log_ops_test.go,
    jobqueue/store_log_add_test.go.
  - Review round 1 (fresh reviewer): FAIL, test gap only, no code defect.
    F1: the overlay-over-segment precedence in `overlayCompletedAs` was
    untested; mutant `r.segRef(k)` -> `r.segs.lookup(k)` survived the whole
    jobqueue package. Reviewer's red: scratchpad
    `addelserev/zz_rev_overlay_test.go.txt`
    (`TestRevAddElsewhereOverlayOutranksSealed`: X sealed under ra, re-added
    under rb with ignoreAdded false and archived again, unfolded, then
    re-added under rc: the mutant gave ra and ra's EndTime, not rb).
  - Fixes (round 2):
    - New Convey in TestAddCompleteElsewhereBlockReads: a sealed job of
      elsewhere-a run again and completed under elsewhere-rerun, unfolded,
      re-added under elsewhere-b, gives exactly Complete 1, OtherRepGroups
      [{elsewhere-rerun, 1, the rerun's EndTime}].
    - The "segRef first, else r.job" split is one helper,
      `historyRead.segRefsElseJobs` (store_history.go), used by both
      `historyRead.jobs` and `completedAs`; `overlayCompletedAs` is gone.
    - completedAs interns RepGroups (`interned`): each distinct one is
      cloned once per add, not per job.
  - Mutants (round 2; scratch copy, removed; same -run set): segs.lookup in
    place of segRef in segRefsElseJobs KILLED (by the new Convey); RepGroup
    interned without cloning SURVIVED (equivalent in results, as round 1's
    clone mutant).
  - Gates (round 2): `go vet ./...` clean with all 5 tag sets. `make lint`
    3 times, fresh caches: 0, 0, 0 issues (after a funlen hit in
    completedAs, split out as `interned`, which a first set of 3 runs
    reported). cleanorder on the edited files. farmgate
    (runs/addelse2/summary.txt; test.log and race.log read, no DATA RACE,
    FAIL or panic, then pruned to summary.txt and speed-results/): test
    PASS (1401 passed, 26 skipped, 37 packages), race PASS (1401 passed, 25
    skipped), speed PASS vs d1a4b6d7 (run as historyRead.jobs, shared with
    archived-dependent and recent-history reads, changed shape; AddJobs
    -82.9% sec/op; only the already-accepted cold RepGroupFullDetails rows
    over 10%). go.sum unchanged.
  - Files (round 2): jobqueue/store_history.go,
    jobqueue/store_history_read.go, jobqueue/store_history_blocks_test.go.

- [x] Restoring a self-contained backup through a symlinked dbFile names the
  link's target in its errors (`openSelfContainedLogStore` passes
  `dirTarget{path: cfg.dbFile}`; `fillFromFile`/`extractStoreBackup`/the
  missing-VERSION error name that path), and the missing-VERSION error gives
  incremental-backup advice ("a first backup, or one started again, cut
  short") about the dbFile itself. An S3 one-file backup that is neither tar
  nor bbolt is named by its deleted temporary download
  (`<dbFile>.restoring/backup.tmp`), not its S3 key.
  - Source: PR review pass 7, area A5 (findings 1, 2).
  - Red: `TestP7A5SelfContainedThroughLinkNamesTarget`: `not a
    self-contained backup: .../002/target.db holds "sub/VERSION"`;
    `TestP7A5SelfContainedNoVersionThroughLinkNamesTarget`: `... backup
    .../002/target.db holds no VERSION, as a first backup, or one started
    again, cut short ...`; `TestP7A5S3OneFileNotABackupNamesDownload`: `not a
    store backup, self-contained backup or bbolt file:
    .../queue.db.restoring/backup.tmp`.
  - Red (implementor's own, the reviewer's not kept; whole messages): five
    leaves in `TestStoreOpenSymlinkedDBFileErrors` (store_open_test.go),
    dbFile a link to `<tmp>/NNN/target.db`, a tar holding `sub/VERSION`,
    `VERSION` twice, `VERSION` then a second header cut off part way, or
    only `IDENTITY`; and a Convey in `TestStoreOpenRestoreS3`, 8KiB of junk
    as the one object at `storeWipeS3ProdKey`, production, no dbFile. Run
    against HEAD's code, all five failed: the first four named
    `.../target.db` (`holds "sub/VERSION"`, `holds "VERSION" more than
    once: openat VERSION: file exists`, `: unexpected EOF`); the
    IDENTITY-only one was `errNotABackup` "backup .../target.db holds no
    VERSION, as a first backup, or one started again, cut short before it
    was whole does not; move it aside ...: stat
    .../target.db.restoring/VERSION: no such file or directory"; the S3
    one was "not a store backup, self-contained backup or bbolt file:
    .../queue.db.restoring/backup.tmp".
  - Fix:
    - `dirTarget` gained `name`, what messages call it in place of path;
      `location()` is `cmp.Or(name, path)` and `describe()` uses it.
      `openSelfContainedLogStore` passes `dirTarget{path: cfg.dbFile,
      name: cfg.configuredDBFile}`.
    - `fillRestoring` passes `backup.location()` into
      `fillFromFile(ctx, cfg, restoring, path, name)`, which uses it for
      `hasTarMagic`, `hasBoltMagic`, `errNotABackup` and
      `extractStoreBackup(path, name, dir)` (and so `extractTar` and
      `extractBackupMember`). So a self-contained dbFile is named as
      configured, a one-file backup by `dbBkFile` or its S3 key (as
      `location()` names it in the existing restore messages), never the
      download.
    - `requireVersionMember` (store_restore.go), run by
      `extractStoreBackup` once the tar is extracted, refuses one with no
      VERSION as `errNotSelfContainedBackup`: "<name> holds no VERSION;
      move it aside to let the store start without it", with no
      first-backup clause. This covers a self-contained dbFile and a
      one-file tar backup alike. prepareRestore's incremental wording
      (`errNotABackup`) is unchanged and now reached only by a store
      backup, local or S3.
    - Inner causes (a stat or open error in `.restoring`) keep their real
      paths, per the ruling.
  - Messages (link `queue.db` -> `.../target.db`), before -> after:
    `not a self-contained backup: .../target.db holds "sub/VERSION"` ->
    `... .../queue.db holds "sub/VERSION"` (likewise "more than once" and
    `: unexpected EOF`); `not a store backup, self-contained backup or
    bbolt file: backup .../target.db holds no VERSION, as a first backup,
    or one started again, cut short before it was whole does not; move it
    aside to let the store start without it: stat
    .../target.db.restoring/VERSION: no such file or directory` -> `not a
    self-contained backup: .../queue.db holds no VERSION; move it aside to
    let the store start without it`; S3: `not a store backup,
    self-contained backup or bbolt file: .../queue.db.restoring/backup.tmp`
    -> `... bbolt file: wr/db_bk`.
  - Spec: E2 amendment dated 2026-12-06 (PR review pass 7, A5).
  - Mutants (scratch copy from `git archive HEAD` + `git diff`, removed;
    `-run 'TestStoreOpen|TestStoreExport|TestStoreConvert'`): fillRestoring
    passing path KILLED; self-contained target without name KILLED;
    location preferring path KILLED; no requireVersionMember call KILLED;
    stat of IDENTITY in place of VERSION KILLED; missing VERSION not
    refused KILLED; VERSION refusal naming something else KILLED;
    extractStoreBackup passing path KILLED; errNotABackup naming path
    KILLED; truncated-tar error naming something else KILLED; duplicate
    error naming the member for the tar KILLED; VERSION refusal wrapping
    errNotABackup KILLED. SURVIVED: `hasTarMagic(path, path)` and
    `hasBoltMagic(path, path)` in fillFromFile. Each differs only on a
    read error, and fillFromFile reads a file that just read cleanly: the
    self-contained dbFile's magic was read by `dbFileFormOf`, and an S3
    download was just written. No seam fails `readFileAt`, and one only
    for this is not worth adding. Kept for consistency.
  - Gates: `go vet ./...` clean with all 5 tag sets. `make lint` 3 times,
    fresh caches: 0, 0, 0 issues (after a gocyclo hit on extractTar,
    which first held the VERSION check, now `requireVersionMember`, and 2
    wsl blank lines in the new leaves, reported by a first run).
    cleanorder on the edited .go files. farmgate (runs/restname/summary.txt;
    test.log and race.log read, no DATA RACE, FAIL or panic, then pruned
    to summary.txt): test PASS (1401 passed, 26 skipped, 37 packages),
    race PASS (1401 passed, 25 skipped). go.sum unchanged.
  - Files: jobqueue/store_restore.go, jobqueue/store_backup.go,
    jobqueue/store_open_test.go, jobqueue/store_export_test.go,
    .docs/customdb/spec.md.
  - Round 2 (incidental found in round 1, fixed in this item on the
    coordinator's ruling): a bbolt one-file backup too big for the free
    space failed `checkFreeSpaceFor` with errNotEnoughSpace naming the S3
    download (`converting <dbFile>.restoring/backup.tmp needs N bytes free
    in ...`) and, for a linked dbFile, only the target's directory. E1's
    conversion of a bbolt file at a linked dbFile, the function's other
    caller, named the target and its directory the same way, so it got the
    same fix.
    - Red (whole messages, against round 1's code; scratchpad
      `restname/red2.log`): `TestStoreOpenRestoreS3`, a bbolt object at
      `storeWipeS3ProdKey`, `reportFreeSpace(size-1)`: named
      `.../queue.db.restoring/backup.tmp`; `TestStoreOpenSymlinkedDBFileErrors`,
      nothing at the target and a local bbolt `dbBkFile`: `... needs 65536
      bytes free in .../016, which has 65535` (the target's directory
      only); `TestStoreConvertSymlinkedDBFileErrors`, a bbolt file at the
      target: `converting .../004/target.db needs 65536 bytes free in
      .../004, which has 65535`.
    - Fix: `checkFreeSpaceFor(boltFile, name, dir, configuredDir)` names
      the file as `name` and the directory as `configuredDir`, adding
      ` (on <dir>)` when the measured directory differs; byte counts kept.
      fillFromFile passes the backup's `name` and
      `filepath.Dir(cfg.configuredDBFile)`; `checkRoom` passes
      `c.sourceName()` (dbFile as configured while the file is there, the
      pre name after step 3) and `filepath.Dir(c.name)`.
    - Messages after: S3 `converting wr/db_bk needs 65536 bytes free in
      <dir>, which has 65535`; linked restore `converting <backup> needs
      65536 bytes free in <dir of queue.db> (on <dir of target.db>), which
      has 65535`; linked conversion `converting .../queue.db needs 65536
      bytes free in .../003 (on .../004), which has 65535`.
    - Mutants (scratch copy, removed; same -run set): no ` (on dir)`
      KILLED; inverted dir comparison KILLED; error naming boltFile
      KILLED; restore passing path as name KILLED; restore's configured
      dir the resolved one KILLED; conversion naming c.source KILLED;
      conversion's configured dir the resolved one KILLED.
    - Spec: the same E2 amendment (2026-12-06, pass 7, A5) now covers
      errNotEnoughSpace's naming, for restore and E1 conversion.
    - Gates (round 2): `go vet ./...` clean with all 5 tag sets. `make
      lint` 3 times, fresh caches: 0, 0, 0 issues. cleanorder on the
      edited .go files. farmgate (runs/restname2/summary.txt; test.log and
      race.log read, no DATA RACE, FAIL or panic, then pruned to
      summary.txt): test PASS (1401 passed, 26 skipped, 37 packages), race
      PASS (1401 passed, 25 skipped). go.sum unchanged.
    - Files (round 2): jobqueue/store_convert.go, jobqueue/store_restore.go,
      jobqueue/store_open_test.go, jobqueue/store_convert_test.go,
      .docs/customdb/spec.md.
  - Review round 2 (fresh reviewer): FAIL, test gap only, code right. F1:
    the free-space message after conversion step 3 was not pinned; mutant
    `c.sourceName()` -> `c.name` in `checkRoom` (store_convert.go:609)
    survived `TestStoreOpen|TestStoreExport|TestStoreConvert`. Reviewer's
    probe: scratchpad `restnamerev/zz_probe_test.go.txt`. Also the doc
    comment of TestStoreConvertSymlinkedDBFileErrors sat above
    TestStoreConvertLongestPreName (as at HEAD).
  - Fixes (round 3):
    - TestStoreConvertSymlinkedDBFileErrors: the reviewer's leaf (bbolt at
      the target, crash at convertAtRenamed, then the resuming open with
      one byte too little free): whole message `converting
      <target>.bolt-pre-<v> needs N bytes free in <Dir(dbFile as
      configured)> (on <Dir(target)>), which has N-1`, link kept.
    - TestStoreConvert: the unlinked twin (crash after step 3, resume with
      one byte too little): `converting <dbFile>.bolt-pre-<v> needs N
      bytes free in <dir>, which has N-1`, pre file unchanged.
    - The doc comment moved above TestStoreConvertSymlinkedDBFileErrors,
      now also naming the post-step-3 free-space case;
      TestStoreConvertLongestPreName got its own.
    - Spec amendment: after E1 step 3 the error names the kept pre file,
      as `ErrDBLocked` does.
  - Mutant (round 3; scratch copy, removed; same -run set):
    `c.sourceName()` -> `c.name` in checkRoom KILLED (TestStoreConvert and
    TestStoreConvertSymlinkedDBFileErrors).
  - Gates (round 3): `go vet ./...` clean with all 5 tag sets. `make lint`
    3 times, fresh caches: 0, 0, 0 issues. cleanorder on
    store_convert_test.go. farmgate (runs/restname3/summary.txt; test.log
    and race.log read, no DATA RACE, FAIL or panic, then pruned to
    summary.txt): test PASS (1401 passed, 26 skipped, 37 packages), race
    PASS (1401 passed, 25 skipped). go.sum unchanged.
  - Files (round 3): jobqueue/store_convert_test.go,
    .docs/customdb/spec.md.

- [x] `checkFreeSpaceFor` (store_convert.go ~617) returns `freeSpace`'s
  bare statfs errno (and `os.Stat(boltFile)`'s error) unwrapped, so an E1
  conversion or a bbolt restore whose free-space check fails stops the start
  with only "input/output error", naming no file and getting no start advice.
  - Source: PR review pass 7, area A7.
  - Red: scratchpad `p7-a7/zz_p7a7_test.go.txt`
    (`TestP7A7FreeSpaceErrorUnnamed`, storeFreeSpaceHook -> EIO): `err:
    input/output error` / `Expected 'input/output error' to contain
    substring '.../001/queue.db'`.
  - Ruling (coordinator): both failures are ErrDBUnreadable via
    unreadableError, naming the caller's `name` (dbFile as configured, the
    kept pre file after step 3, or the backup's display name) and saying
    what was being done; a manager start's adviseStart adds its advice;
    never errStoreCorrupt; nothing renamed or created.
  - Red (implementor's, whole messages): leaves for statfs EIO
    (storeFreeSpaceHook) and stat EIO (new seam `boltSizeStatHook`, a
    PathError naming the file, as a device failing it would) in
    TestStoreConvert, TestStoreConvertSymlinkedDBFileErrors and
    TestStoreOpenRestoreBoltDBFile (no dbFile, a local bbolt backup).
    Against HEAD (scratchpad `restname/red3.log`): the conversion got bare
    `input/output error` / `stat .../queue.db: input/output error`, not
    ErrDBUnreadable; the restore got `could not open the database
    .../queue.db (input/output error)` naming dbFile, not the backup, and
    not saying what failed (the stat case named the backup's path only in
    its cause).
  - Fix: `checkFreeSpaceFor` returns `unreadableError(fmt.Errorf("finding
    its size: %w", err), name)` for a failed stat, with a PathError's
    path dropped (it is boltFile, maybe a download or a link's target),
    and `unreadableError(fmt.Errorf("measuring free space in %s: %w",
    where, err), name)` for a failed statfs, `where` worded as the
    errNotEnoughSpace message (configured dir, ` (on <dir>)` when a link
    leads elsewhere). The stat goes through `boltSizeStatHook`, a test
    seam like boltSourceStatHook (5 lines). A stat failure is reachable
    on NFS (EIO, ESTALE) though the file was just read.
  - Messages after (manager start): `could not open the database
    <dbFile> (measuring free space in <dir>: input/output error); it has
    been left untouched, so resolve the reported problem and start wr
    again`; linked: `... <dbFile as configured> (measuring free space in
    <configured dir> (on <target dir>): input/output error) ...`; stat:
    `... <name> (finding its size: input/output error) ...`; restore:
    the same naming the bbolt backup. Every leaf asserts no
    errStoreCorrupt, the bbolt file unchanged and no `.converting`
    (conversion) or no dbFile, `.restoring` or `.corrupt` (restore).
  - Spec: E2 amendment "2026-12-06 (PR review pass 7, A7)".
  - Mutants (scratch copy, removed; `-run
    'TestStoreOpen|TestStoreExport|TestStoreConvert'`): statfs error
    returned bare KILLED; stat error returned bare KILLED; stat error
    keeping its path KILLED; statfs error naming boltFile KILLED; statfs
    error naming the resolved dir KILLED; stat error naming boltFile
    KILLED; statfs error wrapped as errStoreCorrupt KILLED.
  - Gates: `go vet ./...` clean with all 5 tag sets. `make lint` 3 times,
    fresh caches: 0, 0, 0 issues (after an unparam on the stat hook and a
    goconst on "finding its size", now `boltSizeStatCause`, which a first
    set of 3 runs reported). cleanorder on the edited .go files. farmgate
    on the final tree (runs/fsperr/summary.txt; test.log and race.log
    read, no DATA RACE, FAIL or panic, then pruned to summary.txt): test
    PASS (1401 passed, 26 skipped, 37 packages), race PASS (1401 passed,
    25 skipped). An earlier farmgate run into fsperr, during which the two
    test files were edited for those lint findings, had race FAIL rc=2
    with no pass count; its log was overwritten by the rerun before it was
    read, so the cause is unknown. A second race run on the final tree
    (runs/fsperr-race2/summary.txt, log read and pruned) also PASSED (1401
    passed, 25 skipped). go.sum unchanged.
  - Files: jobqueue/store_convert.go, jobqueue/store_convert_test.go,
    jobqueue/store_open_test.go, .docs/customdb/spec.md.

- [x] A second prodsim run or soak in the same `WRDEV_PRODSIM_DBDIR` with a
  bbolt fixture fails to start: the store converts at the link's target, so
  the kept `db.bolt-pre-<version>` lands beside `$WRDEV_PRODSIM_DBDIR/db`,
  which neither wrdev.sh's prodsim setup nor `prodsim_cleanup` removed, and
  the next conversion refuses with errBoltPreExists (a regression of the 1g.6
  incidental's `db.*` glob, which only covered `$PROD_RUN/db.*`).
  - Source: PR review pass 7, area A9.
  - Red: scratchpad `p7-a9/repro.sh` (verbatim setup and cleanup, two runs,
    converting via CompactDBFileStats): run 2 `the name a database conversion
    keeps the bbolt file under is taken: .../run/dbdir/db.bolt-pre-dev`.
  - Fixed: developers/wrdev.sh's setup and cleanup also remove
    `$WRDEV_PRODSIM_DBDIR/db.*` (guarded with `:?`). The repro with the
    fixed lines converts in both runs, as does a variant with no cleanup at
    all (a crashed or KEEP_DB run). farmgate test (runs/prodsimdbdir).

- [x] A live read through a symlinked dbFile names the link's target:
  `segmentFile` (store_log.go ~1816) returns `os.Open(recordFilePath(s.dir,
  n))`'s *PathError unchanged, so every live read (liveJobsOf via
  readFrameJobBodies, so a `wr add`'s dependentJobs; readStd, so
  retrieveJobStd's log) names `<target>/0000000N.wal` on an EMFILE/ESTALE/
  EACCES. History reads (historyOpenFile) may share the gap. This is the
  runtime-read remainder of the class the open/recovery (e8754ac3) and
  restore (28391de3) fixes closed; close the class, not the one site.
  - Source: PR review pass 8, area A1.
  - Red: `TestP8A1LiveReadErrorNamesConfigured` (symlinked dbFile, chmod 0
    the target's wal/ckpt, `s.liveJobsOf`): `open .../002/target.db/
    00000001.wal: permission denied`.
  - Orchestrator ruling: close the class: rename *fs.PathError and
    *os.LinkError paths in s.dir under s.name the way renamedError does
    refusals, idempotently, keeping errors.Is/As; apply at the boundaries
    where runtime store errors leave the logStore; audit the filesystem
    calls; numbered recovery/checkpoint errors unchanged.
  - Red (HEAD code with the new tests, scratch copy removed):
    TestStoreRuntimeErrorsNameConfigured, linked dbFile: an add to a dep
    group reading a live dependent (storeNewJobsGuarded -> dependentJobs ->
    liveJobsOf) `open .../target.db/00000001.wal: permission denied`;
    retrieveJobStd's log `err="open .../target.db/00000001.wal: permission
    denied\nopen ...` (stdout and stderr reads); a history query with
    reads of `.hist` failing (wal.SetTestReadHook, EIO) `history segment
    00000001: read .../target.db/00000001.hist: input/output error`.
    Unlinked dbFile cases passed unchanged. TestNamedUnder's PathError,
    LinkError and join cases named the target.
  - Approach:
    - namedUnder (store_fsutil.go) now renames, in the whole tree, a
      nameTakenError's path, an *fs.PathError's Path and both of an
      *os.LinkError's Old and New (an *os.SyscallError names no path),
      when inside dir; paths outside keep theirs. walkErrors takes a
      visitor that can prune: it does not descend into a *renamedError,
      so namedUnder of an already-named error returns it unchanged (the
      same value), and naming at more than one boundary never re-wraps.
      errors.Is/As still reach the original errors.
    - Boundary choice: every method of the store interface (store.go,
      with depReader) that returns an error now names it once on the
      way out: `defer s.nameErr(&retErr)` (30 methods; named results added,
      `err` kept where already named). Not a decorator type around
      *logStore: code and tests type-assert the store to *logStore, and a
      decorator would not cover errors the logStore logs itself. Errors
      that leave the store only as log lines are named at those log
      sites: fold, checkpoint (note), wal write (writeFailed), backup tick
      (finishBackups; noteFailure gets backupTick's already-named error;
      backupGone), queued and durable change failures, modify, exit
      update, and retrieveJobStd. Recovery: recoverLogStore names its
      recover and wal.NewWriter errors (open, E6 compact, ReadStore,
      ExportStore all recover through it). E6: compactLocked names every
      error under the dbFile it was given (deferred, after resolving it),
      compactStoreDir names compactLog's. ReadStore names readJobs'.
    - Cost: one deferred nil check per store call on success; measured
      below.
  - Audit (os.Open/OpenFile/ReadFile/Stat/Lstat/ReadDir/Remove/RemoveAll/
    Rename/Truncate in non-test jobqueue store*.go, 104 sites in 74
    functions):
    - Runtime reads and writes of a running store, all reached only from
      store interface methods or background work (now named at the method
      boundary or the log site): segmentFile (live reads, std),
      historyOpenFile/readHistSection/readSegmentRaw/readHistFooter (history
      reads), openCheckpoint/checkpointMerge, deleteRedundant and the other
      `(s *logStore)` file calls, histSegmentWriter/loadHistOpen/
      removeOtherHistTmps (fold, seal), syncDir, renameChecked,
      removeIfExists, openStoreFile, writePacedFile, dirTarget/s3Target and
      downloadBackupFile/backupContent/fileSum/copyFileTo/tarFile (backup
      ticks and `backup`), readFileStart/readFileAt.
    - Recovery: prepareStoreDir/refuseStoreNamesTaken/checkStoreDir (name
      already), readWALPrefix/truncateWALTail/removeTmpEntry/
      storeIdentity/readHistOpen (named by recoverLogStore's return;
      numbered errors unchanged). Corrected in round 3:
      readRecoveryCuts's own fmt.Errorf named the resolved
      `<target>/backup-cuts` as text, which namedUnder does not rename (it
      renames only path-carrying error values); it now takes the
      configured name.
    - Open path outside any logStore, already naming dbFile as configured
      (unreadableOr, earlier items) or leftovers by their real paths as
      ruled: dbFileFormOf, takeStoreLock, undoRestoreLeftovers, putBack,
      setAside, prepareRestore, restoreLogStore, replaceWithRestored,
      extractStoreBackup, refuseCorruptBeside/refuseLeftoverNotWrs/
      refuseHistoryBolt/refuseRestoringOverForeign/refuseNotRemovable,
      boltConversion and the conversion helpers (isBoltFile,
      hasSecondBoltMeta, rereadBoltPageSize, pendingConversion,
      clearConverting, removeConvertSource, boltPreSiblings), the
      development wipe (removeStoreFiles, removeStoreDirFiles, removeOwned,
      dirHoldsNothing, isEmptyDir), linkTarget, assembleWALFile/walPartsIn/
      appendFileTo (in `.restoring`, real path as ruled). Corrected in
      round 5: the development wipe and linkTarget were NOT named (the wipe
      wrapped raw PathErrors on paths in the target; a failed link
      resolution gave `lstat <target>`); both now are.
    - (The "not covered" exception for an open-path ErrDBUnreadable's
      inner cause, recorded here earlier, was removed in round 4: the
      error openLogStoreInOrder returns is now named whole.)
      newRecordingStore's recording file is outside the store.
  - Tests: TestStoreRuntimeErrorsNameConfigured (store_open_test.go), for a
    linked and an unlinked dbFile, whole messages: the live-dependent add;
    retrieveJobStd's log line; a history query with `.hist` reads failing;
    an open and a compaction with wal file 1 unreadable (ErrDBUnreadable
    naming `(open <dbFile>/00000001.wal: permission denied)`); a
    compaction of a store whose directory is unreadable (`open <dbFile>:
    permission denied`). TestNamedUnder gained PathError (errors.Is
    fs.ErrPermission, errors.As the same *fs.PathError), LinkError (both
    paths), a join with a path beside the target kept, and idempotence
    (the same value back; unlinked returns err itself).
  - Mutants (scratch copy, removed): no boundary wrap (nameErr no-op)
    KILLED; storeNewJobsGuarded without its underName KILLED; PathError not renamed KILLED; LinkError's second path not
    renamed KILLED; non-idempotent wrap (no renamedError prune) KILLED;
    retrieveJobStd log not renamed KILLED; recoverLogStore's recover error
    not renamed KILLED (after adding the unreadable-wal open case);
    compactLocked not renamed KILLED (after adding the unreadable-directory
    case; compaction's wal error is already named by recoverLogStore).
  - Spec: Recovery step 3 amendment's named-refusal list replaced by the
    general rule (amended 2026-12-06, PR review pass 8, A1).
  - Lint-driven shape: storeNewJobsGuarded and storeLimitGroups call
    addNewJobs / writeLimitGroups and return `s.underName(err)` (a
    deferred wrap tipped them over funlen); namedUnder's type switch moved
    to `pathsOf` (gocyclo); checkIfLive's `//nolint:nilerr` became unused
    and was removed.
  - Speed: the wrap is a deferred nil check on success; `go build
    -gcflags=-m` shows no named result moved to the heap (no allocation).
    Interleaved A/B, HEAD vs this tree, 6 runs each (load ~3):
    BenchmarkAddJobs median 23.00 vs 23.23ms, BenchmarkUpdateJobState
    10 runs each 11.04 vs 11.07ms, BenchmarkArchiveJobs 89.78 vs 88.17ms:
    no change beyond noise.
  - Gates: `go vet ./...` clean with all 5 tag sets. `make lint` 3 times,
    fresh caches: 0, 0, 0 issues (after the shape changes above and one
    goconst on a test literal). cleanorder on the edited files. farmgate
    (runs/pathnames/summary.txt, speed-results/ kept; logs read, then
    pruned): test PASS (1402 passed, 26 skipped, 37 packages); speed PASS
    ("no benchmark or scenario worsened by more than 10% at p<0.05 beyond
    its own limit"; only the existing accepted RepGroupFullDetails/cold
    items); race FAIL rc=2: TestHistoryLimitQueryAllocationIndependentOfHistory
    (`17608` not less than `13568`), as in runs/ckpttmp4. go.sum unchanged.
  - That race failure is pre-existing, not this change's: load-matched A/B
    of the race lane's tests (`-race -run '^Test[A-K]'`, the jq_default_a_k
    lane approximately) on 54a06f5a (before e8754ac3), HEAD and this tree,
    run concurrently, twice each: it FAILED 6 of 6 (pre4 34888/34808,
    HEAD 39352/34184, this tree 37192/34152 bytes, each about 2.5x the
    bound), while it passes run alone (10 of 10 on each side, round 4).
    The test compares process-wide runtime.MemStats.TotalAlloc, which
    other tests' background goroutines in the same process add to. One of
    the six runs (this tree) also failed TestHistoryQueryAllocationAfter-
    FoldShrinks (3640 vs 3344); that test alone, HEAD vs this tree, 9 runs
    each concurrently: 0 vs 0 failures. Reported to the caller as an
    incidental test defect; not masked or changed here.
  - Review (fresh reviewer): FAIL, verified by the orchestrator. (1)
    Prefix rename: namedUnder renamed a path equal to dir (Rel "." is
    local), adding the pair dir->name to a strings.Replacer over the whole
    message, which then rewrote every substring starting with dir: a
    LinkError{rename, T.bolt-pre-v1, T} gave `rename L.bolt-pre-v1 L`, and
    `T.restoring/x` and `T2/f` in a join were renamed too; reachable from
    compactLocked through convertOnOpen's renameBack. (2) The pendingCommit
    reserveRunState returns (logStateCommit.WaitWithin) gave c.err /
    c.w.err unnamed (a wal sync PathError on the target), which the server
    logs in abandonReservation. (3) refuseCorruptBeside, reached from
    compactLocked (and a start) with the resolved target, named
    `<target> and <target>.corrupt`.
  - Fixes:
    - namedUnder no longer replaces paths: for each refusal, *fs.PathError
      and *os.LinkError in the tree it builds a copy with its paths passed
      through `under` (dir itself or a path inside it -> under name; any
      other unchanged) and replaces that error's own whole message by the
      copy's (`renamedMessage`), so no text outside those messages, and no
      path merely starting with dir's, can change. dir itself is still
      named as configured.
    - logStateCommit carries its logStore and WaitWithin returns
      `c.s.underName(...)` for both the append and the write error.
    - undoRestoreLeftovers takes the name to give dbFile; refuseCorruptBeside
      names it (cfg.configuredDBFile at a start, the given dbFile in
      compaction) and the `.corrupt` by its real path.
  - Deferred-error channels re-audited (what the store hands out that can
    carry an error later): pendingCommit from reserveRunState (now named);
    expectJobExitUpdate's func() returns nothing; registerRerunGuard's
    *rerunGuard has no error-returning methods; storedNewJobs,
    liveDependents, resolvedJob, archiveOutcome, completeJobsPage and
    runStateRecovery hold no error, channel or func of errors;
    queueJobChange calls the caller's change and logs its own failure
    (named); `backup(w)` returns its error (named); the wal writer's
    writeFailed callback only logs (named); recordingStore passes the
    inner store's results through. No other channel found.
  - Tests: TestNamedUnder: an *os.LinkError renaming `<target>.bolt-pre-x`
    to the target gives `rename <target>.bolt-pre-x <name>: ...`; a join of
    PathErrors on the target, `<target>.restoring/x` and `<target>2/f`
    names only the first. TestStoreRuntimeErrorsNameConfigured (linked and
    unlinked): a reservation whose wal sync fails (wal.SetTestSyncHook
    returning a PathError) has its commit's WaitWithin fail with `wal: sync
    segment 00000001: sync <dbFile>/00000001.wal: input/output error`.
    TestStoreOpenSymlinkedDBFileErrors: a regular file at the target with a
    `.corrupt` beside it: openStore and CompactDBFileStats both refuse with
    `errCorruptBesideDBFile: <dbFile> and <target>.corrupt; both have been
    left untouched, ...`.
  - Mutants (scratch copy, removed): prefix rename restored (`under`
    mapping any path starting with dir's) KILLED (TestNamedUnder); commit
    wait's write error not named KILLED; corrupt-beside refusal naming the
    resolved target KILLED; compaction passing the target as the name
    KILLED; a start passing the target as the name KILLED; rerun on the new
    code: no boundary wrap KILLED, PathError not renamed KILLED, LinkError's
    second path not renamed KILLED, non-idempotent wrap KILLED.
  - Spec: the 2026-12-06 general rule now covers the reservation commit,
    the directory itself, whole-message rewriting with paths starting with
    the directory's kept, and the `.corrupt` refusal's naming.
  - Gates (this round): `go vet ./...` clean with all 5 tag sets. `make
    lint` 3 times, fresh caches: 0, 0, 0 issues (after a `pathOpOpen` test
    const for goconst). cleanorder on the edited files. farmgate
    (runs/pathnames2/summary.txt, speed-results/ kept; logs read, then
    pruned): test PASS (1402 passed, 26 skipped, 37 packages), race PASS
    (1402 passed, 25 skipped; no DATA RACE, FAIL or panic; the routed
    allocation tests did not fail this run), speed PASS (only the existing
    accepted RepGroupFullDetails/cold items). go.sum unchanged.
  - Re-review round 3: FAIL. (1, blocking) readRecoveryCuts formatted
    `filepath.Join(s.dir, recoveryCutsFile)` into its own fmt.Errorf
    twice, so a malformed backup-cuts named `<target>/backup-cuts` at a
    start and in compaction (the audit above wrongly counted it covered:
    namedUnder renames path-carrying error values, not formatted text).
    Remnants: (2) a start's undoRestoreLeftovers error about the target
    reached unreadableOr unnamed; (3) errCorruptBesideDBFile ended "and
    start wr again" in compaction too; (4) putBackSynced logged `db` as the
    resolved target; (5) WaitWithin's c.err branch was untested (its
    unnamed mutant survived).
  - Fixes (round 3):
    - readRecoveryCuts(dir, name) formats the configured path; startRecovery
      passes s.name.
    - openLogStoreAt names undoRestoreLeftovers' error
      (`namedUnder(err, cfg.dbFile, cfg.configuredDBFile)`) before
      unreadableOr.
    - errCorruptBesideDBFile's message ends "so keep the one holding the
      data, remove the other"; adviseStart adds " and start wr again" for
      it at a manager start only, as for errStoreNameTaken.
    - putBackSetAside(ctx, dbFile, name) (PutBackSetAsideDB, the cloud
      deploy's, passes dbFile as both) and putBackSynced log `db` as name.
    - WaitWithin's c.err: in production it holds only errDBClosed or a
      block-encoding error, neither naming a path, so it is covered by a
      direct test of the commit (TestLogStateCommitNamesAppendError).
    - Sweep (every fmt.Errorf/errors.New/log key in jobqueue/store*.go and
      jobqueue/wal formatting s.dir, a path joined from it, or a resolved
      dbFile): wal formats only file numbers and offsets (paths come only
      in wrapped PathErrors, renamed). Found and fixed besides
      readRecoveryCuts: the conversion's sourceNotRegular, resume
      (errBadConvertSource), checkDBFileFree (errConvertDBFileTaken),
      checkKeptBolt (errConvertKeptBoltGone) and keptBoltNotRegular named
      `c.dbFile`, the resolved target, where they mean dbFile; they now
      name `c.name` (configured), keeping `.converting`, SOURCE and the
      pre file at their real paths as leftovers. Checked and already as
      configured or not store paths: checkDBSchemaVersion and
      boltOpenErrorThatIsNotCorruption (c.name / sourceName), failed
      (c.name), checkFreeSpaceFor (name, configuredDir), refuseNotStoreDir
      and the history.bolt and VERSION errors (name), checkStoreDir (name),
      lock errors (beside the configured dbFile), wipe refusals
      (configured), backup-location errors (backup paths, not the store),
      requireVersionMember (tar member name), readFileStart's
      errNotRegularFile (only filtered out by ownedIn or replaced by
      sourceNotRegular), mayFollowLink (configured dbFile). Log keys: the
      recovery warnings use s.name; "recovering: opened database" uses
      cfg.configuredDBFile; devWipeKept uses the configured dbFile or
      dbBkFile; backup-tick logs name the backup location; putBackSynced
      fixed above. No other site found.
  - Tests (round 3, whole messages):
    TestStoreRuntimeErrorsNameConfigured (linked and unlinked):
    backup-cuts holding "garbage\n": openStore and CompactDBFileStats
    both fail with `<dbFile>/backup-cuts holds "garbage\n", ... then
    delete <dbFile>/backup-cuts to let it open`.
    TestStoreOpenSymlinkedDBFileErrors: nothing at the target, a
    `.corrupt` beside it and the target's directory read-only: a start
    fails `could not open the database <dbFile> (rename <target>.corrupt
    <dbFile>: permission denied); ...`; nothing at the target and a
    `.sync` beside it: the put-back warning logs `db=<dbFile>`
    `sync=<target>.sync`; the `.corrupt` refusal: a start ends "remove the
    other and start wr again", compaction "remove the other"; an
    interrupted conversion with a file at the target: errConvertDBFileTaken
    and (kept bbolt file gone) errConvertKeptBoltGone naming `<dbFile>`
    and the leftovers at their real paths.
    TestLogStateCommitNamesAppendError: a commit whose append failed with
    a PathError on `<target>/00000001.wal` waits to `open
    <dbFile>/00000001.wal: input/output error`.
  - Mutants (round 3; scratch copy, removed): readRecoveryCuts naming the
    resolved path KILLED; a start's undoRestoreLeftovers error not named
    KILLED; corrupt-beside advice back in the base error KILLED;
    adviseStart not advising corrupt-beside KILLED; putBackSynced logging
    the target KILLED; commit wait's append error not named KILLED;
    errConvertDBFileTaken naming c.dbFile KILLED (after adding its test;
    first SURVIVED); errConvertKeptBoltGone naming c.dbFile KILLED;
    rerun: prefix rename KILLED, commit write error not named KILLED,
    corrupt-beside naming the target KILLED, no boundary wrap KILLED,
    PathError not renamed KILLED, LinkError's second path KILLED,
    non-idempotent wrap KILLED. Not separately mutated: the same c.dbFile
    -> c.name substitution in sourceNotRegular, resume and
    keptBoltNotRegular (untested under a linked dbFile).
  - Spec: the general rule now says the store's own formatted messages
    naming such a path or dbFile name it as configured, and that the
    `.corrupt` refusal advises starting wr again only at a manager start.
  - Lint-driven shape (round 3): adviseStart's sentinel list moved to a
    helper for gocyclo/lll (round 4: `startAdvice`, returning the suffix).
  - Gates (round 3): `go vet ./...` clean with all 5 tag sets. `make lint`
    3 times, fresh caches: 0, 0, 0 issues. cleanorder on the edited files.
    farmgate (runs/pathnames3/summary.txt, speed-results/ kept; logs read,
    then pruned): test PASS (1403 passed, 26 skipped, 37 packages), race
    PASS (1403 passed, 25 skipped; no DATA RACE, FAIL or panic; neither
    routed allocation test failed), speed PASS (only the existing accepted
    RepGroupFullDetails/cold items). go.sum unchanged.
  - Re-review round 4: FAIL. With L a link to T, a production start still
    named T: `chmod 0 T/VERSION` -> `(open T/VERSION: permission denied)`
    and `chmod 0 T` -> `(open T: ...)` (recoverLogStore returned
    prepareStoreDir's error unnamed, so the audit's "name already" for it
    was wrong); a backup tar or a bbolt file at T with mode 0 -> `(open T:
    ...)` (dbFileFormOf/hasTarMagic, convertOnOpen, outside any logStore);
    a bbolt file at T with both meta pages damaged -> `store is corrupt:
    bbolt database L: could not read the bbolt database being converted:
    T: checksum error` (openBoltSource formatted its path as text). An
    unlinked start's `.corrupt` refusal had lost HEAD's comma ("remove the
    other, and start wr again"). Ruling: close the class; the declared
    "not covered" ErrDBUnreadable exception goes.
  - Fixes (round 4):
    - openLogStoreInOrder returns `namedUnder(err, cfg.dbFile,
      cfg.configuredDBFile)` (joined with the lock's release): every
      manager-start error, its ErrDBUnreadable cause included (the
      parenthesised cause is the wrapped error's own message, so the
      whole-message rename reaches it), from undoRestoreLeftovers,
      convertOnOpen, dbFileFormOf, restore and recovery. Leftovers and the
      pre file keep their real paths through `under`. The round-3
      namedUnder inside openLogStoreAt is now this one.
    - recoverLogStore names prepareStoreDir's error (its only naming for
      ReadStore and ExportStore).
    - openBoltSource(path, name), boltSourceSchema(path, name) and
      buildStoreFromBolt(ctx, boltFile, name, dir, upgrade) format name:
      the conversion passes c.sourceName() (dbFile as configured, or the
      kept pre file's real path); a restore of a bbolt backup passes the
      backup's name.
    - startAdvice: errCorruptBesideDBFile gets ", and start wr again" at a
      manager start, so an unlinked start's message is byte-identical to
      HEAD's; compaction gives none (the ruled exception, named in the
      spec).
    - finishBackups' redundant underName removed (backupTick names its
      error).
    - The "not covered" exception is removed from this checklist's audit
      and the spec.
  - Tests (round 4, whole messages): TestStoreRuntimeErrorsNameConfigured,
    linked and unlinked: VERSION unreadable (ReadStore `open
    <dbFile>/VERSION: permission denied`; a start `could not open the
    database <dbFile> (open <dbFile>/VERSION: permission denied); ...`);
    the store directory unreadable (`(open <dbFile>: permission
    denied)`); an unreadable bbolt file at the target (`(open <dbFile>:
    permission denied)`); a bbolt file at the target with both meta pages
    damaged and no backup (`store is corrupt: bbolt database <dbFile>:
    could not read the bbolt database being converted: <dbFile>: checksum
    error`); a `.corrupt` beside a regular file at the target (start ends
    "remove the other, and start wr again", compaction "remove the
    other"). TestStoreOpenSymlinkedDBFileErrors, linked: SOURCE a
    directory (sourceNotRegular), SOURCE naming "elsewhere"
    (errBadConvertSource) and the kept bbolt file a directory
    (keptBoltNotRegular), each naming `<dbFile>` and the leftovers at
    their real paths.
  - Mutants (round 4; scratch copy, removed): openLogStoreInOrder error
    not named KILLED; recoverLogStore's prepareStoreDir error not named
    KILLED (after adding the ReadStore assertion; at a start it is
    equivalent to the open-path naming, first SURVIVED); openBoltSource
    formatting the real path KILLED; validate passing the real path as
    name KILLED; sourceNotRegular, resume and keptBoltNotRegular naming
    c.dbFile each KILLED; start advice without the comma KILLED. Rerun,
    all KILLED: readRecoveryCuts real path, corrupt advice in the base
    error, putBackSynced target, commit append and write errors unnamed,
    corrupt-beside naming the target, prefix rename, no boundary wrap,
    PathError not renamed, LinkError's second path, non-idempotent wrap,
    errConvertDBFileTaken and errConvertKeptBoltGone naming c.dbFile.
  - Gates (round 4): `go vet ./...` clean with all 5 tag sets. `make lint`
    3 times, fresh caches: 0, 0, 0 issues (after 3 wsl and 4 lll fixes in
    the new tests). cleanorder on the edited files. farmgate
    (runs/pathnames4/summary.txt, speed-results/ kept; logs read, then
    pruned): test PASS (1403 passed, 26 skipped, 37 packages), race PASS
    (1403 passed, 25 skipped; no DATA RACE, FAIL or panic; neither routed
    allocation test failed), speed PASS (only the existing accepted
    RepGroupFullDetails/cold items). go.sum unchanged.
  - Re-review round 5: FAIL. (1) A development wipe at a manager start
    (wipeDevStore, before openLogStoreInOrder) named the target: `wipe
    development db L: unlinkat T/00000001.wal: permission denied`, `...
    open T: ...`. (2) A start whose link resolution failed said `(lstat T:
    permission denied)` where compaction and ReadStore say `stat L: ...`.
    (3) 11 of the reviewer's 16 naming-site mutants survived: no test
    reached most boundary and log-site namings. (4) A ~115-column spec
    line.
  - Fixes (round 5):
    - openStoreUnwrapped names the wipe's error (namedUnder(err,
      cfg.dbFile, cfg.configuredDBFile)).
    - resolveDBFile names a link-target lookup's error as dbFile, as
      configured (namedUnder(err, path, dbFile)), for a start, compaction
      and ReadStore/ExportStore alike, the only callers; restore works on
      the resolved cfg.dbFile and a backup location is not resolved.
    - recoverLogStore names its error once, around recoverLogStoreAt
      (prepareStoreDir, recovery, the writer's open), so the
      recovery-only inner namings (replayFile, loadHistory,
      noteRecoveryCut) and compactStoreDir's two (compactLocked names
      all) were removed as redundant (their mutants were equivalent).
    - Spec: the general rule names the link following and the development
      wipe; the long line reflowed.
  - Tests (round 5): TestStoreRuntimeErrorsNameConfigured, linked and
    unlinked: a development start with the store directory read-only
    (`wipe development db <dbFile>: unlinkat <dbFile>/00000001.wal:
    permission denied`) then unreadable (`... open <dbFile>: permission
    denied`). TestStoreOpenSymlinkedDBFileErrors, linked, the target's
    directory unreadable: a start `could not open the database <dbFile>
    (lstat <dbFile>: permission denied); ...`, compaction and ReadStore
    `stat <dbFile>: permission denied`. New store_errnames_test.go
    (shared helpers linkedErrNamesStore, soNamedAsConfigured,
    failReadsUnder, walSyncFailer; tables of errNamesCase):
    TestStoreMethodErrorsNameConfigured, under a linked dbFile: with
    reads of the target failing (wal.SetTestReadHook, EIO)
    retrieveCompleteJobsByKeys, ...ByRepGroup, retrieveOldest..., ...
    StatusByRepGroup, ...Recent, spendArchivedBytesByRepGroup, an add
    reading a live dependent, backup; with the target's wal and
    checkpoints unreadable, recoverIncompleteJobs; with the next wal
    sync failing (a PathError on the target's wal file), storeNewJobs-
    Guarded, storeEnv, storeLimitGroups, storeRepGroupLookups,
    updateJobRunStateDurable, updateJobAfterChangeDurable,
    updateJobAfterExitDurable, archiveCompletion, deleteLiveJobs,
    modifyLiveJobs, storeLiveForRerun, storeRunningRerunMarks; each
    error names a file under dbFile and nothing under the target.
    TestStoreLoggedErrorsNameConfigured: the wal-write-failed log (sync
    failure), the modify log, the fold-failed log, the std-read log, the
    background checkpointer's failure log (rename hook returning a
    LinkError in the target), and the backup-gone log
    (startAgainIfIdentityGone with IDENTITY removed from the backup).
    TestReadStoreErrorsNameConfigured: history reads failing once
    ReadStore reads its live jobs (armed by logSegmentFileHook), so the
    error comes from readJobs: `wal: read frame at 0: read
    <dbFile>/00000001.hist: input/output error`.
  - Mutants, one per naming site (scratch copy, removed; generated by
    removing each `defer s.nameErr` and unwrapping each underName /
    namedUnder call; run against the naming tests): 52 sites, 39 KILLED
    (ReadStore's after its test was reworked). KILLED: openStoreUnwrapped
    (wipe), resolveDBFile, openLogStoreInOrder, recoverLogStore,
    compactLocked, ReadStore, backupTick, startAgainIfIdentityGone,
    runCheckpointer, writeCheckpoint, foldFailed, writeFailed,
    modifyLiveJobs' log, retrieveJobStd's log, storeLimitGroups,
    storeNewJobsGuarded, both WaitWithin namings, sealOpen,
    openSegmentFor, foldIntoSegment, and nameErr in backup,
    retrieveCompleteJobsRecent/ByKeys/ByRepGroup, retrieveOldest...,
    ...StatusByRepGroup, spendArchivedBytesByRepGroup, deleteLiveJobs,
    modifyLiveJobs, storeLiveForRerun, storeRunningRerunMarks, storeEnv,
    storeRepGroupLookups, updateJobRunStateDurable,
    updateJobAfterChangeDurable, updateJobAfterExitDurable,
    archiveCompletion, recoverIncompleteJobs. SURVIVED, unreachable by any
    induced failure, with reason: nameErr in
    retrieveLastCompletionTimeByRepGroup, retrieveRepGroups, checkIfLive,
    checkIfComplete, depGroupEverSeen, depGroupsEverSeen,
    retrieveStoredLimits and resolveDependencies (answered from in-memory
    state; their only errors are errDBClosed or a malformed key, which
    give no path); reserveRunState (only a malformed key; its durability
    error comes through WaitWithin, whose namings are KILLED); close was
    listed here as unreachable, wrongly (see round 6); the updateJobAfterExit,
    appendChange and queueJobChange logs (an append error, which only
    an encoding failure, errDBClosed or a malformed key gives; a failed
    sync goes to writeFailed). These stay for uniformity at the
    boundary.
  - Gates (round 5): `go vet ./...` clean with all 5 tag sets. `make lint`
    3 times, fresh caches: 0, 0, 0 issues (after naming the table cases
    "name()", a pathOpRename test const, wsl blank lines and one lll
    wrap). cleanorder on the edited files. farmgate
    (runs/pathnames5/summary.txt, speed-results/ kept; logs read, then
    pruned): test PASS (1406 passed, 26 skipped, 37 packages), race PASS
    (1406 passed, 25 skipped; no DATA RACE, FAIL or panic; neither routed
    allocation test failed), speed PASS (only the existing accepted
    RepGroupFullDetails/cold items). go.sum unchanged.
  - Re-review round 6: code correct; two gaps. (1) close can carry a
    target path: it joins the writer's close, the folder's stop and
    closeFiles' errors, and closing an already-closed read file is a
    PathError on it, so its nameErr was reachable, not unreachable as
    round 5 listed. (2) The bbolt-backup restore now passes the backup's
    location as the name (store_restore.go fillFromFile ->
    buildStoreFromBolt), so an S3 bbolt backup's read or corrupt error
    names the S3 key, not its download in `.restoring`; ruled a second
    accepted exception to "unlinked messages unchanged" (the configured
    source, as fillFromFile's contract and 28391de3 intend).
  - Fixes (round 6, tests and spec only):
    - TestStoreMethodErrorsNameConfigured: a store at a linked dbFile
      whose std read fills s.files, those files then closed under it:
      close fails wrapping os.ErrClosed, naming them under dbFile and
      nothing under the target.
    - TestStoreOpenRestoreS3: a production store with no db file and an
      old bbolt backup with both meta pages damaged as the backup key's
      one object: the open fails with `could not read the bbolt database
      being converted: wr/db_bk: checksum error` (the key), leaving no db
      file and no restore leftovers.
    - Spec: "unlinked messages unchanged, but for two", naming the S3
      bbolt-backup exception.
    - Tidy-ups: the linked `.corrupt`-beside case duplicated in
      TestStoreOpenSymlinkedDBFileErrors removed (the linked and unlinked
      one in TestStoreRuntimeErrorsNameConfigured stays); the reservation
      case uses walSyncFailer; a shared chmodUnreadable helper replaces
      the two glob-and-chmod loops.
  - Mutants (round 6; scratch copy, removed): close's nameErr removed
    KILLED (TestStoreMethodErrorsNameConfigured); the bbolt restore
    passing its download path as the name KILLED
    (TestStoreOpenRestoreS3); rerun after the walSyncFailer reuse,
    WaitWithin's write error not named KILLED. The unreachable list is
    now 12 sites (close removed from it).
  - Gates (round 6): `go vet ./...` clean with all 5 tag sets. `make lint`
    3 times, fresh caches: 0, 0, 0 issues. cleanorder on the edited test
    files. farmgate (runs/pathnames6/summary.txt; logs read, then
    pruned): test PASS (1406 passed, 26 skipped, 37 packages), race PASS
    (1406 passed, 25 skipped; no DATA RACE, FAIL or panic). No speed run:
    only tests and the spec changed. go.sum unchanged.
- [x] `TestHistoryLimitQueryAllocationIndependentOfHistory` fails the farmgate
  race lane deterministically: it bounds process-wide
  `runtime.MemStats.TotalAlloc`, which other tests' background goroutines in
  the same process add to, so under the race lane it measures about 2.5x its
  bound (`17608` not less than `13568`, runs/ckpttmp4 and runs/pathnames).
  `TestHistoryQueryAllocationAfterFoldShrinks` shares the method (one
  failure, 3640 vs 3344). Make both measure only the code under test, so
  they still catch an allocation regression proportional to history but no
  longer depend on what else runs in the process.
  - Source: incidental, found by the live-read naming item's gates.
  - Red: race lane tests `-race -run '^Test[A-K]'` run concurrently on
    54a06f5a, HEAD and the working tree, twice each: failed 6 of 6; alone it
    passes 10 of 10.
  - Red command (deterministic): a scratch copy of HEAD with
    `jobqueue/aa_alloc_noise_test.go` added (not committed), whose
    TestAAAllocNoise starts, when ALLOC_NOISE=<bytes> is set, a goroutine
    that outlives it and allocates that many bytes about every 20µs, as an
    earlier test's lingering goroutine does: `ALLOC_NOISE=1024 go test -tags
    netgo -count 1 -v ./jobqueue -run
    '^(TestAAAllocNoise|TestHistoryLimitQueryAllocationIndependentOfHistory|TestHistoryQueryAllocationAfterFoldShrinks)$'`
    fails TestHistoryLimitQueryAllocationIndependentOfHistory 5 of 5 on
    HEAD (`Expected '25832' to be less than '18624'`, `'24808'` and
    `'26856'` vs `'18624'`, `'22968'` vs `'20672'`); with
    ALLOC_NOISE=16384 it fails 2 of 2 and fails
    TestHistoryQueryAllocationAfterFoldShrinks 1 of 2 (`Expected '17552' to
    be less than '2336'`).
  - Red under load (realistic): HEAD's race binary, 6 copies of `-race
    -run '^Test[A-H]'` at once on farm22-ibackup01: 1 of 6 failed
    (`Expected '15080' to be less than '13632'`).
  - Root cause: the measured window counted every goroutine's allocation.
    A run of the race binary under the same load, with the heap profile
    sampling every allocation across histLimitQueryBytes' window, put the
    bytes beyond the query's own on a mangos `core.(*dialer).redial` ->
    `mangostlstcp.(*dialer).Dial` -> TLS dial and DNS lookup: a client
    socket an earlier test never closed, redialling a stopped server. The
    other goroutines alive then (the two stores' wal writer, folder,
    checkpointer and stats reporter; 64 idle `queue.(*Queue)` TTR and delay
    loops; a Server's handleSignals) allocated nothing in the window. The
    store's own background work is not what pushed it over: the test passes
    alone.
  - The lingering goroutines are leaks; two allocate. Probes (scratch copy,
    a test run after the others that records, by heap profile, what is
    allocated in a quiet 3s): after all 179 non-race tests that precede the
    allocation test in `^Test[A-H]`, 134,608 bytes in 3s, almost all under
    `core.(*dialer).redial`; run one at a time, two tests leave such a
    redialling client (65,488 bytes in 3s each):
    - TestArchiveBeforeRetriedStart (jobqueue/archive_before_start_test.go)
      never disconnects `jq`, its first client, and stops both servers.
    - TestCommandDependencyMatchesContainerAndMountJobs
      (jobqueue/dependency_variants_test.go) `defer disconnect(jq)`
      evaluates jq at the defer, so the client its restart Convey
      reconnects (`jq = d.connect()`) is never disconnected.
    Idle leaks (no allocation measured): TestClientAddErrorNamesTheProblem
    (50) and TestClientRequestErrorLogLevel (14) leave `queue.New` TTR and
    delay goroutines (the queue is never Destroyed, and they stop only on
    Destroy, not on ctx); TestClientExecuteUnstartedRunWorkSpace leaves 4
    stdFilter goroutines; TestDepGranularitySigtermDuringWindow leaves a
    Server's handleSignals. Reported to the caller as incidental; not fixed
    here, as the measurement must not depend on every test cleaning up.
  - Approach: measure only the query's own allocations, so neither the
    store's background work nor any other test's goroutine can add to them.
    New jobqueue/alloc_attributed_test.go: `bytesAllocatedBy(fn)` sets
    runtime.MemProfileRate to 1 (every allocation profiled) while it runs
    fn under a `//go:noinline` `allocMeasured` frame, and returns the
    AllocBytes of the heap profile records whose stacks hold that frame,
    after minus before, each read after a runtime.GC (which publishes the
    profile as of it). histLimitQueryBytes now returns that for one limit 1
    query after the warming one; the fewest-of-5 TotalAlloc loop and
    histAllocRuns are gone. Both tests keep their bounds (bigger history
    under twice the smaller; grown under twice reopened). Rejected:
    comparing two sizes in one run or a minimum over more runs (a steady
    background allocator adds to every window, so neither cancels it);
    testing.AllocsPerRun (process-wide too, and GOMAXPROCS 1 still lets
    other goroutines run while the query blocks). Limits, in the helper's
    doc: it misses what fn allocates on goroutines it starts, and
    allocations over 128 frames below allocMeasured (the profile's stack
    depth). Measured quietly, a query's attributed bytes are a little above
    TotalAlloc's (8536 vs 7168 at 2,000 completions, 10720 vs 9352 at
    20,000; tiny allocations are profiled one by one in a race build, which
    packs none) and the same on
    repeat.
  - Red after the fix: the noise red passes 5 of 5 at ALLOC_NOISE=1024
    and 5 of 5 at 16384, both tests. Load-matched A/B, race binaries of HEAD and of this change,
    6 copies each of `-race -run '^Test[A-H]'` all at once on
    farm22-ibackup01 (load ~22 on 16 CPUs):
    TestHistoryLimitQueryAllocationIndependentOfHistory failed 5 of 6 on
    HEAD (`'15480'` vs `'14144'`, `'17640'` vs `'13984'`, `'17848'`,
    `'15688'` and `'15512'` vs `'13664'`) and passed 6 of 6 with the
    change; TestHistoryQueryAllocationAfterFoldShrinks passed 12 of 12.
    Then 12 copies of the change's race binary at once there: both tests
    passed 12 of 12 (18 of 18 under load in all).
  - Mutants (scratch copies of HEAD plus this change; both tests run), all
    4 KILLED: selectOldest collecting every key first (repGroupKeys, as
    before 7dd87436) `Expected '1597232' to be less than '257360'`; each
    offered key stringified `'650816'` vs `'144848'`; every offered segment
    entry decoded (decode-everything) `'1543772040'` vs `'308937040'`;
    folds not shrinking the state maps (no shrinkDropped call, the
    regression bb6c5887 guards) kills both, the shrink test with `'1758032'`
    vs `'21568'`, `'876248'` vs `'5040'` and `'876336'` vs `'5248'`.
  - Files: jobqueue/alloc_attributed_test.go,
    jobqueue/store_history_limit_test.go.
  - Gates: noise red and load A/B above; go vet clean with all 5 tag sets; make lint 3 times, fresh caches, 0 issues; go.sum unchanged; farmgate (runs/alloctests/summary.txt): test PASS (1406 passed, 26 skipped, 37 packages), race PASS (1406 passed, 25 skipped).
- [x] Tests leak mangos clients that redial a stopped server, allocating in
  the background of every later test in the process (65,488 bytes per 3s
  each): TestArchiveBeforeRetriedStart never disconnects its first client;
  TestCommandDependencyMatchesContainerAndMountJobs's `defer disconnect(jq)`
  captures the pre-restart jq, so the reconnected client is never
  disconnected. Idle leaks too: TestClientAddErrorNamesTheProblem and
  TestClientRequestErrorLogLevel leave queue goroutines (queue.New loops stop
  only on Destroy), TestClientExecuteUnstartedRunWorkSpace leaves stdFilter
  goroutines, TestDepGranularitySigtermDuringWindow leaves a handleSignals
  goroutine.
  - Source: incidental, found by the alloc-test item (heap profile of the
    measured window put the extra bytes on `core.(*dialer).redial`).
  - Red command (leak probe): a scratch copy of HEAD with
    `jobqueue/zz_leakprobe_test.go` added (not committed), whose
    TestZZLeakProbe, run last when LEAK_PROBE=1 is set, waits 3s, counts the
    goroutines left in queue.New's TTR and delay loops, stdFilter and
    handleSignals, then reports the bytes the process allocates in a further
    quiet 3s. One test at a time: `LEAK_PROBE=1 ./jobqueue.test -test.run
    '^(<Test>|TestZZLeakProbe)$'`. On HEAD:
    - TestZZLeakProbe alone: 2 goroutines, 16 bytes in 3s.
    - TestArchiveBeforeRetriedStart: 65,968 bytes in 3s.
    - TestCommandDependencyMatchesContainerAndMountJobs: 65,488 bytes in 3s.
    - TestClientAddErrorNamesTheProblem: 52 goroutines (25 TTR, 25 delay).
    - TestClientRequestErrorLogLevel: 16 (7 TTR, 7 delay).
    - TestReliable4SlowRequest.* (the same queue helper): 12 (5 TTR,
      5 delay).
    - TestClientExecuteUnstartedRunWorkSpace: 7 (4 stdFilter).
    - TestDepGranularitySigtermDuringWindow: 4 (1 handleSignals).
    - The whole `^Test[A-H]` lane, then the probe: 72 goroutines (32 TTR,
      32 delay, 4 stdFilter, 1 handleSignals), 195,088 bytes in 3s.
    The third goroutine after a server test is os/signal's own loop,
    started once per process by signal.Notify, and is not a leak.
  - Causes: TestArchiveBeforeRetriedStart never disconnected `jq`;
    TestCommandDependencyMatchesContainerAndMountJobs's `defer
    disconnect(jq)` took jq's value at the defer, before its restart Convey
    reassigned it, so the reconnected client stayed connected and redialled
    the stopped server. TestClientAddErrorNamesTheProblem and
    slowRequestTestServer (TestClientRequestErrorLogLevel and the
    TestReliable4SlowRequest tests) hand-build a Server around `queue.New`
    and never Destroy the queue, the only thing that stops its loops.
    TestDepGranularitySigtermDuringWindow calls `shutdown` the way
    handleSignals does, with stopSigHandling false; in production the caller
    is handleSignals itself, which then returns, but here it was still
    waiting, and the cleanup's Stop found the server already down and never
    closed stopSigHandling. That is a test artefact: only handleSignals calls
    shutdown with stopSigHandling false.
  - Fix (test code only): `defer disconnect(jq)` after the first Connect in
    TestArchiveBeforeRetriedStart; `defer func() { disconnect(jq) }()` in
    TestCommandDependencyMatchesContainerAndMountJobs; Destroy the queue in
    TestClientAddErrorNamesTheProblem (deferred) and in
    slowRequestTestServer (a Reset, so for every caller, once the calling
    Convey ends); TestDepGranularitySigtermDuringWindow closes
    `server.stopSigHandling` once its shutdown is done, as handleSignals'
    own return would end it. No reusable goroutine-count helper: the
    process keeps goroutines of its own (os/signal's loop, the test binary's
    parallel tests), so a count is not robust, and the five sites are fixed
    directly.
  - Not fixed, a product defect reported to the caller: the 4 stdFilter
    goroutines TestClientExecuteUnstartedRunWorkSpace leaves are Client
    Execute's. prepareCommand starts two stdFilter goroutines per run, and
    only Execute's final waits (client.go ~4202) receive from their
    unbuffered done channels, so every return between prepareCommand and a
    successful cmd.Start (mount failure, environment failure, a kill before
    the start, a failed start) leaves both blocked forever on the send
    (utils.go:780). Without a Start, the pipes close only when a GC
    finalises them.
  - Red after the fix (same probe): TestArchiveBeforeRetriedStart and
    TestCommandDependencyMatchesContainerAndMountJobs 0 bytes in 3s;
    TestClientAddErrorNamesTheProblem, TestClientRequestErrorLogLevel and
    the TestReliable4SlowRequest tests 2 goroutines (the probe's own);
    TestDepGranularitySigtermDuringWindow 3 (os/signal's loop); the whole
    `^Test[A-H]` lane 7 goroutines (the 4 stdFilter, os/signal's loop and
    the probe's 2), 0 bytes in 3s. All tests passed both ways (261 of 263
    run, 2 skipped).
  - Mutants: none; a cleanup has no behaviour to mutate. The probe is the
    proof, and it fails on HEAD as above.
  - Files: jobqueue/archive_before_start_test.go,
    jobqueue/dependency_variants_test.go, jobqueue/client_payload_test.go,
    jobqueue/reliable4_slow_request_test.go,
    jobqueue/depgranularity_startup_test.go.
  - Gates (once for all three items): go vet clean with all 5 tag sets;
    make lint 3 times, fresh caches, 0 issues; go.sum unchanged; farmgate
    (runs/testhygiene/summary.txt): test PASS (1406 passed, 26 skipped, 37
    packages), race PASS (1406 passed, 25 skipped). No product code
    changed, so no speed gate.
- [x] Other allocation tests share the process-wide method and may flake the
  same way: `bytesAllocated` (jobqueue/store_flat_test.go ~931), `minMallocs`
  (jobqueue/behaviours_bench_test.go ~206), `memoMallocsDuring`
  (jobqueue/reliable4_snapshot_memo_test.go ~378).
  - Source: incidental, found by the alloc-test item.
  - Red command (noise): a scratch copy of HEAD with the alloc-test item's
    `jobqueue/aa_alloc_noise_test.go` (not committed), extended so that
    ALLOC_NOISE_OBJS splits each burst into that many objects and
    ALLOC_NOISE_G runs that many noise goroutines, started once. On HEAD:
    - `ALLOC_NOISE=4194304 ALLOC_NOISE_G=8 ./jobqueue.test -test.count 200
      -test.run '^(TestAAAllocNoise|TestFlatCodec)$'`: TestFlatCodec failed
      69 of 200 (`Expected '4194376' to be less than '1048576'`, and
      8388704: a noise burst landing in the microseconds of the decode).
    - `ALLOC_NOISE=16384 ALLOC_NOISE_OBJS=1000 ... -test.count 10 -test.run
      '^(TestAAAllocNoise|TestCleanupSweepAllocatesLittlePerEntry)$'`:
      failed 10 of 10 (`Expected '4603' to be less than or equal to '800'`,
      2607, 4955).
    - `ALLOC_NOISE=16384 ALLOC_NOISE_OBJS=1024 ALLOC_NOISE_G=8 ...
      -test.count 5 -test.run
      '^(TestAAAllocNoise|TestReliable4SchedulerGroupSnapshotMemoised)$'`:
      failed 5 of 5 (`Expected '42' to be less than '8'`, 38, 34).
  - Cause: each bounds a process-wide MemStats delta (TotalAlloc or
    Mallocs), which counts whatever every other goroutine allocates in the
    window: a lingering goroutine of an earlier test, or, for the memo test,
    its own live server's.
  - Fix: count only what the measured call allocates on its goroutine.
    jobqueue/alloc_attributed_test.go gains `mallocsBy`, the object count
    of the same heap-profile attribution `bytesAllocatedBy` makes (both now
    through `allocatedBy`). TestFlatCodec uses bytesAllocatedBy, and
    TestCleanupSweepAllocatesLittlePerEntry and
    TestReliable4SchedulerGroupSnapshotMemoised use mallocsBy; the three
    process-wide helpers are gone. Every bound is unchanged (1MiB; 4*200
    more objects for 200 more files; under 8 objects a job). The helper's
    doc now says it must not be used in a parallel test, as the sampling
    rate it sets is the process's and a measurement made at the same time
    would be counted as fn's.
  - A limit found on the way, now in mallocsBy's doc: on this Go (1.27.1,
    runtime/malloc.go mallocgcTiny) a tiny allocation (under 16 bytes, no
    pointers) packed into a tiny block already started returns before the
    profiling call, so the profile counts tiny blocks, not tiny
    allocations. (The alloc-test item's note that tiny allocations are
    profiled one by one is wrong for counts; bytes are unaffected, as
    TotalAlloc also counts the 16-byte block.) So mallocsBy counts fewer
    objects than MemStats.Mallocs: quiet, the sweep's 200 extra files cost
    190 objects, not 601, and the memo test's steady cycle 16 in all. The
    sweep test's doc gives both measures.
  - Red after the fix: the three noise commands pass, 200 of 200, 10 of 10
    and 5 of 5.
  - Mutants (scratch copies of HEAD plus this change; each test run alone),
    all 4 KILLED:
    - The flat decoder's count guard removed (`n > r.left()/minBytes` in
      flatReader.count, what the test was written for in 981df3c2):
      `Expected '1611923552' to be less than '1048576'`.
    - The cleanup sweep's fix (8207049c) reverted in removeWithExceptions
      (readDirIn and every entry through removeEntryWithExceptions):
      `Expected '1521' to be less than or equal to '800'` (2001 process-wide
      on HEAD's measure: about 10 an entry, against 3).
    - Only sweepNonDirsIn's fast path disabled (removedNonDirAt never
      settles an entry): `'990'` vs `'800'`.
    - A memoised snapshot that recomputes its scheduler-group string each
      cycle without counting a derivation (snapshotWithDerived calling
      schedulerGroupString, the per-job allocation 4e5739fc's memo
      removed): `Expected '10' to be less than '8'`.
  - Files: jobqueue/alloc_attributed_test.go, jobqueue/store_flat_test.go,
    jobqueue/behaviours_bench_test.go,
    jobqueue/reliable4_snapshot_memo_test.go.
  - Gates (once for all three items): go vet clean with all 5 tag sets;
    make lint 3 times, fresh caches, 0 issues; go.sum unchanged; farmgate
    (runs/testhygiene/summary.txt): test PASS (1406 passed, 26 skipped, 37
    packages), race PASS (1406 passed, 25 skipped). No product code
    changed, so no speed gate.
- [x] TestEachInOrder (jobqueue/store_history_blocks_test.go ~429,
  `maxOutstanding <= eachInOrderAhead`) failed once in about 24 race-lane
  runs under load: `Expected '9' to be less than or equal to '8'`.
  - Source: incidental, found by the alloc-test item's load A/B.
  - Red command: HEAD's race binary, `GOMAXPROCS=<p> ./jobqueue.test
    -test.count 300 -test.run '^TestEachInOrder$'` for p = 1, 2, 4 and 16,
    with other test runs on the host: failed 0, 3, 3 and 2 times
    (`Expected '9' to be less than or equal to '8'`), 8 of 1200.
  - Cause: a test measurement race, not a product bug. useInOrder takes
    value i's result, frees its slot, then calls use; the test decremented
    its "loaded and not yet used" count only inside use. Between the free
    and use's first line, dispatch can take the slot and start load
    i+ahead, which counts ahead+1 while value i, already taken, still
    counts. eachInOrder's bound is on slots: spec D3 (spec.md ~2761) says
    a query holds up to histReadAhead blocks loading or waiting, "plus the
    one whose records it is giving, which has already freed its slot".
    The product keeps it.
  - Fix (test only): the count is replaced by a check read without a race.
    Load i can only start with the slot taking value i-ahead frees, which
    is after load i-ahead returned, so each load checks that the load ahead
    before it has returned (marked by a defer in load, before its result is
    sent) and the test asserts no load ever starts before that. With the
    test's `ahead`, that is the old bound, no more than ahead loading or
    loaded and not yet taken, stated at points the product orders.
  - Red after the fix: the same four tight loops pass 1200 of 1200.
    Load-matched A/B on farm22-ibackup01 (16 CPUs): 6 copies each of
    HEAD's and the fix's race binary at once, `-test.count 300 -test.run
    '^TestEachInOrder$'`: HEAD failed 67 of 1800 (all `'9'` vs `'8'` at the
    old maxOutstanding assertion), the fix 0 of 1800.
  - Mutants (scratch copies; race binaries, GOMAXPROCS=4, 40 runs each),
    all 3 KILLED 40 of 40 by the new assertion alone (with the maxRunning
    bound removed so it cannot fire first):
    - One slot too many (`make(chan struct{}, ahead+1)`).
    - The slot freed before the result is taken.
    - Each load freeing its own slot once it returns, not useInOrder.
    With every assertion in place, all three fail 40 of 40.
  - An earlier attempt kept a count, of how far each load is past the uses
    that have returned, which is exact too, but it caught one slot too many
    only when a load won a race with a use (2 of 20) and never caught the
    slot freed early, so it was dropped.
  - Files: jobqueue/store_history_blocks_test.go.
  - Gates (once for all three items): go vet clean with all 5 tag sets;
    make lint 3 times, fresh caches, 0 issues; go.sum unchanged; farmgate
    (runs/testhygiene/summary.txt): test PASS (1406 passed, 26 skipped, 37
    packages), race PASS (1406 passed, 25 skipped). No product code
    changed, so no speed gate.
  - Review (fresh reviewer, 2026-12-07): PASS for all three items (vet 5
    tag sets, lint 0 issues, changed tests -race -count 20, TestEachInOrder
    300/300 at GOMAXPROCS=4 under -race; product mutant removedNonDirAt
    always false killed 5/5 plain and race; read-ahead ahead+1 mutant
    killed 40/40). Non-blocking notes recorded: the plain-build sweep test
    now tolerates about 3 extra tiny allocations per entry before failing
    (190 vs 800 measured quietly), while the race build keeps the old
    sensitivity (601, since a race build packs no tiny allocations); the
    mallocsBy and sweep docs and the earlier item's note are qualified for
    race builds. TestEachInOrder's check proves load i-ahead has returned,
    not that its result was taken; the old count could not catch that
    either, as the test's use is instant. The pre-existing stdFilter leak
    in Client.Execute is deferred to .docs/delivery-queue.md row 27.
- [x] An upper-case job key finds a completed job that develop did not
  (PR review pass 8 area A4 finding 1): parseLogKey
  (jobqueue/store_records.go) uses hex.Decode, which accepts upper-case
  hex, so retrieveCompleteJobsByKeys (store_history_read.go ~898) finds a
  completed job by its key in upper case, where develop's byte-exact
  jobscomplete Get found nothing; GET /rest/v1/jobs/<KEY IN UPPER CASE>
  now returns the job instead of falling through to a RepGroup lookup.
  Live lookups (s.q.Get) stay case-sensitive.
  - Source: pass 8 A4 reviewer, red TestP8A4UpperCaseKey (archive a job,
    retrieveCompleteJobsByKeys with strings.ToUpper(job.Key()) expected
    empty, got 1).
  - Red command: `CGO_ENABLED=1 go test -tags netgo --count 1 ./jobqueue
    -run '^TestUpperCaseJobKeyFindsNoCompleteJob$'` on HEAD plus the test:
    the store's retrieveCompleteJobsByKeys of the key in upper case
    `Expected [0x10a7af838d88] to be empty (but it wasn't)!`, and a client's
    GetByEssence of it `Expected: nil` got the complete job.
  - Cause: parseLogKey decoded the key with hex.Decode, which takes
    upper-case digits, so a key in any case parsed to the same logKey.
    Develop's bbolt Get matched bytes, and job keys are always lower-case
    hex (byteKey, newHexKey on develop and here).
  - Fix: parseLogKey rejects a key with an upper-case hex digit
    (errLogRecordMalformed), so every caller treats it as no job's key.
    Callers checked: those given a caller's key (checkIfLive,
    checkIfComplete, retrieveJobStd, retrieveCompleteJobsByKeys) already
    answer a malformed key with not found, no error, as develop did; the
    rest parse keys from Job.Key() or the live queue (s.q.Get is already
    byte-exact), always lower-case. Conversion reads develop's bbolt keys,
    which are lower-case: a lookup or reverse-dep entry of an upper-case
    key is now skipped (develop found no job of it), and an upper-case
    jobscomplete or jobslive key is refused as unconvertible instead of
    being converted under the lower-case key, which develop never stored.
    The convert tests pass.
  - Test: jobqueue/job_key_case_test.go, at the store (by its key, found;
    in upper case, and with any one letter upper-cased,
    retrieveCompleteJobsByKeys empty, checkIfComplete and checkIfLive false,
    no error) and through a real manager and client (GetByEssence of the
    upper-case key of a job a runner archived returns nil, no error, as on
    develop; of its key, the complete job).
  - Mutants (scratch copies of HEAD plus the fix), all 4 KILLED:
    - The key lower-cased before decoding instead of rejected: store and
      client assertions fail.
    - checkIfLive returning the parse error: `Expected: nil Actual:
      'malformed log store record: key "20A1..." is not lower-case hex'`.
    - retrieveCompleteJobsByKeys returning a key's parse error rather than
      skipping it: the store and client (`failed to use database`) fail.
    - Only the key's first 16 digits checked: the one-letter variants find
      7 jobs.
- [x] eachInOrder starts a load after the first error, though its doc says
  it calls neither again (PR review pass 8 area A4 finding 2):
  useInOrder (store_history.go ~1236) frees the slot before checking the
  load's error, and dispatch then usually starts one more load before it
  sees stop, wasting a block decompression.
  - Source: pass 8 A4 reviewer, red TestP8A4EachInOrderNoLoadAfterError
    (eachInOrder(64, 2, ...) 200 times with use failing at i=0: 200 of 200
    runs start a load after the failure).
  - Red command: `CGO_ENABLED=1 go test -tags netgo --count 1 ./jobqueue
    -run '^TestEachInOrderNoLoadAfterError$'` on HEAD plus the test, both
    cases failing: with load 0 failing (n 64, ahead 2, 200 calls), a load
    of value 2 or later, which only the failed value's slot could start,
    began `Expected: 0 Actual: 200`; with use failing at value 0 under
    GOMAXPROCS 1, loads began after use returned its error `Expected: 0
    Actual: 201`.
  - Cause: useInOrder freed the slot before checking the load's error, so
    dispatch could start the next load; and nothing stopped a load whose
    goroutine dispatch had started, or a slot dispatch had already taken,
    from calling load once useInOrder had its error, as dispatch checked
    stop only while waiting for a slot.
  - Fix (jobqueue/store_history.go): useInOrder checks a load's error
    before freeing its slot, so a failed load's slot never starts another;
    each load runs under loadAhead.mu's read lock and returns without
    calling load once stopped is set; eachInOrder's halt sets stopped and
    closes stop under the write lock (replacing the bare close(stop)), so no
    load begins once eachInOrder has its first error, and halt returns once
    none is running (eachInOrder waited for them anyway). The read-ahead
    bound is unchanged: the slot is still freed as a value is taken, before
    use, so load i+ahead may run while use(i) does. The doc keeps "calls
    neither again" and adds that a load running ahead may begin before a
    use that fails returns: that load overlaps the failing use, so no
    guard short of not reading ahead during use (spec D3) can stop it.
  - Red after the fix: passes. Stress, HEAD's tree plus the fix, test
    binaries `-test.count 300 -test.run
    '^(TestEachInOrder|TestEachInOrderNoLoadAfterError)$'` at GOMAXPROCS 1,
    2, 4 and 16, plain and race: 0 failures in each of the 8 (TestEachInOrder
    unchanged).
  - Mutants (scratch copies, `-count 20` plain and race):
    - No gate (load called without checking stopped): KILLED 20 of 20 both
      ways (200 to 259 late loads).
    - Slot freed before the error check, gate kept: KILLED but weakly, 2 of
      20 plain and 1 of 20 race (`Actual: 1`): with the gate, a load can
      then begin only if its goroutine takes the read lock between the slot
      being freed and halt, a window of a few instructions.
    - halt setting stopped without the write lock: survives plain, KILLED
      under race (DATA RACE in halt against the load goroutine's read).
    - The gate's read lock released before load is called (check only):
      SURVIVED. The difference is only a load that passed the check before
      halt and is preempted before calling load; a test cannot place a
      preemption there. Holding the lock is what makes "none begins once
      it has its first error" hold without that window, at no measured cost.
  - Speed, history query (BenchmarkRepGroupFullDetails, HEAD's and the
    fix's test binaries interleaved 8 times, benchstat): no change, cold
    and warm, both Cmd sizes, all `~` (p >= 0.5; geomean -3.9% sec/op,
    B/op and allocs/op equal).
  - Files: jobqueue/store_records.go, jobqueue/store_history.go,
    jobqueue/job_key_case_test.go (new),
    jobqueue/store_history_blocks_test.go.
  - Gates (once for both items): go vet clean with all 5 tag sets; make
    lint 3 times, fresh caches, 0 issues; go.sum unchanged; farmgate
    (runs/p8a4fix/summary.txt): test PASS (1408 passed, 26 skipped, 37
    packages), race PASS (1408 passed, 25 skipped), speed PASS (no
    benchmark or scenario worse by more than 10% at p<0.05 beyond its
    limit, every scenario met its thresholds).
  - Review (fresh reviewer, 2026-12-07): PASS for both A4 items. Every
    user-key caller of parseLogKey answers a non-canonical key with not
    found, as develop; conversion refusing an upper-case jobslive or
    jobscomplete key is kept (spec names a non-job key as unconvertible;
    the bbolt file is left for rollback). The eachInOrder guard is
    race-free, cannot stall beyond what wg.Wait already waited for, and
    keeps the D3 bound. Mutants (upper-case check disabled; stopped gate
    removed) killed. Gates: vet 5 tag sets, lint 0 issues, changed tests
    -race -count 20, farmgate runs/p8a4fix test, race and speed PASS.
- [x] Every backup tick after the first reads the backup's IDENTITY in full,
  however large (PR review pass 8 area A5 finding 1): readBackupIdentity
  (jobqueue/store_backup_tick.go ~1371) reads through readBackupFile and
  downloadBackupFile (store_content.go ~387), which copy the whole file into
  the backup stage in the store's directory and os.ReadFile it, unbounded;
  the spec says a later tick reads IDENTITY again in "one small read or
  GET", and the first tick's backupStoreFiles skips anything longer than
  storeVersionQuoted. A large file put in IDENTITY's place makes every tick
  (30s) copy it onto the store's own filesystem and into memory, or GET it
  whole from S3, before refusing with errBackupClaimed.
  - Source: pass 8 A5 reviewer, red TestP8A5LaterTickReadsHugeIdentity
    (IDENTITY overwritten with 16MiB after one successful tick; two more
    ticks each downloaded 16777216 bytes, expected <= 65).
  - Red command: `CGO_ENABLED=1 go test -tags netgo --count 1 ./jobqueue
    -run '^TestLogStoreIncrementalBackupIdentityEachTick$'` on HEAD plus the
    two new cases (IDENTITY replaced after a successful tick by 16MiB
    starting with the store's own identity and a newline; two more ticks).
    Both ticks still failed with errBackupClaimed, but the directory case
    read `Expected '16777216' to be less than or equal to '65'` (largest
    download, through a readSizeTarget wrapper set by setBackupTarget) and
    the S3 case `Expected '33554432' to be less than or equal to '130'`
    (bytes the fake S3 served for IDENTITY over the two ticks).
  - Cause: readBackupIdentity read through readBackupFile and
    downloadBackupFile, a whole-file download into the backup stage, then
    os.ReadFile; nothing bounded a later tick's read, unlike the first
    tick's backupStoreFiles, which skips an entry longer than
    storeVersionQuoted from the listing it already has.
  - Fix: backupTarget gains readStart(name, n), at most n+1 bytes of a
    backup's file: dirTarget's refuses a non-regular file as download does
    (errBackupNameTaken, left untouched) and reads with readFileStart;
    s3Target's GETs through the s3Objects seam's new OpenFile (muxfys
    S3Accessor.OpenFile) and reads at most n+1 bytes of the body before
    closing it. readBackupIdentity reads readStart(IDENTITY,
    storeVersionQuoted) directly, so a later tick puts nothing in the
    store's directory; 65 bytes never parse as an identity, so a longer
    file follows the existing errBackupClaimed path. A failed read stays an
    error (startAgainIfIdentityGone, unchanged). The first tick and
    backupContent keep their size-gated downloads. muxfys offers no
    bounded-range GET, so the S3 GET is open-ended and its body is closed
    after 65 bytes. Tests: the fake S3 gains OpenFile (NoSuchKey for a
    missing object, half then failDownloading's error) and counts served
    bytes; the later-tick "download of IDENTITY unreadable" case is removed
    (a later tick downloads nothing, and the backup-IDENTITY-unreadable
    case covers a failed read) and failOnceDownloadTarget became
    failOnceReadTarget.
  - Mutants (scratch copy, TestLogStoreIncrementalBackupIdentity* and
    TestLogStoreBackupNamesNotRegular): dirTarget.readStart unbounded
    KILLED (16777216 > 65); s3Target.readStart without LimitReader KILLED
    (33554432 > 130); readBackupIdentity back on readBackupFile KILLED
    (both); limit 32, the identity's hex length, KILLED (the huge file
    starting with the store's identity read as its own, ticks returned
    nil); dirTarget.readStart without refuseNotRegular KILLED (mid-run
    symbolic-link IDENTITY message changed).
  - Review round 1 FAIL: a mutant dropping rc.Close() from
    s3Target.readStart survived, as the fake's OpenFile returned an
    io.NopCloser; in production an unclosed GET body leaks a connection
    every tick. The fake's reader now counts closes, and OpenFile the readers
    it returns (getsOf); soEveryGetClosed asserts the expected number of
    GETs and that every one was closed, in the S3 later-tick cases: the
    failed read (failDownloading), a new successful tick with IDENTITY still
    the store's own, and the 16MiB IDENTITY. The no-Close mutant is now
    KILLED in all three (`Expected: 2 Actual: 0`, twice, and `Expected: 3
    Actual: 0`).
  - Gates: go vet 5 tag sets clean; make lint x3 fresh caches 0 issues;
    changed tests (TestLogStoreIncrementalBackupIdentity*,
    TestLogStoreBackupNamesNotRegular, TestStoreRefuseNotStoreBackup) -race
    -count 10 pass; farmgate runs/p8a5fix2 test PASS (1408 passed,
    farm22-hgi01) and race PASS (1408 passed, farm22-ibackup01).
  - Review round 2 (orchestrator check, 2026-12-07): the round 1 reviewer
    passed everything but the untested S3 body close; round 2 is test-only
    (the fake S3 counts GETs and closes, soEveryGetClosed in the three S3
    later-tick cases), the no-Close mutant is killed in all three, and
    vet, lint 3x and farmgate runs/p8a5fix2 (test and race, 1408 each)
    pass.
- [x] Opening a store overwrites an IDENTITY file wr did not write (PR
  review pass 8 area A6 finding 1): storeIdentity (jobqueue/store_open.go
  ~716) replaces an IDENTITY holding anything but an identity with a new
  one, though wr writes IDENTITY durably by tmp and rename (never torn) and
  builds before identities wrote none; this breaks "never delete or
  overwrite what wr didn't write", is inconsistent with the backup side
  (errBackupForeignFile, 2026-12-04 amendment), gives the store a new
  identity so its first tick discards its own backup and re-ships all, and
  reads IDENTITY and VERSION unbounded (os.ReadFile). Spec E4 currently
  says the first open writes it when "absent or holding no identity".
  - Source: pass 8 A6 reviewer, red TestP8A6StoreIdentityForeignOverwritten
    (open, close, write "precious notes, not an identity\n" to IDENTITY,
    reopen: open err=nil and IDENTITY replaced by a new identity).
  - Red: `go test -tags netgo --count 1 ./jobqueue -run
    'TestStoreOpenKeepsIdentityNotWrs'` (new test; a closed store at the
    target of a link at the db file) failed 6 times: for each of 5
    IDENTITY contents (notes, empty, its own identity without the
    newline, 129 bytes, 16MiB starting with its own identity) the manager
    start's open returned nil (`you provided: '<nil>'` to ShouldWrap
    errStoreForeignFile), and a 16MiB VERSION starting `wr-store 1\n`
    allocated `50371216` bytes, not under `1048576`.
  - Cause: storeIdentity wrote a new identity over any IDENTITY that
    parseStoreIdentity rejected, and prepareStoreDir and storeIdentity
    read VERSION and IDENTITY with os.ReadFile.
  - Fix: storeIdentity(dir, name) writes an identity only when IDENTITY is
    absent; one holding anything else is errStoreForeignFile (new
    sentinel, "the store directory holds a file no store writes under a
    name a store needs, which has been left untouched"), formatted
    `%w: <name>/IDENTITY; move it aside`, naming dbFile as configured, and
    nothing is written, deleted or recovered. errStoreNameTaken did not
    fit (its message says "entries other than regular files"), and
    errStoreCorrupt would restore over the file. startAdvice adds " and
    start wr again" to it at a manager start only. Empty is foreign too:
    writeFileDurably fsyncs IDENTITY.tmp before renaming it, so wr never
    leaves an empty IDENTITY, and the backup side already counts an empty
    one as foreign (isStoreFileContent). VERSION and IDENTITY are read
    with readFileStart(.., storeVersionQuoted), at most 65 bytes. Restore:
    a backup's foreign IDENTITY copied into .restoring would now fail the
    restored store's open (red against the core fix alone: `... queue.db
    .restoring/IDENTITY; move it aside`), so fillRestoring now ends with
    leaveOutForeignIdentity, which removes that copy (wr's, in wr's
    directory; the backup's file is untouched) and logs
    restoreForeignSkippedLogMsg with files=[IDENTITY]; the store gets a
    new identity and its first tick fails with errBackupForeignFile, as
    before this fix. Conversion, a self-contained or bbolt restore, export,
    compaction and the dev wipe write no IDENTITY, so they still get one
    at the open. Spec E4 amended (2026-12-07). Tests: TestStoreIdentity's
    replace cases now assert the refusal and an unchanged file;
    TestStoreOpenKeepsIdentityNotWrs (5 contents, start advice only via
    openStore, no advice via openLogStoreLocked, < 1MiB allocated, store
    unchanged; absent IDENTITY still gets one; 16MiB VERSION < 1MiB);
    TestLogStoreIncrementalBackupIdentity gains the restore case.
  - Mutants (scratch copy, the 4 tests above): foreign IDENTITY overwritten
    KILLED (`<nil>` x5); IDENTITY read by os.ReadFile KILLED (16MiB case
    over 1MiB); VERSION read by os.ReadFile KILLED (`50371216`); no start
    advice for errStoreForeignFile KILLED (message lacks "and start wr
    again"); empty IDENTITY taken as absent KILLED (TestStoreIdentity and
    the open test); restore keeps the foreign copy KILLED (`Expected:
    nil`); restore leaves it out without warning KILLED (0 log lines);
    restore removes a valid IDENTITY copy too KILLED (identity not kept).
  - Gates (both items together): go vet 5 tag sets clean; make lint x3
    fresh caches 0 issues (after fixing 4 wsl_v5 in the new tests and a
    gocyclo on prepareRestore, by moving leaveOutForeignIdentity into
    fillRestoring; the restore mutants were rerun there, all KILLED);
    farmgate runs/p8a6fix test PASS (1409 passed, farm22-hgi01) and race
    PASS (1409 passed, farm22-ibackup01).
- [x] Opening a store creates missing parent directories, where develop
  failed (PR review pass 8 area A6 finding 2): createStoreDir
  (jobqueue/store_open.go ~683) uses os.MkdirAll, so a managerdbfile
  symbolic link to a path whose parents do not exist (a typo in the
  target) silently starts a new empty store there; develop's bolt.Open
  (O_CREATE) failed with ENOENT.
  - Source: pass 8 A6 reviewer, red TestP8A6DanglingLinkMissingParent
    (queue.db linked to <tmp>/missing/sub/queue.db: open err=nil, created
    <tmp>/missing/sub).
  - Develop: initDB's openManagerBolt (bolt.Open, O_CREATE) and, with a
    directory backup, copyFile (os.Create) fail with ENOENT for a missing
    parent, plain or through a link; cmd/root.go MkdirAll's only
    ManagerDir. One quirk not matched: with S3 backups enabled, develop's
    accessor.DownloadFile (minio FGetObject) MkdirAll's a plain dbFile's
    parent even for a missing object, then opens a new empty db there;
    this branch takes the lock beside dbFile first (spec E2), so a plain
    dbFile with a missing parent already fails creating the lock
    (`open <dbFile>.lock: no such file or directory`), before any backup
    is read; and through a link develop failed anyway (a dangling link
    has an existing directory to stage in).
  - Red: `go test -tags netgo --count 1 ./jobqueue -run
    'TestStoreOpenSymlinkedDBFile'` failed 2 times (`you provided:
    '<nil>'` to ShouldWrap fs.ErrNotExist): a link to
    <tmp>/missing/sub/queue.db, and the existing relative link to
    absent/../absent/target.db, whose case asserted the old behaviour
    ("creates the store there, with its directory") and now asserts the
    failure. A plain dbFile in a missing directory, and the link with a
    directory backup (restore's os.Mkdir of .restoring), passed already.
  - Cause: createStoreDir used os.MkdirAll.
  - Fix: os.Mkdir of the store directory alone, tolerating fs.ErrExist (a
    directory already there, judged by storeDirContentAt as before). The
    open fails with `mkdir <dbFile as configured>: no such file or
    directory` (namedUnder renames the target) and creates nothing. With a
    backup, the restore's error names `<target>.restoring`, as namedUnder
    keeps the real path of a leftover beside the target, by design. The
    one caller relying on MkdirAll, the test
    TestLogStoreRecoverTmpFilesUnderGlobMetaDir (stores at
    t.TempDir()/a[b/store and a[x]/store), now makes the parent itself.
    Restore and conversion already use os.Mkdir of their own
    directories; cloud deploy and client/testing put dbFile in an
    existing directory. Spec E2 link paragraph amended (2026-12-07).
    Tests: soOpenFailsCreatingNothing asserts ENOENT, the expected path
    in the message, nothing at the absent path and no new entry beside
    dbFile but its lock, for the two links, the link with a directory
    backup and the plain dbFile.
  - Mutants: MkdirAll back KILLED (`<nil>` x2); Mkdir error ignored
    KILLED (fails at VERSION.tmp, not naming `mkdir <dbFile>`); an
    existing directory not tolerated KILLED (TestStoreOpenSymlinkedDBFile
    and TestStoreOpenSymlinkedDBFileErrors: `mkdir ...: file exists`).
  - Gates (both items together): go vet 5 tag sets clean; make lint x3
    fresh caches 0 issues (after fixing 4 wsl_v5 in the new tests and a
    gocyclo on prepareRestore, by moving leaveOutForeignIdentity into
    fillRestoring; the restore mutants were rerun there, all KILLED);
    farmgate runs/p8a6fix test PASS (1409 passed, farm22-hgi01) and race
    PASS (1409 passed, farm22-ibackup01).
  - Review (fresh reviewer, 2026-12-07): PASS for both A6 items (open
    refuses before recovery or restore when VERSION is sound; Mkdir creates
    no parent on any path; develop comparison confirmed; mutants killed;
    vet 5 tag sets, lint 0 issues, changed tests -race -count 5, farmgate
    runs/p8a6fix test and race PASS). Two incidentals it reproduced are the
    next items.
- [x] A restore over a store whose VERSION is damaged or missing deletes an
  IDENTITY wr did not write (pass 8 A6 review incidental 1):
  checkStoreVersion returns errStoreCorrupt before storeIdentity runs, and
  restoreCorruptLogStore's refuseRestoringOverForeign judges entries by
  name only, so the old directory, a foreign-content IDENTITY included, is
  removed.
  - Source: A6 fix reviewer; repro: closedLogStoreWithBackup (development,
    directory backup), write "precious notes\n" to queue.db/IDENTITY and
    "garbage\n" to queue.db/VERSION, openStore: err=nil, "recreated corrupt
    (?) db file ... from backup", IDENTITY now the backup's.
  - Red: `go test -tags netgo --count 1 ./jobqueue -run
    'TestStoreOpenKeepsIdentityNotWrs'` (new Convey: a closed store at the
    target of a link at the db file, with a directory backup) failed 6
    times, `you provided: '<nil>'` to ShouldWrap: with VERSION "garbage\n"
    and with VERSION removed, each with an IDENTITY of notes and one of
    16MiB starting with its identity, the manager start restored over the
    store (errDamagedStoreHoldsForeign expected), and each with an
    unreadable IDENTITY it restored too (fs.ErrPermission expected). The
    same damage with the store's own IDENTITY restored, as it should.
  - Cause: refuseRestoringOverForeign judged entries by name
    (isStoreWrittenEntry), so IDENTITY always counted as a store's file.
    The other removals of a damaged store directory do not judge IDENTITY:
    undoRestoreLeftovers removes `.restoring` (wr's own directory) and a
    `.corrupt` only a restore makes, after this guard passed;
    refuseCorruptBeside removes nothing; compaction uses
    undoRestoreLeftovers; conversion clears only its `.converting`.
  - Fix: isStoreWrittenIn(dir, entry) (store_content.go) is
    isStoreWrittenEntry but for a regular-file IDENTITY, which counts as a
    store's only if readFileStart(.., storeVersionQuoted) holds an
    identity (isStoreFileContent, as the open's check); a read error is
    returned. refuseRestoringOverForeign uses it: a foreign IDENTITY is
    errDamagedStoreHoldsForeign (`<dbFile as configured> is a damaged
    store, but it holds IDENTITY, which no store writes; ...`), and a read
    error is unreadableOr (ErrDBUnreadable naming `<dbFile>/IDENTITY` as
    configured), restoring nothing. Spec E4 identity paragraph amended
    (2026-12-07, A6 follow-up, covering both items).
  - Mutants (scratch copy, TestStoreDevWipe and
    TestStoreOpenKeepsIdentityNotWrs): restore judges IDENTITY by name
    KILLED (`<nil>` x6); read error taken as foreign KILLED (wraps the
    refusal, not ErrPermission); read error taken as wr's KILLED
    (`<nil>`); IDENTITY read by os.ReadFile KILLED (`16799824` not under
    1MiB); every IDENTITY foreign KILLED (own-identity control refused);
    read error without unreadableOr KILLED (does not wrap
    ErrDBUnreadable).
  - Gates (both items together): as the next item's.
- [x] The dev wipe deletes an IDENTITY wr did not write (pass 8 A6 review
  incidental 2): removeStoreDirFiles and isStoreWrittenEntry judge by name
  only (wipeDevBackup shares the helper, so a backup's foreign IDENTITY is
  likely deleted too).
  - Source: A6 fix reviewer; repro: IDENTITY "precious notes\n",
    cfg.wipeDevDB = true, openStore: err=nil, IDENTITY replaced by a fresh
    identity.
  - Red: `go test -tags netgo --count 1 ./jobqueue -run
    'TestStoreDevWipe$'` (new Conveys) failed 5 times: an IDENTITY of
    notes, and one of 16MiB, in both the db and backup directories (open
    err `<nil>`, errNotStoreOrFile expected: both deleted and a store
    made); one of notes in the backup only (`open .../queue.db.bak: no such
    file or directory`: the whole backup removed); an unreadable IDENTITY
    in the db directory (`<nil>`: deleted); and, on a forced S3 backup, an
    IDENTITY object of notes (`Actual: []string(nil)`: deleted).
  - Cause: removeStoreDirFiles (store and directory backup) used
    isStoreWrittenEntry and s3Target.removeStoreObjects used
    isStoreWritten, both by name.
  - Fix: removeStoreDirFiles judges with isStoreWrittenIn, every entry
    first (storeDirFilesToRemove), then removes, so an unreadable IDENTITY
    fails the wipe of dbFile (`wipe development db <dbFile>: open
    <dbFile>/IDENTITY: permission denied`) with none of the directory's
    files removed; a backup's read failure is the existing "Failed to
    remove database backup file" warning, the file left. The S3 wipe
    judges with s3Target.isStoreWrittenObject, reading at most 65 bytes of
    an IDENTITY object (readStart). A foreign IDENTITY is kept and named in
    `development wipe left files no store writes`, as other files no store
    writes are; a dbFile left holding only it then fails the open with
    errNotStoreOrFile ("it holds IDENTITY and none of a store's files"),
    per E3's existing rule for a dbFile left holding only foreign files
    (not errStoreForeignFile: the open's content check runs before
    storeIdentity). A backup keeping it makes the store's later ticks fail
    with errBackupForeignFile, as before. Tests: TestStoreDevWipe gains the
    dir cases (notes and 16MiB in both, < 1MiB allocated, warnings for both
    paths; backup only, store gets a new identity; unreadable, store
    directory unchanged) and the S3 cases (notes kept and warned; a
    100-byte object failing part way through its read, warned and kept, as
    refuseNotStoreBackup does not read one over 65 bytes; a store's
    identity object deleted). The repeated test contents are
    foreignIdentities (store_backup_identity_test.go).
  - Mutants: wipe judges IDENTITY by name KILLED; removes while judging
    KILLED (unreadable case: VERSION and wal files gone); S3 judges by
    name KILLED (`[]string(nil)`); S3 read error taken as foreign KILLED
    (no failure warning); S3 read error taken as wr's KILLED (deleted);
    every S3 IDENTITY foreign KILLED (store identity object kept);
    IDENTITY read by os.ReadFile KILLED in the wipe too (`33620552`).
  - Gates (both items together): go vet 5 tag sets clean; make lint x3
    fresh caches 0 issues (after fixing a gocognit on removeStoreDirFiles,
    by moving the judging into storeDirFilesToRemove, 4 goconst in the new
    tests, by foreignIdentities, and a wsl_v5; the wipe mutants were rerun
    after, all KILLED); changed tests -race -count 3 pass; farmgate
    runs/p8idfix test PASS (1409 passed, farm22-hgi01) and race PASS (1409
    passed, farm22-ibackup01).
  - Review (fresh reviewer, 2026-12-07): PASS for both IDENTITY deletion
    items (content decides on every deleting path; reads bounded; read
    errors never foreign or wr's; the wipe judges before removing; the
    errNotStoreOrFile after a kept foreign IDENTITY is E3's rule; 9
    mutants killed; vet, lint, changed tests -race -count 3, farmgate
    runs/p8idfix PASS). Non-blocking: conversion, restore and compaction
    leftovers beside dbFile (wr's own) are removed before an unreadable
    IDENTITY fails the wipe. Incidental: the next item.
- [x] The dev wipe deletes a backup's VERSION that names no store format
  (pass 8 IDENTITY review incidental): E4's 2026-12-04 amendment calls such
  a backup VERSION another program's file (a tick refuses it with
  errBackupForeignFile), but the wipe of a directory backup, and likely an
  S3 one, judges VERSION by name and deletes it.
  - Source: IDENTITY fix reviewer; repro: storeWipeSeeded,
    cfg.wipeDevDB = true, "precious notes\n" written to <dbBkFile>/VERSION,
    openStoreWiping: the backup VERSION is gone.
  - Red: `go test -tags netgo --count 1 ./jobqueue -run
    'TestStoreDevWipe$'` (the IDENTITY cases now run for VERSION too)
    failed 5 times: a backup VERSION of notes was deleted with the whole
    backup directory (`open .../queue.db.bak: no such file or directory`);
    an unreadable backup VERSION was deleted with no failure warning; on
    a forced S3 backup a VERSION object of notes was deleted
    (`Actual: []string(nil)`) and a 100-byte one failing part way through
    its read was deleted (not contained); and, the optional reviewer note,
    an unreadable dbFile IDENTITY failed the wipe only after the
    `.converting`, `.restoring`, `.corrupt` and `.bolt-pre-*` leftovers
    were removed. The IDENTITY variants passed.
  - Cause: isStoreWrittenIn and s3Target.isStoreWrittenObject judged only
    IDENTITY by content; removeOwned removed the leftovers before judging
    dbFile's files.
  - Fix: contentDecides(name, storeDir) (store_content.go) names the files
    whose content decides: IDENTITY anywhere, VERSION only in a backup
    (storeDir false); in dbFile a VERSION naming no store format stays
    damage (E2), which the wipe removes and a restore replaces.
    isStoreWrittenIn(dir, entry, storeDir) and isStoreWrittenObject use it
    with isStoreFileContent, the test a tick uses for a backup's VERSION
    (isStoreVersion), reading at most 65 bytes; a read error is returned,
    so the backup is left with the "Failed to remove database backup file"
    warning. A foreign backup VERSION is kept and named in `development
    wipe left files no store writes`. removeOwned now calls
    storeFilesRemoval, which judges dbFile's entries and returns the
    removal, before it removes the leftovers (it replaces removeStoreFiles
    and removeStoreDirFiles; the removal itself is removeJudged). The S3
    wipe fixture's VERSION object now holds this wr's format, as an empty
    one is not a store's. Spec E4 identity paragraph's 2026-12-07
    follow-up extended.
  - Mutants (scratch copy, TestStoreDevWipe and
    TestStoreOpenKeepsIdentityNotWrs): VERSION judged by name everywhere
    KILLED; VERSION judged by content in a store directory too KILLED (the
    damaged-VERSION restore control refused); leftovers removed before
    judging KILLED; S3 VERSION judged by name KILLED (`[]string(nil)`);
    read error taken as foreign KILLED; read error taken as wr's KILLED.
  - Gates: go vet 5 tag sets clean; make lint x3 fresh caches 0 issues,
    go.sum unchanged (after a gocyclo on storeFilesRemoval, fixed by
    moving its removal into removeJudged; the leftovers mutant was rerun
    there, KILLED); changed tests -race -count 3 pass; farmgate
    runs/p8verfix test PASS (1409 passed, farm22-hgi01) and race PASS
    (1409 passed, farm22-ibackup01).
  - Review round 1 (fresh reviewer, 2026-12-07): FAIL, code correct but
    the mutant passing storeDir false in storeDirFilesToRemove survived
    every test; no test of an empty backup VERSION; the notes said 66
    bytes where reads are at most 65 (storeVersionQuoted 64, plus 1; now
    corrected above); incidental: the S3 wipe deleted objects as it
    walked, so a VERSION or IDENTITY read failure left an S3 dev backup
    half-removed.
  - Round 2 fix: TestStoreDevWipe gains a dbFile VERSION "garbage\n" case
    (the wipe removes it as damage and the open makes a store with this
    wr's VERSION) and an empty case beside notes in the backup VERSION
    and IDENTITY loops (directory and S3; wipeForeignContents). The S3
    wipe (s3Target.removeStoreObjects) now judges every object, then
    deletes, as a directory backup's wipe does; its 100-byte read-failure
    case now asserts every object is kept. Spec E4 2026-12-07 follow-up
    extended with the S3 judging.
  - Round 2 mutants (scratch copy, -count 3, TestStoreDevWipe,
    TestStoreOpenKeepsIdentityNotWrs, TestStoreRestoreRemoves): store
    directory judged as a backup (storeDir false) KILLED (`... holds
    VERSION and none of a store's files`); empty directory backup VERSION
    taken as a store's KILLED (backup removed); empty S3 VERSION taken as
    a store's KILLED (`[]string(nil)`); S3 deletes as it walks KILLED
    (only IDENTITY and the bbolt keys left).
  - Round 2 gates: go vet 5 tag sets clean; make lint x3 fresh caches 0
    issues, go.sum unchanged; changed tests -race -count 3 pass; farmgate
    runs/p8verfix2 test PASS (1409 passed, farm22-hgi01) and race PASS
    (1409 passed, farm22-ibackup01).
  - Review round 2 (fresh reviewer, 2026-12-07): FAIL on one point, code
    correct: the S3 delete-during-walk mutant survived 2 of 8 single runs,
    as fakeS3Objects.ListEntries ranged over a map, so VERSION or IDENTITY
    was sometimes listed before the files it would have deleted.
    Non-blocking: assert the whole directory backup is unchanged in the
    unreadable VERSION/IDENTITY wipe case.
  - Round 3 fix (test-only): ListEntries lists in key order, as S3's
    ListObjectsV2 does, so `00000001.*` precede IDENTITY and VERSION; every
    test using the fake passes (`-run
    'S3|Backup|Wipe|Restore|Refuse|NotRegular|Identity'`, and the farmgate
    below). The unreadable backup VERSION/IDENTITY case plants
    `<dbBkFile>.bolt-pre-dev` and asserts the backup's file list and that
    sibling unchanged.
  - Round 3 mutants: S3 deletes during the walk KILLED in 8 of 8 `-count
    1` runs (the `00000001.*` and `00000002.hist` objects deleted before
    the IDENTITY read failed); leftovers
    removed before judging now also KILLED by the backup case (its
    bolt-pre sibling removed).
  - Round 3 gates: go vet 5 tag sets clean; make lint x3 fresh caches 0
    issues, go.sum unchanged; changed tests -race -count 3 pass; farmgate
    runs/p8verfix3 test PASS (1409 passed, farm22-hgi01) and race PASS
    (1409 passed, farm22-ibackup01).
  - Review round 3 (orchestrator check, 2026-12-07): round 2's reviewer
    found the code correct and failed only the nondeterministic S3
    delete-during-walk guard; round 3 is test-only (fake S3 lists in
    sorted key order, as ListObjectsV2 does; the directory-backup read
    failure case asserts the whole backup and its bolt-pre sibling are
    unchanged), the mutant is killed 8 of 8 single runs, and vet, lint 3x
    and farmgate runs/p8verfix3 (test and race, 1409 each) pass.
- [x] The Makefile bench target's comment still says the benchmarks guard
  BoltDB write-coalescing and report BoltDB writes and pages per job (PR
  review pass 8 area A7 finding 1, smell); those metrics were retired with
  bbolt (DEVELOPERS.md says so), and the benchmarks print only ns/op, B/op
  and allocs/op.
  - Fix: comment reworded to the log store's group commit and ns/op plus
    -benchmem allocations; comment-only, gated with the next commit.
- [x] CHANGELOG lists compact's lower disk need under Changed (PR review
  pass 8 area A9, style): perf and resource improvements go under Fixed.
  - Fix: the `wr manager compact` entry moved to Fixed > "With large queues
    or many runners", after the backup entry; doc-only, gated with the
    Makefile comment fix.
- [x] TestWriterTakeMaxSync flakes under others' fsync load (PR review pass
  9 area A2 finding 1, test smell): it bounded a real fdatasync above by
  300ms (jobqueue/wal/writer_test.go ~1953), though the same file says a
  real sync can take seconds under load.
  - Red: 4 background `dd ... conv=fdatasync` loops, `go test -tags netgo
    -count=40 -run 'TestWriterTakeMaxSync$' ./jobqueue/wal/`: 11 of 40
    failed ("Expected '346.295483ms' to be less than '300ms'").
  - Fix (test-only): the later sync is no longer bounded above; the test
    asserts it is the later sync's own time (> 0, not the first's). That
    TakeMaxSync starts afresh is already asserted by TakeMaxSync() == 0
    straight after a take, which kills a Swap(0) -> Load() mutant.
- [x] jobqueue/store_segment.go is 1659 lines with several responsibilities
  (PR review pass 9 area A3 finding 1, smell): the sealed footer format,
  the open segment's in-memory footer builder (histFooterBuilder), the
  segment writer and generic sort helpers, like the store_log.go and
  store_open.go splits already made by pure moves.
  - Fix (pure moves, no code changes): whole top-level declarations, with
    their doc comments, moved by the go/ast mover used for the earlier
    splits, then goimports and `cleanorder -min-diff` on each file.
    store_segment.go (1659 to 1156 lines) keeps the sealed footer format
    and its parsing, the segment writer, `histFoldJob` and
    `newHistFoldJob` (the writer makes them, store_seal.go reads them) and
    the rest of its const block. New jobqueue/store_segment_builder.go
    (547 lines, copyright header and a file comment) holds the
    `histFooterBuilder` type, `newHistFooterBuilder` and all 18 of the
    builder's methods that were in store_segment.go (`frozen`, `install`,
    `drop`, `complete`, `lookup`, `footer`, `job`, `eachJob`, `lookedUp`,
    `lookedUpUnder`, `repGroupNames`, `freezeDue`, `repGroupEnds`,
    `noteRepGroup`, `noteGroupEnd`, `revDepPostings`, `noteRevDeps`,
    `revDepValid`), its entry types `histBuiltJob` (with `facetEntry`),
    `histBuiltEntry`, `compareBuiltEntryKey` and `histFrozen`, the
    helpers only `revDepPostings` uses (`addHistPosting`,
    `sortedHistPostings`), the sort helpers `sortByLogKey`,
    `mergeSortedBy`, `radixBucketStarts` and `insertionSortByLogKey`, and
    the constants only those use (`histFreezeMin`, `histFreezeRatio`,
    `histRadixMin`, `histRadixBuckets`, `histInsertionMax`), each spec with
    its comment, in one const block. The builder's methods in
    store_facets.go (`jobClass`, `facetClusters`) stay there.
    store_segment.go's file comment gains one sentence naming the new file.
    The spec's file list and D2 (dated 2026-12-07 note, File line) and
    DEVELOPERS.md's code map name it.
  - Pure-move proof (a go/ast script): the multiset of top-level
    declaration texts, doc and line comments included and const/var/type
    blocks split into their specs, of HEAD's store_segment.go against the
    two new files is identical (122 each side, 0 differing). Changing one
    moved constant's value makes it report 2 differing, so it
    discriminates. A non-blank-line multiset after the import blocks
    differs only by the new const block's `const (` and `)` lines.
  - Files: jobqueue/store_segment.go, new jobqueue/store_segment_builder.go,
    DEVELOPERS.md, .docs/customdb/spec.md.
  - Gates: `go build ./...` ok; `go vet ./...` clean with tags netgo,
    netgo,race, netgo,reliability, netgo,reliability_repro and
    netgo,reliability_repro,reliability. `make lint` 3 times, each with a
    fresh GOLANGCI_LINT_CACHE: 0 issues each; go.sum unchanged. farmgate
    (runs/p9segsplit/summary.txt): test PASS (1409 passed, 26 skipped, 37
    packages), race PASS (1409 passed, 25 skipped).
- [x] History and fold code is mixed across files (PR review pass 9 area
  A4 finding 1, smell): store_history.go (1426 lines) scatters the generic
  read-ahead helper (eachInOrder, eachSerially, loadAhead, loaded, halt)
  among the segment index, LRU and queries; store_history_read.go holds
  fold code (foldApplyBatch, historyFold and its kin, inFoldBatches); and
  store_fold.go holds the learned-requirement accessors
  (refreshReqGroupRecs, setRecRounding, loadReqGroupRecs).
  - Fix (pure moves, no code changes): whole top-level declarations, with
    their doc comments, moved by the go/ast mover used for the earlier
    splits, then goimports and `cleanorder -min-diff` on each file.
    - New jobqueue/store_readahead.go (150 lines, copyright header and a
      file comment) from store_history.go (1426 to 1309 lines):
      `eachInOrder`, `eachSerially`, `loaded`, `loadAhead` and its
      `halt`, `dispatch` and `useInOrder`. `histReadAhead` stays, as
      `eachRecordOf` reads it; histLRU stays, as only the segment index's
      caches use it.
    - To store_fold.go from store_history_read.go: `foldApplyBatch`,
      `historyFolded`, `historyLookup`, `historyRemovedDeps`, `historyFold`
      with `items` and `empty`, and `inFoldBatches` (the folder makes
      them; store_seal.go, store_segment.go and store_convert.go read
      them). `historyPos` and `sampleReqGroups` stay, as recovery, the
      backlog, backups and the index use them too.
    - To reqstat_cache.go (beside the cache they wrap) from store_fold.go:
      all the log store's learned-requirement accessors
      (`cachedReqGroupRecs`, `refreshReqGroupRecs`,
      `refreshReqGroupRecsLater`, `warmReqGroupRecs`, `reqStatChanges`,
      `setReqStatRefreshInterval`, `setRecRounding`, `loadReqGroupRecs`)
      and `mergeReqStatValues` and `compareReqStatValues`, which only
      `loadReqGroupRecs` uses (and one test). No store_reqstat.go:
      reqstat_cache.go already holds `loadLearnedReqsWith`, which
      `loadReqGroupRecs` calls.
    - store_fold.go's file comment now points at reqstat_cache.go for the
      learned requirements, in place of saying it holds them, and names
      historyFold and inFoldBatches. The spec's file list, D1 and D3
      (dated 2026-12-07 notes, File lines) and DEVELOPERS.md's code map
      name store_readahead.go and reqstat_cache.go.
  - Pure-move proof (shared with the item below; a go/ast script): the
    multiset of top-level declaration texts, doc and line comments included
    and const/var/type blocks split into their specs, of HEAD's
    store_history.go, store_history_read.go, store_fold.go,
    reqstat_cache.go and store_log_inspect_test.go against those five and
    the new store_readahead.go is identical (264 each side, 0 differing).
    Changing `foldApplyBatch`'s value makes it report 2 differing.
  - Files: jobqueue/store_history.go, jobqueue/store_history_read.go,
    jobqueue/store_fold.go, jobqueue/reqstat_cache.go, new
    jobqueue/store_readahead.go, DEVELOPERS.md, .docs/customdb/spec.md.
  - Gates (shared with the item below): `go build ./...` ok; `go vet
    ./...` clean with tags netgo, netgo,race, netgo,reliability,
    netgo,reliability_repro and netgo,reliability_repro,reliability.
    `make lint` 3 times, each with a fresh GOLANGCI_LINT_CACHE: 0 issues
    each; go.sum unchanged. farmgate (runs/p9histsplit/summary.txt): test
    PASS (1409 passed, 26 skipped, 37 packages), race PASS (1409 passed,
    25 skipped).
- [x] Test-only code in a production file (PR review pass 9 area A4
  finding 2, smell): logStore.sampleCount and unsealedSamples
  (store_history_read.go ~1140, ~1210) are called only by tests.
  - Fix (pure move): `logStore.sampleCount` and `unsealedSamples` (only
    `sampleCount` calls it) moved to jobqueue/store_log_inspect_test.go.
    Before the move, a grep of every non-test .go file in the repo, build
    tags or not, found no caller; the callers are store_fold_test.go,
    store_history_fold_test.go and store_log_inspect_test.go, none of
    them build-tagged. The vet runs under all five tag sets confirm it.
  - Proof and gates: shared with the item above (264 declarations each
    side, 0 differing; vet, lint 3x, farmgate test and race PASS).
  - Files: jobqueue/store_history_read.go (1314 to 1209 lines with the
    item above), jobqueue/store_log_inspect_test.go.
- [x] After `wr manager compact`, the next start rebuilds the whole
  incremental backup (PR review pass 9 area A5 finding 1): compaction's
  recovery (store_compact.go ~631) passes no backup, so its checkpoint
  deletes every wal file before its cut, including the one the backup
  would continue from; the next start's first tick finds the store no
  longer continues the backup, startBackupAgain removes VERSION and
  re-ships every sealed segment (GBs, against E4's never shipping a byte
  twice), leaving the backup unrestorable until that tick ends. The tick
  also never removes a .hist from the backup, so the segments a merge
  replaced stay there beside the merged one.
  - Source: pass 9 A5 reviewer, red TestA5CompactThenTickStartsBackupAgain
    (production store, dir backup, 20 jobs, tick, 20 more, close,
    CompactDBFileStats, reopen, tick: ops [remove VERSION sync put
    00000001.hist put 00000003.wal... put 00000003.ckpt remove
    00000001.wal... put VERSION] and backupStartedAgainLogMsg logged).
  - Red: new jobqueue/store_compact_backup_test.go,
    `TestCompactThenBackupTickContinues`: a production store with a
    directory backup, 20 completions sealed into segment 1, a tick, 20 more
    sealed into segment 2, a close (its final tick ships both), then
    `CompactDBFileStats` (merging 1 and 2 into 2), a reopen and one tick.
    At HEAD it FAILED: backupStartedAgainLogMsg logged (first_wal_file=3),
    ops `[remove VERSION, sync, put 00000002.hist, put 00000003.wal..., put
    00000004.wal..., put 00000003.ckpt, remove 00000001.wal... x2, put
    VERSION]` (every local segment shipped again, 00000001.hist never
    removed), and its crash variant found no VERSION in the backup after a
    crash at the tick's first op. The fake S3 variant failed the same way.
  - Cause: compaction recovered with no backup and deleteRedundantFiles,
    so its checkpoint deleted every wal file below its cut, among them the
    one whose header would continue the backup; and shipSegments skipped
    any number the backup held, so it could never replace the merge's old
    last segment nor delete the segments a merge replaced.
  - Fix:
    - jobqueue/store_compact.go: `CompactDBFileStats(dbFile, dbBkFile
      string)`; with a backup location, compactStoreDir recovers with
      keepRedundantFiles, as an export does, so it deletes no wal file or
      checkpoint; the next start's first tick continues the backup and its
      deleteShipped deletes them. Each merge also notes the segments it
      will delete in the store directory's new `backup-merged` file
      (mergedSegmentsFile), durably, after its rename and before its
      deletes. With no backup location nothing changes and no such file
      is written (E6 test 1's one wal file still holds).
    - cmd/manager.go: passes `config.ManagerDBBkFile`; help text says the
      log files are kept for the next start's backup.
    - jobqueue/store_backup_tick.go: readBackupAfresh reads `backup-merged`.
      shipSegments splits the segments the backup holds that the store
      lacks below its newest (replacedSegments) into replaced, those
      `backup-merged` names, and unproven, the rest. It ships again each
      local segment numbered next after a replaced one (mergedAny), then
      deletes the replaced ones from the backup and syncs it
      (removeReplaced), then drops from `backup-merged`, durably, the
      numbers neither side holds, deleting it once empty
      (forgetMergedSegments). An unproven segment is kept in the backup
      and logged at warn (backupSegmentsKeptLogMsg) by the first tick to
      find that set. A put is durable on return, so a crash between
      leaves every record in the backup, maybe twice, as a local merge cut
      short does.
    - jobqueue/store_content.go: `backup-merged` is a store-only name, like
      `backup-cuts`; DEVELOPERS.md's file table lists it.
    - After the fix the tick's ops are `[put 00000002.hist, remove
      00000001.hist, sync, put 00000002.wal..., put 00000003.wal..., put
      00000004.wal..., put 00000003.ckpt, remove 00000001.wal... x2,
      remove 00000002.wal...]`: no VERSION delete, no part starting
      before what the backup held, and afterwards the local store holds
      only wal files from its checkpoint's walFrom and that one
      checkpoint.
    - TestStoreCompactThenBackup now compacts with the backup location, as
      `wr manager compact` does; every other caller passes "".
    - CHANGELOG.md: the Go API bullet names CompactDBFileStats's new
      argument; the compact Fixed entry says that with `managerdbbkfile`
      set the log files stay until the next start's backup copies them.
    - Spec E4 and E6: dated 2026-12-07 amendments; `backup-merged` added
      to the store-name lists of the 2026-12-05/06 amendments.
  - Review round 1 (FAIL, fixed): the first fix took a segment's mere
    absence as proof a merge replaced it, so a segment lost any other way
    (reviewer's repro: no compaction, segment 1 deleted locally) made the
    tick delete the backup's only copy, losing 20 completions on restore.
    Now only `backup-merged` is proof. Also missing: the CHANGELOG entries,
    and a case killing mergedAny without its lower bound.
  - Tests: `TestCompactThenBackupTickContinues` asserts no
    startBackupAgain or VERSION delete, the segments put are exactly those
    whose bytes changed, the replaced one is removed after the merged one
    is put, no wal part repeats a byte, the backup restores all 40
    completions, `backup-merged` is gone, a second tick puts no segment,
    and the local wal files and checkpoints are trimmed; its crash variant
    (crashAtEachFirstTickOp) restores all 40 with VERSION present after a
    crash at each op; a segment deleted from an uncompacted store stays in
    the backup over two ticks, warned of once, and the backup restores all
    40; the S3 variants check the ops and the bucket's segments for both
    cases. `TestCompactThenBackupTickReshipsOnlyMerged`: small segments 1
    and 2 then full ones, all shipped; compaction merges only 1 and 2, and
    the tick puts only 00000002.hist and removes only 00000001.hist, and
    the backup restores every completion.
  - Mutants (scratch copy; each FAILED the targeted tests): (a) compaction
    always deletes redundant files; (b) removeReplaced removes nothing;
    (c) removeReplaced before the puts (order assertion, and the crash
    variant restores 20 of 40); (d) mergedAny always false (restores lose
    completions, TestStoreCompactThenBackup too); (B) mergedAny without
    its segs[i-1] lower bound (full segments shipped again); (E) every
    absent segment counted as replaced, deleting without proof (the lost
    segment is removed from dir and S3 backups); (F) compaction never
    notes `backup-merged` (no replaced segment removed).
  - Files: jobqueue/store_compact.go, jobqueue/store_backup_tick.go,
    jobqueue/store_content.go, cmd/manager.go, cmd/manager_test.go, new
    jobqueue/store_compact_backup_test.go, jobqueue/store_compact_test.go,
    jobqueue/store_open_test.go, jobqueue/store_history_blocks_test.go,
    CHANGELOG.md, DEVELOPERS.md, .docs/customdb/spec.md.
  - Gates (round 2): `go build ./...` ok; `go vet ./...` clean with tags
    netgo, netgo,race, netgo,reliability, netgo,reliability_repro and
    netgo,reliability_repro,reliability. `make lint` 3 times, each with a
    fresh GOLANGCI_LINT_CACHE: 0 issues each (an earlier funlen on
    prepareBackup was fixed by reading `backup-merged` in
    readBackupAfresh); go.sum unchanged. farmgate
    (runs/p9compact2/summary.txt): test PASS (1411 passed, 26 skipped, 37
    packages), race PASS (1411 passed, 25 skipped), speed PASS (no
    benchmark or scenario worse by more than 10% at p<0.05, every scenario
    within its thresholds).
  - Review round 2 (FAIL on tests only, fixed with no change to behaviour):
    - E6 test 1 (TestStoreCompactDirectory) now asserts a compaction with
      no backup location leaves no `backup-merged`, killing mutant N
      (compaction always notes merges).
    - TestStoreRuntimeErrorsNameConfigured (db file linked and unlinked)
      gained two cases. A `backup-merged` holding garbage beside a
      backed-up store: a backup tick and then a compaction both fail with
      exactly `<dbFile as configured>/backup-merged holds "garbage\n", not
      a history segment number: expected integer; delete it to let backups
      and compaction go on, after which the backup keeps the segments a
      compaction merged`, and the backup's segments are byte-identical
      after each (the message's advice now names compaction too). And,
      unless root, an unreadable `backup-merged` after a compaction fails
      the tick with `open <dbFile as configured>/backup-merged: permission
      denied` and deletes no backup segment.
    - Mutants (scratch copy, each FAILED): N (above); M, a read error of
      `backup-merged` taken as no file; G, a malformed line accepted.
    - Not done (reviewer incidental 3, not small): a backup location
      counts `backup-cuts` and `backup-merged` as store files, though wr
      never writes them there, so the foreign-file check, a restore's copy
      and the wipes treat a stray one as the store's. Fixing it means a
      backup-side name predicate threaded through backupContentOf,
      splitOtherStoresFiles, the S3 removeStoreObjects, dirTarget's
      removeOwned, the restore copy (store_restore.go) and the dev wipe
      (store_wipe.go), with directory and S3 tests for each; `backup-cuts`
      has behaved so since it was added. Reported to the coordinator for
      routing.
    - Gates (round 3): `go vet ./...` clean with tags netgo, netgo,race,
      netgo,reliability, netgo,reliability_repro and
      netgo,reliability_repro,reliability. `make lint` 3 times, each with a
      fresh GOLANGCI_LINT_CACHE: 0 issues each; go.sum unchanged. farmgate
      (runs/p9compact3/summary.txt): test PASS (1411 passed, 26 skipped,
      37 packages), race PASS (1411 passed, 25 skipped).
  - Review round 3 (orchestrator check, 2026-12-07): round 2's reviewer
    confirmed data safety at every crash point and failed only two missing
    tests; round 3 adds them (no backup-merged without a backup location;
    malformed and unreadable backup-merged fail compaction and the tick,
    named as configured, deleting no backup segment) and rewords that one
    message; mutants N, M and G killed; vet, lint 3x and farmgate
    runs/p9compact3 (test and race, 1411 each) pass. Incidental: next item.
- [x] A backup location treats the store-only names backup-cuts and
  backup-merged as store files (pass 9 compaction review incidental): wr
  never writes either to a backup, yet the foreign-file check does not
  refuse them, a restore copies them into the store (a stray
  backup-merged becomes a merge note), and the dev wipe and another
  store's cleanup may delete them.
  - Names: a store writes `backup-cuts`, `backup-merged` and a
    conversion's `SOURCE`, each also as `.tmp`, and the staged names
    `backup-upload.tmp`, `backup-pre.tmp`, `backup.tmp` and
    `backup-check.tmp`, only in its own directory or a restore's, so all
    ten are in the new predicate `isStoreLocalName` (store_content.go).
    `history.bolt` stays a backup name, as earlier builds shipped it.
  - Red (new jobqueue/store_backup_localnames_test.go,
    TestStoreBackupLocalNames, each case for a directory backup and a fake
    S3 prefix; 52 failures at HEAD, each for the stated reason): a tick
    that reads the backup afresh succeeded with `backup-cuts`,
    `backup-merged` or `SOURCE` there (want `errBackupForeignFile`, 6); a
    first tick at a location holding only a `.tmp` or staged name took it
    for a new backup (want `errNotABackup`, 14); a tick deleted those
    names as its own leftovers (2); a first tick cleaning another store's
    backup deleted them (2); a restore copied `backup-cuts` and the rest
    into the store (2); the dev wipe deleted all ten and kept none (2); a
    dev wipe of a location holding only one of nine of them (all but
    `SOURCE`, already foreign) deleted it rather than refusing (18).
  - Cause: the backup side judged names by the store directory's lists
    (`isStoreOnlyName`, `isStoreFileName`, `isStoreTmpName`,
    `isStoreWritten`), which include names a store writes only locally.
  - Fix: one predicate, `isStoreLocalName`, checked at each backup-side
    site: `judgeStoreName` (new, called by `storeDirContentOf`, which now
    takes `storeDir`) for the location judgement of `dirContentAt` and
    `backupContentOf`, so the tick, `refuseNotStoreBackup` and the wipe
    see such a file as foreign; `isStoreWrittenIn` (dir wipe) and
    `s3Target.isStoreWrittenObject` (S3 wipe) keep it; `noteEntries` and
    `splitOtherStoresFiles` keep it and name it in their warnings;
    `partitionBackupFiles` leaves it out of a restore with the existing
    warn; `checkBackupFiles` refuses `backup-cuts`, `backup-merged` and
    `SOURCE` with `errBackupForeignFile` via new `foreignStoreFile` and
    `isLocalStoreFile` (the `.tmp` and staged names are kept and warned
    of, as any foreign `.tmp`). `errBackupForeignFile`'s text now says "a
    file no store writes there under a name a store uses". Store
    directories are judged as before. A non-regular entry under one of
    these names in a directory backup still fails with
    `errBackupNameTaken` (unchanged, stricter). Two existing tests
    changed: TestLogStoreIncrementalBackupIdentity no longer plants
    `SOURCE` among the other store's files it expects deleted, and
    TestStoreDevWipeNotRegular's backup case plants a checkpoint, not
    `backup-cuts`, as the store's file. Spec E4 amendment dated
    2026-12-07 (store-local names).
  - Mutants (scratch copy, each FAILED TestStoreBackupLocalNames): M1
    `judgeStoreName` guard off (tick and wipe refusals, 32); M2 dir-wipe
    guard off (dir wipe); M3 S3-wipe guard off (S3 wipe); M4 `noteEntries`
    guard off; M5 `splitOtherStoresFiles` guard off; M6 tick refusal off;
    M7 restore guard off; M8 `SOURCE` dropped from the predicate; M9
    staged names dropped; M10 `.tmp` forms dropped; M11 `.tmp` names
    refused at the tick too.
  - Gates: `go vet ./...` clean with tags netgo, netgo,race,
    netgo,reliability, netgo,reliability_repro and
    netgo,reliability_repro,reliability. `make lint` 3 times, each with a
    fresh GOLANGCI_LINT_CACHE: 0 issues each (a first run's 2 gocyclo
    findings were fixed by `judgeStoreName` and `foreignStoreFile`, and
    the mutants rerun on that code); go.sum unchanged. farmgate
    (runs/p9bknames/summary.txt): test PASS (1412 passed, 26 skipped, 37
    packages), race PASS (1412 passed, 25 skipped).
  - Review (fresh reviewer, 2026-12-07): PASS. wr writes none of the ten
    names into a backup on any path (staging is in the store or restore
    directory); every backup-side site uses isStoreLocalName and the store
    directory is judged as before; refusing backup-cuts, backup-merged and
    SOURCE at a fresh-reading tick is the VERSION rule and only operator
    action can cause it; the two changed tests were rightly changed;
    mutants X1-X4 killed; vet, lint, changed tests -race -count 3 and
    farmgate runs/p9bknames pass. Non-blocking: a non-regular entry under
    a local name in a directory backup still fails the tick through
    isStoreNameTaken (stricter, so safe), whose message says a store
    backup writes the name.
- [x] An empty regular file at dbFile stops the start or is restored over,
  where develop started on it (PR review pass 9 area A6 finding 1):
  dbFileFormOf (jobqueue/store_open.go ~203) classes a 0-byte file as
  dbFileUnrecognised, so openDBFileForm sends it to restoreCorruptLogStore
  ("store is corrupt: <dbFile> is not a store directory, bbolt file or
  self-contained backup" with no backup); develop's bolt.Open initialised a
  0-byte file as a new database. A manager killed in its first start
  between bbolt's O_CREATE and its meta-page write leaves such a file.
  - Source: pass 9 A6 reviewer, red TestZZA6EmptyDBFile (empty db,
    openStore production with a backup location: err "store is corrupt").
  - Red (2026-12-07): new cases in TestStoreOpenRestore ("with an empty
    regular file as its db file ...": dir backup, no backup) and
    TestStoreOpenSymlinkedDBFile (empty file at a link's target, no
    backup) failed for the stated reason: the restore case got "recreated
    corrupt (?) db file ... (error with original db file was: store is
    corrupt: <dbFile> is not a store directory, bbolt file or
    self-contained backup)", and both no-backup cases got that error. The
    new 1-byte-file case (still the corrupt path) passed before and after.
  - Cause: dbFileFormOf took every regular file that is not a tar as
    dbFileUnrecognised, so a 0-byte one went to restoreCorruptLogStore.
  - Fix: `jobqueue/store_open.go` regularDBFileForm classes a 0-byte
    regular file (directly or at a link's target) as dbFileEmpty;
    openNotStoreDBFile sends it to openEmptyLogStore, which calls
    replaceEmptyDBFile and then openMissingLogStore, so it restores from
    a backup ("recreated missing db file ...") or makes a new empty store
    ("created new empty db file ..."). replaceEmptyDBFile, under the
    lock, calls logRestoreHook at the new restoreAtEmptyDBFile (test
    seam), Lstats dbFile again and removes it, then fsyncs its directory,
    only if it is still a 0-byte regular file; otherwise it fails with the
    new errDBFileChanged naming dbFile as configured, leaving it, and a
    manager start adds "; stop what else writes to it, and start wr
    again" (startAdvice in `jobqueue/store.go`). A failed Lstat, remove
    or directory fsync stays its error (unreadableOr). openDBFileForm was
    split (openNotStoreDBFile) to keep gocyclo under its limit.
    `wr manager export` and ReadStore need no change: checkStoreDir
    already refuses any regular file as errNotStoreDir, changing nothing.
    New tests besides the red ones: the re-check, via the hook, with the
    file written to (errDBFileChanged, exact message with the configured
    name and start advice, content kept, link kept), replaced by a named
    pipe (pipe kept) and its directory made unsearchable (ErrDBUnreadable
    naming the configured dbFile, file kept). Spec E2 amendment dated
    2026-12-07 and acceptance test 16; the Location section's "anything
    else is corrupt as today's" now excepts an empty file.
  - Mutants (scratch copy, each FAILED TestStoreOpenRestore or
    TestStoreOpenSymlinkedDBFile): M1 size check `== 0` -> `<= 1`; M2
    size check off; M3 re-check's size test off; M4 re-check's
    regular-file test off; M5 whole re-check off; M6 dbFileEmpty sent to
    the corrupt path; M7 (review round 1) the re-check's `os.Lstat` made
    `os.Stat`, killed by the symlink-replacement case. The parent fsync
    is not mutation-tested (no test can observe durability).
  - Gates: `go vet ./...` clean with tags netgo, netgo,race,
    netgo,reliability, netgo,reliability_repro and
    netgo,reliability_repro,reliability. `make lint` 3 times, each with a
    fresh GOLANGCI_LINT_CACHE: 0 issues each (a first run's gofmt and 2
    gocyclo findings were fixed by regularDBFileForm and
    openNotStoreDBFile, and the mutants rerun on that code); go.sum
    unchanged. farmgate (runs/p9emptydb): test PASS (1412 passed, 26
    skipped, 37 packages), race PASS (1412 passed, 25 skipped).
  - Review round 1 (2026-12-07): FAIL on one gap, code correct: mutant
    M7 (`os.Lstat` -> `os.Stat` in replaceEmptyDBFile) survived, and with
    it an empty target replaced by a symbolic link to another empty file
    would have had the link removed. Added a TestStoreOpenSymlinkedDBFile
    case: the hook replaces the target with a link to another empty file;
    the open fails with errDBFileChanged and the link is kept. M1-M7
    rerun in a scratch copy: all KILLED. Also: restorePoint's doc now
    says restoreAtEmptyDBFile comes in an open before any restore; spec
    E2's amendment says a failed directory fsync also stays its error,
    and acceptance test 16 names the symlink replacement. Gates: changed
    tests (TestStoreOpenRestore, TestStoreOpenSymlinkedDBFile,
    TestStoreLockErrorAdvice) `-race -count 3` PASS; `go vet ./...` clean
    with the five tag sets; `make lint` 3 times, fresh caches, 0 issues
    each; go.sum unchanged; farmgate (runs/p9emptydb2): test PASS (1412
    passed, 26 skipped, 37 packages), race PASS (1412 passed, 25
    skipped).
- [x] A redeploy onto an existing server tears that deployment down over a
  local leftover (PR review pass 9 area A9 finding 1): in
  bootstrapDBBackupLocation (cmd/cloud.go ~1135) a PutBackSetAsideDB
  failure (e.g. errLeftoverNotWrs for a non-regular db.corrupt, or a failed
  rename) calls teardown unconditionally, though wrMayHaveStarted (deploy
  reusing a server whose manager does not answer) guards every other
  bootstrap failure, since that server holds its own db and db_bk; the
  older local stat-error path (~1143) likewise tears down.
  - Source: pass 9 A9 reviewer, red
    TestP9A9RedeployDoesNotTearDownForLocalLeftover (no db, a FIFO at
    db.corrupt, wrMayHaveStarted true, zero Provider: panics in
    cloud.(*Provider).TearDown from bootstrapDBBackupLocation).
  - Red (2026-12-07): new TestCloudDeployLocalDBFailure (cmd/cloud_test.go)
    calls bootstrapDBBackupLocation with a zero Provider, whose TearDown
    panics, and cmdExit made to panic; its helper
    bootstrapDBBackupLocationOnZeroProvider tells a teardown (the stack
    holds `cloud.(*Provider).TearDown`) from a die. With no db and a FIFO
    at db.corrupt, and with db a symbolic link to itself (os.Stat fails
    ELOOP, not "not exist", while the put-back's Lstat finds db), the two
    wrMayHaveStarted true cases failed for the stated reason (toreDown
    true), and the two freshly spawned server cases passed.
  - Cause: both the PutBackSetAsideDB failure and the non-"not exist" stat
    failure called teardown and die whatever wrMayHaveStarted said. Develop
    had no put-back step, but did tear down on the stat failure for any
    server, so a redeploy that could not stat the local db destroyed the
    existing server there too; a freshly spawned server keeps develop's
    teardown and die.
  - Fix: `cmd/cloud.go` new bootstrapLocalDBFailure: with wrMayHaveStarted
    it warns with the failure's message plus "; not uploading it, so the
    server keeps its own database" and returns, and bootstrapDBBackupLocation
    returns defaultDBBackupName without uploading; otherwise it tears down
    and dies with the message as before. The put-back message names the
    local db file and the error (errLeftoverNotWrs names the leftover); the
    stat message keeps develop's text, as os.Stat's error already names
    the file (a mutant adding the path again survived, so it was dropped).
    CHANGELOG line added under Fixed > "If the manager could not be
    reached", since develop tore down on the stat path.
  - Mutants (scratch copy, each FAILED TestCloudDeployLocalDBFailure): M1
    guard `if wrMayHaveStarted` -> `if false`; M2 -> `if true`; M3 put-back
    call passes false; M4 stat call passes false; M5 warning removed; M6
    teardown removed from the fresh-server path.
  - Review round 1 (2026-12-07): FAIL on two required changes plus two to
    close the class. R1: on a redeploy a failed upload of the local
    database was silent, though uploadLocalDB can now fail for local
    reasons (createExportFile, exportStore or Sync). It now goes through
    bootstrapLocalDBFailure, whose warning ends "; the server keeps its
    own database"; new TestCloudDeployLocalDBFailure case (store directory
    db, exportStore failing): exactly one log line, naming the error, at
    info level so "copied local database" would show; no teardown, exit 0;
    a fresh server is torn down. Red: the old upload branch failed it (no
    warning). (a) The FIFO case and a new case whose db's parent is a
    regular file (put-back and stat both ENOTDIR) assert exactly one log
    line, so dropping the `return` after the put-back failure is caught.
    (b) bootstrapUploadResourceFiles tore down on a failed local write of
    the cloud key file even on a redeploy (as develop did). Continuing is
    not safe: this deploy's ssh port forwarding (startForwarding's `ssh -i
    keyPath`) uses that file, and os.WriteFile truncates it first, so a
    failed write can leave it unusable, and a later forwarding failure
    tears down unconditionally. So with wrMayHaveStarted it now dies
    without teardown; a fresh server still tears down and dies. The write
    and key upload moved to the new bootstrapUploadKeyFile, which takes
    the key, so a test can reach it without a Provider's resources (a zero
    Provider's PrivateKey panics). New TestCloudDeployLocalKeyFileFailure:
    a directory at the key file's path; redeploy dies with exit 1 naming
    the file, no teardown; fresh server tears down. Red: the old
    unconditional teardown failed it. callOnZeroProvider factors the
    panic classification both tests use. CHANGELOG line extended to the
    upload and the key file.
  - Review round 1 mutants (scratch copy, rerun on the final code, each
    FAILED a changed test): M1-M6 as before (M5 now drops the reworded
    warning); M7 no `return` after the put-back failure; M8 upload call
    passes false; M9 key guard `if !wrMayHaveStarted` -> `if false`; M10
    key failure returns instead of dying; M11 no `return` after the upload
    failure (first survived, as "copied local database" is logged at info;
    killed once that case logs at info).
  - Gates (both items together): `go vet ./...` clean with tags netgo,
    netgo,race, netgo,reliability, netgo,reliability_repro and
    netgo,reliability_repro,reliability. `make lint` 3 times, each with a
    fresh GOLANGCI_LINT_CACHE: 0 issues each (a first run's 2 contextcheck
    findings, warn and die in a helper taking ctx, were fixed by the helper
    making its own context, and the mutants rerun on that code); go.sum
    unchanged. farmgate (runs/p9cloud): test PASS (1413 passed, 26
    skipped, 37 packages), race PASS (1413 passed, 25 skipped).
- [x] CHANGELOG omits two user-visible changes and three docs drift (PR
  review pass 9 area A9 findings 2-4): no entry for an empty dbFile now
  being restored from the backup (8e56370d) rather than develop starting an
  empty database the next backup then wrote over the good backup; the
  refusal list doesn't say start refuses a store directory whose IDENTITY
  wr did not write (e791c3e5); developers/speedlayout.sh says layouts move
  a benchmark by about 10% where DEVELOPERS.md and speed.sh say 15%;
  .golangci.yml ~156-158 has a broken comment wrap; DEVELOPERS.md ~47
  names recoveredRunningJobs, which exists nowhere (pre-existing).
  - Red: none, documentation only.
  - Fix: CHANGELOG.md Unreleased: Fixed > "If the manager crashed" gains,
    first as the highest impact (the whole backup lost), a database left
    empty by a manager killed during its first start now being restored
    from the backup or started new; Changed's refusal paragraph now says
    start also refuses a `managerdbfile` directory whose `IDENTITY` file wr
    did not write ("In both cases" -> "In each case"). speedlayout.sh's
    header now says about 15%, the figure DEVELOPERS.md measured (each
    tree's six layouts spanned about 15%: base -5.8% to +9.5%, head -6.7%
    to +10.1% of base's median) and speed.sh states. .golangci.yml's G703
    comment rewrapped, words unchanged. DEVELOPERS.md now names
    `recoversIntoRun` (jobqueue/server.go, on HEAD and develop), which
    puts a recovered running job, or a reserved one with a recorded runner
    pid and host, back into Run; recoveredRunningJobs was a map #550 added
    and bugfix 260726-4 removed.
  - Gates (both items together): `go vet ./...` clean with tags netgo,
    netgo,race, netgo,reliability, netgo,reliability_repro and
    netgo,reliability_repro,reliability. `make lint` 3 times, each with a
    fresh GOLANGCI_LINT_CACHE: 0 issues each (a first run's 2 contextcheck
    findings, warn and die in a helper taking ctx, were fixed by the helper
    making its own context, and the mutants rerun on that code); go.sum
    unchanged. farmgate (runs/p9cloud): test PASS (1413 passed, 26
    skipped, 37 packages), race PASS (1413 passed, 25 skipped).
  - Review round 1 (2026-12-07): R2: the Changed refusal paragraph had a
    119-character line; the whole paragraph is rewrapped to 80 columns.
  - Review round 1 gates (both items, final code): `go vet ./...` clean
    with the five tag sets; changed tests (TestCloudDeployLocalDBFailure,
    TestCloudDeployLocalKeyFileFailure, TestCloudDeployUploadsLocalDB)
    `-race -count 3` PASS; `make lint` 3 times, fresh caches, 0 issues
    each (a first run's dupword finding in bootstrapUploadKeyFile's doc
    comment was reworded); go.sum unchanged; farmgate (runs/p9cloud2):
    test PASS (1414 passed, 26 skipped, 37 packages), race PASS (1414
    passed, 25 skipped).
  - Review round 2 (fresh reviewer, 2026-12-07): code and tests verified
    (redeploy failures warn once or, for the key file, die without
    teardown; fresh servers keep develop's teardown; mutants A-C killed;
    vet, lint, changed tests -race -count 3, farmgate runs/p9cloud2 PASS);
    FAIL only on the CHANGELOG cloud entry claiming an upload failure used
    to destroy the server (develop ignored it silently). Orchestrator
    reworded the entry: the upload failure now warns. Doc-only; gated with
    this commit. Pre-existing teardowns on other redeploy failures are
    deferred as .docs/delivery-queue.md row 28.
- [x] A file wr never writes, named in upper-case hex, makes a start restore
  the backup over a healthy store (PR review pass 10 area A2 finding 1):
  wal.SegmentNumber (jobqueue/wal/files.go ~89), checkpointNumber
  (store_checkpoint.go ~298) and histSegmentNumber (store_segment.go
  ~1023) parse with strconv.ParseUint base 16, which accepts upper case,
  though wr writes only lower case; a foreign 0000000A.wal is taken as wal
  file 10, checkWALSequence reports a missing file as errStoreCorrupt, and
  the open restores from the backup (losing writes since the last tick and
  deleting the foreign file) or, with no backup, fails as corrupt.
  isStoreOnlyName uses the same parsers.
  - Source: pass 10 A2 reviewer, red TestA2ProbeUpperHexName (no backup:
    "store is corrupt: wal file 00000002 is missing") and
    TestA2ProbeUpperHexNameRestore (backup, 3 later jobs lost: "recreated
    corrupt (?) db file ... from backup", foreign file gone).
  - Red command: `CGO_ENABLED=1 go test -tags netgo --count 1 ./jobqueue
    -run '^TestStoreNamesMatchedExactly$'` on HEAD plus the test. Both
    probes fail for the stated reason: a healthy store holding a planted
    0000000A.wal with no backup fails its open `Expected: nil Actual:
    'store is corrupt: wal file 00000003 is missing'`; with its directory
    backup and 3 jobs stored since, the open restores over it (the 3 later
    jobs `Actual: []string(nil)`, the msg "recreated corrupt (?) db file
    ... (error with original db file was: store is corrupt: wal file
    00000003 is missing)") and the planted file is gone (`open
    .../queue.db/0000000A.wal: no such file or directory`). The other
    names fail too: 0000000A.ckpt and 0000000A.hist fail the open
    (`open .../0000000a.ckpt: no such file or directory`), recovery
    deletes 0000000A.{wal,ckpt,hist}.tmp as a store's leftovers, and in a
    directory or S3 backup a tick takes such a name for a checkpoint,
    segment or wal file this store has not reached (errBackupAhead)
    instead of leaving it, or of refusing a location holding only it as
    another program's.
  - Cause: every parser of a numbered name checked the width and
    strconv's parse, which accepts upper-case hex, and for a wal part's
    offset (strconv.ParseInt) a leading sign, so names wr never writes
    were taken for its files.
  - Fix: one helper in jobqueue/wal/files.go, IsNameDigits(digits,
    width), true only for width lower-case hex digits, exactly what fmt's
    %0*x writes, and ParseNameNumber(digits) on top of it for the 8-digit
    numbers. Every parser of a numbered name uses it: wal.SegmentNumber,
    checkpointNumber (store_checkpoint.go), histSegmentNumber
    (store_segment.go), parseBackupPart's wal file number and
    parsePartOffset's offset (store_backup_tick.go). Every other check
    reaches these (isStoreOnlyName, isStoreTmpName, isHistSegmentTmp,
    walPartsIn, noteEntry, recovery's wal listing, S3 key judging via
    isStoreWritten), so a name spelled otherwise is a file no store
    writes everywhere: an open leaves it, recovery keeps a .tmp of it and
    names it in its warning, a damaged store holding one is refused
    restore (errDamagedStoreHoldsForeign), a tick leaves it in a backup
    (naming a .tmp one in its warning) and refuses a location holding only
    such files (errNotABackup), and a restore leaves it out, naming it.
    Left as they were, by decision: the `%x` lines of backup-cuts and
    backup-merged (Sscanf) are wr's own content in files only a store
    writes, not names, so nothing is judged foreign from them and a
    non-canonical spelling still means the same number; `.bolt-pre-<v>`
    carries a version, not a hex number, matched by prefix as spec E1/E3
    say; VERSION's number is content read by checkStoreVersion. Spec E2
    amended 2026-12-07 (pass 10, A2): names are matched exactly.
  - Test: jobqueue/store_name_exact_test.go TestStoreNamesMatchedExactly,
    over 0000000A.wal, 0000000a.wal.000000000000000A,
    00000001.wal.+00000000000000a, 0000000A.ckpt, 0000000A.hist,
    000000001.wal, 00000001.wal.ffffffffffffffff and the three .tmp names:
    in the store directory with no backup and with a backup (open keeps
    every job and the file, no restore), damaged with a backup
    (errDamagedStoreHoldsForeign naming it), the .tmp ones warned of; in
    a directory and an S3 backup, a tick keeps them all, a restore leaves
    them out naming them and restores every job, and a location holding
    only one is refused with errNotABackup, changing nothing. The
    backup-location form table moved to localNamesBackupForms in
    store_backup_localnames_test.go, shared with TestStoreBackupLocalNames
    (goconst).
  - Mutants (scratch copies of HEAD plus the fix), all 8 KILLED:
    SegmentNumber, checkpointNumber, histSegmentNumber and
    parseBackupPart's number each parsed laxly (width plus ParseUint, as
    before): 2, 11, 11 and 9 failures; parsePartOffset checking only the
    width: 8; IsNameDigits without the case check: 33; without the width
    check: 7; parsePartOffset through ParseUint and int64 (taking
    ffffffffffffffff as -1): 5.
  - Gates: go vet with the five tag sets clean; `make lint` 3 times,
    fresh caches, 0 issues each (a first run's gosec G115 and mnd findings
    on a bitSize-taking helper led to the IsNameDigits/ParseNameNumber
    split); go.sum unchanged.
    Farmgate (runs/p10hexnames): test PASS (1415 passed, 26 skipped, 37
    packages); speed PASS (no benchmark or scenario worse by more than
    10% at p<0.05, every scenario within its thresholds); race first FAIL
    on one assertion, TestStoreFoldNotOnReplyPath's slowest archive
    `Expected '563.423621ms' to be less than '500ms'`, when ssh to
    farm22-ibackup01 failed and race fell back to the local host beside
    the speed gate; rerun alone on farm22-hgi01, race PASS (1415 passed,
    25 skipped). That test's archive path parses no file names; the one
    failure has no load-matched A/B, so it is reported, not attributed.
  - Review (fresh reviewer, 2026-12-07): PASS. The five name parsers are
    the only ones and are exact; writers round-trip at edge numbers (0,
    MaxUint32, offsets to MaxInt64); outcomes match the foreign-file rules
    in the store and dir and S3 backups; red on HEAD, 3 more mutants
    killed; vet, lint, changed tests -race -count 3 and farmgate
    runs/p10hexnames pass. Orchestrator reworded ParseNameNumber's doc as
    suggested (comment-only, gated with this commit). Incidental:
    TestStoreFoldNotOnReplyPath's one 563ms (> 500ms) race failure, with
    race on the local host beside the speed gate, did not reproduce under
    -race -count 10 at load about 8 on 8 cores; not attributed (no
    load-matched A/B), and this diff does not touch that path.
- [x] A learned-requirements load racing a seal can miss the sealed
  segment's samples (PR review pass 10 area A4 finding 1):
  loadReqGroupRecs (jobqueue/reqstat_cache.go ~372) reads the sealed index
  (s.segs()) before the open segment's samples (s.openSampled()), but a
  seal publishes the index (addSegment) and then clears the open samples,
  so a load between the two reads sees neither and caches a recommendation
  without up to an hour of completions, until the next refresh (1s
  default); develop read one bbolt snapshot.
  - Source: pass 10 A4 reviewer, red TestP10A4LoadAcrossSeal (seam between
    the two reads calls sealNow once: RAM 0, expected 5000); swapping the
    reads passes it.
  - Red command: `CGO_ENABLED=1 go test -tags netgo --count 1 ./jobqueue
    -run TestHistoryReqStatLoadAcrossSeal -v` (new, in
    jobqueue/store_history_test.go): q's only sample, PeakRAM 5000, is
    folded into the open segment and loads as 5000; q is invalidated and a
    new test seam, logReqStatReadHook (store_history.go, nil in production,
    called through callHook between loadReqGroupRecs' two reads), calls
    s.sealNow() once; the refresh then got RAM 0, expected 5000, failing
    for the stated reason.
  - Cause: loadReqGroupRecs took s.segs() before s.openSampled(), but
    sealOpen publishes the new index (addSegment) and only then clears the
    open samples, so a seal between the two reads leaves the load with the
    old index and the cleared open samples: neither holds the sealed
    segment's samples.
  - Fix: jobqueue/reqstat_cache.go reads s.openSampled() first and s.segs()
    second, the reverse of the seal's publish order, so a load before the
    clear sees the samples in the open set and one after it sees them in
    the new index (both are atomic loads). A sample in both is harmless:
    mergeReqStatValues sorts the two lists together and drops repeats
    (slices.Compact), so each distinct value is read once, as develop's per-value bbolt keys held
    it, and the window sees nothing else from either source. The comment
    there now states the ordering rule. Other pairings checked: the fold
    (publishOpenSamples) changes only the open samples, then invalidates,
    so read order does not matter to it; openSamplesWith reads both only
    on the folder, under foldMu with seals, so cannot race one;
    publishLoadedOpenSamples and the recovery/open segments.Store run
    before any load. No other reader pairs the two.
    TestHistorySegmentPublishedBeforeInvalidate and
    TestHistoryOpenSamplesPublishedBeforeInvalidate still pass.
  - Mutants (scratch copy of HEAD plus the fix): M1 the reads swapped back
    (segs, hook, open) KILLED by TestHistoryReqStatLoadAcrossSeal (RAM 0,
    expected 5000).
  - Gates: go vet with the five tag sets clean; `make lint` 3 times, each
    with a fresh GOLANGCI_LINT_CACHE, 0 issues (go.sum unchanged); the
    changed tests plus TestReqStatCache under -race -count 3 pass; farmgate
    runs/p10reqstat: test PASS (1416 passed, 26 skipped, farm22-hgi01) and
    race PASS (1416 passed, 25 skipped, farm22-ibackup01).
  - Orchestrator check (2026-12-07): a one-line prescribed reorder plus a
    nil-in-production seam; red then green, the swap-back mutant killed,
    vet, lint 3x and farmgate runs/p10reqstat (test and race, 1416 each)
    pass; committed on that check.
- [x] A compaction killed while deleting a merge's inputs makes the next
  backup tick delete records from the backup (PR review pass 10 area A5
  finding 1): mergeSegments (jobqueue/store_compact.go ~157) deletes the
  inputs in ascending order after noting all in backup-merged, so a crash
  can leave higher inputs beside the merged segment; mergedAny
  (store_backup_tick.go ~435) takes the next local segment above a
  replaced one as the merge by number alone, so for run [1,2,3] merged
  into 3 and killed after removing 1, the tick re-ships leftover input 2,
  never ships the merged 3 (the backup holds the old 3), removes the
  backup's 1 and forgets it: segment 1's completions are gone from the
  backup, and the same tick's checkpoint deletes the wal parts that held
  them.
  - Source: pass 10 A5 reviewer, red TestP10A5MergeCrashMidDeletes
    (segments 1-3 in store and dir backup, compaction stopped at
    compactAtMerged, segment 1 removed, reopen, tick: backup segs [2 3],
    restore holds 40 of 60 completions).
  - Red command: `CGO_ENABLED=1 go test -tags netgo --count 1 ./jobqueue
    -run '^TestCompactKilledMidDeletesThenBackupTick$'` (new, in
    jobqueue/store_compact_backup_crash_test.go) on HEAD plus the test:
    segments 1-3 of 20 completions each in the store and its directory
    backup, a compaction merging them into 3 killed at compactAtMerged
    (its note written), segment 1 then deleted as its merge would have,
    reopen, tick: the backup restores `Expected: 60 Actual: 40`
    completions, the tick having put `00000002.hist` (the leftover input)
    where `00000003.hist` was expected. On HEAD the other new tests fail
    too: every crash state that deleted an input loses completions, the
    S3 case and a crash at each tick op lose 20, two compactions before a
    tick re-ship the leftover 2, and a one-number `backup-merged` makes
    the tick delete the backup's 1 and 2.
  - Cause: `backup-merged` held only the numbers a merge replaced, and
    the tick took the next local segment above each as the segment
    holding its records (mergedAny), by number adjacency alone. A
    compaction killed between its input deletes leaves inputs beside the
    merged segment, so the tick re-shipped a leftover input, never shipped
    the merged segment (the backup holding the run's old last), and
    deleted the backup's only copy of a replaced segment's records.
  - Fix: proof is exact. `backup-merged` holds a line `n m` (8-digit hex)
    for each segment n a merge replaced, m the segment it merged n into
    (the run's last), written durably after the rename and before any
    delete, as before (mergeSegments' noteReplaced now gets `into`).
    noteMergedSegments also moves to m every existing note whose segment
    merged into is one of this merge's inputs, so a second compaction
    before a tick keeps the proof (1->2 becomes 1->4 when 2 and 4 merge
    into 4). The tick (replacedSegments, new provenMerge) counts a
    segment the backup holds and the store lacks as replaced only if its
    note names m, the store holds m and no note names m as replaced;
    shipSegments re-ships exactly those m (mergedAny removed) and only
    then removeReplaced deletes the replaced segments (a put is durable
    once it returns: dirTarget.put syncs the directory). Anything else is
    kept and warned of, as before (message now "as no merge is proven to
    have replaced them"). A one-number line, as the unreleased previous
    format wrote, parses but proves nothing (kept, warned; dropped when
    the file is next rewritten). A malformed line, including one whose m
    is not after n (new errMergedNotAfter), fails the tick with the
    existing message naming the file under dbFile as configured.
    Inputs are still deleted in ascending order: with exact proof the
    order does not matter, and the tests cover every subset deleted.
    Spec E4 and E6 2026-12-07 amendments and DEVELOPERS.md's
    `backup-merged` row describe the new format and rule.
  - Tests (jobqueue/store_compact_backup_crash_test.go):
    TestCompactKilledMidDeletesThenBackupTick, for runs of 3 and 2 with a
    directory backup, kills the merge before its rename, after its rename
    but before its note, and after its note with each subset of its
    inputs deleted; after the next tick the backup restores every
    completion, holds exactly the store's segments, lost only the deleted
    inputs, and put the merged segment before removing any; plus the
    reviewer's case with a fake S3 backup (restored through a directory
    copy of its objects) and a crash at each op of the tick.
    TestCompactTwiceThenBackupTick: segments 1-4 compacted into 2 and 4,
    then into 4 (completed, and killed before deleting 2); the tick puts
    4 before removing 1, 2 and 3 (or 1 and 3), restoring all 80.
    TestCompactBackupMergedNotes: seven malformed lines fail the tick,
    leaving the backup's segments; a one-number file keeps 1 and 2 over
    two ticks, warning once. closedBackedStoreOfSegments(k) replaces
    closedBackedStoreOfTwoSegments (callers in store_compact_backup_test.go
    and store_open_test.go). TestCompactThenBackupTickContinues and
    TestCompactThenBackupTickReshipsOnlyMerged pass unchanged: a completed
    compaction makes the same ops (put the merged segment, then remove
    the replaced).
  - Mutants (scratch copies of HEAD plus the fix), all 4 KILLED: M1
    adjacency-only identification restored (provenMerge takes the next
    local segment above a noted n): 5 failures (40 of 60 restored, S3
    and tick-crash restores, chain re-ships 2); M2 removeReplaced before
    the put loop: 11 (order checks, and restores fail in the tick-crash
    tests, new and TestCompactThenBackupTickContinues'); M3 a one-number
    line taken as proof (by adjacency): 1 (the backup's 1 and 2
    removed); M4 the chain update skipped: 2 (the backup keeps 1).
  - Gates: go vet with the five tag sets clean; `make lint` 3 times,
    each with a fresh GOLANGCI_LINT_CACHE, 0 issues (go.sum unchanged);
    farmgate runs/p10mergecrash: test PASS (1419 passed, 26 skipped,
    farm22-hgi01) and race PASS (1419 passed, 25 skipped,
    farm22-ibackup01).
  - Review round 1 (FAIL): the proof's "store holds m" condition was
    untested; with provenMerge's `!holdsSegment(segs, m)` dropped, the
    whole `Compact|BackupTick|StoreRuntimeErrors` suite passed. Added to
    TestCompactTwiceThenBackupTick: after the first compaction (store
    [2 4], notes `1 2` and `3 4`), segment 2 is deleted from the store
    another way; the tick keeps the backup's 1 and 2, removes only 3
    ([1 2 4]) and restores all 80. That mutant (M5) restores
    `Expected: 80 Actual: 60`: KILLED.
    The "no note names m as replaced" exclusion is not needed for the
    proof (a note is written only once m is in place; afterwards the
    store's m is that segment unchanged or a later merge's, which holds
    all it held). It stays as a deliberate extra guard; provenMerge's and
    replacedSegments' comments, spec E4 and DEVELOPERS.md's row now say
    so. New TestCompactOntoLeftoverInputThenBackupTick builds the one
    state where it matters: full segment 1 and small 2, 3; a compaction
    of 2 and 3 into 3 killed before deleting 2; then one of 1 and the
    leftover 2 into 2, leaving `backup-merged` exactly
    `00000001 00000002` and `00000002 00000003`; two ticks keep the
    backup's 1, warn once and restore every completion. With the guard
    removed (M6) the tick removes 1: KILLED. The warning wording is left
    as is: it says the backup "may" hold their only copy, which stays
    true of what the tick proves, and splitting the message by reason
    would add a second log path for a state only a crash plus a second
    compaction reaches. closedBackedStoreOfSizes generalises
    closedBackedStoreOfSegments for the uneven sizes.
    Mutants rerun on scratch copies over `-run
    'Compact|BackupTick|StoreRuntimeErrors'`: M1 7 failures, M2 11, M3 1,
    M4 2, M5 1, M6 1, all KILLED.
    Gates: go vet with the five tag sets clean; `make lint` 3 times,
    fresh caches, 0 issues; go.sum unchanged; the changed tests plus
    TestStoreOpen* under -race -count 3 pass; farmgate
    runs/p10mergecrash2: test PASS (1420 passed, 26 skipped,
    farm22-hgi01) and race PASS (1420 passed, 25 skipped,
    farm22-ibackup01).
  - Round 2 (orchestrator check, 2026-12-07): round 1's reviewer traced
    the fix correct at every crash point and failed only the untested
    "store holds m" condition; round 2 is tests and comments only (the
    lost-merged-segment case, and the leftover-input-remerged case for the
    extra guard), M1-M6 all killed, vet, lint 3x and farmgate
    runs/p10mergecrash2 (test and race, 1420 each) pass.
- [x] A store holding history.bolt with a missing VERSION is restored over,
  deleting history.bolt (PR review pass 10 area A6 finding 1):
  prepareStoreDir (jobqueue/store_open.go ~620) applies historyBoltOr only
  when VERSION exists; with it absent createStoreDir returns
  errStoreCorrupt ("has no VERSION"), the open restores over the store and
  deletes history.bolt, though spec E1 says such a store is refused with
  errStoreHistoryBolt, restoring and changing nothing.
  - Source: pass 10 A6 reviewer, red TestA6RedHistoryBoltMissingVersion
    (closedLogStoreWithBackup, history.bolt written, VERSION removed:
    "recreated corrupt (?) db file", history.bolt gone).
  - Red: `CGO_ENABLED=1 go test -tags netgo --count 1 ./jobqueue -run
    TestStoreOpenRefusesHistoryBolt`, new leaf "whose VERSION is missing"
    with its backup and with none. Before the fix, with the backup the open
    succeeded, restoring over the store (`result.s` non-nil); with none it
    failed `store is corrupt: <dbFile> has no VERSION`, not
    errStoreHistoryBolt.
  - Cause: prepareStoreDir applied historyBoltOr only to checkStoreVersion's
    error; createStoreDir's errStoreCorrupt for a store directory with no
    VERSION went straight to restoreCorruptLogStore. history.bolt counts as
    a store's file, so a directory holding only it took the same path.
  - Fix: createStoreDir returns its errStoreCorrupt through historyBoltOr
    (jobqueue/store_open.go), so such a store is refused with
    errStoreHistoryBolt naming it, restoring and changing nothing. Done
    there, not in prepareStoreDir, to keep that under the gocyclo limit and
    to leave createStoreDir's other errors (mkdir, read, write) as they
    were. Spec E1 already says this; no spec change.
  - Mutants: M1a, the historyBoltOr wrapper dropped: KILLED (2 assertions,
    both leaves).
  - Gates (all three items together): go vet with the five tag sets
    clean; `make lint` 3 times, each with a fresh GOLANGCI_LINT_CACHE, 0
    issues (go.sum unchanged); farmgate runs/p10open: test PASS (1421
    passed, 26 skipped, farm22-hgi01) and race PASS (1421 passed, 25
    skipped, farm22-ibackup01).
- [x] An empty dbFile with a teardown's .sync beside it ignores the .sync
  (PR review pass 10 area A6 finding 2): step 2's put-back of
  <dbFile>.sync (undoRestoreLeftovers/putBack, store_restore.go ~105, ~227)
  runs only when dbFile is absent, but an empty dbFile is treated as absent
  only at step 4 (8e56370d); a teardown killed between syncLocalDB's
  backup and rename leaves exactly an empty dbFile plus .sync, so the start
  comes up on the stale backup or a new empty store while .sync holds the
  only current copy, which the next teardown overwrites.
  - Source: pass 10 A6 reviewer, red TestA6RedEmptyDBFileWithSync (empty
    dbFile, backup tar as .sync, no backup: "created new empty db file",
    no jobs).
  - Red: the new leaves of TestStoreOpenRestore and
    TestStoreOpenSymlinkedDBFile, and TestStorePutBackSetAsideDBOverEmpty
    (`-run` with those names). Before the fix: empty dbFile +
    self-contained `.sync`, no backup, gave an empty store (snapshot nil);
    with the backup directory as backup, "recreated missing db file ...
    from backup file <backup.dir>" (the stale backup, not the `.sync`); via
    a symlink, "created new empty db file"; PutBackSetAsideDB left the
    empty file and the `.sync`, so a deploy would upload the empty file.
  - Cause: putBack renames a set-aside file only when Lstat(dbFile) is
    ENOENT; 8e56370d made an empty dbFile count as absent only at step 4.
  - Fix (jobqueue/store_restore.go): putBackSynced, after putBack, calls
    putBackOverEmpty, which, when dbFile is an empty regular file and a
    `.sync` is beside it (syncedBesideEmpty; a `.sync` that is not a
    regular file is errLeftoverNotWrs, as beside an absent dbFile), re-checks
    under the lock that dbFile is still an empty regular file
    (recheckEmptyDBFile, split out of replaceEmptyDBFile, same hook point
    restoreAtEmptyDBFile and errDBFileChanged), renames the `.sync` over it
    and fsyncs the directory, logging the existing warning. Renaming over
    the empty file, not removing it first, leaves it untouched if the
    rename fails. undoRestoreLeftovers calls putBackSynced for a dbFile
    that is not a directory once refuseCorruptBeside has passed. Being in
    step 2, a `.sync` that is a bbolt file is still converted at step 3.
    PutBackSetAsideDB shares putBackSynced, so a deploy does the same,
    as spec E7 says it puts back what step 2 would.
  - Other step-2 leftovers, unchanged: a `.corrupt` beside an empty dbFile
    is still refused with errCorruptBesideDBFile, leaving all three. Spec
    E2's rule refuses a `.corrupt` beside any dbFile that is not a
    directory, as a restore never leaves that, and the refusal loses
    nothing. Putting it back would also be safe (an empty file holds no
    data), but the spec does not imply it, so I left it to the owner.
    `.restoring` is removed whatever dbFile is. `.converting` with an empty
    dbFile is step 3's errConvertDBFileTaken, which spec E1's acceptance
    test requires ("a file ... at dbFile"). `.bolt-pre-*` is only the
    conversion's pre name and is not a step-2 leftover.
  - Tests: TestStoreOpenRestore: empty dbFile + `.sync` with no backup
    (restored from `.sync`, warning logged), with the backup directory
    (`.sync` wins), with a `.corrupt` too (errCorruptBesideDBFile, all
    unchanged), with a hook writing to dbFile after it was found empty
    (errDBFileChanged, `.sync` unchanged), a named pipe at `.sync`
    (errLeftoverNotWrs, both unchanged), a 1-byte dbFile + `.sync`
    (errStoreCorrupt, both unchanged).
    TestStoreOpenSymlinkedDBFile: an empty target with a `.sync` beside it
    holding a seeded store's self-contained backup (restored at the target,
    job present, link kept). New TestStorePutBackSetAsideDBOverEmpty.
  - Spec: E2's 2026-12-07 empty-dbFile amendment gains "Amended again
    2026-12-07 (PR review pass 10, A6)" saying step 2 counts it as absent
    for `.sync`, and what stays refused; new acceptance test 17.
  - Mutants: M2a undoRestoreLeftovers' putBackSynced call dropped, M2b
    putBackOverEmpty call dropped, M2c the re-check dropped, M2d the size
    check dropped (a 1-byte dbFile is replaced), M2e the `.sync` type check
    dropped, M2f the `.sync` put back before refuseCorruptBeside: all
    KILLED.
  - Gates (all three items together): go vet with the five tag sets
    clean; `make lint` 3 times, each with a fresh GOLANGCI_LINT_CACHE, 0
    issues (go.sum unchanged); farmgate runs/p10open: test PASS (1421
    passed, 26 skipped, farm22-hgi01) and race PASS (1421 passed, 25
    skipped, farm22-ibackup01).
  - Review round 1 (FAIL; items 1 and 3 correct, item 2 correct for a
    manager start). Fixed:
    1. putBack's directory fsync after renaming a `.corrupt` or `.sync` to
       an absent dbFile still said "left untouched" on failure. putBack now
       takes name and returns notDurableError "it was absent, and <path>
       has been renamed to it". Red (R1, the old return): with no dbFile, a
       `.sync` and the parent mode 0300, the message ended "it has been
       left untouched"; the new leaf asserts the exact message and that
       dbFile holds the `.sync`.
    2. `wr manager compact` (compactLocked -> undoRestoreLeftovers) renamed
       a `.sync` over an empty dbFile, then failed "not a store directory",
       though E6 says it puts back nothing a start would.
       undoRestoreLeftovers, putBackSetAside and putBackSynced take
       overEmpty: true for a manager start and PutBackSetAsideDB, false for
       compaction, which leaves both and fails as before. Red (R2, compact
       passing true): new TestStoreCompactLeavesSyncBesideEmptyDBFile found
       dbFile 15 bytes, not empty.
    3. Surviving mutant, Stat for Lstat on dbFile in syncedBesideEmpty: new
       TestStorePutBackSetAsideDBOverEmpty leaf (dbFile a link to an empty
       file, `<link>.sync`) asserts the link, the empty target and the
       `.sync` unchanged. R3 now fails it (errDBFileChanged from the
       re-check).
    Also: errDBFileChanged's doc covers the `.sync` rename
    (recheckEmptyDBFile); a leaf whose hook removes the `.sync` after the
    empty check, so the rename fails, asserts the empty file is left
    (kills R4, remove-then-rename); R5 (PutBackSetAsideDB passing false) is
    killed by the existing deploy leaf. Spec E2: the pass 10 paragraph says
    compaction leaves both, the fsync sentence now covers step 2's
    put-back to an absent dbFile, and acceptance test 17 gains these
    cases. The symlinked ManagerDBFile + teardown `.sync` mismatch is left
    for its own item.
    Mutants (scratch copies of HEAD plus the fix), all 15 KILLED: R1-R5
    and M1a, M2a-M2f, M3a-M3c re-run on the new code.
    Gates: go vet with the five tag sets clean; `make lint` 3 times, fresh
    caches, 0 issues; go.sum unchanged; the changed tests
    (`TestStoreOpenRestore$|TestStoreOpenSymlinkedDBFile$|TestStorePutBack|
    TestStoreCompactLeavesSync|TestStoreOpenRefusesHistoryBolt`) under
    -race -count 3 pass; farmgate runs/p10open2: test PASS (1422 passed,
    26 skipped, farm22-hgi01) and race PASS (1422 passed, 25 skipped,
    farm22-ibackup01).
- [x] A failed directory fsync after removing an empty dbFile says the
  database "has been left untouched" (PR review pass 10 area A6 finding 3,
  wording): replaceEmptyDBFile (store_open.go ~361) returns syncDir's error
  through unreadableOr, whose message always ends "it has been left
  untouched", though the empty file has been removed.
  - Source: pass 10 A6 reviewer, red TestA6RedEmptyDBFileSyncDirFails
    (parent chmod 0300 at restoreAtEmptyDBFile: the message says left
    untouched, the file is gone).
  - Red: TestStoreOpenRestore leaf "whose directory becomes unreadable
    after the open finds it empty" (hook chmods the parent 0300 at
    restoreAtEmptyDBFile; skipped as root). Before the fix the message
    ended "(open <dir>: permission denied); it has been left untouched, so
    resolve the reported problem and start wr again", with the file gone.
  - Cause: replaceEmptyDBFile returned syncDir's error through
    unreadableOr, whose dbUnreadableError always says "it has been left
    untouched".
  - Fix (jobqueue/store_open.go): dbUnreadableError gains a `done` field,
    used in place of "it has been left untouched" when set, and
    notDurableError(err, name, done) builds one ending ", but that could
    not be made durable". replaceEmptyDBFile returns it with "it was an
    empty file, so held no store, and has been removed";
    putBackOverEmpty with "... has been replaced by <dbFile>.sync". It
    stays ErrDBUnreadable named as configured, so unreadableOr passes it
    through and only a manager start adds ", so resolve the reported
    problem and start wr again" (adviseStart). A second test covers the
    `.sync` put-back's fsync failure.
  - Spec: E2's amendment no longer lists a directory fsync among the
    errors that stay as they are; the pass 10 addition says what it says.
  - Mutants: M3a the old unreadableOr return, M3b putBackOverEmpty's raw
    syncDir error, M3c `done` ignored: all KILLED.
  - Gates (all three items together): go vet with the five tag sets
    clean; `make lint` 3 times, each with a fresh GOLANGCI_LINT_CACHE, 0
    issues (go.sum unchanged); farmgate runs/p10open: test PASS (1421
    passed, 26 skipped, farm22-hgi01) and race PASS (1421 passed, 25
    skipped, farm22-ibackup01).
- [x] With a symlinked managerdbfile, cloud teardown writes `<link>.sync`
  and renames over the link, while an open resolves the link and looks for
  `<target>.sync` (pass 10 A6 review incidental 2): syncLocalDB
  (cmd/cloud.go) works on the configured path, so a teardown killed
  between its renames leaves `<link>.sync`, which a start ignores (it opens
  the stale target) and the next teardown overwrites; a completed teardown
  replaces the link with a regular file, leaving the target stale; deploy's
  PutBackSetAsideDB sees a link and uploads the stale target. Develop's
  teardown also renamed over the path, but the .sync mechanism and E2's
  store-at-the-link's-target rule (b9ab6e08) are new on this branch.
  - Source: A6 fix reviewer, by reading cmd/cloud.go syncLocalDB and
    jobqueue resolveDBFile; suggested fix: syncLocalDB resolves the link and
    works at the target.
  - Round 2 for the three items above (orchestrator check, 2026-12-07):
    round 1's reviewer found items 1 and 3 correct and item 2 correct for
    a manager start, requiring three prescribed changes (putBack's fsync
    wording, compaction not putting .sync back over an empty dbFile, an
    Lstat test); round 2 made exactly those, 15 mutants killed, vet, lint
    3x and farmgate runs/p10open2 (test and race, 1422 each) pass.
  - Red: cmd TestCloudSymlinkedLocalDB (link to a store directory, to a
    bbolt file and to nothing; teardown sync, S3 set-aside, deploy export
    and deploy after a killed teardown) and
    TestCloudTeardownKilledWithSymlinkedLocalDB (real BackupDB from a
    running manager, last rename undone, then jobqueue.Serve on the link),
    plus jobqueue TestStorePutBackSetAsideDBOverEmpty's link leaves. Before
    the fix: backup went to `<link>.sync`, the link was renamed to
    `db.old` or replaced (readlink EINVAL), the export file was made beside
    the link, and a deploy after a killed teardown uploaded nothing.
  - Cause: syncLocalDB, moveLocalDBAsideForS3, uploadLocalDB and
    PutBackSetAsideDB all worked at ManagerDBFile as configured, while an
    open resolves it (resolveDBFile) and works at the target.
  - Fix: jobqueue.ResolveDBFile exports resolveDBFile (errors name dbFile
    as configured; it refuses a `.corrupt` beside a link, as an open does).
    PutBackSetAsideDB resolves, putting back `<target>.corrupt`/`.sync`
    and logging the configured name. In cmd/cloud.go syncLocalDB and
    moveLocalDBAsideForS3 resolve and do every write and rename at the
    target, keeping the link; uploadLocalDB resolves to stat, upload a
    bbolt file and place its export file (uploadExportedStore, split out
    for funlen) beside the target, but still calls exportStore with the
    configured path, so the lock is the one a manager on it takes. A
    dangling link is an absent dbFile at the target. Lock: teardown and
    deploy took no store lock beyond ExportStore's before, and still
    don't. CHANGELOG: `jobqueue.ResolveDBFile` under Added, and a Fixed
    line, as develop's teardown also replaced the link with a regular file
    (and the S3 branch renamed the link to `.old`), leaving the target
    stale: user-visible.
  - Spec: E7 amendment 2026-12-07 (pass 10 A6), signature of
    ResolveDBFile, acceptance test 8; E2's 2026-12-01 amendment marked
    superseded.
  - Mutants (scratch copy): M1 PutBackSetAsideDB unresolved, M2 syncLocalDB
    unresolved, M3 moveLocalDBAsideForS3 unresolved, M4 uploadLocalDB
    unresolved, M5 exportStore given the target (wrong lock): all KILLED.
  - Gates: go vet with the five tag sets clean; `make lint` 3 times, each
    with a fresh GOLANGCI_LINT_CACHE, 0 issues (go.sum unchanged);
    farmgate runs/p10cloudlink: test PASS (1424 passed, 26 skipped,
    farm22-hgi01) and race PASS (1424 passed, 25 skipped,
    farm22-ibackup01).
  - Review round 1 (FAIL, 2026-12-07): ResolveDBFile ran before the
    backup and failed on a `<link>.corrupt` or an unfollowable link, so a
    `--force` teardown destroyed the remote with no local copy, where
    develop's BackupDB always wrote one; surviving mutants A (rollback
    path), D (stale exports looked for beside the link) and E (put-back
    named by its target).
    - Fix: ResolveDBFile no longer refuses a `.corrupt` beside a link
      (followDBFileLinks(dbFile, false)); resolveDBFile, used by open and
      PutBackSetAsideDB, still does (mayFollowLink takes refuseCorrupt),
      so open is unchanged. syncLocalDB warns, naming the error, and
      syncs at the configured path when the link cannot be followed.
      errCorruptBesideDBFile now reads "a db file that is not a store
      directory, or is a symbolic link, has a set-aside .corrupt beside
      it". E7's amendment says both.
    - Tests: TestCloudSymlinkedLocalDB gains a sync with `db.corrupt`
      beside the link (writes `<target>.sync`, renames into place,
      leaves `db.corrupt`), a sync whose final rename fails (store
      directory back at the target, link kept), a stale export beside
      the target that the deploy removes, and a link to itself (warns
      with ELOOP, backs up to `<link>.sync`, returns ELOOP naming it).
      The jobqueue link put-back leaves check the log names the link.
    - Mutants: M1-M5, A, D, E, F (ResolveDBFile refusing `.corrupt`), G
      (no fallback, return the error), H (open not refusing `.corrupt`
      beside a link): all 11 KILLED.
    - Gates: changed tests with -race --count 3 pass (cmd and jobqueue);
      go vet with the five tag sets clean; `make lint` 3 times, each with
      a fresh GOLANGCI_LINT_CACHE, 0 issues (go.sum unchanged); farmgate
      runs/p10cloudlink2: test PASS (1424 passed, 26 skipped,
      farm22-hgi01) and race PASS (1424 passed, 25 skipped,
      farm22-ibackup01).
  - Round 2 (orchestrator check, 2026-12-07): round 1's reviewer found
    the paths and locking right and failed the --force case (resolution
    refusing a .corrupt beside the link, or failing, skipped the local
    backup); round 2 made the prescribed design (teardown's resolve skips
    the .corrupt check, a resolution failure falls back to syncing at the
    configured path with a warning) and closed mutants A, D and E; all 11
    mutants killed (H shows a start's refusal unchanged); vet, lint 3x and
    farmgate runs/p10cloudlink2 (test and race, 1424 each) pass.
- [x] A symlinked dbFile whose target's directory path runs through a
  regular file, or loops, fails the start with an error naming no path (PR
  review pass 10 area A7 findings 1-2): linkedPath
  (jobqueue/store_symlink.go ~138) returns filepath.EvalSymlinks' bare
  ENOTDIR or its "EvalSymlinks: too many links" (not syscall.ELOOP);
  followDBFileLinks returns it unwrapped, unreadableOr claims neither, so
  a start fails with "not a directory" or "EvalSymlinks: too many links",
  naming neither dbFile nor giving advice; develop said "open <dbFile>:
  not a directory" / "too many levels of symbolic links".
  - Source: pass 10 A7 reviewer, red TestP10A7LinkThroughFileNamesDBFile
    (queue.db -> <tmp>/afile/sub/target.db with afile a regular file) and
    TestP10A7LinkThroughLoopNamesDBFile (queue.db -> <other>/loop/target.db
    with loop -> loop).
  - Red: two Conveys added to TestStoreOpenSymlinkedDBFileErrors (a link
    to <tmp>/afile/sub/target.db with afile a regular file; a link to
    <other>/loop/target.db with loop -> loop) failed for the stated
    reason: ResolveDBFile returned "not a directory" and "EvalSymlinks:
    too many links" (not wrapping ELOOP), and a start returned them
    without ErrDBUnreadable or advice. A new TestCloudSymlinkedLocalDB
    Convey (teardown sync of a link through a regular file) failed too:
    its warning said "... itself: not a directory", naming no path.
  - Cause: followDBFileLinks returned linkedPath's EvalSymlinks error
    unwrapped. EvalSymlinks returns a bare syscall.ENOTDIR, Lstat or
    Readlink path errors, or an errors.New "too many links" with no
    sentinel (go1.27.1 path/filepath/symlink.go), and
    openErrorThatIsNotCorruption claimed no ENOTDIR.
  - Fix: followDBFileLinks now returns `&fs.PathError{Op: "open", Path:
    dbFile, Err: lookupErrno(err)}`. lookupErrno returns the errno err
    carries, as an open through the links would fail with, or ELOOP for
    one with no errno. Only EvalSymlinks' "too many links" carries none,
    so the code matches no message strings. openErrorThatIsNotCorruption
    now claims ENOTDIR, which is not evidence of damage. So ResolveDBFile
    (cloud teardown and deploy) says "open <dbFile>: not a directory" or
    "open <dbFile>: too many levels of symbolic links", and a start wraps
    that in ErrDBUnreadable with the usual advice to resolve the problem
    and start wr again. Teardown's fallback still warns and syncs at the
    configured path; the new cmd test pins it, with the link kept.
  - Mutants (scratch copy, the three new tests): A drop the PathError
    wrapping, B lookupErrno returns err instead of ELOOP, C drop ENOTDIR
    from openErrorThatIsNotCorruption, D name the resolved path instead
    of dbFile, E keep EvalSymlinks' error inside the PathError: all 5
    KILLED.
  - Gates: TestStore* (jobqueue) and TestCloud* (cmd, -race) pass; go vet
    with the five tag sets clean; `make lint` 3 times, each with a fresh
    GOLANGCI_LINT_CACHE, 0 issues (go.sum unchanged); farmgate
    runs/p10linkerr: test PASS (1424 passed, 26 skipped, farm22-hgi01)
    and race PASS (1424 passed, 25 skipped, farm22-ibackup01).
  - Orchestrator check (2026-12-07): the prescribed wrap (PathError naming
    dbFile, errno or ELOOP) plus ENOTDIR joining the existing not-damage
    list beside EISDIR and ELOOP; 5 mutants killed; vet, lint 3x and
    farmgate runs/p10linkerr (test and race, 1424 each) pass; committed on
    that check.
- [x] A deploy deletes any file named `<db>.export-*`, not just those wr
  writes (PR review pass 10 area A9 finding 1): removeStaleExports
  (cmd/cloud.go ~1362) removes every unlocked regular file with the prefix,
  but createExportFile (os.CreateTemp(..., base+".export-*")) only makes a
  run of digits after it, so a user's db.export-mine.tar is deleted.
  - Source: pass 10 A9 reviewer, red TestA9RemoveStaleExportsKeepsUserFile
    (db.export-mine-2026-12-07.tar beside a store directory is removed).
  - Red: new Convey in TestCloudDeployUploadsLocalDB (cmd/cloud_test.go):
    a user's db.export-mine-2026-12-07.tar beside a store directory must
    survive removeStaleExports and the upload step; it failed with "open
    .../db.export-mine-2026-12-07.tar: no such file or directory".
  - Cause: removeStaleExports matched names by prefix alone. go1.27.1
    os/tempfile.go nextRandom is strconv.FormatUint(uint64(uint32(rand)),
    10), so a name createExportFile makes is the prefix plus one or more
    decimal digits and nothing else.
  - Fix: new isExportFileName(name, prefix) accepts only the prefix
    followed by one or more digits; removeStaleExports uses it, leaving any
    other name silently (only removal failures warn, as before). The red
    test also covers `db.export-` and `db.export-1234.bak`, and checks the
    dir holds exactly db plus those three. TestCloudSymlinkedLocalDB's
    stale file is now `exportFileInfix+"3141592653"`, as wr writes, so it
    still proves a real stale export beside the link's target is removed.
  - Mutants (scratch copy, the two tests): M1 prefix-only match restored
    (return true), M2 drop the empty-suffix check, M3 accept a leading
    digit only, M4 never match: all 4 KILLED.
  - Gates: go vet with the five tag sets clean; `make lint` 3 times, each
    with a fresh GOLANGCI_LINT_CACHE, 0 issues (go.sum unchanged);
    farmgate runs/p10export: test PASS (1424 passed, 26 skipped,
    farm22-hgi01) and race PASS (1424 passed, 25 skipped,
    farm22-ibackup01).
- [x] CHANGELOG's lock-file entry omits that managers reaching one database
  by different paths no longer lock each other out (PR review pass 10 area
  A9 finding 2): develop's flock was on the bbolt file; the new lock is
  beside managerdbfile as configured (spec ~1274 and its 2026-11-29
  amendment; cmd/conf.go says to name the database by the same path).
  - Red: none (docs only); the Unreleased entry said only that the
    directory holding managerdbfile must be writable.
  - Cause: the entry described the new lock's location but not the lost
    protection develop's flock on the bbolt file itself gave managers
    reaching it by different paths.
  - Fix: CHANGELOG.md Unreleased lock entry now adds: "Give every config
    that uses one database the same `managerdbfile` path: managers
    reaching it by different paths, such as a symbolic link and its
    target, no longer lock each other out, as the lock was on the database
    file itself." (lines <= 80 columns).
  - Mutants: none (no code).
  - Gates: shared with the item above (vet, lint 3x, farmgate
    runs/p10export test and race PASS).
  - Orchestrator check for the two items above (2026-12-07): prescribed
    fixes (digits-only export names; one CHANGELOG sentence); 4 mutants
    killed; vet, lint 3x and farmgate runs/p10export (test and race, 1424
    each) pass; committed on that check.
- [x] A re-run that completes during a history query is answered with the
  job's previous completion (PR review pass 11 area A4 finding 1): queries
  copy the overlay under s.mu (viewHistory, store_history_read.go ~1030)
  but check liveness later, key by key, through liveKey (archivedJob ~468,
  segRefs in store_history.go ~223, offerArchived, addStatus, segRecent);
  an archive publishes the new overlay entry and the live removal together,
  so a re-run of a key with an older sealed completion that archives
  between the copy and the check is neither in the copy nor live, and
  segRef finds the old completion; develop's View snapshot returned nothing
  or the new one.
  - Source: pass 11 A4 reviewer, red TestA4StaleRerunCompletion (job
    archived, folded, sealed; re-added live; logViewHistoryHook archives the
    re-run; retrieveCompleteJobsByRepGroup returns the first run's EndTime).
  - Red: new TestHistoryQueryRerunDuringQuery
    (jobqueue/store_history_rerun_test.go) on HEAD fails 16 assertions:
    the by-rep-group, oldest-page, recent and status-details queries answer
    with the first run's EndTime when the re-run archives from
    logViewHistoryHook, with the first completion sealed, in the overlay, or
    in the overlay and folded with the re-run (12); and a by-rep-group and a
    status-details read during which the re-run archives and folds into a
    segment the read's index lacks answer with the first run (4). The
    sealed-then-fold-in-hook case and the reverse-race cases already pass.
  - Cause: liveKey was the only per-key check, and the copy held no
    liveness, so a key live at the copy whose re-run archived (and maybe
    folded) before the check was not live and not in the copy, and segRef
    (or the copy's older overlay entry) gave the old completion.
  - Fix: historyRead.skips (store_history_read.go) replaces liveKey in
    archivedJob, segRefs, offerArchived, addStatus and segRecent: under one
    s.mu read lock it skips k if live, or if its current overlay entry is
    not the copy's; if neither has one and the folded position moved since
    the copy, foldedSince checks the segments a fold since the copy can
    have committed to (numbered from histIndex.foldSeg at the copy, via
    histIndex.newestFrom) for a newer completion than the copy's entry, or
    r's segments' (no second lookup when that is r's open segment). Both
    view functions note folded and foldSeg under s.mu (noteFolded). A key
    re-added and re-archived after the copy is now skipped rather than
    answered with the copy's entry (develop gave the copy's). Live-or-not
    queries (by keys, historyJobs) are unchanged: their copy-time answer is
    as of the copy. TestStatusSummaryDetailsMatchFullDecode's "finds the
    second archived again" case asserted the stale answer; it now deletes
    the live re-add mid-read instead, keeping its point (segUsages reads a
    key skipped as live at readUnindexed from its record).
  - Speed: BenchmarkRepGroupStatusDetails and BenchmarkRepGroupFullDetails
    A/B vs HEAD, 6 alternating rounds, medians within -1.0%..+4.7% (noise;
    the per-key check takes the same one read lock). Worst case, every key
    taking the fold-since path (fast path disabled): status details 10k
    about 9.0ms to 11.2ms (open-segment history), full details unchanged;
    that path runs only when a fold drops overlay entries mid-query.
  - Mutants (scratch copy, 14, all killed): overlay-entry check dropped;
    copy-has-k `>=` and `false`; copy-lacks-k `false` and `true`; open
    shortcut always taken; foldSeg +2; newestFrom open `>`; live check
    dropped; liveKey back in segRecent, segRefs, offerArchived, addStatus,
    archivedJob.
  - Gates: go vet with the five tag sets clean; `make lint` 3 times, each
    with a fresh cache, clean (go.sum unchanged); farmgate runs/p11rerun:
    test PASS (1425), race PASS (1425), speed PASS. A first farmgate run
    failed test and race only on TestStatusSummaryDetailsMatchFullDecode's
    stale-answer case, since adapted (see Fix).
  - Review round 1 FAIL, two defects in skips, both fixed:
    - Checkpoint regression: skips compared overlay entries by pointer, but
      a checkpoint's swapRefs replaces each unfolded entry with a
      ref-swapped copy while queries hold their refs, so every query
      dropped every unfolded completion during a checkpoint. Red (new case
      "a query during which a checkpoint swaps its overlay entry's Refs
      answers with it"; HEAD passes): the pass-1 fix fails all 5 queries
      (Expected 1, Actual 0). Fix: compare by seq
      (`!ok || current.seq != copied.seq`): putOverlay installs only a new
      complete record's entry, always of a higher seq (applyComplete drops
      outranked ones), and swappedHistory copies seq, so the same seq is
      the same completion; st.replaced is not read by queries.
    - Overtaken re-run hole (also on HEAD): dropFolded raises folded before
      it drops overlay entries, so a query copying in between saw an
      unchanged folded position and answered with the dropped first
      completion once a re-run whose fold overtook its apply left the key
      not live. Red (new case "a query that copies the overlay while a fold
      of the re-run's completion, overtaking its archive, drops the first";
      logFoldBatchHook starts the query, logViewHistoryHook holds it until
      the fold is done and the held archive applied): HEAD and the pass-1
      fix both fail 4 (Expected 06:06:07, Actual 05:06:07). Fix: note and
      compare logState.dropped, raised only once a fold has dropped all it
      folded, instead of folded (historyRead.dropped); foldedSince then
      finds the re-run in the open segment at or after foldSeg and skips.
    - Also added: a job re-run twice during a query, with and without a
      fold after each run, answers with neither earlier run (in the sealed
      and overlay Givens); the decode test's doc comment now names the
      delete.
    - Red on HEAD with the final test file: 32 failures (24 stale
      first-run answers across 6 scenarios, 4 post-index reads, 4
      overtaken folds); the checkpoint case passes on HEAD.
    - Mutants (scratch copy, 18; 17 killed): pointer compare (5), folded in
      noteFolded (4), copy-missing not skipped, plus the 14 above re-run.
      Survivor: folded read in skips against the dropped snapshot. It was
      called equivalent here; that was wrong. It is the round-3 fix (see
      below), and the round-2 code was the defect.
    - Speed A/B vs HEAD, 6 alternating rounds: StatusDetails +1.9..+3.9%,
      FullDetails -3.6..+9.3% under load 3-5; a 10-round rerun of
      FullDetails/1400 gave +0.7% cold, +2.3% warm (about 6us per 1000
      keys).
    - Gates: go vet with the five tag sets clean; `make lint` 3 times, each
      with a fresh cache, clean (go.sum unchanged); farmgate runs/p11rerun2
      test PASS (1425), race PASS (1425), speed FAIL twice on one row
      only, BenchmarkJobKey +137% and +141% (base ~29ns; head 37ns in
      layout 0, 62-84ns in layouts 1-5). Job.Key is not in this diff. With
      CGO_ENABLED=0 as speed.sh builds: HEAD product code plus this
      round's test files alone reproduces it (layout 0 ~29ns but layouts
      1-2 52-57ns, 3 36ns), this round's product code alone does not
      (29-31ns in every layout), and both together give 37ns / 67-77ns.
      `go tool nm` shows the test files move (*Job).Key and
      (*jobKeyMemo).matches by 0x140 bytes in the binary; speedlayout.sh
      pads only test code after the product code, so its layouts cannot
      pool this away. A code-placement artifact of the test files, not a
      product slowdown; needs the orchestrator's call on the speed gate.
  - Review round 2 FAIL, one hole, fixed:
    - Mid-drop hole: comparing the current dropped position with the one
      noted holds throughout a fold that is already dropping at the copy,
      since dropFolded raises folded, drops complete records batch by
      batch, and only then raises dropped. A query that copies after the
      fold raised folded and reads a key once that fold has dropped its
      first completion and the overtaken re-run's archive has applied (to
      the live plane only) saw it not live, with no overlay entry and an
      unchanged dropped position, and answered with the first run. Red:
      the reviewer's TestRevRedDropMidFold, folded into
      TestHistoryQueryRerunDuringQuery as the overtaking-fold case's
      mid-drop variant (the query reads from logFoldBatchHook once the
      overlay entry is gone, asserting folded is past dropped then); the
      round-2 code fails 4 queries (Expected 06:06:07, Actual 05:06:07);
      the status count can only check n <= 1.
    - Fix: skips compares the current folded position with the dropped
      position noted at the copy. A fold raises folded before it drops
      anything and dropped only once it has dropped it all, so equality
      proves no drop since the copy nor one in progress at it; otherwise
      foldedSince decides. Comments on historyRead.dropped, noteFolded and
      skips state that invariant.
    - JobKey speed waiver (orchestrator decision, reviewer confirmed):
      BenchmarkJobKey's farmgate speed regression is a code-placement
      artifact of the test files; the product diff alone leaves
      (*Job).Key at the same address and about 29-30ns (evidence above).
      A speed FAIL on that row alone is accepted; any other row is not.
    - Red on HEAD with the final test file: 36 failures (24 stale first-run
      answers, 4 post-index reads, 4 overtaken folds, 4 mid-drop reads).
    - Mutants (scratch copy, 18, all killed): compare current dropped (the
      round-2 code, 4), note folded (the round-1 code, 8), pointer compare
      (5), copy-missing not skipped (8), plus the 14 earlier ones.
    - Speed A/B vs HEAD, 6 alternating rounds: StatusDetails +1.4..+5.4%,
      FullDetails -3.1..+6.8% (noise range as before).
    - Gates: go vet with the five tag sets clean; `make lint` 3 times, each
      with a fresh cache, clean (go.sum unchanged); farmgate runs/p11rerun3
      test PASS (1425), race PASS (1425), speed PASS.
  - Review round 3 FAIL, two more holes, and a redesign:
    - Overtaken re-run read before its fold drops anything: the query
      copies (first completion A, key live) once the fold that folded the
      re-run B has raised folded; B's archive applies to the live plane
      only; the query reads before the fold's batch drops A, so the overlay
      entry is still A (same seq) and the key not live, and it answered A.
    - segRefs and segRecent looked the key up before asking skips, so a
      re-run archiving and folding into r's open segment between the two
      left skips trusting a later lookup the caller had already made.
    - Three rounds each found a new interleaving in the position-comparison
      design (folded/dropped snapshots, foldSeg, foldedSince), so it is
      replaced, by the orchestrator's decision, with a rule that depends on
      no fold or drop ordering: a query answers for k with the complete
      record of seq it is about to read only if, checked at once under
      s.mu, k is not live and seq is the newest complete seq the store
      holds of k (then logState.newestComplete: the higher of the history key
      index entry and the seq the current segments' key index maps k to,
      sealed or open). skips is now skips(k, seq), called with the seq of
      the very entry each caller then reads.
    - Premises checked in code: the history key index and the segments'
      key entries hold the same complete record seqs (historyOutranksIn
      compares them directly); foldIntoSegment commits the fold (applying
      it to the open segment in place, under its lock) before dropFolded,
      and unhistory drops a key's index entry only at or below the seq a
      segment now holds; an overtaken complete record is outranked only by
      the folded position or a held seq, so its seq is then in a segment;
      lookup returns the newest segment's entry, open first, and a fold
      writes a key's record only above the segments' last
      (appendCompletions), so that entry has the highest seq; compaction
      is offline and copies records unchanged; a seal publishes the sealed
      segment in place of the open one with the same records; swapRefs
      keeps each entry's seq. So at every instant either k is live, or its
      newest completion is in the history key index or a segment.
    - Callers now read exactly the entry they checked: archivedJob checks
      the copy's overlay entry or the segRef it decodes; segRefs checks
      each ref it returns; segRecent checks and decodes the looked-up ref
      (the endedSince ref carries no seq, which the first draft passed and
      the folds-answer-with-it cases caught); offerArchived and addStatus
      check the entry they offer or add, addSegStatus taking the ref;
      decodeSelected decodes through archivedJobsByKey, so re-checks what
      it decodes and leaves out a candidate skipped by then. Removed as
      dead: noteFolded, historyRead.dropped, foldedSince,
      histIndex.newestFrom and foldSeg.
    - Tests: the reviewer's TestRevRedOvertakenBeforeDrop is a third read
      point (readBeforeDrop) of queryDuringOvertakingFold, across all five
      queries; TestRevRedSegRefsLookupBeforeSkips is a reader-level case
      (lookup, re-run archives and folds into r's open segment, then
      skips with the looked-up ref's seq). All earlier cases pass.
    - Cost: a current segments lookup per key cost StatusDetails/10000
      +36% (history in the open segment). skips(k, seq, segSeq) now skips
      that lookup only where it provably repeats the caller's own: the
      caller passes the seq of k's entry in r's segments (the ref it reads,
      or for an overlay entry a lookup of r's segments), and while the
      store's segment index is still r's and its open segment has had no
      commit since r took it (histOpen.commits, counted under the open
      segment's lock before each commit changes it), a lookup now would
      read the same immutable or unchanged index, so newest is
      max(history entry, segSeq); otherwise logState.newestComplete looks
      the key up in the current index. This rests on immutability, not on
      fold ordering.
    - More tests: the oldest-page query groups by EndTime, so its counts
      show which completion each counted (an unchecked offer survived
      before); a reader-level case selects an oldest page, re-adds the job,
      then decodes the selection, which must leave it out.
    - A reader-level recent case folds another completion into the open
      segment during the read, so the full lookup path runs, with the
      job's own completion in that segment: it must still be answered.
    - Red on HEAD with the final test file (the reader case using HEAD's
      liveness check): 42 failures.
    - Mutants (scratch copy, 21; 20 killed): live check dropped (8);
      history-only and segments-only newest, on the full and the
      unchanged-index path (2, 36, 1, 22); `!=` to newest < seq (41);
      segRecent passing the endedSince ref, which has no seq (1, killed by
      the recent read case); decodeSelected decoding without a check (1);
      overlay entries ignoring their segment seq (9); segsUnchanged always
      true (5) or ignoring commits (1); commits never counted (1); liveKey
      back in each of segRecent, segRefs, offerArchived (both paths),
      addStatus (both) and archivedJob (both). Survivor: segRecent decoding
      by key (r.jobs) instead of the refs it checked; no seam lies between
      its check and its decode, and a lookup there can only reach the same
      record or a newer one folded into r's open segment meanwhile, never
      an older one.
    - Speed A/B vs HEAD, 6 alternating rounds, with the unchanged-index
      path: StatusDetails -2.4..-0.4%, FullDetails -5.1..+1.7% (the full
      lookup on every key had given StatusDetails/10000 +36%).
    - Gates: go vet with the five tag sets clean; `make lint` 3 times, each
      with a fresh cache, clean (go.sum unchanged); farmgate runs/p11rerun4
      test PASS (1425), race PASS (1425), speed PASS.
  - Review round 4: correctness PASS (premises verified, 600-iteration
    seeded stress of fold, seal and checkpoint during queries), FAIL on
    cost: whenever a fold committed to r's open segment during a query, as
    one does about once a second in production, newestComplete looked the
    key up across every sealed segment under s.mu. The reviewer's 41-segment
    benchmark with a fold every 5ms measured status count +72% and status
    details +70% over HEAD.
    - Fix (O(1) segments per key): r's sealed segments never change, so
      only these can hold anything newer than segSeq, which skips' new
      segsNewest reads: while the store's index is still r's, r's open
      segment, and only once a commit has changed it; once the index has
      changed, the store's open segment and the segments numbered after
      r's last sealed one (segment numbers only grow, and a seal publishes
      r's open segment under its own number, so it is among them),
      newest first, stopping at the first that holds k. takeSegs notes r's
      last sealed number. logState.newestComplete is removed as unused.
    - Benchmark: BenchmarkRepGroupStatusManySegments (status_summary_decode
      _test.go, with the RepGroup benchmarks): a 10k-job rep group in the
      oldest of 41 sealed segments, quiet and while another job folds every
      5ms. A/B vs HEAD, 6 alternating rounds: quiet +0.1% / -0.8%, folding
      +6.5% (count) / +2.5% (details); StatusDetails -0.0..+4.1%,
      FullDetails -2.8..+2.0%. It is not in speed.sh's benchmark list.
    - Tests: reader-level cases that change the segments after the read
      takes its index, asserting which path runs (index unchanged with a
      commit to its open segment; index changed by a seal), for the job's
      own completion (in the open segment, then another folds; the segment
      seals and another folds into a new one: answered exactly) and for a
      re-run (folds into r's open segment; folds then seals; folds, seals
      and another folds into a new one: never the first). The reviewer's
      deterministic probes are added as query cases (fold, seal, another
      folds; fold then checkpoint; checkpoint then fold); its timing-based
      stress is not.
    - The first mutant run let "sealed-since check dropped" survive: the
      reads look the re-run up in r's open segment object, which still
      holds it after the seal, so they never held the first's ref. Added
      lookup-then-check reader cases (look up, re-run completes and folds,
      the segment seals, optionally another folds into a new one; then
      check the looked-up ref), which kill it.
    - Mutants (scratch copy, 13; 12 killed; the segsNewest ones re-run after
      gocognit split out sealedSinceSeq): r's open segment check dropped
      (1); the store's open segment check dropped (5); the sealed-since
      check dropped, so the changed-index path reads the open segment only
      (2); the changed-index path returning segSeq (6); the sealed-since
      scan stopping one segment early (2); commits ignored (1) or not
      counted (6); live check dropped (8); history ignored (22); segments
      ignored (56); newest < seq (41); overlay segSeq ignored (24).
      Survivor: r's last sealed number never noted, so a changed index
      scans every sealed segment: right answers, cost only.
    - Gates: go vet with the five tag sets clean; `make lint` 3 times, each
      with a fresh cache, clean (go.sum unchanged) after splitting
      sealedSinceSeq out of segsNewest (gocognit) and a wsl fix; farmgate
      runs/p11rerun5 test PASS (1425), race PASS (1425), speed PASS.

- [x] An older copy of the backup swapped in under the same IDENTITY makes a
  tick ship a backup that silently drops most jobs (PR review pass 11 area A5
  finding 1): after its first tick, checkBackupStillOurs
  (store_backup_tick.go ~1452) checks only the backup's IDENTITY, then ships,
  deletes and drops parts and checkpoints from in-memory notes (b.parts,
  b.ckpts, b.hists, shippedCkpt, done). An operator restoring a snapshot of the
  backup dir, or a mount coming back over a backup a tick rebuilt on local
  disk, gives a backup with this identity but older content; the next tick
  leaves gaps and never ships the newer checkpoint, returns nil, and restore
  treats the gap as a torn tail and loses everything after it.
  - Source: pass 11 A5 reviewer, red TestP11A5OlderBackupCopySwappedIn
    (restore Expected 2470 Actual 10) and TestP11A5BackupGoneThenBack
    (Expected 4920 Actual 10).
  - Red command: `go test -tags netgo --count 1 ./jobqueue -run
    TestLogStoreIncrementalBackupOlderCopy` on HEAD with the new tests:
    FAIL in 4 cases: the older copy put back (restore holds 10 of 2470
    jobs); a tick failing after a wal part, then the copy put back
    (restore fails: "store is corrupt: history's folded position, in wal
    file 00000000 at 0, is before checkpoint 00000006 and its backlog,
    from wal file 00000005 at 4060"); the backup moved away, made again
    by two ticks, then moved back (10 of 2470); a fake S3 backup's older
    objects put back (10 of 2470).
  - Approach: a per-backup mark (spec E4, amended 2026-12-08). A tick
    that changed the backup ends, after VERSION, by putting `backup-mark`
    holding `crypto/rand.Text()` and a newline, and notes it; every put or
    delete through the new incBackup.put/remove forgets the noted mark
    first, as does forgetContents, so a tick that changed the backup and
    then failed leaves none noted. A later tick whose IDENTITY check
    passes reads the mark (readStart of len+1 bytes): none noted reads
    the backup afresh silently; another mark or none in the backup logs
    backupNotMarkedLogMsg at warn and reads it afresh (prepared=false,
    so prepareBackup runs as at a first tick); a read failure lists the
    backup (backupLacks, shared with startAgainIfIdentityGone): lacking
    the mark reads afresh, else the tick fails, changing nothing. Idle
    ticks put nothing. A listing-vs-notes comparison was rejected: it is
    O(files) a tick (a sealed segment an hour), the mark is one small
    read. `backup-mark` is in isStoreOnlyName (owns a location, deleted
    by another store's first tick and the development wipe, its .tmp a
    store leftover), and partitionBackupFiles leaves it out of a restore
    silently (superseded by review round 1 below). Not covered: a copy put back while a tick runs (that
    tick's mark then names the copy).
  - Tests: TestLogStoreIncrementalBackupOlderCopy (older copy put back,
    with and without its mark; tick failing after a wal part then the
    copy put back, with no warning; only the mark replaced: one warning,
    the next tick finds its own mark; mark unreadable: tick fails,
    changes nothing, then ships; moved away, remade by two ticks, moved
    back; fake S3 objects put back; ticks on their own backup read the
    mark once each and never re-read). Adjusted: E4 test 1's non-part
    puts include backup-mark; the S3 own-identity tick makes 2 GETs; the
    other-store crash-at-each-op test skips the hold-or-refuse check once
    VERSION is put (a crash at the mark put leaves this store's whole
    backup); FailingTicksSealOnce marks the backup after its direct
    startBackupAgain so the next tick keeps its notes; the one-foreign-
    file wipe test asserts the warning does not name backup-mark.
  - Per-tick cost (dir target on /nfs/hgi, 60 ticks x 3 alternating
    rounds, HEAD vs fix): idle tick median 0.25-0.28ms -> 2.03-2.16ms
    (the mark read; each idle tick here followed a tick that replaced
    the mark, so NFS revalidates it); a tick shipping 10 jobs 4.7-5.0ms
    -> 10.1-10.7ms (the fsync'd mark put). S3: +1 GET a tick, +1 PUT a
    changing tick. At one tick per 30s this is under 0.04% of the time.
  - Review round 1: FAIL, verified by the orchestrator: with backup-mark in
    isStoreOnlyName, a user's own file of that name made the whole
    directory wr's. Red TestP11A5RevUserBackupMarkFile, 3 cases: a user
    dir as dbBkFile holding backup-mark and precious.txt got a backup
    and the user's file overwritten (HEAD refused, errNotABackup); a user
    dir as dbFile holding backup-mark and notes.txt opened as a corrupt
    store with no VERSION (HEAD: errNotStoreOrFile); a dev wipe deleted
    the user's backup-mark in both (HEAD refused).
    - Fix (orchestrator's ruling): backup-mark never makes a location
      wr's on its own. It is out of isStoreOnlyName; judgeStoreName
      never lets it own or count as written in a backup; in a store
      directory it is a file no store writes. In a backup its content
      decides, as for VERSION (contentDecides, isStoreFileContent,
      isBackupMark: 26 base32 characters and a newline), and
      backupStoreFiles reads it. checkBackupFiles, after the location is
      judged a store's backup by its other files, refuses a backup-mark
      that is not wr's with errBackupForeignFile, changing nothing, so
      markBackup never puts over another program's file: a tick reaches
      it only after its check found its own mark or after a read afresh
      that refuses a foreign one. The cleanup of another store's backup
      deletes it only if wr's (splitOtherStoresFiles now takes the read
      files); the development wipe deletes it only if wr's, after
      refuseNotStoreBackup judged the location. backup-mark.tmp is a
      store's leftover in a backup only (deleted at a read afresh, a
      writing name, deleted by wipes), as VERSION.tmp. A restore leaves
      both out, and names a backup-mark that is not wr's in its warning
      (foreignMark). Spec E4 amendment and DEVELOPERS.md corrected.
    - Tests: TestLogStoreBackupMarkJudgedByContent: the reviewer's three
      cases, each with the user's notes and with a mark-shaped content
      (errNotABackup naming backup-mark, nothing changed;
      errNotStoreOrFile, nothing changed; the wipe deleting nothing);
      a backup location holding only backup-mark.tmp is a new backup; a
      dev wipe deletes a backup's mark and keeps a mark-shaped one in the
      store directory, naming it; a user's backup-mark in this store's
      backup fails ticks with errBackupForeignFile, changing nothing, is
      named by a restore, and once moved the next tick ships; a leftover
      backup-mark.tmp is deleted with no warning. The "only the mark
      replaced" case now uses a mark-shaped value. The other-store
      crash-at-each-op test now asserts the backup restores this store's
      jobs when the crash came after VERSION.
    - Mutants (scratch copy, 9; 8 killed): shape check dropped;
      backup-mark owning alone (judge short-circuit dropped; back in
      isStoreOnlyName); store-dir exclusion dropped; tick refusal of a
      foreign mark dropped; mark tmp not a tick tmp; restore not naming a
      foreign mark; mark tmp not a writing name. Survivor: the cleanup of
      another store's backup deleting any backup-mark; equivalent, as
      checkBackupFiles refuses a foreign one earlier in the same read,
      so the content check there is a second guard.
    - Gates: go vet with the five tag sets clean; `make lint` 3 times, each
      with a fresh cache, clean (go.sum unchanged) after a funlen fix
      (withForeignMark) and a gocyclo fix (backupNameDecides); farmgate
      runs/p11a5fix2 test PASS (1427), race PASS (1427), speed PASS.
  - Review round 2: FAIL on three defects, verified by the orchestrator.
    Red tests TestP11A5Rev2UserTmpAlone, TestP11A5Rev2WipeCrashLeavesMark
    and TestP11A5Rev2RestoreUnreadableMark, each failing on the round 1
    tree: a user's own backup-mark.tmp alone in dbBkFile was deleted by a
    tick and a dev wipe (HEAD: errNotABackup, untouched); a dev wipe cut
    short before deleting backup-mark (removed in listing order, after
    IDENTITY and VERSION) left a location every later wipe and tick
    refused; a restore failed with EACCES on an unreadable backup-mark it
    never copies (HEAD restored, warning).
    - D1 fix: backup-mark.tmp is no longer a "writing" name in
      judgeStoreName, so alone it is foreign. A put of the mark comes
      only after IDENTITY and VERSION, so one a crash leaves is always
      beside files that make the location a store's. It is a store's
      leftover only in a directory backup (new backupTarget method
      putsThroughTmp, true for dirTarget, false for s3Target, used by
      incBackup.isMarkTmp in noteEntries and splitOtherStoresFiles), and
      only once the location is judged a store's backup; the S3 special
      case in isStoreWrittenObject is dropped. On S3 a tick and the dev
      wipe keep a backup-mark.tmp object, naming it in their warnings.
    - D2 fix: marksFirst puts backup-mark and backup-mark.tmp first in
      the dev wipe's removals (removeJudged, removeStoreObjects). The
      cleanup of another store's backup keeps IDENTITY to the end, so
      has no such window. New test seam wipeRemoveHook (store_wipe.go)
      stops a directory wipe at a chosen removal, as a crash would.
    - D3 fix: withForeignMark names a backup-mark it cannot read in the
      restore's warning and carries on. backupStoreFiles reads the mark
      only for a tick (new withMark argument): the S3 backupContent
      judgement never used it.
    - Tests (folded into TestLogStoreBackupMarkJudgedByContent; the
      reviewer's VERSION.tmp comparison cases, HEAD behaviour, left
      out): a user's backup-mark.tmp alone in dbBkFile refused by ticks
      (errNotABackup naming it, nothing changed) and kept by a dev wipe
      (replaces the round 1 "is a new backup" case); a dev wipe of a
      directory backup stopped at each of its removals in turn, then
      wiped again, after which a tick makes a backup there; the same on
      a fake S3 backup, failing each delete in turn; a restore of a
      backup whose mark cannot be read restores every job and names the
      mark; on S3, a tick reading the backup afresh and a dev wipe each
      keep a backup-mark.tmp object and name it.
    - Mutants (scratch copy, 7, all killed): writing term restored; dir
      wipe and S3 wipe deleting marks in listing order; restore read
      error fatal; S3 wipe deleting backup-mark.tmp; S3 tick deleting it;
      directory tick keeping it.
    - Gates: go vet with the five tag sets clean; `make lint` 3 times, each
      with a fresh cache, clean (go.sum unchanged) after a gocognit fix in
      backupStoreFiles and two whitespace fixes; farmgate runs/p11a5fix3
      test PASS (1427), race PASS (1427), speed PASS.
- [x] A backup tick creates the backup location's missing parent directories
  (PR review pass 11 area A5 finding 2): dirTarget.makeDir
  (store_backup.go ~814) uses os.MkdirAll, so a typo in managerdbbkfile or an
  unmounted mount point silently gets a backup on the wrong disk; develop's
  backup failed with an error when the parent was missing, and the spec's
  dbFile rule deliberately creates no parent.
  - Source: pass 11 A5 reviewer, red TestP11A5BackupParentsCreated.
  - Red command: `go test -tags netgo --count 1 ./jobqueue -run
    TestLogStoreIncrementalBackupFreshLocation` on HEAD with the new
    "parent directory does not exist" case: FAIL, the tick returned nil
    (it made `<tmp>/no-such-mount/sub/db_bk` and shipped there).
  - Approach: dirTarget.makeDir uses os.Mkdir of the backup directory
    only, then syncs the parent, as createStoreDir; ENOENT is wrapped as
    "backup location <dbBkFile> cannot be made, as its parent directory
    does not exist". A periodic tick's failure is logged at error at most
    once a minute and retried next tick, as develop's failed backup was
    logged and retried. S3 targets have no directories; cloud deploy
    configures an S3 prefix or the default `db_bk` in the manager
    directory, which cmd/root.go makes, so nothing relied on MkdirAll.
    No CHANGELOG entry: released wr also needed the parent to exist.
  - Test: TestLogStoreIncrementalBackupFreshLocation's missing-parent
    case (2 ticks fail with ENOENT naming dbBkFile; no-such-mount is not
    made).
  - Mutants (scratch copy, 16 across both items, 15 killed): mark check
    skipped (1); mark always matching (2); put keeping the mark (3); no
    noted mark shipping on (5a) or falling through to the read (5b);
    never marking (6); mark not noted (7); forgetContents keeping it
    (8); read error always failing (9) or always reading afresh (10);
    MkdirAll (11); restore copying the mark (12); mark not a store name
    (13); mark before VERSION (14); mark read short (15). Survivor (4):
    remove keeping the mark. Every tick path that deletes from the
    backup before a put is in a read afresh (wipe, start again, .tmp
    cleanup), which forgets the mark anyway; kept as a defensive rule.
  - Gates (both items): go vet with the five tag sets clean; `make lint`
    3 times, each with a fresh cache, clean (go.sum unchanged) after a
    nestif and a wsl fix; farmgate runs/p11a5fix test PASS (1426), race
    PASS (1426), speed PASS.

- [x] Backup-mark follow-ups from the A5 round-3 review (non-blocking notes):
  an S3 restore leaves out a user's backup-mark.tmp object without naming it
  (store_restore.go ~601 skips it silently for every target, while a tick and
  a dev wipe on S3 name it); a tick that keeps failing after changing the
  backup reads it afresh every tick and re-logs backupForeignTmpKeptLogMsg
  each tick without a rate limit; several changed doc comments are wrapped
  raggedly or run past 80 columns (splitOtherStoresFiles ~528, noteEntries,
  readBackupAfresh, prepareBackupOnce, checkBackupFiles, copyStoreBackup,
  partitionBackupFiles).
  - Source: pass 11 A5 fix review round 3 (PASS with notes),
    TestP11A5Rev3S3RestoreMarkTmp.
  - Red: the two new TestLogStoreBackupMarkJudgedByContent cases on HEAD
    (84c59ad6) with the new test file: the S3 restore's warning named
    nothing (length 0, want 1); ticks failing after changing the backup
    logged backupForeignTmpKeptLogMsg 3 times (want 2: once, then once for
    a changed set).
  - Fix: partitionBackupFiles takes markTmpOurs, copyStoreBackup passing
    backup.putsThroughTmp(): a backup-mark.tmp is left out silently only
    where the backup's put writes through it (a directory), else named
    as a file no store writes, as a tick and a dev wipe on S3 name it.
    warnForeignKept warns only when the foreign .tmp files and
    subdirectories differ from those it last named (incBackup
    .foreignWarned, under tickMu), as warnSegmentsKept does; chosen over
    a per-minute limit as it is simpler and still names every new set.
    Rewrapped the doc comments of splitOtherStoresFiles, noteEntries,
    readBackupAfresh, prepareBackupOnce, checkBackupFiles,
    copyStoreBackup and partitionBackupFiles to 80 columns.
  - Tests: an S3 restore of a backup holding a backup-mark.tmp object
    leaves it out, naming it; a directory restore leaves a backup-mark.tmp
    out without naming it; 4 ticks failing at the mark put after changing
    the backup, a second .tmp planted before the third, warn twice.
  - Mutants (scratch copy, 5, all killed): restore always silent on
    backup-mark.tmp; always naming it; no dedupe; last warned never
    noted; subdirectories left out of the comparison.
  - Gates: go vet with the five tag sets clean; `make lint` 3 times, each
    with a fresh cache, clean (go.sum unchanged); farmgate runs/p11a5fix4
    test PASS (1427), race PASS (1427).

- [x] An empty or foreign directory at dbFile makes the open delete
  dbFile.corrupt, which can be the store's only copy (PR review pass 11 area
  A6 finding 1): undoRestoreLeftovers (store_restore.go ~102-118) treats any
  directory at dbFile as the restored store a restore's rename leaves and
  removes .corrupt before anything judges the directory's content.
  - Source: pass 11 A6 reviewer, red TestP11A6EmptyDirBesideCorrupt (open
    returns nil, .corrupt gone, empty queue) and
    TestP11A6ForeignDirBesideCorrupt (open refuses the dir yet .corrupt is
    already gone).
  - Red command: `go test -tags netgo --count 1 ./jobqueue -run
    TestStoreOpenCorruptBesideDirectory` on HEAD (efb2b7b7) with the new
    test file jobqueue/store_open_dirs_test.go: FAIL. An empty directory
    and one holding only VERSION.tmp beside .corrupt: the open returned nil
    (line 56, no error to wrap); one holding notes.txt: errNotStoreOrFile,
    not errCorruptBesideDBFile, and .corrupt gone; a store directory whose
    IDENTITY cannot be read: `open .../queue.db.corrupt: no such file or
    directory` (line 264, .corrupt removed); a compaction of the empty
    directory: "not a store directory: .../queue.db has no VERSION", the
    .corrupt already removed.
  - Fix: undoRestoreLeftovers sends a directory at dbFile to new
    refuseCorruptBesideNotStore, which, with a .corrupt there, removes it
    only if storeDirContentAt judges the directory a store's (a restore's
    restored store always holds VERSION); a fresh (empty, or only files a
    store was writing) or foreign directory is errCorruptBesideDBFile
    naming both, and a read error is returned (ErrDBUnreadable via
    unreadableOr), each removing nothing, .restoring included. Every
    restore crash point still completes: before the set-aside dbFile is
    the original, after it there is no dbFile (put back), after the
    rename the restored store is there. .sync is untouched beside a
    directory, as before. A compaction gets the same rule. Spec E2
    amendment 2026-12-08 and acceptance test 18.
  - Tests: TestStoreOpenCorruptBesideDirectory (store_open_dirs_test.go):
    empty, VERSION.tmp-only and notes.txt directories beside .corrupt
    refused, all three kept; unreadable IDENTITY gives ErrDBUnreadable,
    .corrupt kept; compaction refused. The existing restore crash-point
    tests (TestStoreOpenRestore) still pass.
- [x] A dbFile configured with a trailing slash puts the lock inside the
  store, so two managers can open one store (PR review pass 11 area A6
  finding 2): takeStoreLock (store_open.go ~534) builds dbFile+".lock"
  without cleaning, and an absolute managerdbfile is passed through
  unchanged; queue.db/ locks queue.db/.lock while queue.db locks
  queue.db.lock; .corrupt and .restoring also land inside the store, and a
  later restore refuses the store for holding .lock.
  - Source: pass 11 A6 reviewer, red TestP11A6TwoManagersSlash and
    TestP11A6TrailingSlash.
  - Red command: `go test -tags netgo --count 1 ./jobqueue -run
    TestStoreDBFileTrailingSlash` on HEAD with the new test file: FAIL.
    With a store held open, a compaction and an export at `queue.db/`
    returned nil (lines 150, 157) and the slashed open made
    `queue.db/.lock` (the lock was taken, so no ErrDBLocked); with no db
    file, the slashed open made `queue.db/.lock` (line 173: queue.db.lock
    absent); ResolveDBFile gave `.../queue.db/` (line 194); a slashed
    backup directory was named `.../backup.dir/` (line 206).
  - Fix: cleanStorePath (store.go) is filepath.Clean, leaving "" and S3
    locations alone. Applied at every entry point: openStore and
    openStoreUnwrapped (storeConfig.cleaned, dbFile and dbBkFile), Serve
    (DBFile, DBFileBackup, so the startup sidecar lands beside the store),
    CompactDBFileStats, openStoppedStore (ExportStore, ReadStore),
    PutBackSetAsideDB and ResolveDBFile (the cmd/cloud.go paths). The
    config (internal/config.go convRelativeToAbsPath) now cleans an
    absolute path too, as its join already cleaned a relative one, so all
    cmd paths (cmd/manager.go, cmd/cloud.go, the .upgrade sidecar reads)
    get it. Errors and messages name the cleaned path: that is dbFile as
    the config gives it, and the default (relative) managerdbfile was
    always cleaned. Spec Location amendment 2026-12-08, E2 test 19;
    CHANGELOG lock bullet gains one sentence (develop failed on `db/`).
  - Tests: TestStoreDBFileTrailingSlash (open, compaction, export, read
    ErrDBLocked against a holder; lock beside; PutBackSetAsideDB;
    ResolveDBFile; slashed backup named clean);
    TestServeSlashedDBFileKeepsSidecarBeside (server_startup_test.go);
    TestConfig's new absolute-path case (internal/config_test.go).
- [x] An empty directory at dbFile ignores the backup and silently starts an
  empty store (PR review pass 11 area A6 finding 3): createStoreDir makes a
  new store in it with no message, while an absent dbFile or an empty
  regular file is restored from the backup and announced; develop failed
  here. Decision (coordinator, consistent with the 2026-12-07 empty-file
  amendment): open an empty store directory as an absent dbFile - restore
  from the backup if there is one, else create the store with the "created
  new empty db file" message.
  - Source: pass 11 A6 reviewer, red TestP11A6EmptyDirIgnoresBackup (msg "",
    0 live jobs, backup holds 2).
  - Red command: `go test -tags netgo --count 1 ./jobqueue -run
    TestStoreOpenEmptyDirectory` on HEAD with the new test file: FAIL.
    An empty directory and one holding only VERSION.tmp, IDENTITY.tmp and
    a backup stage, with a backup: snapshot live/complete nil, want the
    backup's 2 live and 2 complete (store_open_test.go line 3463); with no
    backup: msg "", want "created new empty db file .../queue.db" (line
    256); the crash test and the errDBFileChanged hook test failed too
    (lines 270, 295).
  - Fix: openDBFileForm asks isFreshStoreDir (no VERSION, names checked
    by refuseStoreNamesTaken, storeDirContentAt fresh; a VERSION lstat
    error is left to the normal open, so its errors are unchanged). A
    fresh directory goes to openFreshStoreDir: no backup, the store is made
    in the kept directory (a mount point works) with "created new empty db
    file"; with a backup, removeFreshStoreDir calls the
    restoreAtEmptyDBFile hook, removes the regular store-.tmp leftovers and
    the backup stage, rmdirs the directory (anything else written there
    makes it fail as errDBFileChanged, kept), fsyncs the parent, then
    restoreMissingLogStore ("recreated missing db file"). "Empty" =
    storeDirFresh, the existing rule for a new store. The
    TestStoreOpenDirectoryWithoutVersion cases for directories holding
    only a store's .tmp now expect the "created new empty db file"
    message. Spec E2 amendment 2026-12-08 and acceptance test 20.
  - Tests: TestStoreOpenEmptyDirectory (restore from an empty and a
    leftovers-only directory; no backup keeps the same directory and its
    mode; crash after recovery; hook-written notes.txt kept with
    errDBFileChanged; foreign directory still refused).
  - Mutants (scratch copy, 18, all killed after strengthening one test):
    no content check beside a directory; fresh judged a store's; read
    error taken as a store's; never fresh; no-backup path removing the
    directory (survived at first: the inode was reused, so the test now
    also checks the kept directory's mode); removing everything; removing
    no leftovers; ENOTEMPTY not errDBFileChanged; no hook; openStore,
    dbBkFile, compaction, export/read, PutBackSetAsideDB, ResolveDBFile,
    Serve and config each not cleaned; "" cleaned to ".".
  - Gates (all three items): go vet with the five tag sets clean; `make
    lint` 3 times, each with a fresh cache, clean (go.sum unchanged) after
    gocyclo splits (putBackOrRefuse, removeFreshEntries, removeFreshDir)
    and goconst/format fixes in the new test file; farmgate
    runs/p11a6fix test PASS (1431), race PASS (1431), speed PASS.
  - Reviewed (all three items): PASS by a fresh reviewer; red tests pass,
    vet (5 tag sets) and lint 3x clean, farmgate runs/p11a6rev test PASS
    (1431), race PASS (1431). Two non-blocking notes logged below.
- [x] A `.sync` beside an empty directory at dbFile is ignored: an absent or
  empty-file dbFile gets the `.sync` (the cloud's newest database) put back,
  but an empty directory restores the older dbBkFile and leaves the `.sync`
  behind, never used again by later starts (store_restore.go putBackOrRefuse,
  the IsDir branch). Probe: empty dir + .sync + backup gave "recreated missing
  db file ... from backup file ..." with .sync still there; absent dbFile +
  .sync + backup restored from the .sync.
  - Red command: `go test -tags netgo --count 1 ./jobqueue -run
    TestStoreOpenEmptyDirectorySynced` on 0bad71bc with the new test:
    FAIL. Empty and leftovers-only directories with a .sync and the backup
    directory: msg "recreated missing db file .../queue.db from backup
    file .../backup.dir", want "restored db directory ... from
    self-contained backup file" (line 346); with no backup: snapshot
    empty (store_open_test.go line 3463), the .sync ignored; a named pipe
    at .sync: no error (line 409); PutBackSetAsideDB left the .sync
    (line 421).
  - Fix: putBackOrRefuse calls putBackSynced for a directory too, after
    refuseCorruptBesideNotStore; putBackSynced, on a manager start, tries
    new putBackOverNoStore: putBackOverEmpty, else new putBackOverFresh,
    which, with a .sync there and a fresh directory (isFreshStoreDir),
    refuses a .sync that is not a regular file (errLeftoverNotWrs), then
    removeFreshStoreDir (hook, wr leftovers, rmdir: ENOTEMPTY is
    errDBFileChanged, keeping both) and putBack renames the .sync to
    dbFile, logging the usual warning; step 5 restores it.
    PutBackSetAsideDB gets the same (it goes through putBackSynced with
    overEmpty); compaction (overEmpty false) leaves both. Spec E2
    2026-12-08 amendment rewritten, acceptance test 21.
- [x] An undeletable fresh directory at dbFile fails the start with a bare
  "remove <dbFile>: permission denied" (or EBUSY for a mount point), with no
  hint that wr wanted to replace the empty directory with the backup
  (store_open.go removeFreshDir returns the os.Remove error unwrapped).
  - Red command: same run: the two read-only-parent cases (with and
    without the .sync) failed at line 454 with the bare
    "remove .../queue.db: permission denied" (via the backup path, as the
    .sync was ignored).
  - Fix: removeFreshStoreDir and removeFreshDir take what replaces the
    directory (freshReplacedByBackup, freshReplacedBySynced); an rmdir
    failure other than ENOTEMPTY/EEXIST is a dbUnreadableError: "could
    not open the database <dbFile> (remove <dbFile>: permission denied);
    it holds no store, and wr was replacing it with <the .sync file
    beside it | a store restored from backup>, but could not remove it",
    to which a start adds its advice. It is ErrDBUnreadable rather than a
    plain wrap so that both paths read alike: the .sync path runs in step
    2, whose errors pass through unreadableOr, which would otherwise
    re-wrap EACCES as "has been left untouched". errors.Is still finds the
    errno.
  - Tests (both items): TestStoreOpenEmptyDirectorySynced
    (store_open_dirs_test.go): empty and leftovers-only directories with a
    .sync and a backup, and an empty one with no backup, restore the .sync
    and log the warning; hook-written notes.txt is kept with the .sync
    (errDBFileChanged); a named pipe .sync is refused, both left;
    PutBackSetAsideDB puts the .sync back; a compaction leaves both; a
    read-only parent, with and without the .sync, gives the wrapped
    ErrDBUnreadable naming dbFile and what wr was replacing it with.
  - Mutants (scratch copy, 10, all killed): no put-back beside a
    directory; putBackOverFresh never called; fresh not checked; pipe
    .sync not refused; RemoveAll in place of the fresh removal; no
    warning; compaction putting back; bare remove error; wrong replacement
    named; no .sync existence check (removes the directory with no .sync).
    The four touched by the gocyclo split (syncedBesideFresh) were re-run
    on the final code and killed.
  - Gates (both items): go vet with the five tag sets clean; `make lint`
    3 times, each with a fresh cache, clean (go.sum unchanged) after a
    gocyclo split (syncedBesideFresh) and two goconst test constants;
    farmgate runs/p11a6fix2 test PASS (1432), race PASS (1432), speed
    FAIL: head's report-storm scenario exited 1 after 5.3s, before its
    first REPORTSTORM line, so in TestReliable4ReportStorm's setup
    (serve, add or group wait); wrdev.sh's grep dropped the reason and the
    run's /tmp dir was gone. Not attributed to a flake: the same
    scenario on the same tree passed locally (20000/20000, 6.2s), and a
    rerun of the speed gate alone on the same tree, runs/p11a6fix2-speed2,
    PASS (report-storm head 3361 jobs/s vs base 3145). Nothing in this
    change runs in that test's setup unless its fresh db path is a
    directory holding no store with a .sync beside it.
  - Reviewed (both follow-ups): PASS by a fresh reviewer; vet (5 tag sets),
    lint 3x clean; farmgate runs/p11a6rev2 test PASS (1432), race PASS
    (1432), speed PASS. The one-off report-storm speed failure in
    runs/p11a6fix2 did not recur in a load-matched A/B (0/36 head, 0/36 base);
    the changed code is unreachable from that test's setup (fresh DBFile).
- [x] A failure removing one of wr's leftovers from a fresh directory at
  dbFile, after another was removed, says "it has been left untouched",
  which is false (store_open.go removeFreshEntries, reached via
  store_restore.go putBackOverFresh; errors pass through unreadableOr).
  Probe: VERSION.tmp plus a mode-0500 backup-stage.tmp/x.part.minio, with a
  .sync beside: the error said untouched but VERSION.tmp was gone.
  - Red command: `go test -tags netgo --count 1 ./jobqueue -run
    TestStoreRemoveFreshDirErrors` on 06e09005 with the new test: FAIL.
    With the .sync: "could not open the database .../queue.db (unlinkat
    .../queue.db/backup-stage.tmp/x.part.minio: permission denied); it has
    been left untouched, ..." (line 512); with only the backup: the bare
    "unlinkat ...: permission denied", not ErrDBUnreadable (line 507).
  - Fix: removeFreshEntries takes the replacement; a ReadDir failure,
    before anything is removed, stays unreadableOr's ("left untouched" is
    true there); a failed entry removal is a dbUnreadableError: "...; it
    holds no store, and wr was replacing it with <...>, but could not
    remove all wr had left in it; only files wr writes may have been
    removed from it". Spec E2 amendment extended, acceptance test 22.
- [x] On the cloud deploy path with a symlinked dbFile, the raw os.Remove /
  RemoveAll errors of the fresh-directory removal name the link's resolved
  target, not dbFile as configured.
  - Red command: same run: PutBackSetAsideDB on a link to a fresh
    directory gave "unlinkat .../elsewhere/queue.db/backup-stage.tmp/
    x.part.minio: permission denied" (line 541) and "... (remove
    .../elsewhere/queue.db: permission denied); ..." (line 553), naming
    the target.
  - Fix: removeFreshEntries and removeFreshDir pass every os error
    through namedUnder(err, dir, name) before wrapping it, so the paths in
    dir are named under dbFile as configured; errors.Is still sees the
    errno. putBack's rename errors were left as they were (a different
    seam, pre-existing).
  - Tests (items 1 and 2): TestStoreRemoveFreshDirErrors
    (store_open_dirs_test.go).
  - Mutants (scratch copy, 5, all killed): entry error back through
    unreadableOr; entry error bare; entry error not named under dbFile;
    rmdir error not named; wrong replacement passed to
    removeFreshEntries. The ReadDir branch's naming is not separately
    reachable (isFreshStoreDir has just listed the directory).
- [x] developers/wrdev.sh speed scenarios keep only lines matching
  REPORTSTORM|PASS|FAIL|panic|^ok, so a failed run's t.Fatalf reason is lost
  (runs/p11a6fix2 report-storm failed with a bare "--- FAIL (5.30s)"). Keep
  the full output of a failed run.
  - Red: in a scratch copy with a forced `t.Fatalf("serve failed: forced
    failure FORCED-REASON-1234")` after serve in TestReliable4ReportStorm,
    HEAD's wrdev.sh `report-storm 200 20 2000 30` printed only "--- FAIL:
    TestReliable4ReportStorm (0.11s)", "FAIL", "FAIL jobqueue 0.125s"
    (exit 1): the reason was lost.
  - Fix: new show_failed_go_test <rc> <out> in wrdev.sh prints, only when
    go test exited non-zero, where its full output is kept and its last
    WRDEV_FAIL_TAIL (default 60) lines prefixed "  | ". report-storm now
    tees go test's full output to $WRDEV_ROOT/report-storm.out (still
    streaming the same filtered lines live) and calls it; archive-rate,
    archive-ceiling (and so archive-capacity) and add-storm, which already
    kept $WRDEV_ROOT/<scenario>.out, call it too. make speed keeps each
    scenario's stdout as <tree>.<scenario>.<round>.out, which farmgate
    copies into speed-results, so the reason now survives there.
    speed.sh's report-storm secs parse takes the first `--- PASS|FAIL`
    match (head -1), as a failed run's tail repeats it; a passing run has
    one, so its parsing is unchanged.
  - Proof: the same forced-failure copy with the new wrdev.sh printed the
    tail including "reliable4_reportstorm_test.go:477: serve failed:
    forced failure FORCED-REASON-1234" (exit 1), and scenario_line gave no
    line for it (not measured, so FAILED as before). A real end-to-end
    report-storm 20000 500 2000 300 passed (exit 0), printing exactly the
    old lines, and scenario_line parsed it to "BenchmarkScenarioReportStorm
    1 3300.3 jobs/s 112.000 max-archive-ms 6.06 wall-sec".
  - Gates (all three items): go vet with the five tag sets clean; `make
    lint` 3 times, each with a fresh cache, clean (go.sum unchanged);
    farmgate runs/p11a6fix3 test PASS (1433), race PASS (1433), speed
    PASS (report-storm head 3350 jobs/s vs base 3145, through the changed
    wrdev.sh and speed.sh).
  - Accepted on the orchestrator's check (small prescribed round): red
    tests recorded, 5 mutants killed, vet (5 tag sets) and lint 3x clean,
    farmgate runs/p11a6fix3 test PASS (1433), race PASS (1433), speed PASS
    through the changed wrdev.sh/speed.sh; forced-failure probe shows the
    reason kept.

## Pass 11, area A7 (convert + glue), 2026-12-08

- [x] The darwin release build fails: jobqueue/wal/writer.go:867 calls
  `unix.Fdatasync`, which does not exist on darwin, and .goreleaser.yaml
  builds darwin/arm64. Red: `GOOS=darwin GOARCH=arm64 CGO_ENABLED=0 go build
  -tags netgo -o /dev/null .` gives "jobqueue/wal/writer.go:867:53:
  undefined: unix.Fdatasync" (origin/develop builds). `go vet` for darwin also
  fails on jobqueue/store_checkpoint_pace_test.go:137 (`unix.Fadvise`).
  - Red: on HEAD 9695823e, `GOOS=darwin GOARCH=arm64 CGO_ENABLED=0 go build
    -tags netgo -o /dev/null .` exits 1 with "jobqueue/wal/writer.go:867:53:
    undefined: unix.Fdatasync" (darwin/amd64 the same). `GOOS=darwin go vet
    -tags netgo ./...` exits 1 with that and with "developers/soak/fusestall/
    main.go:122:43: cannot use sst.Dev (variable of type int32) as uint64";
    with the wal fixed it then also gives "jobqueue/store_convert_test.go:
    1952:17: undefined: unix.Dup3" beside the `unix.Fadvise` one.
  - Approach: the repo's `_linux.go`/`_other.go` split, as
    store_backupsync_*.go. `(*Writer).fdatasync` moved out of writer.go into
    jobqueue/wal/datasync_linux.go, its body unchanged (linux runs the same
    code), and datasync_other.go, which syncs with f.Sync (fsync, the durable
    superset). The test helpers that use linux-only calls moved into
    jobqueue/testfs_linux_test.go (residencyUnobservable, with FADV_DONTNEED,
    and failWritesTo, with Dup3 over /proc/self/fd); testfs_other_test.go
    gives the "checked on linux only" reason and an ErrUnsupported error, so
    the tests using them still compile, and run in full on linux.
    fusestall (a linux FUSE soak tool, on develop since #666) is now
    `//go:build linux`. Guard: `make lint` (which CI's lint workflow runs)
    ends with `GOOS=darwin GOARCH=arm64 CGO_ENABLED=0 go vet -tags netgo
    ./...`: vet type-checks every package and its tests for the released
    darwin build that golangci-lint, linux-only, never sees; it costs ~9s and
    needs no new workflow or job. That command exits 1 on HEAD's tree with
    the output above, 0 after.
  - Green: darwin/arm64 and darwin/amd64 build and vet clean; linux/arm64
    build and vet clean; on linux TestLogStoreCheckpointPacesItsWrite,
    TestLogStoreIncrementalBackupDropsHistoryCopyFromCache (residency
    checked, not skipped), TestStoreConvert,
    TestStoreConvertLiveJobWriteError (ENOSPC via failWritesTo) and
    ./jobqueue/wal pass.
  - Not fixed (outside netgo): darwin vet with reliability_repro still fails
    on jobqueue/bigdb_copy_sync_test.go:76 (`unix.Syncfs`), repro-only
    big-DB tooling new on this branch.
- [x] Six comments still define persisted fields by the removed `encodeJob`
  (store_flat.go:33, store_flat.go:800, store_record.go:655,
  store_record_digest.go:42, store_flat_test.go:506, store_flat_test.go:781).
  - Approach: store_flat.go's header now defines a Job's persisted fields:
    its exported fields, the ones its Binc encoding holds, as bbolt's
    records and recordJobLocked's recordings do (what setPersistedFields and
    zeroPersistedFields iterate). The other sites say "persisted field(s)",
    and recordJob/storeDigest name recordJobLocked/recordJob as the encoder.
    Two more references the finding missed were reworded the same way:
    store_replay.go:642 (setPersistedFields) and the Convey title at
    store_flat_test.go:60. No "encodeJob" remains in Go code.
- [x] developers/wrdev.sh:1151-1156 (`add-storm-lsf` header) still describes
  the gate as validating the removed `newJobsWriter` competing with
  `archiveWriter`/`bestEffortWriter`.
  - Approach: the header now says the gate validates that every add the
    client was told succeeded survives a manager kill, whichever store the
    manager uses (it asks what the manager kept, not how it wrote it). The
    same stale "one bolt writer"/"the new writer"/"the fix" phrasing in that
    header, in add-storm-fixture's header (line 879) and in the usage text
    (line 5096) now says "the store's writes"/"the store's add path".
    `bash -n` clean.
- Gates (all three items, uncommitted): go vet with netgo; netgo,race;
  netgo,reliability; netgo,reliability_repro; and
  netgo,reliability_repro,reliability clean on linux; darwin/arm64 and
  darwin/amd64 build and netgo vet clean; linux/arm64 build and vet clean;
  `make lint` (with the new darwin vet step) 3 times, each with a fresh
  cache, 0 issues (go.sum unchanged); farmgate runs/p11a7fix test PASS (1433),
  race PASS (1433), speed PASS (no row worse beyond its limit).
  - Accepted on the orchestrator's check (A7 round): linux keeps the same
    fdatasync code (moved to datasync_linux.go); darwin arm64/amd64 build and
    vet clean; `make lint` now vets darwin/arm64 netgo; lint 3x clean; vet 5
    tag sets clean; farmgate runs/p11a7fix test, race and speed PASS. Darwin
    vet under reliability_repro (bigdb_copy_sync_test.go unix.Syncfs) is
    out of scope: repro-only linux big-DB tooling, never built for release.

## Pass 11, area A8 (server + client), 2026-12-08

- [x] A failed backup chunk request (eg. a client timeout) returns without
  cancelling the stream (jobqueue/client.go:1866-1868; only a failed
  w.Write calls c.cancelBackup), so the manager keeps the store's backup
  open, on the log store holding ckptMu, until backupStreamIdleTimeout
  (120s) ends it: checkpoints, E4 backup ticks and other backups wait
  meanwhile. Cancel (best effort) on a chunk request error too.
  - Red: `CGO_ENABLED=1 go test -tags netgo --count 1 ./jobqueue -run
    'TestBackupStreamLifecycle'` failed at backup_stream_test.go:318 with
    `Actual: 'jobqueue backupchunk(): too many backups are being fetched
    from the manager; try again once one has finished'`: after the chunk
    request failed the stream was still held.
  - Approach: new TestBackupStreamLifecycle case drives the real
    `Client.BackupDB` against a test manager through a socket wrapper
    (backupStreamChunkTimeoutSocket) that fails the reply to the first chunk
    request of a started backup with mangos.ErrRecvTimeout, then asserts the
    error is that timeout and that maxBackupStreams backups can start (none
    held; the idle timeout is 10 minutes, so no wait). fetchBackupChunks now
    calls cancelBackup on a chunk request error too and returns the
    request's own error (cancelBackup ignores its own). Spec E5 has a dated
    2026-12-08 amendment. Mutant (drop the new cancel, scratch copy): the
    test fails at line 318 as above.

## Pass 11, area A9 (cmd + tooling + docs), 2026-12-08

- [x] `wr cloud deploy` without S3 now writes the whole exported store to a
  temporary file beside dbFile (cmd/cloud.go uploadExportedStore, via
  createExportFile) before uploading it, so it needs free disk about the
  size of the local database there and write access to that directory;
  develop uploaded the bbolt file directly. Neither the deploy help
  (cmd/cloud.go:170-176) nor the CHANGELOG says so.
  - Red: none (docs only); the claim was checked in the code: only a
    production deploy without an S3 `managerdbbkfile`
    (bootstrapDBBackupLocation) uploads, and only a database directory is
    exported (uploadLocalDB; a bbolt file still goes up as is). The export
    is the store's backup tar, made by os.CreateTemp beside the resolved
    database path and removed (defer os.Remove) once uploaded; a killed
    deploy's leftovers are removed by the next (removeStaleExports).
  - Approach: one sentence added to the CHANGELOG's Changed database-format
    bullet and to the `wr cloud deploy` long help.
  - Accepted on the orchestrator's check (A8/A9 round): red test recorded,
    mutant (no cancel) killed, vet 5 tag sets and lint 3x clean, farmgate
    runs/p11a89fix test PASS (1433), race PASS (1433).

## Pass 12, area A1 (live log), 2026-12-08

- [x] An add is quadratic while a modify waits for its fold:
  reverseDepKeys (jobqueue/store_log.go ~2733) copies the whole
  s.state.unlooked map once per dep group a dependent scan visits, and a
  modify of N folded jobs puts N keys there until the folder folds it (or
  recovery rebuilds it from backlogs). Reviewer red (scratch test): add of
  2000 jobs with unique DepGroups took 21ms with unlooked empty, 2.2s with
  100k unlooked keys, holding its key claims throughout. viewHistory
  (store_history_read.go ~1181) also copies the whole map per query.
  - Red: `go test -tags netgo -count 1 ./jobqueue -run
    'TestLogStoreAddCostWithUnlooked'` on 60d17027 plus the test: FAIL,
    "Expected '440643016' to be less than '7499744'" (an add of 500 jobs
    each in its own dep group allocates 440MB with 20000 unlooked keys,
    against 3.75MB with none).
  - Approach: reverseDepKeys no longer copies unlooked. It notes a new
    count of changes to unlooked (logState.unlookedChanges, bumped by relook
    and by the new unlook, which applyModify and applyBacklogModify now
    call) before the history read, reads the postings, then, under s.mu,
    looks up only the keys found in unlooked if the count is unchanged, so
    unlooked is as it was before the read. If a modify or fold changed it
    meanwhile, it reads again with the old copy-first method
    (reverseDepKeysCopying), which is correct and rare. New test seam
    logReverseDepsReadHook after the read; TestLogStoreReverseDepsChangedDuringRead
    folds the modify during the read (key must stay out) and applies a
    modify making the key depend on the group during the read (key must
    be found, as before the fix). Benchmark (BenchmarkLogStoreAddWithUnlooked,
    2000 dep-grouped jobs, 6 runs): unlooked=0 ~21ms/23MB before and
    after; unlooked=100000 2.3-2.7s/7.0GB before, 21-27ms/24MB after.
    Mutants killed: per-group copy, count taken after the read, no count
    check, unlook not counting, relook not counting, old copy-after-read.
    viewHistory not changed: its fn reads keys over a whole query, so a
    count check after it cannot work without redoing the query. Measured
    with the real retrieveCompleteJobsByRepGroup: 3.7µs with no unlooked
    keys, 24ms and 56MB per query with 1M. That is one copy per query, not
    per dep group, the same order as the overlay copy viewHistory already
    makes (bounded by shrinkDropped), and only while a modify of ~1M jobs
    waits for its fold, so it is left as is. comparableLogState (tests)
    zeroes unlookedChanges, a count a replay starts afresh, as it does the
    drop counts.
- [x] close can fail a change queued just before it sets closed: a
  queueJobChange push landing after s.changes.wait() returns but before
  closeMu sets closed starts a drain that finds the store closed and fails
  the change (failQueuedChanges), though it was queued before closed was
  set; server queue callbacks (eg. releaseAbandonedItem) can fire during
  db close. Unproven (no hook between wait and Lock).
  - Red: `go test -tags netgo -count 1 ./jobqueue -run
    'TestLogStoreCloseAppendsChangeQueuedWhileClosing'` on 60d17027 plus
    the test and the new seam: FAIL, "Expected: "buried" Actual: "ready""
    after reopen (the change queued between wait and closeMu was dropped).
  - Approach: close now calls closeChanges with closeMu write-held, which
    takes appendMu, then, in one hold of the queue's mu, sets closed and
    takes the pending records, and appends them (appendChanges, shared
    with appendQueuedChanges) before w.Close makes them durable. Lock order
    closeMu, appendMu, queue mu matches the drain and write; no append path
    takes closeMu. A push after closed is set still goes to its drain,
    which fails it with errDBClosed (TestLogStoreChangeAfterClose). New test
    seam logCloseWaitedHook between wait and closeMu. Mutant (plain
    closed.Swap) killed; taking the records outside the queue lock before
    the swap survives, as that window needs a seam inside the lock hold.
    TestLogStoreRevivingJobChange's "made once close is waiting for the
    put-back ... is refused" case relied on the old behaviour: its reviving
    change could now be pushed before closed is set and be appended. It now
    holds that push (logRevivingPushHook) until the store is closed, so it
    still proves a change pushed after close refused writes is refused and
    logged.
  - Reviewed (both items): PASS by a fresh reviewer; every unlooked write
    counted (unlook/relook; shrinkDropped copies, newLogState at open);
    fallback bounded to one copying read; close lock order closeMu ->
    appendMu -> queue mu matches drain/writes. Tests -race -count=20 clean;
    vet 5 tag sets, lint 3x clean; farmgate runs/p12a1rev test PASS (1436),
    race PASS (1436), speed PASS. Reviewer mutants: 4 killed, 2 survived as
    equivalent (recovery-only backlog unlook; take-outside-lock window).

## Pass 12, area A4 (history + fold), 2026-12-08

- [x] A candidate decodeSelected skips at decode time is still counted, so
  `wr status` reports a phantom "Similar" complete job: decodeSelected
  (jobqueue/store_history_read.go ~661-666) adds to page.fetched only for a
  decoded job but never takes the skipped candidate out of page.counted, so
  Server.oldestCompleteJobsByRepGroup's undecoded = counted - fetched counts
  one complete job that does not exist (while the re-added job also shows
  as live). develop's decodeArchivedJobs undid the count
  (`page.counted[selected[i].group]--`). Reviewer red: logFrameReadHook
  re-adds the rerun job during selectOldest; counted=1 fetched=0, expected
  counted-fetched == 0.
  - Red: `go test -tags netgo -count 1 ./jobqueue -run
    'TestHistoryQueryRerunDuringQuery'` on ed687b65 plus the tests: FAIL
    twice, "Line 236: Expected: 0 Actual: 1" (new case: completion in the
    overlay, logFrameReadHook re-adds the job while selectOldest reads its
    frame, retrieveOldestCompleteJobsByRepGroup gives counted 1, fetched 0)
    and "Line 501: Expected: 0 Actual: 1" (the existing sealed-segment
    case, which re-adds between selectOldest and decodeSelected, now also
    asserts counted == fetched instead of only no jobs).
  - Approach: decodeSelected takes a candidate that yields no job out of
    page.counted, as develop's decodeArchivedJobs did. Mutant (decrement
    removed) fails both cases. Swept the other history queries: only the
    oldest page counts in one step and decodes in another. The status
    summary (addStatus), by-rep-group, recent (overlayRecent, segRecent)
    and by-keys reads decide and count or keep each key in one step; the
    byte pricing counts live keys on purpose; the live-job filter counts
    uncopied jobs as it skips them.
  - Accepted on the orchestrator's check (small prescribed fix restoring
    develop's guard): red recorded, mutant killed, vet 5 tag sets and lint
    3x clean, farmgate runs/p12a4fix test PASS (1436), race PASS (1436).
- [x] countUndecodedJobs drops a group's undecoded count when the group has
  no decoded member, so with limit 1, two complete jobs in a group, and the
  selected one re-added (live) before decode, the other complete job
  vanishes from `wr status` instead of showing as Similar. develop has the
  same `--` but could never reach it (a bolt View is a snapshot); here a
  concurrent re-add reaches it.
  - No change (orchestrator's decision): it needs a re-add racing one
    query's decode of the very job selected, and lasts for that one query;
    the next query shows the group's remaining complete job again. Showing
    it in the racing query would mean selecting and decoding a replacement,
    re-entering the race. History reads are not snapshots on the log store
    (spec, Folder and history), so one query racing a re-add may show
    either side of it; this is that, not a lasting difference from develop.

## Pass 12, area A5 (backup/compact/export), 2026-12-08

- [x] The development wipe rmdirs the emptied dbFile directory (and a
  backup directory, via dirTarget.removeAll) after deleting the store's
  files (store_wipe.go removeJudged: `return nil, os.Remove(dir)`), so a
  dbFile or backup directory that is a mount point (EBUSY) or has an
  unwritable parent fails every dev start with a bare "wipe development db
  <dbFile>: remove <dbFile>: permission denied" (or warns "Failed to remove
  database backup file" every wipe), though E2's 2026-12-08 amendment keeps
  a store directory at dbFile so a mount point works. Also
  storeDirFilesToRemove does not skip holdsNoData entries, so a lost+found
  in a backup dir is reported as kept every wipe. Reviewer red
  (TestP12A5DevWipeUnremovableDir, parent 0555): both starts fail.
  Decision: the wipe keeps the emptied directories (removing only what a
  store or backup writes); the next open makes a store in the empty dir,
  and a tick fills an empty backup dir; holdsNoData entries count for
  nothing in the wipe's listing.

  Red (2026-12-08, before the fix, `TestStoreDevWipeKeepsDirs` and the
  amended S3 marker case of `TestStoreDevWipe`):
  `go test -tags netgo -count 1 ./jobqueue -run 'TestStoreDevWipeKeepsDirs'`

  ```text
  Line 2264: Expected: nil
  Actual: 'wipe development db /tmp/TestStoreDevWipeKeepsDirs2431572270/001/queue.db:
    remove /tmp/TestStoreDevWipeKeepsDirs2431572270/001/queue.db: permission denied'
  Line 2341: Expected: nil
  Actual: 'wipe development db .../002/queue.db: remove .../002/queue.db: permission denied'
  Line 2352: Expected [... msg="Failed to remove database backup file"
    path=.../003/bkmount/queue.db.bak err="remove ...: permission denied" ...] to be empty
  Line 2351: Expected [... msg="development wipe left files no store writes"
    path=.../004/queue.db.bak files="[empty lost+found]" ...] to be empty
  --- FAIL: TestStoreDevWipeKeepsDirs (0.04s)
  ```

  `go test -tags netgo -count 1 ./jobqueue -run 'TestStoreDevWipe$'`

  ```text
  Line 1217: Expected: []string{"wr/db_bk.development/", "wr/db_bk.development/lost+found/"}
  Actual: []string(nil)
  --- FAIL: TestStoreDevWipe (1.00s)
  ```

  Fixed: removeJudged no longer rmdirs; storeDirFilesToRemove skips
  entries that countsForNothing (via new isWipedIn); the S3 wipe keeps
  folder markers and names none. Files: jobqueue/store_wipe.go,
  jobqueue/store_backup.go, jobqueue/store_wipe_test.go
  (TestStoreDevWipeKeepsDirs, S3 marker case),
  jobqueue/store_backup_identity_test.go, jobqueue/jobqueue_test.go,
  .docs/customdb/spec.md (E3 amendment 2026-12-08). Mutants (restore the
  rmdir, drop the skip, delete S3 markers) all killed. Gates: vet 5 tag
  sets, lint 3x, farmgate p12a5fix2 test and p12a5fix3 race PASS
  (p12a5fix2 race failed only on the deferred TestFuseMountReaping flake,
  delivery-queue row 23). Accepted on the orchestrator's check.

- [x] A store directory at dbFile that holds lost+found (as every ext4
  mount point does) is refused by the open as not a store's, and the
  development wipe keeps and names it, because countsForNothing with
  storeDir true covers only the backup stage, so the mount point at
  dbFile that E2's 2026-12-08 amendment means to support fails on ext4.
  Found by the A5 fix's implementor. Decision: in a store directory,
  lost+found counts for nothing, as in a backup directory, for the open's
  content check and the wipe alike; nothing else changes.

  Red (2026-12-08, before the fix, the new
  `TestStoreOpenDirectoryHoldingLostFound` and the new lost+found case of
  `TestStoreDevWipeKeepsDirs`):
  `go test -tags netgo -count 1 ./jobqueue -run 'TestStoreOpenDirectoryHoldingLostFound|TestStoreDevWipeKeepsDirs'`

  ```text
  Line 691: Expected: nil
  Actual: 'the db file cannot be opened as a store: .../001/queue.db is not a
    store directory: it holds lost+found/ and none of a store's files; it has
    been left untouched; ...'
  Line 619: Expected error("... .../002/queue.db is not a store directory: it
    holds lost+found/ and none of a store's files; ...") to wrap error("could
    not open the database") but it didn't.
  (likewise .../003)
  --- FAIL: TestStoreOpenDirectoryHoldingLostFound (0.14s)
  Line 2368: Expected: nil
  Actual: 'the db file cannot be opened as a store: .../005/queue.db is not a
    store directory: it holds lost+found/ and none of a store's files; ...'
  --- FAIL: TestStoreDevWipeKeepsDirs (0.08s)
  ```

  Fixed (not yet accepted): countsForNothing, with storeDir, now also
  counts a lost+found subdirectory (new isLostFound) for nothing, so the
  open's content check and the wipe both ignore it; holdsNoData reuses
  isLostFound. removeFreshDir no longer reports errDBFileChanged when only
  a lost+found keeps the rmdir from succeeding (ENOTEMPTY off a mount
  point); that is ErrDBUnreadable "could not remove it", as EBUSY at a
  mount point is. Files: jobqueue/store_content.go, jobqueue/store_open.go,
  jobqueue/store_wipe.go (doc), jobqueue/store_open_dirs_test.go
  (TestStoreOpenDirectoryHoldingLostFound), jobqueue/store_wipe_test.go
  (lost+found case of TestStoreDevWipeKeepsDirs),
  jobqueue/store_open_test.go (TestStoreOpenDirectoryWithoutVersion's
  lost+found case asserted the old refusal; now asserts the decided
  rule), .docs/customdb/spec.md (E2 and E3 amendments 2026-12-08).
  Mutants (revert the countsForNothing change; count any empty subdir of
  a store dir for nothing; keep lost+found in the wipe's listing; drop
  the holdsOnlyLostFound guard in removeFreshDir) all killed. Gates: vet
  5 tag sets, lint 3x, local TestStore|TestLogStore|TestBolt, farmgate
  p12a5lf2 test and race PASS (p12a5lf failed only on the pre-update
  TestStoreOpenDirectoryWithoutVersion case).

  Accepted on the orchestrator's check (gates green in farmgate
  runs/p12a5lf2, four mutants killed).

- [x] Restoring over a damaged store at dbFile that holds lost+found (an
  ext4 mount point) is refused by refuseRestoringOverForeign
  (store_restore.go) with errDamagedStoreHoldsForeign, advising the
  operator to move lost+found out, which cannot be done. Found by the
  lost+found fix's implementor. Decision: lost+found counts for nothing
  there too (countsForNothing in a store dir), so the restore goes on to
  replace dbFile and, at a mount point, fails as a fresh store dir does,
  with ErrDBUnreadable "could not remove it", lost+found untouched.
  Replacing a mount point by rename is not supported (decision, no change:
  the open and restore replace dbFile by rename, which a mount point
  cannot take; the refusal names dbFile and leaves everything intact).

  Red (2026-12-09, before the fix, the two new Conveys of
  `TestStoreOpenDirectoryHoldingLostFound`):
  `go test -tags netgo -count 1 ./jobqueue -run 'TestStoreOpenDirectoryHoldingLostFound'`

  ```text
  Line 703: Expected error("the damaged store holds a file no store
    writes, so it was not restored from backup: .../007/queue.db is a
    damaged store, but it holds lost+found, which no store writes; it has
    been left untouched, so move that file out of it and start wr again
    to restore it from backup (the damage: store is corrupt: ... has no
    VERSION)") to wrap error("could not open the database") but it didn't.
  (likewise .../008, the self-contained backup)
  Line 746: Expected '... .../010/queue.db is a damaged store, but it
    holds lost+found, which no store writes; ...' to contain substring
    ' is a damaged store, but it holds zzz.txt,' (but it didn't)!
  --- FAIL: TestStoreOpenDirectoryHoldingLostFound (0.24s)
  ```

  Fixed: refuseRestoringOverForeign uses countsForNothing; new
  refuseReplacingLostFound refuses up front with ErrDBUnreadable "could
  not remove it" (wrapping errStoreDirHoldsLostFound and the damage), so
  no restore is built and lost+found is never moved. Five mutants killed;
  farmgate runs/p12a5rs test and race PASS. Accepted on the
  orchestrator's check.

## Pass 12, area A6 (open/record/stats), 2026-12-09

- [x] The replay harness takes damage anywhere in a recording for its end:
  replayFile and recordedWriteSpans (store_replay.go) ignore the end
  offset wal.Scan returns, and Scan treats any damage (a CRC mismatch
  mid-file, not just a torn last frame) as the end of the log, so a
  recording damaged in its first frame replays as calls=0 mismatches=0
  err=nil, and the replay gates (which check only calls > 0, or nothing)
  pass a truncated replay. Reviewer red (TestP12A6ReplayDamagedMidRecording,
  one byte flipped in the first of three frames): calls=0, err=nil.
  Decision: a replay or write-span read that stops short of the file's end
  fails with an error naming the recording and the offset, unless what is
  left is a torn tail (fewer bytes than a frame header, or than the header
  plus the length it declares); the doc comment says so. Also add the
  missing coverage the reviewer named, as tests only: a recording whose
  write fails, or whose call is over wal.MaxFrameLen, stops recording and
  its close returns that error (failLocked); a recorded resolveDependencies
  asking for command variants (recordingDepGroups.liveCommandVariants)
  replays with 0 mismatches; recordedLimit/replayedLimit's time-based
  (recordedLimitFromName) and forget (-1) branches round-trip.

  Red (2026-12-09, before the fix, new `TestStoreReplayDamagedRecording`):
  `go test -tags netgo -count 1 ./jobqueue -run 'TestStoreReplayDamagedRecording'`

  ```text
  Line 1420:
  The first and last arguments to this assertion must both be error values
    (you provided: '<nil>' and '*errors.errorString').
  (three times: a byte flipped in the first, middle and last frame each
    replayed with err=nil)
  53 total assertions
  --- FAIL: TestStoreReplayDamagedRecording (0.06s)
  ```

  The torn-tail Conveys (last frame cut inside its payload, and inside its
  header) passed before the fix and still do.

  Fixed: new wal.TornTail judges what follows Scan's end; replayFile and
  recordedWriteSpans scan through a recording type that fails with
  errRecordingDamaged naming path and offset unless the rest is a torn
  tail. Tests: TestStoreReplayDamagedRecording, TestTornTail,
  TestStoreRecordWriteFailure, TestStoreRecordReplayCommandVariants,
  TestStoreRecordReplayLimitGroups. Mutants killed but replayFile's own
  end check, which is equivalent (the write-span pass reads the same bytes
  first and fails). Decision, no change: the over-MaxFrameLen call guard
  stays untested, as reaching it needs over 2GiB of memory and a seam
  would change production code for a one-line guard. Farmgate
  runs/p12a6fix test and race PASS. Accepted on the orchestrator's check.

## Pass 12, area A9 (cmd/tooling/docs), 2026-12-09

- [x] developers/soak/diskguard.sh logs db_mb and bk_mb with `stat -L -c %s`
  of $SOAK_RUN/db and db_bk, which are now directories, so every soak's
  disk.tsv logs db_mb=0 bk_mb=0 (the 1g.6 incidental fixed the same bug in
  prodsim's sampler and wrdev.sh's restarts.tsv but missed this). Reviewer
  red: a 5MiB file in each of run/db and run/db_bk logs db_mb=0 bk_mb=0.
  Decision: measure with `du -sbL`, as wrdev.sh's prodsim_db_mb does.
  - Red: a scratch run/db and run/db_bk, each a directory holding a 5MiB
    file, measured with diskguard.sh:13's expression
    (`$(( $(stat -L -c %s "$SOAK_RUN/db" 2>/dev/null || echo 0) >> 20 ))`,
    likewise db_bk) gave "db_mb=0 bk_mb=0"; a missing run dir also gave 0.
  - Approach: diskguard.sh gains size_mb, the form of wrdev.sh's
    prodsim_db_mb (`du -sbL "$1" 2>/dev/null | cut -f1`, 0 when empty,
    `>> 20`), used for both fields. Green: the same dirs give "db_mb=5
    bk_mb=5", a missing run dir "db_mb=0 bk_mb=0" with no error output, and
    a symbolic link to run/db 5. `bash -n` passes; shellcheck is not
    installed.
- [x] CHANGELOG.md and DEVELOPERS.md (on-disk table, managerdbbkfile
  paragraph) do not say that lost+found in a store directory at
  managerdbfile holds nothing, so managerdbfile can be a new mount point,
  nor that wr cannot replace a mount point there (restoring it from backup,
  or putting back a teardown's .sync, fails with "could not remove it",
  leaving it untouched). Decision: one CHANGELOG sentence beside the backup
  directory one, and a matching DEVELOPERS.md sentence or table row.
  - Red: none (docs only); checked against refuseReplacingLostFound
    (store_restore.go: a damaged store is left untouched) and
    removeFreshDir (store_open.go: a directory holding no store first loses
    the files a store was writing, then is left), so the docs say "leaves
    it in place", true of both, and spec E2 2026-12-08/09.
  - Approach: the CHANGELOG sentence; a DEVELOPERS.md `lost+found/` table
    row and a sentence after the backup-directory one.
- [x] DEVELOPERS.md's WR_STORE_REPLAY bullet does not say a replay now
  fails on a recording damaged before its end (a torn last frame still ends
  it cleanly). Decision: add half a sentence.
  - Red: none (docs only); checked against store_replay.go recording.scan
    and replayRecording's doc comments.
  - Approach: one sentence added to the WR_STORE_REPLAY bullet.

  All three: docs and diskguard.sh fixed as decided; lint 0 issues,
  farmgate runs/p12a9fix test PASS. Accepted on the orchestrator's check.

## Pass 13, area A2 (wal/recovery), 2026-12-09

- [x] wal.ParseNameNumber (jobqueue/wal/files.go) accepts 00000000, a
  number wr never writes (wal files, checkpoints and history segments are
  numbered from 1), so a planted 00000000.wal, .ckpt or .hist is taken for
  a store file: without a checkpoint the open fails "wal file 00000001 is
  missing", a .ckpt or .hist fails it as corrupt, and with a backup each
  restores over a healthy store (losing jobs since the backup) and deletes
  the planted file; with a checkpoint deleteRedundantAtOpen deletes a
  planted 00000000.wal; recovery deletes 00000000.{wal,ckpt,hist}.tmp.
  Reviewer red: TestP13A2ZeroNumberedName, TestP13A2ZeroWALDeletedWithCheckpoint,
  TestP13A2ZeroTmpDeleted (scratch). Decision: number 0 is not a store
  name anywhere ParseNameNumber decides (wal, ckpt, hist, their .tmp forms,
  backup parts and previousSegment, after checking each caller never
  writes 0), so such files are foreign, as the pass 10 A2 exact-name rule
  has it; spec step 3's "any other NNNNNNNN.hist.tmp" means a name wr
  writes, amended to say numbers start at 1.
  - Caller audit: every name parse (SegmentNumber, checkpointNumber,
    histSegmentNumber, isHistSegmentTmp, isStoreTmpName, parseBackupPart,
    previousSegment) goes through ParseNameNumber, and nothing writes
    number 0: recovery's next file is 1 (emptyLogEnd) or a listed file + 1,
    convertWalFrom is 1, history's first segment is 1, a checkpoint is
    numbered by its cut, backup parts by local wal files. 0 only means
    "none" in fields that are never names (walFrom of no checkpoint, a
    header's previous file, torn, checkpoint prev).
  - Red: `go test -tags netgo -count 1 ./jobqueue/wal -run
    'TestParseNameNumber|TestNewWriterAfterSegmentZero'` and `./jobqueue
    -run TestStoreNamesMatchedExactly` (0-numbered names added to
    nameExactTestFiles/nameExactTestTmps, a checkpointed-store Convey,
    a store-directory tick Convey): FAIL; ParseNameNumber("00000000")
    ok=true, file 1's header prevEnd 40 not 0; opens fail "store is
    corrupt: wal file 00000001 is missing, and no checkpoint holds the
    files before 00000000", "history segment 00000000: store is corrupt:
    it is too short to hold a trailer", "no checkpoint ... has a valid
    trailer"; planted files and .tmps deleted ("no such file or
    directory"); a backup holding only a 0-named file not refused as
    errNotABackup.
  - Approach: `return uint32(n), err == nil && n != 0`, doc saying wr
    numbers these files from 1; TestNewWriterAfterSegmentZero, which
    asserted a planted segment 0 was named as the previous segment, now
    asserts it is not; spec file table, recovery step 3 and an E2
    amendment dated 2026-12-09.

  Fixed: ParseNameNumber rejects 0; TestNewWriterAfterSegmentZero (1a.2)
  inverted, as it encoded the defect; 0-numbered names added to the
  exact-name tests, with checkpointed-open and backup-tick cases; spec
  amended. Mutants killed; farmgate runs/p13a2fix test and race PASS.
  Accepted on the orchestrator's check.

## Pass 13, area A5 (backup/compact/export), 2026-12-09

- [x] Since 5bca1be6 the dev wipe's storeDirFilesToRemove (store_wipe.go)
  skips, unnamed, an empty subdirectory of a backup whose name a store
  backup writes (eg 0000ffff.ckpt/), because countsForNothing ->
  holdsNoData counts any empty subdirectory for nothing, though
  dirHoldsNothing excludes isStoreNameTaken entries and the function's own
  comment says such a subdirectory is kept; every later tick then fails on
  it (errBackupNameTaken) with no wipe warning having named it. Reviewer
  red (TestP13A5WipeSilentOnEmptyStoreNamedDir, scratch): no
  devWipeKeptLogMsg, tick fails. Decision: an entry under a name a store
  backup writes never counts for nothing, in the wipe as in
  dirHoldsNothing (one shared rule), so the wipe keeps and names it.
  - Caller audit: holdsNoData is reached by countsForNothing's backup
    branch (dirContentAt of a backup, only through refuseNotStoreBackup,
    which only the dev wipe calls; storeDirFilesToRemove), by
    dirHoldsNothing (restore's backupHoldsNothing) and by dirTarget.list,
    whose readDir refuses every isStoreNameTaken entry first, so list,
    ticks and restore are unchanged; restore's refuseRestoringOverForeign
    and storeDirContentAt pass storeDir true, which never reaches
    holdsNoData. The rule goes in holdsNoData, so dirHoldsNothing drops
    its own isStoreNameTaken check.
  - Red: `go test -tags netgo -count 1 ./jobqueue -run
    TestStoreDevWipeKeepsDirs` (new Convey: seeded backup plus an empty
    0000ffff.ckpt/; and that dir alone): FAIL at store_wipe_test.go:2350,
    no `msg="development wipe left files no store writes" path=...bak
    files=[0000ffff.ckpt]`, and at :2369, no "Failed to remove database
    backup file" naming it (the wipe took the backup for a fresh one).
  - Approach: holdsNoData returns false for an isStoreNameTaken entry. A
    backup holding only such an empty directory is now refused by the
    wipe (errNotABackup, logged at warn, naming 0000ffff.ckpt/), as one
    holding the directory non-empty already was.

  Fixed: holdsNoData never counts an isStoreNameTaken entry, and
  dirHoldsNothing relies on it. A backup holding only such an empty dir is
  now refused by the wipe as not a backup (warned, kept), as a non-empty
  one already was; accepted as consistent. Mutants killed; farmgate
  runs/p13a5fix test and race PASS. Accepted on the orchestrator's check.

## Pass 13, area A6 (open/record/stats), 2026-12-09

- [x] The pass 12 replay fix (486d073c) still replays a recording damaged
  in an earlier frame's length field as a whole one: a flipped length bit
  that declares a valid length running past EOF makes wal.TornTail call
  it a torn tail, so recording.scan (store_replay.go) returns nil and the
  replay silently drops that frame and all after it. Reviewer red
  (TestP13A6FirstFrameLengthDamaged, scratch: log[2] ^= 0x01 in a
  three-call recording): calls=0 err=nil. Decision: recordingStore.close
  appends an end-marker frame; a recording holding the marker must scan
  exactly to it at the file's end, else errRecordingDamaged; only a
  recording without one (cut short by a crash, or recorded before this)
  may end in a torn tail, judged by TornTail as now. The marker is not a
  call: replay and recordedWriteSpans skip it, and the documented gate
  recording (no marker) still replays.
  - Red: `go test -tags netgo -count 1 ./jobqueue -run
    TestStoreReplayDamagedRecording` (the given now records three reads
    through a recordingStore and closes it; new Conveys: log[2] ^= 0x01,
    a whole call's frame and a single byte after the end, a cut inside the
    end, and the same recording rewritten without one): FAIL, 4 failures;
    store_record_test.go:667 (log[2] ^= 0x01) err nil, not
    errRecordingDamaged; :637 twice, three frames and no end marker
    (bytes after the end replayed as whole); :675 cut by one byte, 2
    calls replayed, not 3.

  Fixed: close appends recordingEndFrame (a Binc string payload, which no
  call's Binc map can equal) unless the recording failed; recording.scan
  holds a marked recording to its marker exactly and rejects a marker
  anywhere else; unmarked recordings keep the torn-tail rule. The gate
  recording (unmarked) scans whole: 400863 calls, file unchanged. Four
  mutants killed; farmgate runs/p13a6fix test and race PASS. Accepted on
  the orchestrator's check.

## Pass 13, area A9 (cmd/tooling/docs), 2026-12-09

- [x] DEVELOPERS.md's on-disk paragraph (~607) says only that NNNNNNNN is
  an 8-hex-digit file number, so its table's ".tmp ... an open deletes it"
  row reads as covering 00000000.ckpt.tmp or upper-case names, which an
  open keeps since the exact-name rule (pass 10 A2) and 78db2cb0.
  Decision: say NNNNNNNN is an 8-digit lower-case hex number from one
  counter starting at 00000001, and a file spelling its number otherwise,
  or numbered 00000000, is not the store's.
  Approach: DEVELOPERS.md's on-disk paragraph now says `NNNNNNNN` is an
  8-digit lower-case hex file number from one counter, starting at
  `00000001`, and that a file spelling its number otherwise (upper case, a
  sign, more or fewer digits) or numbered `00000000` is not the store's, an
  open keeping it as any other file wr did not write. The table rows need no
  change: the `.tmp` row covers a store file name plus `.tmp`, which
  `00000000.ckpt.tmp` or `0000000A.wal.tmp` no longer is, so they fall to
  "any other `*.tmp`" (kept, named in a warning), as the spec's amended file
  table (78db2cb0) and TestStoreNamesMatchedExactly's nameExactTestTmps case
  ("an open keeps them, warning that it did") say.
  Verification: re-read the paragraph and table against
  `git show 78db2cb0 -- .docs/customdb/spec.md` and
  jobqueue/store_name_exact_test.go; make lint and the farmgate test run
  below.
- [x] developers/soak/hook.sh's FUSE cache drop runs `dd iflag=nocache` on
  $FUSE_MNT/db, now the store directory, so it drops no page cache for the
  files in it (rc 0); its comment and developers/soak/README.md still call
  db a file. Decision: drop the cache per regular file under the
  directory (find -type f), and say directory in the comment and README.
  The 1g.3 soak uses its own exported tree (1g3run3/src-5404c706), so it
  is unaffected.
  Approach: hook.sh now runs `find "$viafuse" -type f -exec dd if={}
  iflag=nocache count=0 status=none \; 2>/dev/null || true`, so each regular
  file under the store directory (subdirectories included) has its page
  cache dropped; find's and dd's errors go to /dev/null and `|| true` keeps
  the hook going, as the old line's failures did. hook.sh's header and the
  cache-drop comment, and the README's hook.sh row, say directory.
  Verification: `bash -n developers/soak/hook.sh` passes. On a scratch
  directory holding VERSION, IDENTITY, 00000001.wal, 00000001.ckpt, sub/f
  and a mode-0 lost+found/ (and then also a mode-0 file), the new command
  exits 0 with no output, and visits the 5 readable files. fincore showed a
  synced, read 3.8MB file at 977 resident pages before the command and 0
  after; the old `dd if=<directory>` also exits 0. 1g3run3 not
  touched.

  Both: fixed as decided; lint 0 issues, farmgate runs/p13a9fix test
  PASS. Accepted on the orchestrator's check.

## Pass 14, area A1 (live log), 2026-12-09

- [x] Smell: logStore.writing (store_log.go) is counted on every write and
  change but read only by tests (flush/foldFlushed and the add, change,
  held and backlog tests), with counted/uncounted flags on error paths to
  keep it right. Decision, no change: an atomic add per write costs
  nothing measurable; the count is what lets tests wait for every write,
  queued change included, to finish without a sleep; moving it behind a
  seam would duplicate the write paths' error handling it rides on. Not a
  defect, so pass 14 A1 counts as clean.

## Pass 14, area A5 (backup/compact/export), 2026-12-09

- [x] The development wipe (store_wipe.go wipeDevStore -> removeOwned with
  SyncedDBSuffix) removes a directory at <dbFile>.sync whole, with its
  contents, though wr only ever writes a regular file there (cmd/cloud.go
  self-contained backup), the open refuses a directory there as not wr's
  (putBack dirOK=false, errLeftoverNotWrs), and the wipe already skips a
  directory named as a .bolt-pre-* sibling; develop's wipe never touched
  .sync. Reviewer red (TestP14A5WipeSyncDirectory, scratch):
  queue.db.sync/precious.txt deleted, wipeDevStore returned nil.
  Decision: each wiped suffix says whether a directory there is wr's
  (.converting, .restoring and .corrupt yes; .sync no); a directory at
  .sync is kept and named in the wipe's kept-files warning, as a
  .bolt-pre-* directory is, and the dev start goes on. Amend E3.
  - Red: `go test -tags netgo -count 1 ./jobqueue -run
    'TestStoreDevWipe$'` (new Convey, twice: a directory at
    queue.db.sync holding precious.txt, beside the seeded store and
    beside no db file, through openStoreWiping): FAIL, 2 failures;
    store_wipe_test.go:673 "expected .../006/queue.db.sync/precious.txt
    to exist: lstat ...: no such file or directory", and the same for
    007.
  Approach: wipeDevDBFile (split out of wipeDevStore for funlen) asks
  wipedLeftovers which leftovers to remove: a table of the four suffixes
  with dirOK (.converting, .restoring, .corrupt true, as
  refuseLeftoversNotWrs allows; .sync false, as putBack(..., false)
  allows). A directory at a !dirOK suffix is not passed to removeOwned,
  and is logged with devWipeKeptLogMsg, path being the directory holding
  it and files its base name. A regular file, link or anything else at
  .sync goes to removeOwned as before (refuseNotRemovable still refuses a
  named pipe). Wiping alone was not enough: the open then ran
  undoRestoreLeftovers, whose putBack/putBackOverFresh refused the kept
  .sync directory with errLeftoverNotWrs. openLogStoreAt now skips
  undoRestoreLeftovers when wipesDevStore(cfg), as restoresFrom already
  skips the restore: after a successful wipe nothing it puts back or
  removes is left but that directory. Other entry points:
  dirTarget.removeAll calls removeOwned with no suffixes (only the
  backup's .bolt-pre-* files, which already skip directories); cmd/ has
  no wipe path (cmd/cloud.go only writes .sync in a teardown). E3
  amended 2026-12-09.
  Verification: TestStoreDevWipe green. Mutants (scratch copies, run on
  `-run 'TestStore|TestLogStore|TestBolt'`, only TestStoreDevWipe
  failed in each): revert (test only) killed at :673 x2; .sync dirOK
  true killed at :673 x2; .restoring dirOK false killed by the existing
  "with the leftovers of a conversion and a restore" Convey at :609
  (.restoring still exists); undoRestoreLeftovers not skipped after a
  wipe killed at :1473 x2 (openStoreWiping err errLeftoverNotWrs).
  Gates: go vet (5 tag sets) clean; make lint x3 (fresh caches) 0
  issues; local `-run 'TestStore|TestLogStore|TestBolt'` ok 249.6s;
  farmgate runs/p14a5fix test PASS (1444 passed) and race PASS (1444
  passed).

  Fixed: wipedLeftovers gives each suffix a dirOK flag; a .sync directory
  is kept and named. openLogStoreAt skips undoRestoreLeftovers after a
  wipe (as restoresFrom already skips the restore), since the wipe leaves
  nothing for it but the kept .sync directory, which it would refuse.
  Four mutants killed; farmgate runs/p14a5fix test and race PASS.
  Accepted on the orchestrator's check.

- [x] The development wipe keeps a directory named as a .bolt-pre-*
  sibling (boltPreSiblings skips it) without naming it in its kept-files
  warning, though the CHANGELOG says the wipe names what it keeps and a
  .sync directory is now named. Found by the pass 14 A5 fix's
  implementor. Decision: name it in the same warning, as the .sync
  directory is.
  - Red: `go test -tags netgo -count 1 ./jobqueue -run
    'TestStoreDevWipe$'` (the existing "directories named as bbolt files
    a conversion keeps, beside the db and backup" Convey now captures warn
    logs; a new Convey plants directories at queue.db.sync and
    queue.db.bolt-pre-v0.38.0 beside dbFile; both through
    openStoreWiping): FAIL, 2 failures; store_wipe_test.go:646 "Expected
    collection to have length equal to [2], but its length was [0]", and
    :671 the one warning held `files=[queue.db.sync]`, not
    `files="[queue.db.sync queue.db.bolt-pre-v0.38.0]"`.
  Approach: boltPreSiblings returns the directories of a .bolt-pre-*
  name apart from the paths it removes; leftoverPaths and removeOwned
  pass them up as the paths kept beside path, and backupTarget.removeAll
  and wipeDevBackup return them too (s3Target none, S3 having no
  directories; its removeBoltPres already skips keys holding a "/").
  A new warnWipeKeptBeside logs devWipeKeptLogMsg once per directory
  holding the kept paths, path that directory and files their base
  names: wipeDevDBFile passes the kept .sync directory and the kept
  .bolt-pre-* directories together, so both are named in one warning;
  wipeDevStore passes those kept beside the backup after its in-backup
  warning. Nothing removed changes. E3 amended 2026-12-09.
  Verification: TestStoreDevWipe green. Mutants (scratch copies, run on
  `-run 'TestStore|TestLogStore|TestBolt'`, only TestStoreDevWipe failed
  in each): revert (tests only) killed at :646 and :671; directories
  removed instead of kept killed at :642 (precious.txt gone) and :671.
  Gates: go vet (5 tag sets) clean; make lint x3 (fresh caches) 0
  issues; local `-run 'TestStore|TestLogStore|TestBolt'` ok 270.0s;
  farmgate runs/p14a5bp test PASS (1444 passed) and race PASS (1444
  passed).

  Fixed: boltPreSiblings returns kept directories; removeOwned and
  backupTarget.removeAll pass them up; warnWipeKeptBeside names them per
  holding directory (with a kept .sync directory, in one warning). Mutants
  killed; farmgate runs/p14a5bp test and race PASS. Accepted on the
  orchestrator's check.

## Pass 14, area A6 (open/record/stats), 2026-12-09

- [x] openLogStoreInOrder's doc comment (store_open.go ~760) says the open
  always puts back or removes what an interrupted restore left beside
  dbFile, but since 290834be openLogStoreAt skips that after a development
  wipe. Decision: say "unless it made a development wipe (see
  openLogStoreAt)". Doc only.

  Approach: the comment now says it puts back or removes the restore's
  leftovers "unless a development wipe was made (see openLogStoreAt)";
  the wipe is openStoreUnwrapped's, so the passive form keeps the subject
  right. Checked against openLogStoreAt (skips undoRestoreLeftovers when
  wipesDevStore). No code change.

## Pass 14, area A9 (cmd/tooling/docs), 2026-12-09

- [x] DEVELOPERS.md (~629-633) lists the files beside the store directory
  as if complete but leaves out db.restoring, db.corrupt and db.sync.
  Decision: add one sentence: a restore leaves db.restoring (the store
  being built) and db.corrupt (a damaged store set aside), which an open
  puts back or removes; a teardown leaves db.sync, the file an open takes
  as dbFile when there is none; only a regular file at .sync is wr's (an
  open refuses a directory there, and the development wipe keeps and
  names it).

  Approach: one semicolon-joined sentence after the db.bolt-pre-<version>
  sentence, each claim checked against the code. db.restoring is removed
  and db.corrupt put back (no db) or removed (beside a store) by
  undoRestoreLeftovers. cmd/cloud.go syncLocalDB writes db.sync and
  renames it to db; putBack takes it as db when there is none, and a
  manager start (overEmpty) also over an empty file or a directory
  holding no store (putBackOverNoStore), which the text adds. "Refuses a
  directory" is narrowed to "refuses to put back anything else": putBack
  refuses any non-regular .sync with errLeftoverNotWrs only when it would
  put it back, and ignores one beside a store. wipedLeftovers keeps a
  directory at .sync and warnWipeKeptBeside names it.

  Both pass 14 doc items fixed as decided; lint 0 issues, farmgate
  runs/p14docs test PASS. Accepted on the orchestrator's check.

## Pass 15, area A3 (segments), 2026-12-09

- [x] Smell: histMinFoldLookupBytes (store_seal.go:72) is 18 but the
  smallest rglookup entry appendLookupsAndJobs writes is 19 bytes, so
  histCount's allocation guard is about 5% looser than its comment's "the
  fewest bytes" claims (also noted in pass 14 A3). Decision, no change:
  the guard stays safe (a lower bound below the true minimum only admits
  a slightly larger count, still bounded by the frame's length), nothing
  reads wrongly, and it is not a defect, so pass 15 A3 counts as clean.

## Pass 15, area A5 (backup/compact/export), 2026-12-09

- [x] dirTarget.list (store_backup.go ~756) silently drops a backup entry
  that is neither a directory nor a regular file (symlink, FIFO, socket)
  unless store-named, so checkBackupFiles never sees it: a backup
  directory holding only a symlink is refused by the dev wipe
  (refuseNotStoreBackup) but claimed by the first tick, against E4's
  "judges the location as the development wipe does"; and a restore
  (store_restore.go ~694-718) leaves such an entry out without naming it
  in its warning, against the CHANGELOG. Reviewer reds
  (TestP15A5TickSymlinkOnlyLocation, TestP15A5RestoreNamesSymlink,
  scratch). Decision: list returns such entries' names too (as "others",
  apart from files and dirs); the tick's content judgement and foreign
  warning and the restore's skipped warning count and name them, so the
  tick refuses a location the wipe refuses and the restore names what it
  leaves out. Nothing wr did not write is followed, read or removed.
  - Red (before the fix):
    `go test -tags netgo --count 1 ./jobqueue -run
    'TestLogStoreIncrementalBackup$|TestStoreOpenRestore'` failed:
    `store_backup_tick_test.go` Line 927 (a symbolic link beside a
    backup is named in no tick warning: `Expected collection to have
    length equal to [1], but its length was [0]`), Line 958 (a location
    holding only a symbolic link, refused by `refuseNotStoreBackup`, is
    claimed by the tick: `you provided: '<nil>'`), and
    `store_open_test.go` (restore warning `files=[readme.txt] dirs=[]`
    `to contain substring 'others=[notes]' (but it didn't)`).
- [x] The S3 dev wipe keeps every object under <key>.bolt-pre-<v>/
  (removeBoltPres skips keys with a "/" after the prefix) without naming
  them, though f72762a4 names a kept .bolt-pre-* directory locally, and
  E3's 2026-12-09 amendment and removeAll's doc wrongly say S3 keeps none
  beside the backup. Reviewer red (TestP15A5S3BoltPreDirNamed, scratch):
  no devWipeKeptLogMsg. Decision: removeBoltPres returns the top-level
  <key>.bolt-pre-<v>/ prefixes it keeps as keptBeside, so wipeDevStore
  names them as it does locally; fix the spec amendment and doc.
  - Red (before the fix):
    `go test -tags netgo --count 1 ./jobqueue -run 'TestStoreDevWipe$'`
    failed at `store_wipe_test.go` Line 1157 (`Expected collection to
    have length equal to [2], but its length was [1]`: only the
    `path=s3://wrtest@bucket/wr/db_bk files="[a/00000001.ckpt
    sub/precious.txt]"` warning) and Line 1188 (the kept
    `<key>.bolt-pre-v0.38.0/` prefix named in no warning).

  Both fixed: list returns backupNonFiles{dirs, others}; the tick's
  judgement and warnings and the restore's warning count and name others;
  S3 removeBoltPres returns kept <key>.bolt-pre-<v>/ prefixes, named by
  warnWipeKeptBeside; spec E3 corrected and E4 noted. The existing S3
  wipe Convey's warning count went 1 -> 2 as its fixture's kept prefix is
  now named. Five mutants killed; farmgate runs/p15a5fix test and race
  PASS. Accepted on the orchestrator's check.

## Pass 15, area A7 (convert+glue), 2026-12-09

- [x] store_log.go comments at ~1126, ~2501 and ~2892 name the deleted
  rerunRecords without saying it was the bbolt store's (only the doc at
  ~1072 does). Decision: say "the bbolt store's rerunRecords" at each.
  Comment only.
  - Approach: the three comments now say "the bbolt store's
    rerunRecords", the addGuardPutBacks doc rewrapped within 80 columns.

## Pass 15, area A9 (cmd/tooling/docs), 2026-12-09

- [x] wrdev.sh dep_granularity_run (~3441) copies the fixture with
  `cp -R`, which copies a symlink as a link (develop's plain cp followed
  it), so a WRDEV_DEPGRAN_DB symlink to a bbolt fixture leaves
  $PROD_RUN/db pointing at the user's fixture, and the prod manager
  converts the fixture in place, breaking the A/B its header describes.
  Reviewer red (TestP15A9DepGranCopyKeepsFixture, scratch). Decision: use
  `cp -RL`, as every other copy site in wrdev.sh does.
  - Verified (scratch): with a fixture file and a symlink to it, the old
    `cp -R link old_db` made old_db a symlink to the fixture; the new
    `cp -RL link new_db` made new_db a regular file, and appending to it
    left the fixture unchanged. `bash -n developers/wrdev.sh` passes.

  Both pass 15 small items fixed as decided; lint 0 issues, farmgate
  runs/p15small test PASS. Accepted on the orchestrator's check.

## Pass 16, area A1 (live log), 2026-12-09

- [x] Smell: logStore.addSpecAndState (store_log.go ~2159) is called only
  by tests; production calls addSpecAndStateLocked. Decision, no change:
  a five-line locking wrapper of a production function, not a serious
  smell under the review brief; moving it gains nothing. Pass 16 A1
  counts as clean.

## Pass 16, area A3 (segments), 2026-12-09

- [x] Smells: loadHistOpen (store_seal.go ~600) opens the .tmp only for
  reset to close and reopen it (also noted in pass 14 A3); and
  histSegmentWriter's lookup write (store_segment.go ~903-914) repeats
  addRecord's add-then-count body. Decision, no change: one extra
  open/close per store open, and a three-line repetition, neither a
  defect nor a serious smell under the brief. Pass 16 A3 counts as clean.

## Pass 16, area A5 (backup/compact/export), 2026-12-09

- [x] isStoreNameTaken (store_open.go ~911) does not cover backup-mark or
  backup-mark.tmp, which a tick writes in a directory backup, so an empty
  directory under either name counts for nothing (holdsNoData): the dev
  wipe keeps it unnamed, readDir does not refuse it, and every tick ships
  into the backup then fails at markBackup's put (errBackupNameTaken); a
  non-empty dir or symlink there likewise lets the tick change the backup
  before failing. The pass 13 0000ffff.ckpt/ defect again, for the mark's
  names. Reviewer red (TestP16A5WipeSilentOnEmptyMarkDir, scratch).
  Decision: in a backup, a non-regular entry named backup-mark or
  backup-mark.tmp is name-taken, in dirTarget.readDir and holdsNoData
  alike (backups only), so the wipe keeps and names it and the tick
  refuses it before changing anything.
  - Caller audit: isStoreNameTaken is called by refuseStoreNamesTaken
    (store directories only: unchanged, as a store directory never holds
    a mark), dirTarget.readDir and holdsNoData (backups only). holdsNoData
    is reached by countsForNothing's backup branch (dirContentAt(false),
    only through refuseNotStoreBackup, which only the dev wipe calls;
    storeDirFilesToRemove for a backup), dirHoldsNothing (restore's
    backupHoldsNothing) and dirTarget.list, whose readDir refuses first.
    readDir is list's only caller, so ticks and every restore read
    through it. Restore's markTmpOurs/withForeignMark see only list's
    regular entries, so they need no change. countsForNothing with
    storeDir true never reaches holdsNoData. S3 needs nothing: it has no
    non-regular entries, its list skips folder markers, and a key under
    backup-mark/ does not block the mark's put.
  - Red: `go test -tags netgo -count 1 ./jobqueue -run
    'TestStoreDevWipeKeepsDirs|TestLogStoreBackupNamesNotRegular'` on HEAD
    with only the new tests: FAIL. Names test, 4 kinds x 2 mark names:
    the tick shipped `00000003.wal.0000000000000000` into the backup
    before refusing (`dirTree` differs, :117), and each restore, with no
    or a damaged db file, returned nil, not errBackupNameTaken (:139,
    :216). Wipe test: empty backup-mark/ and backup-mark.tmp/ not named
    in devWipeKeptLogMsg (2), the backup holding only one taken for
    fresh, no "Failed to remove database backup file" (2), and the
    non-empty dir and symlink cases failed the tick with errNotABackup,
    not errBackupNameTaken (4).
  - Approach: isBackupNameTaken (store_backup.go) is isStoreNameTaken or
    a non-regular entry named as isBackupMarkName says (backup-mark,
    backup-mark.tmp); readDir and holdsNoData use it, so dirHoldsNothing,
    dirContentAt(false), storeDirFilesToRemove and list follow.
    marksFirst reuses isBackupMarkName. Spec note added in E2 after the
    pass 6 backup-names amendment.
    TestStoreOpenKeepsDirectoriesNamedAsStoreFiles now also plants
    backup-mark/ and backup-mark.tmp/ in the store directory and asserts
    neither is refused, pinning "backups only".
- [x] foreignWarned's doc (store_backup_tick.go ~865) predates 5fc99387:
  it omits the second "/" and the other entries warnForeignKept now
  stores. Decision: update the comment.

  Both fixed: isBackupNameTaken (store-named, or a non-regular
  backup-mark/backup-mark.tmp) used by readDir and holdsNoData, backups
  only; foreignWarned doc updated. Four mutants killed (M3, store dirs
  too, killed by a new store_open_test case). Farmgate runs/p16a5fix test
  and race PASS. Accepted on the orchestrator's check.

## Pass 16, area A7 (convert+glue), 2026-12-09

- [x] A bbolt file truncated below its meta's high-water mark passes the
  conversion's step 0 (validate reads only meta pages and the root), is
  set aside at step 3, then step 4 faults on an mmap page past EOF: a
  SIGBUS fatal error recover() cannot catch, so every start (resuming from
  .converting/SOURCE) dies the same way, dbFile stays empty and the
  backup is never restored, against spec E1 "Corrupt source" ("a corrupt
  bbolt file never loops on resume"). Reviewer red (TestP16A7BuildTruncated
  / TestP16A7ConvertTruncated, scratch): "fatal error: fault [signal
  SIGBUS ...] decodeStoredJob ... convertBoltDB", twice. Decision: step 0
  refuses as corrupt (errConvertSourceRead -> errStoreCorrupt, renamed
  back, backup restored) a source whose high-water mark (pgid x page
  size) exceeds its file size; and the goroutine reading the source runs
  with debug.SetPanicOnFault(true) (old value restored), with
  recoverSourcePanic and storeBuild.recoverPanic classing a fault panic
  (value with Addr() uintptr) as errConvertSourceRead, not
  errConvertPanicked, so any other mmap fault fails the same way.
  - Red: `go test -tags netgo -count 1 ./jobqueue -run
    'TestStoreConvertTruncatedBolt$|TestStoreConvertSourceFault'` on HEAD
    5e6f088b with only the new tests and the two new sentinels: FAIL.
    Each child of TestStoreConvertTruncatedBolt (truncated at dbFile,
    truncated at the pre name after a crash after step 3, truncated once
    step 4 has opened it) ended "exit status 2: fatal error: fault [signal
    SIGBUS: bus error code=0x2 addr=0x7f...ffb]" in decodeStoredJob <-
    convertComplete <- convertUnlooked <- storeBuild.read <-
    buildStoreFromBolt <- convertBoltDB, the reviewer's trace; with no
    small transactions in the fixture the faults were in
    readDBSchemaVersion (step 0) and sourceBucket (step 4).
    TestStoreConvertSourceFault: `Expected error("the database conversion
    panicked: a fake page fault") to wrap error("could not open the
    database")`.
  - Approach: openBoltSource (steps 0 and 4, and a bbolt backup's
    restore) refuses, via checkBoltLength, a file shorter than its meta's
    high-water mark (tx.Size()) as errConvertSourceRead wrapping
    errBoltTruncated: corrupt, renamed back and restored. boltSourceSchema
    and buildStoreFromBolt run with debug.SetPanicOnFault (old value
    restored; no goroutine reads the source). A fault panic (memoryFault,
    an error with Addr()) is classed by sourceFaultError in
    openBoltFile, checkBoltLength, boltSourceSchema, recoverSourcePanic
    and storeBuild.recoverPanic as errConvertSourceRead wrapping a
    *boltReadError of errBoltPageFault, so ErrDBUnreadable, left to
    resume: a read error, not damage, per E1's 2026-12-05 "a read error is
    never evidence of damage" and E2's "nothing is replaced that might be
    the only copy of data", as once checkBoltLength passes every page the
    meta names is in the file. A file cut short after that is found
    corrupt by the next start's step 0. The codec recovers a panic as its
    error, so decodeSource re-panics a fault found in a decode error,
    which otherwise read as errBoltUnconvertible. Spec E1 note dated
    2026-12-09.
  - Tests: TestStoreConvertTruncatedBolt runs four scenarios of
    TestStoreConvertTruncatedBoltChild each in a child process, so a
    regression fails the test, not the binary; TestStoreConvertSourceFault
    (in-process, a hook panicking with an Addr() value).
  - Mutants (scratch copies): drop the size check, killed by
    TestStoreConvertTruncatedBolt (all four children: a fault read error,
    not corrupt); drop SetPanicOnFault, killed by it (both in-build
    children SIGBUS); recoverPanic classing faults as errConvertPanicked,
    killed by TestStoreConvertSourceFault and the truncated-in-build
    child; recoverSourcePanic doing so as errBoltPanicked, killed by the
    truncated-bucket-in-build child; decodeSource not re-panicking,
    killed by the truncated-in-build child (errBoltUnconvertible).
  - Gates: go vet (5 tag sets), make lint x3 (fresh caches) and local
    `./jobqueue -run 'TestStoreConvert|TestStore|TestLogStore|TestBolt'`
    pass; farmgate runs/p16a7fix test and race PASS. A 300k-job
    conversion A/B (5 runs x 2 rounds) gave medians 2.62s/2.51s on HEAD
    and 2.49s/2.60s with the fix: no regression.

  Fixed: checkBoltLength refuses a short source as corrupt
  (errBoltTruncated); the source is read with SetPanicOnFault, and a fault
  panic is errConvertSourceRead/errBoltPageFault, claimed by failed() as
  ErrDBUnreadable and left resumable (a read error is never evidence of
  damage; restore would remove the only copy); decodeSource re-panics a
  fault the codec recovered. Decision: damage that points a page past the
  end of an untruncated file also lands as a read error (no restore);
  accepted, as telling it apart needs fault-address checks and develop
  crashed there too. Five mutants killed; farmgate runs/p16a7fix test
  and race PASS; conversion speed unchanged. Accepted on the
  orchestrator's check; pass 17 A7 reviews it fresh.

## Pass 16, area A9 (cmd/tooling/docs), 2026-12-09

- [x] DEVELOPERS.md's on-disk table row "any other subdirectory | not the
  store's, whatever its name; an open keeps it, warning of one named .tmp
  or SOURCE" (~625) contradicts the pass 6 rule: an open refuses a
  non-regular entry under any name a store writes (refuseStoreNamesTaken).
  The backup-mark paragraph (~644-651) omits b1be4881, and the CHANGELOG's
  "deletes or overwrites only files it wrote" bullet covers neither the
  store-dir nor the backup refusal. Decision: add a table row for a
  directory or link under a store file's name (other than the backup
  stage: an open refuses, naming it, and leaves it); narrow the "any other
  subdirectory" row to names a store never writes; add to the backup-mark
  paragraph that a non-regular backup-mark/backup-mark.tmp in a backup
  makes ticks and restores refuse; add one CHANGELOG clause that a
  directory or link at a database file's name, in managerdbfile or its
  backup, makes the start, every backup, or a restore fail naming it,
  leaving it in place.
  - Approach: DEVELOPERS.md table gains a row for a non-regular entry
    under a name a store writes (isStoreWritten: the table's names, with
    `.tmp`, staging names, SOURCE) but backup-stage.tmp/, which an open,
    compaction or read refuses and the dev wipe keeps
    (refuseStoreNamesTaken, TestStoreOpenRefusesStoreNamesNotRegular,
    TestStoreOpenKeepsDirectoriesNamedAsStoreFiles); "any other
    subdirectory" narrowed to names no store writes, dropping SOURCE from
    its warning (removeTmpEntry still warns of a foreign `.tmp`). The
    backup-mark paragraph says a non-regular backup-mark/backup-mark.tmp
    makes ticks and restores refuse (isBackupNameTaken via
    dirTarget.readDir) and the wipe keeps and names it. One CHANGELOG
    sentence added to the "only files it wrote" bullet.
- [x] The CHANGELOG has no Fixed entry for a cut-short bbolt database
  file, which crashed every develop `wr manager start` with SIGBUS
  (reviewer reproduced with bbolt v1.4.3 and develop's open options) and
  is now refused as corrupt and restored from backup at conversion.
  Decision: add a Fixed bullet saying so, and that a page that cannot be
  read in while converting now fails the start with a clear error instead
  of crashing.
  - Approach: new Fixed group "If the database file was damaged", after
    "If the manager crashed", with one bullet: a cut-short file
    (checkBoltLength, errBoltTruncated -> errStoreCorrupt via failed, so
    restored from backup) and a page fault (errBoltPageFault, a
    boltReadError -> ErrDBUnreadable, whose start advice says to start wr
    again), per spec E1's 2026-12-09 note.

  Both doc items fixed as decided; lint 0 issues, farmgate runs/p16docs
  test PASS. Accepted on the orchestrator's check.

## Pass 17, area A2 (wal/recovery), 2026-12-09

- [x] Recovery (newestCheckpoint) skips a checkpoint with no valid
  trailer and opens from an older one, but the skipped file stays in
  ckptNums and checkpointForBackup (store_checkpoint.go ~1465, via
  keptForBackup/deleteRedundant and holdCheckpoints) returns the bare
  errCheckpointInvalid on it: with incremental backups every checkpoint
  publishes then fails before deleting anything (wal files and
  checkpoints pile up) and every tick fails, logged as "checkpoint has no
  valid trailer" naming no file, until a newer checkpoint's histFrom is at
  or below the last seal. Reviewer red
  (TestP17A2InvalidCheckpointBlocksDeletes, scratch). Decision:
  checkpointForBackup skips an errCheckpointInvalid checkpoint as
  newestCheckpoint does (it can never be shipped), still returning real
  read errors; the skip is logged once at warn naming the file under
  dbFile as configured.
  - Red: `CGO_ENABLED=1 go test -tags netgo --count 1 ./jobqueue -run
    TestLogStoreIncrementalBackupSkipsInvalidCheckpoint` (fix reverted,
    the test's log constant inlined) fails:

    ```text
    Line 4015:
    Expected: nil
    Actual:   'checkpoint has no valid trailer'
    Line 4031:
    Expected: nil
    Actual:   'checkpoint has no valid trailer'
    --- FAIL: TestLogStoreIncrementalBackupSkipsInvalidCheckpoint (0.10s)
    ```

  - Approach: checkpointForBackup skips a checkpoint whose
    checkpointHistFromOf is errCheckpointInvalid, as newestCheckpoint
    does, returning any other error (a read error is no evidence of
    damage). warnCheckpointInvalid logs checkpointInvalidSkippedLogMsg at
    warn once per checkpoint number for the store's life (a set guarded
    by ckptMu, which every caller holds), naming the file
    checkpointPath(s.name, n), under dbFile as configured. Skipped, the
    file is never deleteRedundant's `next`, so the checkpoint deletes it
    with the other older ones. Spec Checkpoints gains a 2026-12-09
    amendment.
  - Other walkers: holdCheckpoints and versionCheckpointSealed walk
    ckptNums through checkpointForBackup, so are fixed with it.
    newestCheckpoint already skipped; previousMaxSeq and
    checkpointMerge.eachInPrevious open s.ckptFrom, and shipNewCheckpoint
    the ckptFrom or next holdCheckpoints returns, all valid; the full
    backup copies ckptFrom. No other gap.
  - Test: TestLogStoreIncrementalBackupSkipsInvalidCheckpoint
    (store_backup_tick_test.go), a store at the target of a link at the
    db file: a checkpoint deletes the bad file, leaving only its own
    checkpoint, and ticks pass; with a checkpoint failing
    errCheckpointRefsUnswapped (so the file stays in ckptNums), three
    ticks pass, the warn is logged once naming the file under the db
    file, and the next checkpoint deletes it; a mode-0 bad file fails
    the tick with fs.ErrPermission and logs no skip.
  - Mutants killed by that test: revert (lines 4015, 4031), skip every
    error (4054, the permission tick), log every walk (4008, 3 lines),
    name under the resolved dir (4010).
  - Files: jobqueue/store_checkpoint.go, jobqueue/store_log.go,
    jobqueue/store_backup_tick_test.go, .docs/customdb/spec.md.
  - Gates: go vet (5 tag sets) clean; make lint 0 issues x3 (fresh
    caches); local `TestStore|TestLogStore|TestBolt` ok; farmgate
    runs/p17a2fix test PASS (1447 passed), race PASS (1447 passed).

  Fixed: checkpointForBackup skips errCheckpointInvalid, warning once per
  file (named under dbFile as configured); real read errors still fail.
  Four mutants killed; farmgate runs/p17a2fix test and race PASS.
  Accepted on the orchestrator's check.

## Pass 17, area A5 (backup/compact/export), 2026-12-09

- [x] shipNewCheckpoint (store_backup_tick.go ~2447) returns the bare
  errCheckpointInvalid "checkpoint has no valid trailer" when the live
  ckptFrom checkpoint is damaged at runtime, so every tick's error names
  no file (the gap ee9550f9 closed for checkpointForBackup). Decision:
  wherever a checkpoint is opened and found invalid outside recovery's
  skip, the error names the file under dbFile as configured (errors name
  dbFile as configured). Reviewer observation, no repro needed beyond a
  test with a damaged live checkpoint.
- [x] dirTarget.download opens without O_NONBLOCK, so a named pipe swapped
  in between refuseNotRegular and the open could block a tick. Decision,
  no change: reachable only by an adversarial race on the backup
  directory.

## Pass 17, area A6 (open/record/stats), 2026-12-09

- [x] A fold reading a damaged checkpoint backlog block fails with a bare
  wal error ("wal: ref names no undamaged record: offset 12503"), naming
  no file and not wrapping errStoreCorrupt: readBacklogBlock,
  firstBacklogPos and backlogOf (store_backlog.go ~270-397) return the
  wal/trailer errors as they are, unlike the wal-file fold path and every
  other backlog header reader (corruptAt). Reviewer red
  (TestP17A6FoldDamagedBacklogBlock, scratch). Decision: wrap damage
  (wal.ErrBadRef, a malformed header, an invalid trailer) there as
  errStoreCorrupt naming the checkpoint and offset, as backlogRecord does;
  plain read errors stay unwrapped. Fix with the pass 17 A5 item.

  Both fixed together: checkpointCorrupt wraps checkpoint damage
  (errCheckpointInvalid, wal.ErrBadRef, errBacklogMalformed) as
  errStoreCorrupt naming checkpointPath under s.name (and the block
  offset), at shipNewCheckpoint, previousMaxSeq, eachInPrevious,
  backlogOf, firstBacklogPos and readBacklogBlock; read errors stay
  unwrapped. Eight mutants killed; farmgate runs/p17ckptnames test and
  race PASS. Accepted on the orchestrator's check.

## Pass 17, area A7 (convert+glue), 2026-12-09

- [x] No test covers spec E1's 2026-12-09 note for a bbolt backup restore
  (a truncated bbolt backup refused; a fault while reading it an
  unreadable, resumable error), though the reviewer ran both in a scratch
  TestP17A7RestoreBolt and they behave correctly; and the message for a
  truncated backup says "bbolt database being converted". Decision: add
  both cases to TestStoreOpenRestoreBoltDBFile, and word the message for
  the restore path without "being converted" if that is a small change.
  Approach: two cases in TestStoreOpenRestoreBoltDBFile, with no db file.
  A truncated bbolt backup runs as a new child scenario of
  TestStoreConvertTruncatedBoltChild (`truncated-backup`, reusing
  writeTruncatableBolt), as a regression would read past the file's end
  and could kill the test binary: two starts each fail with the exact
  errBoltTruncated refusal naming the backup, not ErrDBUnreadable, leaving
  the backup unchanged and nothing beside dbFile but it and the lock. A
  fault at convertAtCounted reading the backup fails with ErrDBUnreadable
  (errConvertSourceRead, errBoltPageFault, not errConvertPanicked or
  errStoreCorrupt) naming the backup, leaving no dbFile or restore
  leftovers and the backup unchanged; the next start restores it. Both
  pass before any code change, so they are coverage; mutants (in a scratch
  copy) dropping checkBoltLength from openBoltSource, and dropping the
  unreadableError mapping in copyBackupInto, each fail the test. The
  message is left as is: restoring a bbolt backup converts it (its
  free-space refusal already says "converting <backup>"), so "being
  converted" is accurate, and errConvertSourceRead is formatted in about
  ten places (openBoltFile, checkBoltLength, sourcePanicError,
  sourceReadError and the build's reads), so saying "bbolt backup" means
  threading the role through all of them or rewriting the message text.

## Pass 17, area A8 (server+client), 2026-12-09

- [x] stopBackgroundStartupTasks' doc (server.go ~2754) lists two
  background goroutines and says "both", but waitStatsReporter is also
  registered on bgWG. Decision: name it and say "each". Comment only;
  fix with the pass 17 A7 item. Approach: the doc lists the three
  goroutines (prior-state recovery, the one-time complete-counter backfill
  and waitStatsReporter), as bgWG's field doc does, and says each checks
  for cancellation.

## Pass 17, area A9 (cmd/tooling/docs), 2026-12-09

- [x] DEVELOPERS.md's row (~625, from 296a4ab0) says the development wipe
  keeps a non-regular entry under a store file's name, but it keeps only a
  directory: a link, pipe or socket there is removed (only a link, not its
  target; settled in pass 6 A3). Reviewer red
  (TestP17A9WipeKeepsNonRegularStoreNames, scratch). The backup-mark
  paragraph (~652) can be read as extending "the wipe keeps it" to every
  backup name. Decision: doc only — the row says the wipe keeps a
  directory and removes anything else (only a link, not its target); the
  backup-mark paragraph says the wipe's keeping applies to the mark names;
  and the CHANGELOG "If the database file was damaged" bullet adds that
  with no backup the start fails, leaving the file in place.
  Approach: probed storeDirFilesToRemove (scratch) with links at store
  names and a directory: in a store's directory it removes the links and
  keeps the directory; in a backup it also keeps a link at backup-mark or
  backup-mark.tmp. The row now says the wipe keeps a directory, naming it
  in a warning, and removes anything else (only a link, not its target).
  The paragraph now says the wipe keeps anything but a regular file at the
  two mark names, and at any other name a backup writes keeps a directory
  and removes anything else. The CHANGELOG bullet adds "with no backup,
  the start fails, leaving the file in place", per E2 order step 8 and
  soTruncatedRefusedInStep0 (errStoreCorrupt, file unchanged).

  Pass 17 A7, A8 and A9 items done (tests, one comment, docs; no
  production code). Message wording kept: restoring a bbolt backup is a
  conversion. Farmgate runs/p17small test and race PASS. Accepted on the
  orchestrator's check.

## Pass 18, area A1 (live log), 2026-12-09

- [x] appendArchive (store_log.go ~2450) ends `return a, s.writeArchive(&a,
  k, &f)`, but writeArchive sets a.w and a.settled through the pointer, and
  the Go spec leaves the order of reading the plain operand `a` and the
  call unspecified (spec example `[]int{a, f()}`). gc calls first, so it
  works today; a compiler reading `a` first would return a nil a.w, skip
  the durable wait and settleArchive, and leave s.inFlight[k] set so a
  later guarded add's awaitAtRisk hangs. Unproven under gc. Decision: take
  the error into a variable first, then return a.
  Approach: appendArchive now takes writeArchive's error into err, then
  returns a, err. No red test: gc evaluates the call before the plain
  operand, so the defect cannot be shown under gc. Sweep of non-test
  jobqueue/, queue/ and internal/ code with a go/ast checker (scratch)
  that flags return lists, composite literal elements, call arguments and
  multi-value assignments where one element reads a variable v (v, v.f,
  *v, v[i]; no call in it) while another holds a call taking &v (or &v.f)
  or calling a method on v; plus `grep -nE 'return +(\w+),.*&\1\b'`.
  The &v hits beyond appendArchive took the address of a different field
  from the one read (so cannot change it), except parseLogRecord
  (store_records.go ~632), `return r, logRecordParsers[r.typ](&r, ...)`,
  the same defect, fixed the same way. Every method-call hit was a getter
  or a pointer whose value the call does not change.

  Fixed at appendArchive and the same shape in parseLogRecord
  (store_records.go); an AST search found no other site. Farmgate
  runs/p18a1fix test and race PASS. Accepted on the orchestrator's check.

## Pass 18, area A2 (wal/recovery), 2026-12-09

- [x] checkpointForBackup (ee9550f9) also skips and warns for the live
  checkpoint (ckptFrom), which versionCheckpointSealed walks, so a damaged
  live checkpoint logs "the next checkpoint deletes it" though every
  checkpoint then fails at previousMaxSeq and the file stays. Reviewer red
  (TestP18A2LiveCheckpointSkipWarnIsFalse, scratch). Decision: skip and
  warn only for an invalid checkpoint other than ckptFrom; for ckptFrom
  return checkpointCorrupt(checkpointPath(s.name, n), errh), as
  shipNewCheckpoint and previousMaxSeq do.
  - Red: `CGO_ENABLED=1 go test -tags netgo --count 1 ./jobqueue -run
    TestLogStoreIncrementalBackupDamagedLiveCheckpoint` (new Convey, fix
    not yet made) fails:

    ```text
    Line 4186:
    Expected [... lvl=warn msg="incremental backup skipped a checkpoint
    file with no valid trailer, which it can never ship; the next
    checkpoint deletes it" file=.../006/queue.db/00000002.ckpt ...] to
    be empty (but it wasn't)!
    --- FAIL: TestLogStoreIncrementalBackupDamagedLiveCheckpoint (0.10s)
    ```

  - Approach: checkpointForBackup's new backupHistFrom (split out for
    gocognit) returns checkpointCorrupt(checkpointPath(s.name, n), err)
    for n == s.ckptFrom, and skips and warns only for another checkpoint
    with no valid trailer. Only versionCheckpointSealed (walFrom
    ckptFrom+1) reaches ckptFrom: its error fails sealForVersion, so the
    tick fails before holdCheckpoints, holding and deleting nothing.
    holdCheckpoints, deleteRedundantAtOpen (walFrom ckptFrom),
    checkpointLocked (walFrom the new ckptFrom) and deleteShipped
    (delFrom, at or below ckptFrom) pass a walFrom at or below ckptFrom,
    so never reach it. The test also folds history into the open segment
    and asserts the failing ticks seal none of it, so that skipping the
    live checkpoint without the warning (which still fails the tick, later,
    in shipNewCheckpoint, after sealing) is caught. Spec Checkpoints' pass
    17 A2 amendment gains a dated note.

  Fixed: backupHistFrom returns checkpointCorrupt for ckptFrom and skips
  only older invalid checkpoints. Three mutants killed; farmgate
  runs/p18a2fix2 test and race PASS (runs/p18a2fix was stopped before the
  test change and is incomplete). Accepted on the orchestrator's check.

## Pass 18, area A5 (backup/compact/export), 2026-12-09

- [x] writeBackup (store_backup.go ~1266), used by `wr manager backup`,
  Client.BackupDB and ExportStore, tars the live checkpoint without
  checking it, so with its trailer damaged at runtime the backup reports
  success and writes a tar no manager can start from ("no checkpoint in
  ...restoring has a valid trailer"), though ticks now refuse the same
  file loudly. Reviewer red
  (TestP18A5SelfContainedBackupDamagedLiveCheckpoint, scratch). Decision:
  writeBackup opens the live checkpoint with openCheckpoint first (a
  trailer check, cheap) and fails with checkpointCorrupt naming it under
  dbFile as configured, as shipNewCheckpoint does; spec E5 gets a dated
  note. Damage inside blocks is not checked (it would mean reading the
  whole checkpoint on every backup).
  - Red: `CGO_ENABLED=1 go test -tags netgo --count 1 ./jobqueue -run
    TestLogStoreSelfContainedBackupDamagedLiveCheckpoint` (new Convey, fix
    not yet made) fails, as backup returns nil:

    ```text
    Line 623:
    The first and last arguments to this assertion must both be error
    values (you provided: '<nil>' and '*errors.errorString').
    --- FAIL: TestLogStoreSelfContainedBackupDamagedLiveCheckpoint (0.03s)
    ```

  - Approach: writeBackup opens checkpoint ckptFrom with openCheckpoint
    before writing any tar member, returning
    checkpointCorrupt(checkpointPath(s.name, s.ckptFrom), err), so a read
    error such as ENOENT stays unwrapped, and nothing is written. All
    three callers already discard output on any backup error:
    Client.BackupDB stages to a temporary file it removes (stageBackup),
    so `wr manager backup -p` dies with the error and leaves no file;
    cloud's uploadExportedStore removes its export file. ExportStore
    cannot reach the check with a damaged checkpoint: a stopped store's
    checkpoint is validated at open, and one with none gets a fresh one
    first. Spec E5 gains a dated note.

  Fixed: writeBackup checks the live checkpoint's trailer before writing
  anything and fails with checkpointCorrupt naming it under dbFile as
  configured; a client's staged file is removed on error. Three mutants
  killed; farmgate runs/p18a5fix test and race PASS. Accepted on the
  orchestrator's check.

## Pass 18, area A6 (open/record/stats), 2026-12-09

- [x] backlogBlockRead.record (store_backlog.go ~280) treats any record
  without its own header as "not a backlog block", not only the block's
  first, so a CRC-valid block with a header-less record mid-way would end
  the fold's backlog silently; recovery's readers apply such a record as a
  live op. Reviewer red with a hand-built block
  (TestP18A6BacklogRecordWithoutHeader, scratch). Decision, no change:
  checkpointWriter.addPair always writes header and record as a pair in
  one block, so this needs a writer bug, not damage (which the CRC
  catches); the readers agree on every block wr writes.

## Pass 19, area A8 (server+client), 2026-12-09

- [x] With an outage-riding client (RetryWhileManagerUnreachable, as the
  public client package uses), AddAndWait whose jobs all completed can
  return "context canceled" and no jobs: if ctx is cancelled while
  fetchSeenTerminalJobs' fetch waits for the client's lock,
  requestOnceUnlessDone (client_outage.go) gives up with ctx.Err() and
  sends nothing, though the fetch's own doc promises each job "a single
  attempt bounded by the client's timeout, including any wait for the
  client's lock" once ctx is done; develop returned the jobs. From
  96732a50 (261126 round 1). Reviewer red
  (TestP19A8AddAndWaitCancelWhileFetchWaitsOnLock, scratch): "context
  canceled". Decision: when the ride-out's lock wait (or ride-out) ends
  because ctx is done, fall back to the bounded single attempt
  (requestWithinIncludingLockWait(cr, c.timeout)) for that request rather
  than returning ctx.Err(), keeping the 261126 promptness bound
  (TestClientAddAndWaitCancelledAfterSubscriptionGaveUp and
  TestClientAddAndWaitCancelledDuringOutage must still pass).
  - Red: `CGO_ENABLED=1 go test -tags netgo -race --count 1 ./jobqueue
    -run TestClientAddAndWaitCancelledWhileFetchWaitsForLock` (new Convey
    beside the other AddAndWait cancellation tests, fix not yet made)
    fails:

    ```text
    Line 442:
    Expected: nil
    Actual:   'context canceled'
    --- FAIL: TestClientAddAndWaitCancelledWhileFetchWaitsForLock (0.71s)
    ```

  - Approach: only fetchSeenTerminalJobs' send changes. When
    requestContext returns ctx's own error, not one joined to an
    attempt's, ctx cut short its wait for the client's lock (or came
    before any attempt), so it makes the bounded single attempt instead.
    A ride-out cut while waiting between attempts, or one whose attempt
    in progress then failed, still returns at once, keeping the bound of
    about one client timeout. requestOnceUnlessDone and lockUnlessDone
    keep their prompt give-up: the public *Context methods, subscribe
    and lockWithin rely on it.

  Fixed in fetchSeenTerminalJobs' send only (the public *Context methods
  and subscribe keep their documented prompt give-up): when
  requestContext returns ctx's own unjoined error (the lock wait or
  ride-out cut short before any attempt), send makes the bounded single
  attempt. A cancel mid-attempt still returns the joined error, keeping
  the 261126 bound. Three mutants killed (a broader errors.Is fallback
  survives by design). Farmgate runs/p19a8fix test and race PASS.
  Accepted on the orchestrator's check; pass 20 A8 reviews it fresh.

## Pass 19, area A9 (cmd/tooling/docs), 2026-12-09

- [x] CHANGELOG.md has no Fixed entry for the AddAndWait cancel fix
  (96732a50, refined by 184fedbb): on v0.39.0/develop, an outage-riding
  client (client.Scheduler.SubmitJobsAndWait) whose wait gave up on an
  outage ignored a later cancel and retried for the whole RetryTime (24h
  default), against 0.39.0's "Cancel the context ... to give up sooner".
  Decision: add one bullet to the "If the manager could not be reached"
  group: cancelling AddAndWait or SubmitJobsAndWait after its wait gave up
  on an outage now returns within about the client's timeout, with the
  jobs that finished, instead of retrying for up to the retry time.
  - Approach: one bullet last in that group (narrowest impact: Go client
    callers only), checked against v0.39.0's fetchSeenTerminalJobs.

  Fixed: bullet added; lint 0 issues, farmgate runs/p19docs test PASS.
  Accepted on the orchestrator's check.

## Pass 20, area A5 (backup/compact/export), 2026-12-09

- [x] startBackupAgain (store_backup_tick.go ~2010) clears b.hists, so in
  that tick replacedSegments sees none of the backup's segments and never
  deletes a copy backup-merged proves replaced, and forgetMergedSegments
  takes "not in b.hists" for "not in the backup", drops the proof and
  deletes backup-merged; the replaced segment is then kept forever and a
  later afresh tick warns it "may hold their only copy", against spec E4
  (2026-12-07). No records are lost. Reviewer red
  (TestP20A5StartAgainForgetsMergedNotes, scratch: compact with a backup,
  a run without backups, then a start with them). Decision: keep b.hists
  as the record of what the backup holds; startBackupAgain sets a flag
  (eg reshipAll) instead of clearing it, so shipSegments ships every store
  segment once while it is set, replacedSegments and forgetMergedSegments
  see the backup's real segments, and the flag clears once the history
  step has run.
  - Red (before the fix):
    `go test -tags netgo -count 1 ./jobqueue -run 'TestCompactThenRunWithoutBackupsThenBackupTick'`

    ```text
    Line 285:
    Expected: []string{"00000001.hist"}
    Actual:   []string(nil)
    Line 312:
    Expected: []uint32{2}
    Actual:   []uint32{1, 2}
    Line 343:
    Expected: []string{"00000001.hist"}
    Actual:   []string(nil)
    --- FAIL: TestCompactThenRunWithoutBackupsThenBackupTick (0.25s)
    ```

  - Approach: incBackup gains reshipAll. startBackupAgain sets it and
    keeps b.hists; shipSegments ships every store segment while it is
    set, so replacedSegments and forgetMergedSegments see the backup's
    real segments; shipHistory clears it only once the step succeeds.
    forgetContents (a read afresh) keeps it.

  Fixed: startBackupAgain sets incBackup.reshipAll instead of clearing
  b.hists; shipSegments reships all while it is set; shipHistory clears
  it on success. Three mutants killed (clearing the flag on failure
  survives as equivalent: the next tick starts again). Farmgate
  runs/p20a5fix2 test and race PASS (runs/p20a5fix aborted). Accepted on
  the orchestrator's check.

## Pass 20, area A8 (server+client), 2026-12-09

- [x] Client.cancelBackup (client.go ~1895) sends its best-effort cancel
  with c.request, which on a client that rides out outages
  (RetryWhileManagerUnreachable) retries for up to RetryTime (24h
  default), so BackupDB can hang a second RetryTime after a failed chunk
  request. Unreachable from wr's own CLI (cmd uses a non-riding client;
  client/ does not expose BackupDB); public jobqueue API only.
  Decision: send the cancel with c.requestWithinIncludingLockWait(cr,
  c.timeout) so best effort stays bounded.
  - Red (before the fix):
    `go test -tags netgo -count 1 ./jobqueue -run 'TestBackupStreamCancelBoundedWhileRidingOutage'`

    ```text
    lvl=warn msg="manager unreachable; retrying request" method=backupchunk
    err="send time out" attempts=1 retry_time=10m0s
    Line 986:
    Expected Client.BackupDB was still retrying its cancel to be empty (but it wasn't)!
    --- FAIL: TestBackupStreamCancelBoundedWhileRidingOutage (17.85s)
    ```

  Fixed: cancelBackup sends with requestWithinIncludingLockWait(cr,
  c.timeout). Mutant (revert) killed by
  TestBackupStreamCancelBoundedWhileRidingOutage; farmgate
  runs/p20a8fix2 test and race PASS (runs/p20a8fix aborted). Accepted on
  the orchestrator's check.

## Pass 21, area A2 (wal/recovery), 2026-12-09

- [x] Smell: logTornRemovedHook (store_recover.go ~951) returns next=0
  when the hook returns nil, so a test hook that only observes would make
  the reopened writer start at 00000000.wal. Reviewer red
  (TestP21A2TornHookNilNextZero, scratch). Decision, no change: a test
  seam only (its one user returns an error, and its doc says it fails the
  open there); production never sets it. Pass 21 A2 counts as clean.

## Pass 21, area A9 (cmd/tooling/docs), 2026-12-09

- [x] developers/soak/README.md says dbstart takes the store's lock "so it
  fails while a manager runs on it", but the lock sits beside the path as
  given and the soak manager is configured with the link $SOAK_RUN/db,
  while the README's recipe runs dbstart on the target $SOAK_DBDIR/db; so
  dbstart on the target would not see a running manager's lock (develop's
  bbolt flock was on the file through the link). The recipe already says
  to stop the manager first. Reviewer red
  (TestP21A9ReadStoreTargetWhileManagerOnLink, scratch). Decision: docs
  only — the recipe runs dbstart on "$SOAK_RUN/db" (the path as
  configured), the row says the lock is beside the path given so it must
  be managerdbfile as configured, and dbstart's doc comment says the
  same. Also reword cmd/manager_queue_db_test.go readStoredJobs' comment:
  raw is the decoded job re-encoded with Binc, not the store's record.
  Approach: recipe and dbstart row use the configured
  "$SOAK_ROOT/.wr-prod_production/db" (= $SOAK_RUN/db, the link), dbstart's
  doc comment says the same, readStoredJobs' comment says raw is a Binc
  re-encoding; no other dbstart/ReadStore call on a link target found.

  Fixed (docs only); lint 0 issues, farmgate runs/p21docs test PASS.
  Accepted on the orchestrator's check.

## Pass 22, area A1 (live log), 2026-12-09

- [x] Spec drift: spec "Rerun guard" (~715-723) says inFlight maps each
  archive's key to its Commit, that registerRerunGuard seeds only entries
  whose WaitWithin(0) is not done, and that a guarded add waits for the
  Commit; the code maps each key to a channel closed when the archive
  settles (settleArchive), seeds every unsettled entry, and awaitAtRisk
  waits for the settle. The code is the more conservative and is correct.
  Decision: amend the spec paragraph with a dated 2026-12-09 note to
  describe what the code does.
  Approach: a dated sub-bullet ends the spec's "Rerun guard" list, checked
  against writeArchive, settleArchive, archiveCompletion,
  registerRerunGuard and awaitAtRisk in store_log.go; original text kept.

  Fixed: spec amended (docs only). Accepted on the orchestrator's check.

## Pass 22, area A2 (wal/recovery), 2026-12-09

- [x] walFromAbsent (store_recover.go ~857) accepts a missing walFrom file,
  with no later wal file, whenever the folded position F is exactly at
  walFrom's start, even with no recovery-cut note; F sits there after a
  conversion and after the folder reads a whole checkpoint backlog, so
  losing every wal file from walFrom on opens silently with only the
  checkpoint's state (acknowledged writes since it lost, no restore from
  backup), logging a misleading "after a torn header was removed".
  Recovery's own torn-walFrom removal always notes the cut first
  (settleWALEnd -> noteRecoveryCut), and the 261119 log says a walFrom
  missing without that note stays errStoreCorrupt. Reviewer red
  (TestP22A2ConvertedWALFromLost, scratch). Decision: require the note in
  both cases (`!folded.after(start) && noted && cut == 0`), after
  confirming from history (git log -S walFromAbsent, the 261119 bugfix
  log, spec Recovery step 4) that no legitimate path reaches F-at-start
  with walFrom absent and no note; amend spec Recovery step 4.

  History: the `folded == start` clause came with walFromAbsent in
  df598bf0 (1f.5), when every checkpoint folded to its cut, so F sat at
  walFrom's start after each checkpoint and the clause stood for a torn
  removal that had not needed to rewind F; even then replayFile noted the
  cut (0) before reporting a file torn. 678f1274 (261119 Fix 1) added the
  "before it, with the note" case once checkpoints stopped folding, and
  that log already says a walFrom missing without the note stays
  errStoreCorrupt; the at-start clause was kept unchanged, not justified.
  No legitimate path reaches F at walFrom's start, walFrom absent and no
  note: settleWALEnd calls noteRecoveryCut(n, 0) durably before it
  reports a file torn, whatever F is, and replayFromCheckpoint removes it
  only after that; cut's Rotate returns only once the new segment
  (walFrom) is created, header and directory synced (wal.openSegment), and
  a failed open fails the Rotate, so no checkpoint is written;
  conversion's startConvertedWAL makes file 1 durable in .converting
  before publish renames it into place; deleteRedundant (at open, after a
  checkpoint, and from deleteShipped) deletes only wal files below
  walFrom; a self-contained backup tars walFrom on (tarWALFiles from
  ckptFrom), and an incremental backup never drops its last part of a
  walFrom (replaceTornParts keeps the header), so a restore has it;
  backup-cuts is cleared only by a backup tick of an opened store, whose
  writer has made walFrom again; every recovery (openStore, compact,
  ReadStore, ExportStore) ends by starting the writer at walFrom.
  emptyLogEnd is the no-checkpoint case and is unchanged.
  Approach: walFromAbsent returns `!folded.after(start) && noted && cut ==
  0`; walFromAbsentLogMsg is now "recovery found the checkpoint's walFrom
  wal file absent, as an earlier recovery noted removing it for a torn
  header", and its, walFromAbsent's and replay's comments say the note is
  required in both cases; spec Recovery step 4 gets a dated 2026-12-09
  amendment.
  Red command (scratch HOME, every OS_ var unset; the reviewer's red
  adapted into store_recover_test.go):
  `CGO_ENABLED=1 go test -tags netgo --count 1 ./jobqueue -run
  '^TestLogStoreWALFromLostAtFoldedStart$'`, on the unfixed code, both
  cases (converted store; fold that read the whole backlog, F asserted
  at {walFrom, 0} durably) open with no error:

  ```text
  Line 1246:
  The first and last arguments to this assertion must both be error values (you provided: '<nil>' and '*errors.errorString').
  ...
  --- FAIL: TestLogStoreWALFromLostAtFoldedStart (0.03s)
  ```

  Tests: TestLogStoreWALFromLostAtFoldedStart (new, store_recover_test.go,
  two cases, each also asserting walFromAbsentLogMsg is not logged);
  TestLogStoreTornWALFromReopen (the legitimate torn-removed reopen, which
  asserts the warning once), TestLogStoreRecoverTornWalFromHeader and
  TestLogStoreWALFromCutMidFileThenMissing pass unchanged.
  Mutants (scratch copy, deleted): the old predicate, killed by
  TestLogStoreWALFromLostAtFoldedStart; `cut == 0` dropped, killed by
  TestLogStoreWALFromCutMidFileThenMissing.
  TestClientBackupDBStreams (one failure under load in review): not
  related. A probe panicking whenever walFromAbsent sees
  errWALFromMissing never fires in it (3 runs; it fires in the new test),
  and a load-matched A/B (HEAD and the fix run concurrently, 15 runs
  each, host load about 12) passed 15/15 on both.
  Gates (every OS_ var unset, scratch HOME): go vet netgo, netgo,race,
  netgo,reliability, netgo,reliability_repro and
  netgo,reliability_repro,reliability exit 0; `make lint` 0 issues three
  times, each with a fresh GOLANGCI_LINT_CACHE; local `./jobqueue -run
  'TestStore|TestLogStore|TestBolt|WALFrom|Torn|Recover'` ok (255s);
  TestStoreCrash at its default 2 rounds ok (20s); farmgate
  runs/p22a2fix test PASS (1454 passed), race PASS (1454 passed).

  Fixed; awaiting the orchestrator's check.

  Fixed: walFromAbsent requires the recovery-cut note whether F is at or
  before walFrom's start; history and every path checked, none reaches
  that state without the note. Both mutants killed; TestStoreCrash and
  farmgate runs/p22a2fix test and race PASS; TestClientBackupDBStreams
  shown unrelated by probe and a 15/15 load-matched A/B. Accepted on the
  orchestrator's check.

## Pass 22, area A3 (segments), 2026-12-09

- [x] Comment drift in store_seal.go: loadHistOpen's doc (~571) says every
  other regular .hist.tmp is removed, but only exact NNNNNNNN.hist.tmp
  names (non-zero) are (removeOtherHistTmps); histFoldDelta's doc (~124)
  says its strings alias no record, but newHistFoldJob and
  parseHistFoldFrame say they alias their records until the builder
  clones them. Decision: correct both comments. Comment only; batch with
  other pass 22 doc items.

  Approach: reword both docs to match removeOtherHistTmps/isHistSegmentTmp
  and newHistFoldJob/parseHistFoldFrame/applyTo; vet, lint, farmgate test.

## Pass 22, area A4 (history+fold), 2026-12-09

- [x] Spec File lines drift: D1's File line (~2817) names
  store_history_bolt.go, deleted in 2d.1; D3's (~3095) omits
  store_history_read.go and store_history_page.go, which now hold the D3
  queries (the architecture list is already amended). Decision: dated
  notes on both File lines. Batch with other pass 22 doc items.

  Approach: append a dated parenthetical to each File line after checking
  the bolt file is gone and the two history files exist.

## Pass 22, area A5 (backup/compact/export), 2026-12-09

- [x] A self-contained backup (`wr manager backup -p` tar) cut short at a
  tar member boundary restores with no error: archive/tar's Next returns
  plain io.EOF at a header boundary without the two zero blocks tw.Close
  writes, extractTar (store_restore.go ~889) takes io.EOF as success, and
  the only completeness check is that VERSION exists, so the store opens
  missing every job after the cut (or empty, if cut after VERSION).
  Reviewer red (TestP22A5TruncatedSelfContainedBackup, scratch): "10 of 33
  jobs missing", and with the cut after VERSION "33 of 33 missing", both
  with no error. Decision: restore requires the end-of-archive marker —
  count the bytes the tar reader consumes and, on io.EOF, require the two
  zero blocks tw.Close writes; anything else is errNotSelfContainedBackup
  ("cut short"), leaving dbFile untouched. Add a dated E5 note.

  Red (before the fix, every OS_ var unset, scratch HOME):
  `CGO_ENABLED=1 go test -tags netgo --count 1 ./jobqueue -run
  '^TestLogStoreSelfContainedBackupCutShort$'` FAIL, at dbFile and as
  dbBkFile alike (output trimmed): "at 00000002.ckpt's header (1024 of
  13824 bytes): restored with no error", the same at each of 00000003.wal
  to 00000008.wal's headers, "part way through 00000008.wal (12302 of
  13824 bytes): wrong error: unexpected EOF" (not
  errNotSelfContainedBackup), "before the end-of-archive marker (12800 of
  13824 bytes): restored with no error", "after the marker's first zero
  block (13312 of 13824 bytes): restored with no error".

  Fixed: extractTar counts bytes consumed and accepts io.EOF only after
  the 1024-byte end marker; a cut anywhere is errNotSelfContainedBackup
  "cut short", file untouched, no leftovers, at dbFile and dbBkFile alike.
  Both mutants killed; farmgate runs/p22a5fix2 test and race PASS.
  Accepted on the orchestrator's check.

## Pass 22, area A7 (convert+glue), 2026-12-09

- [x] Spec drift: E1's Go block (~3339-3345) gives convertBoltDB and
  buildStoreFromBolt without the `name` parameter the code takes for
  error naming (E1 2026-12-05 amendment). Decision: add `name` to both
  signatures with a dated note. Batch with other pass 22 doc items.

  Approach: copy both parameter lists from store_convert.go into the Go
  block and add a dated note under it.

  Pass 22 A3, A4 and A7 doc items fixed; lint 0 issues, farmgate
  runs/p22docs test PASS. Accepted on the orchestrator's check.

## Pass 23, area A1 (live log), 2026-12-09

- [x] Spec drift (Rerun guard, ~709-713): it says a guarded add holds
  guardMu from atRiskKeys through building its spec, state and put-back
  records, and lists only registerRerunGuard, archives and guarded adds
  as holders; the code builds the add's spec and state records (and
  seqs) earlier under stateMu, builds only put-backs under guardMu, and
  appendRemoval (deletes, modifies) and putBackDeferred's further blocks
  also hold it (the Claims bullet ~620 already says so). Decision: dated
  amendment saying so.
  Approach: dated sub-bullet after the guardMu holders sub-bullet.
- [x] Spec drift (Write path queueJobChange bullet, ~575-580): close is
  said only to wait for the drain before setting closed; since pass 12
  close also, under closeMu's write lock and one hold of the queue lock,
  sets closed and appends the records still queued (closeChanges), and a
  later push is failed. Decision: dated amendment saying so.
  Approach: dated note appended to the queueJobChange bullet.

  Both spec amendments added (docs only). Accepted on the orchestrator's
  check.

## Pass 23, area A2 (wal/recovery), 2026-12-09

- [x] The backup-cuts note `walFrom 0` that excuses a missing walFrom
  (653084df) outlives the writer re-creating walFrom: only a backup tick
  clears it (never without managerdbbkfile). So after a torn walFrom is
  removed and noted, the writer remakes it and acknowledged writes go in;
  if it is then lost before the folder passes its start and before a
  newer checkpoint, the next open passes walFromAbsent and silently opens
  with only the checkpoint's state (no restore). Low likelihood (needs a
  torn walFrom, then loss of the remade file within the fold lag).
  Reviewer red (TestP23A2StaleTornNoteHidesLostWALFrom, scratch: 3 of 6
  jobs lost, no error). Decision: the excuse must hold only until walFrom
  is made again. Preferred: once recovery has removed a torn walFrom and
  the writer has durably re-created it, the open takes a checkpoint before
  serving, so the checkpoint's walFrom moves past the noted file and the
  stale note no longer applies; if a checkpoint at open is unsafe or too
  costly, instead keep a durable marker meaning "walFrom removed as torn,
  not yet re-created", deleted once the writer re-creates it. Keep the
  backup-cuts note (replaceTornParts needs it). Amend spec Recovery step 4.

  Approach (the preferred option): openBackedLogStore, the open that serves
  writes, reads before starting the background goroutines whether
  backup-cuts notes the checkpoint's walFrom removed as torn (a cut at 0,
  new helper removedAsTorn, which walFromAbsent now uses too). If so it
  makes a checkpoint (ckptMu taken as for any checkpoint) before returning
  the store, by then the writer has made walFrom again durably
  (wal.openSegment syncs header and directory), so the checkpoint's walFrom
  moves past the noted file. The check is on the note, not on this open
  having removed the file, so a walFrom an earlier ReadStore or ExportStore
  open removed and remade is covered at the next manager start: those
  stopped-store opens make no checkpoint and write no records into the
  remade file. compactStoreDir checkpoints anyway (compactLog). The cost is
  one checkpoint, only in the torn case. The backup-cuts note is kept for
  replaceTornParts. Spec Recovery step 4 has a dated 2026-12-09 amendment.

  Red command (scratch HOME, every OS_ var unset; the reviewer's red
  adapted as TestLogStoreTornWALFromNoteOutlived in store_recover_test.go,
  folder paused and running, the torn walFrom removed by the reopen's
  recovery or by an earlier ReadStore):
  `CGO_ENABLED=1 go test -tags netgo --count 1 ./jobqueue -run
  '^TestLogStoreTornWALFromNoteOutlived$'` on the unfixed code: FAIL in
  all four cases at the `So(erro, ShouldWrap, errStoreCorrupt)` line:
  "The first and last arguments to this assertion must both be error
  values (you provided: '<nil>' and '*errors.errorString')", that is the
  open after losing every wal file from walFrom on returned no error.

  Tests adjusted, as the open's checkpoint legitimately moves walFrom past
  the noted file and deletes it as redundant: TestLogStoreTornWALFromReopen
  now asserts the reopen's walFrom is past the removed one and exists, and
  its second case removes the reopen's walFrom (with a later file present)
  rather than the old one, which the checkpoint deleted.
  TestLogStoreIncrementalBackupKeepsCheckpoint keeps its warn case as a
  tick in the window before the open's checkpoint (recoverLogStore and
  startBackground, as openBackedLogStore does), and gains a case that the
  open's checkpoint is shipped by a tick with no warning. Mutants (scratch
  copy): no checkpoint at open, killed by TestLogStoreTornWALFromNoteOutlived,
  TestLogStoreTornWALFromReopen and
  TestLogStoreIncrementalBackupKeepsCheckpoint; the note cleared once the
  torn file is removed, before the writer makes it again, killed by
  TestLogStoreTornWALFromReopen, TestStoreOpenSymlinkedDBFileErrors and
  TestLogStoreIncrementalBackupKeepsCheckpoint; a checkpoint only when this
  open itself removed the file, killed by the ReadStore cases of
  TestLogStoreTornWALFromNoteOutlived.

  Gates: go vet (5 tag sets) clean; make lint x3 0 issues; local
  `-run 'TestStore|TestLogStore|TestBolt|WALFrom|Torn|Recover'` and
  TestStoreCrash ok; farmgate runs/p23a2fix test and race PASS.

  Fixed: openBackedLogStore takes a checkpoint before returning when
  backup-cuts notes the checkpoint's walFrom removed as torn
  (removedAsTorn), after the writer has re-created it; read-only opens
  write nothing, and the next manager start checkpoints past the note.
  Two existing tests adjusted for the open's checkpoint (justified under
  the item). Three mutants killed; TestStoreCrash and farmgate
  runs/p23a2fix test and race PASS. Accepted on the orchestrator's
  check; pass 24 A1/A2 review it fresh.

## Pass 23, area A5 (backup/compact/export), 2026-12-09

- [x] Spec wording: the Recovery step 4 2026-12-09 (pass 23) amendment
  says the torn-note checkpoint is taken by "an open that serves writes
  (a manager start)", but E2's recovery of `.restoring` (prepareRestore ->
  openLogStore) goes through openBackedLogStore too and would take it.
  Reachable only with a damaged backup, and harmless (the first tick then
  starts the backup again). Decision: add "and E2's recovery of
  .restoring" to the amendment. Doc only; batch with other pass 23 docs.
  - Approach: spec.md Recovery step 4's pass 23 amendment now reads "an
    open that serves writes (a manager start, and E2's recovery of
    `.restoring`)". Checked the path: prepareRestore calls
    openLogStore(ctx, restoring) (store_restore.go:692), which is
    openBackedLogStore(ctx, dir, dir, nil) (store_log.go:1752), where the
    removedAsTorn(s.ckptFrom) checkpoint is taken (store_log.go:546).
  - Verified: `git diff --check` clean.

## Pass 23, area A9 (cmd/tooling/docs), 2026-12-10

- [x] .docs/customdb/report/demo/run-demo.sh checks only that
  DEMO_DIR is set, then rm -rf's $DEMO_DIR/base and, on success,
  $DEMO_DIR/bin and the homes' db dirs, so DEMO_DIR=$HOME or any
  non-empty dir loses those; a missing FIXTURE is noticed only after both
  builds. Reviewer repro: a precious file under DEMO_DIR/base deleted.
  Decision: refuse a DEMO_DIR that exists and is not empty (or work in a
  mktemp dir under it and delete only that), and check FIXTURE is
  readable before building.
  - Approach: before anything else the script exits 1 with a message if
    DEMO_DIR exists and is not an empty directory (a file counts as not
    empty), or if FIXTURE is not a readable file. It then creates DEMO_DIR
    and makes it absolute, so the bin paths and the cmdline check still
    hold after its `cd` for a relative DEMO_DIR. The usage line shows
    `DEMO_DIR=$(mktemp -d /tmp/wr-demo.XXXX)`, as index.html already does.
  - Verified: `bash -n` passes (no shellcheck on the host). In a scratch
    dir: DEMO_DIR holding base/keep was refused with exit 1 and the file
    kept; a DEMO_DIR that is a file was refused and kept; a missing
    FIXTURE was refused with exit 1 before DEMO_DIR was even created.
- [x] run-demo.sh's stop can return 1 (`[ -e /proc/$pid ] && kill`) and
  abort under set -e, skipping `stop develop` in the EXIT trap; and a
  failed run leaves the ~10-13GB of copies though the header says they
  are deleted at the end. Decision: make the kill test non-failing, and
  have the EXIT trap remove the large files after stopping both sides.
  - Approach: stop's kill is `if [ -e "/proc/$pid" ]; then kill -9 "$pid"
    || true; fi`, the trap is `stop new || true; stop develop || true;
    clean`, and clean (also run on success) deletes DEMO_DIR/base,
    DEMO_DIR/bin and home-*/.wr_production/db* (copies, converted store,
    db_bk, db.bolt-pre-*, db.converting). The header says what is kept:
    DEMO_DIR, each side's config and the rest of .wr_production (log, pid).
  - Verified: a scratch copy with fake wr binaries (a daemon child whose
    cmdline holds `<bin>/wr-<side> manager start`, db* stand-ins, a
    `manager stop` that makes the child exit during stop's `sleep 5`) and a
    forced `false` with both sides running. Fixed script: exit 1, both
    pids gone, every db* and base/bin removed, configs, log and pid kept.
    The HEAD script under the same stub left develop running (stop new
    returned 1 and ended the trap) and all db* files in place.

  Pass 23 A5 spec wording and both A9 demo-script items fixed (guards,
  non-failing stop, cleanup on any exit); verified with stubbed runs.
  Accepted on the orchestrator's check.

## Pass 24, area A1 (live log), 2026-12-10

- [x] openBackedLogStore's torn-note checkpoint (6cd52611) fails the open
  on any checkpoint error, including those checkpointLocked returns after
  publishing and moving ckptFrom (errCheckpointRefsUnswapped, a failed
  deleteRedundant unlink), which the periodic checkpointer only logs; the
  note no longer applies then, so the start fails once with an error that
  doesn't mention the torn file, and the next start succeeds. Reviewer red
  (TestP24A1OpenCheckpointCleanupFailureFailsOpen, scratch). Decision:
  after a failed checkpoint, fail the open only if the note still applies
  (removedAsTorn of the current checkpointFrom); otherwise log the error
  as runCheckpointer does and return the store.
  - Red: `go test -tags netgo --count 1 ./jobqueue -run
    'TestLogStoreTornWALFromNoteCheckpointFails'` at HEAD fails in the
    cleanup case (the pre-publish case passes):
    `Line 833: Expected: nil Actual: 'remove
    /tmp/TestLogStoreTornWALFromNoteCheckpointFails544467865/004/store/00000002.ckpt:
    directory not empty'`, `--- FAIL:
    TestLogStoreTornWALFromNoteCheckpointFails (0.04s)`.
  - Approach: openBackedLogStore reads the note through walFromNotedTorn
    (removedAsTorn of checkpointFrom, under ckptMu, holding the backup's
    tickMu if it has one, since a tick's forgetRecoveryCuts clears the map
    without ckptMu). After a failed checkpoint it fails the open only if
    walFromNotedTorn still holds; otherwise it logs checkpointFailedLogMsg
    via checkpointFailures.note with s.underName(err), as runCheckpointer
    does, and returns the store. checkpointFrom moved from
    store_checkpoint_test.go to store_checkpoint.go. Spec Recovery step 4
    gets a 2026-12-10 amendment.
  - Test: TestLogStoreTornWALFromNoteCheckpointFails (store_recover_test.go)
    covers a checkpoint failing before publishing (logCheckpointWriteHook
    ENOSPC: the open fails wrapping ENOSPC; the next open succeeds with
    the checkpoint past walFrom and 3 live jobs) and one that publishes
    but cannot delete the old checkpoint (the reviewer's rename hook: the
    open succeeds past walFrom, logs one checkpoint-failed line naming
    "directory not empty", serves an add, and reopens with 6 live jobs).
  - Verified: mutants (revert; never fail the open; note checked against
    the ckptFrom captured before the checkpoint) are each killed by
    TestLogStoreTornWALFromNoteCheckpointFails, the only failure in the
    local `TestStore|TestLogStore|TestBolt|WALFrom|Torn|Recover` run. go
    vet clean on all five tag sets; make lint 0 issues three times with
    fresh caches; the local targeted run passes; farmgate
    runs/p24a1fix test PASS (1457 passed) and race PASS (1457 passed).

  Fixed: walFromNotedTorn (under inc.tickMu when backed, then ckptMu via
  checkpointFrom) decides; a failed open checkpoint fails the open only
  while the note still applies, else is logged as checkpoint failed.
  Three mutants killed; farmgate runs/p24a1fix test and race PASS.
  Accepted on the orchestrator's check.

## Pass 24, area A5 (backup/compact/export), 2026-12-10

- [x] linkedPath (store_symlink.go ~138) returns filepath.Clean(target)
  when the link target's directory does not exist, so `..` is removed by
  text through a missing (or linked) directory: `db -> missing/../other`
  resolves to an existing unrelated path though the kernel gives ENOENT;
  a manager start then makes (or opens, or a dev start wipes) a store
  where the link does not lead. Used by openStore, compaction,
  ExportStore/ReadStore, PutBackSetAsideDB and ResolveDBFile (cloud).
  Departs from spec E2 (2026-11-29: links followed before any `..`, as the
  kernel does) and from develop (bbolt's create failed with ENOENT).
  Reviewer red (TestP24A5LinkDotDotThroughMissingDir{,UnderLink},
  TestP24A5OpenThroughDotDotMissingDir, scratch). Decision: when the
  directory doesn't resolve and the unresolved part holds a `..` element,
  return &fs.PathError{Op: "open", Path: dbFile, Err: syscall.ENOENT} as
  followDBFileLinks does for other lookup errors; otherwise keep the
  current behaviour; correct the doc comment.
  - Red: `go test -tags netgo --count 1 ./jobqueue -run
    'TestStoreOpenSymlinkedDBFile'` and `./cmd -run 'Cloud'` with the new
    tests on HEAD's code fail: `--- FAIL: TestStoreOpenSymlinkedDBFile`
    (Line 3473 x4: ResolveDBFile gave nil, not ENOENT; Line 468 x4: three
    opens made a store where the link does not lead, the `missing/..`
    one refused the link's own directory as not a store; Line 3496 x2:
    PutBackSetAsideDB renamed `shared/q.db.corrupt` to `shared/q.db`),
    `--- FAIL: TestCloudSymlinkedLocalDB` (Line 1664: Expected "; the
    local database will be updated from S3 ..." to be empty, as
    moveLocalDBAsideForS3 moved an unrelated `store` directory aside).
  - Approach: linkedPath notes whether the link's target text holds a
    `..` element; if its directory does not exist and it does, it
    returns syscall.ENOENT, which followDBFileLinks wraps as
    `&fs.PathError{Op: "open", Path: dbFile, ...}` (dbFile as
    configured), as for its other lookup errors. Caller audit: openStore
    (lockStoreResolving) returns it unchanged via unreadableOr, so `open
    <db>: no such file or directory`, as bbolt's create failed;
    compactLocked returns it naming the dbFile given; ExportStore and
    ReadStore never reach it (checkStoreDir's kernel stat of dbDir fails
    first with `stat <db>: no such file or directory`); PutBackSetAsideDB
    now treats it as nothing set aside (a deploy then finds no database,
    as develop's stat did, instead of dying); moveLocalDBAsideForS3 now
    returns "" for it (no database to move, no warning); uploadLocalDB is
    reached only after the deploy's stat of the db finds it; syncLocalDB
    keeps its documented fallback (warns, naming dbFile and the error,
    and syncs at dbFile itself). Spec E2 gets a 2026-12-10 amendment.
  - Test: TestStoreOpenSymlinkedDBFile, a table of the reviewer's three
    targets plus `missing/..`: ResolveDBFile fails with exactly `open
    <db>: no such file or directory`; an open fails with it creating
    nothing (dir, other, shared, real/sub unchanged, link kept);
    PutBackSetAsideDB does nothing, leaving a `.corrupt` beside the
    lexical path. The plain relative missing-directory case now links
    `absent/target.db` and asserts ResolveDBFile gives that path and the
    open still fails at `mkdir <db>`. TestCloudSymlinkedLocalDB: teardown's
    S3 set-aside adds nothing, logs nothing, and leaves link and store.
  - Verified: mutants killed: revert linkedPath (TestStoreOpenSymlinkedDBFile
    and TestCloudSymlinkedLocalDB); refuse every missing directory
    (TestStoreOpenSymlinkedDBFile's plain missing-directory cases, at
    ResolveDBFile and at the `mkdir <db>` error); revert
    moveLocalDBAsideForS3's ENOENT case (TestCloudSymlinkedLocalDB, the
    warning); revert PutBackSetAsideDB's (TestStoreOpenSymlinkedDBFile's
    put-back case). go vet clean on all five tag sets; make lint 0
    issues three times with fresh caches; local `./jobqueue -run
    'TestStore|TestLogStore|TestBolt|Symlink|Link'` and `./cmd -run
    'Cloud'` pass; farmgate runs/p24a5fix test PASS (1457 passed) and
    race PASS (1457 passed).
- [x] restoreCorruptLogStore's success message (store_restore.go ~542)
  names an S3 backup by its key only (backup.location()), where develop
  printed the full s3:// dbBkFile. Decision: name the backup as
  configured (the dbBkFile the user set) in that message.
  - Not reproduced: develop (origin/develop d1a4b6d7, jobqueue/db.go)
    reassigns dbBkFile to the bucket-stripped key before every message
    (lines 1436-1438: `dbBkFile = filepath.Join(path, ...)`, then
    `stripBucketFromS3Path`), so its S3 messages are "recreated missing
    db file <db> from s3 backup file <key>" (1449) and "recreated corrupt
    (?) db file <db> from backup file <key> ..." (1544), the key with any
    `.development` suffix, as s3BackupLocation's key is. HEAD's
    describe() and location() give exactly those, and the dir forms
    match too. No code change; the decision's premise is false, so it
    goes back to the owner.
  - Test (pins develop's form): TestStoreOpenRestoreS3 "with a corrupt
    store at the db file" asserts the message starts "recreated corrupt
    (?) db file <db> from backup file wr/db_bk (error with original db
    file was: ". It passes at HEAD; the decided change (cfg.dbBkFile in
    the message) fails it with `... from backup file
    s3://wrtest@bucket/wr/db_bk ...`.

  Item 1 fixed: linkedPath returns ENOENT (as open <db>) when the target's
  directory doesn't resolve and the target holds `..`; PutBackSetAsideDB
  and moveLocalDBAsideForS3 treat that as no database, as develop's stat
  did (accepted). Item 2 decided no change: develop also named an S3
  backup by its key (db.go stripped the bucket before the messages), so
  HEAD matches develop; a pin test keeps it. Mutants killed; farmgate
  runs/p24a5fix test and race PASS. Accepted on the orchestrator's check.

## Pass 24, area A7 (convert+glue), 2026-12-10

- [x] convertSample's doc (store_convert.go ~1185) says a sample whose
  key or value is not reqStatKey's form is skipped, but the code checks
  only the value and the key's length, so a non-wr key with no `_::_` at
  the cut converts. Only non-wr data can hold one. Decision: also require
  the delimiter at the cut (bytes.Equal), as develop's prefix scan never
  counted such keys; keep the doc. Batch with other pass 24 small items.
  Red: TestStoreConvert "when a learned-requirement bucket also holds a
  key of a sample's length with no delimiter before its value" (puts
  `convert-no-delimiter----` plus a padded 4242 in jobRAM) fails on HEAD
  with `Expected [4242] to be empty`. Approach: convertSample also skips a
  key whose bytes at the cut are not `dbDelimiter`.

## Pass 24, area A8 (server+client), 2026-12-10

- [x] unreserveChange (serverCLI.go ~160) zeroes ReservedBy when a
  reservation is abandoned, so after a lost release (ReservedBy still the
  owner X, X already out of ReleasedBy) an abandoned reservation by
  another runner drops X, and X's late real report gets ErrMustReserve:
  its real end state and RAM bump are lost (normally accepted via
  ackAlreadyReleased -> replaceLostEndState). Reviewer red
  (TestP24A8AbandonDropsLostOwner, scratch). Decision: an abandoned
  reservation gives back the previous ReservedBy too (carry it in
  runDetails, restore it in unreserveChange), since no new run began;
  amend spec C3 step 4 (which said to clear it) with a dated note.
  Red: TestNoHoldOwnerReportAfterLost "Given a job released as lost and
  then ready, whose next reservation by another runner is abandoned as
  its record failed" fails on HEAD with `you must Reserve() a Job before
  passing it to other methods`. Approach: runDetails carries reservedBy,
  which restoreRunDetailsLocked gives back, and unreserveChange no longer
  zeroes ReservedBy. RunnerReservation and the runner hold are not given
  back: the lost release already forgot the hold, and both matter only
  for a job in the run sub-queue, which every reservation sets afresh.
- [x] archiveOutcomeLocked's doc (running_dependent.go ~560) refers to
  the deleted Job.archiveOutcome, and store.go ~103 points back to it, so
  the outcome rules (a guard-kept job returns archiveRemovedLive with
  keepLive true; any other stops being live and the guards note it) are
  documented nowhere. Decision: restore develop's explanation on
  archiveOutcomeLocked, reworded for the log store.
  Approach (doc only, no red): archiveOutcomeLocked's doc restores
  develop's rules, deciding as write txID instead of in a bbolt
  transaction; archiveKeptLive's doc in store.go says when it applies and
  points to archiveOutcomeLocked for the guard-kept case.

  Pass 24 A7 and A8 items fixed: runDetails carries ReservedBy, restored
  on abandon (spec C3 amended); archiveOutcomeLocked doc restored;
  convertSample requires the delimiter. Mutants killed; farmgate
  runs/p24small test and race PASS. Accepted on the orchestrator's check.

## Pass 24, area A9 (cmd/tooling/docs), 2026-12-10

- [x] internal/config.go convRelativeToAbsPath and jobqueue/store.go
  cleanStorePath filepath.Clean absolute paths, so an absolute
  managerdbfile like /data/link/../wrdb (link -> /real/sub) becomes
  /data/wrdb where the kernel (and develop, which left absolute paths
  uncleaned) reaches /real/wrdb; a start then opens/restores/creates a
  store at the wrong path. Also affects the other converted paths (pid,
  log, upload dir, certs, token). Reviewer red
  (TestP24A9ConfigDotDotAfterLinkedDir, TestP24A9ResolveDotDotAfterLinkedDir,
  scratch). Decision: an absolute path holding a `..` element is never
  cleaned as text — only trailing (and doubled) separators are removed —
  in both places; paths without `..` are cleaned as now (pass 11's
  trailing-slash purpose). Amend the spec's Location amendment.
  - Red command: `go test -tags netgo --count 1 ./internal -run
    'TestConfig$'` and `go test -tags netgo --count 1 ./jobqueue -run
    TestStoreDBFileDotDotAfterLinkedDir` on HEAD with the new tests: FAIL.
    config_test.go line 728: ManagerDBFile `.../data/wrdb`, expected
    `.../data/link/../wrdb`; store_open_dirs_test.go line 263:
    ResolveDBFile gave `.../data/wrdb` (stat: no such file), line 272: the
    open made no `.../real/wrdb/VERSION`; line 283 (once the open passed):
    ExportStore said `.../data/link/../wrdb has no VERSION`; line 318 (once
    the config kept `..`, before the backup fix): a backup tick to
    `link/../bk/` failed `open .../data/bk/IDENTITY.tmp: no such file`, as
    makeDir made the kernel's `real/bk` but joins named the cleaned one.
  - Approach: `internal.CleanPath` (internal/utils.go) is filepath.Clean
    unless the path holds a `..` element (`internal.HoldsDotDot`); then
    only trailing and doubled separators are removed. convRelativeToAbsPath
    uses it for absolute paths (relative ones are still joined to the
    manager directory, which cleans them, as develop did); cleanStorePath
    uses it (S3 and "" untouched), so config, lock, `.upgrade` sidecar
    (Serve's, the converter's via configuredDBFile, and `wr manager
    status`'s read) share one spelling. As every store path is joined to
    dbFile, and joining cleans, resolveDBFile/ResolveDBFile now start from
    the path the kernel reaches (reachedDBFile: the directory's links
    followed by EvalSymlinks, last element kept; ENOENT through a missing
    directory, as before for link targets; reachedPath shared with
    linkedPath). A local backup directory holding `..` is worked on at the
    reached path, named as configured (localBackupTarget). checkStoreDir
    appends VERSION rather than joining it. Audit: other dbFile users are
    cmd/cloud.go (all via ResolveDBFile), cmd/root.go dbFileSize
    (EvalSymlinks), cmd/manager.go (CompactDBFileStats, ReadDBUpgradeStatus
    of config.ManagerDBFile); no other Clean of dbFile/dbBkFile. Spec
    Location amendment gains a 2026-12-10 note.
  - Tests: TestConfig's new `..` case (internal/config_test.go: value kept,
    names the kernel's file, trailing and doubled separators removed);
    TestStoreDBFileDotDotAfterLinkedDir (store_open_dirs_test.go:
    ResolveDBFile with and without a trailing slash; open makes the store
    and lock at `real/wrdb`, nothing at `data/wrdb`; export, read and
    compaction; backup tick and restore through `link/../bk/`). The
    trailing-slash tests (TestStoreDBFileTrailingSlash, TestConfig's
    absolute-path case) still pass.
- [x] run-demo.sh sets its EXIT trap only after the builds, so a failed
  or interrupted build leaves DEMO_DIR/base (~20MB) and bin, though the
  header says they are deleted whether it succeeded or failed, and the
  non-empty guard then refuses a rerun there. Decision: install the EXIT
  trap right after DEMO_DIR is created, before the builds.
  - Red: HEAD's script with a fake failing `go` first on PATH, a dummy
    FIXTURE and an empty scratch DEMO_DIR: rc=3, DEMO_DIR left holding
    base/ (20M) and bin/.
  - Approach: stop, clean and the EXIT trap now sit right after DEMO_DIR is
    made absolute, before the builds. stop returns at once when the side
    has no config yet (setup has not run, so no manager was started),
    rather than running a possibly missing binary with no config. Same
    check after: rc=3, DEMO_DIR empty; `bash -n` passes.

  Both fixed: internal.CleanPath keeps `..` paths (only separators
  trimmed) in config and cleanStorePath; the store and a local backup are
  then worked on at the path the kernel reaches (reachedDBFile,
  localBackupTarget; ENOENT through a missing dir); checkStoreDir appends
  VERSION. Demo EXIT trap set before the builds. Six mutants killed;
  farmgate runs/p24a9fix test and race PASS. Accepted on the
  orchestrator's check; pass 25 A5/A6/A9 review it fresh.

## Pass 25, area A5 (backup/compact/export), 2026-12-10

Areas A1-A4 of pass 25 were clean at 25ec20b4. A5 found three defects in
pass 24's `..` path changes, all reproduced with scratch red tests.

- [x] The dev wipe deletes `.bolt-pre-*` files beside the text-cleaned path
  when a `..` backup path cannot be reached. With dbBkFile
  `/data/missing/../bk` and `missing` absent, localBackupTarget keeps the
  `..` path; removeOwned -> boltPreSiblings takes `filepath.Dir`, which
  cleans it to `/data`, lists that and removes every `/data/bk.bolt-pre-*`
  (for example another manager's kept bbolt backup), though the kernel
  cannot reach `/data/missing/../bk.bolt-pre-*`. Never delete what wr did
  not write. Decision: boltPreSiblings takes the directory as the text
  before the last separator and appends each name, so ReadDir of
  `/data/missing/..` gets ENOENT (already "none").
  - Red: TestP25A5WipeBoltPreThroughMissingDir (wipeDevDB, dbBkFile
    `<root>/data/missing/../bk`, `<root>/data/bk.bolt-pre-v0.38.0` planted,
    openRestoring): "expected .../data/bk.bolt-pre-v0.38.0 to exist: lstat
    ...: no such file or directory".
  - Approach: boltPreSiblings takes its directory with `internal.DirOf`
    (internal/utils.go: filepath.Dir unless the path holds `..`, else the
    text before the last element) and names each sibling with pathUnder
    (jobqueue/store_fsutil.go: appends), so ReadDir of `data/missing/..`
    gets ENOENT and nothing is removed. Found while auditing: the `.upgrade`
    sidecar's temporary file (internal/db_upgrade_status.go) was made in
    filepath.Dir of `<db>.upgrade`, the text-cleaned directory, not the one
    the kernel reaches (an I/O site, also on develop); it now uses DirOf.
  - Tests: TestStoreDevWipeDotDotThroughMissingDir
    (jobqueue/store_open_dirs_test.go: the wiping open succeeds and keeps
    `data/bk.bolt-pre-v0.38.0`); TestDBUpgradeStatusDotDotAfterLinkedDir
    (internal/db_upgrade_status_test.go: with the link's directory
    unwritable, a status is written and read at `real/wrdb.upgrade`; red on
    HEAD with `create temporary database upgrade status: open
    .../data/wrdb.upgrade.tmp.N: permission denied`).
- [x] Errors that name store files as configured clean a `..` as text, so
  they name a file the kernel does not reach: namedUnder's
  `filepath.Join(name, rel)` turns `/data/link/../wrdb` + `VERSION` into
  `/data/wrdb/VERSION` (neither the configured nor the real path). Same
  pattern at store_backup_tick.go `filepath.Join(name, recoveryCutsFile)` /
  `mergedSegmentsFile`, `checkpointPath(s.name, ...)` message uses, and
  store_open.go / store_checkpoint.go / store_backlog.go /
  store_recover.go (`wal.SegmentPath(s.name, ...)`) message sites, and
  store_restore.go's `filepath.Dir(cfg.configuredDBFile)` "where" text.
  Errors name dbFile as configured. Decision: one helper that appends
  (`name + sep + rel`) for every message path built under the configured
  name; behaviour unchanged.
  - Red: TestP25A5NamedUnderDotDot ("Expected 'open /data/wrdb/VERSION:
    permission denied' to contain substring '/data/link/../wrdb/VERSION'");
    TestP25A5OpenRefusalNamesDotDot (store via `data/link/../wrdb`, VERSION
    a directory): refusal names `.../data/wrdb/VERSION`.
  - Approach: pathUnder(name, rel) (jobqueue/store_fsutil.go) appends rel
    to name ("." is name itself; an empty name gives rel, as Join did).
    namedUnder and every message path built under the configured name use
    it: store_open.go (taken names, VERSION, IDENTITY), store_backup_tick.go
    (recovery-cuts and merged-segments files, checkpoint), store_backup.go,
    store_backlog.go and store_checkpoint.go (`checkpointPath("", n)` under
    s.name), store_recover.go (`wal.SegmentPath("", n)` under s.name). The
    free-space "where" text takes `internal.DirOf` of the configured name
    (store_restore.go, and store_convert.go's checkRoom, the same pattern).
    I/O paths are unchanged.
  - Tests: TestStoreDBFileDotDotAfterLinkedDir
    (jobqueue/store_open_dirs_test.go), with a store at the reached path
    and no backup: an unreadable VERSION, a VERSION or IDENTITY holding
    junk, and a VERSION that is a directory each fail the open naming
    `<db as configured>/<file>` and never `data/wrdb`.
- [x] reachedPath refuses a link target with `..` and a trailing slash
  whose last element is missing (`sub/../wrdb/`, `sub` present): base is
  empty, so the missing `wrdb` lands in dir, EvalSymlinks gets ENOENT and
  the `..` makes it ENOENT, though `mkdir sub/../wrdb/` succeeds and
  `sub/wrdb/` works. Decision: trim trailing separators (not a lone "/")
  before splitting.
  - Red: TestP25A5LinkTrailingSlashDotDot (dbFile a symlink to
    `sub/../wrdb/`): resolved "" err "open .../queue.db: no such file or
    directory", while `sub/wrdb/` resolves and opens.
  - Approach: reachedPath trims trailing separators (unless that leaves
    nothing) before splitting, so the missing last element is left
    unresolved, as without the slash.
  - Tests: TestStoreOpenSymlinkedDBFile (jobqueue/store_open_test.go)
    "Given a db file that is a relative symbolic link to sub/../wrdb/":
    ResolveDBFile gives `<dir>/wrdb` and an open makes the store there,
    keeping the link.
- Verified (all three): mutants killed: boltPreSiblings back to
  filepath.Dir/Join, or Dir alone (TestStoreDevWipeDotDotThroughMissingDir);
  namedUnder back to Join, and each store_open.go message site (taken
  names, VERSION, IDENTITY) back to Join (TestStoreDBFileDotDotAfterLinkedDir);
  reachedPath without the trim (TestStoreOpenSymlinkedDBFile); the sidecar
  back to filepath.Dir (TestDBUpgradeStatusDotDotAfterLinkedDir). go vet
  clean on all five tag sets; make lint 0 issues three times with fresh
  caches; farmgate runs/p25a5fix test PASS (1460 passed) and race PASS
  (1460 passed).

  All three fixed in de6cf7a6 (internal.DirOf, pathUnder; plus the
  `.upgrade` sidecar temp dir, found while auditing). Seven mutants
  killed; farmgate runs/p25a5fix test and race PASS. Accepted on the
  orchestrator's check; pass 26 reviews it fresh.

## Pass 25, area A7 (convert+glue), 2026-12-10

A6 was clean at 90c2ac82. A7 found one defect from 25ec20b4.

- [x] A dbFile with `..` and a trailing `.` or `..` element gets its lock
  inside the store, so two managers can open the same store. CleanPath
  keeps `.` and `..` elements once a path holds `..`, and the lock is
  `configuredDBFile + ".lock"`: `/data/link/../wrdb/.` locks
  `/data/link/../wrdb/..lock` (inside the store) and `/real/wrdb/x/..`
  locks `/real/wrdb/x/...lock`, while both open the store at `/real/wrdb`,
  which a manager configured as `/real/wrdb` locks at `/real/wrdb.lock`.
  The `.upgrade` sidecar, checkRoom's DirOf "where" text and config's
  convRelativeToAbsPath share the gap. Decision (contrived configs, but a
  silent double open): CleanPath also drops `.` elements, as the kernel
  and filepath.Clean do; for a path whose last element is `..`, the lock
  and sidecars are taken beside the path the kernel reaches (reachedPath,
  which holds no `..`), not beside the configured text; messages keep
  naming dbFile as configured.
  - Red: TestP25A7DotDotTrailingDotLocksApart / TestP25A7DotDotLastLocksApart
    (scratch): "second open err: <nil> ... a second manager opened the
    store another holds open (lock .../data/link/../wrdb/..lock)".
  - Approach: internal.CleanPath (internal/utils.go) also drops `.`
    elements of a path holding `..`. New internal.SidecarBase gives the
    path that names are appended to: the path itself without `..`; else
    CleanPath's form, or, when its last element is `..`, the path the
    kernel reaches (EvalSymlinks; on failure the cleaned text, so the I/O
    fails as the kernel fails it). takeStoreLock (jobqueue/store_open.go)
    and internal.DBUpgradeStatusPath (Serve's, the converter's, restore's
    and `wr manager status`'s `.upgrade`) use it, so the lock of
    `real/wrdb/x/..` is `real/wrdb.lock`. internal.DirOf works on
    CleanPath's form and adds a `..` after a last `..`, so checkRoom's and
    restore's free-space "where" text name the store's directory. Messages
    still name dbFile as configured. Audit: every other append (`.corrupt`,
    `.restoring`, `.converting`, `.sync`, `.bolt-pre-*`, cloud `.old`) is
    made to the resolved dbFile or reached backup path, which holds no
    `..`; mayFollowLink's `.corrupt` check runs only for a link, which a
    path ending `..` never reaches; config's convRelativeToAbsPath keeps
    CleanPath (doc updated).
  - Red: `go test -tags netgo --count 1 ./internal -run
    'TestDotDotPaths|TestDBUpgradeStatusDotDotLast'` and `./jobqueue -run
    TestStoreDBFileDotDotAfterLinkedDir` on HEAD with the new tests (a
    SidecarBase stub returning its path): internal/utils_test.go "Expected
    the container NOT to contain: '.'", DirOf not the store's directory,
    SidecarBase base "." not "wrdb"; db_upgrade_status_test.go "stat
    .../wrdb.upgrade: no such file or directory"; store_open_dirs_test.go
    the second open's error nil, not ErrDBLocked.
  - Tests: TestDotDotPaths (internal/utils_test.go: five spellings
    reaching a store, through a link and with trailing `.`/`..`; CleanPath
    keeps `..`, drops `.` and names the store; DirOf names its directory;
    SidecarBase names it with its own last element; a path without `..`
    unchanged); TestDBUpgradeStatusDotDotLast
    (internal/db_upgrade_status_test.go: a status written for `wrdb/x/..`
    and `wrdb/x/../.` is read for `wrdb`, nothing made in the store);
    TestStoreDBFileDotDotAfterLinkedDir (jobqueue/store_open_dirs_test.go:
    with a store held open at `real/wrdb`, an open, compaction, export and
    read as `link/../wrdb/.`, `real/wrdb/x/..` and `link/../wrdb/x/..` each
    fail with ErrDBLocked and add nothing to the store).

  Fixed in fbe66359 (CleanPath drops `.`; internal.SidecarBase places the
  lock and `.upgrade` beside the reached store for a trailing `..`).
  Five mutants killed; farmgate runs/p25a7fix test and race PASS.
  Accepted on the orchestrator's check; pass 26 reviews it fresh.

## Pass 25, area A9 (cmd/tooling/docs), 2026-12-10

A8 was clean at a3cfeba7. A9 found one defect in fbe66359's SidecarBase.

- [x] SidecarBase puts the lock and the `.upgrade` sidecar inside the store
  when the store path is `.`, `./`, or a relative path ending in `..`
  (`x/..`): `.` has no `..` so it comes back as `.` (lock `..lock` in the
  store), and EvalSymlinks of `x/..` returns `.` likewise; `..` gives
  `...lock` in the cwd. A manager holding the store by its absolute path
  locks `<store>.lock`, so a second open, compaction, export or read goes
  ahead (the red test wrote new wal files into the held store). wr's own
  config makes managerdbfile absolute, but the Go API (Serve's DBFile,
  ExportStore, ReadStore, CompactDBFileStats) and developers/soak/dbstart
  take it as given. Decision: SidecarBase treats any path whose cleaned
  last element is `.` or `..` (with or without another `..`) by working
  from the absolute path the kernel reaches (cwd prefixed by appending,
  not cleaning, then EvalSymlinks; on error the cleaned absolute text), so
  `.` locks `<parent>/<store>.lock`. Other relative paths are unchanged
  (`queue.db` already locks `queue.db.lock` beside it).
  - Red: TestP25A9RelativeDotLocksInStore (jobqueue scratch; holder open,
    cwd = store, dbFile `.`, `x/..`, `./`): "ReadStore err=<nil>
    ExportStore err=<nil> open err=<nil>; store now holds [..lock ...]";
    TestP25A9SidecarBaseRelativeDot (internal): DBUpgradeStatusPath(".")
    = "..upgrade", inside the store.
  - Approach: internal.SidecarBase (internal/utils.go) takes any path whose
    last element, as CleanPath gives it, is `.` or `..` (with or without
    another `..`) to the absolute path the kernel reaches (new
    reachedAbsPath: a relative path appended to the working directory, not
    cleaned as text, then EvalSymlinks; on error the absolute text as
    CleanPath gives it). Other paths are unchanged (`queue.db` keeps
    `queue.db.lock`; `""` stays `""`). takeStoreLock and
    DBUpgradeStatusPath pick it up unchanged; the lockStore and
    cleanStorePath docs (jobqueue/store_open.go, jobqueue/store.go) now say
    "`.` or `..`".
  - Red: `go test -tags netgo --count 1 ./internal -run
    TestDBUpgradeStatusRelativeDotLast` on HEAD: "Expected:
    \".../001/wrdb.upgrade\" Actual: \"..upgrade\""; `./jobqueue -run
    TestStoreDBFileRelativeDotLast`: the open as `.` succeeded ("recovering:
    opened database db=.") and its error was nil, not ErrDBLocked.
  - Tests: TestStoreDBFileRelativeDotLast
    (jobqueue/store_open_dirs_test.go: a store held open at its absolute
    path, cwd = the store; an open, compaction, export and read as `.`,
    `./` and `x/..` each fail with ErrDBLocked and add nothing to the store
    or `x`); TestDBUpgradeStatusRelativeDotLast
    (internal/db_upgrade_status_test.go: with cwd = the store,
    DBUpgradeStatusPath of `.`, `./`, `x/..`, `x/../.` is
    `<parent>/wrdb.upgrade`); TestDotDotPaths (internal/utils_test.go:
    relative `link/../wrdb/.`, `link/../wrdb/x/..`, `link/../wrdb/x/../.`
    from beside the link give a base naming the store with last element
    `wrdb`, pinning the append-not-clean; `queue.db` and `""` are their own
    SidecarBase).

  Fixed in aa7cb90f (SidecarBase resolves any path ending in `.` or `..`
  to the absolute path the kernel reaches). Five mutants killed (M6
  equivalent); farmgate runs/p25a9fix test and race PASS. Accepted on the
  orchestrator's check; pass 26 reviews it fresh.

## Pass 26, area A5 (backup/compact/export), 2026-12-10

A1-A4 of pass 26 were clean at 7ff5ac9d. A5 found two more `..` gaps.

- [x] A local backup whose `..` path is unreachable at open is shipped
  where the kernel does not lead once its directory appears. With
  dbBkFile `/data/link/../bk` and `link`'s target missing at open,
  localBackupTarget falls back to the configured text; form, makeDir and
  list use it raw (kernel-resolved), but put, remove, download and
  readStart `filepath.Join(t.path, name)`, cleaning the `..` as text. When
  the target appears, makeDir creates the reached `bk` but every file goes
  to `/data/bk` (overwriting another manager's backup there), the tick
  reports success, and a restore finds the reached backup empty and starts
  an empty db. makeDir/moveAside also fsync `filepath.Dir(t.path)`, and
  readDir's message Joins. Decision: every path under t.path in dirTarget
  is built by appending (pathUnder), and the fsynced parents use
  internal.DirOf, so the kernel resolves the `..` on every call.
  - Red: TestP26A5BackupDotDotLinkTargetAppearsLater (scratch): "tick err:
    <nil>; lexical .../data/bk holds [00000001.wal.0000000000000000
    IDENTITY VERSION backup-mark]; reached .../mnt/bk holds []; restore
    ... created new empty db file".
  - Red: `go test -tags netgo --count 1 ./jobqueue -run
    TestStoreDBFileDotDotAfterLinkedDir` on HEAD with the new tests: FAIL,
    `expected .../mnt/bk/VERSION to exist` (the tick wrote to `data/bk`),
    and the taken-name refusal named `.../data/bk/VERSION`, not
    `.../data/link/../bk/VERSION`.
  - Approach: every path dirTarget builds under t.path appends with
    pathUnder (jobqueue/store_backup.go: readDir's message, put, remove,
    download, readStart), and makeDir and moveAside fsync
    `internal.DirOf(t.path)`, so the kernel resolves the `..` on each
    call. Audit of what dirTarget reaches: holdsNoData (list's empty
    subdirectory check) and isStoreWrittenIn/ownedIn
    (jobqueue/store_content.go) and removeJudged (jobqueue/store_wipe.go)
    joined names under the backup path too; they now append. Paths
    without `..` behave as before.
  - Tests: TestStoreDBFileDotDotAfterLinkedDir
    (jobqueue/store_open_dirs_test.go) "Given a backup directory going up
    out of a link whose target is missing at open, beside a directory of
    the name it cleans to as text": once the target appears, ticks (with an
    empty subdirectory in the backup, and two checkpoints so the older is
    removed) ship to and remove from `mnt/bk` only, a file planted in
    `data/bk` under the old checkpoint's name is kept, and a restore
    through the configured path succeeds; a directory at `mnt/bk/VERSION`
    makes the tick fail with errBackupNameTaken naming
    `<dbBkFile as configured>/VERSION`.
- [x] A relative dbFile of `.`, `x/..` or `..` (Go API only) resolves to
  `.`/`..`, so `.restoring`, `.corrupt`, `.sync` and wipe leftovers are
  named inside the store or the cwd: a restore of `.` builds `..restoring`
  inside the store and fails every start with "rename . ..corrupt: device
  or resource busy", where the same store by its absolute path restores.
  Develop could not open a `.` dbFile at all (EISDIR). Decision:
  resolveDBFile returns an absolute path for a relative dbFile (the cwd
  prefixed by appending, then reached as now), so every dbFile+suffix name
  is beside the store, consistent with SidecarBase.
  - Red: TestP26A5RelativeDotRestore (scratch): ".: err=store is corrupt:
    ./VERSION starts "999\n" ... rename . ..corrupt: device or resource
    busy; store now holds [..restoring ...]".
  - Red: `go test -tags netgo --count 1 ./jobqueue -run
    TestStoreDBFileRelativeDotLast` on HEAD with the new tests: FAIL,
    ResolveDBFile(".") gave `.`, not the store's absolute path, and the
    opens as `.` and `./` failed (`store is corrupt: ./VERSION starts
    "999\n" ...`) instead of restoring.
  - Approach: reachedDBFile (jobqueue/store_symlink.go), shared by
    resolveDBFile and ResolveDBFile, first makes a relative dbFile
    absolute with absDBFile: the working directory, a separator and
    dbFile, as internal.CleanPath gives it (so `.` elements go, and a
    `..` is kept for reachedPath to resolve as the kernel does), then
    reaches it as before. Errors still name dbFile as configured. The
    lock agrees: SidecarBase keeps `queue.db` (the same file as
    `<cwd>/queue.db`) and, for a last `.` or `..`, gives the reached
    absolute store, whose `.lock` is the file beside the absolute path
    resolveDBFile gives (links in its directory reach the same place).
  - Tests: TestStoreDBFileRelativeDotLast
    (jobqueue/store_open_dirs_test.go): ResolveDBFile of `.`, `./`,
    `x/..`, `x/../.` (cwd the store) and `..` (cwd `x` in it) is the
    store's absolute path; a damaged store with a backup opened as `.` and
    `./` is restored, the message naming `.`, nothing left in the store,
    and its parent holding only the store, backup and lock, as for an
    absolute open. TestStoreDBFileDotDotAfterLinkedDir: a relative
    `data/link/../wrdb` resolves to an absolute path at `real/wrdb`.
- Verified (both): mutants killed: put, readDir's message, remove and
  readStart back to filepath.Join, and holdsNoData back to Join
  (TestStoreDBFileDotDotAfterLinkedDir); absDBFile returning dbFile
  unchanged (TestStoreDBFileRelativeDotLast); absDBFile as
  filepath.Join(wd, dbFile) (TestStoreDBFileDotDotAfterLinkedDir).
  Survivors, unobservable: makeDir's and moveAside's fsynced parent
  (DirOf and Dir both name existing directories); a dirTarget's download
  (only a restore uses it), removeJudged and isStoreWrittenIn (a wipe's),
  all reached only at open, where an unreachable `..` backup fails its
  stat or ReadDir first.
  go vet clean on all five tag sets; make lint 0 issues three times with
  fresh caches; local `./jobqueue -run
  'TestStore|TestLogStore|TestBolt|Symlink|Link|Backup|Export|Compact'`
  and `./cmd -run 'Cloud'` pass; farmgate runs/p26a5fix test PASS (1464
  passed) and race PASS (1464 passed).

  Both fixed in b82425ec (dirTarget and the content/wipe helpers it
  reaches append under the backup path; reachedDBFile makes a relative
  dbFile absolute via absDBFile). Seven mutants killed, five survivors
  unobservable as explained in the item notes; farmgate runs/p26a5fix test
  and race PASS. Accepted on the orchestrator's check; pass 27 reviews it
  fresh.

## Pass 26, area A6 (open/record/stats), 2026-12-10

- [x] mayFollowLink builds the `.corrupt` it refuses from the configured
  dbFile, not the path being followed (store_symlink.go:171-172). Opened as
  `.` from a cwd whose `$PWD` is a link to the store (Go API), absDBFile
  gives the link, but the check looks at `..corrupt` inside the store, so
  a set-aside `.corrupt` beside the link is ignored and a new empty store
  is made (spec 2d.1 refuses it for the absolute spelling); an entry named
  `..corrupt` in the store would refuse spuriously. Decision: check
  `path + storeCorruptSuffix` for the path being followed; the message
  still names the `.corrupt` as configured where that names the same file
  (else the checked path).
  - Red: TestP26A6DotFromLinkedCwdSkipsCorruptRefusal (scratch): "open as
    . err=<nil> msg="created new empty db file ."; target holds
    [00000001.wal IDENTITY VERSION]" while the absolute spelling wraps
    errCorruptBesideDBFile.
  - Approach: mayFollowLink now takes the path followDBFileLinks follows
    and refuses via refuseCorruptBesideLink in jobqueue/store_symlink.go,
    which checks `path + storeCorruptSuffix`; it names the configured
    `dbFile + storeCorruptSuffix` when that, made absolute as absDBFile
    makes it, is the same path (sameAbsPath), else the checked path.
  - Tests: TestStoreOpenCorruptBesideLinkedWorkingDir in
    jobqueue/store_open_dirs_test.go (absolute control; relative
    `queue.db` named as configured; `.` from a cwd whose `$PWD` is the
    link refused naming the checked path, target left empty; a store
    holding `..corrupt` opened as `.` through the link opens). Red on HEAD
    at the `.` refusal and the `..corrupt` open; mutants (no refusal,
    HEAD's configured-path check, always checked name, always configured
    name) each fail it.

  Fixed in c8a6c168 (refuseCorruptBesideLink checks the `.corrupt` beside
  the path being followed). Four mutants killed; farmgate runs/p26a6fix
  race PASS, test failed once only on client
  TestSchedulerGetSchedulerAlertsAcrossManagerRestart (401 across a
  restart: delivery-queue row 22, pre-existing with a load-matched A/B),
  rerun runs/p26a6fix-r2 test PASS. Accepted on the orchestrator's check;
  pass 27 reviews it fresh.

## Pass 26, area A7 (convert+glue), 2026-12-10

- [x] Since b82425ec made a relative dbFile absolute, checkFreeSpaceFor's
  "where" text adds "(on <cwd>)" for a relative dbFile with no link
  (Go API only): `converting queue.db needs 32768 bytes free in . (on
  /tmp/.../001)`; the spec (pass 7 A5 amendment) and its doc add it only
  when a link leads elsewhere. Same call in store_restore.go:905.
  Decision: add "(on dir)" only when the configured dir, made absolute as
  absDBFile does, is not dir (sameAbsPath), at both sites.
  - Red: TestP26A7RelativeFreeSpaceWhere (scratch; cwd holds a bbolt
    queue.db, storeFreeSpaceHook 1, openStore dbFile "queue.db"): message
    has "in . (on /tmp/...)"; with absDBFile stubbed to identity it reads
    "in ., which has 1".
  - Approach: checkFreeSpaceFor (`jobqueue/store_convert.go`) adds
    "(on dir)" only when `!sameAbsPath(configuredDir, dir)`; the convert
    and restore (`jobqueue/store_restore.go`) sites share it. A `..`
    configured dir keeps its `..` and, as absDBFile keeps the `..`, still
    adds "(on <reached dir>)".
  - Tests: TestStoreFreeSpaceWhereRelativeDBFile
    (`jobqueue/store_convert_test.go`): relative bbolt db file "in .,
    which has 1" (red on HEAD), relative link "in . (on <target dir>)",
    "../queue.db" "in .. (on <reached>)", production restore of a bbolt
    backup to a relative db file "in ., which has 1" (red on HEAD).

## Pass 26, area A9 (cmd/tooling/docs), 2026-12-10

A8 had no findings (its files unchanged since a3cfeba7).

- [x] SidecarBase returns an uncleaned path without `..` as given, so
  `DBUpgradeStatusPath("/x/wrdb/")` is `/x/wrdb/.upgrade` and `"/x/wrdb/."`
  gives `/x/wrdb/..upgrade`, inside the store, against its own doc. No
  production caller reaches it (all clean first), but it is a cheap
  contract fix. Decision: return the cleaned path (filepath.Clean of a
  plain name is unchanged), folding the HoldsDotDot branch into it.
  - Red: TestP26A9 (scratch internal test): "DBUpgradeStatusPath(
    ".../wrdb/") = ".../wrdb/.upgrade", inside the store".
  - Approach: SidecarBase (`internal/utils.go`) returns path as CleanPath
    gives it whenever its last element is a name, folding the HoldsDotDot
    branch in; doc updated with the "/x/wrdb/" examples.
  - Tests: TestDBUpgradeStatusPathCleaned
    (`internal/db_upgrade_status_test.go`): "/x/wrdb/", "/x/wrdb/.",
    "/x/wrdb//", "/x/./wrdb" give "/x/wrdb.upgrade", "queue.db" gives
    "queue.db.upgrade" (red on HEAD); TestDotDotPaths
    (`internal/utils_test.go`) now expects a path without ".." to be its
    own SidecarBase cleaned (red on HEAD).

  Both fixed in 3fb1cd53 (checkFreeSpaceFor compares with sameAbsPath;
  SidecarBase returns the cleaned path). A configured dir holding `..`
  still adds "(on <reached dir>)", as the text differs from the directory
  measured; kept deliberately (pinned by the test). Six mutants killed;
  farmgate runs/p26a79fix test and race PASS. Accepted on the
  orchestrator's check; pass 27 reviews it fresh.

## Pass 27, area A5 (backup/compact/export), 2026-12-10

A1-A4 of pass 27 were clean at 4dd124fe.

- [x] A dev wipe with a local backup path of `.` or `x/..` (Go API, relative)
  removes a file inside the backup that no store writes: localBackupTarget
  leaves `.` as given (and reachedPath gives `.` for `x/..`), so
  boltPreSiblings lists the backup itself for `..bolt-pre-*` and
  removeOwned deletes such an entry, while storeFilesRemoval logs it as
  kept. Never delete what wr didn't write. Decision: localBackupTarget
  makes a relative backup path whose cleaned last element is `.` or `..`
  absolute at the path the kernel reaches (as SidecarBase does), keeping
  the configured name for messages.
  - Red: TestP27A5WipeDotBackupRemovesInside (scratch; store backup in
    `bk` with `bk/..bolt-pre-x` planted, wipeDevDB, cwd `bk`, dbBkFile
    `.`): "the wipe removed .../bk/..bolt-pre-x, a file no store writes
    inside the backup"; the absolute spelling keeps it.
  - Approach: localBackupTarget (`jobqueue/store_backup.go`) gives a
    relative dbBkFile whose SidecarBase is absolute (its cleaned last
    element is `.` or `..`) that absolute path the kernel reaches, with
    the configured name kept for messages; other paths are unchanged.
  - Tests: TestStoreDevWipeRelativeDotLastBackup
    (`jobqueue/store_open_dirs_test.go`): for `.`, `./` and `x/..` from
    the backup directory, a wiping open keeps a planted
    `..bolt-pre-v0.38.0` inside it, and a tick then backs up into it
    (red on HEAD for all three).

  Not changed: absDBFile making a plain relative dbFile absolute fails
  with ENAMETOOLONG when the cwd's absolute path exceeds PATH_MAX (Go API
  only, contrived); recorded in the settled list.

  Fixed in fd55a75b (localBackupTarget works on SidecarBase's reached
  absolute path for a relative backup path ending `.` or `..`). Three
  mutants killed; farmgate runs/p27a5fix test and race PASS. Accepted on
  the orchestrator's check; pass 28 reviews it fresh.

## Pass 27, area A7 (convert+glue), 2026-12-10

A6 was clean at 1d2c9ecd.

- [x] jobqueue/depgranularity_startup_test.go:1328-1329's comment says the
  mismatched keypair "fails in prepareListener, which is after initDB";
  initDB was deleted with db.go. Decision: "after openStore" (Serve opens
  the store, then the startup reporter, then prepareListener). Comment
  only; batched with the next fix.

## Pass 27, area A9 (cmd/tooling/docs), 2026-12-10

A8 was clean (full diff review) at 72b0723b.

- [x] developers/soak/README.md says `make test` runs nothing from that
  directory, but `make test`/`make race` run `dbstart/`'s tests (as
  DEVELOPERS.md and developers/README.md already say). Decision: say so.
  Both comment/doc items fixed on the orchestrator's check; farmgate runs/p27a79doc test and race PASS.

## Pass 28, 2026-12-10: CLEAN (spec-aware clean pass 1 of 2)

All nine areas clean at 6de743f3 (A8 and A9 full diff reviews).

## Pass 29, 2026-12-10: CLEAN (spec-aware clean pass 2 of 2)

All nine areas clean at 1e489e25, each checked against its spec sections
(A8 and A9 full diff reviews). The spec-aware review is complete; the
spec-free passes (code quality and usability) follow.

## Spec-free pass 1, area A5 (backup/compact/export), 2026-12-10

Spec-free pass 1 areas A1-A4 were clean at 239d9b6f (below-the-bar notes
added to the settled list).

- [x] A self-contained tar (`wr manager backup -p`) at managerdbbkfile
  restores the store, but every tick then refuses it with "not a store
  backup, self-contained backup or bbolt file: backup file ... is not a
  bbolt file, so it has been left in place" (dirTarget.moveAside, and the
  S3 uploadBolt twin), which misdescribes it and gives no advice; the tick
  fails before shipping, so local wal files are never deleted while the
  tar stays. Decision: keep leaving it in place (never overwrite a backup
  the operator put there), but refuse accurately: name it a self-contained
  backup wr does not back up into, and tell the operator to move it aside
  so backups resume and wal files are freed. Note it in CHANGELOG.
  - Red: TestS1A5TarAtBackupLocation (scratch): tick error "...is not a
    bbolt file, so it has been left in place"; wal files 3 -> 8 over 5
    ticks.
  - Approach: `dirTarget.moveAside` and the S3 `uploadBolt` share
    `notBoltBackupError` (`jobqueue/store_backup.go`), which checks the
    non-bbolt file with `hasTarMagic`: a tar is left in place with an error
    wrapping the new `errBackupSelfContained`, naming it a self-contained
    backup wr restores from but does not back up into, and saying to move
    it aside to let backups resume and free the local wal files kept for
    them; any other file keeps the `errNotABackup` "not a bbolt file"
    error. CHANGELOG.md bullet under Changed; dated spec amendment in
    `.docs/customdb/spec.md` (old-backup bullet), which had said every
    non-bbolt one-file backup wraps `errNotABackup`.
  - Tests: `jobqueue/store_backup_tick_test.go`
    TestLogStoreIncrementalBackupOfConverted, "its self-contained backup at
    a local db_bk" (two ticks) and "at an S3 db_bk": each tick wraps
    `errBackupSelfContained`, names the file, says "move it aside", not
    "not a bbolt file", and leaves the file byte-identical.
- [x] Tick warnings log file numbers in decimal (backupSegmentsKeptLogMsg
  `segments=[26]`, backupStartedAgainLogMsg `first_wal_file=27`,
  backupCheckpointKeptLogMsg's file fields; also store_recover.go's
  walFoldedRewoundLogMsg) while the files are named in 8-digit hex, and
  dirTarget.describe() calls a backup directory a "backup file". Decision:
  log the file names (or `%08x`) the operator must find, and describe a
  directory backup as "backup directory".
  - Red: TestS1A5LogNumbersHex (scratch): `segments=[26]` with no
    `0000001a`.
  - Approach: backupSegmentsKeptLogMsg, backupStartedAgainLogMsg and
    backupCheckpointKeptLogMsg (`jobqueue/store_backup_tick.go`) and
    walFoldedRewoundLogMsg (`jobqueue/store_recover.go`) log names from
    `histSegmentPath("", n)`, `wal.SegmentPath("", n)` and
    `checkpointPath("", n)`. `dirTarget.describe()` says "backup
    directory <location>" when `form()` finds a directory, else "backup
    file <location>"; the corrupt-restore message
    (`jobqueue/store_restore.go`) now uses `describe()` too instead of a
    hard-coded "backup file <location>", so a directory restore says
    "from backup directory" and an S3 one "from s3 backup file". Pinned
    restore-message expectations for directory and S3 backups updated in
    `jobqueue/store_open_test.go` and `jobqueue/store_open_dirs_test.go`
    (one-file backups keep "backup file"); dated spec amendment in E2 and
    acceptance tests 16 and 20 reworded.
  - Tests: `jobqueue/store_backup_tick_test.go`
    TestLogStoreIncrementalBackupWarningsNameFiles (numbers 0x1a-0x1d, so
    decimal or `%08d` fails) asserts "backup directory <path>", no "backup
    file", and each file name; `jobqueue/store_recover_test.go`
    TestLogStoreRecoverWALCutBeforeFolded asserts `from_file=` and
    `to_file=` name the wal file.

  Both fixed in dd50d5a0 (errBackupSelfContained with move-aside advice;
  warnings log file names; dirTarget.describe says "backup directory",
  also used by the corrupt-restore message; spec E2 and old-backup
  amendments; CHANGELOG). Twelve mutants killed; farmgate runs/s1a5fix
  test and race PASS. Accepted on the orchestrator's check; spec-free
  pass 2 reviews it fresh.

## Spec-free pass 1, area A6 (open/record/stats), 2026-12-10

- [x] Three released manager-log lines are gone without a CHANGELOG note:
  the periodic "archive fold" line (its own doc called it the contract
  operators grep for) and the two "reservation ... not yet recorded on
  disk" warnings; they are replaced by "db writer" (writer=log/fold), "add
  wait" and "reservation wait" lines, with a breach counted as notDurable.
  developers/soak/latency.py still parses `msg="archive fold"`, so its
  archives/min figure silently vanishes. Decision: add a Changed bullet
  naming the old and new lines; update latency.py to the new line.
  - Approach: CHANGELOG.md bullet at the end of Unreleased Changed: the
    "archive fold" line is replaced by "db writer" lines (`writer=log`,
    `writer=fold`), "add wait" and "reservation wait"; the two released
    warnings ("reservation not yet recorded on disk" from
    `jobqueue/serverCLI.go` and "reservation handed out before it was
    recorded on disk" from `jobqueue/db.go`, both v0.39.0) are gone, as a
    job is handed out only once its reservation is recorded, a breach
    counted as `notDurable`. `developers/soak/latency.py` now reads the
    `writer=fold` line's `items` over its `interval` as folded records per
    minute, its header saying those records are completions plus their
    lookups, samples and removed deps, so they track the archive rate but
    read higher.
  - Tests: none in Go (no product behaviour changed). latency.py run on a
    synthetic manager.log (a 1m fold line with items=4239, a 30s one with
    items=600, a log-writer line and an old "archive fold" line) printed
    "folded records/min over 2 intervals with a fold: mean=2720 p50=4239
    ... max=4239", ignoring the other lines.
- [x] writerStats' lock fields (meanLock/maxLock, lockNanos, the `asked`
  parameter) are always 0: the folder, the only user, calls
  `observe(items, began, began)`; the header comment calls them
  meaningful, tests only cover hand-built values, and a gate write-up
  (phase2-gate-2g6.md) drew a conclusion from the 0. Decision: drop the
  lock fields from writerStats and the fold line (`observe(items,
  begun)`), update the comment and tests; note in the 2g6 write-up that
  the field was always 0.
  - Red: the updated `jobqueue/store_stats_test.go` failed to build
    against `observe(items int, asked, begun time.Time)`.
  - Approach: `writerStats` and `writerSummary` (`jobqueue/store_stats.go`)
    lose `lockNanos` and `maxLock`, `observe` becomes `observe(items,
    begun)` and the fold line loses `meanLock`/`maxLock`; its one caller
    (`jobqueue/store_seal.go`) and the header comment updated. No parser
    or doc in `developers/` or DEVELOPERS.md read those fields. Dated note
    in `.docs/customdb/results/phase2-gate-2g6.md` that `maxLock` was
    always 0 by construction, so only the dumps support its no-lock
    conclusion.
  - Tests: `jobqueue/store_stats_test.go` TestStoreStatsReport asserts
    the fold line carries txs, items and holds and no `Lock` field;
    TestWriterStats and TestStatsSplitByTakeAreKept keep their item, hold
    and split-take expectations without the lock values.

  Both fixed in 21c347ff (writerStats lock fields dropped; CHANGELOG
  bullet for the replaced log lines; latency.py reads the fold "db writer"
  line; 2g6 note). Farmgate runs/s1a6fix test and race PASS. Accepted on
  the orchestrator's check; spec-free pass 2 reviews it fresh.

## Spec-free pass 1, area A7 (convert+glue), 2026-12-10

- [x] A conversion that fails mid-build with an error `failed` passes
  through (a write error such as ENOSPC, or errConvertPanicked) returns
  the bare cause: nothing says the bbolt file is kept at
  `<db>.bolt-pre-<v>`, that starting again resumes, or how to back out;
  every sibling refusal gives advice, and a panic recurs on every start.
  Decision: wrap such errors with the state and advice ("the bbolt file is
  kept at <pre> and the conversion in <converting>; start wr again to
  resume, or to keep using the bbolt file rename <pre> back to <name> and
  remove <converting>"), errors.Is kept.
  - Red: TestS1A7ResumableBuildFailureAdvice (scratch): "write
    .../queue.db.converting/00000001.hist: no space left on device" and
    "the database conversion panicked: a conversion bug" do not name
    queue.db.bolt-pre-dev.
  - Approach: `convertBoltDB`'s step 4 now returns through
    `buildFailed` (`jobqueue/store_convert.go`): an error `failed` leaves
    to resume (`resumable`: neither `errConvertSourceRead` nor
    `errBoltUnconvertible`) gets "; the bbolt file is kept at <pre> and the
    conversion in <converting>, so start wr again to resume it, or rename
    <pre> back to <dbFile> and remove <converting> to keep using the bbolt
    file", wrapping the cause with %w. One that already says what to do
    (`hasStartAdvice` in `jobqueue/store.go`: what `adviseStart` advises)
    is returned unchanged. Step 0's errors are not advised, as a schema
    refusal does not resume. The "database upgrade failed" warn line logs
    the error, so it now names the kept file with no other change. Spec E1
    amended 2026-12-10.
  - Tests: `jobqueue/store_convert_test.go` TestStoreConvert "when step 4
    fails for a reason of the conversion's own": the panic, cancelled
    context and ENOSPC cases now assert the advice (`soResumeAdvised`),
    the panic case `ShouldWrap errConvertPanicked`; new case "a refusal
    that says what to do already" (a directory at the checkpoint name in
    .converting) asserts `errStoreNameTaken`'s "; move them aside and start
    wr again" with no resume advice. Red on HEAD: the three cases failed
    with e.g. "Expected 'context canceled' to end with '; the bbolt file
    is kept at ...'". Mutants (scratch copy) all killed: no advice, no
    `hasStartAdvice` guard, step 4 through `failed`, `resumable` always
    true. The reviewer's scratch reds pass.
- [x] errBoltPreExists says the name is taken but not what to do (e.g.
  after a rollback by copy rather than rename). Decision: add advice to
  move it aside (it may be an older copy of the database) and start wr
  again.
  - Red: TestS1A7PreTakenAdvice (scratch): message lacks "start wr
    again".
  - Approach: `checkPreFree` (`jobqueue/store_convert.go`) adds "; it may
    be an older copy of the database, so move it aside", and `startAdvice`
    (`jobqueue/store.go`) lists `errBoltPreExists` with the sibling
    move-aside refusals, so a manager start adds " and start wr again" and
    `wr manager compact` does not. The backup tick's `errBoltPreExists`
    never reaches `adviseStart`. Spec E1 amended 2026-12-10.
  - Tests: `jobqueue/store_convert_test.go` TestStoreConvert E1 test 8
    now asserts the exact message ending "so move it aside and start wr
    again"; red on HEAD (message ended at the pre name). Mutants killed:
    site advice dropped, `errBoltPreExists` out of `startAdvice`.
- [x] Two released log lines from the deleted bbolt code are gone without
  a CHANGELOG note: "Database backup failed" (now "incremental backup
  failed", at most once a minute) and the per-start "prefetched database"
  warning (prefetch removed). Decision: extend the replaced-log-lines
  CHANGELOG bullet to name both.
  - Approach: CHANGELOG.md's replaced-log-lines bullet (Unreleased
    Changed) now says the "Database backup failed" error is replaced by
    "incremental backup failed", logged at most once a minute while
    backups keep failing, and the "prefetched database" warning, logged by
    a start on NFS or after an unclean stop, is gone. Checked against
    v0.39.0 (`jobqueue/db.go` `clog.Error "Database backup failed"`,
    `jobqueue/db_prefetch.go` `clog.Warn "prefetched database"` under
    `openBoltPrefetched`) and `jobqueue/store_backup_tick.go`
    (`backupFailedLogMsg`, `backupFailedLogEvery`).
  - Tests: none (no product behaviour changed).

  All three fixed in eb46da0c (buildFailed adds resume/back-out advice to
  pass-through step-4 errors, guarded by hasStartAdvice; errBoltPreExists
  advice; CHANGELOG bullet extended; E1 amendment). Six mutants killed;
  farmgate runs/s1a7fix test and race PASS. Accepted on the orchestrator's
  check; spec-free pass 2 reviews it fresh.

## Spec-free pass 1, area A8 (server+client), 2026-12-11

- [x] The replaced-log-lines CHANGELOG bullet omits four more released
  lines and the two new warnings: the "could not record a reservation on
  disk; ... may run it twice" error (v0.39.0 serverCLI.go) and the three
  "recovering: ... job run-state record(s)" warnings (v0.39.0 server.go
  decodePriorJobs; the log store never drops run-state records) are gone,
  and a reservation not recorded in time is now put back and logged as
  "reservation not recorded on disk in time; the job was not handed out
  and is ready again" (or "... was buried as killed"). Decision: extend
  the bullet with both.
  - Approach: CHANGELOG.md's replaced-log-lines bullet now also says the
    "could not record a reservation on disk" error (v0.39.0
    `jobqueue/serverCLI.go`) and the three "recovering: ... job run-state
    record(s)" warnings (v0.39.0 `jobqueue/server.go`) are gone, and that
    a reservation not recorded within 10 seconds (less under a short
    client request timeout; `reserveDurableWait` in
    `jobqueue/serverCLI.go`) is put back, its runner getting no job, and
    logged as `reserveAbandonedLogMsg` or `reserveAbandonedKilledLogMsg`.
  - Tests: none (no product behaviour changed).
- [x] rerunGuards keeps dead bbolt machinery: scanTx/scanKeys and the txID
  parameter threaded through archiveOutcomeLocked and archiving reset to
  one key on every call (archiveTxs is incremented per archive), and
  registerRerunGuard already notes every in-flight archive, as the doc
  comment itself says. Decision: drop scanTx, scanKeys and the txID
  parameter; register only creates the guard. Concurrency-adjacent: gets a
  fresh look in spec-free pass 2.
  - Decision: keep (develop parity); doc comment corrected. scanKeys is
    not dead: it seeds each new guard with the last archive's key even
    after that archive settles, which registerRerunGuard's inFlight notes
    do not. If that job is still live when an add reads it (kept live by
    a guard, re-added, or its archive write failed), then is removed or
    modified before the add writes, the add's write puts it back.
    Removing scanKeys would drop that put-back, so it stays.
  - Approach: the rerunGuards doc comment in
    `jobqueue/running_dependent.go` now says what scanKeys add, in place
    of "add nothing to that".
  - Tests: none (comment only).

  Both handled in 6f1cbd84 (CHANGELOG bullet extended; scanKeys kept for
  develop parity, its doc comment corrected). Farmgate runs/s1a8fix test
  and race PASS. Accepted on the orchestrator's check.

## Spec-free pass 1, area A9 (cmd/tooling/docs), 2026-12-11

- [x] The replaced-log-lines CHANGELOG bullet said a job is handed out
  only once recorded, then that one handed out before is counted as
  notDurable, and never named the line's `abandoned` count. Decision:
  notDurable "should always be 0" (only a defect makes it nonzero); name
  `abandoned` as the count of reservations put back. Fixed on the
  orchestrator's check (CHANGELOG only).

  Not changed: the conversion status text repeats its counts and nests
  parentheses ("50000 so far (counting ... (50000 counted))"), as
  develop's rebuild phases did; recorded in the settled list.

Spec-free pass 1 is complete with findings (A5-A9); spec-free pass 2
follows.

## Spec-free pass 2, area A2 (wal+recovery), 2026-12-11

A1 was clean at fe9657fc.

- [x] dd50d5a0's TestLogStoreRecoverWALCutBeforeFolded cannot tell
  from_file from to_file (both are the truncated file), so a swap or a
  wrong file in either survives; and the rewound warning logs a bare
  `00000002.wal` where its siblings name the file under dbFile
  (pathUnder). Decision: add a case with distinct files (folded position
  in file 2, wal files from it deleted: from_file 00000002.wal, to_file
  00000001.wal) and name both files under dbFile as the siblings do.
  - Red: mutant from_file=logEnd.file passes the existing test
    (TestS2A2RewoundNamesDistinctFiles, scratch, kills it).
  - Approach: rewindFoldedTo in `jobqueue/store_recover.go` logs
    from_file and to_file with pathUnder(s.name, ...), as its siblings do.
  - Tests: TestLogStoreRecoverWALCutBeforeFolded in
    `jobqueue/store_recover_test.go` gains a case that deletes every wal file
    from the folded position's (file 2) on and reopens under a configured
    name that differs from the store's directory; it asserts from_file names
    00000002.wal and to_file 00000001.wal under that name. The existing
    assertions now compare whole paths. Red on HEAD; kills the mutants
    from_file=logEnd.file and to_file=folded.file (scratch copy).
- [x] keepCheckpoint's warning logs `folded_file` via
  wal.SegmentPath("", shipped.file) even when nothing has been shipped
  (historyPos{}), giving `00000000.wal`, a name wr never writes.
  Decision: log the file only when something was shipped (else say none).
  - Approach: keepCheckpoint in `jobqueue/store_backup_tick.go` logs
    folded_file=none and no folded_offset when shippedFolded() is
    historyPos{}, else the shipped file and offset as before.
  - Tests: TestLogStoreIncrementalBackupWarningsNameFiles in
    `jobqueue/store_backup_tick_test.go` asserts folded_file=none with no
    folded_offset while nothing is shipped (red on HEAD: 00000000.wal), and
    a new case asserts the shipped file and offset after a seal is shipped.
    Both kill the inverted-condition mutant.

  Both fixed in 55ca38f9 (rewound warning names files under dbFile, with
  a distinct-files case killing both swap mutants; keepCheckpoint logs
  folded_file=none when nothing shipped). Farmgate runs/s2a2fix test and
  race PASS. Accepted on the orchestrator's check.

## Spec-free pass 2, area A4 (history+fold), 2026-12-11

A3 was clean at 0e78fb51.

- [x] Doc comments in jobqueue/store_history_page.go name a budget
  method that no longer exists: `spendLen`'s doc says "spendLen is spend
  for a record of n bytes" and isArchivedHistoryTooBig's says "spend
  wraps the sentinel"; archivedBytesBudget has only spendLen. Decision:
  rewrite both to describe spendLen. Comment only; batched with the next
  fix.
  - Approach: spendLen's doc in `jobqueue/store_history_page.go` now says
    it charges n bytes and counts one more priced job, failing with
    ErrArchivedHistoryTooBig once the budget is overspent, and that a nil
    budget is unlimited; isArchivedHistoryTooBig's doc says spendLen wraps
    the sentinel.
  - Tests: none, as no behaviour changed (comment only); the gates pass.

## Spec-free pass 2, area A5 (backup/compact/export), 2026-12-11

- [x] dirTarget.describe stats the path, so once a backup directory is
  removed it falls back to "backup file": the backupGoneLogMsg warning
  about that very removal says `backup="backup file .../db_bk"`.
  Decision: say "backup file" only when form() finds a regular file,
  "backup directory" otherwise.
  - Red: TestS2A5GoneDescribesDirectory (scratch): gone line has
    "backup file .../db_bk".
  - Approach: dirTarget.describe in `jobqueue/store_backup.go` returns
    "backup file <location>" only when form() is backupFile, else "backup
    directory <location>".
  - Tests: the "directory is removed" (and "emptied") cases of
    TestLogStoreIncrementalBackupIdentityEachTick in
    `jobqueue/store_backup_identity_test.go` assert the gone warning says
    "backup directory <dbBkFile>" (red on HEAD: "backup file .../db_bk").
    Kills the old condition (this test) and an always-directory mutant
    (TestStoreOpenRestoreBoltDBFile and TestStoreOpenSymlinkedDBFile pin
    "from backup file"), scratch copy.
- [x] s3Target.moveAside downloads the whole object at an S3 db_bk
  (fetchFile) before uploadBolt reads its magic, so with a self-contained
  backup (or any non-bbolt object) there, every failing tick downloads
  all of it into the store's backup stage, with no free-space check.
  Decision: read the tar and bbolt magic with a ranged read
  (objects.OpenFile, as readStart does) first; refuse a tar or non-bbolt
  object without downloading it; download only a real bbolt file.
  - Red: TestS2A5S3TarDownloadedEveryTick (scratch, fakeS3Objects): "tar
    of 4608 bytes downloaded whole 3 times over 3 ticks", Expected 0.
  - Approach: s3Target.moveAside in `jobqueue/store_backup.go` first calls
    refuseNotBolt, which writes the object's start, read through
    objects.OpenFile, to the download's name in the stage and classifies
    it with hasBoltMagic/notBoltBackupError (messages unchanged, naming
    the s3 backup file key). It reads the first 1KiB (bbolt's smallest
    page: the first meta magic and the tar magic) and only for neither
    the rest of boltHeadLen (largest page size + smallest + 1, all that
    hasBoltMagic's second-meta scan reads), so it judges as the whole
    file would. Only a bbolt object is then downloaded (fetchFile);
    uploadBolt's own check stays for an object replaced in between.
  - Tests: in TestLogStoreIncrementalBackupOfConverted
    (`jobqueue/store_backup_tick_test.go`), the S3 self-contained case
    runs 3 ticks, each wrapping errBackupSelfContained, and asserts no
    download of the key and exactly 3KiB read of the 4608-byte tar (red
    on HEAD: 3 downloads); the S3 not-bbolt case asserts the message
    names the object and nothing is downloaded (red on HEAD: 1
    download); a new S3 bbolt case with its first meta magic damaged
    still moves aside byte for byte. Kills (scratch copy) no
    refuseNotBolt call, no second stage, no tar shortcut, and
    boltHeadLen = 1KiB. The existing S3 bbolt move-aside cases pass.

  All three fixed in fd5aff44 (spendLen docs; describe says "backup file"
  only for a regular file; s3Target.moveAside classifies the object by a
  staged ranged read before any download). Six mutants killed; farmgate
  runs/s2a45fix test and race PASS. Accepted on the orchestrator's check;
  the next spec-free pass reviews it fresh.

## Spec-free pass 2, area A6 (open/record/stats), 2026-12-11

A6 was clean at dc511c99. It noted spec.md's per-writer stats paragraph
still lists `meanLock`/`maxLock` for every writer, dropped from the fold
line by 21c347ff; a dated amendment now says so (docs only).

## Spec-free pass 2, area A7 (convert+glue), 2026-12-11

- [x] eb46da0c's errBoltPreExists advice is wrong on a resumed conversion:
  after a crash past step 3, the file at the pre name is the bbolt file
  this conversion kept (SOURCE names it), so when something then writes a
  bbolt file at dbFile (an older wr manager creating a fresh db, or a
  rollback by copy leaving .converting), checkPreFree calls the real
  database "an older copy" and says to move it aside; following that
  converts the new empty file and starts with 0 jobs. Decision: when
  resumed, say SOURCE in <converting> names <pre> as the bbolt file this
  interrupted conversion kept and <dbFile> holds a bbolt file written
  since, and advise removing whichever is not the database to use; never
  call the pre file an older copy.
  - Red: TestS2A7PreTakenOnResume (scratch): advice given, then "open ok,
    0 live jobs recovered" after following it.
  - Approach: `checkPreFree` (`jobqueue/store_convert.go`) words a
    resumed conversion's errBoltPreExists as "<pre>; <converting>/SOURCE
    names it as where this interrupted conversion keeps the bbolt file,
    but <dbFile> is a bbolt file, and one of the two was written since the
    conversion was interrupted, so move aside whichever is not the
    database to use" (a manager start adds " and start wr again"). It does
    not say which file was written since, as a crash before step 3
    followed by something at the pre name gives the same state with the
    roles swapped (E1 test 8's resumed case), so naming the pre file the
    kept one there would lead to the same loss the other way. "Move aside"
    rather than remove, as the fresh case says, so a wrong pick loses
    nothing. The fresh case's wording is unchanged. Spec E1 amendment
    revised.
  - Tests: `jobqueue/store_convert_test.go` TestStoreConvert, new case
    "when the conversion crashes after step 3 and something, such as an
    older wr manager, then makes a new empty bbolt database at dbFile":
    asserts the exact message (`resumedPreTakenError`), then moves the new
    dbFile aside as advised and asserts the next start converts the kept
    file to answers equal to bbolt's (`convertedAnswers` ShouldResemble
    `fromBolt`, so no 0-job store). E1 test 8's resumed case (crash after
    step 2) now asserts the same exact message and, moving the pre file
    aside as dbFile is the database there, that it converts. Red on HEAD:
    both got "...; it may be an older copy of the database, so move it
    aside and start wr again".
- [x] resumable's doc says it is false when failed abandons, but a claimed
  errConvertSourceRead (EIO/ESTALE opening the kept file at step 4) is not
  abandoned, yet gets no kept/back-out advice. Decision: resumable means
  "failed does not abandon"; give those errors the kept/back-out wording
  without doubling adviseStart's dbUnreadableError advice.
  - Red: TestS2A7Messages "EIO reading the kept bbolt file as step 4 opens
    it" (scratch): message lacks queue.db.converting.
  - Approach: `resumable` (`jobqueue/store_convert.go`) is now a method
    mirroring `failed`'s switch: an errConvertSourceRead is resumable
    exactly when `boltOpenErrorThatIsNotCorruption` claims it, and
    errBoltUnconvertible never. `failedLeft` (was buildFailed) advises
    the error `failed` returns, adding " once the reported problem is
    resolved" after "which resumes when the database is next opened" when
    it is ErrDBUnreadable. Its advice is a `convertLeftError`, which
    `startAdvice` (`jobqueue/store.go`) matches before `adviseStart`'s
    dbUnreadableError branch, so a manager start adds only ", then start
    wr again", not also ", so resolve the reported problem and start wr
    again". `hasStartAdvice` is gone: its only caller now skips just
    refusals `startAdvice` advises and errNotStoreOrFile. Message: "could
    not open the database <pre> (could not read the bbolt database being
    converted: read at offset 0: input/output error); it has been left
    untouched; the bbolt file is kept at <pre> and the conversion in
    <converting>, which resumes when the database is next opened once the
    reported problem is resolved, or rename <pre> back to <dbFile> and
    remove <converting> to keep using the bbolt file, then start wr
    again". Step 0's claimed read errors on a resumed conversion are not
    advised (unchanged).
  - Tests: `jobqueue/store_convert_test.go` TestStoreConvert new case
    "when step 4's open of the kept bbolt file fails with EIO" asserts
    that exact message and soResumable; TestStoreConvertSourceFault's
    step-4 page-fault case now also asserts `soResumeAdvised(..., true)`
    and no "so resolve the reported problem". Red on HEAD: both ended
    "...; it has been left untouched, so resolve the reported problem and
    start wr again".
- [x] buildFailed's error says "start wr again", which `wr manager compact`
  then shows, against the rule that only a manager start adds it.
  Decision: end the error at the state and back-out ("...; it resumes
  when the database is next opened") and let startAdvice add " and start
  wr again" for the start path.
  - Red: TestS2A7Messages "compact: ..." (scratch).
  - Approach: `failedLeft`'s advice (`jobqueue/store_convert.go`) ends
    "; the bbolt file is kept at <pre> and the conversion in <converting>,
    which resumes when the database is next opened, or rename <pre> back
    to <dbFile> and remove <converting> to keep using the bbolt file".
    `startAdvice` (`jobqueue/store.go`) gives a `convertLeftError`
    ", then start wr again" (either choice is followed by a start), which
    `adviseStart` adds on the manager start path only; `wr manager
    compact` shows the error as it is.
  - Tests: `jobqueue/store_convert_test.go` `soResumeAdvised` now takes
    the start path's ", then start wr again" ending (panic, cancelled
    context and ENOSPC cases), and new case "a write error on the new
    store as `wr manager compact` converts" asserts CompactDBFileStats's
    error ends with `resumeAdvice` and has no "start wr again". Red on
    HEAD: all four failed (old "so start wr again to resume it" wording).
- [x] A step-5 failure before publish's rename returns a bare error,
  without naming the kept bbolt file. Decision: route step 5's
  pre-rename errors through the same advice as buildFailed.
  - Red: TestS2A7PreTakenOnResume second Convey (scratch): "rename
    .../queue.db.converting .../queue.db: not a directory".
  - Approach: `publish` (`jobqueue/store_convert.go`) returns
    `failedLeft(c.renameIntoPlace())`, where `renameIntoPlace` is its
    sync of `.converting`, the convertAtPublishing hook and the rename;
    errors after the rename (the store is then at dbFile) are unchanged.
  - Tests: `jobqueue/store_convert_test.go` TestStoreConvert new case
    "when step 5's rename fails as something is put at dbFile while the
    store is built": ShouldWrap ENOTDIR and `soResumeAdvised`, then
    removing the file at dbFile, the next start converts to bbolt's
    answers with the pre file unchanged. Red on HEAD: bare "rename
    .../queue.db.converting .../queue.db: not a directory".

  Not changed: an errStoreNameTaken raised inside .converting in step 4
  (needs something else writing there) keeps its move-aside advice;
  recorded in the settled list.

  Mutants (scratch copy, `TestStoreConvert|TestStoreCompact`) all killed:
  resumed pre wording dropped, claimed errConvertSourceRead not resumable,
  start suffix dropped, "start wr again" put in the error itself, publish
  not advised, the unreadable "once" clause dropped, the startAdvice
  refusal guard dropped, errBoltUnconvertible taken as resumable. The
  reviewer's scratch reds now pass but for two expected failures: its
  step-4 errStoreNameTaken case (not changed, above) and its
  TestS2A7PreTakenOnResume first Convey, which follows the old advice
  (moving the kept pre file aside) and still converts the empty file.

  All four fixed in db6efa70 (resumed pre-taken message names both files
  without guessing which is newer, since the code cannot tell; failedLeft
  and convertLeftError replace buildFailed/hasStartAdvice, with ",
  then start wr again" added on start only; claimed source-read errors
  get one merged message; publish's pre-rename errors advised; E1
  amendment revised). Eight mutants killed; farmgate runs/s2a7fix test
  and race PASS. Accepted on the orchestrator's check; the next spec-free
  pass reviews it fresh. A claimed read error at step 0 of a resumed
  conversion keeps the plain unreadable advice (settled).

## Spec-free pass 2, area A8 (server+client), 2026-12-11

- [x] No test pins the abandoned-reservation warnings the CHANGELOG tells
  operators to look for (reserveAbandonedLogMsg /
  reserveAbandonedKilledLogMsg): a mutant dropping the warn passes
  TestStoreReserve*. Decision: assert the plain message with the job's
  key in TestStoreReserveStalled and the killed one in
  TestStoreReserveKillDuringAbandon.
  - Approach: test only; the warn in `abandonReservation`
    (`jobqueue/serverCLI.go`) is unchanged.
  - Tests: `jobqueue/store_reserve_test.go` TestStoreReserveStalled new
    case "the manager logs that the job's reservation was not recorded and
    the job is ready again, not that it was buried": one
    reserveAbandonedLogMsg line whose `key` is the job's, and no
    reserveAbandonedKilledLogMsg. TestStoreReserveKillDuringAbandon now
    logs to a file (managerLogContext): its kill-while-syncing case
    asserts one reserveAbandonedKilledLogMsg line with the job's key, and
    its kill-refused case one reserveAbandonedLogMsg line with the key and
    no killed message. Mutants (scratch copy) all killed: the warn
    dropped (both tests, "length was [0]"), the killed message never
    chosen (TestStoreReserveKillDuringAbandon), and the killed message
    always chosen (both tests).
- [x] A runner's late release/bury of a job the manager buried as lost
  now gets "bad job" (261119 item 7, pinned by
  TestReleaseResendAppliedNotAfterLostBury) where develop acknowledged
  it; the CHANGELOG does not say so. Decision: add a line under the
  lost-contact heading.
  - Approach: `CHANGELOG.md` Unreleased Fixed has a new heading, "If `wr
    status` has shown "lost contact with runner"" (placed by likelihood
    before "If the manager crashed", as in 0.39.0), whose line says such a
    late release or bury now gets "bad job" and the command stays buried
    as lost, where the manager used to acknowledge it as if applied
    (develop's `handleReportOnOwnBuriedJob` acked any buried job still
    `ReservedBy` the reporter; `Job.reportAppliedFor` now excludes
    `FailReasonLost`).
  - Tests: none new; docs only. TestReleaseResendAppliedNotAfterLostBury
    already pins the behaviour.
- [x] Client.BackupDB's doc says concurrent backups run one after another,
  but a fifth concurrent stream is refused (maxBackupStreams 4,
  errBackupStreamsFull). Decision: say so in the doc.
  - Approach: `Client.BackupDB`'s doc (`jobqueue/client.go`) says up to 4
    backups (maxBackupStreams) may be fetched at once, run one after
    another, and that while 4 are another is refused saying to try again
    once one has finished (errBackupStreamsFull). `wr manager backup`'s
    help (`cmd/manager.go`) says the same, quoting errBackupStreamsFull's
    message, and keeps that a later one may time out.
  - Tests: none; docs only.

Batched with the A9 findings.

## Spec-free pass 2, area A9 (cmd/tooling/docs), 2026-12-11

- [x] CHANGELOG's source-page-fault bullet ("fails the start with an error
  saying to start wr again") no longer matches db6efa70's message, which
  says the conversion is kept and resumes once the read problem is
  resolved, or the bbolt file can be renamed back. Decision: reword to
  match.
  - Approach: the `CHANGELOG.md` bullet under "If the database file was
    damaged" now says the start fails, instead of crashing, with an error
    saying the old file and the conversion are kept, that the conversion
    resumes when wr is started again once the read problem is resolved,
    or how to put the old file back, as `failedLeft`'s advice
    (`jobqueue/store_convert.go`) words it for an ErrDBUnreadable.
  - Tests: none; docs only. `jobqueue/store_convert_test.go`'s page-fault
    case already asserts that message (`soResumeAdvised` with
    `resumeAdvice(dbFile, true)`).
- [x] A non-S3 `wr cloud teardown` now leaves the pre-deploy store at
  `<managerdbfile>.old` (setLocalDBAside), where develop left nothing;
  neither the CHANGELOG nor the teardown help says so. Decision: document
  it in the cloud bullet and the teardown help (kept as the pre-deploy
  copy, needs about the database's size, replaced by the next teardown,
  deletable once the manager has started on the synced copy).
  - Approach: the Changed section's deploy sentence is now its own cloud
    bullet in `CHANGELOG.md`, which adds that a teardown without an S3
    backup location moves a local database directory to
    `<managerdbfile>.old` (`setLocalDBAside` via `freeLocalDBForBackup`,
    `cmd/cloud.go`) before putting the copy in place, an old-format file
    being replaced as before; that it is the pre-deploy database, needs
    free disk about the database's size, is replaced by the next such
    teardown, and can be deleted once the manager has started on the
    copy. cloudTearDownCmd's Long help (`cmd/cloud.go`) says the same.
  - Tests: none; docs only.
- [x] The Unreleased Changed section: develop's "resources of a command
  waiting to run again" bullet sits between the database bullets; "Such a
  backup at managerdbbkfile" belongs in the `-p` bullet; the log-lines
  bullet is one ~22-line paragraph of six changes and its "client's
  minimum request timeout" clause names no setting. Decision: order by
  impact, merge, split the log bullet into new periodic lines and removed
  or renamed lines, and name jobqueue.ClientMinRequestTimeout (Go API).
  Also the `wr manager backup` help repeats BackupDB's "run one after
  another" (fix with the A8 doc item).
  - Approach: `CHANGELOG.md` Changed is ordered format, going back,
    `db.lock`, files wr wrote, `wr manager backup -p` (with the
    `managerdbbkfile` sentence merged in), cloud (split out of the format
    bullet), the removed batch options, develop's resources bullet, new
    periodic log lines (with the abandoned-reservation warning and
    `notDurable`), removed or renamed warnings and errors, then the Go
    API. The reservation clause names the Go API's
    `jobqueue.ClientMinRequestTimeout` (`reserveDurableWait` is
    min(10s, it/4)). Every log name was checked against the code and
    against develop for the removed ones. The backup help is the A8 item
    above.
  - Tests: none; docs only.

  All six fixed in 437ae60e (abandoned-reservation warnings pinned, three
  mutants killed; BackupDB doc and backup help give the 4-stream limit;
  teardown help and CHANGELOG document `<managerdbfile>.old`; lost-contact
  line; page-fault bullet reworded; Changed section reordered and the log
  bullet split). Farmgate runs/s2a89fix test and race PASS. Accepted on
  the orchestrator's check.

Spec-free pass 2 is complete with findings; spec-free pass 3 follows.

## Spec-free pass 3, area A5 (backup/compact/export), 2026-12-11

A1-A4 of spec-free pass 3 were clean at 50e74e68.

- [x] fd5aff44's staged read still streams 16MiB+1025 bytes of a non-bbolt,
  non-tar S3 object at db_bk (copyBoltHead's second copyAtMost) into the
  backup stage on every failing tick (~46GB/day of egress at a 30s tick),
  though hasSecondBoltMeta needs only 12 bytes at each of 15 page sizes;
  and no test bounds it (an unbounded io.Copy mutant passes). Decision:
  probe each second-meta location with a ranged read (bounded by the
  object's size), so a failing tick reads about 1KiB plus the probes, and
  pin it.
  - Red: TestS3A5BigNotBoltReadEveryTick (scratch; 32MiB non-bbolt
    object, 3 ticks): "served 50334723 bytes", expected < 1MiB.
  - Approach: s3Target.headHasBoltMagic in `jobqueue/store_backup.go`
    keeps the 1KiB first stage (stageFirstPage, judged by boltOrTarMagic)
    and, for neither magic, takes the object's size from its listing
    (objectSize) and probes each second-meta place with a 12-byte ranged
    read (readObjectAt, through objects.OpenFile). hasSecondBoltMeta in
    `jobqueue/store_convert.go` now delegates to secondBoltMetaIn(size,
    readAt), which both paths share, so the page-size rule has one home;
    boltHeadLen and copyBoltHead are gone. Messages unchanged. A failing
    tick reads 1204 bytes of the object.
  - Tests: in TestLogStoreIncrementalBackupOfConverted
    (`jobqueue/store_backup_tick_test.go`), a new S3 case with a 32MiB
    object that is neither bbolt nor a tar runs 3 ticks, each wrapping
    errNotABackup, and asserts nothing downloaded and at most 6KiB served
    (red on HEAD: 50334723 served; 3612 after). Kills (scratch copy) an
    unbounded io.Copy second stage (100666368 served) and, in the
    damaged-first-meta bbolt case, a probe at off+1 and an ignored size.

  Fixed in c2a4c5e2 (second-meta places probed with 12-byte ranged reads
  through the shared secondBoltMetaIn; 3 failing ticks serve 3612 bytes,
  was 50334723). Three mutants killed; farmgate runs/s3a5fix test and race
  PASS. Accepted on the orchestrator's check; the next spec-free pass
  reviews it fresh.

## Spec-free pass 3, area A7 (convert+glue), 2026-12-11

A6 was clean at e10361ae.

- [x] db6efa70 routes publish's rename failure through failedLeft, but
  that rename usually fails because something was put at dbFile during
  the build (an older wr manager creating a fresh db): the advice then
  says it "resumes when the database is next opened" (it does not: the
  next start fails with errConvertDBFileTaken or the resumed
  errBoltPreExists) and to "rename <pre> back to <dbFile>", which fails or
  silently replaces whatever is at dbFile; nothing says dbFile is taken.
  Decision: when the rename fails, check dbFile (checkDBFileFree); if
  something is there, return errConvertDBFileTaken (which advises moving
  it away to resume), and have failedLeft pass errConvertDBFileTaken
  through unchanged; keep the kept/back-out advice for other publish
  errors.
  - Red: TestS3A7PublishTakenAdvice / TestS3A7PublishTakenByBolt
    (scratch): following the first error's advice, the second start fails
    with errConvertDBFileTaken / the resumed errBoltPreExists.
  - Approach: `renameIntoPlace` (`jobqueue/store_convert.go`), when its
    rename fails, calls `checkDBFileFree` and, if that finds something at
    dbFile, returns its errConvertDBFileTaken in place of the rename's
    error (whose ENOTDIR or EEXIST it explains), so the first start gives
    the same message as the starts after it: "something a database
    conversion did not write is at the database's path: <dbFile>; the
    bbolt file is left at <pre> and the conversion in <converting>, to
    resume once whatever is at <dbFile> is moved away". `failedLeft`
    returns errConvertDBFileTaken unchanged, so it gets no kept/back-out
    advice and no ", then start wr again", as no start of it does
    elsewhere. Any other publish error before the rename is done keeps
    that advice. Spec E1 amendment (2026-12-10) revised.
  - Tests: `jobqueue/store_convert_test.go` TestStoreConvert, the step-5
    case is now two, "when step 5's rename fails as <a file|a new bbolt
    database, as an older wr manager makes> is put at dbFile while the
    store is built ...": each asserts ShouldWrap errConvertDBFileTaken and
    the exact message (`dbFileTakenError`), the pre file unchanged, then
    moves dbFile aside as advised and asserts the next start converts to
    bbolt's answers. New `conveyUnlessRoot` case "when step 5's rename
    fails with nothing at dbFile" (dbFile's directory made read-only at
    convertAtPublishing) asserts EACCES with `soResumeAdvised`, then
    converts; the step-5 crash case now also asserts `soResumeAdvised`.
    Red on HEAD: both occupant cases got "rename <converting> <dbFile>:
    not a directory; the bbolt file is kept at ... which resumes when the
    database is next opened, ..., then start wr again".

  Not changed: depReader.depGroupEverSeen has no production caller (tests
  and replay use it); recorded in the settled list.

  Fixed in eab230a7 (renameIntoPlace returns errConvertDBFileTaken when
  something is at dbFile; failedLeft passes it through; other publish
  errors keep the kept/back-out advice; E1 amendment revised). Four
  mutants killed; farmgate runs/s3a7fix test and race PASS. Accepted on
  the orchestrator's check; the next spec-free pass reviews it fresh.

## Spec-free pass 3, area A8 (server+client), 2026-12-11

- [x] The CHANGELOG does not mention the fix for concurrent key-changing
  modifies (Server.modifyMutex): on develop two `wr mod` (or web) changes
  to the same command's key at once left it missing from its rep-group
  lookup and, after a restart, back as two commands (reproduced on
  develop: lookup 0 jobs, 2 recovered). Decision: add a Fixed line.
  - Approach: `CHANGELOG.md` Fixed, "Everyone", last: two `wr mod` changes
    (or status web page edits) to the same command at once, each changing
    something that identifies it (command line, working directory, mounts
    or container, the inputs of Job.Key), no longer sometimes leave it
    missing from `wr status -i` of its report group, and back as two
    commands after a restart.
  - Tests: none, a CHANGELOG line; the fix's own tests are unchanged.
- [x] The CHANGELOG's `wr manager backup -p` bullet does not say the
  client and manager must both be this version (the chunked "backupchunk"
  method replaces "backup", so mixed versions fail with "unknown
  command"), nor that at most 4 backups are fetched at once. Decision:
  extend the bullet; note under Fixed that neither side holds the whole
  database in memory any more.
  - Approach: `CHANGELOG.md` Changed, the `wr manager backup -p` bullet now
    says `wr manager backup -p` and the manager must both be this version
    (else "unknown command": HEAD's serverCLI has no "backup" case and
    develop's has no "backupchunk"), and that at most 4 backups are fetched
    at once (maxBackupStreams), another failing with errBackupStreamsFull's
    text, quoted. Fixed, "With large queues or many runners": it no longer
    holds the whole database in memory, in the manager or in `wr`, being
    sent in pieces of at most 4MB (backupChunkSize; checked against
    `jobqueue/backup_stream.go` and Client.fetchBackupChunks writing each
    chunk to the staging file, where develop's manager filled a
    bytes.Buffer and its client took the whole resp.DB).
  - Tests: none, CHANGELOG text.
- [x] respondWithReservedJob's and handleReserve's docs omit that a
  reservation not recorded in time is abandoned and nothing is returned.
  Decision: say so.
  - Approach: `jobqueue/serverCLI.go`: respondWithReservedJob's doc says it
    returns the job once the reservation is durably recorded, and that one
    whose record fails or is not durable within reserveDurableWait is
    abandoned (see abandonReservation) and nil returned, so the client is
    answered as if no job were ready; handleReserve's lists that as a case
    of returning nothing.
  - Tests: none, doc comments only.

Batched with the A9 findings.

## Spec-free pass 3, area A9 (cmd/tooling/docs), 2026-12-11

- [x] `wr manager compact` on a managerdbfile that is a self-contained
  backup file (as a non-S3 teardown or `wr manager backup -p` leaves until
  the next start) fails with a bare "not a store directory: /x/db" (and
  leaves a db.lock beside it); develop compacted the bbolt copy it had
  there. Decision: refuse with a clear error saying it is a self-contained
  backup the manager restores on its next start, so start the manager once
  and then compact; say so in compact's help.
  - Red: TestS3A9CompactSelfContained (scratch): "not a store directory:
    .../db".
  - Approach: CompactDBFileStats (`jobqueue/store_compact.go`) now calls
    refuseSelfContained in place of its bare os.Stat, before taking the
    lock: os.Stat's error as before, or, for a regular file hasTarMagic
    finds a tar in, errCompactSelfContained ("the db file is a
    self-contained backup") wrapped as "... (<dbFile>), which the manager
    restores from when it next starts; start the manager once, then
    compact". Only a manager start adds advice (adviseStart), so nothing
    appends " and start wr again". CompactDBFileStats's doc and `wr manager compact`'s help
    (`cmd/manager.go`, a paragraph before the BoltDB one, which
    TestManagerCompactHelpSaysAnOldDatabaseIsConverted pins as last) say it
    refuses one, leaving it untouched, and to start the manager once, stop
    it, then compact.
  - Tests: `jobqueue/store_compact_test.go` TestStoreCompact, new "Given a
    self-contained backup at dbFile ..." (exportSourceStore, exportStoreTo):
    ShouldWrap errCompactSelfContained, the exact message, the file's
    sha256 unchanged and only queue.db beside it (no queue.db.lock). Red on
    HEAD: "not a store directory: .../queue.db". Kills (scratch copy) no
    refusal (not a store directory), the refusal after taking the lock
    (queue.db.lock left beside it) and changed advice (exact message).
- [x] uploadLocalDB's comment names only a bbolt file and a store
  directory, but any regular file (e.g. a teardown's self-contained
  backup) is uploaded unchanged. Decision: say so.
  - Approach: `cmd/cloud.go` uploadLocalDB's doc: any file that is not a
    directory is uploaded unchanged, such as a bbolt file, which the remote
    converts, or a self-contained backup (as a teardown leaves), which it
    restores (the code's test is !info.IsDir()).
  - Tests: none, a doc comment.
- [x] DEVELOPERS.md §6's code map does not name a dozen store files
  (store_add, store_runstate, store_stats, store_backlog, store_limits,
  store_log_claims, store_barriers, store_facets, store_files,
  store_record_learned, store_convert_progress, reqstat_samples,
  backup_stream). Decision: add a short clause for each.
  - Approach: `DEVELOPERS.md` §6 **Code.** names each, from its file
    comment: store_log_claims with the log store, store_add,
    store_runstate, store_limits and store_stats beside it; store_backlog,
    store_barriers, store_files and store_facets under recovery,
    checkpoints and history; reqstat_samples under reqstat_cache;
    store_convert_progress before the backups; backup_stream after them;
    store_record_learned under the record/replay harness.
  - Tests: none, docs.

  All six fixed in c319c741 (CompactDBFileStats refuses a self-contained
  backup before any lock, with compact help; CHANGELOG lines for the
  concurrent-modify fix, backup version/stream limit and chunked backup;
  reserve docs; uploadLocalDB comment; DEVELOPERS.md map). Three mutants
  killed; farmgate runs/s3a89fix2 test and race PASS (runs/s3a89fix
  failed only on the help-order test, fixed). Accepted on the
  orchestrator's check.

Spec-free pass 3 is complete with findings; spec-free pass 4 follows.

## Spec-free pass 4, area A5 (backup/compact/export), 2026-12-11

A1-A4 of spec-free pass 4 were clean at 4d04362b (minor dead code
settled).

- [x] c2a4c5e2's "12-byte ranged reads" are open-ended GETs: muxfys
  OpenFile sends `Range: bytes=off-` (or no Range at offset 0), so each
  failing tick on a non-bbolt, non-tar object at an S3 db_bk makes 16 GETs
  that each stream until the body is closed (1.8-3.8MB per tick over
  loopback); the fake's counter counts bytes read, not sent, so the pin
  cannot see it. The s3Objects interface cannot bound a range. Decision:
  remember a refused object's identity (size plus MTime/MD5 from the
  listing objectSize already makes) on the incremental backup, and refuse
  a later tick's unchanged object without any GET, so egress is per
  change of the object, not per tick; fix the headHasBoltMagic /
  readObjectAt / stageFirstPage / readBackupIdentity docs to say reads
  are not bounded transfers; pin with a test that counts GETs over ticks.
  - Red: TestS4A5HeadHasBoltMagicRealClientEgress (scratch; real muxfys
    client against an httptest fake S3): "GETs of the object: 16 ...
    bytes the server sent for one headHasBoltMagic: 1839200".
  - Approach: s3Target in `jobqueue/store_backup.go` holds a shared
    *s3Refusal (set by backupTargetAt; the incremental backup's ticks,
    one at a time under tickMu, are its only users). refuseNotBolt lists
    the object (objectAttr, replacing objectSize), returns the remembered
    error while the listing gives the same version (sameObjectVersion:
    key, size, MTime and MD5), else classifies it and remembers an
    errNotABackup or errBackupSelfContained refusal; a failure to read it
    is not remembered, and a bbolt object is moved aside as before.
    headHasBoltMagic, stageFirstPage, readObjectAt, readStart and
    readBackupIdentity (`jobqueue/store_backup_tick.go`) now say each read
    is a GET open-ended from its offset, bounded only by closing the
    body, and that refusals are remembered per object version.
  - Tests: TestLogStoreIncrementalBackupOfConverted
    (`jobqueue/store_backup_tick_test.go`): the 32MiB S3 not-bbolt case
    runs 3 ticks with the same message, GETs only on the first (red on
    HEAD: 48 GETs, expected 16), then re-reads it once replaced by
    another object of its size, once replaced by the same bytes when
    listings give no MD5, and moves aside a bbolt object put in its place;
    the S3 self-contained case opens 1 GET over 3 ticks (red on HEAD: 3);
    a new S3 not-bbolt case shows a failed read is not remembered. The
    fake (`jobqueue/store_wipe_test.go`) now lists each object's MTime (a
    write count) and MD5, and can drop the MD5. Real muxfys client
    against an httptest fake S3 (scratch only), 3 refusals: 48 GETs and
    6370525 bytes sent before, 16 GETs and 2168703 bytes after. Kills
    (scratch copy) no memo, a memo ignoring MTime and size, a key-only
    memo, and remembering any classification error.

  Fixed in 9c2d7d52 (refusals remembered per object version: key, size,
  MTime, MD5; an unchanged object is refused with no GET; docs say reads
  are open-ended GETs). Real-client probe: 48 GETs / 6.4MB over 3 ticks
  became 16 / 2.2MB, then nothing while unchanged. Four mutants killed;
  farmgate runs/s4a5fix test and race PASS. Not clearing the memo when the
  object vanishes is fine (a match needs the same listed version).
  Accepted on the orchestrator's check; the next spec-free pass reviews it
  fresh.

## Spec-free pass 4, area A7 (convert+glue), 2026-12-11

A6 was clean at 3840d9e4.

- [x] renameIntoPlace's doc (and the E1 amendment / eab230a7 entry) say a
  later open refuses the same way when dbFile is taken, but with a bbolt
  file at dbFile the next start gives the resumed errBoltPreExists
  instead. Both messages are data-safe. Decision: reword the doc and the
  amendment to say so.
  - Red: TestS4A7PublishTakenByBoltNextStartSame (scratch).
  - Approach: renameIntoPlace's doc in `jobqueue/store_convert.go` and the
    E1 amendment of 2026-12-10 in `.docs/customdb/spec.md` say the next
    start refuses until the occupant is moved away: with the resumed
    errBoltPreExists when it is a bbolt file, with errConvertDBFileTaken
    otherwise.
  - Tests: TestStoreConvert's step 5 occupant cases in
    `jobqueue/store_convert_test.go` now also start again before moving
    the occupant away and assert errConvertDBFileTaken for a file and
    errBoltPreExists for a bbolt database, the pre name unchanged.
- [x] A failure after step 3's rename (the directory fsync, or the
  convertAtRenamed hook) returns a bare error though the bbolt file has
  moved to its pre name and dbFile is gone. Decision: return
  c.failedLeft(err) for errors after c.source = c.pre in setAside, as
  step 5's pre-rename errors are.
  - Red: TestS4A7Step3SyncFailureAdvice (scratch): "open .../001:
    permission denied" with no kept/back-out advice.
  - Approach: setAside in `jobqueue/store_convert.go` returns
    c.failedLeft for the directory fsync's and the convertAtRenamed
    hook's errors; failedLeft's doc and the spec amendment name step 3
    once its rename is done.
  - Tests: TestStoreConvert's "when step 3's directory fsync fails after
    its rename" case in `jobqueue/store_convert_test.go` (directory made
    0300 at convertAtCreated, so the rename succeeds and the fsync's open
    fails) asserts the files are left to resume, the kept/back-out
    advice, and that the next start converts. Red on HEAD: the error
    ended "permission denied" without the advice.

Batched with any A8/A9 findings.

## Spec-free pass 4, area A8 (server+client), 2026-12-11

- [x] 14ffc717's chunked item lookup trusts a nil item found up to 1023
  candidates earlier: a chunk lookup during a `wr mod`'s window (key
  changed in memory before changeModifiedQueueKeys moves the item) finds
  no item; the modify finishes, a runner reserves the job, and the cycle
  then recomputes the running job's requirements as if it had left the
  queue (develop's per-job Get at recompute time found it in Run and
  skipped it). Decision: when the chunk's item is nil, fall back to
  q.Get(job.Key()) at recompute time (nil items are rare, so the per-job
  lock cost stays removed); say in the doc that only a non-nil earlier
  item is trusted; pin it; check rac speed is unchanged.
  - Red: TestS4A8RACLookupDuringModifyWindow (scratch): "Expected: 100
    Actual: 2000"; passes with the Get fallback.
  - Approach: racReadyItems.item in `jobqueue/ready_prepare.go` trusts
    only a non-nil item from the chunk; for a nil one it does q.Get of
    the job's current key, so at recompute time, before
    recomputeIfStillReady takes the job's lock (its doc in
    `jobqueue/server.go` says a nil item must be that fresh). No rac
    benchmark reaches the fallback (counted in a scratch copy), so their
    cost is one nil check per job; before/after medians are within load
    noise.
  - Tests: TestRACCycleLooksUpAgainAJobWithNoItemInItsChunk in
    `jobqueue/rac_item_lookup_test.go`; red on HEAD with "Expected: 100
    Actual: 2000", green with -race -count 20.

## Spec-free pass 4, area A9 (cmd/tooling/docs), 2026-12-11

No verified findings (two below-the-bar notes settled). Spec-free pass 4
is complete with findings (A5, A7, A8).

  All three fixed in 763e3d77 (renameIntoPlace doc and E1 amendment
  name both next-start refusals; setAside's post-rename errors go through
  failedLeft; rac trusts only a non-nil chunk item and looks a nil one up
  again by the job's current key). Mutants killed except the test-only
  convertAtRenamed hook (no production behaviour); rac benchmarks
  unchanged within noise; farmgate runs/s4a78fix test and race PASS.
  Accepted on the orchestrator's check; spec-free pass 5 reviews it fresh.

## Spec-free pass 5, area A2 (wal+recovery), 2026-12-11

A1 was clean at 6d664324.

- [x] TestLogStoreRecoverCheckpointChoice's "names another walFrom" leaf
  cannot catch removal of openCheckpoint's walFrom-vs-name guard (its
  misnamed file is a byte copy, so the live views match either way);
  without the guard every later checkpoint fails with
  errCheckpointRefsUnswapped and wal/checkpoint files pile up. Decision
  (test only): in that leaf, write to the reopened store and assert a
  checkpoint succeeds.
  - Red: mutant C7 (guard removed) passes the existing test;
    TestS5A2MisnamedCheckpoint (scratch) fails it with "in-memory Refs
    below the cut have no copy in the checkpoint: 40".
  - Fixed in jobqueue/store_checkpoint_test.go: the walFrom case leaves
    the damage table for its own leaf, which after the reopen (now
    returned by soReopensWith) stores 5 jobs and asserts a checkpoint
    succeeds. C7 (guard removed, scratch copy) fails it at the
    checkpoint with "in-memory Refs below the cut have no copy in the
    checkpoint: 38"; HEAD code passes.
  - Accepted on the orchestrator's check (d16904ee).

Batched with later findings of this pass.

## Spec-free pass 5, area A5 (backup/compact/export), 2026-12-11

A3 and A4 were clean at 46e6e709.

- [x] With `<key>.bolt-pre-<v>` taken on S3 by an object of the same size
  as the bbolt object at `<key>` but different bytes (likely after the
  CHANGELOG's copy-back rollback then a re-upgrade; bbolt sizes grow in
  fixed steps), s3Target.finishMoveAside downloads both whole objects to
  compare them on every failing tick (prod-size: ~2 x 15GB per 30s) and
  remembers nothing. Decision: remember an errBoltPreExists refusal as
  s3Refusal does, keyed on both listed versions; pin by counting
  downloads over ticks.
  - Red: scratch leaf in TestLogStoreIncrementalBackupOfConverted:
    "downloads over 3 failing ticks: [db_bk x3, db_bk.bolt-pre-dev x3]",
    expected <= 2.
  - Fixed in jobqueue/store_backup.go: s3Refusal also holds the pre
    object's listed version, and of/note key on both versions (the
    not-bbolt refusal passes the zero RemoteAttr for no pre object).
    finishMoveAside takes pre's listing and, for same-size objects,
    calls the new refuseOtherPre, which checks the memo before
    downloading and notes errBoltPreExists once sameObjects finds the
    two differ; the error wording is unchanged. Pinned in
    TestLogStoreIncrementalBackupOfConverted: 2 more ticks fail with the
    same error and download nothing beyond the first tick's 2 objects
    (red on HEAD: db_bk x3, db_bk.bolt-pre-dev x3), and replacing
    either object (pre by a copy of db_bk, or db_bk by a copy of pre)
    makes the next tick re-check and finish the move. Mutants keying
    the memo on only one of the two versions each fail one of those
    replaced-object leaves.
  - Accepted on the orchestrator's check (6dbd6078).

Batched with the A2 test fix after the soak runner-packing work.

## Spec-free pass 5, area A9 (cmd+tooling+docs), 2026-12-11

A6, A7 and A8 were clean at 9ad15d8f. Both A9 findings are in the soak-only
bsubpack stand-in (681ec23e); the third item is the orchestrator's own
observation from the 1g.3 run 3 soak.

- [x] bsubpack lsf.go `states` drops any `*exec.ExitError` from the real
  bjobs, so an LSF outage (stderr only, exit 255) or a bjobs killed at
  lsfTimeout returns an empty or partial map with a nil error;
  applyPackStates then takes every UP pack older than missingGrace as
  gone, markDead reports all its elements EXIT 137 and addKills orders
  the agents to kill those live runners. Real LSF keeps jobs running
  through an outage, so one LSF hiccup would fake mass lost jobs in a
  soak. Decision: return an error on timeout and on a non-zero exit
  whose stderr holds anything but "Job <id> is not found" lines
  (capture stderr separately); treat a pack as gone only when bjobs
  listed it as ended or said it is not found.
  - Red: scratch TestRedStatesOnFailedBjobs (stub bjobs printing
    "LSF is down. Please wait..." to stderr, exit 255): "a failed bjobs
    was taken as success: pack now DEAD, its running runner now EXIT
    exit 137".
  - Fixed in developers/soak/bsubpack/lsf.go and packs.go: states runs
    bjobs through the new runSplit (stdout and stderr apart; a timeout or
    cancelled ctx is the error) and errors unless bjobs exited 0 or its
    stderr holds only "Job <id> is not found" lines. A pack of a
    not-found array gets state packNotFound; applyPackStates takes a
    pack as gone only when listed ended, or packNotFound once past
    missingGrace, and leaves an unlisted pack alone. Pinned in the new
    lsf_test.go TestPollPacks (stub bjobs scripts on a daemon with an
    up pack running an element): red on HEAD for the outage (exit 255,
    stderr only), a bjobs killed at its timeout after listing another
    array's pack, an unlisted pack, and a not-found line among other
    complaints, each "Expected: UP, Actual: DEAD"; not-found and
    listed-EXIT packs go DEAD (with the element EXIT 137), a not-found
    pack inside missingGrace stays. A mutant accepting a mixed stderr
    fails it.
  - Accepted on the orchestrator's check (aec3357f).
- [x] bsubpack saves state every 10s, so after a daemon crash a runner
  bsubbed after the last save is unknown to the restarted daemon, and
  sync.go's Running loop orders its agent to kill it; README's
  "Fidelity limits" says agents keep their runners across a daemon
  crash. Decision: save state before replying to a bsub (or otherwise
  make every handed-out id durable before the reply) so the README
  holds.
  - Red: scratch TestRedRestartKillsUnsavedRunner: "restarted daemon
    told the agent to kill its live runner(s) [900000001[1]]".
  - Fixed in developers/soak/bsubpack/bsub.go, store.go and daemon.go:
    bsub records the array (new record) then calls save before
    replying; save now holds a new saveMu for its whole run, so a save
    that returns has written every earlier change (concurrent bsubs
    share one write), and marks the state dirty again if the write
    fails. If the save fails, bsub kills its new elements (killKeys, as
    bkill -r) and replies with an LSF error. README "Fidelity limits"
    now says so. Pinned in daemon_test.go TestDaemonCrash on a rig that
    saves only hourly: state.json as it is when bsub replies is put back
    after the daemon stops (a crash at that moment), LSF refuses new
    packs, and the restarted daemon must report the runner RUN with its
    pid alive; red on HEAD at the alive check (the restarted daemon
    killed it). A second leaf makes the work dir unwritable: the bsub
    exits 255 "saving state", its job is EXIT and never ran (red on
    HEAD: exit 0). A mutant skipping the save fails the first leaf.
  - Accepted on the orchestrator's check (aec3357f).
- [x] bsubpack's daemon oscillates under wr's bsub/bkill churn: it
  submits new packs, then "bkilling surplus queued packs" picks the
  oldest queued packs (e.g. 826011[*], 826595[*] at 12:32 in the 1g.3
  run 3 first try), the ones nearest to starting in LSF's queue, while
  newer ones just submitted wait behind 33k pending jobs. Packs took
  ~16 minutes to start. Decision: when bkilling surplus queued packs,
  kill the newest first, and only submit new packs when the pending
  shortfall persists past one provisioning interval (hysteresis), so
  queued packs keep their queue position.
  - Evidence: bsubpack/soak-1g3r3/abort1/daemon.log 12:32:12-12:32:24.
  - Fixed in developers/soak/bsubpack/packs.go and daemon.go: the trim
    no longer limits candidates to packs queued over surplusAge (which
    shielded the fresh packs and offered only the old ones); it takes
    all queued packs newest first (sortedPacks now breaks submission
    ties by array id then index, so within an array the highest index,
    last in LSF's queue, goes first), and kills only once the surplus
    has lasted surplusAge (5m). packsNeeded submits only once the
    shortfall has lasted one provisioning interval (5s). Both waits use
    the new lasted helper, which restarts a wait whenever its condition
    lapses. provision gained a provisionAt(ctx, now) seam for the test.
    README's "Packing runners" paragraph updated. Pinned in the new
    packs_test.go TestProvision (recording launcher, synthetic clock):
    red on HEAD with packs submitted at the first sight of a shortfall
    ("Expected [[2001[1] 2001[2]]] to be empty"), the 6-minute-old pack
    bkilled at once while the 1-minute-old one survived ("Expected
    [200[1]] to be empty"; later [200[1] 300[1]]), and 400[2] killed
    instead of 400[3]. Green: no submit within one interval, 2 packs
    after it, a cleared shortfall restarts the wait; only 300[1] killed
    and only after surplusAge, a lapsed surplus restarts the wait, and
    400[3] goes first. Mutants without the newest-first reversal or
    without the index tie-break fail it; existing TestDaemon stays
    green.
  - Accepted on the orchestrator's check (aec3357f).

## Spec-free pass 6, area A7 (convert+glue), 2026-12-11

A1 to A6 were clean at 48947f00 (A6's two unrun mutants, store_backlog.go
startBlock without the one-block step back and backlogRecord without
`frame != r.lastFrame`, were run on farm22-hgi01: the first fails
TestLogStoreCheckpointBacklogFramesSpanBlocks, the second hangs it).

- [x] boltConversion.resumable's errConvertSourceRead case
  (store_convert.go:613-622) is all that keeps failedLeft from telling a
  user whose bbolt file is corrupt (no backup) that it "is kept at
  <db>.bolt-pre-<v> and the conversion in <db>.converting, which resumes
  when the database is next opened", after abandon has renamed it back
  and removed `.converting`. No test checks the message: the mutant
  `return true` passes the whole suite (one of 4 survivors in a
  47-mutant sweep; the other 3 are equivalent or race-only). Decision
  (test only): in a step-4 corrupt-source test (store_convert_test.go
  ~1417) assert the error carries no resume advice (isConvertLeft false
  and no "resumes when the database is next opened").
  - Red: mutant `return true`; scratch TestS6A7CorruptNoResumeAdvice
    fails with "...which resumes when the database is next opened, or
    rename .../queue.db.bolt-pre-dev back to .../queue.db ...".
  - Fixed (test only): jobqueue/store_convert_test.go, TestStoreConvert's
    step-4 stdout-bucket corrupt-source case now also asserts
    `isConvertLeft(err)` is false and the error has no "resumes when the
    database is next opened". Red: in a `git archive HEAD` copy on
    farm22-hgi01 with resumable's errConvertSourceRead case mutated to
    `return true`, TestStoreConvert fails at store_convert_test.go:1427
    (Expected false, Actual true); unmutated it passes.
  - Accepted on the orchestrator's check (9262af7b..ab2b44f8).

Batched with later findings of this pass.

## Soak tooling, from 1g.3 run 3 (ec2c5ac3), 2026-12-11

- [x] soakgate.py's KILLED matcher (developers/soak/soakgate.py ~115)
  matches only `killed by user request"`, but jobqueue/client.go's
  execProblems.resultErr appends recorded problems to a killed job's
  reason (`; killing the cmd also failed: os: process already
  finished`), so a run killed at a clean stop counts as a double run
  `outside`; its docstring claims the opposite. Decision: widen the
  matcher to allow that suffix and correct the docstring.
  - Red: testdata runner log whose first reservation ends `killed by
    user request; killing the cmd also failed: os: process already
    finished` plus its doubles.tsv row: counts outside=1, should print
    `killed`. Run 3 evidence: phase1-gate-1g3/run3-soakgate.txt vs
    run3-soakgate-suffix.txt.
  - Fixed: developers/soak/soakgate.py's KILLED accepts the kill reason
    followed by one problem from execProblems' phrases (PROBLEMS: killing,
    closing output, behaviours, deleting the mount cache, unmounting) and
    any later text, unless it holds STOP_RESERVING (a bury that needed
    retries); the docstring, README row and testdata/soakgate/run.sh's
    mutant notes say so. New case 39-killed-with-problems: P.1 (`; killing
    the cmd also failed: os: process already finished`), Q.1 (two
    problems), S.1-V.1 (each other phrase first; U.1 with escaped quotes)
    print `killed`; R.1 and W.1 (a problem then the stop-reserving text)
    stay doubles. Red: at HEAD case 39 prints `doubles ... outside=3` with
    P.1 and Q.1 as doubles. Mutants (dropping the STOP_RESERVING guard,
    each phrase, the escape alternative, the suffix's `?`, the closing
    quote) each fail a case; KILLED taking any `; <text>: ` is equivalent
    on real output and listed in run.sh. 39 of 39 cases pass.
  - Accepted on the orchestrator's check (9262af7b..ab2b44f8).
- [x] bsubpack: the daemon logged `pack gone` for 1 of the 7 packs LSF
  killed with TERM_MEMLIMIT in run 3; log every pack end it sees,
  whichever path (agent report or bjobs) notices it. Also daemon.go:339
  encodeJSON triggers "http: superfluous response.WriteHeader call"
  (seen in the 2g.3 soak's daemon.log): fix the double WriteHeader.
  - Fixed: developers/soak/bsubpack: every pack end goes through
    packs.go's new endPack, which logs `pack ended` with id, how and host:
    an agent's report closing it in sync.go's reply (`agent exiting`, as
    on LSF's kill signal, which is how 6 of run 3's 7 TERM_MEMLIMIT packs
    ended unlogged; `agent idle`; `stopping`; `too old`, from exitReason,
    which replaces mayExit), bjobs (`lsf <state>`), surplus bkills and
    stop. daemon.go's encodeJSON marshals before writing, so a failed
    write (client gone) no longer triggers http.Error's second
    WriteHeader. README notes the log. Tests: packs_test.go
    TestPackEndsLogged (recording slog handler), daemon_test.go
    TestEncodeJSON (a ResponseWriter whose writes fail). Red at HEAD: no
    `pack ended` records (nil for all four cases); TestEncodeJSON
    headersAfterBody Expected 0, Actual 1.
    Incidental, found by the gate: TestDaemon's 3-element case waited for
    element 3's pid file, then read element 2's env file, which its pack
    (started in either order) may not have written yet. Load-matched A/B
    on farm22-hgi01, TestDaemon -count 30 at GOMAXPROCS=2: HEAD 15 of 30
    failed at that read (its line 418), this tree 12 of 30 (line 491), so
    the flake predates these changes. It now waits for all 3 pid files
    (each written after its env file): 0 of 30.
  - Accepted on the orchestrator's check (9262af7b..ab2b44f8).
- [x] README "Packing runners into fewer LSF jobs": BSUBPACK_SLOT_MEM
  must cover the runners' own scheduler memory (results_portal runners
  are 1024MB); 512 caused 7 TERM_MEMLIMIT pack kills in run 3. Say so
  in the sizing advice.
  - Fixed: developers/soak/README.md's sizing advice says
    BSUBPACK_SLOT_MEM must cover the memory wr's scheduler asks per runner
    (the largest scheduler group's first field, 1024 for results_portal),
    as LSF kills a whole pack over its reservation, cites run 3's 7
    TERM_MEMLIMIT kills at 512, and the example conf and 6,000-runner
    sizing now use 1024 (40GB per pack). The code default stays 512. Docs
    only, no test.
  - Accepted on the orchestrator's check (9262af7b..ab2b44f8).

## Spec-free pass 6, area A8 (server+client), 2026-12-11

- [x] restoreRunDetailsLocked's `j.ReservedBy = d.reservedBy`
  (job.go:524), reached on reservation abandon via unreserveChange,
  keeps the promise in runDetails' doc (job.go:161-166) that a run
  released as lost can still be reported by its owner after another
  runner's reservation of the job is abandoned. No test checks it: the
  mutant `j.ReservedBy = uuid.UUID{}` passes the suite (1 survivor of 29
  mutants on A8's risky paths), and under it the lost run's owner's
  report gets "you must Reserve()" and is dropped. Decision (test only):
  add a test: manager releases runner A's run as lost; another runner's
  reservation is abandoned (every sync failing); A's release succeeds.
  - Red: mutant above; scratch TestS6A8AbandonKeepsLostRunOwner (kept at
    <scratchpad>/s6-a8/s6a8_abandon_owner_test.go, built on
    newReleaseResendFixture with releasedByManager plus
    reserveTestSyncs) fails with "jobqueue jrelease(...): you must
    Reserve() a Job before passing it to other methods".
  - Fixed (test only): jobqueue/release_resend_applied_test.go
    TestReleaseResendAppliedAfterAbandon (from the scratch test): manager
    releases A's run as lost, B's reservation is abandoned with every sync
    failing, A's re-sent release is acknowledged. Red: with job.go's
    restore mutated to `j.ReservedBy = uuid.UUID{}` in a `git archive
    HEAD` copy on farm22-hgi01 it fails at line 518 with "jobqueue
    jrelease(...): you must Reserve() a Job before passing it to other
    methods"; unmutated it passes 10 of 10, and 3 of 3 under -race.
  - Accepted on the orchestrator's check (9262af7b..ab2b44f8).

Batched with later findings of this pass.

## Spec-free pass 6, area A9 (cmd+tooling+docs), 2026-12-11

Both findings are in aec3357f's bsubpack changes; red tests are kept in
<scratchpad>/s6-a9/ (s6a9_surplus_test.go; s6a9_savefail_test.go with
daemon_test-rig.patch).

- [x] bsubpack bsub.go: `record` calls notify() and kickProvision()
  before `bsub` saves state, so an idle pack's agent can start a new
  element while the save is in progress; when the save fails,
  killKeys kills an already-running runner under a fake id wr was told
  never existed, contradicting bsub's doc and README ("a bsub whose
  save fails reports an error and its job never runs"). Decision:
  record adds elements without queueing them in pendQ, notifying or
  kicking provision; bsub queues, notifies and kicks only after a
  successful save; on failure the unqueued elements are marked EXIT
  and never handed out.
  - Red: scratch TestS6A9FailedSaveJobNeverRuns (pack up and idle,
    400k finished elements to slow the write, state.json replaced by a
    non-empty directory): "Expected 900000002 1 wrp_b[1] to be empty",
    3 of 3 runs.
  - Fixed: developers/soak/bsubpack/bsub.go: record adds the elements
    and marks the state dirty without queueing, notifying or kicking
    provision; bsub calls the new queue (pendQ for those still pending,
    notify, kickProvision) only after a successful save, and on failure
    killKeys marks the never-queued elements EXIT. Test: TestDaemonCrash
    "a bsub whose save fails while a pack is up and idle ..." (from the
    scratch test; the rig keeps its daemon as r.d). Red at HEAD:
    "Expected 900000002 1 wrp_b[1] to be empty" 3 of 3 runs alone on
    farm22-hgi01 (it passed once when run with the package's other new
    tests, so the race is not certain at HEAD). Fixed: the package passes
    3 of 3 and under -race.
  - Accepted on the orchestrator's check (9262af7b..ab2b44f8).
- [x] bsubpack packs.go trimQueued keeps one surplusSince timer for
  "some pack is surplus", so once any pack has been surplus for
  surplusAge, every currently surplus pack is bkilled, including older
  ones needed until seconds before, contradicting its doc and README.
  Decision: track surplus-since per pack (reset when not surplus) and
  bkill only packs surplus for longer than surplusAge.
  - Red: scratch TestS6A9SurplusOnlyThoseLongSurplus: Expected
    ["300[1]"], Actual ["300[1]", "200[1]", "100[1]"].
  - Fixed: developers/soak/bsubpack/packs.go: daemon.surplusSince is now
    a map of pack id to when that queued pack became surplus, rebuilt on
    each trimQueued from the current surplus packs (so a pack that stops
    being surplus starts its wait again), and only packs surplus for
    longer than surplusAge are bkilled. Docs (provision, trimQueued,
    surplusAge, README) say each pack's wait is its own. Test:
    TestProvision "packs that became surplus seconds before ..." (from the
    scratch test, plus a nested case that the older two are bkilled,
    newest first, once they have been surplus for surplusAge). Red at
    HEAD: Expected ["300[1]"], Actual ["300[1]", "200[1]", "100[1]"].
  - Accepted on the orchestrator's check (9262af7b..ab2b44f8).

## Spec-free pass 7, area A1 (live log), 2026-12-11

Mutation sweep of 28 mutants (scripts and logs in
/nfs/hgi/wr/sb10-bigdb/customdb/s7a1/): 26 killed by the store tests. M21
(store_log_read.go `if false && recs[0].ref.Idx < idx {`) is being rerun
against the full package. A2, A3 and A4 were clean (19/20, 23/25 and 31/31
killed; the survivors are equivalent).

- [x] registerRerunGuard (store_log.go ~2393) starts a new guard with every
  in-flight archive noted as archived, so an add that reads its dependents
  while a dependency's archive is appended but not settled still reruns
  them. Nothing tests it: mutant M27 (the loop body
  `g.noteArchived(k.String())` replaced by `_ = k`) passes the whole
  jobqueue package (rc=0, 1158s). Develop covered the equivalent race with
  test hooks (archiveGuardsSeenHook, dependentsGuardHook in develop's
  db.go). Decision (test only): add a test that holds an archive in flight
  (appended, not settled), registers the add's guard, and shows the
  dependent is rerun; it must fail under M27.
  - Red: M27 survives `go test` of the full jobqueue package at 915c9f93
    (s7a1/out/summary, M27 rc=0 secs=1158).
  - Fixed (test only): jobqueue/store_log_guard_test.go,
    TestLogStoreRerunGuardHeldBatches gains "Given running job d depending on
    dep group g, whose archive is held before its commit, then running job
    x's archive, appended behind it, the last archive decided": d's archive
    is held at its wal sync, x's archive decides and appends behind it (so
    the guards' scanKeys hold x alone, which is why the existing held-commit
    case, where d's archive is the last decided, could not tell M27 apart),
    then the add of m registers its guard and must still put d back, also
    after reopen. awaitInFlight waits for x's archive to be in flight. M27
    in a scratch copy fails it at the put-back assertion (Expected true,
    Actual false, store_log_guard_test.go:234); it passes as the code is.
  - Accepted on the orchestrator's check (c7809e14).

Batched with the 2g.3 gate failure fix.

## 2g.3 gate failure, 2026-12-11

Evidence: .docs/customdb/results/phase2-gate-2g3.md, Run 1 (soak of
5beb5f91), "Why `wr status -i portal -z --limit 1` grew".

- [x] `wr status -i <rep group> -z --limit 1` grows with the history, so
  item 2b.3's "independent of history size" does not hold and gate 2g.3
  fails: on the soak it took 59ms at the first start and 7.2s to 22.7s at
  the six starts from 17:27 (B2, the warm repeat, up to 25.1s), against the
  gate's 5s, with 1.45M completed `portal_*` jobs in 58 sealed segments.
  Root cause (jobqueue, unchanged at HEAD):
  `logStore.retrieveOldestCompleteJobsByRepGroup` ->
  `historyRead.selectOldest` walks every key of the rep group
  (`eachRepGroupKey`) and calls `offerArchived` on each, to fill
  `completeJobsPage.counted` for the "+ N other commands" counts; 2b.3 only
  bounded the decodes. For each key, `segRef` -> `histIndex.lookup`
  (store_history.go) binary searches the open segment and then every sealed
  segment newest first until it finds the key, though the postings cursor
  that produced the key names its segment, and `histFacetReader.facets`
  reads a facets frame per 16 blocks. Segments seal at a fixed size, so the
  work is about keys x newer segments: quadratic in a steadily growing
  history. Soak CPU profile: 76% of `handleGetByRepGroup` CPU in `segRef`'s
  binary searches, 15% in facets reads. `getrs` (`addRepGroupStatus` ->
  `segRef`) has the same shape (logged slow 25 times, up to 22.9s).
  2b.3's TestHistoryLimitQueryIndependentOfHistory missed it: one segment,
  and it asserts only decodes and record-block reads (and that `counted`
  is the whole history).
  - Red: TestRed2g3HistoryLimitQueryAcrossSegments
    (.docs/customdb/results/phase2-gate-2g3/red_2g3_histlimit_segments_test.go.txt,
    copied into a `git archive HEAD` tree as
    jobqueue/red_2g3_histlimit_segments_test.go; run with
    .docs/customdb/results/phase2-gate-2g3/red-histlimit.sh <tree>, i.e.
    `go test -count=1 -timeout 8m -run
    TestRed2g3HistoryLimitQueryAcrossSegments -v .` in jobqueue/). Rep
    group `grow`, 2,000 completions in each of 2 sealed segments, then of
    20, store reopened (cold footer cache): a limit 1 query at 10x the
    history must read under twice the facets frames and, warm, take under
    twice as long. At 915c9f93 on farm22-ibackup01, 3 of 3 runs: "Expected
    '40' to be less than '8'" and "Expected '81.247742ms' to be less than
    '6.052286ms'" (warm 26.4x-28.0x slower at 10x history in 10x segments,
    10.8x-12.7x in the same 2 segments; decodes stay 1). Rerun at cc369808
    (farm22-ibackup01, 3 of 3): 40-41 frames against 4, warm 79.7-81.1ms
    against 2.85-3.0ms (27.0x-28.4x).
  - Fixed: the query no longer visits each key. Each commit to a segment
    (histSegmentWriter.commit, so the folder, a conversion and a merge alike)
    derives, from the rglookups, modifies and completions it adds and the
    history before them, each rep group's count deltas by class (state, exit
    code, fail reason, lost) and an attribution of each key's newest
    completion to each rep group it newly counts in (seq, exact start and
    end, class): taken out of its rep groups before and put in those after,
    attributed anew on a new completion or after a modify of its key
    (histFoldDelta.derive, store_history_counts.go). The fold frame holds
    both, so recovery derives nothing; a sealed footer (version 5) holds
    their sum, a frame of each rep group's attributions sorted oldest-started
    first with each class's earliest bound, its rglookups by key (so a commit
    finds a key's rep groups; about 20 bytes an rglookup in memory), and, of
    a merged segment, the first segment it merged, so that inputs a
    compaction stopped before deleting stop counting. The index sums the
    sealed count deltas. The query (store_history_select.go) counts each
    class from those sums plus the open segment's, correcting them only for
    the keys whose answer differs from the folded one (overlay entries,
    rglookups and modifies not yet folded, and live keys with a history
    entry, a set the reducer keeps from what spec writers know, recovery
    finds once, store_records.go), retried until no commit to the open
    segment came meanwhile; it finds each group's oldest-started by merging
    attributions, oldest-started first, from the segments whose bound for a
    class it needs could come first, checking each against its key's newest
    completion. `getrs` without details counts the same way; with details it
    still visits each key (not a 2g.3 criterion). A query's group must now
    depend on a job's class alone (completeJobsQuery doc); every server
    grouper does, the bbolt recordings' replay answers by class, and the
    tests that grouped by times observe through the per-key walk, kept as an
    oracle in store_history_walk_test.go. Spec D2/D3 amended.
    developers/soak/dbstart/testdata/store.tar.gz regenerated with
    TestWriteDBStartFixture for footer version 5 (hist 640 -> 864 bytes;
    with the old tar TestRunPrintsBboltColumns fails on the version 4
    footer).
  - Tests: TestHistoryLimitQueryAcrossSegments (the red test made real: 1
    decode, 1 record block and no more footer sections at 10x the history in
    10x the segments, warm under 5x; 1 section each, warm 26-31us against
    35-50us); TestHistoryLimitQueryIndependentOfHistory over 0, 1 and 4
    segments, later segments completing jobs the first looked up;
    TestHistoryCountsAgreeWithWalk (24 generated histories of 160 steps:
    adds, re-adds of complete jobs, adds under another rep group while
    queued, archives with varied classes, some kept live to run again,
    deletes, modifies, folds, seals, reopens; every rep group's limited
    queries and status count equal the walk's after every step and in a
    crash copy every 20 steps); TestHistoryCountsSurviveCrashes (crash copies
    once a fold has written its records before committing, once committed
    before dropping them from memory, and once a seal is durable before it
    is published: recovered counts equal the walk's and the store's).
    Mutants killed: no take-out of a key's old class, no live-with-history
    set, no newest-completion check, modifies ignored, no re-attribution
    after a modify, unlooked keys counted, live keys kept live by their
    archive not noted, drops ignored in the open segment, fold frames
    without counts, sealed counts not summed at open (all by the two count
    tests), merged inputs counted twice (TestStoreCompactDirectory).
  - Numbers (1.5M completions of one rep group in 60 sealed segments,
    reopened, farm22-hgi01): limit 1 query 9.81-9.96s and 480 footer
    sections at cc369808, 7.1ms cold (2 sections) and 0.17-0.23ms warm after;
    status count 7.43-7.56s, 20-33us after. Open 301ms to 403ms and heap
    after open +46MB to +75MB (the rglookups by key). Folding 20,000 adds
    then their 20,000 archives with 60 sealed segments (farm22-hgi01):
    43-52ms and 202-216ms at cc369808, 103-119ms and 489-533ms after (the
    derivation searches each touched key in every segment, as an add's
    history check does), so about 0.6s of folder CPU a minute at 20,000
    completions a minute; add (0.72-0.79s) and archive (0.29-0.34s) of
    20,000 unchanged.
  - Gates (farmgate, all remote): test 1483 passed, race 1483 passed, lint
    0 issues (3 runs, fresh caches), vet 5 tag sets clean; speed PASS
    against the bbolt base (no benchmark or scenario worse by over 10% at
    p<0.05 beyond its limit; the only accepted entries are
    RepGroupFullDetails cold, item 15's existing limits).
  - Review round 2 (2026-12-11, FAIL), fixed 2026-12-13. Findings: (1) a
    count corrected for every live key with a history entry, store-wide,
    each by searching every segment, and retried until no commit came
    during it: 2.6s a count at 300 segments and 20,000 such keys, in any
    rep group, and a count racing the folder's commits never finished; (2)
    the open segment's frozen rglookups were never read by the count test
    (mutants M5, M6 survived); (3) a merge's attributions were never
    checked (M8 survived); (4) selectOldest's counts and attributions are of
    different states; (5) nothing tested the retry (M7 survived); (6)
    store_history_counts.go was 1,231 lines and cloned class strings four
    ways.
  - Fixed: what history has folded of the live keys with a history entry is
    kept by rep group and class (histLiveCounts, store_history_live.go):
    the reducer notes a key going live as unresolved and takes a resolved
    key out when it stops being live; each commit, under the open segment's
    lock, replaces what it holds of each resolved key the commit touches
    with what the commit's derivation found (histFoldDelta.folded) and
    counts itself (ver); the folder, at the start of each fold, resolves
    the unresolved keys in one pass of the segments. A count takes, with
    the overlay copy, that sum for its rep group, ver, the unresolved keys
    and the delta keys' liveness and resolved facts (histCountView), and
    corrects the segments' sums only for the delta keys (overlay entries,
    rglookups and modifies not yet folded: about a fold's worth) and the
    unresolved keys, searching the segments once for all of them, so its
    cost depends on neither the live keys outside them nor, otherwise, the
    segment count. It fails with errHistCountMoved if ver changed during it;
    viewHistoryCounting takes it again up to histCountTries (3) times, then
    once holding foldMu, so no commit can come and it always finishes. An
    attribution of a key live now does not stand (the walk's check).
    selectOldest documents that only its counts are of one state (4).
    Test seam histFreezeMinOverride; the count tests freeze after 4 keys,
    and the generator compacts the store (compactStoreDir) between steps.
    store_history_counts.go split: encoding in
    store_history_counts_encoding.go (441 lines), derivation and index in
    store_history_counts.go (808); histClass.owned is the one class
    string-ownership helper (five sites).
  - Red at c9ab7944 (farm22-hgi01): TestHistoryCountsIndependentOfLiveKeysAndSegments,
    3,000 live keys with a history entry in 60 segments: a count allocated
    151,336B against 3,368B (4 segments, no live keys) and took 55.7ms warm
    against 32us, the same with the live keys in another rep group.
  - Tests: TestHistoryCountsIndependentOfLiveKeysAndSegments (60 segments,
    3,000 live keys in the rep group or another: counts exact; a count
    allocates under twice and takes under 5 times what one of 4 segments
    and no live keys does; a limit 1 query allocates under twice what one
    of 60 segments without live keys does, as its selection notes each
    segment holding the rep group; green: about 4KB, 10-25us);
    TestHistoryCountOvertakenByCommits (logHistCountHook has a fold commit
    an archive of the rep group during each try that can: a status count
    and a limit 1 query take exactly 4 tries, 3 overtaken, and answer as
    the walk does); TestHistoryCountsAcrossFreeze (a key looked up again
    under its rep group after a freeze, and a key moved away then added
    under another, each completed before the next freeze, count as the
    walk does); TestHistoryCountsAgreeWithWalk and
    TestHistoryCountsSurviveCrashes with freezes and compactions.
  - Mutants (scratch copies, farm22-hgi01/ibackup01; regex the count,
    freeze, rerun and limit tests): killed M5 and M6 (by
    TestHistoryCountsAcrossFreeze, also at 2b1b683a with the new tests; the
    generator alone did not reach them), M8 (by the compacting generator,
    also at 2b1b683a), M7a no ver check, M7b retry without bound, M7c last
    try without foldMu, L1 commits not applied to resolved keys, L2 a key
    leaving not taken out, L3b resolver installs nothing, L4 delta keys'
    resolved facts not put back, L5 delta keys' liveness ignored, L6 live
    attributions standing, L7 keys going live not noted, L9 overlay keys'
    rep groups not searched, L11 no resolution in the folder. Survived: L10
    (no skip of an overlay entry older than the segments' newest completion
    of its key), which this round called equivalent, wrongly: it argued that
    the key is live from a re-add until the reducer applies the overtaken
    record, but an archive of a key that is not live writes its own spec
    record in the same block (decideArchive), so no re-add need make it
    live; review round 3 killed it (below).
  - Numbers (the review's bench, farm22-ibackup01, old = 2b1b683a with the
    new tests, back to back): 300 segments, 20,000 live keys in the rep
    group or another: status count 16-46us (review: 2.43-2.61s), limit 1
    query 0.38-1.74ms (2.48-2.59s), a count during folding 57-76us (not done
    after 90s). 60 segments, 20,000 live keys: count 16-29us against
    519-551ms, query 95-600us against 552-579ms, during folding 41us
    against 1.83s. 500 segments, 5,000 live keys: count 21-23us against
    1.06-1.29s, during folding 55us against not done after 90s. Folding
    20,000 adds then their archives: 60 segments 85-91ms and 348-354ms
    against 81-84ms and 339-396ms; 500 segments 169-185ms and 637-649ms against
    176-192ms and 621-655ms. Open of 300 segments x 1,000 and 118,000 live
    jobs 9.5-10.4s against 10.6-10.8s, 60 segments 1.00-1.03s against
    0.94-0.96s, heap after open 49MB and 37MB both.
  - comparableLogState leaves out liveCounts, which a reopen resolves
    afresh; soStateLikeReplay checks instead that it holds liveHist's keys,
    resolved or not.
  - Gates (farmgate, all remote): test 1486 passed, race 1486 passed, lint
    0 issues (3 runs, fresh caches), vet 5 tag sets clean; speed PASS
    against the bbolt base (accepted entries only RepGroupFullDetails cold,
    item 15's existing limits).
  - Review round 3 (2026-12-13, FAIL on test strength; no correctness bug
    found), fixed 2026-12-13. Findings: (F1) mutant L10 is not equivalent
    (see round 2's mutants above): a key not live, its completion unfolded,
    archived again with the appender's apply delayed, both completions
    folded and committed, then a count before the overlay drops them: count
    2 against the walk's 1; (F2) R14, a resolved key whose rglookup a chunked
    fold committed before its completion counted as if completed, survived
    the full package; (F3) histLiveCounts.names only grew until a restart;
    (F4) viewHistoryCounting's comment that a count "takes far less than a
    fold" is false after a reopen or a burst; (F5)
    TestHistoryCountsIndependentOfLiveKeysAndSegments asserted microsecond
    timing ratios; (F6, the orchestrator's) until the folder's next round
    after a reopen or a burst of re-adds, every count searched the segments
    for each unresolved key, 1.2s a count at 236,000 keys in 300 segments,
    paid again by each rep group (a web status seed, or many `wr status`).
  - Fixed: a count that finds at least histCountResolveMin (1,024) unresolved
    keys resolves them itself first, holding foldMu as the folder does
    (logStore.resolveLiveForCount, store_history_live.go); counts that come
    meanwhile wait for it, then find them resolved; below that, the per-key
    search costs less than waiting for a fold. The count view now leaves out
    every resolved delta key: the caller's lock makes a resolved key live, so
    its correction (put back what history folded of it, take the same out)
    was none, and searching for it after a burst of re-adds cost a search of
    every segment for each; putBackResolved and histFolded.countsIn were
    then dead and are gone, and the view carries the keys a count corrects
    for (histCountView.keys). histLiveCounts.names counts the histFolded
    naming each rep group and drops the name at none (release, on leave and
    on a commit's replacement). The comment says a count searches the keys
    history has yet to fold, and after a burst as many as the next round
    folds, bounded by the last try's wait for foldMu. histIndex.keySearches
    counts newestRefs' searches of a segment for a key (inert observability,
    as blockReads).
  - Red: TestHistoryCountsSearchForUnnotedLiveKeysOnce at 37064ab9 with the
    counter (farm22-hgi01): after a burst of 1,024 re-adds in 11 segments, a
    second count searched 6,524 times against 0, 8 counts at once 52,192
    against one search's 6,524, and after a reopen a second count 7,548
    against 0. TestHistoryLiveCountsForgetRepGroupsNoKeyNames at 37064ab9
    (farm22-ibackup01): names [a b c] against [b c]. The F1 and F2 tests
    pass at 37064ab9 (no production bug) and fail with L10 and R14 applied.
  - Tests: TestHistoryCountWhileAFoldOvertakesAnArchive (F1's scenario,
    asserting it is reached: the overlay copy holds the first completion and
    the segments a newer one; every rga query and count equal the walk's
    during and after the fold); TestHistoryCountBetweenChunksOfAFold (F2's,
    logFoldChunkRecords 1, asserting the key is resolved with an rglookup and
    no completion between the chunks); both in
    store_history_counts_race_test.go, via histCountsDisagreeDuringFold,
    which holds a fold after its first batch.
    TestHistoryCountsSearchForUnnotedLiveKeysOnce (1,024 re-adds in 11
    segments: the first count searches the segments once for them, later
    counts and limit 1 queries not at all, 8 counts at once once between
    them, and the same after a reopen; all exact).
    TestHistoryCountsIndependentOfLiveKeysAndSegments now asserts that 20
    counts and 20 limit 1 queries, from the first after the folder's round,
    search the segments for no key in any of its four stores, in place of
    the timing ratios; its allocation checks stay.
    TestHistoryLiveCountsForgetRepGroupsNoKeyNames (a commit moving a key to
    another rep group, and keys leaving, drop the names no key holds).
  - Mutants (scratch copies of the final tree under
    /nfs/hgi/wr/sb10-bigdb/customdb/g3fix3/, regex the count, limit, rerun,
    compact and live-count tests; unmutated passes): killed L10 (by the F1
    test), R14 (round 2's site, countsIn, is gone; its counterpart, add
    counting a key without a completion, by the F2 test), L3b, L11, F6a no
    resolve by a count, F6b resolved delta keys searched, F3a no release on
    leave, F3b no release on a commit. The cost test alone kills L3b (120,000
    key searches, against 0) and L11 (3,000). On the full package: L10 by
    the F1 test, R14 by the F2 test, L11 by the cost test, L3b by the names
    test (a first run stopped at TestReleaseAfterLost, "address already in
    use" on its manager port, so it was rerun).
  - Numbers (the review's bench, farm22-ibackup01, 300 segments x 1,000,
    118,000 live keys with a history entry in another rep group, a burst of
    118,000 re-adds; old = 37064ab9, back to back): after the burst, before
    a fold, status count 749ms and 831ms against 906ms (the first, which
    resolves) then 60ms, limit 1 query 877ms and 845ms against 40ms and 44ms;
    the fold after it 2.27s against 1.31s; after a reopen, before a fold,
    count 1.26s and 1.21s against 1.70s (resolving) then 25us, query 1.39s
    and 1.33s against 1.1ms and 0.40ms; the first fold after the reopen
    1.85s against 46ms. Steady and folded counts 17-49us both. What a count
    still costs after a burst, 40-60ms, is copying the overlay and its
    unfolded rglookups, about the next fold's worth.
  - Gates (farmgate, all remote): test 1490 passed (farm22-hgi01), race 1490
    passed (farm22-ibackup01), lint 0 issues (3 runs, fresh caches), vet 5
    tag sets clean; speed PASS against the bbolt base (farm22-ibackup01;
    accepted entries only RepGroupFullDetails cold, item 15's existing
    limits).
  - Review round 4 (2026-12-14, FAIL), fixed 2026-12-14. Finding: a count
    could wait on foldMu for a whole fold, which foldNow holds from its
    first chunk to its last, both to resolve many live keys with a history
    entry (resolveLiveForCount, round 3) and for its last try (round 2).
    The review's bench (300 segments x 1,000 completions, 118,000 live keys
    with a history entry, a backlog of N added and archived jobs, reopened
    with the folder running, counts and limit 1 queries looping from 1.1s):
    the first count waited for the whole backlog's fold, 11s at N=300,000
    and 40s at N=1M, growing with the backlog, where cc369808 took 7-10s a
    count; a 2.3GB wal backlog would pass the 60s ClientMinRequestTimeout.
    Red: TestZZRev3CountWaitsForWholeFold (a fold held at
    logFoldReadHook, 1,100 re-adds, a count): waited the 10s at 23bc6574.
  - Fixed: no count takes foldMu. Commits wait on a gate, not counts on
    folds: histLiveCounts.gate, an RWMutex each commit applies under
    (histOpen.applyFold, taken before the open segment's lock) and each
    resolve of live keys installs under, and that a count's last try, once
    commits have overtaken histCountTries tries, holds shared, so it waits
    for the commit or resolve in hand, then holds off the folder's next
    commit until it is done. resolveLive takes the gate itself, so the
    folder (holding foldMu) and a count (not) resolve alike, one at a time;
    a count racing close maps whatever reading history then fails with to
    errDBClosed (closedOr), in place of the foldClosed guard it read under
    foldMu. So that commits of other rep groups never overtake a count, a
    commit no longer counts itself in one ver but in the vers of the
    buckets (64, by FNV-1a) of the rep groups whose counts it may change:
    histFoldDelta.derive notes in rgMask each touched key's rep groups
    before and after it (those before of a key with no completion before or
    in the commit, which it does not search, need not be noted: no count
    counts the key by them, and a count reads them only for a completion of
    the key newer than the commit, whose copy holds the commit's modifies of
    it too). A count of a rep group reads its bucket's ver. foldMu still
    makes folds one at a time and guards foldClosed, the open segment,
    foldTo, foldLagFrom and foldBacklog for the folder; checkpoints, seals,
    merges, compaction and stopFolder are unchanged, as none took foldMu
    for a count's sake; commits still happen only in the folder holding
    foldMu, and resolveLive's assumption that history does not change while
    it reads and installs now holds by the gate.
  - With no wait left, a count's own cost after a reopen with a backlog
    showed: it searched every sealed segment for every overlay key, 7.5-8.8s
    a count at N=1M with the folder paused (profile: newestRefs and
    lookupRGsOf 83%). newestRefs and lookupRGsOf now walk, of each sealed
    segment, whichever is shorter of its keys (rglookups) and the keys
    sought, galloping through the other, and histLiveCounts.view builds the
    count's keys as a sorted slice rather than two maps: 1.2-1.6s a count
    at N=1M paused, against 7.8-8.5s at 23bc6574 (farm22-hgi01). The same
    walk serves derive: a fold of the 1M backlog with no counts running
    took 33.5s against 37.7s at 23bc6574.
  - Red at 23bc6574 (farm22-hgi01): TestHistoryCountDuringAHeldFold, the
    review's red made behavioural (a status count and a limit 1 query each
    must finish while a fold is held after reading its chunk, with 1,100
    re-adds unresolved, and count as the walk does): "Expected true, Actual
    false" (not finished after 10s) for both; green after (0.3s).
  - Tests: TestHistoryCountDuringAHeldFold; TestHistoryCountDuringABacklogFold
    (a backlog of 20 jobs of the rep group folded a record a chunk by one
    foldNow, stepped a chunk at a time through logFoldReadHook: a status
    count and a limit 1 query, each try overtaken by one chunk's commit,
    take histCountTries+1 tries, the last with the next commit waiting at
    the gate (a pending writer, seen by TryRLock), answer as the walk does
    at that point, and return with the fold still going; counters, not
    clocks); TestHistoryCountOvertakenByAModify (a commit that only takes a
    completion out of the rep group, a modify of a re-added job, overtakes
    a count, which is taken again and counts as the walk does);
    TestHistoryCountRacingCloseFailsClosed (a count resolving 1,024 keys
    after a reopen, the store closed and its segment files gone meanwhile
    via logHistResolveHook, fails with errDBClosed, the read itself failing
    otherwise); TestHistoryCountsSearchOpenSegmentForUnnotedLiveKeys (with
    history in the open segment alone, the first count searches it once for
    each of 1,024 re-added keys, the next for none: covers the open segment
    term of keySearches, the KSOPEN mutant);
    TestHistoryIndexSearchesAgreeKeyByKey (6 generated histories: newestRefs
    and lookupRGsOf of 1 key to all keys, some absent, agree with each key
    searched alone, with segments smaller than the batch so both walks
    run). histRaceHook now asks the gate, not foldMu, whether a commit can
    come.
  - Comments: viewHistoryCounting and resolveLiveForCount now state the
    bound: no count waits for a fold; the last try waits for the commit or
    resolve in hand; a try after a burst or reopen with a backlog costs
    about reading the overlay's keys.
  - Mutants (scratch copies of the final tree under
    /nfs/hgi/wr/sb10-bigdb/customdb/g3fix4/, mut.sh; regex the count, limit,
    rerun, compact and live-count tests, then the full package with
    -failfast; unmutated passes both): GATECOMMIT (a commit applies without
    the gate) killed by TestHistoryCountDuringABacklogFold, targeted and
    full; GATECOUNT (the last try without it) by it and
    TestHistoryCountOvertakenByCommits; FOLDMULAST (the last try holding
    foldMu again) by TestHistoryCountDuringABacklogFold (targeted, the
    during tests; in the wider regex it hangs
    TestHistoryCountOvertakenByCommits, whose hook folds in the count's
    goroutine, and was stopped by hand); FOLDMURESOLVE (a count resolving
    under foldMu again) by TestHistoryCountDuringAHeldFold, targeted and
    full (a first full run stopped at TestKilledLostJobSparesItsSecondRun,
    "the server's publication gave up", a port taken while another full run
    shared the host, so it was rerun alone); NOFALLBACK (no last try) by
    TestHistoryCountOvertakenByCommits, targeted and full; NOCLOSED (no
    closedOr on the count's resolve) by
    TestHistoryCountRacingCloseFailsClosed, targeted and full; NOMASK
    (commits bump no ver) by TestHistoryCountOvertakenByCommits;
    MASKNOBEFORE (only the rep groups after a commit noted) by
    TestHistoryCountOvertakenByAModify, targeted and full (a first full run
    stopped at TestClientTokenReload, the same port collision, and was rerun
    alone); SEGFOUND (the segment-side walk overwrites a newer find) by
    TestHistoryCountsAgreeWithWalk; SEGRGWANT (it ignores want) by
    TestHistoryIndexSearchesAgreeKeyByKey; L10 and R14 still by their round
    3 tests, targeted and full; KSOPEN by
    TestHistoryCountsSearchOpenSegmentForUnnotedLiveKeys, targeted and full.
  - Numbers (the review's bench, farm22-hgi01, back to back; worst count
    and limit 1 query from 1.1s after the reopen, and when the backlog was
    folded): N=300,000: 0.79s and 0.72s, folded at 13.1s; 23bc6574 11.1s
    and 11.1s, 12.6s; cc369808 7.6s and 8.1s, 5.1s. N=1M: 2.46s and 2.26s,
    folded at 54.1s; 23bc6574 37.9s and 37.9s, 39.2s; cc369808 10.2s and
    11.3s, 16.2s. With the folder paused after the reopen (N=1M): a count
    1.2-1.6s against 7.8-8.5s, and the fold of the backlog alone 33.5s
    against 37.7s. Round 2's bench (REV_LIVE=118000, REV_BURST=118000)
    against 23bc6574: steady counts 27-64us against 39-44us; after the
    burst, before a fold, the first count (which resolves) 393ms against
    959ms, then 27ms against 43ms, limit 1 queries 27-29ms against 42-43ms;
    the fold after the burst 0.91s against 1.43s; 100 counts with the
    folder running worst 33ms against 133ms; after a reopen the first count
    789ms against 1.63s, then 27us against 33us; folded counts 22-139us
    both.
  - Open: with counts looping without pause through a 1M backlog's fold,
    the fold took 54s against 39s at 23bc6574, whose counts were blocked
    for the whole fold instead of running: each try of a count copies and
    sorts the 1M-key overlay (about 2.4s of CPU and a few hundred MB of
    garbage), and a count overtaken by commits takes up to histCountTries+1
    (4) tries, so up to four times that, so the folder shares the CPU and
    the collector with them. The fold alone
    is faster than at 23bc6574. A count of a rep group whose own backlog is
    being folded is overtaken by each chunk's commit, so its last try holds
    off the next commit for its own duration (about 1.5s at 1M); counts of
    other rep groups never hold the folder.
  - Gates (farmgate, all remote): test 1496 passed (farm22-hgi01), race 1496
    passed (farm22-ibackup01), lint 0 issues (3 runs, fresh caches,
    farm22-hgi01), vet 5 tag sets clean; speed PASS against the bbolt base
    (farm22-ibackup01; accepted entries only RepGroupFullDetails cold, item
    15's existing limits). The first launch put race and speed on the local
    host (farm22-ibackup01's load from other users over half its CPUs); they
    were stopped by PID and relaunched there once its load fell. A first
    speed run, sharing its host with race, flagged QueueLifecycle/groups=100
    +10.6% (p=0.014); the queue package and its tests depend on nothing this
    round changed (go list -deps -test), and the rerun alone passed.
  - Review round 4 (2026-12-14, FAIL on cost; no counting error in 32,000
    generated overtakes), fixed 2026-12-14. Findings: (F1) after a reopen
    with a backlog over 200 rep groups (the review's seed bench, 300 segments
    x 1,000, 118,000 live keys, N added and archived jobs over 200 rep
    groups, counts of big and the 200 looping while a probe adds and
    archives 100 jobs every 250ms), the worst count took 30.9s at N=1M
    (cc369808 9.3s), the fold 4m49s (17.6s at cc369808), 73 of 201 counts
    finishing within it: the 64 buckets were all bumped by every chunk, each
    try copied and sorted every overlay key, and the last held the gate for
    as long; (F2) job paths stalled 7-8s (cc369808 58ms):
    histOpen.lookupRGsOf held the open segment's lock across 943k keys, each
    visiting every rep group of the builder, so the folder queued for the
    lock and adds behind it; (F3) mutants ALLMASK, BUCKET0, NEWESTSEG,
    LOOKUPSEG, NEWESTKEYS and LOOKUPKEYS survived, keySearches could not
    tell a walk from a search, and RESOLVENOGATE was killed only by a cost
    assertion; (F4) stale comments, a 103-column line, the Open note left out
    the 4-try multiplier, and TestHistoryCountDuringABacklogFold asserted an
    exact bump count; (F5) a 1M backlog's fold with no counts took 45.2s
    against 17.6s at cc369808, from round 1's derivation searching every
    segment for each key it folds; (F6) TestOwnMemoryMB failed 2 of 2 full
    runs under load on farm22-ibackup01.
  - Fixed: the store keeps what history has folded of each pending key, one
    with a record history has yet to fold (an overlay entry, an unfolded
    rglookup or modify) or live with a history entry (histPending,
    store_history_live.go, in place of histLiveCounts): its folded rep
    groups and newest folded completion (seq, start, end, class), interned
    so that its maps hold no pointers, indexed by rep group: byRG, the
    resolved keys a count corrects for, under each rep group they are folded
    under; adj, the class sums of the others (live with a history entry and
    no unfolded record), which a count takes out in one go. The reducer
    tracks a key as it becomes pending and forgets it once it is not (a
    fold's drops note each key once, at the end, notePendingDropped);
    recovery resolves every pending key in one pass of the segments
    (resolveRecovered); the folder resolves the keys newly pending at the
    start of each chunk, and a count those it finds if 1,024 or more are
    (as round 3); each commit replaces what it holds of each key it touches
    with what its derivation found. Versions are exact, by rep group (vers,
    a map under the histPending's lock, forgotten past 65,536 rep groups
    behind a floor): a commit bumps those of the rep groups of each key it
    touches, before and after, as it begins and again as it ends, noting
    them meanwhile in committing, so a commit of other rep groups never
    overtakes a count, and a count that read history while a commit of its
    rep group was half applied is taken again (histCountView.dirty). A
    count (viewCounting) copies, under the store's lock, adj, its version
    and the keys of byRG[R], R's unfolded rglookups and the unresolved keys
    (cands), then reads each one's overlay entry, liveness, rglookup and
    modify, and what histPending holds of it, 1,024 keys per hold of the
    store's lock, searching the segments only for those unresolved; each
    key's correction depends on its own state alone (correctCount), so the
    batches may read it at different moments, and a key in adj is in no
    count's cands. So a count costs its rep group's own pending keys: a
    count of big during a 1M backlog of other rep groups reads none
    (countKeyReads), and a 201-group seed reads each key of the backlog
    about once. A status count builds no copy of the overlay; a selection
    indexes the keys it read (indexCountKeys).
  - The commit's derivation takes what history held of each key it touches
    from histPending, searching the segments only for keys the reducer had
    yet to apply (derive, foldedBefore); its keys are in log order, so it
    sorts only those it searches; one-rglookup keys share one slice of
    their rep group. A commit applies to the open segment under the
    segment's lock and changes histPending after letting it go, 1,024 keys
    per hold of histPending's lock, so adds, whose history check reads the
    open segment, wait for neither. The open segment's builder keeps its
    recent rglookups by key (recentRGs), so a key's rep groups and a drop
    of them cost its own rglookups, not every rep group's (F2), and a
    freeze merges them into its rglookups by key rather than sorting all of
    them again (mergedInv). histOpen.lookupRGsOf holds the segment's lock
    1,024 keys at a time.
  - Lock order: histPending.gate, then the store's lock, then the open
    segment's lock, then histPending.mu, a leaf; nothing holds two of the
    last three but the reducer (the store's lock, then the open segment's,
    to check a key's history, or histPending.mu, to note a key) and a
    count's batch (the store's lock, then histPending.mu). A commit holds
    the gate, takes the segment's lock to apply and lets it go, then takes
    histPending.mu a batch at a time, so the segment's lock is never held
    while histPending.mu is waited for (round 4 held both, and held the
    segment's lock for the whole of histPending's change); a resolve holds
    the gate, reads the segments (their lock a batch at a time) and
    installs under histPending.mu; a count's last try holds the gate
    shared, then takes the others as any try does; a fold's drop holds the
    store's lock a batch at a time and histPending.mu per key under it. No
    holder of the gate waits for anything that waits for the gate.
  - Tests (store_history_counts_speed_test.go, counters, not clocks):
    TestHistoryCountNotOvertakenByOtherRepGroups (the review's: a fold of
    rep group other committed during a count of race: one try);
    TestHistoryCountReadsItsOwnPendingKeys (3,000 jobs over a, b and c
    unfolded and resolved: a count of grow reads none of them, of a its
    1,000, neither searches the segments);
    TestHistoryFoldTakesResolvedKeysFromPending (a fold of 500 resolved
    archives and 50 re-adds in 20 segments searches the segments for none);
    TestHistoryCountSearchesForFewKeysAndWalksForMany (10 unresolved keys
    over 3 segments of 3,000: searched, no segment
    walked; 800 over 40 of 20: walked, at most the last segment's 20
    searched; keySearches now counts searches and keyWalks the entries
    walked, by newestRefs and lookupRGsOf both);
    TestHistoryOpenSegmentFindsRepGroupsByKey (10 keys' rep groups in an open
    segment of 300 rep groups examine 10 rglookups);
    TestHistoryOpenSegmentLetsGoBetweenBatches and
    TestHistoryCountLetsGoBetweenBatches (seams logHistOpenBatchHook and
    logHistCountBatchHook: the open segment's lock, and the store's, are free
    between batches); TestHistoryResolveRacingACommit (the review's
    RESOLVENOGATE race, seam logHistResolveReadHook: a fold held at read is
    let go during a count's resolve, and must not commit before the resolve
    installs); TestHistoryCountDuringAHalfAppliedCommit (seam
    logHistCommitHook: with the segment changed and histPending not yet, the
    segment's lock is free, and a try is taken again or answers as the walk
    does; 20 against 10 without the dirty check);
    TestHistoryFoldOfAKeyNotedMidChunk (a re-add under rgb applied during a
    fold's chunk, after the folder resolved, and the job archived then:
    counts of rga and rgb answer as the walk does before the next fold).
    TestHistoryPendingForgetsRepGroupsNoKeyHas (interned sets and classes
    are let go once no key has them). TestHistoryCountDuringABacklogFold now
    asserts that the commit its last try held off goes on, not a count of
    bumps (F4). pendingDisagreements, in the crash and replay comparisons,
    checks histPending tracks exactly the pending keys, each for why it is.
    Tests adapted: a reopen now resolves at open, so its first count
    searches nothing (TestHistoryCountsSearchForUnnotedLiveKeysOnce), and
    TestHistoryCountRacingCloseFailsClosed resolves re-adds without a
    reopen.
  - Numbers (the review's seed bench, zz_rev4_seed_test.go with a profile
    and dump option only, farm22-hgi01, back to back, 2026-12-14; cc =
    cc369808, r4 = 986ba8db; "fold" is when the backlog was folded,
    "probe" the worst add-and-archive of 100 jobs):

    | N=1M                  | new        | r4         | cc        |
    |-----------------------|------------|------------|-----------|
    | worst count (seed)    | 125ms      | 29.3s      | 9.29s     |
    | fold with counts      | 28.2s      | 4m39.8s    | 18.5s     |
    | fold, no counts       | 24.0s      | 45.2s (rv) | 17.0s     |
    | probe with counts     | 144ms      | 7.19s      | 74ms      |
    | probe, no counts      | 62ms       | -          | 98ms      |
    | reopen                | 19.8-20.3s | 18.6s      | 17.6-17.7s|

    | N=300k                | new        | r4         | cc        |
    |-----------------------|------------|------------|-----------|
    | worst count (seed)    | 41ms       | 5.04s      | 7.83s     |
    | fold with counts      | 8.0s       | 41.1s      | 6.0s      |
    | fold, no counts       | 7.0s       | -          | 5.5s      |
    | probe with counts     | 54ms       | 1.35s      | 69ms      |
    | probe, no counts      | 82ms       | -          | 50ms      |
    | reopen                | 13.3-14.0s | 13.0s      | 12.4s     |

    The 1M r4 row is from the run of the same set an hour earlier (b2):
    farm22-hgi01 rebooted during each of the two later r4 1M runs, so it
    was not run a third time; r4's no-count fold is the review's 45.2s
    (rv). Big's count, at the top of every seed, was never the worst
    (under 125ms at 1M) against 9.3s at cc. The worst 201-group seed took
    1.2s at 300k and 2.0s at 1M (the backlog's keys, about once). Run to
    run the worst probe varies:
    over three earlier 1M runs of the same code it was 102ms, 142ms, 212ms,
    366ms and 527ms (one probe in 90, at 15s into the fold) against cc's
    64-137ms; before histPending changed after the open segment's lock was
    let go it was 212-366ms (see below). The review's rev3 bench at 1M
    (worst count and limit 1 query, folder running from 1.1s): 53ms and
    94ms, backlog folded at 20.6s, against r4 3.08s and 2.28s at 58.2s and
    cc 10.9s and 12.0s at 16.2s. Its rev2 bench (REV_LIVE=REV_BURST=118000)
    against r4: steady counts 40-46us (r4 27-81us); after the burst of
    118,000 re-adds of big, before a fold, the first count 568ms (r4 457ms),
    then 144ms (r4 37ms) and limit 1 queries 162-164ms (r4 36-42ms), as each
    reads big's 118,000 unfolded rglookups; the fold after it 0.70s (r4
    0.94s); 100 counts with the folder running worst 41ms (r4 35ms); after a
    reopen the first count 30us (r4 765ms, its resolve) and the first fold
    58ms (r4 51ms).
  - Mutants (scratch copies under /nfs/hgi/wr/sb10-bigdb/customdb/g3fix5/,
    mutants.py and mut.sh; targeted: the count, limit, rerun, fold,
    recover, crash and compact tests; full: the whole jobqueue package with
    -failfast, one run per host at a time; unmutated runs pass both). The
    review's survivors, adapted: VERALL (every rep group's version moves
    with every commit; ALLMASK and BUCKET0) killed by
    TestHistoryCountNotOvertakenByOtherRepGroups, targeted and full;
    NEWESTSEG, NEWESTKEYS, LOOKUPSEG and LOOKUPKEYS by
    TestHistoryCountSearchesForFewKeysAndWalksForMany, targeted and full;
    RESOLVENOGATE by TestHistoryResolveRacingACommit and
    TestHistoryCountsSearchForUnnotedLiveKeysOnce, targeted, and the latter,
    full. This round's: CANDSALL (a count reads every pending key) by
    TestHistoryCountReadsItsOwnPendingKeys and the walk tests, full first by
    TestStatusSummaryWithoutDecodingHistory; DERIVESEARCH (derive ignores
    histPending) by TestHistoryFoldTakesResolvedKeysFromPending, targeted
    and full; DIRTYOFF (no check of a half-applied commit) by
    TestHistoryCountDuringAHalfAppliedCommit, targeted and full;
    ENDUNDEROMU (histPending changed under the open segment's lock) by the
    same test, which a first version of it hung on, now failing at once;
    RECENTALLRGS (the builder visits every recent rep group for a key) by
    TestHistoryOpenSegmentFindsRepGroupsByKey; OPENBATCHOFF and
    COUNTBATCHOFF (one hold for all keys) by the let-go tests; DERIVEWANT
    (derive skips the rep groups of a key it searched with no completion)
    survived the first set and is killed by TestHistoryFoldOfAKeyNotedMidChunk,
    added for it; VERNONE, RGSAFTERONLY (only the rep groups after a commit
    move), CANDSNOBYRG, CANDSNOUNRES, COUNTEDLIVEONLY (adj takes keys with
    an unfolded record), NONDELTALIVE, SEQCHECK (round 3's L10 at its new
    site), COMMITNOSET, NOTEDROPSKIP, RECOVERNORESOLVE, GATECOMMIT,
    GATECOUNT, NOFALLBACK and INVNODROP (a freeze keeps dropped rglookups)
    by the count, walk, crash and freeze tests, targeted. TRACKNOOVERLAY (no
    note in putOverlay) survives and is equivalent: applyComplete notes the
    key through noteLiveHist right after, whenever it makes an overlay entry
    of a live key, and an overlay entry it replaces is of a key tracked
    already. The review's 200-seed overtake stress
    (zz_rev4_overtake_test.go): 32,000 overtakes, 8,752 counts taken again,
    0 disagreements.
  - TestOwnMemoryMB (F6): a load-matched A/B on farm22-ibackup01, ten busy
    loops (load 10.6-11.3), three full jobqueue runs each, alternating, with
    the test logging the heap at its first sample: this tree failed 2 of 3
    (diff 124MB, 134MB passing, 121MB; the heap's idle but unreleased
    124MB, 139MB, 143MB), cc369808 3 of 3 (126MB, 125MB, 127MB; 142MB,
    149MB, 142MB). Not this tree: the test samples its own memory, calls
    debug.FreeOSMemory, then samples with its 256MB child, so whatever idle
    heap the earlier tests left is let go between the two samples, and the
    excess it asserts (128MB) shrinks by it; under load the scavenger lags
    and leaves about 120-150MB. A fix is to call FreeOSMemory before the
    first sample too (an incidental issue, not changed here). The other
    failure in the A/B runs: TestMovedOnRunner once in this tree, "the
    server's publication gave up" (a known flake under load).
  - Gates (farmgate, all remote): test 1506 passed (farm22-hgi01, on the
    final tree), race 1506 passed (farm22-ibackup01), lint 0 issues (3
    runs, fresh caches, farm22-hgi01), vet 5 tag sets clean (farm22-hgi01);
    speed PASS against the bbolt base (farm22-ibackup01; accepted entries
    only RepGroupFullDetails cold, item 15's existing limits). The first
    combined run's lint found goconst on the last test's rep group names,
    fixed by taking them from histCountsRepGroups; test and race were then
    run again on the final tree.
  - Open (F5, not met): the fold without counts is 1.41 times cc's at 1M
    (24.0s against 17.0s) and 1.27 times at 300k (7.0s against 5.5s), from
    45.2s at r4; the target was about 1.2. Profile of the 1M fold
    (farm22-ibackup01, folder CPU 19.0s against cc's 12.9s): the commit's
    derivation 1.3s (round 1's design: what each key's records change),
    histPending's changes at commit 2.0s and at the drop 1.6s, the
    builder's count deltas and attributions 0.7s more than cc's, the freeze
    0.35s more; the rest is cc's. Each pending key of a backlog costs about
    ten operations on maps of a million keys between derivation, commit and
    drop, most of them cache misses. What would lift it: (a) forget at
    commit a key whose every unfolded record the commit covers (by log
    position, which recovery would have to note per key during replay), so
    the drop does nothing for it, about 2s at 1M; (b) derive no count deltas
    at fold time but at seal, which changes footer and fold-frame formats;
    (c) accept it: at soak rates (a few hundred items a second) the added
    cost is about 3ms a second of folder CPU, and the backlog folds at about
    40,000 jobs a second. The fold with counts looping is 1.17 times the
    fold without at 1M and 1.14 at 300k (target met).
  - Open: after a burst of re-adds of a rep group's completions, before
    the folder's next chunk, each count of that rep group reads its unfolded
    rglookups (144ms at 118,000, r4 37ms), as the design direction asked
    (a count costs its own unfolded keys); r4 instead searched them in the
    segments from a sorted copy.
  - Review round 5 (2026-12-14, FAIL; no counting error found, counts about
    100 times cc369808's), fixed 2026-12-15. Findings: (F1) a count or limit
    1 query of a rep group whose own backlog the folder was folding stalled
    job paths and the folder (the review's own-backlog bench,
    zz_rev5_own_test.go: 300 segments x 1,000, 118,000 live keys, a 1M-job
    backlog of rep group backlog, reopened, a count and a limit 1 query of
    backlog looping 200ms apart while a probe adds and archives 100 jobs
    every 250ms: fold 45-63s against cc369808's 20s, worst probe 0.9-2.6s
    against 0.11s, worst count 4.7-6.1s, worst query 30-40s): every chunk's
    commit overtook a count of the rep group, whose last try held the gate
    for as long as the count took; histOpen.standingAttrs filtered and
    sorted every attribution of the rep group in the open segment (the whole
    backlog) holding the segment's lock, which the folder's commit and the
    adds behind it queued for; (F2) the non-equivalent survivors BEGINNOBUMP,
    FLOORZERO, RECENTONLY and UNLOOKNONOTE, ENDFIRST untested, ENDNOBUMP
    equivalent; (F3) histPending.keys kept the room of a backlog's keys
    (about 62MB after 1M) until a restart; (F4) viewHistoryCounting's
    comment.
  - Fixed, counts: no count is taken again, and none holds the gate but
    one that first resolves 1,024 or more unresolved keys (round 3's
    resolvePendingForCount, which holds it across its search; corrected in
    round 7). A count holds histPending.applyMu shared only while it takes
    the segments' sums of its rep group and starts a watch of commits
    (watchCounts,
    histWatch). Each commit, holding applyMu, changes the open segment and
    logs a record of what it makes history hold folded of each key it
    touched and what it held before (histKeyFolded.before, from the
    derivation; histPending.applyCommit), then, holding the gate alone,
    changes histPending a batch at a time, noting in the record how many
    keys it has applied (endCommit); the reducer and histPending note each
    key whose standing in a count's maps (byRG, the rep group's unfolded
    rglookups, unresolved) changes while a count watches (moves). The sums
    hold each commit logged before the watch; the watch starts at the first
    key the commit in hand, if one is, has yet to apply to histPending, and
    the count takes those keys out of its sums (histWatch.unset), so the
    sums agree with histPending at the watch and a count waits for no more
    than a commit's change of the open segment. A count gathers its keys
    from those maps and reads what it needs of each as it takes it, holding
    the store's lock and histPending's for 256 keys at a time (histGather);
    then takes again, a batch at a time, the keys that moved meanwhile, the
    last batch in the same hold as it takes adj and the log's position, so
    its keys and adj are of that moment (settle), and adds to the sums what
    the commits logged since its watch changed until then. After it has
    read its keys, each key a commit since its watch touched answers with
    what history holds after the last such commit, and the sums take in
    what the commits since the view changed of its keys, both from one look
    at the log (histCountView.foldedSince, committedSpans). The versions
    (vers, verFloor, committing, beginCommit, the dirty check) and
    histCountTries are gone; the gate makes commits and resolves one at a
    time. Each commit lets go of the log's records and moves no watch needs.
  - Fixed, selection and memory: the open segment's builder holds each rep
    group's attributions as runs, each sorted oldest-started first
    (histAttrRuns, store_history_attrs.go): derive sorts a commit's
    attributions, the commit adds them as a run of each rep group under the
    segment's lock, and the folder merges a last run at least half as long
    as the one before into it outside the lock and installs the merge under
    it (histOpen.compactAttrs), so a rep group has about the log of its
    attributions' number of runs. A selection takes the runs under the lock
    and merges them as cursors (histOpen.attrRuns), checking an attribution
    it comes to against the builder under the lock alone
    (histOpen.attrStands); its current attributions (of the keys it
    corrected for) are a heap, not sorted (histCurrents). Overlay entries
    hold their complete record's start time and class, interned
    (logHistory.start and class, internedHistClass), set by the write path,
    replay and a checkpoint's backlog alike, so neither a count nor a
    selection decodes a job to learn its class; a selection decodes only the
    jobs it returns (overlayOfSelected). A count holds, of each key, only
    what it needs (histCountKey: seq, times, interned class, lookedUp).
    histPending's writers (endCommit, install, foldedOf, the drop's notes)
    hold their locks for histPendingBatch, now 256, keys at a time.
    histPending remakes keys and done, and each byRG map, once they hold an
    eighth of their peak (shrinkDue, from 1,024 keys). The other maps a
    backlog fills let go of it already: the overlay, unlooked and each rep
    group's unfolded rglookups are remade by logState's drops (shrunk), the
    builder's maps at each freeze; the moves are copied as each commit
    trims them, and the log holds only the last commit's record while no
    count watches.
  - Lock order: histPending.gate, then its applyMu, then the store's lock,
    then the open segment's lock, then histPending.mu, then its watchMu,
    then its movesMu, a leaf (the reducer notes a move holding the store's
    lock alone). A commit holds the gate from before it changes the open
    segment until it has changed histPending, and applyMu only while it
    changes the open segment (o.mu) and logs its record (mu); a resolve holds
    the gate while it reads and installs. A count takes no gate: it holds
    applyMu shared only in watchCounts, where it takes the open segment's
    lock for its sums and histPending.mu, watchMu and movesMu to start its
    watch, each for O(1) work; after that it takes the store's lock and
    histPending.mu shared for 256 keys at a time, histPending.mu shared once
    to read the log, and the open segment's lock only to take its runs and
    check one attribution. No count holds a lock across its rep group's
    backlog, nor waits for a commit's change of histPending; the folder
    merges runs outside every lock.
  - ENDNOBUMP, BEGINNOBUMP, FLOORZERO: with no versions there is no end
    bump, begin bump or floor; their scenarios are tested behaviourally
    below. ENDFIRST (histPending changed before the open segment) now
    breaks the watch's unset: a count would take keys out of sums that do
    not hold them; it is in the mutant table.
  - Red at f4f84b72 (farm22-ibackup01, the tests below that compile there,
    renamed, red6/): TestHistoryLimitQueryDecodesNoUnfoldedClass decoded
    1,003 jobs against 3; TestHistoryPendingLetsGoOfItsPeak (200,000 keys
    then) held 30.5MB of a 30.5MB peak against under 3.8MB;
    TestHistoryCountOvertakenByCommits and TestHistoryCountDuringABacklogFold
    took 2 tries against 1. The own-backlog bench is F1's red (below). All
    green after. A stress of this round's own (zz_fix6_stress_test.go: a
    100,000-job backlog folded with the folder running, a status count and a
    limit 1 query looping) caught a defect of an intermediate version, which
    read the log twice for one count (5 to 32 counts in 10,000 to 27,000
    over by multiples of 256, a commit batch): 0 wrong in 25,302 after, and
    in 38,926 with the final design; it is committed small as
    TestHistoryCountsDuringABacklogFoldAreExact.
  - Tests: TestHistoryCountOvertakenByCommits (3 commits of the rep group
    after the count read its keys: one try, a count and a limit 1 query as
    the walk did before them, the walk after differing);
    TestHistoryCountDuringABacklogFold (a backlog folded a record a chunk:
    commits of the rep group between the count's batches and after its
    reads, the gate free at both, one try, as the walk does, the fold still
    going); TestHistoryCountDuringAHalfAppliedCommit (10 and 513 jobs: a
    count started before a fold's commit, let go once the commit has changed
    the open segment, or the first batch of histPending, finishes while the
    commit holds the gate, as the walk does then; a count started once the
    commit has changed the open segment, or the first batch of histPending,
    finishes before the commit goes on, as the walk after: red at
    4d2e06f2, whose count waited for the whole commit; the same for jobs
    whose completions history had folded, added and archived again, so the
    commit replaces a folded completion: UNSETNOBEFORE answers 0 of 10, and
    WATCHATEND, a watch from the log's end, 256 of 513);
    TestHistoryCountSumsAndWatchAgree (a fold begun once a count has taken
    its sums changes neither the open segment nor histPending before the
    count's watch starts, and the count answers 10, as the walk; with the
    count's applyMu taken out, APPLYNOLOCK, it answers 0);
    TestHistoryCountViewedBeforeACommitBegan (BEGINNOBUMP's scenario: one
    try, 10); TestHistoryCountWatchOutlivesOthers (FLOORZERO's counterpart:
    a commit, then two whole counts, during a count, which still counts
    it); TestHistoryCountsKeyLookedUpAcrossAFreeze (RECENTONLY's: the
    review's test); histPendingDisagree (UNLOOKNONOTE's: the review's
    invariant, histPending against the segments, the store's pending keys
    and itself) after every step of TestHistoryCountsAgreeWithWalk;
    TestHistoryCountsAtSeamsAgreeWithWalk (the review's seams generator, 8
    histories of 100 steps: an operation or fold at a count's watch, batch,
    open batch, view and count seams answers as the walk before or after; a
    count started before a fold and let go at its half-applied commit, its
    first batch of histPending, or a resolve's read finishes as the walk
    then; 1,001 operations, 236 folds, 558 counts let go; a selection's
    steps are left out, as an operation then may leave a group short, as
    selectOldest documents); TestHistoryCountGathersKeysThatMoveMeanwhile (a
    fold during a count's gathering moves 612 re-added keys from its keys to
    adj: as the walk, 300; 44 without moves);
    TestHistoryCountsDuringABacklogFoldAreExact (20,000 folded with counts
    and limit 1 queries looping: every one exact);
    TestHistoryCountLetsGoBetweenBatches (both locks free at every batch);
    TestHistoryLimitQueryReadsFewOpenAttributions (20,000 attributions in 40
    commits: a limit 1 query reads at most 30, histOpen.attrReads);
    TestHistoryLimitQueryLetsGoOfTheOpenSegment (the open segment's lock is
    free at each of the selection's steps, over 500 passed over, seam
    logHistSelectHook); TestHistoryLimitQueryDecodesNoUnfoldedClass (1,000
    unfolded archives in 3 classes: 3 decodes);
    TestHistoryPendingLetsGoOfItsPeak (500,000 resolved keys, all but 100
    forgotten: under an eighth of the peak's heap). New seams:
    logHistWatchHook, logHistSumsHook, logHistCommitBatchHook,
    logHistSelectHook.
    TestHistoryQueryRerunDuringQuery's selection case re-adds at the count
    hook, as no class read reads a frame any more.
  - A first version of this round held the gate shared for the sums and
    the watch, as round 5 did: seeds of 201 counts ran at 169 a fold at
    300k against f4f84b72's 638, and at 194 against 491 with the gate taken
    out of the count, same host (the gate's writer waits made every count
    wait for a whole commit). Hence applyMu and histWatch.unset.
  - Own-backlog bench (zz_rev5_own_test.go, farm22-hgi01, back to back with
    f4f84b72 and cc369808, 2026-12-14/15; new = 89909d0d's code, whose
    later changes add tests and a nil hook check): at 1M,
    worst probe 214 and 205ms (f4 2.08s, cc 233ms); fold 31.1 and 30.7s,
    without the count loop 23.5s (1.31 times; f4 51.2s, 2.2 times; cc
    17.5s); worst count 1.75 and 1.78s (f4 6.22s, cc 52.0s); worst limit 1
    query 1.98 and 2.03s (f4 35.2s, cc 66.5s); the worst of each is one of
    the first, while the folder starts on the backlog's first million keys;
    after them counts take 0.8-1.3s. At 300k: worst probe 137 and 96ms (f4
    440ms, cc 58ms); fold 8.5 and 8.5s, without counts 7.5s (1.13 times; f4
    12.0s; cc 5.5s); worst count 481 and 535ms (f4 1.63s, cc 14.8s); worst
    query 539 and 595ms (f4 9.34s, cc 19.1s).
  - Other benches against f4f84b72 (farm22-hgi01, back to back; two pairs
    each for seed and steady): seed (zz_rev4_seed_test.go) at 1M worst seed
    1.86 and 1.77s (f4 2.05 and 1.83s), worst count 158 and 115ms (116 and
    114ms), worst probe 142 and 103ms (359 and 130ms), but seeds completed
    in the fold 640 and 573 (f4 990 and 1,162); at 300k worst seed 1.15 and
    1.15s (1.17 and 1.16s), worst count 24 and 22ms (31 and 42ms), seeds
    428 and 189 (106 and 97). Steady (zz_rev5_steady_test.go) at 25k/min
    worst count 17 and 23ms (f4 30ms), worst seed 1.01 and 1.02s (1.11s),
    worst batch 46ms (50ms), seeds 38,282 and 38,708 (47,320); at 100k/min
    worst count 39 and 27ms (33ms), worst seed 0.99 and 1.03s (0.86s),
    worst batch 76 and 78ms (88ms), seeds 34,493 and 35,256 (42,155). The
    worst latencies hold; the throughput of counts does not (see Open).
    zz_rev3_backlog_test.go at 1M worst count 105ms and query 116ms (f4 87
    and 89ms; this round's earlier trees 22-87ms); zz_rev2_bench_test.go as
    f4 (burst count 212ms against 176-633ms, fold 0.76s against 0.79s, 100
    counts with the folder running worst 32ms against 30ms, reopen 11.9s
    against 13.9s).
  - Memory at 1M (zz_rev5_seed_test.go REV_HEAP): at reopen 528MB (f4
    497MB: each overlay entry's start and class), after the fold 433MB
    (f4 490MB: histPending's keys remade, F3).
  - Mutants (scratch copies under /nfs/hgi/wr/sb10-bigdb/customdb/g3fix6/,
    mutants7.py and mut.sh; targeted: the history, count, limit, rerun,
    fold, recover, crash, checkpoint and compact tests; full: the whole
    jobqueue package with -failfast, one run per host at a time; the
    unmutated tree passes targeted). The review's: RECENTONLY by
    TestHistoryCountsKeyLookedUpAcrossAFreeze and the walk tests, targeted,
    full by TestHistoryCountsAgreeWithWalk; UNLOOKNONOTE by
    TestHistoryCountsAgreeWithWalk (histPendingDisagree) and
    TestLogStoreCheckpointBacklogLikeTheWAL, targeted, full by the latter;
    ENDFIRST (histPending changed before the open segment) by
    TestHistoryCountDuringAHalfAppliedCommit and
    TestHistoryCountsDuringABacklogFoldAreExact, targeted; BEGINNOBUMP,
    FLOORZERO, ENDNOBUMP, VERALL and DIRTYOFF have no code left to mutate
    (no versions, no dirty check), their scenarios tested as above; L10 by
    TestHistoryCountWhileAFoldOvertakesAnArchive, targeted and full; R14 (a
    key with no folded completion corrected as looked up) by 8 count tests,
    targeted, full first by TestReliable2HoldingRunnerArchiveAccepted (its
    rep group's status missing). This round's, each a mechanism reverted:
    APPLYNOLOCK (a count takes no applyMu) by
    TestHistoryCountSumsAndWatchAgree, targeted and full; UNSETOFF (no
    unset taken out) by the half-applied and exact-backlog tests, targeted
    and full; UNSETNOBEFORE (unset's before not put back) and WATCHATEND (a
    watch from the log's end) by the half-applied test's re-archived case
    (UNSETNOBEFORE survived the set before that case was added); WATCHNOLOG
    (no record logged) and TRIMALL (each commit drops every record) by 7
    count tests each, WATCHNOLOG full by TestHistoryCountOvertakenByCommits;
    LOGBATCHLATE (a record's set ahead of histPending), VIEWNOSINCE (the
    commits between watch and view not added) and SPANALL (each logged key
    put in the sums, not only those after the view) by the half-applied and
    exact-backlog tests; NOCFC (no correction for commits after the view),
    CFCALLKEYS (every logged key, not only the count's) and UNWATCHALL (a
    watch's records dropped) by TestHistoryCountOvertakenByCommits and
    others; CFCNOREPLACE (a corrected key keeps the state it was read with)
    by TestHistoryCountOvertakenByAModify, the seams and exact-backlog
    tests; R14WATCH (a logged key without a completion counted) by the
    half-applied, seams, exact-backlog and watch tests; MOVESOFF (no moves
    noted) by TestHistoryCountGathersKeysThatMoveMeanwhile and the seams
    test, targeted, full by TestHistoryCountsDuringABacklogFoldAreExact;
    SETTLEOFF (moved keys not taken again) by the same three; GATHERHOLD
    (one hold for all keys) by TestHistoryCountLetsGoBetweenBatches;
    RUNSNOCOMPACT by TestHistoryLimitQueryReadsFewOpenAttributions;
    RUNMERGE (runs merged newest first) by 6 tests; SELECTLOCK (the
    selection holds the open segment's lock across its steps) deadlocks
    TestHistoryCountsDuringABacklogFoldAreExact (timed out); OPENSTANDSOFF
    (an attribution taken without checking the builder) by
    TestHistoryCountsAtSeamsAgreeWithWalk alone; HEAPNOSIFT by 4 tests;
    NOCLASS (replay sets no class) by 15 tests; NOSHRINK by
    TestHistoryPendingLetsGoOfItsPeak. None survives.
  - Gates (farmgate on 89909d0d, all remote): test 1517 passed
    (farm22-hgi01), race 1517 passed (farm22-ibackup01), speed PASS
    against the bbolt base (farm22-ibackup01; accepted only
    RepGroupFullDetails cold, item 15's existing limits), lint 0 issues in
    3 runs with fresh caches (farm22-hgi01; a fourth fell back to the local
    host on hgi01's load, also 0, not counted); vet clean on the 5 tag sets
    (farm22-hgi01).
  - Open (F1, not met in full): at 1M the fold with the count loop is 1.31
    times the fold without (30.7-31.1s against 23.5s; 1.13 at 300k, target
    about 1.2), and the worst limit 1 query is 1.98-2.03s (target under
    2s; the worst count, 1.75-1.78s, and the probe are met). Both come from
    each count and query reading every pending key of the rep group (the
    backlog's million, about 2us a key), which the folder's commits
    contend with for the store's lock and histPending's in 256-key holds.
    What would lift it: (a) keep, per rep group, the sums of what
    histPending holds of its resolved keys without an overlay entry, so a
    count reads only the keys a record has yet to fold or that are live,
    not the whole backlog; (b) let a limit 1 query correct only the keys
    its selection meets, rather than gather every key a count needs; (c)
    accept: the probe and the job paths no longer wait.
  - Open: counts' throughput under load is below f4f84b72's, the worst
    latencies not: seeds completed during a 1M fold 573-640 against
    990-1,162, and steady 16-18% fewer seeds (35,256 against 42,155 at
    100k/min). CPU profiles: in the 1M seed bench (farm22-ibackup01) the
    count path costs 185us a count against 92us, the gathering of keys 135us
    against f4's 62us; in steady at 25k/min, 20.8us against 16.3us, nearly
    all of it searchUnresolved (18.7us against 14.7us a count), as more
    keys are unresolved when counts come. Options: (a) cheaper reads per
    gathered key (countingKey looks each key up in seven maps); (b) resolve
    pending keys for counts from fewer than histCountResolveMin; (c)
    accept.
  - Open: the probe at 300k is 96-137ms against cc369808's 58ms (1.7-2.4
    times, under 500ms); at 1M 205-214ms against 233ms.
  - Review round 6 (2026-12-15, FAIL), fixed 2026-12-15. Findings: (F1) a
    count searched the open segment for a key it had yet to resolve after a
    commit had changed the segment but not histPending, while its sums and
    its read of the log were of before the commit: off by one either way
    (the review's two mid-commit reds, 0 against 1; 1-2 wrong in 4,000
    counts of a loop without hooks; why
    TestReliable2HoldingRunnerArchiveAccepted could fail); (F2) a count that
    had read a job's overlay entry took, once a commit folded a newer
    completion of it, what history held after that commit, so the key
    counted as overtaken and in neither (0 against 1); (F4) under folds alone
    a limit query's counted fell one short (5 in 227,340 with F1 patched);
    (F5) a watch spanned the selection and decode, and its log and moves were
    let go only at the next commit (121MB held across a 200k fold); (F6)
    stale references, "none holds the gate" false, classCounts' "never mixes
    two states" false, store_history_read.go at 1,661 lines. The review's
    generators gave 4 wrong of 195,882 (FoldStorm) and 6 of 7,200
    (StepStorm) at 5a1a9404.
  - Fixed, design (store_history_view.go, new: the count's view, its watch
    and its gathering, out of store_history_read.go, now 1,385 lines, and
    store_history_live.go). Invariants:
    (I1) a count reads each of its keys, its state and what histPending holds
    folded of it, in one hold of the store's lock and histPending's (both
    shared), so the two are of one moment;
    (I2) the watch hears, in the hold in which it happens, of every change
    that could make a read key's folded state differ from the sums, or put a
    key the sums would answer for wrongly in the count's maps unread: each
    batch of a commit, in the same hold of histPending.mu in which it changes
    histPending (endCommit), adds what it changes of the rep group's sums to
    the watch's delta and puts each of the count's keys it touched in
    retake; histPending puts in retake a key that enters byRG under the
    rep group by a resolve or a commit (set), or that enters or leaves adj
    (renote), and each of the count's keys that a resolve puts in adj (set;
    missing here until review round 7 found it, see below). No other change
    needs a note: a key that leaves the count's
    maps otherwise is still answered as the count read it, one moment of
    it, which the sums hold unless a commit touched it; a key that enters
    unresolved or the store's unfolded rglookups of the rep group once the
    count has passed them answers as history holds it folded, its answer
    from before, until a resolve or commit changes that, which notes it;
    (I3) histPending never takes a key out of a map of byRG and puts it back
    unless its standing changes, which notes it: a count ranges over those
    maps between holds, and Go may skip a key taken out and put back
    meanwhile (found by the storms at 1 key a batch: a commit touching a
    resolved key under unchanged rep groups, and a change of why a key is
    pending that left it counted or not, each did so, unnoted; set and
    renote now leave such a key in place);
    (I4) the count settles in one hold in which it has read again every key
    in retake and none is left, and takes adj and adds delta to its sums: no
    commit or note comes during a hold (each needs one of the two locks
    exclusively), so the sums, adj and each key's folded state are of that
    moment, F;
    (I5) the sums start, under applyMu shared, as the segments' sums less
    what the commit in hand has yet to apply to histPending, which the watch
    hears of as it applies, so sums plus delta is history as histPending
    holds it at F;
    (I6) the keys the store had yet to resolve when read are searched in the
    segments after F; from F each commit notes in the watch what history held
    of each such key before it (the first commit's alone) before it changes
    the open segment (applyCommit), and the commit in hand at F, whose unset
    part the sums lack, comes first; the count reads those notes after its
    search, so a key a commit touched answers as history held it at F, and
    one none touched with the search, which then equals it.
    So each key answers as at one moment and the sums hold it as the count
    answers for it; the keys the view does not hold answer as history held
    them at F, as the sums do (classCounts' comment now says so). The round
    6 log, its positions, moves list, foldedSince and correctForCommits are
    gone: what history holds after a commit never replaces what the count
    read with a key's state (F2), and the search never sees a commit the
    notes miss (F1).
  - Fixed, decode (F4): decodeSelected checked each candidate with
    archivedJob against the store now, skipping one whose newest completion
    had a later seq than the entry the count put in, or that the index no
    longer found where it looked: still complete at the count's moment, but
    taken out of counted. selectedJobs decodes the entry the count put in
    (the overlay copy's) or the segments' newest, leaving out (and taking
    out of counted) only one live now, as develop's decodeArchivedJobs did;
    a group that takes to zero is left out, as selectOldest leaves out a
    group of none (the StepStorm found a "true:0" group where the walk after
    had none).
  - Fixed, steady throughput: after its search, a count resolves in
    histPending each key it searched for that no commit has touched since it
    settled (histPending.installSearched; I6's note before the segment change
    makes the check exact), so the counts after it, and the folder's next
    resolve, need not search for it again; before, every count searched the
    segments for each unresolved key until the folder's next chunk (76% of a
    steady count's CPU in the profiles of 5a1a9404 and of this round's first
    version). A key the in-hand commit or a later one touched, then
    forgotten and added again before the install, is not resolved with it.
  - Fixed, memory (F5): a watch holds its count's keys that a commit or
    note touched (a set: one entry a key however many commits touch it), the
    delta of its rep group's classes and, once settled, what history held of
    each of its unresolved keys; histPending keeps no record of commits but
    the last (whose unset part a count starting mid-commit reads). The watch
    ends once classCounts has searched for the count's unresolved keys, if
    any, so a selection and decode hold none.
  - Lock order: histPending.gate, then applyMu, then the store's lock, then
    the open segment's lock, then histPending.mu, then watchMu, a leaf. A
    commit holds the gate; holds applyMu while it records itself and tells
    the settled watches (histPending.mu, watchMu), then changes the open
    segment (its lock); then, under the gate alone, takes histPending.mu and
    watchMu per batch. The reducer takes the store's lock, then
    histPending.mu (note), and through it watchMu (renote). A count takes
    applyMu shared, histPending.mu shared and watchMu in watchCounts
    (O(classes)); the store's lock and histPending.mu shared, with watchMu
    inside, per 256 keys while it gathers and settles; watchMu alone to read
    its notes after its search; histPending.mu and watchMu per 256 keys to
    install what it searched; no lock across its search. No count waits for
    a commit's change of histPending, holds a lock across its backlog, or
    holds off the folder but while it takes its sums; one that first
    resolves 1,024 or more unresolved keys holds the gate across that search
    (round 3's resolvePendingForCount), waiting for the commit in hand, then
    holding off the next for one search; round 6's "none holds the gate" is
    corrected above.
  - Red at 5a1a9404 (the review's reds made behavioural, run there with this
    round's test file; farm22-ibackup01): 6 failures of
    TestHistoryCountOfAKeyResolvedMidCommit (its three cases, a status count
    and a limit 1 query each) and 4 of
    TestHistoryCountOfAJobArchivedAgainDuringIt (two cases, both kinds), each
    "Expected: 1, Actual: 0". Green after, with the cases added since.
  - Tests (store_history_view_test.go):
    TestHistoryCountOfAKeyResolvedMidCommit (a key the count holds
    unresolved, the count held once its counts begin or as it searches, let
    go once a fold's commit has changed the open segment; the same with the
    archive applied after the fold's resolve; a count made while that commit
    is in hand); TestHistoryCountOfAJobArchivedAgainDuringIt (both
    completions folded in one commit, and each in its own);
    TestHistoryCountOfAKeyTwoCommitsTouch (the commit in hand at settle and a
    later one both touch the key: the first's before stands);
    TestHistoryCountSearchesAsACommitApplies (a count let go to search once
    a commit has changed the open segment, before the commit goes on);
    TestHistoryCountGathersKeysResolvedMeanwhile (300 resolved and 300
    unresolved keys, resolved once the count has passed byRG: 600);
    TestHistoryCountSearchesEachUnresolvedKeyOnce (a count of rga searches
    for 20 unresolved keys and resolves them; a count of rgb then searches
    for none); TestHistoryCountResolvesNoKeyACommitTouched and
    TestHistoryCountResolvesNoKeyOfTheCommitInHand (a key folded, forgotten
    and added again between the count's search and its install, by a later
    commit or by the commit in hand at settle, stays unresolved, and
    histPending agrees with the segments); TestHistoryCommitLetsGoBetweenBatches
    (a commit of 513 keys lets go of histPending's lock 3 times);
    TestHistoryCountWatchHoldsNoCommits (a limit query held in its
    selection, with and without unresolved keys of its own, watches nothing
    while a 5,000-job backlog folds in 100-record chunks; a count held in its
    gathering holds no more than its own 300 keys; neither leaves a watch
    registered); the review's generators,
    TestHistoryCountsDuringAFoldStormAreExact and
    TestHistoryCountsDuringAStepStormAgreeWithWalk, and its loop without
    hooks, TestHistoryArchiveThenCountLoopIsExact, each run at 256 keys a
    batch and at 1 (histPendingBatchOverride, a test seam, read through
    histBatch), 3 seeds of 20 and 12 steps and 300 jobs a goroutine by
    default; WR_HIST_STORM_SEEDS, WR_HIST_STORM_STEPS, WR_HIST_STORM_LOOP and
    WR_HIST_STORM_BATCH soak them. The two decode cases of
    TestHistoryQueryRerunDuringQuery now also assert the group is left out of
    counted. New seams: logHistApplyHook, logHistSearchHook,
    logHistSearchedHook.
  - Storms and loop on the final code (farm22-hgi01 at 256 keys a batch,
    farm22-ibackup01 at 1, each with mutant runs alongside): FoldStorm
    1,178,622 and 1,038,140 counts, 0 wrong (240 seeds of 60 steps);
    StepStorm 54,000 and 54,000 counts, 0 wrong (300 seeds of 60 steps;
    294,947 and 304,101 commits and 18,190 and 18,105 operations during
    counts); loop 44,000 and 44,000 counts, 0 wrong. An earlier version of
    this round passed at 256 (1,488,581 FoldStorm counts) but failed at 1
    (233 wrong in 1,087,521): I3's defect, found by instrumenting a
    failing count (a key in byRG it never took); fixed, 0 wrong.
  - Mutants (scratch copies on the farm hosts' local disk, as /nfs/hgi was
    full: /tmp/sb10-g3fix7 on farm22-hgi01 and farm22-ibackup01; targeted:
    the history, count, limit, rerun, fold, recover, crash, checkpoint,
    compact and status-summary tests with -failfast; storm: the two storms
    and the loop, 20 seeds of 40 steps, at 1 key a batch; the unmutated
    tree passes targeted). Killed, by: the review's set, adapted —
    MOVESETRGS (FoldStorm), MOVERENOTE (seams), SETTLEONCE, RETAKENOREAD,
    RETAKENODROP, GONEIGNORED (backlog-fold exact), SETTLERELOCKLAST
    (FoldStorm, 30 wrong), INKEYSNOUNRES (survives, below), COUNTNOLIVE
    (TestStoreFoldReplay), UNSETSIGN, UNSETNOBEFORE, UNSETALL, WATCHATEND,
    ENDFIRST (half-applied), APPLYOUTSIDE (FoldStorm), UNWATCHKEEP and
    WATCHINGNODEC (watch test), NOREMADEDONE and RGNOSHRINK (peak test),
    ENDCOMMITHOLD (commit batches); round 6's four, never confirmed on the
    full package — OPENSTANDSOFF (seams), ENDFIRST, SELECTLOCK
    (TestHistoryLimitQueryLetsGoOfTheOpenSegment), UNSETNOBEFORE; this
    round's — SETTLENODELTA, COMMITNODELTA, COMMITNOBEFORE, READAPPEND
    (half-applied), COMMITNORETAKE, RETAKENEWONLY, DROPNOGONE (backlog-fold
    exact), READNOUNRES (few keys), GATHERHOLD (let go between batches),
    TELLBEFORESET (the runtime's concurrent map check), REWINDNONE,
    REWINDAFTER, REWINDIGNORED (overtaken by commits), REWINDLAST (archived
    again), UNSETREWINDOFF, SETTLENOUNSET, REWINDBEFORESEARCH (mid-commit),
    UNSETREWINDLAST, DECODEOLD (two commits touch), INSTALLOFF (searched
    once), INSTALLNOCHECK (a commit touched), INSTALLALL (the commit in
    hand), NOTEAFTERAPPLY (searches as a commit applies), APPLYNOLOCK
    (TestHistoryCountsSearchForUnnotedLiveKeysOnce), SEARCHSEQONLY (agree
    with walk), DECODENOLIVE and DECODEKEEPZERO (rerun during query),
    WATCHNOEND (watch test), SETREINSERT (storm mode only: 14 wrong in
    90,572 FoldStorm counts at 1 key a batch; the suite's default sizes
    catch it only sometimes). Survived: INSTALLRESOLVED (install over a key
    resolved since) is equivalent: a resolve or a commit's set of a key
    with no commit since the count settled installs what the count's search
    found, and a commit since, or one in hand at settle, the install
    skips; INKEYSNOUNRES (a retaken key still unresolved counted as out of
    the maps) is equivalent: a key the count retakes was resolved by the
    commit or set that noted it, or renoted, which notes only a resolved
    key; RENOTEREINSERT (a renote that keeps a key counted or not still
    takes it out of byRG and puts it back) survived 90,398 FoldStorm counts
    at 1 key a batch: such a renote needs a liveness change of a pending key
    while a count ranges over byRG, which the storms rarely make; the code
    leaves the key in place, as set does. Mutants of the notes this round
    removed as redundant (MOVEFORGET, MOVERESOLVED, MOVENEW, MOVEDROPLOOKUP,
    MOVELOOKUP, the held-key and adj notes, the early end of the watch)
    each survived this round's mutant runs, as I2 says why they need no note,
    so they were taken out.
  - Numbers (farm22-hgi01, quiet, back to back, 2026-12-15; new = this
    round's code before its last changes, which leave a key in place where
    it was taken out and put back, drop redundant notes and a map lookup per
    note, and read the batch size through histBatch; 5a = 5a1a9404, f4 =
    f4f84b72, cc = cc369808; two runs each):

    | Own-backlog, 1M (zz_rev5_own_test.go) | new          | 5a          | cc     |
    |---------------------------------------|--------------|-------------|--------|
    | fold with the count loop              | 37.1, 35.1s  | 35.1, 33.1s | 20.1s  |
    | fold without counts                   | 29.1, 27.1s  | 27.1s       | 14.6s  |
    | ratio                                 | about 1.29   | about 1.26  | -      |
    | worst count                           | 1.80, 1.68s  | 1.78, 1.70s | 51.0s  |
    | worst limit 1 query                   | 2.04, 1.97s  | 2.05, 1.99s | 65.5s  |
    | worst probe                           | 206, 180ms   | 145, 201ms  | 174ms  |

    | Steady, 25k/min (zz_rev5_steady_test.go) | new              | 5a             | f4             |
    |------------------------------------------|------------------|----------------|----------------|
    | seeds                                    | 269,422; 287,966 | 37,547; 37,970 | 47,924; 50,128 |
    | worst count                              | 13.2, 13.7ms     | 17.7, 18.1ms   | 20.8, 17.0ms   |
    | worst seed                               | 14.3, 19.1ms     | 1.02, 1.27s    | 1.03, 1.16s    |
    | worst add+archive batch                  | 52.8, 58.1ms     | 95.0, 53.5ms   | 48.7, 72.5ms   |

    | Seed, 1M (zz_rev4_seed_test.go) | new          | 5a          | cc     |
    |---------------------------------|--------------|-------------|--------|
    | seeds during the fold           | 4,543; 4,891 | 1,290; 795  | 2      |
    | backlog folded at               | 32.5, 29.6s  | 31.1, 28.5s | 19.5s  |
    | worst seed                      | 1.22, 1.08s  | 2.18, 1.78s | 17.5s  |
    | worst count                     | 99, 87ms     | 98, 83ms    | 8.84s  |
    | worst probe                     | 89, 84ms     | 124, 100ms  | 90ms   |

    Profiles (farm22-ibackup01, under load): at 300k the own-backlog and
    seed benches spend the same CPU on counts as 5a (6.92s against 6.94s);
    at 1M a commit spends about 1.4s more telling the watches (endCommit,
    3.41s against 2.03s: the count's key map looked up per key it folds).
  - Memory (the review's logmem scenario, a 200,000-job backlog folded while
    a limit query is held; farm22-ibackup01): held in its selection, no
    watch and nothing held, heap 66MB (74MB before the fold; the review
    measured 195MB held at 5a1a9404); held in its gathering, one watch
    holding no keys, 66MB.
  - Full package, mutants (-failfast, one run a host at a time; farm22-hgi01
    and farm22-ibackup01): killed OPENSTANDSOFF
    (TestHistoryCountsAtSeamsAgreeWithWalk), ENDFIRST and UNSETNOBEFORE
    (TestHistoryCountDuringAHalfAppliedCommit), SELECTLOCK (deadlock:
    TestHistoryCountsDuringABacklogFoldAreExact ran to the 42m timeout),
    INSTALLOFF (TestHistoryCountSearchesEachUnresolvedKeyOnce),
    INSTALLNOCHECK (TestHistoryCountResolvesNoKeyACommitTouched),
    REWINDBEFORESEARCH (TestHistoryCountOfAKeyResolvedMidCommit). A first
    INSTALLNOCHECK run stopped at TestAddWarnings, "the server's publication
    gave up" (a known flake), and first UNSETNOBEFORE and REWINDBEFORESEARCH
    runs lost their temp HOME when their queue was stopped; all three were
    rerun alone. The full package on the final code without mutants failed
    only TestOwnMemoryMB, twice, each with mutant runs alongside on
    farm22-ibackup01 (the known flake under load, round 6's A/B);
    TestReliable2HoldingRunnerArchiveAccepted passed in both.
  - Gates: farmgate, every gate remote, logs under an NFS home directory as
    /nfs/hgi was full (no fallback to the local host in the runs counted):
    test 1530 passed, 27 skipped (farm22-hgi01, on the final tree); race
    1530 passed (farm22-ibackup01, on the final tree); speed PASS against
    the bbolt base (farm22-ibackup01; accepted only RepGroupFullDetails
    cold, item 15's existing limits; on the tree before the last, test-only,
    change); lint 0 issues in 4 runs with fresh caches (farm22-hgi01, the
    last on the final tree); vet clean on the 5 tag sets. The first combined
    run's lint found 17 issues (function lengths and complexity of this
    round's code, and test style), fixed by the refactors above; the next
    run's race gate found a data race in the step storm's hook, which read a
    variable before checking it ran on the count's goroutine (test only),
    fixed; test and race were then run again. Gates stopped midway were
    stopped by their exact PIDs.
  - Disk: /nfs/hgi had 2-7GB free throughout (production shares it), so no
    tree, mutant copy, bench or soak of this round wrote to it: all ran on
    the farm hosts' local disk; the scratch trees of g3fix5, g3fix6 and
    g3rev6 (about 13GB, logs and tests kept) were deleted, and the farmgate
    logs went to an NFS home directory.
  - Open: the fold with the count loop at 1M is about 1.29 times the fold
    without (ruling about 1.3; 5a about 1.26), and the worst limit 1 query
    1.97-2.04s (ruling about 2s; 5a 1.99-2.05s): each commit now tells the
    counts that watch which of their keys it touched, looking each folded
    key up in each watching count's key map, about 1.4s of folder CPU over a
    1M fold with a count of that rep group always watching; what would lift
    it: the count reading the commits' records at its own holds, with a
    bound on what a lagging watch pins. RENOTEREINSERT survives (above). The
    benches ran on this round's code before its last changes (listed above);
    the storms, loop, mutants and full-package runs ran on the final code
    but for the lint refactors that followed (decodeSelected's uncount,
    set's refold, installSearched's and searchUnresolved's helpers, no change
    of behaviour), which the gates below ran on.
  - Review round 7 (2026-12-15, FAIL), fixed 2026-12-15. Findings: (F1) a
    key a resolve put in adj while a count read it was taken out of the
    count twice: by adj and by the count's own correction. I2 said a key
    enters adj only by a commit or a renote, which each note it; but
    histPending.set puts a key in adj when a resolve resolves it (the
    folder's resolve at a chunk's start, resolvePendingForCount, and
    installSearched at the end of another count), and noted a move only for
    a key it put in byRG. Round 7 had taken out 5a1a9404's note of a key
    leaving unresolved (MOVERESOLVED) as redundant, as no test made a key
    unresolved and counted (live with a history entry, no record history
    has yet to fold). An add of a member of a dep group makes such keys: it
    puts back the group's archived dependents with spec and state records
    but no rglookup. The count, its sums less adj, then searched for the
    key's folded completion and took it out again: short by one a key
    (Expected: 20, Actual: 10 in the review's reds; status counts clamp at
    0). (F2, cost) the worst limit 1 query at 1M own backlog measured
    2.31/2.11s at af460b83 against 1.76/1.95s at 5a1a9404. (Test gap) the
    storm generators made no put-backs, so no storm could kill MOVERESOLVED.
    Non-blocking note, ruled on: counts are exact per key, not atomic
    across one write of many keys (below).
  - Fixed, F1 (store_history_live.go, store_history_view.go): set notes,
    for each watch yet to settle whose count read the key (its cset holds
    it), a key a resolve puts in adj (histPending.resolvedToAdj): resolved
    now, counted, and unresolved before. The count reads it again in its
    settle, finds it in none of its maps, and drops it, so only adj takes
    it out. movedIn's and histWatch's comments now list every way a key
    enters adj. I2 as round 7 stated it is corrected: a key enters adj by a
    commit (which puts each of the count's keys it touched in retake), by a
    renote from byRG under the rep groups it notes, or by a resolve of a
    counted key, which resolvedToAdj notes for each count that read it.
  - Path audit (every change of a key's membership in byRG, adj or
    unresolved, against "the watch hears of each change that could make a
    read key disagree with the sums"):
    - noteLocked of a key not tracked (an add, a re-add, a put-back, an
      archive's overlay entry): enters unresolved, no note. A count that
      has passed unresolved answers for it as history holds it folded, as
      the sums do; a count that read it before it was forgotten keeps that
      read (take skips a key cset holds) until a resolve or commit notes it.
    - renote that changes whether a key is counted: byRG to adj or back,
      movedIn under its folded rep groups; retake drops it (now in adj) or
      reads it (now in byRG). An unresolved key's renote changes no map (its
      rep group set is 0), and its resolve notes it.
    - renote that does not: the key stays in place (I3).
    - set by a resolve (install: the folder's chunk start and
      resolvePendingForCount; installSearched; resolveAll at recovery, with
      no count): unresolved to byRG, movedIn; unresolved to adj, this
      round's resolvedToAdj; unresolved to neither (no folded rep groups,
      or counted with no completion): the count's search finds the same
      folded state the sums hold, no note needed (a note would drop it,
      also exact).
    - set by a commit (setTouched): every key of the count's it touched is
      put in retake (committed), whatever map it moves to; a resolved key
      under unchanged rep groups stays in place (I3); one that enters byRG
      under new rep groups is also noted by movedIn.
    - forget (a delete, a fold's drop, a key no longer pending): leaves
      byRG, adj or unresolved, no note: the count's read is of one moment
      and the sums hold its folded state unless a commit touched it
      (noted); a key forgotten from adj was in no count's keys, as no count
      holds a resolved counted key (gather takes none; a read of one in
      retake drops it).
    - delete of a live re-added or put-back job: renote (liveHist to not)
      or forget, above.
    - shrink (remade byRG maps and unresolved): a count's range goes on
      over the old map, unchanged since; keys that enter the new one are
      noted as above; ones that left are read as they are now.
    - commit batches: endCommit's setTouched and committed in one hold of
      mu (I2, I4).
  - Ruling (the owner's): counts are exact per key, not atomic across one
    user write of many keys: a count during a delete of 5 jobs may answer
    a value between before and after. A status read concurrent with a bulk
    change may show part of it. classCounts' comment now says so.
  - Red at af460b83 (farm22-hgi01):
    TestHistoryCountOfAPutBackKeyResolvedMeanwhile, the review's zz_rev7_adj_test.go made behavioural, failed its three
    cases (a status count and a limit 1 query during whose gathering the
    folder's resolve resolves the put-back keys; a status count during
    whose gathering another count searches for and installs them), each
    "Expected: 20, Actual: 10". Green after. The review's hookless test
    (zz_rev7_adjfolder_test.go, folded with its sibling
    zz_rev7_adjloop_test.go) is TestHistoryCountsWhilePutBacksResolveAreExact
    (store_history_putback_test.go): status counts looping in 4 goroutines
    while the real folder resolves 1,000 put-back keys, and 8 concurrent
    status counts that each may search for and install 600, at 256 keys a
    batch and at 1; WR_HIST_STORM_PUTBACK soaks it (10 rounds by default).
    At af460b83 with this round's test file, 400 rounds at 256: 2 wrong in
    4,973,070 folder-loop counts and 9 wrong in 3,200 concurrent counts.
  - Tests, generators (store_history_counts_test.go,
    store_history_pending_test.go, store_history_view_test.go): one in
    three of the generated commands is a dependent, of one of two shared
    dep groups and of a dep group of its own (ownDepGroup). step gains an
    operation, addMember of a shared dep group, which puts back every
    archived dependent of it in one write; histSeamOne gains a seventh
    kind (histSeamKinds), histSeamPutBack, which puts back one archived
    dependent by an add of a member of its own dep group. Both note the
    jobs they put back live, so later operations archive, delete and re-add
    them. So TestHistoryCountsAgreeWithWalk, TestHistoryCountsSurviveCrashes,
    TestHistoryIndexSearchesAgreeKeyByKey, the seam storm, the fold storm
    (histStormBacklog) and the step storm (its backlog and its operation
    during a count) all make put-backs and deletes of put-back and re-added
    jobs; the storms report how many jobs were put back
    (histCountsPutBacks). A first version made the shared, many-key
    put-back an operation of histSeamOne too: the step storm at 256 then
    failed 13 of 54,000 counts, each with that put-back during the count,
    each answering between the walk before and after (e.g. a status count
    of 10, before 11, after 9): the multi-key write the ruling above
    accepts, not a counting error. The operations during a count stay
    single-key, so the storms' "before or after" check stays exact.
  - Storms and loops on the final code (farm22-hgi01 at 256 keys a batch,
    farm22-ibackup01 at 1; 240 seeds of 60 steps for the fold storm, 300
    of 60 for the step storm, WR_HIST_STORM_LOOP=5500, 400 put-back
    rounds): fold storm 1,204,405 and 1,160,599 counts, 0 wrong (15,433
    jobs put back each); step storm 54,000 and 54,000 counts, 0 wrong
    (339,964 and 350,625 commits and 18,018 and 17,999 operations during
    counts; 27,772 and 27,693 put back); loop 44,000 and 44,000, 0 wrong;
    put-back loops 6,997,952 and 6,274,159 folder-loop counts and 3,200 and
    3,200 concurrent counts, 0 wrong. Before the in-count put-back was made
    single-key, the same runs at 256 gave the fold storm 1,224,595 counts
    and the put-back loops 6,669,671 and 3,200, 0 wrong (the step storm's
    13 multi-key answers are above), so the put-back loops ran 13.7M
    counts at 256 and 6.3M at 1 with none wrong, against af460b83's 2 in
    5.0M and 9 in 3,200. TestReliable2HoldingRunnerArchiveAccepted passed
    -count=100 (farm22-hgi01, 467s).
  - Mutants (scratch copies on the farm hosts' local disk; targeted: the
    history, count, limit, rerun, fold, recover, crash, checkpoint and
    compact tests at default sizes, no -failfast; storm: the two storms,
    the loop and the put-back loops, 20 seeds of 40 steps and 40 rounds, at
    1 key a batch). Killed at default sizes: MOVERESOLVED (this round's
    note taken out: TestHistoryCountOfAPutBackKeyResolvedMeanwhile,
    TestHistoryCountsAtSeamsAgreeWithWalk and the fold storm, 1-5 wrong in
    10-17k counts; in storm mode the fold storm, 21 wrong in 64,569, and
    the concurrent put-back loop, 2 in 320), SETREINSERT (the fold storm,
    1 wrong in 11-14k: killed at default sizes now, only in storm mode in
    round 7), MOVESETRGS, MOVERENOTE, INSTALLOFF (also the new put-back
    test, which checks the inner count installs), INSTALLNOCHECK,
    INSTALLALL, REWINDNONE, REWINDLAST, UNSETREWINDOFF, NOTEAFTERAPPLY
    (step storm), SETTLERELOCKLAST, COMMITNORETAKE, COMMITNODELTA.
    Survived: RENOTEREINSERT, in a longer storm too (100 seeds of 60 steps
    at 1 key a batch on farm22-hgi01: 523,854 fold storm and 18,000 step
    storm counts, 1.8M put-back loop counts, 0 wrong): a renote that keeps
    a resolved key counted or not, while a count ranges over the very map
    of byRG, and Go's range then skipping the key put back; the code leaves
    the key in place (I3), so no change rests on it. INSTALLRESOLVED and
    TELLBEFORESET, equivalent: an install over a key resolved since by a
    resolve with no commit installs the same folded state (round 7), and
    endCommit's setTouched and its note to the watches are in one hold of
    mu, and the note reads only the commit's record and the count's keys,
    neither of which setTouched changes.
  - F2, cost: the brief's suggestion, each count taking the commits'
    batches from a queue in its watch between its own holds (at most 1,024
    keys queued, past which the commit adds them itself), was built,
    passed the count tests and -race, and was measured: fold with the count
    loop 36.6 and 34.1s against 27.1s without (1.35, 1.26), worst limit 1
    query 2.08 and 1.97s: no better than without it, so it was taken out.
    Numbers (farm22-hgi01, back to back, 2026-12-15, the host's 1 minute
    load 1.2-2.4 from its other users; new = this round's code, 5a =
    5a1a9404, af = af460b83, cc = cc369808):

    | Own-backlog, 1M (zz_rev5_own_test.go) | new                    | 5a                     | af         | cc    |
    |---------------------------------------|------------------------|------------------------|------------|-------|
    | fold with the count loop              | 33.2, 37.1, 34.6, 35.6s | 32.0, 33.1, 32.0, 36.1s | 33.0, 35.0s | 21.1s |
    | fold without counts                   | 27.6, 28.1s            | 26.0, 28.6s            | -          | -     |
    | ratio (means)                         | 1.26                   | 1.22                   | -          | -     |
    | worst count                           | 1.53, 1.80, 1.56, 1.81s | 1.77, 1.90, 1.55, 1.80s | 1.60, 2.03s | 51.4s |
    | worst limit 1 query                   | 1.87, 2.02, 1.89, 2.12s | 2.04, 2.17, 1.88, 2.17s | 1.89, 2.28s | 65.8s |
    | worst probe                           | 225, 312, 322, 276ms   | 275, 402, 225, 323ms   | 220, 218ms | 142ms |

    | Steady, 25k/min (zz_rev5_steady_test.go) | new (hgi01; ibackup01) | 5a (hgi01; ibackup01) |
    |------------------------------------------|------------------------|-----------------------|
    | seeds                                    | 259,192, 261,617; 232,887, 272,201 | 34,377, 36,119; 36,022, 36,942 |
    | worst count                              | 13.6, 17.8; 49.2, 44.4ms | 21.4, 19.2; 83.7, 31.2ms |
    | worst seed                               | 14.4, 21.3; 67.9, 45.1ms | 1.46, 1.03; 1.19, 1.02s |
    | worst add+archive batch                  | 54.6, 377.6; 120.5, 87.0ms | 56.8, 53.6; 121.2, 36.7ms |

    | Seed, 1M (zz_rev4_seed_test.go) | new          | 5a         | cc     |
    |---------------------------------|--------------|------------|--------|
    | seeds during the fold           | 3,012; 3,174 | 779; 854   | 2      |
    | backlog folded at               | 34.5, 34.2s  | 33.1, 32.1s | 20.0s |
    | worst seed                      | 1.45, 1.43s  | 2.21, 2.40s | 18.8s |
    | worst count                     | 128, 113ms   | 119, 108ms | 9.68s  |
    | worst probe                     | 134, 111ms   | 141, 103ms | 119ms  |

    So the worst limit 1 query at 1M own backlog is 1.87-2.12s (mean
    1.98s) against 5a's 1.88-2.17s (2.07s) and af's 1.89-2.28s: the
    review's af 2.31/2.11 against 5a 1.76/1.95 is within the spread of
    four runs each, and this round adds nothing measurable to it. The
    fold's ratio, 1.26, is within the ruling's 1.3 (5a 1.22). Steady: about
    7 times 5a's seeds, worst seed tens of ms; one add+archive batch of
    377ms in one of four runs (the others 55-121ms, 5a's 37-121ms) on hosts
    shared with other users. The ibackup01 steady runs shared the host
    with others' load (about 3).
  - Gates: farmgate on the final tree, every gate remote (test and lint
    farm22-hgi01, race, speed and vet farm22-ibackup01; no fallback to the
    local host): test 1532 passed, 27 skipped; race 1532 passed, 26
    skipped; speed PASS against the bbolt base; vet clean on the 5 tag
    sets; lint 0 issues, and 0 again in two more runs with fresh caches on
    the final tree (a first lint run, on the tree before the single-key
    put-back, also 0).
  - Disk: nothing written to /nfs/hgi (benches' sources were read from
    it); trees, mutant copies, benches and storms ran under /tmp/sb10-g3fix8
    on farm22-hgi01 and farm22-ibackup01, deleted after; farmgate logs
    under an NFS home directory.
  - Open: RENOTEREINSERT survives (above).
  - Review round 8 (2026-12-15, FAIL), fixed 2026-12-15. Findings: (F1) a
    key a resolve put in adj was still taken out of a count twice when the
    count read it from a map of byRG made again since the count began
    ranging over it: a fold forgot the rep group's keys and the map was
    made again (shrinkDue), the old map, over which Go's range goes on,
    still holding keys the count had yet to read; one of them, forgotten,
    put back live by an add of a member of its dep group and resolved into
    adj, was noted only for counts whose cset held it (resolvedToAdj), so
    the count reached it in the old map and took it out as well as adj (the
    review's red: 1014 for both count kinds against 1019-1024, 1024 less
    twice 5). (F2, test strength) RENOTEREINSERT survived: no test rested
    on I3 for renote.
  - Fixed, F1 (store_history_live.go, store_history_view.go): set notes a
    move (movedIn) under the rep groups a key is now folded under whenever
    it indexes it again, into byRG or adj, for every count of them yet to
    settle, whether or not the count has read it; resolvedToAdj is gone. A
    count may read a key from an old map, in whatever state it now is, so
    no note may rest on what the count has read (cset) for a key it may yet
    read from one. The count reads each noted key again at its settle, after
    its gathering has ranged over every map, and drops one in adj, so adj
    alone takes it out. I2 as round 8 stated it is corrected: a key enters
    adj only by set or renote, each of which notes it for every unsettled
    count of its folded rep groups, read or not; movedIn's ("no key is in
    adj and in a count's keys once it settles" now rests on that),
    histWatch's, gather's and classCounts' comments say so, and the round 8
    audit's line on shrinks is corrected below.
  - Red at e783e7b0 (farm22-hgi01): the review's zz_rev8_shrink_test.go,
    1014 for both kinds ("Expected '1014' to be between '1019' and '1024'"),
    1014 = 1024 - 2 x 5; made behavioural as
    TestHistoryCountOfKeysPutBackFromAMapMadeAgain (store_history_remade_test.go),
    which fails the same way there and passes after.
  - Stale and remade maps, every map a count ranges over between holds, and
    every path that changes it:
    - byRG[R], made again by unindexByRG once shrinkDue holds, or deleted
      when empty and a new one made by the next indexInRG: the count's range
      goes on over the old map, which no one changes after. A key read from
      it is read as it is now, in one hold (I1), so its read is of one
      moment whatever it did since. It is now either pending in byRG[R] or
      unresolved (a legitimate read), not pending (read as gone, -1), in
      byRG under other rep groups only (it answers 0 and takes out nothing
      under R), or in adj: it entered adj by set or renote, which noted it
      for this count (as it was unsettled), so the settle drops it. A key
      that enters the new map is noted by set or renote (movedIn); a key that
      leaves and comes back while the count ranges is read once, as now.
    - repGroupKeys[R], made again by shrinkDropped (shrunk) under the
      store's lock: as byRG; a key read from the old map that is now in adj
      reached it by set or renote, so the settle drops it; one that enters
      the new map unread answers as history holds it folded, as the sums do,
      until a resolve or commit changes that, which notes it.
    - unresolved, replaced only once empty: the old map holds nothing left
      to read; a key that enters the new one answers as history holds it
      folded (I2) until its resolve, which notes it if it enters byRG[R] or
      adj[R].
    - adj: not ranged over; taken in the settle's last hold (I4).
    - retake: drained under watchMu in the settle; rewound, unset and the
      watch's unresolved: read after the settle.
    - committed (a commit's note) still notes only keys in cset: a commit
      before the count reads a key is in the watch's delta and the read is
      after it, so the two agree; one after is noted. installUntouched reads
      only rewound, after the settle.
    - renote that keeps a key counted or not leaves it in place (I3), now
      resting on TestHistoryCountOfAKeyPutBackAsItsMapIsMadeAgain (F2).
    - set's early path (resolved, not counted, same rep groups) leaves the
      key in place (I3); every other set re-indexes and notes it.
    Round 8's audit line "shrink ...: ones that left are read as they are
    now" was wrong: one that left for adj was read as it was and also taken
    out by adj, as above.
  - Tests (store_history_remade_test.go, new):
    TestHistoryCountOfKeysPutBackFromAMapMadeAgain (F1, both count kinds);
    TestHistoryCountOfAKeyPutBackAsItsMapIsMadeAgain (F2, the review's
    design: 1,024 own-dep-group dependents of grow folded, archived with
    exit 0 and folded, put back and archived again with exit 1 one at a
    time, resolved; a fold one record a chunk; once 129 keys are left a limit
    1 query by class, during whose gathering one key it has yet to read is
    put back, answers as the walk before or after, which differ); TestHistoryCountsAsTheirMapsAreMadeAgainAreExact,
    a generator: per round a store of 40-239 such dependents, archived and
    folded; before each of three counts (status, by class at limit 0 and 1)
    most put back and most of those archived again, half the time resolved;
    each count's gathering may step a fold 1-3 records a chunk, put back a
    job not live (half the time one the store has forgotten), and resolve,
    one key a write; each class must lie between the walk before and after
    (put-backs only take jobs out); 3 seeds, 12 rounds, at 256 and 1 key a
    batch by default, WR_HIST_STORM_REMADE soaks it. New seams
    histShrinkMinOverride and histShrinkRatioOverride (shrinkDue); the
    generated histories (newHistCountsHistory, so the fold, step and seam
    storms and the walk tests) now make a map again as each key leaves one
    of 4 or more, so counts range over old maps throughout.
  - Storms and soaks on the final code (farm22-ibackup01, one process at
    256 keys a batch and one at 1, with the new seam): fold storm (240 seeds
    of 60 steps) 1,152,097 and 1,111,991 counts, 0 wrong; step storm (300
    of 60) 54,000 and 54,000, 0 wrong (341,332 and 351,197 commits and
    18,053 and 18,163 operations during counts); loop (5,500) 44,000 and
    44,000, 0 wrong; put-back loops (400 rounds, then 120 more) 6,563,067
    and 6,096,065 folder-loop counts and 4,160 and 4,160 concurrent counts,
    0 wrong; the remade generator (240 seeds of 4 rounds) 2,880 and 2,880
    counts, 0 wrong (1,006 and 79,615 put-backs during counts).
    TestReliable2HoldingRunnerArchiveAccepted passed -count=100
    (farm22-ibackup01, 466s).
  - Mutants (scratch copies on the farm hosts' local disk; default suite
    sizes; each run with the new tests, the put-back tests, and the remade,
    fold and step storms): F1REVERT (set back to resolvedToAdj): killed by
    TestHistoryCountOfKeysPutBackFromAMapMadeAgain (1014, both kinds) and the
    remade generator (2-5 wrong in 216-360 counts in three runs);
    RENOTEREINSERT (a renote that keeps a key counted or not takes it out
    and puts it back, with no note): killed by
    TestHistoryCountOfAKeyPutBackAsItsMapIsMadeAgain
    (map[complete.0..false:1 complete.1..false:1023], neither walk), and the
    remade generator in one of three runs (1 wrong in 360); MOVERESOLVED
    (no note of a key a resolve puts in adj): killed by
    TestHistoryCountOfAPutBackKeyResolvedMeanwhile (20 against 10), the new
    F1 test, the remade generator (25-40 wrong) and the fold storm (2-4
    wrong); SETREINSERT (set's early path takes the key out and puts it back,
    no note): killed by the fold storm (10 wrong in 11,047 counts), now that
    generated histories make a map again as each key leaves it; with the
    seam at ratio 2 the storms missed it. Before the seam and the
    generator, the default storms killed neither F1REVERT nor RENOTEREINSERT
    (0 wrong each), as their histories never made a map of byRG again (a
    rep group's peak never reached histShrinkMin). The unmutated tree passes
    each.
  - Cost: the change notes, at a set, every unsettled count of the key's rep
    groups, not only those that read it, so a count reads again at its
    settle each key that entered byRG or adj under its rep group while it
    gathered. A count of a backlog being folded already took these notes
    (keys entering byRG); the new ones are keys resolved into adj, or a
    commit's set of a key in adj. The folder's resolve is unchanged (a
    review-only bench, zz_rev9_resolve_test.go, farm22-ibackup01: 200,000
    put-back keys of one rep group resolved while 4 counts of it are held in
    their gathering, three reps a run, two runs each: resolve 12.4-13.1s at
    e783e7b0, 12.5-13.5s now); the 4 held counts then finish in 0.66-1.0ms at
    e783e7b0 and 119-151ms now (200,000 retakes each, found in adj and
    dropped), about 0.6us a key a count, as reading a key costs: a count
    costs the keys that move into its view while it reads, as it costs its
    own pending keys.
    Benches (farm22-hgi01, quiet, load 1-2, back to back, 2026-12-15; new
    = this round's code, 5a = 5a1a9404, e7 = e783e7b0, cc = cc369808; the
    first pair's worst lines were lost to an output filter, so its fold
    times only):

    | Own-backlog, 1M (zz_rev5_own_test.go) | new                                | 5a                                 | e7          | cc    |
    |---------------------------------------|------------------------------------|------------------------------------|-------------|-------|
    | fold with the count loop              | 32.5, 33.0, 32.1, 30.6, 31.6, 30.6s | 29.6, 30.6, 31.2, 30.6, 31.1, 31.3s | 31.2, 30.6s | 17.1s |
    | fold without counts                   | 23.5, 23.6, 24.1s                  | 23.6, 24.2, 24.6s                  | 23.1s       | -     |
    | ratio (means)                         | 1.34                               | 1.27                               | 1.34        | -     |
    | worst count                           | 1.70, 1.82, 1.73, 2.05, 1.85s      | 1.87, 1.80, 1.75, 2.08, 1.79s      | 1.73, 2.13s | 50.3s |
    | worst limit 1 query                   | 2.15, 2.04, 1.99, 2.25, 2.07s      | 2.23, 2.02, 2.39, 1.98, 1.93s      | 2.05, 2.56s | 64.4s |
    | worst probe                           | 469, 221, 293, 235, 153ms          | 194, 230, 394, 195, 304ms          | 229, 243ms  | 127ms |

    | Steady, 25k/min (zz_rev5_steady_test.go) | new              | 5a             |
    |------------------------------------------|------------------|----------------|
    | seeds                                    | 285,621; 278,787 | 39,070; 38,100 |
    | worst count                              | 13.8, 14.8ms     | 19.9, 23.8ms   |
    | worst seed                               | 14.9, 16.0ms     | 1.22, 0.99s    |
    | worst add+archive batch                  | 159, 51ms        | 296, 49ms      |

    | Seed, 1M (zz_rev4_seed_test.go) | new   | 5a    | cc    |
    |---------------------------------|-------|-------|-------|
    | seeds during the fold           | 2,774 | 834   | 2     |
    | backlog folded at               | 27.6s | 27.5s | 17.1s |
    | worst seed                      | 1.68s | 1.82s | 16.8s |
    | worst count                     | 128ms | 113ms | 9.23s |
    | worst probe                     | 98ms  | 114ms | 68ms  |

    So the worst count at 1M own backlog averages 1.83s (5a 1.86s) and the
    worst limit 1 query 2.10s (5a 2.11s), each within 5a's spread; round
    8's 2.12/1.91 against 1.98/1.71 was the spread of four runs. The fold
    with counts is about 1.0s slower than 5a's (ratio 1.34 against 1.27),
    and the same as e783e7b0's in the runs made alongside it (31.6, 30.6s
    against 31.2, 30.6s; e7's ratio 1.34 too), so round 8 made it and this
    round adds nothing to it; the fold without counts is the same for all
    three. Steady: about 7 times 5a's seeds, worst count and seed in ms.
  - Gates: farmgate on the final tree, every gate remote (test and lint
    farm22-hgi01, race, speed and vet farm22-ibackup01; no fallback to the
    local host in the runs counted): test 1535 passed, 27 skipped; race 1535
    passed, 26 skipped; speed PASS against the bbolt base; vet clean on the
    5 tag sets; lint 0 issues, and 0 again in two more runs with fresh
    caches. A first combined run's lint found 4 issues in the new test file
    (wsl spacing, a nested if in the generator, taken into maybePutBack, no
    change of behaviour); its test, race and speed gates were stopped by
    their exact PIDs and all gates run again. A lint run that fell back to
    the local host is not counted. The storms, mutants and benches ran on
    the tree before that test-only change.
  - Disk: nothing written to /nfs/hgi; bench sources read from
    g3fix6/tests (zz_rev5_own_test.go there has REV_NOCOUNT, which
    g3rev5's lacks; zz_rev5_steady_test.go, zz_rev4_seed_test.go and their
    helpers); trees, mutants, benches and storms under /tmp/sb10-g3fix9 on
    farm22-hgi01 and farm22-ibackup01, deleted after; farmgate logs under
    an NFS home directory.
  - Open: the fold with the count loop at 1M own backlog is 1.34 times the
    fold without (ruling about 1.3; 5a 1.27), as at e783e7b0 in the runs
    made alongside it, so not this round's change.
  - Review round 9 (2026-12-15): PASS. No counting error found; storms,
    put-back and remade-map soaks 0 wrong at batch 256 and 1, also with the
    shrink seam removed; gates remote and green; Reliable2 x100 ok. Ratio
    1.35 vs 5a1a9404's 1.28 on the same host, a 2.8% difference that is not
    significant (t about 1); accepted as within the ~1.3 ruling's noise.
    Non-blocking test notes kept as follow-ups: alternate generator seeds
    with and without the shrink seam; histClassesBetween checks classes
    separately, so a double take-out could hide in the put-back band.
  - Accepted on the orchestrator's check (5a1a9404..461fb10e).

## Startup time with many segments, from the 2g.3 fix review, 2026-12-11

- [ ] Reopening a store with 300 sealed segments x 1,000 keys plus 118k
  live jobs takes 9.9-10.5s at cc369808 (1.1s at 60 segments), so open
  time grows faster than the segment count; production adds a segment per
  256MB of history. Investigate where the time goes and whether it breaks
  the fast-startup requirement at a year's history; fix if so. Evidence:
  reviewer's open benchmark in
  /nfs/hgi/wr/sb10-bigdb/customdb/g3rev/ (open*.sh, open-*.raw).

## 2g.3 run 2 soakgate doubles, 2026-12-16

- [x] soakgate.py printed `doubles outside=47 acknowledged=0` for 2g.3
  Run 2. In the clean stop that began at 11:08:06, 45 runners on
  node-14-08 logged "kill requested externally" after their command had
  written its exit-0 E marker but before they saw it exit, then nothing
  more, so they sent no archive and wr rightly re-ran the jobs. soakgate
  excused such a run only when the runner got as far as "killed by user
  request". Decision: also count a run as killed when its reservation
  logged the kill request for its key at or after its E marker's second
  and by the rerun's start, then nothing but the kill's own lines, and it
  was not acknowledged.
  - Red: HEAD's soakgate.py on Run 2's tree, with run2-analyse.sh's
    inputs, prints `doubles inside=0 outside=47 acknowledged=0`, identical
    to run2-soakgate.txt. New case 40-killed-exit-unseen fails at HEAD:
    A.1-F.1 print as doubles, not `killed`.
  - Fixed: developers/soak/soakgate.py records each reservation's own kill
    request (KILL_REQUEST) and whether any line but the kill's own
    (KILLING: "killed child of cmd", "failed to kill child of cmd",
    "killed cmd") or a next reservation followed it, and counts the row as
    killed when the request falls from the E marker's second to the
    rerun's start second and the row is not acknowledged. Docstring,
    README row and testdata/soakgate/run.sh's mutant notes say so. Case 40:
    A.1-F.1 (request after E, in E's second, followed by each KILLING
    line, in the rerun's second) print `killed`; G.1 (request before E),
    H.1 (OK after the request, acknowledged), I.1 (a final-state report
    after it), J.1 (no request), K.1 (request after the rerun began), L.1
    (another key), M.1 (a next reservation) and N.1 (acknowledged by an
    earlier OK) stay doubles. Each of 12 mutants of the rule fails case
    40. 40 of 40 cases pass.
  - Rerun: Run 2 prints `doubles inside=0 outside=0 acknowledged=0` with
    50 `killed` lines (the 47 rows plus the 3 excused before) and no
    `double` line (results/phase2-gate-2g3/run2-soakgate-rerun.txt);
    2g.3 Run 1 and 1g.3 Run 3c reprint their earlier output unchanged.
  - Reverted (2026-12-16): the second diagnosis found a wr cause for
    these runs (the runner's OOM monitor set-up blocked before
    `cmd.Wait()`; item below), so the rule hid a wr defect. The rule, its
    README text, run.sh's notes and case 40 are taken out of soakgate.py
    and its testdata, back to their state before 1c5e280e; 39 of 39 cases
    pass. Run 2 counts `doubles outside=47` again, and 2g.3 stays unticked
    until a soak rerun on the fixed code.
- [x] A runner whose post-start step blocked never waited for or reported
  its command. In 2g.3 Run 2, 72 runners on node-14-08 (cgroup v1, kernel
  5.15) logged "started executing" and then blocked before sending jstart,
  most likely in `newCgroupOOMMonitor`'s read of `/proc/<pid>/cgroup`,
  which takes `cgroup_mutex` in an uninterruptible wait. Their commands
  exited 0, a kill request could not complete, and the next manager ran
  45 of the jobs (47 runs) again. Came with af0fc57e (#526); develop has
  it. Diagnosis: results/phase2-gate-2g3.md, "Run 2 node-14-08 runners,
  second diagnosis".
  - Red: the diagnosis's TestRedN1408BlockedPostStartStepExitZeroIsReported
    and TestRedN1408BlockedPostStartStepStopKill, with its test-only seam,
    fail at 720e7b74 with `Execute did not return` (20.4s and 80.1s). With
    the fix both pass (5.2s each).
  - Fixed: jobqueue/client.go and jobqueue/memory_attribution.go. Execute
    sets up the OOM monitor in a goroutine started right after the
    command starts (`startOOMMonitor`), so the start report, the touch
    loop and the wait no longer depend on it. Just before `cmd.Wait()`,
    while the command is still in /proc, it takes the monitor if it is
    ready within `oomMonitorReadWait` (5s), else goes without. The
    after-exit OOM count read is bounded the same way
    (`oomKillIncreasedWithin`) and answers "no OOM kill" on timeout. OOM
    attribution is unchanged when the reads are not stuck. internal/utils.go:
    CurrentIP's `ip route` fallback runs through `boundedShellOutput`, a 5s
    deadline plus a `WaitDelay`. The start/jstart/archive order is
    unchanged. Test seam: `Client.cgroupOOMMonitorHook`.
  - Tests: jobqueue/runner_oom_monitor_block_test.go:
    TestExecuteReportsCommandWhileOOMMonitorSetUpBlocks and
    TestExecuteReportsStopKilledCommandWhileOOMMonitorSetUpBlocks (the two
    reds, renamed), TestExecuteReportsCommandWhileOOMKillCountReadBlocks
    (a FIFO as the cgroup counter: a SIGKILLed command is reported, without
    OOM attribution) and TestExecuteAttributesCgroupOOMKill (a fabricated
    cgroup's counted OOM kill still fails the job for RAM; an uncounted
    SIGKILL does not). internal/utils_test.go: TestBoundedShellOutput.
  - Mutants, in scratch copies on farm22-ibackup01: the set-up back on the
    critical path fails both set-up tests (`Execute did not return`); the
    unbounded after-exit read fails the FIFO test; a dropped monitor fails
    the attribution test; no `WaitDelay` or no deadline fails
    TestBoundedShellOutput. Moving the wait for the monitor after
    `cmd.Wait()` survives: a zombie's cgroup is not a reliable read either
    way, so the placement is a precaution, not tested behaviour.
  - Speed: farmgate speed PASS (no benchmark or scenario worse; report-storm
    3236 -> 3328 jobs/s). No speed benchmark runs `Execute`, so an
    uncommitted A/B of Add+Reserve+Execute of `true` (300 jobs x 8 rounds,
    farm22-ibackup01) measured the per-job cost: 8.29ms median before,
    8.22ms after, within noise.
  - Gates, all remote (no fallback): test PASS on farm22-hgi01 (1540
    passed), race PASS on farm22-ibackup01 (1540 passed), speed PASS on
    farm22-ibackup01, vet PASS for the 5 tag sets, lint 0 issues 3 times
    with fresh caches (after one wsl_v5 blank-line fix in the new test
    file); soakgate run.sh 39 of 39 cases.
  - Review: PASS (independent reviewer, dc92989c): red tests pass, 30/30
    stress runs at load ~6, revert exact (`git diff 1c5e280e^ dc92989c --
    developers/soak/` empty), gates test/race/lint rc=0 on farm hosts
    (evidence /nfs/users/nfs_s/sb10/n1408rev/run1). Accepted on the
    orchestrator's check (dc92989c).
  - Reviewer's non-blocking Note 1: on cgroup v1, a command that exits
    before the monitor set-up reads /proc/<pid>/cgroup makes the monitor
    watch the root memory cgroup (the zombie lists `/`), so an unrelated
    node OOM kill could be blamed on a SIGKILLed job. The background set-up
    widens that window slightly. Routed as delivery-queue row 31.

## Spec-free pass 7, history count code, 2026-12-17

Source: spec-free PR review pass 7, history count code (s7a4c), at
e7d2733e. Reviewer evidence: /nfs/hgi/wr/sb10-bigdb/customdb/s7a4c/
(mutants.pl, out/, red/). Fix evidence:
/nfs/hgi/wr/sb10-bigdb/customdb/s7cnt-fix-scratch/ (s7.sh, mut.pl,
out/summary and logs).

- [x] Test gap B11: store_recover.go:921 `s.open.prior = segments`, which
  store_segment.go:229 reads when a commit derives its attributions
  (`w.pend.derive(w.prior.withOpen(w.dir, w.open), w.open.live)`), is
  defended by no test: with it removed after a reopen the full package
  passes (rc=0).
  - Red: the reviewer's scratch TestRedS7a4cMidChunkAfterReopen passes at
    e7d2733e and fails under B11 with "with the completion unfolded rga
    status: got 0 (<nil>), the walk 1".
  - Fixed (test only): jobqueue/store_history_counts_speed_test.go.
    TestHistoryFoldOfAKeyNotedMidChunk now has two cases over one setup:
    the original, and a seal+reopen variant (the job's rglookup sealed,
    another job folded into the open segment, the store reopened) that
    runs the same mid-chunk fold. The shared fold is
    foldWithTheJobAddedMidChunk. In a `git archive` copy on farm22-hgi01
    with B11 applied, the reopen case fails at line 836 (every rga query
    "got map[] ..., the walk map[complete.0..false:1] ...", status "got
    0 (<nil>), the walk 1 (<nil>)"); the original case still passes, as
    it did under B11 before. Unmutated, both pass.
- [x] Test gap C02: store_history_counts.go:310 `if fresh || dropped {
  from = nil }`; the mutant `if fresh` survives the full package.
  - Red: the reviewer's scratch TestRedS7a4cKeyKeepingModifyReattributes
    passes at e7d2733e and fails under C02 (a limit-1 selection returns
    the wrong key; limit 3 fetches 1 of 2).
  - Fixed (test only): jobqueue/store_history_counts_race_test.go,
    TestHistoryCountAfterAModifyKeepingTheKey: 2 completions of a rep
    group, the oldest added again, modified keeping its key (its modify
    and new rglookup in one commit), then deleted; counts and selections
    must agree with the walk unfolded, folded and sealed. Under C02
    (`_ = dropped; if fresh`) in a scratch copy on farm22-hgi01 it fails
    at line 282 "folded race query 1: got ... [df62285b...], the walk
    ... [2ce4c45f...]" and query 2 "got ... map[complete.0..false:1]
    [df62285b...], the walk ... map[complete.0..false:2] [2ce4c45f...
    df62285b...]". Unmutated it passes.
- [x] Smell: store_history_read.go retrieveOldestCompleteJobsByRepGroup
  reset `page` and retrieveCompleteJobStatusByRepGroup reset `summary`
  inside the view callback, leftovers of a retried design.
  - Checked: viewHistoryCounting is resolvePendingForCount (which never
    calls fn) then viewCounting, which calls fn once at its end
    (`s.closedOr(fn(r))`) or returns errDBClosed before it; viewHistory
    likewise calls fn once at its end. No path calls fn twice.
  - Fixed (no behaviour change, no new test): jobqueue/store_history_read.go,
    both values are initialised once before the view and the per-call
    resets are gone. The history count and selection tests cover both
    functions (TestHistoryCountsAgreeWithWalk and the rest of the suite).
- [x] Fragile test: rac_item_lookup_test.go's "walking every candidate
  allocates no more than walking the first chunk" compared two
  `testing.AllocsPerRun` results, which count process-wide mallocs; it
  failed "84 <= 25" in a pristine full-package run on farm22-ibackup01
  alongside another full-package run.
  - Red (load-matched A/B, farm22-ibackup01, 20 runs each of
    TestRACCycleItemsInAnyOrder at e7d2733e with a scratch file of 8
    allocating goroutines gated by S7NOISE, all pinned with taskset to
    one CPU): quiet (S7NOISE=0, no spinner) 0 of 20 fail; under load
    (S7NOISE=8 and 2 busy spinners on the same CPU, so the OS deschedules
    the test's thread, sysmon preempts AllocsPerRun's goroutine and the
    noise goroutines run inside its measurement) 5 of 20 fail with
    "Expected '312058' to be less than or equal to '25'" and similar.
    Noise without CPU contention (S7NOISE=8 unpinned) failed 0 of 20:
    AllocsPerRun runs at GOMAXPROCS 1, so other goroutines only run when
    its goroutine is preempted or blocks.
  - Fixed (test only): jobqueue/rac_item_lookup_test.go. The case now
    asserts the property directly: after the first chunk is looked up,
    each later chunk (at least 3) is looked up into the same backing
    arrays (`&items.keys[0]` and `&items.items[0]` unchanged). Under the
    same load the fixed test passes 20 of 20 (and 20 of 20 quiet).
    Mutants in scratch copies on farm22-hgi01: `r.keys = nil` in place of
    `r.keys[:0]` fails it "Expected: 0 Actual: 3"; `GetMany(r.keys, nil)`
    in place of `r.items[:0]` fails it the same way.

Gates on the final tree, all remote (logs /nfs/users/nfs_s/sb10/s7cnt-fix/):
test PASS on farm22-hgi01 (1541 passed), race PASS on farm22-ibackup01
(1541 passed), vet PASS for the 5 tag sets on farm22-hgi01, lint 0 issues
3 times with fresh caches on farm22-hgi01 (run1, lint2, lint3).
