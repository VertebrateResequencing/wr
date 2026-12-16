#!/usr/bin/env bash
# phase 2 gate item 2g.3 run 2: run 1's launcher (soak-go-2g3.sh) on an export
# of 09d5231a, a fresh SOAK_ROOT (soak/run4) and a fresh HOME. Changes from
# run 1:
# - the fusestall segment moved from scheduled restarts 3-4 to 5-6, so the
#   injected stall (STALL_AFTER_MIN=7 into it) comes about 85 minutes in, after
#   the ramp to 6,000 has had time to reach its plateau (run 1's came at
#   1,820 runners and abandoned no reservation);
# - the injector subshell exits if the launcher (run.sh, same pid after exec)
#   dies before writing $SOAK_ROOT/current, so a failed launch cannot leave
#   a second copy of every injector (run 1's defect), and a lock refuses a
#   second concurrent launch.
# bsubpack (HEAD's, 16 slots of 1024MB, as 1g3run3c) must be first on PATH.
# usage: soak-go-2g3r2.sh main
set -u
mode=${1:?main}
W=/nfs/hgi/wr/sb10-bigdb/customdb/2g3
export GOCACHE=/software/hgi/envs/sb10/go/build_cache GOFLAGS="-p=2" GOPROXY=off
unset $(compgen -v | grep '^OS_') 2>/dev/null
export GOPATH=/software/hgi/envs/sb10/go GOMODCACHE=/software/hgi/envs/sb10/go/pkg/mod GOTELEMETRY=off
export HOME=$W/home-r2
export SCHED=lsf QUEUE=normal GUARD_GB=15 TMP_GUARD_GB=45
export USE_FUSE=1 RUNNER_FILELOG=1 WRDEV_PRODSIM_KEEP_DB=1
unset FIXTURE
SRC=$W/src-09d5231a
H=$SRC/developers/soak
case $mode in
  main)
    export SOAK_ROOT=$W/soak/run4
    export DEV_PORT=53330 DEV_WEB=53331 PROD_PORT=53332 PROD_WEB=53333 PPROF_PORT=6333
    export HOURS=3 SIMMIN=6 SCALE=1
    export RESTART_MIN=15 RESTART_KINDS=crash,clean,crash,clean,crash,crash,clean,crash,clean,crash,clean
    export FUSE_ON_AT=5 FUSE_OFF_AT=6 STALL_AFTER_MIN=7 STALL_SECS=180
    export RAMP0=1500 RAMP="0:1500 4:2500 8:3500 13:4500 18:5300 24:6000"
    inject() {
      "$H/crashon.sh" "$out" 4 stall 90 > "$out/crashon-stall.out" 2>&1 &
      "$H/crashon.sh" "$out" 6 burst 60 > "$out/crashon-burst1.out" 2>&1 &
      "$H/crashafter.sh" "$out" 8 300 > "$out/crashafter.out" 2>&1 &
      "$H/crashon.sh" "$out" 10 burst 45 > "$out/crashon-burst2.out" 2>&1 &
      "$H/relbury.sh" "$out" 2 r1 400 500 > "$out/relbury-r1.out" 2>&1 &
      "$H/relbury.sh" "$out" 7 r2 400 2000 > "$out/relbury-r2.out" 2>&1 &
      "$H/stopstate.sh" "$out" > "$out/stopstate.out" 2>&1 &
      "$H/rundep.sh" "$out" 240 9600 > "$out/rundep.out" 2>&1 &
    } ;;
  *) echo "bad mode $mode"; exit 1 ;;
esac
command -v bsub | grep -q '/bsubpack/' || { echo "bsubpack is not first on PATH"; exit 1; }
[ -e "$SOAK_ROOT" ] && { echo "$SOAK_ROOT exists; use a fresh one"; exit 1; }
mkdir -p "$SOAK_ROOT"
# held by run.sh after exec, so a second launch on this SOAK_ROOT is refused
exec 9> "$SOAK_ROOT/launch.lock"
flock -n 9 || { echo "another launch holds $SOAK_ROOT/launch.lock"; exit 1; }
rm -f "$SOAK_ROOT/current"
lpid=$$
( exec 9>&-
  for _ in $(seq 1 900); do
    [ -s "$SOAK_ROOT/current" ] && break
    kill -0 "$lpid" 2>/dev/null || { echo "$(date +%s) launcher $lpid gone before current; injectors not started" >> "$SOAK_ROOT/launch-guard.log"; exit 0; }
    sleep 2
  done
  [ -s "$SOAK_ROOT/current" ] || exit 0
  kill -0 "$lpid" 2>/dev/null || exit 0
  out=$(cat "$SOAK_ROOT/current")
  echo "$(date +%s) injectors started by subshell $BASHPID for launcher $lpid on $out" >> "$SOAK_ROOT/launch-guard.log"
  inject
  "$W/tools/statustime.sh" "$SRC" "$out" > "$out/statustime.out" 2>&1 &
  "$W/tools/startprof.sh" "$out" "$PPROF_PORT" > "$out/startprof.out" 2>&1 &
  "$W/tools/memwatch.sh" "$out" > "$out/memwatch.out" 2>&1 &
  wait ) &
exec nice "$H/run.sh"
