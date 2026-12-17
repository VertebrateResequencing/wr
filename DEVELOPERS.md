# DEVELOPERS.md — working safely on wr's reliability-critical paths

Distilled from the `.docs/reliable`, `.docs/reliable2`, and
`.docs/reliable2/phase2` investigations so you do **not** have to re-read that
whole history to know what to (not) do. Read this before changing job
scheduling, the RPC server, the status web feed, or the LSF scheduler.

> This file and the `developers/` directory are **developer tooling and
> guidance, not part of the shipped binary**. `developers/` holds scripts,
> the Go commands `developers/prodsim` and `developers/speedjudge`, and the Go
> soak helpers (`developers/soak/*/`). `make lint` lints them and
> `go build ./...` compiles them; `make test` and `make race` run the tests of
> prodsim, speedjudge and the soak helpers `soak/bsubpack` and `soak/dbstart`.

Helper: `developers/wrdev.sh` (run `developers/wrdev.sh help`). It encodes the
safe-testing rules below so you don't have to remember them.

Gates: `make test`, `make race` and `make lint` run in CI. `make speed` does
not, but a change to a hot path must pass it before its PR is opened or merged
(see §5). `make lint` lints the code behind every build tag the tests use
(`reliability`, `reliability_repro` and `race` as well as `netgo`), so the
reliability tests must lint clean though no gate runs them; see its comment in
the `Makefile`.

Open work: `.docs/delivery-queue.md` lists the branches in delivery and the
known bugs deferred from earlier work, each with what was found and the next
step. Check it before starting on an area, and add to it any bug you find but
do not fix.

---

## 1. The critical path — keep jobs running

The one thing that must never regress: a submitted command reaches a runner,
runs once, and its outcome is recorded. That flow is:

```
add → ready → (scheduler launches a runner) → Reserve → Started →
      Touch…Touch → Archive (success) | Release/Bury (failure)
```

Everything else (the web UI, status counts, scheduler-group accounting, metrics)
is **secondary**. If a change trades reliability of this flow for anything else,
it is wrong. Two invariants underpin it and must stay intact:

- **The background recovery window** (`recoverInBackground` / `isRecovering` /
  `ErrRecovering` / `rescheduleReadyAfterRecovery`; `recoversIntoRun`). On
  restart, still-owned running jobs are recovered into Run so a re-sent archive
  is accepted. This is what makes "give up on `ErrBadJob`" safe.
- **`ClientRetryTime` = 24h** and the client give-up set = exactly
  `ErrBadJob`/`ErrBadRequest`. Connection errors and `ErrRecovering` must keep
  retrying (crash recovery); only a live manager's authoritative "gone"
  (`ErrBadJob`) makes a runner give up.

---

## 2. Hard rules — anti-patterns that caused real outages

Each of these was a real, diagnosed failure. Do not reintroduce them.

1. **Never hold a lock across a slow/external call.** Holding a per-`sgroup`
   write lock across `scheduleRunners`→`bsub` deadlocked the whole manager at
   scale (archive handlers blocked on that lock while the scheduling callback
   waited for `psgmutex`). Rule: snapshot/`clone` what you need, release the
   lock, *then* call `bsub`/`bjobs`/`bkill`/`os/exec` or a client
   `conn.WriteJSON`. The same applies to `queue.mutex` — never held across a
   client write.

2. **No server-wide exclusive lock on the per-transition hot path.** An
   unconditional exclusive `mu.Lock()` per state transition (the old
   `repGroupCounts.applyTransitions`) serialised dispatch and tanked
   throughput. The transition path may take a shared `RLock` + a per-member
   mutex + a fast non-blocking enqueue — nothing server-wide-exclusive. Keep the
   `hasAnyClientSubscriptions()` zero-subscriber early-out; deliver to clients
   *after* releasing the lock.

3. **Never drop a non-idempotent message.** The status web feed sends
   `jstateCount` *deltas* (from→to increments). Dropping one (a 1-slot buffer
   overflow) permanently under-counts and freezes the bar. Idempotent full-set
   feeds (bad-server, scheduler-issue) may drop-on-overflow because the next set
   corrects it; **delta feeds must never drop** (use a never-drop queue). If you
   add a new feed, decide idempotent-vs-delta first.

4. **Never re-reserve a job on a `StartTime` proxy.** A reserved-but-not-yet-
   started job whose TTR expires must be parked and only requeued after its
   runner is *confirmed dead* (host+pid recorded at `Reserve`, confirmed via the
   scheduler). Blindly requeueing on `StartTime.IsZero()` double-reserves jobs
   under load (one command runs on two runners → wasted work + `jarchive: bad
   job` / `jrelease: not running` churn). Old clients (pid 0) must park, never
   blind-requeue.

5. **Never `bkill` an LSF array element wr has handed a reservation to.** wr
   over-submits runners then kills the excess; killing a element that just
   reserved+started a job orphans it. Track reserved elements
   (`LSB_JOBID[LSB_JOBINDEX]` == `killableID`) and skip them, robust to `bjobs`
   status lag.

6. **Never cold-scan completed-job history on startup, or on a control path.**
   Seeding any in-memory structure by scanning all historical completed jobs made
   restarts take minutes on a real DB. Startup time must not scale with
   completed-job count (there is an absolute-responsiveness test guarding this).
   The same applies to any **control** path: `wr resume -i <rg> -z` used to scan
   and decode every matching RepGroup's whole archived history, so it timed out
   and took the manager's heap from 0.35GB to 12.1GB. Fetching complete jobs must
   be an explicit ask (`repGroupOptions.IncludeComplete`), and a command that can
   only act on live jobs must say so with a state filter (`JobStateIncomplete` /
   `JobStateDeletable`) rather than asking for every state. When only a *fact*
   about the history is needed, ask an index for it: "has this RepGroup ever
   completed anything?" is one lookup in the store's in-memory history index
   (`logStore.repGroupHasHistory`), not a scan.

7. **Cap what you hand external tools.** An uncapped `bsub -J name[1-N]` for a
   huge same-requirements batch hangs LSF for minutes with no error. Cap+chunk
   array sizes and put a timeout on the `bsub` exec; back off (don't retry an
   identical failing submit forever).

8. **Reuse the house primitives.** For retry/backoff use
   `github.com/VertebrateResequencing/wr/backoff` (+ `backoff/time`,
   `backoff/mock`), not a hand-rolled loop. Do **not** re-add
   `github.com/grafov/bcast` — it was removed; if you ever do, it must be
   `replace`-pinned to commit `e9affb593f6c` or status web updates break.

9. **Adding concurrency exposes latent bugs.** Going from one RPC reader to N
   concurrent `RecvMsg` readers surfaced a pre-existing scheduler deadlock and a
   reconnect duplicate-resync. Concurrency changes need `-race` **and** a
   real-scale run (see §4); Tier-A tests alone are insufficient.

10. **Internal-only means internal-only.** Reliability/perf fixes must not
    change user-facing behaviour. The web status counts were once allowed to
    revert to v0.36.5 flicker/overcount quality as a deliberate tradeoff; that
    flicker has since been fixed **purely client-side** (an order-independent
    occupancy reconciliation in `jobqueue/static/js/wr/websocket-handler.js`),
    with **no** server change — so the reliability constraints here (no
    server-side counter, no hot-path lock, no startup scan) are untouched while
    the displayed counts are exact again. See `.docs/flicker/` and
    `.docs/reliable2/` "speedups internal-only". Do not "fix" this on the server
    (that is what rules 2 and 6 forbid).

---

## 3. Safe testing on the farm — never disrupt production

Real-LSF validation ("Tier B") is required before merging reliability changes;
in-process tests have repeatedly passed while real LSF failed. Do it safely:

- **Never touch production.** Other managers run as `--deployment production`
  with `wrp_*` LSF jobs. Do not stop them, and **never** `bkill -J 'wrp_*'`.
  Always verify a PID's cmdline (deployment + your isolated managerdir + not a
  production PID) before `kill`.
- **Use an isolated deployment**: your own config dir, your own ports, your own
  managerdir, and job names of your own (`WR_JOBNAME_TOKEN=<token>` gives
  `wrd<token>_*` and `wrp<token>_*`) — `developers/wrdev.sh` sets this up, with
  a token unique to the host and its `$WRDEV_ROOT` (`wrdev.sh job-token dev`). Force jobs to an appropriate queue and expect fair-share to cap
  concurrency; be a good farm citizen.
- **`wr manager stop` hangs under load.** Tear down by killing the *verified*
  dev PID (`kill -9 $(cat <managerdir>/pid)` after confirming it is your dev
  binary), then bkill only your own manager's jobs, `bkill -J
  'wrd<token>_*' 0` for a token of letters and digits (stuck RUN array
  elements: `bkill -r <jobid>`); `wrdev.sh stop` does both. **Never** `bkill
  -J 'wrd_*'`: every untokened dev manager of yours, in any session, names its
  jobs that way.
- **Development ALWAYS wipes the DB on `wr manager start`** (`dontWipeDevDB` is
  test-only; there is no CLI/env switch — `WR_RELIABILITY_KEEPDB` does not
  exist). To test a **DB-preserving restart** (web-vs-CLI-after-restart,
  crash-recovery) use an **isolated production-mode** manager (own config file,
  own ports, own managerdir — never the real production one). Prod-mode runners
  are `wrp_*`, so clean them up **by the exact jobid you launched**, never a
  `wrp_*` pattern. `wrdev.sh prod-*` does this.
- **Build for LSF**: `CGO_ENABLED=1 go build -tags netgo -o <nfs-path>/wr .` —
  on NFS so exec nodes can run the runner.
- **Fast test suite**: unset ALL `OS_*` env vars
  (`unset $(compgen -v | grep '^OS_')`) or `make test`/`make race` take ~16 min
  and the OpenStack tests run. `-race` needs `CGO_ENABLED=1`.
- **Goroutine dumps** (for a stall/deadlock): the daemon's stderr goes to
  `/dev/null` and this farm blocks ptrace (no `strace`/`dlv`/`gdb` attach), so
  start the manager foreground (`manager start -f`, which also enables pprof),
  capture its output to a file, reproduce, then `kill -3 <pid>` (SIGQUIT) to
  dump all goroutine stacks to that file. Look for many `sync.RWMutex.RLock`
  waiters + one `Lock` waiter (a lock cycle), or goroutines stuck in `os/exec`
  (`bsub`/`bjobs`) while holding a lock.

---

## 4. Reproducing each class of issue

`developers/wrdev.sh` automates the common ones. What to run and what to look
for:

| Symptom | Reproduce | Look for |
|---|---|---|
| **Completion churn / double-reservation** (`jarchive: bad job`, `jrelease: not running`) | `wrdev.sh churn` — thousands of fast `true`/`false` jobs across many memory groups on LSF | near-zero bad-job/not-running; each command runs once; ~100% forward progress |
| **Control-RPC unresponsiveness** (`wr status`/`limit`/`suspend` time out) | during `wrdev.sh churn`, time control RPCs (the monitor does this) | RPCs stay in low-ms, never the 60s client timeout, while the fleet churns |
| **Web-vs-CLI count divergence** | `wrdev.sh probe` (wsprobe on `/status_ws`) vs `wr status -i <rg> -o counts` | web delta feed agrees with the CLI; no accumulating server-side counter to drift |
| **Web status flicker/freeze under a burst** | `wrdev.sh web-burst` — a large fast-completing batch + a **slow** wsprobe (a fast reader can't reproduce it) | the reconstructed web count converges to the true total; nothing dropped/frozen |
| **Web status flicker / transient overcount / connect-mid-burst divergence** | `wrdev.sh flicker-check` — a deterministic node harness driving the real `websocket-handler.js` with out-of-order + seed-race + rerun-cycle delta streams, plus the browser fixtures | reconstructed per-RepGroup and `+all+` counts stay coherent (no transient overcount, no dip) and converge exactly; the browser bar never collapses. Runs without a manager or LSF |
| **Deadlock / stall** (CLI fine, manager stops progressing) | reproduce at scale, then `wrdev.sh dump` | goroutine dump shows a lock cycle or a lock held across `bsub`/`bjobs` |
| **Crash-recovery** (a genuine success survives a restart) | `wrdev.sh crash-recovery` (prod-mode preserves the DB) | after restart within `retryTime`, the re-sent archive is accepted, `complete`, and the command ran **once** (marker file) |
| **Anything that only shows when every client runs at once, for hours** | `wrdev.sh prodsim` — the production-shaped soak (see `developers/README.md`) | `report.txt`: call latencies that grow from the first quarter to the last, errors, and manager RSS/heap/goroutines/fds that keep climbing |
| **Archived jobs kept in the heap** | `wrdev.sh retention-check` | forced-GC `HeapInuse` stays flat over rounds with nothing live |
| **Slow startup** | measure `Serve()` time with N completed-only jobs (see `jobqueue/reliable2_startup_test.go`) | startup does not scale with history size |

For churn/responsiveness the authoritative evidence is a **real-LSF** run; the
`//go:build reliability` in-process scale test under-reproduces (it uses
`os.Getpid()` live processes) — never rely on it alone.

---

## 5. Performance gate — `make speed`

`make speed` (`developers/speed.sh`) checks that the hot paths have not got
slower. It is **not** part of `make test`, `make race` or CI: it needs a quiet
host and about 30 minutes, and its numbers depend on that host.

**When to run it.** Run it before you open a PR, and again before it merges if
the hot-path code changed since, when the change touches any of:

- add (`createJobs`), reserve, touch, start, release/bury or archive
- recovery or the scheduler/rac
- `queue/`
- the store's write paths (`jobqueue/store_*.go`, `jobqueue/wal/`)
- status queries

Summarise its verdict in the PR body: PASS or FAIL, the baseline it compared
against, and every row benchstat marks as changed. The PR body must explain
any regression the change accepts.

**What it measures.** For the tree under test and for a baseline, it runs:

- the hot-path Go benchmarks, 12 rounds each (two in each of 6 code
  layouts, below), interleaved so that drift in host load hits both trees
  alike:
  - `jobqueue`: `BenchmarkAddJobs`, `BenchmarkUpdateJobState`,
    `BenchmarkArchiveJobs`, `BenchmarkReadyBacklogSnapshot`,
    `BenchmarkBuildSchedulerGroupsBacklog`, `BenchmarkRACCycleCounted`,
    `BenchmarkRepGroupStatusDetails`, `BenchmarkRepGroupFullDetails`,
    `BenchmarkJobKey`, `BenchmarkModifyLiveJobsReverseLookup`,
    `BenchmarkJobCleanup*` and `BenchmarkAddDepGroupMember` (a baseline
    without a benchmark, such as an older release, just reports nothing
    for it, which is not a failure; the tree under test must report every
    figure the baseline does, below)
  - `queue`: `BenchmarkQueueLifecycle`
  - `limiter`: its benchmarks
- the local, farm-safe `wrdev.sh` scenarios `report-storm` and
  `dep-granularity-check`, recorded as benchmark lines.

benchstat compares the two trees. The gate fails when any time, allocation or
scenario figure gets more than 10% worse at p < 0.05, unless the row has its
own limit (below) and stays within it. It also fails when a scenario misses
its own thresholds on the tree under test, and when the baseline reports a
figure the tree under test does not: the judge prints a `MISSING` line for
it, so a renamed or dropped benchmark, or a harness that stopped reporting a
figure, cannot pass by omission. A figure dropped on purpose is listed as
retired in `developers/speedjudge/limits.go`, with its reason, and gets a
`NOTE` line instead. The one retired set is `d1a4b6d7`'s bbolt page, write
and transaction counts per job (`bolt_pages/job`, `bolt_writes/job`,
`bolt_txns/job`) from `BenchmarkAddJobs`, `BenchmarkUpdateJobState` and
`BenchmarkArchiveJobs`, which the log store (spec F5) has none of. For a
benchmark the window-aware rule judges (below), its window figures are not
checked for presence: the rule fails a criterion the tree under test does
not report, and its informational figures (`reserve-p99-us`,
`reserve-max-us`, `reserves/op`, `slow-reserve-p50-us` and the plain
`reserves-over-*` counts) never gate. A benchstat CSV that compares no
figure at all, such as an empty one, is a judge error, which fails the gate.
With about 30 comparisons per run, a lone benchmark can cross the line by
chance: confirm a failure with a re-run of just that one
(`SPEED_BENCH='^BenchmarkName$' SPEED_COUNT=18 make speed`) before acting on
it. The baseline defaults to the merge-base with `origin/develop`, built in a
temporary worktree.

**Rows with their own limit.** Speed only has to be fast enough (the
owner's rule, 2026-12-03): a CLI response under about 100ms is not
noticeable to a human, and job-execution paths must not stall or error at
scale. Between internal rounds, though, the code must not regress on its own
past speeds. So a row whose slowdown against an old base was accepted on
purpose gets a limit in `developers/speedjudge/limits.go`. It passes if it
passes the 10% rule, or if it stays within that limit. The judge prints an
`ACCEPTED` line for each such row, with its ratio to base and its median,
and `speed.sh` lists them in the verdict. Name them in the PR body like any
changed row. Every other row, and every other figure of these rows, keeps
the 10% rule. There is one limit, for `BenchmarkRepGroupFullDetails`' `cold`
rows (bugfix 261130 item 15):

- `sec/op` passes if it is at most 1.75 times base's and its median is at
  most 5ms per query. Round 4 measured 1.47 and 1.40 times `d1a4b6d7`'s
  (1.07ms against 0.73ms, and 2.33ms against 1.66ms, per 100 jobs). So a
  further slowdown of up to 19% (the 1,400-byte row) or 25% (the 20KB row)
  over round 4 still passes; one past that fails.
- `B/op` passes if it is at most 3.5 times base's. Round 4 measured 2.62
  and 3.23 times. B/op is what one read allocates, mostly the blocks it
  decompresses, so it grows with the number of blocks a read touches. The
  64MiB history block cache bounds only what is kept after a read, not what
  a read allocates; this 3.5 times limit is what bounds B/op.

A cold read decompresses every history block holding one of the rep group's
records, most of them other groups' records. bbolt read its mmap without
decompressing. That costs 0.34 to 0.66ms more per 100 jobs, far below
perception, while warm reads are 53 to 55% faster than bbolt's and keep the
10% rule. The judge's tests replay round 4's run (`testdata/item15-r4`,
which now passes) and derived cases that must fail: cold reads 30% and 100%
slower than round 4's, warm reads 15% slower than base's, cold B/op 40%
higher, and a cold median over 5ms (`testdata/coldreads.py` writes them).

**Code layouts.** A benchmark's speed can depend on where the linker places
the test binary's code. `BenchmarkReadyBacklogSnapshot` read 7 to 11% slower
after a commit that changed only test code: its product functions compiled to
the same instructions, and adding one to four empty Test functions to the
package lowered it from +8.67% against the baseline to between -1.4% and
+6.86%. Each binary's speed is stable from round to round, so more rounds of
one binary cannot average the placement out (bugfix 261119 item I). So
`speed.sh` builds every benchmarked package in `SPEED_LAYOUTS` layouts
(default 6): layout 0 is the tree as it is, and layout k adds k empty Test
functions in a generated `aaa_speed_layout_test.go`, which sorts before the
package's own test files and so moves all of their code, and the closures and
other code laid out after it. The product's top-level functions compile
before the test files and do not move, so noise from where product code lands
is not averaged out. `developers/speedlayout.sh` writes that file and a
`go build -overlay` file under the run directory, so neither tree is written
to. Round i runs both trees in layout (i-1) mod `SPEED_LAYOUTS`, and
benchstat compares the pooled rounds, so each tree's figure averages over the
same placements. Keep `SPEED_COUNT` a multiple of `SPEED_LAYOUTS`. A layout
costs one more build per package and tree (about 13s for jobqueue).

The layouts widen each tree's spread, so the default rounds rose from 6 to
12. Measured on `BenchmarkReadyBacklogSnapshot` (d1a4b6d7 against
8d82da66, 36 rounds of each, 6 per layout), each tree's six layouts spanned
about 15% (base -5.8% to +9.5%, head -6.7% to +10.1% of base's median), so
one layout alone compared the trees at anything from -12.5% to +10.2%,
while the pooled rounds read -1.3% (p=0.810). Resampling those rounds into
gates, with head's rounds scaled to model a slowdown: with one fixed layout,
as before, an unchanged head failed in 0 to 25% of draws depending on the
layout (none in four of the six), and a head scaled 15% slower failed in
72% (the layout drawn at random); with 6 layouts, an unchanged head never
failed, and a head scaled 15% slower failed in 77% at 6 rounds and 87% at
12. On the host itself, a head given an injected slowdown (a loop in
`memoisedSchedulerGroupSnapshot`) measured about 10 to 16% slower than its
own tree, varying by run (+15.64% and +9.59%). Against d1a4b6d7 it passed
all three 6-round runs and failed 5 of 6 12-round runs (+13.06%, +10.94%,
+10.09%, +12.94% and +12.40%; the pass read +7.87%). Expect a miss when a
run measures the slowdown under or near the 10% threshold.

Knobs:

- `SPEED_BASE=<ref>` picks another baseline, and `SPEED_BASE=none` skips the
  comparison.
- `SPEED_THRESHOLD` and `SPEED_COUNT` change the threshold and the number of
  rounds, and `SPEED_LAYOUTS` the number of code layouts (above).
- `SPEED_DIR` moves the work directory (default
  `${TMPDIR:-/tmp}/wr-speed-$USER`).

The header of `developers/speed.sh` lists the rest. Every run keeps its raw
results, `benchstat.txt` and the verdict's `judgement.txt` under
`$SPEED_DIR/run-<epoch>/`. `developers/speedjudge` reads benchstat's two
CSVs (below) and makes the verdict; its tests (part of `make test`) replay
recorded runs, 1g.4's among them, and the synthetic cases
`testdata/synthetic.py` and `testdata/coldreads.py` write.

**Benchmarks under reserve load.** jobqueue's `BenchmarkKickUnderReserveLoad`,
`BenchmarkResumeUnderReserveLoad`, `BenchmarkSuspendUnderReserveLoad` and
`BenchmarkAddManyUnderReserveLoad` time a background operation while 8
goroutines reserve from the same queue. They are not in the default set: add
them with `SPEED_BENCH` (12 rounds of both trees take about 3 hours). A raw
tail percentile (p99, max) of the reserves taken during the operation
misjudges them: a faster operation has a shorter window, which holds fewer
reserves, so the same few slow ones make a larger share and the percentile
rises with no reserve worse off. So when both trees report the window figures
below, the gate judges such a benchmark by them instead. It regresses only if
one of them is more than 10% worse at p < 0.05 (the same threshold and alpha
as every other figure):

- (a) `sec/op`: how long the operation took.
- (b) `slow-reserves/op`: how many reserves took over 1ms, per operation. 1ms
  is Go's mutex starvation threshold, the point past which a waiter is being
  kept from the lock, not queuing behind the other reservers. In 1g.4, an add
  twice as fast as base's still delayed as many reserves past it per add.
- (c) `max-qlock-us`: the longest wait of a paced reader of the queue's lock
  during the operation, averaged per operation. A reader waits only for the
  hold under way, so this approximates the longest hold the reader saw: it
  can fall short by up to the reader's period, or miss a short hold, and it
  adds the reader's own scheduling delay. It is close for an add's hold of
  about 15ms; for the per-item holds of kick, resume and suspend (a few
  microseconds) it mostly measures that delay.
- (d) how long the delayed reserves wait, by 19 figures per operation:
  - `slow-reserve-wait-us/op`: the total latency of the reserves counted in
    (b). At an equal count it rises when they wait longer. It is count times
    mean, so when (b) falls to 1/k of base's, each remaining reserve can wait
    up to k times as long before the total rises.
  - `reserves-over-<T>ms/op`, for T of 1.25, 1.5, 2, 2.5, 3, 4, 5, 6, 8, 10,
    12, 16, 20, 24, 32, 40, 48 and 64: how many reserves took over T ms.
    Removing a reserve cannot raise these and lengthening one can only raise
    them, so they fail a head whose few remaining slow reserves wait past a
    threshold more often than base's, which the total can miss. A rise from
    0 fails like any other, at p < 0.05.

  Each count compares head's reserves over 1.1T with base's over T. The
  harness also reports `reserves-over-<T>ms-tol/op`, the count over 1.1T;
  `speed.sh` gives head's those plain names in `head-tol.txt` and runs
  benchstat on it against `base.txt` a second time (`benchstat-tol.csv`),
  and the judge takes the counts from that run. Without the tolerance, a
  count amplifies a small change in waits clustered just under its
  threshold: an add's hold of 15 to 17ms delays reserves just under and
  just over 16ms, and a hold 5% longer nearly doubles the count over 16ms
  (+76% in the judge's `addmany-hold-5pc-longer` case) while (c) and the
  total rise 5%. With it, a head whose every wait is at most 10% longer than
  base's has no more reserves over 1.1T than base has over T, so a slowdown
  within the gate's 10% cannot fail a count (`addmany-hold-5pc-longer` and
  `addmany-hold-9pc-longer` pass; `addmany-hold-15pc-longer` fails).

  What (d) still lets through:
  - A wait that lengthens without passing 1.1 times the next threshold up,
    while its count per operation stays within 10% of base's count over the
    threshold below and the total falls. The thresholds are 1.2 to 1.33
    times apart, so base's waits just over one threshold can become waits
    just under 1.1 times the next: from just over 1ms ((b)'s threshold) to
    just under 1.375ms, 1.375 times as long; from just over 1.25, 2.5, 5,
    10, 20 or 40ms, 1.32 times; from just over 2, 4, 8, 16 or 32ms, 1.375
    times; from just over 1.5, 3, 6, 12, 24 or 48ms, 1.47 times (such as a
    few 4.3ms waits per operation where base's were just over 3ms). Past
    64ms the counts set no bound and only the total sees a longer wait.
    The judge's tests include the review's adversarial heads, and their
    verdicts are in the bugfix 261119 item D record.
  - Sparse long stalls. A stall that comes once in several operations gives
    a count such as 0.1 per operation in a few rounds and 0 in the rest, and
    6 rounds rarely make that significant (0 to 0.1 per operation gave
    p = 0.470 in the judge's 6-round test fixtures), so a new rare long
    stall can pass. `make speed` now defaults to 12 rounds, which gives the
    counts more power, but such a stall can still pass.
  - Stalls that arrive at a constant rate, such as background work. Every
    figure is per operation, so a head whose operation is twice as fast
    spans half as many of them; a head that halves the operation and doubles
    their rate looks unchanged. A fixed-length observation window per
    operation would close this.
  - A reserve still waiting when the operation ends. The harness drops
    reserves that return after it closes the window, so a reserve stalled
    across the operation's end is not counted at all.

  The slow reserves' median (`slow-reserve-p50-us`) was (d) until
  2026-11-23, and is now informational: a kick or resume that stopped
  holding the queue's lock per item removed nearly all of base's 1.1ms lock
  waits, so the few slow reserves left were the rarer, longer stalls base
  also had, and their median rose up to 48% while every (d) figure fell or
  stayed at 0 (bugfix 261119 item D).
- (e) `reserve-p50-us`: the median latency of every reserve taken during the
  operation. A median over thousands of reserves per operation, which a
  shorter window does not skew the way it skews the tail. It catches a
  slowdown of every reserve by less than 1ms, which (b) and (d) cannot see
  and (c) cannot tell from the probe's noise for per-item operations.

On an idle host, kick, resume and suspend delay almost no reserve past 1ms, so
(b) and (d) are mostly 0 on both trees, and (c) reads tens to hundreds of
microseconds. Load raises all three on both trees alike: on a loaded host,
1g.4's review measured 17 to 43 slow reserves per operation, of 1.2 to 3.5ms
at the median, and a `max-qlock-us` of 0.5 to 13ms.

A criterion whose figure either tree lacks fails, so a base given a harness
from before (d)'s figures fails (d) until it gets this tree's harness
(below). `reserve-p99-us`, `reserve-max-us`, `reserves/op` and
`slow-reserve-p50-us` are reported as informational; `B/op` and `allocs/op`
are judged as usual. The verdict prints a `WINDOW` block for each such
benchmark, naming any criterion that failed.

A base from before these figures reports none of them, so its under-load
benchmarks are judged by their raw figures, reserve percentiles included, and
the verdict notes it. To judge them by the window-aware rule, give that base
this tree's harness and pass it as a prepared tree. The harness's
`serveOnFreshPorts` also lets the base's under-load benchmarks and
`BenchmarkAddDepGroupMember` start their servers on fresh ports when another
process takes a manager port. `settleStore` is in
`jobqueue/store_settle_test.go`, which the harness does not include: a base
with a log store but without that file (its `settleStore` was in the
`dep_group_add_bench_test.go` the copy replaces) gets that file too, and a
base with no log store gets the stub, which does what `settleStore` does on
bbolt, nothing:

```bash
git archive <base-sha> | tar -x -C <dir>
cp jobqueue/kick_resume_bench_test.go <dir>/jobqueue/
cp jobqueue/dep_group_add_bench_test.go <dir>/jobqueue/
printf 'package jobqueue\n\nimport "testing"\n\nfunc settleStore(testing.TB, *Server) {}\n' \
  >"<dir>/jobqueue/settle_stub_test.go"
cp jobqueue/bigdb_copy_sync_test.go <dir>/jobqueue/
sed -i 's/wsfCopyFile(dbFile, work)/copyBigDBSynced(dbFile, work)/' \
  <dir>/jobqueue/reliable4_*_test.go
SPEED_BASE=<dir> make speed-full
```

The last two commands give a base from before spec F5 the big-DB scenarios'
synced copy (below). `speed.sh` applies them itself to a tree it builds from
a ref, but not to a prepared directory.

Two outcomes are stricter than the awk rule `speed.sh` used before
`speedjudge`. A figure that rises from 0 on base fails (at p < `SPEED_ALPHA`)
in any unit where higher is worse, where the awk rule skipped it because
benchstat writes `?` for its change. And a `SPEED_ALPHA` above 0.05 now flags
a row benchstat marks `~`, as `speedjudge` reads the p-value rather than
benchstat's verdict at its own alpha of 0.05.

`make speed-full` adds the in-process big-DB scenarios `add-storm`,
`archive-rate`, `archive-ceiling` and `archive-capacity`, which time adds and
archives against a production-sized history: adds/s and add latency at 700
clients through a real server, archives/s and archive latency at 660
archivers, the archive throughput ceiling from 20 to 1,143 archivers with
backups on, and the same 1,143 archivers at a 200ms think time instead of
2.3s. They need production-shaped bbolt fixtures (`SPEED_BIG_DB`, or
`WR_AS_DB`/`WR_ARCHRATE_DB`/`WR_AC_DB` for each one; `archive-capacity` uses
`archive-ceiling`'s); the speed gates used `prod.db`, `pristine10` and
`pristine6` from `/nfs/hgi/wr/sb10-bigdb/runstate-gate/fixtures/`. They take
about 37 minutes per round with a baseline. Run them as well for a change
to the store's add or archive path.

At their own think times every store keeps up with the load the first three
offer, so their rates cannot fall for a store that slows but still keeps up;
`archive-capacity` offers about 5,700 archives/s, so its rate, the only
figure it reports, falls once the store cannot absorb that.

The log store converts each copy into an aged history: the conversion seals
each history segment at a ten-thousandth of the fixture's size in records
(297KiB for `pristine6`), giving thousands of segments as a store some months
old has (production's gains about one an hour), where production's 256MiB limit
would give a handful and hide a cost that grows with the number of segments.
`WR_BIGDB_SEGMENT_KIB` sets another size, 0 for production's. The timed window
runs at production's limits.

The scenarios print latencies in whole ms, as a base from before customdb
2g.8 does, and the log store's also in us, as its archives take 1 to 2ms.
`speed.sh` compares two trees in the finest unit both print: in us between two
trees that print it, so a sub-ms slowdown shows and a 1 to 2ms step is not
+100%, and in whole ms against an older base.

Each scenario copies its fixture into the run directory. A tree from before
customdb spec F5 runs its own version of the test on the bbolt copy. A later
tree converts the copy to a log store first, as a manager's first start does,
and deletes the bbolt file the conversion keeps, all before the timed window
opens (customdb phase 2 gate item 2g.8). So the run directory needs room for
the copy and, on a bbolt base, its backup of the same size: about 10GB for
`prod.db`. benchstat compares the trees' figures as for any scenario; the
bbolt-only mechanism figures a base's `add-storm` also prints (write
transactions per add, goroutines parked in bbolt) are not compared.

Each copy goes through `copyBigDBSynced`
(`jobqueue/bigdb_copy_sync_test.go`), which writes it and the rest of that
filesystem's dirty data to disk before the window opens, and a log store
tree syncs again after converting. Before it did, writeback of the unsynced
4GB copy, and of the test binary `go test` had just linked into the same
`/tmp`, stalled one bolt commit for tens to hundreds of ms some seconds into
the window. `archive-rate`'s max-ms then read higher on the tree with the
larger test binary, with the archive path unchanged; with both synced, it read
9 to 35ms on both trees in windows without writeback from other processes on
the host, and up to 161ms in windows with it (bugfix 261119 item M). A base
without that file measures the writeback again, so it needs the file and the
call (the recipe above).

**What `make test` already guards.** Structural cost tests fail `make test`
outright, whatever the host's speed, for example:

- `TestLogStoreDependentsReadCost`: an add finds a dep group's waiters
  without reading more of the log for a larger group.
- `TestReliable4ControlPathCostDoesNotScaleWithHistory`: a suspend or resume
  decodes no history and costs the same on a 10x bigger history.
- `TestLogStoreRecoverMemory` and `TestHistKeyIndexMemory`: the heap that
  recovery and the history key index take stays under a fixed bound.
- `TestDepGranularityResolutionMemory`: the dependency keys recovery keeps
  grow with the dependencies declared, not with the size of the dep groups
  they name.

A change that alters a hot path's read, decode or allocation count should come
with a test like these. `make speed` is for the costs that can only be timed.

**Bigger changes.** A change to scheduling, the RPC server's concurrency or the
LSF scheduler also needs the real-LSF scenarios (§3, §4): `add-storm-lsf`,
`report-storm-lsf`, `limit-drain`, and the `prodsim` soak at production
concurrency. [`developers/soak/README.md`](developers/soak/README.md) says how
to run that soak with crashes and commit stalls injected, and how to check the
result for double runs.

---

## 6. The manager's database

The manager's database (the "store") is the design in
`.docs/customdb/spec.md`: an append-only, group-committed log of small typed
records for live jobs, the live state in memory, periodic checkpoints, and
completed jobs folded in the background into immutable, s2-compressed
history segments (zstd before 2026-12-03, still read). It replaced bbolt;
only the one-way converter (`jobqueue/store_convert.go`) still reads a bbolt
file.

**Code.** `jobqueue/wal/` frames, scans and group-commits the log and knows
nothing of jobs. In `jobqueue/`, `store.go` is the `store` interface the
server calls, `store_log.go` the log store and its in-memory indexes
(`store_log_changes.go` its change queue, `store_log_read.go` its batched
reads of live jobs, `store_log_claims.go` the claims and reviving keys that
order the writes of one key), `store_add.go` what an add of new jobs reports
and how it guards the dependents it read, `store_runstate.go` a job's run
state, the fields a reservation or start sets, recorded apart from its spec,
`store_limits.go` what storing a limit group does, `store_stats.go` the
periodic log lines of what the store's writes and their waits cost,
`store_records.go` and `store_flat.go` the records and their codec,
`store_recover.go`, `store_checkpoint.go`, `store_fold.go`, `store_seal.go`
and `store_segment.go` recovery, checkpoints and history
(`store_backlog.go` a checkpoint's fold backlog, `store_barriers.go` the
append barrier and readers' holds a checkpoint waits for, `store_files.go`
the in-memory lists of wal and checkpoint files,
`store_segment_builder.go` a segment's footer builder, `store_facets.go` the
facets of a segment's records that status queries and summaries read in
place of the records), `reqstat_cache.go` the learned requirements
(`reqstat_samples.go` turning finished jobs into samples and samples into
recommendations), `store_history*.go` the history queries
(`store_readahead.go` their read-ahead of record blocks), `store_open.go`
the lock, VERSION, IDENTITY and open order (`store_restore.go` the restore
from backup, `store_wipe.go` the development wipe, `store_content.go` which
files are a store's, `store_symlink.go` a symlinked db file,
`store_fsutil.go` durable renames and writes), `store_convert_progress.go`
a bbolt conversion's progress in the log and the `.upgrade` sidecar,
`store_backup*.go` the backups (`store_backup_parts.go` rebuilding wal files
from a backup's parts), `backup_stream.go` streaming `wr manager backup -p`
to the client in chunks, `store_record.go`, `store_replay.go` and
`store_record_digest.go` the record/replay harness (`store_record_learned.go`
how a replay checks learned-requirement reads), `store_compact.go`
`wr manager compact` and `store_export.go` the read-only API for tools such
as `developers/soak/dbstart`.

**On disk.** `managerdbfile` (default `db`) is a directory. `NNNNNNNN` is an
8-digit lower-case hex file number from one counter, starting at `00000001`;
a file spelling its number otherwise (upper case, a sign, more or fewer
digits), or numbered `00000000`, is not the store's, and an open keeps it, as
any other file wr did not write:

| Name | What |
| --- | --- |
| `VERSION` | the format, `wr-store 1` |
| `IDENTITY` | 32 random hex digits naming this store, by which a backup tick tells a backup made from another store's files |
| `NNNNNNNN.wal` | a log file; the writer rotates to a new one at each checkpoint, and when one reaches 256MiB (`walSegmentSize`) |
| `NNNNNNNN.ckpt` | a checkpoint of every live job, numbered by the first log file it does not hold; one is made every 5 minutes or 256MiB of log, and log files no checkpoint or backup needs are then deleted |
| `NNNNNNNN.hist` | a sealed history segment of completed jobs, sealed at 256MiB of records or after an hour |
| `NNNNNNNN.hist.tmp` | the open history segment, which recovery keeps |
| a regular file named as a store file plus `.tmp` (such as `VERSION.tmp` or `NNNNNNNN.ckpt.tmp`), or with a backup staging name (`backup-upload.tmp`, `backup-pre.tmp`, `backup.tmp`, `backup-check.tmp`) | output a crash cut short; an open deletes it |
| `backup-stage.tmp/` | the directory a backup tick downloads an S3 backup's files into, with the part files the download stages beside them; the tick removes it, and an open deletes one a crash left, with all in it. Only in the store's directory: a directory of that name in a backup is not wr's |
| any other `*.tmp` | not the store's; an open keeps it and names it in a warning |
| `lost+found/` | counts for nothing, so a directory holding only it, such as a new mount point, holds no store; wr never reads, writes or removes it, and a backup leaves it out. wr cannot replace a directory holding one: restoring it from backup, or putting back a teardown's `.sync`, fails saying wr could not remove it, leaving it in place |
| a directory, symbolic link or anything else not a regular file, under a name a store writes (any above or below, also followed by `.tmp`, a backup staging name, or `SOURCE`) but `backup-stage.tmp/` | not the store's; an open, compaction or read of the store refuses it, naming it, and changes nothing; the development wipe keeps a directory, naming it in a warning, and removes anything else (only a link, not its target) |
| any other subdirectory | not the store's, under a name no store writes; an open keeps it, warning of one named `.tmp` |
| `backup-cuts` | wal files recovery cut, which the next backup tick must match |
| `backup-merged` | a line `n m` (8-digit hex) for each sealed segment n `wr manager compact` merged away while a backup location was set, m being the segment it merged n into; the next backup tick deletes the backup's n only once it has shipped m, which the store must hold (and, as an extra guard, no line may name as merged away); a line without m proves nothing, so that n is kept; the tick deletes the file once it names nothing |

Beside the directory are `db.lock` (the `flock` every manager and
`wr manager compact` take first), `db.upgrade` (the startup progress
`wr manager start` and `wr manager status` read), `db.converting` while a
conversion builds a store, and `db.bolt-pre-<version>`, the bbolt file a
conversion kept for rollback. A restore leaves `db.restoring` (the store
it builds) and `db.corrupt` (the damaged db it set aside), which an open
puts back or removes; a cloud teardown leaves `db.sync`, the file an open
takes as `db` when there is none (a manager start also does so over an
empty file or a directory holding no store); only a regular file at
`db.sync` is wr's (an open refuses to put back anything else, and the
development wipe keeps a directory there and names it in a warning).
`managerdbbkfile` (default `db_bk`) is a
directory or S3 prefix holding `VERSION`, `IDENTITY`, the sealed segments,
one checkpoint and the log as parts named `NNNNNNNN.wal.<16-hex offset>`; a
tick every 30 seconds at most ships what changed. A tick that changed the
backup ends by putting a new random `backup-mark` there; each later tick
reads it after `IDENTITY`, and reads the whole backup again, as a first tick
does, when it is not the one the store last put, as when an older copy of
the backup was put back. Its content decides whether it is wr's (26 base32
characters and a newline), and it never makes a directory a store or a
backup on its own; a tick refuses a backup whose `backup-mark` is not wr's.
A restore never copies it into a store, and a store's directory never holds
one. In a directory backup, anything but a regular file at `backup-mark` or
`backup-mark.tmp`, as at any other name a backup writes, such as a
directory, empty or not, or a symbolic link, makes every tick and restore
refuse the backup, naming it and changing nothing. The development wipe
keeps anything but a regular file at those two mark names, naming it in a
warning; at any other name a backup writes, it keeps a directory, naming it
likewise, and removes anything else (only a link, not its target). A backup
directory holding nothing but `lost+found` (never read) and empty
subdirectories, as a new mount point or a directory made for it does, is a
new backup: an open restores nothing from it, the first tick makes the
backup there, and both leave those subdirectories in place. A
`managerdbfile` directory holding only `lost+found` likewise holds no store,
and an open with no backup or `.sync` makes the store in it, but wr cannot
replace the directory, as the table above says. `wr manager backup -p`
writes a tar of `VERSION`, a checkpoint, the segments and the log, which a
manager started with that file as its `managerdbfile` restores.

**Key index in memory.** The history keeps every completed job's key in a
heap index, about 50-100MB at production's 2.15M completed jobs
(`TestHistKeyIndexMemory` bounds 1M keys under 47MB). If that memory becomes
a concern, the fallback is an on-disk sorted key index per segment with a
per-segment bloom filter, so a lookup reads only the segments whose filter
may hold the key.

**Test knobs.**

- `WR_STORE_RECORD=<file>` makes any manager (or test) that opens a store
  record every store call to that file, which must not exist yet. Unset, the
  store is not wrapped and recording costs nothing.
- `WR_STORE_REPLAY=<file>` makes `TestStoreReplay` replay such a recording
  against a fresh store and fail on any answer that differs. The customdb
  gates replay the Phase 0 prodsim recording
  (`.docs/customdb/results/phase0-prodsim-recording.md` says where it is and
  how to run it). A bbolt recording's change-ahead handle calls
  (`prepareJobChange`, `moveJobChangeAhead`, `discardJobChangeAhead`) are
  skipped, and its `queueJobChangeAhead` replays as `queueJobChange`. A
  recording closed cleanly ends with an end-marker frame and must read whole
  up to it. Only a recording without the marker, as a crash (or a recorder
  older than the marker) leaves, may end in a torn last frame, which ends it
  cleanly. Any other damage fails the replay before any call is replayed.
- `TestStoreCrash` kills a child process writing to a store with `kill -9`
  and checks every acknowledged write survives. `WR_CRASHTEST_ROUNDS` sets
  its number of kill rounds (default 2) and `WR_CRASHTEST_DIR` the directory
  the rounds' stores go in (default a test temp directory), so a gate can
  run many rounds on NFS. The `WR_CRASHTEST_CHILD_*` variables are how the
  test tells its child what to do; do not set them.

---

## 7. When you need the full history

This doc is the distilled version. The primary sources, if you need the deep
context of a specific past problem:

- `.docs/reliable/`, `.docs/reliable2/`, `.docs/reliable2/phase2/` — the
  investigations, specs, and design decisions (notes N1–N6).
- `.docs/flicker/` — the web status-bar flicker / transient-overcount
  investigation (`issue.md`) and the client-side fix (`solution.md`), reproduced
  and guarded by `jobqueue/testdata/status-count-reconcile/` (see
  `wrdev.sh flicker-check`).
- `.docs/reliable2/phase2/validation.md` — the recorded real-LSF Tier-B results.
- `.docs/bugfixes/*.md` — dated, verbatim bug write-ups with root cause + fix
  (e.g. `260722-1` uncapped bsub array, `260723-1` web status delta drop). Scan
  these before changing an area; their checked items are behaviour that must not
  regress.
- `.docs/reliable2/phase2/wsprobe/` — the `/status_ws` probe (has a `--slow`
  mode for the burst repro).
