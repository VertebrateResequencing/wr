#!/usr/bin/env bash
# runs the 2g.3 Run 2 getrs red test in the scratch tree; usage: red-getrs.sh <tree>
set -u
unset $(compgen -v | grep '^OS_') 2>/dev/null
export GOCACHE=/software/hgi/envs/sb10/go/build_cache GOMODCACHE=/software/hgi/envs/sb10/go/pkg/mod GOPATH=/software/hgi/envs/sb10/go GOTELEMETRY=off GOFLAGS=-mod=mod GOPROXY=off
H=$(mktemp -d /tmp/sb10-2g3red-home.XXXXXX); export HOME=$H TMPDIR=$H
cd "$1/jobqueue" || exit 1
/software/hgi/installs/go/bin/go test -count=1 -timeout 8m -run 'TestRed2g3RepGroupStatusSummaryAcrossHistory' -v . 2>&1
rc=$?
rm -rf "$H"
exit $rc
