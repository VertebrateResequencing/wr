#!/usr/bin/env bash
# 2g.6 rerun: as 2g.6's sweep-driver.sh, with the work area 2g6r and ports
# 53520-53523: run developers/soak/sweep.sh from the main clone into $W/<name>,
# with an isolated HOME (.ssh linked in), the shared Go caches and the real
# HOME's Playwright install.
# usage: sweep-driver.sh <name> [mode ...]
set -u
name=${1:?name}; shift
W=/nfs/hgi/wr/sb10-bigdb/customdb/2g6r
SRC=${SRC:-/nfs/users/nfs_s/sb10/src/go/github.com/VertebrateResequencing/wr}
RH=/nfs/users/nfs_s/sb10
unset $(compgen -v | grep '^OS_') 2>/dev/null
export HOME=$W/home GOCACHE=/software/hgi/envs/sb10/go/build_cache GOFLAGS=-p=2 GOPROXY=off GOTELEMETRY=off \
  GOPATH=/software/hgi/envs/sb10/go GOMODCACHE=/software/hgi/envs/sb10/go/pkg/mod \
  WEBUI_TEST_PLAYWRIGHT_ROOT=$RH/.cache/wr-webui-playwright PLAYWRIGHT_BROWSERS_PATH=$RH/.cache/ms-playwright
export SWEEP_PORTS="${SWEEP_PORTS:-53520 53521 53522 53523}" \
  SWEEP_DB_DIR=/nfs/hgi/wr/sb10-bigdb/runstate-gate/fixtures GUARD_GB=${GUARD_GB:-30}
echo "2g6r sweep $name: src $SRC at $(git -C "$SRC" rev-parse --short HEAD), dirty: $(git -C "$SRC" status --porcelain | tr '\n' ' ') wrdev.sh md5 $(md5sum "$SRC/developers/wrdev.sh" | cut -c1-12) start $(date -u)"
"$SRC/developers/soak/sweep.sh" "$W/$name" "$@"
rc=$?
echo "2g6r sweep $name: rc=$rc end $(date -u)"
exit $rc
