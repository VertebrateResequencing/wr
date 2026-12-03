#!/usr/bin/env bash
# ramp-probe.sh <name> [jobs] [limit] [seconds]: farm-capacity vs wr-submission probe.
# Starts this root's isolated dev manager (-s lsf), adds <jobs> sleep-30 jobs in one
# limit group <limit>, and every 5s records LSF's PEND and RUN counts for this manager's
# own job-name prefix, the distinct LSF array ids, and wr's running/ready counts; at the
# start and end, the farm's free slots (bhosts -w standard_hosts, ok hosts, MAX-NJOBS)
# and LSF's pending reasons for our jobs. Then stops the manager and bkills its jobs.
set -u
S=$(dirname "$(readlink -f "$0")")
. $S/env.sh
name=${1:?name} n=${2:-2400} lim=${3:-2000} secs=${4:-180}
O=$W/$name; mkdir -p "$O"; cd "$W/work" || exit 1
WR=$WRDEV_ROOT/wr; export WR_CONFIG_DIR=$WRDEV_ROOT/config
free() { bhosts -w standard_hosts 2>/dev/null | awk 'NR>1 && $2=="ok" {f+=$4-$5} END {print f+0}'; }
pfx="wrd$("$WD" job-token dev)_"
echo "probe $name: n=$n limit=$lim prefix $pfx start $(date -u) farm free slots $(free)"
"$WD" start lsf > "$O/start.out" 2>&1 || { echo start failed; cat "$O/start.out"; exit 1; }
perl -e "for my \$i (1..$n){my \$m=500+((\$i%10)*10); print '{\"cmd\":\"sleep 30 #p'.\$i.'\",\"queue\":\"normal\",\"memory\":\"'.\$m.'M\"}'.\"\n\"}" > "$O/jobs.json"
t0=$(date +%s)
(unset $(compgen -v | grep '^OS_'); timeout 300 "$WR" add -f "$O/jobs.json" -i rgprobe -l "probelimit:$lim" --deployment development 2>&1 | tail -1)
echo -e "t_s\tLSF_PEND\tLSF_RUN\tlsf_arrays\twr_running\twr_ready\twr_complete" > "$O/ramp.tsv"
end=$(( t0 + secs ))
while [ "$(date +%s)" -lt "$end" ]; do
  bj=$(timeout 60 bjobs -J "${pfx}*" -o "jobid stat" -noheader 2>/dev/null)
  pend=$(printf '%s\n' "$bj" | awk '$2=="PEND"' | wc -l)
  run=$(printf '%s\n' "$bj" | awk '$2=="RUN"' | wc -l)
  arr=$(printf '%s\n' "$bj" | awk 'NF {print $1}' | sort -u | wc -l)
  c=$(unset $(compgen -v | grep '^OS_'); timeout 60 "$WR" status --deployment development -i rgprobe -o counts 2>/dev/null | tr '\n' ' ')
  r=$(echo "$c" | grep -oE 'running: *[0-9]+' | grep -oE '[0-9]+$'); rd=$(echo "$c" | grep -oE 'ready: *[0-9]+' | grep -oE '[0-9]+$'); cp=$(echo "$c" | grep -oE '(^| )complete: *[0-9]+' | grep -oE '[0-9]+$')
  echo -e "$(( $(date +%s) - t0 ))\t$pend\t$run\t$arr\t${r:-0}\t${rd:-0}\t${cp:-0}" >> "$O/ramp.tsv"
  sleep 5
done
timeout 60 bjobs -p -J "${pfx}*" 2>/dev/null | grep -v '^ *$' | sort | uniq -c | sort -rn | head -40 > "$O/pend-reasons.txt"
echo "probe $name: end $(date -u) farm free slots $(free)"
"$WD" stop > "$O/stop.out" 2>&1
sleep 5
echo "left in LSF for $pfx: $(bjobs -J "${pfx}*" -noheader 2>/dev/null | wc -l)"
