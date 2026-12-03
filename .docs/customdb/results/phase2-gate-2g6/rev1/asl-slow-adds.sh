#!/usr/bin/env bash
# asl-slow-adds.sh <addstormlsf work dir> <killMs> <upMs>
# From add-storm-lsf's per-add logs (adder_<n>.log: "endEpochMs latencyMs rc acked cmd"),
# over the acknowledged adds outside the kill window [killMs, upMs] (as wrdev.sh's
# asl_latencies selects them):
#  1. a latency histogram: <=300ms, 300-500ms, >500ms, and the max;
#  2. per UTC second in which an add over 500ms STARTED, how many such adds and their max.
set -u
d=${1:?dir} k=${2:?killMs} u=${3:?upMs}
awk -v k="$k" -v u="$u" '
  NF < 5 || $4+0 != 1 { next }
  { end=$1+0; lat=$2+0; st=end-lat; if (!(end<k || st>u)) next
    n++; if (lat<=300) a++; else if (lat<=500) b++; else c++; if (lat>mx) mx=lat }
  END { printf "measured=%d le300=%d 300to500=%d gt500=%d max=%d\n", n, a, b, c, mx }' "$d"/adder_*.log
echo -e "utc_start_second\tadds_over_500ms\tmax_ms"
awk -v k="$k" -v u="$u" '
  NF < 5 || $4+0 != 1 { next }
  { end=$1+0; lat=$2+0; st=end-lat; if (!(end<k || st>u)) next
    if (lat>500) { s=int(st/1000); n[s]++; if (lat>m[s]) m[s]=lat } }
  END { for (s in n) print s, n[s], m[s] }' "$d"/adder_*.log | sort -n |
  while read -r s c m; do echo -e "$(date -u -d @"$s" +%H:%M:%S)\t$c\t$m"; done
