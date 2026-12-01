# Phase 2 gate item 2g.4: make speed-full

Item 2g.4 of [phase2-gate.md](../phases/phase2-gate.md): run
`make speed-full` against `d1a4b6d7`; within 10%. The procedure is
1g.4's last run ([phase1-gate-1g4.md](phase1-gate-1g4.md), "Gate rerun
after item L (2026-11-25)"), with the rule 1g.4 left in
`developers/speed.sh` and `developers/speedjudge`.

**Verdict: PASS.** `speed.sh` printed `PASS: no benchmark or scenario
worsened by more than 10% at p<0.05, and every scenario met its
thresholds`. `regressions.txt` is empty, all five WINDOW blocks pass,
and both scenarios met their thresholds on both trees. No rule,
threshold or default was changed.

## Method

HEAD was `5ddd2a90` on `customdb-f397b547`, a clean tree. The base was a
fresh `git archive d1a4b6d7` in the session scratchpad
(`impl2g4/base`), not a worktree, prepared by DEVELOPERS.md's recipe
("Benchmarks under reserve load"). This tree's
`jobqueue/kick_resume_bench_test.go` and
`jobqueue/dep_group_add_bench_test.go` were copied in. The second
differs from 1g.4's copy by one comment line. `d1a4b6d7` has no log
store, so it got the `settle_stub_test.go` stub. `go vet -tags netgo
./jobqueue/` passed on the prepared base.

`SPEED_BENCH` was the union of the current default sets for jobqueue,
queue and limiter, plus the four under-load benchmarks. Unlike 1g.4's
union, it leaves out `ArchiveSpacedArrivals`, which spec F5 removed with
bbolt and the default set no longer names.

```bash
(unset $(compgen -v | grep '^OS_'); setsid env HOME=<scratch>/impl2g4/home/<tmp> \
 GOCACHE=/software/hgi/envs/sb10/go/build_cache \
 GOMODCACHE=/software/hgi/envs/sb10/go/pkg/mod \
 GOPATH=/software/hgi/envs/sb10/go \
 SPEED_BASE=<scratch>/impl2g4/base SPEED_DIR=<scratch>/impl2g4/speed \
 SPEED_BENCH='^Benchmark(AddJobs|UpdateJobState|ArchiveJobs|ReadyBacklogSnapshot|BuildSchedulerGroupsBacklog|RACCycleCounted|RepGroupStatusDetails|JobKey|ModifyLiveJobsReverseLookup|JobCleanup|JobCleanupDepth1|JobCleanupDepth8|AddDepGroupMember|KickUnderReserveLoad|ResumeUnderReserveLoad|SuspendUnderReserveLoad|AddManyUnderReserveLoad|QueueLifecycle|Limiter.*)$' \
 DEV_PORT=51994 DEV_WEB=51995 PROD_PORT=51996 PROD_WEB=51997 \
 make speed-full)
```

The defaults applied: 12 interleaved rounds over 6 code layouts, and one
round per tree of each scenario. `make speed-full` is now `make speed`
(DEVELOPERS.md, "Performance gate"), so the scenarios were report-storm
and dep-granularity-check. The big-DB scenarios add-storm, archive-rate
and archive-ceiling drove bbolt and were retired with it (spec F5), so
no fixture was read and nothing was written to `/nfs/hgi`.

The run went through a copy of 1g.4's part-2 launcher
(`<scratch>/impl2g4/run.sh`). It samples the host every 60s. It stops
every process in the run's session if `/tmp` falls under 45GB free, or
if the crash soak's `SOAK_RUNNING` marker appears. Neither guard fired.
The run went from 12:30:24 to 16:08:52 GMT on 2026-12-01 (3h38m), and
its run directory is `<scratch>/impl2g4/speed/run-1796128224/`. No port
retry fired, and the run left no processes behind.

## Host conditions

The host was farm22-wrstat01 (8 cores, 91GB). The 1-minute load was 2.98
at the start and ranged from 2.93 to 6.38 over the run, with hourly means
of 4.4, 4.0, 3.8, 4.0 and 4.2. That includes the benchmarks' own 8
reservers. It is about twice the load of 1g.4's last run (means 2.1 to
2.4). Base and head ran in the same layout every round, so neither tree
had a quieter host. mercury's `wrstat-ui` (1.3GB RSS) stayed among the
top processes at about 7.8% of a core. `/tmp` had 69GB free at the start
and 64GB at its lowest. The one-minute samples, every fifth kept, are in
[host.txt](phase2-gate-2g4/host.txt).

## Benchmarks

benchstat: [benchstat.txt](phase2-gate-2g4/benchstat.txt). `speedjudge`
(exit 0, no `REGRESSION` line):
[judgement.txt](phase2-gate-2g4/judgement.txt). The raw rounds, with
the scenario lines, are
[base.bench.gz](phase2-gate-2g4/base.bench.gz) (13KB) and
[head.bench.gz](phase2-gate-2g4/head.bench.gz) (12KB).

sec/op (12 rounds, `~` is not significant at p < 0.05):

| Benchmark | base | head | change |
| --- | --- | --- | --- |
| AddJobs | 130.83ms | 20.62ms | -84.24% |
| UpdateJobState | 56.35ms | 10.33ms | -81.67% |
| ArchiveJobs | 260.20ms | 82.84ms | -68.16% |
| ModifyLiveJobsReverseLookup | 11.47ms | 0.679ms | -94.08% |
| AddDepGroupMember | 364.3ms | 270.0ms | -25.88% |
| RepGroupStatusDetails/1000 | 3.355ms | 0.763ms | -77.25% |
| RepGroupStatusDetails/10000 | 39.92ms | 13.25ms | -66.81% |
| JobCleanup, Depth1, Depth8 | | | ~ |
| JobKey | | | ~ |
| BuildSchedulerGroupsBacklog (both) | | | ~ |
| RACCycleCounted (both) | | | ~ |
| ReadyBacklogSnapshot | | | ~ |
| QueueLifecycle (all four) | | | ~ |
| Limiter (all three) | | | ~ |

`RepGroupStatusDetails/1000-two-zones` and `-two-half-hour-zones` exist
only on head (0.733ms and 0.713ms), so they are not compared.

The WINDOW blocks (`~` is not significant at p < 0.05; every (d) count
not listed was `~`, 0 on both trees, or lower on head):

| Criterion | Kick | Resume | Suspend | AddMany norc | AddMany rc |
| --- | --- | --- | --- | --- | --- |
| Verdict | PASS | PASS | PASS | PASS | PASS |
| (a) sec/op | -51.79% | -66.34% | -66.55% | -54.80% | -52.59% |
| (b) slow-reserves/op | -89.09% | -89.32% | -96.23% | -39.01% (p=0.006) | -41.89% |
| (c) max-qlock-us | -64.71% | -78.18% | -74.75% | -17.39% (p=0.001) | ~ (-6.92%) |
| (d) slow-reserve-wait-us/op | -90.18% | -91.87% | -96.27% | -26.72% | -10.34% (p=0.004) |
| (d) counts over 1.25 to 6ms | -87.43 to -100% | -91.64 to -100% | -96.15 to -100% | -3.03 to -44.98% to 5ms; ~ at 6ms | -37.50%, -29.82% at 1.25, 1.5ms; ~ above (-1.25 to +5.41%) |
| (d) count over 12ms | ~ (0) | ~ (0) | ~ (0) | -50.00% | ~ |
| (d) count over 16ms | ~ (0) | ~ (0) | ~ (0) | -75.00% | -50.00% (p=0.002) |
| (e) reserve-p50-us | -16.08% (p=0.014) | -39.69% | -29.68% | ~ (-5.39%) | ~ (-1.22%) |
| reserve-p99-us (info) | -63.30% | -73.71% | -74.57% | ~ (+1.19%) | ~ (+3.59%) |
| reserve-max-us (info) | -47.76% | -52.15% | -63.66% | ~ (-16.12%) | ~ (+0.92%) |
| reserves/op (info) | -22.46% | -37.21% | -36.46% | -62.88% | -56.79% |
| slow-reserve-p50-us (info) | +9.48% (p=0.015) | +22.60% | ~ (+1.68%) | +275.61% (p=0.006) | +303.39% (p=0.033) |

Significant changes are at p=0.000 except where shown. AddMany norc's
(d) counts to 5ms are significant at p=0.005 to 0.032.

The raw tail percentiles, base -> head (medians over 12 rounds, in
microseconds):

| Benchmark | reserve-p50-us | reserve-p99-us | reserve-max-us |
| --- | --- | --- | --- |
| Kick | 7.32 -> 6.14 | 605.3 -> 222.2 | 6,595 -> 3,445 |
| Resume | 9.87 -> 5.95 | 669.1 -> 175.9 | 6,671 -> 3,192 |
| Suspend | 8.38 -> 5.89 | 639.7 -> 162.7 | 7,011 -> 2,547 |
| AddMany norc | 5.35 -> 5.06 | 130.0 -> 131.6 | 20,540 -> 17,230 |
| AddMany rc | 5.01 -> 4.95 | 114.2 -> 118.3 | 18,840 -> 19,020 |

The informational slow-reserve medians rose for the reason DEVELOPERS.md
gives ("Benchmarks under reserve load"). Head removed most of base's 1
to 2ms waits, so the slow reserves left are mostly the longer stalls
that base also has. Every (d) total and count fell or held.

Every other significant row of the benchstat output:

- B/op: `AddDepGroupMember` +8.54% (102.2Mi -> 110.9Mi, p=0.000). This
  is the watch item that 1g.4 recorded at +8.49% to +8.58% in every run
  since 2026-11-18. It is under 10%, with sec/op -25.88% and allocs/op
  -48.76%. The other changes: `AddJobs` -37.85%, `UpdateJobState`
  -24.71%, `ArchiveJobs` -36.77%, `ModifyLiveJobsReverseLookup` -84.89%,
  `RepGroupStatusDetails/1000` -3.91% and `/10000` -30.90%, the
  under-load benchmarks -4.87% to -97.68%, and `QueueLifecycle/
  groups=100,callback=running` -0.01% (p=0.006).
- allocs/op: `AddJobs` -69.87%, `UpdateJobState` -35.07%, `ArchiveJobs`
  -57.86%, `ModifyLiveJobsReverseLookup` -84.03%, `AddDepGroupMember`
  -48.76%, `RepGroupStatusDetails` -99.62% and -99.88%, Suspend under
  load -6.96% (p=0.010), and AddMany under load -55.83% and -50.28%.
- `RACCycleCounted` B/op and allocs/op equal base's, as in 1g.4's last
  run.
- The bbolt page, write and transaction counts exist only on base, so
  they are not compared.

No figure is more than 10% worse at p < 0.05.

## Scenarios

There was one round each, so benchstat calls none of them significant
and they gate on their own thresholds. Every one passed on both trees.
The verdict lines are in [scenarios.txt](phase2-gate-2g4/scenarios.txt).

| Scenario | Figure | base | head |
| --- | --- | --- | --- |
| report-storm | jobs/s | 3,125.0 | 3,174.6 |
| report-storm | max archive ms | 172 | 185 |
| report-storm | wall s | 6.40 | 6.30 |
| dep-granularity-check | peak RSS MB | 320 | 277 |
| dep-granularity-check | recovery s | 0.216 | 0.171 |
| dep-granularity-check | add s | 0.508 | 0.377 |

report-storm completed 20,000 of 20,000 jobs on both trees, with no bad
job, must-reserve or timeout reply. Its maximum archive latency was 7.6%
higher on head in this one round (185 against 172ms). That is under 10%,
far under the scenario's client floor, and its p50 (at most 50ms) and
p99 (at most 100ms) were the same on both trees. In 1g.4's last two runs
the same figure read 168 -> 110ms and 131 -> 121ms.

## What is left

- 2g.4's gate passes on `5ddd2a90`, and its `implemented` box is ticked.
  The `reviewed` box is left for the reviewer.
- Incidentals (from 2e.1, 2026-11-30) leaves an open question for the
  spec owner: does the log store need big-DB speed scenarios to replace
  the add-storm, archive-rate and archive-ceiling scenarios that F5
  retired with bbolt? This run cannot answer it. As things stand, 2g.4
  measures no big-store add or archive rate.
