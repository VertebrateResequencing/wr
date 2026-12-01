# Phase 2 gate item 2g.7: wr status -i on the converted production fixture

Item 2g.7 of [phase2-gate.md](../phases/phase2-gate.md): time
`wr status -i` for production's biggest rep group on the converted
`runstate-gate/fixtures/prod.db` and on develop with the bbolt fixture;
the new store is no slower (spec D3, Implementation Order, Phase 2
Gates).

**Verdict: PASS.** The new store is faster in every case measured. For
the biggest rep group, `ip13.bsftools_stats` (361,320 complete jobs),
the median warm query took 1.17s against develop's 1.91s (default) and
1.17s against 1.96s (`-z --limit 1`). The first query after a manager
start, with the store evicted from the page cache, took 1.35s against
develop's 45.5s (default) and 1.34s against 45.1s (`-z --limit 1`).
Both sides gave the same answers.

## Timings for the PR

Medians of each run's wall time, in ms, measured by the client on the
same host, with the same local disk, and over the same fixture. Each
run is listed in [summary.tsv](phase2-gate-2g7/summary.tsv).

| Rep group | Flags | Phase | Runs | This branch (`a7d47f65`) | develop (`d1a4b6d7`) |
| --- | --- | --- | --- | --- | --- |
| `ip13.bsftools_stats` | default | cold | 5 | 1,346 | 45,545 |
| `ip13.bsftools_stats` | default | warm | 15 | 1,170 | 1,906 |
| `ip13.bsftools_stats` | `-z --limit 1` | cold | 5 | 1,341 | 45,078 |
| `ip13.bsftools_stats` | `-z --limit 1` | warm | 15 | 1,171 | 1,955 |
| `portal_20260724T115039_compress` | default | first | 10 | 201 | 12,342 |
| `portal_20260724T115039_compress` | default | warm | 10 | 179 | 326 |
| `portal_20260724T115039_compress` | `-z --limit 1` | first | 10 | 184 | 334 |
| `portal_20260724T115039_compress` | `-z --limit 1` | warm | 10 | 183 | 340 |

Each run, in ms:

- `ip13.bsftools_stats`, default, cold. This branch: 1295 1347 1374
  1337 1346. develop: 30629 46016 44770 45545 45754.
- `ip13.bsftools_stats`, default, warm. This branch: 1175 1264 1253
  1170 1091 1126 1166 1177 1164 1126 1244 1153 1202 1154 1213.
  develop: 1873 1906 1861 1783 1774 1950 1879 1997 1849 1934 1799 2189
  1973 2174 2010.
- `ip13.bsftools_stats`, `-z --limit 1`, cold. This branch: 1319 1341
  1289 1473 1368. develop: 45347 44873 45919 45078 44428.
- `ip13.bsftools_stats`, `-z --limit 1`, warm. This branch: 1272 1171
  1092 1170 1315 1212 1277 1163 1117 1160 1170 1222 1208 1238 1165.
  develop: 2627 1785 2029 2451 2067 1897 1926 1810 2055 1986 1890 1955
  2447 1881 1890.

develop's first cold run (30.6s) was its first start on the fixture;
the other four were 44.8s to 46.0s.

## The rep group and how it was chosen

`ip13.bsftools_stats`, with 361,320 complete jobs and no live ones, is
the biggest rep group by job count. A read-only bbolt scan of a copy of
the fixture ([rgcount.go.txt](phase2-gate-2g7/tools/rgcount.go.txt))
counted, for each rep group, the `repgroupToKey` entries whose job is
in `jobscomplete` and not in `jobslive` (the rule develop's history
queries use), plus the live jobs whose decoded `RepGroup` is that group.
The top 25 are in [rgcount.tsv](phase2-gate-2g7/rgcount.tsv). The next
biggest has 99,907 jobs. Both sides reported 361,320 jobs complete for
it, so `-z` matched no other rep group.

The table also has `portal_20260724T115039_compress`, the third biggest
(95,407 jobs: 15,876 complete and 79,531 live, which are buried and
suspended). It is the biggest group that mixes history with live jobs.
It was always queried after the biggest group, so its "first" runs are
its first query after a start, not a cold one.

[answers.txt](phase2-gate-2g7/answers.txt) has the state groups and
counts each side printed for the first runs. The state groups and counts
are the same; their order varies, as both sides iterate a map.

## Method

- Binaries: this branch at `a7d47f65` (clean tree) and develop's tip
  `d1a4b6d7` from `git archive` into the scratchpad, each built with
  `CGO_ENABLED=0 go build -tags netgo`.
- Fixture: `/nfs/hgi/wr/sb10-bigdb/runstate-gate/fixtures/prod.db`
  (5.1GB, sha256 `a3d3b77d...`) was copied to the session scratchpad on
  local `/tmp`, and only the copy was opened. The copy became this
  branch's `dbFile`, and its first `wr manager start` converted it (see
  below). The kept `db.bolt-pre-dev`, whose sha256 still matched the
  fixture's, then became develop's `dbFile`. So both sides ran on the
  same local disk.
- Managers: isolated production-mode managers, one side at a time,
  each with its own config dir (`WR_CONFIG_DIR`), ports 53720/53721
  and 53722/53723, managerdir in the scratchpad, an empty `HOME`, and
  `env -i` (so no `OS_*` variables). `wr conf` confirmed every manager
  file was in the scratchpad. Each ran `-s local --max_cores 1
  --max_ram 1`, so none of the fixture's 118,213 live jobs could be
  dispatched, and the empty `HOME` gave them no SSH key.
- Runs ([side.sh](phase2-gate-2g7/tools/side.sh)): 10 manager starts
  per side. Before each start, every file of the store was evicted from
  the page cache with `posix_fadvise(DONTNEED)`
  ([evict.py](phase2-gate-2g7/tools/evict.py)). The first query after
  each start is "cold". Starts 1 to 5 took it with the default flags
  and starts 6 to 10 with `-z --limit 1`. Each start then ran the other
  form once and both forms once more ("warm"), then both forms twice on
  the mixed group, and stopped the manager with `wr manager stop`.
  Every query was `wr status --deployment production -i <rg> [-z
  --limit 1] --timeout 900`, default output (details, `--limit 1`), as
  a user runs it. Every query exited 0.
- Manager starts took 3.0s to 3.5s on this branch and 7.5s to 8.3s on
  develop ([starts.tsv](phase2-gate-2g7/starts.tsv)).
- Host: farm22-wrstat01 (8 cores, 91GB), 2026-12-01. This branch ran
  from 16:24:01 to 16:25:51 GMT and develop from 16:25:58 to 16:37:53.
  The 1-minute load at each query was 2.49 to 4.12 (recorded per query
  in [timings.tsv](phase2-gate-2g7/timings.tsv)). The crash soak's
  `SOAK_RUNNING` marker was checked before every query and never
  appeared.

"Cold" on develop includes bbolt faulting the rep group's pages back
in through its mmap. This branch's store is 939MB after conversion
against bbolt's 5.1GB, and a limited or detailed query reads only
facets (D3), so its cold and warm times are close.

## Conversion

The first `wr manager start` of this branch on the copy converted all
2,273,367 jobs in 3m1.5s (counting took about 2m and the build about
1m), and the start, recovery included, took 184.6s. The store was 939MB
(13 files). Recovery decoded 118,213 live jobs in 757ms. The upgrade
log is in [convert.log](phase2-gate-2g7/convert.log).

## Storage

Everything was on local `/tmp` in the session scratchpad. The lowest
free space seen on `/tmp` was 58GB. Nothing was written under `/nfs/hgi`. At
the peak, the scratchpad held the 5.1GB bbolt copy, the 939MB store and
its 939MB backup, and develop's 5.1GB backup. The copies, stores,
backups, the develop source tree and the binaries were deleted at the
end. No manager or other process was left running.

Production's database is on NFS. Local disk does not favour the new
store: a cold query on it opens the segment file once per facets frame
or record it reads, which on NFS adds tens to hundreds of ms against a
44s margin, and warm queries are served from its footer cache, while
develop's mmap page faults only get slower on NFS.

## Files

- [summary.tsv](phase2-gate-2g7/summary.tsv): medians, ranges and each
  run, by rep group, flags, phase and side.
- [timings.tsv](phase2-gate-2g7/timings.tsv): every query, with its
  start, order, exit code and 1-minute load.
- [starts.tsv](phase2-gate-2g7/starts.tsv): manager start times.
- [rgcount.tsv](phase2-gate-2g7/rgcount.tsv): the 25 biggest rep
  groups of the fixture.
- [answers.txt](phase2-gate-2g7/answers.txt): the state groups and
  counts each side printed.
- [convert.log](phase2-gate-2g7/convert.log): the conversion's upgrade
  and recovery log lines.
- [tools/](phase2-gate-2g7/tools/): the driver, the eviction and
  summary scripts, and the rep group counter.
