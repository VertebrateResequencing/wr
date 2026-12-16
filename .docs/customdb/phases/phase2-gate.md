# Phase 2 gate: final store

Ref: [spec.md](../spec.md) sections A4, A5, D3, F5

## Instructions

Use the `orchestrator` skill to complete this phase, coordinating
subagents with the `go-implementor` and `go-reviewer` skills.
Implementors and reviewers follow `testing-principles` for test work, and
reviewers apply `go-test-strength` to the tests each item adds.

Brief every subagent with these project constraints:

- Run one subagent at a time. Items run sequentially; there are no
  parallel batches, because of the user's rate limits.
- Work only on branch `customdb-f397b547` in the main clone. Do not
  switch branches or create worktrees for this work; `go-test-strength`
  mutants go in a scratch copy as `agent-conduct` describes.
- Commit messages carry no attribution lines: no `Co-Authored-By` and no
  `Generated with` trailers.
- Kill only exact PIDs that the agent started and verified. Never use
  `pkill -f` or any pattern kill, and guard empty variables in cleanup.
- Run `make test` and `make race` with every `OS_*` variable unset and an
  empty scratch `HOME` (DEVELOPERS.md, "Fast test suite"), for example:

  ```bash
  (unset $(compgen -v | grep '^OS_'); HOME=$(mktemp -d -p <scratchpad>) make test)
  ```

- Put NFS work and measurements under `/nfs/hgi/wr/sb10-bigdb/customdb/`
  (`.docs/customdb/README.md`, "Where to run on NFS").
- This sub-phase is complete when every item is reviewed and `make test`,
  `make race` and `make lint` pass.
- The items below are this phase's gates. Run them after its
  sub-phases, one at a time.

## Items

Run these after 2a to 2e are all reviewed, one at a time. Each needs the
LSF farm, NFS or hours of wall time, so the orchestrator schedules them
with the user. Each item's implementor runs the gate and records its
evidence (commands, commit, outputs) in the branch's docs and the PR; its
reviewer checks that evidence against the spec's criteria. A failing gate
is a defect to route through the `bugfix` skill, not a reason to relax
the gate.

### Item 2g.1: A4 on the final store, and fuzzing

spec.md section: Implementation Order, Phase 2, Gates; A4

Repeat item 1g.1 of [phase1-gate.md](phase1-gate.md) against the final
store.

- [x] implemented
- [x] reviewed

### Item 2g.2: A5 replay of the Phase 0 recording

spec.md section: Implementation Order, Phase 2, Gates; A5

Replay the Phase 0 prodsim recording (item 0d.3; its path, shape and
first bbolt replay are in
[results/phase0-prodsim-recording.md](../results/phase0-prodsim-recording.md))
against the final store with 0 mismatches, as in item 1g.2.

- [x] implemented
- [x] reviewed

### Item 2g.3: Crash soak repeated

spec.md section: Implementation Order, Phase 2, Gates

Repeat the crash soak of item 1g.3 with the same pass criteria against
the final store. This soak gives the authoritative backup-I/O result.
Also fail it if `wr status -i <rep group> -z --limit 1`, timed just
after each injected restart, takes more than 5s: item 2b.3 made it
independent of history size (owner ruling, 2026-11-18).

- [x] implemented: Run 3 (2026-12-16, 0bc21e7b, with the runner fix)
  passes every criterion with the strict `soakgate.py`: `doubles inside=0
  outside=0`, `abandoned n=15 stalls=1 ok`, `wr status -i portal -z
  --limit 1` at most 1,649ms and `wr status -l 1` at most 69ms after each
  of the 18 starts, 3h00m56s at a median 6,110 runners
  ([results](../results/phase2-gate-2g3.md#run-3-2026-12-16-0bc21e7b)).
  Before it, Run 2 passed every criterion except doubles
  (outside=47 on node-14-08). Review (2026-12-16) found the 47 runs split
  by start time at 11:07:36, which fits a runner stuck between starting its
  command and waiting for it, a possible wr cause that soakgate's
  kill-request rule (1c5e280e) would hide. The second diagnosis confirmed
  a wr cause (the OOM monitor set-up blocking before `cmd.Wait()`); the
  runner is fixed and the rule reverted
  ([results](../results/phase2-gate-2g3.md#the-runner-fix)), and Run 3
  is that rerun.
- [x] reviewed
  - Independent re-derivation of Run 3, 2026-12-16 (evidence
    `/nfs/users/nfs_s/sb10/2g3r3-review/`): the soak tools of a fresh
    `git archive 0bc21e7b`, equal to those before 1c5e280e, rerun on the raw
    tree with `dbstart` on a local copy of the store, reproduce
    `soakgate.txt`, `relburycheck.txt`, `markers`, `doubles` and
    `runnerlogs` byte for byte, and `dbstart.tsv` to the same md5. An awk
    pass over the raw markers finds the same one run after an exit 0; its
    runner reached `cmd.Wait()` and logged "killed by user request", so it
    is the excused stop race, not the node-14-08 pattern. Every one of the
    2,099,887 "started executing" lines in the 81,370 runner logs has a
    terminal line before the runner's next reservation, and all 25,947 kill
    requests end in a kill (25,943) or "command ran OK" (4). The 18 starts
    each have B, A, C and B2 readings, all `rc=0` (B at most 1,649ms, C at
    most 69ms). RUN is at least 6,000 in 149 of 156 samples from 17:41:25
    (median 6,109.5, peak 7,995) over 3h00m56s; the 11 scheduled stops
    follow `RESTART_KINDS` and each injector fired once. `wr.real` and
    bsubpack carry `vcs.revision` d25bd57 (the export, which matches
    `0bc21e7b` file for file and has dc92989c's OOM monitor change), built
    at 17:16:06, before the first start, and never changed. The committed
    `run3-*` files match the raw data and hold no secrets.

### Item 2g.4: make speed-full

spec.md section: Implementation Order, Phase 2, Gates

Run `make speed-full` against `d1a4b6d7`: within 10%.

- [x] implemented
- [x] reviewed

### Item 2g.5: Daytime NFS targets

spec.md section: Implementation Order, Phase 2, Gates

Measure both daytime NFS runs of item 1g.5 against the final store, under
the same rules.

- [x] implemented
- [x] reviewed

### Item 2g.6: wrdev.sh scenarios

spec.md section: Implementation Order, Phase 2, Gates; F5

Run wrdev `crash-recovery` and every remaining `wrdev.sh` scenario; all
pass (F5 deleted `freelist-check`, `remap-stall-check` and
`compact-fixture`).

- [x] implemented
- [x] reviewed

### Item 2g.7: wr status -i on the converted production fixture

spec.md section: Implementation Order, Phase 2, Gates; D3

Time `wr status -i` for production's biggest rep group on the converted
`runstate-gate/fixtures/prod.db` and on develop with the bbolt fixture;
the new store is no slower. Record both timings in the PR.

- [x] implemented
- [x] reviewed

### Item 2g.8: Add and archive speed at production history size

spec.md section: Implementation Order, Phase 2, Gates

Added by the orchestrator at 2g.4's review (2026-12-01; incidentals.md,
"The speed gate measures less of the store than at 1g.4"). 2e.1 retired
speed-full's big-DB scenarios (add-storm on `prod.db`, archive-rate on
`pristine10`, archive-ceiling on `pristine6`) with bbolt, so no gate
times adds or archives against a production-sized history. Restore
equivalents that run a real manager on the final store with that
history (each fixture converted to the log store, the conversion outside
the timed part), and compare them with `d1a4b6d7` on the bbolt fixtures
as 1g.4 did: adds/s and add p99 at 700 clients, archives/s and archive
p99, and the archive ceiling, each no more than 10% worse. Keep the
scenarios in `wrdev.sh` and `make speed-full` so later work keeps
running them.

- [x] implemented
- [x] reviewed
