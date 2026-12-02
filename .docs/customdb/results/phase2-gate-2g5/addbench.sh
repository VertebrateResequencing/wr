#!/usr/bin/env bash
# phase 2 gate item 2g.5: one TestAddLatency1000 run (spec A3), its database
# under the NFS work directory, from the jobqueue test binary built from the
# `git archive 4951d06a` export, with a scratch HOME on NFS and every OS_
# variable unset. WR_TEST_STORE no longer exists (2e.1 left only the log
# store), so unlike 1g.5's fix-r5-addbench.sh it is not set.
# usage: addbench.sh <n>
set -u
n=${1:?run number}
W=/nfs/hgi/wr/sb10-bigdb/customdb/2g5
src=/tmp/claude-11346/-nfs-users-nfs-s-sb10-src-go-github-com-VertebrateResequencing-wr/11ff1329-f08a-4839-8d20-e8b51f0456f7/scratchpad/impl2g5/src
T=$W/jq-gate.test
dir=$W/addbench/run$n
[ -e "$dir" ] && { echo "$dir exists"; exit 1; }
mkdir -p "$dir" "$W/homes"
out=$W/addbench/run$n.out
unset $(compgen -v | grep '^OS_') 2>/dev/null
home=$(mktemp -d -p "$W/homes")
echo "start $(date -u +%FT%T.%3NZ) $(date +%s.%3N) home=$home dir=$dir test=$(sha256sum < $T | cut -c1-16) load=$(cut -d' ' -f1 /proc/loadavg)" > "$out"
cd "$src/jobqueue" || exit 1
HOME=$home WR_ADDBENCH_DIR=$dir \
  "$T" -test.run '^TestAddLatency1000$' -test.v -test.count 1 -test.timeout 90m >> "$out" 2>&1
rc=$?
echo "end $(date -u +%FT%T.%3NZ) $(date +%s.%3N) rc=$rc" >> "$out"
echo "home $home"
exit $rc
