#!/usr/bin/env bash
# 2g.6 rerun: every 15 minutes, until <stopfile> exists, append the farm's free
# job slots (bhosts -w standard_hosts, MAX less NJOBS over `ok` hosts) to <out>.
set -u
out=${1:?out}; stop=${2:?stopfile}
[ -s "$out" ] || printf 'time_gmt_%s\tfree_slots\n' "$(date -u +%F)" > "$out"
while [ ! -e "$stop" ]; do
  printf '%s\t%s\n' "$(date -u +%m-%d_%H:%M)" "$(timeout 60 bhosts -w standard_hosts 2>/dev/null | awk '$2=="ok"{s+=$4-$5}END{print s+0}')" >> "$out"
  for i in $(seq 1 90); do [ -e "$stop" ] && break; sleep 10; done
done
