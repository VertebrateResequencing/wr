#!/usr/bin/env bash
# 2g.6 rerun (as 2g.6, as 1g.6 r1): build a 120,000-job add-storm-lsf fixture in bbolt form
# with d1a4b6d7's own wrdev.sh (bbolt was that release's default store), under
# this item's NFS area, from a read-only copy of pristine6. The d1a4b6d7 tree is
# the git-archive export 2g.8 prepared in the session scratchpad.
set -u
W=/nfs/hgi/wr/sb10-bigdb/customdb/2g6r
F=$W/fix120k
SRC=/tmp/claude-11346/-nfs-users-nfs-s-sb10-src-go-github-com-VertebrateResequencing-wr/11ff1329-f08a-4839-8d20-e8b51f0456f7/scratchpad/base-d1a4b6d7
S=$SRC/developers/wrdev.sh
unset $(compgen -v | grep '^OS_') 2>/dev/null
export HOME=$W/home GOCACHE=/software/hgi/envs/sb10/go/build_cache GOFLAGS=-p=2 GOPROXY=off GOTELEMETRY=off \
  GOPATH=/software/hgi/envs/sb10/go GOMODCACHE=/software/hgi/envs/sb10/go/pkg/mod
export WRDEV_REPO=$SRC WRDEV_ROOT=$F/root DEV_PORT=53528 DEV_WEB=53529 PROD_PORT=53530 PROD_WEB=53531
mkdir -p "$F/work"; cd "$F/work" || exit 1
echo "fix120k build: $S (d1a4b6d7 export) start $(date -u)"
"$S" build || exit 1
"$WRDEV_ROOT/wr" version
WRDEV_PRISTINE_DB=/nfs/hgi/wr/sb10-bigdb/runstate-gate/fixtures/pristine6 \
  WRDEV_ASL_FIXTURE=$F/fix120k.db "$S" add-storm-fixture 120000
rc=$?
echo "fix120k build: rc=$rc end $(date -u)"
exit $rc
