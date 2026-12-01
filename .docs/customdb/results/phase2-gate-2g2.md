# Phase 2 gate: A5 replay of the Phase 0 recording (item 2g.2)

Gate (spec.md, Implementation Order, Phase 2, Gates): "A4 and A5 as in
Phase 1 against the final store (A5 against the Phase 0 recording)". The
Phase 1 A5 gate (item 1g.2) is: the Phase 0 prodsim recording replays with
0 mismatches, removed methods mapped or skipped as A5 says, and the A2
suite passes with `WR_TEST_STORE=all`.

Run on 2026-12-01 on farm22-wrstat01 (8 cores, 91GB), HEAD `b968fcce` on
`customdb-f397b547`, with no product or test code changed. Both parts
pass.

Trimmed outputs are in [phase2-gate-2g2/](phase2-gate-2g2/).

## What changed since 1g.2

- The store-kind seam is gone (`54cabbe9`, spec A2 amended 2026-11-30):
  the log store is the only store, so the replay command drops
  `WR_TEST_STORE=<kind>`, and `TestStoreReplay` always replays against a
  fresh log store.
- A2's suite was the tests that ran once per store kind through
  `forEachStore`. A2 now says that with bbolt deleted "`forEachStore` and
  `WR_TEST_STORE` are removed, and the tests that ran through it are plain
  tests of the log store". `WR_TEST_STORE=all` no longer exists, so the
  A2 part of this gate is those tests passing in a plain `make test`.
  Neither A2, A5 nor the Phase 2 gate line asks for anything more. No
  `forEachStore` or `WR_TEST_STORE` remains in `jobqueue/` (the one match,
  `WR_TEST_STORE_BACKUP_CHILD` in `store_log_inspect_test.go`, is an
  unrelated child-process variable).
- Spec A5 (amended 2026-11-30) adds the change-ahead seam's calls to the
  removed methods: a replay skips a recorded `prepareJobChange`,
  `moveJobChangeAhead` or `discardJobChangeAhead`, and replays
  `queueJobChangeAhead` as `queueJobChange`.
- Spec A5 (amended 2026-12-01): the replay folds with `foldFlushed`
  before each learned-requirements probe, not the sealing flush hook
  (`learnedFold` in `jobqueue/store_record_test.go`).

## The recording

```text
/nfs/hgi/wr/sb10-bigdb/customdb/recordings/phase0-prodsim-20261028b.rec
size   1,188,370,355 bytes
sha256 a107a2f33cfa3c40a6e696307ff0d431ff05c5b8f341b5375750ef4cc3c060b2
```

`sha256sum` gave the hash recorded in
[phase0-prodsim-recording.md](phase0-prodsim-recording.md) (6.46s), just
before the replay. The file was only read.

## Replay

Fresh scratch `HOME`, every `OS_*` variable unset, the store in a local
temporary directory (`TMPDIR` in the scratchpad):

```bash
(unset $(compgen -v | grep '^OS_'); \
 export HOME=<scratch> TMPDIR=<scratch>/tmp GOCACHE=/software/hgi/envs/sb10/go/build_cache \
   GOMODCACHE=/software/hgi/envs/sb10/go/pkg/mod GOPATH=/software/hgi/envs/sb10/go CGO_ENABLED=1; \
 /usr/bin/time -v env \
 WR_STORE_REPLAY=/nfs/hgi/wr/sb10-bigdb/customdb/recordings/phase0-prodsim-20261028b.rec \
 go test -tags netgo -count=1 -timeout 0 -v -run '^TestStoreReplay$' ./jobqueue/)
```

| | 2g.2 (final store) | 1g.2 (Phase 1 log store) |
| --- | --- | --- |
| result | PASS | PASS |
| calls | 400,863 | 400,863 |
| skipped | 604 | 1 |
| mismatches | 0 | 0 |
| test time | 204.8s | 331.7s |
| wall time (with build) | 3:28 | 5:40 |
| peak RSS | 0.55GB | 0.60GB |

Load average (1, 5, 15 min) was 3.27, 8.75, 13.91 at the start and 3.97,
6.21, 11.86 at the end; nothing else of this worker's ran alongside.

### Removed methods

The recording's counts by method are in
[phase0-prodsim-recording.md](phase0-prodsim-recording.md#calls-by-method).

| recorded method | calls | replayed as |
| --- | ---: | --- |
| `updateJobRunStateDurableWithin` | 27,766 | `reserveRunState` then `WaitWithin` of the recorded wait, digest not compared |
| `queueJobChangeAhead` | 603 | `queueJobChange` |
| `prepareJobChange` | 603 | skipped |
| `setBatchTuning` | 1 | skipped |
| `logReserveNotDurable`, `moveJobChangeAhead`, `discardJobChangeAhead` | 0 | skipped (none recorded) |

The 604 skipped calls the test reported are exactly 603
`prepareJobChange` plus 1 `setBatchTuning`. Every other method replays
against the method of the same name. The learned-requirements reads
(`cachedReqGroupRecs`, `refreshReqGroupRecs`, `reqStatChanges`) had no
mismatch with the `foldFlushed` fold before each probe.

## A2 suite

`make test` on the same tree, empty scratch `HOME`, every `OS_*` variable
unset, run after the replay had finished:

| gate | result |
| --- | --- |
| `make test` | PASSED, 1340 passed, 26 skipped, 37 packages, 6m20s (`jobqueue` 911 passed, 13 skipped) |

Load average was 3.52, 6.04, 11.74 at the start and 3.30, 4.70, 9.32 at
the end.

## Files

- [replay-log.txt](phase2-gate-2g2/replay-log.txt): the replay's
  `go test -v` lines with the store's log lines dropped, the dropped lines
  counted by message, load before and after, and `time -v`.
- [make-test.txt](phase2-gate-2g2/make-test.txt): the `make test` output
  with load before and after.
