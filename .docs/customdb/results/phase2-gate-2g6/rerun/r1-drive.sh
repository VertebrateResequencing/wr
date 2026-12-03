#!/usr/bin/env bash
# 2g.6 rerun extra runs, as 2g.6's r1: crash-recovery x3 and once with
# WRDEV_CR_START_WAIT=1, in a fresh root $O/root with ports 53524-53527.
set -u
W=/nfs/hgi/wr/sb10-bigdb/customdb/2g6r
SRC=/nfs/users/nfs_s/sb10/src/go/github.com/VertebrateResequencing/wr
WD=$SRC/developers/wrdev.sh
O=$W/r1
unset $(compgen -v | grep '^OS_') 2>/dev/null
export HOME=$W/home GOCACHE=/software/hgi/envs/sb10/go/build_cache GOFLAGS=-p=2 GOPROXY=off GOTELEMETRY=off \
  GOPATH=/software/hgi/envs/sb10/go GOMODCACHE=/software/hgi/envs/sb10/go/pkg/mod
export WRDEV_ROOT=$O/root DEV_PORT=53524 DEV_WEB=53525 PROD_PORT=53526 PROD_WEB=53527
mkdir -p "$O/work" "$WRDEV_ROOT"; cd "$O/work" || exit 1
sums() { echo "wrdev.sh md5 $(md5sum < "$WD" | cut -c1-12) binary md5 $(md5sum < "$WRDEV_ROOT/wr" 2>/dev/null | cut -c1-12)"; }
echo "r1: src $(git -C $SRC rev-parse --short HEAD) dirty: $(git -C $SRC status --porcelain | tr '\n' ' ')"
"$WD" build > "$O/00-build.out" 2>&1 || { echo build failed; exit 1; }
echo "r1: $(sums) start $(date -u)"
for i in 1 2 3; do
  t0=$(date +%s); "$WD" crash-recovery > "$O/01-crash-recovery-$i.out" 2>&1
  echo "01.$i crash-recovery rc=$? in $(( $(date +%s) - t0 ))s"
done
WRDEV_CR_START_WAIT=1 "$WD" crash-recovery > "$O/02-crash-recovery-nowait.out" 2>&1
echo "02 crash-recovery wait=1 rc=$?"
echo "r1: $(sums) end $(date -u)"
