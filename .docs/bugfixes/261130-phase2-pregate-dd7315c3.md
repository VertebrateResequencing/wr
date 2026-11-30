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
- [ ] D2's footer dep group postings, dep groups seen section and the
  in-memory dep group to segments index are written by every fold and
  merge but read by no query. Decision (orchestrator, internal format not
  yet released): drop them from the segment format and index, unless a
  query is found that needs them (incidentals.md, 2d.2 review).
- [ ] E5 test-strength follow-ups: backup of a store with sealed and open
  segments via `TestClientBackupDBSelfContained`; `.hist.tmp` member equals
  the open file's prefix to its mark; the tar's wal range
  `min(ckptFrom, folded.file)` (incidentals.md, 2c.2 review).
- [ ] `/tmp/wr-store-backup-*` directories leak on the dev host, probably
  from aborted `openLogBackupFileInspector` runs; clean up on every path
  (incidentals.md, 2c.2 review).
- [ ] Vestigial single-kind seams: `storeKind`, `ServerConfig.storeKind`,
  `forEachStore`, `WR_TEST_STORE` and the change-ahead seam. Decision:
  remove, keeping A5 recordings replayable (incidentals.md, 2e.1).
- [ ] `cmd/cloud.go` `setLocalDBAside`/`syncLocalDB` replace a symlinked
  `ManagerDBFile` rather than its target. Decision: keep the behaviour (it
  predates this work and matches bbolt's teardown) and say so in spec E2
  (incidentals.md, 2d.1 review round 3).
- [ ] Leftover bbolt comment sweep and wording items from the 2e.2 review
  round 2 (incidentals.md, last entry).
- [ ] `flatZoneOf` in `jobqueue/store_flat.go` caches only the last zone it
  decoded, so records whose start and end zones alternate (jobs running
  across a GMT/BST change) build a new `time.FixedZone` per decode:
  `BenchmarkRepGroupStatusDetails` with alternating zones went from 64 to
  3,304 allocs/op at 1,000 jobs. Cache a few zones (incidental from item 1
  cycle 2).
