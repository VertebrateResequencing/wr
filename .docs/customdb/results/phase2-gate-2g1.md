# Phase 2 gate: A4 on the final store, and fuzzing (item 2g.1)

Gate (spec.md, Implementation Order, Phase 2, Gates): A4 as in Phase 1
against the final store, which is item 1g.1 repeated: 16 rounds local and
16 on NFS, plus 20 damaged copies each, 0 missing; A4 acceptance tests 1-4
against the store; `FuzzScan` and `FuzzFlatSpec` 10 minutes each with no
crasher. The spec's Testing decision says the fuzz targets run in the
gates, so this run also gave 10 minutes each to the two targets Phase 2
added for decoders of history segment bytes, `FuzzHistFooter` (2a,
`parseHistFooter`) and `FuzzHistFacetCluster` (2b, `parseHistFacetCluster`),
and to `FuzzFlatRunState` (1b), which 1g.1 did not run.

Run on 2026-12-01 on farm22-wrstat01 (8 cores, 91GB), HEAD `9fe14c0e` on
`customdb-f397b547`. Every part passes. No product or test code changed.

Trimmed outputs are in [phase2-gate-2g1/](phase2-gate-2g1/).

## A4

### Method

As in [1g.1](phase1-gate-1g1.md#method): `TestStoreCrash`
(`jobqueue/store_crash_test.go`) runs acceptance tests 1-4 against the log
store, which since 2e.1 is the only store. Each kill round copies the store
as the killed child left it into `killed.<round>`, and
`checkDamagedCrashCopies` recovers 20 damaged copies of it (alternately
the last wal file truncated at a random offset, or one random byte after
its header frame flipped), requiring each to open with no error and to
hold only states the child wrote. Since 1g.1 the test only lost its
store-kind parameter (`d7799727`, `623953f6`, `54cabbe9`).

Each run used its own empty scratch `HOME`, the shared module and build
caches, and every `OS_*` variable unset:

```bash
(unset $(compgen -v | grep '^OS_'); \
 export GOCACHE=/software/hgi/envs/sb10/go/build_cache GOMODCACHE=/software/hgi/envs/sb10/go/pkg/mod \
   GOPATH=/software/hgi/envs/sb10/go; \
 HOME=$(mktemp -d -p <scratch>) WR_CRASHTEST_ROUNDS=16 WR_CRASHTEST_DIR=<dir> CGO_ENABLED=1 \
 /usr/bin/time -v go test -tags netgo -count 1 -timeout 0 -v -run '^TestStoreCrash$' ./jobqueue)
```

`<dir>` was a local scratchpad directory for the local run and
`/nfs/hgi/wr/sb10-bigdb/customdb/2g1/nfs` for the NFS run. The test
removed its round directories; the work directories were then removed.

The two runs overlapped (local 11:10-11:26, NFS 11:11-11:56 UTC), and the
fuzzing below ran throughout, with 8 workers from 11:32 while the NFS run
was still going; the host's load average reached about 20. Wall times are
therefore 2.5x (local) and 3.3x (NFS) those of 1g.1 and are not a speed
measurement; A4 has no time criterion. The extra time is spread over the
320 damaged-copy recoveries per run, not one stall: the largest gap
between consecutive store log lines was 10s, and recovery of a damaged
copy took 0.52s on average locally (max 1.17s) and 0.81s on NFS (max
3.08s).

### Results

| | local | NFS |
| --- | --- | --- |
| `TestStoreCrash` | PASS, 951.1s | PASS, 2711.7s |
| kill rounds, each with 0 missing | 16 | 16 |
| acked keys, all rounds | 38,100 | 26,400 |
| recovered after round 15 (live + complete) | 4,263 + 33,837 | 4,089 + 22,311 |
| unacked calls per round (min-max) | 49-448 | 35-467 |
| kill delay per round | 1.54-4.20s | 1.62-4.07s |
| damaged copies recovered (test 2) | 320 | 320 |
| copies with a recovered state the child never wrote | 0 | 0 |
| backup-tick rounds, each with 0 missing | 16 | 16 |
| backup-tick rounds whose backup refused to restore | 0 | 0 |
| ackEarly round missing (test 3, must be > 0) | 3 | 3 |
| dropped-release missing (test 4, must be > 0) | 149, round 0 | 5, round 0 |
| peak RSS | 547MB | 544MB |

Test 1: every one of the 32 kill rounds recovered every acked (key,
attempts, step) as complete or live at or after its ack, and left at least
one call unacked, as the test asserts.

Test 2: the "damaged copies recovered" row counts the
`recovering: opened database` warnings whose path ends in
`killed.<round>.damaged.<i>`; 16 rounds of 20 copies is 320. The damage
cut real records: recovery logged 321 local and 319 NFS
`recovery truncated a wal file's damaged tail` warnings, and 264 local and
227 NFS `recovery moved history's folded position back to the log's
damaged end` warnings. Each rewind's `dropped` count is the live jobs
dropped because the cut lost the delete that followed their completion;
in this run the counts ranged from 0 to 300 (the trimmed evidence files
omit the store's log lines, so this range is not in them). Every copy still opened without error and held only states the child wrote.

Tests 3 and 4 show the test can fail: a store that acknowledges before its
write, and one that drops acknowledged releases, both report missing keys.

Both runs logged no error or panic. The only other store log lines were
the fold writer's periodic `db writer` stats (37 local, 88 NFS, max hold
28.9ms).

## Fuzzing

Each target ran in turn with one empty scratch `HOME` and the same caches:

```bash
go test -tags netgo -count 1 -timeout 0 -run '^$' -fuzz '^FuzzScan$' -fuzztime 10m -parallel 4 ./jobqueue/wal
go test -tags netgo -count 1 -timeout 0 -run '^$' -fuzz '^FuzzFlatSpec$' -fuzztime 10m -parallel 4 ./jobqueue
go test -tags netgo -count 1 -timeout 0 -run '^$' -fuzz '^FuzzHistFooter$' -fuzztime 10m -parallel 8 ./jobqueue
go test -tags netgo -count 1 -timeout 0 -run '^$' -fuzz '^FuzzHistFacetCluster$' -fuzztime 10m -parallel 8 ./jobqueue
go test -tags netgo -count 1 -timeout 0 -run '^$' -fuzz '^FuzzFlatRunState$' -fuzztime 10m -parallel 8 ./jobqueue
```

| Target | Added in | Workers | Execs | New interesting | Result |
| --- | --- | --- | --- | --- | --- |
| `FuzzScan` | Phase 1 | 4 | 710,803 | 33 (total 366) | PASS, 601.7s |
| `FuzzFlatSpec` | Phase 1 | 4 | 6,262,680 | 66 (total 227) | PASS, 601.4s |
| `FuzzHistFooter` | 2a | 8 | 3,512,712 | 126 (total 282) | PASS, 601.4s |
| `FuzzHistFacetCluster` | 2b | 8 | 5,957,546 | 81 (total 86) | PASS, 600.3s |
| `FuzzFlatRunState` | 1b | 8 | 9,556,674 | 141 (total 149) | PASS, 601.2s |

None found a crasher, and no `testdata/fuzz` file was written. The first
two ran with 4 workers to leave cores for the A4 runs. Every one shared
the host with the A4 runs or other users' work, so exec counts are lower
than 1g.1's.

Other Phase 2 parsers of on-disk bytes, such as `parseBacklogHeader` and
`parseHistJobRecordOf`, have no fuzz target. The gate names none for
them, so none was run.

## Files

- [a4-local.txt](phase2-gate-2g1/a4-local.txt),
  [a4-nfs.txt](phase2-gate-2g1/a4-nfs.txt): start time and commit, the
  `go test -v` lines of each run with the store's log lines dropped, then
  the dropped log lines counted by message, the damaged-copy count and
  `time -v`.
- [fuzzscan.txt](phase2-gate-2g1/fuzzscan.txt),
  [fuzzflatspec.txt](phase2-gate-2g1/fuzzflatspec.txt),
  [fuzzhistfooter.txt](phase2-gate-2g1/fuzzhistfooter.txt),
  [fuzzhistfacetcluster.txt](phase2-gate-2g1/fuzzhistfacetcluster.txt),
  [fuzzflatrunstate.txt](phase2-gate-2g1/fuzzflatrunstate.txt): the full
  fuzz output, with start time, commit, command, wall time and peak RSS.
