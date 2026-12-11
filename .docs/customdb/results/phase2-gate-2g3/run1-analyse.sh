#!/usr/bin/env bash
# 2g.3 run 1 analysis with HEAD's (915c9f93) soak tools, read-only on the soak
# tree; dbstart runs on a scratch copy of the stopped store.
set -u
W=/nfs/hgi/wr/sb10-bigdb/customdb/2g3-analysis
SRC=$W/src-915c9f93; T=$SRC/developers/soak
R=/nfs/hgi/wr/sb10-bigdb/customdb/2g3/soak/run3
out=$R/prodsim-1797004319; rl=$R/runnerlogs; A=$W/a
unset $(compgen -v | grep '^OS_') 2>/dev/null
export GOCACHE=/software/hgi/envs/sb10/go/build_cache GOMODCACHE=/software/hgi/envs/sb10/go/pkg/mod GOPATH=/software/hgi/envs/sb10/go GOTELEMETRY=off GOPROXY=off
H=$(mktemp -d /tmp/sb10-2g3an-home.XXXXXX); export HOME=$H
step() { echo "$(date +%T) 2g3: $*"; }
mkdir -p "$W/store" "$W/bin" "$A"; cd "$A" || exit 1
step build; (cd $SRC && /software/hgi/installs/go/bin/go build -o $W/bin/dbstart ./developers/soak/dbstart) || exit 1
step copy; cp -a --sparse=always $R/dbdir/db $W/store/ && du -sh $W/store; df -h /nfs/hgi | tail -1
step markers; nice -n 19 python3 -I $T/markers.py "$out" > markers.txt 2>&1
step doubles; nice -n 19 python3 -I $T/doubles.py "$out" "$A/doubles.tsv" > doubles.txt 2>&1
step runnerlogs; nice -n 19 python3 -I $T/runnerlogs.py "$rl" "$A/unacked.tsv" > runnerlogs.txt 2>&1
step latency; nice -n 19 python3 -I $T/latency.py "$out" "$rl" > latency.txt 2>&1
step rundepcheck; nice -n 19 python3 -I $T/rundepcheck.py "$out" > rundepcheck.txt 2>&1
step dbstart; /usr/bin/time -v $W/bin/dbstart "$W/store/db" > dbstart.tsv 2> dbstart.err; echo "dbstart rc=$?" >> dbstart.err
step starttimes; nice -n 19 python3 -I $T/starttimes.py "$out" "$A/dbstart.tsv" "$A/unacked.tsv" > starttimes.txt 2>&1
step relburycheck; nice -n 19 python3 -I $T/relburycheck.py "$out" "$rl" "$A/dbstart.tsv" > relburycheck.txt 2>&1
step soakgate; nice -n 19 python3 -I $T/soakgate.py --source wait "$out" "$rl" "$A/doubles.tsv" "$A/dbstart.tsv" > soakgate.txt 2> soakgate.err; echo "soakgate rc=$?" >> soakgate.err
rm -rf "$H"
step done
