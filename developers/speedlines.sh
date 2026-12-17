#!/usr/bin/env bash
#
# speedlines.sh - the functions speed.sh sources to turn each scenario's
# wrdev.sh output into a benchmark-format line. It runs nothing itself; it is a
# file of its own so developers/speedjudge's tests can source and test them.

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
      # A max dur_ms cannot read is left out, as not measured, rather than read as 0ms.
      max=$(dur_ms "$max") && max=" $max max-archive-ms" || max=""
      printf 'BenchmarkScenarioReportStorm 1 %s jobs/s%s %s wall-sec\n' \
        "$(awk -v j="$jobs" -v s="$secs" 'BEGIN{printf "%.1f", j/s}')" "$max" "$secs" ;;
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
