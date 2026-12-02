# Phase 2 gate item 2g.8: add and archive speed at production history size

Item 2g.8 of [phase2-gate.md](../phases/phase2-gate.md): restore speed
scenarios that time adds and archives against a production-sized history
on the final store, keep them in `wrdev.sh` and `make speed-full`, and
compare them with `d1a4b6d7` on the bbolt fixtures as 1g.4 did. Each of
adds/s and add p99 at 700 clients (add-storm, `prod.db`), archives/s and
archive p99 (archive-rate, `pristine10`) and the archive ceiling
(archive-ceiling, `pristine6`) may be no more than 10% worse.

**Verdict: PASS.** Over 4 interleaved rounds per tree, on log stores aged
to 3,578 to 4,659 history segments, no figure is worse on the final store.
The rates are equal or higher, and every latency figure is equal or lower:

| Scenario (fixture) | Figure | `d1a4b6d7` (bbolt) | This branch (aged log store) | Change |
| --- | --- | --- | --- | --- |
| add-storm (`prod.db`) | adds/s at 700 clients | 351.9 | 349.4 | ~ (-0.7%, p=0.343) |
| add-storm | add p50 ms | 3 | 3 | ~ (p=1.000) |
| add-storm | add p99 ms | 134 | 16 | -88.06% (p=0.029) |
| add-storm | add max ms | 204 | 156.5 | ~ (-23%, p=0.200) |
| archive-rate (`pristine10`) | archives/s at 660 archivers | 173.8 | 173.8 | ~ (all equal) |
| archive-rate | mean ms | 1 | 0 | -100.00% (p=0.029) |
| archive-rate | p99 ms | 2 | 1 | -50.00% (p=0.029) |
| archive-rate | max ms | 17.5 | 13.5 | ~ (-23%, p=0.400) |
| archive-ceiling (`pristine6`) | archives/s at 1,143 archivers | 494.5 | 496.8 | +0.46% (p=0.029) |
| archive-ceiling | throughput factor (1,143 over 20) | 56.66 | 56.70 | ~ (p=0.343) |
| archive-ceiling | p99 ms at 1,143 | 121 | 1 | -99.17% (p=0.029) |
| archive-ceiling | max ms at 1,143 | 207.5 | 14.5 | -93.01% (p=0.029) |
| archive-capacity (`pristine6`) | archives/s at 1,143 archivers, 200ms think | 5,020 | 5,673 | +13.01% (p=0.029) |

Medians of 4 rounds per tree; changes are benchstat's, `~` not significant
at p < 0.05 (4 rounds per side give a least p of 0.029). Base prints whole
ms, so the two trees are compared in whole ms (see Units). `speedjudge
-threshold 10 -alpha 0.05` on the pooled rounds reports no regression and
`speed.sh` printed PASS. Every round of both trees also met each
scenario's own thresholds, with 0 slow adds, 0 adds or archives over the
60s client floor and 0 errors.

The log store's latencies in us, which future log-store comparisons judge
(medians, with the 4 rounds' range):

| Scenario | mean us | p50 us | p99 us | max us |
| --- | --- | --- | --- | --- |
| add-storm (700 clients) | 4,270 (3,992 to 5,042) | 3,645 (3,455 to 3,683) | 16,738 (14,414 to 25,507) | 156,963 (73,286 to 264,512) |
| archive-rate | 903 (895 to 931) | 834 (825 to 865) | 1,820 (1,775 to 1,859) | 14,092 (4,587 to 16,746) |
| archive-ceiling (1,143) | 931 (927 to 937) | 804 (801 to 809) | 1,932 (1,913 to 1,947) | 14,898 (11,879 to 22,307) |

On the 6-segment stores of this item's first run, head's add p99 read 11ms
and add max 57 to 210ms, against 16ms and 73 to 265ms here; those runs were
hours apart, so this is not a measured slowdown, but a later comparison of
the add path should run on aged stores, as these scenarios now do.

Inputs and outputs:
[benchstat.txt](phase2-gate-2g8/benchstat.txt) (the pooled comparison),
[base.scenarios](phase2-gate-2g8/base.scenarios) and
[head.scenarios](phase2-gate-2g8/head.scenarios) (each round's figures, in
run order), [scenarios.txt](phase2-gate-2g8/scenarios.txt) (each round's
copy, conversion, summary and verdict lines), and
[host.txt](phase2-gate-2g8/host.txt) (load and `/tmp` free space each
minute).

### What the rates can show

The first three scenarios' throughput figures are bounded by the load each
offers: 700 clients adding once per 2s offer 350 adds/s, 660 archivers once
per 3.8s offer 173.7 archives/s, and 1,143 archivers once per 2.3s offer
497 archives/s. Both trees achieve the offered rate, so those rates can
only fall when a store cannot keep up with that load. A slowdown that
leaves it keeping up shows in the latency figures, which is where the two
stores differ. This is how the scenarios were built in reliable4, and 1g.4
judged them the same way.

`archive-capacity` adds a figure that can fall before a store stops keeping
up with production: `wrdev.sh archive-capacity` runs archive-ceiling's test
with a 200ms think time and two 60s phases, so its 1,143 archivers offer
5,715 archives/s, and the speed gate judges its achieved rate, higher being
better. bbolt achieved 5,020/s and the log store 5,673/s (99.3% of the
offer). As each archiver archives synchronously after its think time, the
rate also falls by about latency over think time: 2ms more per archive
costs 1%. Base runs it unchanged, as `d1a4b6d7`'s archive-ceiling test takes
its think time, phase length and archiver counts from the same environment
variables, so it is compared with base as well as between later trees.
add-storm's load was not raised, as more clients would time the client
harness.

## Design

The retired scenarios ran in process: add-storm served a real server over a
real socket to real clients, and archive-rate and archive-ceiling called the
bbolt store's `archiveJob` directly, on a copy of a bbolt fixture opened
through `initDB`. The restored ones keep those shapes and change only the
store under them:

- Each copies its bbolt fixture (synced to disk, through the restored
  `copyBigDBSynced`) and converts the copy to a log store by opening and
  closing it through `openStore`, the conversion a manager's first start
  runs. It then deletes the bbolt copy the conversion keeps and syncs the
  filesystem again, so the timed window opens on the converted store with
  no conversion writeback pending (`convertBigDB` in
  `jobqueue/reliable4_bigdb_store_test.go`).
- add-storm then serves the real server on that store, with backups forced
  on, as before. archive-rate opens it with backups off and archive-ceiling
  with backups on, and their archivers call `archiveCompletion`, the store
  call the server's archive handler makes, with fresh complete jobs as
  before.
- The test names, environment variables and summary-line keys are those of
  `d1a4b6d7`, so one `wrdev.sh` command runs both trees: a tree from before
  spec F5 runs its own test on bbolt, a later one the restored test.
  bbolt-only figures (add-storm's write transactions per add and goroutines
  parked in bbolt) are reported when a tree prints them, and gated only
  there, and `speed.sh` no longer compares txns/add. The backup watcher
  measures the bytes the backup writes, a file on bbolt and a directory on
  the log store.

Converting through the store's own open, rather than starting a manager
process, measures the same store hot path the bbolt scenarios measured and
keeps the conversion outside the window.

### Aged history

The folder seals a history segment at 256MiB of records or after an hour,
so production's store gains about one segment an hour, some 8,760 a year,
whatever their size. Converted at production's 256MiB limit, the fixtures
gave about 6 segments each, so a cost that grows with the number of
segments did not show: a per-archive listing of the store directory was
invisible on the 6-segment `pristine6` store (see the mutant proof below).

`convertBigDB` now sets the existing test seam `logHistSegmentBytes` for
the conversion only, and resets it to 0 before the timed store opens, so
the window runs at production's limits. The segment size is the fixture's
size over 10,000 (`bigDBAgedSegmentDivisor`), which scales with the fixture
and gives each a history some months old:

| Fixture | Size | Segment size | Segments | Conversion |
| --- | --- | --- | --- | --- |
| `prod.db` | 4.8GiB | 499KiB | 3,764 | 67 to 68s (was about 60s) |
| `pristine10` | 4.0GiB | 423KiB | 4,659 | 47 to 51s (was 40s) |
| `pristine6` | 2.8GiB | 297KiB | 3,578 | 34 to 41s (was 28s) |

`WR_BIGDB_SEGMENT_KIB` overrides the size (0 for production's 256MiB).
Each conversion logs its segment count. bbolt runs are unaffected.

### Units

The tests printed latencies in whole ms (`Duration.Milliseconds`, which
truncates). The log store's archives take 0.8 to 2ms, so a 1 to 2ms step
read +100% and a sub-ms slowdown did not show. Each summary line now also
prints the high phase's mean, p50, p99 and max in us (`highMeanUs`,
`highP50Us`, `highP99Us`, `highMaxUs`; archive-rate's `meanUs`, `p50Us`,
`p99Us`, `maxUs`), keeping the ms keys, which `wrdev.sh`'s own verdicts and
`d1a4b6d7` use. `speed.sh` writes both as `-ms` and `-us` figures, then
`finest_units` drops a scenario's `-ms` figure from both trees' files when
both have its `-us` figure. So base `d1a4b6d7` and this branch are compared
in whole ms, the unit both print, and two later trees in us; the `-us`
figures of a comparison with an older base are shown but not compared.
`archive-capacity` reports only its rate, as its latencies are of a store
run near or past what it can absorb.

## Mutant proof

To show the aged store catches a cost that grows with the segment count, a
scratch copy of this tree got a per-archive listing of the store directory
at the end of `logStore.archiveCompletion` (`_, _ =
readStoreDir(s.dir)`), and `speed.sh` ran one round of archive-ceiling and
archive-capacity with the unmodified copy as base and the mutant as head,
both on `pristine6`:

| Store | Figure | HEAD | Mutant | Change |
| --- | --- | --- | --- | --- |
| aged, 3,578 segments | archive-ceiling mean us at 1,143 | 933 | 3,728 | +300% |
| aged | archive-ceiling p50 us | 807 | 3,397 | +321% |
| aged | archive-ceiling p99 us | 1,925 | 7,541 | +292% |
| aged | archive-ceiling max us | 13,954 | 26,650 | +91% |
| aged | archive-ceiling archives/s | 496.78 | 496.13 | -0.1% |
| aged | archive-capacity archives/s | 5,674 | 2,335 | -59% |
| unaged, 5 segments (`WR_BIGDB_SEGMENT_KIB=0`) | archive-ceiling mean us at 1,143 | 895 | 960 | +7% |
| unaged | archive-ceiling p50 us | 779 | 844 | +8% |
| unaged | archive-ceiling p99 us | 1,785 | 1,961 | +10% |
| unaged | archive-ceiling max us | 19,252 | 11,187 | -42% |
| unaged | archive-ceiling archives/s | 496.82 | 496.78 | -0.0% |
| unaged | archive-capacity archives/s | 5,675 | 5,675 | -0.0% |

On the unaged store the mutant moves the latencies by 7 to 10%, inside
round-to-round noise, and leaves both rates unchanged, so it would pass
the gate, as the reviewer found. On the aged store every latency figure
rises by 91 to 321% and the capacity rate falls by 59%. One round per side
cannot be significant to benchstat (n=1), so `speed.sh` printed PASS for
both runs; at the gate's 4 rounds a change as consistent as the aged one
gives p=0.029 and fails it. In whole ms the aged mutant's p99 reads 1 to
7ms, as the reviewer saw; the us figures show the size of the change.

## Method

- Trees: HEAD `d52adba8` on `customdb-f397b547` with this item's
  uncommitted changes, and `d1a4b6d7` from `git archive` into the session
  scratchpad, prepared by the DEVELOPERS.md recipe, its last two commands
  included (the synced copy).
- Fixtures: `prod.db`, `pristine10` and `pristine6` from
  `/nfs/hgi/wr/sb10-bigdb/runstate-gate/fixtures/`, read only; every copy
  and store was in the run directory on local `/tmp`, for both trees.
- Command, with `OS_*` unset, an empty scratch `HOME` and the shared Go
  caches:

  ```bash
  F=/nfs/hgi/wr/sb10-bigdb/runstate-gate/fixtures
  SPEED_BASE=<scratch>/base SPEED_DIR=<scratch>/speed SPEED_COUNT=0 SPEED_LAYOUTS=1 \
    SPEED_SCENARIOS="add-storm archive-rate archive-ceiling archive-capacity" \
    SPEED_SCENARIO_COUNT=4 \
    WR_AS_DB=$F/prod.db WR_ARCHRATE_DB=$F/pristine10 WR_AC_DB=$F/pristine6 \
    developers/speed.sh full
  ```

  Each round runs each scenario on base and then on head, at the
  scenarios' defaults (add-storm 20 then 700 clients, 120s each;
  archive-rate 660 archivers for 180s; archive-ceiling 20 then 1,143
  archivers, 180s each, backups on; archive-capacity the same at a 200ms
  think time, 60s each). `speed.sh` pooled the 4 rounds and judged them
  with benchstat and `speedjudge -threshold 10 -alpha 0.05`.
- Host: farm22-wrstat01 (8 cores, 91GB), 2026-12-01, 20:23 to 22:51 GMT.
  The 1-minute load was 2.1 to 7.3 (median 3.2). `/tmp` had 54GB free at its
  lowest. The crash soak's `SOAK_RUNNING` marker never appeared.
- A full round takes about 37 minutes for both trees. The base's backups
  copied 28.2 to 28.6GB per add-storm round and the log store's 938MB (one
  copy of the store), and 27.7 to 28.4GB against 459MB per archive-ceiling
  round, as the bbolt backup rewrites the whole file and the log store's is
  incremental.
