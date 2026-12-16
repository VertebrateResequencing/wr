# Phase 1 gate: crash soak at production LSF concurrency (item 1g.3)

Gate (spec.md, Implementation Order, Phase 1, Gates; phase1-gate.md item
1g.3): the crash soak with a staged ramp (battery10 shape, about 6,000
runners, at least 3h, injected stalls and crashes, `relbury.sh` batches at
the injected kills), without `FIXTURE`. It passes when `soakgate.py`'s
`missing` line has `absent=0`, `relburycheck.py` prints `problems: 0`,
`soakgate.py --source wait` prints `nondurable source=wait inside=0
outside=0` with an `abandoned` line ending `ok` and `stalls` at least 1,
and the `doubles` line has `outside=0`. `wr status -l 1` is also timed just
after each injected restart, and any time over 60s fails the gate. By the
owner's ruling of 2026-11-18, `wr status -i <rep group> -z --limit 1` is
timed and reported but does not gate; item 2b.3 owns it.

Four runs so far. Run 3c meets every criterion; ticking item 1g.3 is left
to the orchestrator.

- [Run 3c](#run-3c-2026-12-11-5404c706-16-runners-a-pack) (2026-12-11,
  5404c706, 16 runners a pack): passes every criterion. It ran 3h00m42s
  at about 6,100 runners (RUN 6,000 or more from 25 minutes in, median
  6,111), with no double run, no overlap, no absent job, `problems: 0`, 8
  reservations abandoned in the stall and none handed out undurably, and
  `wr status -l 1` at most 176ms. prodsim's worst ping, 36.5s, was a ping
  sent just after an injected `kill -9` and answered by the next manager,
  38s later. No pack was killed.
- [Run 3](#run-3-2026-12-11-5404c706-runners-packed-by-bsubpack)
  (2026-12-11, 5404c706, runners packed by bsubpack): not passed, on
  duration: a disk guard on shared `/nfs/hgi` stopped it at 2h15m. It held
  about 6,100 runners with nothing pending. `soakgate.py` printed
  `doubles outside=4`, but all four are first runs killed by a clean stop
  and never acknowledged, counted only because its kill-line matcher
  rejects a suffix wr adds; the other soak criteria and `wr status -l 1` (at
  most 89ms) pass. Nothing in wr needs fixing.
- [Run 2](#run-2-2026-11-18-097dcf8c) (2026-11-18, 097dcf8c): not passed.
  Scale peaked at 4,968 RUN with the daytime farm full;
  `relburycheck.py` printed `problems: 1`, a stale retry of a durable but
  unacknowledged release, with no acknowledged write lost; the other four
  soak criteria and `wr status -l 1` (at most 216ms) pass. The run also
  exposed a log-store defect: the folder fell steadily behind the add
  rate, so no checkpoint completed after 13:41 and every start replayed a
  growing wal. Its last hour was compromised by a co-tenant's memory use:
  the kernel OOM-killed the manager four times.
- [Run 1](#run-1-2026-11-0910-fe45846d) (2026-11-09/10, fe45846d): the
  five soak criteria pass and `wr status -l 1` peaked at 152ms; scale was
  4,110, capped by its ramp.

## Run 3c: 2026-12-11, 5404c706 (16 runners a pack)

Run on Friday 2026-12-11 from farm22-wrstat01 on LSF queue `normal`, with
the wr binary built once from the same `git archive` export of `5404c706`
as Run 3 (`src-5404c706/`, one commit, `83803b9 export of 5404c706`). Work
directory `/nfs/hgi/wr/sb10-bigdb/customdb/1g3run3c/`, soak tree
`soak/run3/prodsim-1797020303/`. The first manager start returned at
20:18:30; the final clean stop began at 23:19:12 and ended at 23:20:13.

**Verdict: passes every criterion.** The run lasted 3h00m42s, held about
6,100 runners from 25 minutes in, and its stall abandoned 8 reservations,
none handed out undurably. No job ran twice, no run overlapped another, no
job that ran is missing, and every `relbury.sh` batch ended as it should.
`wr status -l 1` took at most 176ms after any start.

### Method

- Launcher [run3c-soak-go.sh](phase1-gate-1g3/run3c-soak-go.sh) `main`: Run
  3's launcher with its own work directory and ports (5332x),
  `GUARD_GB=15`, `TMP_GUARD_GB=45`, `RESTART_MIN=15`, the ramp to 6,000 from
  t+24m ([run3c-ramp.log](phase1-gate-1g3/run3c-ramp.log)),
  `PORTAL_MAX_INCOMPLETE=300000`, `USE_FUSE=1` with `FUSE_ON_AT=3`,
  `FUSE_OFF_AT=4`, `STALL_AFTER_MIN=7` and `STALL_SECS=180`, the same
  injectors, `relbury.sh` r1 and r2, `rundep.sh`, no `FIXTURE`,
  `WRDEV_PRODSIM_KEEP_DB=1`. Its header records the two changes from Run 3:
  Run 3b stopped at 2h22m when `/nfs/hgi` free space fell from 77G to 32G
  in 90s, so the guard was lowered from 40G to 15G. `/nfs/hgi` then had
  129G free at the start and at least 64G (23:17:59) throughout, so the
  guard never fired.
- Runners were packed 16 to a real LSF job by bsubpack, with
  `BSUBPACK_SLOTS=16`, `BSUBPACK_SLOT_MEM=1024`, `BSUBPACK_PACK_CORES=2`
  and `BSUBPACK_MAX_PACKS=500`
  ([run3c-packs.txt](phase1-gate-1g3/run3c-packs.txt)): 16GB a pack, so
  1GB a runner, the memory `results_portal` runners ask for.
- Analysis: [run3c-analyse.sh](phase1-gate-1g3/run3c-analyse.sh), Run 3's
  chain with the soak tools of `09d5231a`, so `soakgate.py` has `8b1d3469`'s
  kill matcher, and `dbstart` built from the soaked export, whose store
  format it reads. It ran on farm22-ibackup01; `dbstart` ran on a copy of the
  stopped store (37m25s, 25.3GB peak RSS;
  [run3c-dbstart-err.txt](phase1-gate-1g3/run3c-dbstart-err.txt)).

### Soak criteria

```text
nondurable source=wait inside=0 outside=0 runs=2021757 outsidePct=0.0000
totals n/a
abandoned n=8 stalls=1 ok
doubles inside=0 outside=0 acknowledged=0
missing ran=1989077 absent=0 excused=340
peakRUN=6700
```

| criterion | result |
| --- | --- |
| `missing` `absent=0` | PASS (1,989,077 keys ran, 0 absent, 340 excused) |
| `relburycheck.py` `problems: 0` | PASS |
| `nondurable source=wait inside=0 outside=0` | PASS |
| `abandoned` line ends `ok`, `stalls` >= 1 | PASS (`n=8 stalls=1 ok`) |
| `doubles` `outside=0` | PASS (`inside=0 outside=0`) |
| `wr status -l 1` under 60s after each restart | PASS (at most 176ms) |
| at least 3h | PASS (3h00m42s) |
| about 6,000 runners | PASS (RUN 6,000 or more in 141 of the 155 samples from 20:43:38 on, median 6,111) |

`markers.py` found 2,021,757 runs of 1,989,077 keys, no double run and no
overlap ([run3c-markers.txt](phase1-gate-1g3/run3c-markers.txt));
`doubles.py` puts 0 doubles in every crash and clean-stop bucket
([run3c-doubles.txt](phase1-gate-1g3/run3c-doubles.txt)). So, unlike Run 3,
no first run killed by a clean stop had to be traced by hand.
`rundepcheck.py`: 36 OK and 4 CHECK, each a dependency run killed by a clean
stop (`B-noend-then-stop-clean` or `D-noend-then-stop-clean`), as in Runs 1
to 3
([run3c-rundepcheck-summary.txt](phase1-gate-1g3/run3c-rundepcheck-summary.txt)).
`runnerlogs.py`: `problems: 0`; its 17,448 failed final-state reports are
runners that reported while the manager was down or stopping
([run3c-runnerlogs.txt](phase1-gate-1g3/run3c-runnerlogs.txt)).

The stall ([run3c-stall.log](phase1-gate-1g3/run3c-stall.log)): `hook.sh`
put the store behind `fusestall` at the 21:05:15 start, and `stall.sh` held
every fsync from 21:11:43, with LSF RUN at 6,110, until 21:15:09.
`crashon.sh` killed the manager at 21:13:13, 90s in, and the next start
returned at 21:15:43. The manager's `"reservation wait"` line at 21:12:51
counts 8 reservations, all abandoned after about 10s, with `notDurable=0`
([run3c-reservation-wait.txt](phase1-gate-1g3/run3c-reservation-wait.txt)).
Run 3 abandoned 517; this stall's single per-minute line before the kill
holds 8.

`relburycheck.py`
([run3c-relburycheck.txt](phase1-gate-1g3/run3c-relburycheck.txt),
[run3c-relbury-driver.log](phase1-gate-1g3/run3c-relbury-driver.log)): r1
(kill at D+618ms, every report in flight) ended with all 400 buried, every
release run twice and every bury once. r2's deadline D was 21:27:45, but
the first `crashon-burst` had killed the manager at 21:27:16, and its
restart, which returned at 21:27:57, held the restart lock at D+2000ms, so
`relbury.sh` made no crash of its own. r2's reports at D therefore met a
manager that was down, which `relburycheck.py` prints as `kill=None`; all
400 ended buried, each release ran twice and each bury once.

### Restarts

17 stops: 6 scheduled crashes, 5 injected `kill -9` (relbury-r1,
crashon-stall in the stall, crashon-burst twice, crashafter), 5 clean stops
mid-run and the final clean stop; 17 starts, all `rc=0`
([run3c-restarts.tsv](phase1-gate-1g3/run3c-restarts.tsv),
[run3c-hook.log](phase1-gate-1g3/run3c-hook.log)). Every clean stop returned
`rc=killed` with `aliveAtReturn=y`, the existing `wr manager stop`
behaviour Run 2 describes. The mid-run clean stops took 23.4s to 28.0s and
the final one 61.1s. Starts took 0.8s to 56.1s.

### `wr status` just after each restart

[statustime.sh](phase1-gate-1g3/statustime.sh), unchanged, ran B
`wr status -i portal -z --limit 1`, A `wr status --limit 1`, C
`wr status -l 1` and B2 one after another as each start line reached
`restarts.tsv`. Times in ms; start is when `wr manager start` returned
([run3c-statustime.tsv](phase1-gate-1g3/run3c-statustime.tsv)). The backlog
column of Run 3 is missing: after the first start, `walbacklog.py` failed
to read the live `history.bolt` (`not a leaf page`) at every start.

| start | after | B | A | C | B2 |
| --- | --- | --- | --- | --- | --- |
| 20:18:30 | initial | 64 | 58 | 51 | 66 |
| 20:33:41 | crash | 54,793 | 248 | 52 | 1,361 |
| 20:40:36 | relbury-r1 | 36,070 | 337 | 48 | 2,948 |
| 20:49:35 | clean | 69,362 | 285 | 49 | 3,104 |
| 21:05:15 | crash | 98,132 | 334 | 61 | 7,292 |
| 21:15:43 | crashon-stall | 16,560 | 438 | 68 | 10,315 |
| 21:21:10 | clean | 120,055, rc=1 | 338 | 176 | 40,469 |
| 21:27:57 | crashon-burst | 114,306 | 288 | 63 | 10,553 |
| 21:33:37 | crashafter | 120,048, rc=1 | 259 | 53 | 11,255 |
| 21:36:49 | crash | 120,040, rc=1 | rc=1 | rc=1 | rc=1 |
| 21:39:30 | crashon-burst | 120,044, rc=1 | 506 | 161 | 105,092 |
| 21:52:36 | crash | 120,069, rc=1 | 416 | 72 | 76,431 |
| 22:08:30 | clean | 120,050, rc=1 | 499 | 138 | 120,150, rc=1 |
| 22:24:30 | crash | 120,150, rc=1 | 377 | 117 | 120,077, rc=1 |
| 22:40:33 | clean | 120,058, rc=1 | 382 | 139 | 120,109, rc=1 |
| 22:56:22 | crash | 120,101, rc=1 | 465 | 90 | 120,115, rc=1 |
| 23:12:28 | clean | 120,052, rc=1 | 351 | 175 | 120,111, rc=1 |

- C, the gate's criterion: at most 176ms after the 16 starts that
  answered, against 60s. PASS. At the 21:36:49 start, B was still waiting
  when the second `crashon-burst` killed that manager at 21:38:45, so A, C
  and B2 then failed at once against no manager.
- A: at most 506ms.
- B (reported, not gated): over 60s after 13 of the 17 starts, and the
  client gave up at 120s after 10 of them, as in Run 3; item 2b.3 owns it,
  and 2g.3 gates it on the final store.

### Scale

[run3c-lsf.tsv](phase1-gate-1g3/run3c-lsf.tsv): RUN first reached 6,000 at
20:43:38, 25 minutes in, a minute after the ramp's last stage. From then to
the last sample at 23:18:49, RUN was 6,000 or more in 141 of 155 samples
(median 6,111, 10th percentile 6,050, 90th 6,288). The 14 others were
during or just after restarts: a clean stop leaves no runners
([run3c-orphans.tsv](phase1-gate-1g3/run3c-orphans.tsv)), and RUN read 0 to
5,934 until the replacements started. Peak RUN was 6,700 at 23:17:49.
300s after each scheduled crash, 99 to 5,216 of the 4,610 to 6,340 runners
up at the crash were still running, while RUN stayed at about 6,000.

Load: 2,021,757 runs of 1,989,077 keys in 3h; a median of 12,673 exit-0
ends a minute and at most 13,136
([run3c-latency.txt](phase1-gate-1g3/run3c-latency.txt)). Manager RSS
peaked at 34.8GB.

### prodsim's 36.5s ping

prodsim's sampler pings the manager about every 33s over one client, and
`prodsim.out` reports `ping_ms` peaking at 36,516. All nine pings of 1s or
more ended within 1s of a `wr manager start` returning, and the slowest
ping in any sample more than 60s after a start took 31ms
([run3c-ping.txt](phase1-gate-1g3/run3c-ping.txt)). The 36.5s one ended at
21:33:37, as the restart after `crashafter.sh`'s `kill -9` at 21:32:59
returned (the start itself took 32.5s). So the ping went to the killed
manager just after the kill, its client waited through the 38s with no
manager, and the next manager answered it at once. The other eight are the
same at other restarts: 7.4s to 27.8s, each the outage of that restart. The
manager was never slow to answer a ping while it was up.

### The packed runners

No pack was killed ([run3c-packs.txt](phase1-gate-1g3/run3c-packs.txt)).
LSF ran 996 packs, and every one ended `Successfully completed`; the
largest used 11.8GB of its 16GB. The daemon bkilled 300 more as surplus
before they ran. Run 3's seven TERM_MEMLIMIT kills, at 512MB a slot, did
not recur.

### Files

- [run3c-soakgate.txt](phase1-gate-1g3/run3c-soakgate.txt),
  [run3c-relburycheck.txt](phase1-gate-1g3/run3c-relburycheck.txt),
  [run3c-markers.txt](phase1-gate-1g3/run3c-markers.txt),
  [run3c-doubles.txt](phase1-gate-1g3/run3c-doubles.txt),
  [run3c-runnerlogs.txt](phase1-gate-1g3/run3c-runnerlogs.txt),
  [run3c-rundepcheck-summary.txt](phase1-gate-1g3/run3c-rundepcheck-summary.txt),
  [run3c-latency.txt](phase1-gate-1g3/run3c-latency.txt),
  [run3c-dbstart-err.txt](phase1-gate-1g3/run3c-dbstart-err.txt): analysis
  outputs.
- [run3c-ping.txt](phase1-gate-1g3/run3c-ping.txt),
  [run3c-reservation-wait.txt](phase1-gate-1g3/run3c-reservation-wait.txt),
  [run3c-packs.txt](phase1-gate-1g3/run3c-packs.txt): the ping, stall and
  pack traces.
- [run3c-restarts.tsv](phase1-gate-1g3/run3c-restarts.tsv),
  [run3c-statustime.tsv](phase1-gate-1g3/run3c-statustime.tsv),
  [run3c-hook.log](phase1-gate-1g3/run3c-hook.log),
  [run3c-stall.log](phase1-gate-1g3/run3c-stall.log),
  [run3c-ramp.log](phase1-gate-1g3/run3c-ramp.log),
  [run3c-orphans.tsv](phase1-gate-1g3/run3c-orphans.tsv),
  [run3c-relbury-driver.log](phase1-gate-1g3/run3c-relbury-driver.log),
  [run3c-lsf.tsv](phase1-gate-1g3/run3c-lsf.tsv): the soak's own records.
- [run3c-soak-go.sh](phase1-gate-1g3/run3c-soak-go.sh),
  [run3c-analyse.sh](phase1-gate-1g3/run3c-analyse.sh): the launcher and
  analysis scripts.

## Run 3: 2026-12-11, 5404c706 (runners packed by bsubpack)

Run on Friday 2026-12-11 from farm22-wrstat01 on LSF queue `normal`, with
the wr binary built once from a `git archive` export of `5404c706`
(`src-5404c706/`). Work directory
`/nfs/hgi/wr/sb10-bigdb/customdb/1g3run3b/`, soak tree
`soak/run3/prodsim-1796994473/`. The first manager started at 13:07:59;
`diskguard.sh` stopped the soak at 15:23:18 and the final clean stop ended
at 15:24:13.

**Verdict: not passed**, on duration alone: 2h15m of the required 3h.
`soakgate.py` also prints `doubles ... outside=4`, but each of the four is
a first run killed by a clean stop that the manager never acknowledged,
which Run 1 did not count; `soakgate.py` counts them only because wr's
kill line carries a suffix its matcher rejects (Double runs, below). The
other soak criteria and `wr status -l 1` (at most 89ms) pass, at a
plateau of about 6,100 runners with nothing pending. Nothing in wr needs
fixing from this run; `soakgate.py` and the bsubpack settings do.

### Method

- Launcher [run3-soak-go.sh](phase1-gate-1g3/run3-soak-go.sh) `main`: Run
  2's launcher with its own work directory and ports, `GUARD_GB=40`,
  `TMP_GUARD_GB=45`, `RESTART_MIN=15`, the ramp to 6,000 from t+24m
  ([run3-ramp.log](phase1-gate-1g3/run3-ramp.log)), prodsim's portal capped at
  `PORTAL_MAX_INCOMPLETE=300000`, `USE_FUSE=1`, the same injectors,
  `relbury.sh` r1 and r2, `rundep.sh`, no `FIXTURE`,
  `WRDEV_PRODSIM_KEEP_DB=1`.
- Runners were packed 40 to a real LSF job by the soak-only stand-in
  `developers/soak/bsubpack/` (soak README, "Packing runners into fewer LSF
  jobs"; [bsubpack-validation.md](bsubpack-validation.md)), with
  `BSUBPACK_SLOTS=40`, `BSUBPACK_SLOT_MEM=512` and
  `BSUBPACK_PACK_CORES=2`. Its daemon used about 0.9 of a core on the
  manager's host.
- Two earlier tries from `1g3run3/` (`run3-abort1-diskguard`,
  `run3-abort2-diskguard`) were stopped by the same guard at 70G after 35 and
  10 minutes, as shared `/nfs/hgi` free space swung; abort1's two clean stops
  were also slowed by a test gate wrongly running on the soak host at load
  15-20. They are not judged here.
- This run ended the same way: `/nfs/hgi` free space fell from 107G at
  15:19:48 to 32G at 15:23:18, 77G to 32G in the last 90s, from other users'
  writes; the soak's store was 3.4GB
  ([run3-disk.txt](phase1-gate-1g3/run3-disk.txt)).
- Analysis: [run3-analyse.sh](phase1-gate-1g3/run3-analyse.sh), Run 2's
  chain with the export's tools, run on farm22-ibackup01. `dbstart` ran on a
  copy of the stopped store, since it recovers the store and takes its lock
  (26m18s, 17.2GB peak RSS). The double runs and pack kills were traced by
  hand in `runnerlogs/`, `manager.log.*`, `restarts.tsv` and bsubpack's
  `daemon.log` and `packlogs/`.

### Soak criteria

```text
nondurable source=wait inside=0 outside=0 runs=1362690 outsidePct=0.0000
totals n/a
abandoned n=517 stalls=1 ok
doubles inside=0 outside=4 acknowledged=0
missing ran=1337620 absent=0 excused=488
peakRUN=7835
```

| criterion | result |
| --- | --- |
| `missing` `absent=0` | PASS (1,337,620 keys ran, 0 absent) |
| `relburycheck.py` `problems: 0` | PASS |
| `nondurable source=wait inside=0 outside=0` | PASS |
| `abandoned` line ends `ok`, `stalls` >= 1 | PASS (`n=517 stalls=1 ok`) |
| `doubles` `outside=0` | FAIL as printed (`outside=4`); all four are killed first runs, none acknowledged (below) |
| `wr status -l 1` under 60s after each restart | PASS (at most 89ms) |
| at least 3h | FAIL (2h15m: diskguard on shared `/nfs/hgi`) |
| about 6,000 runners | PASS (RUN 6,048-6,147, PEND 0, 13:33-15:22) |

The 517 abandoned reservations are all in the injected stall: 18 in the
`"reservation wait"` line at 14:01:24 and 499 at 14:02:24, while
`fusestall` held the wal and `history.bolt` fsyncs from 14:01:12 to 14:04:38
([run3-stall.log](phase1-gate-1g3/run3-stall.log)); every line has
`notDurable=0`. `rundepcheck.py`: 29 OK and 5 CHECK, each a dependency run
killed by a clean stop (`B-noend-then-stop-clean` or
`D-noend-then-stop-clean`), as in Runs 1 and 2
([run3-rundepcheck-summary.txt](phase1-gate-1g3/run3-rundepcheck-summary.txt)).
`runnerlogs.py`: `problems: 0`; its 13,453 failed final-state reports are
runners that reported while the manager was down or stopping
([run3-runnerlogs.txt](phase1-gate-1g3/run3-runnerlogs.txt)).

`relburycheck.py`
([run3-relburycheck.txt](phase1-gate-1g3/run3-relburycheck.txt)):
r1 (kill at D+629ms) ended with all 400 buried, every release run twice and
every bury once. r2 added its 400 jobs with deadline D at 14:15:48, but
`crashafter.sh` killed the manager first, at 14:15:49.595 (D+1.6s), and
`relbury.sh` then logged "another restart holds the restart lock at
D+2000ms; no relbury crash"
([run3-relbury-driver.log](phase1-gate-1g3/run3-relbury-driver.log)). So r2's
reports met a `kill -9` 1.6s after D under another tag, which
`relburycheck.py` prints as `kill=None`; all 400 ended buried, each release
ran twice and each bury once.

Load: 1,362,690 runs of 1,337,620 keys in 2h15m. The stops were 10 `kill -9`
of a live manager (5 injected: relbury-r1, crashon-stall in the stall,
crashon-burst twice, crashafter; 5 scheduled), 3 clean stops mid-run and the
final clean stop ([run3-restarts.tsv](phase1-gate-1g3/run3-restarts.tsv)).
Two of the mid-run clean stops and the final one returned `rc=killed` with
`aliveAtReturn=y`, the existing `wr manager stop` behaviour Run 2 describes.
For the two mid-run ones, `stopstate.log` shows the pid as a zombie
(`state=Z`) when the stop command returned, and gone within 1s.
Manager RSS peaked at 27.7GB at the end, with 411,471 live jobs at
the last start.

### Double runs

`markers.py` found 4 double runs and no overlap
([run3-markers.txt](phase1-gate-1g3/run3-markers.txt)); `doubles.py` puts
each in a clean stop's `ended-while-down` bucket and none in any crash
window ([run3-doubles.txt](phase1-gate-1g3/run3-doubles.txt)). Each first run's
runner log
([run3-doubles-evidence.txt](phase1-gate-1g3/run3-doubles-evidence.txt))
shows the same sequence. For portal_compress 20261211T142033.47395 (key
`a3cae644...`), whose clean stop began at 14:57:04:

```text
14:56:46 started executing jobkey=a3cae644... pid=2871440
14:57:16 kill requested externally
14:57:16 failed to kill child of cmd pid=2874868 err="os: process already finished"
14:57:16 jobqueue Execute(a3cae644...): killed by user request; killing the cmd also failed: os: process already finished
14:57:16 wr runner exiting, having run 76 commands
```

| job | first run killed | clean stop began | second run |
| --- | --- | --- | --- |
| portal_compress 20261211T131300.21723 | 13:38:35, node-14-13 | 13:38:28 | 14:16:54, `attempts=1`, ran OK |
| portal_compress 20261211T135112.6654 | 14:09:53, node-14-17 | 14:09:49 | 15:12:22, `attempts=1`, ran OK |
| portal_compress 20261211T135112.46264 | 14:09:58, node-13-13 | 14:09:49 | 15:12:28, `attempts=1`, ran OK |
| portal_compress 20261211T142033.47395 | 14:57:16, node-13-15 | 14:57:04 | 15:12:48, `attempts=1`, ran OK |

So each first run was killed by the clean stop's `waitForRunnersToDie`, its
runner logged no "command ran OK", and the manager's log names none of the
four keys. The manager never acknowledged a completion; the second
reservation's `attempts=1` shows the store held the first as a failed
attempt. Each first run's exit-0 end marker is psimjob.sh's, written just
before the kill landed, which the soakgate docstring already describes.
This is the case Run 1 judged as not a double (its portal_dedupe
20261110T002458.13448), so none of the four counts, and no acknowledged
write was lost.

`soakgate.py` counts them because it matches only the exact line
`msg="jobqueue Execute(<key>): killed by user request"`, and treats any
suffix as a different outcome. Here a child of the command had already
exited, so `terminateChildren`'s failure is chained into the kill error and
`execProblems.resultErr` (`jobqueue/client.go`) appends it to the bury's
reason as `; killing the cmd also failed: os: process already finished`.
The soakgate docstring says such errors "do not change the line, as Execute
drops them when the command's own outcome buries the job"; at `5404c706`,
and on this branch now, `resultErr` appends every recorded problem whenever
the job is not archived. With the `KILLED` pattern widened to accept that
one suffix, the same inputs give `doubles inside=0 outside=0
acknowledged=0` and print the four as `killed`
([run3-soakgate-suffix.txt](phase1-gate-1g3/run3-soakgate-suffix.txt)).

### `wr status` just after each restart

[statustime.sh](phase1-gate-1g3/statustime.sh), unchanged, ran B
`wr status -i portal -z --limit 1`, A `wr status --limit 1`, C
`wr status -l 1` and B2 one after another as each start line reached
`restarts.tsv`. Times in ms; start is the `wr manager start` time from
`restarts.tsv`; backlog is the unfolded wal at the start
([run3-statustime.tsv](phase1-gate-1g3/run3-statustime.tsv)).

| start | after | start took | backlog | B | A | C | B2 |
| --- | --- | --- | --- | --- | --- | --- | --- |
| 13:07:59 | initial | 0.6s | 1.8MB | 67 | 57 | 51 | 60 |
| 13:23:26 | crash | 10.5s | 2.5MB | 56,495 | 169 | 49 | 1,146 |
| 13:30:23 | relbury-r1 | 22.2s | 5.7MB | 30,664 | 247 | 42 | 1,925 |
| 13:39:07 | clean | 19.2s | 0.0MB | 51,516 | 259 | 57 | 2,266 |
| 13:54:46 | crash | 35.9s | 13.5MB | 84,620 | 292 | 62 | 5,427 |
| 14:05:08 | crashon-stall | 25.6s | 12.2MB | 120,064, rc=1 | 353 | 68 | 32,175 |
| 14:09:06 | crashon-burst | 38.5s | 117.9MB | 11,357 | 416 | 67 | 86,516, rc=1 |
| 14:10:45 | clean | 29.5s | 121.7MB | 102,958 | 327 | 52 | 9,680 |
| 14:16:29 | crashafter | 35.2s | 44.8MB | 88,433 | 275 | 80 | 9,156 |
| 14:26:23 | crash | 35.0s | 23.4MB | 95,446 | 275 | 42 | 7,169 |
| 14:34:21 | crashon-burst | 35.7s | 103.6MB | 120,185, rc=1 | 431 | 75 | 11,085 |
| 14:42:01 | crash | 36.0s | 13.8MB | 120,097, rc=1 | 390 | 89 | 9,874 |
| 14:58:00 | clean | 30.2s | 4.4MB | 120,056, rc=1 | 319 | 74 | 59,079 |
| 15:13:43 | crash | 40.9s | 20.2MB | 120,122, rc=1 | 390 | 73 | 46,272 |

- C, the gate's criterion: at most 89ms after all 14 starts, against 60s.
  PASS.
- A: at most 431ms.
- B (reported, not gated, owner ruling 2026-11-18): over 60s after 9 of the
  14 starts, and the client gave up at 120s after 5 of them. B2 took up to
  59.1s and failed once (rc=1 after 86.5s). B's cost grows with history;
  item 2b.3 owns it.
- The unfolded backlog stayed at 0-128MB and the folder kept up: unlike Run
  2, no start replayed a growing wal. Starts took 10.5-40.9s with 114,000 to
  413,000 live jobs.

### Scale

Peak LSF RUN was 7,835 at 14:11:30
([run3-lsf.tsv](phase1-gate-1g3/run3-lsf.tsv)).
From 13:33 to 15:22, outside restarts, RUN held at 6,048-6,147 with PEND 0
in every sample; 104 of the 133 one-minute samples were 6,000 or more. RUN
read 0 during the clean stops at 14:10 and 14:57, when every runner exited,
as `orphans.tsv` shows ([run3-orphans.tsv](phase1-gate-1g3/run3-orphans.tsv));
after the crashes about 5,000 of 6,100 runners stayed up for the next
manager.

RUN went over the target twice, to 7,835 after the 14:10:45 start and 7,160
after the 14:58:00 start, each time for about 6 minutes. Both followed a
clean stop, which left no runners: 7,924 runners started from 14:10 to
14:13, 7,335 of them for `results_portal`, and 83 exited without running a
command. These
counts are runner processes, not commands. Counted from the start and end
markers, at most 5,989 `portal_*` commands ran at once in any minute of the
soak, so the `results_portal` limit of 6,000 held
([run3-portalconc.py](phase1-gate-1g3/run3-portalconc.py)).

### The packed runners

LSF killed seven packs, not one, for TERM_MEMLIMIT: at 13:11:54 and 13:12:21
(node-10-4-1), 13:41:36 (node-13-23), 14:12:05 (node-14-08), 14:13:38
(node-13-18), 14:58:15 (node-11-3-4) and 15:02:09 (node-10-4-1), with peaks
of 20.6-25.7GB against the pack's 20,480MB reservation
([run3-pack-kills.txt](phase1-gate-1g3/run3-pack-kills.txt)). The reservation is
40 slots of `BSUBPACK_SLOT_MEM=512`, while `results_portal` runners are in
scheduler group `1024:30:...`, 1GB each, so a full pack of portal runners
was given half the memory LSF would give the same runners one per job. Four
more packs ended `TERM_OWNER`, the daemon's own bkills of surplus packs,
having used at most 12MB.

LSF sends a pack SIGINT before its SIGKILL. 272 runners logged "wr runner
exiting ... because we received a signal to stop", in blocks of 36-40 at the
seven kill times and on the same hosts: for 828186[1] on node-13-23, at
13:39:44-13:39:45, before LSF's SIGKILL at 13:41:36. Each aborted its running
command (`runner received a signal to stop`), so 215 commands have no end
marker near those times. That is how wr treats a runner killed by real LSF;
here it hit 40 runners at once. None of these jobs is absent (`missing ...
absent=0`), none ran twice, and none overlaps another run. The daemon logged
`pack gone` for 828186[1] only, not for the other six; the runners' own exits
are what show those kills.

### Verdict and what needs fixing

Nothing in wr needs fixing from this run. No acknowledged completion,
release or bury was lost, and every double run is a first run killed by a
clean stop. Three things outside wr's job code do:

1. **`soakgate.py`'s kill matcher.** Its docstring's claim that Execute drops
   kill errors from a buried job's line is false, so a clean-stop kill whose
   child-process cleanup fails is counted as a double. Either widen `KILLED`
   to accept `; killing the cmd also failed: <err>` (and fix the docstring),
   with a test whose runner log holds that line and expects `killed`, or
   make wr leave kill-cleanup errors out of a killed job's reason. The
   first changes only the tool.
2. **bsubpack's slot memory.** Set `BSUBPACK_SLOT_MEM` to at least the
   largest runner group's memory (1024 for `results_portal`), or size packs
   from the requests they hold, so packs are not killed in a way LSF would
   not kill the same runners one per job. The daemon should also log every
   pack it sees end.
3. **Duration.** The run needs 3h on a filesystem whose free space other
   users do not swing by 75G in minutes. The soak wrote about 6GB; the
   guard stopped it because `/nfs/hgi` as a whole was full. A rerun should
   put `SOAK_ROOT` and the store where the guard measures the soak's own
   headroom, or start when `/nfs/hgi` has a margin far above the swing seen
   here.

Item 1g.3 stays unticked until a 3h run passes.

### Files

- [run3-soakgate.txt](phase1-gate-1g3/run3-soakgate.txt),
  [run3-soakgate-suffix.txt](phase1-gate-1g3/run3-soakgate-suffix.txt),
  [run3-relburycheck.txt](phase1-gate-1g3/run3-relburycheck.txt),
  [run3-markers.txt](phase1-gate-1g3/run3-markers.txt),
  [run3-doubles.txt](phase1-gate-1g3/run3-doubles.txt),
  [run3-runnerlogs.txt](phase1-gate-1g3/run3-runnerlogs.txt),
  [run3-rundepcheck-summary.txt](phase1-gate-1g3/run3-rundepcheck-summary.txt),
  [run3-dbstart-err.txt](phase1-gate-1g3/run3-dbstart-err.txt): analysis
  outputs.
- [run3-doubles-evidence.txt](phase1-gate-1g3/run3-doubles-evidence.txt),
  [run3-pack-kills.txt](phase1-gate-1g3/run3-pack-kills.txt): the double-run
  and pack-kill traces.
- [run3-restarts.tsv](phase1-gate-1g3/run3-restarts.tsv),
  [run3-statustime.tsv](phase1-gate-1g3/run3-statustime.tsv),
  [run3-hook.log](phase1-gate-1g3/run3-hook.log),
  [run3-stall.log](phase1-gate-1g3/run3-stall.log),
  [run3-ramp.log](phase1-gate-1g3/run3-ramp.log),
  [run3-orphans.tsv](phase1-gate-1g3/run3-orphans.tsv),
  [run3-relbury-driver.log](phase1-gate-1g3/run3-relbury-driver.log),
  [run3-lsf.tsv](phase1-gate-1g3/run3-lsf.tsv),
  [run3-disk.txt](phase1-gate-1g3/run3-disk.txt): the soak's own records.
- [run3-soak-go.sh](phase1-gate-1g3/run3-soak-go.sh),
  [run3-analyse.sh](phase1-gate-1g3/run3-analyse.sh),
  [run3-portalconc.py](phase1-gate-1g3/run3-portalconc.py): the launcher and
  analysis scripts.

## Run 2: 2026-11-18, 097dcf8c

Run on Wednesday 2026-11-18, 13:00:54 to 16:02 GMT, from farm22-wrstat01
on LSF queue `normal`, with the wr binary built once from an export of
`097dcf8c` (`customdb-f397b547`, log store the default). Work directory
`/nfs/hgi/wr/sb10-bigdb/customdb/1g3/`, soak tree `soak/run2/`.

**Verdict: not passed**, on scale (peak 4,968, not about 6,000) and on
`relburycheck.py`'s literal `problems: 1`. A rerun is needed after the fold
fix and the soak changes proposed below; this run's last hour (14:50 on)
does not measure the store alone.

### Method

- Source: `git archive 097dcf8c` into `src-097dcf8c/`, with `git init` and
  one local commit (`eb2dbb5`) so that `soak/config.sh` finds a checkout.
  `run.sh` built the soak's wr from it once; it was never replaced while
  runners were live.
- Launcher [run2-soak-go.sh](phase1-gate-1g3/run2-soak-go.sh) `main`: the
  first run's `soak-go.sh` with `SOAK_ROOT` `soak/run2`, `GOCACHE` in the
  work directory, `startprof.sh` from the start, and the ramp
  `RAMP0=1500 RAMP="0:1500 4:2500 8:3500 13:4500 18:5300 24:6000"`, so the
  `results_portal` target was 6,000 from t+24m
  ([run2-ramp.log](phase1-gate-1g3/run2-ramp.log)). Everything else as the
  first run: `HOURS=3`, `RESTART_MIN=15`, `USE_FUSE=1`, the same injectors,
  `relbury.sh` r1 and r2, `stopstate.sh`, `rundep.sh`, ports and isolated
  `HOME`, no `FIXTURE`, `WRDEV_PRODSIM_KEEP_DB=1`.
- [statustime.sh](phase1-gate-1g3/statustime.sh) and
  [startprof.sh](phase1-gate-1g3/startprof.sh) unchanged from the first
  run.
- After the run: `bjobs` listed no `wrpiso53312h3579731207_*` job and no
  manager pid from `restarts.tsv` was running, so the soak's own cleanup
  had finished and nothing was killed by hand. The store was kept for
  `dbstart`.
- Analysis: [run2-analyse.sh](phase1-gate-1g3/run2-analyse.sh), the first
  run's `analyse.sh` pointed at `src-097dcf8c` and `soak/run2`, with
  `GOCACHE` and its own `dbstart` build under the work directory. It ran as
  LSF job 951591 with 120GB reserved, since `dbstart` recovers the store's
  2.66M live jobs and the soak host had no memory to spare (Investigation).
- The investigation read the soak's `manager.log*`, `samples.tsv`,
  `statustime.tsv`, `lsf.tsv`, `lsfprobe.tsv`, its profiles, the host's
  `dmesg` and `atop` logs, and the first run's and battery10's records.
  [run2-starts.py](phase1-gate-1g3/run2-starts.py) and
  [run2-foldlag.py](phase1-gate-1g3/run2-foldlag.py) made the tables.

### Soak criteria

```text
nondurable source=wait inside=0 outside=0 runs=884856 outsidePct=0.0000
totals n/a
abandoned n=786 stalls=1 ok
doubles inside=0 outside=0 acknowledged=0
missing ran=871410 absent=0 excused=192
peakRUN=4968
```

| criterion | result |
| --- | --- |
| `missing` `absent=0` | PASS (871,410 keys ran, 0 absent) |
| `relburycheck.py` `problems: 0` | FAIL as printed (`problems: 1`); no acknowledged write lost (below) |
| `nondurable source=wait inside=0 outside=0` | PASS |
| `abandoned` line ends `ok`, `stalls` >= 1 | PASS (`n=786 stalls=1 ok`) |
| `doubles` `outside=0` | PASS |

`markers.py` found no double run and no overlap
([run2-markers.txt](phase1-gate-1g3/run2-markers.txt)). The 786 abandoned
reservations are 53 in the injected stall (lines at 13:54:43 and 13:55:43) and
733 in the line at 14:55:43, from the stall that was not injected (Waits, under
Investigation). `soakgate.py` prints `ok` when the soak had a stall window and
some reservation was abandoned; every abandoned reservation still has
`notDurable=0`. `rundepcheck.py`: 28 OK, 2 OK-late-add, 5 CHECK and 1
B-not-added. Each CHECK is a dependency run killed by a clean stop
(`D-noend-then-stop-clean`), as in the first run, and the B-not-added is the
last instance, which the soak ended before adding
([run2-rundepcheck-summary.txt](phase1-gate-1g3/run2-rundepcheck-summary.txt)).

`relburycheck.py`
([run2-relburycheck.txt](phase1-gate-1g3/run2-relburycheck.txt)): r1 (kill at
D+646ms) had no problem: all 400 buried, every release ran twice and every bury
once. r2 (kill at D+2126ms) had 180 releases and 180 buries acknowledged before
the kill; all 400 ended buried, each release job ran twice and each bury job
once. Its one problem is `BAD-JOB relb.r2.rel.113`, traced in
[run2-relbury-badjob.txt](phase1-gate-1g3/run2-relbury-badjob.txt):

1. Its first run exited 3 at 14:09:51.035. The manager recorded the
   release (state ready, attempt 1, ended 14:09:52.773) and was killed at
   14:09:53.126 before the runner had the reply; the runner logged
   `receive time out` at 14:10:53.
2. After the restart the job was ready in the `up` snapshot. A second
   runner ran it at 14:12:56 (its second and last attempt), it exited 3
   and was buried, as `--retries 1` requires.
3. At 14:13:02 the first runner reconnected and sent its release again.
   The job was no longer reserved by it, so the manager answered `bad job
   (not in queue or correct sub-queue)`.

So the release was durable but unacknowledged, the job ran exactly the
two times it should and ended buried, and no acknowledged release or bury
was lost, which is what spec.md says `problems: 0` shows. The rejection of
the stale retry is the expected answer to a report from a runner that no
longer holds the job. The first run, whose r2 kill came at D+2356ms, had
no such case. Whether the gate counts it is for the owner: either
`relburycheck.py` stops counting a `bad job` answer to a final-state report
the runner never had acknowledged when the store shows that report
applied, or the manager answers a repeated release idempotently. Either
way the gate's literal criterion fails on this run.

`runnerlogs.py` reported 5 runs as `rerun` (as the first run had 9), each a
runner whose final report was rejected after a stall or restart, this job
among them ([run2-runnerlogs.txt](phase1-gate-1g3/run2-runnerlogs.txt)).
Its 39,644 failed final-state reports (11,952 in the first run) are
runners that reported while the manager was down or swamped, mostly in the
last hour.

`dbstart` ran for 1h16m with a 63GB peak RSS, on a farm node
([run2-dbstart-err.txt](phase1-gate-1g3/run2-dbstart-err.txt)). It folded
the stopped store's 753MB backlog, 1,104,339 items in 73 minutes, 2,587-71,231
a minute with a mean transaction hold of 1-8s: about 15,000 items a
minute, on a host with no memory pressure.

Load: 884,856 runs of 871,410 keys over 3h. `history.bolt` was 9.6GB at
the soak's end and 10.6GB after `dbstart` folded the backlog. The stops
were 10 `kill -9` of a live manager (6 injected: relbury-r1, crashon-stall
in the stall, crashon-burst twice, relbury-r2, crashafter; 4 scheduled),
3 clean stops mid-run (each ending in `wrdev.sh`'s kill, below), 3
scheduled stops that found the manager already dead (`rc=skipped`), the
final clean stop, and 4 kernel OOM kills of the manager, which
`restarts.tsv` does not record
([run2-restarts.tsv](phase1-gate-1g3/run2-restarts.tsv)).

### `wr status` just after each restart

[statustime.sh](phase1-gate-1g3/statustime.sh), unchanged, ran B
`wr status -i portal -z --limit 1`, A `wr status --limit 1`, C
`wr status -l 1` and B2 (B again) one after another as each start line
reached `restarts.tsv`. Times in ms; backlog is the unfolded wal at the
start ([run2-statustime.tsv](phase1-gate-1g3/run2-statustime.tsv)).

| start (epoch) | after | backlog | B | A | C | B2 |
| --- | --- | --- | --- | --- | --- | --- |
| 1795006857 | initial | 3.5MB | 80 | 55 | 53 | 119 |
| 1795007767 | crash | 2.9MB | 34,931 | 201 | 105 | 1,705 |
| 1795008181 | relbury-r1 | 58.2MB | 37,005 | 180 | 99 | 2,698 |
| 1795008743 | clean | 97.8MB | 53,435 | 314 | 60 | 3,838 |
| 1795009738 | crash | 69.8MB | 77,872 | 669 | 46 | 6,243 |
| 1795010345 | crashon-stall | 118.2MB | 17,663 | 1,473 | 134 | 8,824 |
| 1795010561 | crashon-burst | 204.4MB | 105,170 | 740 | 66 | 10,590 |
| 1795010765 | clean | 258.5MB | 59,415 | 954 | 82 | 12,909 |
| 1795011091 | relbury-r2 | 294.7MB | 1,066, rc=1 | 38, rc=1 | 38, rc=1 | 35, rc=1 |
| 1795011173 | crashafter | 286.7MB | 42,553 | 1,220 | 130 | 10,220 |
| 1795011367 | crashon-burst | 328.7MB | 77,903 | 1,477 | 55 | 30,173 |
| 1795011799 | crash | 351.0MB | 25,828 | 1,642 | 79 | 18,010 |
| 1795012842 | crash | 376.5MB | 44,921 | 1,561 | 174 | 20,872 |
| 1795014168 | clean | 517.0MB | 120,110, rc=1 | 144, rc=1 | 221, rc=1 | 376, rc=1 |
| 1795015481 | OOM kill | 502.7MB | 120,100, rc=1 | 16,017 | 216 | 120,378, rc=1 |
| 1795016782 | OOM kill | 645.0MB | 120,097, rc=1 | 13,794 | 157 | 120,101, rc=1 |

- C, the gate's criterion: at most 216ms after every restart it could be
  measured at, against 60s. PASS where measured. Two readings failed fast (rc=1)
  because the manager had gone: at 1795011091 `crashafter` killed it a second
  after its start line, and at 1795014168 the OOM killer took it while B was
  waiting. The start at 16:01:23 never wrote a start line, as the soak ended
  during it, so it has no reading.
- A: at most 16.0s, both readings over 2s in the memory pressure after
  15:20.
- B (reported, not gated, owner ruling 2026-11-18): over 60s after 6 of
  the 16 starts; the client gave up at 120s after the last three.
  B2 reached 30.2s while the host was healthy and timed out twice at
  120s. B's cost grows with history, as the first run found; item 2b.3
  owns it.

### Scale

Peak LSF RUN was 4,968 at 13:22:02, with 1,624 PEND
([run2-lsf.txt](phase1-gate-1g3/run2-lsf.txt)). RUN was 4,000 or more in
123 of the 180 one-minute samples, 4,400 or more in 43 and 4,800 or more in
12. From 13:40 to 14:50, between restarts, RUN held at 4,200-4,590 with
1,000-6,800 PEND. After 14:50 it peaked at 4,222. RUN held at 3,755 and
3,730 while the manager was dead (15:10-15:20, 15:50-16:01): runners whose
manager had gone, waiting for the next one (`orphans.tsv`).

The farm set the cap, not the ramp. The ramp asked for 6,000 from t+24m
([run2-ramp.log](phase1-gate-1g3/run2-ramp.log)) and each portal burst was
sized for 6,000. Once RUN stopped rising, every `bjobs -p` sample in
[run2-lsf.txt](phase1-gate-1g3/run2-lsf.txt) gives two reasons for the
soak's pending jobs: "New job is waiting for scheduling" (a resubmission
burst that LSF had not yet dispatched) and, for the jobs LSF had looked
at, "Affinity resource requirement cannot be met because there are not
enough processor units to satisfy the job affinity request: 86-94 hosts"
or "Job slot limit reached: 93-94 hosts". Queue `normal` has no per-user
or per-queue job limit (`MAX -`, `JL/U -`) and shares by fairshare across
`WTSI`; its `RES_REQ` asks one core per job (`affinity[thread(1)]`). So
every host the queue could use had no free core or no free slot: the farm
was full. The soak did not record `bhosts` or `bqueues` during the run.
After it, at 16:30, queue `normal` held 28,499 jobs from all users with
24,555 pending, which shows a busy farm but not its state at 13:20-14:50.

Unlike the first run, the daytime farm was the limit here, so a rerun that
must reach about 6,000 needs a farm with about 1,500 more free cores for
this soak's user than this Wednesday afternoon gave. Nights and weekends
are when that is most likely, but this soak has no measurement of it. A
probe of free cores (`bhosts` summed over the hosts in `standard_hosts`)
before the start would show it.

### Investigation

Five things were seen while it ran: manager start times growing with each
restart (to 412s), the folder's `maxLag` growing (the operator saw 5m41s;
the peak was 17m35s at 14:56:50), minutes of reservation and add `p99` of
1-8s, manager RSS up to 76.8GB, and `load1` up to 1,196. They have three
causes, in the order they act.

#### 1. The soak's offered load was over three times battery10's

prodsim's dynamic portal mode (`developers/prodsim/soak.go`
`portalDynamic`) submits a burst every 5 minutes sized to keep the target
concurrency busy, and waits for nothing but its own adds. With bbolt's
slow adds the burst loop throttled itself; with the log store's fast adds
it did not ([run2-offered-load.txt](phase1-gate-1g3/run2-offered-load.txt)):

| soak | portal add p50 | portal bursts in 3h | jobs submitted | runs | live jobs at the last start |
| --- | --- | --- | --- | --- | --- |
| battery10 (bbolt, target 4,000) | 6.9-8.5s | 15 | 1,005,371 | 972,213 | 199,204 |
| first run (log, target 4,000) | 162-179ms | 36 | 2,765,033 | 853,677 | 1,922,266 |
| run2 (log, target 6,000) | 205-222ms | 28 | 3,534,488 | 884,856 | 2,663,130 |

Runs were about 0.9M in all three: the runners, not the store, set the
drain rate. In both log-store soaks submissions outran it, so the live
(incomplete) set grew by 0.6-0.9M jobs an hour, from 79,254 at the first
restart to 2,663,130 at the last. battery10's live set fell from 279,000
to 199,000. So battery10's 12-52s starts and 20GB RSS are not a like for
like baseline for the log store's starts and memory: they had 7-13 times
fewer live jobs.

#### 2. The folder fell behind, and no checkpoint completed after 13:41

The folder folds a `complete` record for each completion and an rglookup for
each added job, so its work follows the add rate. In run2 that was about 19,600
adds and 4,900 completions a minute. The folder's `"db writer" writer=fold`
lines folded 3,156,074 items in 134 minutes, a mean of 23,553 a minute, while
its `meanHold` rose from 0.1s to 4-6s per transaction as `history.bolt` grew on
NFS ([run2-fold.txt](phase1-gate-1g3/run2-fold.txt)). Measured in wal bytes
between `statustime.tsv` readings, the folder advanced 0.04-0.42MB/s while the
wal grew 0.08-1.39MB/s, faster in the first minutes after each start. The
unfolded backlog grew from 3MB at 13:15 to 753MB at 16:01 (`backlogBytes` in
[run2-statustime.tsv](phase1-gate-1g3/run2-statustime.tsv)), and 105 of the 134
fold lines report `maxLag` over 60s, 17 over 10 minutes. `dbstart`, folding the
rest of the backlog on an idle farm node after the soak, managed about 15,000
items a minute, so host load alone does not explain the shortfall. The first
run, with 15,400 adds a minute, folded about the same 22,000-27,000 items a
minute and kept up: its backlog never passed 43MB and most stops found one or
two wal files.

A checkpoint folds to its cut before it writes (spec.md "Checkpoints", step 2,
and `cutAndFold` -> `foldNow` in `store_checkpoint.go`), taking turns with the
folder. Once the backlog at a checkpoint's cut took longer to fold than the
manager lived (4-17 minutes between kills), no checkpoint finished. In five of
the six pre-stop goroutine dumps the checkpointer is in `cutAndFold` ->
`foldNow`
([run2-checkpoint-stacks.txt](phase1-gate-1g3/run2-checkpoint-stacks.txt)), and
the store directory after the soak holds one checkpoint, `0000000a.ckpt` from
13:41, and every wal file from `0000000a.wal` to `00000021.wal`, 2.3GB
([run2-store-listing.txt](phase1-gate-1g3/run2-store-listing.txt)). By the wal
deletion rule no wal file below the newest checkpoint's `walFrom` can be
deleted, so every start replayed and re-read all of it.

This is a defect of the log store against its spec. spec.md's Key
Decisions say "the folder trails the log by about a second", and its
Checkpoints section has a checkpoint every 5 minutes or 256MiB of wal; the
spec's lag-scaled fold transactions (`foldLagStep`) are its only answer to
a folder that falls behind, and here they did not stop the lag growing.
The spec has no bound on the backlog and no back-pressure on adds, and a
checkpoint that waits for the folder inherits its lag, so the wal and the
replay at each start grow without bound while adds outrun the folder. It
is not a bbolt regression in the usual sense: bbolt writes the same
rglookups inside the add's own transaction, which is why its adds took
7-8s and throttled prodsim. The log store moved that cost off the add's
reply path without bounding it.

#### 3. A co-tenant took the host's memory; four managers were OOM-killed

The soak host, farm22-wrstat01, has 91GB of RAM and 8 cores. From about
14:50 a `wrstat-ui` process owned by `mercury`, started from cron, grew from
1.4GB to 57-80GB (atop, [run2-memory.txt](phase1-gate-1g3/run2-memory.txt)).
On the first run's night it stayed at 5.9GB or less. With the manager
at 56-69GB the host ran out of memory, and the kernel's OOM killer killed
the soak's manager four times and `wrstat-ui` three times:

| manager pid | started serving | OOM-killed (wall clock) | anon RSS |
| --- | --- | --- | --- |
| 1402732 | 15:02:47 | about 15:04-15:05 | 56.6GB |
| 1616846 | 15:24:40 | about 15:32-15:33 | 69.2GB |
| 1850112 | 15:46:22 | about 15:48-15:49 | 68.7GB |
| 2062726 | 16:05:23 | about 16:07-16:08, during the final stop | 59.7GB |

`dmesg` times on this host run 7.0-8.4 minutes behind the wall clock; the
wall-clock times come from the last line of each manager's log and the
first `samples.tsv` row that finds it gone. The `wrstat-ui` kills were at
about 15:21, 15:43 and 16:03. So the scheduled stops at 15:17:48,
15:39:42 and 16:01:23 found no manager (`rc=skipped` in
[run2-restarts.tsv](phase1-gate-1g3/run2-restarts.tsv)), and the soak had
no serving manager for about 46 of its last 60 minutes, counting the three
356-412s starts. Nothing in the soak restarts a manager that dies on its
own.

The manager's memory is its live jobs. The in-use heap at 15:25:54, 74s after a
start that decoded 2,179,296 live jobs, was 28.3GB, 22.2GB of it the spec record
bodies `recoverIncompleteJobs` read
([run2-heap.txt](phase1-gate-1g3/run2-heap.txt)), which the decoded jobs'
strings alias (`flatReader.str`). That is 13KB a live job. battery10's pre-stop
heap was 1.9GB for 261,221 live jobs, 7.3KB a job, but its live set included the
fixture's 120,000 jobs, so the per-job figures are not comparable. The first run
reached 75.4GB with 1.92M live jobs on an otherwise idle host and was never
OOM-killed. Whether the log store holds more per live job than bbolt is unknown;
a heap profile of both stores holding the same job set would decide it. Memory
in proportion to live jobs is how the manager has always worked
(requirements.md: the manager holds every live job in memory), so the 64-77GB is
a consequence of cause 1, not a defect found here.

#### Start times

[run2-starts.txt](phase1-gate-1g3/run2-starts.txt) splits every start into
the phases the manager logs (`recovering: opened database`, `decoded live
jobs`, `built dependency-group state`, `enqueued prior jobs`):

| start | total | open | decode | dep groups | enqueue | live jobs | wal since checkpoint |
| --- | --- | --- | --- | --- | --- | --- | --- |
| 13:16 | 10.7s | 3.1s | 2.2s | 0.8s | 0.4s | 79,254 | - |
| 13:48 | 91.2s | 15.3s | 22.4s | 32.1s | 12.3s | 680,224 | 242MB |
| 14:06 | 72.9s | 21.6s | 28.4s | 12.3s | 7.7s | 1,002,045 | 563MB |
| 14:40 | 135.0s | 36.6s | 57.5s | 21.1s | 11.8s | 1,730,159 | 1,325MB |
| 15:02 | 356.0s | 56.3s | 223.8s | 55.8s | 16.3s | 2,081,837 | 1,730MB |
| 15:24 | 411.7s | 82.8s | 177.9s | 128.8s | 17.2s | 2,179,296 | 1,807MB |
| 15:46 | 399.3s | 107.9s | 203.2s | 64.3s | 18.5s | 2,465,658 | 2,088MB |

Start time follows the live set first. Until 14:40, decode cost 27-50us
a live job, as in the first run (25-33us), and the four in-memory phases
grew with the live set. The `opened database` phase also grew with the wal
since the checkpoint: 36.6s at 1.73M live jobs and 1.3GB of wal against
the first run's 23.1s at 1.76M live jobs with checkpoints keeping up. From
15:02 decode cost 82-108us a job and dependency groups up to 129s: those
three starts ran in the memory pressure of cause 3: in each 10-minute atop
interval from 14:50 the page cache was 0.1-13GB (51-57GB before 13:50),
the kernel made up to 22,986 direct-reclaim stalls an interval (0 or 1
before 14:50) and swapped up to 2.2M pages out
([run2-memory.txt](phase1-gate-1g3/run2-memory.txt)). At the per-job costs
of 14:40, those three starts would have taken roughly 170-240s, so roughly
half of their 356-412s was host memory pressure; the rest is the live set
and the unbounded wal. Start time does not follow the unfolded
backlog as such: the backlog is folded in the background, not during the
start. It follows the wal kept since the last checkpoint, which cause 2
let grow.

spec.md sets no start-time target. requirements.md records recovery time
in proportion to live bytes on NFS as a property only D3's lazy recovery or
D5's local copy removes, so the growth with the live set is inherited, not
a regression. battery10's 12-52s starts had at most 279,000 live jobs.

#### Host load

`load1` reached 1,196 at 15:49:36, 730-801 in the next minute and 351 in atop's
15:40-15:50 interval. Every sample over 100 (14:58, 15:05, 15:27, 15:49-15:53)
falls in the memory pressure: the first two around the OOM kill of pid 1402732,
15:27 with the manager at 74.6GB, and 15:49 at the OOM kill of pid 1850112
([run2-memory.txt](phase1-gate-1g3/run2-memory.txt)). Linux counts tasks in
uninterruptible sleep, such as direct reclaim and swap-in, in the load average,
and atop counted 13,495 direct-reclaim stalls and 2.2M pages swapped out in its
15:40-15:50 interval, so a load of 1,196 on 8 cores is tasks stalled on memory,
not CPU demand. Before 14:50 `load1` stayed under 70 (in the injected NFS stall
and at manager starts). Whether the manager's threads or `wrstat-ui`'s made up
those tasks is unknown: atop does not record per-process load.

#### Waits

Outside the injected stall (13:54-13:58), every minute with reservation
or add wait `p99` over 1s was at or after 14:50, in the memory pressure
([run2-fold.txt](phase1-gate-1g3/run2-fold.txt)): reservation p99 1.1s
(14:50), 2.2s (14:55), 4.7s (15:03), 8.2s (15:27), 1.8s and 3.0s
(15:47-15:48); add p99 4.9s (15:03) and 8.2s (15:27), plus 1.0-2.1s at
14:17, 14:23 and 14:41. One stall was not injected: from 14:55:08 to the
clean stop at 14:55:43, writes stopped being durable within 10s. 1,433
`jarchive` replies took 10-21s and 733 reservations were abandoned
(`notDurable=0 abandoned=733`), while the page cache was collapsing from
21.5GB toward 0.1GB in atop's 14:50-15:00 interval. Its cause is not
established: this manager had no pprof (port 6331 was still bound by its
predecessor when it started), so there is no goroutine dump of it.

#### The clean stop killed after 68s

At 14:55:43 the clean stop of pid 1198417 spent about 50s in
`waitForRunnersToDie` while LSF RUN fell from 4,081 to 44, and the manager
logged "gave up waiting for runners to exit" at 14:56:44 and "gracefully
stopped" at 14:56:51. `wr manager stop` returned at 14:56:51 with the
process still alive, so `wrdev.sh` killed it (`aliveAtReturn=y`). All three
clean stops of a live manager mid-run ended that way, as did 3 in the
first run, 4 of 5 in battery10 and 5 of 5 in nohold-g3b: an existing
behaviour of `wr manager stop`, not new here.

#### What is unknown

- Whether the folder alone, with no `dbstart` reading jobs beside it,
  keeps up at run2's add rate on a quiet host. Everything measured says
  not: it was short of that rate before 14:50, and `dbstart` on an idle
  farm node folded about 15,000 items a minute.
- Whether the log store holds more memory per live job than bbolt.
- The cause of the 14:55:08 durability stall.
- How many free cores the farm offers this user at night or at a weekend.

### Proposed next steps

1. **Bugfix: bound the fold backlog and free checkpoints from it.** Route
   through `/bugfix` with a red test first: a log store whose folder is
   slowed by a test hook below the rate of adds, run past several
   checkpoint intervals, must still complete checkpoints and keep its wal
   files bounded; today it completes none. The spec owner should choose
   the fix, as each option changes spec.md: let a Phase 1 checkpoint hold
   the overlay's spec records, as the Phase 2 checkpoint already does
   (Checkpoints, step 3), so it no longer waits for the folder; make adds
   wait, boundedly, while the backlog is over a limit, the back-pressure
   bbolt's in-transaction rglookups gave; or make folding rglookups,
   about 80% of the items in this soak, cheaper. A scale check after the
   fix: `wrdev.sh` or a soak with a sustained 20,000 adds a minute on NFS
   against a multi-GB `history.bolt`, where `maxLag` must stay bounded.
2. **Owner ruling on the soak's offered load.** prodsim's dynamic portal
   submits on a timer whatever the farm drains, so on the log store the
   live set grows by up to 0.9M jobs an hour and dominates start time and
   memory. battery10's shape held its live set at 200,000-280,000 only
   because bbolt's adds were slow. Either cap prodsim (skip a burst while
   the portal's incomplete jobs exceed, say, twice the target), so a rerun
   measures the store at battery10's live set, or keep the growth and add
   a memory and start-time budget for it to the gate. The first is the
   comparison the gate asks for.
3. **A soak host the soak cannot starve or be starved on.** farm22-wrstat01
   also runs `mercury`'s `wrstat-ui` from cron, which reached 57-80GB on
   this afternoon; between them the kernel OOM-killed the two seven
   times. Run the rerun where nothing else needs the memory, or at night
   when `wrstat-ui` stayed at 5.9GB, and add a watchdog that ends the soak
   (with its own cleanup) when `MemAvailable` falls below about 10GB.
   The soak should also record a manager that dies on its own as a stop,
   since `doubles.py` and `soakgate.py` window their checks on
   `restarts.tsv`.
4. **Then the about 6,000-runner rerun, at a weekend.** This Wednesday
   afternoon the farm capped the soak at 4,200-4,970 with every candidate
   host full; the first run's night supplied 4,110 with PEND about 0 but
   was never asked for more. A Saturday or Sunday start is the likeliest to
   find about 1,500 more free cores. Before starting, check free slots on
   `standard_hosts` (`bhosts`) and `bqueues normal` PEND, and start only
   if about 6,500 cores are free; then confirm the plateau in `lsf.tsv`
   as RUN about 6,000 with PEND about 0, as the first run's record says.
   Rerun only after 1-3, or the rerun will repeat this one.

### Files

- [run2-soakgate.txt](phase1-gate-1g3/run2-soakgate.txt),
  [run2-relburycheck.txt](phase1-gate-1g3/run2-relburycheck.txt),
  [run2-markers.txt](phase1-gate-1g3/run2-markers.txt),
  [run2-doubles.txt](phase1-gate-1g3/run2-doubles.txt),
  [run2-runnerlogs.txt](phase1-gate-1g3/run2-runnerlogs.txt),
  [run2-rundepcheck-summary.txt](phase1-gate-1g3/run2-rundepcheck-summary.txt),
  [run2-dbstart-err.txt](phase1-gate-1g3/run2-dbstart-err.txt),
  [run2-relbury-badjob.txt](phase1-gate-1g3/run2-relbury-badjob.txt):
  analysis outputs.
- [run2-restarts.tsv](phase1-gate-1g3/run2-restarts.tsv),
  [run2-statustime.tsv](phase1-gate-1g3/run2-statustime.tsv),
  [run2-hook.log](phase1-gate-1g3/run2-hook.log),
  [run2-stall.log](phase1-gate-1g3/run2-stall.log),
  [run2-ramp.log](phase1-gate-1g3/run2-ramp.log),
  [run2-orphans.tsv](phase1-gate-1g3/run2-orphans.tsv): the soak's own
  records.
- [run2-lsf.txt](phase1-gate-1g3/run2-lsf.txt): scale.
- [run2-offered-load.txt](phase1-gate-1g3/run2-offered-load.txt),
  [run2-fold.txt](phase1-gate-1g3/run2-fold.txt),
  [run2-checkpoint-stacks.txt](phase1-gate-1g3/run2-checkpoint-stacks.txt),
  [run2-store-listing.txt](phase1-gate-1g3/run2-store-listing.txt),
  [run2-starts.txt](phase1-gate-1g3/run2-starts.txt),
  [run2-memory.txt](phase1-gate-1g3/run2-memory.txt),
  [run2-heap.txt](phase1-gate-1g3/run2-heap.txt): investigation evidence.
- [run2-soak-go.sh](phase1-gate-1g3/run2-soak-go.sh),
  [run2-analyse.sh](phase1-gate-1g3/run2-analyse.sh),
  [run2-starts.py](phase1-gate-1g3/run2-starts.py),
  [run2-foldlag.py](phase1-gate-1g3/run2-foldlag.py): the launcher,
  analysis and table scripts.

## Run 1: 2026-11-09/10, fe45846d

Run on 2026-11-09/10 (23:34:52 to 02:40 GMT, a weeknight) from
farm22-wrstat01 on LSF queue `normal`, with the wr binary built once from an
export of HEAD `fe45846d` (`customdb-f397b547`, log store the default) and
never replaced while runners were live. Work directory
`/nfs/hgi/wr/sb10-bigdb/customdb/1g3/`.

**Verdict: not passed, on scale and on the status criterion.** All five
soak criteria pass.

- Scale: peak LSF RUN was 4,110, not about 6,000. The ramp capped it, not
  the farm (see Scale).
- Status: the gate's 60s criterion applies to B,
  `wr status -i portal -z --limit 1`, the limit-1 history query the gate's
  rationale names (the reviewer reads it the same way). B fails it three
  times: 71.6s after the injected restart 1794270818, a client timeout at
  120s after the scheduled crash 1794277091 (the manager took 3m18s), and
  75.3s for B2, the repeat that followed it. The literal `wr status -l 1`
  (`-l` is `--cmdline`) and `wr status --limit 1` never exceeded 3s.

The status criterion's scope is for the owner to rule on. It can stay in
1g.3, so its fix must land before a rerun, or move to 2b with a regression
test. spec.md's Phase 1 Gates do not contain it; only phase1-gate.md 1g.3
does. Phase1-gate.md's 1g.3 is left unticked.

The owner ruled on 2026-11-18 that C, the literal `wr status -l 1`, gates
and B moves to item 2b.3. Under that ruling this run fails on scale alone:
its C peaked at 152ms.

Trimmed outputs are in [phase1-gate-1g3/](phase1-gate-1g3/).

### Method

- Source: `git archive fe45846d` into `src-fe45846d/`, `git init` there (as
  battery10 did, so `soak/config.sh` finds a checkout), plus this item's
  `developers/wrdev.sh` fix (below). `run.sh` built the soak's wr from it.
- Launcher [soak-go.sh](phase1-gate-1g3/soak-go.sh) `main`: battery10's
  `soak-go.sh` unchanged except `FIXTURE` unset, its own ports
  (53310-53313, pprof 6331), an isolated `HOME` (as runstate-gate
  nohold-g3b: `~/.wr_config.yml` names farm TLS certs, which `wrdev.sh`
  refuses for an isolated manager) and one extra watcher. So: `HOURS=3`,
  `RESTART_MIN=15`, battery10's crash/clean kind list, `USE_FUSE=1`
  (`FUSE_ON_AT=3 FUSE_OFF_AT=4 STALL_AFTER_MIN=7 STALL_SECS=180`),
  `RAMP0=600 RAMP="0:600 8:1200 16:2100 25:3000 40:3600 60:4000"`,
  `RUNNER_FILELOG=1`, injectors `crashon.sh` (stall 90, burst 60, burst 45),
  `crashafter.sh 8 300`, `relbury.sh` r1 (400 jobs, kill D+500ms) and r2
  (400, D+2000ms), `stopstate.sh`, `rundep.sh`.
- [statustime.sh](phase1-gate-1g3/statustime.sh) watched `restarts.tsv`. At
  every stop line it recorded the store's unfolded wal backlog
  ([walbacklog.py](phase1-gate-1g3/walbacklog.py): `history.bolt`'s
  `meta/folded` position read without a lock, and the wal bytes after it).
  At every start line it recorded the backlog the new manager opened with,
  then ran one after another: B `wr status -i portal -z --limit 1`, A
  `wr status --limit 1`, C `wr status -l 1`, B2 = B again, then the backlog
  again. Output: [statustime.tsv](phase1-gate-1g3/statustime.tsv).
- From 00:17 [startprof.sh](phase1-gate-1g3/startprof.sh) took goroutine
  dumps every 4s for 40s after each start. For restart 1794270077 only, its
  first version also took a CPU profile. That clashed with prodsim's own
  post-start CPU profile, which then holds only an error message.
- Analysis: [analyse.sh](phase1-gate-1g3/analyse.sh) `main`, the soak
  README's steps with the export's tools and `dbstart` built from it, run
  after the manager's final stop.
- A 20-minute smoke soak (`soak-go.sh smoke`: ramp 100, restarts every 3
  minutes, one 40s stall, one relbury batch) checked the tooling first. Its
  first attempt found the `wrdev.sh` defect below.

### Soak criteria

```
nondurable source=wait inside=0 outside=0 runs=853677 outsidePct=0.0000
totals n/a
abandoned n=189 stalls=1 ok
doubles inside=0 outside=0 acknowledged=0
missing ran=838938 absent=0 excused=289
peakRUN=4110
killed portal_dedupe 20261110T002458.13448 outside reserved=1794270979
```

`relburycheck.py`: `problems: 0`. r1: kill at D+583ms, all 400 buried, every
release ran twice and every bury once. r2: kill at D+2356ms, 176 buries
acknowledged before the kill, all 400 buried, each ran once.

| criterion | result |
| --- | --- |
| `missing` `absent=0` | PASS (838,938 keys ran, 0 absent) |
| `relburycheck.py` `problems: 0` | PASS |
| `nondurable source=wait inside=0 outside=0` | PASS |
| `abandoned` line ends `ok`, `stalls` >= 1 | PASS (`n=189 stalls=1 ok`) |
| `doubles` `outside=0` | PASS |

The 189 abandoned reservations are all in one `"reservation wait"` line at
00:28:59, inside the 206s commit stall (`p50=9.93s max=10.0s`, the 10s
`reserveDurableWait`), from the manager the `crashon-stall` kill then took
down ([abandoned-lines.txt](phase1-gate-1g3/abandoned-lines.txt)).

`markers.py` found one double run, portal_dedupe
20261110T002458.13448. Its first run exited 0 at 1794270994, 15s after the
clean stop began at 1794270979. `soakgate.py` prints it as `killed`: that
run's runner logged `killed by user request` for that reservation, so it
does not count. `rundepcheck.py`: 36 OK, 1 OK-late-add, and 3 CHECK. Each
CHECK is a run killed by a clean stop (`B-noend-then-stop-clean`).

Load: 853,677 runs of 838,938 keys over 3h. There were 18 stops: 13
`kill -9` (6 injected: relbury-r1, crashon-stall in the stall, crashon-burst
twice, relbury-r2 and crashafter; 7 scheduled) and 5 clean.
`history.bolt` was 11.35GB at the end.

### Scale

Peak LSF RUN was 4,110 (1794275782; [lsf-peak.txt](phase1-gate-1g3/lsf-peak.txt)),
against "about 6,000". The ramp set that ceiling, not the farm. Its last
stage sets the `results_portal` target to 4,000 at t+60m
([ramp.log](phase1-gate-1g3/ramp.log)), and the soak's other jobs add
about 110. In the soak's `run/prodsim-1794267292/lsf.tsv`, every sample
near the peak has PEND about 0: RUN 4,104 with PEND 1, 4,108 with 6,
4,109 with 0 and 4,110 with 0 twice. LSF ran everything wr submitted. Only
11 of the 181 samples are above 4,000.

The large PEND values, up to 7,700 (1794271328, with RUN 1,533), are the
resubmission bursts after a restart, when RUN has fallen to a few hundred
or about 1,000. RUN took 9 and 15 minutes to climb back to 3,900 after the
restarts at 1794275007 and 1794274011. After 1794276069 it reached only
2,347 before the next stop. With a restart every 15 minutes, the plateau
is short. The run was already at night, so time of day is not the lever.

battery10 reached 6,104 with the same `RAMP` because it ran from
`FIXTURE` fix120k, whose 120,000 incomplete jobs (battery10 `RESULTS.md`
line 17) ran alongside the portal ramp. 109 of its 180 samples are above
4,300, though 6,104 itself is a single sample. runstate-gate nohold-g3b
reached 3,733.

The gate asks for both "battery10 shape" and about 6,000 runners "without
`FIXTURE`", which conflict: battery10's shape reaches about 6,000 only with
its fixture. A rerun must:

- raise `RAMP` to about 6,000, for example by appending `75:5000 90:6000`
  or compressing the stages;
- reach the plateau quickly, since RUN took 9 to 15 minutes to rebuild
  after each 15-minute restart;
- confirm the plateau in `lsf.tsv` as RUN about 6,000 with PEND about 0.

B (below) should be expected to get worse at 6,000 runners, because
history grows faster.

### `wr status` just after each restart

`-l` is `--cmdline`, so the gate's literal `wr status -l 1` asks for the
jobs whose command line is `1`. It reads no history (C below). The
incidental the gate cites (from 1f.11, owned by 2b) is about the history
paths `historyRead.offerArchived` and `addOverlayStatus`. The limit-1
history query that reaches them is `-i <substr> -z --limit 1` (B), the
same query as `TestReliable4StatusLimitPushdown` and prodsim's
`status_fofn_z`. Times in ms. Backlog is the unfolded wal at the new
manager's start.

| start (epoch) | kind | backlog | B | A | C | B2 |
| --- | --- | --- | --- | --- | --- | --- |
| 1794267298 | initial | 0 | 75 | 59 | 55 | 54 |
| 1794268202 | crash | 110KB | 12,905 | 79 | 47 | 680 |
| 1794268605 | relbury-r1 | 545KB | 20,035 | 94 | 44 | 783 |
| 1794269150 | clean (killed) | 14.1MB | 32,400 | 165 | 74 | 895 |
| 1794270077 | crash, onto fusestall | 1.6MB | 37,876 | 244 | 61 | 3,301 |
| 1794270704 | crashon-stall | 2.1MB | 2,586 | 284 | 50 | 2,426 |
| 1794270818 | crashon-burst | 7.5MB | **71,646** | 334 | 43 | 3,388 |
| 1794271072 | clean, direct | - | 36,708 | 365 | 56 | 2,551 |
| 1794271249 | relbury-r2 | - | 46,866 | 503 | 85 | 3,533 |
| 1794271416 | crashafter | - | 30,010 | 396 | 42 | 3,460 |
| 1794271611 | crashon-burst | - | 45,835 | 519 | 46 | 3,483 |
| 1794272017 | crash | - | 29,158 | 539 | 54 | 3,439 |
| 1794272980 | crash | - | 22,703 | 777 | 60 | 4,664 |
| 1794274011 | clean | - | 24,109 | 779 | 43 | 5,715 |
| 1794275007 | crash | 7.2MB | 36,760 | 946 | 52 | 9,974 |
| 1794276069 | clean (killed) | 1.4MB | 29,213 | 1,271 | 52 | 9,558 |
| 1794277091 | crash | 23.1MB | **120,121, rc=1** | 2,852 | 152 | **75,263** |

Rows marked `-` have their backlog in [statustime.tsv](phase1-gate-1g3/statustime.tsv).
At 1794277091 the client gave up at 120s ("rc=1"). The manager logged that
`getbr` as taking 3m18s, and a web seed's `getrs` of the same rep groups as
2m59s ([slow-requests.txt](phase1-gate-1g3/slow-requests.txt)).

- C, the literal command: max 152ms. PASS.
- A: max 2.85s. PASS.
- B: over 60s at injected restart 1794270818 (71.6s) and at scheduled
  crash 1794277091 (over 120s). B2, its repeat at 1794277091, took 75.3s,
  a third reading over 60s. FAIL.

#### Cause of B's times

It is not the overlay decode that the 1f.11 incidental describes. The
overlay was small at each start (at most 23MB of wal), the folder runs
throughout, and B's time does not follow the backlog (2.6s at 2.1MB, 32.4s
at 14.1MB, 71.6s at 7.5MB). Two things cause it:

1. **The query is O(history bytes).** For every key of every rep group
   matching `portal`, `historyRead.offerArchived` calls `folded`, a bbolt
   `Get` of that job's whole complete record from `jobsComplete`, to offer
   its facets. That is nearly every record in the 11GB `history.bolt`.
   bbolt's own `retrieveOldestCompleteJobsByRepGroup` (`db.go`) does the
   same per-key `completeJobBucket.Get`, so this shape predates the log
   store.
2. **Cold pages over NFS and competing readers make each byte dearer.**
   B, the first run after a restart, took 2.6s to 198s (the manager's time
   for the one the client gave up on). B2, run straight after B, took
   0.7-0.9s at the first three restarts, 2.4-5.7s in the middle of the
   run and 9.6-10.0s at 1794275007 and 1794276069. It grows with history
   size, and at 1794277091 it took 75.3s. A warm repeat can therefore
   also exceed 60s, so cold pages are not the whole cause. The cost is
   O(history bytes read). Cold `history.bolt` page faults and the
   concurrent whole-file backup copy raise the cost of each byte. The
   goroutine dumps in the slow windows
   ([goroutines-1794277091-g20.txt](phase1-gate-1g3/goroutines-1794277091-g20.txt))
   show the `getbr`, the web status seeds (`writeStatusCountSeed` ->
   `retrieveCompleteJobStatusByRepGroup`, which also `Get`s each record) and
   the folder's commit (`foldHistoryLookups` `Put`) all in
   `Page.FastCheck`, a page fault on the `history.bolt` mmap. The backup
   tick's `shipHistory` was meanwhile copying the whole `history.bolt` with
   `tx.WriteTo` (the Phase 1 caveat spec.md names). In the last window the
   folder fell behind while `getbr`, the web seeds and `shipHistory`
   competed: the backlog grew from 23MB to 46MB in 200s. The
   CPU profile of the 32.4s window (`poststart.1794269150`) used 57% of
   one core over 30s, so the manager was waiting on I/O, not computing.
   The one fast first run (2.6s, crashon-stall) is not explained. It opened
   through `fusestall`, which keeps its page cache across opens
   (`-coherent`), but so did the 37.9s and 71.6s starts.

The same history-path status calls went over 60s in the bbolt soaks too.
prodsim's own calls ([prodsim-status-calls-compare.txt](phase1-gate-1g3/prodsim-status-calls-compare.txt)):

| soak | `status_fofn_z` over 60s / max | `status_portal_summary` over 60s / max |
| --- | --- | --- |
| battery10 (bbolt, develop) | 8 / 120.6s | 4 / 120.0s |
| runstate-gate nohold-g3b (bbolt) | 1 / 100.9s | 5 / 97.4s |
| this soak (log store) | 1 / 99.2s | 3 / 120.1s |

The comparison is indicative, not like-for-like. It counts prodsim's own
status calls over each whole soak, not calls timed just after restarts, and
battery10 started on a 7GB fixture database while this soak's history grew
from empty to 11.35GB. It shows that the same history-path shape is slow on
bbolt, so this is not a log-store regression: it is the existing
O(history) shape of the history status paths, which the log store keeps in
Phase 1. It gives no bbolt timing just after a restart.

Proposed fix, for the owner to route: the 1f.11 incidental's fix (2b, D3)
should cover folded entries as well as overlay ones. Status and control
paths should read a key's facets (state, times, requirements) from a small
per-key index, or from a segment footer or index in Phase 2, not `Get` the
whole record. That makes a limit-1 `-z` query read O(rep groups + limit)
bytes, not O(history). Phase 2's incremental backup, which stops copying
`history.bolt` whole, removes the competing reads. Neither is a small fix,
so no product code changed here. A cheap reproducer: a store seeded with a
multi-GB folded history, page cache dropped (or `history.bolt` on NFS
reopened), then `wr status -i <substr> -z --limit 1` timed. After the fix
it should not grow with the history's size, as B and B2 did here.

### Other observations

- Three clean stops (1794269140, 1794275973, 1794278082) logged
  `aliveAtReturn=y`, so `wrdev.sh` killed the manager after `wr manager stop`
  reported success. This is not new: battery10 had 4 of 5 clean stops like
  that, and nohold-g3b 5 of 5.
- `dbstart` ran for 17 minutes. It folded the stopped store's backlog,
  logging `db writer writer=fold` lines with a mean hold of 3.7-5.2s per
  transaction on NFS.

### Tooling fix: prodsim with `WRDEV_PRODSIM_DBDIR` and the log store

The first smoke soak failed at the first manager start:
`mkdir .../.wr-prod_production/db: file exists`. `wrdev.sh prodsim`, which
`run.sh` always runs with `WRDEV_PRODSIM_DBDIR`, links `$PROD_RUN/db` to
`$WRDEV_PRODSIM_DBDIR/db` without creating the target. bbolt created the
file through the dangling link, but the log store's `createStoreDir`
(`os.MkdirAll`) cannot create a directory through one. `developers/wrdev.sh`
now removes an earlier run's store with `rm -rf`, makes the target an
empty directory when there is no fixture (wr makes a new store in an empty
directory), and its cleanup (without `WRDEV_PRODSIM_KEEP_DB`) removes the
store and the `$PROD_RUN/db_bk*` backup directories with `rm -rf`. It
still removes `$WRDEV_PROD_BKFILE*` with `rm -f`, which leaves a log-store
backup directory there (the soak does not set `WRDEV_PROD_BKFILE`). Other
scenarios also still `rm -f` what are now store directories; both are
recorded as an open entry in [incidentals.md](../phases/incidentals.md).
There is no test harness for
`wrdev.sh`. The failed smoke start was the red run, and the second smoke
soak and the main soak are the green runs. A dangling `managerdbfile`
symlink is a behaviour change from bbolt, recorded in
[incidentals.md](../phases/incidentals.md).

### Files

- [soakgate.txt](phase1-gate-1g3/soakgate.txt),
  [relburycheck.txt](phase1-gate-1g3/relburycheck.txt),
  [markers.txt](phase1-gate-1g3/markers.txt),
  [doubles.txt](phase1-gate-1g3/doubles.txt),
  [rundepcheck-summary.txt](phase1-gate-1g3/rundepcheck-summary.txt):
  analysis outputs.
- [restarts.tsv](phase1-gate-1g3/restarts.tsv),
  [hook.log](phase1-gate-1g3/hook.log),
  [stall.log](phase1-gate-1g3/stall.log),
  [ramp.log](phase1-gate-1g3/ramp.log),
  [lsf-peak.txt](phase1-gate-1g3/lsf-peak.txt): the soak's own records.
- [statustime.tsv](phase1-gate-1g3/statustime.tsv),
  [slow-requests.txt](phase1-gate-1g3/slow-requests.txt),
  [goroutines-1794277091-g20.txt](phase1-gate-1g3/goroutines-1794277091-g20.txt),
  [prodsim-status-calls-compare.txt](phase1-gate-1g3/prodsim-status-calls-compare.txt),
  [abandoned-lines.txt](phase1-gate-1g3/abandoned-lines.txt): status timing
  evidence.
- [soak-go.sh](phase1-gate-1g3/soak-go.sh),
  [analyse.sh](phase1-gate-1g3/analyse.sh),
  [statustime.sh](phase1-gate-1g3/statustime.sh),
  [walbacklog.py](phase1-gate-1g3/walbacklog.py),
  [startprof.sh](phase1-gate-1g3/startprof.sh): the launcher, analysis and
  watchers.
