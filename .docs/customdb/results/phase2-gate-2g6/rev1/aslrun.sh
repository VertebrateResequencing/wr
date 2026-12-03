#!/usr/bin/env bash
# aslrun.sh <n> : one add-storm-lsf run on the 2g6fix fixture with aslwatch.py beside it
set -u
S=$(dirname "$(readlink -f "$0")")
. $S/env.sh
n=${1:?n}
O=$W/asl$n
mkdir -p "$O" "$W/work"
cd "$W/work" || exit 1
export WR_PPROF_ADDR=localhost:6071
PR=$WRDEV_ROOT/.wr-prod_production
mkdir -p "$PR"
rm -f "$O/stop"
python3 $S/aslwatch.py "$WRDEV_ROOT/wr" "$PR" "$W/work" "$WR_PPROF_ADDR" "$O/watch" "$O/stop" &
wpid=$!
echo "asl$n: start $(date -u) load $(cut -d' ' -f1 /proc/loadavg) watcher $wpid"
t0=$(date +%s)
WRDEV_PRISTINE_DB=$W/aslfixture.db "$WD" add-storm-lsf > "$O/add-storm-lsf.out" 2>&1
rc=$?
echo "asl$n: rc=$rc in $(( $(date +%s) - t0 ))s end $(date -u)"
touch "$O/stop"
wait "$wpid"
cp -p "$PR"/log* "$O/" 2>/dev/null
d=$(ls -dt "$WRDEV_ROOT"/addstormlsf-* | head -1)
echo "asl$n: adder logs in $d"
cp -p "$d"/adder_*.log "$O/" 2>/dev/null
cp -p "$d"/adder_*.log.err "$O/" 2>/dev/null
