# Phase 2 gate: crash soak repeated (item 2g.3)

Gate (spec.md, Implementation Order, Phase 2, Gates; phase2-gate.md item
2g.3): repeat item 1g.3's crash soak with the same pass criteria against the
final store. Those are a staged ramp to about 6,000 runners for at least
3h, with injected stalls and crashes and `relbury.sh` batches; `soakgate.py`'s
`missing` line has `absent=0`; `relburycheck.py` prints `problems: 0`;
`soakgate.py --source wait` prints `nondurable source=wait inside=0
outside=0` with an `abandoned` line ending `ok` and `stalls` at least 1; the
`doubles` line has `outside=0`; and `wr status -l 1` timed just after each
injected restart stays under 60s. 2g.3 also fails if `wr status -i <rep
group> -z --limit 1`, timed just after each injected restart, takes more
than 5s, since item 2b.3 was to make it independent of history size.

Three runs so far. Run 3 passes every criterion with the strict
`soakgate.py` (the kill-request rule reverted), so item 2g.3 is implemented.

- [Run 3](#run-3-2026-12-16-0bc21e7b) (2026-12-16, 0bc21e7b, with the
  runner fix dc92989c): passed. `doubles inside=0 outside=0
  acknowledged=0`, with one run printed `killed` under the rule
  `soakgate.py` has always had. No runner log ends with "kill requested
  externally" (Run 2: 45). `wr status -i portal -z --limit 1` took at most
  1,649ms, `wr status -l 1` at most 69ms. The stall came at 6,115 runners
  and abandoned 15 reservations (`ok`). The steady-state archive p99 was
  0.01s (Run 2: 51.7s). 3h00m56s, RUN at or above 6,000 from 25 minutes
  in, median 6,110.
- [Run 2](#run-2-2026-12-16-09d5231a) (2026-12-16, 09d5231a): not passed.
  `soakgate.py` printed `doubles outside=47`, none acknowledged: 45
  runners on one host, node-14-08, had commands that exited 0 but that the
  runners had not seen exit when a clean stop killed them, so the next
  manager re-ran them. A rule that excused them was later reverted, as the
  runners had blocked in a wr defect, now fixed
  ([the runner fix](#the-runner-fix)). Every other criterion
  passes. `wr status -i portal -z --limit 1` took at most 664ms, about
  400ms up to 1.71M completions.
  The stall came at about 6,100 runners and abandoned 7 reservations
  (`ok`). The run lasted 3h00m36s on a 6,000-runner plateau from 25 minutes
  in, and each injector ran once.
- [Run 1](#run-1-2026-12-11-5beb5f91) (2026-12-11, 5beb5f91): not passed.
  `wr status -i portal -z --limit 1` grew with the history from 59ms to
  22.7s, over 5s after 7 starts: the query still visits every completed key
  of the rep group, and finds each one by binary searching every newer
  sealed segment (a red test reproduces it). The `abandoned` line printed
  `NONE`, as no runner reserved a job during the injected stall. The other
  criteria pass, with no double run, over 3h00m and a 6,000-runner plateau
  from 73 minutes in. Every injector ran twice (a leaked launcher subshell).

## Run 3: 2026-12-16, 0bc21e7b

Run on Wednesday 2026-12-16 from farm22-wrstat01 on LSF queue `normal`,
with the wr binary built once from a `git archive` export of `0bc21e7b`
(`/nfs/hgi/wr/sb10-bigdb/customdb/2g3/src-0bc21e7b/`, made a git repository
with one commit, `d25bd57 export of 0bc21e7b`). `0bc21e7b` has the
[runner fix](#the-runner-fix) (dc92989c) and `soakgate.py` without the
kill-request rule. Soak tree `soak/run5/prodsim-1797441377/`. The first
manager start returned at 17:16:24; the final clean stop began at 20:17:01
and ended at 20:17:20.

**Verdict: passed.** Every criterion passes with the strict `soakgate.py`.
It printed `doubles inside=0 outside=0 acknowledged=0`. Its one `killed`
line is a run whose runner logged "killed by user request", which
`soakgate.py` has excused since before 1c5e280e
([below](#the-one-killed-run)). No runner log ends with "kill requested
externally"; in Run 2, 45 did.

### Method

- Launcher [run3-soak-go.sh](phase2-gate-2g3/run3-soak-go.sh) `main`: Run
  2's launcher with only `SRC` (the new export), `HOME` (a fresh
  `home-r3`), `SOAK_ROOT` (a fresh `soak/run5`) and the header comment
  changed. So the same ports 5333x, `HOURS=3`, `RESTART_MIN=15`, restart
  kinds, the ramp to 6,000 from t+24m
  ([run3-ramp.log](phase2-gate-2g3/run3-ramp.log)), `fusestall` at
  scheduled restarts 5-6, the same injectors, the `flock` launch guard and
  the injector-exit guard.
- It was launched once.
  [run3-launch-guard.log](phase2-gate-2g3/run3-launch-guard.log) has one
  line, a process listing at 17:18 showed one copy of each injector and of
  `statustime.sh`, and each of the 6 injected kills has one stop and one
  start in `restarts.tsv`. There are 18 B readings for 18 starts.
- Runners were packed 16 to a real LSF job by bsubpack built from the
  export into a new work dir, with Run 2's `bsubpack.conf`
  (`BSUBPACK_SLOTS=16`, `BSUBPACK_SLOT_MEM=1024`, `BSUBPACK_PACK_CORES=2`,
  `BSUBPACK_MAX_PACKS=500`). All 676 packs ended "Successfully completed",
  the largest at 11.9GB of 16GB
  ([run3-packs.txt](phase2-gate-2g3/run3-packs.txt)).
- Analysis: [run3-analyse.sh](phase2-gate-2g3/run3-analyse.sh), Run 2's
  chain with Run 3's paths and the export's own `developers/soak/` tools,
  run on farm22-hgi01. A first attempt on farm22-ibackup01 hung in `go
  build` (one thread waiting on NFS) and was killed; the rerun's copy of
  the store overwrote its partial copy and matched the source's file list
  and sizes. `dbstart` ran on that copy of the stopped 1.9GB store in
  3m32s with an 8.4GB peak RSS, `rc=0`
  ([run3-dbstart-err.txt](phase2-gate-2g3/run3-dbstart-err.txt)).
- `/nfs/hgi` had 2,650G free at the start and never less than 2,634G;
  `/tmp` on farm22-wrstat01 stayed at 105G.

### Soak criteria

```text
nondurable source=wait inside=0 outside=0 runs=2098529 outsidePct=0.0000
totals n/a
abandoned n=15 stalls=1 ok
doubles inside=0 outside=0 acknowledged=0
missing ran=2058577 absent=0 excused=327
peakRUN=7995
```

| criterion | result |
| --- | --- |
| `missing` `absent=0` | PASS (2,058,577 keys ran, 0 absent, 327 excused) |
| `relburycheck.py` `problems: 0` | PASS; both batches raced the kill |
| `nondurable source=wait inside=0 outside=0` | PASS |
| `abandoned` line ends `ok`, `stalls` >= 1 | PASS (`n=15 stalls=1 ok`) |
| `doubles` `outside=0` | PASS (strict `soakgate.py`; one run `killed`, [below](#the-one-killed-run)) |
| `wr status -l 1` under 60s after each restart | PASS (at most 69ms) |
| `wr status -i portal -z --limit 1` at most 5s after each restart | PASS (at most 1,649ms) |
| at least 3h | PASS (3h00m56s) |
| about 6,000 runners | PASS from 17:41:25 (RUN >= 6,000 in 149 of 156 samples to the end, median 6,110) |

`markers.py` found 2,098,529 runs of 2,058,577 keys, no overlap, and 1 run
of a key after one that exited 0
([run3-markers-analysis.txt](phase2-gate-2g3/run3-markers-analysis.txt),
[run3-soakgate.txt](phase2-gate-2g3/run3-soakgate.txt),
[run3-doubles.txt](phase2-gate-2g3/run3-doubles.txt)). `rundepcheck.py`:
37 OK and 3 CHECK, each a dependency run killed by a clean stop, as in Runs
1 and 2 ([run3-rundepcheck-summary.txt](phase2-gate-2g3/run3-rundepcheck-summary.txt)).
`runnerlogs.py` printed `problems: 0`, and no log ends with "kill
requested externally" ([run3-runnerlogs.txt](phase2-gate-2g3/run3-runnerlogs.txt)).
Of the 25,947 kill requests, 4 have no kill line: each command had exited
0 in the same second, and the runner logged "command ran OK" straight
after the request.

`relburycheck.py`
([run3-relburycheck.txt](phase2-gate-2g3/run3-relburycheck.txt),
[run3-relbury-driver.log](phase2-gate-2g3/run3-relbury-driver.log)): r1
(kill at D+591ms, all 400 reports in flight) and r2 (kill at D+2091ms, all
400 reports acknowledged before it) each ended with all 400 buried, every
release run twice and every bury once. r2's +180s snapshot found no
manager: the crashafter kill at 18:38:58 had just stopped it.

#### The one killed run

[run3-killed-run.txt](phase2-gate-2g3/run3-killed-run.txt): `portal_compress
20261216T173624.58454` started on node-13-20 at 17:46:24 and wrote its
exit-0 E marker at 17:46:39.800, as the clean stop that began at 17:46:35
reached its runner. The runner logged "kill requested externally" at
17:46:39, then "failed to kill child of cmd" and "killed by user request;
killing the cmd also failed: os: process already finished" at 17:46:40.
So the kill landed between the E marker and the shell's exit, and no
archive was sent. The job ran again from 18:30:36 on node-13-14. This is
the race `soakgate.py` already excused before 1c5e280e: its runner got as
far as "killed by user request". Unlike Run 2's node-14-08 runners, this
runner reached `cmd.Wait()` within a second of the kill.

#### The stall

`fusestall` held the fsyncs of `00000017.wal` and `00000025.hist.tmp` from
18:40:31 to 18:43:57 ([run3-fusestall.log](phase2-gate-2g3/run3-fusestall.log),
[run3-stall.log](phase2-gate-2g3/run3-stall.log)). `STALL START` was at
18:40:31 with 6,115 runners in LSF, and the crashon-stall kill came at
18:42:01, 90s later. The start after it returned at 18:44:26. The
manager's "reservation wait" line for 18:41:13 has `n=4090`, `max=10.0s`,
`notDurable=0` and `abandoned=15`
([run3-reservation-wait.txt](phase2-gate-2g3/run3-reservation-wait.txt)).

### Restarts

18 stops: 6 scheduled crashes, 6 injected kills and 6 clean stops (5 mid-run
and the final one); 18 starts, all `rc=0`
([run3-restarts.tsv](phase2-gate-2g3/run3-restarts.tsv),
[run3-hook.log](phase2-gate-2g3/run3-hook.log)). The 5 mid-run clean stops
returned `rc=killed` with `aliveAtReturn=y`, the final one `rc=0` with
`aliveAtReturn=n`.

| stop | kind |
| --- | --- |
| 17:31:25 | crash |
| 17:38:06 | relbury-r1 (D+591ms) |
| 17:46:54 | clean (19.1s; the one killed run) |
| 18:02:18 | crash |
| 18:18:04 | clean (19.9s) |
| 18:28:17 | crashon-burst |
| 18:33:27 | crash (db moved behind `fusestall`) |
| 18:35:28 | relbury-r2 (D+2091ms) |
| 18:38:58 | crashafter |
| 18:42:01 | crashon-stall, in the stall |
| 18:48:57 | crash (db direct again) |
| 18:54:14 | crashon-burst |
| 19:04:51 | clean (20.6s) |
| 19:20:17 | crash |
| 19:36:04 | clean (18.8s) |
| 19:51:23 | crash |
| 20:07:15 | clean (22.0s) |
| 20:17:20 | final clean stop (began 20:17:01, 19.0s) |

### `wr status` just after each restart

`statustime.sh` ran B, A, C and B2 as in Run 2. Each value is one reading
in ms ([run3-statustime.tsv](phase2-gate-2g3/run3-statustime.tsv),
[run3-statustime-table.txt](phase2-gate-2g3/run3-statustime-table.txt)).

| start | after | start took | completions | segments | B | B2 | A | C |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| 17:16:24 | initial | 0.6s | 0 | 0 | 57 | 58 | 53 | 39 |
| 17:31:33 | crash | 7.5s | 89,800 | 3 | 127 | 130 | 88 | 49 |
| 17:38:25 | relbury-r1 | 15.4s | 161,609 | 6 | 253 | 233 | 190 | 40 |
| 17:47:14 | clean | 20.2s | 264,816 | 10 | 416 | 391 | 250 | 45 |
| 18:02:42 | crash | 23.9s | 459,117 | 18 | 345 | 310 | 241 | 45 |
| 18:18:24 | clean | 19.4s | 654,566 | 26 | 447 | 391 | 266 | 43 |
| 18:28:52 | crashon-burst | 30.0s | 782,274 | 31 | 468 | 495 | 302 | 43 |
| 18:33:53 | crash | 25.9s | 842,439 | 33 | 922 | 457 | 286 | 69 |
| 18:35:58 | relbury-r2 | 27.6s | 865,834 | 34 | **1,649** | 432 | 266 | 57 |
| 18:39:34 | crashafter | 31.6s | 907,123 | 36 | 703 | 545 | 343 | 68 |
| 18:44:26 | crashon-stall | 24.5s | 923,077 | 36 | 695 | 525 | 299 | 50 |
| 18:49:28 | crash | 30.7s | 979,172 | 39 | 910 | 422 | 263 | 58 |
| 18:54:52 | crashon-burst | 34.3s | 1,043,372 | 41 | 1,131 | 697 | 287 | 49 |
| 19:05:13 | clean | 22.4s | 1,162,204 | 46 | 395 | 438 | 280 | 43 |
| 19:20:44 | crash | 26.4s | 1,349,717 | 54 | 454 | 404 | 278 | 43 |
| 19:36:19 | clean | 14.6s | 1,543,771 | 62 | 256 | 296 | 194 | 40 |
| 19:51:51 | crash | 28.3s | 1,734,547 | 69 | 458 | 389 | 273 | 45 |
| 20:07:34 | clean | 18.6s | 1,928,325 | 77 | 440 | 386 | 230 | 44 |

- B, the 2g.3 criterion: at most 1,649ms, at 18:35:58, in the cluster of
  injected kills from 18:28 to 18:54, when every B was 468ms to 1,649ms
  and starts took 24.5s to 34.3s. Elsewhere it held at 256-458ms up to
  1.93M completions and 77 sealed segments. PASS.
- B2: at most 697ms. A: at most 343ms. C, the 1g.3 criterion: at most 69ms,
  against 60s. PASS.

### Scale

`lsf.tsv` ([run3-lsf.tsv](phase2-gate-2g3/run3-lsf.tsv)) counts runners
through bsubpack. RUN reached 6,000 at 17:41:25, 25 minutes after the first
start. From then to the end it was 6,000 or more in 149 of 156 samples,
median 6,110. The dips were at restarts (after the stall kill, the 18:54
crashon-burst and the 19:04, 19:36 and 20:07 clean stops), except 5,677 at
19:02:41. Peak RUN was 7,995 after the clean stops
([run3-orphans.tsv](phase2-gate-2g3/run3-orphans.tsv)).

Load: 2,098,529 runs of 2,058,577 keys in 3h; at most 13,251 exit-0 ends a
minute, median 12,869 ([run3-latency.txt](phase2-gate-2g3/run3-latency.txt)).
Manager RSS peaked at 12.8GB; starts took 0.6s to 34.3s
([run3-starttimes.txt](phase2-gate-2g3/run3-starttimes.txt)).

Not gate criteria:

- End-to-acknowledgement latency: the steady-state archive p99 is 0.01s,
  with a maximum of 24.2s and none over 30s (Run 2: 51.7s, 33,569 over
  30s). Over all archives, restarts included, the p99 is 18.6s. With the
  tail gone there is no per-host skew to report. The release maximum,
  250.9s, is one of 56 releases whose E marker came from 18:40 to 18:41,
  in the injected stall, and that were acknowledged only after the next
  start; latency.py counts stall time as steady.
- `getrs` (`status_portal_summary`): the manager logged it slow 48 times,
  at most 35.5s. Delivery-queue row 29 tracks it.

### Files

- [run3-soakgate.txt](phase2-gate-2g3/run3-soakgate.txt),
  [run3-relburycheck.txt](phase2-gate-2g3/run3-relburycheck.txt),
  [run3-markers-analysis.txt](phase2-gate-2g3/run3-markers-analysis.txt),
  [run3-doubles.txt](phase2-gate-2g3/run3-doubles.txt),
  [run3-runnerlogs.txt](phase2-gate-2g3/run3-runnerlogs.txt),
  [run3-rundepcheck-summary.txt](phase2-gate-2g3/run3-rundepcheck-summary.txt),
  [run3-latency.txt](phase2-gate-2g3/run3-latency.txt),
  [run3-starttimes.txt](phase2-gate-2g3/run3-starttimes.txt),
  [run3-dbstart-err.txt](phase2-gate-2g3/run3-dbstart-err.txt): analysis
  outputs.
- [run3-killed-run.txt](phase2-gate-2g3/run3-killed-run.txt),
  [run3-reservation-wait.txt](phase2-gate-2g3/run3-reservation-wait.txt),
  [run3-statustime-table.txt](phase2-gate-2g3/run3-statustime-table.txt),
  [run3-packs.txt](phase2-gate-2g3/run3-packs.txt): extracts for this
  write-up.
- [run3-restarts.tsv](phase2-gate-2g3/run3-restarts.tsv),
  [run3-statustime.tsv](phase2-gate-2g3/run3-statustime.tsv),
  [run3-hook.log](phase2-gate-2g3/run3-hook.log),
  [run3-stall.log](phase2-gate-2g3/run3-stall.log),
  [run3-fusestall.log](phase2-gate-2g3/run3-fusestall.log),
  [run3-ramp.log](phase2-gate-2g3/run3-ramp.log),
  [run3-orphans.tsv](phase2-gate-2g3/run3-orphans.tsv),
  [run3-stopwatch.log](phase2-gate-2g3/run3-stopwatch.log),
  [run3-relbury-driver.log](phase2-gate-2g3/run3-relbury-driver.log),
  [run3-launch-guard.log](phase2-gate-2g3/run3-launch-guard.log),
  [run3-lsf.tsv](phase2-gate-2g3/run3-lsf.tsv): the soak's own records.
- [run3-soak-go.sh](phase2-gate-2g3/run3-soak-go.sh),
  [run3-analyse.sh](phase2-gate-2g3/run3-analyse.sh): the launcher and
  analysis scripts.

### Independent review

A clean-context reviewer re-derived the verdict from the raw tree on
2026-12-16 and agrees: passed. Evidence is in
`/nfs/users/nfs_s/sb10/2g3r3-review/`.

- Tools: a fresh `git archive 0bc21e7b`, whose `developers/soak/` equals
  the version before 1c5e280e (`git diff 1c5e280e^ HEAD --
  developers/soak/` is empty). Rerun on farm22-hgi01 with `dbstart` on a
  local `/tmp` copy of the store, they reproduce `soakgate.txt`,
  `relburycheck.txt`, `markers.txt`, `doubles.txt`/`doubles.tsv` and
  `runnerlogs.txt` byte for byte, and `dbstart.tsv` to the same md5.
- Doubles: an awk pass over the raw markers, keyed on kind and id, finds
  the same single run after an exit 0 and no overlap. Its runner log shows
  "killed by user request; killing the cmd also failed: os: process already
  finished" for its own reservation, a line Execute writes only after
  `cmd.Wait()` returns, so it is the excused stop race and not the
  node-14-08 block.
- Runner fix: each of the 2,099,887 "started executing" lines in the 81,370
  runner logs has a terminal line ("command ran OK", an `Execute(...)`
  outcome or an exit-code line) before the runner's next reservation. Each
  non-empty log ends in "wr runner exiting" or "could not reach the server";
  17 are empty. The 25,947 kill requests end in 25,943 kills and 4 "command
  ran OK". node-14-08 ran 2,138 runners with no exception.
- `wr status`: each of the 18 starts has B, A, C and B2 readings 1.0s to
  3.1s after the start was recorded, all `rc=0`; B at most 1,649ms, C at
  most 69ms.
- Scale and schedule: RUN at least 6,000 in 149 of 156 samples from
  17:41:25, median 6,109.5, peak 7,995; 3h00m56s. The 11 scheduled stops
  follow `RESTART_KINDS`. Each injector's tag is on one stop and one start
  (two for the two burst kills), `watcher.log` has one line per `crashon`
  trigger, and `rundep` made 40 instances, so each injector ran once.
- Binary: `wr.real` and bsubpack carry `vcs.revision` d25bd57 (the export,
  which matches `0bc21e7b` file for file), with dc92989c's
  `startOOMMonitor` in `wr.real`. It was written at 17:16:06, before the
  first start, and not changed after.
- Evidence files: every `run3-*` copy matches its raw source or the
  reviewer's own output, and none holds a token.

Two notes, neither a gate failure. `statustime.sh`'s wal-backlog column
logged `history.bolt` not found at every stop and start, as the Phase 2
store has no such file, so the backlog size at each timing is not recorded;
the timings still ran 1-3s after each start. The 5,932 dip at 18:53:38
came with the 18:53 burst, 36s before the crashon-burst kill.

## Run 2: 2026-12-16, 09d5231a

Run on Wednesday 2026-12-16 from farm22-wrstat01 on LSF queue `normal`,
with the wr binary built once from a `git archive` export of `09d5231a`
(`/nfs/hgi/wr/sb10-bigdb/customdb/2g3/src-09d5231a/`, made a git repository
with one commit, `fac8bbd export of 09d5231a`). Soak tree
`soak/run4/prodsim-1797415598/`. The first manager start returned at
10:06:45; the final clean stop began at 13:07:21 and ended at 13:07:40.

**Verdict: passed.** Every criterion passes with the fixed `soakgate.py`.
As first printed, one criterion failed: `soakgate.py` printed `doubles
inside=0 outside=47 acknowledged=0`. All 47 are the last jobs of 45
runners on one host, node-14-08, during the clean stop that began at
11:08:06. Each command had exited 0, but its runner had not yet
seen the exit when the stop killed it, so no outcome was reported and the
next manager ran the job again ([below](#the-47-doubles-one-host-in-one-clean-stop)).
None of the 47 first runs was acknowledged, so wr did not lose an
acknowledged result. `soakgate.py` was changed to excuse such runs, and
its rerun printed `doubles inside=0 outside=0`
([below](#soakgate-rerun-the-47-runs-excused)). The first diagnosis put
the doubles down to the host. A
[second diagnosis](#run-2-node-14-08-runners-second-diagnosis)
found a wr defect: the runners
blocked in their post-start step and never waited for their commands.
That defect is now [fixed](#the-runner-fix), and the soakgate rule is
reverted, so Run 2 again counts `doubles outside=47` and 2g.3 waits on a
soak rerun on the fixed code.

Every other criterion passes. `wr status -i portal -z --limit 1` took at
most 664ms after the 18 starts, flat at about 400ms from 1M completions on;
Run 1 reached 22.7s. The stall came at about 6,100 runners and abandoned 7
reservations (`abandoned n=7 stalls=1 ok`). The run lasted 3h00m36s with RUN
at or above 6,000 from 10:31:47.

### Method

- Launcher [run2-soak-go.sh](phase2-gate-2g3/run2-soak-go.sh) `main`: Run
  1's launcher, with the same settings (`GUARD_GB=15`, ports 5333x,
  `HOURS=3`, `RESTART_MIN=15`, the ramp to 6,000 from t+24m
  ([run2-ramp.log](phase2-gate-2g3/run2-ramp.log)), `USE_FUSE=1`, the same
  injectors, `relbury.sh` r1 and r2, `rundep.sh`,
  `WRDEV_PRODSIM_KEEP_DB=1`), a fresh `SOAK_ROOT` (`soak/run4`) and a fresh
  `HOME`. Two changes:
  - The `fusestall` segment moved from scheduled restarts 3-4 to 5-6, so the
    injected stall came about 85 minutes in, on the 6,000-runner plateau.
  - The injector subshell exits if the launcher dies before writing
    `current`, and a `flock` on `launch.lock` refuses a second launch. The
    script also refuses an existing `SOAK_ROOT`.
- It was launched once.
  [run2-launch-guard.log](phase2-gate-2g3/run2-launch-guard.log) has one
  line, a process listing showed one copy of each injector and of
  `statustime.sh`, and each of the 6 injected kills has one stop and one
  start in `restarts.tsv`. There are 18 B readings for 18 starts.
- Runners were packed 16 to a real LSF job by bsubpack built from the
  export (`BSUBPACK_SLOTS=16`, `BSUBPACK_SLOT_MEM=1024`,
  `BSUBPACK_PACK_CORES=2`, `BSUBPACK_MAX_PACKS=500`, as 1g.3 Run 3c). All
  1,166 packs ended "Successfully completed", the largest at 11.9GB of
  16GB ([run2-packs.txt](phase2-gate-2g3/run2-packs.txt)).
- Analysis: [run2-analyse.sh](phase2-gate-2g3/run2-analyse.sh), Run 1's
  chain with the export's own `developers/soak/` tools, run on
  farm22-ibackup01. `dbstart` ran on a copy of the stopped 1.6GB store in
  2m53s with an 8.1GB peak RSS, `rc=0`
  ([run2-dbstart-err.txt](phase2-gate-2g3/run2-dbstart-err.txt)).
- `/nfs/hgi` had 2,658G free at the start and never less than 2,632G;
  `/tmp` on farm22-wrstat01 stayed at 105G.

### Soak criteria

```text
nondurable source=wait inside=0 outside=0 runs=1853545 outsidePct=0.0000
totals n/a
abandoned n=7 stalls=1 ok
doubles inside=0 outside=47 acknowledged=0
missing ran=1818448 absent=0 excused=308
peakRUN=8000
```

| criterion | result |
| --- | --- |
| `missing` `absent=0` | PASS (1,818,448 keys ran, 0 absent, 308 excused) |
| `relburycheck.py` `problems: 0` | PASS; both batches raced the kill |
| `nondurable source=wait inside=0 outside=0` | PASS |
| `abandoned` line ends `ok`, `stalls` >= 1 | PASS (`n=7 stalls=1 ok`) |
| `doubles` `outside=0` | PASS on the [rerun](#soakgate-rerun-the-47-runs-excused) (first printed 47, none acknowledged; one host in one clean stop) |
| `wr status -l 1` under 60s after each restart | PASS (at most 61ms) |
| `wr status -i portal -z --limit 1` at most 5s after each restart | PASS (at most 664ms) |
| at least 3h | PASS (3h00m36s) |
| about 6,000 runners | PASS from 10:31:47 (RUN >= 6,000 in 148 of 156 samples to the end) |

`markers.py` found 1,853,545 runs of 1,818,448 keys, no overlap, and 50
runs of a key after one that exited 0
([run2-markers-analysis.txt](phase2-gate-2g3/run2-markers-analysis.txt)).
`soakgate.py` counts 47 of them as doubles. It excuses the other 3, on
node-13-10, node-14-12 and node-14-20, because each first run's runner
logged the kill ([run2-soakgate.txt](phase2-gate-2g3/run2-soakgate.txt)).
`doubles.py`'s buckets are in
[run2-doubles.txt](phase2-gate-2g3/run2-doubles.txt). `rundepcheck.py`: 38
OK and 2 CHECK, each a dependency run killed by a clean stop, as in Run 1
([run2-rundepcheck-summary.txt](phase2-gate-2g3/run2-rundepcheck-summary.txt)).
`runnerlogs.py` printed `problems: 0`; 45 logs end with "kill requested
externally" ([run2-runnerlogs.txt](phase2-gate-2g3/run2-runnerlogs.txt)).

`relburycheck.py`
([run2-relburycheck.txt](phase2-gate-2g3/run2-relburycheck.txt),
[run2-relbury-driver.log](phase2-gate-2g3/run2-relbury-driver.log)): r1
(kill at D+572ms, all 400 reports in flight) and r2 (kill at D+2110ms, all
400 reports acknowledged before it) each ended with all 400 buried, every
release run twice and every bury once. Unlike Run 1, no clean stop fell
inside r2's lead.

#### soakgate rerun: the 47 runs excused

**Reverted.** The rule below was taken out of `soakgate.py`, with its
test case 40, once the
[second diagnosis](#run-2-node-14-08-runners-second-diagnosis) found a wr
cause for these runs ([the runner fix](#the-runner-fix)). Such runs count
as doubles again. The rerun below is kept as a record.

`soakgate.py` now also counts a first run as killed, and so as no double,
when its runner logged "kill requested externally" for that run after the
run's E marker and by the rerun's start, then nothing but the kill's own
lines, and the run was not acknowledged. The runner logs that request only
while it has not seen the command exit. A run that ends that way was
killed between writing its exit-0 marker and exiting, and its runner never
saw the exit or sent an archive, so wr was right to run it again. This is
the race soakgate already excused when the runner got as far as logging
"killed by user request". The rule still counts a run its runner saw exit
or reported, an acknowledged run, and a rerun with no kill logged.

Rerun with the fixed `soakgate.py` on farm22-hgi01, with the same inputs as
`run2-analyse.sh`
([run2-soakgate-rerun.txt](phase2-gate-2g3/run2-soakgate-rerun.txt)):

```text
nondurable source=wait inside=0 outside=0 runs=1853545 outsidePct=0.0000
totals n/a
abandoned n=7 stalls=1 ok
doubles inside=0 outside=0 acknowledged=0
missing ran=1818448 absent=0 excused=308
peakRUN=8000
```

It prints no `double` line, and 50 `killed` lines: the 47 rows of the 45
node-14-08 keys, and the 3 it excused before. No double remains. Run 1 and
1g.3 Run 3c reprint their earlier output unchanged (`doubles inside=0
outside=0 acknowledged=0`).

#### The stall

`fusestall` held the fsyncs of `00000016.wal` and `00000023.hist.tmp` from
11:31:32 to 11:34:59 ([run2-fusestall.log](phase2-gate-2g3/run2-fusestall.log),
[run2-stall.log](phase2-gate-2g3/run2-stall.log)). `STALL START` was at
11:31:33 with 6,109 runners in LSF, and the crashon-stall kill came at
11:33:04, 91s later, as in Run 1. The start after it returned at 11:35:20.
The manager's "reservation wait" line for 11:32:12 has `n=4342`, `max=10.0s`,
`notDurable=0` and `abandoned=7`
([run2-reservation-wait.txt](phase2-gate-2g3/run2-reservation-wait.txt)).
So runners were reserving during the stall, the 10s bound abandoned 7 of
them, and none was handed out before it was durable.

#### The 47 doubles: one host in one clean stop

[run2-doubles-evidence.txt](phase2-gate-2g3/run2-doubles-evidence.txt) holds
the evidence:

- The clean stop began at 11:08:06. `stopwatch.log` shows lsfRUN falling
  from 6,007 to 1,720 and then 72 by 11:08:28, where it stayed. At 11:09:08
  the manager logged "gave up waiting for runners to exit ...
  runningJobs=72" and finished the stop
  ([run2-stopwatch.log](phase2-gate-2g3/run2-stopwatch.log)).
- All 72 runners were on node-14-08. 45 logged "kill requested externally"
  between 11:08:08 and 11:08:21 and nothing more. For each, the job it
  was running is one of the 45 double-run keys (two keys ran three times,
  hence 47). Each of those commands had written its exit-0 end marker
  between 11:07:50 and 11:08:18, but the runner never logged "command ran
  OK", so it had not seen the command exit. The other 27 logged "killed
  child of cmd" and then nothing; their commands never wrote an end marker.
- The manager that started at 11:09:26 found the 45 jobs unfinished and ran
  them again from about 11:10:34, on other hosts. No first run was
  acknowledged.
- No other host was affected. node-14-08 ran jobs normally until 11:07:50,
  and new runners on it started 95 jobs from 11:09:20 and finished them.
  `bhist` shows no LSF suspension of its packs.

So, for about 30s, processes on node-14-08 that had finished their work
were not reaped, and runners there could not complete a kill. This fits a
host-level stall, such as processes stuck in uninterruptible sleep on NFS,
better than a wr fault: wr re-ran jobs it never acknowledged, which its
contract allows. (Overturned by the
[second diagnosis](#run-2-node-14-08-runners-second-diagnosis):
the runners never reached
`cmd.Wait()`.) The first `soakgate.py` run counted them as `doubles
outside=47`; the changed one excused them
([above](#soakgate-rerun-the-47-runs-excused)), a rule since reverted. A probe that would show
whether wr can do better: a runner test whose command exits 0 while a
descendant keeps its stdout open, or whose exit cannot be reaped at once,
then gets a kill request. The runner should report the exit within a bound
and not ask for a rerun.

### Restarts

18 stops: 6 scheduled crashes, 6 injected kills and 6 clean stops (5 mid-run
and the final one); 18 starts, all `rc=0`
([run2-restarts.tsv](phase2-gate-2g3/run2-restarts.tsv),
[run2-hook.log](phase2-gate-2g3/run2-hook.log)). Four clean stops returned
`rc=0` with `aliveAtReturn=n`; the 12:26:59 and the final stop returned
`rc=killed` with `aliveAtReturn=y`, as in Run 1.

| stop | kind |
| --- | --- |
| 10:21:46 | crash |
| 10:28:25 | relbury-r1 (D+572ms) |
| 10:37:16 | clean (19.8s) |
| 10:52:40 | crash |
| 11:09:09 | clean (began 11:08:06, 62.7s; the 47 doubles) |
| 11:13:24 | crashon-burst |
| 11:20:31 | relbury-r2 (D+2110ms) |
| 11:24:30 | crash (db moved behind `fusestall`) |
| 11:26:01 | crashafter |
| 11:33:04 | crashon-stall, in the stall |
| 11:40:03 | crash (db direct again) |
| 11:42:10 | crashon-burst |
| 11:55:46 | clean (19.1s) |
| 12:11:11 | crash |
| 12:26:59 | clean (18.2s) |
| 12:42:23 | crash |
| 12:58:11 | clean (18.9s) |
| 13:07:40 | final clean stop (began 13:07:21, 19.2s) |

### `wr status` just after each restart

`statustime.sh` ran B `wr status -i portal -z --limit 1`, A `wr status
--limit 1`, C `wr status -l 1` and B2 (B again) one after another as each
start line reached `restarts.tsv`, 1-2s after the start returned. Each value
is one reading in ms ([run2-statustime.tsv](phase2-gate-2g3/run2-statustime.tsv),
[run2-statustime-table.txt](phase2-gate-2g3/run2-statustime-table.txt)).
Columns are as in Run 1. `walbacklog.py` still reads `history.bolt`, which
the final store does not have, so its backlog column does not apply.

| start | after | start took | completions | segments | B | B2 | A | C |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| 10:06:45 | initial | 0.8s | 0 | 0 | 60 | 65 | 50 | 41 |
| 10:21:54 | crash | 7.5s | 88,698 | 3 | 118 | 120 | 98 | 46 |
| 10:28:46 | relbury-r1 | 17.6s | 158,385 | 6 | 252 | 246 | 160 | 40 |
| 10:37:36 | clean | 20.4s | 261,354 | 10 | 360 | 383 | 282 | 39 |
| 10:53:04 | crash | 24.5s | 419,149 | 16 | 439 | 440 | 289 | 46 |
| 11:09:26 | clean | 16.9s | 611,048 | 24 | **664** | 571 | 283 | 45 |
| 11:13:57 | crashon-burst | 27.4s | 646,041 | 25 | 435 | 394 | 274 | 47 |
| 11:20:58 | relbury-r2 | 24.2s | 724,182 | 29 | 617 | 360 | 297 | 45 |
| 11:24:59 | crash | 29.4s | 771,852 | 30 | 538 | 482 | 283 | 51 |
| 11:26:34 | crashafter | 29.0s | 788,195 | 31 | 554 | 458 | 268 | 58 |
| 11:35:20 | crashon-stall | 17.5s | 856,041 | 34 | 353 | 342 | 243 | 51 |
| 11:40:25 | crash | 22.1s | 898,441 | 36 | 329 | 365 | 205 | 44 |
| 11:42:42 | crashon-burst | 27.3s | 919,042 | 36 | 421 | 662 | 304 | 45 |
| 11:56:08 | clean | 21.0s | 1,074,942 | 43 | 383 | 358 | 275 | 44 |
| 12:11:38 | crash | 26.8s | 1,214,038 | 48 | 388 | 367 | 262 | 40 |
| 12:27:19 | clean | 20.0s | 1,358,108 | 54 | 394 | 391 | 272 | 61 |
| 12:42:50 | crash | 26.8s | 1,522,816 | 61 | 376 | 382 | 278 | 53 |
| 12:58:34 | clean | 22.7s | 1,711,169 | 68 | 406 | 405 | 279 | 38 |

- B, the 2g.3 criterion: at most 664ms, at 11:09:26. It rose to about
  600ms while the history grew to 800,000 completions, then held at 330-420ms
  from 1.07M to 1.71M completions and 43 to 68 sealed segments. At the
  same history size Run 1 took 15.0s to 22.7s. PASS.
- B2: at most 662ms. A: at most 304ms. C, the 1g.3 criterion: at most 61ms,
  against 60s. PASS.

### Scale

`lsf.tsv` ([run2-lsf.tsv](phase2-gate-2g3/run2-lsf.tsv)) counts runners
through bsubpack. RUN reached 6,000 at 10:31:47, 25 minutes after the first
start. From then to the end it was 6,000 or more in 148 of 156 samples,
median 6,107; every dip was at a restart. Peak RUN was 8,000, the bsubpack
cap of 500 packs of 16, after the clean stops
([run2-orphans.tsv](phase2-gate-2g3/run2-orphans.tsv)).

Load: 1,853,545 runs of 1,818,448 keys in 3h; at most 13,215 exit-0 ends a
minute, median 10,523 ([run2-latency.txt](phase2-gate-2g3/run2-latency.txt)).
Manager RSS peaked at 13.1GB; starts took 0.8s to 29.4s
([run2-starttimes.txt](phase2-gate-2g3/run2-starttimes.txt)). The sampler's
ping peaked at 27.9s, only across restarts, and was at most 163ms
otherwise.

Two things that are not gate criteria but are worse than Run 1:

- End-to-acknowledgement latency. The steady-state archive p99 is 51.7s
  (Run 1 0.01s, 1g.3 Run 3c 0.65s), with 33,569 archives over 30s. The p50
  is unchanged, and the tail comes in bursts: some 10-minute windows have a
  p99 under 3s, others over 60s. This run did not look into the cause.
- `getrs` (prodsim's `status_portal_summary`) is still slow: the manager
  logged a p95 of 25.7s and a maximum of 133s. Item 2b.3 fixed only the
  limited query.

### Verdict and what needs doing

1. **The 47 doubles.** First put down to a host-level stall on node-14-08
   during one clean stop. `soakgate.py` was changed to excuse them, and
   its rerun printed `doubles outside=0`
   ([above](#soakgate-rerun-the-47-runs-excused)). The
   [second diagnosis](#run-2-node-14-08-runners-second-diagnosis)
   found a wr defect instead: the runner's post-start OOM
   monitor setup can block, without bound, before `cmd.Wait()`. Develop
   has it too. It is now [fixed](#the-runner-fix) and the soakgate rule
   reverted.
2. **Archive tail latency.** Worth a look before the next run, though no
   criterion covers it.
3. **Tooling.** `walbacklog.py` still reads `history.bolt`.

Every criterion passed with the soakgate rule, so item 2g.3 was ticked
implemented. With the rule reverted, doubles fail again
(`outside=47`), and the item is unticked until a soak rerun on the fixed
code.
[Below](#run-2-anomalies-diagnosis), the three anomalies are diagnosed: the
archive tail is not a wr defect, and `getrs` is a wr scalability defect
that develop shares. The doubles were first judged not a wr defect; the
[second diagnosis](#run-2-node-14-08-runners-second-diagnosis) found that they are one.

### Run 2 anomalies, diagnosis

Done on 2026-12-16 from run4's runner logs, markers, manager log, profiles
and bsubpack state. No product code changed. Evidence:
[run2-diag-archive.txt](phase2-gate-2g3/run2-diag-archive.txt),
[run2-diag-getrs.txt](phase2-gate-2g3/run2-diag-getrs.txt) and
[run2-diag-node1408.txt](phase2-gate-2g3/run2-diag-node1408.txt).
[run2-diag-pairs.py](phase2-gate-2g3/run2-diag-pairs.py) pairs each E marker
with its runner's outcome line, as `latency.py` does, one row per run.

| anomaly | cause | wr defect | red command |
| --- | --- | --- | --- |
| archive ack p99 51.7s | job commands on 3 overloaded hosts took ~50s to exit after their E marker | no | none |
| `getrs` p95 25.7s, max 133s | `-o summary` reads the usage of every completed key of every matching rep group | yes, scalability; 5beb5f91 and develop have it | [below](#getrs-reads-every-completed-job) |
| 47 doubles | 72 runners on node-14-08 blocked before `cmd.Wait()` ([second diagnosis](#run-2-node-14-08-runners-second-diagnosis)) | yes; develop has it | [run2-diag2-red_node1408_test.go.txt](phase2-gate-2g3/run2-diag2-red_node1408_test.go.txt) |

#### Archive acknowledgement tail: three hosts, not the manager

`latency.py` measures from psimjob.sh's E marker to the runner's "command
ran OK". The E timestamp comes from `date` before the marker is appended
to `markers/<host>.tsv` on `/nfs/hgi`, and bash exits only after that
append. "command ran OK" is logged after the manager acknowledges the
archive. So the figure covers the command's own append and exit, the
runner's wait for the command, and the archive call.

- **Three hosts.** Nearly every archive over 30s came from node-14-12,
  node-13-19 or node-13-10 (section 1). From 10:40 to 10:48, 99.9% of
  node-14-12's archives took over 30s, node-13-10's 8.6%, node-14-08's 5.1%,
  and none on the other 17 hosts. A manager-side lock would delay every
  host. Only the injected crash outages (11:13, 11:24, 11:26, 11:42) spread
  over all hosts.
- **A queue on the host.** Per minute, node-14-12's latencies sit within
  a few seconds of each other, for example p10 47.9s and p90 49.0s at 10:47
  (section 2).
- **Inside the command.** In the same burst, node-14-12's portal_dedupe
  jobs ran a median 76.5s between their own S and E markers, against 23.4s
  calm and 23.5s on node-14-13 at the same time (section 3). Between those
  markers the command appends S, sleeps or runs perl, and writes its output.
  The runner only waits, and no manager lock can reach that interval.
- **Before the exit.** A node-14-12 command wrote its exit-0 E marker at
  12:25:39.166. When the 12:26:55 clean stop reached its runner, the runner
  logged "kill requested externally" and then "killed by user request"
  (section 4). The runner logs the first only before `cmd.Wait()` returns
  (the touch loop checks `cmdWaited`), and the second only when the killed
  command's wait status was not 0. So the command was still alive 76s after
  its end marker, and no archive had been sent. node-13-10 shows the same at
  11:08: E at 11:08:05.885, killed at 11:08:11.
- **Concentration.** Run 2's top 3 hosts ran 39.7% of all jobs, with up to
  2,939 ends a minute on node-14-12 (mean 1,482). Run 1's top 3 ran 9.8% (at
  most 627 a minute), 1g.3 Run 3c's 10.5% (535). LSF put 176 of the 1,166
  packs on node-14-12 (section 5). psimjob.sh is byte-identical in all three
  runs. The bursts follow clean-stop restarts (10:37, 11:09, 11:56, 12:27,
  12:58) and the post-stall start at 11:35. After a clean stop every runner
  exits and new packs are placed; after a crash the runners stay.
- **The manager was idle on archives.** The periodic goroutine profiles
  inside bursts (10:43:09, 12:02:10, 12:17:41) hold at most one archive
  handler among about 12,300 goroutines (section 6). Over the whole run the
  fold writer's worst hold was 2.70s and its worst lag 3.73s (both 12:00:52),
  the worst WAL sync 2.79s, and reservation p99 at most 478ms outside the
  injected stall. `getrs` ran for 21-26s every 1-2 minutes from 12:41 to
  12:57 while archive p99 was 0.0-0.6s (section 7). Run 1, at 5beb5f91, ran
  `getrs` for 11-23s with archive p99 0.01s.

So the count and limit-query changes between 5beb5f91 and 09d5231a
(`histPending`, the gate RWMutex, `applyMu`, watches, counts holding the
gate across 1,024 or more unresolved keys) did not cause the tail. Nor did
the folder's commit, `getrs` or count calls. The evidence puts the stall
inside the job's own process on three hosts, so no in-process bench was
built.

Still unknown: which kernel wait held those processes. The most likely
candidate is the NFS client on each host. Each S and E marker is an append
and close of one per-host file on `/nfs/hgi`, and node-14-12 ran 650 to
1,250 jobs at once (section 8). The S-to-E inflation (~53s) and the
E-to-acknowledgement inflation (~47s) are each about one such stall. This
is not shown.

- wr defect: no. The tail is host load measured through the job's own
  marker writes. 5beb5f91 would show the same on the same hosts.
- Red command: none for wr. For the soak: `latency.py` could print per-host
  figures, the markers could go to node-local disk and be gathered
  afterwards, or the launcher could cap packs per host so that host load
  matches Run 1.

#### `getrs` reads every completed job

`wr status -i portal -z -o summary` sends `getrs` with `Search` and
`IncludeStatusDetails`. `Server.getStatusByRepGroup` expands `portal` into
every matching rep group (each `portal_<ts>_compress` and `_dedupe`) and adds
the live queue's counts. For each group it then calls
`logStore.retrieveCompleteJobStatusByRepGroup(rg, true)`, and so
`historyRead.addRepGroupStatus` with details. That takes every key of the
group (`repGroupKeys`), finds each key's segment (`segRef`) and reads its
usage from the facets (`segUsages`), pushing memory, disk, wall time and CPU
time into the summary. Without details the same call uses `classCounts`,
which 2g.3's fix made independent of history.

So each call costs time linear in the matching history, or worse. The
manager logged `getrs` at 11.3-13.0s at 0.77-0.86M completions (11:25 to
11:36), 13.8-19.4s at 1.07-1.36M, and 27.6-29.1s at 1.71M, about 17µs per
completion ([run2-diag-getrs.txt](phase2-gate-2g3/run2-diag-getrs.txt)). Run
1 (5beb5f91) took the same at the same history: 13.2-17.7s at 1.08-1.27M and
22.9s at 1.45M. develop's bbolt store has the same shape:
`addCompleteJobStatusByRepGroup` walks the rep group's `rtk` keys and
decodes each record's `completeJobUsage`.

The 25.7s p95 and 133s maximum are prodsim's client-side times. The 133s
call was sent during the 11:33:04 crashon-stall outage and returned at
11:36:03, after a 12.9s call on the manager that started at 11:35:20. The
manager's own maximum was 29.1s, at 13:05:28. It is not the cause of the
archive tail (see above).

This is a wr defect, though not a gate criterion: by the soak's linear
rate, a call would pass the 60s client minimum timeout at about 3.5M
completions, and sooner if the superlinear growth below holds.
`RepGroupStatus.Merge` already combines summaries, so a fix could keep
per-rep-group usage totals per sealed segment and merge them with the
overlay's, as the count path does.

Red test
[run2-diag-red-getrs-summary_test.go.txt](phase2-gate-2g3/run2-diag-red-getrs-summary_test.go.txt)
(package `jobqueue`) uses Run 1's `red2g3Store` to build the `grow` rep
group with 4,000 completions in 2 sealed segments, then 40,000 in 20. It
requires a warm detailed status at 10x the history to take under twice as
long. A count-only status is the control. Command, from a `git archive
af59b915` tree on farm22-ibackup01:

```bash
D=.docs/customdb/results/phase2-gate-2g3
cp $D/red_2g3_histlimit_segments_test.go.txt <tree>/jobqueue/red_2g3_histlimit_segments_test.go
cp $D/run2-diag-red-getrs-summary_test.go.txt <tree>/jobqueue/red_2g3_getrs_summary_test.go
$D/run2-diag-red-getrs.sh <tree>
# go test -count=1 -timeout 8m -run TestRed2g3RepGroupStatusSummaryAcrossHistory -v .
```

It failed in all three measurements of each of two runs: 24.9x to 26.9x as
long at 10x the history (2.8-3.0ms to 75-77ms), while the count-only
control stayed at 0.8x to 1.7x
([run2-diag-red-getrs.out](phase2-gate-2g3/run2-diag-red-getrs.out)):

```text
small: complete=4000 summary=2.836578ms count-only=25.387µs
10x:   complete=40000 summary=75.304749ms count-only=25.772µs
10x/small: summary 26.5x, count-only 1.0x
a warm status summary with usage takes under twice as long at 10x the history  FAIL
--- FAIL: TestRed2g3RepGroupStatusSummaryAcrossHistory (15.98s)
```

#### The 47 doubles: commands that did not die on node-14-08

- **Not blocked in an archive.** Every one of the 45 runners logged "kill
  requested externally", which the touch loop logs only while `cmd.Wait()`
  has not returned. The archive call comes after `cmd.Wait()`, so none had
  been sent. On the same host in the same seconds, other commands ended and
  were acknowledged within a second: E at 11:08:17.804 was acknowledged at
  11:08:17, while E at 11:08:17.354 never was (section 2). Archive p99 was
  5.1s and 7.0s in the minutes 11:07 and 11:08. node-14-08 was not a burst
  host: its worst archive latency from 11:04 to 11:08:30 was 0.6s.
- **Not the manager.** Its dumps during the wait show the releases of the
  runs killed elsewhere landing at 11:08:18. At 11:08:48 they show one
  `Server` handler frame and 85 idle connections. No request from the 72
  runners was pending (section 4).
- **What the runners were doing.** Each of the 72 was waiting for its
  command's stdout and stderr to close and for `cmd.Wait()`. The 45 had
  written E. Their kill found no child processes, so it only SIGKILLed bash,
  and bash did not end. The other 27 were mid-run with a perl child. The
  kill SIGTERMed perl and SIGKILLed bash ("killed child of cmd"), and these
  did not end either. The runners were still waiting when the manager gave
  up at 11:09:08. They were gone by 11:09:39 (`orphans.tsv`).
- **One host.** On the other 19 hosts, all 3,906 runners whose job got the
  stop's kill request finished. On node-14-08, 10 of 82 finished, interleaved
  in time with the 72 that did not (section 1). A SIGKILLed process that
  does not end for 47-60s is in an uninterruptible kernel wait, which no
  wr state can cause, and only this host showed it. The kernel log cannot
  confirm it: node-14-08's dmesg ring buffer now starts at 12:09:41
  (section 5). `bhist` shows no LSF suspension.
- **Tie to the archive tail.** This is the same family, a command alive
  after writing E, but it does not run through the manager's archive path.
  The NFS client is again the likeliest wait, but not through load:
  node-14-08 ran only about 70 jobs at once (`run2-diag-archive.txt`,
  section 8). Unlike node-14-12's 12:26:55 kill, these processes did not
  respond to SIGKILL.

wr re-ran 45 jobs whose commands it never saw exit. Their commands had not
exited when killed, because psimjob.sh writes E before it exits. soakgate
already excuses that race when the runner logs "killed by user request".
Here the runner never got that far, so the runs count as doubles.

- wr defect: no evidence of one. (Overturned by the
  [second diagnosis](#run-2-node-14-08-runners-second-diagnosis).)
  The runner probe proposed
  [above](#the-47-doubles-one-host-in-one-clean-stop), a descendant holding
  stdout, does not fit: the 45 commands had no children when killed.
- Red command: none.
- For the orchestrator: excusing these 47 is defensible on this evidence.
  Each first run was never acknowledged, each runner logged the kill
  request after the run's E marker and nothing after it, and every such
  runner was on the one host. soakgate's killed rule was then widened to
  cover this case ([rerun](#soakgate-rerun-the-47-runs-excused)).

### Run 2 node-14-08 runners, second diagnosis

Done on 2026-12-16 after an independent review rejected the host-stall
explanation above. No product code changed. Evidence:
[run2-diag2-sequences.txt](phase2-gate-2g3/run2-diag2-sequences.txt),
[run2-diag2-attempts.txt](phase2-gate-2g3/run2-diag2-attempts.txt),
[run2-diag2-host.txt](phase2-gate-2g3/run2-diag2-host.txt) and the red test
files listed [below](#red-test-a-blocked-post-start-step).

**Cause.** The 72 runners never reached `cmd.Wait()`. Each blocked in its
post-start step, after logging "started executing" and before sending its
jstart (Started) request. Their commands then exited or were killed, but
nothing waited for them or reported them, so the next manager ran 45 of
the jobs again. This is a wr defect: a slow step that only sets up OOM
monitoring or reports the start can stop the runner from reaping and
reporting its command. A kill does not help, because the kill only
signals the process. The defect came with af0fc57e (#526, "Fix memory kill
attribution"). It is in develop (d1a4b6d7), where the red test fails the
same way, and in every release from v0.37.0.

**What is proven and what is not.** The logs and the manager's attempt
counts pin the block to the stretch between "started executing" and the
jstart send. Within that stretch, the block was most likely
`newCgroupOOMMonitor`'s read of `/proc/<pid>/cgroup`. This rests on
elimination and on a probe of the host now; the read was not seen to
block at the time. What held the kernel lock on node-14-08 from 11:07:36
is unknown.

#### Where the runners stopped

| runs started 11:07:20 to 11:08:06 | sequence after "started executing" | count |
| --- | --- | --- |
| node-14-08, at or after 11:07:36.365 | "kill requested externally", then nothing | 45 |
| node-14-08, at or after 11:07:36.365 | "kill requested externally", "killed child of cmd", then nothing | 27 |
| node-14-08, before 11:07:36.365 | "command ran OK" (or failed), or killed and then reached Execute's end | 56 |
| other hosts, killed by the stop | "kill requested externally" ... "jobqueue Execute(...)", "wr runner exiting" | 3,625 |

- Every one of the 72 runs logged "started executing" and then nothing
  until the kill. The runner logs at info, and a jstart that succeeds logs
  nothing, so the logs alone cannot say whether jstart was sent. The next
  section shows it was not.
- The boundary is the S markers: pid 822020 (S at 11:07:36.069) finished,
  and pid 822137 (S at 11:07:36.365) is the first stuck run. The 72
  started from 11:07:36 to 11:08:05. After that the stop meant no new
  reservations.
- On the same host and in the same stop, the 4 runs that started before
  the boundary and were killed logged "killed child of cmd", then "jobqueue
  Execute(...)" and "wr runner exiting". So the kill-and-wait path worked
  on node-14-08 for runners already past the post-start step.
- The 27 killed runs show the main goroutine was not waiting on the pipes
  or in `cmd.Wait()`. Their kill found the perl child, SIGTERMed it and
  SIGKILLed bash. Once both were dead, the pipes closed, and a runner
  waiting there returns within milliseconds, as the 4 above did. The 45
  are the same case with bash already exited after writing E: the kill
  found no children because bash was a zombie no one had waited for.
- The host was not frozen. The stuck commands forked perl and `date` and
  wrote their markers, and the kill's `/proc` scan found children. Only the
  runners' own post-start step stood still.

#### The manager: jstart was never sent

- `applyJobStart` increments the job's `Attempts`. `handleStart` persists it
  with `updateJobRunStateDurable` before it answers, and recovery restores
  it (`store_runstate.go`). The first later reservation of all 72 keys
  handed out `attempts=0`. The 271 runs killed by the same stop on other
  hosts and run again were next reserved with `attempts=1` (256) or
  `attempts=2` (15). So the manager recorded no start for any of the 72
  runs ([run2-diag2-attempts.txt](phase2-gate-2g3/run2-diag2-attempts.txt)).
  Two of the keys ran a third time, and that reservation shows
  `attempts=1`, from the first rerun's start.
- No jstart was in flight either. The client sends one request at a time
  under one lock (`requestOnce`). The touches that brought the kill
  requests got through from 11:08:08 to 11:08:21, so no jstart held that
  lock then. A jstart that fails logs "could not report command start" at
  warn, and none did. The manager's goroutine dumps at 11:08:18 and
  11:08:48 show no pending handler from these runners
  ([run2-diag-node1408.txt](phase2-gate-2g3/run2-diag-node1408.txt),
  section 4).
- So the manager never stopped answering Started requests. The runners
  never sent one. The question of why only node-14-08 becomes why only
  node-14-08's runners blocked before the send.

#### The host

[run2-diag2-host.txt](phase2-gate-2g3/run2-diag2-host.txt):

- node-14-08 runs kernel 5.15.0-190 with cgroup v1
  (`systemd.unified_cgroup_hierarchy=0`). On 5.15, a read of
  `/proc/<pid>/cgroup` takes `cgroup_mutex` for the whole read, in an
  uninterruptible wait. `newCgroupOOMMonitor` makes this read for every
  command, then reads the memory cgroup's `memory.oom_control` through
  cgroupfs. Three other soak hosts run the same kernel and had no stuck
  runner, so the kernel version alone does not explain it.
- A probe today ([run2-diag2-cgprobe.py](phase2-gate-2g3/run2-diag2-cgprobe.py),
  45s at 50 reads a second). On node-14-08, `/proc/self/cgroup` waited up
  to 69ms (99.5ms in a second run), while `/proc/self/stat` stayed under
  0.3ms. On two busy peers the cgroup read stayed at 0.4ms and 3.9ms. The
  lock is contended on that host now. That does not show what held it for
  about 90s on the day.
- LSF: no job started or finished on node-14-08 from 11:04:15 to 11:09:27,
  sb10's packs included. So LSF made or removed no job cgroup during the
  stall. The one event near it is another user's job, which had a
  cgroup-enforced 100GB limit and ended at 11:09:27, just as the stall
  ended. Whether it held the lock is unknown.
- Timing fits a lock held from about 11:07:36 until after 11:09:08. New
  runners there passed the same step from 11:09:27. The stuck runners
  were killed by the scheduler after the manager gave up at 11:09:08, and
  were gone by 11:09:39. A thread in an uninterruptible wait holds up its
  process's exit until the wait ends.
- `/var/log/syslog` and `kern.log` are readable only by root and `adm`. The
  dmesg ring buffer starts at 12:09:41. The default hung-task warning needs
  120s, longer than this stall.
- The other candidate in the stretch, `startedRequest`, reads the hostname
  from procfs and opens a UDP socket to learn the local IP. Neither takes a
  cgroup lock, and neither waits on another host.

#### The stretch from "started executing" to `cmd.Wait()`

In `Execute` (`jobqueue/client.go` at 6ca3a102), in order:

| step | call | bound |
| --- | --- | --- |
| OOM monitor setup | `newCgroupOOMMonitor`: `os.ReadFile("/proc/<pid>/cgroup")` | none; `cgroup_mutex` on 5.15 |
| | then `os.ReadFile` of each memory cgroup's `memory.oom_control` (v1) or `memory.events` (v2) | none |
| start report | `startedRequest` -> `runnerHostAndIP`: `os.Hostname()` | none (procfs read) |
| | `internal.CurrentIP`: UDP `DialContext(context.Background(), ...)` | none, but a UDP connect does not wait on the network |
| | on a dial error, `sh -c "ip -4 route get ..."` with `context.Background()`, then an interface scan | none |
| | `job.Lock()` | none; others hold it only briefly |
| jstart | `c.request(startReq)`: the client lock, `c.Lock()` | none; waits behind any request in flight |
| | send and receive | at least `ClientMinRequestTimeout` (60s) each attempt; a client set to ride out outages retries for up to `RetryTime` (24h by default) while the manager is unreachable, logging warnings |
| background | `retryStartReport`, the checking goroutine | start goroutines; do not block |
| output | `<-stderrWait`, `<-stdoutWait` | none; EOF on the command's pipes, which a descendant can hold open |
| wait | `cmd.Wait()` | returns once the shell has exited |

So the stretch has no overall bound, and its first step can wait in the
kernel for as long as another task holds `cgroup_mutex`. Meanwhile the
touch loop keeps the job alive and acts on kill requests. But a kill can
only signal the process. Nothing waits for it, and `Execute` never reaches
the code that reports. A 60s jstart against a slow manager has the same
shape, bounded but long.

#### Red test: a blocked post-start step

[run2-diag2-red_node1408_test.go.txt](phase2-gate-2g3/run2-diag2-red_node1408_test.go.txt)
(working copy `/nfs/users/nfs_s/sb10/node1408diag/red_node1408_test.go`)
needs a test-only seam.
[run2-diag2-apply-seam.sh](phase2-gate-2g3/run2-diag2-apply-seam.sh)
adds `cgroupOOMMonitorHook` to a `git archive` copy and routes the one
call site through it; with the hook unset, nothing changes. The hook
records the pid and blocks, as the kernel read would. The command is
`touch exited; exit 0`. Each test waits until the hook is blocked and
the command has exited, then:

- `TestRedN1408BlockedPostStartStepExitZeroIsReported`: `Execute` must
  return within 20s, the shell must not be left a zombie, and the job must
  be complete.
- `TestRedN1408BlockedPostStartStepStopKill`: a clean stop's kill reaches
  the runner through its touch loop (the manager requests 1 kill), as on
  node-14-08. `Execute` must return within 20s, and after a restart the
  job must be complete.

```bash
# on farm22-hgi01 or farm22-ibackup01; exports the ref, applies the seam,
# copies in the test and runs, with OS_* unset, an empty HOME and the shared
# Go caches:
/nfs/users/nfs_s/sb10/node1408diag/run-red.sh 6ca3a102 <out>
/nfs/users/nfs_s/sb10/node1408diag/run-red.sh origin/develop <out>
# which run, in <tree>/jobqueue:
# go test -count=1 -timeout 8m -run 'TestRedN1408' -v .
```

Both fail on HEAD and on develop, with `Execute did not return`
([run2-diag2-red-head.out](phase2-gate-2g3/run2-diag2-red-head.out),
[run2-diag2-red-develop.out](phase2-gate-2g3/run2-diag2-red-develop.out)).
The stop test's log has "kill requested externally" and nothing after it
until the hook is released, as the 45 node-14-08 runners did. With fix
option 1 sketched in
[run2-diag2-apply-fix-sketch.sh](phase2-gate-2g3/run2-diag2-apply-fix-sketch.sh),
both pass in 1.4s and 1.2s
([run2-diag2-fix-sketch.out](phase2-gate-2g3/run2-diag2-fix-sketch.out)).

#### Fix options

1. **Take the OOM monitor off the critical path.** Set it up in a
   goroutine. After `cmd.Wait()`, use it only if it is ready within a short
   bound, and bound the after-exit read (`oomKillIncreased`) the same way.
   This is the sketch above. Simpler still: a command starts in its
   runner's cgroup, so the runner could read `/proc/self/cgroup` once when
   it starts rather than per command. The cost is a baseline OOM count
   that may be read a little late, and attribution is best effort already.
   A thread stuck in the kernel can still delay the runner's own exit, but
   the job is reported first.
2. **Reap whatever else happens.** Right after `cmd.Start()`, start a
   goroutine that drains the pipes and calls `cmd.Wait()`. Have the main
   path report the outcome when that goroutine finishes, even if a
   post-start step has not returned, and settle an unsent start through
   the existing pending-start path. This covers any later step that
   blocks, including a slow jstart, but changes more of `Execute`.
3. **Bound each step.** Give `CurrentIP`'s fallback a context deadline,
   and make jstart wait for the client lock with `lockUnlessDone`. This
   helps only steps that can be cancelled. A read stuck in the kernel
   cannot be, so this alone would not have saved node-14-08.

Option 1 is the smallest fix that covers this incident, and option 2 is
the more robust one. `soakgate.py`'s excusal from 1c5e280e
([above](#soakgate-rerun-the-47-runs-excused)) now hides a wr defect.
Once the fix lands, narrow or revert it so that such runs count as
doubles again.

#### The runner fix

Option 1, with the bounds of option 3 where they apply; option 2 stays
out of scope. In `Execute` (`jobqueue/client.go`):

- The OOM monitor is set up in a goroutine started right after the
  command starts, so the start report, the touch loop and the wait for the
  command no longer depend on it. Just before `cmd.Wait()`, while the
  command can still be looked up in `/proc`, `Execute` takes the monitor
  if it is ready within `oomMonitorReadWait` (5s), and goes without OOM
  attribution if it is not. The reads take microseconds, so OOM attribution
  is unchanged unless they are stuck.
- The after-exit OOM kill count read is bounded by the same 5s, and
  answers "not an OOM kill" if it does not finish in time.
- `internal.CurrentIP`'s `sh -c "ip -4 route get ..."` fallback runs with
  a 5s deadline, and a `WaitDelay`, so a descendant holding its stdout
  cannot hold it up either.

`soakgate.py`'s kill-request rule and its case 40 are reverted, so runs
like these count as doubles again. The regression tests are in
`jobqueue/runner_oom_monitor_block_test.go`; the checklist entry is in
[.docs/bugfixes/261203-customdb-pr-review-16aa1ad7.md](../../bugfixes/261203-customdb-pr-review-16aa1ad7.md#2g3-run-2-soakgate-doubles-2026-12-16).

### Files

- [run2-diag-archive.txt](phase2-gate-2g3/run2-diag-archive.txt),
  [run2-diag-getrs.txt](phase2-gate-2g3/run2-diag-getrs.txt),
  [run2-diag-node1408.txt](phase2-gate-2g3/run2-diag-node1408.txt),
  [run2-diag-pairs.py](phase2-gate-2g3/run2-diag-pairs.py),
  [run2-diag-red-getrs-summary_test.go.txt](phase2-gate-2g3/run2-diag-red-getrs-summary_test.go.txt),
  [run2-diag-red-getrs.sh](phase2-gate-2g3/run2-diag-red-getrs.sh),
  [run2-diag-red-getrs.out](phase2-gate-2g3/run2-diag-red-getrs.out): the
  anomaly diagnosis.
- [run2-diag2-sequences.txt](phase2-gate-2g3/run2-diag2-sequences.txt),
  [run2-diag2-attempts.txt](phase2-gate-2g3/run2-diag2-attempts.txt),
  [run2-diag2-host.txt](phase2-gate-2g3/run2-diag2-host.txt),
  [run2-diag2-cgprobe.py](phase2-gate-2g3/run2-diag2-cgprobe.py),
  [run2-diag2-red_node1408_test.go.txt](phase2-gate-2g3/run2-diag2-red_node1408_test.go.txt),
  [run2-diag2-apply-seam.sh](phase2-gate-2g3/run2-diag2-apply-seam.sh),
  [run2-diag2-run-red.sh](phase2-gate-2g3/run2-diag2-run-red.sh),
  [run2-diag2-apply-fix-sketch.sh](phase2-gate-2g3/run2-diag2-apply-fix-sketch.sh),
  [run2-diag2-red-head.out](phase2-gate-2g3/run2-diag2-red-head.out),
  [run2-diag2-red-develop.out](phase2-gate-2g3/run2-diag2-red-develop.out),
  [run2-diag2-fix-sketch.out](phase2-gate-2g3/run2-diag2-fix-sketch.out):
  the [second diagnosis](#run-2-node-14-08-runners-second-diagnosis) of the
  node-14-08 runners.
- [run2-soakgate.txt](phase2-gate-2g3/run2-soakgate.txt),
  [run2-soakgate-rerun.txt](phase2-gate-2g3/run2-soakgate-rerun.txt),
  [run2-relburycheck.txt](phase2-gate-2g3/run2-relburycheck.txt),
  [run2-markers-analysis.txt](phase2-gate-2g3/run2-markers-analysis.txt),
  [run2-doubles.txt](phase2-gate-2g3/run2-doubles.txt),
  [run2-runnerlogs.txt](phase2-gate-2g3/run2-runnerlogs.txt),
  [run2-rundepcheck-summary.txt](phase2-gate-2g3/run2-rundepcheck-summary.txt),
  [run2-latency.txt](phase2-gate-2g3/run2-latency.txt),
  [run2-starttimes.txt](phase2-gate-2g3/run2-starttimes.txt),
  [run2-dbstart-err.txt](phase2-gate-2g3/run2-dbstart-err.txt): analysis
  outputs.
- [run2-doubles-evidence.txt](phase2-gate-2g3/run2-doubles-evidence.txt),
  [run2-reservation-wait.txt](phase2-gate-2g3/run2-reservation-wait.txt),
  [run2-statustime-table.txt](phase2-gate-2g3/run2-statustime-table.txt),
  [run2-packs.txt](phase2-gate-2g3/run2-packs.txt): extracts for this
  write-up.
- [run2-restarts.tsv](phase2-gate-2g3/run2-restarts.tsv),
  [run2-statustime.tsv](phase2-gate-2g3/run2-statustime.tsv),
  [run2-hook.log](phase2-gate-2g3/run2-hook.log),
  [run2-stall.log](phase2-gate-2g3/run2-stall.log),
  [run2-fusestall.log](phase2-gate-2g3/run2-fusestall.log),
  [run2-ramp.log](phase2-gate-2g3/run2-ramp.log),
  [run2-orphans.tsv](phase2-gate-2g3/run2-orphans.tsv),
  [run2-stopwatch.log](phase2-gate-2g3/run2-stopwatch.log),
  [run2-relbury-driver.log](phase2-gate-2g3/run2-relbury-driver.log),
  [run2-launch-guard.log](phase2-gate-2g3/run2-launch-guard.log),
  [run2-lsf.tsv](phase2-gate-2g3/run2-lsf.tsv): the soak's own records.
- [run2-soak-go.sh](phase2-gate-2g3/run2-soak-go.sh),
  [run2-analyse.sh](phase2-gate-2g3/run2-analyse.sh): the launcher and
  analysis scripts.

## Run 1: 2026-12-11, 5beb5f91

Run on Friday 2026-12-11 from farm22-wrstat01 on LSF queue `normal`, with
the wr binary built once from a `git archive` export of `5beb5f91`
(`/nfs/hgi/wr/sb10-bigdb/customdb/2g3/src-5beb5f91/`, made a git repository
with one commit, `e243b60 export of 5beb5f91`, which is the commit the
launch log names). Soak tree `soak/run3/prodsim-1797004319/`. The first
manager start returned at 15:52:06; the final clean stop began at 18:52:45
and ended at 18:53:05.

**Verdict: not passed.** Two criteria fail:

1. `wr status -i portal -z --limit 1` took over 5s after 7 of the 22
   starts: 77.8s at 17:05:21 (10.0s of it in the manager; the rest was two
   injected kills) and 7.2s to 22.7s at the six starts from 17:27 on. Its
   cost grows with the history, as item 2b.3 was to stop
   ([below](#why-wr-status--i-portal--z---limit-1-grew)).
2. `soakgate.py` printed `abandoned n=0 stalls=1 NONE`, not `ok`: the
   injected stall came while LSF held the soak at 1,820 runners, every one
   of them blocked in a final-state report, so no runner asked for a job
   during the stall and none could be abandoned. Nothing hung; the check
   was not exercised.

The other criteria pass. No job ran twice, no acknowledged write was lost,
and the run lasted 3h00m40s with RUN at or above 6,000 from 17:05 to the
end.

### Method

- Launcher [run1-soak-go.sh](phase2-gate-2g3/run1-soak-go.sh) `main`: 1g.3
  Run 3's launcher with `GUARD_GB=15`, ports 5333x, `HOURS=3`,
  `RESTART_MIN=15`, the ramp to 6,000 from t+24m
  ([run1-ramp.log](phase2-gate-2g3/run1-ramp.log)), `USE_FUSE=1`, the same
  injectors, `relbury.sh` r1 and r2, `rundep.sh`, no `FIXTURE`,
  `WRDEV_PRODSIM_KEEP_DB=1`. `statustime.sh`
  ([run1-statustime.sh](phase2-gate-2g3/run1-statustime.sh), unchanged from
  1g.3) timed the status calls after each start.
- Runners were packed 20 to a real LSF job by the soak-only `bsubpack`
  (`BSUBPACK_SLOTS=20`, `BSUBPACK_SLOT_MEM=768`, `BSUBPACK_PACK_CORES=2`,
  `BSUBPACK_MAX_PACKS=400`).
- Analysis: [run1-analyse.sh](phase2-gate-2g3/run1-analyse.sh), 1g.3 Run
  3's chain with HEAD's (`915c9f93`) `developers/soak/` tools, so
  `soakgate.py` has `8b1d3469`'s kill matcher. It ran on farm22-ibackup01;
  `dbstart` ran on a copy of the stopped 1.2GB store (2m34s, 8.0GB peak
  RSS).

#### Every injector ran twice

A first launch failed (its source tree was not a git checkout), but its
background subshell kept waiting for `soak/run3/current`. When the relaunch
created that file, the leaked subshell ran a second copy of `inject()` and of
the `statustime.sh`, `startprof.sh` and `memwatch.sh` watchers. So every
crash injector, both `relbury.sh` batches, `stopstate.sh`, `rundep.sh` and
`statustime.sh` ran twice. The effects:

- **Crashes.** 10 injected kills instead of 5: relbury r1 and r2 once each
  (the restart lock let one copy kill and turned the other away),
  crashon-stall twice, crashafter twice and crashon-burst four times
  (two copies each of burst1 and burst2). The second crashafter killed the
  restarted manager 1s after its start, so all four status calls at that
  start failed in 36-43ms.
- **relbury.** Both copies of a batch added the same 400 commands; wr counted
  the second copy's as duplicates, so each batch held 400 jobs (400 start
  marks). Both copies computed the same deadline D, and only one killed. But
  the second crashon-stall start brought r2's trigger, the 7th start, to
  16:51:30 instead of after the 16:56 clean stop, so r2's 5-minute lead
  contained the scheduled clean stop of 16:55:28. That stop killed all 200 of
  r2's release jobs and 18 of its bury jobs before D (buried after one
  attempt, "killed by user request"). r2's kill at D+2124ms therefore met
  only bury reports, all 182 of them acknowledged before it. Only r1 tested
  releases and buries racing a kill.
- **statustime.** Each reading was taken twice, with the two copies' calls
  running at the same time, and both wrote `statustime.last.out`. The twins
  agree within 10% (table below), so the doubling did not distort the times
  much; each B ran beside its twin.
- **stopstate, rundep, startprof, memwatch.** Duplicate lines or dumps;
  `rundep.sh`'s second copy's adds were duplicates.

### Soak criteria

```text
nondurable source=wait inside=0 outside=0 runs=1580350 outsidePct=0.0000
totals n/a
abandoned n=0 stalls=1 NONE
doubles inside=0 outside=0 acknowledged=0
missing ran=1557516 absent=0 excused=302
peakRUN=7740
```

| criterion | result |
| --- | --- |
| `missing` `absent=0` | PASS (1,557,516 keys ran, 0 absent, 302 excused) |
| `relburycheck.py` `problems: 0` | PASS; r2 tested only bury reports (above) |
| `nondurable source=wait inside=0 outside=0` | PASS |
| `abandoned` line ends `ok`, `stalls` >= 1 | FAIL as printed (`n=0 stalls=1 NONE`); no reservation was made during the stall (below) |
| `doubles` `outside=0` | PASS |
| `wr status -l 1` under 60s after each restart | PASS (at most 74ms) |
| `wr status -i portal -z --limit 1` at most 5s after each restart | FAIL (over 5s after 7 starts; up to 22.7s, and 77.8s across two kills) |
| at least 3h | PASS (3h00m40s) |
| about 6,000 runners | PASS from 17:05 (RUN >= 6,000 in 103 of 104 samples to the end) |

`markers.py` found 1,580,350 runs of 1,557,516 keys, no double run and no
overlap ([run1-markers-analysis.txt](phase2-gate-2g3/run1-markers-analysis.txt));
`doubles.py` puts 0 doubles in every crash and clean-stop bucket
([run1-doubles.txt](phase2-gate-2g3/run1-doubles.txt)). Unlike 1g.3 Run 3,
no first run killed by a clean stop needed tracing by hand.
`rundepcheck.py`: 36 OK and 4 CHECK, each a dependency run killed by a clean
stop (`D-noend-then-stop-clean` or `B-noend-then-stop-clean`), as in 1g.3
([run1-rundepcheck-summary.txt](phase2-gate-2g3/run1-rundepcheck-summary.txt)).

`runnerlogs.py` printed `problems: 2`
([run1-runnerlogs.txt](phase2-gate-2g3/run1-runnerlogs.txt)): two `fofnput`
runs on node-10-8-4 that exited 3 at 16:47:05 and 16:47:10, in the stall.
Their `jrelease` timed out at 16:48:05-10, and the retry at 16:48:20-25 got
"bad job (not in queue or correct sub-queue)", so the runner logged "will
need to be rerun". The commands had failed, so a rerun was their expected
outcome anyway. Neither ran again; both are absent from the stopped store and
are among `missing`'s 302 excused (an excusable kind whose last run did not
exit 0, which prodsim's fofn actor removes once buried). This is the stale
retry of a durable but unacknowledged release that 1g.3 Run 2 described.

`relburycheck.py`
([run1-relburycheck.txt](phase2-gate-2g3/run1-relburycheck.txt),
[run1-relbury-driver.log](phase2-gate-2g3/run1-relbury-driver.log)): r1
(kill at D+612ms, with all 400 reports in flight) ended with all 400
buried, every release run twice and every bury once. r2 is described above:
its 200 release jobs and 18 bury jobs were buried by the clean stop's kills,
and its 182 other buries were acknowledged before its kill.

#### The stall and `abandoned ... NONE`

`fusestall` held the fsyncs of `0000000f.wal` and `00000007.hist.tmp` from
16:47:04 to 16:50:37 ([run1-fusestall.log](phase2-gate-2g3/run1-fusestall.log),
[run1-stall.log](phase2-gate-2g3/run1-stall.log)), and the first
crashon-stall copy killed the manager at 16:48:41, 91s after `STALL START`,
the same timing as 1g.3 Run 3, which saw 517 abandoned reservations. Here
the manager printed no "reservation wait" line after 16:47:09, and the three
goroutine dumps taken in the stall (`profiles/stall.1797007630`, `...671`,
`...711`) hold no goroutine in `handleReserve` or `persistReservation`: 415,
1,663 and 775 goroutines waited in `handleArchive` (in `logWrite.wait`, then
`claimKeys`), and up to 23 in `handleRelease`. A runner reserves its next job
only after its final-state report returns, and LSF had held RUN flat at 1,820
since 16:46 with 5,000-6,500 runners pending (the farm queue), so no new
runner started either. With no reservation attempted, none could be
abandoned or handed out undurably. The check needs a stall at scale; 1g.3 Run
3's was at about 6,100 runners.

### Restarts

22 stops: 6 scheduled crashes, 10 injected kills and 6 clean stops (5 mid-run
and the final one); 22 starts, all `rc=0`
([run1-restarts.tsv](phase2-gate-2g3/run1-restarts.tsv),
[run1-hook.log](phase2-gate-2g3/run1-hook.log)). Every clean stop returned
`rc=killed` with `aliveAtReturn=y`, the existing `wr manager stop` behaviour
1g.3 Run 2 describes.

| stop | kind |
| --- | --- |
| 16:07:21 | crash |
| 16:14:04 | relbury-r1 (D+612ms) |
| 16:24:31 | clean (began 16:22:31, 119.7s) |
| 16:40:04 | crash (db moved behind `fusestall`) |
| 16:48:41 | crashon-stall, in the stall |
| 16:51:08 | crashon-stall, second copy, 31s after the stall |
| 16:56:16 | clean (began 16:55:28, 47.9s; db direct again) |
| 16:58:04 | relbury-r2 (D+2124ms) |
| 17:01:38 | crashafter |
| 17:02:05 | crashafter, second copy, 1s after the start |
| 17:04:48, 17:05:24, 17:05:59, 17:07:01 | crashon-burst, two copies of each batch |
| 17:11:39 | crash |
| 17:27:12 | crash |
| 17:43:02 | clean (17.9s) |
| 17:58:23 | crash |
| 18:14:10 | clean (19.1s) |
| 18:29:36 | crash |
| 18:45:23 | clean (19.1s) |
| 18:53:05 | final clean stop (began 18:52:45, 19.6s) |

### `wr status` just after each restart

`statustime.sh` ran B `wr status -i portal -z --limit 1`, A `wr status
--limit 1`, C `wr status -l 1` and B2 (B again) one after another as each
start line reached `restarts.tsv`; each value is in ms, one per copy
([run1-statustime.tsv](phase2-gate-2g3/run1-statustime.tsv)). Start is when
`wr manager start` returned. Completions are the exit-0 `portal_*` end
markers before then, and segments the sealed history segments by then (by
file time). The backlog column of 1g.3 is missing: `walbacklog.py` reads
`history.bolt`, which the final store does not have, so every line has
an error in its place.

| start | after | start took | completions | segments | B | B2 | A max | C max |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| 15:52:06 | initial | 0.6s | 0 | 0 | 59, 59 | 55, 67 | 71 | 47 |
| 16:07:30 | crash | 9.1s | 31,457 | 1 | 429, 438 | 362, 364 | 162 | 48 |
| 16:14:30 | relbury-r1 | 22.7s | 53,657 | 2 | 1,056, 1,036 | 815, 811 | 296 | 69 |
| 16:24:55 | clean | 23.7s | 85,548 | 3 | 1,355, 1,361 | 978, 981 | 323 | 47 |
| 16:40:27 | crash | 23.3s | 139,950 | 5 | 1,814, 1,664 | 1,268, 1,269 | 280 | 47 |
| 16:51:01 | crashon-stall | 20.0s | 165,880 | 6 | 1,878, 1,875 | 1,263, 1,278 | 287 | 73 |
| 16:51:30 | crashon-stall | 17.7s | 165,881 | 6 | 2,560, 2,563 | 1,208, 1,213 | 316 | 49 |
| 16:56:35 | clean | 18.6s | 180,534 | 7 | 1,925, 1,945 | 1,381, 1,385 | 245 | 64 |
| 16:58:28 | relbury-r2 | 20.8s | 186,561 | 7 | 1,799, 1,814 | 1,252, 1,252 | 343 | 60 |
| 17:02:04 | crashafter | 22.0s | 211,865 | 8 | rc=1 (killed at 17:02:05) | rc=1 | rc=1 | rc=1 |
| 17:02:32 | crashafter | 23.6s | 213,402 | 8 | 2,365, 2,387 | 1,269, 1,313 | 217 | 53 |
| 17:05:21 | crashon-burst | 28.8s | 243,642 | 9 | **77,772, 77,689** | 3,145, 3,342 | 389 | 49 |
| 17:05:56 | crashon-burst | 28.2s | 248,084 | 9 | 2,269, 2,423 | 2,478, 2,303 | 356 | 53 |
| 17:06:32 | crashon-burst | 27.8s | 252,609 | 10 | 2,259, 2,336 | 2,273, 2,320 | 331 | 56 |
| 17:07:36 | crashon-burst | 29.4s | 261,735 | 10 | 4,793, 4,547 | 1,939, 1,966 | 266 | 46 |
| 17:12:08 | crash | 28.8s | 315,602 | 12 | 3,671, 3,538 | 2,051, 2,080 | 266 | 52 |
| 17:27:42 | crash | 30.6s | 507,591 | 20 | **7,213, 7,799** | 4,061, 4,048 | 513 | 65 |
| 17:43:20 | clean | 17.9s | 700,044 | 28 | **8,311, 8,696** | 6,851, 6,848 | 265 | 58 |
| 17:58:48 | crash | 24.7s | 884,462 | 35 | **11,132, 10,916** | 7,621, 7,616 | 231 | 52 |
| 18:14:33 | clean | 22.7s | 1,075,555 | 43 | **15,016, 14,999** | 14,610, 14,646 | 304 | 72 |
| 18:30:01 | crash | 24.7s | 1,265,782 | 50 | **20,001, 20,871** | 15,823, 15,821 | 404 | 74 |
| 18:45:47 | clean | 24.4s | 1,452,352 | 58 | **22,699, 22,405** | 24,999, 25,108 | 448 | 58 |

The readings for the 17:05:56 and 17:06:32 starts were taken at 17:06:48 and
17:06:56, after the 77.8s B returned, both against the manager that started
at 17:06:32 (the 17:05:56 one was killed at 17:05:59).

- C, the 1g.3 criterion: at most 74ms after all 21 starts that answered,
  against 60s. PASS.
- A: at most 513ms.
- B, the 2g.3 criterion: over 5s after 7 starts. Of the injected restarts,
  only the 17:05:21 crashon-burst start (77.8s; 10.0s in the manager); the
  others were all before 17:08, when the history was under 262,000
  completions, and took at most 4.8s. All six scheduled starts from 17:27
  on took 7.2s to 22.7s. FAIL.
- B2, the warm repeat: over 5s at the last five starts, up to 25.1s.

### Scale

`lsf.tsv` ([run1-lsf.tsv](phase2-gate-2g3/run1-lsf.tsv)) counts runners
through bsubpack. RUN held at 1,760-2,100 from about 16:10 to 16:56 with up to
7,465 pending, as the farm's queue (about 70,000 jobs) left few free slots;
it then climbed to 6,020 at 17:05:28, 73 minutes after the first start. From
then to the last sample at 18:52:23 (1h47m), RUN was 6,000 or more in 103 of
the 104 samples that report it, the exception 5,959 at 17:06:32 during the
burst kills, and PEND was at most 980. Peak RUN was 7,740 at 18:16:17, after
the 18:14 clean stop, which left no runners
([run1-orphans.tsv](phase2-gate-2g3/run1-orphans.tsv)); 1g.3 Run 3 saw the
same overshoot after its clean stops. 300s after each crash from 17:27 on,
5,500-5,900 of about 6,100 runners were still up for the next manager (1,423
after the 17:11 crash).

Load: 1,580,350 runs of 1,557,516 keys in 3h; at most 13,102 exit-0 ends a
minute ([run1-latency.txt](phase2-gate-2g3/run1-latency.txt)). Manager RSS
peaked at 12.7GB; starts took 0.6s to 30.6s with up to 412,246 live jobs.

### Why `wr status -i portal -z --limit 1` grew

B grew with the history: about 11 to 16 microseconds per completed
`portal_*` job from 17:12 on. B2, run straight after B on a warm manager,
grew the same way (2.1s, 4.1s, 6.9s, 7.6s, 14.6s, 15.8s, 25.0s). The cost
grows with the
number of completed jobs in the matching rep groups, times the number of
sealed history segments. It does not follow the unfolded backlog or load:

- **Not the backlog.** B after a clean stop is no faster than after the
  crashes either side of it: 8.3s (clean) between 7.2s and 11.1s (crashes),
  15.0s (clean) between 11.1s and 20.0s, 22.7s (clean) after 20.0s. The warm
  repeat grows the same way.
- **Not load.** Host load was between 3 and 10 at the starts with no trend;
  B rose at every start from 17:12 on.
- **History.** `-i portal` matches every `portal_<ts>_compress` and
  `portal_<ts>_dedupe` rep group. The last answer returns 8 jobs and reports
  `+ 1457010 other commands with the same status` complete; 1,452,352
  exit-0 `portal_*` end markers precede that start. So the answer counts
  every completed record of those rep groups into its `-z` groups.

The code path, at `5beb5f91` and unchanged at HEAD:

1. `cmd/status.go` sends `getbr` with `Search` and `Limit=1`.
   `Server.getJobsByRepGroup` (`jobqueue/server.go`) expands `portal` into
   every matching rep group, and for each calls
   `oldestCompleteJobsByRepGroup` and so
   `logStore.retrieveOldestCompleteJobsByRepGroup`.
2. That calls `historyRead.selectOldest` (`jobqueue/store_history_read.go`),
   which walks every key of the rep group (`eachRepGroupKey`) and calls
   `offerArchived` on each, so that `completeJobsPage.counted` holds the
   number of archived jobs in each `-z` group: the "+ N other commands"
   count. Item 2b.3 made the query decode only the jobs it returns, but this
   scan is still O(keys in the rep group).
3. For each key, `offerArchived` calls `historyRead.segRef`, so
   `histIndex.lookup` (`jobqueue/store_history.go`), which binary searches
   the open segment's key index and then every sealed segment's, newest
   first, until it finds the key. A key in an old segment costs one binary
   search per newer segment, although `eachRepGroupKey`'s cursor took it
   from its own segment's postings. Segments seal at a fixed size
   (`histSegmentBytes`, 256MB of records), so their number grows with the
   history: 12 at 17:12, 58 at 18:45.
4. Each key's facets come from its segment's facets frame
   (`histFacetReader.facets`), one frame per 16 blocks, read once per query
   through the footer cache: on a cold cache, frame reads grow with the
   history too.

So a limit 1 query costs about (keys) x (segments newer than each key's
own) binary searches: quadratic in a history that grows at a steady rate.

The profiles agree ([run1-getbr-cpu.txt](phase2-gate-2g3/run1-getbr-cpu.txt)).
Of the 32.8s of `handleGetByRepGroup` CPU in `spike.010414.cpu.pprof`
(18:45:40-18:46:10, the last start's two B calls), 25.0s (76%) is `segRef`,
in `histIndex.lookup`'s binary searches, 5.0s (15%) `offerSegmentEntry`'s
facets reads and 0.9s the live queue. `poststart.1797011000.cpu.pprof`
(17:43:20-17:43:50) splits the same way: 15.5s of 22.3s (69%) in `segRef`.
The manager logged each slow `getbr` with `clientWait=0s`, so the time is
its own: 10.0s at 17:06:40, then 11.1s, 15.0s, 19.9s and 22.6s at the last
four starts ([run1-slow-requests.txt](phase2-gate-2g3/run1-slow-requests.txt)).
Of the 12 post-start CPU profiles prodsim took, 7 are 61-byte files saying
"cpu profiling already in use", which is why these two are used.

Item 2b.3's test `TestHistoryLimitQueryIndependentOfHistory`
(`jobqueue/store_history_limit_test.go`) did not catch this: it grows the
history within one segment (or the open one) and asserts that decodes and
record-block reads stay constant, which they do. It also asserts that
`counted` equals the whole history, which is the scan this defect is.
`TestHistoryLimitQueryAllocationIndependentOfHistory` bounds allocations,
but the scan and the segment walk allocate nothing per key.

`getrs`, which prodsim's `status_portal_summary` (`wr status -i portal -z -o
summary`) sends, has the same per-key shape through `addRepGroupStatus` and
`segRef`. The manager logged it slow 25 times (11.5s to 22.9s), and
prodsim's worst call took 112.6s. It is not a gate criterion.

#### The 77.8s outlier

The B sent at 17:05:23 went to the manager whose start returned at 17:05:21,
and the first crashon-burst copy killed that manager at 17:05:24. The client
retried against the next one (start returned 17:05:56), whose goroutine dumps
at 17:05:55 and 17:05:59 show the `getbr` in `histFacetReader.facets`
([run1-outlier-goroutines.txt](phase2-gate-2g3/run1-outlier-goroutines.txt));
the second copy killed it at 17:05:59. The third manager (start returned
17:06:32) served it, and logged `slow request method=getbr ...
duration=10.03s clientWait=0s` at 17:06:40, when both copies of B returned.
So 77.8s is two injected kills and restarts plus a 10.0s query, and the query
alone was over 5s.

#### Red test

[red_2g3_histlimit_segments_test.go.txt](phase2-gate-2g3/red_2g3_histlimit_segments_test.go.txt)
(package `jobqueue`, using the 2b.3 test file's `histLimitQuery`) seeds
rep group `grow` with 2,000 completions in each of 2 sealed segments, then
in each of 20, as the soak's fixed-size segments grew, beside as many of
another rep group, and reopens each store so its footer cache is cold, as
after a restart. It requires the bound 2b.3 set: a limit 1 query at 10x the
history reads under twice the facets frames and, warm, takes under twice as
long. A third store, the 10x history in 2 segments, separates the per-key
scan from the segment walk. Command, from a `git archive HEAD` tree
(`915c9f93`) on farm22-ibackup01:

```bash
cp .docs/customdb/results/phase2-gate-2g3/red_2g3_histlimit_segments_test.go.txt \
  <tree>/jobqueue/red_2g3_histlimit_segments_test.go
.docs/customdb/results/phase2-gate-2g3/red-histlimit.sh <tree>
# runs, in <tree>/jobqueue with an empty HOME and OS_* unset:
# go test -count=1 -timeout 8m -run TestRed2g3HistoryLimitQueryAcrossSegments -v .
```

Output, abridged to the first of its three measurements (each Convey leaf
rebuilds the stores) and the failures
([red-histlimit.out](phase2-gate-2g3/red-histlimit.out)):

```text
small                returned=1 counted=4000 decodes=1 blocks=1 coldFacetFrameReads=4 cold=4.464308ms warm=2.985751ms
10x, 10x segments    returned=1 counted=40000 decodes=1 blocks=1 coldFacetFrameReads=40 cold=96.684523ms warm=81.425563ms
10x, same segments   returned=1 counted=40000 decodes=1 blocks=1 coldFacetFrameReads=24 cold=51.458554ms warm=35.520326ms
warm time ratio: 10x history in 10x segments 27.3x, in the same segments 11.9x
a limit 1 query decodes only what it returns at both sizes (what 2b.3 bounded)
a cold limit 1 query reads under twice the facets frames at 10x the history  FAIL
a warm limit 1 query takes under twice as long at 10x the history  FAIL
Expected '40' to be less than '8' (but it wasn't)!
Expected '81.247742ms' to be less than '6.052286ms' (but it wasn't)!
--- FAIL: TestRed2g3HistoryLimitQueryAcrossSegments (26.78s)
```

It failed the same way in all three runs (nine measurements): 40-42 cold
frame reads against 4, and a warm query 26.4x to 28.0x slower at 10x the
history in 10x the segments, 10.8x to 12.7x in the same segments. Decodes stay at 1, which
2b.3's own test checks. The defect is recorded in
[261203-customdb-pr-review-16aa1ad7.md](../../bugfixes/261203-customdb-pr-review-16aa1ad7.md),
"2g.3 gate failure, 2026-12-11"; no product code changed here.

### Verdict and what needs fixing

1. **The `-i` history query (wr).** A limited `-z` query must not visit
   every completed key to count its groups, and must not search every newer
   segment for each key. The counts could come from per-rep-group,
   per-group totals kept in the segment footers and the overlay, and a key's
   segment from the postings cursor that found it. `getrs`'s
   `addRepGroupStatus` has the same shape. The red test above is the
   regression check, at a jobqueue seam.
2. **The stall check (soak).** It needs a stall while runners are reserving,
   so a rerun should start its stall at scale (1g.3 Run 3's was at about
   6,100 runners); this run's came while LSF held it at 1,820.
3. **Tooling.** The launcher's injector subshell outlived a failed launch
   and doubled every injector; it should exit when the launch fails (or the
   relaunch should start from a clean `soak/run3`). `walbacklog.py` reads
   `history.bolt`, so it reports nothing on the final store. The doubled
   `statustime.sh` copies shared one `statustime.last.out`.

Item 2g.3 stays unticked until a run passes.

### Files

- [run1-soakgate.txt](phase2-gate-2g3/run1-soakgate.txt),
  [run1-relburycheck.txt](phase2-gate-2g3/run1-relburycheck.txt),
  [run1-markers-analysis.txt](phase2-gate-2g3/run1-markers-analysis.txt),
  [run1-doubles.txt](phase2-gate-2g3/run1-doubles.txt),
  [run1-runnerlogs.txt](phase2-gate-2g3/run1-runnerlogs.txt),
  [run1-rundepcheck-summary.txt](phase2-gate-2g3/run1-rundepcheck-summary.txt),
  [run1-latency.txt](phase2-gate-2g3/run1-latency.txt),
  [run1-starttimes.txt](phase2-gate-2g3/run1-starttimes.txt),
  [run1-dbstart-err.txt](phase2-gate-2g3/run1-dbstart-err.txt): analysis
  outputs.
- [run1-getbr-cpu.txt](phase2-gate-2g3/run1-getbr-cpu.txt),
  [run1-slow-requests.txt](phase2-gate-2g3/run1-slow-requests.txt),
  [run1-outlier-goroutines.txt](phase2-gate-2g3/run1-outlier-goroutines.txt):
  the `-i` investigation's profile, log and goroutine evidence.
- [red_2g3_histlimit_segments_test.go.txt](phase2-gate-2g3/red_2g3_histlimit_segments_test.go.txt),
  [red-histlimit.sh](phase2-gate-2g3/red-histlimit.sh),
  [red-histlimit.out](phase2-gate-2g3/red-histlimit.out): the red test,
  its runner and its output.
- [run1-restarts.tsv](phase2-gate-2g3/run1-restarts.tsv),
  [run1-statustime.tsv](phase2-gate-2g3/run1-statustime.tsv),
  [run1-hook.log](phase2-gate-2g3/run1-hook.log),
  [run1-stall.log](phase2-gate-2g3/run1-stall.log),
  [run1-fusestall.log](phase2-gate-2g3/run1-fusestall.log),
  [run1-ramp.log](phase2-gate-2g3/run1-ramp.log),
  [run1-orphans.tsv](phase2-gate-2g3/run1-orphans.tsv),
  [run1-stopwatch.log](phase2-gate-2g3/run1-stopwatch.log),
  [run1-relbury-driver.log](phase2-gate-2g3/run1-relbury-driver.log),
  [run1-lsf.tsv](phase2-gate-2g3/run1-lsf.tsv): the soak's own records.
- [run1-soak-go.sh](phase2-gate-2g3/run1-soak-go.sh),
  [run1-statustime.sh](phase2-gate-2g3/run1-statustime.sh),
  [run1-analyse.sh](phase2-gate-2g3/run1-analyse.sh): the launcher, status
  timer and analysis scripts.
