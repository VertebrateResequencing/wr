# Phase 2 pre-gate fixes

- Branch: customdb-f397b547
- Base: develop (d1a4b6d7 is the speed baseline)
- Head at start: b7dddb10
- Queue owner: customdb-f397b547, `.docs/delivery-queue.md` row 20;
  routed from `.docs/customdb/phases/incidentals.md` to the phase 2 gate.
  Fixed before the gate runs so the gates measure the final code.

## Items

- [x] `make speed` against `d1a4b6d7` fails on
  `BenchmarkRepGroupStatusDetails`: the detailed RepGroup status path is
  3.7-4.6x slower on the log store than on bbolt (10,000 jobs with a 20KB
  Cmd: 147-150ms against 40ms), folded or sealed, because every segment
  block holding one of the group's records is read, CRC-checked and
  zstd-decompressed for its full spec when only its run state is needed.
  Must be fixed, not accepted (incidentals.md, 2e.1 review rounds 1-2).
  - Red command:
    `CGO_ENABLED=1 go test -tags netgo --count 1 ./jobqueue -run 'TestStatusSummaryWithoutDecodingHistory'`
    (new Convey "the detailed summary reads no record block, from the open
    segment or a sealed one"). Failing output at b7dddb10:

    ```text
    status_summary_decode_test.go Line 114:
    Expected: 0
    Actual:   299
    (Should equal)!
    --- FAIL: TestStatusSummaryWithoutDecodingHistory (0.77s)
    ```

    It passes after the fix, with the summary still `ShouldResemble` the
    full decode's (zoned times, zero StartTimes included).
  - Approach: each record's facets (the per-16-block facets frames of a
    sealed segment, and the open segment's in-memory footer fed by fold
    frames) now also hold its usage: PeakRAM, PeakDisk, CPUtime and the
    zones its StartTime and EndTime have in its flat record. A zero
    StartTime is held as `math.MinInt64` (no other start is), so jobs that
    never started have facets too; EndTime keeps its plain UnixNano, as the
    end time index orders by it. The detailed summary reads usage from the
    facets in key order (`segUsages`), reading a record block only for an
    entry with no facets (times out of UnixNano range), each block once.
    Footer version 2 -> 3; fold frame and facets frame entries carry the
    new fields; compaction copies them from the source facets; conversion
    goes through `addCompletion` so gets them. Removed the now-unused
    `histIndex.empty`, `histOpen.hasJobs` and `histFooterBuilder.hasJobs`.
    Spec D2/D3 amended 2026-11-30 (D3 acceptance test 8 added). Open
    segment key index entries grow from 56 to 80 bytes (spec D2 updated).
  - Files: `jobqueue/store_facets.go`, `store_segment.go`, `store_seal.go`,
    `store_compact.go`, `store_flat.go`, `store_history.go`,
    `store_history_read.go`; tests `status_summary_decode_test.go`,
    `store_history_test.go` (D3 test 2 now asserts the details summary reads
    no record block), `store_history_limit_test.go` (no-facets fixture moved
    from the zero time to 1600; facets frame round trip covers zones, usage
    and a zero start; malformed zone case), `store_compact_test.go`;
    `.docs/customdb/spec.md`. `developers/soak/dbstart/testdata/store.tar.gz`
    regenerated with `TestWriteDBStartFixture` (its sealed segment had
    footer version 2, so `TestRunPrintsBboltColumns` failed in the first
    `make test`); `golden.tsv` unchanged; recipe noted in
    `jobqueue/dbstart_fixture_test.go`.
  - Before/after, `BenchmarkRepGroupStatusDetails`, 6 interleaved runs of
    b7dddb10 vs the fix: 1000 jobs 13.4-15.6ms -> 0.65-0.72ms, 657KB ->
    285KB/op, 3000 -> 64 allocs; 10000 jobs 140-152ms -> 12.2-18.8ms,
    6.2-6.4MB -> 2.2MB/op, 29.6k -> ~250 allocs.
  - `make speed` (SPEED_BASE = `git archive` of d1a4b6d7, 12 rounds):
    PASS, no benchmark or scenario worse by more than 10% at p<0.05.
    RepGroupStatusDetails/1000 3.24ms -> 0.674ms (-79%), /10000 38.8ms ->
    12.4ms (-68%); B/op -3.9% and -30.9%; allocs/op -99.6% and -99.9%.
    Log: `<scratchpad>/fixrgs/makespeed.log`, results
    `<scratchpad>/fixrgs/speed/run-1796024011/`.
  - Gates: `go vet` (netgo; netgo,reliability_repro; netgo,reliability)
    clean; `make lint` 0 issues; `make test` 1334 passed, 25 skipped, 37
    packages (after the fixture regeneration); `make race` 1334 passed, 24
    skipped, 37 packages. Logs in `<scratchpad>/fixrgs/`.
  - Review round 1 FAIL, fixed (cycle 2):
    - TOCTOU false `errStoreCorrupt`: `segUsages` built its map of entries
      without facets once, skipping keys live then, and called a later miss
      corrupt; reads do not hold `s.mu`, so a key archived again (or an open
      segment entry a fold moved) during the read failed the summary. The
      map now keeps each entry's ref (`refUsage`); a miss, or a hit for
      another ref, reads that one record (`recordUsage`), and only a
      genuinely missing record is corrupt (`eachBlockRecord`'s own check).
      Regression: `TestStatusSummaryDetailsMatchFullDecode` "a detailed
      summary that reads the first's record, then finds the second archived
      again" (the reviewer's probe, now asserting the summary equals the
      full decode); red before with "no record of key".
    - Surviving mutants now killed: compaction dropping zones or usage
      (`TestStoreCompactMerge` timed fixture now zoned, with usage, and
      asserts the detailed summary after compaction equals the full decode
      with no block read); fold frame zones swapped on write or start zone
      read as 0 (new restart Convey replays the open segment's fold frames);
      `histZones` swapping (the summary fixture's first-starting and
      last-ending jobs now end in another zone than they start in); usage
      fallback returning zero and the `s != histZeroNano` guard removed (new
      Convey per RepGroup of starts in 1600, 2300, `time.Unix(0,
      math.MinInt64)`, and zero start and end, open and sealed).
    - `histFooterVersionOf` doc names versions 1-3.
    - Files: `jobqueue/store_history.go`, `store_segment.go`; tests
      `status_summary_decode_test.go`, `store_compact_test.go`.
    - Mutants (scratch copy, targeted tests): M4, M19, M4+M19, M8a, M22, M15,
      M12 (map hit and record decode), M6, compaction usage drop, ref check
      removed, direct read removed: 12 of 12 KILLED.
    - The summary fixture's other end zone is opt-in (`endZoned`); the
      benchmark keeps one zone, as production jobs mostly have, so it stays
      comparable with the d1a4b6d7 baseline (alternating zones thrash
      `flatZoneOf`'s one-entry cache: 64 -> 3,304 allocs/op at 1000 jobs).
      `BenchmarkRepGroupStatusDetails` after: 1000 jobs 0.68ms, 285KB, 64
      allocs; 10000 jobs 14.8-18.4ms, 2.2MB, 284 allocs (unchanged; the
      changed code is only the no-facets fallback).
    - Gates: `go vet` (netgo; netgo,race; netgo,reliability;
      netgo,reliability_repro; netgo,reliability_repro,reliability) clean;
      `make lint` 0 issues; `make test` 1335 passed, 25 skipped; `make race`
      1335 passed, 24 skipped (37 packages). Logs in `<scratchpad>/impl2/`.
  - Review round 2 FAIL, fixed (cycle 3), tests only (production code
    unchanged):
    - N1, the no-facets map hit taken without its ref check: new Convey in
      `TestStatusSummaryDetailsMatchFullDecode`, "a key read into the
      no-facets map, then archived again with other usage and folded, adds
      its new record's usage" (the reviewer's probe, asserting the summary
      equals the full decode taken afterwards).
    - N4 (`readUnindexed` reading every ref) and N13 (each no-facets entry
      read alone): new Convey there, a RepGroup folded a fold (so a block)
      at a time: faceted only, both kinds, unfaceted only, faceted only.
      The detailed summary must read exactly the 2 blocks holding unfaceted
      records, open and sealed, and equal the full decode (D3 amendment).
    - N11 (`histFacetTimes` exact for a zero start whatever the end): new
      `TestHistoryLimitQueryZeroStarts`, two zero-start jobs ending at the
      zero time and in 1700; limit 1 and 2 queries match the full answer's
      order (zero end first), open and sealed.
    - Mutants (scratch copy, targeted tests): N1, N4, N13, N11: 4 of 4
      KILLED, each by the new test.
- [x] D2's footer dep group postings, dep groups seen section and the
  in-memory dep group to segments index are written by every fold and
  merge but read by no query. Decision (orchestrator, internal format not
  yet released): drop them from the segment format and index, unless a
  query is found that needs them (incidentals.md, 2d.2 review).
  - Readers: none. `histFooter.depGroups` was read only by
    `histIndex.add` (to fill `histIndex.depGroups`) and compaction's
    `keyGroups` (to copy it into the merged footer);
    `histFooter.depGroupsSeen` only by compaction's `noteSections` (to copy
    it); `histIndex.depGroups` only by `withSegment` (to clone it). No
    query, restore, backup, conversion or startup path read any of them:
    the footer section cache (`histSection`) has no dep group section;
    `dependencyKeys` reads the live `depGroupState` and `depGroupsEverSeen`;
    `depGroupEverSeen(s)` reads `logState.depGroupsSeen`, filled only from
    depgroup records (`applyDepGroup`), which checkpoints write
    (`store_checkpoint.go`) and conversion emits (`store_convert.go`);
    resurrection (`dependentJobs`) reads the reverse dep group postings
    (`foldedReverseDeps`), which stay. Nothing outside `jobqueue` parses a
    footer.
  - Approach: removed `histFooter.depGroups`/`depGroupsSeen` (parse,
    encode, `groupsSorted`, `memSize`), `parseHistNames`, the builder's
    `jobDeps`/`depSeen`, `histFoldJob.depGroups` and its fold frame field
    (`histMinFoldJobBytes` now logKeyLen + 17, the exact minimum of the
    remaining 17 fields), `histIndex.depGroups`, and compaction's
    `keyGroups` and dep-groups-seen copy. Footer version 3 -> 4; 1-3 are
    refused as malformed. Spec D2 amended 2026-11-30 (and E1 step 4's
    `depgroupToKey` sentence).
  - Files: `jobqueue/store_segment.go`, `store_seal.go`,
    `store_history.go`, `store_compact.go`; tests
    `store_segment_test.go`, `dbstart_fixture_test.go` (recipe note);
    `developers/soak/dbstart/testdata/store.tar.gz` regenerated with
    `TestWriteDBStartFixture` (with the old tar `TestRunPrintsBboltColumns`
    fails on the version 3 footer; hist 643 -> 640 bytes);
    `.docs/customdb/spec.md`, `.docs/customdb/phases/incidentals.md`.
  - Tests: no new test, as no supported behaviour changes (testing
    principles, cleanup and removal). Removed assertions that only checked
    the removed sections: `TestHistSegmentWriter` footer `depGroups` and
    `depGroupsSeen`; `TestHistIndex` `x.depGroups` (now asserts
    `x.revDeps`, the group map a query reads); `TestHistSegmentGroupSections`
    dep groups seen (it keeps the rep group end times); the
    `TestHistFooterParse` malformed cases "with dep groups out of order"
    and "with dep groups seen out of order" (the unsorted-keys case now
    uses the reverse dep group postings).
  - Memory (scratch test, not committed: one sealed segment of 100,000
    completions, 2 runs each, HEAD vs this change): each job in its own
    dep group and one shared: segment 30.9MB -> 18.4MB, footer frame
    13.3MB -> 5.0MB, loaded index heap 12.7MB -> 3.2MB, open segment
    builder heap 35.3MB -> 26.9MB; each job in one of 10 shared dep
    groups: segment 21.8MB -> 18.4MB, footer 6.6MB -> 5.0MB, index 3.2MB
    -> 3.2MB, builder 28.7MB -> 22.0MB.
  - `make speed` (SPEED_BASE = `git archive` of d1a4b6d7, 12 rounds):
    PASS, no benchmark or scenario worse by more than 10% at p<0.05.
    ArchiveJobs 266.8ms -> 98.4ms (-63%), AddJobs -84%, UpdateJobState
    -80%, RepGroupStatusDetails/1000 -79% and /10000 -69%. Log:
    `<scratchpad>/impl-dg/makespeed.log`, results
    `<scratchpad>/impl-dg/speed/run-1796050781/`.
  - Gates: `go vet` (netgo; netgo,race; netgo,reliability;
    netgo,reliability_repro; netgo,reliability_repro,reliability) clean;
    `make lint` 0 issues; `make test` 1336 passed, 25 skipped; `make race`
    1336 passed, 24 skipped (37 packages). Logs in `<scratchpad>/impl-dg/`.
  - Review round 1 FAIL, fixed (cycle 2), tests only (production code
    unchanged):
    - Mutant L, `parseHistFoldJob` dropping a replayed fold frame's
      Dependencies.DepGroups: new Convey in `TestLogStoreHistoryFolded`,
      "a job depending on a dep group, folded only into the open segment,
      whose wal a checkpoint dropped, is put back live after reopen when a
      member of it is added" (the reviewer's probe; `jobsToQueue` must be
      the dependent then the member).
    - Mutant "footer version 3 accepted": `TestHistSegmentOpen`'s
      "version 1 is corrupt" Convey now runs for versions 1, 2 and 3.
    - Mutants (scratch copy, targeted tests): L and v3: 2 of 2 KILLED, each
      by the new test (L: only the dependent missing from `jobsToQueue`;
      v3: the open succeeds on the version 3 footer).
    - Gates: `go vet` (netgo; netgo,race; netgo,reliability;
      netgo,reliability_repro; netgo,reliability_repro,reliability) clean;
      `make lint` 0 issues; `make test` 1336 passed, 25 skipped; `make race`
      1336 passed, 24 skipped (37 packages). Logs in `<scratchpad>/impl-dg2/`.
- [x] E5 test-strength follow-ups: backup of a store with sealed and open
  segments via `TestClientBackupDBSelfContained`; `.hist.tmp` member equals
  the open file's prefix to its mark; the tar's wal range
  `min(ckptFrom, folded.file)` (incidentals.md, 2c.2 review).
  - (1) New Convey in `TestClientBackupDBSelfContained`: a manager on the
    log store (folder paused) with 6 jobs reserved, started and archived
    through the client then folded and sealed, 6 more folded into the open
    segment, and one live job. `Client.BackupDB`'s file, started as
    `dbFile`, restores 1 sealed segment, the open segment holding the
    second 6, 12 complete and 1 live.
  - (2) `TestLogStoreSelfContainedBackupSegments`' fold-and-seal Convey
    takes the open segment's mark after the hook's fold (the commit the
    backup copies to), and asserts the sealed `.hist` is longer than it
    and the `.hist.tmp` member equals the file's prefix to it.
  - (3) Redundant, so simplified: recovery replays no wal file before the
    checkpoint's `walFrom` (`walFilesFrom` drops them), the checkpoint's
    backlog holds history's unfolded records from its `histFrom` to
    `walFrom`, and the copied history's folded position is at or past
    `histFrom` (`dropFolded` raises `dropped` only after the open
    segment's commit marks it, and `backup` holds `ckptMu`). The files
    below `walFrom` exist only while an incremental backup gates their
    deletion, and a restore never reads them. The tar now starts its wal
    files at `ckptFrom`; `tarSegments`/`tarOpenSegment` no longer return
    the folded position. Spec "Location, lock, conversion, restore and
    backup" amended 2026-11-30. `TestLogStoreSelfContainedBackupOpenSegment`
    now asserts its fixture has history's folded position in a wal file
    before `walFrom` (the state the old `min` served), and still restores
    all 10 complete. No test can need the earlier files, so there is no
    kill evidence for (3); `make test`/`make race` passing on the
    simplified code is the package-wide check.
  - Files: `jobqueue/store_backup.go`, `jobqueue/store_backup_test.go`,
    `.docs/customdb/spec.md`, `.docs/customdb/phases/incidentals.md`.
  - Kill evidence (rsync scratch copy, store_backup_test.go at HEAD, then
    the new one):
    - M2, `tarOpenSegment` copying the whole file (`f.Stat().Size()` for
      header and copy): SURVIVED HEAD's `-run
      'Backup|Restore|SelfContained|Segment|Seal|Fold'` (ok, 91s); KILLED
      by the new (2) assertion (`.hist.tmp` sha256 differs).
    - M1, `tarSegments` leaving out the open segment: SURVIVED HEAD's
      `TestClientBackupDBSelfContained`; KILLED by the new (1) Convey
      (restore fails, "history's folded position ... is before checkpoint
      ... and its backlog"). The store-level E5 tests kill it at HEAD too:
      (1) adds the user path, not a package-wide kill; no server-only
      mutant exists, as a tar `dbFile` and a tar backup restore through
      the same `fillFromFile`/`extractStoreBackup`.
  - `make speed` (SPEED_BASE = `git archive` of d1a4b6d7, 12 rounds):
    PASS. Log `<scratchpad>/impl-e5/makespeed.log`, results
    `<scratchpad>/impl-e5/speed/run-1796063279/`.
  - Gates: `go vet` (netgo; netgo,race; netgo,reliability;
    netgo,reliability_repro; netgo,reliability_repro,reliability) clean;
    `make lint` 0 issues; `make test` 1336 passed, 25 skipped; `make race`
    1336 passed, 24 skipped (37 packages). Logs in `<scratchpad>/impl-e5/`.
- [x] `/tmp/wr-store-backup-*` directories leak on the dev host, probably
  from aborted `openLogBackupFileInspector` runs; clean up on every path
  (incidentals.md, 2c.2 review).
  - Cause: the only creator is the test-only `openLogBackupFileInspector`
    (`jobqueue/store_log_inspect_test.go`), which restored into
    `os.MkdirTemp("", "wr-store-backup-")` and removed it only in its
    closer (its own error paths did clean up). Two paths skip the closer:
    a failed `So` between the open and the close (several callers close
    inline after assertions, e.g. the crash-point loops in
    `store_backup_tick_test.go` and `backupHoldsOrRefuses`; a failing `So`
    panics past them), and a test binary killed or timed out with an
    inspector open. Every one of the 16 leftovers holds a fully restored
    store with its `queue.db.lock`, so each was an open that succeeded and
    was never closed. No product code creates these dirs.
  - Red command:
    `CGO_ENABLED=1 go test -tags netgo --count 1 ./jobqueue -run 'TestLogBackupInspectorTempDir'`
    (new; it runs the test binary as `TestLogBackupInspectorChild`, which
    opens an inspector and never closes it, once returning and once killed,
    with `TMPDIR` pointed into the test's own temp dir so the red run leaks
    nothing). Failing output at 5c8001fe:

    ```text
    Line 313:
    expected /tmp/TestLogBackupInspectorTempDir1460458904/001/wr-store-backup-3968949607 not to exist, but Lstat gave error <nil>
    Line 325:
    expected /tmp/TestLogBackupInspectorTempDir1460458904/001/wr-store-backup-865992355 not to exist, but Lstat gave error <nil>
    --- FAIL: TestLogBackupInspectorTempDir (0.07s)
    ```

  - Approach: the restore dir is now a `newTestTempDir("store-backup")`
    (`wrtest-<pid>-store-backup-*`), the package's existing tracked temp
    dir: the closer still removes it at once, `TestMain` removes one a test
    abandoned when the binary exits, and `reapDeadTestTempDirs` removes one
    a killed binary left at the next run's start. A SIGKILL cannot run a
    defer, so the reaper is the only cleanup that path can have.
  - Files: `jobqueue/store_log_inspect_test.go` (fix, the regression test
    `TestLogBackupInspectorTempDir` and its child).
  - The 16 dirs on the dev host all hold `history.bolt`, which only builds
    before 2d.1 wrote, no process holds a file or cwd in any of them, and
    nothing reaps the old name: safe to remove by hand.
  - No hot path touched (test-only file), so no `make speed`.
  - Gates: `go vet` (netgo; netgo,race; netgo,reliability;
    netgo,reliability_repro; netgo,reliability_repro,reliability) clean;
    `make lint` 0 issues; `make test` 1337 passed, 26 skipped; `make race`
    1337 passed, 25 skipped (37 packages). `/tmp/wr-store-backup-*` stayed
    at 16 and no `wrtest-*-store-backup-*` dir was left after either run.
    Logs in `<scratchpad>/impl-leak/`.
- [x] Vestigial single-kind seams: `storeKind`, `ServerConfig.storeKind`,
  `forEachStore`, `WR_TEST_STORE` and the change-ahead seam. Decision:
  remove, keeping A5 recordings replayable (incidentals.md, 2e.1).
  - Approach: removed `storeKind`/`storeKindLog`, `storeConfig.kind` and
    `ServerConfig.storeKind` (`openStoreKind` is now `openStoreUnwrapped`);
    removed `prepareJobChange`, `moveJobChangeAhead`,
    `discardJobChangeAhead`, `jobChangeAhead` and its `outdate`, and renamed
    `queueJobChangeAhead(ctx, job, nil, change)` to
    `queueJobChange(ctx, job, change)`. With them went `Job`'s
    `changesAhead`/`writeLocks` counting and its `Lock` override (only the
    change-ahead path used them), `suspendedJob`'s predicted resume state,
    and the server's `prepareJobChange` wrapper. The test hook it called is
    now `beforeJobChangeHook`, called at the same points (kick, suspend,
    resume, abandoned reservation, before the queue call). Behaviour is
    unchanged: the log store prepared nothing, so every removed call was a
    no-op returning nil.
  - A5: committed recordings were not touched. Replay adds the three handle
    calls to `skippedReplays` (counted in `skipped`, like Phase 1's removed
    methods) and replays a recorded `queueJobChangeAhead` as
    `queueJobChange`, still noting bbolt's live record when it carried a
    handle; `recChange.Ahead` stays for decoding (`recMove` went, as nothing
    decodes its fields). New recordings record `queueJobChange`. Evidence:
    every committed bbolt recording replays with no mismatch
    (`TestStoreRecordReplayLiveDependents` incl. "changed ahead with a
    handle" and "flipped", `TestStoreRecordReplayAcrossStores` now asserting
    exactly 5 skipped: 3 prepares, 1 move, 1 discard,
    `TestHistoryReplaySealedEachWrite` likewise, `TestStoreReplayLearned`,
    `TestStoreRecordRemovedMethodsInput`); the Phase 0 prodsim recording
    (`WR_STORE_REPLAY`, 400,863 calls) replays with 604 skipped (1
    `setBatchTuning` + 603 handle calls) and 0 mismatches
    (`<scratchpad>/impl-seam/prodsim-replay.log`; 1665s test time against
    331.7s at 1g.2, on a tree with Phase 2's history, not attributed).
  - Tests converted: every `forEachStore` loop (in `backup_stream`,
    `crash_mid_add_guard`, `dup_breakdown`, `readd_queued`,
    `release_resend_applied`, `running_dependent_archive`,
    `reliable4_dependency_tx`, `store_addbench`, `store_crash`,
    `store_compact`, `store_inspect`, `store_jobs`, `store_limit_groups`,
    `store_lock`, `store_modify_race`, `store_open`, `store_record`,
    `store_reserve`, `store_stats`, `store_wipe`) is now a plain Convey on
    the log store with its assertions unchanged; helpers lost their kind
    parameter (`openTestStore`, `openStoreIn`, `openStoreOf`,
    `convertStoreConfig`, `openRecordingStoreIn`, `startReserveTestManager`,
    ...), and `rdrRunningWaiter`/`dgrStartServer` their now unused
    `configure`. The crash child no longer gets `WR_CRASHTEST_CHILD_KIND`.
    Removed only assertions on the removed seam: `TestJobChangeAheadOverlapping`
    (the `Job` counters), `kick_stale_job_test`'s `changesAhead` zero checks,
    and `TestStoreRecordReplay`'s two handle mutants (a flipped prepare
    answer, a nil move). `TestStoreReplayChangeHandles` became
    `TestStoreReplayQueuedChanges`: two changes queued in reverse order
    replay with 0 skipped, no mismatch and the changes stored, and the same
    recording rewritten as bbolt recorded it (`asChangesAhead`: a prepare
    per change, queued as `queueJobChangeAhead` with its handle) replays
    with 2 skipped, no mismatch and the changes stored. Test list (go test
    -list, every tag set): -1 (`TestJobChangeAheadOverlapping`), and the
    rename.
  - Docs: spec A1 (store interface), A2, A3, A5, C3 and F6 amended
    2026-11-30; `DEVELOPERS.md` drops `WR_TEST_STORE` and says how old
    recordings replay; incidentals entry ticked.
  - Files: `jobqueue/store.go`, `store_log.go`, `store_record.go`,
    `server.go`, `serverCLI.go`, `job.go`, `store_compact.go`,
    `store_open.go`, and the test files above plus `depgranularity_*`,
    `dbstart_fixture`, `job_test`, `jobqueue_test`, `kick_order`,
    `kick_stale_job`, `moved_on_runner`, `reliable4_recovery_log`,
    `reserve_backup_tail_repro`, `resume_order`, `running_dependent_rerun`,
    `store_backup*`, `store_bench`, `store_convert`, `store_export`,
    `store_fold`, `store_history`, `store_log_*`, `store_recover`,
    `store_startup_probe`, `suspend_order`, `suspend_stale_job`.
  - `make speed` (SPEED_BASE = `git archive` of d1a4b6d7 with the
    DEVELOPERS.md harness copy and settle stub, 12 rounds): PASS.
    UpdateJobState -79%, AddJobs -83%, ArchiveJobs -65% (log vs bbolt, as
    before). Log `<scratchpad>/impl-seam/makespeed.log`, results
    `<scratchpad>/impl-seam/speed/run-1796073429/`. Against HEAD
    10a66ac6 (`SPEED_BENCH='UnderReserveLoad|UpdateJobState'`, 12 rounds),
    the changed paths: PASS, Kick/Resume/Suspend/AddMany UnderReserveLoad
    and UpdateJobState all `~` (sec/op geomean +0.8%, p>=0.07); every window
    criterion ok. Results
    `<scratchpad>/impl-seam/speed-vs-head/run-1796075251/`.
  - Gates: `go vet` (netgo; netgo,race; netgo,reliability;
    netgo,reliability_repro; netgo,reliability_repro,reliability) clean;
    `make lint` 0 issues; `make test` 1336 passed, 26 skipped; `make race`
    1336 passed, 25 skipped (37 packages): one fewer than item 4, the
    removed `TestJobChangeAheadOverlapping`. Logs in
    `<scratchpad>/impl-seam/`. The first `make test` failed
    `TestHistoryReplaySealedEachWrite` (its bolt workload replay asserted
    0 skipped, now 5), fixed before the passing run.
- [x] `cmd/cloud.go` `setLocalDBAside`/`syncLocalDB` replace a symlinked
  `ManagerDBFile` rather than its target. Decision: keep the behaviour (it
  predates this work and matches bbolt's teardown) and say so in spec E2
  (incidentals.md, 2d.1 review round 3).
  - Confirmed against the code: the S3 teardown (`moveLocalDBAsideForS3`)
    only renames the link itself to `.old`, syncing nothing; otherwise
    `syncLocalDB` renames `.sync` onto the link, which
    `freeLocalDBForBackup` (statting through it) first sets aside at `.old`
    only if its target is a store directory. Either way the link is moved or
    replaced and its target left alone. `git show develop:cmd/cloud.go` does
    the same: the S3 branch `os.Rename(config.ManagerDBFile, ...".old")`s
    the link, and `Client.BackupDB` renames its staged file over the path.
  - Docs only, no code change: spec E2 amendment dated 2026-12-01 (phase 2
    pre-gate item 6) after the 2d.2 one; incidentals entry ticked.
  - Files: `.docs/customdb/spec.md`, `.docs/customdb/phases/incidentals.md`.
- [x] Leftover bbolt comment sweep and wording items from the 2e.2 review
  round 2 (incidentals.md, last entry).
  - Also fold in item 5's review nits: spec A3 (`TestAddLatency1000`) and
    A5 (`TestStoreReplay`) still mention `WR_TEST_STORE` and the store
    kind; the item 5 checklist and incidentals entries list only A1, A2
    and A5 though C3, A3 and F6 were also amended; spec D-section line
    with two stacked parentheticals ("`queueJobChange` since ..." and
    "step 1's queue move ..."); `store_record_test.go` doc comments of
    `replayedFoldErrors` and `replayedWithSlowLoads` ("of the given
    kind") and the unwrapped 115-column line in `recordWorkload`'s;
    `store_inspect_test.go` "each store kind's opener" comments.
  - Approach: every comment the entry lists, then a sweep of `bolt`,
    `bucket`, `db.go`, `archiveJob`, `archiveTx`, `transaction`,
    `history.bolt` and `jobslive` in Go comments outside the converter,
    tests included, line-split forms too. Comments that described bbolt or
    deleted code as present now describe the log store (`atRiskKeys` and
    `rerunGuards` order archives and adds by `guardMu`, applied writes and
    the in-flight archives `registerRerunGuard` notes, not bolt commits).
    The `running_dependent.go` overview names `logStore.appendGuardedAdd`;
    it says a rerun mark's state record takes its seqs under the job's read
    lock and is not made once a successful completion is being archived,
    since a later record would take later seqs and override the archive's
    live record; and it says an archive of a dependent waits for the
    guarded add's write to finish (`awaitArchivePeers`), not that the
    store applies an add's records together. Comparisons that stay true
    are in the past tense; "live bucket"/"complete bucket" became the live
    jobs/history; references to deleted code (`db.decodeJob`,
    `db.archivedDecodes`, `db.retrieve`, `db.archiveJob`, `archiveJob`,
    `archiveTxObserver`, `bucketEndTimeToKey`, `bucketRGEndTime`,
    `bucketLGs`, `crash_mid_add_guard_bolt_test.go`,
    `TestReliable4RecoveryDependencyTxCost`) name what exists or are
    dropped. Transactions became wal batches or writes (`handleStart`,
    `handleRelease`, `removeArchivedItem`, the dependency pass in
    `server.go`, `dependency.go`, `archive_stall_test.go`); fold tests and
    test comments that put history in `history.bolt` now say history
    segments. Comments about the converter, bbolt recordings, `.bolt-pre-`
    files, S3 buckets, histogram and radix buckets and the queue's lost
    bucket are unchanged, and so is `store_stats.go`'s `writerStats`,
    whose "transaction" is the folder's unit and matches its logged `txs`
    field.
  - Wording: `ErrDBUnreadable` is "could not open the database" (was
    "... database file"; no test or doc matched the text, and E-section
    errors "keep their meaning"); `Serve`'s godoc says "creates a
    database". The startup messages saying "db file" are left: spec E2
    keeps them word for word and 19 test assertions match them.
    `DEVELOPERS.md` §6's wal row says the writer also rotates at 256MiB
    (`walSegmentSize`); the CHANGELOG says S3 "moves" the old object.
  - Item 5 nits: spec A3 and A5 describe the log store only; C3's step 5
    has one parenthetical; the item 5 checklist and incidentals entries
    list A1, A2, A3, A5, C3 and F6; `store_record_test.go` and
    `store_inspect_test.go` comments drop the store kind, and
    `recordWorkload`'s doc is wrapped.
  - Files: `cmd/manager.go`, `jobqueue/behaviours.go`, `client.go`,
    `cmdvariants.go`, `dependency.go`, `depgroups.go`, `job.go`,
    `reqstat_cache.go`, `running_dependent.go`, `server.go`,
    `serverCLI.go`, `store.go`, `store_add.go`, `store_flat.go`,
    `store_history.go`, `store_history_page.go`, `store_history_read.go`,
    `store_limits.go`, `store_log.go`, `store_open.go`,
    `store_runstate.go`, `store_segment.go`, `utils.go`; tests
    `add_fails_after_write`, `archive_stall`, `crash_mid_add_guard`,
    `crash_mid_add_rerun`, `depgranularity_recovery`,
    `depgranularity_startup`, `job`, `kick_stale_job`, `reliable2_startup`,
    `reliable3_recovery_schedgroup`, `reliable4_dependency_tx`,
    `reliable4_execfail`, `reliable4_history_scan`,
    `reliable4_limit_removal`, `reliable4_prestart_retries`,
    `reserve_backup_tail_repro`, `reserve_durability`,
    `running_dependent_rerun`, `store_checkpoint`, `store_convert`,
    `store_fold`, `store_inspect`, `store_log_ops`, `store_open`,
    `store_record`, `suspend_stale_job`; `CHANGELOG.md`, `DEVELOPERS.md`,
    `.docs/customdb/spec.md`, `.docs/customdb/phases/incidentals.md`.
- [x] `flatZoneOf` in `jobqueue/store_flat.go` caches only the last zone it
  decoded, so records whose start and end zones alternate (jobs running
  across a GMT/BST change) build a new `time.FixedZone` per decode:
  `BenchmarkRepGroupStatusDetails` with alternating zones went from 64 to
  3,304 allocs/op at 1,000 jobs. Cache a few zones (incidental from item 1
  cycle 2).
  - Cause: at d835827f every miss of the one-slot cache allocated its own
    `&flatZone{}`, and, for a zone that is not a whole number of hours from
    UTC, a new Location from `time.FixedZone` (3 allocations). Go 1.27's
    `time.FixedZone("", offset)` returns a shared Location, allocating
    nothing, for whole-hour offsets from -12h to +14h (GOROOT
    `src/time/zoneinfo.go`; measured 0 allocs for +1h, -1h, +14h; 3 for
    +15h and +5:30). So a decode alternating CEST and CET cost 2 allocs
    (two `flatZone`s), and one alternating +5:30 and +5:45 cost 8.
  - Design: `flatZoneOf` returns `time.FixedZone` directly for whole-hour
    offsets, uncached. Other offsets go through `flatZones`, the last 2
    (`flatZoneSlots`, the two zones either side of a summer time change,
    such as Adelaide's +9:30 and +10:30) in an array of
    `atomic.Pointer[flatZone]`, still lock-free; a miss replaces the
    older slot, picked by an atomic counter. Two racing misses can add one
    zone twice, which is harmless.
  - Red command:
    `CGO_ENABLED=1 go test -tags netgo --count 1 ./jobqueue -run 'TestFlatCodec'`.
    `TestFlatCodecAllocations`'s "even when its start and end times are in
    different zones, whole-hour or not" decodes a run state in +5:30 and
    +5:45 and one in CEST and CET in each run, requiring their offsets and
    0 allocs. At d835827f's `store_flat.go`:

    ```text
    store_flat_test.go Line 630:
    Expected: 0
    Actual:   10
    ```

  - Zone match test: `TestFlatCodec`'s "times in more zones than the zone
    cache holds, some under an hour apart or the same distance either side
    of UTC or the same minutes past the hour, ..." takes the offsets
    +9:30, +10:30, +5:30, -5:30, +5:45, +1:30, -4:30, +1:00, -1:00 and
    +5:00 (seven not whole hours, more than `flatZoneSlots`). +9:30 and
    +10:30 were added after the third review, whose mutant N1 (match on
    `z.minutes%60 == minutes%60`) survived; it is now KILLED (+10:30
    decoded as +9:30).
    Each neighbouring pair is a run state's StartTime and EndTime, decoded
    twice in a row, so the first decode can miss and the second hits both
    zones (the last two looked up), without relying on the fixture's own
    times. Every decode requires both offsets and both `UnixNano`s.
  - Mutants, each alone in a scratchpad copy, run with
    `go test -tags netgo -count 1 ./jobqueue -run 'TestFlatCodec|TestStatusSummary'`:

    | Mutant | Change | Verdict |
    | --- | --- | --- |
    | C2 | match on `z.minutes/60 == minutes/60` | KILLED (Line 129: +5:45 read as +5:30) |
    | M2 | match on `z.minutes*z.minutes == minutes*minutes` | KILLED (Line 129: -5:30 read as +5:30) |
    | M6 | scan `range flatZoneSlots - 1` slots | KILLED (Line 630: 5 allocs) |
    | M7 | never store into `flatZones` | KILLED (Line 630: 6 allocs) |
    | S1 | store every miss in slot 0 | KILLED (Line 630: 8 allocs) |
    | S2 | slot `Add(1)%flatZoneSlots`, no `-1` | SURVIVED, equivalent |
    | ST1 | match any non-nil slot | KILLED (Line 129) |
    | ST2 | store the zone under `minutes + 1` | KILLED (Line 630: 8 allocs) |
    | B1 | no whole-hour bypass | KILLED (Line 630: 10 allocs) |
    | B2 | bypass on `minutes%30 == 0` | KILLED (Line 630: 3 allocs) |
    | B3 | bypass on `minutes%minutesPerHour != 0` | KILLED (Line 630: 6 allocs) |
    | B4 | bypass returns `-minutes` | KILLED (Line 68, fixture's BST EndTime) |
    | d835827f | the one-slot cache | KILLED (Line 630: 10 allocs) |

    S2 is equivalent: it only moves which slot the first miss takes. Any
    `flatZoneSlots` consecutive counter values map to distinct slots
    either way, so both keep the last `flatZoneSlots` zones missed, and
    2 divides 2^32, so the counter's wrap keeps that too.
  - Benchmark: `BenchmarkRepGroupStatusDetails` gained `1000-two-zones`
    (jobs start at +1:00 and most end at -5:30) and
    `1000-two-half-hour-zones` (+9:30 and +10:30);
    `seedStatusSummaryHistory` now takes the start and end zones' minutes.
    12 interleaved rounds of four `store_flat.go`s, benchstat
    (`<scratchpad>/impl-zone2/bench/`):
    - d835827f against this fix: `1000-two-zones` 3,304 -> 64 allocs/op
      (-98.06%), 399.9Ki -> 278.4Ki B/op (-30.38%), 883.0us -> 725.2us
      (-17.87%); `1000-two-half-hour-zones` 5,248 -> 64 allocs/op
      (-98.78%), 501.1Ki -> 278.4Ki B/op (-44.45%), 998.1us -> 730.6us
      (-26.81%), all p=0.000. `1000` 704.9us -> 746.2us (+5.85%,
      p=0.006, allocs and B/op unchanged, the same code path for a single
      whole-hour zone, under 10%; `make speed` below reads it as unchanged
      at p=0.799); `10000` unchanged.
    - M7 (bypass, never caching) against this fix: `1000-two-zones` 2,062
      -> 64 allocs/op and 863.8us -> 725.2us (-16.05%);
      `1000-two-half-hour-zones` 5,926 -> 64 allocs/op and 1,055.7us ->
      730.6us (-30.80%). So the cache, not the bypass, makes these gains:
      the bypass alone only stops the +1:00 misses' `flatZone` allocations
      (3,304 -> 2,062), and a non-whole-hour zone allocates 3 times per
      decode without the cache.
    - The reviewed 4-slot cache without the bypass against this fix: every
      figure unchanged (~).
  - `make speed` with `SPEED_BENCH='^BenchmarkRepGroupStatusDetails$'`
    and `SPEED_SCENARIOS=none` against a `git archive` of d835827f given
    the DEVELOPERS.md harness copy plus this tree's
    `status_summary_decode_test.go` (so base has both two-zone cases):
    PASS. `1000-two-zones` -18.22% sec/op, -30.38% B/op, -98.06%
    allocs/op; `1000-two-half-hour-zones` -26.35% sec/op, -44.45% B/op,
    -98.78% allocs/op (all p=0.000); `1000` and `10000` unchanged (~,
    p=0.799 and 0.977). Results in
    `<scratchpad>/impl-zone2/speed/run-1796107160/`.
  - Files: `jobqueue/store_flat.go` (fix), `jobqueue/store_flat_test.go`,
    `jobqueue/status_summary_decode_test.go`.
  - Gates (with items 9 and 12): `go vet` (netgo; netgo,race;
    netgo,reliability; netgo,reliability_repro;
    netgo,reliability_repro,reliability) clean; `make lint` 0 issues;
    `make test` 1338 passed, 26 skipped; `make race` 1338 passed, 25
    skipped (37 packages). Logs in `<scratchpad>/impl-zone2/gates/`.
- [x] No test asserts that a recorded `queueJobChange` is flagged as a write:
  removing it from `recordedWrites` in `jobqueue/store_record.go` survives
  the suite (also at 10a66ac6 for `queueJobChangeAhead`). Add a test
  that fails without it (incidental from item 5 review, mutant M10).
  - What the flag drives: a replay does not count a mismatch for a call
    that overlapped a recorded write (`writeSpans.overlaps`), and probes
    learned requirements after a write. The overlap is the observable one.
  - Test: `TestStoreReplayOverlap` gained "Given a log recording of a
    wrongly answered read made during a queued job change, and of the same
    read after it". A `recordingStore` over `duringChangeStore` (whose
    `queueJobChange` runs a `retrieveRepGroups` through the recorder once
    the change is queued) records an add, the change with the read inside
    it, and the read again after; both reads' digests are then made wrong.
    Replayed, only the read after the change is a mismatch.
  - Red (mutant M10, in a scratchpad copy, `"queueJobChange": true`
    removed from `recordedWrites`):
    `CGO_ENABLED=1 go test -tags netgo --count 1 ./jobqueue -run 'TestStoreReplay|TestStoreRecord'`

    ```text
    store_record_test.go Line 1472:
    Expected: []jobqueue.replayMismatch{jobqueue.replayMismatch{Seq:8, Method:"retrieveRepGroups"}}
    Actual:   []jobqueue.replayMismatch{jobqueue.replayMismatch{Seq:5, Method:"retrieveRepGroups"}, jobqueue.replayMismatch{Seq:8, Method:"retrieveRepGroups"}}
    --- FAIL: TestStoreReplayOverlap (0.08s)
    ```

    `queueJobChangeAhead` is no longer recorded (the recorder records only
    `queueJobChange`; a bbolt recording carries its own Write flag), so it
    has no `recordedWrites` entry to defend.
  - Files: `jobqueue/store_record_test.go` (test only).
- [x] The Phase 0 prodsim A5 replay (400,863 calls) takes about 1,600s on
  10a66ac6 and on item 5's tree under matched load, against 331.7s at
  gate 1g.2: about 4.8x slower. Find the commit that slowed it and fix the
  cause if it is a real store slowdown, not just a replay-harness cost
  (incidental from item 5 review; A/B logs in
  `<scratchpad>/rev-seam/replay-*.log`).
  - Cause: replay harness only, from `80a45034` (2b.2b). The replay folds
    the log store before each learned-requirements probe through the test
    hook `flush`, and that commit made `flush` also `sealNow` the open
    history segment. So every probe that followed a fold with history
    sealed a tiny `.hist` segment: 4,180 sealed segments 60s into a
    replay of the first 300MB of the recording. Every later fold then
    listed the directory (`walFileNumbers` in `foldRead.readLog`,
    `os.ReadDir` plus its sort) and history queries read every segment,
    so the cost grew with the replay. A server seals at
    `histSegmentBytes` or `histSegmentAge` (1h), never per fold.
  - Profile (HEAD d97aa118, first 300,000,000 bytes of the recording,
    76,252 calls): 96.3s; `logStore.flush` 73% of CPU, of which
    `walFileNumbers` 43% (`getdents` 20%, the sort 15%).
  - Fix: `learnedFold` gives the replay `foldFlushed` (wait for writes,
    then `foldNow`), so the open segment seals only when due, as in a
    server; `flush` is `foldFlushed` then `sealNow` for tests that want
    sealed history. Sealed-segment replay stays covered by
    `TestHistoryReplaySealedEachWrite` (spec D3 test 1). Spec A5 notes
    it. No store code changed.
  - Test: `TestStoreReplayLearned` gained "replayed against a fresh log
    store, it folds before each probe without sealing a history segment"
    (no sealed `.hist` after the replay). Red before the fix:
    `Expected [1 2] to be empty (but it wasn't)!`
  - A/B, sequential, local disk, prebuilt binaries: the 300MB prefix
    96.3s (HEAD) against 41.2s (fixed); the full recording on the fixed
    tree 212.1s test time (3:32 wall, 141s user, peak RSS 416MB),
    400,863 calls, 604 skipped, 0 mismatches, against 1,603.9s for HEAD
    in the review A/B and 331.7s at 1g.2.
  - Files: `jobqueue/store_log_inspect_test.go`,
    `jobqueue/store_record_test.go` (test only), `.docs/customdb/spec.md`.
- [x] `logStore.storeEnv` stores `append([]byte(nil), env...)`, which is nil
  for an empty env, so until a restart `retrieveEnv` returns nil for a
  stored empty env (after reopening it returns non-nil, length 0). bbolt
  on develop returned the stored non-nil value, and `fillEnvFromDB`
  relies on the distinction: REST adds call `s.db.storeEnv([]byte{})`
  (`serverREST.go`), so before any restart a REST-added job with a `run`
  behaviour gets `errEnvNotInDB` and the behaviour is refused. User-facing
  regression against develop; fix and add a test (incidental from item 7,
  confirmed by a throwaway probe).
  - Cause: only the live write in `storeEnv` (`jobqueue/store_log.go`)
    dropped the empty slice to nil. Every other copy keeps it: recovery
    and the checkpoint merge read the record back with `slices.Clone` of
    a non-nil body, the checkpoint rewrites `state.envs` blobs as records,
    and the bbolt converter writes its envs as records that recovery
    then reads, so a reopened store already returned non-nil and empty.
  - Red command:
    `CGO_ENABLED=1 go test -tags netgo --count 1 ./jobqueue/ -run 'TestStoreEnv$|TestLostRESTJobRunsItsRunBehaviour' -v`
    Failing output at a6253ac8 (with the new tests):

    ```text
    msg="failed to run behaviours for a killed lost job" err="1 error occurred:
    * run behaviour refused: the job's environment could not be read: no
    environment is stored in the database under the job's env key: 3df09dfc..."
      Actual:   'open /tmp/TestLostRESTJobRunsItsRunBehaviour2495677199/001/ran_in.txt: no such file or directory'
    --- FAIL: TestLostRESTJobRunsItsRunBehaviour (1.18s)
      Expected '[]' to NOT be nil (but it was)!
      Expected '[]' to NOT be nil (but it was)!
    --- FAIL: TestStoreEnv (0.02s)
    ```

  - Approach: `storeEnv` stores `append([]byte{}, env...)`, so the live
    blob is never nil, for a `[]byte{}` or a nil env alike, which is what
    a reopened store reads back. `retrieveEnv` returns nil only for a key
    never stored.
  - Tests: `TestLostRESTJobRunsItsRunBehaviour` (user path: a job POSTed
    to the REST API with an `on_failure` `run` behaviour is lost, killed
    by the manager, and the behaviour runs in the lost workspace before
    any restart; the `lostRun` fixture gained a `viaREST` option);
    `TestStoreEnv` gained cases for `[]byte{}` and nil envs reading back
    non-nil and empty both live and after a reopen, with an unstored key
    reading nil.
  - Files: `jobqueue/store_log.go` (fix),
    `jobqueue/lost_job_behaviours_test.go`, `jobqueue/store_jobs_test.go`.
  - Test strength, in a scratchpad copy: reverting the fix fails both
    tests as above; `slices.Clone(env)` (nil stays nil) fails
    `TestStoreEnv`'s nil case; recovery keeping an empty blob nil fails
    `TestStoreEnv` after the reopen.
  - No `make speed`: `storeEnv` writes once per distinct env, no
    benchmark or `make speed` scenario reaches a new env write, and for a
    non-empty env the change allocates exactly as before (`[]byte{}` does
    not allocate).
  - Gates: `go vet` (netgo; netgo,race; netgo,reliability;
    netgo,reliability_repro; netgo,reliability_repro,reliability) clean;
    `make lint` 0 issues; `make test` 1337 passed, 26 skipped; `make race`
    1337 passed, 25 skipped (37 packages). Logs in `<scratchpad>/impl-env/`.
- [x] No test covers an empty env across a checkpoint: changing
  `store_checkpoint.go`'s env rewrite to skip empty blobs survives the
  suite, and would refuse a REST-added job's `run` behaviour after a
  checkpoint and reopen. Add a test: store `[]byte{}`, checkpoint, reopen,
  and require `retrieveEnv` non-nil and empty (incidental from the storeEnv
  review, mutant M5).
  - Test: `TestLogStoreCheckpointKeepsEmptyEnv` stores `[]byte{}`, makes a
    checkpoint (asserting it dropped every wal file below its cut, so the
    env can come back only from the checkpoint), then requires
    `retrieveEnv` non-nil and empty, live and after a reopen.
  - Red (mutant M5, in a scratchpad copy, `if len(blob) == 0 { continue }`
    in `checkpointMerge.unreferenced`'s env loop):
    `CGO_ENABLED=1 go test -tags netgo --count 1 ./jobqueue -run 'TestLogStoreCheckpointKeepsEmptyEnv|TestStoreEnv$'`

    ```text
    store_checkpoint_test.go Line 854:
    Expected '[]' to NOT be nil (but it was)!
    --- FAIL: TestLogStoreCheckpointKeepsEmptyEnv (0.01s)
    ```

  - Files: `jobqueue/store_checkpoint_test.go` (test only).
- [x] Every fold (once a second) lists and sorts the whole store directory
  through `walFileNumbers` in `foldRead.readLog`, so its cost grows with
  the number of sealed `.hist` segments (about one an hour at low volume,
  around 8,760 a year: a few milliseconds per fold). In the A5 replay with
  4,180 segments it took 43% of CPU. Keep the wal file list in memory (or
  otherwise stop the fold's cost growing with the segment count) and add a
  test or benchmark showing the fold's directory cost does not grow with
  segments (incidental from item 10).
  - Also listing the whole directory, so growing with the segments: each
    backup tick (every 30s; `holdCheckpoints` and `versionCheckpointSealed`
    through `checkpointNumbers`, `shipWAL`, and `deleteShipped`'s
    `deleteRedundant`, which listed it twice) and each checkpoint (every
    5 minutes; `findFiles` and `deleteRedundant`). Seals list nothing;
    `removeOtherHistTmps` and `loadHistIndex` run only at open, and the
    first tick's backup preparation (`forgetBackupContents`,
    `startAgainIfNotContinued`, `matchRecoveryCuts`) and the on-demand full
    backup (`tarWALFiles`) still list it, once each.
  - Red command:
    `CGO_ENABLED=1 go test -tags netgo --count 1 ./jobqueue -run 'TestLogStoreDirectoryReadCost'`
    (new; counts the store's directory listings through a new seam,
    `logDirReadHook` in `readStoreDir`, which every store listing helper
    now uses). Failing output at cfb5bcf1 plus the seam and test:

    ```text
    store_files_test.go Line 78:
    Expected: 0
    Actual:   27
    (Should equal)!
    --- FAIL: TestLogStoreDirectoryReadCost (0.08s)
    ```

    New `BenchmarkLogStoreFold` (`jobqueue/store_fold_bench_test.go`: add
    one job and fold it, with 10 or 5,000 sealed-segment files in the
    directory), at cfb5bcf1, local disk: 1.24-1.41ms and 140 allocs/op at
    10 segments, 4.60-5.78ms and 10,130 allocs/op at 5,000 (one
    `os.ReadDir` entry and name per file).
  - Approach: the store keeps its wal and checkpoint file numbers in
    memory (`jobqueue/store_files.go`). Recovery lists the directory once,
    after removing a torn wal file and before deleting what its checkpoint
    made redundant (`deleteRedundantAtOpen`). The writer makes wal files in
    turn without skipping a number (spec B2), so `noteWALFilesTo(last)`
    adds every number after the last noted up to a file the writer has
    made durable: open notes the writer's first file, the fold notes its
    target's file, `shipWAL` the durable file and `findFiles` the cut.
    `deleteRedundant` forgets each wal or checkpoint file it deleted or
    found gone (a file already gone is no longer an error, as a listing
    never named it), keeping one whose delete failed, so the next
    checkpoint or tick retries it as before. `publishCheckpoint` notes a
    checkpoint once its rename succeeds, whatever the directory sync then
    returns. `walNums` has its own lock, `walMu`, as the folder, the
    checkpointer and the tick use it; `ckptNums` is under `ckptMu`, which
    every reader and writer of it already holds. `findFiles` stats each
    listed wal file from the previous checkpoint's walFrom on, so a file
    lost from the directory still fails the checkpoint with
    `errStoreCorrupt` (`TestLogStoreCheckpointMergeDamage`). The fold and
    tick no longer skip a wal file lost from the directory in their range:
    opening it now fails them, where a listing silently skipped its
    records. No file is created, renamed or deleted differently, and
    recovery still lists and checks the directory as before.
  - Tests: `TestLogStoreDirectoryReadCost` (folds, checkpoints, seals and
    backup ticks of a backed store with a sealed segment list no
    directory, and the store and its restored backup hold every job);
    `TestLogStoreRecordFileLists` (a new backed store whose 64KiB wal files
    rotate twice before its first fold ships every record of them; after
    folds, checkpoints and ticks the in-memory lists equal the directory's
    and a reopen holds every job; a wal file a checkpoint fails to delete,
    blocked by a non-empty directory put in its place through
    `logCheckpointRenameHook`, is deleted by the next).
  - Test strength, in a scratchpad copy, against the store tests
    (`-run 'Store|Checkpoint|Backup|Fold|Recover|History|WAL|Wal'`) and the
    two new tests: all 14 mutants KILLED. Rotated wal files never noted;
    deleted wal files never forgotten; a new checkpoint never noted;
    deleted checkpoints never forgotten; recovery never listing; open not
    noting the writer's first file; the fold, `shipWAL` or `findFiles` not
    noting; a failed delete counted as gone (survived the existing suite;
    killed by the new failed-delete Convey); `holdCheckpoints`,
    `versionCheckpointSealed` or `deleteRedundant` given no checkpoints;
    `findFiles` without its presence check. The two new tests alone kill
    the first ten. Results in `<scratchpad>/impl-waldir/mutants.out` and
    `mutants-owntests.out`.
  - Review fix F1: no test checked that `publishCheckpoint` notes a
    checkpoint only once its file is in place. Mutant 15 notes it before
    the rename hook and `os.Rename` and survived the whole store suite. On
    a backed store, one failed rename then leaves a phantom number, so
    every later checkpoint fails in `deleteRedundant` (`keptForBackup` ->
    `checkpointHistFromOf`) with `open .../00000003.ckpt: no such file or
    directory` and no wal file is ever deleted. New Convey in
    `TestLogStoreRecordFileLists`: a backed store whose checkpoint rename
    fails once; two later rounds of add, fold, checkpoint and tick
    succeed, leave one wal file, and the restored backup holds every job.
    In a scratchpad copy, it fails on mutant 15 with that error (line
    226, the next checkpoint) and passes on the fix: 15 of 15 mutants now
    KILLED. The reviewer also re-ran item 12's mutant M5 against the
    refactored `store_log.go`: KILLED. Nits: `removeRecordFiles`'s return
    list on one line; `removeRecordFile`'s `errr` renamed `errRm`. Gates
    after the fix: `go vet` (all five tag sets) clean; `make lint` 0
    issues; `make test` 1340 passed, 26 skipped; `make race` 1340 passed,
    25 skipped (37 packages). Logs in `<scratchpad>/impl13b/`.
  - `make speed`, `SPEED_BENCH='^(BenchmarkLogStoreFold|BenchmarkArchiveJobs|BenchmarkAddJobs|BenchmarkUpdateJobState)$'`,
    `SPEED_SCENARIOS=none`, 12 rounds, against a `git archive` of cfb5bcf1
    given the DEVELOPERS.md harness copy plus `store_fold_bench_test.go`:
    PASS. `LogStoreFold/segments=5000` 5.180ms -> 1.681ms (-67.55%), B/op
    -37.77%, allocs/op 10,130 -> 102 (-98.99%), all p=0.000;
    `segments=10` sec/op unchanged (~, p=1.000), allocs 140 -> 102
    (-27.14%); `AddJobs`, `UpdateJobState`, `ArchiveJobs` unchanged (~).
    So the fold's cost no longer grows with the segments (1.64ms at 10,
    1.68ms at 5,000). Results in
    `<scratchpad>/impl-waldir/speed/run-1796115763/`.
  - Also (item 10 review nits, test and docs only):
    `TestStoreReplayLearned`'s new Convey opens with `openTestLogStore`
    and reads the store directory's segments, with no store-type guard;
    `learnedFold`'s comment keeps the constraint without the history; spec
    A5 and item 10 say the replay's fold seals only when due, as in a
    server.
  - Files: `jobqueue/store_files.go` (new), `jobqueue/store_log.go`,
    `jobqueue/store_fold.go`, `jobqueue/store_checkpoint.go`,
    `jobqueue/store_backup_tick.go`, `jobqueue/store_recover.go`,
    `jobqueue/store_seal.go`, `jobqueue/store_segment.go` (listings through
    `readStoreDir`), `jobqueue/store_files_test.go`,
    `jobqueue/store_fold_bench_test.go` (new),
    `jobqueue/store_record_test.go`, `.docs/customdb/spec.md`.
  - Gates: `go vet` (netgo; netgo,race; netgo,reliability;
    netgo,reliability_repro; netgo,reliability_repro,reliability) clean;
    `make lint` 0 issues; `make test` 1340 passed, 26 skipped; `make race`
    1340 passed, 25 skipped (37 packages). Logs in
    `<scratchpad>/impl-waldir/gates/`.
- [x] `make lint` lints only build tag `netgo` (`.golangci.yml`), so test
  files behind `reliability` or `reliability_repro` are never linted.
  `golangci-lint run --build-tags netgo,reliability_repro ./jobqueue/...`
  reports 10 issues with a fresh cache: goconst at
  `rac_learned_bench_test.go:76` and `store_compact_test.go:111`, and gosec
  G703 in `store_backup.go`, `store_backup_tick.go`, `store_compact.go` and
  `store_seal.go`. Found at the 2g.8 reviews (2026-12-01).
  - Red command (exit 1, 10 issues):
    `golangci-lint run --build-tags netgo,reliability_repro ./jobqueue/...`
  - Cause: `make lint` ran golangci-lint once, with `.golangci.yml`'s
    `run.build-tags` (netgo only). The tests use the tags `reliability`,
    `reliability_repro` and `race` too (`runnerbinary_race_test.go`; its
    `!race` twin builds without it), so 21 tagged files were never linted.
    `new-from-rev` (origin/master) is per-run and unaffected: it keeps
    hiding old issues in each run alike.
  - G703 diagnosis: the 8 hits are inter-procedural taint findings in
    product files that only appear once the `reliability_repro` tests are in
    the package, as those open stores at `os.Getenv`-given paths (a gosec
    taint source) and reach the store's backup, compaction and seal paths.
    No single tagged file is the source: lint with each tagged file removed
    in turn (scratch clone, `<scratchpad>/impl14/try.sh`) gave 3 or 8 hits,
    never 0, flipping on files that read no env at all
    (`deletion_probes_keyblind_test.go`), which is the #584 instability that
    260906-2 found. The paths are the store's own: `fileSum` hashes backup
    downloads into the store dir under fixed names, `copyFileTo` ships wal,
    segment, checkpoint, VERSION and identity files built from `s.dir`,
    `readBackupIdentity` and the recovery-cuts file use `s.dir` plus a fixed
    name, `treeBytes` sizes the configured dbFile, and sealing removes
    `.tmp` entries a ReadDir of its own dir lists. None is untrusted input.
    A per-line `//nolint:gosec` would be reported unused by nolintlint in any
    run where the unstable finding does not fire, so it cannot be used.
  - Approach: `.golangci.yml` `run.build-tags` is now netgo, reliability,
    reliability_repro (they combine; `go vet` runs them together), and the
    `lint` target runs golangci-lint a second time with `--build-tags race`
    (which adds to the config's tags, checked: run 2 also reports the
    reliability files) for the race-only file. Both runs always run, and
    the target fails if either does; the baseline check and the whole-tree
    `golangci-lint fmt --diff` are unchanged. Goconst: a
    `racLearnedNoChange` constant beside `racLearnedRAMChange` and
    `racLearnedOtherChange` in `rac_learned_bench_test.go`; the third
    `"none"` goconst counted is old code in `reliable4_reportstorm_test.go`,
    and with two left neither hit remains. G703: extended the
    existing store exclusion rule (G703 + `jobqueue/store_(...)\.go`) to
    `store_backup`, `store_backup_tick`, `store_compact` and `store_seal`,
    with its comment saying why. Documented in the Makefile comment above
    `lint` and in DEVELOPERS.md's Gates paragraph. Not covered (as before):
    the `!linux` files, which need another GOOS, not a tag.
  - Files: `Makefile`, `.golangci.yml`, `DEVELOPERS.md`,
    `jobqueue/rac_learned_bench_test.go`.
  - Proof (scratch `git clone --shared` copies at HEAD, deleted after;
    `make lint GOLANGCI_LINT_ARGS=--new-from-rev=7b445f43`): an unused func
    appended to `reliable4_ttrmiss_test.go` (reliability_repro): HEAD copy
    `make lint` exit 0, `0 issues.`; fixed copy exit 2, `func
    reliable14LintProbe is unused (unused)` in both runs. The same probe in
    `reliable2_scale_test.go` (reliability) and `runnerbinary_race_test.go`
    (race) is reported in the fixed copy, the latter only by the second
    run. Logs `<scratchpad>/impl14/proof-*.log`.
  - Gates: red command exit 0, `0 issues.`; `go vet` (netgo; netgo,race;
    netgo,reliability; netgo,reliability_repro;
    netgo,reliability_repro,reliability) clean; `make lint` exit 0, both runs
    `0 issues.`; `make test` 1340 passed, 26 skipped (37 packages);
    `make race` 1340 passed, 25 skipped (37 packages). Logs in
    `<scratchpad>/impl14/`.
