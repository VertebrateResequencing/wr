#!/usr/bin/env bash
# run-red.sh <ref> <outfile>: exports <ref> of wr with git archive into
# /tmp/sb10-n1408/<ref-sanitised> on this host, applies the test-only seam,
# copies in red_node1408_test.go and runs the two red tests.
# Run on farm22-hgi01 or farm22-ibackup01, e.g.:
#   ssh farm22-hgi01 /nfs/users/nfs_s/sb10/node1408diag/run-red.sh 6ca3a102 /nfs/users/nfs_s/sb10/node1408diag/red-head.out
#   ssh farm22-hgi01 /nfs/users/nfs_s/sb10/node1408diag/run-red.sh origin/develop /nfs/users/nfs_s/sb10/node1408diag/red-develop.out
set -uo pipefail
ref=$1 out=$2
D=/nfs/users/nfs_s/sb10/node1408diag
REPO=/nfs/users/nfs_s/sb10/src/go/github.com/VertebrateResequencing/wr
base=/tmp/sb10-n1408
name=$(echo "$ref" | tr '/' '_')
tree=$base/$name
for v in $(env | grep -o '^OS_[A-Za-z0-9_]*'); do unset "$v"; done
export GOCACHE=/software/hgi/envs/sb10/go/build_cache GOMODCACHE=/software/hgi/envs/sb10/go/pkg/mod GOPATH=/software/hgi/envs/sb10/go
export PATH=/software/hgi/installs/go/bin:$PATH
mkdir -p "$base/home"
export HOME=$base/home
go telemetry off
if [ ! -d "$tree" ]; then
  mkdir -p "$tree"
  git -C "$REPO" archive "$ref" | tar -x -C "$tree"
fi
"$D/apply-seam.sh" "$tree"
cp "$D/red_node1408_test.go" "$tree/jobqueue/"
cd "$tree/jobqueue"
{
  echo "# ref=$ref ($(git -C "$REPO" rev-parse --short "$ref")) host=$(hostname) $(date -u +%FT%TZ)"
  echo "# go test -count=1 -timeout 8m -run 'TestRedN1408' -v ."
  timeout 600 go test -count=1 -timeout 8m -run 'TestRedN1408' -v . 2>&1
  echo "# exit=$?"
} > "$out" 2>&1
tail -5 "$out"
