#!/usr/bin/env bash
# 2g.6: run developers/soak/sweep.sh from the main clone into $W/<name>, with an
# isolated HOME (.ssh linked in, so ~/.wr_config*.yml cannot point wr elsewhere),
# the shared Go caches, the Playwright install from the real HOME (so
# flicker-check's browser fixtures run), and ports 53500-53503.
# usage: sweep-driver.sh <name> [mode ...]
set -u
name=${1:?name}; shift
W=/nfs/hgi/wr/sb10-bigdb/customdb/2g6
SRC=${SRC:-/nfs/users/nfs_s/sb10/src/go/github.com/VertebrateResequencing/wr}
RH=/nfs/users/nfs_s/sb10
unset $(compgen -v | grep '^OS_') 2>/dev/null
export HOME=$W/home GOCACHE=/software/hgi/envs/sb10/go/build_cache GOFLAGS=-p=2 GOPROXY=off GOTELEMETRY=off \
  GOPATH=/software/hgi/envs/sb10/go GOMODCACHE=/software/hgi/envs/sb10/go/pkg/mod \
  WEBUI_TEST_PLAYWRIGHT_ROOT=$RH/.cache/wr-webui-playwright PLAYWRIGHT_BROWSERS_PATH=$RH/.cache/ms-playwright
export SWEEP_PORTS="${SWEEP_PORTS:-53500 53501 53502 53503}" \
  SWEEP_DB_DIR=/nfs/hgi/wr/sb10-bigdb/runstate-gate/fixtures GUARD_GB=${GUARD_GB:-30}
echo "2g6 sweep $name: src $SRC at $(git -C "$SRC" rev-parse --short HEAD), dirty: $(git -C "$SRC" status --porcelain | tr '\n' ' ') wrdev.sh md5 $(md5sum "$SRC/developers/wrdev.sh" | cut -c1-12) start $(date -u)"
"$SRC/developers/soak/sweep.sh" "$W/$name" "$@"
rc=$?
echo "2g6 sweep $name: rc=$rc end $(date -u)"
exit $rc
