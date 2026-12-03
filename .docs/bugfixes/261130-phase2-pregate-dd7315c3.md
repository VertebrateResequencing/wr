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
- [x] Full-details rep group retrieval (`retrieveCompleteJobsByRepGroup`,
  as used by web `ws_details_first` searches and `wr status -i` with
  details of every job) is slower on the final store than on both
  `d1a4b6d7` (bbolt) and phase 1 (`8b7ccade`): with 20KB commands and
  history folded into a segment, medians over 6 interleaved rounds were
  19.9ms against 14.8ms and 13.7ms for 1,000 complete jobs, and 226ms
  against 158ms and 116ms for 10,000 (+43% on `d1a4b6d7`). About half the
  time is zstd decompression of segment blocks. Found at gate 2g.6's
  review (prodsim `ws_details_first` p95 985ms against 1g.6's 370ms);
  `BenchmarkRepGroupStatusDetails` times only the summary path, so no
  speed gate covered it.
  - Red command (HEAD slowest in every round):
    `.docs/customdb/results/phase2-gate-2g6/rev1/details-ab-full.sh`, with
    the benchmark added to each tree's export by
    `.docs/customdb/results/phase2-gate-2g6/rev1/details-ab-mkbench.py`;
    results in `.docs/customdb/results/phase2-gate-2g6/rev1/details-ab/`.
  - Red confirmed (re-created exports of `d1a4b6d7`, `8b7ccade` and
    `215c7d06`, 6 interleaved rounds): medians 13.82ms, 13.34ms and
    19.61ms for 1,000 jobs, 148.65ms, 118.88ms and 204.55ms for 10,000;
    HEAD slowest at both sizes.
  - Cause: the folder wrote each fold chunk's completions in log order, so
    the records of rep groups completing together were interleaved in
    every 64KiB block (3 records of 20KB Cmds each). The query already
    reads each block once, reuses its zstd decoder and buffers and decodes
    each spec once, but it decompresses every block it reads whole, so a
    rep group's read decompressed every other rep group's records sharing
    its blocks: twice its own bytes in the benchmark. A conversion already
    writes rep group by rep group for this reason (spec E1). That is only
    part of the cause, though (round 2 below): each fold (about once a
    second) ends its block, so at ordinary completion rates a fold's
    completions fit in one block or a few, every rep group completing in
    it shares them, and a query reads about a block per fold holding its
    records whatever their order; and zstd decompression of the group's
    own bytes is itself slower than bbolt's mmap reads for large records.
    Ruled out by experiment: one allocation per record instead of two
    clones (slower, 160ms against 144ms: `make` zeroes), and decompressing
    each block into fresh storage the jobs alias instead of cloning (no
    gain, 150ms against 135ms).
  - Approach: `appendCompletions` stable-sorts the chunk's completions by
    rep group before writing them, keeping log order within each. The
    format is unchanged (records are still addressed by segment, block and
    index; the footer indexes a key's highest-seq record whatever the
    order), and existing segments read as before. Spec amended
    2026-12-02: "Folder and history" (completions grouped by rep group)
    and D3 (the full-details path, acceptance tests 9 to 11). This helps
    only a fold whose completions span more than one 64KiB block (about 40
    records of 1.5KB, 3 of 20KB); round 2 measures how much that is.
  - What is left is inherent to compressed segments: profiled at 10,000
    jobs after the fix, zstd decompression is 34% of the query's CPU
    (1.81s of 5.32s) and the decompressed frames' CRC check 8% (0.42s),
    neither of which bbolt-backed phase 1 pays; cloning each record out of
    the reused block buffer (31%) both earlier stores also pay.
  - Re-run of the red comparison (6 interleaved rounds, the fix as a
    fourth tree): 1,000 jobs `d1a4b6d7` 15.65ms, `8b7ccade` 14.68ms, old
    HEAD 19.69ms, fix 13.57ms; 10,000 jobs 144.57ms, 122.69ms, 208.33ms and
    150.23ms. At 10,000 the fix is level with `d1a4b6d7` within noise
    (`make speed` below: 140.7ms against 140.6ms, p=0.291) and about 20%
    behind phase 1, the decompression above. Logs
    `<scratchpad>/impl15/red-before/`, `<scratchpad>/impl15/red-after/`.
  - Speed gate: new `BenchmarkRepGroupFullDetails` (1000 and 10000; shares
    `benchRepGroupHistory` with `BenchmarkRepGroupStatusDetails`) is in
    `developers/speed.sh`'s jobqueue set and `DEVELOPERS.md`'s list. A base
    from before it reports nothing for it; for `d1a4b6d7` it was given the
    bbolt version `details-ab-mkbench.py` generates, renamed.
  - Tests: `TestRepGroupFullDetailsFromSegments` (two rep groups of 300
    jobs with 20KB Cmds archived interleaved, folded in one fold, then
    sealed): each reads the same jobs as before the fold, and the two reads
    together read at most the segment's blocks plus one. Red at HEAD
    (`Expected '360' to be less than or equal to '202'`), green after.
  - Test strength: M1 (no sort) KILLED by the test (376 > 202) and by the
    speed gate (`SPEED_BASE`=fixed tree, `SPEED_HEAD`=M1,
    `SPEED_BENCH='^BenchmarkRepGroupFullDetails$'`, 6 rounds: FAIL,
    +50.73% at 1,000 and +42.53% at 10,000, p=0.002); M2 (segJobs not
    cloning spec or state, aliasing the reused block buffer) and M3 (state
    not cloned) KILLED by the test's full-details equality. Logs
    `<scratchpad>/impl15/mut-*.log`, `<scratchpad>/impl15/speed-mutM1/`.
  - Files: `jobqueue/store_seal.go` (fix),
    `jobqueue/status_summary_decode_test.go` (test, benchmark, shared
    helper), `developers/speed.sh`, `DEVELOPERS.md`,
    `.docs/customdb/spec.md`.
  - Gates: `go vet` (netgo; netgo,race; netgo,reliability;
    netgo,reliability_repro; netgo,reliability_repro,reliability) clean;
    `make lint` 0 issues; `make test` 1341 passed, 26 skipped; `make race`
    1341 passed, 25 skipped (37 packages). `make speed` (`SPEED_BASE` =
    `git archive` of `d1a4b6d7` with the DEVELOPERS.md harness copy,
    settle stub and the bbolt `BenchmarkRepGroupFullDetails`, 12 rounds):
    PASS. `BenchmarkRepGroupFullDetails` base against head: 1,000 13.47ms
    against 13.14ms (~, p=0.347), 10,000 140.7ms against 140.6ms (~,
    p=0.291), allocs -79% and -81%. Results
    `<scratchpad>/impl15/speed/run-1796213508/`, logs in
    `<scratchpad>/impl15/`.
  - Round 1 review FAILed: (1) `histFooterBuilder.complete` returned before
    `noteGroupEnd` when the key already had a higher-seq record, so with
    the sort a key completed under `zzb`, re-added under `aaa` and
    completed again in one fold lost `zzb`'s end time (`repGroupHasHistory`
    false, so REST 409 became 404, and `getLastCompletionTimeByRepGroup`
    dropped the group); (2) the gain depends on fold size; (3) tests
    covered only one fold; (4) the spec and this item overstated the
    effect.
  - Round 2 fix: `complete` notes the rep group end time before the
    early return, so the footer notes the same whatever the order of a
    fold's records (a record history already held never reaches the
    segment: `appendCompletions` skips it). `TestHistSegmentGroupSections`
    pinned the old skip for a segment holding a key's second completion
    before its first; that order now arises only from the sort, where log
    order (and bbolt) gave both end times, so it now expects both. New
    tests: `TestLogStoreHistoryFolded` "a job completed under one rep
    group, then added again under one sorting before it..." (both rep
    groups' history and last completion times before the fold, after it,
    sealed and reopened; red with the early return restored: `Expected:
    true Actual: false` for `repGroupHasHistory("zzb")` after the fold),
    and `TestRepGroupFullDetailsFromSegments` "one of each folded at a
    time" (12 folds of two 20KB jobs: 12 blocks, each rep group reads all
    12). Spec D3 paragraph corrected and acceptance tests 10 and 11 added;
    "Folder and history" notes the footer's order independence.
  - Test strength (round 2, targeted tests in a scratch copy): M1 no sort
    KILLED, M2 no clone KILLED, M3 state not cloned KILLED, M4 early return
    restored before `noteGroupEnd` KILLED (`TestLogStoreHistoryFolded` and
    `TestHistSegmentGroupSections`), M5 `SortStableFunc` to `SortFunc`
    SURVIVED, equivalent: after the fix every footer change a completion
    makes is a max or set insertion (key index by highest seq, end time
    max, rev deps max seq, samples set), and the order within a rep group
    only moves records between that group's own blocks.
  - Round 2 matched comparison (B). `TestZZMatched`, a throwaway probe
    added to a `git archive` export of `d1a4b6d7` (bbolt) and to a copy of
    this tree: 5,000 jobs in 10 or 50 rep groups, Cmds of 1,400 or 20,480
    bytes, added, then archived in one seeded random interleaving (same
    jobs, same order in both), the log store folding every k completions
    and sealing at the end; then 15 reads of rg0's full details (500 or
    100 jobs), median. Cmds are path-like text from a 300-word vocabulary
    (random letters, a less compressible variant, gave 1.3 to 4.6 times at
    k=5 and k=30 rather than 3.2 to 7.8: zstd decodes them faster).
    "nosort" is this tree without the sort (round 1's HEAD). Medians in ms,
    blocks read, allocations per query:

    | Cmd, groups | bbolt | k=5 | k=30 | k=130 | k=130 nosort |
    | --- | --- | --- | --- | --- | --- |
    | 1.4KB, 10 | 2.73, 10398 allocs | 9.42 (3.4x), 409 blocks, 3311 | 8.84 (3.2x), 160, 2570 | 2.88 (1.05x), 39, 2207 | 8.21, 139 |
    | 1.4KB, 50 | 0.71, 2102 | 2.25 (3.2x), 94, 747 | 3.15 (4.4x), 69, 678 | 2.00 (2.8x), 35, 576 | 3.39, 66 |
    | 20KB, 10 | 7.50, 10528 | 58.9 (7.8x), 402, 3304 | 33.0 (4.4x), 221, 2760 | 27.2 (3.6x), 178, 2632 | 62.1, 440 |
    | 20KB, 50 | 1.73, 2132 | 13.4 (7.8x), 95, 752 | 9.89 (5.7x), 75, 697 | 6.78 (3.9x), 45, 604 | 13.5, 98 |

    At k=5 the sort changes nothing, at k=30 nothing for 1.4KB records and
    1.3 to 2 times fewer blocks for 20KB, and at k=130 1.9 to 3.6 times
    fewer blocks.
    The final store is materially slower than `d1a4b6d7` at every
    realistic shape, 3 to 8 times at k=5 and k=30. Profiled (1.4KB random
    letters at k=5, 20KB vocabulary at k=30): zstd decompression 60% and
    76% of the query's CPU, pread syscalls 11% and 5%. Even with no other
    rep group's records in its blocks (one fold of all 5,000, the best
    grouping can do) 20KB records took 28.0ms
    against bbolt's 7.3ms: zstd decodes this text at about 350MB/s, while
    bbolt's mmap reads need no decompression. `BenchmarkRepGroupFullDetails`
    pads Cmds with `x`, which zstd decodes almost for free, so it hides
    this; it is level with `d1a4b6d7` only for that padding. Logs
    `<scratchpad>/impl15b/matrix-words.txt` (table),
    `<scratchpad>/impl15b/matrix-r1.txt` (random letters),
    `<scratchpad>/impl15b/matrix-opts.txt` (head rows repeated within 5%).
  - Options (C), measured by prototype in scratch copies on the same
    probe (vocabulary Cmds; ms, cold unless noted; disk is the history
    segments, or the bbolt file, for 5,000 jobs):

    | Cmd, groups | bbolt | now k=5 / k=30 | (i) grouped ceiling | (v) S2 k=5 / k=30 | (i)+(v) | (iv) cache, warm k=5 / k=30 |
    | --- | --- | --- | --- | --- | --- | --- |
    | 1.4KB, 10 | 2.89 | 9.85 / 7.78 | 2.02 | 4.24 / 4.21 | 1.41 | 1.16 / 1.08 |
    | 1.4KB, 50 | 0.61 | 2.24 / 3.13 | 0.45 | 0.98 / 1.64 | 0.39 | 0.25 / 0.27 |
    | 20KB, 10 | 7.30 | 57.7 / 33.1 | 28.0 | 27.2 / 16.5 | 13.4 | 3.32 / 3.03 |
    | 20KB, 50 | 1.72 | 12.9 / 10.3 | 5.06 | 5.98 / 4.76 | 2.55 | 0.52 / 0.52 |
    | disk MB, 1.4KB / 20KB | 34.8 / 131 | 2.1-4.4 / 33.5-36.1 | 1.9 / 33.5 | 2.4-5.3 / 45.5-49.0 | 2.2 / 45.6 | as now |

    - (i) Regroup the open segment by rep group at seal (rewrite
      `.hist.tmp` before footer, sync and rename). Ceiling measured as one
      fold of everything. Reaches bbolt for 1.4KB but stays 3 to 4 times
      slower for 20KB (decompression of the group's own bytes), and helps
      only sealed segments: the open segment, up to an hour of the most
      queried, newest history, stays as folded. Cost: reading,
      decompressing and recompressing up to 256MiB per seal (seconds of
      folder time, or a background pass), about twice the history write
      volume, an index of every record's rep group. Crash safety: the
      rewritten file must be a new segment swapped in as compaction's
      merge does (readers hold refs into the old layout), with new
      recovery cases. Spec: "Folder and history" (seal), D2, E6, the crash
      table. Not recommended.
    - (ii) Smaller blocks. At k=5 a fold is already one or two blocks of
      5 records, so no gain there; at k=30 for 1.4KB a 16KiB block would
      cut decompression per job about 3 times; for 20KB a block smaller
      than a record is (iii). Cost: worse compression and more block
      offsets and facets frames in footers. Spec: D2's block size. Not
      measured; bounded by the (i) column as (iii) is.
    - (iii) A zstd frame per record (or partial decode up to the last
      wanted record). Decompresses only the group's own bytes, in the
      open segment too, so about the (i) column everywhere, but no better:
      20KB stays 3 to 4 times behind. Cost: much worse compression for
      1.5KB records without a shared dictionary, per-record offsets in the
      footer. Spec: D2 record addressing and footer; a format change.
    - (iv) A bounded LRU of decompressed blocks (prototype: 64MiB, keyed by
      directory, segment and block; blocks are immutable once committed).
      Warm queries 7 to 25 times faster than now and faster than bbolt at
      every shape; the first query of a group is unchanged. Cost: up to
      the cap in memory, a lock per block read. No format or crash-safety
      change. Spec: D3, and the memory budget.
    - (v) S2 instead of zstd for history segment blocks. The codec byte is
      per block and readers already decode both, so existing segments read
      as before. Cold queries 1.9 to 2.3 times faster at every shape,
      including the open segment; compression is cheaper. Cost: segments
      13 to 22% larger for 1.4KB and 36% for 20KB, still at most a third
      of the bbolt file's size. Still behind bbolt cold: 1.4 to 2.7 times
      for 1.4KB, 2.3 to 3.7 times for 20KB. Spec: D2's block codec and size
      figures (checkpoints may keep zstd).
  - Recommendation: (v) and (iv) together: S2 history blocks halve every
    cold query with no format break, and a bounded decompressed-block
    cache makes the repeated queries of the status web page faster than
    bbolt's; keep the sort (cheap, 0.8ms per 4,096 completions, and cuts
    the blocks read at larger fold sizes). Also make
    `BenchmarkRepGroupFullDetails` use varied Cmd text and fold a few
    completions at a time, so the speed gate sees this regression. Both are
    spec-level changes for the owner to rule on; neither is implemented.
  - Round 2 files: `jobqueue/store_segment.go` (`complete`),
    `jobqueue/store_seal.go` (comment), `jobqueue/store_history_fold_test.go`,
    `jobqueue/store_segment_test.go`, `jobqueue/status_summary_decode_test.go`,
    `.docs/customdb/spec.md`.
  - Round 2 gates: `go vet` (netgo; netgo,race; netgo,reliability;
    netgo,reliability_repro; netgo,reliability_repro,reliability) clean;
    `make lint` 0 issues; `make test` 1341 passed, 26 skipped (the first
    run failed `TestHistSegmentGroupSections`, the old skip it pinned,
    updated as above); `make race` 1341 passed, 25 skipped (37 packages).
    Logs, probes and prototypes in `<scratchpad>/impl15b/`.
  - Round 3 (zstd and the segment format kept). (1) Decoder and encoder
    settings: on the test host (8-CPU Skylake VM), klauspost zstd decodes
    64KiB blocks of the vocabulary text at 430 to 520MB/s whatever the
    decoder's concurrency, low-memory mode or checksum setting, and from
    `SpeedFastest`, `SpeedDefault` or `SpeedBetterCompression` blocks
    alike; the frames' CRC checks run at 8 to 10GB/s, about 5% of a
    block's time. The one setting that matters is the encoder's
    `WithNoEntropyCompression` (still zstd, read by the same decoder): 1.45
    times faster to decode, but segments 9 to 25% larger. Not adopted:
    with (2) it took cold reads 10 to 40% lower, still behind bbolt at k=5,
    for 25% more history and backup bytes; it is the owner's call (probe
    `<scratchpad>/impl15c/zbench/`, matrix `<scratchpad>/impl15c/matrix-m1.txt`,
    tree `noent`).
  - (2) Reading ahead: `histIndex.eachRecordOf` reads and decompresses up
    to `histReadAhead` (32) of a segment's blocks at once, each in a
    goroutine, ahead of the one whose records it is giving, and gives them
    in segment order as before (`eachInOrder`, a bounded in-order
    pipeline; on the first error of a load or of fn it stops, returns it,
    and returns only once no load is running). 8, the CPUs, was 1.7 times
    slower than 32 at the worst shape (21.5ms against 11.6ms; 16: 12.6ms):
    as blocks are given in order, a slow block holds up those after it.
    `wal.ReadRecords` (new) returns a frame's records as plain frames in
    storage of its own, and `wal.EachRecord` iterates them;
    `ReadFrameInto` is unchanged for the log's own reads.
  - (3) Cache: `histBlockCache`, a 64MiB LRU (`histBlockCacheBytes`) of
    decompressed blocks by segment number and block offset, shared by
    every index of the store as the footer cache is; the footer cache and
    it are now one generic `histLRU`. A read whose blocks are all cached
    reads one at a time (no goroutines). It is never invalidated: a
    running store never writes other bytes at a number and offset a query
    can read (a block a commit wrote keeps its offset when the segment
    seals; a failed commit's blocks are cut off before any index holds
    them; a merge reuses its run's last number but runs only with the
    store closed, and each open store makes its caches anew). Memory: up
    to 64MiB held (the probe's 500-job reads held 0.8 to 25MB), plus,
    for a read from disk, the decompressed blocks it allocates for the
    cache (38.8MB allocated a 20KB k=5 read against 12.0MB before) and
    up to 32 blocks in flight (2MiB at 64KiB).
  - Matched comparison (C), the round 2 probe with the cache emptied before
    each timed read (cold) or primed (warm), one run of 15 reads each,
    median ms; bbolt is `d1a4b6d7`, before is round 2's tree:

    | Cmd, groups | bbolt | before k=5 / 30 / 130 | after cold k=5 / 30 / 130 | after warm k=5 / 30 / 130 |
    | --- | --- | --- | --- | --- |
    | 1.4KB, 10 | 3.02 | 9.44 / 7.59 / 3.14 | 6.06 / 3.61 / 2.34 | 1.25 / 1.58 / 1.13 |
    | 1.4KB, 50 | 0.78 | 2.38 / 3.19 / 2.08 | 1.30 / 1.99 / 0.73 | 0.37 / 0.35 / 0.31 |
    | 20KB, 10 | 8.12 | 61.8 / 33.3 / 28.0 | 11.6 / 9.57 / 6.91 | 3.21 / 3.04 / 2.93 |
    | 20KB, 50 | 1.76 | 12.7 / 9.99 / 6.56 | 2.99 / 3.81 / 1.89 | 0.52 / 0.50 / 0.47 |

    Cold is 0.77 to 2.55 times bbolt (k=5: 1.43 to 2.0; k=130: 0.77 to
    1.07); warm is 2 to 3.7 times faster than bbolt everywhere. Cold
    figures vary by up to 40% between runs on this shared host (an earlier
    run, `matrix-m1.txt`: 20KB, 50 at k=30 2.59ms, 1.4KB, 10 at k=5
    5.06ms). Logs `<scratchpad>/impl15c/matrix-final.txt`; probe trees
    `<scratchpad>/impl15c/{before,after}/`, script `matrix.sh`.
  - What remains, and why: a cold read still decompresses every block
    holding one of its records, and at ordinary fold sizes those blocks
    are mostly other rep groups' records (at k=5 of 10 rep groups, 25MB
    decompressed for 10MB of its own 20KB records). Reading ahead spreads
    that over the CPUs, but its CPU cost is 3 to 8 times bbolt's, which
    reads from its mmap without decompressing; the gap is widest where
    blocks are smallest (k=5 of 1.4KB records: 409 blocks of 7KB). Closing
    it needs fewer bytes decompressed per record wanted (S2, option v; a
    frame per record or partial decode, option iii; regrouping at seal,
    option i), each a format or codec change for the owner.
  - Speed gate: `BenchmarkRepGroupFullDetails` now reads history built as
    a manager builds it (`seedVariedHistory`: 1,000 jobs of 10 rep groups
    completing in a seeded random interleaving, folded 5 at a time, Cmds
    of the 300-word path-like vocabulary), at Cmds of 1,400 and 20,480
    bytes, each `cold` (cache emptied before each read, timer stopped) and
    `warm`. `BenchmarkRepGroupStatusDetails` is back to its own helper as
    at HEAD. The `d1a4b6d7` base gets the same benchmark on bbolt from
    `<scratchpad>/impl15c/mkbase.py` (copies `seedVariedHistory` and
    `variedCmdText` verbatim from this tree; no folding, cold and warm the
    same read) in a prepared base (`<scratchpad>/impl15c/speedbase/`, with
    the DEVELOPERS.md harness copies and settle stub).
  - Tests: `TestEachInOrder` (in order; at most ahead loading, and at most
    ahead loaded and unused; ahead 1 loads one at a time; a load's or a
    use's error is returned with ahead 1 and 8, none after it used, at
    most ahead more loaded, none still loading; none of none),
    `TestHistoryBlockReads` (spec D3 tests 12 and 13) and `TestReadRecords`
    (wal: storage of its own, plain frames framed, damage and decompressed
    damage `ErrBadRef`, `EachRecord` stops at fn's error).
  - Test strength (targeted tests in a scratch copy,
    `<scratchpad>/impl15c/muts.py`, `mutrun.py`, `mutants.out`): KILLED
    A1 no `wg.Wait`, A2 slots twice ahead, A3 use's error ignored, A4
    dispatcher ignores stop (hangs), A5 always serial, A6 load's error
    ignored, B1 cache key without offset, B2 without segment, B3 errors
    cached, B4 no eviction, B5 no block count, B6 one cache for every store
    (the compaction test), B8 no errStoreCorrupt wrap, B9 no LRU touch
    (`TestHistFooterCache`), W1 `ReadRecords` aliasing its buffers (killed
    once `TestReadRecords` read the large block first), W2 a plain frame
    unframed, W3 damaged decompressed frames accepted, W4 `EachRecord`
    ignoring fn's error, W5 index not advanced. SURVIVED B7 (`allCached`
    always true, so never reading ahead): equivalent in behaviour, a
    performance mutant; the probe's ahead 1 against 32 (54ms against
    11.6ms cold at the worst shape) and the gate's cold rows show it.
  - Round 3 files: `jobqueue/store_history.go`, `jobqueue/wal/scan.go`,
    `jobqueue/wal/scan_test.go`, `jobqueue/store_history_blocks_test.go`
    (new), `jobqueue/status_summary_decode_test.go`,
    `.docs/customdb/spec.md` (D2 memory, D3 paragraph, tests 12 and 13).
  - Round 3 gates: `go vet` (netgo; netgo,race; netgo,reliability;
    netgo,reliability_repro; netgo,reliability_repro,reliability) clean;
    `make lint` 0 issues; `make test` 1344 passed, 26 skipped; `make race`
    1344 passed, 25 skipped (37 packages). `make speed` (`SPEED_BASE` =
    `<scratchpad>/impl15c/speedbase`, 12 rounds): FAIL, on the new
    benchmark's cold rows alone, which the gate now sees as intended:
    `RepGroupFullDetails/1400/cold` 725.8µs against 1189.9µs (+63.94%),
    `20480/cold` 1.615ms against 3.012ms (+86.47%), and their B/op
    (+162% and +223%, the decompressed blocks allocated for the cache);
    warm 706.0µs against 268.4µs (-61.99%) and 1616.5µs against 666.0µs
    (-58.80%); allocs/op -39% cold and -77% warm; every other benchmark
    and both scenarios pass. Results
    `<scratchpad>/impl15c/speed/run-1796226623/`. The cold rows stay red
    until a format or codec change cuts the bytes decompressed per record
    (above): the owner's call.
  - Round 4 (owner ruling 2026-12-02: history segment blocks switch from
    zstd to S2; keep the block cache and reading ahead; existing zstd
    segments must stay readable). Red re-run first (`SPEED_BASE` =
    `<scratchpad>/impl15c/speedbase`, `^BenchmarkRepGroupFullDetails$`,
    6 rounds): FAIL, cold 747.5µs against 1230.4µs (+64.60%) and 1.647ms
    against 3.399ms (+106.41%), cold B/op +162% and +223%
    (`<scratchpad>/impl15d/red-speed.log`).
  - Format: every block already carries a codec byte (Log format: 1 = s2,
    2 = zstd) and `wal.decompress` already dispatches on it, so no marker
    was needed and zstd segments written before the change, with no other
    marker, read as before. `checkpointWriter` gained a `codec` field:
    checkpoints and the conversion's checkpoint set `wal.CodecZstd`
    explicitly, and `newHistSegmentCW` sets `histBlockCodec`
    (`wal.CodecS2`, a var so tests can write a zstd segment), so new
    segments, an open segment reopened after a restart (its later commits
    are S2 after its zstd ones) and compaction's merged segments are all
    S2. The footer version stays 4. Fold frames, rglookups frames, facets
    frames and footers are plain frames, never compressed, so nothing
    there to switch.
  - Encoder setting, by measurement. Block decode on the test host
    (64KiB and fold-sized blocks of the vocabulary text,
    `<scratchpad>/impl15d/s2bench/`): zstd `SpeedFastest` 379 to 530MB/s,
    s2 default 1065 to 1413MB/s, better 804 to 1069MB/s, best 910 to
    1015MB/s; blocks 54 to 76%, 47 to 71% and 45 to 69% of their input
    against zstd's 34 to 57%; encode 300 to 334MB/s default, 172 to
    195MB/s better, 9 to 14MB/s best. End to end, the round 2 probe with
    each (one run, `<scratchpad>/impl15d/matrix-levels.txt`, script
    `matrix.sh`) and 6 interleaved rounds of `BenchmarkRepGroupFullDetails`
    (`<scratchpad>/impl15d/ab-*.txt`): cold 1400 zstd 1.252ms, default
    1.017ms (-18.8%), better 1.049ms (-16.2%); cold 20480 3.304ms, 2.605ms
    (-21.2%), 2.522ms (-23.7%); warm unchanged. So better and best read no
    faster; better makes segments 3 to 10% smaller than default, best up
    to 12%, at 1.8 and 23 times the encode cost (folder, conversion,
    compaction). Default adopted (it is what `wal.CodecS2` already
    encodes, so no new API); better is a one-line change if the owner
    prefers 3 to 10% less history for that encode cost.
  - Matched comparison (D), the round 2 probe (5,000 jobs, Cmds of the
    path-like vocabulary, 15 reads, median ms, one run; bbolt is
    `d1a4b6d7`, zstd is round 3's code, S2 this round's):

    | Cmd, groups | bbolt | zstd cold k=5 / 30 / 130 | S2 cold k=5 / 30 / 130 | S2 warm k=5 / 30 / 130 |
    | --- | --- | --- | --- | --- |
    | 1.4KB, 10 | 3.15 | 6.01 / 4.69 / 2.77 | 4.51 / 3.54 / 2.12 | 1.56 / 1.37 / 1.35 |
    | 1.4KB, 50 | 0.62 | 1.56 / 2.31 / 1.82 | 0.92 / 1.59 / 0.86 | 0.34 / 0.34 / 0.36 |
    | 20KB, 10 | 8.97 | 15.9 / 7.50 / 10.3 | 12.9 / 8.83 / 6.84 | 3.58 / 3.18 / 3.12 |
    | 20KB, 50 | 2.48 | 4.48 / 3.67 / 2.62 | 3.86 / 3.28 / 2.93 | 0.73 / 0.72 / 0.74 |

    S2 cold is 0.67 to 2.56 times bbolt (k=5: 1.43 to 1.56); single runs
    vary by up to 40% on this shared host (20KB, 10 at k=30 read slower on
    S2 than zstd here, but the 6-round benchmark A/B above is -21%). Warm
    is as round 3, 2 to 4 times faster than bbolt.
  - Segment sizes (5,000 jobs, history files; bbolt's file 34.8MB and
    131MB): 1.4KB 4.36 / 2.12 / 2.04MB zstd against 5.33 / 2.39 / 2.30MB S2
    (+22%, +13%, +13%); 20KB 36.1 / 33.6 / 33.7MB against 49.0 / 45.7 /
    45.8MB (+36%); still at most a third of bbolt's file.
  - Why cold stays behind bbolt: profiled (`BenchmarkRepGroupFullDetails/
    1400/cold`, S2), s2 decode is 13% of CPU, pread 12% (two per block,
    header then payload), allocating and zeroing the decompressed blocks
    kept for the cache, GC and goroutine wakeups most of the rest. At
    1400 bytes reading ahead no longer helps (ahead 1: 1.01 to 1.08ms,
    ahead 32: 0.93 to 1.00ms): about 80 blocks of 7KB a query, mostly other
    rep groups' records, at about 10µs each serially. What would close the
    rest: fewer bytes read per record wanted (a frame per record, or
    regrouping at seal, options iii and i), or one pread per block (header
    and payload together, about 1.5µs a block). Not attempted, per the
    owner's 2026-12-03 guidance (a few ms is below perception; report and
    the row's gate will be redefined).
  - Tests: `TestHistoryMixedCodecs` (`jobqueue/store_history_blocks_test.go`,
    spec D2 test 6): 6 batches of 40 jobs of 2KB Cmds in 2 rep groups
    each, the first 3 written with `histBlockCodec` zstd (one segment
    sealed, one open segment left by a close), the rest, reopened, as S2
    into that open segment (sealed) and a new open one. Asserts the
    blocks' codecs from the files (zstd; zstd then S2; S2), then that every
    rep group reads the jobs read from the overlay before folding, and
    `retrieveCompleteJobsByKeys` the same jobs, from disk and from the
    cache, after a reopen, and after `CompactDBFileStats` into one
    segment whose blocks are all S2. Damage: for the last block of the
    zstd segment and of the mixed one, compressed bytes damaged under a
    recomputed frame CRC, so that they do not decompress (length bytes)
    or decompress to records failing their CRCs (the last byte whose flip
    still decompresses, found by decoding); each read twice fails as
    `errStoreCorrupt` for its rep groups, the rest read as before, and the
    block is not cached. (`retrieveCompleteJobsByKeys` skips an entry that
    cannot be decoded, as documented and as bbolt did, so the damage cases
    read by rep group.)
  - Test strength (targeted tests in a scratch copy,
    `<scratchpad>/impl15d/muts.py`, `mutrun.py`, `mutants.out`, logs
    `mut-*.log`): KILLED C1 history writer always zstd, C2 a reopened open
    segment's writer zstd, C3 `flush` ignoring `w.codec` (always S2), C4
    the same always zstd, C5 zstd blocks decoded as s2, C6 s2 blocks
    decoded as zstd, C8 inner frame CRCs unchecked, C9 s2's decoded-length
    cap removed. SURVIVED C7 (`decodeBlock` ignoring the decompression
    error), wrongly called equivalent here: the libraries return no output
    on an error, but `wal.decompress` returned `dst` unchanged on its own
    errors (unknown codec, bad s2 length header, size cap), and `dst` is
    the reused plain buffer, so a damaged block read after a good one gave
    the good block's records. Round 6 fixes and tests this. Checkpoints
    written as S2 (their two
    construction sites) would survive too: readers decode either codec, so
    only size and speed differ; not run.
  - Speed gate: `make speed` (`SPEED_BASE` =
    `<scratchpad>/impl15c/speedbase`, 12 rounds): FAIL, on the cold rows
    alone as in round 3: `RepGroupFullDetails/1400/cold` 727.6µs against
    1069.8µs (+47.02%, round 3 +63.94%), `20480/cold` 1.661ms against
    2.325ms (+40.01%, round 3 +86.47%), and their B/op +162.03% and
    +223.45% (the decompressed blocks kept for the cache, unchanged from
    round 3); warm 713.1µs against 335.3µs (-52.98%) and 1664.5µs against
    745.5µs (-55.21%); allocs/op -39% cold and -77 to -78% warm; every
    other benchmark and both scenarios pass. Against round 3 the cold rows
    are 10% and 23% faster (6-round A/B above: -19% and -21%). In absolute
    terms a cold read of 100 jobs is 0.34ms (1.4KB) and 0.66ms (20KB)
    slower than bbolt. Results `<scratchpad>/impl15d/speed/run-1796288236/`,
    log `<scratchpad>/impl15d/makespeed.log`. For the owner: redefine these
    two rows (sec/op and B/op) as an absolute threshold, as relayed.
  - Round 4 files: `jobqueue/store_segment.go` (`histBlockCodec`, comments),
    `jobqueue/store_checkpoint.go` (`checkpointWriter.codec`),
    `jobqueue/store_convert.go`, `jobqueue/store_history_blocks_test.go`,
    `.docs/customdb/spec.md` (overview, D2 layout, amendment and test 6,
    D3 paragraph, key decisions), `DEVELOPERS.md` (store summary).
  - Round 4 gates: `go vet` (netgo; netgo,race; netgo,reliability;
    netgo,reliability_repro; netgo,reliability_repro,reliability) clean;
    `make lint` 0 issues; `make test` 1345 passed, 26 skipped; `make race`
    1345 passed, 25 skipped (37 packages). `make speed` FAIL on the two
    cold rows alone, as above. Logs in `<scratchpad>/impl15d/`.
  - Round 5 (owner's rule 2026-12-03: speed only needs to be fast enough; a
    CLI response under about 100ms is not noticeable, job-execution paths
    must not stall or error at scale, and internal rounds must not regress
    on their own past speeds). The speed judge's cold rows of
    `BenchmarkRepGroupFullDetails` get their own limit
    (`developers/speedjudge/limits.go`); every other row and figure keeps
    the 10% rule. `sec/op` passes if it passes the 10% rule, or if it is at
    most 1.75 times base's (round 4: 1.40 to 1.47, so a further 19 to 25%
    passes) with a median of at most 5ms per query. `B/op` passes if it
    passes the 10% rule, or if it is at most 3.5 times base's (round 4:
    2.62 and 3.23; the 64MiB cache bounds only what is kept, not what a
    read allocates). The judge prints an `ACCEPTED` line for each such row,
    with its ratio and median, and `speed.sh` lists them in the verdict.
    The reasoning is in `DEVELOPERS.md` ("Rows with their own limit") and
    in `limits.go`'s comment.
  - Evidence: round 4's recorded run (`testdata/item15-r4`, its benchstat
    CSVs and the old verdict's 4 REGRESSION lines) now judges to no
    REGRESSION and 4 ACCEPTED lines. These cases from `testdata/coldreads.py`
    (round 4's raw rounds changed by fixed factors, re-run through the
    pinned benchstat) fail as they should:
    - cold 30% slower than round 4: +91.13% and +82.02%, past 1.75 times;
    - cold twice as slow: +194.05% and +180.02%;
    - warm 15% slower than base: +15.00% on both sizes, under the 10% rule;
    - cold B/op 40% higher: +266.84% and +352.83%, past 3.5 times;
    - 20KB cold at round 4's ratio with a 5.8ms median: fails on the 5ms
      bound.

    Boundary tests: 1.75 times and exactly 5ms pass and just past either
    fails; 3.5 times B/op passes and 3.51 times fails; a change within 10%,
    or one that is not significant, is neither accepted nor failed.
    `allocs/op` of the cold rows, the warm rows, `RepGroupStatusDetails`, a
    `cold`-like name and the same name in another package all keep the 10%
    rule. The tests are `TestColdFullDetailsLimitOnRound4`,
    `TestColdFullDetailsLimitFailsRealSlowdowns` and
    `TestColdFullDetailsLimitBoundaries` (`limits_test.go`). Commands and
    output: `<scratchpad>/impl15e/judge-evidence.txt` (the built judge on
    `run-1796288236` and on each derived case).
  - Test strength (`limits.go` mutants, judge tests):
    - KILLED: L1 no 5ms bound, L2 no ratio bound, L3 time ratio 2.0, L4 6ms
      bound, L5 B/op ratio 4.0, L6 any `RepGroupFullDetails/` row, L7 any
      package, L8 any unit, L9 `<` for `<=`.
    - Logs: `<scratchpad>/impl15e/mut-*.log`.
  - Gate run with the new rule (farmgate validation, below): `make speed`
    (`SPEED_BASE` = the round 3/4 prepared `d1a4b6d7` base, 12 rounds,
    farm22-wrstat01) PASS. The judge accepted 4 rows; every other row passed
    the 10% rule:
    - `1400/cold`: 1.010ms against 0.709ms, 1.42 times;
    - `20480/cold`: 2.243ms against 1.555ms, 1.44 times;
    - cold B/op: 2.67 and 3.23 times;
    - warm rows: -57.00% and -54.89%.

    Results:
    `/nfs/hgi/wr/sb10-bigdb/customdb/farmgate/runs/validate1/speed-results/`.
  - Round 5 files: `developers/speedjudge/limits.go` (new), `judge.go`
    (`rawRegressions` returns the ACCEPTED lines, `unitSecPerOp`),
    `limits_test.go` (new), `testdata/coldreads.py` and `testdata/item15-*`
    (new), `developers/speed.sh` (verdict lists ACCEPTED rows),
    `DEVELOPERS.md` (Performance gate).
  - Round 5 gates, all run by the new farm-node runner
    (`/nfs/hgi/wr/sb10-bigdb/customdb/farmgate/farmgate.sh`, personal
    tooling, not in the PR), in one parallel run of 1,909s
    (`.../farmgate/runs/validate1/`):

    | Gate | Host | Result | Wall time (round 4, local) |
    | --- | --- | --- | --- |
    | `make test` | farm22-wrstat01 (hgi01's load was too high) | 1348 passed, 26 skipped | 372s, suite 6m7s (6m15s) |
    | `make race` | farm22-ibackup01 | 1348 passed, 25 skipped | 519s, suite 8m33s (9m51s) |
    | `make speed` | farm22-wrstat01 | PASS (above) | 1,909s (about 32m24s) |
    | `make lint` | farm22-ibackup01 | 0 issues | 115s (about 2m24s) |
    | `go vet` (5 tag sets) | farm22-ibackup01 | clean | 48s (about 40s) |

    The 3 more tests than round 4 are the judge's new ones. No test passed
    locally and failed on a node.
  - Round 6 (reviewer FAIL on round 5):
    - C7 was not equivalent. `wal.decompress` returned `dst` unchanged on
      its own errors (unknown codec, bad s2 length header, the size cap).
      `ReadFrameInto` and `Scan` pass their reused plain buffer as `dst`,
      so a damaged block under a matching CRC, read after a good block,
      gave the good block's records again with no error once the
      reader's `err == nil` check was gone. `decompress` (split into
      `decompressS2` and `decompressZstd` for gocognit) now returns no
      bytes on every error, in `dst`'s storage, including s2 and zstd
      decode errors; `decodeBlock` keeps its error check.
    - Tests: `TestDamagedBlockAfterGoodBlock` (`jobqueue/wal/scan_test.go`):
      a good s2 block, then a block that fails to decompress under a
      matching CRC (unknown codec, bad s2 length header, s2 length over
      the frame limit, bad s2 body, bytes that are not zstd). Reading the
      damaged block into the FrameBuffers the good one was read into is
      `ErrBadRef` with no records, and a scan gives the good block's
      records once and ends before the damaged one.
      `TestDecompressError` (`codec_test.go`): `decompress` into storage
      holding an earlier block's bytes returns an error and no bytes for
      the same 5 cases.
    - Test strength (wal package tests in a scratch copy,
      `<scratchpad>/impl15f/muts.py`, `mutants.out`, logs `mut-*.log`):
      KILLED C7 on round 5's `decompress` (both new tests; the scan and
      `ReadFrameInto` cases of the 3 errors that returned `dst`, records
      `first block first block`), round 5's `decompress` itself, and
      `decompress` returning stale `dst` on each error path in turn (D1
      length header, D2 size cap, D3 unknown codec, D4 s2 body, D5 zstd)
      and on all at once (D6). C7 against the new `decompress` survives:
      with no bytes returned on an error, `len(plain) > 0` already fails.
      The two guards are redundant only while both are pinned for every
      codec, and round 6 left zstd's unpinned: D5', the zstd error
      returning the decoder's partial output, survived (round 7). C7 with
      round 5's stale-`dst` `decompress` is the killed case above.
    - Docs: the 64MiB block cache does not bound cold B/op, which is what
      one read allocates and grows with the blocks it decompresses; the
      3.5 times limit bounds it (`DEVELOPERS.md`, `limits.go`, round 5's
      note above). The 1.75 times limit lets a further 19% (1.4KB row) or
      25% (20KB row) over round 4 pass, not none. Spec D2 now names what a
      running query holds outside the caches (up to `histReadAhead`, 32,
      decompressed blocks, more if one record exceeds a block) and names
      the footer-section LRU before the "second" one. Lines over 80
      columns this work added are wrapped (`store_segment.go` file
      comment, spec "Folder and history" and D2, `DEVELOPERS.md` section
      6). `testdata/item15-r4/benchstat-tol.csv` is deleted: it was
      byte-identical to `benchstat.csv`, and the judge's tests give an
      empty tolerant CSV when a case has none (these benchmarks report no
      reserve counts); `coldreads.py`'s docstring says so.
    - Round 6 files: `jobqueue/wal/codec.go`, `codec_test.go`,
      `scan_test.go`, `jobqueue/store_segment.go` (comment),
      `.docs/customdb/spec.md`, `DEVELOPERS.md`,
      `developers/speedjudge/limits.go` (comment),
      `testdata/coldreads.py` (docstring), `testdata/item15-r4/`
      (`benchstat-tol.csv` removed), this checklist.
    - Round 6 gates, by farmgate in one parallel run of 593s
      (`.../farmgate/runs/r15f/summary.txt`; full logs in
      `<scratchpad>/impl15f/`): `make test` (farm22-hgi01) 1350 passed,
      26 skipped; `make race` (farm22-ibackup01) 1350 passed, 25 skipped;
      `make lint` 0 issues; `go vet` (5 tag sets) clean. The 2 more tests
      than round 5 are the new wal ones. `make speed` not run: the read
      path's success case is unchanged.
  - Round 7 (reviewer FAIL on round 6, two test gaps):
    - Zstd partial output was unpinned. klauspost's `DecodeAll` returns
      the blocks it decoded before an error, so D5' (`decompressZstd`
      returning `plain, err` rather than `plain[:0], err`) passed the wal
      suite, and C7 with D5' let `ReadFrameInto` give a cut-short block's
      leading records with no error. New cases: `TestDecompressError`
      decompresses 256KiB of pseudo-random letters, zstd-encoded less its
      last 100 bytes (`truncatedZstd`, `randomLetters` in `codec_test.go`);
      `TestDamagedBlockAfterGoodBlock` adds "zstd cut short after blocks it
      decodes", 256 records framed in exactly 1KiB each (`letterRecords`),
      so that the decoder's 128KiB of partial output is whole frames and
      passes `wholePlainFrames` (with 1KiB-payload records, 1,032 bytes
      framed, the partial last frame failed it, and the case did not kill
      C7 with D5'). Round 6's "redundant by design" is corrected above.
    - Nothing pinned S2 as the history default: `TestHistoryMixedCodecs`
      set `histBlockCodec = wal.CodecS2` for its S2 phase, so J9 (the
      default changed to `wal.CodecZstd`) survived. The test now restores
      the saved default (`histBlockCodec = old`) for that phase.
    - Test strength (targeted tests in a copy of the tree,
      `<scratchpad>/impl15g/muts.py`, `mutants.out`, logs `mut-*.log`):
      KILLED D5' (`TestDecompressError`), C7 with D5'
      (`TestDecompressError`; `TestDamagedBlockAfterGoodBlock`, both
      `ReadFrameInto`, nil error, and the scan, `first`, `block` and the
      cut block's records), J9 (`TestHistoryMixedCodecs`: `Expected
      []uint8{2, 1}, Actual []uint8{2}`). Unmutated: both pass.
    - Spec D2 said a running query holds up to 32 decompressed blocks
      outside the caches. It is 33: `useInOrder` frees a block's slot
      before `use` gives its records, so 32 can load or wait while it is
      in use. Corrected. Also wrapped: item 15's prose lines over 80
      columns (tables excepted), the stub line in `store_segment.go`'s file
      comment, and the spec D2 paragraph after the corrected sentence.
    - Cold B/op creep (957Ki round 4, 981Ki round 5, 1039Ki round 6) is
      not code. On farm22-wrstat01 (load 2 to 4, no soak), 4 interleaved
      rounds of `-count 10` of `BenchmarkRepGroupFullDetails/1400/cold`
      with `-benchmem`, round 6's tree against the same tree with round
      5's `codec.go` (`<scratchpad>/impl15f/codec.go.head`; `scan.go` and
      `EachRecord` are unchanged since round 5): 957.2Ki against 957.3Ki
      (p=0.644, n=40), 896.4µs against 891.5µs (p=0.770), allocs 1232
      both. The success path of `decompress` is unchanged (s2 and zstd
      decode into the same grown storage), and round 5 changed no
      `jobqueue` code at all, yet its recorded run moved: round 4's 12 head
      runs were all 979-981KB, round 5's (`validate1`) split into 3 near
      980KB and 9 near 1005KB, a run-to-run mode that moves the median.
      GOMAXPROCS 2 and 4 give 975 and 977KB, so read-ahead parallelism is
      not it. The 1039Ki figure was not reproduced. Logs
      `<scratchpad>/impl15g/ab-*.txt`, `ab-benchstat.txt`.
    - Round 7 files: `jobqueue/wal/codec_test.go`, `scan_test.go`,
      `jobqueue/store_history_blocks_test.go`, `jobqueue/store_segment.go`
      (comment), `.docs/customdb/spec.md` (D2), this checklist.
    - Round 7 gates, by farmgate in one parallel run of 587s
      (`.../farmgate/runs/r15g/summary.txt`; full logs in
      `<scratchpad>/impl15g/`): `make test` (farm22-hgi01) 1350 passed,
      26 skipped; `make race` (farm22-ibackup01) 1350 passed, 25 skipped;
      `make lint` 0 issues; `go vet` (5 tag sets) clean. `make speed` not
      run: no non-test code changed but a comment.
    - Round 7 review: PASS (fresh reviewer). D5', C7 with D5' and J9
      killed; further wal error-path and codec-choice mutants killed; C7
      alone equivalent; checkpoints as S2 acceptable per spec D2; farm
      gates test 1350/26, race 1350/25, lint 0 issues, vet clean. Ticked.
