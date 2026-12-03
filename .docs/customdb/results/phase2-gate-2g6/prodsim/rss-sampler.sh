#!/usr/bin/env bash
# rss-sampler.sh <pid> <pprofaddr> <out>: every 120s while <pid> runs the 2g6 root's
# wr, append RSS split (smaps_rollup Anonymous vs file-backed) and the runtime's
# HeapInuse/HeapIdle/HeapReleased/Sys (pprof heap?debug=1 memstats) to <out>.
set -u
pid=${1:?pid}; addr=${2:?addr}; out=${3:?out}
want=/nfs/hgi/wr/sb10-bigdb/customdb/2g6/s1/root/wr
printf 'utc\trss_kb\tanon_kb\tpss_file_kb\theap_inuse_mb\theap_idle_mb\theap_released_mb\tsys_mb\n' > "$out"
while [ "$(tr '\0' '\n' < /proc/$pid/cmdline 2>/dev/null | head -1)" = "$want" ]; do
  r=$(awk '/^Rss:/{r=$2}/^Anonymous:/{a=$2}/^Pss_File:/{f=$2}END{print r"\t"a"\t"f}' /proc/$pid/smaps_rollup 2>/dev/null)
  m=$(timeout 60 curl -s "http://$addr/debug/pprof/heap?debug=1" | awk '
    /^# HeapInuse =/{i=$4}/^# HeapIdle =/{d=$4}/^# HeapReleased =/{l=$4}/^# Sys =/{s=$4}
    END{printf "%d\t%d\t%d\t%d", i/1048576, d/1048576, l/1048576, s/1048576}')
  printf '%s\t%s\t%s\n' "$(date -u +%T)" "$r" "$m" >> "$out"
  sleep 120
done
