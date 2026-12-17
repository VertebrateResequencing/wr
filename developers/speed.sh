#!/usr/bin/env bash
#
# speed.sh - the hot-path performance gate behind `make speed` and
# `make speed-full`. See ../DEVELOPERS.md ("Performance gate").
#
# It runs the Go benchmarks that cover add, reserve, touch, release, archive and
# status, and the farm-safe local wrdev.sh speed scenarios, for the tree under
# test (HEAD) and, unless SPEED_BASE=none, for a baseline (BASE) built in a
# temporary git worktree. BASE and HEAD rounds are interleaved so drift in host
# load hits both alike, and each round builds both trees' benchmarks in the same
# one of several code layouts (developers/speedlayout.sh), so a benchmark that
# depends on where the linker happens to place its code is compared over the
# same set of placements on both trees. benchstat compares them; a change worse
# than SPEED_THRESHOLD percent at p < SPEED_ALPHA fails the gate, as does any
# scenario that fails its own absolute thresholds on HEAD. developers/speedjudge
# applies that rule, lets the few rows with their own limit (limits.go) pass
# within it, fails any figure BASE reports and HEAD does not unless limits.go
# lists it as retired, and judges jobqueue's *UnderReserveLoad benchmarks by
# its window-aware rule instead of their raw reserve tail percentiles
# (DEVELOPERS.md).
#
#   developers/speed.sh [quick|full]
#
# quick (make speed): the benchmarks, plus report-storm and
#   dep-granularity-check. About 30 minutes with a baseline. Each tree's run
#   of dep-granularity-check generates its own fixture: a bbolt file in a tree
#   from before spec F5, a store directory after it.
# full (make speed-full): quick, plus add-storm, archive-rate,
#   archive-ceiling and archive-capacity, which time adds and archives against
#   copies of big production-shaped bbolt fixtures: on bbolt in a tree from
#   before spec F5, on the log store converted from the copy (outside the timed
#   window) into thousands of history segments after it. About 70 minutes with
#   a baseline. Needs SPEED_BIG_DB, or WR_AS_DB / WR_ARCHRATE_DB / WR_AC_DB for
#   each scenario.
#
# Knobs (env or make variables):
#   SPEED_BASE=<ref>|<dir>|none  baseline; default the merge-base of HEAD and
#                           origin/develop. A directory is used as a prepared
#                           tree as-is.
#   SPEED_HEAD=<ref>|<dir>  tree under test; default this working tree,
#                           uncommitted changes included.
#   SPEED_COUNT=12          benchmark rounds per tree, two per code layout
#                           (benchstat needs >= 6 to call a 10% change
#                           significant; with layouts pooled, 6 rounds caught
#                           a 10 to 16% slowdown too rarely, DEVELOPERS.md).
#   SPEED_LAYOUTS=6         code layouts the benchmark rounds cycle through:
#                           round i runs both trees in layout (i-1) mod
#                           SPEED_LAYOUTS (1 = the tree as is only). Keep
#                           SPEED_COUNT a multiple of it so every layout gets
#                           the same number of rounds. Each layout costs a
#                           build of each package per tree (about 13s for
#                           jobqueue).
#   SPEED_BENCHTIME=1s      -benchtime per benchmark per round.
#   SPEED_BENCH=<regex>     -bench regex for every package, in place of the
#                           default hot-path set.
#   SPEED_SCENARIOS="a b"   scenarios to run; "none" to skip them.
#   SPEED_SCENARIO_COUNT=1  scenario rounds per tree. One round is not enough
#                           for benchstat to call anything significant, so with
#                           one round scenarios only gate on their own
#                           thresholds; their numbers are still compared.
#   SPEED_THRESHOLD=10      percent worsening that fails the gate.
#   SPEED_ALPHA=0.05        significance needed for a worsening to fail it.
#   SPEED_DIR=<dir>         work dir (default ${TMPDIR:-/tmp}/wr-speed-$USER);
#                           each run writes <dir>/run-<epoch>/.
#   SPEED_KEEP=1            keep the baseline worktree, test binaries and
#                           fixtures.
#
# NOT part of make test, make race or CI. Developer tooling only.

set -euo pipefail

MODE="${1:-quick}"
case "$MODE" in (quick|full) ;; (*) echo "usage: $0 [quick|full]" >&2; exit 2 ;; esac

REPO="$(git -C "$(dirname "${BASH_SOURCE[0]}")" rev-parse --show-toplevel)"
WRDEV="$REPO/developers/wrdev.sh"
SPEED_DIR="${SPEED_DIR:-${TMPDIR:-/tmp}/wr-speed-$(id -un)}"
SPEED_COUNT="${SPEED_COUNT:-12}"
SPEED_LAYOUTS="${SPEED_LAYOUTS:-6}"
SPEED_BENCHTIME="${SPEED_BENCHTIME:-1s}"
SPEED_BENCH="${SPEED_BENCH:-}"
SPEED_SCENARIO_COUNT="${SPEED_SCENARIO_COUNT:-1}"
SPEED_THRESHOLD="${SPEED_THRESHOLD:-10}"
SPEED_ALPHA="${SPEED_ALPHA:-0.05}"
BENCHSTAT_VERSION="${BENCHSTAT_VERSION:-v0.0.0-20260929162123-406019bb8b68}"

QUICK_SCENARIOS="report-storm dep-granularity-check"
FULL_SCENARIOS="$QUICK_SCENARIOS add-storm archive-rate archive-ceiling archive-capacity"
if [ "$MODE" = full ]; then SPEED_SCENARIOS="${SPEED_SCENARIOS:-$FULL_SCENARIOS}"; fi
SPEED_SCENARIOS="${SPEED_SCENARIOS:-$QUICK_SCENARIOS}"
[ "$SPEED_SCENARIOS" = none ] && SPEED_SCENARIOS=""

die() { echo "speed: $*" >&2; exit 1; }
case "$SPEED_LAYOUTS" in (''|0|*[!0-9]*) die "SPEED_LAYOUTS must be a whole number of at least 1" ;; esac
for s in $SPEED_SCENARIOS; do
  case " $FULL_SCENARIOS " in (*" $s "*) ;; (*) die "unknown scenario $s (the local ones are: $FULL_SCENARIOS)" ;; esac
done
for s in $SPEED_SCENARIOS; do
  case "$s" in
    add-storm) [ -n "${WR_AS_DB:-${SPEED_BIG_DB:-}}" ] || die "add-storm needs SPEED_BIG_DB or WR_AS_DB" ;;
    archive-rate) [ -n "${WR_ARCHRATE_DB:-${SPEED_BIG_DB:-}}" ] || die "archive-rate needs SPEED_BIG_DB or WR_ARCHRATE_DB" ;;
    archive-ceiling|archive-capacity)
      [ -n "${WR_AC_DB:-${SPEED_BIG_DB:-}}" ] || die "$s needs SPEED_BIG_DB or WR_AC_DB" ;;
  esac
done

# The benchmarks, per package. Top-level names are anchored; sub-benchmarks
# all run.
BENCH_PKGS=(jobqueue queue limiter)
declare -A BENCH_RE=(
  [jobqueue]='^Benchmark(AddJobs|UpdateJobState|ArchiveJobs|ReadyBacklogSnapshot|BuildSchedulerGroupsBacklog|RACCycleCounted|RepGroupStatusDetails|RepGroupFullDetails|JobKey|ModifyLiveJobsReverseLookup|JobCleanup|JobCleanupDepth1|JobCleanupDepth8|AddDepGroupMember)$'
  [queue]='^BenchmarkQueueLifecycle$'
  [limiter]='^BenchmarkLimiter'
)

unset $(compgen -v | grep '^OS_') 2>/dev/null || true

RUN="$SPEED_DIR/run-$(date +%s)"
mkdir -p "$RUN"
WORKTREES=()
cleanup() {
  [ "${SPEED_KEEP:-0}" = 1 ] && return 0
  rm -f "$RUN"/*.test "$RUN"/speedjudge "$RUN"/wrdev-*/wr "$RUN"/wrdev-*/wsprobe
  rm -rf "$RUN"/wrdev-*/depgran_fixture_db
  for w in "${WORKTREES[@]}"; do git -C "$REPO" worktree remove --force "$w" >/dev/null 2>&1 || true; done
}
trap cleanup EXIT

# --- benchstat, in a temp GOBIN with its own module cache --------------------
BENCHSTAT="$SPEED_DIR/tools/benchstat-$BENCHSTAT_VERSION"
if [ ! -x "$BENCHSTAT" ]; then
  echo "installing benchstat $BENCHSTAT_VERSION into $SPEED_DIR/tools"
  mkdir -p "$SPEED_DIR/tools"
  ( cd "$SPEED_DIR/tools" && GOBIN="$SPEED_DIR/tools/bin" GOMODCACHE="$SPEED_DIR/tools/mod" \
      GOFLAGS=-modcacherw go install "golang.org/x/perf/cmd/benchstat@$BENCHSTAT_VERSION" ) \
    || die "could not install benchstat"
  mv "$SPEED_DIR/tools/bin/benchstat" "$BENCHSTAT"
fi

# --- the judge, built first so a broken one fails before the hour of runs -----
( cd "$REPO" && CGO_ENABLED=0 go build -o "$RUN/speedjudge" ./developers/speedjudge ) \
  || die "could not build developers/speedjudge"

# --- trees --------------------------------------------------------------------
# tree_dir <label> <ref|dir> sets TREE_DIR to a directory holding that tree.
tree_dir() {
  local label="$1" spec="$2"
  if [ -d "$spec" ]; then TREE_DIR=$(cd "$spec" && pwd); return 0; fi
  local sha; sha=$(git -C "$REPO" rev-parse --verify --quiet "$spec^{commit}") \
    || die "$label '$spec' is neither a directory nor a commit (git fetch origin?)"
  TREE_DIR="$RUN/tree-$label"
  git -C "$REPO" worktree add --detach "$TREE_DIR" "$sha" >/dev/null 2>&1 || die "could not make a worktree of $spec"
  WORKTREES+=("$TREE_DIR")
  sync_big_db_copies "$TREE_DIR"
}

# sync_big_db_copies <dir> gives an older tree this tree's copyBigDBSynced, so
# its big-DB scenarios also write their DB copy to disk before the measured
# window opens. Without it, writeback of the copy stalls a commit in that
# tree's window and not in this one's (bugfix 261119 item M).
sync_big_db_copies() {
  local jq="$1/jobqueue"
  [ -e "$jq/bigdb_copy_sync_test.go" ] && return 0
  grep -qs 'wsfCopyFile(dbFile, work)' "$jq"/reliable4_*_test.go || return 0
  cp "$REPO/jobqueue/bigdb_copy_sync_test.go" "$jq/"
  sed -i 's/wsfCopyFile(dbFile, work)/copyBigDBSynced(dbFile, work)/' "$jq"/reliable4_*_test.go
}

HEAD_DIR="$REPO"
if [ -n "${SPEED_HEAD:-}" ]; then tree_dir head "$SPEED_HEAD"; HEAD_DIR="$TREE_DIR"; fi
LABELS=(head)
if [ -z "${SPEED_BASE:-}" ]; then
  SPEED_BASE=$(git -C "$REPO" merge-base HEAD origin/develop 2>/dev/null) \
    || die "no SPEED_BASE given and no merge-base with origin/develop; set SPEED_BASE=<ref> or none"
fi
BASE_DIR=""
if [ "$SPEED_BASE" != none ]; then
  tree_dir base "$SPEED_BASE"; BASE_DIR="$TREE_DIR"
  LABELS=(base head)
fi
dir_of() { if [ "$1" = base ]; then echo "$BASE_DIR"; else echo "$HEAD_DIR"; fi; }
desc_of() { git -C "$(dir_of "$1")" describe --tags --always --dirty 2>/dev/null || echo "$(dir_of "$1")"; }

echo "speed ($MODE): results in $RUN"
for l in "${LABELS[@]}"; do echo "  $l: $(desc_of "$l") ($(dir_of "$l"))"; done

# --- benchmarks -----------------------------------------------------------------
# A benchmark's speed can vary by about 15% from one layout to another, where
# a layout is where the linker places the test binary's code, so a test-only
# change can move it (bugfix 261119 item I). Each package is built in LAYOUTS
# layouts (layout k adds k empty Test functions through a build overlay; the
# tree is not written to), round i runs both trees in layout (i-1) mod
# LAYOUTS, and benchstat pools the rounds.
LAYOUTS=$SPEED_LAYOUTS
[ "$SPEED_COUNT" -gt 0 ] && [ "$SPEED_COUNT" -lt "$LAYOUTS" ] && LAYOUTS=$SPEED_COUNT
for l in "${LABELS[@]}"; do
  : >"$RUN/$l.build.log"
  for p in "${BENCH_PKGS[@]}"; do
    for k in $(seq 0 $((LAYOUTS - 1))); do
      overlay=$("$REPO/developers/speedlayout.sh" "$(dir_of "$l")" "$p" "$k" "$RUN/layouts-$l" 2>>"$RUN/$l.build.log") \
        || die "could not make $l's $p layout $k; see $RUN/$l.build.log"
      ( cd "$(dir_of "$l")" && CGO_ENABLED=0 go test -c -tags netgo ${overlay:+-overlay "$overlay"} \
          -o "$RUN/$l.$p.L$k.test" "./$p/" ) \
        >>"$RUN/$l.build.log" 2>&1 || die "could not build $l's $p benchmarks (layout $k); see $RUN/$l.build.log"
    done
  done
done

if [ "$SPEED_COUNT" -gt 0 ]; then
  for round in $(seq 1 "$SPEED_COUNT"); do
    k=$(( (round - 1) % LAYOUTS ))
    for l in "${LABELS[@]}"; do
      echo "benchmarks: round $round/$SPEED_COUNT (layout $k), $l"
      for p in "${BENCH_PKGS[@]}"; do
        [ -x "$RUN/$l.$p.L$k.test" ] || continue
        re="${BENCH_RE[$p]}"; [ -n "$SPEED_BENCH" ] && re="$SPEED_BENCH"
        # Benchmarks log to stderr, which would otherwise split result lines.
        ( cd "$(dir_of "$l")/$p" && "$RUN/$l.$p.L$k.test" -test.run '^$' -test.bench "$re" \
            -test.benchmem -test.benchtime "$SPEED_BENCHTIME" -test.count 1 ) \
          >>"$RUN/$l.bench" 2>>"$RUN/$l.bench.stderr" \
          || die "$l's $p benchmarks failed; see $RUN/$l.bench and $RUN/$l.bench.stderr"
      done
    done
  done
fi

# --- scenarios -------------------------------------------------------------------
# Each scenario's wrdev.sh run is turned into benchmark-format lines so benchstat
# compares scenarios the same way as benchmarks. Units ending /s, and
# throughput-factor, are better higher; everything else is better lower.

# dur_ms <go duration> prints it in ms (eg. 35ms, 1.2s, 800µs, <=50ms, and
# those of a minute or more, 1m5.2s or 1h2m3s), failing on anything else.
dur_ms() {
  echo "$1" | sed 's/^<=//' | awk '{
    v = $0; t = 0; if (v == "") exit 1
    while (v != "") {
      if (!match(v, /^[0-9.]+/)) exit 1
      n = substr(v, 1, RLENGTH); v = substr(v, RLENGTH + 1)
      if (!match(v, /^(h|m|s|ms|µs|us|ns)/)) exit 1
      u = substr(v, 1, RLENGTH); v = substr(v, RLENGTH + 1)
      t += n * ((u == "h") ? 3600000 : (u == "m") ? 60000 : (u == "s") ? 1000 : (u == "ms") ? 1 : \
        (u == "ns") ? 0.000001 : 0.001)
    }
    printf "%.3f\n", t }'
}
kv() { printf '%s\n' "$1" | grep -aoE "(^| )$2=[0-9.]+" | head -1 | cut -d= -f2; }

scenario_args() {
  case "$1" in
    report-storm) echo "${SPEED_RS_ARGS:-20000 500 2000 300}" ;;
    dep-granularity-check) echo "${SPEED_DG_ARGS:-}" ;;
    add-storm) echo "${SPEED_AS_ARGS:-}" ;;
    archive-rate) echo "${SPEED_AR_ARGS:-}" ;;
    archive-ceiling) echo "${SPEED_AC_ARGS:-}" ;;
    archive-capacity) echo "${SPEED_ACAP_ARGS:-}" ;;
  esac
}

# us_figures <summary> <key> <unit> ... prints " <value> <unit>" for each
# key=value the summary holds, and nothing for one it does not (a tree that
# reports that latency in whole ms only).
us_figures() {
  local sum="$1" v
  shift
  while [ "$#" -ge 2 ]; do
    v=$(kv "$sum" "$1") || v=""
    [ -z "$v" ] || printf ' %s %s' "$v" "$2"
    shift 2
  done
}

# scenario_line <scenario> <output file> prints one benchmark line, or nothing
# when the output holds no measurement (eg. a tree too old to have the scenario).
# The big-DB scenarios' latencies come in whole ms, as every tree prints them,
# and in us where the tree prints that too (see finest_units).
scenario_line() {
  local s="$1" f="$2" sum
  case "$s" in
    report-storm)
      local secs jobs max
      # head -1: a failed run's output repeats the line in the tail wrdev.sh prints of it.
      secs=$(grep -aoE -- '--- (PASS|FAIL): TestReliable4ReportStorm \([0-9.]+s\)' "$f" | grep -oE '[0-9.]+s' \
        | head -1 | tr -d s)
      jobs=$(grep -aoE 'VERDICT: completed=[0-9]+' "$f" | grep -oE '[0-9]+$' | tail -1)
      max=$(grep -aoE 'archive latency max=[^ ]+' "$f" | tail -1 | cut -d= -f2)
      [ -n "$secs" ] && [ -n "$jobs" ] || return 0
      printf 'BenchmarkScenarioReportStorm 1 %s jobs/s %s max-archive-ms %s wall-sec\n' \
        "$(awk -v j="$jobs" -v s="$secs" 'BEGIN{printf "%.1f", j/s}')" "$(dur_ms "$max" || echo 0)" "$secs" ;;
    dep-granularity-check)
      sum=$(grep -aoE 'DEPGRAN-SUMMARY .*' "$f" | tail -1); [ -n "$sum" ] || return 0
      [ -n "$(kv "$sum" peakRssMb)" ] || return 0
      printf 'BenchmarkScenarioDepGranularity 1 %s peak-rss-MB %s recovery-sec %s add-sec\n' \
        "$(kv "$sum" peakRssMb)" "$(kv "$sum" recoverySec)" "$(kv "$sum" addSec)" ;;
    add-storm)
      sum=$(grep -aoE 'ADDSTORM-SUMMARY .*' "$f" | tail -1); [ -n "$sum" ] || return 0
      printf 'BenchmarkScenarioAddStorm 1 %s adds/s %s p50-ms %s p99-ms %s max-ms%s\n' \
        "$(kv "$sum" highRate)" "$(kv "$sum" highP50Ms)" "$(kv "$sum" highP99Ms)" "$(kv "$sum" highMaxMs)" \
        "$(us_figures "$sum" highMeanUs mean-us highP50Us p50-us highP99Us p99-us highMaxUs max-us)" ;;
    archive-rate)
      sum=$(grep -aoE 'ARCHRATE-SUMMARY .*' "$f" | tail -1); [ -n "$sum" ] || return 0
      printf 'BenchmarkScenarioArchiveRate 1 %s archives/s %s mean-ms %s p99-ms %s max-ms%s\n' \
        "$(kv "$sum" rate)" "$(kv "$sum" meanMs)" "$(kv "$sum" p99Ms)" "$(kv "$sum" maxMs)" \
        "$(us_figures "$sum" meanUs mean-us p50Us p50-us p99Us p99-us maxUs max-us)" ;;
    archive-ceiling)
      sum=$(grep -aoE 'ARCHCEIL-SUMMARY .*' "$f" | tail -1); [ -n "$sum" ] || return 0
      printf 'BenchmarkScenarioArchiveCeiling 1 %s archives/s %s throughput-factor %s p99-ms %s max-ms%s\n' \
        "$(kv "$sum" highRate)" "$(kv "$sum" throughputFactor)" "$(kv "$sum" highP99Ms)" "$(kv "$sum" highMaxMs)" \
        "$(us_figures "$sum" highMeanUs mean-us highP50Us p50-us highP99Us p99-us highMaxUs max-us)" ;;
    archive-capacity)
      # Only the rate: its latencies are of a store run past what it can keep up with.
      sum=$(grep -aoE 'ARCHCEIL-SUMMARY .*' "$f" | tail -1); [ -n "$sum" ] || return 0
      printf 'BenchmarkScenarioArchiveCapacity 1 %s archives/s\n' "$(kv "$sum" highRate)" ;;
  esac
}

# finest_units <base file> <head file> drops, from both files, each scenario's
# whole-ms figure whose us figure both files have, so benchstat compares the two
# trees in the finest unit both print. Whole ms cannot show a sub-ms slowdown,
# and turns a 1 to 2ms step into +100%, on a store whose archives take 1 to
# 2ms; a tree that prints whole ms only (a base from before customdb 2g.8) is
# still compared in whole ms, and its us-only figures are not compared.
finest_units() {
  local both f
  both=$(awk '/^BenchmarkScenario/ { for (i = 4; i <= NF; i += 2) if ($i ~ /-us$/) print FILENAME, $1, $i }' \
    "$1" "$2" | sort -u | awk '{ n[$2 " " $3]++ } END { for (k in n) if (n[k] == 2) print k }')
  [ -n "$both" ] || return 0
  for f in "$1" "$2"; do
    awk -v both="$both" 'BEGIN {
        n = split(both, l, "\n")
        for (i = 1; i <= n; i++) { split(l[i], p, " "); u = p[2]; sub(/-us$/, "-ms", u); drop[p[1] " " u] = 1 }
      }
      /^BenchmarkScenario/ {
        out = $1 " " $2
        for (i = 3; i < NF; i += 2) if (!(($1 " " $(i + 1)) in drop)) out = out " " $i " " $(i + 1)
        print out; next
      }
      { print }' "$f" >"$f.tmp" && mv "$f.tmp" "$f"
  done
}

[ -n "${SPEED_BIG_DB:-}" ] && export WRDEV_PRISTINE_DB="$SPEED_BIG_DB"

FAILED=()
if [ -n "$SPEED_SCENARIOS" ]; then
  for l in "${LABELS[@]}"; do
    case " $SPEED_SCENARIOS " in (*" dep-granularity-check "*)
      WRDEV_REPO="$(dir_of "$l")" WRDEV_ROOT="$RUN/wrdev-$l" "$WRDEV" build >"$RUN/$l.wrbuild.log" 2>&1 \
        || die "could not build $l's wr binary; see $RUN/$l.wrbuild.log" ;;
    esac
  done
  for round in $(seq 1 "$SPEED_SCENARIO_COUNT"); do
    for s in $SPEED_SCENARIOS; do
      for l in "${LABELS[@]}"; do
        out="$RUN/$l.$s.$round.out"
        echo "scenario: $s round $round/$SPEED_SCENARIO_COUNT, $l"
        rc=0
        # shellcheck disable=SC2046
        WRDEV_REPO="$(dir_of "$l")" WRDEV_ROOT="$RUN/wrdev-$l" \
          "$WRDEV" "$s" $(scenario_args "$s") >"$out" 2>&1 || rc=$?
        line=$(scenario_line "$s" "$out")
        if [ -n "$line" ]; then
          echo "$line" >>"$RUN/$l.scenarios"
          echo "  $line"
        else
          echo "  not measured; see $out"
        fi
        if [ "$rc" -ne 0 ] || [ -z "$line" ]; then
          echo "  $l FAILED $s (exit $rc); see $out"
          [ "$l" = head ] && FAILED+=("scenario $s failed on head (exit $rc, see $out)")
        fi
      done
    done
  done
fi

# --- compare ------------------------------------------------------------------------
for l in "${LABELS[@]}"; do
  cat "$RUN/$l.bench" "$RUN/$l.scenarios" 2>/dev/null >"$RUN/$l.txt" || true
done
[ -n "$BASE_DIR" ] && finest_units "$RUN/base.txt" "$RUN/head.txt"

# tolerant_counts <bench file> prints it with each count of reserves over a
# threshold replaced by the count over 1.1 times it (the harness's
# reserves-over-<T>ms-tol/op), under the plain name: the window-aware rule
# compares head's counts over 1.1T with base's over T (developers/speedjudge).
tolerant_counts() {
  awk '/^Benchmark/ {
    out = $1 " " $2
    for (i = 3; i < NF; i += 2) {
      u = $(i + 1)
      if (u ~ /^reserves-over-[0-9.]+ms\/op$/) continue
      if (u ~ /^reserves-over-[0-9.]+ms-tol\/op$/) sub(/-tol\/op$/, "/op", u)
      out = out " " $i " " u
    }
    print out; next } { print }' "$1"
}

echo
echo "================ benchstat ================"
if [ -n "$BASE_DIR" ]; then
  ( cd "$RUN" && "$BENCHSTAT" base=base.txt head=head.txt ) | tee "$RUN/benchstat.txt"
  ( cd "$RUN" && "$BENCHSTAT" -format csv base=base.txt head=head.txt ) >"$RUN/benchstat.csv" 2>/dev/null
  tolerant_counts "$RUN/head.txt" >"$RUN/head-tol.txt"
  ( cd "$RUN" && "$BENCHSTAT" -format csv base=base.txt head=head-tol.txt ) >"$RUN/benchstat-tol.csv" 2>/dev/null
  "$RUN/speedjudge" -threshold "$SPEED_THRESHOLD" -alpha "$SPEED_ALPHA" "$RUN/benchstat.csv" "$RUN/benchstat-tol.csv" \
    >"$RUN/judgement.txt" || die "could not judge $RUN/benchstat.csv and $RUN/benchstat-tol.csv"
  grep -E '^(REGRESSION|MISSING) ' "$RUN/judgement.txt" >"$RUN/regressions.txt" || true
  while read -r r; do FAILED+=("$r"); done <"$RUN/regressions.txt"
else
  ( cd "$RUN" && "$BENCHSTAT" head.txt ) | tee "$RUN/benchstat.txt"
fi

echo
echo "================ verdict ================"
echo "results: $RUN (benchstat.txt, judgement.txt, *.txt as compared, *.bench and *.scenarios raw, *.out scenario logs)"
if [ -s "$RUN/judgement.txt" ] && grep -q '^ACCEPTED ' "$RUN/judgement.txt"; then
  echo "worse than ${SPEED_THRESHOLD}% but within the row's own limit (DEVELOPERS.md, developers/speedjudge/limits.go):"
  grep '^ACCEPTED ' "$RUN/judgement.txt" | sed 's/^/  /'
fi
if [ -s "$RUN/judgement.txt" ] && grep -qE '^(WINDOW|NOTE) ' "$RUN/judgement.txt"; then
  echo "notes, and the window-aware rule (raw reserve tail percentiles are informational):"
  grep -vE '^(REGRESSION |MISSING |ACCEPTED |$)' "$RUN/judgement.txt" | sed 's/^/  /'
fi
if [ "${#FAILED[@]}" -gt 0 ]; then
  printf '  %s\n' "${FAILED[@]}"
  echo "FAIL: make speed found ${#FAILED[@]} problem(s) (threshold ${SPEED_THRESHOLD}% at p<${SPEED_ALPHA})"
  exit 1
fi
echo "PASS: no benchmark or scenario worsened by more than ${SPEED_THRESHOLD}% at p<${SPEED_ALPHA} beyond its own limit, and every scenario met its thresholds"
