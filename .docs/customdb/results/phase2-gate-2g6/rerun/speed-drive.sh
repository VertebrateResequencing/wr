#!/usr/bin/env bash
# 2g.6 rerun: run the four big-store speed scenarios (not in sweep.sh's MODES) once
# each at their wrdev.sh defaults, with their fixtures as 2g.8 named them, the
# copies and stores on local /tmp (as 2g.8 ran them), an empty scratch HOME and
# the shared Go caches. Each mode's output goes to $R/<n>-<mode>.out.
set -u
X=/tmp/claude-11346/-nfs-users-nfs-s-sb10-src-go-github-com-VertebrateResequencing-wr/11ff1329-f08a-4839-8d20-e8b51f0456f7/scratchpad/g6r
SRC=/nfs/users/nfs_s/sb10/src/go/github.com/VertebrateResequencing/wr
F=/nfs/hgi/wr/sb10-bigdb/runstate-gate/fixtures
R=$X/speed
mkdir -p "$R/root" "$R/home"
unset $(compgen -v | grep '^OS_') 2>/dev/null
export HOME=$R/home WRDEV_ROOT=$R/root GOCACHE=/software/hgi/envs/sb10/go/build_cache GOFLAGS=-p=2 \
  GOPROXY=off GOTELEMETRY=off GOPATH=/software/hgi/envs/sb10/go GOMODCACHE=/software/hgi/envs/sb10/go/pkg/mod
echo "2g6r speed: $SRC at $(git -C "$SRC" rev-parse --short HEAD), wrdev.sh md5 $(md5sum "$SRC/developers/wrdev.sh" | cut -c1-12) start $(date -u)"
n=0
for spec in "add-storm|prod.db" "archive-rate|pristine10" "archive-ceiling|pristine6" "archive-capacity|pristine6"; do
  IFS='|' read -r mode fix <<< "$spec"; n=$((n + 1))
  l0=$(cut -d' ' -f1 /proc/loadavg); t0=$(date +%s)
  echo "=== $mode on $fix start $(date -u +%T) load=$l0 tmpfree=$(df -BG --output=avail /tmp | tail -1)"
  ( cd "$R" && WRDEV_PRISTINE_DB=$F/$fix "$SRC/developers/wrdev.sh" "$mode" ) > "$R/$n-$mode.out" 2>&1
  rc=$?
  echo "=== $mode rc=$rc in $(( $(date +%s) - t0 ))s load=$(cut -d' ' -f1 /proc/loadavg) tmpfree=$(df -BG --output=avail /tmp | tail -1)"
  tail -3 "$R/$n-$mode.out" | sed 's/^/    /'
done
echo "2g6r speed: end $(date -u)"
