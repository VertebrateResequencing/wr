# bsubpack validation on farm22 (2026-12-11)

`developers/soak/bsubpack/` stands in for LSF's `bsub`, `bjobs` and `bkill`
so the crash soaks (1g.3 run 3, 2g.3) can run about 6,000 runners in about 150
real LSF jobs ("packs" of 40). See the "Packing runners into fewer LSF jobs"
section of `developers/soak/README.md` for how it works and its limits. This
records its end-to-end check against a real isolated wr manager on the farm.

Verdict: it works as a drop-in for the manager. Runners ran packed 40 to a
real LSF job; the manager submitted, counted, kept and excess-killed them by
their fake ids; every job completed; killed runners and killed packs were seen
as gone and their jobs re-run as wr does under real LSF.

## Setup

All on farm22-wrstat01, under `/nfs/hgi/wr/sb10-bigdb/customdb/bsubpack/`
(`$W`), wr built from 5ca82ec7 by `wrdev.sh build`, bsubpack from this
branch.

```bash
export W=/nfs/hgi/wr/sb10-bigdb/customdb/bsubpack
unset $(compgen -v | grep '^OS_')
export HOME=$W/home        # empty, with .ssh linked to the real ~/.ssh as the soaks do
export WRDEV_ROOT=$W/wrdev DEV_PORT=53352 DEV_WEB=53353 PROD_PORT=53350 PROD_WEB=53351
export PATH=$W/pack/bin:$PATH
go build -o /tmp/bsubpack ./developers/soak/bsubpack && /tmp/bsubpack install $W/pack
cat > $W/pack/bsubpack.conf <<'CONF'
BSUBPACK_SLOTS=40
BSUBPACK_SLOT_MEM=100
BSUBPACK_PACK_CORES=2
BSUBPACK_QUEUE=normal
BSUBPACK_AGENT_IDLE=60s
CONF
developers/wrdev.sh build
WRDEV_DEBUG=1 developers/wrdev.sh prod-start lsf
WR_CONFIG_DIR=$WRDEV_ROOT/config $WRDEV_ROOT/wr add -f jobs.txt --deployment production \
  -m 100M -t 5m -l bp:300 -i bsubpack1
```

The manager's environment had `$W/pack/bin` first on `PATH`; nothing else
was changed. Each job was `touch <marker>.s; sleep N; touch <marker>.e`, so
the markers count every run of every job. Runner pids and hosts were read from
`$W/pack/state.json`.

## Results

Round 1: 600 jobs of `sleep 90`, limit group `bp:300`.

- 300 runners were `RUN` in 8 packs (`823278[1-8]`) 4s after the manager
  started, and all 300 first jobs started within 2s. The packs spread over 5
  hosts, two to a host on 3 of them.
- `kill -9` of 3 runners by exact pid on their exec hosts (node-12-7-4
  2483254, node-11-5-3 3756064, node-13-18 1227706, each checked to be
  `wrdev/wr runner` first): the fake `bjobs` showed all 3 elements `EXIT` 5s
  later, the others stayed `RUN`. The manager logged "killed a job after
  confirming it was dead" (its ssh check of the runner and command pids on the
  real host) 53s and 55s after the kills, and re-ran those jobs.
- Real `bkill 823278[3]` of a whole pack of 40 runners: its 40 elements left
  `RUN` within 15s, none of their 40 pids was alive on node-13-18, and the
  manager re-ran their jobs. One of them (job 421) went lost instead: its
  runner died before reporting while its command survived the pack (fixed
  afterwards, below). wr's lost-job check found the command alive and
  re-checked after its 30-minute `LostJobCheckRetryTime`, confirmed it dead at
  11:49:59 and re-ran it.
- End state: 600 of 600 complete, none buried or lost; 556 ran once and 44
  twice (wr's attempt counts and the start markers agree): the killed pack's
  40 and the `kill -9`s. Two of the `kill -9`d runners'
  commands finished as orphans before the manager confirmed them dead, so
  those 2 jobs ran to completion twice. That is how wr treats a `kill -9`d
  runner under real LSF too; the stand-in does not change it.
- The manager's excess-runner kill used the fake `bkill -b` once per surplus
  element: `checkCmd bkilled excess runners ... requested=1 killed=1
  alreadyGone=0 unaccounted=0`.

Round 2: 300 jobs of `sleep 120`, 8 packs: 300 complete, 299 ran once; the
one job left running when one of its packs was bkilled ran twice.

Round 3, with the fixes below: 300 jobs of `sleep 300`.

- 299 runners started within 9s of the add.
- Real `bkill 823825[3]` of a pack running 40 runners and 40 jobs on
  node-14-07: 30s later `pgrep` there found 0 runners, 0 job commands and 0
  `sleep`s, and all 40 elements were `EXIT`.
- `kill -9` of runner `900200045[121]` (node-11-1-1 pid 1495023): `EXIT` in
  5s.
- `kill -9` of a pack's agent (`823967[1]`, 18 runners): LSF kept the pack
  `RUN` while its 18 runners lived, so they stayed `RUN`; once they had idled
  out, LSF ended the pack, the daemon logged `pack gone id=823967[1]
  lsfState=EXIT` and the 18 elements became `EXIT`.
- The `kill -9`d runner's job went lost with its command still running, so
  wr re-checked it after 30 minutes, confirmed it dead at 12:07:01 and re-ran
  it.
- End state: 300 of 300 complete, none buried or lost; 258 ran once and 42
  twice. Job 55, the `kill -9`d runner's, ran to completion twice, for the
  reason given in round 1.

Pack cost: each pack of 40 runners running `sleep` jobs peaked at 354 to
366MB and 123 processes (LSF's job report), about 9MB a runner.

## Fixes made during the validation

- wr's scheduler resolves symlinks when it finds `bsub`, `bjobs` and `bkill`
  on `PATH` (`internal.Which`), so symlinked stand-ins all ran as `bsubpack`
  and the manager's first `bjobs -w` failed. `install` now makes hard links.
- A runner exits 0 on the SIGINT LSF sends to a whole pack, which the first
  version reported `DONE`; an element killed by `bkill` or ending with its pack
  is now `EXIT`, as LSF reports a killed job.
- A runner that exits on that signal before the agent kills its tree left its
  job's command running (job 421 above). The agent now records each element's
  process tree every 5s and kills what is left of it too.

## Final state and cleanup

All 1,200 jobs complete, none buried or lost. Across the three rounds the
manager logged 3 `Server scheduling runners error`s, all from the symlink
problem above and before the restart that picked up the hard links, and none
after. `wr manager stop` then stopped the manager cleanly, `bsubpack stop`
bkilled the one idle pack left and stopped the daemon, and afterwards the real
`bjobs` listed no job of ours and no bsubpack or runner process of ours was
left on farm22-wrstat01.

Checks on the code: `go vet -tags netgo`, `make lint` three times with a fresh
`GOLANGCI_LINT_CACHE` (0 issues), `make test` (1,474 passed), and the
package's own tests under `-race`. Its tests run the daemon and real pack
agents in-process: bsub, bjobs and bkill output against farm22's formats,
packing into packs of 2, killing exactly one element's process, a pending
element killed before it starts, a pack LSF says ended, a daemon restart that
keeps its state and never reuses an id, and `EXIT` for a killed element that
exits 0. The `EXIT` test fails with that fix removed, and `TestTerminate`
shows a left-behind command surviving a kill without the recorded tree and
dying with it.
