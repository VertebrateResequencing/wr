#!/usr/bin/env bash
#
# speedlines.sh - the functions speed.sh sources to pick each benchmark
# round's code layout, to turn each scenario's wrdev.sh output into a
# benchmark-format line, to prepare the benchmark files it hands benchstat and
# to read the judge's verdict; and the number helpers wrdev.sh sources for its
# scenarios' own verdicts. It runs nothing itself; it is a file of its own so
# developers/speedjudge's tests can source and test them.

# layout_count <rounds> <layouts> prints how many code layouts speed.sh builds
# each package's benchmarks in: <layouts>, but no more than <rounds> when
# there are any, so that every layout built is run.
layout_count() {
  if [ "$1" -gt 0 ] && [ "$1" -lt "$2" ]; then echo "$1"; else echo "$2"; fi
}

# round_layout <round> <layouts> prints the layout benchmark round <round>
# (from 1) runs both trees in: rounds cycle through the layouts, so base and
# head are always compared in the same one.
round_layout() { echo $(( ($1 - 1) % $2 )); }

# bench_binary <run dir> <label> <package> <layout> prints the path of the
# test binary of <label>'s tree's <package> built in <layout>.
bench_binary() { printf '%s/%s.%s.L%s.test\n' "$1" "$2" "$3" "$4"; }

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

# figures <summary> <key> <unit> ... prints " <value> <unit>" for each
# key=value the summary holds, or fails, printing nothing, if it lacks any: a
# figure the scenario did not measure (wrdev.sh prints - or -1 for one) makes
# the line not measured, never one with a gap where benchstat wants a number.
figures() {
  local sum="$1" out="" v
  shift
  while [ "$#" -ge 2 ]; do
    v=$(kv "$sum" "$1")
    [ -n "$v" ] || return 1
    out="$out $v $2"
    shift 2
  done
  printf '%s' "$out"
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
# when the output holds no measurement (eg. a tree too old to have the
# scenario, or a run that crashed) or lacks one of the line's figures (see
# figures).
# The big-DB scenarios' latencies come in whole ms, as every tree prints them,
# and in us where the tree prints that too (see finest_units).
scenario_line() {
  local s="$1" f="$2" sum figs
  case "$s" in
    report-storm)
      local secs jobs max
      # head -1: a failed run's output repeats the line in the tail wrdev.sh prints of it.
      secs=$(grep -aoE -- '--- (PASS|FAIL): TestReliable4ReportStorm \([0-9.]+s\)' "$f" | grep -oE '[0-9.]+s' \
        | head -1 | tr -d s)
      jobs=$(grep -aoE 'VERDICT: completed=[0-9]+' "$f" | grep -oE '[0-9]+$' | tail -1)
      max=$(grep -aoE 'archive latency max=[^ ]+' "$f" | tail -1 | cut -d= -f2)
      [ -n "$secs" ] && [ -n "$jobs" ] || return 0
      # A max dur_ms cannot read is left out, as not measured, rather than read as 0ms.
      max=$(dur_ms "$max") && max=" $max max-archive-ms" || max=""
      printf 'BenchmarkScenarioReportStorm 1 %s jobs/s%s %s wall-sec\n' \
        "$(awk -v j="$jobs" -v s="$secs" 'BEGIN{printf "%.1f", j/s}')" "$max" "$secs" ;;
    dep-granularity-check)
      sum=$(grep -aoE 'DEPGRAN-SUMMARY .*' "$f" | tail -1); [ -n "$sum" ] || return 0
      figs=$(figures "$sum" peakRssMb peak-rss-MB recoverySec recovery-sec addSec add-sec) || return 0
      printf 'BenchmarkScenarioDepGranularity 1%s\n' "$figs" ;;
    add-storm)
      sum=$(grep -aoE 'ADDSTORM-SUMMARY .*' "$f" | tail -1); [ -n "$sum" ] || return 0
      figs=$(figures "$sum" highRate adds/s highP50Ms p50-ms highP99Ms p99-ms highMaxMs max-ms) || return 0
      printf 'BenchmarkScenarioAddStorm 1%s%s\n' "$figs" \
        "$(us_figures "$sum" highMeanUs mean-us highP50Us p50-us highP99Us p99-us highMaxUs max-us)" ;;
    archive-rate)
      sum=$(grep -aoE 'ARCHRATE-SUMMARY .*' "$f" | tail -1); [ -n "$sum" ] || return 0
      figs=$(figures "$sum" rate archives/s meanMs mean-ms p99Ms p99-ms maxMs max-ms) || return 0
      printf 'BenchmarkScenarioArchiveRate 1%s%s\n' "$figs" \
        "$(us_figures "$sum" meanUs mean-us p50Us p50-us p99Us p99-us maxUs max-us)" ;;
    archive-ceiling)
      sum=$(grep -aoE 'ARCHCEIL-SUMMARY .*' "$f" | tail -1); [ -n "$sum" ] || return 0
      figs=$(figures "$sum" highRate archives/s throughputFactor throughput-factor highP99Ms p99-ms \
        highMaxMs max-ms) || return 0
      printf 'BenchmarkScenarioArchiveCeiling 1%s%s\n' "$figs" \
        "$(us_figures "$sum" highMeanUs mean-us highP50Us p50-us highP99Us p99-us highMaxUs max-us)" ;;
    archive-capacity)
      # Only the rate: its latencies are of a store run past what it can keep up with.
      sum=$(grep -aoE 'ARCHCEIL-SUMMARY .*' "$f" | tail -1); [ -n "$sum" ] || return 0
      figs=$(figures "$sum" highRate archives/s) || return 0
      printf 'BenchmarkScenarioArchiveCapacity 1%s\n' "$figs" ;;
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

# judge_run <speedjudge> <threshold> <alpha> <run dir> writes speedjudge's
# judgement of <run dir>'s benchstat.csv, with its benchstat-tol.csv as the
# tolerant CSV, to judgement.txt, and the lines of it that fail the gate (see
# judge_problems) to regressions.txt. It fails if speedjudge does.
judge_run() {
  "$1" -threshold "$2" -alpha "$3" "$4/benchstat.csv" "$4/benchstat-tol.csv" >"$4/judgement.txt" || return 1
  judge_problems "$4/judgement.txt" >"$4/regressions.txt"
}

# judge_problems <judgement> prints the judgement's REGRESSION and MISSING
# lines, each a problem that fails the gate, and nothing for one with none
# (its ACCEPTED, WINDOW and NOTE lines do not fail it).
judge_problems() { grep -E '^(REGRESSION|MISSING) ' "$1" || true; }

# ac_float <line> <key> prints a `key=<float>` value from a summary line,
# printing nothing when the key is absent (so the caller FAILs NOT MEASURED
# rather than treating it as zero).
ac_float() {
  printf '%s\n' "$1" | grep -aoE "$2=[0-9]+\.[0-9]+" | tail -1 | cut -d= -f2
}

# ac_gt <a> <b> prints 1 when float a is >= float b, else 0; an empty one
# counts as 0. Used because the shell's own [ ] cannot compare the fractional
# rates and factors wrdev.sh's gates are built on.
ac_gt() {
  awk -v a="${1:-0}" -v b="${2:-0}" 'BEGIN{print (a+0 >= b+0) ? 1 : 0}'
}
