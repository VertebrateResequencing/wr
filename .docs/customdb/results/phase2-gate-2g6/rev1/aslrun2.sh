#!/usr/bin/env bash
# aslrun2.sh <n> : one add-storm-lsf run on the 2g6fix fixture with aslwatch2.py's
# proc, files and two nfs watchers (the work dir on /nfs/hgi; the repo's .tmp/agent on /nfs/users)
set -u
S=$(dirname "$(readlink -f "$0")")
. $S/env.sh
n=${1:?n}
O=$W/asl$n; L=$S/asl$n
mkdir -p "$O" "$L" "$W/work"
cd "$W/work" || exit 1
export WR_PPROF_ADDR=localhost:6071
PR=$WRDEV_ROOT/.wr-prod_production
mkdir -p "$PR"
rm -f "$L/stop"
python3 $S/aslwatch2.py proc "$WRDEV_ROOT/wr" "$WR_PPROF_ADDR" "$L" "$L/stop" & p1=$!
python3 $S/aslwatch2.py files "$PR" "$L" "$L/stop" & p2=$!
python3 $S/aslwatch2.py nfs "$W/work/nfsprobe" "$L" "$L/stop" & p3=$!
(mkdir -p "$SRC/.tmp/agent"; exec python3 $S/aslwatch2.py nfs "$SRC/.tmp/agent/nfsprobe-users" "$L/users" "$L/stop") & p4=$!
echo "asl$n: start $(date -u) load $(cut -d' ' -f1 /proc/loadavg) watchers $p1 $p2 $p3 $p4"
t0=$(date +%s)
WRDEV_PRISTINE_DB=$W/aslfixture.db "$WD" add-storm-lsf > "$O/add-storm-lsf.out" 2>&1
rc=$?
echo "asl$n: rc=$rc in $(( $(date +%s) - t0 ))s end $(date -u)"
touch "$L/stop"
wait "$p1" "$p2" "$p3" "$p4"
cp -p "$PR"/log* "$O/" 2>/dev/null
d=$(ls -dt "$WRDEV_ROOT"/addstormlsf-* | head -1)
echo "asl$n: adder logs in $d"
cp -p "$d"/adder_*.log "$O/" 2>/dev/null
