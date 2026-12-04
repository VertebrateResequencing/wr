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
- [ ] Small follow-ups from the items 2-4 review: tie `wal.HeaderLen`
  to `len(headerMagic)` with a compile-time assertion (wal/writer.go:49);
  use `wal.SegmentExt` for `crashWalSuffix` (store_crash_test.go:128);
  make the item 4 Convey's Close fail fast with a bounded wait instead of
  hanging to the binary timeout (wal/writer_test.go ~851).
  - Source: items 2-4 reviewer, incidental.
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
- [ ] `parseLimit` reads its removed byte as `fr.u8() == limitRemovedFlag`
  (jobqueue/store_records.go:639), so a byte other than 0 or 1 is read
  as "not removed" instead of malformed, unlike the file's other
  parsers. Reject values above `limitRemovedFlag` with
  `errLogRecordMalformed`.
  - Source: PR review pass 1, records area reviewer (smell; wal CRCs
    keep disk damage out, so only a writer bug could produce it).
- [ ] Fold-frame parsing narrows two fields to 32 bits without a range
  check (jobqueue/store_seal.go:246 `j.block = uint32(r.uvarint())`,
  :290 `historyPos{file: uint32(r.uvarint()), ...}`), so a value of 2^32
  or more wraps and can pass `blocksExist`; the footer parser uses
  `r.u32()` for the same fields. Use `r.u32()`.
  - Source: PR review pass 1, segments area reviewer (smell; needs a
    CRC-valid frame with wrong contents).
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
- [ ] A `--limit 1` history query allocates in proportion to the rep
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
- [ ] When an archive's write fails, rerun guards have already noted it:
  `appendArchive` -> `decideArchive` -> `archiveOutcomeLocked`
  (jobqueue/running_dependent.go ~546) calls `guards.archiving`, which
  calls `noteArchived(key)` on every guard before the write. Check
  whether a guard acting on an archive that never landed can make an add
  skip or wrongly rerun a dependent; fix if so (note only after the write
  succeeds, or un-note on failure).
  - Source: batch A reviewer, incidental (predates the fix; untested).
