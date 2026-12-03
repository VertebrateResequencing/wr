#!/usr/bin/env bash
# 2g.6 extra runs, as 1g.6 rev3fix, after the sweep, in a fresh root $O/root with
# ports 53504-53507, one at a time:
#  01 crash-recovery x3
#  02 crash-recovery with WRDEV_CR_START_WAIT=1 (1g.6: exits 1, not measured)
#  03 add-storm-lsf again on s1's fixture (s1's run had two ~2s add-latency bursts)
set -u
W=/nfs/hgi/wr/sb10-bigdb/customdb/2g6
SRC=/nfs/users/nfs_s/sb10/src/go/github.com/VertebrateResequencing/wr
WD=$SRC/developers/wrdev.sh
O=$W/r1
unset $(compgen -v | grep '^OS_') 2>/dev/null
export HOME=$W/home GOCACHE=/software/hgi/envs/sb10/go/build_cache GOFLAGS=-p=2 GOPROXY=off GOTELEMETRY=off \
  GOPATH=/software/hgi/envs/sb10/go GOMODCACHE=/software/hgi/envs/sb10/go/pkg/mod
export WRDEV_ROOT=$O/root DEV_PORT=53504 DEV_WEB=53505 PROD_PORT=53506 PROD_WEB=53507
mkdir -p "$O/work" "$WRDEV_ROOT"; cd "$O/work" || exit 1
sums() {
  echo "wrdev.sh md5 $(md5sum < "$WD" | cut -c1-12) binary md5 $(md5sum < "$WRDEV_ROOT/wr" 2>/dev/null | cut -c1-12)"
}
echo "r1: src $(git -C $SRC rev-parse --short HEAD) dirty: $(git -C $SRC status --porcelain | tr '\n' ' ')"
"$WD" build > "$O/00-build.out" 2>&1 || { echo build failed; exit 1; }
echo "r1: $(sums) start $(date -u)"
for i in 1 2 3; do
  t0=$(date +%s); "$WD" crash-recovery > "$O/01-crash-recovery-$i.out" 2>&1
  echo "01.$i crash-recovery rc=$? in $(( $(date +%s) - t0 ))s"
done
WRDEV_CR_START_WAIT=1 "$WD" crash-recovery > "$O/02-crash-recovery-nowait.out" 2>&1
echo "02 crash-recovery wait=1 rc=$?"
t0=$(date +%s); WRDEV_PRISTINE_DB="$W/s1/aslfixture-sweep.db" "$WD" add-storm-lsf > "$O/03-add-storm-lsf.out" 2>&1
echo "03 add-storm-lsf (s1 fixture) rc=$? in $(( $(date +%s) - t0 ))s"
echo "r1: $(sums) end $(date -u)"
echo "left in $WRDEV_ROOT/.wr-prod_production: $(ls "$WRDEV_ROOT/.wr-prod_production" 2>/dev/null | tr '\n' ' ')"
