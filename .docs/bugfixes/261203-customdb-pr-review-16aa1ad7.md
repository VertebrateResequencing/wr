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
- [ ] `runStateRecovery`'s `dropped`, `undecodable` and `dropErr`
  (jobqueue/store_runstate.go) are reportedly never set, so the
  server.go branches reading them (~2350-2362) are dead, yet
  store_record.go (~1785) records them in the A5 digest. Verify; remove
  or wire up.
  - Source: PR review pass 1, store-core reviewer (unverified).
- [ ] jobqueue/store_recover.go duplicates jobqueue/wal's file naming and
  header length (`walFileExt`, `walFileDigits`, `walHeaderLen`,
  `walFilePath`, `walFileNumbers`); drift would make recovery treat
  every wal file as corrupt. Export them from wal and reuse.
  - Source: PR review pass 1, two reviewers independently.
- [ ] `wal.Writer.AppendBlocks` with no blocks (open or closed writer)
  returns a `Commit` with a nil batch, and `Wait`/`WaitWithin` on it
  panic with a nil pointer dereference (jobqueue/wal/writer.go:359-376,
  174-178). Latent: the only caller (store_log.go ~963) discards the
  Commit and never passes zero blocks. Reject zero blocks and mismatched
  `ns`/`dones` lengths up front, as `checkBlock` does for malformed
  blocks.
  - Source: PR review pass 1, wal/recovery area reviewer; red test
    TestPRRAppendBlocksEmptyOpen / TestPRRAppendBlocksClosedNoDones
    (scratch, deleted): both panic.
