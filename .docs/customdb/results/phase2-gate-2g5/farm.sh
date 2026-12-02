#!/usr/bin/env bash
# phase 2 gate item 2g.5: every 60s until <stopfile> exists, the farm's free
# job slots (MAX-NJOBS summed over standard_hosts hosts with status ok, from
# `bhosts -w standard_hosts`), host status counts, and our soak's LSF job
# states (wrp<token>_*, the prefix config.sh derives), to <outdir>/farm.tsv.
# usage: farm.sh <outdir> <stopfile>   (needs SOAK_ROOT etc. from soak.sh)
set -u
out=${1:?outdir}; stop=${2:?stopfile}
src=/tmp/claude-11346/-nfs-users-nfs-s-sb10-src-go-github-com-VertebrateResequencing-wr/11ff1329-f08a-4839-8d20-e8b51f0456f7/scratchpad/impl2g5/src
. "$src/developers/soak/config.sh"
echo -e "epoch\tutc\tfreeSlotsOkHosts\tokHosts\thostStates\tours\tload" >> "$out/farm.tsv"
while [ ! -e "$stop" ]; do
  bh=$(timeout 60 bhosts -w standard_hosts 2>/dev/null | awk 'NR>1{st[$2]++; if($2=="ok"){free+=$4-$5; ok++}} END{s=""; for(k in st) s=s k "=" st[k] " "; printf "%d\t%d\t%s", free, ok, s}')
  ours=$(timeout 60 bjobs -J "${JOB_PREFIX}*" -o stat -noheader 2>/dev/null | sort | uniq -c | awk '{printf "%s=%s ", $2, $1}')
  echo -e "$(date +%s)\t$(date -u +%T)\t$bh\t${ours:-none}\t$(cut -d' ' -f1 /proc/loadavg)" >> "$out/farm.tsv"
  for _ in $(seq 1 12); do [ -e "$stop" ] && break; sleep 5; done
done
