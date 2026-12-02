#!/usr/bin/env bash
# phase 2 gate item 2g.5: 1g.5's stall-free soak shape (fix-r5-soak.sh) on the
# final store: run.sh with SOAK_ROOT on NFS, USE_FUSE=0, RESTART_MIN=120,
# SCHED=lsf, no FIXTURE, no injectors, run.sh's default ramp, from the
# `git archive 4951d06a` export (git init + one local commit, tree identical
# to 4951d06a's). ckptwatch.py records the store's checkpoint writes and
# farm.sh the farm's free slots and our LSF job states every minute.
# usage: soak.sh <arm-name> <hours> [ENV=VAL ...]
set -u
arm=${1:?arm}; hours=${2:?hours}; shift 2
for kv in "$@"; do export "$kv"; done
W=/nfs/hgi/wr/sb10-bigdb/customdb/2g5
src=/tmp/claude-11346/-nfs-users-nfs-s-sb10-src-go-github-com-VertebrateResequencing-wr/11ff1329-f08a-4839-8d20-e8b51f0456f7/scratchpad/impl2g5/src
export GOCACHE=/software/hgi/envs/sb10/go/build_cache GOFLAGS="-p=2" GOPROXY=off
unset $(compgen -v | grep '^OS_') 2>/dev/null
export GOPATH=/software/hgi/envs/sb10/go GOMODCACHE=/software/hgi/envs/sb10/go/pkg/mod GOTELEMETRY=off
export HOME=$W/home
export SCHED=lsf QUEUE=normal GUARD_GB=40
export USE_FUSE=0
unset FIXTURE RUNNER_FILELOG WR_DIAG_TRACE CTR_IMAGE EXTRA_ARGS
H=$src/developers/soak
export SIMMIN=${SIMMIN:-6} SCALE=${SCALE:-1} RESTART_MIN=120 HOURS=$hours
export SOAK_ROOT=$W/soak/$arm
export DEV_PORT=53390 DEV_WEB=53391 PROD_PORT=53392 PROD_WEB=53393 PPROF_PORT=6339
mkdir -p "$SOAK_ROOT"; rm -f "$SOAK_ROOT/current" "$SOAK_ROOT/ckptwatch.stop"
( for _ in $(seq 1 900); do [ -s "$SOAK_ROOT/current" ] && break; sleep 2; done
  out=$(cat "$SOAK_ROOT/current")
  echo "soak: $arm wr buildinfo:"; go version -m "$SOAK_ROOT/wr" | grep -E 'vcs\.(revision|modified|time)'
  python3 "$W/tools/ckptwatch.py" "$SOAK_ROOT/dbdir/db" "$out/ckptwatch.tsv" "$SOAK_ROOT/ckptwatch.stop" &
  "$W/tools/farm.sh" "$out" "$SOAK_ROOT/ckptwatch.stop" &
  wait ) &
echo "soak: arm=$arm src=$src ($(git -C "$src" rev-parse HEAD) tree $(git -C "$src" rev-parse 'HEAD^{tree}')) hours=$hours env: $* start $(date -u)"
df -h /tmp | tail -1
nice "$H/run.sh"
rc=$?
touch "$SOAK_ROOT/ckptwatch.stop"
echo "soak: run.sh exited $rc at $(date -u)"
exit $rc
