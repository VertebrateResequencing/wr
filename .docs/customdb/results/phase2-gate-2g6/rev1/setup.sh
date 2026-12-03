#!/usr/bin/env bash
set -u
S=$(dirname "$(readlink -f "$0")")
. "$S/env.sh"
mkdir -p "$W/home" "$WRDEV_ROOT" "$W/work"
ln -sfn /nfs/users/nfs_s/sb10/.ssh "$W/home/.ssh"
cd "$W/work" || exit 1
echo "setup: src $(git -C $SRC rev-parse --short HEAD) dirty: $(git -C $SRC status --porcelain | tr '\n' ' ') start $(date -u)"
"$WD" build > "$W/00-build.out" 2>&1 || { echo build failed; exit 1; }
echo "binary md5 $(md5sum < "$WRDEV_ROOT/wr" | cut -c1-12) wrdev.sh md5 $(md5sum < "$WD" | cut -c1-12)"
t0=$(date +%s)
WRDEV_PRISTINE_DB=/nfs/hgi/wr/sb10-bigdb/runstate-gate/fixtures/pristine6 WRDEV_ASL_FIXTURE=$W/aslfixture.db \
  "$WD" add-storm-fixture > "$W/01-add-storm-fixture.out" 2>&1
echo "fixture rc=$? in $(( $(date +%s) - t0 ))s end $(date -u)"
