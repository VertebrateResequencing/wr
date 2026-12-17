# Incidental findings during customdb delivery

Branch-owned list of findings that came up during implementation and review
and are not part of the current item. Each is resolved before the PR is
called ready, or explicitly deferred with the owner.

- [ ] (from 0a.1 review) The rerun guard's member check has no `*db`-level
  test: changing the `archiveJobTx` `addStored` closure to `live != nil`
  survives every test. Add a bbolt test that archives a guarded dependent
  after `setDependents` but before the add's write commits, and asserts it
  is not kept live. Pre-existing gap at d1a4b6d7; C4 tests 9-11 cover the
  log store in Phase 1.
- [x] (from 0a.1 review) spec.md's store code block declares
  `storeKindLog`/`storeKindBolt`, which Phase 0 omits as unused; add them
  in Phase 1 (1c.1/1e.4) when the log kind is first read. Done in 0b.1:
  `forEachStore` needs both kinds, so `store.go` now declares them.
- [ ] (from 0a.1 implementation) `cleanorder -min-diff` wants to move
  untouched declarations in `reliable4_status_limit_test.go` and
  `runner_lifecycle_test.go`; pre-existing ordering drift, left alone.
- [x] (from 0b.1) `db_test.go` and `db_runstate_test.go` stay whole in
  `boltOnlyTests`, so F5 would delete their behavioural tests with their
  bbolt ones. Move the behavioural tests onto `storeInspector` (or into
  `*_bolt_test.go` files) before Phase 2.
  Done in 0b.1: the bbolt tests are in `db_bolt_test.go` and
  `db_runstate_bolt_test.go`; the rest run through the store API in
  `store_jobs_test.go`, `backup_copy_writer_test.go`, `db_encode_test.go`
  and `db_runstate_test.go`.
- [x] (from 0b.1) Unlisted test files still call helpers defined in
  bolt-only files, so F5's deletions break their build until each helper
  has a store-neutral home: `boltWrites` (`db_bench_test.go`, used by
  `readd_queued_test.go`), `rewriteStoredLiveJob`
  (`store_bolt_inspect_test.go`, used by
  `running_dependent_rerun_test.go`), and `server.boltDB()` with
  `archivedDecodes` (status and history-scan tests). The A2 guard only
  greps for direct bbolt use, so it does not catch these.
  Done in 0b.1: generic helpers moved to unlisted files, bbolt ones stay
  with the tests that need them in listed files, `rewriteStoredLiveJob`
  and `openStoreFileInspector` go through the store, and A2 test 4
  (`TestBoltOnlyTests`) type-checks the package with every listed file
  emptied. `boltDB()` and `archivedDecodes` were never in listed files.
- [x] (from 0b.1) Unlisted tests reach the bbolt store through
  `server.boltDB()`, which panics once 1f.11 makes the log store the
  default, so they fail at 1f.11, not at F5. 0b.1 ported the plain store
  inspection ones (`crash_mid_add_guard_test.go`,
  `buried_dependent_restart_test.go`, `confirm_dead_after_stop_test.go`,
  `kick_order_test.go`, `running_dependent_rerun_test.go`,
  `shutdown_runner_wait_test.go`, `runner_lifecycle_test.go`, and the
  `recommendedReqGroup*`, `recMBRound` and `archiveJob` uses in
  `jobqueue_test.go`, `nohold_test.go`, `queues_avoid_scheduling_test.go`
  and `runner_scheduling_test.go`) and moved the bbolt-only ones to
  `release_std_bolt_test.go` and `resume_order_bolt_test.go`. Left, each
  needing something the log store brings in Phase 1:
  `configureFastTestBackups` and `s3accessor` (`jobqueue_test.go`: backup
  tuning and the S3 backup client); `archivedDecodes`
  (`reliable4_history_scan_test.go`, `reliable4_status_limit_test.go`,
  `reliable4_status_unbounded_test.go`, `status_seed_decode_test.go`: a
  decode counter); `reqStats` (`nohold_test.go` `loadsAfter`,
  `reqstat_cache_test.go`, `rac_learned_bench_test.go`: the learned
  requirement cache). Also failing at 1f.11: tests driven by `db.go` hooks
  the log store does not call (`jobChangeAheadHook`,
  `jobChangeAheadQueueingHook`, `jobExitSnapshotHook`,
  `dependentsReadHook`, `dependentsGuardHook`, `archiveGuardsSeenHook`,
  `reqStatLoadHook`; `grep` each in `jobqueue/*_test.go`), and listed tests
  that `serve()` a manager and call `boltDB()`, which must set
  `storeKind: storeKindBolt`. Owner: 1f.11 (moved from 1e.4), which ports
  each, pins it to bbolt, or deletes it where a log-store test covers it.
  Not done in 1e.4: which of them fail is seen only with the log store the
  default, and that switch is blocked (see the 1e.1 incidental on putting
  `storeKindLog` first); a first run with it made saw `boltDB()` panics in
  `jobqueue_test.go` (`configureFastTestBackups`) and
  `reliable4_add_tx_test.go`, before the suite stopped.
  Done in 1f.11: listed tests that serve a manager are pinned to bbolt
  with `withBoltStore` (`store_bolt_inspect_test.go`).
  `configureFastTestBackups` now shortens the log store's backup interval
  before `TestJobqueueProduction` starts its server, and the S3 test in
  `TestJobqueueWithMounts` reads and removes the log store's backup through
  `backupTargetAt` (run against S3: passes). `archivedDecodes` and
  `reqStats` are reached through `Server.archivedDecodeCount` and
  `reqStatStoreOf`, methods on both stores; the log store now counts its
  full history decodes (`historyRead.job`). `jobChangeAheadHook` moved
  from `db.prepareJobChange` to the new `Server.prepareJobChange`, so its
  tests run on the log store; the bbolt-only windows
  (`jobChangeAheadQueueingHook`, `jobExitSnapshotHook`, an overlapping
  prepared change) moved to `kick_order_bolt_test.go`, and the
  `archiveGuardsSeenHook` case (`TestCrashMidAddArchiveOpenAtStart`) to
  `crash_mid_add_guard_bolt_test.go`, both listed (spec "The store
  interface": a store may return nil from `prepareJobChange`; the log
  store's guard races are C4 tests 9 to 11). `dependentsReadHook`,
  `dependentsGuardHook` (from the shared `guardDependentsRead`) and
  `reqStatLoadHook` are called by both stores, so
  `TestCrashMidAddArchivedBeforeGuard` stays in
  `crash_mid_add_guard_test.go` and runs on every store. Tests that asserted a
  report updates learned values at once flush the store first, as the log
  store learns once it folds (spec D1).
- [x] (from 0b.1) Unlisted tests still open a bbolt `*db` directly
  (`initDB`, `depGroupSeenGets`, for example in `jobqueue_test.go`,
  `db_unreadable_test.go`, `db_encode_test.go`, `client_payload_test.go`
  and `status_summary_decode_test.go`), so they build only while `db.go`
  exists. A2 test 4 cannot see this, since `db.go` stays until F5. Owner:
  2e.1 (F5), which deletes `db.go` and must port each to the store API or
  `storeInspector`, or delete it where a log-store test covers it.
  Done in 2e.1: `jobqueue_test.go`, `client_payload_test.go`,
  `status_summary_decode_test.go`, `behaviours_env_test.go`,
  `modify_validation_test.go`, `queues_avoid_scheduling_test.go`,
  `depgranularity_*_test.go`, `reliable2_startup_test.go`,
  `reliable3_recovery_schedgroup_test.go`, `reliable4_dependency_tx_test.go`,
  `rac_*_test.go`, `store_flat_test.go` and the rest open a store through
  `openStore` or use the store API; `db_encode_test.go` is
  `essence_codec_test.go` (the converter's codec handle) and
  `db_bench_test.go`'s store-neutral benchmarks are `store_bench_test.go`.
  Deleted as bbolt-only: `db_unreadable_test.go` (the log store's
  unreadable cases are `store_open_test.go`'s), the whole of
  `TestReliable4StatusLimitFacets` (it pinned `archivedJobFacets`' field
  names against `Job`'s, as bbolt's partial decode matched them by name;
  the log store builds `archivedJobFacets` by explicit field copy, which the
  compiler checks, so it had nothing left to guard), `TestDBEncodeJob` (no
  log-store encode path) and `reliable4_backup_coordination_test.go`
  (bbolt locks). The
  tests whose oracle was a bbolt store now use committed bbolt fixtures and
  recordings (`jobqueue/testdata/README.md`), values recorded from bbolt, or a
  second log store taking another path.
- [x] (from 0b.1) The tests that open their crash window by holding the
  bbolt write lock are listed, so F5 deletes them: `start_durability_test.go`,
  `release_durability_test.go`, `release_durability_resend_bolt_test.go`,
  `release_std_bolt_test.go`, `reserve_ttr_test.go`,
  `reserve_durability_bolt_test.go`, `archive_stall_bolt_test.go`,
  `archive_before_start_bolt_test.go` and `warn_storm_bolt_test.go` (its
  reservation-warning half; the slow-request half needs no bbolt and is in
  the unlisted `warn_storm_test.go`); so are `resume_order_bolt_test.go`'s
  resumes racing the bbolt writer's final drain. On the log store, stalled
  reservations are C3's (1e.1, tests 2-4 and 6) and acknowledged starts and
  releases are A4's (0d.1, 1g.1). An acknowledged bury, a buried job's
  stderr seen once it is buried, a re-sent release or bury, a stalled
  archive, a late start and a resume during the writer's last drain have
  no log-store test yet. Owner: 1e.1 (C3), whose sync hook can hold the
  commit as these tests hold bbolt's lock.
  The same holds for four more listed tests that hold bbolt's writer:
  `TestReliable4AddCloseDrains` and `TestReliable4ArchiveCloseDrains`
  (adds and archives queued when `close()` is called are all answered
  and durable), `TestReliable4BestEffortCloseDrains` (best-effort changes
  queued when `close()` is called are durable with their latest state)
  and `TestReliable4ArchiveBeatsResurrectingChange` (a change or exit
  queued behind an archive's held commit does not bring the job back
  live). Their unheld forms run on every store
  (`TestStoreCloseDrainsWrites`, `TestStoreArchivedJobNotResurrected` in
  `store_jobs_test.go`), but there the race with `close()` decides how
  many writes are in flight; 1e.1 adds held-commit forms on the log store.
  Done in 1e.1: a held wal sync holds the log's commit, with a manager on
  the log store (`storeKind: storeKindLog`). Stalled reservations are C3's
  tests in `store_reserve_test.go`; `store_log_held_test.go` has an
  acknowledged release and bury recovered from a crash copy
  (`TestLogHeldReleaseAndBury`), re-sent ones not acknowledged while held
  (`TestLogHeldResentReport`), a buried job's stderr (`TestLogHeldBuriedStd`),
  a stalled archive (`TestLogHeldArchiveStall`, which fails without
  `ttrCallback`'s `archivePendingLocked` guard), a late start
  (`TestLogHeldLateStart`), adds, archives and best-effort changes in flight
  at close (`TestLogHeldCloseDrains`) and a change or exit queued behind a
  held archive (`TestLogHeldArchiveBeatsChange`). A resume during the
  writer's last drain cannot happen on the log store: its state record is
  appended under the queue's lock, which shutdown's `q.Destroy` takes before
  the store closes, so at the latest it is in flight at close, the case
  `TestLogHeldCloseDrains` drains.

- [x] (from 1e.1) Under C3, a reservation made while bbolt's write lock is
  held is abandoned, so `TestArchiveStallDoesNotRerunJob`
  (`archive_stall_bolt_test.go`) no longer fails without `ttrCallback`'s
  `archivePendingLocked` guard; its log-store form,
  `TestLogHeldArchiveStall`, does. No action beyond keeping the log-store
  form; F5 deletes the bbolt one. Owner: 2e.1 (F5), to delete it.
  Done in 2e.1: `archive_stall_bolt_test.go` is deleted with the other
  `boltOnlyTests`; `TestLogHeldArchiveStall` stays.

- [x] (from 1e.1) C3's tests need a manager on the log store before 1f.11
  makes it the default, so `openStore` opens the log store for
  `storeKindLog`, and `storeKindBolt` is put first in `store.go`, making it
  the zero `storeKind` and so still the default. The log store's `backup`
  returns `errLogStoreBackup` (E5, 1f.3), its `upgradedOnOpen` is false (E1,
  1f.2) and `openStore` does no dev wipe for it (1f.1, 1f.4). Owner: 1f.11
  (moved from 1e.4): put `storeKindLog` first again, as the spec has it,
  to make it the default.
  Blocked in 1e.4: with the switch made, `make test` fails in about 25
  tests across `jobqueue`, `cmd` and `developers/soak/dbstart`, needing
  the log store's dev wipe (1f.1), backup (1f.3, 1f.5) and conversion of a
  bbolt file at the store path (1f.2), and 9 `forEachStore` tests fail
  with `WR_TEST_STORE=all` (`TestStoreCrash` among them); the switch is
  reverted until those land or are pulled forward.
  1e.5 made `WR_TEST_STORE=all` run the log store: those 9 now pass on it,
  with the leaves that need a backup (1f.3, 1f.5) skipped there.
  1f.1 added the log store's dev wipe (`wipeDevStore`, called from
  `openStoreKind` for both store kinds).
  1f.2 added conversion of a bbolt file at the store path
  (`openConvertedLogStore`, `openLogStoreInOrder` since 1f.4), after which
  `upgradedOnOpen` is true.
  1f.5 added the log store's incremental backups (`store_backup_tick.go`).
  Done in 1f.11: `storeKindLog` is first in `store.go` again, so is the
  default, and `WR_TEST_STORE` defaults to `log`.
- [x] (from 0b.1 review) F5 broke the `reliability_repro` build:
  `envIntDefault` and `reliable4GiB` were defined only in the listed
  `reliable4_backup_repro_test.go`. Done in 0b.1: both moved to
  `reliable4_reportstorm_test.go`, and A2 test 4 now vets every tag set.
- [x] (from 0b.1 review) F5 deleted behavioural coverage with its bbolt
  step: `TestMovedOnRunnerAfterRestartSecondReserved` now composes its
  crash image through the store in `moved_on_runner_test.go`, and
  `TestReserveAndStartWriteRunState`'s crash recovery and duplicate start
  are in `TestReservationAndStartRecoveredAfterCrash`
  (`db_runstate_test.go`), leaving the live record bytes and the
  `runStates=1` log in `db_runstate_bolt_test.go`.
- [x] (from 0b.1 review) `reliable2_dbcompat_test.go` is listed whole, as
  its fixture is a bbolt golden file, so F5 deletes
  `TestReliable2RecoveryWindowReturnsRecovering` and
  `TestReliable2RecoveryRestoresIncompleteJobs`: a recovery-window j* call
  gets `ErrRecovering`, and the fixture's incomplete jobs become reservable
  once recovery ends. These are E1 conversion coverage: a converted golden
  bbolt file must recover the same way. Owner: 1f.2 (E1, Phase 1 form),
  kept by 2d.1.
  Done in 1f.2: `TestStoreConvertedDBCompatRecoveryWindow`
  (`store_convert_test.go`) runs both on the golden fixture, uncompacted
  and unversioned, converted by a log-store manager's start: the window's
  j* call gets `ErrRecovering`, nothing is queued until recovery is
  released, then both incomplete jobs are restored and reservable and the
  complete rep group counts 2 complete. The fixture's constants and copy,
  key and reserve helpers moved to `store_convert_test.go`, which F5 keeps.
  Kept 2026-11-29 in 2d.1: it passes unchanged on the conversion to
  segments, the complete count read from the converted segment.
- [x] (from 0b.1 review 5) More store-neutral behaviour that F5 would
  have deleted with its listed file now runs on every store: an env
  retrieved before it is stored is still stored (`TestStoreEnv`, from
  `TestReliable4EnvMissNotCached`); a second open of a held store gets
  `ErrDBLocked` and changes no file, the holder keeps working, an open
  waits for a briefly held lock, and a corrupt store is restored from its
  backup (`store_lock_test.go`, from `depgranularity_dblock_test.go`,
  which keeps only its bbolt `ErrTimeout` check); the recovery dependency
  pass resolves as per-job resolution does and stops on a cancelled
  context (`TestStoreRecoveryDependencyPass`, from
  `TestReliable4RecoveryDependencyPass`); a reopened store gives back its
  live and archived jobs (`TestStoreReopenRoundTrip`, from
  `TestDBMapFreelistRoundTrip`); and a key archived twice at one end time
  is recent once (`TestStoreRetrieveCompleteJobsRecent`, from
  `TestDBEndTimeIndex`).
- [x] (from 0b.1 review) The ported lock tests (`TestStoreOpenLocked` in
  `store_lock_test.go`) hold a store open and require a second open to
  fail with `ErrDBLocked` leaving every file in and beside `dbFile`
  unchanged, `.restoring` and `.corrupt` included. bbolt meets this
  because its lock is on the file it opens, but its dev wipe removes
  `dbFile` before taking that lock. The log store must take its lock
  before E2's open-order steps 1-3 (dev wipe, removing `.restoring` and
  `.corrupt`, resuming conversion), and so cannot keep it inside the
  store directory those steps remove or rename. spec.md now says so: the
  lock is `dbFile + ".lock"`, taken first (C7, E2, E3), and C7 test 1
  checks the files. Owner: 1c.2 (C7), kept by 1f.4 (E2). Done in 1c.2:
  `lockStore` (`store_open.go`) flocks `dbFile + ".lock"`, retried until
  `managerDBOpenTimeout`, then `ErrDBLocked`. `openStore` takes it before
  `initDB` for every kind, so bbolt's dev wipe no longer runs while
  another manager holds the store, and `openLogStoreLocked` takes it
  before the store directory or `VERSION` is touched; each store releases
  it on close. `TestStoreOpenLock` (`store_open_test.go`) proves a refused
  open changes no file, with a dev wipe asked for (bbolt) and with only the
  lock held and no store directory yet (log).
- [x] (from 0b.1 review) `TestReqStatCacheUncommittedStat`
  (`reqstat_cache_bolt_test.go`) holds a bbolt write transaction open,
  so F5 deletes its rule: a learned-requirements load that runs while a
  new sample is not yet committed is not current once it commits. On the
  log store the folder adds samples and bumps `reqStatChanges` (spec
  "Folder and history"), so the same race is a fold commit. Owner: 1d.1
  (D1), which adds a log-store test with the fold commit held.
  Done in 1d.1: `TestStoreFoldUncommittedSample` (`store_fold_test.go`)
  loads the req group from inside a fold's open history.bolt transaction
  (`logFoldTxHook`), which sees no sample, and requires the cache not
  current once the fold commits and the next load to give the new sample.
  The fold adds samples through `reqStatCache.putStat`, whose commit hook
  invalidates, as bbolt's archive does.
- [x] (from 0b.1 review) Listed tests cover what a manager does when it
  opens an older bbolt database, and F5 deletes them: its upgrade is
  logged with progress, rate-limited, and not at all when there is none
  (`reliable4_upgrade_log_test.go`, `TestDBUpgradeProgress`); the
  startup-progress sidecar stays live after it until the token is ready
  (`TestServeReportsPostUpgradeStartupUntilTokenReady`); and pre-upgrade
  records (retired dep group index, missing reverse lookups and seen dep
  groups) still resolve dependencies and allow a key-changing modify
  (`TestDepGroupRetiredIndex`, `TestDBReverseLookupIndex`,
  `TestDBDepGroups`). On the log store the old database is converted
  instead. Owner: 1f.2 (E1), which shows a converted pre-upgrade database
  resolves and modifies the same way, and that the conversion's sidecar
  and log lines behave as these tests require of the upgrade's.
  Done in 1f.2 (`store_convert_test.go`): `TestStoreConvertPreUpgradeDB`
  converts a database with a retired dep group index entry and no
  `depgroups` or `jobLookupEntries` bucket, and requires the child to
  resolve, a key-changing modify of the parent to work and the recovered
  keys to match bbolt's after `initDB`'s upgrade; `TestStoreConvertSchemas`
  back-fills `depgroups` from `depgroupToKey` as `initDB` does. The
  conversion reports through the same `dbUpgradeReporter` as the upgrade:
  `TestStoreConvertLogsAsUpgrade` (its milestones at the default log
  level, no line per progress point, none on a restart),
  `TestStoreLongConvertReportsProgress` (a long conversion's "still
  running" lines), `TestDBUpgradeProgressLogRateLimit` (moved from
  `reliable4_upgrade_log_test.go`, now on the conversion phase: one
  promoted line per interval), `TestStoreConvertProgress` (the sidecar
  during and after) and `TestServeReportsPostConversionStartupUntilTokenReady`
  (the startup sidecar after a conversion until the token is ready). The
  upgrade log match constants and `logLinesForPhase` moved to
  `store_convert_test.go`.
- [x] (from 0b.1 review) `TestReliable2FastStartupNoHistoryScan`
  (`reliable2_startup_scale_bolt_test.go`) writes its 250,000-job history
  as raw bbolt records, so F5 deletes the check that startup time does not
  grow with completed-only history and seeds no complete counts. Owner:
  1d.1 (D1), which can seed `history.bolt` at that scale and assert the
  same of the log store's startup.
  Done in 1d.1: `TestLogStoreFastStartupNoHistoryScan`
  (`store_history_bolt_test.go`, in `boltOnlyTests` as it seeds
  history.bolt raw; Phase 2 needs its own over segments) seeds 25,000 and
  250,000 completed-only jobs whose history records no decoder accepts, so
  an open that read one would fail, and requires the large open within
  `c2AbsoluteStartupLimit`. It does not assert bbolt's no-scaling ratio:
  the log store loads the in-memory history key index (spec "In-memory
  state of logStore") from `completeSeq` at open, about 0.25µs per
  completed key (6ms at 25,000, 62ms at 250,000), which that ratio fails.
- [x] (from 0c.1) Four `db.bolt.Update` calls bypass write turns and
  Batch, so no "db writer" line counts them: `storeRunningRerunMarks`
  and `storeLiveForRerun` (while serving), `dropRunStates` (recovery)
  and `syncFreelist` (close). A3 names five writers only; the 0c.1
  review decides whether the two serving-time ones count under `batch`.
  Done in 0c.1: the two serving-time writes count under `batch` via
  `updateUncoalesced`; the recovery and close ones stay uncounted.
- [x] (from 0d.2) Replaying the prodsim recording may report false
  mismatches: `cachedReqGroupRecs` and `reqStatChanges` depend on when the
  async `refreshReqGroupRecsLater` loads finish, and `RepGroupStatus`
  float sums may differ in summation order. They are not writes, so the
  overlap rule does not exclude them. Check at the first replay of the
  0d.3 recording (A5 gate) and, if they mismatch, exclude or normalise
  them in `storeDigest` with a spec note. At the same replay, revisit two
  Phase 0 digest choices (spec A5): error results digest by their text,
  which the log store's errors may word differently; and handle results
  digest only whether they are nil, so a log store returning a nil handle
  where bbolt returns one mismatches.
  Done in 0d.3: the first replay had 30,701 mismatches, all in
  `cachedReqGroupRecs`, `refreshReqGroupRecs` and `reqStatChanges`; status
  float sums had none. The cause was the cache's 1s refresh interval, which
  held back loads a replay at full speed reached in under a second (so
  `reqStatChanges` ended 3 below the recording's every time), and background
  loads. Replay now runs with no interval and probes the learned values
  before each call naming a ReqGroup and after each write, and accepts a
  recorded answer that is one of the probed values or a stamp no higher
  than the replayed one (spec A5, `store_record_learned.go`,
  `TestStoreReplayLearned`); the recording now replays with 0 mismatches.
  The error-text and handle digests give bbolt's own answers on a bbolt
  replay, so only a log-store replay can test them: 1g.2 owns that.
  Done in 1g.2: the first log-store replay of the recording had 534
  mismatches. No error text mismatched, so errors stay digested by text.
  526 were `prepareJobChange` calls where the log store, which prepares no
  change ahead, returned nil and bbolt had returned a handle; replay now
  accepts a nil change-ahead handle (`prepareJobChange`,
  `moveJobChangeAhead`) for a recorded one, since any store may prepare
  none, while a handle where the recording has none, and a nil
  `*rerunGuard` or `expectJobExitUpdate` func, still mismatch. The other 8
  were `storeNewJobsGuarded` calls whose one live dependent was running:
  bbolt answered it as added, the log store with its latest state, and a
  server reads only its key and `Dependencies`; replay now also accepts
  the answer with each dependent as the replay noted bbolt's live record
  of it, keeping the replayed `Dependencies`. Spec A5 says both;
  `TestStoreRecordReplayAcrossStores` and two `TestStoreRecordReplay`
  leaves test them. The recording then replays with 0 mismatches
  ([results/phase1-gate-1g2.md](../results/phase1-gate-1g2.md)).
- [x] (from 0d.3 review) The 1g.2 replay folds before each
  learned-requirements probe, which hides a folder that stalls or never
  invalidates `reqStatCache`. Spec D1 has no acceptance test that the
  folder keeps folding and invalidates the cache unprompted (D1 test 2 and
  C6's wait on the folder's position cover it only in part). Owner: 1d.1
  (D1), which adds that test.
  Done in 1d.1: `TestStoreFoldUnprompted` archives two jobs with new
  samples, one after the other, never calling `foldNow`, and requires each
  folded and the cache invalidated within 5 fold intervals, then the new
  value learned; `TestStoreFoldFailureRetried` requires the folder to fold
  by itself after failed folds.
- [x] (from 1a.2) `wal.WriterStats` is cumulative and has no `MaxSync`,
  but A3's `log` line reports `maxSync` per interval. Owner: 1c.1 (C2),
  which adds the `log` writer's "db writer" stats and decides how the
  per-interval maximum is kept (in the writer or in the log store).
  Done in 1c.1: the writer keeps it, since only its goroutine times each
  sync. `Writer.TakeMaxSync` returns the longest batch sync since the last
  call and resets it (`TestWriterTakeMaxSync`); `WriterStats` stays totals.
  The log store's reporter, its one caller, takes it each interval and
  turns the totals into per-interval figures (`logWriterReport` in
  `store_stats.go`, `TestLogStoreWriterStats`).
- [x] (from 1c.1) After a failed sync the wal writer opened the next file
  only when the next batch arrived, so a manager stopping first left the
  abandoned file unbounded and recovery replayed the failed batch. Done in
  1c.1: the writer opens the next file at once, retries it while idle and
  makes a last try at `Close`, and never skips a file number
  (`TestWriterReopensAfterAbandon`, `TestLogStoreFailedWriteNotReplayed`;
  spec B2 and Recovery step 4 amended, with the residual window stated).
- [x] (from 1b.1 review) A decoded Behaviours or Dependencies holding a
  nil element panics in `dropImpossibleCleanups` (`behaviours.go`
  `withoutCleanups` reads `b.Do`). `FuzzFlatSpec` found it in the flat
  spec's blob, and bbolt's `decodeJob` calls the same function, so a
  corrupt bbolt record panics the same way. wr never writes nil elements.
  Owner: 1b.1 (C1), which rejects such a blob as malformed in both
  decoders through one shared check. Done in 1b.1: `checkStoredElements`
  (`job.go`) returns `errNilStoredElement`, which `decodeJob` returns and
  the flat blob decode wraps in `errFlatMalformed`.
- [x] (from 1c.1) The log store's `applySpec` adds reverse dep-group index
  entries for a new spec but never removes the replaced spec's entries, so
  the index depends on apply order once a key's spec changes its
  dependencies. Today's re-adds keep the spec, so it is not reachable yet.
  Owner: 1c.4 (C4), whose modify records change a key's spec; remove the
  replaced spec's entries and test the index after a modify in either
  apply order. The 1c.1 review also found two more order dependences C4
  must settle: a delete applied before an older spec lets that spec make
  the key live again (the reducer keeps no tombstone), and
  `applyComplete` copies whichever spec is live at apply time. Extend
  `TestLogStoreReducerOrder` to delete, modify and complete records.
  Done in 1c.4: `applySpec` unindexes the replaced spec's dep groups, and a
  modify's old key leaves the index even if complete, as bbolt's modify
  drops its lookups (`TestLogStoreReverseDepsAfterSpecChange`, both apply
  orders). No tombstone is needed because no removal applies before a
  lower-seq spec or complete record of its key: every add, delete, modify,
  archive, put-back and rep group lookup claims its keys (`logClaim`) from
  before it decides until it has applied, and a guarded add's put-backs,
  which claim nothing, decide and append under `guardMu` as removals do
  (`TestLogStoreArchiveRacesRemoval`, `TestLogStoreClaimedWrites`; tested
  with a hook holding a write between its append and its Refs,
  `logAppendedHook`); an archive
  decides and takes its seqs under the job's read lock (`decideArchive`), so
  a rerun mark's put-back after the decision is later than the archive's
  delete (`TestLogStoreArchiveRacesRemoval`). A later spec a complete record
  may pair with is a put-back of the same job, with the same spec. A
  transition or exit of a key a put-back or modify is making live waits
  for it to apply (`logStore.reviving`, spec Write path: reviving), so it
  is not dropped in memory and kept by replay
  (`TestLogStoreRevivedKeyTransitions`). The extended
  `TestLogStoreReducerOrder` applies random histories of adds,
  transitions, exits, archives (kept live or not, and of a key not live),
  put-backs, rep group lookups, deletes and modifies (keeping the key or
  not, of a live key or not, then the new key's own writes), each spec
  with its own rep and dep group, in every order those rules allow and
  checks each key ends as in seq order, rglookups included; it found that
  `clearStd` cleared a std record later than the complete record, now fixed
  (spec Records amended), and without the reviving rule it finds the
  transitions that would be dropped.

- [x] (from 1c.2) The store lock now creates `dbFile + ".lock"` in the
  store's parent directory, so that directory must be writable. This is
  new for deployments whose parent directory is read-only. Owner: 2e.2
  (F6): add a CHANGELOG line saying so.
  Done in 2e.2: a `CHANGELOG.md` Unreleased Changed line says so, as does
  `cmd/conf.go`'s `managerdbfile` comment.

- [x] (from 1c.3) The reducer drops a complete record for a key that is
  not live and whose only history entry is already folded: it would need
  the key's spec from history.bolt to make an overlay entry (see the
  comment in `applyComplete`). Only an archive racing a delete (C4) can
  produce one, once 1d.1 folds. Owner: 1c.4 (C4), which owns that race.
  Done in 1c.4: an archive claims its key, so decides once any delete or
  modify of it in flight has applied, and if the key is then not live (a
  lost job removed before its run ended) its block starts with the job's
  spec record, so its complete record always finds a spec and the
  completion is recorded, as bbolt records it
  (`TestLogStoreArchiveRacesRemoval`; spec Records and Archive amended).
  The reducer's drop stays only for records no archive writes.

- [x] (from 1c.3) `foldHistory` trusts its caller for contiguity: it does
  not check that a fold starts at the previous folded position F, and
  `putHistoryMeta` persists `f.to` even when it is below the stored F
  (in-memory F never moves back). Both are safe with one folder reading
  the log in order. Owner: 1d.1: have the folder fold contiguously from F,
  and either assert that in `foldHistory` or never persist a lower F.
  Done in 1d.1: folds are made one at a time (`foldNow` under `foldMu`),
  each reading the log from F, taken under the store's lock, to the
  writer's durable end; `putHistoryMeta` never writes a folded position
  before the one `meta` holds (`TestStoreFoldNeverMovesBack`, which reopens
  after a fold to an earlier position).

- [x] (from 1c.4) C4 tests 9 to 11 say "run a server on a log store",
  which cannot run until 1e.4 makes the log store the server's store.
  1c.4 covers every store-visible clause of them at the store level
  (`store_log_guard_test.go`). Still to cover with a server: the
  dependent going `ItemStateDependent` then `ItemStateReady`, "reserved
  again", "runs again once m completes", and test 9's `archiveKeptLive`
  (set by the server's mark; at the store level the outcome is
  `archiveRemovedLive` with the guard keeping d live). Owner: 1e.4.
  Done in 1e.4: `TestLogStoreRerunGuardServer` (`store_log_guard_test.go`)
  runs them on a server with `storeKind: storeKindLog`, through to d
  waiting on m, being reserved again and running once more, also after a
  restart. Test 9's server outcome is a race: d's archive decides once the
  add's write finishes, and the server's mark of d then claims d's key as
  the archive does, so either may go first (13 of 30 unforced runs gave
  `archiveKeptLive`, 17 `archiveRemovedLive`, every one correct after).
  The test forces the archive first (`archiveRemovedLive`, the add putting
  d back); the mark first, giving `archiveKeptLive`, is the first case of
  `TestRunningDependentRerunArchiveRaces` (`rdaMarkedToRunAgain`), which
  now runs on both stores; its crash leaf stays bbolt-only until 1f.3
  gives the log store backups, which `rdrCrash` takes its image with.
  Spec C4 test 9 amended to allow either order.

- [x] (from 1c.4) A modify drops its old key's rglookups, as bbolt's
  `deleteOldLiveJobs` drops its `repgroupToKey` entries, but the log store
  drops only those not yet folded (`applyModify` over the in-memory
  rglookups). Once 1d.1 folds rglookups into `history.bolt`, a modify after
  the fold leaves the old key under its folded rep groups, so
  `retrieveCompleteJobsByRepGroup` and the add dedup's
  `checkIfCompleteUnderRepGroup` still find it there, unlike bbolt.
  Owner: 1d.1: have the folder delete a modify's old key from
  `repgroupToKey` (history.bolt has no reverse lookup, so it needs one or a
  scan), and have reads hide folded lookups of keys modified away and not
  yet folded; extend `TestStoreModifyDropsRepGroupLookups` with a fold
  before the modify. Likewise for 1d.2 (C6): replay applies rglookup
  records from F but modify records only from a checkpoint's `walFrom`, so
  a modify between F and `walFrom` must not let its old key's earlier
  rglookups come back on recovery.
  1d.1 half done: history.bolt gains `keyRepgroups`, `repgroupToKey`'s
  reverse, and a fold of a modify record deletes its old key's folded
  rglookups through it, in log order with the fold's rglookups. Until the
  modify folds, the reducer notes the old key in `logState.unlooked` (not
  for a modify already folded), and `repGroupKeys` and the add dedup's
  `completedUnder` skip its folded rglookups. In-memory rglookups now carry
  their record's seq, so a fold of an older rglookup never drops a newer
  one of the same rep group and key (re-added after a modify the fold did
  not read). `TestStoreModifyDropsRepGroupLookups` runs each case with a fold
  before the modify and checks again once the modify folds and after
  reopen; `TestStoreFoldLookupAfterModify` makes the put-back, modify and
  delete while a fold of the original rglookup commits. The 1d.2 half
  stays open, and must also settle this: the folder drops a modify's old
  key's folded rglookups whenever it folds the modify record, while
  `applyModify` ignores a modify at or below its key's live spec seq. No
  live path writes such a modify today, but checkpoint replay (a modify
  replayed after a spec its checkpoint already holds) may reach it, and
  then history.bolt would lose rglookups the in-memory state keeps.
  Done in 1d.2: in Phase 1 there is no log between F and `walFrom`. A
  checkpoint folds to the writer's durable end, past its cut, before it
  merges (spec "Checkpoints", step 2), and F never moves back, so F is at
  or past the newest checkpoint's `walFrom`; recovery replays from
  `walFrom` and refuses an F before it as `errStoreCorrupt`
  (`TestLogStoreRecoverHistoryBeforeCheckpoint`, which puts back a
  history.bolt from before the checkpoint; spec "Recovery", step 3). Nor
  can a checkpoint make a modify meet a spec it would not meet in a full
  replay: the checkpoint is the reducer's state over the log before its
  cut, and replay applies the records after it in log order, so each
  modify after the cut meets the live spec seqs a replay of the whole log
  gives it, and no spec of its key with a higher seq is earlier in the
  log, as claims and `guardMu` make such a spec's write decide after the
  modify has applied. Phase 2's checkpoints, whose F can be before the
  cut, are 2b's (spec "Checkpoints", step 3).

- [x] (from 1c.4 review) `TestLogStoreFailedWriteNotReplayedAfterSpentFile`
  flakes about 1 in 500 under load, pre-existing (load-matched A/B at 1000
  runs: 2 fails at 4d128f96, 1 on the 1c.4 tree; files `[1 2]` instead of
  `[1 2 3]`). In `jobqueue/wal/writer.go` `run()`, if Close is seen before
  the writer's first reopen try, `reopen()` tries file 2, which fails and
  spends that number, and the loop returns without trying file 3.
  Owner: 1c.5: decide whether a close after a spent open must open file
  n+1 (a product fix) or the test must wait for the reopen before
  closing, with a red loop first.
  Done in 1c.5, as a test fix: red loop 3 fails in 1,200 runs (8 at once,
  -race), 0 in 1,200 after. The writer does what spec B2 says: retries
  while idle, and `Close` makes one last try; the residual window names
  a close whose last try fails, spent or not, as leaving the abandoned file
  unbounded. A close racing the first try is that case, not the test's
  (file 3 opened while idle), so the test now waits for `Durable()` to
  reach file 3 before closing.

- [x] (from 1c.4 review) No test pins that a delete over the block size
  limit splits only between keys (mutant `delete-not-grouped`, dropping
  `f.group()` per key in `deleteLiveJobs`, survives). Impact is small: a
  delete is one record per key. Owner: 1c.5: add a Convey under
  `logBlockMaxFrames = 1` asserting a 3-key delete gives 3 frames, like
  `TestLogStoreSplitPutBacks`.
  Done in 1c.5: `TestLogStoreSplitPutBacks` deletes 3 live jobs under a
  1 byte limit and requires 3 frames of 1 delete record each, and none live
  after reopen; `delete-not-grouped` is killed.

- [x] (from 1c.5 review) Two recovery behaviours have no test:
  `recoverIncompleteJobs` returning jobs in key order, as bbolt does
  (mutant `jobs-unsorted` survives), and `jobsOf` failing with
  `errStoreCorrupt` when a live ref's wal file is missing (mutant
  `missing-record-skipped`, unreachable until checkpoints delete old wal
  files). Owner: 1d.2: once checkpoints delete wal files, add a test that
  deletes a wal file holding a live ref after open and expects
  `errStoreCorrupt`, and pin the key order of recovered jobs (or state in
  the spec that callers must not rely on it).
  Done in 1d.2: `TestLogStoreRecoverMissingWAL` deletes the wal file
  holding the live jobs' records after open and requires
  `recoverIncompleteJobs` to fail with `errStoreCorrupt`, and requires the
  recovered jobs in key order (mutant `jobs-unsorted` killed). `liveJobs`
  now reads each file its Refs name, a checkpoint's frame by frame, so a
  missing file is `errStoreCorrupt` before `jobsOf`'s check of each live
  job's records, which stays; a mutant skipping either alone survives as
  the other still fails the recovery, and skipping both is killed.

- [x] (from 1d.1) E1 step 4 writes `history.bolt` (spec "Folder and
  history"), which now also has `keyRepgroups`, `repgroupToKey`'s reverse:
  a fold of a modify record finds the old key's folded rglookups only
  through it, so a converted store whose `keyRepgroups` is empty keeps a
  modified key under its old rep groups, as the log store did before 1d.1.
  Owner: 1f.2 (E1): write one `keyRepgroups` entry per `repgroupToKey`
  entry it converts, and add a modify-after-conversion check.
  Done in 1f.2: `storeBuild.copyHistory` (`store_convert.go`) writes
  `keyRepgroups` as `repgroupToKey`'s reverse, and
  `TestStoreConvertKeyChangingModify` converts a job completed and put
  back live in rep group A, modifies it to a new key in rep group B, folds,
  and requires A no longer to find it, before and after a reopen (mutants
  dropping or not reversing the entries are killed).

- [x] (from 1d.1) The folder paired a `complete` record with its key's
  spec (`logState.specOf`): the overlay entry's if the record applied as
  it, else the latest spec of its key read before it by the same
  `foldNow`, in any of its chunks (from 1d.1 fix round 2, so chunk
  boundaries did not matter: `TestStoreFoldSpecPrecedence` folds in chunks
  of 1 record), else the live spec. What remained was pairing across
  separate `foldNow` calls: a record that applied and was replaced by a
  later `complete` of its key before the folder read it (an archive, a
  re-add and a second archive within one fold interval), whose spec record
  an earlier `foldNow` read (or one before a restart), gets its key's
  current spec, whose ReqGroup may differ if the re-add changed it, so
  that one learned sample goes to the new ReqGroup, where bbolt gives it to
  the old one. Only that sample differs: the history entry is replaced by
  the later one either way, and no in-memory state depends on it. Owner:
  2b.2 (folder writes segments): carry the spec Ref of a replaced overlay
  entry until it folds, or accept and say so in the spec.
  Resolved by 1d.1 (fix round 3), as review round 3 showed the in-memory
  state did depend on it (next entry): the reducer keeps each replaced
  overlay entry until it folds (`logState.replaced`), so a `complete` that
  applied is always paired with the spec it applied with, whichever
  `foldNow`, chunk or restart reads it; one that has not applied yet gets
  the spec the reducer will give it, as before. No pairing difference
  remains. Review round 4 showed the spec records kept across chunks were
  then dead, and could grow past 100MB at 2M jobs: a `complete` that has
  not applied finds every earlier write of its key applied (claims), so
  its key's live spec is the one, or, if the key is not live, its write is
  an archive of a key not live, one block holding its spec record, which
  no chunk splits. Fix round 4 keeps only the chunk's own spec records
  (`foldRead.specs`). The open entries below route keeping
  `logState.replaced` to 2b.2 and swapping its spec Refs to 1d.2.

- [x] (from 1d.1 review round 4) A replaced overlay entry
  (`logState.replaced`) keeps the spec Ref of the `complete` record it
  applied as until it folds, and the folder reads that spec through it
  (`specOf`, then `readRecordBodies`). Once checkpoints delete wal files, a
  replaced entry whose spec Ref points into a deleted file makes every fold
  fail on `readRecordBodies`, and the folder never moves past it. Owner:
  1d.2 (C6): swap the spec Refs of replaced entries with the overlay's
  (spec C6 step 4 now lists them), and add a test that archives a job,
  re-adds it, archives it again before a fold, checkpoints past the first
  archive's spec and deletes its wal file, then folds both archives.
  Done in 1d.2: a checkpoint swaps the spec (and complete) Refs of every
  overlay and replaced entry below its cut, replacing the entry, as
  entries are never changed (`logState.swapRefs`).
  `TestLogStoreCheckpointReplacedSpecs` archives k, re-adds and archives it
  again after the checkpoint's cut but before its swap
  (`logCheckpointFoldedHook`), so the first archive's replaced entry pairs
  with k's spec in the wal file the checkpoint deletes, then folds both
  archives and requires the second's completion, also after reopen
  (mutant `replaced-not-swapped` killed: the fold fails reading the
  deleted file).

- [x] (from 1d.1 review round 4) The Phase 2 folder pairs each `complete`
  record with the spec it applied with through `logState.replaced`, so
  when the folder writes segments it must keep `replaced` and drop its
  entries only as they seal, and the Phase 2 checkpoint must hold one spec
  per overlay or replaced entry, not one per key, as a re-add or modify can
  change a key's spec between two of its `complete` records (spec C6 step
  3 now says so). Owner: 2b.2b: keep `replaced` in the segment folder, and
  cover C6 test 2 with a key re-added under another spec between two
  `complete` records in the open segment.
  Progress in 2b.2a: the checkpoint half already holds, as the
  Phase 1 checkpoint is the Phase 2 one: its backlog writes the spec each
  `complete` record applied with, overlay or replaced entry alike
  (`checkpointMerge.backlogSpecs`, through `logState.appliedAs`). Keeping
  `replaced` until a segment seals, and C6 test 2, come with the folder
  writing segments, which 2b.2a did not make (see the 2b.2a entry on the
  folder switch below).
  Done in 2b.2b: each fold commits into the open segment durably (a fold
  frame and an fsync), so, as in Phase 1, it then drops its `replaced`
  entries with the overlay entries it folded (`logStore.dropFolded`,
  `jobqueue/store_seal.go`), and a checkpoint's backlog starts at the last
  fold's position (`logState.dropped`), holding, with the spec each applied
  with, every `complete` record not yet folded. (A first pass kept the
  overlay, `replaced` and the unlooked keys until a seal, with the backlog
  from the last seal; the review found that this regressed Phase 1's
  queries, memory, checkpoints and reopens: see the 2b.2b review entry at
  the end.) `TestLogStoreCheckpointOpenSegment` (C6 test 2) adds a case
  re-adding a key under another rep and req group between two `complete`
  records folded into the open segment, checkpointing away the wal,
  reopening and sealing, then asking what bbolt is asked.

- [x] (from 1d.1 review round 3) Memory diverged from replay: a job added
  under rep group rg1 and req group q1 and folded, archived (C1), added
  again under rg2 and q2 and archived again (C2), with one fold then
  reading C1, the re-add's spec and C2, paired C1 with the re-add's spec,
  since C2 had replaced C1's overlay entry and C1's spec was before F. So
  C1's EndTime went to rg2, `overlayEnds[rg1]` was never dropped, and after
  a reopen rg1 was missing from `retrieveLastCompletionTimeByRepGroup`,
  `repGroupHasHistory(rg1)` was false and q1 learned no RAM, where bbolt
  gives 300. A `wr mod` changing the rep group of a kept-live job between
  two archives did the same. Owner: 1d.1. Done in 1d.1 (fix round 3): see
  the previous entry. `TestStoreFoldReplacedElsewhere` moves the job
  through three rep and req groups, by re-adds and, kept live, by modifies
  (archived twice under the first, so two replaced entries share a spec),
  each with one fold of every archive, with two folds (the first to the
  log's durable end noted after the first archive, made once later ones
  have replaced it, which must drop that archive's replaced entry from
  memory while the current one stays, from fix round 4) and with a reopen
  before any fold of them, and
  requires bbolt's last completion times, history, learned requirements
  and sample count before and after reopen, with nothing left unfolded.

- [x] (from 1d.1) The log store loads its whole history key index from
  `completeSeq` at open (spec "In-memory state of logStore", from 1c.3),
  so its startup and heap grow with the number of completed keys, which
  DEVELOPERS.md rule 6 forbids for bbolt's startup: measured at about
  0.25µs per key (62ms at 250,000, `TestLogStoreFastStartupNoHistoryScan`),
  so roughly 0.5s, and tens of MB of map, at prod's 2.15M completed jobs.
  It decodes no history record, so it is far from the cold scan rule 6
  was written for, but nothing measures it at prod scale yet. Owner: 1f.8
  (F3, dbstart over the new store): time `openStore` and its heap on a
  store converted from a prod-sized database, and if either is too much,
  route a lazier index (seqs read from `completeSeq` on demand) back to
  the spec.
  Done in 1f.8: `TestLogStoreStartupProbe` (`store_startup_probe_test.go`,
  tag `reliability_repro`) converted a copy of `sb10-bigdb/prod.db`
  (2,273,367 jobs) in 9m34s to a store of 2,155,154 history keys and
  118,213 live jobs, then opened it 6 times on NFS: `openStore` took
  12.0s to 15.0s and held 143MB to 160MB of heap, and loading the
  history key index alone (opening `history.bolt` and reading
  `completeSeq`, as recovery does) took 11.7s to 13.6s and 120MB to
  127MB. On a warm local copy the index took about 0.95s (0.45µs per
  key) and `openStore` 1.2s, so on NFS the time is reading
  `completeSeq`'s pages cold, which each open's flock forces. Too much:
  the index is almost all of the store's startup, and it grows with the
  number of completed jobs. Routed back to the spec as the next entry.

- [x] (from 1f.8) The log store's startup reads every key of
  `completeSeq` into its history key index (spec "In-memory state of
  logStore"), which on a store converted from prod's database took 12s
  to 15s on NFS and held about 125MB of heap at 2.15M completed jobs,
  growing with the number of completed jobs (DEVELOPERS.md rule 6; see
  the previous entry for the measurement). The spec should make the
  index lazy, as the 1d.1 entry suggests: a key's last folded complete
  seq read from `completeSeq` on demand (a `Get` per key, as
  `checkIfComplete` and the folder need it), with only the overlay's
  keys in memory. Routed by the orchestrator: the spec chose an in-memory
  key index on purpose ("Key index in memory", with an on-disk fallback)
  and Phase 1 never reaches a release, so Phase 1 keeps it; today's bbolt
  manager takes about 36s to recover the same database, so 12s to 15s is
  no regression. Phase 2 loads the same index from segment footers.
  Owner: 2d.1 (conversion to segments, the first item that can make a
  segment store from the prod copy): measure that load cold on NFS with
  `TestLogStoreStartupProbe` on a segment store converted from the prod
  copy left at `/nfs/hgi/wr/sb10-bigdb/customdb/1f8/prod-copy.db` (1.8GB
  on disk; delete it once 2d.1 has its numbers), and if it is not well
  under today's recovery time, or grows the heap past the spec's
  50-100MB, take the spec's on-disk fallback or the lazy index above, with
  a spec change the owner approves.
  Measured 2026-11-29 in 2d.1, on local disk, not NFS: `/nfs/hgi` was
  full, and `1f8/prod-copy.db` is a converted Phase 1 store, which this
  wr refuses, so a copy of `runstate-gate/fixtures/prod.db` (5.1GB bbolt,
  2,273,367 jobs) went to local scratch disk. Logs are in the 2d.1
  scratch directory (`impl2d1/logs`). `TestLogStoreStartupProbe`, new code
  against b549ac83 (Phase 1 conversion) on the same copy:

  | | 2d.1 segments | b549ac83 `history.bolt` |
  | --- | --- | --- |
  | conversion | 1m08s | 1m12s |
  | conversion peak heap (gctrace) | 603MB | 1,294MB |
  | conversion peak RSS | 4.7GB | 5.7GB |
  | store on disk | 917MB, 8 segments | 4.3GB |
  | key index load, warm | 0.52-0.61s | 1.00-1.08s |
  | key index load, dropped from cache | 0.94-1.02s | 5.04-5.29s |
  | key index heap | 75MB | 119-125MB |
  | `openStore`, warm | 0.68-0.78s, 110-113MB | 1.21-1.34s, 159-161MB |
  | probe RSS, 3 opens | 294MB | 454MB |

  Both hold 2,155,154 history keys and 118,213 live jobs. Most of a
  conversion's RSS is the read-only mapping of the 5.1GB bbolt file.
  The index is 35 bytes a key, inside D2's 100MB at 2.15M keys, and the
  open is far under today's bbolt recovery (about 36s), so no lazy index
  is needed. Cold NFS numbers are left to phase2-gate (the 2d.1 entry at
  the end).

- [x] (from 1f.8 review) `developers/soak/dbstart/testdata/store.tar.gz`,
  the store `TestRunPrintsBboltColumns` reads, is a Phase 1 store (its
  history in `history.bolt`), made by `jobqueue`'s
  `TestWriteDBStartFixture` with `storeKindBolt` beside `storeKindLog`.
  The spec rules out migrating a Phase 1 store to Phase 2, and 2e.1
  removes `storeKindBolt`, so Phase 2 stores cannot open it. Owner: 2d.1:
  regenerate the fixture as a segment store with the same two jobs
  (`golden.tsv` stays, since it is what the bbolt dbstart printed), or
  keep a bbolt fixture that the test converts, and update
  `TestWriteDBStartFixture` to match.
  Done 2026-11-29 in 2d.1: `TestWriteDBStartFixture` folds and seals the
  log store's completion before closing it, and `store.tar.gz` was
  regenerated from its output: `VERSION`, `IDENTITY`, `00000001.wal` and
  `00000001.hist`, the complete job in the sealed segment. `golden.tsv`
  is unchanged. `TestRunPrintsBboltColumns` exited 1 on the old fixture
  (`errStoreHistoryBolt`) and passes on the new.

- [x] (from 1d.1 review) Folds were unbounded: a fold read the whole log
  from F to the durable end, so after a backlog (150,000 archives from 64
  writers) one fold of 158,000 records held the store's write lock for
  86ms in `foldHistory` and its read lock for 22ms in `specRefs`, and the
  slowest archive rose from 24-36ms to 124-361ms. Owner: 1d.1. Done in
  1d.1 (fix round 1): `foldNow` folds in chunks of `foldChunkRecords`
  (4,096) records, each ending at a frame and committed with the folded
  position it moves to in a transaction of its own, until it reaches the
  durable end it started for (`TestStoreFoldChunks`, which crashes between
  two chunks and reopens). `foldHistory` changes the in-memory state in
  batches of `foldApplyBatch` (1,024), each under the lock: the folded
  position and history index first, then the modify drops, then the
  overlay's completions and rglookups, so no answer has a gap between
  them (`TestStoreFoldBeforeApply`, `TestStoreFoldTwoModifies`). One block,
  such as a 150,000-job add's, is still folded in one transaction, since
  the folded position cannot fall inside a block; only its lock holds are
  batched. Interleaved A/B against 875f784e (no folder), 150,000 archives
  from 64 writers: slowest archive 77-85ms against 6-24ms, p99 11-14ms
  against 3.1-3.3ms, throughput 16-21% lower. Lock holds are now at most
  about 3ms; the remaining slowest archive is the one transaction folding
  the probe's 150,000-job add block, whose writes delay the log's syncs
  (28-57ms with that add folded before the archives). p99 and throughput
  are the folder's own work (reading spec blocks, decoding and encoding
  jobs, bbolt writes) on the same CPUs and disk: with the folder paused
  the build matches 875f784e.

- [x] (from 1d.1 fix round 1) `retrieveRepGroups` (rep groups ever added,
  spec D1) lost a rep group on the log store when a modify dropped its only
  rglookup before the folder folded it: the reducer's `dropLookups` removed
  it from the in-memory rglookups (from 1c.4), and the folder's net of the
  rglookup and the modify put nothing into `repgroups`, where bbolt's add
  keeps it there for good. Owner: 1d.1. Done in 1d.1 (fix round 1): the
  reducer keeps the rep group of each rglookup not yet folded in
  `logState.lookedUpRGs`, which a modify does not drop and a fold of that
  rglookup does, and a fold puts every rglookup's rep group into
  `repgroups`. `TestStoreModifyDropsRepGroupLookups` moves the modified job
  to rep group B and requires A still listed, on bbolt and on the log store
  before the modify folds, after and after reopen.

- [x] (from 1d.1 review round 2) The folder takes the spec Refs of a
  chunk's `complete` records (`foldRead.specRefs`) under the store's read
  lock, then reads those records' frames with no lock
  (`readRecordBodies`), and reads wal files listed once per chunk
  (`walFileNumbers`). Nothing deletes a wal file yet, so this is safe
  today; once checkpoints swap Refs and delete wal files, a checkpoint
  between the two can delete a file a Ref names, and the fold fails with
  an error until it retries. A rotation during a fold is the other half:
  `readFiles` skips files after its durable file (`n > to.file`), which
  `TestStoreFoldStopsAtItsDurableFile` pins by reading to a durable end
  noted before a reopen started a new file, but no test races a real
  fold with a rotation or a checkpoint. Owner: 1d.2 (checkpoints): give the
  folder a reader hold that keeps the files it reads until its fold ends,
  or add a test of a fold racing a checkpoint, with a rotation during the
  fold, that shows the fold succeeds or retries to the same history.
  Done in 1d.2, both: every reader of records through Refs, the fold's
  `specRefs` included, takes a hold (`holdRefs`) while it copies them under
  the store's lock and releases it once it has read them, and a checkpoint
  deletes files only once no reader holds a generation from before its
  swap (spec "Checkpoints", step 4). The wal files a fold scans are at or
  after F, which deletion never reaches.
  `TestLogStoreCheckpointWaitsForFoldReads` holds a fold after it took k's
  spec Ref, below the cut, and requires the checkpoint to wait, k's wal
  file kept, until the fold has read it, then both to succeed and k's
  completion folded (mutant `no-reader-wait` killed).
  `TestLogStoreCheckpointRotatesDuringFold` rotates the log with a
  checkpoint while a fold of 10 archives is reading, and requires the
  checkpoint to wait for that fold, which folds them all, also after
  reopen.

- [x] (from 1d.1 review round 3) Close waited for a whole backlog's fold:
  `stopFolder` waits for the folder goroutine, whose `foldNow` folded every
  chunk to the durable end it started for. Owner: 1d.1. Done in 1d.1 (fix
  round 3): `foldNow` returns `errDBClosed` after the chunk it is folding
  once close has asked the folder to stop, which `foldRound` does not count
  or log as a failed fold; each chunk commits with its folded position, so
  this is the crash-between-chunks case and the next open folds the rest.
  `TestStoreFoldStopsAtClose` closes while the folder reads its first chunk
  of several (`logFoldReadHook`, from fix round 4, so that a close
  discarding the chunk it read fails), and requires that chunk committed and
  no other, no failed-fold line, and a reopen that holds that chunk and folds
  the rest.

- [x] (from 1d.1 review round 3) `TestReqStatCache` never asserted that a
  reload learning the same value leaves `reqStatChanges` alone, so a
  `reqStatCache` that bumped `changes` on every load passed (mutant
  `changes-every-load`). The code moved to `reqstat_cache.go` in 1d.1 and
  both stores share it, so the log-versus-bbolt comparisons cannot catch
  it. Owner: 2b. Done in 1d.1 (fix round 3): `TestReqStatCache` reloads an
  unchanged req group and requires the stamp unchanged, then learns a new
  value and requires it raised.

- [x] (from 1d.1 review round 6) A rep group's latest overlay EndTime
  (`logState.overlayEnds`) can differ between memory and a replay of the
  log, though every answer agrees. Memory drops a rep group's entry once a
  fold commits a completion as late, as spec "In-memory state of
  `logStore`" allows, while a replay rebuilds it from the completions after
  F, which may include an earlier-ending one still unfolded; history.bolt's
  later EndTime then gives the same answer. Owner: 1d.2 (C6): checkpoint
  and recovery comparisons must compare `overlayEnds` by its answers
  (`retrieveLastCompletionTimeByRepGroup`, `repGroupHasHistory`), not
  field by field, or the checkpoint must canonicalise it, as memory may
  legitimately differ from replay.
  Done in 1d.2: `comparableLogState` leaves `overlayEnds` out, and every
  comparison of memory with a replay (`soStateLikeReplay`, C5 test 1) also
  compares `overlayEndAnswers`, each rep group's last completion time and
  `repGroupHasHistory`. `TestLogStoreReplayDiffersOnlyInAnswers` folds a
  completion ending at 200 while one of its rep group ending at 100 applies
  after the fold read the log, and requires memory without the entry, a
  replay with 100, and the same answers (comparing field by field fails).

- [x] (from 1d.1 review round 7) The order of a key's rep groups in
  `logState.keyRepGroups` follows the order its rglookups applied in, so
  under concurrent writes it can differ from a replay's, which applies them
  in log order, when a key has two or more rep groups. Every answer
  agrees, as the slice is used as a set. This predates 1d.1 (from 1c).
  Owner: 1d.2 (C6): checkpoint and recovery comparisons must compare
  `keyRepGroups` as a set, or the checkpoint must normalise its order.
  Done in 1d.2: `comparableLogState` sorts each key's rep groups.
  `TestLogStoreReplayDiffersOnlyInAnswers` looks a key up under a, then b
  and a again after a fold read its first lookup, and requires [a b] in
  memory, [b a] in a replay and the states equal as sets (comparing in
  order fails).

- [ ] (from 1d.2) Recovery step 4 makes "no valid checkpoint"
  `errStoreCorrupt`, but stores are still created with no checkpoint, so a
  store with no checkpoint file replays every wal file, as before 1d.2;
  only checkpoint files of which none has a valid trailer are
  `errStoreCorrupt`. Owner: 1f (E2), which creates a new store with an
  empty checkpoint: make a store with none `errStoreCorrupt` then.

- [x] (from 1d.2 review) A checkpoint writes its whole `.ckpt` (about
  40-180MB at production's live set) through one buffered writer with no
  pacing, then makes it durable with a single fsync, on NFS. That is the
  burst pattern that starved the bbolt committer's fdatasync before, which
  `backupCopyWriter` fixed by forcing writeback of the backup copy every
  `syncEvery` bytes. Here it could delay the wal writer's syncs, and so
  reservations, while a checkpoint runs. Owner: 1g.5 (daytime NFS
  targets): make sure checkpoints run during the stall-free soak and check
  the `"reservation wait"` p99 of the lines covering them; if any is above
  50ms, pace the checkpoint's write as `backupCopyWriter` does. A soak at
  test scale writes `.ckpt` files far smaller than production's, so also
  measure that p99 while a checkpoint of a production-sized live set (a
  `.ckpt` of 40MB or more) is written on the NFS work directory, such as
  with checkpoints forced while the soak runs against a store seeded with
  that many live jobs.
  Measured in 1g.5 ([phase1-gate-1g5.md](../results/phase1-gate-1g5.md),
  "Checkpoint incidental"), still open for the owner to rule on. A
  45-minute soak on NFS at f7006373, with 250,000 seeded live jobs that
  never run and portal bursts moved off the checkpoints, wrote `.ckpt`
  files of 88MB to 133MB in 2.4s to 7.5s each. The seven
  `"reservation wait"` lines covering a checkpoint and no portal burst
  have p99 26.7ms to 49.3ms, within a few ms of their neighbours, and max
  at most 128.5ms. Two covering lines are over 50ms: 146.8ms, whose minute
  also holds a portal burst (bursts alone give 124ms to 180ms), and
  55.6ms, the partial line at the final clean stop. In the stall-free gate
  soak every checkpoint shared its minute with a burst, so it cannot
  separate them. The rule above is met literally, but the measurement does
  not show the unpaced write delaying reservations at these sizes. The
  owner should rule whether to close this or to pace the write anyway.
  Pacing would not fix 1g.5's failing soak, whose lines over 50ms are
  mostly in minutes with no checkpoint.
  Resolved in 1g.5's bugfix
  ([checklist](../../bugfixes/261111-reserve-tail-nfs-4766eb70.md),
  checkpoint item; [results](../results/phase1-gate-1g5.md), "Round 5"),
  by pacing, as the rule above says. Once the bugfix's other causes were
  fixed, the gate soak G6 (2026-11-13) failed one line, its last, which
  coincided with a 58.5MB checkpoint. `TestReserveWaitDuringCheckpoint`
  (tag `reliability_repro`) then showed the unpaced write of a 73MB
  checkpoint holding reservations to p99 97-143ms on local disk and on
  NFS, as its final fsync sent the whole file ahead of the wal's syncs.
  `checkpointMerge.write` now writes through `backupCopyWriter`, forcing
  writeback every `backupCopySyncBytes` (1MiB) and keeping the pages
  cached: p99 3.4-43.7ms (16 runs, all but two under 12ms), and the
  checkpoint no slower (2.1-2.7s against 2.3-3.0s at `f1bcc1d7`).
  `TestLogStoreCheckpointPacesItsWrite` guards it. The daytime soaks of
  the paced code (`8dab632a`, NFS, Wednesday 2026-11-18;
  [results](../results/phase1-gate-1g5.md), "Verdict") wrote 7 checkpoints
  of 40.5MB to 58.5MB in 3.8s to 5.7s, and the `"reservation wait"` lines
  covering them have p99 25.7ms to 27.8ms (8.7ms and 9.2ms in the final
  partial lines), with every line of both soaks at most 36.7ms.

- [x] (from 1d.2 review round 6) Recovery step 1 deletes every `*.tmp`
  (`removeTmpFiles`, `jobqueue/store_checkpoint.go`), but only a
  `.ckpt.tmp` is tested, so deleting only checkpoint temp files would pass.
  No effect in Phase 1, where the only other `.tmp` is `VERSION.tmp`,
  which `createStoreDir` rewrites. Owner: 1f.4 (E2), before conversion and
  compaction write other `.tmp` files: a reopen test that plants a
  non-checkpoint `x.tmp` and requires it gone.
  Done in 1f.4: `TestLogStoreRecoverRemovesTmpFiles` (`store_recover_test.go`)
  plants `x.tmp` in a closed store and requires a reopen to remove it.

- [x] (from 1d.2 review round 6) `dropBefore` (`jobqueue/store_records.go`)
  zeroes `stateSeq` but keeps the old state Ref. The swap and the
  checkpoint's copy both skip a state whose `stateSeq` is 0, so that Ref
  would stay below the cut and dangle once its file is deleted. It cannot
  happen today, as every spec write carries a state record. Owner: 1f.4
  (E2): zero the Ref there, as `clearStd` does for std, with a test.
  Done in 1f.4: `dropBefore` zeroes the state Ref with its seq;
  `TestLogLiveDropBefore` (`store_log_test.go`) fails without it.

- [x] (from 1e.1 review round 1 fix) Fixing 1e.1's limit-group leak on an
  abandoned reservation also fixed one that predates 1e.1: a released job
  reserved again before `finalizeReleasedJob` gave back its limit groups
  lost a slot of each group until restart. `runEndCallback` now gives them
  back inside the `ReleaseWith` callback. Owner: 2e.2 (F6): add a
  CHANGELOG line under Fixed.
  Done in 2e.2: Unreleased Fixed, "Everyone", says a command that failed
  and was taken again straight away no longer leaves its limit groups one
  command short until the manager restarts.

- [x] (from 1e.1 review round 1 fix) `jobqueue/wal`
  `TestWriterReopensAfterAbandon` failed once in `make race` under heavy
  load, seeing segment files {1,2} instead of {1}
  (`writer_test.go:1300`); 0 failures in 100 runs alone and in a
  load-matched A/B of 120 runs a side. Each background reopen try creates
  segment 2 (`writer.go:775`) and removes it only after its header sync
  fails (`writer.go:785`), so the test can list the files while a try is
  in flight. Owner: 1e.4, which runs the suite on the log store: make the
  test wait for the tries to settle (or the writer not leave a visible
  segment), and show it with a hook that holds a try in flight.
  Done in 1e.4: the test's sync hook holds each reopen try in flight for
  20ms, so the listing at the 4th try always sees it (5 of 5 runs failed
  {1,2} without the wait), and the test waits for segment 2 to go before
  listing (20 of 20 pass).

- [x] (from 1e.1 review round 2) `TestStoreReserve*` assert the reserve
  bound as `reserveTestRequestTimeout / reserveDurableWaitFraction`, so
  changing the fraction passes (`store_reserve_test.go`); the spec says
  "800ms (bound 200ms)". Owner: 1e.4: assert a literal 200ms.
  Done in 1e.4: `reserveTestBound` is a literal 200ms, which
  `TestStoreReserveStalled` asserts `reserveDurableWait()` equals.

- [x] (from 1e.1 review round 2) An abandoned reservation records the job
  ready with the previous attempt's Exitcode, FailReason, StdErrC, PeakRAM
  and similar fields cleared (`resetJobForReservation` runs before the
  persist wait), so `wr status` loses why a retrying job last failed until
  it runs again. Before 1e.1 such a reservation was handed out anyway, so
  this only shows in the stall regime, but user-facing behaviour must not
  change. Owner: 1e.4: keep the earlier attempt's details on an abandon
  (restore them in the abandon, or clear them only after the reservation
  is durable), with a test, and make spec C3's "does not undo the rest"
  say so.
  Done in 1e.4: `resetJobForReservation` returns the run's `runDetails`
  from before its reset and the abandon's change gives them back
  (`unreserveChange`), so they are in its state record too
  (`TestStoreReserveAbandonKeepsLastAttempt`, on both stores, through
  `GetByEssence` and after a restart, with every restored field set in the
  failed attempt); spec C3 step 4 and "does not undo the rest" amended.
  The std tails it gives back are the ones a touch left on the manager's
  job, which its state records carry; `wr status` reads a ready job's std
  from the store, so the test asserts those on the manager's job.

- [x] (from 1e.1 review round 2) Two abandon details are untested: the
  `discardJobChangeAhead` after a failed `ReleaseWith`
  (`serverCLI.go`, only reachable when the queue is destroyed during a
  stalled reservation at shutdown; on bbolt a missing discard makes close
  wait its 1-minute timeout), and that the abandon clears the job's note
  of its limit groups (it uses the shared helper, which does). Owner: 2e.1
  (F5), which deletes the bbolt path: add tests for whichever still apply.
  Done in 2e.1, with no new test, as neither applies: the log store's
  `discardJobChangeAhead` does nothing (it prepares no handle), so a missing
  discard cannot make its close wait; the wait it prevented was bbolt's.
  The abandon clears the job's note of its limit groups through
  `decrementLimitGroupsLocked`, which every release path shares, and no path
  decrements a ready job's groups before a reservation notes them afresh,
  so an uncleared note would change nothing a test could see;
  `TestStoreReserveLimitGroupsGivenBack` covers the give-back itself.

- [x] (from 1e.2 review) `TestConfigRemovedKnobsAbsentFromSource`
  (`internal/config_test.go`, `skipNonModuleDir`) walks `.tmp/` and other
  dot-directories, which are gitignored, hold agents' scratch files and
  are not part of the module, so a stray `.go` file there fails the test.
  Owner: 1e.4: skip directories whose names start with "." or "_", as the
  go tool does.
  Done in 1e.4: `skipNonModuleDir` skips them; a stray `.tmp/agent/*.go`
  naming a knob failed the test before and passes after.

- [x] (from 1e.2 review) `developers/soak/anyway.py` (and
  `developers/soak/README.md` where it describes it) still describe the
  pre-C3 behaviour: `ReserveWriteWait`, `serverReserveWriteWait()` and
  reservations "handed out anyway". It still works on soak trees from
  before customdb. Owner: 1f.9 (F4): say it applies only to trees from
  before C3.
  Done in 1f.9: `anyway.py`'s docstring opens by saying it applies only
  to trees from before C3 and points at `soakgate.py --source wait`; the
  README's table row and analysis block say the same, and the analysis
  block now runs `soakgate.py --source wait`.

- [x] (from 1e.2 review) F6 lists only the two removed config keys for
  the CHANGELOG, but 1e.1 and 1e.2 also removed exported Go API that
  library users may set: `jobqueue.ServerTimings.DBBatchDelay`,
  `DBBatchSize` and `ReserveWriteWait`, and `jobqueue.ServerDBBatchDelay`
  and `ServerDBBatchSize`. Owner: 2e.2 (F6): list them in the CHANGELOG
  under Changed (removed Go API).
  Also (from 2e.1, 2026-11-30): F5 removed `jobqueue.CompactDBFile`, and
  `jobqueue.CompactStats` lost its `OutputStripped`, `JobsStripped`,
  `JobsUnreadable` and `UnreadableKeys` fields.
  Done in 2e.2: Unreleased Changed lists all of them as backwards
  incompatible changes to the Go API, and Added lists the API the store
  added (`ExportStore`, `ReadStore`, `PutBackSetAsideDB`,
  `SyncedDBSuffix`, and `Job.ReleasedBy`, which the branch also added).

- [x] (from 1e.3 review round 3) `TestStoreModifyRace`
  (`jobqueue/store_modify_race_test.go`) never asserts that each round's
  modifies changed any keys, so a modify that silently did nothing would
  pass with zero lost persists; and `installModifyRaceEntry` sets
  `modifyAppliedHook` before registering its `Reset`. Owner: 1e.4: assert
  each round's keys differ from the keys before it, and register `Reset`
  first.
  Done in 1e.4: both; with both modify paths made no-ops the new
  assertion fails on kept keys (scratch-copy mutant).

- [x] (from 1e.4 review round 2) `TestConfigRemovedKnobsAbsentFromSource`
  (`internal/config_test.go:123`) fails when another package's test
  removes a directory in the module tree during the walk (e.g.
  `jobqueue/scheduler/scheduler_test.go:1377` makes and removes
  `./wr_schedulers_test_output_dir_*`): the `WalkDir` callback returns
  every error. Seen once in `make race`; reproduced 41 and 54 times in
  `-count=100` with such directories churning, on the 1e.4 tree and on
  1e.2's. Owner: 1e.5: ignore `fs.ErrNotExist` in the callback, with a
  red test first.
  Done in 1e.5: the callback, and its read of each `.go` file, skip a
  path that is gone. Red: 44 of 100 runs failed with a script making and
  removing directories in the module tree; green: 0 of 100 under the same
  churn.

- [x] (from 1e.4 review round 2) `jobqueue/store.go:42` still says "until
  item 1e.4 makes the log store the default" (now 1f.11); and in the bolt
  branch of `startAbandonTestManager` (`jobqueue/store_reserve_test.go`)
  `Reset(drains.uninstall)` is registered after the manager starts, so a
  failed start leaves `bestEffortSwappedHook` installed. Owner: 1e.5.
  Done in 1e.5: the comment names 1f.11; `startReserveTestManagerThen`
  registers one `Reset`, before the manager starts, that stops the
  manager if it started and then calls `afterStop`, which the bolt branch
  passes `drains.uninstall`, so the hook goes on a failed start too and
  still only after every store is closed.

- [x] (from 1e.5) The log store makes no backups yet, so with
  `WR_TEST_STORE=all` or `log` these skip on it (`conveyNeedingBackup`,
  `jobqueue/store_inspect_test.go`): `TestStoreInspector`'s "a forced
  backup holds what the store held" leaf and all of
  `TestStoreCorruptRestoredFromBackup`. `storeLockSeeded`
  (`jobqueue/store_lock_test.go`) backs up only bbolt, whose backup
  `TestStoreCorruptRestoredFromBackup` restores and `TestStoreOpenLocked`
  checks a locked-out open leaves alone. `recordWorkload`
  (`jobqueue/store_record_test.go`) requires the log store's `backup` to
  fail with `errLogStoreBackup`. Owner: 1f.3 and 1f.5 (E4, E5): make
  `conveyNeedingBackup` return `Convey` for every kind, make
  `storeLockSeeded` back up every kind, and require `backup` to succeed in
  `recordWorkload`.
  Done in 1f.3: `recordWorkload` requires `backup` to succeed, and
  `storeLockSeeded` backs up every kind, the log store's backup being its
  self-contained tar (`storeWipeSeeded` swaps that for a copy of the store
  directory, the backup directory E3 test 1 names). `conveyNeedingBackup`
  still skips both tests on the log store: restoring the tar
  `TestStoreCorruptRestoredFromBackup` needs is E2's (owner 1f.4), and the
  log store's `forceBackup`, an incremental tick, returns
  `errLogStoreNoForcedBackup` until E4 (owner 1f.5). The last of 1f.4 and
  1f.5 makes `conveyNeedingBackup` return `Convey` for every kind.
  Done in 1f.4: `TestStoreCorruptRestoredFromBackup` runs on every store kind,
  restoring the log store's self-contained backup; `conveyNeedingBackup` now
  guards only `TestStoreInspector`'s forced-backup leaf, which 1f.5 un-skips.
  Done in 1f.5: the log store's `forceBackup` makes an incremental backup
  tick (spec E4), so `errLogStoreNoForcedBackup` and `conveyNeedingBackup`
  are gone, and `TestStoreInspector`'s forced-backup leaf runs on every store
  kind, opening the backup directory the tick writes through
  `openLogBackupFileInspector`, which now accepts a backup directory as well
  as a self-contained file.

- [x] (from 1e.5) A replay against the log store must fold before each
  probe of its learned requirements (spec A5), or every replay leaf of
  `TestStoreReplayLearned` (`jobqueue/store_record_test.go`) mismatches on
  it. The test wrappers there embed `store`, so a replayer cannot find the
  log store's `foldNow` through them by a type assertion. Owner: 1g.2.
  Done in 1e.5: the replayer's `fold`, if set, runs before each probe
  (once per write for `probeAllLearned`), and its error fails the replay;
  `replayRecordingFolding` sets it to the inner store's `flush`. The
  leaves run on both stores; with no fold, 8 of the 9 fail on the log
  store (the alternating-refresh leaf still finds its mismatch).
  Done in 1g.2: `TestStoreReplay` replayed the Phase 0 recording against
  the log store through `replayRecordingFolding`, so with this fold, and
  no learned-requirements call mismatched.

- [x] (from 1e.5) After damage that truncates the wal before the folder's
  position, a job already folded into `history.bolt` can recover both
  complete (from history) and live at an earlier state (from older wal
  records). A SIGKILL cannot produce this, and A4 test 2 does not check
  for it. Owner: 1f.4 (E2): decide what recovery does when history holds
  a key the replayed wal also holds live, and test it with damage that
  cuts the wal before the folded position.
  Done in 1f.4: decided that history outranks the damaged log, rather than
  refusing the store as corrupt, which spec A4 test 2 forbids (its random cut of
  the last wal file must recover; `TestStoreCrash` failed with
  `WR_TEST_STORE=all` when this was tried). Recovery drops a live entry whose
  spec, state and std records all precede its key's completion
  (`dropFoldedLive`, `store_records.go`, on every open, so the drop needs no
  record of its own): an archive follows its complete record with a delete or,
  keeping the job to run again, a state record. When the log's valid end is
  before F, `rewindFoldedTo` (`store_log.go`) also durably moves F back to the
  log's end (`historyBolt.rewind`), so writes after the reopen, which can land
  in a file of F's number again once a torn last file is removed, are folded
  rather than taken for folded; the log's end is never before the checkpoint's
  `walFrom` file, as the scan starts there, and a removed torn `walFrom` file
  ends the log at its start (review round 1, B2: it had read as offset zero
  of file zero, `errStoreCorrupt`). Spec Recovery step 4 says so.
  `TestLogStoreRecoverTornWalFromHeader` cuts a checkpoint's header-only
  `walFrom` file inside its header.
  `TestLogStoreRecoverWALCutBeforeFolded` cuts the file holding the completion
  after its header (the job complete, not live, F rewound and logged) and inside
  its header (the same, kept across reopens, F not rewound again, and a job
  completed after the reopen complete after another).

- [x] (from 1e.5 review) A last wal file whose header is full length but
  fails its CRC, with records after it, is taken as torn and removed with
  only a warning (`settleWALEnd`, `case limit < 0 && end == 0`, and
  `walHeader` in `jobqueue/store_recover.go`). Flipping one byte at
  offset 12 of an 8972-byte wal holding 50 acked adds, the reopen
  succeeded and recovered 0 of the 50. A crash cannot do this, since no
  record is written before its header is durable, so spec Recovery step
  4's "holds nothing durable" is wrong when bytes follow the header.
  Owner: 1f.4 (E2): with a red test first, make a whole-length header that
  fails its CRC with bytes after it `errStoreCorrupt` (restore from
  backup), count only a short or zero-filled header as torn, and amend
  Recovery step 4.
  Done in 1f.4: red first in `TestLogStoreRecoveryFileRules`
  (`store_log_test.go`). `checkTornHeader` (`store_recover.go`) takes a last
  file with no whole header as torn only if nothing but zeros follows a header
  frame's length; otherwise it is `errStoreCorrupt` (review round 1, N5: it had
  counted the header's own bytes too, unlike the spec). Spec Recovery step 4
  amended, and spec A4 test 2 and `damageCrashFile` (`store_crash_test.go`) now
  flip a byte only after the header frame, as a flip inside it is now
  corruption, as a flip of its length already was.

- [x] (from 1e.5 review round 3) Log-store methods other than
  `checkIfComplete` and `checkIfLive` that take keys through
  `parseLogKeys` (for example `retrieveCompleteJobsByKeys` in
  `jobqueue/store_log.go`) return an error for a malformed key, where
  bbolt returns no match. Also `checkIfComplete` lacks the
  `//nolint:nilerr` that `checkIfLive` carries on the same
  `return false, nil`; make the two match. Owner: 1f.11 (the switch):
  trace whether a client can pass these methods unchecked keys, and if so
  match bbolt with a test on both stores.
  Done in 1f.11: a client's keys reach only `checkIfLive`,
  `checkIfComplete`, `retrieveCompleteJobsByKeys` and `retrieveJobStd`,
  which all already give no match for a malformed key; `deleteLiveJobs`,
  `modifyLiveJobs`, `archiveCompletion` and the guard put-backs take keys
  of jobs the server holds. `TestStoreCheckIfComplete` now checks the other
  two on both stores. `checkIfComplete` cannot carry the `nolint`: `nilerr`
  does not flag its return, and `nolintlint` rejects the unused directive,
  so it carries `checkIfLive`'s comment without it.

- [x] (from 1f.1 review) `initDB`'s bbolt corrupt-restore path still
  removes with plain `os.Remove`: the temporary S3 download at `bkPath`
  (`jobqueue/db.go` line 1525) and `dbFile` before copying the backup over
  it (line 1543). Once `dbFile` or the backup can be a store directory,
  these fail on a non-empty directory. Owner: 1f.4 (E2): its rewrite of
  the restore path makes both removals recursive, covered by E3 tests 4
  and 5.
  Done in 1f.4: both are `os.RemoveAll`. The log store does not use `initDB`;
  its restore (`store_open.go`) removes `.restoring` and `.corrupt` recursively,
  covered by E3 tests 4 and 5 (`TestStoreRestoreRemoves`). For bbolt neither
  path can hold a directory (a directory at `dbFile` is `ErrDBUnreadable`), so
  no bbolt test can tell the two apart.

- [x] (from 1f.1 review round 3) The fake S3's `DownloadFile`
  (`jobqueue/store_wipe_test.go` line 176) differs from the real one,
  which is minio v7.3.0's `FGetObject` (muxfys v5.1.1 `s3.go` line 286).
  For a missing key the fake returns an error wrapping `os.ErrNotExist`;
  minio returns an `ErrorResponse` with code `NoSuchKey` from its
  `StatObject` (`api-get-object-file.go` line 66,
  `api-error-response.go` lines 154 to 160), which `errors.Is` does not
  match to `os.ErrNotExist`. The fake writes `dest` directly; minio first
  creates any missing parent directories of `dest` (lines 57 to 63, before
  the key is checked, so even a missing key leaves them), then stages the
  object in `dest`'s directory as
  `sha256hex(base(dest) + etag) + ".part.minio"` (line 72) and renames it
  to `dest` (line 143). On an error return it removes the part file (lines
  83 to 89), but a manager killed mid-download leaves it, and the next
  download of the same object appends to it (lines 75 and 99 to 100). E3
  test 5 ("no downloaded file remains anywhere") passes on the fake
  without covering these. Owner: 1f.4 (E2, E3 test 5): make the fake
  create parent directories and stage to a `.part.minio` file as minio
  does, return a `NoSuchKey`-coded `minio.ErrorResponse` for a missing
  key, and have restore handle both, removing any directories it caused
  to be created and any stale `.part.minio` beside the download.
  Done in 1f.4: the fake creates `dest`'s parents first, stages to the
  minio-named `.part.minio` file (appending to a stale one), renames it, removes
  it on a failed download, and returns a `NoSuchKey` `minio.ErrorResponse` for a
  missing key. Restore downloads only inside `.restoring`, which it removes on
  any error and open order step 2 removes before restoring, so parents and part
  files go with it; `TestStoreRestoreRemoves` and `TestStoreOpenRestoreS3` cover
  a stale part file, a failed download and a `NoSuchKey`.

- [x] (from 1f.1 review round 6) No test covers which S3 key `initDB`
  downloads from for a development manager with `forceBackups`: changing
  its `s3BackupLocation(dbBkFile, deployment)` to `internal.Production`
  survives, so such a manager could restore the production backup. The
  gap predates 1f.1, which only moved the code. Also, the dev-wipe tests'
  fake S3 holds keys only one level below the backup prefix
  (`key/parts/x`), so a recursion that stops below one nesting level
  survives. Owner: 1f.4 (E2): when restore moves onto `backupTarget`,
  assert a development restore reads the `.development` key, and add a
  deeper key such as `key/a/b/c` to the wipe test's objects.
  Done in 1f.4: `TestStoreOpenRestoreS3` requires a development manager with
  `forceBackups` to download only the `.development` key's objects (and one
  without to not reach S3), and the wipe test's objects include `key/a/b/c`.
  `initDB`'s own S3 download stays covered only for production, as the log
  store's restore is the path that replaces it.

- [x] (from 1f.2) E1 says a corrupt source is restored as E2 order step 8,
  with today's "corrupt (?) db file" message. 1f.2 stops short of the
  restore, which 1f.4 builds: `convertBoltDB` (`store_convert.go`) renames
  a corrupt bbolt file back to `dbFile` if step 3 moved it, removes
  `.converting`, and returns an error wrapping `errStoreCorrupt` with the
  cause. Only an error or panic of bbolt's reading the source counts: step
  0's `openBoltSource` and `boltSourceSchema`, and step 4's reads through
  `sourceBucket`, `eachSource` (with `sourceMove`) and `sourceGet`. Step 4
  reads `jobslive` and `jobrunstate` again through `eachLiveJobTx`, which is
  unguarded, so `countJobs` walks both through `eachSource` first, in the
  same transaction. `TestStoreConvert` and `TestStoreConvertPanickingSource`
  cover the rename-back, a corrupt meta pair from step 0, a zeroed branch
  page, stdout bucket root and run-state bucket root in step 4, and a
  claimed error (`ErrDBLocked`) before and after step 3, neither of which
  renames the bbolt file back.
  These failures do not wrap `errStoreCorrupt`, and 1f.4 must not restore
  on them:
  - A record bbolt reads that the converter cannot (an undecodable live or
    complete job, a non-job key in `jobslive` or `jobscomplete`, a limit
    under 8 bytes) wraps `errBoltUnconvertible`. The bbolt file is renamed
    back and `.converting` removed, as for a corrupt source.
  - A `SOURCE` naming no pre name of `dbFile` wraps `errBadConvertSource`,
    and nothing is changed.
  - Any other failure (a write error on the new store, a cancelled
    context, a panic in the converter's own code, wrapping
    `errConvertPanicked`) leaves `.converting` and `SOURCE` for the next
    start to resume.
  Done in 1f.4: `openLogStoreAt` (`store_open.go`) restores only on
  `errStoreCorrupt`. `TestStoreOpenRestoreBoltDBFile` covers E2 tests 11 to 13
  and, with a backup present, an unconvertible file, a bad `SOURCE` and a
  resumable failure (which leaves no `dbFile`) restoring nothing.

  `TestStoreConvert` covers each, including a crash between the rename-back
  and the removal and a resumed conversion failing the same way again.
  Owner: 1f.4 (E2 tests 11 to 13): route only an `errStoreCorrupt` from the
  conversion to restore with today's message, and with no backup return
  the error, as E2 order step 8 says. Return the other three errors with
  `dbFile` untouched, and add a test that a backup present beside an
  unconvertible bbolt file, a bad `SOURCE` and a resumable failure is not
  restored from.

  Decision (orchestrator ruling for the owner, 1f.2 review round 1): an
  undecodable live record or a non-job key is not a corrupt source. bbolt
  reads such a file without error, and today's bbolt start fails on an
  undecodable live job and leaves the file alone, so the conversion does
  the same rather than restoring over it and deleting the only copy. An
  undecodable complete record fails the same way rather than being copied
  as it is, as compaction copies it: E1 drops every complete record's std,
  which needs it decoded. This is stricter than bbolt's start, which never
  decodes complete records; the owner may prefer copying it as it is.

- [x] (from 1f.2 review round 4) No Phase 1 code reads
  `checkpointHeader.histFrom`: it is only written, by the checkpoint
  writer (`store_checkpoint.go`) and by E1 step 4's converted checkpoint
  (`store_convert.go`), so a mutant writing the converted checkpoint's
  `histFrom` as zero survives. Owner: 1f.5 (E4), its first reader: assert
  that a converted store's checkpoint has `histFrom` at
  `(convertWalFrom, 0)`, or that a backup tick ships the converted store's
  checkpoint.
  Done in 1f.5: a backup tick reads a checkpoint's `histFrom` to decide
  whether to ship it (`shipNewCheckpoint`, `store_backup_tick.go`), and
  `TestLogStoreIncrementalBackupOfConverted` asserts that a converted store's
  checkpoint has `histFrom` at `(convertWalFrom, 0)` and that its first tick
  ships that checkpoint.

- [x] (from 1f.2 review round 4) No test puts a regular file that is not
  bbolt at `dbFile`, so a `hasBoltMagic` (`store_convert.go`) that never
  compares the magic survives: it takes any file of 20 bytes or more for
  bbolt, and the conversion then fails wrapping `errStoreCorrupt` instead
  of the open failing on `VERSION: not a directory`. Neither loses data.
  Also, `hasBoltMagic` treats any read error, an `EIO` included, as "not
  bbolt" rather than returning `ErrDBUnreadable`. Owner: 1f.4 (E2, which
  owns how anything else at `dbFile` is classified): test that a ustar tar
  and a garbage regular file at `dbFile` are not taken for bbolt, and
  decide whether a read error there is `ErrDBUnreadable`.
  Done in 1f.4: a tar at `dbFile` is restored from itself (E2 test 3, with a
  different backup present), and 4KiB of random bytes is restored as
  unrecognised, not as a corrupt bbolt source (the message says so). Decided: a
  read error there that `openErrorThatIsNotCorruption` claims, such as `EIO`, is
  `ErrDBUnreadable` (`hasBoltMagic` and `hasTarMagic` read through
  `readFileAt`); a test reads `/proc/self/mem` through a symlink at `dbFile` and
  requires `ErrDBUnreadable` with nothing restored.

- [x] (from 1f.2 review round 5) No test makes `abandon`
  (`store_convert.go`) fail to remove `.converting`, so a mutant that
  ignores the `os.RemoveAll` error survives. In that double fault (a
  corrupt source whose `.converting` cannot be removed) the mutant returns
  the error wrapping `errStoreCorrupt` while `SOURCE` remains, where the
  code returns the cause joined with the removal error. Once 1f.4 restores
  on `errStoreCorrupt`, the mutant's next start would resume on a `SOURCE`
  whose pre file the restore had replaced, and stay stuck there, though no
  data is lost. Owner: 1f.4 (E2, which routes `errStoreCorrupt` to
  restore): decide what this double fault returns, then test it by making
  `.converting` unremovable (for example mode 0500) before a corrupt-source
  abandon, asserting the error does not wrap `errStoreCorrupt` and
  `SOURCE` is kept, or whatever 1f.4 rules.
  Done in 1f.4: decided to keep what it returns: the cause joined with the
  removal error, not wrapping `errStoreCorrupt`, so nothing is restored and
  `SOURCE` stays (spec E2). A leaf of `TestStoreOpenRestoreBoltDBFile` makes
  `.converting` mode 0500 at `convertAtRestored` and asserts that, then that the
  next open, once it can be removed, restores.

- [x] (from 1f.2 review round 6) `hasBoltMagic` (`store_convert.go`)
  checks only meta page 0's magic, but bbolt falls back to meta page 1: a
  probe zeroed page 0 of a bbolt file, which bbolt still opens (read-only
  and through the bbolt store), while `isBoltFile` says false and the log
  store's start fails on `VERSION: not a directory`, leaving the file
  untouched. No data is lost in 1f.2, but under E2 step 8 ("unrecognised"
  restores from backup) 1f.4 would replace a bbolt file bbolt can open.
  Owner: 1f.4, with the round 4 `hasBoltMagic` entry above: when meta 0's
  magic is missing, also check meta 1 at the OS page size, reword E2 step
  6's "bbolt (meta magic)" to cover either meta page, and test that a bbolt
  file with page 0 zeroed and a backup present converts, or at least is not
  restored over.
  Done in 1f.4: `hasBoltMagic` also accepts a second meta page holding the magic
  and its own page size at a page size bbolt tries (1KiB to 16MiB below the
  file's end); spec E2 step 6 and "Location, lock, ..." say either meta page. A
  leaf of `TestStoreOpenRestoreBoltDBFile` zeroes page 0 and requires the file
  converted, not restored over.

- [x] (from 1f.3) `rdrCrash` (`jobqueue/running_dependent_rerun_test.go`)
  restarts a manager from a `BackupDB` image written to `dbFile`, which on
  the log store is now a self-contained tar that only E2 restores, so the
  crash leaf of `TestRunningDependentRerunArchiveRaces`
  (`jobqueue/running_dependent_archive_test.go`, "a mark left in its stored
  record once it is not running is not acted on after a crash") still runs
  on bbolt only. Owner: 1f.4 (E2 test 3): run that leaf on every store
  kind, making `rdrSetStoredMark` work on the log store if it does not.
  Done in 1f.4: `rdrCrash` removes the db file (a directory on the log store)
  before writing its crash image, which the restart restores (E2 step 5); the
  crash leaf runs on both kinds. `rdrSetStoredMark` needed no change.

- [x] (from 1f.3 review round 1) `historyBolt.backup`
  (`store_history_bolt.go`) holds one `history.bolt` read transaction
  while `tx.WriteTo` copies the whole file, multi-GB at prod scale, as
  spec E5 requires. A fold commit that needs a bbolt remap meanwhile waits
  for that transaction, and since bbolt's mmap lock is an `RWMutex`, every
  new `history.bolt` reader queues behind the commit until the copy ends:
  the scheduling cycle's synchronous `refreshReqGroupRecs`
  (`server.go` ~6817) and status and REST history reads. A remap happens
  only at mmap growth steps (1GB once large), so the stall is rare and
  smaller than bbolt's whole-DB version of it. E4's 30s ticks copy
  `history.bolt` whole under the same kind of transaction. Owner: 1f.5
  (E4): measure the stall, and bound it if it matters; the phase 1 gate's
  NFS targets will observe it too.
  Done in 1f.5: measured and bounded. On `/nfs/hgi` (the prod NFS), a paced
  copy of a 4.1GB `history.bolt` held its read transaction for 23-25s; with
  bbolt's default mapping a commit growing the file past it waited 23s and
  history reads 21s, the rest of the copy. `openHistoryBolt` now maps
  `history.bolt` with `managerInitialMmapSize`'s headroom, as
  `openManagerBolt` maps bbolt, falling back to the default under a low
  `RLIMIT_AS`; there the same reads took at most 11ms, so a remap waits for
  a copy only once `history.bolt` has doubled in size since the store
  opened. (The growing commit wrote 300MB and still took 22s, its own write
  and sync contending with the copy's on NFS, not a lock wait.)
  `TestHistoryBoltBackupRemap` holds a tick's copy of `history.bolt` and
  requires a commit growing it past the default mapping, and a read after
  it, to finish during the copy. Spec "Location, lock, ..." says so.

- [x] (from 1f.3 review round 1) `Server.handleBackup`
  (`serverCLI.go`) buffers the whole backup in a `bytes.Buffer` and sends
  it as one response: multi-GB of manager memory at prod scale, held while
  the log store's `backup` holds `ckptMu`. bbolt's backup did the same, so
  this is not a regression. The owner ruled on 2026-11-07
  (delivery-queue row 25) that it must stream. Owner: 1f.12: stream the
  backup to the client in chunks, so the manager never holds the whole
  backup in memory.
  Done in 1f.12: `handleBackup` is replaced by `handleBackupChunk` and
  `backupStreams` (`backup_stream.go`): the store's `backup(w)` writes to a
  pipe and `Client.BackupDB` fetches it a chunk (4MiB) per request, with an
  idle timeout, a cap of 4 at once and an abort on manager stop. Tested in
  `TestClientBackupDBStreams` (live heap growth under half a 64MiB+
  backup), `TestBackupStreamLifecycle` and
  `TestBackupStreamStopWithQueuedBackup`.

- [x] (from 1f.3 review round 3) No test races a backup's start against
  `close`, so a `startBackup` (`store_backup.go`) that joins
  `s.backups` without holding `closeMu` survives: a backup starting as
  close reaches `backups.Wait` could then read files close is removing.
  Also, the close-during-backup leaf in `store_backup_test.go` waits for
  `ckptExited` in its hook, so it depends on close stopping the
  checkpointer before it waits for backups; a close that waits first is
  not a defect but fails that leaf after a one-minute timeout. Owner: 1f.5
  (E4, whose final tick changes the same close path): add a leaf that
  races backup starts against close under `-race`, and loosen the leaf's
  coupling if 1f.5 reorders close.
  Done in 1f.5: a leaf of `TestLogStoreSelfContainedBackup` has 4 goroutines
  start backups until one fails while the store closes, requiring each to
  succeed or fail with `errDBClosed` and close to succeed; under `-race` a
  `startBackup` that joins `s.backups` without `closeMu` fails it (the
  `WaitGroup` reuse check). Close still stops the checkpointer before it
  waits for backups: E4's final tick (`finishBackups`) runs between the two,
  so the close-during-backup leaf's coupling is unchanged.

- [x] (from 1f.4) Restore (`restoreLogStore`, `jobqueue/store_open.go`) copies a
  store backup's files as they are, and lists S3 objects under the backup's
  prefix recursively, keeping their relative paths. It does not yet rebuild a
  wal file from E4's parts (`NNNNNNNN.wal.OOOOOOOOOOOOOOOO`), concatenating them
  in offset order and stopping at the first gap, as spec "Location, lock, ..."
  says restore does, since no backup writes parts until E4. Owner: 1f.5 (E4,
  whose test 7 restores a backup of parts): add that step to restore's fill of
  `.restoring`, before recovery.
  Done in 1f.5: `copyStoreBackup` ends with `assembleWALParts`, which
  concatenates each wal file's parts in offset order, after any whole wal
  file of that number, stopping at the first gap, then removes the parts.
  E4 test 7 (`TestLogStoreIncrementalBackup`) restores a backup of 3 parts,
  and of 2 with the last deleted.

- [x] (from 1f.4 review round 1) Spec E4's backup invariant assumes the
  folded position F only advances, but since 1f.4 recovery can move it back
  (`rewindFoldedTo`, `jobqueue/store_log.go`) when damage leaves the log's
  end before it, and a last wal file removed as torn has its number reused
  by the next writer (pre-existing). E4's per-file shipped offsets ("no
  byte shipped twice") and its deletion of parts could then splice the old
  and new content of one file number into one backup. Owner: 1f.5 (E4):
  reset or verify the shipped offsets after a recovery that moved F back or
  removed a torn file, and test it: ship parts of file n, damage the store
  and reopen so n is reused, tick, restore, and compare.
  Done in 1f.5: before it truncates a wal file, or removes one as torn,
  recovery notes the end it leaves it at (0 for torn) in the store
  directory's `backup-cuts` file, durably (`noteRecoveryCut`), so a crash
  before the next tick loses no cut. A store's first tick deletes the
  backup's parts of a truncated file after that end, shipping again, under
  its own name, the local bytes of a part that spans it; for a torn file it
  deletes every part but the first, then replaces that with the reused
  file's durable header in one put (`matchRecoveryCuts`), so a reused file
  number starts afresh in the backup and a crash never leaves the backup
  without it; the tick ships the file's records only after `history.bolt`,
  so a backup whose old `history.bolt` folded into the old file never takes
  the new file's records as folded. It fsyncs the backup directory, then
  deletes `backup-cuts`.
  A cut of a file the store has since deleted (below its first local wal
  file) is skipped, as the backup's parts of it are its own consistent
  copy. A moved-back F needs nothing more: the first tick of each
  store ships `history.bolt` whatever its folded position. The leaves of
  `TestLogStoreIncrementalBackupAfterRecoveryCut` ship parts of the last wal
  file n, damage it (header torn and the rest zeroed, so n is removed and
  reused; or a record flipped, so n is truncated), reopen, tick, restore,
  and compare the live jobs with the store's; one more has the run that
  reuses n end before its first tick, and another has an open die once it
  has removed a torn `walFrom` file, each followed by a run whose tick must
  succeed and leave a backup restoring to the store. Review round 2 added
  leaves for a crash at every op of the first tick after a torn `walFrom`,
  a cut on a file a run without backups deleted, a torn cut followed by a
  truncation of the reused file, `backup-cuts` consumed once, the backup
  sync before it is deleted, and an unreadable `backup-cuts`. Review round
  3 added leaves for a crash at every op of the first tick after a torn
  file the backup's `history.bolt` folded into (every job the backup held
  stays live or complete), after a torn `walFrom` sealed by a run that
  crashed before its first tick, and after an open that died once it had
  truncated a wal file (`logWALTruncatedHook`; `backup-cuts` holds the cut),
  and pinned that the deletes come before the put of the first part.

- [x] (from 1f.4 review round 1) The live entries recovery drops
  (`dropFoldedLive`, `jobqueue/store_records.go`) are not persisted: the
  checkpoint merge does not drop them, so they ride along in every later
  checkpoint and backup and are dropped again at each open. That is
  harmless, but they never go. Owner: 2d (E6 compact, item 2d.2): have
  compact, or the checkpoint merge, drop them durably, and test that a
  dropped entry is in no checkpoint after it.
  Resolved 2026-11-29 in 2d.2: recovery notes the keys it drops
  (`logStore.droppedLive`), and each checkpoint merge drops those it still
  holds with no record as late as their key's completion
  (`checkpointMerge.dropFoldedLive`), so every checkpoint, compaction's
  included, leaves them out (spec "Checkpoints", amended). Only those keys,
  as at a cut an entry whose delete or rerun record is after the cut looks
  the same. `TestLogStoreRecoverWALCutBeforeFolded` requires two
  checkpoints after the dropping reopen to hold no live record of the job
  (red before: the checkpoint held its spec), and one after the job is
  added again to hold it live (kills a merge dropping every listed key).

- [x] (from 1f.4 review round 2) If the checkpoint's `walFrom` file is
  removed as a last file with a torn header (`settleWALEnd`,
  `jobqueue/store_recover.go`) and the manager dies before the writer
  creates a new file of that number, the next open fails in
  `walFilesFrom` with "the checkpoint's walFrom, is missing", which is
  `errStoreCorrupt`, so a good store is restored over from backup. Only
  damage, not a crash, can tear `walFrom`'s header, since Rotate makes the
  new file durable before a checkpoint names it, so this is unlikely; it
  predates 1f.4 and was found by reading the code, not probed. Owner: 1f.5
  (recovery owner for E4): make the open after such a removal recreate
  the `walFrom` file, or accept a missing `walFrom` when F is at its start,
  and test it by cutting `walFrom` inside its header, reopening, closing
  before any write, and reopening again.
  Done in 1f.5: the second, made safe by ordering. Recovery removes a torn
  last file only after it has moved F back (`replayFromCheckpoint`), and an
  open that finds the checkpoint's `walFrom` missing with no wal file from
  it on and F at its start takes the log as ending there, logging
  `walFromAbsentLogMsg`, so the writer makes the file again (spec
  "Recovery", step 4). `TestLogStoreTornWALFromReopen` cuts `walFrom` inside
  its header, fails the reopen as soon as recovery has removed it
  (`logTornRemovedHook`), and reopens.

- [x] (from 1f.4 review round 4) `extractTar` (`store_open.go`) lets a
  member named `.` past its name check, which is then refused as "holds
  "." more than once", the wrong reason; a member named `..` is refused
  with a bare `path escapes from parent` not wrapped in
  `errNotSelfContainedBackup`. Both are refused before `dbFile` is
  touched, so no data is at risk. Owner: 1f.7 (E7, which next reads
  self-contained files): reject `.` and `..` in the name check with
  `errNotSelfContainedBackup`, and test both.
  Done in 1f.7: `isBackupMember` refuses both names, and
  `TestStoreOpenRestore` opens a tar holding each, requiring
  `errNotSelfContainedBackup` and an error ending `holds "<name>"`.

- [x] (from 1f.5) An incremental backup cannot tell that a backup at
  `dbBkFile` was made from another store's files when their wal file
  numbers overlap. The first tick refuses (`errBackupAhead`) a backup
  holding a checkpoint after the store's newest or parts of a wal file the
  store has not reached, but a store restored from an older self-contained
  file while `dbBkFile` holds a newer incremental backup of the same store
  can pass that check, and the tick then ships its own files over the
  backup's, splicing the parts of a wal file number both have. No test
  reaches this; it was found by reading the code. Owner: 2c.1 (E4 final
  form): give each store an identity, written in its `VERSION` when it is
  created and shipped with it, and refuse a backup whose identity differs,
  then test a restore from an older self-contained file beside a newer
  incremental backup.
  Resolved 2026-11-29 in 2c.1, with the identity in a file of its own,
  `IDENTITY`, not in `VERSION`, which a backup gets last: a store
  directory holds 16 random bytes in hex, written by the first open that
  finds none (a new, converted or pre-identity store, or one restored from
  a self-contained backup or a bbolt file, neither of which holds it); a
  restore from an incremental backup copies the backup's. A store's first
  tick ships its `IDENTITY` to a backup holding none before anything else.
  A backup naming another store, once the `errBackupAhead` checks pass, is
  deleted, `VERSION` first and durably, then made again as a first backup
  with the store's `IDENTITY`; one holding what the store has not reached
  is still refused. Refusing every other identity was rejected: a cloud
  teardown and a start from a `backup -p` file restore from a
  self-contained file, so backups would stop until an operator moved the
  backup aside (spec "Location, lock, ...", "Store identity"; E4 test 15).
  `TestLogStoreIncrementalBackupIdentity` restores from an older
  self-contained file beside a newer backup whose sealed segment holds 10
  completions the restored store never made; without the identity check
  the restored backup holds those 10.

- [x] (from 1f.5 review round 5) No real-process crash test covers
  incremental backup. `TestStoreCrash` opens its stores as a restarting
  development manager does (`openCrashStore`, `store_crash_test.go`), with
  no periodic ticks and no `forceBackups`, so its rounds make no backup
  tick and `WR_CRASHTEST_ROUNDS` does not exercise E4. E4's crash coverage
  comes only from the simulated crashes of the failing `recordingTarget`
  in `store_backup_tick_test.go`. Owner: 1f.10 (C5 recovery clauses with
  backup): give `TestStoreCrash` a mode that opens production-like stores
  with periodic ticks to a backup directory, kills the child mid-tick, and
  requires the backup to either refuse to restore, saying to move it
  aside, or restore every job the child acknowledged before its last
  completed tick.
  Done in 1f.10: `TestStoreCrash` has a backup round for the log store
  (`crashWrapBackup`, run for `WR_CRASHTEST_ROUNDS` rounds like the
  others). Its child opens the store as a production manager, with a
  backup tick every 100ms and a checkpoint every 700ms (in 64KiB wal
  files in even rounds), writes a `#tick` line to its ack file as each
  tick starts, and kills itself with SIGKILL at a random kill point
  (`crashKillTarget`: before, inside or after a put, remove or sync) of a
  tick after a random 1.5-4.5s.
  The parent requires the backup to refuse to restore, saying to move it
  aside, or to restore every ack made before the start of the last tick
  known to have completed (`advanceCrashGuarantee`, `checkCrashBackup`),
  and a copy of the store to recover every ack; the store itself goes on
  to the next round's child.

- [x] (from 1f.5 review round 7) Mutant E12, `wholeFrom`
  (`store_backup_tick.go`) without `!b.holdsPartsBefore(first)`, is
  equivalent only in Phase 1. `shipVersion` runs only after
  `dropUnneededParts` succeeded in the same tick, and that deletes every
  part below min(C.walFrom, F_b.file); in Phase 1, F_b.file >=
  C.histFrom.file >= C.walFrom >= first, so no part before `first` is left
  for the guard to see. Phase 2 breaks that chain, since `histFrom` may
  precede the cut. Separately, a store whose ticks never run (no backup, or
  a development store without `forceBackups`) never consumes its
  `backup-cuts` file, so recovery's cuts only accumulate there, one line
  per wal file cut. That is harmless: a later backup's first tick honours
  the old cuts, which is conservative, and the `.restoring` restore path
  needs the notes. Owner: 2c.1 (E4 final form, which replaces the
  `history.bolt` step): re-check mutant E12 against the final store, and
  keep the guard, with a test that kills the mutant, if Phase 2 lets a
  part before `first` survive `dropUnneededParts`. Round 8's mutant N03,
  `neededFrom` (`store_backup_tick.go`) taking only the backup's newest
  checkpoint and not min(it, F_b.file), is likewise equivalent only in
  Phase 1. `cutAndFold` folds every record before the cut, so a shipped
  checkpoint C has `histFrom` at or past the end of wal file `walFrom`-1,
  and F_b >= `histFrom`; any file below both F_b.file and `walFrom` is
  then wholly folded and unneeded. Phase 2's `histFrom` may precede the
  cut, so 2c.1 must re-check N03 too, and add a test that kills it if it
  is no longer equivalent.
  Re-checked 2026-11-29 in 2c.1. N03 is no longer a mutant: since
  678f1274 and 2b.2b a checkpoint carries its fold backlog from `histFrom`,
  so the backup needs no wal file below its checkpoint's `walFrom`, and
  `neededFrom` is that alone, as spec E4 step 3 says. E12 is still
  equivalent: `neededFrom` is the backup's newest checkpoint once
  `histShipped`, which the tick's history step sets before `shipVersion`
  runs, and `dropUnneededParts` has then deleted every part below it, so
  `newestCheckpoint() >= first` leaves no part below `first` for the guard
  to see; `wipeOtherStoresBackup` clears `histShipped` but the same tick's
  history step sets it again. The mutant ran green through every
  incremental backup, self-contained backup, restore, open and crash test
  (`TestLogStoreIncrementalBackup|TestLogStoreSelfContainedBackup|`
  `TestStoreOpen|TestLogStoreRestore|TestStoreCrash`), as the argument
  says. The guard is kept, as it costs nothing and states the spec's
  condition.

- [x] (from 1f.5 review round 11) An S3 backup stages each object it ships
  in the store directory before uploading it whole (`s3Target.put`,
  `store_backup.go`), `history.bolt` included, so a tick shipping a
  multi-GB `history.bolt` to S3 briefly doubles the store's local disk
  use. That is accepted Phase 1 design, as spec E4 says and as bbolt's S3
  backup went through a local cache. Owner: 2c.1 (E4 final form, where
  sealed `.hist` segments, each shipped once, replace whole `history.bolt`
  shipping): check that a stage is then at most one segment, and say so in
  spec E4.
  Checked 2026-11-29 in 2c.1: `s3Target.put` stages one file at a time
  under one name, removed after each upload, so a stage is the largest
  file one put ships: a sealed segment (records at most about
  `histSegmentBytes`, 256MiB, before compression), a checkpoint, the wal
  bytes a tick ships of one file, `IDENTITY` or `VERSION`. A converted
  store's first tick still stages its whole `history.bolt` until 2d.1
  converts into segments. Spec E4 ("Location, lock, ...") now says so.

- [x] (from 1f.5 review round 12) Three small backup-tick gaps, each
  non-blocking. First, `backupContinued` (`store_backup_tick.go`) follows
  spec E4's literal wording, so when the wal file just before the first
  local one is spent, the first file's header names the file before that
  and a backup that does continue is judged not continued: the next run's
  first tick logs "started again", removes `VERSION` and re-ships
  everything (probe in the review's `zz_rev12_spentcontinue_test.go`:
  tick, spend file 2, add, tick, checkpoint, crash-close, reopen, tick).
  The backup still restores, but if that tick keeps failing after shipping
  `history.bolt`, restore refuses it until a tick succeeds. Second, mutant
  W51 (`shipSealed` calling `markDone` only when `end > 0`) survives: a
  spent file would then be kept locally forever. Third,
  `forgetRecoveryCuts` clears the in-memory cuts before `syncDir`, so if
  that directory fsync fails, every retried tick in that run fails with
  `errBackupAhead`, until a restart. Owner: 1f.10 (C5 recovery clauses
  with backup): count a backup as continued when it holds the named file
  ending at the header's `prevEnd` and holds every file between as an
  empty part, and say so in spec E4; make the spent-file leaf require the
  spent file deleted locally after a checkpoint past it and another tick;
  clear the cuts only after `syncDir` succeeds.
  Done in 1f.10: `backupContinued` now accepts a backup holding the file
  first's header names, ending at its `prevEnd`, and each file between as
  an empty part (spec E4 says so), proved by
  `TestLogStoreIncrementalBackupOfSpentWALFile`'s leaves on a spent file
  just before the first local one, with and without its empty part in the
  backup; that test's first leaf now requires the spent file deleted
  locally after a checkpoint past it and another tick (kills W51); and
  `forgetRecoveryCuts` clears the cuts only after `syncDir` succeeds,
  proved by `TestLogStoreIncrementalBackupAfterRecoveryCut`'s leaf whose
  first tick fails that directory fsync.

- [x] (from 1f.6 review round 2) When the database's directory cannot be
  written, `wr manager compact` now fails taking the store lock with the
  lock's manager-start wording, "could not open the database file <db>
  (open <db>.lock: permission denied); ... start wr again", where develop
  said "open <db>.compact-NNN: permission denied". Both exit 1 and leave
  the database untouched, but "start wr again" is the wrong advice for a
  compact. Separately, no test proves that compaction returns the error
  and removes its temp file when the final `os.Rename` in
  `compactBoltDBFile` fails (pre-existing on develop). Owner: 2d.2 (E6
  compact on the store directory): word the lock failure for compact, and
  test the rename-failure path with an injected fault.
  Resolved 2026-11-29 in 2d.2: compact takes the lock with
  `takeStoreLock`, whose errors are the lock file's open or flock's own, so
  an unwritable directory fails with "open <db>.lock: permission denied"
  (`TestStoreCompact`, red before with the manager-start wording).
  `compactBoltDBFile` is no longer compact's path (a bbolt file is
  converted, then the store compacted, and F5 deletes it), so the rename
  tested is the merge's: `logCompactHook` at `compactAtRename` fails it,
  and `TestStoreCompactDirectory` requires the error returned, the merged
  segment's `.hist.tmp` removed, the inputs kept and every answer
  unchanged.

- [x] (from 1f.7) E7 test 6 is proved in two halves, since a manager that
  `cmd` starts opens bbolt until 1f.11 makes the log store the default, so
  `cmd` tests can neither make a store directory nor start a remote
  manager on one. `TestCloudDeployUploadsLocalDB` (`cmd/cloud_test.go`)
  proves the upload step sends the file `exportStore` wrote of the
  store directory to `.wr_<deployment>/db`; `TestExportStore`
  (`jobqueue/store_export_test.go`) proves that `ExportStore`'s file at a
  fresh production deployment's `.wr_production/db` is restored there on
  the first start with E2 test 3's message and the source's live and
  complete jobs. Owner: 1f.11 (the switch): make the `cmd` leaf end to end,
  with the real `jobqueue.ExportStore` of a store a `cmd` manager made and
  a fresh `cmd` manager started on the uploaded file.
  Done in 1f.11: `TestCloudDeployCarriesStoreToRemote` (`cmd/cloud_test.go`)
  starts a manager, adds and archives jobs, stops it, runs the upload step
  with the real `ExportStore`, and starts a fresh production manager on the
  uploaded file, which reports E2 test 3's message and has the same live
  and complete jobs.

- [x] (from 1f.7 review round 1) A deploy killed while `uploadLocalDB`
  (`cmd/cloud.go`) exports a store directory leaves its temporary
  `<db>.export-*` file beside the db, which nothing removes and which can
  be as large as the store. Not reachable from `cmd` until 1f.11 makes the
  log store the default. Removing stale ones at the next deploy would also
  remove a concurrent deploy's file in progress. Owner: 1f.11 (the switch,
  which makes this path live): choose a cleanup that cannot remove a
  running deploy's file, and test it.
  Done in 1f.11: `createExportFile` takes an exclusive flock on the export
  file, which `uploadLocalDB` holds until the file is uploaded and removed
  and the kernel releases if the deploy dies, and `uploadLocalDB` first
  removes, with `removeStaleExports`, each `<db>.export-*` file whose lock
  it can take. Tested in `TestCloudDeployUploadsLocalDB` with a killed
  deploy's file, one a running deploy holds, and another deploy's cleanup
  run during this one's upload.

- [x] (from 1f.7 review round 2) A teardown killed between `syncLocalDB`'s
  two renames (`cmd/cloud.go`, store directory case only) leaves no db,
  the store directory at `<db>.old` and the remote's database at
  `<db>.sync`. Nothing is lost on disk, but the next local manager start
  silently creates an empty store or restores the older `db_bk`, and a
  later deploy and teardown would remove `<db>.old` and replace
  `<db>.sync`. The window is microseconds wide and not reachable from
  `cmd` until 1f.11 makes the log store the default. Owner: 1f.11 (the
  switch, which makes this path live): add an E2-style open step that,
  when db is missing and `<db>.sync` or `<db>.old` exists, recovers
  `<db>.sync` to db (or refuses to start rather than create an empty
  store), and test it.
  Done in 1f.11: E2 order step 2 (`undoRestoreLeftovers`) now renames
  `<db>.sync` to db, durably, when db and `.corrupt` are missing;
  `BackupDB` only ever renames a whole backup to that name, and the next
  steps open it as a self-contained file or bbolt. `<db>.old` is left. Spec
  E2 step 2 and E7 amended; tested in `TestStoreOpenRestore`.

- [x] (from 1f.8 review round 2) Nothing checks that `openStoppedStore`
  (`store_export.go`) holds the store lock for the whole of a `ReadStore`
  or `ExportStore`: mutant J16, which releases the lock straight after
  taking it, survives the suite. In Phase 1 `history.bolt`'s own lock
  still blocks a second opener, but Phase 2 removes `history.bolt`.
  Mutants J12 and J13b (a history decode error or a `liveJobs` error
  swallowed by `ReadStore`) also survive, though both need a store that
  breaks after a successful recovery. Owner: 1f.10: add a leaf whose `fn`
  (and an `ExportStore` writer) calls `lockStore` with
  `shortenDBOpenTimeout` and requires `ErrDBLocked`, and cover J12 and
  J13b if a seam makes it cheap.
  Done in 1f.10: `TestReadStore` and `TestExportStore` each have a leaf
  taking the lock from `fn` (for a live and a complete job) or from the
  writer's first write, requiring `ErrDBLocked` (kills J16); and
  `TestReadStore` reads a stopped store whose completions are unfolded
  (the folder paused) after flipping a byte of a completion's record or
  of the live job's spec record, requiring `readJobs` to fail (kills J12
  and J13b).

- [ ] (from 1f.11) The log store decodes each history entry still in its
  overlay (archived but not yet folded) in full on the status and control
  paths (`historyRead.offerArchived`, `addOverlayStatus`), where a folded
  entry is read for its facets alone. `TestReliable4StatusLimitPushdown`
  saw a `wr status` limit of 1 decode all 5,001 archived jobs of a history
  seeded and not yet folded (1 once folded). The folder runs every second,
  so the overlay is small in steady state, but after a start with a large
  unfolded wal backlog these paths cost O(backlog) until it is folded.
  1f.11 has `seedArchivedJobs` fold, as the seeded history stands for an
  old one. With it, no test reads `archivedDecodeCount` on an unfolded
  history, so nothing covers the count the overlay branch of
  `historyRead.job` (`store_history_bolt.go`) adds: a mutant dropping it
  survives every decode-count test. Owner: 2b (D3 history queries): read an
  overlay entry's facets without a full decode, with a test on an unfolded
  history that asserts `archivedDecodeCount`, so it also covers that
  branch. Until then the phase 1 gate's crash soak (1g.3) records
  `wr status -l 1`'s latency just after each injected restart.
  1g.3 recorded it ([results/phase1-gate-1g3.md](../results/phase1-gate-1g3.md)):
  at most 23MB of wal was unfolded at a start, and the history-path query
  was slow for another reason (the 1g.3 entry below).

- [x] (from 1f.11) `wr manager compact`'s help (`cmd/manager.go`) still
  says a database made by wr 0.37.2 or earlier must be compacted once
  before the manager will start on it. With the log store the default, a
  manager start converts such a bbolt file instead (spec E1 accepts schema
  0, dropping the std of complete jobs), so the help, and
  `TestManagerCompactHelpSaysCompactIsRequired`, are out of date. Owner:
  2d.2 (E6 compact on the store directory): reword the help for the log
  store.
  Resolved 2026-11-29 in 2d.2: the help describes compacting the store
  directory, and that an older BoltDB file is converted first, keeping it
  at its `.bolt-pre-<version>` name, without the 0.37.0 to 0.37.2 output;
  `TestManagerCompactHelpSaysAnOldDatabaseIsConverted` replaces the old
  test.

- [x] (from 1f.11 review round 3) A deploy run after a teardown killed
  between `syncLocalDB`'s renames, with no local manager start in between,
  still loses the remote's data. The killed teardown leaves no db, the
  store directory at `<db>.old` and the remote's database at `<db>.sync`;
  `bootstrapDBBackupLocation` (`cmd/cloud.go`) sees no db and deploys an
  empty remote, and the next teardown's `syncLocalDB` overwrites
  `<db>.sync` with that empty remote's database. 1f.11 fixed the local
  manager start path only. The window is microseconds wide. Owner: 1f.12
  (next item touching the backup path in `cmd`): before deploy decides
  there is no local db, put `<db>.sync` back the way E2 step 2 does (or
  refuse to deploy while `<db>.sync` exists without a db), and add a leaf
  to the cloud tests.
  Done in 1f.12: `bootstrapDBBackupLocation` first calls the new
  `jobqueue.PutBackSetAsideDB` (E2 step 2's put-back of `.corrupt`, else
  `.sync`, which `undoRestoreLeftovers` now calls too). Spec E7 test 7;
  tested in `TestCloudDeployUploadsLocalDB`.

- [x] (from 1f.12 review round 1) `TestLogStoreCheckpointCloseStopsMerge`
  failed once in a long full-package `go test ./jobqueue` run outside
  `make test`, then passed 10/10 run alone. It does not touch the backup
  streams, and it is not on the known-flake list. There is no load-matched
  A/B yet, so the cause, test or store, is unknown. Owner: phase 1 gate:
  watch for it in the gate's full runs, and on a repeat run it under a
  matched load, before and after, to find whether it is a test timing or a
  checkpoint close defect.
  Done in 1f.12 (fix round 2), after a second failure in review round 2:
  a test defect, not a store one. `logCheckpointFoldedHook` is global, and
  with `logCheckpointEvery` at 1 every open log store's checkpoint calls
  it. A store left open by an earlier test called it first, so `close`
  returned before the hook saw it stopping. Three tests left that store
  open (`TestKickOfReplacedJobKicksItemsJob`,
  `TestSuspendOfReplacedJobSuspendsItemsJob` and
  `TestSuspendRacingResumeKeepsResume`): they marked the server stopped
  before `rdrCrash` restarted it, so the restarted one was never stopped.
  The hook now gets the store, the tests' hooks act on their own store only
  (`checkpointFoldedHookFor`), and the three tests stop the restarted
  server. A/B with the kick test ahead of it, `-count 10`, run side by
  side: before 10/10 fail, after 0/10.

- [x] (from 1g.1 review) A4 test 2's oracle (`recoverDamagedCrashCopy`,
  `jobqueue/store_crash_test.go`) checks only that a damaged copy recovers
  no state the child never wrote. It cannot see intact records lost before
  the damage point, or a key recovered both live and complete, which the
  spec's Recovery text says must not happen after A4 test 2's cut. Mutants
  dropping intact records before the cut or making `dropFoldedLive` a no-op
  survive `TestStoreCrash`, though other `TestLogStore*` tests kill them.
  Owner: 2a.1 (before 2g.1 reruns A4 on the final store): assert in
  `recoverDamagedCrashCopy` that no key is returned by both
  `recoverIncompleteJobs` and `retrieveCompleteJobsByKeys`, and show it
  kills the `dropFoldedLive` no-op mutant.
  Done in 2a.1: `recoverDamagedCrashCopy` reports each key recovered both
  live and complete (the child never runs an archived job again). In a
  scratch copy, `dropFoldedLive` returning 0 at once fails `TestStoreCrash`
  on its first round's damaged copies, every failure a key marked "live and
  complete"; the unmutated test passes.

- [x] (from 1g.2 review round 2) `gosec` G703 reported
  `jobqueue/store_convert.go:365` and `:1247` (`os.Stat` of the bbolt file
  in `checkFreeSpaceFor` and `hasSecondBoltMeta`) in one `make lint` run
  with a warm `~/.cache/golangci-lint`, and 0 with a fresh HOME. It is the
  known G703 instability (#584, bugfixes 260906-2): the inter-procedural
  taint result flips on unrelated edits, so a `//nolint` would be reported
  unused by `nolintlint` whenever it does not fire. Done in 1g.2 (fix
  round 2): `store_convert.go` joins the existing G703 path exclusion in
  `.golangci.yml`, since the conversion uses only the configured dbFile,
  paths it builds from it with a fixed suffix or infix, and the kept bbolt
  file SOURCE names, which `resume` refuses if it holds a path separator.
  A probe `os.Stat(os.Getenv(...))` added to a copy of the file reports
  G703 without the exclusion and not with it. The warm-cache result did
  not reproduce on the final tree, or on the review tree in a copy, with
  a fresh HOME or with copies of the user's lint cache; `make lint` gives
  0 issues in both cache states.

- [x] (from 1g.2 review round 3) Three small gaps in the A5 replay
  harness (`jobqueue/store_record.go`), none able to accept a wrong
  answer. First, no test replays an add with dependents where the replay
  errors and the recording did not, so a mutant that also accepts the
  error-free digest (`acceptDependentsAsStored`, the error branch)
  survives; record through the plain store, replay through
  `failingDependentsAddStore` and expect a `storeNewJobsGuarded` mismatch.
  Second, swapping `noteAdded` and `acceptDependentsAsStored` in the
  `storeNewJobsGuarded` replay survives; it can only cause a false
  mismatch, so a comment on the order is enough. Third, the
  `acceptNoAhead` doc comment, the 1g.2 evidence and spec.md's store
  interface bullet ("`queueJobChangeAhead` with nil records the change
  afresh, as it does today") are wrong for bbolt, which writes nothing for
  a nil handle (`db.go`, `queueJobChangeAhead`); only the log store makes
  the change afresh. Owner: 2a.1.
  Done in 2a.1: `TestStoreRecordReplayLiveDependents` records an add
  reading a started live dependent through the plain bbolt store and
  replays it through `failingDependentsAddStore`, expecting exactly a
  `storeNewJobsGuarded` mismatch; a scratch-copy mutant also accepting the
  error-free digest fails it. The replay has a comment on why
  `acceptDependentsAsStored` comes before `noteAdded`. The `acceptNoAhead`
  doc comment, the store interface comment (`jobqueue/store.go`), spec.md's
  bullet and the 1g.2 evidence now say only the log store records the
  change afresh for a nil handle, and bbolt records nothing (bbolt prepares
  none only once closed or when it cannot encode the job).

- [x] (from 1g.3) `developers/wrdev.sh prodsim` with `WRDEV_PRODSIM_DBDIR`,
  which `developers/soak/run.sh` always sets, linked `$PROD_RUN/db` to a
  `$WRDEV_PRODSIM_DBDIR/db` that did not exist. bbolt created the file
  through the dangling link, but the log store cannot, so every soak
  without `FIXTURE` failed at its first manager start (`mkdir ...: file
  exists`). Done in 1g.3: prodsim removes an earlier run's store with
  `rm -rf`, makes an empty directory there when there is no fixture, and
  its cleanup removes the store and the `$PROD_RUN/db_bk*` backup
  directories with `rm -rf`
  ([results/phase1-gate-1g3.md](../results/phase1-gate-1g3.md)). It does
  not cover `$WRDEV_PROD_BKFILE*` or other scenarios (the next entry).

- [x] (from 1g.3) `developers/wrdev.sh` still runs `rm -f` on paths that
  are now log-store directories, so with the log store the default they
  fail silently and leave the directory behind:
  - `$WRDEV_PROD_BKFILE*`, in prodsim's cleanup (line 4807) and
    report-storm-lsf's (line 2166);
  - `$pr/db` and `$pr/db_bk*` (where `pr` is `$PROD_RUN`) in
    backup-stall-check (lines 391, 416, 456), add-storm-fixture (1186,
    1262), add-storm-lsf (1544) and its `asl_cleanup` (1814),
    report-storm-lsf (2110, 2165) and unsuspend-burst (2242, 2263, 2317).

  The setup lines (391, 1186, 1544, 2110, 2242) are followed by
  `cp -f <fixture> "$pr/db"` (lines 400, 1190, 1548, 2112, 2244), which
  would copy the fixture into a leftover store directory rather than
  replace it. dep-granularity-check's `rm -f` at line 3589 is harmless:
  line 3590 then runs `rm -rf "$PROD_RUN"`, and its `cp` of the fixture
  at line 3641 follows `rm -rf "$PROD_RUN"` at line 3640. Found by
  reading, not run. Fix: `rm -rf` on those paths, guarded as prodsim's
  cleanup is. Owner: 1g.6, which runs every `wrdev.sh` scenario.
  Done in 1g.6: each of those lines now runs `rm -rf` on `"${pr:?}/db"`,
  `"${pr:?}/db".*` and `"${pr:?}/db_bk"*` (`$PROD_RUN/...` in
  `asl_cleanup` and prodsim's cleanup, and
  `"${WRDEV_PROD_BKFILE:?}" "${WRDEV_PROD_BKFILE:?}".*` for the backup).
  The `db.*` glob is needed too: a conversion keeps the bbolt file as
  `db.bolt-pre-<version>` beside the store, and a leftover one makes the
  next run's conversion fail (`checkPreFree`, `errBoltPreExists`).
  Every scenario then ran
  ([results/phase1-gate-1g6.md](../results/phase1-gate-1g6.md)). The
  dangling-symlink entry below trips no `wrdev.sh` scenario: only prodsim
  with `WRDEV_PRODSIM_DBDIR` links `$PROD_RUN/db`, and it has made the
  target directory since 1g.3.

- [x] (from 1g.3) A `managerdbfile` that is a dangling symlink worked on
  bbolt (the file was created at the link's target) but fails a log-store
  manager start: `createStoreDir`'s `os.MkdirAll` returns `mkdir <db>: file
  exists`. Seen in the 1g.3 smoke soak. Code reading (not run) shows a
  symlinked `managerdbfile` is mishandled elsewhere too:
  - Conversion of a bbolt file reached through a symlink renames the link
    itself (`store_convert.go` line 451, `setAside`, and line 476,
    `publish`), and builds `.converting` beside the link, so the store
    ends up beside the link instead of at its target, for example outside
    a soak's `WRDEV_PRODSIM_DBDIR` or a `fusestall` mount.
  - Restore's rename of the restored store to `dbFile` (`store_open.go`
    line 686, `replaceWithRestored`) likewise replaces the link.
  - `undoRestoreLeftovers` calls `os.Lstat(dbFile)` (`store_open.go` line
    855), so a symlink to a store directory is classified as not a
    directory.
  - spec E2's list of what `dbFile` may be at open does not mention
    symlinks.

  Owner: 2d.1 (E1 open and conversion, which touches
  `store_open.go`): resolve the link and work at its target, or refuse a
  symlinked `managerdbfile` with a clear error; say which in spec E2; and
  add leaves to the open, conversion and restore tests.
  Done 2026-11-29 in 2d.1, resolving it as bbolt did: `openStoreKind`
  takes the lock beside `dbFile` as configured, then follows the link,
  link by link (at most 40, else `ELOOP`), and opens, converts, restores
  and wipes at the path the last link names (`resolveDBFile`,
  `store_open.go`). A `.corrupt` beside the link is refused as beside any
  `dbFile` that is not a store directory, so
  `TestStoreOpenRestore`'s "a symlink to a directory" leaf keeps its
  answer. Spec E2 says so. `TestStoreOpenSymlinkedDBFile` covers a
  dangling link (the store made at the target, the link kept, a reopen
  there), a relative link through another to a bbolt file (converted at
  the target, the bbolt file kept beside it, both links kept), a link to
  a corrupt store with a backup directory (restored at the target) and a
  link to itself (`ELOOP`, nothing changed); with `resolveDBFile`
  returning `dbFile` unresolved, it fails. The 2d.1 review found a
  conversion's or bbolt restore's `.upgrade` sidecar written beside the
  target, where `wr manager start` and `wr manager status` never look;
  it now stays beside `dbFile` as configured (`storeConfig`'s
  `configuredDBFile`), and the dangling-link and bbolt-file cases check
  it there.

- [ ] (from 1g.3) After a manager restart, `wr status -i portal -z --limit 1`
  took 71.6s after an injected restart and over 120s (client timeout; the
  manager took 3m18s) after a scheduled crash in the 1g.3 soak, and its
  warm repeat straight after the 120s one took 75.3s. That fails the
  gate's 60s bound, which the reviewer and the evidence read as applying
  to this limit-1 history query. The literal `wr status -l 1`
  (`--cmdline`) stayed under 0.2s. The overlay decode above is not the
  cause; the overlay was at most 23MB of wal. `historyRead.offerArchived`
  and `addStatus` `Get` every matching key's whole record from
  `jobsComplete`, so the query reads O(history bytes), about 11GB by the
  end. The warm repeat grew with history size (0.7s, then 2.4-5.7s, then
  about 10s, then 75.3s), so cold pages are not the whole cause. Cold
  `history.bolt` page faults after the reopen, the backup tick's
  concurrent whole-`history.bolt` copy, the web status seeds and the
  folder make each byte dearer; at the 75.3s start the folder fell
  behind (backlog 23MB to 46MB in 200s). The bbolt soaks had as many
  prodsim history-path status calls over 60s, but that comparison is
  indicative only: it counts prodsim's calls over each whole soak, not
  calls timed just after restarts, and battery10 started on a 7GB fixture
  while 1g.3 grew from empty to 11.35GB. Evidence and timings are in
  [results/phase1-gate-1g3.md](../results/phase1-gate-1g3.md). Proposed
  owner: 2b (D3), extending the 1f.11 entry above to folded entries:
  status and control paths read facets from a per-key index or segment
  index, not whole records, with a test bounding the bytes read (or the
  time) on a cold multi-GB history. Whether the 60s criterion stays in
  1g.3, so this fix must land before a rerun, or moves to 2b with that
  test, is for the owner to rule on.
  1g.6 adds a small-history data point. `wrdev.sh control-rpc-history`
  times an ungated count-only warm-up, `wr status -i hsrg -z -o counts`
  over 200,000 complete jobs, just after the manager converted them: it
  took 31,022ms (31,744ms in a rerun) against 434ms on d1a4b6d7's bbolt,
  about 71x, and 52% of the 60s client floor, with about 29s to spare.
  Neither store decodes a record on this path, but the log store's
  `historyRead.addStatus` `Get`s each key's folded record from
  `history.bolt` (`folded`) only to test that it exists, so the count
  pages in every record; that is the likely cost, not yet profiled.
  The mode's gated history query
  (`--limit 1`) stayed near bbolt's (1,294ms against 1,062ms)
  ([results/phase1-gate-1g6.md](../results/phase1-gate-1g6.md)).

- [x] (from 1g.6) prodsim's `db_mb` and `dbbk_mb` samples read 0 for the
  log store: `developers/prodsim/sampler.go` line 158 takes
  `fileMB(<runDir>/db)` and `fileMB(<runDir>/db_bk)`, which are
  directories now, so `report.txt` no longer shows store or backup growth
  (0/0/0 in the 1g.6 sweep's 2h prodsim, and in the 1g.3 soak). The
  same holds for `restarts.tsv`: `developers/wrdev.sh`'s
  `prodsim_start_manager` and its stop line write `db_mb=` from
  `stat -L -c %s "$PROD_RUN/db"`, a directory's own size (0MB), and the
  start line's `freelistAtOpen=` comes from `prodsim_freelist_state`, a
  bbolt-only probe that reads `unreadable` on a store. Fix: sum the
  files under a directory (wal, checkpoints and `history.bolt`
  separately would be more useful) in both places, and drop or replace
  the freelist probe. Proposed owner: 2e.1 (retire bbolt), or sooner if
  a soak needs the numbers.
  Done in 2e.1: `fileMB` (`developers/prodsim/sampler.go`) sums the files
  of a directory at any depth (`TestFileMB`, red before), and
  `prodsim_start_manager` and `prodsim_stop` write `db_mb=` from
  `prodsim_db_mb` (`du -sbL`); `prodsim_freelist_state` and the
  `freelistAtOpen=` and `freelist=` fields are gone. A per-file split (wal,
  checkpoints, segments) is not added.

- [x] (from 1g.6) prodsim's manager RSS stays about 0.9GB above its heap
  in use after the second of its 40,000-job submission bursts, and is
  not explained. In the 1g.6 sweep's 2h prodsim
  (`s1/root/prodsim-1794625360` under the 1g.6 work directory) RSS
  steps up at each burst (t=0, about 62m and about 111m) and is flat
  between them: 520-565MB after the first, 998-1052MB after the second.
  The live heap does not grow between bursts: `go tool pprof -base` of
  the heap profiles gives 75.2MB at t=1235s, 59.6MB at t=4980s and
  60.6MB at t=5918s. The 6fcbf4ed release run steps the same way
  (529-617MB, then 1048-1162MB apart from one 1422MB sample) and had
  only two bursts in its 2h.
  Neither run says whether the gap is heap the runtime holds idle and
  has not returned to the OS, or file-backed pages (the mmap of
  `history.bolt`). What would settle it: sample `/proc/<pid>/smaps_rollup`
  (`Anonymous` against file-backed `Rss`) and the runtime's
  `HeapIdle`/`HeapReleased` alongside RSS. Owner: phase-2 gate (moved
  from 2e.1 in 2e.2).
  Not done in 2e.1: settling it needs a 2h prodsim run with the extra
  samples, so it belongs with the phase-2 gate's prodsim and soak runs,
  where `history.bolt`'s mmap, one of the two suspects, is already gone.
  Measured in 2g.6's 2h prodsim on the final store
  ([results/phase2-gate-2g6.md](../results/phase2-gate-2g6.md),
  "prodsim"), which sampled `smaps_rollup` and the runtime's heap
  figures every 2 minutes: the gap is idle heap, not file-backed pages.
  File-backed `Pss_File` stayed at 22MB throughout and RSS tracked
  `Anonymous`; RSS above `HeapInuse` matched `HeapIdle` less
  `HeapReleased` (for example RSS 1,091MB, in use 548MB, idle 1,420MB,
  released 969MB), and the runtime returned it over time: RSS was 167MB
  to 212MB between the two bursts and 302MB at the end, where phase 1
  stayed flat between bursts. Nothing to fix; closed.

- [x] (from 1g.6) Seven `wrdev.sh` scenarios drive bbolt's `db` directly in
  process (`initDB` on a copied fixture), so they pass without measuring
  the default store: backup-stall-fast, writestorm-freeze, archive-rate,
  archive-ceiling, add-storm, remap-stall-check and freelist-check. In
  phase 1 bbolt still holds the history, so they still guard
  `history.bolt`'s path, but no longer the hot path they were written
  for. The log store's equivalents are covered by the 1g.3 and 1g.5
  soaks and `TestAddLatency1000`. unsuspend-burst's headline signal is
  bbolt-only too: `bw` counts goroutines blocked in
  `bbolt.(*DB).Batch`, which is 0 by construction on the log store. 1g.6
  gave it a store-neutral verdict as well (every status RPC under the
  60s client floor, every status call answered, all jobs un-suspended;
  [bugfixes/261114-wrdev-scenarios-a9b41fdc.md](../../bugfixes/261114-wrdev-scenarios-a9b41fdc.md)).
  Proposed owner: 2e.1, which must replace or retire them with bbolt.
  Done in 2e.1: retired with bbolt, as their tests were in
  `boltOnlyTests`: backup-stall-fast, writestorm-freeze, archive-rate,
  archive-ceiling, add-storm, remap-stall-check and freelist-check, and with
  them compact-fixture (spec F5); `developers/soak/sweep.sh` and
  `developers/speed.sh` no longer run them (`make speed-full` is now `make
  speed`). unsuspend-burst stays, with its store-neutral verdict, as does
  backup-stall-check, which runs a real manager and so measured the log
  store at 1g.6: only its generator, `TestReliable4InflateDB`, wrote bbolt,
  so it now requires `WRDEV_PRISTINE_DB` (sweep.sh gives it pristine10).

- [x] (from 1g.6) A `wrdev.sh` cleanup can leave an empty `db/`
  directory in the prod run directory. After 1g.6 review round 2's
  unsuspend-burst on a symlinked store, `.wr-prod_production/db/` under
  that run's root was empty, its mtime the cleanup's (07:51), and
  again after fix round 2's report-storm-lsf (09:36). The
  cleanups run `cmd_prod_stop`, whose `safe_kill` sends `kill -9` and
  returns without waiting, then `rm -rf "${pr:?}/db"` at once. The
  likely cause, not confirmed: the manager still had store files open,
  so NFS renamed them to `.nfs*` files, `rmdir` failed on those, and they
  went when the process exited. The next start's `rm -rf` removes it,
  so no scenario fails. Fix: have `safe_kill` wait, bounded, for the pid
  to exit (every mode stops its manager through it), then rerun the
  modes it touches. The same wait matters to crash-recovery's exits
  (1g.6 review round 4): each runs `cr_bkill_ours` right after
  `safe_kill`, so the manager may still be alive, and able to submit a
  runner, while `bjobs` lists the prefix's jobs. Proposed owner: 2e.1,
  with the other `wrdev.sh` store follow-ups.
  Done in 2e.1: `safe_kill` waits, up to 30s, for the pid it killed to
  exit. Rerunning the modes it touches is for phase2-gate item 2g.6, which
  reruns every `wrdev.sh` scenario.

- [x] (from 1g.6) The first start on a bbolt file is silent for most of
  its conversion: on pristine10 (3,000,000 jobs, 4.3GB, NFS) the manager
  logged "counting the jobs to convert" and then nothing for 5m47s, and
  converted all 3,000,000 jobs in the next 1m15s (7m03s in all; 6m29s in
  a second run). An operator upgrading production sees no progress for
  most of the wait, and a start wrapper with a short timeout gives up
  (as three `wrdev.sh` modes did, fixed in
  [bugfixes/261114-wrdev-scenarios-a9b41fdc.md](../../bugfixes/261114-wrdev-scenarios-a9b41fdc.md)).
  Counting may be a full cold read of the file. This broke spec E1's
  "with progress shown", which shipped in 1f, so 1g.6 fixed it as a bug
  rather than leave it to 2d.1: counting now reports how many jobs it
  has counted as the phase's progress, in the sidecar and in the
  default log's "still running" line every 30s, as converting does
  ([bugfixes/261114-wrdev-scenarios-a9b41fdc.md](../../bugfixes/261114-wrdev-scenarios-a9b41fdc.md)).
  How long counting takes is unchanged; nothing in E1 bounds it.

- [x] (from 1g.6) No conversion test has a nested bucket under
  `jobslive` or `jobscomplete`, so nothing checks that `countJobs`
  (`jobqueue/store_convert.go`) counts only values. 1g.6 review round
  3's mutant N3, `if counted && v != nil` changed to `if counted` (the
  guard is now `if !counted || v == nil`), survives the `Convert|Upgrade`
  tests. Such a mutant would count a nested bucket as a job, so the
  sidecar's Total would exceed the jobs converted, which skip it
  (`copyCompletes` and the live walk skip a nil value). The guard came
  with 1f.2 (fb894fb1) and 1g.6 only moved it into a `storeBuild`
  method. Fix: give a conversion fixture a nested bucket under each and
  assert the counted total and the final Processed. Proposed owner:
  2d.1, with the other conversion follow-ups.
  Done 2026-11-29 in 2d.1: `writeProgressFixture` nests a bucket holding
  a value under `jobscomplete` and under `jobslive` (`nestBoltBuckets`),
  so `TestStoreConvertProgress` (E1 test 5), which requires every
  sidecar Total and the final Processed to be the job count, fails
  mutant N3.

- [x] (from 1g.6) `asl_cleanup` (`developers/wrdev.sh`) printed "jobs
  left in LSF" from every row `bjobs -J <prefix>*` lists, which includes
  the prefix's recently finished DONE, EXIT and ZOMBI jobs, so a clean
  teardown could report jobs left. Fixed in 1g.6 fix round 3: it counts
  only PEND, RUN and the three SUSP states, and add-storm-lsf ran its
  cleanup on the final code
  ([results/phase1-gate-1g6.md](../results/phase1-gate-1g6.md)). Review
  round 4 noted that the count left out LSF's other states of a job not
  yet finished, PROV, WAIT and UNKWN; fix round 4 added them, as the
  count only feeds the printed line, and add-storm-lsf ran its cleanup
  again on that code.

- [x] (from 1g.6) `prodsim_cleanup` (`developers/wrdev.sh`) counts "jobs
  left in LSF" from every row `bjobs -J <prefix>*` lists, as
  `asl_cleanup` did before 1g.6 fix round 3, so it counts the prefix's
  recently finished DONE, EXIT and ZOMBI jobs. It polls up to 12 times,
  10s apart, for that count to reach 0, so finished jobs can hold it for
  the full 2 minutes and then report them as left. Fix: count only the
  states of a job not yet finished (PEND, PROV, RUN, WAIT, UNKWN and the
  three SUSP states), as `asl_cleanup` now does. Proposed owner: 2e.1,
  with the other `wrdev.sh` store follow-ups.
  Done in 2e.1: it counts only PEND, PROV, RUN, WAIT, UNKWN and the three
  SUSP states, as `asl_cleanup` does.

- [x] (from 1g.6) `TestStoreOpenLocked`'s log store case "with no
  backup, a second open still fails with ErrDBLocked, touching no file"
  (`jobqueue/store_lock_test.go` line 140) failed once, in 1g.6 fix
  round 3's first `make race`. The only file that differed between the
  test's before and after snapshots was the holder's own
  `queue.db/history.bolt`: same inode and size, its mtime about 1.1s
  later and its content changed. The second open failed with
  `ErrDBLocked` as it should. Cause (1g.6 review round 4): a test race.
  The holder's folder makes its first pass `foldInterval` (1s) after
  open, and as the open started a new wal file, that pass commits to
  `history.bolt`. The test's snapshots around the bounded open (up to
  500ms) straddle that pass when the open or the snapshot is slow, as
  under `make race`. A 700ms sleep after the first snapshot fails the
  case every time, and the first case ("a second open fails with
  ErrDBLocked, touches no file, ...") the same way. Resolved by 1g.6
  fix round 4, as checklist item 9 of
  [bugfixes/261114-wrdev-scenarios-a9b41fdc.md](../../bugfixes/261114-wrdev-scenarios-a9b41fdc.md):
  both cases flush the holder (pending writes done, log folded to the
  end) before the first snapshot, so the holder writes nothing more
  while the second open runs, and passes with 700ms or 3s sleeps
  injected.

- [x] (from 1g.6) `TestStoreConvertShowsStartBeforeCounting`
  (`jobqueue/store_convert_test.go`) read the sidecar at the start of
  counting but checked only its State and Total, not the start
  phase's Detail, `counting the jobs to convert` (review round 4's
  mutant R7, a changed start detail, survived the round 3 tests).
  Proposed owner was 2d.1; as one assertion, fix round 4 added it, and
  `TestStoreConvertSidecarShowsCounting` now checks that detail too.

- [x] (from 2a.1 review) With no backup, opening a log store whose
  checkpoint or segment is corrupt rewrites `history.bolt`'s meta page,
  against E2 step 8 (`dbFile` untouched). `openHistoryBolt`
  (`jobqueue/store_history_bolt.go`) always runs a bbolt `Update` to
  create its buckets, and `openBackedLogStore` (`jobqueue/store_log.go`)
  opens it before `recover` finds the corruption. Pre-existing: the E2
  no-backup tests corrupt the store by removing `VERSION`, which is caught
  before `history.bolt` is opened. Seen in 2a.1: in a scratch copy,
  `TestHistSegmentOpen`'s no-backup case leaves the damaged segment as it
  was but `history.bolt`'s sha256 changed. Owner: 2e.1 (F5), which
  retires bbolt history. If it must hold sooner, open `history.bolt`
  read-only first, or skip the `Update` when its buckets exist.
  Resolved 2026-11-29 by 2d.1, ahead of its owner: no log store opens
  `history.bolt` now. A store holding one is refused with
  `errStoreHistoryBolt` before anything in it is written
  (`TestStoreOpenRefusesHistoryBolt`), and no other store creates one.

- [x] (from 2a.1 review) A segment footer's rep group posting section
  merges the segment's rglookups with its completions' own rep groups
  (`histFooterBuilder.footer`, `jobqueue/store_segment.go`), but bbolt
  answers by-rep-group queries from `repgroupToKey`, which holds the
  rglookups alone (`historyRead.repGroupKeys`,
  `jobqueue/store_history_bolt.go`). Under the spec's posting-validity
  rule (D2: a posting is valid only while the key index maps its key to
  that segment's record), a job re-added under rep group A (an rglookup
  of A in segment 1) that then completes under rep group B (in segment
  2) leaves an invalid A posting, as the key index maps its key to
  segment 2. A query for A would then miss a job bbolt returns. Owner:
  2b.1, which must answer by-rep-group queries as bbolt does, keeping an
  rglookup posting valid whichever segment holds its key's record;
  checked by D3 test 1.
  Resolved by 2b.1: the rep group posting section holds the segment's
  rglookups alone (`histFooterBuilder.footer`), and a by-rep-group query
  takes every rglookup posting of the rep group in any segment
  (`histIndex.lookedUp`), whichever segment holds the key's record, as
  `repgroupToKey` does. A modify's drop of a key's rglookups, which
  `history.bolt` makes in `dropAllLookups`, is a new footer section,
  `drops` (`histSegmentWriter.addDrop`): it removes the segment's earlier
  rglookups of the key, and the index skips the key's postings in earlier
  segments (`histIndex.droppedSince`); spec D2 now says so. Checked by
  `TestHistorySegmentLookups` (`jobqueue/store_history_test.go`) and by
  `TestLogStoreHistoryFromSegmentsMatchesBolt`
  (`jobqueue/store_history_bolt_test.go`), which moves a Phase 1 history
  out of `history.bolt` into segments, rglookups in one and completions in
  the next, and compares every history query with the bbolt store's; D3
  test 1 (2b.2) checks it again.

- [x] (from 2a.1 review round 4) A completed-job record bigger than 64KiB
  gets a segment block of its own over 64KiB, as checkpoints do
  (`checkpointWriter`), but D2 says blocks are at most 64KiB with no
  exception. Owner: 2b.2, which adds D2 test 1; amend the spec to state
  the exception (or split such records) when it does.
  Done in 2b.2a: spec D2's segment layout now states the exception (a record
  bigger than 64KiB alone in a block of its own, as in a checkpoint). D2
  test 1, whose ordinary jobs never meet it, comes with the folder switch.
- [x] (from 2a.1 review round 4) A 200,000-key footer is about 24MB raw
  and 46MB by `memSize`, so the 64MiB footer LRU holds about one footer of
  a production-sized 256MiB segment. Owner: 2b.1, whose history queries
  read footers; measure with D3's tests and resize or split the footer if
  queries thrash the cache.
  Resolved by 2b.1: measured with 4 segments of 200,000 completions of D3
  test 4's production-shaped job, a quarter of them in one rep group: each
  footer is 29.9MB raw and 62MB by `memSize`, so whole footers would
  thrash (one fits, and a query of that rep group reads all 4 every time).
  The cache now holds the two sections queries read, apart, by segment and
  section (`histFooter.only`), with names cloned so that nothing keeps the
  raw footer alive: 3.2MB of rep group postings and 6.4MB of end times
  each, so 64MiB holds about 20 segments' postings. The status of that rep
  group (200,000 complete) read 4 footers in 618ms cold and none in 254ms
  again; other rep groups' then read none. Size left at 64MiB.
  `TestHistFooterCache` covers the section cache.
- [x] (from 2b.1) The reducer still reads history membership from the
  in-memory `history` map alone, which holds `history.bolt`'s and the
  overlay's keys but not the segments': `applyDelete` (unindexing a key it
  thinks incomplete), `completeOutranked`, `dropFoldedLive`
  (`jobqueue/store_records.go`) and `applyBacklogComplete`
  (`jobqueue/store_backlog.go`). 2b.1 made the history queries
  (`checkIfComplete`, add dedup, export) see segment keys through
  `logStore.hasHistory`, but replay and the live plane do not. Owner:
  2b.2, whose folder writes segments, so that keys leave the map: the
  spec's Phase 2 key index takes each key's seq from the record its Ref
  points to.
  Done in 2b.2a: `logState.hasHistoryEntry` reports a key in the map or in
  the published segment index, and `logState.historyOutranks` whether the
  map's seq or that of a segment's record of the key is at or above a given
  seq, searching every segment whose highest seq qualifies. `applyDelete`
  and `hasHistory` read the first; `completeOutranked` (which
  `applyBacklogComplete` calls) and `dropFoldedLive` the second.
  `TestHistorySegmentMembership` covers a segment's completion of a higher
  or the same seq outranking the log's (with and without `history.bolt`
  holding an earlier one), and not one of a lower seq beside another key's
  higher, an earlier segment's completion outranking the log's when a later
  segment holds only another key's higher, and a live key whose segment
  completion outranks its records recovering complete but not live;
  `TestHistorySegmentRemovedReadd` a removed re-add of a segment-completed
  key keeping its dep group postings as bbolt does (mutants on each of the
  four, on the seq comparisons and on skipping segments by highest seq are
  killed). Taking sealed keys out of the map comes with the folder switch,
  whose seal is what would drop them.
- [x] (from 2b.1) The segment index (`histIndex`) has no lock: 2b.1 loads
  it at open and only reads it after, but 2b.2's folder adds each sealed
  segment to it while queries read it. Owner: 2b.2. Also 2b.2: the
  folder's fold of a modify calls `histSegmentWriter.addDrop`, and learned
  samples (`sampleCount`, `loadReqGroupRecs`) still read `history.bolt`.
  Progress in 2b.2a: the index is never changed once published;
  `logStore.addSegment` adds a sealed segment to a copy
  (`histIndex.withSegment`) and publishes it (`logStore.segments` is an
  atomic pointer), so a query reads the index it took, taken after its
  overlay copy, with no lock (`TestHistorySegmentAddedWhileQuerying`, under
  `make race`). Learned samples read `history.bolt` and the footers, each
  distinct value once in `history.bolt`'s key order (`loadReqGroupRecs`,
  `mergeReqStatValues`, `sampleCount`), and `addSegment` makes stale the
  req groups a segment gives a sample neither held, which is where
  `reqStatChanges` moves to (`TestHistorySegmentLearnedSamples`, against a
  bbolt oracle holding every sample). `addDrop` now takes the modify's seq.
  Review round 2's mutation sweep found `histIndex.ownSamples` storing a
  held req group's map key aliasing the added segment's footer bytes (a
  map assignment replaces the key), so each segment adding a sample to a
  req group the index held kept its whole raw footer, MBs, for good; it
  now clones the key (`TestHistorySegmentAddedKeepsNoFooter`, heap growth
  over `addSegment` of a 3.2MB footer: 3.2MB before, under 8KB after).
  Review round 3 found no test of a sample whose value history holds only
  as another kind, or of a req group whose name starts with another's;
  `TestHistorySegmentLearnedSamples` now has both (a new disk sample of a
  value held only as a RAM sample makes its req group stale; `qx`'s samples
  stay out of `q`'s), and pins `q`'s learned RAM (mutants on each sample
  kind and each key prefix, killed).
  Remaining, owner 2b.2b: the folder calling `addDrop` and `addSegment`,
  which is the folder switch.
  Done in 2b.2b: each fold writes a modify's drop into the open segment
  (`appendLookups` calls `addDrop`) and each seal publishes its segment
  (`sealOpen` calls `addSegment`).
- [x] (from 2b.1 review) Pre-existing Phase 1 defect, also at d7799727:
  an archived dependent of a dep group is not resurrected by a new member
  added after a checkpoint and a restart. Reproduce on the log store: add
  member M (`DepGroups` `["grow"]`) and dependent D (depending on dep group
  `grow`), archive both, `foldOverlay`, `s.checkpoint()`,
  `reopenLogStore`, then add M2 in `grow`: D is not in `jobsToQueue`.
  Without the reopen, with the reopen alone, or with fold then reopen, D
  is resurrected. Likely cause: checkpoints carry only live specs, so the
  archived keys drop out of the in-memory `reverseDeps` on reopen, while
  bbolt keeps them in `reverseDepgroupToKey`; the segment footers'
  reverse dep group sections are never read. Owner: bugfix on
  customdb-f397b547 after 2b.1. Resolved by
  `.docs/bugfixes/261126-resurrect-after-checkpoint-62b8920b.md`: the
  folder now writes and the add's dependent scan reads `history.bolt`'s
  `reverseDepgroupToKey` (which a conversion already filled, so converted
  stores lost them too), a modify's fold deletes its old key's postings,
  and recovery indexes a checkpoint backlog's spec copies. 2b.2 carries
  this onto segments (spec D2 now says how) and is listed below.
- [x] (from the 261126 resurrection bugfix) 2b.2: the add's dependent scan
  (`logStore.reverseDepKeys`) reads `history.bolt`'s `reverseDepgroupToKey`;
  once the folder writes segments it must also read the footers' reverse
  dep group sections, which nothing reads yet (`histFooter.revDeps`; the
  segment index has no reverse dep group to segments map), valid as an
  rglookup posting is (spec D2), and a segment's drops must hide a key's
  reverse dep group postings in earlier segments. Within one segment the
  writer needs the equivalent of `historyLookupChanges.dropSeqs`: a
  completion it holds that precedes a modify of its key it also holds puts
  no reverse dep group postings, and one after the modify still does, so
  a footer's drops must not hide the postings of a later completion of the
  same key in that segment. Two narrow differences
  from bbolt remain, both needing a dep group dependency changed on a job
  of the same command: a converted store keeps bbolt's postings of a live
  job a user then removes before it completes (bbolt deletes those), so
  were the same command added again with other dependencies and completed,
  it would also be found under the old ones; and a completed job re-added
  with other dependencies and removed again is, after a checkpoint and a
  restart, found only under its completion's dependencies (bbolt keeps
  both). Owner: 2b.2, whose folder and conversion replace these paths.
  Optional, also 2b.2: the in-memory reverse dep group index still holds
  a completed key for as long as the manager runs, though the folded
  postings now answer for it; dropping it once folded would bound that
  memory by the fold lag.
  Done in 2b.2a for segments: the footer's reverse dep group postings are of
  every completion the segment holds but those of a lower seq than a
  modify of their key in it (`histFooterBuilder.revDepPostings`, the
  segment's `dropSeqs`; `addDrop` takes the modify's seq); the index maps
  each reverse dep group to its segments (`histIndex.revDeps`) and the
  dependent scan reads their postings through the section cache, valid
  until a later segment drops the key (`histIndex.reverseDeps`), and skips
  `history.bolt`'s postings of a key any segment dropped
  (`foldedReverseDeps`). Checked by `TestHistSegmentReverseDeps` and by
  `TestStoreArchivedDependentsFromSegments`, which runs
  `TestStoreArchivedDependentsAfterRestart`'s scenarios with restarts that
  move the folded history out of `history.bolt` into segments (with and
  without a checkpoint) and compares with bbolt, including the 261126 item
  1 cases;
  mutants dropping the segment read or the in-segment drop rule are killed.
  The first narrow difference above is misstated: bbolt's `deleteLiveJobs`
  deletes no posting ("the lookup buckets are historical"), so a converted
  store keeping them matches bbolt (`TestStoreConvertRemovedLiveDependent`
  pins it); see the new entry below for what does differ. The second, and
  the optional memory bound, move to that entry.
- [x] (from 2b.1 review, optional) Each segment's end time section is
  about 6.4MB in the footer cache, so a `retrieveCompleteJobsRecent`
  cutoff spanning about 11 production-sized segments cycles the 64MiB
  section LRU, reading every one of their footers on every call. Owner:
  2b.3; measure, and resize the cache or bound the read if it matters.
  Resolved 2026-11-28 in 2b.3 as not mattering. On the 2 million
  completion store of the entry below (6 sealed segments), reading every
  segment's end time section took 708ms cold, reading 6 footers, and 52ms
  warm, while decoding a history entry for the answer took 18.4us, so a
  cutoff spanning those segments returns 2 million jobs costing about 37s
  to decode: re-reading the sections is about 2% of such a query, whose
  cost is its answer's size. Footers are smaller since 2b.3, too, as rep
  group postings left them (spec D2).
- [x] (from 2b.2) Two differences from bbolt in reverse dep group
  postings, both needing a dep group dependency on a job that is removed:
  (a) a log store that never converted drops a live job that is not
  complete from its in-memory reverse dep group index when it is removed
  (`applyDelete`), where bbolt keeps its postings for ever, so were the
  same command added again with other dependencies and completed, bbolt
  would also find it under the old ones and the log store does not (a probe
  like `TestStoreConvertRemovedLiveDependent` on a fresh log store fails);
  (b) a completed job re-added with other dependencies and removed again
  is, after a checkpoint and a restart, found only under its completion's
  dependencies (bbolt keeps both), as no record or checkpoint holds the
  removed spec's. Both are pre-existing (Phase 1). Fixing them means
  persisting a removed job's postings (a record the folder folds, or a
  checkpoint section), at a cost per removal. Owner: 2b.2b, fix (phase2b.md
  item 2b.2b: user-facing behaviour must not change). Optional, carried
  from the 261126 entry: the in-memory reverse dep group index still holds
  a completed key for as long as the manager runs, though the folded
  postings now answer for it; dropping it once folded would bound that
  memory by the fold lag.
  Done in 2b.2b, fixed: `deleteLiveJobs` writes, after each delete record,
  a removed deps record (type 13) of the dep groups the removed live spec
  depended on; the reducer puts the key back in the reverse dep group index
  under them (`applyRemovedDeps`), a checkpoint's backlog keeps it, and the
  folder folds it into the segment footer's reverse dep group postings
  (`histSegmentWriter.addRemovedDeps`), dropped by a later modify as a
  completion's are. Spec Records ("Removed deps") says so.
  `TestStoreRemovedDependentPostings` runs both cases against bbolt, with
  nothing folded, sealed, checkpointed and reopened, and checkpointed with
  nothing folded then reopened (mutants writing no record, leaving it out of
  the backlog or the fold, or applying none, killed).
  `TestLogStoreReverseDepsAfterSpecChange` pinned the old difference (a job
  removed and added again depending on g2 found under g2 alone); it now
  pins bbolt's answer, that an add of a member of g1 updates it, as on bbolt.
  The optional memory bound is not taken: see the new entry below.
- [x] (from 2b.2) The folder still commits to `history.bolt`: 2b.2a
  made the segment side ready (above) but not the switch, which
  needs: the folder writing an open `NNNNNNNN.hist.tmp` and sealing it at
  `histSegmentBytes` or `histSegmentAge` (calling `addDrop`, keeping the
  overlay, `replaced` and the unlooked keys until the seal, then
  `addSegment`, then dropping them and their keys from the history map);
  recovery taking F and the highest seq from the last sealed segment,
  rebuilding the open segment from the log (D2 test 2) and moving F back
  without rewriting a footer when damage cuts the log before it; and the
  backups shipping sealed segments, as without that a restore after the
  switch loses folded history (its `history.bolt` copy no longer moves,
  and recovery refuses an F before both the checkpoint's `walFrom` and
  `histFrom` as corrupt). Then D1's tests
  on the segment store, C6 test 2, D2 tests 1, 2 and 4 and D3 test 1.
  Owner: 2b.2b, which pulls forward from 2c.1 the backups shipping each
  sealed segment.
  Done in 2b.2b: the folder writes each fold into the open segment and
  commits it (a fold frame and an fsync), then publishes it to queries,
  moves F and drops from memory what it folded, folded keys leaving the
  history map, as Phase 1's fold did; it seals the segment at
  `histSegmentBytes` or `histSegmentAge` (`store_seal.go`). Samples are
  published per fold, so learned requirements lag the folder as in Phase 1.
  Recovery keeps the `.hist.tmp` to its last fold frame and takes F from
  it, else from the last sealed segment (`loadHistory`, `loadHistOpen`),
  and moves F back by sealing the open segment, or an empty one
  (`rewindFoldedTo`); close keeps the `.hist.tmp`. Backup ticks ship each
  sealed segment once, after
  `history.bolt`, which a store now copies at its first tick alone (its
  re-copy deferral, `historyDue`, went with the folds that moved it), with
  F_b the last segment's position, and refuse a backup holding a segment
  the store has not sealed (`errBackupAhead`); the self-contained tar
  carries the sealed segments. The Phase 1 fold into `history.bolt`
  (`historyBolt.fold` and its transaction bounds, `store_history_reverse.go`
  and their tests) is deleted. Tests: D2 tests 1, 2 and 4
  (`TestHistSegmentFolderSeals`, `TestHistSegmentTmpRefolded`,
  `TestHistSegmentCompletedTwice`), D3 test 1
  (`TestHistoryReplaySealedEachWrite`), C6 test 2
  (`TestLogStoreCheckpointOpenSegment`), D1's tests on the segment store
  (flushing now seals; D1 test 7 also replays sealing after each write),
  `TestHistSegmentFolderSealsByAge`, `TestHistSegmentWriteFailureRefolded`
  and the E4 tests shipping segments in `store_backup_tick_test.go` and
  `store_backup_history_copy_test.go`.
- [x] (from 2b.1 review round 2) `historyRead.repGroupKeys` and
  `historyRead.completedUnder` (`jobqueue/store_history_bolt.go`) hide a
  key's `history.bolt` rglookups (`repgroupToKey`) only for a modify not
  yet folded (`r.unlooked`), never for a drop a segment records
  (`histIndex.dropped`). Until a folder writes segments the two cannot
  disagree, as `history.bolt` drops the key's rglookups when it folds the
  modify; but a folder that folds a modify into a segment's `drops`
  section while `history.bolt` still holds the key's rglookups would show
  the key under a rep group it was moved out of. Owner: 2b.2. If 2b.2
  keeps `history.bolt` alongside segments, a segment drop must also hide
  that key's `history.bolt` postings; pair with the `addDrop` note above.
  Done in 2b.2a: a converted store's `history.bolt` is older than every
  segment, so a drop in any segment hides that key's `repgroupToKey` entries
  in `repGroupKeys` and `completedUnder` (`historyRead.boltDropped`,
  `histIndex.droppedAny`) and its `reverseDepgroupToKey` postings in the
  dependent scan (`foldedReverseDeps`); spec D2 says so.
  `TestHistorySegmentDropsHideBolt` checks the rep group query, its status
  and the dependent scan (mutant: no hiding, killed), and, against a bbolt
  store as oracle, add dedup of the key's command under a rep group it was
  looked up under (`completedUnder`; mutant hiding only a modify not yet
  folded, killed). Review round 2 adds an rglookup of the key after the
  segment's drop, which the add dedup finds under that rep group again, as
  bbolt's does (mutant hiding the segment's own later rglookups, killed).
- [x] (from 2b.1 review round 2, informational) An unfolded overlay entry
  is now priced at its spec and complete records' lengths times
  `archivedFlatScale`, 1564 per mille (`historyRead.archivedBytes`,
  `archivedFlatPrice`), not at their raw lengths as Phase 1 priced it. So
  the overlay's share of `spendArchivedBytesByRepGroup` trips
  `ErrArchivedHistoryTooBig` at about the count today's Binc records trip
  it at, as a segment entry's does, rather than at about 1.56 times that
  count; this is what D3 intends. `TestHistoryArchivedPricing`
  (`jobqueue/store_history_test.go`) pins the price of a segment entry and
  of an overlay entry exactly.
- [x] (from 2b.2a review, pre-existing gap) The `+1` in `dropFoldedLive`
  (`jobqueue/store_records.go`), `historyOutranks(k, max(...)+1)`, which
  makes the comparison strict, is undefended: no test fails if it is
  dropped. It matters when recovery keeps a live entry whose std seq
  equals its folded completion's seq (`clearStd` sets it to the seq of a
  complete record recovery applies), which must not be dropped. Owner:
  2b.2b. Add a test where recovery keeps such a live entry, and check that
  it fails without the `+1`.
  Done in 2b.2b: `TestLogStoreRecoverKeepsLiveAtItsCompletion` folds and
  seals a lone `complete` record of a live job, as an archive whose delete
  record a crash lost leaves, and requires a reopen, and one after a
  checkpoint, to keep it live and complete (mutant dropping the `+1`,
  killed).
- [x] (from 2b.2a review round 2, pre-existing) `scanReqGroupStat`
  (`jobqueue/db.go`) returns as its max the last sample in key order
  (`reqStatWindow.add` sets `maxVal` to each value it is given), not the
  numeric max: keys sort by value only when no sample is negative, so a
  req group with a sample of -1000 and one of 30 gets -1000 as its max, as
  `-1000` sorts after `30` in `reqStatKey`'s `%20d` form. No test pins this:
  a mutant making `add` keep a running max survives the package, as the
  bbolt oracle and the log store share the function. Owner: 2b.2b. Decide
  whether negative samples can occur, pin the current behaviour (or fix
  both stores together, keeping them equal), and add the pin; this pass
  does not change it.
  Decided in 2b.2b: a negative sample comes only from a client reporting a
  negative PeakRAM (runners report a process's RSS), and user-facing
  behaviour must not change, so both stores keep bbolt's max, the last
  sample in key order, and the log store's merge of `history.bolt`, sealed
  and open segment samples keeps that order (`mergeReqStatValues`).
  `TestStoreFoldLearnedKeyOrderMax` pins it: samples of 5000MB and -1000MB
  learn 300MB (the rounding), where a running max learns 5100MB, on bbolt,
  and on the log store once folded, sealed and reopened (mutant keeping a
  running max in `reqStatWindow.add`, killed).
- [x] (from 2b.2a review round 3) `logStore.viewHistory` and
  `logStore.viewHistoryKeys` (`jobqueue/store_history_bolt.go`) copy the
  overlay entries under `s.mu` and only then take the published segment
  index (`s.segs()`), so a segment sealed meanwhile, whose completions'
  overlay entries are dropped after it is published, still has each of
  them in the copy or the index. No test pins that order: mutants taking
  the index before copying the overlay survive the package, as nothing
  yet seals a segment while a query runs. Owner: 2b.2b. Once the folder
  seals segments and drops their overlay entries, add a test in which a
  query (both a rep group query and a by-keys one) runs while a segment
  seals and its overlay entries are dropped, and sees each completion
  exactly once, and check that it fails with `s.segs()` taken before the
  overlay copy in each function.
  Done in 2b.2b: `logViewHistoryHook` is called by both between the overlay
  copy and taking the index, and `TestHistoryQueriedWhileSealing` seals the
  open segment from it during a rep group query and a by-keys query, each
  finding all 20 completions once (mutants taking the index before the
  overlay copy, the seam between them, killed in each function).
- [x] (from 2b.2a review round 3) `logStore.addSegment`
  (`jobqueue/store_history.go`) publishes the new index
  (`s.segments.Store`) before it invalidates the learned requirements of
  the req groups the segment gave a new sample (`reqStats.invalidate`), so
  a load between the two cannot cache, as current, requirements read from
  the old index. No test pins that order: a mutant invalidating first
  survives, as the window is reachable only by a load racing the
  folder's `addSegment`. Owner: 2b.2b. Once the folder calls
  `addSegment`, add a seam between the publish and the invalidation (or
  one in a load that holds it open across the add) and a test that a load
  there of a req group the segment gave a new sample does not leave its
  requirements current without that sample; check that it fails with the
  two steps swapped.
  Done in 2b.2b: `logSamplesPublishedHook` is called between the publish
  and the invalidation, and `TestHistorySegmentPublishedBeforeInvalidate`
  loads q's requirements from it as a segment adding a 5000MB sample is
  published, requiring them current only with that sample (mutant
  invalidating before the publish, the seam between them, killed).

- [x] (from 2b.2b) Optional, carried from the 2b.2 entry on two
  differences from bbolt: the in-memory reverse dep group index keeps a
  completed key, and now a removed one (`applyRemovedDeps`), for as long as
  the manager runs, though once sealed the segments' postings answer for
  it. Dropping a key that is not live from it once a seal holds its
  postings would bound that memory by the seal age (1h). Not taken in
  2b.2b, as it changes no answer. Owner: 2d.2 (E6 compact), which bounds
  the store's other ever-growing state, or the orchestrator if it routes it
  elsewhere.
  Closed 2026-11-29 in 2d.2 without a change: compact runs offline, so it
  cannot bound a running manager's index, and every open, compaction's
  included, already rebuilds that index from live specs and the
  checkpoint backlog's spec copies alone, so a restart bounds it. Dropping
  keys once sealed would be a running-manager memory optimisation that
  changes no answer; route it to a memory item if a soak shows it matters.
- [x] (from 2b.2b) The overlay now holds every completion and rglookup
  until its segment seals (up to `histSegmentAge`, 1h, or
  `histSegmentBytes`, 256MiB of records), where Phase 1 dropped them each
  fold. Two costs follow. Queries: a history query copies the overlay's
  entry pointers under the store's read lock (`viewHistory`, now one
  `maps.Clone`), and one that decodes an overlay entry indexes the whole
  copy's frames once (`indexOverlay`) and decodes overlay entries in full
  (the 1f.11 entry above), so they cost O(overlay) per query, about an hour
  of completions; `wr status -l 1` on a rep group archived in the last hour
  decodes all of its unsealed completions (`TestReliable4StatusLimitPushdown`
  now seals its seeded history to keep its old-history premise). Memory:
  each unsealed rglookup takes about 200 bytes across the overlay's two
  rglookup maps, the open segment's footer builder and its drop list, and
  each completion a little more, so an hour of a soak-rate add burst (about
  a million rglookups) holds on the order of 200MB until the seal. 2b.2b's
  benchmarks (fresh stores, short runs) show neither. Owner: 2b.3, which
  makes these queries independent of history size: measure a status query
  and the heap during an hour of production-rate adds and archives, and, if
  either shows, seal on the overlay's size as well (a third seal trigger),
  bound the copy by rep group, or read overlay facets without a full
  decode; the orchestrator decides if the seal triggers need a spec change.
  Resolved in 2b.2b's review fix, not 2b.3: the cause was the design, not
  a missing bound. Each fold now commits into the open segment durably and
  queries read it through what memory holds of its footer so far (a map per
  footer section, D2), so each fold drops what it folded from the overlay,
  as Phase 1's did, and F, `dropped` and checkpoints' `histFrom` move per
  fold. Measured with the 2b.2b review's probe (150,000 archived jobs of
  1KB commands in 10 rep groups, folded, not sealed) against 0723321b, 3
  interleaved runs each (base, then this fix): a limit-1 status query took
  79-93ms and 48-72ms, decoding 1 job in both; a count-only status query
  34-45ms and 18-30ms; the store's read lock per history query was held
  0.7-2.9ms and 0.30-0.35ms; the heap grew 18MB and 16-17MB after the fold
  (about 6MB of which is the process-wide zstd encoder the fold's blocks
  start, which base starts at its first checkpoint); the first checkpoint
  took 478-497ms and 512-549ms, writing 76 bytes in both, and the second
  3-4ms in both; a reopen took 58-69ms and 137-145ms, and the first fold
  after it 13-16ms and 93-96ms (it freezes the open segment's 150,000 keys
  and rglookups, which recovery reads unfrozen), with the heap 8MB above
  the closed store's in both; and a fold of 20,000 archives, after 100,000,
  took 2.6-2.7s and 0.30-0.31s.
  `TestReliable4StatusLimitPushdown` seeds fold-only (open segment) history
  again, and runs every case on sealed history too.
- [x] (from 2b.2b review) Blocking: the first pass of 2b.2b kept every
  completion and rglookup in the overlay until its segment sealed (up to
  1h), with F and checkpoints' `histFrom` at the last seal, which regressed
  Phase 1, where each fold dropped what it folded. Measured on 150,000
  archived jobs of 1KB commands in 10 rep groups, folded and not sealed:
  a limit-1 status query took 300-330ms and decoded 16,001 jobs (87ms and 1
  at 0723321b); the heap grew 105MB after the fold (18MB); every checkpoint
  until the seal took 2.5-3.1s and wrote 13.4MB (0.5s and 76 bytes); a
  reopen took 407ms plus a 1.6s refold, leaving 110MB of heap (63ms, 10MB);
  each history query held the store's read lock 2.8-3.3ms cloning the
  overlay (0.7ms). And `seedArchivedJobs` sealed what it seeded, so
  `TestReliable4StatusLimitPushdown` saw only sealed history; seeded
  fold-only, 8 of its assertions failed. Fixed: D2's design, test 5 (a map
  for the keys folded since the last seal), with the open segment's written
  prefix made durable and recoverable, so F moves per fold as in Phase 1:
  each fold commits into the open segment (it ends its block, appends a
  fold frame of the footer changes it makes and its position, and fsyncs),
  then adds those changes to the in-memory `histOpen`, which every
  history query reads as a segment (`histIndex.open`), then drops what it
  folded from memory. Recovery keeps the `.hist.tmp` to its last whole fold
  frame (`loadHistOpen`), reading frames with `wal.ScanFrames`, which checks
  a block's CRC without decompressing it. The option of keeping the wal
  from the last seal instead of copying it into each backlog was not taken,
  as a reopen would still fold up to an hour of the log again. Backups ship
  sealed segments alone, so between seals a tick ships the checkpoint made
  last before the last seal, which the store keeps for it, and a backup
  lacking `VERSION` has the open segment sealed first (spec E4, steps 2
  and 4); the self-contained tar carries the open segment to its last
  commit. Spec "Folder and history", Recovery, Checkpoints, E4, C6 test 2,
  D1 and D2 (and its test 2) say so. Tests:
  `TestReliable4StatusLimitPushdown` on fold-only and on sealed history,
  `TestHistSegmentTmpRefolded` (D2 test 2, a torn tail cut back to the last
  fold frame), `TestHistSegmentSealCutShort`,
  `TestHistSegmentWriteFailureRefolded` (a failed commit keeps the earlier
  ones readable), `TestLogStoreCheckpointOpenSegment` (C6 test 2),
  `TestLogStoreIncrementalBackupBetweenSeals`, `TestScanFrames`, and the
  restored `TestStoreFoldBacklogCapacity` case and a check that a seal
  clears the open segment's samples (`TestHistSegmentSealClearsOpenSamples`),
  two non-blocking review findings, and, from the fix's own mutation pass,
  `TestHistFooterBuilderFreezes` (the open segment's keys and rglookups
  frozen into sorted slices answer as maps do), `TestHistSegmentReadAfterSeal`,
  `TestHistSegmentOpenTmpLeftovers`, `TestHistSegmentFoldFrameOfMissingBlock`,
  `TestStoreFoldModifyDropsSealedLookups`,
  `TestLogStoreSelfContainedBackupOpenSegment` and a fold-only case of
  `TestStoreRemovedDependentPostings`. The open segment's keys and
  rglookups are kept as a sealed footer keeps them, in sorted slices, once a
  freeze merges the maps of those added since (spec D2), as maps alone took
  about 110 bytes a completion with its rglookup, twice the probe's heap
  growth at 0723321b.
- [ ] (from 2b.2b review) Check the open history segment's writeback on
  NFS. Each fold commit now fsyncs the `.hist.tmp` (written through a
  `backupCopyWriter`, paced every `backupCopySyncBytes`, 1MiB, with its
  pages kept cached), as Phase 1's fold committed `history.bolt`, and a
  seal writes the footer (about 46MB for a 256MiB segment) and fsyncs
  once. Measure reservations' wal sync tails during a backlog's folds and
  during a seal on NFS, against the backup copy's incremental-fsync fix
  (`.docs/bugfixes/261111-reserve-tail-nfs-4766eb70.md`), and pace the
  footer's write if a seal holds the wal's syncs. Owner: phase2-gate.
- [ ] (from 2b.2b review fix) Incremental backups now trail the store by up
  to `histSegmentAge` plus `checkpointInterval` between seals (spec E4,
  step 4), as Phase 1's put-off `history.bolt` copies made them trail, so a
  restore replays up to about an hour of wal and folds it again. Measure a
  restore's time and memory from a backup taken just before a seal of a
  production-sized open segment. Owner: phase2-gate.
- [ ] (from 2b.2b review fix) A reopen now reads the open history segment's
  fold frames and rebuilds its footer so far in memory (`loadHistOpen`),
  and the first fold after it freezes it: 137-145ms and 93-96ms with
  150,000 completions and rglookups in the open segment, where 0723321b's
  reopen took 58-69ms and its first fold 13-16ms (the 2b.2b review probe;
  0723321b loads every folded key's seq from `history.bolt` instead, so its
  cost grows with all of history, not an hour of it). Measure both with a
  production-sized open segment (about 300,000 completions and 1.2 million
  rglookups) on the gate's NFS, and if they matter, write the frozen key
  index and rglookups into the open segment at each freeze, so recovery
  reads them rather than rebuilding them. Owner: phase2-gate.
- [x] (from 2b.2b review, 2026-11-28) Must be fixed before the branch
  ships. With 2 million completions in history and normal 256MiB seals, a
  warm `--limit 1` status query of a 40,000-job rep group takes 790-980ms
  on the 2b.2b tree against 230-345ms on base 0723321b, and the first
  query after a reopen 1.0-1.25s against 0.29-0.39s. With
  `histFooterCacheBytes` at 1GiB the 2b.2b tree takes 150-210ms, so the
  cause is the 64MiB footer section cache thrashing once the sealed
  segments' key index sections outgrow it (at 1 million completions the
  2b.2b tree is faster: 72-92ms against 118-180ms). See the 2a.1 review
  round 4 entry, resolved by 2b.1 at 64MiB, and the 2b.1 review entry on
  end time sections cycling the same cache. Owner: 2b.3; resize the cache,
  bound what a limited query reads, or both, and measure at 2 million.
  Resolved 2026-11-28 in 2b.3 by bounding what a limited query reads, the
  cache left at 64MiB. The thrashing sections were every rep group's
  rglookups (4 a completion in the probe, as in production), which each
  segment's footer held in one section, read by reading the whole footer.
  Each rep group's rglookups are now a frame of their own, and the query
  reads each entry's facets from per-16-block facets frames rather than
  its record (spec D2, D3), so it reads one record block for `--limit 1`.
  Measured with the review's probe (2 million completions, 4 rglookups
  each, normal seals: 6 sealed segments and an open one), 4 interleaved
  rounds, 0723321b / 80a45034 / 2b.3: the first query after a reopen took
  285-398ms / 1.06-1.19s / 146-161ms; the other rep groups' queries,
  first and repeated, 243-422ms / 783-1,117ms / 117-172ms; a reopen took
  1.34-1.51s / 1.41-1.66s / 1.01-1.40s, its first fold 1.08-1.60s /
  544-628ms / 510-569ms, and the heap grew 159-164MB / 82MB / 87MB over
  them. Reads per `--limit 1` query (80a45034 / 2b.3): 342-343 record
  blocks / 1; footer sections read cold 4 (whole footers) / 29-38
  (rglookup and facets frames), warm 4 / 0; cache after 5 queries 49MB /
  5MB; RSS 462MB / 216MB. What is left grows with the rep group in memory
  only: about 3us a key, mostly looking each key up in every segment's key
  index (see the new entry below).
- [x] (from 2b.2b review fix, 2026-11-28) A backup whose content came from
  another history can still count as continued. `startBackupAgain` now
  re-ships every sealed segment once, but it fires only when the store's
  local wal files do not continue the backup. If the store's first local
  wal file is at or before the backup's newest checkpoint number
  (`needsNoneBefore`), for example a store restored from an older point
  whose checkpoint number matches the backup's, the backup counts as
  continued and its checkpoint, wal and segments can mix two histories,
  as Phase 1's could. Detecting this needs a store or history identity
  recorded in the backup. Owner: 2c.1 (E4).
  Resolved 2026-11-29 in 2c.1 by the store identity (see the 1f.5 entry
  above): a store restored from an older point through a self-contained
  backup gets a new identity, so its first tick deletes the backup's files
  and makes it again whatever `needsNoneBefore` says;
  `TestLogStoreIncrementalBackupIdentity` builds that case, with the
  restored store's first local wal file at or below the backup's
  checkpoint, as many sealed segments as the backup and no
  `errBackupAhead`. `startBackupAgain`'s re-ship of every segment now
  matters only for a backup made before identities.
- [x] (from 2b.2b review round 6, 2026-11-28) `errBackupAhead`'s base
  text (`jobqueue/store_backup_tick.go`) says the backup "holds a
  checkpoint or wal file this store has not reached", but it now also
  fires for history segments. Say "checkpoint, history segment or wal
  file". Owner: 2b.3.
  Resolved 2026-11-28 in 2b.3: the error and its comment say "checkpoint,
  history segment or wal file"; tests match it with `ShouldWrap`, so none
  changed.
- [ ] (from 2b.3, 2026-11-28) A limited history status query now reads
  one record block for `--limit 1` and no footer section when warm, but
  it still visits every key of its rep group in memory: it gathers the
  rep group's rglookups and looks each key up in the key index of every
  segment, newest first, about 130ms for a 40,000-job rep group over 7
  segments, of 2 million completions (230-345ms on 0723321b). It grows
  with the rep group and the segment count, not the records read. Only
  counts kept per rep group and class could remove it, which the
  validity rules of rglookups, superseded records and live keys make
  costly to keep exact. Owner: phase2-gate, whose `wr status -i` timing
  on the converted production fixture judges it.
- [ ] (from 2b.3 review, 2026-11-29) A rep group whose jobs complete
  scattered among others' spans many facets frames. With 2 million
  interleaved completions, a 40,000-job rep group's facets take 54MB of
  the 64MiB footer cache: its first `--limit 1` query reads all 1,288 of
  its facets frames in 358-409ms, and a warm one takes 171-214ms, against
  1.19-1.59s on 80a45034. Past about 2.4 million interleaved completions
  its facets no longer fit, so every such query reads every facets frame
  its rep group spans again: the cost grows with the history completed
  during the rep group's lifetime, though it stays 3-8 times below
  80a45034's. Owner: phase2-gate; judge it on the converted production
  fixture, and if it matters, keep facets per rep group or size the cache.
- [ ] (from 2b.3 review, 2026-11-29) An entry without facets, whose
  StartTime or EndTime UnixNano cannot hold, has its facets read from its
  record (`histFacetReader.facets`, `jobqueue/store_facets.go`), reading
  and decompressing its block for each such record, where the query
  before 2b.3 read each block once for all its records. Only zero or out
  of range times take this path. Owner: phase2-gate; if converted
  production history has many such entries, read each block once.
- [ ] (from 2b.3 review, 2026-11-29) Each sealed segment's map of rep
  group to postings offset clones its rep group names
  (`histIndex.add`, `jobqueue/store_history.go`), so memory grows with
  every (segment, rep group) pair: 5MB more on the 2 million completion
  probe, unmeasured with many distinct rep groups. Owner: phase2-gate;
  measure on the converted production fixture, and share one copy of
  each name across segments if it matters.
- [x] (from 2b.3, 2026-11-28) A converted store answers a limited query
  of history that `history.bolt` holds by reading each entry's record
  there, as bbolt does, until 2d.1 converts into segments. Owner: 2d.1.
  Done 2026-11-29 in 2d.1: a conversion writes segments, so a converted
  store's limited queries read facets as any store's do, and the code
  reading `history.bolt` entries is gone. `TestStoreConvert` compares
  `retrieveOldestCompleteJobsByRepGroup` with bbolt's for every rep group,
  with the history in one segment and with each record in its own.
- [ ] (from 2b.3, 2026-11-28) Segments sealed before 2b.3 (footer
  version 1, rep group postings in the footer) are refused as corrupt,
  and an open segment's fold frames written before it are cut as torn,
  losing what they held if the wal before F is gone: no released wr wrote
  either, but stores built by this branch's earlier commits, such as soak
  or gate stores, cannot be reopened by it. Owner: orchestrator (rebuild
  any such store with this commit or later).
- [x] (from 2b.3 review round 2, 2026-11-29) `TestLogStoreSelfContainedBackup`
  failed once (store_backup_test.go:357: the tar held `00000001.hist.tmp`)
  under load about 9; a load-matched A/B gave 0/15 failures on both
  80a45034 and the 2b.3 tree. Likely cause, from 2b.2b: the folder folds
  every `foldInterval` (1s), so setup slower than that leaves an open
  segment the test does not expect. Stop the folder in the test or allow
  the `.hist.tmp`, after reproducing it. Owner: 2c.1.
  Resolved 2026-11-29 in 2c.1. Reproduced every time by waiting
  3 x `foldInterval` after the writers warm up: the folder folds the
  writers' archives into an open segment, which the tar holds as
  `00000001.hist.tmp`. Spec E5 test 1 allows history files there, and the
  open segment is one, so the test now requires `VERSION`, one checkpoint,
  wal files, `history.bolt` and at most one open segment, plus any sealed
  ones, and passes with and without the wait. Stopping the folder was
  rejected: the test is of a backup while writes go on.
- [x] (from 2b.3 review round 2, 2026-11-29) Spec and code tidy-ups:
  spec.md's "40 bytes a key" for the open segment's sorted key index is
  now 56 (`histBuiltEntry` gained `start` and `class`; about 4.8MB more
  an hour of production completions); one spec line near the D2 layout
  is 125 columns; `histIndex.segment(n)` ignores its binary search's
  `found` result (safe while `repGroups` only names indexed segments, but
  a miss would return the wrong segment); no test pins that a version-1
  footer is refused. Owner: 2c.1.
  Resolved 2026-11-29 in 2c.1: spec D2 says 56 bytes a key (16 key, 8
  seq, 8 block and index, 16 end and start, 4 class and 4 padding) and its
  long lines are rewrapped, as is one in C3's "Claims"; `histIndex.segment`
  reports whether it found the segment and `repGroupPosting` fails with
  `errHistSegmentNotIndexed` on a miss (`TestHistIndexSegmentNotIndexed`,
  red when the miss returned a neighbour); `TestHistSegmentOpen` opens a
  segment whose footer says version 1 and requires `errStoreCorrupt` (red
  when version 1 was read).
- [x] (from 2c.1 review round 4, 2026-11-29) No test pins that
  `wipeOtherStoresBackup` keeps the other store's `IDENTITY` until last
  (spec E4 test 15: a crash leaves the backup "naming the other store
  until nothing of it is left"); mutant M29, deleting it with the rest,
  survives. Assert in the crash-at-each-op case that no `remove` of
  `IDENTITY` is recorded. Owner: 2c.2.
  Resolved 2026-11-29 in 2c.2: the crash-at-each-op case of
  `TestLogStoreIncrementalBackupIdentity` now requires that the ops
  recorded up to each crash, and those of the tick that completes,
  include no `remove IDENTITY`. M29 fails it (`[IDENTITY]` recorded).
- [x] (from 2c.1 review round 4, 2026-11-29) `forgetContents` keeps
  `segShipped` without a test noticing (mutant M5), which is equivalent
  only while no code deletes sealed segments locally. If compaction (E6)
  ever deletes them, reset it there and add a test. Owner: 2d.2 (E6
  compact).
  Closed 2026-11-29 in 2d.2 without a change: compaction deletes sealed
  segments only offline, under the store lock, and `segShipped` is the
  in-memory state of a running store's backup, which each open starts
  afresh from what the backup holds. A merged segment takes its run's last
  number, so no store ever has fewer sealed segments after a compaction
  than one, and the next tick after `forgetContents` sets `segShipped`
  again whenever any exists. M5 stays equivalent. A backup that holds the
  merged run's old segments keeps them, as the tick ships a number once;
  they hold the same history as the merged one.
- [x] (from 2c.2 review, 2026-11-29) Test-strength follow-ups for E5:
  (1) `TestClientBackupDBSelfContained` (E5 test 2) runs on a live-only
  store; add a variant with a sealed and an open segment (a probe showed
  the product restores them); (2) in
  `TestLogStoreSelfContainedBackupSegments`' fold-and-seal case, assert
  the `.hist.tmp` member equals the open file's prefix to its mark (a
  mutant copying the whole file survives, though restore cuts it back);
  (3) the tar's wal range `min(ckptFrom, folded.file)` survives a mutant
  using `ckptFrom` alone across the package: argue it redundant in the
  spec or add the test that needs it. Owner: phase2-gate.
  Done in pre-gate item 3
  (`.docs/bugfixes/261130-phase2-pregate-dd7315c3.md`): (1) and (2) are
  new assertions; (3) is redundant, as recovery replays no wal file before
  the checkpoint's `walFrom`, so the backup now starts its wal files there
  and spec "Location, lock, conversion, restore and backup" is amended
  2026-11-30.
- [x] (from 2c.2 review, 2026-11-29) Sixteen `/tmp/wr-store-backup-*`
  directories were left on the dev host, the newest from 07:31 that day,
  probably from aborted `openLogBackupFileInspector` runs. Find what
  leaks them and clean up on every path. Owner: phase2-gate.
  Done in pre-gate item 4
  (`.docs/bugfixes/261130-phase2-pregate-dd7315c3.md`): the test-only
  opener skipped its cleanup when a test failed an assertion before closing
  it or was killed; it now restores into a `newTestTempDir`, which
  `TestMain` removes at exit and a later run reaps after a kill.
- [ ] (from 2d.1, 2026-11-29) The prod-scale numbers in the 1f.8 entry
  were taken on local disk, as `/nfs/hgi` was full. Repeat them on NFS
  with `TestLogStoreStartupProbe` on a copy of
  `runstate-gate/fixtures/prod.db`: the conversion, which reads each
  completed job through a `Get` in rep group order (a random read where
  `jobscomplete` is not in the page cache), and the cold key index load.
  Owner: phase2-gate.
- [ ] (from 2d.1, 2026-11-29) Stores converted or folded by this branch's
  builds before 2d.1 hold `history.bolt`, which the open now refuses
  (`errStoreHistoryBolt`); no release wrote one. `1f8/prod-copy.db` (a
  1.8GB Phase 1 store, kept only for the 1f.8 measurement) can be
  deleted, and any soak or gate store still holding `history.bolt` must
  be converted again from its bbolt file. Backup directories written by
  those builds may hold `history.bolt` too: a backup no longer ships or
  deletes it, and a restore from one is refused, so make a new backup
  from the converted store. Owner: orchestrator.
- [ ] (from 2d.1, 2026-11-29) `ReadStore` (`dbstart`) reads complete jobs
  in key-sorted chunks of 1,000 (`readStoreChunk`), each chunk reading
  every segment block one of its keys is in. A conversion orders records
  by rep group and the folder by completion time, so on a converted
  production store each chunk reads about as many blocks as keys, about
  2,000 chunks of about 1,000 64KiB blocks. Not measured; reading in
  segment and block order would read each block once. Owner:
  phase2-gate, which runs `dbstart` on converted stores.
- [x] (from 2d.1 review round 3, 2026-11-29) `CompactDBFileStats`
  (`jobqueue/store_compact.go`) takes `dbFile` unresolved: it stats,
  locks and compacts the path as configured. When E6 makes it convert a
  bbolt file before compacting, through `convertBoltDB`, it must resolve
  a symbolic link at `dbFile` as `lockStoreResolving` does, keep the lock
  beside the configured path, and report progress in the upgrade sidecar
  beside the configured path, else the conversion renames the link
  itself and leaves the bbolt file at its target. Owner: 2d.2 (E6
  compact).
  Resolved 2026-11-29 in 2d.2: `CompactDBFileStats` takes the lock beside
  `dbFile` as configured, resolves a link with `resolveDBFile`, converts
  through `convertOnOpen` with the sidecar beside the configured path, and
  names the configured path in `errNotStoreDir`. `TestStoreCompact` covers
  a link to a bbolt file in another directory (converted and compacted at
  the target, link kept, lock beside the link, progress read beside the
  link) and a link to an unrecognised file (refused naming the link).
- [x] (from 2d.1 review round 3, 2026-11-29) `setLocalDBAside` and
  `syncLocalDB` (`cmd/cloud.go`) rename a `ManagerDBFile` that is a
  symbolic link itself to `dbFile + ".old"` and put the synced database at
  the link's path, so the link is replaced, not its target. This predates
  2d.1 and matches what bbolt's teardown did, so user-facing behaviour is
  unchanged, but it differs from E2's rule that the store works at the
  link's target. Recommend keeping it as it is, and saying so in the
  spec if kept. Owner: phase2-gate (decide or keep).
  Done in pre-gate item 6 (`.docs/bugfixes/261130-phase2-pregate-dd7315c3.md`):
  kept, after checking that develop's teardown renamed the link itself
  (`os.Rename(ManagerDBFile, ...".old")`) and that its `BackupDB` renamed
  the backup over it; spec E2 says so in an amendment dated 2026-12-01.
- [x] (from 2d.1 review round 4, 2026-11-29) Tidy-ups left by 2d.1, none
  blocking:
  - `linkedPath` (`jobqueue/store_open.go`): the `base == "." || ".."`
    branch is dead (mutant M32 equivalent); remove it.
  - `unreadableOr(err, cfg.dbFile)` in `store_open.go` names the resolved
    target in `ErrDBUnreadable`, where bbolt named the configured link.
    Name the configured path, as the other 2d.1 messages do.
  - The lock sits beside the configured path only, so two managers
    configured through different links to one target do not exclude each
    other, where bbolt's flock on the target did. Also take a lock at the
    target, or state the limit in E2.
  - `viewHistory` and `viewHistoryKeys` check `isClosed()` and then read
    without `closeMu`, so a close racing a read can surface a closed-file
    error instead of `errDBClosed`; bbolt's `View` serialised this.
  - Stale comments describing `history.bolt` as live:
    `store_segment.go` (about lines 130, 427, 724, 772, 1105-1115, 1170),
    `store_fold.go:75` and `store_seal.go:32`.
  - `jobqueue/store_history_bolt_test.go` now tests
    `store_history_read.go`; consider a clearer name when F5 removes the
    bbolt oracle.
  Owner: 2d.2.
  Resolved 2026-11-29 in 2d.2: the dead `linkedPath` branch is gone; the
  open names `dbFile` as configured in `ErrDBUnreadable` and
  `errNotStoreOrFile` (`TestStoreOpenSymlinkedDBFile`, red before naming
  the target), and a link that cannot be followed (an unsearchable
  target directory) is now `ErrDBUnreadable` naming it too, where it was
  the bare `lstat` error; the lock limit is stated in E2 (amended 2026-11-29: give
  every manager of a store the same `managerdbfile`), as a second lock at
  the target would be taken in a directory the store may not own; a
  history query that a close overtakes now returns `errDBClosed`
  (`closedOr`, `TestHistoryQueriedWhileClosing` through the new
  `logFrameReadHook`, red before with "file already closed"); the stale
  comments now speak of Phase 1's `history.bolt` in the past. The test
  file's name is left to F5, which removes the oracle it is named for.
- [x] (from 2d.2, 2026-11-29) `wr manager compact` now converts a bbolt
  file to a store directory, so `wrdev.sh compact-fixture`, which made a
  compacted bbolt copy of a fixture, makes a store directory instead and
  its closing `stat -c %s` reports the directory's size. F5 deletes the
  mode as planned; until then do not use it to make bbolt fixtures.
  Owner: 2e (F5).
  Done in 2e.1: the mode is deleted, and the scenarios that told how to
  make a fixture with it now name a copy of the bbolt file.
- [x] (from 2d.2, 2026-11-29) `CompactStats` and the exported
  `CompactDBFile` (no caller in the tree; its test compares its sizes with
  `CompactDBFileStats`') live in `jobqueue/db.go`, as does
  `compactBoltDBFile`, which only bbolt tests now call. F5, deleting
  `db.go`, must move `CompactStats` (used by `cmd/manager.go`) to
  `store_compact.go`, and decide whether `CompactDBFile` stays. Also
  (from 2d.2 review, 2026-11-29): `CompactDBFileStats` no longer returns
  stripped or unreadable counts, so `cmd/manager.go`'s `compactReport`
  clause for `JobsStripped` and `compactUnreadableReport` (with the
  `JobsUnreadable` warning that calls it) are unreachable; drop them, and
  those `CompactStats` fields, with the move. Owner: 2e (F5).
  Done in 2e.1: `CompactStats`, holding only `BeforeSize` and `AfterSize`,
  is in `store_compact.go`; `CompactDBFile` (no caller) and
  `compactBoltDBFile` went with `db.go`; `compactReport` reports the sizes
  alone and `compactUnreadableReport` is gone, with the two `cmd` tests of
  them (`TestManagerCompactReportsSizes` keeps the sizes); spec E6 now says
  compact reports nothing else, as nothing is decoded.
- [x] (from 2d.2 review, 2026-11-29) Spec decision: D2's footer dep group
  postings (`depGroups`, completions' DepGroups), its dep groups seen
  section and the in-memory dep group to segments index built from them
  are written by every fold and merge but read by no query (dependency
  resolution reads the reverse dep group postings, and `depGroupEverSeen`
  the depgroup records). Decide whether to drop them from the segment
  format and the index, which cost memory per dep group, or name the query
  that needs them. Owner: phase-2 gate (spec decision).
  Done in pre-gate item 2
  (`.docs/bugfixes/261130-phase2-pregate-dd7315c3.md`): no reader was
  found, so they are dropped from the footer (version 4), fold frames,
  the index and compaction; spec D2 amended 2026-11-30.
- [ ] (from 2d.2 review, 2026-11-29) `TestServerWebI`'s paginated search
  assertion ("paginated details … Search=true and limit=0",
  `jobqueue/serverWebI_test.go:1201`, expected 2 got 1) failed once under
  `make race` while concurrent mutant runs added CPU load; its collect
  loop gives each read a 100ms `SetReadDeadline`. An unloaded rerun
  passed. It is not a flake until a load-matched A/B (the same extra load
  before and after the 2d.2 change) shows it fails without the change
  too. Owner: phase-2 gate.
- [x] (from 2e.1, 2026-11-30) With one store kind, `storeKind`
  (`storeKindLog` alone), `ServerConfig.storeKind`, `forEachStore` and
  `WR_TEST_STORE` are vestigial, as is the change-ahead seam
  (`prepareJobChange`, `moveJobChangeAhead`, `discardJobChangeAhead`, the
  now empty `jobChangeAhead`): the log store prepares no handle. 2e.1 kept
  them, as removing them touches about 335 test lines and the A5 recording
  format (`store_record.go` maps bbolt's handles when replaying its
  recordings). Owner: orchestrator (remove, or keep as harmless).
  Done in pre-gate item 5
  (`.docs/bugfixes/261130-phase2-pregate-dd7315c3.md`): all removed, with
  `Job`'s `changesAhead`/`writeLocks` counting and `queueJobChangeAhead`
  renamed `queueJobChange`. Replay skips a recorded prepare, move or
  discard and replays `queueJobChangeAhead` as `queueJobChange`, so every
  committed bbolt recording and the Phase 0 prodsim recording still replay
  with no mismatch; spec A1, A2, A3, A5, C3 and F6 amended 2026-11-30.
- [x] (from 2e.1, 2026-11-30) The speed gate measures less of the store
  than at 1g.4. `db_bench_test.go`'s store-neutral benchmarks keep their
  names on the log store in `store_bench_test.go` (`AddJobs`,
  `UpdateJobState`, `ArchiveJobs`, `ModifyLiveJobsReverseLookup`, and
  `OwnMemoryAccounting`, `ServerStoreLimitGroups`), so 2g.4 compares them
  with `d1a4b6d7`'s bbolt ones; `ArchiveSpacedArrivals` (a bbolt commit-cost
  hook) and their bbolt write metrics are gone, and speed-full's big-DB
  scenarios (add-storm, archive-rate, archive-ceiling) were retired with
  bbolt, so `make speed-full` is `make speed`. Whether the log store needs
  big-DB speed scenarios is the question 1g.4's results left for the spec
  owner. Owner: phase-2 gate (2g.4).
  Decided at 2g.4's review (orchestrator, 2026-12-01, under the owner's
  ruling that speed-gate criteria are the orchestrator's to set but real
  slowdowns must not get through): yes. 2g.4 passed as specified, but no
  remaining gate times adds or archives against a production-sized
  history, and 9fe14c0e showed store-size costs do appear. Routed to the
  new gate item 2g.8 in [phase2-gate.md](phase2-gate.md).
  Done in 2g.8: add-storm, archive-rate and archive-ceiling are back in
  `wrdev.sh` and `make speed-full`, with archive-capacity, which offers
  more archives than production does so its rate can fall. Each converts a
  copy of its bbolt fixture to a log store aged to thousands of history
  segments outside the timed window, then times the store as before, in
  ms and us; a tree from before spec F5 runs its own version on bbolt.
  Against `d1a4b6d7` over 4 rounds no figure is worse, and a per-archive
  directory listing that the unaged store hid shows on the aged one
  ([results/phase2-gate-2g8.md](../results/phase2-gate-2g8.md)).
- [x] (from 2e.1, 2026-11-30) Two `wrdev.sh` scale gates lost their fixture
  generators with `boltOnlyTests`: dep-granularity-check's
  `TestDepGranularityFixture` and control-rpc-history's
  `TestReliable4SeedArchivedHistory` wrote bbolt buckets directly. On a tree
  without them each now fails NOT MEASURED, saying so; dep-granularity-check
  still measures a fixture a pre-F5 tree made (`WRDEV_DEPGRAN_DB`, which
  `make speed` sets to its baseline's), but control-rpc-history cannot run.
  Fix: seed both through the log store (a store-API generator, or a store
  directory written directly), or retire control-rpc-history. Owner:
  phase-2 gate (2g.6).
  Done in 2e.1 (review round 1): both generators write a log store
  directory. `TestReliable4SeedArchivedHistory`
  (`jobqueue/reliable4_history_seed_test.go`) writes the history into one
  sealed segment, each completion of RepGroup `hsrg` and looked up under
  `hsrg<n>`, as the bbolt seed's records were; `TestDepGranularityFixture`
  (`jobqueue/depgranularity_fixture_test.go`) adds the fixture through the
  store's add path and asserts every job is live, the waiters are the big
  group's reverse dependents, and the blocker group was never seen.
  dep-granularity-check copies a fixture directory or a pre-F5 bbolt file,
  and `make speed` no longer hands a tree its baseline's fixture. Run on
  this tree: control-rpc-history PASS (200,000 archived jobs; limit 31ms,
  suspend 240ms, resume -z 196ms, 18MB; status -z --limit 1 406ms, 0MB),
  dep-granularity-check PASS (peak RSS 254MB, recovery 215ms, add 351ms).
- [x] (from 2e.1 review rounds 1 and 2, 2026-11-30) `make speed` against
  `d1a4b6d7` fails on `BenchmarkRepGroupStatusDetails`
  (`jobqueue/status_summary_decode_test.go`), which 2e.1 moved from bbolt
  (`initDB`) to the default store: 1000 jobs 3.14ms to 14.46ms (+360%),
  10000 jobs 40.0ms to 147.0ms (+268%), B/op +124% and +94%, allocs/op -82%
  and -85% (12 rounds, p=0.000). Results:
  `<scratchpad>/impl2e1b/speed/run-1796007937/benchstat.txt`. Review round
  2 found this is a real, production-shaped slowdown of the detailed
  RepGroup status path, not a benchmark artifact. It persists with the
  history folded and sealed, as production's would be (20KB Cmd: 1,000 jobs
  16.9ms folded and 16.0ms sealed, 10,000 jobs 147ms and 150ms, against
  bbolt's 3.14ms and 40ms), with 0 full decodes but about 650 and 6,500
  segment block reads per summary. zstd decompression takes 55% of the CPU,
  CRC checks about 9% and pread about 9%. The cause: the summary needs only
  each record's small run state, but a segment block holds the full spec
  too, so every block with one of the group's records is read, checked and
  decompressed, where bbolt skipped the Cmd bytes on its mmap. Candidate
  fixes: keep run state in its own block stream or section per segment, or
  cache a per-rep-group usage summary per sealed segment. It MUST be fixed
  before the PR (owner ruling: real slowdowns must not get through), not
  accepted. Owner: phase-2 gate (2g.4).
  Done in `.docs/bugfixes/261130-phase2-pregate-dd7315c3.md` item 1: each
  record's facets now hold its usage (PeakRAM, PeakDisk, CPUtime and its
  times' zones; a zero StartTime has facets), so the detailed summary reads
  no record block; `make speed` against d1a4b6d7 passes, the benchmark
  3.24ms -> 0.67ms and 38.8ms -> 12.4ms (spec D2/D3 amended 2026-11-30).

- [x] (from 2e.1, 2026-11-30) `DEVELOPERS.md` still names what F5
  removed: the retired `wrdev.sh` modes, `db_bench_test.go`'s
  `BenchmarkArchiveSpacedArrivals` and bbolt metrics,
  `bigdb_copy_sync_test.go` (deleted, as no scenario copies a big DB any
  more) and `make speed-full`'s big-DB scenarios. Owner: 2e.2 (F6).
  Done in 2e.2: section 4 drops `remap-stall-check`; section 5 names the
  store's files instead of `db.go`, drops `BenchmarkArchiveSpacedArrivals`
  and the bolt write counts, drops the base recipe's `copyBigDBSynced`
  lines, says `make speed-full` is `make speed` and why, and lists
  structural tests that exist (the four it named were deleted with
  bbolt); hard rule 6 names the store's index, not `bucketRGEndTime`.
- [ ] (from 2e.1, 2026-11-30) The bbolt fixtures and recordings F5
  committed (`jobqueue/testdata/README.md`, "bolt/" and
  "store_record/bolt_*.rec") hold `storeDigest`s of bbolt's answers, which
  encode whole jobs, so a change to `Job` that changes its encoding fails
  `TestStoreConvert`, the compact and open tests that share its fixture,
  and the bbolt replays, and they cannot be made again without bbolt.
  `removed_methods.rec` already carried that cost. If it bites, compare
  decoded answers instead of digests. Owner: none (recorded risk).
- [ ] (from 2e.1, 2026-11-30) `TestDepGranularityResolutionMemory` failed
  once in 2e.1's first `make race` (M=2000 measured 0 bytes retained, so
  `big.growth > 0` failed) once its fixture moved from bbolt to the log
  store, whose folder folds the fixture's records in the background while
  the heap is measured. 2e.1 pauses the folder and flushes the store before
  measuring; the second `make race` passed. A load-matched A/B was not run:
  5 solo `-race` runs passed both with and without the change, so it is
  not shown that the change is what fixed it. Owner: phase-2 gate (watch
  for a recurrence).
- [x] (from 2e.1 review round 2 fixes, 2026-11-30) `TestReliable4ReportStorm`'s
  optional big DB (`WR_RS_DB`, `reliable4RSConfigureDB` in
  `jobqueue/reliable4_reportstorm_test.go`) copies a bbolt file to
  `$WRDEV_ROOT/reliable4_reportstorm_work_db`, which its first open now
  converts to a store directory, but its cleanup, its pre-run clearing and
  `wrdev.sh report-storm` remove that path and its backup with `os.Remove`
  and `rm -f`, which leave a directory behind. A second run then cannot
  copy over it and fails, and each run leaves a converted big store under
  `$WRDEV_ROOT`. Unrun: no run with `WR_RS_DB` set was made. Owner: 2e.2
  (F6), or whoever next runs report-storm with a big DB.
  Done in 2e.2: `reliable4RSRemoveWork` removes, before the run and in its
  cleanup, every path named `reliable4_reportstorm_work_db` followed by
  anything (the store directory, the `.bolt-pre-dev` file its conversion
  keeps, which would refuse the next conversion, the `.lock` and
  `.upgrade` files and the `_bk` backup directory) with `os.RemoveAll`;
  `wrdev.sh report-storm`'s fallback is `rm -rf` of the same names. Run
  with `WR_RS_DB` set to a copy of `testdata/bolt/convert.bolt` (200 jobs,
  20 runners, 60s): two runs in a row both PASS and leave nothing under
  `WRDEV_ROOT`; a third, with a store directory, `_bk` directory,
  `.bolt-pre-dev` and `.lock` planted first as an old run left them,
  passes and leaves nothing.

- [x] (from 2e.1 review, 2026-11-30) `developers/README.md` (lines 106-113)
  still documents the retired `wrdev.sh remap-stall-check` and
  `freelist-check` as gates. Owner: 2e.2.
  Done in 2e.2: the list keeps the two gates that remain and says the
  other two measured bbolt and were retired with it.

- [x] (from 2e.1 review, 2026-11-30) `developers/speedjudge/judge.go:353`'s
  `higherIsBetter` comment names archive-ceiling, a retired scenario.
  Owner: 2e.2.
  Done in 2e.2: it says throughput factors are what the retired scenario
  reported and recorded runs still hold (the judge's tests replay them).

- [x] (from 2e.1 review, 2026-11-30) `status_summary_decode_test.go:95-98`
  says the allocation check catches any full decode, but only a full
  decode that keeps its jobs allocates each record's Cmd. Owner: 2e.2.
  Done in 2e.2: the comment says "a full decode that keeps its jobs".

- [x] (from 2e.2) More text 2e.1 left naming bbolt or its tests:
  `developers/soak/README.md` listed the deleted `bboltexp/` helper and a
  freelist column in `restarts.tsv` that 2e.1 removed, and asked for a fixture
  with "a production-sized freelist"; `wr manager backup`'s help said what it
  does "on the bolt store"; and the comment on
  `TestDepGranularityDependencyKeys`
  (`jobqueue/reliable4_dependency_tx_test.go`) named two deleted tests. Done in
  2e.2: each now describes what exists. The backup help also says what `-p`
  writes, how to restore it, and that an older wr cannot open it.
  `cmd/conf.go`'s `managerdbbkfile` comment no longer says S3 backups need fuse
  mounts: they use the S3 API (`muxfys.S3Accessor`), as bbolt's did, whose
  `backupMount` was never set.

- [x] (from 2e.2) About 44 comments in non-test `jobqueue`, `cmd` and
  `internal` code still speak of "the bbolt store" or "bolt" (`grep -rni
  'bbolt store\|bolt store\|bolt ForEach'`, outside `store_convert*.go`).
  Many compare with what bbolt did, which stays true, but some describe
  it as present, such as `cmd/manager.go`'s `managerStartupStatusMessage`
  ("the rebuild is a bolt ForEach"). Owner: orchestrator (a comment sweep
  before the PR, or leave the comparisons).
  Done in 2e.2's review fix: a sweep of that grep, tests included, and of
  present-tense "bbolt does/keeps/holds" wording. Comments that described
  bbolt as present or were false are rewritten
  (`managerStartupStatusMessage` now describes the conversion's counting
  then `setPhaseTotal`; `jobChangeAhead`, `yieldQueueTurn`,
  `backupCopySyncInterval`, `s3Target.put`, `logStore.close`,
  `applyStoredLimitGroups`); comparisons that stay true are in the past
  tense. Test comments naming tests or files deleted with bbolt, and
  `db.go` line numbers, now name what exists, and `testdata/README.md`'s
  `removed_methods.rec` section says the recording can no longer be
  regenerated.

- [x] (from 2e.2 review round 2) The bbolt comment sweep missed some
  comments that still describe bbolt or deleted code as present:
  `cmd/manager.go:987`, `jobqueue/server.go:1840` and `:5557`,
  `jobqueue/client.go:1446`, `jobqueue/store_log.go:1019` and
  `:2127-2128`, `jobqueue/running_dependent.go:68`, `:80`, `:428` and
  `:462`, `jobqueue/behaviours.go:498`, `jobqueue/utils.go:190`,
  `jobqueue/depgroups.go:278`, `jobqueue/store_history.go:370` and
  `jobqueue/job.go:463`. Also "db file" wording for what is now a
  directory (`ErrDBUnreadable`'s message, `store_open.go` startup
  messages, the `Serve` godoc), DEVELOPERS.md §6's wal row (the writer
  also rotates at `walSegmentSize`), and the CHANGELOG's S3 move-aside
  ("copies" should be "moves"). Owner: the PR review stage.
  Done in pre-gate item 7 (`.docs/bugfixes/261130-phase2-pregate-dd7315c3.md`):
  each listed comment now describes the log store, or is in the past tense
  where it compares with bbolt, and the sweep also took in the other
  comments, tests included, that called the live jobs or history "the live
  bucket", "the complete bucket" or `history.bolt`, described bbolt
  transactions as current, or named deleted code (`db.decodeJob`,
  `db.archivedDecodes`, `db.archiveJob`, `archiveTxObserver`,
  `crash_mid_add_guard_bolt_test.go`, `bucketEndTimeToKey`,
  `bucketRGEndTime`, `bucketLGs`). `ErrDBUnreadable` now says "could not
  open the database", and the `Serve` godoc "creates a database". The startup
  messages ("created new empty db file", "recreated missing db file",
  "recreated corrupt (?) db file") are left: spec E2 keeps them word for
  word, and tests assert them. DEVELOPERS.md's wal row says the writer
  also rotates at 256MiB (`walSegmentSize`); the CHANGELOG says the S3
  backup object is moved, not copied.

- [x] (from 2g.6, 2026-12-02) `developers/soak/sweep.sh` no longer runs
  every `wrdev.sh` scenario: `bc4058ae` (2g.8) put add-storm, archive-rate
  and archive-ceiling back in `wrdev.sh` and added archive-capacity, but
  not to the sweep's `MODES` list, from which 2e.1 removed the first three
  with bbolt. 2g.6 ran them with a separate driver
  ([results/phase2-gate-2g6.md](../results/phase2-gate-2g6.md)). Fix: add
  the four to `MODES` with their fixtures (`$B/prod.db`, `$B/pristine10`,
  `$B/pristine6`) and their work directories under the sweep root, as the
  bbolt versions had. Owner: the PR review stage. Done in bugfix item
  "`developers/soak/sweep.sh` says it runs every `wrdev.sh` mode" of
  [261203-customdb-pr-review-16aa1ad7.md](../../bugfixes/261203-customdb-pr-review-16aa1ad7.md).

- [ ] (from 2g.6 review round 1, 2026-12-02) add-storm-lsf's adds pause
  for seconds when `/nfs/hgi` stalls, and it is not known whether the
  final store makes such stalls likelier than phase 1 did. In 3 of
  32 runs on the final store (the sweep's at 01:58 to 02:00, and
  rev1's runs 1 and 23), every in-flight add was held together for 1s to
  7.9s. The manager's "db writer" line put the longest wal fdatasync at
  up to 7.91s and "add wait" at up to 7.88s; in run 23 an independent
  fsync probe on `/nfs/hgi` took 0.9s to 3s at the same seconds while one
  on `/nfs/users` and a `/proc` watcher saw nothing, and the manager's
  goroutine dumps show adds waiting on durability with the wal writer
  and the folder both in fsync syscalls
  ([results/phase2-gate-2g6.md](../results/phase2-gate-2g6.md),
  "add-storm-lsf latency"). The 10s bound held, and adds must wait for
  durability, so nothing is to be fixed in the add path. Phase 1's seven
  runs had none over 726ms, too few to compare. Repro plan: run
  `developers/wrdev.sh add-storm-lsf` with
  `.docs/customdb/results/phase2-gate-2g6/rev1/aslrun2.sh`'s watchers
  alternately on this branch, on `8b7ccade` (phase 1) and on `d1a4b6d7`
  (bbolt), at least 15 runs each, interleaved so all arms see the same
  NFS, counting runs whose slowest add exceeds 1s alongside the
  `/nfs/hgi` probe's own stalls; an arm whose stalls outnumber the
  probe's points at its own I/O. Owner: the PR review stage.

- [x] (from 2g.6 review round 1, 2026-12-02) Returning a rep group's
  complete jobs fully decoded (`retrieveCompleteJobsByRepGroup`, which
  the status page's details search and other full-job reads use) is
  slower on the final store than on develop: medians of six interleaved
  rounds, 20KB commands, history folded into a segment, 19.9ms against
  `d1a4b6d7`'s 14.8ms at 1,000 jobs (+34%) and 226ms against 158ms at
  10,000 (+43%); phase 1's `8b7ccade` took 13.7ms and 116ms. About half
  the time is zstd decompression of segment blocks. No gate covers this
  path (2g.4's `BenchmarkRepGroupStatusDetails` times the summary,
  which is faster), and prodsim's `ws_details_first` p95 rose from 370ms
  (1g.6) to 985ms. Red command and evidence:
  `.docs/customdb/results/phase2-gate-2g6/rev1/details-ab-full.sh` with
  `details-ab-mkbench.py` (results in `rev1/details-ab/`;
  [results/phase2-gate-2g6.md](../results/phase2-gate-2g6.md), "Latency
  against 1g.6"). Route through bugfix, adding the benchmark to the speed
  gate. Blocks 2g.6.
  Done in bugfix item 15
  (`.docs/bugfixes/261130-phase2-pregate-dd7315c3.md`, commit `8871c158`).
  - **Fix:** completions are sorted by rep group at fold, blocks are read
    in parallel, a 64MiB block cache is added, and history blocks use S2
    instead of zstd.
  - **Speed gate:** `BenchmarkRepGroupFullDetails` is now in it. Cold
    reads are 1.42 and 1.44 times develop's (1.0ms and 2.2ms per 100-job
    rep group), accepted under the owner's 2026-12-03 fast-enough speed
    rule. Warm reads are about twice as fast as develop's.
  - **2g.6 rerun at `8871c158`:** the end-to-end search cost per job is
    level with phase 1's and below Phase 0's bbolt
    ([results/phase2-gate-2g6.md](../results/phase2-gate-2g6.md), "Rerun
    at `8871c158`").

- [ ] (from the 2g.6 rerun, 2026-12-03) The status page's search is far
  over the about-100ms interactive bar for large matches. A search sends
  `details` with `Search` set: a rep-group prefix, no state and no limit.
  `sendJobDetails` (`jobqueue/serverWebI.go`) builds every matching job's
  status, with std and env, before it writes the first reply.
  - **Latency:** in prodsim the first reply took about 2.5s at 20,000
    matching jobs and 5.1s at about 40,000 live jobs. A third `portal`
    search had no reply within prodsim's 6s window, so prodsim
    understates the largest searches: its web actor gives up after one
    simulated minute.
  - **Not a phase 2 regression:** the end-to-end cost per job is level
    with or below earlier stores. It was a median 125ms per 1,000 jobs at
    `8871c158`, against 134ms in 1g.6 and 152ms in Phase 0's bbolt
    recording run. Phase 1 soaks had `portal` searches of 2.0s to 8.9s.
  - **Heap spike:** heap in use rose to 2,144MB and RSS to 2,264MB just
    after the first `portal` search, from about 600MB. That attribution
    rests on timing, since no heap profile was taken. Phase 1 shows the
    same pattern: 1g5fix's B1-normal reached 1,223MB heap and 2,563MB
    RSS, and A1-nohistbk 1,705MB and 2,692MB, after their `portal`
    searches.
  - **Evidence:** `.docs/customdb/results/phase2-gate-2g6/rerun/prodsim/`
    (`calls.tsv.gz`, `events.tsv`, `samples.tsv`, `searchjoin.py`,
    `searchrate.py`) and [results/phase2-gate-2g6.md](../results/phase2-gate-2g6.md),
    "`ws_details_first` at `8871c158`".
  - **Possible fix:** stream the statuses as they are built, or page
    them, and bound what one search holds in memory.

  Owner: a follow-up branch after the customdb PR, not this PR (routed
  by the orchestrator, 2026-12-03).

- [ ] (from spec-free PR review pass 8, 2026-12-17) A `Client.BackupDB`
  riding out a manager outage cannot resume a streamed backup after a lost
  reply. If the reply to a chunk request is lost and the client sends the
  request again, the manager has already moved the stream past that chunk,
  so `backupStreams.checkout` (`jobqueue/backup_stream.go`) finds
  `st.offset != offset`, ends the stream and returns
  `errBackupStreamOutOfStep`. The backup then fails cleanly rather than
  resuming. Nothing is corrupted: `stageBackup` (`jobqueue/client.go`)
  removes the partial download and leaves the file at the backup path as
  it was, and the user can run the backup again.
  - **Possible fix:** let a request for the chunk just served be answered
    again (keep the last chunk until the next request moves past it), or
    have the client restart the stream from 0 on
    `errBackupStreamOutOfStep`.

  Owner: deferred by the orchestrator, 2026-12-17; a follow-up branch
  after the customdb PR, not this PR.
