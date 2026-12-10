#!/usr/bin/env bash
# run-demo.sh - bbolt (develop) against the new store (this branch) on a copy
# of the production fixture: manager start time and `wr status -i` on the
# biggest rep group, cold (page cache evicted) and warm.
#
# A cut-down rerun of phase 2 gate item 2g.7
# (.docs/customdb/results/phase2-gate-2g7.md): one start per side instead of
# ten. About 4-15 minutes (3m07s with a warm build cache on 2026-12-10);
# needs about 13GB free on the disk holding DEMO_DIR (keep /tmp above 45GB
# free).
#
# Usage, from the repo root:
#   DEMO_DIR=$(mktemp -d /tmp/wr-demo.XXXX) .docs/customdb/sprint-review/demo/run-demo.sh
#
# DEMO_DIR must be absent or empty; the script refuses any other, and a
# FIXTURE it cannot read, before building anything. It only reads the
# fixture, runs isolated production-mode managers with their own HOME, ports
# and managerdir under DEMO_DIR, and on exit, whether it succeeded or failed,
# stops each one it started (by `wr manager stop`, then its verified pid).
# It then deletes DEMO_DIR/base, DEMO_DIR/bin and each side's
# home-<side>/.wr_production/db* (the fixture copies, the converted store and
# its backups, about 10-13GB), keeping DEMO_DIR, each side's config and the
# rest of its .wr_production (manager log, pid and the like).
set -euo pipefail

REPO=$(git rev-parse --show-toplevel)
BASE=${BASE:-d1a4b6d7}
FIXTURE=${FIXTURE:-/nfs/hgi/wr/sb10-bigdb/runstate-gate/fixtures/prod.db}
DEMO_DIR=${DEMO_DIR:?set DEMO_DIR to an empty scratch directory}
RG=ip13.bsftools_stats
EVICT="$REPO/.docs/customdb/results/phase2-gate-2g7/tools/evict.py"
export GOCACHE=${GOCACHE:-/software/hgi/envs/sb10/go/build_cache}
export GOMODCACHE=${GOMODCACHE:-/software/hgi/envs/sb10/go/pkg/mod}
export GOPATH=${GOPATH:-/software/hgi/envs/sb10/go}

if [ -e "$DEMO_DIR" ] && { [ ! -d "$DEMO_DIR" ] || [ -n "$(ls -A "$DEMO_DIR")" ]; }; then
  echo "run-demo.sh: DEMO_DIR $DEMO_DIR exists and is not an empty directory; refusing, as the script deletes what it makes there" >&2
  exit 1
fi
if [ ! -f "$FIXTURE" ] || [ ! -r "$FIXTURE" ]; then
  echo "run-demo.sh: FIXTURE $FIXTURE is not a readable file" >&2
  exit 1
fi
mkdir -p "$DEMO_DIR"
DEMO_DIR=$(cd "$DEMO_DIR" && pwd)

# Installed before the builds, so a failed or interrupted build leaves no
# DEMO_DIR/base or bin either. Before setup there is no manager to stop.
stop() { # stop <side>, then make sure its verified pid is gone
  local side=$1 pid
  # no config: setup has not run, so no manager was started on this side
  [ -f "$DEMO_DIR/home-$side/.wr_config.production.yml" ] || return 0
  pid=$(cat "$DEMO_DIR/home-$side/.wr_production/pid" 2>/dev/null || true)
  timeout 300 env -i PATH=/usr/bin:/bin HOME="$DEMO_DIR/home-$side" "$DEMO_DIR/bin/wr-$side" manager stop --deployment production > /dev/null 2>&1 || true
  if [ -n "$pid" ] && [ -e "/proc/$pid" ] && tr '\0' ' ' < "/proc/$pid/cmdline" | grep -qF "$DEMO_DIR/bin/wr-$side manager start"; then
    sleep 5
    if [ -e "/proc/$pid" ]; then kill -9 "$pid" || true; fi
  fi
}
clean() { # delete the large files this script made under DEMO_DIR
  rm -rf "$DEMO_DIR/base" "$DEMO_DIR/bin" "$DEMO_DIR"/home-*/.wr_production/db*
}
trap 'stop new || true; stop develop || true; clean' EXIT

mkdir -p "$DEMO_DIR/bin" "$DEMO_DIR/base"
cd "$DEMO_DIR"

say() { printf '\n\033[1m== %s\033[0m\n' "$*"; }
ms() { echo $(( ($2 - $1) / 1000000 )); }
now() { date +%s%N; }

say "build develop ($BASE) and this branch ($(git -C "$REPO" rev-parse --short HEAD))"
git -C "$REPO" archive "$BASE" | tar -x -C "$DEMO_DIR/base"
(cd "$DEMO_DIR/base" && CGO_ENABLED=0 go build -tags netgo -o "$DEMO_DIR/bin/wr-develop" .)
(cd "$REPO" && CGO_ENABLED=0 go build -tags netgo -o "$DEMO_DIR/bin/wr-new" .)
rm -rf "$DEMO_DIR/base"

# side <name> <port>: an isolated HOME with its own config.
setup() {
  local side=$1 port=$2 h="$DEMO_DIR/home-$1"
  mkdir -p "$h/.wr_production"
  printf 'managerport: "%s"\nmanagerweb: "%s"\n' "$port" $((port + 1)) > "$h/.wr_config.production.yml"
}
w() { local side=$1; shift; env -i PATH=/usr/bin:/bin HOME="$DEMO_DIR/home-$side" "$DEMO_DIR/bin/wr-$side" "$@"; }

start() { # start <side>: evict the db from the page cache, time a start
  local side=$1 t0 t1
  python3 -I "$EVICT" "$DEMO_DIR/home-$side/.wr_production/db" > /dev/null
  t0=$(now)
  w "$side" manager start --deployment production -s local --max_cores 1 --max_ram 1 -t 3600 > /dev/null 2>&1
  t1=$(now)
  echo "$side: manager start $(ms "$t0" "$t1") ms"
}
query() { # query <side> <label>
  local side=$1 label=$2 t0 t1 n
  t0=$(now)
  n=$(w "$side" status --deployment production -i "$RG" -z --limit 1 --timeout 900 2>&1 | grep -c . || true)
  t1=$(now)
  echo "$side: wr status -i $RG -z --limit 1 ($label) $(ms "$t0" "$t1") ms, $n lines"
}

setup new 53730
setup develop 53732

say "copy the production fixture ($(du -h --apparent-size "$FIXTURE" | cut -f1)) for both sides"
cp "$FIXTURE" "$DEMO_DIR/home-new/.wr_production/db"
t0=$(now)

say "new store: first start converts bbolt to the new store"
w new manager start --deployment production -s local --max_cores 1 --max_ram 1 -t 3600 > /dev/null 2>&1
echo "new: conversion + first start $(ms "$t0" "$(now)") ms"
stop new
echo "new: store $(du -sh --apparent-size "$DEMO_DIR/home-new/.wr_production/db" | cut -f1) (bbolt file $(du -h --apparent-size "$FIXTURE" | cut -f1))"
# The converter keeps the untouched bbolt file beside the store: develop uses it.
mv "$DEMO_DIR"/home-new/.wr_production/db.bolt-pre-* "$DEMO_DIR/home-develop/.wr_production/db"

say "new store: cold start, cold query, warm query"
start new
query new cold
query new warm
stop new

say "develop (bbolt): one start to settle, then cold start, cold query, warm query"
w develop manager start --deployment production -s local --max_cores 1 --max_ram 1 -t 3600 > /dev/null 2>&1
stop develop
start develop
query develop cold
query develop warm
stop develop

trap - EXIT
clean
say "done"
