# Phase 2 gate item 2g.6: wrdev.sh scenarios

Item 2g.6 of [phase2-gate.md](../phases/phase2-gate.md): run wrdev
`crash-recovery` and every remaining `wrdev.sh` scenario, and all must
pass (spec F5 deleted `freelist-check`, `remap-stall-check` and
`compact-fixture`). It repeats phase 1's item 1g.6
([phase1-gate-1g6.md](phase1-gate-1g6.md)) against the final store, with
the same method, scenario list and pass criteria.

## Rerun at `8871c158`

The first run (below) was held because prodsim's `ws_details_first` p95
was 985ms against 1g.6's 370ms. Bugfix item 15
([261130-phase2-pregate-dd7315c3.md](../../bugfixes/261130-phase2-pregate-dd7315c3.md))
then changed the store's history read and write paths: it sorts by rep
group at fold, reads blocks in parallel, adds a 64MiB block cache, and
compresses history blocks with S2 instead of zstd. This rerun repeats the
whole item on that code, with the first run's method, driver, fixtures,
defaults and pass criteria. Evidence is in
[phase2-gate-2g6/rerun/](phase2-gate-2g6/rerun/), with web and client
tokens redacted as `token [REDACTED]`.

**Verdict: PASS, with one finding for the owner.** Every scenario passed
at its default settings at the first attempt:

- all 42 `sweep.sh` modes;
- the four big-store speed scenarios;
- crash-recovery four times.

No product code, tooling or criterion was changed. The 2h prodsim soak
had no slow call (none reached the 2m client timeout) and only its three
by-design errors. Every CLI status call had a p95 of 66ms or less, except
`status_portal_summary` (235ms, against 1g.6's 564ms) and `wr status -o
plain` (163ms). None regressed against 1g.6 for the same work.

`ws_details_first` p95 was 1,065ms, against 370ms in 1g.6 and 985ms in
the first run. `calls.tsv`, kept this time, shows that the workload
caused it, not the store
([`ws_details_first`](#ws_details_first-at-8871c158)):

- **Plain clicks are fast:** p95 1ms and max 39ms, against 1g.6's 1ms
  and 125ms.
- **Searches cost the same per job as in 1g.6, end to end.** Every slow
  call is a search, and its first reply scales with the number of
  matching jobs: 117ms to 136ms per 1,000 jobs here (median 125), against
  117ms to 155ms in 1g.6 (median 134) and 148ms to 164ms in Phase 0's
  bbolt run (median 152).
- **This run had more and larger `ibackup` searches.** It made 40
  searches in all, against 1g.6's 42. Of these, 21 were `ibackup`
  searches over up to 20,477 jobs, against 1g.6's 15 over up to 15,060.
- **Three `portal` searches.** Two came soon after the first burst
  queued about 40,000 live portal jobs, and took 5.1s each. The third,
  at t=6,909s, had no reply within the actor's 6s window, so its cost is
  censored: probably over 6s, or an empty result.

**The owner's finding:** a search's first reply is not "fast enough" by
the under-100ms bar. It takes 2.5s at 20,000 matching jobs and 5s or
more at 40,000. Phase-1 runs show the same: `ibackup` searches of up to
1.9s in 1g.6, and `portal` searches of 2.0s to 8.9s in the 1g.3 and 1g.5
soaks.
The server builds every matching job's status before it writes the
first. No call timed out or failed. This is recorded as an open entry in
[incidentals.md](../phases/incidentals.md), routed to a follow-up branch
after the customdb PR.

**This resolves the first run's hold.** The hold was the full-decode
path's +34% and +43% against develop
([Latency against 1g.6](#latency-against-1g6)). Bugfix item 15 measured
cold full-details reads at 1.42 and 1.44 times develop. That is 1.0ms
and 2.2ms per 100-job rep group with about 1.4KB and 20KB commands, accepted under the owner's 2026-12-03
fast-enough speed rule. Warm reads became about twice as fast as
develop's. This prodsim run shows the end-to-end search cost per job is
level with phase 1 and below Phase 0.

### Method

- **Tree and binary:** HEAD `8871c158` on `customdb-f397b547`. The
  product tree was clean. The only changed paths were this item's
  uncommitted evidence, the uncommitted
  [incidentals.md](../phases/incidentals.md) edit and `.claude/`.
  `wrdev.sh` md5 was `0ce7dfa783ae`, unchanged since the first run. Each
  root's `wrdev.sh build` built `wr` from the tree (md5 `01b449f4b69d`).
- **Host and farm:** farm22-wrstat01, Thursday 2026-12-03, 13:39 to 17:50
  GMT, LSF queue `normal`. The 1-minute load before each mode was 0.7 to
  4.4. `SOAK_RUNNING` never appeared.
- **Free slots:** the first run's free-slot poll ran every 15 minutes
  ([farm-free-slots.tsv](phase2-gate-2g6/rerun/farm-free-slots.tsv),
  [poll.sh](phase2-gate-2g6/rerun/poll.sh)). It read:
  - 95 to 146 from 13:39 to 14:19;
  - 254 at 14:34, 2 at 14:49, 330 at 15:04, 11 at 15:19 and 250 at 15:34,
    while the LSF modes ran;
  - 53 to 289 during prodsim.

  No scenario was scaled down.
- **Driver:** the first run's
  [sweep-driver.sh](phase2-gate-2g6/rerun/sweep-driver.sh), pointed at
  `/nfs/hgi/wr/sb10-bigdb/customdb/2g6r/` with ports 53520 to 53523. It
  used the same isolated `HOME`, shared Go caches, Playwright install,
  fixtures (read only) and 30GB disk guard.
  [orchestrate.sh](phase2-gate-2g6/rerun/orchestrate.sh) ran `sweep.sh`
  into one root (`2g6r/s1`), in groups of modes that share a manager.
  Before each group it waited while `SOAK_RUNNING` existed or the load
  was over 8. Its log is
  [orchestrate.log](phase2-gate-2g6/rerun/orchestrate.log), and the
  sweep consoles are `s1a`, `s1b`, `s1c` and `s1e.console`.
  - The local modes ran 13:41 to 13:59.
  - The fixture and big-store modes ran 13:59 to 14:29.
  - The LSF modes ran 14:29 to 15:22.
  - prodsim ran 15:42 to 17:43, then the helpers to 17:44.
  - The orchestrator was stopped by its exact pid at 13:59 and relaunched
    at 14:04 at a mode boundary. add-storm-fixture, already running,
    finished normally in between.
  - As in the first run, limit-drain's dev manager stayed up through
    the rest of the LSF modes and the speed scenarios. `wrdev.sh stop`
    for the root stopped it before prodsim
    ([s1-stop-after-limit-drain.out](phase2-gate-2g6/rerun/s1-stop-after-limit-drain.out)).
- **fix120k fixture:** rebuilt as in the first run, with `d1a4b6d7`'s
  `wrdev.sh add-storm-fixture 120000` from a copy of pristine6, under this
  item's area, in 63s
  ([fix120k-build.sh](phase2-gate-2g6/rerun/fix120k-build.sh),
  [fix120k-build.out](phase2-gate-2g6/rerun/fix120k-build.out)). The copy
  in `runstate-gate/fixtures/` was not used, because its manifest's job
  directory is inside that read-only directory.
- **Speed scenarios:** the first run's
  [speed-drive.sh](phase2-gate-2g6/rerun/speed-drive.sh), 15:22 to
  15:42, on local `/tmp` (62GB free throughout).
- **Extra crash-recovery runs:** 17:44 to 17:50 in a fresh root (ports
  53524 to 53527), driven by
  [r1-drive.sh](phase2-gate-2g6/rerun/r1-drive.sh) and logged in
  [r1.console](phase2-gate-2g6/rerun/r1.console). They were
  crash-recovery three times and once with `WRDEV_CR_START_WAIT=1`, as in
  the first run. The first run's extra add-storm-lsf was not repeated:
  it chased that run's latency bursts, which this sweep did not show.
- **prodsim:** `calls.tsv` and the manager's log were kept, gzipped, in
  [rerun/prodsim/](phase2-gate-2g6/rerun/prodsim/), with
  [report.txt](phase2-gate-2g6/rerun/prodsim/report.txt),
  `samples.tsv`, `events.tsv`, `restarts.tsv` and `lsf.tsv`.

### Scenarios

Logs are `rerun/s1/<n>-<mode>.out` (numbered as `sweep.sh` lists them),
`rerun/speed/<n>-<mode>.out` and `rerun/r1/`. The per-mode rc, time and
load are in [rerun/s1/results.tsv](phase2-gate-2g6/rerun/s1/results.tsv).

| scenario | result | key output (first run's in brackets where they differ) | s |
| --- | --- | --- | --- |
| flicker-check | PASS | 4 harness scenarios coherent; both browser fixtures PASS | 45 |
| status-seed-overlap | PASS | natural overcount 0; seed walk 7.5ms (9.4ms) | 45 |
| overprovision-check | PASS | summed runner request 2000 | 30 |
| overcount-check | PASS | uncapped 3500, final 2000 | 30 |
| limit-stall-check | PASS | 5000/5000 skipped behind the held group | 15 |
| priority-fairness-check | PASS | high 2000, low 0 | 15 |
| backlog-rescan-check | PASS | test passes | 15 |
| bkill-hygiene | PASS | maxArgv 1000, 1900/1900 ids, hung bkill 75.2s | 90 |
| runner-started-timeout-check | PASS | test passes | 15 |
| ttrmiss-check | PASS | 60/60 accepted | 15 |
| confirm-dead-leak | PASS | test ran and passed | 45 |
| report-storm | PASS | 5000/5000; archive max 34ms (49ms) | 15 |
| report-storm-profile | PASS | 50000/50000; archive max 173ms (143ms) | 30 |
| selfconnect-check | PASS | all three pass | 90 |
| idle-backlog-cpu | PASS | 450ms per 25s, 1.80% of a core (1.60%); 13 rac cycles | 60 |
| control-rpc-history | PASS | limit 29ms, suspend 172ms, resume -z 175ms, status -z --limit 1 535ms (547ms); count-only warm-up 194ms (186ms) | 30 |
| dep-granularity-check | PASS | peak RSS 258MB, recovery 192ms, add 313ms, `starting` answered in 43ms | 15 |
| exec-impossible-retries | PASS | 20/20 buried, 20 attempts | 15 |
| transient-start-retries | PASS | 20/20 buried, 60 attempts | 165 |
| runner-log-bytes | PASS | runner 1415 B/job, manager 2322 B/job (2317) | 15 |
| retention-check | PASS | 26MB to 27MB over 6 rounds (31MB to 32MB) | 90 |
| web-burst | PASS | web complete 10000 for `echo` and `+all+` | 151 |
| add-storm-fixture | PASS | 20000 incomplete; 496,951,224 bytes (469,294,183) | 330 |
| add-storm-lsf | PASS | 5709/5709 acknowledged adds present after kill -9 and restart; 20000/20000 recovered, 1000/1000 self-added ran; p50 38ms, p99 62ms, max 162ms (p99 1592ms, max 2783ms) | 300 |
| add-storm-lsf-fix120k | PASS | 5805/5805 present; p50 40ms, p99 72ms, max 178ms (116ms, 262ms); storm began t+346s (t+305s), the copy and conversion inside the first start | 645 |
| unsuspend-burst | PASS | max status RPC 208ms (135ms), 0 failed, 100000/100000 ready, peak bw 0 | 526 |
| start, probe, monitor, stop | PASS | exit 0 | 15 each |
| churn | PASS | 40000/40000 terminal at t+234s (t+192s), badjob 0; peak RUN 317 (562) | 256 |
| limit-drain | PASS | 60000 complete at t+1406s (t+1134s), 0 buried, lost 0, badjob 0, archive_reject 0; 2000 running at peak (1964); max status RPC 112ms | 1426 |
| backup-stall-check | PASS | maxDelayed 0, badjob delta 0, max status 128ms (124ms); drained t+303s (same); peak 1103 running (1174) | 690 |
| report-storm-lsf | PASS | 100000 complete, 0 buried; badjob 0, lost 0, delayed 0; max status 149ms (160ms); drained t+274s (t+183s); peak 825 running (875) | 676 |
| crash-recovery | PASS, 4 of 4 | see below | 75 |
| prodsim | ran (rc 0) | 2h, no slow call, the 3 by-design errors; see [prodsim](#prodsim-at-8871c158) | 7279 |
| prod-start, prod-stop, dump, clean | PASS | exit 0 | 15, 15, 23, 15 |
| add-storm | PASS | 349.60/s at 700 clients against 10.16/s at 20 (34.42x); p50 2ms, p99 12ms, max 186ms (114ms); 0 slow, 0 errors; 3,764 segments | 376 |
| archive-rate | PASS | 173.8/s, mean 0ms, p99 1ms, max 11ms, queue depth max 2 | 246 |
| archive-ceiling | PASS | 496.76/s at 1,143 against 8.76/s (56.74x); max 16ms (12ms) | 407 |
| archive-capacity | PASS | 5,672.97/s at 1,143 against 99.50/s (57.01x); max 17ms (16ms) | 169 |

The local and speed scenarios' figures match the first run's to within
noise. The LSF modes again ran with a fraction of 1g.6's runners. They
drained slower than in the first run in churn, limit-drain and
report-storm-lsf, and the free-slot poll read 2 and 11 during
limit-drain and report-storm-lsf. The first run's
[LSF runner counts](#lsf-runner-counts-against-1g6) showed that wr
submits a limit's worth at once and LSF dispatches it slowly to a full
farm. The rerun did not repeat that probe. add-storm-lsf had no latency
burst this time.

add-storm-lsf-fix120k's storm began 41s later than the first run's.
The copy of the 3.35GB fixture took the same time (18s against 19s). The
extra time was in the conversion inside the first start and the start
itself, about 340s against 299s, on `/nfs/hgi`. Every other conversion
on this code was level or faster than the first run's:
- unsuspend-burst on pristine10 took 526s in all, against 540s;
- the speed scenarios' conversions on local `/tmp` took 45s, 33s and 34s
  against 49s, 34s and 32s.

So the likelier cause is the shared filer, not the code. One run each
cannot prove it.

### crash-recovery at `8871c158`

Each run passed with `PASS: re-sent archive accepted (complete=1),
command ran exactly once`. Each killed the manager only once the manager
reported the command's pid on a host where the LSF job was in RUN.

| run | kill at | host, LSF job | marker at kill | log |
| --- | --- | --- | --- | --- |
| sweep s1 | t+6s | node-13-14, 549560 | 0 | [s1/37-crash-recovery.out](phase2-gate-2g6/rerun/s1/37-crash-recovery.out) |
| r1 1 | t+4s | node-13-12, 564350 | 0 | [r1/01-crash-recovery-1.out](phase2-gate-2g6/rerun/r1/01-crash-recovery-1.out) |
| r1 2 | t+64s | node-14-09, 564736 | 1 | [r1/01-crash-recovery-2.out](phase2-gate-2g6/rerun/r1/01-crash-recovery-2.out) |
| r1 3 | t+68s | node-13-20, 565158 | 1 | [r1/01-crash-recovery-3.out](phase2-gate-2g6/rerun/r1/01-crash-recovery-3.out) |

With `WRDEV_CR_START_WAIT=1` it exited 1, `FAIL (NOT MEASURED)`, as in
the first run and 1g.6
([r1/02-crash-recovery-nowait.out](phase2-gate-2g6/rerun/r1/02-crash-recovery-nowait.out)).

### prodsim at `8871c158`

Two hours at scale 1 on LSF, with no restarts and three of prodsim's
40,000-job portal bursts (t=6s, t=2,439s and t=5,883s), as in 1g.6. The
first run had two. Its `add_portal_*` ops ran 60 times each, against
the first run's 40. No call
was slow. The only errors were `operator/kill_fofn`,
`operator/retry_portal` and `wrstatui/add_0`, which fail by design.

Status-call latency in ms, from the three runs' `report.txt`
([latcmp.py](phase2-gate-2g6/rerun/prodsim/latcmp.py)):

| op | run | n | p50 | p95 | max | q1 p95 | q4 p95 |
| --- | --- | --- | --- | --- | --- | --- | --- |
| **`web*/ws_details_first`** | 1g.6 | 236 | 0 | **370** | 1,916 | 125 | 1,759 |
| **`web*/ws_details_first`** | 2g.6 first | 245 | 0 | **985** | 5,867 | 73 | 2,646 |
| **`web*/ws_details_first`** | rerun | 228 | 0 | **1,065** | 5,165 | 458 | 2,087 |
| `web*/ws_seed` | 1g.6 | 104 | 12 | 78 | 132 | 59 | 91 |
| `web*/ws_seed` | 2g.6 first | 104 | 37 | 55 | 75 | 39 | 51 |
| `web*/ws_seed` | rerun | 104 | 12 | 52 | 71 | 40 | 54 |
| `web*/ws_dial` | 1g.6 / first / rerun | 104 | 4 / 3 / 3 | 5 / 6 / 4 | 17 / 12 / 12 | | |
| `status/manager_status` | 1g.6 | 1,185 | 29 | 36 | 6,127 | 36 | 36 |
| `status/manager_status` | 2g.6 first | 1,211 | 28 | 36 | 6,009 | 36 | 34 |
| `status/manager_status` | rerun | 1,211 | 27 | 34 | 60 | 35 | 33 |
| `status/status_counts` | 1g.6 | 611 | 32 | 54 | 756 | 51 | 55 |
| `status/status_counts` | 2g.6 first | 583 | 42 | 55 | 2,017 | 50 | 47 |
| `status/status_counts` | rerun | 604 | 32 | 50 | 71 | 45 | 58 |
| `status/status_buried` | 1g.6 | 58 | 39 | 52 | 54 | 53 | 52 |
| `status/status_buried` | 2g.6 first | 58 | 45 | 54 | 60 | 45 | 49 |
| `status/status_buried` | rerun | 63 | 39 | 50 | 68 | 50 | 52 |
| `status/status_fofn_z` | 1g.6 | 121 | 62 | 86 | 590 | 52 | 99 |
| `status/status_fofn_z` | 2g.6 first | 119 | 48 | 65 | 125 | 42 | 69 |
| `status/status_fofn_z` | rerun | 127 | 49 | 66 | 148 | 45 | 72 |
| `status/status_portal_summary` | 1g.6 | 80 | 422 | 564 | 745 | 313 | 684 |
| `status/status_portal_summary` | 2g.6 first | 81 | 137 | 174 | 204 | 100 | 183 |
| `status/status_portal_summary` | rerun | 83 | 152 | 235 | 293 | 106 | 240 |
| `operator/status_plain` | 1g.6 | 3 | 123 | 123 | 184 | 56 | 123 |
| `operator/status_plain` | 2g.6 first | 3 | 236 | 236 | 248 | | 236 |
| `operator/status_plain` | rerun | 5 | 139 | 163 | 169 | 74 | 163 |
| `fofn/find_incomplete_prefix` | 1g.6 | 240 | 107 | 171 | 201 | 77 | 188 |
| `fofn/find_incomplete_prefix` | 2g.6 first | 239 | 112 | 258 | 306 | 75 | 283 |
| `fofn/find_incomplete_prefix` | rerun | 239 | 104 | 259 | 308 | 48 | 280 |

The CLI status calls were at or under 66ms p95, apart from the two
above. `manager_status` and `status_counts` lost the single 2s to 6s
calls both earlier runs had (maxima 60ms and 71ms).

`find_incomplete_prefix` p95 is 51% above 1g.6's in both 2g.6 runs. That
is the workload too. The call lists a prefix's incomplete jobs, and per
1,000 jobs returned it cost 16.0ms to 18.7ms here, against 18.3ms to
19.7ms in 1g.6 and 18.8ms to 19.6ms in Phase 0's bbolt run. Each figure
is the mean of each call's ms per 1,000 jobs in 2,000-job bands, from
2,000 jobs up. The rerun
returned up to 15,646 jobs a call against 1g.6's 9,692 (mean 6,847
against 5,321), because fewer `ibackup` jobs finished on the busier
farm.

#### `ws_details_first` at `8871c158`

`ws_details_first` is the status page's first reply to a details
request. prodsim's web actor sends 95% of them as clicks: one rep group,
one state, `Limit 1`. It sends 5% as searches: a rep-group prefix with
no state and no limit, which returns every matching job, complete ones
included (`developers/prodsim/web.go`). Joining `events.tsv`'s `search`
lines to each actor's next reply in `calls.tsv` splits the two
([searchjoin.py](phase2-gate-2g6/rerun/prodsim/searchjoin.py),
[clicks.py](phase2-gate-2g6/rerun/prodsim/clicks.py)):

- **Clicks:** 189 replies, p50 0ms, p95 1ms, p99 17ms, max 39ms. 1g.6's
  195 had p95 1ms, p99 11ms and max 125ms.
- **Searches:** all 24 replies over 100ms were searches
  ([searchjoin-2g6r.tsv](phase2-gate-2g6/rerun/prodsim/searchjoin-2g6r.tsv);
  1g.6's are in
  [searchjoin-1g6.tsv](phase2-gate-2g6/rerun/prodsim/searchjoin-1g6.tsv);
  1g.6 had 15 replies over 100ms, 14 of them searches).

[searchrate.py](phase2-gate-2g6/rerun/prodsim/searchrate.py) divides each
`ibackup` search's first-reply time by the `ibackup` jobs submitted
before it, from `events.tsv`:

| run | `ibackup` searches of 1,500+ jobs | jobs at last search | first reply at last search | ms per 1,000 jobs |
| --- | --- | --- | --- | --- |
| Phase 0 (bbolt, recording) | 9 | 10,978 | 1,646ms | 148 to 164 (median 152) |
| 1g.6 | 14 (of 15) | 15,060 | 1,829ms | 117 to 155 (median 134) |
| rerun | 21 (of 21) | 20,477 | 2,551ms | 117 to 136 (median 125) |

Phase 0 is the `customdb/rec0d3/prodsim-1793222855` run of
[phase0-prodsim-recording.md](phase0-prodsim-recording.md). It ran the
bbolt store, 1.5h long, with `WR_STORE_RECORD` on.

These figures time `sendJobDetails` end to end, not the store's read
alone. End to end, a search costs the same per job as in phase 1 and
less than in Phase 0's bbolt run. The store-level comparison is bugfix
item 15's benchmark, above. The higher p95 comes from this run's larger
history and its larger `ibackup` and `portal` searches, which prodsim
picks at random. The first run's
`calls.tsv` went with its work directory, so its 985ms cannot be split
the same way.

The two 5.1s replies (5,165ms and 5,100ms) were `portal` searches at
t=67s and t=180s. A third `portal` search, at t=6,909s, about 17 minutes
after the third burst, had no reply within the actor's window. Its cost is
therefore censored: probably over 6s, or an empty result.
- **The window:** the actor unsubscribes after one simulated minute, 6s
  real.
- **The fix:** `searchjoin.py` now joins a reply only within that 6s.
  An earlier version used 60s and paired this search with a later
  click's reply.

So prodsim understates the largest searches. The two 5.1s searches came
soon after the first burst queued about
40,000 live portal jobs with 8KB commands, which is about 129ms per
1,000. The same search took 2.0s to 8.9s in phase 1's soaks: 8,898ms in
1g.3's, 6,420ms in 1g.5's, and 1,997ms to 7,166ms in 1g5fix's
(`events.tsv` and `calls.tsv` under `customdb/1g3/soak/` and
`customdb/1g5*/`). 1g.6's one `portal` search, at t=707s, had no reply
within its window either.

`sendJobDetails` (`jobqueue/serverWebI.go`) builds every matching job's
status, with std and env, before it writes the first. So a search's
first reply grows with the matches, at about 125ms to 150ms per 1,000
jobs on every store since Phase 0. That is far over the 100ms bar at these
sizes, but it is not a regression, and no call timed out.

#### Manager memory

Peak RSS was 2,264MB (first run 1,997MB, 1g.6 2,272MB), and peak heap in
use was 2,144MB (993MB and 1,129MB).
[samples.tsv](phase2-gate-2g6/rerun/prodsim/samples.tsv) puts the peak
at t=90s to t=120s, just after the first `portal` search. Heap in use
went 606, 1,706, 2,144 and 502MB at t=60, 90, 120 and 150. RSS rose to
2,089MB again at t=210s, after the second search. Apart from those two
spikes, heap in use stayed at or under 1,026MB (t=6,096s). Tying the
spikes to the searches rests on timing alone, since no heap profile was
taken.

Phase 1 shows the same spike after the same search. 1g5fix's B1-normal
went to 1,223MB heap and 2,563MB RSS after its `portal` search at
t=810s, and A1-nohistbk to 1,705MB and 2,692MB. This run's 2,144MB
peak heap is still 26% above 1,705MB, the highest phase 1 figure cited
here. The first run had no early `portal` search. The report's second-half slopes are positive
(RSS +415MB/h, heap +296MB/h, goroutines +198/h, against 1g.6's
+580MB/h, +210MB/h and -187/h). RSS ended at 481MB.

### Cleanup at `8871c158`

Every mode's cleanup ran. After the last run, no process ran a `wr` from
the work area, LSF listed no job of the user's, and the free-slot poll
had exited. The work area `/nfs/hgi/wr/sb10-bigdb/customdb/2g6r/` was
deleted after the last run. It held the fix120k fixture, the sweep root
and the crash-recovery root, 1.6GB on `du` at 15:43. The `/nfs/hgi`
filesystem's free space fell from about 192GB to 95GB during limit-drain
and to 91GB, the lowest, during prodsim (sweep `minfree`). This item's
area was 1.6GB, so the dips came from other users of the filer.

## First run at `4951d06a`

**Verdict: PASS.** Every remaining scenario passed at its default
settings, at the first attempt, on HEAD `4951d06a` with no change to the
tree: the 42 `sweep.sh` modes, the four big-store speed scenarios
`sweep.sh` does not run, and crash-recovery four times. No product code,
tooling or criterion was changed. The 2h prodsim soak ran with no slow
call and only its three by-design errors.

**Held after review round 1.** Every scenario's pass stands, but the
item is not marked implemented: prodsim's `ws_details_first` p95 was
985ms against 1g.6's 370ms, and a benchmark of the path behind it,
returning a rep group's complete jobs fully decoded, is 34% (1,000
jobs) and 43% (10,000) slower than develop's `d1a4b6d7`, and 45% and
95% slower than phase 1's `8b7ccade`
([Latency against 1g.6](#latency-against-1g6)).
That is reported for bugfix. Review round 1 also found that the LSF
modes ran with far fewer runners than 1g.6's, which the farm caused
([LSF runner counts](#lsf-runner-counts-against-1g6)), and diagnosed
add-storm-lsf's latency bursts as wal fdatasync stalls on NFS, not a
manager pause ([add-storm-lsf latency](#add-storm-lsf-latency)).

## Method

- **Tree and binary:** HEAD `4951d06a` on `customdb-f397b547`, clean
  (the only untracked paths were `.claude/` and this item's evidence).
  `wrdev.sh` md5 `0ce7dfa783ae`; each root's `wrdev.sh build` built `wr`
  from that tree (md5 `eb88db07e4b1`). The `wr` product code is the
  code 2g.8 measured: `d52adba8..4951d06a` changes no non-test Go file
  outside `developers/`.
- **Host and farm:** farm22-wrstat01 (8 cores, 91GB, shared), Wednesday
  2026-12-02 from 01:33 GMT, LSF queue `normal`. A poll on this host
  recorded the farm's free job slots every 15 minutes (`bhosts -w
  standard_hosts`, MAX less NJOBS summed over `ok` hosts, so slots our
  own jobs held count as used;
  [rev1/farm-free-slots.tsv](phase2-gate-2g6/rev1/farm-free-slots.tsv)):
  1,079 at 01:28, 520 at 01:58, 764 at 02:13, 115 at 02:28, 3 at 02:43,
  801 at 02:58, 1,056 to 1,609 from 04:13 to 04:43, and 10 at 05:28. No
  scenario was scaled down. The LSF modes ran at their default sizes and
  limits, and every one of them got far fewer runners than in 1g.6 and
  took longer to drain; the farm, not wr, set that (see
  [LSF runner counts](#lsf-runner-counts-against-1g6)). The 1-minute
  load before each mode was 0.6 to 5.1. `SOAK_RUNNING` never appeared.
- **Driver:** as 1g.6, `developers/soak/sweep.sh` ran every mode it
  lists, one at a time, each with its documented fixture and default
  arguments, through
  [sweep-driver.sh](phase2-gate-2g6/sweep-driver.sh): an isolated `HOME`
  under the work directory with `.ssh` linked in, ports 53500 to 53503,
  the fixtures in `/nfs/hgi/wr/sb10-bigdb/runstate-gate/fixtures/`
  (pristine10, pristine6, prod.db; read only, copied by the modes), and a
  30GB disk guard. Unlike 1g.6, the Go caches were the shared ones and
  the driver passed the real `HOME`'s Playwright install
  (`WEBUI_TEST_PLAYWRIGHT_ROOT`, `PLAYWRIGHT_BROWSERS_PATH`), so the
  sweep's flicker-check ran its browser fixtures (1g.6 ran them in a
  separate run). The work directory was
  `/nfs/hgi/wr/sb10-bigdb/customdb/2g6/`, 2.2GB at the largest measured.
- **One sweep, three invocations, one root** (`2g6/s1`), so each mode
  has one log `s1/<n>-<mode>.out` numbered as `sweep.sh` lists it:
  - 01:33 to 01:51 ([s1a.console](phase2-gate-2g6/s1a.console)): modes
    1 to 24, build to web-burst, all local.
  - 01:52 to 03:06 ([s1c.console](phase2-gate-2g6/s1c.console)): modes
    25 to 37, add-storm-fixture to crash-recovery, with `FIX120K` set to
    the fixture below.
  - 03:27 to 05:29 ([s1e.console](phase2-gate-2g6/s1e.console)): modes
    38 to 42, prodsim, prod-start, prod-stop, dump and clean. Its first
    launch at 03:26 refused to start, as the preflight found
    limit-drain's dev manager still running (that mode leaves it up for
    monitor, and in one whole sweep `clean` stops it at the end).
    `wrdev.sh stop` for the root stopped it (its verified pid, and
    `bkill` of the root's own `wrd<token>_*` jobs), and the relaunch
    ran.
- **fix120k fixture:** as 1g.6 (review round 1), add-storm-lsf-fix120k
  ran on a new 120,000-job bbolt fixture under this item's NFS area, so
  the mode converts it inside its first start. `d1a4b6d7`'s own
  `wrdev.sh add-storm-fixture 120000`, from the `git archive` export of
  `d1a4b6d7` 2g.8 prepared, built it from a copy of pristine6 in 70s
  ([fix120k-build.sh](phase2-gate-2g6/fix120k-build.sh),
  [fix120k-build.out](phase2-gate-2g6/fix120k-build.out)). The 1g.6
  fixture under `customdb/1g6/` was not used: its jobs run in a
  directory there, outside this item's area.
- **Speed scenarios:** `bc4058ae` (2g.8) restored add-storm,
  archive-rate and archive-ceiling to `wrdev.sh` and added
  archive-capacity, but not to `sweep.sh`'s list (see
  [Not in the sweep](#not-in-the-sweep)). 1g.6 ran the first three as
  sweep modes, once each at their defaults, rather than citing a speed
  gate, so this item did the same:
  [speed-drive.sh](phase2-gate-2g6/speed-drive.sh) ran each once at its
  `wrdev.sh` defaults, 03:06 to 03:26, on the fixtures 2g.8 named
  (add-storm on prod.db, archive-rate on pristine10, archive-ceiling and
  archive-capacity on pristine6), with the copies on local `/tmp` as in
  2g.8 (64GB free at the lowest). 2g.8's four rounds per scenario, on
  the same product code, met the same per-scenario thresholds and
  corroborate these runs.
- **Extra runs**, after the sweep, 05:30 to 05:40, in a fresh root
  (`2g6/r1`, ports 53504 to 53507), as 1g.6's rev3fix did
  ([r1-drive.sh](phase2-gate-2g6/r1/r1-drive.sh),
  [r1.console](phase2-gate-2g6/r1/r1.console)): crash-recovery three
  times, crash-recovery with `WRDEV_CR_START_WAIT=1`, and add-storm-lsf
  again on the sweep's fixture, to see whether its latency bursts recur
  ([add-storm-lsf latency](#add-storm-lsf-latency)).

## Scenarios

Kinds as in 1g.6: **local** means in process or a manager on this host
with no LSF job; **LSF** means real LSF runners. Times are the sweep's
wall seconds. Logs are `phase2-gate-2g6/s1/<n>-<mode>.out` and
`phase2-gate-2g6/speed/<n>-<mode>.out`, with web and client tokens
redacted.

| scenario | kind | pass criterion (as the script defines it) | result | key output | s |
| --- | --- | --- | --- | --- | --- |
| flicker-check | local (node + browser) | every harness scenario coherent and convergent; browser fixtures pass | PASS | 4 harness scenarios coherent; repgroup-bar-flicker and status-count-reconcile browser fixtures PASS | 45 |
| status-seed-overlap | local | seed and live deltas count each transition once (forced and natural interleavings) | PASS | both tests pass; natural overcount 0 | 45 |
| overprovision-check | local | summed runners per limit group <= limit | PASS | TestReliable3LimitGroupOverProvision passes | 30 |
| overcount-check | local | uncapped > limit and 0 < final <= limit | PASS | uncapped 3500, final 2000 | 31 |
| limit-stall-check | local | held group schedules 0; both warnings name what to act on | PASS | scheduled 0, skipped 5000/5000; key facet measured | 15 |
| priority-fairness-check | local | high.count == limit, low.count == 0 | PASS | high 2000, low 0 | 15 |
| backlog-rescan-check | local | rac scan bounded, not O(backlog) | PASS | TestReliable4BacklogRescan passes | 15 |
| bkill-hygiene | local (fake bkill) | argv <= 1000 ids, all covered, no re-kill, hung bkill bounded | PASS | maxArgv 1000, 1900/1900 ids, hung bkill 75.2s (max 90s) | 90 |
| runner-started-timeout-check | local | a transient Started() failure does not kill the command | PASS | test passes | 15 |
| ttrmiss-check | local | late successes accepted, none rejected | PASS | 60/60 accepted, 0 rejected | 15 |
| confirm-dead-leak | LSF host + ssh | no leaked ssh-client goroutines | PASS | test passes (ran, not skipped) | 46 |
| report-storm | local | every report RPC accepted, none bad-job or timed out | PASS | 5000/5000 started and archived; archive max 49ms | 15 |
| report-storm-profile | local | as report-storm, with profiles | PASS | 50000/50000; archive max 143ms | 30 |
| selfconnect-check | local | port tests pass, including the 60s TIME_WAIT one | PASS | all three pass | 90 |
| idle-backlog-cpu | local | CPU near the empty-backlog floor; rac cycles measured | PASS | 400ms per 25s (1.60% of a core), 13 rac cycles | 60 |
| control-rpc-history | local (prod-mode) | each control command <= 5000ms, RSS growth bounded, history big enough | PASS | limit 27ms, suspend 197ms, resume -z 174ms, status -z --limit 1 547ms; ungated count-only warm-up 186ms (1g.6: 31,022ms) | 15 |
| dep-granularity-check | local (prod-mode) | RSS, recovery and add under thresholds; status answers in the window | PASS | peak RSS 258MB, recovery 193ms, add 326ms, status `starting` in the window | 15 |
| exec-impossible-retries | local | buried == N, attempts == N, right cause | PASS | 20/20 buried, 20 attempts | 15 |
| transient-start-retries | local | buried == N, attempts == N*(R+1) | PASS | 20/20 buried, 60 attempts | 180 |
| runner-log-bytes | local | runner <= 4096 B/job, manager <= 8192 B/job, no Cmd sentinel | PASS | runner 1415 B/job, manager 2317 B/job, 0 sentinel lines | 15 |
| retention-check | local | forced-GC heap flat over rounds | PASS | 31MB to 32MB over 6 rounds (bound 32MB growth) | 90 |
| web-burst | local | web feed converges to the true total | PASS | web complete 10000 for `echo` and `+all+` | 150 |
| add-storm-fixture | local (fixture builder) | fixture written, audited, stamped | PASS | 20000 incomplete, 0 commands of a foreign form; 469,294,183 bytes | 270 |
| add-storm-lsf | LSF | no acknowledged add lost, none over 10s, p50 <= 5000ms, every phase measured | PASS | 5608/5608 acknowledged adds present after kill -9 and restart; 20000/20000 recovered and 1000/1000 self-added jobs ran; p50 37ms, p99 1592ms, max 2783ms, 0 over 10s (see [add-storm-lsf latency](#add-storm-lsf-latency)) | 302 |
| add-storm-lsf-fix120k | LSF | as add-storm-lsf | PASS, on a 120,000-job bbolt fixture | conversion inside the first start about 4m30s; 5741/5741 acknowledged adds present; p50 40ms, p99 116ms, max 262ms; 80,019 of the 120,000 recovered jobs and 1,500 of 2,991 self-added jobs completed | 601 |
| unsuspend-burst | local (prod-mode) | every status RPC < 60000ms, every call answered, all N un-suspended (bw is bbolt-only) | PASS, on the pristine10 bbolt fixture, conversion included | max status RPC 135ms, 0 failed calls, 100000/100000 ready, peak bw 0 | 540 |
| start, probe | LSF (helpers of churn) | exit 0 | PASS | | 15, 15 |
| churn | LSF | 40000 jobs fully drain | PASS | 40000/40000 terminal, badjob 0 | 210 |
| monitor | LSF (helper of churn) | fully drained | PASS | 40000/40000 | 15 |
| stop | helper | exit 0 | PASS | | 15 |
| limit-drain | LSF | 60000 jobs in one limit group fully drain | PASS | 60000 complete, 0 buried, lost 0, badjob 0, archive_reject 0 | 1156 |
| backup-stall-check | LSF | drains with no delayed jobs and no bad-job growth, every status RPC <= 1500ms | PASS, on the pristine10 bbolt fixture | maxDelayed 0, badjob delta 0, max status 124ms | 660 |
| report-storm-lsf | LSF | fully drains | PASS, on the pristine10 bbolt fixture | 100000 complete, 0 buried; badjob 0, lost 0, delayed 0; max status 160ms | 556 |
| crash-recovery | LSF | after a manager kill and restart, complete=1 and the command ran once; the kill only once the command has started under a runner in RUN | PASS, 4 of 4; FAIL (not measured) with a 1s start wait, as in 1g.6 | see [crash-recovery](#crash-recovery) | 75 |
| prodsim | LSF soak | not a gate: exits 0 unless it could not run; read report.txt | ran (rc 0) | 2h, no slow call, only the 3 by-design errors; peak RSS 1,997MB, peak heap in use 993MB (see [prodsim](#prodsim)) | 7274 |
| add-storm | local (in process) | overSlow 0, overFloor 0, high p50 <= 5000ms, factor >= 10 | PASS | 349.48/s at 700 clients against 10.16/s at 20 (34.40x); p50 3ms, p99 16ms, max 114ms; 0 slow, 0 errors; store aged to 3,764 segments | 366 |
| archive-rate | local (in process) | mean <= 5000ms, p99 <= 60000ms, none over the floor | PASS | 173.8/s, mean 1ms, p99 2ms, max 11ms, queue depth max 3; 4,659 segments | 248 |
| archive-ceiling | local (in process) | factor >= 10x, none over 30000ms or the floor | PASS | 496.79/s at 1,143 against 8.76/s at 20 (56.74x); max 12ms; 3,578 segments | 408 |
| archive-capacity | local (in process) | as archive-ceiling | PASS | 5,673.78/s at 1,143 against 99.62/s (56.96x); max 16ms | 167 |

Helpers run by the sweep, all exit 0: build, status, start, probe,
stop, prod-start (local), prod-stop, dump (39 goroutines in the SIGQUIT
dump) and clean. reap-runners and job-token are helpers too; the sweep
calls job-token for its preflight.

Scenarios no longer present, and not run: `freelist-check`,
`remap-stall-check` and `compact-fixture` (deleted by spec F5), and
`backup-stall-fast` and `writestorm-freeze`, retired with bbolt in 2e.1
(their tests drove bbolt in process;
[incidentals.md](../phases/incidentals.md), "Seven `wrdev.sh` scenarios
drive bbolt's `db`"). `wrdev.sh help` lists none of them.

### Compared with 1g.6

Every scenario 1g.6 passed on its final code passes here. The local
scenarios' figures are close to or better than 1g.6's. The LSF modes'
are not: each ran with far fewer runners and took longer to drain, as
the farm gave this sweep far fewer slots (next section), and
add-storm-lsf had a latency tail 1g.6 never showed. The notable
changes:

- Every LSF mode ran with a fraction of 1g.6's runners: churn 300
  running at t+10s (peak 562), against 1g.6's 2,100 at t+4s, and
  drained at t+192s against t+95s; limit-drain 282 at t+46s against
  1,995, with 1,964 at most, draining at t+1,134s against t+954s;
  backup-stall-check 284 at t+31s against 2,000, peak 1,174, draining
  at t+303s against t+152s; report-storm-lsf 500 at t+31s, peak 875
  (915 in LSF's RUN), against 1,877 at t+34s, draining at t+183s
  against t+95s.
- control-rpc-history's ungated count-only warm-up (`wr status -i hsrg -z
  -o counts` over 200,000 complete jobs) took 186ms against 1g.6's
  31,022ms, the history-reads cost 1g.6 recorded under the 1g.3
  incidental; the whole mode took 15s against 150s.
- The big-fixture conversions inside a first start were faster:
  add-storm-lsf-fix120k's took about 4m30s against 5m12s, and
  unsuspend-burst's whole run 540s against 570s to 575s.
- add-storm-lsf on the sweep's own fixture had a higher latency tail
  (p99 1592ms, max 2783ms against 1g.6's p99 82ms to 271ms and max
  163ms to 726ms over seven runs), still under its 10s bound; see
  [add-storm-lsf latency](#add-storm-lsf-latency).

### LSF runner counts against 1g.6

In every LSF mode the runner count rose at about 250 to 300 per 30s
until the mode's work ran out or the farm's free slots did, where 1g.6
had its limit's worth within one sample. Per-runner throughput once up
matched 1g.6's (report-storm-lsf: about 55 completions per runner-minute
in both, 92,558 in 122s at about 830 runners against 49,447 in 30s at
about 1,900). Two readings separate the farm from wr:

- **The farm was nearly full while they ran.** The free-slot poll above
  read 764 at 02:13 and 115 at 02:28 around churn (02:21 to 02:25), 115
  and 3 at 02:28 and 02:43 during limit-drain (02:25 to 02:45), when
  this sweep's own runners held about 1,100 and 1,950 of the used slots,
  and 801 at 02:58 just before report-storm-lsf (02:56 to 03:05), which
  peaked at 915 in RUN. 1g.6 did not record the farm's free slots, so
  how much more it had is not known.
- **wr submitted at once; LSF dispatched slowly.** A probe
  ([rev1/ramp-probe.sh](phase2-gate-2g6/rev1/ramp-probe.sh),
  [rev1/ramp-probe.tsv](phase2-gate-2g6/rev1/ramp-probe.tsv),
  [rev1/ramp-probe.console](phase2-gate-2g6/rev1/ramp-probe.console)),
  run at 05:55 with 2 free slots, started this tree's dev manager on
  LSF, added 2,400 `sleep 30` jobs in one limit group of 2,000, and
  every 5s counted LSF's PEND and RUN jobs under the manager's own job
  name prefix. Within 5s wr had 2,000 jobs in LSF, the whole limit, in
  9 array jobs: 1,760 PEND and 240 RUN. RUN then rose as the sweep's
  modes did, 467 at t+26s, 607 at t+52s, 813 at t+103s and 895 at most,
  while PEND fell only as jobs started. So wr's submission does not
  wait for slots, and the linear ramp is LSF's dispatch to a full farm.

### add-storm-lsf latency

In the sweep's run, 72 of the 5,602 adds timed outside the kill window
took over 500ms (617ms to 2,783ms). They fell in three seconds, 24 adds
each, one per adder, so every adder's add in flight was held at once
([26-add-storm-lsf-slow-adds.tsv](phase2-gate-2g6/s1/26-add-storm-lsf-slow-adds.tsv)):

- 01:58:11, about 45s into the storm, as the recovered population's
  dependents became ready (dependent 10,000 to 7,200 between t+40s and
  t+50s) while 120 runners ran.
- 02:00:06 and 02:00:09, 20s and 23s after the restarted manager
  started.

That table was derived from the adders' per-add logs with a one-off
command that was not kept, and the logs went with the work directory at
05:40, so nothing else about that run's adds can be checked. In
particular, an earlier version of this section said no add took 300ms to
500ms and every other add at most 300ms; neither can be checked, and
both are withdrawn. The run's manager log was overwritten by the next
mode. add-storm-lsf-fix120k, on the same binary minutes later, had p99
116ms and max 262ms, and r1's rerun on the same fixture had p99 68ms and
max 208ms
([r1/03-add-storm-lsf.out](phase2-gate-2g6/r1/03-add-storm-lsf.out)).
1g.6's seven runs had p99 82ms to 271ms and max 163ms to 726ms.

#### Reproduced and diagnosed (review round 1)

The mode was run 30 more times, 05:59 to 08:37, one at a time, on the
same binary (md5 `eb88db07e4b1`) and `wrdev.sh`, against a new 20,000-job
fixture built as the sweep's was (from pristine6, `add-storm-fixture` at
its defaults), in a fresh root (`2g6fix`, ports 53510 to 53513), with
the manager's pprof endpoint on. Each run's output, manager log and
watcher logs are in [rev1/](phase2-gate-2g6/rev1/)`asl<n>/`, with the
per-add logs of runs 1 and 23, the two that stalled (the other runs'
went with the work directory, after their figures below were read)
([rev1/aslrun.sh](phase2-gate-2g6/rev1/aslrun.sh),
[rev1/aslrun2.sh](phase2-gate-2g6/rev1/aslrun2.sh),
[rev1/setup.sh](phase2-gate-2g6/rev1/setup.sh)). Run 1 had a watcher
([rev1/aslwatch.py](phase2-gate-2g6/rev1/aslwatch.py)), one process
that every 100ms to 500ms scanned `/proc` for held `wr add` clients,
listed the store's directory on `/nfs/hgi` and timed creating and
deleting a file in another directory there. Runs 2 to 30 split that into
independent processes
([rev1/aslwatch2.py](phase2-gate-2g6/rev1/aslwatch2.py)): a `/proc`
scanner that also saved a goroutine dump every second, the directory
lister, and two fsync probes, one on `/nfs/hgi` and one on `/nfs/users`.
[rev1/asl-slow-adds.sh](phase2-gate-2g6/rev1/asl-slow-adds.sh) derives
the latency histogram and slow-add seconds from the per-add logs.

| run | start | p50 | p99 | max | adds over 500ms | log writer maxSync per minute |
| --- | --- | --- | --- | --- | --- | --- |
| 1 | 05:59 | 38ms | 650ms | 7,930ms | 63 | 2.37s, 7.91s, 6ms, 7ms |
| 2 | 06:05 | 38ms | 64ms | 171ms | 0 | 49ms, 5ms, 7ms, 12ms |
| 3 | 06:10 | 37ms | 61ms | 165ms | 0 | 44ms, 7ms, 5ms, 5ms |
| 4 | 06:15 | 39ms | 64ms | 209ms | 0 | 51ms, 37ms, 7ms, 8ms |
| 5 | 06:20 | 43ms | 159ms | 240ms | 0 | 62ms, 19ms, 7ms, 52ms |
| 6 | 06:24 | 42ms | 70ms | 197ms | 0 | 49ms, 8ms, 7ms, 11ms |
| 7 | 06:32 | 41ms | 167ms | 244ms | 0 | 45ms, 15ms, 9ms, 5ms |
| 8 | 06:37 | 40ms | 126ms | 183ms | 0 | 65ms, 10ms, 52ms, 53ms |
| 9 | 06:42 | 37ms | 63ms | 164ms | 0 | 52ms, 34ms, 16ms, 6ms |
| 10 | 06:47 | 36ms | 61ms | 174ms | 0 | 50ms, 6ms, 7ms, 7ms |
| 11 | 06:51 | 38ms | 66ms | 165ms | 0 | 62ms, 12ms, 6ms, 7ms |
| 12 | 06:56 | 42ms | 73ms | 218ms | 0 | 52ms, 8ms, 8ms, 6ms |
| 13 | 07:09 | 38ms | 65ms | 156ms | 0 | 52ms, 6ms, 6ms, 7ms |
| 14 | 07:14 | 38ms | 63ms | 194ms | 0 | 25ms, 48ms, 6ms, 12ms |
| 15 | 07:19 | 37ms | 63ms | 196ms | 0 | 43ms, 5ms, 7ms, 5ms |
| 16 | 07:24 | 39ms | 68ms | 178ms | 0 | 36ms, 59ms, 51ms, 10ms |
| 17 | 07:28 | 38ms | 63ms | 201ms | 0 | 52ms, 7ms, 6ms, 6ms |
| 18 | 07:33 | 39ms | 64ms | 192ms | 0 | 59ms, 20ms, 6ms, 6ms |
| 19 | 07:38 | 41ms | 104ms | 193ms | 0 | 55ms, 52ms, 41ms, 14ms |
| 20 | 07:43 | 37ms | 64ms | 157ms | 0 | 44ms, 13ms, 10ms, 18ms |
| 21 | 07:48 | 37ms | 63ms | 156ms | 0 | 54ms, 62ms, 20ms, 17ms |
| 22 | 07:52 | 39ms | 65ms | 172ms | 0 | 51ms, 69ms, 10ms, 8ms |
| 23 | 07:57 | 42ms | 1,071ms | 2,154ms | 107 | 63ms, 16ms, 2.09s, 12ms |
| 24 | 08:02 | 46ms | 101ms | 201ms | 0 | 20ms, 54ms, 14ms, 39ms |
| 25 | 08:07 | 45ms | 90ms | 199ms | 0 | 43ms, 59ms, 24ms, 14ms |
| 26 | 08:12 | 42ms | 74ms | 201ms | 0 | 64ms, 39ms, 9ms, 8ms |
| 27 | 08:17 | 40ms | 76ms | 297ms | 0 | 53ms, 8ms, 6ms, 6ms |
| 28 | 08:22 | 39ms | 65ms | 174ms | 0 | 58ms, 7ms, 7ms, 12ms |
| 29 | 08:27 | 39ms | 65ms | 196ms | 0 | 32ms, 5ms, 22ms, 15ms |
| 30 | 08:32 | 40ms | 66ms | 194ms | 0 | 54ms, 6ms, 35ms, 5ms |

Every run passed, with every acknowledged add present after the kill
and restart. Run 1 reproduced the pauses, larger than the sweep's: two
bursts of 24 held adds, from 06:00:08.4 to 06:00:10.7 (up to 2,341ms)
and from 06:00:15.2 to 06:00:23.1 (up to 7,930ms), 53s and 60s after the
manager started, again as the recovered population's dependents became
ready ([rev1/asl1/](phase2-gate-2g6/rev1/asl1/): the mode's output, the
manager's log, the watcher's log, `slow-adds.txt` and the per-add logs).

**What held the adds: a wal fdatasync on NFS that took up to 7.9s.**
The manager logs a "db writer" line each minute. In run 1 the log
writer's `maxSync`, the longest single fdatasync of the wal file on
`/nfs/hgi`, was 2.37s for the minute to 06:00:15 and 7.91s for the
minute to 06:01:15, and the "add wait" line, how long adds waited for
their records to be durable, had max 2.30s and 7.88s: the adders' two
bursts. Run 23 had `maxSync` 2.09s and add wait max 2.09s in the minute
of its bursts. In every other run `maxSync` stayed at or under 70ms. An add is acknowledged only once its records are
durable, the property this mode exists to gate, so one stalled
fdatasync holds every add in flight, which is what "all 24 adders held
at once" was.

**The stall was in `/nfs/hgi`, not in the manager or the host.** Run
23 ([rev1/asl23/](phase2-gate-2g6/rev1/asl23/)) caught one with every
watcher running. Its adds were held in bursts from 08:00:27 to
08:00:59 (107 over 500ms, max 2,154ms), 12s to 44s after the restarted
manager started, as the sweep's last two were 20s and 23s after its
restart. Over the same seconds:

- the independent fsync probe on `/nfs/hgi`, in a directory the
  manager never touches, took 1,152ms, 1,752ms, 878ms, 1,321ms,
  1,470ms, 2,055ms and 2,985ms, all but the last starting within a
  second of a burst, where it never took over 162ms in the other runs;
- the same probe on `/nfs/users` never took over 50ms (59ms at most in
  any run);
- the `/proc` watcher, which touches no NFS path, never missed a
  1-second heartbeat, so the host did not stall;
- the first held `wr add` clients were themselves in uninterruptible
  sleep in `rpc_wait_bit_killable`, a kernel NFS RPC wait, not waiting
  on the manager's socket;
- the manager's goroutine dumps (`goroutines/`, with a summary of each)
  show, at 08:00:59, 23 add handlers in `logWrite.wait` under
  `storeNewJobsGuarded`, the wal writer in its fdatasync syscall and the
  folder in its segment commit's syscall.

Run 1's single-process watcher shows the same: a separate process that
touched `/nfs/hgi` but not the manager logged nothing from 06:00:07.94
to 06:00:10.74 and from 06:00:14.83 to 06:00:23.07, resuming within
10ms of the held adds' return, and its create-and-delete of a file took
390ms just before and up to 890ms just after. In both runs the manager
was writing little: the wal grew about 200KB each half second, the open
history segment a few KB a second, no checkpoint was written, and each
run's first backup tick, which copied 470MB of history to the backup on
the same filesystem, held nothing.

The hypotheses the review named:

- **First backup tick after the restart:** ruled out. Run 1's pauses
  came before the restart; the first tick of every run (the 470MB one)
  held nothing; run 1's second tick, due at 06:00:19, began inside the
  06:00:15 pause and took 4s where later ticks took under 0.5s, so the
  stall slowed it; and run 23's post-restart pauses ran from 08:00:27 to
  08:00:59 around a tick at 08:00:46 that shipped 900KB.
- **Checkpoint:** none was written during any run (the only `.ckpt` is
  the conversion's).
- **Fold:** in the stalled minutes the folder's line shows `maxHold` of
  7.17s (run 1) and 2.58s (run 23) with `maxLock` 0, and the dumps show
  it waiting in its own fsync: it waited on the same stall and held no
  lock that adds need.

  Note added 2026-12-10: the folder recorded every transaction with its
  lock wait starting when its body began, so `maxLock` was always 0 by
  construction and says nothing about locking. The dumps alone support
  the conclusion that the fold held no lock adds need. The field has
  since been removed from the line.
- **Dependents becoming ready:** run 1's pauses and the sweep's first
  fell in that phase, but the phase passed without a pause in the other
  28 runs, and the sweep's last two and run 23's came after the
  restart, when nothing was becoming ready.

No product defect was found: adds wait on durability, as they must, the
stalls were in `/nfs/hgi` and held processes that never reach the
manager, and every add met the 10s bound. What this does not settle is
whether the final store's I/O makes `/nfs/hgi` stalls likelier than
phase 1's did: three of 32 runs on the final store (the sweep's,
run 1 and run 23) had one, against none in 1g.6's seven, which is too
few to compare, and the filer is shared and 96% full. That is recorded
in [incidentals.md](../phases/incidentals.md) with a repro plan.

## crash-recovery

Each run below passed with `PASS: re-sent archive accepted (complete=1),
command ran exactly once`, and killed the manager only once it reported
the command's pid on a host where the run's LSF job was in RUN:

| run | kill at | host, LSF job | marker at kill | log |
| --- | --- | --- | --- | --- |
| sweep s1 | t+6s | node-14-10, 218510 | 0 | [s1/37-crash-recovery.out](phase2-gate-2g6/s1/37-crash-recovery.out) |
| r1 1 | t+4s | node-13-15, 230528 | 0 | [r1/01-crash-recovery-1.out](phase2-gate-2g6/r1/01-crash-recovery-1.out) |
| r1 2 | t+63s | node-13-28, 230661 | 1 | [r1/01-crash-recovery-2.out](phase2-gate-2g6/r1/01-crash-recovery-2.out) |
| r1 3 | t+64s | node-14-08, 230774 | 1 | [r1/01-crash-recovery-3.out](phase2-gate-2g6/r1/01-crash-recovery-3.out) |

A `marker=0` kill is one where the manager already had the command's pid
but the marker file, on NFS, did not yet show the command's line; 1g.6's
rev3fix had one at t+4s. After each restart the marker held one line. With
`WRDEV_CR_START_WAIT=1` the mode exited 1, `FAIL (NOT MEASURED)`, as the
manager had not reported the command started within 1s
([r1/02-crash-recovery-nowait.out](phase2-gate-2g6/r1/02-crash-recovery-nowait.out)),
as in 1g.6.

## Not in the sweep

`developers/soak/sweep.sh` does not list the four speed scenarios that
`bc4058ae` put back in `wrdev.sh` (add-storm, archive-rate,
archive-ceiling, archive-capacity), so a sweep no longer runs every
`wrdev.sh` scenario, as 1g.6's did. This item ran them separately
(above).
Recorded as a new entry in [incidentals.md](../phases/incidentals.md),
not fixed here.

## prodsim

Two hours at scale 1 on LSF with no restarts
([prodsim/report.txt](phase2-gate-2g6/prodsim/report.txt), with
[samples.tsv](phase2-gate-2g6/prodsim/samples.tsv)). No call was slow
(none reached the 2m client timeout). The only errors are the three ops
that fail by design, as in 1g.6 and the 6fcbf4ed release sweep:
`operator/kill_fofn` and `operator/retry_portal` (exit 1, nothing to act
on) and `wrstatui/add_0` (an empty add, bad request). The slowest calls
other than `submit_and_wait` (slow by design) were one
`status/manager_status` of 6,009ms, one `web*/ws_details_first` of
5,867ms and one `status/status_counts` of 2,017ms; their p95s were 36ms,
985ms and 55ms. Peak manager RSS was 1,997MB against 1g.6's 2,272MB, and
peak heap in use 993MB against 1,129MB; `db_mb` now reads the store
(peak 67MB, 57MB at the end), where 1g.6 read 0.

This run had two of prodsim's 40,000-job submission bursts, at t=0 and
t=2,349s (about 39m), where 1g.6's had three. The report's second-half
slopes are negative (RSS -733MB/h, heap in use -480MB/h, goroutines
-114/h), and RSS ended at 302MB.

### Latency against 1g.6

Against 1g.6's 2h run
([phase1-gate-1g6/s1/prodsim-report.txt](phase1-gate-1g6/s1/prodsim-report.txt)),
most ops' p50 and p95 are within a few ms, and each run has a few
single-call maxima the other lacks (1g.6: `ibserver/add_put` 1,624ms,
`status/status_fofn_z` 590ms; here: `status/status_counts` 2,017ms
against 756ms, with p95 55ms against 54ms). Both have one
`status/manager_status` of about 6s (6,009ms and 6,127ms). One op is
consistently slower:

| op | run | p50 | p95 | max | q1 p95 | q4 p95 |
| --- | --- | --- | --- | --- | --- | --- |
| `web*/ws_details_first` | 1g.6 | 0 | 370 | 1,916 | 125 | 1,759 |
| `web*/ws_details_first` | 2g.6 | 0 | 985 | 5,867 | 73 | 2,646 |
| `status/status_portal_summary` | 1g.6 | 422 | 564 | 745 | | 684 |
| `status/status_portal_summary` | 2g.6 | 137 | 174 | 204 | | 183 |

`ws_details_first` is the status page's first reply to a details
request. prodsim's web actor sends 5% of them as a search
(`developers/prodsim/web.go`, `wsSearchChance`): a rep-group prefix with
no state and no limit, which the server answers with every matching
job, complete ones included, fully decoded (`getJobsByRepGroup`, then
`retrieveCompleteJobsByRepGroup` for each group). With about 245
requests, the p95 and max are those searches, and they grow with the
history, hence q4 above q1. The calls' own log (`calls.tsv`) went with
the work directory, so single calls cannot be lined up with events, and
the 2,017ms `status_counts` and the 5,867ms details maxima cannot be
tied to finding 3's NFS stalls or to the bursts.

**A benchmark shows the full-decode path is slower on the final
store.** No benchmark covered it: `BenchmarkRepGroupStatusDetails`
(2g.4's speed gate) times the summary path, which is faster on this
tree (at 1,000 jobs, 0.76ms against develop's 3.36ms in 2g.4's runs,
and 0.74ms against phase 1's 3.45ms here, medians of six interleaved
rounds against `8b7ccade`;
[rev1/details-ab/](phase2-gate-2g6/rev1/details-ab/)). A copy of it whose
loop calls `retrieveCompleteJobsByRepGroup` instead
([rev1/details-ab-mkbench.py](phase2-gate-2g6/rev1/details-ab-mkbench.py),
added only to scratch exports of each tree, with the history folded
into a segment on this tree as prodsim's is), run six rounds
interleaved on `d1a4b6d7` (develop, bbolt), `8b7ccade` (phase 1) and
`4951d06a` ([rev1/details-ab-full.sh](phase2-gate-2g6/rev1/details-ab-full.sh)),
gave these medians of the time to return a rep group's complete jobs,
20KB commands each:

| complete jobs | `d1a4b6d7` | `8b7ccade` | `4951d06a` | against `d1a4b6d7` |
| --- | --- | --- | --- | --- |
| 1,000 | 14.8ms | 13.7ms | 19.9ms | +34% |
| 10,000 | 158ms | 116ms | 226ms | +43% |

Every round was in the same order (`4951d06a` slowest in all six, at
both sizes). In a CPU profile of `4951d06a` at 10,000
([head-full-10000-cpu-top.txt](phase2-gate-2g6/rev1/details-ab/head-full-10000-cpu-top.txt)),
46% of the retrieval is zstd decompression of the segment's blocks
(`wal.decompress`) and most of the rest is reading and copying records
(`histIndex.eachBlockRecord`, `slices.Clone`). That is a real slowdown
on a user-facing path that no gate measures, beyond the 10% the speed
gate allows, and it matches the direction of `ws_details_first`'s p95.
It is reported for routing through bugfix, so item 2g.6 is not marked
implemented until it is resolved.

### RSS above the heap in use

1g.6 left open why RSS stayed about 0.9GB above the heap in use after a
burst ([incidentals.md](../phases/incidentals.md)): heap the runtime holds
idle, or file-backed pages such as the mmap of `history.bolt`. This run
sampled the manager every 2 minutes for both
([rss-sampler.sh](phase2-gate-2g6/prodsim/rss-sampler.sh),
[prodsim-rss-split.tsv](phase2-gate-2g6/prodsim/prodsim-rss-split.tsv)):
`/proc/<pid>/smaps_rollup`, and `HeapInuse`, `HeapIdle`, `HeapReleased`
and `Sys` from the manager's pprof heap endpoint. It is idle heap:

- File-backed memory (`Pss_File`) was 22MB in every sample; RSS was
  `Anonymous` plus that.
- RSS above `HeapInuse` matched `HeapIdle` less `HeapReleased`, the
  idle heap not yet returned to the OS. At 04:18:54, after the second
  burst: RSS 1,091MB, in use 548MB, idle 1,420MB, released 969MB (548 +
  451 = 999MB, the rest runtime overhead).
- The runtime returned it over time: from 03:42 to 04:04, between the
  two bursts, RSS was 167MB to 212MB (in use 60MB to 110MB); after the
  second burst it peaked at 1,209MB (04:12) and was 270MB to 340MB in
  the last 8 minutes. In 1g.6, RSS stayed flat between bursts.

The incidental is closed with these figures.

## Cleanup

Every mode's cleanup ran. After the last run no process ran a `wr` from
the work directory and LSF listed no job of the user's (`bjobs`: "No
unfinished job found"). No `db.bolt-pre-*` or `db_bk*` was left in any
root: the big-fixture modes' conversions keep the bbolt original beside
the store, and their cleanups removed it, as 1g.6's `rm -f` fix intended.
The work directory was deleted at 05:40, after the last run; the evidence
kept is in [phase2-gate-2g6/](phase2-gate-2g6/), with web and client
tokens redacted.

Review round 1's runs (05:49 to 08:37) used `customdb/2g6fix/` on
`/nfs/hgi` (930MB at the end) and one probe directory under the
repository's `.tmp/agent/`. After the last run no process ran a `wr`
from it and LSF listed no job of the user's; both directories were
deleted at 08:38. Their evidence is in
[phase2-gate-2g6/rev1/](phase2-gate-2g6/rev1/), with tokens redacted.
