# Phase 2 gate item 2g.5: daytime NFS targets

Item 2g.5 of [phase2-gate.md](../phases/phase2-gate.md): measure both
daytime NFS runs of item 1g.5 against the final store, under the same
rules. The rules are 1g.5's ([phase1-gate.md](../phases/phase1-gate.md),
item 1g.5; spec.md, Implementation Order, Phase 1 and Phase 2 Gates; A3;
C3). Both runs fall wholly between 10:00 and 17:00 on one weekday, with
the work directory on NFS:

- a stall-free soak (`run.sh` with `SOAK_ROOT` on NFS, `USE_FUSE=0`,
  `HOURS=1`, `RESTART_MIN=120`, no injectors) where every
  `"reservation wait"` line has `p99` at most 50ms and `abandoned=0`, with
  no averaging across lines;
- `TestAddLatency1000` with `WR_ADDBENCH_DIR` under the NFS work
  directory, with 1,000-job add p50 at most 200ms in each of 3 runs.

As in 1g.5, reserve p99 is also reported for the minutes in which a
`.ckpt` of 40MB or more is written.

## Verdict: PASS (Wednesday 2026-12-02, `4951d06a`)

| criterion | run (2026-12-02, UTC = GMT) | result |
| --- | --- | --- |
| every `"reservation wait"` `p99` <= 50ms | gate soak, prodsim 10:00:12 to 11:01:57 | PASS (61 of 61 lines; worst 17.30ms at 10:43:18) |
| every `"reservation wait"` `abandoned=0` | gate soak | PASS (61 of 61; `notDurable=0` in all) |
| `TestAddLatency1000` p50 <= 200ms, 3 runs | runs 1-3, 11:02:17 to 11:02:35 | PASS (22.54ms, 25.69ms, 24.64ms) |
| reserve p99 while a `.ckpt` >= 40MB is written | gate soak (4 such checkpoints, 48.3MB to 71.7MB) | 15.99ms, 15.47ms, 9.18ms; 6.16ms in the final partial line |

The soak's LSF RUN count peaked at 2,738, short of the ramp's 3,000
target and of 1g.5's peak of 3,106, because the farm was full. See
[Farm](#farm) for what that means for the evidence.

## Build

HEAD was `4951d06a` (`4951d06ae8f84a18e90b85306e110e5c82762cc7`) on
`customdb-f397b547`. Its working tree had uncommitted documentation only,
so nothing was built from it. Instead, `git archive 4951d06a` was
exported into the session scratchpad (`impl2g5/src`), then `git init`
there with one local commit, as 1g.3 and 1g.5's first run did, because
`soak/config.sh` needs a checkout. That commit,
`45ebd45c57a4f47efdafb8f41cf0f512f69c98b5`, has tree
`330fcb1edac47843aea6d7bc1818f7fa5de191c9`, the same as
`4951d06a^{tree}`, so the source matches `4951d06a` byte for byte.

- The soak's wr binary, built by `run.sh` (`wrdev.sh build`), reports
  `vcs.revision=45ebd45c…` (that local commit) and
  `vcs.modified=false` ([gate-run.txt](phase2-gate-2g5/gate-run.txt)).
- The add runs used a jobqueue test binary built from the same export
  (`go test -c -tags netgo ./jobqueue`, `CGO_ENABLED=1`), sha256 prefix
  `97f47280b6351d4e`, at `customdb/2g5/jq-gate.test`. `go test -c`
  stamps no vcs information.

`ckptwatch.py` and `waitlines.py` are 1g.5's unchanged files
([ckptwatch.py](phase1-gate-1g5/ckptwatch.py),
[waitlines.py](phase1-gate-1g5/waitlines.py)); `cmp` found no
difference.

## How it ran

[chain.sh](phase2-gate-2g5/chain.sh) started at 09:01, waited for 10:00:00
GMT, checked that the export still had `4951d06a`'s tree and no changes,
that `/tmp` had at least 45G free (it had 67G throughout, per [gate-disk.tsv](phase2-gate-2g5/gate-disk.tsv))
and that `SOAK_RUNNING` was absent. It then ran the soak and, after the
soak's `run.sh` had exited, the 3 add runs. Nothing overlapped. The 1-minute
load was 1.80 at the start, at most 6.82 during the soak, and 1.51 to 1.67
at each add run's start.

[soak.sh](phase2-gate-2g5/soak.sh) is 1g.5's
[fix-r5-soak.sh](phase1-gate-1g5/fix-r5-soak.sh) with this item's paths
and ports: `run.sh` from the export with
`SOAK_ROOT=/nfs/hgi/wr/sb10-bigdb/customdb/2g5/soak/gate`, `USE_FUSE=0`,
`HOURS=1`, `RESTART_MIN=120`, `SCHED=lsf`, `QUEUE=normal`, `GUARD_GB=40`,
no `FIXTURE`, no injectors, `SIMMIN=6`, `SCALE=1` and `run.sh`'s default
ramp (600, 1,200 at t+10m, 2,100 at t+20m, 3,000 at t+35m). `HOME` was an
isolated directory under the work directory with `.ssh` linked in. The ports
were 53390 to 53393, with pprof on 6339. Beside the soak,
`ckptwatch.py` recorded the store directory's checkpoint writes, and
[farm.sh](phase2-gate-2g5/farm.sh) (new in this item) logged the farm's
free slots and this soak's LSF job states every minute.

[addbench.sh](phase2-gate-2g5/addbench.sh) is 1g.5's
[fix-r5-addbench.sh](phase1-gate-1g5/fix-r5-addbench.sh), with
`WR_ADDBENCH_DIR` under `customdb/2g5/addbench/`, a scratch `HOME` on
NFS and every `OS_` variable unset. It does not set `WR_TEST_STORE`:
item 2e.1 left only the log store, and no code reads that variable any
more. `TestAddLatency1000` always measures the log store
(`store=log` in its output).

Before 10:00, a 12-minute tooling smoke soak (08:42 to 08:56, ramp 100)
and one add run (08:57, p50 24.64ms,
[smoke-addbench-run0.out](phase2-gate-2g5/smoke-addbench-run0.out)) checked
the scripts. Neither is gate evidence, and the smoke soak's directory was
deleted.

## Stall-free soak

The launcher started at 10:00:00 and the manager at 10:00:18
([gate-restarts.tsv](phase2-gate-2g5/gate-restarts.tsv)). The final clean
stop returned at 11:01:57, and `run.sh` exited at 11:02:17. The only
restarts were the start and the final clean stop. Each ramp stage was set
on time ([gate-ramp.log](phase2-gate-2g5/gate-ramp.log)). There were
220,070 runs of 217,984 keys, with 0 double runs and 0 true overlaps
([gate-markers-analysis.txt](phase2-gate-2g5/gate-markers-analysis.txt)).
The 2,141 runs with no end marker were running at the final clean stop.
Every one of the 52 jobs in RUN at the stop had left RUN within 30s
([gate-orphans.tsv](phase2-gate-2g5/gate-orphans.tsv)). The manager log
has no error-level line.

### Every `"reservation wait"` line

[gate-waitlines.txt](phase2-gate-2g5/gate-waitlines.txt) judges each of
the manager's 61 lines on its own
([gate-waitlines-raw.txt](phase2-gate-2g5/gate-waitlines-raw.txt) holds
the lines verbatim):

```text
summary lines=61 fail=0 worstP99=17.302ms at 2026-12-02T10:43:18+0000
maxMax=86.546ms abandoned=0 notDurable=0 reservations=220070
```

Per line, p50 was 705µs to 1.409ms and p99 1.737ms to 17.302ms. The
largest single wait in any line was 86.55ms (10:51:18, the minute of the
58.7MB checkpoint). The wal's worst sync in any `"db writer"` log line
was 84.47ms (11:01:18, the final stop's minute), and 68.84ms at 10:36:18
([gate-dbwriter.txt](phase2-gate-2g5/gate-dbwriter.txt)). No wait of
seconds occurred, unlike H2b's 3.61s single sync in 1g.5.

### Checkpoints of 40MB or more

The store's checkpoints still reach 40MB at this scale: 4 of the 12 did.
[gate-ckptcover.txt](phase2-gate-2g5/gate-ckptcover.txt) lists every
checkpoint's `.ckpt.tmp` create-to-rename window and its covering lines
(a line covers the minute before its timestamp), from
[gate-ckptwatch.tsv](phase2-gate-2g5/gate-ckptwatch.tsv).

| checkpoint | size | written (UTC) | covering line | p99 | max |
| --- | --- | --- | --- | --- | --- |
| `0000000a.ckpt` | 48.32MB | 10:45:25.9-10:45:31.0 (5.1s) | 10:46:18 | 15.99ms | 72.47ms |
| `0000000b.ckpt` | 58.75MB | 10:50:26.5-10:50:33.0 (6.5s) | 10:51:18 | 15.47ms | 86.55ms |
| `0000000c.ckpt` | 70.25MB | 10:55:28.0-10:55:35.0 (7.0s) | 10:56:18 | 9.18ms | 54.87ms |
| `0000000d.ckpt` | 71.70MB | 11:00:27.8-11:00:35.2 (7.4s) | 11:00:56 (partial) | 6.16ms | 85.40ms |

The smaller checkpoints' covering lines were 4.13ms to 13.89ms (2.2MB to
36.1MB). Each checkpoint lifts its minute's p99 over the quiet minutes'
2-5ms, as in 1g.5, but by less: the 40MB-plus minutes stayed at or below
16ms, against 1g.5's 25.69ms to 27.79ms.

## TestAddLatency1000

| run | start (UTC) | n | p50 | p99 | result |
| --- | --- | --- | --- | --- | --- |
| 1 | 11:02:17.694 | 100 | 22.54ms | 47.19ms | PASS |
| 2 | 11:02:23.473 | 100 | 25.69ms | 49.28ms | PASS |
| 3 | 11:02:29.513 | 100 | 24.64ms | 63.96ms | PASS |

Files: [addbench-run1.out](phase2-gate-2g5/addbench-run1.out),
[addbench-run2.out](phase2-gate-2g5/addbench-run2.out),
[addbench-run3.out](phase2-gate-2g5/addbench-run3.out). Each database was
under `customdb/2g5/addbench/run<n>/log/` on NFS.

## Farm

The farm was close to full all day. At 08:41 the `ok` hosts of
`bhosts -w standard_hosts` had 18 free slots. Over the soak,
[gate-farm.tsv](phase2-gate-2g5/gate-farm.tsv) took 62 samples: 45 had 10
or fewer free slots, 10 had none, and all but one had at most 56, on 0 to
15 `ok` hosts. The exception was one sample of 725 free slots on 40 `ok`
hosts, taken at 11:01:32 after the soak's clean stop had begun (53 of its
jobs still in RUN), so it was mostly the soak's own freed slots. Most other hosts were `closed_Full` (73-88) or `closed_Adm` (19). Free
slots were not a ceiling: jobs ending elsewhere freed slots that LSF gave
to this soak's pending jobs, so its RUN count kept rising more slowly
than the ramp asked for.

| milestone | 1g.5 G7b (2026-11-18) | 2g.5 (2026-12-02) |
| --- | --- | --- |
| ramp target 600 (t+0m) | RUN about 705 | RUN 701 by t+3m |
| LSF RUN reaches 1,200 (target from t+10m) | t+11m (10:37:36, 1,305) | t+16m (10:16:19, 1,298) |
| LSF RUN reaches 2,000 | t+21m (10:47:37, 2,206) | t+35m (10:35:21, 2,049) |
| LSF RUN reaches 3,000 | t+36m (11:02) | never |
| peak LSF RUN | 3,106 | 2,738 (11:00:25) |

RUN counts are from prodsim's minute-by-minute
[gate-lsf.tsv](phase2-gate-2g5/gate-lsf.tsv), with `lsfprobe.sh`'s
pending reasons in [gate-lsfprobe.tsv](phase2-gate-2g5/gate-lsfprobe.tsv).
From t+20m this soak had hundreds to thousands of jobs pending (most
"New job is waiting for scheduling").

### What this shows

The result is evidence for the gate, with a smaller margin of scale than
1g.5's:

- The soak ran at least 2,000 runners for its last 26 minutes and peaked
  at 2,738, 88% of 1g.5's peak. It made 220,070 reservations against
  G7b's 281,052 (78%).
- The checkpoint part of the criterion was fully exercised: four
  checkpoints of 48-72MB, larger than 1g.5's 40-58MB, all passed.
- It does not show the target holding at 3,000 runners. The farm never
  gave this soak 3,000 slots. 1g.5's evidence at 3,000 to 3,106
  (G7b and H2b) is the only measurement at that scale. The busiest
  minute had 5,839 reservations here, against about 6,700 a minute in
  G7b's last half hour.
- At matched load the store did better, with no sign of worsening as load
  grew. At about 4,400-4,900 reservations a minute (about 2,100 runners in
  both runs) G7b's checkpoint spikes reached 22.5-27.8ms and this soak's
  13.9-17.3ms. Minutes here at 5,000-5,839 a minute (about 2,400-2,738
  runners) had a worst p99 of 15.5ms. In G7b, going from about 2,100 to
  3,000 runners raised the worst spike by about 5ms (27.8ms to 33.0ms);
  the same rise here would leave about 22ms against the 50ms limit.

## 1g.5 comparison

| measure | 1g.5 G7b (`8dab632a`, 2026-11-18) | 2g.5 gate (`4951d06a`, 2026-12-02) |
| --- | --- | --- |
| prodsim window | 10:26:35-11:27:44 | 10:00:12-11:01:57 |
| `"reservation wait"` lines | 61 | 61 |
| lines over 50ms | 0 | 0 |
| worst p99 | 33.03ms | 17.30ms |
| p50 range | 0.77-1.48ms | 0.71-1.41ms |
| abandoned / notDurable | 0 / 0 | 0 / 0 |
| reservations | 281,052 | 220,070 |
| double runs / overlaps | 0 / 0 | 0 / 0 |
| peak LSF RUN | 3,106 | 2,738 |
| checkpoints >= 40MB | 3 (49.4-58.5MB) | 4 (48.3-71.7MB) |
| their covering p99 | 25.69-27.79ms (9.18ms partial) | 9.18-15.99ms (6.16ms partial) |
| largest checkpoint write | 5.7s (58.5MB) | 7.4s (71.7MB) |
| `TestAddLatency1000` p50 | 23.59ms, 23.59ms, 23.59ms | 22.54ms, 25.69ms, 24.64ms |
| `TestAddLatency1000` p99 | 57.67ms, 59.77ms, 49.28ms | 47.19ms, 49.28ms, 63.96ms |

### Deviations from 1g.5

- Source was a `git archive` export with a local commit (as in 1g.5's
  first run), not 1g.5's final `src-gate` clone, so the soak's
  `vcs.revision` is the local commit. Its tree is identical to
  `4951d06a`'s.
- `WR_TEST_STORE=log` was not set; the variable no longer exists, and the
  test measures the log store only.
- There was no supporting `SCALE=2` soak (1g.5's H2b); this item asks for
  the gate soak and the 3 add runs only.
- The farm limited the runner count to a peak of 2,738, not 3,000 (see
  [Farm](#farm)).
- `farm.sh` is new: it adds per-minute farm free slots to 1g.5's records.
- The Go build cache was `/software/hgi/envs/sb10/go/build_cache`, not a
  cache under the work directory.

## Files

All under [phase2-gate-2g5/](phase2-gate-2g5/):

- Scripts: [chain.sh](phase2-gate-2g5/chain.sh),
  [soak.sh](phase2-gate-2g5/soak.sh), [farm.sh](phase2-gate-2g5/farm.sh),
  [addbench.sh](phase2-gate-2g5/addbench.sh),
  [ckptcover.py](phase2-gate-2g5/ckptcover.py).
- Run record: [gate-run.txt](phase2-gate-2g5/gate-run.txt)
  (`chain.out` and the soak's console, with the wr buildinfo).
- Soak: [gate-waitlines.txt](phase2-gate-2g5/gate-waitlines.txt),
  [gate-waitlines-raw.txt](phase2-gate-2g5/gate-waitlines-raw.txt),
  [gate-dbwriter.txt](phase2-gate-2g5/gate-dbwriter.txt),
  [gate-ckptwatch.tsv](phase2-gate-2g5/gate-ckptwatch.tsv),
  [gate-ckptcover.txt](phase2-gate-2g5/gate-ckptcover.txt),
  [gate-lsf.tsv](phase2-gate-2g5/gate-lsf.tsv),
  [gate-farm.tsv](phase2-gate-2g5/gate-farm.tsv),
  [gate-lsfprobe.tsv](phase2-gate-2g5/gate-lsfprobe.tsv),
  [gate-restarts.tsv](phase2-gate-2g5/gate-restarts.tsv),
  [gate-ramp.log](phase2-gate-2g5/gate-ramp.log),
  [gate-markers-analysis.txt](phase2-gate-2g5/gate-markers-analysis.txt),
  [gate-report.txt](phase2-gate-2g5/gate-report.txt) (prodsim's client
  call report), [gate-disk.tsv](phase2-gate-2g5/gate-disk.tsv),
  [gate-orphans.tsv](phase2-gate-2g5/gate-orphans.tsv).
- Adds: [addbench-run1.out](phase2-gate-2g5/addbench-run1.out),
  [addbench-run2.out](phase2-gate-2g5/addbench-run2.out),
  [addbench-run3.out](phase2-gate-2g5/addbench-run3.out),
  [smoke-addbench-run0.out](phase2-gate-2g5/smoke-addbench-run0.out)
  (pre-window check, not evidence).

The work directory `/nfs/hgi/wr/sb10-bigdb/customdb/2g5/` (soak output,
databases and test binary) was deleted after these files were copied.
